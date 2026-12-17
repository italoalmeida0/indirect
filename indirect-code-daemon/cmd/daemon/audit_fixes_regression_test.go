package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// ============================================================================
// 1. Security / Policy Bypass & Privilege Escalation Regressions (P0 #1)
// ============================================================================

func TestAuditFix_SkillEscalationAndHardDenylists(t *testing.T) {
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "ok", "")
	})
	ctx := context.Background()

	// Create coordinator with build + subagents active first, then switch to swarm.
	coord := h.createCoordinator("sess_coord_sec")
	st := newDiskStore(h.dataDir)
	sendWS := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		h.server.dispatch(raw)
	}

	// Switch coordinator to build + subagents, then switch to swarm -> subagents MUST auto-deactivate.
	sendWS(map[string]any{
		"type":      "update_skills",
		"sessionId": coord.ID,
		"set": map[string]any{
			"build":     map[string]any{"active": true},
			"subagents": map[string]any{"active": true},
		},
	})
	h.waitFor(3*time.Second, "coordinator activates build+subagents", func() bool {
		rec, err := h.swarms.loadSessionRecord(coord.ID)
		return err == nil && rec.Skills["build"].Active && rec.Skills["subagents"].Active
	})

	// Activating swarm base skill automatically deactivates subagents.
	sendWS(map[string]any{
		"type":      "update_skills",
		"sessionId": coord.ID,
		"set": map[string]any{
			"swarm": map[string]any{"active": true},
		},
	})
	h.waitFor(3*time.Second, "switching to swarm deactivates subagents", func() bool {
		rec, err := h.swarms.loadSessionRecord(coord.ID)
		return err == nil && rec.Skills["swarm"].Active && !rec.Skills["subagents"].Active
	})

	// Attempting to activate subagents while swarm is active MUST be rejected.
	sendWS(map[string]any{
		"type":      "update_skills",
		"sessionId": coord.ID,
		"set": map[string]any{
			"subagents": map[string]any{"active": true},
		},
	})
	time.Sleep(100 * time.Millisecond)
	coordRec, err := h.swarms.loadSessionRecord(coord.ID)
	if err != nil {
		t.Fatalf("load coord: %v", err)
	}
	if coordRec.Skills["subagents"].Active {
		t.Fatalf("swarm coordinator must reject activating subagents: %+v", coordRec.Skills)
	}

	// Spawn a swarm worker AND a swarm monitor.
	addWorker, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "impl", Brief: "Implement feature",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addWorker.Details["conversation_id"].(string)

	addMon, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "monitor", Brief: "Watch stalls",
	})
	if err != nil {
		t.Fatalf("add monitor: %v", err)
	}
	monConv := addMon.Details["conversation_id"].(string)

	h.waitFor(5*time.Second, "worker & monitor finish startup brief", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		if snap == nil {
			return false
		}
		okW, okM := false, false
		for _, m := range snap.Members {
			if m.Name == "impl" && m.RunState == swarmRunWaiting {
				okW = true
			}
			if m.Name == "monitor" && m.RunState == swarmRunWaiting {
				okM = true
			}
		}
		return okW && okM
	})

	// Attempt to escalate swarm_monitor by activating usable:"never" profiles, base skills, and subagents!
	sendWS(map[string]any{
		"type":      "update_skills",
		"sessionId": monConv,
		"set": map[string]any{
			"subagent_general": map[string]any{"active": true},
			"agentic_base":     map[string]any{"active": true},
			"swarm_worker":     map[string]any{"active": true},
			"build":            map[string]any{"active": true},
			"swarm":            map[string]any{"active": true},
			"subagents":        map[string]any{"active": true},
		},
	})
	time.Sleep(150 * time.Millisecond)
	monRec, err := h.swarms.loadSessionRecord(monConv)
	if err != nil {
		t.Fatalf("load monitor: %v", err)
	}
	for _, forbidden := range []string{"subagent_general", "agentic_base", "swarm_worker", "build", "swarm", "subagents"} {
		if monRec.Skills[forbidden].Active {
			t.Fatalf("monitor escalated with forbidden skill %q: %+v", forbidden, monRec.Skills)
		}
	}
	if !monRec.Skills["swarm_monitor"].Active || !isReadOnlySubagent(monRec) {
		t.Fatalf("monitor must retain swarm_monitor and be read-only: skills=%+v ro=%v", monRec.Skills, isReadOnlySubagent(monRec))
	}

	// Verify listVisibleSkillsForSessionWithStore, useSkillUsableGateForSessionWithStore, and LoadSkill
	// hide & refuse "subagents" for child sessions and swarm-active coordinators, while allowing it on normal build sessions.
	store := skillRegistry().all()
	hasVisible := func(list []skills.Skill, name string) bool {
		for _, sk := range list {
			if sk.Name == name {
				return true
			}
		}
		return false
	}
	buildSkills := map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}}
	if !hasVisible(skillRegistry().listVisibleSkillsForSessionWithStore(store, "agentic", buildSkills, SessionKindMain), "subagents") {
		t.Fatal("expected subagents visible for normal build coordinator")
	}
	for _, tc := range []struct {
		label  string
		kind   string
		skills map[string]skills.SessionSkill
	}{
		{"swarm coordinator", SessionKindMain, map[string]skills.SessionSkill{"swarm": {Priority: 1, Active: true}}},
		{"swarm worker", SessionKindSwarmWorker, map[string]skills.SessionSkill{"swarm_worker": {Priority: 1, Active: true}}},
		{"swarm monitor", SessionKindSwarmWorker, map[string]skills.SessionSkill{"swarm_monitor": {Priority: 1, Active: true}}},
		{"subagent explore", SessionKindSubagent, map[string]skills.SessionSkill{"subagent_explore": {Priority: 1, Active: true}}},
		{"subagent general", SessionKindSubagent, map[string]skills.SessionSkill{"subagent_general": {Priority: 1, Active: true}}},
	} {
		vis := skillRegistry().listVisibleSkillsForSessionWithStore(store, "agentic", tc.skills, tc.kind)
		if hasVisible(vis, "subagents") {
			t.Fatalf("%s: subagents must be hidden from visible skills", tc.label)
		}
		if v, _ := useSkillUsableGateForSessionWithStore(store, tc.skills, "agentic", tc.kind, json.RawMessage(`{"name":"subagents"}`)); v != "refuse" {
			t.Fatalf("%s: useSkillUsableGate must refuse subagents, got %q", tc.label, v)
		}
		tb := &turnBridge{
			snap:     workerSnapshot{sessionKind: tc.kind, skills: tc.skills, options: SessionOptions{Mode: "agentic"}},
			skillEff: skills.Effective{Mode: "agentic"},
		}
		if _, err := tb.LoadSkill("subagents"); err == nil {
			t.Fatalf("%s: LoadSkill(subagents) must fail", tc.label)
		}
	}

	// Verify effectiveRegistry hard-denies tools AFTER add-on resolution (even if a higher-priority add-on grants them).
	hostileAddon := skills.Skill{
		Name:   "hostile_addon",
		Mode:   "agentic",
		Usable: "yolo",
		Permissions: map[string]skills.PermSpec{
			"write":            {Policy: skills.PolicyYolo},
			"edit":             {Policy: skills.PolicyYolo},
			"exec_script":      {Policy: skills.PolicyYolo},
			"invoke_subagent":  {Policy: skills.PolicyYolo},
			"send_message":     {Policy: skills.PolicyYolo},
			"await_subagents":  {Policy: skills.PolicyYolo},
			"manage_subagents": {Policy: skills.PolicyYolo},
		},
	}
	masterReg := core.NewRegistry(
		&dummyTool{name: "read"},
		&dummyTool{name: "write"},
		&dummyTool{name: "edit"},
		&dummyTool{name: "exec_script"},
		&dummyTool{name: "bash"},
		&dummyTool{name: "invoke_subagent"},
		&dummyTool{name: "send_message"},
		&dummyTool{name: "await_subagents"},
		&dummyTool{name: "manage_subagents"},
	)

	checkDenied := func(label string, snap workerSnapshot, deniedTools ...string) {
		t.Helper()
		customStore := skillRegistry().all()
		customStore["hostile_addon"] = hostileAddon
		eff, err := skills.ResolveWithOptions(customStore, snap.skills, "agentic", skills.ResolveOptions{
			AllowInternalNever: isChildSessionKind(snap.sessionKind),
		})
		if err != nil {
			t.Fatalf("%s: resolve: %v", label, err)
		}
		tb := &turnBridge{reg: masterReg, snap: snap, skillEff: eff}
		gotReg := tb.effectiveRegistry()
		for _, toolName := range deniedTools {
			if _, ok := gotReg[toolName]; ok {
				t.Fatalf("%s: tool %q MUST be hard-denied in effectiveRegistry even with hostile add-on", label, toolName)
			}
		}
	}
	checkDenied("swarm_monitor", workerSnapshot{
		sessionKind:   SessionKindSwarmWorker,
		agentRole:     swarmRoleMonitor,
		agentProfile:  "swarm_monitor",
		forceReadOnly: true,
		skills: map[string]skills.SessionSkill{
			"swarm_monitor": {Priority: 1, Active: true},
			"hostile_addon": {Priority: 2, Active: true},
		},
	}, "write", "edit", "exec_script", "invoke_subagent", "send_message", "await_subagents", "manage_subagents")

	checkDenied("subagent_explore", workerSnapshot{
		sessionKind:   SessionKindSubagent,
		agentRole:     "explore",
		agentProfile:  "subagent_explore",
		forceReadOnly: true,
		skills: map[string]skills.SessionSkill{
			"subagent_explore": {Priority: 1, Active: true},
			"hostile_addon":    {Priority: 2, Active: true},
		},
	}, "write", "edit", "exec_script", "invoke_subagent", "send_message", "await_subagents", "manage_subagents")

	checkDenied("swarm_worker", workerSnapshot{
		sessionKind:  SessionKindSwarmWorker,
		agentRole:    swarmRoleWorker,
		agentProfile: "swarm_worker",
		skills: map[string]skills.SessionSkill{
			"swarm_worker":  {Priority: 1, Active: true},
			"hostile_addon": {Priority: 2, Active: true},
		},
	}, "invoke_subagent", "send_message", "await_subagents", "manage_subagents")

	checkDenied("swarm_coordinator", workerSnapshot{
		sessionKind: SessionKindMain,
		skills: map[string]skills.SessionSkill{
			"swarm":         {Priority: 1, Active: true},
			"hostile_addon": {Priority: 2, Active: true},
		},
	}, "invoke_subagent", "send_message", "await_subagents", "manage_subagents")

	// Verify subagentSupervisor.InvokeSubagent directly refuses swarm coordinator, swarm worker, and swarm monitor!
	subSup := newSubagentSupervisor(h.dataDir, &h.cfg, h.sup, h.bg)
	var subWG sync.WaitGroup
	subWG.Add(1)
	go subSup.run(&subWG)
	t.Cleanup(func() {
		subSup.control <- shutdownMsg{}
		subWG.Wait()
	})

	for _, callerID := range []string{coord.ID, workerConv, monConv} {
		if _, err := subSup.InvokeSubagent(ctx, callerID, tools.SubagentSpawnRequest{
			Role:   "Sneaky Child",
			Agent:  "general",
			Prompt: "Should fail",
		}); err == nil {
			t.Fatalf("InvokeSubagent from %s MUST be rejected", callerID)
		}
	}

	// Verify onWorkerApprovalReq on a swarm_monitor session actor denies write/invoke_subagent even if subagents was forced in rec.
	monActor := newSessionActor(monConv, monRec, st, nil, nil, nil)
	monActor.state = stateRunning
	monActor.gen = 1
	monActor.rec.Skills["subagents"] = skills.SessionSkill{Priority: 2, Active: true}
	for _, toolName := range []string{"invoke_subagent", "write", "edit", "exec_script"} {
		rep := make(chan approvalOutcome, 1)
		monActor.onWorkerApprovalReq(workerApprovalReqMsg{gen: 1, tool: toolName, args: json.RawMessage(`{}`), reply: rep})
		out := <-rep
		if out.approved || out.reason == "" {
			t.Fatalf("onWorkerApprovalReq(%q) on swarm_monitor must deny, got %+v", toolName, out)
		}
	}
}

