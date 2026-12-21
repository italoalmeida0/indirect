package main

import (
	"encoding/json"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// HarnessSettings stores user-tunable agent behavior and runtime flags.
// v2: Skills/MCP removed (never used, no legacy). Unknown JSON keys from v1
// config files are ignored on load, so old config.json files keep parsing.
type HarnessSettings struct {
	Model                string                 `json:"model,omitempty"`
	Reasoning            string                 `json:"reasoning,omitempty"`    // "off" | "low" | "medium" | "high"
	AutoCompactThreshold int                    `json:"auto_compact_threshold"` // 0=off, 80, 85, 90, 95
	NoAutoTitle          bool                   `json:"no_auto_title,omitempty"`
	JailByDefault        bool                   `json:"jail_by_default"`
	DefaultAccess                string                 `json:"default_access,omitempty"`                   // "" | "auto" | "ask" | "full"
	SensitiveDaemonReadPolicy    string                 `json:"sensitive_daemon_read_policy,omitempty"`     // "ask" | "allow" | "deny" (default "ask")
	ShellPipeToInterpreterPolicy string                 `json:"shell_pipe_to_interpreter_policy,omitempty"` // "ask" | "allow" | "deny" (default "ask")
	PermissionRules              []tools.PermissionRule `json:"permission_rules,omitempty"`                 // persistent allow/deny rules
	ToolRender           string                 `json:"tool_render,omitempty"`      // "box" | "flat"
	MidTurnSend          string                 `json:"mid_turn_send,omitempty"`    // "queue" | "steer" | "interrupt"
	CompactInput         bool                   `json:"compact_input"`
	CompactMode          bool                   `json:"compact_mode"`
	RecursiveFileSuggest bool                   `json:"recursive_file_suggest"`
	RespectGitignore     bool                   `json:"respect_gitignore"`
	Insecure             bool                   `json:"insecure"`
	HTTPProxy            string                 `json:"http_proxy,omitempty"`
}

// PluginState persists user enablement and installation metadata for one
// plugin directory in config.json.
type PluginState struct {
	Enabled        *bool  `json:"enabled,omitempty"`
	Source         string `json:"source,omitempty"`          // "local" | "git" | "archive" | "builtin"
	SourceRef      string `json:"source_ref,omitempty"`      // original path/url
	Mode           string `json:"mode,omitempty"`            // "copy" | "link"
	InstalledAt    int64  `json:"installed_at,omitempty"`    // unix ms
	UpdatedAt      int64  `json:"updated_at,omitempty"`      // unix ms
	ApprovedDigest string `json:"approved_digest,omitempty"` // sha256 digest
}

// WorkspaceTrustEntry records an explicit user trust decision for a canonical
// workspace directory along with pinned SHA-256 digests of its .indirect/
// executable artifacts.
type WorkspaceTrustEntry struct {
	CanonicalPath   string            `json:"canonical_path"`
	TrustedAt       int64             `json:"trusted_at"`
	ApprovedDigests map[string]string `json:"approved_digests,omitempty"`
}

// MCPServerPolicyOverride persists user per-server enablement and tool-policy
// overrides (especially for plugin-bundled or built-in MCP servers whose
// mcp_config.json is read-only).
type MCPServerPolicyOverride struct {
	Disabled      *bool                            `json:"disabled,omitempty"`
	EnabledTools  *[]string                        `json:"enabled_tools,omitempty"`
	DisabledTools *[]string                        `json:"disabled_tools,omitempty"`
	Tools         map[string]plugins.MCPToolConfig `json:"tools,omitempty"`
}

// DaemonConfig holds credentials, gateway connection details, settings,
// plugin enablement state, and trusted workspace pins.
type DaemonConfig struct {
	AutoUpdate         *bool                              `json:"auto_update,omitempty"`
	LastSelection      *ModelSelection                    `json:"last_selection,omitempty"`
	GatewayURL         string                             `json:"gateway_url"`
	DaemonToken        string                             `json:"daemon_token"`
	APIKey             string                             `json:"api_key"`
	HostID             string                             `json:"host_id"`
	Name               string                             `json:"name"`
	Settings           HarnessSettings                    `json:"settings"`
	Plugins            map[string]PluginState             `json:"plugins,omitempty"`
	WorkspacePlugins   map[string]map[string]PluginState  `json:"workspace_plugins,omitempty"`
	TrustedWorkspaces  map[string]WorkspaceTrustEntry     `json:"trusted_workspaces,omitempty"`
	MCPServerOverrides map[string]MCPServerPolicyOverride `json:"mcp_server_overrides,omitempty"`
	DisabledSkills     map[string]bool                    `json:"disabled_skills,omitempty"`
}

// AttachmentRef is a file the user attached to a session. The bytes live on
// the host (the daemon's disk) so transcripts stay replayable locally.
type AttachmentRef struct {
	ID        string `json:"id"`
	UploadKey string `json:"uploadKey,omitempty"`
	Name      string `json:"name"`
	Mime      string `json:"mime"`
	Size      int64  `json:"size"`
	Path      string `json:"path"`
	TextPath  string `json:"textPath,omitempty"`
	TextChars int    `json:"textChars,omitempty"`
}

// ProjectEntry groups sessions by host folder. Stored in projects.json next
// to the sessions dir — the daemon is the source of truth, the web client
// only mirrors it as a cache. The default (home) project is protected: it
// can never be deleted and the frontend hides its delete button.
type ProjectEntry struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	CreatedAt int64  `json:"created_at"`
	Protected bool   `json:"protected,omitempty"`
	Collapsed bool   `json:"collapsed,omitempty"`
}

