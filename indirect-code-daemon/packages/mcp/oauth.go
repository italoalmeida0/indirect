package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	oauthMetadataMaxBytes = 256 * 1024
	oauthHTTPTimeout      = 15 * time.Second
	oauthDefaultStateTTL  = 10 * time.Minute
	oauthRefreshSkew      = 60 * time.Second
	oauthMaxPendingFlows  = 128
)

// OAuthTokenRecord persists OAuth client metadata and tokens for one MCP server
// inside <slot>/mcp_oauth_tokens.json (0600).
type OAuthTokenRecord struct {
	ServerID                 string `json:"serverId"`
	ServerURL                string `json:"serverUrl"`
	Issuer                   string `json:"issuer,omitempty"`
	Resource                 string `json:"resource,omitempty"`
	ClientID                 string `json:"clientId,omitempty"`
	ClientSecret             string `json:"clientSecret,omitempty"`
	ClientRegistrationMethod string `json:"clientRegistrationMethod,omitempty"` // "manual" | "cimd" | "dcr"
	AuthorizationEndpoint    string `json:"authorizationEndpoint,omitempty"`
	TokenEndpoint            string `json:"tokenEndpoint,omitempty"`
	RevocationEndpoint       string `json:"revocationEndpoint,omitempty"`
	TokenEndpointAuthMethod  string `json:"tokenEndpointAuthMethod,omitempty"` // "none" | "client_secret_basic" | "client_secret_post"
	AccessToken              string `json:"accessToken,omitempty"`
	RefreshToken             string `json:"refreshToken,omitempty"`
	TokenType                string `json:"tokenType,omitempty"`
	Scope                    string `json:"scope,omitempty"`
	ExpiresAt                int64  `json:"expiresAt,omitempty"` // unix ms
	AllowPrivateLAN          bool   `json:"allowPrivateLAN,omitempty"`
}

type oauthTokenFile struct {
	Version int                         `json:"version"`
	Servers map[string]OAuthTokenRecord `json:"servers"`
}

// OAuthTokenStore manages atomic 0600 persistence of mcp_oauth_tokens.json.
type OAuthTokenStore struct {
	path    string
	mu      sync.RWMutex
	servers map[string]OAuthTokenRecord
}

// NewOAuthTokenStore opens or initializes the token store at path.
func NewOAuthTokenStore(path string) (*OAuthTokenStore, error) {
	st := &OAuthTokenStore{
		path:    path,
		servers: make(map[string]OAuthTokenRecord),
	}
	if strings.TrimSpace(path) == "" {
		return st, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, fmt.Errorf("mcp oauth store read: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return st, nil
	}
	var f oauthTokenFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("mcp oauth store parse: %w", err)
	}
	if f.Servers != nil {
		st.servers = f.Servers
	}
	return st, nil
}

// Get returns the stored token record for serverID.
func (s *OAuthTokenStore) Get(serverID string) (OAuthTokenRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.servers[serverID]
	return rec, ok
}

// Set stores or updates rec and commits the file atomically with mode 0600.
func (s *OAuthTokenStore) Set(rec OAuthTokenRecord) error {
	if strings.TrimSpace(rec.ServerID) == "" {
		return fmt.Errorf("mcp oauth store: serverId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.servers[rec.ServerID] = rec
	return s.saveLocked()
}

// Delete removes serverID from the store and commits atomically with mode 0600.
func (s *OAuthTokenStore) Delete(serverID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.servers[serverID]; !ok {
		return nil
	}
	delete(s.servers, serverID)
	return s.saveLocked()
}

// List returns a shallow copy of all stored records.
func (s *OAuthTokenStore) List() map[string]OAuthTokenRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]OAuthTokenRecord, len(s.servers))
	for k, v := range s.servers {
		out[k] = v
	}
	return out
}

// AllSecrets returns all non-empty tokens and client secrets for redaction.
func (s *OAuthTokenStore) AllSecrets() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, rec := range s.servers {
		if rec.AccessToken != "" {
			out = append(out, rec.AccessToken)
		}
		if rec.RefreshToken != "" {
			out = append(out, rec.RefreshToken)
		}
		if rec.ClientSecret != "" {
			out = append(out, rec.ClientSecret)
		}
	}
	return out
}

func (s *OAuthTokenStore) saveLocked() error {
	if strings.TrimSpace(s.path) == "" {
		return nil
	}
	payload := oauthTokenFile{
		Version: 1,
		Servers: s.servers,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.path, data, 0o600)
}

