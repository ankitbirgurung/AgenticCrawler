package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

func mustDoc(t *testing.T, s string) *html.Node {
	t.Helper()
	d, err := parseHTML(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNormalizeFields(t *testing.T) {
	got := normalizeFields("headline, link, price")
	want := "title,url,price"
	if strings.Join(got, ",") != want {
		t.Fatalf("normalizeFields = %v, want %s", got, want)
	}
	if got := normalizeFields(nil); len(got) != 2 || got[0] != "title" || got[1] != "url" {
		t.Fatalf("default fields = %v", got)
	}
}

func TestRowsFromJSONLDItemList(t *testing.T) {
	doc := mustDoc(t, `<html><head><script type="application/ld+json">
	{"@type":"ItemList","itemListElement":[
	 {"item":{"@type":"Product","name":"Widget One","url":"https://shop.test/1","offers":{"price":"19.99"}}},
	 {"item":{"@type":"Product","name":"Widget Two","url":"https://shop.test/2","offers":{"price":"29.99"}}}
	]}</script></head><body></body></html>`)
	rows := rowsFromJSONLD(doc, []string{"title", "url", "price"})
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for i, r := range rows {
		if r.Evidence.Method != "json_ld" || r.Evidence.Source != "ItemList" {
			t.Fatalf("row %d evidence = %+v", i, r.Evidence)
		}
		if !strings.HasPrefix(r.Values["title"], "Widget") || r.Values["url"] == "" || r.Values["price"] == "" {
			t.Fatalf("row %d values = %+v", i, r.Values)
		}
	}
}

func TestRowsFromOpenGraphAndNextData(t *testing.T) {
	doc := mustDoc(t, `<html><head>
	<meta property="og:title" content="A Story"/>
	<meta property="og:url" content="https://news.test/story"/>
	<script id="__NEXT_DATA__" type="application/json">
	{"props":{"items":[{"title":"Item A","url":"https://x.test/a"},{"title":"Item B","url":"https://x.test/b"}]}}
	</script></head><body></body></html>`)
	og := rowsFromOpenGraph(doc, []string{"title", "url"})
	if len(og) != 1 || og[0].Values["title"] != "A Story" {
		t.Fatalf("opengraph rows = %+v", og)
	}
	nd := rowsFromNextData(doc, []string{"title", "url"})
	if len(nd) != 2 {
		t.Fatalf("next data rows = %d, want 2", len(nd))
	}
}

func TestRowsFromDOMMiner(t *testing.T) {
	doc := mustDoc(t, `<html><body><div id="grid">
	<div class="item"><h3>Alpha Product</h3><a href="/shop/a">Alpha</a></div>
	<div class="item"><h3>Beta Product</h3><a href="/shop/b">Beta</a></div>
	<div class="item"><h3>Gamma Product</h3><a href="/shop/c">Gamma</a></div>
	</div></body></html>`)
	rows := rowsFromRepeatedSiblings(doc, []string{"title", "url"}, "https://shop.test/")
	if len(rows) != 3 {
		t.Fatalf("miner rows = %d, want 3", len(rows))
	}
	for _, r := range rows {
		if r.Evidence.Method != "dom_miner" || !strings.HasPrefix(r.Values["url"], "https://shop.test/") {
			t.Fatalf("bad row: %+v", r)
		}
	}
}

func TestValidateRecipe(t *testing.T) {
	doc := mustDoc(t, `<html><body><div class="item"><h3>First Real Headline</h3><a href="/1">one</a></div>
	<div class="item"><h3>Second Real Headline</h3><a href="/2">two</a></div></body></html>`)
	rows, err := validateRecipeRows(doc, "https://news.test/", []string{"title", "url"}, []string{"//div[@class='item']"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("valid recipe: rows=%d err=%v", len(rows), err)
	}
	if _, err := validateRecipeRows(doc, "https://news.test/", []string{"title", "url"}, []string{"//div[@class='missing']"}); err == nil {
		t.Fatal("expected validation error for zero matches")
	}
}

func TestRecipeCacheTTLAndEviction(t *testing.T) {
	putCachedRecipe("news.test", "title,url", []string{"//div"}, 10)
	if _, ok := getCachedRecipe("news.test", "title,url"); !ok {
		t.Fatal("recipe not cached")
	}
	evictOnYieldDrop("news.test", "title,url", 2)
	if _, ok := getCachedRecipe("news.test", "title,url"); ok {
		t.Fatal("recipe with collapsed yield was not evicted")
	}
	putCachedRecipe("news.test", "title,url", []string{"//div"}, 10)
	recipeStore.Lock()
	recipeStore.m["news.test|title,url"] = cachedRecipe{Created: time.Now().Add(-time.Hour)}
	recipeStore.Unlock()
	if _, ok := getCachedRecipe("news.test", "title,url"); ok {
		t.Fatal("expired recipe should be evicted")
	}
}

func TestExtractFromSitemapAndCMSJSON(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	t.Setenv("INKLING_RATE_LIMIT_MS", "0")
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><link rel="alternate" type="application/json" href="/api.json"/></head><body><p>plain</p></body></html>`)
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
		<url><loc>https://example.test/a</loc><lastmod>2026-11-28</lastmod></url>
		<url><loc>https://example.test/b</loc><lastmod>2026-11-27</lastmod></url></urlset>`)
	})
	mux.HandleFunc("/api.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"title":{"rendered":"CMS Story One"},"link":"https://example.test/one","date":"2026-11-28"},
		{"title":{"rendered":"CMS Story Two"},"link":"https://example.test/two","date":"2026-11-27"}]`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	res, err := extractFromURL(srv.URL+"/", []string{"title", "url"}, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) < 2 {
		t.Fatalf("rows = %d, want >=2 (method=%s warnings=%v)", len(res.Rows), res.Method, res.Warnings)
	}
	if res.Method != "cms_json" && res.Method != "sitemap" {
		t.Fatalf("unexpected method %q", res.Method)
	}
	if res.Confidence <= 0 || res.Confidence > 1 {
		t.Fatalf("confidence out of range: %f", res.Confidence)
	}

	// sitemap path explicitly: a page without a declared JSON link.
	smSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sitemap.xml" {
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://example.test/alpha-story</loc></url><url><loc>https://example.test/beta-story</loc></url></urlset>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><p>plain page</p></body></html>`)
	}))
	defer smSrv.Close()
	res2, err := extractFromURL(smSrv.URL+"/", []string{"title", "url"}, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Method != "sitemap" || len(res2.Rows) < 2 {
		t.Fatalf("sitemap extraction failed: method=%s rows=%d warnings=%v", res2.Method, len(res2.Rows), res2.Warnings)
	}
}

