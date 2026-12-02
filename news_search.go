package main

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var feedTimeLayouts = []string{
	time.RFC1123Z, time.RFC1123, time.RFC3339, time.RFC3339Nano,
	"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST",
	"2006-01-02T15:04:05Z0700", "2006-01-02 15:04:05",
}

func parseFeedTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range feedTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			// Some CMS exports emit placeholder years like -0001. Those are
			// not publication dates and must never drive recency ordering.
			if t.Year() >= 1990 && t.Year() <= time.Now().Year()+2 {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func relativeTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	if d < 0 {
		return "just now"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// splitGoogleTitle strips Google News's " - Outlet" suffix.
func splitGoogleTitle(title string) (string, string) {
	title = strings.TrimSpace(title)
	if i := strings.LastIndex(title, " - "); i > 0 && i+3 < len(title) {
		outlet := strings.TrimSpace(title[i+3:])
		if len(outlet) <= 60 {
			return strings.TrimSpace(title[:i]), outlet
		}
	}
	return title, ""
}

var reFeedHref = regexp.MustCompile(`(?is)href=["']([^"']+)["']`)

// unwrapGoogleRedirect unwraps the Google News redirect using the real URL that the
// feed itself publishes in the item description. No site-specific dictionary.
func unwrapGoogleRedirect(link, description string) string {
	if !strings.Contains(strings.ToLower(link), "news.google.com") {
		return link
	}
	if m := reFeedHref.FindStringSubmatch(description); len(m) > 1 {
		if u := strings.TrimSpace(m[1]); strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			return u
		}
	}
	return link
}

// querySiteHost extracts a generic search-engine "site:" operator so the tool
// still honours it when an engine's RSS endpoint ignores the operator itself.
func querySiteHost(query string) string {
	for _, tok := range strings.Fields(query) {
		if !strings.HasPrefix(strings.ToLower(tok), "site:") {
			continue
		}
		raw := strings.Trim(strings.TrimSpace(tok[5:]), `"'`)
		raw = strings.TrimPrefix(raw, "www.")
		if u, err := url.Parse("https://" + raw); err == nil && u.Hostname() != "" {
			return strings.ToLower(u.Hostname())
		}
	}
	return ""
}

func hostMatchesSite(rawURL, site string) bool {
	if site == "" {
		return true
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
	return h == site || strings.HasSuffix(h, "."+site)
}

type newsHit struct {
	Title   string
	URL     string
	Source  string
	Outlet  string
	Time    time.Time
	PubDate string
	Opaque  bool // engine gave a redirect URL that cannot be read directly
}

func fetchRSSFeed(endpoint, source string, attempts int) ([]rssItem, error) {
	ctx := context.Background()
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*2) * time.Second)
		}
		body, err := fetchFeedCached(ctx, endpoint, 10*1024*1024)
		if err != nil {
			lastErr = err
			continue
		}
		var feed rssFeed
		if err := decodeXML(body, &feed); err != nil {
			lastErr = err
			continue
		}
		return feed.Channel.Items, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unknown feed error")
	}
	return nil, fmt.Errorf("%s: %w", source, lastErr)
}

