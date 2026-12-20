package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type endTurnStubTool struct {
	name    string
	endTurn bool
	isError bool
	onExec  func()
}

func (t *endTurnStubTool) Name() string        { return t.name }
func (t *endTurnStubTool) Description() string { return t.name }
func (t *endTurnStubTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (t *endTurnStubTool) Execute(_ context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	if t.onExec != nil {
		t.onExec()
	}
	return ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: t.name + " ok"}},
		IsError: t.isError,
		EndTurn: t.endTurn,
	}, nil
}

type subagentTestClient struct {
	mu       sync.Mutex
	calls    int
	requests []provider.Request
	steps    []func(req provider.Request) ([]provider.Event, error)
}

func (c *subagentTestClient) Name() string { return "subagent-test" }

func (c *subagentTestClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := c.calls
	c.calls++
	c.requests = append(c.requests, req)
	var step func(provider.Request) ([]provider.Event, error)
	if idx < len(c.steps) {
		step = c.steps[idx]
	}
	c.mu.Unlock()
	if step == nil {
		return nil, errors.New("unexpected extra LLM call")
	}
	events, err := step(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func TestToolResultEndTurnExecutesEntireBatchThenStops(t *testing.T) {
	t.Parallel()
	var order []string
	toolA := &endTurnStubTool{name: "tool_a", endTurn: true, onExec: func() { order = append(order, "a") }}
	toolB := &endTurnStubTool{name: "tool_b", endTurn: false, onExec: func() { order = append(order, "b") }}

	client := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{ID: "c1", Name: "tool_a", Arguments: json.RawMessage(`{}`)},
								provider.ToolCallBlock{ID: "c2", Name: "tool_b", Arguments: json.RawMessage(`{}`)},
							},
						},
					},
				}, nil
			},
		},
	}

	reg := NewRegistry(toolA, toolB)
	a := NewAgent(client, "test-model", "sys", reg)
	a.CompletionTool = ""

	var sawDone bool
	err := a.Prompt(context.Background(), "run batch", nil, func(ev AgentEvent) {
		if _, ok := ev.(EvDone); ok {
			sawDone = true
		}
	})
	if err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if !sawDone {
		t.Fatal("expected EvDone")
	}
	if client.calls != 1 {
		t.Fatalf("expected exactly 1 LLM call (zero extra calls after EndTurn), got %d", client.calls)
	}
	if len(order) != 2 || order[0] != "a" || order[1] != "b" {
		t.Fatalf("expected full batch [a b] to execute before stopping, got %v", order)
	}
}

func TestToolResultEndTurnIgnoredOnErrorResult(t *testing.T) {
	t.Parallel()
	toolErr := &endTurnStubTool{name: "tool_err", endTurn: true, isError: true}
	client := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{ID: "c1", Name: "tool_err", Arguments: json.RawMessage(`{}`)},
							},
						},
					},
				}, nil
			},
			func(provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventTextDelta{Delta: "recovered"},
					provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "recovered"}},
						},
					},
				}, nil
			},
		},
	}
	a := NewAgent(client, "test-model", "sys", NewRegistry(toolErr))
	a.CompletionTool = ""
	if err := a.Prompt(context.Background(), "go", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if client.calls != 2 {
		t.Fatalf("expected 2 LLM calls when EndTurn tool returned IsError=true, got %d", client.calls)
	}
}

func TestOnNaturalStopNudgeThenDone(t *testing.T) {
	t.Parallel()
	client := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventTextDelta{Delta: "draft reply"},
					provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "draft reply"}},
						},
					},
				}, nil
			},
			func(req provider.Request) ([]provider.Event, error) {
				last := req.Messages[len(req.Messages)-1]
				if last.Role != provider.RoleUser {
					t.Errorf("expected nudge user message, got role=%s", last.Role)
				}
				return []provider.Event{
					provider.EventTextDelta{Delta: "final reply"},
					provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "final reply"}},
						},
					},
				}, nil
			},
		},
	}

	a := NewAgent(client, "test-model", "sys", NewRegistry())
	a.CompletionTool = ""
	hookCalls := 0
	a.OnNaturalStop = func(_ context.Context, _ provider.Message) (string, bool) {
		hookCalls++
		if hookCalls == 1 {
			return "Please post to the board before stopping.", false
		}
		return "", true
	}

	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if hookCalls != 2 || client.calls != 2 {
		t.Fatalf("expected 2 hook calls and 2 LLM calls, got hook=%d llm=%d", hookCalls, client.calls)
	}
}

func TestDisableCheckpointToolAndToolLoopExempt(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"checkpoint", "manage_subagents", "await_subagents", "read_board", "swarm_wait", "swarm"} {
		if !toolLoopExempt(name) {
			t.Errorf("expected %q to be toolLoopExempt", name)
		}
	}

	cpTool := &endTurnStubTool{name: "checkpoint"}
	a := NewAgent(nil, "test-model", "sys", NewRegistry(cpTool))
	if !a.hasCheckpointTool() {
		t.Fatal("expected hasCheckpointTool() == true before DisableCheckpointTool")
	}
	a.DisableCheckpointTool = true
	if a.hasCheckpointTool() {
		t.Fatal("expected hasCheckpointTool() == false when DisableCheckpointTool == true")
	}
}

