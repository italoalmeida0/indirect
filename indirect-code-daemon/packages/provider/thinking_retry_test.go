package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAnthropicInterleavedThinkingSignatureCaptureAndReplay(t *testing.T) {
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
		write("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":20}}}\n\n")
		// Block 0: thinking + split signature_delta
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step 1 \"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_part1_\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_part2\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		// Block 1: tool_use
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		// Block 2: interleaved second thinking block with its own signature
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step 2 verify\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_second\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n")
		// Block 3: visible text
		write("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":3,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":3,\"delta\":{\"type\":\"text_delta\",\"text\":\"Calling read now.\"}}\n\n")
		write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":3}\n\n")
		write("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":14}}\n\n")
		write("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	c := NewAnthropic("k", srv.URL)
	evs, err := c.Stream(context.Background(), Request{Model: "claude-sonnet-4-6"})
	if err != nil {
		t.Fatal(err)
	}
	var done EventDone
	var reasoningStream string
	for ev := range evs {
		switch e := ev.(type) {
		case EventReasoningDelta:
			reasoningStream += e.Delta
		case EventDone:
			done = e
		}
	}
	if reasoningStream != "step 1 planstep 2 verify" {
		t.Fatalf("reasoningStream=%q", reasoningStream)
	}
	if len(done.Message.Content) != 4 {
		t.Fatalf("expected 4 interleaved content blocks, got %d: %+v", len(done.Message.Content), done.Message.Content)
	}
	rb0, ok := done.Message.Content[0].(ReasoningBlock)
	if !ok || rb0.Summary != "step 1 plan" || rb0.Signature != "sig_part1_sig_part2" || rb0.SourceModel != "claude-sonnet-4-6" {
		t.Fatalf("block 0 wrong: %+v", done.Message.Content[0])
	}
	if tc1, ok := done.Message.Content[1].(ToolCallBlock); !ok || tc1.ID != "tu_1" {
		t.Fatalf("block 1 wrong: %+v", done.Message.Content[1])
	}
	rb2, ok := done.Message.Content[2].(ReasoningBlock)
	if !ok || rb2.Summary != "step 2 verify" || rb2.Signature != "sig_second" || rb2.SourceModel != "claude-sonnet-4-6" {
		t.Fatalf("block 2 wrong: %+v", done.Message.Content[2])
	}
	if tb3, ok := done.Message.Content[3].(TextBlock); !ok || tb3.Text != "Calling read now." {
		t.Fatalf("block 3 wrong: %+v", done.Message.Content[3])
	}

	// Same-model replay must emit both signed thinking blocks verbatim in position.
	ac := c.(*anthropicClient)
	history := []Message{
		{Role: RoleUser, Content: []Content{TextBlock{Text: "check a.go"}}},
		done.Message,
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "tu_1", Content: []Content{TextBlock{Text: "package main"}}}}},
	}
	wireSame, err := ac.buildRequest(Request{Model: "claude-sonnet-4-6", Messages: history})
	if err != nil {
		t.Fatal(err)
	}
	rawSame, _ := json.Marshal(wireSame.Messages[1].Content)
	var sameBlocks []struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
		ID        string `json:"id"`
		Text      string `json:"text"`
	}
	if err := json.Unmarshal(rawSame, &sameBlocks); err != nil {
		t.Fatal(err)
	}
	if len(sameBlocks) != 4 {
		t.Fatalf("same-model replay blocks=%s", rawSame)
	}
	if sameBlocks[0].Type != "thinking" || sameBlocks[0].Thinking != "step 1 plan" || sameBlocks[0].Signature != "sig_part1_sig_part2" {
		t.Fatalf("same-model block 0=%+v", sameBlocks[0])
	}
	if sameBlocks[1].Type != "tool_use" || sameBlocks[1].ID != "tu_1" {
		t.Fatalf("same-model block 1=%+v", sameBlocks[1])
	}
	if sameBlocks[2].Type != "thinking" || sameBlocks[2].Thinking != "step 2 verify" || sameBlocks[2].Signature != "sig_second" {
		t.Fatalf("same-model block 2=%+v", sameBlocks[2])
	}
	if sameBlocks[3].Type != "text" || sameBlocks[3].Text != "Calling read now." {
		t.Fatalf("same-model block 3=%+v", sameBlocks[3])
	}

	// Cross-model switch MUST strip thinking and redacted_thinking blocks from the foreign model.
	historyWithRedacted := append([]Message(nil), history...)
	historyWithRedacted[1].Content = append(
		[]Content{ReasoningBlock{Encrypted: "opaque-blob", SourceModel: "claude-sonnet-4-6"}},
		historyWithRedacted[1].Content...,
	)
	wireCross, err := ac.buildRequest(Request{Model: "claude-opus-4-6", Messages: historyWithRedacted})
	if err != nil {
		t.Fatal(err)
	}
	rawCross, _ := json.Marshal(wireCross.Messages[1].Content)
	if strings.Contains(string(rawCross), `"thinking"`) || strings.Contains(string(rawCross), `"redacted_thinking"`) || strings.Contains(string(rawCross), `"signature"`) {
		t.Fatalf("cross-model switch leaked foreign thinking blocks: %s", rawCross)
	}
	if !strings.Contains(string(rawCross), `"tool_use"`) || !strings.Contains(string(rawCross), "Calling read now.") {
		t.Fatalf("cross-model switch lost visible/tool content: %s", rawCross)
	}
}

