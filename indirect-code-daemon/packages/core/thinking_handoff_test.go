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

type handoffScriptedClient struct {
	mu       sync.Mutex
	requests []provider.Request
	handler  func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event)
	callIdx  int
}

func (c *handoffScriptedClient) Name() string { return "handoff-scripted" }

func (c *handoffScriptedClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := c.callIdx
	c.callIdx++
	reqCopy := req
	reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
	c.requests = append(c.requests, reqCopy)
	c.mu.Unlock()

	out := make(chan provider.Event, 32)
	go func() {
		defer close(out)
		c.handler(ctx, idx, req, out)
	}()
	return out, nil
}

type noopWidgetTool struct {
	calls int
}

func (t *noopWidgetTool) Name() string            { return "widget_set" }
func (t *noopWidgetTool) Description() string     { return "save widget" }
func (t *noopWidgetTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t *noopWidgetTool) Execute(_ context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	t.calls++
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "lint ok"}}}, nil
}

func TestTalkThinkingHandoffInterruptsRunawayReasoningAndRestoresMaxEffort(t *testing.T) {
	t.Parallel()
	tool := &noopWidgetTool{}
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			switch callIdx {
			case 0:
				// Simulate runaway pure-thinking stream past ThinkingHandoffAfter.
				out <- provider.EventReasoningDelta{Delta: "Architecture plan: Three.js CatmullRomCurve3 closed track with red/white curbs. "}
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(60 * time.Millisecond):
				}
				out <- provider.EventReasoningDelta{Delta: "Second chunk triggering handoff after elapsed window."}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			case 1:
				// Execution handoff step: should arrive with thinking disabled and notes intact!
				out <- provider.EventToolStart{ID: "tc_1", Name: "widget_set"}
				args := json.RawMessage(`{"id":"turbo_kart_gp","content":"export default function App(){return null;}"}`)
				out <- provider.EventToolArgs{ID: "tc_1", Delta: string(args)}
				out <- provider.EventToolEnd{ID: "tc_1"}
				out <- provider.EventDone{
					Stop: provider.StopToolUse,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.ToolCallBlock{ID: "tc_1", Name: "widget_set", Arguments: args}},
					},
				}
			default:
				// Next step after tool result: should have original effort="max" restored!
				out <- provider.EventTextDelta{Delta: "Done!"}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Done!"}},
					},
				}
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", NewRegistry(tool))
	a.TalkMode = true
	a.Reasoning = "max"
	a.ThinkingHandoffAfter = 40 * time.Millisecond
	a.ThinkingHandoffMinChars = 40

	var retryEvents int
	if err := a.Prompt(context.Background(), "make a 3d kart game", nil, func(ev AgentEvent) {
		if _, ok := ev.(EvRetry); ok {
			retryEvents++
		}
	}); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}

	if tool.calls != 1 {
		t.Fatalf("widget_set calls = %d, want 1", tool.calls)
	}
	if retryEvents != 1 {
		t.Fatalf("EvRetry count = %d, want 1", retryEvents)
	}
	if len(client.requests) != 3 {
		t.Fatalf("provider calls = %d, want 3 (plan -> handoff execute -> final reply)", len(client.requests))
	}
	if client.requests[0].Reasoning != "max" {
		t.Fatalf("req[0].Reasoning = %q, want max", client.requests[0].Reasoning)
	}
	if client.requests[1].Reasoning != "" {
		t.Fatalf("req[1].Reasoning = %q, want empty (thinking disabled for execution handoff)", client.requests[1].Reasoning)
	}
	lastMsgReq1 := extractText(client.requests[1].Messages[len(client.requests[1].Messages)-1])
	if !strings.Contains(lastMsgReq1, "CatmullRomCurve3") || !strings.Contains(lastMsgReq1, "[Design notes from your reasoning]") {
		t.Fatalf("req[1] missing harvested reasoning notes: %q", lastMsgReq1)
	}
	if client.requests[2].Reasoning != "max" {
		t.Fatalf("req[2].Reasoning = %q, want max restored after handoff step", client.requests[2].Reasoning)
	}
	// Ephemeral handoff reminder must NOT be persisted in history.
	for _, m := range a.History() {
		if strings.Contains(extractText(m), "[Design notes from your reasoning]") {
			t.Fatalf("ephemeral handoff reminder leaked into persisted history: %+v", m)
		}
	}
}

func TestThinkingOnlyStopLengthHarvestsNotesStepsDownAndSurfacesExhaustionError(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			out <- provider.EventDone{
				Stop: provider.StopLength,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.ReasoningBlock{Summary: "Deep thinking plan about shaders"}},
				},
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", Registry{})
	a.Reasoning = "max"
	err := a.Prompt(context.Background(), "build something", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "exhausted max_tokens during reasoning") {
		t.Fatalf("expected surfaced thinking exhaustion error, got %v", err)
	}
	if len(client.requests) != 3 {
		t.Fatalf("calls = %d, want 3 (1 initial + 2 retries)", len(client.requests))
	}
	if client.requests[1].Reasoning == "max" {
		t.Fatalf("retry must step down reasoning from max, got %q", client.requests[1].Reasoning)
	}
	lastReq1 := extractText(client.requests[1].Messages[len(client.requests[1].Messages)-1])
	if !strings.Contains(lastReq1, "Deep thinking plan about shaders") {
		t.Fatalf("thinking-only StopLength retry must preserve harvested reasoning notes, got %q", lastReq1)
	}
}

