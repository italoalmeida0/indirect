package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// GoalToolRequest is the structured input for the root-only `goal` tool.
type GoalToolRequest struct {
	Op         string `json:"op"`
	Note       string `json:"note,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Reason     string `json:"reason,omitempty"`
	NeedsHuman bool   `json:"needs_human,omitempty"`
}

// GoalToolResponse is the structured reply returned by the session actor.
type GoalToolResponse struct {
	Text    string
	Details map[string]any
	IsError bool
}

// GoalHost owns durable GoalState mutations on the session actor.
type GoalHost interface {
	HandleGoalTool(ctx context.Context, req GoalToolRequest) (GoalToolResponse, error)
}

// GoalTool exposes structured Goal Mode operations strictly to the root/main
// agent while a Goal is active. Subagents and Swarm workers never see this tool.
type GoalTool struct {
	Host GoalHost
}

func (*GoalTool) Name() string { return "goal" }

func (*GoalTool) Description() string {
	return "Inspect or update the session's active Goal Mode state (main agent only). Ops: `get` (read distilled objective, completion criteria, progress notes, remaining deadline, and latest Judge feedback), `progress` (append a durable checkpoint `note` that survives compaction/restarts), `complete` (assert 100% completion with `summary` for independent Goal Judge verification at turn end), `blocked` (report a blocker with `reason` and optional `needs_human: true`). Models cannot pause, resume, clear, or extend a user goal."
}

func (*GoalTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"op":{"type":"string","enum":["get","progress","complete","blocked"],"description":"Goal operation to execute."},"note":{"type":"string","description":"Concise milestone checkpoint note (required for op='progress')."},"summary":{"type":"string","description":"Verification summary asserting all completion criteria are satisfied (required for op='complete')."},"reason":{"type":"string","description":"Concrete description of the blocker and alternatives already tried (required for op='blocked')."},"needs_human":{"type":"boolean","default":false,"description":"Set true for op='blocked' only when human credentials, external access, or a user product decision is strictly required."}},"required":["op"],"additionalProperties":false}`)
}

func (*GoalTool) ToolConcurrencyClass(json.RawMessage) string { return core.ToolConcurrencyExclusive }

func (t *GoalTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var req GoalToolRequest
	if err := unmarshalArgs(raw, &req); err != nil {
		return core.ToolResult{}, err
	}
	req.Op = strings.ToLower(strings.TrimSpace(req.Op))
	switch req.Op {
	case "get":
	case "progress":
		req.Note = strings.TrimSpace(req.Note)
		if req.Note == "" {
			return core.ToolResult{}, fmt.Errorf("goal: 'note' is required for op='progress'")
		}
		if len([]rune(req.Note)) > 1000 {
			req.Note = string([]rune(req.Note)[:1000])
		}
	case "complete":
		req.Summary = strings.TrimSpace(req.Summary)
		if req.Summary == "" {
			return core.ToolResult{}, fmt.Errorf("goal: 'summary' is required for op='complete'")
		}
	case "blocked":
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Reason == "" {
			return core.ToolResult{}, fmt.Errorf("goal: 'reason' is required for op='blocked'")
		}
	case "pause", "resume", "clear", "cancel", "delete", "stop", "extend", "set_deadline", "edit", "set":
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{
				Text: fmt.Sprintf("goal: op %q is forbidden — only the human user may pause, resume, clear, edit, or extend a goal's deadline.", req.Op),
			}},
		}, nil
	default:
		return core.ToolResult{}, fmt.Errorf("goal: invalid op %q (must be get, progress, complete, or blocked)", req.Op)
	}
	if t.Host == nil {
		return core.ToolResult{}, fmt.Errorf("goal: no active goal host available")
	}
	resp, err := t.Host.HandleGoalTool(ctx, req)
	if err != nil {
		return core.ToolResult{}, err
	}
	return core.ToolResult{
		IsError: resp.IsError,
		Content: []provider.Content{provider.TextBlock{Text: resp.Text}},
		Attrs:   []core.Attr{{Key: "op", Value: req.Op}},
		Details: resp.Details,
	}, nil
}
