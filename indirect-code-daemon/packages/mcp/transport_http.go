package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const maxSSELineBytes = MaxRPCFrameBytes + 64*1024

// HTTPConfig configures a Streamable HTTP (MCP 2025-03-26) transport.
type HTTPConfig struct {
	ServerID           string
	URL                string
	Headers            map[string]string
	AllowLoopback      bool
	AllowPrivateLAN    bool
	AllowInsecureHTTP  bool
	InsecureTLS        bool
	HTTPProxy          string
	ActiveControlPorts func() map[int]struct{}
	TokenProvider      func(ctx context.Context) (string, error)
	RefreshToken       func(ctx context.Context) (string, error)
	OnUnauthorized     func(wwwAuth string)
	Redact             func(string) string
	TimeoutSeconds     int

	// LookupIP optionally overrides DNS resolution (used in SSRF tests).
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

// UnauthorizedError represents an HTTP 401 authentication challenge from a
// remote Streamable HTTP MCP server.
type UnauthorizedError struct {
	StatusCode          int
	WWWAuthenticate     string
	ResourceMetadataURL string
	Scope               string
	Detail              string
}

func (e *UnauthorizedError) Error() string {
	if e == nil {
		return ErrUnauthorized.Error()
	}
	if e.Detail != "" {
		return fmt.Sprintf("mcp http 401 unauthorized: %s", e.Detail)
	}
	return ErrUnauthorized.Error()
}

func (e *UnauthorizedError) Unwrap() error { return ErrUnauthorized }

// ValidateTransportConfig rejects legacy HTTP+SSE configuration keys (sseUrl,
// httpUrl, type="sse") with actionable Streamable HTTP guidance.
func ValidateTransportConfig(transportType, sseURL, httpURL string) error {
	if strings.EqualFold(strings.TrimSpace(transportType), "sse") ||
		strings.TrimSpace(sseURL) != "" ||
		strings.TrimSpace(httpURL) != "" {
		return ErrLegacySSEUnsupported
	}
	return nil
}

// HTTPTransport implements the MCP 2025-03-26 Streamable HTTP transport.
type HTTPTransport struct {
	cfg HTTPConfig

	mu          sync.Mutex
	httpClient  *http.Client
	transport   *http.Transport
	onMessage   MessageHandler
	sessionID   string
	lastEventID string
	started     bool
	closed      bool

	sseOnce   sync.Once
	sseCancel context.CancelFunc
	sseWG     sync.WaitGroup
}

// NewHTTPTransport constructs a Streamable HTTP transport.
func NewHTTPTransport(cfg HTTPConfig) *HTTPTransport {
	return &HTTPTransport{cfg: cfg}
}

// SessionID returns the current Mcp-Session-Id assigned by the server.
func (t *HTTPTransport) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

// Start validates the endpoint URL/SSRF policy and prepares the pinned HTTP client.
func (t *HTTPTransport) Start(_ context.Context, onMessage MessageHandler) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrClosed
	}
	policy := t.ssrfPolicy()
	if _, err := validateTargetURL(t.cfg.URL, policy); err != nil {
		return err
	}
	stripHeaders := make(map[string]bool, len(t.cfg.Headers))
	for k := range t.cfg.Headers {
		if canonical := http.CanonicalHeaderKey(strings.TrimSpace(k)); canonical != "" {
			stripHeaders[canonical] = true
		}
	}
	tr := newPinnedHTTPTransport(policy, 30*time.Second)
	t.transport = tr
	t.httpClient = &http.Client{
		Transport:     tr,
		Timeout:       0, // per-request context controls timeout
		CheckRedirect: makeCheckRedirect(policy, stripHeaders),
	}
	t.onMessage = onMessage
	t.started = true
	return nil
}

func (t *HTTPTransport) ssrfPolicy() ssrfPolicy {
	return ssrfPolicy{
		AllowLoopback:      t.cfg.AllowLoopback,
		AllowPrivateLAN:    t.cfg.AllowPrivateLAN,
		AllowInsecureHTTP:  t.cfg.AllowInsecureHTTP,
		InsecureTLS:        t.cfg.InsecureTLS,
		HTTPProxy:          t.cfg.HTTPProxy,
		ActiveControlPorts: t.cfg.ActiveControlPorts,
		LookupIP:           t.cfg.LookupIP,
	}
}

// Send POSTs a JSON-RPC request frame and processes either an application/json
// response or a text/event-stream SSE response.
func (t *HTTPTransport) Send(ctx context.Context, _ uint64, method string, payload []byte) error {
	return t.doPost(ctx, method, payload, true, "")
}

