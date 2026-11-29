package main

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Configuration is read from the environment only. No config file is needed
// for Phase 0; Phase 3 will add an editable feed catalog.
const (
	defaultLMBase   = "http://127.0.0.1:1234"
	honestUserAgent = "inkling-mcp/1.0 (local-first research agent; +https://localhost)"
	chromeUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return fallback
	}
	return n
}

// lmBaseURL is the configurable LM Studio address. The server never loads or
// selects a model itself; it only talks to the already-running host.
func lmBaseURL() string {
	return strings.TrimRight(envString("INKLING_LM_ENDPOINT", defaultLMBase), "/")
}

func lmChatEndpoint() string        { return lmBaseURL() + "/v1/chat/completions" }
func lmCompletionsEndpoint() string { return lmBaseURL() + "/v1/completions" }
func lmModelsEndpoint() string      { return lmBaseURL() + "/api/v1/models" }

// chromeImpersonation makes uTLS/UA-CH/Sec-Fetch/navigator.webdriver mimic
// Chrome. It is opt-in; the default is an honest, identifiable client.
func chromeImpersonation() bool { return envBool("INKLING_CHROME_IMPERSONATION") }

// ignoreRobots is for local testing only.
func ignoreRobots() bool { return envBool("INKLING_IGNORE_ROBOTS") }

// hostDelay is the minimum interval between requests to one host. Override
// with INKLING_RATE_LIMIT_MS=0 for local testing.
func hostDelay() time.Duration {
	return time.Duration(envInt("INKLING_RATE_LIMIT_MS", 200)) * time.Millisecond
}

// requestUserAgent returns the UA for this build.
func requestUserAgent() string {
	if chromeImpersonation() {
		return chromeUserAgent
	}
	return honestUserAgent
}
