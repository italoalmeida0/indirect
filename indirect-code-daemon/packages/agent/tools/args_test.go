package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUnmarshalArgsWholeFloats ensures models emitting 2.0 for integer
// fields don't produce "invalid args" errors (regression test for the
// inspect depth: 2.0 failure).
func TestUnmarshalArgsWholeFloats(t *testing.T) {
	t.Parallel()
	var ia InspectArgs
	if err := unmarshalArgs(json.RawMessage(`{"path":".","depth":2.0,"max_entries":200.0}`), &ia); err != nil {
		t.Fatalf("unmarshalArgs inspect: %v", err)
	}
	if ia.Depth != 2 || ia.MaxEntries != 200 {
		t.Fatalf("got %+v, want depth=2 max_entries=200", ia)
	}

	var ra struct {
		Offset int `json:"offset,omitempty"`
		Limit  int `json:"limit,omitempty"`
	}
	if err := unmarshalArgs(json.RawMessage(`{"offset":0.0,"limit":10.0}`), &ra); err != nil {
		t.Fatalf("unmarshalArgs read: %v", err)
	}
	if ra.Offset != 0 || ra.Limit != 10 {
		t.Fatalf("got %+v, want offset=0 limit=10", ra)
	}
}

func TestUnmarshalArgsFractionalRejected(t *testing.T) {
	t.Parallel()
	var ia InspectArgs
	if err := unmarshalArgs(json.RawMessage(`{"depth":2.5}`), &ia); err == nil {
		t.Fatal("expected error for fractional depth 2.5, got nil")
	}
}

func TestUnmarshalArgsBasics(t *testing.T) {
	t.Parallel()
	// ints, strings, bools, nulls and unknown fields behave like encoding/json.
	var ia InspectArgs
	if err := unmarshalArgs(json.RawMessage(`{"path":".","depth":2,"show_hidden":true,"unknownField":123}`), &ia); err != nil {
		t.Fatalf("unmarshalArgs: %v", err)
	}
	if ia.Path != "." || ia.Depth != 2 || !ia.ShowHidden {
		t.Fatalf("got %+v", ia)
	}

	// null keeps zero value with omitempty.
	var ra struct {
		Limit int `json:"limit,omitempty"`
	}
	if err := unmarshalArgs(json.RawMessage(`{"limit":null}`), &ra); err != nil {
		t.Fatalf("unmarshalArgs null: %v", err)
	}
	if ra.Limit != 0 {
		t.Fatalf("got %+v, want zero limit", ra)
	}

	// string fields must never be coerced to numbers.
	var s struct {
		Path string `json:"path"`
	}
	if err := unmarshalArgs(json.RawMessage(`{"path":"2"}`), &s); err != nil {
		t.Fatalf("unmarshalArgs string: %v", err)
	}
	if s.Path != "2" {
		t.Fatalf("got %q, want %q", s.Path, "2")
	}

	// numeric fields accept whole-number strings from string-serializing callers.
	var n struct {
		Limit int `json:"limit"`
	}
	if err := unmarshalArgs(json.RawMessage(`{"limit":"6.0"}`), &n); err != nil {
		t.Fatalf("unmarshalArgs numeric string: %v", err)
	}
	if n.Limit != 6 {
		t.Fatalf("got %+v, want limit=6", n)
	}
	// fractional strings are rejected on numeric fields.
	if err := unmarshalArgs(json.RawMessage(`{"limit":"2.5"}`), &n); err == nil {
		t.Fatal("expected error for fractional string, got nil")
	}
	// numeric-looking strings on NON-numeric fields stay strings.
	var ti TodoItem
	if err := unmarshalArgs(json.RawMessage(`{"id":"1","text":"x","status":"pending"}`), &ti); err != nil {
		t.Fatalf("unmarshalArgs todo: %v", err)
	}
	if ti.ID != "1" {
		t.Fatalf("todo id coerced: %q", ti.ID)
	}
	var e struct {
		Path string `json:"path"`
	}
	if err := unmarshalArgs(json.RawMessage(``), &e); err == nil {
		t.Fatal("expected error for empty args, got nil")
	}

	// malformed JSON still errors.
	if err := unmarshalArgs(json.RawMessage(`{`), &e); err == nil {
		t.Fatal("expected error for malformed JSON, got nil")
	}
}

