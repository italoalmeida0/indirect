package main

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestMidToolBatchBgNoticeDoesNotSplitToolResultsOrDriftEvictedImages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_mid_batch_order",
		CWD:       dir,
		Title:     "mid batch ordering",
		Model:     "claude-sonnet-4-6",
		Status:    "idle",
		Options:   SessionOptions{Mode: "agentic", Access: "full", Effort: "none"},
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	stepReady := make(chan struct{})
	finishWorker := make(chan struct{})
	workerHistoryCh := make(chan []provider.Message, 1)

	imgBytes := []byte("fake-jpeg-color-guide-pixels")
	imgBlock := provider.ImageBlock{
		MimeType:   "image/jpeg",
		Data:       imgBytes,
		SourcePath: "1. COLOR GUIDE.jpg",
		Width:      1200,
		Height:     900,
	}
	imgBlock.SHA256 = provider.ImageKey(imgBlock)

	var a *sessionActor
	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		var ram []provider.Message
		appendBoth := func(m provider.Message) {
			if m.ID == "" {
				m.ID = provider.NewMessageID()
			}
			m.TurnIndex = snap.turnIndex
			ram = append(ram, m)
			env.inbox <- Envelope{
				Epoch:   snap.epoch,
				Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)},
			}
		}

		// [0] Initial user prompt
		appendBoth(provider.Message{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: "inspect color guide"}},
		})

		// Initial refresh before step 1 LLM call
		r0 := make(chan any, 1)
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
		res0 := (<-r0).(workerRefreshResult)
		if res0.stale {
			return
		}
		ram = append(ram, res0.context...)

		// [1] Assistant issues two parallel tool calls: bash (T1) and read (T2)
		appendBoth(provider.Message{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "call_bash_1", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 1"}`)},
				provider.ToolCallBlock{ID: "call_read_2", Name: "read", Arguments: json.RawMessage(`{"path":"1. COLOR GUIDE.jpg"}`)},
			},
		})

		// [2] T1 (bash) auto-backgrounds and emits its tool_result
		appendBoth(provider.Message{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{
					CallID:  "call_bash_1",
					Content: []provider.Content{provider.TextBlock{Text: "Command auto-backgrounded as job_bg_1"}},
				},
			},
		})

		// Signal the test to inject bgNoticeMsg + subagentNoticeMsg WHILE T2 is still executing!
		close(stepReady)
		<-finishWorker

		// [3] T2 (read) finishes with the image payload
		appendBoth(provider.Message{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{
					CallID: "call_read_2",
					Content: []provider.Content{
						provider.TextBlock{Text: "Read image 1. COLOR GUIDE.jpg"},
						imgBlock,
					},
				},
			},
		})

		// Step 2 workerRefreshMsg: must flush deferred notices AFTER [3]=tool(T2)
		r1 := make(chan any, 1)
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r1}}
		res1 := (<-r1).(workerRefreshResult)
		if res1.stale {
			return
		}
		ram = append(ram, res1.context...)

		// Worker vision_digest records eviction for the image at RAM index [3], block 0.
		imgKey := provider.ImageKey(imgBlock)
		occKey := core.ImageOccurrenceKey(3, 0, imgKey)
		comp := &core.CompactionState{
			EvictedImages: map[string]bool{occKey: true},
			ImageDigests:  map[string]string{imgKey: "- Palette: primary #112233, accent #FF5500"},
		}
		env.inbox <- Envelope{
			Epoch:   snap.epoch,
			Payload: walAppendMsg{gen: snap.gen, ev: walEvent{Type: walTypeCompaction, Compaction: comp}},
		}

		// [6] Final assistant reply
		appendBoth(provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "All inspected."}},
		})

		workerHistoryCh <- ram
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerFinishedMsg{gen: snap.gen}}
	}

	a = newSessionActor(rec.ID, rec, store, nil, newBGSupervisor(dir), nil)
	a.startWorker = workerFn
	a.supCfg.store(&DaemonConfig{HostID: "h1", Settings: HarnessSettings{NoAutoTitle: true}})
	go a.run()
	defer func() {
		a.control <- shutdownMsg{}
		<-a.done
	}()

	promptReply := make(chan any, 1)
	a.inbox <- Envelope{Payload: userPromptMsg{Text: "inspect color guide", Reply: promptReply}}
	if res := (<-promptReply).(promptResult); !res.Accepted {
		t.Fatalf("prompt rejected: %+v", res)
	}

	// Wait until assistant(T1,T2) and tool(T1) have been sent, while T2 is still executing.
	<-stepReady
	syncActor := func() {
		ch := make(chan struct{})
		a.inbox <- Envelope{Payload: hookMsg{fn: func() { close(ch) }}}
		<-ch
	}
	syncActor()

	// Deliver bgNoticeMsg (plus a duplicate retry) AND subagentNoticeMsg MID-TOOL-BATCH!
	a.inbox <- Envelope{Payload: bgNoticeMsg{JobID: "job_bg_1", Text: "Background job_bg_1 finished", Finished: true}}
	a.inbox <- Envelope{Payload: bgNoticeMsg{JobID: "job_bg_1", Text: "Background job_bg_1 finished", Finished: true}}
	a.inbox <- Envelope{Payload: subagentNoticeMsg{NoticeID: "sub_n1", ChildSessionID: "sess_child_1", Text: "Subagent finished"}}
	syncActor()

	// Verify mid-batch invariants:
	// 1) Neither notice was appended into a.rec.Messages while tool_result(T2) is still pending!
	// 2) bgNoticeMsg was NOT acked yet (crash-durable)!
	var midRoles []provider.Role
	var deferredCount int
	checkDone := make(chan struct{})
	a.inbox <- Envelope{Payload: hookMsg{fn: func() {
		for _, m := range a.rec.Messages {
			midRoles = append(midRoles, m.Role)
		}
		deferredCount = len(a.deferredNotices)
		close(checkDone)
	}}}
	<-checkDone
	if len(midRoles) != 3 || midRoles[0] != provider.RoleUser || midRoles[1] != provider.RoleAssistant || midRoles[2] != provider.RoleTool {
		t.Fatalf("mid-batch notices polluted transcript before tool_result(T2): roles=%v", midRoles)
	}
	if deferredCount != 2 {
		t.Fatalf("expected 2 deduplicated deferred notices (bg + subagent), got %d", deferredCount)
	}
	if len(a.bg.inbox) != 0 {
		t.Fatalf("mid-batch deferred bgNoticeMsg must NOT be acknowledged before durable flush (got %d acks)", len(a.bg.inbox))
	}

	// Let T2 finish and run workerRefreshMsg + compaction + turn completion.
	close(finishWorker)
	workerRAM := <-workerHistoryCh

	// Wait for actor to settle back to idle after finishTurn commits WAL -> disk.
	deadline := time.Now().Add(3 * time.Second)
	for {
		repCh := make(chan any, 1)
		a.control <- watchdogPingMsg{Reply: repCh}
		if (<-repCh).(watchdogReport).State == stateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("actor did not finish turn to idle")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Verify bgAckMsg was delivered once flushed durably.
	select {
	case env := <-a.bg.inbox:
		ack, ok := env.Payload.(bgAckMsg)
		if !ok || ack.JobID != "job_bg_1" {
			t.Fatalf("unexpected bg ack payload: %+v", env.Payload)
		}
	default:
		t.Fatal("expected bgAckMsg after durable flush on workerRefreshMsg")
	}

	// Reload persisted session from disk and assert 100% RAM == disk index parity!
	disk, err := store.loadSession(rec.ID)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	if len(disk.Messages) != len(workerRAM) {
		t.Fatalf("RAM/disk length mismatch: disk=%d ram=%d", len(disk.Messages), len(workerRAM))
	}
	wantRoles := []provider.Role{
		provider.RoleUser,      // [0] prompt
		provider.RoleAssistant, // [1] tool_use(T1, T2)
		provider.RoleTool,      // [2] tool_result(T1)
		provider.RoleTool,      // [3] tool_result(T2 + image)
		provider.RoleUser,      // [4] background_delivery
		provider.RoleUser,      // [5] subagent_delivery
		provider.RoleAssistant, // [6] final reply
	}
	for i, wantRole := range wantRoles {
		if disk.Messages[i].Role != wantRole {
			t.Fatalf("disk.Messages[%d].Role = %s, want %s", i, disk.Messages[i].Role, wantRole)
		}
		if disk.Messages[i].ID != workerRAM[i].ID {
			t.Fatalf("index %d ID drift between RAM (%s) and disk (%s)", i, workerRAM[i].ID, disk.Messages[i].ID)
		}
	}
	if disk.Messages[4].Meta["background_delivery"] != "job_bg_1" {
		t.Fatalf("expected disk[4] to carry background_delivery=job_bg_1, got %+v", disk.Messages[4].Meta)
	}
	if disk.Messages[5].Meta["subagent_notice_id"] != "sub_n1" {
		t.Fatalf("expected disk[5] to carry subagent_notice_id=sub_n1, got %+v", disk.Messages[5].Meta)
	}

	// Turn 2 reload check: seed a fresh core.Agent from disk and verify the evicted image at index [3]
	// stays dehydrated to its [Visual Digest — ...] block and is NEVER resurrected!
	ag2 := core.NewAgent(nil, "claude-sonnet-4-6", "sys", core.NewRegistry())
	ag2.SetBaseMsgIdx(disk.HotBaseMsgIdx)
	ag2.SetMessages(disk.Messages)
	ag2.SeedCompactionState(disk.Compaction)
	_, _, wireMsgs := ag2.ContextSnapshot()
	liveImgs := 0
	foundDigest := false
	for _, m := range wireMsgs {
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				liveImgs++
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if _, ok := inner.(provider.ImageBlock); ok {
						liveImgs++
					}
					if tb, ok := inner.(provider.TextBlock); ok && strings.Contains(tb.Text, "[Visual Digest — 1. COLOR GUIDE.jpg") && strings.Contains(tb.Text, "#FF5500") {
						foundDigest = true
					}
				}
			}
		}
	}
	if liveImgs != 0 {
		t.Fatalf("evicted image resurrected on Turn 2 replay! live wire images = %d", liveImgs)
	}
	if !foundDigest {
		t.Fatalf("expected Turn 2 projected wire messages to preserve [Visual Digest — 1. COLOR GUIDE.jpg]")
	}
}

