package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
	"indirect/indirect-code-daemon/packages/skills"
)

func goalToolCallEvents(callID, name string, args any) []provider.Event {
	raw, _ := json.Marshal(args)
	msg := provider.Message{
		Role: provider.RoleAssistant,
		Content: []provider.Content{
			provider.ToolCallBlock{ID: callID, Name: name, Arguments: raw},
		},
	}
	return []provider.Event{
		provider.EventToolStart{ID: callID, Name: name},
		provider.EventToolArgs{ID: callID, Delta: string(raw)},
		provider.EventToolEnd{ID: callID},
		provider.EventDone{Message: msg, Stop: provider.StopToolUse},
	}
}

func goalTextEvents(text string) []provider.Event {
	msg := provider.Message{
		Role:    provider.RoleAssistant,
		Content: []provider.Content{provider.TextBlock{Text: text}},
	}
	return []provider.Event{
		provider.EventTextDelta{Delta: text},
		provider.EventDone{Message: msg, Stop: provider.StopEnd},
	}
}

func newGoalBootHarnessAt(
	t *testing.T,
	dataDir, workDir string,
	clientFn goalProviderFn,
	clockFn func() time.Time,
	workerFn func(snap workerSnapshot, env workerEnv, ctx context.Context),
) *swarmTestHarness {
	t.Helper()
	useBuiltinSkillRegistry(t)

	h := &swarmTestHarness{
		t:       t,
		dataDir: dataDir,
		workDir: workDir,
		evSig:   make(chan struct{}, 1),
	}
	dcfg := defaultConfig()
	dcfg.HostID = "host_swarm_test"
	h.cfg.store(dcfg)

	h.ws = newWSActor()
	h.ws.send = func(ev any) error {
		if m, ok := ev.(map[string]any); ok {
			h.evMu.Lock()
			h.events = append(h.events, m)
			h.evMu.Unlock()
			select {
			case h.evSig <- struct{}{}:
			default:
			}
		}
		return nil
	}
	h.bg = newBGSupervisor(dataDir)
	h.sup = newSessionSupervisor(dataDir, &h.cfg, h.ws, h.bg)
	h.sup.testStartWorker = workerFn
	if clientFn != nil {
		h.sup.setTestGoalClientFn(clientFn)
	}
	if clockFn != nil {
		h.sup.setTestGoalClock(clockFn)
	}
	h.swarms = newSwarmSupervisor(dataDir, &h.cfg, h.sup, h.bg)
	h.sup.swarms = h.swarms

	emitTo := func(ev any) { h.ws.emit(ev) }
	notifyTo := func(string) {}
	hostOf := func() string { return "host_swarm_test" }

	h.sup.emitFn = emitTo
	h.sup.notifyFn = notifyTo
	h.bg.hostID = hostOf
	h.bg.emit = emitTo
	h.bg.session = func(id string) (chan Envelope, chan any, bool) {
		res := h.sup.route(id, false)
		if res.Error != "" {
			return nil, nil, false
		}
		return res.Inbox, res.Control, true
	}
	h.swarms.emit = emitTo
	h.swarms.notify = notifyTo
	h.swarms.hostID = hostOf

	h.admin = &sessionAdmin{
		dataDir: dataDir,
		route:   h.sup.route,
		purge:   h.sup.purge,
		bg:      h.bg,
		swarms:  h.swarms,
		cfg:     &h.cfg,
		emit:    emitTo,
		onEvent: notifyTo,
		search:  h.sup.searchRef(),
	}
	h.server = newWSServer(dataDir, &h.cfg, h.sup, h.bg, nil, h.admin, h.ws)
	h.server.swarms = h.swarms
	h.sup.onPurge = h.server.deleteLane

	for _, child := range []interface{ run(*sync.WaitGroup) }{h.ws, h.bg, h.swarms, h.sup} {
		h.wg.Add(1)
		go child.run(&h.wg)
	}
	h.swarms.waitBoot()
	t.Cleanup(func() {
		h.shutdown()
	})
	return h
}

func createGoalTestSession(t *testing.T, h *swarmTestHarness, id string, withSwarmSkill bool) *SessionRecord {
	t.Helper()
	now := time.Now().UnixMilli()
	sks := map[string]skills.SessionSkill{
		"build": {Priority: 1, Active: true},
	}
	if withSwarmSkill {
		sks = map[string]skills.SessionSkill{
			"swarm": {Priority: 1, Active: true},
		}
	}
	rec := &SessionRecord{
		ID:        id,
		CWD:       h.workDir,
		Title:     "New conversation",
		Model:     "claude-sonnet-4-6",
		Status:    "idle",
		Jailed:    true,
		CreatedAt: now,
		UpdatedAt: now,
		Options: SessionOptions{
			Mode:   "agentic",
			Effort: "medium",
			Access: "auto",
		},
		Skills: sks,
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		t.Fatalf("create goal session meta: %v", err)
	}
	return rec
}

func sendGoalCmdSync(t *testing.T, sup *sessionSupervisor, sid string, cmd goalCmdMsg) goalCmdResult {
	t.Helper()
	res := sup.route(sid, false)
	if res.Error != "" {
		t.Fatalf("route %s: %s", sid, res.Error)
	}
	reply := make(chan any, 1)
	cmd.Reply = reply
	res.Inbox <- Envelope{SessionID: sid, Payload: cmd}
	select {
	case r := <-reply:
		gr, ok := r.(goalCmdResult)
		if !ok {
			t.Fatalf("unexpected goalCmd reply type %T", r)
		}
		return gr
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for goalCmd %s", cmd.Op)
		return goalCmdResult{}
	}
}

func readActorGoal(t *testing.T, sup *sessionSupervisor, sid string) *core.GoalState {
	t.Helper()
	gr := sendGoalCmdSync(t, sup, sid, goalCmdMsg{Op: "get"})
	if gr.Error != "" {
		t.Fatalf("get goal error: %s", gr.Error)
	}
	return gr.Goal
}

func appendWorkerAssistantMsg(env workerEnv, snap workerSnapshot, msg provider.Message) {
	msg.ID = provider.NewMessageID()
	msg.TurnIndex = snap.turnIndex
	raw, _ := json.Marshal(msg)
	env.inbox <- Envelope{
		SessionID: env.actorID,
		Epoch:     snap.epoch,
		Payload:   walAppendMsg{gen: snap.gen, ev: walEvent{Type: walTypeMsg, Msg: raw}},
	}
}

func appendWorkerUserMsg(env workerEnv, snap workerSnapshot, text string, meta map[string]string) {
	msg := provider.Message{
		ID:        provider.NewMessageID(),
		Role:      provider.RoleUser,
		Content:   []provider.Content{provider.TextBlock{Text: text}},
		TurnIndex: snap.turnIndex,
		Meta:      meta,
	}
	raw, _ := json.Marshal(msg)
	env.inbox <- Envelope{
		SessionID: env.actorID,
		Epoch:     snap.epoch,
		Payload:   walAppendMsg{gen: snap.gen, ev: walEvent{Type: walTypeMsg, Msg: raw}},
	}
}

// ---- 1. Goal Distiller: Direct Definition & 3-Step Self-Correction (auto tool_choice) ----

func TestGoalDistillerDirectAndSelfCorrection(t *testing.T) {
	t.Parallel()

	var seenRequests []provider.Request
	var reqMu sync.Mutex

	sp := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			// Attempt 1: model responds with plain text instead of calling a tool -> self-corrects!
			func(req provider.Request) ([]provider.Event, error) {
				reqMu.Lock()
				seenRequests = append(seenRequests, req)
				reqMu.Unlock()
				return goalTextEvents("Sure, I understand your goal."), nil
			},
			// Attempt 2: model calls set_goal_definition with empty criteria -> self-corrects!
			func(req provider.Request) ([]provider.Event, error) {
				reqMu.Lock()
				seenRequests = append(seenRequests, req)
				reqMu.Unlock()
				return goalToolCallEvents("call_1", setGoalDefinitionToolName, map[string]any{
					"objective":           "Ship user authentication",
					"completion_criteria": []string{},
				}), nil
			},
			// Attempt 3: valid structured set_goal_definition call -> succeeds!
			func(req provider.Request) ([]provider.Event, error) {
				reqMu.Lock()
				seenRequests = append(seenRequests, req)
				reqMu.Unlock()
				return goalToolCallEvents("call_2", setGoalDefinitionToolName, map[string]any{
					"objective": "Implement JWT login and refresh endpoints with unit tests",
					"completion_criteria": []string{
						"POST /login and POST /refresh implemented",
						"Unit tests pass with go test ./...",
					},
					"notes": "Keep dependencies minimal",
				}), nil
			},
		},
	}

	model := provider.Model{ID: "claude-sonnet-4-6", Reasoning: true, ContextWindow: 200000, MaxOutput: 8192}
	res := distillGoal(context.Background(), sp, model, model.ID, "sess_distill_test", goalDistillInput{
		RawPrompt:          "Build JWT auth with login/refresh endpoints and unit tests",
		AllowClarification: true,
	})

	if res.Fallback {
		t.Fatalf("expected non-fallback distilled definition, got fallback")
	}
	if res.Clarification != nil {
		t.Fatalf("expected Definition, got Clarification")
	}
	if res.Definition == nil {
		t.Fatalf("expected non-nil Definition")
	}
	if !strings.Contains(res.Definition.Objective, "JWT") {
		t.Fatalf("unexpected objective: %q", res.Definition.Objective)
	}
	if len(res.Definition.CompletionCriteria) != 2 {
		t.Fatalf("expected 2 completion criteria, got %d", len(res.Definition.CompletionCriteria))
	}

	reqMu.Lock()
	defer reqMu.Unlock()
	if len(seenRequests) != 3 {
		t.Fatalf("expected 3 self-correction requests, got %d", len(seenRequests))
	}
	for i, req := range seenRequests {
		if req.Reasoning != "low" {
			t.Errorf("attempt %d: expected Reasoning='low', got %q", i+1, req.Reasoning)
		}
		if len(req.Tools) != 2 {
			t.Errorf("attempt %d: expected 2 tools (set_goal_definition + ask_goal_clarification), got %d", i+1, len(req.Tools))
		}
		// Verify default auto tool_choice (provider.Request has no forced tool_choice field).
		if !req.NoCache {
			t.Errorf("attempt %d: expected NoCache=true on utility distiller call", i+1)
		}
	}
}

