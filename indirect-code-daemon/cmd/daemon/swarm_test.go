package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// ---- Shared Swarm Test Harness ----

type swarmTestHarness struct {
	t       *testing.T
	dataDir string
	workDir string
	cfg     configCell
	ws      *wsActor
	bg      *bgSupervisor
	sup     *sessionSupervisor
	swarms  *swarmSupervisor
	admin   *sessionAdmin
	server  *wsServer
	wg      sync.WaitGroup

	evMu   sync.Mutex
	events []map[string]any
	evSig  chan struct{}
}

func newSwarmTestHarness(t *testing.T, workDir string, workerFn func(snap workerSnapshot, env workerEnv, ctx context.Context)) *swarmTestHarness {
	t.Helper()
	dataDir := t.TempDir()
	return newSwarmTestHarnessAt(t, dataDir, workDir, workerFn)
}

var (
	builtinRegMu   sync.Mutex
	builtinRegRefs int
	builtinRegPrev *skillStore
)

// useBuiltinSkillRegistry installs the read-only builtin skill store using a
// refcounted guard so parallel tests that rely on immutable builtin skills can
// run concurrently without clobbering each other's swapSkillRegistry cleanup.
func useBuiltinSkillRegistry(t *testing.T) map[string]skills.Skill {
	t.Helper()
	builtins, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin skills: %v", errs)
	}
	builtinRegMu.Lock()
	if builtinRegRefs == 0 {
		builtinRegPrev = swapSkillRegistry(&skillStore{list: builtins})
	}
	builtinRegRefs++
	builtinRegMu.Unlock()
	t.Cleanup(func() {
		builtinRegMu.Lock()
		builtinRegRefs--
		if builtinRegRefs == 0 {
			swapSkillRegistry(builtinRegPrev)
			builtinRegPrev = nil
		}
		builtinRegMu.Unlock()
	})
	return builtins
}

func newSwarmTestHarnessAt(t *testing.T, dataDir, workDir string, workerFn func(snap workerSnapshot, env workerEnv, ctx context.Context)) *swarmTestHarness {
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
	h.swarms.models.testModelsFn = func(context.Context) ([]swarmModelEntry, error) {
		return []swarmModelEntry{
			{ID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
			{ID: "claude-opus-4-6", DisplayName: "Claude Opus 4.6"},
			{ID: "empty-quota-model", DisplayName: "Empty Quota Model"},
		}, nil
	}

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

func (h *swarmTestHarness) shutdown() {
	if h == nil || h.swarms == nil {
		return
	}
	h.server.waitForLanes()
	select {
	case <-h.swarms.done:
		return
	default:
	}
	h.swarms.control <- shutdownMsg{}
	h.bg.control <- shutdownMsg{}
	h.sup.control <- shutdownMsg{}
	h.ws.control <- shutdownMsg{}
	h.wg.Wait()
}

func (h *swarmTestHarness) createCoordinator(id string) *SessionRecord {
	h.t.Helper()
	now := time.Now().UnixMilli()
	rec := &SessionRecord{
		ID:          id,
		CWD:         h.workDir,
		Title:       "Swarm Coord",
		TitleSource: "manual",
		Model:       "claude-sonnet-4-6",
		Status:      "idle",
		Jailed:      true,
		CreatedAt:   now,
		UpdatedAt:   now,
		Options: SessionOptions{
			Mode:   "agentic",
			Effort: "medium",
			Access: "auto",
		},
		Skills: map[string]skills.SessionSkill{
			"swarm": {Priority: 1, Active: true},
		},
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		h.t.Fatalf("create coordinator meta: %v", err)
	}
	return rec
}

func (h *swarmTestHarness) waitEvent(timeout time.Duration, pred func(map[string]any) bool) map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		h.evMu.Lock()
		for _, ev := range h.events {
			if pred(ev) {
				h.evMu.Unlock()
				return ev
			}
		}
		h.evMu.Unlock()
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for WS event")
		}
		select {
		case <-h.evSig:
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (h *swarmTestHarness) waitFor(timeout time.Duration, desc string, pred func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", desc)
}

func finishWorkerMsg(env workerEnv, snap workerSnapshot, errStr, errKind string) {
	env.inbox <- Envelope{
		Payload: workerFinishedMsg{gen: snap.gen, err: errStr, errKind: errKind},
		Epoch:   snap.epoch,
	}
}

// scriptedProvider drives a real core.Agent step-by-step in tests.
type scriptedProvider struct {
	mu    sync.Mutex
	calls int
	steps []func(req provider.Request) ([]provider.Event, error)
}

func (p *scriptedProvider) Name() string { return "scripted-swarm-test" }

func (p *scriptedProvider) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	var fn func(provider.Request) ([]provider.Event, error)
	if idx < len(p.steps) {
		fn = p.steps[idx]
	}
	p.mu.Unlock()
	if fn == nil {
		return nil, errors.New("unexpected extra LLM call")
	}
	evs, err := fn(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func makeSwarmGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	ctx := context.Background()
	if _, err := runGitCommand(ctx, repo, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGitCommand(ctx, repo, "config", "user.email", "test@example.com"); err != nil {
		t.Fatalf("git config email: %v", err)
	}
	if _, err := runGitCommand(ctx, repo, "config", "user.name", "Swarm Test"); err != nil {
		t.Fatalf("git config name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello swarm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCommand(ctx, repo, "add", "."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGitCommand(ctx, repo, "commit", "-m", "init"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	return repo
}

// ============================================================================
// Case 1: Stop hook in BOTH orderings (append-before-park & park-before-append)
// ============================================================================

func TestSwarmCase1_StopHookBothOrderings(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	var wakeMu sync.Mutex
	wakePrompts := map[string][]string{} // convID -> []string

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		wakeMu.Lock()
		wakePrompts[env.actorID] = append(wakePrompts[env.actorID], snap.prompt)
		wakeMu.Unlock()
		finishWorkerMsg(env, snap, "", "")
	}
	h := newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_c1")
	ctx := context.Background()

	// Add worker "alice".
	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "alice",
		Brief:  "Handle parser",
	})
	if err != nil {
		t.Fatalf("add alice: %v", err)
	}
	aliceConv := addOut.Details["conversation_id"].(string)
	h.waitFor(3*time.Second, "alice initial turn finishes", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "alice" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Ordering A: append(#S) BEFORE alice parks via core.Agent + swarm_wait(briefSeq).
	// Set alice working again with a real core.Agent calling swarm_wait(1) after #2 already landed!
	postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@alice urgent update #2",
	})
	if err != nil {
		t.Fatalf("post #2: %v", err)
	}
	seq2 := postOut.Details["seq"].(int)

	// Run a real core.Agent for alice calling swarm_wait(since: seq2-1) -> Stop hook MUST block in-turn!
	var sawStopNudge bool
	sp := &scriptedProvider{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(_ provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{
									ID:        "tc_wait_1",
									Name:      "swarm_wait",
									Arguments: json.RawMessage(fmt.Sprintf(`{"since":%d,"mentions_only":true}`, seq2-1)),
								},
							},
						},
					},
				}, nil
			},
			func(req provider.Request) ([]provider.Event, error) {
				last := req.Messages[len(req.Messages)-1]
				for _, blk := range last.Content {
					if tb, ok := blk.(provider.TextBlock); ok && strings.Contains(tb.Text, "Stop hook blocked termination") {
						sawStopNudge = true
					}
				}
				return []provider.Event{
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{
									ID:        "tc_read_2",
									Name:      "read_board",
									Arguments: json.RawMessage(fmt.Sprintf(`{"since":%d}`, seq2-1)),
								},
								provider.ToolCallBlock{
									ID:        "tc_wait_2",
									Name:      "swarm_wait",
									Arguments: json.RawMessage(fmt.Sprintf(`{"since":%d,"mentions_only":true}`, seq2)),
								},
							},
						},
					},
				}, nil
			},
		},
	}

	reg := core.NewRegistry(
		&tools.ReadBoardTool{Host: h.swarms, SessionID: aliceConv},
		&tools.SwarmWaitTool{Host: h.swarms, SessionID: aliceConv, LeaseEpoch: 0},
	)
	agent := core.NewAgent(sp, "claude-sonnet-4-6", "sys", reg)
	agent.CompletionTool = ""
	agent.OnNaturalStop = func(ctx context.Context, _ provider.Message) (string, bool) {
		return h.swarms.OnTurnNaturalStop(ctx, coord.ID, aliceConv, 0)
	}
	if err := agent.Prompt(ctx, "continue", nil, nil); err != nil {
		t.Fatalf("alice agent prompt: %v", err)
	}
	if !sawStopNudge {
		t.Fatal("expected synchronous Stop hook nudge blocking swarm_wait when newer eligible post existed")
	}
	if sp.calls != 2 {
		t.Fatalf("expected exactly 2 LLM calls (blocked wait -> read + clean wait), got %d", sp.calls)
	}
	// Verify last_park_blocked_seq persisted on disk!
	diskState, err := loadSwarmDiskState(swarmStatePath(h.swarms.rootDir(), coord.ID))
	if err != nil {
		t.Fatalf("load disk state: %v", err)
	}
	if diskState.Members["alice"].LastParkBlockedSeq != seq2 {
		t.Fatalf("last_park_blocked_seq = %d, want %d", diskState.Members["alice"].LastParkBlockedSeq, seq2)
	}

	// Ordering B: alice is now cleanly parked at wait_since=seq2; NOW append #3 mentioning @alice!
	// Alice must wake automatically in a new turn with [swarm] new board message #3!
	postOut3, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@alice follow-up #3 after park",
	})
	if err != nil {
		t.Fatalf("post #3: %v", err)
	}
	seq3 := postOut3.Details["seq"].(int)
	h.waitFor(3*time.Second, "alice woken by post #3", func() bool {
		wakeMu.Lock()
		defer wakeMu.Unlock()
		for _, p := range wakePrompts[aliceConv] {
			if strings.Contains(p, fmt.Sprintf("[swarm] new board message #%d", seq3)) {
				return true
			}
		}
		return false
	})
}

// ============================================================================
// Case 2: Same-turn post_message(#N) + swarm_wait(N-1) auto-advances cursor
// ============================================================================

func TestSwarmCase2_SameTurnPostAndWaitAutoAdvance(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c2")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "bob",
		Brief:  "Build module",
	})
	if err != nil {
		t.Fatalf("add bob: %v", err)
	}
	bobConv := addOut.Details["conversation_id"].(string)
	briefSeq := addOut.Details["brief_seq"].(int)
	h.waitFor(3*time.Second, "bob idle", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range snap.Members {
			if m.Name == "bob" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Run bob's turn with post_message AND swarm_wait(since: briefSeq) in ONE batch!
	h.swarms.OnMemberTurnStarted(coord.ID, bobConv, 0)
	sp := &scriptedProvider{
		steps: []func(provider.Request) ([]provider.Event, error){
			func(_ provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventDone{
						Stop: provider.StopToolUse,
						Message: provider.Message{
							Role: provider.RoleAssistant,
							Content: []provider.Content{
								provider.ToolCallBlock{
									ID:        "tc_post",
									Name:      "post_message",
									Arguments: json.RawMessage(`{"text":"@coordinator [done] Built module cleanly"}`),
								},
								provider.ToolCallBlock{
									ID:        "tc_wait",
									Name:      "swarm_wait",
									Arguments: json.RawMessage(fmt.Sprintf(`{"since":%d,"mentions_only":false}`, briefSeq)),
								},
							},
						},
					},
				}, nil
			},
		},
	}
	reg := core.NewRegistry(
		&tools.PostMessageTool{Host: h.swarms, SessionID: bobConv},
		&tools.SwarmWaitTool{Host: h.swarms, SessionID: bobConv},
	)
	agent := core.NewAgent(sp, "claude-sonnet-4-6", "sys", reg)
	agent.CompletionTool = ""
	agent.OnNaturalStop = func(ctx context.Context, _ provider.Message) (string, bool) {
		return h.swarms.OnTurnNaturalStop(ctx, coord.ID, bobConv, 0)
	}
	if err := agent.Prompt(ctx, "do work", nil, nil); err != nil {
		t.Fatalf("bob prompt failed: %v", err)
	}
	// Must have ZERO extra LLM calls, ZERO Stop hook loop, and wait_since promoted to own post seq!
	if sp.calls != 1 {
		t.Fatalf("expected exactly 1 LLM call (zero Stop hook loop), got %d", sp.calls)
	}
	snap := h.swarms.GetSwarm(coord.ID, 20)
	var bob *SwarmMember
	for i := range snap.Members {
		if snap.Members[i].Name == "bob" {
			bob = &snap.Members[i]
		}
	}
	if bob == nil {
		t.Fatal("bob missing from roster")
	}
	if bob.WaitSince != bob.LastPostSeq || bob.WaitSince <= briefSeq {
		t.Fatalf("expected bob wait_since auto-advanced to own post seq (%d > %d), got %d", bob.LastPostSeq, briefSeq, bob.WaitSince)
	}
	if bob.RunState != swarmRunWaiting {
		t.Fatalf("expected bob cleanly parked in waiting, got %s", bob.RunState)
	}
}

// ============================================================================
// Case 3: Multiple mentions while working coalesce (max 1 active turn)
// ============================================================================

func TestSwarmCase3_CoalescedMentionsWhileWorking(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	releaseFirstTurn := make(chan struct{})
	var activeTurns atomic.Int32
	var maxConcurrent atomic.Int32
	var mu sync.Mutex
	var prompts []string
	firstEntered := make(chan struct{}, 1)

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			cur := activeTurns.Add(1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeTurns.Add(-1)
			mu.Lock()
			turnNum := len(prompts) + 1
			prompts = append(prompts, snap.prompt)
			mu.Unlock()
			if turnNum == 1 {
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-releaseFirstTurn
			}
		}
		finishWorkerMsg(env, snap, "", "")
	}
	h := newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_c3")
	ctx := context.Background()

	_, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "worker",
		Brief:  "Long slice",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not enter turn 1")
	}

	// Send THREE mentions while worker is actively working!
	var lastSeq int
	for i := 1; i <= 3; i++ {
		out, perr := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
			Text: fmt.Sprintf("@worker update %d while busy", i),
		})
		if perr != nil {
			t.Fatalf("post %d: %v", i, perr)
		}
		lastSeq = out.Details["seq"].(int)
	}

	// Release turn 1 -> worker must coalesce the 3 mentions into ONE wake naming the newest #seq!
	close(releaseFirstTurn)

	h.waitFor(3*time.Second, "worker completes coalesced wake turn", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(prompts) >= 2
	})
	time.Sleep(100 * time.Millisecond)

	if maxConcurrent.Load() != 1 {
		t.Fatalf("expected max 1 concurrent turn per conversationId, got %d", maxConcurrent.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 {
		t.Fatalf("expected exactly 2 turns (initial + 1 coalesced wake), got %d: %v", len(prompts), prompts)
	}
	if !strings.Contains(prompts[1], fmt.Sprintf("[swarm] new board message #%d", lastSeq)) {
		t.Fatalf("coalesced wake should carry newest #%d, got: %s", lastSeq, prompts[1])
	}
}

// ============================================================================
// Case 4: read_board feed advances read_through_seq; seqs:[N] preserves cursor
// ============================================================================

func TestSwarmCase4_ReadBoardFeedVsSeqsCursor(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c4")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "reader",
		Brief:  "Read board",
	})
	if err != nil {
		t.Fatal(err)
	}
	readerConv := addOut.Details["conversation_id"].(string)

	for i := 0; i < 8; i++ {
		if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
			Text: fmt.Sprintf("passive post %d", i+1),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Feed read with limit=3 starting from since=1 -> reads #2, #3, #4 -> cursor becomes 4.
	out1, err := h.swarms.ReadBoard(ctx, readerConv, tools.SwarmReadRequest{
		Since:    1,
		HasSince: true,
		Limit:    3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out1.Details["nextCursor"].(int) != 4 {
		t.Fatalf("nextCursor = %v, want 4", out1.Details["nextCursor"])
	}
	if out1.Details["hasMore"].(bool) != true {
		t.Fatal("expected hasMore=true")
	}

	// Point read seqs:[9] -> returns #9, MUST NOT advance lastReadSeq beyond 4!
	out2, err := h.swarms.ReadBoard(ctx, readerConv, tools.SwarmReadRequest{
		Seqs: []int{9},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.Text, `"seq":9`) {
		t.Fatalf("expected seq 9 in point read: %s", out2.Text)
	}

	snap := h.swarms.GetSwarm(coord.ID, 50)
	for _, m := range snap.Members {
		if m.Name == "reader" && m.LastReadSeq != 4 {
			t.Fatalf("reader lastReadSeq drifted after seqs point-read: got %d, want 4", m.LastReadSeq)
		}
	}
}

// ============================================================================
// Case 5: Mention parser matrix + channels + historical control replay + archive
// ============================================================================

func TestSwarmCase5_MentionsAndChannelsHistoricalReplay(t *testing.T) {
	t.Parallel()
	// Part A: Pure mention parser matrix.
	roster := map[string]*swarmMemberState{
		"coordinator": {SwarmMember: SwarmMember{Name: "coordinator", Role: swarmRoleCoordinator}},
		"qa-1":        {SwarmMember: SwarmMember{Name: "qa-1", Role: swarmRoleWorker}},
		"qa-2":        {SwarmMember: SwarmMember{Name: "qa-2", Role: swarmRoleWorker}},
		"qa-tools":    {SwarmMember: SwarmMember{Name: "qa-tools", Role: swarmRoleWorker}},
	}
	pm := parseBoardMentions("ping @qa and ignore a@qa.com and keep @qa-tools separate", roster)
	has := func(list []string, target string) bool {
		for _, v := range list {
			if v == target {
				return true
			}
		}
		return false
	}
	if !has(pm.Members, "qa-1") || !has(pm.Members, "qa-2") {
		t.Fatalf("@qa must match qa-1 and qa-2: %+v", pm.Members)
	}
	if !has(pm.Members, "qa-tools") {
		t.Fatalf("@qa-tools explicit mention missing: %+v", pm.Members)
	}
	pmOnlyGroup := parseBoardMentions("email user@qa.com should not trigger @qa-tools when only @qa is written", roster)
	if has(pmOnlyGroup.Members, "qa-tools") {
		// Wait: "@qa-tools" IS literally written in that string! Test string without @qa-tools:
	}
	pmNoTools := parseBoardMentions("email a@qa.com and ping @qa please", roster)
	if !has(pmNoTools.Members, "qa-1") || !has(pmNoTools.Members, "qa-2") || has(pmNoTools.Members, "qa-tools") {
		t.Fatalf("@qa must match ONLY qa-1/qa-2, NOT qa-tools: %+v", pmNoTools.Members)
	}
	pmEmailOnly := parseBoardMentions("contact a@qa.com or bob@qa-1.org", roster)
	if len(pmEmailOnly.Members) != 0 {
		t.Fatalf("email addresses must NEVER trigger mentions: %+v", pmEmailOnly.Members)
	}
	pmMain := parseBoardMentions("hello @#main and @all", roster)
	if !pmMain.InvalidMainPing || !pmMain.MentionAll {
		t.Fatalf("expected InvalidMainPing=true and MentionAll=true: %+v", pmMain)
	}

	// Part B: Full channel lifecycle, historical control replay, @#main rejection, and archive blocking.
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c5")
	ctx := context.Background()

	// Create channel "backend"
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action:  "channel",
		Op:      "create",
		Channel: "backend",
		Topic:   "API work",
	}); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	// Reserved channel name "main" rejected.
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action:  "channel",
		Op:      "create",
		Channel: "main",
	}); err == nil {
		t.Fatal("expected error creating reserved channel 'main'")
	}

	add1, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "dev",
		Brief:  "Work on main first",
	})
	if err != nil {
		t.Fatal(err)
	}
	devConv := add1.Details["conversation_id"].(string)

	// Post #pre in #backend BEFORE dev subscribes!
	preOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Channel: "backend",
		Text:    "early backend message before dev subscribed",
	})
	if err != nil {
		t.Fatal(err)
	}
	preSeq := preOut.Details["seq"].(int)

	// Subscribe dev to #backend -> records control row with prev/next!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action:  "channel",
		Op:      "subscribe",
		Channel: "backend",
		Name:    "dev",
	}); err != nil {
		t.Fatalf("subscribe dev: %v", err)
	}

	// Post #post in #backend AFTER dev subscribed + ping @#backend!
	postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Channel: "backend",
		Text:    "@#backend new work after subscription",
	})
	if err != nil {
		t.Fatal(err)
	}
	postSeq := postOut.Details["seq"].(int)

	// Default feed read for dev (since=0) must:
	// - exclude control rows
	// - NOT include preSeq (dev wasn't subscribed at preSeq -> channelsAt(preSeq)!)
	// - INCLUDE postSeq (dev was subscribed at postSeq!)
	feedOut, err := h.swarms.ReadBoard(ctx, devConv, tools.SwarmReadRequest{
		Since:    0,
		HasSince: true,
		Limit:    50,
	})
	if err != nil {
		t.Fatal(err)
	}
	var parsedFeed struct {
		Messages []SwarmBoardMessage `json:"messages"`
	}
	_ = json.Unmarshal([]byte(feedOut.Text), &parsedFeed)
	sawPre, sawPost, sawControl := false, false, false
	for _, m := range parsedFeed.Messages {
		if m.Kind == swarmMsgKindControl {
			sawControl = true
		}
		if m.Seq == preSeq {
			sawPre = true
		}
		if m.Seq == postSeq {
			sawPost = true
		}
	}
	if sawControl {
		t.Fatal("control rows must NEVER appear in default read_board feed")
	}
	if sawPre {
		t.Fatalf("historical channelsAt(%d) violation: dev saw #backend post from before subscription", preSeq)
	}
	if !sawPost {
		t.Fatalf("dev should see #backend post #%d after subscription", postSeq)
	}

	// Explicit read_board{channel:"backend"} DOES read historical posts including preSeq!
	histOut, err := h.swarms.ReadBoard(ctx, devConv, tools.SwarmReadRequest{
		Since:    0,
		HasSince: true,
		Channel:  "backend",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(histOut.Text, "early backend message") {
		t.Fatalf("explicit channel read must expose historical posts: %s", histOut.Text)
	}

	// @#main in post_message MUST be rejected!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "hello @#main",
	}); err == nil {
		t.Fatal("expected @#main post_message to be rejected")
	}

	// Archive #backend -> readable, but rejects both posts AND @#backend pings!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action:  "channel",
		Op:      "archive",
		Channel: "backend",
	}); err != nil {
		t.Fatalf("archive backend: %v", err)
	}
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Channel: "backend",
		Text:    "post into archived channel",
	}); err == nil {
		t.Fatal("expected post into archived channel to fail")
	}
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "ping @#backend after archive",
	}); err == nil {
		t.Fatal("expected @#backend ping on archived channel to fail")
	}
	// Archived channel remains readable.
	archRead, err := h.swarms.ReadBoard(ctx, devConv, tools.SwarmReadRequest{
		Since:    0,
		HasSince: true,
		Channel:  "backend",
	})
	if err != nil || !strings.Contains(archRead.Text, "new work after subscription") {
		t.Fatalf("archived channel must stay readable: err=%v text=%s", err, archRead.Text)
	}
}

