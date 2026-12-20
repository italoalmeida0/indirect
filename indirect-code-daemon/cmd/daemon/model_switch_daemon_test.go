package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestLastModelPersistsAcrossDiskWALCloneAndFork(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "lm_persist_1",
		CWD:       dir,
		Title:     "model switch test",
		Model:     "anthropic/claude-opus-4-6",
		LastDate:  "2026-12-19",
		LastMode:  "agentic",
		LastModel: "anthropic/claude-opus-4-6",
		Status:    "idle",
		CreatedAt: 100,
		UpdatedAt: 100,
	}
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatalf("saveSessionSync: %v", err)
	}

	// Verify cloneRecord and recordMeta preserve LastModel.
	if cloned := cloneRecord(rec); cloned.LastModel != "anthropic/claude-opus-4-6" {
		t.Fatalf("cloneRecord dropped LastModel: got %q", cloned.LastModel)
	}
	if meta := recordMeta(rec); meta.LastModel != "anthropic/claude-opus-4-6" {
		t.Fatalf("recordMeta dropped LastModel: got %q", meta.LastModel)
	}

	// Reload from disk via loadSessionFused and loadSession.
	loaded, _, err := st.loadSessionFused(rec.ID)
	if err != nil {
		t.Fatalf("loadSessionFused: %v", err)
	}
	if loaded.LastModel != "anthropic/claude-opus-4-6" {
		t.Fatalf("LastModel lost across save/load: got %q", loaded.LastModel)
	}

	// Verify WAL replay updates LastModel cleanly without losing other meta.
	ww, err := st.openWAL(rec.ID, &walHeader{TurnIndex: 1, StartedAt: 101, Model: "openai/gpt-5.4", Prompt: "continue"})
	if err != nil {
		t.Fatalf("openWAL: %v", err)
	}
	appendWALEvent(ww, walEvent{Type: walTypeMeta, LastModel: "openai/gpt-5.4", noTouchUpdatedAt: true})
	_ = ww.close()

	fused, hdr, err := st.loadSessionFused(rec.ID)
	if err != nil {
		t.Fatalf("loadSessionFused after WAL: %v", err)
	}
	if fused.LastModel != "openai/gpt-5.4" {
		t.Fatalf("LastModel lost across WAL replay: got %q", fused.LastModel)
	}
	if snap := newResumeSnapshot(fused, hdr); snap.lastModel != "openai/gpt-5.4" {
		t.Fatalf("newResumeSnapshot dropped lastModel: got %q", snap.lastModel)
	}

	// Verify actor fork carries LastModel cleanly and computes boundary model when stamped.
	forkSrc := newTestRecord("lm_fork_src")
	forkSrc.CWD = dir
	forkSrc.Model = "openai/gpt-5.4"
	forkSrc.LastModel = "openai/gpt-5.4"
	forkSrc.TurnSeq = 2
	forkSrc.TotalTurns = 2
	forkSrc.Messages = []provider.Message{
		{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
		{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Meta: map[string]string{"model": "anthropic/claude-opus-4-6"}, Content: []provider.Content{provider.TextBlock{Text: "reply 1"}}},
		{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
		{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "openai/gpt-5.4"}, Content: []provider.Content{provider.TextBlock{Text: "reply 2"}}},
	}
	forkSrc.TotalMsgs = len(forkSrc.Messages)

	act, actStore, _, stop := newTestActor(t, forkSrc, nil)
	defer stop()

	// Fork at turn 1 -> should pick up turn 1's assistant model.
	forkReply1 := make(chan any, 1)
	act.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_fork_t1", Keep: 1, Reply: forkReply1}}
	res1 := (<-forkReply1).(forkResult)
	if res1.Error != "" {
		t.Fatalf("fork at turn 1 failed: %s", res1.Error)
	}
	forked1, _, err := actStore.loadSessionFused("lm_fork_t1")
	if err != nil {
		t.Fatalf("load forked turn 1: %v", err)
	}
	if forked1.LastModel != "anthropic/claude-opus-4-6" {
		t.Fatalf("fork at turn 1 LastModel = %q, want anthropic/claude-opus-4-6", forked1.LastModel)
	}

	// Fork with Keep=-1 (empty conversation) -> LastModel cleared.
	forkReplyEmpty := make(chan any, 1)
	act.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_fork_empty", Keep: -1, Reply: forkReplyEmpty}}
	resEmpty := (<-forkReplyEmpty).(forkResult)
	if resEmpty.Error != "" {
		t.Fatalf("empty fork failed: %s", resEmpty.Error)
	}
	forkedEmpty, _, err := actStore.loadSessionFused("lm_fork_empty")
	if err != nil {
		t.Fatalf("load empty fork: %v", err)
	}
	if forkedEmpty.LastModel != "" {
		t.Fatalf("empty fork LastModel = %q, want empty", forkedEmpty.LastModel)
	}
}

