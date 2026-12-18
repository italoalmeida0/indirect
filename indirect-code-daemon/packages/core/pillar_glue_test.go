package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

type captureReqClient struct {
	mu       sync.Mutex
	requests []provider.Request
	reply    string
	toolCall *provider.ToolCallBlock
}

func (c *captureReqClient) Name() string { return "anthropic" }

func (c *captureReqClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	ch := make(chan provider.Event, 4)
	go func() {
		defer close(ch)
		ch <- provider.EventStart{Model: req.Model, Provider: "anthropic"}
		var content []provider.Content
		stop := provider.StopEnd
		if c.toolCall != nil {
			tc := *c.toolCall
			content = append(content, tc)
			stop = provider.StopToolUse
		} else {
			txt := c.reply
			if txt == "" {
				txt = "## Goal\nSummary of conversation.\n\n## Decisions\n- Kept cache warm."
			}
			ch <- provider.EventTextDelta{Delta: txt}
			content = append(content, provider.TextBlock{Text: txt})
		}
		ch <- provider.EventDone{
			Stop:    stop,
			Message: provider.Message{Role: provider.RoleAssistant, Content: content},
		}
	}()
	return ch, nil
}

func TestPillarGlueCacheKeySystemDynamicAndNoCache(t *testing.T) {
	t.Parallel()
	// 1. Main agent turn propagates CacheKey, System, and SystemDynamic, with NoCache=false.
	client := &captureReqClient{reply: "done"}
	a := NewAgent(client, "claude-sonnet-4-6", "STATIC_PROTOCOL", nil)
	a.SystemDynamic = "Working Directory: /ws/alpha\n"
	a.SessionID = "sess_child_1"
	a.CacheKey = "sess_root_1"
	a.MaxTokens = 8192

	if err := a.Prompt(context.Background(), "hello", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if len(client.requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(client.requests))
	}
	req := client.requests[0]
	if req.System != "STATIC_PROTOCOL" {
		t.Fatalf("req.System = %q, want STATIC_PROTOCOL", req.System)
	}
	if req.SystemDynamic != "Working Directory: /ws/alpha\n" {
		t.Fatalf("req.SystemDynamic = %q", req.SystemDynamic)
	}
	if req.CacheKey != "sess_root_1" {
		t.Fatalf("req.CacheKey = %q, want sess_root_1", req.CacheKey)
	}
	if req.NoCache {
		t.Fatal("main turn request must never set NoCache=true")
	}

	// ContextSnapshot includes both System and SystemDynamic for accurate token accounting.
	snapSys, _, _ := a.ContextSnapshot()
	if !strings.Contains(snapSys, "STATIC_PROTOCOL") || !strings.Contains(snapSys, "/ws/alpha") {
		t.Fatalf("ContextSnapshot must combine static+dynamic system, got %q", snapSys)
	}

	// 2. Warm-fork compaction preserves System, SystemDynamic, CacheKey, and keeps NoCache=false!
	warmClient := &captureReqClient{reply: "Warm fork summary."}
	a.Client = warmClient
	_, _, _, err := a.runWarmPrefixDirective(context.Background(), "Summarize now", nil, nil, nil)
	if err != nil {
		t.Fatalf("runWarmPrefixDirective failed: %v", err)
	}
	if len(warmClient.requests) != 1 {
		t.Fatalf("expected 1 warm-fork request, got %d", len(warmClient.requests))
	}
	wreq := warmClient.requests[0]
	if wreq.NoCache {
		t.Fatal("warm-fork compaction MUST NEVER set NoCache=true")
	}
	if wreq.System != "STATIC_PROTOCOL" || wreq.SystemDynamic != "Working Directory: /ws/alpha\n" {
		t.Fatalf("warm-fork lost System/SystemDynamic: sys=%q dyn=%q", wreq.System, wreq.SystemDynamic)
	}
	if wreq.CacheKey != "sess_root_1" {
		t.Fatalf("warm-fork CacheKey = %q, want sess_root_1", wreq.CacheKey)
	}

	// 3. Standalone runSummarizer MUST set NoCache=true and pass CacheKey.
	sumClient := &captureReqClient{
		toolCall: &provider.ToolCallBlock{
			ID:        "tc_sum_1",
			Name:      submitCompactionSummaryToolName,
			Arguments: json.RawMessage(`{"summary":"Standalone summary content."}`),
		},
	}
	a.Client = sumClient
	if _, _, _, err := a.runSummarizer(context.Background(), "summarize this", nil); err != nil {
		t.Fatalf("runSummarizer failed: %v", err)
	}
	if len(sumClient.requests) != 1 {
		t.Fatalf("expected 1 standalone summarizer request, got %d", len(sumClient.requests))
	}
	if !sumClient.requests[0].NoCache {
		t.Fatal("standalone runSummarizer MUST set NoCache=true")
	}
	if sumClient.requests[0].CacheKey != "sess_root_1" {
		t.Fatalf("standalone runSummarizer CacheKey = %q, want sess_root_1", sumClient.requests[0].CacheKey)
	}

	// 4. Vision digest auxiliary call MUST set NoCache=true.
	visClient := &captureReqClient{reply: "- screenshot showing login form"}
	a.Client = visClient
	digest, unsupported := a.transcribeImageViaLLM(context.Background(), provider.ImageBlock{
		MimeType: "image/png",
		Data:     []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a},
	}, nil)
	if unsupported || !strings.Contains(digest, "login form") {
		t.Fatalf("describeImage failed: digest=%q unsupported=%v", digest, unsupported)
	}
	if len(visClient.requests) != 1 || !visClient.requests[0].NoCache {
		t.Fatalf("vision_digest MUST set NoCache=true: reqs=%+v", visClient.requests)
	}
}

