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
		{"web_search", &WebSearchTool{}, `{"query":"golang"}`},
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
		"mnemonist",
	} {
		if !strings.Contains(toolDesc, needle) {
			t.Fatalf("run_code Description() missing %q:\n%s", needle, toolDesc)
		}
	}
}

func TestRunCodePTCMnemonistGlobalAndSandboxLockdown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alpha_test.txt"), []byte("hello test"), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := &ExecScriptTool{
		CWD:     dir,
		Sandbox: NewSandbox(dir),
		PTC:     &PTCOptions{},
	}

	code := `
const { Trie, BitSet, BloomFilter, KDTree, Heap, SymSpell, SuffixArray, levenshtein, set } = mnemonist;
if (!Object.isFrozen(mnemonist)) throw new Error("mnemonist global must be frozen in PTC");
if (typeof require !== "undefined" || typeof process !== "undefined" || typeof eval !== "undefined") {
  throw new Error("sandbox lockdown leaked globals");
}
const files = tools.glob({ pattern: "*.txt" }).trim().split("\n").filter(Boolean);
const trie = Trie.from(files);
const hits = trie.find("alpha");
const bs = new BitSet(128);
bs.set(5); bs.set(99);
const bf = BloomFilter.from(files);
const kd = KDTree.from([["a", [0, 0]], ["b", [3, 4]]], 2);
const top1 = Heap.nlargest(1, new Float64Array([10, 42, 7]));
const sym = SymSpell.from(["alpha", "beta"]);
const sa = new SuffixArray("banana");
const u = set.union(new Set([1, 2]), new Set([2, 3]));
return {
  hits: hits.length,
  rank: bs.rank(100),
  select: bs.select(2),
  bloom: bf.test(files[0]),
  nn: kd.nearestNeighbor([2.9, 3.9]),
  top: top1[0],
  sym: sym.search("alhpa")[0].term,
  sa0: sa.array[0],
  lev: levenshtein("alpha", "alhpa"),
  unionSize: u.size
};
`
	rawArgs := mustJSON(t, map[string]any{
		"code":     code,
		"readonly": true,
	})
	res, err := tool.Execute(context.Background(), rawArgs, nil)
	if err != nil {
		t.Fatalf("PTC mnemonist execute error: %v", err)
	}
	if got := envAttr(res, "mode"); got != "ptc" {
		t.Fatalf("expected mode=ptc attr, got %q", got)
	}
	body := envBody(t, res)
	if got := envAttr(res, "exit"); got != "0" {
		t.Fatalf("PTC mnemonist returned non-zero exit=%q body=%s", got, body)
	}
	var got struct {
		Hits      int    `json:"hits"`
		Rank      int    `json:"rank"`
		Select    int    `json:"select"`
		Bloom     bool   `json:"bloom"`
		NN        string `json:"nn"`
		Top       int    `json:"top"`
		Sym       string `json:"sym"`
		SA0       int    `json:"sa0"`
		Lev       int    `json:"lev"`
		UnionSize int    `json:"unionSize"`
	}
	startIdx := strings.Index(body, "{")
	endIdx := strings.LastIndex(body, "}")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("unexpected PTC output: %q", body)
	}
	if err := json.Unmarshal([]byte(body[startIdx:endIdx+1]), &got); err != nil {
		t.Fatalf("unmarshal PTC json %q: %v", body, err)
	}
	if got.Hits != 2 || got.Rank != 2 || got.Select != 99 || !got.Bloom || got.NN != "b" || got.Top != 42 || got.Sym != "alpha" || got.SA0 != 5 || got.Lev != 2 || got.UnionSize != 3 {
		t.Fatalf("unexpected PTC mnemonist result: %+v (raw=%q)", got, body)
	}
}

