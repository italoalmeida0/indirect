package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/searchindex"
	"indirect/indirect-code-daemon/packages/skills"
)

type subagentTestHarness struct {
	t         *testing.T
	dataDir   string
	workDir   string
	cfg       configCell
	ws        *wsActor
	bg        *bgSupervisor
	sup       *sessionSupervisor
	subagents *subagentSupervisor
	admin     *sessionAdmin
	server    *wsServer
	wg        sync.WaitGroup

	evMu   sync.Mutex
	events []map[string]any
	evSig  chan struct{}
}

func newSubagentTestHarness(t *testing.T, workDir string, workerFn func(snap workerSnapshot, env workerEnv, ctx context.Context)) *subagentTestHarness {
	t.Helper()
	dataDir := t.TempDir()
	builtins, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin skills: %v", errs)
	}
	prevReg := skillRegistry()
	t.Cleanup(func() { swapSkillRegistry(prevReg) })
	swapSkillRegistry(&skillStore{list: builtins})

	h := &subagentTestHarness{
		t:       t,
		dataDir: dataDir,
		workDir: workDir,
		evSig:   make(chan struct{}, 1),
	}
	dcfg := defaultConfig()
	dcfg.HostID = "host_test"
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
	h.subagents = newSubagentSupervisor(dataDir, &h.cfg, h.sup, h.bg)
	h.sup.subagents = h.subagents

	emitTo := func(ev any) { h.ws.emit(ev) }
	notifyTo := func(string) {}
	hostOf := func() string { return "host_test" }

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
	h.subagents.emit = emitTo
	h.subagents.notify = notifyTo
	h.subagents.hostID = hostOf

	h.admin = &sessionAdmin{
		dataDir:   dataDir,
		route:     h.sup.route,
		purge:     h.sup.purge,
		bg:        h.bg,
		subagents: h.subagents,
		cfg:       &h.cfg,
		emit:      emitTo,
		onEvent:   notifyTo,
		search:    h.sup.searchRef(),
	}
	h.server = newWSServer(dataDir, &h.cfg, h.sup, h.bg, nil, h.admin, h.ws)
	h.server.subagents = h.subagents
	h.sup.onPurge = h.server.deleteLane

	for _, child := range []interface{ run(*sync.WaitGroup) }{h.ws, h.bg, h.subagents, h.sup} {
		h.wg.Add(1)
		go child.run(&h.wg)
	}
	t.Cleanup(func() {
		h.server.waitForLanes()
		h.subagents.control <- shutdownMsg{}
		h.bg.control <- shutdownMsg{}
		h.sup.control <- shutdownMsg{}
		h.ws.control <- shutdownMsg{}
		h.wg.Wait()
	})
	return h
}

func (h *subagentTestHarness) createParentSession(id, access string, extraSkills map[string]skills.SessionSkill) *SessionRecord {
	h.t.Helper()
	now := time.Now().UnixMilli()
	skMap := map[string]skills.SessionSkill{
		"build":     {Priority: 1, Active: true},
		"subagents": {Priority: 2, Active: true},
	}
	for k, v := range extraSkills {
		skMap[k] = v
	}
	rec := &SessionRecord{
		ID:          id,
		CWD:         h.workDir,
		Title:       "Parent Session",
		TitleSource: "manual",
		Model:       "claude-sonnet-4-6",
		Status:      "idle",
		Jailed:      access != "full",
		CreatedAt:   now,
		UpdatedAt:   now,
		Options: SessionOptions{
			Mode:   "agentic",
			Effort: "medium",
			Access: access,
		},
		Skills: skMap,
	}
	st := newDiskStore(h.dataDir)
	if err := st.writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		h.t.Fatalf("create parent meta: %v", err)
	}
	if eng := h.sup.searchRef(); eng != nil {
		_ = eng.UpdateSessionMeta(rec.ID, rec.Title, rec.CWD, rec.UpdatedAt)
	}
	return rec
}

func (h *subagentTestHarness) waitEvent(timeout time.Duration, pred func(map[string]any) bool) (map[string]any, bool) {
	deadline := time.Now().Add(timeout)
	for {
		h.evMu.Lock()
		for _, ev := range h.events {
			if pred(ev) {
				h.evMu.Unlock()
				return ev, true
			}
		}
		h.evMu.Unlock()
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, false
		}
		select {
		case <-h.evSig:
		case <-time.After(min(rem, 25*time.Millisecond)):
		}
	}
}

func (h *subagentTestHarness) countEvents(pred func(map[string]any) bool) int {
	h.evMu.Lock()
	defer h.evMu.Unlock()
	n := 0
	for _, ev := range h.events {
		if pred(ev) {
			n++
		}
	}
	return n
}

