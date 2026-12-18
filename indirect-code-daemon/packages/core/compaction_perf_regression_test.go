package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

func makeLargeTestImage(name string, rawBytes int) provider.ImageBlock {
	data := bytes.Repeat([]byte(name+"!"), rawBytes/len(name+"!")+1)[:rawBytes]
	img := provider.ImageBlock{
		MimeType:   "image/png",
		Data:       data,
		ByteLen:    len(data),
		SourcePath: name,
		Width:      1568,
		Height:     882,
		OrigWidth:  1920,
		OrigHeight: 1080,
	}
	img.SHA256 = provider.ImageKey(img)
	return img
}

// Fix #1: Tier-2 rollup NEVER warm-forks the live prefix, always uses standalone
// runSummarizer with MaxTokens=8192 (clamped to Agent.MaxTokens if smaller), and
// runs 1 concise retry on StopLength before falling back mechanically.
func TestTier2RollupNeverWarmForksRetriesConciselyAndUses8192MaxTokens(t *testing.T) {
	var (
		mu             sync.Mutex
		warmReqs       []provider.Request
		standaloneReqs []provider.Request
		tier2Attempt   int
	)
	client := &scriptedEventClient{
		handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
			isWarm := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Meta["compaction"] == "summarizer_fork"
			mu.Lock()
			if isWarm {
				warmReqs = append(warmReqs, req)
				mu.Unlock()
				return []provider.Event{
					provider.EventStart{Provider: "anthropic", Model: req.Model},
					provider.EventTextDelta{Delta: "## Goal\n- Compacted Tier-1 b9."},
					provider.EventUsage{Usage: provider.Usage{InputTokens: 200, OutputTokens: 30}},
					provider.EventDone{Stop: provider.StopEnd},
				}, nil
			}
			standaloneReqs = append(standaloneReqs, req)
			tier2Attempt++
			attempt := tier2Attempt
			mu.Unlock()

			if attempt == 1 {
				// Simulate StopLength truncation on first Tier-2 standalone call.
				return []provider.Event{
					provider.EventStart{Provider: "anthropic", Model: req.Model},
					provider.EventTextDelta{Delta: "## Goal\n- Truncated Tier-2..."},
					provider.EventUsage{Usage: provider.Usage{InputTokens: 150, OutputTokens: 100}},
					provider.EventDone{Stop: provider.StopLength},
				}, nil
			}
			return []provider.Event{
				provider.EventStart{Provider: "anthropic", Model: req.Model},
				provider.EventTextDelta{Delta: "## Goal\n- Concise consolidated Tier-2 summary after StopLength retry."},
				provider.EventUsage{Usage: provider.Usage{InputTokens: 160, OutputTokens: 60}},
				provider.EventDone{Stop: provider.StopEnd},
			}, nil
		},
	}

	reg := NewRegistry(stubLSMTool{name: "read"})
	a := NewAgent(client, "deepseek-flash", "You are Indirect Code.", reg)
	a.Reasoning = "high"
	a.MaxTokens = 64000
	a.SessionID = "sess-tier2-standalone"

	// 8 existing Tier-1 blocks covering [0, 16) plus 6 unfolded messages [16, 22),
	// with live screenshots in the kept tail so any accidental Tier-2 warm-fork
	// would upload the full live prefix + images.
	var msgs []provider.Message
	for i := 0; i < 9; i++ {
		msgs = append(msgs,
			textMsg(provider.RoleUser, fmt.Sprintf("era %d user", i)),
			textMsg(provider.RoleAssistant, fmt.Sprintf("era %d assistant", i)),
		)
	}
	msgs = append(msgs,
		provider.Message{Role: provider.RoleUser, Content: []provider.Content{
			provider.TextBlock{Text: "kept screenshot"},
			makeLargeTestImage("tail.png", 16*1024),
		}},
		textMsg(provider.RoleAssistant, "kept reply"),
		textMsg(provider.RoleUser, "latest prompt"),
		textMsg(provider.RoleAssistant, "latest reply"),
	)
	a.SetMessages(msgs)

	var seedBlocks []FoldBlock
	for i := 0; i < 8; i++ {
		blk := FoldBlock{
			ID:        fmt.Sprintf("b%d", i+1),
			Tier:      1,
			StartIdx:  i * 2,
			EndIdx:    (i + 1) * 2,
			Topic:     fmt.Sprintf("Topic %d", i+1),
			Summary:   fmt.Sprintf("## Goal\n- Era %d work %s", i+1, strings.Repeat("details ", 40)),
			RawTokens: 5000,
			CreatedAt: int64(1000 + i),
		}
		blk.BlockTokens = estimateFoldBlockTokens(blk)
		seedBlocks = append(seedBlocks, blk)
	}
	seed := &CompactionState{Blocks: seedBlocks, NextBlockSeq: 8, Count: 8}
	seed.SyncMirrors()
	a.SeedCompactionState(seed)

	// Fold [16, 18) into b9 (1 Tier-1 span -> warm-fork), triggering Tier-2 merge of b1..b4 -> b10.
	if _, err := a.Compact(context.Background(), 4, nil); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	mu.Lock()
	gotWarm := len(warmReqs)
	gotStandalone := append([]provider.Request(nil), standaloneReqs...)
	mu.Unlock()

	if gotWarm != 1 {
		t.Fatalf("expected exactly 1 warm-fork call (for Tier-1 b9 ONLY, 0 for Tier-2), got %d", gotWarm)
	}
	if len(gotStandalone) != 2 {
		t.Fatalf("expected 2 standalone calls for Tier-2 (initial StopLength + concise retry), got %d", len(gotStandalone))
	}
	for i, req := range gotStandalone {
		if req.System != SummarizationSystemPrompt {
			t.Fatalf("Tier-2 call %d did not use standalone SummarizationSystemPrompt", i)
		}
		if req.Reasoning != "low" {
			t.Fatalf("Tier-2 call %d Reasoning = %q, want %q (bounded low reasoning for reasoning-enabled session)", i, req.Reasoning, "low")
		}
		if len(req.Tools) != 0 {
			t.Fatalf("Tier-2 call %d attached %d tools, want 0", i, len(req.Tools))
		}
		if req.MaxTokens != 8192 {
			t.Fatalf("Tier-2 call %d MaxTokens = %d, want 8192", i, req.MaxTokens)
		}
	}
	retryPrompt := extractText(gotStandalone[1].Messages[0])
	if !strings.Contains(retryPrompt, "concise") || !strings.Contains(retryPrompt, "truncation") {
		t.Fatalf("Tier-2 retry prompt missing concise guidance:\n%s", retryPrompt)
	}

	active := a.CompactionChain().ActiveBlocks()
	if len(active) != 6 || active[0].Tier != 2 {
		t.Fatalf("expected 6 active blocks starting with Tier-2 b10, got %+v", active)
	}
	if !strings.Contains(active[0].Summary, "Concise consolidated Tier-2 summary after StopLength retry.") {
		t.Fatalf("Tier-2 summary did not preserve concise retry output (degraded mechanically?):\n%s", active[0].Summary)
	}
}

