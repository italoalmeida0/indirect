package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/provider"
)

const (
	// PruneProtectTokens is the budget of recent tool output tokens kept verbatim.
	PruneProtectTokens = 40000
	// ToolOutputMaxChars is the maximum character length for older individual tool outputs.
	ToolOutputMaxChars = 2000
	// PrunedToolNotice replaces the body of pruned tool results.
	PrunedToolNotice = "[Old tool result content cleared]"

	// Stage1SupersedeMinBytes is the minimum recoverable byte savings required
	// before Stage-1 dedup batch-commits superseded read rewrites (amortizing
	// upstream KV-cache impact).
	Stage1SupersedeMinBytes = 64 * 1024
	// Stage1WriteArgCollapseBytes is the argument byte threshold above which
	// older write/edit tool call arguments (below PrunedBefore) collapse into
	// compact (path, bytes, sha256) tombstones during compaction boundary passes.
	Stage1WriteArgCollapseBytes = 4 * 1024
	// SupersededReadNotice replaces the body of a read tool result superseded by
	// a newer identical read or invalidated by a subsequent edit/write.
	SupersededReadNotice = "[superseded — see latest read/edit]"
)

// SupersededCall records a cache-aware Stage-1 rewrite of an obsolete read tool
// result, keyed by CallID in CompactionState.SupersededCalls.
type SupersededCall struct {
	Notice   string `json:"notice"`
	ByMsgIdx int    `json:"byMsgIdx"`
}

// ApplyViewLatchTail applies monotonic watermark tool-output pruning (and old
// write/edit argument tombstone collapse) over a raw history tail slice
// starting at rawStart (`history[rawStart:]`).
//
// Unlike sliding per-turn PruneOldToolResults (which recomputed a moving
// T-2 user-turn / 40K-token boundary on every turn and tool step, mutating
// middle message bytes and invalidating upstream KV caches), ViewLatch only
// clears heavy tool outputs and collapses oversized write/edit arguments
// strictly below state.PrunedBefore. Because PrunedBefore advances monotonically
// ONLY at compaction/overflow boundaries, every byte of the projected context
// remains 100% immutable across quiet turns and across all 1..N tool steps
// within a turn.
//
// The input slice and underlying message content slices are never mutated.
func ApplyViewLatchTail(tail []provider.Message, rawStart int, prunedBefore int) []provider.Message {
	if len(tail) == 0 || prunedBefore <= rawStart {
		return tail
	}

	limit := prunedBefore - rawStart
	if limit > len(tail) {
		limit = len(tail)
	}

	var out []provider.Message
	for i := 0; i < limit; i++ {
		m := tail[i]
		var (
			prunedMsg provider.Message
			changed   bool
		)
		switch m.Role {
		case provider.RoleTool:
			prunedMsg, changed = latchPruneToolMessage(m)
		case provider.RoleAssistant:
			prunedMsg, changed = collapseOldWriteEditArgsMessage(m)
		default:
			continue
		}
		if !changed {
			continue
		}
		if out == nil {
			out = make([]provider.Message, len(tail))
			copy(out, tail)
		}
		out[i] = prunedMsg
	}
	if out == nil {
		return tail
	}
	return out
}

// ApplyViewLatchTailWithState applies monotonic watermark pruning, oversized
// write/edit argument collapsing below state.PrunedBefore, and batch-committed
// Stage-1 superseded read rewrites from state.SupersededCalls.
func ApplyViewLatchTailWithState(tail []provider.Message, rawStart int, state *CompactionState) []provider.Message {
	if len(tail) == 0 || state == nil {
		return tail
	}
	msgs := ApplyViewLatchTail(tail, rawStart, state.PrunedBefore)
	if len(state.SupersededCalls) == 0 {
		return msgs
	}
	var out []provider.Message
	for i, m := range msgs {
		if m.Role != provider.RoleTool {
			continue
		}
		replaced, changed := applySupersededToolMessage(m, state.SupersededCalls)
		if !changed {
			continue
		}
		if out == nil {
			out = make([]provider.Message, len(msgs))
			copy(out, msgs)
		}
		out[i] = replaced
	}
	if out == nil {
		return msgs
	}
	return out
}