func TestModelSwitchExtraTextIncludesStateGoalAndSwarm(t *testing.T) {
	t.Parallel()

	nowMs := time.Now().UnixMilli()
	rec := newTestRecord("ms_extra_1")
	rec.Options = SessionOptions{Mode: "agentic", Access: "auto"}
	rec.BgTasks = []BgTask{
		{ID: "bg_42", Kind: "bash", Label: "Run integration suite", Status: BgStatusRunning, StartedAt: nowMs - 15_000},
	}
	rec.Goal = &core.GoalState{
		ID:                 "goal_ms_1",
		Revision:           1,
		Phase:              core.GoalPhaseActive,
		Objective:          "Ship checkpoint refactor cleanly",
		CompletionCriteria: []string{"All unit tests pass"},
		DeadlineAt:         nowMs + int64(30*time.Minute/time.Millisecond),
		TotalDurationMs:    int64(time.Hour / time.Millisecond),
		MaxJudgeRounds:     10,
	}

	act, store, _, stop := newTestActor(t, rec, nil)
	defer stop()

	sw := newSwarmSupervisor(store.dataDir, nil, nil, nil)
	sw.updateActorIndex(rec.ID, rec.ID, &SwarmRollup{
		Active:   true,
		Working:  2,
		Total:    3,
		NeedsYou: 1,
	}, true, nil)

	w := &turnBridge{
		ctx: context.Background(),
		env: workerEnv{
			actorID: rec.ID,
			inbox:   act.inbox,
			done:    act.done,
			swarms:  sw,
		},
		snap: workerSnapshot{
			gen:        act.gen,
			epoch:      act.epoch,
			goalActive: true,
		},
		todos: []tools.TodoItem{
			{ID: "todo_1", Text: "Wire ModelSwitchExtra hook", Status: "in_progress"},
		},
	}

	got := w.modelSwitchExtraText()
	for _, want := range []string{
		"bg_42",
		"Run integration suite",
		"Wire ModelSwitchExtra hook",
		"Ship checkpoint refactor cleanly",
		"time remaining:",
		"Active Swarm: 2/3 worker(s) working, 1 waiting for approval",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("modelSwitchExtraText() missing %q\ngot:\n%s", want, got)
		}
	}

	// Child sessions must NOT query or emit root Goal Mode status.
	w.snap.sessionKind = SessionKindSubagent
	childGot := w.modelSwitchExtraText()
	if strings.Contains(childGot, "Ship checkpoint refactor cleanly") {
		t.Errorf("child session modelSwitchExtraText() unexpectedly included root Goal Mode:\n%s", childGot)
	}
}

