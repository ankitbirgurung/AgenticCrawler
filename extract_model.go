package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// The model is a COMPILER here: it returns a recipe once, the MCP validates
// the recipe's yield locally. A bad recipe gets exactly one retry with the
// failure reason fed back. No recursive tool calls, no brute-force loops.

type cachedRecipe struct {
	Domain   string
	Fields   string
	XPaths   []string
	Yield    int
	Created  time.Time
	LastUsed time.Time
}

const recipeTTL = 30 * time.Minute

var recipeStore = struct {
	sync.Mutex
	m map[string]cachedRecipe
}{m: map[string]cachedRecipe{}}

func recipeKey(domain, fields string) string {
	return strings.ToLower(domain) + "|" + fields
}

func getCachedRecipe(domain, fields string) (cachedRecipe, bool) {
	recipeStore.Lock()
	defer recipeStore.Unlock()
	k := recipeKey(domain, fields)
	r, ok := recipeStore.m[k]
	if !ok {
		return cachedRecipe{}, false
	}
	if time.Since(r.Created) > recipeTTL {
		delete(recipeStore.m, k)
		return cachedRecipe{}, false
	}
	r.LastUsed = time.Now()
	recipeStore.m[k] = r
	return r, true
}

func putCachedRecipe(domain, fields string, xpaths []string, yield int) {
	recipeStore.Lock()
	defer recipeStore.Unlock()
	recipeStore.m[recipeKey(domain, fields)] = cachedRecipe{
		Domain: domain, Fields: fields, XPaths: append([]string(nil), xpaths...),
		Yield: yield, Created: time.Now(), LastUsed: time.Now(),
	}
}

// evictOnYieldDrop removes a recipe whose yield collapsed, e.g. after a site
// template change. Validation still runs on every use before this check.
func evictOnYieldDrop(domain, fields string, yield int) {
	recipeStore.Lock()
	defer recipeStore.Unlock()
	k := recipeKey(domain, fields)
	r, ok := recipeStore.m[k]
	if !ok || r.Yield <= 0 {
		return
	}
	if yield*10 < r.Yield*7 {
		delete(recipeStore.m, k)
	}
}

func askModelForRecipe(pageURL, snippet string, fields []string, hint string) ([]string, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return nil, err
	}
	prompt := "OUTPUT ONLY JSON. NO EXPLANATION.\n" +
		"Design XPath patterns that select EVERY repeated item on this page (articles, products, jobs, listings, table rows).\n" +
		"Reply exactly: {\"xpaths\":[\"//pattern\"]}\n\n" +
		"Wanted fields: " + strings.Join(fields, ", ") + "\n" +
		"HTML:\n" + snippet + "\n" +
		"RULES: relative // XPath only; match the repeated items, not the page wrapper; " +
		"copy attributes exactly and close every bracket and parenthesis; " +
		"never invent positional patterns such as //article[1].\n"
	if hint != "" {
		prompt += "PREVIOUS DESIGN FAILED VALIDATION: " + hint + "\nFix that specific problem.\n"
	}
	prompt += "Answer:"
	body, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 500, "temperature": 0, "stream": true,
		"response_format": jsonSchemaFormat("article_patterns", articlePatternSchema),
	})
	if err != nil {
		return nil, fmt.Errorf("build recipe request: %w", err)
	}
	client := &http.Client{Timeout: 45 * time.Second}
	start := time.Now()
	xps, _, _, err := streamDesign(client, lmCompletionsEndpoint(), body)
	if err != nil {
		return nil, err
	}
	logf("recipe compiled: model=%s in %s, xpaths=%v", model, time.Since(start).Round(time.Millisecond), xps)
	return xps, nil
}

func validateRecipeRows(doc *html.Node, base string, fields []string, xpaths []string) ([]extractRow, error) {
	var nodes []*html.Node
	for _, raw := range xpaths {
		xp := strings.TrimSpace(raw)
		if !strings.HasPrefix(xp, "/") {
			xp = cssToXPath(xp)
		}
		if !strings.HasPrefix(xp, "//") {
			continue
		}
		ns, err := safeQueryAll(doc, xp)
		if err != nil {
			return nil, fmt.Errorf("invalid XPath %q: %w", xp, err)
		}
		nodes = append(nodes, ns...)
	}
	if len(nodes) < 2 {
		return nil, fmt.Errorf("recipe matched only %d elements; need at least 2 repeated items", len(nodes))
	}
	var rows []extractRow
	for i, n := range nodes {
		ev := extractEvidence{Method: "model_recipe", XPath: fmt.Sprintf("recipe[%d]", i+1), Score: 0.7}
		if r, ok := rowFromElement(n, fields, base, ev); ok {
			rows = append(rows, r)
		}
	}
	rows = dedupeRows(rows, fields)
	if len(rows) < 2 {
		return nil, fmt.Errorf("recipe produced only %d unique rows", len(rows))
	}
	hosts := map[string]bool{}
	titles, titled := 0, 0
	for _, r := range rows {
		if u, err := url.Parse(r.Values["url"]); err == nil {
			if u.Scheme != "http" && u.Scheme != "https" {
				return nil, fmt.Errorf("recipe produced an unusable URL scheme %q", u.Scheme)
			}
			hosts[u.Host] = true
		}
		if t := r.Values["title"]; utf8.RuneCountInString(t) >= 8 {
			titled++
		}
		titles += utf8.RuneCountInString(r.Values["title"])
	}
	if titled*2 < len(rows) {
		return nil, fmt.Errorf("recipe titles are too short to be headlines (%d/%d usable)", titled, len(rows))
	}
	if len(hosts) > 4 {
		return nil, fmt.Errorf("recipe links point to %d unrelated hosts", len(hosts))
	}
	return rows, nil
}

