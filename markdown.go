package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

var mdSkipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "form": true, "button": true,
	"input": true, "select": true, "textarea": true, "nav": true,
	"aside": true, "footer": true,
}

var reBlankLines = regexp.MustCompile(`\n{3,}`)

// isHiddenNode detects content a browser would not show. Hidden text is a
// common prompt-injection vector, so it is dropped before any model sees it.
func isHiddenNode(n *html.Node) bool {
	if n == nil || n.Type != html.ElementNode {
		return false
	}
	style := strings.ToLower(strings.ReplaceAll(nodeAttr(n, "style"), " ", ""))
	if strings.Contains(style, "display:none") || strings.Contains(style, "visibility:hidden") ||
		strings.Contains(style, "opacity:0") {
		return true
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, "hidden") {
			return true
		}
	}
	if strings.EqualFold(nodeAttr(n, "aria-hidden"), "true") {
		return true
	}
	return false
}

func isSkippedNode(n *html.Node, skip map[*html.Node]bool) bool {
	for p := n; p != nil; p = p.Parent {
		if skip[p] || isHiddenNode(p) {
			return true
		}
	}
	return false
}

func isAncestorOf(a, n *html.Node) bool {
	if a == nil || n == nil {
		return false
	}
	for p := n.Parent; p != nil; p = p.Parent {
		if p == a {
			return true
		}
	}
	return false
}

func htmlAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func collapseText(s string) string {
	return strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
}

func rawNodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == html.TextNode {
		return n.Data
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(rawNodeText(c))
	}
	return sb.String()
}

// nearRoot reports whether cand shares a nearby ancestor with any chosen root,
// i.e. the heading sits in the same article region rather than a sidebar.
func nearRoot(cand *html.Node, roots []*html.Node) bool {
	near := map[*html.Node]bool{}
	for _, r := range roots {
		d := 0
		for p := r.Parent; p != nil && d < 12; p, d = p.Parent, d+1 {
			near[p] = true
		}
	}
	for p := cand; p != nil; p = p.Parent {
		if near[p] {
			return true
		}
	}
	return false
}

// includeArticleHeading generically adds a small heading container when the
// model's chosen roots do not already contain the article's own h1/h2. It uses
// only DOM structure (heading text, container size/link density, proximity to
// the body root) - no site names or selectors.
func includeArticleHeading(doc *html.Node, roots []*html.Node) []*html.Node {
	if len(roots) == 0 {
		return roots
	}
	rootText := strings.ToLower(visibleNodeText(roots[0]))
	for _, r := range roots[1:] {
		rootText += " " + strings.ToLower(visibleNodeText(r))
	}
	heads := queryAllSafe(doc, "//h1")
	if len(heads) == 0 {
		heads = queryAllSafe(doc, "//h2")
	}
	for _, h := range heads {
		txt := strings.TrimSpace(visibleNodeText(h))
		l := utf8.RuneCountInString(txt)
		if l < 8 || l > 300 {
			continue
		}
		norm := strings.ToLower(reSpace.ReplaceAllString(txt, " "))
		if strings.Contains(rootText, norm) {
			continue // heading already covered by an include
		}
		var cand *html.Node
		for p := h.Parent; p != nil; p = p.Parent {
			tag := strings.ToLower(p.Data)
			if tag == "nav" || tag == "aside" || tag == "footer" {
				break
			}
			st := contentStats(p)
			if st.chars > 2500 || st.paragraphs > 1 || st.linkRatio > 0.25 {
				continue
			}
			if st.chars == 0 || float64(l)/float64(st.chars) < 0.5 {
				continue // container must be mostly the heading, not a site header
			}
			cand = p
			break
		}
		if cand == nil || isInsideAnyRoot(cand, roots) || !nearRoot(cand, roots) {
			continue
		}
		return append(roots, cand)
	}
	return roots
}

// isInsideAnyRoot reports whether n is a strict descendant of one of roots.
func isInsideAnyRoot(n *html.Node, roots []*html.Node) bool {
	if n == nil {
		return false
	}
	for _, r := range roots {
		if r != n && isAncestorOf(r, n) {
			return true
		}
	}
	return false
}

// sortRootsByDocumentOrder puts the heading container before the body even
// when it was discovered after the body container.
func sortRootsByDocumentOrder(doc *html.Node, roots []*html.Node) []*html.Node {
	idx := map[*html.Node]int{}
	i := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		idx[n] = i
		i++
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	sorted := append([]*html.Node(nil), roots...)
	sort.SliceStable(sorted, func(a, b int) bool { return idx[sorted[a]] < idx[sorted[b]] })
	return sorted
}