func TestModelSwitchBetweenTurnsPersistsLastModelAndFiresHandoff(t *testing.T) {
	useBuiltinSkillRegistry(t)

	client := &scriptedSkillClient{
		steps: []provider.Message{
			{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "fin-1",
						Name:      completionToolName,
						Arguments: json.RawMessage(`{"final_message_to_user":"Turn 1 complete on alpha."}`),
					},
				},
			},
			{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "fin-2",
						Name:      completionToolName,
						Arguments: json.RawMessage(`{"final_message_to_user":"Turn 2 complete on beta."}`),
					},
				},
			},
		},
	}

	var (
		seenMu         sync.Mutex
		seenLastModels []string
		turnDoneCh     = make(chan error, 4)
	)

	worker := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		seenMu.Lock()
		seenLastModels = append(seenLastModels, snap.lastModel)
		seenMu.Unlock()

		w := &turnBridge{
			env:                env,
			snap:               snap,
			ctx:                ctx,
			client:             client,
			modelToUse:         snap.model,
			modelInfo:          provider.Model{ID: snap.model, ContextWindow: 128000},
			todos:              append([]tools.TodoItem(nil), snap.todos...),
			lastPersistedModel: snap.lastModel,
		}
		if err := w.resolveSkillPolicy(); err != nil {
			turnDoneCh <- err
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, err: err.Error()}, Epoch: snap.epoch}
			return
		}
		w.reg = core.NewRegistry(
			&tools.FinishEntireRequestTool{OnFinish: func() error { return nil }},
			&tools.CheckpointTool{},
			&tools.TodoTool{Update: w.updateTodos},
		)
		w.agent = core.NewAgent(client, snap.model, "sys", w.effectiveRegistry())
		w.agent.SessionID = env.actorID
		w.agent.TurnIndex = snap.turnIndex
		w.agent.PersistentTurns = true
		w.agent.CompletionTool = completionToolName
		w.agent.DisableCheckpointTool = false
		w.agent.LastModel = snap.lastModel
		w.agent.CheckpointNudgeExtra = w.stateSectionsText
		w.agent.ModelSwitchExtra = w.modelSwitchExtraText
		if len(snap.messages) > 0 {
			w.agent.SetMessages(snap.messages)
		}
		w.agent.BeforeToolExecute = w.approveTool
		w.agent.OnMessageAppended = w.onMessageAppended

		err := w.agent.PromptWithMeta(ctx, snap.prompt, nil, snap.promptMeta, func(core.AgentEvent) {})
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, err: errStr}, Epoch: snap.epoch}
		turnDoneCh <- err
	}

	rec := newTestRecord("model_switch_between_turns")
	rec.Model = "provider/model-alpha"
	rec.Options = SessionOptions{Mode: "agentic", Access: "auto"}
	rec.Skills = map[string]skills.SessionSkill{"build": {Priority: 1, Active: true}}
	rec.Todos = []tools.TodoItem{{ID: "t1", Text: "Finish checkpoint migration", Status: "pending"}}

	act, store, _, stop := newTestActor(t, rec, worker)
	defer stop()

	waitTurnDone := func() {
		t.Helper()
		if err := <-turnDoneCh; err != nil {
			t.Fatalf("worker returned error: %v", err)
		}
		waitActorIdle(t, act)
	}

	// Turn 1: runs on provider/model-alpha.
	r1 := make(chan any, 1)
	act.inbox <- Envelope{Payload: userPromptMsg{Text: "Start task", Model: "provider/model-alpha", Reply: r1}}
	if res := (<-r1).(promptResult); !res.Accepted {
		t.Fatalf("turn 1 prompt rejected: %+v", res)
	}
	waitTurnDone()

	// Verify LastModel persisted to disk as provider/model-alpha after Turn 1.
	afterT1, _, err := store.loadSessionFused(rec.ID)
	if err != nil {
		t.Fatalf("load after turn 1: %v", err)
	}
	if afterT1.LastModel != "provider/model-alpha" {
		t.Fatalf("after turn 1 disk LastModel = %q, want provider/model-alpha", afterT1.LastModel)
	}

	// Turn 2: switch to provider/model-beta.
	r2 := make(chan any, 1)
	act.inbox <- Envelope{Payload: userPromptMsg{Text: "Continue on beta", Model: "provider/model-beta", Reply: r2}}
	if res := (<-r2).(promptResult); !res.Accepted {
		t.Fatalf("turn 2 prompt rejected: %+v", res)
	}
	waitTurnDone()

	seenMu.Lock()
	gotLastModels := append([]string(nil), seenLastModels...)
	seenMu.Unlock()
	if len(gotLastModels) != 2 || gotLastModels[0] != "" || gotLastModels[1] != "provider/model-alpha" {
		t.Fatalf("worker snapshots saw lastModel=%v, want [\"\" \"provider/model-alpha\"]", gotLastModels)
	}

	// Verify Turn 2 outgoing request contains the <model_switch> handoff with both
	// model names and the live ModelSwitchExtra todo state.
	client.mu.Lock()
	reqs := append([]provider.Request(nil), client.reqs...)
	client.mu.Unlock()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 provider requests, got %d", len(reqs))
	}
	var turn2Text strings.Builder
	for _, msg := range reqs[1].Messages {
		for _, c := range msg.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				turn2Text.WriteString(tb.Text)
				turn2Text.WriteByte('\n')
			}
		}
	}
	t2 := turn2Text.String()
	for _, want := range []string{"<model_switch", "provider/model-alpha", "provider/model-beta", "Finish checkpoint migration"} {
		if !strings.Contains(t2, want) {
			t.Errorf("turn 2 request missing %q in model switch handoff\nmessages:\n%s", want, t2)
		}
	}

	// Verify LastModel persisted to disk as provider/model-beta after Turn 2.
	afterT2, _, err := store.loadSessionFused(rec.ID)
	if err != nil {
		t.Fatalf("load after turn 2: %v", err)
	}
	if afterT2.LastModel != "provider/model-beta" {
		t.Fatalf("after turn 2 disk LastModel = %q, want provider/model-beta", afterT2.LastModel)
	}
}

