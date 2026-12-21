package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func toolDisplay(t *testing.T, res core.ToolResult) string {
	t.Helper()
	d, ok := res.Details.(map[string]any)["display"].(string)
	if !ok {
		t.Fatalf("missing display in details: %#v", res.Details)
	}
	return d
}

// envBody returns the concatenated text body of a tool result (pure tool
// content, before envelope wrapping).
func envBody(t *testing.T, res core.ToolResult) string {
	t.Helper()
	var b []string
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			b = append(b, tb.Text)
		}
	}
	return strings.Join(b, "\n")
}

// envAttr returns one envelope attribute value ("" when absent).
func envAttr(res core.ToolResult, key string) string {
	for _, a := range res.Attrs {
		if a.Key == key {
			return a.Value
		}
	}
	return ""
}

func TestReadText(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(p, []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "a.txt"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Expected style: raw content, no line prefixes, no notice.
	got := envBody(t, res)
	if got != "hello\nworld\n" {
		t.Fatalf("want raw content, got %q", got)
	}
	// Frontend display keeps the line-prefixed view.
	display := toolDisplay(t, res)
	if !strings.HasPrefix(display, LinePrefixNotice) || !strings.Contains(display, "1:hello") {
		t.Fatalf("display lost rendering:\n%s", display)
	}
}

func TestReadImageMimeFromContentNotExtension(t *testing.T) {
	t.Parallel()

	// A file named .png whose bytes are actually JPEG. The MIME must be
	// sniffed from the content (image/jpeg), not the extension.
	dir := t.TempDir()
	p := filepath.Join(dir, "shot.png")
	var encoded bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 30), G: uint8(y * 30), B: 100, A: 255})
		}
	}
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, encoded.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "shot.png"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := envBody(t, res); got != "Image shot.png [image/jpeg]" {
		t.Fatalf("text note = %q", got)
	}
	imgBlock, ok := res.Content[1].(provider.ImageBlock)
	if !ok {
		t.Fatalf("expected ImageBlock, got %T", res.Content[1])
	}
	if imgBlock.MimeType != "image/jpeg" {
		t.Fatalf("mime from extension not corrected: got %s want image/jpeg", imgBlock.MimeType)
	}
}

func TestReadLargeImageResizesAndAddsPiHints(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "large.png")
	img := image.NewRGBA(image.Rect(0, 0, 3000, 1000))
	for y := 0; y < 1000; y += 25 {
		for x := 0; x < 3000; x += 25 {
			img.Set(x, y, color.RGBA{R: uint8(x / 12), G: uint8(y / 4), B: 90, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, encoded.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := (&ReadTool{CWD: dir}).Execute(context.Background(), mustJSON(t, map[string]any{"path": "large.png"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	text := envBody(t, res)
	if !strings.Contains(text, "Image large.png [image/png]") || !strings.Contains(text, "original 3000x1000, displayed at 1568x523") {
		t.Fatalf("missing resize hint: %q", text)
	}
	block, ok := res.Content[1].(provider.ImageBlock)
	if !ok {
		t.Fatalf("expected resized ImageBlock, got %T", res.Content[1])
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(block.Data))
	if err != nil {
		t.Fatal(err)
	}
	if format != "png" || cfg.Width != 1568 || cfg.Height != 523 {
		t.Fatalf("resized image = %s %dx%d, want png 1568x523", format, cfg.Width, cfg.Height)
	}
}

func TestReadOffsetLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("1\n2\n3\n4\n5\n"), 0o644)
	tool := &ReadTool{CWD: dir}
	res, _ := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "a.txt", "offset": 2, "limit": 2}), nil)
	// Expected style: raw lines only; pagination is an envelope attr.
	got := envBody(t, res)
	wantAI := "2\n3"
	if got != wantAI {
		t.Fatalf("want %q, got %q", wantAI, got)
	}
	if got := envAttr(res, "next"); got != "4" {
		t.Fatalf("next attr want 4, got %q", got)
	}
	if got := envAttr(res, "page"); got != "2-3/5" {
		t.Fatalf("page attr want 2-3/5, got %q", got)
	}
	// Frontend display keeps the line-prefixed view.
	if display := toolDisplay(t, res); !strings.Contains(display, "2:2\n3:3\n") {
		t.Fatalf("display lost rendering:\n%s", display)
	}
	if start, ok := res.Details.(map[string]any)["start_line"]; !ok || start != 2 {
		t.Errorf("start_line detail want 2, got %v", start)
	}
}

func TestReadTruncationNotice(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "big.txt")
	var sb strings.Builder
	for i := 1; i <= 3000; i++ {
		sb.WriteString("line\n")
	}
	os.WriteFile(p, []byte(sb.String()), 0o644)
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "big.txt"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := envBody(t, res)
	// 3000 newline-terminated lines count as 3000 (no phantom extra line);
	// head keeps 2000. Pagination is an envelope attr, not body prose.
	if got := envAttr(res, "page"); got != "1-2000/3000" {
		t.Fatalf("page attr = %q", got)
	}
	if got := envAttr(res, "next"); got != "2001" {
		t.Fatalf("next attr = %q", got)
	}
	if got := envAttr(res, "truncated"); got != "true" {
		t.Fatalf("truncated attr = %q", got)
	}
	if strings.Contains(got, LinePrefixNotice) || strings.Contains(got, "1:line") {
		t.Fatalf("AI content must not carry line prefixes: %q", got[:40])
	}
}

