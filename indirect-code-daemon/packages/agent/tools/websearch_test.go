package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const ddgFixture = `<html><body>
<div class="result">
  <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com%2Fgo&amp;rut=test">Go programming</a>
  <a class="result__snippet">The Go language tutorial and reference.</a>
</div>
<div class="result">
  <a class="result__a" href="https://example.org/direct">Direct link</a>
  <a class="result__snippet">A direct result.</a>
</div>
<div class="result result--ad">
  <a class="result__a" href="https://ads.example.com/">Sponsored</a>
</div>
<div class="result">
  <a class="result__a" href="https://duckduckgo.com/y.js?ad_domain=ads.example.com">Hidden ad</a>
  <a class="result__snippet">Buy widgets now.</a>
</div>
</body></html>`

const ddgLiteFixture = `<html><body>
<table>
  <tr class="result-sponsored">
    <td></td>
    <td><a class="result-link" href="https://ads.example.com/promo">Sponsored Ad</a></td>
  </tr>
  <tr>
    <td></td>
    <td class="result-snippet">Sponsored snippet should never attach.</td>
  </tr>
  <tr>
    <td>1.</td>
    <td><a rel="nofollow" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2Fgo1.24" class="result-link">Go 1.24 Release Notes</a></td>
  </tr>
  <tr>
    <td></td>
    <td class="result-snippet">Official Go 1.24 release notes and toolchain updates.</td>
  </tr>
  <tr>
    <td>2.</td>
    <td><a rel="nofollow" href="https://duckduckgo.com/y.js?ad_domain=tracker.test" class="result-link">Inline Ad Link</a></td>
  </tr>
  <tr>
    <td></td>
    <td class="result-snippet">Inline ad snippet must be ignored.</td>
  </tr>
  <tr>
    <td>3.</td>
    <td><a rel="nofollow" href="https://pkg.go.dev/net/http" class="result-link">http package - net/http</a></td>
  </tr>
  <tr>
    <td></td>
    <td class="result-snippet">Package http provides HTTP client and server implementations.</td>
  </tr>
</table>
</body></html>`

const exaTextFixture = `Title: React Compiler – React
URL: https://react.dev/learn/react-compiler
Published: 2025-10-07T00:00:00.000Z
Author: React Team
Highlights:
# React Compiler

Learn what **React Compiler** does and how it [automatically optimizes](https://react.dev) your React app.

---

Still inside the first result's markdown body after an HR divider!

---

Title: Installation – React
URL: https://react.dev/learn/react-compiler/installation
Published: N/A
Author: N/A
Highlights:
## Prerequisites

Terminal Copy

` + "```bash\nnpm install -D babel-plugin-react-compiler@latest\n```" + `

React Compiler is designed to work best with React 19.

---

Title: Duplicate React Compiler
URL: https://react.dev/learn/react-compiler/
Published: N/A
Author: N/A
Highlights:
Duplicate normalized URL should be deduplicated.
`

func TestParseDDGResults(t *testing.T) {
	t.Parallel()
	res := parseDDGResults(strings.NewReader(ddgFixture))
	if len(res) != 2 {
		t.Fatalf("expected 2 results (ads skipped), got %d: %+v", len(res), res)
	}
	if res[0].Title != "Go programming" {
		t.Fatalf("title: %q", res[0].Title)
	}
	// uddg redirect unwrapped.
	if res[0].URL != "https://example.com/go" {
		t.Fatalf("redirect not unwrapped: %q", res[0].URL)
	}
	if !strings.Contains(res[0].Snippet, "tutorial") {
		t.Fatalf("snippet: %q", res[0].Snippet)
	}
	if res[1].URL != "https://example.org/direct" {
		t.Fatalf("direct: %q", res[1].URL)
	}
}

