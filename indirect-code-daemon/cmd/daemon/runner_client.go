package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/runner"
)

// Parent-side runner plumbing: self-copy the
// multi-call binary into runners/, spawn the runner role with a full
// exec spec, and expose the tool-visible handle. No binary verification
// (decided D3: open source — verification is theater and slows the hot
// path): copy if missing, run it.

// runnerSourceOverride lets tests point at a REAL built multi-call
// binary: the go test binary does not carry the --runner role.
var (
	runnerSourceOverride = ""
	ensureRunnerMu       sync.Mutex
	removeRunnerFile     = os.Remove
)

// runnerLaunchPath returns the launch claim path for jobID under root.
func runnerLaunchPath(root, jobID string) string {
	return filepath.Join(runner.RunnersDir(root), sanitizeID(jobID)+".launch")
}

// removeRunnerIdentityFiles retires runner identity artifacts in reader-safe
// order: remove the .launch claim FIRST so any concurrent reader checking
// .launch immediately sees retirement instead of hitting a TOCTOU ENOENT on
// .state.json, then remove .state.json and .disposition.
func removeRunnerIdentityFiles(root, jobID string) {
	if jobID == "" {
		return
	}
	_ = removeRunnerFile(runnerLaunchPath(root, jobID))
	_ = removeRunnerFile(runner.StatePath(root, jobID))
	_ = removeRunnerFile(runner.DispositionPath(root, jobID))
}

// ensureRunnerBinary returns the runner binary path, self-copying the
// running executable into runners/ on first use (decided D3: no
// verification — copy if missing, run it).
func ensureRunnerBinary(root string) (string, error) {
	ensureRunnerMu.Lock()
	defer ensureRunnerMu.Unlock()
	exe := runnerSourceOverride
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return "", err
		}
	}
	path := runner.BinaryPath(root, daemonVersion)
	if st, err := os.Stat(path); err == nil && !st.IsDir() && st.Size() > 0 {
		if daemonVersion != "dev" && runnerSourceOverride == "" {
			return path, nil
		}
		if srcSt, serr := os.Stat(exe); serr == nil && st.Size() == srcSt.Size() && !srcSt.ModTime().After(st.ModTime()) {
			return path, nil
		}
	}
	if err := os.MkdirAll(runner.RunnersDir(root), 0o700); err != nil {
		return "", err
	}
	// Publish ATOMICALLY (V2R-009): copy to a unique temp in the same dir,
	// fsync, then rename. A concurrent first command or an interrupted copy
	// can never observe a partial file as "ready" (the stat check above
	// accepts any nonempty file).
	tmp, err := os.CreateTemp(runner.RunnersDir(root), ".stage-runner-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	tmp.Close()
	if err := copyFileContents(exe, tmpName, 0o755); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("stage runner: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		if st, serr := os.Stat(path); serr == nil && !st.IsDir() && st.Size() > 0 {
			return path, nil
		}
		return "", fmt.Errorf("publish runner: %w", err)
	}
	return path, nil
}

// runnerStarter builds the tools.Starter the daemon injects: every
// command (bash AND run_code) runs through the crash-only runner.
func runnerStarter(root, sessionID, brainDir string) tools.Starter {
	return runnerStarterWithRedactor(root, sessionID, brainDir, nil)
}

func runnerStarterWithRedactor(root, sessionID, brainDir string, redact func(string) string) tools.Starter {
	return func(ctx context.Context, spec tools.ExecSpec) (*tools.Proc, error) {
		return startRunnerWithContextRedacted(ctx, root, sessionID, brainDir, spec, redact)
	}
}

// startRunnerWithContext spawns the runner role for one command and returns the
// tool-visible handle. The identity exists from THIS moment (state file
// + out naming), before any Slow() registration.
func startRunnerWithContext(ctx context.Context, root, sessionID, brainDir string, spec tools.ExecSpec) (*tools.Proc, error) {
	return startRunnerWithContextRedacted(ctx, root, sessionID, brainDir, spec, nil)
}

