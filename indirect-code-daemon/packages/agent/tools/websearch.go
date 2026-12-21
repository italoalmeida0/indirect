package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"

	"golang.org/x/net/html"
)

type WebSearchArgs struct {
	// Query is the search query (required).
	Query string `json:"query"`
	// MaxResults caps results (default 10, max 20).
	MaxResults int `json:"max_results,omitempty"`
	// Cross-harness fallback aliases accepted only when MaxResults == 0.
	Count      int `json:"count,omitempty"`
	Limit      int `json:"limit,omitempty"`
	NumResults int `json:"num_results,omitempty"`
	// AllowedDomains restricts results to these domains (exact host or subdomain match).
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	// BlockedDomains excludes results from these domains (exact host or subdomain match).
	BlockedDomains []string `json:"blocked_domains,omitempty"`
	// Offset paginates results (default 0).
	Offset int `json:"offset,omitempty"`
}

type webResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

type webCacheEntry struct {
	at      time.Time
	text    string
	results []webResult
	engine  string
}

const (
	defaultExaEndpoint     = "https://mcp.exa.ai/mcp"
	defaultDDGHTMLEndpoint = "https://html.duckduckgo.com/html/"
	defaultDDGLiteEndpoint = "https://lite.duckduckgo.com/lite/"

	webCacheTTL         = 2 * time.Minute
	webCacheMaxEntries  = 256
	exaMinInterval      = 200 * time.Millisecond
	ddgMinInterval      = 1500 * time.Millisecond
	exaRateCooldown     = 30 * time.Second
	exaErrCooldown      = 15 * time.Second
	ddgChallengeCool    = 60 * time.Second
	exaMaxSnippetRunes  = 360
	exaMaxObjectiveByte = 4000
	exaMaxResponseBytes = 4 * 1024 * 1024
	ddgMaxResponseBytes = 2 * 1024 * 1024
)

// webSearchHosts is the canonical outbound host allow/deny surface for
// web_search, shared between pre-tool policy evaluation and runtime execution.
var webSearchHosts = []string{
	"mcp.exa.ai",
	"html.duckduckgo.com",
	"lite.duckduckgo.com",
}

var (
	webCacheMu sync.Mutex
	webCache   = map[string]webCacheEntry{}

	ddgMu            sync.Mutex
	ddgLast          time.Time
	ddgCooldownUntil time.Time

	exaMu            sync.Mutex
	exaLast          time.Time
	exaCooldownUntil time.Time
)

var (
	mdImageRe      = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	isoDatePrefixR = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
)

type WebSearchTool struct {
	CWD     string
	Sandbox *Sandbox
	// Client and Now are swappable in tests.
	Client *http.Client
	Now    func() time.Time
	// Optional endpoint overrides for deterministic unit tests.
	ExaEndpoint     string
	DDGHTMLEndpoint string
	DDGLiteEndpoint string

	defaultClientOnce sync.Once
	defaultClient     *http.Client
}

func (t *WebSearchTool) Name() string { return "web_search" }

func (t *WebSearchTool) Description() string {
	return "Web search with multi-backend resilience (Exa primary + DuckDuckGo HTML/Lite fallback). Params: `query` (required), `max_results` (default 10, max 20), `allowed_domains` (only include results from these domains), `blocked_domains` (exclude results from these domains), `offset` (pagination). Returns [{title, url, snippet}]. Non-empty results cached 2m."
}

const webSearchSchema = `{"type":"object","required":["query"],"properties":{"query":{"type":"string","description":"Search query to look up on the web."},"max_results":{"type":"integer","description":"Maximum number of results to return (default 10, max 20)."},"allowed_domains":{"type":"array","items":{"type":"string"},"description":"Only include results from these domains (e.g. [\"docs.python.org\", \"github.com\"])."},"blocked_domains":{"type":"array","items":{"type":"string"},"description":"Exclude results from these domains."},"offset":{"type":"integer","description":"Pagination offset for additional results (default 0)."}}}`

func (t *WebSearchTool) Schema() json.RawMessage { return json.RawMessage(webSearchSchema) }

func (t *WebSearchTool) ToolConcurrencyClass(json.RawMessage) string { return "read" }

func (t *WebSearchTool) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func resolveWebSearchMaxResults(a WebSearchArgs) int {
	count := a.MaxResults
	if count == 0 {
		switch {
		case a.Count > 0:
			count = a.Count
		case a.Limit > 0:
			count = a.Limit
		case a.NumResults > 0:
			count = a.NumResults
		}
	}
	if count <= 0 {
		count = 10
	}
	if count > 20 {
		count = 20
	}
	return count
}

