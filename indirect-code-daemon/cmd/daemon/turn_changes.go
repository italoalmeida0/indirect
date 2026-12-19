package main

import (
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/filetrack"
)

// Turn file-change tracking: snapshot-based, no git. One TurnTracker per
// turn (the "incoming changes" area); at end of turn the snapshots are
// compared with the disk state to build the persistent balloon ("changed").

// turnFileChanges is stored on ActiveSession while a turn runs.
type turnFileChanges struct {
	tracker   *filetrack.TurnTracker
	turnIndex int
	cwd       string
	// scratchDirs holds per-session private workspace (brainDir) and any
	// shared Swarm scratch directory: scratch-space files are never
	// user-facing changes, so preview/finish filter them out.
	// This is defense-in-depth on top of the tools skipping scratch paths
	// at tracking time.
	scratchDirs []string
	// redact optionally scrubs active secret values from emitted/persisted
	// unified file diffs so writing a substituted secret to disk never leaks
	// raw secret bytes over WS or into SessionRecord.FileBalloons.
	redact func(string) string
}

func compactScratchDirs(brainDir string, extra ...string) []string {
	out := make([]string, 0, 1+len(extra))
	if brainDir != "" {
		out = append(out, brainDir)
	}
	for _, d := range extra {
		if d != "" {
			out = append(out, d)
		}
	}
	return out
}

func (tfc *turnFileChanges) addScratchDir(dir string) {
	if tfc == nil || dir == "" {
		return
	}
	for _, existing := range tfc.scratchDirs {
		if existing == dir {
			return
		}
	}
	tfc.scratchDirs = append(tfc.scratchDirs, dir)
}

// beginTurnTracking creates the per-turn incoming-changes area.
// v2: no session binding — the worker owns the tfc for the turn.
func beginTurnTracking(cwd string, turnIndex int, brainDir string, extraScratchDirs ...string) *turnFileChanges {
	return &turnFileChanges{
		tracker:     filetrack.NewTurnTracker(),
		turnIndex:   turnIndex,
		cwd:         cwd,
		scratchDirs: compactScratchDirs(brainDir, extraScratchDirs...),
	}
}

// dropBrainTracked removes tracked paths living under the per-session
// private workspace or any shared Swarm scratch directory. Tools already
// skip scratch paths at tracking time; this is defense-in-depth for
// snapshots taken before the skip existed (or restored from disk).
func dropBrainTracked(in []filetrack.TrackedFile, brainDir string, extraScratchDirs ...string) []filetrack.TrackedFile {
	dirs := compactScratchDirs(brainDir, extraScratchDirs...)
	if len(dirs) == 0 || len(in) == 0 {
		return in
	}
	out := in[:0]
	for _, tf := range in {
		if tools.IsAnyBrainPath(tf.Path, dirs...) {
			continue
		}
		out = append(out, tf)
	}
	// Zero the tail so retained backing-array elements don't pin content.
	for i := len(out); i < len(in); i++ {
		in[i] = filetrack.TrackedFile{}
	}
	return out
}

// stripBrainBalloonFiles drops balloon files living under the per-session
// private workspace or any shared Swarm scratch directory and removes
// balloons left empty. Old sessions may persist brain files from before
// tools skipped them; scratch areas are never user-facing file changes.
func stripBrainBalloonFiles(in []filetrack.TurnChanges, brainDir string, extraScratchDirs ...string) []filetrack.TurnChanges {
	dirs := compactScratchDirs(brainDir, extraScratchDirs...)
	if len(dirs) == 0 || len(in) == 0 {
		return in
	}
	out := make([]filetrack.TurnChanges, 0, len(in))
	for _, b := range in {
		kept := make([]filetrack.ChangedFile, 0, len(b.Files))
		for _, f := range b.Files {
			if tools.IsAnyBrainPath(f.Path, dirs...) {
				continue
			}
			kept = append(kept, f)
		}
		if len(kept) == 0 {
			continue
		}
		b.Files = kept
		out = append(out, b)
	}
	return out
}

// previewIncoming builds the live "changed" preview from the current
// incoming snapshot (used while the turn runs).
func previewIncoming(tfc *turnFileChanges) []filetrack.ChangedFile {
	if tfc == nil {
		return nil
	}
	files := filetrack.PreviewChanged(dropBrainTracked(tfc.tracker.Snapshot(), "", tfc.scratchDirs...), tfc.cwd)
	return redactChangedFiles(files, tfc.redact)
}

// finishTurnTracking builds the final changed list and resets incoming.
// v2: the caller (turn worker) appends the balloon to the record via the
// actor mailbox; this helper only computes it. messageIndex is supplied by
// the caller (len(rec.Messages) at finish time).
func finishTurnTracking(tfc *turnFileChanges, messageIndex int) *filetrack.TurnChanges {
	if tfc == nil {
		return nil
	}
	files := filetrack.BuildChanged(dropBrainTracked(tfc.tracker.Snapshot(), "", tfc.scratchDirs...), tfc.cwd)
	files = redactChangedFiles(files, tfc.redact)
	tfc.tracker.Reset()
	if len(files) == 0 {
		return nil
	}
	return &filetrack.TurnChanges{
		TurnIndex:    tfc.turnIndex,
		At:           time.Now().UnixMilli(),
		Files:        files,
		MessageIndex: messageIndex,
	}
}

// broadcastLiveChanges emits the live view while the turn runs: the same
// turn_file_changes event with live=true, computed from the incoming
// snapshot. Incoming is a daemon-internal detail; the frontend never sees
// it — it only reads the changes field either way.
func broadcastLiveChanges(emit func(any), hostID, sessionID string, tfc *turnFileChanges) {
	if tfc == nil || tfc.tracker.Count() == 0 || emit == nil {
		return
	}
	emit(map[string]any{
		"type":      "turn_file_changes",
		"hostId":    hostID,
		"sessionId": sessionID,
		"live":      true,
		"balloon": map[string]any{
			"turnIndex": tfc.turnIndex,
			"files":     previewIncoming(tfc),
		},
	})
}

// dropBalloonsAbove keeps balloons anchored at/below keep (message index).
func dropBalloonsAbove(in []filetrack.TurnChanges, keep int) []filetrack.TurnChanges {
	if len(in) == 0 {
		return in
	}
	out := make([]filetrack.TurnChanges, 0, len(in))
	for _, b := range in {
		if b.MessageIndex > keep {
			continue
		}
		out = append(out, b)
	}
	return out
}

// Disk uses historical snake_case keys; all foreground surfaces use camelCase.
// "at" is disk-only (ordering/forensics); the wire omits it — no surface reads it.
func fileBalloonPayload(b filetrack.TurnChanges) map[string]any {
	return map[string]any{"turnIndex": b.TurnIndex, "files": b.Files, "messageIndex": b.MessageIndex}
}

// lastBalloon returns the finished turn's balloon (the one finishTurn just
// appended), or nil when the turn touched no files.
func lastBalloon(rec *SessionRecord) *filetrack.TurnChanges {
	if rec == nil || len(rec.FileBalloons) == 0 {
		return nil
	}
	b := &rec.FileBalloons[len(rec.FileBalloons)-1]
	if b.TurnIndex != rec.TurnSeq {
		// The last persisted balloon belongs to an earlier turn; a turn that
		// touched no files must not re-emit it as its own.
		return nil
	}
	return b
}

func fileBalloonPayloads(balloons []filetrack.TurnChanges) []map[string]any {
	out := make([]map[string]any, 0, len(balloons))
	for _, b := range balloons {
		out = append(out, fileBalloonPayload(b))
	}
	return out
}
