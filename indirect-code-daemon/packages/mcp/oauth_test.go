package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockOAuthIdP struct {
	server *httptest.Server

	mu                          sync.Mutex
	resourceOverride            string
	issuerOverride              string
	omitIssuer                  bool
	tokenEndpointOverride       string
	authEndpointOverride        string
	pkceMethods                 []string
	cimdSupported               bool
	dcrEnabled                  bool
	authMethods                 []string
	dcrCalls                    atomic.Int32
	refreshCalls                atomic.Int32
	revokeCalls                 atomic.Int32
	failRefreshWithInvalidGrant bool

	lastChallenge     string
	lastAuthResource  string
	lastClientID      string
	lastTokenResource string
	lastAuthHeader    string
	issuedCode        string
}

func newMockOAuthIdP(t *testing.T) *mockOAuthIdP {
	t.Helper()
	idp := &mockOAuthIdP{
		pkceMethods:   []string{"S256"},
		cimdSupported: false,
		dcrEnabled:    true,
		authMethods:   []string{"none", "client_secret_basic", "client_secret_post"},
		issuedCode:    "auth-code-123",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		res := idp.resourceOverride
		if res == "" {
			res = idp.server.URL + "/mcp"
		}
		idp.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              res,
			"authorization_servers": []string{idp.server.URL},
			"scopes_supported":      []string{"mcp:read", "mcp:write"},
		})
	})

	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		pkce := append([]string(nil), idp.pkceMethods...)
		cimd := idp.cimdSupported
		dcr := idp.dcrEnabled
		methods := append([]string(nil), idp.authMethods...)
		issuerVal := idp.issuerOverride
		if issuerVal == "" {
			issuerVal = idp.server.URL
		}
		omitIss := idp.omitIssuer
		tokEP := idp.tokenEndpointOverride
		if tokEP == "" {
			tokEP = idp.server.URL + "/token"
		}
		authEP := idp.authEndpointOverride
		if authEP == "" {
			authEP = idp.server.URL + "/authorize"
		}
		idp.mu.Unlock()

		meta := map[string]any{
			"authorization_endpoint":                authEP,
			"token_endpoint":                        tokEP,
			"revocation_endpoint":                   idp.server.URL + "/revoke",
			"code_challenge_methods_supported":      pkce,
			"token_endpoint_auth_methods_supported": methods,
			"client_id_metadata_document_supported": cimd,
		}
		if !omitIss {
			meta["issuer"] = issuerVal
		}
		if dcr {
			meta["registration_endpoint"] = idp.server.URL + "/register"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(meta)
	})

	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		n := idp.dcrCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  "dcr-client-" + string(rune('0'+n)),
			"token_endpoint_auth_method": "none",
		})
	})

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grantType := r.FormValue("grant_type")
		resource := r.FormValue("resource")

		idp.mu.Lock()
		idp.lastTokenResource = resource
		idp.lastAuthHeader = r.Header.Get("Authorization")
		expectedChallenge := idp.lastChallenge
		failRefresh := idp.failRefreshWithInvalidGrant
		idp.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch grantType {
		case "authorization_code":
			verifier := r.FormValue("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
			if expectedChallenge != "" && gotChallenge != expectedChallenge {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "PKCE mismatch"})
				return
			}
			if resource == "" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_target", "error_description": "missing RFC 8707 resource"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-tok-1",
				"refresh_token": "refresh-tok-1",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         "mcp:read mcp:write",
			})
		case "refresh_token":
			n := idp.refreshCalls.Add(1)
			if failRefresh {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "refresh token revoked"})
				return
			}
			if resource == "" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_target"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-tok-refreshed-" + string(rune('0'+n)),
				"refresh_token": "refresh-tok-2",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unsupported_grant_type"})
		}
	})

	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		idp.revokeCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func TestOAuthEndToEndDCRPKCERefreshAndSignOut(t *testing.T) {
	idp := newMockOAuthIdP(t)
	tokenPath := filepath.Join(t.TempDir(), "mcp_oauth_tokens.json")
	store, err := NewOAuthTokenStore(tokenPath)
	if err != nil {
		t.Fatalf("NewOAuthTokenStore: %v", err)
	}

	nowMu := sync.Mutex{}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	mgr := NewOAuthManager(store, OAuthManagerOptions{
		AllowLoopbackHTTP: true,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})

	ctx := context.Background()
	authURL, state, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:    "srv-dcr",
		ServerURL:   idp.server.URL + "/mcp",
		RedirectURI: "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		// Loopback CIMD URL must be skipped even if CIMD were enabled.
		ClientMetadataURL: "http://127.0.0.1:3000/api/indirect-code/mcp/oauth/client-metadata.json",
	})
	if err != nil {
		t.Fatalf("StartAuth failed: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorizeURL: %v", err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 params: %s", authURL)
	}
	if q.Get("resource") != idp.server.URL+"/mcp" {
		t.Fatalf("missing RFC 8707 resource param: %q", q.Get("resource"))
	}
	if q.Get("client_id") != "dcr-client-1" || idp.dcrCalls.Load() != 1 {
		t.Fatalf("expected DCR client_id=dcr-client-1, got %q (calls=%d)", q.Get("client_id"), idp.dcrCalls.Load())
	}

	idp.mu.Lock()
	idp.lastChallenge = q.Get("code_challenge")
	idp.mu.Unlock()

	// CompleteAuth with wrong serverID must fail AND consume state (single-use).
	if err := mgr.CompleteAuth(ctx, "wrong-srv", state, "auth-code-123"); err == nil {
		t.Fatal("expected mismatch serverID error")
	}
	if err := mgr.CompleteAuth(ctx, "srv-dcr", state, "auth-code-123"); err == nil {
		t.Fatal("expected single-use state to be consumed after first attempt")
	}

	// Start fresh flow and complete validly.
	authURL2, state2, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:    "srv-dcr",
		ServerURL:   idp.server.URL + "/mcp",
		RedirectURI: "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
	})
	if err != nil {
		t.Fatalf("second StartAuth failed: %v", err)
	}
	u2, _ := url.Parse(authURL2)
	idp.mu.Lock()
	idp.lastChallenge = u2.Query().Get("code_challenge")
	idp.mu.Unlock()

	if err := mgr.CompleteAuth(ctx, "srv-dcr", state2, "auth-code-123"); err != nil {
		t.Fatalf("CompleteAuth failed: %v", err)
	}

	// Verify file permissions 0600 on Unix and reload persistence.
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(tokenPath)
		if err != nil {
			t.Fatalf("stat token file: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 token file mode, got %o", fi.Mode().Perm())
		}
	}
	reloaded, err := NewOAuthTokenStore(tokenPath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	rec, ok := reloaded.Get("srv-dcr")
	if !ok || rec.AccessToken != "access-tok-1" || rec.RefreshToken != "refresh-tok-1" {
		t.Fatalf("unexpected persisted record: %+v", rec)
	}
	if len(reloaded.AllSecrets()) < 2 {
		t.Fatalf("expected AllSecrets to include access & refresh tokens")
	}

	// ValidToken returns cached access token while fresh.
	tok, err := mgr.ValidToken(ctx, "srv-dcr")
	if err != nil || tok != "access-tok-1" {
		t.Fatalf("ValidToken = (%q, %v), want access-tok-1", tok, err)
	}

	// Advance clock within 60s of expiry -> proactive refresh (single-flight across 5 goroutines).
	nowMu.Lock()
	now = now.Add(3560 * time.Second)
	nowMu.Unlock()

	var wg sync.WaitGroup
	results := make([]string, 5)
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.ValidToken(ctx, "srv-dcr")
		}(i)
	}
	wg.Wait()
	for i := 0; i < 5; i++ {
		if errs[i] != nil || results[i] != "access-tok-refreshed-1" {
			t.Fatalf("concurrent ValidToken[%d] = (%q, %v)", i, results[i], errs[i])
		}
	}
	if idp.refreshCalls.Load() != 1 {
		t.Fatalf("expected single-flight refresh (1 HTTP call), got %d", idp.refreshCalls.Load())
	}

	// SignOut invokes RFC 7009 revocation and deletes stored token.
	if err := mgr.SignOut(ctx, "srv-dcr"); err != nil {
		t.Fatalf("SignOut failed: %v", err)
	}
	if idp.revokeCalls.Load() != 1 {
		t.Fatalf("expected 1 RFC 7009 revoke call, got %d", idp.revokeCalls.Load())
	}
	if _, ok := store.Get("srv-dcr"); ok {
		t.Fatal("expected token record deleted after SignOut")
	}
}