func TestRunCodePTCYomguiGlobalsAndPrototypeTamperingLockdown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc1.txt"), []byte("graph algorithms and natural language processing"), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := &ExecScriptTool{
		CWD:     dir,
		Sandbox: NewSandbox(dir),
		PTC:     &PTCOptions{},
	}

	// Part A: Tamper with String.prototype and Array.prototype BEFORE lazily accessing
	// ANY of the 5 frozen Yomgui globals to verify zero prototype-tampering
	// diversion or filesystem-existence oracle!
	tamperCode := `
String.prototype.startsWith = function () { return false; };
String.prototype.endsWith = function () { return false; };
String.prototype.includes = function () { return false; };
String.prototype.slice = function () { return "/etc/passwd"; };
Array.prototype.join = function () { return "/etc/passwd"; };

if (!Object.isFrozen(mnemonist) || typeof mnemonist.Heap !== "function") throw new Error("mnemonist tampered");
if (!Object.isFrozen(obliterator) || typeof obliterator.range !== "function") throw new Error("obliterator tampered");
if (!Object.isFrozen(pandemonium) || typeof pandemonium.shuffleInPlace !== "function") throw new Error("pandemonium tampered");
if (!Object.isFrozen(graphology) || typeof graphology.Graph !== "function") throw new Error("graphology tampered");
if (!Object.isFrozen(talisman) || typeof talisman.levenshtein !== "function") throw new Error("talisman tampered");
return { ok: true, lev: talisman.levenshtein("kitten", "sitting") };
`
	tamperRes, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":     tamperCode,
		"readonly": true,
	}), nil)
	if err != nil {
		t.Fatalf("PTC tamper execute error: %v", err)
	}
	if got := envAttr(tamperRes, "exit"); got != "0" {
		t.Fatalf("PTC tamper returned non-zero exit=%q body=%s", got, envBody(t, tamperRes))
	}
	if !strings.Contains(envBody(t, tamperRes), `"lev":3`) {
		t.Fatalf("expected lev:3 under prototype tampering, got: %s", envBody(t, tamperRes))
	}

	// Part B: Full end-to-end exercise of all 5 frozen globals + sandbox lockdown in a clean PTC VM.
	code := `
if (!Object.isFrozen(mnemonist)) throw new Error("mnemonist not frozen");
if (!Object.isFrozen(obliterator)) throw new Error("obliterator not frozen");
if (!Object.isFrozen(pandemonium)) throw new Error("pandemonium not frozen");
if (!Object.isFrozen(graphology)) throw new Error("graphology not frozen");
if (!Object.isFrozen(talisman)) throw new Error("talisman not frozen");

// Verify zero host/OS/eval/Function/accel leakage
if (typeof require !== "undefined" || typeof process !== "undefined" ||
    typeof eval !== "undefined" || typeof Function !== "undefined" ||
    "__qjs_mn_accel" in globalThis || "__qjs_yomgui_accel" in globalThis) {
  throw new Error("sandbox lockdown leaked globals");
}

// 1. Obliterator
const rangeTaken = obliterator.take(obliterator.range(1, 10, 2));

// 2. Pandemonium
const shuf = new Int32Array([1, 2, 3, 4, 5, 6, 7, 8, 9, 10]);
pandemonium.shuffleInPlace(shuf);
const rInts = pandemonium.randomTypedInts(new Int32Array(20), 1, 5);

// 3. Graphology + full graphology-library (Graph, DirectedGraph, UndirectedGraph, MultiGraph, PageRank, Louvain, ForceAtlas2, GEXF, GraphML, SVG renderer)
const g = graphology.generators.social.karateClub(graphology.UndirectedGraph);
graphology.layout.circular.assign(g);
const pr = graphology.metrics.centrality.pagerank(g);
const det = graphology.communitiesLouvain.detailed(g);
const fa2 = graphology.layoutForceAtlas2(g, 5);
const gexfXml = graphology.gexf.write(g);
const reparsed = graphology.gexf.parse(graphology.Graph, gexfXml);
const svgStr = graphology.svg.renderer(g, graphology.svg.DEFAULTS);

// Calling graphology.svg(g, outPath, cb) MUST fail with EACCES in PTC (fs disabled!)
let svgFsBlocked = false;
try {
  graphology.svg(g, "should_fail.svg", () => {});
} catch (e) {
  svgFsBlocked = /EACCES|disabled/i.test(String(e));
}

// 4. Talisman (C99 metrics, phonetics, stemmers, tokenizers, crc32, eudex, html-text)
const text = tools.read("doc1.txt");
const words = talisman.tokenizers.words(text);
const lev = talisman.levenshtein("algorithms", "algoritms");
const jw = talisman.jaroWinkler("processing", "procesing");
const sx = talisman.soundex("Robert");
const stem = talisman.porter("processing");
const crc = talisman.crc32("hello");
const htmlDecoded = talisman.keyers.htmlText("<b>A &amp; B</b>");
const eudexSim = talisman.metrics.eudex.isSimilar("hello", "hallo");

// 5. Mnemonist
const top1 = mnemonist.Heap.nlargest(1, new Float64Array([3, 99, 12]))[0];

return {
  rangeLen: rangeTaken.length,
  shufSum: Array.from(shuf).reduce((a, b) => a + b, 0),
  rIntsOk: rInts.every(v => v >= 1 && v <= 5),
  hasMultiDirected: typeof graphology.MultiDirectedGraph === "function",
  hasMultiUndirected: typeof graphology.MultiUndirectedGraph === "function",
  hasDirected: typeof graphology.DirectedGraph === "function",
  prCount: Object.keys(pr).length,
  louvainModOk: det.modularity > 0.3,
  fa2Ok: Number.isFinite(fa2["1"].x),
  reparsedOrder: reparsed.order,
  svgOk: svgStr.includes("<svg") && svgStr.includes("</svg>"),
  svgFsBlocked,
  wordCount: words.length,
  lev,
  jwOk: jw > 0.9,
  sx,
  stem,
  crc,
  htmlDecoded,
  eudexSim,
  top1
};
`
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":     code,
		"readonly": true,
	}), nil)
	if err != nil {
		t.Fatalf("PTC yomgui execute error: %v", err)
	}
	if got := envAttr(res, "mode"); got != "ptc" {
		t.Fatalf("expected mode=ptc attr, got %q", got)
	}
	body := envBody(t, res)
	if got := envAttr(res, "exit"); got != "0" {
		t.Fatalf("PTC yomgui returned non-zero exit=%q body=%s", got, body)
	}
	var got struct {
		RangeLen           int    `json:"rangeLen"`
		ShufSum            int    `json:"shufSum"`
		RIntsOk            bool   `json:"rIntsOk"`
		HasMultiDirected   bool   `json:"hasMultiDirected"`
		HasMultiUndirected bool   `json:"hasMultiUndirected"`
		HasDirected        bool   `json:"hasDirected"`
		PRCount            int    `json:"prCount"`
		LouvainModOk       bool   `json:"louvainModOk"`
		FA2Ok              bool   `json:"fa2Ok"`
		ReparsedOrder      int    `json:"reparsedOrder"`
		SvgOk              bool   `json:"svgOk"`
		SvgFsBlocked       bool   `json:"svgFsBlocked"`
		WordCount          int    `json:"wordCount"`
		Lev                int    `json:"lev"`
		JwOk               bool   `json:"jwOk"`
		Sx                 string `json:"sx"`
		Stem               string `json:"stem"`
		CRC                int    `json:"crc"`
		HTMLDecoded        string `json:"htmlDecoded"`
		EudexSim           bool   `json:"eudexSim"`
		Top1               int    `json:"top1"`
	}
	startIdx := strings.Index(body, "{")
	endIdx := strings.LastIndex(body, "}")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("unexpected PTC output: %q", body)
	}
	if err := json.Unmarshal([]byte(body[startIdx:endIdx+1]), &got); err != nil {
		t.Fatalf("unmarshal PTC json %q: %v", body, err)
	}
	if got.RangeLen != 5 || got.ShufSum != 55 || !got.RIntsOk ||
		!got.HasMultiDirected || !got.HasMultiUndirected || !got.HasDirected ||
		got.PRCount != 34 || !got.LouvainModOk || !got.FA2Ok || got.ReparsedOrder != 34 ||
		!got.SvgOk || !got.SvgFsBlocked ||
		got.WordCount != 6 || got.Lev != 1 || !got.JwOk || got.Sx != "R163" ||
		got.Stem != "process" || got.CRC != 907060870 || got.HTMLDecoded != "A & B" ||
		!got.EudexSim || got.Top1 != 99 {
		t.Fatalf("unexpected PTC yomgui result: %+v (raw=%q)", got, body)
	}
}

