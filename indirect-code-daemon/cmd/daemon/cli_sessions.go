package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
)

const repairDanglingToolMessage = "TOOL_OUTCOME_UNKNOWN — session repaired; verify external state before retrying"

type walScanSummary struct {
	exists           bool
	lines            int
	corruptLines     int
	tornTail         bool
	interiorCorrupt  []int
	validLines       [][]byte
	prefixValidLines [][]byte
	headerValid      bool
}

func formatLineNumbers(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

func scanWALBytes(data []byte) walScanSummary {
	var out walScanSummary
	out.exists = true
	if len(bytes.TrimSpace(data)) == 0 {
		return out
	}

	rawLines := bytes.Split(data, []byte{'\n'})
	lastNonEmpty := -1
	for i := len(rawLines) - 1; i >= 0; i-- {
		if len(bytes.TrimSpace(rawLines[i])) > 0 {
			lastNonEmpty = i
			break
		}
	}
	if lastNonEmpty < 0 {
		return out
	}

	firstNonEmpty := -1
	sawCorrupt := false
	for i, raw := range rawLines {
		trimmed := bytes.TrimRight(raw, "\r")
		if len(bytes.TrimSpace(trimmed)) == 0 {
			continue
		}
		if firstNonEmpty < 0 {
			firstNonEmpty = i
		}
		out.lines++

		valid := true
		var ev walEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			valid = false
		} else if i == firstNonEmpty {
			if ev.Type != walTypeHeader || ev.Header == nil {
				valid = false
			} else {
				out.headerValid = true
			}
		} else {
			if ev.Type == "" {
				valid = false
			} else if ev.Type == walTypeMsg {
				if len(ev.Msg) == 0 {
					valid = false
				} else if _, herr := core.HydrateMessageObject(ev.Msg); herr != nil {
					valid = false
				}
			}
		}

		if !valid {
			sawCorrupt = true
			out.corruptLines++
			if i == lastNonEmpty {
				out.tornTail = true
			} else {
				out.interiorCorrupt = append(out.interiorCorrupt, i+1)
			}
			continue
		}
		cp := make([]byte, len(trimmed))
		copy(cp, trimmed)
		out.validLines = append(out.validLines, cp)
		if !sawCorrupt {
			out.prefixValidLines = append(out.prefixValidLines, cp)
		}
	}
	return out
}

type danglingToolInfo struct {
	ID        string
	Name      string
	Outcome   string // "started" | "unknown"
	MsgIdx    int    // index of originating assistant message in rec.Messages
	TurnIndex int    // TurnIndex of originating assistant message
}

func compactionScanStartIdx(rec *SessionRecord) int {
	if rec == nil || rec.Compaction == nil {
		return 0
	}
	covEnd := rec.Compaction.CoverageEnd()
	if covEnd <= 0 {
		return 0
	}
	startIdx := covEnd - rec.HotBaseMsgIdx
	if startIdx < 0 {
		return 0
	}
	if startIdx > len(rec.Messages) {
		return len(rec.Messages)
	}
	return startIdx
}

func findDanglingToolCalls(rec *SessionRecord, liveRunners []*runner.State) []danglingToolInfo {
	if rec == nil || len(rec.Messages) == 0 {
		return nil
	}
	startIdx := compactionScanStartIdx(rec)
	if startIdx >= len(rec.Messages) {
		return nil
	}
	resultIDs := make(map[string]bool)
	for _, m := range rec.Messages[startIdx:] {
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.CallID != "" {
				resultIDs[tr.CallID] = true
			}
		}
	}
	hasLiveRunner := len(liveRunners) > 0
	hasRunningBg := false
	for _, bt := range rec.BgTasks {
		if bt.Status == "running" {
			hasRunningBg = true
			break
		}
	}

	var out []danglingToolInfo
	seen := make(map[string]bool)
	for i := startIdx; i < len(rec.Messages); i++ {
		m := rec.Messages[i]
		if m.Role != provider.RoleAssistant {
			continue
		}
		for _, c := range m.Content {
			tc, ok := c.(provider.ToolCallBlock)
			if !ok || tc.Server || tc.ID == "" || resultIDs[tc.ID] || seen[tc.ID] {
				continue
			}
			seen[tc.ID] = true
			outcome := "unknown"
			if (tc.Name == "bash" || tc.Name == "run_code") && (hasLiveRunner || hasRunningBg) {
				outcome = "started"
			}
			out = append(out, danglingToolInfo{
				ID:        tc.ID,
				Name:      tc.Name,
				Outcome:   outcome,
				MsgIdx:    i,
				TurnIndex: m.TurnIndex,
			})
		}
	}
	return out
}

// loadSessionBestEffort loads a session record read-only plus the valid WAL
// prefix (stopping before any corrupt line) for forensic inspection and repair.
func loadSessionBestEffort(st *diskStore, sessionID string) (*SessionRecord, *walScanSummary, error) {
	rec, err := st.loadSessionReadOnly(sessionID)
	if err != nil {
		return nil, nil, err
	}
	walPath := st.walPath(sessionID)
	if walPath == "" {
		return rec, nil, nil
	}
	data, rerr := os.ReadFile(walPath)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return rec, nil, nil
		}
		return rec, nil, rerr
	}
	scan := scanWALBytes(data)
	if len(scan.prefixValidLines) > 0 && scan.headerValid {
		cleanBytes := append(bytes.Join(scan.prefixValidLines, []byte("\n")), '\n')
		if fused, _, werr := replayWAL(rec, cleanBytes); werr == nil && fused != nil {
			rec = fused
		}
	}
	return rec, &scan, nil
}

