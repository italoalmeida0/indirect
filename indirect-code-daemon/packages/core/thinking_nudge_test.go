package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type thinkingScriptStep struct {
	reasoningDelay time.Duration
	afterToolDelay time.Duration
	withReasoning  bool
	toolCalls      []provider.ToolCallBlock
	finalText      string
	stop           provider.StopReason
}

type thinkingStubClient struct {
	mu       sync.Mutex
	steps    []thinkingScriptStep
	requests []provider.Request
	callIdx  int
}

func (c *thinkingStubClient) Name() string { return "thinking-stub" }

func (c *thinkingStubClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := c.callIdx
	c.callIdx++
	reqCopy := req
	reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
	c.requests = append(c.requests, reqCopy)
	var step thinkingScriptStep
	if idx < len(c.steps) {
		step = c.steps[idx]
	} else {
		step = thinkingScriptStep{finalText: "fallback", stop: provider.StopEnd}
	}
	c.mu.Unlock()

	out := make(chan provider.Event, 16)
	go func() {
		defer close(out)
		out <- provider.EventStart{Provider: "thinking-stub", Model: req.Model}

		var content []provider.Content
		if step.withReasoning {
			out <- provider.EventReasoningDelta{Delta: "analyzing step..."}
			if step.reasoningDelay > 0 {
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(step.reasoningDelay):
				}
			}
			content = append(content, provider.ReasoningBlock{Summary: "analyzing step..."})
		}

		for _, tc := range step.toolCalls {
			out <- provider.EventToolStart{ID: tc.ID, Name: tc.Name}
			if step.afterToolDelay > 0 {
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(step.afterToolDelay):
				}
			}
			args := tc.Arguments
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			out <- provider.EventToolArgs{ID: tc.ID, Delta: string(args)}
			out <- provider.EventToolEnd{ID: tc.ID}
			tcCopy := tc
			tcCopy.Arguments = args
			content = append(content, tcCopy)
		}

		if step.finalText != "" {
			out <- provider.EventTextDelta{Delta: step.finalText}
			content = append(content, provider.TextBlock{Text: step.finalText})
		}

		stop := step.stop
		if stop == "" {
			if len(step.toolCalls) > 0 {
				stop = provider.StopToolUse
			} else {
				stop = provider.StopEnd
			}
		}
		out <- provider.EventDone{
			Stop: stop,
			Message: provider.Message{
				Role:    provider.RoleAssistant,
				Content: content,
			},
		}
	}()
	return out, nil
}

func countThinkingNudges(msgs []provider.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == provider.RoleUser && extractText(m) == LongThinkingNudgeText {
			n++
		}
	}
	return n
}

func assertNoSplitToolPairs(t *testing.T, label string, msgs []provider.Message) {
	t.Helper()
	for i, m := range msgs {
		if m.Role != provider.RoleAssistant {
			continue
		}
		var callIDs []string
		for _, c := range m.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok && !tc.Server {
				callIDs = append(callIDs, tc.ID)
			}
		}
		if len(callIDs) == 0 {
			continue
		}
		matched := map[string]bool{}
		j := i + 1
		for j < len(msgs) && msgs[j].Role == provider.RoleTool {
			for _, c := range msgs[j].Content {
				if tr, ok := c.(provider.ToolResultBlock); ok {
					matched[tr.CallID] = true
				}
			}
			j++
		}
		for _, id := range callIDs {
			if !matched[id] {
				t.Fatalf("%s: assistant msg[%d] tool_use %q is split or missing immediate RoleTool result (next role after tool block: index %d/%d)", label, i, id, j, len(msgs))
			}
		}
	}
}

