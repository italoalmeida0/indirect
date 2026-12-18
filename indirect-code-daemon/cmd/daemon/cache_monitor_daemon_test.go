package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
)

func TestDaemonCacheMissAnomalyEmitsStructuredTrace(t *testing.T) {
	dir := t.TempDir()

	// Save & restore global trace state.
	prevEnabled := traceEnabled.Load()
	globalTrace.mu.Lock()
	prevDir := globalTrace.dir
	prevDate := globalTrace.date
	prevF := globalTrace.f
	prevW := globalTrace.w
	globalTrace.dir = filepath.Join(dir, "trace")
	globalTrace.date = ""
	globalTrace.f = nil
	globalTrace.w = nil
	globalTrace.mu.Unlock()
	traceEnabled.Store(true)
	t.Cleanup(func() {
		traceEnabled.Store(prevEnabled)
		globalTrace.mu.Lock()
		if globalTrace.w != nil {
			_ = globalTrace.w.Flush()
		}
		if globalTrace.f != nil {
			_ = globalTrace.f.Close()
		}
		globalTrace.dir = prevDir
		globalTrace.date = prevDate
		globalTrace.f = prevF
		globalTrace.w = prevW
		globalTrace.mu.Unlock()
	})

	w := &turnBridge{env: workerEnv{actorID: "sess-cache-test"}}
	w.onCacheMissAnomaly(core.CacheMissAnomaly{
		Step:            3,
		ExpectedMin:     9000,
		ActualCacheRead: 512,
		CacheWrite:      17500,
		InputTokens:     250,
		ElapsedMs:       45000,
	})

	today := time.Now().Format("2006-01-02")
	raw, err := os.ReadFile(filepath.Join(dir, "trace", today+".jsonl"))
	if err != nil {
		t.Fatalf("read trace jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		t.Fatal("expected at least 1 trace line")
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("parse trace jsonl: %v", err)
	}
	if rec["ev"] != "cache_miss_anomaly" {
		t.Fatalf("ev = %v, want cache_miss_anomaly", rec["ev"])
	}
	if rec["sessionId"] != "sess-cache-test" {
		t.Fatalf("sessionId = %v", rec["sessionId"])
	}
	for k, want := range map[string]float64{
		"step":            3,
		"expectedMin":     9000,
		"actualCacheRead": 512,
		"cacheWrite":      17500,
		"inputTokens":     250,
		"elapsedMs":       45000,
	} {
		if got, ok := rec[k].(float64); !ok || got != want {
			t.Fatalf("field %s = %v, want %v", k, rec[k], want)
		}
	}
}

func TestSessionActorPreservesReadLedgerAndCacheBaselineAcrossTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "main.go")
	sum := sha256.Sum256([]byte("package main\nfunc main() {}\n"))

	ft1 := tools.NewFileTracker()
	_ = ft1.CheckAndRecordRead(target, sum, 1, 2)

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	baseline := core.CacheBaseline{
		LastRequestAt:         baseTime,
		LastCacheReqAt:        baseTime.Add(5 * time.Second),
		LastCachePromptTokens: 16384,
		LastCacheModel:        "claude-sonnet-4-6",
	}

	act := &sessionActor{
		id:            "s1",
		readLedger:    cloneReadLedgerEntries(ft1.SnapshotReadLedger()),
		cacheBaseline: baseline,
		rec:           &SessionRecord{ID: "s1", CWD: dir},
	}

	snap, _ := snapshotTurn(act, 1, "turn 2", nil)
	ft2 := tools.NewFileTracker()
	seedFileTrackerFromSession(ft2, dir, snap)

	// Second read of unchanged file in Turn 2 should suppress via restored ReadLedger!
	dec := ft2.CheckAndRecordRead(target, sum, 1, 2)
	if !dec.Suppressed {
		t.Fatalf("expected restored ReadLedger to suppress unchanged duplicate read across turns, got %+v", dec)
	}
	if snap.cacheBaseline != baseline {
		t.Fatalf("cacheBaseline mismatch: got %+v, want %+v", snap.cacheBaseline, baseline)
	}

	// Clearing ledger (as on compaction) produces empty snapshot that replaces actor state cleanly.
	ft2.ResetReadLedger()
	if got := ft2.SnapshotReadLedger(); len(got) != 0 {
		t.Fatalf("expected empty ReadLedger snapshot after reset, got %+v", got)
	}
}
