package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Guid        string `xml:"guid"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
}

type rssFeed struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

func rssItemLink(it rssItem) string {
	if l := strings.TrimSpace(it.Link); l != "" {
		return l
	}
	return strings.TrimSpace(it.Guid)
}

// runRSSSearch is the shared RSS fetch/parse path for all news engines.
// It routes through publicClient so SSRF protection and pinned dialing apply.
func runRSSSearch(query, endpoint, sourceLabel string, max int, rewrite func(string) string, attempts int) (string, error) {
	ctx := context.Background()
	const feedLimit = 10 * 1024 * 1024
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// Linear backoff: Google rate-limits rapid repeats with 429.
			time.Sleep(time.Duration(attempt*2) * time.Second)
		}
		body, status, err := politeGet(ctx, endpoint, map[string]string{
			"Accept": "application/rss+xml, application/atom+xml, text/xml, */*",
		}, feedLimit)
		if err != nil {
			lastErr = fmt.Errorf("request failed (network/DNS): %w", err)
			continue
		}
		if status == 429 || status >= 500 {
			lastErr = fmt.Errorf("feed returned HTTP %d (rate-limited or server error)", status)
			continue
		}
		if status != 200 {
			return "", fmt.Errorf("feed returned HTTP %d for query %q", status, query)
		}
		var feed rssFeed
		if err := decodeXML(body, &feed); err != nil {
			lastErr = err
			continue
		}
		items := feed.Channel.Items
		total := len(items)
		if max > 0 && len(items) > max {
			items = items[:max]
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("Query: %s\n", query))
		sb.WriteString(fmt.Sprintf("Source: %s\n", sourceLabel))
		sb.WriteString(fmt.Sprintf("Total matches: %d\n", total))
		if len(items) < total {
			sb.WriteString(fmt.Sprintf("Showing: %d\n", len(items)))
		}
		n := 0
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			link := rssItemLink(it)
			if rewrite != nil {
				link = rewrite(link)
			}
			if title == "" || link == "" {
				continue
			}
			n++
			sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", n, title, link))
		}
		return sb.String(), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unknown feed error")
	}
	return "", fmt.Errorf("RSS search for %q failed after %d attempts: %w", query, attempts, lastErr)
}

func googleRSSSearch(query string, max int) (string, error) {
	query = strings.TrimSpace(query)
	endpoint := "https://news.google.com/rss/search?q=" + url.QueryEscape(query) +
		"&hl=en-US&gl=US&ceid=US:en"
	return runRSSSearch(query, endpoint, "Google News RSS", max, nil, 3)
}

// bingRealLink unwraps Bing's apiclick.aspx redirect to the real article URL.
func bingRealLink(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if !strings.Contains(strings.ToLower(u.Host), "bing.com") ||
		!strings.Contains(strings.ToLower(u.Path), "apiclick") {
		return raw
	}
	actual := u.Query().Get("url")
	if actual == "" {
		return raw
	}
	if decoded, err := url.QueryUnescape(actual); err == nil {
		return decoded
	}
	return actual
}

func searchBingNews(query string, max int) (string, error) {
	query = strings.TrimSpace(query)
	endpoint := "https://www.bing.com/news/search?q=" + url.QueryEscape(query) +
		"&format=rss&setlang=en-US&cc=US"
	return runRSSSearch(query, endpoint, "Bing News RSS", max, bingRealLink, 3)
}

// ---------- multi-feed trend analysis ----------

type feedSource struct {
	Name string
	URL  string
}

// defaultFeeds is a catalog of public RSS/Atom feeds the user supplied.
var defaultFeeds = []feedSource{
	{Name: "TechCrunch", URL: "https://techcrunch.com/feed/"},
	{Name: "BBC Home", URL: "https://feeds.bbci.co.uk/news/rss.xml"},
	{Name: "Reuters", URL: "https://news.google.com/rss/search?q=when:24h+site:reuters.com&ceid=US:en&hl=en-US&gl=US"},
	{Name: "xkcd", URL: "https://xkcd.com/rss.xml"},
	{Name: "The Verge", URL: "https://www.theverge.com/rss/index.xml"},
	{Name: "Wired", URL: "https://www.wired.com/feed/rss"},
	{Name: "BBC World", URL: "https://feeds.bbci.co.uk/news/world/rss.xml"},
	{Name: "Hacker News", URL: "https://news.ycombinator.com/rss"},
	{Name: "Lifehacker", URL: "https://lifehacker.com/rss"},
	{Name: "NYT Home", URL: "https://rss.nytimes.com/services/xml/rss/nyt/HomePage.xml"},
}

type feedItem struct {
	Title string
	Link  string
	Date  string
}

type feedResult struct {
	Name  string
	Total int
	Items []feedItem
	Err   string
}

// parseFeedBody accepts both RSS (<item>) and Atom (<entry>) feeds.
func parseFeedBody(body []byte) ([]feedItem, error) {
	var rssErr error
	var rss rssFeed
	if err := xml.Unmarshal(body, &rss); err != nil {
		rssErr = err
	} else if len(rss.Channel.Items) > 0 {
		items := make([]feedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
			link := rssItemLink(it)
			if link == "" {
				link = strings.TrimSpace(it.Guid) // handles feeds with an empty <atom:link> before <link>
			}
			items = append(items, feedItem{Title: reSpace.ReplaceAllString(strings.TrimSpace(it.Title), " "), Link: link, Date: strings.TrimSpace(it.PubDate)})
		}
		return items, nil
	}
	var atom struct {
		Entries []struct {
			Title   string `xml:"title"`
			Updated string `xml:"updated"`
			Links   []struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(body, &atom); err == nil && len(atom.Entries) > 0 {
		items := make([]feedItem, 0, len(atom.Entries))
		for _, e := range atom.Entries {
			link := ""
			for _, l := range e.Links {
				if l.Href != "" {
					link = l.Href
					break
				}
			}
			items = append(items, feedItem{Title: reSpace.ReplaceAllString(strings.TrimSpace(e.Title), " "), Link: link, Date: strings.TrimSpace(e.Updated)})
		}
		return items, nil
	}
	if rssErr != nil {
		return nil, fmt.Errorf("RSS parse failed: %v", rssErr)
	}
	return nil, fmt.Errorf("no RSS <item> or Atom <entry> elements found")
}

func fetchFeedSource(src feedSource, perFeed int) feedResult {
	res := feedResult{Name: src.Name}
	body, err := fetchFeedCached(context.Background(), src.URL, 8*1024*1024)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	items, err := parseFeedBody(body)
	logf("feed %s: %d bytes, parsed %d items, err=%v", src.Name, len(body), len(items), err)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	seen := map[string]bool{}
	deduped := make([]feedItem, 0, len(items))
	for _, it := range items {
		if it.Title == "" || it.Link == "" {
			continue
		}
		if seen[it.Link] {
			continue
		}
		seen[it.Link] = true
		deduped = append(deduped, it)
	}
	res.Total = len(deduped)
	if perFeed > 0 && len(deduped) > perFeed {
		deduped = deduped[:perFeed]
	}
	res.Items = deduped
	return res
}

func resolveFeeds(args map[string]any) []feedSource {
	catalog := loadFeedCatalog()
	v, ok := args["feeds"]
	if !ok || v == nil {
		v, ok = args["feed_urls"]
	}
	if v == nil {
		return catalog
	}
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
	}
	var out []feedSource
	for _, raw := range parts {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		matched := false
		for _, d := range catalog {
			if strings.EqualFold(p, d.Name) || strings.Contains(strings.ToLower(d.URL), strings.ToLower(p)) {
				out = append(out, d)
				matched = true
				break
			}
		}
		if !matched && strings.HasPrefix(strings.ToLower(p), "http") {
			name := p
			if parsed, err := url.Parse(p); err == nil {
				name = parsed.Host
			}
			out = append(out, feedSource{Name: name, URL: p})
		}
	}
	if len(out) == 0 {
		return catalog
	}
	return out
}

var reWord = regexp.MustCompile(`[A-Za-z][A-Za-z0-9'-]{2,}`)
var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "have": true, "has": true, "was": true, "are": true, "its": true,
	"you": true, "your": true, "our": true, "will": true, "into": true, "about": true,
	"after": true, "over": true, "new": true, "more": true, "not": true, "but": true,
	"can": true, "how": true, "why": true, "what": true, "who": true, "all": true,
}