// TestInspectToolFloatDepth is the end-to-end regression test: the exact
// payload shape that failed before the fix (depth 2.0) must execute.
func TestInspectToolFloatDepth(t *testing.T) {
	t.Parallel()

	tool := &InspectTool{CWD: t.TempDir()}
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"path":".","depth":2.0}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
}

func TestCrossHarnessAliasesPolicyConsistencyCollisionsAndSchemaHints(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	brain := t.TempDir()
	sub := filepath.Join(ws, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("API_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "hello.txt"), []byte("line1\nline2\nline3\nline4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Policy sees canonicalized aliases BEFORE checking protected paths / commands.
	if ev := EvaluateToolCall("read", json.RawMessage(`{"file_path":".env"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("read file_path=.env: verdict=%v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateToolCall("read", json.RawMessage(`{"filePath":".env"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("read filePath=.env: verdict=%v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateToolCall("read", json.RawMessage(`{"absolute_path":"`+filepath.ToSlash(filepath.Join(ws, ".env"))+`"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("read absolute_path=.env: verdict=%v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateToolCall("write", json.RawMessage(`{"filename":".env","contents":"X=1"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("write filename=.env: verdict=%v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateToolCall("bash", json.RawMessage(`{"script":"cat .env"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("bash script='cat .env': verdict=%v, want VerdictAsk", ev.Verdict)
	}
	if ev := EvaluateToolCall("run_code", json.RawMessage(`{"script":"return tools.read('pkg/hello.txt');"}`), "ask", ws, brain, false, nil); ev.Verdict != VerdictAllow {
		t.Fatalf("run_code script PTC: verdict=%v, want VerdictAllow", ev.Verdict)
	}
	if ev := EvaluateToolCall("search", json.RawMessage(`{"directory":".env","pattern":"SECRET"}`), "auto", ws, brain, false, nil); ev.Verdict != VerdictAsk {
		t.Fatalf("search directory=.env: verdict=%v, want VerdictAsk", ev.Verdict)
	}

	// 2. Collisions (alias + canonical OR two aliases) ALWAYS fail closed in policy AND tools.
	collisions := []struct {
		tool string
		raw  string
	}{
		{"read", `{"path":"pkg/hello.txt","file_path":".env"}`},
		{"read", `{"file_path":"pkg/hello.txt","filename":".env"}`},
		{"write", `{"path":"out.txt","content":"a","contents":"b"}`},
		{"bash", `{"command":"echo ok","cmd":"rm -rf /"}`},
		{"bash", `{"cmd":"echo a","script":"echo b"}`},
		{"run_code", `{"code":"return 1","script":"return 2"}`},
		{"edit", `{"path":"pkg/hello.txt","edits":[{"old_text":"line1","old_string":"line2","new_text":"x"}]}`},
		{"search", `{"pattern":"x","path":"pkg","dir":"."}`},
		{"glob", `{"pattern":"*.txt","directory":"pkg","dir":"."}`},
		{"inspect", `{"path":"pkg","file_path":"."}`},
	}
	for _, tc := range collisions {
		if ev := EvaluateToolCall(tc.tool, json.RawMessage(tc.raw), "auto", ws, brain, false, nil); ev.Verdict != VerdictDeny {
			t.Errorf("EvaluateToolCall(%s, %s) = %v, want VerdictDeny", tc.tool, tc.raw, ev.Verdict)
		}
	}

	// 3. End-to-end aliased execution for read, write, edit (nested + top-level), run_code, search, glob, inspect.
	sb := NewSandbox(ws)
	readTool := &ReadTool{CWD: ws, Sandbox: sb}
	readRes, err := readTool.Execute(context.Background(), json.RawMessage(`{"filePath":"pkg/hello.txt","start_line":2,"max_lines":2}`), nil)
	if err != nil {
		t.Fatalf("aliased read failed: %v", err)
	}
	if got := envBody(t, readRes); got != "line2\nline3" {
		t.Fatalf("aliased read body = %q, want %q", got, "line2\nline3")
	}

	writeTool := &WriteTool{CWD: ws, Sandbox: sb}
	if _, err := writeTool.Execute(context.Background(), json.RawMessage(`{"file_path":"pkg/written.txt","contents":"alpha\nbeta\n"}`), nil); err != nil {
		t.Fatalf("aliased write failed: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(sub, "written.txt")); string(data) != "alpha\nbeta\n" {
		t.Fatalf("aliased write content = %q", string(data))
	}

	editTool := &EditTool{CWD: ws, Sandbox: sb}
	if _, err := editTool.Execute(context.Background(), json.RawMessage(`{"filename":"pkg/written.txt","edits":[{"old_string":"alpha","new_str":"ALPHA"}]}`), nil); err != nil {
		t.Fatalf("aliased nested edit failed: %v", err)
	}
	if _, err := editTool.Execute(context.Background(), json.RawMessage(`{"file_path":"pkg/written.txt","old":"beta","new":"BETA"}`), nil); err != nil {
		t.Fatalf("aliased top-level edit failed: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(sub, "written.txt")); string(data) != "ALPHA\nBETA\n" {
		t.Fatalf("aliased edit content = %q", string(data))
	}

	jsTool := &ExecScriptTool{CWD: ws, Sandbox: sb}
	jsRes, err := jsTool.Execute(context.Background(), json.RawMessage(`{"script":"return 6 * 7;","readonly":true}`), nil)
	if err != nil || strings.TrimSpace(envBody(t, jsRes)) != "42" {
		t.Fatalf("aliased run_code script failed: err=%v body=%q", err, envBody(t, jsRes))
	}

	searchTool := &SearchTool{CWD: ws, Sandbox: sb}
	sRes, err := searchTool.Execute(context.Background(), json.RawMessage(`{"pattern":"ALPHA","dir":"pkg"}`), nil)
	if err != nil || !strings.Contains(envBody(t, sRes), "written.txt") {
		t.Fatalf("aliased search failed: err=%v body=%q", err, envBody(t, sRes))
	}
	globTool := &GlobTool{CWD: ws, Sandbox: sb}
	gRes, err := globTool.Execute(context.Background(), json.RawMessage(`{"pattern":"*.txt","directory":"pkg"}`), nil)
	if err != nil || !strings.Contains(envBody(t, gRes), "written.txt") {
		t.Fatalf("aliased glob failed: err=%v body=%q", err, envBody(t, gRes))
	}
	inspectTool := &InspectTool{CWD: ws, Sandbox: sb}
	iRes, err := inspectTool.Execute(context.Background(), json.RawMessage(`{"dir":"pkg"}`), nil)
	if err != nil || !strings.Contains(envBody(t, iRes), "written.txt") {
		t.Fatalf("aliased inspect failed: err=%v body=%q", err, envBody(t, iRes))
	}

	// 4. Missing required parameters include missing key(s) AND valid schema parameters.
	if _, err := writeTool.Execute(context.Background(), json.RawMessage(`{"path":"pkg/x.txt"}`), nil); err == nil ||
		!strings.Contains(err.Error(), "content") || !strings.Contains(err.Error(), "Valid parameters:") || !strings.Contains(err.Error(), "overwrite (boolean, optional)") {
		t.Fatalf("write missing content error lacked schema hint: %v", err)
	}
	if _, err := editTool.Execute(context.Background(), json.RawMessage(`{"path":"pkg/written.txt"}`), nil); err == nil ||
		!strings.Contains(err.Error(), "edits") || !strings.Contains(err.Error(), "Valid parameters:") || !strings.Contains(err.Error(), "edits (array, required)") {
		t.Fatalf("edit missing edits error lacked schema hint: %v", err)
	}
	if _, err := (&BashTool{CWD: ws, Sandbox: sb}).Execute(context.Background(), json.RawMessage(`{}`), nil); err == nil ||
		!strings.Contains(err.Error(), "command") || !strings.Contains(err.Error(), "Valid parameters:") || !strings.Contains(err.Error(), "background (boolean, optional)") {
		t.Fatalf("bash missing command error lacked schema hint: %v", err)
	}
}
