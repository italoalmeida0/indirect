package core

// Projection tests for the compaction layer:
// append-only history + projected context + proactive in-run trigger.
//
// The fake client below is scriptable per call: summarizer requests
// (System == SummarizationSystemPrompt) answer with the queued summary,
// model requests answer "ok". This lets Compact/MaybeAutoCompact and
// the run-loop hook run end-to-end without a network.

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

// scriptableFakeClient answers summarizer calls with summaries[idx]
// and every other call with a plain "ok" assistant message.
type scriptableFakeClient struct {
	calls     int32
	summaries []string
}

func (c *scriptableFakeClient) Name() string { return "projection-fake" }

func (c *scriptableFakeClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	atomic.AddInt32(&c.calls, 1)
	out := make(chan provider.Event, 8)
	go func() {
		defer close(out)
		out <- provider.EventStart{Provider: "projection-fake", Model: req.Model}
		if req.System == SummarizationSystemPrompt && len(c.summaries) > 0 {
			text := c.summaries[0]
			c.summaries = c.summaries[1:]
			rawArgs, _ := json.Marshal(map[string]string{"summary": text})
			out <- provider.EventToolStart{ID: "fake_sum_1", Name: submitCompactionSummaryToolName}
			out <- provider.EventToolArgs{ID: "fake_sum_1", Delta: string(rawArgs)}
			out <- provider.EventToolEnd{ID: "fake_sum_1"}
			out <- provider.EventUsage{Usage: provider.Usage{InputTokens: 50, OutputTokens: 25}}
			out <- provider.EventDone{Stop: provider.StopToolUse, Message: provider.Message{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "fake_sum_1",
						Name:      submitCompactionSummaryToolName,
						Arguments: json.RawMessage(rawArgs),
					},
				},
			}}
			return
		}
		out <- provider.EventTextDelta{Delta: "ok"}
		out <- provider.EventDone{Stop: provider.StopEnd, Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "ok"}},
		}}
	}()
	return out, nil
}

func bigHistory(n int) []provider.Message {
	var msgs []provider.Message
	for i := 0; i < n; i++ {
		msgs = append(msgs, textMsg(provider.RoleUser, "user message number "+strings.Repeat("x", 40)))
		msgs = append(msgs, textMsg(provider.RoleAssistant, "assistant reply number "+strings.Repeat("y", 40)))
	}
	return msgs
}

// Active projection: history untouched, context = [summary]+tail.
func TestProjectionActiveHidesSummarizedPrefix(t *testing.T) {
	t.Parallel()
	history := bigHistory(6) // 12 messages
	a := NewAgent(nil, "m", "", nil)
	a.SetMessages(history)
	if len(a.History()) != len(history) {
		t.Fatalf("History = %d, want full log %d", len(a.History()), len(history))
	}
	state := &CompactionState{
		PreviousSummary: "did stuff",
		KeepFrom:        8,
		Count:           1,
	}
	a.SeedCompactionState(state)
	msgs := a.Messages()
	if len(msgs) != 1+(len(history)-8) {
		t.Fatalf("projected len = %d, want %d", len(msgs), 1+(len(history)-8))
	}
	if !strings.Contains(extractText(msgs[0]), "## Context Summary (compacted)") {
		t.Fatalf("head must be the synthetic summary, got %q", extractText(msgs[0]))
	}
	// Wrapped in <system-reminder> so the frontend nudge filter hides it
	// as a user bubble (the dedicated compaction balloon renders instead).
	head := strings.TrimSpace(extractText(msgs[0]))
	if !strings.HasPrefix(head, "<system-reminder>") || !strings.HasSuffix(head, "</system-reminder>") {
		t.Fatalf("synthetic summary must be wrapped in <system-reminder>, got %q", extractText(msgs[0]))
	}
	if extractText(msgs[1]) != extractText(history[8]) {
		t.Fatalf("tail must map verbatim from history")
	}
	if len(a.History()) != len(history) {
		t.Fatalf("projection must not mutate history")
	}
}