// Fix #2a: Warm-fork preserves 4..6 live wire images byte-identically without
// mid-prefix eviction down to KeepWireImages=3 (which previously busted 78% of KV cache).
func TestWarmForkPreservesFourToSixLiveImagesByteIdentically(t *testing.T) {
	rec := &recordingWarmClient{
		forkReplies: []string{"## Goal\n- Compacted without busting 5-image KV cache."},
	}
	reg := NewRegistry(stubLSMTool{name: "read"})
	a := NewAgent(rec, "claude-sonnet-4-6", "You are Indirect Code.", reg)
	a.Reasoning = "high"
	a.MaxTokens = 64000
	a.MaxWireImages = 6
	a.KeepWireImages = 3

	var msgs []provider.Message
	for i := 1; i <= 5; i++ {
		img := makeLargeTestImage(fmt.Sprintf("shot-%d.png", i), 24*1024)
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: []provider.Content{
				provider.TextBlock{Text: fmt.Sprintf("Inspect screenshot %d", i)},
				img,
			}},
			textMsg(provider.RoleAssistant, fmt.Sprintf("Inspected screenshot %d", i)),
		)
	}
	a.SetMessages(msgs)

	_, _, expectedPrefix := a.ContextSnapshot()
	expectedLive, _ := countRequestLiveImages(expectedPrefix)
	if expectedLive != 5 {
		t.Fatalf("precondition failed: expected 5 live wire images, got %d", expectedLive)
	}

	if _, err := a.Compact(context.Background(), 2, nil); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	var warmReqs []provider.Request
	for _, r := range rec.requests {
		if len(r.Messages) > 0 && r.Messages[len(r.Messages)-1].Meta["compaction"] == "summarizer_fork" {
			warmReqs = append(warmReqs, r)
		}
	}
	if len(warmReqs) != 1 {
		t.Fatalf("expected 1 warm-fork request, got %d (total client requests=%d)", len(warmReqs), len(rec.requests))
	}
	forkReq := warmReqs[0]
	forkPrefix := forkReq.Messages[:len(forkReq.Messages)-1]
	gotLive, livePaths := countRequestLiveImages(forkPrefix)
	if gotLive != 5 {
		t.Fatalf("warm-fork evicted live images mid-prefix (KV cache busted!): got %d live (%v), want 5", gotLive, livePaths)
	}
	if mustJSONContext(t, forkPrefix) != mustJSONContext(t, expectedPrefix) {
		t.Fatalf("warm-fork prefix diverged from live oneTurn prefix with 5 live images!")
	}
}