func TestLongThinkingNudgeDefaults(t *testing.T) {
	t.Parallel()
	if DefaultLongThinkingNudgeAfter != 2*time.Minute {
		t.Fatalf("DefaultLongThinkingNudgeAfter = %v, want 2m0s", DefaultLongThinkingNudgeAfter)
	}
	if DefaultCumulativeThinkingNudgeAfter != 5*time.Minute {
		t.Fatalf("DefaultCumulativeThinkingNudgeAfter = %v, want 5m0s", DefaultCumulativeThinkingNudgeAfter)
	}
	wantText := "<system-reminder>\nMinimize thinking tokens. Reason only as much as necessary. Do not loop, re-evaluate correct ideas, or generate long theoretical discussions. Prefer action and verification over endless deliberation. Be concise in both thinking and final response.\n</system-reminder>"
	if LongThinkingNudgeText != wantText {
		t.Fatalf("LongThinkingNudgeText mismatch:\ngot:  %q\nwant: %q", LongThinkingNudgeText, wantText)
	}
	wantCumText := "<system-reminder>\nMinimize thinking tokens. You have accumulated substantial thinking time in this turn. Reason only as much as necessary — do not re-plan settled work or over-deliberate trivial commands. Prefer decisive action, writing deliverables, and concrete verification.\n</system-reminder>"
	if CumulativeThinkingNudgeText != wantCumText {
		t.Fatalf("CumulativeThinkingNudgeText mismatch:\ngot:  %q\nwant: %q", CumulativeThinkingNudgeText, wantCumText)
	}
	a := NewAgent(nil, "m", "sys", Registry{})
	if got := a.longThinkingThreshold(); got != 2*time.Minute {
		t.Fatalf("zero LongThinkingNudgeAfter resolved to %v, want 2m0s", got)
	}
	if got := a.cumulativeThinkingThreshold(); got != 5*time.Minute {
		t.Fatalf("zero CumulativeThinkingNudgeAfter resolved to %v, want 5m0s", got)
	}
	a.LongThinkingNudgeAfter = 90 * time.Second
	a.CumulativeThinkingNudgeAfter = 3 * time.Minute
	if got := a.longThinkingThreshold(); got != 90*time.Second {
		t.Fatalf("custom LongThinkingNudgeAfter resolved to %v, want 1m30s", got)
	}
	if got := a.cumulativeThinkingThreshold(); got != 3*time.Minute {
		t.Fatalf("custom CumulativeThinkingNudgeAfter resolved to %v, want 3m0s", got)
	}
	a.CumulativeThinkingNudgeAfter = -1
	if got := a.cumulativeThinkingThreshold(); got >= 0 {
		t.Fatalf("negative CumulativeThinkingNudgeAfter resolved to %v, want < 0", got)
	}
}