func TestReadOffsetBeyondEOF(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("1\n2\n"), 0o644)
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "a.txt", "offset": 99}), nil)
	if err != nil {
		t.Fatalf("expected friendly past-EOF note instead of error, got %v", err)
	}
	body := envBody(t, res)
	if !strings.Contains(body, "Offset 99 is beyond end of file") || !strings.Contains(body, "2 lines total") || !strings.Contains(body, "1: 1") || !strings.Contains(body, "2: 2") {
		t.Fatalf("expected friendly past-EOF note with tail lines, got:\n%s", body)
	}
	if envAttr(res, "eof") != "true" || envAttr(res, "next") != "" {
		t.Fatalf("expected eof=true and empty next attr, got attrs=%+v", res.Attrs)
	}
}

func TestReadBinaryRejected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "b.bin")
	os.WriteFile(p, []byte{0x00, 0x01, 0x02}, 0o644)
	tool := &ReadTool{CWD: dir}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "b.bin"}), nil); err == nil {
		t.Fatal("want binary rejection")
	}
}

func TestWriteCreatesDirs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := &WriteTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "sub/a.txt", "content": "hi"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "sub", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "hi" {
		t.Fatalf("got %q", string(b))
	}
	// Confirmation is an envelope attr (info=); body stays empty.
	if got := envAttr(res, "info"); got != "Successfully wrote to sub/a.txt" {
		t.Fatalf("info attr = %q", got)
	}
	if got := envBody(t, res); got != "" {
		t.Fatalf("body must be empty, got %q", got)
	}
}

func TestWriteDescriptionOmitsBrain(t *testing.T) {
	t.Parallel()
	// The session memory space is advertised through the plan/build mode
	// instructions, never through the write tool description.
	want := "Write content to a file. Creates the file if it doesn't exist, overwrites if it does. Automatically creates parent directories."
	for _, tool := range []*WriteTool{{CWD: t.TempDir()}, {CWD: t.TempDir(), BrainDir: t.TempDir()}} {
		if got := tool.Description(); got != want {
			t.Fatalf("Description() = %q; want base text only", got)
		}
	}
}

type countTracker struct{ writes, reads, edits int }

func (c *countTracker) NoteRead(absPath, content string)                   { c.reads++ }
func (c *countTracker) NoteWrite(absPath string, existed bool, old string) { c.writes++ }
func (c *countTracker) NoteEditBefore(absPath, beforeContent string)       { c.edits++ }
func (c *countTracker) NoteBinaryNew(absPath string)                       { c.writes++ }
func (c *countTracker) NoteBinaryEdit(absPath string, tooLarge bool)       { c.writes++ }

