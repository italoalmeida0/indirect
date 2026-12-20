package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

// gateTool is a minimal tool used to exercise the checkpoint gate. When fail is
// set it returns an error result, standing in for a checkpoint call rejected by
// argument validation.
type gateTool struct {
	name     string
	fail     bool
	class    string
	onExec   func(args json.RawMessage)
	lastArgs json.RawMessage
}

func (g *gateTool) Name() string            { return g.name }
func (g *gateTool) Description() string     { return g.name }
func (g *gateTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (g *gateTool) ToolConcurrencyClass(json.RawMessage) string {
	if g.class != "" {
		return g.class
	}
	if g.name == checkpointToolName {
		return ToolConcurrencyRead
	}
	return ToolConcurrencyExclusive
}
func (g *gateTool) Execute(_ context.Context, raw json.RawMessage, _ func(string)) (ToolResult, error) {
	g.lastArgs = append(json.RawMessage(nil), raw...)
	if g.onExec != nil {
		g.onExec(raw)
	}
	if g.fail {
		return ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: "bad checkpoint args"}},
			IsError: true,
		}, nil
	}
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
}

func gateCall(a *Agent, name string) ToolResult {
	return gateCallArgs(a, name, `{}`)
}

func gateCallArgs(a *Agent, name, args string) ToolResult {
	return a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "call_" + name + "_" + args,
		Name:      name,
		Arguments: json.RawMessage(args),
	}, func(AgentEvent) {})
}

func gateText(res ToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	return b.String()
}

// Checkpoint is in soft cooldown at step 0 and step 1 without a notice, then
// opens voluntarily at >= 2 completed work steps and returns to cooldown on
// immediate back-to-back calls.
func TestCheckpointGateVoluntaryAndSoftCooldown(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: checkpointToolName}, &gateTool{name: "bash"}))

	// Step 0: soft cooldown blocks checkpoint.
	res := gateCall(a, checkpointToolName)
	if !res.IsError {
		t.Fatalf("checkpoint must be in cooldown at step 0: %v", res)
	}
	if got := gateText(res); !strings.Contains(got, CheckpointCooldownText) {
		t.Fatalf("block text = %q; want %q", got, CheckpointCooldownText)
	}
	// Other tools are unaffected at step 0.
	if res := gateCall(a, "bash"); res.IsError {
		t.Fatalf("bash must work at turn start: %v", gateText(res))
	}

	// Step 1: still in soft cooldown (< voluntaryCheckpointMinSteps).
	a.noteCheckpointWorkStep()
	if res := gateCall(a, checkpointToolName); !res.IsError || !strings.Contains(gateText(res), CheckpointCooldownText) {
		t.Fatalf("checkpoint must remain in cooldown at workSteps=1: %+v", res)
	}

	// Step 2: voluntary checkpoint allowed!
	a.noteCheckpointWorkStep()
	if res := gateCallArgs(a, checkpointToolName, `{"status":"Finished step 2","working_notes":"- next"}`); res.IsError {
		t.Fatalf("voluntary checkpoint at workSteps=2 must succeed: %v", gateText(res))
	}

	// Immediate back-to-back checkpoint returns to soft cooldown.
	if res := gateCallArgs(a, checkpointToolName, `{"status":"Immediate repeat","working_notes":"- dup"}`); !res.IsError || !strings.Contains(gateText(res), CheckpointCooldownText) {
		t.Fatalf("back-to-back checkpoint must hit cooldown: %+v", res)
	}
}

// Each notice grants a checkpoint slot; after it runs, checkpoint returns to
// cooldown until either 2+ work steps complete or another notice arrives.
func TestCheckpointGateOneUsePerNotice(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: checkpointToolName}, &gateTool{name: "bash"}))

	if nudge := a.grantCheckpointUse(); nudge != CheckpointWarnNudge {
		t.Fatalf("first notice = %q; want %q", nudge, CheckpointWarnNudge)
	}
	if res := gateCallArgs(a, checkpointToolName, `{"status":"First progress update","working_notes":"- step 1"}`); res.IsError {
		t.Fatalf("first checkpoint after notice must run: %v", gateText(res))
	}
	res := gateCall(a, checkpointToolName)
	if !res.IsError || !strings.Contains(gateText(res), CheckpointCooldownText) {
		t.Fatalf("second checkpoint without work steps or notice must hit cooldown: %+v", res)
	}

	if nudge := a.grantCheckpointUse(); nudge != CheckpointWarnNudge {
		t.Fatalf("second notice = %q; want %q", nudge, CheckpointWarnNudge)
	}
	if res := gateCallArgs(a, checkpointToolName, `{"status":"Second progress update","working_notes":"- step 2"}`); res.IsError {
		t.Fatalf("checkpoint after second notice must run: %v", gateText(res))
	}
}

