package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

func copyVisionStateInto(dst, src *CompactionState, maxLen int) {
	if dst == nil || src == nil {
		return
	}
	if len(src.ImageDigests) > 0 {
		dst.ImageDigests = maps.Clone(src.ImageDigests)
	}
	if len(src.EvictedImages) > 0 {
		dst.EvictedImages = pruneEvictedImagesAbove(src.EvictedImages, maxLen)
	}
	if len(src.SupersededCalls) > 0 {
		dst.SupersededCalls = pruneSupersededCallsAbove(src.SupersededCalls, maxLen)
	}
	if src.PinnedInitialGoal != "" {
		dst.PinnedInitialGoal = src.PinnedInitialGoal
	}
	if src.LastReportedInputTokens > 0 {
		dst.LastReportedInputTokens = src.LastReportedInputTokens
		dst.LastReportedEstTokens = src.LastReportedEstTokens
	}
	if src.UnderestimateFactor >= 1.0 {
		dst.UnderestimateFactor = src.UnderestimateFactor
	}
	if src.LearnedMaxImages != nil {
		v := *src.LearnedMaxImages
		dst.LearnedMaxImages = &v
	}
	if src.LearnedContextWindow > 0 {
		dst.LearnedContextWindow = src.LearnedContextWindow
		dst.LearnedContextModel = src.LearnedContextModel
	}
}

// SpeculativeCompactTriggerPct is the percentage of the auto-compact target
// threshold (~72%) at which a single non-blocking background goroutine begins
// preparing the next Tier-1 FoldBlock so auto-compaction can commit in O(1).
const SpeculativeCompactTriggerPct = 72

type preparedFoldBlock struct {
	block           FoldBlock
	spanStartGlobal int
	spanEndGlobal   int
	spanFingerprint string
	imageDigests    map[string]string
	usage           provider.Usage
}

const (
	warmForkHeadroomMargin  = 256
	warmForkMinHeadroom     = 2048
	warmForkReasoningBuffer = 4096
	// warmForkMaxSpans caps how many sequential Tier-1 spans use the full-prefix
	// warm-fork path. For 1–2 spans (steady-state incremental compaction),
	// warm-fork reuses the live KV cache cleanly; for 3+ bulk spans (e.g. 7–11
	// spans at 524k), standalone per-span summarization avoids repeating full
	// live-prefix uploads and future-era bleed.
	warmForkMaxSpans = 2

	// standaloneSummarizerMaxTokens gives generous headroom for standalone
	// compaction summaries (raised further for "high" reasoning budget + output
	// reserve and clamped to Agent.MaxTokens when configured).
	standaloneSummarizerMaxTokens = 16384

	submitCompactionSummaryToolName = "submit_compaction_summary"
)

var (
	standaloneSummarizerMaxAttempts = 3

	submitCompactionSummaryTool = provider.Tool{
		Name:        submitCompactionSummaryToolName,
		Description: "Submit the complete structured compaction summary preserving all required sections, file paths, decisions, errors, and next steps.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string","description":"Complete structured compaction summary preserving all required sections, file paths, decisions, errors, and next steps."}},"required":["summary"],"additionalProperties":false}`),
	}
)

// compactionReasoning returns "high" whenever the session has reasoning enabled
// (including "minimum", "low", "medium", "high", "xhigh", "max"), and "" when
// reasoning is disabled ("", "off", "none", etc.).
func compactionReasoning(sessionReasoning string) string {
	if provider.NormalizeReasoning(sessionReasoning) == "" {
		return ""
	}
	return "high"
}

// warmForkCompactionReasoning returns the reasoning tier for warm-fork
// compaction: preserves the parent's "high"/"xhigh"/"max" tier so Anthropic's
// thinking/effort KV-cache prefix stays byte-identical, elevates lower enabled
// tiers ("minimum"/"low"/"medium") to compactionReasoning ("high"), and keeps
// "" when reasoning is disabled.
func warmForkCompactionReasoning(sessionReasoning string) string {
	switch norm := provider.NormalizeReasoning(sessionReasoning); norm {
	case "":
		return ""
	case "high", "xhigh", "max":
		return norm
	default:
		return compactionReasoning(sessionReasoning)
	}
}

// summarizerHeartbeatInterval controls periodic empty liveness pulses emitted
// to sink while a summarizer/warm-fork call is in flight (adjustable in tests).
var summarizerHeartbeatInterval = 15 * time.Second

var (
	errSummarizerToolCall           = errors.New("summarizer attempted a tool call")
	errWarmForkInsufficientHeadroom = errors.New("warm-prefix fork skipped: insufficient context window headroom")
)

var warmForkLatchErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhttp 5\d\d\b`),
	regexp.MustCompile(`(?i)\bstatus code 5\d\d\b`),
	regexp.MustCompile(`(?i)\b(?:500|502|503|504|520|522|524|529)\b[^\n]{0,40}(?:timeout|gateway|unavailable|error|overload|bad gateway)`),
	regexp.MustCompile(`(?i)(?:gateway|upstream|request|read|stream|client)[^\n]{0,20}timed?\s*out`),
	regexp.MustCompile(`(?i)\b(?:gateway timeout|upstream timeout|bad gateway|service unavailable|deadline exceeded|context deadline exceeded)\b`),
	regexp.MustCompile(`(?i)\b(?:unexpected eof|connection reset|broken pipe|stream idle)\b`),
}

func shouldLatchSkipWarmFork(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errWarmForkInsufficientHeadroom) ||
		errors.Is(err, errSummarizerToolCall) ||
		errors.Is(err, context.DeadlineExceeded) ||
		IsContextOverflow(err) ||
		ClassifyVisionOrPayloadError(err) != nil ||
		isOpaqueBadRequestError(err) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	for _, p := range warmForkLatchErrorPatterns {
		if p.MatchString(msg) {
			return true
		}
	}
	return false
}

func warmForkSafetyPad(window int) int {
	if window <= 0 {
		return warmForkHeadroomMargin
	}
	pad := window / 256
	if pad < warmForkHeadroomMargin {
		pad = warmForkHeadroomMargin
	}
	if pad > 4096 {
		pad = 4096
	}
	if maxPad := max(1, window/8); pad > maxPad {
		pad = maxPad
	}
	return pad
}

func warmForkRequiredHeadroom(reasoning string, maxTokens int) int {
	req := warmForkMinHeadroom
	if level := provider.NormalizeReasoning(reasoning); level != "" {
		rb := provider.ReasoningBudget(level)
		if maxTokens > 0 {
			outputReserve := min(warmForkReasoningBuffer, max(1024, maxTokens/4))
			if maxBudget := max(0, maxTokens-outputReserve); rb > maxBudget {
				rb = maxBudget
			}
			if need := rb + outputReserve; need > req {
				req = need
			}
		} else if need := rb + warmForkReasoningBuffer; need > req {
			req = need
		}
	}
	return req
}

type compactOptions struct {
	keepTail         int
	keepRecentTokens int
	forceCut         bool
	skipWarmFork     bool
	thresholdPct     int
}

// Compact summarizes older raw transcript spans into append-only FoldBlocks
// and advances the compaction chain head without mutating a.messages.
//
// keepTail, when > 0, specifies an explicit tail message count to retain
// (manual /compact and unit tests). When keepTail <= 0, the hybrid keep floor
// (20K..40K tokens) selects the retained suffix.
func (a *Agent) Compact(ctx context.Context, keepTail int, sink func(delta string)) (string, error) {
	return a.compactWithOptions(ctx, compactOptions{
		keepTail: keepTail,
		forceCut: keepTail > 0,
	}, sink)
}

// CompactToTokenBudget compacts the transcript so the retained raw tail stays
// near keepRecentTokens, slicing folded history into ~45K-token immutable
// Tier-1 FoldBlocks and running Tier-2 rollups when needed.
func (a *Agent) CompactToTokenBudget(ctx context.Context, keepRecentTokens int, onProgress func(string)) (string, error) {
	if keepRecentTokens <= 0 {
		keepRecentTokens = CompactionKeepRecentTokens
	}
	return a.compactWithOptions(ctx, compactOptions{
		keepRecentTokens: keepRecentTokens,
		forceCut:         true,
	}, onProgress)
}

// CompactOverflow runs reactive overflow compaction: skips warm-prefix fork
// uploads (since the live prefix just exceeded the upstream model's context
// ceiling) and summarizes directly via bounded standalone chunks / mechanical
// fallback so a 450k-token prefix is never re-uploaded N times in a row.
func (a *Agent) CompactOverflow(ctx context.Context, keepRecentTokens int, onProgress func(string)) (string, error) {
	if keepRecentTokens <= 0 {
		keepRecentTokens = CompactionKeepRecentTokens / 2
	}
	return a.compactWithOptions(ctx, compactOptions{
		keepRecentTokens: keepRecentTokens,
		forceCut:         true,
		skipWarmFork:     true,
	}, onProgress)
}