func TestParseDDGLiteResults(t *testing.T) {
	t.Parallel()
	res := parseDDGLiteResults(strings.NewReader(ddgLiteFixture))
	if len(res) != 2 {
		t.Fatalf("expected 2 organic lite results, got %d: %+v", len(res), res)
	}
	if res[0].Title != "Go 1.24 Release Notes" || res[0].URL != "https://go.dev/doc/go1.24" {
		t.Fatalf("unexpected lite[0]: %+v", res[0])
	}
	if !strings.Contains(res[0].Snippet, "Official Go 1.24") {
		t.Fatalf("unexpected lite[0] snippet: %q", res[0].Snippet)
	}
	if res[1].Title != "http package - net/http" || res[1].URL != "https://pkg.go.dev/net/http" {
		t.Fatalf("unexpected lite[1]: %+v", res[1])
	}
	if !strings.Contains(res[1].Snippet, "HTTP client and server") {
		t.Fatalf("unexpected lite[1] snippet: %q", res[1].Snippet)
	}
}

func TestParseExaResultsAndSSE(t *testing.T) {
	t.Parallel()
	sseObj, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"result": map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": exaTextFixture},
			},
		},
	})
	sseBody := fmt.Sprintf("event: message\ndata: %s\n\n", string(sseObj))
	decoded, err := decodeExaRPCBody([]byte(sseBody))
	if err != nil {
		t.Fatalf("decodeExaRPCBody SSE failed: %v", err)
	}
	res := parseExaResults(decoded)
	if len(res) != 2 {
		t.Fatalf("expected 2 deduplicated Exa results (ignoring in-body HR), got %d: %+v", len(res), res)
	}
	if res[0].Title != "React Compiler – React" || res[0].URL != "https://react.dev/learn/react-compiler" {
		t.Fatalf("unexpected exa[0]: %+v", res[0])
	}
	if !strings.HasPrefix(res[0].Snippet, "[2025-10-07] ") {
		t.Fatalf("expected published date prefix in snippet, got %q", res[0].Snippet)
	}
	if !strings.Contains(res[0].Snippet, "automatically optimizes") || !strings.Contains(res[0].Snippet, "Still inside the first result") {
		t.Fatalf("expected cleaned markdown + post-HR body preserved in exa[0]: %q", res[0].Snippet)
	}
	if res[1].URL != "https://react.dev/learn/react-compiler/installation" {
		t.Fatalf("unexpected exa[1]: %+v", res[1])
	}
	if strings.Contains(res[1].Snippet, "Terminal Copy") || strings.Contains(res[1].Snippet, "npm install") {
		t.Fatalf("expected boilerplate and fenced code omitted from exa[1] snippet, got %q", res[1].Snippet)
	}
}

func TestIsDDGChallenge(t *testing.T) {
	t.Parallel()
	if !isDDGChallenge(http.StatusAccepted, []byte("<html></html>")) {
		t.Fatal("HTTP 202 must always be flagged as DDG challenge")
	}
	if !isDDGChallenge(http.StatusOK, []byte(`<script src="/anomaly.js"></script><p>Unfortunately, bots use DuckDuckGo too.</p>`)) {
		t.Fatal("anomaly.js page must be flagged as DDG challenge")
	}
	if isDDGChallenge(http.StatusOK, []byte(ddgFixture)) {
		t.Fatal("valid DDG HTML must not be flagged as challenge")
	}
}

func TestSearchWebFallbackChainExaToDDGLite(t *testing.T) {
	var exaHits, htmlHits, liteHits int64
	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&exaHits, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer exaSrv.Close()

	ddgHTMLSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&htmlHits, 1)
		w.WriteHeader(http.StatusAccepted) // bot challenge
		_, _ = w.Write([]byte(`<html><body><script src="/anomaly.js"></script></body></html>`))
	}))
	defer ddgHTMLSrv.Close()

	ddgLiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&liteHits, 1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(ddgLiteFixture))
	}))
	defer ddgLiteSrv.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: ddgHTMLSrv.URL,
		DDGLiteEndpoint: ddgLiteSrv.URL,
	}
	var progressMsgs []string
	res, err := tool.Execute(
		context.Background(),
		json.RawMessage(`{"query":"fallback-chain-unique-test","max_results":5}`),
		func(msg string) { progressMsgs = append(progressMsgs, msg) },
	)
	if err != nil {
		t.Fatalf("expected fallback to DDG Lite to succeed, got err: %v", err)
	}
	if atomic.LoadInt64(&exaHits) != 1 || atomic.LoadInt64(&htmlHits) != 1 || atomic.LoadInt64(&liteHits) != 1 {
		t.Fatalf("expected 1 hit each (exa=%d html=%d lite=%d)", exaHits, htmlHits, liteHits)
	}
	details := res.Details.(map[string]any)
	if details["engine"] != "ddg-lite" {
		t.Fatalf("expected engine=ddg-lite, got %v", details["engine"])
	}
	items, ok := details["results"].([]map[string]any)
	if !ok || len(items) != 2 {
		t.Fatalf("expected 2 results from DDG Lite fallback, got %#v", details["results"])
	}
	if len(progressMsgs) < 2 {
		t.Fatalf("expected retry progress updates, got %v", progressMsgs)
	}
}

