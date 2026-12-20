package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

type ExecScriptArgs struct {
	// Code is the JavaScript snippet to execute in the Node.js runtime (or
	// in-process read-only programmatic mode when using `tools.*` / `readonly: true`).
	Code string `json:"code"`
	// Summary is an optional brief 2-5 word noun phrase describing the script task.
	// Auto-derived from code when omitted.
	Summary string `json:"summary,omitempty"`
	// Description is accepted as a fallback alias for Summary when callers pass
	// `description` instead of `summary`.
	Description string `json:"description,omitempty"`
	// ReadOnly forces execution in the fast in-process read-only JavaScript
	// sandbox exposing the `tools` global (`tools.read`, `tools.search`,
	// `tools.glob`, `tools.inspect`, `tools.session_history`) with zero OS/shell access.
	ReadOnly bool `json:"readonly,omitempty"`
	// Background detaches a long-running script (e.g. a dev server) to a
	// background job immediately instead of waiting for AutoBackgroundAfter.
	Background bool `json:"background,omitempty"`
	// Stdin feeds text into the process standard input.
	Stdin string `json:"stdin,omitempty"`
	// Env adds extra environment variables (SANDBOX-safe keys only).
	Env map[string]string `json:"env,omitempty"`
	// Workdir overrides the run directory.
	Workdir string `json:"work_dir,omitempty"`
}

// ExecScriptTool executes JavaScript code in the daemon's Node.js runtime with
// the built-in global $ shell helper, or in fast in-process read-only
// programmatic mode exposing the `tools` global (`tools.read`/`search`/`glob`/
// `inspect`/`session_history`). Like BashTool it is a command-execution tool:
// the frontend renders it as a terminal card, it participates in approval
// review, and the sandbox permission prompt covers it. There is deliberately NO
// timeout parameter: like bash, a run still going after AutoBackgroundAfter
// detaches into a background job.
type ExecScriptTool struct {
	// Starter launches the script. Nil = direct local execution; the
	// daemon injects the runner-backed starter (crash-only tasks).
	Starter Starter
	CWD     string
	Sandbox *Sandbox
	// Slow detaches long-running executions into a background job. Nil =
	// legacy behavior (block until the script ends).
	Slow   SlowHook
	LogDir string
	// BrainDir is the optional per-session scratch directory. When set,
	// foreground synchronous outputs exceeding 20KB spill losslessly to
	// <BrainDir>/tool-<callID>.log while returning a compact inline preview.
	BrainDir string
	// FileTracker optionally records files read during in-process PTC calls.
	FileTracker *FileTracker
	// PTC configures the in-process read-only programmatic tool-calling engine.
	// When nil, default read-only tools are built lazily from CWD/Sandbox/BrainDir.
	PTC *PTCOptions
	// ReadOnlyMode forces every run_code call on this tool instance through
	// the in-process read-only PTC engine (e.g. in Plan mode).
	ReadOnlyMode bool
}

func (t *ExecScriptTool) Name() string { return "run_code" }

