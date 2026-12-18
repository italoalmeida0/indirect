package core

import (
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

const (
	// CacheMissTTLWindow is the warm-cache window (inside the 5m prompt-cache
	// TTL) within which an unexplained drop in CacheReadTokens indicates a
	// prefix-stability regression.
	CacheMissTTLWindow = 4*time.Minute + 30*time.Second

	// CacheMissMinPromptTokens is the minimum prior prompt size (total input
	// tokens) before flagging an unexplained cache-read drop.
	CacheMissMinPromptTokens = 8192

	// ColdCacheTTLThreshold is the idle gap after which the upstream prompt
	// cache is presumed cold and ViewLatch may opportunistically flush.
	ColdCacheTTLThreshold = 5 * time.Minute

	// ColdCacheSupersedeMinBytes is the lowered Stage-1 superseded-read commit
	// threshold used when the upstream prompt cache is already cold.
	ColdCacheSupersedeMinBytes = 4 * 1024
)

// CacheMissAnomaly describes an unexplained drop in prompt-cache reads within
// CacheMissTTLWindow when no intentional prefix shift occurred.
type CacheMissAnomaly struct {
	Step            int
	ExpectedMin     int
	ActualCacheRead int
	CacheWrite      int
	InputTokens     int
	ElapsedMs       int64
}

// CacheBaseline snapshots the prompt-cache monitoring baseline for lock-free
// cross-turn preservation between a host actor and turn workers.
type CacheBaseline struct {
	LastRequestAt         time.Time
	LastCacheReqAt        time.Time
	LastCachePromptTokens int
	LastCacheModel        string
}

func (a *Agent) nowLocked() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Agent) now() time.Time {
	a.mu.Lock()
	fn := a.Now
	a.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// fireReadLedgerReset invokes OnReadLedgerReset outside a.mu so the host can
// clear ReadLedger covered ranges without risking mutex inversion.
func (a *Agent) fireReadLedgerReset() {
	a.mu.Lock()
	cb := a.OnReadLedgerReset
	a.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// NotePrefixShift records that the request prefix intentionally changed (e.g.
// compaction, ViewLatch advance, skill-epoch change, or model switch) so the
// cache-miss detector skips comparing the next step against the old prefix.
func (a *Agent) NotePrefixShift() {
	a.mu.Lock()
	a.notePrefixShiftLocked()
	a.mu.Unlock()
}

func (a *Agent) notePrefixShiftLocked() {
	a.cachePrefixEpoch++
	a.lastCacheReqAt = time.Time{}
	a.lastCachePromptTokens = 0
}

// CacheBaseline returns a value copy of the prompt-cache timing and token
// baseline tracked by this Agent.
func (a *Agent) CacheBaseline() CacheBaseline {
	a.mu.Lock()
	defer a.mu.Unlock()
	return CacheBaseline{
		LastRequestAt:         a.LastRequestAt,
		LastCacheReqAt:        a.lastCacheReqAt,
		LastCachePromptTokens: a.lastCachePromptTokens,
		LastCacheModel:        a.lastCacheModel,
	}
}

// SeedCacheBaseline restores a previously captured prompt-cache baseline before
// a resumed turn starts.
func (a *Agent) SeedCacheBaseline(b CacheBaseline) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.LastRequestAt = b.LastRequestAt
	a.lastCacheReqAt = b.LastCacheReqAt
	a.lastCachePromptTokens = b.LastCachePromptTokens
	a.lastCacheModel = b.LastCacheModel
}

// MaybeFlushColdCacheViewLatch opportunistically advances ViewLatch
// (PrunedBefore + pending Stage-1 SupersededCalls with a 4 KiB threshold) when
// the upstream prompt cache is already cold (> ColdCacheTTLThreshold since
// LastRequestAt). Recent turns (last 2 visible user turns) and the 40K recent
// tool-token budget remain protected. Returns true if anything was pruned.
func (a *Agent) MaybeFlushColdCacheViewLatch() bool {
	a.mu.Lock()
	lastReq := a.LastRequestAt
	now := a.nowLocked()
	if lastReq.IsZero() || now.Sub(lastReq) <= ColdCacheTTLThreshold {
		a.mu.Unlock()
		return false
	}
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	a.mu.Unlock()

	if len(history) == 0 {
		return false
	}

	globalKeepFrom := baseMsgIdx
	prevPrunedBefore := 0
	var existing map[string]SupersededCall
	if state != nil {
		if ok, kf := projectionAnchorAt(state, baseMsgIdx, len(history)); ok {
			globalKeepFrom = kf
		}
		prevPrunedBefore = state.PrunedBefore
		existing = state.SupersededCalls
	}

	wm := ComputeLatchWatermarkAt(history, baseMsgIdx, globalKeepFrom, PruneProtectTokens)
	nextPrunedBefore := max(prevPrunedBefore, wm)
	candidates, savedBytes := FindSupersededReadsAt(history, baseMsgIdx, globalKeepFrom, existing, nextPrunedBefore)
	commitSuperseded := len(candidates) > 0 && savedBytes >= ColdCacheSupersedeMinBytes

	advanceWatermark := nextPrunedBefore > prevPrunedBefore
	if !advanceWatermark && !commitSuperseded {
		return false
	}

	a.mu.Lock()
	cur := a.compactionStateLocked()
	if cur == nil {
		cur = &CompactionState{}
	}
	pruned := false
	if nextPrunedBefore > cur.PrunedBefore {
		cur.PrunedBefore = nextPrunedBefore
		pruned = true
	}
	if commitSuperseded {
		if cur.SupersededCalls == nil {
			cur.SupersededCalls = make(map[string]SupersededCall, len(candidates))
		}
		for callID, entry := range candidates {
			if _, exists := cur.SupersededCalls[callID]; !exists {
				cur.SupersededCalls[callID] = entry
				pruned = true
			}
		}
	}
	var (
		onState           func(*CompactionState)
		onReadLedgerReset func()
	)
	if pruned {
		a.setCompactionStateLocked(cur)
		a.notePrefixShiftLocked()
		a.rev++
		onState = a.OnCompactionState
		onReadLedgerReset = a.OnReadLedgerReset
	}
	a.mu.Unlock()

	if pruned {
		if onState != nil {
			onState(a.CompactionChain())
		}
		if onReadLedgerReset != nil {
			onReadLedgerReset()
		}
	}
	return pruned
}