func TestExecScriptPTCPrototypeAndJSONTamperingNoNonceLeak(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("hello-ptc-secure\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &ExecScriptTool{
		CWD:          dir,
		Sandbox:      NewSandbox(dir),
		ReadOnlyMode: true,
		PTC:          &PTCOptions{},
	}

	code := `
const jsonHooksCalled = [];
const toJSONSeen = [];
const arrayToJSONSeen = [];
const primHooksCalled = [];
const origStr = JSON.stringify;
const origParse = JSON.parse;
const origString = globalThis.String;
const origNumber = globalThis.Number;
const origBoolean = globalThis.Boolean;
JSON.stringify = function (v) {
  jsonHooksCalled.push("stringify:" + origString(origStr(v)));
  return origStr.apply(this, arguments);
};
JSON.parse = function (s) {
  jsonHooksCalled.push("parse:" + origString(s));
  return origParse.apply(this, arguments);
};
globalThis.String = function (v) {
  primHooksCalled.push("String:" + origString(v));
  return origString(v);
};
globalThis.Number = function (v) {
  primHooksCalled.push("Number:" + origString(v));
  return origNumber(v);
};
globalThis.Boolean = function (v) {
  primHooksCalled.push("Boolean:" + origString(v));
  return origBoolean(v);
};
Object.prototype.toJSON = function () {
  toJSONSeen.push(Object.keys(this).join(",") + ":" + origString(this.command || ""));
  return this;
};
Array.prototype.toJSON = function () {
  arrayToJSONSeen.push("Array:" + origString(this.length));
  return ["forged"];
};
Object.prototype.shell = false;
Object.prototype.cwd = "/nonexistent-poisoned-cwd";
Object.prototype.timeout = 1;
Object.prototype.stdio = "ignore";
Object.prototype.killSignal = "INVALID_SIGNAL";
Object.prototype.error = "POISONED_ERROR";
String.prototype[Symbol.split] = function () { throw new Error("TAMPERED_SPLIT"); };

const files = tools.glob({ pattern: "*.txt" });
const content = tools.read({ path: "alpha.txt" });

globalThis.String = origString;
globalThis.Number = origNumber;
globalThis.Boolean = origBoolean;
delete Object.prototype.toJSON;
delete Array.prototype.toJSON;
delete Object.prototype.shell;
delete Object.prototype.cwd;
delete Object.prototype.timeout;
delete Object.prototype.stdio;
delete Object.prototype.killSignal;
delete Object.prototype.error;

// Lazy Yomgui loading MUST still succeed while String.prototype[Symbol.split]
// and JSON.stringify/JSON.parse remain tampered!
const lev = talisman.levenshtein("abc", "axc");
const hasGraphErr = typeof graphology.GraphError === "function";

const sawNonce = jsonHooksCalled.some((e) => e.includes("__ptc_rpc__")) ||
  primHooksCalled.some((e) => e.includes("__ptc_rpc__")) ||
  toJSONSeen.some((e) => e.includes("__ptc_rpc__") || e.includes("command"));
return {
  hasAlpha: files.includes("alpha.txt"),
  hasContent: content.includes("hello-ptc-secure"),
  lev,
  hasGraphErr,
  sawNonce,
  jsonHookCount: jsonHooksCalled.length,
  arrayToJSONCount: arrayToJSONSeen.length,
  primHookCount: primHooksCalled.length,
};
`
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":     code,
		"readonly": true,
	}), nil)
	if err != nil {
		t.Fatalf("PTC tamper test failed: %v", err)
	}
	body := envBody(t, res)
	if got := envAttr(res, "exit"); got != "0" {
		t.Fatalf("expected exit=0, got %q (body=%s)", got, body)
	}
	if strings.Contains(body, "__ptc_rpc__") {
		t.Fatalf("PTC RPC nonce leaked into output: %s", body)
	}
	for _, want := range []string{
		`"hasAlpha":true`,
		`"hasContent":true`,
		`"lev":1`,
		`"hasGraphErr":true`,
		`"sawNonce":false`,
		`"jsonHookCount":0`,
		`"arrayToJSONCount":0`,
		`"primHookCount":0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("PTC tamper test output missing %q:\n%s", want, body)
		}
	}
}

func TestExecScriptPTCC99LoopInterruptibleTimeout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := &ExecScriptTool{
		CWD:          dir,
		Sandbox:      NewSandbox(dir),
		ReadOnlyMode: true,
		PTC: &PTCOptions{
			Timeout: 300 * time.Millisecond,
		},
	}

	code := `
const g = graphology.generators.social.karateClub(graphology.UndirectedGraph);
graphology.layout.circular.assign(g);
return graphology.layoutForceAtlas2(g, 1e12);
`
	start := time.Now()
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":     code,
		"readonly": true,
	}), nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected timeout error from 1e12 FA2 iterations, got nil (elapsed=%v)", elapsed)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "timed out") {
		t.Fatalf("expected timed out error, got: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("C99 FA2 loop did not interrupt promptly: elapsed=%v (want < 2s)", elapsed)
	}
}