func TestSearchWebAllBackendsFailedReturnsErrorAndDoesNotCache(t *testing.T) {
	var hits int64
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`<html><body>bots use DuckDuckGo too</body></html>`))
	}))
	defer failSrv.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     failSrv.URL,
		DDGHTMLEndpoint: failSrv.URL,
		DDGLiteEndpoint: failSrv.URL,
	}
	q := "all-backends-fail-unique-probe"
	_, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q}`, q)), nil)
	if err == nil {
		t.Fatal("expected error when all backends fail/challenge, got nil")
	}
	if !strings.Contains(err.Error(), "all search backends failed") {
		t.Fatalf("expected descriptive multi-backend failure error, got: %v", err)
	}
	// Verify empty/error outcome was NOT cached.
	webCacheMu.Lock()
	_, cached := webCache[webSearchCacheKey(q, 10, 0, nil, nil)]
	webCacheMu.Unlock()
	if cached {
		t.Fatal("failed search must never be stored in webCache")
	}
}

func TestSearchWebCleanEmptyIsNotCached(t *testing.T) {
	var hits int64
	emptyDDG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body><div class="no-results">No results</div></body></html>`))
	}))
	defer emptyDDG.Close()

	emptyExa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":""}]}}`))
	}))
	defer emptyExa.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     emptyExa.URL,
		DDGHTMLEndpoint: emptyDDG.URL,
		DDGLiteEndpoint: emptyDDG.URL,
	}
	q := "clean-empty-not-cached-probe"
	res, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q}`, q)), nil)
	if err != nil {
		t.Fatalf("clean empty should not error: %v", err)
	}
	details := res.Details.(map[string]any)
	if details["cached"] != false {
		t.Fatalf("expected cached=false, got %v", details["cached"])
	}
	webCacheMu.Lock()
	_, cached := webCache[webSearchCacheKey(q, 10, 0, nil, nil)]
	webCacheMu.Unlock()
	if cached {
		t.Fatal("empty search results must not be cached")
	}
}

func TestSearchWebExaPrimaryWithOffsetAndCache(t *testing.T) {
	var exaHits int64
	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&exaHits, 1)
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Errorf("invalid JSON-RPC body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		respObj, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": exaTextFixture}},
			},
		})
		_, _ = w.Write(respObj)
	}))
	defer exaSrv.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}
	raw := json.RawMessage(`{"query":"exa-offset-cache-probe","max_results":1,"offset":1}`)
	res1, err := tool.Execute(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("Exa primary failed: %v", err)
	}
	details1 := res1.Details.(map[string]any)
	if details1["engine"] != "exa" {
		t.Fatalf("expected engine=exa, got %v", details1["engine"])
	}
	items := details1["results"].([]map[string]any)
	if len(items) != 1 || items[0]["url"] != "https://react.dev/learn/react-compiler/installation" {
		t.Fatalf("expected offset=1 to slice to second Exa hit, got %#v", items)
	}
	// Second identical call must serve from cache without hitting Exa again.
	res2, err := tool.Execute(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("cached second call failed: %v", err)
	}
	details2 := res2.Details.(map[string]any)
	if details2["cached"] != true {
		t.Fatalf("expected second call cached=true, got %v", details2["cached"])
	}
	if atomic.LoadInt64(&exaHits) != 1 {
		t.Fatalf("expected Exa to be called once (cached on second), got %d", exaHits)
	}
}

func TestParseDDGNoResults(t *testing.T) {
	t.Parallel()
	res := parseDDGResults(strings.NewReader(`<html><body><div class="no-results">No results</div></body></html>`))
	if len(res) != 0 {
		t.Fatalf("expected 0, got %d", len(res))
	}
}

func TestSearchWebValidation(t *testing.T) {
	t.Parallel()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Sandbox:         NewSandbox(t.TempDir()),
		ExaEndpoint:     "http://127.0.0.1:1/",
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}
	for _, args := range []string{`{}`, `{"query":""}`, `{"query":"x","offset":-1}`, `{"query":"x","max_results":999}`} {
		// max_results:999 clamps (no validation error); the rest must error.
		_, err := tool.Execute(context.Background(), json.RawMessage(args), nil)
		if strings.Contains(args, "max_results") {
			continue
		}
		if err == nil {
			t.Fatalf("expected error for %s", args)
		}
		if !strings.HasPrefix(err.Error(), "web_search:") {
			t.Fatalf("expected web_search: error prefix for %s, got %v", args, err)
		}
	}
}

func TestSearchWebCache(t *testing.T) {
	tool := &WebSearchTool{CWD: t.TempDir(), Sandbox: NewSandbox(t.TempDir())}
	// Direct cache contract: search() stores and reuses.
	key := webSearchCacheKey("cache-probe", 10, 0, nil, nil)
	webCacheMu.Lock()
	webCache[key] = webCacheEntry{at: time.Now(), text: "cached text"}
	webCacheMu.Unlock()
	text, cached, results, err := tool.search(context.Background(), "cache-probe", 10, 0)
	if err != nil || !cached || text != "cached text" {
		t.Fatalf("cache miss: cached=%v err=%v text=%q", cached, err, text)
	}
	if len(results) != 0 {
		t.Fatalf("expected empty cached results, got %d", len(results))
	}
}

func TestSearchWebRateLimit(t *testing.T) {
	// Two rapid getHTML calls: the second waits ~1.5s (paced, not parallel).
	tool := &WebSearchTool{CWD: t.TempDir(), Sandbox: NewSandbox(t.TempDir())}
	ddgMu.Lock()
	ddgLast = time.Now()
	ddgMu.Unlock()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Point at an invalid host so it fails fast AFTER the pacing wait.
	_, _ = tool.getHTML(ctx, "http://127.0.0.1:1/")
	if elapsed := time.Since(start); elapsed < 1400*time.Millisecond {
		t.Fatalf("rate limit not enforced: waited %v", elapsed)
	}
}

func TestSearchWebExaPublishedDateAndNotificationOnlySSE(t *testing.T) {
	t.Parallel()
	raw := `Title: Exa Metadata Variant
