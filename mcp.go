package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"unicode/utf16"
)

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
	Ctx    context.Context `json:"-"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError,omitempty"`
}

func textResult(text string, isError bool) toolResult {
	var tr toolResult
	tr.Content = []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "text", Text: text}}
	tr.IsError = isError
	return tr
}

// ---------- Google News RSS search (no AI needed) ----------

var tools = []toolDef{
	{
		Name:        "search_news",
		Description: "Search Google News and/or Bing News RSS for a keyword. No AI needed, so it is instant. Returns newest-first headlines with outlet, relative publish time, real URLs and short S-ids. Supports since (e.g. 24h) and lang/region. Use this whenever the user asks to search news.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords, e.g. Nepal"},"engines":{"type":"string","description":"Optional. google, bing, or 'google,bing' (default both)."},"since":{"type":"string","description":"Optional. 24h, 7d, or an RFC3339 timestamp."},"lang":{"type":"string","description":"Optional. Language tag, default en-US."},"region":{"type":"string","description":"Optional. Region code, default US."},"max_results":{"type":"integer","description":"Optional. Maximum headlines."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["query"]}`),
	},
	{
		Name:        "briefing",
		Description: "One call that searches both news engines, dedupes and clusters stories across outlets, and returns the top story clusters with source counts and first-seen times. No AI needed.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Topic or keywords"},"max_results":{"type":"integer","description":"Optional. Maximum clusters."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["topic"]}`),
	},
	{
		Name:        "research",
		Description: "Search a topic, read the top articles in parallel, and return an extractive digest with numbered citations. No model summarisation is used.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Topic or keywords"},"max_articles":{"type":"integer","description":"Optional. Articles to read (default 3, max 12)."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["topic"]}`),
	},
	{
		Name:        "whats_new",
		Description: "Show headlines first seen since a time and stories that are rising (seen 3+ times), from the local history store.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"since":{"type":"string","description":"Optional. 24h (default), 7d, or RFC3339."},"max_results":{"type":"integer","description":"Optional. Maximum items per section."}}}`),
	},
	{
		Name:        "expand",
		Description: "Expand a short ID (S/C/A/N/R) from a previous tool result into its full stored detail. Process-local, so use it in the same session.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Short ID from a previous result, e.g. C1 or A2."}},"required":["id"]}`),
	},
	{
		Name:        "feed_trends",
		Description: "Fetch several public RSS/Atom feeds in parallel and return their latest headlines grouped by source, plus common-term counts across all titles. Use when the user asks for trends or latest news across multiple sites without one keyword (TechCrunch, BBC, Reuters, The Verge, Wired, Hacker News, NYT, etc.).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"feeds":{"type":"array","items":{"type":"string"},"description":"Optional. Feed names or URLs; omit to use the default catalog of 10 feeds."},"per_feed":{"type":"integer","description":"Optional. Maximum headlines per feed (default 8)."},"top_terms":{"type":"integer","description":"Optional. Number of common terms to count (default 15)."}}}`),
	},
	{
		Name:        "doctor",
		Description: "Diagnose this server: LM Studio reachability, loaded model, model JSON reliability, feed health, robots/rate-limit policy and config paths. No page scraping.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	},
	{
		Name:        "verify_claim",
		Description: "Fetch a URL and verify whether a phrase appears in its visible or structured text. Returns verified true/false with an evidence snippet.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Page URL"},"phrase":{"type":"string","description":"Exact phrase to verify"}},"required":["url","phrase"]}`),
	},
	{
		Name:        "extract",
		Description: "Extract repeated items from ANY page (articles, products, jobs, tables, listings) as JSON rows with evidence. It tries feeds/sitemaps/CMS JSON, embedded JSON-LD/OpenGraph/Next data, deterministic DOM structure, then a validated model recipe, and Goja JS only as a last resort. Returns method, confidence and warnings. Use this whenever the page type is not known in advance.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain"},"fields":{"type":"string","description":"Comma-separated fields, e.g. 'title, url, price, date'. Default: title,url."},"contains":{"type":"string","description":"Optional keyword filter applied to titles and URLs."},"max_results":{"type":"integer","description":"Optional. Maximum rows to return."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["url"]}`),
	},
	{
		Name:        "list_site_news",
		Description: "Visit a news website (URL or bare domain) and list its article titles with URLs. Thin wrapper over extract(title,url) using the same cheap-first ladder: it usually needs no model call. Use this when the user asks to visit a site and list news.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain, e.g. thehimalayantimes.com"},"contains":{"type":"string","description":"Optional keyword; keep only titles/URLs containing it (case-insensitive). Omit for all headlines."},"max_results":{"type":"integer","description":"Optional. Maximum headlines to return. Omit for all."},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes the static DOM first and only uses Goja if needed; true forces JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
	{
		Name:        "read_page",
		Description: "Open a URL or article and return ONLY its own main content as clean Markdown: headline, date, body text, images, lists and quotes in posting order. Navigation, related stories, comments, ads and sidebars are removed. The loaded model designs include/exclude XPaths on the fly. Use this when the user asks to open/read a page or article.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain of the page/article to read"},"max_chars":{"type":"integer","description":"Optional. Cap output characters."},"offset":{"type":"integer","description":"Optional. Skip this many characters (pagination)."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes first; true forces Goja JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
}

