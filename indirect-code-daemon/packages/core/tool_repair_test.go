package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

type schemaRecordingTool struct {
	name     string
	schema   string
	calls    int32
	lastArgs json.RawMessage
}

func (t *schemaRecordingTool) Name() string            { return t.name }
func (t *schemaRecordingTool) Description() string     { return "schema recording tool" }
func (t *schemaRecordingTool) Schema() json.RawMessage { return json.RawMessage(t.schema) }
func (t *schemaRecordingTool) Execute(_ context.Context, args json.RawMessage, _ func(string)) (ToolResult, error) {
	atomic.AddInt32(&t.calls, 1)
	t.lastArgs = append(json.RawMessage(nil), args...)
	return ToolResult{Content: []provider.Content{provider.TextBlock{Text: "ok"}}}, nil
}

func TestRepairToolCallAllSafeRepairsAndNote(t *testing.T) {
	t.Parallel()
	schema := `{
		"type": "object",
		"properties": {
			"path": {"type": "string"},
			"items": {"type": "array", "items": {"type": "string"}},
			"bounds": {"type": "object", "properties": {"x1": {"type": "integer"}}},
			"overwrite": {"type": "boolean"}
		}
	}`
	tool := &schemaRecordingTool{name: "read", schema: schema}
	reg := NewRegistry(tool)

	// 1. Stray XML tag on tool name + raw control char in string + trailing XML junk + double-encoded array/object + string boolean.
	raw := json.RawMessage("{\"path\":\"line1\nline2\",\"items\":\"[\\\"a\\\",\\\"b\\\"]\",\"bounds\":\"{\\\"x1\\\":0}\",\"overwrite\":\"true\"}</arg_value></tool_call>")
	rep, err := RepairToolCall("read<|call|>", raw, reg)
	if err != nil {
		t.Fatalf("RepairToolCall returned error: %v", err)
	}
	if rep.Name != "read" {
		t.Fatalf("Name = %q, want read", rep.Name)
	}
	if len(rep.Repairs) < 4 {
		t.Fatalf("expected >=4 repair entries, got %v", rep.Repairs)
	}
	if note := rep.Note(); !strings.HasPrefix(note, "<tool-repair>") || !strings.HasSuffix(note, "</tool-repair>") {
		t.Fatalf("unexpected repair note: %q", note)
	}

	var parsed struct {
		Path      string         `json:"path"`
		Items     []string       `json:"items"`
		Bounds    map[string]int `json:"bounds"`
		Overwrite bool           `json:"overwrite"`
	}
	if err := json.Unmarshal(rep.Args, &parsed); err != nil {
		t.Fatalf("repaired JSON failed unmarshal: %v (%s)", err, string(rep.Args))
	}
	if parsed.Path != "line1\nline2" {
		t.Fatalf("path = %q", parsed.Path)
	}
	if len(parsed.Items) != 2 || parsed.Items[0] != "a" || parsed.Items[1] != "b" {
		t.Fatalf("items = %#v", parsed.Items)
	}
	if parsed.Bounds["x1"] != 0 {
		t.Fatalf("bounds = %#v", parsed.Bounds)
	}
	if !parsed.Overwrite {
		t.Fatalf("overwrite = false, want true")
	}

	// 2. Clean valid call produces zero repair notes.
	cleanArgs := json.RawMessage(`{"path":"a.go","items":["x"],"overwrite":false}`)
	cleanRep, err := RepairToolCall("read", cleanArgs, reg)
	if err != nil {
		t.Fatalf("clean RepairToolCall failed: %v", err)
	}
	if cleanRep.Note() != "" {
		t.Fatalf("expected empty note for valid call, got %q", cleanRep.Note())
	}
}

