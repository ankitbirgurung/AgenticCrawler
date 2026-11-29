package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

// Rung 1 sources are machine-readable and need no model call and no JS.

func declaredFeedLinks(doc *html.Node, base string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range queryAllSafe(doc, "//link[@rel='alternate']") {
		typ := strings.ToLower(nodeAttr(l, "type"))
		if !strings.Contains(typ, "rss") && !strings.Contains(typ, "atom") && !strings.Contains(typ, "xml") {
			continue
		}
		href := absolute(base, strings.TrimSpace(nodeAttr(l, "href")))
		if href != "" && !seen[href] {
			seen[href] = true
			out = append(out, href)
		}
	}
	return out
}

func rowsFromPageFeeds(ctx context.Context, doc *html.Node, pageURL string, fields []string) ([]extractRow, []string) {
	var rows []extractRow
	var warnings []string
	for _, feedURL := range declaredFeedLinks(doc, pageURL) {
		body, status, err := politeGet(ctx, feedURL, map[string]string{
			"Accept": "application/rss+xml, application/atom+xml, text/xml, */*",
		}, 8*1024*1024)
		if err != nil || status != 200 {
			warnings = append(warnings, fmt.Sprintf("feed %s: HTTP %d / %v", feedURL, status, err))
			continue
		}
		items, err := parseFeedBody(body)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("feed %s: %v", feedURL, err))
			continue
		}
		for _, it := range items {
			vals := map[string]string{}
			for _, f := range fields {
				switch f {
				case "title":
					vals[f] = it.Title
				case "url":
					vals[f] = it.Link
				case "date":
					vals[f] = it.Date
				case "description":
					vals[f] = it.Title
				}
			}
			if vals["title"] == "" || vals["url"] == "" {
				continue
			}
			rows = append(rows, extractRow{Values: vals, Evidence: extractEvidence{
				Method: "feed", Source: feedURL, Score: 0.9,
			}})
		}
	}
	return dedupeRows(rows, fields), warnings
}

type sitemapEntry struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod"`
	News    struct {
		Title           string `xml:"title"`
		Language        string `xml:"language"`
		PublicationDate string `xml:"publication_date"`
	} `xml:"news"`
}

type sitemapRef struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod"`
}

type sitemapDoc struct {
	URLs     []sitemapEntry `xml:"url"`
	Sitemaps []sitemapRef   `xml:"sitemap"`
}

// parseSitemapLimited streams entries so a 200k-URL sitemap cannot stall us.
func parseSitemapLimited(body []byte, limit int) sitemapDoc {
	var out sitemapDoc
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "url":
			var e sitemapEntry
			_ = dec.DecodeElement(&e, &start)
			out.URLs = append(out.URLs, e)
			if len(out.URLs) >= limit {
				return out
			}
		case "sitemap":
			var s sitemapRef
			_ = dec.DecodeElement(&s, &start)
			out.Sitemaps = append(out.Sitemaps, s)
			if len(out.Sitemaps) >= 300 {
				return out
			}
		}
	}
	return out
}

func sitemapCandidates(ctx context.Context, pageURL string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return out
	}
	robotsURL := u.Scheme + "://" + u.Host + "/robots.txt"
	if body, status, e := httpGetPublic(ctx, robotsURL, nil, 512*1024); e == nil && status == 200 {
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimSpace(line)
			if len(line) >= 8 && strings.EqualFold(line[:8], "sitemap:") {
				add(strings.TrimSpace(line[8:]))
			}
		}
	}
	add(u.Scheme + "://" + u.Host + "/sitemap.xml")
	return out
}

func titleFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	seg := strings.TrimRight(u.Path, "/")
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	if decoded, e := url.PathUnescape(seg); e == nil {
		seg = decoded
	}
	seg = strings.NewReplacer("-", " ", "_", " ").Replace(seg)
	return reSpace.ReplaceAllString(strings.TrimSpace(seg), " ")
}

// repairSitemapLoc fixes URLs whose path starts with a second absolute URL,
// a malformed but common CMS export pattern. Purely structural, no site names.
func repairSitemapLoc(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return raw
	}
	p := u.Path
	if strings.HasPrefix(p, "/http://") || strings.HasPrefix(p, "/https://") {
		inner := strings.TrimPrefix(p, "/")
		if iu, e := url.Parse(inner); e == nil && iu.Host != "" {
			if u.RawQuery != "" {
				inner += "?" + u.RawQuery
			}
			if u.Fragment != "" {
				inner += "#" + u.Fragment
			}
			return inner
		}
	}
	return raw
}