// Fix #2b: Warm-fork latches *skipWarmFork = true on HTTP 504, timeout/deadline,
// and errSummarizerToolCall so subsequent chunks/spans go straight to standalone.
func TestWarmForkLatchesSkipOn504TimeoutAndToolCall(t *testing.T) {
	cases := []struct {
		name         string
		warmErr      error
		emitToolCall bool
	}{
		{
			name:    "http_504_gateway_timeout",
			warmErr: errors.New("gateway-anthropic: http 504: Gateway Timeout"),
		},
		{
			name:    "context_deadline_exceeded",
			warmErr: fmt.Errorf("upstream prefill timed out: %w", context.DeadlineExceeded),
		},
		{
			name:         "errSummarizerToolCall",
			emitToolCall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var warmCalls, standaloneCalls atomic.Int32
			client := &scriptedEventClient{
				handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
					isWarm := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Meta["compaction"] == "summarizer_fork"
					if isWarm {
						warmCalls.Add(1)
						if tc.emitToolCall {
							return []provider.Event{
								provider.EventStart{Provider: "anthropic", Model: req.Model},
								provider.EventToolStart{ID: "tc_bad", Name: "bash"},
								provider.EventDone{Stop: provider.StopToolUse},
							}, nil
						}
						return nil, tc.warmErr
					}
					standaloneCalls.Add(1)
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventTextDelta{Delta: "## Goal\n- Fast standalone summary."},
						provider.EventDone{Stop: provider.StopEnd},
					}, nil
				},
			}

			a := NewAgent(client, "deepseek-flash", "You are Indirect Code.", NewRegistry(stubLSMTool{name: "read"}))
			// Split-turn history produces 2 chunks (prior history + split-turn prefix) inside 1 span.
			var msgs []provider.Message
			msgs = append(msgs,
				textMsg(provider.RoleUser, "turn 1 task"),
				textMsg(provider.RoleAssistant, "turn 1 done"),
				textMsg(provider.RoleUser, "turn 2 multi-tool work"),
			)
			for i := 0; i < 4; i++ {
				c, r := toolTurn("read", fmt.Sprintf(`{"path":"pkg/f%d.go"}`, i), "file contents")
				msgs = append(msgs, c, r)
			}
			a.SetMessages(msgs)

			summary, err := a.Compact(context.Background(), 2, nil)
			if err != nil {
				t.Fatalf("Compact failed: %v", err)
			}
			if !strings.Contains(summary, "Fast standalone summary.") {
				t.Fatalf("expected standalone recovery summary, got:\n%s", summary)
			}
			if got := warmCalls.Load(); got != 1 {
				t.Fatalf("expected warm-fork latched after 1 failure (0 retries on chunk 2), got %d warm-fork calls", got)
			}
			if got := standaloneCalls.Load(); got != 2 {
				t.Fatalf("expected 2 standalone calls (chunk 1 fallback + chunk 2 direct), got %d", got)
			}
		})
	}
}

