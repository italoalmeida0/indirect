package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// SwarmToolRequest carries normalized arguments for the `swarm` tool.
type SwarmToolRequest struct {
	Action    string   `json:"action"`
	Title     string   `json:"title,omitempty"`
	Name      string   `json:"name,omitempty"`
	Brief     string   `json:"brief,omitempty"`
	Model     string   `json:"model,omitempty"`
	Workspace string   `json:"workspace,omitempty"`
	Fork      string   `json:"fork,omitempty"`
	Channels  []string `json:"channels,omitempty"`
	N         int      `json:"n,omitempty"`
	Tasks     []string `json:"tasks,omitempty"`
	All       bool     `json:"all,omitempty"`
	Op        string   `json:"op,omitempty"`
	Channel   string   `json:"channel,omitempty"`
	Topic     string   `json:"topic,omitempty"`
	Offset    int      `json:"offset,omitempty"`
	Limit     int      `json:"limit,omitempty"`
}

// SwarmPostRequest carries arguments for `post_message`.
type SwarmPostRequest struct {
	Text      string `json:"text"`
	Channel   string `json:"channel,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// SwarmReadRequest carries arguments for `read_board`.
type SwarmReadRequest struct {
	Since   int    `json:"since,omitempty"`
	HasSince bool  `json:"-"`
	Limit   int    `json:"limit,omitempty"`
	Seqs    []int  `json:"seqs,omitempty"`
	Status  bool   `json:"status,omitempty"`
	Channel string `json:"channel,omitempty"`
}

// SwarmWaitRequest carries arguments for `swarm_wait`.
type SwarmWaitRequest struct {
	Since        int  `json:"since"`
	MentionsOnly bool `json:"mentions_only"`
}

// SwarmToolOutput is the generic structured return from SwarmHost actions.
type SwarmToolOutput struct {
	Text    string
	Details map[string]any
	EndTurn bool
}

// SwarmHost bridges the 5 native swarm tools to the daemon's swarmSupervisor.
type SwarmHost interface {
	SwarmAction(ctx context.Context, callerSessionID string, leaseEpoch int64, req SwarmToolRequest) (SwarmToolOutput, error)
	PostBoardMessage(ctx context.Context, callerSessionID string, leaseEpoch int64, req SwarmPostRequest) (SwarmToolOutput, error)
	ReadBoard(ctx context.Context, callerSessionID string, req SwarmReadRequest) (SwarmToolOutput, error)
	SwarmWait(ctx context.Context, callerSessionID string, leaseEpoch int64, req SwarmWaitRequest) (SwarmToolOutput, error)
	UpdateSwarmPlan(ctx context.Context, callerSessionID string, rawPlan json.RawMessage) (SwarmToolOutput, error)
}

// ---- swarm ----

type SwarmTool struct {
	Host       SwarmHost
	SessionID  string
	LeaseEpoch int64
}

func (*SwarmTool) Name() string { return "swarm" }

func (*SwarmTool) Description() string {
	return `Manage the swarm of persistent agents collaborating over the shared message board.
Actions:
- "title": set the swarm title (coordinator only).
- "add": spawn a worker under a lowercase roster name (<= 24 chars, unique forever, not all/coordinator/coordinator-*). Supports workspace ("inherit" | "share" | "branch"), optional fork ("coordinator" or member name), channels, model, and sharding via n or tasks. Workers may also add helpers (recorded via added_by).
- "status": inspect swarm title, board head, tail window, and every member's state, model, workspace, and read/post cursors.
- "models": list available gateway models (pass all:true for the complete catalog) and current quota status.
- "model": hot-swap a waiting worker's model (or your own when name is omitted or matches yourself) while preserving full transcript, compaction, and workspace.
- "kill": permanently end a worker (or sharded group by prefix) and remove its isolated share/branch workspace. Integrate work first. Does not kill helpers created by that worker.
- "channel": manage board channels (op: "create" | "list" | "subscribe" | "unsubscribe" | "archive").
- "transcript": read the complete, untruncated conversation transcript of a swarm worker by roster name (optional offset/limit).`
}

func (*SwarmTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["title", "add", "status", "models", "model", "kill", "channel", "transcript"],
      "description": "Swarm management action to perform."
    },
    "title": {
      "type": "string",
      "description": "Short human-readable title for the swarm (action='title')."
    },
    "name": {
      "type": "string",
      "description": "Lowercase roster name of the worker (<= 24 chars, a-z, 0-9, -, _). Used for add, model, kill, transcript, and channel subscribe/unsubscribe."
    },
    "brief": {
      "type": "string",
      "description": "Public assignment posted to the board for action='add': owned files, constraints, acceptance criteria, and next @mention."
    },
    "model": {
      "type": "string",
      "description": "Optional model ID for action='add' or action='model'. Omit on add to inherit your own model."
    },
    "workspace": {
      "type": "string",
      "enum": ["inherit", "share", "branch"],
      "description": "Workspace isolation mode for action='add': inherit (default, shared directory), share (isolated detached git worktree), or branch (isolated local git clone)."
    },
    "fork": {
      "type": "string",
      "description": "Optional member name (or 'coordinator') whose conversation history the new worker forks from instead of starting fresh."
    },
    "channels": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional channel subscriptions for action='add'; the first channel becomes the brief and default post channel."
    },
    "n": {
      "type": "integer",
      "description": "Optional number of homogeneous copies (<name>-1..<name>-<n>) for action='add'."
    },
    "tasks": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional per-worker slice targets (<name>-1..<name>-<len(tasks)>), each combined with brief."
    },
    "all": {
      "type": "boolean",
      "description": "For action='models': list every enabled model rather than only suggested defaults."
    },
    "op": {
      "type": "string",
      "enum": ["create", "list", "subscribe", "unsubscribe", "archive"],
      "description": "Channel sub-operation for action='channel'."
    },
    "channel": {
      "type": "string",
      "description": "Channel name (^[a-z][a-z0-9-]{0,23}$, excluding main/all/here) for action='channel'."
    },
    "topic": {
      "type": "string",
      "description": "Optional short topic when creating a channel."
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

func (t *SwarmTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return swarmToolError("swarm supervisor is not available in this session"), nil
	}
	var req SwarmToolRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return swarmToolError("invalid swarm arguments: " + err.Error()), nil
	}
	req.Action = strings.ToLower(strings.TrimSpace(req.Action))
	if req.Action == "" {
		return swarmToolError("action is required (title, add, status, models, model, kill, channel, or transcript)"), nil
	}
	out, err := t.Host.SwarmAction(ctx, t.SessionID, t.LeaseEpoch, req)
	if err != nil {
		return swarmToolError(err.Error()), nil
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: out.Text}},
		Details: out.Details,
		EndTurn: out.EndTurn,
	}, nil
}

// ---- post_message ----

type PostMessageTool struct {
	Host       SwarmHost
	SessionID  string
	LeaseEpoch int64
}

func (*PostMessageTool) Name() string { return "post_message" }

func (*PostMessageTool) Description() string {
	return "Post a message to the shared swarm message board. Messages are tagged with your authenticated member name and assigned a monotonic #seq. Use @name to wake a specific peer (or group prefix), @all for swarm-wide decisions, or @#channel for channel subscribers."
}

func (*PostMessageTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "text": {
      "type": "string",
      "description": "The message text to post. Start final handoff posts with [done] after the @mention (e.g. '@coordinator [done] ...')."
    },
    "channel": {
      "type": "string",
      "description": "Optional channel name to post into (defaults to your primary channel or 'main')."
    },
    "request_id": {
      "type": "string",
      "description": "Optional idempotency key to prevent duplicate posts on retry."
    }
  },
  "required": ["text"]
}`)
}

