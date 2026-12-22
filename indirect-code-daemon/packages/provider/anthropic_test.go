package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAnthropicBuildRequest(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m"}).(*anthropicClient)
	wire, err := c.buildRequest(Request{
		Model:     "m",
		System:    "sys",
		MaxTokens: 512,
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}},
			{Role: RoleAssistant, Content: []Content{
				TextBlock{Text: "calling"},
				ToolCallBlock{ID: "tu1", Name: "read", Arguments: json.RawMessage(`{"path":"a"}`)},
			}},
			{Role: RoleTool, Content: []Content{
				ToolResultBlock{CallID: "tu1", Content: []Content{TextBlock{Text: "file!"}}},
			}},
		},
		Tools: []Tool{{Name: "read", Description: "read", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !wire.Stream {
		t.Fatal("stream must be true")
	}
	if wire.MaxTokens != 512 {
		t.Fatalf("max_tokens=%d", wire.MaxTokens)
	}
	sysBlocks, ok := wire.System.([]anthSystemBlock)
	if !ok || len(sysBlocks) != 1 || sysBlocks[0].Text != "sys" {
		t.Fatalf("system=%+v", wire.System)
	}
	if sysBlocks[0].CacheControl == nil || sysBlocks[0].CacheControl.Type != "ephemeral" {
		t.Fatalf("system cache_control missing: %+v", sysBlocks[0].CacheControl)
	}
	if len(wire.Messages) != 3 {
		t.Fatalf("messages=%d want 3", len(wire.Messages))
	}
	asst, _ := json.Marshal(wire.Messages[1].Content)
	if !strings.Contains(string(asst), `"tool_use"`) || !strings.Contains(string(asst), `"tu1"`) {
		t.Fatalf("assistant blocks=%s", asst)
	}
	tool, _ := json.Marshal(wire.Messages[2].Content)
	if !strings.Contains(string(tool), `"tool_result"`) {
		t.Fatalf("tool blocks=%s", tool)
	}
	if !strings.Contains(string(tool), `"cache_control"`) {
		t.Fatalf("tool result message missing cache_control: %s", tool)
	}
	if len(wire.Tools) != 1 || wire.Tools[0].Name != "read" {
		t.Fatalf("tools=%+v", wire.Tools)
	}
	if wire.Tools[0].CacheControl == nil || wire.Tools[0].CacheControl.Type != "ephemeral" {
		t.Fatalf("tools[0] cache_control missing: %+v", wire.Tools[0].CacheControl)
	}
}

// The selected session effort must reach the gateway on the wire:
// exact adaptive tier in output_config plus a manual thinking budget.
// Regression: buildRequest used to drop req.Reasoning entirely, so the
// gateway defaulted every reasoning model to "low".
func TestAnthropicBuildRequestReasoningEffort(t *testing.T) {
	t.Parallel()
	glm := Model{ID: "hf:zai-org/GLM-5.3-Flash", Reasoning: true,
		ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "max": "max"},
		ContextWindow:     524288, MaxOutput: 65536}
	build := func(c *anthropicClient, effort string, maxTok int) *anthRequest {
		wire, err := c.buildRequest(Request{Model: "m", Reasoning: effort, MaxTokens: maxTok,
			Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}

	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", glm).(*anthropicClient)
	wire := build(c, "max", 64000)
	if wire.OutputConfig == nil || wire.OutputConfig.Effort != "max" {
		t.Fatalf("max effort not on wire: %+v", wire.OutputConfig)
	}
	if wire.Thinking == nil || wire.Thinking.Type != "enabled" || wire.Thinking.BudgetTokens != 32768 {
		t.Fatalf("max thinking budget wrong: %+v", wire.Thinking)
	}
	body, _ := json.Marshal(wire)
	if !strings.Contains(string(body), `"output_config":{"effort":"max"}`) {
		t.Fatalf("serialized request missing effort: %s", body)
	}

	// A model that doesn't advertise max clamps to its nearest tier.
	generic := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m", Reasoning: true}).(*anthropicClient)
	if got := build(generic, "max", 64000).OutputConfig.Effort; got != "high" {
		t.Fatalf("generic max clamp = %q, want high", got)
	}

	// Explicit off disables thinking and sends no effort tier, so the
	// gateway cannot substitute its own default.
	off := build(c, "none", 64000)
	if off.OutputConfig != nil {
		t.Fatalf("off must not send output_config: %+v", off.OutputConfig)
	}
	if off.Thinking == nil || off.Thinking.Type != "disabled" {
		t.Fatalf("off must disable thinking: %+v", off.Thinking)
	}

	// Manual budget reserves real visible output headroom (>= 1024) below max_tokens
	// and cleanly disables thinking when max_tokens < 2048 rather than starving output to 1 token.
	small := build(c, "low", 2500)
	if small.Thinking == nil || small.Thinking.Type != "enabled" || small.Thinking.BudgetTokens != 1476 {
		t.Fatalf("budget must clamp below max_tokens with >=1024 output reserve: %+v", small.Thinking)
	}
	if small.OutputConfig == nil || small.OutputConfig.Effort != "low" {
		t.Fatalf("low effort not on wire: %+v", small.OutputConfig)
	}
	tooTight := build(c, "low", 1500)
	if tooTight.Thinking == nil || tooTight.Thinking.Type != "disabled" || tooTight.Thinking.BudgetTokens != 0 {
		t.Fatalf("max_tokens < 2048 must disable thinking cleanly instead of starving output: %+v", tooTight.Thinking)
	}
	if tooTight.OutputConfig != nil {
		t.Fatalf("disabled thinking must not emit output_config: %+v", tooTight.OutputConfig)
	}

	// Model advertising ["low","high","xhigh","max"] (no "medium") maps
	// "medium" cleanly to "high" (never sending unsupported "medium" or
	// downgrading to "low"), while "" disables thinking cleanly.
	deepseek := Model{
		ID:                "deepseek-flash",
		Reasoning:         true,
		ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "xhigh": "xhigh", "max": "max"},
		ContextWindow:     524288,
		MaxOutput:         65536,
	}
	dc := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", deepseek).(*anthropicClient)
	med := build(dc, "medium", 64000)
	if med.OutputConfig == nil || med.OutputConfig.Effort != "high" {
		t.Fatalf("deepseek-flash medium effort = %+v, want high", med.OutputConfig)
	}
	if med.Thinking == nil || med.Thinking.Type != "enabled" || med.Thinking.BudgetTokens != 16384 {
		t.Fatalf("deepseek-flash medium thinking = %+v, want enabled/16384", med.Thinking)
	}
	disabled := build(dc, "", 1536)
	if disabled.OutputConfig != nil {
		t.Fatalf("deepseek-flash empty effort must omit output_config: %+v", disabled.OutputConfig)
	}
	if disabled.Thinking == nil || disabled.Thinking.Type != "disabled" {
		t.Fatalf("deepseek-flash empty effort must disable thinking: %+v", disabled.Thinking)
	}
}

func TestAnthropicHeadersAndPath(t *testing.T) {
	t.Parallel()
	var path, key, ver string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, key, ver = r.URL.Path, r.Header.Get("x-api-key"), r.Header.Get("anthropic-version")
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_stop\ndata: {}\n\n"))
	}))
	defer srv.Close()

	c := NewGatewayAnthropic("gw_secret", srv.URL, Model{ID: "m"})
	evs, err := c.Stream(context.Background(), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	for range evs {
	}
	if path != "/messages" {
		t.Fatalf("path=%q", path)
	}
	if key != "gw_secret" {
		t.Fatalf("x-api-key=%q", key)
	}
	if ver == "" {
		t.Fatal("anthropic-version missing")
	}
	if c.Name() != "anthropic" {
		t.Fatalf("name=%q", c.Name())
	}
}