// Fix #2c: Watchdog progress heartbeats fire periodically during slow Stream()
// prefill/retry waits AND during mid-stream silence, serialized safely with sink.
func TestStreamSummarizerRequestEmitsPeriodicWatchdogHeartbeats(t *testing.T) {
	origInterval := summarizerHeartbeatInterval
	summarizerHeartbeatInterval = 20 * time.Millisecond
	defer func() { summarizerHeartbeatInterval = origInterval }()

	client := &slowHeartbeatTestClient{
		preStreamDelay: 75 * time.Millisecond,
		midStreamDelay: 65 * time.Millisecond,
	}
	a := NewAgent(client, "deepseek-flash", "sys", nil)

	var (
		emptyPulses int
		textConcat  strings.Builder
	)
	// Deliberately non-synchronized sink: streamSummarizerRequest must serialize
	// heartbeat pulses and stream deltas and stop the heartbeat goroutine before returning.
	got, stopLen, _, err := a.streamSummarizerRequest(context.Background(), provider.Request{Model: "deepseek-flash"}, func(d string) {
		if d == "" {
			emptyPulses++
		} else {
			textConcat.WriteString(d)
		}
	})
	if err != nil || stopLen {
		t.Fatalf("streamSummarizerRequest: err=%v stopLen=%v", err, stopLen)
	}
	if got != "Heartbeat summary." || textConcat.String() != "Heartbeat summary." {
		t.Fatalf("summary=%q concat=%q, want %q", got, textConcat.String(), "Heartbeat summary.")
	}
	// Expect >= 3 periodic heartbeat pulses across 140ms wait (plus EventStart).
	if emptyPulses < 4 {
		t.Fatalf("expected periodic watchdog heartbeats during slow Stream() + mid-stream wait, got only %d empty pulses", emptyPulses)
	}
}

type slowHeartbeatTestClient struct {
	preStreamDelay time.Duration
	midStreamDelay time.Duration
}

func (c *slowHeartbeatTestClient) Name() string { return "slow-heartbeat-mock" }

