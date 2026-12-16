package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MessageHandler receives raw JSON-RPC 2.0 payloads from a Transport.
type MessageHandler func(raw []byte)

// Transport is the underlying wire transport for an MCP Client.
type Transport interface {
	// Start initializes transport resources and registers onMessage for inbound frames.
	Start(ctx context.Context, onMessage MessageHandler) error
	// Send dispatches an outbound JSON-RPC request frame.
	Send(ctx context.Context, reqID uint64, method string, payload []byte) error
	// Notify dispatches an outbound JSON-RPC notification or unsolicited response.
	Notify(ctx context.Context, method string, payload []byte) error
	// Close tears down the transport cleanly.
	Close(ctx context.Context) error
}

// passiveSSESupporter is implemented by Streamable HTTP transports that can
// open an optional background GET SSE stream after initialize succeeds.
type passiveSSESupporter interface {
	StartPassiveSSE()
}

// stderrProvider is implemented by transports with a diagnostic stderr ring buffer.
type stderrProvider interface {
	StderrTail() []string
}

// unexpectedCloseSetter lets transports notify Client when a background stream
// or child process dies unexpectedly so in-flight requests fail immediately.
type unexpectedCloseSetter interface {
	SetOnUnexpectedClose(fn func(error))
}

// ClientOptions configures a Client instance.
type ClientOptions struct {
	ClientInfo         ClientInfo
	TimeoutSeconds     int
	OnToolsChanged     func()
	OnResourcesChanged func()
	OnProgress         func(token any, msg string)
	OnLog              func(line string)
	OnTransportClosed  func(err error)
}

// Client is a concurrency-safe MCP 2025-03-26 JSON-RPC 2.0 client.
type Client struct {
	transport Transport
	opts      ClientOptions

	connectTimeout time.Duration
	callTimeout    time.Duration

	nextID atomic.Uint64

	mu            sync.Mutex
	started       bool
	initialized   bool
	closed        bool
	closeErr      error
	initResult    InitializeResult
	pending       map[uint64]chan Response
	progressHooks map[string]func(string)

	reinitMu     sync.Mutex
	sessionEpoch atomic.Uint64
}

// NewClient constructs a Client over transport with opts.
func NewClient(transport Transport, opts ClientOptions) *Client {
	if opts.ClientInfo.Name == "" {
		opts.ClientInfo.Name = "indirect-code"
	}
	if opts.ClientInfo.Version == "" {
		opts.ClientInfo.Version = "dev"
	}
	connT, callT := resolveTimeouts(opts.TimeoutSeconds)
	return &Client{
		transport:      transport,
		opts:           opts,
		connectTimeout: connT,
		callTimeout:    callT,
		pending:        make(map[uint64]chan Response),
		progressHooks:  make(map[string]func(string)),
	}
}

// InitializeResult returns the server metadata captured by Initialize.
func (c *Client) InitializeResult() InitializeResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initResult
}

// StderrTail returns recent redacted stderr lines if the underlying transport
// captures stderr (stdio).
func (c *Client) StderrTail() []string {
	if sp, ok := c.transport.(stderrProvider); ok {
		return sp.StderrTail()
	}
	return nil
}

// Initialize starts the transport (if not already started), performs the MCP
// initialize handshake, sends notifications/initialized, and starts passive
// server-push SSE when supported.
func (c *Client) Initialize(ctx context.Context) (InitializeResult, error) {
	ctx, cancel := withOptionalTimeout(ctx, c.connectTimeout)
	defer cancel()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return InitializeResult{}, ErrClosed
	}
	needStart := !c.started
	c.started = true
	c.mu.Unlock()

	if needStart {
		if setter, ok := c.transport.(unexpectedCloseSetter); ok {
			setter.SetOnUnexpectedClose(c.failPending)
		}
		if err := c.transport.Start(ctx, c.handleIncoming); err != nil {
			c.mu.Lock()
			c.started = false
			c.mu.Unlock()
			return InitializeResult{}, err
		}
	}

	res, err := c.doInitialize(ctx)
	if err != nil {
		return InitializeResult{}, err
	}
	if ps, ok := c.transport.(passiveSSESupporter); ok {
		ps.StartPassiveSSE()
	}
	return res, nil
}

