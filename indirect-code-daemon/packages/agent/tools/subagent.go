package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

const (
	DefaultSubagentAwaitSeconds = 270
	MaxSubagentAwaitSeconds     = 270
)

// SubagentSpawnRequest describes a request to spawn a new subagent or continue
// an existing direct-child subagent session.
type SubagentSpawnRequest struct {
	Agent     string
	Role      string
	Prompt    string
	Model     string
	Workspace string
	SessionID string
	Fork      bool
}

// SubagentHandle is returned immediately by invoke_subagent and send_message.
type SubagentHandle struct {
	SessionID     string `json:"sessionId"`
	ParentID      string `json:"parentSessionId"`
	Role          string `json:"role"`
	Agent         string `json:"agent"`
	Model         string `json:"model"`
	WorkspaceMode string `json:"workspaceMode"`
	WorkspacePath string `json:"workspacePath"`
	Status        string `json:"status"`
	Depth         int    `json:"depth"`
	Continued     bool   `json:"continued,omitempty"`
	Forked        bool   `json:"forked,omitempty"`
	DirtyWarning  string `json:"dirtyWarning,omitempty"`
}

// SubagentStatusSnapshot is a compact model-facing status snapshot for one child.
type SubagentStatusSnapshot struct {
	SessionID          string `json:"sessionId"`
	ParentSessionID    string `json:"parentSessionId"`
	Role               string `json:"role"`
	Agent              string `json:"agent"`
	Model              string `json:"model"`
	WorkspaceMode      string `json:"workspaceMode"`
	WorkspacePath      string `json:"workspacePath"`
	Status             string `json:"status"`
	CurrentTool        string `json:"currentTool,omitempty"`
	StartedAt          int64  `json:"startedAt,omitempty"`
	UpdatedAt          int64  `json:"updatedAt,omitempty"`
	FinishedAt         int64  `json:"finishedAt,omitempty"`
	Summary            string `json:"summary,omitempty"`
	Error              string `json:"error,omitempty"`
	Depth              int    `json:"depth"`
	HasPendingApproval bool   `json:"hasPendingApproval,omitempty"`
}

// SubagentAwaitResult is returned by AwaitSubagents.
type SubagentAwaitResult struct {
	Condition string                   `json:"condition"` // "settled" | "timeout" | "cancelled" | "no_active"
	WaitedSec float64                  `json:"waitedSec"`
	Subagents []SubagentStatusSnapshot `json:"subagents"`
}

// SubagentHost bridges the 4 subagent tools to the daemon's subagentSupervisor.
type SubagentHost interface {
	InvokeSubagent(ctx context.Context, callerSessionID string, req SubagentSpawnRequest) (SubagentHandle, error)
	SendSubagentMessage(ctx context.Context, callerSessionID, childSessionID, message string) (SubagentHandle, error)
	AwaitSubagents(ctx context.Context, callerSessionID string, sessionIDs []string, waitFor string, maxWait time.Duration, heartbeat func()) (SubagentAwaitResult, error)
	ManageSubagents(ctx context.Context, callerSessionID, action string, sessionIDs []string) ([]SubagentStatusSnapshot, string, error)
	ReadSubagentTranscript(ctx context.Context, callerSessionID string, sessionIDs []string, offset, limit int) ([]SubagentStatusSnapshot, string, error)
}

// ---- invoke_subagent ----

type invokeSubagentArgs struct {
	Agent        string `json:"agent"`
	Role         string `json:"role"`
	Prompt       string `json:"prompt"`
	Model        string `json:"model"`
	Workspace    string `json:"workspace"`
	SessionID    string `json:"sessionId"`
	SessionIDAlt string `json:"session_id"`
	Fork         bool   `json:"fork"`
}

type InvokeSubagentTool struct {
	Host      SubagentHost
	SessionID string
}

func (*InvokeSubagentTool) Name() string { return "invoke_subagent" }