// A second notice while the previous credit is unspent puts every other tool on
// hold; a successful checkpoint lifts the hold.
func TestCheckpointGateHoldBlocksAllButCheckpoint(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: checkpointToolName}, &gateTool{name: "bash"}, &gateTool{name: "question"}))

	if nudge := a.grantCheckpointUse(); nudge != CheckpointWarnNudge {
		t.Fatalf("first notice = %q; want %q", nudge, CheckpointWarnNudge)
	}
	if nudge := a.grantCheckpointUse(); nudge != CheckpointGateNudge {
		t.Fatalf("second notice = %q; want %q", nudge, CheckpointGateNudge)
	}

	for _, name := range []string{"bash", "question"} {
		res := gateCall(a, name)
		if !res.IsError {
			t.Fatalf("%s must be blocked while hold is active: %v", name, res)
		}
		if got := gateText(res); !strings.Contains(got, CheckpointGateBlockPrefix) {
			t.Fatalf("block text for %s = %q; want %q", name, got, CheckpointGateBlockPrefix)
		}
	}

	// checkpoint lifts the hold.
	if res := gateCall(a, checkpointToolName); res.IsError {
		t.Fatalf("checkpoint must run while hold is active: %v", gateText(res))
	}
	if res := gateCall(a, "bash"); res.IsError {
		t.Fatalf("bash must work after checkpoint: %v", gateText(res))
	}
	if res := gateCall(a, checkpointToolName); !res.IsError {
		t.Fatalf("immediate repeat checkpoint must hit cooldown: %v", res)
	}
}

// A failed checkpoint (bad args/validation) must restore exact pre-call gate
// state (both notice credit and voluntary workSteps) without wasting a slot.
func TestCheckpointGateFailedCheckpointRestoresState(t *testing.T) {
	t.Parallel()

	// 1. Notice credit preserved on validation failure.
	a := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: checkpointToolName, fail: true}, &gateTool{name: "bash"}))
	if nudge := a.grantCheckpointUse(); nudge != CheckpointWarnNudge {
		t.Fatalf("notice = %q; want %q", nudge, CheckpointWarnNudge)
	}
	if res := gateCall(a, checkpointToolName); !res.IsError {
		t.Fatalf("failing checkpoint must surface its error: %v", res)
	}
	a.Tools[checkpointToolName] = &gateTool{name: checkpointToolName}
	if res := gateCall(a, checkpointToolName); res.IsError {
		t.Fatalf("retried checkpoint must run with restored credit: %v", gateText(res))
	}

	// 2. Voluntary workSteps preserved on validation failure.
	a2 := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: checkpointToolName, fail: true}, &gateTool{name: "bash"}))
	a2.noteCheckpointWorkStep()
	a2.noteCheckpointWorkStep()
	if res := gateCall(a2, checkpointToolName); !res.IsError {
		t.Fatalf("failing voluntary checkpoint must surface error: %v", res)
	}
	a2.Tools[checkpointToolName] = &gateTool{name: checkpointToolName}
	if res := gateCall(a2, checkpointToolName); res.IsError {
		t.Fatalf("retried voluntary checkpoint must succeed after restored workSteps: %v", gateText(res))
	}
}

// Without checkpoint in the registry the gate is a no-op (talk mode and
// stripped toolsets keep working).
func TestCheckpointGateNoopWithoutCheckpointTool(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, "test", "", NewRegistry(&gateTool{name: "bash"}))

	a.grantCheckpointUse()
	a.grantCheckpointUse() // would escalate to hold if gate were active
	if res := gateCall(a, "bash"); res.IsError {
		t.Fatalf("bash must work without checkpoint tool: %v", gateText(res))
	}
}

// Every turn restarts the gate clean: a hold carried over from a previous
// runLoop is cleared once a new turn starts.
func TestCheckpointGateResetsAtTurnStart(t *testing.T) {
	t.Parallel()
	a := NewAgent(&scriptedClient{
		responses: [][]provider.Event{
			{
				provider.EventTextDelta{Delta: "done"},
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "done"}},
					},
				},
			},
		},
	}, "test-model", "system", NewRegistry(&gateTool{name: checkpointToolName}, &gateTool{name: "bash"}))

	a.grantCheckpointUse()
	a.grantCheckpointUse() // escalate to hold
	if !a.checkpointHoldActive() {
		t.Fatal("hold must be active before turn starts")
	}

	if err := a.Continue(context.Background(), nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if a.checkpointHoldActive() {
		t.Fatal("hold must be cleared at turn start")
	}
	if res := gateCall(a, checkpointToolName); !res.IsError {
		t.Fatalf("checkpoint must be in cooldown at start of new turn: %v", res)
	}
	if res := gateCall(a, "bash"); res.IsError {
		t.Fatalf("bash must work in the new turn: %v", gateText(res))
	}
}

