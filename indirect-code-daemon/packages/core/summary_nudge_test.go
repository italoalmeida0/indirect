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

func makeToolTurn(calls ...provider.ToolCallBlock) []provider.Event {
	evs := make([]provider.Event, 0, len(calls)*2+1)
	content := make([]provider.Content, 0, len(calls))
	for _, tc := range calls {
		evs = append(evs,
			provider.EventToolStart{ID: tc.ID, Name: tc.Name},
			provider.EventToolEnd{ID: tc.ID},
		)
		content = append(content, tc)
	}
	evs = append(evs, provider.EventDone{
		Stop: provider.StopToolUse,
		Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: content,
		},
	})
	return evs
}

// Parallel batching: 3 batches of 10 parallel reads (30 tool calls, only 3 LLM
// steps) must NOT prematurely trigger the checkpoint nudge.
func TestCheckpointNudgeDoesNotFirePrematurelyOnParallelBatches(t *testing.T) {
	t.Parallel()

	var responses [][]provider.Event
	for batch := 0; batch < 3; batch++ {
		var calls []provider.ToolCallBlock
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("b%d_r%d", batch, i)
			calls = append(calls, provider.ToolCallBlock{
				ID:        id,
				Name:      "read",
				Arguments: json.RawMessage(fmt.Sprintf(`{"path":"file_%d_%d.go"}`, batch, i)),
			})
		}
		responses = append(responses, makeToolTurn(calls...))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_done",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	readTool := &classifiedTestTool{name: "read", class: ToolConcurrencyRead}
	tools := NewRegistry(
		readTool,
		&dummyTool{name: "checkpoint"},
		&dummyTool{name: "finish_entire_request"},
	)
	agent := NewAgent(&scriptedClient{responses: responses}, "test-model", "system", tools)
	agent.PersistentTurns = true

	var notices []string
	if err := agent.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvUserMessage); ok {
			if txt := extractText(ev.Message); strings.Contains(txt, "Automated system notice") {
				notices = append(notices, txt)
			}
		}
	}); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("expected 0 checkpoint notices after 3 batches of 10 parallel reads (3 LLM steps), got %d: %q", len(notices), notices)
	}
}

// 12 LLM tool-using steps trigger CheckpointWarnNudge (1st notice).
func TestCheckpointNudgeTriggerOn12Steps(t *testing.T) {
	t.Parallel()
	var responses [][]provider.Event
	for i := 0; i < 12; i++ {
		callID := fmt.Sprintf("call_%02d", i)
		args := json.RawMessage(fmt.Sprintf(`{"command":"step-%d"}`, i))
		responses = append(responses, makeToolTurn(provider.ToolCallBlock{ID: callID, Name: "bash", Arguments: args}))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_cp",
		Name:      "checkpoint",
		Arguments: json.RawMessage(`{"status":"Completed 12 steps and verified build.","working_notes":"- step 12 ok"}`),
	}))
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_done",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	tools := NewRegistry(
		&dummyTool{name: "bash"},
		&dummyTool{name: "checkpoint"},
		&dummyTool{name: "finish_entire_request"},
	)
	agent := NewAgent(&scriptedClient{responses: responses}, "test-model", "system", tools)
	agent.PersistentTurns = true

	var notices []string
	if err := agent.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvUserMessage); ok {
			if txt := extractText(ev.Message); strings.Contains(txt, "progress checkpoint") {
				notices = append(notices, txt)
			}
		}
	}); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	if len(notices) != 1 || notices[0] != CheckpointWarnNudge {
		t.Fatalf("expected 1 CheckpointWarnNudge after 12 steps, got %d: %q", len(notices), notices)
	}
}

// Time + step trigger: >= 60s elapsed AND >= 6 LLM steps triggers the 1st notice.
func TestCheckpointNudgeTriggerOn60sAnd6Steps(t *testing.T) {
	t.Parallel()
	var clockMu sync.Mutex
	curTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	stepCount := 0

	var responses [][]provider.Event
	for i := 0; i < 6; i++ {
		responses = append(responses, makeToolTurn(provider.ToolCallBlock{
			ID:        fmt.Sprintf("call_%d", i),
			Name:      "bash",
			Arguments: json.RawMessage(fmt.Sprintf(`{"command":"step-%d"}`, i)),
		}))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_cp",
		Name:      "checkpoint",
		Arguments: json.RawMessage(`{"status":"Checked 6 steps after 65 seconds.","working_notes":"- ok"}`),
	}))
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_done",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	bashTool := &classifiedTestTool{
		name:  "bash",
		class: ToolConcurrencyExclusive,
		onRun: func(_ context.Context, _ string, _ json.RawMessage) (ToolResult, error) {
			clockMu.Lock()
			stepCount++
			if stepCount == 6 {
				curTime = curTime.Add(65 * time.Second)
			}
			clockMu.Unlock()
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
		},
	}

	tools := NewRegistry(
		bashTool,
		&dummyTool{name: "checkpoint"},
		&dummyTool{name: "finish_entire_request"},
	)
	agent := NewAgent(&scriptedClient{responses: responses}, "test-model", "system", tools)
	agent.PersistentTurns = true
	agent.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	var gotWarn bool
	if err := agent.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvUserMessage); ok && extractText(ev.Message) == CheckpointWarnNudge {
			gotWarn = true
		}
	}); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	if !gotWarn {
		t.Fatal("expected CheckpointWarnNudge after 6 steps + 65s elapsed")
	}
}