func (*InvokeSubagentTool) Description() string {
	return `Spawn a background subagent (or continue an existing direct child via sessionId) and return immediately with its handle.
Call invoke_subagent multiple times in one assistant step to fan out independent work in parallel.
Profiles (agent):
- "general" (default): full agentic worker (files, shell, search) without interactive user questions.
- "explore": strict read-only codebase research specialist (no writes/edits).
- "self": inherits the parent session's active skills.
- "<skill_name>": uses an installed skill as the subagent profile.
Workspace modes (workspace):
- "inherit" (default): shares the parent's working directory (best for read-only or non-overlapping work).
- "share": provisions an isolated detached git worktree at HEAD (use for parallel code edits).
- "branch": provisions an isolated local git clone (full git isolation).
Context forking (fork):
- Set fork: true to clone the parent session's conversation history into the new subagent so it inherits full prior context and warm KV-cache prefix instead of re-reading files from scratch.
Results deliver automatically when the subagent completes, or you can block with await_subagents.`
}

func (*InvokeSubagentTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "role": {
      "type": "string",
      "description": "Short human-readable role label shown in the UI (e.g. 'Auth Auditor', 'Parser Fix'). Required for new subagents.",
      "maxLength": 100
    },
    "prompt": {
      "type": "string",
      "description": "Complete self-contained task instructions for the subagent. Required."
    },
    "agent": {
      "type": "string",
      "description": "Subagent profile: 'general' (default), 'explore' (read-only), 'self', or a skill name."
    },
    "model": {
      "type": "string",
      "description": "Optional model ID override. Omit to inherit the parent session's model."
    },
    "workspace": {
      "type": "string",
      "enum": ["inherit", "share", "branch"],
      "description": "Workspace isolation mode: 'inherit' (default), 'share' (detached git worktree), or 'branch' (isolated local git clone)."
    },
    "sessionId": {
      "type": "string",
      "description": "Optional existing direct-child subagent sessionId to continue/resume instead of spawning a new session."
    },
    "fork": {
      "type": "boolean",
      "description": "Optional. When true, forks the parent session's conversation history into the new subagent so it inherits full prior context and warm prompt-cache prefix."
    }
  },
  "required": ["prompt"]
}`)
}

func (t *InvokeSubagentTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return core.ToolResult{}, fmt.Errorf("subagent support is unavailable in this session")
	}
	var a invokeSubagentArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	sid := strings.TrimSpace(a.SessionID)
	if sid == "" {
		sid = strings.TrimSpace(a.SessionIDAlt)
	}
	if sid != "" && a.Fork {
		return core.ToolResult{}, fmt.Errorf("fork cannot be combined with sessionId continuation")
	}
	prompt := strings.TrimSpace(a.Prompt)
	if prompt == "" {
		return core.ToolResult{}, fmt.Errorf("prompt is required")
	}
	role := strings.TrimSpace(a.Role)
	if sid == "" && role == "" {
		return core.ToolResult{}, fmt.Errorf("role is required when spawning a new subagent")
	}
	h, err := t.Host.InvokeSubagent(ctx, t.SessionID, SubagentSpawnRequest{
		Agent:     strings.TrimSpace(a.Agent),
		Role:      role,
		Prompt:    prompt,
		Model:     strings.TrimSpace(a.Model),
		Workspace: strings.TrimSpace(a.Workspace),
		SessionID: sid,
		Fork:      a.Fork,
	})
	if err != nil {
		return core.ToolResult{}, err
	}
	attrs := []core.Attr{
		{Key: "session_id", Value: h.SessionID},
		{Key: "role", Value: h.Role},
		{Key: "agent", Value: h.Agent},
		{Key: "model", Value: h.Model},
		{Key: "workspace_mode", Value: h.WorkspaceMode},
		{Key: "workspace_path", Value: h.WorkspacePath},
		{Key: "status", Value: h.Status},
	}
	if h.Continued {
		attrs = append(attrs, core.Attr{Key: "continued", Value: "true"})
	}
	if h.Forked {
		attrs = append(attrs, core.Attr{Key: "forked", Value: "true"})
	}
	if h.DirtyWarning != "" {
		attrs = append(attrs, core.Attr{Key: "warning", Value: h.DirtyWarning})
	}
	attrs = append(attrs, core.Attr{
		Key:   "info",
		Value: fmt.Sprintf("Subagent %q (%s) is running in the background. You may spawn additional subagents in parallel, continue other work, or call await_subagents to wait for completion.", h.Role, h.SessionID),
	})
	details := map[string]any{
		"sessionId":       h.SessionID,
		"parentSessionId": h.ParentID,
		"role":            h.Role,
		"agent":           h.Agent,
		"model":           h.Model,
		"workspaceMode":   h.WorkspaceMode,
		"workspacePath":   h.WorkspacePath,
		"status":          h.Status,
		"depth":           h.Depth,
		"continued":       h.Continued,
	}
	if h.Forked {
		details["forked"] = true
	}
	if h.DirtyWarning != "" {
		details["dirtyWarning"] = h.DirtyWarning
	}
	return core.ToolResult{Attrs: attrs, Details: details}, nil
}

// ---- send_message ----

type sendMessageArgs struct {
	SessionID    string `json:"sessionId"`
	SessionIDAlt string `json:"session_id"`
	Message      string `json:"message"`
}

type SendMessageTool struct {
	Host      SubagentHost
	SessionID string
}

func (*SendMessageTool) Name() string { return "send_message" }

func (*SendMessageTool) Description() string {
	return `Send a follow-up or steering message to an existing direct-child subagent session. If the subagent is running, the message steers its active turn; if idle/done, it resumes the subagent with a new turn.`
}

func (*SendMessageTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "sessionId": {
      "type": "string",
      "description": "The direct-child subagent sessionId returned by invoke_subagent. Required."
    },
    "message": {
      "type": "string",
      "description": "Follow-up or steering instructions to deliver to the subagent. Required."
    }
  },
  "required": ["sessionId", "message"]
}`)
}

