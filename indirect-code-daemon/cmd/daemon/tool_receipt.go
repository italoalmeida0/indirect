package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
)

const (
	deadRunnerRecheckDelay = 25 * time.Millisecond
	deadRunnerStartupGrace = 100 * time.Millisecond
)

// afterReceiptLaunchStat is a test-only seam invoked between os.Stat(.launch)
// and runner.ReadState(.state.json) in Execute so tests can deterministically
// exercise the TOCTOU retirement window. Nil in production.
var afterReceiptLaunchStat func(jobID string)

type executionReceipt struct {
	Version     int             `json:"v"`
	ID          string          `json:"id"`
	Fingerprint string          `json:"fingerprint"`
	Phase       string          `json:"phase"`
	Recovered   bool            `json:"recovered,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
}

// executionHash derives a compact identity token: 8 bytes of SHA-256,
// 16 hex chars. Full 64-hex hashes made job ids unreadable in prompts and
// logs; 64 bits is ample for per-session call identities (collision odds
// ~2^-64 per call pair).
func executionHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// validExecutionHex accepts current 16-hex and legacy 64-hex identity
// halves so receipts written before the id shortening still resolve.
func validExecutionHex(part string) bool {
	return len(part) == 16 || len(part) == 64
}

// Scope and invocation are hashes, never untrusted path components. Receipts
// stay outside the brain so ordinary log reads cannot modify execution claims.
func executionReceiptPath(root, sid, id string) string {
	parts := strings.Split(id, "_")
	if !validSessionID(sid) || len(parts) != 2 || !validExecutionHex(parts[0]) || !validExecutionHex(parts[1]) {
		return ""
	}
	for _, part := range parts {
		if _, err := hex.DecodeString(part); err != nil {
			return ""
		}
	}
	return filepath.Join(root, "executions", sid, parts[0], id+".json")
}

type recordedTool struct {
	core.Tool
	root, sid, scope, cwd string
	onUnknownExecution    func(jobID string)
	redactResult          func(core.ToolResult) core.ToolResult
}

// isReadOnlyCall reports whether a recordedTool invocation is a pure read-only
// in-process PTC script (`run_code` / legacy `exec_script` with `readonly: true`
// or pure read-only PTC routing). Such calls never spawn runners or mutate
// disk/processes, so they must not be blocked by unknown-execution lockouts.
func (t *recordedTool) isReadOnlyCall(args json.RawMessage) bool {
	name := t.Name()
	if name != "run_code" && name != "exec_script" {
		return false
	}
	if es, ok := t.Tool.(*tools.ExecScriptTool); ok && es != nil {
		return es.ToolConcurrencyClass(args) == "read"
	}
	canon, _, err := core.CanonicalizeToolArgsForTool(name, args)
	if err != nil {
		return false
	}
	var a struct {
		ReadOnly bool `json:"readonly"`
	}
	if err := json.Unmarshal(canon, &a); err != nil {
		return false
	}
	return a.ReadOnly
}

func (t *recordedTool) Execute(ctx context.Context, args json.RawMessage, progress func(string)) (res core.ToolResult, err error) {
	if t.isReadOnlyCall(args) {
		return t.Tool.Execute(ctx, args, progress)
	}
	defer func() {
		if err != nil && t.onUnknownExecution != nil {
			var uerr unknownExecutionError
			if errors.As(err, &uerr) {
				t.onUnknownExecution(uerr.ID)
			}
		}
	}()
	callID := core.ToolCallID(ctx)
	if callID == "" {
		return core.ToolResult{}, fmt.Errorf("missing tool invocation identity")
	}
	var canonical any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	if err := decoder.Decode(&canonical); err != nil {
		return core.ToolResult{}, err
	}
	normalized, _ := json.Marshal(canonical)
	fingerprint := executionHash(t.Name() + "\x00" + t.cwd + "\x00" + string(normalized))
	id := t.scope + "_" + executionHash(callID)
	path := executionReceiptPath(t.root, t.sid, id)
	if path == "" {
		return core.ToolResult{}, fmt.Errorf("invalid execution identity")
	}
	if raw, err := os.ReadFile(path); err == nil {
		var rec executionReceipt
		if json.Unmarshal(raw, &rec) != nil || rec.ID != id || rec.Fingerprint != fingerprint {
			return core.ToolResult{}, fmt.Errorf("execution identity conflicts with its saved operation")
		}
		return t.resolve(&rec, path)
	} else if !os.IsNotExist(err) {
		return core.ToolResult{}, err
	}
	// A model can give a retry a new call ID. An unresolved effect blocks
	// further mutations in this logical turn until evidence resolves it.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil && !os.IsNotExist(err) {
		return core.ToolResult{}, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), entry.Name()))
		var rec executionReceipt
		if err != nil || json.Unmarshal(raw, &rec) != nil {
			return core.ToolResult{}, unknownExecution(entry.Name())
		}
		if rec.Phase != "completed" {
			result, err := t.resolve(&rec, filepath.Join(filepath.Dir(path), entry.Name()))
			if err != nil {
				return core.ToolResult{}, err
			}
			if rec.Fingerprint == fingerprint {
				return result, nil
			}
		} else if rec.Recovered && rec.Fingerprint == fingerprint {
			return receiptResult(&rec)
		}
	}
	scopeDir := filepath.Dir(path)
	_, scopeStatErr := os.Stat(scopeDir)
	if err := os.MkdirAll(scopeDir, 0o700); err != nil {
		return core.ToolResult{}, err
	}
	if os.IsNotExist(scopeStatErr) {
		pruneOldExecutionScopes(t.root, t.sid, t.scope)
	}
	rec := executionReceipt{Version: 1, ID: id, Fingerprint: fingerprint, Phase: "prepared"}
	raw, _ := json.Marshal(rec)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("execution already claimed or storage unavailable: %w", err)
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = durable.SyncDir(filepath.Dir(path))
	}
	if err != nil {
		return core.ToolResult{}, err
	} // retain uncertain claim
	result, runErr := t.Tool.Execute(core.WithExecutionID(ctx, id), args, progress)
	if t.Name() == "bash" || t.Name() == "run_code" || t.Name() == "exec_script" {
		// A wrapper exit (including persistence failure) is not proof that
		// the user's command failed before producing an external effect.
		launchPath := runnerLaunchPath(t.root, id)
		if _, claimErr := os.Stat(launchPath); claimErr == nil {
			if afterReceiptLaunchStat != nil {
				afterReceiptLaunchStat(id)
			}
			st, stateErr := runner.ReadState(runner.StatePath(t.root, id))
			det, _ := result.Details.(map[string]any)
			detached := runErr == nil && !result.IsError && det["background_job_id"] == id
			if stateErr != nil {
				// Detached background jobs (e.g. bash/run_code with background: true)
				// can return before the newly spawned runner writes .state.json; the
				// background supervisor already owns its lifecycle. Also handle the
				// TOCTOU race where a concurrent retirement removed .launch and
				// .state.json between our Stat and ReadState.
				if os.IsNotExist(stateErr) {
					if detached {
						goto finalize
					}
					if _, reStatErr := os.Stat(launchPath); os.IsNotExist(reStatErr) {
						goto finalize
					}
				}
				return core.ToolResult{}, unknownExecution(id)
			}
			if st.OutcomeUnknown {
				return core.ToolResult{}, unknownExecution(id)
			}
			if !st.Terminal() {
				if !detached {
					reconciled, handled, rerr := t.reconcilePostExecNonTerminal(&rec, path, st)
					if rerr != nil {
						return core.ToolResult{}, rerr
					}
					if handled {
						return reconciled, nil
					}
				}
			} else if !st.OutputReady && !detached {
				// Inline runner exited after writing terminal state but before
				// finishing the brain copy / setting OutputReady: heal the copy.
				if err := repairTerminalCopy(t.root, st); err != nil {
					return core.ToolResult{}, unknownExecution(id)
				}
				if disp := runner.ReadDisposition(t.root, id); disp == "" || disp == runner.DispInline || disp == runner.DispSuppressed {
					removeRunnerIdentityFiles(t.root, id)
				}
			}
		}
	}
finalize:
	if runErr != nil {
		result = core.ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: runErr.Error()}}}
	}
	if t.redactResult != nil {
		result = t.redactResult(result)
	}
	if err := completeReceipt(path, &rec, result); err != nil {
		return core.ToolResult{}, unknownExecution(id)
	}
	return result, nil
}

type unknownExecutionError struct {
	ID string
}

func (e unknownExecutionError) Error() string {
	return fmt.Sprintf("execution %s has an unknown outcome; it may already have changed files or external state. Read its logs and verify effects. Automatic mutations in this turn are paused; start a new user turn only after deciding whether to retry", e.ID)
}

func unknownExecution(id string) error {
	return unknownExecutionError{ID: id}
}

func completeReceipt(path string, rec *executionReceipt, result core.ToolResult) error {
	msg := provider.Message{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{CallID: rec.ID, Content: result.Content, IsError: result.IsError, Details: result.Details}}}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	rec.Result, rec.Phase = raw, "completed"
	raw, err = json.Marshal(rec)
	if err != nil {
		return err
	}
	return durable.Write(path, raw)
}

func receiptResult(rec *executionReceipt) (core.ToolResult, error) {
	msg, err := core.HydrateMessageObject(rec.Result)
	if err != nil || len(msg.Content) != 1 {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	r, ok := msg.Content[0].(provider.ToolResultBlock)
	if !ok {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	return core.ToolResult{Content: r.Content, IsError: r.IsError, Details: r.Details}, nil
}

func (t *recordedTool) resolve(rec *executionReceipt, path string) (core.ToolResult, error) {
	if rec.Phase == "completed" {
		return receiptResult(rec)
	}
	st, err := runner.ReadState(runner.StatePath(t.root, rec.ID))
	if err != nil {
		if os.IsNotExist(err) {
			if res, ok, rerr := t.reconcileRetiredRunner(rec, path, ""); ok || rerr != nil {
				return res, rerr
			}
		}
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	if st.SessionID != t.sid || st.JobID != rec.ID || st.OutcomeUnknown {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	if !st.Terminal() {
		if runnerProcessAlive(st) {
			return core.ToolResult{}, fmt.Errorf("execution %s is already running or awaiting recovery; do not launch a replacement. Inspect the background task and its log: %s", rec.ID, st.BrainPath)
		}
		// Runner appears dead while state.json is still non-terminal. Wait a
		// brief recheck/startup grace window and re-read state.json so we never
		// misclassify a normal exit or freshly spawned runner.
		waitDeadRunnerRecheck(st)
		st2, err2 := runner.ReadState(runner.StatePath(t.root, rec.ID))
		if err2 != nil {
			if os.IsNotExist(err2) {
				logHint := st.BrainPath
				if logHint == "" {
					logHint = st.LogPath
				}
				if res, ok, rerr := t.reconcileRetiredRunner(rec, path, logHint); ok || rerr != nil {
					return res, rerr
				}
			}
			return core.ToolResult{}, unknownExecution(rec.ID)
		}
		if st2.SessionID != t.sid || st2.JobID != rec.ID || st2.OutcomeUnknown {
			return core.ToolResult{}, unknownExecution(rec.ID)
		}
		st = st2
		if !st.Terminal() {
			if runnerProcessAlive(st) {
				return core.ToolResult{}, fmt.Errorf("execution %s is already running or awaiting recovery; do not launch a replacement. Inspect the background task and its log: %s", rec.ID, st.BrainPath)
			}
			return t.reconcileDeadRunner(rec, path, st)
		}
	}
	if err := repairTerminalCopy(t.root, st); err != nil {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	code := -1
	if st.ExitCode != nil {
		code = *st.ExitCode
	}
	result := core.ToolResult{IsError: code != 0, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("Recovered execution %s (exit %d). Read full output: %s", rec.ID, code, st.BrainPath)}}}
	rec.Recovered = true
	if err := completeReceipt(path, rec, result); err != nil {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	return result, nil
}

// runnerProcessAlive reports whether the runner process recorded in st is still
// alive. A missing PID (<= 0) is conservatively treated as alive so incomplete
// records never bypass duplicate-execution protection.
func runnerProcessAlive(st *runner.State) bool {
	if st == nil || st.PID <= 0 {
		return true
	}
	if st.ProcessIdentity != "" {
		return processutil.Matches(st.PID, st.ProcessIdentity)
	}
	return processutil.Alive(st.PID)
}

// waitDeadRunnerRecheck waits briefly before confirming a non-terminal runner
// process is dead, ensuring both freshly spawned PIDs and runners mid-exit
// terminal publication have time to settle.
func waitDeadRunnerRecheck(st *runner.State) {
	delay := deadRunnerRecheckDelay
	if st != nil && st.StartedAt > 0 {
		age := time.Since(time.UnixMilli(st.StartedAt))
		if age >= 0 && age < deadRunnerStartupGrace {
			if rem := deadRunnerStartupGrace - age; rem > delay {
				delay = rem
			}
		}
	}
	time.Sleep(delay)
}

// findRunnerOutLog returns the path of the newest GC-exempt runner out log
// (<root>/runners/out/<sid>__<jobId>__<startedAt>.log) matching (sid, jobID).
func findRunnerOutLog(root, sid, jobID string) string {
	entries, err := os.ReadDir(runner.OutDir(root))
	if err != nil {
		return ""
	}
	var bestName string
	var bestTS int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		s, j, ts, ok := runner.ParseOutName(e.Name())
		if !ok || s != sid || j != jobID {
			continue
		}
		if bestName == "" || ts > bestTS {
			bestName = e.Name()
			bestTS = ts
		}
	}
	if bestName == "" {
		return ""
	}
	return filepath.Join(runner.OutDir(root), bestName)
}

// reconcileRetiredRunner completes a prepared receipt when both .state.json and
// .launch are absent AND a GC-exempt runner output log (or prior state logHint)
// proves the job was a runner execution that retired cleanly. Non-runner tools
// and crashed runners whose .launch still exists return (zero, false, nil).
func (t *recordedTool) reconcileRetiredRunner(rec *executionReceipt, path, logHint string) (core.ToolResult, bool, error) {
	if _, launchErr := os.Stat(runnerLaunchPath(t.root, rec.ID)); !os.IsNotExist(launchErr) {
		return core.ToolResult{}, false, nil
	}
	outLog := logHint
	if outLog == "" {
		outLog = findRunnerOutLog(t.root, t.sid, rec.ID)
	}
	if outLog == "" {
		return core.ToolResult{}, false, nil
	}
	result := core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("Recovered completed execution %s. Full output log: %s", rec.ID, outLog)}},
	}
	rec.Recovered = true
	if err := completeReceipt(path, rec, result); err != nil {
		return core.ToolResult{}, false, unknownExecution(rec.ID)
	}
	trace("tool.receipt.retired_runner_reconciled", map[string]any{"job": rec.ID, "sid": t.sid})
	return result, true, nil
}

// reconcilePostExecNonTerminal handles an inline runner returning from
// t.Tool.Execute while state.json is still non-terminal. If the runner is still
// alive, it fails closed with unknownExecution. If the runner is confirmed dead
// while state.json stayed non-terminal, it reconciles the dead runner cleanly
// so future mutations in this turn are not permanently locked out.
func (t *recordedTool) reconcilePostExecNonTerminal(rec *executionReceipt, path string, st *runner.State) (core.ToolResult, bool, error) {
	if runnerProcessAlive(st) {
		return core.ToolResult{}, false, unknownExecution(rec.ID)
	}
	waitDeadRunnerRecheck(st)
	st2, err2 := runner.ReadState(runner.StatePath(t.root, rec.ID))
	if err2 != nil {
		if os.IsNotExist(err2) {
			if _, reStatErr := os.Stat(runnerLaunchPath(t.root, rec.ID)); os.IsNotExist(reStatErr) {
				// Cleanly retired right after Execute returned.
				return core.ToolResult{}, false, nil
			}
		}
		return core.ToolResult{}, false, unknownExecution(rec.ID)
	}
	if st2.OutcomeUnknown {
		return core.ToolResult{}, false, unknownExecution(rec.ID)
	}
	if st2.Terminal() {
		if !st2.OutputReady {
			if err := repairTerminalCopy(t.root, st2); err != nil {
				return core.ToolResult{}, false, unknownExecution(rec.ID)
			}
		}
		if disp := runner.ReadDisposition(t.root, rec.ID); disp == "" || disp == runner.DispInline || disp == runner.DispSuppressed {
			removeRunnerIdentityFiles(t.root, rec.ID)
		}
		return core.ToolResult{}, false, nil
	}
	if runnerProcessAlive(st2) {
		return core.ToolResult{}, false, unknownExecution(rec.ID)
	}
	res, err := t.reconcileDeadRunner(rec, path, st2)
	if err != nil {
		return core.ToolResult{}, false, err
	}
	return res, true, nil
}

// reconcileDeadRunner finalizes a receipt whose runner process is confirmed
// dead while state.json remained non-terminal. It reaps any surviving command
// child, preserves partial output to BrainPath, cleans up stale inline runner
// artifacts (or marks background state terminal for supervisor delivery), and
// completes the receipt with Recovered=true so exact retries never duplicate
// work while subsequent mutating tools in the turn are unblocked.
func (t *recordedTool) reconcileDeadRunner(rec *executionReceipt, path string, st *runner.State) (core.ToolResult, error) {
	reapStoredCommand(st)
	outputCopied := false
	if st.LogPath != "" && st.BrainPath != "" {
		if srcInfo, err := os.Stat(st.LogPath); err == nil && !srcInfo.IsDir() {
			if dstInfo, derr := os.Stat(st.BrainPath); derr == nil && !dstInfo.IsDir() && dstInfo.Size() == srcInfo.Size() {
				outputCopied = true
			} else if durable.Copy(st.LogPath, st.BrainPath) == nil {
				outputCopied = true
			}
		}
	}
	logHint := st.BrainPath
	if !outputCopied {
		if logHint == "" {
			logHint = st.LogPath
		} else if _, err := os.Stat(logHint); err != nil && st.LogPath != "" {
			logHint = st.LogPath
		}
	}
	msg := fmt.Sprintf("Recovered execution %s: runner process (pid %d) exited abnormally before recording completion; verify any side effects before retrying.", rec.ID, st.PID)
	if logHint != "" {
		msg = fmt.Sprintf("Recovered execution %s: runner process (pid %d) exited abnormally before recording completion; verify any side effects before retrying. Partial output log: %s", rec.ID, st.PID, logHint)
	}
	result := core.ToolResult{
		IsError: true,
		Content: []provider.Content{provider.TextBlock{Text: msg}},
	}
	rec.Recovered = true
	if err := completeReceipt(path, rec, result); err != nil {
		return core.ToolResult{}, unknownExecution(rec.ID)
	}
	disp := runner.ReadDisposition(t.root, rec.ID)
	if disp == runner.DispBackground || disp == runner.DispCancelled {
		code := -1
		end := time.Now().UnixMilli()
		st.Status = runner.StatusKilled
		st.ExitCode = &code
		st.EndedAt = &end
		st.OutcomeUnknown = true
		if outputCopied {
			st.OutputReady = true
		}
		_ = runner.WriteState(t.root, st)
	} else {
		removeRunnerIdentityFiles(t.root, rec.ID)
	}
	trace("tool.receipt.dead_runner_reconciled", map[string]any{
		"job":  rec.ID,
		"sid":  t.sid,
		"pid":  st.PID,
		"disp": disp,
	})
	return result, nil
}

func pruneOldExecutionScopes(root, sid, currentScope string) {
	const maxRetainedScopes = 16
	sidDir := filepath.Join(root, "executions", sid)
	entries, err := os.ReadDir(sidDir)
	if err != nil || len(entries) <= maxRetainedScopes {
		return
	}
	type scopeDir struct {
		name  string
		mtime int64
	}
	var cands []scopeDir
	for _, e := range entries {
		if !e.IsDir() || e.Name() == currentScope {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirPath := filepath.Join(sidDir, e.Name())
		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}
		allCompleted := true
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dirPath, f.Name()))
			var rec executionReceipt
			if err != nil || json.Unmarshal(raw, &rec) != nil || rec.Phase != "completed" {
				allCompleted = false
				break
			}
		}
		if allCompleted {
			cands = append(cands, scopeDir{name: e.Name(), mtime: info.ModTime().UnixNano()})
		}
	}
	if len(cands) <= maxRetainedScopes {
		return
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime < cands[j].mtime })
	for i := 0; i < len(cands)-maxRetainedScopes; i++ {
		_ = os.RemoveAll(filepath.Join(sidDir, cands[i].name))
	}
}

type goalCrashLockoutInfo struct {
	lockedOut   bool
	jobIDs      []string
	partialLogs []string
}

func appendUniqueNonEmpty(dst []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
}

// inspectGoalScopeCrashLockout checks whether a WAL-resumed turn's execution
// scope holds any unresolved receipt that would lock out mutations with
// unknownExecution (e.g. an F6 dead inline runner marked OutcomeUnknown=true, a
// dead non-terminal runner racing ahead of adoptRunners, a crashed non-runner
// mutating tool like write/edit, or a corrupt receipt).
//
// Live runners and cleanly finished/retired runners are NOT treated as lockouts
// so normal WAL resume continues uninterrupted.
func inspectGoalScopeCrashLockout(root, sid, scope string) goalCrashLockoutInfo {
	var info goalCrashLockoutInfo
	if root == "" || !validSessionID(sid) || !validExecutionHex(scope) {
		return info
	}
	scopeDir := filepath.Join(root, "executions", sid, scope)
	entries, err := os.ReadDir(scopeDir)
	if err != nil {
		return info
	}
	collectPartialLog := func(st *runner.State, jobID string) {
		if st != nil && st.SessionID == sid && st.JobID == jobID {
			if copyPartialLogToBrain(st) && !st.OutputReady {
				st.OutputReady = true
				_ = runner.WriteState(root, st)
			}
			if st.BrainPath != "" {
				if fi, serr := os.Stat(st.BrainPath); serr == nil && !fi.IsDir() {
					info.partialLogs = appendUniqueNonEmpty(info.partialLogs, st.BrainPath)
					return
				}
			}
			if st.LogPath != "" {
				if fi, serr := os.Stat(st.LogPath); serr == nil && !fi.IsDir() {
					info.partialLogs = appendUniqueNonEmpty(info.partialLogs, st.LogPath)
					return
				}
			}
		}
		if outLog := findRunnerOutLog(root, sid, jobID); outLog != "" {
			info.partialLogs = appendUniqueNonEmpty(info.partialLogs, outLog)
		}
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(scopeDir, entry.Name()))
		var rec executionReceipt
		if err != nil || json.Unmarshal(raw, &rec) != nil {
			info.lockedOut = true
			info.jobIDs = appendUniqueNonEmpty(info.jobIDs, strings.TrimSuffix(entry.Name(), ".json"))
			continue
		}
		if rec.Phase == "completed" {
			continue
		}
		st, stateErr := runner.ReadState(runner.StatePath(root, rec.ID))
		if stateErr != nil {
			if os.IsNotExist(stateErr) {
				if _, launchErr := os.Stat(runnerLaunchPath(root, rec.ID)); os.IsNotExist(launchErr) && findRunnerOutLog(root, sid, rec.ID) != "" {
					continue
				}
			}
			info.lockedOut = true
			info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
			collectPartialLog(nil, rec.ID)
			continue
		}
		if st.SessionID != sid || st.JobID != rec.ID || st.OutcomeUnknown {
			info.lockedOut = true
			info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
			collectPartialLog(st, rec.ID)
			continue
		}
		if !st.Terminal() {
			if runnerProcessAlive(st) {
				continue
			}
			waitDeadRunnerRecheck(st)
			st2, err2 := runner.ReadState(runner.StatePath(root, rec.ID))
			if err2 != nil {
				if os.IsNotExist(err2) {
					if _, launchErr := os.Stat(runnerLaunchPath(root, rec.ID)); os.IsNotExist(launchErr) && (st.BrainPath != "" || st.LogPath != "" || findRunnerOutLog(root, sid, rec.ID) != "") {
						continue
					}
				}
				info.lockedOut = true
				info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
				collectPartialLog(st, rec.ID)
				continue
			}
			if st2.SessionID != sid || st2.JobID != rec.ID || st2.OutcomeUnknown {
				info.lockedOut = true
				info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
				collectPartialLog(st2, rec.ID)
				continue
			}
			if !st2.Terminal() && !runnerProcessAlive(st2) {
				// Dead non-terminal runner racing ahead of bgSupervisor.adoptRunners (F6):
				// reap command group, preserve partial log, and finalize state idempotently
				// with F6 so recovery does not depend on boot goroutine ordering.
				reapStoredCommand(st2)
				if copyPartialLogToBrain(st2) {
					st2.OutputReady = true
				}
				code := -1
				end := time.Now().UnixMilli()
				st2.Status, st2.ExitCode, st2.EndedAt = runner.StatusKilled, &code, &end
				st2.OutcomeUnknown = true
				_ = runner.WriteState(root, st2)
				info.lockedOut = true
				info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
				collectPartialLog(st2, rec.ID)
				continue
			}
			st = st2
		}
		if st.Terminal() && !st.OutcomeUnknown {
			if err := repairTerminalCopy(root, st); err != nil {
				info.lockedOut = true
				info.jobIDs = appendUniqueNonEmpty(info.jobIDs, rec.ID)
				collectPartialLog(st, rec.ID)
			}
		}
	}
	return info
}