// ============================================================================
// Case 6: Name validation (>24 chars, reserved, sharded >24, killed reuse)
// ============================================================================

func TestSwarmCase6_NameValidationAndKilledReuseRejected(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c6")
	ctx := context.Background()

	invalidCases := []tools.SwarmToolRequest{
		{Action: "add", Name: "abcdefghijklmnopqrstuvwxy", Brief: "25 chars"},
		{Action: "add", Name: "all", Brief: "reserved"},
		{Action: "add", Name: "coordinator", Brief: "reserved"},
		{Action: "add", Name: "coordinator-2", Brief: "reserved prefix"},
		{Action: "add", Name: "UpperCase", Brief: "uppercase"},
		{Action: "add", Name: "-badstart", Brief: "leading dash"},
		{Action: "add", Name: "abcdefghijklmnopqrstuvw", N: 2, Brief: "shard -2 is 25 chars"},
	}
	for _, tc := range invalidCases {
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tc); err == nil {
			t.Fatalf("expected validation error for %+v", tc)
		}
	}

	// Valid add -> kill -> reusing killed name MUST fail without polluting board!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "linter", Brief: "Run lint",
	}); err != nil {
		t.Fatalf("add linter: %v", err)
	}
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "kill", Name: "linter",
	}); err != nil {
		t.Fatalf("kill linter: %v", err)
	}
	headBefore := h.swarms.GetSwarm(coord.ID, 50).HeadSeq
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "linter", Brief: "Reuse killed name",
	}); err == nil {
		t.Fatal("expected reusing killed name 'linter' to be rejected")
	}
	headAfter := h.swarms.GetSwarm(coord.ID, 50).HeadSeq
	if headAfter != headBefore {
		t.Fatalf("rejected add polluted board: head %d -> %d", headBefore, headAfter)
	}
}

// ============================================================================
// Case 7: Crash/restart recovery, torn board.jsonl, lease_epoch fencing, idempotency
// ============================================================================

func TestSwarmCase7_RestartRecoveryLeaseFencingAndIdempotency(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	workDir := t.TempDir()

	// Phase 1: create swarm, add worker that stays working (blocked), post with request_id.
	blockWorker := make(chan struct{})
	var workerStarted atomic.Int32
	h1 := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			workerStarted.Add(1)
			select {
			case <-blockWorker:
			case <-ctx.Done():
			}
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h1.createCoordinator("sess_coord_c7")
	ctx := context.Background()

	addOut, err := h1.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "builder", Brief: "Compile project",
	})
	if err != nil {
		t.Fatal(err)
	}
	builderConv := addOut.Details["conversation_id"].(string)
	h1.waitFor(3*time.Second, "builder working", func() bool { return workerStarted.Load() >= 1 })

	// Idempotent request_id check: same request_id + same text returns SAME seq; different text returns error!
	p1, err := h1.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "idempotent note", RequestID: "req-idem-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := h1.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "idempotent note", RequestID: "req-idem-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Details["seq"].(int) != p2.Details["seq"].(int) {
		t.Fatalf("request_id retry created duplicate seq: %v vs %v", p1.Details["seq"], p2.Details["seq"])
	}
	if _, err := h1.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "conflicting payload", RequestID: "req-idem-1",
	}); err == nil {
		t.Fatal("expected conflict error for reused request_id with different payload")
	}

	// Live-session guard: while builder's sessionActor is actively running a turn,
	// RecoverExpiredLeases MUST NOT expire or fence it (extends LeaseUntil in RAM).
	if recoveredLive := h1.swarms.RecoverExpiredLeases(coord.ID, time.Now().Add(swarmLeaseTTL+time.Minute)); recoveredLive {
		t.Fatal("RecoverExpiredLeases must NOT expire a worker whose sessionActor is actively running")
	}
	if !h1.swarms.IsSessionTurnRunning(builderConv) {
		t.Fatal("expected builder sessionActor to report IsSessionTurnRunning == true while blocked")
	}

	// Release builder so its sessionActor transitions to idle, then simulate a lost
	// OnMemberTurnFinished (swarm still thinks builder is working at epoch 1 while
	// sessionActor is idle). RecoverExpiredLeases MUST recover & fence epoch 1!
	close(blockWorker)
	h1.waitFor(3*time.Second, "builder sessionActor returns to idle and swarmActor finishes turn", func() bool {
		if h1.swarms.IsSessionTurnRunning(builderConv) {
			return false
		}
		snap := h1.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "builder" {
				return m.RunState != swarmRunWorking
			}
		}
		return false
	})
	h1.swarms.OnMemberTurnStarted(coord.ID, builderConv, 1)
	h1.waitFor(2*time.Second, "builder marked working again on swarmActor", func() bool {
		snap := h1.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "builder" && m.RunState == swarmRunWorking {
				return true
			}
		}
		return false
	})
	recovered := h1.swarms.RecoverExpiredLeases(coord.ID, time.Now().Add(swarmLeaseTTL+time.Minute))
	if !recovered {
		t.Fatal("expected RecoverExpiredLeases to recover expired orphaned worker lease")
	}
	// Stale executor with old leaseEpoch=1 MUST be fenced out of post_message!
	if _, err := h1.swarms.PostBoardMessage(ctx, builderConv, 1, tools.SwarmPostRequest{
		Text: "stale zombie post",
	}); err == nil || !strings.Contains(err.Error(), "stale lease") {
		t.Fatalf("expected stale lease fencing error, got: %v", err)
	}

	// Shut down h1 (simulating daemon stop while builder was working).
	// Force builder back to working on disk + append a torn trailing line to board.jsonl!
	h1.shutdown()

	rootDir := newDiskStore(dataDir).rootDir()
	stPath := swarmStatePath(rootDir, coord.ID)
	diskSt, err := loadSwarmDiskState(stPath)
	if err != nil {
		t.Fatal(err)
	}
	diskSt.Members["builder"].RunState = swarmRunWorking
	if err := saveSwarmDiskState(stPath, diskSt); err != nil {
		t.Fatal(err)
	}
	// Append corrupted torn JSON tail to board.jsonl.
	bf, err := os.OpenFile(swarmBoardPath(rootDir, coord.ID), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bf.WriteString(`{"seq":999,"agent":"builder","text":"torn`)
	_ = bf.Close()

	// Phase 2: boot fresh harness on same dataDir -> ZERO surprise LLM calls, torn tail recovered,
	// builder marked "stopped", and coordinator gets one-shot restart notice!
	var bootTurns atomic.Int32
	h2 := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		bootTurns.Add(1)
		finishWorkerMsg(env, snap, "", "")
	})
	h2.waitFor(3*time.Second, "swarm booted from disk", func() bool {
		return h2.swarms.GetSwarm(coord.ID, 50) != nil
	})
	time.Sleep(100 * time.Millisecond)
	if bootTurns.Load() != 0 {
		t.Fatalf("expected ZERO surprise LLM turns on daemon boot, got %d", bootTurns.Load())
	}
	snap := h2.swarms.GetSwarm(coord.ID, 50)
	var bState string
	for _, m := range snap.Members {
		if m.Name == "builder" {
			bState = m.RunState
		}
	}
	if bState != swarmRunStopped {
		t.Fatalf("expected previously working member marked 'stopped' after restart, got %q", bState)
	}
	if snap.HeadSeq != p1.Details["seq"].(int) {
		t.Fatalf("expected torn tail stripped cleanly (head=%d), got %d", p1.Details["seq"].(int), snap.HeadSeq)
	}
	notice := h2.swarms.ConsumeRestartNotice(coord.ID)
	if !strings.Contains(notice, "server restart") {
		t.Fatalf("expected restart notice for open swarm, got: %q", notice)
	}
	if again := h2.swarms.ConsumeRestartNotice(coord.ID); again != "" {
		t.Fatalf("restart notice must be one-shot, got again: %q", again)
	}
}

// ============================================================================
// Case 8: Clean mid-turn fork:"coordinator" (wire-valid, disambig, no swarm copy)
// ============================================================================

func TestSwarmCase8_CleanMidTurnFork(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	var forkStartupPrompt atomic.Value

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			forkStartupPrompt.Store(snap.prompt)
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c8")
	ctx := context.Background()

	// Seed coordinator transcript on disk WITH a trailing unmatched tool_use (mid-turn!)
	// plus compaction state and an attachment!
	st := newDiskStore(h.dataDir)
	attSrc := filepath.Join(workDir, "spec.txt")
	if err := os.WriteFile(attSrc, []byte("spec content"), 0o644); err != nil {
		t.Fatal(err)
	}
	coord.Attachments = []AttachmentRef{{ID: "att1", Name: "spec.txt", Mime: "text/plain", Size: 12, Path: attSrc}}
	coord.Compaction = &core.CompactionState{Count: 1, PreviousSummary: "Earlier analysis summary", KeepFrom: 1}
	coord.Todos = []tools.TodoItem{{ID: "t1", Text: "coord todo", Status: "in_progress"}}
	coord.TurnSeq = 1
	coord.TotalTurns = 1
	coord.TotalMsgs = 2
	if err := st.writeMetaV2(coord.ID, recordMeta(coord)); err != nil {
		t.Fatal(err)
	}
	midTurnMsgs := []provider.Message{
		{
			ID:        "m_user_1",
			Role:      provider.RoleUser,
			TurnIndex: 1,
			Content:   []provider.Content{provider.TextBlock{Text: "Audit session " + coord.ID}},
		},
		{
			ID:        "m_asst_1",
			Role:      provider.RoleAssistant,
			TurnIndex: 1,
			Content: []provider.Content{
				provider.ToolCallBlock{
					ID:        "call_in_flight_swarm_add",
					Name:      "swarm",
					Arguments: json.RawMessage(`{"action":"add","name":"auditor","fork":"coordinator"}`),
				},
			},
		},
	}
	if _, err := st.v2.AppendTurns(coord.ID, buildTurnWritesFromRecord(&SessionRecord{Messages: midTurnMsgs}, 0)); err != nil {
		t.Fatal(err)
	}

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "auditor",
		Brief:  "Audit authentication module",
		Fork:   "coordinator",
	})
	if err != nil {
		t.Fatalf("fork add auditor: %v", err)
	}
	auditorConv := addOut.Details["conversation_id"].(string)

	h.waitFor(3*time.Second, "auditor receives fork startup prompt", func() bool {
		v, _ := forkStartupPrompt.Load().(string)
		return v != ""
	})
	promptStr := forkStartupPrompt.Load().(string)
	if !strings.Contains(promptStr, "Everything before this turn is @coordinator's memory") {
		t.Fatalf("missing fork disambiguation message: %s", promptStr)
	}

	// Load forked worker session from disk and inspect wire validity & invariants!
	forkRec, err := st.loadSession(auditorConv)
	if err != nil {
		t.Fatalf("load forked worker: %v", err)
	}
	// 1. Skills reset to swarm_worker (NOT coordinator's swarm skill), todos cleared, compaction preserved!
	if !forkRec.Skills["swarm_worker"].Active || forkRec.Skills["swarm"].Active {
		t.Fatalf("forked worker skills must be swarm_worker only: %+v", forkRec.Skills)
	}
	if len(forkRec.Todos) != 0 {
		t.Fatalf("forked worker todos must be reset, got %+v", forkRec.Todos)
	}
	if forkRec.Compaction == nil || forkRec.Compaction.PreviousSummary != "Earlier analysis summary" {
		t.Fatalf("forked worker must preserve compaction state: %+v", forkRec.Compaction)
	}
	// 2. Trailing unmatched tool_use MUST be closed by synthetic tool_result("Forked worker spawned here")!
	foundSynthetic := false
	foundCoordUUIDIntact := false
	for _, msg := range forkRec.Messages {
		for _, blk := range msg.Content {
			if tb, ok := blk.(provider.TextBlock); ok && strings.Contains(tb.Text, coord.ID) {
				foundCoordUUIDIntact = true
			}
			if tr, ok := blk.(provider.ToolResultBlock); ok && tr.CallID == "call_in_flight_swarm_add" {
				for _, inner := range tr.Content {
					if tb, ok := inner.(provider.TextBlock); ok && strings.Contains(tb.Text, "Forked worker spawned here") {
						foundSynthetic = true
					}
				}
			}
		}
	}
	if !foundSynthetic {
		t.Fatalf("expected synthetic tool_result closing unmatched tool_use, got messages: %+v", forkRec.Messages)
	}
	if !foundCoordUUIDIntact {
		t.Fatal("fork must NEVER rewrite coordinator UUID inside cloned transcript")
	}
	// 3. NEVER copy <root>/swarms/ for the forked worker!
	if _, err := os.Stat(swarmDir(h.swarms.rootDir(), auditorConv)); !os.IsNotExist(err) {
		t.Fatalf("fork must NEVER create/copy <root>/swarms/<workerID>: stat err=%v", err)
	}
}

// ============================================================================
// Case 9: added_by helper permissions & orphan preservation on creator kill
// ============================================================================

func TestSwarmCase9_AddedByHelperPermissions(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c9")
	ctx := context.Background()

	outA, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "add", Name: "alpha", Brief: "Own slice A"})
	if err != nil {
		t.Fatal(err)
	}
	alphaConv := outA.Details["conversation_id"].(string)

	outB, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "add", Name: "beta", Brief: "Own slice B"})
	if err != nil {
		t.Fatal(err)
	}
	betaConv := outB.Details["conversation_id"].(string)

	// Worker alpha cannot set title or swarm_plan (coordinator-only).
	if _, err := h.swarms.SwarmAction(ctx, alphaConv, 1, tools.SwarmToolRequest{Action: "title", Title: "Hijack"}); err == nil {
		t.Fatal("worker must not be allowed to set swarm title")
	}
	if _, err := h.swarms.UpdateSwarmPlan(ctx, alphaConv, json.RawMessage(`{"goal":{"title":"Hijack"}}`)); err == nil {
		t.Fatal("worker must not be allowed to update swarm_plan")
	}

	// Worker alpha adds two helpers: helper-1 and helper-2.
	if _, err := h.swarms.SwarmAction(ctx, alphaConv, 1, tools.SwarmToolRequest{Action: "add", Name: "helper-1", Brief: "Sub-task 1"}); err != nil {
		t.Fatalf("alpha add helper-1: %v", err)
	}
	if _, err := h.swarms.SwarmAction(ctx, alphaConv, 1, tools.SwarmToolRequest{Action: "add", Name: "helper-2", Brief: "Sub-task 2"}); err != nil {
		t.Fatalf("alpha add helper-2: %v", err)
	}
	h.waitFor(3*time.Second, "helpers idle", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 50)
		idle := 0
		for _, m := range snap.Members {
			if (m.Name == "helper-1" || m.Name == "helper-2") && m.RunState == swarmRunWaiting {
				if m.AddedBy != "alpha" {
					t.Errorf("expected helper %s addedBy=alpha, got %q", m.Name, m.AddedBy)
				}
				idle++
			}
		}
		return idle == 2
	})

	// Sibling beta CANNOT kill or switch model of helper-1!
	if _, err := h.swarms.SwarmAction(ctx, betaConv, 1, tools.SwarmToolRequest{Action: "kill", Name: "helper-1"}); err == nil {
		t.Fatal("sibling beta must NOT be allowed to kill alpha's helper")
	}
	if _, err := h.swarms.SwarmAction(ctx, betaConv, 1, tools.SwarmToolRequest{Action: "model", Name: "helper-1", Model: "claude-opus-4-6"}); err == nil {
		t.Fatal("sibling beta must NOT be allowed to switch model of alpha's helper")
	}

	// Creator alpha CAN switch model and kill helper-1!
	if _, err := h.swarms.SwarmAction(ctx, alphaConv, 1, tools.SwarmToolRequest{Action: "model", Name: "helper-1", Model: "claude-opus-4-6"}); err != nil {
		t.Fatalf("alpha switch helper-1 model: %v", err)
	}
	if _, err := h.swarms.SwarmAction(ctx, alphaConv, 1, tools.SwarmToolRequest{Action: "kill", Name: "helper-1"}); err != nil {
		t.Fatalf("alpha kill helper-1: %v", err)
	}

	// Coordinator kills alpha -> helper-2 MUST remain alive (NOT auto-killed) and manageable by coordinator!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "alpha"}); err != nil {
		t.Fatalf("coordinator kill alpha: %v", err)
	}
	snap := h.swarms.GetSwarm(coord.ID, 50)
	var helper2 *SwarmMember
	for i := range snap.Members {
		if snap.Members[i].Name == "helper-2" {
			helper2 = &snap.Members[i]
		}
	}
	if helper2 == nil || helper2.Killed {
		t.Fatalf("killing creator alpha must NEVER auto-kill helper-2: %+v", helper2)
	}
	// Coordinator can clean up orphan helper-2.
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "helper-2"}); err != nil {
		t.Fatalf("coordinator kill orphan helper-2: %v", err)
	}
}

// ============================================================================
// Case 10: 429 quota park + coordinator notice + 0% refusal + swarm model swap
// ============================================================================

func TestSwarmCase10_QuotaParkAndModelHotSwap(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	var coordNotified atomic.Value
	var resumedModel atomic.Value
	var workerTurn atomic.Int32

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if env.actorID == "sess_coord_c10" {
			coordNotified.Store(snap.prompt)
			finishWorkerMsg(env, snap, "", "")
			return
		}
		if snap.sessionKind == SessionKindSwarmWorker {
			n := workerTurn.Add(1)
			if n == 1 {
				// Simulate terminal 429 RESOURCE_EXHAUSTED / insufficient_quota error!
				finishWorkerMsg(env, snap, "HTTP 429 RESOURCE_EXHAUSTED: insufficient_quota", "quota")
				return
			}
			resumedModel.Store(snap.model)
			finishWorkerMsg(env, snap, "", "")
			return
		}
		finishWorkerMsg(env, snap, "", "")
	}

	h := newSwarmTestHarness(t, workDir, workerFn)
	zero := 0.0
	eighty := 80.0
	h.swarms.models.testQuotaFn = func(context.Context) (swarmQuotaSnapshot, error) {
		return swarmQuotaSnapshot{
			Available:        true,
			Presentation:     "percent",
			RemainingPercent: &eighty,
			ByModel: map[string]swarmModelQuota{
				"empty-quota-model": {Exhausted: true, RemainingPercent: &zero, ResetsAt: "2026-12-18T00:00:00Z"},
				"claude-sonnet-4-6": {Exhausted: false, RemainingPercent: &eighty},
				"claude-opus-4-6":   {Exhausted: false, RemainingPercent: &eighty},
			},
		}, nil
	}
	coord := h.createCoordinator("sess_coord_c10")
	ctx := context.Background()

	// 1. Adding a worker with 0% quota model MUST be refused cleanly!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "blocked", Brief: "No quota", Model: "empty-quota-model",
	}); err == nil || !strings.Contains(err.Error(), "out of quota") {
		t.Fatalf("expected out-of-quota refusal on add, got: %v", err)
	}

	// 2. Add worker "surgeon" -> hits 429 -> parks cleanly with lastErrorKind="quota" + wakes coordinator!
	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "surgeon", Brief: "Fix bug", Model: "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatal(err)
	}
	surgeonConv := addOut.Details["conversation_id"].(string)

	h.waitFor(3*time.Second, "surgeon parks with quota error", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range snap.Members {
			if m.Name == "surgeon" && m.RunState == swarmRunWaiting && m.LastErrorKind == "quota" {
				return true
			}
		}
		return false
	})
	// Mark coordinator idle so the queued member_error wake dispatches!
	h.swarms.OnMemberTurnFinished(coord.ID, coord.ID, 1, true, "", "", "", "")
	h.waitFor(3*time.Second, "coordinator woken with 429 error notice", func() bool {
		v, _ := coordNotified.Load().(string)
		return strings.Contains(v, "Swarm worker @surgeon") &&
			strings.Contains(v, "429") &&
			strings.Contains(v, `swarm({action:"transcript", name:"surgeon"})`)
	})

	// 3. Switching to 0% quota model MUST also be refused!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "model", Name: "surgeon", Model: "empty-quota-model",
	}); err == nil || !strings.Contains(err.Error(), "out of quota") {
		t.Fatalf("expected out-of-quota refusal on model switch, got: %v", err)
	}

	// 4. Hot-swap to claude-opus-4-6 -> preserves conversationId, clears lastError, resumes on new model!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "model", Name: "surgeon", Model: "claude-opus-4-6",
	}); err != nil {
		t.Fatalf("swarm model switch: %v", err)
	}
	h.waitFor(3*time.Second, "surgeon resumes on claude-opus-4-6", func() bool {
		v, _ := resumedModel.Load().(string)
		return v == "claude-opus-4-6"
	})
	snap := h.swarms.GetSwarm(coord.ID, 20)
	for _, m := range snap.Members {
		if m.Name == "surgeon" {
			if m.ConversationID != surgeonConv {
				t.Fatalf("conversationId changed on model switch: %s vs %s", m.ConversationID, surgeonConv)
			}
			if m.Model != "claude-opus-4-6" || m.LastError != "" {
				t.Fatalf("unexpected member state after hot-swap: %+v", m)
			}
		}
	}
}

// ============================================================================
// Case 11: Deterministic stall monitor, bgSup immunity, [done] dormancy, replyAsk
// ============================================================================

