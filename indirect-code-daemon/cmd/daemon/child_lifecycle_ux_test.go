package main

import (
	"context"
	"encoding/json"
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

func TestChildSummaryEnabledExceptSwarmMonitor(t *testing.T) {
	t.Parallel()
	useBuiltinSkillRegistry(t)

	for _, toolName := range []string{"checkpoint"} {
		if reason := hardDeniedToolReason(toolName, SessionKindSubagent, "Researcher", "subagent_general", 1, false, map[string]skills.SessionSkill{"subagent_general": {Priority: 1, Active: true}}); reason != "" {
			t.Fatalf("expected %s to be enabled for subagent_general, got denied: %q", toolName, reason)
		}
		if reason := hardDeniedToolReason(toolName, SessionKindSubagent, "Explore", "subagent_explore", 1, true, map[string]skills.SessionSkill{"subagent_explore": {Priority: 1, Active: true}}); reason != "" {
			t.Fatalf("expected %s to be enabled for subagent_explore, got denied: %q", toolName, reason)
		}
		if reason := hardDeniedToolReason(toolName, SessionKindSwarmWorker, swarmRoleWorker, "swarm_worker", 1, false, map[string]skills.SessionSkill{"swarm_worker": {Priority: 1, Active: true}}); reason != "" {
			t.Fatalf("expected %s to be enabled for swarm_worker, got denied: %q", toolName, reason)
		}
		if reason := hardDeniedToolReason(toolName, SessionKindSwarmWorker, swarmRoleMonitor, "swarm_monitor", 1, true, map[string]skills.SessionSkill{"swarm_monitor": {Priority: 1, Active: true}}); reason == "" {
			t.Fatalf("expected %s to remain hard-denied for swarm_monitor", toolName)
		}
	}
}

func TestCoordinatorSwarmWaitRejectedWhileWorkersAllowed(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	workerHold := make(chan struct{})
	var closeOnce sync.Once
	defer closeOnce.Do(func() { close(workerHold) })

	h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		select {
		case <-workerHold:
		case <-ctx.Done():
		}
		finishWorkerMsg(env, snap, "", "")
	})

	coord := h.createCoordinator("coord-wait-reject")
	ctx := context.Background()

	if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "builder",
		Brief:  "Build module",
	}); err != nil {
		t.Fatalf("add builder: %v", err)
	}

	// Coordinator must NOT park silently via swarm_wait.
	if _, err := h.swarms.SwarmWait(ctx, coord.ID, 0, tools.SwarmWaitRequest{Since: 1, MentionsOnly: true}); err == nil {
		t.Fatal("expected coordinator SwarmWait to be rejected")
	} else if !strings.Contains(err.Error(), "finish_entire_request") {
		t.Fatalf("expected finish_entire_request guidance in coordinator SwarmWait error, got %q", err.Error())
	}

	// Workers must still be allowed to call swarm_wait.
	sw := h.swarms.GetSwarm(coord.ID, 20)
	var builderConv string
	for _, m := range sw.Members {
		if m.Name == "builder" {
			builderConv = m.ConversationID
		}
	}
	if builderConv == "" {
		t.Fatal("missing builder conversation id")
	}
	if _, err := h.swarms.SwarmWait(ctx, builderConv, 0, tools.SwarmWaitRequest{Since: sw.HeadSeq, MentionsOnly: true}); err != nil {
		t.Fatalf("expected worker SwarmWait to succeed, got: %v", err)
	}
}

func TestParentTurnEndWithActiveChildrenSuppressesCompletedAttentionAndStampsIdle(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	workerHold := make(chan struct{})
	workerStarted := make(chan struct{}, 1)
	var closeOnce sync.Once
	defer closeOnce.Do(func() { close(workerHold) })

	var h *swarmTestHarness
	h = newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			select {
			case workerStarted <- struct{}{}:
			default:
			}
			select {
			case <-workerHold:
			case <-ctx.Done():
			}
			finishWorkerMsg(env, snap, "", "")
			return
		}
		// Coordinator kickoff: spawn worker and finish via finish_entire_request (no question).
		if _, err := h.swarms.SwarmAction(ctx, env.actorID, snap.swarmLeaseEpoch, tools.SwarmToolRequest{
			Action: "add",
			Name:   "scout",
			Brief:  "Scout workspace",
		}); err != nil {
			finishWorkerMsg(env, snap, err.Error(), "error")
			return
		}
		<-workerStarted
		env.inbox <- Envelope{
			Epoch: snap.epoch,
			Payload: walAppendMsg{
				gen: snap.gen,
				ev: walMsgEvent(provider.Message{
					Role:      provider.RoleAssistant,
					TurnIndex: snap.turnIndex,
					Content: []provider.Content{
						provider.ToolCallBlock{
							ID:        "tc_done",
							Name:      completionToolName,
							Arguments: json.RawMessage(`{"final_message_to_user":"Wave 1 started with scout."}`),
						},
					},
				}),
			},
		}
		finishWorkerMsg(env, snap, "", "")
	})

	coord := h.createCoordinator("coord-active-children-idle")
	route := h.sup.route(coord.ID, false)
	if route.Error != "" {
		t.Fatalf("route coord: %s", route.Error)
	}
	reply := make(chan any, 1)
	route.Inbox <- Envelope{
		SessionID: coord.ID,
		Payload:   userPromptMsg{Text: "start swarm", Reply: reply},
	}
	<-reply

	idleEv := h.waitEvent(10*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "session_status" && ev["sessionId"] == coord.ID && ev["status"] == "idle"
	})
	if active, _ := idleEv["activeChildren"].(bool); !active {
		t.Fatalf("expected activeChildren=true on coordinator idle status while scout is working, got %#v", idleEv)
	}

	// Coordinator AttentionSeq must NOT have been bumped with "completed" while scout is working.
	meta, err := newDiskStore(h.dataDir).readMeta(coord.ID)
	if err != nil {
		t.Fatalf("read coordinator meta: %v", err)
	}
	if meta.AttentionSeq != 0 || meta.AttentionKind == "completed" {
		t.Fatalf("expected no completed unread bump while swarm worker is active, got seq=%d kind=%q", meta.AttentionSeq, meta.AttentionKind)
	}
}