func (h *subagentTestHarness) readSessionRecord(sid string) *SessionRecord {
	res := h.sup.route(sid, true)
	if res.Error != "" {
		return nil
	}
	rr := make(chan any, 1)
	res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}
	r := <-rr
	rd, ok := r.(readResult)
	if !ok || rd.Error != "" {
		return nil
	}
	rec, _ := rd.Payload.(*SessionRecord)
	return rec
}

func TestSubagentsSkillGatingAndModes(t *testing.T) {
	builtins, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin parse errors: %v", errs)
	}
	prev := skillRegistry()
	defer swapSkillRegistry(prev)
	swapSkillRegistry(&skillStore{list: builtins})

	// 1. Default build session: subagents is discoverable and auto-activatable (usable: "yolo"), tools NOT granted yet.
	buildSel := map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}}
	effBefore, err := skillRegistry().resolveSession(buildSel, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	if !effBefore.Listed["subagents"] {
		t.Fatalf("expected 'subagents' listed in build mode: %+v", effBefore.Listed)
	}
	if verdict, reason := useSkillUsableGateForSessionWithStore(builtins, buildSel, "agentic", SessionKindMain, json.RawMessage(`{"name":"subagents"}`)); verdict != "approve" {
		t.Fatalf("expected subagents to auto-activate (approve), got verdict=%q reason=%q", verdict, reason)
	}
	for _, hidden := range []string{"subagent_general", "subagent_explore"} {
		if effBefore.Listed[hidden] {
			t.Fatalf("internal profile %q must never be listed in use_skill", hidden)
		}
	}
	for _, toolName := range []string{"invoke_subagent", "send_message", "await_subagents", "manage_subagents"} {
		if effBefore.ToolDecision(toolName) != skills.PolicyDeny {
			t.Fatalf("expected %s denied before subagents activation, got %v", toolName, effBefore.ToolDecision(toolName))
		}
	}

	// 2. Activating subagents grants all 4 tools as yolo in agentic mode.
	afterSel := map[string]skills.SessionSkill{
		"build":     {Priority: 1, Active: true},
		"subagents": {Priority: 2, Active: true},
	}
	effAfter, err := skillRegistry().resolveSession(afterSel, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	for _, toolName := range []string{"invoke_subagent", "send_message", "await_subagents", "manage_subagents"} {
		if effAfter.ToolDecision(toolName) != skills.PolicyYolo {
			t.Fatalf("expected %s yolo after subagents activation, got %v", toolName, effAfter.ToolDecision(toolName))
		}
	}

	// 3. Talk mode: hidden from use_skill and blocked by modeToolRestriction.
	talkSel := map[string]skills.SessionSkill{"talk": {Priority: 1, Active: true}}
	effTalk, err := skillRegistry().resolveSession(talkSel, "talk")
	if err != nil {
		t.Fatal(err)
	}
	if effTalk.Listed["subagents"] {
		t.Fatal("subagents must not be listed in talk mode")
	}
	for _, toolName := range []string{"invoke_subagent", "send_message", "await_subagents", "manage_subagents"} {
		if reason := modeToolRestriction("talk", toolName); reason == "" {
			t.Fatalf("expected talk mode to restrict %s", toolName)
		}
	}

	// 4. Internal profiles resolve ONLY with AllowInternalNever: true.
	genSel := map[string]skills.SessionSkill{"subagent_general": {Priority: 1, Active: true}}
	effPub, err := skills.Resolve(builtins, genSel, "agentic")
	if err != nil {
		t.Fatal(err)
	}
	if effPub.ToolDecision("read") != skills.PolicyDeny {
		t.Fatalf("public Resolve must ignore usable:'never' subagent_general, got read=%v", effPub.ToolDecision("read"))
	}
	effInt, err := skills.ResolveWithOptions(builtins, genSel, "agentic", skills.ResolveOptions{AllowInternalNever: true})
	if err != nil {
		t.Fatal(err)
	}
	if effInt.ToolDecision("read") != skills.PolicyAsk || effInt.ToolDecision("question") != skills.PolicyDeny {
		t.Fatalf("internal ResolveWithOptions failed for subagent_general: read=%v question=%v", effInt.ToolDecision("read"), effInt.ToolDecision("question"))
	}
}

func TestSubagentAsyncSpawnAwaitContinuationAndDepthCap(t *testing.T) {
	workDir := t.TempDir()
	var mu sync.Mutex
	gates := map[string]chan string{}
	getGate := func(sid string) chan string {
		mu.Lock()
		defer mu.Unlock()
		ch := gates[sid]
		if ch == nil {
			ch = make(chan string, 2)
			gates[sid] = ch
		}
		return ch
	}

	var parentWakeSeen sync.Map
	h := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == "" {
			// Parent wake-up turn from outbox notice: verify meta and complete cleanly.
			if snap.promptMeta["subagent_delivery"] == "true" {
				parentWakeSeen.Store(snap.promptMeta["subagent_session_id"], snap.prompt)
			}
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			return
		}
		// Child turn: emit one tool step then wait on per-child gate.
		if env.subagents != nil {
			env.subagents.OnChildToolStart(env.actorID, "read", json.RawMessage(`{"path":"auth.ts"}`))
		}
		// Also emit raw agent_event (must be suppressed while unsubscribed!).
		env.emit(map[string]any{
			"type":      "agent_event",
			"hostId":    "host_test",
			"sessionId": env.actorID,
			"event":     map[string]any{"type": "text_delta", "delta": "secret unsubscribed delta"},
		})
		gate := getGate(env.actorID)
		select {
		case answer := <-gate:
			if env.subagents != nil {
				env.subagents.OnChildToolResult(env.actorID, "read", false)
			}
			asst := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleAssistant,
				TurnIndex: snap.turnIndex,
				Content:   []provider.Content{provider.TextBlock{Text: answer}},
			}
			env.inbox <- Envelope{Payload: walAppendMsg{ev: walMsgEvent(asst)}, Epoch: snap.epoch}
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
		case <-ctx.Done():
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
		}
	})

	parentID := "sess_parent_main"
	h.createParentSession(parentID, "auto", nil)

	// 1. Async parallel fan-out: spawn 2 subagents immediately.
	h1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Auth Auditor",
		Agent:  "explore",
		Prompt: "Audit auth.ts",
	})
	if err != nil {
		t.Fatalf("spawn child 1: %v", err)
	}
	h2, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Parser Fix",
		Agent:  "general",
		Prompt: "Fix parser bug",
	})
	if err != nil {
		t.Fatalf("spawn child 2: %v", err)
	}
	if h1.Status != "running" || h2.Status != "running" || h1.Depth != 1 || h2.Depth != 1 {
		t.Fatalf("unexpected handles: h1=%+v h2=%+v", h1, h2)
	}

	// Wait for subagent_registered events.
	if _, ok := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_registered" || m["sessionId"] != parentID {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == h2.SessionID
	}); !ok {
		t.Fatal("expected subagent_registered event for child 2")
	}

	// Verify unsubscribed child agent_event was suppressed!
	if n := h.countEvents(func(m map[string]any) bool {
		return m["type"] == "agent_event" && (m["sessionId"] == h1.SessionID || m["sessionId"] == h2.SessionID)
	}); n != 0 {
		t.Fatalf("expected 0 raw agent_event frames for unsubscribed children, got %d", n)
	}

	// Verify mirrorSummaries omits both children AND projects subagentCount rollup on parent!
	summaries, err := h.sup.mirrorSummaries()
	if err != nil {
		t.Fatalf("mirrorSummaries: %v", err)
	}
	if len(summaries) != 1 || summaries[0]["id"] != parentID {
		t.Fatalf("expected only parent session in mirrorSummaries, got %+v", summaries)
	}
	rollup, ok := summaries[0]["subagentCount"].(*SubagentRollup)
	if !ok || rollup == nil || rollup.Running != 2 || rollup.Total != 2 || rollup.NeedsYou != 0 {
		t.Fatalf("expected subagentCount={running:2,total:2,needsYou:0}, got %+v", summaries[0]["subagentCount"])
	}

	// Verify session_data hydration carries subagents on both ev["subagents"] and session["subagents"].
	sd, errMsg := h.server.buildSessionData(parentID, "req_1")
	if sd == nil || errMsg != "" {
		t.Fatalf("buildSessionData failed: %s", errMsg)
	}
	topSubs, _ := sd["subagents"].([]SubagentInfo)
	sessMap, _ := sd["session"].(map[string]any)
	nestedSubs, _ := sessMap["subagents"].([]SubagentInfo)
	if len(topSubs) != 2 || len(nestedSubs) != 2 {
		t.Fatalf("expected 2 hydrated subagents on session_data, got top=%d nested=%d", len(topSubs), len(nestedSubs))
	}

	// Verify explore child is read-only.
	child1Rec := h.readSessionRecord(h1.SessionID)
	if child1Rec == nil || !isReadOnlySubagent(child1Rec) || child1Rec.AgentProfile != "subagent_explore" {
		t.Fatalf("expected explore child to be read-only with subagent_explore, got %+v", child1Rec)
	}

	// Verify searchindex excluded children.
	if eng := h.sup.searchRef(); eng != nil {
		res, _ := eng.Search(context.Background(), searchindex.Query{Text: "Auth Auditor", Limit: 10})
		for _, hit := range res {
			if hit.SessionID == h1.SessionID || hit.SessionID == h2.SessionID {
				t.Fatalf("child session %s leaked into searchindex!", hit.SessionID)
			}
		}
	}

	// 2. Depth cap: depth-1 general child CAN spawn depth-2 grandchild; depth-2 CANNOT spawn depth-3.
	g1, err := h.subagents.InvokeSubagent(context.Background(), h2.SessionID, tools.SubagentSpawnRequest{
		Role:   "Grandchild Helper",
		Agent:  "explore",
		Prompt: "Read helper",
	})
	if err != nil {
		t.Fatalf("expected depth-1 to spawn depth-2 grandchild, got error: %v", err)
	}
	if g1.Depth != 2 {
		t.Fatalf("expected grandchild depth=2, got %d", g1.Depth)
	}
	if _, err := h.subagents.InvokeSubagent(context.Background(), g1.SessionID, tools.SubagentSpawnRequest{
		Role:   "Too Deep",
		Agent:  "explore",
		Prompt: "Should fail",
	}); err == nil || !strings.Contains(err.Error(), "depth limit") {
		t.Fatalf("expected depth-3 spawn to fail with depth limit error, got %v", err)
	}
	// Release grandchild so h2 can finish cleanly later.
	getGate(g1.SessionID) <- "grandchild findings"

	// 3. Await with waitFor="any": release child 1 while child 2 still runs.
	awaitDone := make(chan tools.SubagentAwaitResult, 1)
	go func() {
		res, aerr := h.subagents.AwaitSubagents(context.Background(), parentID, nil, "any", 5*time.Second, nil)
		if aerr != nil {
			t.Errorf("AwaitSubagents(any): %v", aerr)
		}
		awaitDone <- res
	}()
	time.Sleep(40 * time.Millisecond)
	getGate(h1.SessionID) <- "auth audit clean: no critical issues"
	anyRes := <-awaitDone
	if anyRes.Condition != "settled" {
		t.Fatalf("expected AwaitSubagents(any) settled, got %+v", anyRes)
	}

	// Verify reactive parent delivery received child 1's notice with subagent_delivery meta!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := parentWakeSeen.Load(h1.SessionID); ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v, ok := parentWakeSeen.Load(h1.SessionID); !ok || !strings.Contains(v.(string), "auth audit clean") {
		t.Fatalf("expected parent reactive delivery for child 1, got ok=%v val=%v", ok, v)
	}

	// Verify compaction snapshot retains both active child 2 and finished child 1.
	compSnap := h.subagents.FormatCompactionSnapshot(parentID)
	if !strings.Contains(compSnap, "<subagents>") || !strings.Contains(compSnap, h1.SessionID) || !strings.Contains(compSnap, h2.SessionID) {
		t.Fatalf("unexpected compaction snapshot: %q", compSnap)
	}

	// 4. Finish child 2 and verify AwaitSubagents(all) settles immediately.
	getGate(h2.SessionID) <- "parser fix complete"
	allRes, err := h.subagents.AwaitSubagents(context.Background(), parentID, nil, "all", 5*time.Second, nil)
	if err != nil || allRes.Condition != "settled" {
		t.Fatalf("expected AwaitSubagents(all) settled, got err=%v res=%+v", err, allRes)
	}

	// 5. Continuation via sessionId on direct child works; foreign parent is rejected!
	if _, err := h.subagents.SendSubagentMessage(context.Background(), "sess_foreign", h1.SessionID, "hijack"); err == nil {
		t.Fatal("expected foreign parent send_message to be rejected")
	}
	contHandle, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		SessionID: h1.SessionID,
		Prompt:    "Also check session cookies",
	})
	if err != nil || !contHandle.Continued || contHandle.SessionID != h1.SessionID {
		t.Fatalf("expected continuation of child 1, got err=%v handle=%+v", err, contHandle)
	}
	getGate(h1.SessionID) <- "cookies are HttpOnly"
	if _, ok := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_finished" || m["sessionId"] != parentID {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == h1.SessionID && strings.Contains(sa.Summary, "HttpOnly")
	}); !ok {
		t.Fatal("expected continued child 1 to finish with updated summary")
	}
}

