package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPTransportJSONAndSSESessionLifecycle(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		activeSession  = "sess-1"
		initCount      atomic.Int32
		deleteReceived atomic.Bool
		ssePushCh      = make(chan string, 4)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			if r.Header.Get("Mcp-Session-Id") != "" {
				deleteReceived.Store(true)
			}
			w.WriteHeader(http.StatusNoContent)
			return

		case http.MethodGet:
			// Passive SSE stream pushing notifications/tools/list_changed.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if flusher != nil {
				flusher.Flush()
			}
			for {
				select {
				case payload := <-ssePushCh:
					fmt.Fprintf(w, "id: ev-push-1\nevent: message\ndata: %s\n\n", payload)
					if flusher != nil {
						flusher.Flush()
					}
				case <-r.Context().Done():
					return
				}
			}

		case http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			var msg rawMessage
			_ = json.Unmarshal(raw, &msg)

			if msg.Method == "initialize" {
				n := initCount.Add(1)
				mu.Lock()
				activeSession = fmt.Sprintf("sess-%d", n)
				sid := activeSession
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Mcp-Session-Id", sid)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"protocolVersion": ProtocolVersion,
						"serverInfo":      map[string]any{"name": "mock-http", "version": "1.0"},
						"instructions":    "HTTP server instructions",
						"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
					},
				})
				return
			}

			mu.Lock()
			wantSID := activeSession
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != wantSID {
				w.WriteHeader(http.StatusNotFound)
				return
			}

			if msg.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}

			if msg.Method == "tools/list" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "stream_big", "description": "Streams SSE + >64KiB payload"},
						},
					},
				})
				return
			}

			if msg.Method == "tools/call" {
				var p struct {
					Name string         `json:"name"`
					Meta map[string]any `json:"_meta"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				// Respond with Streamable HTTP text/event-stream (CRLF line endings + >64KiB payload).
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				if tok := p.Meta["progressToken"]; tok != nil {
					notif, _ := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"method":  "notifications/progress",
						"params":  map[string]any{"progressToken": tok, "progress": 1, "total": 1, "message": "streaming"},
					})
					fmt.Fprintf(w, "id: ev-1\r\nevent: message\r\ndata: %s\r\n\r\n", string(notif))
					if flusher != nil {
						flusher.Flush()
					}
				}
				big := strings.Repeat("H", 96*1024)
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": big}}},
				})
				fmt.Fprintf(w, "id: ev-2\r\ndata: %s\r\n\r\n", string(resp))
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
		}
	}))
	defer srv.Close()

	listChangedCh := make(chan struct{}, 1)
	tr := NewHTTPTransport(HTTPConfig{
		ServerID:          "http-demo",
		URL:               srv.URL,
		AllowLoopback:     true,
		AllowInsecureHTTP: true,
		Headers:           map[string]string{"X-Custom": "abc"},
	})
	client := NewClient(tr, ClientOptions{
		TimeoutSeconds: 15,
		OnToolsChanged: func() {
			select {
			case listChangedCh <- struct{}{}:
			default:
			}
		},
	})
	defer func() { _ = client.Close(context.Background()) }()

	ctx := context.Background()
	initRes, err := client.Initialize(ctx)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	if initRes.ServerInfo.Name != "mock-http" || tr.SessionID() != "sess-1" {
		t.Fatalf("unexpected init=%+v sid=%q", initRes, tr.SessionID())
	}

	// Call tool returning text/event-stream with mid-stream progress + 96 KiB payload.
	var gotProgress string
	res, err := client.CallTool(ctx, "stream_big", nil, func(msg string) {
		gotProgress = msg
	})
	if err != nil {
		t.Fatalf("CallTool SSE failed: %v", err)
	}
	if gotProgress != "streaming" {
		t.Fatalf("expected progress 'streaming', got %q", gotProgress)
	}
	if len(res.Content) != 1 || len(res.Content[0].Text) != 96*1024 {
		t.Fatalf("expected 96 KiB SSE payload, got %d", len(res.Content[0].Text))
	}

	// Passive GET SSE notification triggers OnToolsChanged.
	ssePushCh <- `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
	select {
	case <-listChangedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for passive SSE notifications/tools/list_changed")
	}

	// Simulate server session expiration (404): Client must transparently re-initialize and retry.
	mu.Lock()
	activeSession = "expired-on-server"
	mu.Unlock()

	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools after 404 session expiration failed: %v", err)
	}
	if len(tools) != 1 || initCount.Load() != 2 || tr.SessionID() != "sess-2" {
		t.Fatalf("expected transparent re-init (initCount=2, sid=sess-2), got count=%d sid=%q", initCount.Load(), tr.SessionID())
	}

	// Close sends DELETE with Mcp-Session-Id.
	if err := client.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !deleteReceived.Load() {
		t.Fatal("expected HTTP DELETE session teardown on Close")
	}
}