func TestLongThinkingNudgeToolLoop(t *testing.T) {
	t.Parallel()
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			// Step 1: slow thinking (>= 35ms) -> tool call c1
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				toolCalls:      []provider.ToolCallBlock{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"1"}`)}},
			},
			// Step 2: fast thinking (< 35ms) -> tool call c2
			{
				withReasoning:  true,
				reasoningDelay: 0,
				toolCalls:      []provider.ToolCallBlock{{ID: "c2", Name: "bash", Arguments: json.RawMessage(`{"cmd":"2"}`)}},
			},
			// Step 3: slow thinking (>= 35ms) again -> tool call c3
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				toolCalls:      []provider.ToolCallBlock{{ID: "c3", Name: "bash", Arguments: json.RawMessage(`{"cmd":"3"}`)}},
			},
			// Step 4: fast final answer
			{
				withReasoning: true,
				finalText:     "all done",
				stop:          provider.StopEnd,
			},
		},
	}

	a := NewAgent(client, "test-model", "system", NewRegistry(&dummyTool{name: "bash"}))
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	if err := a.Prompt(context.Background(), "start task", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}

	if len(client.requests) != 4 {
		t.Fatalf("provider calls = %d, want 4", len(client.requests))
	}

	// Step 1 request: initial user prompt only, no reminder.
	req1 := client.requests[0].Messages
	if got := countThinkingNudges(req1); got != 0 {
		t.Fatalf("req1 thinking nudges = %d, want 0", got)
	}

	// Step 2 request: [User("start task"), Assistant(c1), Tool(r1), User(LongThinkingNudgeText)].
	req2 := client.requests[1].Messages
	assertNoSplitToolPairs(t, "req2", req2)
	if len(req2) != 4 {
		t.Fatalf("req2 len = %d, want 4 ([user, assistant, tool, thinking_nudge])", len(req2))
	}
	if req2[1].Role != provider.RoleAssistant || req2[2].Role != provider.RoleTool || req2[3].Role != provider.RoleUser {
		t.Fatalf("req2 roles = [%s, %s, %s, %s], want [user, assistant, tool, user]", req2[0].Role, req2[1].Role, req2[2].Role, req2[3].Role)
	}
	if got := extractText(req2[3]); got != LongThinkingNudgeText {
		t.Fatalf("req2[3] text = %q, want %q", got, LongThinkingNudgeText)
	}
	if req2[3].Meta["thinking_nudge"] != "true" {
		t.Fatalf("req2[3] Meta[thinking_nudge] = %q, want %q", req2[3].Meta["thinking_nudge"], "true")
	}
	if req2[3].Meta[MetaHidden] == "true" {
		t.Fatalf("req2[3] must NOT set MetaHidden=true (filterHidden would drop it from provider requests)")
	}
	if _, hasUserText := req2[3].Meta["user_text"]; hasUserText {
		t.Fatalf("req2[3] must not set Meta[user_text]")
	}

	// Step 3 request (after fast Step 2): NO duplicate reminder injected!
	req3 := client.requests[2].Messages
	assertNoSplitToolPairs(t, "req3", req3)
	if len(req3) != 6 {
		t.Fatalf("req3 len = %d, want 6 (fast step 2 must not re-inject reminder)", len(req3))
	}
	if got := countThinkingNudges(req3); got != 1 {
		t.Fatalf("req3 thinking nudges = %d, want 1 (no duplicate after fast step 2)", got)
	}
	if req3[5].Role != provider.RoleTool {
		t.Fatalf("req3 tail role = %s, want tool (no trailing reminder after fast step 2)", req3[5].Role)
	}
	// KV-cache stability: req2 prefix [0..3] must be preserved untouched in req3.
	for i := 0; i < len(req2); i++ {
		if req3[i].ID != req2[i].ID || req3[i].Role != req2[i].Role || extractText(req3[i]) != extractText(req2[i]) {
			t.Fatalf("req3[%d] diverged from req2[%d] (prefix mutation breaks KV cache)", i, i)
		}
	}

	// Step 4 request (after slow Step 3): fires again cleanly after Tool(r3)!
	req4 := client.requests[3].Messages
	assertNoSplitToolPairs(t, "req4", req4)
	if len(req4) != 9 {
		t.Fatalf("req4 len = %d, want 9 ([...assistant(c3), tool(r3), thinking_nudge])", len(req4))
	}
	if got := countThinkingNudges(req4); got != 2 {
		t.Fatalf("req4 thinking nudges = %d, want 2 (second slow step must fire again)", got)
	}
	if req4[6].Role != provider.RoleAssistant || req4[7].Role != provider.RoleTool || req4[8].Role != provider.RoleUser {
		t.Fatalf("req4 tail roles = [%s, %s, %s], want [assistant, tool, user]", req4[6].Role, req4[7].Role, req4[8].Role)
	}
	if got := extractText(req4[8]); got != LongThinkingNudgeText {
		t.Fatalf("req4[8] text = %q, want %q", got, LongThinkingNudgeText)
	}
	// KV-cache stability: req3 prefix [0..5] must be preserved untouched in req4.
	for i := 0; i < len(req3); i++ {
		if req4[i].ID != req3[i].ID || req4[i].Role != req3[i].Role || extractText(req4[i]) != extractText(req3[i]) {
			t.Fatalf("req4[%d] diverged from req3[%d] (prefix mutation breaks KV cache)", i, i)
		}
	}
}

func TestLongThinkingNudgeNotTriggeredWhenFast(t *testing.T) {
	t.Parallel()
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning: true,
				toolCalls:     []provider.ToolCallBlock{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"1"}`)}},
			},
			{
				withReasoning: true,
				toolCalls:     []provider.ToolCallBlock{{ID: "c2", Name: "bash", Arguments: json.RawMessage(`{"cmd":"2"}`)}},
			},
			{
				withReasoning: true,
				finalText:     "fast finish",
				stop:          provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", NewRegistry(&dummyTool{name: "bash"}))
	a.LongThinkingNudgeAfter = 250 * time.Millisecond

	if err := a.Prompt(context.Background(), "quick task", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	for idx, req := range client.requests {
		if got := countThinkingNudges(req.Messages); got != 0 {
			t.Fatalf("request %d had %d thinking nudges on fast steps, want 0", idx+1, got)
		}
	}
	if got := countThinkingNudges(a.History()); got != 0 {
		t.Fatalf("history had %d thinking nudges on fast steps, want 0", got)
	}
}

func TestLongThinkingNudgeIgnoresNonThinkingDelay(t *testing.T) {
	// Thinking ends immediately when EventToolStart arrives; a subsequent 45ms
	// delay during tool argument streaming must NOT count toward thinking time.
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 0,
				afterToolDelay: 55 * time.Millisecond,
				toolCalls:      []provider.ToolCallBlock{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"1"}`)}},
			},
			{
				finalText: "done",
				stop:      provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", NewRegistry(&dummyTool{name: "bash"}))
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(client.requests))
	}
	if got := countThinkingNudges(client.requests[1].Messages); got != 0 {
		t.Fatalf("req2 thinking nudges = %d, want 0 (tool-arg streaming delay is not thinking)", got)
	}
}

func TestLongThinkingNudgeDisabledWhenNegative(t *testing.T) {
	t.Parallel()
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				toolCalls:      []provider.ToolCallBlock{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"1"}`)}},
			},
			{
				finalText: "done",
				stop:      provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", NewRegistry(&dummyTool{name: "bash"}))
	a.LongThinkingNudgeAfter = -1

	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(client.requests))
	}
	if got := countThinkingNudges(client.requests[1].Messages); got != 0 {
		t.Fatalf("req2 thinking nudges = %d, want 0 when LongThinkingNudgeAfter < 0", got)
	}
}