// Notify POSTs a JSON-RPC notification or client response frame.
func (t *HTTPTransport) Notify(ctx context.Context, method string, payload []byte) error {
	return t.doPost(ctx, method, payload, true, "")
}

func (t *HTTPTransport) doPost(ctx context.Context, method string, payload []byte, allowRefresh bool, tokenOverride string) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrClosed
	}
	if !t.started || t.httpClient == nil {
		t.mu.Unlock()
		return fmt.Errorf("mcp http: transport not started")
	}
	client := t.httpClient
	onMsg := t.onMessage
	sentSessionID := t.sessionID
	t.mu.Unlock()

	if method == "initialize" {
		sentSessionID = ""
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("mcp http build request: %w", err)
	}
	if err := t.applyHeaders(ctx, req, sentSessionID, tokenOverride, true); err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("mcp http %s: %w", method, err)
	}
	closedBody := false
	closeBody := func() {
		if closedBody {
			return
		}
		closedBody = true
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}
	defer closeBody()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		wwwAuth := resp.Header.Get("WWW-Authenticate")
		if allowRefresh && t.cfg.RefreshToken != nil {
			closeBody()
			if newTok, rerr := t.cfg.RefreshToken(ctx); rerr == nil && newTok != "" {
				return t.doPost(ctx, method, payload, false, newTok)
			}
		}
		if t.cfg.OnUnauthorized != nil {
			t.cfg.OnUnauthorized(wwwAuth)
		}
		resMeta, scope := ParseWWWAuthenticate(wwwAuth)
		detail := t.redactText(readErrorSnippet(resp.Body))
		return &UnauthorizedError{
			StatusCode:          http.StatusUnauthorized,
			WWWAuthenticate:     wwwAuth,
			ResourceMetadataURL: resMeta,
			Scope:               scope,
			Detail:              detail,
		}

	case http.StatusMethodNotAllowed:
		if method == "initialize" {
			return ErrLegacySSEUnsupported
		}
		return fmt.Errorf("mcp http %s: HTTP 405 Method Not Allowed", method)

	case http.StatusNotFound:
		if method == "initialize" {
			return ErrLegacySSEUnsupported
		}
		if sentSessionID != "" {
			t.mu.Lock()
			if t.sessionID == sentSessionID {
				t.sessionID = ""
			}
			t.mu.Unlock()
			return ErrSessionExpired
		}
		snippet := t.redactText(readErrorSnippet(resp.Body))
		return fmt.Errorf("mcp http %s: HTTP 404 %s", method, snippet)

	case http.StatusAccepted, http.StatusNoContent:
		t.captureSessionID(resp.Header.Get("Mcp-Session-Id"))
		return nil

	case http.StatusOK:
		t.captureSessionID(resp.Header.Get("Mcp-Session-Id"))
		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = strings.TrimSpace(ct[:i])
		}
		switch {
		case ct == "text/event-stream":
			return t.consumeSSE(ctx, resp.Body, method == "initialize", onMsg)
		case ct == "application/json" || strings.HasSuffix(ct, "+json") || ct == "":
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, MaxRPCFrameBytes+1))
			if rerr != nil {
				return fmt.Errorf("mcp http read response: %w", rerr)
			}
			if len(body) > MaxRPCFrameBytes {
				return fmt.Errorf("mcp http response exceeds %d bytes", MaxRPCFrameBytes)
			}
			if len(bytes.TrimSpace(body)) > 0 && onMsg != nil {
				onMsg(body)
			}
			return nil
		default:
			snippet := t.redactText(readErrorSnippet(resp.Body))
			return fmt.Errorf("mcp http %s: unexpected content-type %q (%s)", method, ct, snippet)
		}

	default:
		snippet := t.redactText(readErrorSnippet(resp.Body))
		if snippet != "" {
			return fmt.Errorf("mcp http %s: HTTP %d: %s", method, resp.StatusCode, snippet)
		}
		return fmt.Errorf("mcp http %s: HTTP %d", method, resp.StatusCode)
	}
}