func (t *ExecScriptTool) Description() string {
	dur := humanDuration(AutoBackgroundAfter)
	return fmt.Sprintf("Execute JavaScript (`code`) in Node.js (supports ES module `import`, CommonJS `require`, and top-level `await`), with optional `summary`, `readonly`, `background`, `stdin`, `env`, and `work_dir`. "+
		"Tip: one `run_code` call (`readonly: true` PTC or full JS) beats 10 serial `bash`/`read` steps when auditing, filtering, or transforming across many files. "+
		"For fast multi-file read/search/audit scripts, pass `readonly: true` or use the built-in `tools` global (`tools.read`, `tools.search`, `tools.glob`, `tools.inspect`, `tools.session_history`, plus `print(...)`/`console.log(...)` and `return value`): read-only `tools.*` scripts run in-process with zero subprocess overhead and no OS/shell access. "+
		"Return types: `tools.read`, `tools.search`, `tools.glob`, `tools.inspect`, and `tools.session_history` ALL return plain strings (NOT JS arrays — e.g. `tools.glob(\"**/*\").trim().split(\"\\n\").filter(Boolean)`). "+
		"In full Node.js mode, a global `$` shell helper is built in: ``await $`cmd` `` (with `.text()`, `.json()`, `.lines()`, `.nothrow()`, `.cwd(dir)`, `.env(vars)`, `.stdin(input)`) and `$.sync(\"cmd\")`. "+
		"High-performance C-accelerated libraries are built in via `import`/`require` (and as frozen globals in `readonly: true` mode): `mnemonist` (data structures: Heap, LRUCache, BitSet, BloomFilter, Trie, KDTree, StaticIntervalTree, SuffixArray, SymSpell, BKTree, VPTree, SparseSet, StaticDisjointSet, etc.), `graphology` + `graphology-library` + standalone `graphology-*` (graphs, PageRank, Brandes betweenness, closeness, HITS, Louvain, ForceAtlas2, Force, Noverlap, GEXF/GraphML, shortest-path, traversal), `talisman` (NLP/string/vector metrics, phonetics, stemmers, tokenizers, clustering, RAKE, CRC32), `obliterator` (lazy iterators/combinatorics), and `pandemonium` (fast PRNG/sampling/shuffling); load their skills via `use_skill` for API references. "+
		"Returns stdout and stderr, truncated to last 2000 lines or 50KB (whichever is hit first); a non-zero exit code is reported in the output without failing the tool call. "+
		"There is no timeout: if the script still runs after %s it automatically moves to the background (you are notified with a job id; read the output with bg_check, wait with bg_await, stop it with bg_cancel). "+
		"Child processes spawned with `&` or `detached: true` are terminated by runner KillTree when the script exits. "+
		"To keep a dev server running, pass `background: true` for instant backgrounding or launch it directly in the foreground (it auto-backgrounds cleanly after %s so you can test against it and stop it later with bg_cancel), or supervise the server and test run together in a single foreground script.", dur, dur)
}

const execScriptSchema = `{"type":"object","properties":{"code":{"type":"string","description":"JavaScript code to execute. Tip: one run_code call (readonly: true PTC or full JS) beats 10 serial bash/read steps for multi-file audits or batch processing. In-process read-only mode exposes the 'tools' global (tools.read, tools.search, tools.glob, tools.inspect, tools.session_history — all returning plain strings, not JS arrays, e.g. tools.glob(\"**/*\").trim().split(\"\\n\").filter(Boolean)) plus frozen C-accelerated globals: 'mnemonist', 'graphology' (Graph classes + full graphology-library), 'talisman', 'obliterator', and 'pandemonium'. Full Node.js mode supports ES import, CommonJS require (including built-in 'mnemonist', 'graphology', 'graphology-library', 'graphology-*', 'talisman', 'obliterator', 'pandemonium' and their subpaths), top-level await, and the global $ shell helper."},"summary":{"type":"string","description":"Optional brief 2-5 word noun phrase describing the script task (auto-derived from code if omitted). Examples: 'JSON data parsing', 'API response check', 'Package build', 'Dev server startup'."},"readonly":{"type":"boolean","description":"When true, runs in-process in read-only programmatic mode with the 'tools' global (tools.read, tools.search, tools.glob, tools.inspect, tools.session_history — all returning plain strings, not JS arrays) and frozen C-accelerated globals ('mnemonist', 'graphology', 'talisman', 'obliterator', 'pandemonium'), with no OS/shell access."},"background":{"type":"boolean","description":"When true, detaches a long-running script (such as a dev server) into a background job immediately instead of waiting for auto-backgrounding."},"stdin":{"type":"string","description":"Text piped to process.stdin."},"env":{"type":"object","additionalProperties":{"type":"string"},"description":"Extra environment variables."},"work_dir":{"type":"string","description":"Working directory (defaults to the current working directory)."}},"required":["code"]}`

func (t *ExecScriptTool) Schema() json.RawMessage { return json.RawMessage(execScriptSchema) }

func (t *ExecScriptTool) ToolConcurrencyClass(raw json.RawMessage) string {
	var a ExecScriptArgs
	if err := unmarshalToolArgsNoRequired(t.Name(), raw, &a); err != nil {
		return "exclusive"
	}
	if t.shouldRoutePTC(a) {
		return "read"
	}
	return "exclusive"
}

