package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

func tokenizeTitle(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range reNonWord.Split(strings.ToLower(stripInvisible(s)), -1) {
		t := strings.TrimSpace(raw)
		if len([]rune(t)) < 2 || stopWords[t] || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// clusterKey is a stable, content-derived id: a small model can quote it.
func clusterKey(title string) string {
	tokens := tokenizeTitle(title)
	if len(tokens) > 6 {
		tokens = tokens[:6]
	}
	sort.Strings(tokens)
	return strings.Join(tokens, " ")
}

func jaccard(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	setA := map[string]bool{}
	for _, t := range a {
		setA[t] = true
	}
	common := 0
	for _, t := range b {
		if setA[t] {
			common++
		}
	}
	union := len(setA) + len(b) - common
	if union == 0 {
		return 0
	}
	return float64(common) / float64(union)
}

type storyItem struct {
	Title  string
	URL    string
	Source string
	Time   time.Time
}

type storyCluster struct {
	Key            string
	Titles         []string
	URLs           []string
	Outlets        map[string]bool
	First          time.Time
	Count          int
	Representative string
}

func clusterStories(items []storyItem) []storyCluster {
	var clusters []storyCluster
	for _, it := range items {
		tokens := tokenizeTitle(it.Title)
		bestIdx, bestSim := -1, 0.45
		for i := range clusters {
			sim := jaccard(tokens, tokenizeTitle(clusters[i].Representative))
			if sim > bestSim {
				bestIdx, bestSim = i, sim
			}
		}
		if bestIdx < 0 {
			clusters = append(clusters, storyCluster{
				Key: clusterKey(it.Title), Representative: it.Title,
				Outlets: map[string]bool{}, First: it.Time,
			})
			bestIdx = len(clusters) - 1
		}
		c := &clusters[bestIdx]
		c.Titles = append(c.Titles, it.Title)
		c.URLs = append(c.URLs, it.URL)
		if it.Source != "" {
			c.Outlets[it.Source] = true
		}
		c.Count++
		if !it.Time.IsZero() && (c.First.IsZero() || it.Time.Before(c.First)) {
			c.First = it.Time
		}
	}
	sort.SliceStable(clusters, func(i, j int) bool { return clusters[i].Count > clusters[j].Count })
	return clusters
}

func formatClusters(clusters []storyCluster, top int, maxChars int) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Story clusters: %d\n", len(clusters)))
	shown := 0
	for _, c := range clusters {
		if top > 0 && shown >= top {
			break
		}
		shown++
		first := ""
		if !c.First.IsZero() {
			first = c.First.Format("15:04")
		}
		outlets := make([]string, 0, len(c.Outlets))
		for o := range c.Outlets {
			outlets = append(outlets, o)
		}
		sort.Strings(outlets)
		sb.WriteString(fmt.Sprintf("\nC%d. %s\n    %d outlets, first seen %s\n    %s\n",
			shown, c.Representative, len(outlets), first, bestClusterURL(c.URLs)))
	}
	s := sb.String()
	if maxChars > 0 && len(s) > maxChars {
		s = s[:maxChars] + "\n[truncated]"
	}
	return s
}

// bestClusterURL prefers a publisher URL over a Google News redirect when a
// cluster contains links from more than one engine.
func bestClusterURL(urls []string) string {
	for _, u := range urls {
		if !strings.Contains(strings.ToLower(u), "news.google.com/rss") {
			return u
		}
	}
	return firstURL(urls)
}

func firstURL(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	return urls[0]
}