// ---- 2. Goal Distiller Clarification Popup -> Answer -> Activation & Cancel ----

func TestGoalDistillerClarificationPopupEndToEnd(t *testing.T) {
	t.Parallel()

	var (
		distillCalls   atomic.Int32
		pass2Tools     []string
		pass2HasAnswer atomic.Bool
		startedPrompt  atomic.Value
		startedInitRem atomic.Value
		mu             sync.Mutex
	)

	distillProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			// Pass 1: ambiguous prompt -> ask_goal_clarification
			func(req provider.Request) ([]provider.Event, error) {
				distillCalls.Add(1)
				return goalToolCallEvents("clar_1", askGoalClarificationToolName, map[string]any{
					"questions": []map[string]any{
						{
							"header":   "Auth Method",
							"question": "Which authentication mechanism should be implemented?",
							"options":  []string{"JWT bearer tokens", "Session cookies"},
						},
					},
				}), nil
			},
			// Pass 2: after user answers popup -> must ONLY expose set_goal_definition (no 2nd popup!)
			func(req provider.Request) ([]provider.Event, error) {
				distillCalls.Add(1)
				mu.Lock()
				for _, tl := range req.Tools {
					pass2Tools = append(pass2Tools, tl.Name)
				}
				mu.Unlock()
				for _, m := range req.Messages {
					for _, c := range m.Content {
						if tb, ok := c.(provider.TextBlock); ok && strings.Contains(tb.Text, "Session cookies") {
							pass2HasAnswer.Store(true)
						}
					}
				}
				return goalToolCallEvents("def_1", setGoalDefinitionToolName, map[string]any{
					"objective": "Implement session-cookie authentication with full test coverage",
					"completion_criteria": []string{
						"Cookie login/logout handlers implemented",
						"Tests pass",
					},
				}), nil
			},
		},
	}

	// Judge approves immediately when turn finishes.
	judgeProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				return goalToolCallEvents("v1", submitGoalVerdictToolName, map[string]any{
					"verdict": "complete",
					"reason":  "All criteria met.",
				}), nil
			},
		},
	}

	h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		startedPrompt.Store(snap.prompt)
		startedInitRem.Store(snap.goalInitReminder)
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		appendWorkerAssistantMsg(env, snap, provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "Implemented cookie auth and tests pass."}},
		})
		finishWorkerMsg(env, snap, "", "")
	})
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		if distillCalls.Load() < 2 {
			return distillProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
		}
		return judgeProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	sid := "sess_goal_clarify"
	createGoalTestSession(t, h, sid, false)

	// Activate via /goal slash command through wsServer.onPrompt!
	h.server.onPrompt(sid, "/goal add auth to the app", nil, "", false, nil, "", "req_goal_1")

	// Wait for exact standard question_request popup event.
	qEv := h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "question_request" && ev["sessionId"] == sid
	})
	qID, _ := qEv["questionId"].(string)
	if qID == "" {
		t.Fatalf("expected non-empty questionId on question_request: %#v", qEv)
	}

	// Verify session goal is in clarifying phase while popup is open.
	g := readActorGoal(t, h.sup, sid)
	if g == nil || g.Phase != core.GoalPhaseClarifying {
		t.Fatalf("expected phase=clarifying during popup, got %+v", g)
	}

	// User submits answer via standard questionResponseMsg!
	res := h.sup.route(sid, false)
	res.Inbox <- Envelope{
		SessionID: sid,
		Payload: questionResponseMsg{
			ID:      qID,
			Answers: [][]string{{"Session cookies"}},
		},
	}

	// Wait for goal to activate, run main turn, and complete via Judge.
	h.waitFor(5*time.Second, "goal completion after clarification", func() bool {
		cur := readActorGoal(t, h.sup, sid)
		return cur != nil && cur.Phase == core.GoalPhaseComplete
	})

	mu.Lock()
	gotPass2Tools := append([]string(nil), pass2Tools...)
	mu.Unlock()
	if len(gotPass2Tools) != 1 || gotPass2Tools[0] != setGoalDefinitionToolName {
		t.Fatalf("pass-2 distiller must ONLY expose set_goal_definition, got %v", gotPass2Tools)
	}
	if !pass2HasAnswer.Load() {
		t.Fatalf("pass-2 distiller prompt did not include user's clarification answer")
	}
	if p, _ := startedPrompt.Load().(string); p != "add auth to the app" {
		t.Fatalf("expected original raw user prompt delivered to turn, got %q", p)
	}
	if rem, _ := startedInitRem.Load().(string); !strings.Contains(rem, "[Goal Mode Active]") || !strings.Contains(rem, "Session cookies") {
		t.Fatalf("expected goalInitReminder with distilled objective and user clarification, got %q", rem)
	}
}

// ---- 3. Live /goal Edit Mid-Turn Steers <goal-updated> Without Restart ----

func TestGoalLiveEditMidTurnSteersGoalUpdated(t *testing.T) {
	t.Parallel()

	turnEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var steeredText atomic.Value
	var steeredTime atomic.Value

	distillProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			// Initial goal distillation
			func(req provider.Request) ([]provider.Event, error) {
				return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
					"objective":           "Build REST API",
					"completion_criteria": []string{"API endpoints work"},
				}), nil
			},
			// Mid-turn live edit distillation (must carry prior_goal and disallow clarification!)
			func(req provider.Request) ([]provider.Event, error) {
				if len(req.Tools) != 1 || req.Tools[0].Name != setGoalDefinitionToolName {
					return nil, fmt.Errorf("mid-turn live edit must disallow clarification; got tools=%v", req.Tools)
				}
				return goalToolCallEvents("d2", setGoalDefinitionToolName, map[string]any{
					"objective":           "Build REST API with rate limiting",
					"completion_criteria": []string{"API endpoints work", "Rate limiting enforced"},
				}), nil
			},
		},
	}

	var distillCount atomic.Int32
	judgeProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				return goalToolCallEvents("j1", submitGoalVerdictToolName, map[string]any{
					"verdict": "complete",
					"reason":  "Updated criteria complete.",
				}), nil
			},
		},
	}

	h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		close(turnEntered)
		<-releaseRefresh

		// Trigger workerRefreshMsg (step boundary) to receive steered <goal-updated>!
		reply := make(chan any, 1)
		env.inbox <- Envelope{
			SessionID: env.actorID,
			Epoch:     snap.epoch,
			Payload:   workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: reply},
		}
		rr := (<-reply).(workerRefreshResult)
		var joined []string
		for _, m := range rr.context {
			if m.Meta["goal_delivery"] != "" {
				steeredTime.Store(m.Time)
			}
			for _, c := range m.Content {
				if tb, ok := c.(provider.TextBlock); ok {
					joined = append(joined, tb.Text)
				}
			}
		}
		steeredText.Store(strings.Join(joined, "\n"))
		appendWorkerAssistantMsg(env, snap, provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "Done with API and rate limiting."}},
		})
		finishWorkerMsg(env, snap, "", "")
	})
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		if distillCount.Add(1) <= 2 {
			return distillProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
		}
		return judgeProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	sid := "sess_goal_live_edit"
	createGoalTestSession(t, h, sid, false)

	// Activate initial goal.
	h.server.onPrompt(sid, "/goal Build REST API", nil, "", false, nil, "", "req_init")
	select {
	case <-turnEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for initial goal turn to enter")
	}

	// Issue live edit mid-turn with a new duration + scope using unified `/goal`!
	h.server.onPrompt(sid, "/goal 2h also add rate limiting", nil, "", false, nil, "", "req_edit")

	// Wait for GoalState to reflect the live edit.
	h.waitFor(5*time.Second, "live edit objective update", func() bool {
		g := readActorGoal(t, h.sup, sid)
		return g != nil && strings.Contains(g.Objective, "rate limiting") && g.HasDeadline()
	})

	// Release the running turn's step refresh so it receives <goal-updated>.
	close(releaseRefresh)

	h.waitFor(5*time.Second, "goal completion after live edit", func() bool {
		g := readActorGoal(t, h.sup, sid)
		return g != nil && g.Phase == core.GoalPhaseComplete
	})

	steered, _ := steeredText.Load().(string)
	if !strings.Contains(steered, "<goal-updated>") || !strings.Contains(steered, "rate limiting") {
		t.Fatalf("expected mid-turn steered <goal-updated> notice, got %q", steered)
	}
	ts, _ := steeredTime.Load().(time.Time)
	if ts.IsZero() {
		t.Fatalf("expected non-zero Time on deferred mid-turn goal message")
	}
	disk, err := newDiskStore(h.dataDir).loadSession(sid)
	if err != nil {
		t.Fatalf("loadSession(%s): %v", sid, err)
	}
	foundPersistedGoal := false
	for _, m := range disk.Messages {
		if m.Meta["goal_delivery"] == "updated" {
			foundPersistedGoal = true
			if m.Time.IsZero() {
				t.Fatalf("persisted deferred mid-turn goal message has zero Time: %+v", m)
			}
		}
	}
	if !foundPersistedGoal {
		t.Fatalf("expected persisted deferred mid-turn goal message in transcript")
	}
}

// ---- 4. Conditional `goal` Tool Visibility & Authority Guards ----