func TestWriteBrainSkipsChangeTracking(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	brain := t.TempDir()
	tracker := &countTracker{}
	tool := &WriteTool{CWD: dir, BrainDir: brain, Changes: tracker}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": filepath.Join(brain, "s.txt"), "content": "x"}), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "w.txt", "content": "y"}), nil); err != nil {
		t.Fatal(err)
	}
	if tracker.writes != 1 {
		t.Fatalf("tracked writes = %d; want 1 (brain write must be skipped)", tracker.writes)
	}
}

func TestReadEditBrainSkipChangeTracking(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	brain := t.TempDir()
	brainFile := filepath.Join(brain, "notes.md")
	if err := os.WriteFile(brainFile, []byte("hello brain\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	normalFile := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(normalFile, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := &countTracker{}
	readTool := &ReadTool{CWD: dir, BrainDir: brain, Changes: tracker}
	editTool := &EditTool{CWD: dir, BrainDir: brain, Changes: tracker}
	if _, err := readTool.Execute(context.Background(), mustJSON(t, map[string]any{"path": brainFile}), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := editTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  brainFile,
		"edits": []map[string]any{{"old_text": "brain", "new_text": "memory"}},
	}), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := readTool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "a.txt"}), nil); err != nil {
		t.Fatal(err)
	}
	if tracker.reads != 1 || tracker.edits != 0 {
		t.Fatalf("reads=%d edits=%d; want reads=1 edits=0 (brain read/edit must be skipped)", tracker.reads, tracker.edits)
	}
}

func TestEditSingle(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("hello world\n"), 0o644)
	tool := &EditTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "a.txt",
		"edits": []map[string]any{{"old_text": "world", "new_text": "gopher"}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "hello gopher\n" {
		t.Fatalf("got %q", string(b))
	}
	if got := envAttr(res, "info"); got != "Successfully replaced 1 block in a.txt." {
		t.Fatalf("info attr = %q", got)
	}
}

func TestEditMultiple(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("a\nb\nc\n"), 0o644)
	tool := &EditTool{CWD: dir}
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": "a.txt",
		"edits": []map[string]any{
			{"old_text": "a", "new_text": "A"},
			{"old_text": "c", "new_text": "C"},
		},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "A\nb\nC\n" {
		t.Fatalf("got %q", string(b))
	}
}

func TestEditGuidance(t *testing.T) {
	t.Parallel()
	desc := (&EditTool{}).Description()
	for _, want := range []string{"exact text replacement", "unique, non-overlapping region of the original file", "merge them into one edit"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description missing %q: %q", want, desc)
		}
	}

	var schema map[string]any
	if err := json.Unmarshal((&EditTool{}).Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	properties := schema["properties"].(map[string]any)
	edits := properties["edits"].(map[string]any)
	items := edits["items"].(map[string]any)
	editProperties := items["properties"].(map[string]any)
	oldTextProp := editProperties["old_text"].(map[string]any)
	if got, _ := oldTextProp["description"].(string); !strings.Contains(got, "must be unique in the original file") {
		t.Fatalf("old_text schema description missing guidance: %q", got)
	}
	// Schema: only path and edits, nothing else.
	if len(properties) != 2 {
		t.Fatalf("edit schema must expose only path+edits, got %d properties", len(properties))
	}
}

func TestResolveShell(t *testing.T) {
	t.Parallel()
	got := resolveEmbeddedShell("/opt/indirect-code/daemon")
	want := shellCommand{path: "/opt/indirect-code/daemon", flag: "--sh-c", isBash: true}
	if got != want {
		t.Fatalf("resolveEmbeddedShell() = %+v, want %+v", got, want)
	}
	if empty := resolveEmbeddedShell("   "); empty != (shellCommand{}) {
		t.Fatalf("resolveEmbeddedShell(empty) = %+v, want zero shellCommand", empty)
	}
}

