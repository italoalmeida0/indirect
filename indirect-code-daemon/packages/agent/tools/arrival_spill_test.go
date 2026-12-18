package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
)

func TestArrivalSpillPreviewStructureAndBounds(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	for i := 1; i <= 500; i++ {
		switch i {
		case 180:
			sb.WriteString("step 180: completed 200 checks with 0 errors and 0 failed assertions\n")
		case 240:
			sb.WriteString("--- FAIL: TestSessionCompactionReplay (0.08s)\n")
		case 241:
			sb.WriteString("    replay_test.go:92: error: expected KeepFrom=18, got 4\n")
		default:
			fmt.Fprintf(&sb, "line-%03d: building package shard worker output payload segment %s\n", i, strings.Repeat("x", 32))
		}
	}
	full := sb.String()
	if len(full) <= ArrivalSpillThresholdBytes {
		t.Fatalf("fixture too small (%d bytes), must exceed %d", len(full), ArrivalSpillThresholdBytes)
	}

	spillPath := "/brain/session-1/tool-call_1.log"
	preview, lines, bytesCount := buildArrivalSpillPreview(full, spillPath)
	if lines != 500 || bytesCount != len(full) {
		t.Fatalf("counts = (%d lines, %d bytes), want (500, %d)", lines, bytesCount, len(full))
	}
	if len(preview) > arrivalSpillMaxPreviewBytes {
		t.Fatalf("preview exceeded 6KB ceiling: got %d bytes", len(preview))
	}
	if len(preview) < 2500 {
		t.Fatalf("preview unexpectedly tiny: got %d bytes", len(preview))
	}

	// Head 35 lines present; line 36 is in middle (omitted unless near error).
	if !strings.Contains(preview, "line-001:") || !strings.Contains(preview, "line-035:") {
		t.Fatalf("expected head 35 lines in preview:\n%s", preview)
	}
	if strings.Contains(preview, "line-036:") {
		t.Fatalf("line 36 should be in omitted middle:\n%s", preview)
	}
	// Benign "0 errors and 0 failed" at L180 must NOT be extracted as an error span.
	if strings.Contains(preview, "step 180:") {
		t.Fatalf("benign '0 errors' line should not be extracted as diagnostic:\n%s", preview)
	}
	// Real failure at L240-L241 MUST be extracted with ±2 context (L238..L243)!
	for _, want := range []string{
		"L238: line-238:",
		"L239: line-239:",
		"L240: --- FAIL: TestSessionCompactionReplay (0.08s)",
		"L241:     replay_test.go:92: error: expected KeepFrom=18, got 4",
		"L242: line-242:",
		"L243: line-243:",
	} {
		if !strings.Contains(preview, want) {
			t.Fatalf("preview missing extracted diagnostic/context %q:\n%s", want, preview)
		}
	}
	// Tail 25 lines (L476..L500) present.
	if !strings.Contains(preview, "line-476:") || !strings.Contains(preview, "line-500:") {
		t.Fatalf("expected tail 25 lines in preview:\n%s", preview)
	}
	// Exact saved-file footer present.
	wantFooter := fmt.Sprintf("[Full output saved to %s (500 lines, %d bytes) — use read/search on this file if more lines are needed]", spillPath, len(full))
	if !strings.HasSuffix(preview, wantFooter) {
		t.Fatalf("preview missing exact footer:\nwant suffix: %s\ngot:\n%s", wantFooter, preview)
	}
}

func TestArrivalSpillSingleGiantMinifiedLineAndSanitization(t *testing.T) {
	t.Parallel()
	brainDir := t.TempDir()
	giant := `{"items":[` + strings.Repeat(`{"key":"🔥日本語value","ok":true},`, 1100) + `{"end":1}]}`
	if len(giant) <= ArrivalSpillThresholdBytes {
		t.Fatalf("giant payload must exceed 20KB, got %d", len(giant))
	}

	// Hostile call ID with path traversal characters must sanitize inside BrainDir.
	ctx := core.WithToolCallID(context.Background(), "../../outside/evil:call*id?99")
	res, ok := maybeSpillOutput(ctx, brainDir, giant)
	if !ok {
		t.Fatal("expected spill to succeed")
	}
	if filepath.Dir(res.Path) != filepath.Clean(brainDir) {
		t.Fatalf("spilled file escaped brainDir: %s (brain=%s)", res.Path, brainDir)
	}
	if len(res.Preview) > arrivalSpillMaxPreviewBytes || !utf8.ValidString(res.Preview) {
		t.Fatalf("invalid or oversized preview: len=%d utf8=%v", len(res.Preview), utf8.ValidString(res.Preview))
	}
	diskBytes, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskBytes) != giant {
		t.Fatalf("spilled file is not byte-for-byte lossless (got %d bytes, want %d)", len(diskBytes), len(giant))
	}
}