func TestAnthropicSessionIDHeader(t *testing.T) {
	t.Parallel()
	var gotHeaders []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = append(gotHeaders, r.Header.Get("x-session-id"))
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
			"event: message_stop\ndata: {}\n\n"))
	}))
	defer srv.Close()

	c := NewGatewayAnthropic("gw_secret", srv.URL, Model{ID: "m"})
	run := func(req Request) {
		t.Helper()
		evs, err := c.Stream(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		for range evs {
		}
	}

	// 1. Standard session id is sent verbatim on x-session-id.
	run(Request{Model: "m", SessionID: "sess_abc123"})
	// 2. CacheKey takes precedence over SessionID, even when NoCache is true.
	run(Request{Model: "m", SessionID: "sess_child", CacheKey: "sess_root_99", NoCache: true})
	// 3. Empty SessionID/CacheKey omits x-session-id.
	run(Request{Model: "m"})
	// 4. Over-long or non-ASCII SessionID is deterministically hashed into ASCII <= 256.
	longID := "sess_" + strings.Repeat("á", 300)
	run(Request{Model: "m", SessionID: longID})
	run(Request{Model: "m", SessionID: longID})

	if len(gotHeaders) != 5 {
		t.Fatalf("got %d requests, want 5", len(gotHeaders))
	}
	if gotHeaders[0] != "sess_abc123" {
		t.Fatalf("req 0 x-session-id = %q, want sess_abc123", gotHeaders[0])
	}
	if gotHeaders[1] != "sess_root_99" {
		t.Fatalf("req 1 x-session-id = %q, want sess_root_99", gotHeaders[1])
	}
	if gotHeaders[2] != "" {
		t.Fatalf("req 2 x-session-id = %q, want empty", gotHeaders[2])
	}
	if !strings.HasPrefix(gotHeaders[3], "ind-sid-") || len(gotHeaders[3]) > 256 {
		t.Fatalf("req 3 x-session-id = %q, want ind-sid-* <= 256", gotHeaders[3])
	}
	if gotHeaders[3] != gotHeaders[4] {
		t.Fatalf("expected deterministic hash for repeated long session id: %q vs %q", gotHeaders[3], gotHeaders[4])
	}
}

func TestAnthropicStreamHappyPath(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		write := func(s string) {
			_, _ = w.Write([]byte(s))
			if fl != nil {
				fl.Flush()
			}
		}
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":12,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2}}}\n\n")
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hel\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"lo\"}}\n\n")
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu1\",\"name\":\"read\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"a\\\"}\"}}\n\n")
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":9}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	c := NewAnthropic("x", srv.URL)
	evs, err := c.Stream(context.Background(), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var starts, ends int
	var done EventDone
	var usage Usage
	for ev := range evs {
		switch e := ev.(type) {
		case EventTextDelta:
			text += e.Delta
		case EventToolStart:
			starts++
			if e.ID != "tu1" || e.Name != "read" {
				t.Fatalf("tool start=%+v", e)
			}
		case EventToolEnd:
			ends++
		case EventUsage:
			usage = e.Usage
		case EventDone:
			done = e
		}
	}
	if text != "hello" {
		t.Fatalf("text=%q", text)
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("starts=%d ends=%d", starts, ends)
	}
	if done.Stop != StopToolUse {
		t.Fatalf("stop=%v", done.Stop)
	}
	if len(done.Message.Content) != 2 {
		t.Fatalf("content blocks=%d", len(done.Message.Content))
	}
	if tc, ok := done.Message.Content[1].(ToolCallBlock); !ok || tc.ID != "tu1" || string(tc.Arguments) != `{"path":"a"}` {
		t.Fatalf("tool call=%+v", done.Message.Content[1])
	}
	if usage.InputTokens != 12 || usage.OutputTokens != 9 || usage.CacheReadTokens != 4 || usage.CacheWriteTokens != 2 {
		t.Fatalf("usage=%+v", usage)
	}
}