func TestGoalToolVisibilityAndAuthorityGuards(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)

	workDir := t.TempDir()
	makeBridge := func(kind string, goalActive bool) *turnBridge {
		w := &turnBridge{
			sessionCWD: workDir,
			snap: workerSnapshot{
				sessionKind: kind,
				goalActive:  goalActive,
				options:     SessionOptions{Mode: "agentic", Access: "auto"},
				skills:      map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			},
			reg: core.NewRegistry(
				&tools.ReadTool{CWD: workDir},
				&tools.GoalTool{},
			),
		}
		if err := w.resolveSkillPolicy(); err != nil {
			t.Fatalf("resolveSkillPolicy: %v", err)
		}
		return w
	}

	// 1. Root session WITHOUT active goal -> goal tool MUST be hidden.
	rootInactive := makeBridge("", false).effectiveRegistry()
	if _, ok := rootInactive["goal"]; ok {
		t.Fatalf("goal tool must NOT be visible on root session without active goal")
	}

	// 2. Root session WITH active goal -> goal tool MUST be visible.
	rootActive := makeBridge("", true).effectiveRegistry()
	if _, ok := rootActive["goal"]; !ok {
		t.Fatalf("goal tool MUST be visible on root session with active goal")
	}

	// 3. Subagent -> goal tool MUST be hidden even if goalActive were somehow true.
	subReg := makeBridge(SessionKindSubagent, true).effectiveRegistry()
	if _, ok := subReg["goal"]; ok {
		t.Fatalf("goal tool must NEVER be visible to subagents")
	}

	// 4. Swarm worker -> goal tool MUST be hidden even if goalActive were somehow true.
	workerReg := makeBridge(SessionKindSwarmWorker, true).effectiveRegistry()
	if _, ok := workerReg["goal"]; ok {
		t.Fatalf("goal tool must NEVER be visible to swarm workers")
	}

	// 5. Actor-level tool ops: get, progress, complete, anti-early-block, and paused-by-human rejection.
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	sid := "sess_goal_tool_ops"
	nowMs := time.Now().UnixMilli()
	rec := createGoalTestSession(t, h, sid, false)
	rec.Goal = &core.GoalState{
		ID:                 "goal_ops",
		Revision:           1,
		Phase:              core.GoalPhaseActive,
		Objective:          "Deliver module X",
		CompletionCriteria: []string{"Module X passes tests"},
		DeadlineAt:         nowMs + int64(time.Hour/time.Millisecond),
		TotalDurationMs:    int64(time.Hour / time.Millisecond),
		MaxJudgeRounds:     40,
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		t.Fatalf("write goal meta: %v", err)
	}
	route := h.sup.route(sid, false)
	if route.Error != "" {
		t.Fatalf("route: %s", route.Error)
	}
	callGoalTool := func(req tools.GoalToolRequest) goalToolRes {
		reply := make(chan any, 1)
		route.Inbox <- Envelope{SessionID: sid, Payload: goalToolReqMsg{req: req, Reply: reply}}
		return (<-reply).(goalToolRes)
	}

	// get
	rGet := callGoalTool(tools.GoalToolRequest{Op: "get"})
	if rGet.err != "" || !strings.Contains(rGet.resp.Text, "Deliver module X") {
		t.Fatalf("unexpected goal get response: %+v", rGet)
	}

	// progress
	rProg := callGoalTool(tools.GoalToolRequest{Op: "progress", Note: "Implemented parser"})
	if rProg.err != "" {
		t.Fatalf("goal progress failed: %s", rProg.err)
	}
	if g := readActorGoal(t, h.sup, sid); len(g.ProgressNotes) != 1 || g.ProgressNotes[0] != "Implemented parser" {
		t.Fatalf("progress note not persisted: %+v", g)
	}

	// anti-early-block guard: 1st attempt with needs_human=false rejected; 2nd accepted!
	rBlk1 := callGoalTool(tools.GoalToolRequest{Op: "blocked", Reason: "Test flaked once", NeedsHuman: false})
	if rBlk1.err != "" || !rBlk1.resp.IsError {
		t.Fatalf("expected 1st early block without needs_human to be mechanically rejected, got %+v", rBlk1)
	}
	rBlk2 := callGoalTool(tools.GoalToolRequest{Op: "blocked", Reason: "Tried 2 alternatives, external API 503", NeedsHuman: false})
	if rBlk2.err != "" || rBlk2.resp.IsError {
		t.Fatalf("expected 2nd consecutive block attempt to be recorded for Judge confirmation, got %+v", rBlk2)
	}

	// complete records assertion without bypassing Judge!
	rComp := callGoalTool(tools.GoalToolRequest{Op: "complete", Summary: "All unit tests pass"})
	if rComp.err != "" {
		t.Fatalf("goal complete failed: %s", rComp.err)
	}
	if g := readActorGoal(t, h.sup, sid); g.Phase != core.GoalPhaseActive || !g.AgentClaimedComplete {
		t.Fatalf("goal complete must stay active for Judge verification, got %+v", g)
	}

	// Human pauses goal -> model tool calls MUST be strictly rejected!
	sendGoalCmdSync(t, h.sup, sid, goalCmdMsg{Op: "pause"})
	rAfterPause := callGoalTool(tools.GoalToolRequest{Op: "progress", Note: "trying to bypass pause"})
	if rAfterPause.err == "" || !strings.Contains(strings.ToLower(rAfterPause.err), "paused") {
		t.Fatalf("expected human-paused goal to reject model tool mutation, got %+v", rAfterPause)
	}
}

// ---- 5. Goal Judge: Premature Stop -> Continue -> Rebuttal + Read-Only Spot-Check -> Complete ----

func TestGoalJudgePrematureStopRebuttalSpotCheckAndCompletion(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	// Create a real file in the workspace for the Judge to spot-check read-only!
	featureFile := filepath.Join(workDir, "feature.go")
	if err := os.WriteFile(featureFile, []byte("package demo\n\nfunc Feature() string { return \"verified-ok\" }\n"), 0o600); err != nil {
		t.Fatalf("write feature.go: %v", err)
	}

	var (
		judgeReqs       []provider.Request
		judgeMu         sync.Mutex
		sawRound1Memory atomic.Bool
		sawReadResult   atomic.Bool
		mainTurnNum     atomic.Int32
	)

	distillProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			func(req provider.Request) ([]provider.Event, error) {
				return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
					"objective":           "Implement Feature() in feature.go returning verified-ok",
					"completion_criteria": []string{"feature.go defines Feature() returning verified-ok"},
				}), nil
			},
		},
	}

	judgeProvider := &scriptedProvider{
		steps: []func(req provider.Request) ([]provider.Event, error){
			// Judge Round 1 (Step 1 fast path): agent stopped prematurely -> submit "continue" immediately!
			func(req provider.Request) ([]provider.Event, error) {
				judgeMu.Lock()
				judgeReqs = append(judgeReqs, req)
				judgeMu.Unlock()
				return goalToolCallEvents("jv1", submitGoalVerdictToolName, map[string]any{
					"verdict":       "continue",
					"reason":        "Agent openly stated feature.go is not verified yet.",
					"feedback":      "Verify feature.go implements Feature() returning verified-ok.",
					"missing_items": []string{"feature.go implementation verified"},
				}), nil
			},
			// Judge Round 2, Step 1: receives full Round 1 JudgeHistory + main agent's rebuttal -> calls read-only `read` tool!
			func(req provider.Request) ([]provider.Event, error) {
				judgeMu.Lock()
				judgeReqs = append(judgeReqs, req)
				judgeMu.Unlock()
				for _, m := range req.Messages {
					for _, c := range m.Content {
						if tb, ok := c.(provider.TextBlock); ok {
							if strings.Contains(tb.Text, "Prior Judge Rounds") && strings.Contains(tb.Text, "feature.go implementation verified") {
								sawRound1Memory.Store(true)
							}
						}
					}
				}
				return goalToolCallEvents("jr1", "read", map[string]any{"path": "feature.go"}), nil
			},
			// Judge Round 2, Step 2: sees real file contents from read-only spot-check -> submits "complete"!
			func(req provider.Request) ([]provider.Event, error) {
				judgeMu.Lock()
				judgeReqs = append(judgeReqs, req)
				judgeMu.Unlock()
				for _, m := range req.Messages {
					for _, c := range m.Content {
						if tr, ok := c.(provider.ToolResultBlock); ok {
							for _, ic := range tr.Content {
								if tb, ok := ic.(provider.TextBlock); ok && strings.Contains(tb.Text, "verified-ok") {
									sawReadResult.Store(true)
								}
							}
						}
					}
				}
				return goalToolCallEvents("jv2", submitGoalVerdictToolName, map[string]any{
					"verdict":       "complete",
					"reason":        "Spot-checked feature.go and confirmed Feature() returns verified-ok.",
					"checked_files": []string{"feature.go"},
				}), nil
			},
		},
	}

	var providerCalls atomic.Int32
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		n := mainTurnNum.Add(1)
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		if n == 1 {
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "I planned the work; next I will check feature.go."}},
			})
		} else {
			if !strings.Contains(snap.prompt, "<goal-judge-feedback") {
				t.Errorf("turn 2 expected <goal-judge-feedback>, got %q", snap.prompt)
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Rebuttal: feature.go is already implemented and returns verified-ok."}},
			})
		}
		finishWorkerMsg(env, snap, "", "")
	})
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		if providerCalls.Add(1) == 1 {
			return distillProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
		}
		return judgeProvider, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	sid := "sess_goal_judge_rebuttal"
	createGoalTestSession(t, h, sid, false)

	h.server.onPrompt(sid, "/goal implement Feature() in feature.go", nil, "", false, nil, "", "req_j1")

	h.waitFor(8*time.Second, "goal completion after Judge spot-check", func() bool {
		g := readActorGoal(t, h.sup, sid)
		return g != nil && g.Phase == core.GoalPhaseComplete
	})

	g := readActorGoal(t, h.sup, sid)
	if g.JudgeRounds != 2 || len(g.JudgeHistory) != 2 {
		t.Fatalf("expected 2 Judge rounds in history, got rounds=%d history=%d", g.JudgeRounds, len(g.JudgeHistory))
	}
	if !sawRound1Memory.Load() {
		t.Fatalf("Judge Round 2 did not receive Round 1 cross-round memory")
	}
	if !sawReadResult.Load() {
		t.Fatalf("Judge Round 2 did not receive real read-only spot-check result from feature.go")
	}
	if len(g.JudgeHistory[1].CheckedFiles) == 0 || g.JudgeHistory[1].CheckedFiles[0] != "feature.go" {
		t.Fatalf("expected CheckedFiles to record feature.go, got %v", g.JudgeHistory[1].CheckedFiles)
	}

	// Verify Judge reasoning=medium and strictly read-only toolset (no write/edit/bash).
	judgeMu.Lock()
	defer judgeMu.Unlock()
	if len(judgeReqs) != 3 {
		t.Fatalf("expected 3 Judge LLM calls (round1 + round2 read + round2 verdict), got %d", len(judgeReqs))
	}
	for i, req := range judgeReqs {
		if req.Reasoning != "medium" {
			t.Errorf("judge req %d: expected Reasoning='medium', got %q", i, req.Reasoning)
		}
		for _, tl := range req.Tools {
			switch tl.Name {
			case "read", "glob", "search", "inspect", submitGoalVerdictToolName:
			default:
				t.Errorf("judge req %d exposed non-read-only tool %q", i, tl.Name)
			}
		}
	}
}

