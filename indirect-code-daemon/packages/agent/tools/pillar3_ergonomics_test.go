package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEditMixedLineEndingsPostEditSnippetAndSyntaxCheck(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// 1. Mixed CRLF/LF preservation: untouched lines keep exact original endings.
	mixedPath := filepath.Join(dir, "mixed.txt")
	mixedOrig := "line1\r\nline2\nline3\r\nline4\nline5\r\n"
	if err := os.WriteFile(mixedPath, []byte(mixedOrig), 0o644); err != nil {
		t.Fatal(err)
	}
	editTool := &EditTool{CWD: dir}
	resMixed, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "mixed.txt",
		"edits": []map[string]any{{"old_text": "line3", "new_text": "LINE_THREE"}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	gotMixed, _ := os.ReadFile(mixedPath)
	wantMixed := "line1\r\nline2\nLINE_THREE\r\nline4\nline5\r\n"
	if string(gotMixed) != wantMixed {
		t.Fatalf("mixed line endings corrupted:\ngot:  %q\nwant: %q", string(gotMixed), wantMixed)
	}
	// Post-edit numbered verification snippet returned inside ToolResult.Content.
	snippet := envBody(t, resMixed)
	if !strings.Contains(snippet, "3: LINE_THREE") || !strings.Contains(snippet, "1: line1") || !strings.Contains(snippet, "5: line5") {
		t.Fatalf("expected ±4 numbered post-edit snippet, got:\n%s", snippet)
	}

	// 2. Instant post-edit syntax check on .go, .json, and .mjs (without executing JS!).
	goPath := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(goPath, []byte("package main\n\nfunc f() int {\n\treturn 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resGo, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "bad.go",
		"edits": []map[string]any{{"old_text": "return 1", "new_text": "return 1 + ("}},
	}), nil)
	if err != nil {
		t.Fatalf("edit introducing syntax error must still write cleanly, got err=%v", err)
	}
	if !strings.Contains(envBody(t, resGo), "[Syntax warning: line ") || envAttr(resGo, "syntax_warning") != "true" {
		t.Fatalf("expected Go syntax warning in edit result, got body=%q attrs=%+v", envBody(t, resGo), resGo.Attrs)
	}

	jsonPath := filepath.Join(dir, "cfg.json")
	if err := os.WriteFile(jsonPath, []byte("{\n  \"a\": 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resJSON, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "cfg.json",
		"edits": []map[string]any{{"old_text": `"a": 1`, "new_text": `"a": 1,`}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envBody(t, resJSON), "[Syntax warning: line ") {
		t.Fatalf("expected JSON syntax warning, got %q", envBody(t, resJSON))
	}

	// .mjs syntax check: catches syntax error, does not false-warn on relative imports,
	// AND never executes valid module code (even infinite loops).
	jsPath := filepath.Join(dir, "mod.mjs")
	if err := os.WriteFile(jsPath, []byte("import dep from \"./other.js\";\nexport const x = 1;\nwhile (true) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resJSValid, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "mod.mjs",
		"edits": []map[string]any{{"old_text": "x = 1", "new_text": "x = 2"}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if envAttr(resJSValid, "syntax_warning") != "" {
		t.Fatalf("valid JS with import + infinite loop must not execute or warn, got %q", envBody(t, resJSValid))
	}
	resJSBad, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "mod.mjs",
		"edits": []map[string]any{{"old_text": "export const x = 2;", "new_text": "export const x = ;"}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envBody(t, resJSBad), "[Syntax warning: line 2:") {
		t.Fatalf("expected JS syntax warning on line 2, got %q", envBody(t, resJSBad))
	}
}

func TestEditNotFoundHintAlreadyAppliedAndTwelveLineContext(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, "line "+string(rune('a'+i-1))+" = value")
	}
	lines[9] = "const retryLimit = 5"
	p := filepath.Join(dir, "app.ts")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tool := &EditTool{CWD: dir}

	// 1. Already-applied hint when new_text already exists in the file.
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "app.ts",
		"edits": []map[string]any{{"old_text": "const retryLimit = 3", "new_text": "const retryLimit = 5"}},
	}), nil)
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if !strings.Contains(err.Error(), "already present") || !strings.Contains(err.Error(), "line 10") {
		t.Fatalf("expected already-applied hint at line 10, got:\n%s", err.Error())
	}

	// 2. Otherwise returns up to 12 numbered closest lines around best match.
	_, err = tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "app.ts",
		"edits": []map[string]any{{"old_text": "const retryLimit = 99", "new_text": "const retryLimit = 100"}},
	}), nil)
	if err == nil {
		t.Fatal("expected not-found error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "line 10") || !strings.Contains(msg, "10: const retryLimit = 5") || !strings.Contains(msg, "6: ") || !strings.Contains(msg, "17: ") {
		t.Fatalf("expected 12-line numbered context window around line 10, got:\n%s", msg)
	}
}