func (t *PostMessageTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return swarmToolError("swarm supervisor is not available in this session"), nil
	}
	var req SwarmPostRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return swarmToolError("invalid post_message arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(req.Text) == "" {
		return swarmToolError("text is required"), nil
	}
	out, err := t.Host.PostBoardMessage(ctx, t.SessionID, t.LeaseEpoch, req)
	if err != nil {
		return swarmToolError(err.Error()), nil
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: out.Text}},
		Details: out.Details,
	}, nil
}

// ---- read_board ----

type ReadBoardTool struct {
	Host      SwarmHost
	SessionID string
}

func (*ReadBoardTool) Name() string { return "read_board" }

func (*ReadBoardTool) Description() string {
	return "Read messages from the shared swarm message board, oldest first. Pass since=<last_read_seq> to fetch only newer messages, seqs=[...] to inspect specific messages without moving your read cursor, channel='...' (or '*') to filter channels, or status=true for a compact live roster table."
}

func (*ReadBoardTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "since": {
      "type": "integer",
      "description": "Return messages with seq > since (oldest first). Omit to get the most recent messages."
    },
    "limit": {
      "type": "integer",
      "description": "Maximum number of messages to return (default 20, max 200)."
    },
    "seqs": {
      "type": "array",
      "items": { "type": "integer" },
      "description": "Fetch exact messages by sequence number without advancing your read cursor."
    },
    "status": {
      "type": "boolean",
      "description": "When true, return the compact live roster status table instead of messages."
    },
    "channel": {
      "type": "string",
      "description": "Optional channel filter ('main', a channel name, or '*' for all channels)."
    }
  }
}`)
}

func (t *ReadBoardTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return swarmToolError("swarm supervisor is not available in this session"), nil
	}
	var rawMap map[string]json.RawMessage
	_ = json.Unmarshal(raw, &rawMap)
	var req SwarmReadRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return swarmToolError("invalid read_board arguments: " + err.Error()), nil
	}
	if _, ok := rawMap["since"]; ok {
		req.HasSince = true
	}
	out, err := t.Host.ReadBoard(ctx, t.SessionID, req)
	if err != nil {
		return swarmToolError(err.Error()), nil
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: out.Text}},
		Details: out.Details,
	}, nil
}

// ---- swarm_wait ----

type SwarmWaitTool struct {
	Host       SwarmHost
	SessionID  string
	LeaseEpoch int64
}

func (*SwarmWaitTool) Name() string { return "swarm_wait" }

func (*SwarmWaitTool) Description() string {
	return "For swarm workers and monitor only: park and sleep at zero token cost until an eligible new message arrives on the swarm board. Ends your turn immediately (call post_message before or alongside swarm_wait in the same turn). Pass the highest seq you have actually read as since — never the raw head. The coordinator must park via finish_entire_request with a concise user progress update instead of calling swarm_wait."
}

func (*SwarmWaitTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "since": {
      "type": "integer",
      "description": "Wake for eligible messages after this sequence number (pass the highest seq you actually read; 0 waits for the whole board)."
    },
    "mentions_only": {
      "type": "boolean",
      "description": "When true (default), wake only for messages mentioning your name, your group prefix, @all, or a channel you subscribe to via @#channel. Set false to wake on any visible post."
    }
  },
  "required": ["since"]
}`)
}

