package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
)

type receiptTestTool struct{ run func() }

func (*receiptTestTool) Name() string            { return "write" }
func (*receiptTestTool) Description() string     { return "test effect" }
func (*receiptTestTool) Schema() json.RawMessage { return json.RawMessage(`{}`) }
func (t *receiptTestTool) Execute(context.Context, json.RawMessage, func(string)) (core.ToolResult, error) {
	t.run()
	return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "saved"}}}, nil
}

func TestCrashContractReceiptDeduplicatesIntent(t *testing.T) {
	t.Parallel()
	count := 0
	r := &recordedTool{Tool: &receiptTestTool{func() { count++ }}, root: t.TempDir(), sid: "s1", scope: executionHash("turn1")}
	ctx := core.WithToolCallID(context.Background(), "call-1")
	for range 2 {
		res, err := r.Execute(ctx, json.RawMessage(`{"value":1}`), nil)
		if err != nil || len(res.Content) != 1 {
			t.Fatalf("replay failed: %v", err)
		}
	}
	if count != 1 {
		t.Fatalf("duplicate effect: %d", count)
	}
	if _, err := r.Execute(ctx, json.RawMessage(`{"value":2}`), nil); err == nil {
		t.Fatal("same identity accepted different arguments")
	}
	ctx = core.WithToolCallID(context.Background(), "call-2")
	if _, err := r.Execute(ctx, json.RawMessage(`{"value":1}`), nil); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal("intentional second invocation was suppressed")
	}
}

func TestCrashContractReceiptKilledHelper(t *testing.T) {
	root := os.Getenv("LLMGW_CONTRACT_RECEIPT_ROOT")
	if root == "" {
		return
	}
	tool := &receiptTestTool{run: func() {
		resp, err := http.Post(os.Getenv("LLMGW_CONTRACT_RECEIPT_URL"), "text/plain", nil)
		if err != nil {
			os.Exit(3)
		}
		_ = resp.Body.Close()
		p, _ := os.FindProcess(os.Getpid())
		_ = p.Kill()
		select {}
	}}
	r := &recordedTool{Tool: tool, root: root, sid: "s1", scope: executionHash("turn1")}
	_, _ = r.Execute(core.WithToolCallID(context.Background(), "call-1"), json.RawMessage(`{}`), nil)
	os.Exit(4)
}

func TestCrashContractLostResultDoesNotRepeatExternalEffect(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var effects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { effects.Add(1); w.WriteHeader(201) }))
	defer srv.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestCrashContractReceiptKilledHelper$")
	cmd.Env = append(os.Environ(), "LLMGW_CONTRACT_RECEIPT_ROOT="+root, "LLMGW_CONTRACT_RECEIPT_URL="+srv.URL)
	if err := cmd.Run(); err == nil {
		t.Fatal("fixture did not crash")
	}
	if effects.Load() != 1 {
		t.Fatalf("fixture effects=%d", effects.Load())
	}
	for range 2 { // independent recovery owners, same on-disk evidence
		r := &recordedTool{Tool: &receiptTestTool{func() { effects.Add(1) }}, root: root, sid: "s1", scope: executionHash("turn1")}
		for _, id := range []string{"call-1", "model-retry-new-id"} {
			if _, err := r.Execute(core.WithToolCallID(context.Background(), id), json.RawMessage(`{}`), nil); err == nil {
				t.Fatal("unknown outcome was retried")
			}
		}
	}
	if effects.Load() != 1 {
		t.Fatal("duplicate remote effect after recovery")
	}
	r := &recordedTool{Tool: &receiptTestTool{func() { effects.Add(1) }}, root: root, sid: "s1", scope: executionHash("explicit-new-turn")}
	if _, err := r.Execute(core.WithToolCallID(context.Background(), "call-1"), json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if effects.Load() != 2 {
		t.Fatal("new explicit intent could not execute")
	}
}