// toolAliases keeps older prompts working while the advertised names stay short
// and action-oriented. Aliases are not listed, so they cost no context.
var toolAliases = map[string]string{
	"search_bing_news":   "search_news",
	"search_google_news": "search_news",
	"bing_news_search":   "search_news",
	"search_bing":        "search_news",
	"bing_search":        "search_news",
	"google_rss_search":  "search_news",
	"search_rss":         "search_news",
	"trending_topics":    "feed_trends",
	"analyze_feeds":      "feed_trends",
	"rss_trends":         "feed_trends",
	"multi_feed_news":    "feed_trends",
	"scrape_site":        "list_site_news",
	"list_news":          "list_site_news",
	"extract_items":      "extract",
	"extract_fields":     "extract",
	"scrape":             "extract",
	"page_to_markdown":   "read_page",
	"read_article":       "read_page",
}

func canonicalToolName(name string) string {
	if canonical, ok := toolAliases[strings.ToLower(strings.TrimSpace(name))]; ok {
		return canonical
	}
	return strings.TrimSpace(name)
}

func stringArg(args map[string]any, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func argInt(args map[string]any, key string, fallback int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	var n int
	switch x := v.(type) {
	case float64:
		n = int(x)
	case int:
		n = x
	case string:
		if _, err := fmt.Sscanf(x, "%d", &n); err != nil {
			return fallback
		}
	default:
		return fallback
	}
	if n < 1 {
		return fallback
	}
	return n
}

func handleToolsCall(params json.RawMessage, ctx context.Context) toolResult {
	var req struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return textResult("bad tools/call params: "+err.Error(), true)
	}
	args := req.Arguments
	if args == nil {
		args = map[string]any{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	args["_ctx"] = ctx
	logf("tools/call %s %s", req.Name, truncate(mustJSON(args), 300))
	name := canonicalToolName(req.Name)
	if name != strings.TrimSpace(req.Name) {
		logf("tool alias: %s -> %s", req.Name, name)
	}
	switch name {
	case "search_news":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			if _, present := args["query"]; present {
				return textResult("argument 'query' must be a non-empty string", true)
			}
			return textResult("missing required argument: query", true)
		}
		since, serr := parseSince(stringArg(args, "since"))
		if serr != nil {
			return textResult("search_news failed: "+serr.Error(), true)
		}
		out, err := searchNews(q, normalizeEngines(args["engines"]), since,
			stringArg(args, "lang"), stringArg(args, "region"), argInt(args, "max_results", 100))
		if err != nil {
			return textResult("search_news failed: "+err.Error(), true)
		}
		return textResult(wrapWebResult(clipForBudget(out, argInt(args, "budget_tokens", 0))), false)
	case "feed_trends":
		out := feedTrends(resolveFeeds(args), argInt(args, "per_feed", 8), argInt(args, "top_terms", 15))
		return textResult(wrapWebResult(clipForBudget(out, argInt(args, "budget_tokens", 0))), false)
	case "whats_new":
		out := whatsNew(stringArg(args, "since"), argInt(args, "max_results", 0))
		return textResult(out, false)
	case "briefing":
		topic := stringArg(args, "topic")
		if topic == "" {
			return textResult("missing required argument: topic", true)
		}
		out := briefing(topic, argInt(args, "max_results", 8), argInt(args, "budget_tokens", 0))
		return textResult(wrapWebResult(out), false)
	case "research":
		topic := stringArg(args, "topic")
		if topic == "" {
			return textResult("missing required argument: topic", true)
		}
		out := researchTopic(topic, argInt(args, "max_articles", 3), argInt(args, "budget_tokens", 0))
		return textResult(wrapWebResult(out), false)
	case "expand":
		id := stringArg(args, "id")
		if id == "" {
			return textResult("missing required argument: id", true)
		}
		if detail, ok := getDetail(id); ok {
			return textResult(detail+"\nnext: expand(id=\"...\") or read_page(url=\"...\")", false)
		}
		return textResult("no stored detail for id "+id+" (short IDs are session-local)", true)
	case "doctor":
		return textResult(doctor(), false)
	case "verify_claim":
		raw := stringArg(args, "url")
		phrase := stringArg(args, "phrase")
		if raw == "" || phrase == "" {
			return textResult("verify_claim requires url and phrase", true)
		}
		return textResult(wrapWebResult(verifyClaim(raw, phrase)), false)
	case "extract":
		raw, _ := args["url"].(string)
		if strings.TrimSpace(raw) == "" {
			raw, _ = args["site"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			if _, present := args["url"]; present {
				return textResult("argument 'url' must be a non-empty string", true)
			}
			return textResult("missing required argument: url", true)
		}
		fields := normalizeFields(args["fields"])
		res, err := runExtraction(raw, fields, args)
		if err != nil {
			return textResult("extract failed: "+err.Error(), true)
		}
		out := extractResultJSON(res, argInt(args, "max_results", 0))
		out = clipForBudget(out, argInt(args, "budget_tokens", 0))
		out = strings.TrimRight(out, "\n") + "\nnext: expand(id=\"R1\") or read_page(url=\"" + raw + "\")"
		return textResult(wrapWebResult(out), false)
	case "list_site_news":
		raw, _ := args["url"].(string)
		if strings.TrimSpace(raw) == "" {
			raw, _ = args["site"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			if _, present := args["url"]; present {
				return textResult("argument 'url' must be a non-empty string", true)
			}
			return textResult("missing required argument: url", true)
		}
		contains, _ := args["contains"].(string)
		listArgs := map[string]any{}
		for k, v := range args {
			listArgs[k] = v
		}
		listArgs["_list_mode"] = true
		res, err := runExtraction(raw, []string{"title", "url"}, listArgs)
		if err != nil {
			return textResult("list_site_news failed: "+err.Error(), true)
		}
		return textResult(wrapWebResult(formatExtractionAsList(res, contains, argInt(args, "max_results", 0))), false)
	case "read_page":
		raw, _ := args["url"].(string)
		if strings.TrimSpace(raw) == "" {
			raw, _ = args["site"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			if _, present := args["url"]; present {
				return textResult("argument 'url' must be a non-empty string", true)
			}
			return textResult("missing required argument: url", true)
		}
		out, err := pageToMarkdown(raw, args)
		if err != nil {
			msg := "read_page failed: " + err.Error()
			if strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "HTTP 429") {
				host := ""
				if parsed, pe := url.Parse(raw); pe == nil {
					host = parsed.Hostname()
				}
				siteHost := strings.TrimPrefix(host, "www.")
				msg += fmt.Sprintf("\nnext: search_news(query=\"site:%s today\", engines=\"google,bing\") or briefing(topic=\"...\") - this URL is blocked by the site, try another", siteHost)
			}
			return textResult(msg, true)
		}
		offset := argInt(args, "offset", 0)
		runes := []rune(out)
		if offset > 0 && offset < len(runes) {
			out = string(runes[offset:])
		}
		if maxChars := argInt(args, "max_chars", 0); maxChars > 0 && len([]rune(out)) > maxChars {
			out = string([]rune(out)[:maxChars]) + "\n[truncated - raise max_chars or use offset]"
		}
		out = clipForBudget(out, argInt(args, "budget_tokens", 0))
		out = strings.TrimRight(out, "\n") + "\nnext: expand(id=\"S1\") or research(topic=\"...\")"
		return textResult(wrapWebResult(out), false)
	default:
		return textResult("unknown tool: "+req.Name, true)
	}
}

func handle(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &init); err != nil {
				return nil, &rpcError{Code: -32600, Message: "invalid initialize params: " + err.Error()}
			}
		}
		pv := init.ProtocolVersion
		if pv == "" {
			pv = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "inkling-scraper", "version": "1.0.0"},
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return struct{}{}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		return handleToolsCall(req.Params, req.Ctx), nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

// safeHandle converts a panic inside a handler into a JSON-RPC internal
// error so one bad request can never take down the whole MCP server.
func safeHandle(req rpcRequest) (res any, rerr *rpcError) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			rerr = &rpcError{Code: -32603, Message: fmt.Sprintf("internal error: %v", r)}
			logf("panic handling %s: %v", req.Method, r)
		}
	}()
	return handle(req)
}