func (c *slowHeartbeatTestClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	select {
	case <-time.After(c.preStreamDelay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ch := make(chan provider.Event, 4)
	go func() {
		defer close(ch)
		ch <- provider.EventStart{Provider: c.Name(), Model: req.Model}
		select {
		case <-time.After(c.midStreamDelay):
		case <-ctx.Done():
			return
		}
		ch <- provider.EventTextDelta{Delta: "Heartbeat summary."}
		ch <- provider.EventDone{Stop: provider.StopEnd}
	}()
	return ch, nil
}

// Fix #2d: Incremental state commit persists completed Tier-1 FoldBlocks and
// ImageDigests after each span so cancelling mid-compaction preserves spans 1..2
// cleanly (valid on reload, zero double-counted usage, and resumed immutably!).
// Also verifies bulk multi-span (>=3 spans) compaction routes to fast standalone.
func TestIncrementalCommitPreservesCompletedSpansAndDigestsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu             sync.Mutex
		spanSummaries  int
		warmForkCalls  int
		visionCalls    []string
		persistedSnaps []*CompactionState
	)
	client := &scriptedEventClient{
		handler: func(reqCtx context.Context, _ int, req provider.Request) ([]provider.Event, error) {
			if req.System == VisionTranscriberSystemPrompt {
				_, paths := countRequestLiveImages(req.Messages)
				src := "unknown"
				if len(paths) > 0 {
					src = paths[0]
				}
				mu.Lock()
				visionCalls = append(visionCalls, src)
				mu.Unlock()
				return []provider.Event{
					provider.EventStart{Provider: "anthropic", Model: req.Model},
					provider.EventTextDelta{Delta: fmt.Sprintf("- OCR digest for %s", src)},
					provider.EventUsage{Usage: provider.Usage{InputTokens: 50, OutputTokens: 20}},
					provider.EventDone{Stop: provider.StopEnd},
				}, nil
			}
			isWarm := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Meta["compaction"] == "summarizer_fork"
			mu.Lock()
			if isWarm {
				warmForkCalls++
			}
			spanSummaries++
			callNo := spanSummaries
			mu.Unlock()

			// Cancel right when Span 3 starts! Spans 1 and 2 must ALREADY be durably persisted.
			if callNo == 3 {
				cancel()
				return nil, context.Canceled
			}
			return []provider.Event{
				provider.EventStart{Provider: "anthropic", Model: req.Model},
				provider.EventTextDelta{Delta: fmt.Sprintf("## Goal\n- Persisted span %d summary.", callNo)},
				provider.EventUsage{Usage: provider.Usage{InputTokens: 1000, OutputTokens: 100}},
				provider.EventDone{Stop: provider.StopEnd},
			}, nil
		},
	}

	a := NewAgent(client, "deepseek-flash", "You are Indirect Code.", NewRegistry(stubLSMTool{name: "read"}))
	a.Reasoning = "high"
	a.MaxTokens = 64000
	a.OnCompactionState = func(s *CompactionState) {
		mu.Lock()
		persistedSnaps = append(persistedSnaps, s.Clone())
		mu.Unlock()
	}

	// Build ~180k tokens across 15 turns (~12k tokens/turn -> 3+ Tier-1 spans of ~45k each)
	// plus 2 screenshots in the folded prefix.
	var msgs []provider.Message
	for i := 0; i < 15; i++ {
		var userContent []provider.Content
		userContent = append(userContent, provider.TextBlock{Text: fmt.Sprintf("turn %d prompt %s", i, strings.Repeat("u", 28000))})
		if i == 0 || i == 6 {
			userContent = append(userContent, makeLargeTestImage(fmt.Sprintf("span-img-%d.png", i), 8*1024))
		}
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: userContent},
			textMsg(provider.RoleAssistant, fmt.Sprintf("turn %d reply %s", i, strings.Repeat("a", 28000))),
		)
	}
	a.SetMessages(msgs)

	_, err := a.Compact(ctx, 2, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Span 3, got: %v", err)
	}

	mu.Lock()
	gotWarm := warmForkCalls
	gotVisionBeforeResume := len(visionCalls)
	snapCount := len(persistedSnaps)
	mu.Unlock()

	if gotWarm != 0 {
		t.Fatalf("expected bulk 3+ span compaction to skip 486k warm-fork and run fast standalone, got %d warm-fork calls", gotWarm)
	}
	if snapCount < 2 {
		t.Fatalf("expected incremental OnCompactionState commits for Spans 1 and 2, got %d commits", snapCount)
	}

	chain := a.CompactionChain()
	if chain == nil {
		t.Fatal("expected incremental CompactionChain to survive cancellation on Span 3")
	}
	active := chain.ActiveBlocks()
	if len(active) != 2 {
		t.Fatalf("expected exactly 2 persisted Tier-1 FoldBlocks (Spans 1–2) after cancel on Span 3, got %d", len(active))
	}
	if active[0].ID != "b1" || active[1].ID != "b2" || active[0].EndIdx != active[1].StartIdx {
		t.Fatalf("persisted FoldBlocks not contiguous/valid: %+v", active)
	}
	if chain.KeepFrom != active[1].EndIdx {
		t.Fatalf("KeepFrom = %d, want %d (must match b2.EndIdx)", chain.KeepFrom, active[1].EndIdx)
	}
	if chain.Count != 1 {
		t.Fatalf("incremental commits must keep Count == 1 for the pass, got %d", chain.Count)
	}
	if len(chain.ImageDigests) != 2 {
		t.Fatalf("expected both synthesized ImageDigests persisted across cancel, got %d", len(chain.ImageDigests))
	}
	// Verify projected messages are valid on reload (b1 + b2 + remaining raw tail).
	proj := chain.ProjectMessagesAt(a.History(), 0)
	if len(proj) != 2+(len(msgs)-chain.KeepFrom) {
		t.Fatalf("reloaded projection len = %d, want %d", len(proj), 2+(len(msgs)-chain.KeepFrom))
	}
	// Verify exact usage accounting: 2 vision calls (100 in) + 2 spans (2000 in) = 2100 in (zero double-counting!).
	if gotIn := a.Cost().InputTokens; gotIn != 2100 {
		t.Fatalf("a.Cost().InputTokens = %d, want 2100 (must not double-count incremental commits)", gotIn)
	}

	// Resume compaction with a fresh context: b1 and b2 MUST remain immutable,
	// ONLY Span 3+ gets folded into b3, and cached ImageDigests MUST NOT be re-transcribed!
	if _, err := a.Compact(context.Background(), 2, nil); err != nil {
		t.Fatalf("resumed Compact failed: %v", err)
	}
	resumed := a.CompactionChain()
	resumedActive := resumed.ActiveBlocks()
	if len(resumedActive) < 3 {
		t.Fatalf("expected >= 3 active blocks after resume, got %d", len(resumedActive))
	}
	if resumedActive[0].Summary != active[0].Summary || resumedActive[1].Summary != active[1].Summary {
		t.Fatalf("resumed compaction altered already-persisted b1/b2!")
	}
	mu.Lock()
	gotVisionAfterResume := len(visionCalls)
	mu.Unlock()
	if gotVisionAfterResume != gotVisionBeforeResume {
		t.Fatalf("resumed compaction re-transcribed cached images: before=%d after=%d", gotVisionBeforeResume, gotVisionAfterResume)
	}
}

