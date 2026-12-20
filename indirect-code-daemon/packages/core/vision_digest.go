package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

const (
	// DefaultMaxWireImages is the live wire image count above which older images
	// latch down to DefaultKeepWireImages.
	DefaultMaxWireImages = 16

	// DefaultKeepWireImages is the hysteresis target after eviction so subsequent
	// image reads grow cleanly back up to DefaultMaxWireImages without shifting
	// the cached prefix on every single turn.
	DefaultKeepWireImages = 10

	// DefaultMaxWireImageBytes caps aggregate raw bytes across all live wire images (~32 MiB base64).
	DefaultMaxWireImageBytes = 24 << 20

	// MaxCachedImageDigests bounds CompactionState.ImageDigests entries per session.
	MaxCachedImageDigests = 256

	// MaxImageDigestChars bounds each stored visual digest string.
	MaxImageDigestChars = 2400

	// VisionTranscriberMaxTokens bounds output tokens per single-image transcription call.
	// Sized at 6144 so reasoning-enabled sessions using Reasoning:"low" (2048 thinking
	// budget) still retain ~2.4k visible output tokens for the <=1200-char Markdown
	// digest even when models burst up to ~3.7k thinking tokens before answering.
	VisionTranscriberMaxTokens = 6144

	// VisionTranscriberTimeout bounds latency of a single-image transcription call
	// (60s covers long-tail thinking bursts without aborting healthy digests).
	VisionTranscriberTimeout = 60 * time.Second

	visionDigestWorkers = 2
)

var opaqueBadRequestPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhttp 400\b`),
	regexp.MustCompile(`(?i)\bstatus code 400\b`),
	regexp.MustCompile(`(?i)invalid_request_error`),
}

var opaqueBadRequestExclusions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bhttp (?:401|402|403|404|429|5\d\d)\b`),
	regexp.MustCompile(`(?i)\bstatus code (?:401|402|403|404|429|5\d\d)\b`),
	regexp.MustCompile(`(?i)authentication_error`),
	regexp.MustCompile(`(?i)permission_error`),
	regexp.MustCompile(`(?i)invalid_api_key`),
	regexp.MustCompile(`(?i)incorrect api key`),
	regexp.MustCompile(`(?i)model_not_found`),
	regexp.MustCompile(`(?i)no such model`),
	regexp.MustCompile(`(?i)unknown model`),
	regexp.MustCompile(`(?i)model[^\n]{0,40}not found`),
	regexp.MustCompile(`(?i)does not exist`),
	regexp.MustCompile(`(?i)unsupported (?:parameter|value)`),
	regexp.MustCompile(`(?i)unknown (?:parameter|field)`),
	regexp.MustCompile(`(?i)unrecognized request argument`),
	regexp.MustCompile(`(?i)not supported for .* in /v1/`),
	regexp.MustCompile(`(?i)unsupported protocol scheme`),
	regexp.MustCompile(`(?i)unsupported scheme`),
	regexp.MustCompile(`(?i)\breasoning_effort\b`),
	regexp.MustCompile(`(?i)\btool_(?:use|call)_id\b`),
}

// isOpaqueBadRequestError reports whether err is a 400 / invalid_request_error
// whose message does not identify a known non-image cause (overflow, quota,
// auth, missing model, unsupported parameter, or tool_use_id mismatch). When
// live wire images are present, runLoop uses this to trigger a single bounded
// reactive image-shedding retry before failing the turn.
func isOpaqueBadRequestError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.TrimSpace(unicodeJSONUnescaper.Replace(err.Error()))
	if msg == "" {
		return false
	}
	if IsContextOverflow(err) || ClassifyVisionOrPayloadError(err) != nil || ClassifyQuotaOrCapacityError(err) != nil {
		return false
	}
	for _, excl := range contextOverflowExclusions {
		if excl.MatchString(msg) {
			return false
		}
	}
	for _, excl := range opaqueBadRequestExclusions {
		if excl.MatchString(msg) {
			return false
		}
	}
	for _, p := range opaqueBadRequestPatterns {
		if p.MatchString(msg) {
			return true
		}
	}
	return false
}

// VisionTranscriberSystemPrompt instructs the model to produce a dense technical
// visual digest before an image's raw pixels leave the live wire window.
const VisionTranscriberSystemPrompt = `You are a concise technical visual transcriber for a software engineering agent.
Extract ALL visible text/OCR verbatim (error messages, stack traces, logs, numbers, UI labels, code snippets, file paths, URLs, status codes), UI layout and component state, color/alignment anomalies, and key visual details.
Output ONLY dense structured Markdown bullet points (<= 1200 characters). No preamble, no speculation.`

type wireImageOccurrence struct {
	msgIdx   int
	localIdx int
	blockIdx int
	occKey   string
	imgKey   string
	img      provider.ImageBlock
}

