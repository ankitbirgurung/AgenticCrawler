package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

func renderWarningsLine(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	return "\nrender_warnings: " + strings.Join(warnings, " | ")
}

func fetchRenderedPage(rawURL string, args map[string]any) (string, string, []string, error) {
	body, finalURL, probe, warnings, err := renderPageDetailed(rawURL, pageRenderOptionsFromArgs(args))
	if err != nil {
		return "", "", warnings, err
	}
	logf("page probe: candidates=%d scripts=%d shell=%v", probe.Candidates, probe.Scripts, probe.ShellLike)
	return body, finalURL, warnings, nil
}

// cleanSnippet strips scripts/styles/comments, then centers the returned
// window on the first headline markup (<h1>..<h4>) so inkling always sees a
// real article item instead of the page head/nav.
func cleanSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	start := 0
	best := -1
	for _, tag := range []string{"<h1", "<h2", "<h3", "<h4"} {
		if i := strings.Index(s, tag); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best > 500 {
		start = best - 500
	}
	if start > 0 {
		s = s[start:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

// articleSnippet centers the design prompt on a real article-like link rather
// than the first heading (which is often a site header/navigation on portals).
func articleSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	idx := -1
	for _, m := range reArticleLink.FindAllStringSubmatchIndex(s, -1) {
		if len(m) < 6 {
			continue
		}
		txt := strings.TrimSpace(reSpace.ReplaceAllString(mustStripTags(s[m[4]:m[5]]), " "))
		if utf8.RuneCountInString(txt) < 12 {
			continue
		}
		idx = m[0]
		break
	}
	if idx < 0 {
		return cleanSnippet(page, max)
	}
	if idx > 500 {
		s = s[idx-500:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

func mustStripTags(s string) string {
	doc, err := parseHTML("<div>" + s + "</div>")
	if err != nil {
		return s
	}
	return htmlquery.InnerText(doc)
}

// pickLoadedModel returns the model to use for design probes: the
// INKLING_MCP_MODEL env var if set, otherwise the first LLM the user has

func extractXPaths(content string) []string {
	// Structured output gives us a clean JSON object; parse it first.
	var strict struct {
		XPaths []string `json:"xpaths"`
		XPath  string   `json:"xpath"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &strict); err == nil {
		if len(strict.XPaths) > 0 {
			return cleanXPathList(strict.XPaths)
		}
		if strings.TrimSpace(strict.XPath) != "" {
			return []string{strings.TrimSpace(strict.XPath)}
		}
	}
	// Fallback scanner for older/repeating models that wrap JSON in prose.
	// fragile here because XPath predicates legitimately contain brackets.
	if i := strings.Index(content, `"xpaths"`); i >= 0 {
		start := strings.Index(content[i:], "[")
		if start >= 0 {
			start += i
			var arr []string
			var cur strings.Builder
			inString, escaped := false, false
			for j := start + 1; j < len(content); j++ {
				c := content[j]
				if inString {
					if escaped {
						cur.WriteByte(c)
						escaped = false
						continue
					}
					if c == '\\' {
						escaped = true
						continue
					}
					if c == '"' {
						arr = append(arr, cur.String())
						cur.Reset()
						inString = false
						continue
					}
					cur.WriteByte(c)
					continue
				}
				if c == '"' {
					inString = true
					cur.Reset()
					continue
				}
				if c == ']' {
					return cleanXPathList(arr)
				}
			}
		}
	}
	if xp := extractXPath(content); xp != "" {
		return []string{xp}
	}
	return nil
}

func normalizeForMatch(s string) string {
	return strings.TrimSpace(strings.ToLower(reNonWord.ReplaceAllString(s, " ")))
}

func cleanXPathList(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		xp := strings.TrimSpace(raw)
		if xp == "" || seen[xp] {
			continue
		}
		seen[xp] = true
		out = append(out, xp)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

func extractXPath(content string) string {
	if m := reXPathKey.FindStringSubmatch(content); m != nil {
		return strings.TrimSpace(m[1])
	}
	// JSON block without the key regex (multi-line) fallback
	if m := reJSON.FindString(content); m != "" {
		var obj struct {
			XPath string `json:"xpath"`
		}
		if err := json.Unmarshal([]byte(m), &obj); err == nil && obj.XPath != "" {
			return strings.TrimSpace(obj.XPath)
		}
	}
	return ""
}

// cssToXPath is a safety net: converts simple CSS selectors to XPath
// (//article//h2 a -> //article//h2//a, .class -> *[@class='class']).
func cssToXPath(sel string) string {
	sel = strings.TrimSpace(sel)
	if strings.HasPrefix(sel, "/") || strings.HasPrefix(sel, ".//") {
		return sel
	}
	if i := strings.Index(sel, ","); i > 0 {
		sel = sel[:i]
	}
	parts := strings.Fields(sel)
	if len(parts) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		child := false
		if strings.HasPrefix(p, ">") {
			child = true
			p = p[1:]
		}
		if child && sb.Len() > 0 {
			sb.WriteString("/")
		} else {
			sb.WriteString("//")
		}
		sb.WriteString(cssStep(p))
	}
	return sb.String()
}

func cssStep(p string) string {
	// tag
	tag := "*"
	i := 0
	for i < len(p) && (isAlphaNum(p[i]) || p[i] == '-' || p[i] == '_') {
		i++
	}
	if i > 0 {
		tag = p[:i]
		if tag == "*" {
			tag = "*"
		}
	}
	p = p[i:]
	var conds []string
	for len(p) > 0 {
		switch p[0] {
		case '.':
			j := 1
			for j < len(p) && (isAlphaNum(p[j]) || p[j] == '-' || p[j] == '_') {
				j++
			}
			if j > 1 {
				conds = append(conds, fmt.Sprintf("contains(concat(' ', normalize-space(@class), ' '), ' %s ')", p[1:j]))
			}
			p = p[j:]
		case '#':
			j := 1
			for j < len(p) && (isAlphaNum(p[j]) || p[j] == '-' || p[j] == '_') {
				j++
			}
			if j > 1 {
				conds = append(conds, fmt.Sprintf("@id='%s'", p[1:j]))
			}
			p = p[j:]
		case '[':
			end := strings.IndexByte(p, ']')
			if end < 0 {
				p = ""
				break
			}
			inner := p[1:end]
			if eq := strings.Index(inner, "="); eq > 0 {
				val := strings.Trim(inner[eq+1:], `"'`)
				conds = append(conds, fmt.Sprintf("@%s='%s'", strings.TrimSpace(inner[:eq]), val))
			} else {
				conds = append(conds, "@"+strings.TrimSpace(inner))
			}
			p = p[end+1:]
		default:
			p = p[1:]
		}
	}
	if len(conds) == 0 {
		return tag
	}
	return tag + "[" + strings.Join(conds, " and ") + "]"
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// expandCandidates returns xp plus "mirrored" variants for the common mistake
// of guessing the wrong nesting direction, e.g. "//h3/a" -> "//a[ancestor::h3]".
func expandCandidates(xp string) []string {
	out := []string{xp}
	for _, branch := range strings.Split(xp, "|") {
		branch = strings.TrimSpace(branch)
		if !strings.HasPrefix(branch, "//") {
			continue
		}
		steps := strings.Split(branch, "/")
		// steps[0] is "" (leading //); need at least //tag/tag
		if len(steps) < 3 {
			continue
		}
		headTag := stepTag(steps[1])
		tail := steps[len(steps)-1]
		tailTag := stepTag(tail)
		if headTag == "" || tailTag != "a" || headTag == "a" {
			continue
		}
		mirror := fmt.Sprintf("//a[ancestor::%s]", headTag)
		out = append(out, mirror)
		_ = tail
	}
	return out
}

func stepTag(step string) string {
	i := 0
	for i < len(step) && isAlphaNum(step[i]) {
		i++
	}
	return step[:i]
}

func scrapeSite(rawURL string, contains string, max int, args map[string]any) (string, error) {
	t0 := time.Now()
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}

	// No page cache: every scrape fetches the site fresh.
	page, finalURL, warnings, err := fetchRenderedPage(u, args)
	if err != nil {
		return "", fmt.Errorf("could not fetch %s: %w%s", u, err, renderWarningsLine(warnings))
	}

	base := finalURL
	if parsed, e := url.Parse(finalURL); e == nil {
		base = parsed.Scheme + "://" + parsed.Host
	}

	doc, err := parseHTML(page)
	if err != nil {
		return "", fmt.Errorf("HTML parse failed: %v", err)
	}
	candidate := headlineCandidateCount(doc)
	examples := articleExamples(doc, 2)
	exampleMarkup := strings.Join(examples, "\n---\n")
	snippet := exampleMarkup
	if snippet == "" {
		snippet = articleSnippet(page, 1200)
	}
	logf("headline candidates on page: %d, examples=%d", candidate, len(examples))

	type hit struct{ title, url string }
	extractHits := func(nodes []*html.Node) []hit {
		seen := map[string]int{}
		var hits []hit
		for _, n := range nodes {
			a := n
			if !hasAttr(a, "href") {
				a = htmlquery.FindOne(n, ".//a[@href]")
			}
			if a == nil {
				// The key may have selected the headline INSIDE the link
				// (e.g. //a/h3): walk up a few levels to the enclosing <a>.
				p := n.Parent
				for depth := 0; p != nil && p.Type == html.ElementNode && depth < 3; depth++ {
					if hasAttr(p, "href") {
						a = p
						break
					}
					p = p.Parent
				}
			}
			if a == nil {
				continue
			}
			href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
			text := visibleText(a)
			if href == "" || text == "" {
				continue
			}
			abs := absolute(base, href)
			if idx, ok := seen[abs]; ok {
				if utf8.RuneCountInString(text) > utf8.RuneCountInString(hits[idx].title) {
					hits[idx].title = text
				}
				continue
			}
			seen[abs] = len(hits)
			hits = append(hits, hit{title: text, url: abs})
		}
		return hits
	}

	// Merge results from multiple AI-designed patterns; dedupe by URL and keep
	// the longest (most complete) title seen for that URL.
	mergeHits := func(dst, src []hit) []hit {
		idx := map[string]int{}
		for i, h := range dst {
			idx[h.url] = i
		}
		for _, h := range src {
			if i, ok := idx[h.url]; ok {
				if utf8.RuneCountInString(h.title) > utf8.RuneCountInString(dst[i].title) {
					dst[i].title = h.title
				}
				continue
			}
			idx[h.url] = len(dst)
			dst = append(dst, h)
		}
		return dst
	}

	var xp string
	var nodes []*html.Node
	var hits []hit
	var qerr error

	// One structured design answer. If it cannot describe the page, fail clearly
	// instead of retrying or trying other tools.
	key, derr := designKeyWithInkling(finalURL, snippet)
	if derr != nil {
		return "", derr
	}
	patterns := key.XPaths
	if len(patterns) == 0 {
		return "", fmt.Errorf("model returned no extraction patterns")
	}
	var valid []string
	var firstErr error
	var lastNodes []*html.Node
	for _, raw := range patterns {
		x := strings.TrimSpace(raw)
		if !strings.HasPrefix(x, "/") {
			x = cssToXPath(x)
		}
		if x == "" || strings.HasPrefix(x, "/html") ||
			(strings.HasPrefix(x, "/") && !strings.HasPrefix(x, "//")) {
			continue
		}
		ns, perr := safeQueryAll(doc, x)
		if perr != nil {
			if firstErr == nil {
				firstErr = perr
			}
			continue
		}
		if len(ns) == 0 {
			continue
		}
		lastNodes = ns
		valid = append(valid, x)
		hits = mergeHits(hits, extractHits(ns))
	}
	if len(valid) == 0 {
		if firstErr != nil {
			return "", fmt.Errorf("all model patterns were invalid XPath: %w", firstErr)
		}
		return "", fmt.Errorf("all model patterns matched zero elements")
	}
	xp = strings.Join(valid, " | ")
	nodes, qerr = lastNodes, firstErr
	logf("design: %d valid patterns, union=%d articles", len(valid), len(hits))

	if len(nodes) == 0 {
		if qerr != nil {
			return "", fmt.Errorf("selector %q is invalid XPath: %v", xp, qerr)
		}
		return "", fmt.Errorf("selector %q matched 0 elements after retry", xp)
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("selector %q matched %d elements, but none had a usable headline link (text + href) - the page may be JS-rendered or login-walled", xp, len(nodes))
	}

	totalArticles := len(hits)
	contains = strings.TrimSpace(contains)
	if contains != "" {
		needle := normalizeForMatch(contains)
		filtered := make([]hit, 0, len(hits))
		for _, h := range hits {
			if strings.Contains(normalizeForMatch(h.title), needle) || strings.Contains(normalizeForMatch(h.url), needle) {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
		logf("contains=%q filtered %d -> %d articles", contains, totalArticles, len(hits))
	}
	if max > 0 && len(hits) > max {
		hits = hits[:max]
		logf("max_results=%d truncated to %d articles", max, len(hits))
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Site: %s\n", finalURL))
	sb.WriteString(fmt.Sprintf("Extraction key (xpath): %s\n", xp))
	sb.WriteString(fmt.Sprintf("Total articles: %d\n", totalArticles))
	if len(hits) < totalArticles {
		sb.WriteString(fmt.Sprintf("Showing: %d\n", len(hits)))
	}
	for i, h := range hits {
		sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", i+1, h.title, h.url))
	}
	logf("list_site_news done: %d articles in %s", len(hits), time.Since(t0).Round(time.Millisecond))
	return sb.String() + renderWarningsLine(warnings), nil
}

// visibleText returns the human-readable headline of a link, preferring
// elements explicitly marked as a headline and stripping script/style noise.
func visibleText(n *html.Node) string {
	if h := htmlquery.FindOne(n, ".//*[@data-editable='headline']"); h != nil {
		if t := strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(h), " ")); t != "" {
			return t
		}
	}
	if h := htmlquery.FindOne(n, ".//*[contains(@class,'headline')]"); h != nil {
		if t := strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(h), " ")); t != "" {
			return t
		}
	}
	var b bytes.Buffer
	_ = html.Render(&b, n)
	s := reScript.ReplaceAllString(b.String(), " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	d, err := parseHTML(s)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(d), " "))
}

// articleExamples returns outerHTML samples from the most repeated structural
// groups of links on the page. This is generic DOM evidence, not a selector list.
func articleExamples(doc *html.Node, limit int) []string {
	anchors, err := htmlquery.QueryAll(doc, "//a[@href]")
	if err != nil {
		return nil
	}
	type group struct {
		nodes []*html.Node
		chars int
	}
	groups := map[string]*group{}
	for _, a := range anchors {
		href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
		lh := strings.ToLower(href)
		text := visibleText(a)
		if href == "" || lh == "#" || strings.HasPrefix(lh, "javascript:") ||
			strings.HasPrefix(lh, "mailto:") || utf8.RuneCountInString(text) < 12 ||
			inSemanticChrome(a) {
			continue
		}
		sig := linkSignature(a)
		if sig == "" {
			continue
		}
		g := groups[sig]
		if g == nil {
			g = &group{}
			groups[sig] = g
		}
		g.nodes = append(g.nodes, a)
		g.chars += utf8.RuneCountInString(text)
	}

	var ranked []*group
	for _, g := range groups {
		if len(g.nodes) >= 3 {
			ranked = append(ranked, g)
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		ai, aj := ranked[i].chars/len(ranked[i].nodes), ranked[j].chars/len(ranked[j].nodes)
		if ai != aj {
			return ai > aj
		}
		return len(ranked[i].nodes) > len(ranked[j].nodes)
	})

	var out []string
	for _, g := range ranked {
		if len(out) >= limit {
			break
		}
		a := g.nodes[0]
		var b bytes.Buffer
		card := a
		for p := a.Parent; p != nil; p = p.Parent {
			if p.Type == html.ElementNode && strings.EqualFold(p.Data, "article") {
				card = p
				break
			}
		}
		_ = html.Render(&b, card)
		out = append(out, cutString(b.String(), 600))
	}
	return out
}

func inSemanticChrome(n *html.Node) bool {
	for p := n; p != nil; p = p.Parent {
		if p.Type != html.ElementNode {
			continue
		}
		switch strings.ToLower(p.Data) {
		case "nav", "header", "footer", "aside":
			return true
		}
		if strings.EqualFold(nodeAttr(p, "role"), "navigation") {
			return true
		}
	}
	return false
}

// linkSignature builds a short structural signature from the link's ancestors
// (tags + literal class attributes). It contains no site-specific vocabulary.
func linkSignature(a *html.Node) string {
	p := a.Parent
	if p == nil {
		return ""
	}
	parts := []string{}
	for i := 0; p != nil && p.Type == html.ElementNode && i < 2; i++ {
		parts = append([]string{fmt.Sprintf("%s[%s]", strings.ToLower(p.Data), strings.TrimSpace(nodeAttr(p, "class")))}, parts...)
		p = p.Parent
	}
	return strings.Join(parts, "/")
}

func headlineCandidateCount(doc *html.Node) int {
	anchors, err := htmlquery.QueryAll(doc, "//a[@href]")
	if err != nil {
		return 0
	}
	n := 0
	for _, a := range anchors {
		href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
		lh := strings.ToLower(href)
		if href == "" || lh == "#" || strings.HasPrefix(lh, "javascript:") || strings.HasPrefix(lh, "mailto:") {
			continue
		}
		if utf8.RuneCountInString(visibleText(a)) >= 12 {
			n++
		}
	}
	return n
}

// tryCandidates runs xp plus its mirrored variants and returns the first
// variant that matches at least one element.
func tryCandidates(doc *html.Node, xp string) ([]*html.Node, error) {
	var lastErr error
	for _, cand := range expandCandidates(xp) {
		nodes, err := safeQueryAll(doc, cand)
		if err != nil {
			lastErr = err
			continue
		}
		if len(nodes) > 0 {
			return nodes, nil
		}
	}
	return nil, lastErr
}

type contentDesign struct {
	Includes []string
	Excludes []string
}

// extractContentDesign parses the structured include/exclude arrays. Legacy
// string replies are accepted only as single-element lists.
func extractContentDesign(content string) (contentDesign, bool) {
	trimmed := strings.TrimSpace(content)
	var arr struct {
		Include []string `json:"include"`
		Exclude []string `json:"exclude"`
	}
	if err := json.Unmarshal([]byte(trimmed), &arr); err == nil && len(arr.Include) > 0 {
		return contentDesign{Includes: arr.Include, Excludes: arr.Exclude}, true
	}
	var legacy struct {
		Include string `json:"include"`
		Exclude string `json:"exclude"`
	}
	if err := json.Unmarshal([]byte(trimmed), &legacy); err == nil && strings.TrimSpace(legacy.Include) != "" {
		return contentDesign{Includes: []string{legacy.Include}, Excludes: []string{legacy.Exclude}}, true
	}
	return contentDesign{}, false
}

// contentSnippet centers the prompt window on semantic content containers
// (<article>/<main>) when present, otherwise on a top-level heading. This is
// generic HTML semantics, not a site-specific selector.
func contentSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	idx := -1
	for _, tag := range []string{"<article", "<main", "<h1", "<h2", "<h3"} {
		if i := strings.Index(s, tag); i >= 0 {
			idx = i
			break
		}
	}
	if idx > 200 {
		s = s[idx-200:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

// visibleNodeText collects only human-visible text, skipping scripts/styles.

func designContentKey(pageURL, snippet string, candidates []string, childEvidence string) (contentDesign, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return contentDesign{}, err
	}

	prompt := "OUTPUT ONLY JSON. NO EXPLANATION.\n" +
		"Design XPath include/exclude for the MAIN CONTENT of this webpage as Markdown. " +
		"Reply exactly: {\"include\":[\"//XPath\"],\"exclude\":[]}. " +
		"include MUST be a non-empty ARRAY of relative XPaths starting with //; use multiple array elements instead of joining with |. " +
		"Choose from CANDIDATE CONTAINERS when possible (do not invent //article if it is not listed). exclude is an array and may be empty. " +
		"Exclude navigation, related stories, comments, ads and sidebars. " +
		"Prefer the narrowest container that contains the whole article body, not a layout/grid wrapper; a smaller candidate that excludes related stories is better than a larger column. " +
		"Prefer high prose % and low link density; avoid wrappers that mix many links/nav/footer with the article. " +
		"Exclude patterns must select descendants INSIDE an included container, never a container itself or its ancestors. " +
		"Use CHILD EVIDENCE: do not exclude a child that contains article prose (high text chars); exclude only small/clearly non-content children. " +
		"Return candidate XPaths exactly as written, with balanced brackets and parentheses. " +
		"Never invent positional XPaths such as //article[1]: that means an article that is the FIRST CHILD of its parent, often a teaser card, not the first article on the page. " +
		"Copy a listed candidate verbatim; never replace it with a shorter variant.\n" +
		"CANDIDATE CONTAINERS (pick include from these when possible):\n" + strings.Join(candidates, "\n") + "\n" +
		childEvidence + "\nHTML:\n" + snippet + "\nAnswer:"

	body, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 700, "temperature": 0, "stream": true,
		"response_format": jsonSchemaFormat("content_patterns", contentPatternSchema),
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("build design request: %w", err)
	}
	client := &http.Client{Timeout: 45 * time.Second}
	start := time.Now()
	content, finish, err := streamUntil(client, lmCompletionsEndpoint(), body, func(s string) bool {
		_, ok := extractContentDesign(s)
		return ok
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("content design failed: %w", err)
	}
	d, ok := extractContentDesign(content)
	if !ok {
		return contentDesign{}, fmt.Errorf("model returned no include/exclude JSON (finish=%s): %s", finish, truncate(content, 200))
	}
	if len(d.Includes) == 0 || strings.TrimSpace(d.Includes[0]) == "" ||
		!strings.HasPrefix(strings.TrimSpace(d.Includes[0]), "//") {
		return contentDesign{}, fmt.Errorf("model returned an unusable include XPath (finish=%s): %s", finish, truncate(content, 200))
	}
	logf("content design: model=%s in %s, include=%v exclude=%v", model, time.Since(start).Round(time.Millisecond), d.Includes, d.Excludes)
	return d, nil
}

// pageToMarkdown fetches a page, asks the loaded model for a content container
// (and exclusions), and renders just that content as Markdown. No cache.
// deterministicArticleMD is the model-free content rung: the highest-scoring
// prose container. It is used when the model is weak or its design fails local
// validation. No selectors are stored or retried.
func deterministicArticleMD(doc *html.Node, base, finalURL string) (string, bool) {
	node, st := bestContentNode(doc)
	if node == nil || st.chars < 400 {
		return "", false
	}
	md := normalizeMarkdown(renderMarkdown(node, map[*html.Node]bool{}, base))
	if len([]rune(strings.TrimSpace(md))) < 120 {
		return "", false
	}
	meta := pageMetadataBlock(doc, finalURL, md)
	return fmt.Sprintf("method: dom_content\nconfidence: 0.60\n%s\n%s", meta, md), true
}

func pageFallback(doc *html.Node, base, finalURL string, warnings []string, cause error) (string, error) {
	if md, ok := deterministicArticleMD(doc, base, finalURL); ok {
		warnings = append(warnings, "model design failed: "+cause.Error())
		return md + renderWarningsLine(warnings), nil
	}
	return "", fmt.Errorf("%w%s", cause, renderWarningsLine(warnings))
}

func pageToMarkdown(rawURL string, args map[string]any) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	page, finalURL, warnings, err := fetchRenderedPage(u, args)
	if err != nil {
		return "", fmt.Errorf("could not fetch %s: %w%s", u, err, renderWarningsLine(warnings))
	}
	base := finalURL
	if parsed, e := url.Parse(finalURL); e == nil {
		base = parsed.Scheme + "://" + parsed.Host
	}
	doc, err := parseHTML(page)
	if err != nil {
		return "", fmt.Errorf("HTML parse failed: %w", err)
	}
	snippet := contentSnippet(page, 3500)

	// Cheap rungs first: if the page declares its article body as JSON-LD or
	// CMS JSON, no model design is needed.
	if md, method, confidence, swarnings := structuredArticle(ctxFromArgs(args), doc, finalURL, base); md != "" {
		warnings = append(warnings, swarnings...)
		meta := pageMetadataBlock(doc, finalURL, md)
		md = fmt.Sprintf("method: %s\nconfidence: %.2f\n%s\n%s", method, confidence, meta, md)
		return md + renderWarningsLine(warnings), nil
	}

	// Adaptive mode: for a model that fails JSON reliably, use the deterministic
	// DOM content miner instead of asking it for XPaths at all.
	if modelIsWeak() {
		if md, ok := deterministicArticleMD(doc, base, finalURL); ok {
			p := probeModel()
			warnings = append(warnings, "model rung skipped: adaptive probe marked model "+p.Model+" unreliable")
			return md + renderWarningsLine(warnings), nil
		}
	}

	// One structured design answer. If it is unusable, report failure rather
	// than asking the model again or trying other tools.
	candidates := contentCandidates(doc, 18)
	childEvidence := contentChildEvidence(doc, candidates, 4, 8)
	d, derr := designContentKey(finalURL, snippet, candidates, childEvidence)
	if derr != nil {
		return pageFallback(doc, base, finalURL, warnings, derr)
	}
	var allNodes []*html.Node
	var includeExprs []string
	for _, raw := range d.Includes {
		xp := strings.TrimSpace(raw)
		if !strings.HasPrefix(xp, "/") {
			xp = strings.TrimSpace(cssToXPath(xp))
		}
		if xp == "" || strings.HasPrefix(xp, "//body") || strings.HasPrefix(xp, "//html") {
			continue
		}
		ns, qerr := safeQueryAll(doc, xp)
		if qerr != nil {
			return pageFallback(doc, base, finalURL, warnings, fmt.Errorf("include XPath %q is invalid: %w", xp, qerr))
		}
		if len(ns) == 0 {
			continue
		}
		allNodes = append(allNodes, ns...)
		includeExprs = append(includeExprs, xp)
	}
	if len(allNodes) == 0 {
		return pageFallback(doc, base, finalURL, warnings, fmt.Errorf("model include XPaths matched no elements"))
	}
	// Render the most substantial included container. Extra includes from the
	// model are not blindly unioned: a wide layout wrapper or category widget
	// would dilute the article. The article heading is added generically below.
	root := allNodes[0]
	bestLen := -1
	for _, n := range allNodes {
		if l := utf8.RuneCountInString(strings.TrimSpace(visibleNodeText(n))); l > bestLen {
			bestLen, root = l, n
		}
	}
	// MCP quality gate: if a structurally better prose container exists, prefer
	// it over a model-picked teaser/header block. This is local validation of
	// the design - no model retry, no site-specific selector list.
	if best, bs := bestContentNode(doc); best != nil && bs.paragraphs >= 2 {
		if contentScore(bs) > contentScore(contentStats(root))+400 {
			logf("content design rejected low-prose container; using best generic candidate")
			root = best
		}
	}
	roots := sortRootsByDocumentOrder(doc, includeArticleHeading(doc, []*html.Node{root}))
	totalLen := 0
	for _, r := range roots {
		totalLen += utf8.RuneCountInString(strings.TrimSpace(nodeText(r)))
	}
	skippedText := 0
	skip := map[*html.Node]bool{}
	var excludeExprs []string
	for _, raw := range d.Excludes {
		xp := strings.TrimSpace(raw)
		if xp == "" {
			continue
		}
		if !strings.HasPrefix(xp, "/") {
			xp = strings.TrimSpace(cssToXPath(xp))
		}
		if !strings.HasPrefix(xp, "//") {
			continue
		}
		if xs, xerr := safeQueryAll(doc, xp); xerr == nil {
			used := false
			for _, x := range xs {
				if !isInsideAnyRoot(x, roots) {
					continue // exclude must be a strict descendant of an include
				}
				counted := false // avoid counting nested exclusions twice
				for p := x.Parent; p != nil; p = p.Parent {
					if skip[p] {
						counted = true
						break
					}
				}
				if !counted {
					skippedText += utf8.RuneCountInString(strings.TrimSpace(nodeText(x)))
				}
				skip[x] = true
				used = true
			}
			if used {
				excludeExprs = append(excludeExprs, xp)
			}
		}
	}
	if totalLen > 0 && skippedText*5 > totalLen {
		return pageFallback(doc, base, finalURL, warnings, fmt.Errorf("exclude patterns %v would remove %d of %d text chars; refusing clipped content",
			excludeExprs, skippedText, totalLen))
	}
	md := normalizeMarkdown(renderMarkdownRoots(roots, skip, base))
	mdLen := utf8.RuneCountInString(strings.TrimSpace(md))
	if mdLen < 120 {
		return pageFallback(doc, base, finalURL, warnings, fmt.Errorf("include XPaths %v produced almost no readable text", includeExprs))
	}
	logf("page_to_markdown: %d chars from %s (include=%v exclude=%v)", mdLen, finalURL, includeExprs, excludeExprs)
	meta := pageMetadataBlock(doc, finalURL, md)
	md = fmt.Sprintf("method: model_xpath\nconfidence: %.2f\n%s\n%s", 0.55, meta, md)
	return md + renderWarningsLine(warnings), nil
}
