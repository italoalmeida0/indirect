package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type scriptedUsageStep struct {
	usage provider.Usage
	msg   provider.Message
	stop  provider.StopReason
}

type scriptedUsageClient struct {
	mu       sync.Mutex
	steps    []scriptedUsageStep
	requests []provider.Request
	onStep   func(stepIdx int, req provider.Request)
}

func (c *scriptedUsageClient) Name() string { return "anthropic" }

func (c *scriptedUsageClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	var st scriptedUsageStep
	if idx < len(c.steps) {
		st = c.steps[idx]
	} else {
		st = scriptedUsageStep{
			stop: provider.StopEnd,
			msg:  provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "done"}}},
		}
	}
	cb := c.onStep
	c.mu.Unlock()

	if cb != nil {
		cb(idx, req)
	}

	ch := make(chan provider.Event, 4)
	ch <- provider.EventStart{Model: req.Model}
	if st.usage.InputTokens > 0 || st.usage.CacheReadTokens > 0 || st.usage.CacheWriteTokens > 0 || st.usage.OutputTokens > 0 {
		ch <- provider.EventUsage{Usage: st.usage}
	}
	ch <- provider.EventDone{Stop: st.stop, Message: st.msg}
	close(ch)
	return ch, nil
}

type dedupReadStubTool struct {
	mu         sync.Mutex
	calls      int
	retryArmed bool
	suppressed int
	fullServed int
}

func (d *dedupReadStubTool) Name() string        { return "read" }
func (d *dedupReadStubTool) Description() string { return "stub read" }
func (d *dedupReadStubTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
}

func (d *dedupReadStubTool) Execute(_ context.Context, _ json.RawMessage, _ func(string)) (ToolResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	if d.calls == 1 {
		d.fullServed++
		return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "FULL FILE BODY"}}}, nil
	}
	if !d.retryArmed {
		d.retryArmed = true
		d.suppressed++
		return ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: "Already read a.go lines 1-10 (unchanged, sha256=deadbeef1234).\nRepeat the same read call once more if you need the content re-shown."}},
			Attrs:   []Attr{{Key: "dedup_suppressed", Value: "true"}},
		}, nil
	}
	d.retryArmed = false
	d.fullServed++
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "FULL FILE BODY"}}}, nil
}

func TestReadLedgerRetryEscapeHatchBypassesLoopGuardOnce(t *testing.T) {
	t.Parallel()
	stub := &dedupReadStubTool{}
	reg := Registry{"read": stub}
	a := NewAgent(nil, "claude-sonnet-4-6", "sys", reg)

	callArgs := json.RawMessage(`{"path":"a.go"}`)

	// Call 1: full content (recentToolKeys count = 1).
	r1 := a.runOneTool(context.Background(), provider.ToolCallBlock{ID: "c1", Name: "read", Arguments: callArgs}, nil)
	if r1.IsError || !strings.Contains(r1.Content[0].(provider.TextBlock).Text, "FULL FILE BODY") {
		t.Fatalf("call 1 expected full body, got %+v", r1)
	}

	// Call 2: suppressed with dedup_suppressed=true (pops its own entry so recentToolKeys count stays 1).
	r2 := a.runOneTool(context.Background(), provider.ToolCallBlock{ID: "c2", Name: "read", Arguments: callArgs}, nil)
	if r2.IsError || !strings.Contains(r2.Content[0].(provider.TextBlock).Text, "Already read a.go") {
		t.Fatalf("call 2 expected suppression notice, got %+v", r2)
	}

	// Call 3: 1-retry escape hatch succeeds through Agent loop guard!
	r3 := a.runOneTool(context.Background(), provider.ToolCallBlock{ID: "c3", Name: "read", Arguments: callArgs}, nil)
	if r3.IsError || !strings.Contains(r3.Content[0].(provider.TextBlock).Text, "FULL FILE BODY") {
		t.Fatalf("call 3 (1-retry escape hatch) must NOT be blocked by loop prevention, got %+v", r3)
	}

	// Call 4: loop prevention catches excessive repetition after the 1-retry succeeded!
	r4 := a.runOneTool(context.Background(), provider.ToolCallBlock{ID: "c4", Name: "read", Arguments: callArgs}, nil)
	if !r4.IsError || !strings.Contains(r4.Content[0].(provider.TextBlock).Text, "Loop prevention") {
		t.Fatalf("call 4 expected loop prevention error, got %+v", r4)
	}
}

