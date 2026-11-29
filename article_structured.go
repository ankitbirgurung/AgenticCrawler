package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

// structuredArticle uses rungs 1-2 of the ladder for article bodies: CMS JSON
// and JSON-LD. It runs before the model and returns empty when unavailable.
func structuredArticle(ctx context.Context, doc *html.Node, pageURL, base string) (string, string, float64, []string) {
	var warnings []string

	// JSON-LD articleBody is often plain text or a short HTML fragment.
	for _, obj := range jsonLDObjects(doc) {
		for _, typ := range []string{"NewsArticle", "Article", "BlogPosting"} {
			if !nodeIsType(obj, typ) {
				continue
			}
			raw := ""
			for _, key := range []string{"articleBody", "description"} {
				if s := scalarString(obj[key]); s != "" {
					raw = s
					break
				}
			}
			if raw == "" {
				continue
			}
			md := htmlToMarkdown(raw, base)
			// JSON-LD often carries only a teaser description. Do not let that
			// replace a real article body; fall back to the model instead.
			if len([]rune(strings.TrimSpace(md))) >= 500 {
				return md, "json_ld", 0.9, warnings
			}
		}
	}

	// CMS JSON representation declared by the page (WordPress REST, etc.).
	for _, apiURL := range declaredJSONLinks(doc, pageURL) {
		body, status, err := politeGet(ctx, apiURL, map[string]string{"Accept": "application/json"}, 4*1024*1024)
		if err != nil || status != 200 {
			warnings = append(warnings, fmt.Sprintf("cms json %s: HTTP %d / %v", apiURL, status, err))
			continue
		}
		var v any
		if json.Unmarshal(body, &v) != nil {
			continue
		}
		if md := articleBodyFromJSON(v, base); md != "" {
			return md, "cms_json", 0.93, warnings
		}
	}
	return "", "", 0, warnings
}

func articleBodyFromJSON(v any, base string) string {
	switch x := v.(type) {
	case map[string]any:
		if raw, ok := x["content"]; ok {
			if s := scalarString(raw); s != "" {
				if md := htmlToMarkdown(s, base); len([]rune(strings.TrimSpace(md))) >= 300 {
					return md
				}
			}
		}
		for _, key := range []string{"data", "items", "posts"} {
			if child, ok := x[key]; ok {
				if md := articleBodyFromJSON(child, base); md != "" {
					return md
				}
			}
		}
	case []any:
		for _, item := range x {
			if md := articleBodyFromJSON(item, base); md != "" {
				return md
			}
		}
	}
	return ""
}

// pageMetadataBlock adds cheap, model-free metadata to read_page output.
func pageMetadataBlock(doc *html.Node, finalURL, md string) string {
	title := ""
	for _, h := range queryAllSafe(doc, "//h1") {
		if t := strings.TrimSpace(visibleNodeText(h)); t != "" {
			title = t
			break
		}
	}
	author, date, canonical := "", "", finalURL
	for _, m := range queryAllSafe(doc, "//meta") {
		key := strings.ToLower(strings.TrimSpace(nodeAttr(m, "name")))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(nodeAttr(m, "property")))
		}
		content := strings.TrimSpace(nodeAttr(m, "content"))
		switch key {
		case "author", "article:author":
			if author == "" {
				author = content
			}
		case "article:published_time", "date", "pubdate":
			if date == "" || date == finalURL {
				date = content
			}
		}
	}
	for _, l := range queryAllSafe(doc, "//link[@rel='canonical']") {
		if href := strings.TrimSpace(nodeAttr(l, "href")); href != "" {
			canonical = href
			break
		}
	}
	if date == "" || date == finalURL {
		if t := htmlquery.FindOne(doc, "//time[@datetime]"); t != nil {
			date = strings.TrimSpace(nodeAttr(t, "datetime"))
		}
	}
	var sb strings.Builder
	if title != "" {
		sb.WriteString("title: " + truncate(title, 160) + "\n")
	}
	if author != "" {
		sb.WriteString("author: " + truncate(author, 120) + "\n")
	}
	if date != "" {
		sb.WriteString("date: " + truncate(date, 60) + "\n")
	}
	if canonical != "" {
		sb.WriteString("canonical: " + canonical + "\n")
	}
	sb.WriteString(fmt.Sprintf("words: %d\n", len(strings.Fields(md))))
	return sb.String()
}

func htmlToMarkdown(raw, base string) string {
	doc, err := htmlquery.Parse(strings.NewReader("<div>" + raw + "</div>"))
	if err != nil {
		return ""
	}
	n := htmlquery.FindOne(doc, "//div")
	if n == nil {
		return ""
	}
	return normalizeMarkdown(renderMarkdown(n, map[*html.Node]bool{}, base))
}