func TestMidToolBatchBgNoticeCrashDurableBeforeRefresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_mid_batch_crash",
		CWD:       dir,
		Title:     "crash durability",
		Model:     "m",
		Status:    "idle",
		Options:   SessionOptions{Mode: "agentic", Access: "full", Effort: "none"},
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	midBatch := make(chan struct{})
	dieNow := make(chan struct{})
	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		sendMsg := func(m provider.Message) {
			m.ID = provider.NewMessageID()
			m.TurnIndex = snap.turnIndex
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)}}
		}
		sendMsg(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "go"}}})
		sendMsg(provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{}`)},
			provider.ToolCallBlock{ID: "t2", Name: "read", Arguments: json.RawMessage(`{}`)},
		}})
		sendMsg(provider.Message{Role: provider.RoleTool, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "t1", Content: []provider.Content{provider.TextBlock{Text: "bg"}}},
		}})
		close(midBatch)
		<-dieNow
		// Turn dies before T2 completes and before any workerRefreshMsg!
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerFinishedMsg{gen: snap.gen, err: "simulated crash"}}
	}

	a := newSessionActor(rec.ID, rec, store, nil, newBGSupervisor(dir), nil)
	a.startWorker = workerFn
	a.supCfg.store(&DaemonConfig{HostID: "h1", Settings: HarnessSettings{NoAutoTitle: true}})
	go a.run()
	defer func() {
		a.control <- shutdownMsg{}
		<-a.done
	}()

	pr := make(chan any, 1)
	a.inbox <- Envelope{Payload: userPromptMsg{Text: "go", Reply: pr}}
	if res := (<-pr).(promptResult); !res.Accepted {
		t.Fatalf("prompt rejected: %+v", res)
	}

	<-midBatch
	syncActor := func() {
		ch := make(chan struct{})
		a.inbox <- Envelope{Payload: hookMsg{fn: func() { close(ch) }}}
		<-ch
	}
	syncActor()

	a.inbox <- Envelope{Payload: bgNoticeMsg{JobID: "job_crash_1", Text: "finished while dying", Finished: true}}
	syncActor()

	close(dieNow)
	deadline := time.Now().Add(3 * time.Second)
	for {
		repCh := make(chan any, 1)
		a.control <- watchdogPingMsg{Reply: repCh}
		if (<-repCh).(watchdogReport).State == stateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("actor did not finish failed turn")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Must remain UNACKNOWLEDGED so bgSupervisor retains and redelivers it after recovery.
	if len(a.bg.inbox) != 0 {
		t.Fatalf("deferred notice was acknowledged despite turn dying before refresh!")
	}
	disk, err := store.loadSession(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range disk.Messages {
		if m.Meta["background_delivery"] == "job_crash_1" {
			t.Fatalf("notice was persisted into an incomplete tool batch on failed turn: %+v", disk.Messages)
		}
	}
}

func TestDeferredBgNoticeWakesIdleOnCleanTurnEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_wake_on_end",
		CWD:       dir,
		Title:     "wake on end",
		Model:     "m",
		Status:    "idle",
		Options:   SessionOptions{Mode: "agentic", Access: "full", Effort: "none"},
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	inOneTurn := make(chan struct{})
	finishTurn1 := make(chan struct{})
	wakeMetaCh := make(chan map[string]string, 1)
	turnCount := 0

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		turnCount++
		if turnCount == 1 {
			mUser := provider.Message{ID: provider.NewMessageID(), Role: provider.RoleUser, TurnIndex: snap.turnIndex, Content: []provider.Content{provider.TextBlock{Text: "first"}}}
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(mUser)}}
			r := make(chan any, 1)
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r}}
			<-r
			close(inOneTurn)
			<-finishTurn1
			// Complete turn 1 cleanly WITHOUT another workerRefreshMsg!
			mAsst := provider.Message{ID: provider.NewMessageID(), Role: provider.RoleAssistant, TurnIndex: snap.turnIndex, Content: []provider.Content{provider.TextBlock{Text: "done first"}}}
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(mAsst)}}
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerFinishedMsg{gen: snap.gen}}
			return
		}
		wakeMetaCh <- snap.promptMeta
		mWake := provider.Message{ID: provider.NewMessageID(), Role: provider.RoleUser, TurnIndex: snap.turnIndex, Meta: snap.promptMeta, Content: []provider.Content{provider.TextBlock{Text: snap.prompt}}}
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(mWake)}}
		mAns := provider.Message{ID: provider.NewMessageID(), Role: provider.RoleAssistant, TurnIndex: snap.turnIndex, Content: []provider.Content{provider.TextBlock{Text: "handled bg"}}}
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(mAns)}}
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerFinishedMsg{gen: snap.gen}}
	}

	a := newSessionActor(rec.ID, rec, store, nil, newBGSupervisor(dir), nil)
	a.startWorker = workerFn
	a.supCfg.store(&DaemonConfig{HostID: "h1", Settings: HarnessSettings{NoAutoTitle: true}})
	go a.run()
	defer func() {
		a.control <- shutdownMsg{}
		<-a.done
	}()

	pr := make(chan any, 1)
	a.inbox <- Envelope{Payload: userPromptMsg{Text: "first", Reply: pr}}
	if res := (<-pr).(promptResult); !res.Accepted {
		t.Fatalf("prompt rejected: %+v", res)
	}
	<-inOneTurn

	// Background job finishes while Turn 1 is streaming its final answer.
	a.inbox <- Envelope{Payload: bgNoticeMsg{JobID: "late_bg_1", Text: "late bg done", Finished: true}}
	syncCh := make(chan struct{})
	a.inbox <- Envelope{Payload: hookMsg{fn: func() { close(syncCh) }}}
	<-syncCh
	if len(a.bg.inbox) != 0 {
		t.Fatal("bg notice arriving during streaming must remain deferred/unacked until consumed or woken")
	}

	close(finishTurn1)

	select {
	case meta := <-wakeMetaCh:
		if meta["background_delivery"] != "late_bg_1" {
			t.Fatalf("expected wake-up turn with background_delivery=late_bg_1, got %+v", meta)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deferred bg notice never woke idle session after Turn 1 finished without another refresh")
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		repCh := make(chan any, 1)
		a.control <- watchdogPingMsg{Reply: repCh}
		if (<-repCh).(watchdogReport).State == stateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wake-up turn did not settle to idle")
		}
		time.Sleep(5 * time.Millisecond)
	}

	select {
	case env := <-a.bg.inbox:
		if ack, ok := env.Payload.(bgAckMsg); !ok || ack.JobID != "late_bg_1" {
			t.Fatalf("unexpected ack: %+v", env.Payload)
		}
	default:
		t.Fatal("expected bgAckMsg once wake-up turn started")
	}

	disk, err := store.loadSession(rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(disk.Messages) != 4 ||
		disk.Messages[0].Role != provider.RoleUser ||
		disk.Messages[1].Role != provider.RoleAssistant ||
		disk.Messages[2].Role != provider.RoleUser ||
		disk.Messages[2].Meta["background_delivery"] != "late_bg_1" ||
		disk.Messages[3].Role != provider.RoleAssistant {
		t.Fatalf("unexpected final transcript ordering: %+v", disk.Messages)
	}
}

func TestMidToolBatchSkillDeactivationDeferredAndAligned(t *testing.T) {

	a := reviewActor(t)
	a.state, a.gen, a.rec.TurnSeq = stateRunning, 1, 1
	a.rec.Skills = map[string]skills.SessionSkill{"s1": {Priority: 1, Active: true, ByAI: true}}
	a.rec.Messages = []provider.Message{
		{ID: "u0", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "go"}}},
		{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{
			provider.ToolCallBlock{ID: "tc1", Name: "bash", Arguments: json.RawMessage(`{}`)},
			provider.ToolCallBlock{ID: "tc2", Name: "read", Arguments: json.RawMessage(`{}`)},
		}},
		{ID: "t1", Role: provider.RoleTool, TurnIndex: 1, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "tc1", Content: []provider.Content{provider.TextBlock{Text: "ok1"}}},
		}},
	}

	// Deactivate skill while tc2 is still open -> MUST defer, NOT split [t1, t2]!
	a.noticeSkillDeactivation("s1")
	if len(a.rec.Messages) != 3 {
		t.Fatalf("skill notice split open tool batch: len=%d", len(a.rec.Messages))
	}
	if len(a.deferredNotices) != 1 || a.deferredNotices[0].kind != "skill" {
		t.Fatalf("expected 1 deferred skill notice, got %+v", a.deferredNotices)
	}

	// Now tc2 arrives -> refresh flushes skill notice cleanly at index [4].
	a.rec.Messages = append(a.rec.Messages, provider.Message{
		ID: "t2", Role: provider.RoleTool, TurnIndex: 1,
		Content: []provider.Content{provider.ToolResultBlock{CallID: "tc2", Content: []provider.Content{provider.TextBlock{Text: "ok2"}}}},
	})
	a.flushDeferredNoticesForRefresh()
	if len(a.rec.Messages) != 5 || a.rec.Messages[3].Role != provider.RoleTool || a.rec.Messages[4].Meta[skillNoticeMetaKey] != "s1" {
		t.Fatalf("skill notice did not flush cleanly after tool batch: %+v", a.rec.Messages)
	}
	if len(a.pendingContext) != 1 || a.pendingContext[0].Meta[skillNoticeMetaKey] != "s1" {
		t.Fatalf("skill notice missing from pendingContext: %+v", a.pendingContext)
	}
}

func TestMidToolBatchSwarmMentionDoesNotSplitToolResultsOrDriftEvictedImages(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	midBatchReady := make(chan struct{})
	releaseT2 := make(chan struct{})
	workerHistoryCh := make(chan []provider.Message, 1)
	stopHookErrCh := make(chan error, 1)
	var workerTurns atomic.Int32

	imgBytes := []byte("fake-jpeg-screens-mockup-pixels")
	imgBlock := provider.ImageBlock{
		MimeType:   "image/jpeg",
		Data:       imgBytes,
		SourcePath: "2. SCREENS MOCKUP.jpg",
		Width:      1200,
		Height:     900,
	}
	imgBlock.SHA256 = provider.ImageKey(imgBlock)

	var h *swarmTestHarness
	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind != SessionKindSwarmWorker || snap.agentName != "frontend-screens" {
			finishWorkerMsg(env, snap, "", "")
			return
		}
		turn := workerTurns.Add(1)
		if turn > 1 {
			finishWorkerMsg(env, snap, "", "")
			return
		}
		var ram []provider.Message
		appendBoth := func(m provider.Message) {
			if m.ID == "" {
				m.ID = provider.NewMessageID()
			}
			m.TurnIndex = snap.turnIndex
			ram = append(ram, m)
			env.inbox <- Envelope{
				Epoch:   snap.epoch,
				Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)},
			}
		}

		// [0] Initial startup brief prompt
		appendBoth(provider.Message{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: snap.prompt}},
			Meta:    snap.promptMeta,
		})

		// Initial refresh before step 1 LLM call
		r0 := make(chan any, 1)
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
		res0 := (<-r0).(workerRefreshResult)
		if res0.stale {
			return
		}
		ram = append(ram, res0.context...)

		// [1] Assistant issues two parallel tool calls: bash (T1) and read (T2)
		appendBoth(provider.Message{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{ID: "call_bash_1", Name: "bash", Arguments: json.RawMessage(`{"command":"vite build"}`)},
				provider.ToolCallBlock{ID: "call_read_2", Name: "read", Arguments: json.RawMessage(`{"path":"2. SCREENS MOCKUP.jpg"}`)},
			},
		})

		// [2] T1 completes first while T2 is still running
		appendBoth(provider.Message{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{
					CallID:  "call_bash_1",
					Content: []provider.Content{provider.TextBlock{Text: "build running"}},
				},
			},
		})

		// Signal test to post urgent @frontend-screens board mention MID-TOOL-BATCH!
		close(midBatchReady)
		<-releaseT2

		// [3] T2 completes with the image payload
		appendBoth(provider.Message{
			Role: provider.RoleTool,
			Content: []provider.Content{
				provider.ToolResultBlock{
					CallID: "call_read_2",
					Content: []provider.Content{
						provider.TextBlock{Text: "Read image 2. SCREENS MOCKUP.jpg"},
						imgBlock,
					},
				},
			},
		})

		// Step 2 workerRefreshMsg: must flush deferred swarm mid-turn notice AFTER [3]=tool(T2)
		r1 := make(chan any, 1)
		env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r1}}
		res1 := (<-r1).(workerRefreshResult)
		if res1.stale {
			return
		}
		ram = append(ram, res1.context...)

		// Worker vision_digest evicts the image at RAM index [3], block 0.
		imgKey := provider.ImageKey(imgBlock)
		occKey := core.ImageOccurrenceKey(3, 0, imgKey)
		comp := &core.CompactionState{
			EvictedImages: map[string]bool{occKey: true},
			ImageDigests:  map[string]string{imgKey: "- Mockup: screens2 layout palette #224466"},
		}
		env.inbox <- Envelope{
			Epoch:   snap.epoch,
			Payload: walAppendMsg{gen: snap.gen, ev: walEvent{Type: walTypeCompaction, Compaction: comp}},
		}

		// [5] Final assistant reply
		appendBoth(provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: "Created web/src/screens2/screens.css."}},
		})

		// Worker parks via Stop hook WITHOUT calling read_board/post_message:
		// already-absorbed mid-turn mention MUST NOT spuriously block parking!
		if nudge, ok := h.swarms.OnTurnNaturalStop(ctx, snap.swarmID, env.actorID, snap.swarmLeaseEpoch); !ok || nudge != "" {
			stopHookErrCh <- fmt.Errorf("unexpected Stop hook block after mid-turn absorb: ok=%v nudge=%q", ok, nudge)
		} else {
			stopHookErrCh <- nil
		}

		workerHistoryCh <- ram
		finishWorkerMsg(env, snap, "", "")
	}

	h = newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_midturn_batch")
	ctx := context.Background()

	// Add peer frontend-core (finishes quickly) and frontend-screens (stays mid-tool-batch).
	coreAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "frontend-core", Brief: "Build core screens",
	})
	if err != nil {
		t.Fatalf("add frontend-core: %v", err)
	}
	coreConv := coreAdd.Details["conversation_id"].(string)

	screensAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "frontend-screens", Brief: "Build screens2",
	})
	if err != nil {
		t.Fatalf("add frontend-screens: %v", err)
	}
	screensConv := screensAdd.Details["conversation_id"].(string)

	select {
	case <-midBatchReady:
	case <-time.After(3 * time.Second):
		t.Fatal("frontend-screens did not reach mid-tool-batch")
	}

	// Sync frontend-screens sessionActor so [0],[1],[2] are in a.rec.Messages.
	rScreens := h.sup.route(screensConv, false)
	if rScreens.Error != "" {
		t.Fatalf("route frontend-screens: %s", rScreens.Error)
	}
	syncScreens := func() {
		ch := make(chan struct{})
		rScreens.Inbox <- Envelope{Payload: hookMsg{fn: func() { close(ch) }}}
		<-ch
	}
	syncScreens()

	// frontend-core urgently mentions @frontend-screens MID-TOOL-BATCH!
	postOut, err := h.swarms.PostBoardMessage(ctx, coreConv, 0, tools.SwarmPostRequest{
		Text: "@frontend-screens URGENT: web/src/screens2/screens.css is missing, breaking vite build!",
	})
	if err != nil {
		t.Fatalf("post urgent mention: %v", err)
	}
	urgentSeq := postOut.Details["seq"].(int)
	wantWakeID := fmt.Sprintf("sw_frontend-screens_%d", urgentSeq)

	// Wait until sessionActor buffers the mid-turn notice in deferredNotices.
	var midRoles []provider.Role
	var deferredCount int
	h.waitFor(3*time.Second, "mid-turn swarm notice buffered in deferredNotices", func() bool {
		ch := make(chan struct{})
		var roles []provider.Role
		var defCnt int
		rScreens.Inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
			for _, m := range act.rec.Messages {
				roles = append(roles, m.Role)
			}
			defCnt = len(act.deferredNotices)
			close(ch)
		}}}
		<-ch
		midRoles = roles
		deferredCount = defCnt
		return defCnt == 1
	})

	// Mid-batch invariants:
	// 1. Transcript NOT split: still [user, assistant(T1,T2), tool(T1)].
	// 2. Durable PendingWakes STILL retains sw_frontend-screens_<seq> (unacked!).
	if len(midRoles) != 3 || midRoles[0] != provider.RoleUser || midRoles[1] != provider.RoleAssistant || midRoles[2] != provider.RoleTool {
		t.Fatalf("mid-turn swarm mention split open tool batch before tool_result(T2): roles=%v", midRoles)
	}
	if deferredCount != 1 {
		t.Fatalf("expected 1 deferred swarm notice, got %d", deferredCount)
	}
	stPath := swarmStatePath(h.swarms.rootDir(), coord.ID)
	stMid, err := loadSwarmDiskState(stPath)
	if err != nil {
		t.Fatalf("load state.json mid-batch: %v", err)
	}
	foundPendingMid := false
	for _, w := range stMid.PendingWakes {
		if w.Member == "frontend-screens" && w.ID == wantWakeID {
			foundPendingMid = true
		}
	}
	if !foundPendingMid {
		t.Fatalf("expected durable PendingWakes entry %q to remain unacked before workerRefreshMsg, got %+v", wantWakeID, stMid.PendingWakes)
	}

	// Release T2 -> flush at workerRefreshMsg -> park cleanly!
	close(releaseT2)
	workerRAM := <-workerHistoryCh
	if serr := <-stopHookErrCh; serr != nil {
		t.Fatal(serr)
	}

	h.waitFor(3*time.Second, "frontend-screens returns to waiting", func() bool {
		if h.swarms.IsSessionTurnRunning(screensConv) {
			return false
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "frontend-screens" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Wait briefly to prove NO duplicate wake turn fires after parking!
	time.Sleep(150 * time.Millisecond)
	if got := workerTurns.Load(); got != 1 {
		t.Fatalf("mid-turn absorbed mention caused duplicate wake after parking: turns=%d (want 1)", got)
	}

	// PendingWakes for frontend-screens must now be empty on disk.
	stAfter, err := loadSwarmDiskState(stPath)
	if err != nil {
		t.Fatalf("load state.json after turn: %v", err)
	}
	for _, w := range stAfter.PendingWakes {
		if w.Member == "frontend-screens" {
			t.Fatalf("expected PendingWakes cleared for frontend-screens after mid-turn absorb, still has %+v", w)
		}
	}

	// Reload persisted worker transcript from disk: 100% RAM == disk index parity!
	disk, err := newDiskStore(h.dataDir).loadSession(screensConv)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	if len(disk.Messages) != len(workerRAM) {
		t.Fatalf("RAM/disk length mismatch: disk=%d ram=%d", len(disk.Messages), len(workerRAM))
	}
	wantRoles := []provider.Role{
		provider.RoleUser,      // [0] startup brief
		provider.RoleAssistant, // [1] tool_use(T1, T2)
		provider.RoleTool,      // [2] tool_result(T1)
		provider.RoleTool,      // [3] tool_result(T2 + image)
		provider.RoleUser,      // [4] mid-turn swarm mention
		provider.RoleAssistant, // [5] final reply
	}
	for i, wantRole := range wantRoles {
		if disk.Messages[i].Role != wantRole {
			t.Fatalf("disk.Messages[%d].Role = %s, want %s", i, disk.Messages[i].Role, wantRole)
		}
		if disk.Messages[i].ID != workerRAM[i].ID {
			t.Fatalf("index %d ID drift between RAM (%s) and disk (%s)", i, workerRAM[i].ID, disk.Messages[i].ID)
		}
	}
	noticeMsg := disk.Messages[4]
	if noticeMsg.Meta["swarm_delivery"] != "true" || noticeMsg.Meta["swarm_midturn"] != "true" || noticeMsg.Meta["swarm_wake_id"] != wantWakeID {
		t.Fatalf("unexpected mid-turn notice meta: %+v", noticeMsg.Meta)
	}
	noticeText := noticeMsg.Content[0].(provider.TextBlock).Text
	for _, want := range []string{
		fmt.Sprintf("#%d", urgentSeq),
		"@frontend-core",
		"#main",
		"web/src/screens2/screens.css",
		"read_board",
	} {
		if !strings.Contains(noticeText, want) {
			t.Fatalf("mid-turn notice text missing %q:\n%s", want, noticeText)
		}
	}

	// Turn 2 reload check: EvictedImages at index [3] stays dehydrated (zero drift)!
	ag2 := core.NewAgent(nil, "claude-sonnet-4-6", "sys", core.NewRegistry())
	ag2.SetBaseMsgIdx(disk.HotBaseMsgIdx)
	ag2.SetMessages(disk.Messages)
	ag2.SeedCompactionState(disk.Compaction)
	_, _, wireMsgs := ag2.ContextSnapshot()
	liveImgs := 0
	foundDigest := false
	for _, m := range wireMsgs {
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				liveImgs++
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if _, ok := inner.(provider.ImageBlock); ok {
						liveImgs++
					}
					if tb, ok := inner.(provider.TextBlock); ok && strings.Contains(tb.Text, "[Visual Digest — 2. SCREENS MOCKUP.jpg") && strings.Contains(tb.Text, "#224466") {
						foundDigest = true
					}
				}
			}
		}
	}
	if liveImgs != 0 {
		t.Fatalf("evicted image resurrected on Turn 2 replay! live wire images = %d", liveImgs)
	}
	if !foundDigest {
		t.Fatalf("expected Turn 2 projected wire messages to preserve [Visual Digest — 2. SCREENS MOCKUP.jpg]")
	}
}

func TestMidToolBatchSwarmMentionCrashDurableFallbackWake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		crashErr  string
		openBatch bool
	}{
		{name: "crash_mid_tool_batch_before_refresh", crashErr: "simulated crash", openBatch: true},
		{name: "clean_exit_without_second_refresh", crashErr: "", openBatch: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			inTurn1 := make(chan struct{})
			finishTurn1 := make(chan struct{})
			var mu sync.Mutex
			var turnPrompts []string
			var turn1Finished atomic.Bool

			workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
				if snap.sessionKind != SessionKindSwarmWorker || snap.agentName != "worker-fb" {
					finishWorkerMsg(env, snap, "", "")
					return
				}
				mu.Lock()
				turnPrompts = append(turnPrompts, snap.prompt)
				turnNum := len(turnPrompts)
				mu.Unlock()

				sendMsg := func(m provider.Message) {
					m.ID = provider.NewMessageID()
					m.TurnIndex = snap.turnIndex
					env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)}}
				}

				if turnNum == 1 {
					sendMsg(provider.Message{
						Role:    provider.RoleUser,
						Content: []provider.Content{provider.TextBlock{Text: snap.prompt}},
						Meta:    snap.promptMeta,
					})
					r0 := make(chan any, 1)
					env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
					<-r0
					if tc.openBatch {
						sendMsg(provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{ID: "t1", Name: "bash", Arguments: json.RawMessage(`{}`)},
								provider.ToolCallBlock{ID: "t2", Name: "read", Arguments: json.RawMessage(`{}`)},
							},
						})
						sendMsg(provider.Message{
							Role: provider.RoleTool,
							Content: []provider.Content{
								provider.ToolResultBlock{CallID: "t1", Content: []provider.Content{provider.TextBlock{Text: "partial"}}},
							},
						})
					}
					close(inTurn1)
					<-finishTurn1
					// Exit/crash BEFORE calling another workerRefreshMsg!
					if !tc.openBatch {
						sendMsg(provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "finishing turn 1 before seeing mention"}},
						})
					}
					turn1Finished.Store(true)
					finishWorkerMsg(env, snap, tc.crashErr, "")
					return
				}

				// Turn 2 (durable fallback wake): record prompt and finish cleanly.
				sendMsg(provider.Message{
					Role:    provider.RoleUser,
					Content: []provider.Content{provider.TextBlock{Text: snap.prompt}},
					Meta:    snap.promptMeta,
				})
				sendMsg(provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "handled fallback wake"}},
				})
				finishWorkerMsg(env, snap, "", "")
			}

			h := newSwarmTestHarness(t, workDir, workerFn)
			coord := h.createCoordinator("sess_coord_fb_" + tc.name[:5])
			ctx := context.Background()

			addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
				Action: "add", Name: "worker-fb", Brief: "Initial work",
			})
			if err != nil {
				t.Fatalf("add worker-fb: %v", err)
			}
			workerConv := addOut.Details["conversation_id"].(string)

			select {
			case <-inTurn1:
			case <-time.After(3 * time.Second):
				t.Fatal("worker-fb did not reach turn 1")
			}

			// Post urgent @worker-fb while worker-fb is mid-turn.
			postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
				Text: "@worker-fb critical update that must never be lost",
			})
			if err != nil {
				t.Fatalf("post mention: %v", err)
			}
			mentionSeq := postOut.Details["seq"].(int)

			// Wait until sessionActor buffers the deferred mid-turn notice.
			rW := h.sup.route(workerConv, false)
			if rW.Error != "" {
				t.Fatalf("route worker-fb: %s", rW.Error)
			}
			h.waitFor(3*time.Second, "deferred swarm notice queued", func() bool {
				ch := make(chan struct{})
				var cnt int
				rW.Inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
					cnt = len(act.deferredNotices)
					close(ch)
				}}}
				<-ch
				return cnt == 1
			})

			// Crash / exit Turn 1 WITHOUT another workerRefreshMsg!
			close(finishTurn1)

			// Durable fallback wake MUST fire Turn 2 carrying [swarm] new board message #<mentionSeq>!
			h.waitFor(5*time.Second, "durable fallback wake fires Turn 2", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(turnPrompts) >= 2
			})

			h.waitFor(3*time.Second, "worker-fb finishes Turn 2 cleanly", func() bool {
				if h.swarms.IsSessionTurnRunning(workerConv) {
					return false
				}
				snap := h.swarms.GetSwarm(coord.ID, 50)
				for _, m := range snap.Members {
					if m.Name == "worker-fb" && m.RunState == swarmRunWaiting {
						return true
					}
				}
				return false
			})

			mu.Lock()
			if len(turnPrompts) != 2 {
				t.Fatalf("expected exactly 2 turns (initial + durable fallback wake), got %d", len(turnPrompts))
			}
			gotTurn2 := turnPrompts[1]
			mu.Unlock()

			wantHeader := fmt.Sprintf("[swarm] new board message #%d", mentionSeq)
			if !strings.Contains(gotTurn2, wantHeader) {
				t.Fatalf("Turn 2 durable fallback prompt missing %q:\n%s", wantHeader, gotTurn2)
			}

			// Verify Turn 1 transcript was NOT polluted with any swarm_midturn message!
			disk, err := newDiskStore(h.dataDir).loadSession(workerConv)
			if err != nil {
				t.Fatalf("loadSession: %v", err)
			}
			for _, m := range disk.Messages {
				if m.Meta["swarm_midturn"] == "true" {
					t.Fatalf("unconsumed mid-turn notice leaked into Turn 1 transcript before refresh: %+v", m)
				}
			}
		})
	}
}