// message_user resets the step counter when hold is inactive, and does NOT clear
// an active hold.
func TestMessageUserResetsCounterWithoutClearingHold(t *testing.T) {
	t.Parallel()

	// 1. 10 bash steps -> message_user -> 10 bash steps -> finish: ZERO notices!
	var responses [][]provider.Event
	for i := 0; i < 10; i++ {
		responses = append(responses, makeToolTurn(provider.ToolCallBlock{
			ID:        fmt.Sprintf("pre_%d", i),
			Name:      "bash",
			Arguments: json.RawMessage(fmt.Sprintf(`{"command":"pre-%d"}`, i)),
		}))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "msg_mid",
		Name:      "message_user",
		Arguments: json.RawMessage(`{"message":"Halfway update"}`),
	}))
	for i := 0; i < 10; i++ {
		responses = append(responses, makeToolTurn(provider.ToolCallBlock{
			ID:        fmt.Sprintf("post_%d", i),
			Name:      "bash",
			Arguments: json.RawMessage(fmt.Sprintf(`{"command":"post-%d"}`, i)),
		}))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "done_1",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	tools := NewRegistry(
		&dummyTool{name: "bash"},
		&dummyTool{name: "message_user"},
		&dummyTool{name: "checkpoint"},
		&dummyTool{name: "finish_entire_request"},
	)
	agent := NewAgent(&scriptedClient{responses: responses}, "test-model", "system", tools)
	agent.PersistentTurns = true

	var notices []string
	if err := agent.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvUserMessage); ok && strings.Contains(extractText(ev.Message), "Automated system notice") {
			notices = append(notices, extractText(ev.Message))
		}
	}); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("message_user should reset step counter when hold inactive; got notices: %q", notices)
	}

	// 2. When hold IS active, message_user is blocked and does NOT clear hold.
	var responses2 [][]provider.Event
	for i := 0; i < 24; i++ {
		responses2 = append(responses2, makeToolTurn(provider.ToolCallBlock{
			ID:        fmt.Sprintf("h_%02d", i),
			Name:      "bash",
			Arguments: json.RawMessage(fmt.Sprintf(`{"command":"h-%d"}`, i)),
		}))
	}
	// Hold is now active; attempt message_user (must fail & keep hold).
	responses2 = append(responses2, makeToolTurn(provider.ToolCallBlock{
		ID:        "msg_during_hold",
		Name:      "message_user",
		Arguments: json.RawMessage(`{"message":"Try bypassing hold"}`),
	}))
	// Attempt bash next (must STILL be blocked by hold!).
	responses2 = append(responses2, makeToolTurn(provider.ToolCallBlock{
		ID:        "bash_still_held",
		Name:      "bash",
		Arguments: json.RawMessage(`{"command":"still-held"}`),
	}))
	// Now record valid checkpoint + finish.
	responses2 = append(responses2, makeToolTurn(provider.ToolCallBlock{
		ID:        "cp_unlock",
		Name:      "checkpoint",
		Arguments: json.RawMessage(`{"status":"Recorded overdue checkpoint to resume work.","working_notes":"- unlocked"}`),
	}))
	responses2 = append(responses2, makeToolTurn(provider.ToolCallBlock{
		ID:        "done_2",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	agent2 := NewAgent(&scriptedClient{responses: responses2}, "test-model", "system", tools)
	agent2.PersistentTurns = true

	resultsByID := map[string]ToolResult{}
	if err := agent2.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvToolResult); ok {
			resultsByID[ev.ID] = ev.Result
		}
	}); err != nil {
		t.Fatalf("Continue2 failed: %v", err)
	}
	if r := resultsByID["msg_during_hold"]; !r.IsError || !strings.Contains(gateText(r), CheckpointGateBlockPrefix) {
		t.Fatalf("message_user during hold must be blocked, got %+v", r)
	}
	if r := resultsByID["bash_still_held"]; !r.IsError || !strings.Contains(gateText(r), CheckpointGateBlockPrefix) {
		t.Fatalf("bash after blocked message_user must STILL be blocked by hold, got %+v", r)
	}
	if r := resultsByID["cp_unlock"]; r.IsError {
		t.Fatalf("checkpoint must succeed and unlock hold, got %+v", r)
	}
}