Published Date: 2026-01-15T12:00:00Z
Author: Jane Doe
Image: https://cdn.example.com/hero.png
URL: https://example.dev/guide
Score: 0.98
Text:
Clean body text without leaked headers.`
	res := parseExaResults(raw)
	if len(res) != 1 {
		t.Fatalf("expected 1 result, got %d: %+v", len(res), res)
	}
	if res[0].URL != "https://example.dev/guide" {
		t.Fatalf("unexpected url: %q", res[0].URL)
	}
	if !strings.HasPrefix(res[0].Snippet, "[2026-01-15] Clean body text") {
		t.Fatalf("expected Published Date prefix and clean body, got %q", res[0].Snippet)
	}
	if strings.Contains(res[0].Snippet, "Author:") || strings.Contains(res[0].Snippet, "Score:") {
		t.Fatalf("metadata leaked into snippet: %q", res[0].Snippet)
	}

	// Notification-only SSE (no rpc.Result) must return an error, never a fake clean empty.
	notifSSE := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n"
	if _, err := decodeExaRPCBody([]byte(notifSSE)); err == nil {
		t.Fatal("expected error for notification-only SSE without result")
	}
}

func TestDDGChallengeOrganicQueryEchoAndRelativeRedirect(t *testing.T) {
	t.Parallel()
	// HTTP 200 containing real organic links AND echoed query terms must NOT trigger challenge.
	organicWithTerms := `<html><body>
