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

func TestFormatGoalElapsed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ms   int64
		want string
	}{
		{ms: -100, want: "0s"},
		{ms: 0, want: "0s"},
		{ms: 45_000, want: "45s"},
		{ms: 3 * 60_000, want: "3m"},
		{ms: 3*60_000 + 30_000, want: "3m30s"},
		{ms: 15 * 60_000, want: "15m"},
		{ms: 65 * 60_000, want: "1h5m"},
	}
	for _, tc := range cases {
		if got := FormatGoalElapsed(tc.ms); got != tc.want {
			t.Errorf("FormatGoalElapsed(%d) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}

func TestComputeAppBuilderGoalMilestonesAcrossDurations(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	assertSchedule := func(t *testing.T, dur time.Duration, wantInterval time.Duration, wantKeys []string) []GoalMilestone {
		t.Helper()
		startMs := base.UnixMilli()
		dlMs := base.Add(dur).UnixMilli()
		ms, intervalMs := ComputeAppBuilderGoalMilestones(startMs, dlMs, dur.Milliseconds())
		if intervalMs != wantInterval.Milliseconds() {
			t.Fatalf("dur=%v: intervalMs=%d, want %d", dur, intervalMs, wantInterval.Milliseconds())
		}
		gotKeys := make([]string, len(ms))
		for i, m := range ms {
			gotKeys[i] = m.Key
		}
		if len(gotKeys) != len(wantKeys) {
			t.Fatalf("dur=%v: milestones=%v, want %v", dur, gotKeys, wantKeys)
		}
		var prevFire int64
		for i, m := range ms {
			if m.Key != wantKeys[i] {
				t.Fatalf("dur=%v: idx %d key=%q, want %q (all=%v)", dur, i, m.Key, wantKeys[i], gotKeys)
			}
			if m.FireAt <= startMs || m.FireAt >= dlMs {
				t.Fatalf("dur=%v: milestone %q out of bounds (%d not in (%d, %d))", dur, m.Key, m.FireAt, startMs, dlMs)
			}
			if m.FireAt <= prevFire {
				t.Fatalf("dur=%v: milestones not strictly monotonic at %q (%d <= %d)", dur, m.Key, m.FireAt, prevFire)
			}
			if m.RemainingMs != dlMs-m.FireAt {
				t.Fatalf("dur=%v: milestone %q RemainingMs=%d, want %d", dur, m.Key, m.RemainingMs, dlMs-m.FireAt)
			}
			prevFire = m.FireAt
		}
		return ms
	}

	// 15m: 3m periodic ticks (3m, 6m, 9m) + 4m wrap-up (11m) + 2m urgent (13m) + 1m final (14m).
	ms15 := assertSchedule(t, 15*time.Minute, 3*time.Minute, []string{
		"tick_3m", "tick_6m", "tick_9m", "app_wrap_up", "app_final_2m", "app_final_1m",
	})
	// Verify phase-specific vertical-slice guidance on 15m schedule.
	if !strings.Contains(ms15[0].Guidance, "abundant time") || !strings.Contains(ms15[0].Guidance, "every 3m") {
		t.Fatalf("tick_3m missing <35%% guidance: %q", ms15[0].Guidance)
	}
	if !strings.Contains(ms15[1].Guidance, "app_frontend_lint") || !strings.Contains(ms15[1].Guidance, "inspect_images") {
		t.Fatalf("tick_6m (40%%) should use mid-budget vertical-slice + visual inspection guidance, got: %q", ms15[1].Guidance)
	}
	if !ms15[3].Urgent || !strings.Contains(ms15[3].Guidance, "app_deploy") || ms15[3].RemainingMs != (4*time.Minute).Milliseconds() {
		t.Fatalf("app_wrap_up unexpected: %+v", ms15[3])
	}
	if !ms15[4].Urgent || ms15[4].RemainingMs != (2*time.Minute).Milliseconds() {
		t.Fatalf("app_final_2m unexpected: %+v", ms15[4])
	}
	if !ms15[5].Urgent || ms15[5].RemainingMs != time.Minute.Milliseconds() {
		t.Fatalf("app_final_1m unexpected: %+v", ms15[5])
	}

	// 30m: 5m periodic ticks (5m, 10m, 15m, 20m) + 5m wrap-up (25m) + 2m urgent (28m) + 1m final (29m).
	ms30 := assertSchedule(t, 30*time.Minute, 5*time.Minute, []string{
		"tick_5m", "tick_10m", "tick_15m", "tick_20m", "app_wrap_up", "app_final_2m", "app_final_1m",
	})
	if ms30[4].RemainingMs != (5 * time.Minute).Milliseconds() {
		t.Fatalf("30m app_wrap_up should fire at 5m remaining, got %dms", ms30[4].RemainingMs)
	}
	if ms30[5].RemainingMs != (2 * time.Minute).Milliseconds() {
		t.Fatalf("30m app_final_2m should fire at 2m remaining, got %dms", ms30[5].RemainingMs)
	}

	// 1h: 8m periodic ticks + 15% (9m) wrap-up + 3m final + 1m final.
	ms60 := assertSchedule(t, 60*time.Minute, 8*time.Minute, []string{
		"tick_8m", "tick_16m", "tick_24m", "tick_32m", "tick_40m", "tick_48m", "app_wrap_up", "app_final_3m", "app_final_1m",
	})
	if ms60[6].RemainingMs != (9 * time.Minute).Milliseconds() {
		t.Fatalf("1h app_wrap_up should fire at 15%% (9m) remaining, got %dms", ms60[6].RemainingMs)
	}
	if ms60[7].RemainingMs != (3 * time.Minute).Milliseconds() {
		t.Fatalf("1h app_final_3m should fire at 3m remaining, got %dms", ms60[7].RemainingMs)
	}

	// Huge duration (4h): scaled interval caps total reminders well below 20.
	ms4h, int4h := ComputeAppBuilderGoalMilestones(base.UnixMilli(), base.Add(4*time.Hour).UnixMilli(), (4 * time.Hour).Milliseconds())
	if int4h != (20 * time.Minute).Milliseconds() {
		t.Fatalf("4h interval=%dms, want 20m", int4h)
	}
	if len(ms4h) > 20 || len(ms4h) < 10 {
		t.Fatalf("4h milestone count=%d out of reasonable non-spam range", len(ms4h))
	}

	// Short durations: 5m -> tick_3m + app_wrap_up; 2m -> app_wrap_up.
	assertSchedule(t, 5*time.Minute, 3*time.Minute, []string{"tick_3m", "app_wrap_up"})
	assertSchedule(t, 2*time.Minute, 3*time.Minute, []string{"app_wrap_up"})

	// Verify regular work-mode ComputeGoalMilestones is 100% unchanged!
	reg15 := ComputeGoalMilestones(base.Add(15*time.Minute).UnixMilli(), (15 * time.Minute).Milliseconds())
	if len(reg15) != 3 || reg15[0].Key != "50%" || reg15[1].Key != "25%" || reg15[2].Key != "final2m" {
		t.Fatalf("regular work-mode ComputeGoalMilestones drifted: %+v", reg15)
	}

	// Verify NextPendingGoalMilestone and CollectDueGoalMilestones branch on g.AppBuilder.
	appGoal := &GoalState{
		ID:                 "g_app",
		Phase:              GoalPhaseActive,
		AppBuilder:         true,
		TotalDurationMs:    (15 * time.Minute).Milliseconds(),
		DeadlineAt:         base.Add(15 * time.Minute).UnixMilli(),
		PeriodicIntervalMs: (3 * time.Minute).Milliseconds(),
	}
	next, ok := NextPendingGoalMilestone(appGoal)
	if !ok || next.Key != "tick_3m" {
		t.Fatalf("expected appGoal next milestone tick_3m, got %+v (ok=%v)", next, ok)
	}
	due := CollectDueGoalMilestones(appGoal, base.Add(6*time.Minute).UnixMilli())
	if len(due) != 2 || due[0].Key != "tick_3m" || due[1].Key != "tick_6m" {
		t.Fatalf("expected due [tick_3m, tick_6m], got %+v", due)
	}
}

func TestFormatAppBuilderGoalReminders(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	g := &GoalState{
		ID:                 "g_app_fmt",
		Phase:              GoalPhaseActive,
		AppBuilder:         true,
		Objective:          "Build a rich tactical dungeon crawler RPG",
		CompletionCriteria: []string{"Complete turn-based combat", "Verified via app_frontend_lint and app_deploy"},
		TotalDurationMs:    (15 * time.Minute).Milliseconds(),
		DeadlineAt:         base.Add(15 * time.Minute).UnixMilli(),
		PeriodicIntervalMs: (3 * time.Minute).Milliseconds(),
	}

	act := FormatAppBuilderGoalActivationReminder(g, base, "- Vibe: Dark fantasy pixel art", (3 * time.Minute).Milliseconds())
	for _, want := range []string{
		"15m",
		"every 3m",
		"Full-Budget Quality Mandate",
		"app_backend_test",
		"app_frontend_lint",
		"app_deploy",
		"Dark fantasy pixel art",
	} {
		if !strings.Contains(act, want) {
			t.Fatalf("activation reminder missing %q:\n%s", want, act)
		}
	}
	lowerAct := strings.ToLower(act)
	for _, forbidden := range []string{"subagent", "swarm"} {
		if strings.Contains(lowerAct, forbidden) {
			t.Fatalf("App Builder activation reminder must NOT mention %q:\n%s", forbidden, act)
		}
	}

	msList, _ := ComputeAppBuilderGoalMilestones(base.UnixMilli(), g.DeadlineAt, g.TotalDurationMs)
	// Milestone check at 6m elapsed (40% used, 9m remaining).
	tickRem := FormatAppBuilderGoalMilestoneReminder(g, msList[1], base.Add(6*time.Minute))
	for _, want := range []string{
		"tick_6m",
		"Elapsed: 6m / 15m (40% used)",
		"Remaining: 9m",
		"Next automatic time check in ~3m",
		"Build a rich tactical dungeon crawler RPG",
	} {
		if !strings.Contains(tickRem, want) {
			t.Fatalf("milestone reminder missing %q:\n%s", want, tickRem)
		}
	}
	lowerTick := strings.ToLower(tickRem)
	for _, forbidden := range []string{"subagent", "swarm"} {
		if strings.Contains(lowerTick, forbidden) {
			t.Fatalf("App Builder milestone reminder must NOT mention %q:\n%s", forbidden, tickRem)
		}
	}

	// Wrap-up reminder at 13m elapsed (2m remaining) omits next automatic check.
	wrapRem := FormatAppBuilderGoalMilestoneReminder(g, msList[4], base.Add(13*time.Minute))
	if strings.Contains(wrapRem, "Next automatic time check") {
		t.Fatalf("wrap-up milestone should not promise another periodic check:\n%s", wrapRem)
	}
	if !strings.Contains(wrapRem, "Elapsed: 13m / 15m (86% used)") || !strings.Contains(wrapRem, "app_deploy") {
		t.Fatalf("wrap-up reminder missing expected details:\n%s", wrapRem)
	}

	// Wrap-up directive and updated reminder also omit subagent/Swarm text.
	wrapDir := FormatAppBuilderGoalWrapUpDirective(g, base.Add(15*time.Minute))
	if strings.Contains(strings.ToLower(wrapDir), "subagent") || strings.Contains(strings.ToLower(wrapDir), "swarm") {
		t.Fatalf("App Builder wrap-up directive must not mention subagents/Swarm:\n%s", wrapDir)
	}
	updRem := FormatGoalUpdatedReminder(g, base.Add(4*time.Minute), "Add boss rush mode")
	if strings.Contains(strings.ToLower(updRem), "subagent") || strings.Contains(strings.ToLower(updRem), "swarm") {
		t.Fatalf("App Builder updated reminder must not mention subagents/Swarm:\n%s", updRem)
	}
	// Regular work-mode updated reminder keeps original Swarm/subagent wording untouched.
	regG := g.Clone()
	regG.AppBuilder = false
	regUpd := FormatGoalUpdatedReminder(regG, base.Add(4*time.Minute), "Add tests")
	if !strings.Contains(regUpd, "subagents/Swarm workers") {
		t.Fatalf("regular work-mode updated reminder drifted:\n%s", regUpd)
	}
}