func (t *ExecScriptTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var a ExecScriptArgs
	if err := unmarshalToolArgs(t.Name(), t.Schema(), raw, &a); err != nil {
		return core.ToolResult{}, err
	}
	code := strings.TrimSpace(a.Code)
	if code == "" {
		return core.ToolResult{}, requiredFieldErr("run_code: `code` is required", t.Schema())
	}
	if t.ReadOnlyMode {
		if a.Background {
			return core.ToolResult{}, fmt.Errorf("run_code: background execution is disabled in read-only mode")
		}
		if codeUsesOSOrNodeGlobals(code) {
			return core.ToolResult{}, fmt.Errorf("run_code: OS/shell APIs ($, require, import, fs, process, fetch) are disabled in read-only mode; use the built-in tools global (tools.read, tools.search, tools.glob, tools.inspect, tools.session_history)")
		}
	}
	isPTC := t.shouldRoutePTC(a)
	summary := normalizeTaskSummary(a.Summary)
	if summary == "" {
		summary = normalizeTaskSummary(a.Description)
	}
	if summary == "" {
		summary = deriveScriptSummary(code, isPTC)
	}

	// Resolve the working directory: session CWD by default, jailed when locked.
	dir := t.CWD
	if w := strings.TrimSpace(a.Workdir); w != "" {
		dir = resolvePath(t.CWD, w)
		if t.Sandbox != nil {
			if err := t.Sandbox.CheckPath(dir); err != nil {
				return core.ToolResult{}, fmt.Errorf("run_code: invalid work_dir: %v", err)
			}
			if err := t.Sandbox.CheckReadPath(dir); err != nil {
				return core.ToolResult{}, fmt.Errorf("run_code: invalid work_dir: %v", err)
			}
		}
	}

	if isPTC {
		return t.executePTC(ctx, a, dir, progress)
	}

	if t.Sandbox != nil {
		if err := t.Sandbox.CheckExecScript(code); err != nil {
			return core.ToolResult{}, err
		}
		if err := t.Sandbox.CheckExecScriptPermission(); err != nil {
			return core.ToolResult{}, err
		}
	}

	// The clipped script preview is kept to 300 chars (+ …) so state.json
	// and UI rows stay compact regardless of script length.
	cmdPreview := ClipLabel(code)
	exePath, _ := os.Executable()
	if exePath == "" {
		exePath = "indirect-code"
	}
	sh := currentShell()

	var jailRoots []string
	var readOnlyRoots []string
	var fsReadRoots []string
	var fsWriteRoots []string
	var netAllow []string
	var jailSpec *RuntimeJailSpec
	var sbApprover MidExecApprover
	var sbOnWait func(bool)
	if t.Sandbox != nil {
		jailRoots = t.Sandbox.JailRoots()
		readOnlyRoots = t.Sandbox.ReadOnlyRoots()
		fsReadRoots = t.Sandbox.FSReadScopes()
		fsWriteRoots = t.Sandbox.FSWriteScopes()
		netAllow = t.Sandbox.NetAllowScopes()
		jailSpec = t.Sandbox.BuildRuntimeJail(t.BrainDir)
		sbApprover, sbOnWait = t.Sandbox.MidExecHooks()
	}

	// Detach the process lifetime from the turn: once the execution
	// outlives AutoBackgroundAfter it becomes a background job and the
	// turn ending must not kill it — only an explicit stop does.
	noDedupe := a.Stdin != "" || strings.TrimSpace(a.Workdir) != "" || len(a.Env) > 0
	bgCtx, bgCancel := context.WithCancel(context.WithoutCancel(ctx))
	start := time.Now()
	argv := []string{exePath}
	bgTimer := newPauseableTimer(AutoBackgroundAfter)
	defer bgTimer.Stop()
	scriptEnv := execScriptEnv(a.Env)
	if t.Sandbox != nil {
		if extraEnv := t.Sandbox.ExtraEnvCopy(); len(extraEnv) > 0 {
			scriptEnv = mergeExtraEnv(scriptEnv, extraEnv)
		}
	}
	proc, err := startWith(bgCtx, t.Starter, ExecSpec{
		JobID:         core.ExecutionID(ctx),
		Kind:          "run_code",
		Command:       cmdPreview,
		Label:         summary,
		Argv:          argv,
		CWD:           dir,
		Env:           scriptEnv,
		Stdin:         a.Stdin,
		Code:          a.Code,
		ShellPath:     sh.path,
		ShellFlag:     sh.flag,
		JailRoots:     jailRoots,
		ReadOnlyRoots: readOnlyRoots,
		FSReadRoots:   fsReadRoots,
		FSWriteRoots:  fsWriteRoots,
		NetAllow:      netAllow,
		Jail:          jailSpec,
		Approver:      sbApprover,
		OnApprovalWait: func(waiting bool) {
			bgTimer.SetWaiting(waiting)
			if sbOnWait != nil {
				sbOnWait(waiting)
			}
		},
		NoDedupe:    noDedupe,
		LogDir:      t.LogDir,
		SplitStderr: false,
	})
	if err != nil {
		bgCancel()
		return core.ToolResult{}, err
	}
	exited := proc.Exited
	var stdout bytes.Buffer
	var droppedBytes int64
	var droppedLines int
	var bufMu sync.Mutex
	var streamMu sync.Mutex
	var stream func(string)
	var detaching bool
	var preBuf []byte
	const preBufCap = 4 << 20
	var pumpWG sync.WaitGroup
	pump := func(pumpFn func(<-chan struct{}, func([]byte)), target *bytes.Buffer) {
		if pumpFn == nil {
			return // merged log (runner / direct): one pump feeds everything
		}
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			w := &cappedWriter{W: target, Mu: &bufMu, Max: 256 * 1024, Dropped: &droppedBytes, DroppedLines: &droppedLines}
			pumpFn(exited, func(chunk []byte) {
				_, _ = w.Write(chunk)
				streamMu.Lock()
				sink := stream
				isDetaching := detaching
				if sink == nil && t.Slow != nil {
					preBuf = append(preBuf, chunk...)
					if len(preBuf) > preBufCap {
						preBuf = preBuf[len(preBuf)-preBufCap:]
					}
				}
				streamMu.Unlock()
				if sink != nil {
					sink(string(chunk))
				} else if !isDetaching && progress != nil {
					progress(string(chunk))
				}
			})
		}()
	}
	pump(proc.Pump, &stdout)
	pump(proc.PumpErr, &stdout)
	type jsOutcome struct{ runErr error }
	doneCh := make(chan jsOutcome, 1)
	go func() {
		err := proc.Wait()
		pumpWG.Wait()
		doneCh <- jsOutcome{runErr: err}
	}()
	stop := func() { bgCancel(); proc.Stop() }
	cleanup := func(remove bool) { proc.Cleanup(remove); bgCancel() }
	markInline := func() error {
		if proc.Disposition != nil && proc.JobID != "" {
			return proc.Disposition(proc.JobID, DispInline)
		}
		return nil
	}
	finishSync := func(runErr, ctxErr error) (core.ToolResult, error) {
		var fullText string
		var hasFull bool
		if strings.TrimSpace(t.BrainDir) != "" {
			bufMu.Lock()
			inMem := stdout.String()
			dropped := droppedBytes
			bufMu.Unlock()
			if dropped > 0 && proc.LogPath != "" {
				if rawBytes, readErr := os.ReadFile(proc.LogPath); readErr == nil {
					fullText = strings.TrimSuffix(string(rawBytes), "\n")
					hasFull = len(fullText) > ArrivalSpillThresholdBytes
				}
			}
			if !hasFull {
				fullText = strings.TrimSuffix(inMem, "\n")
				hasFull = len(fullText) > ArrivalSpillThresholdBytes
			}
		}
		inlineErr := markInline()
		cleanup(true)
		if inlineErr != nil {
			return core.ToolResult{}, fmt.Errorf("could not persist inline outcome: %w", inlineErr)
		}
		res, err := finishExecScriptCommand(runErr, ctxErr, stdout, start, progress, droppedBytes, droppedLines)
		if err != nil || !hasFull {
			return res, err
		}
		if spillRes, ok := maybeSpillOutput(ctx, t.BrainDir, fullText); ok {
			res.Content = []provider.Content{provider.TextBlock{Text: spillRes.Preview}}
			res.Attrs = applySpillAttrs(res.Attrs, spillRes)
			det, ok := res.Details.(map[string]any)
			if !ok || det == nil {
				det = make(map[string]any)
			}
			cappedOut, _ := capToolDetailPreview(fullText, maxInlineToolDetailBytes)
			det["output"] = cappedOut
			det["full_output_path"] = spillRes.Path
			det["spill_path"] = spillRes.Path
			det["truncated"] = true
			res.Details = det
		}
		return res, nil
	}
	if a.Background && t.Slow != nil {
		select {
		case out := <-doneCh:
			return finishSync(out.runErr, nil)
		case <-ctx.Done():
			stop()
			out := <-doneCh
			return finishSync(out.runErr, ctx.Err())
		default:
		}
	} else {
		select {
		case out := <-doneCh:
			return finishSync(out.runErr, nil)
		case <-ctx.Done():
			stop()
			out := <-doneCh
			return finishSync(out.runErr, ctx.Err())
		case <-bgTimer.C():
			select {
			case out := <-doneCh:
				return finishSync(out.runErr, ctx.Err())
			case <-exited:
				out := <-doneCh
				return finishSync(out.runErr, ctx.Err())
			case <-ctx.Done():
				stop()
				out := <-doneCh
				return finishSync(out.runErr, ctx.Err())
			default:
			}
		}
	}
	if t.Slow == nil {
		select {
		case out := <-doneCh:
			return finishSync(out.runErr, nil)
		case <-ctx.Done():
			stop()
			out := <-doneCh
			return finishSync(out.runErr, ctx.Err())
		}
	}
	streamMu.Lock()
	detaching = true
	streamMu.Unlock()
	if proc.Disposition != nil && proc.JobID != "" {
		if err := proc.Disposition(proc.JobID, DispBackground); err != nil {
			stop()
			<-doneCh
			cleanup(false)
			return core.ToolResult{}, fmt.Errorf("could not persist background disposition; process stopped, inspect it with bg_check (job_id %q): %w", proc.JobID, err)
		}
	}
	jobID, fullLog, sink, deliver := t.Slow("run_code", code, BackgroundProcess{
		JobID:      proc.JobID,
		Label:      summary,
		PID:        proc.PID,
		LogPath:    proc.LogPath,
		BrainLog:   proc.BrainLog,
		StderrPath: proc.ErrLogPath,
		NoDedupe:   noDedupe,
		StartedAt:  start.UnixMilli(),
		Stop:       stop,
	})
	if jobID == "" {
		stop()
		<-doneCh
		_ = markInline()
		cleanup(true)
		return core.ToolResult{}, fmt.Errorf("could not register background job; process stopped (job_id %q)", proc.JobID)
	}
	streamMu.Lock()
	if len(preBuf) > 0 && sink != nil {
		sink(string(preBuf))
	}
	preBuf = nil
	stream = sink
	streamMu.Unlock()
	go func() {
		out := <-doneCh
		cleanup(false)
		res, _ := finishExecScriptCommand(out.runErr, nil, stdout, start, nil, droppedBytes, droppedLines)
		text := ""
		for _, c := range res.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				text = tb.Text
			}
		}
		det, ok := res.Details.(map[string]any)
		if !ok || det == nil {
			det = make(map[string]any)
			res.Details = det
		}
		det["background_job_id"] = jobID
		det["detached"] = true
		deliver(text, commandFailed(res.Attrs), commandExitCode(res.Attrs))
	}()
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: execScriptBackgroundNotice(jobID, summary, fullLog)}},
		Attrs: []core.Attr{
			{Key: "status", Value: "background"},
			{Key: "job_id", Value: jobID},
		},
		Details: map[string]any{"background_job_id": jobID},
	}, nil
}