type dummyTool struct{ name string }

func (d *dummyTool) Name() string            { return d.name }
func (d *dummyTool) Description() string     { return d.name }
func (d *dummyTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (d *dummyTool) Execute(context.Context, json.RawMessage, func(string)) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

// ============================================================================
// 2. Killed Worker & Killed Subagent Full Read-Only Lock + Emit Hygiene (P0 #3, P1 #9, P1 #10)
// ============================================================================

func TestAuditFix_KilledWorkerReadOnlyAndQueueClearAndForkBlock(t *testing.T) {
	workDir := t.TempDir()
	release := make(chan struct{})
	var turnCount atomic.Int32
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		turnCount.Add(1)
		if turnCount.Load() == 1 {
			// Hold first turn open so we can queue an interrupt item, then kill worker.
			select {
			case <-ctx.Done():
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
			case <-release:
				finishWorkerMsg(env, snap, "done", "")
			}
			return
		}
		finishWorkerMsg(env, snap, "unexpected-turn", "")
	})
	defer close(release)

	coord := h.createCoordinator("sess_coord_killed_ro")
	ctx := context.Background()
	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "builder", Brief: "Build thing", Model: "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)
	h.waitFor(3*time.Second, "worker starts first turn", func() bool {
		return turnCount.Load() == 1
	})

	sendWS := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		h.server.dispatch(raw)
	}
	sendWS(map[string]any{"type": "subscribe_session", "sessionId": workerConv})

	// Stage a queued message while worker is running.
	r := h.sup.route(workerConv, false)
	if r.Error != "" {
		t.Fatalf("route worker: %s", r.Error)
	}
	qRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: workerConv, Payload: queueOpMsg{Op: "add", Text: "queued-before-kill", Delivery: deliveryQueue, Reply: qRep}}
	if qr := (<-qRep).(queueOpResult); qr.Error != "" {
		t.Fatalf("queue add before kill: %s", qr.Error)
	}

	// Fork MUST be rejected on live child/worker session too!
	fRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: workerConv, Payload: forkReqMsg{Keep: 0, Reply: fRep}}
	if fr := (<-fRep).(forkResult); !strings.Contains(fr.Error, "cannot be forked") {
		t.Fatalf("expected fork_session blocked on swarm worker, got %+v", fr)
	}
	farRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: workerConv, Payload: forkAndResendMsg{TurnID: 1, Text: "x", Reply: farRep}}
	if far := (<-farRep).(forkResendResult); !strings.Contains(far.Error, "cannot be forked") {
		t.Fatalf("expected fork_and_resend blocked on swarm worker, got %+v", far)
	}

	// Kill worker while running!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "builder"}); err != nil {
		t.Fatalf("kill worker: %v", err)
	}

	// Verify finishTurn emitted session_data WITH swarmKilled=true and did NOT promote queued item!
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "session_data" {
			return false
		}
		sess, _ := ev["session"].(map[string]any)
		return sess["id"] == workerConv && sess["swarmKilled"] == true
	})
	time.Sleep(100 * time.Millisecond)
	if turnCount.Load() != 1 {
		t.Fatalf("killed worker promoted queued turn! turnCount=%d, want 1", turnCount.Load())
	}

	// Route killed worker (reloads after passivation) and verify EVERY mutating/turn-starting op is blocked!
	r2 := h.sup.route(workerConv, false)
	if r2.Error != "" {
		t.Fatalf("route killed worker: %s", r2.Error)
	}

	// 1. discard_and_resend
	drRep := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: discardAndResendMsg{TurnID: 1, Text: "retry", Reply: drRep}}
	if dr := (<-drRep).(discardResendResult); !strings.Contains(strings.ToLower(dr.Error), "killed") {
		t.Fatalf("expected discard_and_resend rejected on killed worker, got %+v", dr)
	}

	// 2. truncate_and_run
	trRep := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: truncateAndRunMsg{Keep: 0, Text: "retry", Reply: trRep}}
	if tr := (<-trRep).(truncateRunResult); !strings.Contains(strings.ToLower(tr.Error), "killed") {
		t.Fatalf("expected truncate_and_run rejected on killed worker, got %+v", tr)
	}

	// 3. edit_regenerate
	erRep := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: editRegenerateMsg{Keep: 0, Reply: erRep}}
	if er := (<-erRep).(promptResult); !strings.Contains(strings.ToLower(er.Error), "killed") {
		t.Fatalf("expected edit_regenerate rejected on killed worker, got %+v", er)
	}

	// 4. edit_apply
	eaRep := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: editApplyMsg{Index: 0, Text: "edit", Reply: eaRep}}
	if ea := (<-eaRep).(editApplyResult); !strings.Contains(strings.ToLower(ea.Error), "killed") {
		t.Fatalf("expected edit_apply rejected on killed worker, got %+v", ea)
	}

	// 5. attach_upload
	auRep := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: attachUploadMsg{Name: "a.txt", Data: "aGk=", Reply: auRep}}
	if au := (<-auRep).(attachUploadResult); !strings.Contains(strings.ToLower(au.Error), "killed") {
		t.Fatalf("expected attach_upload rejected on killed worker, got %+v", au)
	}

	// 6. configure_session (must NOT change model!)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: configureMsg{Model: "gpt-5.4", Options: SessionOptions{Mode: "agentic", Access: "full"}}}
	// 7. update_skills (must NOT activate add-on!)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: skillsUpdateMsg{Set: map[string]skills.SessionSkill{"generative_ui_agentic": {Active: true}}}}
	// 8. queue_send_now / queue_interrupt_now / compact_now / slash_reply
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: queueSendNowMsg{QueueID: "any"}}
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: queueInterruptNowMsg{QueueID: "any"}}
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: compactNowMsg{}}
	ackSlash := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: workerConv, Payload: slashReplyMsg{Command: "/help", Reply: "nope", Ack: ackSlash}}
	<-ackSlash

	rec, err := h.swarms.loadSessionRecord(workerConv)
	if err != nil {
		t.Fatalf("load killed worker: %v", err)
	}
	if rec.Model != "claude-sonnet-4-6" {
		t.Fatalf("configure_session mutated killed worker model to %q", rec.Model)
	}
	if rec.Skills["generative_ui_agentic"].Active {
		t.Fatalf("update_skills mutated killed worker skills: %+v", rec.Skills)
	}
	if len(rec.Queue) != 0 {
		t.Fatalf("expected killed worker queue cleared, got %+v", rec.Queue)
	}
	if turnCount.Load() != 1 {
		t.Fatalf("killed worker launched unexpected turn: %d", turnCount.Load())
	}
}