func TestRepairToolCallRefusesUnterminatedStringAndTruncatedObject(t *testing.T) {
	t.Parallel()
	writeTool := &schemaRecordingTool{
		name:   "write",
		schema: `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}`,
	}
	reg := NewRegistry(writeTool)
	a := NewAgent(nil, "m", "", reg)

	// Truncated mid-string: MUST refuse and NEVER execute writeTool!
	truncString := json.RawMessage(`{"path":"important.go","content":"package main\nfunc main() {`)
	res := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_trunc_1",
		Name:      "write",
		Arguments: truncString,
	}, nil)
	if !res.IsError {
		t.Fatalf("expected error on unterminated JSON string, got success")
	}
	if atomic.LoadInt32(&writeTool.calls) != 0 {
		t.Fatalf("truncated write MUST NOT execute, ran %d times", writeTool.calls)
	}
	if _, err := RepairToolCall("write", truncString, reg); !errors.Is(err, ErrTruncatedToolArgs) {
		t.Fatalf("expected ErrTruncatedToolArgs, got %v", err)
	}

	// Unclosed JSON object missing closing brace: MUST refuse as well!
	truncObj := json.RawMessage(`{"path":"important.go","content":"ok"`)
	if _, err := RepairToolCall("write", truncObj, reg); !errors.Is(err, ErrTruncatedToolArgs) {
		t.Fatalf("expected ErrTruncatedToolArgs for unclosed object, got %v", err)
	}
}

func TestRepairToolCallAppendsNoteIntoToolResultWhenRepaired(t *testing.T) {
	t.Parallel()
	tool := &schemaRecordingTool{
		name:   "edit",
		schema: `{"type":"object","properties":{"path":{"type":"string"},"dry_run":{"type":"boolean"}}}`,
	}
	a := NewAgent(nil, "m", "", NewRegistry(tool))
	res := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_rep_1",
		Name:      "edit</arg>",
		Arguments: json.RawMessage(`{"path":"a.go","dry_run":"false"}`),
	}, nil)
	if res.IsError {
		t.Fatalf("expected repaired call to succeed, got %+v", res.Content)
	}
	body := res.Content[0].(provider.TextBlock).Text
	if !strings.Contains(body, "<tool-repair>") {
		t.Fatalf("expected <tool-repair> note in result, got %q", body)
	}
}

func TestStopLengthWithToolCallsNeverExecutesAndSynthesizesErrors(t *testing.T) {
	t.Parallel()
	writeTool := &schemaRecordingTool{
		name:   "write",
		schema: `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}`,
	}
	responses := [][]provider.Event{
		{
			provider.EventStart{Model: "m"},
			provider.EventDone{
				Stop: provider.StopLength,
				Message: provider.Message{
					Role: provider.RoleAssistant,
					Content: []provider.Content{
						provider.ToolCallBlock{
							ID:        "trunc_call_1",
							Name:      "write",
							Arguments: json.RawMessage(`{"path":"a.go","content":"truncated mid-string`),
						},
					},
				},
			},
		},
		{
			provider.EventStart{Model: "m"},
			provider.EventTextDelta{Delta: "split and recovered"},
			provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "split and recovered"}},
				},
			},
		},
	}
	client := &scriptedClient{responses: responses}
	a := NewAgent(client, "m", "", NewRegistry(writeTool))

	// Verify WAL json.Marshal on every appended message succeeds even with truncated args!
	a.OnMessageAppended = func(m provider.Message) {
		if _, err := json.Marshal(m); err != nil {
			t.Errorf("appended message failed json.Marshal: %v", err)
		}
	}

	if err := a.Prompt(context.Background(), "write big file", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if atomic.LoadInt32(&writeTool.calls) != 0 {
		t.Fatalf("StopLength tool call MUST NEVER execute, ran %d times", writeTool.calls)
	}
	msgs := a.History()
	foundSynthErr := false
	for _, m := range msgs {
		if m.Role != provider.RoleTool {
			continue
		}
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.CallID == "trunc_call_1" && tr.IsError {
				if strings.Contains(toolResultText(tr), "truncated at max_tokens") {
					foundSynthErr = true
				}
			}
		}
	}
	if !foundSynthErr {
		t.Fatalf("expected synthesized StopLength error tool_result for trunc_call_1")
	}
}