func TestSubagentQuiescenceHolding(t *testing.T) {
	workDir := t.TempDir()
	childFinishGate := make(chan struct{})
	childErrGate := make(chan struct{})

	h := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == "" {
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			return
		}
		if snap.prompt == "hold-me" {
			<-childFinishGate
			asst := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleAssistant,
				TurnIndex: snap.turnIndex,
				Content:   []provider.Content{provider.TextBlock{Text: "done after bg"}},
			}
			env.inbox <- Envelope{Payload: walAppendMsg{ev: walMsgEvent(asst)}, Epoch: snap.epoch}
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			return
		}
		<-childErrGate
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, err: "boom"}, Epoch: snap.epoch}
	})

	parentID := "sess_parent_q"
	h.createParentSession(parentID, "auto", nil)

	cHold, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Bg Worker",
		Agent:  "general",
		Prompt: "hold-me",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Register a running bgSup job owned by child cHold.
	regReply := make(chan any, 1)
	h.bg.inbox <- Envelope{Payload: bgRegisterMsg{
		Kind:      "bash",
		SessionID: cHold.SessionID,
		Label:     "long test",
		Command:   "go test ./...",
		Reply:     regReply,
	}}
	jobID := (<-regReply).(bgRegisterResult).JobID

	// Finish child turn while its bg job is still running: must enter "waiting", NOT "done"!
	close(childFinishGate)
	if _, ok := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_update" || m["sessionId"] != parentID {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == cHold.SessionID && sa.Status == "waiting"
	}); !ok {
		t.Fatal("expected child to transition to 'waiting' while its bgSup job runs")
	}
	if n := h.countEvents(func(m map[string]any) bool {
		if m["type"] != "subagent_finished" {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == cHold.SessionID
	}); n != 0 {
		t.Fatalf("expected completion notice to be held while bg job runs, got %d finished events", n)
	}

	// Cancel the child's bg job silently (so no wake-up turn fires on child) -> child settles to "done"!
	cancelReply := make(chan any, 1)
	h.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: jobID, By: "", Reply: cancelReply}}
	<-cancelReply

	if _, ok := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_finished" || m["sessionId"] != parentID {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == cHold.SessionID && sa.Status == "done" && sa.Summary == "done after bg"
	}); !ok {
		t.Fatal("expected child to finalize to 'done' once its bgSup job finished")
	}

	// Failed child MUST report immediately even while it has a running bg job!
	cErr, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Failing Worker",
		Agent:  "general",
		Prompt: "fail-fast",
	})
	if err != nil {
		t.Fatal(err)
	}
	regReply2 := make(chan any, 1)
	h.bg.inbox <- Envelope{Payload: bgRegisterMsg{
		Kind:      "bash",
		SessionID: cErr.SessionID,
		Label:     "orphan bg",
		Reply:     regReply2,
	}}
	jobID2 := (<-regReply2).(bgRegisterResult).JobID
	defer func() {
		cr := make(chan any, 1)
		h.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: jobID2, By: "", Reply: cr}}
		<-cr
	}()

	close(childErrGate)
	if _, ok := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_finished" || m["sessionId"] != parentID {
			return false
		}
		sa, _ := m["subagent"].(SubagentInfo)
		return sa.SessionID == cErr.SessionID && sa.Status == "error" && sa.Error == "boom"
	}); !ok {
		t.Fatal("expected failed child to report immediately without quiescence holding")
	}
}