func (t *SendMessageTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return core.ToolResult{}, fmt.Errorf("subagent support is unavailable in this session")
	}
	var a sendMessageArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	sid := strings.TrimSpace(a.SessionID)
	if sid == "" {
		sid = strings.TrimSpace(a.SessionIDAlt)
	}
	if sid == "" {
		return core.ToolResult{}, fmt.Errorf("sessionId is required")
	}
	msg := strings.TrimSpace(a.Message)
	if msg == "" {
		return core.ToolResult{}, fmt.Errorf("message is required")
	}
	h, err := t.Host.SendSubagentMessage(ctx, t.SessionID, sid, msg)
	if err != nil {
		return core.ToolResult{}, err
	}
	return core.ToolResult{
		Attrs: []core.Attr{
			{Key: "session_id", Value: h.SessionID},
			{Key: "role", Value: h.Role},
			{Key: "status", Value: h.Status},
			{Key: "info", Value: fmt.Sprintf("Message delivered to subagent %q (%s).", h.Role, h.SessionID)},
		},
		Details: map[string]any{
			"sessionId":       h.SessionID,
			"parentSessionId": h.ParentID,
			"role":            h.Role,
			"agent":           h.Agent,
			"status":          h.Status,
		},
	}, nil
}

// ---- await_subagents ----

type awaitSubagentsArgs struct {
	SessionIDs        []string `json:"sessionIds"`
	SessionIDsAlt     []string `json:"session_ids"`
	WaitFor           string   `json:"waitFor"`
	WaitForAlt        string   `json:"wait_for"`
	TimeoutSeconds    float64  `json:"timeoutSeconds"`
	TimeoutSecondsAlt float64  `json:"timeout_seconds"`
	MaxWaitSeconds    float64  `json:"max_wait_seconds"`
}

type AwaitSubagentsTool struct {
	Host      SubagentHost
	SessionID string
}

func (*AwaitSubagentsTool) Name() string { return "await_subagents" }

func (*AwaitSubagentsTool) Description() string {
	return `Wait for one or more direct-child subagents to reach a terminal state (done, error, or cancelled), or until timeoutSeconds elapses (default and max 270s). Omit sessionIds to wait across all active subagents of this session. Use waitFor='any' to wake as soon as the first target settles, or waitFor='all' (default) to wait for all targets.`
}