func TestCacheMissDetectorFiresOnUnexplainedDropInsideTTL(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var anomalies []CacheMissAnomaly

	tool := &dedupReadStubTool{}
	client := &scriptedUsageClient{
		steps: []scriptedUsageStep{
			{
				usage: provider.Usage{InputTokens: 200, CacheWriteTokens: 12000, CacheReadTokens: 0, OutputTokens: 50},
				stop:  provider.StopToolUse,
				msg: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{
						provider.ToolCallBlock{ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
					},
				},
			},
			{
				// Unexplained drop: CacheRead=1000 < 12200/2 (6100) within 2m (< 4m30s)!
				usage: provider.Usage{InputTokens: 300, CacheWriteTokens: 11500, CacheReadTokens: 1000, OutputTokens: 80},
				stop:  provider.StopEnd,
				msg: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "finished"}},
				},
			},
		},
		onStep: func(stepIdx int, _ provider.Request) {
			if stepIdx == 1 {
				now = now.Add(2 * time.Minute)
			}
		},
	}

	a := NewAgent(client, "claude-sonnet-4-6", "sys", Registry{"read": tool})
	a.Now = func() time.Time { return now }
	a.OnCacheMissAnomaly = func(ev CacheMissAnomaly) {
		mu.Lock()
		anomalies = append(anomalies, ev)
		mu.Unlock()
	}

	if err := a.Prompt(context.Background(), "inspect a.go", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}

	if len(anomalies) != 1 {
		t.Fatalf("expected 1 cache_miss_anomaly, got %d (%+v)", len(anomalies), anomalies)
	}
	ev := anomalies[0]
	if ev.Step != 2 || ev.ExpectedMin != 6100 || ev.ActualCacheRead != 1000 || ev.CacheWrite != 11500 || ev.InputTokens != 300 || ev.ElapsedMs != (2*time.Minute).Milliseconds() {
		t.Fatalf("unexpected anomaly payload: %+v", ev)
	}

	// Verify zero model prompt noise: transcript has only user, assistant(tool_use), tool_result, assistant(final).
	hist := a.History()
	if len(hist) != 4 {
		t.Fatalf("expected 4 transcript messages (zero injected prompt noise), got %d", len(hist))
	}
	for _, m := range hist {
		for _, c := range m.Content {
			if tb, ok := c.(provider.TextBlock); ok && strings.Contains(tb.Text, "cache_miss") {
				t.Fatalf("cache_miss_anomaly must never leak into model prompt: %q", tb.Text)
			}
		}
	}
}

func TestCacheMissDetectorStaysQuietOnCompactionPrefixShiftAndOutsideTTL(t *testing.T) {
	t.Parallel()
	t.Run("outside_ttl", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		anomalies := 0
		client := &scriptedUsageClient{
			steps: []scriptedUsageStep{
				{
					usage: provider.Usage{InputTokens: 100, CacheWriteTokens: 10000},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "turn 1"),
				},
				{
					usage: provider.Usage{InputTokens: 100, CacheWriteTokens: 10500, CacheReadTokens: 0},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "turn 2"),
				},
			},
		}
		a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
		a.Now = func() time.Time { return now }
		a.OnCacheMissAnomaly = func(CacheMissAnomaly) { anomalies++ }

		if err := a.Prompt(context.Background(), "t1", nil, nil); err != nil {
			t.Fatal(err)
		}
		now = now.Add(4*time.Minute + 31*time.Second)
		if err := a.Prompt(context.Background(), "t2", nil, nil); err != nil {
			t.Fatal(err)
		}
		if anomalies != 0 {
			t.Fatalf("expected 0 anomalies outside 4m30s TTL, got %d", anomalies)
		}
	})

	t.Run("below_min_tokens", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		anomalies := 0
		client := &scriptedUsageClient{
			steps: []scriptedUsageStep{
				{
					usage: provider.Usage{InputTokens: 100, CacheWriteTokens: 4000}, // 4100 < 8192
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "turn 1"),
				},
				{
					usage: provider.Usage{InputTokens: 100, CacheWriteTokens: 4500, CacheReadTokens: 0},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "turn 2"),
				},
			},
		}
		a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
		a.Now = func() time.Time { return now }
		a.OnCacheMissAnomaly = func(CacheMissAnomaly) { anomalies++ }

		_ = a.Prompt(context.Background(), "t1", nil, nil)
		now = now.Add(30 * time.Second)
		_ = a.Prompt(context.Background(), "t2", nil, nil)
		if anomalies != 0 {
			t.Fatalf("expected 0 anomalies below 8192 tokens, got %d", anomalies)
		}
	})

	t.Run("after_compaction_and_prefix_shift", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		anomalies := 0
		ledgerResets := 0

		// Build enough history for compaction.
		client := &scriptedUsageClient{
			steps: []scriptedUsageStep{
				{
					usage: provider.Usage{InputTokens: 500, CacheWriteTokens: 15000},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "r1"),
				},
				{
					// Summarizer response for Compact
					stop: provider.StopEnd,
					msg:  textMsg(provider.RoleAssistant, "compacted summary"),
				},
				{
					// Next turn right after compaction: CacheRead=0 is expected!
					usage: provider.Usage{InputTokens: 500, CacheWriteTokens: 9000, CacheReadTokens: 0},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "r2"),
				},
				{
					// Next turn right after intentional NotePrefixShift (e.g. skill-epoch change)
					usage: provider.Usage{InputTokens: 500, CacheWriteTokens: 9500, CacheReadTokens: 0},
					stop:  provider.StopEnd,
					msg:   textMsg(provider.RoleAssistant, "r3"),
				},
			},
		}
		a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
		a.Now = func() time.Time { return now }
		a.OnCacheMissAnomaly = func(CacheMissAnomaly) { anomalies++ }
		a.OnReadLedgerReset = func() { ledgerResets++ }

		var seed []provider.Message
		for i := 0; i < 6; i++ {
			seed = append(seed,
				textMsg(provider.RoleUser, fmt.Sprintf("u%d", i)),
				textMsg(provider.RoleAssistant, fmt.Sprintf("a%d", i)),
			)
		}
		a.SetMessages(seed)

		if err := a.Prompt(context.Background(), "turn 1", nil, nil); err != nil {
			t.Fatal(err)
		}
		now = now.Add(30 * time.Second)
		if _, err := a.Compact(context.Background(), 4, nil); err != nil {
			t.Fatalf("Compact failed: %v", err)
		}
		if ledgerResets != 1 {
			t.Fatalf("expected OnReadLedgerReset to fire once on Compact, got %d", ledgerResets)
		}
		now = now.Add(30 * time.Second)
		if err := a.Prompt(context.Background(), "turn 2", nil, nil); err != nil {
			t.Fatal(err)
		}

		// Intentional skill-epoch shift suppresses anomaly on the very next step.
		a.NotePrefixShift()
		now = now.Add(30 * time.Second)
		if err := a.Prompt(context.Background(), "turn 3", nil, nil); err != nil {
			t.Fatal(err)
		}
		if anomalies != 0 {
			t.Fatalf("expected 0 anomalies after compaction and NotePrefixShift, got %d", anomalies)
		}
	})
}