func TestWriteOverwriteGuardWithFileTracker(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	brain := t.TempDir()
	sb := NewSandbox(dir)
	sb.AllowExtra(brain)
	sb.Lock()

	ft := NewFileTracker()
	readTool := &ReadTool{CWD: dir, Sandbox: sb, BrainDir: brain, FileTracker: ft}
	writeTool := &WriteTool{CWD: dir, Sandbox: sb, BrainDir: brain, FileTracker: ft}

	existing := filepath.Join(dir, "existing.txt")
	if err := os.WriteFile(existing, []byte("precious data\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Blind overwrite of existing unread file is blocked with helpful guidance.
	_, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "existing.txt",
		"content": "clobbered\n",
	}), nil)
	if err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Fatalf("expected unread-overwrite guard error, got %v", err)
	}
	if b, _ := os.ReadFile(existing); string(b) != "precious data\n" {
		t.Fatalf("guarded write mutated file: %q", string(b))
	}

	// 2. Explicit overwrite: true succeeds without reading first.
	if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":      "existing.txt",
		"content":   "intentional replace\n",
		"overwrite": true,
	}), nil); err != nil {
		t.Fatalf("overwrite: true must succeed: %v", err)
	}

	// 3. Another existing file: after read, write succeeds without overwrite: true.
	existing2 := filepath.Join(dir, "read_first.txt")
	if err := os.WriteFile(existing2, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "read_first.txt"}), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "read_first.txt",
		"content": "v2\n",
	}), nil); err != nil {
		t.Fatalf("overwrite of already-read file must succeed: %v", err)
	}

	// 4. Creating a brand-new file and overwriting a $BRAIN_DIR file are never blocked.
	if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "brand_new.txt",
		"content": "fresh\n",
	}), nil); err != nil {
		t.Fatalf("creating new file must succeed: %v", err)
	}
	brainFile := filepath.Join(brain, "scratch.md")
	if err := os.WriteFile(brainFile, []byte("old scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := writeTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    brainFile,
		"content": "new scratch\n",
	}), nil); err != nil {
		t.Fatalf("overwriting brain scratch file must succeed: %v", err)
	}
}

func TestTruncateTailBlankLineBugFix(t *testing.T) {
	t.Parallel()
	// Giant >maxBytes single line followed by a trailing blank line used to
	// return completely empty content because len(outputLinesArr) == 1.
	huge := strings.Repeat("A", 100) + "TAIL_MARKER"
	content := huge + "\n\n"
	tr := truncateTail(content, 2000, 32)
	if !tr.truncated || !tr.lastLinePartial {
		t.Fatalf("expected truncated partial line, got %+v", tr)
	}
	if !strings.Contains(tr.content, "TAIL_MARKER") {
		t.Fatalf("truncateTail dropped giant line due to trailing blank line: got %q", tr.content)
	}
	if len(tr.content) > 32 {
		t.Fatalf("truncateTail exceeded maxBytes=32: len=%d (%q)", len(tr.content), tr.content)
	}
}

