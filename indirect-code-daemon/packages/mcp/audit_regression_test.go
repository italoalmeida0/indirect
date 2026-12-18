package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type reinitStormTransport struct {
	mu           sync.Mutex
	onMessage    MessageHandler
	sessionGen   atomic.Int32
	initCalls    atomic.Int32
	expiredOnce  atomic.Int32
	blockOnce    chan struct{}
	expiredCount int32
}

func (tr *reinitStormTransport) Start(_ context.Context, onMessage MessageHandler) error {
	tr.mu.Lock()
	tr.onMessage = onMessage
	tr.mu.Unlock()
	return nil
}

func (tr *reinitStormTransport) Notify(_ context.Context, _ string, _ []byte) error { return nil }
func (tr *reinitStormTransport) Close(_ context.Context) error                      { return nil }

func (tr *reinitStormTransport) Send(_ context.Context, reqID uint64, method string, _ []byte) error {
	if method == "initialize" {
		tr.initCalls.Add(1)
		time.Sleep(20 * time.Millisecond)
		tr.sessionGen.Add(1)
		resp := Response{
			JSONRPC: "2.0",
			ID:      json.RawMessage(fmt.Sprintf("%d", reqID)),
			Result:  json.RawMessage(`{"protocolVersion":"2025-03-26","serverInfo":{"name":"test","version":"1"}}`),
		}
		raw, _ := json.Marshal(resp)
		tr.mu.Lock()
		cb := tr.onMessage
		tr.mu.Unlock()
		go cb(raw)
		return nil
	}
	// First wave of 6 callers all hit ErrSessionExpired simultaneously at sessionGen == 1.
	if tr.sessionGen.Load() == 1 {
		if tr.expiredOnce.Add(1) == tr.expiredCount {
			close(tr.blockOnce)
		}
		<-tr.blockOnce
		return ErrSessionExpired
	}
	resp := Response{
		JSONRPC: "2.0",
		ID:      json.RawMessage(fmt.Sprintf("%d", reqID)),
		Result:  json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`),
	}
	raw, _ := json.Marshal(resp)
	tr.mu.Lock()
	cb := tr.onMessage
	tr.mu.Unlock()
	go cb(raw)
	return nil
}

func TestClientConcurrent404ReinitSingleFlight(t *testing.T) {
	t.Parallel()
	const workers = 6
	tr := &reinitStormTransport{
		blockOnce:    make(chan struct{}),
		expiredCount: workers,
	}
	c := NewClient(tr, ClientOptions{})
	if _, err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("initial Initialize failed: %v", err)
	}
	if tr.initCalls.Load() != 1 {
		t.Fatalf("expected 1 initial init, got %d", tr.initCalls.Load())
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.CallTool(context.Background(), "echo", map[string]any{}, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent call after 404 failed: %v", err)
		}
	}
	// Total initialize calls must be exactly 2 (initial + 1 single-flight re-init).
	if got := tr.initCalls.Load(); got != 2 {
		t.Fatalf("expected 2 total initialize calls (1 initial + 1 re-init), got %d", got)
	}
}

func TestHTTP401PreservesBodyDetailWhenRefreshFails(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"token_revoked_detail_xyz"}`))
	}))
	defer srv.Close()

	tr := NewHTTPTransport(HTTPConfig{
		ServerID:          "srv1",
		URL:               srv.URL,
		AllowLoopback:     true,
		AllowInsecureHTTP: true,
		RefreshToken: func(ctx context.Context) (string, error) {
			return "", errors.New("refresh failed")
		},
	})
	if err := tr.Start(context.Background(), func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	err := tr.Send(context.Background(), 1, "tools/list", []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	var uerr *UnauthorizedError
	if !errors.As(err, &uerr) {
		t.Fatalf("expected *UnauthorizedError, got %T", err)
	}
	if !strings.Contains(uerr.Detail, "token_revoked_detail_xyz") {
		t.Fatalf("401 response body detail was lost before closeBody: got %q", uerr.Detail)
	}
}

func TestPrepareStdioLaunchPreExpandedPreventsDoubleExpansion(t *testing.T) {
	t.Parallel()
	_, args, _, env, err := prepareStdioLaunch(StdioConfig{
		Command:     "echo",
		Args:        []string{"literal-${SECRET_B}-${PLUGIN_ROOT}"},
		Env:         map[string]string{"MY_VAL": "val-${SECRET_B}-${PLUGIN_DATA}"},
		PluginRoot:  "/opt/plugin",
		PluginData:  "/var/plugin_data",
		Variables:   map[string]string{"SECRET_B": "LEAKED_B"},
		PreExpanded: true,
		IsPlugin:    true,
	})
	if err != nil {
		t.Fatalf("prepareStdioLaunch failed: %v", err)
	}
	if len(args) != 1 || args[0] != "literal-${SECRET_B}-${PLUGIN_ROOT}" {
		t.Fatalf("PreExpanded args were double-expanded: %v", args)
	}
	foundMyVal := ""
	foundPluginRoot := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "MY_VAL=") {
			foundMyVal = strings.TrimPrefix(kv, "MY_VAL=")
		}
		if strings.HasPrefix(kv, "PLUGIN_ROOT=") {
			foundPluginRoot = strings.TrimPrefix(kv, "PLUGIN_ROOT=")
		}
	}
	if foundMyVal != "val-${SECRET_B}-${PLUGIN_DATA}" {
		t.Fatalf("PreExpanded env was double-expanded: %q", foundMyVal)
	}
	if foundPluginRoot != "/opt/plugin" {
		t.Fatalf("PLUGIN_ROOT env missing: %q", foundPluginRoot)
	}
}

func TestOAuthAllowPrivateLANAndProxyLoopbackBypass(t *testing.T) {
	mgr := NewOAuthManager(nil, OAuthManagerOptions{AllowLoopbackHTTP: true})

	pubPol, _ := mgr.policyAndClientFor("https://api.example.com/mcp", false)
	if pubPol.AllowPrivateLAN {
		t.Fatalf("public OAuth policy must NOT allow private LAN when allowPrivateLAN=false")
	}
	lanPol, _ := mgr.policyAndClientFor("https://192.168.1.10/mcp", true)
	if !lanPol.AllowPrivateLAN {
		t.Fatalf("OAuth policy must allow private LAN when allowPrivateLAN=true")
	}
	if lanPol.AllowLoopback {
		t.Fatalf("non-loopback LAN server must NOT enable AllowLoopback")
	}

	// Verify loopback target bypasses configured HTTPProxy while remote uses it.
	tr := newPinnedHTTPTransport(ssrfPolicy{
		AllowLoopback:   true,
		AllowPrivateLAN: false,
		HTTPProxy:       "http://127.0.0.1:7890",
	}, 2*time.Second)

	localReq := &http.Request{URL: mustParseURL(t, "http://127.0.0.1:9999/mcp")}
	if pu, err := tr.Proxy(localReq); err != nil || pu != nil {
		t.Fatalf("expected loopback request to bypass HTTPProxy, got pu=%v err=%v", pu, err)
	}
	remoteReq := &http.Request{URL: mustParseURL(t, "https://mcp.example.com/mcp")}
	if pu, err := tr.Proxy(remoteReq); err != nil || pu == nil || pu.Host != "127.0.0.1:7890" {
		t.Fatalf("expected remote request to use configured HTTPProxy, got pu=%v err=%v", pu, err)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