func TestUserStopCascadesToSwarmWorkersAndSubagentTree(t *testing.T) {
	t.Parallel()

	t.Run("swarm_workers_cascade_stop_when_coordinator_idle", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		workerCtxCancelled := make(chan struct{}, 2)
		workerStarted := make(chan struct{}, 2)

		h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind == SessionKindSwarmWorker {
				workerStarted <- struct{}{}
				<-ctx.Done()
				workerCtxCancelled <- struct{}{}
				finishWorkerMsg(env, snap, "cancelled", "cancelled")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("coord-cascade-stop")
		ctx := context.Background()
		for _, name := range []string{"w1", "w2"} {
			if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
				Action: "add",
				Name:   name,
				Brief:  "Long task",
			}); err != nil {
				t.Fatalf("add %s: %v", name, err)
			}
		}
		for i := 0; i < 2; i++ {
			select {
			case <-workerStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for swarm workers to start")
			}
		}

		// User clicks Stop on the (idle) coordinator -> MUST cascade Stop to both running workers!
		route := h.sup.route(coord.ID, false)
		if route.Error != "" {
			t.Fatalf("route coord: %s", route.Error)
		}
		route.Control <- cancelTurnMsg{Reason: "user"}

		for i := 0; i < 2; i++ {
			select {
			case <-workerCtxCancelled:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for swarm worker %d to cancel on coordinator user stop", i+1)
			}
		}
	})

	t.Run("subagents_and_grandchildren_cascade_stop_on_parent_user_stop", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		childStarted := make(chan struct{}, 1)
		grandStarted := make(chan struct{}, 1)
		childCancelled := make(chan struct{}, 1)
		grandCancelled := make(chan struct{}, 1)

		var h *subagentTestHarness
		h = newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			switch {
			case strings.Contains(snap.prompt, "Spawn grandchild"):
				childStarted <- struct{}{}
				if _, err := h.subagents.InvokeSubagent(ctx, env.actorID, tools.SubagentSpawnRequest{
					Role:   "GrandChildWorker",
					Prompt: "Long grandchild task",
				}); err != nil {
					finishWorkerMsg(env, snap, err.Error(), "error")
					return
				}
				<-ctx.Done()
				childCancelled <- struct{}{}
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
			case strings.Contains(snap.prompt, "Long grandchild"):
				grandStarted <- struct{}{}
				<-ctx.Done()
				grandCancelled <- struct{}{}
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
			default:
				<-ctx.Done()
				env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
			}
		})

		parent := h.createParentSession("parent-cascade-stop", "auto", nil)
		if _, err := h.subagents.InvokeSubagent(context.Background(), parent.ID, tools.SubagentSpawnRequest{
			Role:   "ChildWorker",
			Prompt: "Spawn grandchild and wait",
		}); err != nil {
			t.Fatalf("spawn child: %v", err)
		}

		select {
		case <-childStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for child subagent to start")
		}
		select {
		case <-grandStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for grandchild subagent to start")
		}

		// User clicks Stop on parent -> MUST cascade Stop to both child AND grandchild!
		route := h.sup.route(parent.ID, false)
		if route.Error != "" {
			t.Fatalf("route parent: %s", route.Error)
		}
		route.Control <- cancelTurnMsg{Reason: "user"}

		select {
		case <-grandCancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for grandchild subagent to cancel on parent user stop")
		}
		select {
		case <-childCancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for child subagent to cancel on parent user stop")
		}
	})
}

func TestRootIdleEmitsExplicitActiveChildrenAndSubagentReplyAsk(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	childHold := make(chan struct{})
	childStarted := make(chan struct{}, 1)
	var closeOnce sync.Once
	defer closeOnce.Do(func() { close(childHold) })

	var h *subagentTestHarness
	h = newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSubagent {
			select {
			case childStarted <- struct{}{}:
			default:
			}
			select {
			case <-childHold:
			case <-ctx.Done():
			}
			finishWorkerMsg(env, snap, "", "")
			return
		}
		if strings.Contains(snap.prompt, "plain turn") {
			env.inbox <- Envelope{
				Epoch: snap.epoch,
				Payload: walAppendMsg{
					gen: snap.gen,
					ev: walMsgEvent(provider.Message{
						Role:      provider.RoleAssistant,
						TurnIndex: snap.turnIndex,
						Content: []provider.Content{
							provider.ToolCallBlock{
								ID:        "tc_plain",
								Name:      completionToolName,
								Arguments: json.RawMessage(`{"final_message_to_user":"Done with plain turn."}`),
							},
						},
					}),
				},
			}
			finishWorkerMsg(env, snap, "", "")
			return
		}
		if _, err := h.subagents.InvokeSubagent(ctx, env.actorID, tools.SubagentSpawnRequest{
			Role:   "BgWorker",
			Prompt: "Run background research",
		}); err != nil {
			finishWorkerMsg(env, snap, err.Error(), "error")
			return
		}
		<-childStarted
		reply := "Subagent started; working in the background."
		if strings.Contains(snap.prompt, "ask user") {
			reply = "Subagent is running. Should we deploy to staging?"
		}
		rawArgs, _ := json.Marshal(map[string]string{"final_message_to_user": reply})
		env.inbox <- Envelope{
			Epoch: snap.epoch,
			Payload: walAppendMsg{
				gen: snap.gen,
				ev: walMsgEvent(provider.Message{
					Role:      provider.RoleAssistant,
					TurnIndex: snap.turnIndex,
					Content: []provider.Content{
						provider.ToolCallBlock{
							ID:        "tc_sub_done",
							Name:      completionToolName,
							Arguments: rawArgs,
						},
					},
				}),
			},
		}
		finishWorkerMsg(env, snap, "", "")
	})

	// 1. Root session with NO active children must explicitly emit activeChildren: false.
	p1 := h.createParentSession("parent-explicit-false", "auto", nil)
	r1 := h.sup.route(p1.ID, false)
	rep1 := make(chan any, 1)
	r1.Inbox <- Envelope{SessionID: p1.ID, Payload: userPromptMsg{Text: "plain turn", Reply: rep1}}
	<-rep1
	idle1, ok1 := h.waitEvent(10*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "session_status" && ev["sessionId"] == p1.ID && ev["status"] == "idle"
	})
	if !ok1 {
		t.Fatal("timed out waiting for p1 idle session_status")
	}
	val1, hasKey1 := idle1["activeChildren"]
	if !hasKey1 || val1 != false {
		t.Fatalf("expected explicit activeChildren=false on idle root with no children, got %#v", idle1)
	}

	// 2. Root session with active subagent and a direct question -> hasReplyAsk=true => activeChildren=false AND AttentionSeq bumped!
	p2 := h.createParentSession("parent-subagent-ask", "auto", nil)
	r2 := h.sup.route(p2.ID, false)
	rep2 := make(chan any, 1)
	r2.Inbox <- Envelope{SessionID: p2.ID, Payload: userPromptMsg{Text: "ask user", Reply: rep2}}
	<-rep2
	idle2, ok2 := h.waitEvent(10*time.Second, func(ev map[string]any) bool {
		return ev["type"] == "session_status" && ev["sessionId"] == p2.ID && ev["status"] == "idle"
	})
	if !ok2 {
		t.Fatal("timed out waiting for p2 idle session_status")
	}
	val2, hasKey2 := idle2["activeChildren"]
	if !hasKey2 || val2 != false {
		t.Fatalf("expected activeChildren=false when root asks user a question despite active subagent, got %#v", idle2)
	}
	meta2, err := newDiskStore(h.dataDir).readMeta(p2.ID)
	if err != nil {
		t.Fatalf("read meta2: %v", err)
	}
	if meta2.AttentionSeq != 1 || meta2.AttentionKind != "completed" {
		t.Fatalf("expected AttentionSeq=1 kind=completed for direct question with active subagent, got seq=%d kind=%q", meta2.AttentionSeq, meta2.AttentionKind)
	}
}