// Regression: the gateway emits message_stop, then a duplicate
// message_delta/message_stop retry pair, and finally the authoritative
// `: x-gateway-usage` tail comment. Usage must be the gateway figures
// (not zero), and the first stop reason must win.
func TestAnthropicGatewayUsageAfterMessageStop(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		write := func(s string) {
			_, _ = w.Write([]byte(s))
			if fl != nil {
				fl.Flush()
			}
		}
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":38}}}\n\n")
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"135\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		// provider retry replay after stop: stale usage + no stop change
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":99}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		write(": x-gateway-usage in=38,cache=0,out=3\n\n")
	}))
	defer srv.Close()

	c := NewAnthropic("x", srv.URL)
	evs, err := c.Stream(context.Background(), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var usage Usage
	var done EventDone
	var text string
	for ev := range evs {
		switch e := ev.(type) {
		case EventTextDelta:
			text += e.Delta
		case EventUsage:
			usage = e.Usage
		case EventDone:
			done = e
		}
	}
	if text != "135" {
		t.Fatalf("text=%q", text)
	}
	if usage.InputTokens != 38 || usage.OutputTokens != 3 {
		t.Fatalf("usage=%+v want in=38 out=3", usage)
	}
	if done.Stop != StopEnd {
		t.Fatalf("stop=%v want StopEnd (first reason wins, not max_tokens replay)", done.Stop)
	}
}

func TestAnthropicRedactedThinkingRoundTrip(t *testing.T) {
	t.Parallel()
	const blob = "Q-PaDgFwOh2-a9QtXVxufcTIhYxZYEDDmu2n2cDsKwkH"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		write := func(s string) {
			_, _ = w.Write([]byte(s))
			if fl != nil {
				fl.Flush()
			}
		}
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n")
		// Encrypted thinking arrives whole in content_block_start (no deltas).
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"" + blob + "\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Entendido\"}}\n\n")
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	c := NewAnthropic("x", srv.URL)
	evs, err := c.Stream(context.Background(), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var done EventDone
	for ev := range evs {
		if e, ok := ev.(EventDone); ok {
			done = e
		}
	}
	if len(done.Message.Content) != 2 {
		t.Fatalf("content blocks=%d want 2 (redacted + text)", len(done.Message.Content))
	}
	rb, ok := done.Message.Content[0].(ReasoningBlock)
	if !ok || rb.Encrypted != blob {
		t.Fatalf("first block=%+v want ReasoningBlock with blob", done.Message.Content[0])
	}
	if tb, ok := done.Message.Content[1].(TextBlock); !ok || tb.Text != "Entendido" {
		t.Fatalf("second block=%+v", done.Message.Content[1])
	}

	// Replay: the next turn must carry the blob verbatim, in position.
	ac := c.(*anthropicClient)
	wire, err := ac.buildRequest(Request{
		Model: "m",
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "Escolha uma palavra secreta."}}},
			done.Message,
			{Role: RoleUser, Content: []Content{TextBlock{Text: "Qual foi?"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(wire.Messages[1].Content)
	var blocks []struct {
		Type string `json:"type"`
		Data string `json:"data"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 || blocks[0].Type != "redacted_thinking" || blocks[0].Data != blob {
		t.Fatalf("replayed blocks=%s", raw)
	}
	if blocks[1].Type != "text" || blocks[1].Text != "Entendido" {
		t.Fatalf("replayed blocks=%s", raw)
	}
}

func TestAnthropicTruncatedToolCallErrors(t *testing.T) {
	t.Parallel()
	// The stream announces a tool_use block and then dies: connection
	// closed, no message_delta, no message_stop. The turn must fail
	// loudly (retryable) instead of passing an empty-arguments tool
	// call as a clean end_turn.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		write := func(s string) {
			_, _ = w.Write([]byte(s))
			if fl != nil {
				fl.Flush()
			}
		}
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n")
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu9\",\"name\":\"write\"}}\n\n")
	}))
	defer srv.Close()

	c := NewAnthropic("x", srv.URL)
	evs, err := c.Stream(context.Background(), Request{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var done EventDone
	var starts int
	for ev := range evs {
		switch e := ev.(type) {
		case EventToolStart:
			starts++
		case EventDone:
			done = e
		}
	}
	if starts != 1 {
		t.Fatalf("starts=%d want 1", starts)
	}
	if done.Stop != StopError || done.Err == nil {
		t.Fatalf("stop=%v err=%v want StopError with truncated-response error", done.Stop, done.Err)
	}
	if got := done.Err.Error(); !strings.Contains(got, "truncated") {
		t.Fatalf("err=%q want truncated-response error", got)
	}
}

func TestAnthropicErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"bad"}}`))
	}))
	defer srv.Close()

	c := NewAnthropic("x", srv.URL)
	_, err := c.Stream(context.Background(), Request{Model: "m"})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401 err, got %v", err)
	}
}