// OAuthStartRequest carries parameters for OAuthManager.StartAuth.
type OAuthStartRequest struct {
	ServerID           string
	ServerURL          string
	RedirectURI        string
	ClientMetadataURL  string // optional public non-loopback https:// CIMD URL
	ManualClientID     string
	ManualClientSecret string
	WWWAuthenticate    string
	ExtraScopes        []string
	AllowPrivateLAN    bool
}

// OAuthManagerOptions configures OAuthManager discovery and HTTP behavior.
type OAuthManagerOptions struct {
	AllowLoopbackHTTP  bool
	InsecureTLS        bool
	HTTPProxy          string
	ActiveControlPorts func() map[int]struct{}
	LookupIP           func(ctx context.Context, host string) ([]netip.Addr, error)
	Now                func() time.Time
	StateTTL           time.Duration
}

type pendingOAuthFlow struct {
	serverID                 string
	serverURL                string
	issuer                   string
	resource                 string
	redirectURI              string
	clientID                 string
	clientSecret             string
	clientRegistrationMethod string
	authorizationEndpoint    string
	tokenEndpoint            string
	revocationEndpoint       string
	tokenEndpointAuthMethod  string
	codeVerifier             string
	scope                    string
	allowPrivateLAN          bool
	expiresAt                time.Time
}

type refreshFlight struct {
	done  chan struct{}
	token string
	err   error
}

// OAuthManager orchestrates MCP OAuth 2.0 + PKCE (S256) discovery, client
// resolution (Manual -> CIMD -> DCR), token exchange, refresh, and sign-out.
type OAuthManager struct {
	store                    *OAuthTokenStore
	opts                     OAuthManagerOptions
	publicPolicy             ssrfPolicy
	publicClient             *http.Client
	loopbackPolicy           ssrfPolicy
	loopbackClient           *http.Client
	privateLANPolicy         ssrfPolicy
	privateLANClient         *http.Client
	loopbackPrivateLANPolicy ssrfPolicy
	loopbackPrivateLANClient *http.Client
	nowFn                    func() time.Time
	stateTTL                 time.Duration

	mu       sync.Mutex
	pending  map[string]*pendingOAuthFlow // keyed by state, strictly in RAM
	refMu    sync.Mutex
	inFlight map[string]*refreshFlight
}

// NewOAuthManager constructs an OAuthManager backed by store.
func NewOAuthManager(store *OAuthTokenStore, opts OAuthManagerOptions) *OAuthManager {
	newClient := func(policy ssrfPolicy) *http.Client {
		tr := newPinnedHTTPTransport(policy, oauthHTTPTimeout)
		return &http.Client{
			Transport: tr,
			Timeout:   oauthHTTPTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				// Metadata/token fetches never follow redirects blindly (prevents SSRF & secret leakage).
				return errors.New("mcp oauth: HTTP redirects are not allowed")
			},
		}
	}
	// AllowInsecureHTTP is unconditionally false: non-loopback OAuth endpoints
	// MUST always use HTTPS. Loopback http:// is gated per-server so a remote
	// HTTPS MCP server can never induce loopback SSRF even when opts.AllowLoopbackHTTP is true.
	publicPolicy := ssrfPolicy{
		AllowLoopback:      false,
		AllowPrivateLAN:    false,
		AllowInsecureHTTP:  false,
		InsecureTLS:        opts.InsecureTLS,
		HTTPProxy:          opts.HTTPProxy,
		ActiveControlPorts: opts.ActiveControlPorts,
		LookupIP:           opts.LookupIP,
	}
	loopbackPolicy := publicPolicy
	loopbackPolicy.AllowLoopback = opts.AllowLoopbackHTTP
	privateLANPolicy := publicPolicy
	privateLANPolicy.AllowPrivateLAN = true
	loopbackPrivateLANPolicy := loopbackPolicy
	loopbackPrivateLANPolicy.AllowPrivateLAN = true

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.StateTTL
	if ttl <= 0 {
		ttl = oauthDefaultStateTTL
	}
	mgr := &OAuthManager{
		store:                    store,
		opts:                     opts,
		publicPolicy:             publicPolicy,
		publicClient:             newClient(publicPolicy),
		loopbackPolicy:           loopbackPolicy,
		privateLANPolicy:         privateLANPolicy,
		privateLANClient:         newClient(privateLANPolicy),
		loopbackPrivateLANPolicy: loopbackPrivateLANPolicy,
		nowFn:                    nowFn,
		stateTTL:                 ttl,
		pending:                  make(map[string]*pendingOAuthFlow),
		inFlight:                 make(map[string]*refreshFlight),
	}
	if opts.AllowLoopbackHTTP {
		mgr.loopbackClient = newClient(loopbackPolicy)
		mgr.loopbackPrivateLANClient = newClient(loopbackPrivateLANPolicy)
	} else {
		mgr.loopbackClient = mgr.publicClient
		mgr.loopbackPrivateLANClient = mgr.privateLANClient
	}
	return mgr
}

