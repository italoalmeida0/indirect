package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

func nonRepetitiveText(prefix string, minBytes int) string {
	var b strings.Builder
	b.WriteString(prefix)
	for i := 1; b.Len() < minBytes; i++ {
		fmt.Fprintf(&b, " step-%d considers factor-%d and branch-%d;", i, i*31+7, i*97+13)
	}
	return b.String()
}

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

type scriptedWidgetTool struct {
	name   string
	output string
	isErr  bool
	calls  int
}

func (t *scriptedWidgetTool) Name() string            { return t.name }
func (t *scriptedWidgetTool) Description() string     { return "scripted widget tool" }
func (t *scriptedWidgetTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t *scriptedWidgetTool) Execute(_ context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	t.calls++
	return ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: t.output}},
		IsError: t.isErr,
	}, nil
}

func TestTalkProactivePostWidgetLintDisablesReasoningAndRestoresOnNextUserTurn(t *testing.T) {
	t.Parallel()
	tool := &scriptedWidgetTool{
		name:   "widget_set",
		output: "LINT OK: widget_1 saved and verified",
	}
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			switch callIdx {
			case 0:
				args := json.RawMessage(`{"id":"widget_1","content":"export default function App(){return null;}"}`)
				out <- provider.EventToolStart{ID: "tc_1", Name: "widget_set"}
				out <- provider.EventToolArgs{ID: "tc_1", Delta: string(args)}
				out <- provider.EventToolEnd{ID: "tc_1"}
				out <- provider.EventDone{
					Stop: provider.StopToolUse,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.ToolCallBlock{ID: "tc_1", Name: "widget_set", Arguments: args}},
					},
				}
			case 1:
				out <- provider.EventTextDelta{Delta: "```generative_ui\nwidget_id: widget_1\n```\nReady!"}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "```generative_ui\nwidget_id: widget_1\n```\nReady!"}},
					},
				}
			default:
				out <- provider.EventTextDelta{Delta: "Second turn reply."}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Second turn reply."}},
					},
				}
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", NewRegistry(tool))
	a.TalkMode = true
	a.Reasoning = "max"

	if err := a.Prompt(context.Background(), "build a chart", nil, nil); err != nil {
		t.Fatalf("first Prompt failed: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("first turn requests = %d, want 2", len(client.requests))
	}
	if client.requests[0].Reasoning != "max" {
		t.Fatalf("req[0].Reasoning = %q, want max", client.requests[0].Reasoning)
	}
	if client.requests[1].Reasoning != "" {
		t.Fatalf("req[1].Reasoning = %q, want empty after widget_set LINT OK", client.requests[1].Reasoning)
	}
	lastMsgReq1 := extractText(client.requests[1].Messages[len(client.requests[1].Messages)-1])
	if !strings.Contains(lastMsgReq1, "LINT OK") || !strings.Contains(lastMsgReq1, "generative_ui") {
		t.Fatalf("req[1] missing post-lint reply reminder: %q", lastMsgReq1)
	}
	for _, m := range a.History() {
		if strings.Contains(extractText(m), "passed live render LINT OK") {
			t.Fatalf("ephemeral post-lint reminder leaked into history: %+v", m)
		}
	}

	// Next user turn must NOT trigger proactive post-lint reasoning-off.
	if err := a.Prompt(context.Background(), "now explain the math", nil, nil); err != nil {
		t.Fatalf("second Prompt failed: %v", err)
	}
	if len(client.requests) != 3 {
		t.Fatalf("total requests = %d, want 3", len(client.requests))
	}
	if client.requests[2].Reasoning != "max" {
		t.Fatalf("req[2].Reasoning = %q, want max on subsequent user turn", client.requests[2].Reasoning)
	}
}

func TestTalkProactivePostWidgetLintDoesNotTriggerOnLintFailedOrNonTalk(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		talkMode bool
		output   string
		isErr    bool
	}{
		{name: "lint_failed", talkMode: true, output: "LINT FAILED: ReferenceError: x is not defined", isErr: false},
		{name: "tool_error", talkMode: true, output: "LINT OK: fake error", isErr: true},
		{name: "non_talk_mode", talkMode: false, output: "LINT OK: widget_1 saved", isErr: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool := &scriptedWidgetTool{name: "widget_set", output: tc.output, isErr: tc.isErr}
			client := &handoffScriptedClient{
				handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
					out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
					if callIdx == 0 {
						args := json.RawMessage(`{"id":"widget_1","content":"export default function App(){return null;}"}`)
						out <- provider.EventToolStart{ID: "tc_1", Name: "widget_set"}
						out <- provider.EventToolArgs{ID: "tc_1", Delta: string(args)}
						out <- provider.EventToolEnd{ID: "tc_1"}
						out <- provider.EventDone{
							Stop: provider.StopToolUse,
							Message: provider.Message{
								Role:    provider.RoleAssistant,
								Content: []provider.Content{provider.ToolCallBlock{ID: "tc_1", Name: "widget_set", Arguments: args}},
							},
						}
						return
					}
					out <- provider.EventTextDelta{Delta: "ok"}
					out <- provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "ok"}},
						},
					}
				},
			}
			a := NewAgent(client, "deepseek-flash", "sys", NewRegistry(tool))
			a.TalkMode = tc.talkMode
			a.Reasoning = "max"
			if err := a.Prompt(context.Background(), "make widget", nil, nil); err != nil {
				t.Fatalf("Prompt failed: %v", err)
			}
			if len(client.requests) != 2 {
				t.Fatalf("requests = %d, want 2", len(client.requests))
			}
			if client.requests[1].Reasoning != "max" {
				t.Fatalf("req[1].Reasoning = %q, want max (must not disable reasoning for %s)", client.requests[1].Reasoning, tc.name)
			}
		})
	}
}

