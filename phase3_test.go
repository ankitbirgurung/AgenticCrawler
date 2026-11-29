package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFeedTimeAndRelative(t *testing.T) {
	tm, ok := parseFeedTime("Sat, 28 Nov 2026 09:12:00 +0000")
	if !ok || tm.IsZero() {
		t.Fatal("RFC1123Z pubDate not parsed")
	}
	if _, ok := parseFeedTime("not a date"); ok {
		t.Fatal("invalid date accepted")
	}
	if got := relativeTime(time.Now().Add(-3 * time.Hour)); got != "3h ago" {
		t.Fatalf("relativeTime = %q", got)
	}
}

func TestGoogleTitleOutlet(t *testing.T) {
	title, outlet := splitGoogleTitle("PM Shah to visit China - Kathmandu Post")
	if title != "PM Shah to visit China" || outlet != "Kathmandu Post" {
		t.Fatalf("got %q / %q", title, outlet)
	}
}

func TestStoryClusteringAcrossOutlets(t *testing.T) {
	items := []storyItem{
		{Title: "PM Shah briefs President on India visit", Source: "Kathmandu Post"},
		{Title: "PM Shah briefs President on India visit", Source: "MyRepublica"},
		{Title: "Completely unrelated story about football", Source: "CNN"},
	}
	clusters := clusterStories(items)
	if len(clusters) != 2 || clusters[0].Count != 2 || len(clusters[0].Outlets) != 2 {
		t.Fatalf("clusters = %+v", clusters)
	}
	if !strings.Contains(formatClusters(clusters, 5, 0), "2 outlets") {
		t.Fatal("cluster output missing outlet count")
	}
}

func TestFeedCatalogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feeds.json")
	t.Setenv("INKLING_FEEDS_FILE", path)
	catalog := loadFeedCatalog()
	if len(catalog) == 0 {
		t.Fatal("no catalog")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("catalog file not created: %v", err)
	}
	custom := []feedSource{{Name: "Local", URL: "https://example.test/feed.xml"}}
	b, _ := json.Marshal(custom)
	if os.WriteFile(path, b, 0600) != nil {
		t.Fatal("write catalog")
	}
	got := loadFeedCatalog()
	if len(got) != 1 || got[0].Name != "Local" {
		t.Fatalf("edited catalog not loaded: %+v", got)
	}
}

func TestHistoryAndWhatsNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	t.Setenv("INKLING_HISTORY_FILE", path)
	recordItems([]historyItem{{URL: "https://x.test/a", Title: "Story A", Source: "One"}})
	out := whatsNew("24h", 5)
	if !strings.Contains(out, "Story A") || !strings.Contains(out, "next:") {
		t.Fatalf("whats_new output: %s", out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("history file missing: %v", err)
	}
	if t2, err := parseSince("3h"); err != nil || time.Since(t2) > 4*time.Hour {
		t.Fatalf("parseSince(3h) = %v, %v", t2, err)
	}
}

func TestDetailStoreAndBudget(t *testing.T) {
	rememberDetail("T1", "full detail")
	if s, ok := getDetail("T1"); !ok || s != "full detail" {
		t.Fatalf("detail = %q %v", s, ok)
	}
	if s := clipForBudget(strings.Repeat("x", 100), 10); !strings.HasPrefix(s, strings.Repeat("x", 40)) || !strings.Contains(s, "truncated") {
		t.Fatalf("budget clip failed: %q", s)
	}
}

func TestToolNamesAndAliases(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"search_news", "briefing", "research", "whats_new", "expand", "extract"} {
		if !names[want] {
			t.Errorf("missing tool %s", want)
		}
	}
	if names["search_google_news"] || names["search_bing_news"] {
		t.Fatal("old search tools should be aliases, not advertised")
	}
	for alias, want := range map[string]string{
		"search_google_news": "search_news", "search_bing_news": "search_news", "bing_search": "search_news",
	} {
		if got := canonicalToolName(alias); got != want {
			t.Errorf("alias %s -> %s, want %s", alias, got, want)
		}
	}
}

func TestListOutputHasIDsAndNext(t *testing.T) {
	res := extractionResult{
		URL: "https://news.test/", Fields: []string{"title", "url"}, Method: "dom_miner",
		Confidence: 0.8, Rows: []extractRow{{Values: map[string]string{
			"title": "A Real Headline", "url": "https://news.test/2026/11/a",
		}}}, Count: 1,
	}
	out := formatExtractionAsList(res, "", 0)
	if !strings.Contains(out, "S1.") || !strings.Contains(out, "next: expand(id=\"S1\")") {
		t.Fatalf("list output: %s", out)
	}
}

func TestPageMetadataBlock(t *testing.T) {
	doc := mustDoc(t, `<html><head>
	<title>Ignored</title><meta name="author" content="Jane Doe"/>
	<meta property="article:published_time" content="2026-11-28T09:12:00Z"/>
	<link rel="canonical" href="https://news.test/canonical"/>
	</head><body><h1>Real Headline</h1><p>some body words here</p></body></html>`)
	block := pageMetadataBlock(doc, "https://news.test/", "some body words here")
	for _, want := range []string{"title: Real Headline", "author: Jane Doe", "date: 2026-11-28T09:12:00Z", "canonical: https://news.test/canonical", "words: 4"} {
		if !strings.Contains(block, want) {
			t.Fatalf("metadata missing %q: %s", want, block)
		}
	}
}