// ---- 6. Progress-Aware Stall Breaker (Real Progress Continues vs 3 Zero-Progress Ping-Pong -> Blocked) ----

func TestGoalJudgeProgressAwareStallBreaker(t *testing.T) {
	t.Parallel()

	t.Run("slow_real_progress_keeps_going_past_3_rounds", func(t *testing.T) {
		t.Parallel()
		var turnNum atomic.Int32
		var provCalls atomic.Int32

		distillProv := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
						"objective":           "Edit 4 files cleanly",
						"completion_criteria": []string{"a.go, b.go, c.go, d.go updated"},
					}), nil
				},
			},
		}
		judgeProv := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v1", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Need b,c,d", "missing_items": []string{"b.go", "c.go", "d.go"}}), nil
				},
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v2", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Need c,d", "missing_items": []string{"c.go", "d.go"}}), nil
				},
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v3", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Need d", "missing_items": []string{"d.go"}}), nil
				},
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v4", submitGoalVerdictToolName, map[string]any{"verdict": "complete", "reason": "All 4 files edited"}), nil
				},
			},
		}

		h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			n := turnNum.Add(1)
			appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
			fname := fmt.Sprintf("%c.go", 'a'+n-1)
			rawArgs, _ := json.Marshal(map[string]any{"path": fname, "content": fmt.Sprintf("package p // %d", n)})
			callID := fmt.Sprintf("w_%d", n)
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: callID, Name: "write", Arguments: rawArgs},
				},
			})
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleTool,
				Content: []provider.Content{provider.ToolResultBlock{CallID: callID, Content: []provider.Content{provider.TextBlock{Text: "ok"}}}},
			})
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Updated " + fname}},
			})
			finishWorkerMsg(env, snap, "", "")
		})
		h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
			if provCalls.Add(1) == 1 {
				return distillProv, provider.Model{ID: modelID, Reasoning: true}, modelID
			}
			return judgeProv, provider.Model{ID: modelID, Reasoning: true}, modelID
		})

		sid := "sess_goal_slow_progress"
		createGoalTestSession(t, h, sid, false)
		h.server.onPrompt(sid, "/goal update 4 files", nil, "", false, nil, "", "req_sp")

		h.waitFor(8*time.Second, "completion across 4 slow-progress rounds", func() bool {
			g := readActorGoal(t, h.sup, sid)
			return g != nil && g.Phase == core.GoalPhaseComplete
		})
		g := readActorGoal(t, h.sup, sid)
		if g.JudgeRounds != 4 || g.StallRounds != 0 {
			t.Fatalf("expected 4 rounds with stall=0, got rounds=%d stall=%d", g.JudgeRounds, g.StallRounds)
		}
	})

	t.Run("three_zero_progress_ping_pong_rounds_stop_as_blocked", func(t *testing.T) {
		t.Parallel()
		var provCalls atomic.Int32

		distillProv := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
						"objective":           "Fix bug X",
						"completion_criteria": []string{"Tests pass"},
					}), nil
				},
			},
		}
		judgeProv := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v1", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Tests still missing", "missing_items": []string{"tests"}}), nil
				},
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v2", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Tests still missing", "missing_items": []string{"tests"}}), nil
				},
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("v3", submitGoalVerdictToolName, map[string]any{"verdict": "continue", "reason": "Tests still missing", "missing_items": []string{"tests"}}), nil
				},
			},
		}

		h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
			// Zero tool calls / zero edits every round (pure ping-pong)!
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "I think it is fine without edits."}},
			})
			finishWorkerMsg(env, snap, "", "")
		})
		h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
			if provCalls.Add(1) == 1 {
				return distillProv, provider.Model{ID: modelID, Reasoning: true}, modelID
			}
			return judgeProv, provider.Model{ID: modelID, Reasoning: true}, modelID
		})

		sid := "sess_goal_stall_break"
		createGoalTestSession(t, h, sid, false)
		h.server.onPrompt(sid, "/goal fix bug X", nil, "", false, nil, "", "req_sb")

		h.waitFor(8*time.Second, "stall breaker transitions to blocked", func() bool {
			g := readActorGoal(t, h.sup, sid)
			return g != nil && g.Phase == core.GoalPhaseBlocked
		})
		g := readActorGoal(t, h.sup, sid)
		if g.JudgeRounds != 3 || g.StallRounds != 3 {
			t.Fatalf("expected 3 rounds and 3 stall rounds before blocked, got rounds=%d stall=%d", g.JudgeRounds, g.StallRounds)
		}
	})
}

// ---- 7. Swarm Integration: Parking Skips Judge + Urgent Wake + Deadline Preserves Worktrees -> time_limited ----

func initGoalGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return dir
}

