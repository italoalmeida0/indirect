package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/provider"
)

type modelSwitchRecordingClient struct {
	mu       sync.Mutex
	requests []provider.Request
	steps    []func(req provider.Request) ([]provider.Event, error)
}

func (c *modelSwitchRecordingClient) Name() string { return "model-switch-test" }

func (c *modelSwitchRecordingClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	var step func(provider.Request) ([]provider.Event, error)
	if idx < len(c.steps) {
		step = c.steps[idx]
	}
	c.mu.Unlock()
	if step == nil {
		return nil, errors.New("unexpected extra LLM call")
	}
	evs, err := step(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func okTextStep(text string) func(provider.Request) ([]provider.Event, error) {
	return func(provider.Request) ([]provider.Event, error) {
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
	}
}

func countModelSwitchMessages(msgs []provider.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Meta != nil && m.Meta["model_switch"] == "true" {
			n++
		}
	}
	return n
}

func TestModelSwitchNoHandoffOnNewSessionOrSameModel(t *testing.T) {
	t.Parallel()
	client := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			okTextStep("turn 1 ok"),
			okTextStep("turn 2 ok"),
		},
	}
	a := NewAgent(client, "claude-opus-4-6", "sys", NewRegistry())
	a.CompletionTool = ""

	if err := a.Prompt(context.Background(), "hello", nil, nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if countModelSwitchMessages(a.History()) != 0 {
		t.Fatalf("brand-new session must not inject model_switch: %+v", a.History())
	}
	if a.LastModel != "claude-opus-4-6" {
		t.Fatalf("LastModel = %q, want claude-opus-4-6", a.LastModel)
	}
	hist := a.History()
	if got := hist[len(hist)-1].Meta["model"]; got != "claude-opus-4-6" {
		t.Fatalf("assistant Meta[model] = %q, want claude-opus-4-6", got)
	}

	// Turn 2 with same model (case-insensitive match) -> still 0 model_switch messages.
	a.Model = "CLAUDE-OPUS-4-6"
	if err := a.Prompt(context.Background(), "follow up", nil, nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if countModelSwitchMessages(a.History()) != 0 {
		t.Fatalf("same-model turn must not inject model_switch: %+v", a.History())
	}
}

func TestModelSwitchBetweenTurnsInjectsHandoffAndNotePrefixShift(t *testing.T) {
	t.Parallel()

	client := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			// Turn 1 step 1: read, edit, bash(ok), bash(err), checkpoint
			func(req provider.Request) ([]provider.Event, error) {
				return makeToolTurn(
					provider.ToolCallBlock{ID: "r1", Name: "read", Arguments: json.RawMessage(`{"path":"pkg/alpha.go"}`)},
					provider.ToolCallBlock{ID: "r2", Name: "read", Arguments: json.RawMessage(`{"path":"pkg/beta.go"}`)},
					provider.ToolCallBlock{ID: "e1", Name: "edit", Arguments: json.RawMessage(`{"path":"pkg/beta.go"}`)},
					provider.ToolCallBlock{ID: "b1", Name: "bash", Arguments: json.RawMessage(`{"command":"go test ./pkg/...","summary":"Run pkg tests"}`)},
					provider.ToolCallBlock{ID: "b2", Name: "bash", Arguments: json.RawMessage(`{"command":"go vet ./..."}`)},
					provider.ToolCallBlock{ID: "cp1", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"Edited beta.go and ran pkg tests.","working_notes":"- beta.go updated\n- next: fix vet warning"}`)},
				), nil
			},
			// Turn 1 step 2: finish text
			okTextStep("turn 1 done"),
			// Turn 2 (after switching model): verify handoff arrived in req.Messages
			okTextStep("turn 2 continued"),
		},
	}

	reg := NewRegistry(
		&classifiedTestTool{name: "read", class: ToolConcurrencyRead},
		&classifiedTestTool{name: "edit", class: ToolConcurrencyWritePath},
		&classifiedTestTool{
			name:  "bash",
			class: ToolConcurrencyExclusive,
			onRun: func(_ context.Context, callID string, _ json.RawMessage) (ToolResult, error) {
				if callID == "b2" {
					return ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: "vet error"}}}, nil
				}
				return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "PASS"}}}, nil
			},
		},
		&gateTool{name: "checkpoint"},
	)

	a := NewAgent(client, "claude-opus-4-6", "sys", reg)
	a.CompletionTool = ""
	// Allow voluntary checkpoint immediately by seeding 2 work steps on turn 1 via BeforeToolExecute or letting notice/disable?
	// Turn 1 has checkpoint inside step 1 (before 2 work steps complete), so grant credit via a hook or run 2 steps.
	// Even cleaner: disable checkpoint gate cooldown? No, let's do 2 tool steps before checkpoint so it's 100% realistic!
	client.steps = []func(provider.Request) ([]provider.Event, error){
		func(provider.Request) ([]provider.Event, error) {
			return makeToolTurn(
				provider.ToolCallBlock{ID: "r1", Name: "read", Arguments: json.RawMessage(`{"path":"pkg/alpha.go"}`)},
				provider.ToolCallBlock{ID: "r2", Name: "read", Arguments: json.RawMessage(`{"path":"pkg/beta.go"}`)},
			), nil
		},
		func(provider.Request) ([]provider.Event, error) {
			return makeToolTurn(
				provider.ToolCallBlock{ID: "e1", Name: "edit", Arguments: json.RawMessage(`{"path":"pkg/beta.go"}`)},
				provider.ToolCallBlock{ID: "b1", Name: "bash", Arguments: json.RawMessage(`{"command":"go test ./pkg/...","summary":"Run pkg tests"}`)},
				provider.ToolCallBlock{ID: "b2", Name: "bash", Arguments: json.RawMessage(`{"command":"go vet ./..."}`)},
			), nil
		},
		func(provider.Request) ([]provider.Event, error) {
			return makeToolTurn(
				provider.ToolCallBlock{ID: "cp1", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"Edited beta.go and ran pkg tests.","working_notes":"- beta.go updated\n- next: fix vet warning"}`)},
			), nil
		},
		okTextStep("turn 1 done"),
		okTextStep("turn 2 continued"),
	}

	a.ModelSwitchExtra = func() string {
		return "Active goal: Finish migration\nChecklist: [ ] run vet"
	}

	if err := a.Prompt(context.Background(), "start work", nil, nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	a.mu.Lock()
	epochBefore := a.cachePrefixEpoch
	a.mu.Unlock()

	// Switch model for turn 2.
	a.Model = "gpt-5.4"
	if err := a.Prompt(context.Background(), "continue", nil, nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	a.mu.Lock()
	epochAfter := a.cachePrefixEpoch
	a.mu.Unlock()
	if epochAfter <= epochBefore {
		t.Fatalf("expected NotePrefixShift to advance cachePrefixEpoch: before=%d after=%d", epochBefore, epochAfter)
	}

	if countModelSwitchMessages(a.History()) != 1 {
		t.Fatalf("expected exactly 1 model_switch message, got %d", countModelSwitchMessages(a.History()))
	}

	turn2Req := client.requests[len(client.requests)-1]
	lastMsg := turn2Req.Messages[len(turn2Req.Messages)-1]
	if lastMsg.Meta["model_switch"] != "true" || lastMsg.Meta["from_model"] != "claude-opus-4-6" || lastMsg.Meta["to_model"] != "gpt-5.4" {
		t.Fatalf("unexpected model_switch meta: %+v", lastMsg.Meta)
	}
	handoff := extractText(lastMsg)
	for _, want := range []string{
		"<system-reminder>",
		`<model_switch from="claude-opus-4-6" to="gpt-5.4">`,
		"</model_switch>",
		"</system-reminder>",
		"- beta.go updated",
		"next: fix vet warning",
		"Active goal: Finish migration",
		"Modified: pkg/beta.go",
		"Read: pkg/alpha.go",
		"bash: Run pkg tests [ok]",
		"`go vet ./...` [error]",
		"session_history",
		"checkpoint",
	} {
		if !strings.Contains(handoff, want) {
			t.Fatalf("handoff missing %q:\n%s", want, handoff)
		}
	}
	// pkg/beta.go was modified so it must NOT appear under Read.
	if idx := strings.Index(handoff, "Read:"); idx >= 0 {
		lineEnd := strings.IndexByte(handoff[idx:], '\n')
		readLine := handoff[idx:]
		if lineEnd > 0 {
			readLine = handoff[idx : idx+lineEnd]
		}
		if strings.Contains(readLine, "pkg/beta.go") {
			t.Fatalf("modified file pkg/beta.go must be excluded from Read list: %q", readLine)
		}
	}
}

func TestModelSwitchRetryIdempotency(t *testing.T) {
	t.Parallel()
	attempt := 0
	client := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			okTextStep("turn 1 from model-a"),
			func(req provider.Request) ([]provider.Event, error) {
				attempt++
				return nil, errors.New("HTTP 503: service unavailable")
			},
			func(req provider.Request) ([]provider.Event, error) {
				attempt++
				return nil, errors.New("HTTP 503: service unavailable")
			},
			okTextStep("turn 2 from model-b after retries"),
		},
	}

	a := NewAgent(client, "model-a", "sys", NewRegistry())
	a.CompletionTool = ""
	a.RetrySchedule = []time.Duration{time.Millisecond}

	if err := a.Prompt(context.Background(), "turn 1", nil, nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	a.Model = "model-b"
	if err := a.Prompt(context.Background(), "turn 2", nil, nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if attempt != 2 {
		t.Fatalf("expected 2 retry failures before success, got %d", attempt)
	}
	if got := countModelSwitchMessages(a.History()); got != 1 {
		t.Fatalf("model_switch must NOT duplicate across retries, got %d", got)
	}
}

func TestModelSwitchMidTurnViaBeforeRequest(t *testing.T) {
	t.Parallel()

	stepNum := 0
	client := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				return makeToolTurn(provider.ToolCallBlock{
					ID:        "r1",
					Name:      "read",
					Arguments: json.RawMessage(`{"path":"src/main.go"}`),
				}), nil
			},
			okTextStep("finished on model-b"),
		},
	}

	a := NewAgent(client, "model-a", "sys", NewRegistry(&classifiedTestTool{name: "read", class: ToolConcurrencyRead}))
	a.CompletionTool = ""
	a.BeforeRequest = func(_ context.Context) error {
		stepNum++
		if stepNum == 2 {
			a.Model = "model-b"
		}
		return nil
	}

	if err := a.Prompt(context.Background(), "inspect main", nil, nil); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if len(client.requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(client.requests))
	}
	if client.requests[0].Model != "model-a" || client.requests[1].Model != "model-b" {
		t.Fatalf("models = [%s, %s], want [model-a, model-b]", client.requests[0].Model, client.requests[1].Model)
	}
	if got := countModelSwitchMessages(a.History()); got != 1 {
		t.Fatalf("expected 1 mid-turn model_switch handoff, got %d", got)
	}
	lastReqMsg := client.requests[1].Messages[len(client.requests[1].Messages)-1]
	if lastReqMsg.Meta["model_switch"] != "true" || !strings.Contains(extractText(lastReqMsg), "src/main.go") {
		t.Fatalf("mid-turn handoff missing expected workspace ledger: %+v", lastReqMsg)
	}
}

