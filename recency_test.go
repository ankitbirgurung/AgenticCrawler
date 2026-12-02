package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAnchorFeedAutodiscovery(t *testing.T) {
	doc, err := parseHTML(`<html><head><title>x</title></head><body><a href="/feed">RSS</a><a href="/about">About</a></body></html>`)
	if err != nil {
		t.Fatal(err)
	}
	links := declaredFeedLinks(doc, "https://news.test/")
	if len(links) != 1 || links[0] != "https://news.test/feed" {
		t.Fatalf("feed discovery = %v", links)
	}
}

func TestInvalidPlaceholderDatesRejected(t *testing.T) {
	if _, ok := parseFeedTime("-0001-11-30T05:41:16+05:41"); ok {
		t.Fatal("placeholder sitemap date was accepted")
	}
	if _, ok := parseFeedTime("Mon, 30 Nov 2026 11:19:57 +0000"); !ok {
		t.Fatal("valid RSS pubDate was rejected")
	}
}

func TestUndatedSitemapKeepsPublisherOrder(t *testing.T) {
	entries := []sitemapEntry{
		{Loc: "https://x.test/z-newest"},
		{Loc: "https://x.test/a-oldest"},
		{Loc: "https://x.test/m-middle"},
	}
	newestSitemapEntries(entries)
	if entries[0].Loc != "https://x.test/z-newest" {
		t.Fatalf("publisher order lost: %+v", entries)
	}
}

func TestDeclaredRecencyBeatsRowCount(t *testing.T) {
	fresh := time.Now().UTC().Format(time.RFC1123Z)
	feed := extractionResult{Method: "feed", Rows: []extractRow{
		{Values: map[string]string{"title": "A", "url": "https://x.test/a", "date": fresh}},
		{Values: map[string]string{"title": "B", "url": "https://x.test/b", "date": fresh}},
	}}
	stale := extractionResult{Method: "sitemap", Rows: make([]extractRow, 100)}
	for i := range stale.Rows {
		stale.Rows[i] = extractRow{Values: map[string]string{"title": "old", "url": "https://x.test/old"}}
	}
	winner := preferRicherRows(stale, feed)
	if winner.Method != "feed" {
		t.Fatalf("expected dated feed to win, got %s", winner.Method)
	}
}

func TestListOutputShowsRecency(t *testing.T) {
	res := extractionResult{URL: "https://news.test/", Method: "feed", Rows: []extractRow{
		{Values: map[string]string{"title": "Story", "url": "https://news.test/a", "date": time.Now().UTC().Format(time.RFC1123Z)}},
	}}
	out := formatHeadlinesAsList(res, "", 0)
	if !strings.Contains(out, "Recency:") || !strings.Contains(out, "published") {
		t.Fatalf("missing recency output: %s", out)
	}
}

// A commerce sitemap churns lastmod every few minutes without publishing
// anything; a news sitemap declares publication dates. The publication-dated
// candidate must win even when the churny one has more entries and a fresher
// lastmod - this is the CNN/cnn-underscored bug.
func TestPublicationDatesBeatEditChurn(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	churn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
		for i := 0; i < 40; i++ {
			fmt.Fprintf(&b, `<url><loc>https://x.test/deals/best-deal-%02d</loc><lastmod>%s</lastmod></url>`,
				i, time.Now().UTC().Add(-time.Duration(i)*time.Minute).Format(time.RFC3339))
		}
		b.WriteString(`</urlset>`)
		fmt.Fprint(w, b.String())
	}))
	defer churn.Close()
	news := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:news="http://www.google.com/schemas/sitemap-news/0.9">`+
			`<url><loc>https://x.test/world/first-story</loc><lastmod>%s</lastmod>`+
			`<news:news><news:title>First story</news:title><news:language>en</news:language>`+
			`<news:publication_date>%s</news:publication_date></news:news></url>`+
			`<url><loc>https://x.test/world/second-story</loc><lastmod>%s</lastmod>`+
			`<news:news><news:title>Second story</news:title><news:language>en</news:language>`+
			`<news:publication_date>%s</news:publication_date></news:news></url></urlset>`,
			time.Now().UTC().Add(-30*time.Minute).Format(time.RFC3339),
			time.Now().UTC().Add(-2*time.Hour).Format(time.RFC3339),
			time.Now().UTC().Add(-40*time.Minute).Format(time.RFC3339),
			time.Now().UTC().Add(-3*time.Hour).Format(time.RFC3339))
	}))
	defer news.Close()

	got := selectFreshestSitemap(context.Background(),
		[]string{churn.URL + "/sitemap.xml", news.URL + "/sitemap.xml"})
	if got != news.URL+"/sitemap.xml" {
		t.Fatalf("picked %q, want the publication-dated news sitemap", got)
	}
}

// Publication-dated entries must sort ahead of entries whose only timestamp is
// a page edit, even when the edit is more recent.
func TestEntriesSortPublicationBeforeEdit(t *testing.T) {
	now := time.Now().UTC()
	entries := []sitemapEntry{
		{Loc: "https://x.test/edited-now"},
		{Loc: "https://x.test/published-2h"},
		{Loc: "https://x.test/undated"},
	}
	entries[0].LastMod = now.Format(time.RFC3339)
	entries[1].LastMod = now.Add(-time.Hour).Format(time.RFC3339)
	entries[1].News.PublicationDate = now.Add(-2 * time.Hour).Format(time.RFC3339)
	newestSitemapEntries(entries)
	if entries[0].Loc != "https://x.test/published-2h" {
		t.Fatalf("publication-dated entry not first: %s, %s, %s",
			entries[0].Loc, entries[1].Loc, entries[2].Loc)
	}
	if entries[2].Loc != "https://x.test/undated" {
		t.Fatalf("undated entry must keep publisher order (last): %s", entries[2].Loc)
	}
}

// Rows known to carry only an edit time must say "updated", never "published".
func TestListOutputLabelsEditTimesAsUpdated(t *testing.T) {
	res := extractionResult{URL: "https://shop.test/", Method: "sitemap", Rows: []extractRow{
		{Values: map[string]string{"title": "Deal", "url": "https://shop.test/a", "date": time.Now().UTC().Format(time.RFC3339)},
			Evidence: extractEvidence{Method: "sitemap", DateSource: "edit"}},
	}}
	out := formatHeadlinesAsList(res, "", 0)
	if !strings.Contains(out, "updated ") {
		t.Fatalf("edit-dated row should say updated: %s", out)
	}
	if strings.Contains(out, "published ") {
		t.Fatalf("edit time must not be labelled published: %s", out)
	}
	if !strings.Contains(out, "page-edit times only") {
		t.Fatalf("recency line should disclose edit-only dates: %s", out)
	}
}