func TestGoalSwarmParkingAndDeadlineExpirationPreservesWorktrees(t *testing.T) {
	t.Parallel()

	repoDir := initGoalGitRepo(t)

	var (
		clockMu         sync.Mutex
		nowTime         = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		judgeCalled     atomic.Int32
		workerStarted   = make(chan string, 1)
		workerCanceled  = make(chan struct{}, 1)
		workerSavedFile atomic.Value
		urgentWakeSeen  = make(chan string, 2)
		wrapUpTurnSeen  = make(chan workerSnapshot, 1)
		coordTurns      atomic.Int32
		coordSid        = "sess_goal_swarm_coord"
	)

	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		nowTime = ts
		clockMu.Unlock()
	}

	var h *swarmTestHarness
	h = newSwarmTestHarness(t, repoDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			// Worker creates a file in its isolated share worktree and stays busy until cancelled!
			workFile := filepath.Join(snap.cwd, "worker_output.txt")
			_ = os.WriteFile(workFile, []byte("precious worktree output\n"), 0o600)
			workerSavedFile.Store(workFile)
			select {
			case workerStarted <- snap.cwd:
			default:
			}
			<-ctx.Done()
			select {
			case workerCanceled <- struct{}{}:
			default:
			}
			env.inbox <- Envelope{
				Payload: workerFinishedMsg{gen: snap.gen, cancelled: true},
				Epoch:   snap.epoch,
			}
			return
		}

		// Root Coordinator turn behavior
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		if snap.goalWrapUp {
			select {
			case wrapUpTurnSeen <- snap:
			default:
			}
			// Verify finishBlockWarning returns "" during wrap-up even with open todos!
			tb := &turnBridge{
				snap:  snap,
				todos: []tools.TodoItem{{ID: "t1", Text: "unfinished item", Status: "pending"}},
			}
			if warn := tb.finishBlockWarning(); warn != "" {
				t.Errorf("finishBlockWarning must not block mandatory deadline wrap-up; got %q", warn)
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Deadline expired: worker_output.txt preserved in worker worktree; remaining integration pending."}},
			})
			finishWorkerMsg(env, snap, "", "")
			return
		}

		if snap.promptMeta["goal_delivery"] == "milestone" {
			select {
			case urgentWakeSeen <- snap.prompt:
			default:
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Acknowledged urgent deadline reminder; steering workers."}},
			})
			finishWorkerMsg(env, snap, "", "")
			return
		}

		if coordTurns.Add(1) == 1 {
			// Kickoff turn: spawn a real `share` worktree Swarm worker, then end turn to park!
			if _, err := h.swarms.SwarmAction(ctx, coordSid, 1, tools.SwarmToolRequest{
				Action:    "add",
				Name:      "builder",
				Brief:     "Build worker_output.txt in isolated share worktree",
				Workspace: "share",
			}); err != nil {
				t.Errorf("swarm add builder failed: %v", err)
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Dispatched @builder; parking until completion."}},
			})
			finishWorkerMsg(env, snap, "", "")
			return
		}
		finishWorkerMsg(env, snap, "", "")
	})

	h.sup.setTestGoalClock(getNow)
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		return &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					// Check whether this is distiller or judge by tool name.
					for _, tl := range req.Tools {
						if tl.Name == setGoalDefinitionToolName {
							return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
								"objective":           "Ship feature via Swarm within 1h",
								"completion_criteria": []string{"Worker builds and integrates feature"},
							}), nil
						}
					}
					judgeCalled.Add(1)
					return goalToolCallEvents("j1", submitGoalVerdictToolName, map[string]any{
						"verdict": "continue",
						"reason":  "unexpected judge call",
					}), nil
				},
			},
		}, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	createGoalTestSession(t, h, coordSid, true)
	h.server.onPrompt(coordSid, "/goal 1h coordinate swarm build", nil, "", false, nil, "", "req_sw")

	// Wait for builder worker to start in its isolated share worktree!
	var workerWorktree string
	select {
	case workerWorktree = <-workerStarted:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for swarm worker to start")
	}
	if workerWorktree == "" || workerWorktree == repoDir {
		t.Fatalf("expected isolated share worktree path distinct from repoDir, got %q", workerWorktree)
	}

	// Wait for Coordinator to finish kickoff turn & park cleanly.
	h.waitFor(5*time.Second, "coordinator parked idle", func() bool {
		rep := h.sup.ping(coordSid)
		return rep != nil && rep.State == stateIdle
	})

	// CRITICAL CHECK 1: Coordinator kickoff with working Swarm worker MUST NOT invoke Judge!
	time.Sleep(100 * time.Millisecond)
	if judgeCalled.Load() != 0 {
		t.Fatalf("Goal Judge must NOT run while Swarm worker is actively working; calls=%d", judgeCalled.Load())
	}

	// CRITICAL CHECK 2: Early milestone (50% = 30m elapsed) while Swarm Coordinator is parked
	// MUST queue passively (zero wasted wakeup!).
	setNow(nowTime.Add(30*time.Minute + time.Second))
	route := h.sup.route(coordSid, false)
	earlyFired := make(chan struct{})
	route.Inbox <- Envelope{
		SessionID: coordSid,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.onGoalTimerFire(goalTimerFireMsg{timerGen: a.goalTimerGen})
			close(earlyFired)
		}},
	}
	<-earlyFired
	select {
	case msg := <-urgentWakeSeen:
		t.Fatalf("early 50%% milestone should queue passively while Coordinator parked, not wake: %q", msg)
	case <-time.After(120 * time.Millisecond):
	}

	// CRITICAL CHECK 3: Urgent milestone (15% = 51m elapsed) MUST actively wake parked Coordinator
	// AND carry the earlier queued 50% reminder along with it!
	setNow(time.Date(2026, 12, 19, 12, 51, 1, 0, time.UTC))
	route.Inbox <- Envelope{
		SessionID: coordSid,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.onGoalTimerFire(goalTimerFireMsg{timerGen: a.goalTimerGen})
		}},
	}
	select {
	case msg := <-urgentWakeSeen:
		if !strings.Contains(msg, "15%") || !strings.Contains(msg, "50%") {
			t.Fatalf("expected urgent wake to contain both 15%% and queued 50%% reminders, got %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for urgent 15%% milestone to wake parked Coordinator")
	}
	h.waitFor(5*time.Second, "coordinator idle after urgent wake", func() bool {
		rep := h.sup.ping(coordSid)
		return rep != nil && rep.State == stateIdle
	})

	// CRITICAL CHECK 4: Hard deadline expiration (60m+ elapsed):
	// - Cancels active Swarm worker WITHOUT deleting its share worktree!
	// - Forces Coordinator wrap-up turn -> transitions to Phase == "time_limited"!
	// - NEVER invokes Goal Judge!
	setNow(time.Date(2026, 12, 19, 13, 0, 1, 0, time.UTC))
	route.Inbox <- Envelope{
		SessionID: coordSid,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.onGoalTimerFire(goalTimerFireMsg{timerGen: a.goalTimerGen})
		}},
	}

	select {
	case <-workerCanceled:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected active Swarm worker to be cancelled on deadline expiration")
	}

	select {
	case wrapSnap := <-wrapUpTurnSeen:
		if !wrapSnap.goalWrapUp || !strings.Contains(wrapSnap.prompt, "DEADLINE EXPIRED") {
			t.Fatalf("expected forced wrap-up directive, got %+v", wrapSnap.prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for forced Coordinator wrap-up turn")
	}

	h.waitFor(5*time.Second, "goal phase transitions to time_limited", func() bool {
		g := readActorGoal(t, h.sup, coordSid)
		return g != nil && g.Phase == core.GoalPhaseTimeLimited
	})

	// Verify worktree file is 100% preserved on disk!
	savedFile, _ := workerSavedFile.Load().(string)
	data, err := os.ReadFile(savedFile)
	if err != nil || !strings.Contains(string(data), "precious worktree output") {
		t.Fatalf("worker worktree file MUST be preserved on deadline expiration: err=%v data=%q", err, string(data))
	}
	if judgeCalled.Load() != 0 {
		t.Fatalf("Goal Judge must NEVER run on deadline expiration or active Swarm parking; calls=%d", judgeCalled.Load())
	}
}

// ---- 8. Crash Auto-Recovery vs Human Pause Priority ----

func TestGoalCrashAutoRecoveryVsHumanPausePriority(t *testing.T) {
	t.Parallel()

	t.Run("active_non_paused_goal_auto_recovers_on_boot", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		workDir := t.TempDir()
		nowMs := time.Now().UnixMilli()

		rec := &SessionRecord{
			ID:        "sess_goal_crash_recover",
			CWD:       workDir,
			Title:     "Crash Recovery Goal",
			Model:     "claude-sonnet-4-6",
			Status:    "idle",
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
			Options:   SessionOptions{Mode: "agentic", Effort: "medium", Access: "auto"},
			Skills:    map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			Goal: &core.GoalState{
				ID:                 "goal_recover_1",
				Revision:           2,
				Phase:              core.GoalPhaseActive,
				PausedByHuman:      false,
				Objective:          "Finish migration cleanly",
				CompletionCriteria: []string{"All rows migrated"},
				DeadlineAt:         nowMs + int64(time.Hour/time.Millisecond),
				TotalDurationMs:    int64(time.Hour / time.Millisecond),
				MaxJudgeRounds:     40,
			},
		}
		if err := newDiskStore(dataDir).saveSessionSync(rec); err != nil {
			t.Fatalf("seed crashed session: %v", err)
		}

		recoveredTurn := make(chan workerSnapshot, 1)
		_ = newGoalBootHarnessAt(t, dataDir, workDir, func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
			return &scriptedProvider{
				steps: []func(req provider.Request) ([]provider.Event, error){
					func(req provider.Request) ([]provider.Event, error) {
						return goalToolCallEvents("j1", submitGoalVerdictToolName, map[string]any{
							"verdict": "complete",
							"reason":  "Recovered and completed.",
						}), nil
					},
				},
			}, provider.Model{ID: modelID, Reasoning: true}, modelID
		}, nil, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			select {
			case recoveredTurn <- snap:
			default:
			}
			appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Resumed and completed migration."}},
			})
			finishWorkerMsg(env, snap, "", "")
		})

		select {
		case snap := <-recoveredTurn:
			if snap.promptMeta["goal_delivery"] != "boot_recover" {
				t.Fatalf("expected goal_delivery=boot_recover, got %v", snap.promptMeta)
			}
			if !strings.Contains(snap.prompt, "Finish migration cleanly") {
				t.Fatalf("expected recovered objective in boot_recover prompt, got %q", snap.prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for active non-paused Goal to auto-recover on boot")
		}
	})

	t.Run("expired_offline_goal_wraps_up_to_time_limited_on_boot", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		workDir := t.TempDir()
		nowMs := time.Now().UnixMilli()

		rec := &SessionRecord{
			ID:        "sess_goal_expired_offline",
			CWD:       workDir,
			Title:     "Offline Expired Goal",
			Model:     "claude-sonnet-4-6",
			Status:    "idle",
			CreatedAt: nowMs - 7200_000,
			UpdatedAt: nowMs - 3600_000,
			Options:   SessionOptions{Mode: "agentic", Effort: "medium", Access: "auto"},
			Skills:    map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			Goal: &core.GoalState{
				ID:                 "goal_exp_offline",
				Revision:           2,
				Phase:              core.GoalPhaseActive,
				PausedByHuman:      false,
				Objective:          "Build report",
				CompletionCriteria: []string{"Report generated"},
				DeadlineAt:         nowMs - 60_000, // expired 1m ago while offline
				TotalDurationMs:    3600_000,
				MaxJudgeRounds:     40,
			},
		}
		if err := newDiskStore(dataDir).saveSessionSync(rec); err != nil {
			t.Fatalf("seed expired offline session: %v", err)
		}

		wrapTurn := make(chan workerSnapshot, 1)
		h := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			select {
			case wrapTurn <- snap:
			default:
			}
			appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Expired while offline; reporting current status."}},
			})
			finishWorkerMsg(env, snap, "", "")
		})

		select {
		case snap := <-wrapTurn:
			if !snap.goalWrapUp {
				t.Fatalf("expected forced wrap-up turn for offline-expired goal")
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for offline-expired wrap-up turn")
		}

		h.waitFor(5*time.Second, "offline-expired goal transitions to time_limited", func() bool {
			g := readActorGoal(t, h.sup, rec.ID)
			return g != nil && g.Phase == core.GoalPhaseTimeLimited
		})
	})

	t.Run("human_paused_goal_never_auto_resumes_on_restart_or_cancel", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		workDir := t.TempDir()
		nowMs := time.Now().UnixMilli()

		rec := &SessionRecord{
			ID:        "sess_goal_human_paused",
			CWD:       workDir,
			Title:     "Human Paused Goal",
			Model:     "claude-sonnet-4-6",
			Status:    "idle",
			CreatedAt: nowMs,
			UpdatedAt: nowMs,
			Options:   SessionOptions{Mode: "agentic", Effort: "medium", Access: "auto"},
			Skills:    map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			Goal: &core.GoalState{
				ID:                 "goal_hp_1",
				Revision:           3,
				Phase:              core.GoalPhasePaused,
				PausedByHuman:      true,
				Objective:          "Refactor billing",
				CompletionCriteria: []string{"Billing tests pass"},
				DeadlineAt:         nowMs + int64(time.Hour/time.Millisecond),
				TotalDurationMs:    int64(time.Hour / time.Millisecond),
				MaxJudgeRounds:     40,
			},
		}
		if err := newDiskStore(dataDir).saveSessionSync(rec); err != nil {
			t.Fatalf("seed human-paused session: %v", err)
		}

		var workerRuns atomic.Int32
		h := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			workerRuns.Add(1)
			finishWorkerMsg(env, snap, "", "")
		})

		// Route the session cold and wait: must NEVER auto-resume!
		g := readActorGoal(t, h.sup, rec.ID)
		time.Sleep(150 * time.Millisecond)
		if workerRuns.Load() != 0 {
			t.Fatalf("human-paused Goal MUST NEVER auto-resume on boot/load; workerRuns=%d", workerRuns.Load())
		}
		if g == nil || g.Phase != core.GoalPhasePaused || !g.PausedByHuman {
			t.Fatalf("expected paused + PausedByHuman=true, got %+v", g)
		}

		// Explicit human /goal resume MUST re-arm and wake cleanly!
		res := sendGoalCmdSync(t, h.sup, rec.ID, goalCmdMsg{Op: "resume"})
		if res.Error != "" || res.Goal == nil || res.Goal.PausedByHuman || res.Goal.Phase != core.GoalPhaseActive {
			t.Fatalf("explicit human resume failed: %+v", res)
		}
		h.waitFor(5*time.Second, "worker starts after explicit human resume", func() bool {
			return workerRuns.Load() >= 1
		})
	})

	t.Run("user_cancel_turn_sets_paused_by_human", func(t *testing.T) {
		t.Parallel()
		turnStarted := make(chan struct{})
		h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			close(turnStarted)
			<-ctx.Done()
			env.inbox <- Envelope{
				Payload: workerFinishedMsg{gen: snap.gen, cancelled: true},
				Epoch:   snap.epoch,
			}
		})
		h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
			return &scriptedProvider{
				steps: []func(req provider.Request) ([]provider.Event, error){
					func(req provider.Request) ([]provider.Event, error) {
						return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
							"objective":           "Run long task",
							"completion_criteria": []string{"Done"},
						}), nil
					},
				},
			}, provider.Model{ID: modelID, Reasoning: true}, modelID
		})

		sid := "sess_goal_user_cancel"
		createGoalTestSession(t, h, sid, false)
		h.server.onPrompt(sid, "/goal run long task", nil, "", false, nil, "", "req_uc")
		select {
		case <-turnStarted:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for goal turn to start")
		}

		// User clicks Stop -> cancelTurnMsg{Reason: "user"}!
		route := h.sup.route(sid, false)
		route.Control <- cancelTurnMsg{Reason: "user"}

		h.waitFor(5*time.Second, "user cancel sets paused + PausedByHuman", func() bool {
			g := readActorGoal(t, h.sup, sid)
			return g != nil && g.Phase == core.GoalPhasePaused && g.PausedByHuman
		})
	})
}