func TestAnthropicUnsignedThinkingReplayOnlyForSupportedModels(t *testing.T) {
	t.Parallel()
	msgWithUnsigned := []Message{
		{Role: RoleUser, Content: []Content{TextBlock{Text: "check"}}},
		{Role: RoleAssistant, Content: []Content{
			ReasoningBlock{Summary: "inspect files first", SourceModel: "deepseek-flash"},
			ToolCallBlock{ID: "tc1", Name: "read", Arguments: json.RawMessage(`{"path":"x"}`)},
		}},
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "tc1", Content: []Content{TextBlock{Text: "ok"}}}}},
	}

	// Same-model DeepSeek replays unsigned thinking so gateway translates it to reasoning_content.
	dc := NewGatewayAnthropic("k", "http://gw/anthropic/v1", Model{ID: "deepseek-flash", ContextWindow: 128000, MaxOutput: 8192}).(*anthropicClient)
	wireDS, err := dc.buildRequest(Request{Model: "deepseek-flash", Messages: msgWithUnsigned})
	if err != nil {
		t.Fatal(err)
	}
	rawDS, _ := json.Marshal(wireDS.Messages[1].Content)
	if !strings.Contains(string(rawDS), `"type":"thinking","thinking":"inspect files first"`) {
		t.Fatalf("deepseek-flash must replay unsigned thinking block: %s", rawDS)
	}
	if strings.Contains(string(rawDS), `"signature"`) {
		t.Fatalf("unsigned deepseek thinking must not invent a signature: %s", rawDS)
	}

	// Claude must NEVER emit unsigned thinking blocks (even when SourceModel matches or is empty).
	cc := NewGatewayAnthropic("k", "http://gw/anthropic/v1", Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}).(*anthropicClient)
	msgClaudeUnsigned := []Message{
		{Role: RoleUser, Content: []Content{TextBlock{Text: "check"}}},
		{Role: RoleAssistant, Content: []Content{
			ReasoningBlock{Summary: "unsigned thought", SourceModel: "claude-sonnet-4-6"},
			TextBlock{Text: "answer"},
		}},
	}
	wireClaude, err := cc.buildRequest(Request{Model: "claude-sonnet-4-6", Messages: msgClaudeUnsigned})
	if err != nil {
		t.Fatal(err)
	}
	rawClaude, _ := json.Marshal(wireClaude.Messages[1].Content)
	if strings.Contains(string(rawClaude), `"thinking"`) {
		t.Fatalf("claude must never emit unsigned thinking block: %s", rawClaude)
	}
}