// Fix #2e: Across a 2-span warm-fork compaction with incremental commit after
// Span 1, Span 2 MUST still send the exact frozen pre-compaction prefix (including
// all 4 live screenshots) so Span 2 hits Span 1's KV cache instead of busting it!
func TestTwoSpanWarmForkIncrementalCommitKeepsFrozenPrefixIdentical(t *testing.T) {
	rec := &recordingWarmClient{
		forkReplies: []string{
			"## Goal\n- Span 1 summary.",
			"## Goal\n- Span 2 summary.",
		},
	}
	reg := NewRegistry(stubLSMTool{name: "read"})
	a := NewAgent(rec, "claude-sonnet-4-6", "You are Indirect Code.", reg)
	a.Reasoning = "medium"
	a.MaxTokens = 64000
	a.MaxWireImages = 6
	a.KeepWireImages = 3

	var commits []*CompactionState
	a.OnCompactionState = func(s *CompactionState) {
		commits = append(commits, s.Clone())
	}

	// Build ~90k tokens across 8 turns (~11.5k tokens/turn -> exactly 2 Tier-1 spans)
	// with 4 live screenshots attached in the tail/middle (<= MaxWireImages=6).
	var msgs []provider.Message
	for i := 0; i < 8; i++ {
		uc := []provider.Content{provider.TextBlock{Text: fmt.Sprintf("turn %d %s", i, strings.Repeat("x", 28000))}}
		if i >= 4 {
			uc = append(uc, makeLargeTestImage(fmt.Sprintf("live-%d.png", i), 16*1024))
		}
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: uc},
			textMsg(provider.RoleAssistant, fmt.Sprintf("reply %d %s", i, strings.Repeat("y", 28000))),
		)
	}
	a.SetMessages(msgs)

	if _, err := a.Compact(context.Background(), 2, nil); err != nil {
		t.Fatalf("2-span Compact failed: %v", err)
	}
	var warmReqs []provider.Request
	for _, r := range rec.requests {
		if len(r.Messages) > 0 && r.Messages[len(r.Messages)-1].Meta["compaction"] == "summarizer_fork" {
			warmReqs = append(warmReqs, r)
		}
	}
	if len(warmReqs) != 2 {
		t.Fatalf("expected 2 warm-fork requests for 2 spans, got %d (total client requests=%d)", len(warmReqs), len(rec.requests))
	}
	prefix1 := warmReqs[0].Messages[:len(warmReqs[0].Messages)-1]
	prefix2 := warmReqs[1].Messages[:len(warmReqs[1].Messages)-1]
	if mustJSONContext(t, prefix1) != mustJSONContext(t, prefix2) {
		t.Fatalf("Span 2 warm-fork prefix diverged from Span 1 after incremental commit (KV cache busted!)")
	}
	live1, _ := countRequestLiveImages(prefix1)
	live2, _ := countRequestLiveImages(prefix2)
	if live1 != 4 || live2 != 4 {
		t.Fatalf("expected 4 live images preserved on both warm-fork spans, got %d and %d", live1, live2)
	}
	if len(commits) < 2 {
		t.Fatalf("expected incremental commit after Span 1 plus final commit after Span 2, got %d commits", len(commits))
	}
}

