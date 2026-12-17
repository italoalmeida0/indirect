package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestMidToolBatchBgNoticeDoesNotSplitToolResultsOrDriftEvictedImages(t *testing.T) {
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_mid_batch_order",
		CWD:       dir,
		Title:     "mid batch ordering",
		Model:     "claude-sonnet-4-6",
		Status:    "idle",
		Options:   SessionOptions{Mode: "build", Access: "full", Effort: "none"},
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
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_mid_batch_crash",
		CWD:       dir,
		Title:     "crash durability",
		Model:     "m",
		Status:    "idle",
		Options:   SessionOptions{Mode: "build", Access: "full", Effort: "none"},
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
	dir := t.TempDir()
	store := newDiskStore(dir)
	rec := &SessionRecord{
		ID:        "sess_wake_on_end",
		CWD:       dir,
		Title:     "wake on end",
		Model:     "m",
		Status:    "idle",
		Options:   SessionOptions{Mode: "build", Access: "full", Effort: "none"},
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
