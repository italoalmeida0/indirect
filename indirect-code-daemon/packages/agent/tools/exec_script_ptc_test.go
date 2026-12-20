package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func TestExecScriptPTCMultiFileAuditAndAutoRouting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"pkg/a.go": "package pkg\n// TODO: refactor alpha\nfunc Alpha() int { return 1 }\n",
		"pkg/b.go": "package pkg\nfunc Beta() int { return 2 }\n",
		"pkg/c.go": "package pkg\n// TODO: optimize gamma\nfunc Gamma() int { return 3 }\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	histTool := &SessionHistoryTool{
		Source: func() SessionHistorySnapshot {
			return SessionHistorySnapshot{
				KeepFrom: 1,
				Messages: []provider.Message{
					{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Remember token ZEBRA_42"}}},
				},
			}
		},
	}

	var mu sync.Mutex
	var calledTools []string
	ft := NewFileTracker()

	tool := &ExecScriptTool{
		CWD:         dir,
		Sandbox:     NewSandbox(dir),
		FileTracker: ft,
		PTC: &PTCOptions{
			SessionHistory: histTool,
			OnToolCalled: func(_ context.Context, name string, _ json.RawMessage, _ core.ToolResult, _ error) {
				mu.Lock()
				calledTools = append(calledTools, name)
				mu.Unlock()
			},
		},
	}

	// Auto-routes to PTC WITHOUT readonly: true because code uses `tools.*`
	// and does not touch OS/Node globals, and summary is optional!
	code := `
		const list = tools.glob({ pattern: "**/*.go" }).trim().split("\n").filter(Boolean);
		const todos = [];
		for (const f of list) {
			const body = tools.read({ path: f });
			if (body.includes("TODO:")) {
				todos.push({ file: f, lines: body.trim().split("\n").length });
			}
		}
		const searchOut = tools.search({ pattern: "func (Alpha|Gamma)" });
		const inspectOut = tools.inspect({ path: "pkg/a.go", symbols: true });
		const histOut = tools.session_history({ action: "search", query: "ZEBRA_42" });
		print("scanned=" + list.length);
		return {
			count: list.length,
			todos,
			hasSearch: searchOut.includes("Alpha") && searchOut.includes("Gamma"),
			hasInspect: inspectOut.includes("func Alpha()"),
			hasHist: histOut.includes("ZEBRA_42"),
		};
	`

	args := mustJSON(t, map[string]any{"code": code})
	if cls := tool.ToolConcurrencyClass(args); cls != "read" {
		t.Fatalf("expected PTC auto-routed exec_script concurrency class 'read', got %q", cls)
	}

	res, err := tool.Execute(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("PTC execute failed: %v", err)
	}
	if got := envAttr(res, "mode"); got != "ptc" {
		t.Fatalf("expected mode=ptc attr, got %q", got)
	}
	if got := envAttr(res, "exit"); got != "0" {
		t.Fatalf("expected exit=0, got %q (body=%s)", got, envBody(t, res))
	}
	body := envBody(t, res)
	for _, want := range []string{
		"scanned=3",
		`"count":3`,
		`"pkg/a.go"`,
		`"pkg/c.go"`,
		`"hasSearch":true`,
		`"hasInspect":true`,
		`"hasHist":true`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("PTC output missing %q:\n%s", want, body)
		}
	}
	// FileTracker recorded all 3 reads performed via tools.read!
	if !ft.WasRead(filepath.Join(dir, "pkg", "a.go")) || !ft.WasRead(filepath.Join(dir, "pkg", "c.go")) {
		t.Fatalf("FileTracker must record files read inside PTC")
	}
	// OnToolCalled recorded glob + 3 reads + search + inspect + session_history = 7 calls.
	if len(calledTools) != 7 {
		t.Fatalf("expected 7 OnToolCalled invocations, got %d (%v)", len(calledTools), calledTools)
	}
	if got := envAttr(res, "tool_calls"); got != "7" {
		t.Fatalf("expected tool_calls=7, got %q", got)
	}
}