// asciiJSON emits JSON with all non-ASCII characters as \uXXXX escapes. Some
// MCP hosts decode stdio as the system ANSI codepage and otherwise display
// UTF-8 text as mojibake. \u escapes are pure ASCII and decode correctly in
// every JSON parser.
func asciiJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","result":null,"error":{"code":-32603,"message":"serialization failed"}}`)
	}
	var out strings.Builder
	out.Grow(len(b))
	for _, r := range string(b) {
		if r < 128 {
			out.WriteRune(r)
			continue
		}
		if r > 0xFFFF {
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, "\\u%04X\\u%04X", hi, lo)
		} else {
			fmt.Fprintf(&out, "\\u%04X", r)
		}
	}
	return []byte(out.String())
}

func main() {
	logf("ready (pid %d) - stdio JSON-RPC; no model calls at init", os.Getpid())
	clearCaches()
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	var encMu sync.Mutex
	var outstanding sync.WaitGroup
	cancels := struct {
		sync.Mutex
		m map[string]context.CancelFunc
	}{m: map[string]context.CancelFunc{}}
	write := func(resp rpcResponse) {
		encMu.Lock()
		defer encMu.Unlock()
		if _, err := os.Stdout.Write(append(asciiJSON(resp), '\n')); err != nil {
			fmt.Fprintf(os.Stderr, "write response: %v\n", err)
		}
	}

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			fmt.Fprintf(os.Stderr, "bad json-rpc line: %v\n", err)
			continue
		}
		logf("<- %s (id=%s)", req.Method, string(req.ID))

		if req.Method == "notifications/cancelled" {
			var cp struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(req.Params, &cp)
			key := string(bytes.Trim(cp.RequestID, `"`))
			cancels.Lock()
			if cancel := cancels.m[key]; cancel != nil {
				cancel()
				delete(cancels.m, key)
				logf("cancelled request %s", key)
			}
			cancels.Unlock()
			continue
		}

		if len(req.ID) == 0 { // notification: no response, handled inline
			_, _ = safeHandle(req)
			continue
		}

		ctx, cancel := context.WithCancel(context.Background())
		key := string(req.ID)
		cancels.Lock()
		cancels.m[key] = cancel
		cancels.Unlock()
		work := req
		work.Ctx = ctx
		outstanding.Add(1)
		go func() {
			defer outstanding.Done()
			defer cancel()
			result, rpcErr := safeHandle(work)
			cancels.Lock()
			delete(cancels.m, key)
			cancels.Unlock()
			if ctx.Err() != nil && rpcErr == nil {
				rpcErr = &rpcError{Code: -32000, Message: "request cancelled"}
			}
			if rpcErr != nil {
				logf("-> %s error %d: %s", work.Method, rpcErr.Code, rpcErr.Message)
			}
			resp := rpcResponse{JSONRPC: "2.0", ID: work.ID, Result: result, Error: rpcErr}
			if resp.Result == nil && resp.Error == nil {
				resp.Result = struct{}{}
			}
			write(resp)
		}()
	}
	outstanding.Wait()
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "stdin read error: %v\n", err)
		os.Exit(1)
	}
}