func imageRawByteLen(img provider.ImageBlock) int {
	if len(img.Data) > 0 {
		return len(img.Data)
	}
	return img.ByteLen
}

// ImageOccurrenceKey formats the message-scoped eviction latch key so re-reading
// the same file at a later msgIdx stays live while reusing its cached SHA256 digest.
func ImageOccurrenceKey(msgIdx, blockIdx int, imgKey string) string {
	return fmt.Sprintf("%d:%d:%s", msgIdx, blockIdx, imgKey)
}

func isImageOccurrenceEvicted(evicted map[string]bool, msgIdx, blockIdx int, imgKey string) bool {
	if len(evicted) == 0 {
		return false
	}
	if evicted[ImageOccurrenceKey(msgIdx, blockIdx, imgKey)] {
		return true
	}
	if evicted[fmt.Sprintf("%d:%d", msgIdx, blockIdx)] {
		return true
	}
	return evicted[imgKey]
}

func parseOccurrenceKeyParts(k string) (msgIdx int, rest string, ok bool) {
	colon := strings.IndexByte(k, ':')
	if colon <= 0 {
		return 0, "", false
	}
	n, err := strconv.Atoi(k[:colon])
	if err != nil || n < 0 {
		return 0, "", false
	}
	return n, k[colon+1:], true
}