func TestChildTranscriptFormatsCheckpoint(t *testing.T) {
	t.Parallel()

	msgs := []provider.Message{
		{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{
					ID:        "cp-1",
					Name:      "checkpoint",
					Arguments: json.RawMessage(`{"status":"Migrated routes to checkpoint.","working_notes":"PRIVATE_NOTE_1"}`),
				},
				provider.ToolCallBlock{
					ID:        "cp-err",
					Name:      "checkpoint",
					Arguments: json.RawMessage(`{"status":"Too short"}`),
				},
			},
		},
		{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{
					CallID:  "cp-1",
					Content: []provider.Content{provider.TextBlock{Text: "OK_CHECKPOINT_HIDDEN"}},
				},
				provider.ToolResultBlock{
					CallID:  "cp-err",
					IsError: true,
					Content: []provider.Content{provider.TextBlock{Text: "status must be at least 20 characters"}},
				},
			},
		},
	}

	out := formatSessionTranscript("worker-1", "sess_child_1", "running", msgs, 0, 0)
	if !strings.Contains(out, "[checkpoint]\nMigrated routes to checkpoint.") {
		t.Errorf("missing formatted [checkpoint] block:\n%s", out)
	}
	if strings.Contains(out, "OK_CHECKPOINT_HIDDEN") {
		t.Errorf("non-error checkpoint tool results should be omitted:\n%s", out)
	}
	if strings.Contains(out, "PRIVATE_NOTE_1") {
		t.Errorf("private working_notes should not appear in formatted checkpoint output:\n%s", out)
	}
	if !strings.Contains(out, "[tool_result checkpoint ERROR]\nstatus must be at least 20 characters") {
		t.Errorf("error checkpoint tool result should be shown:\n%s", out)
	}
}