func TestToolLoopAtomicitySignedThinkingNeverSplitByCompaction(t *testing.T) {
	t.Parallel()
	signedAsst := func(sig, callID string) provider.Message {
		return provider.Message{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ReasoningBlock{Summary: "thinking", Signature: sig, SourceModel: "claude-sonnet-4-6"},
				provider.ToolCallBlock{ID: callID, Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			},
		}
	}
	toolRes := func(callID string) provider.Message {
		return provider.Message{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{CallID: callID, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("x ", 400)}}},
			},
		}
	}

	msgs := []provider.Message{
		// Turn 1: plain user + assistant (indices 0..1)
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("turn1 ", 80)}}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("reply1 ", 80)}}},
		// Turn 2: active signed-thinking multi-step tool loop (indices 2..6)
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "audit code"}}},
		signedAsst("sig_step1", "c1"),
		toolRes("c1"),
		signedAsst("sig_step2", "c2"),
		toolRes("c2"),
	}

	// Cutting at index 2 (Turn 2 user boundary) is valid.
	if !isPairSafeCut(msgs, 2) {
		t.Fatal("expected cut at Turn 2 user boundary (index 2) to be safe")
	}
	// Cutting anywhere strictly inside Turn 2's signed-thinking tool loop (3, 4, 5, 6) MUST be rejected!
	for _, cut := range []int{3, 4, 5, 6} {
		if isPairSafeCut(msgs, cut) {
			t.Fatalf("isPairSafeCut(%d) = true, want false (inside signed-thinking tool loop)", cut)
		}
		if back := walkBackPairSafe(msgs, cut); back != 2 {
			t.Fatalf("walkBackPairSafe(%d) = %d, want 2 (Turn 2 user boundary)", cut, back)
		}
		if fwd := walkForwardPairSafe(msgs, cut); fwd != len(msgs) {
			t.Fatalf("walkForwardPairSafe(%d) = %d, want %d (past signed-thinking tool loop)", cut, fwd, len(msgs))
		}
	}

	// Even with a tiny keepRecent budget that would normally split Turn 2 at index 5,
	// FindCutPoint must keep the entire active signed-thinking tool loop intact at cut.Index == 2!
	cut := FindCutPoint(msgs, 100)
	if cut.Index != 2 {
		t.Fatalf("FindCutPoint landed at %d (SplitTurn=%v), want 2 so active signed-thinking loop stays atomic", cut.Index, cut.SplitTurn)
	}

	// Contrast: unsigned tool loop (no Signature / Encrypted) still allows split-turn cut at index 5!
	unsignedMsgs := append([]provider.Message(nil), msgs...)
	unsignedMsgs[3] = provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		},
	}
	unsignedMsgs[5] = provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "c2", Name: "read", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		},
	}
	if !isPairSafeCut(unsignedMsgs, 5) {
		t.Fatal("expected unsigned tool loop cut at index 5 to remain pair-safe for split-turn compaction")
	}
}