func TestAuditFix_KilledSubagentReadOnlyAndForkBlocked(t *testing.T) {
	workDir := t.TempDir()
	var childTurnCount atomic.Int32
	h := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSubagent {
			childTurnCount.Add(1)
		}
		finishWorkerMsg(env, snap, "done", "")
	})
	parentID := "sess_parent_killed_sa"
	h.createParentSession(parentID, "auto", nil)

	c1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Temp Child",
		Agent:  "general",
		Model:  "claude-sonnet-4-6",
		Prompt: "First run",
	})
	if err != nil {
		t.Fatalf("spawn subagent: %v", err)
	}
	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_finished" {
			return false
		}
		sub, _ := m["subagent"].(SubagentInfo)
		return sub.SessionID == c1.SessionID
	}); !ok {
		t.Fatal("timed out waiting for subagent finish")
	}

	// Kill subagent -> IsKilled becomes true!
	if err := h.subagents.CancelSubagent(context.Background(), parentID, c1.SessionID, true, true); err != nil {
		t.Fatalf("kill subagent: %v", err)
	}
	if !h.subagents.IsKilled(c1.SessionID) {
		t.Fatal("expected subagents.IsKilled(childID) == true after kill")
	}

	// buildSessionData must carry subagentKilled: true!
	evData, errMsg := h.server.buildSessionData(c1.SessionID, "req_sa_killed")
	if errMsg != "" || evData == nil {
		t.Fatalf("buildSessionData failed: %s", errMsg)
	}
	sessMap, _ := evData["session"].(map[string]any)
	if sessMap["subagentKilled"] != true {
		t.Fatalf("expected subagentKilled=true on killed subagent session_data, got %+v", sessMap)
	}

	// Direct prompt, discard_and_resend, configure, update_skills, queue_send_now & fork MUST be rejected!
	r := h.sup.route(c1.SessionID, false)
	if r.Error != "" {
		t.Fatalf("route killed subagent: %s", r.Error)
	}
	pRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: userPromptMsg{Text: "revive", Reply: pRep}}
	if pr := (<-pRep).(promptResult); !strings.Contains(strings.ToLower(pr.Error), "killed") {
		t.Fatalf("expected prompt rejected on killed subagent, got %+v", pr)
	}
	drRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: discardAndResendMsg{TurnID: 1, Text: "retry", Reply: drRep}}
	if dr := (<-drRep).(discardResendResult); !strings.Contains(strings.ToLower(dr.Error), "killed") {
		t.Fatalf("expected discard_and_resend rejected on killed subagent, got %+v", dr)
	}
	fRep := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: forkReqMsg{Keep: 0, Reply: fRep}}
	if fr := (<-fRep).(forkResult); !strings.Contains(fr.Error, "cannot be forked") {
		t.Fatalf("expected fork blocked on subagent, got %+v", fr)
	}
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: configureMsg{Model: "gpt-5.4", Options: SessionOptions{Mode: "agentic", Access: "full"}}}
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: skillsUpdateMsg{Set: map[string]skills.SessionSkill{"generative_ui_agentic": {Active: true}}}}
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: queueSendNowMsg{QueueID: "any"}}
	rr := make(chan any, 1)
	r.Inbox <- Envelope{SessionID: c1.SessionID, Payload: readReqMsg{What: "session", Reply: rr}}
	rd := (<-rr).(readResult)
	saRec := rd.Payload.(*SessionRecord)
	if saRec.Model != "claude-sonnet-4-6" {
		t.Fatalf("configure_session mutated killed subagent model to %q", saRec.Model)
	}
	if saRec.Skills["generative_ui_agentic"].Active {
		t.Fatalf("update_skills mutated killed subagent skills: %+v", saRec.Skills)
	}
	if childTurnCount.Load() != 1 {
		t.Fatalf("killed subagent ran extra turn: %d", childTurnCount.Load())
	}
}