// inspectSessionOnDisk inspects a single session's on-disk meta, WAL, messages,
// dangling tool calls, stuck status, and orphan runner states.
func inspectSessionOnDisk(rootDir, dataDir, sessionID string, activeInDaemon bool) sessionInspectReport {
	rep := sessionInspectReport{
		SessionID:      sessionID,
		ActiveInDaemon: activeInDaemon,
	}
	if !validSessionID(sessionID) {
		rep.MetaError = "invalid session id"
		rep.Issues = []string{"invalid session id"}
		return rep
	}

	st := newDiskStore(dataDir)
	v2Dir := filepath.Join(st.sessionsDir(), sessionID)
	v2MetaPath := filepath.Join(v2Dir, "meta.json")
	legacyPath := st.sessionFile(sessionID)
	walPath := st.walPath(sessionID)

	_, v2DirErr := os.Stat(v2Dir)
	_, v2MetaErr := os.Stat(v2MetaPath)
	_, legacyErr := os.Stat(legacyPath)
	_, walErr := os.Stat(walPath)

	hasV2 := v2DirErr == nil && (v2MetaErr == nil || st.v2.HasV2Session(sessionID))
	hasLegacy := legacyErr == nil
	hasWAL := walErr == nil

	rep.Exists = hasV2 || hasLegacy || hasWAL
	if !rep.Exists {
		rep.Issues = []string{"session not found on disk"}
		return rep
	}

	// 1. Inspect metadata.
	var meta metaLine
	var metaErr error
	switch {
	case hasV2:
		raw, rerr := os.ReadFile(v2MetaPath)
		if rerr != nil {
			metaErr = rerr
		} else if jerr := json.Unmarshal(raw, &meta); jerr != nil {
			metaErr = fmt.Errorf("corrupt meta.json: %w", jerr)
		} else if meta.ID == "" || meta.ID != sessionID {
			metaErr = fmt.Errorf("meta.json session id mismatch (got %q, expected %q)", meta.ID, sessionID)
		}
	case hasLegacy:
		meta, metaErr = st.readMetaTail(sessionID)
		if metaErr == nil && (meta.ID == "" || meta.ID != sessionID) {
			metaErr = fmt.Errorf("legacy meta session id mismatch (got %q, expected %q)", meta.ID, sessionID)
		}
	default:
		metaErr = fmt.Errorf("WAL exists without base session metadata")
	}

	if metaErr != nil {
		rep.MetaValid = false
		rep.MetaError = metaErr.Error()
		rep.Issues = append(rep.Issues, "corrupt metadata: "+metaErr.Error())
	} else {
		rep.MetaValid = true
		rep.Title = meta.Title
		rep.CWD = meta.CWD
		rep.Mode = meta.Options.Mode
		rep.SessionKind = meta.SessionKind
		rep.Status = meta.Status
	}

	// Check legacy JSONL torn tail if legacy file exists.
	if hasLegacy {
		ok, torn := verifyJSONLSession(legacyPath)
		if !ok && rep.MetaValid {
			rep.MetaValid = false
			rep.MetaError = "legacy session jsonl missing valid meta line"
			rep.Issues = append(rep.Issues, rep.MetaError)
		} else if torn {
			rep.Issues = append(rep.Issues, "legacy session jsonl has a torn trailing line")
		}
	}

	// 2. Scan WAL line-by-line.
	var walScan *walScanSummary
	if hasWAL {
		rep.WALExists = true
		data, rerr := os.ReadFile(walPath)
		if rerr != nil {
			rep.Issues = append(rep.Issues, "failed to read WAL: "+rerr.Error())
		} else {
			s := scanWALBytes(data)
			walScan = &s
			rep.WALLines = s.lines
			rep.WALCorruptLines = s.corruptLines
			rep.WALTornTail = s.tornTail
			if s.tornTail {
				rep.Issues = append(rep.Issues, "WAL has a torn or unparseable trailing line")
			}
			if len(s.interiorCorrupt) > 0 {
				rep.Issues = append(rep.Issues, fmt.Sprintf("WAL has %d corrupt interior line(s) at line(s) %s (refuses automatic skipping)", len(s.interiorCorrupt), formatLineNumbers(s.interiorCorrupt)))
			}
			if s.lines > 0 && !s.headerValid {
				rep.Issues = append(rep.Issues, "WAL is missing a valid header on line 1")
			}
		}
	}

	// 3. Scan runners referencing this session.
	var liveRunners []*runner.State
	if rootDir != "" {
		states, _ := runner.ScanStates(rootDir)
		for _, rSt := range states {
			if rSt.SessionID != sessionID {
				continue
			}
			if rSt.Terminal() {
				continue
			}
			if isRunnerStateAlive(rSt) {
				liveRunners = append(liveRunners, rSt)
			} else {
				rep.OrphanRunnerStates = append(rep.OrphanRunnerStates, fmt.Sprintf("%s (pid %d dead, status %s)", rSt.JobID, rSt.PID, rSt.Status))
			}
		}
		sort.Strings(rep.OrphanRunnerStates)
		if len(rep.OrphanRunnerStates) > 0 {
			rep.Issues = append(rep.Issues, fmt.Sprintf("%d orphan dead runner state(s) reference this session", len(rep.OrphanRunnerStates)))
		}
	}

	// 4. Inspect messages and dangling tool calls.
	if rep.MetaValid {
		rec, _, lerr := loadSessionBestEffort(st, sessionID)
		if lerr != nil {
			rep.Issues = append(rep.Issues, "failed to load session transcript: "+lerr.Error())
		} else if rec != nil {
			rep.MessageCount = len(rec.Messages)
			if rec.Status != "" {
				rep.Status = rec.Status
			}
			dangling := findDanglingToolCalls(rec, liveRunners)
			for _, d := range dangling {
				rep.DanglingToolCalls = append(rep.DanglingToolCalls, fmt.Sprintf("%s (%s; outcome=%s)", d.ID, d.Name, d.Outcome))
			}
			if len(dangling) > 0 {
				rep.Issues = append(rep.Issues, fmt.Sprintf("%d dangling tool call(s) without matching tool_result", len(dangling)))
			}
		}
	}

	// 5. Stuck running status check (taking WAL header status into account).
	if rep.Status == "running" && !activeInDaemon {
		rep.Issues = append(rep.Issues, "session status is stuck in 'running' while inactive in daemon")
	} else if walScan != nil && walScan.headerValid && !activeInDaemon && rep.Status != "running" {
		rep.Issues = append(rep.Issues, "uncommitted WAL file remains on disk while session is inactive")
	}

	if len(rep.Issues) > 0 {
		switch {
		case activeInDaemon:
			rep.NextStep = "Session is currently active in the daemon; stop or cancel the running turn before repairing."
		case walScan != nil && len(walScan.interiorCorrupt) > 0:
			rep.NextStep = fmt.Sprintf("WAL has corrupt interior line(s) (%s); back up first with 'indirect-code sessions backup %s' and inspect %s.wal.jsonl manually (automatic repair refuses silent interior drops).", formatLineNumbers(walScan.interiorCorrupt), sessionID, sessionID)
		default:
			rep.NextStep = fmt.Sprintf("Run 'indirect-code sessions repair %s --dry-run' to preview safe repairs.", sessionID)
		}
	}
	return rep
}

