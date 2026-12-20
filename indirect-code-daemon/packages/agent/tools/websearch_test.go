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

	tool := &SearchWebTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: ddgHTMLSrv.URL,
		DDGLiteEndpoint: ddgLiteSrv.URL,
	}
	var progressMsgs []string
	res, err := tool.Execute(
		context.Background(),
		json.RawMessage(`{"query":"fallback-chain-unique-test","count":5}`),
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

	tool := &SearchWebTool{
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
	_, cached := webCache[q+"|10|0"]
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

	tool := &SearchWebTool{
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
	_, cached := webCache[q+"|10|0"]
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

	tool := &SearchWebTool{
		CWD:             t.TempDir(),
		Client:          &http.Client{Timeout: 5 * time.Second},
		ExaEndpoint:     exaSrv.URL,
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}
	raw := json.RawMessage(`{"query":"exa-offset-cache-probe","count":1,"offset":1}`)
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

	tool := &SearchWebTool{
		CWD:             t.TempDir(),
		Sandbox:         NewSandbox(t.TempDir()),
		ExaEndpoint:     "http://127.0.0.1:1/",
		DDGHTMLEndpoint: "http://127.0.0.1:1/",
		DDGLiteEndpoint: "http://127.0.0.1:1/",
	}
	for _, args := range []string{`{}`, `{"query":""}`, `{"query":"x","offset":-1}`, `{"query":"x","count":999}`} {
		// count:999 clamps (no validation error); the rest must error.
		_, err := tool.Execute(context.Background(), json.RawMessage(args), nil)
		if strings.Contains(args, "count") {
			continue
		}
		if err == nil {
			t.Fatalf("expected error for %s", args)
		}
	}
}

func TestSearchWebCache(t *testing.T) {
	tool := &SearchWebTool{CWD: t.TempDir(), Sandbox: NewSandbox(t.TempDir())}
	// Direct cache contract: search() stores and reuses.
	key := "cache-probe|10|0"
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
	tool := &SearchWebTool{CWD: t.TempDir(), Sandbox: NewSandbox(t.TempDir())}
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
	tool := &SearchWebTool{CWD: t.TempDir()}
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
	tool := &SearchWebTool{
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