// TurnActivity tracks the currently running (or last) turn.
type TurnActivity struct {
	StartedAt int64  `json:"startedAt"`
	EndedAt   int64  `json:"endedAt,omitempty"`
	Status    string `json:"status"`
}

// SessionContext is a usage snapshot for the context window display.
type SessionContext struct {
	UsedTokens   int    `json:"usedTokens"`
	WindowTokens int    `json:"windowTokens"`
	Model        string `json:"model"`
	Estimated    bool   `json:"estimated"`
}

// ModelSelection remembers the last model + options choice.
type ModelSelection struct {
	Model string `json:"model"`
	SessionOptions
}

// SkillChoice is one active skill on the create/configure wire: the
// frontend sends ONLY the active skills, sorted by priority (first =
// primary; the daemon numbers priority 1..n by position). Usable is
// present only when it differs from the skill file's original — a
// missing/empty usable inherits the file default. A bare string (the
// pre-usable wire shape) is also accepted as a name-only entry.
type SkillChoice struct {
	Name   string `json:"name"`
	Usable string `json:"usable,omitempty"`
}

// UnmarshalJSON accepts both the object shape and the legacy bare-name
// string shape.
func (c *SkillChoice) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		c.Name, c.Usable = name, ""
		return nil
	}
	type plain SkillChoice
	return json.Unmarshal(data, (*plain)(c))
}

// SessionOptions are per-session agent behavior flags. Mode is the base
// session mode ("agentic" | "talk") as derived and sent by the frontend;
// invalid values canonicalize to "talk" at ingestion. Skills is a create/
// configure INPUT only — the persisted options always carry it empty
// (the live selection is SessionRecord.Skills).
type SessionOptions struct {
	Effort string        `json:"effort"`
	Mode   string        `json:"mode"`
	Skills []SkillChoice `json:"skills"`
	Access string        `json:"access"`
}

// QueuedMessage is one user message waiting for the running turn to finish
// (or staged for next-step steering / immediate interruption).
type QueuedMessage struct {
	ID            string          `json:"id"`
	Text          string          `json:"text"`
	AttachmentIDs []string        `json:"attachmentIds,omitempty"`
	Model         string          `json:"model,omitempty"`
	YOLO          bool            `json:"yolo,omitempty"`
	Options       *SessionOptions `json:"options,omitempty"`
	CreatedAt     int64           `json:"createdAt"`
	Delivery      string          `json:"delivery,omitempty"` // "queue" | "steer" | "interrupt"
	Seq           int64           `json:"seq,omitempty"`
}