// Corrupted anchors fail open: never hide user messages from the model.
func TestProjectionCorruptAnchorFailsOpen(t *testing.T) {
	t.Parallel()
	history := bigHistory(4)
	a := NewAgent(nil, "m", "", nil)
	a.SetMessages(history)
	a.SeedCompactionState(&CompactionState{
		PreviousSummary: "s",
		KeepFrom:        len(history) + 100, // past the end
		Count:           1,
	})
	if got := len(a.Messages()); got != len(history) {
		t.Fatalf("corrupt anchor must fail open: got %d, want %d", got, len(history))
	}
}

// Compact end-to-end: non-destructive, chain advances, hooks fire.
func TestCompactNonDestructiveEndToEnd(t *testing.T) {
	t.Parallel()
	client := &scriptableFakeClient{summaries: []string{"summary one"}}
	a := NewAgent(client, "m", "", nil)
	history := bigHistory(8) // 16 messages, well above the minimum
	a.SetMessages(history)

	var hookState *CompactionState
	a.OnCompactionState = func(s *CompactionState) { hookState = s }

	summary, err := a.Compact(context.Background(), 4, nil)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if summary != "summary one" {
		t.Fatalf("summary = %q", summary)
	}
	// History intact; context projected.
	if len(a.History()) != len(history) {
		t.Fatalf("Compact rewrote history: %d -> %d", len(history), len(a.History()))
	}
	if len(a.Messages()) != 1+4 {
		t.Fatalf("projected context = %d, want 5 (summary + 4 kept)", len(a.Messages()))
	}
	chain := a.CompactionChain()
	if chain == nil || chain.Count != 1 {
		t.Fatalf("chain head wrong: %+v", chain)
	}
	if chain.KeepFrom != len(history)-4 {
		t.Fatalf("KeepFrom = %d, want %d", chain.KeepFrom, len(history)-4)
	}
	if hookState == nil || hookState.Count != 1 {
		t.Fatalf("OnCompactionState not fired: %+v", hookState)
	}
}

// bigTokenHistory builds a transcript over the 20k keep floor so the
// auto path has something worth summarizing. Small transcripts correctly
// refuse with "fits under the keep floor".
func bigTokenHistory(pairs int) []provider.Message {
	var msgs []provider.Message
	for i := 0; i < pairs; i++ {
		msgs = append(msgs, textMsg(provider.RoleUser, "user message "+strings.Repeat("x", 8000)))
		msgs = append(msgs, textMsg(provider.RoleAssistant, "assistant reply "+strings.Repeat("y", 8000)))
	}
	return msgs
}

// MaybeAutoCompact: no-op when the next request fits, compacts past reserve.
func TestMaybeAutoCompactTriggerAndNoop(t *testing.T) {
	t.Parallel()
	newSeeded := func() *Agent {
		client := &scriptableFakeClient{summaries: []string{"auto summary"}}
		a := NewAgent(client, "m", "", nil)
		a.SetMessages(bigTokenHistory(8)) // ~24k counted tokens
		return a
	}

	// Tight window: counted payload blows past window-reserve -> compacts.
	a := newSeeded()
	did, err := a.MaybeAutoCompactAt(context.Background(), 20000, 0, nil)
	if err != nil {
		t.Fatalf("MaybeAutoCompactAt: %v", err)
	}
	if !did {
		t.Fatalf("expected compaction past the reserve")
	}
	if a.CompactionChain() == nil {
		t.Fatalf("chain head missing after auto-compact")
	}
	if len(a.History()) != 16 {
		t.Fatalf("auto-compact must not rewrite history")
	}
	if len(a.Messages()) >= 16 {
		t.Fatalf("projected context must drop the summarized prefix, got %d", len(a.Messages()))
	}

	// Huge window: same transcript fits -> no-op, no summarizer call.
	b := newSeeded()
	before := len(b.History())
	did, err = b.MaybeAutoCompactAt(context.Background(), 1_000_000, 0, nil)
	if err != nil {
		t.Fatalf("MaybeAutoCompactAt: %v", err)
	}
	if did || b.CompactionChain() != nil {
		t.Fatalf("expected no-op on a fitting window")
	}
	if len(b.History()) != before {
		t.Fatalf("no-op must not touch history")
	}
}