// No sampling parameters are ever sent: reasoning-only models (e.g.
// gpt-5.6-luna via gateway translation) reject `temperature` outright,
// so the wire payload must never carry the key, whatever the model.
func TestAnthropicNeverSendsTemperature(t *testing.T) {
	t.Parallel()
	for _, model := range []Model{
		{ID: "m"},
		{ID: "m", Reasoning: true},
	} {
		c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", model).(*anthropicClient)
		wire, err := c.buildRequest(Request{Model: "m", MaxTokens: 512,
			Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["temperature"]; ok {
			t.Fatalf("model %+v: payload must never carry temperature: %s", model, body)
		}
	}
}

// Stream errors must return a CLOSED channel (never nil): callers range
// over it, and ranging over nil blocks forever (caught on Windows where
// fork/regenerate/queue turns spun 10-30s on 'unsupported protocol
// scheme' instead of failing fast).
func TestAnthropicStreamErrorClosesChannel(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("k", "/relative-no-scheme", Model{ID: "m"}).(*anthropicClient)
	ch, err := c.Stream(t.Context(), Request{Model: "m", MaxTokens: 10, Messages: []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}}})
	if err == nil {
		t.Fatal("expected error for relative URL")
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("closed channel must not yield events")
		}
	default:
		t.Fatal("error channel must be closed (would block range forever)")
	}
}