func TestQuotaOrCapacityErrorTerminalAndCappedRetries(t *testing.T) {
	t.Parallel()
	// 1. Terminal billing/quota exhaustion fails immediately without retry backoff.
	termClient := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(provider.Request) ([]provider.Event, error) {
				return nil, errors.New("HTTP 429: insufficient_quota: You exceeded your current quota, please check your plan and billing details")
			},
		},
	}
	a1 := NewAgent(termClient, "test-model", "sys", NewRegistry())
	a1.CompletionTool = ""
	err := a1.Prompt(context.Background(), "hi", nil, nil)
	if err == nil {
		t.Fatal("expected terminal quota error")
	}
	var qErr *QuotaOrCapacityError
	if !errors.As(err, &qErr) {
		t.Fatalf("expected *QuotaOrCapacityError, got %T: %v", err, err)
	}
	if !qErr.IsTerminalQuota() {
		t.Fatalf("expected IsTerminalQuota() == true, got kind=%v", qErr.Kind)
	}
	if termClient.calls != 1 {
		t.Fatalf("terminal quota error must not retry, got %d calls", termClient.calls)
	}

	// 2. Transient capacity 429 with MaxRateLimitRetries=1 caps retries cleanly.
	capClient := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(provider.Request) ([]provider.Event, error) {
				return nil, errors.New("HTTP 429: rate limit exceeded, try again later")
			},
			func(provider.Request) ([]provider.Event, error) {
				return nil, errors.New("HTTP 429: rate limit exceeded, try again later")
			},
			func(provider.Request) ([]provider.Event, error) {
				return nil, errors.New("HTTP 429: rate limit exceeded, try again later")
			},
		},
	}
	a2 := NewAgent(capClient, "test-model", "sys", NewRegistry())
	a2.CompletionTool = ""
	a2.RetrySchedule = []time.Duration{time.Millisecond}
	a2.MaxRateLimitRetries = 1
	err2 := a2.Prompt(context.Background(), "hi", nil, nil)
	if err2 == nil {
		t.Fatal("expected capped capacity error")
	}
	var qErr2 *QuotaOrCapacityError
	if !errors.As(err2, &qErr2) || qErr2.Kind != QuotaKindCapacityRateLimit {
		t.Fatalf("expected QuotaOrCapacityError(capacity_rate_limit), got %T: %v", err2, err2)
	}
	if capClient.calls != 2 {
		t.Fatalf("expected 1 initial + 1 retry = 2 calls, got %d", capClient.calls)
	}
}

func TestCompactionExtraContextPreservedInFoldBlock(t *testing.T) {
	t.Parallel()
	var seenDirective string
	client := &subagentTestClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				for _, m := range req.Messages {
					for _, c := range m.Content {
						if tb, ok := c.(provider.TextBlock); ok && strings.Contains(tb.Text, "<subagents>") {
							seenDirective = tb.Text
						}
					}
				}
				text := "<topic>Auth refactor</topic>\n<summary>Refactored auth handler.</summary>"
				return []provider.Event{
					provider.EventTextDelta{Delta: text},
					provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: text}},
						},
					},
				}, nil
			},
		},
	}

	a := NewAgent(client, "test-model", "sys", NewRegistry())
	a.CompletionTool = ""
	subSnapshot := "<subagents>\n- sessionId=sess_sa_1234 role=\"Auth Auditor\" agent=explore status=running workspace=inherit\n</subagents>"
	a.CompactionExtraContext = func() string { return subSnapshot }

	a.SetMessages([]provider.Message{
		{ID: "m1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("turn1 user ", 80)}}},
		{ID: "m2", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("turn1 asst ", 80)}}},
		{ID: "m3", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("turn2 user ", 80)}}},
		{ID: "m4", Role: provider.RoleAssistant, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("turn2 asst ", 80)}}},
		{ID: "m5", Role: provider.RoleUser, TurnIndex: 3, Content: []provider.Content{provider.TextBlock{Text: "latest question"}}},
		{ID: "m6", Role: provider.RoleAssistant, TurnIndex: 3, Content: []provider.Content{provider.TextBlock{Text: "latest answer"}}},
	})

	summary, err := a.Compact(context.Background(), 2, nil)
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if strings.TrimSpace(summary) == "" {
		t.Fatal("expected non-empty compaction summary")
	}
	if !strings.Contains(seenDirective, "sess_sa_1234") {
		t.Fatalf("expected compaction prompt to include <subagents> snapshot, got: %q", seenDirective)
	}
	st := a.compactionState
	if st == nil || len(st.Blocks) == 0 {
		t.Fatal("expected at least one FoldBlock")
	}
	lastBlock := st.Blocks[len(st.Blocks)-1]
	if !strings.Contains(lastBlock.Summary, "sess_sa_1234") || !strings.Contains(lastBlock.Summary, "<subagents>") {
		t.Fatalf("expected final FoldBlock.Summary to retain <subagents> block, got: %q", lastBlock.Summary)
	}
}
