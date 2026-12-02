package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

// Extraction is deliberately evidence-bearing: every row says how it was
// found, so a small model can quote it and the MCP can validate it.
type extractEvidence struct {
	Method string `json:"method"`
	Source string `json:"source,omitempty"`
	XPath  string `json:"xpath,omitempty"`
	// DateSource is "publication" for a declared publish time, "edit" for a
	// mere page-edit (lastmod) timestamp, and empty when unknown. It lets the
	// output say "updated" instead of "published" when that is all we know.
	DateSource string  `json:"date_source,omitempty"`
	Score      float64 `json:"score"`
}

type extractRow struct {
	ID       string
	Values   map[string]string
	Evidence extractEvidence
}

func (r extractRow) MarshalJSON() ([]byte, error) {
	m := make(map[string]any, len(r.Values)+2)
	for k, v := range r.Values {
		m[k] = v
	}
	if r.ID != "" {
		m["_id"] = r.ID
	}
	m["_evidence"] = r.Evidence
	return json.Marshal(m)
}

type extractionResult struct {
	URL        string       `json:"url"`
	Fields     []string     `json:"fields"`
	Method     string       `json:"method"`
	Confidence float64      `json:"confidence"`
	Warnings   []string     `json:"warnings"`
	Rows       []extractRow `json:"rows"`
	Count      int          `json:"count"`
}

var fieldAliases = map[string][]string{
	"title":       {"title", "headline", "name", "productName", "jobTitle"},
	"url":         {"url", "link", "href", "permalink", "canonicalUrl"},
	"date":        {"date", "datePublished", "pubDate", "publishedAt", "published_time"},
	"author":      {"author", "byline", "creator"},
	"description": {"description", "summary", "snippet", "excerpt", "abstract"},
	"price":       {"price", "amount", "currentPrice", "salary"},
	"image":       {"image", "thumbnailUrl", "img", "picture"},
}

func canonicalField(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for canonical, aliases := range fieldAliases {
		for _, a := range aliases {
			if s == strings.ToLower(a) {
				return canonical
			}
		}
	}
	return s
}

func normalizeFields(v any) []string {
	var parts []string
	switch x := v.(type) {
	case string:
		parts = strings.Split(x, ",")
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				parts = append(parts, s)
			}
		}
	case []string:
		parts = x
	}
	out, seen := []string{}, map[string]bool{}
	for _, p := range parts {
		f := canonicalField(p)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	if len(out) == 0 {
		return []string{"title", "url"}
	}
	return out
}

func valueForField(obj map[string]any, field string) string {
	aliases := fieldAliases[field]
	if len(aliases) == 0 {
		aliases = []string{field}
	}
	for _, key := range aliases {
		if v, ok := obj[key]; ok {
			if s := scalarString(v); s != "" {
				return s
			}
		}
	}
	// Nested offer/salary objects are common in Product and JobPosting data.
	for _, nested := range []string{"offers", "priceSpecification", "baseSalary", "image", "thumbnailUrl"} {
		if raw, ok := obj[nested]; ok {
			switch n := raw.(type) {
			case map[string]any:
				for _, key := range aliases {
					if v, ok := n[key]; ok {
						if s := scalarString(v); s != "" {
							return s
						}
					}
				}
			case []any:
				for _, item := range n {
					if m, ok := item.(map[string]any); ok {
						for _, key := range aliases {
							if v, ok := m[key]; ok {
								if s := scalarString(v); s != "" {
									return s
								}
							}
						}
					}
				}
			}
		}
	}
	return ""
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return reSpace.ReplaceAllString(strings.TrimSpace(stripInvisible(x)), " ")
	case float64:
		return fmt.Sprintf("%v", x)
	case bool:
		return fmt.Sprintf("%v", x)
	case map[string]any:
		if s, ok := x["rendered"].(string); ok {
			return reSpace.ReplaceAllString(strings.TrimSpace(stripInvisible(s)), " ")
		}
		if s, ok := x["name"].(string); ok {
			return reSpace.ReplaceAllString(strings.TrimSpace(stripInvisible(s)), " ")
		}
		if u, ok := x["@id"].(string); ok {
			return strings.TrimSpace(u)
		}
	case []any:
		if len(x) > 0 {
			return scalarString(x[0])
		}
	}
	return ""
}

func rowFromMap(obj map[string]any, fields []string, ev extractEvidence) (extractRow, bool) {
	vals := map[string]string{}
	for _, f := range fields {
		if s := valueForField(obj, f); s != "" {
			vals[f] = s
		}
	}
	if len(vals) == 0 {
		return extractRow{}, false
	}
	return extractRow{Values: vals, Evidence: ev}, true
}