// TestCheckpointNoticeTextAlternatesExtra pins the notice arithmetic:
// extra host state folds into every SECOND checkpoint notice (2nd, 4th,
// ...), inside the system-warn envelope; odd notices and empty or
// missing extras keep the plain notice.
func TestCheckpointNoticeTextAlternatesExtra(t *testing.T) {
	t.Parallel()
	notice := "<system-warn>base</system-warn>"
	calls := 0
	extra := func() string {
		calls++
		return "state lines"
	}
	for count, wantExtra := range map[int]bool{1: false, 2: true, 3: false, 4: true} {
		got := checkpointNoticeText(notice, count, extra)
		if strings.Contains(got, "state lines") != wantExtra {
			t.Errorf("count %d: extra present=%v, want %v (%q)", count, strings.Contains(got, "state lines"), wantExtra, got)
		}
		if wantExtra && !strings.HasSuffix(got, "</system-warn>") {
			t.Errorf("count %d: extra must stay inside the envelope, got %q", count, got)
		}
	}
	if calls != 2 {
		t.Fatalf("extra hook invoked %d times, want only on even notices (2)", calls)
	}
	if got := checkpointNoticeText(notice, 2, nil); got != notice {
		t.Fatalf("nil hook must keep the plain notice, got %q", got)
	}
	if got := checkpointNoticeText(notice, 2, func() string { return "  " }); got != notice {
		t.Fatalf("empty extra must keep the plain notice, got %q", got)
	}
}

// TestCheckpointNudgeExtraOnSecondNotice drives a full turn: the model
// ignores the first progress notice (12 steps), so the second notice
// (12 more steps = 24 total) escalates the gate to hold — and carries the
// host extra, while the first one did not.
func TestCheckpointNudgeExtraOnSecondNotice(t *testing.T) {
	t.Parallel()
	var responses [][]provider.Event
	for i := 0; i < 24; i++ {
		responses = append(responses, makeToolTurn(provider.ToolCallBlock{
			ID:        fmt.Sprintf("call_%02d", i),
			Name:      "bash",
			Arguments: json.RawMessage(fmt.Sprintf(`{"command":"step-%d"}`, i)),
		}))
	}
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_cp",
		Name:      "checkpoint",
		Arguments: json.RawMessage(`{"status":"Completed 24 steps; wrapping up.","working_notes":"- ready"}`),
	}))
	responses = append(responses, makeToolTurn(provider.ToolCallBlock{
		ID:        "call_done",
		Name:      "finish_entire_request",
		Arguments: json.RawMessage(`{"final_message_to_user":"done"}`),
	}))

	tools := NewRegistry(
		&dummyTool{name: "bash"},
		&dummyTool{name: "checkpoint"},
		&dummyTool{name: "finish_entire_request"},
	)
	agent := NewAgent(&scriptedClient{responses: responses}, "test-model", "system", tools)
	agent.PersistentTurns = true
	agent.CompletionTool = "finish_entire_request"
	hookCalls := 0
	agent.CheckpointNudgeExtra = func() string {
		hookCalls++
		return "STATE-SNAPSHOT-MARKER"
	}

	var notices []string
	if err := agent.Continue(context.Background(), func(e AgentEvent) {
		if ev, ok := e.(EvUserMessage); ok {
			if text := extractText(ev.Message); strings.Contains(text, "Automated system notice") {
				notices = append(notices, text)
			}
		}
	}); err != nil {
		t.Fatalf("Continue failed: %v", err)
	}
	if len(notices) != 2 {
		t.Fatalf("expected 2 checkpoint notices (at 12 and 24 steps), got %d: %q", len(notices), notices)
	}
	if strings.Contains(notices[0], "STATE-SNAPSHOT-MARKER") {
		t.Fatalf("first notice must not carry the extra:\n%s", notices[0])
	}
	if !strings.Contains(notices[1], "STATE-SNAPSHOT-MARKER") {
		t.Fatalf("second notice must carry the extra:\n%s", notices[1])
	}
	if hookCalls != 1 {
		t.Fatalf("extra hook invoked %d times, want 1 (even notices only)", hookCalls)
	}
}