func (a *Agent) compactWithOptions(ctx context.Context, opts compactOptions, sink func(delta string)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	prevState := a.compactionStateLocked()
	configuredWindow := a.contextWindow
	system := combineSystemPrompt(a.System, a.SystemDynamic)
	toolSpecs := a.Tools.Specs()
	a.mu.Unlock()
	window := a.EffectiveContextWindow(configuredWindow)

	if len(history) == 0 {
		return "", fmt.Errorf("nothing to compact")
	}
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}
	totalLen := baseMsgIdx + len(history)

	projected := projectMessagesAt(history, baseMsgIdx, prevState)
	if len(projected) < CompactionMinMessages && !opts.forceCut && !needsTier2Merge(prevState.ActiveBlocks(), window) {
		return "", fmt.Errorf("nothing to compact: transcript below minimum (%d messages)", CompactionMinMessages)
	}

	workingState := &CompactionState{}
	carryOverSummary := ""
	if prevState != nil {
		workingState = prevState.Clone()
		if len(workingState.Blocks) == 0 {
			synthetic, legacyKeepFrom := projectionAnchorAt(workingState, baseMsgIdx, len(history))
			if synthetic && legacyKeepFrom > baseMsgIdx {
				localKeep := legacyKeepFrom - baseMsgIdx
				rawSpan := history[:localKeep]
				ops := ExtractFileOps(rawSpan)
				ops.Read = MergeFileOps(workingState.ReadFiles, ops.Read)
				ops.Modified = MergeFileOps(workingState.ModifiedFiles, ops.Modified)
				legacyBlock := FoldBlock{
					ID:             workingState.allocBlockID(),
					Tier:           1,
					StartIdx:       baseMsgIdx,
					EndIdx:         legacyKeepFrom,
					Topic:          deriveBlockTopic(rawSpan, workingState.PreviousSummary),
					Summary:        strings.TrimSpace(workingState.PreviousSummary),
					ReadFiles:      ops.Read,
					ModifiedFiles:  ops.Modified,
					FileSpans:      ExtractFileSpans(rawSpan),
					ActivatedTools: collectActivatedTools(rawSpan),
					FailedCommands: ExtractFailedCommands(rawSpan),
					RawTokens:      provider.ContextTokens("", nil, rawSpan),
					CreatedAt:      time.Now().UnixMilli(),
				}
				legacyBlock.BlockTokens = estimateFoldBlockTokens(legacyBlock)
				workingState.Blocks = append(workingState.Blocks, legacyBlock)
				workingState.SyncMirrors()
			} else if legacyKeepFrom == baseMsgIdx && strings.TrimSpace(workingState.PreviousSummary) != "" {
				carryOverSummary = strings.TrimSpace(workingState.PreviousSummary)
			} else if !synthetic {
				// No compacted prefix yet (or corrupt legacy anchor): preserve any
				// cached visual digests, evicted wire latches, and learned image caps.
				workingState = &CompactionState{}
				copyVisionStateInto(workingState, prevState, totalLen)
			}
		} else if ok, _ := projectionAnchorAt(workingState, baseMsgIdx, len(history)); !ok {
			workingState = TruncateCompaction(workingState, totalLen)
			if workingState == nil {
				workingState = &CompactionState{}
				copyVisionStateInto(workingState, prevState, totalLen)
			}
		}
	}

	// Pin the verbatim initial user goal (<= 2 KiB) so Tier-2 rollups never
	// drift from the user's original intent even after early turns leave RAM.
	if workingState.PinnedInitialGoal == "" {
		if goal := ExtractInitialUserGoal(history); goal != "" {
			workingState.PinnedInitialGoal = goal
		}
	}

	globalStart := baseMsgIdx
	if len(workingState.Blocks) > 0 {
		if ok, kf := projectionAnchorAt(workingState, baseMsgIdx, len(history)); ok {
			globalStart = kf
		}
	}
	tryRollupOnly := func(noCutErr error) (string, error) {
		active := workingState.ActiveBlocks()
		if !needsTier2Merge(active, window) {
			return "", noCutErr
		}
		if window > 0 && !opts.forceCut {
			used := provider.ContextTokens(system, toolSpecs, projected)
			if used < compactTargetTokens(window, opts.thresholdPct) {
				return "", noCutErr
			}
		}
		beforeBlocks := len(workingState.Blocks)
		var mergeTotal, mergeUncommitted provider.Usage
		_, err := a.maybeMergeTier2Blocks(ctx, workingState, window, sink, func(batchUsage provider.Usage, hasMore bool) {
			mergeTotal = mergeTotal.Add(batchUsage)
			mergeUncommitted = mergeUncommitted.Add(batchUsage)
			if hasMore {
				a.commitCompactionState(workingState, prevState, history, baseMsgIdx, globalStart, opts, mergeTotal, mergeUncommitted, false)
				mergeUncommitted = provider.Usage{}
			}
		})
		if err != nil {
			return "", err
		}
		if len(workingState.Blocks) <= beforeBlocks {
			return "", noCutErr
		}
		return a.commitCompactionState(workingState, prevState, history, baseMsgIdx, globalStart, opts, mergeTotal, mergeUncommitted, false), nil
	}

	localStart := globalStart - baseMsgIdx
	if localStart < 0 {
		localStart = 0
		globalStart = baseMsgIdx
	}
	if localStart >= len(history) {
		return tryRollupOnly(fmt.Errorf("nothing to compact: keep-tail covers the whole transcript"))
	}

	unfolded := history[localStart:]
	latchedUnfolded := ApplyViewLatchTailWithState(unfolded, globalStart, workingState)
	latchedUnfolded = projectWireImagesTail(latchedUnfolded, globalStart, workingState)

	localCut := 0
	if opts.keepTail > 0 {
		localCut = len(unfolded) - opts.keepTail
		if localCut <= 0 {
			localCut = len(unfolded) / 2
			if localCut <= 0 && len(unfolded) >= 2 {
				localCut = 1
			}
		}
		localCut = adjustPairSafeLocalCut(unfolded, localCut)
	} else {
		keepTokens := opts.keepRecentTokens
		if keepTokens <= 0 {
			keepTokens = hybridKeepFloor(projected)
		}
		_, perMsg := provider.ContextTokensByMessage(system, toolSpecs, latchedUnfolded)
		localCut = FindCutPointMsgs(latchedUnfolded, keepTokens, perMsg).Index
		if localCut <= 0 {
			if opts.forceCut && len(unfolded) >= 2 {
				localCut = adjustPairSafeLocalCut(unfolded, max(1, len(unfolded)/2))
			} else {
				return tryRollupOnly(fmt.Errorf("nothing to compact: transcript fits under the keep floor"))
			}
		}
	}

	if localCut <= 0 {
		return tryRollupOnly(fmt.Errorf("nothing to compact: transcript fits under the keep floor"))
	}
	localCutIdx := localStart + localCut
	if localCutIdx > len(history) {
		localCutIdx = len(history)
	}
	if localCutIdx >= len(history) {
		return tryRollupOnly(fmt.Errorf("nothing to compact: keep-tail covers the whole transcript"))
	}
	globalCutIdx := baseMsgIdx + localCutIdx

	// O(1) commit fast-path: if a speculative background PrepareFoldBlock
	// cleanly prefixes [globalStart, globalCutIdx) with an identical message
	// fingerprint, adopt it immediately without running another LLM call!
	var totalUsage provider.Usage
	var uncommittedUsage provider.Usage
	usedSpeculative := false
	if carryOverSummary == "" {
		if prep, ok := a.takeMatchingPreparedFoldBlock(ctx, history, baseMsgIdx, globalStart, globalCutIdx); ok {
			blk := prep.block.clone()
			blk.ID = workingState.allocBlockID()
			blk.CreatedAt = time.Now().UnixMilli()
			if len(prep.imageDigests) > 0 {
				if workingState.ImageDigests == nil {
					workingState.ImageDigests = make(map[string]string, len(prep.imageDigests))
				}
				for k, v := range prep.imageDigests {
					workingState.ImageDigests[k] = v
				}
			}
			workingState.Blocks = append(workingState.Blocks, blk)
			totalUsage = totalUsage.Add(prep.usage)
			uncommittedUsage = uncommittedUsage.Add(prep.usage)
			usedSpeculative = true
			globalStart = prep.spanEndGlobal
			localStart = globalStart - baseMsgIdx
			workingState.SyncMirrors()
		}
	}

	var spans [][2]int
	if usedSpeculative && localStart >= localCutIdx {
		// Speculative block covered the entire cut window: O(1) commit!
		globalCutIdx = globalStart
	} else if usedSpeculative && !opts.forceCut && window > 0 {
		// Check whether adopting the speculative FoldBlock already brought
		// projected context comfortably under the compaction target.
		candProj := projectMessagesAt(history, baseMsgIdx, workingState)
		candTokens := provider.ContextTokens(system, toolSpecs, candProj)
		if !ShouldCompactAt(window, candTokens, opts.thresholdPct) {
			globalCutIdx = globalStart
		} else {
			spans = sliceFoldSpansWithState(history, localStart, localCutIdx, baseMsgIdx, workingState, FoldBlockTargetTokens)
		}
	} else {
		spans = sliceFoldSpansWithState(history, localStart, localCutIdx, baseMsgIdx, workingState, FoldBlockTargetTokens)
	}
	if len(spans) == 0 && !usedSpeculative {
		return tryRollupOnly(fmt.Errorf("nothing to compact"))
	}

	// Ensure visual digests exist for any ImageBlocks being folded into FoldBlocks.
	if len(spans) > 0 {
		prevDigestCount := len(workingState.ImageDigests)
		a.ensureSpanImageDigestsAt(ctx, history, baseMsgIdx, localStart, localCutIdx, workingState, sink)
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(workingState.ImageDigests) > prevDigestCount {
			a.persistImageDigests(workingState.ImageDigests)
		}
	}

	skipWarmFork := opts.skipWarmFork || len(spans) > warmForkMaxSpans
	// Capture the live pre-compaction warm prefix ONCE before any incremental
	// span commits advance a.compactionState, so Span 2 still hits Span 1's
	// exact KV cache prefix instead of re-prefilling [b1, msg[sp1.end:]...].
	var frozenWarm *warmForkPrefix
	if len(spans) > 0 && !skipWarmFork && a.hasLivePrefixState() {
		frozenWarm = a.snapshotWarmForkPrefix(workingState.ImageDigests)
	}
	var extraCtx string
	a.mu.Lock()
	extraFn := a.CompactionExtraContext
	a.mu.Unlock()
	if extraFn != nil {
		extraCtx = strings.TrimSpace(extraFn())
	}
	for spanIdx, sp := range spans {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		localCStart, localCEnd := sp[0], sp[1]
		globalCStart, globalCEnd := baseMsgIdx+localCStart, baseMsgIdx+localCEnd
		isFinalSpan := spanIdx == len(spans)-1
		carry := ""
		if spanIdx == 0 {
			carry = carryOverSummary
		}
		spanExtra := ""
		if isFinalSpan {
			spanExtra = extraCtx
		}

		blockSummary, spanUsage, err := a.summarizeSpanWithWarmOpt(ctx, history, baseMsgIdx, localCStart, localCEnd, localCutIdx, isFinalSpan, carry, spanExtra, workingState.ImageDigests, frozenWarm, &skipWarmFork, sink)
		if err != nil {
			return "", err
		}
		totalUsage = totalUsage.Add(spanUsage)
		uncommittedUsage = uncommittedUsage.Add(spanUsage)

		chunk := history[localCStart:localCEnd]
		ops := ExtractFileOps(chunk)
		if spanIdx == 0 && carry != "" && prevState != nil {
			ops.Read = MergeFileOps(prevState.ReadFiles, ops.Read)
			ops.Modified = MergeFileOps(prevState.ModifiedFiles, ops.Modified)
		}
		rawToks := provider.ContextTokens("", nil, chunk)
		blk := FoldBlock{
			ID:             workingState.allocBlockID(),
			Tier:           1,
			StartIdx:       globalCStart,
			EndIdx:         globalCEnd,
			Topic:          deriveBlockTopic(chunk, blockSummary),
			Summary:        blockSummary,
			ReadFiles:      ops.Read,
			ModifiedFiles:  ops.Modified,
			FileSpans:      ExtractFileSpans(chunk),
			ActivatedTools: collectActivatedTools(chunk),
			FailedCommands: ExtractFailedCommands(chunk),
			RawTokens:      rawToks,
			CreatedAt:      time.Now().UnixMilli(),
		}
		blk.BlockTokens = estimateFoldBlockTokens(blk)

		// Enforce NET_SHRINK_TOLERANCE: if the model regurgitated content past
		// the allowed token budget, fall back deterministically to MechanicalBlockSummary.
		if exceedsShrinkBudget(rawToks, blk.BlockTokens) {
			mech := MechanicalBlockSummaryWithDigests(chunk, globalCStart, globalCEnd, workingState.ImageDigests)
			if carry != "" && !strings.Contains(mech, carry) {
				mech = carry + "\n\n---\n\n" + mech
			}
			blk.Summary = mech
			blk.Topic = deriveBlockTopic(chunk, mech)
			blk.BlockTokens = estimateFoldBlockTokens(blk)
		}
		if spanExtra != "" && !strings.Contains(blk.Summary, spanExtra) {
			blk.Summary = strings.TrimRight(blk.Summary, "\n") + "\n\n" + spanExtra
			blk.BlockTokens = estimateFoldBlockTokens(blk)
		}

		workingState.Blocks = append(workingState.Blocks, blk)

		// Incrementally persist completed Tier-1 spans + ImageDigests before
		// starting subsequent spans or Tier-2 rollups so a mid-compaction cancel
		// preserves all already-folded spans cleanly without corrupting KeepFrom.
		if !isFinalSpan || needsTier2Merge(workingState.ActiveBlocks(), window) {
			a.commitCompactionState(workingState, prevState, history, baseMsgIdx, globalCEnd, opts, totalUsage, uncommittedUsage, false)
			uncommittedUsage = provider.Usage{}
		}
	}

	// Run Tier-2 merge rollup when active block count > 8 or active block
	// tokens exceed 15% of the model context window.
	_, err := a.maybeMergeTier2Blocks(ctx, workingState, window, sink, func(batchUsage provider.Usage, hasMore bool) {
		totalUsage = totalUsage.Add(batchUsage)
		uncommittedUsage = uncommittedUsage.Add(batchUsage)
		if hasMore {
			a.commitCompactionState(workingState, prevState, history, baseMsgIdx, globalCutIdx, opts, totalUsage, uncommittedUsage, false)
			uncommittedUsage = provider.Usage{}
		}
	})
	if err != nil {
		return "", err
	}

	return a.commitCompactionState(workingState, prevState, history, baseMsgIdx, globalCutIdx, opts, totalUsage, uncommittedUsage, true), nil
}

func (a *Agent) persistImageDigests(digests map[string]string) {
	if len(digests) == 0 {
		return
	}
	a.mu.Lock()
	cur := a.compactionStateLocked()
	if cur == nil {
		cur = &CompactionState{}
	}
	changed := false
	if cur.ImageDigests == nil {
		cur.ImageDigests = make(map[string]string, len(digests))
	}
	for k, v := range digests {
		if cur.ImageDigests[k] != v {
			cur.ImageDigests[k] = v
			changed = true
		}
	}
	var (
		onState   func(*CompactionState)
		snapState *CompactionState
	)
	if changed {
		a.setCompactionStateLocked(cur)
		a.rev++
		onState = a.OnCompactionState
		snapState = cur.Clone()
	}
	a.mu.Unlock()
	if onState != nil && snapState != nil {
		onState(snapState)
	}
}

