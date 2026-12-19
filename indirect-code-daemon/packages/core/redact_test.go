package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

type secretLeakTool struct {
	name      string
	progress  string
	outText   string
	outErr    error
	details   any
	seenArgs  json.RawMessage
	doPanic   string
}

func (s *secretLeakTool) Name() string            { return s.name }
func (s *secretLeakTool) Description() string     { return "test tool" }
func (s *secretLeakTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }

func (s *secretLeakTool) Execute(_ context.Context, args json.RawMessage, progress func(string)) (ToolResult, error) {
	s.seenArgs = append(json.RawMessage(nil), args...)
	if s.progress != "" && progress != nil {
		progress(s.progress)
	}
	if s.doPanic != "" {
		panic(s.doPanic)
	}
	if s.outErr != nil {
		return ToolResult{}, s.outErr
	}
	return ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: s.outText}},
		Attrs:   []Attr{{Key: "info", Value: s.outText}},
		Details: s.details,
	}, nil
}

func TestAgentRedactsProgressErrorsDetailsAndStartArgs(t *testing.T) {
	t.Parallel()
	const rawSecret = "sk-live-top-secret-987654"
	const placeholder = "$[SECRET:API_KEY]$"
	redactStr := func(s string) string {
		return strings.ReplaceAll(s, rawSecret, placeholder)
	}

	tool := &secretLeakTool{
		name:     "echo_secret",
		progress: "streaming " + rawSecret + " chunk",
		outText:  "output=" + rawSecret,
		details: map[string]any{
			"nested": map[string]any{"token": rawSecret},
			"items":  []any{"prefix-" + rawSecret},
		},
	}
	a := NewAgent(nil, "test", "", Registry{tool.name: tool})
	a.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		return true, "", json.RawMessage(`{"cmd":"curl -H '` + rawSecret + `'"}`)
	}
	a.SetRedactors(redactStr, func(res ToolResult) ToolResult {
		for i, c := range res.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				tb.Text = redactStr(tb.Text)
				res.Content[i] = tb
			}
		}
		for i := range res.Attrs {
			res.Attrs[i].Value = redactStr(res.Attrs[i].Value)
		}
		if m, ok := res.Details.(map[string]any); ok {
			b, _ := json.Marshal(m)
			var out map[string]any
			_ = json.Unmarshal([]byte(redactStr(string(b))), &out)
			res.Details = out
		}
		return res
	})

	var startArgs json.RawMessage
	var progressTexts []string
	res := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_1",
		Name:      tool.name,
		Arguments: json.RawMessage(`{"cmd":"curl -H '` + placeholder + `'"}`),
	}, func(ev AgentEvent) {
		switch e := ev.(type) {
		case EvToolExecutionStart:
			startArgs = e.Args
		case EvToolProgress:
			progressTexts = append(progressTexts, e.Text)
		}
	})

	if !strings.Contains(string(tool.seenArgs), rawSecret) {
		t.Fatalf("tool should have executed with real secret, got %s", string(tool.seenArgs))
	}
	if strings.Contains(string(startArgs), rawSecret) || !strings.Contains(string(startArgs), placeholder) {
		t.Fatalf("EvToolExecutionStart.Args leaked raw secret: %s", string(startArgs))
	}
	if len(progressTexts) != 1 || strings.Contains(progressTexts[0], rawSecret) || !strings.Contains(progressTexts[0], placeholder) {
		t.Fatalf("EvToolProgress leaked raw secret: %+v", progressTexts)
	}
	resJSON, _ := json.Marshal(res)
	if strings.Contains(string(resJSON), rawSecret) {
		t.Fatalf("ToolResult leaked raw secret: %s", string(resJSON))
	}
	if !strings.Contains(string(resJSON), placeholder) {
		t.Fatalf("ToolResult missing placeholder: %s", string(resJSON))
	}

	// Tool error path must also redact.
	errTool := &secretLeakTool{
		name:   "err_secret",
		outErr: errors.New("boom with " + rawSecret),
	}
	a.Tools[errTool.name] = errTool
	errRes := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_2",
		Name:      errTool.name,
		Arguments: json.RawMessage(`{}`),
	}, nil)
	errJSON, _ := json.Marshal(errRes)
	if !errRes.IsError || strings.Contains(string(errJSON), rawSecret) || !strings.Contains(string(errJSON), placeholder) {
		t.Fatalf("error ToolResult leaked raw secret: %s", string(errJSON))
	}

	// Panic recovery path must also redact.
	panicTool := &secretLeakTool{
		name:    "panic_secret",
		doPanic: "exploded " + rawSecret,
	}
	a.Tools[panicTool.name] = panicTool
	panicRes := a.runOneTool(context.Background(), provider.ToolCallBlock{
		ID:        "tc_3",
		Name:      panicTool.name,
		Arguments: json.RawMessage(`{}`),
	}, nil)
	panicJSON, _ := json.Marshal(panicRes)
	if !panicRes.IsError || strings.Contains(string(panicJSON), rawSecret) || !strings.Contains(string(panicJSON), placeholder) {
		t.Fatalf("panic ToolResult leaked raw secret: %s", string(panicJSON))
	}
}