func TestBashToolArrivalSpillLosslessAbove50KB(t *testing.T) {

	if currentShell().path == "" {
		SetShellOverride("synthetic-shell", "-c", true)
		t.Cleanup(ClearShellOverride)
	}

	// Build a >65KB multi-line payload so outputAccumulator crosses its 50KB
	// tempFile threshold AND arrival spill (>20KB) captures 100% of bytes!
	var expected strings.Builder
	for i := 1; i <= 900; i++ {
		if i == 420 {
			expected.WriteString("panic: runtime error: slice bounds out of range [9:4]\n")
		} else {
			fmt.Fprintf(&expected, "bash-row-%04d: %s\n", i, strings.Repeat("z", 64))
		}
	}
	fullExpected := expected.String()
	if len(fullExpected) <= 60*1024 {
		t.Fatalf("expected >60KB payload, got %d", len(fullExpected))
	}

	starter := func(_ context.Context, _ ExecSpec) (*Proc, error) {
		exited := make(chan struct{})
		close(exited)
		return &Proc{
			PID:    4242,
			Exited: exited,
			Wait:   func() error { return nil },
			Stop:   func() {},
			Pump: func(_ <-chan struct{}, consume func([]byte)) {
				// Feed in 8KB chunks to exercise chunk + tempFile streaming.
				raw := []byte(fullExpected)
				for off := 0; off < len(raw); off += 8192 {
					end := off + 8192
					if end > len(raw) {
						end = len(raw)
					}
					consume(raw[off:end])
				}
			},
			Cleanup: func(bool) {},
		}, nil
	}

	dir := t.TempDir()
	brainDir := t.TempDir()
	tool := &BashTool{
		CWD:      dir,
		Sandbox:  NewSandbox(dir),
		Starter:  starter,
		BrainDir: brainDir,
	}

	ctx := core.WithToolCallID(context.Background(), "call_bash_spill_1")
	res, err := tool.Execute(ctx, mustJSON(t, map[string]any{"command": "go test ./...", "summary": "Go unit test run"}), nil)
	if err != nil {
		t.Fatal(err)
	}

	wantPath := filepath.Join(brainDir, "tool-call_bash_spill_1.log")
	savedBytes, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("expected spilled log at %s: %v", wantPath, err)
	}
	if string(savedBytes) != fullExpected {
		t.Fatalf("spilled bash file mismatch: got %d bytes, want %d bytes", len(savedBytes), len(fullExpected))
	}

	llmBody := envBody(t, res)
	if len(llmBody) > arrivalSpillMaxPreviewBytes {
		t.Fatalf("LLM preview exceeded 6KB: %d bytes", len(llmBody))
	}
	for _, needle := range []string{
		"bash-row-0001:",
		"panic: runtime error: slice bounds out of range",
		"bash-row-0900:",
		wantPath,
	} {
		if !strings.Contains(llmBody, needle) {
			t.Fatalf("bash preview missing %q:\n%s", needle, llmBody)
		}
	}

	details := res.Details.(map[string]any)
	detOut, _ := details["output"].(string)
	if len(detOut) == 0 || len(detOut) > maxInlineToolDetailBytes || !utf8.ValidString(detOut) {
		t.Fatalf("UI Details[output] invalid cap: len=%d max=%d utf8=%v", len(detOut), maxInlineToolDetailBytes, utf8.ValidString(detOut))
	}
	if !strings.Contains(detOut, "bash-row-0001:") || !strings.Contains(detOut, "bash-row-0900:") {
		t.Fatalf("UI Details[output] missing head/tail preview")
	}
	if details["full_output_path"] != wantPath || details["spill_path"] != wantPath {
		t.Fatalf("UI Details[full_output_path/spill_path] = %v / %v, want %s", details["full_output_path"], details["spill_path"], wantPath)
	}
	if details["truncated"] != true {
		t.Fatalf("UI Details[truncated] = %v, want true", details["truncated"])
	}
	assertSpillEnvelopeAttrs(t, res, "tool-call_bash_spill_1.log", 900, len(fullExpected))
}

