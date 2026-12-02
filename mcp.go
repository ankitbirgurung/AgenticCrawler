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
		Name:        "find_headlines",
		Description: "[FIND] Search Google/Bing News RSS by keyword. One call for headlines across outlets; returns S-ids, outlet names, relative publish time, direct URLs and opaque-URL flags. Use when you have a TOPIC and want headlines. Do not use for a URL you already have. Next: brief_topic(topic=...) for clusters or digest_topic(topic=...) for a cited read.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords, e.g. Nepal"},"engines":{"type":"string","description":"Optional. google, bing, or 'google,bing' (default both)."},"since":{"type":"string","description":"Optional. 24h, 7d, or an RFC3339 timestamp."},"lang":{"type":"string","description":"Optional. Language tag, default en-US."},"region":{"type":"string","description":"Optional. Region code, default US."},"max_results":{"type":"integer","description":"Optional. Maximum headlines."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["query"]}`),
	},
	{
		Name:        "brief_topic",
		Description: "[SYNTHESIZE] Topic to clustered story overview (dedupe + group by outlets). It does NOT fetch article pages. Use when you want the landscape fast and cheap. If you need quotes or citations use digest_topic(topic=...) instead. Next: show_detail(id=C1).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Topic or keywords"},"max_results":{"type":"integer","description":"Optional. Maximum clusters."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["topic"]}`),
	},
	{
		Name:        "digest_topic",
		Description: "[SYNTHESIZE] Topic to cited digest: search, read the top articles in parallel, return extractive text with [1] citations. Use when you need evidence from article bodies. Costs more than brief_topic; do not call both unless the user wants depth. Next: show_detail(id=A1) or read_article(url=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string","description":"Topic or keywords"},"max_articles":{"type":"integer","description":"Optional. Articles to read (default 3, max 12)."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["topic"]}`),
	},
	{
		Name:        "history_since",
		Description: "[HISTORY] Read the local history store; returns items first seen since a time and items rising (seen 3+ times). No network. Use to answer what changed since last time. Next: brief_topic(topic=...) or digest_topic(topic=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"since":{"type":"string","description":"Optional. 24h (default), 7d, or RFC3339."},"max_results":{"type":"integer","description":"Optional. Maximum items per section."}}}`),
	},
	{
		Name:        "show_detail",
		Description: "[LOOKUP] Expand a short ID from a previous result (S/C/A/N/R) into stored detail. Session-local. Use when a result says next: show_detail(id=C1) and you want the full text.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Short ID from a previous result, e.g. C1 or A2."}},"required":["id"]}`),
	},
	{
		Name:        "scan_feeds",
		Description: "[FEEDS] Scan the configured RSS/Atom feeds in parallel; returns each feed headlines plus AI-free story clusters (N outlets, first seen HH:MM). Use for a broad cross-site sweep with NO keyword. Do not use for one specific site homepage. Next: brief_topic(topic=...) or history_since(since=24h).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"feeds":{"type":"array","items":{"type":"string"},"description":"Optional. Feed names or URLs; omit to use the default catalog of 10 feeds."},"per_feed":{"type":"integer","description":"Optional. Maximum headlines per feed (default 8)."},"top_terms":{"type":"integer","description":"Optional. Number of common terms to count (default 15)."}}}`),
	},
	{
		Name:        "check_server",
		Description: "[META] Diagnose the server: LM Studio reachability, loaded model, model JSON reliability, feed health, robots/rate-limit policy and config paths. No scraping. Use when a tool behaves unexpectedly.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	},
	{
		Name:        "check_claim",
		Description: "[CHECK] URL plus an exact phrase to verified true/false with an evidence snippet. Use to confirm a specific statement on a known page. Next: read_article(url=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Page URL"},"phrase":{"type":"string","description":"Exact phrase to verify"}},"required":["url","phrase"]}`),
	},
	{
		Name:        "extract_fields",
		Description: "[EXTRACT] Known URL to structured JSON rows with the fields you name (e.g. title, price, url). Uses a cheap-first ladder (feeds, sitemaps, JSON-LD, DOM structure, validated model recipe, JS last). Use for products, jobs, listings, tables and unknown page types. Next: show_detail(id=R1) or read_article(url=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain"},"fields":{"type":"string","description":"Comma-separated fields, e.g. 'title, url, price, date'. Default: title,url."},"contains":{"type":"string","description":"Optional keyword filter applied to titles and URLs."},"max_results":{"type":"integer","description":"Optional. Maximum rows to return."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."}},"required":["url"]}`),
	},
	{
		Name:        "list_headlines",
		Description: "[EXTRACT] Site homepage or section URL to a headline list with URLs. This is extract_fields with fields=title,url plus a compact text layout. Use when you know the SITE but not an article. If you already have a full article URL use read_article(url=...) instead. Next: show_detail(id=S1) or read_article(url=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain, e.g. thehimalayantimes.com"},"contains":{"type":"string","description":"Optional keyword; keep only titles/URLs containing it (case-insensitive). Omit for all headlines."},"max_results":{"type":"integer","description":"Optional. Maximum headlines to return. Omit for all."},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes the static DOM first and only uses Goja if needed; true forces JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
	{
		Name:        "read_article",
		Description: "[READ] Article URL to clean Markdown with title/author/date/canonical/word count and method/confidence. Navigation, ads and related stories are removed. Use only on direct publisher URLs; NEVER on an opaque engine redirect from find_headlines. Next: check_claim(url=..., phrase=...).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain of the page/article to read"},"max_chars":{"type":"integer","description":"Optional. Cap output characters."},"offset":{"type":"integer","description":"Optional. Skip this many characters (pagination)."},"budget_tokens":{"type":"integer","description":"Optional. Approximate output token cap."},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes first; true forces Goja JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
}