func TestGoalAttentionSuppressedDuringActiveAndBumpedOnTerminalPhases(t *testing.T) {
	t.Parallel()

	t.Run("complete_and_intermediate_suppression", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		dataDir := filepath.Join(t.TempDir(), ".indirect-code", "slots", "slot-a")
		var turnCount atomic.Int32
		judgeProceed := make(chan struct{})
		judgeStarted := make(chan struct{}, 2)

		sp := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("call_judge_1", submitGoalVerdictToolName, map[string]any{
						"verdict": "complete",
						"reason":  "All criteria verified",
					}), nil
				},
			},
		}
		gatedClient := providerFuncClient(func(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
			select {
			case judgeStarted <- struct{}{}:
			default:
			}
			select {
			case <-judgeProceed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return sp.Stream(ctx, req)
		})

		h := newGoalBootHarnessAt(t, dataDir, workDir, func(ctx context.Context, modelID string) (provider.Client, provider.Model, string) {
			return gatedClient, provider.Model{ID: "mock-goal"}, "mock-goal"
		}, nil, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			turnCount.Add(1)
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{
						ID:        "tc_fin",
						Name:      completionToolName,
						Arguments: json.RawMessage(`{"final_message_to_user":"Finished task."}`),
					},
				},
			})
			finishWorkerMsg(env, snap, "", "")
		})

		rec := createGoalTestSession(t, h, "goal-att-complete", false)
		rec.Goal = &core.GoalState{
			ID:                 "g_complete",
			Revision:           1,
			Phase:              core.GoalPhaseActive,
			Objective:          "Complete feature",
			CompletionCriteria: []string{"Done"},
			CreatedAt:          time.Now().UnixMilli(),
			UpdatedAt:          time.Now().UnixMilli(),
		}
		if err := newDiskStore(h.dataDir).writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
			t.Fatal(err)
		}

		rt := h.sup.route(rec.ID, false)
		rep := make(chan any, 1)
		rt.Inbox <- Envelope{SessionID: rec.ID, Payload: userPromptMsg{Text: "go", Reply: rep}}
		<-rep

		select {
		case <-judgeStarted:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Goal Judge to start")
		}

		// Intermediate turn completed while Goal is still active -> AttentionSeq MUST remain 0!
		metaMid, err := newDiskStore(h.dataDir).readMeta(rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if metaMid.AttentionSeq != 0 || metaMid.AttentionKind == "completed" {
			t.Fatalf("expected intermediate Goal turn to suppress AttentionSeq bump, got seq=%d kind=%q", metaMid.AttentionSeq, metaMid.AttentionKind)
		}

		// Let Judge return "complete" -> AttentionSeq bumps to 1 with kind="completed" persisted on disk!
		close(judgeProceed)
		h.waitFor(10*time.Second, "goal transitions to complete", func() bool {
			g := readActorGoal(t, h.sup, rec.ID)
			return g != nil && g.Phase == core.GoalPhaseComplete
		})
		metaDone, err := newDiskStore(h.dataDir).readMeta(rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if metaDone.AttentionSeq != 1 || metaDone.AttentionKind != "completed" {
			t.Fatalf("expected GoalPhaseComplete to persist AttentionSeq=1 kind=completed, got seq=%d kind=%q", metaDone.AttentionSeq, metaDone.AttentionKind)
		}
	})

	t.Run("blocked_and_time_limited_bump_error_attention", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		dataDir := filepath.Join(t.TempDir(), ".indirect-code", "slots", "slot-a")
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

		sp := &scriptedProvider{
			steps: []func(req provider.Request) ([]provider.Event, error){
				func(provider.Request) ([]provider.Event, error) {
					return goalToolCallEvents("call_judge_blk", submitGoalVerdictToolName, map[string]any{
						"verdict": "blocked",
						"reason":  "Missing API credentials",
					}), nil
				},
			},
		}
		h := newGoalBootHarnessAt(t, dataDir, workDir, func(ctx context.Context, modelID string) (provider.Client, provider.Model, string) {
			return sp, provider.Model{ID: "mock-goal"}, "mock-goal"
		}, func() time.Time { return now }, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Status report"}},
			})
			finishWorkerMsg(env, snap, "", "")
		})

		// 1. Blocked via Judge verdict -> AttentionKind="error".
		recBlk := createGoalTestSession(t, h, "goal-att-blocked", false)
		recBlk.Goal = &core.GoalState{
			ID:                 "g_blocked",
			Revision:           1,
			Phase:              core.GoalPhaseActive,
			Objective:          "Deploy prod",
			CompletionCriteria: []string{"Deployed"},
			CreatedAt:          now.UnixMilli(),
			UpdatedAt:          now.UnixMilli(),
		}
		if err := newDiskStore(h.dataDir).writeMetaV2(recBlk.ID, recordMeta(recBlk)); err != nil {
			t.Fatal(err)
		}
		rt := h.sup.route(recBlk.ID, false)
		rep := make(chan any, 1)
		rt.Inbox <- Envelope{SessionID: recBlk.ID, Payload: userPromptMsg{Text: "try deploy", Reply: rep}}
		<-rep
		h.waitFor(10*time.Second, "goal transitions to blocked", func() bool {
			g := readActorGoal(t, h.sup, recBlk.ID)
			return g != nil && g.Phase == core.GoalPhaseBlocked
		})
		metaBlk, err := newDiskStore(h.dataDir).readMeta(recBlk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if metaBlk.AttentionSeq != 1 || metaBlk.AttentionKind != "error" {
			t.Fatalf("expected GoalPhaseBlocked to persist AttentionSeq=1 kind=error, got seq=%d kind=%q", metaBlk.AttentionSeq, metaBlk.AttentionKind)
		}

		// 2. Time-limited via expired deadline -> AttentionKind="error".
		recTL := createGoalTestSession(t, h, "goal-att-timelimited", false)
		recTL.Goal = &core.GoalState{
			ID:                 "g_tl",
			Revision:           1,
			Phase:              core.GoalPhaseActive,
			Objective:          "Long audit",
			CompletionCriteria: []string{"All checked"},
			DeadlineAt:         now.Add(-time.Second).UnixMilli(),
			TotalDurationMs:    int64(time.Hour / time.Millisecond),
			CreatedAt:          now.Add(-time.Hour).UnixMilli(),
			UpdatedAt:          now.Add(-time.Hour).UnixMilli(),
		}
		if err := newDiskStore(h.dataDir).writeMetaV2(recTL.ID, recordMeta(recTL)); err != nil {
			t.Fatal(err)
		}
		rtTL := h.sup.route(recTL.ID, false)
		repTL := make(chan any, 1)
		rtTL.Inbox <- Envelope{SessionID: recTL.ID, Payload: userPromptMsg{Text: "wrap up", Reply: repTL}}
		<-repTL
		h.waitFor(10*time.Second, "goal transitions to time_limited", func() bool {
			g := readActorGoal(t, h.sup, recTL.ID)
			return g != nil && g.Phase == core.GoalPhaseTimeLimited
		})
		metaTL, err := newDiskStore(h.dataDir).readMeta(recTL.ID)
		if err != nil {
			t.Fatal(err)
		}
		if metaTL.AttentionSeq != 1 || metaTL.AttentionKind != "error" {
			t.Fatalf("expected GoalPhaseTimeLimited to persist AttentionSeq=1 kind=error, got seq=%d kind=%q", metaTL.AttentionSeq, metaTL.AttentionKind)
		}
	})
}

