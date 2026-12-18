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

func TestStage1SupersededReadsBatchCommitsAt64KiBAndEditInvalidation(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, "m", "", nil)

	// Two reads of the exact same (path, offset, limit) below 64 KiB: MUST NOT
	// commit yet (preserving upstream KV-cache prefix!).
	smallPayload := strings.Repeat("S", 20*1024)
	r1Call, r1Res := toolTurn("read", `{"path":"a.go","offset":1,"limit":100}`, smallPayload)
	r1Call.Content[0] = provider.ToolCallBlock{ID: "r1", Name: "read", Arguments: mustRaw(`{"path":"a.go","offset":1,"limit":100}`)}
	r1Res.Content[0] = provider.ToolResultBlock{CallID: "r1", Content: []provider.Content{provider.TextBlock{Text: smallPayload}}}

	r2Call, r2Res := toolTurn("read", `{"path":"a.go","offset":1,"limit":100}`, smallPayload)
	r2Call.Content[0] = provider.ToolCallBlock{ID: "r2", Name: "read", Arguments: mustRaw(`{"path":"a.go","offset":1,"limit":100}`)}
	r2Res.Content[0] = provider.ToolResultBlock{CallID: "r2", Content: []provider.Content{provider.TextBlock{Text: smallPayload}}}

	a.SetMessages([]provider.Message{
		textMsg(provider.RoleUser, "inspect a.go"),
		r1Call, r1Res,
		r2Call, r2Res,
	})

	if committed, _ := a.MaybeCommitStage1Dedup(false); committed != 0 {
		t.Fatalf("expected 0 commits below 64 KiB threshold, got %d", committed)
	}

	// Add a 50 KiB read on b.go invalidated by a subsequent edit on b.go:
	// total recoverable = 20 KiB + 50 KiB = 70 KiB >= 64 KiB -> batch commits BOTH!
	bigPayload := strings.Repeat("B", 50*1024)
	r3Call := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "r3", Name: "read", Arguments: mustRaw(`{"path":"b.go"}`)}}}
	r3Res := provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "r3", Content: []provider.Content{provider.TextBlock{Text: bigPayload}}}}}
	e1Call := provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "e1", Name: "edit", Arguments: mustRaw(`{"path":"b.go","old_text":"x","new_text":"y"}`)}}}
	e1Res := provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: "e1", Content: []provider.Content{provider.TextBlock{Text: "edited"}}}}}

	a.mu.Lock()
	a.messages = append(a.messages, r3Call, r3Res, e1Call, e1Res)
	a.mu.Unlock()

	committed, saved := a.MaybeCommitStage1Dedup(false)
	if committed != 2 || saved < Stage1SupersedeMinBytes {
		t.Fatalf("expected 2 superseded reads committed (>=64KiB), got committed=%d saved=%d", committed, saved)
	}

	proj := a.BuildContext()
	// r1Res (idx 2) and r3Res (idx 6) must be rewritten to SupersededReadNotice; r2Res (idx 4) stays verbatim!
	gotR1 := toolResultText(proj[2].Content[0].(provider.ToolResultBlock))
	gotR2 := toolResultText(proj[4].Content[0].(provider.ToolResultBlock))
	gotR3 := toolResultText(proj[6].Content[0].(provider.ToolResultBlock))
	if gotR1 != SupersededReadNotice {
		t.Fatalf("r1 not superseded: len=%d", len(gotR1))
	}
	if gotR2 != smallPayload {
		t.Fatalf("latest read r2 should remain verbatim, got len=%d", len(gotR2))
	}
	if gotR3 != SupersededReadNotice {
		t.Fatalf("r3 invalidated by edit not superseded: len=%d", len(gotR3))
	}

	// Truncating back before e1 restores r3 cleanly!
	trunc := TruncateCompaction(a.CompactionChain(), 6)
	if trunc != nil {
		if _, stillHasR3 := trunc.SupersededCalls["r3"]; stillHasR3 {
			t.Fatal("expected TruncateCompaction before edit e1 to drop r3 superseding entry")
		}
	}
}