func TestStopLengthWithoutToolCallsCapsAtTwoContinueNudges(t *testing.T) {
	t.Parallel()
	// Script 5 consecutive StopLength text responses: agent should nudge at most 2
	// times (total 3 provider calls) and terminate cleanly without looping forever.
	var responses [][]provider.Event
	for i := 0; i < 5; i++ {
		responses = append(responses, []provider.Event{
			provider.EventStart{Model: "m"},
			provider.EventTextDelta{Delta: "partial output chunk"},
			provider.EventDone{
				Stop: provider.StopLength,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "partial output chunk"}},
				},
			},
		})
	}
	client := &scriptedClient{responses: responses}
	a := NewAgent(client, "m", "", Registry{})

	if err := a.Prompt(context.Background(), "write long essay", nil, nil); err != nil {
		t.Fatalf("Prompt returned error: %v", err)
	}
	if client.callIdx != 3 {
		t.Fatalf("provider calls = %d, want 3 (1 initial + 2 StopLength continuation nudges)", client.callIdx)
	}
	nudgeCount := 0
	for _, m := range a.History() {
		if m.Role == provider.RoleUser && extractText(m) == StopLengthContinueNudgeText {
			nudgeCount++
		}
	}
	if nudgeCount != 2 {
		t.Fatalf("StopLength continuation nudges = %d, want 2", nudgeCount)
	}
}

func TestRepairToolCallAliasesBeforeBeforeToolExecuteAndCollisions(t *testing.T) {
	t.Parallel()
	readSchema := `{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["path"]}`
	tool := &schemaRecordingTool{name: "read", schema: readSchema}
	a := NewAgent(nil, "m", "", NewRegistry(tool))

	// 1. Alias normalization happens STRICTLY upstream of BeforeToolExecute and Execute.
	var policySaw json.RawMessage
	a.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		policySaw = append(json.RawMessage(nil), call.Arguments...)
		return true, "", nil
	}
	res := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_alias_1",
		Name:      "read",
		Arguments: json.RawMessage(`{"filePath":"sub/a.go","start_line":10,"max_lines":25}`),
	}, nil)
	if res.IsError {
		t.Fatalf("expected aliased read to succeed, got %+v", res.Content)
	}
	var gotPolicy, gotExec map[string]any
	if err := json.Unmarshal(policySaw, &gotPolicy); err != nil {
		t.Fatalf("policySaw invalid JSON: %v (%s)", err, string(policySaw))
	}
	if err := json.Unmarshal(tool.lastArgs, &gotExec); err != nil {
		t.Fatalf("tool.lastArgs invalid JSON: %v (%s)", err, string(tool.lastArgs))
	}
	if gotPolicy["path"] != "sub/a.go" || gotPolicy["offset"] != float64(10) || gotPolicy["limit"] != float64(25) {
		t.Fatalf("policy did not see canonicalized args: %#v", gotPolicy)
	}
	if string(policySaw) != string(tool.lastArgs) {
		t.Fatalf("policy and tool saw divergent JSON: policy=%s tool=%s", string(policySaw), string(tool.lastArgs))
	}

	// 2. Collision between canonical key and alias (or two aliases) is rejected BEFORE BeforeToolExecute and Execute.
	policyCalled := false
	a.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		policyCalled = true
		return true, "", nil
	}
	for _, bad := range []string{
		`{"path":"README.md","file_path":".env"}`,
		`{"file_path":"a.go","filename":"b.go"}`,
		`{"path":"a.go","start_line":1,"line":2}`,
	} {
		resBad := a.runOneTool(context.Background(), provider.ToolCallBlock{
			ID:        "tc_col",
			Name:      "read",
			Arguments: json.RawMessage(bad),
		}, nil)
		if !resBad.IsError {
			t.Fatalf("expected collision error for %s, got ok", bad)
		}
		if policyCalled {
			t.Fatalf("BeforeToolExecute must not run on colliding args %s", bad)
		}
		if atomic.LoadInt32(&tool.calls) != 1 {
			t.Fatalf("tool must not execute on colliding args %s", bad)
		}
	}

	// 3. Missing required parameter produces missing key(s) AND concise valid parameter schema listing.
	a.BeforeToolExecute = nil
	resMissing := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_miss_1",
		Name:      "read",
		Arguments: json.RawMessage(`{"limit":10}`),
	}, nil)
	if !resMissing.IsError {
		t.Fatal("expected error for missing required parameter path")
	}
	errText := resMissing.Content[0].(provider.TextBlock).Text
	for _, want := range []string{
		`missing required parameter "path"`,
		"Valid parameters:",
		"path (string, required)",
		"limit (integer, optional)",
		"offset (integer, optional)",
	} {
		if !strings.Contains(errText, want) {
			t.Errorf("missing-arg error missing %q:\n%s", want, errText)
		}
	}
	if atomic.LoadInt32(&tool.calls) != 1 {
		t.Fatalf("tool must not execute when required args are missing")
	}
}