func TestSubagentApprovalRoutingAndSiblingGrantFanUp(t *testing.T) {
	workDir := t.TempDir()
	var approvedMu sync.Mutex
	approvedByChild := map[string]bool{}

	h := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == "" {
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			return
		}
		// Both children trigger an interactive tool approval for `bash` under Access:"ask".
		reply := make(chan approvalOutcome, 1)
		env.inbox <- Envelope{
			Epoch: snap.epoch,
			Payload: workerApprovalReqMsg{
				gen:    snap.gen,
				id:     "call_" + env.actorID,
				callID: "call_" + env.actorID,
				tool:   "bash",
				args:   json.RawMessage(`{"command":"echo hi"}`),
				reply:  reply,
			},
		}
		select {
		case out := <-reply:
			approvedMu.Lock()
			approvedByChild[env.actorID] = out.approved
			approvedMu.Unlock()
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
		case <-ctx.Done():
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
		}
	})

	parentID := "sess_parent_appr"
	h.createParentSession(parentID, "ask", nil)

	c1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Sibling One",
		Agent:  "general",
		Prompt: "run bash 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Sibling Two",
		Agent:  "general",
		Prompt: "run bash 2",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for BOTH tool_approval_request frames (unsubscribed children MUST still emit approvals!).
	ev1, ok1 := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "tool_approval_request" && m["sessionId"] == c1.SessionID
	})
	ev2, ok2 := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "tool_approval_request" && m["sessionId"] == c2.SessionID
	})
	if !ok1 || !ok2 {
		t.Fatalf("expected tool_approval_request for both children: ok1=%v ok2=%v", ok1, ok2)
	}
	// Verify additive wire contract fields!
	if ev1["parentSessionId"] != parentID || ev1["rootSessionId"] != parentID || ev1["agentName"] != "Sibling One" || ev1["agentRole"] != "general" || ev1["source"] != "subagent" {
		t.Fatalf("tool_approval_request missing additive subagent fields: %+v", ev1)
	}
	if ev2["parentSessionId"] != parentID || ev2["agentName"] != "Sibling Two" || ev2["source"] != "subagent" {
		t.Fatalf("sibling 2 approval missing additive fields: %+v", ev2)
	}

	// Wait until rollup reflects needsYou == 2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r := h.subagents.RollupForParent(parentID); r != nil && r.NeedsYou == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if r := h.subagents.RollupForParent(parentID); r == nil || r.NeedsYou != 2 {
		t.Fatalf("expected parent rollup needsYou=2, got %+v", r)
	}

	// Approve ONLY Sibling 1 with decision="session" -> must fan up to parent AND auto-resolve Sibling 2!
	r1 := h.sup.route(c1.SessionID, false)
	r1.Inbox <- Envelope{
		SessionID: c1.SessionID,
		Payload: approvalResponseMsg{
			ID:       "call_" + c1.SessionID,
			Approved: true,
			Decision: "session",
		},
	}

	// Sibling 2 must auto-resolve WITHOUT receiving any direct approvalResponseMsg!
	if _, ok := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "approval_resolved" && m["sessionId"] == c2.SessionID && m["approved"] == true
	}); !ok {
		t.Fatal("expected sibling 2 pending approval to auto-resolve via session grant fan-up")
	}

	// Verify parent SessionGrants received the fanned-up rule!
	deadline = time.Now().Add(2 * time.Second)
	var parentGrants []tools.PermissionRule
	for time.Now().Before(deadline) {
		if pRec := h.readSessionRecord(parentID); pRec != nil && len(pRec.SessionGrants) > 0 {
			parentGrants = pRec.SessionGrants
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(parentGrants) == 0 {
		t.Fatal("expected validated session grant to fan up into parent SessionGrants")
	}
	approvedMu.Lock()
	c1OK, c2OK := approvedByChild[c1.SessionID], approvedByChild[c2.SessionID]
	approvedMu.Unlock()
	if !c1OK || !c2OK {
		t.Fatalf("expected both children approved, got c1=%v c2=%v", c1OK, c2OK)
	}
}

func TestSubagentWSSubscriptionAndActions(t *testing.T) {
	repoDir, _ := initTestGitRepo(t)
	prevOverride := workspaceBaseDirOverride
	workspaceBaseDirOverride = filepath.Join(t.TempDir(), "ic-sw")
	defer func() { workspaceBaseDirOverride = prevOverride }()

	emitTrigger := make(chan string, 4)
	release := make(chan struct{})

	h := newSubagentTestHarness(t, repoDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == "" {
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			return
		}
		for {
			select {
			case tag := <-emitTrigger:
				env.emit(map[string]any{
					"type":      "agent_event",
					"hostId":    "host_test",
					"sessionId": env.actorID,
					"event":     map[string]any{"type": "text_delta", "delta": tag},
				})
			case <-release:
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
				return
			case <-ctx.Done():
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
				return
			}
		}
	})

	parentID := "sess_parent_ws"
	h.createParentSession(parentID, "auto", nil)

	c1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:      "Worktree Editor",
		Agent:     "general",
		Workspace: WorkspaceModeShare,
		Prompt:    "Edit in share worktree",
	})
	if err != nil {
		t.Fatalf("spawn share child: %v", err)
	}
	if c1.WorkspaceMode != WorkspaceModeShare {
		t.Fatalf("expected share mode, got %q", c1.WorkspaceMode)
	}
	if _, err := os.Stat(c1.WorkspacePath); err != nil {
		t.Fatalf("expected share worktree dir to exist: %v", err)
	}

	// 1. Unsubscribed -> agent_event suppressed.
	emitTrigger <- "hidden_1"
	time.Sleep(80 * time.Millisecond)
	if n := h.countEvents(func(m map[string]any) bool {
		ev, _ := m["event"].(map[string]any)
		return m["type"] == "agent_event" && ev["delta"] == "hidden_1"
	}); n != 0 {
		t.Fatalf("expected hidden_1 to be suppressed while unsubscribed, got %d", n)
	}

	// 2. Subscribe -> agent_event arrives AND carries parentSessionId + sessionKind.
	subRaw, _ := json.Marshal(map[string]any{"type": "subscribe_session", "sessionId": c1.SessionID})
	h.server.dispatch(subRaw)
	emitTrigger <- "visible_1"
	evVis, ok := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		ev, _ := m["event"].(map[string]any)
		return m["type"] == "agent_event" && m["sessionId"] == c1.SessionID && ev["delta"] == "visible_1"
	})
	if !ok {
		t.Fatal("expected visible_1 after subscribe_session")
	}
	if evVis["parentSessionId"] != parentID || evVis["sessionKind"] != SessionKindSubagent {
		t.Fatalf("subscribed child event missing push-suppression tags: %+v", evVis)
	}

	// 3. Unsubscribe -> suppressed again.
	unsubRaw, _ := json.Marshal(map[string]any{"type": "unsubscribe_session", "sessionId": c1.SessionID})
	h.server.dispatch(unsubRaw)
	emitTrigger <- "hidden_2"
	time.Sleep(80 * time.Millisecond)
	if n := h.countEvents(func(m map[string]any) bool {
		ev, _ := m["event"].(map[string]any)
		return m["type"] == "agent_event" && ev["delta"] == "hidden_2"
	}); n != 0 {
		t.Fatalf("expected hidden_2 suppressed after unsubscribe_session, got %d", n)
	}

	// 4. WS cancel_subagent with kill=true cancels child AND removes isolated worktree!
	killRaw, _ := json.Marshal(map[string]any{
		"type":           "cancel_subagent",
		"sessionId":      parentID,
		"childSessionId": c1.SessionID,
		"kill":           true,
		"requestId":      "req_kill_1",
	})
	h.server.dispatch(killRaw)
	resEv, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		return m["type"] == "subagent_action_result" && m["requestId"] == "req_kill_1"
	})
	if !ok || resEv["ok"] != true {
		t.Fatalf("expected subagent_action_result ok=true, got ok=%v ev=%+v", ok, resEv)
	}
	if _, err := os.Stat(c1.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("expected isolated share worktree to be removed on kill=true, stat err=%v", err)
	}
	close(release)
}