func TestStage1CollapsesOldOversizedWriteEditArgsBelowPrunedBefore(t *testing.T) {
	t.Parallel()
	bigContent := strings.Repeat("code line\n", 700) // > 4 KiB
	oldWriteArgs, _ := json.Marshal(map[string]string{"path": "old.go", "content": bigContent})
	recentWriteArgs, _ := json.Marshal(map[string]string{"path": "recent.go", "content": bigContent})

	tail := []provider.Message{
		textMsg(provider.RoleUser, "turn 1"),
		{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: "w_old", Name: "write", Arguments: oldWriteArgs},
		}},
		{Role: provider.RoleTool, Content: []provider.Content{
			provider.ToolResultBlock{CallID: "w_old", Content: []provider.Content{provider.TextBlock{Text: "ok"}}},
		}},
		textMsg(provider.RoleUser, "turn 2"),
		{Role: provider.RoleAssistant, Content: []provider.Content{
			provider.ToolCallBlock{ID: "w_recent", Name: "write", Arguments: recentWriteArgs},
		}},
	}

	latched := ApplyViewLatchTail(tail, 0, 3)
	oldCall := latched[1].Content[0].(provider.ToolCallBlock)
	if len(oldCall.Arguments) >= 512 {
		t.Fatalf("expected old write args to collapse into compact tombstone, got len=%d", len(oldCall.Arguments))
	}
	var tomb collapsedWriteArgTombstone
	if err := json.Unmarshal(oldCall.Arguments, &tomb); err != nil {
		t.Fatalf("collapsed tombstone is not valid JSON: %v", err)
	}
	if !tomb.Collapsed || tomb.Path != "old.go" || tomb.Bytes != len(oldWriteArgs) || len(tomb.SHA256) != 64 {
		t.Fatalf("unexpected tombstone: %+v", tomb)
	}

	// Recent tail write call (>= PrunedBefore) stays verbatim.
	recentCall := latched[4].Content[0].(provider.ToolCallBlock)
	if string(recentCall.Arguments) != string(recentWriteArgs) {
		t.Fatal("recent write args at/above PrunedBefore must remain verbatim")
	}
}

func TestCalibratedContextTokensAndRecoveryBandHysteresis(t *testing.T) {
	t.Parallel()
	// 1. Calibration factor clamps to [1.0, 3.0] and anchors to lastReportedInput + delta*factor.
	got := CalibratedContextTokensEstimate(12000, 20000, 10000, 2.0, true)
	if got != 24000 {
		t.Fatalf("CalibratedContextTokensEstimate = %d, want 24000", got)
	}
	clampedHigh := CalibratedContextTokensEstimate(11000, 50000, 10000, 9.0, true)
	if clampedHigh != 53000 {
		t.Fatalf("expected factor clamped to 3.0 -> 53000, got %d", clampedHigh)
	}
	clampedLow := CalibratedContextTokensEstimate(10000, 5000, 10000, 0.5, true)
	if clampedLow != 10000 {
		t.Fatalf("expected factor >= 1.0 and >= curEst (10000), got %d", clampedLow)
	}

	// 2. Hysteresis (CompactionRecoveryBand = 0.8): window=100k, threshold=80% -> target=80k, recoveryFloor=64k.
	// If post-compaction landed at 78k (> 64k), 81k (+3k) must NOT immediately re-trigger!
	if ShouldCompactWithHysteresis(100000, 81000, 80, 78000) {
		t.Fatal("expected hysteresis to suppress immediate re-compaction at 81k after landing at 78k")
	}
	// Once it grows significantly past 78k (e.g. 88k >= 78k + 8k) OR reaches hard reserve ceiling (83.6k+), trigger!
	if !ShouldCompactWithHysteresis(100000, 88000, 80, 78000) {
		t.Fatal("expected hysteresis to trigger at hard ceiling / significant growth (88k)")
	}
	// When post-compaction dropped below 0.8 * target (e.g. 50k -> lastPost=0), triggers immediately above 80k.
	if !ShouldCompactWithHysteresis(100000, 81000, 80, 0) {
		t.Fatal("expected normal trigger when outside recovery band")
	}
}