func TestModelSwitchHotWindowAndLegacyFallback(t *testing.T) {
	t.Parallel()

	// 1. Hot-window restart (baseMsgIdx > 0, no assistant in resident slice, LastModel seeded).
	client := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){
			okTextStep("resumed on gpt-5"),
		},
	}
	a := NewAgent(client, "gpt-5", "sys", NewRegistry())
	a.CompletionTool = ""
	a.SetBaseMsgIdx(12)
	a.LastModel = "claude-opus-4-6"

	if err := a.Prompt(context.Background(), "continue after restart", nil, nil); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if got := countModelSwitchMessages(a.History()); got != 1 {
		t.Fatalf("expected 1 model_switch handoff on hot-window restart, got %d", got)
	}
	if got := client.requests[0].Messages[len(client.requests[0].Messages)-1].Meta["from_model"]; got != "claude-opus-4-6" {
		t.Fatalf("from_model = %q, want claude-opus-4-6", got)
	}

	// 2. Legacy transcript without Meta["model"] and without LastModel must NOT trigger bogus switch.
	client2 := &modelSwitchRecordingClient{
		steps: []func(provider.Request) ([]provider.Event, error){okTextStep("ok")},
	}
	a2 := NewAgent(client2, "gpt-5", "sys", NewRegistry())
	a2.CompletionTool = ""
	a2.SetMessages([]provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "old"}}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "legacy reply"}}},
	})
	if err := a2.Prompt(context.Background(), "new", nil, nil); err != nil {
		t.Fatalf("Prompt2: %v", err)
	}
	if got := countModelSwitchMessages(a2.History()); got != 0 {
		t.Fatalf("legacy transcript without model metadata or LastModel must not trigger bogus switch, got %d", got)
	}

	// 3. ReasoningBlock.SourceModel fallback when Meta["model"] is absent.
	msgsWithReasoning := []provider.Message{
		{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ReasoningBlock{Summary: "thought", SourceModel: "claude-sonnet-4-6"},
				provider.TextBlock{Text: "done"},
			},
		},
	}
	if got := LastObservedAssistantModel(msgsWithReasoning, "fallback"); got != "claude-sonnet-4-6" {
		t.Fatalf("LastObservedAssistantModel(ReasoningBlock) = %q, want claude-sonnet-4-6", got)
	}
}