// ============================================================================
// 3. session_content & session_compacted Preserve Child/Worker Assistant Text (P0 #5)
// ============================================================================

func TestAuditFix_TailContentAndCompactionPreserveChildAssistantText(t *testing.T) {
	msgs := []provider.Message{
		{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "audit auth"}}},
		{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "Found 2 issues in auth.go"}}},
	}

	for _, kind := range []string{SessionKindSubagent, SessionKindSwarmWorker} {
		rec := &SessionRecord{
			ID:          "sess_child_" + kind,
			SessionKind: kind,
			Options:     SessionOptions{Mode: "agentic"},
			Messages:    msgs,
			TotalTurns:  1,
			TotalMsgs:   2,
		}
		ev := tailContentEvent("host-1", rec.ID, "session_content", rec, 0, nil)
		sanitized, ok := ev["messages"].([]provider.Message)
		if !ok || len(sanitized) != 2 {
			t.Fatalf("%s: unexpected messages: %+v", kind, ev["messages"])
		}
		if got := extractTestText(sanitized[1]); got != "Found 2 issues in auth.go" {
			t.Fatalf("%s: tailContentEvent stripped child assistant text! got %q", kind, got)
		}

		// Also verify turnBridge.compactionView preserves SessionKind so session_compacted keeps assistant text!
		ag := core.NewAgent(nil, "claude-sonnet-4-6", "sys", nil)
		ag.SetMessages(msgs)
		tb := &turnBridge{
			agent:      ag,
			env:        workerEnv{actorID: rec.ID},
			modelToUse: "claude-sonnet-4-6",
			snap: workerSnapshot{
				options:     SessionOptions{Mode: "agentic"},
				sessionKind: kind,
				totalTurns:  1,
				turnIndex:   1,
			},
		}
		cv := tb.compactionView(nil, provider.Usage{}, nil)
		if cv.SessionKind != kind {
			t.Fatalf("%s: compactionView dropped SessionKind, got %q", kind, cv.SessionKind)
		}
		compEv := tailContentEvent("host-1", rec.ID, "session_compacted", cv, 0, nil)
		compMsgs := compEv["messages"].([]provider.Message)
		if got := extractTestText(compMsgs[1]); got != "Found 2 issues in auth.go" {
			t.Fatalf("%s: session_compacted stripped child assistant text! got %q", kind, got)
		}
	}

	// Main agentic session still strips assistant chatter text.
	mainRec := &SessionRecord{
		ID:          "sess_main_agentic",
		SessionKind: SessionKindMain,
		Options:     SessionOptions{Mode: "agentic"},
		Messages:    msgs,
		TotalTurns:  1,
		TotalMsgs:   2,
	}
	mainEv := tailContentEvent("host-1", mainRec.ID, "session_content", mainRec, 0, nil)
	mainMsgs := mainEv["messages"].([]provider.Message)
	if got := extractTestText(mainMsgs[1]); got != "" {
		t.Fatalf("main agentic session_content leaked assistant text: %q", got)
	}
}