type collapsedWriteArgTombstone struct {
	Bytes     int    `json:"bytes"`
	Collapsed bool   `json:"collapsed"`
	Path      string `json:"path,omitempty"`
	SHA256    string `json:"sha256"`
}

func collapseOldWriteEditArgsMessage(m provider.Message) (provider.Message, bool) {
	modified := false
	newContent := make([]provider.Content, len(m.Content))
	for idx, c := range m.Content {
		tc, ok := c.(provider.ToolCallBlock)
		if !ok || tc.Server {
			newContent[idx] = c
			continue
		}
		if (tc.Name == "write" || tc.Name == "edit" || tc.Name == "patch") && len(tc.Arguments) > Stage1WriteArgCollapseBytes {
			sum := sha256.Sum256(tc.Arguments)
			tomb := collapsedWriteArgTombstone{
				Bytes:     len(tc.Arguments),
				Collapsed: true,
				Path:      toolArgPath(string(tc.Arguments)),
				SHA256:    hex.EncodeToString(sum[:]),
			}
			raw, err := json.Marshal(tomb)
			if err == nil {
				tc.Arguments = raw
				modified = true
			}
		}
		newContent[idx] = tc
	}
	if !modified {
		return m, false
	}
	cp := m
	cp.Content = newContent
	return cp, true
}

func applySupersededToolMessage(m provider.Message, superseded map[string]SupersededCall) (provider.Message, bool) {
	modified := false
	newContent := make([]provider.Content, len(m.Content))
	for idx, c := range m.Content {
		trb, ok := c.(provider.ToolResultBlock)
		if !ok {
			newContent[idx] = c
			continue
		}
		entry, hit := superseded[trb.CallID]
		if !hit {
			newContent[idx] = c
			continue
		}
		notice := entry.Notice
		if notice == "" {
			notice = SupersededReadNotice
		}
		blockMod := false
		innerOut := make([]provider.Content, len(trb.Content))
		for j, inner := range trb.Content {
			tb, isText := inner.(provider.TextBlock)
			if isText && tb.Text != notice && tb.Text != PrunedToolNotice {
				innerOut[j] = provider.TextBlock{
					Text:             notice,
					ThoughtSignature: tb.ThoughtSignature,
				}
				blockMod = true
			} else {
				innerOut[j] = inner
			}
		}
		if blockMod {
			trb.Content = innerOut
			modified = true
		}
		newContent[idx] = trb
	}
	if !modified {
		return m, false
	}
	cp := m
	cp.Content = newContent
	return cp, true
}

type stage1ReadMeta struct {
	callID  string
	path    string
	spanKey string
}

type stage1ActiveRead struct {
	callID      string
	path        string
	spanKey     string
	resultBytes int
}

func parseReadCallSpan(args json.RawMessage) (canonPath, spanKey string, ok bool) {
	var obj map[string]any
	if err := json.Unmarshal(args, &obj); err != nil {
		return "", "", false
	}
	rawPath := ""
	for _, k := range []string{"path", "file_path", "file"} {
		if s, isStr := obj[k].(string); isStr && strings.TrimSpace(s) != "" {
			rawPath = s
			break
		}
	}
	canonPath = canonicalToolTargetPath(rawPath)
	if canonPath == "" {
		return "", "", false
	}
	offset := jsonInt(obj, "offset", "start_line", "StartLine")
	limit := jsonInt(obj, "limit")
	endLine := jsonInt(obj, "end_line", "EndLine")
	spanKey = fmt.Sprintf("%s|%d|%d|%d", canonPath, offset, limit, endLine)
	return canonPath, spanKey, true
}

func parseWriteCallPath(args json.RawMessage) string {
	return canonicalToolTargetPath(toolArgPath(string(args)))
}

