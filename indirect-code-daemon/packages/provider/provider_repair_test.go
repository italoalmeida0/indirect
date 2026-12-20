package provider

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestRepairOrphanedToolResultsDropsUnmatchedResults(t *testing.T) {
	t.Parallel()
	msgs := []Message{
		{Role: RoleAssistant, Content: []Content{
			ToolCallBlock{ID: "t1", Name: "read", Arguments: json.RawMessage(`{}`)},
		}},
		{Role: RoleTool, Content: []Content{
			ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "ok"}}},
			ToolResultBlock{CallID: "ghost", Content: []Content{TextBlock{Text: "orphan"}}},
		}},
		// Result whose tool_use never existed, alone in its message:
		// the whole message must disappear, not just the block.
		{Role: RoleTool, Content: []Content{
			ToolResultBlock{CallID: "never-called", Content: []Content{TextBlock{Text: "x"}}},
		}},
	}
	out := RepairOrphanedToolResults(msgs)
	if len(out) != 2 {
		t.Fatalf("want 2 messages (orphan-only message dropped), got %d", len(out))
	}
	tr, ok := out[1].Content[0].(ToolResultBlock)
	if !ok || tr.CallID != "t1" {
		t.Fatalf("only the matched result must survive: %+v", out[1].Content)
	}
	if len(out[1].Content) != 1 {
		t.Errorf("orphan block must be filtered: %+v", out[1].Content)
	}
}

func TestRepairOrphanedToolResultsDropsDuplicateResults(t *testing.T) {
	t.Parallel()
	msgs := []Message{
		{Role: RoleAssistant, Content: []Content{
			ToolCallBlock{ID: "t1", Name: "write", Arguments: json.RawMessage(`{}`)},
		}},
		{Role: RoleTool, Content: []Content{
			ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "first"}}},
			ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "second"}}},
		}},
	}
	out := RepairOrphanedToolResults(msgs)
	if len(out) != 2 {
		t.Fatalf("want 2 messages, got %d", len(out))
	}
	if len(out[1].Content) != 1 {
		t.Fatalf("exactly one result per call id, got %d blocks", len(out[1].Content))
	}
	tr := out[1].Content[0].(ToolResultBlock)
	if first, _ := tr.Content[0].(TextBlock); first.Text != "first" {
		t.Errorf("the FIRST result must win, got %+v", tr.Content[0])
	}
}

func TestRepairOrphanedToolResultsKeepsValidPairsUntouched(t *testing.T) {
	t.Parallel()
	msgs := []Message{
		{Role: RoleUser, Content: []Content{TextBlock{Text: "hi"}}},
		{Role: RoleAssistant, Content: []Content{
			TextBlock{Text: "let me check"},
			ToolCallBlock{ID: "t1", Name: "read", Arguments: json.RawMessage(`{}`)},
		}},
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "ok"}}}}},
	}
	out := RepairOrphanedToolResults(msgs)
	if len(out) != 3 {
		t.Fatalf("valid transcript must pass through, got %d messages", len(out))
	}
	if len(out[1].Content) != 2 || len(out[2].Content) != 1 {
		t.Errorf("blocks must not be reordered or dropped: %+v", out)
	}
}

func TestUsageAddSumsBucketsAndCosts(t *testing.T) {
	t.Parallel()
	a := Usage{
		InputTokens: 10, OutputTokens: 20, ReasoningTokens: 5, ReasoningTokensKnown: true,
		CacheReadTokens: 3, CacheWriteTokens: 4,
		CostUSD: 1.5, CostInputUSD: 0.5, CostCacheUSD: 0.25, CostOutputUSD: 0.75,
	}
	b := Usage{
		InputTokens: 1, OutputTokens: 2, ReasoningTokens: 3, ReasoningTokensKnown: true,
		CacheReadTokens: 1, CacheWriteTokens: 1,
		CostUSD: 0.5, CostInputUSD: 0.1, CostCacheUSD: 0.1, CostOutputUSD: 0.3,
	}
	sum := a.Add(b)
	if sum.InputTokens != 11 || sum.OutputTokens != 22 || sum.ReasoningTokens != 8 {
		t.Errorf("tokens: %+v", sum)
	}
	if sum.CacheReadTokens != 4 || sum.CacheWriteTokens != 5 {
		t.Errorf("cache: %+v", sum)
	}
	if sum.CostUSD != 2.0 || sum.CostInputUSD != 0.6 || sum.CostCacheUSD != 0.35 || sum.CostOutputUSD != 1.05 {
		t.Errorf("costs: %+v", sum)
	}
	// A reasoning total is only known when BOTH sides know theirs.
	if !sum.ReasoningTokensKnown {
		t.Errorf("both sides known must stay known")
	}
	if (a.Add(Usage{})).ReasoningTokensKnown {
		t.Errorf("one unknown side poisons the total (AND semantics)")
	}
}