func TestSubagentParentFirstRecursivePurge(t *testing.T) {
	repoDir, _ := initTestGitRepo(t)
	prevOverride := workspaceBaseDirOverride
	workspaceBaseDirOverride = filepath.Join(t.TempDir(), "ic-sw")
	defer func() { workspaceBaseDirOverride = prevOverride }()

	h := newSubagentTestHarness(t, repoDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		<-ctx.Done()
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
	})

	parentID := "sess_parent_purge"
	h.createParentSession(parentID, "auto", nil)

	c1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:      "Share Child",
		Agent:     "general",
		Workspace: WorkspaceModeShare,
		Prompt:    "Work in share worktree",
	})
	if err != nil {
		t.Fatalf("spawn child: %v", err)
	}
	g1, err := h.subagents.InvokeSubagent(context.Background(), c1.SessionID, tools.SubagentSpawnRequest{
		Role:   "Nested Grandchild",
		Agent:  "explore",
		Prompt: "Explore",
	})
	if err != nil {
		t.Fatalf("spawn grandchild: %v", err)
	}

	// Write a pending outbox file for parent to verify purge drops it cleanly.
	outboxPath := h.subagents.outboxPath(parentID)
	_ = os.MkdirAll(filepath.Dir(outboxPath), 0o700)
	_ = os.WriteFile(outboxPath, []byte(`[{"id":"san_stale","childSessionId":"`+c1.SessionID+`","parentSessionId":"`+parentID+`"}]`), 0o600)

	if err := h.admin.purgeSession(parentID); err != nil {
		t.Fatalf("purgeSession(parent): %v", err)
	}

	// Parent, child, grandchild must all be purged + tombstoned.
	st := newDiskStore(h.dataDir)
	for _, sid := range []string{parentID, c1.SessionID, g1.SessionID} {
		if !sessionPurged(h.dataDir, sid) {
			t.Fatalf("expected session %s to be tombstoned after parent purge", sid)
		}
		if st.v2.HasV2Session(sid) {
			t.Fatalf("expected v2 disk files removed for %s", sid)
		}
	}
	if _, err := os.Stat(outboxPath); !os.IsNotExist(err) {
		t.Fatalf("expected parent subagent_outbox.json removed, stat err=%v", err)
	}
	if _, err := os.Stat(c1.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("expected child share worktree cleaned up on parent purge, stat err=%v", err)
	}
	if subs := h.subagents.SubagentsForSession(parentID); len(subs) != 0 {
		t.Fatalf("expected 0 remaining subagents for purged parent, got %+v", subs)
	}
}

