package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/antchfx/htmlquery"
)

func TestParseHTMLKeepsUTF8WithoutCharset(t *testing.T) {
	doc, err := parseHTML(`<html><body><p>Nepal’s floods</p></body></html>`)
	if err != nil {
		t.Fatal(err)
	}
	text := htmlquery.InnerText(doc)
	if !strings.Contains(text, "Nepal’s") || strings.Contains(text, "â€™") {
		t.Fatalf("UTF-8 text mangled: %q", text)
	}
}

func TestASCIIJSONOutput(t *testing.T) {
	b := asciiJSON(map[string]string{"text": "Nepal’s floods"})
	for _, c := range b {
		if c > 127 {
			t.Fatal("output contains non-ASCII bytes")
		}
	}
	if !strings.Contains(string(b), `\u2019`) {
		t.Fatalf("expected escaped apostrophe: %s", b)
	}
}

func TestSitemapLanguageFilter(t *testing.T) {
	if !sitemapLanguageOK("en") || !sitemapLanguageOK("") || sitemapLanguageOK("es") {
		t.Fatal("language filter incorrect")
	}
	xmlBody := `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:news="http://www.google.com/schemas/sitemap-news/0.9">
	<url><loc>https://x.test/news/english-story</loc><news:news><news:title>English story</news:title><news:language>en</news:language></news:news></url>
	<url><loc>https://x.test/mundo/spanish-story</loc><news:news><news:title>Spanish story</news:title><news:language>es</news:language></news:news></url>
	</urlset>`
	entries := parseSitemapLimited([]byte(xmlBody), 10).URLs
	kept := 0
	for _, e := range entries {
		if sitemapLanguageOK(e.News.Language) {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("expected only the English entry, kept %d", kept)
	}
}

func TestSiteOperatorFilter(t *testing.T) {
	if got := querySiteHost(`site:www.cnn.com today`); got != "cnn.com" {
		t.Fatalf("querySiteHost = %q", got)
	}
	if !hostMatchesSite("https://www.cnn.com/2026/11/a", "cnn.com") ||
		hostMatchesSite("https://www.today.com/a", "cnn.com") {
		t.Fatal("host filter incorrect")
	}
}

func TestPickBestSitemapByFreshness(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://x.test/old-story</loc><lastmod>2021-02-19T00:00:00Z</lastmod></url><url><loc>https://x.test/older-story</loc><lastmod>2020-02-19T00:00:00Z</lastmod></url></urlset>`)
	}))
	defer old.Close()
	recent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://x.test/new-story</loc><lastmod>%s</lastmod></url><url><loc>https://x.test/newer-story</loc><lastmod>%s</lastmod></url></urlset>`,
			time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))
	}))
	defer recent.Close()

	got := selectFreshestSitemap(context.Background(), []string{old.URL + "/sitemap.xml", recent.URL + "/sitemap.xml"})
	if got != recent.URL+"/sitemap.xml" {
		t.Fatalf("picked %q, want recent sitemap", got)
	}
}
