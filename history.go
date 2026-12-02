package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type historyItem struct {
	URL       string    `json:"url"`
	Title     string    `json:"title"`
	Source    string    `json:"source"`
	Cluster   string    `json:"cluster,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Count     int       `json:"count"`
}

type historyData struct {
	Items map[string]historyItem `json:"items"`
}

var historyMu sync.Mutex

func dataDir() string {
	if v := strings.TrimSpace(os.Getenv("INKLING_DATA_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), ".inkling")
	}
	return filepath.Join(home, ".inkling")
}

func historyPath() string {
	if v := strings.TrimSpace(os.Getenv("INKLING_HISTORY_FILE")); v != "" {
		return v
	}
	return filepath.Join(dataDir(), "history.json")
}

func loadHistoryLocked() historyData {
	data := historyData{Items: map[string]historyItem{}}
	b, err := os.ReadFile(historyPath())
	if err != nil {
		return data
	}
	if json.Unmarshal(b, &data) != nil || data.Items == nil {
		return historyData{Items: map[string]historyItem{}}
	}
	return data
}

func saveHistoryLocked(data historyData) {
	if err := os.MkdirAll(filepath.Dir(historyPath()), 0700); err != nil {
		logf("history dir: %v", err)
		return
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return
	}
	tmp := historyPath() + ".tmp"
	if os.WriteFile(tmp, b, 0600) != nil {
		return
	}
	_ = os.Rename(tmp, historyPath())
}

func recordItems(items []historyItem) {
	if len(items) == 0 {
		return
	}
	historyMu.Lock()
	defer historyMu.Unlock()
	data := loadHistoryLocked()
	now := time.Now().UTC()
	for _, it := range items {
		key := strings.ToLower(strings.TrimSpace(it.URL))
		if key == "" {
			continue
		}
		prev, ok := data.Items[key]
		if !ok {
			it.FirstSeen, it.LastSeen, it.Count = now, now, 1
		} else {
			it.FirstSeen, it.Count = prev.FirstSeen, prev.Count+1
			it.LastSeen = now
			if it.Cluster == "" {
				it.Cluster = prev.Cluster
			}
		}
		data.Items[key] = it
	}
	saveHistoryLocked(data)
}

func recordSearchHistory(hits []newsHit, topic string) {
	items := make([]historyItem, 0, len(hits))
	for _, h := range hits {
		items = append(items, historyItem{URL: h.URL, Title: h.Title, Source: h.Outlet, Cluster: clusterKey(h.Title), LastSeen: time.Now().UTC()})
	}
	recordItems(items)
}

func recordExtractHistory(res extractionResult) {
	items := make([]historyItem, 0, len(res.Rows))
	for _, r := range res.Rows {
		items = append(items, historyItem{
			URL: r.Values["url"], Title: r.Values["title"], Source: res.Method,
			Cluster: clusterKey(r.Values["title"]), LastSeen: time.Now().UTC(),
		})
	}
	recordItems(items)
}

func parseSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return time.Now().UTC().Add(-d), nil
	}
	// time.ParseDuration has no day/week units, which are natural for news.
	if m := regexp.MustCompile(`^(\d+)\s*([smhdw])$`).FindStringSubmatch(strings.ToLower(raw)); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := time.Second
		switch m[2] {
		case "m":
			unit = time.Minute
		case "h":
			unit = time.Hour
		case "d":
			unit = 24 * time.Hour
		case "w":
			unit = 7 * 24 * time.Hour
		}
		return time.Now().UTC().Add(-time.Duration(n) * unit), nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, ok := parseFeedTime(raw); ok {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("invalid since %q (use e.g. 24h or 2026-11-28T09:00:00Z)", raw)
}

func formatHistoryChanges(sinceRaw string, max int) string {
	since, err := parseSince(sinceRaw)
	if err != nil {
		return "history_since failed: " + err.Error()
	}
	historyMu.Lock()
	data := loadHistoryLocked()
	historyMu.Unlock()
	cut := since
	if cut.IsZero() {
		cut = time.Now().UTC().Add(-24 * time.Hour)
	}
	var fresh, rising []historyItem
	for _, it := range data.Items {
		if it.FirstSeen.After(cut) {
			fresh = append(fresh, it)
		}
		if it.Count >= 3 && it.LastSeen.After(cut) {
			rising = append(rising, it)
		}
	}
	sortHistory(fresh)
	sortHistory(rising)
	if max > 0 {
		if len(fresh) > max {
			fresh = fresh[:max]
		}
		if len(rising) > max {
			rising = rising[:max]
		}
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("What's new since %s: %d items\n", cut.Format(time.RFC3339), len(fresh)))
	for i, it := range fresh {
		sb.WriteString(fmt.Sprintf("\nN%d. %s — %s\n    %s\n", i+1, it.Title, it.Source, it.URL))
	}
	sb.WriteString(fmt.Sprintf("\nRising (seen 3+ times): %d\n", len(rising)))
	for i, it := range rising {
		sb.WriteString(fmt.Sprintf("\nR%d. %s (%d times)\n    %s\n", i+1, it.Title, it.Count, it.URL))
	}
	sb.WriteString("\nnext: brief_topic(topic=\"...\") or digest_topic(topic=\"...\")")
	return sb.String()
}

func sortHistory(items []historyItem) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].LastSeen.After(items[j-1].LastSeen); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}