func normalizeDomainEntry(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	var host string
	switch {
	case strings.Contains(s, "://"):
		if u, err := url.Parse(s); err == nil {
			host = u.Hostname()
		}
	case strings.HasPrefix(s, "//"):
		if u, err := url.Parse("https:" + s); err == nil {
			host = u.Hostname()
		}
	default:
		trimmed := strings.TrimLeft(s, "*.")
		if trimmed == "" {
			return ""
		}
		if u, err := url.Parse("https://" + trimmed); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		} else {
			host = trimmed
			if idx := strings.IndexAny(host, "/?#"); idx >= 0 {
				host = host[:idx]
			}
		}
	}
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimLeft(host, "*.")
	host = strings.TrimRight(host, ".")
	if strings.HasPrefix(host, "www.") && strings.Contains(host[4:], ".") {
		host = host[4:]
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/?#@") {
		return ""
	}
	return host
}

func normalizeDomains(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		norm := normalizeDomainEntry(entry)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func extractResultHost(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	h := strings.ToLower(strings.TrimRight(strings.TrimSpace(u.Hostname()), "."))
	if strings.HasPrefix(h, "www.") && strings.Contains(h[4:], ".") {
		h = h[4:]
	}
	return h
}

func domainMatchesHost(host, domain string) bool {
	if host == "" || domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func filterResultsByDomains(results []webResult, allowed, blocked []string) []webResult {
	if len(results) == 0 || (len(allowed) == 0 && len(blocked) == 0) {
		return results
	}
	out := make([]webResult, 0, len(results))
	for _, r := range results {
		host := extractResultHost(r.URL)
		if len(allowed) > 0 {
			matched := false
			for _, d := range allowed {
				if domainMatchesHost(host, d) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if len(blocked) > 0 {
			denied := false
			for _, d := range blocked {
				if domainMatchesHost(host, d) {
					denied = true
					break
				}
			}
			if denied {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func buildBackendQuery(query string, allowed []string) string {
	if len(allowed) == 0 || len(allowed) > 3 {
		return query
	}
	if strings.Contains(strings.ToLower(query), "site:") {
		return query
	}
	if len(allowed) == 1 {
		return query + " site:" + allowed[0]
	}
	parts := make([]string, len(allowed))
	for i, d := range allowed {
		parts[i] = "site:" + d
	}
	return query + " (" + strings.Join(parts, " OR ") + ")"
}

func webSearchCacheKey(query string, maxResults, offset int, allowed, blocked []string) string {
	return fmt.Sprintf("%s|%d|%d|a:%s|b:%s",
		query,
		maxResults,
		offset,
		strings.Join(allowed, ","),
		strings.Join(blocked, ","),
	)
}

func (t *WebSearchTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var a WebSearchArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	q := strings.TrimSpace(a.Query)
	if q == "" {
		return core.ToolResult{}, fmt.Errorf("web_search: `query` is required")
	}
	count := resolveWebSearchMaxResults(a)
	if a.Offset < 0 {
		return core.ToolResult{}, fmt.Errorf("web_search: `offset` must be >= 0")
	}
	allowed := normalizeDomains(a.AllowedDomains)
	blocked := normalizeDomains(a.BlockedDomains)
	if t.Sandbox != nil {
		// Fail closed upfront if ANY explicit net deny rule matches a search host
		// (zero outbound requests when denied).
		rules := t.Sandbox.EffectiveRules()
		for _, host := range webSearchHosts {
			if eff, r := matchNetRulesHostPort(rules, host, "443", t.Sandbox.Root); eff == "deny" {
				return core.ToolResult{}, fmt.Errorf("permission denied: network host %q blocked by rule %q", host, r.Pattern)
			}
		}
		// For declared allowlists (Sandbox.Permissions.Net.Allow), fail upfront
		// only if NONE of the search backends is allowed, so single-backend
		// allowlists (e.g. only *.duckduckgo.com or only mcp.exa.ai) still work.
		var firstAllowErr error
		anyAllowed := false
		for _, host := range webSearchHosts {
			if err := t.Sandbox.CheckNetHost(host); err != nil {
				if firstAllowErr == nil {
					firstAllowErr = err
				}
			} else {
				anyAllowed = true
				break
			}
		}
		if !anyAllowed && firstAllowErr != nil {
			return core.ToolResult{}, firstAllowErr
		}
	}
	// Network tools bypass the filesystem jail (they touch no local files);
	// outbound requests use the SSRF-pinned transport (allowLoopback=false).
	text, cached, results, engine, err := t.searchWithProgress(ctx, q, count, a.Offset, allowed, blocked, progress)
	if err != nil {
		return core.ToolResult{}, err
	}
	var b strings.Builder
	if cached {
		b.WriteString("(cached)\n")
	}
	b.WriteString(text)
	var attrs []core.Attr
	if cached {
		attrs = append(attrs, core.Attr{Key: "cached", Value: "true"})
	}
	attrs = append(attrs,
		core.Attr{Key: "query", Value: q},
		core.Attr{Key: "total", Value: fmt.Sprintf("%d", len(results))},
	)
	if engine != "" {
		attrs = append(attrs, core.Attr{Key: "engine", Value: engine})
	}
	if len(results) == 0 {
		attrs = append(attrs, core.Attr{Key: "info", Value: "no results"})
	}
	details := map[string]any{
		"query":       q,
		"max_results": count,
		"cached":      cached,
		"results":     webDetailItems(results),
	}
	if len(allowed) > 0 {
		details["allowed_domains"] = allowed
	}
	if len(blocked) > 0 {
		details["blocked_domains"] = blocked
	}
	if engine != "" {
		details["engine"] = engine
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: b.String()}},
		Attrs:   attrs,
		Details: details,
	}, nil
}

func (t *WebSearchTool) search(ctx context.Context, query string, count, offset int) (string, bool, []webResult, error) {
	text, cached, results, _, err := t.searchWithProgress(ctx, query, count, offset, nil, nil, nil)
	return text, cached, results, err
}

func (t *WebSearchTool) searchWithProgress(ctx context.Context, query string, count, offset int, allowed, blocked []string, progress func(string)) (string, bool, []webResult, string, error) {
	key := webSearchCacheKey(query, count, offset, allowed, blocked)
	now := t.now()
	webCacheMu.Lock()
	if e, ok := webCache[key]; ok && now.Sub(e.at) < webCacheTTL {
		webCacheMu.Unlock()
		return e.text, true, e.results, e.engine, nil
	}
	webCacheMu.Unlock()

	results, engine, err := t.queryBackends(ctx, query, count, offset, allowed, blocked, progress)
	if err != nil {
		return "", false, nil, "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d result%s for %q\n", len(results), pluralS(len(results)), query)
	for i, r := range results {
		fmt.Fprintf(&b, "\n%d. %s\n   %s\n", i+1, r.Title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", r.Snippet)
		}
	}
	if len(results) == 0 {
		b.WriteString("\n(no results)")
	}
	text := b.String()
	// Never cache empty results: transient backend hiccups or overly-narrow
	// queries shouldn't poison retries for the TTL window. Stamp with post-request
	// time so slow responses still receive the full TTL.
	if len(results) > 0 {
		doneAt := t.now()
		storeWebCache(key, webCacheEntry{at: doneAt, text: text, results: results, engine: engine}, doneAt)
	}
	return text, false, results, engine, nil
}

func storeWebCache(key string, entry webCacheEntry, now time.Time) {
	webCacheMu.Lock()
	defer webCacheMu.Unlock()
	if len(webCache) >= webCacheMaxEntries {
		for k, v := range webCache {
			if now.Sub(v.at) >= webCacheTTL {
				delete(webCache, k)
			}
		}
		if len(webCache) >= webCacheMaxEntries {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range webCache {
				if oldestKey == "" || v.at.Before(oldestAt) {
					oldestKey = k
					oldestAt = v.at
				}
			}
			if oldestKey != "" {
				delete(webCache, oldestKey)
			}
		}
	}
	webCache[key] = entry
}

type searchBackend struct {
	name string
	run  func(ctx context.Context, query string, count, offset int) ([]webResult, error)
}

func (t *WebSearchTool) queryBackends(ctx context.Context, query string, count, offset int, allowed, blocked []string, progress func(string)) ([]webResult, string, error) {
	now := t.now()
	exaCooling := false
	ddgCooling := false
	if t.ExaEndpoint == "" {
		exaMu.Lock()
		exaCooling = now.Before(exaCooldownUntil)
		exaMu.Unlock()
	}
	if t.DDGHTMLEndpoint == "" && t.DDGLiteEndpoint == "" {
		ddgMu.Lock()
		ddgCooling = now.Before(ddgCooldownUntil)
		ddgMu.Unlock()
	}

	exaB := searchBackend{name: "exa", run: t.queryExa}
	ddgHTMLB := searchBackend{name: "ddg-html", run: t.queryDDGHTML}
	ddgLiteB := searchBackend{name: "ddg-lite", run: t.queryDDGLite}

	var plan []searchBackend
	switch {
	case offset >= 20:
		// Exa returns at most 20 results per query; route deep pagination directly to DDG.
		plan = []searchBackend{ddgHTMLB, ddgLiteB}
	case exaCooling && !ddgCooling:
		// Exa recently rate-limited; try DDG first, keep Exa as final fallback.
		plan = []searchBackend{ddgHTMLB, ddgLiteB, exaB}
	default:
		plan = []searchBackend{exaB, ddgHTMLB, ddgLiteB}
	}

	backendQuery := buildBackendQuery(query, allowed)
	fetchCount := count
	if len(allowed) > 0 || len(blocked) > 0 {
		// Request full candidate pool before post-filtering so domain filters
		// don't prematurely starve the requested max_results.
		fetchCount = 20
	}

	var errs []string
	anyCleanEmpty := false
	cleanEngine := ""
	ddgChallengeHit := false
	ddgSucceeded := false
	defer func() {
		if ddgChallengeHit && !ddgSucceeded {
			t.noteDDGCooldown(ddgChallengeCool)
		}
	}()

	for i, b := range plan {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if i > 0 && progress != nil {
			switch b.name {
			case "ddg-html":
				progress("Retrying search via DuckDuckGo…")
			case "ddg-lite":
				progress("Retrying search via DuckDuckGo Lite…")
			case "exa":
				progress("Retrying search via Exa…")
			}
		}
		res, err := b.run(ctx, backendQuery, fetchCount, offset)
		if err != nil {
			if (b.name == "ddg-html" || b.name == "ddg-lite") &&
				(strings.Contains(err.Error(), "bot challenge") || strings.Contains(err.Error(), "rate limited")) {
				ddgChallengeHit = true
			}
			errs = append(errs, fmt.Sprintf("%s: %v", b.name, err))
			continue
		}
		if b.name == "ddg-html" || b.name == "ddg-lite" {
			ddgSucceeded = true
		}
		res = filterResultsByDomains(res, allowed, blocked)
		if len(res) > 0 {
			if len(res) > count {
				res = res[:count]
			}
			return res, b.name, nil
		}
		anyCleanEmpty = true
		if cleanEngine == "" {
			cleanEngine = b.name
		}
	}

	if anyCleanEmpty {
		return nil, cleanEngine, nil
	}
	return nil, "", fmt.Errorf("web_search: all search backends failed (%s)", strings.Join(errs, "; "))
}

func (t *WebSearchTool) checkSearchHost(host string) error {
	if t.Sandbox == nil {
		return nil
	}
	if err := t.Sandbox.CheckNetHost(host); err != nil {
		return err
	}
	if eff, r := matchNetRulesHostPort(t.Sandbox.EffectiveRules(), host, "443", t.Sandbox.Root); eff == "deny" {
		return fmt.Errorf("permission denied: network host %q blocked by rule %q", host, r.Pattern)
	}
	return nil
}

func (t *WebSearchTool) httpClient() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	t.defaultClientOnce.Do(func() {
		t.defaultClient = &http.Client{
			Timeout:   15 * time.Second,
			Transport: newPinnedHTTPTransport(15, t.Sandbox, 0, false, false),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return fmt.Errorf("web_search: too many redirects")
				}
				if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
					return fmt.Errorf("web_search: redirect to unsupported scheme blocked")
				}
				h := req.URL.Hostname()
				if err := guardSSRF(h); err != nil {
					return err
				}
				if t.Sandbox != nil {
					if err := t.Sandbox.CheckNetHost(h); err != nil {
						return err
					}
					if eff, r := matchNetRulesHostPort(t.Sandbox.EffectiveRules(), h, urlEffectivePort(req.URL), t.Sandbox.Root); eff == "deny" {
						return fmt.Errorf("permission denied: network host %q blocked by rule %q", req.URL.Host, r.Pattern)
					}
				}
				return nil
			},
		}
	})
	return t.defaultClient
}

// --- Backend 1: Exa MCP public keyless search (https://mcp.exa.ai/mcp) ---

type exaRPCResponse struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result *struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
}

func (t *WebSearchTool) queryExa(ctx context.Context, query string, count, offset int) ([]webResult, error) {
	endpoint := t.ExaEndpoint
	if endpoint == "" {
		endpoint = defaultExaEndpoint
		if err := t.checkSearchHost("mcp.exa.ai"); err != nil {
			return nil, err
		}
		// Polite spacing between Exa requests on production traffic.
		if err := paceExa(ctx); err != nil {
			return nil, err
		}
	}

	want := offset + count
	if want < 1 {
		want = 10
	}
	if want > 20 {
		want = 20
	}
	objective := "Find accurate, authoritative web pages and key facts for: " + query
	objective = trimUTF8Bytes(objective, exaMaxObjectiveByte)

	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "web_search_exa",
			"arguments": map[string]any{
				"query":      query,
				"objective":  objective,
				"numResults": want,
			},
		},
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "IndirectCode/2.7")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		t.noteExaCooldown(exaErrCooldown)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		t.noteExaCooldown(exaRateCooldown)
		return nil, fmt.Errorf("rate limited (429)")
	}
	if resp.StatusCode >= 500 {
		t.noteExaCooldown(exaErrCooldown)
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, exaMaxResponseBytes))
	if err != nil {
		return nil, err
	}
	text, err := decodeExaRPCBody(body)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "429") || strings.Contains(low, "rate limit") || strings.Contains(low, "too many") {
			t.noteExaCooldown(exaRateCooldown)
		} else {
			t.noteExaCooldown(exaErrCooldown)
		}
		return nil, err
	}
	results := parseExaResults(text)
	if offset > 0 {
		if offset >= len(results) {
			return nil, nil
		}
		results = results[offset:]
	}
	if len(results) > count {
		results = results[:count]
	}
	return results, nil
}