func (t *SwarmWaitTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return swarmToolError("swarm supervisor is not available in this session"), nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return swarmToolError("invalid swarm_wait arguments: " + err.Error()), nil
	}
	if _, ok := rawMap["since"]; !ok {
		return swarmToolError("since is required (pass the highest seq you actually read, or 0)"), nil
	}
	var args struct {
		Since        int   `json:"since"`
		MentionsOnly *bool `json:"mentions_only"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return swarmToolError("invalid swarm_wait arguments: " + err.Error()), nil
	}
	if args.Since < 0 {
		return swarmToolError("since must be >= 0"), nil
	}
	mentionsOnly := true
	if args.MentionsOnly != nil {
		mentionsOnly = *args.MentionsOnly
	}
	out, err := t.Host.SwarmWait(ctx, t.SessionID, t.LeaseEpoch, SwarmWaitRequest{
		Since:        args.Since,
		MentionsOnly: mentionsOnly,
	})
	if err != nil {
		return swarmToolError(err.Error()), nil
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: out.Text}},
		Details: out.Details,
		EndTurn: out.EndTurn,
	}, nil
}

// ---- swarm_plan ----

type SwarmPlanTool struct {
	Host      SwarmHost
	SessionID string
}

func (*SwarmPlanTool) Name() string { return "swarm_plan" }

func (*SwarmPlanTool) Description() string {
	return "Update the Swarm Overview plan (plan.json) with the high-level goal, per-worker task labels, and grouped workstream threads. Coordinator only. Call right after adding workers and whenever the roster or goal changes — never write transient status or blockers here (those are derived live from the board)."
}

func (*SwarmPlanTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "goal": {
      "type": "object",
      "properties": {
        "title": { "type": "string", "description": "Short goal title (4-8 words)." },
        "line": { "type": "string", "description": "Optional single-line objective summary (<= 12 words)." }
      },
      "required": ["title"]
    },
    "tasks": {
      "type": "object",
      "additionalProperties": { "type": "string" },
      "description": "Map of worker roster name to concise slice description."
    },
    "threads": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "id": { "type": "string", "description": "Stable slug id (e.g. 't-daemon', 't-ui')." },
          "title": { "type": "string", "description": "Short workstream title (1-4 words)." },
          "goal": { "type": "string", "description": "Optional short workstream goal (<= 10 words)." },
          "tasks": {
            "type": "array",
            "items": { "type": "string" },
            "description": "Worker roster names belonging to this workstream."
          }
        },
        "required": ["id", "title", "tasks"]
      },
      "description": "Optional workstream groups organizing workers by outcome."
    }
  },
  "required": ["goal"]
}`)
}

func (t *SwarmPlanTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	if t.Host == nil {
		return swarmToolError("swarm supervisor is not available in this session"), nil
	}
	if len(raw) == 0 || !json.Valid(raw) {
		return swarmToolError("invalid swarm_plan JSON payload"), nil
	}
	out, err := t.Host.UpdateSwarmPlan(ctx, t.SessionID, raw)
	if err != nil {
		return swarmToolError(err.Error()), nil
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: out.Text}},
		Details: out.Details,
	}, nil
}

func swarmToolError(msg string) core.ToolResult {
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("error: %s", msg)}},
		IsError: true,
	}
}