type termCount struct {
	Term string
	N    int
}

func commonTerms(results []feedResult, top int) []termCount {
	counts := map[string]int{}
	for _, r := range results {
		for _, it := range r.Items {
			for _, w := range reWord.FindAllString(strings.ToLower(it.Title), -1) {
				if !stopWords[w] {
					counts[w]++
				}
			}
		}
	}
	out := make([]termCount, 0, len(counts))
	for t, n := range counts {
		out = append(out, termCount{Term: t, N: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Term < out[j].Term
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out
}

// feedTrends fetches several feeds in parallel and returns grouped headlines
// plus common-term counts so the chat model can summarise the trend.
func feedTrends(sources []feedSource, perFeed, topTerms int) string {
	results := make([]feedResult, len(sources))
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Add(1)
		go func(i int, src feedSource) {
			defer wg.Done()
			results[i] = fetchFeedSource(src, perFeed)
		}(i, src)
	}
	wg.Wait()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Feed trends across %d feeds\n", len(sources)))
	total := 0
	for _, r := range results {
		if r.Err == "" {
			total += r.Total
		}
	}
	sb.WriteString(fmt.Sprintf("Headlines available: %d\n", total))
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("\n## %s", r.Name))
		if r.Err != "" {
			sb.WriteString(fmt.Sprintf(" - unavailable: %s\n", r.Err))
			continue
		}
		sb.WriteString(fmt.Sprintf(" (total %d, showing %d)\n", r.Total, len(r.Items)))
		for i, it := range r.Items {
			sb.WriteString(fmt.Sprintf("%d. %s\n   %s\n", i+1, it.Title, it.Link))
		}
	}
	terms := commonTerms(results, topTerms)
	if len(terms) > 0 {
		sb.WriteString("\n## Common terms in these headlines\n")
		parts := make([]string, 0, len(terms))
		for _, t := range terms {
			parts = append(parts, fmt.Sprintf("%s (%d)", t.Term, t.N))
		}
		sb.WriteString(strings.Join(parts, ", ") + "\n")
	}

	var stories []storyItem
	var hist []historyItem
	for _, r := range results {
		for _, it := range r.Items {
			t, _ := parseFeedTime(it.Date)
			stories = append(stories, storyItem{Title: it.Title, URL: it.Link, Source: r.Name, Time: t})
			hist = append(hist, historyItem{URL: it.Link, Title: it.Title, Source: r.Name, Cluster: clusterKey(it.Title)})
		}
	}
	clusters := clusterStories(stories)
	if len(clusters) > 0 {
		sb.WriteString("\n## Story clusters (no AI)\n")
		sb.WriteString(formatClusters(clusters, 8, 0))
	}
	recordItems(hist)
	sb.WriteString("\nnext: briefing(topic=\"...\") or whats_new(since=\"24h\")")
	return sb.String()
}

// ---------- AI-driven site scraper (design key from inkling) ----------

func decodeXML(body []byte, v any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return fmt.Errorf("feed body was empty")
	}
	head := strings.ToLower(string(trimmed[:min(200, len(trimmed))]))
	if strings.Contains(head, "<!doctype html") || strings.Contains(head, "<html") {
		return fmt.Errorf("response was an HTML page, not an RSS feed (blocked or rate-limited)")
	}
	if err := xml.Unmarshal(trimmed, v); err != nil {
		return fmt.Errorf("parse feed XML: %w", err)
	}
	return nil
}

// ---------- caches ----------
//
// No caches are kept between tool calls. Every scrape and every RSS search
// starts fresh; the old design_cache.json from earlier builds is deleted at