func TestBashSuccess(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("posix shell only")
	}
	tool := &BashTool{CWD: t.TempDir()}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": "echo hi", "summary": "Echo greeting check"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Expected style: raw merged output, no prompt echo, no [exit N] footer.
	got := envBody(t, res)
	if got != "hi\n" && got != "hi" {
		t.Fatalf("got %q", got)
	}
	if res.IsError {
		t.Fatal("unexpected error flag")
	}
	// Frontend display keeps the terminal-log view.
	display := toolDisplay(t, res)
	for _, want := range []string{"$ echo hi", "hi", "[exit 0]", "Took"} {
		if !strings.Contains(display, want) {
			t.Fatalf("display missing %q:\n%s", want, display)
		}
	}
}

func TestBashSyntax(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("bash syntax is not used on Windows")
	}
	if !currentShell().isBash {
		t.Skip("bash is unavailable")
	}
	tool := &BashTool{CWD: t.TempDir()}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"command": `items=(one two); [[ ${#items[@]} -eq 2 ]] && printf 'bash syntax works\n'`,
		"summary": "Bash array syntax check",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := envBody(t, res)
	if res.IsError || !strings.Contains(got, "bash syntax works") {
		t.Fatalf("got %q", got)
	}
}

func TestBashFailure(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("posix shell only")
	}
	tool := &BashTool{CWD: t.TempDir()}
	res, _ := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": "false", "summary": "Non-zero exit check"}), nil)
	// A command's own non-zero exit is NOT a tool error: it is
	// type=ok exit=1 with the output in the body.
	if res.IsError {
		t.Fatal("non-zero exit must not be IsError")
	}
	if got := envAttr(res, "exit"); got != "1" {
		t.Fatalf("exit attr = %q", got)
	}
	// Frontend display keeps the footer.
	if display := toolDisplay(t, res); !strings.Contains(display, "[exit 1]") {
		t.Fatalf("display lost footer:\n%s", display)
	}
}

func TestBashTailTruncation(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("posix shell only")
	}
	tool := &BashTool{CWD: t.TempDir()}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"command": "seq 1 3000",
		"summary": "Tail truncation check",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := envBody(t, res)
	// Expected style: keep the LAST 2000 lines; truncation is an envelope
	// attr (page/truncated), never body prose with a file path.
	if !strings.Contains(got, "1001") || strings.Contains(got, "\n1\n") {
		t.Fatalf("tail truncation must keep the last lines:\n%s", got[:80])
	}
	if got := envAttr(res, "page"); got != "1001-3000/3000" {
		t.Fatalf("page attr = %q", got)
	}
	if got := envAttr(res, "truncated"); got != "true" {
		t.Fatalf("truncated attr = %q", got)
	}
	if strings.Contains(got, "/tmp") || strings.Contains(got, "full output:") {
		t.Fatalf("model-visible result must not leak paths: %q", got[len(got)-200:])
	}
	// Details are UI-only (never sent to the LLM): the full output path
	// lives there for the frontend.
	details := res.Details.(map[string]any)
	if fp, _ := details["full_output_path"].(string); fp == "" {
		t.Fatal("full output path missing from UI details")
	}
}

func TestWriteLineNumbers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := &WriteTool{CWD: dir}
	content := "alpha\nbeta\ngamma\n"
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "file.txt",
		"content": content,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Confirmation is an envelope attr (info=); body stays empty.
	if got := envAttr(res, "info"); got != "Successfully wrote to file.txt" {
		t.Fatalf("info attr = %q", got)
	}
	if got := envBody(t, res); got != "" {
		t.Fatalf("body must be empty, got %q", got)
	}
	// Frontend display keeps the line-prefixed echo.
	wantDisplay := LinePrefixNotice + "1:alpha\n2:beta\n3:gamma\n"
	if display := toolDisplay(t, res); display != wantDisplay {
		t.Fatalf("display = %q", display)
	}
}

