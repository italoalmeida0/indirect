package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

type stubGoalHost struct {
	got  GoalToolRequest
	resp GoalToolResponse
	err  error
}

func (s *stubGoalHost) HandleGoalTool(_ context.Context, req GoalToolRequest) (GoalToolResponse, error) {
	s.got = req
	return s.resp, s.err
}

func TestGoalToolAuthorityGuardsAndValidation(t *testing.T) {
	t.Parallel()

	host := &stubGoalHost{resp: GoalToolResponse{Text: `{"ok":true}`}}
	gt := &GoalTool{Host: host}

	// Forbidden authority mutations must fail closed with IsError=true.
	for _, op := range []string{"pause", "resume", "clear", "cancel", "delete", "extend", "set_deadline", "edit"} {
		raw, _ := json.Marshal(map[string]any{"op": op})
		res, err := gt.Execute(context.Background(), raw, nil)
		if err != nil {
			t.Fatalf("op=%q returned transport error %v, expected IsError tool result", op, err)
		}
		if !res.IsError {
			t.Fatalf("op=%q should be rejected with IsError=true", op)
		}
		txt := res.Content[0].(provider.TextBlock).Text
		if !strings.Contains(txt, "forbidden") {
			t.Fatalf("op=%q expected forbidden explanation, got %q", op, txt)
		}
	}

	// Required field validation.
	for _, raw := range []string{
		`{"op":"progress"}`,
		`{"op":"progress","note":"   "}`,
		`{"op":"complete"}`,
		`{"op":"blocked"}`,
		`{"op":"unknown_op"}`,
	} {
		if _, err := gt.Execute(context.Background(), json.RawMessage(raw), nil); err == nil {
			t.Fatalf("expected validation error for %s", raw)
		}
	}

	// Valid calls delegate cleanly.
	res, err := gt.Execute(context.Background(), json.RawMessage(`{"op":"progress","note":"Tests green"}`), nil)
	if err != nil {
		t.Fatalf("progress failed: %v", err)
	}
	if res.IsError || host.got.Op != "progress" || host.got.Note != "Tests green" {
		t.Fatalf("unexpected progress dispatch: res=%+v got=%+v", res, host.got)
	}

	res, err = gt.Execute(context.Background(), json.RawMessage(`{"op":"blocked","reason":"Missing API token","needs_human":true}`), nil)
	if err != nil {
		t.Fatalf("blocked failed: %v", err)
	}
	if res.IsError || host.got.Op != "blocked" || !host.got.NeedsHuman || host.got.Reason != "Missing API token" {
		t.Fatalf("unexpected blocked dispatch: res=%+v got=%+v", res, host.got)
	}
}
