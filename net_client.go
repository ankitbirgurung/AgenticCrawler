package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	publicClientMu         sync.Mutex
	publicClientInst       *http.Client
	publicClientAllowLocal bool
)

// publicClient is the single outbound client for non-page fetches (RSS feeds,
// sitemaps, CMS JSON). It uses the same pinned-dialer SSRF protection as the
// browser stack. Environment proxies are deliberately ignored: a proxy dial
// would bypass IP pinning.
func publicClient() *http.Client {
	publicClientMu.Lock()
	defer publicClientMu.Unlock()
	allowLocal := envBool("INKLING_ALLOW_LOCAL") // local tests only
	if publicClientInst == nil || allowLocal != publicClientAllowLocal {
		p := DefaultBrowserProfile()
		p.AllowLocal = allowLocal // feeds are public unless explicitly testing locally
		publicClientInst = &http.Client{
			Transport: buildTransport(p, ""),
			Timeout:   25 * time.Second,
		}
		publicClientAllowLocal = allowLocal
	}
	return publicClientInst
}

// httpGetPublic performs a GET through the shared SSRF-safe client.
func httpGetPublic(ctx context.Context, rawURL string, headers map[string]string, limit int64) ([]byte, int, error) {
	body, status, _, err := httpGetPublicHeaders(ctx, rawURL, headers, limit)
	return body, status, err
}

// httpGetPublicHeaders also returns response headers so feeds can use
// ETag / Last-Modified conditional requests.
func httpGetPublicHeaders(ctx context.Context, rawURL string, headers map[string]string, limit int64) ([]byte, int, http.Header, error) {
	u := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, 0, nil, fmt.Errorf("unsupported URL scheme in %q", u)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", requestUserAgent())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := publicClient().Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	if limit <= 0 {
		limit = 8 * 1024 * 1024
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, resp.StatusCode, nil, fmt.Errorf("read response: %w", err)
	}
	return body, resp.StatusCode, resp.Header.Clone(), nil
}