// backupSessionOnDisk copies all on-disk files for sessionID (v2 dir, legacy
// jsonl, WAL, turn sidecars) into <dataDir>/backups/session-<id>-<YYYYMMDD-HHMMSS>/.
func backupSessionOnDisk(dataDir, sessionID string) (string, error) {
	if !validSessionID(sessionID) {
		return "", fmt.Errorf("invalid session id %q", sessionID)
	}
	st := newDiskStore(dataDir)
	sessDir := st.sessionsDir()

	candidates := []struct {
		src   string
		rel   string
		isDir bool
	}{
		{filepath.Join(sessDir, sessionID), sessionID, true},
		{filepath.Join(sessDir, sessionID+".jsonl"), sessionID + ".jsonl", false},
		{filepath.Join(sessDir, sessionID+".wal.jsonl"), sessionID + ".wal.jsonl", false},
		{filepath.Join(sessDir, sessionID+".turn.json"), sessionID + ".turn.json", false},
	}

	foundAny := false
	for _, c := range candidates {
		if fi, err := os.Stat(c.src); err == nil && fi.IsDir() == c.isDir {
			foundAny = true
			break
		}
	}
	if !foundAny {
		return "", fmt.Errorf("session %q not found on disk", sessionID)
	}

	backupsRoot := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(backupsRoot, 0o700); err != nil {
		return "", fmt.Errorf("create backups directory: %w", err)
	}

	ts := time.Now().UTC().Format("20060102-150405")
	baseName := fmt.Sprintf("session-%s-%s", sessionID, ts)
	backupDir := filepath.Join(backupsRoot, baseName)
	for suffix := 1; ; suffix++ {
		if _, err := os.Stat(backupDir); os.IsNotExist(err) {
			break
		}
		backupDir = filepath.Join(backupsRoot, fmt.Sprintf("%s-%d", baseName, suffix))
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create session backup directory: %w", err)
	}

	for _, c := range candidates {
		fi, err := os.Stat(c.src)
		if err != nil {
			continue
		}
		dst := filepath.Join(backupDir, c.rel)
		if fi.IsDir() {
			if err := copyDirRecursive(c.src, dst); err != nil {
				return "", fmt.Errorf("backup %s: %w", c.rel, err)
			}
		} else {
			if err := copySingleFile(c.src, dst, 0o600); err != nil {
				return "", fmt.Errorf("backup %s: %w", c.rel, err)
			}
		}
	}
	return backupDir, nil
}

func copySingleFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyDirRecursive(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(srcDir, path)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil // never follow symlinks during backups
		}
		return copySingleFile(path, target, 0o600)
	})
}

