package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// fakeWidgetStore is the WidgetStore the widget tools talk to (the daemon
// wires the session actor behind this interface).
type fakeWidgetStore struct {
	files map[string]WidgetFile
}

func newFakeWidgetStore() *fakeWidgetStore {
	return &fakeWidgetStore{files: map[string]WidgetFile{}}
}

func (s *fakeWidgetStore) ListWidgets() []WidgetFile {
	out := make([]WidgetFile, 0, len(s.files))
	for _, f := range s.files {
		out = append(out, f)
	}
	return out
}

func (s *fakeWidgetStore) GetWidget(id string) (WidgetFile, bool) {
	f, ok := s.files[id]
	return f, ok
}

func (s *fakeWidgetStore) SetWidget(f WidgetFile) error {
	s.files[f.ID] = f
	return nil
}

func (s *fakeWidgetStore) DeleteWidget(id string) error {
	delete(s.files, id)
	return nil
}

func lintOK(context.Context, string, string, string, string) (WidgetLintResult, error) {
	return WidgetLintResult{OK: true, DurationMs: 1}, nil
}

func lintFail(context.Context, string, string, string, string) (WidgetLintResult, error) {
	return WidgetLintResult{Errors: []WidgetLintError{{Phase: "render", Message: "boom"}}}, nil
}

func runSet(t *testing.T, tool *WidgetSetTool, args map[string]any) core.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("widget_set(%v): %v", args, err)
	}
	return res
}

func TestWidgetSetStoresSourceAndLints(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	tool := &WidgetSetTool{Store: store, Lint: lintOK, AllowSrcFile: true}
	res := runSet(t, tool, map[string]any{
		"id":      "savings",
		"content": "export default function App() { return null; }\n",
	})
	// The model gets the lint verdict; the numbered source goes to the
	// frontend body via Details.display (same split as write).
	if !strings.Contains(widgetText(res), "LINT OK") {
		t.Fatalf("expected lint verdict in content, got %q", widgetText(res))
	}
	if !strings.Contains(detailsMap(res)["display"].(string), "1:") {
		t.Fatalf("expected numbered display, got %q", detailsMap(res)["display"])
	}
	f, ok := store.GetWidget("savings")
	if !ok || f.Source == "" {
		t.Fatal("widget not stored")
	}
	if f.Size != len(f.Source) {
		t.Fatalf("size %d != %d", f.Size, len(f.Source))
	}
	if detailsMap(res)["lint_ok"] != true {
		t.Fatalf("lint_ok = %v", detailsMap(res)["lint_ok"])
	}
}

func TestWidgetSetRejectsBadID(t *testing.T) {
	t.Parallel()

	tool := &WidgetSetTool{Store: newFakeWidgetStore(), Lint: lintOK}
	for _, id := range []string{"", "with space", "slash/evil", strings.Repeat("x", 65)} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"`+id+`","content":"x"}`), nil); err == nil {
			t.Fatalf("id %q should be rejected", id)
		}
	}
}

func TestWidgetSetRequiresContentXorSrcFile(t *testing.T) {
	t.Parallel()

	tool := &WidgetSetTool{Store: newFakeWidgetStore(), Lint: lintOK, AllowSrcFile: true, Sandbox: &Sandbox{}, CWD: t.TempDir()}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w"}`), nil); err == nil {
		t.Fatal("empty content should fail")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w","content":"a","src_file":"b.tsx"}`), nil); err == nil {
		t.Fatal("content+src_file should fail")
	}
}

func TestWidgetSetSrcFileRejectedInTalk(t *testing.T) {
	t.Parallel()

	tool := &WidgetSetTool{Store: newFakeWidgetStore(), Lint: lintOK, AllowSrcFile: false, Sandbox: &Sandbox{}, CWD: t.TempDir()}
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w","src_file":"a.tsx"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "src_file") {
		t.Fatalf("expected src_file rejection, got %v", err)
	}
}

func TestWidgetSetStripsPastedFence(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	tool := &WidgetSetTool{Store: store, Lint: lintOK}
	runSet(t, tool, map[string]any{
		"id":      "w",
		"content": "```generative_ui\nwidget_id: w\nplaceholder: Hi\nstate: {}\n@jsx\nexport default function App() { return null; }\n```",
	})
	f, _ := store.GetWidget("w")
	if strings.Contains(f.Source, "```") || strings.Contains(f.Source, "@jsx") || strings.Contains(f.Source, "placeholder:") || strings.Contains(f.Source, "widget_id:") {
		t.Fatalf("fence noise not stripped: %q", f.Source)
	}
	if !strings.Contains(f.Source, "export default function App") {
		t.Fatalf("source lost: %q", f.Source)
	}
}

