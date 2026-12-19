package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestSubagentUntruncatedTenThousandLineResultAndTranscript(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	cwd := t.TempDir()
	var cfg configCell
	dcfg := defaultConfig()
	dcfg.HostID = "h-v231"
	cfg.store(dcfg)
	bg := newBGSupervisor(dataDir)
	ss := newSessionSupervisor(dataDir, &cfg, nil, bg)
	ss.testStartWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	}
	subSup := newSubagentSupervisor(dataDir, &cfg, ss, bg)
	ss.subagents = subSup

	var wg sync.WaitGroup
	wg.Add(3)
	go ss.run(&wg)
	go bg.run(&wg)
	go subSup.run(&wg)
	subSup.waitBoot()
	t.Cleanup(func() {
		subSup.control <- shutdownMsg{}
		<-subSup.done
		bg.control <- shutdownMsg{}
		ss.control <- shutdownMsg{}
		wg.Wait()
	})

	parentID := "parent_v231_full"
	childID := "child_v231_full"
	foreignID := "foreign_v231_sess"

	// Build a massive 10,000-line (>700KB, >100k tokens) child report.
	var sb strings.Builder
	sb.WriteString("# Full Monorepo Audit\n")
	for i := 1; i <= 10000; i++ {
		fmt.Fprintf(&sb, "- [L%05d] pkg/module_%02d/service.go:%d — verified invariant alpha_%d & beta_%d\n", i, i%40, i*2, i*3, i*5)
	}
	fullReport := strings.TrimSpace(sb.String())

	parentRec := &SessionRecord{
		ID:          parentID,
		CWD:         cwd,
		Title:       "Parent",
		Status:      "idle",
		Model:       "test-model",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:      map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}, "subagents": {Priority: 2, Active: true}},
		SessionKind: SessionKindMain,
	}
	childRec := &SessionRecord{
		ID:              childID,
		CWD:             cwd,
		Title:           "Subagent (Monorepo Auditor)",
		Status:          "idle",
		Model:           "test-model",
		Options:         SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:          map[string]skills.SessionSkill{"subagent_explore": {Priority: 1, Active: true}},
		SessionKind:     SessionKindSubagent,
		ParentSessionID: parentID,
		RootSessionID:   parentID,
		AgentRole:       "Monorepo Auditor",
		AgentProfile:    "subagent_explore",
		WorkspaceMode:   WorkspaceModeInherit,
		Depth:           1,
		TurnSeq:         1,
		Messages: []provider.Message{
			{
				ID:        "m0",
				Role:      provider.RoleUser,
				TurnIndex: 1,
				Content:   []provider.Content{provider.TextBlock{Text: "Audit every single package in the monorepo."}},
			},
			{
				ID:        "m1",
				Role:      provider.RoleAssistant,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "tc1", Name: "glob", Arguments: json.RawMessage(`{"pattern":"**/*.go"}`)},
				},
			},
			{
				ID:        "m2",
				Role:      provider.RoleTool,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolResultBlock{
						CallID:  "tc1",
						Content: []provider.Content{provider.TextBlock{Text: "pkg/module_01/service.go\npkg/module_02/service.go"}},
					},
				},
			},
			{
				ID:        "m3",
				Role:      provider.RoleAssistant,
				TurnIndex: 1,
				Content:   []provider.Content{provider.TextBlock{Text: fullReport}},
			},
		},
	}
	foreignRec := &SessionRecord{
		ID:          foreignID,
		CWD:         cwd,
		Title:       "Unrelated Session",
		Status:      "idle",
		Model:       "test-model",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:      map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
		SessionKind: SessionKindMain,
	}
	st := newDiskStore(dataDir)
	for _, r := range []*SessionRecord{parentRec, childRec, foreignRec} {
		if err := st.saveSessionSync(r); err != nil {
			t.Fatalf("saveSessionSync(%s): %v", r.ID, err)
		}
	}

	// Verify extractSubagentTurnSummary preserves all 10,000 lines untruncated.
	extracted := extractSubagentTurnSummary(childRec)
	if extracted != fullReport {
		t.Fatalf("extractSubagentTurnSummary truncated output: got %d bytes, want %d bytes", len(extracted), len(fullReport))
	}

	// Register child with supervisor and finalize with the 10,000-line report.
	regReply := make(chan error, 1)
	subSup.inbox <- Envelope{Payload: subagentRegisterMsg{
		Rec: &subagentRecord{
			info: SubagentInfo{
				SessionID:       childID,
				ParentSessionID: parentID,
				RootSessionID:   parentID,
				Role:            "Monorepo Auditor",
				Agent:           "explore",
				Model:           "test-model",
				WorkspaceMode:   WorkspaceModeInherit,
				WorkspacePath:   cwd,
				Status:          "running",
				Depth:           1,
				StartedAt:       time.Now().UnixMilli(),
			},
			sourceCWD:    cwd,
			agentProfile: "subagent_explore",
		},
		Reply: regReply,
	}}
	if err := <-regReply; err != nil {
		t.Fatalf("register child: %v", err)
	}
	subSup.OnChildTurnFinished(childID, "done", extracted, "", true)

	// Wait until supervisor marks child done.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		children := subSup.DirectChildren(parentID)
		if len(children) == 1 && children[0].Status == "done" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 1. manage_subagents({ action: "status" }) must return the complete 10,000-line report.
	manageTool := &tools.ManageSubagentsTool{Host: subSup, SessionID: parentID}
	statusRes, err := manageTool.Execute(context.Background(), json.RawMessage(`{"action":"status","sessionIds":["`+childID+`"]}`), nil)
	if err != nil || statusRes.IsError {
		t.Fatalf("manage_subagents status failed: res=%+v err=%v", statusRes, err)
	}
	statusText := statusRes.Content[0].(provider.TextBlock).Text
	if !strings.Contains(statusText, fullReport) {
		t.Fatalf("manage_subagents status truncated report (got %d bytes, report is %d bytes)", len(statusText), len(fullReport))
	}

	// 2. manage_subagents({ action: "transcript" }) must return full untruncated transcript (prompt + tool call + tool result + 10k-line reply).
	trRes, err := manageTool.Execute(context.Background(), json.RawMessage(`{"action":"transcript","sessionIds":["`+childID+`"]}`), nil)
	if err != nil || trRes.IsError {
		t.Fatalf("manage_subagents transcript failed: res=%+v err=%v", trRes, err)
	}
	trText := trRes.Content[0].(provider.TextBlock).Text
	for _, needle := range []string{
		"Audit every single package in the monorepo.",
		"[tool_call glob]",
		"pkg/module_01/service.go",
		"[L00001]",
		"[L10000]",
	} {
		if !strings.Contains(trText, needle) {
			t.Fatalf("manage_subagents transcript missing %q", needle)
		}
	}

	// 3. offset/limit slicing on transcript works cleanly.
	sliceRes, err := manageTool.Execute(context.Background(), json.RawMessage(`{"action":"transcript","sessionIds":["`+childID+`"],"offset":0,"limit":2}`), nil)
	if err != nil || sliceRes.IsError {
		t.Fatalf("manage_subagents transcript slice failed: res=%+v err=%v", sliceRes, err)
	}
	sliceText := sliceRes.Content[0].(provider.TextBlock).Text
	if !strings.Contains(sliceText, "2 more messages available; pass offset=2") {
		t.Fatalf("expected pagination note in sliced transcript, got: %s", sliceText)
	}

	// 4. Non-child session IDs MUST be rejected.
	if _, err := manageTool.Execute(context.Background(), json.RawMessage(`{"action":"transcript","sessionIds":["`+foreignID+`"]}`), nil); err == nil {
		t.Fatal("expected manage_subagents transcript to reject non-child session")
	}

	// 5. Whitespace-only sessionIds MUST be rejected (not empty success).
	if _, err := manageTool.Execute(context.Background(), json.RawMessage(`{"action":"transcript","sessionIds":["","   "]}`), nil); err == nil {
		t.Fatal("expected manage_subagents transcript to reject blank sessionIds")
	}

	// 6. Subagent step summary for message_user is human-readable (no duplicated tool name).
	if got := compactSubagentStepSummary("message_user", json.RawMessage(`{"message":"hi"}`)); got != "Reply to parent" {
		t.Fatalf("compactSubagentStepSummary(message_user) = %q, want %q", got, "Reply to parent")
	}
}