type providerFuncClient func(ctx context.Context, req provider.Request) (<-chan provider.Event, error)

func (providerFuncClient) Name() string { return "mock" }

func (f providerFuncClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	return f(ctx, req)
}

func TestSwarmHardeningPendingWakeRollupLeaseFenceParallelStopAndHelperCascade(t *testing.T) {
	t.Parallel()

	t.Run("pending_wake_rollup_and_stale_lease_rejection_and_stop_clears_approval_and_bg_notices", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		var workerStarts atomic.Int32
		workerRunning := make(chan string, 4)
		workerCancelled := make(chan string, 4)
		apprPending := make(chan struct{}, 1)

		var h *swarmTestHarness
		h = newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind == SessionKindSwarmWorker {
				workerStarts.Add(1)
				if strings.Contains(snap.prompt, "Await approval") {
					workerRunning <- env.actorID
					// Park this worker in stateAwaitAppr to verify Stop fans out even when awaiting approval.
					reply := make(chan approvalOutcome, 1)
					env.inbox <- Envelope{
						SessionID: env.actorID,
						Epoch:     snap.epoch,
						Payload: workerApprovalReqMsg{
							gen:          snap.gen,
							id:           "appr_w2",
							tool:         "bash",
							args:         json.RawMessage(`{"command":"echo hi"}`),
							secretPrompt: true,
							reply:        reply,
						},
					}
					select {
					case apprPending <- struct{}{}:
					default:
					}
					select {
					case <-reply:
					case <-ctx.Done():
					}
					workerCancelled <- env.actorID
					finishWorkerMsg(env, snap, "cancelled", "cancelled")
					return
				}
				// Append an open tool call so w1 is genuinely mid-tool-batch (making bg notices defer & retain on disk!).
				appendWorkerAssistantMsg(env, snap, provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{
						provider.ToolCallBlock{ID: "tc_w1_busy", Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 60"}`)},
					},
				})
				workerRunning <- env.actorID
				<-ctx.Done()
				workerCancelled <- env.actorID
				finishWorkerMsg(env, snap, "cancelled", "cancelled")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("coord-hardening")
		ctx := context.Background()
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
			Action: "add",
			Name:   "w1",
			Brief:  "Normal running worker",
		}); err != nil {
			t.Fatalf("add w1: %v", err)
		}
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{
			Action: "add",
			Name:   "w2",
			Brief:  "Await approval worker",
		}); err != nil {
			t.Fatalf("add w2: %v", err)
		}
		for i := 0; i < 2; i++ {
			select {
			case <-workerRunning:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for worker %d", i+1)
			}
		}
		select {
		case <-apprPending:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for w2 approval request")
		}

		sw := h.swarms.GetSwarm(coord.ID, 20)
		var w1Conv, w2Conv string
		for _, m := range sw.Members {
			if m.Name == "w1" {
				w1Conv = m.ConversationID
			}
			if m.Name == "w2" {
				w2Conv = m.ConversationID
			}
		}

		// Wait until w2 has HasPendingApproval=true on swarmActor.
		h.swarms.OnMemberApprovalState(coord.ID, w2Conv, true)
		h.waitFor(5*time.Second, "w2 approval reflected in rollup", func() bool {
			r := h.swarms.RollupForCoordinator(coord.ID)
			return r != nil && r.NeedsYou > 0
		})

		// Seed a real pending bg completion notice for w1 (while w1 is busy, notice is retained on disk)
		// to verify StopAllWorkersPreserveWorkspaces drops it via bgDropNoticesMsg.
		bgJobID := "w1-bg-notice-job"
		bgRegReply := make(chan any, 1)
		h.bg.inbox <- Envelope{Payload: bgRegisterMsg{
			Kind:      "bash",
			SessionID: w1Conv,
			Label:     "long build",
			Command:   "sleep 60",
			JobID:     bgJobID,
			Reply:     bgRegReply,
		}}
		<-bgRegReply
		h.bg.inbox <- Envelope{Payload: bgFinishMsg{JobID: bgJobID, Status: BgStatusDone, ExitCode: 0}}
		noticeFile := h.bg.noticePath(bgJobID)
		h.waitFor(5*time.Second, "bg notice file retained for busy w1", func() bool {
			_, err := os.Stat(noticeFile)
			return err == nil
		})

		// Check computeRollupLocked counts PendingWakes when worker is waiting:
		act := h.swarms.getActor(coord.ID)
		coordBefore, _ := h.swarms.MemberIdentity(coord.ID)
		w1Before, _ := h.swarms.MemberIdentity(w1Conv)

		// Stop all workers as user -> cancels both w1 (running) and w2 (awaiting approval),
		// clears HasPendingApproval, bumps coordinator LeaseEpoch, drops bg notices.
		stopped := h.swarms.StopAllWorkersPreserveWorkspaces(ctx, coord.ID, "user")
		if stopped != 2 {
			t.Fatalf("expected 2 stopped workers, got %d", stopped)
		}
		for i := 0; i < 2; i++ {
			select {
			case <-workerCancelled:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for worker %d cancellation", i+1)
			}
		}

		// Verify coordinator LeaseEpoch bumped and w2 HasPendingApproval cleared.
		coordAfter, ok := h.swarms.MemberIdentity(coord.ID)
		if !ok || coordAfter.LeaseEpoch <= coordBefore.LeaseEpoch {
			t.Fatalf("expected coordinator LeaseEpoch to bump on user stop: before=%d after=%d", coordBefore.LeaseEpoch, coordAfter.LeaseEpoch)
		}
		if h.swarms.IsLeaseCurrent(coord.ID, coord.ID, coordBefore.LeaseEpoch) && coordBefore.LeaseEpoch > 0 {
			t.Fatalf("expected old coordinator lease %d to be stale after bump to %d", coordBefore.LeaseEpoch, coordAfter.LeaseEpoch)
		}
		if h.swarms.IsLeaseCurrent(coord.ID, w1Conv, w1Before.LeaseEpoch) {
			t.Fatalf("expected old w1 lease %d to be stale after stop", w1Before.LeaseEpoch)
		}

		// Verify HasPendingApproval cleared and NeedsYou == 0.
		if r := h.swarms.RollupForCoordinator(coord.ID); r == nil || r.NeedsYou != 0 {
			t.Fatalf("expected NeedsYou==0 after stop clears HasPendingApproval, got %+v", r)
		}

		// Verify stale swarmWakeMsg sent to w1's sessionActor is rejected and starts NO turn!
		startsBefore := workerStarts.Load()
		rw1 := h.sup.route(w1Conv, false)
		ackCh := make(chan swarmWakeAck, 1)
		rw1.Inbox <- Envelope{
			SessionID: w1Conv,
			Payload: swarmWakeMsg{
				SwarmID:    coord.ID,
				WakeID:     "stale_wake_before_stop",
				LeaseEpoch: w1Before.LeaseEpoch,
				Text:       "rogue turn",
				Ack:        ackCh,
			},
		}
		select {
		case res := <-ackCh:
			if res.Accepted {
				t.Fatalf("expected stale swarmWakeMsg to be rejected, got %+v", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stale swarmWakeMsg ack")
		}
		if workerStarts.Load() != startsBefore {
			t.Fatalf("stale swarmWakeMsg must NOT start a rogue turn (starts %d -> %d)", startsBefore, workerStarts.Load())
		}

		// Verify stale onMemberTurnStart is rejected and does NOT flip w1 back to working.
		_ = sendSwarmActorBounded(act, swarmMemberTurnStartMsg{ConvID: w1Conv, LeaseEpoch: w1Before.LeaseEpoch}, 2*time.Second)
		swAfterStale := h.swarms.GetSwarm(coord.ID, 10)
		for _, m := range swAfterStale.Members {
			if m.Name == "w1" && m.RunState == swarmRunWorking {
				t.Fatalf("stale onMemberTurnStart must not flip stopped worker back to working: %+v", m)
			}
		}

		// Verify bg notice for w1 was dropped.
		h.waitFor(5*time.Second, "bg notice file dropped on worker stop", func() bool {
			_, err := os.Stat(noticeFile)
			return os.IsNotExist(err)
		})

		// Verify computeRollupLocked counts PendingWakes when worker is parked/waiting:
		// Put w1 into waiting + add a PendingWake for w1 under parkingLease so it doesn't flush immediately.
		postReply := make(chan swarmTryParkOutcome, 1)
		if err := sendSwarmActor(act, swarmTryParkMsg{MemberConvID: w1Conv, Reply: postReply}); err != nil {
			t.Fatal(err)
		}
		<-postReply
		if _, err := h.swarms.PostBoardMessage(ctx, coord.ID, 0, tools.SwarmPostRequest{Text: "@w1 please check"}); err != nil {
			t.Fatalf("post @w1: %v", err)
		}
		if r := h.swarms.RollupForCoordinator(coord.ID); r == nil || r.Working < 1 {
			t.Fatalf("expected RollupForCoordinator.Working >= 1 while w1 has PendingWake during parkingLease, got %+v", r)
		}
	})

	t.Run("stopping_swarm_worker_cascades_to_transitive_helpers_preserving_workspaces", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		started := make(chan string, 8)
		cancelled := make(chan string, 8)

		h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind == SessionKindSwarmWorker {
				started <- env.actorID
				<-ctx.Done()
				cancelled <- env.actorID
				finishWorkerMsg(env, snap, "cancelled", "cancelled")
				return
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("coord-helper-cascade")
		ctx := context.Background()
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "add", Name: "builder", Brief: "Root worker"}); err != nil {
			t.Fatalf("add builder: %v", err)
		}
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "add", Name: "peer", Brief: "Unrelated peer"}); err != nil {
			t.Fatalf("add peer: %v", err)
		}
		for i := 0; i < 2; i++ {
			<-started
		}
		sw := h.swarms.GetSwarm(coord.ID, 20)
		convByName := map[string]string{}
		for _, m := range sw.Members {
			convByName[m.Name] = m.ConversationID
		}

		// builder spawns helper1 -> helper1 spawns helper2 (transitive chain).
		if _, err := h.swarms.SwarmAction(ctx, convByName["builder"], 0, tools.SwarmToolRequest{Action: "add", Name: "helper1", Brief: "Level 1 helper"}); err != nil {
			t.Fatalf("add helper1: %v", err)
		}
		<-started
		sw = h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range sw.Members {
			convByName[m.Name] = m.ConversationID
		}
		if _, err := h.swarms.SwarmAction(ctx, convByName["helper1"], 0, tools.SwarmToolRequest{Action: "add", Name: "helper2", Brief: "Level 2 helper"}); err != nil {
			t.Fatalf("add helper2: %v", err)
		}
		<-started
		sw = h.swarms.GetSwarm(coord.ID, 20)
		for _, m := range sw.Members {
			convByName[m.Name] = m.ConversationID
		}

		// User clicks Stop on builder -> builder, helper1, helper2 MUST all cancel (preserved, NOT killed), while peer stays working!
		rb := h.sup.route(convByName["builder"], false)
		rb.Control <- cancelTurnMsg{Reason: "user"}

		gotCancelled := map[string]bool{}
		for len(gotCancelled) < 3 {
			select {
			case id := <-cancelled:
				gotCancelled[id] = true
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for builder+helper1+helper2 to cancel; got %v", gotCancelled)
			}
		}
		if gotCancelled[convByName["peer"]] {
			t.Fatal("unrelated peer worker must NOT be cancelled when stopping builder")
		}
		h.waitFor(5*time.Second, "helper1 and helper2 marked stopped not killed while peer stays working", func() bool {
			cur := h.swarms.GetSwarm(coord.ID, 20)
			byName := map[string]SwarmMember{}
			for _, m := range cur.Members {
				byName[m.Name] = m
			}
			return !byName["helper1"].Killed && byName["helper1"].RunState == swarmRunStopped &&
				!byName["helper2"].Killed && byName["helper2"].RunState == swarmRunStopped &&
				!byName["peer"].Killed && byName["peer"].RunState == swarmRunWorking
		})
	})

	t.Run("coordinator_nudge_and_model_switch_use_finish_entire_request_not_swarm_wait", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		var lastCoordResume atomic.Value
		h := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
			if snap.sessionKind != SessionKindSwarmWorker && strings.Contains(snap.prompt, "You switched to the model") {
				lastCoordResume.Store(snap.prompt)
			}
			finishWorkerMsg(env, snap, "", "")
		})

		coord := h.createCoordinator("coord-nudge-text")
		ctx := context.Background()
		if _, err := h.swarms.SwarmAction(ctx, coord.ID, 1, tools.SwarmToolRequest{Action: "add", Name: "w1", Brief: "Do work"}); err != nil {
			t.Fatalf("add w1: %v", err)
		}
		sw := h.swarms.GetSwarm(coord.ID, 20)
		var w1Conv string
		for _, m := range sw.Members {
			if m.Name == "w1" {
				w1Conv = m.ConversationID
			}
		}
		// Worker mentions @coordinator while coordinator hasn't read the post yet -> onTryPark nudge!
		if _, err := h.swarms.PostBoardMessage(ctx, w1Conv, 0, tools.SwarmPostRequest{Text: "@coordinator ready for review"}); err != nil {
			t.Fatalf("post @coordinator: %v", err)
		}
		act := h.swarms.getActor(coord.ID)
		reply := make(chan swarmTryParkOutcome, 1)
		if err := sendSwarmActor(act, swarmTryParkMsg{MemberConvID: coord.ID, Reply: reply}); err != nil {
			t.Fatal(err)
		}
		out := <-reply
		if !out.Blocked {
			t.Fatal("expected coordinator TryPark to block on unread @coordinator mention")
		}
		if !strings.Contains(out.Nudge, "finish_entire_request") || strings.Contains(out.Nudge, "wait for messages") {
			t.Fatalf("expected coordinator TryPark nudge to instruct finish_entire_request (not wait for messages), got %q", out.Nudge)
		}

		// Park coordinator into waiting state before switching its model from client.
		h.swarms.OnMemberTurnFinished(coord.ID, coord.ID, 0, true, "", "", "", "Standing by.")
		h.waitFor(5*time.Second, "coordinator parked in waiting state", func() bool {
			cur := h.swarms.GetSwarm(coord.ID, 10)
			for _, m := range cur.Members {
				if m.Role == swarmRoleCoordinator {
					return m.RunState == swarmRunWaiting
				}
			}
			return false
		})

		// Client model switch on coordinator -> resume prompt must instruct finish_entire_request, not "call swarm_wait"!
		if err := h.swarms.SwitchModelFromClient(ctx, coord.ID, swarmRoleCoordinator, "claude-test-v2"); err != nil {
			t.Fatalf("SwitchModelFromClient coordinator: %v", err)
		}
		h.waitFor(5*time.Second, "coordinator receives model switch resume prompt", func() bool {
			v, _ := lastCoordResume.Load().(string)
			return v != ""
		})
		gotPrompt, _ := lastCoordResume.Load().(string)
		if !strings.Contains(gotPrompt, "finish_entire_request") || strings.Contains(gotPrompt, "otherwise call swarm_wait") {
			t.Fatalf("expected coordinator model switch resume prompt to instruct finish_entire_request, got %q", gotPrompt)
		}
	})
}