func (t *WebSearchTool) noteExaCooldown(d time.Duration) {
	if t.ExaEndpoint != "" {
		return
	}
	until := t.now().Add(d)
	exaMu.Lock()
	if until.After(exaCooldownUntil) {
		exaCooldownUntil = until
	}
	exaMu.Unlock()
}

func (t *WebSearchTool) noteDDGCooldown(d time.Duration) {
	if t.DDGHTMLEndpoint != "" || t.DDGLiteEndpoint != "" {
		return
	}
	until := t.now().Add(d)
	ddgMu.Lock()
	if until.After(ddgCooldownUntil) {
		ddgCooldownUntil = until
	}
	ddgMu.Unlock()
}

func reservePaceSlot(ctx context.Context, mu *sync.Mutex, last *time.Time, minInterval time.Duration) error {
	// Reserve a serialized future slot under the mutex so N concurrent callers
	// space out cleanly by minInterval instead of waking in a thundering herd.
	mu.Lock()
	now := time.Now()
	slot := last.Add(minInterval)
	if now.After(slot) {
		slot = now
	}
	*last = slot
	wait := slot.Sub(now)
	mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func paceExa(ctx context.Context) error {
	return reservePaceSlot(ctx, &exaMu, &exaLast, exaMinInterval)
}

// decodeExaRPCBody extracts text content from either a Streamable HTTP SSE
// response (`data: {...}`) or a plain JSON-RPC response body.
func decodeExaRPCBody(body []byte) (string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("empty response")
	}

	var payloads [][]byte
	if trimmed[0] == '{' {
		payloads = append(payloads, trimmed)
	} else {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if bytes.HasPrefix(line, []byte("data:")) {
				data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
				if len(data) > 0 && data[0] == '{' {
					payloads = append(payloads, data)
				}
			}
		}
	}
	if len(payloads) == 0 {
		return "", fmt.Errorf("unexpected response format")
	}

	var out strings.Builder
	var lastErr error
	parsedAny := false
	sawResult := false
	for _, p := range payloads {
		var rpc exaRPCResponse
		if err := json.Unmarshal(p, &rpc); err != nil {
			lastErr = err
			continue
		}
		parsedAny = true
		if rpc.Error != nil {
			return "", fmt.Errorf("rpc error %d: %s", rpc.Error.Code, strings.TrimSpace(rpc.Error.Message))
		}
		if rpc.Result == nil {
			continue
		}
		sawResult = true
		var block strings.Builder
		for _, c := range rpc.Result.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				if block.Len() > 0 {
					block.WriteString("\n")
				}
				block.WriteString(c.Text)
			}
		}
		if rpc.Result.IsError {
			msg := strings.TrimSpace(block.String())
			if msg == "" {
				msg = "tool error"
			}
			return "", fmt.Errorf("%s", msg)
		}
		if block.Len() > 0 {
			if out.Len() > 0 {
				out.WriteString("\n")
			}
			out.WriteString(block.String())
		}
	}
	if !parsedAny && lastErr != nil {
		return "", fmt.Errorf("invalid JSON response: %w", lastErr)
	}
	if !sawResult {
		return "", fmt.Errorf("no result event in response")
	}
	return out.String(), nil
}