// No legacy tool names are accepted. The advertised names are the only names;
// each one states its action and scope so the model cannot confuse them.
var toolAliases = map[string]string{}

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
	case "find_headlines":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			if _, present := args["query"]; present {
				return textResult("argument 'query' must be a non-empty string", true)
			}
			return textResult("missing required argument: query", true)
		}
		since, serr := parseSince(stringArg(args, "since"))
		if serr != nil {
			return textResult("find_headlines failed: "+serr.Error(), true)
		}
		out, err := formatHeadlineSearch(q, normalizeEngines(args["engines"]), since,
			stringArg(args, "lang"), stringArg(args, "region"), argInt(args, "max_results", 100))
		if err != nil {
			return textResult("find_headlines failed: "+err.Error(), true)
		}
		return textResult(frameUntrustedWebText(truncateToTokenBudget(out, argInt(args, "budget_tokens", 0))), false)
	case "scan_feeds":
		out := formatFeedTrends(resolveFeeds(args), argInt(args, "per_feed", 8), argInt(args, "top_terms", 15))
		return textResult(frameUntrustedWebText(truncateToTokenBudget(out, argInt(args, "budget_tokens", 0))), false)
	case "history_since":
		out := formatHistoryChanges(stringArg(args, "since"), argInt(args, "max_results", 0))
		return textResult(out, false)
	case "brief_topic":
		topic := stringArg(args, "topic")
		if topic == "" {
			return textResult("missing required argument: topic", true)
		}
		out := buildTopicBrief(topic, argInt(args, "max_results", 8), argInt(args, "budget_tokens", 0))
		return textResult(frameUntrustedWebText(out), false)
	case "digest_topic":
		topic := stringArg(args, "topic")
		if topic == "" {
			return textResult("missing required argument: topic", true)
		}
		out := buildResearchDigest(topic, argInt(args, "max_articles", 3), argInt(args, "budget_tokens", 0))
		return textResult(frameUntrustedWebText(out), false)
	case "show_detail":
		id := stringArg(args, "id")
		if id == "" {
			return textResult("missing required argument: id", true)
		}
		if detail, ok := loadDetail(id); ok {
			return textResult(detail+"\nnext: show_detail(id=\"...\") or read_article(url=\"...\")", false)
		}
		return textResult("no stored detail for id "+id+" (short IDs are session-local)", true)
	case "check_server":
		return textResult(check_server(), false)
	case "check_claim":
		raw := stringArg(args, "url")
		phrase := stringArg(args, "phrase")
		if raw == "" || phrase == "" {
			return textResult("check_claim requires url and phrase", true)
		}
		return textResult(frameUntrustedWebText(checkClaimOnPage(raw, phrase)), false)
	case "extract_fields":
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
		res, err := extractFromURL(raw, fields, args)
		if err != nil {
			return textResult("extract failed: "+err.Error(), true)
		}
		out := formatExtractionAsJSON(res, argInt(args, "max_results", 0))
		out = truncateToTokenBudget(out, argInt(args, "budget_tokens", 0))
		out = strings.TrimRight(out, "\n") + "\nnext: show_detail(id=\"R1\") or read_article(url=\"" + raw + "\")"
		return textResult(frameUntrustedWebText(out), false)
	case "list_headlines":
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
		res, err := extractFromURL(raw, []string{"title", "url"}, listArgs)
		if err != nil {
			return textResult("list_headlines failed: "+err.Error(), true)
		}
		return textResult(frameUntrustedWebText(formatHeadlinesAsList(res, contains, argInt(args, "max_results", 0))), false)
	case "read_article":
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
		out, err := readPageAsMarkdown(raw, args)
		if err != nil {
			msg := "read_article failed: " + err.Error()
			if strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "HTTP 429") {
				host := ""
				if parsed, pe := url.Parse(raw); pe == nil {
					host = parsed.Hostname()
				}
				siteHost := strings.TrimPrefix(host, "www.")
				msg += fmt.Sprintf("\nnext: find_headlines(query=\"site:%s today\", engines=\"google,bing\") or brief_topic(topic=\"...\") - this URL is blocked by the site, try another", siteHost)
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
		out = truncateToTokenBudget(out, argInt(args, "budget_tokens", 0))
		out = strings.TrimRight(out, "\n") + "\nnext: show_detail(id=\"S1\") or digest_topic(topic=\"...\")"
		return textResult(frameUntrustedWebText(out), false)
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