// FindSupersededReadsAt scans the unfolded tail history[localKeepFrom:] for
// read tool results that were superseded by a later read of the exact same
// (path, offset, limit) span OR invalidated by a later edit/write on that path.
// Returns newly superseded entries (excluding already-recorded entries and
// outputs already cleared below prunedBefore) plus the total recoverable bytes.
func FindSupersededReadsAt(
	history []provider.Message,
	baseMsgIdx int,
	globalKeepFrom int,
	existing map[string]SupersededCall,
	prunedBefore int,
) (map[string]SupersededCall, int) {
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}
	localKeep := globalKeepFrom - baseMsgIdx
	if localKeep < 0 {
		localKeep = 0
	}
	if localKeep >= len(history) {
		return nil, 0
	}

	readCalls := map[string]stage1ReadMeta{}
	writeCalls := map[string]string{}
	activeBySpan := map[string][]stage1ActiveRead{}
	activeByPath := map[string][]stage1ActiveRead{}
	candidates := map[string]SupersededCall{}
	recoverableBytes := 0

	markSuperseded := func(ar stage1ActiveRead, byGlobalIdx int) {
		if ar.callID == "" {
			return
		}
		if existing != nil {
			if _, already := existing[ar.callID]; already {
				return
			}
		}
		if _, already := candidates[ar.callID]; already {
			return
		}
		savings := ar.resultBytes - len(SupersededReadNotice)
		if savings <= 0 {
			return
		}
		candidates[ar.callID] = SupersededCall{
			Notice:   SupersededReadNotice,
			ByMsgIdx: byGlobalIdx,
		}
		recoverableBytes += savings
	}

	for i := localKeep; i < len(history); i++ {
		globalIdx := baseMsgIdx + i
		m := history[i]
		switch m.Role {
		case provider.RoleAssistant:
			for _, c := range m.Content {
				tc, ok := c.(provider.ToolCallBlock)
				if !ok || tc.Server || tc.ID == "" {
					continue
				}
				switch tc.Name {
				case "read":
					if cp, sk, ok := parseReadCallSpan(tc.Arguments); ok {
						readCalls[tc.ID] = stage1ReadMeta{callID: tc.ID, path: cp, spanKey: sk}
					}
				case "edit", "write", "patch":
					if cp := parseWriteCallPath(tc.Arguments); cp != "" {
						writeCalls[tc.ID] = cp
					}
				}
			}
		case provider.RoleTool:
			for _, c := range m.Content {
				trb, ok := c.(provider.ToolResultBlock)
				if !ok || trb.IsError || trb.CallID == "" {
					continue
				}
				if rm, isRead := readCalls[trb.CallID]; isRead {
					for _, prev := range activeBySpan[rm.spanKey] {
						markSuperseded(prev, globalIdx)
					}
					activeBySpan[rm.spanKey] = nil
					// Only track this read as a future candidate if it wasn't
					// already cleared by PrunedBefore.
					textBytes := 0
					for _, inner := range trb.Content {
						if tb, ok := inner.(provider.TextBlock); ok {
							if globalIdx < prunedBefore && len(tb.Text) > ToolOutputMaxChars {
								continue
							}
							textBytes += len(tb.Text)
						}
					}
					if textBytes > len(SupersededReadNotice) {
						ar := stage1ActiveRead{
							callID:      trb.CallID,
							path:        rm.path,
							spanKey:     rm.spanKey,
							resultBytes: textBytes,
						}
						activeBySpan[rm.spanKey] = append(activeBySpan[rm.spanKey], ar)
						activeByPath[rm.path] = append(activeByPath[rm.path], ar)
					}
				} else if wp, isWrite := writeCalls[trb.CallID]; isWrite {
					for _, prev := range activeByPath[wp] {
						markSuperseded(prev, globalIdx)
						delete(activeBySpan, prev.spanKey)
					}
					delete(activeByPath, wp)
				}
			}
		}
	}

	if len(candidates) == 0 {
		return nil, 0
	}
	return candidates, recoverableBytes
}

func pruneSupersededCallsAbove(in map[string]SupersededCall, effectiveCut int) map[string]SupersededCall {
	if len(in) == 0 {
		return nil
	}
	var out map[string]SupersededCall
	for k, v := range in {
		if v.ByMsgIdx < effectiveCut {
			if out == nil {
				out = make(map[string]SupersededCall, len(in))
			}
			out[k] = v
		}
	}
	return out
}

