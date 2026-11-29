package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

func feedsConfigPath() string {
	if v := strings.TrimSpace(os.Getenv("INKLING_FEEDS_FILE")); v != "" {
		return v
	}
	return filepath.Join(dataDir(), "feeds.json")
}

// loadFeedCatalog reads the editable feed catalog. On first use it writes the
// built-in defaults so the user can edit them with any text editor.
func loadFeedCatalog() []feedSource {
	path := feedsConfigPath()
	b, err := os.ReadFile(path)
	if err != nil {
		if data, e := json.MarshalIndent(defaultFeeds, "", "  "); e == nil {
			if os.MkdirAll(filepath.Dir(path), 0700) == nil {
				_ = os.WriteFile(path, data, 0600)
			}
		}
		return defaultFeeds
	}
	var out []feedSource
	if json.Unmarshal(b, &out) != nil || len(out) == 0 {
		return defaultFeeds
	}
	return out
}
