package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type failingSwitchTool struct {
	name      string
	failUntil int
	calls     int
}

func (f *failingSwitchTool) Name() string            { return f.name }
func (f *failingSwitchTool) Description() string     { return "test failing tool" }
func (f *failingSwitchTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f *failingSwitchTool) Execute(_ context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	f.calls++
	if f.calls <= f.failUntil {
		return ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: "boom"}}}, nil
	}
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
}

func TestMistakeTrackerWarnsAt3AndStopsAt6AndResetsOnSuccess(t *testing.T) {
	t.Parallel()
	// 1. 6 consecutive all-error tool steps -> warning at 3, clean stop with ErrConsecutiveToolErrors at 6.
	ft := &failingSwitchTool{name: "edit", failUntil: 10}
	var responses [][]provider.Event
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("err_%d", i)
		responses = append(responses, []provider.Event{
			provider.EventDone{
				Stop: provider.StopToolUse,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{provider.ToolCallBlock{
						ID: id, Name: "edit", Arguments: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)),
					}},
				},
			},
		})
	}
	client := &scriptedClient{responses: responses}
	a := NewAgent(client, "m", "", NewRegistry(ft))
	err := a.Prompt(context.Background(), "fix bug", nil, nil)
	if !errors.Is(err, ErrConsecutiveToolErrors) {
		t.Fatalf("expected ErrConsecutiveToolErrors, got %v", err)
	}
	if ft.calls != 6 {
		t.Fatalf("expected stop after 6 failed steps, got %d calls", ft.calls)
	}
	warnCount := 0
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == ConsecutiveToolErrorNudgeText {
			warnCount++
		}
		if m.Role == provider.RoleTool {
			for _, c := range m.Content {
				if tr, ok := c.(provider.ToolResultBlock); ok && strings.Contains(toolResultText(tr), ConsecutiveToolErrorNudgeText) {
					warnCount++
				}
			}
		}
	}
	if warnCount != 1 {
		t.Fatalf("expected 1 diagnostic warning at step 3, got %d", warnCount)
	}

	// 2. Any successful tool call resets counter to 0 (5 fails -> 1 success -> 5 fails -> done succeeds!).
	ft2 := &failingSwitchTool{name: "edit", failUntil: 0}
	stepFail := func(i int) bool { return i != 5 } // step 5 succeeds!
	var callIdx int
	dynTool := &classifiedTestTool{
		name:  "edit",
		class: ToolConcurrencyExclusive,
		onRun: func(_ context.Context, _ string, _ json.RawMessage) (ToolResult, error) {
			idx := callIdx
			callIdx++
			if stepFail(idx) {
				return ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: "err"}}}, nil
			}
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
		},
	}
	_ = ft2
	var resp2 [][]provider.Event
	for i := 0; i < 11; i++ {
		resp2 = append(resp2, []provider.Event{
			provider.EventDone{
				Stop: provider.StopToolUse,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{provider.ToolCallBlock{
						ID: fmt.Sprintf("c%d", i), Name: "edit", Arguments: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)),
					}},
				},
			},
		})
	}
	resp2 = append(resp2, []provider.Event{
		provider.EventDone{
			Stop:    provider.StopEnd,
			Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "recovered"}}},
		},
	})
	a2 := NewAgent(&scriptedClient{responses: resp2}, "m", "", NewRegistry(dynTool))
	if err := a2.Prompt(context.Background(), "recover", nil, nil); err != nil {
		t.Fatalf("expected success after reset at step 5, got %v", err)
	}
}

func TestCanonicalJSONToolLoopKeyAndExemptionsAndEvidenceVelocity(t *testing.T) {
	t.Parallel()
	// 1. Key-sorted canonicalization catches reordered JSON keys.
	k1 := canonicalToolLoopKey("search", json.RawMessage(`{"b": 2, "a": {"z": 1, "y": 2}}`))
	k2 := canonicalToolLoopKey("search", json.RawMessage(`{"a":{"y":2,"z":1},"b":2}`))
	if k1 != k2 {
		t.Fatalf("canonical keys differ: %q vs %q", k1, k2)
	}
	for _, exempt := range []string{"todo", "checkpoint", "read_board", "swarm_wait"} {
		if !toolLoopExempt(exempt) {
			t.Fatalf("expected %q to be toolLoopExempt", exempt)
		}
	}

	// 2. Output evidence-velocity stagnation nudge when 4 consecutive search calls
	// tweak flags/patterns yet return identical empty results.
	emptySearch := &classifiedTestTool{
		name:  "search",
		class: ToolConcurrencyRead,
		onRun: func(_ context.Context, _ string, _ json.RawMessage) (ToolResult, error) {
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "No matches found."}}}, nil
		},
	}
	var responses [][]provider.Event
	for i := 0; i < 4; i++ {
		responses = append(responses, []provider.Event{
			provider.EventDone{
				Stop: provider.StopToolUse,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{provider.ToolCallBlock{
						ID:        fmt.Sprintf("s%d", i),
						Name:      "search",
						Arguments: json.RawMessage(fmt.Sprintf(`{"pattern":"foo_%d"}`, i)),
					}},
				},
			},
		})
	}
	responses = append(responses, []provider.Event{
		provider.EventDone{
			Stop:    provider.StopEnd,
			Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "pivoted"}}},
		},
	})
	a := NewAgent(&scriptedClient{responses: responses}, "m", "", NewRegistry(emptySearch))
	if err := a.Prompt(context.Background(), "find foo", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	foundEvidenceNudge := false
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == EvidenceStagnationNudgeText {
			foundEvidenceNudge = true
		}
	}
	if !foundEvidenceNudge {
		t.Fatal("expected EvidenceStagnationNudgeText after 4 identical empty search outputs")
	}
}