func (*AwaitSubagentsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "sessionIds": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional list of direct-child subagent sessionIds to await. Omit to wait on all direct children."
    },
    "waitFor": {
      "type": "string",
      "enum": ["all", "any"],
      "description": "Wait condition: 'all' (default) waits until every target finishes; 'any' wakes as soon as any target finishes."
    },
    "timeoutSeconds": {
      "type": "number",
      "minimum": 1,
      "maximum": 270,
      "description": "Maximum seconds to wait (1–270, default 270)."
    }
  }
}`)
}

func (t *AwaitSubagentsTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return core.ToolResult{}, fmt.Errorf("subagent support is unavailable in this session")
	}
	var a awaitSubagentsArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	ids := a.SessionIDs
	if len(ids) == 0 {
		ids = a.SessionIDsAlt
	}
	waitFor := strings.ToLower(strings.TrimSpace(a.WaitFor))
	if waitFor == "" {
		waitFor = strings.ToLower(strings.TrimSpace(a.WaitForAlt))
	}
	if waitFor == "" {
		waitFor = "all"
	}
	if waitFor != "all" && waitFor != "any" {
		return core.ToolResult{}, fmt.Errorf("waitFor must be 'all' or 'any'")
	}
	secs := a.TimeoutSeconds
	if secs <= 0 {
		secs = a.TimeoutSecondsAlt
	}
	if secs <= 0 {
		secs = a.MaxWaitSeconds
	}
	if secs <= 0 || secs != secs {
		secs = DefaultSubagentAwaitSeconds
	}
	if secs < 1 {
		secs = 1
	}
	if secs > MaxSubagentAwaitSeconds {
		secs = MaxSubagentAwaitSeconds
	}

	heartbeat := func() {
		if progress != nil {
			progress("")
		}
	}
	res, err := t.Host.AwaitSubagents(ctx, t.SessionID, ids, waitFor, time.Duration(secs*float64(time.Second)), heartbeat)
	if err != nil {
		return core.ToolResult{}, err
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: formatSubagentSnapshotsText(res.Condition, res.WaitedSec, res.Subagents)}},
		Attrs: []core.Attr{
			{Key: "condition", Value: res.Condition},
			{Key: "waited", Value: humanizeSeconds(res.WaitedSec)},
			{Key: "count", Value: fmt.Sprintf("%d", len(res.Subagents))},
		},
		Details: map[string]any{
			"condition": res.Condition,
			"waitedSec": res.WaitedSec,
			"subagents": res.Subagents,
		},
	}, nil
}

// ---- manage_subagents ----

type manageSubagentsArgs struct {
	Action        string   `json:"action"`
	SessionIDs    []string `json:"sessionIds"`
	SessionIDsAlt []string `json:"session_ids"`
	SessionID     string   `json:"sessionId"`
	SessionIDAlt  string   `json:"session_id"`
	Offset        int      `json:"offset"`
	Limit         int      `json:"limit"`
}

type ManageSubagentsTool struct {
	Host      SubagentHost
	SessionID string
}

func (*ManageSubagentsTool) Name() string { return "manage_subagents" }

func (*ManageSubagentsTool) Description() string {
	return `Inspect, read transcripts of, cancel, or kill direct-child subagents of this session.
Actions:
- "list": list all direct-child subagents and their current status and full untruncated summary.
- "status": inspect detailed status and full untruncated summary for specific sessionIds.
- "transcript": read the complete, untruncated conversation transcript (prompts, tool calls, tool results, and assistant messages) of one or more direct-child sessionIds. Optional offset/limit slice messages when needed.
- "cancel": cancel running turn(s) for sessionIds while keeping their session and workspace.
- "kill": cancel turn(s), reap background processes, and remove isolated git worktree/clone workspace(s) for sessionIds.
- "kill_all": kill all direct-child subagents and clean up their isolated workspaces.`
}

func (*ManageSubagentsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["list", "status", "transcript", "cancel", "kill", "kill_all"],
      "description": "Management action to perform. Required."
    },
    "sessionIds": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Target direct-child subagent sessionIds (required for status, transcript, cancel, and kill)."
    },
    "offset": {
      "type": "integer",
      "minimum": 0,
      "description": "Optional 0-based message offset for action='transcript'."
    },
    "limit": {
      "type": "integer",
      "minimum": 1,
      "description": "Optional maximum number of messages to return for action='transcript' (omit for the complete transcript)."
    }
  },
  "required": ["action"]
}`)
}