<input name="q" value="cloudflare challenge-form anomaly.js" />
<div class="result">
  <a class="result__a" href="/l/?uddg=https%3A%2F%2Fdocs.example.com%2Fcf">Cloudflare Challenge Form</a>
  <a class="result__snippet">Explains challenge-form and anomaly.js behavior.</a>
</div>
<div class="result">
  <a class="result__a" href="javascript:alert(1)">Bad scheme</a>
</div>
</body></html>`
	if isDDGChallenge(http.StatusOK, []byte(organicWithTerms)) {
		t.Fatal("HTTP 200 with organic result__a links must not be flagged as DDG challenge")
	}
	res := parseDDGResults(strings.NewReader(organicWithTerms))
	if len(res) != 1 || res[0].URL != "https://docs.example.com/cf" {
		t.Fatalf("expected 1 valid unwrapped relative /l/ result, got %+v", res)
	}
}

func TestSearchWebClientReuseAndSerializedPacing(t *testing.T) {
	t.Parallel()
	tool := &WebSearchTool{CWD: t.TempDir()}
	c1 := tool.httpClient()
	c2 := tool.httpClient()
	if c1 != c2 {
		t.Fatal("httpClient() must reuse a cached *http.Client via sync.Once")
	}

	var mu sync.Mutex
	var last time.Time
	interval := 40 * time.Millisecond
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := reservePaceSlot(context.Background(), &mu, &last, interval); err != nil {
				t.Errorf("reservePaceSlot failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 70*time.Millisecond {
		t.Fatalf("expected 3 concurrent callers serialized across >=2 intervals (~80ms), finished in %v", elapsed)
	}
}

func TestSearchWebSingleBackendAllowlistWorks(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	sb := NewSandbox(ws)
	perms := &PermissionSet{}
	perms.Net.Allow = []string{"*.duckduckgo.com"}
	sb.SetPermissions(perms)
	ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(ddgFixture))
	}))
	defer ddgSrv.Close()

	// Note: ExaEndpoint left empty so Exa checks Sandbox.CheckNetHost("mcp.exa.ai") -> blocked,
	// while DDGHTML is permitted via *.duckduckgo.com allowlist!
	tool := &WebSearchTool{
		CWD:             ws,
		Sandbox:         sb,
		Client:          ddgSrv.Client(),
		DDGHTMLEndpoint: ddgSrv.URL,
		DDGLiteEndpoint: ddgSrv.URL,
	}
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"allowlist-single-backend-probe"}`), nil)
	if err != nil {
		t.Fatalf("expected DDG-only allowlist to succeed via fallback, got err: %v", err)
	}
	det := res.Details.(map[string]any)
	if det["engine"] != "ddg-html" {
		t.Fatalf("expected engine=ddg-html, got %v", det["engine"])
	}
}

func TestWebSearchCanonicalNameAndSchema(t *testing.T) {
	t.Parallel()
	tool := &WebSearchTool{}
	if got := tool.Name(); got != "web_search" {
		t.Fatalf("Name() = %q, want %q", got, "web_search")
	}
	var schema struct {
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
		t.Fatalf("Schema() invalid JSON: %v", err)
	}
	for _, prop := range []string{"query", "max_results", "allowed_domains", "blocked_domains", "offset"} {
		if _, ok := schema.Properties[prop]; !ok {
			t.Fatalf("schema missing property %q", prop)
		}
	}
	if _, legacy := schema.Properties["count"]; legacy {
		t.Fatal("schema must expose max_results, not legacy count")
	}
}