func TestReadLevenshteinSuggestionsAndNestedAgentsDiscovery(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sub := filepath.Join(dir, "pkg", "auth")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("root agents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "AGENTS.md"), []byte("pkg rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "AGENTS.md"), []byte("auth rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "handler.go"), []byte("package auth\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "helpers.go"), []byte("package auth\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Typoed path gets Levenshtein "Did you mean:" suggestions while preserving os.ErrNotExist.
	tracker := NewNestedAgentsTracker(dir)
	var discoveredAll []NestedAgentsDoc
	rt := &ReadTool{
		CWD:          dir,
		Sandbox:      NewSandbox(dir),
		NestedAgents: tracker,
		OnNestedAgents: func(docs []NestedAgentsDoc) {
			discoveredAll = append(discoveredAll, docs...)
		},
	}
	_, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "pkg/auth/handlr.go"}), nil)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wrapped os.ErrNotExist, got %v", err)
	}
	if !strings.Contains(err.Error(), "Did you mean:") || !strings.Contains(err.Error(), "handler.go") {
		t.Fatalf("expected handler.go suggestion, got %q", err.Error())
	}

	// 2. First read inside pkg/auth discovers pkg/AGENTS.md and pkg/auth/AGENTS.md
	// (NOT root AGENTS.md); second read in same dir returns 0 new docs (deduped!).
	if _, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "pkg/auth/handler.go"}), nil); err != nil {
		t.Fatal(err)
	}
	if len(discoveredAll) != 2 {
		t.Fatalf("expected 2 nested AGENTS.md docs, got %d: %+v", len(discoveredAll), discoveredAll)
	}
	if discoveredAll[0].RelPath != "pkg/AGENTS.md" || discoveredAll[1].RelPath != "pkg/auth/AGENTS.md" {
		t.Fatalf("unexpected discovery order: %+v", discoveredAll)
	}
	if _, err := rt.Execute(context.Background(), mustJSON(t, map[string]any{"path": "pkg/auth/helpers.go"}), nil); err != nil {
		t.Fatal(err)
	}
	if len(discoveredAll) != 2 {
		t.Fatalf("nested AGENTS.md discovery must deduplicate per session, got %d", len(discoveredAll))
	}

	// 3. Per-directory AGENTS.md vs CLAUDE.md precedence:
	// - Subdir with both AGENTS.md and CLAUDE.md loads ONLY AGENTS.md (even across repeated reads).
	// - Subdir with only CLAUDE.md falls back to CLAUDE.md.
	bothDir := filepath.Join(dir, "both")
	claudeOnlyDir := filepath.Join(dir, "claude_only")
	if err := os.MkdirAll(bothDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeOnlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, "AGENTS.md"), []byte("BOTH_AGENTS_ONLY"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, "CLAUDE.md"), []byte("BOTH_CLAUDE_IGNORED"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, "a.go"), []byte("package both\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bothDir, "b.go"), []byte("package both\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeOnlyDir, "CLAUDE.md"), []byte("CLAUDE_ONLY_RULES"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeOnlyDir, "c.go"), []byte("package c\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t2 := NewNestedAgentsTracker(dir)
	d1 := t2.Discover(filepath.Join(bothDir, "a.go"))
	if len(d1) != 1 || d1[0].RelPath != "both/AGENTS.md" || d1[0].Content != "BOTH_AGENTS_ONLY" {
		t.Fatalf("expected only both/AGENTS.md on first read, got %+v", d1)
	}
	d2 := t2.Discover(filepath.Join(bothDir, "b.go"))
	if len(d2) != 0 {
		t.Fatalf("second read in both/ must NOT fall back to CLAUDE.md, got %+v", d2)
	}
	d3 := t2.Discover(filepath.Join(claudeOnlyDir, "c.go"))
	if len(d3) != 1 || d3[0].RelPath != "claude_only/CLAUDE.md" || d3[0].Content != "CLAUDE_ONLY_RULES" {
		t.Fatalf("expected claude_only/CLAUDE.md fallback, got %+v", d3)
	}

	// 4. Deleting both/AGENTS.md mid-session after it already loaded MUST NOT
	// cause both/CLAUDE.md to load on a subsequent read (directory-level seen key).
	if err := os.Remove(filepath.Join(bothDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if dAfterDelete := t2.Discover(filepath.Join(bothDir, "b.go")); len(dAfterDelete) != 0 {
		t.Fatalf("deleting both/AGENTS.md mid-session must NOT cause both/CLAUDE.md to load, got %+v", dAfterDelete)
	}

	// 5. AllowRead hook blocks nested AGENTS.md and CLAUDE.md reads before opening them.
	guardedDir := filepath.Join(dir, "guarded")
	if err := os.MkdirAll(guardedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardedDir, "AGENTS.md"), []byte("BLOCKED_AGENTS"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardedDir, "CLAUDE.md"), []byte("BLOCKED_CLAUDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(guardedDir, "secret.go"), []byte("package guarded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var checked []string
	t3 := NewNestedAgentsTracker(dir)
	t3.AllowRead = func(resolvedPath, rootDir string) bool {
		rel, err := filepath.Rel(rootDir, resolvedPath)
		if err != nil {
			return false
		}
		relSlash := filepath.ToSlash(rel)
		checked = append(checked, relSlash)
		return !strings.HasPrefix(relSlash, "guarded/")
	}
	if got := t3.Discover(filepath.Join(guardedDir, "secret.go")); len(got) != 0 {
		t.Fatalf("AllowRead=false must block nested AGENTS.md/CLAUDE.md, got %+v", got)
	}
	if len(checked) != 2 || checked[0] != "guarded/AGENTS.md" || checked[1] != "guarded/CLAUDE.md" {
		t.Fatalf("expected AllowRead to check guarded/AGENTS.md then guarded/CLAUDE.md, got %v", checked)
	}
	// Allowed directory still loads normally when AllowRead returns true.
	if got := t3.Discover(filepath.Join(claudeOnlyDir, "c.go")); len(got) != 1 || got[0].RelPath != "claude_only/CLAUDE.md" {
		t.Fatalf("expected claude_only/CLAUDE.md to pass AllowRead, got %+v", got)
	}
}

func TestInspectSymbolsOutlineAllLanguages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	samples := map[string]string{
		"srv.go": `package srv

const Port = 8080

type Server struct {
	Addr string
}

func NewServer(addr string) *Server {
	return &Server{Addr: addr}
}

func (s *Server) Start() error {
	return nil
}
`,
		"app.tsx": `export interface Props {
  name: string;
}

export class Widget {
  render() {
    return null;
  }
}

export const helper = (x: number) => {
  return x + 1;
};

export async function loadData() {
  return [];
}
`,
		"worker.py": `class Runner:
    def start(self):
        return True

async def main():
    return Runner().start()
`,
		"lib.rs": `pub struct Engine {
    id: u32,
}

impl Engine {
    pub fn run(&self) -> bool {
        true
    }
}

pub async fn boot() {}
`,
		"guide.md": "# Title\nIntro\n\n```bash\n# not a heading\n```\n\n## Setup\nSteps\n\n### Details\nMore\n",
	}
	for name, body := range samples {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tool := &InspectTool{CWD: dir, Sandbox: NewSandbox(dir)}

	checks := []struct {
		file  string
		wants []string
		deny  []string
	}{
		{"srv.go", []string{"package srv", "type Server struct", "func NewServer(addr string) *Server", "func (*Server) Start() error"}, nil},
		{"app.tsx", []string{"interface Props", "class Widget", "Widget.render()", "const helper", "function loadData"}, nil},
		{"worker.py", []string{"class Runner", "def Runner.start", "async def main"}, nil},
		{"lib.rs", []string{"struct Engine", "impl Engine", "fn Engine::run", "fn boot"}, nil},
		{"guide.md", []string{"# Title", "## Setup", "### Details"}, []string{"# not a heading"}},
	}

	for _, tc := range checks {
		res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
			"path":    tc.file,
			"symbols": true,
		}), nil)
		if err != nil {
			t.Fatalf("%s inspect symbols error: %v", tc.file, err)
		}
		got := envBody(t, res)
		if envAttr(res, "mode") != "symbols" {
			t.Fatalf("%s expected mode=symbols, got %q", tc.file, envAttr(res, "mode"))
		}
		for _, w := range tc.wants {
			if !strings.Contains(got, w) {
				t.Errorf("%s outline missing %q:\n%s", tc.file, w, got)
			}
		}
		for _, d := range tc.deny {
			if strings.Contains(got, d) {
				t.Errorf("%s outline must not include %q:\n%s", tc.file, d, got)
			}
		}
	}

	// Also works via mode: "symbols" on a directory.
	dirRes, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": ".",
		"mode": "symbols",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	dirGot := envBody(t, dirRes)
	if !strings.Contains(dirGot, "srv.go") || !strings.Contains(dirGot, "guide.md") {
		t.Fatalf("directory symbols outline missing files:\n%s", dirGot)
	}
}

