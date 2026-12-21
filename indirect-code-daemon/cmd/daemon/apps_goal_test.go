package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

type scriptedGoalClient struct {
	mu      sync.Mutex
	reqs    []provider.Request
	handler func(idx int, req provider.Request) []provider.Event
}

func (c *scriptedGoalClient) Name() string { return "anthropic" }

func (c *scriptedGoalClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := len(c.reqs)
	c.reqs = append(c.reqs, req)
	fn := c.handler
	c.mu.Unlock()

	evs := fn(idx, req)
	ch := make(chan provider.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (c *scriptedGoalClient) requests() []provider.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]provider.Request(nil), c.reqs...)
}

func waitAppsGoalCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func sendWSJSON(t *testing.T, h *appsTestHarness, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	h.wsSrv.dispatch(raw)
}

func actorGoalSnapshot(t *testing.T, h *appsTestHarness, sessionID string) *core.GoalState {
	t.Helper()
	res := h.sessSup.route(sessionID, false)
	if res.Error != "" {
		t.Fatalf("route(%s): %s", sessionID, res.Error)
	}
	out := make(chan *core.GoalState, 1)
	res.Inbox <- Envelope{
		SessionID: sessionID,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			out <- a.rec.Goal.Clone()
		}},
	}
	return <-out
}

func TestAppsGoal_ReplaceFlagStartsFreshGoalAndDistillsWithAppContext(t *testing.T) {
	useBuiltinSkillRegistry(t)
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	ctx := context.Background()

	fixedNow := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curTime := fixedNow
	h.sessSup.setTestGoalClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	})

	distillClient := &scriptedGoalClient{
		handler: func(idx int, req provider.Request) []provider.Event {
			return goalToolCallEvents("call_def_"+string(rune('0'+idx)), setGoalDefinitionToolName, map[string]any{
				"objective": "Expand RPG Quest with deep crafting, boss arenas, and sound effects",
				"completion_criteria": []string{
					"Complete crafting recipes and boss encounters",
					"Interactive UI flows pass app_frontend_lint",
					"App deployed cleanly via app_deploy",
				},
			})
		},
	}
	h.sessSup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		return distillClient, provider.Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}, "claude-sonnet-4-6"
	})

	var capturedInitRem atomic.Value
	workerStarted := make(chan struct{}, 4)
	h.sessSup.testStartWorker = func(snap workerSnapshot, env workerEnv, _ context.Context) {
		capturedInitRem.Store(snap.goalInitReminder)
		workerStarted <- struct{}{}
		env.inbox <- Envelope{
			SessionID: env.actorID,
			Payload:   workerFinishedMsg{gen: snap.gen, cancelled: true},
		}
	}

	rec, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{
		Name:        "RPG Quest",
		Description: "Personal turn-based RPG",
	})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	appDir, _ := h.appsSup.store.AppDir(rec.ID)
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default function App(){ return <div>RPG</div>; }"), 0o600)

	// Test replacing every non-active/terminal prior phase: paused, blocked, time_limited, complete.
	for i, priorPhase := range []string{
		core.GoalPhasePaused,
		core.GoalPhaseBlocked,
		core.GoalPhaseTimeLimited,
		core.GoalPhaseComplete,
	} {
		oldID := "goal_old_" + priorPhase
		res := h.sessSup.route(sessionID, false)
		if res.Error != "" {
			t.Fatalf("route: %s", res.Error)
		}
		seeded := make(chan struct{})
		res.Inbox <- Envelope{
			SessionID: sessionID,
			Payload: hookMsg{fnActor: func(a *sessionActor) {
				a.clearGoalTimers()
				a.cancelGoalOp()
				a.goalPendingAct = nil
				a.rec.Goal = &core.GoalState{
					ID:                 oldID,
					Revision:           7,
					Phase:              priorPhase,
					PausedByHuman:      priorPhase == core.GoalPhasePaused,
					Objective:          "Old previous objective from " + priorPhase,
					CompletionCriteria: []string{"Old criterion"},
					ProgressNotes:      []string{"Old progress note"},
					FiredMilestones:    []string{"tick_3m", "tick_6m"},
					JudgeRounds:        4,
					JudgeHistory:       []core.GoalJudgeRecord{{Round: 1, Verdict: "continue", Reason: "old"}},
					CreatedAt:          fixedNow.Add(-2 * time.Hour).UnixMilli(),
					TotalDurationMs:    (15 * time.Minute).Milliseconds(),
					DeadlineAt:         fixedNow.Add(-1 * time.Hour).UnixMilli(),
					AppBuilder:         true,
				}
				_ = a.persistGoalLocked(false)
				close(seeded)
			}},
		}
		<-seeded

		clockMu.Lock()
		curTime = fixedNow.Add(time.Duration(i+1) * time.Minute)
		expectedStartMs := curTime.UnixMilli()
		clockMu.Unlock()

		// Send set_goal over WS with replace: true!
		sendWSJSON(t, h, map[string]any{
			"type":      "set_goal",
			"requestId": "req-replace-" + priorPhase,
			"sessionId": sessionID,
			"prompt":    "Add crafting system and boss rush",
			"timeSpec":  "15m",
			"replace":   true,
		})

		select {
		case <-workerStarted:
		case <-time.After(5 * time.Second):
			t.Fatalf("phase=%s: timed out waiting for worker start after set_goal(replace=true)", priorPhase)
		}

		// Cancel any in-flight Judge so we can inspect the freshly activated goal deterministically.
		gotGoal := actorGoalSnapshot(t, h, sessionID)
		if gotGoal == nil {
			t.Fatalf("phase=%s: expected non-nil goal", priorPhase)
		}
		if gotGoal.ID == oldID {
			t.Fatalf("phase=%s: replace=true must allocate fresh Goal ID, still got %q", priorPhase, gotGoal.ID)
		}
		if !gotGoal.AppBuilder {
			t.Fatalf("phase=%s: expected AppBuilder=true on goal", priorPhase)
		}
		if gotGoal.PeriodicIntervalMs != (3 * time.Minute).Milliseconds() {
			t.Fatalf("phase=%s: expected 3m periodic interval for 15m budget, got %dms", priorPhase, gotGoal.PeriodicIntervalMs)
		}
		if gotGoal.CreatedAt != expectedStartMs {
			t.Fatalf("phase=%s: expected fresh CreatedAt=%d, got %d", priorPhase, expectedStartMs, gotGoal.CreatedAt)
		}
		if len(gotGoal.FiredMilestones) != 0 {
			t.Fatalf("phase=%s: expected fresh FiredMilestones, got %v", priorPhase, gotGoal.FiredMilestones)
		}
		if len(gotGoal.ProgressNotes) != 0 {
			t.Fatalf("phase=%s: expected fresh ProgressNotes, got %v", priorPhase, gotGoal.ProgressNotes)
		}
		if len(gotGoal.JudgeHistory) != 0 && gotGoal.JudgeHistory[0].Reason == "old" {
			t.Fatalf("phase=%s: old JudgeHistory leaked into replaced goal: %+v", priorPhase, gotGoal.JudgeHistory)
		}

		// Pause to settle before next iteration.
		sendWSJSON(t, h, map[string]any{
			"type":      "pause_goal",
			"sessionId": sessionID,
		})
		waitAppsGoalCond(t, 2*time.Second, "goal paused", func() bool {
			g := actorGoalSnapshot(t, h, sessionID)
			return g != nil && g.Phase == core.GoalPhasePaused
		})
	}

	// Verify Distiller prompt used App Builder system prompt, included <existing_app_context>, and did NOT include <prior_goal>!
	reqs := distillClient.requests()
	if len(reqs) == 0 {
		t.Fatal("expected distiller requests")
	}
	firstReq := reqs[0]
	if !strings.Contains(firstReq.System, "App Studio Goal distiller") || !strings.Contains(firstReq.System, "ZERO technical jargon") {
		t.Fatalf("expected dedicated App Builder distiller system prompt, got:\n%s", firstReq.System)
	}
	userText := ""
	for _, blk := range firstReq.Messages[0].Content {
		if tb, ok := blk.(provider.TextBlock); ok {
			userText += tb.Text
		}
	}
	if !strings.Contains(userText, "<existing_app_context>") || !strings.Contains(userText, "RPG Quest") || !strings.Contains(userText, "frontend/App.tsx") {
		t.Fatalf("expected <existing_app_context> with app details in distiller user prompt:\n%s", userText)
	}
	if strings.Contains(userText, "<prior_goal>") {
		t.Fatalf("replace=true must NOT pass <prior_goal> into distiller:\n%s", userText)
	}

	// Verify activation reminder used App Builder copy with zero subagent/Swarm mentions.
	initRem, _ := capturedInitRem.Load().(string)
	if !strings.Contains(initRem, "Full-Budget Quality Mandate") || !strings.Contains(initRem, "every 3m") {
		t.Fatalf("expected App Builder activation reminder, got:\n%s", initRem)
	}
	if strings.Contains(strings.ToLower(initRem), "swarm") || strings.Contains(strings.ToLower(initRem), "subagent") {
		t.Fatalf("App Builder activation reminder must not mention Swarm/subagents:\n%s", initRem)
	}
}