func TestWebSearchMaxResultsAndCrossHarnessAliases(t *testing.T) {
	t.Parallel()
	multiFixture := `Title: Result 1
URL: https://docs.python.org/3/library/asyncio.html
Highlights:
First result.

Title: Result 2
URL: https://github.com/python/cpython
Highlights:
Second result.

Title: Result 3
URL: https://peps.python.org/pep-0492/
Highlights:
Third result.
`
	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respObj, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": multiFixture}},
			},
		})
		_, _ = w.Write(respObj)
	}))
	defer exaSrv.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          exaSrv.Client(),
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}

	cases := []struct {
		name     string
		args     string
		wantMax  int
		wantRows int
	}{
		{"canonical max_results", `{"query":"alias-test-canonical","max_results":2}`, 2, 2},
		{"fallback count", `{"query":"alias-test-count","count":1}`, 1, 1},
		{"fallback limit", `{"query":"alias-test-limit","limit":2}`, 2, 2},
		{"fallback num_results", `{"query":"alias-test-num-results","num_results":1}`, 1, 1},
		{"max_results wins over aliases", `{"query":"alias-test-precedence","max_results":2,"count":1,"limit":1,"num_results":1}`, 2, 2},
		{"clamped above 20", `{"query":"alias-test-clamp","max_results":99}`, 20, 3},
	}

	for _, tc := range cases {
		res, err := tool.Execute(context.Background(), json.RawMessage(tc.args), nil)
		if err != nil {
			t.Fatalf("%s: Execute failed: %v", tc.name, err)
		}
		det := res.Details.(map[string]any)
		if det["max_results"] != tc.wantMax {
			t.Fatalf("%s: details[max_results] = %v, want %d", tc.name, det["max_results"], tc.wantMax)
		}
		if _, hasLegacyCount := det["count"]; hasLegacyCount {
			t.Fatalf("%s: details must not include legacy count key", tc.name)
		}
		items := det["results"].([]map[string]any)
		if len(items) != tc.wantRows {
			t.Fatalf("%s: got %d results, want %d", tc.name, len(items), tc.wantRows)
		}
	}
}