func TestExecScriptToolArrivalSpill(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	brainDir := t.TempDir()
	tool := &ExecScriptTool{
		CWD:      dir,
		Sandbox:  NewSandbox(dir),
		BrainDir: brainDir,
	}

	ctx := core.WithToolCallID(context.Background(), "call_js_spill_7")
	code := `
		const pad = "q".repeat(55);
		for (let i = 1; i <= 450; i++) {
			if (i === 210) {
				console.log("ERROR: schema checksum mismatch on migration 14");
			} else {
				console.log("js-line-" + String(i).padStart(4, "0") + " " + pad);
			}
		}
	`
	res, err := tool.Execute(ctx, mustJSON(t, map[string]any{"code": code, "summary": "Schema migration output test"}), nil)
	if err != nil {
		t.Fatal(err)
	}

	wantPath := filepath.Join(brainDir, "tool-call_js_spill_7.log")
	savedBytes, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("expected spilled exec_script log at %s: %v", wantPath, err)
	}
	if len(savedBytes) <= ArrivalSpillThresholdBytes {
		t.Fatalf("expected >20KB saved output, got %d bytes", len(savedBytes))
	}
	if !strings.Contains(string(savedBytes), "js-line-0001") || !strings.Contains(string(savedBytes), "js-line-0450") {
		t.Fatalf("saved exec_script log incomplete")
	}

	llmBody := envBody(t, res)
	if len(llmBody) > arrivalSpillMaxPreviewBytes {
		t.Fatalf("exec_script preview exceeded 6KB: %d bytes", len(llmBody))
	}
	if !strings.Contains(llmBody, "ERROR: schema checksum mismatch") || !strings.Contains(llmBody, wantPath) {
		t.Fatalf("exec_script preview missing extracted error or path:\n%s", llmBody)
	}

	det := res.Details.(map[string]any)
	if det["output"] != string(savedBytes) {
		t.Fatalf("UI Details[output] must retain full lossless output")
	}
	assertSpillEnvelopeAttrs(t, res, "tool-call_js_spill_7.log", countLogicalLines(string(savedBytes)), len(savedBytes))
}