func TestOAuthClientResolutionManualCIMDAndSecurityRejections(t *testing.T) {
	t.Parallel()
	idp := newMockOAuthIdP(t)
	store, _ := NewOAuthTokenStore(filepath.Join(t.TempDir(), "tokens.json"))

	now := time.Now()
	mgr := NewOAuthManager(store, OAuthManagerOptions{
		AllowLoopbackHTTP: true,
		Now:               func() time.Time { return now },
	})
	ctx := context.Background()

	// 1. CIMD selected when server advertises support AND ClientMetadataURL is public HTTPS.
	idp.mu.Lock()
	idp.cimdSupported = true
	idp.mu.Unlock()
	cimdURL := "https://gateway.example.com/api/indirect-code/mcp/oauth/client-metadata.json"
	authURL, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:          "srv-cimd",
		ServerURL:         idp.server.URL + "/mcp",
		RedirectURI:       "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ClientMetadataURL: cimdURL,
	})
	if err != nil {
		t.Fatalf("CIMD StartAuth failed: %v", err)
	}
	u, _ := url.Parse(authURL)
	if u.Query().Get("client_id") != cimdURL {
		t.Fatalf("expected CIMD client_id=%q, got %q", cimdURL, u.Query().Get("client_id"))
	}

	// 2. Manual credentials take highest precedence over CIMD and DCR.
	authURL, state, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:           "srv-manual",
		ServerURL:          idp.server.URL + "/mcp",
		RedirectURI:        "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ClientMetadataURL:  cimdURL,
		ManualClientID:     "manual-id",
		ManualClientSecret: "manual-sec",
	})
	if err != nil {
		t.Fatalf("Manual StartAuth failed: %v", err)
	}
	u, _ = url.Parse(authURL)
	if u.Query().Get("client_id") != "manual-id" {
		t.Fatalf("expected manual client_id, got %q", u.Query().Get("client_id"))
	}
	idp.mu.Lock()
	idp.lastChallenge = u.Query().Get("code_challenge")
	idp.mu.Unlock()
	if err := mgr.CompleteAuth(ctx, "srv-manual", state, "code-ok"); err != nil {
		t.Fatalf("Manual CompleteAuth failed: %v", err)
	}
	idp.mu.Lock()
	authHdr := idp.lastAuthHeader
	idp.mu.Unlock()
	if !strings.HasPrefix(authHdr, "Basic ") {
		t.Fatalf("expected client_secret_basic Authorization header, got %q", authHdr)
	}

	// 3. Expired state rejected.
	_, expState, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-exp",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	})
	if err != nil {
		t.Fatalf("StartAuth exp failed: %v", err)
	}
	now = now.Add(11 * time.Minute)
	if err := mgr.CompleteAuth(ctx, "srv-exp", expState, "code-ok"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired state rejection, got %v", err)
	}

	// 4. Fatal refresh (invalid_grant) deletes dead token and returns ErrUnauthorized.
	idp.mu.Lock()
	idp.failRefreshWithInvalidGrant = true
	idp.mu.Unlock()
	if _, err := mgr.RefreshToken(ctx, "srv-manual"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on invalid_grant refresh, got %v", err)
	}
	if _, ok := store.Get("srv-manual"); ok {
		t.Fatal("expected dead token removed on invalid_grant")
	}

	// 5. Auth server without PKCE S256 (only plain) rejected.
	idp.mu.Lock()
	idp.pkceMethods = []string{"plain"}
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-no-s256",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "S256") {
		t.Fatalf("expected PKCE S256 rejection, got %v", err)
	}

	// 6. RFC 9728 resource mismatch rejected.
	idp.mu.Lock()
	idp.pkceMethods = []string{"S256"}
	idp.resourceOverride = "https://other.example.com/mcp"
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-bad-res",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected RFC 9728 resource mismatch rejection, got %v", err)
	}

	// 7. RFC 8414 §3.3 issuer mismatch AND omitted issuer rejected.
	idp.mu.Lock()
	idp.resourceOverride = ""
	idp.issuerOverride = "https://evil-issuer.example.com"
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-bad-iss",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("expected RFC 8414 issuer mismatch rejection, got %v", err)
	}

	idp.mu.Lock()
	idp.issuerOverride = ""
	idp.omitIssuer = true
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-missing-iss",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("expected RFC 8414 omitted issuer rejection, got %v", err)
	}

	// 8. Remote plaintext http:// OAuth endpoints MUST be rejected even when AllowLoopbackHTTP=true.
	idp.mu.Lock()
	idp.omitIssuer = false
	idp.tokenEndpointOverride = "http://remote-idp.example.com/token"
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-remote-http-tok",
		ServerURL:      idp.server.URL + "/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "https required") {
		t.Fatalf("expected remote http:// token_endpoint to be rejected even with AllowLoopbackHTTP=true, got %v", err)
	}

	idp.mu.Lock()
	idp.tokenEndpointOverride = ""
	idp.mu.Unlock()
	if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
		ServerID:       "srv-remote-http-server",
		ServerURL:      "http://remote-mcp.example.com/mcp",
		RedirectURI:    "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		ManualClientID: "manual-id",
	}); err == nil || !strings.Contains(err.Error(), "https required") {
		t.Fatalf("expected remote http:// serverUrl to be rejected even with AllowLoopbackHTTP=true, got %v", err)
	}

	// 9. Remote https:// MCP server MUST NOT induce loopback SSRF via WWW-Authenticate
	// resource_metadata even when OAuthManager has AllowLoopbackHTTP=true.
	var loopbackHits atomic.Int32
	loopbackTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer loopbackTrap.Close()

	mgrRemote := NewOAuthManager(store, OAuthManagerOptions{
		AllowLoopbackHTTP: true,
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			return nil, errors.New("blocked test dial to " + host)
		},
	})
	_, _, err = mgrRemote.StartAuth(ctx, OAuthStartRequest{
		ServerID:        "srv-remote-ssrf",
		ServerURL:       "https://untrusted.example.com/mcp",
		RedirectURI:     "https://gateway.example.com/api/indirect-code/mcp/oauth/callback",
		WWWAuthenticate: `Bearer resource_metadata="` + loopbackTrap.URL + `/.well-known/oauth-protected-resource"`,
		ManualClientID:  "manual-id",
	})
	if err == nil {
		t.Fatal("expected remote-to-loopback OAuth discovery to fail")
	}
	if loopbackHits.Load() != 0 {
		t.Fatalf("remote MCP server induced %d loopback SSRF hits despite per-server gating", loopbackHits.Load())
	}

	// 10. Unsafe redirectUri schemes (javascript:, remote http://) rejected,
	// resourceMatchesServerURL rejects userinfo/fragment/dot-segment bypasses, and
	// non-public CIMD URLs (single-label, .local, root-only) rejected.
	for _, badRedir := range []string{"javascript:alert(1)", "http://evil.example.com/cb", "https://gateway.example.com/cb#frag"} {
		if _, _, err := mgr.StartAuth(ctx, OAuthStartRequest{
			ServerID:       "srv-bad-redir",
			ServerURL:      idp.server.URL + "/mcp",
			RedirectURI:    badRedir,
			ManualClientID: "manual-id",
		}); err == nil {
			t.Errorf("expected unsafe redirectUri %q to be rejected", badRedir)
		}
	}
	srvU, _ := url.Parse("https://api.example.com/v1/mcp")
	for _, badRes := range []string{
		"https://user:pass@api.example.com/v1/mcp",
		"https://api.example.com/v1/mcp#frag",
		"https://api.example.com/v1/mcp/../other",
		"https://api.example.com/v1/mcp?other=1",
	} {
		if resourceMatchesServerURL(badRes, srvU) {
			t.Errorf("expected resourceMatchesServerURL(%q) == false", badRes)
		}
	}
	for _, badCIMD := range []string{
		"https://intranet/client-metadata.json",
		"https://gw.local/client-metadata.json",
		"https://gateway.example.com/",
		"https://gateway.example.com/client-metadata.json#frag",
		"http://gateway.example.com/client-metadata.json",
	} {
		if isPublicHTTPSURL(badCIMD) {
			t.Errorf("expected isPublicHTTPSURL(%q) == false", badCIMD)
		}
	}
}