func TestMidSessionForkLastModelFlatAndV2(t *testing.T) {
	t.Parallel()

	t.Run("flat_mid_session_fork_unstamped_clears_last_model_instead_of_inheriting_future_model", func(t *testing.T) {
		dir := t.TempDir()
		src := newTestRecord("lm_flat_unstamped_src")
		src.CWD = dir
		src.Model = "model-B"
		src.LastModel = "model-B"
		src.TurnSeq = 2
		src.TotalTurns = 2
		src.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "legacy unstamped reply 1"}}},
			{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "model-B"}, Content: []provider.Content{provider.TextBlock{Text: "reply 2 on B"}}},
		}
		src.TotalMsgs = len(src.Messages)

		act, store, _, stop := newTestActor(t, src, nil)
		defer stop()

		reply := make(chan any, 1)
		act.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_flat_unstamped_t1", Keep: 1, Reply: reply}}
		res := (<-reply).(forkResult)
		if res.Error != "" {
			t.Fatalf("flat fork at turn 1 failed: %s", res.Error)
		}
		forked, _, err := store.loadSessionFused("lm_flat_unstamped_t1")
		if err != nil {
			t.Fatalf("load flat fork: %v", err)
		}
		if forked.LastModel != "" {
			t.Fatalf("flat mid-session fork with unstamped turn 1 inherited LastModel=%q, want empty (must never inherit model-B)", forked.LastModel)
		}
	})

	t.Run("flat_full_history_fork_unstamped_preserves_parent_last_model", func(t *testing.T) {
		dir := t.TempDir()
		src := newTestRecord("lm_flat_full_unstamped")
		src.CWD = dir
		src.Model = "model-legacy"
		src.LastModel = "model-legacy"
		src.TurnSeq = 1
		src.TotalTurns = 1
		src.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "unstamped reply"}}},
		}
		src.TotalMsgs = len(src.Messages)

		act, store, _, stop := newTestActor(t, src, nil)
		defer stop()

		reply := make(chan any, 1)
		act.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_flat_full_copy", Keep: 1, Reply: reply}}
		res := (<-reply).(forkResult)
		if res.Error != "" {
			t.Fatalf("flat full fork failed: %s", res.Error)
		}
		forked, _, err := store.loadSessionFused("lm_flat_full_copy")
		if err != nil {
			t.Fatalf("load flat full fork: %v", err)
		}
		if forked.LastModel != "model-legacy" {
			t.Fatalf("flat full-history unstamped fork LastModel=%q, want model-legacy", forked.LastModel)
		}
	})

	t.Run("v2_mid_session_fork_stamped_and_unstamped", func(t *testing.T) {
		dir := t.TempDir()
		store := newDiskStore(dir)

		// Case 1: Turn 1 (cold on disk) stamped model-A, Turn 2 (hot in RAM) stamped model-B.
		fullStamped := newTestRecord("lm_v2_stamped")
		fullStamped.CWD = dir
		fullStamped.Model = "model-B"
		fullStamped.LastModel = "model-B"
		fullStamped.TurnSeq = 2
		fullStamped.TotalTurns = 2
		fullStamped.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Meta: map[string]string{"model": "model-A"}, Content: []provider.Content{provider.TextBlock{Text: "reply 1 on A"}}},
			{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "model-B"}, Content: []provider.Content{provider.TextBlock{Text: "reply 2 on B"}}},
		}
		fullStamped.TotalMsgs = len(fullStamped.Messages)
		if err := store.checkpointRecordV2(fullStamped); err != nil {
			t.Fatalf("checkpointRecordV2 stamped: %v", err)
		}

		hotStamped := cloneRecord(fullStamped)
		hotStamped.HotBaseTurn = 2
		hotStamped.HotBaseMsgIdx = 2
		hotStamped.Messages = cloneMessages(fullStamped.Messages[2:])

		act1 := newSessionActor(hotStamped.ID, hotStamped, store, func(any) {}, nil, nil)
		go act1.run()
		defer func() { act1.control <- shutdownMsg{}; <-act1.done }()

		r1 := make(chan any, 1)
		act1.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_v2_stamped_fork_t1", Keep: 1, Reply: r1}}
		res1 := (<-r1).(forkResult)
		if res1.Error != "" {
			t.Fatalf("v2 fork at stamped turn 1 failed: %s", res1.Error)
		}
		forked1, _, err := store.loadSessionFused("lm_v2_stamped_fork_t1")
		if err != nil {
			t.Fatalf("load v2 stamped fork: %v", err)
		}
		if forked1.LastModel != "model-A" {
			t.Fatalf("v2 mid-session fork at turn 1 LastModel=%q, want model-A (must never be model-B)", forked1.LastModel)
		}

		// Empty fork (-1) on V2 session clears LastModel.
		rEmpty := make(chan any, 1)
		act1.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_v2_empty", Keep: -1, Reply: rEmpty}}
		resEmpty := (<-rEmpty).(forkResult)
		if resEmpty.Error != "" {
			t.Fatalf("v2 empty fork failed: %s", resEmpty.Error)
		}
		forkedEmpty, _, err := store.loadSessionFused("lm_v2_empty")
		if err != nil {
			t.Fatalf("load v2 empty fork: %v", err)
		}
		if forkedEmpty.LastModel != "" {
			t.Fatalf("v2 empty fork LastModel=%q, want empty", forkedEmpty.LastModel)
		}

		// Case 2: Turn 1 (cold on disk) UNSTAMPED, Turn 2 (hot in RAM) stamped model-B -> fork at Turn 1 MUST clear LastModel to "".
		fullUnstamped := newTestRecord("lm_v2_unstamped")
		fullUnstamped.CWD = dir
		fullUnstamped.Model = "model-B"
		fullUnstamped.LastModel = "model-B"
		fullUnstamped.TurnSeq = 2
		fullUnstamped.TotalTurns = 2
		fullUnstamped.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "legacy unstamped reply 1"}}},
			{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "model-B"}, Content: []provider.Content{provider.TextBlock{Text: "reply 2 on B"}}},
		}
		fullUnstamped.TotalMsgs = len(fullUnstamped.Messages)
		if err := store.checkpointRecordV2(fullUnstamped); err != nil {
			t.Fatalf("checkpointRecordV2 unstamped: %v", err)
		}

		hotUnstamped := cloneRecord(fullUnstamped)
		hotUnstamped.HotBaseTurn = 2
		hotUnstamped.HotBaseMsgIdx = 2
		hotUnstamped.Messages = cloneMessages(fullUnstamped.Messages[2:])

		act2 := newSessionActor(hotUnstamped.ID, hotUnstamped, store, func(any) {}, nil, nil)
		go act2.run()
		defer func() { act2.control <- shutdownMsg{}; <-act2.done }()

		r2 := make(chan any, 1)
		act2.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_v2_unstamped_fork_t1", Keep: 1, Reply: r2}}
		res2 := (<-r2).(forkResult)
		if res2.Error != "" {
			t.Fatalf("v2 fork at unstamped turn 1 failed: %s", res2.Error)
		}
		forked2, _, err := store.loadSessionFused("lm_v2_unstamped_fork_t1")
		if err != nil {
			t.Fatalf("load v2 unstamped fork: %v", err)
		}
		if forked2.LastModel != "" {
			t.Fatalf("v2 mid-session fork with unstamped turn 1 inherited LastModel=%q, want empty (must never inherit model-B)", forked2.LastModel)
		}

		// Case 3: Full-history V2 fork with unstamped turns preserves parent LastModel.
		fullLegacy := newTestRecord("lm_v2_full_legacy")
		fullLegacy.CWD = dir
		fullLegacy.Model = "model-legacy"
		fullLegacy.LastModel = "model-legacy"
		fullLegacy.TurnSeq = 2
		fullLegacy.TotalTurns = 2
		fullLegacy.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "reply 1"}}},
			{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "reply 2"}}},
		}
		fullLegacy.TotalMsgs = len(fullLegacy.Messages)
		if err := store.checkpointRecordV2(fullLegacy); err != nil {
			t.Fatalf("checkpointRecordV2 legacy: %v", err)
		}

		hotLegacy := cloneRecord(fullLegacy)
		hotLegacy.HotBaseTurn = 2
		hotLegacy.HotBaseMsgIdx = 2
		hotLegacy.Messages = cloneMessages(fullLegacy.Messages[2:])

		act3 := newSessionActor(hotLegacy.ID, hotLegacy, store, func(any) {}, nil, nil)
		go act3.run()
		defer func() { act3.control <- shutdownMsg{}; <-act3.done }()

		r3 := make(chan any, 1)
		act3.inbox <- Envelope{Payload: forkReqMsg{NewID: "lm_v2_full_legacy_copy", Keep: 3, Reply: r3}}
		res3 := (<-r3).(forkResult)
		if res3.Error != "" {
			t.Fatalf("v2 full legacy fork failed: %s", res3.Error)
		}
		forked3, _, err := store.loadSessionFused("lm_v2_full_legacy_copy")
		if err != nil {
			t.Fatalf("load v2 full legacy fork: %v", err)
		}
		if forked3.LastModel != "model-legacy" {
			t.Fatalf("v2 full-history unstamped fork LastModel=%q, want model-legacy", forked3.LastModel)
		}
	})
}