type bgAwaitPreviewHost struct {
	wake   chan struct{}
	status string
	label  string
	log    BgCheckResult
}

func (h *bgAwaitPreviewHost) WaitForAnyJob(string, <-chan struct{}) <-chan struct{} {
	return h.wake
}

func (h *bgAwaitPreviewHost) BgTaskStatus(string, string) (string, string, bool) {
	return h.status, h.label, true
}

func (h *bgAwaitPreviewHost) ReadBackgroundTask(_, _ string, offset, limit int) (BgCheckResult, error) {
	return h.log, nil
}

func TestShellAndBackgroundErgonomics(t *testing.T) {
	t.Parallel()

	// 1. Default AutoBackgroundAfter is 45s (when env var is unset).
	if os.Getenv("ICD_AUTOBG_AFTER") == "" && AutoBackgroundAfter != 45*time.Second {
		t.Fatalf("default AutoBackgroundAfter = %s, want 45s", AutoBackgroundAfter)
	}

	// 2. bg_await caps max_wait_seconds at 270s and returns inline diagnostic preview on completion.
	var schema map[string]any
	if err := json.Unmarshal((&BgAwaitTool{}).Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	maxWait := props["max_wait_seconds"].(map[string]any)
	if got := maxWait["maximum"]; got != float64(270) {
		t.Fatalf("bg_await max_wait_seconds schema maximum = %v, want 270", got)
	}

	var bigLog strings.Builder
	for i := 1; i <= 120; i++ {
		if i == 60 {
			bigLog.WriteString("--- FAIL: TestImportantAuth (0.02s)\n")
			bigLog.WriteString("    auth_test.go:42: expected token valid\n")
		} else {
			bigLog.WriteString("ok step line output\n")
		}
	}
	wake := make(chan struct{})
	close(wake)
	host := &bgAwaitPreviewHost{
		wake:   wake,
		status: "running",
		label:  "go test ./...",
		log: BgCheckResult{
			Found:    true,
			Kind:     "bash",
			Label:    "go test ./...",
			Status:   "error",
			ExitCode: 1,
			Text:     strings.TrimSuffix(bigLog.String(), "\n"),
			From:     1,
			To:       120,
			Total:    120,
		},
	}
	bgAwait := &BgAwaitTool{Host: host, SessionID: "s1"}
	res, err := bgAwait.Execute(context.Background(), mustJSON(t, map[string]any{
		"max_wait_seconds": 600, // clamped to 270s, wakes immediately
		"waiting_for":      "bg_1234",
		"summary":          "Wait for unit tests",
	}), nil)
	if err != nil {
		t.Fatalf("bg_await failed: %v", err)
	}
	if envAttr(res, "status") != "woken_early" || envAttr(res, "exit") != "1" {
		t.Fatalf("unexpected bg_await attrs: %+v", res.Attrs)
	}
	preview := envBody(t, res)
	if !strings.Contains(preview, "--- FAIL: TestImportantAuth") || !strings.Contains(preview, "auth_test.go:42") {
		t.Fatalf("bg_await must inline arrival_spill diagnostic preview on finish, got:\n%s", preview)
	}

	// 3. Optional summary auto-derivation on bash and exec_script.
	dir := t.TempDir()
	jsTool := &ExecScriptTool{CWD: dir, Sandbox: NewSandbox(dir)}
	resJS, err := jsTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":     "return 40 + 2",
		"readonly": true,
	}), nil)
	if err != nil || strings.TrimSpace(envBody(t, resJS)) != "42" {
		t.Fatalf("exec_script without summary failed: err=%v body=%q", err, envBody(t, resJS))
	}
	if s := deriveCommandSummary("  # comment\n  go test ./packages/agent/tools/...  "); !strings.Contains(s, "go test") {
		t.Fatalf("unexpected derived command summary: %q", s)
	}
}