func (t *ManageSubagentsTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return core.ToolResult{}, fmt.Errorf("subagent support is unavailable in this session")
	}
	var a manageSubagentsArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(a.Action))
	switch action {
	case "list", "status", "transcript", "cancel", "kill", "kill_all":
	default:
		return core.ToolResult{}, fmt.Errorf("invalid action %q (expected list, status, transcript, cancel, kill, or kill_all)", a.Action)
	}
	ids := append([]string(nil), a.SessionIDs...)
	if len(ids) == 0 {
		ids = append(ids, a.SessionIDsAlt...)
	}
	if s := strings.TrimSpace(a.SessionID); s != "" {
		ids = append(ids, s)
	}
	if s := strings.TrimSpace(a.SessionIDAlt); s != "" {
		ids = append(ids, s)
	}
	if (action == "status" || action == "transcript" || action == "cancel" || action == "kill") && len(ids) == 0 {
		return core.ToolResult{}, fmt.Errorf("sessionIds is required for action %q", action)
	}
	if action == "transcript" {
		snaps, transcript, err := t.Host.ReadSubagentTranscript(ctx, t.SessionID, ids, a.Offset, a.Limit)
		if err != nil {
			return core.ToolResult{}, err
		}
		return core.ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: strings.TrimSpace(transcript)}},
			Attrs: []core.Attr{
				{Key: "action", Value: action},
				{Key: "count", Value: fmt.Sprintf("%d", len(snaps))},
			},
			Details: map[string]any{
				"action":    action,
				"subagents": snaps,
			},
		}, nil
	}
	snaps, note, err := t.Host.ManageSubagents(ctx, t.SessionID, action, ids)
	if err != nil {
		return core.ToolResult{}, err
	}
	text := formatSubagentSnapshotsText(action, 0, snaps)
	if note != "" {
		text = note + "\n" + text
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: strings.TrimSpace(text)}},
		Attrs: []core.Attr{
			{Key: "action", Value: action},
			{Key: "count", Value: fmt.Sprintf("%d", len(snaps))},
		},
		Details: map[string]any{
			"action":    action,
			"note":      note,
			"subagents": snaps,
		},
	}, nil
}

func formatSubagentSnapshotsText(header string, waitedSec float64, snaps []SubagentStatusSnapshot) string {
	var b strings.Builder
	if waitedSec > 0 {
		fmt.Fprintf(&b, "Subagent status (%s after %s):\n", header, humanizeSeconds(waitedSec))
	} else {
		fmt.Fprintf(&b, "Subagent status (%s):\n", header)
	}
	if len(snaps) == 0 {
		b.WriteString("(none)\n")
		return b.String()
	}
	for _, s := range snaps {
		fmt.Fprintf(&b, "- [%s] %s (agent=%s, status=%s, workspace=%s", s.SessionID, s.Role, s.Agent, s.Status, s.WorkspaceMode)
		if s.WorkspacePath != "" && s.WorkspaceMode != "inherit" {
			fmt.Fprintf(&b, " @ %s", s.WorkspacePath)
		}
		if s.HasPendingApproval {
			b.WriteString(", awaiting_approval=true")
		}
		if s.CurrentTool != "" && (s.Status == "running" || s.Status == "waiting") {
			fmt.Fprintf(&b, ", tool=%s", s.CurrentTool)
		}
		b.WriteString(")\n")
		if s.Error != "" {
			fmt.Fprintf(&b, "  error: %s\n", s.Error)
		}
		if s.Summary != "" {
			fmt.Fprintf(&b, "  summary: %s\n", s.Summary)
		}
	}
	return b.String()
}