func TestParaphraseReasoningLoopDetectorWarnBreakAndNoFalsePositives(t *testing.T) {
	t.Parallel()
	// 1. Paraphrased circular reasoning: warns gently on 3 segments, breaks on 5 segments.
	g := NewLoopGuard()
	segs := []string{
		"Wait, I should double check whether the authentication middleware validates expired JWT tokens properly before returning a 401 unauthorized response to the client.\n\n",
		"Hold on, let me re-verify whether the authentication middleware validates expired JWT tokens correctly before returning a 401 unauthorized error to the client.\n\n",
		"Actually, I need to check again whether the authentication middleware validates expired JWT tokens properly before sending back a 401 unauthorized response to the client.\n\n",
		"Wait a second, let me verify once more whether the authentication middleware validates expired JWT tokens correctly before returning a 401 unauthorized error to the client.\n\n",
		"Hold on again, I must check whether the authentication middleware validates expired JWT tokens properly before sending back a 401 unauthorized response to the client.\n\n",
	}

	broke := false
	warnedBeforeBreak := false
	for i, seg := range segs {
		hit, _ := g.FeedReasoning(seg)
		if hit {
			broke = true
			break
		}
		if w, _ := g.ParaphraseWarning(); w && i < 4 {
			warnedBeforeBreak = true
		}
	}
	if !warnedBeforeBreak {
		t.Fatal("expected gentle ParaphraseWarning before hard stream break")
	}
	if !broke {
		t.Fatal("expected severe paraphrase reasoning loop to break stream")
	}

	// 2. Normal multi-paragraph technical reasoning discussing the same package must NOT trigger!
	g2 := NewLoopGuard()
	normal := strings.Join([]string{
		"First I will inspect sessionActor in cmd/daemon/session_actor.go to trace how forkReqMsg clones turns from v2 storage.",
		"Second, turning to cmd/daemon/turn_worker.go, autoCompact evaluates calibrated context tokens and launches speculative PrepareFoldBlock.",
		"Third, in packages/core/agent.go, executeToolsBatch partitions contiguous read and write_path calls into bounded parallel waves.",
		"Fourth, packages/core/tool_repair.go validates JSON arguments while refusing to silently close unterminated string literals.",
		"Finally, I will run go test -race across core and daemon packages to verify deterministic settlement without any data races.",
	}, "\n\n") + "\n\n"
	if hit, detail := g2.FeedReasoning(normal); hit {
		t.Fatalf("false positive break on normal reasoning: %s", detail)
	}
	if w, detail := g2.ParaphraseWarning(); w {
		t.Fatalf("false positive warning on normal reasoning: %s", detail)
	}
}

func TestSingleStepBatchingReminderFiresOnceAndNeverBlocks(t *testing.T) {
	t.Parallel()
	readTool := &classifiedTestTool{
		name:  "read",
		class: ToolConcurrencyRead,
		onRun: func(_ context.Context, callID string, _ json.RawMessage) (ToolResult, error) {
			return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "unique-" + callID}}}, nil
		},
	}
	var responses [][]provider.Event
	for i := 0; i < 15; i++ {
		responses = append(responses, []provider.Event{
			provider.EventDone{
				Stop: provider.StopToolUse,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{provider.ToolCallBlock{
						ID:        fmt.Sprintf("r%d", i),
						Name:      "read",
						Arguments: json.RawMessage(fmt.Sprintf(`{"path":"file_%d.go"}`, i)),
					}},
				},
			},
		})
	}
	responses = append(responses, []provider.Event{
		provider.EventDone{
			Stop:    provider.StopEnd,
			Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "all 15 read"}}},
		},
	})
	a := NewAgent(&scriptedClient{responses: responses}, "m", "", NewRegistry(readTool))
	if err := a.Prompt(context.Background(), "read 15 files", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	batchNudges := 0
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == BatchingReminderText {
			batchNudges++
		}
	}
	if batchNudges != 1 {
		t.Fatalf("expected exactly 1 advisory BatchingReminderText across 15 single-read steps, got %d", batchNudges)
	}
}

func TestCumulativeThinkingReminderFiresOncePerWindow(t *testing.T) {
	client := &thinkingStubClient{
		steps: []thinkingScriptStep{
			{withReasoning: true, reasoningDelay: 40 * time.Millisecond, toolCalls: []provider.ToolCallBlock{{ID: "t1", Name: "ping", Arguments: json.RawMessage(`{"s":1}`)}}},
			{withReasoning: true, reasoningDelay: 40 * time.Millisecond, toolCalls: []provider.ToolCallBlock{{ID: "t2", Name: "ping", Arguments: json.RawMessage(`{"s":2}`)}}},
			{withReasoning: true, reasoningDelay: 5 * time.Millisecond, toolCalls: []provider.ToolCallBlock{{ID: "t3", Name: "ping", Arguments: json.RawMessage(`{"s":3}`)}}},
			{finalText: "done", stop: provider.StopEnd},
		},
	}
	a := NewAgent(client, "m", "", NewRegistry(nudgePingTool{}))
	a.LongThinkingNudgeAfter = 5 * time.Second             // single-step won't fire
	a.CumulativeThinkingNudgeAfter = 70 * time.Millisecond // cumulative fires once after step 2 (~80ms), stays < 140ms after step 3

	if err := a.Prompt(context.Background(), "think across steps", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	cumCount := 0
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == CumulativeThinkingNudgeText {
			cumCount++
		}
	}
	if cumCount != 1 {
		t.Fatalf("expected exactly 1 CumulativeThinkingNudgeText across single 70ms window, got %d", cumCount)
	}
}