func (c *Client) doInitialize(ctx context.Context) (InitializeResult, error) {
	params := InitializeParams{
		ProtocolVersion: ProtocolVersion,
		Capabilities:    Capabilities{},
		ClientInfo:      c.opts.ClientInfo,
	}
	var res InitializeResult
	if err := c.callRaw(ctx, "initialize", params, &res); err != nil {
		return InitializeResult{}, err
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return InitializeResult{}, fmt.Errorf("mcp: send notifications/initialized: %w", err)
	}
	c.mu.Lock()
	c.initialized = true
	c.initResult = res
	c.mu.Unlock()
	return res, nil
}

// ListTools fetches all tools across pagination cursors, populates SEP-1865 UI
// metadata, and rejects case-colliding duplicate tool names from the server.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	ctx, cancel := withOptionalTimeout(ctx, c.connectTimeout)
	defer cancel()

	const maxPages = 100
	seenCursors := map[string]bool{}
	seenLower := map[string]string{}
	var all []Tool
	cursor := ""

	for page := 0; page < maxPages; page++ {
		var params any
		if cursor != "" {
			params = ListToolsParams{Cursor: cursor}
		}
		var res ListToolsResult
		if err := c.call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		for i := range res.Tools {
			t := res.Tools[i]
			t.Name = strings.TrimSpace(t.Name)
			if t.Name == "" {
				return nil, fmt.Errorf("mcp: server returned tool with empty name")
			}
			lower := strings.ToLower(t.Name)
			if prev, dup := seenLower[lower]; dup {
				return nil, fmt.Errorf("mcp: server returned duplicate or case-colliding tool names %q and %q", prev, t.Name)
			}
			seenLower[lower] = t.Name
			t.PopulateUIMeta()
			all = append(all, t)
		}
		if res.NextCursor == "" {
			return all, nil
		}
		if seenCursors[res.NextCursor] {
			return nil, fmt.Errorf("mcp: tools/list pagination loop on cursor %q", res.NextCursor)
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return nil, fmt.Errorf("mcp: tools/list exceeded %d pages", maxPages)
}

// CallTool invokes a named MCP tool with args and optional streaming progress callback.
func (c *Client) CallTool(ctx context.Context, name string, args any, progressFn func(string)) (CallToolResult, error) {
	if strings.TrimSpace(name) == "" {
		return CallToolResult{}, fmt.Errorf("mcp: tool name is required")
	}
	ctx, cancel := withOptionalTimeout(ctx, c.callTimeout)
	defer cancel()

	params := CallToolParams{
		Name:      name,
		Arguments: args,
	}
	var tokenKey string
	if progressFn != nil || c.opts.OnProgress != nil {
		token := fmt.Sprintf("prog_%d", c.nextID.Add(1))
		tokenKey = token
		params.Meta = map[string]any{"progressToken": token}
		if progressFn != nil {
			c.mu.Lock()
			c.progressHooks[tokenKey] = progressFn
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				delete(c.progressHooks, tokenKey)
				c.mu.Unlock()
			}()
		}
	}

	var res CallToolResult
	if err := c.call(ctx, "tools/call", params, &res); err != nil {
		return CallToolResult{}, err
	}
	if len(res.StructuredContent) > MaxStructuredContentBytes {
		res.StructuredContent = nil
		res.StructuredContentTruncated = true
	}
	return res, nil
}

