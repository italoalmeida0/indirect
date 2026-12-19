package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

func TestParseGoalTimeSpec(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		spec    string
		wantDur time.Duration
		wantErr bool
	}{
		{spec: "30s", wantDur: 30 * time.Second},
		{spec: "45m", wantDur: 45 * time.Minute},
		{spec: "1h", wantDur: time.Hour},
		{spec: "1h30m", wantDur: 90 * time.Minute},
		{spec: "2d", wantDur: 48 * time.Hour},
		{spec: "1d12h", wantDur: 36 * time.Hour},
		{spec: "1d2h3m4s", wantDur: 26*time.Hour + 3*time.Minute + 4*time.Second},
		{spec: "2026-12-19T18:00Z", wantDur: 30 * time.Hour},
		{spec: "2026-12-19T18:00:00Z", wantDur: 30 * time.Hour},
		{spec: "2026-12-19 18:00", wantDur: 30 * time.Hour},
		{spec: "2026-12-19 18:00:00", wantDur: 30 * time.Hour},
		// Invalid / past inputs
		{spec: "", wantErr: true},
		{spec: "0s", wantErr: true},
		{spec: "-10m", wantErr: true},
		{spec: "abc", wantErr: true},
		{spec: "1h1h", wantErr: true},
		{spec: "2026-12-18T11:00Z", wantErr: true}, // past
		{spec: "2026-12-18T12:00Z", wantErr: true}, // equal to now
		{spec: "999d", wantErr: true},              // > 365d
	}

	for _, tc := range cases {
		dl, dur, err := ParseGoalTimeSpec(tc.spec, now)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseGoalTimeSpec(%q): expected error, got dl=%v dur=%v", tc.spec, dl, dur)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseGoalTimeSpec(%q): unexpected error: %v", tc.spec, err)
			continue
		}
		if dur != tc.wantDur {
			t.Errorf("ParseGoalTimeSpec(%q): dur=%v, want %v", tc.spec, dur, tc.wantDur)
		}
		if !dl.Equal(now.Add(tc.wantDur)) {
			t.Errorf("ParseGoalTimeSpec(%q): dl=%v, want %v", tc.spec, dl, now.Add(tc.wantDur))
		}
	}
}

func TestParseGoalCommand(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		raw        string
		wantAction string
		wantPrompt string
		wantHasT   bool
		wantClearD bool
		wantDurMs  int64
		wantErr    bool
	}{
		{raw: "/goal pause", wantAction: "pause"},
		{raw: "/GOAL resume", wantAction: "resume"},
		{raw: "/goal clear", wantAction: "clear"},
		{raw: "/goal status", wantAction: "status"},
		{raw: "/goal", wantAction: "status"},
		{raw: "/goal build full auth flow", wantAction: "set", wantPrompt: "build full auth flow"},
		{raw: "/goal 1h build full auth flow", wantAction: "set", wantPrompt: "build full auth flow", wantHasT: true, wantDurMs: time.Hour.Milliseconds()},
		{raw: "/goal 45m fix flaky tests", wantAction: "set", wantPrompt: "fix flaky tests", wantHasT: true, wantDurMs: (45 * time.Minute).Milliseconds()},
		{raw: "/goal 2d migrate database", wantAction: "set", wantPrompt: "migrate database", wantHasT: true, wantDurMs: (48 * time.Hour).Milliseconds()},
		{raw: "/goal 1h30m ship dashboard", wantAction: "set", wantPrompt: "ship dashboard", wantHasT: true, wantDurMs: (90 * time.Minute).Milliseconds()},
		{raw: "/goal 2026-12-19T18:00Z finish release", wantAction: "set", wantPrompt: "finish release", wantHasT: true, wantDurMs: (30 * time.Hour).Milliseconds()},
		{raw: "/goal 2026-12-19 18:00 finish release", wantAction: "set", wantPrompt: "finish release", wantHasT: true, wantDurMs: (30 * time.Hour).Milliseconds()},
		{raw: "/goal --time 1h30m ship v2", wantAction: "set", wantPrompt: "ship v2", wantHasT: true, wantDurMs: (90 * time.Minute).Milliseconds()},
		{raw: "/goal --time=45m ship v2", wantAction: "set", wantPrompt: "ship v2", wantHasT: true, wantDurMs: (45 * time.Minute).Milliseconds()},
		{raw: "/goal --until-time 2026-12-19 18:00 ship v2", wantAction: "set", wantPrompt: "ship v2", wantHasT: true, wantDurMs: (30 * time.Hour).Milliseconds()},
		{raw: `/goal --until-time "2026-12-19 18:00" ship v2`, wantAction: "set", wantPrompt: "ship v2", wantHasT: true, wantDurMs: (30 * time.Hour).Milliseconds()},
		{raw: "/goal --time unlimited keep going", wantAction: "set", wantPrompt: "keep going", wantHasT: true, wantClearD: true},
		{raw: "/goal status dashboard page", wantAction: "set", wantPrompt: "status dashboard page"},
		{raw: "/goal --time bogus do stuff", wantErr: true},
		{raw: "/goal --time", wantErr: true},
		{raw: "hello world", wantErr: true},
	}

	for _, tc := range tests {
		got, err := ParseGoalCommand(tc.raw, now)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseGoalCommand(%q): expected error, got %+v", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseGoalCommand(%q): unexpected error: %v", tc.raw, err)
			continue
		}
		if got.Action != tc.wantAction || got.RawPrompt != tc.wantPrompt || got.HasTimeSpec != tc.wantHasT || got.ClearDeadline != tc.wantClearD || got.TotalDurationMs != tc.wantDurMs {
			t.Errorf("ParseGoalCommand(%q) = %+v; want action=%q prompt=%q hasT=%v clearD=%v durMs=%d",
				tc.raw, got, tc.wantAction, tc.wantPrompt, tc.wantHasT, tc.wantClearD, tc.wantDurMs)
		}
	}
}

