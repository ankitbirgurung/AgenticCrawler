package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Politeness is process-local: no persistent cache of pages or selectors.
// robots.txt rules are cached per host for the lifetime of the process only.
type robotRule struct {
	prefix string
	allow  bool
}

type robotRules struct {
	rules []robotRule
}

var (
	politeMu      sync.Mutex
	robotsCache   = map[string]*robotRules{}
	lastHostCall  = map[string]time.Time{}
	robotsFetched = map[string]bool{}
)

func hostKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return strings.TrimSpace(rawURL)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func parseRobots(body []byte, userAgent string) *robotRules {
	ua := strings.ToLower(strings.Fields(userAgent)[0])
	active := false
	ourGroup := false
	r := &robotRules{}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		val := strings.TrimSpace(parts[1])
		switch key {
		case "user-agent":
			v := strings.ToLower(val)
			ourGroup = v == "*" || strings.Contains(v, ua)
			active = ourGroup
		case "disallow", "allow":
			if !active {
				continue
			}
			if key == "disallow" && val == "" {
				continue // empty Disallow means allow everything
			}
			r.rules = append(r.rules, robotRule{prefix: val, allow: key == "allow"})
		}
	}
	return r
}

func robotsFor(ctx context.Context, rawURL string) (*robotRules, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	key := hostKey(rawURL)
	politeMu.Lock()
	cached, ok := robotsCache[key]
	politeMu.Unlock()
	if ok {
		return cached, nil
	}
	robotsURL := u.Scheme + "://" + u.Host + "/robots.txt"
	body, status, err := httpGetPublic(ctx, robotsURL, nil, 512*1024)
	if err != nil || status != 200 {
		r := &robotRules{} // unreachable robots.txt means no known restrictions
		politeMu.Lock()
		robotsCache[key] = r
		robotsFetched[key] = true
		politeMu.Unlock()
		return r, nil
	}
	r := parseRobots(body, requestUserAgent())
	politeMu.Lock()
	robotsCache[key] = r
	robotsFetched[key] = true
	politeMu.Unlock()
	return r, nil
}

func robotsAllow(ctx context.Context, rawURL string) error {
	if ignoreRobots() {
		return nil
	}
	r, err := robotsFor(ctx, rawURL)
	if err != nil {
		return fmt.Errorf("robots check: %w", err)
	}
	u, parseErr := url.Parse(rawURL)
	if parseErr != nil {
		return nil
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	bestLen, allowed := -1, true
	for _, rule := range r.rules {
		if strings.HasPrefix(path, rule.prefix) && len(rule.prefix) > bestLen {
			bestLen, allowed = len(rule.prefix), rule.allow
		}
	}
	if !allowed {
		return fmt.Errorf("robots.txt disallows %s (set INKLING_IGNORE_ROBOTS=1 for local testing only)", path)
	}
	return nil
}

// waitForHost enforces a minimum interval between requests to one host.
func waitForHost(ctx context.Context, rawURL string) error {
	delay := hostDelay()
	if delay <= 0 {
		return nil
	}
	key := hostKey(rawURL)
	politeMu.Lock()
	last, has := lastHostCall[key]
	if !has {
		lastHostCall[key] = time.Now()
		politeMu.Unlock()
		return nil
	}
	wait := time.Until(last.Add(delay))
	if wait <= 0 {
		lastHostCall[key] = time.Now()
		politeMu.Unlock()
		return nil
	}
	lastHostCall[key] = time.Now().Add(wait)
	politeMu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// politeGet fetches syndication feeds. robots.txt governs crawled web pages;
// RSS/Atom endpoints are published for machine consumption, so they are exempt
// from robots checks but still rate-limited per host.
func politeGet(ctx context.Context, rawURL string, headers map[string]string, limit int64) ([]byte, int, error) {
	body, status, _, err := politeGetHeaders(ctx, rawURL, headers, limit)
	return body, status, err
}

func politeGetHeaders(ctx context.Context, rawURL string, headers map[string]string, limit int64) ([]byte, int, http.Header, error) {
	if err := waitForHost(ctx, rawURL); err != nil {
		return nil, 0, nil, err
	}
	return httpGetPublicHeaders(ctx, rawURL, headers, limit)
}