func TestLongThinkingNudgePersistentTurnsNoSplitPairs(t *testing.T) {
	t.Parallel()
	// PersistentTurns commits one RoleTool row per executed tool call. With
	// multiple parallel tool calls, the thinking nudge must appear AFTER ALL
	// committed RoleTool rows so no tool_use -> tool_result pair is ever split.
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				toolCalls: []provider.ToolCallBlock{
					{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"1"}`)},
					{ID: "c2", Name: "bash", Arguments: json.RawMessage(`{"cmd":"2"}`)},
				},
			},
			{
				toolCalls: []provider.ToolCallBlock{
					{ID: "c_done", Name: "finish_entire_request", Arguments: json.RawMessage(`{"final_message_to_user":"done"}`)},
				},
			},
		},
	}
	a := NewAgent(client, "test-model", "system", NewRegistry(
		&dummyTool{name: "bash"},
		&dummyTool{name: "finish_entire_request"},
	))
	a.PersistentTurns = true
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(client.requests))
	}
	req2 := client.requests[1].Messages
	assertNoSplitToolPairs(t, "persistent-req2", req2)
	// Expected: [User("work"), Assistant(c1,c2), Tool(r1), Tool(r2), User(nudge)]
	if len(req2) != 5 {
		t.Fatalf("req2 len = %d, want 5", len(req2))
	}
	if req2[2].Role != provider.RoleTool || req2[3].Role != provider.RoleTool || req2[4].Role != provider.RoleUser {
		t.Fatalf("req2 roles = [%s, %s, %s, %s, %s], want [user, assistant, tool, tool, user]",
			req2[0].Role, req2[1].Role, req2[2].Role, req2[3].Role, req2[4].Role)
	}
	if got := extractText(req2[4]); got != LongThinkingNudgeText {
		t.Fatalf("req2[4] text = %q, want %q", got, LongThinkingNudgeText)
	}
}

func TestLongThinkingNudgeOnEmptyStopContinue(t *testing.T) {
	t.Parallel()
	// If a model thinks past the threshold and hits a thinking-only early stop,
	// the loop continues via ContinueNudgeText and must also carry LongThinkingNudgeText.
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				stop:           provider.StopEnd,
			},
			{
				finalText: "recovered",
				stop:      provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", Registry{})
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	if err := a.Prompt(context.Background(), "solve this", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(client.requests))
	}
	req2 := client.requests[1].Messages
	if got := countThinkingNudges(req2); got != 1 {
		t.Fatalf("req2 thinking nudges = %d, want 1", got)
	}
	foundContinue := false
	for _, m := range req2 {
		if m.Role == provider.RoleUser && extractText(m) == ContinueNudgeText {
			foundContinue = true
		}
	}
	if !foundContinue {
		t.Fatalf("expected ContinueNudgeText alongside LongThinkingNudgeText in req2")
	}
}

func TestLongThinkingNudgeNotDanglingOnCleanTurnEnd(t *testing.T) {
	t.Parallel()
	// When a slow-thinking step cleanly finishes the turn (no tools, real text),
	// the loop must NOT append an orphaned RoleUser message at the end of the turn.
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				finalText:      "final response",
				stop:           provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", Registry{})
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	if err := a.Prompt(context.Background(), "explain", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	hist := a.History()
	if len(hist) != 2 {
		t.Fatalf("history len = %d, want 2 (no dangling trailing nudge on turn end)", len(hist))
	}
	if hist[1].Role != provider.RoleAssistant {
		t.Fatalf("last message role = %s, want assistant", hist[1].Role)
	}
}

func TestLongThinkingNudgeContextAndUIContract(t *testing.T) {
	t.Parallel()
	// Verify two critical invariants simultaneously:
	// 1) Provider wire contract: the nudge survives BuildContext() AND serializes
	//    into an Anthropic wire request AFTER tool_result without splitting pairs.
	// 2) UI / compaction / search contract: the nudge is a <system-reminder>...</system-reminder>
	//    envelope (matching frontend live.ts isSyntheticNudge -> hidden from chat UI,
	//    and StripLeadingSystemPrompt -> "" for compaction).
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{
				withReasoning:  true,
				reasoningDelay: 55 * time.Millisecond,
				toolCalls:      []provider.ToolCallBlock{{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"cmd":"ls"}`)}},
			},
			{
				finalText: "done",
				stop:      provider.StopEnd,
			},
		},
	}
	a := NewAgent(client, "test-model", "system", NewRegistry(&dummyTool{name: "bash"}))
	a.LongThinkingNudgeAfter = 35 * time.Millisecond

	var nudgeEvents []provider.Message
	err := a.Prompt(context.Background(), "go", nil, func(ev AgentEvent) {
		if u, ok := ev.(EvUserMessage); ok && u.Message.Meta["thinking_nudge"] == "true" {
			nudgeEvents = append(nudgeEvents, u.Message)
		}
	})
	if err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if len(nudgeEvents) != 1 {
		t.Fatalf("thinking_nudge EvUserMessage count = %d, want 1", len(nudgeEvents))
	}

	nudge := nudgeEvents[0]
	text := strings.TrimSpace(extractText(nudge))
	if !strings.HasPrefix(text, "<system-reminder>") || !strings.HasSuffix(text, "</system-reminder>") {
		t.Fatalf("nudge text must be wrapped in <system-reminder>...</system-reminder> for UI hiding, got %q", text)
	}
	if stripped := StripLeadingSystemPrompt(text); stripped != "" {
		t.Fatalf("StripLeadingSystemPrompt(nudge) = %q, want empty string", stripped)
	}
	if nudge.Meta[MetaHidden] == "true" {
		t.Fatalf("nudge must not set MetaHidden=true")
	}

	// Verify BuildContext keeps the nudge (not filtered out by filterHidden).
	ctxMsgs := a.BuildContext()
	if got := countThinkingNudges(ctxMsgs); got != 1 {
		t.Fatalf("BuildContext() thinking nudges = %d, want 1", got)
	}

	// Verify real Anthropic wire serialization places tool_result before the reminder text.
	anth := provider.NewGatewayAnthropic("k", "http://127.0.0.1:0/v1", provider.Model{ID: "test-model"})
	_, wireBytes, err := provider.BuildWireRequest(anth, provider.Request{
		Model:    "test-model",
		System:   "system",
		Messages: client.requests[1].Messages,
	})
	if err != nil {
		t.Fatalf("BuildWireRequest failed: %v", err)
	}
	var wire struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				Text      string `json:"text"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(wireBytes, &wire); err != nil {
		t.Fatalf("unmarshal wire request: %v", err)
	}
	// Expected Anthropic wire messages:
	// [0] user("go"), [1] assistant(tool_use c1), [2] user([tool_result c1, text LongThinkingNudgeText])
	if len(wire.Messages) != 3 {
		t.Fatalf("wire messages len = %d, want 3 (RoleTool + RoleUser merged into one user turn)", len(wire.Messages))
	}
	lastBlocks := wire.Messages[2].Content
	if len(lastBlocks) != 2 {
		t.Fatalf("wire last user block count = %d, want 2 ([tool_result, text])", len(lastBlocks))
	}
	if lastBlocks[0].Type != "tool_result" || lastBlocks[0].ToolUseID != "c1" {
		t.Fatalf("wire last user block[0] = %+v, want tool_result for c1", lastBlocks[0])
	}
	if lastBlocks[1].Type != "text" || lastBlocks[1].Text != LongThinkingNudgeText {
		t.Fatalf("wire last user block[1] = %+v, want text == LongThinkingNudgeText", lastBlocks[1])
	}
}