func TestChildTranscriptFiltersModelSwitchHiddenAndCompaction(t *testing.T) {
	t.Parallel()

	msgs := []provider.Message{
		{
			Role:      provider.RoleUser,
			TurnIndex: 1,
			Content:   []provider.Content{provider.TextBlock{Text: "Real user question"}},
		},
		{
			Role:      provider.RoleUser,
			TurnIndex: 2,
			Meta:      map[string]string{"model_switch": "true", "from_model": "model-a", "to_model": "model-b"},
			Content:   []provider.Content{provider.TextBlock{Text: "<system-reminder><model_switch>MODEL_SWITCH_SYNTHETIC_SECRET</model_switch></system-reminder>"}},
		},
		{
			Role:      provider.RoleUser,
			TurnIndex: 2,
			Meta:      map[string]string{"hidden": "true"},
			Content:   []provider.Content{provider.TextBlock{Text: "HIDDEN_SYNTHETIC_SECRET"}},
		},
		{
			Role:      provider.RoleUser,
			TurnIndex: 2,
			Meta:      map[string]string{"compaction": "true"},
			Content:   []provider.Content{provider.TextBlock{Text: "COMPACTION_SYNTHETIC_SECRET"}},
		},
		{
			Role:      provider.RoleAssistant,
			TurnIndex: 2,
			Content:   []provider.Content{provider.TextBlock{Text: "Real assistant reply"}},
		},
	}

	out := formatSessionTranscript("worker-1", "sess_child_ms", "idle", msgs, 0, 0)
	if !strings.Contains(out, "Real user question") || !strings.Contains(out, "Real assistant reply") {
		t.Fatalf("expected real messages in child transcript:\n%s", out)
	}
	for _, hidden := range []string{"MODEL_SWITCH_SYNTHETIC_SECRET", "HIDDEN_SYNTHETIC_SECRET", "COMPACTION_SYNTHETIC_SECRET"} {
		if strings.Contains(out, hidden) {
			t.Fatalf("formatSessionTranscript leaked synthetic message %q:\n%s", hidden, out)
		}
	}
}