func TestThinkingHandoffSecondTierCatchesIgnoredForceOffAndCompactsNotes(t *testing.T) {
	t.Parallel()
	longPlanA := nonRepetitiveText("PLAN_ALPHA", 3500)
	longPlanB := nonRepetitiveText("PLAN_BETA", 3500)
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			switch callIdx {
			case 0:
				// Normal step triggers 1st handoff after 40ms.
				out <- provider.EventReasoningDelta{Delta: longPlanA}
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(55 * time.Millisecond):
				}
				out <- provider.EventReasoningDelta{Delta: " trigger-1"}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			case 1:
				// Provider IGNORES Reasoning=="" and keeps streaming reasoning past tighter watchdog (20ms).
				out <- provider.EventReasoningDelta{Delta: longPlanB}
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(35 * time.Millisecond):
				}
				out <- provider.EventReasoningDelta{Delta: " trigger-2"}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			default:
				// Final execution attempt succeeds immediately.
				out <- provider.EventTextDelta{Delta: "Final shipped response."}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Final shipped response."}},
					},
				}
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", Registry{})
	a.TalkMode = true
	a.Reasoning = "max"
	a.ThinkingHandoffAfter = 40 * time.Millisecond
	a.ThinkingHandoffMinChars = 40

	var retries int
	if err := a.Prompt(context.Background(), "make a visualizer", nil, func(ev AgentEvent) {
		if _, ok := ev.(EvRetry); ok {
			retries++
		}
	}); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if retries != 2 {
		t.Fatalf("retries = %d, want 2", retries)
	}
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(client.requests))
	}
	if client.requests[1].Reasoning != "" || client.requests[2].Reasoning != "" {
		t.Fatalf("handoff retries must force Reasoning empty: req1=%q req2=%q", client.requests[1].Reasoning, client.requests[2].Reasoning)
	}
	rem2 := extractText(client.requests[2].Messages[len(client.requests[2].Messages)-1])
	if !strings.Contains(rem2, "FINAL EXECUTION ATTEMPT") {
		t.Fatalf("2nd handoff reminder missing FINAL EXECUTION ATTEMPT directive: %q", rem2)
	}
	idx := strings.Index(rem2, "[Design notes from your reasoning]\n")
	if idx < 0 {
		t.Fatalf("2nd handoff reminder missing design notes section: %q", rem2)
	}
	notesPart := strings.TrimSuffix(rem2[idx+len("[Design notes from your reasoning]\n"):], "\n</system-reminder>")
	if len(notesPart) > maxThinkingHandoffFinalNotesChars {
		t.Fatalf("2nd handoff notes length = %d, want <= %d", len(notesPart), maxThinkingHandoffFinalNotesChars)
	}
}

func TestThinkingHandoffForcedOffFastCharCeilingTripsImmediately(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			switch callIdx {
			case 0:
				out <- provider.EventReasoningDelta{Delta: "Initial reasoning chunk to arm timer."}
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(50 * time.Millisecond):
				}
				out <- provider.EventReasoningDelta{Delta: " trip first handoff"}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			case 1:
				// Blast >8000 non-repetitive chars in <1ms without sleeping — must trip instant char ceiling!
				out <- provider.EventReasoningDelta{Delta: nonRepetitiveText("FAST_BURST", 8500)}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			default:
				out <- provider.EventTextDelta{Delta: "Answered!"}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "Answered!"}},
					},
				}
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", Registry{})
	a.TalkMode = true
	a.Reasoning = "max"
	a.ThinkingHandoffAfter = 40 * time.Millisecond
	a.ThinkingHandoffMinChars = 40

	var handoffRetries int
	start := time.Now()
	if err := a.Prompt(context.Background(), "fast provider test", nil, func(ev AgentEvent) {
		if r, ok := ev.(EvRetry); ok {
			if _, isTH := r.Err.(*thinkingHandoffError); !isTH {
				t.Errorf("unexpected non-handoff retry err: %v", r.Err)
			}
			handoffRetries++
		}
	}); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if handoffRetries != 2 {
		t.Fatalf("handoffRetries = %d, want 2", handoffRetries)
	}
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d, want 3 (initial -> instant ceiling 2nd handoff -> answer)", len(client.requests))
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("took too long (%v); instant char ceiling should trip immediately", elapsed)
	}
}