func TestAnthropicCountToolResultContentShapes(t *testing.T) {
	t.Parallel()
	// Empty result serializes to nothing.
	if got := anthropicCountToolResultContent(nil); got != "" {
		t.Errorf("empty: got %#v want \"\"", got)
	}
	// Single text result unwraps to the bare string.
	got := anthropicCountToolResultContent([]Content{TextBlock{Text: "hello"}})
	if s, ok := got.(string); !ok || s != "hello" {
		t.Errorf("single text: got %#v", got)
	}
	// Multiple blocks stay a list.
	got = anthropicCountToolResultContent([]Content{TextBlock{Text: "a"}, TextBlock{Text: "b"}})
	if list, ok := got.([]any); !ok || len(list) != 2 {
		t.Errorf("multi: got %#v", got)
	}
	// Image block keeps the base64 source shape the counter expects.
	img := ImageBlock{MimeType: "image/png", Data: []byte{1, 2, 3}}
	got = anthropicCountToolResultContent([]Content{img})
	list, ok := got.([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("image: got %#v", got)
	}
	m, ok := list[0].(map[string]any)
	if !ok || m["type"] != "image" {
		t.Fatalf("image map: got %#v", list[0])
	}
	src, ok := m["source"].(map[string]any)
	if !ok || src["type"] != "base64" || src["media_type"] != "image/png" {
		t.Errorf("image source: got %#v", m["source"])
	}
	if raw, ok := src["data"].([]byte); !ok || !bytes.Equal(raw, []byte{1, 2, 3}) {
		t.Errorf("image data: got %#v want []byte{1, 2, 3}", src["data"])
	}
	// Unknown block types are skipped, never crash the counter.
	got = anthropicCountToolResultContent([]Content{ToolCallBlock{ID: "x"}})
	if got != "" {
		t.Errorf("unknown blocks serialize to nothing: got %#v", got)
	}
}

func TestAnthropicHoistsInterleavedToolResultsBeforeUserText(t *testing.T) {
	t.Parallel()
	c := NewGatewayAnthropic("gw_key", "http://gw/anthropic/v1", Model{ID: "m", ContextWindow: 200000, MaxOutput: 8192}).(*anthropicClient)

	req := Request{
		Model:  "m",
		System: "sys",
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "run tools"}}},
			{Role: RoleAssistant, Content: []Content{
				ToolCallBlock{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{"command":"echo 1"}`)},
				ToolCallBlock{ID: "t2", Name: "read", Arguments: json.RawMessage(`{"path":"a.jpg"}`)},
			}},
			// Legacy/corrupt transcript where background_delivery user text split [tool(t1), tool(t2)].
			{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "bg started"}}}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "background job finished"}}, Meta: map[string]string{"background_delivery": "job1"}},
			{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "t2", Content: []Content{TextBlock{Text: "read result"}}}}},
		},
	}

	_, body, err := c.BuildWireRequest(req)
	if err != nil {
		t.Fatalf("BuildWireRequest: %v", err)
	}
	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string            `json:"type"`
				ToolUseID    string            `json:"tool_use_id"`
				Text         string            `json:"text"`
				CacheControl *anthCacheControl `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(parsed.Messages) != 3 {
		t.Fatalf("want 3 Anthropic messages (user, assistant, combined user), got %d", len(parsed.Messages))
	}
	blocks := parsed.Messages[2].Content
	if len(blocks) != 3 {
		t.Fatalf("want 3 blocks in combined user message, got %d: %+v", len(blocks), blocks)
	}
	if blocks[0].Type != "tool_result" || blocks[0].ToolUseID != "t1" {
		t.Fatalf("blocks[0] = %+v, want tool_result(t1)", blocks[0])
	}
	if blocks[1].Type != "tool_result" || blocks[1].ToolUseID != "t2" {
		t.Fatalf("blocks[1] = %+v, want tool_result(t2)", blocks[1])
	}
	if blocks[2].Type != "text" || blocks[2].Text != "background job finished" {
		t.Fatalf("blocks[2] = %+v, want text(background job finished)", blocks[2])
	}
	if blocks[2].CacheControl == nil || blocks[2].CacheControl.Type != "ephemeral" {
		t.Fatalf("expected Breakpoint 4 cache_control on last cacheable user block blocks[2], got %+v", blocks)
	}
	if blocks[0].CacheControl != nil || blocks[1].CacheControl != nil {
		t.Fatalf("unexpected cache_control on earlier blocks: %+v", blocks)
	}

	// Also verify a leading user notice before both tool results plus a trailing non-cacheable summarizer_fork.
	req2 := Request{
		Model:  "m",
		System: "sys",
		Messages: []Message{
			{Role: RoleUser, Content: []Content{TextBlock{Text: "go"}}},
			{Role: RoleAssistant, Content: []Content{
				ToolCallBlock{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{}`)},
				ToolCallBlock{ID: "t2", Name: "read", Arguments: json.RawMessage(`{}`)},
			}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "early notice"}}},
			{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "t1", Content: []Content{TextBlock{Text: "r1"}}}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "mid notice"}}},
			{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "t2", Content: []Content{TextBlock{Text: "r2"}}}}},
			{Role: RoleUser, Content: []Content{TextBlock{Text: "summarize"}}, Meta: map[string]string{"compaction": "summarizer_fork"}},
		},
	}
	_, body2, err := c.BuildWireRequest(req2)
	if err != nil {
		t.Fatalf("BuildWireRequest(req2): %v", err)
	}
	parsed.Messages = nil
	if err := json.Unmarshal(body2, &parsed); err != nil {
		t.Fatalf("unmarshal req2: %v", err)
	}
	b2 := parsed.Messages[2].Content
	if len(b2) != 5 {
		t.Fatalf("want 5 blocks in combined user message, got %d: %+v", len(b2), b2)
	}
	if b2[0].Type != "tool_result" || b2[0].ToolUseID != "t1" ||
		b2[1].Type != "tool_result" || b2[1].ToolUseID != "t2" ||
		b2[2].Type != "text" || b2[2].Text != "early notice" ||
		b2[3].Type != "text" || b2[3].Text != "mid notice" ||
		b2[4].Type != "text" || b2[4].Text != "summarize" {
		t.Fatalf("unexpected block ordering: %+v", b2)
	}
	if b2[3].CacheControl == nil || b2[3].CacheControl.Type != "ephemeral" || b2[4].CacheControl != nil {
		t.Fatalf("cache_control must land on b2[3] (last cacheable block) and stay off summarizer_fork b2[4]: %+v", b2)
	}
}