func (a *Agent) commitCompactionState(
	workingState *CompactionState,
	prevState *CompactionState,
	history []provider.Message,
	baseMsgIdx int,
	globalCutIdx int,
	opts compactOptions,
	totalUsage provider.Usage,
	deltaUsage provider.Usage,
	updateLatch bool,
) string {
	prevCount := 0
	prevPrunedBefore := 0
	if prevState != nil {
		prevCount = prevState.Count
		prevPrunedBefore = prevState.PrunedBefore
	}
	workingState.Count = prevCount + 1

	if updateLatch {
		protectBudget := PruneProtectTokens
		if opts.keepRecentTokens > 0 && opts.keepRecentTokens < protectBudget {
			protectBudget = opts.keepRecentTokens
		}
		workingState.PrunedBefore = max(prevPrunedBefore, ComputeLatchWatermarkAt(history, baseMsgIdx, globalCutIdx, protectBudget))
		// At compaction boundaries, also commit any accumulated superseded read
		// dedups in the kept tail so we amortize them into the same cache boundary.
		if cands, _ := FindSupersededReadsAt(history, baseMsgIdx, globalCutIdx, workingState.SupersededCalls, workingState.PrunedBefore); len(cands) > 0 {
			if workingState.SupersededCalls == nil {
				workingState.SupersededCalls = make(map[string]SupersededCall, len(cands))
			}
			for k, v := range cands {
				workingState.SupersededCalls[k] = v
			}
		}
	} else {
		workingState.PrunedBefore = max(prevPrunedBefore, workingState.PrunedBefore)
	}
	workingState.SyncMirrors()
	hasTotalUsage := totalUsage.InputTokens > 0 || totalUsage.OutputTokens > 0 ||
		totalUsage.CacheReadTokens > 0 || totalUsage.CacheWriteTokens > 0
	if hasTotalUsage {
		uCopy := totalUsage
		workingState.Usage = &uCopy
	}
	hasDeltaUsage := deltaUsage.InputTokens > 0 || deltaUsage.OutputTokens > 0 ||
		deltaUsage.CacheReadTokens > 0 || deltaUsage.CacheWriteTokens > 0

	a.mu.Lock()
	a.setCompactionStateLocked(workingState)
	a.notePrefixShiftLocked()
	a.rev++
	onState := a.OnCompactionState
	onReadLedgerReset := a.OnReadLedgerReset
	onPostCompaction := a.OnPostCompactionReminder
	compactionRev := workingState.Count
	var (
		cum     provider.Usage
		onUsage func(provider.Usage)
	)
	if hasDeltaUsage {
		cum = a.cost.Add(deltaUsage)
		onUsage = a.OnUsage
	}
	a.mu.Unlock()

	if hasDeltaUsage && onUsage != nil {
		onUsage(cum)
	}

	if onState != nil {
		onState(a.CompactionChain())
	}
	if onReadLedgerReset != nil {
		onReadLedgerReset()
	}
	if onPostCompaction != nil {
		if reminder := strings.TrimSpace(onPostCompaction(compactionRev)); reminder != "" {
			a.appendNudgeWithMeta(reminder, map[string]string{"goal_delivery": "compaction_reanchor"}, nil)
		}
	}

	return workingState.PreviousSummary
}

func adjustPairSafeLocalCut(unfolded []provider.Message, localCut int) int {
	if localCut <= 0 || localCut >= len(unfolded) {
		return localCut
	}
	return pairSafeCutIndex(unfolded, localCut)
}

// sliceFoldSpans partitions history[rawStart:rawCutIdx] into contiguous
// ~targetTokens Tier-1 spans along pair-safe (and preferably user-turn)
// boundaries without splitting tool_use/tool_result pairs.
func sliceFoldSpans(history []provider.Message, rawStart, rawCutIdx, targetTokens int) [][2]int {
	return sliceFoldSpansWithState(history, rawStart, rawCutIdx, 0, nil, targetTokens)
}

func sliceFoldSpansWithState(history []provider.Message, rawStart, rawCutIdx, baseMsgIdx int, state *CompactionState, targetTokens int) [][2]int {
	if rawCutIdx <= rawStart {
		return nil
	}
	if targetTokens <= 0 {
		targetTokens = FoldBlockTargetTokens
	}
	spanMsgs := history[rawStart:rawCutIdx]
	countedMsgs := spanMsgs
	if state != nil {
		globalOffset := max(0, baseMsgIdx) + rawStart
		if state.PrunedBefore > globalOffset || len(state.SupersededCalls) > 0 {
			countedMsgs = ApplyViewLatchTailWithState(countedMsgs, globalOffset, state)
		}
		countedMsgs = projectWireImagesTail(countedMsgs, globalOffset, state)
	}
	_, perMsg := provider.ContextTokensByMessage("", nil, countedMsgs)
	aligned := len(perMsg) == len(countedMsgs)

	prefixSum := make([]int, len(countedMsgs)+1)
	for i := range countedMsgs {
		t := 0
		if aligned {
			t = perMsg[i]
		} else {
			t = provider.ContextTokens("", nil, countedMsgs[i:i+1])
		}
		if t < 0 {
			t = 0
		}
		prefixSum[i+1] = prefixSum[i] + t
	}
	rangeToks := func(a, b int) int {
		if b <= a {
			return 0
		}
		return prefixSum[b] - prefixSum[a]
	}

	var out [][2]int
	pos := 0
	for pos < len(spanMsgs) {
		if rangeToks(pos, len(spanMsgs)) <= targetTokens {
			out = append(out, [2]int{rawStart + pos, rawCutIdx})
			break
		}

		end := pos + 1
		for end < len(spanMsgs) && rangeToks(pos, end+1) <= targetTokens {
			end++
		}

		// Never split an assistant tool call from any of its tool results.
		end = walkForwardPairSafe(spanMsgs, end)

		if end < len(spanMsgs) && !isUserBoundary(spanMsgs[end]) {
			snapped := -1
			for u := end; u > pos; u-- {
				if isUserBoundary(spanMsgs[u]) && isPairSafeCut(spanMsgs, u) && rangeToks(pos, u) >= targetTokens/2 {
					snapped = u
					break
				}
			}
			if snapped < 0 {
				for u := end + 1; u < len(spanMsgs); u++ {
					if rangeToks(end, u) > targetTokens/3 {
						break
					}
					if isUserBoundary(spanMsgs[u]) && isPairSafeCut(spanMsgs, u) {
						snapped = u
						break
					}
				}
			}
			if snapped > pos {
				end = snapped
			}
		}

		// Avoid leaving a tiny trailing sliver when absorbing it stays reasonable.
		if end < len(spanMsgs) && rangeToks(end, len(spanMsgs)) < targetTokens/4 && rangeToks(pos, len(spanMsgs)) <= targetTokens*3/2 {
			end = len(spanMsgs)
		}

		out = append(out, [2]int{rawStart + pos, rawStart + end})
		pos = end
	}
	return out
}

func (a *Agent) summarizeSpanWithWarmOpt(
	ctx context.Context,
	history []provider.Message,
	baseMsgIdx int,
	localCStart, localCEnd, localCutIdx int,
	isFinalSpan bool,
	carryOverSummary string,
	extraContext string,
	digests map[string]string,
	frozenWarm *warmForkPrefix,
	skipWarmFork *bool,
	sink func(delta string),
) (string, provider.Usage, error) {
	var totalUsage provider.Usage
	chunk := history[localCStart:localCEnd]
	globalCStart := baseMsgIdx + localCStart
	globalCEnd := baseMsgIdx + localCEnd

	// Check whether this final span splits an active user turn at localCutIdx.
	if isFinalSpan && localCutIdx < len(history) && !isUserBoundary(history[localCutIdx]) {
		turnStart := findTurnStartIndex(history, localCutIdx)
		if turnStart > localCStart && turnStart < localCEnd {
			globalTurnStart := baseMsgIdx + turnStart
			histChunk := history[localCStart:turnStart]
			histSummary, u1, err := a.summarizeChunkWithWarmOpt(ctx, histChunk, globalCStart, globalTurnStart, false, carryOverSummary, "", digests, frozenWarm, skipWarmFork, sink)
			if err != nil {
				return "", totalUsage, err
			}
			totalUsage = totalUsage.Add(u1)

			prefixChunk := history[turnStart:localCEnd]
			prefixSummary, u2, err := a.summarizeChunkWithWarmOpt(ctx, prefixChunk, globalTurnStart, globalCEnd, true, "", extraContext, digests, frozenWarm, skipWarmFork, sink)
			if err != nil {
				return "", totalUsage, err
			}
			totalUsage = totalUsage.Add(u2)
			combined := fmt.Sprintf("%s\n\n---\n\n**Turn Context (split turn):**\n\n%s", strings.TrimSpace(histSummary), strings.TrimSpace(prefixSummary))
			return combined, totalUsage, nil
		}
		if turnStart < localCStart && carryOverSummary != "" {
			prefixSummary, u2, err := a.summarizeChunkWithWarmOpt(ctx, chunk, globalCStart, globalCEnd, true, "", extraContext, digests, frozenWarm, skipWarmFork, sink)
			if err != nil {
				return "", totalUsage, err
			}
			totalUsage = totalUsage.Add(u2)
			combined := fmt.Sprintf("%s\n\n---\n\n**Turn Context (split turn):**\n\n%s", carryOverSummary, strings.TrimSpace(prefixSummary))
			return combined, totalUsage, nil
		}
		if turnStart >= 0 && turnStart < localCStart {
			prefixSummary, u2, err := a.summarizeChunkWithWarmOpt(ctx, chunk, globalCStart, globalCEnd, true, "", extraContext, digests, frozenWarm, skipWarmFork, sink)
			if err != nil {
				return "", totalUsage, err
			}
			totalUsage = totalUsage.Add(u2)
			return "**Turn Context (split turn):**\n\n" + strings.TrimSpace(prefixSummary), totalUsage, nil
		}
	}

	summary, u, err := a.summarizeChunkWithWarmOpt(ctx, chunk, globalCStart, globalCEnd, false, carryOverSummary, extraContext, digests, frozenWarm, skipWarmFork, sink)
	totalUsage = totalUsage.Add(u)
	if err != nil {
		return "", totalUsage, err
	}
	if carryOverSummary != "" && !strings.Contains(summary, carryOverSummary) {
		summary = carryOverSummary + "\n\n---\n\n" + summary
	}
	return summary, totalUsage, nil
}

func (a *Agent) hasLivePrefixState() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.System != "" || len(a.Tools) > 0 || a.RequestMessages != nil
}