func TestHTTPTransport401RefreshAndUnauthorized(t *testing.T) {
	t.Parallel()
	var refreshCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-token" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource", scope="mcp:tools"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("expired"))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var msg rawMessage
		_ = json.Unmarshal(raw, &msg)
		if msg.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result":  map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]any{"name": "authed"}},
		})
	}))
	defer srv.Close()

	// Case 1: RefreshToken succeeds -> transparent retry succeeds.
	curToken := "stale-token"
	tr := NewHTTPTransport(HTTPConfig{
		ServerID:          "auth-refresh",
		URL:               srv.URL,
		AllowLoopback:     true,
		AllowInsecureHTTP: true,
		TokenProvider: func(_ context.Context) (string, error) {
			return curToken, nil
		},
		RefreshToken: func(_ context.Context) (string, error) {
			refreshCalls.Add(1)
			curToken = "fresh-token"
			return curToken, nil
		},
	})
	client := NewClient(tr, ClientOptions{TimeoutSeconds: 10})
	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("expected 401 refresh retry to succeed, got %v", err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls.Load())
	}
	_ = client.Close(context.Background())

	// Case 2: No RefreshToken -> OnUnauthorized invoked and UnauthorizedError returned.
	var gotWWW string
	tr2 := NewHTTPTransport(HTTPConfig{
		ServerID:          "auth-needed",
		URL:               srv.URL,
		AllowLoopback:     true,
		AllowInsecureHTTP: true,
		OnUnauthorized: func(www string) {
			gotWWW = www
		},
	})
	client2 := NewClient(tr2, ClientOptions{TimeoutSeconds: 10})
	_, err := client2.Initialize(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	var uerr *UnauthorizedError
	if !errors.As(err, &uerr) || uerr.Scope != "mcp:tools" || !strings.Contains(uerr.ResourceMetadataURL, "oauth-protected-resource") {
		t.Fatalf("unexpected UnauthorizedError: %+v", uerr)
	}
	if gotWWW == "" {
		t.Fatal("expected OnUnauthorized callback to fire")
	}
}

func TestHTTPTransportRejectsLegacySSE(t *testing.T) {
	t.Parallel()
	if err := ValidateTransportConfig("sse", "", ""); !errors.Is(err, ErrLegacySSEUnsupported) {
		t.Fatalf("expected ErrLegacySSEUnsupported for type=sse, got %v", err)
	}
	if err := ValidateTransportConfig("", "https://example.com/sse", ""); !errors.Is(err, ErrLegacySSEUnsupported) {
		t.Fatalf("expected ErrLegacySSEUnsupported for sseUrl, got %v", err)
	}

	// 405 Method Not Allowed on initialize.
	srv405 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv405.Close()
	c405 := NewClient(NewHTTPTransport(HTTPConfig{URL: srv405.URL, AllowLoopback: true, AllowInsecureHTTP: true}), ClientOptions{})
	if _, err := c405.Initialize(context.Background()); !errors.Is(err, ErrLegacySSEUnsupported) {
		t.Fatalf("expected ErrLegacySSEUnsupported on 405 initialize, got %v", err)
	}

	// Legacy SSE `event: endpoint` response on initialize.
	srvLegacyEvent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: endpoint\ndata: /messages?session=123\n\n"))
	}))
	defer srvLegacyEvent.Close()
	cEv := NewClient(NewHTTPTransport(HTTPConfig{URL: srvLegacyEvent.URL, AllowLoopback: true, AllowInsecureHTTP: true}), ClientOptions{})
	if _, err := cEv.Initialize(context.Background()); !errors.Is(err, ErrLegacySSEUnsupported) {
		t.Fatalf("expected ErrLegacySSEUnsupported on legacy endpoint event, got %v", err)
	}
}