func TestComputeGoalMilestonesAcrossDurations(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	assertKeys := func(t *testing.T, dur time.Duration, want []string) {
		t.Helper()
		dl := base.Add(dur).UnixMilli()
		ms := ComputeGoalMilestones(dl, dur.Milliseconds())
		if len(ms) != len(want) {
			got := make([]string, len(ms))
			for i, m := range ms {
				got[i] = m.Key
			}
			t.Fatalf("dur=%v: milestones=%v, want %v", dur, got, want)
		}
		var prevFire int64
		for i, m := range ms {
			if m.Key != want[i] {
				t.Fatalf("dur=%v: idx %d key=%q, want %q", dur, i, m.Key, want[i])
			}
			if m.FireAt <= prevFire {
				t.Fatalf("dur=%v: milestones not strictly monotonic at %q (%d <= %d)", dur, m.Key, m.FireAt, prevFire)
			}
			if m.FireAt >= dl {
				t.Fatalf("dur=%v: milestone %q fires at/after deadline (%d >= %d)", dur, m.Key, m.FireAt, dl)
			}
			prevFire = m.FireAt
		}
	}

	// 15m: 50% (7m30s), 25% (3m45s), final2m (2m) — no spam between 2m15s and 2m!
	assertKeys(t, 15*time.Minute, []string{"50%", "25%", "final2m"})
	// 60m: 50% (30m), 25% (15m), 15% (9m), 10% (6m), 5% (3m), final2m (2m)
	assertKeys(t, 60*time.Minute, []string{"50%", "25%", "15%", "10%", "5%", "final2m"})
	// 72h: full 7-step ladder including 2% (1h26m) + final2m (2m)
	assertKeys(t, 72*time.Hour, []string{"50%", "25%", "15%", "10%", "5%", "2%", "final2m"})

	// Dedup & burst coalescing check on 60m.
	g := &GoalState{
		ID:              "g1",
		Phase:           GoalPhaseActive,
		TotalDurationMs: (60 * time.Minute).Milliseconds(),
		DeadlineAt:      base.Add(60 * time.Minute).UnixMilli(),
	}
	// Jump straight to 52m elapsed (8m remaining -> 50%, 25%, 15% all elapsed).
	due := CollectDueGoalMilestones(g, base.Add(52*time.Minute).UnixMilli())
	if len(due) != 3 || due[0].Key != "50%" || due[1].Key != "25%" || due[2].Key != "15%" {
		t.Fatalf("unexpected due batch: %+v", due)
	}
	if !due[2].Urgent || due[0].Urgent || due[1].Urgent {
		t.Fatalf("urgency flags wrong: 50%%=%v 25%%=%v 15%%=%v", due[0].Urgent, due[1].Urgent, due[2].Urgent)
	}
	for _, m := range due {
		if !g.MarkMilestoneFired(m.Key) {
			t.Fatalf("first MarkMilestoneFired(%q) should return true", m.Key)
		}
		if g.MarkMilestoneFired(m.Key) {
			t.Fatalf("duplicate MarkMilestoneFired(%q) should return false", m.Key)
		}
	}
	// Subsequent check at same timestamp returns zero due milestones (dedup!).
	if again := CollectDueGoalMilestones(g, base.Add(52*time.Minute).UnixMilli()); len(again) != 0 {
		t.Fatalf("expected 0 due after marking fired, got %+v", again)
	}
	next, ok := NextPendingGoalMilestone(g)
	if !ok || next.Key != "10%" {
		t.Fatalf("expected next milestone 10%%, got %+v (ok=%v)", next, ok)
	}
}

