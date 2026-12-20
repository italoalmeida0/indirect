package sessionstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
)

// VisitSessionRawMessages scans every turn in a v2 segmented session (both Warm
// and Cold seekable Zstd segments) in turn order without mutating any files,
// invoking fn for each raw message JSON object. Returns nil when the session
// has no turns.
func (s *Store) VisitSessionRawMessages(id string, fn func(turnSeq int, rawMsg json.RawMessage) error) error {
	if !ValidSessionID(id) {
		return ErrInvalidSessionID
	}
	if !s.HasV2Session(id) {
		return nil
	}
	mu := s.sessionLock(id)
	mu.RLock()
	defer mu.RUnlock()
	if s.IsPurged(id) {
		return nil
	}

	_, entries, _, err := s.loadStateFromDiskLocked(id)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	reader := newSegmentReader(s, id, s.sessionDir(id))
	defer reader.Close()

	for _, e := range entries {
		rawTurn, err := reader.readRawTurn(e)
		if err != nil {
			return fmt.Errorf("session %s turn %d: %w", id, e.TurnSeq, err)
		}
		if len(rawTurn) == 0 {
			continue
		}
		var rec diskTurnRecord
		if err := json.Unmarshal(rawTurn, &rec); err != nil {
			return fmt.Errorf("session %s turn %d: %w", id, e.TurnSeq, err)
		}
		for _, rm := range rec.Messages {
			if err := fn(e.TurnSeq, rm); err != nil {
				return err
			}
		}
	}
	return nil
}