// Phase-A checkpoint hoisting: a batch [read("a.go"), checkpoint(...), edit("b.go")]
// during active hold executes checkpoint FIRST, lifts hold, runs read + edit in
// parallel, and settles results in exact original order [read, checkpoint, edit].
func TestCheckpointPhaseAHoistingLiftsHoldAndPreservesOrder(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var execOrder []string
	var activeNonCp int32
	var maxConcurrentNonCp int32

	recordStart := func(label string) {
		mu.Lock()
		execOrder = append(execOrder, label)
		mu.Unlock()
	}

	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(_ context.Context, callID string, _ json.RawMessage) (ToolResult, error) {
			recordStart("read")
			cur := atomic.AddInt32(&activeNonCp, 1)
			for {
				prev := atomic.LoadInt32(&maxConcurrentNonCp)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxConcurrentNonCp, prev, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			atomic.AddInt32(&activeNonCp, -1)
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "read-ok"}}}, nil
		},
	}
	editTool := &classifiedTestTool{
		name:  "edit",
		class: ToolConcurrencyWritePath,
		onRun: func(_ context.Context, callID string, _ json.RawMessage) (ToolResult, error) {
			recordStart("edit")
			cur := atomic.AddInt32(&activeNonCp, 1)
			for {
				prev := atomic.LoadInt32(&maxConcurrentNonCp)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxConcurrentNonCp, prev, cur) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			atomic.AddInt32(&activeNonCp, -1)
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "edit-ok"}}}, nil
		},
	}
	cpTool := &gateTool{
		name:  checkpointToolName,
		class: ToolConcurrencyRead,
		onExec: func(_ json.RawMessage) {
			recordStart("checkpoint")
		},
	}

	a := NewAgent(nil, "test-model", "", NewRegistry(readTool, editTool, cpTool))
	a.grantCheckpointUse()
	a.grantCheckpointUse() // hold active
	if !a.checkpointHoldActive() {
		t.Fatal("expected hold to be active")
	}

	var resultOrder []string
	sink := func(ev AgentEvent) {
		if r, ok := ev.(EvToolResult); ok {
			resultOrder = append(resultOrder, r.ID)
		}
	}

	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "call_read", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			provider.ToolCallBlock{ID: "call_cp", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"Completed audit of a.go; patching b.go next.","working_notes":"- a.go verified"}`)},
			provider.ToolCallBlock{ID: "call_edit", Name: "edit", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		},
	}

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), msg, sink)
	if hadErr {
		t.Fatalf("expected all 3 calls to succeed after hoisted checkpoint lifted hold, got: %+v", toolMsg.Content)
	}
	if a.checkpointHoldActive() {
		t.Fatal("hold must be lifted after hoisted checkpoint succeeded")
	}

	mu.Lock()
	firstExec := ""
	if len(execOrder) > 0 {
		firstExec = execOrder[0]
	}
	orderCopy := append([]string(nil), execOrder...)
	mu.Unlock()
	if firstExec != "checkpoint" {
		t.Fatalf("expected checkpoint to execute FIRST via Phase-A hoisting, got execOrder=%v", orderCopy)
	}
	if got := atomic.LoadInt32(&maxConcurrentNonCp); got < 2 {
		t.Fatalf("expected read(a.go) and edit(b.go) to run concurrently after hoisted checkpoint, maxConcurrent=%d", got)
	}

	wantOrder := []string{"call_read", "call_cp", "call_edit"}
	if len(resultOrder) != len(wantOrder) {
		t.Fatalf("resultOrder = %v, want %v", resultOrder, wantOrder)
	}
	for i := range wantOrder {
		if resultOrder[i] != wantOrder[i] {
			t.Fatalf("EvToolResult order[%d] = %q, want %q (full=%v)", i, resultOrder[i], wantOrder[i], resultOrder)
		}
		tr := toolMsg.Content[i].(provider.ToolResultBlock)
		if tr.CallID != wantOrder[i] || tr.IsError {
			t.Fatalf("toolMsg.Content[%d] = (callID=%q, isErr=%v), want (%q, false)", i, tr.CallID, tr.IsError, wantOrder[i])
		}
	}
}

// If a hoisted checkpoint fails validation while hold is active, hold MUST stay
// active and sibling tools in the same batch MUST remain blocked.
func TestCheckpointPhaseAHoistingFailedCheckpointKeepsHold(t *testing.T) {
	t.Parallel()

	var readRan, editRan bool
	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(_ context.Context, _ string, _ json.RawMessage) (ToolResult, error) {
			readRan = true
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "read-ok"}}}, nil
		},
	}
	editTool := &classifiedTestTool{
		name:  "edit",
		class: ToolConcurrencyWritePath,
		onRun: func(_ context.Context, _ string, _ json.RawMessage) (ToolResult, error) {
			editRan = true
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "edit-ok"}}}, nil
		},
	}
	cpTool := &gateTool{name: checkpointToolName, fail: true}

	a := NewAgent(nil, "test-model", "", NewRegistry(readTool, editTool, cpTool))
	a.grantCheckpointUse()
	a.grantCheckpointUse() // hold active

	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: "call_read", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
			provider.ToolCallBlock{ID: "call_cp", Name: "checkpoint", Arguments: json.RawMessage(`{"status":"short","working_notes":""}`)},
			provider.ToolCallBlock{ID: "call_edit", Name: "edit", Arguments: json.RawMessage(`{"path":"b.go"}`)},
		},
	}

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), msg, nil)
	if !hadErr {
		t.Fatal("expected batch error when hoisted checkpoint fails validation")
	}
	if !a.checkpointHoldActive() {
		t.Fatal("hold must remain active after failed checkpoint")
	}
	if readRan || editRan {
		t.Fatalf("sibling tools must NOT run when hoisted checkpoint failed: readRan=%v editRan=%v", readRan, editRan)
	}
	if len(toolMsg.Content) != 3 {
		t.Fatalf("expected 3 results in original order, got %d", len(toolMsg.Content))
	}
	trRead := toolMsg.Content[0].(provider.ToolResultBlock)
	trCP := toolMsg.Content[1].(provider.ToolResultBlock)
	trEdit := toolMsg.Content[2].(provider.ToolResultBlock)
	if trRead.CallID != "call_read" || !trRead.IsError || !strings.Contains(toolResultText(trRead), CheckpointGateBlockPrefix) {
		t.Fatalf("read result = %+v, want hold block error", trRead)
	}
	if trCP.CallID != "call_cp" || !trCP.IsError || !strings.Contains(toolResultText(trCP), "bad checkpoint args") {
		t.Fatalf("checkpoint result = %+v, want validation error", trCP)
	}
	if trEdit.CallID != "call_edit" || !trEdit.IsError || !strings.Contains(toolResultText(trEdit), CheckpointGateBlockPrefix) {
		t.Fatalf("edit result = %+v, want hold block error", trEdit)
	}
}

// Cross-harness checkpoint arg aliases {progress, notes} canonicalize cleanly
// to {status, working_notes}, while retired legacy tool name "summary" is rejected
// with a suggestion hint pointing at "checkpoint".
func TestCheckpointArgAliasesAndLegacySummaryRejected(t *testing.T) {
	t.Parallel()

	cpTool := &gateTool{name: checkpointToolName}
	a := NewAgent(nil, "test-model", "", NewRegistry(cpTool))
	a.noteCheckpointWorkStep()
	a.noteCheckpointWorkStep()

	res := gateCallArgs(a, "checkpoint", `{"progress":"Updated router and verified handlers.","notes":"- router.go patched"}`)
	if res.IsError {
		t.Fatalf("checkpoint call with cross-harness aliases failed: %s", gateText(res))
	}

	var got map[string]string
	if err := json.Unmarshal(cpTool.lastArgs, &got); err != nil {
		t.Fatalf("unmarshal aliased args: %v (raw=%s)", err, string(cpTool.lastArgs))
	}
	if got["status"] != "Updated router and verified handlers." {
		t.Fatalf("aliased status = %q", got["status"])
	}
	if got["working_notes"] != "- router.go patched" {
		t.Fatalf("aliased working_notes = %q", got["working_notes"])
	}

	legacyRes := gateCallArgs(a, "summary", `{"status":"Updated router and verified handlers.","working_notes":"- router.go patched"}`)
	if !legacyRes.IsError || !strings.Contains(gateText(legacyRes), `did you mean "checkpoint"?`) {
		t.Fatalf("expected unknown tool hint for legacy summary, got: %+v", legacyRes)
	}
}

// Phase-A checkpoint hoisting with [finish_entire_request, checkpoint] under
// PersistentTurns=true while checkpoint hold is active MUST settle BOTH calls
// (emitting EvToolResult and committing matching ToolResultBlocks in exact
// original call order) so the hoisted checkpoint never leaves an orphaned
// tool_use or stuck UI row.
func TestCheckpointPhaseAHoistingWithFinishEntireRequestSettlesBoth(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var execOrder []string
	recordExec := func(name string) {
		mu.Lock()
		execOrder = append(execOrder, name)
		mu.Unlock()
	}

	finishTool := &gateTool{
		name: "finish_entire_request",
		onExec: func(_ json.RawMessage) {
			recordExec("finish_entire_request")
		},
	}
	cpTool := &gateTool{
		name:  checkpointToolName,
		class: ToolConcurrencyRead,
		onExec: func(_ json.RawMessage) {
			recordExec("checkpoint")
		},
	}

	a := NewAgent(nil, "test-model", "", NewRegistry(finishTool, cpTool))
	a.PersistentTurns = true
	a.CompletionTool = "finish_entire_request"
	a.grantCheckpointUse()
	a.grantCheckpointUse() // hold active
	if !a.checkpointHoldActive() {
		t.Fatal("expected checkpoint hold to be active")
	}

	var committed []provider.Message
	a.OnMessageAppended = func(m provider.Message) {
		committed = append(committed, m)
	}

	var eventOrder []string
	sink := func(ev AgentEvent) {
		if r, ok := ev.(EvToolResult); ok {
			eventOrder = append(eventOrder, r.ID)
		}
	}

	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{
				ID:        "call_finish",
				Name:      "finish_entire_request",
				Arguments: json.RawMessage(`{"final_message_to_user":"All done."}`),
			},
			provider.ToolCallBlock{
				ID:        "call_cp",
				Name:      "checkpoint",
				Arguments: json.RawMessage(`{"status":"Final checkpoint before completion.","working_notes":"- verified"}`),
			},
		},
	}

	toolMsg, hadErr, _ := a.executeToolsBatch(context.Background(), msg, sink)
	if hadErr {
		t.Fatalf("expected both finish_entire_request and hoisted checkpoint to succeed, got: %+v", toolMsg.Content)
	}
	if a.checkpointHoldActive() {
		t.Fatal("checkpoint hold must be lifted after hoisted checkpoint executed")
	}

	// Hoisted checkpoint executed FIRST to lift the hold, then finish_entire_request ran.
	mu.Lock()
	gotExec := append([]string(nil), execOrder...)
	mu.Unlock()
	if len(gotExec) != 2 || gotExec[0] != "checkpoint" || gotExec[1] != "finish_entire_request" {
		t.Fatalf("execOrder = %v, want [checkpoint finish_entire_request]", gotExec)
	}

	// Both EvToolResult events and returned ToolResultBlocks settled in exact call order.
	wantIDs := []string{"call_finish", "call_cp"}
	if len(eventOrder) != len(wantIDs) {
		t.Fatalf("EvToolResult order = %v, want %v", eventOrder, wantIDs)
	}
	if len(toolMsg.Content) != len(wantIDs) {
		t.Fatalf("len(toolMsg.Content) = %d, want %d", len(toolMsg.Content), len(wantIDs))
	}
	for i, wantID := range wantIDs {
		if eventOrder[i] != wantID {
			t.Fatalf("EvToolResult[%d] = %q, want %q (full=%v)", i, eventOrder[i], wantID, eventOrder)
		}
		tr := toolMsg.Content[i].(provider.ToolResultBlock)
		if tr.CallID != wantID || tr.IsError {
			t.Fatalf("toolMsg.Content[%d] = (callID=%q, isErr=%v), want (%q, false)", i, tr.CallID, tr.IsError, wantID)
		}
	}

	// PersistentTurns committed one RoleTool message per settled call in exact order
	// (both to a.History() and via OnMessage / WAL).
	hist := a.History()
	if len(hist) != len(wantIDs) || len(committed) != len(wantIDs) {
		t.Fatalf("committed len=%d hist len=%d, want %d", len(committed), len(hist), len(wantIDs))
	}
	for i, wantID := range wantIDs {
		for label, m := range map[string]provider.Message{"history": hist[i], "onMessage": committed[i]} {
			if m.Role != provider.RoleTool || len(m.Content) != 1 {
				t.Fatalf("%s[%d] = %+v, want single ToolResultBlock RoleTool", label, i, m)
			}
			tr := m.Content[0].(provider.ToolResultBlock)
			if tr.CallID != wantID || tr.IsError {
				t.Fatalf("%s[%d] ToolResultBlock = (callID=%q, isErr=%v), want (%q, false)", label, i, tr.CallID, tr.IsError, wantID)
			}
		}
	}
}