// SessionRecord is the on-disk format for each local session.
// Byte-compatible with v1 (same JSON keys) so existing data dirs open
// in v2 with zero migration.
type SessionRecord struct {
	Turn        *TurnActivity      `json:"turn,omitempty"`
	Todos       []tools.TodoItem   `json:"todos,omitempty"`
	TodosOpen   *bool              `json:"todosOpen,omitempty"`
	Options     SessionOptions     `json:"options"`
	ID          string             `json:"id"`
	CWD         string             `json:"cwd"`
	Title       string             `json:"title"`
	TitleSource string             `json:"titleSource,omitempty"`
	Usage       provider.Usage     `json:"usage"`
	Context     *SessionContext    `json:"context,omitempty"`
	Model       string             `json:"model"`
	Status      string             `json:"status"` // "idle" | "running"
	Pinned      bool               `json:"pinned,omitempty"`
	Jailed      bool               `json:"jailed,omitempty"`
	CreatedAt   int64              `json:"createdAt"`
	UpdatedAt   int64              `json:"updatedAt"`
	Messages    []provider.Message `json:"messages"`
	Attachments []AttachmentRef    `json:"attachments,omitempty"`
	// Widgets holds the generative-ui widget sources keyed by their fence
	// `widget_id:`. Stored in the session record (like Todos), replaced
	// wholesale by each widget_set/widget_edit.
	Widgets []tools.WidgetFile `json:"widgets,omitempty"`
	// Skills holds the session's skill selection keyed by skill name:
	// priority order, active flag and the usable override (locked per the
	// usability table). Resolved into the effective tool policy and the
	// ephemeral <skill> prefix at request time; never part of the
	// persisted message history.
	Skills        map[string]skills.SessionSkill `json:"skills,omitempty"`
	SessionGrants []tools.PermissionRule         `json:"sessionGrants,omitempty"`
	LastDate      string                         `json:"lastDate,omitempty"`
	LastMode      string                         `json:"lastMode,omitempty"`
	LastModel     string                         `json:"lastModel,omitempty"`
	// Compaction is the incremental chain head (previous summary +
	// file ops + cut anchor + count). Persisted on every compaction so the
	// next summarization — even after a daemon restart — builds an update
	// prompt instead of re-summarizing from scratch.
	Compaction *core.CompactionState `json:"compaction,omitempty"`
	// TurnSeq counts started turns (monotonic per session). It indexes the
	// per-turn file-change balloons below.
	TurnSeq int `json:"turnSeq,omitempty"`
	// FileBalloons holds one persistent file-changes balloon per finished
	// turn that touched files (snapshot-based, no git).
	FileBalloons []filetrack.TurnChanges `json:"fileBalloons,omitempty"`
	// Queue holds user messages waiting for the running turn to finish.
	// Drained FIFO: when a turn completes normally, the head is promoted
	// to a new turn. A cancelled turn never drains the queue.
	Queue []QueuedMessage `json:"queue,omitempty"`
	// ApprovalDeadlineUnix bounds a pending human approval/question
	// (15 min per request). Persisted so a respawn recomputes the remainder
	// instead of resetting the timer — a restart never bypasses the timeout.
	ApprovalDeadlineUnix int64 `json:"approvalDeadlineUnix,omitempty"`
	// BgTasks holds the session-global background tasks (bash/run_code that
	// outlived the 10s foreground window). Logs live HERE, not in files:
	// Content keeps the tail (RAM 100KB live, 50KB persisted at terminal),
	// Total/Dropped counters let bg_check report stable line ranges even
	// after the head was discarded. Never GCed — a bg task is part of the
	// session transcript forever, like a tool call.
	BgTasks []BgTask `json:"bgTasks,omitempty"`
	// AttentionSeq / SeenSeq / AttentionKind form the cross-device unread
	// watermark (unread iff AttentionSeq > SeenSeq).
	AttentionSeq  int64  `json:"attentionSeq,omitempty"`
	SeenSeq       int64  `json:"seenSeq,omitempty"`
	AttentionKind string `json:"attentionKind,omitempty"`

	// Additive multi-agent / subagent / swarm / harness-assistant / app-builder metadata (empty = regular "main" session).
	SessionKind     string `json:"sessionKind,omitempty"`     // "" | "main" | "subagent" | "swarm_worker" | "harness_assistant" | "app_builder"
	AppID           string `json:"appId,omitempty"`           // owning Personal App ID when SessionKind == "app_builder"
	ParentSessionID string `json:"parentSessionId,omitempty"` // direct parent session ID
	RootSessionID   string `json:"rootSessionId,omitempty"`   // root user session ID
	SwarmID         string `json:"swarmId,omitempty"`         // owning swarm ID (Phase 2)
	AgentName       string `json:"agentName,omitempty"`       // human-readable role / worker roster name
	AgentRole       string `json:"agentRole,omitempty"`       // "general" | "explore" | "self" | custom
	AgentProfile    string `json:"agentProfile,omitempty"`    // resolved skill profile name
	WorkspaceMode   string `json:"workspaceMode,omitempty"`   // "inherit" | "share" | "branch"
	SourceCWD       string `json:"sourceCwd,omitempty"`       // original parent repo/workspace path
	BaseRevision    string `json:"baseRevision,omitempty"`    // git HEAD commit SHA at isolation time
	AddedBy         string `json:"addedBy,omitempty"`         // parent/coordinator actor that spawned it
	Depth           int    `json:"depth,omitempty"`           // 0 = main, 1..2 = nested subagent
	ForceReadOnly   bool   `json:"forceReadOnly,omitempty"`   // immutable read-only ceiling from parent/profile
	SubagentKilled  bool   `json:"subagentKilled,omitempty"`  // persisted killed lock for subagent sessions

	// Goal holds durable Goal Mode state for this root session (nil when inactive/cleared).
	Goal *core.GoalState `json:"goal,omitempty"`

	// Hot Resident Window tracking (transient in-memory state, never serialized).
	// When HotBaseMsgIdx > 0, Messages holds global messages [HotBaseMsgIdx .. TotalMsgs)
	// and FileBalloons holds turns >= HotBaseTurn.
	HotBaseTurn   int `json:"-"`
	HotBaseMsgIdx int `json:"-"`
	TotalTurns    int `json:"-"`
	TotalMsgs     int `json:"-"`
}

