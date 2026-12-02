package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type modelProfile struct {
	Model    string
	JSONOK   bool
	Latency  time.Duration
	Weak     bool
	ProbedAt time.Time
	Note     string
}

var modelProbe = struct {
	sync.Mutex
	profile modelProfile
	done    bool
}{}

// probeModelReliability runs a tiny JSON request against the already-loaded model. It is
// lazy: no model call at startup, and the server never loads or selects models.
func probeModelReliability() modelProfile {
	modelProbe.Lock()
	if modelProbe.done {
		p := modelProbe.profile
		modelProbe.Unlock()
		return p
	}
	modelProbe.Unlock()

	p := modelProfile{Model: "none", ProbedAt: time.Now()}
	loaded, err := loadedLLMs()
	if err != nil || len(loaded) == 0 {
		p.Note = "no model loaded or LM Studio unreachable"
		p.Weak = true
	} else {
		p.Model = loaded[0]
		body, _ := json.Marshal(map[string]any{
			"model": p.Model, "prompt": "OUTPUT ONLY JSON: {\"ok\":true}", "max_tokens": 24,
			"temperature": 0, "stream": true,
		})
		client := &http.Client{Timeout: 12 * time.Second}
		start := time.Now()
		content, _, perr := streamUntil(client, lmCompletionsEndpoint(), body, func(s string) bool {
			return strings.Contains(s, `"ok"`) && strings.Contains(s, "true")
		})
		p.Latency = time.Since(start)
		if perr != nil {
			p.Note = perr.Error()
			p.Weak = true
		} else {
			var probe struct {
				OK bool `json:"ok"`
			}
			p.JSONOK = json.Unmarshal([]byte(firstJSONObject(content)), &probe) == nil && probe.OK
			p.Weak = !p.JSONOK || p.Latency > 8*time.Second
			if p.Weak && p.Note == "" {
				p.Note = "unreliable JSON or slow response"
			}
		}
	}
	modelProbe.Lock()
	modelProbe.profile = p
	modelProbe.done = true
	modelProbe.Unlock()
	logf("model adaptive probe: model=%s json=%v latency=%s weak=%v", p.Model, p.JSONOK, p.Latency.Round(time.Millisecond), p.Weak)
	return p
}

func modelIsUnreliable() bool {
	return probeModelReliability().Weak
}

func firstJSONObject(s string) string {
	start := strings.Index(s, "{")
	if start < 0 {
		return ""
	}
	end := strings.LastIndex(s, "}")
	if end <= start {
		return ""
	}
	return s[start : end+1]
}

func check_server() string {
	var sb strings.Builder
	sb.WriteString("Inkling server diagnostics\n")

	p := probeModelReliability()
	loaded, lerr := loadedLLMs()
	if lerr != nil {
		sb.WriteString(fmt.Sprintf("LM Studio: unreachable (%v)\n", lerr))
	} else {
		sb.WriteString(fmt.Sprintf("LM Studio: reachable at %s, loaded models: %s\n", lmBaseURL(), joinOrNone(loaded)))
	}
	sb.WriteString(fmt.Sprintf("Model probe: model=%s json_ok=%v latency=%s weak=%v %s\n",
		p.Model, p.JSONOK, p.Latency.Round(time.Millisecond), p.Weak, p.Note))
	sb.WriteString(fmt.Sprintf("Policy: chrome_impersonation=%v robots_ignored=%v host_delay=%s feeds_file=%s history_file=%s\n",
		chromeImpersonation(), ignoreRobots(), hostDelay(), feedsConfigPath(), historyPath()))

	catalog := loadFeedCatalog()
	check := catalog
	if len(check) > 3 {
		check = check[:3]
	}
	var wg sync.WaitGroup
	statuses := make([]string, len(check))
	client := &http.Client{Timeout: 8 * time.Second}
	for i, src := range check {
		wg.Add(1)
		go func(i int, src feedSource) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, src.URL, nil)
			if err != nil {
				statuses[i] = fmt.Sprintf("%s: invalid URL", src.Name)
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				statuses[i] = fmt.Sprintf("%s: %v", src.Name, err)
				return
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			statuses[i] = fmt.Sprintf("%s: HTTP %d", src.Name, resp.StatusCode)
		}(i, src)
	}
	wg.Wait()
	sb.WriteString(fmt.Sprintf("Feeds checked: %d\n", len(check)))
	for _, s := range statuses {
		sb.WriteString("  " + s + "\n")
	}
	sb.WriteString("next: find_headlines(query=\"...\") or scan_feeds()")
	return sb.String()
}

func checkClaimOnPage(rawURL, phrase string) string {
	phrase = strings.TrimSpace(phrase)
	if phrase == "" {
		return "check_claim failed: missing phrase"
	}
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "check_claim failed: missing url"
	}
	if !strings.HasPrefix(u, "http") {
		u = "https://" + u
	}
	page, finalURL, warnings, err := fetchRenderedPage(u, map[string]any{"render_js": "false"})
	if err != nil {
		return fmt.Sprintf("check_claim failed: %v%s", err, renderWarningsLine(warnings))
	}
	doc, perr := parseHTML(page)
	if perr != nil {
		return "check_claim failed: HTML parse error: " + perr.Error()
	}
	normalize := func(s string) string {
		return strings.ToLower(reSpace.ReplaceAllString(stripInvisible(s), " "))
	}
	needle := normalize(phrase)
	haystack := normalize(visibleNodeText(doc))
	verified := strings.Contains(haystack, needle)
	if !verified {
		for _, obj := range jsonLDObjects(doc) {
			if strings.Contains(normalize(fmt.Sprint(obj)), needle) {
				verified = true
				break
			}
		}
	}
	snippet := ""
	if i := strings.Index(haystack, needle); i >= 0 {
		lo, hi := i-80, i+len(needle)+160
		if lo < 0 {
			lo = 0
		}
		if hi > len(haystack) {
			hi = len(haystack)
		}
		snippet = haystack[lo:hi]
	}
	sb := &bytes.Buffer{}
	fmt.Fprintf(sb, "verified: %v\nurl: %s\nphrase: %s\n", verified, finalURL, phrase)
	if snippet != "" {
		fmt.Fprintf(sb, "evidence: %s\n", snippet)
	}
	if len(warnings) > 0 {
		sb.WriteString(renderWarningsLine(warnings))
	}
	sb.WriteString("next: read_article(url=\"" + rawURL + "\") or digest_topic(topic=\"" + phrase + "\")")
	return sb.String()
}