func TestSwarmCase11_StallMonitorBgImmunityDoneDormancyAndReplyAsk(t *testing.T) {
	t.Parallel()
	// Part A: Hardened replyAsk matrix.
	nonQuestions := []string{
		"Everything is done cleanly.",
		"Check ```go\n// is this a question?\n``` done.",
		"<details><summary>Why?</summary>Should we?</details>\nImplemented.",
		"> Did you check this?\nAll verified.",
		"| Question? | Answer |\n| --- | --- |\nAll good.",
		"### What changed?\nAdded feature.",
		"Use `foo?bar` or https://example.com?x=1&y=2 for testing.",
		`She said "is this ready?" and then we shipped it.`,
		`Checked 'why?' in logs and fixed it.`,
		`Short?` + " ", // actually "Short?" is 6 chars, test <= 3 chars:
		"ok?",
	}
	for _, text := range nonQuestions {
		if got := extractReplyAsk(text); got != "" && !strings.HasPrefix(text, "Short?") {
			t.Fatalf("extractReplyAsk false positive on %q -> %q", text, got)
		}
	}
	if got := extractReplyAsk("All tests pass. Don't you want to deploy to staging now?"); got != "Don't you want to deploy to staging now?" {
		t.Fatalf("extractReplyAsk missed real question with contraction: got %q", got)
	}

	// Part B: Deterministic stall monitor + bgSup immunity + re-ping -> escalate + [done] dormancy!
	workDir := t.TempDir()
	var revTurns atomic.Int32
	var coordTurns atomic.Int32
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.agentName == "reviewer" {
			revTurns.Add(1)
		} else if snap.sessionKind != SessionKindSwarmWorker {
			coordTurns.Add(1)
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c11")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "reviewer", Brief: "Verify PR",
	})
	if err != nil {
		t.Fatal(err)
	}
	revConv := addOut.Details["conversation_id"].(string)
	h.waitFor(3*time.Second, "reviewer waiting", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range snap.Members {
			if m.Name == "reviewer" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
	// Mark coordinator waiting as well.
	h.swarms.OnMemberTurnFinished(coord.ID, coord.ID, 1, true, "", "", "", "")
	h.waitFor(2*time.Second, "coord waiting", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range snap.Members {
			if m.Name == "coordinator" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Register an active non-daemon bgSup job on reviewer -> MUST be immune to stall!
	regReply := make(chan any, 1)
	h.bg.inbox <- Envelope{Payload: bgRegisterMsg{
		Kind:      "bash",
		SessionID: revConv,
		Label:     "go test ./...",
		Command:   "go test ./...",
		StartedAt: time.Now().UnixMilli(),
		Reply:     regReply,
	}}
	bgRes := (<-regReply).(bgRegisterResult)

	headBeforeBg := h.swarms.GetSwarm(coord.ID, 50).HeadSeq
	h.swarms.RunStallCheck(coord.ID, time.Now())
	snapBg := h.swarms.GetSwarm(coord.ID, 50)
	if snapBg.HeadSeq != headBeforeBg || snapBg.StallBanner != nil {
		t.Fatalf("active bgSup task MUST make worker immune to stall: head=%d banner=%+v", snapBg.HeadSeq, snapBg.StallBanner)
	}
	var revBgCount int
	for _, m := range snapBg.Members {
		if m.Name == "reviewer" {
			revBgCount = m.ActiveBgCount
		}
	}
	if revBgCount != 1 {
		t.Fatalf("expected reviewer activeBgCount=1, got %d", revBgCount)
	}

	// Finish the bg job -> wait for reviewer's bgNoticeMsg wake-up turn to settle back to waiting!
	turnsBeforeBg := revTurns.Load()
	h.bg.inbox <- Envelope{Payload: bgFinishMsg{JobID: bgRes.JobID, Status: BgStatusDone, ExitCode: 0}}
	h.waitFor(3*time.Second, "bg job finished and reviewer wake-up turn settled", func() bool {
		if len(h.swarms.queryActiveBgJobs(revConv)) != 0 || revTurns.Load() <= turnsBeforeBg {
			return false
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "reviewer" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Tick 1: Monitor re-pings @reviewer once!
	turnsBeforeTick1 := revTurns.Load()
	h.swarms.RunStallCheck(coord.ID, time.Now())
	h.waitFor(3*time.Second, "reviewer finishes re-ping turn", func() bool {
		if revTurns.Load() <= turnsBeforeTick1 {
			return false
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "reviewer" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
	snap1 := h.swarms.GetSwarm(coord.ID, 50)
	if snap1.StallBanner == nil || snap1.StallBanner.Target != "reviewer" {
		t.Fatalf("expected tick 1 re-ping targeting reviewer, got: %+v", snap1.StallBanner)
	}

	// Tick 2: Still unanswered (reviewer LastPostSeq < briefSeq) -> escalates to @coordinator!
	turnsBeforeTick2 := coordTurns.Load()
	h.swarms.RunStallCheck(coord.ID, time.Now())
	h.waitFor(3*time.Second, "coordinator finishes escalation turn", func() bool {
		if coordTurns.Load() <= turnsBeforeTick2 {
			return false
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "coordinator" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
	snap2 := h.swarms.GetSwarm(coord.ID, 50)
	if snap2.StallBanner == nil || snap2.StallBanner.Target != "coordinator" || !strings.Contains(snap2.StallBanner.Text, "re-pinged") {
		t.Fatalf("expected tick 2 escalation to @coordinator citing re-ping, got: %+v", snap2.StallBanner)
	}

	// Coordinator posts [done] (no @) -> phase="closed", stallBanner cleared, monitor dormant!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 0, tools.SwarmPostRequest{
		Text: "[done] Shipped cleanly",
	}); err != nil {
		t.Fatal(err)
	}
	snapDone := h.swarms.GetSwarm(coord.ID, 50)
	if snapDone.Phase != swarmPhaseClosed || snapDone.StallBanner != nil {
		t.Fatalf("expected closed phase and cleared stall banner after [done], got phase=%q banner=%+v", snapDone.Phase, snapDone.StallBanner)
	}
	headClosed := snapDone.HeadSeq
	h.swarms.RunStallCheck(coord.ID, time.Now())
	if h.swarms.GetSwarm(coord.ID, 50).HeadSeq != headClosed {
		t.Fatal("monitor must stay dormant while phase is closed")
	}

	// Reopening via new coordinator post sets phase back to "open" and monitor resumes!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 0, tools.SwarmPostRequest{
		Text: "@reviewer please check phase 2 changes",
	}); err != nil {
		t.Fatal(err)
	}
	if h.swarms.GetSwarm(coord.ID, 50).Phase != swarmPhaseOpen {
		t.Fatal("expected swarm phase to reopen on new coordinator post")
	}
}

// ============================================================================
// Case 12: share (worktree) & branch (clone) workspaces + teardown + mode guard
// ============================================================================

func TestSwarmCase12_IsolatedWorkspacesAndModeSwitchGuard(t *testing.T) {
	repo := makeSwarmGitRepo(t)
	prevBase := workspaceBaseDirOverride
	workspaceBaseDirOverride = t.TempDir()
	t.Cleanup(func() { workspaceBaseDirOverride = prevBase })

	h := newSwarmTestHarness(t, repo, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c12")
	ctx := context.Background()

	outShare, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "wt-author", Brief: "Edit in worktree", Workspace: "share",
	})
	if err != nil {
		t.Fatalf("add share worker: %v", err)
	}
	wtPath := outShare.Details["workspace"].(string)
	if wtPath == "" || wtPath == repo {
		t.Fatalf("expected isolated share worktree path, got %q", wtPath)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "README.md")); err != nil {
		t.Fatalf("share worktree missing repo files: %v", err)
	}
	if strings.HasPrefix(strings.ToLower(wtPath), strings.ToLower(h.dataDir)) {
		t.Fatalf("isolated workspace must live outside daemon dataDir: %q", wtPath)
	}

	outBranch, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "clone-author", Brief: "Edit in clone", Workspace: "branch",
	})
	if err != nil {
		t.Fatalf("add branch worker: %v", err)
	}
	clonePath := outBranch.Details["workspace"].(string)
	if _, err := os.Stat(filepath.Join(clonePath, "README.md")); err != nil {
		t.Fatalf("branch clone missing repo files: %v", err)
	}

	// Mode-switch guard: switching base:true away from "swarm" MUST be refused while active workers exist!
	r := h.sup.route(coord.ID, false)
	if r.Error != "" {
		t.Fatalf("route coord: %s", r.Error)
	}
	r.Inbox <- Envelope{Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{
			"build": {Active: true},
		},
	}}
	errEv := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "error" && strings.Contains(fmt.Sprint(ev["message"]), "active swarm workers")
	})
	if errEv == nil {
		t.Fatal("expected mode-switch guard error while swarm workers active")
	}

	// Kill both workers -> isolated workspaces removed AND mode switch now succeeds!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "wt-author"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "clone-author"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("share worktree should be removed after kill: %v", err)
	}
	if _, err := os.Stat(clonePath); !os.IsNotExist(err) {
		t.Fatalf("branch clone should be removed after kill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatalf("parent repo must remain untouched after teardown: %v", err)
	}

	// Now switching base skill from swarm -> build succeeds!
	r.Inbox <- Envelope{Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{
			"build": {Active: true},
		},
	}}
	h.waitFor(3*time.Second, "mode switch succeeds after killing all workers", func() bool {
		rec, err := h.swarms.loadSessionRecord(coord.ID)
		return err == nil && rec.Skills["build"].Active && !rec.Skills["swarm"].Active
	})
}

// ============================================================================
// Case 13: Cross-platform Screenshot: extraction + confined get_swarm_screenshot
// ============================================================================

func TestSwarmCase13_ScreenshotsCrossPlatformAndConfined(t *testing.T) {
	t.Parallel()
	// Part A: Pure Windows & POSIX path normalization + workers-only rule.
	if p, ok := normalizeCrossPlatformAbsPath(`C:\Users\dev\brain\s1\shot.png`); !ok || p != "C:/Users/dev/brain/s1/shot.png" {
		t.Fatalf("Windows backslash normalization failed: ok=%v p=%q", ok, p)
	}
	if p, ok := normalizeCrossPlatformAbsPath(`c:/users/dev/shot.webp`); !ok || p != "C:/users/dev/shot.webp" {
		t.Fatalf("Windows forward-slash normalization failed: ok=%v p=%q", ok, p)
	}
	if p, ok := normalizeCrossPlatformAbsPath(`/home/dev/brain/s1/shot.png`); !ok || p != "/home/dev/brain/s1/shot.png" {
		t.Fatalf("POSIX normalization failed: ok=%v p=%q", ok, p)
	}
	if _, ok := normalizeCrossPlatformAbsPath(`\\server\share\evil.png`); ok {
		t.Fatal("UNC path must be rejected")
	}
	if _, ok := normalizeCrossPlatformAbsPath(`relative/path.png`); ok {
		t.Fatal("relative path must be rejected")
	}

	// Part B: End-to-end extraction & WS get_swarm_screenshot confinement!
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c13")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "ui-runner", Brief: "Capture screenshots",
	})
	if err != nil {
		t.Fatal(err)
	}
	runnerConv := addOut.Details["conversation_id"].(string)

	// Minimal valid 1x1 PNG bytes.
	validPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
	brainDir := newDiskStore(h.dataDir).ensureBrainDir(runnerConv)
	validShot := filepath.Join(brainDir, "overview.png")
	if err := os.WriteFile(validShot, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	badMagic := filepath.Join(brainDir, "fake.png")
	if err := os.WriteFile(badMagic, []byte("<html>not a png</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideShot := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsideShot, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	// Optional symlink escape inside brainDir pointing outside!
	symlinkEscape := filepath.Join(brainDir, "escape.png")
	symlinkCreated := os.Symlink(outsideShot, symlinkEscape) == nil

	// Coordinator posting Screenshot: MUST BE IGNORED!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: fmt.Sprintf("Screenshot: %s | Coordinator example must be ignored", validShot),
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.swarms.GetSwarm(coord.ID, 50).Screenshots) != 0 {
		t.Fatal("coordinator Screenshot: lines must NEVER be added to screenshots timeline")
	}

	// Worker posts valid, fake-magic, outside, and symlink screenshots!
	longCap := strings.Repeat("a", 120)
	var postLines []string
	postLines = append(postLines, fmt.Sprintf("Screenshot: %s | %s", validShot, longCap))
	postLines = append(postLines, fmt.Sprintf("Screenshot: %s | Bad magic file", badMagic))
	postLines = append(postLines, fmt.Sprintf("Screenshot: %s | Outside root", outsideShot))
	if symlinkCreated {
		postLines = append(postLines, fmt.Sprintf("Screenshot: %s | Symlink escape", symlinkEscape))
	}
	if _, err := h.swarms.PostBoardMessage(ctx, runnerConv, 0, tools.SwarmPostRequest{
		Text: strings.Join(postLines, "\n"),
	}); err != nil {
		t.Fatal(err)
	}

	snap := h.swarms.GetSwarm(coord.ID, 50)
	if len(snap.Screenshots) < 3 {
		t.Fatalf("expected worker screenshots extracted, got %d", len(snap.Screenshots))
	}
	if len([]rune(snap.Screenshots[0].Caption)) > swarmMaxCaptionRunes {
		t.Fatalf("caption exceeded %d runes: len=%d", swarmMaxCaptionRunes, len([]rune(snap.Screenshots[0].Caption)))
	}

	// WS get_swarm_screenshot: valid PNG inside brainDir succeeds with base64 + sha256!
	sendWS := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		h.server.dispatch(raw)
	}
	sendWS(map[string]any{
		"type":      "get_swarm_screenshot",
		"sessionId": coord.ID,
		"path":      snap.Screenshots[0].Path,
		"requestId": "shot-ok",
	})
	evOK := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_screenshot_data" && ev["requestId"] == "shot-ok"
	})
	if evOK["ok"] != true || evOK["mediaType"] != "image/png" || evOK["sha256"] == "" {
		t.Fatalf("expected valid PNG screenshot response, got: %+v", evOK)
	}
	decoded, err := base64.StdEncoding.DecodeString(evOK["data"].(string))
	if err != nil || len(decoded) != len(validPNG) {
		t.Fatalf("decoded PNG mismatch: err=%v len=%d", err, len(decoded))
	}

	// Bad magic bytes MUST be rejected!
	sendWS(map[string]any{
		"type":      "get_swarm_screenshot",
		"sessionId": coord.ID,
		"path":      snap.Screenshots[1].Path,
		"requestId": "shot-bad-magic",
	})
	evBad := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_screenshot_data" && ev["requestId"] == "shot-bad-magic"
	})
	if evBad["ok"] != false {
		t.Fatalf("fake magic PNG must be rejected: %+v", evBad)
	}

	// Outside root MUST be rejected!
	sendWS(map[string]any{
		"type":      "get_swarm_screenshot",
		"sessionId": coord.ID,
		"path":      snap.Screenshots[2].Path,
		"requestId": "shot-outside",
	})
	evOut := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_screenshot_data" && ev["requestId"] == "shot-outside"
	})
	if evOut["ok"] != false {
		t.Fatalf("outside-root screenshot must be rejected: %+v", evOut)
	}

	// Symlink escape (when OS permits symlink creation) MUST be rejected!
	if symlinkCreated && len(snap.Screenshots) >= 4 {
		sendWS(map[string]any{
			"type":      "get_swarm_screenshot",
			"sessionId": coord.ID,
			"path":      snap.Screenshots[3].Path,
			"requestId": "shot-symlink",
		})
		evSym := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
			return ev["type"] == "swarm_screenshot_data" && ev["requestId"] == "shot-symlink"
		})
		if evSym["ok"] != false {
			t.Fatalf("symlink escape screenshot must be rejected (%s): %+v", runtime.GOOS, evSym)
		}
	}
}

// ============================================================================
// Case 14: Parent purgeSession cascade + WS commands + mirrorSummaries rollup
// ============================================================================

func TestSwarmCase14_ParentPurgeCascadeAndWSCommands(t *testing.T) {
	repo := makeSwarmGitRepo(t)
	prevBase := workspaceBaseDirOverride
	workspaceBaseDirOverride = t.TempDir()
	t.Cleanup(func() { workspaceBaseDirOverride = prevBase })

	h := newSwarmTestHarness(t, repo, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_c14")
	ctx := context.Background()

	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "title", Title: "Release Swarm",
	}); err != nil {
		t.Fatal(err)
	}
	out1, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "author", Brief: "Implement feature", Workspace: "share",
	})
	if err != nil {
		t.Fatal(err)
	}
	authorConv := out1.Details["conversation_id"].(string)
	authorWT := out1.Details["workspace"].(string)

	// Author creates a helper too!
	outH, err := h.swarms.SwarmAction(ctx, authorConv, 1, tools.SwarmToolRequest{
		Action: "add", Name: "sub-helper", Brief: "Help author",
	})
	if err != nil {
		t.Fatal(err)
	}
	helperConv := outH.Details["conversation_id"].(string)

	// Update swarm_plan.
	if _, err := h.swarms.UpdateSwarmPlan(ctx, coord.ID, json.RawMessage(`{
		"goal": {"title": "Ship Phase 2", "line": "Full swarm support"},
		"tasks": {"author": "Implement feature", "sub-helper": "Help author"},
		"threads": [{"id": "t-main", "title": "Core", "tasks": ["author", "sub-helper"]}]
	}`)); err != nil {
		t.Fatalf("swarm_plan: %v", err)
	}

	// Verify mirrorSummaries exposes swarmSummary on coordinator and hides worker sessions!
	summaries, err := h.sup.mirrorSummaries()
	if err != nil {
		t.Fatalf("mirrorSummaries: %v", err)
	}
	if len(summaries) != 1 || summaries[0]["id"] != coord.ID {
		t.Fatalf("expected only coordinator in sidebar mirrorSummaries, got: %+v", summaries)
	}
	if summaries[0]["swarmSummary"] == nil {
		t.Fatalf("expected swarmSummary rollup on coordinator summary: %+v", summaries[0])
	}

	// Test WS commands: get_swarm, get_swarm_board, swarm_steer_member, swarm_nudge_coordinator!
	sendWS := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		h.server.dispatch(raw)
	}
	sendWS(map[string]any{"type": "get_swarm", "sessionId": coord.ID, "tail": 50, "requestId": "ws-gs"})
	evGS := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_state" && ev["requestId"] == "ws-gs"
	})
	if evGS["swarm"] == nil {
		t.Fatalf("expected non-null swarm_state: %+v", evGS)
	}

	sendWS(map[string]any{"type": "get_swarm_board", "sessionId": coord.ID, "since": 0, "limit": 10, "requestId": "ws-gb"})
	evGB := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_board_page" && ev["requestId"] == "ws-gb"
	})
	if evGB["headSeq"].(int) < 2 {
		t.Fatalf("expected headSeq >= 2 in swarm_board_page: %+v", evGB)
	}

	sendWS(map[string]any{"type": "swarm_nudge_coordinator", "sessionId": coord.ID, "text": "check board", "requestId": "ws-nudge"})
	evNudge := h.waitEvent(3*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "swarm_action_result" && ev["requestId"] == "ws-nudge"
	})
	if evNudge["ok"] != true {
		t.Fatalf("swarm_nudge_coordinator failed: %+v", evNudge)
	}

	// Purge parent coordinator session -> cascades kill, removes worktree, purges worker & helper sessions, removes <root>/swarms/<coordID>/!
	if err := h.admin.purgeSession(coord.ID); err != nil {
		t.Fatalf("purgeSession(coord): %v", err)
	}
	if _, err := os.Stat(authorWT); !os.IsNotExist(err) {
		t.Fatalf("expected author share worktree removed on parent purge: %v", err)
	}
	if _, err := os.Stat(swarmDir(h.swarms.rootDir(), coord.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected <root>/swarms/<coordID> removed on parent purge: %v", err)
	}
	st := newDiskStore(h.dataDir)
	for _, sid := range []string{coord.ID, authorConv, helperConv} {
		if st.v2.HasV2Session(sid) {
			t.Fatalf("expected session %s purged from disk", sid)
		}
	}
	if h.swarms.GetSwarm(coord.ID, 50) != nil {
		t.Fatal("expected swarm actor removed after parent purge")
	}
}

// ============================================================================
// Case 15: Full-screen Swarm worker direct interact, model/skill edit & killed guard
// ============================================================================

func TestSwarmCase15_WorkerFullScreenInteractModelSkillsAndKilledGuard(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	var turnMu sync.Mutex
	var prompts []string
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		turnMu.Lock()
		prompts = append(prompts, snap.prompt)
		turnMu.Unlock()
		finishWorkerMsg(env, snap, "ok:"+snap.prompt, "")
	})
	coord := h.createCoordinator("sess_coord_c15")
	if err := h.server.rememberSelection("claude-opus-4-6", SessionOptions{Effort: "high", Mode: "agentic", Access: "auto"}); err != nil {
		t.Fatalf("rememberSelection: %v", err)
	}
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "ui-author", Brief: "Build UI", Model: "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	memberByName := func(snap *SwarmStateSnapshot, name string) *SwarmMember {
		if snap == nil {
			return nil
		}
		for i := range snap.Members {
			if snap.Members[i].Name == name {
				return &snap.Members[i]
			}
		}
		return nil
	}
	workerConv := addOut.Details["conversation_id"].(string)
	h.waitFor(5*time.Second, "worker finishes initial brief and parks waiting", func() bool {
		m := memberByName(h.swarms.GetSwarm(coord.ID, 20), "ui-author")
		return m != nil && m.RunState == swarmRunWaiting
	})

	// Subscribe to the worker session as the full-screen UI does.
	sendWS := func(payload map[string]any) {
		raw, _ := json.Marshal(payload)
		h.server.dispatch(raw)
	}
	sendWS(map[string]any{"type": "subscribe_session", "sessionId": workerConv})

	// 1. Direct configure_session on worker updates swarm member model & leaves host lastSelection untouched!
	sendWS(map[string]any{
		"type":      "configure_session",
		"sessionId": workerConv,
		"model":     "gpt-5.4",
		"options":   map[string]any{"effort": "medium", "mode": "agentic", "access": "auto"},
	})
	h.waitFor(5*time.Second, "swarm member model synced from direct configure_session", func() bool {
		m := memberByName(h.swarms.GetSwarm(coord.ID, 20), "ui-author")
		return m != nil && m.Model == "gpt-5.4"
	})
	if cfg := h.cfg.load(); cfg == nil || cfg.LastSelection == nil || cfg.LastSelection.Model != "claude-opus-4-6" {
		t.Fatalf("worker configure_session must not overwrite host lastSelection, got %+v", cfg.LastSelection)
	}

	// 2. Direct update_skills on worker toggles add-on skills while keeping swarm_worker locked at priority 1.
	sendWS(map[string]any{
		"type":      "update_skills",
		"sessionId": workerConv,
		"set": map[string]any{
			"generative_ui_agentic": map[string]any{"active": true},
			"build":                 map[string]any{"active": true},
			"swarm_worker":          map[string]any{"active": false},
		},
		"unset": []string{"swarm_worker"},
		"order": []string{"generative_ui_agentic", "swarm_worker"},
	})
	h.waitFor(5*time.Second, "worker add-on skill activated and swarm_worker protected", func() bool {
		rec, err := h.swarms.loadSessionRecord(workerConv)
		return err == nil &&
			rec.Skills["swarm_worker"].Active &&
			rec.Skills["swarm_worker"].Priority == 1 &&
			!rec.Skills["build"].Active &&
			rec.Skills["generative_ui_agentic"].Active
	})

	// 3. Direct prompt to live waiting worker runs turn & returns to waiting!
	sendWS(map[string]any{
		"type":      "prompt",
		"sessionId": workerConv,
		"requestId": "req_worker_direct_1",
		"text":      "Tighten header padding to 12px",
	})
	h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "prompt_accepted" && ev["requestId"] == "req_worker_direct_1"
	})
	h.waitFor(5*time.Second, "worker executed direct prompt and returned to waiting", func() bool {
		turnMu.Lock()
		seen := false
		for _, p := range prompts {
			if p == "Tighten header padding to 12px" {
				seen = true
			}
		}
		turnMu.Unlock()
		m := memberByName(h.swarms.GetSwarm(coord.ID, 20), "ui-author")
		return seen && m != nil && m.RunState == swarmRunWaiting
	})

	// 4. Kill worker -> buildSessionDataOpts sets swarmKilled=true AND direct send_prompt is rejected read-only!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "kill", Name: "ui-author"}); err != nil {
		t.Fatalf("kill worker: %v", err)
	}
	evData, errMsg := h.server.buildSessionData(workerConv, "req_killed_data")
	if errMsg != "" || evData == nil {
		t.Fatalf("buildSessionData on killed worker failed: %s", errMsg)
	}
	sessMap, _ := evData["session"].(map[string]any)
	if sessMap["swarmKilled"] != true {
		t.Fatalf("expected swarmKilled=true on killed worker session_data, got %+v", sessMap)
	}
	sendWS(map[string]any{
		"type":      "prompt",
		"sessionId": workerConv,
		"requestId": "req_worker_killed_1",
		"text":      "Should fail read-only",
	})
	errEv := h.waitEvent(5*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "error" && ev["requestId"] == "req_worker_killed_1"
	})
	if errEv == nil || !strings.Contains(strings.ToLower(fmt.Sprint(errEv["message"])), "killed") {
		t.Fatalf("expected read-only killed worker error, got %+v", errEv)
	}
}