// sitemapLanguage is the language we prefer when a sitemap declares one.
func sitemapLanguage() string {
	lang := strings.ToLower(DefaultBrowserProfile().Language)
	return strings.Split(lang, "-")[0]
}

// sitemapEntryTime uses the publisher's own declared publication date when it
// exists, otherwise lastmod. No URL-shape rules or site vocabularies.
func sitemapEntryTime(e sitemapEntry) time.Time {
	if t, ok := parseFeedTime(e.News.PublicationDate); ok {
		return t
	}
	return sitemapTime(e.LastMod)
}

func sitemapLanguageOK(raw string) bool {
	declared := strings.ToLower(strings.TrimSpace(raw))
	return declared == "" || strings.HasPrefix(declared, sitemapLanguage())
}

func sitemapTime(raw string) time.Time {
	t, _ := parseFeedTime(strings.TrimSpace(raw))
	return t
}

// newestSitemaps sorts a sitemap index by its declared lastmod, falling back
// to descending URL order. Sitemap indexes are often written oldest-first.
func newestSitemaps(refs []sitemapRef) {
	dated := false
	for _, r := range refs {
		if !sitemapTime(r.LastMod).IsZero() {
			dated = true
			break
		}
	}
	if !dated {
		return // no dates: trust the publisher's own order
	}
	sort.SliceStable(refs, func(i, j int) bool {
		ti, tj := sitemapTime(refs[i].LastMod), sitemapTime(refs[j].LastMod)
		if ti.IsZero() != tj.IsZero() {
			return !ti.IsZero() // undated sitemaps go last
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return refs[i].Loc < refs[j].Loc
	})
}

func newestSitemapEntries(entries []sitemapEntry) {
	dated := false
	for _, e := range entries {
		if !sitemapTime(e.LastMod).IsZero() {
			dated = true
			break
		}
	}
	if !dated {
		return
	}
	sort.SliceStable(entries, func(i, j int) bool {
		ti, tj := sitemapEntryTime(entries[i]), sitemapEntryTime(entries[j])
		if ti.IsZero() != tj.IsZero() {
			return !ti.IsZero()
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return entries[i].Loc < entries[j].Loc
	})
}

// sampleSitemapScore estimates how current a sitemap is from a small sample of
// its entries (and up to three child sitemaps). It uses only declared lastmod
// values and URL structure - no site names or hardcoded paths.
func sampleSitemapScore(ctx context.Context, rawURL string) float64 {
	body, status, err := httpGetPublic(ctx, rawURL, nil, 2*1024*1024)
	if err != nil || status != 200 {
		return -1
	}
	sm := parseSitemapLimited(body, 20)
	newestSitemaps(sm.Sitemaps)
	newestSitemapEntries(sm.URLs)
	for i, ref := range sm.Sitemaps {
		if i >= 3 {
			break
		}
		cb, cs, ce := httpGetPublic(ctx, strings.TrimSpace(ref.Loc), nil, 2*1024*1024)
		if ce != nil || cs != 200 {
			continue
		}
		child := parseSitemapLimited(cb, 20)
		sm.URLs = append(sm.URLs, child.URLs...)
	}
	usable, titled, newest := 0, 0, time.Time{}
	for _, e := range sm.URLs {
		if sitemapLanguageOK(e.News.Language) && len(titleFromURL(e.Loc)) >= 4 {
			usable++
			if strings.TrimSpace(e.News.Title) != "" {
				titled++
			}
		}
		if t := sitemapEntryTime(e); t.After(newest) {
			newest = t
		}
	}
	score := float64(usable) + float64(titled)
	if !newest.IsZero() {
		days := time.Since(newest).Hours() / 24
		score += 200 - days
		if days > 30 {
			score -= 100
		}
	}
	return score
}

// pickBestSitemap probes candidates in parallel and returns the freshest one.
func pickBestSitemap(ctx context.Context, candidates []string) string {
	if len(candidates) <= 1 {
		if len(candidates) == 1 {
			return candidates[0]
		}
		return ""
	}
	if len(candidates) > 40 {
		candidates = candidates[:40]
	}
	type scored struct {
		url   string
		score float64
	}
	results := make([]scored, len(candidates))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, u := range candidates {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = scored{url: u, score: sampleSitemapScore(ctx, u)}
		}(i, u)
	}
	wg.Wait()
	best, bestScore := "", -1.0
	for _, r := range results {
		if r.score > bestScore {
			best, bestScore = r.url, r.score
		}
	}
	return best
}

func rowsFromSitemap(ctx context.Context, pageURL string, fields []string) ([]extractRow, []string) {
	var rows []extractRow
	var warnings []string
	best := pickBestSitemap(ctx, sitemapCandidates(ctx, pageURL))
	if best == "" {
		return nil, warnings
	}
	for _, smURL := range []string{best} {
		body, status, err := politeGet(ctx, smURL, nil, 8*1024*1024)
		if err != nil || status != 200 {
			continue
		}
		sm := parseSitemapLimited(body, 500)
		newestSitemaps(sm.Sitemaps)
		children := sm.Sitemaps
		if len(children) > 10 {
			children = children[:10]
		}
		for _, child := range children {
			cb, cs, ce := politeGet(ctx, strings.TrimSpace(child.Loc), nil, 8*1024*1024)
			if ce != nil || cs != 200 {
				continue
			}
			childDoc := parseSitemapLimited(cb, 3000)
			sm.URLs = append(sm.URLs, childDoc.URLs...)
		}
		newestSitemapEntries(sm.URLs)
		for _, e := range sm.URLs {
			if len(rows) >= 500 {
				break
			}
			if !sitemapLanguageOK(e.News.Language) {
				continue
			}
			loc := repairSitemapLoc(strings.TrimSpace(e.Loc))
			if loc == "" {
				continue
			}
			title := strings.TrimSpace(e.News.Title)
			if title == "" {
				title = titleFromURL(loc)
			}
			if len(title) < 4 {
				continue
			}
			vals := map[string]string{}
			for _, f := range fields {
				switch f {
				case "title":
					vals[f] = title
				case "url":
					vals[f] = loc
				case "date":
					if t := sitemapEntryTime(e); !t.IsZero() {
						vals[f] = t.Format(time.RFC3339)
					}
				}
			}
			rows = append(rows, extractRow{Values: vals, Evidence: extractEvidence{
				Method: "sitemap", Source: smURL, Score: 0.85,
			}})
		}
		if len(rows) > 0 {
			break
		}
	}
	return dedupeRows(rows, fields), warnings
}

func declaredJSONLinks(doc *html.Node, base string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range queryAllSafe(doc, "//link[@rel='alternate']") {
		if !strings.Contains(strings.ToLower(nodeAttr(l, "type")), "json") {
			continue
		}
		href := absolute(base, strings.TrimSpace(nodeAttr(l, "href")))
		if href != "" && !seen[href] {
			seen[href] = true
			out = append(out, href)
		}
	}
	return out
}

func collectCMSRows(rows *[]extractRow, v any, fields []string, source string, depth int) {
	if depth > 6 || len(*rows) > 300 {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		if r, ok := rowFromMap(x, fields, extractEvidence{Method: "cms_json", Source: source, Score: 0.93}); ok {
			if strings.TrimSpace(r.Values["title"]) != "" || strings.TrimSpace(r.Values["url"]) != "" {
				*rows = append(*rows, r)
				return
			}
		}
		for _, key := range []string{"items", "posts", "results", "data"} {
			if child, ok := x[key]; ok {
				collectCMSRows(rows, child, fields, source, depth+1)
			}
		}
	case []any:
		for _, item := range x {
			collectCMSRows(rows, item, fields, source, depth+1)
		}
	}
}

func rowsFromCMSJSON(ctx context.Context, doc *html.Node, pageURL string, fields []string) ([]extractRow, []string) {
	var rows []extractRow
	var warnings []string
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
		before := len(rows)
		collectCMSRows(&rows, v, fields, apiURL, 0)
		for i := before; i < len(rows); i++ {
			if rows[i].Values["url"] == "" {
				rows[i].Values["url"] = pageURL
			}
		}
	}
	return dedupeRows(rows, fields), warnings
}

// parseHTMLDocument is shared by the ladder and tests.
func parseHTMLDocument(s string) (*html.Node, error) {
	return parseHTML(s)
}
