package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// MessageUserTool lets an agentic session deliver a normal Markdown message
// mid-turn without ending the turn and without waiting for the gated summary
// timer. In a main session the message renders as a normal assistant message
// in the user's transcript; in a subagent session it renders as a normal
// assistant message in the child transcript AND is forwarded untruncated back
// to the parent session so the child can answer parent messages mid-turn.
type MessageUserTool struct {
	// Recipient selects the target phrasing ("parent" for subagents, "user" or
	// empty for main/interactive sessions).
	Recipient string
	// OnSend runs after argument validation to perform any side-effect delivery
	// (e.g., forwarding a child subagent's reply to its parent session).
	OnSend func(ctx context.Context, message string) error
}

// MessageUserArgs are the model-facing arguments of the message_user tool.
type MessageUserArgs struct {
	Message string `json:"message"`
}

const messageUserSchema = `{"type":"object","properties":{"message":{"type":"string","description":"The Markdown message to send. Displayed as a normal assistant message in the transcript; in a subagent session, also delivered directly to your parent agent."}},"required":["message"]}`

func (*MessageUserTool) Name() string { return "message_user" }

func (t *MessageUserTool) Description() string {
	if strings.EqualFold(strings.TrimSpace(t.Recipient), "parent") {
		return "Send a Markdown message immediately back to your parent agent (and display it as a normal assistant message in your transcript) without ending your turn. Use this to reply to mid-turn messages from your parent, share important findings early, or report a blocker while continuing your work."
	}
	return "Send a Markdown message directly to the user mid-turn without ending your turn. Displayed as a normal assistant message in the chat transcript. Use this when the user asked for an intermediate answer or explanation before/while you continue working, or to share an important finding mid-turn without waiting for finish_entire_request. Do not use it to narrate routine tool steps."
}

func (*MessageUserTool) Schema() json.RawMessage {
	return json.RawMessage(messageUserSchema)
}

func (t *MessageUserTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args MessageUserArgs
	if err := unmarshalArgs(raw, &args); err != nil {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("invalid arguments for message_user: %v", err)}},
		}, nil
	}
	msg := strings.TrimSpace(args.Message)
	if msg == "" {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: "message is required: write the Markdown message to send."}},
		}, nil
	}
	if t != nil && t.OnSend != nil {
		if err := t.OnSend(ctx, msg); err != nil {
			return core.ToolResult{}, err
		}
	}
	recipient := "user"
	ack := "Message delivered to the user. Continue your work and call finish_entire_request when the entire request is done."
	if t != nil && strings.EqualFold(strings.TrimSpace(t.Recipient), "parent") {
		recipient = "parent"
		ack = "Message delivered to your parent agent. Continue your work, or stop when your task is complete."
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: ack}},
		Attrs: []core.Attr{
			{Key: "recipient", Value: recipient},
			{Key: "info", Value: "Message delivered."},
		},
		Details: map[string]any{
			"recipient": recipient,
		},
	}, nil
}