func TestHTTPTransportSSRFIMDSControlPortsAndRedirectStripping(t *testing.T) {
	// 1. Cloud IMDS, link-local (ECS/EKS), IPv6 transition (NAT64/6to4/::/96),
	// non-global/doc IPv6, multicast/reserved, and non-canonical IPs must ALWAYS
	// be blocked even when AllowLoopback+AllowPrivateLAN are true.
	blockedURLs := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.170.2/v2/credentials",
		"http://169.254.170.23/v1/credentials",
		"http://[fe80::1]/mcp",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[64:ff9b::169.254.169.254]/mcp",
		"http://[64:ff9b::127.0.0.1]/mcp",
		"http://[64:ff9b::10.0.0.1]/mcp",
		"http://[2002:a9fe:a9fe::1]/mcp",
		"http://[2002:7f00:0001::1]/mcp",
		"http://[::127.0.0.1]/mcp",
		"http://[::169.254.169.254]/mcp",
		"http://[2001:db8::1]/mcp",
		"http://[fec0::1]/mcp",
		"http://0.1.2.3/mcp",
		"http://224.0.0.1/mcp",
		"http://240.0.0.1/mcp",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://metadata/v1",
		"https://instance-data/v1",
		"http://0x7f000001:8080/mcp",
		"http://0177.0.0.1:8080/mcp",
		"http://2130706433:8080/mcp",
		"http://127.1:8080/mcp",
		"http://foo.localhost:8080/mcp",
	}
	for _, u := range blockedURLs {
		tr := NewHTTPTransport(HTTPConfig{
			URL:               u,
			AllowLoopback:     true,
			AllowPrivateLAN:   true,
			AllowInsecureHTTP: true,
		})
		if err := tr.Start(context.Background(), nil); err == nil {
			t.Errorf("expected SSRF/IMDS/IPv6-transition/link-local URL %q to be blocked", u)
		}
	}

	// Verify DNS resolution of unconditionally-blocked IPs (ECS link-local, NAT64 IMDS)
	// is ALSO rejected even when AllowPrivateLAN=true.
	for _, badIP := range []string{"169.254.170.2", "64:ff9b::169.254.169.254", "2002:a9fe:a9fe::1", "::127.0.0.1", "2001:db8::1"} {
		c := NewClient(NewHTTPTransport(HTTPConfig{
			URL:             "https://evil-dns.example.com/mcp",
			AllowPrivateLAN: true,
			LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(badIP)}, nil
			},
		}), ClientOptions{TimeoutSeconds: 5})
		if _, err := c.Initialize(context.Background()); err == nil {
			t.Errorf("expected DNS resolution to %s to be blocked under AllowPrivateLAN=true", badIP)
		}
	}

	// Verify AllowPrivateLAN permits ONLY RFC1918, IPv6 ULA (excl. fd00:ec2::254), and CGNAT (excl. 100.100.100.200).
	for _, lanURL := range []string{
		"https://10.0.0.5/mcp",
		"https://172.16.0.5/mcp",
		"https://192.168.1.5/mcp",
		"https://100.64.1.5/mcp",
		"https://[fd12:3456::1]/mcp",
	} {
		trDeny := NewHTTPTransport(HTTPConfig{URL: lanURL, AllowPrivateLAN: false})
		if err := trDeny.Start(context.Background(), nil); err == nil {
			t.Errorf("expected private LAN URL %q blocked when AllowPrivateLAN=false", lanURL)
		}
		trAllow := NewHTTPTransport(HTTPConfig{URL: lanURL, AllowPrivateLAN: true})
		if err := trAllow.Start(context.Background(), nil); err != nil {
			t.Errorf("expected private LAN URL %q allowed when AllowPrivateLAN=true, got %v", lanURL, err)
		}
	}

	// 2. Active runner loopback control port must be blocked.
	ctrlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ctrlSrv.Close()
	parsedCtrl, _ := url.Parse(ctrlSrv.URL)
	ctrlPort, _ := strconv.Atoi(parsedCtrl.Port())

	trCtrl := NewHTTPTransport(HTTPConfig{
		URL:               ctrlSrv.URL,
		AllowLoopback:     true,
		AllowInsecureHTTP: true,
		ActiveControlPorts: func() map[int]struct{} {
			return map[int]struct{}{ctrlPort: {}}
		},
	})
	if err := trCtrl.Start(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "control port") {
		t.Fatalf("expected active runner control port %d to be blocked, got %v", ctrlPort, err)
	}

	// 3. DNS rebinding: public hostname resolving to loopback/private IP is blocked even when AllowLoopback=true.
	rebindClient := NewClient(NewHTTPTransport(HTTPConfig{
		URL:               "https://rebind.example.com/mcp",
		AllowLoopback:     true,
		AllowPrivateLAN:   false,
		AllowInsecureHTTP: false,
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
	}), ClientOptions{TimeoutSeconds: 5})
	if _, err := rebindClient.Initialize(context.Background()); err == nil || !strings.Contains(err.Error(), "DNS rebinding") {
		t.Fatalf("expected DNS rebinding block, got %v", err)
	}

	// 4. Cross-origin redirect strips Authorization and custom secret headers (including across multi-hop A -> B -> B/hop2).
	redirPolicy := ssrfPolicy{AllowLoopback: false, AllowPrivateLAN: false, AllowInsecureHTTP: false}
	check := makeCheckRedirect(redirPolicy, map[string]bool{"X-Secret-Header": true})
	prevReq, _ := http.NewRequest(http.MethodPost, "https://a.example.com/mcp", nil)
	nextReq, _ := http.NewRequest(http.MethodPost, "https://b.example.com/mcp", nil)
	nextReq.Header.Set("Authorization", "Bearer top-secret")
	nextReq.Header.Set("X-Secret-Header", "custom-secret")
	nextReq.Header.Set("Mcp-Session-Id", "sess-secret-123")
	nextReq.Header.Set("Accept", "application/json")
	if err := check(nextReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("cross-origin https redirect should be allowed with stripped headers, got %v", err)
	}
	if nextReq.Header.Get("Authorization") != "" || nextReq.Header.Get("X-Secret-Header") != "" || nextReq.Header.Get("Mcp-Session-Id") != "" {
		t.Fatalf("cross-origin redirect leaked headers: auth=%q custom=%q sid=%q", nextReq.Header.Get("Authorization"), nextReq.Header.Get("X-Secret-Header"), nextReq.Header.Get("Mcp-Session-Id"))
	}
	if nextReq.Header.Get("Accept") != "application/json" {
		t.Fatalf("expected non-secret Accept header to survive")
	}

	// Second hop on B (B -> B/hop2) must STILL strip headers copied from via[0] (origin A).
	hop2Req, _ := http.NewRequest(http.MethodPost, "https://b.example.com/hop2", nil)
	hop2Req.Header.Set("Authorization", "Bearer top-secret")
	hop2Req.Header.Set("X-Secret-Header", "custom-secret")
	hop2Req.Header.Set("Mcp-Session-Id", "sess-secret-123")
	if err := check(hop2Req, []*http.Request{prevReq, nextReq}); err != nil {
		t.Fatalf("second hop on B failed: %v", err)
	}
	if hop2Req.Header.Get("Authorization") != "" || hop2Req.Header.Get("X-Secret-Header") != "" || hop2Req.Header.Get("Mcp-Session-Id") != "" {
		t.Fatalf("multi-hop redirect leaked origin-A secrets onto B/hop2")
	}

	// Redirect from public host to loopback must be blocked.
	loopReq, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:8080/mcp", nil)
	if err := check(loopReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected external -> loopback redirect to be blocked")
	}
}