// ---- 9. Post-Compaction 1-Shot Re-Anchor Through SessionActor ----

func TestGoalPostCompactionOneShotReanchorInDaemon(t *testing.T) {
	t.Parallel()

	h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		<-ctx.Done()
		env.inbox <- Envelope{
			Payload: workerFinishedMsg{gen: snap.gen, cancelled: true},
			Epoch:   snap.epoch,
		}
	})
	sid := "sess_goal_reanchor"
	nowMs := time.Now().UnixMilli()
	rec := createGoalTestSession(t, h, sid, false)
	rec.Goal = &core.GoalState{
		ID:                 "goal_reanchor_1",
		Revision:           1,
		Phase:              core.GoalPhaseActive,
		Objective:          "Keep KV cache invariant across compaction",
		CompletionCriteria: []string{"1-shot reanchor fires once per compaction rev"},
		ProgressNotes:      []string{"Step 1 complete"},
		DeadlineAt:         nowMs + int64(30*time.Minute/time.Millisecond),
		TotalDurationMs:    int64(time.Hour / time.Millisecond),
		LastCompactionRev:  0,
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		t.Fatalf("write reanchor session meta: %v", err)
	}
	route := h.sup.route(sid, false)
	askReanchor := func(rev int) string {
		reply := make(chan any, 1)
		route.Inbox <- Envelope{SessionID: sid, Payload: goalCompactionReanchorMsg{CompactionRev: rev, Reply: reply}}
		return (<-reply).(goalCompactionReanchorResult).Reminder
	}

	first := askReanchor(1)
	if !strings.Contains(first, "[Goal Re-Anchor After Context Compaction]") ||
		!strings.Contains(first, "Keep KV cache invariant across compaction") ||
		!strings.Contains(first, "Step 1 complete") {
		t.Fatalf("unexpected 1st re-anchor reminder: %q", first)
	}
	if second := askReanchor(1); second != "" {
		t.Fatalf("expected 1-shot suppression on duplicate compaction rev=1, got %q", second)
	}
	third := askReanchor(2)
	if !strings.Contains(third, "[Goal Re-Anchor After Context Compaction]") {
		t.Fatalf("expected fresh re-anchor on compaction rev=2, got %q", third)
	}
	if g := readActorGoal(t, h.sup, sid); g.LastCompactionRev != 2 {
		t.Fatalf("expected persisted LastCompactionRev=2, got %d", g.LastCompactionRev)
	}
}

// ---- 10. Deadline Expiration Cancels Active Subagents & Forces Main Wrap-Up ----

func TestGoalDeadlineCancelsActiveSubagents(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var (
		clockMu        sync.Mutex
		nowTime        = time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
		subStarted     = make(chan string, 1)
		subCanceled    = make(chan struct{}, 1)
		wrapUpReceived = make(chan struct{}, 1)
		parentTurns    atomic.Int32
		parentID       = "sess_goal_sub_parent"
	)

	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}
	setNow := func(ts time.Time) {
		clockMu.Lock()
		nowTime = ts
		clockMu.Unlock()
	}

	var h *subagentTestHarness
	h = newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSubagent {
			select {
			case subStarted <- env.actorID:
			default:
			}
			<-ctx.Done()
			select {
			case subCanceled <- struct{}{}:
			default:
			}
			env.inbox <- Envelope{
				Payload: workerFinishedMsg{gen: snap.gen, cancelled: true},
				Epoch:   snap.epoch,
			}
			return
		}
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		if snap.goalWrapUp {
			select {
			case wrapUpReceived <- struct{}{}:
			default:
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Deadline reached: subagents stopped cleanly."}},
			})
			finishWorkerMsg(env, snap, "", "")
			return
		}
		if parentTurns.Add(1) == 1 {
			if _, err := h.subagents.InvokeSubagent(ctx, parentID, tools.SubagentSpawnRequest{
				Role:   "Long Worker",
				Agent:  "general",
				Prompt: "Work on module",
			}); err != nil {
				t.Errorf("InvokeSubagent failed: %v", err)
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Subagent launched; waiting."}},
			})
		}
		finishWorkerMsg(env, snap, "", "")
	})
	h.sup.setTestGoalClock(getNow)
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		return &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("d1", setGoalDefinitionToolName, map[string]any{
						"objective":           "Complete task with subagent within 30m",
						"completion_criteria": []string{"Module complete"},
					}), nil
				},
			},
		}, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	h.createParentSession(parentID, "auto", map[string]skills.SessionSkill{
		"subagents": {Priority: 2, Active: true},
	})
	h.server.onPrompt(parentID, "/goal 30m finish module", nil, "", false, nil, "", "req_sub_goal")

	select {
	case <-subStarted:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for subagent to start")
	}

	// Expire deadline -> must cancel active subagent and run forced wrap-up into time_limited!
	setNow(time.Date(2026, 12, 19, 14, 30, 1, 0, time.UTC))
	route := h.sup.route(parentID, false)
	route.Inbox <- Envelope{
		SessionID: parentID,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.onGoalTimerFire(goalTimerFireMsg{timerGen: a.goalTimerGen})
		}},
	}

	select {
	case <-subCanceled:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected active subagent to be cancelled on Goal deadline expiration")
	}
	select {
	case <-wrapUpReceived:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected forced wrap-up turn after subagent cancellation")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g := readActorGoal(t, h.sup, parentID); g != nil && g.Phase == core.GoalPhaseTimeLimited {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("goal did not transition to time_limited after wrap-up: %+v", readActorGoal(t, h.sup, parentID))
}

// ---- 11. WS Goal Commands (set/pause/resume/clear/get) & Clarification Popup Cancel ----

func TestGoalWSCommandsAndClarificationCancel(t *testing.T) {
	t.Parallel()

	var distillStep atomic.Int32
	h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		appendWorkerAssistantMsg(env, snap, provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "Working..."}},
		})
		finishWorkerMsg(env, snap, "", "")
	})
	h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
		return &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(req provider.Request) ([]provider.Event, error) {
					for _, tl := range req.Tools {
						if tl.Name == setGoalDefinitionToolName {
							if distillStep.Add(1) == 1 {
								return goalToolCallEvents("c1", askGoalClarificationToolName, map[string]any{
									"questions": []map[string]any{
										{"header": "Scope", "question": "Which scope?", "options": []string{"API only", "Full stack"}},
									},
								}), nil
							}
							return goalToolCallEvents("d2", setGoalDefinitionToolName, map[string]any{
								"objective":           "Ship API v2",
								"completion_criteria": []string{"API v2 tests pass"},
							}), nil
						}
					}
					return goalToolCallEvents("jv", submitGoalVerdictToolName, map[string]any{
						"verdict": "wait",
						"reason":  "Waiting for next command.",
					}), nil
				},
			},
		}, provider.Model{ID: modelID, Reasoning: true}, modelID
	})

	sid := "sess_goal_ws_cmds"
	createGoalTestSession(t, h, sid, false)

	// 1. Trigger clarification via set_goal WS command, then cancel as human!
	h.server.handleRaw([]byte(fmt.Sprintf(`{"type":"set_goal","sessionId":%q,"requestId":"r1","prompt":"upgrade api"}`, sid)))
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "question_request" && ev["sessionId"] == sid
	})
	// Cancel while clarification popup is open -> dismisses popup & marks PausedByHuman=true!
	route := h.sup.route(sid, false)
	route.Control <- cancelTurnMsg{Reason: "user"}
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "question_resolved" && ev["sessionId"] == sid
	})
	g := readActorGoal(t, h.sup, sid)
	if g == nil || g.Phase != core.GoalPhasePaused || !g.PausedByHuman {
		t.Fatalf("cancelling during clarification must pause with PausedByHuman=true, got %+v", g)
	}

	// 2. Fresh set_goal WS command with timeSpec activates cleanly.
	h.server.handleRaw([]byte(fmt.Sprintf(`{"type":"set_goal","sessionId":%q,"requestId":"r2","prompt":"ship api v2","timeSpec":"45m"}`, sid)))
	h.waitFor(5*time.Second, "set_goal activates goal", func() bool {
		cur := readActorGoal(t, h.sup, sid)
		return cur != nil && cur.Phase == core.GoalPhaseActive && cur.Objective == "Ship API v2" && cur.HasDeadline()
	})

	// 3. pause_goal -> get_goal -> clear_goal WS commands
	h.server.handleRaw([]byte(fmt.Sprintf(`{"type":"pause_goal","sessionId":%q,"requestId":"r3"}`, sid)))
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "goal_data" && ev["requestId"] == "r3" && ev["op"] == "pause"
	})
	if cur := readActorGoal(t, h.sup, sid); cur == nil || !cur.PausedByHuman || cur.Phase != core.GoalPhasePaused {
		t.Fatalf("pause_goal failed: %+v", cur)
	}

	h.server.handleRaw([]byte(fmt.Sprintf(`{"type":"get_goal","sessionId":%q,"requestId":"r4"}`, sid)))
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "goal_data" && ev["requestId"] == "r4" && ev["op"] == "get"
	})

	h.server.handleRaw([]byte(fmt.Sprintf(`{"type":"clear_goal","sessionId":%q,"requestId":"r5"}`, sid)))
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "goal_data" && ev["requestId"] == "r5" && ev["op"] == "clear"
	})
	if cur := readActorGoal(t, h.sup, sid); cur != nil {
		t.Fatalf("expected nil Goal after clear_goal, got %+v", cur)
	}
}

// ---- 12. Crash Auto-Recovery Across F6 outcomeUnknown Lockout (Bug #1 Regression) ----