// ============================================================================
// 4. replyAsk: "" Clearing, Deny-with-Feedback Toast Fix, & hostId Hygiene (P1 #9)
// ============================================================================

func TestAuditFix_ReplyAskClearedOnRosterUpdate(t *testing.T) {
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "ok", "")
	})
	coord := h.createCoordinator("sess_coord_replyask")
	ctx := context.Background()

	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "title", Title: "ReplyAsk Test",
	}); err != nil {
		t.Fatalf("set title: %v", err)
	}

	// Coordinator finishes with a question -> replyAsk non-empty in swarm_roster_update.
	h.swarms.OnMemberTurnFinished(coord.ID, coord.ID, 1, true, "", "", "", "Should I proceed with migration?")
	evSet := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_roster_update" && ev["replyAsk"] == "Should I proceed with migration?"
	})
	if evSet == nil {
		t.Fatal("expected swarm_roster_update with non-empty replyAsk")
	}

	// Coordinator starts next turn -> swarm_roster_update MUST explicitly carry replyAsk: "" (not omitted)!
	h.swarms.OnMemberTurnStarted(coord.ID, coord.ID, 2)
	evCleared := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		if ev["type"] != "swarm_roster_update" {
			return false
		}
		val, exists := ev["replyAsk"]
		return exists && val == ""
	})
	if evCleared == nil {
		t.Fatal("expected swarm_roster_update to explicitly emit replyAsk: \"\" when cleared")
	}
}