// policyAndClientFor derives per-server SSRF policy & HTTP client. Loopback
// OAuth endpoints are permitted ONLY when opts.AllowLoopbackHTTP is enabled AND
// the configured MCP server URL itself targets loopback; private-LAN endpoints
// are permitted ONLY when allowPrivateLAN is explicitly enabled on that server.
// Non-loopback endpoints always require HTTPS regardless.
func (m *OAuthManager) policyAndClientFor(serverURL string, allowPrivateLAN bool) (ssrfPolicy, *http.Client) {
	isLoopback := false
	if m.opts.AllowLoopbackHTTP {
		if u, err := url.Parse(strings.TrimSpace(serverURL)); err == nil && u != nil && isLoopbackHost(u.Hostname()) {
			isLoopback = true
		}
	}
	switch {
	case isLoopback && allowPrivateLAN:
		return m.loopbackPrivateLANPolicy, m.loopbackPrivateLANClient
	case isLoopback:
		return m.loopbackPolicy, m.loopbackClient
	case allowPrivateLAN:
		return m.privateLANPolicy, m.privateLANClient
	default:
		return m.publicPolicy, m.publicClient
	}
}

type protectedResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type authServerMetadata struct {
	Issuer                          string   `json:"issuer"`
	AuthorizationEndpoint           string   `json:"authorization_endpoint"`
	TokenEndpoint                   string   `json:"token_endpoint"`
	RegistrationEndpoint            string   `json:"registration_endpoint"`
	RevocationEndpoint              string   `json:"revocation_endpoint"`
	CodeChallengeMethodsSupported   []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethods        []string `json:"token_endpoint_auth_methods_supported"`
	ClientIDMetadataDocSupported    bool     `json:"client_id_metadata_document_supported"`
	ResponseTypesSupported          []string `json:"response_types_supported"`
	GrantTypesSupported             []string `json:"grant_types_supported"`
}

