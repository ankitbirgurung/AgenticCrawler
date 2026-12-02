package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoctorOutput(t *testing.T) {
	out := check_server()
	for _, want := range []string{"Inkling server diagnostics", "LM Studio:", "Model probe:", "Policy:", "Feeds checked:", "next:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor missing %q: %s", want, out)
		}
	}
}

func TestVerifyClaim(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	t.Setenv("INKLING_RATE_LIMIT_MS", "0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><h1>Story</h1><p>The bridge opened in November 2026.</p></body></html>`)
	}))
	defer srv.Close()
	yes := checkClaimOnPage(srv.URL, "bridge opened in November 2026")
	if !strings.Contains(yes, "verified: true") || !strings.Contains(yes, "evidence:") {
		t.Fatalf("verify true failed: %s", yes)
	}
	no := checkClaimOnPage(srv.URL, "the moon is made of cheese")
	if !strings.Contains(no, "verified: false") {
		t.Fatalf("verify false failed: %s", no)
	}
}

func TestFeedCacheConditionalAndDedup(t *testing.T) {
	t.Setenv("INKLING_ALLOW_LOCAL", "1")
	t.Setenv("INKLING_RATE_LIMIT_MS", "0")
	var requests int32
	var conditional int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if r.Header.Get("If-None-Match") == "v1" {
			atomic.AddInt32(&conditional, 1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", "v1")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><item><title>A</title><link>https://x.test/a</link></item><item><title>B</title><link>https://x.test/b</link></item></channel></rss>`)
	}))
	defer srv.Close()
	url := srv.URL + "/feed.xml"
	body1, err := fetchFeedCached(context.Background(), url, 1024*1024)
	if err != nil || !strings.Contains(string(body1), "<title>A</title>") {
		t.Fatalf("first fetch: %v %s", err, body1)
	}
	body2, err := fetchFeedCached(context.Background(), url, 1024*1024)
	if err != nil || !bytes.Equal(body1, body2) || atomic.LoadInt32(&conditional) != 1 {
		t.Fatalf("conditional fetch: err=%v conditional=%d", err, conditional)
	}

	// In-flight dedup: reset cache and issue concurrent fetches.
	feedCache.Lock()
	delete(feedCache.responses, url)
	feedCache.Unlock()
	before := atomic.LoadInt32(&requests)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = fetchFeedCached(context.Background(), url, 1024*1024)
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&requests) - before; got != 1 {
		t.Fatalf("in-flight dedup: %d requests, want 1", got)
	}
}

func TestConcurrentRequestsAndCancellation(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><h1>Slow</h1><p>content</p></body></html>`)
	}))
	defer slow.Close()

	bin := filepath.Join(t.TempDir(), "inkling_mcp")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "INKLING_ALLOW_LOCAL=1", "INKLING_RATE_LIMIT_MS=0")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_article","arguments":{"url":%q}}}`, slow.URL+"/slow"),
	}
	for _, l := range lines {
		if _, err := io.WriteString(stdin, l+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	_, _ = io.WriteString(stdin, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/cancelled\",\"params\":{\"requestId\":3}}\n")
	_, _ = io.WriteString(stdin, "{\"jsonrpc\":\"2.0\",\"id\":4,\"method\":\"ping\"}\n")
	_ = stdin.Close()

	got := map[string]json.RawMessage{}
	var gotMu sync.Mutex
	sc := bufio.NewScanner(stdout)
	go func() {
		for sc.Scan() {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if json.Unmarshal(sc.Bytes(), &m) == nil && len(m.ID) > 0 {
				gotMu.Lock()
				got[string(m.ID)] = append(json.RawMessage(nil), sc.Bytes()...)
				gotMu.Unlock()
			}
		}
	}()
	deadline := time.After(8 * time.Second)
	for {
		gotMu.Lock()
		n := len(got)
		gotMu.Unlock()
		if n >= 4 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out; responses=%d stderr=%s", n, stderr.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	gotMu.Lock()
	defer gotMu.Unlock()
	if len(got["2"]) == 0 || len(got["4"]) == 0 {
		t.Fatal("ping responses missing - slow request blocked other calls")
	}
	var cancelled struct {
		Error *rpcError `json:"error"`
	}
	if json.Unmarshal(got["3"], &cancelled) != nil || cancelled.Error == nil || cancelled.Error.Code != -32000 {
		t.Fatalf("cancelled call should report -32000: %s", got["3"])
	}
}

func TestExtractJSONObject(t *testing.T) {
	if got := firstJSONObject("noise {\"ok\":true} trailing"); got != `{"ok":true}` {
		t.Fatalf("firstJSONObject = %q", got)
	}
}
