package tools

import (
	"path/filepath"
	"runtime"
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

// FileTracker tracks files read or written during a session so tools like
// WriteTool can guard against blind overwrites of existing unread files.
// Thread-safe for concurrent tool execution waves.
type FileTracker struct {
	mu      sync.RWMutex
	read    map[string]bool
	written map[string]bool
}

// NewFileTracker returns an empty thread-safe session FileTracker.
func NewFileTracker() *FileTracker {
	return &FileTracker{
		read:    make(map[string]bool),
		written: make(map[string]bool),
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

// MarkWritten records that absPath was written or edited in this session.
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