func startRunnerWithContextRedacted(ctx context.Context, root, sessionID, brainDir string, spec tools.ExecSpec, redact func(string) string) (*tools.Proc, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bin, err := ensureRunnerBinary(root)
	if err != nil {
		return nil, err
	}
	jobID := spec.JobID
	if jobID == "" {
		jobID = randomID8()
	}
	if jobID != sanitizeID(jobID) {
		return nil, fmt.Errorf("invalid job identity")
	}
	claimPath := runnerLaunchPath(root, jobID)
	claim, err := os.OpenFile(claimPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("execution launch already claimed or unavailable: %w", err)
	}
	_, err = claim.WriteString("claimed\n")
	if err == nil {
		err = claim.Sync()
	}
	if cerr := claim.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = durable.SyncDir(runner.RunnersDir(root))
	}
	if err != nil {
		_ = os.Remove(claimPath)
		return nil, err
	}
	startedAt := time.Now().UnixMilli()
	outPath := filepath.Join(runner.OutDir(root), runner.OutName(sessionID, jobID, startedAt))
	brainPath := filepath.Join(brainDir, fmt.Sprintf("bg_%s__%s.log", sanitizeID(spec.Kind), sanitizeID(jobID)))

	var specPath string
	var specArgs []string
	if len(spec.Argv) > 0 {
		specPath = spec.Argv[0]
		specArgs = spec.Argv[1:]
	} else {
		specPath = bin
	}
	rawScript := spec.RawScript
	if rawScript == "" && spec.Kind == "bash" && len(spec.Argv) >= 3 {
		rawScript = spec.Argv[2]
	}
	rawForFingerprint := spec.Command
	isCodeKind := spec.Kind == "run_code" || spec.Kind == "exec_script"
	if isCodeKind && spec.Code != "" {
		rawForFingerprint = strings.TrimSpace(spec.Code)
	} else if spec.Kind == "bash" && rawScript != "" {
		rawForFingerprint = rawScript
	}
	noDedupe := spec.NoDedupe || (isCodeKind && spec.Stdin != "")
	var fp string
	if !noDedupe {
		fp = bgFingerprint(spec.Kind, rawForFingerprint)
	}
	var jailCopy *tools.RuntimeJailSpec
	if spec.Jail != nil {
		cp := *spec.Jail
		if cp.BrainDir == "" && brainDir != "" {
			cp.BrainDir = brainDir
		}
		if cp.TmpDir == "" && cp.BrainDir != "" {
			cp.TmpDir = filepath.Join(cp.BrainDir, "tmp")
		}
		jailCopy = &cp
	}
	expectDaemon := jailCopy != nil && spec.Approver != nil
	cmdPreview := tools.ClipLabel(spec.Command)
	displayLabel := tools.ClipLabel(strings.TrimSpace(spec.Label))
	if displayLabel == "" {
		displayLabel = cmdPreview
	}
	if redact != nil {
		cmdPreview = redact(cmdPreview)
		displayLabel = redact(displayLabel)
	}
	rs := runner.Spec{
		JobID: jobID, SessionID: sessionID, Kind: spec.Kind, Label: displayLabel, Command: cmdPreview,
		Fingerprint: fp,
		NoDedupe:    noDedupe,
		Path:        specPath, Args: specArgs, Env: spec.Env, CWD: spec.CWD,
		Stdin:         spec.Stdin,
		Code:          spec.Code,
		RawScript:     rawScript,
		Jail:          jailCopy,
		ExpectDaemon:  expectDaemon,
		ShellPath:     spec.ShellPath,
		ShellFlag:     spec.ShellFlag,
		JailRoots:     spec.JailRoots,
		ReadOnlyRoots: spec.ReadOnlyRoots,
		FSReadRoots:   spec.FSReadRoots,
		FSWriteRoots:  spec.FSWriteRoots,
		NetAllow:      spec.NetAllow,
		Root:          root, RunnerVersion: daemonVersion,
		OutPath: outPath, BrainPath: brainPath,
		KillGrace: spec.KillGrace,
	}
	raw, err := json.Marshal(rs)
	if err != nil {
		_ = os.Remove(claimPath)
		return nil, err
	}
	if len(raw) > maxRunnerSpecBytes {
		_ = os.Remove(claimPath)
		return nil, fmt.Errorf("execution spec exceeds maximum size (%d MiB)", maxRunnerSpecBytes>>20)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		_ = os.Remove(claimPath)
		return nil, err
	}
	var runnerStderr bytes.Buffer
	cmd := exec.Command(bin, "--runner")
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Stderr = &runnerStderr
	setChildPgid(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(claimPath)
		return nil, fmt.Errorf("start runner: %w", err)
	}

	fgApprCtx, detachApproval := context.WithCancel(ctx)
	if expectDaemon {
		var waitMu sync.Mutex
		waitDepth := 0
		setWaiting := func(delta int) {
			if spec.OnApprovalWait == nil {
				return
			}
			waitMu.Lock()
			prev := waitDepth > 0
			waitDepth = max(0, waitDepth+delta)
			next := waitDepth > 0
			waitMu.Unlock()
			if prev != next {
				spec.OnApprovalWait(next)
			}
		}
		wrappedApprover := func(askCtx context.Context, req tools.MidExecApprovalReq) (tools.MidExecApprovalResp, error) {
			setWaiting(1)
			defer setWaiting(-1)
			return spec.Approver(askCtx, req)
		}
		go func() {
			_ = runner.AttachApprovalHandler(fgApprCtx, root, jobID, 5*time.Second, wrappedApprover)
		}()
	}

	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait() // reaped ONCE (cmd.Wait is not re-callable)
		detachApproval()
		if waitErr != nil && runnerStderr.Len() > 0 {
			if st, serr := os.Stat(outPath); serr != nil || st.Size() == 0 {
				_ = os.WriteFile(outPath, runnerStderr.Bytes(), 0o600)
			} else if f, oerr := os.OpenFile(outPath, os.O_WRONLY|os.O_APPEND, 0o600); oerr == nil {
				_, _ = f.Write(runnerStderr.Bytes())
				_ = f.Close()
			}
		}
		close(exited)
	}()
	// Capture birth identity while we still own the child, including the
	// window before its first state file becomes visible.
	runnerIdentity, _ := processutil.Identity(cmd.Process.Pid)
	proc := &tools.Proc{
		PID:      cmd.Process.Pid,
		JobID:    jobID,
		LogPath:  outPath,
		BrainLog: brainPath,
		Exited:   exited,
		Wait: func() error {
			<-exited
			return waitErr
		},
		Stop: func() {
			detachApproval()
			stopRunner(root, jobID, cmd.Process.Pid, runnerIdentity)
		},
		Pump: tools.TailLog(outPath),
		Cleanup: func(remove bool) {
			detachApproval()
			if remove || runner.ReadDisposition(root, jobID) == runner.DispInline {
				if st, err := runner.ReadState(runner.StatePath(root, jobID)); err == nil && !st.OutcomeUnknown && st.Terminal() && st.OutputReady {
					removeRunnerIdentityFiles(root, jobID)
				}
			}
		},
		Disposition: func(jid, disp string) error {
			detachApproval()
			return runner.WriteDisposition(root, jid, disp)
		},
	}
	return proc, nil
}