func TestPinnedInitialGoalPreservedInTier2Rollups(t *testing.T) {
	t.Parallel()
	origGoal := "Build a lock-free LSM compaction engine with zero KV-cache regressions."
	client := &recordingWarmClient{
		forkReplies: []string{
			"## Goal\n- Era 1\n## Progress\n- step 1",
			"## Goal\n- Era 2\n## Progress\n- step 2",
			"## Goal\n- Consolidated Tier-2 preserving original intent",
		},
	}
	a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
	var msgs []provider.Message
	msgs = append(msgs, textMsg(provider.RoleUser, origGoal))
	for i := 0; i < 12; i++ {
		msgs = append(msgs,
			textMsg(provider.RoleAssistant, fmt.Sprintf("reply %d %s", i, strings.Repeat("a", 8000))),
			textMsg(provider.RoleUser, fmt.Sprintf("follow-up %d %s", i, strings.Repeat("u", 8000))),
		)
	}
	a.SetMessages(msgs)

	if _, err := a.Compact(context.Background(), 4, nil); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	chain := a.CompactionChain()
	if chain.PinnedInitialGoal != origGoal {
		t.Fatalf("PinnedInitialGoal = %q, want %q", chain.PinnedInitialGoal, origGoal)
	}

	// Build 9 active Tier-1 blocks to trigger a Tier-2 rollup and verify the
	// Tier-2 prompt and FoldBlock carry the pinned verbatim original goal!
	for i := 0; i < 9; i++ {
		chain.Blocks = append(chain.Blocks, FoldBlock{
			ID:       fmt.Sprintf("b%d", i+20),
			Tier:     1,
			StartIdx: i * 2,
			EndIdx:   (i + 1) * 2,
			Summary:  fmt.Sprintf("era %d summary", i),
		})
	}
	chain.SyncMirrors()
	a.SeedCompactionState(chain)

	var tier2Prompt string
	client2 := &recordingWarmClient{
		forkReplies: []string{"## Goal\n- Consolidated\n## Progress\n- Merged"},
	}
	a.Client = client2
	if _, err := a.maybeMergeTier2Blocks(context.Background(), chain, 200000, nil, nil); err != nil {
		t.Fatalf("maybeMergeTier2Blocks failed: %v", err)
	}
	for _, r := range client2.requests {
		if r.System == SummarizationSystemPrompt && len(r.Messages) > 0 {
			tier2Prompt = extractText(r.Messages[0])
		}
	}
	if !strings.Contains(tier2Prompt, origGoal) {
		t.Fatalf("expected Tier-2 rollup prompt to pin original user goal, got:\n%s", tier2Prompt)
	}
	foundTier2 := false
	for _, b := range chain.ActiveBlocks() {
		if b.Tier == 2 {
			foundTier2 = true
			if b.OriginalGoal != origGoal {
				t.Fatalf("Tier-2 FoldBlock.OriginalGoal = %q, want %q", b.OriginalGoal, origGoal)
			}
			rendered := formatFoldBlockMessageText(b)
			if !strings.Contains(rendered, origGoal) {
				t.Fatalf("expected rendered Tier-2 block to include OriginalGoal, got:\n%s", rendered)
			}
		}
	}
	if !foundTier2 {
		t.Fatal("expected at least one Tier-2 FoldBlock")
	}
}