func TestEditLineNumbers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "e.txt")
	os.WriteFile(p, []byte("line1\nline2\nline3\n"), 0o644)
	tool := &EditTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":  "e.txt",
		"edits": []map[string]any{{"old_text": "line2", "new_text": "replaced"}},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Confirmation is an envelope attr (info=); body stays empty.
	if got := envAttr(res, "info"); got != "Successfully replaced 1 block in e.txt." {
		t.Fatalf("info attr = %q", got)
	}
	// Frontend display keeps the numbered diff.
	display := toolDisplay(t, res)
	if !strings.HasPrefix(display, LinePrefixNotice) {
		t.Fatalf("expected LinePrefixNotice prefix, got %q", display)
	}
	if !strings.Contains(display, "2:-line2") || !strings.Contains(display, "2:+replaced") {
		t.Fatalf("expected 2:-line2 and 2:+replaced in display, got %q", display)
	}
}

func TestDumpToolsSchema(t *testing.T) {
	t.Parallel()
	allTools := []core.Tool{
		&BashTool{},
		&EditTool{},
		&FetchURLTool{},
		&GlobTool{},
		&InspectTool{},
		&ExecScriptTool{},
		&QuestionTool{},
		&ReadTool{},
		&SearchTool{},
		&WebSearchTool{},
		&TodoTool{},
		&WriteTool{},
	}

	sort.Slice(allTools, func(i, j int) bool {
		return allTools[i].Name() < allTools[j].Name()
	})

	type funcDef struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	type oaiTool struct {
		Type     string  `json:"type"`
		Function funcDef `json:"function"`
	}
	type toolsPayload struct {
		Tools []oaiTool `json:"tools"`
	}

	var payload toolsPayload
	for _, tool := range allTools {
		payload.Tools = append(payload.Tools, oaiTool{
			Type: "function",
			Function: funcDef{
				Name:        tool.Name(),
				Description: tool.Description(),
				Parameters:  tool.Schema(),
			},
		})
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal tools schema: %v", err)
	}

	t.Logf("\n=== TOOLS SCHEMA JSON ===\n%s\n=== END TOOLS SCHEMA JSON ===", string(data))
}

func TestReadPaginationTerminates(t *testing.T) {
	t.Parallel()

	// Regression: the trailing newline used to count as a phantom line, so
	// the last suggested offset returned an empty page and the model looped.
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("1\n2\n3\n4\n5\n"), 0o644)
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": "a.txt", "offset": 4, "limit": 2,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Lines 4-5 are the whole tail: no continuation notice.
	if got := envBody(t, res); got != "4\n5\n" {
		t.Fatalf("tail page must be complete without notice, got %q", got)
	}
	// One past the end returns a friendly EOF note with tail lines and no `next` attr.
	resEOF, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": "a.txt", "offset": 6,
	}), nil)
	if err != nil {
		t.Fatalf("offset past EOF should return friendly EOF note, got err: %v", err)
	}
	if envAttr(resEOF, "eof") != "true" || envAttr(resEOF, "next") != "" || !strings.Contains(envBody(t, resEOF), "5 lines total") {
		t.Fatalf("unexpected past-EOF result: attrs=%+v body=%q", resEOF.Attrs, envBody(t, resEOF))
	}
}

func TestReadNegativeLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("1\n2\n"), 0o644)
	tool := &ReadTool{CWD: dir}
	// A negative limit used to return an empty body WITH a continuation
	// notice pointing back at offset=1 (pagination loop). Now it errors.
	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path": "a.txt", "limit": -3,
	}), nil); err == nil || !strings.Contains(err.Error(), "limit must be a positive number of lines") {
		t.Fatalf("want limit validation error, got %v", err)
	}
}