func TestPostCompactionReminderFiresOncePerCompactionRev(t *testing.T) {
	t.Parallel()

	// Build a minimal mock client that answers the compaction summarizer call.
	client := &stubCompactClient{
		summary: "Compacted earlier turns cleanly.",
	}
	a := NewAgent(client, "test-model", "sys", nil)
	var msgs []provider.Message
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			provider.Message{ID: provider.NewMessageID(), Role: provider.RoleUser, TurnIndex: i + 1, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("user context ", 60)}}},
			provider.Message{ID: provider.NewMessageID(), Role: provider.RoleAssistant, TurnIndex: i + 1, Content: []provider.Content{provider.TextBlock{Text: strings.Repeat("assistant output ", 60)}}},
		)
	}
	a.SetMessages(msgs)

	goal := &GoalState{
		ID:                 "goal_reanchor",
		Phase:              GoalPhaseActive,
		Objective:          "Ship Goal Mode end-to-end",
		CompletionCriteria: []string{"All tests pass"},
		ProgressNotes:      []string{"Core model done"},
		LastCompactionRev:  0,
	}
	reanchorCalls := 0
	a.OnPostCompactionReminder = func(rev int) string {
		if rev <= goal.LastCompactionRev {
			return ""
		}
		goal.LastCompactionRev = rev
		reanchorCalls++
		return FormatGoalPostCompactionReminder(goal, time.Now())
	}

	if _, err := a.Compact(context.Background(), 2, nil); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if reanchorCalls != 1 {
		t.Fatalf("expected exactly 1 post-compaction reanchor, got %d", reanchorCalls)
	}
	if goal.LastCompactionRev != 1 {
		t.Fatalf("expected LastCompactionRev=1, got %d", goal.LastCompactionRev)
	}
	hist := a.History()
	last := hist[len(hist)-1]
	if last.Role != provider.RoleUser || last.Meta["goal_delivery"] != "compaction_reanchor" {
		t.Fatalf("expected trailing goal compaction reanchor message, got role=%s meta=%v", last.Role, last.Meta)
	}
	if tb, ok := last.Content[0].(provider.TextBlock); !ok || !strings.Contains(tb.Text, "Ship Goal Mode end-to-end") || !strings.Contains(tb.Text, "Core model done") {
		t.Fatalf("reanchor missing objective or progress note: %+v", last.Content)
	}
	// Non-compaction context builds must NOT duplicate the reanchor.
	ctx1 := a.BuildContext()
	ctx2 := a.BuildContext()
	countReanchors := func(ms []provider.Message) int {
		n := 0
		for _, m := range ms {
			if m.Meta["goal_delivery"] == "compaction_reanchor" {
				n++
			}
		}
		return n
	}
	if countReanchors(ctx1) != 1 || countReanchors(ctx2) != 1 {
		t.Fatalf("reanchor duplicated across non-compaction calls: %d, %d", countReanchors(ctx1), countReanchors(ctx2))
	}
}

type stubCompactClient struct {
	summary string
}

func (c *stubCompactClient) Name() string { return "anthropic" }

func (c *stubCompactClient) Stream(_ context.Context, _ provider.Request) (<-chan provider.Event, error) {
	ch := make(chan provider.Event, 2)
	ch <- provider.EventTextDelta{Delta: c.summary}
	ch <- provider.EventDone{
		Stop: provider.StopEnd,
		Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: c.summary}},
		},
	}
	close(ch)
	return ch, nil
}