func TestThinkingHandoffExhaustedAbortsCleanlyWithoutBackoffLoop(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			// Every attempt stubbornly streams non-repetitive reasoning forever, ignoring Reasoning=="".
			out <- provider.EventReasoningDelta{Delta: nonRepetitiveText(fmt.Sprintf("STUBBORN_%d_A", callIdx), 250)}
			wait := 55 * time.Millisecond
			if callIdx == 1 {
				wait = 35 * time.Millisecond
			} else if callIdx >= 2 {
				wait = 95 * time.Millisecond
			}
			select {
			case <-ctx.Done():
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
				return
			case <-time.After(wait):
			}
			out <- provider.EventReasoningDelta{Delta: nonRepetitiveText(fmt.Sprintf("STUBBORN_%d_B", callIdx), 250)}
			<-ctx.Done()
			out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", Registry{})
	a.TalkMode = true
	a.PersistentTurns = true // Even with PersistentTurns=true, exhausted handoff must NEVER retry forever!
	a.Reasoning = "max"
	a.ThinkingHandoffAfter = 40 * time.Millisecond
	a.ThinkingHandoffMinChars = 40

	err := a.Prompt(context.Background(), "runaway provider", nil, nil)
	if err == nil {
		t.Fatal("expected ErrThinkingHandoffExhausted error, got nil")
	}
	if !strings.Contains(err.Error(), "model kept streaming reasoning after thinking handoffs without producing output") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d, want 3 (normal -> handoff 1 -> handoff 2 -> hard abort)", len(client.requests))
	}
	if a.canRetryError(err, 0) {
		t.Fatal("canRetryError must return false for ErrThinkingHandoffExhausted")
	}
}

func TestAgenticModeWithoutHandoffUnaffectedBySafetyCap(t *testing.T) {
	t.Parallel()
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			// Even 30k non-repetitive reasoning chars in agentic mode with ThinkingHandoffAfter==0 must pass cleanly.
			out <- provider.EventReasoningDelta{Delta: nonRepetitiveText("AGENTIC_PLAN", 30000)}
			out <- provider.EventTextDelta{Delta: "All done."}
			out <- provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "All done."}},
				},
			}
		},
	}

	a := NewAgent(client, "deepseek-flash", "sys", Registry{})
	a.TalkMode = false
	a.Reasoning = "max"
	if err := a.Prompt(context.Background(), "deep refactor", nil, nil); err != nil {
		t.Fatalf("agentic Prompt failed unexpectedly: %v", err)
	}
	if len(client.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(client.requests))
	}
}

func TestTalkProactivePostLintStepStillArmsForcedOffWatchdog(t *testing.T) {
	t.Parallel()
	tool := &scriptedWidgetTool{
		name:   "widget_set",
		output: "LINT OK: demo_widget ready",
	}
	client := &handoffScriptedClient{
		handler: func(ctx context.Context, callIdx int, req provider.Request, out chan<- provider.Event) {
			out <- provider.EventStart{Provider: "handoff-scripted", Model: req.Model}
			switch callIdx {
			case 0:
				args := json.RawMessage(`{"id":"demo_widget","content":"export default function App(){return null;}"}`)
				out <- provider.EventToolStart{ID: "tc_1", Name: "widget_set"}
				out <- provider.EventToolArgs{ID: "tc_1", Delta: string(args)}
				out <- provider.EventToolEnd{ID: "tc_1"}
				out <- provider.EventDone{
					Stop: provider.StopToolUse,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.ToolCallBlock{ID: "tc_1", Name: "widget_set", Arguments: args}},
					},
				}
			case 1:
				// Proactive post-LINT-OK step arrives with Reasoning=="", but provider ignores it and streams runaway reasoning.
				out <- provider.EventReasoningDelta{Delta: nonRepetitiveText("IGNORED_OFF", 120)}
				select {
				case <-ctx.Done():
					out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
					return
				case <-time.After(35 * time.Millisecond):
				}
				out <- provider.EventReasoningDelta{Delta: " still thinking after lint ok"}
				<-ctx.Done()
				out <- provider.EventDone{Stop: provider.StopAborted, Err: ctx.Err()}
			default:
				out <- provider.EventTextDelta{Delta: "```generative_ui\nwidget_id: demo_widget\n```\nDone!"}
				out <- provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "```generative_ui\nwidget_id: demo_widget\n```\nDone!"}},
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

	if err := a.Prompt(context.Background(), "make a widget", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if len(client.requests) != 3 {
		t.Fatalf("requests = %d, want 3 (tool -> proactive off caught by watchdog -> reply)", len(client.requests))
	}
	if client.requests[1].Reasoning != "" || client.requests[2].Reasoning != "" {
		t.Fatalf("expected Reasoning empty on post-lint and handoff retry: req1=%q req2=%q", client.requests[1].Reasoning, client.requests[2].Reasoning)
	}
}