func normalizeEngines(v any) []string {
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
		e := strings.ToLower(strings.TrimSpace(p))
		if e == "" || seen[e] {
			continue
		}
		if e == "google" || e == "google news" {
			e = "google"
		} else if e == "bing" || e == "bing news" {
			e = "bing"
		} else {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	if len(out) == 0 {
		return []string{"google", "bing"}
	}
	return out
}

func newsEndpoints(query string, engines []string, lang, region string) []struct{ engine, endpoint string } {
	if lang == "" {
		lang = "en-US"
	}
	if region == "" {
		region = "US"
	}
	q := url.QueryEscape(query)
	var out []struct{ engine, endpoint string }
	for _, e := range engines {
		switch e {
		case "google":
			out = append(out, struct{ engine, endpoint string }{"google",
				"https://news.google.com/rss/search?q=" + q + "&hl=" + url.QueryEscape(lang) +
					"&gl=" + url.QueryEscape(region) + "&ceid=" + url.QueryEscape(region+":"+strings.Split(lang, "-")[0])})
		case "bing":
			out = append(out, struct{ engine, endpoint string }{"bing",
				"https://www.bing.com/news/search?q=" + q + "&format=rss&setlang=" + url.QueryEscape(lang) +
					"&cc=" + url.QueryEscape(region)})
		}
	}
	return out
}

// collectNewsHits is the structured core shared by search_news, briefing and
// research. Old tool names remain as aliases over formatHeadlineSearch.
func collectNewsHits(query string, engines []string, since time.Time, lang, region string, max int) ([]newsHit, []string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil, fmt.Errorf("empty query")
	}
	siteHost := querySiteHost(query)
	type result struct {
		source string
		items  []rssItem
		err    error
	}
	endpoints := newsEndpoints(query, engines, lang, region)
	results := make([]result, len(endpoints))
	var wg sync.WaitGroup
	for i, ep := range endpoints {
		wg.Add(1)
		go func(i int, engine, endpoint string) {
			defer wg.Done()
			items, err := fetchRSSFeed(endpoint, engine, 2)
			results[i] = result{source: engine, items: items, err: err}
		}(i, ep.engine, ep.endpoint)
	}
	wg.Wait()

	var hits []newsHit
	var warnings []string
	for _, r := range results {
		if r.err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", r.source, r.err))
			continue
		}
		for _, it := range r.items {
			title := strings.TrimSpace(it.Title)
			link := rssItemLink(it)
			opaque := false
			if r.source == "bing" {
				link = unwrapBingRedirect(link)
			} else if r.source == "google" {
				unwrapped := unwrapGoogleRedirect(link, it.Description)
				opaque = unwrapped == link // redirect still unresolved
				link = unwrapped
			}
			if title == "" || link == "" {
				continue
			}
			h := newsHit{Title: title, URL: link, Source: r.source, PubDate: strings.TrimSpace(it.PubDate), Opaque: opaque}
			if h.Time, _ = parseFeedTime(h.PubDate); h.Time.IsZero() {
				if it.Description != "" {
					h.Time, _ = parseFeedTime(it.Description)
				}
			}
			if r.source == "google" {
				h.Title, h.Outlet = splitGoogleTitle(h.Title)
			}
			if !since.IsZero() && !h.Time.IsZero() && h.Time.Before(since) {
				continue
			}
			hits = append(hits, h)
		}
	}
	if siteHost != "" {
		// News engines often wrap URLs in redirects, so also accept an outlet
		// whose name matches the requested site (parsed from the title).
		brand := strings.Split(siteHost, ".")[0]
		filtered := hits[:0]
		for _, h := range hits {
			if hostMatchesSite(h.URL, siteHost) ||
				(brand != "" && strings.Contains(strings.ToLower(h.Outlet), brand)) {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
	}
	if len(hits) == 0 {
		if siteHost != "" {
			return nil, warnings, fmt.Errorf("no results on %s; try engines=\"google,bing\" or a broader query", siteHost)
		}
		if len(warnings) > 0 {
			return nil, warnings, fmt.Errorf("no results: %s", strings.Join(warnings, " | "))
		}
	}
	// Readable (direct) URLs first, then newest. Opaque redirects are kept but
	// cannot be used by read_page, so they should not lead the result list.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Opaque != hits[j].Opaque {
			return !hits[i].Opaque
		}
		if hits[i].Time.Equal(hits[j].Time) {
			return hits[i].Title < hits[j].Title
		}
		return hits[i].Time.After(hits[j].Time)
	})
	if max > 0 && len(hits) > max {
		hits = hits[:max]
	}
	return hits, warnings, nil
}

// formatHeadlineSearch formats the structured hits and records them in local history.
func formatHeadlineSearch(query string, engines []string, since time.Time, lang, region string, max int) (string, error) {
	hits, warnings, err := collectNewsHits(query, engines, since, lang, region, max)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Query: %s\nEngines: %s\nTotal matches: %d\n",
		query, strings.Join(engines, ","), len(hits)))
	if !since.IsZero() {
		sb.WriteString(fmt.Sprintf("Since: %s\n", since.Format(time.RFC3339)))
	}
	for i, h := range hits {
		sb.WriteString(fmt.Sprintf("\nS%d. %s", i+1, h.Title))
		if h.Outlet != "" {
			sb.WriteString(" — " + h.Outlet)
		}
		if rel := relativeTime(h.Time); rel != "" {
			sb.WriteString(" (published " + rel + ")")
		}
		sb.WriteString("\n    " + h.URL)
		if h.Opaque {
			sb.WriteString(" [opaque engine redirect - cannot be read directly; use find_headlines(engines=\"bing\") or list_site_news(url=<outlet>) for a direct URL]")
		}
		sb.WriteString("\n")
	}
	if len(warnings) > 0 {
		sb.WriteString(renderWarningsLine(warnings))
	}
	sb.WriteString("\nnext: digest_topic(topic=\"" + query + "\") or brief_topic(topic=\"" + query + "\") (use a non-opaque URL with read_article)")
	recordSearchHistory(hits, query)
	return sb.String(), nil
}