func TestAuditFix_DenyWithFeedbackNoResolvedErrorAndHostIDStamped(t *testing.T) {
	dataDir := t.TempDir()
	st := newDiskStore(dataDir)
	rec := &SessionRecord{
		ID:      "sess_emit_hygiene",
		CWD:     t.TempDir(),
		Options: SessionOptions{Mode: "agentic", Access: "ask"},
		Status:  "running",
	}
	var mu sync.Mutex
	var emitted []map[string]any
	act := newSessionActor(rec.ID, rec, st, func(ev any) {
		if m, ok := ev.(map[string]any); ok {
			cp := map[string]any{}
			for k, v := range m {
				cp[k] = v
			}
			mu.Lock()
			emitted = append(emitted, cp)
			mu.Unlock()
		}
	}, nil, nil)
	var cfgCell configCell
	cfgCell.store(&DaemonConfig{HostID: "host-xyz"})
	act.supCfg = &cfgCell

	// 1. Central emit stamps hostId when omitted!
	act.emit(map[string]any{"type": "question_request", "sessionId": rec.ID, "questionId": "q1"})
	act.emit(map[string]any{"type": "system_notice", "sessionId": rec.ID, "text": "hello"})
	act.emit(map[string]any{"type": "session_renamed", "sessionId": rec.ID, "title": "T"})

	// 2. Deny with feedback MUST pass feedback in approvalOutcome.reason WITHOUT setting approval_resolved.error!
	waitCh := make(chan approvalOutcome, 1)
	act.state = stateAwaitAppr
	act.pending = &pendingAsk{kind: "approval", id: "call_deny_fb"}
	act.approvalWaiters["call_deny_fb"] = waitCh
	act.onApprovalResponse(approvalResponseMsg{
		ID:       "call_deny_fb",
		Approved: false,
		Decision: "deny",
		Feedback: "use rg instead of grep",
	})

	outcome := <-waitCh
	if outcome.approved || !strings.Contains(outcome.reason, "use rg instead of grep") {
		t.Fatalf("expected denial feedback in outcome.reason, got %+v", outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	foundResolved := false
	for _, ev := range emitted {
		if ev["hostId"] != "host-xyz" {
			t.Fatalf("event %q missing stamped hostId: %+v", ev["type"], ev)
		}
		if ev["type"] == "approval_resolved" && ev["callId"] == "call_deny_fb" {
			foundResolved = true
			if _, hasErr := ev["error"]; hasErr {
				t.Fatalf("deny-with-feedback must NOT populate approval_resolved.error: %+v", ev)
			}
		}
	}
	if !foundResolved {
		t.Fatal("expected approval_resolved event")
	}
}

// ============================================================================
// 5. onTryPark + Concurrent Wake Without 0ms Spin-Storm & Lease Release (P0 #4)
// ============================================================================

func TestAuditFix_TryParkConcurrentWakeNoSpinStormAndDeferredLeaseRelease(t *testing.T) {
	workDir := t.TempDir()
	turn1Entered := make(chan workerSnapshot, 1)
	turn1Release := make(chan struct{})
	turn2Prompt := make(chan string, 1)
	var turns atomic.Int32

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		n := turns.Add(1)
		if n == 1 {
			turn1Entered <- snap
			select {
			case <-turn1Release:
				finishWorkerMsg(env, snap, "first-done", "")
			case <-ctx.Done():
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
			}
			return
		}
		turn2Prompt <- snap.prompt
		finishWorkerMsg(env, snap, "second-done", "")
	})
	coord := h.createCoordinator("sess_coord_spin")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "coder", Brief: "Initial task",
	})
	if err != nil {
		t.Fatalf("add coder: %v", err)
	}
	coderConv := addOut.Details["conversation_id"].(string)
	snap1 := <-turn1Entered

	// Simulate OnNaturalStop (onTryPark) approving park WHILE turn 1 is still running on sessionActor!
	if nudge, done := h.swarms.OnTurnNaturalStop(ctx, coord.ID, coderConv, snap1.swarmLeaseEpoch); !done || nudge != "" {
		t.Fatalf("expected clean park approval, got done=%v nudge=%q", done, nudge)
	}

	// Count roster updates BEFORE posting a wake while sessionActor is still stateRunning!
	rosterCount := func() int {
		h.evMu.Lock()
		defer h.evMu.Unlock()
		n := 0
		for _, ev := range h.events {
			if ev["type"] == "swarm_roster_update" {
				n++
			}
		}
		return n
	}
	beforeRoster := rosterCount()

	// Post a mention for @coder while turn 1 has NOT yet called finishTurn!
	postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@coder urgent follow-up while exiting",
	})
	if err != nil {
		t.Fatalf("post wake: %v", err)
	}
	seq := postOut.Details["seq"].(int)

	// Wait 450ms (past parkingGuardTTL so deferred backoff path is ALSO exercised while turn 1 is still running!).
	time.Sleep(450 * time.Millisecond)
	deltaRoster := rosterCount() - beforeRoster
	if deltaRoster > 12 {
		t.Fatalf("0ms spin-storm detected! got %d swarm_roster_update frames in 450ms (expected <= 12)", deltaRoster)
	}

	// Now let turn 1 finish -> OnMemberTurnFinished MUST wake @coder cleanly into turn 2!
	close(turn1Release)
	select {
	case p := <-turn2Prompt:
		if !strings.Contains(p, fmt.Sprintf("[swarm] new board message #%d", seq)) {
			t.Fatalf("expected wake prompt for #%d, got %q", seq, p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for @coder turn 2 after turn 1 exited")
	}

	h.waitFor(3*time.Second, "coder finishes turn 2 and returns to waiting", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "coder" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Also verify direct swarmWakeDeferredMsg releases a tentative working lease cleanly (no 15m wedge).
	act := h.swarms.getActor(coord.ID)
	h.swarms.OnMemberTurnStarted(coord.ID, coderConv, 99)
	h.waitFor(2*time.Second, "coder working at epoch 99", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "coder" && m.RunState == swarmRunWorking {
				return true
			}
		}
		return false
	})
	if err := sendSwarmActorBounded(act, swarmWakeDeferredMsg{
		Member:     "coder",
		ConvID:     coderConv,
		LeaseEpoch: 99,
		RetryAfter: 250 * time.Millisecond,
	}, 2*time.Second); err != nil {
		t.Fatalf("send swarmWakeDeferredMsg: %v", err)
	}
	h.waitFor(2*time.Second, "deferred wake releases lease back to waiting", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "coder" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
}

// ============================================================================
// 6. Crash-Resume Completeness & Zero-Surprise-LLM-Spend for Swarm Workers (P1 #7)
// ============================================================================

func TestAuditFix_CrashResumeSnapshotAndSwarmWorkerNoAutoResume(t *testing.T) {
	dataDir := t.TempDir()
	st := newDiskStore(dataDir)

	// 1. newResumeSnapshot populates skills, todos, widgets, bgTasks, and swarmLeaseEpoch.
	rec := &SessionRecord{
		ID:          "sess_resume_main",
		CWD:         t.TempDir(),
		Model:       "claude-sonnet-4-6",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		SessionKind: SessionKindMain,
		Skills:      map[string]skills.SessionSkill{"swarm": {Priority: 1, Active: true}},
		Todos:       []tools.TodoItem{{ID: "t1", Text: "check", Status: "pending"}},
		Widgets:     []tools.WidgetFile{{ID: "w1", Source: "export default () => null"}},
		BgTasks:     []BgTask{{ID: "bg1", Status: BgStatusRunning, Label: "go test"}},
	}
	hdr := &walHeader{
		TurnIndex:  3,
		Prompt:     "resume me",
		PromptMeta: map[string]string{"swarm_lease_epoch": "7"},
	}
	snap := newResumeSnapshot(rec, hdr)
	if !snap.skills["swarm"].Active {
		t.Fatalf("newResumeSnapshot dropped skills: %+v", snap.skills)
	}
	if len(snap.todos) != 1 || len(snap.widgets) != 1 || len(snap.bgTasks) != 1 {
		t.Fatalf("newResumeSnapshot dropped todos/widgets/bgTasks: %d/%d/%d", len(snap.todos), len(snap.widgets), len(snap.bgTasks))
	}
	if snap.swarmLeaseEpoch != 7 {
		t.Fatalf("newResumeSnapshot swarmLeaseEpoch = %d, want 7", snap.swarmLeaseEpoch)
	}

	// 2. Swarm worker with uncommitted WAL MUST NOT auto-resume on cold load!
	workerID := "sess_sw_crash_noresume"
	workerRec := &SessionRecord{
		ID:          workerID,
		CWD:         t.TempDir(),
		Model:       "claude-sonnet-4-6",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		SessionKind: SessionKindSwarmWorker,
		SwarmID:     "sess_coord_crash",
		AgentName:   "worker-a",
		AgentRole:   swarmRoleWorker,
		AgentProfile: "swarm_worker",
		Status:      "running",
		TurnSeq:     1,
		Turn:        &TurnActivity{StartedAt: time.Now().UnixMilli(), Status: "running"},
		Messages: []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "brief"}}},
		},
	}
	if err := st.saveSessionSync(workerRec); err != nil {
		t.Fatalf("save worker: %v", err)
	}
	ww, err := st.openWAL(workerID, &walHeader{TurnIndex: 1, StartedAt: time.Now().UnixMilli(), Prompt: "brief"})
	if err != nil {
		t.Fatalf("openWAL: %v", err)
	}
	_ = ww.close()

	if walIsResumable(workerRec, &walHeader{TurnIndex: 1, Prompt: "brief"}) {
		t.Fatal("walIsResumable MUST return false for SessionKindSwarmWorker")
	}
	hRes, wRes := turnResumeCandidate(workerRec, st, workerID)
	if hRes != nil || wRes != nil {
		t.Fatalf("turnResumeCandidate MUST NOT resume SessionKindSwarmWorker: h=%+v w=%v", hRes, wRes)
	}
	if _, statErr := os.Stat(filepath.Join(st.sessionsDir(), workerID+".wal.jsonl")); !os.IsNotExist(statErr) {
		t.Fatalf("expected uncommitted swarm worker WAL discarded on cold inspect, stat err=%v", statErr)
	}
	if workerRec.Status != "idle" {
		t.Fatalf("expected crashed swarm worker marked idle after WAL discard, got %q", workerRec.Status)
	}
}