func execScriptBackgroundNotice(jobID, label string, fullLog ...string) string {
	var b strings.Builder
	b.WriteString("Command moved to background (still running).\n")
	if len(fullLog) > 0 && fullLog[0] != "" {
		fmt.Fprintf(&b, "The complete output is saved to %s when the command finishes.\n", fullLog[0])
	}
	fmt.Fprintf(&b, "To read the output, call bg_check with job_id %q (paged log: tail by default, offset/limit for more).\n", jobID)
	fmt.Fprintf(&b, "To force-stop it early, call bg_cancel with job_id %q.\n", jobID)
	b.WriteString("You are woken automatically when the task finishes — its completion notice is delivered to you then.\n")
	b.WriteString("While waiting, call bg_await with waiting_for=<job_id> and a summary - it ends early the moment this task finishes. Do not use a shell sleep command to wait: inside a command it would detach into yet another background task and only add noise.")
	return b.String()
}

func finishExecScriptCommand(runErr error, ctxErr error, stdout bytes.Buffer, start time.Time, progress func(string), droppedBytes int64, droppedLines int) (core.ToolResult, error) {
	_ = progress
	duration := time.Since(start)
	dropped := droppedBytes

	// stdout and stderr are merged at the stream level, exactly like bash:
	// the body is ONLY the program's own bytes. No "[stderr]" marker — a
	// script that prints that literal string would be indistinguishable from
	// a system label. Collapse carriage-return progress bars ONLY on the
	// model-facing inline output (raw logs on disk stay lossless).
	text := strings.TrimSuffix(CollapseCarriageReturns(stdout.String()), "\n")
	truncation := truncateTail(text, defaultMaxLines, defaultMaxBytes)
	outputText := truncation.content
	wasTruncated := truncation.truncated || dropped > 0
	totalLines := truncation.totalLines + droppedLines
	if wasTruncated && totalLines < 1 {
		totalLines = 1
	}
	var attrs []core.Attr
	if outputText == "" {
		attrs = append(attrs, core.Attr{Key: "info", Value: "no output"})
	}
	if wasTruncated {
		attrs = append(attrs, core.Attr{Key: "truncated", Value: "true"})
		startLine := totalLines - truncation.outputLines + 1
		if startLine < 1 {
			startLine = 1
		}
		if startLine > totalLines {
			startLine = totalLines
		}
		endLine := totalLines
		attrs = append(attrs, core.Attr{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLine, endLine, totalLines)})
		if dropped > 0 {
			attrs = append(attrs, core.Attr{Key: "dropped_bytes", Value: fmt.Sprintf("%d", dropped)})
		}
	}
	// Command outcome is a FACT (attr), not an error: a non-zero exit is
	// type="ok" exit="N". Only tool misuse is type="error".
	type exitCodeCarrier interface {
		ExitCode() int
	}
	if ctxErr != nil {
		attrs = append(attrs, core.Attr{Key: "status", Value: "aborted"})
	} else if runErr != nil {
		var ec exitCodeCarrier
		if errors.As(runErr, &ec) {
			attrs = append(attrs, core.Attr{Key: "exit", Value: fmt.Sprintf("%d", ec.ExitCode())})
		} else {
			attrs = append(attrs, core.Attr{Key: "status", Value: "failed"})
			attrs = append(attrs, core.Attr{Key: "error", Value: runErr.Error()})
		}
	} else {
		attrs = append(attrs, core.Attr{Key: "exit", Value: "0"})
	}
	attrs = append(attrs, core.Attr{Key: "duration", Value: humanDuration(duration)})

	var details any
	if wasTruncated {
		startLine := totalLines - truncation.outputLines + 1
		if startLine < 1 {
			startLine = 1
		}
		if startLine > totalLines {
			startLine = totalLines
		}
		det := map[string]any{
			"truncated": true,
			"page":      fmt.Sprintf("%d-%d/%d", startLine, totalLines, totalLines),
		}
		if dropped > 0 {
			det["dropped_bytes"] = dropped
		}
		details = det
	}

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: outputText}},
		Attrs:   attrs,
		Details: details,
	}, nil
}