func TestPartialTextStopLengthStampsContinuationMeta(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			if callIdx == 0 {
				out <- provider.EventTextDelta{Delta: "Part 1 of answer."}
				out <- provider.EventDone{
					Stop: provider.StopLength,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Part 1 of answer."}},
					},
				}
				return
			}
			out <- provider.EventTextDelta{Delta: " Part 2 complete."}
			out <- provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: " Part 2 complete."}},
				},
			}
		},
	}

	a := NewAgent(client, "m", "sys", Registry{})
	if err := a.Prompt(context.Background(), "explain", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	foundMeta := false
	for _, m := range a.History() {
		if m.Role == provider.RoleAssistant && strings.Contains(extractText(m), "Part 1") {
			if m.Meta["stop_length_continuation"] == "true" {
				foundMeta = true
			}
		}
	}
	if !foundMeta {
		t.Fatal("expected partial-text StopLength assistant message to carry stop_length_continuation=true")
	}
}

func TestTalkModeEmptyStopUsesTalkContinueNudge(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			if callIdx == 0 {
				out <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{Role: provider.RoleAssistant}}
				return
			}
			out <- provider.EventTextDelta{Delta: "Hello!"}
			out <- provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "Hello!"}},
				},
			}
		},
	}
	a := NewAgent(client, "m", "sys", Registry{})
	a.TalkMode = true
	if err := a.Prompt(context.Background(), "hi", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	foundTalkNudge := false
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == TalkContinueNudgeText {
			foundTalkNudge = true
		}
		if m.Role == provider.RoleUser && extractText(m) == ContinueNudgeText {
			t.Fatalf("Talk mode must not emit agentic ContinueNudgeText")
		}
	}
	if !foundTalkNudge {
		t.Fatal("expected TalkContinueNudgeText on empty Talk response")
	}
}

func TestStepDownReasoningIncludesMinimum(t *testing.T) {
	t.Parallel()
	if got := stepDownReasoning("minimum", 0); got != "" {
		t.Fatalf("stepDownReasoning(minimum, 0) = %q, want empty", got)
	}
	if got := stepDownReasoning("low", 0); got != "minimum" {
		t.Fatalf("stepDownReasoning(low, 0) = %q, want minimum", got)
	}
	if got := stepDownReasoning("low", 1); got != "" {
		t.Fatalf("stepDownReasoning(low, 1) = %q, want empty", got)
	}
}

func TestLastToolPassedWidgetLintRejectsMixedAndNonWidgetBatches(t *testing.T) {
	t.Parallel()
	nonWidget := []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "c1", Name: "fetch_url"}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.TextBlock{Text: "docs say LINT OK: good"}}}}},
	}
	if lastToolPassedWidgetLint(nonWidget) {
		t.Fatal("non-widget tool containing LINT OK: must not trigger widget lint guard")
	}

	mixed := []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: "c1", Name: "widget_set"},
			provider.ToolCallBlock{ID: "c2", Name: "widget_set"},
		}},
		{Role: provider.RoleTool, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.TextBlock{Text: "LINT OK: w1"}}},
			provider.ToolResultBlock{CallID: "c2", Content: []provider.Content{provider.TextBlock{Text: "LINT FAILED: w2"}}},
		}},
	}
	if lastToolPassedWidgetLint(mixed) {
		t.Fatal("mixed pass/fail widget batch must not trigger widget lint guard")
	}

	clean := []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "c1", Name: "widget_edit"}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.TextBlock{Text: "LINT OK: w1"}}}}},
	}
	if !lastToolPassedWidgetLint(clean) {
		t.Fatal("clean widget_edit LINT OK result must trigger guard")
	}
}

func TestAgenticStopLengthWithDiscardedTextDoesNotMisclassifyAsThinkingOnly(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			if callIdx == 0 {
				out <- provider.EventTextDelta{Delta: "Long agentic text discarded because CompletionTool is set."}
				out <- provider.EventDone{
					Stop: provider.StopLength,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Long agentic text discarded because CompletionTool is set."}},
					},
				}
				return
			}
			out <- provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "done"}},
				},
			}
		},
	}
	a := NewAgent(client, "m", "sys", Registry{})
	a.CompletionTool = "finish_entire_request"
	a.Reasoning = "max"
	err := a.Prompt(context.Background(), "work", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(client.requests) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(client.requests))
	}
	// Reasoning must stay "max" because call 0 produced text (discarded by CompletionTool),
	// NOT thinking-only exhaustion.
	if client.requests[1].Reasoning != "max" {
		t.Fatalf("call 1 reasoning = %q, want max (must not misclassify discarded-text StopLength as thinking-only)", client.requests[1].Reasoning)
	}
	lastMsg := extractText(client.requests[1].Messages[len(client.requests[1].Messages)-1])
	if strings.Contains(lastMsg, "widget_set") || strings.Contains(lastMsg, "generative_ui") {
		t.Fatalf("agentic mode must never leak Talk/widget instructions: %q", lastMsg)
	}
}