// ============================================================================
// Case 16: swarm_plan rejects "coordinator" in tasks and threads[].tasks
// ============================================================================

func TestSwarmPlanRejectsCoordinator(t *testing.T) {
	t.Parallel()
	const wantErr = `swarm_plan tasks must only name workers, never "coordinator"`
	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{
			name: "lowercase in tasks",
			raw:  `{"goal":{"title":"Build app"},"tasks":{"coordinator":"Orchestrate","builder":"Build"}}`,
		},
		{
			name: "mixed case with spaces in tasks",
			raw:  `{"goal":{"title":"Build app"},"tasks":{"  Coordinator ":"Orchestrate"}}`,
		},
		{
			name: "lowercase in threads tasks",
			raw:  `{"goal":{"title":"Build app"},"tasks":{"builder":"Build"},"threads":[{"id":"t-1","title":"Core","tasks":["coordinator","builder"]}]}`,
		},
		{
			name: "uppercase in threads tasks",
			raw:  `{"goal":{"title":"Build app"},"tasks":{"builder":"Build"},"threads":[{"id":"t-1","title":"Core","tasks":["COORDINATOR"]}]}`,
		},
	}
	for _, tc := range invalidPayloads {
		if _, err := validateAndParseSwarmPlan(json.RawMessage(tc.raw)); err == nil || err.Error() != wantErr {
			t.Fatalf("%s: got err=%v, want %q", tc.name, err, wantErr)
		}
	}

	// End-to-end via swarmSupervisor.UpdateSwarmPlan must reject too!
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_plan_guard")
	ctx := context.Background()

	if _, err := h.swarms.UpdateSwarmPlan(ctx, coord.ID, json.RawMessage(`{
		"goal": {"title": "Ship release"},
		"tasks": {"coordinator": "Coordinate", "builder": "Build"},
		"threads": [{"id": "t-main", "title": "Main", "tasks": ["builder"]}]
	}`)); err == nil || err.Error() != wantErr {
		t.Fatalf("UpdateSwarmPlan with coordinator in tasks: err=%v, want %q", err, wantErr)
	}
	if _, err := h.swarms.UpdateSwarmPlan(ctx, coord.ID, json.RawMessage(`{
		"goal": {"title": "Ship release"},
		"tasks": {"builder": "Build"},
		"threads": [{"id": "t-main", "title": "Main", "tasks": ["Coordinator"]}]
	}`)); err == nil || err.Error() != wantErr {
		t.Fatalf("UpdateSwarmPlan with coordinator in threads: err=%v, want %q", err, wantErr)
	}

	// Valid worker-only plan succeeds cleanly.
	if _, err := h.swarms.UpdateSwarmPlan(ctx, coord.ID, json.RawMessage(`{
		"goal": {"title": "Ship release", "line": "Deliver verified build"},
		"tasks": {"builder": "Build binary", "verifier": "Run test suite"},
		"threads": [{"id": "t-main", "title": "Main", "tasks": ["builder", "verifier"]}]
	}`)); err != nil {
		t.Fatalf("expected valid worker-only plan to succeed, got: %v", err)
	}
}

// ============================================================================
// Case 17: Shared Swarm Scratch dir, screenshot serving & parent purge cleanup
// ============================================================================

func TestSwarmScratchDirScreenshotsAndPurge(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_scratch")
	ctx := context.Background()

	// Invalid / traversal IDs return empty string cleanly.
	if got := h.swarms.SwarmScratchDir(""); got != "" {
		t.Fatalf("expected empty scratch dir for empty swarmID, got %q", got)
	}
	if got := h.swarms.SwarmScratchDir("../escape"); got != "" {
		t.Fatalf("expected empty scratch dir for traversal swarmID, got %q", got)
	}

	// Valid coordinator swarmID creates <root>/swarms/<coordID>/scratch.
	scratchDir := h.swarms.SwarmScratchDir(coord.ID)
	wantDir := filepath.Join(h.swarms.rootDir(), "swarms", coord.ID, "scratch")
	if scratchDir != wantDir {
		t.Fatalf("SwarmScratchDir = %q, want %q", scratchDir, wantDir)
	}
	if info, err := os.Stat(scratchDir); err != nil || !info.IsDir() {
		t.Fatalf("expected scratch dir created on disk: err=%v info=%v", err, info)
	}

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "ui-shot", Brief: "Capture UI in shared scratch",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)

	validPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
	scratchShot := filepath.Join(scratchDir, "dashboard.png")
	if err := os.WriteFile(scratchShot, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	outsideShot := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsideShot, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkShot := filepath.Join(scratchDir, "escape.png")
	symlinkCreated := os.Symlink(outsideShot, symlinkShot) == nil

	postText := fmt.Sprintf("Screenshot: %s | Dashboard from shared scratch", scratchShot)
	if symlinkCreated {
		postText += "\n" + fmt.Sprintf("Screenshot: %s | Symlink escape from scratch", symlinkShot)
	}
	if _, err := h.swarms.PostBoardMessage(ctx, workerConv, 0, tools.SwarmPostRequest{Text: postText}); err != nil {
		t.Fatal(err)
	}
	snap := h.swarms.GetSwarm(coord.ID, 50)
	if len(snap.Screenshots) == 0 {
		t.Fatal("expected scratch screenshot registered in snapshot")
	}

	// Serving screenshot from shared Swarm scratch dir MUST succeed!
	_, mime, b64, sumHex, err := h.swarms.GetSwarmScreenshot(coord.ID, snap.Screenshots[0].Path)
	if err != nil || mime != "image/png" || sumHex == "" {
		t.Fatalf("expected shared scratch screenshot to be served cleanly: err=%v mime=%q sum=%q", err, mime, sumHex)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(decoded) != len(validPNG) {
		t.Fatalf("decoded scratch PNG mismatch: err=%v len=%d", err, len(decoded))
	}

	// Symlink escape from scratch dir MUST be rejected!
	if symlinkCreated && len(snap.Screenshots) >= 2 {
		if _, _, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, snap.Screenshots[1].Path); err == nil {
			t.Fatal("expected symlink escape out of shared swarm scratch dir to be rejected")
		}
	}

	// Purging coordinator removes <root>/swarms/<coordID>/ including scratch/, and SwarmScratchDir refuses to recreate it!
	if err := h.admin.purgeSession(coord.ID); err != nil {
		t.Fatalf("purgeSession: %v", err)
	}
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("expected shared swarm scratch dir deleted on parent purge: %v", err)
	}
	if got := h.swarms.SwarmScratchDir(coord.ID); got != "" {
		t.Fatalf("SwarmScratchDir must return empty for purged session, got %q", got)
	}
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("SwarmScratchDir must NOT recreate deleted scratch dir: %v", err)
	}
}

// ============================================================================
// Case 18: member_error wake phrasing & deduplication per failing worker
// ============================================================================

func TestSwarmMemberErrorPhrasingAndDedup(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	var coordMu sync.Mutex
	var coordWakePrompts []string

	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if env.actorID == "sess_coord_errdedup" {
			coordMu.Lock()
			coordWakePrompts = append(coordWakePrompts, snap.prompt)
			coordMu.Unlock()
		}
		finishWorkerMsg(env, snap, "", "")
	}
	h := newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_errdedup")
	ctx := context.Background()

	outA, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "alpha", Brief: "Slice A",
	})
	if err != nil {
		t.Fatal(err)
	}
	alphaConv := outA.Details["conversation_id"].(string)

	outB, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "beta", Brief: "Slice B",
	})
	if err != nil {
		t.Fatal(err)
	}
	betaConv := outB.Details["conversation_id"].(string)

	// Wait for initial worker turns to finish while coordinator is still marked working (LeaseEpoch=1).
	h.waitFor(3*time.Second, "alpha and beta waiting", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 20)
		waiting := 0
		for _, m := range snap.Members {
			if (m.Name == "alpha" || m.Name == "beta") && m.RunState == swarmRunWaiting {
				waiting++
			}
		}
		return waiting == 2
	})

	// Simulate alpha failing TWICE while coordinator is still working (never woke yet),
	// plus beta failing ONCE.
	h.swarms.OnMemberTurnFinished(coord.ID, alphaConv, 0, false, "", "first alpha boom", "error", "")
	h.swarms.OnMemberTurnFinished(coord.ID, alphaConv, 0, false, "", "second alpha boom (latest)", "error", "")
	h.swarms.OnMemberTurnFinished(coord.ID, betaConv, 0, false, "", "beta 429 rate limit", "quota", "")

	// Synchronize on actor state and verify disk PendingWakes coalesced alpha's two errors into ONE!
	h.waitFor(3*time.Second, "consolidated error wakes persisted", func() bool {
		st, err := loadSwarmDiskState(swarmStatePath(h.swarms.rootDir(), coord.ID))
		if err != nil || st == nil {
			return false
		}
		alphaCount, betaCount := 0, 0
		hasLatestAlpha := false
		for _, w := range st.PendingWakes {
			if w.Member != swarmRoleCoordinator || w.Kind != "member_error" {
				continue
			}
			if w.DedupKey == "alpha" {
				alphaCount++
				if strings.Contains(w.Text, "second alpha boom (latest)") {
					hasLatestAlpha = true
				}
			}
			if w.DedupKey == "beta" {
				betaCount++
			}
		}
		return alphaCount == 1 && betaCount == 1 && hasLatestAlpha
	})

	// Verify exact phrasing on disk (no confusing Phase-1 "The subagent Swarm Worker" wording).
	st, err := loadSwarmDiskState(swarmStatePath(h.swarms.rootDir(), coord.ID))
	if err != nil {
		t.Fatal(err)
	}
	errWakes := 0
	for _, w := range st.PendingWakes {
		if w.Kind != "member_error" {
			continue
		}
		errWakes++
		if strings.Contains(w.Text, "The subagent") {
			t.Fatalf("member_error still contains legacy Phase-1 wording: %q", w.Text)
		}
		if w.DedupKey == "alpha" {
			wantAlpha := fmt.Sprintf(
				"Swarm worker @alpha (role: worker, session: %s) failed with an error and is now waiting: second alpha boom (latest)\nInspect its transcript with swarm({action:\"transcript\", name:\"alpha\"}) or recover with swarm({action:\"model\", ...}) / post_message.",
				alphaConv,
			)
			if w.Text != wantAlpha {
				t.Fatalf("alpha error wake mismatch:\ngot:  %q\nwant: %q", w.Text, wantAlpha)
			}
		}
	}
	if errWakes != 2 {
		t.Fatalf("expected exactly 2 consolidated member_error wakes (1 alpha + 1 beta), got %d: %+v", errWakes, st.PendingWakes)
	}

	// Now park coordinator -> coordinator receives exactly 2 wakes (1 for alpha's latest error, 1 for beta).
	h.swarms.OnMemberTurnFinished(coord.ID, coord.ID, 1, true, "", "", "", "")
	h.waitFor(3*time.Second, "coordinator receives consolidated alpha and beta error wakes", func() bool {
		coordMu.Lock()
		defer coordMu.Unlock()
		return len(coordWakePrompts) >= 2
	})
	time.Sleep(100 * time.Millisecond)
	coordMu.Lock()
	gotCount := len(coordWakePrompts)
	joined := strings.Join(coordWakePrompts, "\n---\n")
	coordMu.Unlock()
	if gotCount != 2 {
		t.Fatalf("expected exactly 2 coordinator error wakes (deduped alpha + beta), got %d:\n%s", gotCount, joined)
	}
	if strings.Contains(joined, "first alpha boom") {
		t.Fatalf("superseded first alpha error should have been coalesced away:\n%s", joined)
	}
	if !strings.Contains(joined, "second alpha boom (latest)") || !strings.Contains(joined, "beta 429 rate limit") {
		t.Fatalf("expected both latest alpha and beta error notices:\n%s", joined)
	}

	// A LATER failure of alpha after recovery must STILL wake coordinator (unique WakeID, not suppressed)!
	h.swarms.OnMemberTurnFinished(coord.ID, alphaConv, 0, false, "", "third alpha boom after recovery", "error", "")
	h.waitFor(3*time.Second, "coordinator wakes on subsequent alpha failure", func() bool {
		coordMu.Lock()
		defer coordMu.Unlock()
		for _, p := range coordWakePrompts {
			if strings.Contains(p, "third alpha boom after recovery") {
				return true
			}
		}
		return false
	})
}

// ============================================================================
// Case 19: Coordinator kickoff -> finish_entire_request parks -> worker @coordinator [done] wakes!
// ============================================================================

func TestSwarmCoordinatorKickoffFinishParksAndWakesOnWorkerDone(t *testing.T) {
	t.Parallel()
	t.Run("worker_posts_done_after_coordinator_kickoff_finish", func(t *testing.T) {
		workDir := t.TempDir()
		releaseBuilder := make(chan struct{})
		builderDonePosted := make(chan int, 1)

		var coordMu sync.Mutex
		var coordTurns int
		var coordPrompts []string
		var h *swarmTestHarness

		workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if env.actorID == "sess_coord_kickoff_a" {
				coordMu.Lock()
				coordTurns++
				turnNum := coordTurns
				coordPrompts = append(coordPrompts, snap.prompt)
				coordMu.Unlock()

				if turnNum == 1 {
					// Real core.Agent running Kickoff: title -> add -> swarm_plan -> finish_entire_request!
					sp := &scriptedProvider{
						steps: []func(provider.Request) ([]provider.Event, error){
							func(_ provider.Request) ([]provider.Event, error) {
								return []provider.Event{
									provider.EventDone{
										Stop: provider.StopToolUse,
										Message: provider.Message{
											Role: provider.RoleAssistant,
											Content: []provider.Content{
												provider.ToolCallBlock{
													ID:        "tc_title",
													Name:      "swarm",
													Arguments: json.RawMessage(`{"action":"title","title":"Kickoff Wake Test"}`),
												},
												provider.ToolCallBlock{
													ID:        "tc_add",
													Name:      "swarm",
													Arguments: json.RawMessage(`{"action":"add","name":"builder","brief":"Implement feature X and post @coordinator [done]"}`),
												},
												provider.ToolCallBlock{
													ID:        "tc_plan",
													Name:      "swarm_plan",
													Arguments: json.RawMessage(`{"goal":{"title":"Ship Feature X","line":"Build and verify feature X"},"tasks":{"builder":"Implement feature X"},"threads":[{"id":"t-build","title":"Build","tasks":["builder"]}]}`),
												},
											},
										},
									},
								}, nil
							},
							func(_ provider.Request) ([]provider.Event, error) {
								return []provider.Event{
									provider.EventDone{
										Stop: provider.StopToolUse,
										Message: provider.Message{
											Role: provider.RoleAssistant,
											Content: []provider.Content{
												provider.ToolCallBlock{
													ID:        "tc_finish_kickoff",
													Name:      "finish_entire_request",
													Arguments: json.RawMessage(`{"final_message_to_user":"Started the swarm with @builder working on Feature X.\n\n[Open Swarm Board](swarm:board)"}`),
												},
											},
										},
									},
								}, nil
							},
						},
					}
					reg := core.NewRegistry(
						&tools.SwarmTool{Host: h.swarms, SessionID: env.actorID, LeaseEpoch: snap.swarmLeaseEpoch},
						&tools.SwarmPlanTool{Host: h.swarms, SessionID: env.actorID},
						&tools.FinishEntireRequestTool{Mode: "swarm", OnFinish: func() error { return nil }},
					)
					agent := core.NewAgent(sp, "claude-sonnet-4-6", "sys", reg)
					agent.TurnIndex = snap.turnIndex
					agent.PersistentTurns = true
					agent.CompletionTool = completionToolName
					agent.OnNaturalStop = func(ctx context.Context, _ provider.Message) (string, bool) {
						return h.swarms.OnTurnNaturalStop(ctx, env.actorID, env.actorID, snap.swarmLeaseEpoch)
					}
					agent.OnMessageAppended = func(msg provider.Message) {
						if msg.TurnIndex == 0 {
							msg.TurnIndex = snap.turnIndex
						}
						env.inbox <- Envelope{
							Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(msg)},
							Epoch:   snap.epoch,
						}
					}
					if err := agent.Prompt(ctx, snap.prompt, nil, nil); err != nil {
						finishWorkerMsg(env, snap, err.Error(), "error")
						return
					}
					finishWorkerMsg(env, snap, "", "")
					return
				}

				// Turn 2: woken automatically by worker's @coordinator [done]!
				// Read board, post [done] (no @), finish cleanly via finish_entire_request.
				if _, err := h.swarms.ReadBoard(ctx, env.actorID, tools.SwarmReadRequest{Since: 0, HasSince: true, Limit: 50}); err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				if _, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "[done] Verified feature X delivery",
				}); err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				finishWorkerMsg(env, snap, "", "")
				return
			}

			// Worker "builder": wait until coordinator has cleanly parked via finish_entire_request!
			if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "builder" {
				select {
				case <-releaseBuilder:
				case <-ctx.Done():
					finishWorkerMsg(env, snap, "", "")
					return
				}
				// Passive unaddressed post first (must NOT wake coordinator).
				if _, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "Starting build for feature X",
				}); err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				// Wait briefly so any erroneous wake on passive post would be caught.
				time.Sleep(80 * time.Millisecond)
				coordMu.Lock()
				turnsAfterPassive := coordTurns
				coordMu.Unlock()
				if turnsAfterPassive != 1 {
					finishWorkerMsg(env, snap, fmt.Sprintf("passive post woke coordinator unexpectedly (turns=%d)", turnsAfterPassive), "error")
					return
				}

				// Final handoff mentioning @coordinator [done]!
				out, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "@coordinator [done] Feature X built and all tests pass.",
				})
				if err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				if _, err := h.swarms.SwarmWait(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmWaitRequest{
					Since:        1,
					MentionsOnly: true,
				}); err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				builderDonePosted <- out.Details["seq"].(int)
				finishWorkerMsg(env, snap, "", "")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		}

		h = newSwarmTestHarness(t, workDir, workerFn)
		coord := h.createCoordinator("sess_coord_kickoff_a")

		// Kick off Turn 1 via real sessionActor userPromptMsg!
		r := h.sup.route(coord.ID, false)
		if r.Error != "" {
			t.Fatalf("route coord: %s", r.Error)
		}
		pReply := make(chan any, 1)
		r.Inbox <- Envelope{
			SessionID: coord.ID,
			Payload:   userPromptMsg{Text: "Build feature X using a swarm", Reply: pReply},
		}
		if pr := (<-pReply).(promptResult); pr.Error != "" {
			t.Fatalf("prompt coord: %s", pr.Error)
		}

		// 1. Coordinator MUST cleanly park in waiting/mentions after finish_entire_request!
		h.waitFor(5*time.Second, "coordinator parks waiting after kickoff finish_entire_request", func() bool {
			snap := h.swarms.GetSwarm(coord.ID, 50)
			if snap == nil {
				return false
			}
			for _, m := range snap.Members {
				if m.Name == swarmRoleCoordinator {
					return m.RunState == swarmRunWaiting && m.WakeMode == swarmWakeMentions && snap.ReplyAsk == ""
				}
			}
			return false
		})

		// 2. Release builder -> posts passive note, then @coordinator [done] -> coordinator MUST wake automatically!
		close(releaseBuilder)
		var doneSeq int
		select {
		case doneSeq = <-builderDonePosted:
		case <-time.After(5 * time.Second):
			t.Fatal("builder did not post @coordinator [done]")
		}

		h.waitFor(5*time.Second, "coordinator automatically wakes for Turn 2 and closes swarm", func() bool {
			coordMu.Lock()
			turns := coordTurns
			coordMu.Unlock()
			snap := h.swarms.GetSwarm(coord.ID, 50)
			if snap == nil || turns < 2 || snap.Phase != swarmPhaseClosed {
				return false
			}
			for _, m := range snap.Members {
				if m.Name == swarmRoleCoordinator {
					return m.RunState == swarmRunWaiting
				}
			}
			return false
		})
		// Ensure no spurious Turn 3 after coordinator read the board and closed!
		time.Sleep(120 * time.Millisecond)
		coordMu.Lock()
		defer coordMu.Unlock()
		if coordTurns != 2 {
			t.Fatalf("expected exactly 2 coordinator turns (kickoff + wake on [done]), got %d: %v", coordTurns, coordPrompts)
		}
		wantNudge := fmt.Sprintf("[swarm] new board message #%d", doneSeq)
		if !strings.Contains(coordPrompts[1], wantNudge) {
			t.Fatalf("Turn 2 wake prompt missing %q:\n%s", wantNudge, coordPrompts[1])
		}
	})

	t.Run("worker_posts_done_before_coordinator_kickoff_finish_still_wakes", func(t *testing.T) {
		workDir := t.TempDir()
		builderPostedWhileCoordWorking := make(chan int, 1)

		var coordMu sync.Mutex
		var coordTurns int
		var coordPrompts []string
		var h *swarmTestHarness

		workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if env.actorID == "sess_coord_kickoff_b" {
				coordMu.Lock()
				coordTurns++
				turnNum := coordTurns
				coordPrompts = append(coordPrompts, snap.prompt)
				coordMu.Unlock()

				if turnNum == 1 {
					if _, err := h.swarms.SwarmAction(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmToolRequest{
						Action: "title", Title: "Fast Worker Race",
					}); err != nil {
						finishWorkerMsg(env, snap, err.Error(), "error")
						return
					}
					if _, err := h.swarms.SwarmAction(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmToolRequest{
						Action: "add", Name: "fast", Brief: "Finish immediately",
					}); err != nil {
						finishWorkerMsg(env, snap, err.Error(), "error")
						return
					}
					// Wait until fast worker ALREADY posted @coordinator [done] BEFORE coordinator finishes Turn 1!
					select {
					case <-builderPostedWhileCoordWorking:
					case <-time.After(5 * time.Second):
						finishWorkerMsg(env, snap, "fast worker did not post before kickoff ended", "error")
						return
					}
					// Now coordinator finishes Turn 1 via finish_entire_request without reading #2 yet!
					finishWorkerMsg(env, snap, "", "")
					return
				}

				// Turn 2: must wake immediately for the unread #2!
				_, _ = h.swarms.ReadBoard(ctx, env.actorID, tools.SwarmReadRequest{Since: 0, HasSince: true, Limit: 50})
				finishWorkerMsg(env, snap, "", "")
				return
			}

			if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "fast" {
				out, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "@coordinator [done] Finished before kickoff even parked!",
				})
				if err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				builderPostedWhileCoordWorking <- out.Details["seq"].(int)
				finishWorkerMsg(env, snap, "", "")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		}

		h = newSwarmTestHarness(t, workDir, workerFn)
		coord := h.createCoordinator("sess_coord_kickoff_b")

		r := h.sup.route(coord.ID, false)
		if r.Error != "" {
			t.Fatalf("route coord: %s", r.Error)
		}
		pReply := make(chan any, 1)
		r.Inbox <- Envelope{
			SessionID: coord.ID,
			Payload:   userPromptMsg{Text: "Run fast swarm", Reply: pReply},
		}
		if pr := (<-pReply).(promptResult); pr.Error != "" {
			t.Fatalf("prompt coord: %s", pr.Error)
		}

		h.waitFor(5*time.Second, "coordinator wakes immediately after kickoff finishes for in-flight @coordinator [done]", func() bool {
			coordMu.Lock()
			defer coordMu.Unlock()
			return coordTurns >= 2
		})
		time.Sleep(100 * time.Millisecond)
		coordMu.Lock()
		defer coordMu.Unlock()
		if coordTurns != 2 {
			t.Fatalf("expected exactly 2 coordinator turns, got %d: %v", coordTurns, coordPrompts)
		}
		if !strings.Contains(coordPrompts[1], "[swarm] new board message #2") {
			t.Fatalf("expected Turn 2 wake for #2, got:\n%s", coordPrompts[1])
		}
	})
}