func TestAppsGoal_GoalToolAvailability_GetElapsed_AndMutatingTools(t *testing.T) {
	useBuiltinSkillRegistry(t)
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	ctx := context.Background()

	// 1. Verify app_builder builtin skill grants goal: "yolo" and documents Timed Build Goals.
	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtinSkills errors: %v", errs)
	}
	abSkill := list["app_builder"]
	if abSkill.Permissions["goal"].Policy != "yolo" {
		t.Fatalf("app_builder skill must grant goal: yolo, got %+v", abSkill.Permissions["goal"])
	}
	if !strings.Contains(abSkill.Body, "Timed Build Goals") || !strings.Contains(abSkill.Body, "app_deploy") {
		t.Fatalf("app_builder skill missing Timed Build Goals guidance")
	}

	// 2. Verify all 5 app_* tools are recognized by isGoalMutatingTool.
	for _, toolName := range []string{"app_manifest_set", "app_deploy", "app_backend_test", "app_frontend_lint", "app_stage"} {
		if !isGoalMutatingTool(toolName) {
			t.Fatalf("expected isGoalMutatingTool(%q) == true", toolName)
		}
	}

	// 3. Verify app_builder turnBridge exposes `goal` ONLY when goalActive && !goalWrapUp.
	rec, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Goal Tool App"})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	appDir, _ := h.appsSup.store.AppDir(rec.ID)

	buildEffective := func(goalActive, goalWrapUp bool) core.Registry {
		snap := workerSnapshot{
			sessionKind: SessionKindAppBuilder,
			appID:       rec.ID,
			cwd:         appDir,
			options:     SessionOptions{Mode: "agentic", Access: "auto"},
			skills:      map[string]skills.SessionSkill{"app_builder": {Priority: 1, Active: true, Usable: "never"}},
			goalActive:  goalActive,
			goalWrapUp:  goalWrapUp,
		}
		tb := &turnBridge{
			sessionCWD: appDir,
			snap:       snap,
			env:        workerEnv{actorID: sessionID, cfg: h.cfgCell, appsSup: h.appsSup},
			reg: core.NewRegistry(
				&tools.GoalTool{},
				&tools.ReadTool{CWD: appDir},
				&tools.WriteTool{CWD: appDir},
				&tools.AppDeployTool{},
				&tools.FinishEntireRequestTool{},
			),
		}
		tb.skillEff, _ = skills.ResolveWithOptions(skillRegistry().all(), snap.skills, "agentic", skills.ResolveOptions{AllowInternalNever: true})
		return tb.effectiveRegistry()
	}

	if _, ok := buildEffective(false, false)["goal"]; ok {
		t.Fatal("app_builder must hide goal tool when no goal is active")
	}
	if _, ok := buildEffective(true, false)["goal"]; !ok {
		t.Fatal("app_builder must expose goal tool when goal is active")
	}
	wrapReg := buildEffective(true, true)
	if _, ok := wrapReg["goal"]; ok {
		t.Fatal("app_builder must hide goal tool during forced wrap-up")
	}
	if _, ok := wrapReg["write"]; ok {
		t.Fatal("app_builder must hide write tool during forced wrap-up")
	}
	if _, ok := wrapReg["read"]; ok {
		t.Fatal("app_builder must hide read tool during forced wrap-up")
	}
	if _, ok := wrapReg["app_deploy"]; !ok {
		t.Fatal("app_builder must keep app_deploy tool during forced wrap-up")
	}
	if _, ok := wrapReg["finish_entire_request"]; !ok {
		t.Fatal("app_builder must keep finish_entire_request tool during forced wrap-up")
	}

	// 4. Verify goal({op:"get"}) on app_builder returns elapsed, total_budget, elapsed_pct, periodic_interval.
	base := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	h.sessSup.setTestGoalClock(func() time.Time { return base.Add(6 * time.Minute) })

	res := h.sessSup.route(sessionID, false)
	if res.Error != "" {
		t.Fatalf("route: %s", res.Error)
	}
	replyCh := make(chan any, 1)
	res.Inbox <- Envelope{
		SessionID: sessionID,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.rec.Goal = &core.GoalState{
				ID:                 "goal_get_test",
				Revision:           1,
				Phase:              core.GoalPhaseActive,
				AppBuilder:         true,
				Objective:          "Build notes studio",
				CompletionCriteria: []string{"Notes save and search cleanly"},
				TotalDurationMs:    (15 * time.Minute).Milliseconds(),
				DeadlineAt:         base.Add(15 * time.Minute).UnixMilli(),
				PeriodicIntervalMs: (3 * time.Minute).Milliseconds(),
			}
			a.onGoalTool(goalToolReqMsg{
				gen:   a.gen,
				req:   tools.GoalToolRequest{Op: "get"},
				Reply: replyCh,
			})
		}},
	}
	rawRes := (<-replyCh).(goalToolRes)
	if rawRes.err != "" {
		t.Fatalf("goal get failed: %s", rawRes.err)
	}
	d := rawRes.resp.Details
	if d["elapsed"] != "6m" || d["remaining"] != "9m" || d["total_budget"] != "15m" || d["elapsed_pct"] != 40 || d["periodic_interval"] != "3m" {
		t.Fatalf("unexpected app_builder goal get details: %+v", d)
	}
}