func (r *SessionRecord) globalMsgCount() int {
	if r == nil {
		return 0
	}
	return r.HotBaseMsgIdx + len(r.Messages)
}

// BgTask is one session-global background task. Content is the retained
// tail of the command output (live: last 100KB in RAM; persisted: last
// 50KB at terminal). TotalLines counts every line ever received;
// DroppedLines counts head lines discarded by the cap, so readers can
// report stable ranges ("lines X–Y of N, Z dropped above").
type BgTask struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"` // "bash" | "run_code" | "mcp"
	Label        string `json:"label"`
	Command      string `json:"command,omitempty"`
	Status       string `json:"status"` // "running" | "done" | "error" | "cancelled"
	StartedAt    int64  `json:"startedAt"`
	EndedAt      int64  `json:"endedAt,omitempty"`
	ExitCode     int    `json:"exitCode,omitempty"`
	Content      string `json:"content,omitempty"`
	TotalBytes   int64  `json:"totalBytes,omitempty"`
	TotalLines   int64  `json:"totalLines,omitempty"`
	DroppedBytes int64  `json:"droppedBytes,omitempty"`
	DroppedLines int64  `json:"droppedLines,omitempty"`
	// Seq is a per-task monotonic chunk counter: snapshots and live chunks
	// share one ordering so the client joins tail + live by sequence (no
	// line arithmetic between the two streams).
	Seq int64 `json:"seq,omitempty"`
}