func TestColdCacheOpportunisticViewLatchFlush(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Build 4 turns:
	// - Turn 1: heavy bash output (> ToolOutputMaxChars) -> eligible for PrunedBefore
	// - Turn 2: 8 KiB read of a.go (below 64 KiB hot Stage-1 threshold, above 4 KiB cold threshold!)
	// - Turn 3 (recent): second read of a.go (supersedes Turn 2's read!)
	// - Turn 4 (recent): small tool output (must stay protected!)
	heavyBash := strings.Repeat("bash-log-line\n", 400) // ~5.6 KiB > 2000 chars
	read8K := strings.Repeat("file-line-body\n", 560)   // ~8.4 KiB (> 4 KiB, < 64 KiB)
	recentOut := strings.Repeat("recent-keep\n", 300)   // ~3.6 KiB (> 2000 chars, protected in T-2!)

	mkPair := func(id, name, args, out string) (provider.Message, provider.Message) {
		return provider.Message{
				Role: provider.RoleAssistant,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: id, Name: name, Arguments: json.RawMessage(args)},
				},
			},
			provider.Message{
				Role: provider.RoleTool,
				Content: []provider.Content{
					provider.ToolResultBlock{
						CallID:  id,
						Content: []provider.Content{provider.TextBlock{Text: out}},
					},
				},
			}
	}

	c1, r1 := mkPair("c1", "bash", `{"command":"make"}`, heavyBash)
	c2, r2 := mkPair("c2", "read", `{"path":"a.go"}`, read8K)
	c3, r3 := mkPair("c3", "read", `{"path":"a.go"}`, read8K)
	c4, r4 := mkPair("c4", "bash", `{"command":"pwd"}`, recentOut)

	history := []provider.Message{
		textMsg(provider.RoleUser, "turn 1"), c1, r1, textMsg(provider.RoleAssistant, "done 1"),
		textMsg(provider.RoleUser, "turn 2"), c2, r2, textMsg(provider.RoleAssistant, "done 2"),
		textMsg(provider.RoleUser, "turn 3"), c3, r3, textMsg(provider.RoleAssistant, "done 3"),
		textMsg(provider.RoleUser, "turn 4"), c4, r4, textMsg(provider.RoleAssistant, "done 4"),
	}

	client := &scriptedUsageClient{}
	a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
	a.Now = func() time.Time { return now }
	a.SetMessages(history)

	ledgerResets := 0
	a.OnReadLedgerReset = func() { ledgerResets++ }

	// 1. Hot cache (LastRequestAt 2 minutes ago): flush MUST stay completely inert!
	a.LastRequestAt = now.Add(-2 * time.Minute)
	if flushed := a.MaybeFlushColdCacheViewLatch(); flushed {
		t.Fatal("cold-cache flush must stay inert while cache is hot (<= 5m)")
	}
	if st := a.CompactionChain(); st != nil && (st.PrunedBefore > 0 || len(st.SupersededCalls) > 0) {
		t.Fatalf("hot cache must not mutate CompactionState: %+v", st)
	}
	if ledgerResets != 0 {
		t.Fatalf("expected 0 OnReadLedgerReset calls while hot, got %d", ledgerResets)
	}

	// 2. Put BOTH reads of b.go (8 KiB each, above 4 KiB cold threshold and below
	// 64 KiB hot threshold) inside the protected last-2-user-turns tail (Turn 5)
	// so PrunedBefore does NOT clear c3b, allowing cold-cache Stage-1 dedup to
	// commit c3b -> SupersededReadNotice while leaving latest read c4b intact!
	c3b, r3b := mkPair("c3b", "read", `{"path":"b.go"}`, read8K)
	c4b, r4b := mkPair("c4b", "read", `{"path":"b.go"}`, read8K)
	historyWithTailSuperseded := append([]provider.Message(nil), history...)
	historyWithTailSuperseded = append(historyWithTailSuperseded,
		textMsg(provider.RoleUser, "turn 5"), c3b, r3b, c4b, r4b, textMsg(provider.RoleAssistant, "done 5"),
	)
	a.SetMessages(historyWithTailSuperseded)

	// Hot cache check again at exactly 5m00s boundary (must be strictly > 5m):
	a.LastRequestAt = now.Add(-5 * time.Minute)
	if a.MaybeFlushColdCacheViewLatch() {
		t.Fatal("cold-cache flush must stay inert at exactly 5m (requires > 5m)")
	}

	// 3. Cold cache (> 5 minutes idle): triggers opportunistic ViewLatch flush on Prompt!
	a.LastRequestAt = now.Add(-6 * time.Minute)
	if err := a.Prompt(context.Background(), "turn 6 after idle", nil, nil); err != nil {
		t.Fatalf("Prompt after cold gap failed: %v", err)
	}

	if ledgerResets != 1 {
		t.Fatalf("expected OnReadLedgerReset to fire once on cold-cache flush, got %d", ledgerResets)
	}
	st := a.CompactionChain()
	if st == nil || st.PrunedBefore == 0 {
		t.Fatalf("expected PrunedBefore to advance on cold-cache flush, got %+v", st)
	}
	if _, ok := st.SupersededCalls["c3b"]; !ok {
		t.Fatalf("expected 8 KiB superseded read c3b (above 4 KiB cold threshold, below 64 KiB hot threshold) to be committed, got %+v", st.SupersededCalls)
	}

	// Verify the provider request sent on Turn 7 actually received:
	// - pruned Turn 1 bash output (PrunedToolNotice),
	// - superseded c3b read (SupersededReadNotice),
	// - intact recent Turn 6 c4b read (protected!).
	if len(client.requests) != 1 {
		t.Fatalf("expected 1 provider request, got %d", len(client.requests))
	}
	reqMsgs := client.requests[0].Messages
	var foundPrunedC1, foundSupersededC3b, foundIntactC4b bool
	for _, m := range reqMsgs {
		for _, c := range m.Content {
			tr, ok := c.(provider.ToolResultBlock)
			if !ok {
				continue
			}
			txt := tr.Content[0].(provider.TextBlock).Text
			switch tr.CallID {
			case "c1":
				foundPrunedC1 = txt == PrunedToolNotice
			case "c3b":
				foundSupersededC3b = txt == SupersededReadNotice
			case "c4b":
				foundIntactC4b = txt == read8K
			}
		}
	}
	if !foundPrunedC1 {
		t.Fatal("expected old Turn 1 bash output (c1) to be pruned in cold-flushed request")
	}
	if !foundSupersededC3b {
		t.Fatal("expected superseded 8 KiB read (c3b) to be replaced with SupersededReadNotice")
	}
	if !foundIntactC4b {
		t.Fatal("expected latest recent read (c4b) in protected tail to remain verbatim")
	}

	// 4. Subsequent request 10s later is hot again and does NOT flush further.
	now = now.Add(10 * time.Second)
	if a.MaybeFlushColdCacheViewLatch() {
		t.Fatal("expected hot cache after Turn 7 stamped LastRequestAt")
	}
}