// parseExaResults parses Exa's structured record output:
//
//	Title: <title>
//	URL: <https://...>
//	Published: <ISO date or N/A>
//	Author: <author or N/A>
//	Highlights: (or Text:)
//	<markdown excerpt...>
//
// Boundary detection scans for `Title:` followed closely by `URL: http(s)://`
// so `---` horizontal rules inside highlighted markdown content never split a
// single result into bogus fragments.
func parseExaResults(text string) []webResult {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")

	var starts []int
	for i := 0; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "Title:") {
			// Verify a real URL header follows within the next few lines
			// (Published Date / Author / ID may precede URL in some Exa outputs).
			for j := i + 1; j < len(lines) && j <= i+5; j++ {
				if isHTTPURLHeader(lines[j]) {
					starts = append(starts, i)
					break
				}
			}
		}
	}
	if len(starts) == 0 {
		// Defensive fallback: URL-only records without a preceding Title: line.
		for i := 0; i < len(lines); i++ {
			if isHTTPURLHeader(lines[i]) {
				starts = append(starts, i)
			}
		}
	}
	if len(starts) == 0 {
		return nil
	}

	seen := map[string]bool{}
	out := make([]webResult, 0, len(starts))
	for idx, s := range starts {
		end := len(lines)
		if idx+1 < len(starts) {
			end = starts[idx+1]
		}
		// Trim separator lines belonging to the boundary before the next record.
		for end > s {
			tr := strings.TrimSpace(lines[end-1])
			if tr == "" || tr == "---" {
				end--
				continue
			}
			break
		}
		res, ok := parseExaRecord(lines[s:end])
		if !ok {
			continue
		}
		norm := normalizeResultURL(res.URL)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, res)
	}
	return out
}