func shiftSupersededCallsOnDrop(in map[string]SupersededCall, droppedIdx int) map[string]SupersededCall {
	if len(in) == 0 || droppedIdx < 0 {
		return in
	}
	out := make(map[string]SupersededCall, len(in))
	for k, v := range in {
		if droppedIdx == v.ByMsgIdx {
			continue
		}
		if droppedIdx < v.ByMsgIdx {
			v.ByMsgIdx--
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func latchPruneToolMessage(m provider.Message) (provider.Message, bool) {
	modified := false
	newContent := make([]provider.Content, len(m.Content))
	for idx, c := range m.Content {
		trb, ok := c.(provider.ToolResultBlock)
		if !ok {
			newContent[idx] = c
			continue
		}
		blockMod := false
		innerOut := make([]provider.Content, len(trb.Content))
		for j, inner := range trb.Content {
			tb, isText := inner.(provider.TextBlock)
			if isText && len(tb.Text) > ToolOutputMaxChars {
				innerOut[j] = provider.TextBlock{
					Text:             PrunedToolNotice,
					ThoughtSignature: tb.ThoughtSignature,
				}
				blockMod = true
			} else {
				innerOut[j] = inner
			}
		}
		if blockMod {
			trb.Content = innerOut
			modified = true
		}
		newContent[idx] = trb
	}
	if !modified {
		return m, false
	}
	cp := m
	cp.Content = newContent
	return cp, true
}

// ComputeLatchWatermarkAt computes the global raw-history watermark when
// history[0] corresponds to global transcript index baseMsgIdx.
func ComputeLatchWatermarkAt(history []provider.Message, baseMsgIdx int, globalKeepFrom int, protectTokens int) int {
	if baseMsgIdx < 0 {
		baseMsgIdx = 0
	}
	localKeep := globalKeepFrom - baseMsgIdx
	if localKeep < 0 {
		localKeep = 0
	}
	return baseMsgIdx + ComputeLatchWatermark(history, localKeep, protectTokens)
}

// ComputeLatchWatermark computes the monotonic raw-history index below which
// oversized tool outputs in the kept tail [keepFrom, len(history)) may be
// latched at a compaction or overflow boundary.
//
// It protects the last 2 visible user turns AND up to protectTokens of the
// most recent tool results. Calling this ONLY at compaction/overflow time
// guarantees zero mid-turn or quiet-turn prefix mutations.
func ComputeLatchWatermark(history []provider.Message, keepFrom int, protectTokens int) int {
	if keepFrom < 0 {
		keepFrom = 0
	}
	if keepFrom >= len(history) {
		return keepFrom
	}
	if protectTokens <= 0 {
		protectTokens = PruneProtectTokens
	}

	userTurns := 0
	recentUserBoundary := keepFrom
	hasTwoUserTurns := false
	for i := len(history) - 1; i >= keepFrom; i-- {
		if isUserBoundary(history[i]) {
			userTurns++
			if userTurns >= 2 {
				recentUserBoundary = i
				hasTwoUserTurns = true
				break
			}
		}
	}

	recentToolTokens := 0
	budgetBoundary := keepFrom
	exceededBudget := false
	for i := len(history) - 1; i >= keepFrom; i-- {
		m := history[i]
		if m.Role != provider.RoleTool {
			continue
		}
		msgToolToks := 0
		for _, c := range m.Content {
			trb, ok := c.(provider.ToolResultBlock)
			if !ok {
				continue
			}
			msgToolToks += provider.ContextTokens("", nil, []provider.Message{{
				Role:    provider.RoleTool,
				Content: []provider.Content{trb},
			}})
		}
		if recentToolTokens+msgToolToks > protectTokens {
			budgetBoundary = i + 1
			exceededBudget = true
			break
		}
		recentToolTokens += msgToolToks
	}

	wm := keepFrom
	if hasTwoUserTurns && recentUserBoundary > wm {
		wm = recentUserBoundary
	}
	if exceededBudget && budgetBoundary > wm {
		wm = budgetBoundary
	}
	if wm > len(history) {
		wm = len(history)
	}
	return wm
}