// RewriteSessionRawTurns applies transform to every raw message in a v2
// segmented session (Warm and Cold segments). When transform makes no changes
// and no stale transitional segments or orphaned segment files remain from an
// interrupted rewrite, no files are written and (false, nil) is returned.
//
// When one or more segments change, each modified segment is rebuilt under a
// fresh SegmentID using atomic temp+fsync+rename (durable.Write) — preserving
// Warm/Cold .zst tiering, diffs, turn numbers, message spans, and token
// estimates — while NEVER modifying existing segment files in place (safe for
// hardlinked slot copies). Untouched segments remain untouched on disk.
func (s *Store) RewriteSessionRawTurns(id string, transform func(rawMsg json.RawMessage) (json.RawMessage, bool)) (bool, error) {
	if !ValidSessionID(id) {
		return false, ErrInvalidSessionID
	}
	if !s.HasV2Session(id) {
		return false, nil
	}
	mu := s.sessionLock(id)
	mu.Lock()
	defer mu.Unlock()
	defer s.invalidateSessionCache(id)

	if s.IsPurged(id) {
		return false, ErrSessionPurged
	}

	rawManifest, rawManifestErr := readManifestFile(s.manifestPath(id))
	hasRawManifest := rawManifestErr == nil

	m, entries, _, err := s.loadStateFromDiskLocked(id)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if len(entries) == 0 || len(m.Segments) == 0 {
		return false, nil
	}

	sessDir := s.sessionDir(id)

	// Detect dead/orphaned segments left behind by a crash between writing a
	// transitional manifest, switching turn.idx, and finalizing manifest.json.
	activeSegIDs := make(map[uint32]bool, len(m.Segments))
	for _, e := range entries {
		activeSegIDs[e.SegmentID] = true
	}
	for _, seg := range m.Segments {
		activeSegIDs[seg.ID] = true
	}
	deadManifestSeg := false
	deadIDSet := make(map[uint32]bool)
	var deadSegIDs []uint32
	addDeadID := func(segID uint32) {
		if segID == 0 || activeSegIDs[segID] || deadIDSet[segID] {
			return
		}
		deadIDSet[segID] = true
		deadSegIDs = append(deadSegIDs, segID)
	}
	if hasRawManifest {
		for _, seg := range rawManifest.Segments {
			if !activeSegIDs[seg.ID] {
				deadManifestSeg = true
				addDeadID(seg.ID)
			}
		}
	}
	if dirEntries, derr := os.ReadDir(sessDir); derr == nil {
		for _, de := range dirEntries {
			if de.IsDir() {
				continue
			}
			if segID, ok := parseSegmentFileID(de.Name()); ok && !activeSegIDs[segID] {
				addDeadID(segID)
			}
		}
	}

	type span struct{ lo, hi int }
	segSpans := make(map[uint32]span, len(m.Segments))
	for i := 0; i < len(entries); {
		segID := entries[i].SegmentID
		j := i + 1
		for j < len(entries) && entries[j].SegmentID == segID {
			j++
		}
		segSpans[segID] = span{lo: i, hi: j}
		i = j
	}

	type segmentWork struct {
		segIdx   int
		origSeg  SegmentMeta
		sp       span
		changed  bool
		turnRecs [][]byte
		diffRecs [][]byte
	}
	works := make([]segmentWork, 0, len(m.Segments))
	anyChanged := false

	reader := newSegmentReader(s, id, sessDir)
	for si, seg := range m.Segments {
		sp, ok := segSpans[seg.ID]
		if !ok || sp.lo >= sp.hi {
			continue
		}
		count := sp.hi - sp.lo
		turnRecs := make([][]byte, count)
		diffRecs := make([][]byte, count)
		segChanged := false

		for k := 0; k < count; k++ {
			e := entries[sp.lo+k]
			rt, rerr := reader.readRawTurn(e)
			if rerr != nil {
				reader.Close()
				return false, fmt.Errorf("session %s turn %d: %w", id, e.TurnSeq, rerr)
			}
			rd, derr := reader.readRawDiff(e)
			if derr != nil {
				reader.Close()
				return false, fmt.Errorf("session %s turn %d diff: %w", id, e.TurnSeq, derr)
			}
			if len(rd) > 0 {
				diffRecs[k] = bytes.Clone(rd)
			}

			rewritten, turnChanged, terr := rewriteRawTurnRecord(rt, transform)
			if terr != nil {
				reader.Close()
				return false, fmt.Errorf("session %s turn %d: %w", id, e.TurnSeq, terr)
			}
			if turnChanged {
				turnRecs[k] = rewritten
				segChanged = true
				anyChanged = true
			} else {
				turnRecs[k] = bytes.Clone(rt)
			}
		}

		works = append(works, segmentWork{
			segIdx:   si,
			origSeg:  seg,
			sp:       sp,
			changed:  segChanged,
			turnRecs: turnRecs,
			diffRecs: diffRecs,
		})
	}
	reader.Close()

	nextSegID := m.NextSegmentID
	if nextSegID == 0 {
		nextSegID = 1
	}
	for _, seg := range m.Segments {
		if seg.ID >= nextSegID {
			nextSegID = seg.ID + 1
		}
	}
	for _, deadID := range deadSegIDs {
		if deadID >= nextSegID {
			nextSegID = deadID + 1
		}
	}

	if !anyChanged {
		if !deadManifestSeg && len(deadSegIDs) == 0 {
			return false, nil
		}
		sessionID := m.SessionID
		if sessionID == "" {
			sessionID = id
		}
		finalManifest := Manifest{
			Version:       manifestFormatVersion,
			SessionID:     sessionID,
			NextSegmentID: nextSegID,
			Segments:      m.Segments,
			UpdatedAtUnix: m.UpdatedAtUnix,
		}
		if err := writeManifestFile(s.manifestPath(id), finalManifest); err != nil {
			return false, err
		}
		for _, deadID := range deadSegIDs {
			removeSegmentFiles(sessDir, deadID)
		}
		syncDirBestEffort(sessDir)
		return false, nil
	}

	newEntries := append([]TurnEntry(nil), entries...)
	finalSegments := make([]SegmentMeta, 0, len(m.Segments))
	transitionalSegments := make([]SegmentMeta, 0, len(m.Segments)*2)
	var createdSegIDs []uint32
	var supersededSegIDs []uint32

	cleanupCreated := func() {
		for _, cid := range createdSegIDs {
			removeSegmentFiles(sessDir, cid)
		}
	}

	for _, w := range works {
		if !w.changed {
			finalSegments = append(finalSegments, w.origSeg)
			transitionalSegments = append(transitionalSegments, w.origSeg)
			continue
		}

		newSegID := nextSegID
		nextSegID++
		createdSegIDs = append(createdSegIDs, newSegID)
		supersededSegIDs = append(supersededSegIDs, w.origSeg.ID)

		var newSegMeta SegmentMeta
		var segEntries []TurnEntry
		var werr error
		if w.origSeg.Tier == TierCold {
			newSegMeta, segEntries, werr = writeColdRawSegment(sessDir, newSegID, s.coldFrameBytes, w.origSeg, entries[w.sp.lo:w.sp.hi], w.turnRecs, w.diffRecs)
		} else {
			newSegMeta, segEntries, werr = writeWarmRawSegment(sessDir, newSegID, w.origSeg, entries[w.sp.lo:w.sp.hi], w.turnRecs, w.diffRecs)
		}
		if werr != nil {
			cleanupCreated()
			return false, werr
		}
		copy(newEntries[w.sp.lo:w.sp.hi], segEntries)
		finalSegments = append(finalSegments, newSegMeta)
		transitionalSegments = append(transitionalSegments, w.origSeg, newSegMeta)
	}

	// Transitional manifest holds both old and new segments so a crash before
	// turn.idx publishes still reads the untouched old segments, and a crash
	// right after turn.idx publishes reads the new segments cleanly.
	transitionalManifest := Manifest{
		Version:       manifestFormatVersion,
		SessionID:     m.SessionID,
		NextSegmentID: nextSegID,
		Segments:      transitionalSegments,
		UpdatedAtUnix: m.UpdatedAtUnix,
	}
	if err := writeManifestFile(s.manifestPath(id), transitionalManifest); err != nil {
		cleanupCreated()
		return false, err
	}

	// Atomic commit point: turn.idx switches to the new segments.
	if err := writeTurnIndexFile(s.turnIndexPath(id), newEntries); err != nil {
		return false, err
	}

	// Publish final manifest referencing only the active segments.
	finalManifest := Manifest{
		Version:       manifestFormatVersion,
		SessionID:     m.SessionID,
		NextSegmentID: nextSegID,
		Segments:      finalSegments,
		UpdatedAtUnix: m.UpdatedAtUnix,
	}
	if err := writeManifestFile(s.manifestPath(id), finalManifest); err != nil {
		return false, err
	}

	// Unlink superseded and any previously orphaned segment files (safe for
	// hardlinks: only removes this slot's link).
	for _, oldID := range supersededSegIDs {
		removeSegmentFiles(sessDir, oldID)
	}
	for _, deadID := range deadSegIDs {
		removeSegmentFiles(sessDir, deadID)
	}
	syncDirBestEffort(sessDir)
	return true, nil
}