func TestWebSearchDomainFilteringSiteHintsAndCacheIsolation(t *testing.T) {
	t.Parallel()
	mixedExa := `Title: Python Docs
URL: https://www.docs.python.org/3/library/asyncio.html
Highlights:
Official docs.

Title: GitHub Repo
URL: https://github.com/python/cpython
Highlights:
CPython source.

Title: GitHub Gist
URL: https://gist.github.com/user/123
Highlights:
Gist snippet.

Title: Lookalike Domain
URL: https://notgithub.com/python
Highlights:
Should never match github.com.

Title: Blog Post
URL: https://blog.example.org/asyncio
Highlights:
Blog overview.
`
	var mu sync.Mutex
	var seenQueries []string
	var exaHits int64

	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&exaHits, 1)
		var body struct {
			Params struct {
				Arguments struct {
					Query string `json:"query"`
				} `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seenQueries = append(seenQueries, body.Params.Arguments.Query)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		respObj, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": mixedExa}},
			},
		})
		_, _ = w.Write(respObj)
	}))
	defer exaSrv.Close()

	tool := &WebSearchTool{
		CWD:             t.TempDir(),
		Client:          exaSrv.Client(),
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}

	const q = "domain-filter-cache-isolation-probe"

	// 1. Unfiltered search populates cache for unfiltered key.
	resUnfiltered, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q,"max_results":10}`, q)), nil)
	if err != nil {
		t.Fatalf("unfiltered failed: %v", err)
	}
	detUnfiltered := resUnfiltered.Details.(map[string]any)
	if len(detUnfiltered["results"].([]map[string]any)) != 5 {
		t.Fatalf("expected 5 unfiltered results, got %d", len(detUnfiltered["results"].([]map[string]any)))
	}
	if _, ok := detUnfiltered["allowed_domains"]; ok {
		t.Fatal("unfiltered details must omit allowed_domains")
	}
	if _, ok := detUnfiltered["blocked_domains"]; ok {
		t.Fatal("unfiltered details must omit blocked_domains")
	}

	// 2. Filtered search (allowed_domains + blocked_domains) must NOT hit unfiltered cache,
	// must normalize domains (scheme/path/www/*. /case), append site: hints, and post-filter strictly.
	resFiltered, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{
		"query": %q,
		"max_results": 10,
		"allowed_domains": ["https://WWW.Docs.Python.Org/3/", "*.github.com"],
		"blocked_domains": ["GIST.github.com"]
	}`, q)), nil)
	if err != nil {
		t.Fatalf("filtered failed: %v", err)
	}
	detFiltered := resFiltered.Details.(map[string]any)
	if detFiltered["cached"] != false {
		t.Fatal("filtered query must not collide with unfiltered cache")
	}
	if atomic.LoadInt64(&exaHits) != 2 {
		t.Fatalf("expected 2 Exa calls (unfiltered + filtered), got %d", exaHits)
	}
	items := detFiltered["results"].([]map[string]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 strictly filtered results (docs.python.org + github.com, excluding gist.github.com & notgithub.com), got %#v", items)
	}
	if items[0]["url"] != "https://www.docs.python.org/3/library/asyncio.html" || items[1]["url"] != "https://github.com/python/cpython" {
		t.Fatalf("unexpected filtered URLs: %#v", items)
	}
	gotAllowed, _ := detFiltered["allowed_domains"].([]string)
	gotBlocked, _ := detFiltered["blocked_domains"].([]string)
	if strings.Join(gotAllowed, ",") != "docs.python.org,github.com" {
		t.Fatalf("normalized allowed_domains = %v", gotAllowed)
	}
	if strings.Join(gotBlocked, ",") != "gist.github.com" {
		t.Fatalf("normalized blocked_domains = %v", gotBlocked)
	}

	// Verify backend query carried site: scoping hints for 2 allowed domains while keeping original user query in details.
	mu.Lock()
	q2 := seenQueries[1]
	mu.Unlock()
	if !strings.Contains(q2, "(site:docs.python.org OR site:github.com)") {
		t.Fatalf("expected site: scoping hint in backend query, got %q", q2)
	}
	if detFiltered["query"] != q {
		t.Fatalf("details[query] = %q, want original user query %q", detFiltered["query"], q)
	}

	// 3. Re-running with reordered/differently-formatted identical domains hits cache!
	resCached, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{
		"query": %q,
		"max_results": 10,
		"allowed_domains": ["github.com", "docs.python.org"],
		"blocked_domains": ["https://gist.github.com/foo"]
	}`, q)), nil)
	if err != nil {
		t.Fatalf("reordered filtered call failed: %v", err)
	}
	if resCached.Details.(map[string]any)["cached"] != true {
		t.Fatal("normalized equivalent domain filters should reuse cache")
	}
	if atomic.LoadInt64(&exaHits) != 2 {
		t.Fatalf("cache hit must not call backend again, hits=%d", exaHits)
	}

	// 4. Single allowed domain uses concise `site:<domain>`, and >3 allowed domains omits site: clutter while still post-filtering.
	_, err = tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q,"allowed_domains":["docs.python.org"]}`, q)), nil)
	if err != nil {
		t.Fatalf("single allowed domain failed: %v", err)
	}
	_, err = tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q,"allowed_domains":["a.test","b.test","c.test","docs.python.org"]}`, q)), nil)
	if err != nil {
		t.Fatalf("4 allowed domains failed: %v", err)
	}
	mu.Lock()
	qSingle := seenQueries[2]
	qFour := seenQueries[3]
	mu.Unlock()
	if qSingle != q+" site:docs.python.org" {
		t.Fatalf("single allowed domain query = %q, want %q", qSingle, q+" site:docs.python.org")
	}
	if qFour != q {
		t.Fatalf("4 allowed domains should omit site: hint, got %q", qFour)
	}

	// 5. Blocked-only filter excludes exact + subdomain hosts and never collides with unfiltered cache.
	resBlocked, err := tool.Execute(context.Background(), json.RawMessage(fmt.Sprintf(`{"query":%q,"blocked_domains":["github.com","example.org"]}`, q)), nil)
	if err != nil {
		t.Fatalf("blocked-only failed: %v", err)
	}
	detBlocked := resBlocked.Details.(map[string]any)
	if detBlocked["cached"] != false {
		t.Fatal("blocked-only query must not hit unfiltered cache")
	}
	blockedItems := detBlocked["results"].([]map[string]any)
	if len(blockedItems) != 2 {
		t.Fatalf("expected 2 results after blocking github.com + example.org (keeping docs.python.org & notgithub.com), got %#v", blockedItems)
	}
}