func execScriptEnv(extra map[string]string) []string {
	rawEnviron := os.Environ()
	env := make([]string, 0, len(rawEnviron)+len(extra))
	idxByKey := make(map[string]int, len(rawEnviron)+len(extra))
	normEnvKey := func(k string) string {
		if runtime.GOOS == "windows" {
			return strings.ToUpper(k)
		}
		return k
	}
	for _, kv := range rawEnviron {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if !validEnvKey(k) || isBlockedExecScriptEnvKey(k) || isDaemonSecretEnvKey(k) {
			continue
		}
		nk := normEnvKey(k)
		if _, ok := idxByKey[nk]; ok {
			continue
		}
		v = sanitizeProxyEnvVal(k, v)
		idxByKey[nk] = len(env)
		env = append(env, k+"="+v)
	}
	for k, v := range extra {
		if !validEnvKey(k) || isBlockedExecScriptEnvKey(k) {
			continue
		}
		v = sanitizeProxyEnvVal(k, v)
		nk := normEnvKey(k)
		if idx, ok := idxByKey[nk]; ok {
			env[idx] = k + "=" + v
		} else {
			idxByKey[nk] = len(env)
			env = append(env, k+"="+v)
		}
	}
	return env
}

func isDaemonSecretEnvKey(k string) bool {
	u := strings.ToUpper(strings.TrimSpace(k))
	if u == "META_API_KEY" || u == "GATEWAY_SECRET" || strings.HasPrefix(u, "INDIRECT_") {
		return true
	}
	if strings.HasSuffix(u, "_API_KEY") || strings.HasSuffix(u, "_SECRET") || strings.HasSuffix(u, "_PASSWORD") || strings.HasSuffix(u, "_PRIVATE_KEY") {
		return true
	}
	return false
}