func isHTTPURLHeader(line string) bool {
	if !strings.HasPrefix(line, "URL:") {
		return false
	}
	v := strings.TrimSpace(strings.TrimPrefix(line, "URL:"))
	low := strings.ToLower(v)
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

func parseExaRecord(lines []string) (webResult, bool) {
	var title, rawURL, published string
	bodyStart := len(lines)
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "Title:") && title == "":
			title = strings.TrimSpace(strings.TrimPrefix(line, "Title:"))
		case strings.HasPrefix(line, "URL:") && rawURL == "":
			rawURL = strings.TrimSpace(strings.TrimPrefix(line, "URL:"))
		case strings.HasPrefix(line, "Published Date:") && published == "":
			published = strings.TrimSpace(strings.TrimPrefix(line, "Published Date:"))
		case strings.HasPrefix(line, "Published:") && published == "":
			published = strings.TrimSpace(strings.TrimPrefix(line, "Published:"))
		case strings.HasPrefix(line, "Author:") ||
			strings.HasPrefix(line, "ID:") ||
			strings.HasPrefix(line, "Score:") ||
			strings.HasPrefix(line, "Image:") ||
			strings.HasPrefix(line, "Favicon:"):
			// Header metadata line — keep scanning for Highlights:/Text:.
		case strings.HasPrefix(line, "Highlights:") || strings.HasPrefix(line, "Text:") || strings.HasPrefix(line, "Summary:"):
			inline := ""
			if colon := strings.IndexByte(line, ':'); colon >= 0 {
				inline = strings.TrimSpace(line[colon+1:])
			}
			bodyStart = i + 1
			if inline != "" {
				// Preserve text placed on the same line after `Highlights:`.
				lines = append([]string{inline}, lines[bodyStart:]...)
				bodyStart = 0
			}
			goto doneHeaders
		default:
			if rawURL != "" && strings.TrimSpace(line) != "" {
				bodyStart = i
				goto doneHeaders
			}
		}
	}
