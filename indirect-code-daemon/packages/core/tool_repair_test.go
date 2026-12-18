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
