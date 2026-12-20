package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// Regression for Finding 7a: if gatewayModel failed/timed out at turn start
// (leaving ContextWindow == 0), refreshFromActor must retry gatewayModel even
// when rf.model == curInfo.ID (throttled at most once every 30s) so autoCompact
// and anthropic.go's max_tokens clamp self-heal mid-turn.
func TestRefreshFromActorSelfHealsZeroContextWindowWithThrottle(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/indirect-code/models" {
			http.NotFound(w, r)
			return
		}
		n := hits.Add(1)
		if n == 1 {
			// Simulate transient gateway failure at turn start.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{
					"id":                "deepseek-flash",
					"context_length":    524288,
					"max_output_length": 65536,
					"reasoning_parameters": map[string]any{
						"efforts": []string{"low", "high", "xhigh", "max"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	inbox := make(chan Envelope, 8)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case env := <-inbox:
				if m, ok := env.Payload.(workerRefreshMsg); ok {
					m.Reply <- workerRefreshResult{
						model:   "deepseek-flash",
						options: SessionOptions{Mode: "agentic", Effort: "high", Access: "full"},
					}
				}
			}
		}
	}()

	cfg := DaemonConfig{
		HostID:      "h1",
		GatewayURL:  srv.URL,
		DaemonToken: "tok",
		APIKey:      "key",
	}
	initModel := gatewayModel(context.Background(), cfg.GatewayURL, cfg.DaemonToken, "deepseek-flash")
	if initModel.ContextWindow != 0 {
		t.Fatalf("expected initial failed gatewayModel ContextWindow=0, got %d", initModel.ContextWindow)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 initial gatewayModel hit, got %d", hits.Load())
	}

	w := &turnBridge{
		env: workerEnv{
			actorID: "sess_self_heal",
			inbox:   inbox,
			done:    done,
		},
		snap: workerSnapshot{
			gen:     1,
			model:   "deepseek-flash",
			options: SessionOptions{Mode: "agentic", Effort: "high", Access: "full"},
		},
		cfg:        cfg,
		ctx:        context.Background(),
		modelInfo:  initModel,
		modelToUse: initModel.ID,
		nowFunc:    getNow,
		reg:        core.NewRegistry(),
	}
	w.noteModelFetch()
	w.agent = core.NewAgent(provider.NewGatewayAnthropic("key", gatewayAPIBase(cfg.GatewayURL), initModel), initModel.ID, "sys", w.reg)

	// 1. At t0 + 10s (< 30s throttle): must NOT retry gatewayModel yet.
	advance(10 * time.Second)
	if err := w.refreshFromActor(context.Background(), false); err != nil {
		t.Fatalf("refreshFromActor (throttled): %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected throttled refresh to skip gatewayModel (hits=%d want 1)", hits.Load())
	}
	if cur, _ := w.curModel(); cur.ContextWindow != 0 {
		t.Fatalf("expected ContextWindow still 0 while throttled, got %d", cur.ContextWindow)
	}

	// 2. At t0 + 31s (>= 30s throttle): must retry gatewayModel even though rf.model == curInfo.ID and self-heal!
	advance(21 * time.Second)
	if err := w.refreshFromActor(context.Background(), false); err != nil {
		t.Fatalf("refreshFromActor (self-heal): %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected retry hit after 30s throttle, got %d", hits.Load())
	}
	cur, _ := w.curModel()
	if cur.ContextWindow != 524288 {
		t.Fatalf("expected self-healed ContextWindow=524288, got %d", cur.ContextWindow)
	}
	if w.agent.EffectiveContextWindow(cur.ContextWindow) != 524288 {
		t.Fatalf("expected agent EffectiveContextWindow=524288, got %d", w.agent.EffectiveContextWindow(cur.ContextWindow))
	}
	if w.agent.MaxTokens != DefaultReasoningOutputTokenMax {
		t.Fatalf("expected MaxTokens=%d after self-heal, got %d", DefaultReasoningOutputTokenMax, w.agent.MaxTokens)
	}

	// 3. Once ContextWindow > 0, subsequent refreshes (even > 30s later) must NOT re-query gatewayModel.
	advance(60 * time.Second)
	if err := w.refreshFromActor(context.Background(), false); err != nil {
		t.Fatalf("refreshFromActor (post-heal): %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected no extra gatewayModel hits after self-heal, got %d", hits.Load())
	}
}

type failIfCalledClient struct {
	calls atomic.Int32
}

