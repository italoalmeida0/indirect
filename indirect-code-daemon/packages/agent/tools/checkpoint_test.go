package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func extractResultText(res core.ToolResult) string {
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			return tb.Text
		}
	}
	return ""
}

func TestCheckpointToolValidationAndLegacyArgs(t *testing.T) {
	t.Parallel()

	tool := &CheckpointTool{}
	if tool.Name() != "checkpoint" {
		t.Fatalf("Name() = %q, want checkpoint", tool.Name())
	}
	if cls := tool.ToolConcurrencyClass(nil); cls != "read" {
		t.Fatalf("ToolConcurrencyClass() = %q, want read", cls)
	}

	// Test < 20 chars status
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"status":"Too short","working_notes":"- next: edit core"}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError || !strings.Contains(extractResultText(res), "too short") {
		t.Fatalf("expected too short error, got: %+v", res)
	}

	// Test missing working_notes
	res, err = tool.Execute(context.Background(), json.RawMessage(`{"status":"Finished updating policy tests, running suite next.","working_notes":"   "}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError || !strings.Contains(extractResultText(res), "working_notes is required") {
		t.Fatalf("expected working_notes is required error, got: %+v", res)
	}

	// Test valid canonical args with truncation > 500 runes
	called := false
	var gotStatus, gotNotes string
	tool.OnCheckpoint = func(status, workingNotes string) error {
		called = true
		gotStatus = status
		gotNotes = workingNotes
		return nil
	}

	longStatus := strings.Repeat("é", 600)
	payload, _ := json.Marshal(map[string]string{
		"status":        longStatus,
		"working_notes": "- verified checkpoint.go\n- next: run go test",
	})
	res, err = tool.Execute(context.Background(), payload, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res.Content)
	}
	if !called {
		t.Fatal("expected OnCheckpoint to be called")
	}
	if r := []rune(gotStatus); len(r) != 501 || r[500] != '…' {
		t.Fatalf("expected 500 runes + ellipsis, got %d runes", len(r))
	}
	if gotNotes != "- verified checkpoint.go\n- next: run go test" {
		t.Fatalf("unexpected working_notes: %q", gotNotes)
	}
	if extractResultText(res) != "Checkpoint saved. Continue your work." {
		t.Fatalf("unexpected result text: %q", extractResultText(res))
	}
	if got := envAttr(res, "info"); got != "Checkpoint saved." {
		t.Fatalf("info attr = %q, want Checkpoint saved.", got)
	}

	// Legacy for_user/for_me keys are no longer accepted.
	called = false
	res, err = tool.Execute(context.Background(), json.RawMessage(`{"for_user":"Updated parser and verified schema tests.","for_me":"- parser.go done"}`), nil)
	if err != nil || !res.IsError || called {
		t.Fatalf("expected legacy for_user/for_me to be rejected: err=%v res=%+v called=%v", err, res, called)
	}
}