func TestStructuredArticleRungs(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	long := strings.Repeat("This is a real paragraph of article body text. ", 20)
	doc := mustDoc(t, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","articleBody":"`+long+`"}</script></head><body></body></html>`)
	md, method, conf, _ := articleFromEmbeddedData(context.Background(), doc, "https://news.test/", "https://news.test")
	if md == "" || method != "json_ld" || conf < 0.5 {
		t.Fatalf("json-ld article: method=%q conf=%f chars=%d", method, conf, len(md))
	}
	short := mustDoc(t, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","description":"just a teaser"}</script></head><body></body></html>`)
	if _, method, _, _ := articleFromEmbeddedData(context.Background(), short, "https://news.test/", "https://news.test"); method != "" {
		t.Fatalf("teaser description should not be used as article body: %q", method)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api.json" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"title":{"rendered":"Story"},"content":{"rendered":"<p>%s</p>"},"link":"https://news.test/story"}`, long)
			return
		}
		fmt.Fprint(w, `<html><head><link rel="alternate" type="application/json" href="/api.json"/></head><body></body></html>`)
	}))
	defer srv.Close()
	page := mustDoc(t, `<html><head><link rel="alternate" type="application/json" href="`+srv.URL+`/api.json"/></head><body></body></html>`)
	md, method, conf, _ = articleFromEmbeddedData(context.Background(), page, srv.URL+"/", srv.URL)
	if md == "" || method != "cms_json" || conf < 0.5 {
		t.Fatalf("cms article: method=%q conf=%f chars=%d", method, conf, len(md))
	}
}

func TestNewestSitemapSelectionAndLocRepair(t *testing.T) {
	refs := []sitemapRef{
		{Loc: "https://x.test/2021/1/sitemap.xml", LastMod: "2021-02-19T15:38:14+05:45"},
		{Loc: "https://x.test/2026/11/sitemap.xml", LastMod: "2026-11-26T16:24:08+05:45"},
		{Loc: "https://x.test/2025/6/sitemap.xml", LastMod: "2025-06-01T00:00:00Z"},
	}
	newestSitemaps(refs)
	if !strings.Contains(refs[0].Loc, "2026/11") {
		t.Fatalf("newest sitemap not first: %+v", refs)
	}
	undated := []sitemapRef{{Loc: "https://x.test/posts-1.xml"}, {Loc: "https://x.test/tags-1.xml"}}
	newestSitemaps(undated)
	if undated[0].Loc != "https://x.test/posts-1.xml" {
		t.Fatalf("undated index order should be preserved: %+v", undated)
	}
	bad := "https://thehimalayantimes.com/https://thehimalayantimes.com/kathmandu/some-story"
	if got := repairSitemapLoc(bad); got != "https://thehimalayantimes.com/kathmandu/some-story" {
		t.Fatalf("repairSitemapLoc = %q", got)
	}
	good := "https://x.test/a?b=1"
	if got := repairSitemapLoc(good); got != good {
		t.Fatalf("good URL changed: %q", got)
	}
}

func TestExtractToolRegistered(t *testing.T) {
	found := false
	for _, tool := range tools {
		if tool.Name == "extract_fields" {
			found = true
		}
	}
	if !found {
		t.Fatal("extract tool not registered")
	}
	if canonicalToolName("scrape") != "scrape" {
		t.Fatal("legacy alias should no longer resolve")
	}
}

func TestContextUsedForSitemapFetch(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := httpGetPublic(ctx, "https://example.test/sitemap.xml", nil, 1024); err == nil {
		t.Fatal("cancelled context should fail the fetch")
	}
}