func (c *failIfCalledClient) Name() string { return "anthropic" }

func (c *failIfCalledClient) Stream(context.Context, provider.Request) (<-chan provider.Event, error) {
	c.calls.Add(1)
	return nil, errors.New("client should not be called when persistErr aborts refresh")
}

// Regression for Finding 7e: when a.persistErr != nil blocks workerRefreshMsg,
// refreshFromActor must return an explicit storage error (NOT bare context.Canceled
// while w.ctx.Err() == nil) and PersistentTurns must terminate cleanly without
// spinning in infinite retry backoff on BOTH AutoCompact and BeforeRequest paths.
func TestPersistErrOnRefreshTerminatesPersistentTurnsWithoutRetrySpin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		autoCompactThreshold int
	}{
		{name: "auto_compact_path", autoCompactThreshold: 80},
		{name: "before_request_path", autoCompactThreshold: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &SessionRecord{
				ID:      "sess_persist_err_" + tc.name,
				CWD:     t.TempDir(),
				Title:   "Persist Err Test",
				Model:   "deepseek-flash",
				Status:  "running",
				Options: SessionOptions{Mode: "agentic", Effort: "high", Access: "full"},
				TurnSeq: 1,
			}
			// Use a no-op worker launcher and drive the actor directly with persistErr set.
			act, _, _, stop := newTestActor(t, rec, func(workerSnapshot, workerEnv, context.Context) {})
			defer stop()

			diskErr := errors.New("ENOSPC: disk full")
			setDone := make(chan struct{})
			act.inbox <- Envelope{Payload: hookMsg{fnActor: func(a *sessionActor) {
				a.state = stateRunning
				a.gen = 1
				a.persistErr = diskErr
				close(setDone)
			}}}
			<-setDone

			parentCtx := context.Background()
			turnCtx, cancelTurn := context.WithCancel(parentCtx)
			defer cancelTurn()

			client := &failIfCalledClient{}
			cfg := DaemonConfig{
				HostID: "h1",
				Settings: HarnessSettings{
					AutoCompactThreshold: tc.autoCompactThreshold,
				},
			}
			w := &turnBridge{
				env: workerEnv{
					actorID: rec.ID,
					inbox:   act.inbox,
					done:    act.done,
				},
				snap: workerSnapshot{
					gen:     1,
					epoch:   act.epoch,
					model:   rec.Model,
					options: rec.Options,
				},
				cfg:        cfg,
				ctx:        parentCtx,
				turnCancel: cancelTurn,
				modelInfo:  provider.Model{ID: rec.Model, ContextWindow: 524288, MaxOutput: 65536},
				modelToUse: rec.Model,
				reg:        core.NewRegistry(),
			}
			w.agent = core.NewAgent(client, rec.Model, "sys", w.reg)
			w.agent.PersistentTurns = true
			w.agent.RetrySchedule = []time.Duration{5 * time.Millisecond}
			w.agent.BeforeRequest = w.beforeRequest
			w.agent.AutoCompact = w.autoCompact

			var retries atomic.Int32
			doneCh := make(chan error, 1)
			go func() {
				err := w.agent.PromptWithMeta(turnCtx, "hello", nil, nil, func(ev core.AgentEvent) {
					if _, ok := ev.(core.EvRetry); ok {
						retries.Add(1)
					}
				})
				if fatal := w.fatalTurnErr(); fatal != nil {
					err = fatal
				}
				doneCh <- err
			}()

			select {
			case err := <-doneCh:
				if err == nil {
					t.Fatal("expected non-nil storage error")
				}
				if errors.Is(err, context.Canceled) {
					t.Fatalf("persistErr must NOT surface as bare context.Canceled: %v", err)
				}
				if !strings.Contains(err.Error(), "ENOSPC: disk full") {
					t.Fatalf("expected explicit persistErr message, got: %v", err)
				}
				if parentCtx.Err() != nil {
					t.Fatalf("parent worker ctx must remain uncancelled, got: %v", parentCtx.Err())
				}
				if retries.Load() != 0 {
					t.Fatalf("PersistentTurns must not retry on persistErr (got %d EvRetry events)", retries.Load())
				}
				if client.calls.Load() != 0 {
					t.Fatalf("provider client must not be invoked after persistErr refresh failure (got %d calls)", client.calls.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("PersistentTurns spun in infinite retry backoff on persistErr!")
			}
		})
	}
}