// Both newly launched and adopted jobs use the same cancellation fallback.
// Reaping runs outside the supervisor mailbox; the runner records completion
// only after its own reaper has finished.
func stopRunner(root, jobID string, pid int, capturedIdentity ...string) {
	identity := ""
	if len(capturedIdentity) > 0 {
		identity = capturedIdentity[0]
	}
	if st, err := runner.ReadState(runner.StatePath(root, jobID)); err == nil && st.PID == pid {
		identity = st.ProcessIdentity
	}
	if killRunnerIPC(root, jobID) == nil {
		// Give the owning runner time to reap and publish. Windows process
		// signals are hard termination, so immediately signalling would destroy
		// the graceful completion evidence even after a successful IPC request.
		go func() {
			time.Sleep(10 * time.Second)
			if processutil.Matches(pid, identity) {
				_ = processutil.SignalIdentity(pid, identity, 9)
				reapCommandFromState(root, jobID)
			}
		}()
		return
	}
	_ = processutil.SignalIdentity(pid, identity, 15)
	go reapCommandFromState(root, jobID)
}

// killRunnerIPC is the fast-path cancellation over the runner socket
// (best-effort: the process signal is the guarantee).
func killRunnerIPC(root, jobID string) error {
	st, err := runner.ReadState(runner.StatePath(root, jobID))
	if err != nil || st.Transport.Port == 0 {
		return fmt.Errorf("no transport")
	}
	return runner.DialKill(st, "stop", 2*time.Second)
}

// sanitizeID keeps ids filename-safe (mirrors the runner's rule).
func sanitizeID(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch r {
		case '/', '\\', ':':
			out = append(out, '_')
		default:
			out = append(out, r)
		}
	}
	return string(out)
}

// pidString is the shared pid formatting for state files.
func pidString(pid int) string { return strconv.Itoa(pid) }

// activeRunnerControlPorts returns the loopback TCP control ports of all
// currently non-terminal runner processes under root. Lock-free so MCP HTTP
// and OAuth SSRF dialers can query it without touching actor state.
func activeRunnerControlPorts(root string) map[int]struct{} {
	if root == "" {
		return nil
	}
	states := runner.LoadStates(root)
	if len(states) == 0 {
		return nil
	}
	var ports map[int]struct{}
	for _, st := range states {
		if st == nil || st.Terminal() || st.Transport.Port <= 0 {
			continue
		}
		if ports == nil {
			ports = make(map[int]struct{}, len(states))
		}
		ports[st.Transport.Port] = struct{}{}
	}
	return ports
}