doneHeaders:
	if rawURL == "" {
		return webResult{}, false
	}
	lowURL := strings.ToLower(rawURL)
	if !strings.HasPrefix(lowURL, "http://") && !strings.HasPrefix(lowURL, "https://") {
		return webResult{}, false
	}
	if title == "" {
		title = rawURL
	}
	var bodyLines []string
	if bodyStart < len(lines) {
		bodyLines = lines[bodyStart:]
	}
	snippet := cleanExaSnippet(bodyLines, published, exaMaxSnippetRunes)
	return webResult{
		Title:   collapseSpaces(title),
		URL:     rawURL,
		Snippet: snippet,
	}, true
}

func cleanExaSnippet(lines []string, published string, maxRunes int) string {
	var datePrefix string
	if isoDatePrefixR.MatchString(published) {
		datePrefix = "[" + published[:10] + "]"
	}

	var parts []string
	totalRunes := 0
	inCodeFence := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "```") {
			inCodeFence = !inCodeFence
			continue
		}
		if inCodeFence {
			continue
		}
		if line == "..." || line == "…" || line == "---" || line == "===" ||
			strings.EqualFold(line, "copy") || strings.EqualFold(line, "terminal copy") {
			continue
		}
		line = mdImageRe.ReplaceAllString(line, "")
		line = mdLinkRe.ReplaceAllString(line, "$1")
		line = strings.TrimLeft(line, "#> ")
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = strings.TrimSpace(line[2:])
		}
		line = strings.ReplaceAll(line, "**", "")
		line = collapseSpaces(line)
		if line == "" {
			continue
		}
		parts = append(parts, line)
		totalRunes += utf8.RuneCountInString(line) + 1
		if totalRunes >= maxRunes+80 {
			break
		}
	}

	body := strings.Join(parts, " ")
	if datePrefix != "" {
		if body != "" {
			body = datePrefix + " " + body
		} else {
			body = datePrefix
		}
	}
	return clipRunesWordBoundary(body, maxRunes)
}

func clipRunesWordBoundary(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	cut := maxRunes - 1
	if cut < 1 {
		cut = 1
	}
	limit := cut
	// Backtrack to a clean space boundary within the last 24 runes.
	for i := cut; i > cut-24 && i > 0; i-- {
		if runes[i] == ' ' {
			limit = i
			break
		}
	}
	return strings.TrimRight(string(runes[:limit]), " ,;:-") + "…"
}

func trimUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

func normalizeResultURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	path := strings.TrimRight(u.Path, "/")
	if u.RawQuery != "" {
		return scheme + "://" + host + path + "?" + u.RawQuery
	}
	return scheme + "://" + host + path
}

// --- Backends 2 & 3: DuckDuckGo HTML and DuckDuckGo Lite ---

func (t *WebSearchTool) queryDDGHTML(ctx context.Context, query string, count, offset int) ([]webResult, error) {
	endpoint := t.DDGHTMLEndpoint
	if endpoint == "" {
		endpoint = defaultDDGHTMLEndpoint
		if err := t.checkSearchHost("html.duckduckgo.com"); err != nil {
			return nil, err
		}
	}
	form := url.Values{}
	form.Set("q", query)
	form.Set("b", "")
	form.Set("kl", "")
	if offset > 0 {
		form.Set("s", fmt.Sprintf("%d", offset))
		form.Set("dc", fmt.Sprintf("%d", offset+1))
	}

	body, err := t.postDDG(ctx, endpoint, form, "https://html.duckduckgo.com/")
	if err != nil {
		return nil, err
	}
	results := parseDDGResults(bytes.NewReader(body))
	if len(results) > count {
		results = results[:count]
	}
	return results, nil
}

func (t *WebSearchTool) queryDDGLite(ctx context.Context, query string, count, offset int) ([]webResult, error) {
	endpoint := t.DDGLiteEndpoint
	if endpoint == "" {
		endpoint = defaultDDGLiteEndpoint
		if err := t.checkSearchHost("lite.duckduckgo.com"); err != nil {
			return nil, err
		}
	}
	form := url.Values{}
	form.Set("q", query)
	if offset > 0 {
		form.Set("s", fmt.Sprintf("%d", offset))
	}

	body, err := t.postDDG(ctx, endpoint, form, "https://lite.duckduckgo.com/")
	if err != nil {
		return nil, err
	}
	results := parseDDGLiteResults(bytes.NewReader(body))
	if len(results) > count {
		results = results[:count]
	}
	return results, nil
}

func paceDDG(ctx context.Context) error {
	// Serialize + pace: min 1.5s between DDG requests.
	return reservePaceSlot(ctx, &ddgMu, &ddgLast, ddgMinInterval)
}

func (t *WebSearchTool) postDDG(ctx context.Context, endpoint string, form url.Values, referer string) ([]byte, error) {
	if t.DDGHTMLEndpoint == "" && t.DDGLiteEndpoint == "" {
		if err := paceDDG(ctx); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("rate limited (429)")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ddgMaxResponseBytes))
	if err != nil {
		return nil, err
	}
	if isDDGChallenge(resp.StatusCode, body) {
		return nil, fmt.Errorf("bot challenge (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty response")
	}
	return body, nil
}