func (a *Agent) summarizeChunkWithWarmOpt(
	ctx context.Context,
	chunk []provider.Message,
	cStart, cEnd int,
	isTurnPrefix bool,
	carryOverSummary string,
	extraContext string,
	digests map[string]string,
	frozenWarm *warmForkPrefix,
	skipWarmFork *bool,
	sink func(delta string),
) (string, provider.Usage, error) {
	var totalUsage provider.Usage
	if err := ctx.Err(); err != nil {
		return "", totalUsage, err
	}
	if a.Client == nil {
		return MechanicalBlockSummaryWithDigests(chunk, cStart, cEnd, digests), totalUsage, nil
	}

	checkpoints := ExtractSummaryCheckpoints(chunk)
	tryStandalone := !a.hasLivePrefixState() || (skipWarmFork != nil && *skipWarmFork)

	if !tryStandalone {
		text, stopLen, u, err := a.runForkedSummarizer(ctx, chunk, cStart, cEnd, checkpoints, isTurnPrefix, false, extraContext, digests, frozenWarm, sink)
		totalUsage = totalUsage.Add(u)
		if err == nil && stopLen {
			if ctx.Err() != nil {
				return "", totalUsage, ctx.Err()
			}
			text2, stopLen2, u2, err2 := a.runForkedSummarizer(ctx, chunk, cStart, cEnd, checkpoints, isTurnPrefix, true, extraContext, digests, frozenWarm, sink)
			totalUsage = totalUsage.Add(u2)
			if err2 == nil && !stopLen2 && strings.TrimSpace(text2) != "" {
				return strings.TrimSpace(text2), totalUsage, nil
			}
			if ctx.Err() != nil {
				return "", totalUsage, ctx.Err()
			}
			// Warm-prefix fork truncated even on concise retry: latch skipWarmFork
			// so subsequent spans/split-turn prefixes in this pass go straight to standalone.
			if skipWarmFork != nil {
				*skipWarmFork = true
			}
			tryStandalone = true
		} else if err == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text), totalUsage, nil
		} else {
			if ctx.Err() != nil {
				return "", totalUsage, ctx.Err()
			}
			if skipWarmFork != nil && (shouldLatchSkipWarmFork(err) || (err == nil && strings.TrimSpace(text) == "")) {
				// Live prefix overflowed, lacked output headroom, hit 5xx/504/timeout,
				// attempted a tool call, returned empty output, or was rejected:
				// latch skipWarmFork for all subsequent spans in this compaction pass so
				// we never repeat slow/failing warm-fork uploads across Spans 2..N.
				*skipWarmFork = true
			}
			// Always fall back to pixel-free standalone runSummarizer (using
			// SerializeConversationWithDigests) on ANY warm-prefix failure
			// before degrading to MechanicalBlockSummary.
			tryStandalone = true
		}
	}

	if tryStandalone {
		prompt := buildStandalonePrompt(chunk, checkpoints, isTurnPrefix, carryOverSummary, extraContext, digests, serializeBlockBudgetBytes, serializeArgsBudgetBytes, false)
		text, stopLen, u, err := a.runSummarizer(ctx, prompt, sink)
		totalUsage = totalUsage.Add(u)
		if err == nil && stopLen {
			if ctx.Err() != nil {
				return "", totalUsage, ctx.Err()
			}
			concisePrompt := buildStandalonePrompt(chunk, checkpoints, isTurnPrefix, carryOverSummary, extraContext, digests, serializeBlockBudgetBytes/2, serializeArgsBudgetBytes/2, true)
			text2, stopLen2, u2, err2 := a.runSummarizer(ctx, concisePrompt, sink)
			totalUsage = totalUsage.Add(u2)
			if err2 == nil && !stopLen2 && strings.TrimSpace(text2) != "" {
				return strings.TrimSpace(text2), totalUsage, nil
			}
		} else if err == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text), totalUsage, nil
		}
		if ctx.Err() != nil {
			return "", totalUsage, ctx.Err()
		}
	}

	return MechanicalBlockSummaryWithDigests(chunk, cStart, cEnd, digests), totalUsage, nil
}

func buildStandalonePrompt(
	chunk []provider.Message,
	checkpoints []string,
	isTurnPrefix bool,
	carryOverSummary string,
	extraContext string,
	digests map[string]string,
	blockBudget, argsBudget int,
	conciseRetry bool,
) string {
	conv := serializeConversationWithBudgetAndDigests(chunk, digests, blockBudget, argsBudget)
	var prompt string
	if isTurnPrefix {
		prompt = TurnPrefixSummarizationPrompt(conv) + "\n\nSubmit this turn-prefix summary by calling submit_compaction_summary."
	} else if carryOverSummary != "" {
		ops := ExtractFileOps(chunk)
		prompt = UpdateSummarizationPrompt(carryOverSummary, conv, FormatFileOperations(ops))
	} else {
		prompt = InitialSummarizationPrompt(conv)
	}
	if len(checkpoints) > 0 {
		var sb strings.Builder
		sb.WriteString(prompt)
		sb.WriteString("\n\n<summary_checkpoints>\n")
		for _, cp := range checkpoints {
			sb.WriteString("- ")
			sb.WriteString(cp)
			sb.WriteString("\n")
		}
		sb.WriteString("</summary_checkpoints>")
		prompt = sb.String()
	}
	if strings.TrimSpace(extraContext) != "" {
		prompt += "\n\nPreserve the following live session context (including all subagent session IDs and roles) verbatim in Critical Context:\n" + strings.TrimSpace(extraContext)
	}
	if conciseRetry {
		prompt += "\n\nIMPORTANT: Keep the summary concise (under 1,000 words) so it completes without length truncation."
	}
	return prompt
}

func buildForkSummarizerDirective(
	chunk []provider.Message,
	cStart, cEnd int,
	checkpoints []string,
	isTurnPrefix bool,
	conciseRetry bool,
	extraContext string,
) string {
	endDisp := max(cStart, cEnd-1)
	firstAnchor := previewMessageAnchor(chunk, true)
	lastAnchor := previewMessageAnchor(chunk, false)
	ops := ExtractFileOps(chunk)
	failed := ExtractFailedCommands(chunk)

	var sb strings.Builder
	sb.WriteString("<system-reminder>INTERNAL COMPACTION FORK — DO NOT CALL ANY TOOLS.\n")
	sb.WriteString("DO NOT invoke any tool, function, shell command, or completion tool. Output ONLY the Markdown FoldBlock summary below.\n\n")
	sb.WriteString(fmt.Sprintf("Target span to summarize: raw transcript messages #%d through #%d (%d messages).\n", cStart, endDisp, len(chunk)))
	sb.WriteString(fmt.Sprintf("Summarize ONLY this target span (#%d–#%d) from the conversation above. Do NOT include events, goals, or outcomes from messages AFTER #%d, do NOT re-summarize earlier `[FoldBlock ...]` messages, and do NOT answer or continue the latest active user turn.\n", cStart, endDisp, endDisp))
	sb.WriteString("Keep total output concise (under ~800 words) — emit the structured Markdown summary directly.\n")
	if firstAnchor != "" {
		sb.WriteString(fmt.Sprintf("- Span start anchor (#%d): %s\n", cStart, firstAnchor))
	}
	if lastAnchor != "" && cEnd-1 > cStart {
		sb.WriteString(fmt.Sprintf("- Span end anchor (#%d): %s\n", endDisp, lastAnchor))
	}
	if len(ops.Modified) > 0 {
		sb.WriteString("- Modified files in span: " + strings.Join(ops.Modified, ", ") + "\n")
	}
	if len(ops.Read) > 0 {
		sb.WriteString("- Read files in span: " + strings.Join(ops.Read, ", ") + "\n")
	}
	if len(failed) > 0 {
		sb.WriteString("- Failed commands in span:\n")
		for _, fc := range failed {
			sb.WriteString(fmt.Sprintf("  * `%s` (exit %s)", fc.Command, fc.ExitCode))
			if fc.FirstError != "" {
				sb.WriteString(": " + fc.FirstError)
			}
			sb.WriteString("\n")
		}
	}
	if len(checkpoints) > 0 {
		sb.WriteString("- Recorded progress checkpoints (`working_notes`) in span:\n")
		for _, cp := range checkpoints {
			sb.WriteString("  * " + strings.Join(strings.Fields(cp), " ") + "\n")
		}
	}
	sb.WriteString("\n")
	if isTurnPrefix {
		sb.WriteString(TurnPrefixSummarizationPromptTemplate)
	} else {
		sb.WriteString(`Write a dense, factual Markdown summary using these exact headings:
## Goal
## Constraints
## Progress
## Decisions
## Next Steps
## Critical Context

Preserve exact file paths, symbol names, root causes, error diagnostics, and verified outcomes.`)
	}
	if strings.TrimSpace(extraContext) != "" {
		sb.WriteString("\nPreserve the following live session context (including all subagent session IDs and roles) verbatim in Critical Context:\n")
		sb.WriteString(strings.TrimSpace(extraContext))
		sb.WriteString("\n")
	}
	if conciseRetry {
		sb.WriteString("\nKeep total output concise (under 1,000 words) so the summary finishes cleanly within budget.")
	}
	sb.WriteString("\n\nREMEMBER: DO NOT CALL ANY TOOLS. Output ONLY the Markdown summary.</system-reminder>")
	return sb.String()
}

func previewMessageAnchor(chunk []provider.Message, fromStart bool) string {
	if len(chunk) == 0 {
		return ""
	}
	idx := 0
	step := 1
	if !fromStart {
		idx = len(chunk) - 1
		step = -1
	}
	for ; idx >= 0 && idx < len(chunk); idx += step {
		m := chunk[idx]
		if m.Meta != nil && (m.Meta[MetaHidden] == "true" || m.Meta["compaction"] == "true") {
			continue
		}
		var snippet string
		for _, c := range m.Content {
			switch b := c.(type) {
			case provider.TextBlock:
				t := strings.TrimSpace(StripLeadingSystemPrompt(b.Text))
				if t != "" {
					snippet = string(m.Role) + ": " + t
				}
			case provider.ToolCallBlock:
				snippet = fmt.Sprintf("assistant tool_use %s", b.Name)
			case provider.ToolResultBlock:
				t := strings.TrimSpace(stripToolResultEnvelope(toolResultText(b)))
				if t != "" {
					snippet = "tool_result: " + t
				}
			}
			if snippet != "" {
				break
			}
		}
		if snippet != "" {
			snippet = strings.Join(strings.Fields(snippet), " ")
			return truncateRunes(snippet, 220)
		}
	}
	return ""
}

type warmForkPrefix struct {
	model            string
	system           string
	systemDynamic    string
	tools            []provider.Tool
	baseMsgs         []provider.Message
	reasoning        string
	maxTokens        int
	forkMaxTokens    int
	sessionID        string
	cacheKey         string
	configuredWindow int
}

// snapshotWarmForkPrefix freezes the agent's exact live wire prefix once per
// compaction pass so incremental FoldBlock commits never mutate the prefix
// mid-pass and live wire images (up to effectiveMaxWireImages) stay byte-identical
// to the live turn's KV cache.
func (a *Agent) snapshotWarmForkPrefix(extraDigests map[string]string) *warmForkPrefix {
	a.mu.Lock()
	defer a.mu.Unlock()
	baseMsgs := a.BuildContextLocked()
	if a.RequestMessages != nil {
		baseMsgs = a.RequestMessages(baseMsgs)
	}
	curState := a.compactionStateLocked()
	maxImgs := a.effectiveMaxWireImages(curState)
	maxBytes := a.effectiveMaxWireImageBytes()
	var mergedDigests map[string]string
	if curState != nil && len(curState.ImageDigests) > 0 {
		mergedDigests = maps.Clone(curState.ImageDigests)
	}
	if len(extraDigests) > 0 {
		if mergedDigests == nil {
			mergedDigests = maps.Clone(extraDigests)
		} else {
			for k, v := range extraDigests {
				mergedDigests[k] = v
			}
		}
	}
	baseMsgs = capPrefixWireImages(baseMsgs, mergedDigests, maxImgs, maxBytes)
	reasoning := warmForkCompactionReasoning(a.Reasoning)
	maxTokens := a.MaxTokens
	forkMaxTokens := 4096
	if level := provider.NormalizeReasoning(reasoning); level != "" {
		forkMaxTokens = max(forkMaxTokens, provider.ReasoningBudget(level)+4096)
	}
	if maxTokens > 0 && forkMaxTokens > maxTokens {
		forkMaxTokens = maxTokens
	}
	return &warmForkPrefix{
		model:            a.Model,
		system:           a.System,
		systemDynamic:    a.SystemDynamic,
		tools:            a.Tools.Specs(),
		baseMsgs:         baseMsgs,
		reasoning:        reasoning,
		maxTokens:        maxTokens,
		forkMaxTokens:    forkMaxTokens,
		sessionID:        a.effectiveRequestSessionIDLocked(),
		cacheKey:         a.CacheKey,
		configuredWindow: a.contextWindow,
	}
}

// runForkedSummarizer executes a Prefix-Warm Forked Summarizer call that reuses
// the agent's exact live request prefix (BuildContextLocked + RequestMessages,
// byte-identical System, Tools, Reasoning, skill_prefix, and omitted ToolChoice)
// plus 1 trailing uncached user directive.
func (a *Agent) runForkedSummarizer(
	ctx context.Context,
	chunk []provider.Message,
	cStart, cEnd int,
	checkpoints []string,
	isTurnPrefix bool,
	conciseRetry bool,
	extraContext string,
	extraDigests map[string]string,
	frozenWarm *warmForkPrefix,
	sink func(delta string),
) (string, bool, provider.Usage, error) {
	directive := buildForkSummarizerDirective(chunk, cStart, cEnd, checkpoints, isTurnPrefix, conciseRetry, extraContext)
	return a.runWarmPrefixDirective(ctx, directive, extraDigests, frozenWarm, sink)
}