func TestFetchURLToolArrivalSpillAndReadToolExemption(t *testing.T) {
	t.Parallel()

	var docBuilder strings.Builder
	for i := 1; i <= 420; i++ {
		if i == 200 {
			docBuilder.WriteString("FATAL: upstream OpenAPI contract validation failed\n")
		} else {
			fmt.Fprintf(&docBuilder, "doc-line-%04d: %s\n", i, strings.Repeat("m", 56))
		}
	}
	fullDoc := strings.TrimSpace(docBuilder.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(fullDoc))
	}))
	defer srv.Close()

	dir := t.TempDir()
	brainDir := t.TempDir()
	fetchTool := &FetchURLTool{
		CWD:               dir,
		Sandbox:           NewSandbox(dir),
		Client:            srv.Client(),
		TestAllowLoopback: true,
		BrainDir:          brainDir,
	}

	ctx := core.WithToolCallID(context.Background(), "call_fetch_spill_9")
	res, err := fetchTool.Execute(ctx, mustJSON(t, map[string]any{"url": srv.URL + "/spec.txt"}), nil)
	if err != nil {
		t.Fatal(err)
	}

	wantPath := filepath.Join(brainDir, "tool-call_fetch_spill_9.log")
	savedBytes, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("expected spilled fetch_url log at %s: %v", wantPath, err)
	}
	if string(savedBytes) != fullDoc {
		t.Fatalf("fetch_url spilled file mismatch (got %d bytes, want %d)", len(savedBytes), len(fullDoc))
	}
	preview := envBody(t, res)
	if len(preview) > arrivalSpillMaxPreviewBytes || !strings.Contains(preview, "FATAL: upstream OpenAPI") || !strings.Contains(preview, wantPath) {
		t.Fatalf("fetch_url preview invalid:\n%s", preview)
	}
	det := res.Details.(map[string]any)
	if det["content"] != fullDoc {
		t.Fatalf("fetch_url UI Details[content] lost full lossless body")
	}
	assertSpillEnvelopeAttrs(t, res, "tool-call_fetch_spill_9.log", 420, len(fullDoc))

	// ReadTool MUST NEVER apply arrival spill even on >20KB files with BrainDir set!
	readBrain := t.TempDir()
	bigFile := filepath.Join(dir, "big.go")
	if err := os.WriteFile(bigFile, []byte(fullDoc+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	_ = &mu
	readTool := &ReadTool{
		CWD:      dir,
		Sandbox:  NewSandbox(dir),
		BrainDir: readBrain,
	}
	readRes, err := readTool.Execute(core.WithToolCallID(context.Background(), "call_read_1"), mustJSON(t, map[string]any{
		"path": "big.go",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(readBrain)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("ReadTool must NEVER spill to BrainDir, found %d files", len(entries))
	}
	if got := envBody(t, readRes); strings.Contains(got, "[Full output saved to") || len(got) <= ArrivalSpillThresholdBytes {
		t.Fatalf("ReadTool unexpectedly truncated/spilled output (len=%d)", len(got))
	}
}

func TestArrivalSpillTimestampedErrorCodeSurvivesSecondPass(t *testing.T) {
	t.Parallel()
	var sb strings.Builder
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&sb, "[2026-11-11T12:00:00Z] [INFO] worker-%03d processing pipeline batch checkpoint status=nominal bytes=4096\n", i)
	}
	sb.WriteString("[2026-11-11T12:00:01Z] [ERROR] FATAL_LSM_SPILL_CODE_8841: corrupted WAL segment header in partition-7\n")
	for i := 222; i <= 450; i++ {
		fmt.Fprintf(&sb, "[2026-11-11T12:00:02Z] [INFO] worker-%03d post-run telemetry flush completed status=nominal bytes=4096\n", i)
	}
	full := sb.String()
	spillPath := "/brain/sess-x/tool-call_99.log"
	preview, _, _ := buildArrivalSpillPreview(full, spillPath)
	if len(preview) > arrivalSpillMaxPreviewBytes {
		t.Fatalf("preview exceeded 6KB ceiling: got %d bytes", len(preview))
	}
	if !strings.Contains(preview, "FATAL_LSM_SPILL_CODE_8841: corrupted WAL segment header in partition-7") {
		t.Fatalf("second-pass preview clipped middle timestamped error identifier:\n%s", preview)
	}
	if !strings.Contains(preview, "[Full output saved to "+spillPath) {
		t.Fatalf("preview missing saved-file footer:\n%s", preview)
	}
}

func assertSpillEnvelopeAttrs(t *testing.T, res core.ToolResult, wantFile string, wantLines, wantBytes int) {
	t.Helper()
	if got := envAttr(res, "truncated"); got != "true" {
		t.Fatalf("attr truncated = %q, want \"true\"", got)
	}
	if got := envAttr(res, "spilled"); got != "true" {
		t.Fatalf("attr spilled = %q, want \"true\"", got)
	}
	gotFile := envAttr(res, "spill_file")
	if gotFile != wantFile {
		t.Fatalf("attr spill_file = %q, want %q", gotFile, wantFile)
	}
	if strings.ContainsAny(gotFile, `/\`) {
		t.Fatalf("attr spill_file leaked host path separator: %q", gotFile)
	}
	if got := envAttr(res, "spill_lines"); got != strconv.Itoa(wantLines) {
		t.Fatalf("attr spill_lines = %q, want %d", got, wantLines)
	}
	if got := envAttr(res, "spill_bytes"); got != strconv.Itoa(wantBytes) {
		t.Fatalf("attr spill_bytes = %q, want %d", got, wantBytes)
	}
}

func TestApplySpillAttrsContract(t *testing.T) {
	t.Parallel()
	in := []core.Attr{
		{Key: "exit", Value: "0"},
		{Key: "duration", Value: "1.2s"},
		{Key: "page", Value: "100-500/500"},
		{Key: "next", Value: "501"},
		{Key: "partial_last_line", Value: "4KB"},
		{Key: "dropped_bytes", Value: "1024"},
		{Key: "info", Value: "no output"},
		{Key: "spilled", Value: "true"},
	}
	out := applySpillAttrs(in, arrivalSpillResult{
		Path:  filepath.Join(t.TempDir(), "nested", "tool-call_123.log"),
		Lines: 1420,
		Bytes: 88320,
	})
	res := core.ToolResult{Attrs: out}
	assertSpillEnvelopeAttrs(t, res, "tool-call_123.log", 1420, 88320)
	if envAttr(res, "exit") != "0" || envAttr(res, "duration") != "1.2s" {
		t.Fatalf("applySpillAttrs dropped command attrs: %+v", out)
	}
	for _, stripped := range []string{"page", "next", "partial_last_line", "dropped_bytes", "info"} {
		if envAttr(res, stripped) != "" {
			t.Fatalf("applySpillAttrs failed to strip superseded attr %q: %+v", stripped, out)
		}
	}
	spilledCount := 0
	for _, a := range out {
		if a.Key == "spilled" {
			spilledCount++
		}
	}
	if spilledCount != 1 {
		t.Fatalf("expected exactly 1 spilled attr, got %d in %+v", spilledCount, out)
	}
}

func TestMultiKBAndMultiMBDetailsCappedForExecScriptAndFetchURL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	brainDir := t.TempDir()

	// 1. exec_script producing ~200 KiB with multi-byte UTF-8 characters.
	jsTool := &ExecScriptTool{
		CWD:      dir,
		Sandbox:  NewSandbox(dir),
		BrainDir: brainDir,
	}
	jsCode := `
		const row = "λ-metric-🔥-value-" + "x".repeat(160);
		console.log("JS_HEAD_SENTINEL");
		for (let i = 0; i < 1100; i++) {
			console.log(i + ":" + row);
		}
		console.log("JS_TAIL_SENTINEL");
	`
	jsRes, err := jsTool.Execute(core.WithToolCallID(context.Background(), "call_js_big_det"), mustJSON(t, map[string]any{"code": jsCode, "summary": "Large UTF-8 output test"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	jsDet := jsRes.Details.(map[string]any)
	jsOut, _ := jsDet["output"].(string)
	if len(jsOut) == 0 || len(jsOut) > maxInlineToolDetailBytes || !utf8.ValidString(jsOut) {
		t.Fatalf("exec_script Details[output] invalid cap: len=%d max=%d utf8=%v", len(jsOut), maxInlineToolDetailBytes, utf8.ValidString(jsOut))
	}
	if !strings.Contains(jsOut, "JS_HEAD_SENTINEL") || !strings.Contains(jsOut, "JS_TAIL_SENTINEL") {
		t.Fatalf("exec_script Details[output] missing head/tail sentinels")
	}
	if jsDet["truncated"] != true || jsDet["spill_path"] == "" {
		t.Fatalf("exec_script Details missing truncated/spill_path: %+v", jsDet)
	}

	// 2. fetch_url returning ~1.2 MiB payload (previously duplicated into both output and content = 2.4 MiB!).
	var bigDoc strings.Builder
	bigDoc.WriteString("# Large Architecture Spec\nFETCH_HEAD_SENTINEL\n")
	chunk := "§-utf8-🚀-" + strings.Repeat("k", 240) + "\n"
	for bigDoc.Len() < 1200*1024 {
		bigDoc.WriteString(chunk)
	}
	bigDoc.WriteString("FETCH_TAIL_SENTINEL\n")
	docStr := strings.TrimSpace(bigDoc.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte(docStr))
	}))
	defer srv.Close()

	fetchTool := &FetchURLTool{
		CWD:               dir,
		Sandbox:           NewSandbox(dir),
		Client:            srv.Client(),
		TestAllowLoopback: true,
		BrainDir:          brainDir,
	}
	fRes, err := fetchTool.Execute(core.WithToolCallID(context.Background(), "call_fetch_big_det"), mustJSON(t, map[string]any{"url": srv.URL + "/arch.md"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	fDet := fRes.Details.(map[string]any)
	for _, key := range []string{"output", "content"} {
		val, _ := fDet[key].(string)
		if len(val) == 0 || len(val) > maxInlineToolDetailBytes || !utf8.ValidString(val) {
			t.Fatalf("fetch_url Details[%s] invalid cap: len=%d max=%d utf8=%v", key, len(val), maxInlineToolDetailBytes, utf8.ValidString(val))
		}
		if !strings.Contains(val, "FETCH_HEAD_SENTINEL") || !strings.Contains(val, "FETCH_TAIL_SENTINEL") {
			t.Fatalf("fetch_url Details[%s] missing head/tail sentinels", key)
		}
	}
	if fDet["title"] != "Large Architecture Spec" {
		t.Fatalf("fetch_url Details[title] = %v, want Large Architecture Spec", fDet["title"])
	}
	if fDet["truncated"] != true || fDet["spill_path"] == "" {
		t.Fatalf("fetch_url Details missing truncated/spill_path: %+v", fDet)
	}
}

func TestCollapseCarriageReturnsCasesAndLosslessSpill(t *testing.T) {

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain_no_cr", "hello\nworld\n", "hello\nworld\n"},
		{"crlf_normalized", "line1\r\nline2\r\n", "line1\nline2\n"},
		{"curl_progress", "  0% 0.0k\r 45% 2.1M\r100% 4.8M done\n", "100% 4.8M done\n"},
		{"pip_pytest_multiline", "Collecting pkg\r\n  10% |#   |\r  50% |### |\r 100% |#####| done\r\ntest_a.py .\rtest_a.py ..F\r\nFAILED test_a.py::test_x\n", "Collecting pkg\n 100% |#####| done\ntest_a.py ..F\nFAILED test_a.py::test_x\n"},
		{"trailing_cr", "Downloading 100%\r", "Downloading 100%"},
		{"trailing_multiple_cr", "frame1\rframe2\r\r\r", "frame2"},
		{"all_empty_cr_segments", "\r\r\r", ""},
		{"mixed_empty_cr_line", "ok\n\r\r\nend", "ok\n\nend"},
	}
	for _, tc := range cases {
		if got := CollapseCarriageReturns(tc.in); got != tc.want {
			t.Errorf("%s: CollapseCarriageReturns(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}

	// Verify BashTool collapses inline CR progress bars AND keeps raw lossless log on disk when spilled.
	if currentShell().path == "" {
		SetShellOverride("synthetic-shell", "-c", true)
		t.Cleanup(ClearShellOverride)
	}
	makeStarter := func(payload string) Starter {
		return func(_ context.Context, _ ExecSpec) (*Proc, error) {
			exited := make(chan struct{})
			close(exited)
			return &Proc{
				PID:    1001,
				Exited: exited,
				Wait:   func() error { return nil },
				Stop:   func() {},
				Pump: func(_ <-chan struct{}, consume func([]byte)) {
					consume([]byte(payload))
				},
				Cleanup: func(bool) {},
			}, nil
		}
	}

	// Inline (< 20KB) bash output collapses progress bar frames.
	inlinePayload := "Downloading...\n  10% [==        ]\r  50% [=====     ]\r 100% [==========]\nDone\n"
	dir := t.TempDir()
	bashInline := &BashTool{CWD: dir, Sandbox: NewSandbox(dir), Starter: makeStarter(inlinePayload)}
	resInline, err := bashInline.Execute(context.Background(), mustJSON(t, map[string]any{"command": "curl -O x"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	bodyInline := envBody(t, resInline)
	if strings.Contains(bodyInline, "10%") || strings.Contains(bodyInline, "50%") || !strings.Contains(bodyInline, "100% [==========]") {
		t.Fatalf("inline bash output failed to collapse CR frames: %q", bodyInline)
	}

	// Spilled (> 20KB) bash output keeps raw lossless CR frames on disk, collapses preview!
	var bigCR strings.Builder
	bigCR.WriteString("start\n")
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&bigCR, "progress frame %04d/0600 %s\r", i, strings.Repeat("=", 24))
	}
	bigCR.WriteString("progress frame 0600/0600 COMPLETE\nfinished ok\n")
	rawBig := bigCR.String()
	if len(rawBig) <= ArrivalSpillThresholdBytes {
		t.Fatalf("fixture too small: %d", len(rawBig))
	}
	brainDir := t.TempDir()
	bashSpill := &BashTool{CWD: dir, Sandbox: NewSandbox(dir), Starter: makeStarter(rawBig), BrainDir: brainDir}
	resSpill, err := bashSpill.Execute(core.WithToolCallID(context.Background(), "call_cr_spill"), mustJSON(t, map[string]any{"command": "pip install x"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	diskRaw, err := os.ReadFile(filepath.Join(brainDir, "tool-call_cr_spill.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(diskRaw) != rawBig {
		t.Fatalf("spilled disk log was mutated: got %d bytes, want %d bytes lossless", len(diskRaw), len(rawBig))
	}
	previewSpill := envBody(t, resSpill)
	if strings.Contains(previewSpill, "frame 0001") || strings.Contains(previewSpill, "frame 0300") {
		t.Fatalf("spilled preview did not collapse CR frames:\n%s", previewSpill)
	}
	if !strings.Contains(previewSpill, "progress frame 0600/0600 COMPLETE") || !strings.Contains(previewSpill, "finished ok") {
		t.Fatalf("spilled preview lost final CR frame:\n%s", previewSpill)
	}

	// Inline run_code collapses CR progress frames as well.
	jsTool := &ExecScriptTool{CWD: dir, Sandbox: NewSandbox(dir)}
	jsRes, err := jsTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code": `process.stdout.write("step 1\rstep 2\rstep 3 final\n");`,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	jsBody := envBody(t, jsRes)
	if strings.Contains(jsBody, "step 1") || strings.Contains(jsBody, "step 2") || strings.TrimSpace(jsBody) != "step 3 final" {
		t.Fatalf("run_code inline output did not collapse CR frames: %q", jsBody)
	}
}

func TestArrivalSpillJSONArrayStructuralPreview(t *testing.T) {
	t.Parallel()
	// 1. Valid top-level JSON array with 64-bit integer IDs (> 2^53), benign "error":null rows,
	//    and 4 distinct error/failure markers (should extract at most 3 from middle).
	var sb strings.Builder
	sb.WriteString("[\n")
	totalElems := 260
	for i := 0; i < totalElems; i++ {
		if i > 0 {
			sb.WriteString(",\n")
		}
		switch i {
		case 0:
			sb.WriteString(`  {"id":9007199254740993,"name":"first-record","error":null,"failed":false,"pad":"` + strings.Repeat("a", 60) + `"}`)
		case 40:
			sb.WriteString(`  {"id":9007199254740995,"status":"ERROR","detail":"rate limited","pad":"` + strings.Repeat("b", 40) + `"}`)
		case 95:
			sb.WriteString(`  {"id":9007199254740997,"result":"job FAILED on shard 3","pad":"` + strings.Repeat("c", 40) + `"}`)
		case 150:
			sb.WriteString(`  {"id":9007199254740999,"exception":"NullPointerException at Worker.java:88","pad":"` + strings.Repeat("d", 40) + `"}`)
		case 200:
			sb.WriteString(`  {"id":9007199254741001,"error":"fourth error should be capped at 3","pad":"` + strings.Repeat("e", 40) + `"}`)
		case totalElems - 1:
			sb.WriteString(`  {"id":9007199254741999,"name":"last-record","error":null,"pad":"` + strings.Repeat("z", 60) + `"}`)
		default:
			fmt.Fprintf(&sb, `  {"id":%d,"status":"ok","error":null,"failed":0,"msg":"nominal item %03d","pad":"%s"}`, 1000+i, i, strings.Repeat("m", 50))
		}
	}
	sb.WriteString("\n]\n")
	rawJSON := sb.String()
	if len(rawJSON) <= ArrivalSpillThresholdBytes {
		t.Fatalf("JSON array fixture too small: %d bytes", len(rawJSON))
	}

	brainDir := t.TempDir()
	res, ok := maybeSpillOutput(core.WithToolCallID(context.Background(), "call_json_arr_1"), brainDir, rawJSON)
	if !ok {
		t.Fatal("expected JSON array spill to succeed")
	}
	diskBytes, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(diskBytes) != rawJSON {
		t.Fatalf("spilled JSON file is not byte-exact lossless")
	}
	if len(res.Preview) > arrivalSpillMaxPreviewBytes || !utf8.ValidString(res.Preview) {
		t.Fatalf("JSON preview exceeded ceiling or invalid UTF-8: len=%d", len(res.Preview))
	}

	// Verify element count, byte size, lossless path, byte-exact 64-bit integer IDs, [0], 3 error elements, and [N-1].
	for _, want := range []string{
		fmt.Sprintf("[JSON array: %d elements, %d bytes", totalElems, len(rawJSON)),
		"[0]:",
		"9007199254740993",
		"[40]:",
		"9007199254740995",
		"[95]:",
		"9007199254740997",
		"[150]:",
		"9007199254740999",
		fmt.Sprintf("[%d]:", totalElems-1),
		"9007199254741999",
		res.Path,
	} {
		if !strings.Contains(res.Preview, want) {
			t.Fatalf("JSON array preview missing %q:\n%s", want, res.Preview)
		}
	}
	// 4th error element [200] must NOT be included (capped at 3 error elements).
	if strings.Contains(res.Preview, "fourth error should be capped at 3") {
		t.Fatalf("JSON array preview exceeded 3 extracted error elements:\n%s", res.Preview)
	}
	// Benign "error":null row [1] must NOT be mistaken for an error element.
	if strings.Contains(res.Preview, "[1]:") {
		t.Fatalf("benign error:null row [1] falsely extracted as error:\n%s", res.Preview)
	}

	// 2. Huge element capping: element [0] and [N-1] each >15KB must be capped cleanly within 6KB total.
	hugeArr := fmt.Sprintf(`[{"id":9007199254740993,"blob":"%s"},{"id":2,"error":"bad","blob":"%s"},{"id":9007199254741005,"blob":"%s"}]`,
		strings.Repeat("🚀x", 5000),
		strings.Repeat("e", 5000),
		strings.Repeat("z", 5000),
	)
	hugeRes, ok := maybeSpillOutput(core.WithToolCallID(context.Background(), "call_json_huge_1"), brainDir, hugeArr)
	if !ok {
		t.Fatal("expected huge JSON array spill to succeed")
	}
	if len(hugeRes.Preview) > arrivalSpillMaxPreviewBytes || !utf8.ValidString(hugeRes.Preview) {
		t.Fatalf("huge JSON preview invalid: len=%d utf8=%v", len(hugeRes.Preview), utf8.ValidString(hugeRes.Preview))
	}
	for _, want := range []string{"[JSON array: 3 elements", "9007199254740993", "9007199254741005", "[element truncated", hugeRes.Path} {
		if !strings.Contains(hugeRes.Preview, want) {
			t.Fatalf("huge JSON preview missing %q:\n%s", want, hugeRes.Preview)
		}
	}

	// 3. Malformed JSON starting with '[' gracefully falls back to head/middle/tail diagnostic preview.
	var broken strings.Builder
	broken.WriteString("[\n")
	for i := 1; i <= 400; i++ {
		if i == 200 {
			broken.WriteString("  ERROR: invalid trailing token here\n")
		} else {
			fmt.Fprintf(&broken, "  {\"row\": %d, \"pad\": \"%s\"},\n", i, strings.Repeat("k", 48))
		}
	}
	broken.WriteString("]\n") // trailing comma -> invalid JSON
	brokenStr := broken.String()
	brokenPreview, _, _ := buildArrivalSpillPreview(brokenStr, "/brain/s/tool-broken.log")
	if strings.Contains(brokenPreview, "[JSON array:") {
		t.Fatalf("malformed JSON array must fall back to line preview, got:\n%s", brokenPreview)
	}
	if !strings.Contains(brokenPreview, "ERROR: invalid trailing token here") || !strings.Contains(brokenPreview, "/brain/s/tool-broken.log") {
		t.Fatalf("malformed JSON fallback preview missing diagnostic error or footer:\n%s", brokenPreview)
	}
}