func TestCrashContractReceiptRecoversRunnerAndRepairsOutput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := executionHash("turn1")
	id := scope + "_" + executionHash("lost-call")
	path := executionReceiptPath(root, "s1", id)
	fingerprint := executionHash("write\x00\x00{}")
	rec := executionReceipt{Version: 1, ID: id, Fingerprint: fingerprint, Phase: "prepared"}
	raw, _ := json.Marshal(rec)
	if err := durable.Write(path, raw); err != nil {
		t.Fatal(err)
	}
	source, output := filepath.Join(root, "source.log"), filepath.Join(root, "brain.log")
	if err := os.WriteFile(source, []byte("complete output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, []byte("torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := runner.WriteState(root, &runner.State{JobID: id, SessionID: "s1", Status: runner.StatusDone, ExitCode: &code, LogPath: source, BrainPath: output}); err != nil {
		t.Fatal(err)
	}
	count := 0
	for range 2 {
		r := &recordedTool{Tool: &receiptTestTool{func() { count++ }}, root: root, sid: "s1", scope: scope}
		for _, callID := range []string{"lost-call", "new-model-id"} {
			res, err := r.Execute(core.WithToolCallID(context.Background(), callID), json.RawMessage(`{}`), nil)
			if err != nil || res.IsError {
				t.Fatalf("recovery failed: %v", err)
			}
		}
	}
	if count != 0 {
		t.Fatal("recovery launched replacement work")
	}
	raw, err := os.ReadFile(output)
	if err != nil || string(raw) != "complete output" {
		t.Fatal("output was not repaired")
	}
}

type namedReceiptTestTool struct {
	name string
	exec func(ctx context.Context, args json.RawMessage) (core.ToolResult, error)
}

func (t *namedReceiptTestTool) Name() string            { return t.name }
func (t *namedReceiptTestTool) Description() string     { return "named test tool" }
func (t *namedReceiptTestTool) Schema() json.RawMessage { return json.RawMessage(`{}`) }
func (t *namedReceiptTestTool) Execute(ctx context.Context, args json.RawMessage, _ func(string)) (core.ToolResult, error) {
	return t.exec(ctx, args)
}

// TestToolReceiptChildHelper is a real subprocess fixture used to capture real
// OS PID + processutil.Identity for both genuinely exited and genuinely live
// processes across Windows and POSIX.
func TestToolReceiptChildHelper(t *testing.T) {
	mode := os.Getenv("LLMGW_RECEIPT_CHILD_MODE")
	if mode == "" {
		return
	}
	_, _ = os.Stdout.WriteString("ready\n")
	_, _ = io.ReadAll(os.Stdin)
	os.Exit(0)
}

func spawnReceiptChild(t *testing.T, waitForExit bool) (pid int, ident string, stop func()) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestToolReceiptChildHelper$")
	cmd.Env = append(os.Environ(), "LLMGW_RECEIPT_CHILD_MODE=gate")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- line
	}()
	select {
	case line := <-ready:
		if strings.TrimSpace(line) != "ready" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("unexpected helper output: %q", line)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("child helper did not become ready")
	}
	pid = cmd.Process.Pid
	ident, err = processutil.Identity(pid)
	if err != nil || ident == "" {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("failed to capture real child identity (pid=%d): %v", pid, err)
	}
	var once sync.Once
	stopFn := func() {
		once.Do(func() {
			_ = stdin.Close()
			done := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		})
	}
	if waitForExit {
		stopFn()
		waitFor(t, 5*time.Second, func() bool {
			return !processutil.Matches(pid, ident) && !processutil.Alive(pid)
		})
		return pid, ident, func() {}
	}
	t.Cleanup(stopFn)
	return pid, ident, stopFn
}

func seedRunnerArtifacts(t *testing.T, root, sid, jobID, disp string, st *runner.State) {
	t.Helper()
	if err := os.MkdirAll(runner.RunnersDir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runnerLaunchPath(root, jobID), []byte("claimed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st != nil {
		if err := runner.WriteState(root, st); err != nil {
			t.Fatal(err)
		}
	}
	if disp != "" {
		if err := runner.WriteDisposition(root, jobID, disp); err != nil {
			t.Fatal(err)
		}
	}
}

func assertLaunchDeletedFirst(t *testing.T, label string, deleted []string, jobID string) {
	t.Helper()
	launchIdx, stateIdx, dispIdx := -1, -1, -1
	for i, p := range deleted {
		base := filepath.Base(p)
		switch base {
		case jobID + ".launch":
			launchIdx = i
		case jobID + ".state.json":
			stateIdx = i
		case jobID + ".disposition":
			dispIdx = i
		}
	}
	if launchIdx < 0 || stateIdx < 0 || dispIdx < 0 {
		t.Fatalf("%s: expected all 3 runner files deleted, got %v", label, deleted)
	}
	if launchIdx > stateIdx || launchIdx > dispIdx {
		t.Fatalf("%s: .launch MUST be removed before .state.json and .disposition; order was %v", label, deleted)
	}
}

func TestToolReceiptDeletionOrderLaunchFirst(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	origRemove := removeRunnerFile
	removeRunnerFile = func(name string) error {
		mu.Lock()
		deleted = append(deleted, name)
		mu.Unlock()
		return origRemove(name)
	}
	t.Cleanup(func() { removeRunnerFile = origRemove })

	resetDeleted := func() {
		mu.Lock()
		deleted = nil
		mu.Unlock()
	}
	snapshotDeleted := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), deleted...)
	}

	// 1. bgSupervisor.cleanupRunnerIdentity
	root1, dataDir1 := runnerTestRoot(t)
	code := 0
	end := time.Now().UnixMilli()
	job1 := "job_cleanup_order_1"
	seedRunnerArtifacts(t, root1, "s1", job1, runner.DispBackground, &runner.State{
		JobID: job1, SessionID: "s1", Status: runner.StatusDone, ExitCode: &code, EndedAt: &end, OutputReady: true,
	})
	b1 := newBGSupervisor(dataDir1)
	resetDeleted()
	b1.cleanupRunnerIdentity(job1)
	assertLaunchDeletedFirst(t, "bgSupervisor.cleanupRunnerIdentity", snapshotDeleted(), job1)

	// 2. bgSupervisor.gcRunners
	root2, dataDir2 := runnerTestRoot(t)
	oldEnd := time.Now().Add(-2 * time.Hour).UnixMilli()
	job2 := "job_gc_order_2"
	seedRunnerArtifacts(t, root2, "s1", job2, runner.DispInline, &runner.State{
		JobID: job2, SessionID: "s1", Status: runner.StatusDone, ExitCode: &code, EndedAt: &oldEnd, OutputReady: true,
	})
	b2 := newBGSupervisor(dataDir2)
	resetDeleted()
	b2.gcRunners(time.Now().UnixMilli())
	assertLaunchDeletedFirst(t, "bgSupervisor.gcRunners", snapshotDeleted(), job2)

	// 3. runner_client.go proc.Cleanup(true) on a real runner execution
	root3, dataDir3 := runnerTestRoot(t)
	proc := spawnTestRunner(t, root3, dataDir3, "echo launch-first")
	if err := proc.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := runner.WriteDisposition(root3, proc.JobID, runner.DispInline); err != nil {
		t.Fatal(err)
	}
	resetDeleted()
	proc.Cleanup(true)
	assertLaunchDeletedFirst(t, "runner_client proc.Cleanup", snapshotDeleted(), proc.JobID)
}