func TestExecScriptPTCSandboxConfinementAndPolicy(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(parent, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("public"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := NewSandbox(ws)
	sb.Lock()

	policyBlocked := false
	tool := &ExecScriptTool{
		CWD:          ws,
		Sandbox:      sb,
		ReadOnlyMode: true,
		PTC: &PTCOptions{
			CheckReadPolicy: func(_ context.Context, toolName string, raw json.RawMessage) error {
				if toolName == "read" && strings.Contains(string(raw), "blocked.txt") {
					policyBlocked = true
					return errors.New("policy denied blocked.txt")
				}
				return nil
			},
		},
	}

	// Verify outside-root read fails via Sandbox, policy-denied read fails via CheckReadPolicy,
	// and dynamic-code / host escape attempts are all blocked.
	code := `
		const results = {};
		try { tools.read({ path: "../secret.txt" }); results.outside = "ESCAPED"; }
		catch (e) { results.outside = "BLOCKED:" + e.message; }

		try { tools.read({ path: "blocked.txt" }); results.policy = "ESCAPED"; }
		catch (e) { results.policy = "BLOCKED:" + e.message; }

		try { eval("1+1"); results.eval = "ESCAPED"; }
		catch (e) { results.eval = "BLOCKED"; }

		try { new Function("return 1")(); results.fn = "ESCAPED"; }
		catch (e) { results.fn = "BLOCKED"; }

		try { (()=>{})["constructor"]("return 1")(); results.ctor = "ESCAPED"; }
		catch (e) { results.ctor = "BLOCKED"; }

		try { (async ()=>{})["constructor"]("return 1")(); results.asyncCtor = "ESCAPED"; }
		catch (e) { results.asyncCtor = "BLOCKED"; }

		results.hasProcess = typeof process;
		results.hasRequire = typeof require;
		results.hasFetch = typeof fetch;
		results.hasDollar = typeof $;
		results.okRead = tools.read("ok.txt");
		return results;
	`
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"code": code}), nil)
	if err != nil {
		t.Fatalf("PTC execute error: %v", err)
	}
	body := envBody(t, res)
	if strings.Contains(body, "TOP_SECRET") || strings.Contains(body, "ESCAPED") {
		t.Fatalf("sandbox escape detected in PTC output:\n%s", body)
	}
	for _, want := range []string{
		`"outside":"BLOCKED:`,
		`"policy":"BLOCKED:policy denied blocked.txt"`,
		`"eval":"BLOCKED"`,
		`"fn":"BLOCKED"`,
		`"ctor":"BLOCKED"`,
		`"asyncCtor":"BLOCKED"`,
		`"hasProcess":"undefined"`,
		`"hasRequire":"undefined"`,
		`"hasFetch":"undefined"`,
		`"hasDollar":"undefined"`,
		`"okRead":"public"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing expected isolation assertion %q in:\n%s", want, body)
		}
	}
	if !policyBlocked {
		t.Fatal("CheckReadPolicy was not invoked")
	}
}

func TestExecScriptPTCDynamicImportEscapeBlocked(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := &ExecScriptTool{CWD: dir, Sandbox: NewSandbox(dir)}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"readonly": true,
		"code": `
			const out = {};
			for (const mod of ["node:fs", "node:child_process", "node:vm", "node:worker_threads", "node:process", "node:sh", "indirect:sh"]) {
				try {
					const m = await import(mod);
					out[mod] = "ESCAPED:" + Object.keys(m).join(",");
				} catch (e) {
					out[mod] = "BLOCKED";
				}
			}
			return out;
		`,
	}), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := envBody(t, res)
	if strings.Contains(got, "ESCAPED") {
		t.Fatalf("dynamic import of builtin module must be blocked in PTC, got %q", got)
	}
	for _, mod := range []string{"node:fs", "node:child_process", "node:vm", "node:worker_threads", "node:process", "node:sh", "indirect:sh"} {
		want := `"` + mod + `":"BLOCKED"`
		if !strings.Contains(got, want) {
			t.Fatalf("expected %s in PTC output, got %q", want, got)
		}
	}
}

func TestExecScriptPTCCapsTimeoutMemoryAndCallCount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Timeout cap interrupts infinite loop cleanly.
	timeoutTool := &ExecScriptTool{
		CWD:     dir,
		Sandbox: NewSandbox(dir),
		PTC:     &PTCOptions{Timeout: 150 * time.Millisecond},
	}
	_, err := timeoutTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"readonly": true,
		"code":     "while (true) {}",
	}), nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected PTC timeout error, got %v", err)
	}

	// 2. Call-count cap blocks runaway tool call loops.
	callCapTool := &ExecScriptTool{
		CWD:     dir,
		Sandbox: NewSandbox(dir),
		PTC:     &PTCOptions{MaxToolCalls: 3},
	}
	resCap, err := callCapTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"readonly": true,
		"code": `
			let lastErr = "";
			for (let i = 0; i < 6; i++) {
				try { tools.read("a.txt"); }
				catch (e) { lastErr = e.message; break; }
			}
			return lastErr;
		`,
	}), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := envBody(t, resCap); !strings.Contains(got, "tool call limit exceeded") {
		t.Fatalf("expected tool call limit error, got %q", got)
	}

	// 3. Memory limit cap stops runaway allocation cleanly without crashing.
	memTool := &ExecScriptTool{
		CWD:     dir,
		Sandbox: NewSandbox(dir),
		PTC:     &PTCOptions{MemoryLimit: 8 << 20, Timeout: 5 * time.Second},
	}
	resMem, memErr := memTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"readonly": true,
		"code": `
			const chunks = [];
			for (let i = 0; i < 10000; i++) {
				chunks.push("x".repeat(1024 * 64));
			}
			return chunks.length;
		`,
	}), nil)
	if memErr == nil && envAttr(resMem, "exit") != "1" {
		t.Fatalf("expected memory limit failure, got err=%v exit=%q body=%q", memErr, envAttr(resMem, "exit"), envBody(t, resMem))
	}

	// 4. Large PTC output spills to BrainDir via arrival_spill.
	brainDir := t.TempDir()
	spillTool := &ExecScriptTool{
		CWD:      dir,
		Sandbox:  NewSandbox(dir),
		BrainDir: brainDir,
	}
	resSpill, err := spillTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"readonly": true,
		"code": `
			const lines = [];
			for (let i = 1; i <= 500; i++) {
				lines.push("line-" + i + ": " + "a".repeat(80));
			}
			return lines.join("\n");
		`,
	}), nil)
	if err != nil {
		t.Fatalf("spill PTC failed: %v", err)
	}
	if envAttr(resSpill, "spilled") != "true" {
		t.Fatalf("expected spilled=true for >20KB PTC output, attrs=%+v", resSpill.Attrs)
	}
}

func TestToolConcurrencyClassAndTargetPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	type classifier interface {
		ToolConcurrencyClass(json.RawMessage) string
	}
	type pathProvider interface {
		ToolTargetPaths(json.RawMessage) []string
	}

	readTools := []struct {
		name string
		tool classifier
		args string
	}{
		{"read", &ReadTool{CWD: dir}, `{"path":"a.go"}`},
		{"search", &SearchTool{CWD: dir}, `{"pattern":"foo","path":"pkg"}`},
		{"glob", &GlobTool{CWD: dir}, `{"pattern":"*.go"}`},
		{"inspect", &InspectTool{CWD: dir}, `{"path":"a.go"}`},
		{"session_history", &SessionHistoryTool{}, `{"action":"search","query":"x"}`},
		{"fetch_url", &FetchURLTool{}, `{"url":"https://example.com"}`},
		{"search_web", &SearchWebTool{}, `{"query":"golang"}`},
		{"bg_check", &BgCheckTool{}, `{"job_id":"bg_1"}`},
		{"inspect_images", &InspectImagesTool{CWD: dir}, `{"prompt":"check","paths":["a.png","b.png"]}`},
		{"exec_script_ptc_flag", &ExecScriptTool{CWD: dir}, `{"code":"return 1","readonly":true}`},
		{"exec_script_ptc_auto", &ExecScriptTool{CWD: dir}, `{"code":"return tools.glob('*.go')"}`},
		{"exec_script_ro_mode", &ExecScriptTool{CWD: dir, ReadOnlyMode: true}, `{"code":"console.log(1)"}`},
		{"checkpoint", &CheckpointTool{}, `{"status":"Completed refactor step","working_notes":"- next: run tests"}`},
	}
	for _, tc := range readTools {
		if got := tc.tool.ToolConcurrencyClass(json.RawMessage(tc.args)); got != "read" {
			t.Errorf("%s ToolConcurrencyClass = %q, want %q", tc.name, got, "read")
		}
	}

	writeTools := []struct {
		name string
		tool interface {
			classifier
			pathProvider
		}
		args string
	}{
		{"edit", &EditTool{CWD: dir}, `{"path":"a.go","edits":[{"old_text":"a","new_text":"b"}]}`},
		{"write", &WriteTool{CWD: dir}, `{"path":"a.go","content":"hi"}`},
	}
	for _, tc := range writeTools {
		if got := tc.tool.ToolConcurrencyClass(json.RawMessage(tc.args)); got != "write_path" {
			t.Errorf("%s ToolConcurrencyClass = %q, want %q", tc.name, got, "write_path")
		}
		paths := tc.tool.ToolTargetPaths(json.RawMessage(tc.args))
		if len(paths) != 1 || !strings.HasSuffix(filepath.ToSlash(paths[0]), "/a.go") {
			t.Errorf("%s ToolTargetPaths = %v, want [../a.go]", tc.name, paths)
		}
	}

	// ReadTool & EditTool on equivalent relative paths return the same canonical path.
	readPaths := (&ReadTool{CWD: dir}).ToolTargetPaths(json.RawMessage(`{"path":"./sub/../a.go"}`))
	editPaths := (&EditTool{CWD: dir}).ToolTargetPaths(json.RawMessage(`{"path":"a.go","edits":[{"old_text":"a","new_text":"b"}]}`))
	if len(readPaths) != 1 || len(editPaths) != 1 || readPaths[0] != editPaths[0] {
		t.Fatalf("canonical target paths must match across read/edit: read=%v edit=%v", readPaths, editPaths)
	}

	exclusiveTools := []struct {
		name string
		tool classifier
		args string
	}{
		{"bash", &BashTool{}, `{"command":"echo hi"}`},
		{"exec_script_node", &ExecScriptTool{CWD: dir}, `{"code":"import fs from 'node:fs'; console.log(1)"}`},
		{"exec_script_shell", &ExecScriptTool{CWD: dir}, `{"code":"await $\x60echo hi\x60"}`},
		{"exec_script_bg", &ExecScriptTool{CWD: dir}, `{"code":"tools.glob('*.go')","background":true}`},
		{"bg_await", &BgAwaitTool{}, `{"max_wait_seconds":5,"waiting_for":"bg_1","summary":"wait"}`},
		{"bg_cancel", &BgCancelTool{}, `{"job_id":"bg_1"}`},
		{"todo", &TodoTool{}, `{"items":[]}`},
		{"question", &QuestionTool{}, `{"questions":[]}`},
	}
	for _, tc := range exclusiveTools {
		if got := tc.tool.ToolConcurrencyClass(json.RawMessage(tc.args)); got != "exclusive" {
			t.Errorf("%s ToolConcurrencyClass = %q, want %q", tc.name, got, "exclusive")
		}
	}
}

func TestExecScriptSchemaDocumentsToolsStringReturnTypes(t *testing.T) {
	t.Parallel()
	tool := &ExecScriptTool{}
	var parsed struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Schema(), &parsed); err != nil {
		t.Fatalf("ExecScriptTool.Schema() is not valid JSON: %v", err)
	}
	codeDesc := parsed.Properties["code"].Description
	for _, needle := range []string{
		"tools.read",
		"tools.search",
		"tools.glob",
		"tools.inspect",
		"tools.session_history",
		"plain strings",
		`tools.glob("**/*").trim().split("\n").filter(Boolean)`,
		"beats 10 serial",
	} {
		if !strings.Contains(codeDesc, needle) {
			t.Fatalf("run_code schema code.description missing %q:\n%s", needle, codeDesc)
		}
	}
	toolDesc := tool.Description()
	for _, needle := range []string{
		"plain strings",
		`tools.glob("**/*").trim().split("\n").filter(Boolean)`,
		"beats 10 serial",
	} {
		if !strings.Contains(toolDesc, needle) {
			t.Fatalf("run_code Description() missing %q:\n%s", needle, toolDesc)
		}
	}
}
