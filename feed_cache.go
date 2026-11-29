package main

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Feed responses are cached in memory only, with conditional revalidation.
// The cache stores raw feed bytes, never model-designed selectors.
type feedEntry struct {
	Body         []byte
	ETag         string
	LastModified string
	Fetched      time.Time
}

type feedFetch struct {
	body []byte
	err  error
}

type feedSlot struct {
	done   chan struct{}
	result feedFetch
}

const feedRevalidateAfter = 10 * time.Minute

var feedCache = struct {
	sync.Mutex
	responses map[string]feedEntry
	inflight  map[string]*feedSlot
}{responses: map[string]feedEntry{}, inflight: map[string]*feedSlot{}}

// fetchFeedCached coalesces concurrent requests for the same feed and sends
// If-None-Match / If-Modified-Since when a recent copy is available.
func fetchFeedCached(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	feedCache.Lock()
	if slot, ok := feedCache.inflight[rawURL]; ok {
		feedCache.Unlock()
		select {
		case <-slot.done:
			return slot.result.body, slot.result.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	slot := &feedSlot{done: make(chan struct{})}
	feedCache.inflight[rawURL] = slot
	cached := feedCache.responses[rawURL]
	feedCache.Unlock()

	headers := map[string]string{"Accept": "application/rss+xml, application/atom+xml, text/xml, */*"}
	if !cached.Fetched.IsZero() && time.Since(cached.Fetched) < feedRevalidateAfter {
		if cached.ETag != "" {
			headers["If-None-Match"] = cached.ETag
		}
		if cached.LastModified != "" {
			headers["If-Modified-Since"] = cached.LastModified
		}
	} else {
		cached = feedEntry{}
	}
	body, status, hdr, err := politeGetHeaders(ctx, rawURL, headers, limit)
	result := feedFetch{body: body, err: err}
	if status == 304 && len(cached.Body) > 0 {
		result = feedFetch{body: cached.Body}
	} else if err == nil && status == 200 {
		feedCache.Lock()
		feedCache.responses[rawURL] = feedEntry{
			Body:         append([]byte(nil), body...),
			ETag:         strings.TrimSpace(hdr.Get("ETag")),
			LastModified: strings.TrimSpace(hdr.Get("Last-Modified")),
			Fetched:      time.Now(),
		}
		feedCache.Unlock()
	}
	feedCache.Lock()
	slot.result = result
	close(slot.done)
	delete(feedCache.inflight, rawURL)
	feedCache.Unlock()
	return result.body, result.err
}