func TestSubagentMessageUserParentDeliveryAndDedup(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	cwd := t.TempDir()
	var cfg configCell
	dcfg := defaultConfig()
	dcfg.HostID = "h-msg"
	cfg.store(dcfg)
	bg := newBGSupervisor(dataDir)
	ss := newSessionSupervisor(dataDir, &cfg, nil, bg)
	ss.testStartWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	}
	subSup := newSubagentSupervisor(dataDir, &cfg, ss, bg)
	ss.subagents = subSup

	var wg sync.WaitGroup
	wg.Add(3)
	go ss.run(&wg)
	go bg.run(&wg)
	go subSup.run(&wg)
	subSup.waitBoot()
	t.Cleanup(func() {
		subSup.control <- shutdownMsg{}
		<-subSup.done
		bg.control <- shutdownMsg{}
		ss.control <- shutdownMsg{}
		wg.Wait()
	})

	parentID := "parent_msg_v231"
	childID := "child_msg_v231"
	st := newDiskStore(dataDir)
	for _, r := range []*SessionRecord{
		{
			ID:          parentID,
			CWD:         cwd,
			Title:       "Parent",
			Status:      "idle",
			Model:       "test-model",
			Options:     SessionOptions{Mode: "agentic", Access: "auto"},
			Skills:      map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}},
			SessionKind: SessionKindMain,
		},
		{
			ID:              childID,
			CWD:             cwd,
			Title:           "Child",
			Status:          "idle",
			Model:           "test-model",
			Options:         SessionOptions{Mode: "agentic", Access: "auto"},
			Skills:          map[string]skills.SessionSkill{"subagent_general": {Priority: 1, Active: true}},
			SessionKind:     SessionKindSubagent,
			ParentSessionID: parentID,
			RootSessionID:   parentID,
			AgentRole:       "Worker",
			AgentProfile:    "subagent_general",
		},
	} {
		if err := st.saveSessionSync(r); err != nil {
			t.Fatal(err)
		}
	}

	regReply := make(chan error, 1)
	subSup.inbox <- Envelope{Payload: subagentRegisterMsg{
		Rec: &subagentRecord{
			info: SubagentInfo{
				SessionID:       childID,
				ParentSessionID: parentID,
				RootSessionID:   parentID,
				Role:            "Worker",
				Agent:           "general",
				WorkspaceMode:   WorkspaceModeInherit,
				WorkspacePath:   cwd,
				Status:          "running",
				Depth:           1,
			},
			sourceCWD: cwd,
		},
		Reply: regReply,
	}}
	if err := <-regReply; err != nil {
		t.Fatal(err)
	}

	// Verify extractSubagentTurnSummary extracts message_user when child ends via message_user.
	longReply := "Answer to parent steer:\n" + strings.Repeat("detail line with exact path pkg/x.go:99\n", 300)
	argsJSON, _ := json.Marshal(map[string]string{"message": longReply})
	recViaTool := &SessionRecord{
		TurnSeq: 2,
		Messages: []provider.Message{
			{
				Role:      provider.RoleAssistant,
				TurnIndex: 2,
				Content:   []provider.Content{provider.ToolCallBlock{ID: "mu1", Name: "message_user", Arguments: argsJSON}},
			},
			{
				Role:      provider.RoleTool,
				TurnIndex: 2,
				Content:   []provider.Content{provider.ToolResultBlock{CallID: "mu1", Content: []provider.Content{provider.TextBlock{Text: "Message delivered."}}}},
			},
		},
	}
	if got := extractSubagentTurnSummary(recViaTool); got != strings.TrimSpace(longReply) {
		t.Fatalf("extractSubagentTurnSummary(message_user) mismatch: got %d bytes, want %d bytes", len(got), len(strings.TrimSpace(longReply)))
	}

	// Verify SendChildMessageToParent formats <subagent_message> untruncated and persists outbox.
	if err := subSup.SendChildMessageToParent(context.Background(), childID, longReply); err != nil {
		t.Fatalf("SendChildMessageToParent: %v", err)
	}
	// Verify formatSubagentDeliveryText for both message and deduplicated result.
	msgDelivery := formatSubagentDeliveryText(subagentOutboxEntry{
		Kind:           "message",
		ChildSessionID: childID,
		Role:           "Worker",
		Agent:          "general",
		Status:         "running",
		Summary:        strings.TrimSpace(longReply),
	})
	if !strings.Contains(msgDelivery, "<subagent_message ") || !strings.Contains(msgDelivery, strings.TrimSpace(longReply)) {
		t.Fatalf("unexpected <subagent_message> delivery format: len=%d", len(msgDelivery))
	}
	dedupResult := formatSubagentDeliveryText(subagentOutboxEntry{
		Kind:             "result",
		ChildSessionID:   childID,
		Role:             "Worker",
		Agent:            "general",
		Status:           "done",
		Summary:          strings.TrimSpace(longReply),
		AlreadyDelivered: true,
	})
	if !strings.Contains(dedupResult, "already delivered above via <subagent_message>") {
		t.Fatalf("expected deduplication notice in <subagent_result>, got %q", dedupResult)
	}
	if strings.Contains(dedupResult, "detail line with exact path") {
		t.Fatalf("deduplicated <subagent_result> should not repeat the entire already-delivered payload")
	}
}