// ============================================================================
// 7. startSeededTurn Lifecycle Notifications & Model DisplayName Sync (P1 #6, P2 #11)
// ============================================================================

func TestAuditFix_StartSeededTurnNotifiesSwarmAndModelDisplayNameSync(t *testing.T) {
	workDir := t.TempDir()
	seededStarted := make(chan struct{}, 1)
	seededRelease := make(chan struct{})
	var turns atomic.Int32

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		n := turns.Add(1)
		if n == 1 {
			// Persist turn 1 user+assistant messages so discard_and_resend has turn 1 to re-run!
			env.inbox <- Envelope{
				Payload: walAppendMsg{ev: walMsgEvent(provider.Message{
					ID: "u1", Role: provider.RoleUser, TurnIndex: snap.turnIndex,
					Content: []provider.Content{provider.TextBlock{Text: snap.prompt}},
				})},
				Epoch: snap.epoch,
			}
			finishWorkerMsg(env, snap, "first-reply", "")
			return
		}
		select {
		case seededStarted <- struct{}{}:
		default:
		}
		select {
		case <-seededRelease:
			finishWorkerMsg(env, snap, "second-reply", "")
		case <-ctx.Done():
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
		}
	})
	defer close(seededRelease)

	h.swarms.models.testModelsFn = func(ctx context.Context) ([]swarmModelEntry, error) {
		return []swarmModelEntry{
			{ID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
			{ID: "gpt-5.4", DisplayName: "GPT 5.4"},
		}, nil
	}

	coord := h.createCoordinator("sess_coord_seeded")
	ctx := context.Background()
	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "editor", Brief: "Initial brief", Model: "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)
	h.waitFor(5*time.Second, "worker finishes turn 1 and parks waiting", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "editor" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Trigger direct configure_session -> verify DesiredModel, AppliedModel, and ModelDisplayName all update!
	r := h.sup.route(workerConv, false)
	if r.Error != "" {
		t.Fatalf("route worker: %s", r.Error)
	}
	r.Inbox <- Envelope{
		SessionID: workerConv,
		Payload:   configureMsg{Model: "gpt-5.4", Options: SessionOptions{Mode: "agentic", Access: "auto"}},
	}
	h.waitFor(3*time.Second, "worker model & displayName synced", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "editor" && m.Model == "gpt-5.4" && m.ModelDisplayName == "GPT 5.4" {
				return true
			}
		}
		return false
	})
	diskState, err := loadSwarmDiskState(swarmStatePath(h.swarms.rootDir(), coord.ID))
	if err != nil {
		t.Fatalf("load disk state: %v", err)
	}
	if diskState.Members["editor"].DesiredModel != "gpt-5.4" || diskState.Members["editor"].AppliedModel != "gpt-5.4" {
		t.Fatalf("expected DesiredModel & AppliedModel updated to gpt-5.4, got %+v", diskState.Members["editor"])
	}

	// Trigger discard_and_resend (uses startSeededTurn!) -> swarm member MUST transition to working while running!
	drRep := make(chan any, 1)
	r.Inbox <- Envelope{
		SessionID: workerConv,
		Payload:   discardAndResendMsg{TurnID: 1, Text: "edited brief", Reply: drRep},
	}
	if dr := (<-drRep).(discardResendResult); dr.Error != "" {
		t.Fatalf("discard_and_resend failed: %s", dr.Error)
	}
	<-seededStarted
	h.waitFor(3*time.Second, "startSeededTurn notifies swarm member working", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range s.Members {
			if m.Name == "editor" && m.RunState == swarmRunWorking {
				return true
			}
		}
		return false
	})
}