func TestFinishBlockWarningAllowsParkingWithActiveSwarmOrSubagents(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	hold := make(chan struct{})
	var closeOnce sync.Once
	defer closeOnce.Do(func() { close(hold) })

	// 1. No active children + open todo -> blocked!
	openList := []tools.TodoItem{{ID: "t1", Text: "Finish feature", Status: "in_progress"}}
	solo := &turnBridge{
		env:   workerEnv{actorID: "solo-1"},
		todos: openList,
	}
	if warn := solo.finishBlockWarning(); warn == "" {
		t.Fatal("expected finishBlockWarning to block when open todos exist and no children are active")
	}

	// 2. Active Swarm worker + open todo -> allowed ("")!
	workerStarted := make(chan struct{}, 1)
	swH := newSwarmTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSwarmWorker {
			select {
			case workerStarted <- struct{}{}:
			default:
			}
			select {
			case <-hold:
			case <-ctx.Done():
			}
		}
		finishWorkerMsg(env, snap, "", "")
	})
	coord := swH.createCoordinator("coord-todo-park")
	if _, err := swH.swarms.SwarmAction(context.Background(), coord.ID, 1, tools.SwarmToolRequest{
		Action: "add",
		Name:   "builder",
		Brief:  "Work on feature",
	}); err != nil {
		t.Fatalf("add builder: %v", err)
	}
	<-workerStarted
	swBridge := &turnBridge{
		env:   workerEnv{actorID: coord.ID, swarms: swH.swarms},
		todos: openList,
	}
	if warn := swBridge.finishBlockWarning(); warn != "" {
		t.Fatalf("expected finishBlockWarning to allow parking while Swarm worker is active, got %q", warn)
	}

	// 3. Active subagent + open todo -> allowed ("")!
	subStarted := make(chan struct{}, 1)
	subH := newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		if snap.sessionKind == SessionKindSubagent {
			select {
			case subStarted <- struct{}{}:
			default:
			}
			select {
			case <-hold:
			case <-ctx.Done():
			}
		}
		finishWorkerMsg(env, snap, "", "")
	})
	parent := subH.createParentSession("parent-todo-park", "auto", nil)
	if _, err := subH.subagents.InvokeSubagent(context.Background(), parent.ID, tools.SubagentSpawnRequest{
		Role:   "Helper",
		Prompt: "Work on todo",
	}); err != nil {
		t.Fatalf("invoke subagent: %v", err)
	}
	<-subStarted
	subBridge := &turnBridge{
		env:   workerEnv{actorID: parent.ID, subagents: subH.subagents},
		todos: openList,
	}
	if warn := subBridge.finishBlockWarning(); warn != "" {
		t.Fatalf("expected finishBlockWarning to allow parking while subagent is running, got %q", warn)
	}

	// 4. Completion tool descriptions match updated Swarm and Build guidance.
	swarmDesc := (&tools.FinishEntireRequestTool{Mode: "swarm"}).Description()
	if !strings.Contains(swarmDesc, "1-paragraph") || !strings.Contains(swarmDesc, "zero tokens") {
		t.Fatalf("expected swarm FinishEntireRequestTool description to mention mid-swarm 1-paragraph progress updates & zero tokens, got %q", swarmDesc)
	}
	buildDesc := (&tools.FinishEntireRequestTool{Mode: "build"}).Description()
	if !strings.Contains(buildDesc, "subagents") {
		t.Fatalf("expected default FinishEntireRequestTool description to allow concise progress updates while subagents run, got %q", buildDesc)
	}
}

