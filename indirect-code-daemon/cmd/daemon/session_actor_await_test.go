package main

import (
	"context"
	"testing"
	"time"
)

// driveAwait puts the actor into awaiting* by simulating what the worker
// does: it must run on the actor goroutine, so we send a test-only message.
type testEnterAwaitMsg struct {
	kind        string
	id          string
	recommended [][]string
}

func TestApprovalTimeoutAutoDeniesToolAndContinuesTurn(t *testing.T) {
	t.Parallel()
	rec := newTestRecord("s4")
	dir := t.TempDir()
	store := newDiskStore(dir)
	wsCh := make(chan any, 64)
	act := newSessionActor(rec.ID, rec, store, func(ev any) { wsCh <- ev }, nil, nil)
	release := make(chan struct{})
	act.startWorker = func(snap workerSnapshot, env workerEnv, ctx context.Context) {
		select {
		case <-release:
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen}, Epoch: snap.epoch}
		case <-ctx.Done():
			env.inbox <- Envelope{Payload: workerFinishedMsg{gen: snap.gen, cancelled: true}, Epoch: snap.epoch}
		}
	}
	// startWorker assigned before run: happens-before via goroutine start.
	go act.run()
	defer func() { act.control <- shutdownMsg{}; <-act.done }()

	r1 := make(chan any, 1)
	act.inbox <- Envelope{Payload: userPromptMsg{Text: "run", Reply: r1}}
	if res := (<-r1).(promptResult); !res.Accepted {
		t.Fatalf("not accepted: %+v", res)
	}
	// Enter awaitingApproval with a registered waiter and fast timer.
	waiterCh := make(chan approvalOutcome, 1)
	entered := make(chan string, 1)
	act.inbox <- Envelope{Payload: hookMsg{fn: func() {
		act.approvalWaiters["ap1"] = waiterCh
		act.enterAwait("approval", "ap1", nil)
		act.pending.timer.Stop()
		act.pending.timer = time.AfterFunc(50*time.Millisecond, func() {
			select {
			case act.inbox <- Envelope{Payload: stateTimeoutMsg{ID: "ap1"}}:
			default:
				select {
				case act.control <- stateTimeoutMsg{ID: "ap1"}:
				default:
				}
			}
		})
		entered <- act.pending.id
	}}}
	if id := <-entered; id != "ap1" {
		t.Fatalf("no await entered")
	}
	// Worker must receive an automatic denial (NOT cancellation/stale) so the turn continues.
	select {
	case out := <-waiterCh:
		if out.stale || out.approved || out.decision != "deny" {
			t.Fatalf("expected non-stale auto-deny outcome, got %+v", out)
		}
		if out.reason == "" {
			t.Fatalf("expected non-empty auto-deny reason on approval timeout")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("approval timeout did not wake waiter with automatic denial")
	}
	// Actor must be back in stateRunning (turn NOT canceled).
	repCh := make(chan any, 1)
	act.control <- watchdogPingMsg{Reply: repCh}
	if rep := (<-repCh).(watchdogReport); rep.State != stateRunning {
		t.Fatalf("expected stateRunning after approval timeout auto-deny, got %s", rep.State)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		repCh := make(chan any, 1)
		act.control <- watchdogPingMsg{Reply: repCh}
		if rep := (<-repCh).(watchdogReport); rep.State == stateIdle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not finish cleanly after release")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Verify system_notice and approval_resolved(approved:false, decision:"deny") were emitted.
	foundNotice := false
	foundResolved := false
	timeout := time.After(2 * time.Second)
	for !(foundNotice && foundResolved) {
		select {
		case ev := <-wsCh:
			if m, ok := ev.(map[string]any); ok {
				if m["type"] == "system_notice" {
					foundNotice = true
				}
				if m["type"] == "approval_resolved" && m["callId"] == "ap1" && m["approved"] == false && m["decision"] == "deny" {
					foundResolved = true
				}
			}
		case <-timeout:
			t.Fatalf("missing timeout events: notice=%v resolved=%v", foundNotice, foundResolved)
		}
	}
}

// testHookMsg runs fn on the actor goroutine (test only).
type testHookMsg struct {
	fn func()
}