// StartAuth discovers OAuth metadata (RFC 9728 + RFC 8414/OIDC), validates
// RFC 9728 resource match and mandatory PKCE S256, resolves the OAuth client
// (Manual -> CIMD -> DCR), stores the single-use PKCE verifier/state in RAM,
// and returns the browser authorization URL and state token.
func (m *OAuthManager) StartAuth(ctx context.Context, req OAuthStartRequest) (authorizeURL string, state string, err error) {
	if strings.TrimSpace(req.ServerID) == "" {
		return "", "", fmt.Errorf("mcp oauth: serverId is required")
	}
	policy, client := m.policyAndClientFor(req.ServerURL, req.AllowPrivateLAN)
	serverU, err := validateTargetURL(req.ServerURL, policy)
	if err != nil {
		return "", "", fmt.Errorf("mcp oauth: invalid serverUrl: %w", err)
	}
	if strings.TrimSpace(req.RedirectURI) == "" {
		return "", "", fmt.Errorf("mcp oauth: redirectUri is required")
	}
	if err := validateRedirectURI(req.RedirectURI); err != nil {
		return "", "", err
	}

	prm, err := m.discoverProtectedResource(ctx, policy, client, serverU, req.WWWAuthenticate)
	if err != nil {
		return "", "", err
	}
	if !resourceMatchesServerURL(prm.Resource, serverU) {
		return "", "", fmt.Errorf("mcp oauth: protected resource %q does not match MCP server URL %q", prm.Resource, req.ServerURL)
	}
	if len(prm.AuthorizationServers) == 0 || strings.TrimSpace(prm.AuthorizationServers[0]) == "" {
		return "", "", fmt.Errorf("mcp oauth: protected resource metadata lists no authorization_servers")
	}
	issuerURL := strings.TrimSpace(prm.AuthorizationServers[0])

	asm, err := m.discoverAuthServer(ctx, policy, client, issuerURL)
	if err != nil {
		return "", "", err
	}
	if !supportsPKCES256(asm.CodeChallengeMethodsSupported) {
		return "", "", fmt.Errorf("mcp oauth: authorization server %q does not advertise mandatory PKCE S256 support", issuerURL)
	}
	if _, err := validateTargetURL(asm.AuthorizationEndpoint, policy); err != nil {
		return "", "", fmt.Errorf("mcp oauth: invalid authorization_endpoint: %w", err)
	}
	if _, err := validateTargetURL(asm.TokenEndpoint, policy); err != nil {
		return "", "", fmt.Errorf("mcp oauth: invalid token_endpoint: %w", err)
	}
	if asm.RevocationEndpoint != "" {
		if _, err := validateTargetURL(asm.RevocationEndpoint, policy); err != nil {
			asm.RevocationEndpoint = ""
		}
	}

	clientID, clientSecret, regMethod, authMethod, err := m.resolveClient(ctx, policy, client, req, issuerURL, asm)
	if err != nil {
		return "", "", err
	}

	verifier, err := randomBase64URL(32)
	if err != nil {
		return "", "", fmt.Errorf("mcp oauth: generate PKCE verifier: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	state, err = randomBase64URL(24)
	if err != nil {
		return "", "", fmt.Errorf("mcp oauth: generate state: %w", err)
	}

	_, wwwScope := ParseWWWAuthenticate(req.WWWAuthenticate)
	scope := combineScopes(wwwScope, req.ExtraScopes, prm.ScopesSupported)

	authU, err := url.Parse(asm.AuthorizationEndpoint)
	if err != nil {
		return "", "", err
	}
	q := authU.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", req.RedirectURI)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("resource", prm.Resource) // RFC 8707
	if scope != "" {
		q.Set("scope", scope)
	}
	authU.RawQuery = q.Encode()

	now := m.nowFn()
	flow := &pendingOAuthFlow{
		serverID:                 req.ServerID,
		serverURL:                req.ServerURL,
		issuer:                   issuerURL,
		resource:                 prm.Resource,
		redirectURI:              req.RedirectURI,
		clientID:                 clientID,
		clientSecret:             clientSecret,
		clientRegistrationMethod: regMethod,
		authorizationEndpoint:    asm.AuthorizationEndpoint,
		tokenEndpoint:            asm.TokenEndpoint,
		revocationEndpoint:       asm.RevocationEndpoint,
		tokenEndpointAuthMethod:  authMethod,
		codeVerifier:             verifier,
		scope:                    scope,
		allowPrivateLAN:          req.AllowPrivateLAN,
		expiresAt:                now.Add(m.stateTTL),
	}

	m.mu.Lock()
	m.pruneExpiredLocked(now)
	if len(m.pending) >= oauthMaxPendingFlows {
		m.mu.Unlock()
		return "", "", fmt.Errorf("mcp oauth: too many pending authorization flows")
	}
	m.pending[state] = flow
	m.mu.Unlock()

	return authU.String(), state, nil
}

// CompleteAuth validates and consumes the single-use state token, exchanges the
// authorization code + PKCE verifier directly with token_endpoint, and persists
// the resulting tokens in OAuthTokenStore (0600).
func (m *OAuthManager) CompleteAuth(ctx context.Context, serverID, state, code string) error {
	if strings.TrimSpace(serverID) == "" || strings.TrimSpace(state) == "" || strings.TrimSpace(code) == "" {
		return fmt.Errorf("mcp oauth: serverId, state, and code are required")
	}

	now := m.nowFn()
	flow, ok := m.takePendingFlow(state, now)
	if !ok {
		return fmt.Errorf("mcp oauth: invalid or expired OAuth state")
	}
	if flow.serverID != serverID {
		return fmt.Errorf("mcp oauth: state does not belong to server %q", serverID)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", flow.redirectURI)
	form.Set("code_verifier", flow.codeVerifier)
	form.Set("resource", flow.resource) // RFC 8707

	policy, client := m.policyAndClientFor(flow.serverURL, flow.allowPrivateLAN)
	tokResp, err := m.exchangeToken(ctx, policy, client, flow.tokenEndpoint, flow.clientID, flow.clientSecret, flow.tokenEndpointAuthMethod, form)
	if err != nil {
		return err
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return fmt.Errorf("mcp oauth: token endpoint returned empty access_token")
	}

	var expiresAt int64
	if tokResp.ExpiresIn > 0 {
		expiresAt = m.nowFn().Add(time.Duration(tokResp.ExpiresIn) * time.Second).UnixMilli()
	}
	tokenType := tokResp.TokenType
	if tokenType == "" {
		tokenType = "Bearer"
	}
	scope := tokResp.Scope
	if scope == "" {
		scope = flow.scope
	}

	rec := OAuthTokenRecord{
		ServerID:                 flow.serverID,
		ServerURL:                flow.serverURL,
		Issuer:                   flow.issuer,
		Resource:                 flow.resource,
		ClientID:                 flow.clientID,
		ClientSecret:             flow.clientSecret,
		ClientRegistrationMethod: flow.clientRegistrationMethod,
		AuthorizationEndpoint:    flow.authorizationEndpoint,
		TokenEndpoint:            flow.tokenEndpoint,
		RevocationEndpoint:       flow.revocationEndpoint,
		TokenEndpointAuthMethod:  flow.tokenEndpointAuthMethod,
		AccessToken:              tokResp.AccessToken,
		RefreshToken:             tokResp.RefreshToken,
		TokenType:                tokenType,
		Scope:                    scope,
		ExpiresAt:                expiresAt,
		AllowPrivateLAN:          flow.allowPrivateLAN,
	}
	if m.store != nil {
		if err := m.store.Set(rec); err != nil {
			return fmt.Errorf("mcp oauth: persist token: %w", err)
		}
	}
	return nil
}

// ValidToken returns a valid Bearer access token for serverID, proactively
// refreshing when within 60 seconds of expiry.
func (m *OAuthManager) ValidToken(ctx context.Context, serverID string) (string, error) {
	if m.store == nil {
		return "", ErrUnauthorized
	}
	rec, ok := m.store.Get(serverID)
	if !ok || strings.TrimSpace(rec.AccessToken) == "" {
		return "", ErrUnauthorized
	}
	if rec.ExpiresAt > 0 {
		nowMs := m.nowFn().UnixMilli()
		if nowMs >= rec.ExpiresAt-int64(oauthRefreshSkew/time.Millisecond) {
			return m.RefreshToken(ctx, serverID)
		}
	}
	return rec.AccessToken, nil
}

// RefreshToken performs a single-flight OAuth refresh_token exchange for
// serverID (including RFC 8707 resource). On fatal refresh failure, deletes the
// stale token from OAuthTokenStore and returns ErrUnauthorized.
func (m *OAuthManager) RefreshToken(ctx context.Context, serverID string) (string, error) {
	if m.store == nil {
		return "", ErrUnauthorized
	}

	// Single-flight per serverID so concurrent 401s never race rotating refresh tokens.
	m.refMu.Lock()
	if f, ok := m.inFlight[serverID]; ok {
		m.refMu.Unlock()
		select {
		case <-f.done:
			return f.token, f.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f := &refreshFlight{done: make(chan struct{})}
	m.inFlight[serverID] = f
	m.refMu.Unlock()

	tok, err := m.doRefresh(ctx, serverID)
	f.token, f.err = tok, err
	close(f.done)

	m.refMu.Lock()
	delete(m.inFlight, serverID)
	m.refMu.Unlock()

	return tok, err
}

func (m *OAuthManager) doRefresh(ctx context.Context, serverID string) (string, error) {
	rec, ok := m.store.Get(serverID)
	if !ok || strings.TrimSpace(rec.RefreshToken) == "" || strings.TrimSpace(rec.TokenEndpoint) == "" {
		_ = m.store.Delete(serverID)
		return "", ErrUnauthorized
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", rec.RefreshToken)
	if rec.Resource != "" {
		form.Set("resource", rec.Resource) // RFC 8707
	}

	policy, client := m.policyAndClientFor(rec.ServerURL, rec.AllowPrivateLAN)
	tokResp, err := m.exchangeToken(ctx, policy, client, rec.TokenEndpoint, rec.ClientID, rec.ClientSecret, rec.TokenEndpointAuthMethod, form)
	if err != nil {
		var oauthErr *oauthEndpointError
		if errors.As(err, &oauthErr) && (oauthErr.StatusCode == http.StatusBadRequest || oauthErr.StatusCode == http.StatusUnauthorized) {
			_ = m.store.Delete(serverID)
			return "", fmt.Errorf("%w: %s", ErrUnauthorized, oauthErr.Error())
		}
		return "", err
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		_ = m.store.Delete(serverID)
		return "", ErrUnauthorized
	}

	rec.AccessToken = tokResp.AccessToken
	if tokResp.RefreshToken != "" {
		rec.RefreshToken = tokResp.RefreshToken
	}
	if tokResp.Scope != "" {
		rec.Scope = tokResp.Scope
	}
	if tokResp.ExpiresIn > 0 {
		rec.ExpiresAt = m.nowFn().Add(time.Duration(tokResp.ExpiresIn) * time.Second).UnixMilli()
	} else {
		rec.ExpiresAt = 0
	}
	if err := m.store.Set(rec); err != nil {
		return "", fmt.Errorf("mcp oauth: persist refreshed token: %w", err)
	}
	return rec.AccessToken, nil
}

// SignOut performs best-effort RFC 7009 token revocation (when a revocation
// endpoint was advertised) and removes the server's tokens from OAuthTokenStore.
func (m *OAuthManager) SignOut(ctx context.Context, serverID string) error {
	if m.store == nil {
		return nil
	}
	rec, ok := m.store.Get(serverID)
	if !ok {
		return nil
	}
	if rec.RevocationEndpoint != "" && (rec.RefreshToken != "" || rec.AccessToken != "") {
		revCtx := ctx
		if revCtx == nil {
			revCtx = context.Background()
		}
		revCtx, cancel := context.WithTimeout(revCtx, 5*time.Second)
		m.revokeBestEffort(revCtx, rec)
		cancel()
	}
	return m.store.Delete(serverID)
}

func (m *OAuthManager) revokeBestEffort(ctx context.Context, rec OAuthTokenRecord) {
	policy, client := m.policyAndClientFor(rec.ServerURL, rec.AllowPrivateLAN)
	if _, err := validateTargetURL(rec.RevocationEndpoint, policy); err != nil {
		return
	}
	form := url.Values{}
	if rec.RefreshToken != "" {
		form.Set("token", rec.RefreshToken)
		form.Set("token_type_hint", "refresh_token")
	} else {
		form.Set("token", rec.AccessToken)
		form.Set("token_type_hint", "access_token")
	}
	req, err := m.buildClientAuthFormRequest(ctx, rec.RevocationEndpoint, rec.ClientID, rec.ClientSecret, rec.TokenEndpointAuthMethod, form)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (m *OAuthManager) discoverProtectedResource(ctx context.Context, policy ssrfPolicy, client *http.Client, serverU *url.URL, wwwAuth string) (protectedResourceMetadata, error) {
	var candidates []string
	if metaURL, _ := ParseWWWAuthenticate(wwwAuth); metaURL != "" {
		candidates = append(candidates, metaURL)
	}
	origin := serverU.Scheme + "://" + serverU.Host
	cleanPath := strings.TrimRight(serverU.Path, "/")
	if cleanPath != "" && cleanPath != "/" {
		candidates = append(candidates, origin+"/.well-known/oauth-protected-resource"+cleanPath)
	}
	candidates = append(candidates, origin+"/.well-known/oauth-protected-resource")

	var lastErr error
	for _, cand := range candidates {
		if _, err := validateTargetURL(cand, policy); err != nil {
			lastErr = err
			continue
		}
		var prm protectedResourceMetadata
		if err := m.getBoundedJSON(ctx, client, cand, &prm); err != nil {
			lastErr = err
			continue
		}
		if prm.Resource == "" {
			lastErr = fmt.Errorf("mcp oauth: %s missing resource field", cand)
			continue
		}
		return prm, nil
	}
	if lastErr != nil {
		return protectedResourceMetadata{}, fmt.Errorf("mcp oauth: protected resource discovery failed: %w", lastErr)
	}
	return protectedResourceMetadata{}, fmt.Errorf("mcp oauth: protected resource metadata unavailable")
}

func (m *OAuthManager) discoverAuthServer(ctx context.Context, policy ssrfPolicy, client *http.Client, issuer string) (authServerMetadata, error) {
	issU, err := validateTargetURL(issuer, policy)
	if err != nil {
		return authServerMetadata{}, fmt.Errorf("mcp oauth: invalid authorization server issuer %q: %w", issuer, err)
	}
	origin := issU.Scheme + "://" + issU.Host
	pathPart := strings.TrimRight(issU.Path, "/")

	var candidates []string
	if pathPart != "" && pathPart != "/" {
		candidates = append(candidates,
			origin+"/.well-known/oauth-authorization-server"+pathPart,
			origin+"/.well-known/openid-configuration"+pathPart,
			origin+pathPart+"/.well-known/openid-configuration",
		)
	} else {
		candidates = append(candidates,
			origin+"/.well-known/oauth-authorization-server",
			origin+"/.well-known/openid-configuration",
		)
	}

	var lastErr error
	for _, cand := range candidates {
		var asm authServerMetadata
		if err := m.getBoundedJSON(ctx, client, cand, &asm); err != nil {
			lastErr = err
			continue
		}
		if asm.AuthorizationEndpoint == "" || asm.TokenEndpoint == "" {
			lastErr = fmt.Errorf("mcp oauth: %s missing authorization_endpoint or token_endpoint", cand)
			continue
		}
		// RFC 8414 §3.3: issuer MUST be present and match the expected issuer identifier.
		if strings.TrimSpace(asm.Issuer) == "" ||
			strings.TrimRight(strings.TrimSpace(asm.Issuer), "/") != strings.TrimRight(strings.TrimSpace(issuer), "/") {
			return authServerMetadata{}, fmt.Errorf("mcp oauth: authorization server metadata issuer %q does not match expected %q", asm.Issuer, issuer)
		}
		return asm, nil
	}
	if lastErr != nil {
		return authServerMetadata{}, fmt.Errorf("mcp oauth: authorization server discovery failed: %w", lastErr)
	}
	return authServerMetadata{}, fmt.Errorf("mcp oauth: authorization server metadata unavailable")
}

func (m *OAuthManager) resolveClient(ctx context.Context, policy ssrfPolicy, client *http.Client, req OAuthStartRequest, issuer string, asm authServerMetadata) (clientID, clientSecret, regMethod, authMethod string, err error) {
	// 1. Manual credentials.
	if cid := strings.TrimSpace(req.ManualClientID); cid != "" {
		csec := strings.TrimSpace(req.ManualClientSecret)
		return cid, csec, "manual", chooseTokenAuthMethod(csec != "", asm.TokenEndpointAuthMethods), nil
	}

	// 2. CIMD (only when server supports it AND clientMetadataURL is a public non-loopback HTTPS URL).
	if asm.ClientIDMetadataDocSupported && isPublicHTTPSURL(req.ClientMetadataURL) {
		return strings.TrimSpace(req.ClientMetadataURL), "", "cimd", "none", nil
	}

	// 3. DCR (RFC 7591).
	if strings.TrimSpace(asm.RegistrationEndpoint) != "" {
		// Reuse existing DCR registration for the same (serverID, issuer) when available.
		if m.store != nil {
			if existing, ok := m.store.Get(req.ServerID); ok &&
				existing.ClientRegistrationMethod == "dcr" &&
				existing.Issuer == issuer &&
				existing.ClientID != "" {
				am := existing.TokenEndpointAuthMethod
				if am == "" {
					am = chooseTokenAuthMethod(existing.ClientSecret != "", asm.TokenEndpointAuthMethods)
				}
				return existing.ClientID, existing.ClientSecret, "dcr", am, nil
			}
		}
		return m.registerDynamicClient(ctx, policy, client, asm.RegistrationEndpoint, req.RedirectURI, asm.TokenEndpointAuthMethods)
	}

	return "", "", "", "", fmt.Errorf("mcp oauth: server does not support CIMD or Dynamic Client Registration; configure oauth.clientId manually")
}

func (m *OAuthManager) registerDynamicClient(ctx context.Context, policy ssrfPolicy, client *http.Client, regEndpoint, redirectURI string, supportedMethods []string) (clientID, clientSecret, regMethod, authMethod string, err error) {
	if _, err := validateTargetURL(regEndpoint, policy); err != nil {
		return "", "", "", "", fmt.Errorf("mcp oauth: invalid registration_endpoint: %w", err)
	}
	body, err := json.Marshal(map[string]any{
		"client_name":                "Indirect Code",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	if err != nil {
		return "", "", "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, regEndpoint, bytes.NewReader(body))
	if err != nil {
		return "", "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", "", "", "", fmt.Errorf("mcp oauth: DCR request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, oauthMetadataMaxBytes)
	if err != nil {
		return "", "", "", "", fmt.Errorf("mcp oauth: DCR read failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", "", "", "", fmt.Errorf("mcp oauth: DCR failed with HTTP %d", resp.StatusCode)
	}
	var regResp struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(raw, &regResp); err != nil {
		return "", "", "", "", fmt.Errorf("mcp oauth: DCR response parse failed: %w", err)
	}
	if strings.TrimSpace(regResp.ClientID) == "" {
		return "", "", "", "", fmt.Errorf("mcp oauth: DCR response missing client_id")
	}
	am := regResp.TokenEndpointAuthMethod
	if am == "" {
		am = chooseTokenAuthMethod(regResp.ClientSecret != "", supportedMethods)
	}
	return regResp.ClientID, regResp.ClientSecret, "dcr", am, nil
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	ErrorCode    string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

type oauthEndpointError struct {
	StatusCode int
	Code       string
	Desc       string
}

func (e *oauthEndpointError) Error() string {
	if e.Code != "" && e.Desc != "" {
		return fmt.Sprintf("oauth error %s: %s (HTTP %d)", e.Code, e.Desc, e.StatusCode)
	}
	if e.Code != "" {
		return fmt.Sprintf("oauth error %s (HTTP %d)", e.Code, e.StatusCode)
	}
	return fmt.Sprintf("oauth endpoint HTTP %d", e.StatusCode)
}

func (m *OAuthManager) exchangeToken(ctx context.Context, policy ssrfPolicy, client *http.Client, tokenEndpoint, clientID, clientSecret, authMethod string, form url.Values) (oauthTokenResponse, error) {
	if _, err := validateTargetURL(tokenEndpoint, policy); err != nil {
		return oauthTokenResponse{}, fmt.Errorf("mcp oauth: invalid token_endpoint: %w", err)
	}
	req, err := m.buildClientAuthFormRequest(ctx, tokenEndpoint, clientID, clientSecret, authMethod, form)
	if err != nil {
		return oauthTokenResponse{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return oauthTokenResponse{}, fmt.Errorf("mcp oauth: token request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, oauthMetadataMaxBytes)
	if err != nil {
		return oauthTokenResponse{}, fmt.Errorf("mcp oauth: token response read failed: %w", err)
	}
	var out oauthTokenResponse
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.ErrorCode != "" {
		return oauthTokenResponse{}, &oauthEndpointError{
			StatusCode: resp.StatusCode,
			Code:       out.ErrorCode,
			Desc:       out.ErrorDesc,
		}
	}
	return out, nil
}

func (m *OAuthManager) buildClientAuthFormRequest(ctx context.Context, endpoint, clientID, clientSecret, authMethod string, form url.Values) (*http.Request, error) {
	cloned := url.Values{}
	for k, vals := range form {
		cloned[k] = append([]string(nil), vals...)
	}
	useBasic := false
	if clientSecret != "" {
		if authMethod == "client_secret_post" {
			cloned.Set("client_id", clientID)
			cloned.Set("client_secret", clientSecret)
		} else {
			useBasic = true
		}
	} else if clientID != "" {
		cloned.Set("client_id", clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(cloned.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if useBasic {
		encID := url.QueryEscape(clientID)
		encSec := url.QueryEscape(clientSecret)
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(encID+":"+encSec)))
	}
	return req, nil
}

func (m *OAuthManager) getBoundedJSON(ctx context.Context, client *http.Client, target string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, target)
	}
	raw, err := readBoundedBody(resp.Body, oauthMetadataMaxBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (m *OAuthManager) takePendingFlow(state string, now time.Time) (*pendingOAuthFlow, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)

	var matchedKey string
	var matchedFlow *pendingOAuthFlow
	stateBytes := []byte(state)
	for k, f := range m.pending {
		if len(k) == len(stateBytes) && subtle.ConstantTimeCompare([]byte(k), stateBytes) == 1 {
			matchedKey = k
			matchedFlow = f
		}
	}
	if matchedFlow == nil {
		return nil, false
	}
	delete(m.pending, matchedKey)
	if !now.Before(matchedFlow.expiresAt) {
		return nil, false
	}
	return matchedFlow, true
}

func (m *OAuthManager) pruneExpiredLocked(now time.Time) {
	for k, f := range m.pending {
		if !now.Before(f.expiresAt) {
			delete(m.pending, k)
		}
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d byte limit", limit)
	}
	return data, nil
}

func randomBase64URL(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func supportsPKCES256(methods []string) bool {
	for _, m := range methods {
		if m == "S256" {
			return true
		}
	}
	return false
}

func chooseTokenAuthMethod(hasSecret bool, supported []string) string {
	if !hasSecret {
		return "none"
	}
	if len(supported) == 0 {
		return "client_secret_basic"
	}
	for _, m := range supported {
		if m == "client_secret_basic" {
			return "client_secret_basic"
		}
	}
	for _, m := range supported {
		if m == "client_secret_post" {
			return "client_secret_post"
		}
	}
	return "client_secret_basic"
}

func combineScopes(wwwScope string, extra, supported []string) string {
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		for _, part := range strings.Fields(raw) {
			if !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	add(wwwScope)
	for _, s := range extra {
		add(s)
	}
	if len(out) == 0 && len(supported) > 0 {
		for _, s := range supported {
			add(s)
		}
	}
	return strings.Join(out, " ")
}

// resourceMatchesServerURL validates RFC 9728 protected resource ownership:
// same scheme + host + effective port, no userinfo/fragment, matching query
// (if present on resource), and cleaned resource path equal to or a
// segment-boundary prefix of the cleaned server path.
func resourceMatchesServerURL(resource string, serverU *url.URL) bool {
	if strings.TrimSpace(resource) == "" || serverU == nil {
		return false
	}
	resU, err := url.Parse(strings.TrimSpace(resource))
	if err != nil || resU.Host == "" || resU.User != nil || resU.Fragment != "" {
		return false
	}
	if !sameOrigin(resU, serverU) {
		return false
	}
	if resU.RawQuery != "" && resU.RawQuery != serverU.RawQuery {
		return false
	}
	resPath := cleanURLPath(resU.Path)
	srvPath := cleanURLPath(serverU.Path)
	if resPath == "/" || resPath == srvPath {
		return true
	}
	return strings.HasPrefix(srvPath, resPath+"/")
}

func cleanURLPath(p string) string {
	if p == "" {
		return "/"
	}
	return path.Clean("/" + p)
}

func validateRedirectURI(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("mcp oauth: invalid redirectUri %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" && isLoopbackHost(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("mcp oauth: redirectUri %q must use https:// (or http:// on loopback)", raw)
}