func TestAnthropicBuildRequestMergesToolAndUserSteering(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m"}).(*anthropicClient)
	wire, err := c.buildRequest(Request{
		Model:     "m",
		MaxTokens: 512,
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "run something"}}},
			{Role: RoleAssistant, Content: []Content{
				ToolCallBlock{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"ls"}`)},
			}},
			{Role: RoleTool, Content: []Content{
				ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "file.txt"}}},
			}},
			// Live steering user message appended right after tool results:
			{Role: RoleUser, Content: []Content{TextBlock{Text: "Also check dir2"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Tool + live steering must merge into a single "user" turn (len 3: user, assistant, user).
	if len(wire.Messages) != 3 {
		t.Fatalf("expected 3 wire messages, got %d", len(wire.Messages))
	}
	lastBlocks, ok := wire.Messages[2].Content.([]interface{})
	if !ok || len(lastBlocks) != 2 {
		t.Fatalf("expected 2 blocks in merged user turn, got %v", wire.Messages[2].Content)
	}
	if _, isTool := lastBlocks[0].(anthToolResultBlock); !isTool {
		t.Fatalf("first block must be tool_result, got %T", lastBlocks[0])
	}
	if tb, isText := lastBlocks[1].(anthTextBlock); !isText || tb.Text != "Also check dir2" {
		t.Fatalf("second block must be steering text block, got %v", lastBlocks[1])
	}
}

func TestAnthropicEmptyUserTurnsKeepPlaceholder(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m"}).(*anthropicClient)
	wire, err := c.buildRequest(Request{
		Model:     "m",
		MaxTokens: 512,
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "real message"}}},
			// Filters cut this turn: no blocks at all.
			{Role: RoleAssistant, Content: []Content{TextBlock{Text: "kept reply"}}},
			{Role: RoleUser, Content: nil},
			// …and this one: only whitespace text survives the trim. Consecutive
			// user turns merge on the wire, so both placeholders share the last
			// user message as one block each.
			{Role: RoleUser, Content: []Content{TextBlock{Text: "   \n"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 3 {
		t.Fatalf("expected 3 wire messages, got %d", len(wire.Messages))
	}
	blocks, ok := wire.Messages[2].Content.([]interface{})
	if !ok || len(blocks) != 2 {
		t.Fatalf("expected two placeholder blocks in merged user turn, got %v", wire.Messages[2].Content)
	}
	for i, b := range blocks {
		tb, isText := b.(anthTextBlock)
		if !isText || tb.Text != "..." {
			t.Fatalf("block %d: expected \"...\" placeholder, got %v", i, b)
		}
	}
}

func TestAnthropicCutAssistantTextKeepsPlaceholder(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m"}).(*anthropicClient)
	wire, err := c.buildRequest(Request{
		Model:     "m",
		MaxTokens: 512,
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "real message"}}},
			// The turn had text, but every text block is blank after trim.
			{Role: RoleAssistant, Content: []Content{TextBlock{Text: "  "}}},
			// Reasoning-only turns are dropped, never synthesized.
			{Role: RoleAssistant, Content: []Content{ReasoningBlock{Summary: "thinking"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 2 {
		t.Fatalf("expected 2 wire messages (reasoning-only dropped), got %d", len(wire.Messages))
	}
	blocks, ok := wire.Messages[1].Content.([]interface{})
	if !ok || len(blocks) != 1 {
		t.Fatalf("expected one assistant placeholder block, got %v", wire.Messages[1].Content)
	}
	tb, isText := blocks[0].(anthTextBlock)
	if !isText || tb.Text != "..." {
		t.Fatalf("expected \"...\" placeholder assistant text, got %v", blocks[0])
	}
}

func TestAnthropicRedactedThinkingNeverReplaced(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m"}).(*anthropicClient)
	wire, err := c.buildRequest(Request{
		Model:     "m",
		MaxTokens: 512,
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "real message"}}},
			// Text got cut, but the redacted thinking blob must survive and
			// no text placeholder may be forged around it.
			{Role: RoleAssistant, Content: []Content{
				ReasoningBlock{Encrypted: "blob"},
				TextBlock{Text: ""},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	blocks, ok := wire.Messages[1].Content.([]interface{})
	if !ok || len(blocks) != 1 {
		t.Fatalf("expected exactly the redacted_thinking block, got %v", wire.Messages[1].Content)
	}
	if rh, isRed := blocks[0].(anthRedactedThinkingBlock); !isRed || rh.Data != "blob" {
		t.Fatalf("redacted thinking must replay verbatim, got %v", blocks[0])
	}
}

func TestAnthropicRunStreamCancelMidToolUsePreservesPartialBlocks(t *testing.T) {
	t.Parallel()
	// Exercise multiple iterations to deterministically cover both select arms
	// (`case <-ctx.Done():` and `case ev, ok := <-raw: if !ok`) when the SSE
	// stream closes right as context is cancelled during an unclosed tool_use block.
	for iter := 0; iter < 10; iter++ {
		closeStream := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			write := func(s string) {
				_, _ = w.Write([]byte(s))
				if fl != nil {
					fl.Flush()
				}
			}
			write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n")
			write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
			write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"analyzing request...\"}}\n\n")
			write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Partial answer before interrupt\"}}\n\n")
			write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_partial\",\"name\":\"bash\"}}\n\n")
			write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"sleep 10\"}}\n\n")
			select {
			case <-closeStream:
			case <-r.Context().Done():
			}
		}))

		c := NewAnthropic("x", srv.URL)
		ctx, cancel := context.WithCancel(context.Background())
		evs, err := c.Stream(ctx, Request{Model: "m"})
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}

		sawToolArgs := false
		var doneEv *EventDone
		for ev := range evs {
			if _, ok := ev.(EventToolArgs); ok && !sawToolArgs {
				sawToolArgs = true
				// Cancel ctx BEFORE unblocking the server handler so ctx.Err()
				// is guaranteed non-nil before the server can emit HTTP EOF;
				// reversing the order races EOF against cancel() and legitimately
				// surfaces a truncated-stream error.
				cancel()
				close(closeStream)
			}
			if d, ok := ev.(EventDone); ok {
				cp := d
				doneEv = &cp
			}
		}
		cancel()
		srv.Close()

		if !sawToolArgs {
			t.Fatalf("iter %d: expected EventToolArgs before cancellation", iter)
		}
		if doneEv == nil {
			t.Fatalf("iter %d: expected EventDone", iter)
		}
		if doneEv.Stop != StopAborted {
			t.Fatalf("iter %d: expected StopAborted on cancelled stream with unclosed tool_use, got %q (err=%v)", iter, doneEv.Stop, doneEv.Err)
		}
		var gotThinking, gotText string
		for _, blk := range doneEv.Message.Content {
			switch b := blk.(type) {
			case ReasoningBlock:
				gotThinking += b.Summary
			case TextBlock:
				gotText += b.Text
			}
		}
		if gotThinking != "analyzing request..." {
			t.Fatalf("iter %d: expected partial thinking preserved, got %q", iter, gotThinking)
		}
		if gotText != "Partial answer before interrupt" {
			t.Fatalf("iter %d: expected partial text preserved, got %q", iter, gotText)
		}
	}
}

func TestAnthropicRunStreamCancelAndImmediateEOFReportsAborted(t *testing.T) {
	t.Parallel()
	// Deterministically exercise clean EOF (`case ev, ok := <-raw: if !ok`)
	// occurring right after context cancellation during an unclosed tool_use.
	c := NewAnthropic("x", "http://example.invalid").(*anthropicClient)
	payload := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"analyzing request...\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Partial answer before interrupt\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_partial\",\"name\":\"bash\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"sleep 10\"}}\n\n",
	}, "")

	for iter := 0; iter < 20; iter++ {
		pr, pw := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		out := make(chan Event, 16)
		resp := &http.Response{StatusCode: http.StatusOK, Body: pr}
		go c.runStream(ctx, resp, Request{Model: "m"}, out)

		go func() {
			_, _ = io.WriteString(pw, payload)
		}()

		var doneEv *EventDone
		sawToolArgs := false
		for ev := range out {
			if _, ok := ev.(EventToolArgs); ok && !sawToolArgs {
				sawToolArgs = true
				cancel()
				_ = pw.Close() // clean io.EOF with ctx already cancelled
			}
			if d, ok := ev.(EventDone); ok {
				cp := d
				doneEv = &cp
			}
		}
		cancel()
		_ = pw.Close()

		if !sawToolArgs || doneEv == nil {
			t.Fatalf("iter %d: sawToolArgs=%v doneEv=%v", iter, sawToolArgs, doneEv)
		}
		if doneEv.Stop != StopAborted {
			t.Fatalf("iter %d: expected StopAborted on cancelled clean EOF with unclosed tool_use, got %q (err=%v)", iter, doneEv.Stop, doneEv.Err)
		}
	}
}

func TestReadSSEUntilStopsWhenDoneClosed(t *testing.T) {
	t.Parallel()
	// Regression: when runStream exits on ctx.Done(), readSSEUntil must not
	// block forever trying to write to an unread buffered channel.
	var sb strings.Builder
	for i := 0; i < 64; i++ {
		sb.WriteString("event: ping\ndata: {}\n\n")
	}
	done := make(chan struct{})
	out := make(chan sseEvent, 1) // deliberately tiny buffer
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		readSSEUntil(done, strings.NewReader(sb.String()), out)
	}()

	// Wait for the first event to confirm readSSEUntil is blocked on sending.
	<-out
	close(done)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("readSSEUntil leaked after done channel was closed")
	}
}

func TestAnthropicBuildRequestContextWindowOverflowAndHeadroom(t *testing.T) {
	t.Parallel()
	largeBody := strings.Repeat("alpha beta gamma delta epsilon zeta eta theta iota kappa\n", 1200)
	baseMsgs := []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: largeBody}}}}
	inputEst := ContextTokens("sys", nil, baseMsgs)
	if inputEst < 5000 {
		t.Fatalf("test fixture too small: inputEst=%d", inputEst)
	}

	t.Run("overflow_fails_fast_instead_of_clamping_to_1", func(t *testing.T) {
		httpHits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpHits++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		// Simulate a model configured with a smaller context window than inputEst.
		window := inputEst - 500
		c := NewGatewayAnthropic("gw_key", srv.URL, Model{
			ID: "m", ContextWindow: window, MaxOutput: 64000, Reasoning: true,
		}).(*anthropicClient)
		req := Request{Model: "m", System: "sys", Reasoning: "high", MaxTokens: 64000, Messages: baseMsgs}

		if _, err := c.buildRequest(req); err == nil {
			t.Fatal("expected context-overflow error when inputEst > ContextWindow")
		} else {
			msg := err.Error()
			if !strings.Contains(msg, "prompt is too long") || !strings.Contains(msg, "exceeds the context window of ") {
				t.Fatalf("overflow error %q must match core IsContextOverflow and ParseUpstreamContextLimit patterns", msg)
			}
		}

		// Stream must fail locally without making any HTTP call and must return a closed channel.
		ch, err := c.Stream(context.Background(), req)
		if err == nil {
			t.Fatal("Stream must return overflow error")
		}
		if httpHits != 0 {
			t.Fatalf("Stream must not send HTTP request on local context overflow, got %d hits", httpHits)
		}
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("closed error channel must not yield events")
			}
		default:
			t.Fatal("Stream error channel must be closed")
		}
	})

	t.Run("plain_headroom_boundary", func(t *testing.T) {
		// Clamped headroom = 100 (< 256 min floor) must error.
		tooTight := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 100, MaxOutput: 8192,
		}).(*anthropicClient)
		if _, err := tooTight.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 8192, Messages: baseMsgs}); err == nil {
			t.Fatal("expected overflow error when plain headroom (100) < min floor (256)")
		}

		// Clamped headroom = 500 (>= 256) must succeed and clamp max_tokens to 500.
		viable := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 500, MaxOutput: 8192,
		}).(*anthropicClient)
		wire, err := viable.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 8192, Messages: baseMsgs})
		if err != nil {
			t.Fatalf("expected viable plain headroom to succeed, got: %v", err)
		}
		if wire.MaxTokens != 500 {
			t.Fatalf("MaxTokens = %d, want 500", wire.MaxTokens)
		}
		if wire.Thinking == nil || wire.Thinking.Type != "disabled" {
			t.Fatalf("expected thinking disabled, got %+v", wire.Thinking)
		}
	})

	t.Run("reasoning_headroom_boundary_vs_non_reasoning_model", func(t *testing.T) {
		window := inputEst + anthropicInputSafetyPad + 600 // clamped=600: viable plain, too small for thinking (1025)
		req := Request{Model: "m", System: "sys", Reasoning: "high", MaxTokens: 64000, Messages: baseMsgs}

		// Reasoning-capable model requires >= 1025 headroom so it never sends
		// output_config.effort with a starved max_tokens that cannot enable thinking.
		reasonClient := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: window, MaxOutput: 64000, Reasoning: true,
		}).(*anthropicClient)
		if _, err := reasonClient.buildRequest(req); err == nil {
			t.Fatal("expected overflow error when reasoning model headroom (600) < 1025")
		}

		// Non-reasoning model clamps effort to "" first, so plain 256 floor applies and 600 succeeds.
		plainClient := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: window, MaxOutput: 64000, Reasoning: false,
		}).(*anthropicClient)
		wire, err := plainClient.buildRequest(req)
		if err != nil {
			t.Fatalf("non-reasoning model should succeed with 600 headroom: %v", err)
		}
		if wire.MaxTokens != 600 || wire.OutputConfig != nil || wire.Thinking == nil || wire.Thinking.Type != "disabled" {
			t.Fatalf("unexpected non-reasoning wire config: max=%d output=%+v thinking=%+v", wire.MaxTokens, wire.OutputConfig, wire.Thinking)
		}

		// Reasoning-capable model with 2000 headroom (< 2048) succeeds but cleanly disables thinking
		// instead of starving visible output to 1 token.
		tightReason := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 2000, MaxOutput: 64000, Reasoning: true,
		}).(*anthropicClient)
		wire, err = tightReason.buildRequest(req)
		if err != nil {
			t.Fatalf("reasoning model should succeed with 2000 headroom: %v", err)
		}
		if wire.MaxTokens != 2000 {
			t.Fatalf("MaxTokens = %d, want 2000", wire.MaxTokens)
		}
		if wire.OutputConfig != nil {
			t.Fatalf("OutputConfig = %+v, want nil when thinking disabled", wire.OutputConfig)
		}
		if wire.Thinking == nil || wire.Thinking.Type != "disabled" || wire.Thinking.BudgetTokens != 0 {
			t.Fatalf("Thinking = %+v, want disabled when max_tokens < 2048", wire.Thinking)
		}

		// Reasoning-capable model with 3000 headroom (>= 2048) enables thinking while keeping 1024 visible output tokens.
		viableReason := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 3000, MaxOutput: 64000, Reasoning: true,
		}).(*anthropicClient)
		wire, err = viableReason.buildRequest(req)
		if err != nil {
			t.Fatalf("reasoning model should succeed with 3000 headroom: %v", err)
		}
		if wire.MaxTokens != 3000 {
			t.Fatalf("MaxTokens = %d, want 3000", wire.MaxTokens)
		}
		if wire.OutputConfig == nil || wire.OutputConfig.Effort != "high" {
			t.Fatalf("OutputConfig = %+v, want high", wire.OutputConfig)
		}
		if wire.Thinking == nil || wire.Thinking.Type != "enabled" || wire.Thinking.BudgetTokens != 1976 {
			t.Fatalf("Thinking = %+v, want enabled with budget 1976 (1024 visible reserve)", wire.Thinking)
		}
	})

	t.Run("explicit_small_max_tokens_honored_without_false_overflow", func(t *testing.T) {
		c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 100, MaxOutput: 64000, Reasoning: true,
		}).(*anthropicClient)
		wire, err := c.buildRequest(Request{
			Model: "m", System: "sys", Reasoning: "low", MaxTokens: 64, Messages: baseMsgs,
		})
		if err != nil {
			t.Fatalf("explicit MaxTokens=64 with 100 headroom must succeed, got: %v", err)
		}
		if wire.MaxTokens != 64 {
			t.Fatalf("MaxTokens = %d, want 64", wire.MaxTokens)
		}
	})

	t.Run("orphaned_tool_results_repaired_before_token_estimate", func(t *testing.T) {
		orphanMsgs := []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}},
			{Role: RoleTool, Content: []Content{
				ToolResultBlock{CallID: "ghost-call", Content: []Content{TextBlock{Text: largeBody}}},
			}},
		}
		c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: 4096, MaxOutput: 2048,
		}).(*anthropicClient)
		wire, err := c.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 2048, Messages: orphanMsgs})
		if err != nil {
			t.Fatalf("orphaned tool result should be stripped before headroom check, got: %v", err)
		}
		if wire.MaxTokens != 2048 {
			t.Fatalf("MaxTokens = %d, want full 2048 after orphan repair", wire.MaxTokens)
		}
		if len(wire.Messages) != 1 {
			t.Fatalf("expected 1 wire message after orphan repair, got %d", len(wire.Messages))
		}
		if len(orphanMsgs) != 2 {
			t.Fatalf("caller message slice must not be mutated")
		}
	})

	t.Run("zero_max_output_still_clamps_and_detects_overflow", func(t *testing.T) {
		// Default 4096 fallback must still clamp when ContextWindow is tight.
		tight := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst + anthropicInputSafetyPad + 1000, MaxOutput: 0,
		}).(*anthropicClient)
		wire, err := tight.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 0, Messages: baseMsgs})
		if err != nil {
			t.Fatalf("expected clamp to 1000, got error: %v", err)
		}
		if wire.MaxTokens != 1000 {
			t.Fatalf("MaxTokens = %d, want 1000 (not 4096 fallback bypass)", wire.MaxTokens)
		}

		// Overflow with MaxOutput==0 and req.MaxTokens==0 must still error.
		over := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: inputEst - 100, MaxOutput: 0,
		}).(*anthropicClient)
		if _, err := over.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 0, Messages: baseMsgs}); err == nil {
			t.Fatal("expected overflow error even when MaxOutput==0 and req.MaxTokens==0")
		}
	})

	t.Run("zero_context_window_skips_clamping", func(t *testing.T) {
		c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{
			ID: "m", ContextWindow: 0, MaxOutput: 0,
		}).(*anthropicClient)
		wire, err := c.buildRequest(Request{Model: "m", System: "sys", MaxTokens: 512, Messages: baseMsgs})
		if err != nil {
			t.Fatalf("ContextWindow==0 must not error: %v", err)
		}
		if wire.MaxTokens != 512 {
			t.Fatalf("MaxTokens = %d, want 512", wire.MaxTokens)
		}
	})
}

func TestAnthropic524kHeadroomSafetyPadAndThinkingOutputReserve(t *testing.T) {
	t.Parallel()
	const (
		window524k  = 524288
		wantPad524k = 2048 // 524288 / 256
		targetInput = 498073
	)
	// Build a realistic user payload calibrated near 498,073 tokens (95% of 524,288).
	unit := "alpha beta gamma delta epsilon zeta eta theta iota kappa\n"
	lowN, highN := 10000, 60000
	var msgs []Message
	var inputEst int
	for lowN <= highN {
		mid := (lowN + highN) / 2
		cand := []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: strings.Repeat(unit, mid)}}}}
		est := ContextTokens("sys", nil, cand)
		msgs, inputEst = cand, est
		if est < targetInput-64 {
			lowN = mid + 1
		} else if est > targetInput+64 {
			highN = mid - 1
		} else {
			break
		}
	}
	if inputEst < targetInput-500 || inputEst > targetInput+500 {
		t.Fatalf("calibration failed: inputEst=%d want ~%d", inputEst, targetInput)
	}

	model524k := Model{
		ID:                "deepseek-flash",
		ContextWindow:     window524k,
		MaxOutput:         65536,
		Reasoning:         true,
		ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "xhigh": "xhigh", "max": "max"},
	}
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", model524k).(*anthropicClient)

	for _, effort := range []string{"xhigh", "max", "high"} {
		t.Run("95pct_524k_"+effort, func(t *testing.T) {
			wire, err := c.buildRequest(Request{
				Model:     model524k.ID,
				System:    "sys",
				Reasoning: effort,
				MaxTokens: 64000,
				Messages:  msgs,
			})
			if err != nil {
				t.Fatalf("buildRequest(%s): %v", effort, err)
			}
			if inputEst+wire.MaxTokens > window524k-wantPad524k {
				t.Fatalf("safety pad violated: inputEst(%d) + max_tokens(%d) = %d > %d (window %d - pad %d)",
					inputEst, wire.MaxTokens, inputEst+wire.MaxTokens, window524k-wantPad524k, window524k, wantPad524k)
			}
			if wire.Thinking == nil || wire.Thinking.Type != "enabled" {
				t.Fatalf("expected thinking enabled at 95%% of 524k, got %+v", wire.Thinking)
			}
			visibleHeadroom := wire.MaxTokens - wire.Thinking.BudgetTokens
			if visibleHeadroom < 2048 {
				t.Fatalf("thinking starved visible output: max_tokens=%d budget_tokens=%d visible=%d (want >= 2048)",
					wire.MaxTokens, wire.Thinking.BudgetTokens, visibleHeadroom)
			}
			if wire.OutputConfig == nil || wire.OutputConfig.Effort != effort {
				t.Fatalf("OutputConfig = %+v, want %q", wire.OutputConfig, effort)
			}
		})
	}

	t.Run("observed_live_warm_fork_11311_never_starves_to_1", func(t *testing.T) {
		wire, err := c.buildRequest(Request{
			Model:     model524k.ID,
			System:    "sys",
			Reasoning: "high",
			MaxTokens: 11311,
			Messages:  msgs,
		})
		if err != nil {
			t.Fatalf("buildRequest(11311): %v", err)
		}
		if wire.MaxTokens != 11311 {
			t.Fatalf("MaxTokens = %d, want 11311", wire.MaxTokens)
		}
		if wire.Thinking == nil || wire.Thinking.Type != "enabled" {
			t.Fatalf("expected thinking enabled at maxTok=11311, got %+v", wire.Thinking)
		}
		visible := wire.MaxTokens - wire.Thinking.BudgetTokens
		if visible < 2048 {
			t.Fatalf("visible headroom = %d (max=%d budget=%d), want >= 2048", visible, wire.MaxTokens, wire.Thinking.BudgetTokens)
		}
	})

	t.Run("near_ceiling_maxTok_under_2048_disables_thinking_cleanly", func(t *testing.T) {
		for _, remaining := range []int{1025, 1500, 2047} {
			nearCeilingModel := model524k
			nearCeilingModel.ContextWindow = inputEst + wantPad524k + remaining
			// Ensure safetyPad on this ~500k window matches expected scaling.
			pad := max(anthropicInputSafetyPad, min(anthropicMaxInputSafetyPad, nearCeilingModel.ContextWindow/256))
			nearCeilingModel.ContextWindow = inputEst + pad + remaining
			pad = max(anthropicInputSafetyPad, min(anthropicMaxInputSafetyPad, nearCeilingModel.ContextWindow/256))
			nearCeilingModel.ContextWindow = inputEst + pad + remaining

			nc := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", nearCeilingModel).(*anthropicClient)
			wire, err := nc.buildRequest(Request{
				Model:     nearCeilingModel.ID,
				System:    "sys",
				Reasoning: "xhigh",
				MaxTokens: 64000,
				Messages:  msgs,
			})
			if err != nil {
				t.Fatalf("remaining=%d: unexpected error: %v", remaining, err)
			}
			if wire.MaxTokens != remaining {
				t.Fatalf("remaining=%d: MaxTokens=%d", remaining, wire.MaxTokens)
			}
			if wire.Thinking == nil || wire.Thinking.Type != "disabled" || wire.Thinking.BudgetTokens != 0 {
				t.Fatalf("remaining=%d: expected thinking disabled cleanly, got %+v", remaining, wire.Thinking)
			}
			if wire.OutputConfig != nil {
				t.Fatalf("remaining=%d: expected nil OutputConfig when thinking disabled, got %+v", remaining, wire.OutputConfig)
			}
		}
	})

	t.Run("exact_2048_ceiling_enables_thinking_with_1024_visible_reserve", func(t *testing.T) {
		m2048 := model524k
		pad := max(anthropicInputSafetyPad, min(anthropicMaxInputSafetyPad, (inputEst+4096)/256))
		m2048.ContextWindow = inputEst + pad + 2048
		pad = max(anthropicInputSafetyPad, min(anthropicMaxInputSafetyPad, m2048.ContextWindow/256))
		m2048.ContextWindow = inputEst + pad + 2048

		nc := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", m2048).(*anthropicClient)
		wire, err := nc.buildRequest(Request{
			Model:     m2048.ID,
			System:    "sys",
			Reasoning: "xhigh",
			MaxTokens: 64000,
			Messages:  msgs,
		})
		if err != nil {
			t.Fatalf("unexpected error at 2048 ceiling: %v", err)
		}
		if wire.MaxTokens != 2048 {
			t.Fatalf("MaxTokens = %d, want 2048", wire.MaxTokens)
		}
		if wire.Thinking == nil || wire.Thinking.Type != "enabled" || wire.Thinking.BudgetTokens != 1024 {
			t.Fatalf("Thinking = %+v, want enabled/1024 (leaving 1024 visible)", wire.Thinking)
		}
	})
}