func (t *HTTPTransport) applyHeaders(ctx context.Context, req *http.Request, sessionID, tokenOverride string, isPost bool) error {
	for k, v := range t.cfg.Headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		lower := strings.ToLower(key)
		if lower == "host" || lower == "content-length" || lower == "transfer-encoding" {
			continue
		}
		req.Header.Set(key, v)
	}
	if isPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	} else {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	tok := tokenOverride
	if tok == "" && t.cfg.TokenProvider != nil {
		var err error
		tok, err = t.cfg.TokenProvider(ctx)
		if err != nil && !errors.Is(err, ErrUnauthorized) {
			return err
		}
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return nil
}

func (t *HTTPTransport) captureSessionID(sid string) {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return
	}
	t.mu.Lock()
	t.sessionID = sid
	t.mu.Unlock()
}

func (t *HTTPTransport) consumeSSE(ctx context.Context, r io.Reader, isInitialize bool, onMsg MessageHandler) error {
	return t.consumeSSEWithLimits(ctx, r, isInitialize, onMsg, maxSSELineBytes, MaxRPCFrameBytes)
}

func (t *HTTPTransport) consumeSSEWithLimits(ctx context.Context, r io.Reader, isInitialize bool, onMsg MessageHandler, maxLineBytes, maxEventBytes int) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var (
		evName string
		evID   string
		data   strings.Builder
	)
	flush := func() error {
		if data.Len() == 0 && evName == "" {
			evID = ""
			return nil
		}
		payload := data.String()
		name := evName
		id := evID
		data.Reset()
		evName = ""
		evID = ""

		if id != "" {
			t.mu.Lock()
			t.lastEventID = id
			t.mu.Unlock()
		}
		if isInitialize && name == "endpoint" {
			return ErrLegacySSEUnsupported
		}
		if payload != "" && (name == "" || name == "message") && onMsg != nil {
			onMsg([]byte(payload))
		}
		return nil
	}

	for {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		line, eof, hasLine, err := readBoundedSSELine(br, maxLineBytes)
		if err != nil {
			return err
		}
		if hasLine {
			if line == "" {
				if err := flush(); err != nil {
					return err
				}
			} else if !strings.HasPrefix(line, ":") {
				field, val, ok := strings.Cut(line, ":")
				if !ok {
					field = line
					val = ""
				}
				val = strings.TrimPrefix(val, " ")
				switch field {
				case "event":
					evName = val
				case "id":
					if !strings.ContainsRune(val, 0) {
						evID = val
					}
				case "data":
					extra := len(val)
					if data.Len() > 0 {
						extra++
					}
					if data.Len()+extra > maxEventBytes {
						return fmt.Errorf("mcp http SSE event exceeds %d bytes", maxEventBytes)
					}
					if data.Len() > 0 {
						data.WriteByte('\n')
					}
					data.WriteString(val)
				}
			}
		}
		if eof {
			return flush()
		}
	}
}

// readBoundedSSELine reads one newline-delimited SSE line (supporting lines > 64 KiB
// up to maxBytes) without allowing an adversarial remote stream with no '\n' to
// allocate unbounded memory.
func readBoundedSSELine(br *bufio.Reader, maxBytes int) (line string, eof bool, hasLine bool, err error) {
	var buf []byte
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				return "", false, false, fmt.Errorf("mcp http SSE line exceeds %d bytes", maxBytes)
			}
			if buf == nil && rerr != bufio.ErrBufferFull {
				trimmed := bytes.TrimSuffix(frag, []byte{'\n'})
				trimmed = bytes.TrimSuffix(trimmed, []byte{'\r'})
				if rerr == io.EOF {
					return string(trimmed), true, true, nil
				}
				return string(trimmed), false, true, rerr
			}
			buf = append(buf, frag...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr == io.EOF {
			if len(buf) == 0 {
				return "", true, false, nil
			}
			trimmed := bytes.TrimSuffix(buf, []byte{'\n'})
			trimmed = bytes.TrimSuffix(trimmed, []byte{'\r'})
			return string(trimmed), true, true, nil
		}
		if rerr != nil {
			return "", false, false, rerr
		}
		trimmed := bytes.TrimSuffix(buf, []byte{'\n'})
		trimmed = bytes.TrimSuffix(trimmed, []byte{'\r'})
		return string(trimmed), false, true, nil
	}
}

// StartPassiveSSE opens an optional background GET SSE listener for unsolicited
// server notifications (such as notifications/tools/list_changed). If the server
// replies 405 Method Not Allowed, passive SSE is silently disabled.
func (t *HTTPTransport) StartPassiveSSE() {
	t.sseOnce.Do(func() {
		t.mu.Lock()
		if t.closed || !t.started {
			t.mu.Unlock()
			return
		}
		sseCtx, cancel := context.WithCancel(context.Background())
		t.sseCancel = cancel
		t.sseWG.Add(1)
		t.mu.Unlock()

		go t.passiveSSELoop(sseCtx)
	})
}