// getHTML issues a paced GET request (kept for direct DDG GET callers and
// rate-limit contract tests).
func (t *WebSearchTool) getHTML(ctx context.Context, rawURL string) ([]byte, error) {
	if err := paceDDG(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("rate limited (429) — retry in a bit")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ddgMaxResponseBytes))
	if err != nil {
		return nil, err
	}
	if isDDGChallenge(resp.StatusCode, body) {
		return nil, fmt.Errorf("bot challenge (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// isDDGChallenge detects DuckDuckGo's anti-bot challenge responses (commonly
// served with HTTP 202 Accepted + anomaly.js or challenge-form HTML) so they
// trigger backend fallback instead of silently reporting 0 results.
// On HTTP 200, organic result markers take precedence so queries that literally
// mention "anomaly.js" or "challenge-form" are not misclassified as challenges.
func isDDGChallenge(status int, body []byte) bool {
	if status == http.StatusAccepted {
		return true
	}
	if len(body) == 0 {
		return false
	}
	low := strings.ToLower(string(body))
	if status == http.StatusOK &&
		(strings.Contains(low, "result__a") || strings.Contains(low, "result-link")) {
		return false
	}
	return strings.Contains(low, "anomaly.js") ||
		strings.Contains(low, "bots use duckduckgo") ||
		strings.Contains(low, "cc=botnet") ||
		strings.Contains(low, "challenge-form") ||
		strings.Contains(low, "please complete the following challenge")
}

// parseDDGResults extracts .result/.result__a + .result__snippet from
// html.duckduckgo.com, skipping ads and the "no results" page.
func parseDDGResults(r io.Reader) []webResult {
	doc, err := html.Parse(r)
	if err != nil {
		return nil
	}
	if hasClass(doc, "no-results") {
		return nil
	}
	var out []webResult
	seen := map[string]bool{}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "div" || n.Data == "article" || n.Data == "li") && hasClass(n, "result") && !hasClass(n, "result--ad") {
			if res, ok := parseDDGNode(n); ok {
				norm := normalizeResultURL(res.URL)
				if !seen[norm] {
					seen[norm] = true
					out = append(out, res)
				}
			}
			return // don't descend into nested .result
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return out
}

func parseDDGNode(n *html.Node) (webResult, bool) {
	var res webResult
	var find func(x *html.Node)
	find = func(x *html.Node) {
		if x.Type == html.ElementNode && x.Data == "a" && hasClass(x, "result__a") {
			res.Title = strings.TrimSpace(textOf(x))
			for _, a := range x.Attr {
				if a.Key == "href" {
					rawHref := strings.TrimSpace(a.Val)
					if isDDGAdURL(rawHref) {
						return
					}
					res.URL = resolveDDGURL(rawHref)
				}
			}
		}
		if x.Type == html.ElementNode && hasClass(x, "result__snippet") {
			res.Snippet = strings.TrimSpace(textOf(x))
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(n)
	lowURL := strings.ToLower(res.URL)
	if res.URL == "" || res.Title == "" || isDDGAdURL(res.URL) ||
		(!strings.HasPrefix(lowURL, "http://") && !strings.HasPrefix(lowURL, "https://")) {
		return webResult{}, false
	}
	return res, true
}

// parseDDGLiteResults extracts <a class="result-link"> + matching
// <td class="result-snippet"> rows from lite.duckduckgo.com, skipping
// sponsored ads and unwrapping uddg redirects.
func parseDDGLiteResults(r io.Reader) []webResult {
	doc, err := html.Parse(r)
	if err != nil {
		return nil
	}
	if hasClass(doc, "no-results") {
		return nil
	}
	var out []webResult
	seen := map[string]bool{}
	pendingIdx := -1
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if hasClass(n, "result--ad") || hasClass(n, "result-sponsored") {
				pendingIdx = -1
				return
			}
			if n.Data == "a" && hasClass(n, "result-link") {
				title := strings.TrimSpace(textOf(n))
				var rawHref string
				for _, a := range n.Attr {
					if a.Key == "href" {
						rawHref = strings.TrimSpace(a.Val)
						break
					}
				}
				if rawHref != "" && title != "" && !isDDGAdURL(rawHref) {
					resolved := resolveDDGURL(rawHref)
					low := strings.ToLower(resolved)
					if (strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")) && !isDDGAdURL(resolved) {
						norm := normalizeResultURL(resolved)
						if !seen[norm] {
							seen[norm] = true
							out = append(out, webResult{Title: title, URL: resolved})
							pendingIdx = len(out) - 1
						} else {
							pendingIdx = -1
						}
					} else {
						pendingIdx = -1
					}
				} else {
					pendingIdx = -1
				}
				return
			}
			if hasClass(n, "result-snippet") && pendingIdx >= 0 && pendingIdx < len(out) && out[pendingIdx].Snippet == "" {
				out[pendingIdx].Snippet = strings.TrimSpace(textOf(n))
				pendingIdx = -1
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return out
}

func isDDGAdURL(href string) bool {
	low := strings.ToLower(strings.TrimSpace(href))
	return strings.Contains(low, "duckduckgo.com/y.js") ||
		strings.Contains(low, "ad_domain=") ||
		strings.Contains(low, "ad_provider=")
}

// resolveDDGURL unwraps //duckduckgo.com/l/?uddg=<encoded>,
// https://duckduckgo.com/l/?uddg=<encoded>, and relative /l/?uddg=<encoded> redirects.
func resolveDDGURL(href string) string {
	raw := strings.TrimSpace(href)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	if u, err := url.Parse(raw); err == nil {
		host := strings.ToLower(u.Hostname())
		if (host == "" || host == "duckduckgo.com" || strings.HasSuffix(host, ".duckduckgo.com")) && strings.HasPrefix(u.Path, "/l/") {
			if target := strings.TrimSpace(u.Query().Get("uddg")); target != "" {
				return target
			}
		}
	}
	return strings.TrimSpace(href)
}

func hasClass(n *html.Node, class string) bool {
	for _, a := range n.Attr {
		if a.Key != "class" {
			continue
		}
		for _, c := range strings.Fields(a.Val) {
			if c == class {
				return true
			}
		}
	}
	return false
}

func textOf(n *html.Node) string {
	var b strings.Builder
	var walk func(x *html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return collapseSpaces(b.String())
}

func webDetailItems(results []webResult) []map[string]any {
	items := make([]map[string]any, 0, len(results))
	for _, r := range results {
		items = append(items, map[string]any{"title": r.Title, "url": r.URL, "snippet": r.Snippet})
	}
	return items
}