func TestSubagentHardeningDropOutboxTerminalGuardSummaryStepAndMessageHint(t *testing.T) {
	t.Parallel()

	// 1. compactSubagentStepSummary handles "checkpoint" (status) cleanly.
	gotCheckpoint := compactSubagentStepSummary("checkpoint", json.RawMessage(`{"status":"\n  Migrated checkpoint tool and running integration tests.\nSecond line ignored."}`))
	if gotCheckpoint != "Migrated checkpoint tool and running integration tests." {
		t.Fatalf("compactSubagentStepSummary(checkpoint) = %q", gotCheckpoint)
	}
	if fallback := compactSubagentStepSummary("checkpoint", json.RawMessage(`{"status":"   "}`)); fallback != "Progress checkpoint" {
		t.Fatalf("compactSubagentStepSummary(checkpoint empty) = %q, want Progress checkpoint", fallback)
	}

	// 2. formatSubagentDeliveryText for Kind="message" includes finish_entire_request 1-paragraph progress hint.
	msgText := formatSubagentDeliveryText(subagentOutboxEntry{
		Kind:           "message",
		ChildSessionID: "sub-123",
		Role:           "Analyst",
		Agent:          "subagent_general",
		Status:         "running",
		Summary:        "Found root cause",
	})
	if !strings.Contains(msgText, "finish_entire_request") || !strings.Contains(msgText, "1-paragraph progress update") {
		t.Fatalf("expected <subagent_message> delivery text to include finish_entire_request 1-paragraph hint, got %q", msgText)
	}

	// 3. CancelSubagent + onTurnFinish must NOT overwrite already-terminal "done" child while still cancelling active grandchild;
	//    and user Stop MUST drop queued parent outbox even when Running == 0!
	workDir := t.TempDir()
	grandStarted := make(chan struct{}, 1)
	grandCancelled := make(chan struct{}, 1)
	dropParentWoken := atomic.Int32{}

	var h *subagentTestHarness
	h = newSubagentTestHarness(t, workDir, func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		switch {
		case strings.Contains(snap.prompt, "Spawn grandchild"):
			if _, err := h.subagents.InvokeSubagent(ctx, env.actorID, tools.SubagentSpawnRequest{
				Role:   "GrandChild",
				Prompt: "Long grandchild",
			}); err != nil {
				finishWorkerMsg(env, snap, err.Error(), "error")
				return
			}
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Child completed its slice"}},
			})
			finishWorkerMsg(env, snap, "", "")
		case strings.Contains(snap.prompt, "Long grandchild"):
			grandStarted <- struct{}{}
			<-ctx.Done()
			grandCancelled <- struct{}{}
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
		case strings.Contains(snap.prompt, "Quick done child"):
			appendWorkerAssistantMsg(env, snap, provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "Quick summary preserved"}},
			})
			finishWorkerMsg(env, snap, "", "")
		default:
			if env.actorID == "parent-drop-outbox" && strings.Contains(snap.prompt, "<subagent_result") {
				dropParentWoken.Add(1)
			}
			finishWorkerMsg(env, snap, "", "")
		}
	})

	parent := h.createParentSession("parent-sub-hardening", "auto", nil)
	quickRes, err := h.subagents.InvokeSubagent(context.Background(), parent.ID, tools.SubagentSpawnRequest{
		Role:   "QuickWorker",
		Prompt: "Quick done child",
	})
	if err != nil {
		t.Fatalf("spawn quick child: %v", err)
	}
	quickID := quickRes.SessionID

	getChildInfo := func(id string) (SubagentInfo, bool) {
		snap := h.subagents.snapshot()
		if snap == nil {
			return SubagentInfo{}, false
		}
		info, ok := snap.byChild[id]
		return info, ok
	}

	// Wait for QuickWorker to reach "done" with preserved summary.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if info, ok := getChildInfo(quickID); ok && info.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	infoBefore, ok := getChildInfo(quickID)
	if !ok || infoBefore.Status != "done" || infoBefore.Summary != "Quick summary preserved" {
		t.Fatalf("expected QuickWorker done with summary, got %+v", infoBefore)
	}

	// Racing OnChildTurnFinished("cancelled", "") and CancelSubagent MUST NOT overwrite done status or summary!
	h.subagents.OnChildTurnFinished(quickID, "cancelled", "", "", true)
	if err := h.subagents.CancelSubagent(context.Background(), parent.ID, quickID, false, true); err != nil {
		t.Fatalf("CancelSubagent on done child: %v", err)
	}
	// Barrier via DropParentOutbox so actor inbox processed the above messages.
	h.subagents.DropParentOutbox(parent.ID)
	infoAfter, _ := getChildInfo(quickID)
	if infoAfter.Status != "done" || infoAfter.Summary != "Quick summary preserved" {
		t.Fatalf("already-terminal child was overwritten! got status=%q summary=%q", infoAfter.Status, infoAfter.Summary)
	}

	// Verify DropParentOutbox clears queued outbox entries and disk file even when Running == 0.
	pDrop := h.createParentSession("parent-drop-outbox", "auto", nil)
	outboxFile := h.subagents.outboxPath(pDrop.ID)
	if err := os.MkdirAll(filepath.Dir(outboxFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outboxFile, []byte(`[{"id":"stale_notice_1","kind":"result","childSessionId":"`+quickID+`","parentSessionId":"`+pDrop.ID+`","status":"done","summary":"Stale result"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	// User Stop on idle parent (Running == 0) MUST still call DropParentOutbox and remove outbox!
	rp := h.sup.route(pDrop.ID, false)
	rp.Control <- cancelTurnMsg{Reason: "user"}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(outboxFile); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(outboxFile); !os.IsNotExist(err) {
		t.Fatalf("expected user Stop to drop parent subagent outbox file even when Running==0, stat err=%v", err)
	}
	if dropParentWoken.Load() != 0 {
		t.Fatalf("expected stopped parent never to wake from dropped outbox, got wakes=%d", dropParentWoken.Load())
	}

	// Verify cancelling a child with a running grandchild cancels the grandchild!
	cRes, err := h.subagents.InvokeSubagent(context.Background(), parent.ID, tools.SubagentSpawnRequest{
		Role:   "MidWorker",
		Prompt: "Spawn grandchild",
	})
	if err != nil {
		t.Fatalf("spawn mid child: %v", err)
	}
	midID := cRes.SessionID
	select {
	case <-grandStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for grandchild to start")
	}
	if err := h.subagents.CancelSubagent(context.Background(), parent.ID, midID, false, true); err != nil {
		t.Fatalf("CancelSubagent mid: %v", err)
	}
	select {
	case <-grandCancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for grandchild cancellation")
	}
}

func TestSwarmUserStopClearsPendingWakesAndDoesNotResurrect(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	swSup := newSwarmSupervisor(dataDir, nil, nil, nil)
	coordID := "swarm-stop-coord"
	workerID := "swarm-stop-worker"

	diskState := &swarmDiskState{
		Version:              1,
		SwarmID:              coordID,
		CoordinatorSessionID: coordID,
		Title:                "Stop Race Swarm",
		Phase:                swarmPhaseOpen,
		NextSeq:              2,
		Members: map[string]*swarmMemberState{
			swarmRoleCoordinator: {
				SwarmMember: SwarmMember{
					Name:           swarmRoleCoordinator,
					ConversationID: coordID,
					Role:           swarmRoleCoordinator,
					RunState:       swarmRunWorking,
					WakeMode:       swarmWakeWorking,
				},
				LeaseEpoch: 3,
				LeaseUntil: time.Now().Add(time.Minute).UnixMilli(),
			},
			"builder": {
				SwarmMember: SwarmMember{
					Name:           "builder",
					ConversationID: workerID,
					Role:           swarmRoleWorker,
					RunState:       swarmRunWorking,
					WakeMode:       swarmWakeWorking,
				},
				LeaseEpoch: 2,
				LeaseUntil: time.Now().Add(time.Minute).UnixMilli(),
			},
		},
		PendingWakes: []swarmWakeOutboxEntry{
			{ID: "wake-coord-1", Member: swarmRoleCoordinator, TriggerSeq: 2, Kind: "board", Text: "board post"},
			{ID: "wake-builder-1", Member: "builder", TriggerSeq: 2, Kind: "board", Text: "@builder go"},
		},
	}

	act := newSwarmActor(swSup, swSup.rootDir(), diskState, nil, nil)

	// 1. Worker cancelled by user/swarm_stopped drops its own pending wake and stays stopped (no flush resurrection).
	act.onMemberTurnFinish(swarmMemberTurnFinishMsg{
		ConvID:       workerID,
		LeaseEpoch:   2,
		OK:           false,
		CancelReason: "swarm_stopped",
	})
	if got := act.state.Members["builder"].RunState; got != swarmRunStopped {
		t.Fatalf("builder RunState=%q, want %q", got, swarmRunStopped)
	}
	for _, w := range act.state.PendingWakes {
		if w.Member == "builder" {
			t.Fatalf("expected builder pending wake dropped on cancel, still found %+v", w)
		}
	}
	if len(act.state.PendingWakes) != 1 || act.state.PendingWakes[0].Member != swarmRoleCoordinator {
		t.Fatalf("expected coordinator wake preserved until coordinator stops, got %+v", act.state.PendingWakes)
	}

	// 2. Coordinator cancelled by user drops ALL remaining pending wakes and stays stopped.
	act.state.PendingWakes = append(act.state.PendingWakes, swarmWakeOutboxEntry{
		ID: "wake-builder-2", Member: "builder", TriggerSeq: 3, Kind: "board", Text: "@builder retry",
	})
	act.onMemberTurnFinish(swarmMemberTurnFinishMsg{
		ConvID:       coordID,
		LeaseEpoch:   3,
		OK:           false,
		CancelReason: "user",
	})
	if got := act.state.Members[swarmRoleCoordinator].RunState; got != swarmRunStopped {
		t.Fatalf("coordinator RunState=%q, want %q", got, swarmRunStopped)
	}
	if len(act.state.PendingWakes) != 0 {
		t.Fatalf("expected all PendingWakes cleared on coordinator user stop, got %+v", act.state.PendingWakes)
	}
}