func TestSpeculativePrepareFoldBlockCommitsO1AndDiscardsOnDivergence(t *testing.T) {
	t.Parallel()
	client := &recordingWarmClient{
		forkReplies: []string{
			"## Goal\n- Speculative prepared summary\n## Progress\n- Done in background",
			"## Goal\n- Fresh fallback summary after divergence",
		},
	}
	a := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
	a.Reasoning = "medium" // compactionReasoning should elevate to "high"

	var msgs []provider.Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs,
			textMsg(provider.RoleUser, fmt.Sprintf("user %d %s", i, strings.Repeat("u", 22000))),
			textMsg(provider.RoleAssistant, fmt.Sprintf("asst %d %s", i, strings.Repeat("a", 22000))),
		)
	}
	a.SetMessages(msgs) // ~88K tokens

	// Window=140k, threshold=80% -> target=112k, 72% trigger=80.6k -> triggers speculative fold!
	started := a.MaybeStartSpeculativeFold(context.Background(), 140000, 80)
	if !started {
		t.Fatal("expected MaybeStartSpeculativeFold to launch background preparation at >72% of target")
	}
	// Wait for background goroutine to complete preparation.
	deadline := time.Now().Add(3 * time.Second)
	for !a.HasPreparedFoldBlock() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !a.HasPreparedFoldBlock() {
		t.Fatal("expected speculative FoldBlock to be prepared")
	}

	client.mu.Lock()
	callsAfterSpec := len(client.requests)
	if callsAfterSpec != 1 {
		client.mu.Unlock()
		t.Fatalf("expected 1 background summarizer call, got %d", callsAfterSpec)
	}
	specReq := client.requests[0]
	client.mu.Unlock()
	if specReq.Reasoning != "high" {
		t.Fatalf("speculative summarizer Reasoning = %q, want high", specReq.Reasoning)
	}
	if len(specReq.Tools) != 1 || specReq.Tools[0].Name != submitCompactionSummaryToolName {
		t.Fatalf("expected submit_compaction_summary tool on speculative summarizer, got %+v", specReq.Tools)
	}

	// Now trigger auto-compaction on a smaller window (100k, 80% = 80k): should commit
	// the prepared FoldBlock in O(1) with ZERO additional LLM summarizer calls!
	did, err := a.MaybeAutoCompactAt(context.Background(), 100000, 80, nil)
	if err != nil || !did {
		t.Fatalf("MaybeAutoCompactAt failed: did=%v err=%v", did, err)
	}
	client.mu.Lock()
	callsAfterCommit := len(client.requests)
	client.mu.Unlock()
	if callsAfterCommit != callsAfterSpec {
		t.Fatalf("expected O(1) commit with 0 extra LLM calls, had %d -> %d calls", callsAfterSpec, callsAfterCommit)
	}
	chain := a.CompactionChain()
	if chain == nil || !strings.Contains(chain.PreviousSummary, "Speculative prepared summary") {
		t.Fatalf("expected speculative summary to be committed, got %+v", chain)
	}

	// Test divergence safety: prepare a block, mutate history inside the prepared span,
	// verify the stale prepared block is discarded and a fresh summary is produced.
	a2 := NewAgent(client, "claude-sonnet-4-6", "sys", nil)
	a2.SetMessages(msgs)
	if _, err := a2.PrepareFoldBlock(context.Background()); err != nil {
		t.Fatalf("PrepareFoldBlock failed: %v", err)
	}
	if !a2.HasPreparedFoldBlock() {
		t.Fatal("expected prepared block on a2")
	}
	// Mutate message 0 directly (simulating history divergence).
	a2.mu.Lock()
	a2.messages[0] = textMsg(provider.RoleUser, "diverged user prompt "+strings.Repeat("x", 22000))
	a2.mu.Unlock()

	beforeCalls := func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.requests)
	}()
	if _, err := a2.Compact(context.Background(), 4, nil); err != nil {
		t.Fatalf("Compact after divergence failed: %v", err)
	}
	afterCalls := func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.requests)
	}()
	if afterCalls <= beforeCalls {
		t.Fatal("expected diverged prepared block to be discarded and fresh summarizer to run")
	}
}

func TestAgentCacheKeyPropagatesToRequestsAndSummarizer(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var gotSessionIDs []string
	client := &recordingWarmClient{mainReply: "ok"}
	wrapper := &sessionIDCapturingClient{
		inner: client,
		onReq: func(req provider.Request) {
			mu.Lock()
			gotSessionIDs = append(gotSessionIDs, req.SessionID)
			mu.Unlock()
		},
	}
	a := NewAgent(wrapper, "claude-sonnet-4-6", "sys", nil)
	a.SessionID = "sess_child_123"
	a.CacheKey = "sess_root_999"

	if err := a.Prompt(context.Background(), "hello child", nil, nil); err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotSessionIDs) != 1 || gotSessionIDs[0] != "sess_root_999" {
		t.Fatalf("expected request SessionID to use shared CacheKey sess_root_999, got %v", gotSessionIDs)
	}
}

type sessionIDCapturingClient struct {
	inner provider.Client
	onReq func(provider.Request)
}

func (c *sessionIDCapturingClient) Name() string { return c.inner.Name() }
func (c *sessionIDCapturingClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	if c.onReq != nil {
		c.onReq(req)
	}
	return c.inner.Stream(ctx, req)
}