func TestTailCutRecomputesLastModelAcrossTruncateEditAndResend(t *testing.T) {
	t.Parallel()

	makeTwoTurnRec := func(id, dir string) *SessionRecord {
		rec := newTestRecord(id)
		rec.CWD = dir
		rec.Model = "provider/model-beta"
		rec.LastModel = "provider/model-beta"
		rec.TurnSeq = 2
		rec.TotalTurns = 2
		rec.Messages = []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Meta: map[string]string{"model": "provider/model-alpha"}, Content: []provider.Content{provider.TextBlock{Text: "reply 1"}}},
			{ID: "u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "provider/model-beta"}, Content: []provider.Content{provider.TextBlock{Text: "reply 2"}}},
		}
		rec.TotalMsgs = len(rec.Messages)
		return rec
	}

	startPersistedActor := func(t *testing.T, rec *SessionRecord, worker func(snap workerSnapshot, env workerEnv, ctx context.Context)) (*sessionActor, *diskStore, func()) {
		t.Helper()
		store := newDiskStore(t.TempDir())
		if err := store.saveSessionSync(rec); err != nil {
			t.Fatalf("saveSessionSync(%s): %v", rec.ID, err)
		}
		act := newSessionActor(rec.ID, rec, store, func(any) {}, nil, nil)
		if worker == nil {
			worker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
			}
		}
		act.startWorker = worker
		go act.run()
		return act, store, func() { act.control <- shutdownMsg{}; <-act.done }
	}

	t.Run("onEditRegenerate_cuts_to_turn1_and_to_empty", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		act, store, stop := startPersistedActor(t, makeTwoTurnRec("tailcut_edit_regen", dir), nil)
		defer stop()

		// Cut at keep=2 (keeps u1 + a1 -> model-alpha).
		r1 := make(chan any, 1)
		act.inbox <- Envelope{Payload: editRegenerateMsg{Keep: 2, Reply: r1}}
		if res := (<-r1).(promptResult); !res.Accepted {
			t.Fatalf("editRegenerate(2) rejected: %+v", res)
		}
		loaded1, _, err := store.loadSessionFused("tailcut_edit_regen")
		if err != nil {
			t.Fatalf("load after cut(2): %v", err)
		}
		if loaded1.LastModel != "provider/model-alpha" {
			t.Fatalf("LastModel after editRegenerate(2) = %q, want provider/model-alpha", loaded1.LastModel)
		}

		// Cut to empty (keep=0 -> LastModel cleared).
		r0 := make(chan any, 1)
		act.inbox <- Envelope{Payload: editRegenerateMsg{Keep: 0, Reply: r0}}
		if res := (<-r0).(promptResult); !res.Accepted {
			t.Fatalf("editRegenerate(0) rejected: %+v", res)
		}
		loaded0, _, err := store.loadSessionFused("tailcut_edit_regen")
		if err != nil {
			t.Fatalf("load after cut(0): %v", err)
		}
		if loaded0.LastModel != "" {
			t.Fatalf("LastModel after editRegenerate(0) = %q, want empty", loaded0.LastModel)
		}
	})

	t.Run("onTruncateAndRun_recomputes_lastModel_before_worker_snapshot", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seenLastModel := make(chan string, 1)
		worker := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			seenLastModel <- snap.lastModel
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
		}
		act, store, stop := startPersistedActor(t, makeTwoTurnRec("tailcut_trunc_run", dir), worker)
		defer stop()

		r := make(chan any, 1)
		act.inbox <- Envelope{Payload: truncateAndRunMsg{
			Keep:  2,
			Text:  "edited turn 2",
			Model: "provider/model-gamma",
			Reply: r,
		}}
		if res := (<-r).(truncateRunResult); res.Error != "" {
			t.Fatalf("truncateAndRun failed: %s", res.Error)
		}
		if got := <-seenLastModel; got != "provider/model-alpha" {
			t.Fatalf("worker snap.lastModel after truncateAndRun = %q, want provider/model-alpha", got)
		}
		waitActorIdle(t, act)
		loaded, _, err := store.loadSessionFused("tailcut_trunc_run")
		if err != nil {
			t.Fatalf("load after truncateAndRun: %v", err)
		}
		if loaded.LastModel != "provider/model-alpha" {
			t.Fatalf("persisted LastModel after truncateAndRun = %q, want provider/model-alpha", loaded.LastModel)
		}
	})

	t.Run("applyDiscardAndResend_recomputes_lastModel_before_worker_snapshot", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seenLastModel := make(chan string, 1)
		worker := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			seenLastModel <- snap.lastModel
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
		}
		act, store, stop := startPersistedActor(t, makeTwoTurnRec("tailcut_discard_resend", dir), worker)
		defer stop()

		r := make(chan any, 1)
		act.inbox <- Envelope{Payload: discardAndResendMsg{
			TurnID: 2,
			Text:   "retried turn 2",
			Model:  "provider/model-gamma",
			Reply:  r,
		}}
		if res := (<-r).(discardResendResult); res.Error != "" {
			t.Fatalf("discardAndResend failed: %s", res.Error)
		}
		if got := <-seenLastModel; got != "provider/model-alpha" {
			t.Fatalf("worker snap.lastModel after discardAndResend = %q, want provider/model-alpha", got)
		}
		waitActorIdle(t, act)
		loaded, _, err := store.loadSessionFused("tailcut_discard_resend")
		if err != nil {
			t.Fatalf("load after discardAndResend: %v", err)
		}
		if loaded.LastModel != "provider/model-alpha" {
			t.Fatalf("persisted LastModel after discardAndResend = %q, want provider/model-alpha", loaded.LastModel)
		}
	})
}