func TestBuildModelSwitchHandoffCapAndCompactionExtraction(t *testing.T) {
	t.Parallel()

	msgs := []provider.Message{
		// Pre-compaction messages (should be excluded from workspace ledger after compaction boundary)
		{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "old_e", Name: "edit", Arguments: json.RawMessage(`{"path":"stale_before_compact.go"}`)},
			},
		},
		{
			Role:    provider.RoleUser,
			Meta:    map[string]string{"compaction": "true"},
			Content: []provider.Content{provider.TextBlock{Text: "<system-reminder>## Context Summary (compacted)\n\nolder</system-reminder>"}},
		},
		// Post-compaction checkpoints (canonical) + errored edit (skipped) + widget_set
		{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "c0", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"First progress","working_notes":"CANON_NOTE_1: verified auth"}`)},
				provider.ToolCallBlock{ID: "c1", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"New checkpoint status","working_notes":"CANON_NOTE_2: verified router"}`)},
				provider.ToolCallBlock{ID: "err_w", Name: "write", Arguments: json.RawMessage(`{"path":"failed_write.go"}`)},
				provider.ToolCallBlock{ID: "ok_w", Name: "widget_set", Arguments: json.RawMessage(`{"id":"perf_chart","content":"..."}`)},
			},
		},
		{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{CallID: "c0", Content: []provider.Content{provider.TextBlock{Text: "ok"}}},
				provider.ToolResultBlock{CallID: "c1", Content: []provider.Content{provider.TextBlock{Text: "ok"}}},
				provider.ToolResultBlock{CallID: "err_w", IsError: true, Content: []provider.Content{provider.TextBlock{Text: "denied"}}},
				provider.ToolResultBlock{CallID: "ok_w", Content: []provider.Content{provider.TextBlock{Text: "ok"}}},
			},
		},
	}

	// Verify ExtractSummaryCheckpoints extracts canonical checkpoint.working_notes.
	cps := ExtractSummaryCheckpoints(msgs)
	if len(cps) != 2 || cps[0] != "CANON_NOTE_1: verified auth" || cps[1] != "CANON_NOTE_2: verified router" {
		t.Fatalf("ExtractSummaryCheckpoints = %q, want [CANON_NOTE_1, CANON_NOTE_2]", cps)
	}

	// Verify BuildModelSwitchHandoff skips stale_before_compact.go and errored failed_write.go,
	// includes widget:perf_chart, and enforces the ~3,200 rune hard cap while keeping closing tags intact.
	hugeExtra := strings.Repeat("live-state-entry-with-unicode-é ", 200)
	handoff := BuildModelSwitchHandoff("claude-opus-4-6", "gpt-5.4", msgs, hugeExtra)
	if runes := utf8.RuneCountInString(handoff); runes > modelSwitchMaxTotalRunes {
		t.Fatalf("handoff exceeded %d runes: got %d", modelSwitchMaxTotalRunes, runes)
	}
	if !strings.HasPrefix(handoff, "<system-reminder>\n<model_switch ") || !strings.HasSuffix(handoff, "</model_switch>\n</system-reminder>") {
		t.Fatalf("handoff wrapper broken:\n%s", handoff)
	}
	if strings.Contains(handoff, "stale_before_compact.go") {
		t.Fatalf("pre-compaction file leaked into workspace ledger:\n%s", handoff)
	}
	if strings.Contains(handoff, "failed_write.go") {
		t.Fatalf("errored write leaked into workspace ledger:\n%s", handoff)
	}
	for _, want := range []string{"CANON_NOTE_1: verified auth", "CANON_NOTE_2: verified router", "widget:perf_chart"} {
		if !strings.Contains(handoff, want) {
			t.Fatalf("handoff missing %q:\n%s", want, handoff)
		}
	}

	// Verify SerializeConversation skips synthetic model_switch handoff messages
	// so compaction summarizers never echo <model_switch> scaffolding into FoldBlocks.
	serialized := SerializeConversation([]provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "real user prompt"}}},
		{
			Role:    provider.RoleUser,
			Meta:    map[string]string{"model_switch": "true", "from_model": "claude-opus-4-6", "to_model": "gpt-5.4"},
			Content: []provider.Content{provider.TextBlock{Text: handoff}},
		},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "real assistant reply"}}},
	})
	if strings.Contains(serialized, "<model_switch") || strings.Contains(serialized, "CANON_NOTE_1") {
		t.Fatalf("SerializeConversation must skip Meta[model_switch]=true messages:\n%s", serialized)
	}
	if !strings.Contains(serialized, "real user prompt") || !strings.Contains(serialized, "real assistant reply") {
		t.Fatalf("SerializeConversation dropped non-synthetic messages:\n%s", serialized)
	}
}