// Proactive run-loop compaction: the AutoCompact hook fires before the
// model request, so a mid-run tool batch that blows the window still
// compacts before the next response.
func TestRunLoopAutoCompactBeforeNextResponse(t *testing.T) {
	t.Parallel()
	client := &scriptableFakeClient{summaries: []string{"run summary"}}
	a := NewAgent(client, "m", "", nil)
	a.SetMessages(bigTokenHistory(8)) // ~18k counted tokens

	autoFired := false
	a.AutoCompact = func(ctx context.Context, sink func(AgentEvent)) error {
		autoFired = true
		_, err := a.MaybeAutoCompactAt(ctx, 30000, 0, nil)
		return err
	}
	if err := a.Prompt(context.Background(), "next question", nil, func(AgentEvent) {}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !autoFired {
		t.Fatalf("AutoCompact hook never ran inside the loop")
	}
	if a.CompactionChain() == nil {
		t.Fatalf("expected the run loop to compact before the response")
	}
	if len(a.History()) < 16 {
		t.Fatalf("history must keep every message, got %d", len(a.History()))
	}
}

// Split-turn compaction: summarizes prior history and turn prefix separately.
func TestCompactSplitTurn(t *testing.T) {
	t.Parallel()
	client := &scriptableFakeClient{summaries: []string{"prior history summary", "turn prefix summary"}}
	a := NewAgent(client, "m", "", nil)
	var msgs []provider.Message
	msgs = append(msgs, textMsg(provider.RoleUser, "first task"))
	msgs = append(msgs, textMsg(provider.RoleAssistant, "first answer"))
	msgs = append(msgs, textMsg(provider.RoleUser, "huge turn request"))
	for i := 0; i < 4; i++ {
		call, res := toolTurn("read", `{"path":"f.ts"}`, strings.Repeat("x", 400))
		msgs = append(msgs, call, res)
	}
	a.SetMessages(msgs)
	summary, err := a.Compact(context.Background(), 2, nil)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !strings.Contains(summary, "Turn Context (split turn):") {
		t.Fatalf("summary must contain split turn header, got: %s", summary)
	}
	if !strings.Contains(summary, "turn prefix summary") {
		t.Fatalf("summary missing prefix summary: %s", summary)
	}
	chain := a.CompactionChain()
	if chain == nil || chain.Usage == nil {
		t.Fatalf("chain head missing usage: %+v", chain)
	}
	if chain.Usage.InputTokens <= 0 {
		t.Fatalf("compaction usage should be recorded, got %+v", chain.Usage)
	}
}

// Threshold trigger: with an 80% setting on a 200k window, the projected
// context must compact at 80% — the legacy fixed reserve (~92%) would
// let the turn run past the configured limit.
func TestMaybeAutoCompactAtHonorsThreshold(t *testing.T) {
	t.Parallel()
	newSeeded := func() *Agent {
		client := &scriptableFakeClient{summaries: []string{"auto summary"}}
		a := NewAgent(client, "m", "", nil)
		a.SetMessages(bigTokenHistory(8)) // ~24k counted tokens
		return a
	}
	// ~24k over a 30k window: above 80% (24k target) but below the
	// legacy reserve line (30k-16k = 14k... wait, over both). Use a
	// window where the two rulers disagree: target = 80% of 200k =
	// 160k; legacy line = 200k-16k = 184k. A 170k transcript must
	// compact under the threshold ruler and no-op under the legacy one.
	_ = newSeeded
	mkMsgs := func() []provider.Message {
		// ~170k counted tokens: 15 pairs x ~11k each (btdby4 ~0.37 tok/char).
		// Sits between the 80% target (160k) and the legacy reserve
		// line (200k-16k = 184k): threshold fires, legacy no-ops.
		var msgs []provider.Message
		for i := 0; i < 15; i++ {
			msgs = append(msgs, textMsg(provider.RoleUser, "user message "+strings.Repeat("x", 30000)))
			msgs = append(msgs, textMsg(provider.RoleAssistant, "assistant reply "+strings.Repeat("y", 30000)))
		}
		return msgs
	}
	mkAgent := func() *Agent {
		client := &scriptableFakeClient{summaries: []string{"s1", "s2", "s3", "s4"}}
		a := NewAgent(client, "m", "", nil)
		a.SetMessages(mkMsgs())
		return a
	}
	probe := mkMsgs()
	system, tools := "m", ([]provider.Tool)(nil)
	used := provider.ContextTokens(system, tools, probe)
	t.Logf("probe transcript = %d counted tokens", used)
	if ShouldCompactAt(200000, used, 0) {
		t.Fatalf("precondition broken: legacy ruler must NOT fire at %d/200k", used)
	}
	if !ShouldCompactAt(200000, used, 80) {
		t.Fatalf("threshold ruler must fire at %d/200k with 80%% setting", used)
	}
	a := mkAgent()
	did, err := a.MaybeAutoCompactAt(context.Background(), 200000, 80, nil)
	if err != nil {
		t.Fatalf("MaybeAutoCompactAt: %v", err)
	}
	if !did {
		t.Fatalf("expected compaction at 170k/200k with 80%% threshold")
	}
	if a.CompactionChain() == nil {
		t.Fatalf("chain head missing after threshold auto-compact")
	}

	// Same transcript under the legacy entry point still no-ops
	// (back-compat for threshold <= 0): the fixed reserve line sits at
	// 184k, above this transcript.
	b := mkAgent()
	did, err = b.MaybeAutoCompactAt(context.Background(), 200000, 0, nil)
	if err != nil {
		t.Fatalf("MaybeAutoCompactAt: %v", err)
	}
	if did || b.CompactionChain() != nil {
		t.Fatalf("legacy path must keep fixed-reserve behavior (no-op at 170k/200k)")
	}
}

// Repeat-until-fit: a single pass over a huge transcript can still sit
// over the target; the hook must compact again (bounded) instead of
// leaving the turn over the limit until the next model request.
func TestMaybeAutoCompactAtRepeatsUntilFit(t *testing.T) {
	t.Parallel()
	// ~340k counted tokens on a 200k window with 80% (160k target):
	// one pass keeping 40k + summary still exceeds 160k only if the
	// summarizer emits something huge — instead assert the loop
	// re-evaluates: seed summaries so the first pass lands over target
	// by using a tiny window where one pass cannot fit.
	client := &scriptableFakeClient{summaries: []string{"s1", "s2", "s3", "s4", "s5"}}
	a := NewAgent(client, "m", "", nil)
	a.SetMessages(bigTokenHistory(8)) // ~24k counted tokens
	// Window 26k, threshold 80% -> target ~20.8k: first pass keeps up
	// to 40k-capped floor... exercise the loop plumbing: it must
	// return did=true and leave the projection at or under target, or
	// stop after the bounded attempts without error.
	did, err := a.MaybeAutoCompactAt(context.Background(), 26000, 80, nil)
	if err != nil {
		t.Fatalf("MaybeAutoCompactAt: %v", err)
	}
	if !did {
		t.Fatalf("expected compaction above the 80%% target")
	}
	system, tools := a.System, a.Tools.Specs()
	msgs := projectMessagesAt(append([]provider.Message(nil), a.History()...), 0, a.CompactionChain())
	after := provider.ContextTokens(system, tools, msgs)
	if after > compactTargetTokens(26000, 80) && client.calls < 3 {
		t.Fatalf("still over target (%d > %d) after a single pass without retry", after, compactTargetTokens(26000, 80))
	}
}

// Keep-floor cap: a 500k transcript must not keep ~150k verbatim; the
// landing stays near small-session landings.
func TestHybridKeepFloorCapsLargeTranscripts(t *testing.T) {
	t.Parallel()
	var msgs []provider.Message
	for i := 0; i < 48; i++ {
		msgs = append(msgs, textMsg(provider.RoleUser, "user message "+strings.Repeat("x", 30000)))
		msgs = append(msgs, textMsg(provider.RoleAssistant, "assistant reply "+strings.Repeat("y", 30000)))
	}
	total := provider.ContextTokens("", nil, msgs)
	if total < 400000 {
		t.Fatalf("precondition broken: want a ~500k transcript, got %d tokens", total)
	}
	floor := hybridKeepFloor(msgs)
	if floor > CompactionKeepMaxTokens {
		t.Fatalf("keep floor must be capped at %d, got %d", CompactionKeepMaxTokens, floor)
	}
	if floor < CompactionKeepRecentTokens {
		t.Fatalf("keep floor must keep the 20k baseline, got %d", floor)
	}
}