func TestSwarmUntruncatedPinnedPrefixAndWorkerTranscript(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	cwd := t.TempDir()
	var cfg configCell
	dcfg := defaultConfig()
	dcfg.HostID = "h-sw231"
	cfg.store(dcfg)
	bg := newBGSupervisor(dataDir)
	ss := newSessionSupervisor(dataDir, &cfg, nil, bg)
	swSup := newSwarmSupervisor(dataDir, &cfg, ss, bg)
	ss.swarms = swSup

	var wg sync.WaitGroup
	wg.Add(3)
	go ss.run(&wg)
	go bg.run(&wg)
	go swSup.run(&wg)
	swSup.waitBoot()
	t.Cleanup(func() {
		swSup.control <- shutdownMsg{}
		bg.control <- shutdownMsg{}
		ss.control <- shutdownMsg{}
		wg.Wait()
	})

	coordID := "coord_sw_v231"
	workerID := "worker_sw_v231"
	st := newDiskStore(dataDir)
	bigWorkerNote := "SWARM_WORKER_FINDING:\n" + strings.Repeat("full line without truncation in swarm worker transcript\n", 400)
	coordRec := &SessionRecord{
		ID:          coordID,
		CWD:         cwd,
		Title:       "Coordinator",
		Status:      "idle",
		Model:       "test-model",
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:      map[string]skills.SessionSkill{"swarm": {Priority: 1, Active: true}},
		SessionKind: SessionKindMain,
		Messages: []provider.Message{
			{ID: "c0", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "PRIVATE_COORDINATOR_PROMPT"}}},
		},
	}
	workerRec := &SessionRecord{
		ID:              workerID,
		CWD:             cwd,
		Title:           "Swarm Worker (researcher)",
		Status:          "idle",
		Model:           "test-model",
		Options:         SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:          map[string]skills.SessionSkill{"swarm_worker": {Priority: 1, Active: true}},
		SessionKind:     SessionKindSwarmWorker,
		ParentSessionID: coordID,
		RootSessionID:   coordID,
		SwarmID:         coordID,
		AgentName:       "researcher",
		AgentRole:       swarmRoleWorker,
		TurnSeq:         1,
		Messages: []provider.Message{
			{ID: "w0", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "Investigate architecture thoroughly."}}},
			{ID: "w1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: bigWorkerNote}}},
		},
	}
	if err := st.saveSessionSync(coordRec); err != nil {
		t.Fatal(err)
	}
	if err := st.saveSessionSync(workerRec); err != nil {
		t.Fatal(err)
	}

	// Build a swarmActor with >200 board messages and a huge >20KB pinned brief.
	hugeBrief := "@researcher BRIEF_START\n" + strings.Repeat("brief detail row with exact contract requirement\n", 500) + "BRIEF_END"
	if len(hugeBrief) <= 20*1024 {
		t.Fatalf("expected hugeBrief > 20KB, got %d", len(hugeBrief))
	}
	board := make([]SwarmBoardMessage, 0, 210)
	board = append(board, SwarmBoardMessage{
		Seq:     1,
		Agent:   swarmRoleCoordinator,
		Channel: "main",
		Kind:    swarmMsgKindBrief,
		Text:    hugeBrief,
		Time:    time.Now().UTC().Format(time.RFC3339),
	})
	for seq := 2; seq <= 210; seq++ {
		board = append(board, SwarmBoardMessage{
			Seq:     seq,
			Agent:   "researcher",
			Channel: "main",
			Kind:    swarmMsgKindPost,
			Text:    fmt.Sprintf("update #%d", seq),
			Time:    time.Now().UTC().Format(time.RFC3339),
		})
	}
	diskState := &swarmDiskState{
		Version:              1,
		SwarmID:              coordID,
		CoordinatorSessionID: coordID,
		Title:                "Untruncated Swarm",
		Phase:                swarmPhaseOpen,
		NextSeq:              211,
		Members: map[string]*swarmMemberState{
			swarmRoleCoordinator: {
				SwarmMember: SwarmMember{Name: swarmRoleCoordinator, ConversationID: coordID, Role: swarmRoleCoordinator, RunState: swarmRunWorking},
			},
			"researcher": {
				SwarmMember: SwarmMember{Name: "researcher", ConversationID: workerID, Role: swarmRoleWorker, RunState: swarmRunWaiting},
			},
		},
	}
	act := newSwarmActor(swSup, swSup.rootDir(), diskState, board, nil)
	swSup.actorsMu.Lock()
	swSup.actors[coordID] = act
	swSup.actorsMu.Unlock()
	act.publishRollup()
	go act.run()

	// 1. Pinned prefix MUST preserve the entire >20KB brief untruncated.
	pinned := act.buildPinnedPrefixLocked(11)
	foundBrief := false
	for _, p := range pinned {
		if p.Seq == 1 {
			foundBrief = true
			if p.Text != hugeBrief {
				t.Fatalf("pinned brief was truncated: got %d bytes, want %d bytes", len(p.Text), len(hugeBrief))
			}
		}
	}
	if !foundBrief {
		t.Fatal("expected pinned brief seq #1 in buildPinnedPrefixLocked")
	}

	// 2. Coordinator can read worker's full untruncated transcript via swarm({ action: "transcript", name: "researcher" }).
	swToolCoord := &tools.SwarmTool{Host: swSup, SessionID: coordID}
	trRes, err := swToolCoord.Execute(context.Background(), json.RawMessage(`{"action":"transcript","name":"researcher"}`), nil)
	if err != nil || trRes.IsError {
		t.Fatalf("swarm transcript failed: res=%+v err=%v", trRes, err)
	}
	trText := trRes.Content[0].(provider.TextBlock).Text
	if !strings.Contains(trText, strings.TrimSpace(bigWorkerNote)) {
		t.Fatalf("swarm worker transcript was truncated or missing content (len=%d)", len(trText))
	}

	// 3. Worker MUST NOT be allowed to read coordinator's private chat transcript.
	swToolWorker := &tools.SwarmTool{Host: swSup, SessionID: workerID}
	blockedRes, err := swToolWorker.Execute(context.Background(), json.RawMessage(`{"action":"transcript","name":"coordinator"}`), nil)
	if err != nil {
		t.Fatalf("unexpected hard error: %v", err)
	}
	if !blockedRes.IsError || strings.Contains(blockedRes.Content[0].(provider.TextBlock).Text, "PRIVATE_COORDINATOR_PROMPT") {
		t.Fatalf("worker must not read coordinator transcript, got: %+v", blockedRes)
	}

	// 4. Swarm workers must have message_user hard-denied (main & subagent allow it).
	if reason := hardDeniedToolReason("message_user", SessionKindSwarmWorker, swarmRoleWorker, "swarm_worker", 1, false, workerRec.Skills); reason == "" {
		t.Fatal("expected hardDeniedToolReason to deny message_user for SessionKindSwarmWorker")
	}
	if reason := hardDeniedToolReason("message_user", SessionKindMain, "", "", 0, false, coordRec.Skills); reason != "" {
		t.Fatalf("expected SessionKindMain to allow message_user, got %q", reason)
	}
	if reason := hardDeniedToolReason("message_user", SessionKindSubagent, "Worker", "subagent_general", 1, false, map[string]skills.SessionSkill{"subagent_general": {Priority: 1, Active: true}}); reason != "" {
		t.Fatalf("expected SessionKindSubagent to allow message_user, got %q", reason)
	}
}