// repairSessionOnDisk performs non-destructive repair of a session on disk,
// refusing active turns, honoring DryRun, and backing up before every write.
func repairSessionOnDisk(rootDir, dataDir, sessionID string, activeInDaemon bool, req sessionRepairRequest) sessionRepairResult {
	res := sessionRepairResult{
		SessionID: sessionID,
		DryRun:    req.DryRun,
	}
	if !validSessionID(sessionID) {
		res.OK = false
		res.Code = "invalid_id"
		res.Error = fmt.Sprintf("invalid session id %q", sessionID)
		return res
	}
	if activeInDaemon {
		res.OK = false
		res.Code = "session_active"
		res.Error = fmt.Sprintf("session %q is currently active in the daemon", sessionID)
		res.NextStep = "Stop or cancel the active turn first, then retry repair."
		return res
	}

	rep := inspectSessionOnDisk(rootDir, dataDir, sessionID, false)
	if !rep.Exists {
		res.OK = false
		res.Code = "session_not_found"
		res.Error = fmt.Sprintf("session %q not found", sessionID)
		return res
	}

	// Default safe repair bundle when caller did not select specific flags.
	dropCorruptTail := req.DropCorruptTail
	closeDangling := req.CloseDanglingTools
	resetStatus := req.ResetStatus
	if !dropCorruptTail && !closeDangling && !resetStatus {
		dropCorruptTail = true
		closeDangling = true
		resetStatus = true
	}

	st := newDiskStore(dataDir)
	walPath := st.walPath(sessionID)
	legacyPath := st.sessionFile(sessionID)

	var (
		actions         []string
		needWALRewrite  bool
		needWALRemove   bool
		cleanedWALBytes []byte
		needLegacyTrim  bool
		danglingTools   []danglingToolInfo
		needStatusReset bool
		rec             *SessionRecord
	)

	// 1. Inspect WAL damage. NEVER silently skip corrupt interior WAL lines.
	if rep.WALExists {
		raw, err := os.ReadFile(walPath)
		if err != nil {
			res.OK = false
			res.Code = "wal_read_failed"
			res.Error = fmt.Sprintf("cannot read WAL %s.wal.jsonl: %v", sessionID, err)
			return res
		}
		scan := scanWALBytes(raw)
		if len(scan.interiorCorrupt) > 0 {
			res.OK = false
			res.Code = "wal_interior_corrupt"
			res.Error = fmt.Sprintf("WAL %s.wal.jsonl has %d corrupt interior line(s) at line(s) %s; refusing to silently drop interior WAL events", sessionID, len(scan.interiorCorrupt), formatLineNumbers(scan.interiorCorrupt))
			res.NextStep = fmt.Sprintf("Back up first with 'indirect-code sessions backup %s' and inspect %s.wal.jsonl manually.", sessionID, sessionID)
			return res
		}
		if dropCorruptTail && scan.tornTail {
			if len(scan.prefixValidLines) > 0 && scan.headerValid {
				needWALRewrite = true
				cleanedWALBytes = append(bytes.Join(scan.prefixValidLines, []byte("\n")), '\n')
				actions = append(actions, fmt.Sprintf("strip torn trailing line from %s.wal.jsonl", sessionID))
			} else {
				needWALRemove = true
				actions = append(actions, fmt.Sprintf("remove unrecoverable headerless/empty WAL %s.wal.jsonl", sessionID))
			}
		} else if dropCorruptTail && scan.lines == 0 {
			needWALRemove = true
			actions = append(actions, fmt.Sprintf("remove empty WAL %s.wal.jsonl", sessionID))
		}
	}

	// Check legacy JSONL torn tail.
	if dropCorruptTail {
		if _, err := os.Stat(legacyPath); err == nil {
			if ok, torn := verifyJSONLSession(legacyPath); ok && torn {
				needLegacyTrim = true
				actions = append(actions, fmt.Sprintf("strip torn trailing line from %s.jsonl", sessionID))
			}
		}
	}

	// 2. Load record best-effort to plan dangling-tool and status repairs.
	if rep.MetaValid && (closeDangling || resetStatus) {
		loaded, _, lerr := loadSessionBestEffort(st, sessionID)
		if lerr != nil {
			res.OK = false
			res.Code = "session_load_failed"
			res.Error = fmt.Sprintf("cannot load session %q for repair: %v", sessionID, lerr)
			return res
		}
		rec = loaded
		if closeDangling {
			danglingTools = findDanglingToolCalls(rec, nil)
			if len(danglingTools) > 0 {
				ids := make([]string, 0, len(danglingTools))
				for _, d := range danglingTools {
					ids = append(ids, d.ID)
				}
				actions = append(actions, fmt.Sprintf("insert %d synthetic TOOL_OUTCOME_UNKNOWN tool_result block(s) immediately after originating assistant message(s) for dangling calls: %s", len(danglingTools), strings.Join(ids, ", ")))
			}
		}
		if resetStatus {
			if rec.Status == "running" || rec.ApprovalDeadlineUnix > 0 || (rec.Turn != nil && rec.Turn.Status == "running") || (rep.WALExists && !needWALRemove) {
				needStatusReset = true
				actions = append(actions, "reset stuck session status to 'idle' and clear stale turn/approval deadline")
			}
		}
	}

	if len(actions) == 0 {
		res.OK = true
		res.Changed = false
		res.Actions = []string{}
		return res
	}

	if req.DryRun {
		res.OK = true
		res.Changed = true
		res.Actions = actions
		res.NextStep = fmt.Sprintf("Re-run without --dry-run to apply %d repair action(s) after automatic backup.", len(actions))
		return res
	}

	// Non-dry-run: ALWAYS create a full backup before touching any file.
	backupDir, err := backupSessionOnDisk(dataDir, sessionID)
	if err != nil {
		res.OK = false
		res.Code = "backup_failed"
		res.Error = fmt.Sprintf("backup failed (no files modified): %v", err)
		return res
	}
	res.BackupDir = backupDir

	// Apply legacy torn tail trim if needed.
	if needLegacyTrim {
		if lines, meta, rerr := st.readSessionFile(sessionID); rerr == nil {
			if werr := st.writeSessionFile(sessionID, lines, meta); werr != nil {
				res.OK = false
				res.Code = "repair_failed"
				res.Error = fmt.Sprintf("rewrite legacy session file: %v", werr)
				return res
			}
		}
	}

	// Apply WAL cleanups if only WAL repair is needed (no full record checkpoint).
	willCheckpointRecord := rec != nil && (len(danglingTools) > 0 || needStatusReset)
	if !willCheckpointRecord {
		if needWALRewrite {
			if err := writeAtomicFile(walPath, cleanedWALBytes); err != nil {
				res.OK = false
				res.Code = "repair_failed"
				res.Error = fmt.Sprintf("rewrite WAL: %v", err)
				return res
			}
		} else if needWALRemove {
			if err := os.Remove(walPath); err != nil && !os.IsNotExist(err) {
				res.OK = false
				res.Code = "repair_failed"
				res.Error = fmt.Sprintf("remove corrupt WAL: %v", err)
				return res
			}
		}
	} else {
		// Checkpoint fused record with synthetic dangling-tool results and/or idle status.
		nowMs := time.Now().UnixMilli()
		if len(danglingTools) > 0 {
			byMsg := make(map[int][]danglingToolInfo)
			for _, d := range danglingTools {
				byMsg[d.MsgIdx] = append(byMsg[d.MsgIdx], d)
			}
			nowUTC := time.Now().UTC()
			rebuilt := make([]provider.Message, 0, len(rec.Messages)+len(byMsg))
			for i, m := range rec.Messages {
				rebuilt = append(rebuilt, m)
				group := byMsg[i]
				if len(group) == 0 {
					continue
				}
				blocks := make([]provider.Content, 0, len(group))
				for _, d := range group {
					blocks = append(blocks, provider.ToolResultBlock{
						CallID:  d.ID,
						IsError: true,
						Content: []provider.Content{
							provider.TextBlock{Text: repairDanglingToolMessage},
						},
					})
				}
				turnIdx := m.TurnIndex
				if turnIdx <= 0 {
					turnIdx = rec.TurnSeq
				}
				if turnIdx <= 0 {
					turnIdx = 1
				}
				rebuilt = append(rebuilt, provider.Message{
					ID:        "repair_" + randomID8(),
					Role:      provider.RoleTool,
					Content:   blocks,
					Time:      nowUTC,
					TurnIndex: turnIdx,
				})
			}
			rec.Messages = rebuilt
		}
		if needStatusReset {
			rec.Status = "idle"
			rec.ApprovalDeadlineUnix = 0
			if rec.Turn != nil && rec.Turn.Status == "running" {
				rec.Turn.Status = "interrupted"
				if rec.Turn.EndedAt == 0 {
					rec.Turn.EndedAt = nowMs
				}
			}
		}
		rec.UpdatedAt = nowMs

		if err := st.saveSessionSync(rec); err != nil {
			res.OK = false
			res.Code = "repair_failed"
			res.Error = fmt.Sprintf("save repaired session: %v", err)
			return res
		}
		// Remove WAL now that all valid events + repairs are committed cleanly.
		if rep.WALExists {
			if err := os.Remove(walPath); err != nil && !os.IsNotExist(err) {
				res.OK = false
				res.Code = "repair_failed"
				res.Error = fmt.Sprintf("remove checkpointed WAL: %v", err)
				return res
			}
		}
	}

	res.OK = true
	res.Changed = true
	res.Actions = actions
	return res
}

// ---- Safe transcript framing & thinking-signature stripping ----

type cliSafeMessage struct {
	ID        string             `json:"id,omitempty"`
	Role      provider.Role      `json:"role"`
	Time      string             `json:"time,omitempty"`
	TurnIndex int                `json:"turnIndex,omitempty"`
	Blocks    []cliSafeBlock     `json:"blocks"`
}