func TestSubagentFullScreenDirectInteractModelAndSkills(t *testing.T) {
	workDir := t.TempDir()
	var turnMu sync.Mutex
	var prompts []string
	h := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		turnMu.Lock()
		prompts = append(prompts, snap.prompt)
		turnMu.Unlock()
		finishWorkerMsg(env, snap, "", "")
	})

	parentID := "sess_parent_fullscreen"
	h.createParentSession(parentID, "auto", nil)
	// Seed host lastSelection so we verify child configure_session never overwrites it.
	if err := h.server.rememberSelection("claude-sonnet-4-6", SessionOptions{Effort: "medium", Mode: "agentic", Access: "auto"}); err != nil {
		t.Fatalf("rememberSelection: %v", err)
	}

	c1, err := h.subagents.InvokeSubagent(context.Background(), parentID, tools.SubagentSpawnRequest{
		Role:   "Auth Auditor",
		Agent:  "explore",
		Model:  "claude-sonnet-4-6",
		Prompt: "Initial audit",
	})
	if err != nil {
		t.Fatalf("spawn child: %v", err)
	}
	// Wait for initial turn to finish.
	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_finished" {
			return false
		}
		sub, _ := m["subagent"].(SubagentInfo)
		return sub.SessionID == c1.SessionID
	}); !ok {
		t.Fatal("timed out waiting for initial child turn finish")
	}

	// Subscribe to the child session as the full-screen UI does.
	subRaw, _ := json.Marshal(map[string]any{"type": "subscribe_session", "sessionId": c1.SessionID})
	h.server.dispatch(subRaw)

	// 1. Direct configure_session on child: updates model, emits subagent_update, and leaves host lastSelection untouched!
	cfgRaw, _ := json.Marshal(map[string]any{
		"type":      "configure_session",
		"sessionId": c1.SessionID,
		"model":     "gpt-5.4",
		"options":   map[string]any{"effort": "high", "mode": "agentic", "access": "ask"},
	})
	h.server.dispatch(cfgRaw)

	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		if m["type"] != "subagent_update" {
			return false
		}
		sub, _ := m["subagent"].(SubagentInfo)
		return sub.SessionID == c1.SessionID && sub.Model == "gpt-5.4"
	}); !ok {
		t.Fatal("expected subagent_update with synced model gpt-5.4")
	}
	if cfg := h.cfg.load(); cfg == nil || cfg.LastSelection == nil || cfg.LastSelection.Model != "claude-sonnet-4-6" {
		t.Fatalf("child configure_session must not overwrite host lastSelection, got %+v", cfg.LastSelection)
	}

	// 2. Direct update_skills on child: activates add-on skill, ignores base:true switch, protects internal profile at priority 1!
	updRaw, _ := json.Marshal(map[string]any{
		"type":      "update_skills",
		"sessionId": c1.SessionID,
		"set": map[string]any{
			"generative_ui_agentic": map[string]any{"active": true},
			"build":                 map[string]any{"active": true},  // top-level base: must be ignored
			"subagent_explore":      map[string]any{"active": false}, // protected internal profile: must stay active
		},
		"unset": []string{"subagent_explore"},
		"order": []string{"generative_ui_agentic", "subagent_explore"},
	})
	h.server.dispatch(updRaw)

	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		if m["type"] != "session_data" {
			return false
		}
		sess, _ := m["session"].(map[string]any)
		if sess["id"] != c1.SessionID {
			return false
		}
		skMap, _ := sess["skills"].(map[string]any)
		genUI, _ := skMap["generative_ui_agentic"].(map[string]any)
		return genUI != nil && genUI["active"] == true
	}); !ok {
		t.Fatal("expected session_data reflecting activated add-on skill on child")
	}
	rec, _, err := newDiskStore(h.dataDir).loadSessionHotFused(c1.SessionID, true)
	if err != nil {
		t.Fatalf("load child record: %v", err)
	}
	if !rec.Skills["subagent_explore"].Active || rec.Skills["subagent_explore"].Priority != 1 {
		t.Fatalf("expected protected subagent_explore active at priority 1, got %+v", rec.Skills["subagent_explore"])
	}
	if rec.Skills["build"].Active {
		t.Fatalf("child session must not activate top-level base skill build: %+v", rec.Skills)
	}
	if !rec.Skills["generative_ui_agentic"].Active {
		t.Fatalf("expected generative_ui_agentic active on child: %+v", rec.Skills)
	}

	// 3. Direct prompt to child runs a follow-up turn cleanly!
	promptRaw, _ := json.Marshal(map[string]any{
		"type":      "prompt",
		"sessionId": c1.SessionID,
		"requestId": "req_child_prompt_1",
		"text":      "Check refresh token rotation too",
	})
	h.server.dispatch(promptRaw)
	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		return m["type"] == "prompt_accepted" && m["requestId"] == "req_child_prompt_1"
	}); !ok {
		t.Fatal("expected prompt_accepted for direct user prompt to child session")
	}
	if _, ok := h.waitEvent(5*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_status" && m["sessionId"] == c1.SessionID && m["status"] == "idle"
	}); !ok {
		t.Fatal("expected child session_status idle after follow-up turn")
	}
	turnMu.Lock()
	gotPrompts := append([]string(nil), prompts...)
	turnMu.Unlock()
	found := false
	for _, p := range gotPrompts {
		if p == "Check refresh token rotation too" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected direct follow-up prompt executed on child, got %v", gotPrompts)
	}
}
