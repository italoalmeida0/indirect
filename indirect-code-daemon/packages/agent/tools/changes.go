package tools

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// maxSnapshotBytes mirrors filetrack.MaxSnapshotBytes (2MB). Snapshot
// content beyond this is not stored; the file is only listed.
const maxSnapshotBytes = 2 << 20

func cappedSnapshot(data []byte) (string, bool) {
	if len(data) > maxSnapshotBytes {
		return "", true
	}
	return string(data), false
}

// ChangeTracker is the per-turn file snapshot area (incoming changes).
// Tools call it with first-sighting snapshots; nil disables tracking.
// Implemented by filetrack.TurnTracker; kept as an interface here so the
// tools package does not import daemon-level packages.
type ChangeTracker interface {
	NoteRead(absPath, content string)
	NoteWrite(absPath string, existed bool, oldContent string)
	NoteEditBefore(absPath, beforeContent string)
	NoteBinaryNew(absPath string)
	NoteBinaryEdit(absPath string, tooLarge bool)
}

type skipReadLedgerCtxKey struct{}

// withSkipReadLedger marks a tool execution context as an internal programmatic
// read (such as run_code PTC tools.read) whose output goes to a script rather
// than directly into the model transcript, so ReadLedger neither suppresses it
// nor marks its lines as shown to the model.
func withSkipReadLedger(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipReadLedgerCtxKey{}, true)
}

func shouldSkipReadLedger(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipReadLedgerCtxKey{}).(bool)
	return v
}

// LineRange is a 1-indexed inclusive line span [Start, End].
type LineRange struct {
	Start int
	End   int
}

// ReadLedgerEntry snapshots a single canonical path's ReadLedger state for
// lock-free value copying across turns.
type ReadLedgerEntry struct {
	Path   string
	SHA256 [32]byte
	Ranges []LineRange
}

// ReadLedgerDecision reports the arrival-time duplicate-read decision for one
// text file read call.
type ReadLedgerDecision struct {
	Suppressed    bool
	ChangedOnDisk bool
	ShortSHA      string
}

type readLedgerEntry struct {
	sha256 [32]byte
	ranges []LineRange
}

type readRetryKey struct {
	path  string
	start int
	end   int
}

// FileTracker tracks files read or written during a session so tools like
// WriteTool can guard against blind overwrites of existing unread files, and
// ReadTool can suppress redundant unchanged text reads via its ReadLedger.
// Thread-safe for concurrent tool execution waves.
type FileTracker struct {
	mu           sync.RWMutex
	read         map[string]bool
	written      map[string]bool
	ledger       map[string]*readLedgerEntry
	retryAllowed map[readRetryKey]bool
}

// NewFileTracker returns an empty thread-safe session FileTracker.
func NewFileTracker() *FileTracker {
	return &FileTracker{
		read:    make(map[string]bool),
		written: make(map[string]bool),
	}
}

func mergeLineRanges(existing []LineRange, start, end int) []LineRange {
	if start <= 0 || end < start {
		return existing
	}
	all := make([]LineRange, len(existing)+1)
	copy(all, existing)
	all[len(existing)] = LineRange{Start: start, End: end}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		return all[i].End < all[j].End
	})
	merged := all[:0]
	for _, r := range all {
		if len(merged) == 0 || r.Start > merged[len(merged)-1].End+1 {
			merged = append(merged, r)
		} else if r.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = r.End
		}
	}
	out := make([]LineRange, len(merged))
	copy(out, merged)
	return out
}

func rangesCover(ranges []LineRange, start, end int) bool {
	if start <= 0 || end < start {
		return false
	}
	for _, r := range ranges {
		if r.Start <= start && r.End >= end {
			return true
		}
		if r.Start > start {
			return false
		}
	}
	return false
}

func shortSHA12(sum [32]byte) string {
	return hex.EncodeToString(sum[:6])
}

func (ft *FileTracker) deleteRetryForPathLocked(canonKey string) {
	if len(ft.retryAllowed) == 0 {
		return
	}
	for rk := range ft.retryAllowed {
		if rk.path == canonKey {
			delete(ft.retryAllowed, rk)
		}
	}
}

func (ft *FileTracker) invalidateReadLedgerLocked(canonKey string) {
	if ft.ledger != nil {
		delete(ft.ledger, canonKey)
	}
	ft.deleteRetryForPathLocked(canonKey)
}