func rowsFromModelRecipe(doc *html.Node, pageURL, snippet string, fields []string, base string, domain string) ([]extractRow, []string, string) {
	var warnings []string
	if modelIsUnreliable() {
		p := probeModelReliability()
		return nil, []string{fmt.Sprintf("model rung skipped: adaptive probe marked model %s unreliable (%s)", p.Model, p.Note)}, ""
	}
	fieldsKey := strings.Join(fields, ",")
	if cached, ok := getCachedRecipe(domain, fieldsKey); ok {
		rows, err := validateRecipeRows(doc, base, fields, cached.XPaths)
		if err == nil {
			evictOnYieldDrop(domain, fieldsKey, len(rows))
			for i := range rows {
				rows[i].Evidence.Source = "cached recipe"
			}
			return rows, warnings, "cached_recipe"
		}
		warnings = append(warnings, "cached recipe failed re-validation: "+err.Error())
	}
	xps, err := askModelForRecipe(pageURL, snippet, fields, "")
	if err != nil {
		return nil, append(warnings, "model compiler unavailable: "+err.Error()), ""
	}
	rows, verr := validateRecipeRows(doc, base, fields, xps)
	if verr != nil {
		warnings = append(warnings, "recipe rejected: "+verr.Error())
		xps, err = askModelForRecipe(pageURL, snippet, fields, verr.Error())
		if err != nil {
			return nil, append(warnings, "model retry unavailable: "+err.Error()), ""
		}
		rows, verr = validateRecipeRows(doc, base, fields, xps)
		if verr != nil {
			return nil, append(warnings, "recipe rejected after one retry: "+verr.Error()), ""
		}
	}
	putCachedRecipe(domain, fieldsKey, xps, len(rows))
	return rows, warnings, "model_recipe"
}

// ---- Orchestrator ----

func ctxFromArgs(args map[string]any) context.Context {
	if c, ok := args["_ctx"].(context.Context); ok && c != nil {
		return c
	}
	return context.Background()
}

func preferRicherRows(current, next extractionResult) extractionResult {
	if len(next.Rows) == 0 {
		return current
	}
	coverage := 0.0
	for _, r := range next.Rows {
		full := true
		for _, f := range next.Fields {
			if strings.TrimSpace(r.Values[f]) == "" {
				full = false
				break
			}
		}
		if full {
			coverage++
		}
	}
	next.Confidence = scoreForRows(next.Rows, next.Confidence) * (0.6 + 0.4*coverage/float64(len(next.Rows)))
	// Declared recency beats raw row count: a small feed with today's pubDate
	// outranks a huge sitemap with placeholder or missing dates. A page-edit
	// (lastmod) time only proves the page was touched, so it counts half and
	// never beats a real publication time when choosing between rungs.
	dated, weight := 0, 0.0
	pubFresh, editFresh := time.Time{}, time.Time{}
	for _, r := range next.Rows {
		t, ok := parseFeedTime(r.Values["date"])
		if !ok {
			continue
		}
		dated++
		if r.Evidence.DateSource == "edit" {
			weight += 0.5
			if t.After(editFresh) {
				editFresh = t
			}
		} else {
			weight++
			if t.After(pubFresh) {
				pubFresh = t
			}
		}
	}
	if dated > 0 {
		fresh, strong := editFresh, false
		if !pubFresh.IsZero() {
			fresh, strong = pubFresh, true
		}
		next.Confidence += 0.15 + 0.25*weight/float64(len(next.Rows))
		age := time.Since(fresh)
		if age < 7*24*time.Hour {
			next.Confidence += 0.25
		} else if age < 30*24*time.Hour {
			next.Confidence += 0.1
		}
		if !strong {
			next.Confidence -= 0.1 // edit times are weaker evidence of news recency
		}
	}
	next.Confidence += math.Log1p(float64(len(next.Rows))) * 0.03
	if next.Confidence > 0.99 {
		next.Confidence = 0.99
	}
	if len(current.Rows) == 0 || next.Confidence > current.Confidence {
		return next
	}
	return current
}