// renderMarkdownRoots renders each included node once, in order, so a separate
// headline container and body container are both kept.
func renderMarkdownRoots(roots []*html.Node, skip map[*html.Node]bool, base string) string {
	parts := make([]string, 0, len(roots))
	for _, r := range roots {
		parts = append(parts, renderMarkdown(r, skip, base))
	}
	return strings.Join(parts, "\n\n")
}

func renderMarkdown(root *html.Node, skip map[*html.Node]bool, base string) string {
	return renderNode(root, skip, base, 0)
}

func renderChildren(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(renderNode(c, skip, base, depth+1))
	}
	return sb.String()
}

func renderNode(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	if n == nil || depth > 50 || isSkippedNode(n, skip) {
		return ""
	}
	if n.Type == html.TextNode {
		s := reSpace.ReplaceAllString(n.Data, " ")
		if s != "" && !strings.HasSuffix(s, " ") && !strings.HasSuffix(s, "\n") {
			s += " " // keep adjacent inline text from gluing words together
		}
		return s
	}
	if n.Type != html.ElementNode {
		return ""
	}
	tag := strings.ToLower(n.Data)
	if mdSkipTags[tag] {
		return ""
	}
	if tag == "br" {
		return "\n"
	}
	if tag == "img" {
		src := absolute(base, htmlAttr(n, "src"))
		if src == "" || strings.HasPrefix(strings.ToLower(src), "javascript:") ||
			strings.HasPrefix(strings.ToLower(src), "data:") {
			return "" // data URIs are usually tracking pixels/placeholders
		}
		return "![" + collapseText(htmlAttr(n, "alt")) + "](" + src + ")"
	}
	if tag == "pre" {
		t := strings.Trim(rawNodeText(n), "\n")
		if strings.TrimSpace(t) == "" {
			return ""
		}
		return "```\n" + t + "\n```\n\n"
	}

	children := renderChildren(n, skip, base, depth+1)
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		level := int(tag[1] - '0')
		return strings.Repeat("#", level) + " " + t + "\n\n"
	case "p":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return t + "\n\n"
	case "div", "section", "article", "main", "figure", "figcaption", "center":
		t := strings.TrimSpace(children)
		if t == "" {
			return ""
		}
		if strings.Contains(t, "\n") {
			return t + "\n"
		}
		return t + "\n\n"
	case "blockquote":
		t := strings.TrimSpace(children)
		if t == "" {
			return ""
		}
		lines := strings.Split(t, "\n")
		for i, l := range lines {
			lines[i] = "> " + strings.TrimSpace(l)
		}
		return strings.Join(lines, "\n") + "\n\n"
	case "ul", "ol":
		return renderMarkdownList(n, tag == "ol", skip, base, depth+1)
	case "a":
		rawHref := strings.TrimSpace(htmlAttr(n, "href"))
		if strings.HasPrefix(strings.ToLower(rawHref), "javascript:") {
			return collapseText(children)
		}
		href := absolute(base, rawHref)
		text := collapseText(children)
		if href == "" {
			return text
		}
		if text == "" {
			text = href
		}
		return "[" + text + "](" + href + ")"
	case "strong", "b":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "**" + t + "**"
	case "em", "i":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "*" + t + "*"
	case "code":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "`" + t + "`"
	case "table":
		return renderMarkdownTable(n, skip, base, depth+1)
	default:
		return children
	}
}

func renderMarkdownList(n *html.Node, ordered bool, skip map[*html.Node]bool, base string, depth int) string {
	var sb strings.Builder
	i := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "li" || isSkippedNode(c, skip) {
			continue
		}
		i++
		text := collapseText(renderChildren(c, skip, base, depth+1))
		if text == "" {
			continue
		}
		prefix := "- "
		if ordered {
			prefix = fmt.Sprintf("%d. ", i)
		}
		sb.WriteString(prefix + text + "\n")
	}
	if sb.Len() == 0 {
		return ""
	}
	return sb.String() + "\n"
}

func renderMarkdownTable(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	var rows [][]string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "tr" || isSkippedNode(c, skip) {
			continue
		}
		var cells []string
		for x := c.FirstChild; x != nil; x = x.NextSibling {
			if x.Type != html.ElementNode || isSkippedNode(x, skip) {
				continue
			}
			tag := strings.ToLower(x.Data)
			if tag == "th" || tag == "td" {
				cells = append(cells, collapseText(renderChildren(x, skip, base, depth+1)))
			}
		}
		if len(cells) > 0 {
			rows = append(rows, cells)
		}
	}
	if len(rows) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, row := range rows {
		sb.WriteString("| " + strings.Join(row, " | ") + " |\n")
		if i == 0 {
			sb.WriteString("| " + strings.Repeat("--- | ", len(row)) + "\n")
		}
	}
	return sb.String() + "\n"
}

func normalizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n")) + "\n"
}

// ---------- tools ----------