// Fix #3: Agent.runLoop runs prepareWireImagesWithProgress BEFORE autoCompact
// so a burst of 6–10 screenshots dehydrates older images first, reclaiming tokens
// before autoCompact evaluates ShouldCompactAt!
func TestRunLoopPreparesWireImagesBeforeAutoCompact(t *testing.T) {
	client := &scriptedVisionClient{}
	reg := NewRegistry(fakeImageReadTool{})
	a := NewAgent(client, "deepseek-flash", "sys", reg)
	a.MaxWireImages = 6
	a.KeepWireImages = 3

	// Seed 10 large raw screenshots (~900KB each -> ~3,000 tokens raw each = ~30k tokens raw).
	// After 10 -> 3 eviction, 7 become ~120-token digests + 3 stay raw (~10k tokens total).
	var msgs []provider.Message
	for i := 1; i <= 10; i++ {
		img := makeLargeTestImage(fmt.Sprintf("burst-%d.png", i), 900*1024)
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: []provider.Content{
				provider.TextBlock{Text: fmt.Sprintf("Inspect screenshot %d", i)},
				img,
			}},
			textMsg(provider.RoleAssistant, fmt.Sprintf("Noted screenshot %d", i)),
		)
	}
	a.SetMessages(msgs)

	rawBefore := provider.ContextTokens(a.System, a.Tools.Specs(), a.Messages())

	var (
		autoCompactRan        bool
		liveAtAutoCompact     int
		tokensAtAutoCompact   int
		visionBeforeAutoCount int
	)
	a.AutoCompact = func(ctx context.Context, sink func(AgentEvent)) error {
		autoCompactRan = true
		sys, tls, snap := a.ContextSnapshot()
		liveAtAutoCompact, _ = countRequestLiveImages(snap)
		tokensAtAutoCompact = provider.ContextTokens(sys, tls, snap)
		client.mu.Lock()
		visionBeforeAutoCount = len(client.visionCalls)
		client.mu.Unlock()
		// Pick a window where rawBefore WOULD trigger compaction at 80%,
		// while tokensAtAutoCompact (post-dehydration) fits comfortably under 80%!
		midWindow := (rawBefore+tokensAtAutoCompact)/2*100/80 + CompactionReserveTokens
		if !ShouldCompactAt(midWindow, rawBefore, 80) {
			// Pick tight threshold where rawBefore > target > tokensAtAutoCompact.
			midWindow = tokensAtAutoCompact + CompactionReserveTokens + (rawBefore-tokensAtAutoCompact)/2
		}
		_, err := a.MaybeAutoCompactAt(ctx, midWindow, 80, nil)
		return err
	}

	if err := a.Prompt(context.Background(), "Continue work", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if !autoCompactRan {
		t.Fatal("AutoCompact hook did not run")
	}
	if visionBeforeAutoCount != 7 {
		t.Fatalf("expected 7 oldest screenshots transcribed BEFORE AutoCompact ran, got %d", visionBeforeAutoCount)
	}
	if liveAtAutoCompact != 3 {
		t.Fatalf("expected AutoCompact to see 3 live wire images (post 10->3 eviction), got %d", liveAtAutoCompact)
	}
	if tokensAtAutoCompact >= rawBefore {
		t.Fatalf("expected image dehydration before AutoCompact to reclaim tokens: rawBefore=%d tokensAtAutoCompact=%d", rawBefore, tokensAtAutoCompact)
	}
	if st := a.CompactionChain(); st != nil && len(st.ActiveBlocks()) > 0 {
		t.Fatalf("expected AutoCompact NOT to prematurely fold blocks once image dehydration brought context below threshold, got %d blocks", len(st.ActiveBlocks()))
	}
}

// Fix #4: FindCutPointMsgs and sliceFoldSpansWithState project already-evicted
// images to their compact digest tokens instead of counting phantom raw image bytes.
func TestFindCutPointAndSliceFoldSpansUseEvictedImageDigests(t *testing.T) {
	var msgs []provider.Message
	evicted := make(map[string]bool)
	digests := make(map[string]string)

	// 20 large screenshots (900KB each -> ~3,000+ raw tokens each -> ~60k+ raw tokens total).
	// Evict the oldest 17 with crisp ~120-token digests; keep newest 3 live.
	for i := 0; i < 20; i++ {
		img := makeLargeTestImage(fmt.Sprintf("hist-%d.png", i), 900*1024)
		msgIdx := len(msgs)
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: []provider.Content{
				provider.TextBlock{Text: fmt.Sprintf("Turn %d screenshot", i)},
				img,
			}},
			textMsg(provider.RoleAssistant, fmt.Sprintf("Turn %d checked", i)),
		)
		if i < 17 {
			key := provider.ImageKey(img)
			evicted[ImageOccurrenceKey(msgIdx, 0, key)] = true
			digests[key] = fmt.Sprintf("- OCR %d: status ok", i)
		}
	}
	state := &CompactionState{
		EvictedImages: evicted,
		ImageDigests:  digests,
	}

	// 1. sliceFoldSpansWithState vs raw sliceFoldSpans on the 17 evicted turns ([0, 34)):
	// Raw counting sees ~50k+ phantom image tokens -> splits into >= 3 spans at target=20k.
	// Projected counting sees ~3k digested tokens -> produces 1 single span!
	rawSpans := sliceFoldSpans(msgs, 0, 34, 20000)
	projSpans := sliceFoldSpansWithState(msgs, 0, 34, 0, state, 20000)
	if len(rawSpans) < 2 {
		t.Fatalf("precondition failed: raw sliceFoldSpans expected >=2 phantom spans, got %d", len(rawSpans))
	}
	if len(projSpans) != 1 {
		t.Fatalf("sliceFoldSpansWithState spawned %d phantom spans instead of 1 for evicted digests: %v", len(projSpans), projSpans)
	}

	// 2. FindCutPointMsgs inside Compact: projected total across all 40 messages is
	// ~13k tokens (< CompactionKeepRecentTokens=20,000), whereas raw un-evicted total
	// is ~60k tokens (> 20,000). Non-forced Compact(ctx, 0, nil) MUST see that the
	// projected transcript fits under the 20k keep floor instead of over-cutting!
	projMsgs := projectMessagesAt(msgs, 0, state)
	projTotal := provider.ContextTokens("", nil, projMsgs)
	rawTotal := provider.ContextTokens("", nil, msgs)
	if rawTotal <= CompactionKeepRecentTokens || projTotal >= CompactionKeepRecentTokens {
		t.Fatalf("precondition failed: rawTotal=%d must exceed 20k and projTotal=%d must fit under 20k", rawTotal, projTotal)
	}

	client := &scriptableFakeClient{summaries: []string{"should not compact under keep floor"}}
	a := NewAgent(client, "deepseek-flash", "", nil)
	a.SetMessages(msgs)
	a.SeedCompactionState(state)

	if _, err := a.Compact(context.Background(), 0, nil); err == nil || !strings.Contains(err.Error(), "fits under the keep floor") {
		t.Fatalf("expected Compact to see evicted digest tokens fit under keep floor, got err=%v (blocks=%d)", err, len(a.CompactionChain().ActiveBlocks()))
	}
}