func (a *Agent) runWarmPrefixDirective(ctx context.Context, directive string, extraDigests map[string]string, frozenWarm *warmForkPrefix, sink func(delta string)) (string, bool, provider.Usage, error) {
	if frozenWarm == nil {
		frozenWarm = a.snapshotWarmForkPrefix(extraDigests)
	}
	reqMsgs := make([]provider.Message, 0, len(frozenWarm.baseMsgs)+1)
	reqMsgs = append(reqMsgs, frozenWarm.baseMsgs...)
	reqMsgs = append(reqMsgs, provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: directive}},
		Time:    time.Now(),
		Meta:    map[string]string{"compaction": "summarizer_fork"},
	})
	req := provider.Request{
		Model:         frozenWarm.model,
		System:        frozenWarm.system,
		SystemDynamic: frozenWarm.systemDynamic,
		Messages:      reqMsgs,
		Tools:         frozenWarm.tools,
		Reasoning:     frozenWarm.reasoning,
		MaxTokens:     frozenWarm.forkMaxTokens,
		SessionID:     frozenWarm.sessionID,
		CacheKey:      frozenWarm.cacheKey,
	}

	if effWindow := a.EffectiveContextWindow(frozenWarm.configuredWindow); effWindow > 0 {
		prefixTokens := provider.ContextTokens(combineSystemPrompt(req.System, req.SystemDynamic), req.Tools, req.Messages)
		headroom := effWindow - prefixTokens - warmForkSafetyPad(effWindow)
		if headroom < warmForkRequiredHeadroom(frozenWarm.reasoning, frozenWarm.maxTokens) {
			return "", false, provider.Usage{}, errWarmForkInsufficientHeadroom
		}
	}

	return a.streamSummarizerRequest(ctx, req, sink)
}

// EffectiveContextWindow returns the active context ceiling, honoring any
// lower upstream limit learned from a previous context-overflow error for the
// same model (e.g. a 524k gateway alias backed by a 128k DeepSeek target).
func (a *Agent) EffectiveContextWindow(configured int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	learned := 0
	if a.compactionState != nil && a.compactionState.LearnedContextWindow > 0 {
		if a.compactionState.LearnedContextModel == "" || a.compactionState.LearnedContextModel == a.Model {
			learned = a.compactionState.LearnedContextWindow
		}
	}
	if configured <= 0 {
		return learned
	}
	if learned > 0 && learned < configured {
		return learned
	}
	return configured
}

// ShouldAutoCompactAt reports whether calibrated context exceeds the
// auto-compaction threshold under CompactionRecoveryBand hysteresis.
func (a *Agent) ShouldAutoCompactAt(window int, thresholdPct int) bool {
	window = a.EffectiveContextWindow(window)
	if window <= 0 {
		return false
	}
	a.mu.Lock()
	lastPost := a.lastPostCompactTokens
	if lastPost == 0 && a.compactionState != nil {
		lastPost = a.compactionState.LastPostCompactTokens
	}
	a.mu.Unlock()
	used := a.CalibratedContextTokens()
	return ShouldCompactWithHysteresis(window, used, thresholdPct, lastPost)
}

// MaybeAutoCompactAt evaluates the calibrated wire-ready projected context
// against window and thresholdPct (with CompactionRecoveryBand hysteresis),
// running Stage-1 model-free dedup first and compacting proactively when needed.
func (a *Agent) MaybeAutoCompactAt(ctx context.Context, window int, thresholdPct int, sink func(delta string)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	window = a.EffectiveContextWindow(window)
	if window <= 0 {
		return false, nil
	}
	a.mu.Lock()
	a.contextWindow = window
	lastPost := a.lastPostCompactTokens
	if lastPost == 0 && a.compactionState != nil {
		lastPost = a.compactionState.LastPostCompactTokens
	}
	a.mu.Unlock()

	target := compactTargetTokens(window, thresholdPct)
	recoveryFloor := int(float64(target) * CompactionRecoveryBand)

	used := a.CalibratedContextTokens()
	if used <= recoveryFloor && lastPost > 0 {
		a.mu.Lock()
		a.lastPostCompactTokens = 0
		if a.compactionState != nil {
			a.compactionState.LastPostCompactTokens = 0
		}
		a.mu.Unlock()
		lastPost = 0
	}
	if !ShouldCompactWithHysteresis(window, used, thresholdPct, lastPost) {
		return false, nil
	}

	// Stage-1 model-free pruning & dedup before invoking LLM compaction: if
	// clearing superseded reads alone brings context under target, avoid an
	// LLM compaction pass altogether.
	if n, _ := a.MaybeCommitStage1Dedup(false); n > 0 {
		used = a.CalibratedContextTokens()
		if !ShouldCompactAt(window, used, thresholdPct) {
			return true, nil
		}
	}

	_, _, msgs := a.ContextSnapshot()
	if len(msgs) < 2 {
		return false, nil
	}

	recordPostCompact := func() {
		after := a.CalibratedContextTokens()
		val := 0
		if after > recoveryFloor {
			val = after
		}
		a.mu.Lock()
		a.lastPostCompactTokens = val
		if a.compactionState != nil {
			a.compactionState.LastPostCompactTokens = val
		}
		a.mu.Unlock()
	}

	didCompact := false
	for attempt := 0; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return didCompact, err
		}
		var (
			summary string
			err     error
		)
		if attempt == 0 {
			if len(msgs) <= CompactionMinMessages {
				// Too few messages for the non-forced CompactionMinMessages pass,
				// yet context already exceeds target: skip straight to forceCut.
				continue
			}
			summary, err = a.compactWithOptions(ctx, compactOptions{
				thresholdPct: thresholdPct,
			}, sink)
		} else {
			budget := max(1024, min(target/2, CompactionKeepRecentTokens/(1<<attempt)))
			summary, err = a.compactWithOptions(ctx, compactOptions{
				keepRecentTokens: budget,
				forceCut:         true,
				thresholdPct:     thresholdPct,
			}, sink)
		}
		if cerr := ctx.Err(); cerr != nil {
			return didCompact, cerr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return didCompact, err
		}
		if err != nil || summary == "" {
			if attempt == 0 {
				// Non-forced attempt 0 can fail when the unfolded tail fits under
				// hybridKeepFloor while total context is still above target.
				// Fall through to attempt 1 (forceCut).
				continue
			}
			// Forced pass could not fold further raw messages or run standard
			// Tier-2 rollup (e.g. len(unfolded) <= 1 or giant tail tool output).
			latchBudget := max(1024, min(target/2, CompactionKeepRecentTokens/(1<<attempt)))
			if attempt >= 2 {
				latchBudget = 1
			}
			if a.latchOverflowTail(latchBudget) {
				didCompact = true
				used = a.CalibratedContextTokens()
				if !ShouldCompactAt(window, used, thresholdPct) {
					recordPostCompact()
					return true, nil
				}
			}
			if attempt >= 2 && used >= window-CompactionReserveTokens {
				if a.forceRollupActiveBlocks() {
					didCompact = true
				}
			}
			if attempt < 2 {
				continue
			}
			if didCompact {
				recordPostCompact()
			}
			return didCompact, nil
		}
		didCompact = true
		used = a.CalibratedContextTokens()
		if !ShouldCompactAt(window, used, thresholdPct) {
			recordPostCompact()
			return true, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return didCompact, err
	}
	if a.latchOverflowTail(1) {
		didCompact = true
		used = a.CalibratedContextTokens()
		if !ShouldCompactAt(window, used, thresholdPct) {
			recordPostCompact()
			return true, nil
		}
	}
	if used >= window-CompactionReserveTokens {
		if a.forceRollupActiveBlocks() {
			didCompact = true
		}
	}
	if didCompact {
		recordPostCompact()
	}
	return didCompact, nil
}

func parseCompactionSummaryArgs(raw json.RawMessage) (string, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "Invalid arguments for submit_compaction_summary: missing JSON object {\"summary\": \"...\"}. Call submit_compaction_summary with a non-empty summary string."
	}
	var args struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return "", "Invalid JSON arguments for submit_compaction_summary: expected {\"summary\": \"...\"}. Call submit_compaction_summary with a non-empty summary string."
	}
	summary := strings.TrimSpace(args.Summary)
	if summary == "" {
		return "", "Invalid arguments for submit_compaction_summary: \"summary\" must be a non-empty string. Call submit_compaction_summary again with the complete structured summary."
	}
	return summary, ""
}

type streamedSummarizerCall struct {
	id   string
	name string
	args strings.Builder
}

type structuredSummarizerStep struct {
	assistantMsg provider.Message
	toolCalls    []provider.ToolCallBlock
	text         string
	stopLen      bool
	usage        provider.Usage
}

// runSummarizer issues a standalone summarization request with
// SummarizationSystemPrompt, the submit_compaction_summary tool, "high"
// reasoning (when reasoning is enabled), and a bounded capture-and-stop
// correction loop.
func (a *Agent) runSummarizer(ctx context.Context, prompt string, sink func(delta string)) (string, bool, provider.Usage, error) {
	a.mu.Lock()
	model := a.Model
	reasoning := a.Reasoning
	sessionID := a.effectiveRequestSessionIDLocked()
	cacheKey := a.CacheKey
	maxTokens := a.MaxTokens
	a.mu.Unlock()

	compReasoning := compactionReasoning(reasoning)
	sumMaxTokens := standaloneSummarizerMaxTokens
	if level := provider.NormalizeReasoning(compReasoning); level != "" {
		sumMaxTokens = max(sumMaxTokens, provider.ReasoningBudget(level)+4096)
	}
	if maxTokens > 0 && sumMaxTokens > maxTokens {
		sumMaxTokens = maxTokens
	}

	attempts := standaloneSummarizerMaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	messages := []provider.Message{
		{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: prompt}},
			Time:    time.Now(),
			Meta:    map[string]string{"compaction": "summarizer"},
		},
	}

	var totalUsage provider.Usage
	lastValidText := ""

	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", false, totalUsage, err
		}
		req := provider.Request{
			Model:     model,
			System:    SummarizationSystemPrompt,
			Tools:     []provider.Tool{submitCompactionSummaryTool},
			MaxTokens: sumMaxTokens,
			Reasoning: compReasoning,
			SessionID: sessionID,
			CacheKey:  cacheKey,
			NoCache:   true,
			Messages:  append([]provider.Message(nil), messages...),
		}

		step, err := a.streamStructuredSummarizerStep(ctx, req, attempt, sink)
		totalUsage = totalUsage.Add(step.usage)
		if err != nil {
			return "", false, totalUsage, err
		}

		// Primary path: inspect tool calls and capture+stop immediately on valid submit_compaction_summary.
		if len(step.toolCalls) > 0 {
			var toolResults []provider.Content
			for _, tc := range step.toolCalls {
				if tc.Name == submitCompactionSummaryToolName {
					if summary, errMsg := parseCompactionSummaryArgs(tc.Arguments); errMsg == "" {
						return summary, false, totalUsage, nil
					} else {
						toolResults = append(toolResults, provider.ToolResultBlock{
							CallID:  tc.ID,
							IsError: true,
							Content: []provider.Content{provider.TextBlock{Text: errMsg}},
						})
					}
					continue
				}
				errMsg := fmt.Sprintf(
					"Unknown tool %q. Only %s is available. Call %s with a non-empty \"summary\" string.",
					tc.Name, submitCompactionSummaryToolName, submitCompactionSummaryToolName,
				)
				toolResults = append(toolResults, provider.ToolResultBlock{
					CallID:  tc.ID,
					IsError: true,
					Content: []provider.Content{provider.TextBlock{Text: errMsg}},
				})
			}
			// If max_tokens truncated an incomplete tool call, signal StopLength so
			// the caller can run its concise retry with reduced input budget.
			if step.stopLen {
				return "", true, totalUsage, nil
			}
			if attempt+1 < attempts {
				messages = append(messages, step.assistantMsg, provider.Message{
					Role:    provider.RoleTool,
					Content: toolResults,
					Time:    time.Now(),
				})
				continue
			}
			if lastValidText != "" {
				return lastValidText, false, totalUsage, nil
			}
			return "", false, totalUsage, errSummarizerToolCall
		}

		// No tool call emitted.
		trimmedText := strings.TrimSpace(step.text)
		if step.stopLen {
			return trimmedText, true, totalUsage, nil
		}
		if trimmedText != "" {
			lastValidText = trimmedText
		}

		// On earlier attempts, always send missing-tool responses back so the
		// model retries and invokes submit_compaction_summary properly.
		if attempt+1 < attempts {
			if trimmedText != "" {
				messages = append(messages, step.assistantMsg, provider.Message{
					Role:    provider.RoleUser,
					Content: []provider.Content{provider.TextBlock{Text: "Please call submit_compaction_summary with the complete structured summary instead of replying with plain text."}},
					Time:    time.Now(),
				})
			} else {
				messages = append(messages, provider.Message{
					Role:    provider.RoleUser,
					Content: []provider.Content{provider.TextBlock{Text: "Your previous response was empty. Please call submit_compaction_summary with a complete, non-empty structured summary."}},
					Time:    time.Now(),
				})
			}
			continue
		}

		// Final attempt fallback: accept clean plain-text summary when the
		// model/provider never invoked submit_compaction_summary.
		if trimmedText != "" {
			return trimmedText, false, totalUsage, nil
		}
		if lastValidText != "" {
			return lastValidText, false, totalUsage, nil
		}
		return "", false, totalUsage, nil
	}

	if lastValidText != "" {
		return lastValidText, false, totalUsage, nil
	}
	return "", false, totalUsage, nil
}