func TestGoalCrashRecoveryAcrossOutcomeUnknownLockout(t *testing.T) {
	t.Parallel()

	seedCrashedInlineTurn := func(t *testing.T, root, dataDir, workDir, sid string, goal *core.GoalState, preMarkF6 bool) (oldScope, jobID, brainLog string) {
		t.Helper()
		st := newDiskStore(dataDir)
		nowMs := time.Now().UnixMilli()
		turnStart := nowMs - 5_000
		rec := &SessionRecord{
			ID:        sid,
			CWD:       workDir,
			Title:     "Crashed Inline Turn",
			Model:     "claude-sonnet-4-6",
			Status:    "idle",
			CreatedAt: turnStart - 1_000,
			UpdatedAt: turnStart - 1_000,
			Options:   SessionOptions{Mode: "agentic", Effort: "medium", Access: "auto"},
			Skills:    map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			Goal:      goal,
		}
		if err := st.saveSessionSync(rec); err != nil {
			t.Fatalf("save base session: %v", err)
		}
		hdr := &walHeader{
			ExecutionScope: "crashed-turn-scope-seed",
			TurnIndex:      1,
			StartedAt:      turnStart,
			Model:          rec.Model,
			Prompt:         "Run stage 1 and stage 2",
		}
		ww, err := st.openWAL(sid, hdr)
		if err != nil {
			t.Fatalf("openWAL: %v", err)
		}
		userMsg := provider.Message{
			ID:        provider.NewMessageID(),
			Role:      provider.RoleUser,
			Content:   []provider.Content{provider.TextBlock{Text: "Run stage 1 and stage 2"}},
			TurnIndex: 1,
		}
		asstMsg := provider.Message{
			ID:   provider.NewMessageID(),
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{
					ID:        "call_crashed_bash_1",
					Name:      "bash",
					Arguments: json.RawMessage(`{"command":"sleep 25 && echo STAGE1_DONE"}`),
				},
			},
			TurnIndex: 1,
		}
		for _, m := range []provider.Message{userMsg, asstMsg} {
			if err := appendWALEvent(ww, walMsgEvent(m)); err != nil {
				t.Fatalf("appendWALEvent: %v", err)
			}
		}
		if err := ww.close(); err != nil {
			t.Fatalf("close WAL: %v", err)
		}

		oldScope = executionHash(fmt.Sprintf("%s:%d:%d:%s", sid, hdr.TurnIndex, hdr.StartedAt, hdr.ExecutionScope))
		jobID = oldScope + "_" + executionHash("call_crashed_bash_1")
		recPath := executionReceiptPath(root, sid, jobID)
		rawRec, _ := json.Marshal(executionReceipt{
			Version:     1,
			ID:          jobID,
			Fingerprint: executionHash("bash\x00" + workDir + "\x00" + `{"command":"sleep 25 && echo STAGE1_DONE"}`),
			Phase:       "prepared",
		})
		if err := durable.Write(recPath, rawRec); err != nil {
			t.Fatalf("write prepared receipt: %v", err)
		}
		outLog := filepath.Join(runner.OutDir(root), runner.OutName(sid, jobID, turnStart))
		brainLog = filepath.Join(dataDir, "brain", sid, "bg_bash__"+jobID+".log")
		if err := os.MkdirAll(filepath.Dir(outLog), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outLog, []byte("STAGE1_PARTIAL_BEFORE_CRASH\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if preMarkF6 {
			code := -1
			end := nowMs - 500
			seedRunnerArtifacts(t, root, sid, jobID, runner.DispInline, &runner.State{
				JobID:          jobID,
				SessionID:      sid,
				Kind:           "bash",
				StartedAt:      turnStart,
				LogPath:        outLog,
				BrainPath:      brainLog,
				Status:         runner.StatusKilled,
				ExitCode:       &code,
				EndedAt:        &end,
				OutcomeUnknown: true,
			})
		} else {
			deadPID, deadIdent, _ := spawnReceiptChild(t, true)
			seedRunnerArtifacts(t, root, sid, jobID, runner.DispInline, &runner.State{
				JobID:           jobID,
				SessionID:       sid,
				Kind:            "bash",
				PID:             deadPID,
				ProcessIdentity: deadIdent,
				StartedAt:       turnStart,
				LogPath:         outLog,
				BrainPath:       brainLog,
				Status:          runner.StatusRunning,
			})
		}
		return oldScope, jobID, brainLog
	}

	for _, tc := range []struct {
		name      string
		preMarkF6 bool
	}{
		{name: "active_goal_recovers_after_f6_outcome_unknown", preMarkF6: true},
		{name: "active_goal_recovers_before_f6_runs_race_free", preMarkF6: false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, dataDir := runnerTestRoot(t)
			workDir := t.TempDir()
			nowMs := time.Now().UnixMilli()
			sid := "sess_goal_f6_recover_" + tc.name

			goal := &core.GoalState{
				ID:                 "goal_f6_1",
				Revision:           2,
				Phase:              core.GoalPhaseActive,
				PausedByHuman:      false,
				Objective:          "Complete stage 1 and stage 2 reliably",
				CompletionCriteria: []string{"stage1.txt created", "stage2.txt created"},
				DeadlineAt:         nowMs + int64(time.Hour/time.Millisecond),
				TotalDurationMs:    int64(time.Hour / time.Millisecond),
				MaxJudgeRounds:     40,
			}
			oldScope, _, brainLog := seedCrashedInlineTurn(t, root, dataDir, workDir, sid, goal, tc.preMarkF6)

			type recoveryCapture struct {
				snap     workerSnapshot
				newScope string
				writes   int
				writeErr error
			}
			captured := make(chan recoveryCapture, 1)

			h := newGoalBootHarnessAt(t, dataDir, workDir, func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
				return &scriptedProvider{
					steps: []func(req provider.Request) ([]provider.Event, error){
						func(req provider.Request) ([]provider.Event, error) {
							return goalToolCallEvents("j1", submitGoalVerdictToolName, map[string]any{
								"verdict": "complete",
								"reason":  "Recovered cleanly after crash.",
							}), nil
						},
					},
				}, provider.Model{ID: modelID, Reasoning: true}, modelID
			}, nil, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
				hdr, herr := env.store.readWALHeader(sid)
				newScope := ""
				if herr == nil && hdr != nil {
					newScope = executionHash(fmt.Sprintf("%s:%d:%d:%s", sid, hdr.TurnIndex, hdr.StartedAt, hdr.ExecutionScope))
				}
				writes := 0
				wt := &recordedTool{
					Tool:  &receiptTestTool{func() { writes++ }},
					root:  env.store.rootDir(),
					sid:   sid,
					scope: newScope,
					cwd:   workDir,
				}
				_, werr := wt.Execute(core.WithToolCallID(ctx, "call_recovery_write"), json.RawMessage(`{"path":"stage2.txt"}`), nil)
				select {
				case captured <- recoveryCapture{snap: snap, newScope: newScope, writes: writes, writeErr: werr}:
				default:
				}
				appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
				appendWorkerAssistantMsg(env, snap, provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "Verified workspace and completed both stages."}},
				})
				finishWorkerMsg(env, snap, "", "")
			})

			var capRes recoveryCapture
			select {
			case capRes = <-captured:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for Goal auto-recovery turn after F6 crash")
			}

			if capRes.snap.resume {
				t.Fatalf("expected fresh recovery turn (resume=false), got resume=true")
			}
			if capRes.snap.turnIndex != 2 {
				t.Fatalf("expected recovery turn index 2 after closing crashed turn 1, got %d", capRes.snap.turnIndex)
			}
			if capRes.snap.promptMeta["goal_delivery"] != "boot_recover" {
				t.Fatalf("expected goal_delivery=boot_recover, got %+v", capRes.snap.promptMeta)
			}
			if !strings.Contains(capRes.snap.prompt, "[Goal Auto-Recovery After Daemon Restart]") {
				t.Fatalf("missing Goal Auto-Recovery header in prompt: %q", capRes.snap.prompt)
			}
			if !strings.Contains(capRes.snap.prompt, goal.Objective) {
				t.Fatalf("missing Goal Objective in recovery prompt: %q", capRes.snap.prompt)
			}
			if !strings.Contains(capRes.snap.prompt, brainLog) {
				t.Fatalf("expected partial brain log path %q in recovery prompt, got %q", brainLog, capRes.snap.prompt)
			}
			if b, err := os.ReadFile(brainLog); err != nil || !strings.Contains(string(b), "STAGE1_PARTIAL_BEFORE_CRASH") {
				t.Fatalf("partial log not copied to brainLog %s: got %q (err=%v)", brainLog, string(b), err)
			}
			if capRes.newScope == "" || capRes.newScope == oldScope {
				t.Fatalf("expected brand-new executionScope distinct from crashed scope %s, got %q", oldScope, capRes.newScope)
			}
			if capRes.writeErr != nil || capRes.writes != 1 {
				t.Fatalf("mutation in fresh Goal recovery executionScope must succeed: writes=%d err=%v", capRes.writes, capRes.writeErr)
			}

			// Old crashed scope remains locked out (crash contract preserved).
			oldWrites := 0
			oldWT := &recordedTool{
				Tool:  &receiptTestTool{func() { oldWrites++ }},
				root:  root,
				sid:   sid,
				scope: oldScope,
				cwd:   workDir,
			}
			if _, err := oldWT.Execute(core.WithToolCallID(context.Background(), "call_old_scope"), json.RawMessage(`{"path":"dup.txt"}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
				t.Fatalf("old crashed scope must remain locked out for audit/safety, got err=%v", err)
			}
			if oldWrites != 0 {
				t.Fatalf("old crashed scope must not execute mutations: %d", oldWrites)
			}

			h.waitFor(5*time.Second, "recovered goal completes cleanly via Judge", func() bool {
				g := readActorGoal(t, h.sup, sid)
				return g != nil && g.Phase == core.GoalPhaseComplete
			})
		})
	}

	t.Run("non_goal_f6_outcome_unknown_preserves_lockout_contract", func(t *testing.T) {
		t.Parallel()
		root, dataDir := runnerTestRoot(t)
		workDir := t.TempDir()
		sid := "sess_nongoal_f6_lockout"
		oldScope, _, _ := seedCrashedInlineTurn(t, root, dataDir, workDir, sid, nil, true)

		// Verify inspectGoalScopeCrashLockout detects it, but non-goal sessions
		// stay on the normal WAL resume path (routeCold does NOT close the turn
		// or grant a fresh executionScope for non-goal sessions).
		if info := inspectGoalScopeCrashLockout(root, sid, oldScope); !info.lockedOut {
			t.Fatalf("expected inspectGoalScopeCrashLockout to flag F6 lockout")
		}
		st := newDiskStore(dataDir)
		rec, _, err := st.loadSessionHotFused(sid, true)
		if err != nil {
			t.Fatal(err)
		}
		hdr, ww := turnResumeCandidate(rec, st, sid)
		if hdr == nil || ww == nil {
			t.Fatalf("non-goal WAL must remain resumable by turnResumeCandidate")
		}
		_ = ww.close()

		// Non-goal mutations inside the crashed scope MUST still fail with unknownExecution!
		writes := 0
		wt := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: sid, scope: oldScope, cwd: workDir}
		if _, err := wt.Execute(core.WithToolCallID(context.Background(), "call_nongoal_mut"), json.RawMessage(`{"path":"x.txt"}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
			t.Fatalf("non-goal session must remain locked out by F6 OutcomeUnknown receipt, got err=%v", err)
		}
		if writes != 0 {
			t.Fatalf("non-goal mutation executed despite F6 OutcomeUnknown lockout: %d", writes)
		}
	})

	t.Run("resumed_goal_turn_mid_turn_lockout_fallback_relaunches_fresh_scope", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		nowMs := time.Now().UnixMilli()
		sid := "sess_goal_midturn_lockout_fallback"

		var turnCount atomic.Int32
		relaunchSnap := make(chan workerSnapshot, 1)
		h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			n := turnCount.Add(1)
			if n == 1 {
				// Simulate a WAL-resumed Goal turn hitting unknownExecution mid-turn.
				env.inbox <- Envelope{
					SessionID: sid,
					Epoch:     snap.epoch,
					Payload: workerFinishedMsg{
						gen:       snap.gen,
						cancelled: true,
						goalCrashLockout: &goalCrashLockoutInfo{
							lockedOut:   true,
							jobIDs:      []string{"scope0_job1"},
							partialLogs: []string{filepath.Join(workDir, "partial.log")},
						},
					},
				}
				return
			}
			select {
			case relaunchSnap <- snap:
			default:
			}
			appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Recovered via fallback turn."}},
			})
			finishWorkerMsg(env, snap, "", "")
		})
		h.sup.setTestGoalClientFn(func(_ context.Context, modelID string) (provider.Client, provider.Model, string) {
			return &scriptedProvider{
				steps: []func(req provider.Request) ([]provider.Event, error){
					func(req provider.Request) ([]provider.Event, error) {
						return goalToolCallEvents("j1", submitGoalVerdictToolName, map[string]any{
							"verdict": "complete",
							"reason":  "Fallback recovery completed.",
						}), nil
					},
				},
			}, provider.Model{ID: modelID, Reasoning: true}, modelID
		})

		rec := createGoalTestSession(t, h, sid, false)
		rec.Goal = &core.GoalState{
			ID:                 "goal_fallback_1",
			Revision:           1,
			Phase:              core.GoalPhaseActive,
			Objective:          "Recover from mid-resume runner crash",
			CompletionCriteria: []string{"Recovered cleanly"},
			DeadlineAt:         nowMs + int64(time.Hour/time.Millisecond),
			TotalDurationMs:    int64(time.Hour / time.Millisecond),
			MaxJudgeRounds:     40,
		}
		if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
			t.Fatal(err)
		}

		// Route and trigger initial turn; turn 1 returns goalCrashLockout -> turn 2 must auto-launch!
		_ = h.sup.route(sid, false)
		select {
		case snap := <-relaunchSnap:
			if snap.promptMeta["goal_delivery"] != "boot_recover" {
				t.Fatalf("expected goal_delivery=boot_recover on fallback relaunch, got %+v", snap.promptMeta)
			}
			if !strings.Contains(snap.prompt, "[Goal Auto-Recovery After Daemon Restart]") || !strings.Contains(snap.prompt, "partial.log") {
				t.Fatalf("fallback relaunch prompt missing recovery details: %q", snap.prompt)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for fallback Goal crash recovery relaunch")
		}
		h.waitFor(5*time.Second, "fallback recovered goal completes", func() bool {
			g := readActorGoal(t, h.sup, sid)
			return g != nil && g.Phase == core.GoalPhaseComplete
		})
	})
}