func TestStandaloneSummarizerReasoningLowWhenEnabledAndOffWhenDisabled(t *testing.T) {
	modelMeta := provider.Model{
		ID:                "deepseek-flash",
		Reasoning:         true,
		ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "xhigh": "xhigh", "max": "max"},
		ContextWindow:     524288,
		MaxOutput:         65536,
	}

	for _, tc := range []struct {
		name          string
		sessionReason string
		wantReqReason string
		wantThinkType string
		wantThinkBudg int
		wantEffort    string
	}{
		{"reasoning_high_caps_to_low", "high", "low", "enabled", 2048, "low"},
		{"reasoning_off_stays_disabled", "", "", "disabled", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured provider.Request
			client := &scriptedEventClient{
				handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
					captured = req
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventTextDelta{Delta: "## Goal\n- OK."},
						provider.EventDone{Stop: provider.StopEnd},
					}, nil
				},
			}
			a := NewAgent(client, "deepseek-flash", "sys", nil)
			a.Reasoning = tc.sessionReason
			a.MaxTokens = 64000

			txt, stopLen, _, err := a.runSummarizer(context.Background(), "Summarize this era", nil)
			if err != nil || stopLen || txt == "" {
				t.Fatalf("runSummarizer failed: txt=%q stopLen=%v err=%v", txt, stopLen, err)
			}
			if captured.Reasoning != tc.wantReqReason {
				t.Fatalf("captured.Reasoning = %q, want %q", captured.Reasoning, tc.wantReqReason)
			}
			if captured.MaxTokens != 8192 {
				t.Fatalf("captured.MaxTokens = %d, want 8192", captured.MaxTokens)
			}
			anth := provider.NewGatewayAnthropic("gw_k", "http://gw/anthropic/v1", modelMeta)
			_, body, err := provider.BuildWireRequest(anth, captured)
			if err != nil {
				t.Fatalf("BuildWireRequest failed: %v", err)
			}
			var wire map[string]any
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("unmarshal wire: %v", err)
			}
			thinking, _ := wire["thinking"].(map[string]any)
			if thinking == nil || thinking["type"] != tc.wantThinkType {
				t.Fatalf("wire thinking = %#v, want type=%q; raw=%s", thinking, tc.wantThinkType, string(body))
			}
			if tc.wantThinkBudg > 0 {
				if got := int(thinking["budget_tokens"].(float64)); got != tc.wantThinkBudg {
					t.Fatalf("wire budget_tokens = %d, want %d; raw=%s", got, tc.wantThinkBudg, string(body))
				}
				outCfg, _ := wire["output_config"].(map[string]any)
				if outCfg == nil || outCfg["effort"] != tc.wantEffort {
					t.Fatalf("wire output_config = %#v, want effort=%q; raw=%s", outCfg, tc.wantEffort, string(body))
				}
			} else if _, hasOutCfg := wire["output_config"]; hasOutCfg {
				t.Fatalf("wire output_config must be omitted when disabled: %s", string(body))
			}
			if int(wire["max_tokens"].(float64)) != 8192 {
				t.Fatalf("wire max_tokens = %v, want 8192", wire["max_tokens"])
			}
		})
	}
}