func TestWidgetSetAgenticDescriptionOmitsWidgetEdit(t *testing.T) {
	t.Parallel()
	agentic := &WidgetSetTool{AllowSrcFile: true}
	if strings.Contains(agentic.Description(), "widget_edit") {
		t.Fatalf("agentic widget_set description must not suggest denied widget_edit: %q", agentic.Description())
	}
	talk := &WidgetSetTool{AllowSrcFile: false}
	if !strings.Contains(talk.Description(), "widget_edit") {
		t.Fatalf("talk widget_set description should suggest widget_edit: %q", talk.Description())
	}
}

func TestWidgetSetLintsBeforeStoring(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	tool := &WidgetSetTool{Store: store, Lint: lintFail}
	res := runSet(t, tool, map[string]any{"id": "w", "content": "export default function App() { return null; }"})
	if detailsMap(res)["lint_ok"] != false {
		t.Fatal("expected lint_ok false")
	}
	if _, ok := store.GetWidget("w"); !ok {
		t.Fatal("widget must still be stored (with the lint warning)")
	}
	attrs := attrMap(res)
	if attrs["warning"] == "" {
		t.Fatal("expected warning attr on lint failure")
	}
	if strings.Contains(attrs["info"], "Successfully") {
		t.Fatalf("failed lint info attr must not claim Successfully: %q", attrs["info"])
	}
}

func TestWidgetSetDelete(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	tool := &WidgetSetTool{Store: store, Lint: lintOK}
	runSet(t, tool, map[string]any{"id": "w", "content": "x"})
	runSet(t, tool, map[string]any{"id": "w", "delete": true})
	if _, ok := store.GetWidget("w"); ok {
		t.Fatal("widget should be deleted")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w","delete":true}`), nil); err == nil {
		t.Fatal("deleting a missing widget should fail")
	}
}

func TestWidgetListRendersTree(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	set := &WidgetSetTool{Store: store, Lint: lintOK}
	runSet(t, set, map[string]any{"id": "beta", "content": "export default function App() { return null; }"})
	runSet(t, set, map[string]any{"id": "alpha", "content": "line1\nline2\n"})
	res, err := (&WidgetListTool{Store: store}).Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	text := widgetText(res)
	if !strings.HasPrefix(text, "widgets (2 entries)") {
		t.Fatalf("inspect-style header missing: %q", text)
	}
	if strings.Index(text, "alpha") > strings.Index(text, "beta") {
		t.Fatal("entries must be sorted by id")
	}
}

func TestWidgetReadPagination(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	var sb strings.Builder
	for i := 1; i <= 5; i++ {
		sb.WriteString("line\n")
	}
	store.SetWidget(WidgetFile{ID: "w", Source: sb.String()})
	tool := &WidgetReadTool{Store: store}

	res, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w","offset":2,"limit":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Content is the raw page for the model (read contract); the numbered
	// render is the frontend body (Details.display).
	if widgetText(res) != "line\nline" {
		t.Fatalf("page body wrong: %q", widgetText(res))
	}
	// The numbered body keeps REAL line numbers (2: 3: for an offset-2 page).
	if !strings.Contains(detailsMap(res)["display"].(string), "2:line\n3:line\n") {
		t.Fatalf("numbered display missing: %q", detailsMap(res)["display"])
	}
	attrs := attrMap(res)
	if attrs["page"] != "2-3/5" {
		t.Fatalf("page attr = %q", attrs["page"])
	}
	if attrs["next"] != "4" {
		t.Fatalf("next attr = %q", attrs["next"])
	}

	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"w","offset":9}`), nil); err == nil {
		t.Fatal("offset beyond EOF must fail")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"id":"missing"}`), nil); err == nil {
		t.Fatal("missing widget must fail")
	}
}