func sanitizeProxyEnvVal(k, v string) string {
	switch strings.ToUpper(strings.TrimSpace(k)) {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
		if u, err := url.Parse(v); err == nil && u.User != nil {
			u.User = nil
			return u.String()
		}
		if idx := strings.Index(v, "://"); idx >= 0 {
			rest := v[idx+3:]
			if at := strings.IndexByte(rest, '@'); at >= 0 {
				slash := strings.IndexByte(rest, '/')
				if slash < 0 || at < slash {
					return v[:idx+3] + rest[at+1:]
				}
			}
		}
	}
	return v
}

func isBlockedExecScriptEnvKey(k string) bool {
	u := strings.ToUpper(strings.TrimSpace(k))
	if strings.HasPrefix(u, "__INDIRECT_") ||
		strings.HasPrefix(u, "LD_") ||
		strings.HasPrefix(u, "_LD_") ||
		strings.HasPrefix(u, "DYLD_") ||
		strings.HasPrefix(u, "GIT_CONFIG_KEY_") ||
		strings.HasPrefix(u, "GIT_CONFIG_VALUE_") {
		return true
	}
	switch u {
	case "NODE_OPTIONS", "BASH_ENV", "ENV", "PROMPT_COMMAND",
		"GCONV_PATH", "LOCPATH", "NLSPATH", "HOSTALIASES",
		"BROWSER", "MANPAGER", "MANPATH", "MANOPT",
		"GNUPGHOME", "GPG_TTY", "GPG_AGENT_INFO",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "GIT_EXEC_PATH",
		"GIT_TEMPLATE_DIR", "GIT_EXTERNAL_DIFF", "GIT_PAGER", "GIT_EDITOR",
		"GIT_SEQUENCE_EDITOR", "GIT_PROXY_COMMAND", "GIT_INDEX_FILE",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM",
		"GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_DIR", "GIT_GRAFT_FILE",
		"GIT_REPLACE_REF_BASE", "GIT_CONFIG", "GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT",
		"GIT_CONFIG_PARAMETERS":
		return true
	}
	return false
}

func validEnvKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i, r := range k {
		if i == 0 && r >= '0' && r <= '9' {
			return false
		}
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '(' && r != ')' {
			return false
		}
	}
	return true
}

// cappedWriter bounds captured output with a rolling tail window so a runaway
// print loop cannot blow up memory while still preserving the tail of the output.
// Compaction is amortized (triggers at 2*Max) so appends remain O(1) amortized.
type cappedWriter struct {
	W            *bytes.Buffer
	Mu           *sync.Mutex
	Max          int
	Dropped      *int64
	DroppedLines *int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.Mu != nil {
		c.Mu.Lock()
		defer c.Mu.Unlock()
	}
	origLen := len(p)
	if c.Max <= 0 {
		return c.W.Write(p)
	}
	if len(p) >= c.Max {
		cur := c.W.Bytes()
		evictedFromP := p[:len(p)-c.Max]
		if c.Dropped != nil {
			*c.Dropped += int64(len(cur) + len(evictedFromP))
		}
		if c.DroppedLines != nil {
			*c.DroppedLines += bytes.Count(cur, []byte{'\n'}) + bytes.Count(evictedFromP, []byte{'\n'})
		}
		c.W.Reset()
		_, err := c.W.Write(p[len(p)-c.Max:])
		return origLen, err
	}
	_, err := c.W.Write(p)
	if c.W.Len() >= 2*c.Max {
		cur := c.W.Bytes()
		dropLen := len(cur) - c.Max
		evicted := cur[:dropLen]
		if c.Dropped != nil {
			*c.Dropped += int64(dropLen)
		}
		if c.DroppedLines != nil {
			*c.DroppedLines += bytes.Count(evicted, []byte{'\n'})
		}
		tail := make([]byte, c.Max)
		copy(tail, cur[dropLen:])
		c.W.Reset()
		_, _ = c.W.Write(tail)
	}
	return origLen, err
}