func parseSegmentFileID(name string) (uint32, bool) {
	if !strings.HasPrefix(name, "seg-") {
		return 0, false
	}
	rest := name[len("seg-"):]
	var numStr string
	for _, suf := range []string{".turns.zst", ".diffs.zst", ".turns", ".diffs", ".fidx"} {
		if strings.HasSuffix(rest, suf) {
			numStr = rest[:len(rest)-len(suf)]
			break
		}
	}
	if numStr == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(numStr, 10, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint32(v), true
}

func rewriteRawTurnRecord(rawTurn []byte, transform func(json.RawMessage) (json.RawMessage, bool)) ([]byte, bool, error) {
	if len(rawTurn) == 0 {
		return nil, false, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawTurn, &obj); err != nil {
		return nil, false, err
	}
	msgsRaw, ok := obj["messages"]
	if !ok || len(msgsRaw) == 0 {
		return nil, false, nil
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(msgsRaw, &msgs); err != nil {
		return nil, false, err
	}
	changed := false
	for i, rm := range msgs {
		if nm, did := transform(rm); did {
			msgs[i] = nm
			changed = true
		}
	}
	if !changed {
		return nil, false, nil
	}
	encodedMsgs, err := json.Marshal(msgs)
	if err != nil {
		return nil, false, err
	}
	obj["messages"] = encodedMsgs
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func writeWarmRawSegment(sessDir string, segID uint32, orig SegmentMeta, origEntries []TurnEntry, turnRecs, diffRecs [][]byte) (SegmentMeta, []TurnEntry, error) {
	var turnsBuf []byte
	var diffsBuf []byte
	entries := make([]TurnEntry, len(origEntries))

	for k, oe := range origEntries {
		tOff := uint64(len(turnsBuf))
		turnsBuf = append(turnsBuf, turnRecs[k]...)
		turnsBuf = append(turnsBuf, '\n')
		tLen := uint32(len(turnRecs[k]) + 1)

		var dOff uint64
		var dLen uint32
		if len(diffRecs[k]) > 0 {
			dOff = uint64(len(diffsBuf))
			diffsBuf = append(diffsBuf, diffRecs[k]...)
			diffsBuf = append(diffsBuf, '\n')
			dLen = uint32(len(diffRecs[k]) + 1)
		}

		entries[k] = TurnEntry{
			TurnSeq:       oe.TurnSeq,
			SegmentID:     segID,
			Tier:          TierWarm,
			Offset:        tOff,
			Length:        tLen,
			DiffOffset:    dOff,
			DiffLength:    dLen,
			FirstMsgIdx:   oe.FirstMsgIdx,
			LastMsgIdx:    oe.LastMsgIdx,
			TokenEst:      oe.TokenEst,
			CreatedAtUnix: oe.CreatedAtUnix,
		}
	}

	turnsPath := filepath.Join(sessDir, warmTurnsFilename(segID))
	if err := durable.Write(turnsPath, turnsBuf); err != nil {
		return SegmentMeta{}, nil, err
	}
	if len(diffsBuf) > 0 {
		diffsPath := filepath.Join(sessDir, warmDiffsFilename(segID))
		if err := durable.Write(diffsPath, diffsBuf); err != nil {
			_ = os.Remove(turnsPath)
			return SegmentMeta{}, nil, err
		}
	}

	meta := orig
	meta.BlobRefs = slices.Clone(orig.BlobRefs)
	meta.ID = segID
	meta.Tier = TierWarm
	meta.TurnsBytes = uint64(len(turnsBuf))
	meta.DiffsBytes = uint64(len(diffsBuf))
	meta.UncompBytes = uint64(len(turnsBuf) + len(diffsBuf))
	return meta, entries, nil
}

func writeColdRawSegment(sessDir string, segID uint32, coldFrameBytes int, orig SegmentMeta, origEntries []TurnEntry, turnRecs, diffRecs [][]byte) (SegmentMeta, []TurnEntry, error) {
	compTurns, turnFrames, turnCoords, err := buildSeekableFrames(turnRecs, coldFrameBytes)
	if err != nil {
		return SegmentMeta{}, nil, err
	}
	compDiffs, diffFrames, diffCoords, err := buildSeekableFrames(diffRecs, coldFrameBytes)
	if err != nil {
		return SegmentMeta{}, nil, err
	}

	turnsZstPath := filepath.Join(sessDir, coldTurnsFilename(segID))
	diffsZstPath := filepath.Join(sessDir, coldDiffsFilename(segID))
	fidxPath := filepath.Join(sessDir, coldFrameIndexFilename(segID))

	if err := durable.Write(turnsZstPath, compTurns); err != nil {
		return SegmentMeta{}, nil, err
	}
	if len(compDiffs) > 0 {
		if err := durable.Write(diffsZstPath, compDiffs); err != nil {
			_ = os.Remove(turnsZstPath)
			return SegmentMeta{}, nil, err
		}
	}
	if err := writeFrameIndexFile(fidxPath, turnFrames, diffFrames); err != nil {
		_ = os.Remove(turnsZstPath)
		_ = os.Remove(diffsZstPath)
		return SegmentMeta{}, nil, err
	}

	var uncompBytes uint64
	entries := make([]TurnEntry, len(origEntries))
	for k, oe := range origEntries {
		if len(turnRecs[k]) > 0 {
			uncompBytes += uint64(len(turnRecs[k]) + 1)
		}
		if len(diffRecs[k]) > 0 {
			uncompBytes += uint64(len(diffRecs[k]) + 1)
		}
		tc := turnCoords[k]
		dc := diffCoords[k]
		entries[k] = TurnEntry{
			TurnSeq:          oe.TurnSeq,
			SegmentID:        segID,
			Tier:             TierCold,
			FrameIdx:         tc.FrameIdx,
			IntraFrameOffset: tc.IntraFrameOffset,
			ByteLen:          tc.ByteLen,
			DiffFrameIdx:     dc.FrameIdx,
			DiffIntraOffset:  dc.IntraFrameOffset,
			DiffByteLen:      dc.ByteLen,
			FirstMsgIdx:      oe.FirstMsgIdx,
			LastMsgIdx:       oe.LastMsgIdx,
			TokenEst:         oe.TokenEst,
			CreatedAtUnix:    oe.CreatedAtUnix,
		}
	}

	meta := orig
	meta.BlobRefs = slices.Clone(orig.BlobRefs)
	meta.ID = segID
	meta.Tier = TierCold
	meta.Sealed = true
	meta.TurnsBytes = uint64(len(compTurns))
	meta.DiffsBytes = uint64(len(compDiffs))
	meta.UncompBytes = uncompBytes
	return meta, entries, nil
}