func TestWidgetEditReplacesAndReportsDiff(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	store.SetWidget(WidgetFile{ID: "w", Source: "const a = 1;\nconst b = 2;\n"})
	tool := &WidgetEditTool{Store: store}
	raw := json.RawMessage(`{"id":"w","edits":[{"old_text":"const a = 1;","new_text":"const a = 42;"}]}`)
	res, err := tool.Execute(context.Background(), raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := store.GetWidget("w")
	if !strings.Contains(f.Source, "const a = 42;") {
		t.Fatalf("edit not applied: %q", f.Source)
	}
	details := detailsMap(res)
	if details["path"] != "w" || details["id"] != "w" {
		t.Fatalf("details = %v", details)
	}
	diff, _ := details["diff"].(string)
	if !strings.Contains(diff, "-const a = 1;") || !strings.Contains(diff, "+const a = 42;") {
		t.Fatalf("diff = %q", diff)
	}
}

func TestWidgetEditAutoLintsWhenConfigured(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	store.SetWidget(WidgetFile{ID: "w", Source: "export default function App() { return <div>v1</div>; }\n"})
	okTool := &WidgetEditTool{Store: store, Lint: lintOK}
	resOK, err := okTool.Execute(context.Background(), json.RawMessage(`{"id":"w","edits":[{"old_text":"v1","new_text":"v2"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if detailsMap(resOK)["lint_ok"] != true || !strings.Contains(attrMap(resOK)["info"], "lint ok") {
		t.Fatalf("expected lint ok on widget_edit, got details=%v attrs=%v", resOK.Details, resOK.Attrs)
	}

	failTool := &WidgetEditTool{Store: store, Lint: lintFail}
	resBad, err := failTool.Execute(context.Background(), json.RawMessage(`{"id":"w","edits":[{"old_text":"v2","new_text":"v3"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if detailsMap(resBad)["lint_ok"] != false || !strings.Contains(widgetText(resBad), "LINT FAILED") {
		t.Fatalf("expected LINT FAILED on widget_edit, got details=%v text=%q", resBad.Details, widgetText(resBad))
	}

	// Stringified edit item (occasional LLM glitch in large edit batches) must unmarshal cleanly.
	strRaw := json.RawMessage(`{"id":"w","edits":["{\"old_text\":\"v3\",\"new_text\":\"v4\"}"]}`)
	resStr, err := okTool.Execute(context.Background(), strRaw, nil)
	if err != nil {
		t.Fatalf("stringified textEdit failed: %v", err)
	}
	f, _ := store.GetWidget("w")
	if !strings.Contains(f.Source, "v4") || detailsMap(resStr)["lint_ok"] != true {
		t.Fatalf("stringified edit not applied: src=%q details=%v", f.Source, resStr.Details)
	}
}

func TestWidgetLintToolUsesStore(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	store.SetWidget(WidgetFile{ID: "w", Source: "export default function App() { return null; }"})
	ok, err := (&WidgetLintTool{Store: store, Lint: lintOK}).Execute(context.Background(), json.RawMessage(`{"id":"w","test":"import \"widget\";"}`), nil)
	if err != nil || detailsMap(ok)["lint_ok"] != true {
		t.Fatalf("lint ok expected: %v %v", ok, err)
	}
	bad, err := (&WidgetLintTool{Store: store, Lint: lintFail}).Execute(context.Background(), json.RawMessage(`{"id":"w"}`), nil)
	if err != nil || detailsMap(bad)["lint_ok"] != false {
		t.Fatalf("lint fail expected: %v %v", bad, err)
	}
	if !strings.Contains(widgetText(bad), "LINT FAILED") {
		t.Fatalf("text = %q", widgetText(bad))
	}
}

func TestWidgetLintSkippedWithoutGateway(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	store.SetWidget(WidgetFile{ID: "w", Source: "x"})
	res, err := (&WidgetLintTool{Store: store}).Execute(context.Background(), json.RawMessage(`{"id":"w"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(widgetText(res), "lint skipped") {
		t.Fatalf("text = %q", widgetText(res))
	}
}

// widgetText pulls the plain text of a tool result body.
func widgetText(res core.ToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			sb.WriteString(tb.Text)
		}
	}
	return sb.String()
}

// detailsMap pulls the frontend Details map off a tool result.
func detailsMap(res core.ToolResult) map[string]any {
	m, _ := res.Details.(map[string]any)
	return m
}

func attrMap(res core.ToolResult) map[string]string {
	out := map[string]string{}
	for _, a := range res.Attrs {
		out[a.Key] = a.Value
	}
	return out
}

func TestRenderWidgetLintTextIncludes3DNotes(t *testing.T) {
	t.Parallel()
	res := WidgetLintResult{
		OK:         true,
		DurationMs: 12,
		Output:     "compile: ok\nrender: ok",
		Notes: []string{
			"3D exercised via WebGL polyfill (software): 1 context(s), 2 program(s), 2 shader(s), 1 draw call(s)",
		},
	}
	text := renderWidgetLintText(res, "w")
	if !strings.Contains(text, "LINT OK") {
		t.Fatalf("expected LINT OK in %q", text)
	}
	if !strings.Contains(text, "[note] 3D exercised") {
		t.Fatalf("expected the 3D note line in %q", text)
	}
}

func TestWidgetSetAndLintAcceptObjectOrStringState(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	var gotStates []string
	captureLint := func(_ context.Context, _, _, _, state string) (WidgetLintResult, error) {
		gotStates = append(gotStates, state)
		return WidgetLintResult{OK: true, DurationMs: 1}, nil
	}
	setTool := &WidgetSetTool{Store: store, Lint: captureLint}
	lintTool := &WidgetLintTool{Store: store, Lint: captureLint}

	// Object state in widget_set
	setRes, err := setTool.Execute(context.Background(), json.RawMessage(`{"id":"w1","content":"export default function App(){return null;}","state":{"level":2,"gold":50}}`), nil)
	if err != nil {
		t.Fatalf("widget_set with object state failed: %v", err)
	}
	if !strings.Contains(widgetText(setRes), "generative_ui fence (widget_id: w1)") {
		t.Fatalf("expected fence mount reminder on passing widget_set, got %q", widgetText(setRes))
	}
	// Failing lint must NOT emit the mount reminder.
	failSet := &WidgetSetTool{Store: store, Lint: lintFail}
	failRes, err := failSet.Execute(context.Background(), json.RawMessage(`{"id":"wfail","content":"export default function App(){return null;}"}`), nil)
	if err != nil {
		t.Fatalf("widget_set lintFail errored: %v", err)
	}
	if strings.Contains(widgetText(failRes), "Mount in your reply") {
		t.Fatalf("failed lint must not suggest mounting fence: %q", widgetText(failRes))
	}
	// String state in widget_set
	if _, err := setTool.Execute(context.Background(), json.RawMessage(`{"id":"w1","content":"export default function App(){return null;}","state":"{\"level\":3}"}`), nil); err != nil {
		t.Fatalf("widget_set with string state failed: %v", err)
	}
	// Null state in widget_set
	if _, err := setTool.Execute(context.Background(), json.RawMessage(`{"id":"w1","content":"export default function App(){return null;}","state":null}`), nil); err != nil {
		t.Fatalf("widget_set with null state failed: %v", err)
	}
	// Object state in widget_lint
	if _, err := lintTool.Execute(context.Background(), json.RawMessage(`{"id":"w1","state":{"hp":90}}`), nil); err != nil {
		t.Fatalf("widget_lint with object state failed: %v", err)
	}

	want := []string{`{"gold":50,"level":2}`, `{"level":3}`, "", `{"hp":90}`}
	if len(gotStates) != len(want) {
		t.Fatalf("captured states = %v, want %v", gotStates, want)
	}
	for i := range want {
		if gotStates[i] != want[i] {
			t.Fatalf("state[%d] = %q, want %q", i, gotStates[i], want[i])
		}
	}
}

func TestWidgetSetAndEditForwardInlineTest(t *testing.T) {
	t.Parallel()

	store := newFakeWidgetStore()
	var gotTests []string
	captureLint := func(_ context.Context, _, _, testCode, _ string) (WidgetLintResult, error) {
		gotTests = append(gotTests, testCode)
		return WidgetLintResult{OK: true, DurationMs: 5}, nil
	}
	setTalk := &WidgetSetTool{Store: store, Lint: captureLint, AllowSrcFile: false}
	setAgentic := &WidgetSetTool{Store: store, Lint: captureLint, AllowSrcFile: true}
	editTool := &WidgetEditTool{Store: store, Lint: captureLint}

	// Verify schemas expose optional "test" parameter on both widget_set variants and widget_edit.
	for name, schema := range map[string]json.RawMessage{
		"widget_set_talk":    setTalk.Schema(),
		"widget_set_agentic": setAgentic.Schema(),
		"widget_edit":        editTool.Schema(),
	} {
		var parsed struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(schema, &parsed); err != nil {
			t.Fatalf("%s invalid schema JSON: %v", name, err)
		}
		if _, ok := parsed.Properties["test"]; !ok {
			t.Fatalf("%s schema missing test property", name)
		}
	}

	const setTestSnippet = `import { step } from "widget"; if (step(0) <= 0) throw new Error("stuck");`
	setRaw, err := json.Marshal(map[string]any{
		"id":      "g1",
		"content": "export const step = (x:number)=>x+1;\nexport default function App(){return null;}\n",
		"test":    setTestSnippet,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setTalk.Execute(context.Background(), setRaw, nil); err != nil {
		t.Fatalf("widget_set with test failed: %v", err)
	}
	const editTestSnippet = `import { step } from "widget"; if (step(1) !== 3) throw new Error("bad step");`
	editRaw, err := json.Marshal(map[string]any{
		"id":    "g1",
		"edits": []map[string]string{{"old_text": "x+1", "new_text": "x+2"}},
		"test":  editTestSnippet,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editTool.Execute(context.Background(), editRaw, nil); err != nil {
		t.Fatalf("widget_edit with test failed: %v", err)
	}
	if _, err := setAgentic.Execute(context.Background(), json.RawMessage(`{"id":"g2","content":"export default function App(){return null;}\n"}`), nil); err != nil {
		t.Fatalf("widget_set without test failed: %v", err)
	}

	want := []string{setTestSnippet, editTestSnippet, ""}
	if len(gotTests) != len(want) {
		t.Fatalf("captured tests = %v, want %v", gotTests, want)
	}
	for i := range want {
		if gotTests[i] != want[i] {
			t.Fatalf("test[%d] = %q, want %q", i, gotTests[i], want[i])
		}
	}
}

func TestWidgetLintCleanVsInteractiveWarnings(t *testing.T) {
	t.Parallel()

	// Verify gateway JSON response unmarshals Warnings cleanly.
	var decoded WidgetLintResult
	rawResp := `{"ok":true,"durationMs":42,"warnings":["Pause button did not freeze animation","Reset button left score nonzero"]}`
	if err := json.Unmarshal([]byte(rawResp), &decoded); err != nil {
		t.Fatalf("unmarshal WidgetLintResult: %v", err)
	}
	if !decoded.OK || len(decoded.Warnings) != 2 || decoded.Warnings[0] != "Pause button did not freeze animation" {
		t.Fatalf("decoded = %+v", decoded)
	}

	store := newFakeWidgetStore()
	lintWarn := func(_ context.Context, _, _, _, _ string) (WidgetLintResult, error) {
		return WidgetLintResult{
			OK:         true,
			DurationMs: 18,
			Warnings:   []string{"Pause button did not freeze animation", "Slider had no visible effect"},
		}, nil
	}
	lintBlankWarn := func(_ context.Context, _, _, _, _ string) (WidgetLintResult, error) {
		return WidgetLintResult{
			OK:         true,
			DurationMs: 9,
			Warnings:   []string{"   ", ""},
		}, nil
	}

	// 1. Clean LINT OK (and blank-only warnings) keep the crisp fast-path DONE notice.
	cleanSet := &WidgetSetTool{Store: store, Lint: lintBlankWarn}
	cleanRes := runSet(t, cleanSet, map[string]any{"id": "clean_w", "content": "export default function App(){return <div/>;}\n"})
	cleanText := widgetText(cleanRes)
	if !strings.Contains(cleanText, "LINT OK: clean_w (9ms)") || !strings.Contains(cleanText, "DONE: widget clean_w") {
		t.Fatalf("clean lint text = %q", cleanText)
	}
	if strings.Contains(cleanText, "INTERACTIVE WARNINGS") {
		t.Fatalf("clean lint must not emit INTERACTIVE WARNINGS: %q", cleanText)
	}

	// 2. widget_set (talk) with interactive warnings: non-error, lint_ok=true, instructs ONE targeted widget_edit.
	warnSet := &WidgetSetTool{Store: store, Lint: lintWarn, AllowSrcFile: false}
	warnRes := runSet(t, warnSet, map[string]any{"id": "warn_w", "content": "export default function App(){return <div/>;}\n"})
	warnText := widgetText(warnRes)
	if warnRes.IsError {
		t.Fatal("interactive warnings must keep ToolResult non-error")
	}
	if detailsMap(warnRes)["lint_ok"] != true {
		t.Fatalf("lint_ok = %v, want true for warning-only pass", detailsMap(warnRes)["lint_ok"])
	}
	if !strings.Contains(warnText, "LINT OK — INTERACTIVE WARNINGS: warn_w (18ms)") {
		t.Fatalf("missing INTERACTIVE WARNINGS header: %q", warnText)
	}
	if !strings.Contains(warnText, "- Pause button did not freeze animation\n- Slider had no visible effect\n") {
		t.Fatalf("missing bulleted warnings: %q", warnText)
	}
	if !strings.Contains(warnText, "ONE targeted widget_edit call") {
		t.Fatalf("missing 1-repair widget_edit instruction: %q", warnText)
	}
	if strings.Contains(warnText, "DONE: widget") {
		t.Fatalf("warnings result must not emit DONE stop-editing notice: %q", warnText)
	}
	if attrMap(warnRes)["warning"] == "" {
		t.Fatalf("expected warning attr for interactive warnings, got %+v", warnRes.Attrs)
	}

	// 3. widget_set (agentic) with warnings must NOT suggest denied widget_edit.
	warnSetAgentic := &WidgetSetTool{Store: store, Lint: lintWarn, AllowSrcFile: true}
	agenticRes := runSet(t, warnSetAgentic, map[string]any{"id": "warn_ag", "content": "export default function App(){return <div/>;}\n"})
	if strings.Contains(widgetText(agenticRes), "widget_edit") {
		t.Fatalf("agentic warning text must not mention denied widget_edit: %q", widgetText(agenticRes))
	}

	// 4. widget_edit with interactive warnings emits INTERACTIVE WARNINGS and keeps lint_ok=true.
	warnEdit := &WidgetEditTool{Store: store, Lint: lintWarn}
	editRes, err := warnEdit.Execute(context.Background(), json.RawMessage(`{"id":"warn_w","edits":[{"old_text":"<div/>","new_text":"<main/>"}]}`), nil)
	if err != nil {
		t.Fatalf("widget_edit with warnings errored: %v", err)
	}
	editText := widgetText(editRes)
	if detailsMap(editRes)["lint_ok"] != true {
		t.Fatalf("widget_edit lint_ok = %v, want true", detailsMap(editRes)["lint_ok"])
	}
	if !strings.Contains(editText, "LINT OK — INTERACTIVE WARNINGS: warn_w") || !strings.Contains(editText, "ONE targeted widget_edit call") {
		t.Fatalf("widget_edit warning text = %q", editText)
	}
	if strings.Contains(editText, "DONE: widget") {
		t.Fatalf("widget_edit with warnings must not emit DONE: %q", editText)
	}

	// 5. widget_edit clean LINT OK keeps DONE fast path.
	cleanEdit := &WidgetEditTool{Store: store, Lint: lintOK}
	cleanEditRes, err := cleanEdit.Execute(context.Background(), json.RawMessage(`{"id":"warn_w","edits":[{"old_text":"<main/>","new_text":"<section/>"}]}`), nil)
	if err != nil {
		t.Fatalf("clean widget_edit errored: %v", err)
	}
	if !strings.Contains(widgetText(cleanEditRes), "DONE: widget warn_w") || strings.Contains(widgetText(cleanEditRes), "INTERACTIVE WARNINGS") {
		t.Fatalf("clean widget_edit text = %q", widgetText(cleanEditRes))
	}
}

func TestWidgetToolDocsRequireWidgetImportInTest(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		desc   string
		schema json.RawMessage
	}{
		{name: "widget_set_agentic", desc: (&WidgetSetTool{AllowSrcFile: true}).Description(), schema: (&WidgetSetTool{AllowSrcFile: true}).Schema()},
		{name: "widget_set_talk", desc: (&WidgetSetTool{AllowSrcFile: false}).Description(), schema: (&WidgetSetTool{AllowSrcFile: false}).Schema()},
		{name: "widget_edit", desc: (&WidgetEditTool{}).Description(), schema: (&WidgetEditTool{}).Schema()},
	}
	for _, tc := range cases {
		var parsed struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tc.schema, &parsed); err != nil {
			t.Fatalf("%s schema JSON invalid: %v", tc.name, err)
		}
		testDesc := parsed.Properties["test"].Description
		for kind, text := range map[string]string{"description": tc.desc, "schema.test": testDesc} {
			if !strings.Contains(text, `import "widget";`) {
				t.Fatalf("%s %s must require import \"widget\";: %q", tc.name, kind, text)
			}
			if !strings.Contains(text, `import App, { helper } from "widget";`) {
				t.Fatalf("%s %s must document helper import example: %q", tc.name, kind, text)
			}
			if !strings.Contains(text, `import { render } from "widget"`) {
				t.Fatalf("%s %s must keep warning against importing render from \"widget\": %q", tc.name, kind, text)
			}
			if strings.Contains(text, "or asserting directly on") {
				t.Fatalf("%s %s must not imply \"widget\" import can be omitted: %q", tc.name, kind, text)
			}
		}
	}
}
