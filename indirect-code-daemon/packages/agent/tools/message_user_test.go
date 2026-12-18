package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMessageUserToolValidationAndDelivery(t *testing.T) {
	t.Parallel()

	var delivered []string
	tool := &MessageUserTool{
		OnSend: func(_ context.Context, msg string) error {
			delivered = append(delivered, msg)
			return nil
		},
	}

	// Empty message returns a structured tool error without invoking OnSend.
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"message":"   "}`), nil)
	if err != nil {
		t.Fatalf("unexpected hard error: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected IsError=true for blank message")
	}
	if len(delivered) != 0 {
		t.Fatalf("OnSend should not run for blank message, got %v", delivered)
	}

	// Valid long message is delivered completely untruncated.
	longMsg := strings.Repeat("Found root cause in auth/token.go:42 — ", 400)
	raw, _ := json.Marshal(map[string]string{"message": longMsg})
	res, err = tool.Execute(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %+v", res)
	}
	if res.EndTurn {
		t.Fatal("message_user must NOT end the turn")
	}
	if len(delivered) != 1 || delivered[0] != strings.TrimSpace(longMsg) {
		t.Fatalf("delivered mismatch: got len=%d", len(delivered))
	}
	if got := envBody(t, res); !strings.Contains(got, "finish_entire_request") {
		t.Fatalf("expected user-mode ack, got %q", got)
	}

	// Parent recipient mode uses parent-focused phrasing and description.
	parentTool := &MessageUserTool{
		Recipient: "parent",
		OnSend: func(_ context.Context, msg string) error {
			if msg == "boom" {
				return errors.New("parent delivery failed")
			}
			return nil
		},
	}
	if !strings.Contains(parentTool.Description(), "parent agent") {
		t.Fatalf("expected parent description, got %q", parentTool.Description())
	}
	resParent, err := parentTool.Execute(context.Background(), json.RawMessage(`{"message":"Checked the handler — ready to patch."}`), nil)
	if err != nil || resParent.IsError {
		t.Fatalf("parent Execute failed: res=%+v err=%v", resParent, err)
	}
	if got := envBody(t, resParent); !strings.Contains(got, "parent agent") {
		t.Fatalf("expected parent ack, got %q", got)
	}
	if _, err := parentTool.Execute(context.Background(), json.RawMessage(`{"message":"boom"}`), nil); err == nil {
		t.Fatal("expected OnSend error to propagate")
	}
}