// ListResources fetches all resources across pagination cursors.
func (c *Client) ListResources(ctx context.Context) ([]Resource, error) {
	ctx, cancel := withOptionalTimeout(ctx, c.callTimeout)
	defer cancel()

	const maxPages = 100
	seenCursors := map[string]bool{}
	var all []Resource
	cursor := ""

	for page := 0; page < maxPages; page++ {
		var params any
		if cursor != "" {
			params = ListResourcesParams{Cursor: cursor}
		}
		var res ListResourcesResult
		if err := c.call(ctx, "resources/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Resources...)
		if res.NextCursor == "" {
			return all, nil
		}
		if seenCursors[res.NextCursor] {
			return nil, fmt.Errorf("mcp: resources/list pagination loop on cursor %q", res.NextCursor)
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return nil, fmt.Errorf("mcp: resources/list exceeded %d pages", maxPages)
}

// ListResourceTemplates fetches all resource templates across pagination cursors.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	ctx, cancel := withOptionalTimeout(ctx, c.callTimeout)
	defer cancel()

	const maxPages = 100
	seenCursors := map[string]bool{}
	var all []ResourceTemplate
	cursor := ""

	for page := 0; page < maxPages; page++ {
		var params any
		if cursor != "" {
			params = ListResourcesParams{Cursor: cursor}
		}
		var res ListResourceTemplatesResult
		if err := c.call(ctx, "resources/templates/list", params, &res); err != nil {
			return nil, err
		}
		all = append(all, res.ResourceTemplates...)
		if res.NextCursor == "" {
			return all, nil
		}
		if seenCursors[res.NextCursor] {
			return nil, fmt.Errorf("mcp: resources/templates/list pagination loop on cursor %q", res.NextCursor)
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return nil, fmt.Errorf("mcp: resources/templates/list exceeded %d pages", maxPages)
}

// ReadResource reads one MCP resource by URI.
func (c *Client) ReadResource(ctx context.Context, uri string) (ReadResourceResult, error) {
	if strings.TrimSpace(uri) == "" {
		return ReadResourceResult{}, fmt.Errorf("mcp: resource uri is required")
	}
	ctx, cancel := withOptionalTimeout(ctx, c.callTimeout)
	defer cancel()

	var res ReadResourceResult
	if err := c.call(ctx, "resources/read", ReadResourceParams{URI: uri}, &res); err != nil {
		return ReadResourceResult{}, err
	}
	total := 0
	for _, item := range res.Contents {
		total += len(item.Text) + len(item.Blob)
		if total > MaxResourceReadBytes {
			return ReadResourceResult{}, fmt.Errorf("mcp: resource %q exceeds %d byte limit", uri, MaxResourceReadBytes)
		}
	}
	return res, nil
}

// Ping verifies server liveness.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := withOptionalTimeout(ctx, c.callTimeout)
	defer cancel()
	return c.call(ctx, "ping", nil, nil)
}

// Close closes the client, unblocks all pending calls, and tears down the transport.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	pending := c.pending
	c.pending = make(map[uint64]chan Response)
	c.mu.Unlock()

	for _, ch := range pending {
		close(ch)
	}
	if c.transport == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.transport.Close(ctx)
}

// call executes a JSON-RPC request and transparently re-initializes once on
// ErrSessionExpired (Streamable HTTP 404 session timeout).
func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	epoch := c.sessionEpoch.Load()
	err := c.callRaw(ctx, method, params, out)
	if !errors.Is(err, ErrSessionExpired) {
		return err
	}
	c.reinitMu.Lock()
	if c.sessionEpoch.Load() == epoch {
		_, initErr := c.doInitialize(ctx)
		if initErr != nil {
			c.reinitMu.Unlock()
			return fmt.Errorf("mcp: session re-initialize failed: %w", initErr)
		}
		c.sessionEpoch.Add(1)
	}
	c.reinitMu.Unlock()
	return c.callRaw(ctx, method, params, out)
}

func (c *Client) callRaw(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	req := Request{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}

	ch := make(chan Response, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.pending[id] = ch
	c.mu.Unlock()

	cleanup := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}

	if err := c.transport.Send(ctx, id, method, payload); err != nil {
		cleanup()
		return err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return ErrClosed
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 && string(resp.Result) != "null" {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("mcp: decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		cleanup()
		// Best-effort JSON-RPC cancellation notification so servers can abort work.
		cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.notify(cancelCtx, "notifications/cancelled", map[string]any{
			"requestId": id,
			"reason":    ctx.Err().Error(),
		})
		cancel()
		return ctx.Err()
	}
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	req := Request{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return c.transport.Notify(ctx, method, payload)
}

// handleIncoming processes one raw JSON-RPC frame (single object or batch array).
func (c *Client) handleIncoming(raw []byte) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			c.emitLog(fmt.Sprintf("mcp: malformed JSON-RPC batch: %v", err))
			return
		}
		for _, item := range batch {
			c.handleSingleFrame(item)
		}
		return
	}
	c.handleSingleFrame(trimmed)
}

func (c *Client) handleSingleFrame(raw []byte) {
	var msg rawMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		c.emitLog(fmt.Sprintf("mcp: ignoring non-JSON frame: %s", truncateForLog(string(raw), 240)))
		return
	}

	hasID := len(msg.ID) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"

	// Case 1: Server-initiated request (has both method and id).
	// Reply immediately with -32601 Method not found so servers never hang.
	if msg.Method != "" && hasID {
		go c.replyMethodNotFound(msg.ID, msg.Method)
		return
	}

	// Case 2: Server notification (has method, no id).
	if msg.Method != "" {
		c.handleNotification(msg.Method, msg.Params)
		return
	}

	// Case 3: JSON-RPC response (has id, no method).
	if hasID {
		id, ok := parseUintID(msg.ID)
		if !ok {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- Response{
				JSONRPC: msg.JSONRPC,
				ID:      msg.ID,
				Result:  msg.Result,
				Error:   msg.Error,
			}
		}
	}
}