func TestReadLongLineDeliversHead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "huge.txt")
	os.WriteFile(p, []byte(strings.Repeat("z", 60000)+"\nsecond\n"), 0o644)
	tool := &ReadTool{CWD: dir}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{"path": "huge.txt"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := envBody(t, res)
	// The model gets content (head of the line), not just a "use bash" note.
	if !strings.HasPrefix(got, strings.Repeat("z", 100)) {
		t.Fatalf("long line head not delivered, got %q...", got[:80])
	}
	// Partial-line truncation is an envelope attr, not body prose.
	if envAttr(res, "line") != "1" || envAttr(res, "truncated") != "true" {
		t.Fatalf("missing line/truncated attrs: %q / %q", envAttr(res, "line"), envAttr(res, "truncated"))
	}
	if envAttr(res, "line_size") != "58.6KB" || envAttr(res, "shown") != "50.0KB" {
		t.Fatalf("missing size attrs: %q / %q", envAttr(res, "line_size"), envAttr(res, "shown"))
	}
}

func TestBashNoTimeout(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("posix shell only")
	}
	// There is deliberately no timeout parameter: a command runs until it
	// ends (or detaches into the background with a hook).
	tool := &BashTool{CWD: t.TempDir()}
	res, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"command": "sleep 1; echo ok",
		"summary": "Short sleep check",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("sleep 1 must succeed without any timeout, got: %q",
			envBody(t, res))
	}
}

// Empty bash output is a fact (info attr), never "(no output)" prose in the
// body: a command that prints that literal string must stay distinguishable
// from one that printed nothing.
func TestBashEmptyOutputUsesInfoAttr(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("posix shell only")
	}
	tool := &BashTool{CWD: t.TempDir()}
	res, _ := tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": "true", "summary": "Empty output check"}), nil)
	if got := envBody(t, res); got != "" {
		t.Fatalf("empty output must have an empty body, got %q", got)
	}
	if got := envAttr(res, "info"); got != "no output" {
		t.Fatalf("info attr = %q", got)
	}
	if got := envAttr(res, "exit"); got != "0" {
		t.Fatalf("exit attr = %q", got)
	}
	// A command that literally prints "(no output)" keeps it in the body.
	res, _ = tool.Execute(context.Background(), mustJSON(t, map[string]any{"command": "printf '(no output)'", "summary": "Literal output check"}), nil)
	if got := envBody(t, res); got != "(no output)" {
		t.Fatalf("literal output must reach the body, got %q", got)
	}
	if got := envAttr(res, "info"); got != "" {
		t.Fatalf("info attr must be absent when there is output, got %q", got)
	}
}

func TestWriteToolDetailsCreatedFlag(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tool := &WriteTool{CWD: dir, Sandbox: NewSandbox(dir)}

	res1, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "hello.txt",
		"content": "first\n",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	det1, _ := res1.Details.(map[string]any)
	if det1["created"] != true {
		t.Fatalf("first write Details[created] = %v, want true", det1["created"])
	}

	res2, err := tool.Execute(context.Background(), mustJSON(t, map[string]any{
		"path":    "hello.txt",
		"content": "second\n",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	det2, _ := res2.Details.(map[string]any)
	if det2["created"] != false {
		t.Fatalf("overwrite Details[created] = %v, want false", det2["created"])
	}
}

func TestBashTailTruncationOmitsBogusNextAttr(t *testing.T) {
	t.Parallel()
	acc := newOutputAccumulator(5, 64*1024)
	var head bytes.Buffer
	for i := 1; i <= 10; i++ {
		line := "line\n"
		acc.append([]byte(line))
		head.WriteString(line)
	}
	res, err := finishBashCommand(bashArgs{Command: "seq 1 10"}, t.TempDir(), time.Now(), acc, &head, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := envAttr(res, "truncated"); got != "true" {
		t.Fatalf("truncated attr = %q, want true", got)
	}
	if got := envAttr(res, "page"); got != "6-10/10" {
		t.Fatalf("page attr = %q, want 6-10/10", got)
	}
	if got := envAttr(res, "next"); got != "" {
		t.Fatalf("tail-truncated bash output must not emit bogus next attr, got %q", got)
	}
}

func TestPluralSHelper(t *testing.T) {
	t.Parallel()
	if pluralS(1) != "" || pluralS(0) != "s" || pluralS(5) != "s" {
		t.Fatalf("unexpected pluralS results: 0=%q 1=%q 5=%q", pluralS(0), pluralS(1), pluralS(5))
	}
}