func TestAppsGoal_JudgeSandboxAllowsAppDirAndBlocksOutsideDaemonPaths(t *testing.T) {
	t.Parallel()
	// Create realistic protected daemon directory hierarchy: <tmp>/.indirect-code/slots/slot-1/apps/my-app/
	baseRoot := filepath.Join(t.TempDir(), ".indirect-code")
	slotDir := filepath.Join(baseRoot, "slots", "slot-1")
	appDir := filepath.Join(slotDir, "apps", "my-app")
	siblingDir := filepath.Join(slotDir, "apps", "other-app")
	for _, dir := range []string{
		filepath.Join(appDir, "frontend"),
		filepath.Join(appDir, "backend"),
		siblingDir,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default function App() { return <div>AppOK</div>; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte("export default {};\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotDir, "config.json"), []byte(`{"apiKey":"top-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "secret.txt"), []byte("sibling-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	var toolResultTexts []string
	var mu sync.Mutex
	client := &scriptedGoalClient{
		handler: func(idx int, req provider.Request) []provider.Event {
			if idx == 0 {
				// Step 1: exercise read, glob, search, inspect inside appDir PLUS blocked probes outside appDir.
				calls := []provider.ToolCallBlock{
					{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"path":"frontend/App.tsx"}`)},
					{ID: "c2", Name: "glob", Arguments: json.RawMessage(`{"pattern":"**/*"}`)},
					{ID: "c3", Name: "search", Arguments: json.RawMessage(`{"pattern":"AppOK"}`)},
					{ID: "c4", Name: "inspect", Arguments: json.RawMessage(`{"path":"frontend"}`)},
					{ID: "c5", Name: "read", Arguments: mustJSON(map[string]string{"path": filepath.Join(slotDir, "config.json")})},
					{ID: "c6", Name: "read", Arguments: mustJSON(map[string]string{"path": filepath.Join(siblingDir, "secret.txt")})},
				}
				content := make([]provider.Content, len(calls))
				for i, c := range calls {
					content[i] = c
				}
				return []provider.Event{
					provider.EventDone{
						Stop:    provider.StopToolUse,
						Message: provider.Message{Role: provider.RoleAssistant, Content: content},
					},
				}
			}
			// Capture tool results returned to Judge on step 2.
			mu.Lock()
			for _, m := range req.Messages {
				if m.Role != provider.RoleTool {
					continue
				}
				for _, blk := range m.Content {
					if tr, ok := blk.(provider.ToolResultBlock); ok {
						txt := ""
						for _, inner := range tr.Content {
							if tb, ok := inner.(provider.TextBlock); ok {
								txt += tb.Text
							}
						}
						toolResultTexts = append(toolResultTexts, tr.CallID+":"+txt)
					}
				}
			}
			mu.Unlock()
			return goalToolCallEvents("c_verdict", submitGoalVerdictToolName, map[string]any{
				"verdict": "complete",
				"reason":  "Inspected app source files and verified deployment.",
			})
		},
	}

	now := time.Date(2026, 12, 21, 15, 13, 0, 0, time.UTC)
	goal := &core.GoalState{
		ID:                 "goal_sb_check",
		Phase:              core.GoalPhaseActive,
		AppBuilder:         true,
		Objective:          "Build verified app",
		CompletionCriteria: []string{"Frontend renders AppOK and is deployed"},
		TotalDurationMs:    (15 * time.Minute).Milliseconds(),
		DeadlineAt:         now.Add(2 * time.Minute).UnixMilli(),
	}

	verdict, err := runGoalJudge(context.Background(), client, provider.Model{ID: "claude-sonnet-4-6", MaxOutput: 4096}, "claude-sonnet-4-6", "sess_sb", goalJudgeInput{
		Goal:            goal,
		AgentSummary:    "Built and deployed app.",
		CWD:             appDir,
		AccessMode:      "auto",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (13 * time.Minute).Milliseconds(),
		RemainingMs:     (2 * time.Minute).Milliseconds(),
		TotalDurationMs: (15 * time.Minute).Milliseconds(),
		AppDeployed:     true,
	})
	if err != nil {
		t.Fatalf("runGoalJudge failed: %v", err)
	}
	if verdict.Verdict != "complete" {
		t.Fatalf("expected complete verdict, got %+v", verdict)
	}

	resByID := map[string]string{}
	for _, entry := range toolResultTexts {
		parts := strings.SplitN(entry, ":", 2)
		resByID[parts[0]] = parts[1]
	}
	// All 4 read-only calls inside <slot>/apps/my-app/ MUST succeed without protected-daemon-path errors!
	if !strings.Contains(resByID["c1"], "AppOK") {
		t.Fatalf("Judge read(frontend/App.tsx) failed inside app dir: %q", resByID["c1"])
	}
	if !strings.Contains(resByID["c2"], "App.tsx") {
		t.Fatalf("Judge glob(**/*) failed inside app dir: %q", resByID["c2"])
	}
	if !strings.Contains(resByID["c3"], "AppOK") {
		t.Fatalf("Judge search(AppOK) failed inside app dir: %q", resByID["c3"])
	}
	if !strings.Contains(resByID["c4"], "App.tsx") {
		t.Fatalf("Judge inspect(frontend) failed inside app dir: %q", resByID["c4"])
	}
	// Outside daemon paths MUST stay blocked!
	if strings.Contains(resByID["c5"], "top-secret") {
		t.Fatalf("Judge MUST NOT read slot config.json: %q", resByID["c5"])
	}
	if strings.Contains(resByID["c6"], "sibling-secret") {
		t.Fatalf("Judge MUST NOT read sibling app files: %q", resByID["c6"])
	}
}

func TestAppsGoal_JudgeDeployGate_FullBudgetCraftAudit_AndWrapUpBias(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	appDir := t.TempDir()

	baseGoal := &core.GoalState{
		ID:                 "g_judge_prompts",
		Phase:              core.GoalPhaseActive,
		AppBuilder:         true,
		Objective:          "Build a rich voxel sandbox app",
		CompletionCriteria: []string{"3D world editing", "Interactive tests and deploy"},
		TotalDurationMs:    (30 * time.Minute).Milliseconds(),
		DeadlineAt:         now.Add(24 * time.Minute).UnixMilli(),
	}

	// 1. Prompt with <65% elapsed & >=3m remaining & AppDeployed=true includes Full-Budget Craft Audit.
	earlyPrompt := buildGoalJudgePrompt(goalJudgeInput{
		Goal:            baseGoal,
		AgentSummary:    "Initial build deployed.",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (6 * time.Minute).Milliseconds(),
		RemainingMs:     (24 * time.Minute).Milliseconds(),
		TotalDurationMs: (30 * time.Minute).Milliseconds(),
		AppDeployed:     true,
	})
	for _, want := range []string{
		"Full-Budget Craft Audit",
		"30m",
		"24m",
		"80%",
		"frontend/App.tsx",
		"backend/server.js",
	} {
		if !strings.Contains(earlyPrompt, want) {
			t.Fatalf("early App Builder Judge prompt missing %q:\n%s", want, earlyPrompt)
		}
	}

	// 2. Prompt with >=80% elapsed (or <=3m remaining) & AppDeployed=true prefers complete (no craft audit).
	latePrompt := buildGoalJudgePrompt(goalJudgeInput{
		Goal:            baseGoal,
		AgentSummary:    "Polished and deployed.",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (27 * time.Minute).Milliseconds(),
		RemainingMs:     (3 * time.Minute).Milliseconds(),
		TotalDurationMs: (30 * time.Minute).Milliseconds(),
		AppDeployed:     true,
	})
	if !strings.Contains(latePrompt, "Wrap-Up Evaluation Guidance") || !strings.Contains(latePrompt, `Prefer verdict="complete"`) {
		t.Fatalf("late App Builder Judge prompt missing wrap-up complete bias:\n%s", latePrompt)
	}
	if strings.Contains(latePrompt, "Full-Budget Craft Audit") {
		t.Fatalf("late App Builder Judge prompt must not trigger Full-Budget Craft Audit:\n%s", latePrompt)
	}

	// 3. Mechanical deploy gate: even if Judge LLM outputs "complete" when AppDeployed=false on timed App Builder goal,
	//    runGoalJudge MUST return verdict="continue" instructing verification + app_deploy!
	undeployedClient := &scriptedGoalClient{
		handler: func(_ int, _ provider.Request) []provider.Event {
			return goalToolCallEvents("c_done", submitGoalVerdictToolName, map[string]any{
				"verdict": "complete",
				"reason":  "Looks good to me.",
			})
		},
	}
	v, err := runGoalJudge(context.Background(), undeployedClient, provider.Model{ID: "claude-sonnet-4-6", MaxOutput: 4096}, "claude-sonnet-4-6", "sess_deploy_gate", goalJudgeInput{
		Goal:            baseGoal,
		AgentSummary:    "Finished coding.",
		CWD:             appDir,
		AccessMode:      "auto",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (27 * time.Minute).Milliseconds(),
		RemainingMs:     (3 * time.Minute).Milliseconds(),
		TotalDurationMs: (30 * time.Minute).Milliseconds(),
		AppDeployed:     false,
	})
	if err != nil {
		t.Fatalf("runGoalJudge deploy gate failed: %v", err)
	}
	if v.Verdict != "continue" || !strings.Contains(v.Feedback, "app_deploy") || !strings.Contains(v.Feedback, "app_frontend_lint") {
		t.Fatalf("expected mechanical deploy gate continue verdict, got %+v", v)
	}
	// Verify prompt sent to Judge also carried MANDATORY DEPLOY GATE.
	sentPrompt := undeployedClient.requests()[0].Messages[0].Content[0].(provider.TextBlock).Text
	if !strings.Contains(sentPrompt, "MANDATORY DEPLOY GATE") {
		t.Fatalf("expected MANDATORY DEPLOY GATE in prompt:\n%s", sentPrompt)
	}

	// 4. Regular work-mode goal prompt stays 100% free of App Builder sections.
	regGoal := baseGoal.Clone()
	regGoal.AppBuilder = false
	regPrompt := buildGoalJudgePrompt(goalJudgeInput{
		Goal:         regGoal,
		AgentSummary: "Done.",
		Now:          now,
		IsAppBuilder: false,
	})
	if strings.Contains(regPrompt, "App Builder Status") || strings.Contains(regPrompt, "Full-Budget Craft Audit") || strings.Contains(regPrompt, "MANDATORY DEPLOY GATE") {
		t.Fatalf("regular work-mode Judge prompt leaked App Builder copy:\n%s", regPrompt)
	}
}

func TestAppsGoal_LifecycleSafety_JudgeInFlight_Pause_Clear_And_ClearAppSession(t *testing.T) {
	useBuiltinSkillRegistry(t)
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	ctx := context.Background()

	fixedNow := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	h.sessSup.setTestGoalClock(func() time.Time { return fixedNow })

	judgeRelease := make(chan struct{})
	judgeEntered := make(chan struct{}, 1)
	var distillCalls atomic.Int32
	client := &scriptedGoalClient{
		handler: func(_ int, req provider.Request) []provider.Event {
			// Distinguish distiller vs judge by tool names.
			for _, tl := range req.Tools {
				if tl.Name == submitGoalVerdictToolName {
					select {
					case judgeEntered <- struct{}{}:
					default:
					}
					<-judgeRelease
					return goalToolCallEvents("c_block", submitGoalVerdictToolName, map[string]any{
						"verdict": "blocked",
						"reason":  "Missing external API credentials from user",
					})
				}
			}
			distillCalls.Add(1)
			return goalToolCallEvents("c_def", setGoalDefinitionToolName, map[string]any{
				"objective":           "Build personal budget tracker",
				"completion_criteria": []string{"Complete UI and app_deploy"},
			})
		},
	}
	h.sessSup.setTestGoalClientFn(func(_ context.Context, _ string) (provider.Client, provider.Model, string) {
		return client, provider.Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}, "claude-sonnet-4-6"
	})

	h.sessSup.testStartWorker = func(snap workerSnapshot, env workerEnv, _ context.Context) {
		// Finish turn immediately WITHOUT calling app_deploy, leaving app in PhaseBuilding.
		env.inbox <- Envelope{
			SessionID: env.actorID,
			Payload:   workerFinishedMsg{gen: snap.gen},
		}
	}

	// A. Draft app stays in PhaseBuilding while Goal Judge is in flight (must NOT snap back to PhaseDraft!).
	rec, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Lifecycle Guard App"})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	if rec.Phase != apps.PhaseDraft {
		t.Fatalf("expected initial PhaseDraft, got %q", rec.Phase)
	}

	sendWSJSON(t, h, map[string]any{
		"type":      "set_goal",
		"requestId": "req-life-1",
		"sessionId": sessionID,
		"prompt":    "Build a personal budget tracker",
		"timeSpec":  "15m",
		"replace":   true,
	})

	select {
	case <-judgeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Goal Judge to start")
	}

	// While Judge is in flight, app MUST still be PhaseBuilding (NOT reverted to PhaseDraft)!
	duringJudge, err := h.appsSup.store.LoadApp(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if duringJudge.Phase != apps.PhaseBuilding {
		t.Fatalf("app snapped out of PhaseBuilding while Goal Judge was in flight! got phase=%q", duringJudge.Phase)
	}

	// Release Judge with "blocked" -> undeployed draft settles cleanly out of PhaseBuilding (into PhaseError with reason).
	close(judgeRelease)
	waitAppsGoalCond(t, 5*time.Second, "app settled after blocked Judge verdict", func() bool {
		cur, err := h.appsSup.store.LoadApp(rec.ID)
		return err == nil && cur.Phase == apps.PhaseError
	})

	// B. Pause during clarification / idle building settles undeployed draft cleanly back to PhaseDraft.
	clarifyClient := &scriptedGoalClient{
		handler: func(_ int, _ provider.Request) []provider.Event {
			return goalToolCallEvents("c_clarify", askGoalClarificationToolName, map[string]any{
				"questions": []map[string]any{
					{
						"header":   "Style",
						"question": "Which style do you prefer?",
						"options":  []string{"Clean minimal", "Colorful visual"},
					},
				},
			})
		},
	}
	h.sessSup.setTestGoalClientFn(func(_ context.Context, _ string) (provider.Client, provider.Model, string) {
		return clarifyClient, provider.Model{ID: "claude-sonnet-4-6", ContextWindow: 200000, MaxOutput: 8192}, "claude-sonnet-4-6"
	})

	rec2, sessionID2, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Pause Settle App"})
	if err != nil {
		t.Fatalf("CreateApp 2: %v", err)
	}
	sendWSJSON(t, h, map[string]any{
		"type":      "set_goal",
		"requestId": "req-clarify-1",
		"sessionId": sessionID2,
		"prompt":    "Build a habit tracker",
		"timeSpec":  "15m",
		"replace":   true,
	})
	waitAppsGoalCond(t, 5*time.Second, "app entered PhaseBuilding for clarification", func() bool {
		cur, err := h.appsSup.store.LoadApp(rec2.ID)
		g := actorGoalSnapshot(t, h, sessionID2)
		return err == nil && cur.Phase == apps.PhaseBuilding && g != nil && g.Phase == core.GoalPhaseClarifying
	})
	// Now pause_goal -> must dismiss clarification AND settle draft back to PhaseDraft!
	sendWSJSON(t, h, map[string]any{
		"type":      "pause_goal",
		"sessionId": sessionID2,
	})
	waitAppsGoalCond(t, 5*time.Second, "paused draft returned to PhaseDraft", func() bool {
		cur, err := h.appsSup.store.LoadApp(rec2.ID)
		g := actorGoalSnapshot(t, h, sessionID2)
		return err == nil && cur.Phase == apps.PhaseDraft && g != nil && g.Phase == core.GoalPhasePaused
	})

	// C. ClearAppSession clears Goal, timers, pendingAct, initReminder, and pendingReminders cleanly.
	res2 := h.sessSup.route(sessionID2, false)
	if res2.Error != "" {
		t.Fatalf("route 2: %s", res2.Error)
	}
	seeded2 := make(chan struct{})
	res2.Inbox <- Envelope{
		SessionID: sessionID2,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.rec.Goal = &core.GoalState{
				ID:                 "goal_to_clear",
				Revision:           2,
				Phase:              core.GoalPhaseActive,
				AppBuilder:         true,
				Objective:          "Some goal",
				TotalDurationMs:    (15 * time.Minute).Milliseconds(),
				DeadlineAt:         fixedNow.Add(15 * time.Minute).UnixMilli(),
				PeriodicIntervalMs: (3 * time.Minute).Milliseconds(),
			}
			a.armGoalTimers()
			a.goalPendingAct = &pendingGoalActivation{opID: 99, rawPrompt: "stale"}
			a.goalInitReminder = "stale init"
			a.goalPendingReminders = []string{"stale pending"}
			_ = a.persistGoalLocked(false)
			close(seeded2)
		}},
	}
	<-seeded2

	if err := h.appsSup.ClearAppSession(rec2.ID); err != nil {
		t.Fatalf("ClearAppSession: %v", err)
	}

	verified := make(chan string, 1)
	res2.Inbox <- Envelope{
		SessionID: sessionID2,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			switch {
			case a.rec.Goal != nil:
				verified <- "rec.Goal was not cleared"
			case a.goalTimer != nil:
				verified <- "goalTimer was not cleared"
			case a.goalPendingAct != nil:
				verified <- "goalPendingAct was not cleared"
			case a.goalInitReminder != "":
				verified <- "goalInitReminder was not cleared"
			case len(a.goalPendingReminders) != 0:
				verified <- "goalPendingReminders was not cleared"
			default:
				verified <- ""
			}
		}},
	}
	if problem := <-verified; problem != "" {
		t.Fatalf("onClearAppSession left goal state dirty: %s", problem)
	}

	disk := newDiskStore(h.dataDir)
	reloaded, _, err := disk.loadSessionHotFused(sessionID2, true)
	if err != nil {
		t.Fatalf("reload cleared app session: %v", err)
	}
	if reloaded.Goal != nil {
		t.Fatalf("expected persisted Goal==nil after ClearAppSession, got %+v", reloaded.Goal)
	}
}

func TestAppsGoal_PeriodicTimerFiresAppBuilderTimeCheck(t *testing.T) {
	useBuiltinSkillRegistry(t)
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	ctx := context.Background()

	base := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	cur := base
	h.sessSup.setTestGoalClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	})

	capturedPrompts := make(chan string, 4)
	h.sessSup.testStartWorker = func(snap workerSnapshot, env workerEnv, _ context.Context) {
		capturedPrompts <- snap.prompt
		env.inbox <- Envelope{
			SessionID: env.actorID,
			Payload:   workerFinishedMsg{gen: snap.gen, cancelled: true},
		}
	}

	_, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Timer Check App"})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}

	res := h.sessSup.route(sessionID, false)
	if res.Error != "" {
		t.Fatalf("route: %s", res.Error)
	}

	// Seed active 15m App Builder goal and fire timer at +3m elapsed.
	clockMu.Lock()
	cur = base.Add(3 * time.Minute)
	clockMu.Unlock()

	res.Inbox <- Envelope{
		SessionID: sessionID,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.rec.Goal = &core.GoalState{
				ID:                 "goal_timer_app",
				Revision:           1,
				Phase:              core.GoalPhaseActive,
				AppBuilder:         true,
				Objective:          "Build interactive synthesizer studio",
				CompletionCriteria: []string{"Audio engine and sequencer"},
				TotalDurationMs:    (15 * time.Minute).Milliseconds(),
				DeadlineAt:         base.Add(15 * time.Minute).UnixMilli(),
				PeriodicIntervalMs: (3 * time.Minute).Milliseconds(),
			}
			a.goalTimerGen = 5
			a.onGoalTimerFire(goalTimerFireMsg{timerGen: 5})
		}},
	}

	select {
	case prompt := <-capturedPrompts:
		for _, want := range []string{
			"[App Builder Time Check — tick_3m]",
			"Elapsed: 3m / 15m (20% used)",
			"Remaining: 12m",
			"Next automatic time check in ~3m",
			"abundant time",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("periodic App Builder timer prompt missing %q:\n%s", want, prompt)
			}
		}
		lower := strings.ToLower(prompt)
		if strings.Contains(lower, "swarm") || strings.Contains(lower, "subagent") {
			t.Fatalf("periodic App Builder timer prompt must not mention Swarm/subagents:\n%s", prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tick_3m wake turn")
	}
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

func makeTestPNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestAppsFrontendLint_SavesPreviewPNG_PrunesPast16_PreservesBuildHash_AndAllowsInspectImages(t *testing.T) {
	useBuiltinSkillRegistry(t)

	validPNG := makeTestPNGBytes(t, 64, 48, color.RGBA{R: 40, G: 120, B: 220, A: 255})
	validB64 := base64.StdEncoding.EncodeToString(validPNG)

	var reqMu sync.Mutex
	var lastReq map[string]any
	var returnBadB64 atomic.Bool

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/indirect-code/apps/lint" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqMu.Lock()
		lastReq = body
		reqMu.Unlock()

		resp := map[string]any{
			"ok":         true,
			"errors":     []any{},
			"warnings":   []string{},
			"output":     "render: ok",
			"durationMs": 420,
			"theme":      body["theme"],
		}
		if ss, ok := body["screenshot"].(bool); !ok || ss {
			if returnBadB64.Load() {
				resp["screenshotBase64"] = base64.StdEncoding.EncodeToString([]byte("not-a-png"))
			} else {
				resp["screenshotBase64"] = validB64
				resp["screenshotWidth"] = 1280
				resp["screenshotHeight"] = 720
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer gwSrv.Close()

	h := newAppsTestHarness(t, gwSrv.URL)
	ctx := context.Background()

	rec, _, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Visual Craft App"})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	appDir, err := h.appsSup.store.AppDir(rec.ID)
	if err != nil {
		t.Fatalf("AppDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default function App() { return <div>Craft</div>; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hashBefore, err := computeAppBuildHash(appDir)
	if err != nil {
		t.Fatalf("computeAppBuildHash before: %v", err)
	}

	tb := &turnBridge{
		cfg: *h.cfgCell.load(),
		snap: workerSnapshot{
			sessionKind: SessionKindAppBuilder,
			appID:       rec.ID,
			cwd:         appDir,
		},
		env: workerEnv{
			cfg:     h.cfgCell,
			appsSup: h.appsSup,
			secrets: h.secrets,
		},
		sessionCWD: appDir,
	}
	bridge := newAppToolBridge(tb)
	lintTool := tools.NewAppFrontendLintTool(bridge)

	// 1. Run app_frontend_lint with custom screenshot_name, light theme, and mobile viewport.
	toolRes, err := lintTool.Execute(ctx, json.RawMessage(`{"screenshot_name":"combat","theme":"light","viewport":{"width":390,"height":844}}`), nil)
	if err != nil {
		t.Fatalf("AppFrontendLintTool.Execute: %v", err)
	}
	outText := ""
	for _, blk := range toolRes.Content {
		if tb, ok := blk.(provider.TextBlock); ok {
			outText += tb.Text
		}
	}
	if !strings.Contains(outText, "Screenshot saved: _preview/combat.png (1280x720, light)") ||
		!strings.Contains(outText, `inspect_images({ paths: ["_preview/combat.png"]`) {
		t.Fatalf("missing screenshot guidance in tool output:\n%s", outText)
	}
	if strings.Contains(outText, validB64) {
		t.Fatal("raw PNG base64 leaked into tool output text")
	}
	detMap, _ := toolRes.Details.(map[string]any)
	if detLint, ok := detMap["lint"].(tools.AppFrontendLintResult); !ok || detLint.ScreenshotBase64 != "" || detLint.ScreenshotPath != "_preview/combat.png" {
		t.Fatalf("unexpected tool lint details: %+v", toolRes.Details)
	}

	// Verify gateway received screenshot=true, theme=light, viewport={width:390,height:844}.
	reqMu.Lock()
	gotTheme := lastReq["theme"]
	gotShot := lastReq["screenshot"]
	gotVP, _ := lastReq["viewport"].(map[string]any)
	reqMu.Unlock()
	if gotShot != true || gotTheme != "light" || gotVP["width"] != float64(390) || gotVP["height"] != float64(844) {
		t.Fatalf("unexpected gateway lint request: shot=%v theme=%v vp=%+v", gotShot, gotTheme, gotVP)
	}

	// Verify PNG written accurately to <appDir>/_preview/combat.png.
	savedBytes, err := os.ReadFile(filepath.Join(appDir, "_preview", "combat.png"))
	if err != nil {
		t.Fatalf("ReadFile _preview/combat.png: %v", err)
	}
	if !bytes.Equal(savedBytes, validPNG) {
		t.Fatalf("saved PNG mismatch: got %d bytes, want %d bytes", len(savedBytes), len(validPNG))
	}

	// Verify _preview/ does NOT affect computeAppBuildHash or ReadFrontendBundle!
	hashAfter, err := computeAppBuildHash(appDir)
	if err != nil {
		t.Fatalf("computeAppBuildHash after: %v", err)
	}
	if hashAfter != hashBefore {
		t.Fatalf("writing _preview/ PNG altered computeAppBuildHash: before=%s after=%s", hashBefore, hashAfter)
	}
	bundle, err := h.appsSup.store.ReadFrontendBundle(rec.ID)
	if err != nil {
		t.Fatalf("ReadFrontendBundle: %v", err)
	}
	for k := range bundle.Files {
		if strings.Contains(k, "_preview") {
			t.Fatalf("_preview leaked into ReadFrontendBundle: %q", k)
		}
	}

	// 2. Invalid/non-PNG base64 is ignored cleanly without failing lint or writing junk.
	returnBadB64.Store(true)
	badRes, err := bridge.LintFrontend(ctx, tools.AppFrontendLintOptions{ScreenshotName: "corrupt"})
	if err != nil {
		t.Fatalf("LintFrontend with corrupt PNG returned error: %v", err)
	}
	if !badRes.OK || badRes.ScreenshotBase64 != "" || badRes.ScreenshotPath != "" {
		t.Fatalf("expected corrupt PNG to be skipped cleanly, got %+v", badRes)
	}
	if _, statErr := os.Stat(filepath.Join(appDir, "_preview", "corrupt.png")); !os.IsNotExist(statErr) {
		t.Fatalf("corrupt PNG should not be written to disk")
	}
	returnBadB64.Store(false)

	// 3. Pruning: saving 18 distinct screenshots retains at most 16 PNGs and ALWAYS keeps the newest.
	baseMod := time.Now().Add(-30 * time.Minute)
	for i := 1; i <= 18; i++ {
		name := fmt.Sprintf("shot_%02d", i)
		res, err := bridge.LintFrontend(ctx, tools.AppFrontendLintOptions{ScreenshotName: name})
		if err != nil {
			t.Fatalf("LintFrontend(%s): %v", name, err)
		}
		if res.ScreenshotPath != "_preview/"+name+".png" {
			t.Fatalf("unexpected screenshotPath %q", res.ScreenshotPath)
		}
		// Assign strictly monotonic modtimes so pruning order is deterministic.
		ts := baseMod.Add(time.Duration(i) * time.Minute)
		_ = os.Chtimes(filepath.Join(appDir, "_preview", name+".png"), ts, ts)
	}
	entries, err := os.ReadDir(filepath.Join(appDir, "_preview"))
	if err != nil {
		t.Fatal(err)
	}
	pngCount := 0
	names := map[string]bool{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".png") {
			pngCount++
			names[e.Name()] = true
		}
	}
	if pngCount != 16 {
		t.Fatalf("expected _preview/ pruned to 16 PNGs, got %d (%v)", pngCount, names)
	}
	if !names["shot_18.png"] {
		t.Fatalf("newest screenshot shot_18.png was unexpectedly pruned: %v", names)
	}

	// 4. app_builder skill & policy permit inspect_images on _preview/latest.png inside <slot>/apps/<appId>/.
	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtinSkills errors: %v", errs)
	}
	abSkill := list["app_builder"]
	if abSkill.Permissions["inspect_images"].Policy != "yolo" {
		t.Fatalf("app_builder must grant inspect_images: yolo, got %+v", abSkill.Permissions["inspect_images"])
	}
	if !strings.Contains(abSkill.Body, "_preview/") || !strings.Contains(abSkill.Body, "inspect_images") {
		t.Fatalf("app_builder skill prompt missing _preview/ screenshot and inspect_images guidance")
	}

	latestRes, err := bridge.LintFrontend(ctx, tools.AppFrontendLintOptions{})
	if err != nil {
		t.Fatalf("LintFrontend default latest: %v", err)
	}
	if latestRes.ScreenshotPath != "_preview/latest.png" {
		t.Fatalf("expected default _preview/latest.png, got %q", latestRes.ScreenshotPath)
	}

	// Verify locked app_builder sandbox permits _preview/latest.png and blocks sibling apps.
	abSandbox := tools.NewSandbox(appDir)
	abSandbox.AllowScratch(appDir)
	abSandbox.SetInteractivePolicy("auto", nil)
	abSandbox.SetGuardPolicies("deny", "deny")
	abSandbox.Lock()
	if err := abSandbox.CheckReadPath(filepath.Join(appDir, "_preview", "latest.png")); err != nil {
		t.Fatalf("locked app_builder sandbox must allow reading _preview/latest.png: %v", err)
	}
	siblingDir := filepath.Join(filepath.Dir(appDir), "other-app")
	if err := abSandbox.CheckReadPath(filepath.Join(siblingDir, "_preview", "latest.png")); err == nil {
		t.Fatalf("locked app_builder sandbox must block reading sibling app preview")
	}

	// Evaluate policy under a realistic protected ~/.indirect-code/slots/slot-1/apps/<appId> hierarchy:
	// own _preview/latest.png -> VerdictAllow; sibling app preview -> VerdictDeny!
	protAppDir := filepath.Join(t.TempDir(), ".indirect-code", "slots", "slot-1", "apps", "my-app")
	protSiblingDir := filepath.Join(filepath.Dir(protAppDir), "other-app")
	if err := os.MkdirAll(filepath.Join(protAppDir, "_preview"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protAppDir, "_preview", "latest.png"), validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	evAllow := tools.EvaluateToolCallWithOptions(
		"inspect_images",
		json.RawMessage(`{"paths":["_preview/latest.png"],"prompt":"Check layout and contrast"}`),
		"auto",
		protAppDir,
		"",
		false,
		nil,
		tools.ToolPolicyOptions{
			ExtraScratchRoots:         []string{protAppDir},
			SensitiveDaemonReadPolicy: "deny",
		},
	)
	if evAllow.Verdict != tools.VerdictAllow {
		t.Fatalf("app_builder inspect_images on _preview/latest.png should be VerdictAllow, got %v (%s)", evAllow.Verdict, evAllow.Meta.Reason)
	}

	evDeny := tools.EvaluateToolCallWithOptions(
		"inspect_images",
		mustJSON(map[string]any{"paths": []string{filepath.Join(protSiblingDir, "_preview", "latest.png")}, "prompt": "steal"}),
		"auto",
		protAppDir,
		"",
		false,
		nil,
		tools.ToolPolicyOptions{
			ExtraScratchRoots:         []string{protAppDir},
			SensitiveDaemonReadPolicy: "deny",
		},
	)
	if evDeny.Verdict != tools.VerdictDeny {
		t.Fatalf("app_builder inspect_images on sibling app must be VerdictDeny, got %v (%s)", evDeny.Verdict, evDeny.Meta.Reason)
	}
}

func TestAppsGoal_JudgeInspectImages_AllowedInAppBuilder_BlockedOutside_AndVisionErrorFallback(t *testing.T) {
	t.Parallel()

	baseRoot := filepath.Join(t.TempDir(), ".indirect-code")
	slotDir := filepath.Join(baseRoot, "slots", "slot-1")
	appDir := filepath.Join(slotDir, "apps", "my-app")
	siblingDir := filepath.Join(slotDir, "apps", "other-app")
	for _, dir := range []string{
		filepath.Join(appDir, "frontend"),
		filepath.Join(appDir, "_preview"),
		filepath.Join(siblingDir, "_preview"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default function App() { return <div>Polished</div>; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pngBytes := makeTestPNGBytes(t, 64, 48, color.RGBA{R: 30, G: 180, B: 90, A: 255})
	if err := os.WriteFile(filepath.Join(appDir, "_preview", "latest.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "_preview", "secret.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 21, 19, 13, 0, 0, time.UTC)
	goal := &core.GoalState{
		ID:                 "goal_visual_judge",
		Phase:              core.GoalPhaseActive,
		AppBuilder:         true,
		Objective:          "Build a polished personal dashboard",
		CompletionCriteria: []string{"Visual polish verified and deployed"},
		TotalDurationMs:    (15 * time.Minute).Milliseconds(),
		DeadlineAt:         now.Add(2 * time.Minute).UnixMilli(),
	}

	// 1. App Builder Goal Judge prompt lists _preview/latest.png, exposes inspect_images, allows inspecting _preview/latest.png, and blocks sibling PNGs.
	var sawVisionImgCall atomic.Int32
	var judgeStep atomic.Int32
	var capturedToolResults []string
	var resMu sync.Mutex

	judgeAndVisionClient := &scriptedGoalClient{
		handler: func(_ int, req provider.Request) []provider.Event {
			// Detect isolated inspect_images subagent call via Meta["inspect_images"].
			if len(req.Messages) > 0 && req.Messages[0].Meta["inspect_images"] != "" {
				sawVisionImgCall.Add(1)
				hasImage := false
				for _, blk := range req.Messages[0].Content {
					if _, ok := blk.(provider.ImageBlock); ok {
						hasImage = true
					}
				}
				reply := "Visual QA passed: clean layout, crisp contrast, no clipped text."
				if !hasImage {
					reply = "ERROR: missing image block"
				}
				return []provider.Event{
					provider.EventDone{
						Stop:    provider.StopEnd,
						Message: provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: reply}}},
					},
				}
			}

			step := judgeStep.Add(1)
			if step == 1 {
				// Confirm inspect_images tool is exposed to App Builder Judge and _preview/latest.png is listed in prompt.
				hasInspectTool := false
				for _, tl := range req.Tools {
					if tl.Name == "inspect_images" {
						hasInspectTool = true
					}
				}
				if !hasInspectTool {
					return goalToolCallEvents("c_fail", submitGoalVerdictToolName, map[string]any{
						"verdict": "blocked",
						"reason":  "inspect_images tool missing from App Builder Judge",
					})
				}
				calls := []provider.ToolCallBlock{
					{ID: "img_ok", Name: "inspect_images", Arguments: json.RawMessage(`{"paths":["_preview/latest.png"],"prompt":"Inspect layout and contrast"}`)},
					{ID: "img_blocked", Name: "inspect_images", Arguments: mustJSON(map[string]any{"paths": []string{filepath.Join(siblingDir, "_preview", "secret.png")}, "prompt": "Steal sibling screenshot"})},
				}
				content := make([]provider.Content, len(calls))
				for i, c := range calls {
					content[i] = c
				}
				return []provider.Event{
					provider.EventDone{
						Stop:    provider.StopToolUse,
						Message: provider.Message{Role: provider.RoleAssistant, Content: content},
					},
				}
			}

			resMu.Lock()
			for _, m := range req.Messages {
				if m.Role != provider.RoleTool {
					continue
				}
				for _, blk := range m.Content {
					if tr, ok := blk.(provider.ToolResultBlock); ok {
						txt := ""
						for _, inner := range tr.Content {
							if tb, ok := inner.(provider.TextBlock); ok {
								txt += tb.Text
							}
						}
						capturedToolResults = append(capturedToolResults, fmt.Sprintf("%s|err=%v|%s", tr.CallID, tr.IsError, txt))
					}
				}
			}
			resMu.Unlock()

			return goalToolCallEvents("c_done", submitGoalVerdictToolName, map[string]any{
				"verdict": "complete",
				"reason":  "Verified rendered screenshot and deployment cleanly.",
			})
		},
	}

	verdict, err := runGoalJudge(context.Background(), judgeAndVisionClient, provider.Model{ID: "claude-sonnet-4-6", MaxOutput: 4096}, "claude-sonnet-4-6", "sess_judge_vis", goalJudgeInput{
		Goal:            goal,
		AgentSummary:    "Built, visually verified, and deployed.",
		CWD:             appDir,
		AccessMode:      "auto",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (13 * time.Minute).Milliseconds(),
		RemainingMs:     (2 * time.Minute).Milliseconds(),
		TotalDurationMs: (15 * time.Minute).Milliseconds(),
		AppDeployed:     true,
	})
	if err != nil {
		t.Fatalf("runGoalJudge failed: %v", err)
	}
	if verdict.Verdict != "complete" {
		t.Fatalf("expected complete verdict, got %+v", verdict)
	}
	if sawVisionImgCall.Load() != 1 {
		t.Fatalf("expected exactly 1 vision subagent call (only allowed _preview/latest.png), got %d", sawVisionImgCall.Load())
	}

	byID := map[string]string{}
	for _, row := range capturedToolResults {
		parts := strings.SplitN(row, "|", 2)
		byID[parts[0]] = parts[1]
	}
	if !strings.HasPrefix(byID["img_ok"], "err=false|") || !strings.Contains(byID["img_ok"], "Visual QA passed") {
		t.Fatalf("expected allowed _preview/latest.png inspect_images to succeed, got %q", byID["img_ok"])
	}
	if !strings.Contains(byID["img_blocked"], "err=true|") {
		t.Fatalf("expected sibling app inspect_images to be blocked, got %q", byID["img_blocked"])
	}
	checkedPreview := false
	for _, f := range verdict.CheckedFiles {
		if f == "_preview/latest.png" {
			checkedPreview = true
		}
	}
	if !checkedPreview {
		t.Fatalf("expected _preview/latest.png in CheckedFiles, got %v", verdict.CheckedFiles)
	}
	// Verify prompt sent to Judge advertised _preview/latest.png.
	judgePrompt := judgeAndVisionClient.requests()[0].Messages[0].Content[0].(provider.TextBlock).Text
	if !strings.Contains(judgePrompt, "_preview/latest.png") {
		t.Fatalf("expected Judge prompt to list _preview/latest.png:\n%s", judgePrompt)
	}

	// 2. Non-vision model fallback: inspect_images returns error tool result cleanly and Judge still completes via code inspection.
	var fallbackStep atomic.Int32
	fallbackClient := &scriptedGoalClient{
		handler: func(_ int, req provider.Request) []provider.Event {
			if len(req.Messages) > 0 && req.Messages[0].Meta["inspect_images"] != "" {
				return []provider.Event{
					provider.EventDone{Stop: provider.StopError, Err: fmt.Errorf("HTTP 400: model does not support image inputs")},
				}
			}
			step := fallbackStep.Add(1)
			if step == 1 {
				return goalToolCallEvents("img_novision", "inspect_images", map[string]any{
					"paths":  []string{"_preview/latest.png"},
					"prompt": "Check layout",
				})
			}
			// Verify Judge received an error tool result (not a hard crash) and can fall back to submit_goal_verdict.
			sawErrResult := false
			for _, m := range req.Messages {
				if m.Role != provider.RoleTool {
					continue
				}
				for _, blk := range m.Content {
					if tr, ok := blk.(provider.ToolResultBlock); ok && tr.CallID == "img_novision" && tr.IsError {
						sawErrResult = true
					}
				}
			}
			if !sawErrResult {
				return goalToolCallEvents("c_bad", submitGoalVerdictToolName, map[string]any{
					"verdict": "blocked",
					"reason":  "expected clean tool error on vision-unsupported model",
				})
			}
			return goalToolCallEvents("c_fallback", submitGoalVerdictToolName, map[string]any{
				"verdict": "complete",
				"reason":  "Vision unavailable; verified via source code and deployment state.",
			})
		},
	}

	fbVerdict, err := runGoalJudge(context.Background(), fallbackClient, provider.Model{ID: "text-only-model", MaxOutput: 4096}, "text-only-model", "sess_judge_novis", goalJudgeInput{
		Goal:            goal,
		AgentSummary:    "Deployed cleanly.",
		CWD:             appDir,
		AccessMode:      "auto",
		Now:             now,
		IsAppBuilder:    true,
		ElapsedMs:       (13 * time.Minute).Milliseconds(),
		RemainingMs:     (2 * time.Minute).Milliseconds(),
		TotalDurationMs: (15 * time.Minute).Milliseconds(),
		AppDeployed:     true,
	})
	if err != nil {
		t.Fatalf("runGoalJudge non-vision fallback failed: %v", err)
	}
	if fbVerdict.Verdict != "complete" {
		t.Fatalf("expected complete fallback verdict, got %+v", fbVerdict)
	}

	// 3. Regular work-mode Goal Judge (IsAppBuilder: false) must NOT expose inspect_images.
	regGoal := goal.Clone()
	regGoal.AppBuilder = false
	var regularSawInspectTool atomic.Bool
	regClient := &scriptedGoalClient{
		handler: func(_ int, req provider.Request) []provider.Event {
			for _, tl := range req.Tools {
				if tl.Name == "inspect_images" {
					regularSawInspectTool.Store(true)
				}
			}
			return goalToolCallEvents("c_reg", submitGoalVerdictToolName, map[string]any{
				"verdict": "complete",
				"reason":  "Work goal done.",
			})
		},
	}
	regVerdict, err := runGoalJudge(context.Background(), regClient, provider.Model{ID: "claude-sonnet-4-6", MaxOutput: 4096}, "claude-sonnet-4-6", "sess_judge_reg", goalJudgeInput{
		Goal:         regGoal,
		AgentSummary: "Done.",
		CWD:          appDir,
		AccessMode:   "auto",
		Now:          now,
		IsAppBuilder: false,
	})
	if err != nil || regVerdict.Verdict != "complete" {
		t.Fatalf("regular Goal Judge failed: verdict=%+v err=%v", regVerdict, err)
	}
	if regularSawInspectTool.Load() {
		t.Fatal("regular work-mode Goal Judge must NOT expose inspect_images")
	}
}

func TestAppsCreate_LongPromptDescriptionTruncatesCleanly(t *testing.T) {
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	longPrompt := strings.Repeat("Crie um RPG 3D completo estilo Old School RuneScape offline com combate, skills e missões. ", 15)
	longName := strings.Repeat("Runia 3D Kingdom ", 8)
	rec, sessionID, err := h.appsSup.CreateApp(context.Background(), appCreateRequest{
		Name:        longName,
		Description: longPrompt,
		Category:    "games",
	})
	if err != nil {
		t.Fatalf("CreateApp with >500-char prompt description failed: %v", err)
	}
	if sessionID == "" {
		t.Fatal("expected linked builder sessionID")
	}
	if len([]rune(rec.Manifest.Description)) > 500 {
		t.Fatalf("expected truncated description <= 500 runes, got %d", len([]rune(rec.Manifest.Description)))
	}
	if len([]rune(rec.Manifest.Name)) > 80 {
		t.Fatalf("expected truncated name <= 80 runes, got %d", len([]rune(rec.Manifest.Name)))
	}
}