func (a *Agent) streamStructuredSummarizerStep(ctx context.Context, req provider.Request, attempt int, sink func(delta string)) (structuredSummarizerStep, error) {
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var sinkMu sync.Mutex
	callSink := func(delta string) {
		if sink == nil {
			return
		}
		sinkMu.Lock()
		sink(delta)
		sinkMu.Unlock()
	}
	stopHeartbeat := startSummarizerHeartbeat(reqCtx, sink, &sinkMu)
	defer stopHeartbeat()

	stream, err := a.Client.Stream(reqCtx, req)
	if err != nil {
		return structuredSummarizerStep{}, err
	}

	var (
		deltaText     strings.Builder
		finalText     strings.Builder
		runUsage      provider.Usage
		streamedCalls []*streamedSummarizerCall
		streamedByID  = map[string]*streamedSummarizerCall{}
		doneMsg       provider.Message
		stopLen       bool
	)

	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventStart:
			callSink("")
		case provider.EventTextDelta:
			deltaText.WriteString(e.Delta)
			callSink(e.Delta)
		case provider.EventReasoningDelta:
			callSink("")
		case provider.EventToolStart:
			callSink("")
			id := e.ID
			if id == "" {
				id = fmt.Sprintf("compact_call_%d_%d", attempt, len(streamedCalls)+1)
			}
			sc := &streamedSummarizerCall{id: id, name: e.Name}
			streamedCalls = append(streamedCalls, sc)
			streamedByID[id] = sc
		case provider.EventToolArgs:
			callSink("")
			if sc, ok := streamedByID[e.ID]; ok {
				sc.args.WriteString(e.Delta)
			} else if len(streamedCalls) > 0 {
				streamedCalls[len(streamedCalls)-1].args.WriteString(e.Delta)
			}
		case provider.EventToolEnd:
			callSink("")
		case provider.EventUsage:
			runUsage = runUsage.Add(e.Usage)
			callSink("")
		case provider.EventDone:
			if e.Err != nil {
				return structuredSummarizerStep{usage: runUsage}, e.Err
			}
			if e.Stop == provider.StopLength {
				stopLen = true
			}
			doneMsg = e.Message
			for _, block := range e.Message.Content {
				if tb, ok := block.(provider.TextBlock); ok {
					finalText.WriteString(tb.Text)
				}
			}
		}
	}

	var toolCalls []provider.ToolCallBlock
	var assistantContent []provider.Content
	hasDoneToolCalls := false
	for _, block := range doneMsg.Content {
		if tc, ok := block.(provider.ToolCallBlock); ok {
			if tc.Server {
				assistantContent = append(assistantContent, tc)
				continue
			}
			hasDoneToolCalls = true
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("compact_call_%d_%d", attempt, len(toolCalls)+1)
			}
			toolCalls = append(toolCalls, tc)
			assistantContent = append(assistantContent, tc)
			continue
		}
		assistantContent = append(assistantContent, block)
	}
	if !hasDoneToolCalls && len(streamedCalls) > 0 {
		for _, sc := range streamedCalls {
			rawArgs := strings.TrimSpace(sc.args.String())
			if rawArgs == "" {
				rawArgs = "{}"
			}
			tc := provider.ToolCallBlock{
				ID:        sc.id,
				Name:      sc.name,
				Arguments: json.RawMessage(rawArgs),
			}
			toolCalls = append(toolCalls, tc)
			assistantContent = append(assistantContent, tc)
		}
	}

	text := finalText.String()
	if strings.TrimSpace(text) == "" {
		text = deltaText.String()
		if strings.TrimSpace(text) != "" {
			assistantContent = append(assistantContent, provider.TextBlock{Text: text})
		}
	}

	assistantMsg := doneMsg
	assistantMsg.Role = provider.RoleAssistant
	assistantMsg.Content = assistantContent
	if assistantMsg.Time.IsZero() {
		assistantMsg.Time = time.Now()
	}

	return structuredSummarizerStep{
		assistantMsg: assistantMsg,
		toolCalls:    toolCalls,
		text:         text,
		stopLen:      stopLen,
		usage:        runUsage,
	}, nil
}

func startSummarizerHeartbeat(ctx context.Context, sink func(string), sinkMu *sync.Mutex) func() {
	interval := summarizerHeartbeatInterval
	if sink == nil || interval <= 0 {
		return func() {}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				sinkMu.Lock()
				select {
				case <-stopCh:
					sinkMu.Unlock()
					return
				default:
				}
				sink("")
				sinkMu.Unlock()
			}
		}
	}()
	return func() {
		close(stopCh)
		<-doneCh
	}
}

func (a *Agent) streamSummarizerRequest(ctx context.Context, req provider.Request, sink func(delta string)) (string, bool, provider.Usage, error) {
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	var sinkMu sync.Mutex
	callSink := func(delta string) {
		if sink == nil {
			return
		}
		sinkMu.Lock()
		sink(delta)
		sinkMu.Unlock()
	}
	stopHeartbeat := startSummarizerHeartbeat(reqCtx, sink, &sinkMu)
	defer stopHeartbeat()

	stream, err := a.Client.Stream(reqCtx, req)
	if err != nil {
		return "", false, provider.Usage{}, err
	}

	var sb strings.Builder
	var runUsage provider.Usage
	stopLen := false
	sawToolCall := false
	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventStart:
			callSink("")
		case provider.EventTextDelta:
			sb.WriteString(e.Delta)
			callSink(e.Delta)
		case provider.EventReasoningDelta:
			callSink("")
		case provider.EventToolStart, provider.EventToolArgs, provider.EventToolEnd:
			callSink("")
			sawToolCall = true
			cancelReq()
		case provider.EventUsage:
			runUsage = runUsage.Add(e.Usage)
			callSink("")
		case provider.EventDone:
			if sawToolCall {
				break
			}
			if e.Err != nil {
				return "", false, runUsage, e.Err
			}
			if e.Stop == provider.StopLength {
				stopLen = true
			}
		}
	}
	if sawToolCall {
		return "", false, runUsage, errSummarizerToolCall
	}
	return sb.String(), stopLen, runUsage, nil
}

func needsTier2Merge(active []FoldBlock, window int) bool {
	if len(active) < 2 {
		return false
	}
	if len(active) > Tier2MergeBlockThreshold {
		return true
	}
	if window > 0 && sumFoldBlockTokens(active) > window*Tier2MergeWindowPct/100 {
		return true
	}
	return false
}

// selectTier2MergeBatch chooses the next oldest contiguous slice of active
// FoldBlocks to roll up. Prefers Tier2MergeBatchSize contiguous Tier-1 blocks;
// falls back to Tier2MergeBatchSize contiguous blocks of any tier (preventing
// unbounded Tier-2 accumulation), and when active blocks still exceed the
// window percentage budget with fewer than Tier2MergeBatchSize blocks, merges
// the oldest contiguous run of 2..Tier2MergeBatchSize blocks.
func selectTier2MergeBatch(active []FoldBlock, window int) (start, size int) {
	isContiguous := func(from, n int, tier1Only bool) bool {
		if from < 0 || from+n > len(active) || n < 2 {
			return false
		}
		for j := 0; j < n; j++ {
			b := active[from+j]
			if tier1Only && b.Tier > 1 {
				return false
			}
			if j > 0 && b.StartIdx != active[from+j-1].EndIdx {
				return false
			}
		}
		return true
	}

	// 1. Oldest contiguous batch of Tier2MergeBatchSize Tier-1 blocks.
	for i := 0; i+Tier2MergeBatchSize <= len(active); i++ {
		if isContiguous(i, Tier2MergeBatchSize, true) {
			return i, Tier2MergeBatchSize
		}
	}
	// 2. Oldest contiguous batch of Tier2MergeBatchSize blocks of any tier
	//    (handles sessions that accumulate many Tier-2 blocks).
	for i := 0; i+Tier2MergeBatchSize <= len(active); i++ {
		if isContiguous(i, Tier2MergeBatchSize, false) {
			return i, Tier2MergeBatchSize
		}
	}
	// 3. When active blocks still exceed the window budget with < Tier2MergeBatchSize
	//    blocks, roll up the oldest contiguous run of 2..Tier2MergeBatchSize blocks.
	if window > 0 && sumFoldBlockTokens(active) > window*Tier2MergeWindowPct/100 {
		for n := min(len(active), Tier2MergeBatchSize); n >= 2; n-- {
			for i := 0; i+n <= len(active); i++ {
				if isContiguous(i, n, false) {
					return i, n
				}
			}
		}
	}
	return -1, 0
}

func (a *Agent) maybeMergeTier2Blocks(
	ctx context.Context,
	state *CompactionState,
	window int,
	sink func(delta string),
	onBatch func(batchUsage provider.Usage, hasMore bool),
) (provider.Usage, error) {
	var totalUsage provider.Usage
	if state == nil {
		return totalUsage, nil
	}

	for {
		active := state.ActiveBlocks()
		if !needsTier2Merge(active, window) {
			break
		}
		if err := ctx.Err(); err != nil {
			return totalUsage, err
		}

		batchIdx, batchSize := selectTier2MergeBatch(active, window)
		if batchIdx < 0 || batchSize < 2 {
			break
		}

		group := active[batchIdx : batchIdx+batchSize]
		var (
			readFiles      []string
			modFiles       []string
			fileSpans      []string
			activatedTools []string
			failedCmds     []FailedCommandSummary
			sourceIDs      []string
			rawToksSum     int
			sourceBlkToks  int
		)
		for _, b := range group {
			readFiles = MergeFileOps(readFiles, b.ReadFiles)
			modFiles = MergeFileOps(modFiles, b.ModifiedFiles)
			fileSpans = MergeFileOps(fileSpans, b.FileSpans)
			activatedTools = MergeFileOps(activatedTools, b.ActivatedTools)
			failedCmds = unionFailedCommands(failedCmds, b.FailedCommands)
			sourceIDs = append(sourceIDs, b.ID)
			rawToksSum += b.RawTokens
			if b.BlockTokens > 0 {
				sourceBlkToks += b.BlockTokens
			} else {
				sourceBlkToks += estimateFoldBlockTokens(b)
			}
		}

		pinnedGoal := strings.TrimSpace(state.PinnedInitialGoal)
		mergedSummary, u, err := a.summarizeTier2Group(ctx, group, pinnedGoal, sink)
		totalUsage = totalUsage.Add(u)
		if err != nil {
			return totalUsage, err
		}

		t2ID := state.allocBlockID()
		t2 := FoldBlock{
			ID:             t2ID,
			Tier:           2,
			StartIdx:       group[0].StartIdx,
			EndIdx:         group[len(group)-1].EndIdx,
			Topic:          deriveTier2Topic(group, mergedSummary),
			OriginalGoal:   pinnedGoal,
			Summary:        mergedSummary,
			ReadFiles:      readFiles,
			ModifiedFiles:  modFiles,
			FileSpans:      fileSpans,
			ActivatedTools: activatedTools,
			FailedCommands: failedCmds,
			SourceBlockIDs: sourceIDs,
			RawTokens:      rawToksSum,
			CreatedAt:      time.Now().UnixMilli(),
		}
		t2.BlockTokens = estimateFoldBlockTokens(t2)

		// Tier-2 block must shrink relative to the combined blocks it replaces.
		if exceedsShrinkBudget(max(sourceBlkToks, rawToksSum), t2.BlockTokens) || (sourceBlkToks >= netShrinkFloorTokens && t2.BlockTokens > int(float64(sourceBlkToks)*NetShrinkTolerance)) {
			t2.Summary = mechanicalTier2Summary(group)
			t2.Topic = deriveTier2Topic(group, t2.Summary)
			t2.BlockTokens = estimateFoldBlockTokens(t2)
		}

		retireSet := map[string]bool{}
		for _, id := range sourceIDs {
			retireSet[id] = true
		}
		for i := range state.Blocks {
			if retireSet[state.Blocks[i].ID] && state.Blocks[i].RetiredByBlockID == "" {
				state.Blocks[i].RetiredByBlockID = t2ID
			}
		}
		state.Blocks = append(state.Blocks, t2)
		if onBatch != nil {
			nextActive := state.ActiveBlocks()
			hasMore := needsTier2Merge(nextActive, window)
			if hasMore {
				nextIdx, nextSize := selectTier2MergeBatch(nextActive, window)
				hasMore = nextIdx >= 0 && nextSize >= 2
			}
			onBatch(u, hasMore)
		}
	}

	return totalUsage, nil
}