func pruneEvictedImagesAbove(evicted map[string]bool, effectiveCut int) map[string]bool {
	if len(evicted) == 0 {
		return nil
	}
	out := make(map[string]bool, len(evicted))
	for k, v := range evicted {
		if !v {
			continue
		}
		if msgIdx, _, ok := parseOccurrenceKeyParts(k); ok {
			if msgIdx >= effectiveCut {
				continue
			}
		}
		out[k] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func shiftEvictedImagesOnDrop(evicted map[string]bool, droppedIdx int) map[string]bool {
	if len(evicted) == 0 || droppedIdx < 0 {
		return evicted
	}
	out := make(map[string]bool, len(evicted))
	for k, v := range evicted {
		if !v {
			continue
		}
		msgIdx, rest, ok := parseOccurrenceKeyParts(k)
		if !ok {
			out[k] = true
			continue
		}
		if msgIdx == droppedIdx {
			continue
		}
		if msgIdx > droppedIdx {
			out[strconv.Itoa(msgIdx-1)+":"+rest] = true
		} else {
			out[k] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FormatVisualDigestBlock formats the projected TextBlock replacement for an
// evicted ImageBlock on the provider wire.
func FormatVisualDigestBlock(img provider.ImageBlock, digest string) string {
	label := strings.TrimSpace(img.SourcePath)
	if label == "" {
		label = "attachment"
	}
	mime := strings.TrimSpace(img.MimeType)
	if mime == "" {
		mime = "image/unknown"
	}
	dims := formatImageDimsCompact(img)
	readTarget := strings.TrimSpace(img.SourcePath)
	if readTarget == "" {
		readTarget = label
	}
	header := fmt.Sprintf(
		"[Visual Digest — %s (%s, %s) | pixels dehydrated from live wire; call read({\"path\":%q}) only if fresh pixel inspection is needed]",
		label, mime, dims, readTarget,
	)
	trimmed := strings.TrimSpace(digest)
	if trimmed == "" {
		return header
	}
	return header + "\n" + trimmed
}

func formatImageDimsCompact(img provider.ImageBlock) string {
	if img.Width > 0 && img.Height > 0 {
		return fmt.Sprintf("%dx%d", img.Width, img.Height)
	}
	if img.OrigWidth > 0 && img.OrigHeight > 0 {
		return fmt.Sprintf("%dx%d", img.OrigWidth, img.OrigHeight)
	}
	return "unknown-size"
}

func formatImageDimsFull(img provider.ImageBlock) string {
	if img.OrigWidth > 0 && img.OrigHeight > 0 && img.Width > 0 && img.Height > 0 &&
		(img.OrigWidth != img.Width || img.OrigHeight != img.Height) {
		return fmt.Sprintf("%dx%d -> %dx%d", img.OrigWidth, img.OrigHeight, img.Width, img.Height)
	}
	return formatImageDimsCompact(img)
}

// BuildDeterministicImageDigest synthesizes a guaranteed zero-LLM visual digest
// from image metadata plus nearby assistant observations in history.
func BuildDeterministicImageDigest(history []provider.Message, msgIdx int, img provider.ImageBlock) string {
	label := strings.TrimSpace(img.SourcePath)
	if label == "" {
		label = "user attachment"
	}
	mime := strings.TrimSpace(img.MimeType)
	if mime == "" {
		mime = "image/unknown"
	}
	key := provider.ImageKey(img)
	shortHash := key
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "- Image metadata: `%s` (%s, %s, %d bytes, sha256:%s)",
		label, mime, formatImageDimsFull(img), imageRawByteLen(img), shortHash)

	if obs := extractNearbyAssistantObservations(history, msgIdx, img, 600); obs != "" {
		sb.WriteString("\n- Prior assistant observations: ")
		sb.WriteString(obs)
	}
	return truncateRunes(sb.String(), MaxImageDigestChars)
}

func imageSourceHints(sourcePath string) (base, stem string) {
	p := strings.TrimSpace(sourcePath)
	if p == "" {
		return "", ""
	}
	if idx := strings.LastIndexAny(p, `/\`); idx >= 0 {
		p = p[idx+1:]
	}
	base = strings.ToLower(strings.TrimSpace(p))
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		stem = base[:dot]
	} else {
		stem = base
	}
	return base, stem
}

func textMentionsImage(text string, sourcePath string) bool {
	base, stem := imageSourceHints(sourcePath)
	if base == "" {
		return false
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, base) {
		return true
	}
	return len(stem) >= 3 && strings.Contains(lower, stem)
}

func extractNearbyAssistantObservations(history []provider.Message, msgIdx int, img provider.ImageBlock, maxChars int) string {
	if msgIdx < 0 || msgIdx+1 >= len(history) || maxChars <= 0 {
		return ""
	}
	originRole := history[msgIdx].Role
	multiToolBatch := false
	if originRole == provider.RoleTool {
		trCount := 0
		for _, c := range history[msgIdx].Content {
			if _, ok := c.(provider.ToolResultBlock); ok {
				trCount++
			}
		}
		if trCount > 1 {
			multiToolBatch = true
		}
		if msgIdx > 0 && history[msgIdx-1].Role == provider.RoleTool {
			multiToolBatch = true
		}
	}

	var parts []string
	for i := msgIdx + 1; i < len(history); i++ {
		m := history[i]
		if m.Meta != nil && m.Meta["compaction"] == "true" {
			continue
		}
		if m.Role == provider.RoleUser {
			if m.Meta != nil && m.Meta[MetaHidden] == "true" {
				continue
			}
			break
		}
		if m.Role == provider.RoleTool {
			if originRole == provider.RoleTool {
				// Sibling tool result in the same parallel tool batch before the
				// assistant responds; mark the batch ambiguous so unrelated file
				// commentary is not attributed to this image.
				multiToolBatch = true
				continue
			}
			break
		}
		if m.Role != provider.RoleAssistant {
			continue
		}
		// Inspect ONLY the single immediate assistant response to msgIdx, never
		// walking across subsequent tool turns, and NEVER scrape ReasoningBlock
		// chain-of-thought summaries (which often plan unrelated next tool calls).
		hasActionToolCalls := false
		for _, c := range m.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok {
				if tc.Name != checkpointToolName && tc.Name != "finish_entire_request" && tc.Name != messageUserToolName {
					hasActionToolCalls = true
					break
				}
			}
		}
		addPart := func(raw string) {
			t := strings.TrimSpace(raw)
			if t == "" {
				return
			}
			normalized := strings.Join(strings.Fields(t), " ")
			if multiToolBatch && !textMentionsImage(normalized, img.SourcePath) {
				return
			}
			parts = append(parts, normalized)
		}
		for _, c := range m.Content {
			switch b := c.(type) {
			case provider.TextBlock:
				addPart(b.Text)
			case provider.ToolCallBlock:
				if !hasActionToolCalls && (b.Name == checkpointToolName || b.Name == "finish_entire_request" || b.Name == messageUserToolName) {
					var payload map[string]any
					if json.Unmarshal(b.Arguments, &payload) == nil {
						for _, field := range []string{"status", "working_notes", "final_message_to_user", "message"} {
							if s, ok := payload[field].(string); ok {
								addPart(s)
							}
						}
					}
				}
			}
		}
		break
	}
	if len(parts) == 0 {
		return ""
	}
	return truncateRunes(strings.Join(parts, " | "), maxChars)
}

func (a *Agent) effectiveMaxWireImages(state *CompactionState) int {
	maxImgs := a.MaxWireImages
	if maxImgs <= 0 {
		maxImgs = DefaultMaxWireImages
	}
	if state != nil && state.LearnedMaxImages != nil {
		learned := max(0, *state.LearnedMaxImages)
		if learned < maxImgs {
			maxImgs = learned
		}
	}
	return maxImgs
}

func (a *Agent) effectiveKeepWireImages(state *CompactionState, effectiveMax int) int {
	keepImgs := a.KeepWireImages
	if keepImgs <= 0 {
		keepImgs = DefaultKeepWireImages
	}
	if keepImgs > effectiveMax {
		keepImgs = effectiveMax
	}
	if state != nil && state.LearnedMaxImages != nil {
		learned := max(0, *state.LearnedMaxImages)
		if learned < keepImgs {
			keepImgs = learned
		}
	}
	return max(0, keepImgs)
}

func (a *Agent) effectiveMaxWireImageBytes() int {
	if a.MaxWireImageBytes > 0 {
		return a.MaxWireImageBytes
	}
	return DefaultMaxWireImageBytes
}

func collectLiveWireImagesAt(history []provider.Message, baseMsgIdx int, globalKeepFrom int, state *CompactionState) ([]wireImageOccurrence, int) {
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}
	localStart := globalKeepFrom - baseMsgIdx
	if localStart < 0 {
		localStart = 0
	}
	if localStart >= len(history) {
		return nil, 0
	}
	var evicted map[string]bool
	if state != nil {
		evicted = state.EvictedImages
	}
	var live []wireImageOccurrence
	totalBytes := 0
	for localIdx := localStart; localIdx < len(history); localIdx++ {
		msgIdx := baseMsgIdx + localIdx
		m := history[localIdx]
		if m.Meta != nil && (m.Meta[MetaHidden] == "true" || m.Meta["compaction"] == "true") {
			continue
		}
		blockOrd := 0
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				imgKey := provider.ImageKey(v)
				if !isImageOccurrenceEvicted(evicted, msgIdx, blockOrd, imgKey) {
					live = append(live, wireImageOccurrence{
						msgIdx:   msgIdx,
						localIdx: localIdx,
						blockIdx: blockOrd,
						occKey:   ImageOccurrenceKey(msgIdx, blockOrd, imgKey),
						imgKey:   imgKey,
						img:      v,
					})
					totalBytes += imageRawByteLen(v)
				}
				blockOrd++
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if ib, ok := inner.(provider.ImageBlock); ok {
						imgKey := provider.ImageKey(ib)
						if !isImageOccurrenceEvicted(evicted, msgIdx, blockOrd, imgKey) {
							live = append(live, wireImageOccurrence{
								msgIdx:   msgIdx,
								localIdx: localIdx,
								blockIdx: blockOrd,
								occKey:   ImageOccurrenceKey(msgIdx, blockOrd, imgKey),
								imgKey:   imgKey,
								img:      ib,
							})
							totalBytes += imageRawByteLen(ib)
						}
						blockOrd++
					}
				}
			}
		}
	}
	return live, totalBytes
}

func (a *Agent) liveWireImageCount() int {
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	a.mu.Unlock()

	keepFrom := baseMsgIdx
	if ok, kf := projectionAnchorAt(state, baseMsgIdx, len(history)); ok {
		keepFrom = kf
	}
	if state != nil && state.LearnedMaxImages != nil && *state.LearnedMaxImages <= 0 {
		return 0
	}
	live, _ := collectLiveWireImagesAt(history, baseMsgIdx, keepFrom, state)
	return len(live)
}

// prepareWireImagesWithProgress enforces the hysteresis live-image wire window (16 -> 10 by
// default, LearnedMaxImages when learned, and 24 MiB raw wire cap) before a turn
// request is projected.
func (a *Agent) prepareWireImagesWithProgress(ctx context.Context, sink func(string)) {
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	a.mu.Unlock()

	keepFrom := baseMsgIdx
	if ok, kf := projectionAnchorAt(state, baseMsgIdx, len(history)); ok {
		keepFrom = kf
	}
	live, totalBytes := collectLiveWireImagesAt(history, baseMsgIdx, keepFrom, state)
	if len(live) == 0 {
		return
	}

	forceZero := state != nil && state.LearnedMaxImages != nil && *state.LearnedMaxImages <= 0
	maxImgs := a.effectiveMaxWireImages(state)
	keepImgs := a.effectiveKeepWireImages(state, maxImgs)
	maxBytes := a.effectiveMaxWireImageBytes()

	if !forceZero && len(live) <= maxImgs && totalBytes <= maxBytes {
		return
	}

	remCount := len(live)
	remBytes := totalBytes
	var toEvict []wireImageOccurrence
	for _, occ := range live {
		if !forceZero && remCount <= keepImgs && remBytes <= maxBytes {
			break
		}
		toEvict = append(toEvict, occ)
		remCount--
		remBytes -= imageRawByteLen(occ.img)
	}
	if len(toEvict) == 0 {
		return
	}

	var existing map[string]string
	var learned *int
	if state != nil {
		existing = maps.Clone(state.ImageDigests)
		learned = state.LearnedMaxImages
	}
	synthesized := a.ensureImageDigests(ctx, history, toEvict, existing, learned, forceZero, sink)
	if ctx.Err() != nil {
		return
	}

	a.mu.Lock()
	cur := a.compactionStateLocked()
	if cur == nil {
		cur = &CompactionState{}
	}
	if cur.ImageDigests == nil {
		cur.ImageDigests = make(map[string]string, len(synthesized))
	}
	for k, d := range synthesized {
		cur.ImageDigests[k] = truncateRunes(d, MaxImageDigestChars)
	}
	trimImageDigestsMapAt(cur.ImageDigests, a.messages, a.baseMsgIdx, cur.KeepFrom)
	if cur.EvictedImages == nil {
		cur.EvictedImages = make(map[string]bool, len(toEvict))
	}
	for _, occ := range toEvict {
		cur.EvictedImages[occ.occKey] = true
	}
	a.setCompactionStateLocked(cur)
	a.notePrefixShiftLocked()
	a.rev++
	onState := a.OnCompactionState
	snapState := cur.Clone()
	a.mu.Unlock()

	if onState != nil {
		onState(snapState)
	}
}

// shedWireImagesReactiveWithProgress learns an optional provider image cap and dehydrates
// oldest live wire images down to targetKeep, returning how many images were
// newly dehydrated (or newly suppressed by LearnedMaxImages=0) and how many stay live.
func (a *Agent) shedWireImagesReactiveWithProgress(
	ctx context.Context,
	learnedCap *int,
	targetKeep int,
	forceDeterministic bool,
	sink func(string),
) (int, int) {
	if ctx.Err() != nil {
		return 0, 0
	}
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	a.mu.Unlock()

	keepFrom := baseMsgIdx
	if ok, kf := projectionAnchorAt(state, baseMsgIdx, len(history)); ok {
		keepFrom = kf
	}
	live, totalBytes := collectLiveWireImagesAt(history, baseMsgIdx, keepFrom, state)

	if targetKeep < 0 {
		targetKeep = 0
	}
	maxBytes := a.effectiveMaxWireImageBytes()
	remCount := len(live)
	remBytes := totalBytes
	var toEvict []wireImageOccurrence
	for _, occ := range live {
		if remCount <= targetKeep && remBytes <= maxBytes {
			break
		}
		toEvict = append(toEvict, occ)
		remCount--
		remBytes -= imageRawByteLen(occ.img)
	}

	var existing map[string]string
	effectiveLearned := learnedCap
	if state != nil {
		existing = maps.Clone(state.ImageDigests)
		if effectiveLearned == nil {
			effectiveLearned = state.LearnedMaxImages
		}
	}
	forceDet := forceDeterministic || (effectiveLearned != nil && *effectiveLearned <= 0)
	var synthesized map[string]string
	if len(toEvict) > 0 {
		synthesized = a.ensureImageDigests(ctx, history, toEvict, existing, effectiveLearned, forceDet, sink)
	}
	if ctx.Err() != nil {
		return 0, len(live)
	}

	a.mu.Lock()
	cur := a.compactionStateLocked()
	if cur == nil {
		cur = &CompactionState{}
	}
	capChanged := false
	if learnedCap != nil {
		capped := max(0, *learnedCap)
		if cur.LearnedMaxImages == nil || capped < *cur.LearnedMaxImages {
			v := capped
			cur.LearnedMaxImages = &v
			capChanged = true
		}
	}
	if len(synthesized) > 0 {
		if cur.ImageDigests == nil {
			cur.ImageDigests = make(map[string]string, len(synthesized))
		}
		for k, d := range synthesized {
			cur.ImageDigests[k] = truncateRunes(d, MaxImageDigestChars)
		}
		trimImageDigestsMapAt(cur.ImageDigests, a.messages, a.baseMsgIdx, cur.KeepFrom)
	}
	if len(toEvict) > 0 {
		if cur.EvictedImages == nil {
			cur.EvictedImages = make(map[string]bool, len(toEvict))
		}
		for _, occ := range toEvict {
			cur.EvictedImages[occ.occKey] = true
		}
	}
	changed := capChanged || len(toEvict) > 0
	var onState func(*CompactionState)
	var snapState *CompactionState
	if changed {
		a.setCompactionStateLocked(cur)
		if len(toEvict) > 0 {
			a.notePrefixShiftLocked()
		}
		a.rev++
		onState = a.OnCompactionState
		snapState = cur.Clone()
	}
	a.mu.Unlock()

	if onState != nil && snapState != nil {
		onState(snapState)
	}
	return len(toEvict), remCount
}

// ensureSpanImageDigestsAt populates workingState.ImageDigests for all ImageBlocks
// in history[startIdx:endIdx] before compaction summarizes or folds them.
func (a *Agent) ensureSpanImageDigestsAt(
	ctx context.Context,
	history []provider.Message,
	baseMsgIdx int,
	startIdx, endIdx int,
	workingState *CompactionState,
	sink func(string),
) {
	if ctx.Err() != nil || workingState == nil || startIdx < 0 || endIdx <= startIdx || startIdx >= len(history) {
		return
	}
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}
	if endIdx > len(history) {
		endIdx = len(history)
	}
	var targets []wireImageOccurrence
	for localIdx := startIdx; localIdx < endIdx; localIdx++ {
		msgIdx := baseMsgIdx + localIdx
		m := history[localIdx]
		blockOrd := 0
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				imgKey := provider.ImageKey(v)
				targets = append(targets, wireImageOccurrence{
					msgIdx:   msgIdx,
					localIdx: localIdx,
					blockIdx: blockOrd,
					occKey:   ImageOccurrenceKey(msgIdx, blockOrd, imgKey),
					imgKey:   imgKey,
					img:      v,
				})
				blockOrd++
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if ib, ok := inner.(provider.ImageBlock); ok {
						imgKey := provider.ImageKey(ib)
						targets = append(targets, wireImageOccurrence{
							msgIdx:   msgIdx,
							localIdx: localIdx,
							blockIdx: blockOrd,
							occKey:   ImageOccurrenceKey(msgIdx, blockOrd, imgKey),
							imgKey:   imgKey,
							img:      ib,
						})
						blockOrd++
					}
				}
			}
		}
	}
	if len(targets) == 0 {
		return
	}
	forceDet := workingState.LearnedMaxImages != nil && *workingState.LearnedMaxImages <= 0
	synthesized := a.ensureImageDigests(ctx, history, targets, workingState.ImageDigests, workingState.LearnedMaxImages, forceDet, sink)
	if ctx.Err() != nil || len(synthesized) == 0 {
		return
	}
	if workingState.ImageDigests == nil {
		workingState.ImageDigests = make(map[string]string, len(synthesized))
	}
	for k, d := range synthesized {
		workingState.ImageDigests[k] = truncateRunes(d, MaxImageDigestChars)
	}
	trimImageDigestsMapAt(workingState.ImageDigests, history, baseMsgIdx, baseMsgIdx+endIdx)
}

func (a *Agent) ensureImageDigests(
	ctx context.Context,
	history []provider.Message,
	targets []wireImageOccurrence,
	existing map[string]string,
	learnedMax *int,
	forceDeterministic bool,
	sink func(string),
) map[string]string {
	out := make(map[string]string, len(targets))
	var missing []wireImageOccurrence
	seenKey := make(map[string]bool, len(targets))

	for _, t := range targets {
		if d := strings.TrimSpace(existing[t.imgKey]); d != "" {
			out[t.imgKey] = d
			continue
		}
		if seenKey[t.imgKey] {
			continue
		}
		seenKey[t.imgKey] = true
		missing = append(missing, t)
	}
	if len(missing) == 0 || ctx.Err() != nil {
		return out
	}

	var sinkMu sync.Mutex
	pulse := func() {
		if sink == nil {
			return
		}
		sinkMu.Lock()
		sink("")
		sinkMu.Unlock()
	}

	canVision := a.Client != nil && !forceDeterministic && (learnedMax == nil || *learnedMax > 0)
	if !canVision {
		for _, t := range missing {
			pulse()
			out[t.imgKey] = BuildDeterministicImageDigest(history, t.localIdx, t.img)
		}
		return out
	}

	var mu sync.Mutex
	visionRejected := false
	ch := make(chan wireImageOccurrence, len(missing))
	for _, t := range missing {
		ch <- t
	}
	close(ch)

	workers := min(visionDigestWorkers, len(missing))
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for item := range ch {
				if ctx.Err() != nil {
					return
				}
				pulse()
				mu.Lock()
				skipLLM := visionRejected
				mu.Unlock()

				var digest string
				if !skipLLM && ctx.Err() == nil {
					txt, unsupported := a.transcribeImageViaLLM(ctx, item.img, pulse)
					if ctx.Err() != nil {
						return
					}
					if unsupported {
						mu.Lock()
						visionRejected = true
						mu.Unlock()
					}
					digest = strings.TrimSpace(txt)
				}
				if ctx.Err() != nil {
					return
				}
				if digest == "" {
					digest = BuildDeterministicImageDigest(history, item.localIdx, item.img)
				}
				digest = truncateRunes(digest, MaxImageDigestChars)
				mu.Lock()
				out[item.imgKey] = digest
				mu.Unlock()
				pulse()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return out
}

// lowAuxiliaryReasoning returns "low" when the parent session has reasoning
// enabled and "" when reasoning is off. Auxiliary subcalls (vision transcription
// and standalone compaction summarization) send "low" rather than disabling
// thinking outright so always-thinking models (e.g. deepseek-flash that ignore
// thinking:{type:"disabled"}) receive an explicit low effort tier and bounded
// thinking budget instead of falling back to high/unbounded thinking.
func lowAuxiliaryReasoning(sessionReasoning string) string {
	if provider.NormalizeReasoning(sessionReasoning) == "" {
		return ""
	}
	return "low"
}

func (a *Agent) transcribeImageViaLLM(ctx context.Context, img provider.ImageBlock, pulse func()) (string, bool) {
	a.mu.Lock()
	client := a.Client
	model := a.Model
	reasoning := a.Reasoning
	maxTokens := a.MaxTokens
	sessionID := a.SessionID
	onUsage := a.OnUsage
	a.mu.Unlock()

	if client == nil || (len(img.Data) == 0 && img.URL == "" && img.BlobSHA256 == "") {
		return "", false
	}

	childCtx, cancel := context.WithTimeout(ctx, VisionTranscriberTimeout)
	defer cancel()

	visionMaxTokens := VisionTranscriberMaxTokens
	if maxTokens > 0 && visionMaxTokens > maxTokens {
		visionMaxTokens = maxTokens
	}

	req := provider.Request{
		Model:     model,
		System:    VisionTranscriberSystemPrompt,
		MaxTokens: visionMaxTokens,
		Tools:     nil,
		Reasoning: lowAuxiliaryReasoning(reasoning),
		SessionID: sessionID,
		NoCache:   true,
		Messages: []provider.Message{
			{
				Role: provider.RoleUser,
				Content: []provider.Content{
					img,
					provider.TextBlock{Text: "Transcribe all visible text/OCR verbatim, UI layout/state, errors, numbers, and visual details into dense Markdown bullets (<= 1200 chars)."},
				},
				Time: time.Now(),
				Meta: map[string]string{"vision_digest": "true"},
			},
		},
	}

	stream, err := client.Stream(childCtx, req)
	if err != nil {
		vErr := ClassifyVisionOrPayloadError(err)
		return "", vErr != nil && vErr.Kind == KindVisionUnsupported
	}

	var sb strings.Builder
	var runUsage provider.Usage
	var streamErr error
	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventStart:
			if pulse != nil {
				pulse()
			}
		case provider.EventTextDelta:
			sb.WriteString(e.Delta)
			if pulse != nil {
				pulse()
			}
		case provider.EventReasoningDelta:
			if pulse != nil {
				pulse()
			}
		case provider.EventToolStart, provider.EventToolArgs, provider.EventToolEnd:
			if pulse != nil {
				pulse()
			}
		case provider.EventUsage:
			runUsage = runUsage.Add(e.Usage)
			if pulse != nil {
				pulse()
			}
		case provider.EventDone:
			if pulse != nil {
				pulse()
			}
			if e.Err != nil {
				streamErr = e.Err
			} else if sb.Len() == 0 {
				for _, c := range e.Message.Content {
					if tb, ok := c.(provider.TextBlock); ok && tb.Text != "" {
						sb.WriteString(tb.Text)
					}
				}
			}
		}
	}

	if runUsage.InputTokens > 0 || runUsage.OutputTokens > 0 || runUsage.CacheReadTokens > 0 || runUsage.CacheWriteTokens > 0 {
		total, _ := a.AddSubagentUsage(runUsage)
		if onUsage != nil {
			onUsage(total)
		}
	}

	if streamErr != nil {
		vErr := ClassifyVisionOrPayloadError(streamErr)
		return "", vErr != nil && vErr.Kind == KindVisionUnsupported
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", false
	}
	return truncateRunes(text, MaxImageDigestChars), false
}

func trimImageDigestsMapAt(digests map[string]string, history []provider.Message, baseMsgIdx int, globalKeepFrom int) {
	if len(digests) <= MaxCachedImageDigests {
		return
	}
	activeKeys := map[string]bool{}
	localStart := globalKeepFrom - max(0, baseMsgIdx)
	if localStart < 0 {
		localStart = 0
	}
	for i := localStart; i < len(history); i++ {
		for _, c := range history[i].Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				activeKeys[provider.ImageKey(v)] = true
			case provider.ToolResultBlock:
				for _, inner := range v.Content {
					if ib, ok := inner.(provider.ImageBlock); ok {
						activeKeys[provider.ImageKey(ib)] = true
					}
				}
			}
		}
	}
	var candidates []string
	for k := range digests {
		if !activeKeys[k] {
			candidates = append(candidates, k)
		}
	}
	sort.Strings(candidates)
	for _, k := range candidates {
		if len(digests) <= MaxCachedImageDigests {
			return
		}
		delete(digests, k)
	}
	if len(digests) > MaxCachedImageDigests {
		all := make([]string, 0, len(digests))
		for k := range digests {
			all = append(all, k)
		}
		sort.Strings(all)
		for _, k := range all {
			if len(digests) <= MaxCachedImageDigests {
				break
			}
			delete(digests, k)
		}
	}
}

// projectWireImagesTail returns a projected copy of tail (raw indices starting at
// rawOffset) where every evicted ImageBlock (or all ImageBlocks when LearnedMaxImages==0)
// is replaced with a [Visual Digest — ...] TextBlock without mutating tail.
func projectWireImagesTail(tail []provider.Message, rawOffset int, state *CompactionState) []provider.Message {
	if state == nil || len(tail) == 0 {
		return tail
	}
	forceAll := state.LearnedMaxImages != nil && *state.LearnedMaxImages <= 0
	if !forceAll && len(state.EvictedImages) == 0 {
		return tail
	}

	var out []provider.Message
	for localIdx, m := range tail {
		msgIdx := rawOffset + localIdx
		replaced, changed := projectMessageImages(m, msgIdx, tail, localIdx, state.EvictedImages, state.ImageDigests, forceAll)
		if !changed {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = make([]provider.Message, 0, len(tail))
			out = append(out, tail[:localIdx]...)
		}
		out = append(out, replaced)
	}
	if out == nil {
		return tail
	}
	return out
}

func projectMessageImages(
	m provider.Message,
	msgIdx int,
	tail []provider.Message,
	localIdx int,
	evicted map[string]bool,
	digests map[string]string,
	forceAll bool,
) (provider.Message, bool) {
	changed := false
	blockOrd := 0
	newContent := make([]provider.Content, len(m.Content))

	resolveDigest := func(img provider.ImageBlock) string {
		key := provider.ImageKey(img)
		if d := strings.TrimSpace(digests[key]); d != "" {
			return d
		}
		return BuildDeterministicImageDigest(tail, localIdx, img)
	}

	for i, c := range m.Content {
		switch v := c.(type) {
		case provider.ImageBlock:
			imgKey := provider.ImageKey(v)
			if forceAll || isImageOccurrenceEvicted(evicted, msgIdx, blockOrd, imgKey) {
				newContent[i] = provider.TextBlock{Text: FormatVisualDigestBlock(v, resolveDigest(v))}
				changed = true
			} else {
				newContent[i] = c
			}
			blockOrd++
		case provider.ToolResultBlock:
			innerChanged := false
			newInner := make([]provider.Content, len(v.Content))
			for j, ic := range v.Content {
				if ib, ok := ic.(provider.ImageBlock); ok {
					imgKey := provider.ImageKey(ib)
					if forceAll || isImageOccurrenceEvicted(evicted, msgIdx, blockOrd, imgKey) {
						newInner[j] = provider.TextBlock{Text: FormatVisualDigestBlock(ib, resolveDigest(ib))}
						innerChanged = true
					} else {
						newInner[j] = ic
					}
					blockOrd++
				} else {
					newInner[j] = ic
				}
			}
			if innerChanged {
				cpTR := v
				cpTR.Content = newInner
				newContent[i] = cpTR
				changed = true
			} else {
				newContent[i] = c
			}
		default:
			newContent[i] = c
		}
	}
	if !changed {
		return m, false
	}
	cpMsg := m
	cpMsg.Content = newContent
	return cpMsg, true
}

// capPrefixWireImages caps live ImageBlocks in an already-projected message slice
// (used by runWarmPrefixDirective so warm-prefix summarization never overflows on
// image counts or payload bytes even when invoked before oneTurn).
func capPrefixWireImages(msgs []provider.Message, digests map[string]string, keepMax int, maxBytes int) []provider.Message {
	if keepMax < 0 {
		keepMax = 0
	}
	type pos struct {
		msgIdx int
		blkOrd int
		bytes  int
	}
	var all []pos
	totalBytes := 0
	for mi, m := range msgs {
		ord := 0
		for _, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				b := imageRawByteLen(v)
				all = append(all, pos{msgIdx: mi, blkOrd: ord, bytes: b})
				totalBytes += b
				ord++
			case provider.ToolResultBlock:
				for _, ic := range v.Content {
					if ib, ok := ic.(provider.ImageBlock); ok {
						b := imageRawByteLen(ib)
						all = append(all, pos{msgIdx: mi, blkOrd: ord, bytes: b})
						totalBytes += b
						ord++
					}
				}
			}
		}
	}
	if len(all) <= keepMax && (maxBytes <= 0 || totalBytes <= maxBytes) {
		return msgs
	}
	evict := make(map[string]bool)
	remCount := len(all)
	remBytes := totalBytes
	for _, p := range all {
		if remCount <= keepMax && (maxBytes <= 0 || remBytes <= maxBytes) {
			break
		}
		evict[fmt.Sprintf("%d:%d", p.msgIdx, p.blkOrd)] = true
		remCount--
		remBytes -= p.bytes
	}
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		replaced, changed := projectMessageImages(m, i, msgs, i, evict, digests, keepMax == 0)
		if changed {
			out[i] = replaced
		} else {
			out[i] = m
		}
	}
	return out
}