// ---- 13. Forced Deadline Wrap-Up Hides `goal` Tool & Rejects Mutating Ops (Bug #2 Regression) ----

func TestGoalWrapUpHidesGoalToolAndRejectsMutatingOps(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)

	workDir := t.TempDir()
	w := &turnBridge{
		sessionCWD: workDir,
		snap: workerSnapshot{
			sessionKind: "",
			goalActive:  true,
			goalWrapUp:  false,
			options:     SessionOptions{Mode: "agentic", Access: "auto"},
			skills:      map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
		},
		reg: core.NewRegistry(
			&tools.ReadTool{CWD: workDir},
			&tools.GoalTool{},
		),
	}
	if err := w.resolveSkillPolicy(); err != nil {
		t.Fatalf("resolveSkillPolicy: %v", err)
	}

	// 1. Before wrap-up: goal tool IS advertised (and recorded in SentToolCatalog).
	regBefore := w.effectiveRegistry()
	if _, ok := regBefore["goal"]; !ok {
		t.Fatalf("expected goal tool visible while active and not wrapping up")
	}

	// 2. During forced deadline wrap-up (goalWrapUp=true): goal tool MUST be hidden
	//    and hard-stripped even from the monotonic SentToolCatalog!
	w.snap.goalWrapUp = true
	regWrapUp := w.effectiveRegistry()
	if _, ok := regWrapUp["goal"]; ok {
		t.Fatalf("goal tool MUST be hidden during forced deadline wrap-up (goalWrapUp=true)")
	}

	// 3. Defensively reject mutating goal ops in sessionActor.onGoalTool when WrapUpRequested==true.
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	sid := "sess_goal_wrapup_guard"
	nowMs := time.Now().UnixMilli()
	rec := createGoalTestSession(t, h, sid, false)
	rec.Goal = &core.GoalState{
		ID:                 "goal_wrapup_guard",
		Revision:           5,
		Phase:              core.GoalPhaseActive,
		WrapUpRequested:    true,
		Objective:          "Report deadline wrap-up cleanly",
		CompletionCriteria: []string{"Final report delivered"},
		DeadlineAt:         nowMs - 1_000,
		TotalDurationMs:    60_000,
		MaxJudgeRounds:     40,
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		t.Fatal(err)
	}

	route := h.sup.route(sid, false)
	callGoalTool := func(req tools.GoalToolRequest) goalToolRes {
		reply := make(chan any, 1)
		route.Inbox <- Envelope{
			SessionID: sid,
			Payload:   goalToolReqMsg{req: req, Reply: reply},
		}
		select {
		case r := <-reply:
			return r.(goalToolRes)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for goal tool op %s", req.Op)
			return goalToolRes{}
		}
	}

	// Mutating ops MUST be rejected without polluting GoalState fields!
	for _, req := range []tools.GoalToolRequest{
		{Op: "blocked", Reason: "ran out of time", NeedsHuman: true},
		{Op: "complete", Summary: "claiming done anyway"},
		{Op: "progress", Note: "late note"},
	} {
		res := callGoalTool(req)
		if res.err == "" {
			t.Fatalf("expected mutating goal op %q to be rejected during WrapUpRequested=true, got %+v", req.Op, res)
		}
	}

	// Read-only op="get" stays allowed (used internally by CompactionExtraContext).
	getRes := callGoalTool(tools.GoalToolRequest{Op: "get"})
	if getRes.err != "" || getRes.resp.Details["objective"] != "Report deadline wrap-up cleanly" {
		t.Fatalf("expected read-only goal op='get' to remain allowed during wrap-up, got %+v", getRes)
	}

	// Verify GoalState was NOT polluted by any rejected mutating op.
	g := readActorGoal(t, h.sup, sid)
	if g.AgentBlockedReason != "" || g.AgentBlockedNeedsHuman || g.ConsecutiveBlockAttempts != 0 ||
		g.AgentClaimedComplete || g.AgentCompleteSummary != "" || len(g.ProgressNotes) != 0 || g.Revision != 5 {
		t.Fatalf("rejected wrap-up goal ops mutated GoalState: %+v", g)
	}
}

// ---- 14. Wire Parity: CompactionState.PinnedInitialGoal & session_renamed hostId ----

func TestCompactionPayloadAndSessionRenamedWireParity(t *testing.T) {
	t.Parallel()

	// 1. compactionPayload MUST project PinnedInitialGoal onto the wire JSON payload.
	cs := &core.CompactionState{
		PreviousSummary:   "Earlier work summary",
		PinnedInitialGoal: "Ship Goal Mode with zero wire drift",
		Count:             2,
	}
	raw, err := json.Marshal(compactionPayload(cs))
	if err != nil {
		t.Fatalf("marshal compactionPayload: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal compactionPayload: %v", err)
	}
	if got, _ := decoded["pinnedInitialGoal"].(string); got != cs.PinnedInitialGoal {
		t.Fatalf("compactionPayload pinnedInitialGoal = %q, want %q (json=%s)", got, cs.PinnedInitialGoal, string(raw))
	}

	// 2. session_renamed emitted during instant provisional title on prompt MUST include hostId.
	h := newSwarmTestHarness(t, t.TempDir(), func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		appendWorkerUserMsg(env, snap, snap.prompt, snap.promptMeta)
		appendWorkerAssistantMsg(env, snap, provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "ok"}},
		})
		finishWorkerMsg(env, snap, "", "")
	})
	sid := "sess_rename_hostid"
	rec := createGoalTestSession(t, h, sid, false)
	rec.Title = "New conversation"
	rec.TitleSource = ""
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	h.server.onPrompt(sid, "Refactor authentication token rotation cleanly", nil, "", false, nil, "", "req_rename_1")
	ev := h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "session_renamed" && ev["sessionId"] == sid
	})
	if hostID, _ := ev["hostId"].(string); hostID == "" {
		t.Fatalf("expected non-empty hostId on session_renamed event, got %+v", ev)
	}
}

func TestGoalDistillerPromptsEnforceUserOriginalLanguage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		text string
	}{
		{"allow_clarify_prompt", goalDistillSystemPromptAllowClarify},
		{"must_define_prompt", goalDistillSystemPromptMustDefine},
		{"set_goal_definition_tool", setGoalDefinitionTool.Description},
		{"ask_goal_clarification_tool", askGoalClarificationTool.Description},
	} {
		lower := strings.ToLower(tc.text)
		if !strings.Contains(lower, "original language") && !strings.Contains(lower, "same language") {
			t.Errorf("%s must explicitly enforce writing in the user's original language", tc.name)
		}
		if !strings.Contains(lower, "translate") {
			t.Errorf("%s must explicitly forbid translating into English/another language", tc.name)
		}
	}
}