// summarizeTier2Group consolidates a small batch of Markdown FoldBlocks via
// fast standalone summarization ONLY (never warm-forking the full live prefix).
// When pinnedGoal is non-empty, it is pinned verbatim in the prompt so Tier-2
// rollups never drift from the user's original intent.
func (a *Agent) summarizeTier2Group(ctx context.Context, group []FoldBlock, pinnedGoal string, sink func(delta string)) (string, provider.Usage, error) {
	var totalUsage provider.Usage
	if err := ctx.Err(); err != nil {
		return "", totalUsage, err
	}
	if a.Client == nil {
		return mechanicalTier2Summary(group), totalUsage, nil
	}

	var eras strings.Builder
	for _, b := range group {
		eras.WriteString(fmt.Sprintf("<era id=%q msgs=\"#%d-#%d\">\n%s\n</era>\n\n",
			b.ID, b.StartIdx, max(b.StartIdx, b.EndIdx-1), strings.TrimSpace(b.Summary)))
	}

	var goalBlock string
	if strings.TrimSpace(pinnedGoal) != "" {
		goalBlock = fmt.Sprintf("\n<original_user_goal>\n%s\n</original_user_goal>\nPreserve this verbatim original user goal under ## Goal so the consolidated summary never drifts from the user's original intent.\n\n", strings.TrimSpace(pinnedGoal))
	}

	standalonePrompt := fmt.Sprintf("Consolidate these %d chronological conversation era summaries (#%d–#%d) into one cohesive summary using the required format and submit it via submit_compaction_summary. Preserve durable decisions, key file paths, errors, and pending work.\n%s%s",
		len(group), group[0].StartIdx, max(group[0].StartIdx, group[len(group)-1].EndIdx-1), goalBlock, eras.String())
	text, stopLen, u, err := a.runSummarizer(ctx, standalonePrompt, sink)
	totalUsage = totalUsage.Add(u)
	if err == nil && stopLen {
		if ctx.Err() != nil {
			return "", totalUsage, ctx.Err()
		}
		concisePrompt := standalonePrompt + "\n\nIMPORTANT: Keep the consolidated summary concise (under 1,000 words) so it completes without length truncation."
		text2, stopLen2, u2, err2 := a.runSummarizer(ctx, concisePrompt, sink)
		totalUsage = totalUsage.Add(u2)
		if err2 == nil && !stopLen2 && strings.TrimSpace(text2) != "" {
			return strings.TrimSpace(text2), totalUsage, nil
		}
	} else if err == nil && strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text), totalUsage, nil
	}
	if ctx.Err() != nil {
		return "", totalUsage, ctx.Err()
	}
	return mechanicalTier2Summary(group), totalUsage, nil
}

func mechanicalTier2Summary(group []FoldBlock) string {
	var sb strings.Builder
	sb.WriteString("## Progress\n")
	for _, b := range group {
		endDisp := max(b.StartIdx, b.EndIdx-1)
		headline := b.Topic
		if headline == "" {
			headline = firstSummaryLine(b.Summary)
		}
		if headline == "" {
			headline = "Compacted era"
		}
		sb.WriteString(fmt.Sprintf("- **%s (#%d–#%d)**: %s\n", b.ID, b.StartIdx, endDisp, truncateRunes(headline, 240)))
	}
	return strings.TrimSpace(sb.String())
}

func estimateFoldBlockTokens(b FoldBlock) int {
	msg := renderFoldBlockMessage(b, false, 0, nil)
	return provider.ContextTokens("", nil, []provider.Message{msg})
}

func sumFoldBlockTokens(blocks []FoldBlock) int {
	sum := 0
	for _, b := range blocks {
		if b.BlockTokens > 0 {
			sum += b.BlockTokens
		} else {
			sum += estimateFoldBlockTokens(b)
		}
	}
	return sum
}

func exceedsShrinkBudget(rawTokens, candidateBlockTokens int) bool {
	limit := int(float64(rawTokens) * NetShrinkTolerance)
	if limit < netShrinkFloorTokens {
		limit = netShrinkFloorTokens
	}
	return candidateBlockTokens > limit
}

func deriveBlockTopic(chunk []provider.Message, summary string) string {
	for _, m := range chunk {
		if m.Role != provider.RoleUser {
			continue
		}
		if m.Meta != nil && (m.Meta[MetaHidden] == "true" || m.Meta["compaction"] == "true") {
			continue
		}
		txt := strings.TrimSpace(StripLeadingSystemPrompt(extractText(m)))
		if txt == "" || strings.HasPrefix(txt, "<system-warn>") {
			continue
		}
		line := strings.Join(strings.Fields(txt), " ")
		return truncateRunes(line, 96)
	}
	return firstSummaryLine(summary)
}

func deriveTier2Topic(group []FoldBlock, summary string) string {
	var topics []string
	for _, b := range group {
		if b.Topic != "" && !containsString(topics, b.Topic) {
			topics = append(topics, truncateRunes(b.Topic, 40))
		}
		if len(topics) >= 2 {
			break
		}
	}
	if len(topics) > 0 {
		return truncateRunes(strings.Join(topics, " → "), 96)
	}
	return firstSummaryLine(summary)
}

func firstSummaryLine(summary string) string {
	for _, rawLine := range strings.Split(summary, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || line == "---" {
			continue
		}
		line = strings.TrimPrefix(line, "- ")
		line = strings.TrimPrefix(line, "* ")
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			return truncateRunes(line, 96)
		}
	}
	return ""
}

// advanceCompactionChain advances the legacy single-summary chain head after a
// standalone plan evaluation. Kept for unit-test compatibility.
func advanceCompactionChain(plan *CompactionPlan, summary string, prev *CompactionState) *CompactionState {
	var readFiles, modFiles []string
	if prev != nil {
		readFiles = MergeFileOps(prev.ReadFiles, plan.WindowOps.Read)
		modFiles = MergeFileOps(prev.ModifiedFiles, plan.WindowOps.Modified)
	} else {
		readFiles = append([]string(nil), plan.WindowOps.Read...)
		modFiles = append([]string(nil), plan.WindowOps.Modified...)
	}
	count := 1
	if prev != nil {
		count = prev.Count + 1
	}
	return &CompactionState{
		PreviousSummary: summary,
		ReadFiles:       readFiles,
		ModifiedFiles:   modFiles,
		Count:           count,
	}
}

// projectionIndexForContext maps a cut point expressed in projected-context
// coordinates back to a raw history index.
func projectionIndexForContext(history []provider.Message, state *CompactionState, ctxKeepFrom int) int {
	active, base := projectionAnchor(state, len(history))
	if active {
		synCount := 1
		if state != nil && len(state.Blocks) > 0 {
			synCount = len(state.ActiveBlocks())
			if synCount <= 0 {
				synCount = 1
			}
		}
		idx := ctxKeepFrom
		if idx < synCount {
			idx = synCount
		}
		if idx >= len(history)-base+synCount {
			return len(history)
		}
		return base + idx - synCount
	}
	if ctxKeepFrom < 0 {
		return 0
	}
	if ctxKeepFrom > len(history) {
		return len(history)
	}
	return ctxKeepFrom
}

// SeedCompactionState primes the compaction state (e.g. restored from session
// storage on resume). A nil state clears the chain.
func (a *Agent) SeedCompactionState(state *CompactionState) {
	a.CancelSpeculativeFold()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.compactionState = state.Clone()
	if state != nil {
		if state.LastReportedInputTokens > 0 {
			a.lastReportedInputTokens = state.LastReportedInputTokens
			a.lastReportedEstTokens = state.LastReportedEstTokens
			a.lastReportedCompactCount = state.Count
		}
		if state.UnderestimateFactor >= 1.0 {
			a.underestimateFactor = state.UnderestimateFactor
		}
		a.lastPostCompactTokens = state.LastPostCompactTokens
	} else {
		a.lastPostCompactTokens = 0
	}
}

// CompactionChain returns a deep copy of the current compaction state, or nil.
func (a *Agent) CompactionChain() *CompactionState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.compactionStateLocked()
}

func (a *Agent) compactionStateLocked() *CompactionState {
	return a.compactionState.Clone()
}

func (a *Agent) setCompactionStateLocked(state *CompactionState) {
	if state != nil {
		state.SyncMirrors()
	}
	a.compactionState = state.Clone()
}

// hybridKeepFloor computes the keep floor: a 20k-token baseline raised toward
// 30% of the projected transcript on large windows, capped at 40k tokens.
func hybridKeepFloor(msgs []provider.Message) int {
	total := provider.ContextTokens("", nil, msgs)
	floor := CompactionKeepRecentTokens
	if thirty := total * 30 / 100; thirty > floor {
		floor = thirty
	}
	if floor > CompactionKeepMaxTokens {
		floor = CompactionKeepMaxTokens
	}
	return floor
}

// MaybeCommitStage1Dedup scans the unfolded history tail for superseded read
// tool results (repeated identical (path, offset, limit) reads or reads
// invalidated by a later edit/write on that path). To avoid busting upstream
// KV caches on every minor read, it batch-commits rewrites to CompactionState
// ONLY once recoverable savings reach Stage1SupersedeMinBytes (64 KiB) unless
// force is true.
func (a *Agent) MaybeCommitStage1Dedup(force bool) (int, int) {
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	a.mu.Unlock()

	if len(history) < 2 {
		return 0, 0
	}
	globalKeepFrom := baseMsgIdx
	var existing map[string]SupersededCall
	prunedBefore := 0
	if state != nil {
		if ok, kf := projectionAnchorAt(state, baseMsgIdx, len(history)); ok {
			globalKeepFrom = kf
		}
		existing = state.SupersededCalls
		prunedBefore = state.PrunedBefore
	}

	candidates, savedBytes := FindSupersededReadsAt(history, baseMsgIdx, globalKeepFrom, existing, prunedBefore)
	if len(candidates) == 0 {
		return 0, 0
	}
	if !force && savedBytes < Stage1SupersedeMinBytes {
		return 0, 0
	}

	a.mu.Lock()
	cur := a.compactionStateLocked()
	if cur == nil {
		cur = &CompactionState{}
	}
	if cur.SupersededCalls == nil {
		cur.SupersededCalls = make(map[string]SupersededCall, len(candidates))
	}
	added := 0
	for callID, entry := range candidates {
		if _, exists := cur.SupersededCalls[callID]; !exists {
			cur.SupersededCalls[callID] = entry
			added++
		}
	}
	var onState func(*CompactionState)
	if added > 0 {
		a.setCompactionStateLocked(cur)
		a.notePrefixShiftLocked()
		a.rev++
		onState = a.OnCompactionState
	}
	a.mu.Unlock()
	if added > 0 && onState != nil {
		onState(a.CompactionChain())
	}
	return added, savedBytes
}