type messageUserLoopClient struct {
	step int
	reqs int
}

func (c *messageUserLoopClient) Name() string { return "msg-user-mock" }

func (c *messageUserLoopClient) Stream(_ context.Context, _ provider.Request) (<-chan provider.Event, error) {
	c.step++
	c.reqs++
	ch := make(chan provider.Event, 8)
	if c.step == 1 {
		args := json.RawMessage(`{"message":"Quick reply to parent"}`)
		ch <- provider.EventStart{}
		ch <- provider.EventToolStart{ID: "call_mu_1", Name: "message_user"}
		ch <- provider.EventToolArgs{ID: "call_mu_1", Delta: string(args)}
		ch <- provider.EventToolEnd{ID: "call_mu_1"}
		ch <- provider.EventDone{
			Stop: provider.StopToolUse,
			Message: provider.Message{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "call_mu_1", Name: "message_user", Arguments: args},
				},
			},
		}
	} else {
		// Empty terminal stop right after message_user.
		ch <- provider.EventStart{}
		ch <- provider.EventDone{
			Stop:    provider.StopEnd,
			Message: provider.Message{Role: provider.RoleAssistant},
		}
	}
	close(ch)
	return ch, nil
}

func TestCoreAgentMessageUserSubagentCleanStop(t *testing.T) {
	t.Parallel()
	c := &messageUserLoopClient{}
	sent := 0
	reg := core.NewRegistry(&tools.MessageUserTool{
		Recipient: "parent",
		OnSend: func(_ context.Context, _ string) error {
			sent++
			return nil
		},
	})
	ag := core.NewAgent(c, "test-model", "sys", reg)
	ag.CompletionTool = "" // subagent mode
	if err := ag.Prompt(context.Background(), "Parent question", nil, func(core.AgentEvent) {}); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if sent != 1 {
		t.Fatalf("expected 1 message_user delivery, got %d", sent)
	}
	// Step 1: calls message_user. Step 2: empty StopEndTurn -> ends cleanly WITHOUT ContinueNudge!
	if c.reqs != 2 {
		t.Fatalf("expected exactly 2 model calls (no redundant ContinueNudge after message_user), got %d", c.reqs)
	}
}