// ============================================================================
// Case 20: Builtin swarm & swarm_worker prompts contract (QuickJS load check)
// ============================================================================

func TestSwarmBuiltinPromptsContract(t *testing.T) {
	t.Parallel()
	list, errs := builtinSkills()
	if len(errs) > 0 {
		t.Fatalf("builtin skills parse errors: %v", errs)
	}
	sw, ok := list["swarm"]
	if !ok {
		t.Fatal("builtin swarm skill missing")
	}
	swW, ok := list["swarm_worker"]
	if !ok {
		t.Fatal("builtin swarm_worker skill missing")
	}
	// Critical regression guard: swarm.js must NEVER append agenticBase.body's conflicting finish rule!
	if strings.Contains(sw.Body, "When you have finished all requested work") {
		t.Fatal("swarm.js must NOT concatenate agenticBase.body's conflicting completion rule")
	}
	for _, needle := range []string{
		"DO NOT DO THE WORK YOURSELF",
		"STRICT PRE-SPAWN BUDGET",
		"unzip",
		"pip",
		"CONTRACT.md",
		"KICKOFF MUST PARK IMMEDIATELY",
		"does NOT end the swarm",
		"NEVER ASSIGN `coordinator` IN `swarm_plan`",
		"Shared Swarm Scratch",
		"$SWARM_SCRATCH",
		"$BRAIN_DIR",
		"NATIVE TOOLS FIRST",
		"headless",
		"[Open Swarm Board](swarm:board)",
	} {
		if !strings.Contains(sw.Body, needle) {
			t.Fatalf("swarm.js missing required contract rule %q", needle)
		}
	}
	for _, needle := range []string{
		"Shared Swarm Scratch",
		"$SWARM_SCRATCH",
		"$BRAIN_DIR",
		"NEVER",
		"read",
		"headless",
		"post_message",
		"swarm_wait",
	} {
		if !strings.Contains(swW.Body, needle) {
			t.Fatalf("swarm_worker.js missing required contract rule %q", needle)
		}
	}
}

// ============================================================================
// Case 21: MSYS Screenshot: path normalization & get_swarm_screenshot confinement
// ============================================================================

func toWindowsMSYSForm(absPath string, cygdrive bool) string {
	slash := filepath.ToSlash(absPath)
	if len(slash) >= 3 && slash[1] == ':' && slash[2] == '/' {
		drive := strings.ToLower(slash[:1])
		if cygdrive {
			return "/cygdrive/" + drive + slash[2:]
		}
		return "/" + drive + slash[2:]
	}
	return slash
}