// CheckAndRecordRead evaluates whether reading [startLine, endLine] (1-indexed
// inclusive) of absPath with content hash sum is already covered in the current
// epoch, implements the 1-shot retry escape hatch, detects out-of-band on-disk
// modifications, and updates the merged covered line intervals atomically.
func (ft *FileTracker) CheckAndRecordRead(absPath string, sum [32]byte, startLine, endLine int) ReadLedgerDecision {
	short := shortSHA12(sum)
	if ft == nil || startLine <= 0 || endLine < startLine {
		return ReadLedgerDecision{ShortSHA: short}
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return ReadLedgerDecision{ShortSHA: short}
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()

	if ft.read == nil {
		ft.read = make(map[string]bool)
	}
	ft.read[k] = true

	entry := ft.ledger[k]
	if entry != nil && entry.sha256 != sum {
		// File changed on disk outside edit/write: drop stale intervals and any
		// pending retry overrides, record fresh content, and signal the caller.
		ft.deleteRetryForPathLocked(k)
		ft.ledger[k] = &readLedgerEntry{
			sha256: sum,
			ranges: []LineRange{{Start: startLine, End: endLine}},
		}
		return ReadLedgerDecision{ChangedOnDisk: true, ShortSHA: short}
	}

	rk := readRetryKey{path: k, start: startLine, end: endLine}
	if entry != nil && rangesCover(entry.ranges, startLine, endLine) {
		if ft.retryAllowed[rk] {
			delete(ft.retryAllowed, rk)
			return ReadLedgerDecision{ShortSHA: short}
		}
		if ft.retryAllowed == nil {
			ft.retryAllowed = make(map[readRetryKey]bool)
		}
		ft.retryAllowed[rk] = true
		return ReadLedgerDecision{Suppressed: true, ShortSHA: short}
	}

	if ft.ledger == nil {
		ft.ledger = make(map[string]*readLedgerEntry)
	}
	if entry == nil {
		ft.ledger[k] = &readLedgerEntry{
			sha256: sum,
			ranges: []LineRange{{Start: startLine, End: endLine}},
		}
	} else {
		entry.ranges = mergeLineRanges(entry.ranges, startLine, endLine)
	}
	if ft.retryAllowed != nil {
		delete(ft.retryAllowed, rk)
	}
	return ReadLedgerDecision{ShortSHA: short}
}

// InvalidateReadLedgerPath clears ReadLedger covered ranges and retry overrides
// for absPath without disturbing unread-overwrite-guard tracking (read/written).
func (ft *FileTracker) InvalidateReadLedgerPath(absPath string) {
	if ft == nil {
		return
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return
	}
	ft.mu.Lock()
	ft.invalidateReadLedgerLocked(k)
	ft.mu.Unlock()
}

// ResetReadLedger clears all ReadLedger covered ranges and retry overrides
// (called on compaction commit or ViewLatch.PrunedBefore advance) while keeping
// unread-overwrite-guard tracking (read/written) intact.
func (ft *FileTracker) ResetReadLedger() {
	if ft == nil {
		return
	}
	ft.mu.Lock()
	ft.ledger = nil
	ft.retryAllowed = nil
	ft.mu.Unlock()
}

// SnapshotReadLedger returns a deep copy of all ReadLedger entries for
// lock-free cross-turn preservation.
func (ft *FileTracker) SnapshotReadLedger() []ReadLedgerEntry {
	if ft == nil {
		return nil
	}
	ft.mu.RLock()
	defer ft.mu.RUnlock()
	if len(ft.ledger) == 0 {
		return nil
	}
	out := make([]ReadLedgerEntry, 0, len(ft.ledger))
	for k, e := range ft.ledger {
		if e == nil || len(e.ranges) == 0 {
			continue
		}
		out = append(out, ReadLedgerEntry{
			Path:   k,
			SHA256: e.sha256,
			Ranges: append([]LineRange(nil), e.ranges...),
		})
	}
	return out
}

// SeedReadLedger restores ReadLedger entries previously captured by
// SnapshotReadLedger without disturbing unread-overwrite-guard tracking.
func (ft *FileTracker) SeedReadLedger(entries []ReadLedgerEntry) {
	if ft == nil || len(entries) == 0 {
		return
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.ledger == nil {
		ft.ledger = make(map[string]*readLedgerEntry, len(entries))
	}
	for _, e := range entries {
		k := fileTrackerKey(e.Path)
		if k == "" || len(e.Ranges) == 0 {
			continue
		}
		var merged []LineRange
		for _, r := range e.Ranges {
			merged = mergeLineRanges(merged, r.Start, r.End)
		}
		if len(merged) == 0 {
			continue
		}
		ft.ledger[k] = &readLedgerEntry{
			sha256: e.SHA256,
			ranges: merged,
		}
	}
}

func fileTrackerKey(absPath string) string {
	p := strings.TrimSpace(absPath)
	if p == "" {
		return ""
	}
	if canon, err := canonicalOrParent(p); err == nil && canon != "" {
		p = canon
	} else {
		p = filepath.Clean(normalizePlatformPath(p))
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// MarkRead records that absPath has been read in this session.
func (ft *FileTracker) MarkRead(absPath string) {
	if ft == nil {
		return
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return
	}
	ft.mu.Lock()
	if ft.read == nil {
		ft.read = make(map[string]bool)
	}
	ft.read[k] = true
	ft.mu.Unlock()
}

// MarkWritten records that absPath was written or edited in this session and
// invalidates its ReadLedger covered ranges without affecting overwrite tracking.
func (ft *FileTracker) MarkWritten(absPath string) {
	if ft == nil {
		return
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return
	}
	ft.mu.Lock()
	if ft.written == nil {
		ft.written = make(map[string]bool)
	}
	ft.written[k] = true
	ft.invalidateReadLedgerLocked(k)
	ft.mu.Unlock()
}

// WasRead reports whether absPath was read in this session.
func (ft *FileTracker) WasRead(absPath string) bool {
	if ft == nil {
		return false
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return false
	}
	ft.mu.RLock()
	ok := ft.read[k]
	ft.mu.RUnlock()
	return ok
}

// WasTouched reports whether absPath was read or written in this session.
func (ft *FileTracker) WasTouched(absPath string) bool {
	if ft == nil {
		return false
	}
	k := fileTrackerKey(absPath)
	if k == "" {
		return false
	}
	ft.mu.RLock()
	ok := ft.read[k] || ft.written[k]
	ft.mu.RUnlock()
	return ok
}

// Snapshot returns copies of the canonical read and written path keys tracked
// so far, suitable for handing back to a session actor without sharing locks.
func (ft *FileTracker) Snapshot() (read, written []string) {
	if ft == nil {
		return nil, nil
	}
	ft.mu.RLock()
	defer ft.mu.RUnlock()
	if len(ft.read) > 0 {
		read = make([]string, 0, len(ft.read))
		for k := range ft.read {
			read = append(read, k)
		}
	}
	if len(ft.written) > 0 {
		written = make([]string, 0, len(ft.written))
		for k := range ft.written {
			written = append(written, k)
		}
	}
	return read, written
}

// Seed restores previously tracked read and written path keys.
func (ft *FileTracker) Seed(read, written []string) {
	if ft == nil || (len(read) == 0 && len(written) == 0) {
		return
	}
	ft.mu.Lock()
	if ft.read == nil {
		ft.read = make(map[string]bool, len(read))
	}
	for _, p := range read {
		if k := fileTrackerKey(p); k != "" {
			ft.read[k] = true
		}
	}
	if ft.written == nil {
		ft.written = make(map[string]bool, len(written))
	}
	for _, p := range written {
		if k := fileTrackerKey(p); k != "" {
			ft.written[k] = true
		}
	}
	ft.mu.Unlock()
}

// canonicalTargetPath resolves p relative to cwd and returns a canonical clean
// path suitable for ToolTargetPaths per-path concurrency serialization.
func canonicalTargetPath(cwd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs := resolvePath(cwd, p)
	if canon, err := canonicalOrParent(abs); err == nil && canon != "" {
		return filepath.Clean(canon)
	}
	return filepath.Clean(abs)
}

// IsBrainPath reports whether abs lives under the per-session private
// workspace (brainDir). Scratch-space files are never user-facing
// changes, so tools skip change tracking for them. Empty brainDir never
// matches.
func IsBrainPath(brainDir, abs string) bool {
	if brainDir == "" || abs == "" {
		return false
	}
	target, err := canonicalOrParent(abs)
	if err != nil {
		return false
	}
	brain, err := canonicalOrParent(brainDir)
	if err != nil {
		return false
	}
	return isUnder(brain, target)
}

// IsAnyBrainPath reports whether abs lives under any non-empty directory in
// dirs (e.g. per-session brainDir or a shared Swarm scratch directory).
func IsAnyBrainPath(abs string, dirs ...string) bool {
	if abs == "" {
		return false
	}
	for _, d := range dirs {
		if d != "" && IsBrainPath(d, abs) {
			return true
		}
	}
	return false
}