func dedupeRows(rows []extractRow, fields []string) []extractRow {
	seen := map[string]bool{}
	out := make([]extractRow, 0, len(rows))
	for _, r := range rows {
		key := r.Values["url"]
		if key == "" {
			key = r.Values["title"]
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// ---- Rung 2: embedded structured data ----

func jsonLDObjects(doc *html.Node) []map[string]any {
	var objs []map[string]any
	for _, s := range queryAllSafe(doc, "//script[@type='application/ld+json']") {
		text := strings.TrimSpace(nodeText(s))
		if text == "" || len(text) > 2*1024*1024 {
			continue
		}
		var v any
		if json.Unmarshal([]byte(text), &v) != nil {
			continue
		}
		appendJSONObject(&objs, v, 0)
	}
	return objs
}

func appendJSONObject(out *[]map[string]any, v any, depth int) {
	if depth > 6 || len(*out) > 400 {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		*out = append(*out, x)
		if g, ok := x["@graph"]; ok {
			appendJSONObject(out, g, depth+1)
		}
	case []any:
		for _, item := range x {
			appendJSONObject(out, item, depth+1)
		}
	}
}

func nodeIsType(obj map[string]any, want string) bool {
	raw := obj["@type"]
	t, _ := raw.(string)
	if strings.EqualFold(t, want) {
		return true
	}
	if arr, ok := raw.([]any); ok {
		for _, v := range arr {
			if strings.EqualFold(scalarString(v), want) {
				return true
			}
		}
	}
	return false
}

func rowsFromJSONLD(doc *html.Node, fields []string) []extractRow {
	var rows []extractRow
	for _, obj := range jsonLDObjects(doc) {
		if nodeIsType(obj, "ItemList") {
			if list, ok := obj["itemListElement"].([]any); ok {
				for _, item := range list {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if inner, ok := m["item"].(map[string]any); ok {
						m = inner
					}
					if r, ok := rowFromMap(m, fields, extractEvidence{Method: "json_ld", Source: "ItemList", Score: 0.95}); ok {
						rows = append(rows, r)
					}
				}
			}
			continue
		}
		for _, typ := range []string{"NewsArticle", "Article", "Product", "JobPosting"} {
			if nodeIsType(obj, typ) {
				if r, ok := rowFromMap(obj, fields, extractEvidence{Method: "json_ld", Source: typ, Score: 0.92}); ok {
					rows = append(rows, r)
				}
				break
			}
		}
	}
	return dedupeRows(rows, fields)
}

func rowsFromOpenGraph(doc *html.Node, fields []string) []extractRow {
	vals := map[string]string{}
	for _, m := range queryAllSafe(doc, "//meta[@property or @name]") {
		key := strings.ToLower(strings.TrimSpace(nodeAttr(m, "property")))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(nodeAttr(m, "name")))
		}
		content := strings.TrimSpace(nodeAttr(m, "content"))
		if content == "" {
			continue
		}
		switch {
		case strings.HasPrefix(key, "og:") || strings.HasPrefix(key, "twitter:"):
			key = strings.TrimPrefix(strings.TrimPrefix(key, "og:"), "twitter:")
			for _, f := range fields {
				for _, a := range fieldAliases[f] {
					if key == strings.ToLower(a) {
						if _, exists := vals[f]; !exists {
							vals[f] = stripInvisible(content)
						}
					}
				}
			}
		case key == "date" || key == "article:published_time":
			if _, exists := vals["date"]; !exists {
				vals["date"] = stripInvisible(content)
			}
		}
	}
	if len(vals) == 0 {
		return nil
	}
	return []extractRow{{Values: vals, Evidence: extractEvidence{Method: "opengraph", Score: 0.8}}}
}

func rowsFromNextData(doc *html.Node, fields []string) []extractRow {
	var rows []extractRow
	for _, s := range queryAllSafe(doc, "//script") {
		id := strings.ToLower(nodeAttr(s, "id"))
		typ := strings.ToLower(nodeAttr(s, "type"))
		text := strings.TrimSpace(nodeText(s))
		if !(id == "__next_data__" || id == "__nuxt__" || strings.Contains(typ, "next") || strings.HasPrefix(text, "window.__NUXT__")) {
			continue
		}
		if strings.HasPrefix(text, "window.__NUXT__") {
			text = strings.TrimSpace(strings.TrimPrefix(text, "window.__NUXT__"))
			text = strings.TrimSuffix(strings.TrimSpace(text), ";")
		}
		if len(text) > 4*1024*1024 {
			continue
		}
		var v any
		if json.Unmarshal([]byte(text), &v) != nil {
			continue
		}
		collectObjectRows(&rows, v, fields, 0)
	}
	return dedupeRows(rows, fields)
}

func collectObjectRows(rows *[]extractRow, v any, fields []string, depth int) {
	if depth > 10 || len(*rows) > 300 {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		if _, hasTitle := x["title"]; hasTitle {
			if _, hasURL := x["url"]; hasURL {
				if r, ok := rowFromMap(x, fields, extractEvidence{Method: "embedded_json", Score: 0.78}); ok {
					*rows = append(*rows, r)
				}
			}
		}
		for _, child := range x {
			collectObjectRows(rows, child, fields, depth+1)
		}
	case []any:
		for _, item := range x {
			collectObjectRows(rows, item, fields, depth+1)
		}
	}
}

// ---- Rung 3: deterministic repeated-sibling miner ----

func childSignature(n *html.Node) string {
	tag := strings.ToLower(n.Data)
	cls := ""
	for _, c := range strings.Fields(nodeAttr(n, "class")) {
		if len(c) > len(cls) {
			cls = c
		}
	}
	links := queryAllSafe(n, ".//a[@href]")
	host := ""
	if len(links) > 0 {
		if u, err := url.Parse(nodeAttr(links[0], "href")); err == nil {
			host = u.Host
		}
	}
	return tag + "|" + cls + "|" + host
}

func rowFromElement(n *html.Node, fields []string, base string, ev extractEvidence) (extractRow, bool) {
	vals := map[string]string{}
	links := queryAllSafe(n, ".//a[@href]")
	for _, f := range fields {
		switch f {
		case "title":
			for _, h := range queryAllSafe(n, ".//h1|.//h2|.//h3|.//h4") {
				if t := strings.TrimSpace(visibleNodeText(h)); utf8.RuneCountInString(t) >= 4 {
					vals["title"] = t
					break
				}
			}
			if vals["title"] == "" && len(links) > 0 {
				vals["title"] = strings.TrimSpace(visibleNodeText(links[0]))
			}
			if vals["title"] == "" {
				vals["title"] = strings.TrimSpace(visibleNodeText(n))
			}
		case "url", "image":
			if len(links) > 0 {
				vals[f] = absolute(base, nodeAttr(links[0], "href"))
			}
			if f == "image" {
				if img := htmlquery.FindOne(n, ".//img[@src]"); img != nil {
					vals["image"] = absolute(base, nodeAttr(img, "src"))
				}
			}
		case "description":
			vals[f] = strings.TrimSpace(visibleNodeText(n))
		case "date":
			for _, t := range []string{"datetime", "itemprop"} {
				for _, e := range queryAllSafe(n, ".//time|//*[@datetime]") {
					if s := strings.TrimSpace(nodeAttr(e, t)); s != "" {
						vals["date"] = s
						break
					}
				}
			}
		default:
			vals[f] = strings.TrimSpace(visibleNodeText(n))
		}
		if len(vals[f]) > 600 {
			vals[f] = truncate(vals[f], 600)
		}
	}
	if vals["title"] == "" || utf8.RuneCountInString(vals["title"]) < 4 {
		return extractRow{}, false
	}
	return extractRow{Values: vals, Evidence: ev}, true
}

func rowsFromRepeatedSiblings(doc *html.Node, fields []string, base string) []extractRow {
	type group struct {
		nodes   []*html.Node
		score   float64
		pattern string
	}
	var best group
	for _, parent := range queryAllSafe(doc, "//*") {
		buckets := map[string][]*html.Node{}
		for ch := parent.FirstChild; ch != nil; ch = ch.NextSibling {
			if ch.Type != html.ElementNode || mdSkipTags[strings.ToLower(ch.Data)] || inSemanticChrome(ch) {
				continue
			}
			sig := childSignature(ch)
			if sig == "" {
				continue
			}
			buckets[sig] = append(buckets[sig], ch)
		}
		for sig, nodes := range buckets {
			if len(nodes) < 2 {
				continue
			}
			// Article/product/listing links usually have a path deeper than a
			// navigation label. This is a generic URL-shape signal.
			deep := 0
			for _, n := range nodes {
				links := queryAllSafe(n, ".//a[@href]")
				if len(links) == 0 {
					continue
				}
				u, perr := url.Parse(nodeAttr(links[0], "href"))
				if perr != nil {
					continue
				}
				depth := 0
				for _, seg := range strings.Split(strings.Trim(u.Path, "/"), "/") {
					if seg != "" {
						depth++
					}
				}
				if depth >= 2 {
					deep++
				}
			}
			if deep < 2 {
				continue
			}
			score := float64(deep)*3 + float64(len(nodes))
			if score > best.score {
				best = group{nodes: nodes, score: score, pattern: sig}
			}
		}
	}
	if len(best.nodes) < 2 {
		return nil
	}
	var rows []extractRow
	for i, n := range best.nodes {
		ev := extractEvidence{Method: "dom_miner", Source: best.pattern, XPath: fmt.Sprintf("(%s)[%d]", best.pattern, i+1), Score: 0.6}
		if r, ok := rowFromElement(n, fields, base, ev); ok {
			rows = append(rows, r)
		}
	}
	return dedupeRows(rows, fields)
}

func scoreForRows(rows []extractRow, base float64) float64 {
	if len(rows) == 0 {
		return 0
	}
	withURL := 0
	for _, r := range rows {
		if strings.TrimSpace(r.Values["url"]) != "" {
			withURL++
		}
	}
	completeness := float64(withURL) / float64(len(rows))
	score := base + completeness*0.1
	if len(rows) >= 3 {
		score += 0.05
	}
	if score > 0.99 {
		score = 0.99
	}
	return score
}

func newExtractionResult(url string, fields []string, method string, base float64, rows []extractRow, warnings []string) extractionResult {
	if warnings == nil {
		warnings = []string{}
	}
	return extractionResult{
		URL: url, Fields: fields, Method: method,
		Confidence: scoreForRows(rows, base), Warnings: warnings,
		Rows: rows, Count: len(rows),
	}
}

// formatHeadlinesAsList keeps list_site_news's familiar output while adding
// the ladder's method/confidence so a small model knows how to judge it.
func formatHeadlinesAsList(res extractionResult, contains string, max int) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Site: %s\n", res.URL))
	sb.WriteString(fmt.Sprintf("Method: %s\n", res.Method))
	sb.WriteString(fmt.Sprintf("Confidence: %.2f\n", res.Confidence))
	dated, edited, freshest := 0, 0, time.Time{}
	for _, r := range res.Rows {
		if t, ok := parseFeedTime(r.Values["date"]); ok {
			dated++
			if r.Evidence.DateSource == "edit" {
				edited++
			}
			if t.After(freshest) {
				freshest = t
			}
		}
	}
	switch {
	case dated == 0:
		sb.WriteString("Recency: no dates declared - publisher order only (not guaranteed chronological)\n")
	case edited == dated:
		sb.WriteString(fmt.Sprintf("Recency: %d/%d page-edit times only (not publication dates), newest edit %s (%s)\n",
			dated, len(res.Rows), freshest.Format("2006-01-02"), relativeTime(freshest)))
	default:
		line := fmt.Sprintf("Recency: %d/%d dated, newest %s (%s)",
			dated, len(res.Rows), freshest.Format("2006-01-02"), relativeTime(freshest))
		if edited > 0 {
			line += fmt.Sprintf(" (%d only page-edit times)", edited)
		}
		sb.WriteString(line + "\n")
	}
	total := len(res.Rows)
	rows := res.Rows
	needle := normalizeForMatch(strings.TrimSpace(contains))
	if needle != "" {
		filtered := rows[:0]
		for _, r := range rows {
			if strings.Contains(normalizeForMatch(r.Values["title"]), needle) ||
				strings.Contains(normalizeForMatch(r.Values["url"]), needle) {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}
	if max > 0 && len(rows) > max {
		rows = rows[:max]
	}
	sb.WriteString(fmt.Sprintf("Total articles: %d\n", total))
	if len(rows) < total {
		sb.WriteString(fmt.Sprintf("Showing: %d\n", len(rows)))
	}
	for i, r := range rows {
		id := fmt.Sprintf("S%d", i+1)
		when := ""
		if t, ok := parseFeedTime(r.Values["date"]); ok {
			verb := "published"
			if r.Evidence.DateSource == "edit" {
				verb = "updated" // lastmod proves an edit, not a publication
			}
			when = " (" + verb + " " + relativeTime(t) + ")"
		}
		sb.WriteString(fmt.Sprintf("\n%s. %s%s\n   %s\n", id, r.Values["title"], when, r.Values["url"]))
		storeDetail(id, fmt.Sprintf("%s\n%s\n%s", id, r.Values["title"], r.Values["url"]))
	}
	if len(res.Warnings) > 0 {
		sb.WriteString(renderWarningsLine(res.Warnings))
	}
	sb.WriteString(fmt.Sprintf("\nnext: show_detail(id=\"S1\") or read_article(url=\"%s\")", firstRowURL(rows)))
	return sb.String()
}

func firstRowURL(rows []extractRow) string {
	if len(rows) == 0 || len(rows[0].Values) == 0 {
		return ""
	}
	return rows[0].Values["url"]
}