func TestCanonicalizeToolArgsEditNestedAndTopLevelAliases(t *testing.T) {
	t.Parallel()
	// Nested edits[] aliases (including double-encoded string edits).
	canon, repairs, err := CanonicalizeToolArgsForTool("edit", json.RawMessage(`{"file_path":"x.go","edits":[{"old_string":"a","new_str":"b"},{"old":"c","new":"d"}]}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repairs) < 4 {
		t.Fatalf("expected alias repairs, got %v", repairs)
	}
	var parsed struct {
		Path  string `json:"path"`
		Edits []struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(canon, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Path != "x.go" || len(parsed.Edits) != 2 || parsed.Edits[0].OldText != "a" || parsed.Edits[0].NewText != "b" || parsed.Edits[1].OldText != "c" || parsed.Edits[1].NewText != "d" {
		t.Fatalf("unexpected canonical edit args: %+v (%s)", parsed, string(canon))
	}

	// Top-level old_string/new_string promoted into canonical edits[].
	canonTop, _, err := CanonicalizeToolArgsForTool("edit", json.RawMessage(`{"filePath":"x.go","old_string":"foo","new_string":"bar"}`))
	if err != nil {
		t.Fatalf("top-level edit alias failed: %v", err)
	}
	var parsedTop struct {
		Path  string `json:"path"`
		Edits []struct {
			OldText string `json:"old_text"`
			NewText string `json:"new_text"`
		} `json:"edits"`
	}
	if err := json.Unmarshal(canonTop, &parsedTop); err != nil {
		t.Fatal(err)
	}
	if parsedTop.Path != "x.go" || len(parsedTop.Edits) != 1 || parsedTop.Edits[0].OldText != "foo" || parsedTop.Edits[0].NewText != "bar" {
		t.Fatalf("unexpected top-level edit canonicalization: %+v (%s)", parsedTop, string(canonTop))
	}

	// Collisions inside edits[] or mixing edits + top-level old_string MUST fail.
	for _, bad := range []string{
		`{"path":"x.go","edits":[{"old_text":"a","old_string":"b","new_text":"c"}]}`,
		`{"path":"x.go","edits":[{"old_str":"a","old":"b","new_text":"c"}]}`,
		`{"path":"x.go","edits":[{"old_text":"a","new_string":"b","new":"c"}]}`,
		`{"path":"x.go","edits":[{"old_text":"a","new_text":"b"}],"old_string":"x","new_string":"y"}`,
	} {
		if _, _, err := CanonicalizeToolArgsForTool("edit", json.RawMessage(bad)); err == nil {
			t.Errorf("expected collision error for edit args: %s", bad)
		}
	}
}