func TestAnthropicAdaptiveEffortWithoutConflictingBudgetTokens(t *testing.T) {
	t.Parallel()
	adaptiveModel := Model{
		ID:            "claude-sonnet-4-6",
		Reasoning:     true,
		ContextWindow: 200000,
		MaxOutput:     64000,
	}
	c := NewGatewayAnthropic("k", "http://gw/anthropic/v1", adaptiveModel).(*anthropicClient)
	wire, body, err := c.BuildWireRequest(Request{
		Model:     "claude-sonnet-4-6",
		Reasoning: "high",
		MaxTokens: 16000,
		Messages:  []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "solve"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := wire.(*anthRequest)
	if req.Thinking == nil || req.Thinking.Type != "adaptive" || req.Thinking.BudgetTokens != 0 {
		t.Fatalf("adaptive Claude 4.6 must emit adaptive without budget_tokens: %+v", req.Thinking)
	}
	if req.OutputConfig == nil || req.OutputConfig.Effort != "high" {
		t.Fatalf("adaptive Claude 4.6 missing output_config.effort=high: %+v", req.OutputConfig)
	}
	if strings.Contains(string(body), `"budget_tokens"`) {
		t.Fatalf("adaptive Claude 4.6 JSON must omit budget_tokens: %s", body)
	}

	// Manual Claude 4.5 keeps budget_tokens for backwards compatibility.
	manualModel := Model{
		ID:            "claude-sonnet-4-5",
		Reasoning:     true,
		ContextWindow: 200000,
		MaxOutput:     64000,
	}
	mc := NewGatewayAnthropic("k", "http://gw/anthropic/v1", manualModel).(*anthropicClient)
	manualWire, manualBody, err := mc.BuildWireRequest(Request{
		Model:     "claude-sonnet-4-5",
		Reasoning: "high",
		MaxTokens: 16000,
		Messages:  []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "solve"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mreq := manualWire.(*anthRequest)
	if mreq.Thinking == nil || mreq.Thinking.Type != "enabled" || mreq.Thinking.BudgetTokens <= 0 {
		t.Fatalf("manual Claude 4.5 must keep budget_tokens: %+v (%s)", mreq.Thinking, manualBody)
	}
}

func TestAnthropicNoCacheCacheKeyAndSystemDynamic(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("k", "http://gw/anthropic/v1", Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}).(*anthropicClient)
	baseMsgs := []Message{
		{
			Role:    RoleUser,
			Content: []Content{TextBlock{Text: "compacted"}},
			Meta:    map[string]string{"compaction": "true", "compaction_last_block": "true"},
		},
		{Role: RoleAssistant, Content: []Content{TextBlock{Text: "ok"}}},
		{Role: RoleUser, Content: []Content{TextBlock{Text: "next"}}},
	}
	tools := []Tool{{Name: "read", Description: "read file", Schema: json.RawMessage(`{"type":"object"}`)}}

	// NoCache omits every cache_control breakpoint and metadata.
	_, noCacheBody, err := c.BuildWireRequest(Request{
		Model:         "claude-sonnet-4-6",
		System:        "static rules",
		SystemDynamic: "cwd: /tmp/a",
		Messages:      baseMsgs,
		Tools:         tools,
		SessionID:     "sess_1",
		CacheKey:      "swarm_root",
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(noCacheBody), `"cache_control"`) {
		t.Fatalf("NoCache=true must omit all cache_control breakpoints: %s", noCacheBody)
	}
	if strings.Contains(string(noCacheBody), `"metadata"`) {
		t.Fatalf("NoCache=true must omit metadata cache scoping: %s", noCacheBody)
	}

	// CacheKey takes precedence over SessionID, and SystemDynamic rides a second uncached system block.
	wireCached, cachedBody, err := c.BuildWireRequest(Request{
		Model:         "claude-sonnet-4-6",
		System:        "static rules",
		SystemDynamic: "cwd: /tmp/a",
		Messages:      baseMsgs,
		Tools:         tools,
		SessionID:     "sess_1",
		CacheKey:      "swarm_root",
	})
	if err != nil {
		t.Fatal(err)
	}
	reqCached := wireCached.(*anthRequest)
	if reqCached.Metadata == nil || reqCached.Metadata.UserID != "swarm_root" {
		t.Fatalf("expected CacheKey swarm_root in metadata.user_id, got %+v", reqCached.Metadata)
	}
	sysBlocks, ok := reqCached.System.([]anthSystemBlock)
	if !ok || len(sysBlocks) != 2 {
		t.Fatalf("expected 2 system blocks (static + dynamic), got %+v", reqCached.System)
	}
	if sysBlocks[0].CacheControl == nil || sysBlocks[0].CacheControl.Type != "ephemeral" {
		t.Fatalf("static system block 0 must carry cache_control: %+v", sysBlocks[0])
	}
	if sysBlocks[1].CacheControl != nil {
		t.Fatalf("dynamic system block 1 must NOT carry extra cache_control: %+v", sysBlocks[1])
	}
	if gotCC := strings.Count(string(cachedBody), `"cache_control"`); gotCC != 4 {
		t.Fatalf("expected exactly 4 cache_control breakpoints, got %d:\n%s", gotCC, cachedBody)
	}

	// Without CacheKey, SessionID is used for cache scoping.
	wireSess, err := c.buildRequest(Request{
		Model:     "claude-sonnet-4-6",
		SessionID: "sess_fallback",
		Messages:  []Message{{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if wireSess.Metadata == nil || wireSess.Metadata.UserID != "sess_fallback" {
		t.Fatalf("expected SessionID fallback in metadata.user_id, got %+v", wireSess.Metadata)
	}
}

func TestAnthropicStripsImagesFromIsErrorToolResults(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("k", "http://gw/anthropic/v1", Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}).(*anthropicClient)
	wire, body, err := c.BuildWireRequest(Request{
		Model: "claude-sonnet-4-6",
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "read images"}}},
			{Role: RoleAssistant, Content: []Content{
				ToolCallBlock{ID: "tc_ok", Name: "read", Arguments: json.RawMessage(`{"path":"ok.png"}`)},
				ToolCallBlock{ID: "tc_err", Name: "read", Arguments: json.RawMessage(`{"path":"bad.png"}`)},
				ToolCallBlock{ID: "tc_err_only", Name: "read", Arguments: json.RawMessage(`{"path":"bad2.png"}`)},
			}},
			{Role: RoleTool, Content: []Content{
				ToolResultBlock{
					CallID:  "tc_ok",
					IsError: false,
					Content: []Content{
						TextBlock{Text: "loaded ok"},
						ImageBlock{MimeType: "image/png", Data: []byte{1, 2, 3}},
					},
				},
				ToolResultBlock{
					CallID:  "tc_err",
					IsError: true,
					Content: []Content{
						TextBlock{Text: "failed to decode"},
						ImageBlock{MimeType: "image/png", Data: []byte{4, 5, 6}, SourcePath: "bad.png"},
					},
				},
				ToolResultBlock{
					CallID:  "tc_err_only",
					IsError: true,
					Content: []Content{
						ImageBlock{MimeType: "image/png", Data: []byte{7, 8, 9}},
					},
				},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := wire.(*anthRequest)
	blocks := req.Messages[2].Content.([]interface{})
	if len(blocks) != 3 {
		t.Fatalf("expected 3 tool_result blocks, got %d", len(blocks))
	}
	okRaw, _ := json.Marshal(blocks[0])
	if !strings.Contains(string(okRaw), `"type":"image"`) {
		t.Fatalf("non-error tool_result must retain its image: %s", okRaw)
	}
	errRaw, _ := json.Marshal(blocks[1])
	if strings.Contains(string(errRaw), `"type":"image"`) {
		t.Fatalf("is_error tool_result must NEVER include image blocks: %s", errRaw)
	}
	if !strings.Contains(string(errRaw), "failed to decode") || !strings.Contains(string(errRaw), "image omitted from error tool_result: bad.png") {
		t.Fatalf("is_error tool_result missing error text or omission note: %s", errRaw)
	}
	errOnlyRaw, _ := json.Marshal(blocks[2])
	if strings.Contains(string(errOnlyRaw), `"type":"image"`) || !strings.Contains(string(errOnlyRaw), "[image omitted from error tool_result]") {
		t.Fatalf("image-only is_error tool_result must collapse to omission note: %s", errOnlyRaw)
	}
	_ = body
}

func TestAnthropicBufferUntilProvenEmptyAndPreContentDropRetry(t *testing.T) {
	prevBackoff := emptyStreamRetryBackoff
	emptyStreamRetryBackoff = func(int) time.Duration { return time.Millisecond }
	defer func() { emptyStreamRetryBackoff = prevBackoff }()

	t.Run("retries_empty_stop_and_whitespace_only_and_sums_usage", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch n {
			case 1:
				// Clean StopEnd with zero content
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n"))
				_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":0}}\n\n"))
				_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			case 2:
				// Clean StopEnd with whitespace-only delta (must stay buffered and not leak!)
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"   \\n\"}}\n\n"))
				_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"))
				_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			default:
				// Attempt 3 succeeds with leading whitespace + real text
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":10}}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" \"}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello!\"}}\n\n"))
				_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n"))
				_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			}
		}))
		defer srv.Close()

		c := NewAnthropic("k", srv.URL)
		evs, err := c.Stream(context.Background(), Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		var starts int
		var streamed strings.Builder
		var usage Usage
		var done EventDone
		for ev := range evs {
			switch e := ev.(type) {
			case EventStart:
				starts++
			case EventTextDelta:
				streamed.WriteString(e.Delta)
			case EventUsage:
				usage = e.Usage
			case EventDone:
				done = e
			}
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts=%d want 3", attempts.Load())
		}
		if starts != 1 {
			t.Fatalf("EventStart emitted %d times, want 1", starts)
		}
		if streamed.String() != " Hello!" {
			t.Fatalf("streamed text=%q want %q (attempt 2 whitespace must not leak)", streamed.String(), " Hello!")
		}
		if done.Stop != StopEnd || done.Err != nil {
			t.Fatalf("done=%+v", done)
		}
		if usage.InputTokens != 30 || usage.OutputTokens != 5 {
			t.Fatalf("summed usage=%+v want in=30 out=5", usage)
		}
	})

	t.Run("retries_pre_content_drop_and_transient_sse_error", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch n {
			case 1:
				// Drops immediately after message_start before any content
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":5}}}\n\n"))
			case 2:
				// Transient overloaded_error before any content
				_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"))
			default:
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":5}}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
				_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Recovered\"}}\n\n"))
				_, _ = w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"))
				_, _ = w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			}
		}))
		defer srv.Close()

		c := NewAnthropic("k", srv.URL)
		evs, err := c.Stream(context.Background(), Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		var text string
		var done EventDone
		for ev := range evs {
			switch e := ev.(type) {
			case EventTextDelta:
				text += e.Delta
			case EventDone:
				done = e
			}
		}
		if attempts.Load() != 3 || text != "Recovered" || done.Stop != StopEnd || done.Err != nil {
			t.Fatalf("attempts=%d text=%q done=%+v", attempts.Load(), text, done)
		}
	})

	t.Run("does_not_retry_after_content_emitted_or_on_permanent_sse_error", func(t *testing.T) {
		var postHits atomic.Int32
		srvPost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			postHits.Add(1)
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":5}}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"already emitted\"}}\n\n"))
			// Abrupt close without message_stop after emitting real text.
		}))
		defer srvPost.Close()

		evs, err := NewAnthropic("k", srvPost.URL).Stream(context.Background(), Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		var done EventDone
		for ev := range evs {
			if d, ok := ev.(EventDone); ok {
				done = d
			}
		}
		if postHits.Load() != 1 || done.Stop != StopError {
			t.Fatalf("post-content drop must never retry: hits=%d done=%+v", postHits.Load(), done)
		}

		var permHits atomic.Int32
		srvPerm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			permHits.Add(1)
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"bad param\"}}\n\n"))
		}))
		defer srvPerm.Close()

		evs2, err := NewAnthropic("k", srvPerm.URL).Stream(context.Background(), Request{Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		var done2 EventDone
		for ev := range evs2 {
			if d, ok := ev.(EventDone); ok {
				done2 = d
			}
		}
		if permHits.Load() != 1 || done2.Stop != StopError {
			t.Fatalf("permanent SSE error must not retry: hits=%d done=%+v", permHits.Load(), done2)
		}
	})
}