// fingerprintMessages computes a deterministic content fingerprint over a raw
// message span so speculative FoldBlocks can verify in O(N) that history has
// not diverged before committing in O(1).
func fingerprintMessages(msgs []provider.Message) string {
	h := sha256.New()
	for _, m := range msgs {
		h.Write([]byte(m.ID))
		h.Write([]byte{0})
		h.Write([]byte(m.Role))
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(len(m.Content))))
		h.Write([]byte{0})
		for _, c := range m.Content {
			switch b := c.(type) {
			case provider.TextBlock:
				h.Write([]byte{'T'})
				h.Write([]byte(strconv.Itoa(len(b.Text))))
				if len(b.Text) > 0 {
					h.Write([]byte(b.Text[:min(64, len(b.Text))]))
				}
			case provider.ToolCallBlock:
				h.Write([]byte{'C'})
				h.Write([]byte(b.ID))
				h.Write([]byte(b.Name))
				h.Write([]byte(strconv.Itoa(len(b.Arguments))))
			case provider.ToolResultBlock:
				h.Write([]byte{'R'})
				h.Write([]byte(b.CallID))
				if b.IsError {
					h.Write([]byte{'E'})
				}
				h.Write([]byte(strconv.Itoa(len(b.Content))))
			case provider.ImageBlock:
				h.Write([]byte{'I'})
				h.Write([]byte(provider.ImageKey(b)))
			case provider.ReasoningBlock:
				h.Write([]byte{'K'})
				h.Write([]byte(strconv.Itoa(len(b.Summary))))
			}
			h.Write([]byte{1})
		}
		h.Write([]byte{2})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PrepareFoldBlock prepares the next immutable Tier-1 FoldBlock for the oldest
// foldable span of the current transcript using standalone summarization
// (compactionReasoning = "high" & submit_compaction_summary) without mutating
// a.messages or live compaction state. The prepared block is cached on the
// Agent for O(1) commit when auto-compaction triggers.
func (a *Agent) PrepareFoldBlock(ctx context.Context) (*FoldBlock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	prevState := a.compactionStateLocked()
	system := a.System
	toolSpecs := a.Tools.Specs()
	client := a.Client
	extraFn := a.CompactionExtraContext
	a.mu.Unlock()

	if len(history) < CompactionMinMessages {
		return nil, fmt.Errorf("nothing to prepare: transcript below minimum")
	}
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}

	globalStart := baseMsgIdx
	if prevState != nil {
		if ok, kf := projectionAnchorAt(prevState, baseMsgIdx, len(history)); ok {
			globalStart = kf
		}
	}
	localStart := globalStart - baseMsgIdx
	if localStart < 0 {
		localStart = 0
		globalStart = baseMsgIdx
	}
	if localStart >= len(history) {
		return nil, fmt.Errorf("nothing to prepare: tail covered")
	}

	projected := projectMessagesAt(history, baseMsgIdx, prevState)
	unfolded := history[localStart:]
	latchedUnfolded := ApplyViewLatchTailWithState(unfolded, globalStart, prevState)
	latchedUnfolded = projectWireImagesTail(latchedUnfolded, globalStart, prevState)

	keepTokens := hybridKeepFloor(projected)
	_, perMsg := provider.ContextTokensByMessage(system, toolSpecs, latchedUnfolded)
	localCut := FindCutPointMsgs(latchedUnfolded, keepTokens, perMsg).Index
	if localCut <= 0 {
		return nil, fmt.Errorf("nothing to prepare: fits under keep floor")
	}
	localCutIdx := localStart + localCut
	if localCutIdx >= len(history) {
		return nil, fmt.Errorf("nothing to prepare: keep-tail covers transcript")
	}

	spans := sliceFoldSpansWithState(history, localStart, localCutIdx, baseMsgIdx, prevState, FoldBlockTargetTokens)
	if len(spans) == 0 {
		return nil, fmt.Errorf("nothing to prepare: no fold span")
	}
	// Prepare the first Tier-1 span [localCStart, localCEnd).
	localCStart, localCEnd := spans[0][0], spans[0][1]
	globalCStart, globalCEnd := baseMsgIdx+localCStart, baseMsgIdx+localCEnd
	chunk := history[localCStart:localCEnd]
	fp := fingerprintMessages(chunk)

	var digests map[string]string
	if prevState != nil && len(prevState.ImageDigests) > 0 {
		digests = maps.Clone(prevState.ImageDigests)
	}
	extraCtx := ""
	if extraFn != nil && len(spans) == 1 {
		extraCtx = strings.TrimSpace(extraFn())
	}

	var (
		blockSummary string
		spanUsage    provider.Usage
		err          error
	)
	if client == nil {
		blockSummary = MechanicalBlockSummaryWithDigests(chunk, globalCStart, globalCEnd, digests)
	} else {
		checkpoints := ExtractSummaryCheckpoints(chunk)
		prompt := buildStandalonePrompt(chunk, checkpoints, false, "", extraCtx, digests, serializeBlockBudgetBytes, serializeArgsBudgetBytes, false)
		text, stopLen, u, serr := a.runSummarizer(ctx, prompt, nil)
		spanUsage = spanUsage.Add(u)
		if serr == nil && stopLen {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			concisePrompt := buildStandalonePrompt(chunk, checkpoints, false, "", extraCtx, digests, serializeBlockBudgetBytes/2, serializeArgsBudgetBytes/2, true)
			text2, stopLen2, u2, serr2 := a.runSummarizer(ctx, concisePrompt, nil)
			spanUsage = spanUsage.Add(u2)
			if serr2 == nil && !stopLen2 && strings.TrimSpace(text2) != "" {
				blockSummary = strings.TrimSpace(text2)
			}
		} else if serr == nil && strings.TrimSpace(text) != "" {
			blockSummary = strings.TrimSpace(text)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if blockSummary == "" {
			blockSummary = MechanicalBlockSummaryWithDigests(chunk, globalCStart, globalCEnd, digests)
		}
		_ = err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ops := ExtractFileOps(chunk)
	rawToks := provider.ContextTokens("", nil, chunk)
	blk := FoldBlock{
		Tier:           1,
		StartIdx:       globalCStart,
		EndIdx:         globalCEnd,
		Topic:          deriveBlockTopic(chunk, blockSummary),
		Summary:        blockSummary,
		ReadFiles:      ops.Read,
		ModifiedFiles:  ops.Modified,
		FileSpans:      ExtractFileSpans(chunk),
		ActivatedTools: collectActivatedTools(chunk),
		FailedCommands: ExtractFailedCommands(chunk),
		RawTokens:      rawToks,
		CreatedAt:      time.Now().UnixMilli(),
	}
	blk.BlockTokens = estimateFoldBlockTokens(blk)
	if exceedsShrinkBudget(rawToks, blk.BlockTokens) {
		mech := MechanicalBlockSummaryWithDigests(chunk, globalCStart, globalCEnd, digests)
		blk.Summary = mech
		blk.Topic = deriveBlockTopic(chunk, mech)
		blk.BlockTokens = estimateFoldBlockTokens(blk)
	}
	if extraCtx != "" && !strings.Contains(blk.Summary, extraCtx) {
		blk.Summary = strings.TrimRight(blk.Summary, "\n") + "\n\n" + extraCtx
		blk.BlockTokens = estimateFoldBlockTokens(blk)
	}

	prep := &preparedFoldBlock{
		block:           blk,
		spanStartGlobal: globalCStart,
		spanEndGlobal:   globalCEnd,
		spanFingerprint: fp,
		imageDigests:    digests,
		usage:           spanUsage,
	}
	a.specMu.Lock()
	a.specPrepared = prep
	a.specMu.Unlock()

	cp := blk.clone()
	return &cp, nil
}

// MaybeStartSpeculativeFold checks whether calibrated context has crossed ~72%
// of the auto-compact threshold (while still below the threshold itself) and,
// if no speculative fold is already running or ready for the current prefix,
// launches a single non-blocking background goroutine to prepare the next
// Tier-1 FoldBlock.
func (a *Agent) MaybeStartSpeculativeFold(ctx context.Context, window int, thresholdPct int) bool {
	if ctx.Err() != nil {
		return false
	}
	window = a.EffectiveContextWindow(window)
	if window <= 0 {
		return false
	}
	target := compactTargetTokens(window, thresholdPct)
	if target <= 0 {
		return false
	}
	trigger := target * SpeculativeCompactTriggerPct / 100
	used := a.CalibratedContextTokens()
	if used < trigger || used > target {
		return false
	}

	a.mu.Lock()
	client := a.Client
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	prevState := a.compactionStateLocked()
	a.mu.Unlock()
	if client == nil || len(history) < CompactionMinMessages {
		return false
	}
	globalStart := baseMsgIdx
	if prevState != nil {
		if ok, kf := projectionAnchorAt(prevState, baseMsgIdx, len(history)); ok {
			globalStart = kf
		}
	}

	a.specMu.Lock()
	if a.specInFlight {
		a.specMu.Unlock()
		return false
	}
	if p := a.specPrepared; p != nil {
		localS := p.spanStartGlobal - baseMsgIdx
		localE := p.spanEndGlobal - baseMsgIdx
		if p.spanStartGlobal == globalStart && localS >= 0 && localE > localS && localE <= len(history) &&
			fingerprintMessages(history[localS:localE]) == p.spanFingerprint {
			a.specMu.Unlock()
			return false
		}
		a.specPrepared = nil
	}
	bgCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.specInFlight = true
	a.specCancel = cancel
	a.specDone = done
	a.specMu.Unlock()

	go func() {
		defer func() {
			cancel()
			a.specMu.Lock()
			if a.specDone == done {
				a.specInFlight = false
				a.specCancel = nil
				a.specDone = nil
			}
			a.specMu.Unlock()
			close(done)
		}()
		_, _ = a.PrepareFoldBlock(bgCtx)
	}()
	return true
}

func (a *Agent) takeMatchingPreparedFoldBlock(
	ctx context.Context,
	history []provider.Message,
	baseMsgIdx int,
	globalStart int,
	globalCutIdx int,
) (*preparedFoldBlock, bool) {
	// If a speculative fold is currently in flight, wait for it to finish
	// (respecting ctx.Done) instead of starting a duplicate summarizer call.
	a.specMu.Lock()
	done := a.specDone
	inFlight := a.specInFlight
	a.specMu.Unlock()
	if inFlight && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, false
		}
	}

	a.specMu.Lock()
	prep := a.specPrepared
	a.specPrepared = nil
	a.specMu.Unlock()
	if prep == nil {
		return nil, false
	}
	if prep.spanStartGlobal != globalStart || prep.spanEndGlobal <= globalStart || prep.spanEndGlobal > globalCutIdx {
		return nil, false
	}
	localStart := prep.spanStartGlobal - baseMsgIdx
	localEnd := prep.spanEndGlobal - baseMsgIdx
	if localStart < 0 || localEnd > len(history) || localEnd <= localStart {
		return nil, false
	}
	if fingerprintMessages(history[localStart:localEnd]) != prep.spanFingerprint {
		return nil, false
	}
	return prep, true
}

// CancelSpeculativeFold cancels any in-flight background PrepareFoldBlock
// goroutine, waits cleanly for it to exit, and discards any cached prepared block.
func (a *Agent) CancelSpeculativeFold() {
	a.specMu.Lock()
	cancel := a.specCancel
	done := a.specDone
	a.specPrepared = nil
	a.specMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	a.specMu.Lock()
	a.specPrepared = nil
	a.specMu.Unlock()
}

// HasPreparedFoldBlock reports whether a prepared speculative FoldBlock is
// currently cached and waiting for O(1) commit.
func (a *Agent) HasPreparedFoldBlock() bool {
	a.specMu.Lock()
	defer a.specMu.Unlock()
	return a.specPrepared != nil
}