func TestToolReceiptTOCTOURetirementRaceReconciles(t *testing.T) {
	t.Run("detached_bash_retires_between_stat_and_read", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-toctou-bg")
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(ctx context.Context, _ json.RawMessage) (core.ToolResult, error) {
					execID := core.ExecutionID(ctx)
					code := 0
					end := time.Now().UnixMilli()
					seedRunnerArtifacts(t, root, "s1", execID, runner.DispBackground, &runner.State{
						JobID: execID, SessionID: "s1", Status: runner.StatusDone, ExitCode: &code, EndedAt: &end, OutputReady: true,
					})
					return core.ToolResult{
						Content: []provider.Content{provider.TextBlock{Text: "Command moved to background."}},
						Details: map[string]any{"background_job_id": execID},
					}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}

		// Simulate bgSupervisor.cleanupRunnerIdentity retiring the job right
		// between os.Stat(.launch) and runner.ReadState(.state.json).
		prevHook := afterReceiptLaunchStat
		afterReceiptLaunchStat = func(jobID string) {
			removeRunnerIdentityFiles(root, jobID)
		}
		t.Cleanup(func() { afterReceiptLaunchStat = prevHook })

		res, err := bashTool.Execute(core.WithToolCallID(context.Background(), "call-bg-1"), json.RawMessage(`{"command":"sleep 10"}`), nil)
		if err != nil {
			t.Fatalf("TOCTOU clean retirement must not fail with unknownExecution: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected clean background placeholder result, got error: %+v", res)
		}

		// Verify receipt transitioned cleanly to "completed".
		id := scope + "_" + executionHash("call-bg-1")
		raw, err := os.ReadFile(executionReceiptPath(root, "s1", id))
		if err != nil {
			t.Fatal(err)
		}
		var rec executionReceipt
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Phase != "completed" {
			t.Fatalf("expected completed receipt, got phase=%q err=%v", rec.Phase, err)
		}

		// Verify subsequent mutating tool in the same turn is NOT blocked.
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-2"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("subsequent mutation blocked after TOCTOU retirement: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}
	})

	t.Run("detached_bash_mid_copy_output_not_ready_yet", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-toctou-midcopy")
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(ctx context.Context, _ json.RawMessage) (core.ToolResult, error) {
					execID := core.ExecutionID(ctx)
					code := 0
					end := time.Now().UnixMilli()
					// Runner wrote terminal StatusDone but is still mid-copy (OutputReady=false).
					seedRunnerArtifacts(t, root, "s1", execID, runner.DispBackground, &runner.State{
						JobID: execID, SessionID: "s1", Status: runner.StatusDone, ExitCode: &code, EndedAt: &end, OutputReady: false,
					})
					return core.ToolResult{
						Content: []provider.Content{provider.TextBlock{Text: "Command moved to background."}},
						Details: map[string]any{"background_job_id": execID},
					}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		if _, err := bashTool.Execute(core.WithToolCallID(context.Background(), "call-midcopy"), json.RawMessage(`{"command":"build"}`), nil); err != nil {
			t.Fatalf("detached background job mid-copy must not trigger unknownExecution: %v", err)
		}
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-next"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("subsequent mutation blocked: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}
	})

	t.Run("launch_present_without_state_still_fails_closed", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-launch-orphan")
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(ctx context.Context, _ json.RawMessage) (core.ToolResult, error) {
					execID := core.ExecutionID(ctx)
					// Only .launch exists; .state.json was never written.
					seedRunnerArtifacts(t, root, "s1", execID, "", nil)
					return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		if _, err := bashTool.Execute(core.WithToolCallID(context.Background(), "call-missing-state"), json.RawMessage(`{"command":"echo hi"}`), nil); err == nil {
			t.Fatal("expected unknownExecution when .launch remains on disk without .state.json")
		}
	})

	t.Run("detached_background_before_state_written_finalizes_without_lockout", func(t *testing.T) {
		for _, toolName := range []string{"bash", "run_code"} {
			toolName := toolName
			t.Run(toolName, func(t *testing.T) {
				root := t.TempDir()
				scope := executionHash("turn-detached-nostate-" + toolName)
				var bgExecID string
				runs := 0
				bgTool := &recordedTool{
					Tool: &namedReceiptTestTool{
						name: toolName,
						exec: func(ctx context.Context, _ json.RawMessage) (core.ToolResult, error) {
							runs++
							bgExecID = core.ExecutionID(ctx)
							// Simulate bash({background: true}) / detached run_code returning
							// immediately after creating .launch + .disposition=background,
							// BEFORE the newly spawned runner writes .state.json.
							seedRunnerArtifacts(t, root, "s1", bgExecID, runner.DispBackground, nil)
							return core.ToolResult{
								Content: []provider.Content{provider.TextBlock{Text: "Command moved to background (still running)."}},
								Details: map[string]any{"background_job_id": bgExecID},
							}, nil
						},
					},
					root: root, sid: "s1", scope: scope,
				}

				args := json.RawMessage(`{"command":"npm run dev","background":true}`)
				if toolName == "run_code" {
					args = json.RawMessage(`{"code":"setInterval(() => {}, 1000)","background":true}`)
				}
				res, err := bgTool.Execute(core.WithToolCallID(context.Background(), "call-bg-start"), args, nil)
				if err != nil {
					t.Fatalf("detached %s before .state.json written must not fail with unknownExecution: %v", toolName, err)
				}
				if res.IsError {
					t.Fatalf("expected non-error detached background placeholder, got %+v", res)
				}

				// Receipt MUST finalize cleanly to Phase="completed".
				recPath := executionReceiptPath(root, "s1", bgExecID)
				raw, err := os.ReadFile(recPath)
				if err != nil {
					t.Fatalf("read finalized receipt: %v", err)
				}
				var rec executionReceipt
				if err := json.Unmarshal(raw, &rec); err != nil || rec.Phase != "completed" || rec.Recovered {
					t.Fatalf("expected completed non-recovered receipt, got %+v (err=%v)", rec, err)
				}

				// Subsequent mutating tool in the same executionScope MUST succeed
				// immediately while .launch exists and .state.json is still absent.
				writes := 0
				writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
				if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-before-state"), json.RawMessage(`{"path":"app.ts"}`), nil); err != nil {
					t.Fatalf("subsequent mutation blocked while detached job had no .state.json yet: %v", err)
				}
				if writes != 1 {
					t.Fatalf("expected first write to run once, got %d", writes)
				}

				// Once the detached runner writes a live non-terminal .state.json,
				// further mutations and exact callID replays MUST stay unblocked.
				livePID, liveIdent, _ := spawnReceiptChild(t, false)
				if err := runner.WriteState(root, &runner.State{
					JobID:           bgExecID,
					SessionID:       "s1",
					Kind:            toolName,
					PID:             livePID,
					ProcessIdentity: liveIdent,
					StartedAt:       time.Now().UnixMilli(),
					Status:          runner.StatusRunning,
				}); err != nil {
					t.Fatalf("write live runner state: %v", err)
				}

				if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-while-running"), json.RawMessage(`{"path":"app2.ts"}`), nil); err != nil {
					t.Fatalf("subsequent mutation blocked while detached job was running: %v", err)
				}
				if writes != 2 {
					t.Fatalf("expected second write to run cleanly, got %d", writes)
				}

				// Replaying the original callID returns the cached placeholder without re-running.
				replayRes, err := bgTool.Execute(core.WithToolCallID(context.Background(), "call-bg-start"), args, nil)
				if err != nil || replayRes.IsError || runs != 1 {
					t.Fatalf("expected cached replay without re-running, got runs=%d res=%+v err=%v", runs, replayRes, err)
				}

				// Scope crash inspection must not flag a completed detached job as locked out.
				if info := inspectGoalScopeCrashLockout(root, "s1", scope); info.lockedOut {
					t.Fatalf("completed detached background job falsely flagged as crash lockout: %+v", info)
				}
			})
		}
	})

	t.Run("prepared_receipt_recovers_retired_runner_via_out_log", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-retired-outlog")
		id := scope + "_" + executionHash("retired-call")
		path := executionReceiptPath(root, "s1", id)
		bashArgs := json.RawMessage(`{"command":"echo done"}`)
		fp := executionHash("bash\x00\x00" + string(bashArgs))
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: fp, Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}
		// Both .launch and .state.json were retired, leaving only the GC-exempt out log.
		if err := os.MkdirAll(runner.OutDir(root), 0o700); err != nil {
			t.Fatal(err)
		}
		outLog := filepath.Join(runner.OutDir(root), runner.OutName("s1", id, time.Now().UnixMilli()))
		if err := os.WriteFile(outLog, []byte("done\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Subsequent unrelated mutation reconciles the retired receipt and executes!
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("retired runner receipt blocked subsequent mutation: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}

		// Retrying the exact same bash fingerprint replays the recovered receipt without re-running!
		bashRuns := 0
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(context.Context, json.RawMessage) (core.ToolResult, error) {
					bashRuns++
					return core.ToolResult{}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		res, err := bashTool.Execute(core.WithToolCallID(context.Background(), "retry-new-id"), bashArgs, nil)
		if err != nil {
			t.Fatalf("retry of retired runner failed: %v", err)
		}
		if bashRuns != 0 {
			t.Fatalf("retired runner retry re-executed command (%d times)", bashRuns)
		}
		if !strings.Contains(resultText(res), outLog) {
			t.Fatalf("expected recovered result to reference out log %s, got %q", outLog, resultText(res))
		}
	})
}

func TestToolReceiptDeadInlineRunnerReconciles(t *testing.T) {
	t.Parallel()
	t.Run("resolve_reconciles_dead_inline_runner_and_unblocks_mutations", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-dead-inline")
		id := scope + "_" + executionHash("dead-inline-call")
		path := executionReceiptPath(root, "s1", id)
		bashArgs := json.RawMessage(`{"command":"env-probe"}`)
		fp := executionHash("bash\x00\x00" + string(bashArgs))
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: fp, Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}

		deadPID, deadIdent, _ := spawnReceiptChild(t, true)
		outLog := filepath.Join(runner.OutDir(root), runner.OutName("s1", id, time.Now().UnixMilli()))
		brainLog := filepath.Join(root, "brain", "s1", "bg_bash__"+id+".log")
		if err := os.MkdirAll(filepath.Dir(outLog), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outLog, []byte("partial stdout before abnormal exit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
			JobID:           id,
			SessionID:       "s1",
			Kind:            "bash",
			PID:             deadPID,
			ProcessIdentity: deadIdent,
			StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
			LogPath:         outLog,
			BrainPath:       brainLog,
			Status:          runner.StatusRunning,
		})

		// A DIFFERENT mutating tool (e.g. write REPORT.md) must reconcile the
		// dead inline runner out of "prepared" and execute cleanly.
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-report"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("dead inline runner bricked subsequent mutating tool: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}

		// Old receipt must now be completed + recovered, stale runner files removed, partial log copied.
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rec executionReceipt
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Phase != "completed" || !rec.Recovered {
			t.Fatalf("expected completed recovered receipt, got %+v (err=%v)", rec, err)
		}
		for _, stale := range []string{runnerLaunchPath(root, id), runner.StatePath(root, id), runner.DispositionPath(root, id)} {
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Fatalf("expected stale dead inline runner file %s to be cleaned up", stale)
			}
		}
		if b, err := os.ReadFile(brainLog); err != nil || !strings.Contains(string(b), "partial stdout") {
			t.Fatalf("expected partial log copied to brainLog, got %q (err=%v)", b, err)
		}

		// Exact retry of the crashed bash command (same callID OR new callID)
		// must replay the error recovery result and NEVER duplicate execution.
		bashRuns := 0
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(context.Context, json.RawMessage) (core.ToolResult, error) {
					bashRuns++
					return core.ToolResult{}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		for _, cid := range []string{"dead-inline-call", "retry-with-new-id"} {
			res, err := bashTool.Execute(core.WithToolCallID(context.Background(), cid), bashArgs, nil)
			if err != nil {
				t.Fatalf("retry %s returned unexpected error: %v", cid, err)
			}
			if !res.IsError || !strings.Contains(resultText(res), "exited abnormally") {
				t.Fatalf("retry %s expected abnormal-exit recovery result, got isError=%v text=%q", cid, res.IsError, resultText(res))
			}
		}
		if bashRuns != 0 {
			t.Fatalf("retry re-executed crashed bash command %d times", bashRuns)
		}
	})

	t.Run("dead_inline_runner_missing_identity_falls_back_to_alive", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-dead-noident")
		id := scope + "_" + executionHash("dead-noident")
		path := executionReceiptPath(root, "s1", id)
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: executionHash("bash\x00\x00{}"), Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}
		deadPID, _, _ := spawnReceiptChild(t, true)
		seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
			JobID:           id,
			SessionID:       "s1",
			Kind:            "bash",
			PID:             deadPID,
			ProcessIdentity: "", // missing identity -> falls back to processutil.Alive
			StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
			Status:          runner.StatusRunning,
		})

		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"ok.txt"}`), nil); err != nil {
			t.Fatalf("dead inline runner without ProcessIdentity blocked mutation: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}
	})

	t.Run("dead_background_runner_marks_state_terminal_and_unblocks", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-dead-bg")
		id := scope + "_" + executionHash("dead-bg-call")
		path := executionReceiptPath(root, "s1", id)
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: executionHash("bash\x00\x00{}"), Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}
		deadPID, deadIdent, _ := spawnReceiptChild(t, true)
		seedRunnerArtifacts(t, root, "s1", id, runner.DispBackground, &runner.State{
			JobID:           id,
			SessionID:       "s1",
			Kind:            "bash",
			PID:             deadPID,
			ProcessIdentity: deadIdent,
			StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
			Status:          runner.StatusRunning,
		})

		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("dead background runner blocked mutation: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}
		st, err := runner.ReadState(runner.StatePath(root, id))
		if err != nil {
			t.Fatalf("background state.json must remain for supervisor notice delivery: %v", err)
		}
		if !st.Terminal() || st.Status != runner.StatusKilled || !st.OutcomeUnknown {
			t.Fatalf("expected background state marked terminal killed + OutcomeUnknown, got %+v", st)
		}
	})

	t.Run("post_exec_dead_inline_runner_reconciles_immediately", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-postexec-dead")
		deadPID, deadIdent, _ := spawnReceiptChild(t, true)
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(ctx context.Context, _ json.RawMessage) (core.ToolResult, error) {
					execID := core.ExecutionID(ctx)
					seedRunnerArtifacts(t, root, "s1", execID, runner.DispInline, &runner.State{
						JobID:           execID,
						SessionID:       "s1",
						Kind:            "bash",
						PID:             deadPID,
						ProcessIdentity: deadIdent,
						StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
						Status:          runner.StatusRunning,
					})
					return core.ToolResult{IsError: true, Content: []provider.Content{provider.TextBlock{Text: "exit 75"}}}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		res, err := bashTool.Execute(core.WithToolCallID(context.Background(), "call-crashed-inline"), json.RawMessage(`{"command":"bad"}`), nil)
		if err != nil {
			t.Fatalf("post-exec dead inline runner must reconcile cleanly instead of unknownExecution lockout: %v", err)
		}
		if !res.IsError || !strings.Contains(resultText(res), "exited abnormally") {
			t.Fatalf("expected abnormal-exit error result, got isError=%v text=%q", res.IsError, resultText(res))
		}
		// Subsequent mutating tool in the same turn must succeed immediately.
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-after"), json.RawMessage(`{"path":"REPORT.md"}`), nil); err != nil {
			t.Fatalf("subsequent mutation blocked after post-exec dead inline runner: %v", err)
		}
		if writes != 1 {
			t.Fatalf("expected write to run once, got %d", writes)
		}
	})
}

func TestToolReceiptLiveRunnerStillBlocks(t *testing.T) {
	t.Parallel()
	t.Run("live_runner_with_identity_blocks_concurrent_mutations", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-live-ident")
		id := scope + "_" + executionHash("live-call")
		path := executionReceiptPath(root, "s1", id)
		bashArgs := json.RawMessage(`{"command":"long-job"}`)
		fp := executionHash("bash\x00\x00" + string(bashArgs))
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: fp, Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}

		livePID, liveIdent, _ := spawnReceiptChild(t, false)
		brainLog := filepath.Join(root, "brain", "s1", "bg_bash__"+id+".log")
		seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
			JobID:           id,
			SessionID:       "s1",
			Kind:            "bash",
			PID:             livePID,
			ProcessIdentity: liveIdent,
			StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
			BrainPath:       brainLog,
			Status:          runner.StatusRunning,
		})

		// Conflicting mutating tool MUST be blocked while runner is genuinely live.
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		_, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write-conflict"), json.RawMessage(`{"path":"REPORT.md"}`), nil)
		if err == nil || !strings.Contains(err.Error(), "already running or awaiting recovery") {
			t.Fatalf("expected live runner to block conflicting mutation, got err=%v", err)
		}
		if writes != 0 {
			t.Fatalf("conflicting write executed while live runner was running: %d", writes)
		}

		// Same-fingerprint retry (same callID and new callID) MUST also be blocked.
		bashRuns := 0
		bashTool := &recordedTool{
			Tool: &namedReceiptTestTool{
				name: "bash",
				exec: func(context.Context, json.RawMessage) (core.ToolResult, error) {
					bashRuns++
					return core.ToolResult{}, nil
				},
			},
			root: root, sid: "s1", scope: scope,
		}
		for _, cid := range []string{"live-call", "live-retry-new-id"} {
			if _, err := bashTool.Execute(core.WithToolCallID(context.Background(), cid), bashArgs, nil); err == nil || !strings.Contains(err.Error(), "already running or awaiting recovery") {
				t.Fatalf("retry %s: expected live runner block, got err=%v", cid, err)
			}
		}
		if bashRuns != 0 {
			t.Fatalf("live runner was duplicated %d times", bashRuns)
		}

		// Receipt must still be "prepared" and .launch/.state.json intact.
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rec executionReceipt
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Phase != "prepared" {
			t.Fatalf("live runner receipt must stay prepared, got %+v", rec)
		}
		if _, err := os.Stat(runnerLaunchPath(root, id)); err != nil {
			t.Fatalf("live runner .launch was deleted: %v", err)
		}
		if _, err := os.Stat(runner.StatePath(root, id)); err != nil {
			t.Fatalf("live runner .state.json was deleted: %v", err)
		}
	})

	t.Run("live_runner_without_identity_still_blocks_via_alive", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-live-noident")
		id := scope + "_" + executionHash("live-noident")
		path := executionReceiptPath(root, "s1", id)
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: executionHash("bash\x00\x00{}"), Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}
		livePID, _, _ := spawnReceiptChild(t, false)
		seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
			JobID:           id,
			SessionID:       "s1",
			Kind:            "bash",
			PID:             livePID,
			ProcessIdentity: "",
			StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
			Status:          runner.StatusRunning,
		})
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"x"}`), nil); err == nil || !strings.Contains(err.Error(), "already running or awaiting recovery") {
			t.Fatalf("expected live runner without identity to block via Alive(), got err=%v", err)
		}
		if writes != 0 {
			t.Fatalf("write executed despite live runner: %d", writes)
		}
	})

	t.Run("zero_pid_non_terminal_still_blocks", func(t *testing.T) {
		root := t.TempDir()
		scope := executionHash("turn-zero-pid")
		id := scope + "_" + executionHash("zero-pid")
		path := executionReceiptPath(root, "s1", id)
		rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: executionHash("bash\x00\x00{}"), Phase: "prepared"})
		if err := durable.Write(path, rawRec); err != nil {
			t.Fatal(err)
		}
		seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
			JobID:     id,
			SessionID: "s1",
			Kind:      "bash",
			PID:       0,
			Status:    runner.StatusRunning,
		})
		writes := 0
		writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
		if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"x"}`), nil); err == nil || !strings.Contains(err.Error(), "already running or awaiting recovery") {
			t.Fatalf("expected PID=0 non-terminal state to conservatively block, got err=%v", err)
		}
		if writes != 0 {
			t.Fatalf("write executed despite zero-pid non-terminal state: %d", writes)
		}
	})
}

func TestToolReceiptReadOnlyRunCodeBypassesOutcomeUnknownLockout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "probe.txt"), []byte("hello-readonly-ptc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scope := executionHash("turn-f6-lockout")
	id := scope + "_" + executionHash("crashed-bash-call")
	path := executionReceiptPath(root, "s1", id)
	rawRec, _ := json.Marshal(executionReceipt{Version: 1, ID: id, Fingerprint: executionHash("bash\x00\x00{}"), Phase: "prepared"})
	if err := durable.Write(path, rawRec); err != nil {
		t.Fatal(err)
	}
	code := -1
	end := time.Now().UnixMilli()
	seedRunnerArtifacts(t, root, "s1", id, runner.DispInline, &runner.State{
		JobID:          id,
		SessionID:      "s1",
		Kind:           "bash",
		Status:         runner.StatusKilled,
		ExitCode:       &code,
		EndedAt:        &end,
		OutcomeUnknown: true,
	})

	// 1. Mutating tools (write + non-readonly run_code) MUST remain locked out.
	writes := 0
	writeTool := &recordedTool{Tool: &receiptTestTool{func() { writes++ }}, root: root, sid: "s1", scope: scope}
	if _, err := writeTool.Execute(core.WithToolCallID(context.Background(), "call-write"), json.RawMessage(`{"path":"x.txt"}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("expected write to remain locked out by OutcomeUnknown receipt, got err=%v", err)
	}
	if writes != 0 {
		t.Fatalf("write must not execute under OutcomeUnknown lockout, ran %d times", writes)
	}

	mutatingRuns := 0
	stubRunCode := &recordedTool{
		Tool: &namedReceiptTestTool{
			name: "run_code",
			exec: func(_ context.Context, _ json.RawMessage) (core.ToolResult, error) {
				mutatingRuns++
				return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
			},
		},
		root: root, sid: "s1", scope: scope,
	}
	if _, err := stubRunCode.Execute(core.WithToolCallID(context.Background(), "call-mut-js"), json.RawMessage(`{"code":"console.log(1)"}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("expected non-readonly run_code to remain locked out, got err=%v", err)
	}
	if mutatingRuns != 0 {
		t.Fatalf("non-readonly run_code must not execute under lockout, ran %d times", mutatingRuns)
	}
	// Duplicate/case-colliding readonly keys must fail closed (never bypass lockout).
	if _, err := stubRunCode.Execute(core.WithToolCallID(context.Background(), "call-collide-js"), json.RawMessage(`{"code":"console.log(1)","readonly":true,"ReadOnly":false}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("expected case-colliding readonly key to fail closed under lockout, got err=%v", err)
	}

	// 2. run_code({readonly: true}) and legacy exec_script({readonly: true}) MUST bypass lockout.
	res, err := stubRunCode.Execute(core.WithToolCallID(context.Background(), "call-ro-js"), json.RawMessage(`{"code":"return 42;","readonly":true}`), nil)
	if err != nil || resultText(res) != "ok" {
		t.Fatalf("run_code({readonly:true}) must NOT be locked out by OutcomeUnknown receipt: res=%+v err=%v", res, err)
	}
	if mutatingRuns != 1 {
		t.Fatalf("expected readonly run_code to execute once, got %d", mutatingRuns)
	}

	legacyRuns := 0
	legacyExecScript := &recordedTool{
		Tool: &namedReceiptTestTool{
			name: "exec_script",
			exec: func(_ context.Context, _ json.RawMessage) (core.ToolResult, error) {
				legacyRuns++
				return core.ToolResult{Content: []provider.Content{provider.TextBlock{Text: "legacy-ok"}}}, nil
			},
		},
		root: root, sid: "s1", scope: scope,
	}
	if res, err := legacyExecScript.Execute(core.WithToolCallID(context.Background(), "call-ro-legacy"), json.RawMessage(`{"code":"return 1;","readonly":true}`), nil); err != nil || resultText(res) != "legacy-ok" || legacyRuns != 1 {
		t.Fatalf("legacy exec_script({readonly:true}) must NOT be locked out: res=%+v err=%v runs=%d", res, err, legacyRuns)
	}

	// 3. Real *tools.ExecScriptTool with readonly:true executes in-process PTC cleanly despite OutcomeUnknown lockout.
	realPTC := &recordedTool{
		Tool: &tools.ExecScriptTool{
			CWD:     workDir,
			Sandbox: tools.NewSandbox(workDir),
		},
		root: root, sid: "s1", scope: scope, cwd: workDir,
	}
	ptcRes, err := realPTC.Execute(core.WithToolCallID(context.Background(), "call-real-ptc"), json.RawMessage(`{"code":"return tools.read('probe.txt').trim();","readonly":true}`), nil)
	if err != nil || ptcRes.IsError || !strings.Contains(resultText(ptcRes), "hello-readonly-ptc") {
		t.Fatalf("real ExecScriptTool({readonly:true}) failed under OutcomeUnknown lockout: res=%+v err=%v", ptcRes, err)
	}
	// Non-readonly call on real ExecScriptTool (uses Node/OS API) MUST still be locked out!
	if _, err := realPTC.Execute(core.WithToolCallID(context.Background(), "call-real-mut"), json.RawMessage(`{"code":"import fs from 'node:fs'; fs.writeFileSync('x','1');"}`), nil); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("real mutating ExecScriptTool call must still be locked out, got err=%v", err)
	}
}