func TestSwarmScreenshotsMSYSNormalizationAndConfinement(t *testing.T) {
	t.Parallel()
	// Part A: deterministic cross-OS normalization checks (run on both Windows and Linux CI).
	winCases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{raw: `/c/Users/dev/.indirect-code/swarms/s1/scratch/shot.png`, want: `C:/Users/dev/.indirect-code/swarms/s1/scratch/shot.png`, ok: true},
		{raw: `/C/Users/dev/shot.png`, want: `C:/Users/dev/shot.png`, ok: true},
		{raw: `/cygdrive/c/Users/dev/shot.png`, want: `C:/Users/dev/shot.png`, ok: true},
		{raw: `/CYGDRIVE/d/work/ui/shot.webp`, want: `D:/work/ui/shot.webp`, ok: true},
		{raw: "`/c/Users/dev/shot.png`", want: `C:/Users/dev/shot.png`, ok: true},
		{raw: `"/cygdrive/c/Users/dev/sub/../shot.png"`, want: `C:/Users/dev/shot.png`, ok: true},
		{raw: `C:\Users\dev\shot.png`, want: `C:/Users/dev/shot.png`, ok: true},
		{raw: `/etc/passwd`, want: `/etc/passwd`, ok: true},
		{raw: `/tmp/shot.png`, want: `/tmp/shot.png`, ok: true},
		{raw: `/cygdrive/foo/bar.png`, want: `/cygdrive/foo/bar.png`, ok: true},
		{raw: `//server/share/shot.png`, want: ``, ok: false},
		{raw: `\\server\share\shot.png`, want: ``, ok: false},
		{raw: `relative/shot.png`, want: ``, ok: false},
	}
	for _, tc := range winCases {
		got, ok := normalizeCrossPlatformAbsPathForOS(tc.raw, true)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("normalizeCrossPlatformAbsPathForOS(%q, true) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
	// On non-Windows OSes, "/c/..." MUST remain a POSIX path and NOT become "C:/...".
	if got, ok := normalizeCrossPlatformAbsPathForOS(`/c/Users/dev/shot.png`, false); !ok || got != `/c/Users/dev/shot.png` {
		t.Fatalf("non-Windows normalization mutated POSIX path: got (%q, %v)", got, ok)
	}
	// Dedup identity parity across C:\, C:/, /c/, and /cygdrive/c/ on Windows normalization.
	p1, _ := normalizeCrossPlatformAbsPathForOS(`C:\Users\dev\shot.png`, true)
	p2, _ := normalizeCrossPlatformAbsPathForOS(`/c/Users/dev/shot.png`, true)
	p3, _ := normalizeCrossPlatformAbsPathForOS(`/cygdrive/c/Users/dev/shot.png`, true)
	if p1 != p2 || p2 != p3 || screenshotIDForPath(p1) != screenshotIDForPath(p2) || screenshotIDForPath(p2) != screenshotIDForPath(p3) {
		t.Fatalf("MSYS and Windows screenshot forms must normalize & dedup identically: %q / %q / %q", p1, p2, p3)
	}

	// Part B: End-to-end worker post -> GetSwarm -> GetSwarmScreenshot with MSYS paths on Windows (native on Unix).
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_msys_shot")
	ctx := context.Background()

	scratchDir := h.swarms.SwarmScratchDir(coord.ID)
	if scratchDir == "" {
		t.Fatal("expected non-empty SwarmScratchDir")
	}
	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "qa-ui", Brief: "Verify UI screenshots",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)

	validPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
	shotPath := filepath.Join(scratchDir, "msys-ui.png")
	if err := os.WriteFile(shotPath, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	outsideShot := filepath.Join(outsideDir, "outside.png")
	if err := os.WriteFile(outsideShot, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}

	postShot := shotPath
	postOutside := outsideShot
	if runtime.GOOS == "windows" {
		msysShot := toWindowsMSYSForm(shotPath, false)
		cygShot := toWindowsMSYSForm(shotPath, true)
		postOutside = toWindowsMSYSForm(outsideShot, false)
		// Post both /c/... and /cygdrive/c/... for the same file: must dedup into 1 screenshot!
		postText := fmt.Sprintf("Screenshot: %s | MSYS unish screenshot\nScreenshot: %s | Duplicate cygdrive form\nScreenshot: %s | Outside root", msysShot, cygShot, postOutside)
		if _, err := h.swarms.PostBoardMessage(ctx, workerConv, 0, tools.SwarmPostRequest{Text: postText}); err != nil {
			t.Fatal(err)
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		if len(snap.Screenshots) != 2 {
			t.Fatalf("expected 2 unique screenshots (deduped scratch + outside), got %d: %+v", len(snap.Screenshots), snap.Screenshots)
		}
		// Both the normalized snapshot path AND raw MSYS path must resolve cleanly via GetSwarmScreenshot.
		for _, queryPath := range []string{snap.Screenshots[0].Path, msysShot, cygShot} {
			_, mime, b64, sumHex, err := h.swarms.GetSwarmScreenshot(coord.ID, queryPath)
			if err != nil || mime != "image/png" || sumHex == "" {
				t.Fatalf("GetSwarmScreenshot(%q) failed: err=%v mime=%q sum=%q", queryPath, err, mime, sumHex)
			}
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil || len(decoded) != len(validPNG) {
				t.Fatalf("decoded PNG mismatch for %q: err=%v len=%d", queryPath, err, len(decoded))
			}
		}
		// Outside MSYS path MUST remain rejected.
		if _, _, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, postOutside); err == nil {
			t.Fatalf("outside MSYS screenshot path %q MUST be rejected", postOutside)
		}
	} else {
		postText := fmt.Sprintf("Screenshot: %s | Shared scratch shot\nScreenshot: %s | Outside root", postShot, postOutside)
		if _, err := h.swarms.PostBoardMessage(ctx, workerConv, 0, tools.SwarmPostRequest{Text: postText}); err != nil {
			t.Fatal(err)
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		if len(snap.Screenshots) != 2 {
			t.Fatalf("expected 2 screenshots, got %d", len(snap.Screenshots))
		}
		_, mime, _, sumHex, err := h.swarms.GetSwarmScreenshot(coord.ID, snap.Screenshots[0].Path)
		if err != nil || mime != "image/png" || sumHex == "" {
			t.Fatalf("GetSwarmScreenshot failed: err=%v mime=%q", err, mime)
		}
		if _, _, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, postOutside); err == nil {
			t.Fatalf("outside screenshot path %q MUST be rejected", postOutside)
		}
	}
}

// ============================================================================
// Case 22: End-to-end turn_worker + session_actor Shared Swarm Scratch wiring
// ============================================================================

func TestSwarmTurnWorkerSharedScratchWiringEndToEnd(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	// Mirror the real production daemon layout: <tmp>/.indirect-code/slots/slot-a
	// so IsSensitiveDaemonPath actively guards <root>/slots/ and sibling <root>/swarms/.
	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	dataDir := filepath.Join(daemonRoot, "slots", "slot-a")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	slotCfgPath := filepath.Join(dataDir, "config.json")
	if err := os.WriteFile(slotCfgPath, []byte(`{"secret":"do-not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	siblingScratchDir := filepath.Join(daemonRoot, "swarms", "sess_other_swarm", "scratch")
	if err := os.MkdirAll(siblingScratchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingSecret := filepath.Join(siblingScratchDir, "secret.txt")
	if err := os.WriteFile(siblingSecret, []byte("other-swarm-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Gate real worker goroutines so our test exercises live sessionActor approval
	// round-trips while keeping deterministic synchronous control.
	type liveTurn struct {
		snap workerSnapshot
		env  workerEnv
		ctx  context.Context
		done chan struct{}
	}
	turnsMu := sync.Mutex{}
	turnsCh := map[string]chan *liveTurn{}
	getTurnCh := func(sid string) chan *liveTurn {
		turnsMu.Lock()
		defer turnsMu.Unlock()
		ch, ok := turnsCh[sid]
		if !ok {
			ch = make(chan *liveTurn, 2)
			turnsCh[sid] = ch
		}
		return ch
	}

	h := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		lt := &liveTurn{snap: snap, env: env, ctx: ctx, done: make(chan struct{})}
		getTurnCh(env.actorID) <- lt
		select {
		case <-lt.done:
		case <-ctx.Done():
		}
		finishWorkerMsg(env, snap, "", "")
	})

	// 1. Create coordinator (auto jailed mode, swarm skill active) BEFORE spawning any worker.
	coord := h.createCoordinator("sess_coord_wiring")

	// Create a non-swarm "build" session to verify zero leakage of Swarm scratch instructions/access.
	now := time.Now().UnixMilli()
	nonSwarmRec := &SessionRecord{
		ID:          "sess_plain_build",
		CWD:         workDir,
		Title:       "Plain Build",
		TitleSource: "manual",
		Model:       "claude-sonnet-4-6",
		Status:      "idle",
		Jailed:      true,
		CreatedAt:   now,
		UpdatedAt:   now,
		Options:     SessionOptions{Mode: "agentic", Access: "auto", Effort: "medium"},
		Skills:      map[string]skills.SessionSkill{"build": {Active: true, Priority: 1}},
	}
	if err := newDiskStore(h.dataDir).writeMetaV2(nonSwarmRec.ID, recordMeta(nonSwarmRec)); err != nil {
		t.Fatal(err)
	}

	// Trigger coordinator Turn 1 via real sessionActor so actor is in stateRunning for live approveTool round-trips!
	coordRoute := h.sup.route(coord.ID, false)
	if coordRoute.Error != "" {
		t.Fatalf("route coord: %s", coordRoute.Error)
	}
	{
		pReply := make(chan any, 1)
		coordRoute.Inbox <- Envelope{SessionID: coord.ID, Payload: userPromptMsg{Text: "Coordinate wiring check", Reply: pReply}}
		if pr := (<-pReply).(promptResult); pr.Error != "" {
			t.Fatalf("prompt coord: %s", pr.Error)
		}
	}
	coordLive := <-getTurnCh(coord.ID)
	defer close(coordLive.done)

	// Helper to initialize a real turnBridge the same way turnBridge.run() does.
	initBridge := func(lt *liveTurn) *turnBridge {
		t.Helper()
		cfg := *lt.env.cfg.load()
		w := &turnBridge{env: lt.env, snap: lt.snap, cfg: cfg, ctx: lt.ctx, sessionCWD: lt.snap.cwd}
		sb := tools.NewSandbox(w.sessionCWD)
		w.sandbox = sb
		w.sessionGrants = append([]tools.PermissionRule(nil), lt.snap.sessionGrants...)
		brainDir := lt.env.brainDir(lt.env.actorID)
		w.brainDir = brainDir
		if brainDir != "" {
			_ = os.MkdirAll(brainDir, 0o700)
			sb.AllowExtra(brainDir)
		}
		if effectiveSessionJailed(w.snap.options.Access, w.snap.jailed) {
			sb.Lock()
		}
		if err := w.resolveSkillPolicy(); err != nil {
			t.Fatalf("resolveSkillPolicy(%s): %v", lt.env.actorID, err)
		}
		scratch := w.syncSwarmScratchDir()
		w.tfc = beginTurnTracking(w.sessionCWD, w.snap.turnIndex, brainDir, scratch)
		w.applySandboxSkillPolicy()
		return w
	}

	wantScratchDir := filepath.Join(daemonRoot, "swarms", coord.ID, "scratch")
	coordW := initBridge(coordLive)

	// 2. Verify coordinator gets Shared Swarm Scratch BEFORE any worker is even spawned!
	if coordW.swarmScratchDir != wantScratchDir {
		t.Fatalf("coordinator swarmScratchDir = %q, want %q", coordW.swarmScratchDir, wantScratchDir)
	}
	if info, err := os.Stat(wantScratchDir); err != nil || !info.IsDir() {
		t.Fatalf("coordinator did not create shared swarm scratch dir: err=%v", err)
	}
	coordSys := coordW.buildSystemPrompt(coordW.cfg, coordW.snap.options, coordW.brainDir, coordW.swarmScratchDir)
	if !strings.Contains(coordSys, "### Shared Swarm scratch workspace") {
		t.Fatalf("coordinator system prompt missing Shared Swarm scratch workspace section:\n%s", coordSys)
	}
	if !strings.Contains(coordSys, wantScratchDir) {
		t.Fatalf("coordinator system prompt missing canonical scratch path %q", wantScratchDir)
	}
	if runtime.GOOS == "windows" {
		if slash := filepath.ToSlash(wantScratchDir); !strings.Contains(coordSys, slash) {
			t.Fatalf("coordinator system prompt missing Windows forward-slash scratch path %q", slash)
		}
	}
	if strings.Contains(coordSys, "NEVER use shell or terminal commands") {
		t.Fatalf("brainInstructions still contains self-contradictory shell prohibition:\n%s", coordSys)
	}
	if !strings.Contains(coordSys, "native `read`") {
		t.Fatalf("swarmScratchInstructions missing native read PDF/image guidance:\n%s", coordSys)
	}

	// Verify non-swarm "build" session gets NO Swarm scratch dir or prompt section,
	// AND mid-turn skill refresh into "swarm" dynamically enables it!
	{
		buildRoute := h.sup.route(nonSwarmRec.ID, false)
		pReply := make(chan any, 1)
		buildRoute.Inbox <- Envelope{SessionID: nonSwarmRec.ID, Payload: userPromptMsg{Text: "Plain build check", Reply: pReply}}
		if pr := (<-pReply).(promptResult); pr.Error != "" {
			t.Fatalf("prompt build: %s", pr.Error)
		}
		buildLive := <-getTurnCh(nonSwarmRec.ID)
		defer close(buildLive.done)

		buildW := initBridge(buildLive)
		if buildW.swarmScratchDir != "" {
			t.Fatalf("non-swarm build session should have empty swarmScratchDir, got %q", buildW.swarmScratchDir)
		}
		buildSys := buildW.buildSystemPrompt(buildW.cfg, buildW.snap.options, buildW.brainDir, buildW.swarmScratchDir)
		if strings.Contains(buildSys, "### Shared Swarm scratch workspace") {
			t.Fatal("non-swarm build session must NOT include Shared Swarm scratch workspace section")
		}
		// Simulate mid-turn skill switch to "swarm" followed by refreshFromActor's sync path:
		buildW.snap.skills = map[string]skills.SessionSkill{"swarm": {Active: true, Priority: 1}}
		if err := buildW.resolveSkillPolicy(); err != nil {
			t.Fatal(err)
		}
		refreshedScratch := buildW.syncSwarmScratchDir()
		wantBuildScratch := filepath.Join(daemonRoot, "swarms", nonSwarmRec.ID, "scratch")
		if refreshedScratch != wantBuildScratch {
			t.Fatalf("mid-turn swarm activation scratch = %q, want %q", refreshedScratch, wantBuildScratch)
		}
		if len(buildW.sandbox.ScratchRoots()) == 0 {
			t.Fatal("mid-turn swarm activation did not register AllowScratch on sandbox")
		}
	}

	// 3. Spawn a real Swarm worker (auto jailed mode inherited) and bind its live turnBridge.
	addOut, err := h.swarms.SwarmAction(context.Background(), coord.ID, coordLive.snap.swarmLeaseEpoch, tools.SwarmToolRequest{
		Action: "add", Name: "extractor", Brief: "Extract and share notes in shared scratch",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)
	workerLive := <-getTurnCh(workerConv)
	defer close(workerLive.done)

	workerW := initBridge(workerLive)
	if workerW.swarmScratchDir != wantScratchDir {
		t.Fatalf("worker swarmScratchDir = %q, want %q", workerW.swarmScratchDir, wantScratchDir)
	}
	workerSys := workerW.buildSystemPrompt(workerW.cfg, workerW.snap.options, workerW.brainDir, workerW.swarmScratchDir)
	if !strings.Contains(workerSys, "### Shared Swarm scratch workspace") || !strings.Contains(workerSys, wantScratchDir) {
		t.Fatalf("worker system prompt missing Shared Swarm scratch workspace:\n%s", workerSys)
	}

	// Helper to run tool approval through REAL sessionActor.onWorkerApprovalReq + execute tool!
	runApproved := func(w *turnBridge, tool core.Tool, callID string, args map[string]any) (core.ToolResult, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		ok, reason, canonArgs := w.approveTool(provider.ToolCallBlock{ID: callID, Name: tool.Name(), Arguments: raw})
		if !ok {
			return core.ToolResult{}, fmt.Errorf("approval denied: %s", reason)
		}
		return tool.Execute(context.Background(), canonArgs, nil)
	}

	coordWrite := &tools.WriteTool{CWD: coordW.sessionCWD, Sandbox: coordW.sandbox, Changes: coordW.tfc.tracker, BrainDir: coordW.brainDir}
	coordRead := &tools.ReadTool{CWD: coordW.sessionCWD, Sandbox: coordW.sandbox, Changes: coordW.tfc.tracker, BrainDir: coordW.brainDir}
	coordBash := &tools.BashTool{CWD: coordW.sessionCWD, Sandbox: coordW.sandbox, BrainDir: coordW.brainDir}

	workerWrite := &tools.WriteTool{CWD: workerW.sessionCWD, Sandbox: workerW.sandbox, Changes: workerW.tfc.tracker, BrainDir: workerW.brainDir}
	workerRead := &tools.ReadTool{CWD: workerW.sessionCWD, Sandbox: workerW.sandbox, Changes: workerW.tfc.tracker, BrainDir: workerW.brainDir}
	workerBash := &tools.BashTool{CWD: workerW.sessionCWD, Sandbox: workerW.sandbox, BrainDir: workerW.brainDir}

	// 4. Coordinator writes via WriteTool & BashTool (native + MSYS /c/... on Windows).
	coordFile := filepath.Join(wantScratchDir, "from-coord.txt")
	coordBashFile := filepath.Join(wantScratchDir, "from-coord-bash.txt")
	if res, err := runApproved(coordW, coordWrite, "tc_cw1", map[string]any{"path": coordFile, "content": "hello from coordinator"}); err != nil || res.IsError {
		t.Fatalf("coordinator WriteTool to shared scratch failed: err=%v res=%+v", err, res)
	}
	coordBashTarget := filepath.ToSlash(coordBashFile)
	if runtime.GOOS == "windows" {
		coordBashTarget = toWindowsMSYSForm(coordBashFile, false)
	}
	if res, err := runApproved(coordW, coordBash, "tc_cb1", map[string]any{
		"command": fmt.Sprintf("printf 'coord-bash-ok' > %q && cat %q", coordBashTarget, coordBashTarget),
		"summary": "Coordinator writes shared scratch via bash",
	}); err != nil || res.IsError {
		t.Fatalf("coordinator BashTool to shared scratch (%q) failed: err=%v res=%+v", coordBashTarget, err, res)
	}

	// 5. Worker reads coordinator files via ReadTool & BashTool (using MSYS /c/... on Windows),
	//    then writes its own files via WriteTool & BashTool!
	workerReadPath := coordFile
	if runtime.GOOS == "windows" {
		workerReadPath = toWindowsMSYSForm(coordFile, false)
	}
	if res, err := runApproved(workerW, workerRead, "tc_wr1", map[string]any{"path": workerReadPath}); err != nil || res.IsError {
		t.Fatalf("worker ReadTool on coordinator scratch file (%q) failed: err=%v res=%+v", workerReadPath, err, res)
	}
	workerFile := filepath.Join(wantScratchDir, "from-worker.txt")
	workerBashFile := filepath.Join(wantScratchDir, "from-worker-bash.txt")
	workerWritePath := workerFile
	workerBashTarget := filepath.ToSlash(workerBashFile)
	if runtime.GOOS == "windows" {
		workerWritePath = toWindowsMSYSForm(workerFile, false)
		workerBashTarget = toWindowsMSYSForm(workerBashFile, false)
	}
	if res, err := runApproved(workerW, workerWrite, "tc_ww1", map[string]any{"path": workerWritePath, "content": "hello from worker"}); err != nil || res.IsError {
		t.Fatalf("worker WriteTool to shared scratch (%q) failed: err=%v res=%+v", workerWritePath, err, res)
	}
	if res, err := runApproved(workerW, workerBash, "tc_wb1", map[string]any{
		"command": fmt.Sprintf("printf 'worker-bash-ok' > %q && cat %q", workerBashTarget, coordBashTarget),
		"summary": "Worker writes and reads shared scratch via bash",
	}); err != nil || res.IsError {
		t.Fatalf("worker BashTool on shared scratch failed: err=%v res=%+v", err, res)
	}

	// 6. Coordinator reads worker files back via ReadTool AND checkExploreSubTool!
	if res, err := runApproved(coordW, coordRead, "tc_cr1", map[string]any{"path": workerFile}); err != nil || res.IsError {
		t.Fatalf("coordinator ReadTool on worker scratch file failed: err=%v res=%+v", err, res)
	}
	exploreReadArgs, _ := json.Marshal(map[string]any{"path": workerBashFile})
	if ok, reason := coordW.checkExploreSubTool("read", exploreReadArgs); !ok {
		t.Fatalf("coordinator checkExploreSubTool denied reading shared scratch: %s", reason)
	}

	// 7. ZERO change balloons & complete turn_changes filtering for shared scratch!
	if b := finishTurnTracking(coordW.tfc, -1); b != nil {
		t.Fatalf("coordinator scratch writes leaked into change balloon: %+v", b)
	}
	if b := finishTurnTracking(workerW.tfc, -1); b != nil {
		t.Fatalf("worker scratch writes leaked into change balloon: %+v", b)
	}
	wsFile := filepath.Join(workDir, "real-app.ts")
	tracked := []filetrack.TrackedFile{
		{Path: coordFile},
		{Path: filepath.Join(coordW.brainDir, "notes.md")},
		{Path: wsFile},
	}
	filtered := dropBrainTracked(tracked, coordW.brainDir, wantScratchDir)
	if len(filtered) != 1 || filtered[0].Path != wsFile {
		t.Fatalf("dropBrainTracked did not filter shared scratch cleanly: %+v", filtered)
	}
	balloons := []filetrack.TurnChanges{
		{TurnIndex: 1, Files: []filetrack.ChangedFile{{Path: workerFile, Rel: "from-worker.txt", Status: "added"}}},
		{TurnIndex: 2, Files: []filetrack.ChangedFile{{Path: coordFile, Rel: "from-coord.txt", Status: "added"}, {Path: wsFile, Rel: "real-app.ts", Status: "added"}}},
	}
	stripped := stripBrainBalloonFiles(balloons, coordW.brainDir, wantScratchDir)
	if len(stripped) != 1 || len(stripped[0].Files) != 1 || stripped[0].Files[0].Path != wsFile {
		t.Fatalf("stripBrainBalloonFiles did not strip shared scratch files cleanly: %+v", stripped)
	}

	// 8. Negative security: BOTH coordinator & worker MUST still be blocked on protected daemon paths
	//    (slots/slot-a/config.json and sibling swarms/<other>/scratch/secret.txt) in native & MSYS forms:
	//    - writes are HARD-DENIED immediately via sessionActor approveTool ("Protected daemon path")
	//    - reads are never auto-approved (VerdictAsk with CanAllowSession=false, CanAllowAlways=false),
	//      refused by checkExploreSubTool, and refused by Sandbox.CheckReadPath!
	forbiddenPaths := []string{slotCfgPath, siblingSecret}
	if runtime.GOOS == "windows" {
		forbiddenPaths = append(forbiddenPaths, toWindowsMSYSForm(slotCfgPath, false), toWindowsMSYSForm(siblingSecret, false))
	}
	for _, role := range []struct {
		name string
		w    *turnBridge
	}{{"coordinator", coordW}, {"worker", workerW}} {
		for idx, badPath := range forbiddenPaths {
			rawW, _ := json.Marshal(map[string]any{"path": badPath, "content": "pwn"})
			okW, reasonW, _ := role.w.approveTool(provider.ToolCallBlock{ID: fmt.Sprintf("deny_w_%s_%d", role.name, idx), Name: "write", Arguments: rawW})
			if okW {
				t.Fatalf("%s MUST be hard-denied writing protected daemon path %q", role.name, badPath)
			}
			if !strings.Contains(strings.ToLower(reasonW), "protected daemon path") {
				t.Fatalf("%s expected 'Protected daemon path' deny reason for write %q, got %q", role.name, badPath, reasonW)
			}

			rawR, _ := json.Marshal(map[string]any{"path": badPath})
			evR := tools.EvaluateToolCallWithRoots("read", rawR, "auto", role.w.sessionCWD, role.w.brainDir, false, nil, nil, role.w.sandbox.ScratchRoots())
			if evR.Verdict == tools.VerdictAllow || evR.Meta.CanAllowSession || evR.Meta.CanAllowAlways {
				t.Fatalf("%s read of protected daemon path %q must NOT auto-allow or offer saved rules: %+v", role.name, badPath, evR)
			}
			if okEx, _ := role.w.checkExploreSubTool("read", rawR); okEx {
				t.Fatalf("%s checkExploreSubTool MUST reject reading protected daemon path %q", role.name, badPath)
			}
			if err := role.w.sandbox.CheckReadPath(badPath); err == nil {
				t.Fatalf("%s Sandbox.CheckReadPath MUST reject protected daemon path %q", role.name, badPath)
			}
		}
	}
}

// ============================================================================
// Case 23: Long-running worker lease renewal (> 3x swarmLeaseTTL) — zero expiry,
//          zero fencing, zero disk spam, clean [done] + park
// ============================================================================

func TestSwarmLeaseProgressRenewalAndLongRunningWorkerNoExpiry(t *testing.T) {
	prevTTL := swarmLeaseTTL
	prevProgressInterval := swarmLeaseProgressInterval
	prevStallTick := swarmStallTickInterval
	t.Cleanup(func() {
		swarmLeaseTTL = prevTTL
		swarmLeaseProgressInterval = prevProgressInterval
		swarmStallTickInterval = prevStallTick
	})
	swarmLeaseTTL = 180 * time.Millisecond
	swarmLeaseProgressInterval = 25 * time.Millisecond
	swarmStallTickInterval = 45 * time.Millisecond

	t.Run("progress_heartbeats_renew_lease_past_3x_ttl_zero_disk_spam", func(t *testing.T) {
		workDir := t.TempDir()
		releaseWorker := make(chan struct{})
		workerStarted := make(chan workerSnapshot, 1)
		workerDonePosted := make(chan int, 1)
		workerErrCh := make(chan error, 1)
		var heartbeatsSent atomic.Int32
		var h *swarmTestHarness

		h = newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "builder" {
				workerStarted <- snap
				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()
			loop:
				for {
					select {
					case <-ticker.C:
						select {
						case env.inbox <- Envelope{Payload: workerHeartbeatMsg{gen: snap.gen}, Epoch: snap.epoch}:
							heartbeatsSent.Add(1)
						case <-env.done:
							break loop
						}
					case <-releaseWorker:
						break loop
					case <-ctx.Done():
						finishWorkerMsg(env, snap, "", "")
						return
					}
				}
				// After > 3x swarmLeaseTTL, post [done] and call swarm_wait using the ORIGINAL LeaseEpoch!
				out, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "@coordinator [done] Completed long build cleanly after >3x lease TTL",
				})
				if err != nil {
					workerErrCh <- fmt.Errorf("post_message fenced after long run: %w", err)
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				if _, err := h.swarms.SwarmWait(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmWaitRequest{
					Since:        1,
					MentionsOnly: true,
				}); err != nil {
					workerErrCh <- fmt.Errorf("swarm_wait fenced after long run: %w", err)
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				if nudge, ok := h.swarms.OnTurnNaturalStop(ctx, snap.swarmID, env.actorID, snap.swarmLeaseEpoch); !ok || nudge != "" {
					workerErrCh <- fmt.Errorf("OnTurnNaturalStop failed: ok=%v nudge=%q", ok, nudge)
					finishWorkerMsg(env, snap, "stop hook error", "error")
					return
				}
				workerDonePosted <- out.Details["seq"].(int)
				finishWorkerMsg(env, snap, "", "")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("sess_coord_lease_renew")
		ctx := context.Background()
		addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
			Action: "add", Name: "builder", Brief: "Build MighT for > 3x TTL",
		})
		if err != nil {
			t.Fatalf("add builder: %v", err)
		}
		builderConv := addOut.Details["conversation_id"].(string)
		var snap1 workerSnapshot
		select {
		case snap1 = <-workerStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("builder turn did not start")
		}
		if snap1.swarmLeaseEpoch != 1 {
			t.Fatalf("expected initial swarmLeaseEpoch=1, got %d", snap1.swarmLeaseEpoch)
		}

		// Barrier: drain startup OnMemberTurnStarted on swarmActor FIFO before snapshotting state.json!
		_ = h.swarms.GetSwarm(coord.ID, 50)
		stPath := swarmStatePath(h.swarms.rootDir(), coord.ID)
		stBefore, err := loadSwarmDiskState(stPath)
		if err != nil {
			t.Fatalf("load initial state.json: %v", err)
		}
		diskUpdatedBefore := stBefore.UpdatedAt
		initialLeaseUntil := stBefore.Members["builder"].LeaseUntil

		// Wait > 3.5x swarmLeaseTTL while repeatedly triggering RunStallCheck alongside the live stall ticker!
		runUntil := time.Now().Add(3*swarmLeaseTTL + 120*time.Millisecond)
		for time.Now().Before(runUntil) {
			h.swarms.RunStallCheck(coord.ID, time.Now())
			time.Sleep(45 * time.Millisecond)
		}

		if heartbeatsSent.Load() < 5 {
			t.Fatalf("expected multiple worker progress heartbeats, got %d", heartbeatsSent.Load())
		}

		// Verify LeaseEpoch stayed 1, RunState stayed working, StallBanner stayed nil,
		// and state.json was NOT rewritten on progress heartbeats!
		snapMid := h.swarms.GetSwarm(coord.ID, 50)
		if snapMid.StallBanner != nil {
			t.Fatalf("long-running active worker triggered false stall banner: %+v", snapMid.StallBanner)
		}
		var midBuilder *SwarmMember
		for i := range snapMid.Members {
			if snapMid.Members[i].Name == "builder" {
				midBuilder = &snapMid.Members[i]
			}
		}
		if midBuilder == nil || midBuilder.RunState != swarmRunWorking {
			t.Fatalf("expected builder still working after >3x TTL, got %+v", midBuilder)
		}
		stMid, err := loadSwarmDiskState(stPath)
		if err != nil {
			t.Fatalf("load mid state.json: %v", err)
		}
		if stMid.Members["builder"].LeaseEpoch != 1 {
			t.Fatalf("healthy long-running worker LeaseEpoch drifted from 1 to %d", stMid.Members["builder"].LeaseEpoch)
		}
		if stMid.UpdatedAt != diskUpdatedBefore {
			t.Fatalf("progress heartbeats should NOT spam state.json writes on disk: UpdatedAt %d -> %d", diskUpdatedBefore, stMid.UpdatedAt)
		}

		// Flush current actor RAM state to state.json via an unrelated title update
		// and verify builder's in-RAM LeaseUntil genuinely advanced past its initial TTL!
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
			Action: "title", Title: "Long Build Running",
		}); err != nil {
			t.Fatalf("set title to flush snapshot: %v", err)
		}
		stFlushed, err := loadSwarmDiskState(stPath)
		if err != nil {
			t.Fatalf("load flushed state.json: %v", err)
		}
		if stFlushed.Members["builder"].LeaseUntil <= initialLeaseUntil+300 {
			t.Fatalf("expected progress heartbeats to advance in-RAM LeaseUntil well past initial %d, got %d",
				initialLeaseUntil, stFlushed.Members["builder"].LeaseUntil)
		}

		// Release builder -> must post [done] + swarm_wait with original LeaseEpoch=1 and park cleanly!
		close(releaseWorker)
		select {
		case werr := <-workerErrCh:
			t.Fatal(werr)
		case doneSeq := <-workerDonePosted:
			if doneSeq <= 0 {
				t.Fatalf("unexpected done seq %d", doneSeq)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for builder [done] post")
		}

		h.waitFor(3*time.Second, "builder parks cleanly in waiting after [done]", func() bool {
			s := h.swarms.GetSwarm(coord.ID, 50)
			for _, m := range s.Members {
				if m.Name == "builder" && m.RunState == swarmRunWaiting && m.LastPostSeq >= 2 {
					return true
				}
			}
			return false
		})
		stAfter, err := loadSwarmDiskState(stPath)
		if err != nil {
			t.Fatalf("load final state.json: %v", err)
		}
		if stAfter.Members["builder"].LeaseEpoch != 1 {
			t.Fatalf("expected builder LeaseEpoch to remain 1 across entire >3x TTL run, got %d", stAfter.Members["builder"].LeaseEpoch)
		}
		h.waitFor(2*time.Second, "builder sessionActor returns to idle", func() bool {
			return !h.swarms.IsSessionTurnRunning(builderConv)
		})
	})

	t.Run("silent_live_session_not_expired_by_stall_check", func(t *testing.T) {
		workDir := t.TempDir()
		releaseSilent := make(chan struct{})
		silentStarted := make(chan workerSnapshot, 1)
		silentPostErr := make(chan error, 1)
		var h *swarmTestHarness

		h = newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "silent-tool" {
				silentStarted <- snap
				// Emit ZERO heartbeats (simulating a long silent foreground tool/LLM call).
				select {
				case <-releaseSilent:
				case <-ctx.Done():
					finishWorkerMsg(env, snap, "", "")
					return
				}
				_, err := h.swarms.PostBoardMessage(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmPostRequest{
					Text: "@coordinator [done] Silent long command succeeded",
				})
				silentPostErr <- err
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("sess_coord_silent_live")
		ctx := context.Background()
		_, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
			Action: "add", Name: "silent-tool", Brief: "Run long npm install",
		})
		if err != nil {
			t.Fatalf("add silent-tool: %v", err)
		}
		select {
		case <-silentStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("silent-tool did not start")
		}

		// Jump well past 3x TTL and run stall check: live sessionActor MUST prevent expiry!
		time.Sleep(2*swarmLeaseTTL + 60*time.Millisecond)
		h.swarms.RunStallCheck(coord.ID, time.Now().Add(swarmLeaseTTL))

		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "silent-tool" && m.RunState != swarmRunWorking {
				t.Fatalf("live silent worker should stay working, got %q", m.RunState)
			}
		}
		close(releaseSilent)
		select {
		case perr := <-silentPostErr:
			if perr != nil {
				t.Fatalf("silent live worker should NOT be fenced after >3x TTL: %v", perr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for silent-tool post")
		}
	})
}

// ============================================================================
// Case 24: Genuinely orphaned/crashed worker IS recovered after swarmLeaseTTL
// ============================================================================

func TestSwarmOrphanedTurnLeaseRecoveredAfterTTL(t *testing.T) {
	prevTTL := swarmLeaseTTL
	prevStallTick := swarmStallTickInterval
	t.Cleanup(func() {
		swarmLeaseTTL = prevTTL
		swarmStallTickInterval = prevStallTick
	})
	swarmLeaseTTL = 120 * time.Millisecond
	swarmStallTickInterval = 10 * time.Second // manual deterministic RunStallCheck

	workDir := t.TempDir()
	var wakeMu sync.Mutex
	var recoveredPrompts []string
	var turnCount atomic.Int32

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "crasher" {
			n := turnCount.Add(1)
			if n >= 2 {
				wakeMu.Lock()
				recoveredPrompts = append(recoveredPrompts, snap.prompt)
				wakeMu.Unlock()
			}
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_orphan_recover")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "crasher", Brief: "Initial task",
	})
	if err != nil {
		t.Fatalf("add crasher: %v", err)
	}
	crasherConv := addOut.Details["conversation_id"].(string)

	// Wait until crasher's initial turn completes so its sessionActor is genuinely idle.
	h.waitFor(3*time.Second, "crasher idle after turn 1", func() bool {
		if h.swarms.IsSessionTurnRunning(crasherConv) {
			return false
		}
		s := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range s.Members {
			if m.Name == "crasher" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	// Simulate an orphaned turn whose OnMemberTurnFinished was lost:
	// swarmActor believes crasher is working on LeaseEpoch=5, while sessionActor is idle!
	h.swarms.OnMemberTurnStarted(coord.ID, crasherConv, 5)
	h.waitFor(2*time.Second, "crasher marked working at epoch 5", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range s.Members {
			if m.Name == "crasher" && m.RunState == swarmRunWorking {
				return true
			}
		}
		return false
	})

	// Post a mention for @crasher while it is stuck working (queued in PendingWakes).
	postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@crasher recover and resume after crash",
	})
	if err != nil {
		t.Fatalf("post mention: %v", err)
	}
	recoverSeq := postOut.Details["seq"].(int)

	// Before TTL expires, RunStallCheck must NOT recover it yet.
	h.swarms.RunStallCheck(coord.ID, time.Now())
	if turnCount.Load() != 1 {
		t.Fatalf("orphaned lease should not expire before swarmLeaseTTL; turns=%d", turnCount.Load())
	}

	// After swarmLeaseTTL, sessionActor is idle (IsSessionTurnRunning == false), so
	// RunStallCheck MUST expire the lease, fence epoch 5, AND flush the pending wake!
	h.swarms.RunStallCheck(coord.ID, time.Now().Add(swarmLeaseTTL+50*time.Millisecond))

	// Old orphaned executor with LeaseEpoch=5 MUST be fenced out!
	if _, err := h.swarms.PostBoardMessage(ctx, crasherConv, 5, tools.SwarmPostRequest{
		Text: "stale post from crashed turn",
	}); err == nil || !strings.Contains(err.Error(), "stale lease") {
		t.Fatalf("expected stale lease fencing error for orphaned epoch 5, got: %v", err)
	}

	// Pending wake MUST flush and start a fresh recovery turn on crasher!
	h.waitFor(3*time.Second, "crasher recovered and received pending wake", func() bool {
		wakeMu.Lock()
		defer wakeMu.Unlock()
		return len(recoveredPrompts) >= 1
	})
	wakeMu.Lock()
	gotPrompt := recoveredPrompts[0]
	wakeMu.Unlock()
	wantNeedle := fmt.Sprintf("[swarm] new board message #%d", recoverSeq)
	if !strings.Contains(gotPrompt, wantNeedle) {
		t.Fatalf("recovered turn prompt missing %q:\n%s", wantNeedle, gotPrompt)
	}

	// Once recovered turn finishes, crasher returns cleanly to waiting.
	h.waitFor(3*time.Second, "crasher returns to waiting after recovery turn", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range s.Members {
			if m.Name == "crasher" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
}

// ============================================================================
// Case 25: Busy sessionActor receiving deferred wake -> ZERO LeaseEpoch /
//          state.json spin-storm, RunState stays working, flushes on finish
// ============================================================================

func TestSwarmBusySessionDeferredWakeNoSpinStorm(t *testing.T) {
	prevBusyBackoff := swarmWakeBusyBackoff
	prevTTL := swarmLeaseTTL
	t.Cleanup(func() {
		swarmWakeBusyBackoff = prevBusyBackoff
		swarmLeaseTTL = prevTTL
	})
	// Small safety backoff so even multiple safety ticks fire during the test window,
	// proving that safety re-checks ALSO perform zero LeaseEpoch/state.json spin!
	swarmWakeBusyBackoff = 120 * time.Millisecond
	swarmLeaseTTL = 5 * time.Second

	workDir := t.TempDir()
	turn1Entered := make(chan workerSnapshot, 1)
	releaseTurn1 := make(chan struct{})
	turn2Prompt := make(chan string, 1)
	var turns atomic.Int32
	var h *swarmTestHarness

	h = newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "artisan" {
			n := turns.Add(1)
			if n == 1 {
				turn1Entered <- snap
				select {
				case <-releaseTurn1:
				case <-ctx.Done():
					finishWorkerMsg(env, snap, "", "")
					return
				}
				finishWorkerMsg(env, snap, "", "")
				return
			}
			turn2Prompt <- snap.prompt
			finishWorkerMsg(env, snap, "", "")
			return
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_busy_defer")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "artisan", Brief: "Build figure art",
	})
	if err != nil {
		t.Fatalf("add artisan: %v", err)
	}
	artisanConv := addOut.Details["conversation_id"].(string)
	var snap1 workerSnapshot
	select {
	case snap1 = <-turn1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("artisan turn 1 did not start")
	}

	// Simulate the exact race/condition where swarmActor flips to waiting (via onTryPark)
	// while sessionActor is STILL actively running turn 1, AND a board mention arrives.
	if nudge, ok := h.swarms.OnTurnNaturalStop(ctx, coord.ID, artisanConv, snap1.swarmLeaseEpoch); !ok || nudge != "" {
		t.Fatalf("expected clean park approval, got ok=%v nudge=%q", ok, nudge)
	}

	rosterUpdates := func() int {
		h.evMu.Lock()
		defer h.evMu.Unlock()
		cnt := 0
		for _, ev := range h.events {
			if ev["type"] == "swarm_roster_update" {
				cnt++
			}
		}
		return cnt
	}

	postOut, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@artisan follow-up design note while busy",
	})
	if err != nil {
		t.Fatalf("post mention: %v", err)
	}
	mentionSeq := postOut.Details["seq"].(int)

	// Wait past parkingGuardTTL (300ms) + several swarmWakeBusyBackoff cycles (120ms each).
	// Also inject a direct deliverSwarmWakeWithPrev against the busy sessionActor!
	time.Sleep(350 * time.Millisecond)
	beforeRoster := rosterUpdates()
	stPath := swarmStatePath(h.swarms.rootDir(), coord.ID)
	stMid1, err := loadSwarmDiskState(stPath)
	if err != nil {
		t.Fatalf("load state.json: %v", err)
	}
	if stMid1.Members["artisan"].RunState != swarmRunWorking {
		t.Fatalf("expected artisan RunState restored to working while sessionActor is busy, got %q", stMid1.Members["artisan"].RunState)
	}
	if stMid1.Members["artisan"].LeaseEpoch != 1 {
		t.Fatalf("expected LeaseEpoch bounded at 1 (no spin bump), got %d", stMid1.Members["artisan"].LeaseEpoch)
	}

	// Directly exercise the deliverSwarmWake -> sessionActor busy rejection -> onWakeDeferred(SessionBusy=true) path!
	h.swarms.deliverSwarmWakeWithPrev(coord.ID, artisanConv, swarmWakeOutboxEntry{
		ID:         fmt.Sprintf("sw_artisan_%d", mentionSeq),
		Member:     "artisan",
		TriggerSeq: mentionSeq,
		Kind:       "board",
	}, 1, 1, "claude-sonnet-4-6", "busy retry probe")

	// Let 4 more safety-timer cycles elapse while turn 1 stays busy.
	time.Sleep(550 * time.Millisecond)

	deltaRoster := rosterUpdates() - beforeRoster
	if deltaRoster > 2 {
		t.Fatalf("busy wake spin-storm detected! got %d extra swarm_roster_update frames in 550ms (expected <= 2)", deltaRoster)
	}
	stMid2, err := loadSwarmDiskState(stPath)
	if err != nil {
		t.Fatalf("load state.json after busy window: %v", err)
	}
	if stMid2.Members["artisan"].LeaseEpoch > 2 {
		t.Fatalf("LeaseEpoch spin-storm detected! got %d (expected <= 2)", stMid2.Members["artisan"].LeaseEpoch)
	}
	if stMid2.Members["artisan"].RunState != swarmRunWorking {
		t.Fatalf("busy artisan must stay RunState=working, got %q", stMid2.Members["artisan"].RunState)
	}
	if stMid2.UpdatedAt != stMid1.UpdatedAt {
		t.Fatalf("state.json was rewritten during busy backoff ticks! UpdatedAt %d -> %d", stMid1.UpdatedAt, stMid2.UpdatedAt)
	}
	for _, w := range stMid2.PendingWakes {
		if w.Member == "artisan" && w.Attempts > 2 {
			t.Fatalf("pending wake Attempts spun while sessionActor was busy: got %d (expected <= 2)", w.Attempts)
		}
	}

	// Turn 1 (still running with original LeaseEpoch=1) MUST NOT be fenced out of post_message!
	if _, err := h.swarms.PostBoardMessage(ctx, artisanConv, snap1.swarmLeaseEpoch, tools.SwarmPostRequest{
		Text: "@coordinator [done] Finished figure art without being fenced",
	}); err != nil {
		t.Fatalf("busy worker was wrongly fenced out of post_message: %v", err)
	}

	// Now finish turn 1 -> pending wake MUST flush cleanly into turn 2!
	close(releaseTurn1)
	select {
	case p := <-turn2Prompt:
		wantNeedle := fmt.Sprintf("[swarm] new board message #%d", mentionSeq)
		if !strings.Contains(p, wantNeedle) {
			t.Fatalf("turn 2 wake prompt missing %q:\n%s", wantNeedle, p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending wake to flush into turn 2 after turn 1 finished")
	}

	h.waitFor(3*time.Second, "artisan finishes turn 2 and returns to waiting", func() bool {
		s := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range s.Members {
			if m.Name == "artisan" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
}

// ============================================================================
// Case 26: Mid-turn @mention injection for working coordinator, @all, @#channel,
//          plus partial consumption preserving newer unconsumed mentions
// ============================================================================

func TestSwarmMidTurnMentionCoordinatorAndChannelAndAll(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	coordInTurn := make(chan struct{})
	coordDoRefresh := make(chan struct{})
	coordRefreshed := make(chan []provider.Message, 1)
	coordFinish := make(chan struct{})
	var coordTurns atomic.Int32

	devInTurn := make(chan struct{})
	devDoRefresh1 := make(chan struct{})
	devRefreshed1 := make(chan []provider.Message, 1)
	devFinishTurn1 := make(chan struct{})
	devTurn2Prompt := make(chan string, 1)
	var devTurns atomic.Int32

	var h *swarmTestHarness
	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if env.actorID == "sess_coord_midturn_all" {
			n := coordTurns.Add(1)
			if n > 1 {
				finishWorkerMsg(env, snap, "", "")
				return
			}
			sendMsg := func(m provider.Message) {
				m.ID = provider.NewMessageID()
				m.TurnIndex = snap.turnIndex
				env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)}}
			}
			sendMsg(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: snap.prompt}}})
			r0 := make(chan any, 1)
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
			<-r0
			close(coordInTurn)
			<-coordDoRefresh
			r1 := make(chan any, 1)
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r1}}
			res1 := (<-r1).(workerRefreshResult)
			coordRefreshed <- res1.context
			<-coordFinish
			sendMsg(provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "Coordinator done."}}})
			finishWorkerMsg(env, snap, "", "")
			return
		}

		if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "api-dev" {
			n := devTurns.Add(1)
			if n == 1 {
				sendMsg := func(m provider.Message) {
					m.ID = provider.NewMessageID()
					m.TurnIndex = snap.turnIndex
					env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)}}
				}
				sendMsg(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: snap.prompt}}, Meta: snap.promptMeta})
				r0 := make(chan any, 1)
				env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
				<-r0
				close(devInTurn)
				<-devDoRefresh1
				r1 := make(chan any, 1)
				env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r1}}
				res1 := (<-r1).(workerRefreshResult)
				devRefreshed1 <- res1.context
				<-devFinishTurn1
				sendMsg(provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "Turn 1 done."}}})
				finishWorkerMsg(env, snap, "", "")
				return
			}
			devTurn2Prompt <- snap.prompt
			finishWorkerMsg(env, snap, "", "")
			return
		}

		finishWorkerMsg(env, snap, "", "")
	}

	h = newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_midturn_all")
	ctx := context.Background()

	// Start a live running turn on coordinator via userPromptMsg.
	rCoord := h.sup.route(coord.ID, false)
	if rCoord.Error != "" {
		t.Fatalf("route coordinator: %s", rCoord.Error)
	}
	pReply := make(chan any, 1)
	rCoord.Inbox <- Envelope{SessionID: coord.ID, Payload: userPromptMsg{Text: "Kick off swarm", Reply: pReply}}
	if res := (<-pReply).(promptResult); !res.Accepted {
		t.Fatalf("coordinator prompt rejected: %+v", res)
	}
	select {
	case <-coordInTurn:
	case <-time.After(3 * time.Second):
		t.Fatal("coordinator did not enter Turn 1")
	}

	// Coordinator creates #backend and spawns api-dev (subscribed to #backend) and scout.
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "channel", Op: "create", Channel: "backend", Topic: "API",
	}); err != nil {
		t.Fatalf("create #backend: %v", err)
	}
	devAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "api-dev", Brief: "Build API", Channels: []string{"backend"},
	})
	if err != nil {
		t.Fatalf("add api-dev: %v", err)
	}
	devConv := devAdd.Details["conversation_id"].(string)

	scoutAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "scout", Brief: "Scout codebase",
	})
	if err != nil {
		t.Fatalf("add scout: %v", err)
	}
	scoutConv := scoutAdd.Details["conversation_id"].(string)

	select {
	case <-devInTurn:
	case <-time.After(3 * time.Second):
		t.Fatal("api-dev did not enter Turn 1")
	}

	// 1) scout posts @coordinator while coordinator is actively working!
	coordPingOut, err := h.swarms.PostBoardMessage(ctx, scoutConv, 0, tools.SwarmPostRequest{
		Text: "@coordinator [done] Scout finished PDF extraction cleanly",
	})
	if err != nil {
		t.Fatalf("scout post @coordinator: %v", err)
	}
	coordPingSeq := coordPingOut.Details["seq"].(int)

	// 2) scout posts @#backend AND @all while api-dev is actively working!
	chPingOut, err := h.swarms.PostBoardMessage(ctx, scoutConv, 0, tools.SwarmPostRequest{
		Channel: "backend",
		Text:    "@#backend OpenAPI contract is ready in CONTRACT.md",
	})
	if err != nil {
		t.Fatalf("scout post @#backend: %v", err)
	}
	chPingSeq := chPingOut.Details["seq"].(int)

	allPingOut, err := h.swarms.PostBoardMessage(ctx, scoutConv, 0, tools.SwarmPostRequest{
		Text: "@all Freeze schema edits before integration test",
	})
	if err != nil {
		t.Fatalf("scout post @all: %v", err)
	}
	allPingSeq := allPingOut.Details["seq"].(int)

	// Wait until coordinator has 3 deferred notices (@coordinator, @#backend, @all — coordinator has wildcard channel role).
	h.waitFor(3*time.Second, "coordinator buffers mid-turn notices", func() bool {
		ch := make(chan struct{})
		var cnt int
		rCoord.Inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
			cnt = len(act.deferredNotices)
			close(ch)
		}}}
		<-ch
		return cnt == 3
	})

	// Wait until api-dev buffers BOTH @#backend and @all notices!
	rDev := h.sup.route(devConv, false)
	h.waitFor(3*time.Second, "api-dev buffers @#backend and @all mid-turn notices", func() bool {
		ch := make(chan struct{})
		var cnt int
		rDev.Inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
			cnt = len(act.deferredNotices)
			close(ch)
		}}}
		<-ch
		return cnt == 2
	})

	// Trigger coordinator refresh -> must receive all 3 in chronological seq order, then finish with ZERO duplicate wake!
	close(coordDoRefresh)
	coordCtx := <-coordRefreshed
	if len(coordCtx) != 3 {
		t.Fatalf("coordinator expected 3 mid-turn notices, got %d", len(coordCtx))
	}
	if coordCtx[0].Meta["swarm_seq"] != fmt.Sprintf("%d", coordPingSeq) ||
		coordCtx[1].Meta["swarm_seq"] != fmt.Sprintf("%d", chPingSeq) ||
		coordCtx[2].Meta["swarm_seq"] != fmt.Sprintf("%d", allPingSeq) {
		t.Fatalf("coordinator mid-turn notices out of seq order: %+v, %+v, %+v", coordCtx[0].Meta, coordCtx[1].Meta, coordCtx[2].Meta)
	}
	close(coordFinish)
	h.waitFor(3*time.Second, "coordinator finishes Turn 1 to waiting", func() bool {
		if h.swarms.IsSessionTurnRunning(coord.ID) {
			return false
		}
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == swarmRoleCoordinator && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
	time.Sleep(150 * time.Millisecond)
	if coordTurns.Load() != 1 {
		t.Fatalf("coordinator received duplicate wake after absorbing mid-turn mentions: turns=%d", coordTurns.Load())
	}

	// Trigger api-dev refresh -> must receive @#backend then @all in order!
	close(devDoRefresh1)
	devCtx := <-devRefreshed1
	if len(devCtx) != 2 {
		t.Fatalf("api-dev expected 2 mid-turn notices (@#backend + @all), got %d", len(devCtx))
	}
	if devCtx[0].Meta["swarm_seq"] != fmt.Sprintf("%d", chPingSeq) || devCtx[1].Meta["swarm_seq"] != fmt.Sprintf("%d", allPingSeq) {
		t.Fatalf("api-dev mid-turn notices out of seq order: %+v, %+v", devCtx[0].Meta, devCtx[1].Meta)
	}
	if !strings.Contains(devCtx[0].Content[0].(provider.TextBlock).Text, "(#backend)") {
		t.Fatalf("expected #backend channel label in notice: %s", devCtx[0].Content[0].(provider.TextBlock).Text)
	}

	// Partial consumption test: AFTER devDoRefresh1 absorbed chPingSeq & allPingSeq,
	// post a NEWER mention #lateSeq that api-dev does NOT refresh before exiting Turn 1!
	lateOut, err := h.swarms.PostBoardMessage(ctx, scoutConv, 0, tools.SwarmPostRequest{
		Text: "@api-dev late post after last refresh must still wake Turn 2",
	})
	if err != nil {
		t.Fatalf("post late mention: %v", err)
	}
	lateSeq := lateOut.Details["seq"].(int)

	// Finish api-dev Turn 1 without another refresh -> Turn 2 MUST wake for lateSeq!
	close(devFinishTurn1)
	select {
	case p := <-devTurn2Prompt:
		want := fmt.Sprintf("[swarm] new board message #%d", lateSeq)
		if !strings.Contains(p, want) {
			t.Fatalf("expected Turn 2 fallback wake for newer unconsumed #%d, got:\n%s", lateSeq, p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("newer unconsumed mention after earlier mid-turn ack was lost!")
	}
}

// ============================================================================
// Case 27: kind:"brief" prose @mentions NEVER wake or block third-party workers
// ============================================================================

func TestSwarmBriefProseMentionsDoNotWakeThirdParties(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	backendInTurn := make(chan struct{})
	backendCheckRefresh := make(chan struct{})
	backendRefreshed := make(chan []provider.Message, 1)
	backendParkRes := make(chan string, 1)
	var frontendTurns atomic.Int32
	var backendTurns atomic.Int32

	var h *swarmTestHarness
	workerFn := func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		switch snap.agentName {
		case "frontend-core":
			frontendTurns.Add(1)
			finishWorkerMsg(env, snap, "", "")
			return
		case "backend-dev":
			n := backendTurns.Add(1)
			if n > 1 {
				finishWorkerMsg(env, snap, "", "")
				return
			}
			sendMsg := func(m provider.Message) {
				m.ID = provider.NewMessageID()
				m.TurnIndex = snap.turnIndex
				env.inbox <- Envelope{Epoch: snap.epoch, Payload: walAppendMsg{gen: snap.gen, ev: walMsgEvent(m)}}
			}
			sendMsg(provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: snap.prompt}}, Meta: snap.promptMeta})
			r0 := make(chan any, 1)
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r0}}
			<-r0
			close(backendInTurn)
			<-backendCheckRefresh
			r1 := make(chan any, 1)
			env.inbox <- Envelope{Epoch: snap.epoch, Payload: workerRefreshMsg{gen: snap.gen, allowSteer: true, Reply: r1}}
			res1 := (<-r1).(workerRefreshResult)
			backendRefreshed <- res1.context

			// Call swarm_wait + Stop hook using original brief cursor: verifier's brief MUST NOT block parking!
			nudge, ok := h.swarms.OnTurnNaturalStop(ctx, snap.swarmID, env.actorID, snap.swarmLeaseEpoch)
			if !ok {
				backendParkRes <- "blocked:" + nudge
			} else {
				backendParkRes <- "ok"
			}
			finishWorkerMsg(env, snap, "", "")
			return
		}
		finishWorkerMsg(env, snap, "", "")
	}

	h = newSwarmTestHarness(t, workDir, workerFn)
	coord := h.createCoordinator("sess_coord_brief_prose")
	ctx := context.Background()

	// Add frontend-core (parks waiting) and backend-dev (stays working).
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "frontend-core", Brief: "Build core UI",
	}); err != nil {
		t.Fatalf("add frontend-core: %v", err)
	}
	h.waitFor(3*time.Second, "frontend-core parked waiting", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "frontend-core" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})

	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "backend-dev", Brief: "Build backend API",
	}); err != nil {
		t.Fatalf("add backend-dev: %v", err)
	}
	select {
	case <-backendInTurn:
	case <-time.After(3 * time.Second):
		t.Fatal("backend-dev did not enter Turn 1")
	}

	// Add verifier whose brief prose names (@backend-dev / @frontend-core / @all / @coordinator)!
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "verifier",
		Brief:  "Write E2E tests and coordinate with (@backend-dev / @frontend-core / @all / @coordinator) once ready.",
	}); err != nil {
		t.Fatalf("add verifier: %v", err)
	}

	// Wait briefly to ensure no spurious wakes fire.
	time.Sleep(150 * time.Millisecond)

	// 1) state.json PendingWakes must have ZERO entries for any third-party member!
	st, err := loadSwarmDiskState(swarmStatePath(h.swarms.rootDir(), coord.ID))
	if err != nil {
		t.Fatalf("load state.json: %v", err)
	}
	if len(st.PendingWakes) != 0 {
		t.Fatalf("kind=brief prose mentions created spurious PendingWakes: %+v", st.PendingWakes)
	}

	// 2) Parked frontend-core must NOT have been woken!
	if got := frontendTurns.Load(); got != 1 {
		t.Fatalf("parked frontend-core was falsely woken by verifier brief prose: turns=%d (want 1)", got)
	}

	// 3) Working backend-dev must receive ZERO mid-turn notices AND park cleanly without Stop-hook block!
	close(backendCheckRefresh)
	if ctxMsgs := <-backendRefreshed; len(ctxMsgs) != 0 {
		t.Fatalf("working backend-dev received spurious mid-turn notice from verifier brief prose: %+v", ctxMsgs)
	}
	if res := <-backendParkRes; res != "ok" {
		t.Fatalf("verifier brief prose falsely blocked backend-dev Stop hook: %s", res)
	}
	h.waitFor(3*time.Second, "backend-dev parked waiting", func() bool {
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == "backend-dev" && m.RunState == swarmRunWaiting {
				return true
			}
		}
		return false
	})
	time.Sleep(120 * time.Millisecond)
	if got := backendTurns.Load(); got != 1 {
		t.Fatalf("backend-dev falsely woke after parking from verifier brief: turns=%d (want 1)", got)
	}

	// 4) Normal kind=="post" mentioning @frontend-core and @backend-dev MUST still wake both!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "@frontend-core @backend-dev normal post wake check",
	}); err != nil {
		t.Fatalf("normal post: %v", err)
	}
	h.waitFor(3*time.Second, "normal post wakes both frontend-core and backend-dev", func() bool {
		return frontendTurns.Load() >= 2 && backendTurns.Load() >= 2
	})
}

// ============================================================================
// Case 28: Poster's LastReadSeq advances on own contiguous briefs/posts,
//          while preserving unread peer posts when LastReadSeq < seq-1
// ============================================================================

func TestSwarmOwnPostAdvancesLastReadSeqWhenContiguous(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_cursor_adv")
	ctx := context.Background()

	memberCursor := func(name string) int {
		t.Helper()
		snap := h.swarms.GetSwarm(coord.ID, 50)
		for _, m := range snap.Members {
			if m.Name == name {
				return m.LastReadSeq
			}
		}
		t.Fatalf("member %q not found", name)
		return -1
	}

	// Coordinator starts at 0; adding alpha (#1) and beta (#2) advances LastReadSeq 0 -> 1 -> 2!
	alphaAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "alpha", Brief: "Wave 1 alpha",
	})
	if err != nil {
		t.Fatalf("add alpha: %v", err)
	}
	alphaConv := alphaAdd.Details["conversation_id"].(string)
	seq1 := alphaAdd.Details["brief_seq"].(int)
	if got := memberCursor(swarmRoleCoordinator); got != seq1 {
		t.Fatalf("coordinator LastReadSeq after brief #%d = %d, want %d", seq1, got, seq1)
	}

	betaAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "beta", Brief: "Wave 1 beta",
	})
	if err != nil {
		t.Fatalf("add beta: %v", err)
	}
	seq2 := betaAdd.Details["brief_seq"].(int)
	if got := memberCursor(swarmRoleCoordinator); got != seq2 {
		t.Fatalf("coordinator LastReadSeq after brief #%d = %d, want %d", seq2, got, seq2)
	}

	// Coordinator posts normal message (#3) contiguously -> advances to 3!
	post3, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "Kickoff notes posted",
	})
	if err != nil {
		t.Fatalf("post #3: %v", err)
	}
	seq3 := post3.Details["seq"].(int)
	if got := memberCursor(swarmRoleCoordinator); got != seq3 {
		t.Fatalf("coordinator LastReadSeq after contiguous post #%d = %d, want %d", seq3, got, seq3)
	}

	// Control rows (channel create/subscribe) are invisible in read_board; adding gamma in #api
	// after control rows MUST still advance coordinator LastReadSeq contiguously!
	gammaAdd, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "gamma", Brief: "API slice", Channels: []string{"api"},
	})
	if err != nil {
		t.Fatalf("add gamma in #api: %v", err)
	}
	gammaSeq := gammaAdd.Details["brief_seq"].(int)
	if got := memberCursor(swarmRoleCoordinator); got != gammaSeq {
		t.Fatalf("coordinator LastReadSeq after channel control rows + brief #%d = %d, want %d", gammaSeq, got, gammaSeq)
	}

	// Now peer alpha posts #peerSeq!
	// Alpha started at LastReadSeq=seq1 (1) and missed seq2..gammaSeq, so alpha's LastReadSeq MUST stay seq1!
	peerOut, err := h.swarms.PostBoardMessage(ctx, alphaConv, 0, tools.SwarmPostRequest{
		Text: "Alpha finished wave 1 findings",
	})
	if err != nil {
		t.Fatalf("alpha post: %v", err)
	}
	peerSeq := peerOut.Details["seq"].(int)
	if got := memberCursor("alpha"); got != seq1 {
		t.Fatalf("alpha had unread messages before #%d, LastReadSeq must stay %d, got %d", peerSeq, seq1, got)
	}

	// Coordinator has NOT read peerSeq yet (LastReadSeq == gammaSeq < peerSeq).
	// Posting another coordinator message or adding delta MUST NOT skip past unread peerSeq!
	if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 1, tools.SwarmPostRequest{
		Text: "Coordinator note before reading alpha",
	}); err != nil {
		t.Fatalf("coord post with unread peer: %v", err)
	}
	if got := memberCursor(swarmRoleCoordinator); got != gammaSeq {
		t.Fatalf("coordinator skipped unread peer post #%d! LastReadSeq = %d, want %d", peerSeq, got, gammaSeq)
	}
	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "delta", Brief: "Wave 2 delta",
	}); err != nil {
		t.Fatalf("add delta with unread peer: %v", err)
	}
	if got := memberCursor(swarmRoleCoordinator); got != gammaSeq {
		t.Fatalf("coordinator brief skipped unread peer post #%d! LastReadSeq = %d, want %d", peerSeq, got, gammaSeq)
	}

	// Reading from coordinator's cursor (gammaSeq) fetches ONLY peerSeq onwards — never re-fetching own #1..gammaSeq briefs!
	readOut, err := h.swarms.ReadBoard(ctx, coord.ID, tools.SwarmReadRequest{
		Since:    gammaSeq,
		HasSince: true,
		Limit:    50,
	})
	if err != nil {
		t.Fatalf("coordinator read_board: %v", err)
	}
	var parsed struct {
		Messages []SwarmBoardMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(readOut.Text), &parsed); err != nil {
		t.Fatalf("unmarshal read_board: %v", err)
	}
	if len(parsed.Messages) != 3 || parsed.Messages[0].Seq != peerSeq {
		t.Fatalf("expected read_board(since:%d) to start at unread peer #%d with 3 msgs, got %+v", gammaSeq, peerSeq, parsed.Messages)
	}

	// Alpha catches up via read_board and then posts contiguously -> alpha.LastReadSeq MUST advance!
	if _, err := h.swarms.ReadBoard(ctx, alphaConv, tools.SwarmReadRequest{
		Since:    0,
		HasSince: true,
		Limit:    50,
		Channel:  "*",
	}); err != nil {
		t.Fatalf("alpha read_board: %v", err)
	}
	headAfterRead := h.swarms.GetSwarm(coord.ID, 50).HeadSeq
	if got := memberCursor("alpha"); got != headAfterRead {
		t.Fatalf("alpha LastReadSeq after catch-up read = %d, want %d", got, headAfterRead)
	}
	alphaContig, err := h.swarms.PostBoardMessage(ctx, alphaConv, 0, tools.SwarmPostRequest{
		Text: "Alpha contiguous follow-up",
	})
	if err != nil {
		t.Fatalf("alpha contiguous post: %v", err)
	}
	alphaContigSeq := alphaContig.Details["seq"].(int)
	if got := memberCursor("alpha"); got != alphaContigSeq {
		t.Fatalf("alpha LastReadSeq after contiguous own post #%d = %d, want %d", alphaContigSeq, got, alphaContigSeq)
	}
}

// ============================================================================
// Case 29: state.json activeBgCount syncs immediately on bg register & bg_finish
// ============================================================================

func TestSwarmActiveBgCountSyncedInStateJSONOnRegisterAndFinish(t *testing.T) {
	prevStallTick := swarmStallTickInterval
	t.Cleanup(func() { swarmStallTickInterval = prevStallTick })
	// Disable periodic stall tick during test so ONLY prompt bg register/finish sync can update state.json!
	swarmStallTickInterval = 10 * time.Minute

	workDir := t.TempDir()
	workerInTurn := make(chan struct{})
	releaseWorker := make(chan struct{})

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker && snap.agentName == "frontend-core" {
			close(workerInTurn)
			select {
			case <-releaseWorker:
			case <-ctx.Done():
			}
		}
		finishWorkerMsg(env, snap, "", "")
	})
	defer close(releaseWorker)

	coord := h.createCoordinator("sess_coord_bg_sync")
	ctx := context.Background()

	addOut, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "frontend-core", Brief: "Run dev server and verify screens",
	})
	if err != nil {
		t.Fatalf("add frontend-core: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)

	select {
	case <-workerInTurn:
	case <-time.After(3 * time.Second):
		t.Fatal("frontend-core did not enter Turn 1")
	}

	stPath := swarmStatePath(h.swarms.rootDir(), coord.ID)

	// 1) Register a background task in bgSupervisor + sessionActor (exact production slowHook flow).
	regReply := make(chan any, 1)
	h.bg.inbox <- Envelope{Payload: bgRegisterMsg{
		Kind:      "bash",
		SessionID: workerConv,
		Label:     "npm run dev",
		Command:   "npm run dev",
		StartedAt: time.Now().UnixMilli(),
		Reply:     regReply,
	}}
	regRes := (<-regReply).(bgRegisterResult)
	if regRes.Error != "" || regRes.JobID == "" {
		t.Fatalf("bgRegisterMsg failed: %+v", regRes)
	}

	rWorker := h.sup.route(workerConv, false)
	if rWorker.Error != "" {
		t.Fatalf("route frontend-core: %s", rWorker.Error)
	}
	taskRegReply := make(chan any, 1)
	rWorker.Inbox <- Envelope{
		SessionID: workerConv,
		Payload: bgTaskRegisterMsg{
			JobID:     regRes.JobID,
			Kind:      "bash",
			Label:     "npm run dev",
			Command:   "npm run dev",
			StartedAt: time.Now().UnixMilli(),
			Reply:     taskRegReply,
		},
	}
	<-taskRegReply

	// state.json MUST promptly reflect ActiveBgCount=1 WHILE frontend-core is still working!
	h.waitFor(3*time.Second, "state.json persists activeBgCount=1 on register", func() bool {
		st, err := loadSwarmDiskState(stPath)
		if err != nil || st == nil || st.Members["frontend-core"] == nil {
			return false
		}
		m := st.Members["frontend-core"]
		return m.ActiveBgCount == 1 && m.ActiveBgLabel == "npm run dev"
	})

	// 2) Finish the background task via bgFinishMsg -> bgSupervisor updates activeSnap & sends bgTaskFinishMsg!
	h.bg.inbox <- Envelope{Payload: bgFinishMsg{
		JobID:    regRes.JobID,
		Status:   BgStatusDone,
		ExitCode: 0,
	}}

	// state.json MUST immediately drop ActiveBgCount back to 0 WHILE frontend-core is STILL in Turn 1!
	h.waitFor(3*time.Second, "state.json drops activeBgCount to 0 on bg_finish", func() bool {
		st, err := loadSwarmDiskState(stPath)
		if err != nil || st == nil || st.Members["frontend-core"] == nil {
			return false
		}
		m := st.Members["frontend-core"]
		return m.ActiveBgCount == 0 && m.ActiveBgLabel == ""
	})

	// Confirm frontend-core is STILL working (proving sync did not rely on finishTurn or stall tick!).
	if !h.swarms.IsSessionTurnRunning(workerConv) {
		t.Fatal("expected frontend-core to still be actively running Turn 1 during bg_finish sync check")
	}
}

// ============================================================================
// Case 28: Swarm screenshots newest-preserving sliding window, missing-file
// pruning, re-post deduplication/refresh, reload parity, and confinement
// ============================================================================

func TestSwarmScreenshotsSlidingWindowPrunesDeletedAndReloads(t *testing.T) {
	t.Parallel()
	if swarmMaxScreenshots != 48 {
		t.Fatalf("swarmMaxScreenshots = %d, want 48", swarmMaxScreenshots)
	}
	dataDir := t.TempDir()
	workDir := t.TempDir()
	h1 := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h1.createCoordinator("sess_coord_shot_window")
	ctx := context.Background()

	scratchDir := h1.swarms.SwarmScratchDir(coord.ID)
	if scratchDir == "" {
		t.Fatal("expected non-empty SwarmScratchDir")
	}
	addOut, err := h1.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "qa-ui", Brief: "Capture and verify UI screenshots",
	})
	if err != nil {
		t.Fatalf("add worker: %v", err)
	}
	workerConv := addOut.Details["conversation_id"].(string)

	validPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
	writeShots := func(prefix string, count int) []string {
		t.Helper()
		paths := make([]string, 0, count)
		for i := 1; i <= count; i++ {
			p := filepath.Join(scratchDir, fmt.Sprintf("%s-%02d.png", prefix, i))
			if err := os.WriteFile(p, validPNG, 0o600); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
			paths = append(paths, p)
		}
		return paths
	}
	postShots := func(paths []string, label string) {
		t.Helper()
		lines := make([]string, 0, len(paths))
		for i, p := range paths {
			lines = append(lines, fmt.Sprintf("Screenshot: %s | %s #%02d", p, label, i+1))
		}
		if _, err := h1.swarms.PostBoardMessage(ctx, workerConv, 0, tools.SwarmPostRequest{
			Text: strings.Join(lines, "\n"),
		}); err != nil {
			t.Fatalf("postShots(%s): %v", label, err)
		}
	}

	// Exact Run-2 scenario:
	// 1) Wave 1: 20 early reference mockups.
	mockups := writeShots("mockup", 20)
	postShots(mockups, "Wave 1 mockup")

	// 2) Wave 2: 3 alpha PNGs (fe-01..03), later deleted from disk.
	alphas := writeShots("fe", 3)
	postShots(alphas, "Alpha render")

	snapAlpha := h1.swarms.GetSwarm(coord.ID, 50)
	if len(snapAlpha.Screenshots) != 23 {
		t.Fatalf("expected 23 screenshots before deletion, got %d", len(snapAlpha.Screenshots))
	}

	// Delete the 3 alpha PNGs from disk -> immediate GetSwarm prunes them cleanly.
	for _, p := range alphas {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove alpha %s: %v", p, err)
		}
	}
	snapPruned := h1.swarms.GetSwarm(coord.ID, 50)
	if len(snapPruned.Screenshots) != 20 {
		t.Fatalf("expected deleted alpha PNGs pruned down to 20, got %d", len(snapPruned.Screenshots))
	}
	for _, s := range snapPruned.Screenshots {
		if strings.Contains(filepath.Base(s.Path), "fe-") {
			t.Fatalf("deleted alpha screenshot lingered in snapshot: %+v", s)
		}
	}

	// 3) Wave 3: 41 final app PNGs (app-01..41).
	finals := writeShots("app", 41)
	postShots(finals, "Final app")

	snapFinals := h1.swarms.GetSwarm(coord.ID, 50)
	if len(snapFinals.Screenshots) != swarmMaxScreenshots {
		t.Fatalf("expected sliding window capped at %d after final app post, got %d", swarmMaxScreenshots, len(snapFinals.Screenshots))
	}
	// Should hold mockup-14..20 (7) + app-01..41 (41) in chronological order.
	if base := filepath.Base(snapFinals.Screenshots[0].Path); base != "mockup-14.png" {
		t.Fatalf("oldest retained after Wave 3 = %q, want mockup-14.png", base)
	}
	if base := filepath.Base(snapFinals.Screenshots[len(snapFinals.Screenshots)-1].Path); base != "app-41.png" {
		t.Fatalf("newest retained after Wave 3 = %q, want app-41.png", base)
	}

	// 4) Wave 4: 13 post-fix PNGs (fix-01..13).
	postFixes := writeShots("fix", 13)
	postShots(postFixes, "Post-fix")

	snapFinal := h1.swarms.GetSwarm(coord.ID, 50)
	if len(snapFinal.Screenshots) != swarmMaxScreenshots {
		t.Fatalf("expected %d screenshots after post-fix wave, got %d", swarmMaxScreenshots, len(snapFinal.Screenshots))
	}
	// Expected chronological window: app-07..41 (35) + fix-01..13 (13) = 48.
	wantOrder := make([]string, 0, swarmMaxScreenshots)
	for i := 7; i <= 41; i++ {
		wantOrder = append(wantOrder, fmt.Sprintf("app-%02d.png", i))
	}
	for i := 1; i <= 13; i++ {
		wantOrder = append(wantOrder, fmt.Sprintf("fix-%02d.png", i))
	}
	for i, s := range snapFinal.Screenshots {
		if gotBase := filepath.Base(s.Path); gotBase != wantOrder[i] {
			t.Fatalf("screenshot[%d] = %q, want %q", i, gotBase, wantOrder[i])
		}
		if i > 0 && s.Seq < snapFinal.Screenshots[i-1].Seq {
			t.Fatalf("screenshots out of chronological seq order at %d: %d < %d", i, s.Seq, snapFinal.Screenshots[i-1].Seq)
		}
		// 100% of listed screenshots MUST serve cleanly via GetSwarmScreenshot!
		_, mime, b64, sumHex, err := h1.swarms.GetSwarmScreenshot(coord.ID, s.Path)
		if err != nil || mime != "image/png" || sumHex == "" {
			t.Fatalf("GetSwarmScreenshot(%q) failed: err=%v mime=%q sum=%q", s.Path, err, mime, sumHex)
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(decoded) != len(validPNG) {
			t.Fatalf("decoded PNG mismatch for %q: err=%v len=%d", s.Path, err, len(decoded))
		}
	}

	// 5) Deleting 2 retained post-fix PNGs with NO subsequent posts must prune them on GetSwarm
	// and backfill the next-newest surviving app PNGs (app-05, app-06) up to 48!
	for _, p := range postFixes[:2] {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove post-fix %s: %v", p, err)
		}
	}
	snapAfterDel := h1.swarms.GetSwarm(coord.ID, 50)
	if len(snapAfterDel.Screenshots) != swarmMaxScreenshots {
		t.Fatalf("expected backfilled count %d after deleting 2 retained shots, got %d", swarmMaxScreenshots, len(snapAfterDel.Screenshots))
	}
	if gotFirst := filepath.Base(snapAfterDel.Screenshots[0].Path); gotFirst != "app-05.png" {
		t.Fatalf("expected backfill starting at app-05.png, got %q", gotFirst)
	}
	for _, s := range snapAfterDel.Screenshots {
		b := filepath.Base(s.Path)
		if b == "fix-01.png" || b == "fix-02.png" || strings.HasPrefix(b, "fe-") {
			t.Fatalf("deleted screenshot %q must not appear in snapshot", b)
		}
		if _, mime, _, _, err := h1.swarms.GetSwarmScreenshot(coord.ID, s.Path); err != nil || mime != "image/png" {
			t.Fatalf("post-deletion screenshot %q failed to serve: err=%v mime=%q", s.Path, err, mime)
		}
	}

	// 6) Daemon restart / reload parity: booting fresh harness on same dataDir must
	// rebuild the exact same sliding-window & pruned screenshot list from board.jsonl!
	h1.shutdown()
	h2 := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	h2.waitFor(3*time.Second, "swarm reloaded from disk", func() bool {
		return h2.swarms.GetSwarm(coord.ID, 50) != nil
	})
	snapReload := h2.swarms.GetSwarm(coord.ID, 50)
	if len(snapReload.Screenshots) != len(snapAfterDel.Screenshots) {
		t.Fatalf("reloaded screenshots len=%d, want %d", len(snapReload.Screenshots), len(snapAfterDel.Screenshots))
	}
	for i := range snapReload.Screenshots {
		if snapReload.Screenshots[i] != snapAfterDel.Screenshots[i] {
			t.Fatalf("reload mismatch at [%d]: got %+v, want %+v", i, snapReload.Screenshots[i], snapAfterDel.Screenshots[i])
		}
	}
	if _, mime, _, _, err := h2.swarms.GetSwarmScreenshot(coord.ID, snapReload.Screenshots[len(snapReload.Screenshots)-1].Path); err != nil || mime != "image/png" {
		t.Fatalf("reloaded screenshot failed to serve: err=%v mime=%q", err, mime)
	}
}

func TestSwarmScreenshotsRepostDeduplicatesRefreshesAndKeepsConfinement(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	h := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_shot_repost")
	ctx := context.Background()

	scratchDir := h.swarms.SwarmScratchDir(coord.ID)
	add1, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "fe-dev", Brief: "Capture initial screenshots",
	})
	if err != nil {
		t.Fatal(err)
	}
	feConv := add1.Details["conversation_id"].(string)

	add2, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add", Name: "qa-ver", Brief: "Re-capture polished screenshots",
	})
	if err != nil {
		t.Fatal(err)
	}
	qaConv := add2.Details["conversation_id"].(string)

	validPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE,
	}
	dashPath := filepath.Join(scratchDir, "dashboard.png")
	settingsPath := filepath.Join(scratchDir, "settings.png")
	outsidePath := filepath.Join(outsideDir, "secret.png")
	for _, p := range []string{dashPath, settingsPath, outsidePath} {
		if err := os.WriteFile(p, validPNG, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symlinkEscape := filepath.Join(scratchDir, "escape.png")
	symlinkCreated := os.Symlink(outsidePath, symlinkEscape) == nil

	// Initial post: dashboard then settings.
	p1, err := h.swarms.PostBoardMessage(ctx, feConv, 0, tools.SwarmPostRequest{
		Text: fmt.Sprintf("Screenshot: %s | Initial dashboard\nScreenshot: %s | Settings view", dashPath, settingsPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	seq1 := p1.Details["seq"].(int)

	// Re-post dashboard.png later from qa-ver (with MSYS path variant on Windows) + outside/symlink probes.
	repostDash := dashPath
	if runtime.GOOS == "windows" {
		repostDash = toWindowsMSYSForm(dashPath, false)
	}
	repostLines := []string{
		fmt.Sprintf("Screenshot: %s | Final polished dashboard", repostDash),
		fmt.Sprintf("Screenshot: %s | Outside root escape", outsidePath),
	}
	if symlinkCreated {
		repostLines = append(repostLines, fmt.Sprintf("Screenshot: %s | Symlink escape", symlinkEscape))
	}
	p2, err := h.swarms.PostBoardMessage(ctx, qaConv, 0, tools.SwarmPostRequest{
		Text: strings.Join(repostLines, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	seq2 := p2.Details["seq"].(int)
	if seq2 <= seq1 {
		t.Fatalf("expected seq2 (%d) > seq1 (%d)", seq2, seq1)
	}

	snap := h.swarms.GetSwarm(coord.ID, 50)
	wantCount := 3 // settings, refreshed dashboard, outside
	if symlinkCreated {
		wantCount = 4
	}
	if len(snap.Screenshots) != wantCount {
		t.Fatalf("expected %d deduplicated screenshots, got %d: %+v", wantCount, len(snap.Screenshots), snap.Screenshots)
	}
	// settings.png stays at [0] (seq1); dashboard.png moved after settings to [1] with seq2/qa-ver/new caption!
	if filepath.Base(snap.Screenshots[0].Path) != "settings.png" || snap.Screenshots[0].Seq != seq1 {
		t.Fatalf("shot[0] = %+v, want settings.png @ seq %d", snap.Screenshots[0], seq1)
	}
	refreshed := snap.Screenshots[1]
	if filepath.Base(refreshed.Path) != "dashboard.png" || refreshed.Seq != seq2 || refreshed.Agent != "qa-ver" || refreshed.Caption != "Final polished dashboard" {
		t.Fatalf("re-posted dashboard was not refreshed cleanly: %+v (want seq=%d agent=qa-ver)", refreshed, seq2)
	}
	// Live WS board event must carry the refreshed dashboard ref so clients update metadata.
	ev := h.waitEvent(2*time.Second, func(e map[string]any) bool {
		return e["type"] == "swarm_board_message" && e["headSeq"] == seq2
	})
	emittedShots, _ := ev["screenshots"].([]SwarmScreenshotRef)
	foundRefreshed := false
	for _, s := range emittedShots {
		if s.ID == refreshed.ID && s.Seq == seq2 && s.Caption == "Final polished dashboard" {
			foundRefreshed = true
			break
		}
	}
	if !foundRefreshed {
		t.Fatalf("expected swarm_board_message screenshots to emit refreshed dashboard ref, got %+v", emittedShots)
	}

	// Confined screenshot serves cleanly; outside-root and symlink escapes remain strictly rejected!
	if _, mime, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, refreshed.Path); err != nil || mime != "image/png" {
		t.Fatalf("refreshed dashboard failed to serve: err=%v mime=%q", err, mime)
	}
	if _, _, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, outsidePath); err == nil {
		t.Fatal("outside-root screenshot MUST be rejected")
	}
	if symlinkCreated {
		if _, _, _, _, err := h.swarms.GetSwarmScreenshot(coord.ID, symlinkEscape); err == nil {
			t.Fatal("symlink escape screenshot MUST be rejected")
		}
	}

	// Reload parity for re-post deduplication & ordering!
	h.shutdown()
	h2 := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	h2.waitFor(3*time.Second, "re-post swarm reloaded", func() bool {
		return h2.swarms.GetSwarm(coord.ID, 50) != nil
	})
	snap2 := h2.swarms.GetSwarm(coord.ID, 50)
	if len(snap2.Screenshots) != len(snap.Screenshots) {
		t.Fatalf("reloaded screenshots len=%d, want %d", len(snap2.Screenshots), len(snap.Screenshots))
	}
	for i := range snap2.Screenshots {
		if snap2.Screenshots[i] != snap.Screenshots[i] {
			t.Fatalf("reload mismatch at [%d]: got %+v, want %+v", i, snap2.Screenshots[i], snap.Screenshots[i])
		}
	}
}

// Fix 5a regression: swarm add must propagate ForceReadOnly when the caller has
// ForceReadOnly=true or an effective policy denying both write and edit.
func TestSwarmAddPropagatesForceReadOnly(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	workDir := t.TempDir()
	h := newSwarmTestHarnessAt(t, dataDir, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		finishWorkerMsg(env, snap, "", "")
	})
	coord := h.createCoordinator("sess_coord_ro_propagate")
	coord.ForceReadOnly = true
	if err := newDiskStore(dataDir).writeMetaV2(coord.ID, recordMeta(coord)); err != nil {
		t.Fatalf("save read-only coordinator meta: %v", err)
	}

	addOut, err := h.swarms.SwarmAction(context.Background(), coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "ro-worker",
		Brief:  "Inspect code without modifying files",
	})
	if err != nil {
		t.Fatalf("swarm add failed: %v", err)
	}

	workerConvID, _ := addOut.Details["conversation_id"].(string)
	if workerConvID == "" {
		t.Fatalf("ro-worker conversation_id missing in details: %+v", addOut.Details)
	}
	workerRec := h.server.readRecord(workerConvID)
	if workerRec == nil {
		t.Fatalf("worker session record %q missing on disk", workerConvID)
	}
	if !workerRec.ForceReadOnly {
		t.Fatalf("expected workerRec.ForceReadOnly=true when caller has ForceReadOnly=true, got false")
	}
}