func (c *Client) replyMethodNotFound(id json.RawMessage, method string) {
	resp := Response{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    CodeMethodNotFound,
			Message: fmt.Sprintf("method %q not supported by client", method),
		},
	}
	payload, err := json.Marshal(resp)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.transport.Notify(ctx, "", payload)
}

func (c *Client) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "notifications/tools/list_changed":
		if c.opts.OnToolsChanged != nil {
			go c.opts.OnToolsChanged()
		}
	case "notifications/resources/list_changed":
		if c.opts.OnResourcesChanged != nil {
			go c.opts.OnResourcesChanged()
		}
	case "notifications/progress":
		var p struct {
			ProgressToken any      `json:"progressToken"`
			Progress      float64  `json:"progress"`
			Total         *float64 `json:"total,omitempty"`
			Message       string   `json:"message,omitempty"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return
		}
		msg := strings.TrimSpace(p.Message)
		if msg == "" {
			if p.Total != nil && *p.Total > 0 {
				msg = fmt.Sprintf("%.0f/%.0f", p.Progress, *p.Total)
			} else {
				msg = fmt.Sprintf("progress %.0f", p.Progress)
			}
		}
		tokenKey := fmt.Sprint(p.ProgressToken)
		c.mu.Lock()
		hook := c.progressHooks[tokenKey]
		c.mu.Unlock()
		if hook != nil {
			hook(msg)
		}
		if c.opts.OnProgress != nil {
			c.opts.OnProgress(p.ProgressToken, msg)
		}
	case "notifications/message":
		var m struct {
			Level  string          `json:"level"`
			Logger string          `json:"logger"`
			Data   json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(params, &m); err != nil {
			return
		}
		var dataStr string
		if err := json.Unmarshal(m.Data, &dataStr); err != nil {
			dataStr = string(m.Data)
		}
		line := strings.TrimSpace(dataStr)
		if m.Level != "" {
			line = "[" + m.Level + "] " + line
		}
		if m.Logger != "" {
			line = m.Logger + ": " + line
		}
		c.emitLog(line)
	}
}

func (c *Client) emitLog(line string) {
	if c.opts.OnLog != nil && line != "" {
		c.opts.OnLog(line)
	}
}

// failPending notifies all waiting callers when a transport dies unexpectedly.
func (c *Client) failPending(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closeErr = err
	pending := c.pending
	c.pending = make(map[uint64]chan Response)
	c.mu.Unlock()

	rpcErr := &RPCError{Code: CodeInternalError, Message: err.Error()}
	for _, ch := range pending {
		ch <- Response{JSONRPC: "2.0", Error: rpcErr}
	}
	if c.opts.OnTransportClosed != nil {
		go c.opts.OnTransportClosed(err)
	}
}

func parseUintID(raw json.RawMessage) (uint64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	if v, err := strconv.ParseUint(s, 10, 64); err == nil {
		return v, true
	}
	// Tolerate stringified integer ids returned by some servers.
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if v, err := strconv.ParseUint(s[1:len(s)-1], 10, 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

func withOptionalTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func truncateForLog(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}