func extractFromURL(rawURL string, fields []string, args map[string]any) (extractionResult, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return extractionResult{}, fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return extractionResult{}, fmt.Errorf("invalid URL %q", rawURL)
	}
	domain := parsed.Host
	staticArgs := map[string]any{"render_js": "false"}
	for k, v := range args {
		staticArgs[k] = v
	}
	staticArgs["render_js"] = "false"
	page, finalURL, warnings, err := fetchRenderedPage(u, staticArgs)
	if err != nil {
		return extractionResult{}, fmt.Errorf("could not fetch %s: %w%s", u, err, renderWarningsLine(warnings))
	}
	base := parsed.Scheme + "://" + parsed.Host
	doc, err := parseHTML(page)
	if err != nil {
		return extractionResult{}, fmt.Errorf("HTML parse failed: %w", err)
	}
	snippet := contentSnippet(page, 3500)

	ctx := ctxFromArgs(args)
	listMode := args["_list_mode"] == true
	var best extractionResult
	candidates := []extractionResult{
		newExtractionResult(u, fields, "cms_json", 0.93, func() []extractRow {
			r, w := rowsFromDeclaredJSON(ctx, doc, finalURL, fields)
			warnings = append(warnings, w...)
			return r
		}(), nil),
		newExtractionResult(u, fields, "feed", 0.9, func() []extractRow {
			r, w := rowsFromDeclaredFeed(ctx, doc, finalURL, fields)
			warnings = append(warnings, w...)
			return r
		}(), nil),
		newExtractionResult(u, fields, "sitemap", 0.85, func() []extractRow {
			r, w := rowsFromSitemapURLs(ctx, finalURL, fields)
			warnings = append(warnings, w...)
			return r
		}(), nil),
		newExtractionResult(u, fields, "json_ld", 0.92, rowsFromJSONLD(doc, fields), nil),
		newExtractionResult(u, fields, "embedded_json", 0.78, rowsFromNextData(doc, fields), nil),
		newExtractionResult(u, fields, "dom_miner", 0.6, rowsFromRepeatedSiblings(doc, fields, base), nil),
	}
	if !listMode {
		candidates = append(candidates, newExtractionResult(u, fields, "opengraph", 0.8, rowsFromOpenGraph(doc, fields), nil))
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return extractionResult{}, err
		}
		best = preferRicherRows(best, c)
	}
	if len(best.Rows) > 0 {
		// A page-level declared publication date is valid evidence for every row
		// on that page, including rows mined from its DOM.
		if pageDate := declaredPageDate(doc); pageDate != "" {
			for i := range best.Rows {
				if strings.TrimSpace(best.Rows[i].Values["date"]) == "" {
					best.Rows[i].Values["date"] = pageDate
				}
			}
		}
		best.Warnings = append(best.Warnings, warnings...)
		return best, nil
	}

	// Rung 4: model compiler, validated locally with one retry.
	if err := ctx.Err(); err != nil {
		return extractionResult{}, err
	}
	rows, mWarnings, method := rowsFromModelRecipe(doc, finalURL, snippet, fields, base, domain)
	warnings = append(warnings, mWarnings...)
	if len(rows) > 0 {
		res := newExtractionResult(u, fields, method, 0.7, rows, warnings)
		return res, nil
	}

	// Rung 5: Goja rendering, then re-run the no-model rungs on the new DOM.
	jsArgs := map[string]any{}
	for k, v := range args {
		jsArgs[k] = v
	}
	jsArgs["render_js"] = "true"
	jsPage, _, jsWarnings, err := fetchRenderedPage(u, jsArgs)
	warnings = append(warnings, jsWarnings...)
	if err == nil && jsPage != page {
		jsDoc, perr := parseHTML(jsPage)
		if perr == nil {
			for _, c := range []extractionResult{
				newExtractionResult(u, fields, "json_ld+js", 0.9, rowsFromJSONLD(jsDoc, fields), nil),
				newExtractionResult(u, fields, "dom_miner+js", 0.58, rowsFromRepeatedSiblings(jsDoc, fields, base), nil),
			} {
				best = preferRicherRows(best, c)
			}
			if len(best.Rows) > 0 {
				best.Warnings = append(best.Warnings, warnings...)
				return best, nil
			}
		}
	} else if err != nil {
		warnings = append(warnings, "JS render failed: "+err.Error())
	}
	if warnings == nil {
		warnings = []string{}
	}
	return extractionResult{
		URL: u, Fields: fields, Method: "failed", Confidence: 0,
		Warnings: append(warnings, "no extraction rung produced usable rows"),
		Rows:     []extractRow{}, Count: 0,
	}, nil
}

func formatExtractionAsJSON(res extractionResult, max int) string {
	if max > 0 && len(res.Rows) > max {
		res.Rows = res.Rows[:max]
		res.Count = len(res.Rows)
	}
	for i := range res.Rows {
		id := fmt.Sprintf("R%d", i+1)
		res.Rows[i].ID = id
		storeDetail(id, fmt.Sprintf("%s\n%s\n%s", id, res.Rows[i].Values["title"], res.Rows[i].Values["url"]))
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return "{\"error\":\"could not serialize extraction\"}"
	}
	return string(b)
}