// SessionSummary is returned to the web client for listing.
type SessionSummary struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd"`
	Title     string `json:"title"`
	Model     string `json:"model"`
	Status    string `json:"status"`
	Pinned    bool   `json:"pinned"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
	// LastTurnStartedAt is the start time of the most recent turn
	// (Turn.StartedAt). The sidebar orders live sessions and project
	// ranks by this stamp instead of UpdatedAt, which moves on every
	// event.
	LastTurnStartedAt int64 `json:"lastTurnStartedAt,omitempty"`
	// LastTurnEndedAt is the end time of the most recent finished turn
	// (Turn.EndedAt). Finished sessions order by this stamp (end of the
	// last turn), never by its start.
	LastTurnEndedAt int64           `json:"lastTurnEndedAt,omitempty"`
	TodosOpen       *bool           `json:"todosOpen,omitempty"`
	Options         *SessionOptions `json:"options,omitempty"`
	// Skills is the session's skill selection (the same complete map the
	// full session payload carries). The mirror pull is the web client's
	// list source, so omitting it would make every mirror refresh wipe the
	// selection back to the default primary skill.
	Skills map[string]skills.SessionSkill `json:"skills,omitempty"`
	// ApprovalMode is the resolved display mode ("ask" | "yolo") derived
	// from the primary skill. The mirror carries it so selecting a session
	// or refreshing the list never resets the permissions UI.
	ApprovalMode  string                 `json:"approvalMode,omitempty"`
	SessionGrants []tools.PermissionRule `json:"sessionGrants,omitempty"`
	AttentionSeq  int64  `json:"attentionSeq,omitempty"`
	SeenSeq       int64  `json:"seenSeq,omitempty"`
	AttentionKind string `json:"attentionKind,omitempty"`

	// Parent rollup and optional session-kind fields for multi-agent / app-builder sessions.
	Kind            string          `json:"kind,omitempty"`
	AppID           string          `json:"appId,omitempty"`
	ParentSessionID string          `json:"parentSessionId,omitempty"`
	SubagentCount   *SubagentRollup `json:"subagentCount,omitempty"`
	SwarmSummary    *SwarmRollup    `json:"swarmSummary,omitempty"`
	Goal            *GoalSummary    `json:"goal,omitempty"`
}

// GoalSummary is the compact Goal Mode projection carried on SessionSummary.
type GoalSummary struct {
	ID              string `json:"id"`
	Revision        int64  `json:"revision"`
	Phase           string `json:"phase"`
	PausedByHuman   bool   `json:"pausedByHuman,omitempty"`
	Objective       string `json:"objective,omitempty"`
	DeadlineAt      int64  `json:"deadlineAt,omitempty"`
	TotalDurationMs int64  `json:"totalDurationMs,omitempty"`
	JudgeRounds     int    `json:"judgeRounds,omitempty"`
	MaxJudgeRounds  int    `json:"maxJudgeRounds,omitempty"`
}

func goalSummaryFromState(g *core.GoalState) *GoalSummary {
	if g == nil {
		return nil
	}
	return &GoalSummary{
		ID:              g.ID,
		Revision:        g.Revision,
		Phase:           g.Phase,
		PausedByHuman:   g.PausedByHuman,
		Objective:       g.Objective,
		DeadlineAt:      g.DeadlineAt,
		TotalDurationMs: g.TotalDurationMs,
		JudgeRounds:     g.JudgeRounds,
		MaxJudgeRounds:  g.EffectiveMaxJudgeRounds(),
	}
}

const (
	SessionKindMain        = "main"
	SessionKindSubagent    = "subagent"
	SessionKindSwarmWorker = "swarm_worker"
	SessionKindAppBuilder  = "app_builder"
)

func isChildSessionKind(kind string) bool {
	return kind == SessionKindSubagent || kind == SessionKindSwarmWorker
}

func isChildSession(rec *SessionRecord) bool {
	return rec != nil && isChildSessionKind(rec.SessionKind)
}

func isHarnessAssistantSession(kind string) bool {
	return kind == SessionKindHarnessAssist
}

func isHarnessAssistantRecord(rec *SessionRecord) bool {
	return rec != nil && isHarnessAssistantSession(rec.SessionKind)
}

func isAppBuilderSession(kind string) bool {
	return kind == SessionKindAppBuilder
}

func isAppBuilderRecord(rec *SessionRecord) bool {
	return rec != nil && isAppBuilderSession(rec.SessionKind)
}

// SubagentRollup summarizes active/total/attention-needed subagents on a parent session.
type SubagentRollup struct {
	Running  int `json:"running"`
	Total    int `json:"total"`
	NeedsYou int `json:"needsYou"`
}

// SwarmRollup summarizes swarm state on a parent session (populated in Phase 2).
type SwarmRollup struct {
	Active   bool `json:"active"`
	Working  int  `json:"working"`
	Total    int  `json:"total"`
	NeedsYou int  `json:"needsYou"`
	Stalled  bool `json:"stalled,omitempty"`
}

// SubagentStep is one compact recent tool step shown on a SubagentInfo card.
type SubagentStep struct {
	Tool    string `json:"tool"`
	Summary string `json:"summary"`
	Status  string `json:"status"` // "running" | "done" | "error"
}

// SubagentInfo is the shared wire contract for child subagent cards, events, and hydration.
type SubagentInfo struct {
	SessionID          string         `json:"sessionId"`
	ParentSessionID    string         `json:"parentSessionId"`
	RootSessionID      string         `json:"rootSessionId"`
	Role               string         `json:"role"`
	Agent              string         `json:"agent"`
	Model              string         `json:"model"`
	WorkspaceMode      string         `json:"workspaceMode"`
	WorkspacePath      string         `json:"workspacePath"`
	Status             string         `json:"status"` // "running" | "waiting" | "done" | "error" | "cancelled"
	CurrentTool        string         `json:"currentTool"`
	RecentSteps        []SubagentStep `json:"recentSteps"`
	StartedAt          int64          `json:"startedAt"`
	UpdatedAt          int64          `json:"updatedAt"`
	FinishedAt         int64          `json:"finishedAt"`
	Summary            string         `json:"summary"`
	Error              string         `json:"error"`
	Depth              int            `json:"depth"`
	HasPendingApproval bool           `json:"hasPendingApproval"`
	Killed             bool           `json:"killed,omitempty"`
}