func TestRunnerAdoptF6CopiesPartialLogToBrain(t *testing.T) {
	t.Parallel()
	root, dataDir := runnerTestRoot(t)
	deadPID, deadIdent, _ := spawnReceiptChild(t, true)

	jobID := "scope1234567890ab_call1234567890ab"
	outLog := filepath.Join(runner.OutDir(root), runner.OutName("sess1", jobID, time.Now().UnixMilli()))
	brainLog := filepath.Join(dataDir, "brain", "sess1", "bg_bash__"+jobID+".log")
	if err := os.MkdirAll(filepath.Dir(outLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outLog, []byte("partial stdout before crash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedRunnerArtifacts(t, root, "sess1", jobID, runner.DispInline, &runner.State{
		JobID:           jobID,
		SessionID:       "sess1",
		Kind:            "bash",
		PID:             deadPID,
		ProcessIdentity: deadIdent,
		StartedAt:       time.Now().Add(-5 * time.Second).UnixMilli(),
		LogPath:         outLog,
		BrainPath:       brainLog,
		Status:          runner.StatusRunning,
	})

	b := newBGSupervisor(dataDir)
	b.adoptRunners()

	st, err := runner.ReadState(runner.StatePath(root, jobID))
	if err != nil {
		t.Fatalf("read F6 state: %v", err)
	}
	if st.Status != runner.StatusKilled || !st.OutcomeUnknown || !st.OutputReady {
		t.Fatalf("expected F6 killed + OutcomeUnknown + OutputReady, got %+v", st)
	}
	got, err := os.ReadFile(brainLog)
	if err != nil || string(got) != "partial stdout before crash\n" {
		t.Fatalf("expected partial log copied to BrainPath %s, got %q (err=%v)", brainLog, string(got), err)
	}
	// Inline disposition must still stay silent (no background wake-up notice).
	if n := b.notices[jobID]; n != nil {
		t.Fatalf("dead inline runner must not emit background notice: %+v", n)
	}
}
