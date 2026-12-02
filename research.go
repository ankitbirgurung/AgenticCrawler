package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/antchfx/htmlquery"
)

func buildTopicBrief(topic string, max, budget int) string {
	hits, warnings, err := collectNewsHits(topic, []string{"google", "bing"}, time.Time{}, "", "", max*2)
	if err != nil {
		return "brief_topic failed: " + err.Error()
	}
	seen := map[string]bool{}
	var stories []storyItem
	var unique []newsHit
	opaqueByURL := map[string]bool{}
	for _, h := range hits {
		key := strings.ToLower(strings.TrimSpace(h.URL))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		opaqueByURL[key] = h.Opaque
		unique = append(unique, h)
		source := h.Outlet
		if source == "" {
			source = h.Source
		}
		stories = append(stories, storyItem{Title: h.Title, URL: h.URL, Source: source, Time: h.Time})
	}
	clusters := clusterStories(stories)
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Briefing: %s — %d stories, %d clusters\n", topic, len(unique), len(clusters)))
	for i, c := range clusters {
		if max > 0 && i >= max {
			break
		}
		id := fmt.Sprintf("C%d", i+1)
		first := ""
		if !c.First.IsZero() {
			first = c.First.Format("15:04")
		}
		outlets := make([]string, 0, len(c.Outlets))
		for o := range c.Outlets {
			outlets = append(outlets, o)
		}
		clusterURL := bestClusterURL(c.URLs)
		flag := ""
		if opaqueByURL[strings.ToLower(clusterURL)] {
			flag = " [opaque engine redirect - not directly readable]"
		}
		sb.WriteString(fmt.Sprintf("\n%s. %s\n    %d outlets, first seen %s\n    %s%s\n",
			id, c.Representative, len(outlets), first, clusterURL, flag))
		detail := c.Representative + "\n" + clusterURL + "\n" + strings.Join(outlets, ", ")
		storeDetail(id, detail)
	}
	if len(warnings) > 0 {
		sb.WriteString(renderWarningsLine(warnings))
	}
	sb.WriteString(fmt.Sprintf("\nnext: show_detail(id=\"C1\") or digest_topic(topic=%q)", topic))
	return truncateToTokenBudget(nextHint(sb.String()), budget)
}

type digestRow struct {
	index  int
	title  string
	url    string
	digest string
	err    error
}

func extractiveDigest(raw string, base string) string {
	doc, err := parseHTML("<div>" + raw + "</div>")
	if err != nil {
		return ""
	}
	n := htmlquery.FindOne(doc, "//div")
	if n == nil {
		return ""
	}
	text := strings.TrimSpace(visibleNodeText(n))
	text = reSpace.ReplaceAllString(text, " ")
	cut := 700
	if len([]rune(text)) > cut {
		text = string([]rune(text)[:cut]) + "..."
	}
	return text
}

func buildResearchDigest(topic string, count, budget int) string {
	hits, warnings, err := collectNewsHits(topic, []string{"google", "bing"}, time.Time{}, "", "", count*2)
	if err != nil {
		return "digest_topic failed: " + err.Error()
	}
	// Google News redirects are often blocked by robots; read publisher URLs
	// first when the search returned both kinds.
	var ordered []newsHit
	for _, h := range hits {
		if !h.Opaque {
			ordered = append(ordered, h)
		}
	}
	for _, h := range hits {
		if h.Opaque {
			ordered = append(ordered, h)
		}
	}
	hits = ordered
	if count <= 0 || count > len(hits) {
		count = len(hits)
	}
	if count > 12 {
		count = 12
	}
	rows := make([]digestRow, count)
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			h := hits[i]
			rows[i] = digestRow{index: i + 1, title: h.Title, url: h.URL}
			page, finalURL, _, ferr := fetchRenderedPage(h.URL, map[string]any{"render_js": "false"})
			if ferr != nil {
				rows[i].err = ferr
				return
			}
			doc, perr := parseHTML(page)
			if perr != nil {
				rows[i].err = perr
				return
			}
			base := finalURL
			if md, _, _, _ := articleFromEmbeddedData(context.Background(), doc, finalURL, base); md != "" {
				rows[i].digest = strings.TrimSpace(stripInvisible(md))
			} else {
				rows[i].digest = extractiveDigest(page, base)
			}
			if len([]rune(rows[i].digest)) > 700 {
				rows[i].digest = string([]rune(rows[i].digest)[:700]) + "..."
			}
			if strings.TrimSpace(rows[i].digest) == "" {
				rows[i].digest = "no readable text in static HTML (page may require JavaScript)"
			}
		}(i)
	}
	wg.Wait()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Research digest: %s — %d sources\n", topic, count))
	for _, r := range rows {
		id := fmt.Sprintf("A%d", r.index)
		sb.WriteString(fmt.Sprintf("\n[%d] %s\n    %s\n", r.index, r.title, r.url))
		if r.err != nil {
			sb.WriteString("    unavailable: " + r.err.Error() + "\n")
		} else {
			sb.WriteString("    " + r.digest + "\n")
		}
		detail := fmt.Sprintf("[%d] %s\n%s\n%s", r.index, r.title, r.url, r.digest)
		storeDetail(id, detail)
	}
	if len(warnings) > 0 {
		sb.WriteString(renderWarningsLine(warnings))
	}
	sb.WriteString(fmt.Sprintf("\nnext: show_detail(id=\"A1\") or read_article(url=\"%s\")", firstDigestURL(rows)))
	return truncateToTokenBudget(nextHint(sb.String()), budget)
}

func firstDigestURL(rows []digestRow) string {
	if len(rows) == 0 {
		return ""
	}
	return rows[0].url
}