type endlessCharReader struct {
	b    byte
	read int
}

func (r *endlessCharReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.b
	}
	r.read += len(p)
	return len(p), nil
}

func TestHTTPTransportSSEBoundedLineCap(t *testing.T) {
	t.Parallel()
	tr := NewHTTPTransport(HTTPConfig{ServerID: "sse-cap"})

	// Adversarial infinite single-line stream without '\n' (both comment and data)
	// must fail immediately at maxLineBytes without reading unbounded bytes.
	const limit = 128 * 1024
	for _, prefix := range []string{":", "data: "} {
		endless := &endlessCharReader{b: 'A'}
		r := io.MultiReader(strings.NewReader(prefix), endless)
		err := tr.consumeSSEWithLimits(context.Background(), r, false, nil, limit, limit)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("prefix %q: expected SSE line cap error, got %v", prefix, err)
		}
		if endless.read > limit*3 {
			t.Fatalf("prefix %q: reader consumed %d bytes past %d cap", prefix, endless.read, limit)
		}
	}

	// Valid single line > 64 KiB within limit still succeeds.
	big := strings.Repeat("Z", 96*1024)
	var got string
	err := tr.consumeSSEWithLimits(context.Background(), strings.NewReader("data: "+big+"\n\n"), false, func(raw []byte) {
		got = string(raw)
	}, 256*1024, 256*1024)
	if err != nil {
		t.Fatalf("valid 96 KiB SSE line failed: %v", err)
	}
	if len(got) != 96*1024 {
		t.Fatalf("expected 96 KiB message, got %d", len(got))
	}
}