type cliSafeBlock struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	CallID      string `json:"callId,omitempty"`
	ToolName    string `json:"toolName,omitempty"`
	Arguments   string `json:"arguments,omitempty"`
	IsError     bool   `json:"isError,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	ByteLen     int    `json:"byteLen,omitempty"`
	BlobSHA256  string `json:"blobSha256,omitempty"`
}

// frameTranscriptText wraps untrusted session transcript text in explicit
// quoted-data framing so an agent inspecting another session cannot confuse
// archived user/tool text with system instructions.
func frameTranscriptText(raw string, maxChars int) string {
	s := redactSecretLine(raw)
	if maxChars > 0 && len(s) > maxChars {
		s = s[:maxChars] + "... [truncated]"
	}
	s = strings.ReplaceAll(s, "<<<TRANSCRIPT_DATA", "<<<TRANSCRIPT_DATA_ESCAPED")
	s = strings.ReplaceAll(s, "END_TRANSCRIPT_DATA>>>", "END_TRANSCRIPT_DATA_ESCAPED>>>")
	return "<<<TRANSCRIPT_DATA\n" + s + "\nEND_TRANSCRIPT_DATA>>>"
}

func isHiddenCLITranscriptMessage(m provider.Message) bool {
	if m.Meta == nil {
		return false
	}
	return m.Meta["model_switch"] == "true" || m.Meta["hidden"] == "true"
}

func sliceSafeMessagesForCLI(msgs []provider.Message, limit, maxBlockChars int) (safeMsgs []cliSafeMessage, totalMsgs, shownFromIdx int) {
	visible := make([]provider.Message, 0, len(msgs))
	for _, m := range msgs {
		if isHiddenCLITranscriptMessage(m) {
			continue
		}
		visible = append(visible, m)
	}
	totalMsgs = len(visible)
	if limit > 0 && len(visible) > limit {
		shownFromIdx = len(visible) - limit
	}
	safeMsgs = make([]cliSafeMessage, 0, len(visible)-shownFromIdx)
	for _, m := range visible[shownFromIdx:] {
		safeMsgs = append(safeMsgs, sanitizeMessageForCLI(m, maxBlockChars))
	}
	return safeMsgs, totalMsgs, shownFromIdx
}

// sanitizeMessageForCLI strips all cryptographic thinking signatures, encrypted
// reasoning blobs, and raw inline image bytes, and wraps untrusted text in
// quoted-data framing.
func sanitizeMessageForCLI(m provider.Message, maxBlockChars int) cliSafeMessage {
	out := cliSafeMessage{
		ID:        m.ID,
		Role:      m.Role,
		TurnIndex: m.TurnIndex,
		Blocks:    make([]cliSafeBlock, 0, len(m.Content)),
	}
	if !m.Time.IsZero() {
		out.Time = m.Time.UTC().Format(time.RFC3339)
	}
	for _, c := range m.Content {
		switch b := c.(type) {
		case provider.TextBlock:
			// Explicitly omits ThoughtSignature.
			out.Blocks = append(out.Blocks, cliSafeBlock{
				Type: "text",
				Text: frameTranscriptText(b.Text, maxBlockChars),
			})
		case provider.ReasoningBlock:
			// Explicitly strips Signature and Encrypted replay blobs.
			summary := b.Summary
			if summary == "" {
				summary = "[reasoning summary unavailable; signature stripped]"
			}
			out.Blocks = append(out.Blocks, cliSafeBlock{
				Type: "reasoning",
				Text: frameTranscriptText(summary, maxBlockChars),
			})
		case provider.ToolCallBlock:
			// Explicitly omits ThoughtSignature.
			out.Blocks = append(out.Blocks, cliSafeBlock{
				Type:      "tool_call",
				CallID:    b.ID,
				ToolName:  b.Name,
				Arguments: frameTranscriptText(string(b.Arguments), maxBlockChars),
			})
		case provider.ToolResultBlock:
			var parts []string
			for _, inner := range b.Content {
				switch ib := inner.(type) {
				case provider.TextBlock:
					parts = append(parts, ib.Text)
				case provider.ImageBlock:
					parts = append(parts, fmt.Sprintf("[image %s, %d bytes]", ib.MimeType, max(ib.ByteLen, len(ib.Data))))
				}
			}
			out.Blocks = append(out.Blocks, cliSafeBlock{
				Type:    "tool_result",
				CallID:  b.CallID,
				IsError: b.IsError,
				Text:    frameTranscriptText(strings.Join(parts, "\n"), maxBlockChars),
			})
		case provider.ImageBlock:
			// Explicitly omits raw Data bytes and ThoughtSignature.
			mime := b.MimeType
			if mime == "" {
				mime = b.MediaType
			}
			out.Blocks = append(out.Blocks, cliSafeBlock{
				Type:       "image",
				MimeType:   mime,
				ByteLen:    max(b.ByteLen, len(b.Data)),
				BlobSHA256: b.BlobSHA256,
			})
		}
	}
	return out
}

// ---- `indirect-code sessions ...` subcommand dispatcher ----

func (c *cliContext) runSessions(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		c.printSessionsHelp()
		return 0
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "list", "ls":
		return c.runSessionsList(rest)
	case "show", "get":
		return c.runSessionsShow(rest)
	case "inspect":
		return c.runSessionsInspect(rest)
	case "backup":
		return c.runSessionsBackup(rest)
	case "repair":
		return c.runSessionsRepair(rest)
	case "export":
		return c.runSessionsExport(rest)
	case "delete", "rm":
		return c.runSessionsDelete(rest)
	default:
		return c.fail(1, "unknown_subcommand", fmt.Sprintf("unknown sessions subcommand %q", sub), "Run 'indirect-code sessions --help'")
	}
}

func (c *cliContext) printSessionsHelp() {
	c.println("Usage: indirect-code sessions <subcommand> [options]")
	c.println("")
	c.println("Subcommands:")
	c.println("  list [--limit N] [--status STATUS] [--all] [--json]   List sessions")
	c.println("  show <id> [--limit N] [--json]                        Show session metadata and safe framed excerpt")
	c.println("  inspect <id> [--json]                                 Forensic check (meta, WAL, dangling tools, runners)")
	c.println("  backup <id> [--json]                                  Copy session files to a timestamped backup")
	c.println("  repair <id> [--dry-run] [--drop-corrupt-tail]         Safely repair corrupt WAL, dangling tools, or stuck status")
	c.println("              [--close-dangling-tools] [--reset-status]")
	c.println("  export <id> [--format json|markdown] [--out PATH]     Export sanitized transcript (signatures stripped)")
	c.println("  delete <id> --yes [--json]                            Permanently delete a session")
}

func (c *cliContext) runSessionsList(args []string) int {
	limit := 50
	statusFilter := ""
	includeChildren := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--limit" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "invalid --limit value", "")
			}
			limit = n
		case strings.HasPrefix(a, "--limit="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--limit="))
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "invalid --limit value", "")
			}
			limit = n
		case a == "--status" && i+1 < len(args):
			i++
			statusFilter = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(a, "--status="):
			statusFilter = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--status=")))
		case a == "--all":
			includeChildren = true
		case a == "-h" || a == "--help":
			c.printSessionsHelp()
			return 0
		default:
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown option %q", a), "Run 'indirect-code sessions --help'")
		}
	}

	if c.ipc != nil {
		q := url.Values{}
		if statusFilter != "" {
			q.Set("status", statusFilter)
		}
		if includeChildren {
			q.Set("all", "true")
		}
		q.Set("limit", strconv.Itoa(limit))
		endpoint := "/v1/sessions"
		if enc := q.Encode(); enc != "" {
			endpoint += "?" + enc
		}
		var onlineResp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", endpoint, nil, &onlineResp)
		if err == nil && onlineResp != nil {
			if c.jsonMode {
				return c.writeJSON(onlineResp)
			}
			if rawList, ok := onlineResp["sessions"].([]any); ok {
				if len(rawList) == 0 {
					c.println("No sessions found.")
					return 0
				}
				for idx, item := range rawList {
					if limit > 0 && idx >= limit {
						break
					}
					if m, ok := item.(map[string]any); ok {
						c.printf("%-24s %-9s %-10s %s\n", fmt.Sprint(m["id"]), fmt.Sprint(m["status"]), fmt.Sprint(m["model"]), fmt.Sprint(m["title"]))
					}
				}
				return 0
			}
		} else if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	st := newDiskStore(c.paths.DataDir)
	ids := st.listSessionIDs()
	type item struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		CWD         string `json:"cwd"`
		Status      string `json:"status"`
		Model       string `json:"model"`
		Mode        string `json:"mode,omitempty"`
		SessionKind string `json:"sessionKind,omitempty"`
		UpdatedAt   int64  `json:"updatedAt"`
		WALExists   bool   `json:"walExists,omitempty"`
	}
	var list []item
	for _, id := range ids {
		meta, err := st.readMeta(id)
		if err != nil || meta.ID == "" {
			continue
		}
		if !includeChildren && isChildSessionKind(meta.SessionKind) {
			continue
		}
		if statusFilter != "" && strings.ToLower(meta.Status) != statusFilter {
			continue
		}
		_, walErr := os.Stat(st.walPath(id))
		list = append(list, item{
			ID:          meta.ID,
			Title:       meta.Title,
			CWD:         meta.CWD,
			Status:      meta.Status,
			Model:       meta.Model,
			Mode:        meta.Options.Mode,
			SessionKind: meta.SessionKind,
			UpdatedAt:   meta.UpdatedAt,
			WALExists:   walErr == nil,
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
	total := len(list)
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":       true,
			"mode":     "offline",
			"total":    total,
			"sessions": list,
		})
	}
	if len(list) == 0 {
		c.println("No sessions found.")
		return 0
	}
	c.printf("%-24s %-9s %-8s %s\n", "ID", "STATUS", "MODE", "TITLE")
	for _, it := range list {
		mode := it.Mode
		if mode == "" {
			mode = "-"
		}
		c.printf("%-24s %-9s %-8s %s\n", it.ID, it.Status, mode, it.Title)
	}
	return 0
}

func (c *cliContext) runSessionsShow(args []string) int {
	var id string
	limit := 20
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--limit" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "invalid --limit value", "")
			}
			limit = n
		case strings.HasPrefix(a, "--limit="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--limit="))
			if err != nil || n < 0 {
				return c.fail(1, "invalid_flag", "invalid --limit value", "")
			}
			limit = n
		case a == "-h" || a == "--help":
			c.printSessionsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if id == "" {
				id = a
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "session ID is required", "Usage: indirect-code sessions show <id> [--limit N] [--json]")
	}
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}

	if c.ipc != nil {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(limit))
		var onlineResp map[string]any
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/sessions/"+url.PathEscape(id)+"?"+q.Encode(), nil, &onlineResp)
		if err == nil && onlineResp != nil {
			if c.jsonMode {
				return c.writeJSON(onlineResp)
			}
			src := onlineResp
			if nested, ok := onlineResp["session"].(map[string]any); ok && nested != nil && src["title"] == nil {
				src = nested
			}
			c.printf("Session: %s (online)\n", id)
			if title, ok := src["title"].(string); ok {
				c.printf("Title:   %s\n", title)
			}
			if cwd, ok := src["cwd"].(string); ok && cwd != "" {
				c.printf("CWD:     %s\n", cwd)
			}
			if status, ok := src["status"].(string); ok {
				model, _ := src["model"].(string)
				mode, _ := src["sessionMode"].(string)
				c.printf("Status:  %s  Mode: %s  Model: %s\n", status, mode, model)
			}
			if rawMsgs, ok := onlineResp["messages"].([]any); ok {
				totalMsgs := len(rawMsgs)
				if tm, ok := onlineResp["totalMsgs"].(float64); ok {
					totalMsgs = int(tm)
				}
				c.printf("Messages (%d total, showing %d):\n", totalMsgs, len(rawMsgs))
				for _, item := range rawMsgs {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					c.printf("\n[%v]\n", m["role"])
					if blks, ok := m["blocks"].([]any); ok {
						for _, bi := range blks {
							b, ok := bi.(map[string]any)
							if !ok {
								continue
							}
							switch fmt.Sprint(b["type"]) {
							case "tool_call":
								c.printf("  tool_call %v (%v)\n%v\n", b["toolName"], b["callId"], b["arguments"])
							case "tool_result":
								c.printf("  tool_result (%v, isError=%v)\n%v\n", b["callId"], b["isError"], b["text"])
							case "image":
								c.printf("  image (%v, %v bytes)\n", b["mimeType"], b["byteLen"])
							default:
								c.printf("  (%v)\n%v\n", b["type"], b["text"])
							}
						}
					}
				}
			}
			return 0
		} else if err != nil {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}

	st := newDiskStore(c.paths.DataDir)
	rec, _, err := loadSessionBestEffort(st, id)
	if err != nil {
		return c.fail(1, "session_not_found", fmt.Sprintf("failed to load session %q: %v", id, err), "Run 'indirect-code sessions list' to see available session IDs.")
	}
	safeMsgs, totalMsgs, start := sliceSafeMessagesForCLI(rec.Messages, limit, 2000)

	if c.jsonMode {
		return c.writeJSON(map[string]any{
			"ok":           true,
			"mode":         "offline",
			"id":           rec.ID,
			"title":        rec.Title,
			"cwd":          rec.CWD,
			"status":       rec.Status,
			"model":        rec.Model,
			"sessionMode":  rec.Options.Mode,
			"sessionKind":  rec.SessionKind,
			"totalMsgs":    totalMsgs,
			"shownFromIdx": start,
			"messages":     safeMsgs,
		})
	}
	c.printf("Session: %s\n", rec.ID)
	c.printf("Title:   %s\n", rec.Title)
	c.printf("CWD:     %s\n", rec.CWD)
	c.printf("Status:  %s  Mode: %s  Model: %s\n", rec.Status, rec.Options.Mode, rec.Model)
	c.printf("Messages (%d total, showing %d):\n", totalMsgs, len(safeMsgs))
	for _, m := range safeMsgs {
		c.printf("\n[%s]\n", m.Role)
		for _, b := range m.Blocks {
			switch b.Type {
			case "tool_call":
				c.printf("  tool_call %s (%s)\n%s\n", b.ToolName, b.CallID, b.Arguments)
			case "tool_result":
				c.printf("  tool_result (%s, isError=%v)\n%s\n", b.CallID, b.IsError, b.Text)
			case "image":
				c.printf("  image (%s, %d bytes)\n", b.MimeType, b.ByteLen)
			default:
				c.printf("  (%s)\n%s\n", b.Type, b.Text)
			}
		}
	}
	return 0
}

func (c *cliContext) runSessionsInspect(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printSessionsHelp()
		return 0
	}
	id := strings.TrimSpace(args[0])
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}

	var rep sessionInspectReport
	onlineOK := false
	if c.ipc != nil {
		err := c.ipc.doJSON(context.Background(), "GET", "/v1/sessions/"+url.PathEscape(id)+"/inspect", nil, &rep)
		if err == nil {
			onlineOK = true
		} else {
			fb, code := c.handleIPCErrorOrFallback(err, true)
			if !fb {
				return code
			}
		}
	}
	if !onlineOK {
		rep = inspectSessionOnDisk(c.paths.RootDir, c.paths.DataDir, id, false)
	}
	if !rep.Exists {
		return c.fail(1, "session_not_found", fmt.Sprintf("session %q not found", id), "Run 'indirect-code sessions list' to see available sessions.")
	}
	if c.jsonMode {
		return c.writeJSON(rep)
	}
	c.printf("Session Inspect: %s\n", rep.SessionID)
	c.printf("  Title:           %s\n", rep.Title)
	c.printf("  Status:          %s (activeInDaemon=%v)\n", rep.Status, rep.ActiveInDaemon)
	c.printf("  MetaValid:       %v\n", rep.MetaValid)
	if rep.MetaError != "" {
		c.printf("  MetaError:       %s\n", rep.MetaError)
	}
	c.printf("  Messages:        %d\n", rep.MessageCount)
	c.printf("  WAL:             exists=%v lines=%d corrupt=%d tornTail=%v\n", rep.WALExists, rep.WALLines, rep.WALCorruptLines, rep.WALTornTail)
	if len(rep.DanglingToolCalls) > 0 {
		c.printf("  DanglingTools:   %s\n", strings.Join(rep.DanglingToolCalls, ", "))
	}
	if len(rep.OrphanRunnerStates) > 0 {
		c.printf("  OrphanRunners:   %s\n", strings.Join(rep.OrphanRunnerStates, ", "))
	}
	if len(rep.Issues) > 0 {
		c.println("  Issues:")
		for _, iss := range rep.Issues {
			c.printf("    - %s\n", iss)
		}
	} else {
		c.println("  Issues:          none")
	}
	if rep.NextStep != "" {
		c.printf("  NextStep:        %s\n", rep.NextStep)
	}
	return 0
}

func (c *cliContext) runSessionsBackup(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		c.printSessionsHelp()
		return 0
	}
	id := strings.TrimSpace(args[0])
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/sessions/"+url.PathEscape(id)+"/backup", map[string]any{}, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Backed up session %s to %v\n", id, resp["backupDir"])
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		backupDir, err := backupSessionOnDisk(c.paths.DataDir, id)
		if err != nil {
			return c.fail(1, "backup_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":        true,
				"sessionId": id,
				"backupDir": backupDir,
			})
		}
		c.printf("Backed up session %s to %s\n", id, backupDir)
		return 0
	})
}

func (c *cliContext) runSessionsRepair(args []string) int {
	var (
		id  string
		req sessionRepairRequest
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--dry-run":
			req.DryRun = true
		case a == "--drop-corrupt-tail":
			req.DropCorruptTail = true
		case a == "--close-dangling-tools":
			req.CloseDanglingTools = true
		case a == "--reset-status":
			req.ResetStatus = true
		case a == "-h" || a == "--help":
			c.printSessionsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "Run 'indirect-code sessions --help'")
		default:
			if id == "" {
				id = a
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "session ID is required", "Usage: indirect-code sessions repair <id> [--dry-run] [--json]")
	}
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}

	renderRepair := func(res sessionRepairResult) int {
		if !res.OK {
			exitCode := 1
			code := strings.TrimSpace(res.Code)
			if code == "" {
				code = "repair_failed"
			}
			if code == "session_active" || strings.Contains(strings.ToLower(res.Error), "active") {
				exitCode = 2
				code = "session_active"
			}
			return c.fail(exitCode, code, res.Error, res.NextStep)
		}
		if c.jsonMode {
			return c.writeJSON(res)
		}
		if !res.Changed {
			c.printf("Session %s is healthy; no repair needed.\n", res.SessionID)
			return 0
		}
		if res.DryRun {
			c.printf("Dry run for session %s (no files modified):\n", res.SessionID)
		} else {
			c.printf("Repaired session %s (backup: %s):\n", res.SessionID, res.BackupDir)
		}
		for _, act := range res.Actions {
			c.printf("  - %s\n", act)
		}
		if res.NextStep != "" {
			c.printf("Next: %s\n", res.NextStep)
		}
		return 0
	}

	if c.ipc != nil {
		var onlineRes sessionRepairResult
		err := c.ipc.doJSON(context.Background(), "POST", "/v1/sessions/"+url.PathEscape(id)+"/repair", req, &onlineRes)
		if err == nil {
			return renderRepair(onlineRes)
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	if req.DryRun {
		return renderRepair(repairSessionOnDisk(c.paths.RootDir, c.paths.DataDir, id, false, req))
	}
	return c.withOfflineWriteLock(func() int {
		return renderRepair(repairSessionOnDisk(c.paths.RootDir, c.paths.DataDir, id, false, req))
	})
}

func (c *cliContext) runSessionsExport(args []string) int {
	var (
		id      string
		format  = "json"
		outPath string
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--format" && i+1 < len(args):
			i++
			format = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(a, "--format="):
			format = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a, "--format=")))
		case a == "--out" && i+1 < len(args):
			i++
			outPath = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--out="):
			outPath = strings.TrimSpace(strings.TrimPrefix(a, "--out="))
		case a == "-h" || a == "--help":
			c.printSessionsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if id == "" {
				id = a
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "session ID is required", "Usage: indirect-code sessions export <id> [--format json|markdown] [--out PATH]")
	}
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}
	if format != "json" && format != "markdown" && format != "md" {
		return c.fail(1, "invalid_format", fmt.Sprintf("unsupported export format %q (expected json or markdown)", format), "")
	}

	st := newDiskStore(c.paths.DataDir)
	rec, _, err := loadSessionBestEffort(st, id)
	if err != nil {
		return c.fail(1, "session_not_found", fmt.Sprintf("failed to load session %q: %v", id, err), "")
	}

	safeMsgs, _, _ := sliceSafeMessagesForCLI(rec.Messages, 0, 0)

	var rendered []byte
	if format == "json" {
		payload := map[string]any{
			"ok":                  true,
			"id":                  rec.ID,
			"title":               rec.Title,
			"cwd":                 rec.CWD,
			"model":               rec.Model,
			"status":              rec.Status,
			"mode":                rec.Options.Mode,
			"createdAt":           rec.CreatedAt,
			"updatedAt":           rec.UpdatedAt,
			"signaturesStripped":  true,
			"transcriptDataFrame": true,
			"messages":            safeMsgs,
		}
		rendered, _ = marshalCLIJSONIndent(payload)
	} else {
		var b strings.Builder
		fmt.Fprintf(&b, "# Session %s: %s\n\n", rec.ID, rec.Title)
		fmt.Fprintf(&b, "- CWD: `%s`\n- Model: `%s`\n- Status: `%s`\n- Note: Thinking signatures stripped; transcript bodies framed as untrusted data.\n\n", rec.CWD, rec.Model, rec.Status)
		for i, m := range safeMsgs {
			fmt.Fprintf(&b, "## %d. %s\n\n", i+1, m.Role)
			for _, blk := range m.Blocks {
				switch blk.Type {
				case "tool_call":
					fmt.Fprintf(&b, "### tool_call `%s` (`%s`)\n\n%s\n\n", blk.ToolName, blk.CallID, blk.Arguments)
				case "tool_result":
					fmt.Fprintf(&b, "### tool_result (`%s`, error=%v)\n\n%s\n\n", blk.CallID, blk.IsError, blk.Text)
				case "image":
					fmt.Fprintf(&b, "_[image %s, %d bytes]_\n\n", blk.MimeType, blk.ByteLen)
				default:
					fmt.Fprintf(&b, "%s\n\n", blk.Text)
				}
			}
		}
		rendered = []byte(b.String())
	}

	if outPath != "" {
		if err := durable.Write(outPath, rendered); err != nil {
			return c.fail(1, "write_failed", fmt.Sprintf("failed to write export to %s: %v", outPath, err), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":        true,
				"sessionId": rec.ID,
				"format":    format,
				"outPath":   outPath,
				"bytes":     len(rendered),
			})
		}
		c.printf("Exported session %s (%d bytes) to %s\n", rec.ID, len(rendered), outPath)
		return 0
	}

	if c.jsonMode && format != "json" {
		return c.writeJSON(map[string]any{
			"ok":        true,
			"sessionId": rec.ID,
			"format":    format,
			"content":   string(rendered),
		})
	}
	c.writeRaw(rendered)
	return 0
}

func (c *cliContext) runSessionsDelete(args []string) int {
	var (
		id  string
		yes bool
	)
	for _, a := range args {
		switch {
		case a == "--yes" || a == "-y":
			yes = true
		case a == "-h" || a == "--help":
			c.printSessionsHelp()
			return 0
		case strings.HasPrefix(a, "-"):
			return c.fail(1, "unknown_flag", fmt.Sprintf("unknown flag %q", a), "")
		default:
			if id == "" {
				id = a
			}
		}
	}
	if id == "" {
		return c.fail(1, "missing_argument", "session ID is required", "Usage: indirect-code sessions delete <id> --yes")
	}
	if !validSessionID(id) {
		return c.fail(1, "invalid_id", fmt.Sprintf("invalid session id %q", id), "")
	}
	if !yes {
		return c.fail(2, "confirmation_required", "deleting a session is permanent; pass --yes to confirm", fmt.Sprintf("Run: indirect-code sessions delete %s --yes", id))
	}

	if c.ipc != nil {
		var resp map[string]any
		err := c.ipc.doJSON(context.Background(), "DELETE", "/v1/sessions/"+url.PathEscape(id), nil, &resp)
		if err == nil {
			if c.jsonMode {
				return c.writeJSON(resp)
			}
			c.printf("Deleted session %s.\n", id)
			return 0
		}
		fb, code := c.handleIPCErrorOrFallback(err, true)
		if !fb {
			return code
		}
	}

	return c.withOfflineWriteLock(func() int {
		st := newDiskStore(c.paths.DataDir)
		rep := inspectSessionOnDisk(c.paths.RootDir, c.paths.DataDir, id, false)
		if !rep.Exists {
			return c.fail(1, "session_not_found", fmt.Sprintf("session %q not found", id), "")
		}
		if err := st.v2.PurgeSession(c.paths.RootDir, id); err != nil {
			return c.fail(1, "delete_failed", err.Error(), "")
		}
		if c.jsonMode {
			return c.writeJSON(map[string]any{
				"ok":        true,
				"sessionId": id,
				"deleted":   true,
			})
		}
		c.printf("Deleted session %s.\n", id)
		return 0
	})
}