func (t *HTTPTransport) passiveSSELoop(ctx context.Context) {
	defer t.sseWG.Done()
	backoff := time.Second
	const maxRetries = 5
	failures := 0

	for {
		if ctx.Err() != nil {
			return
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return
		}
		client := t.httpClient
		sid := t.sessionID
		lastID := t.lastEventID
		onMsg := t.onMessage
		t.mu.Unlock()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.cfg.URL, nil)
		if err != nil {
			return
		}
		if err := t.applyHeaders(ctx, req, sid, "", false); err != nil {
			return
		}
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			if failures > maxRetries {
				return
			}
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}

		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = strings.TrimSpace(ct[:i])
		}
		if resp.StatusCode == http.StatusMethodNotAllowed ||
			resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusNotImplemented ||
			resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode != http.StatusOK ||
			ct != "text/event-stream" {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return
		}

		failures = 0
		backoff = time.Second
		_ = t.consumeSSE(ctx, resp.Body, false, onMsg)
		_ = resp.Body.Close()

		if ctx.Err() != nil {
			return
		}
		failures++
		if failures > maxRetries {
			return
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 15*time.Second)
	}
}

// Close cancels the passive GET SSE listener and sends a best-effort DELETE
// request when an Mcp-Session-Id is active.
func (t *HTTPTransport) Close(ctx context.Context) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	cancel := t.sseCancel
	sid := t.sessionID
	client := t.httpClient
	tr := t.transport
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	t.sseWG.Wait()

	if sid != "" && client != nil {
		delCtx := ctx
		if delCtx == nil {
			delCtx = context.Background()
		}
		delCtx, delCancel := context.WithTimeout(delCtx, 3*time.Second)
		if req, err := http.NewRequestWithContext(delCtx, http.MethodDelete, t.cfg.URL, nil); err == nil {
			if t.applyHeaders(delCtx, req, sid, "", false) == nil {
				if resp, derr := client.Do(req); derr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
				}
			}
		}
		delCancel()
	}

	if tr != nil {
		tr.CloseIdleConnections()
	}
	return nil
}

func (t *HTTPTransport) redactText(s string) string {
	if t.cfg.Redact != nil && s != "" {
		return t.cfg.Redact(s)
	}
	return s
}

func readErrorSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 4096))
	return strings.TrimSpace(string(b))
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ParseWWWAuthenticate extracts resource_metadata and scope parameters from a
// Bearer WWW-Authenticate header (RFC 6750 / RFC 9728).
func ParseWWWAuthenticate(header string) (resourceMetadata, scope string) {
	h := strings.TrimSpace(header)
	if h == "" {
		return "", ""
	}
	// Strip leading scheme token (e.g. "Bearer ") if present.
	lower := strings.ToLower(h)
	if idx := strings.Index(lower, "bearer "); idx >= 0 {
		h = strings.TrimSpace(h[idx+len("bearer "):])
	}
	i := 0
	for i < len(h) {
		for i < len(h) && (h[i] == ' ' || h[i] == ',' || h[i] == '\t') {
			i++
		}
		keyStart := i
		for i < len(h) && h[i] != '=' && h[i] != ',' && h[i] != ' ' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(h[keyStart:i]))
		for i < len(h) && h[i] == ' ' {
			i++
		}
		if i >= len(h) || h[i] != '=' {
			for i < len(h) && h[i] != ',' {
				i++
			}
			continue
		}
		i++ // skip '='
		for i < len(h) && h[i] == ' ' {
			i++
		}
		var val string
		if i < len(h) && h[i] == '"' {
			i++
			var sb strings.Builder
			for i < len(h) && h[i] != '"' {
				if h[i] == '\\' && i+1 < len(h) {
					i++
				}
				sb.WriteByte(h[i])
				i++
			}
			if i < len(h) && h[i] == '"' {
				i++
			}
			val = sb.String()
		} else {
			valStart := i
			for i < len(h) && h[i] != ',' && h[i] != ' ' {
				i++
			}
			val = strings.TrimSpace(h[valStart:i])
		}
		switch key {
		case "resource_metadata":
			if resourceMetadata == "" {
				resourceMetadata = val
			}
		case "scope":
			if scope == "" {
				scope = val
			}
		}
	}
	return resourceMetadata, scope
}
