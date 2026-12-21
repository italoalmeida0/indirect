package main

import (
	"encoding/json"
	"sync/atomic"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// Session actor message protocol.
//
// The session actor owns its SessionRecord outright: no lock, no shared
// access. Everyone else sends one of these messages. The actor processes
// them one at a time from its mailbox; "paused" (waiting for a human) is a
// value in state.name, never a blocked goroutine — the mailbox stays live
// while awaiting approval/question.

// ---- data lane (inbox) ----

// userPromptMsg starts a turn, or queues behind the running one.
type userPromptMsg struct {
	Text            string
	AttachmentIDs   []string
	Model           string
	YOLO            bool
	Options         *SessionOptions // nil = keep current (v1 startPrompt parity)
	MidTurnDelivery string          // "" | "queue" | "steer" | "interrupt"
	SwarmID         string          // optional swarm ID for swarm steer/wake lease fencing
	SwarmLeaseEpoch int64           // optional swarm lease epoch claimed for this turn
	Reply           chan any        // promptResult
}

// queueOpMsg mutates the waiting queue. Served only when it cannot disturb
// a running turn.
//
// "update" contract (attachmentIds + text): AttachmentIDs == nil means
// "attachments UNCHANGED" (partial update); non-nil is a FULL-ITEM update —
// the list replaces the item's attachments ([] clears them) and Text is
// applied along with it ("" clears the item's text). With AttachmentIDs ==
// nil, Text is applied only when non-empty ("" = "no change"). So: a
// text-only edit omits AttachmentIDs; empty Text clears the text.
// A tri-state YOLO for "update" would need the same pointer discipline: a
// defaulted bool must never clobber the stored flag.
type queueOpMsg struct {
	Op            string // "add" | "update" | "remove" | "reorder" | "clear"
	Text          string
	AttachmentIDs []string // nil = no change (update); see contract above
	Model         string
	YOLO          bool
	Options       *SessionOptions
	Delivery      string   // "queue" | "steer" | "interrupt" (for "add")
	ID            string   // remove / update
	IDs           []string // reorder
	Reply         chan any // queueOpResult
}

// approvalResponseMsg answers a pending tool approval. Correlated by id;
// a stale id (turn moved on) is dropped.
type approvalResponseMsg struct {
	ID        string
	Approved  bool
	Always    bool
	Decision  string // "" | "once" | "session" | "always" | "deny"
	RuleScope string // "" | "tool" | "server" (enum only, never arbitrary pattern)
	Feedback  string // optional user denial feedback note
}

// questionResponseMsg answers a pending question. Correlated by id.
type questionResponseMsg struct {
	ID      string
	Answers [][]string
}

// bgAckMsg acknowledges that a background notice was folded into the
// session transcript (V2-003) — the pending delivery may be retired.
// SessionID names the acknowledging session so a stray ack can never retire
// another session's notice.
type bgAckMsg struct {
	JobID     string
	SessionID string
}

// bgDropNoticesMsg terminates pending notice delivery for a deleted
// session (V2-003): deletion is never undone by a late notice.
type bgDropNoticesMsg struct {
	SessionID string
}

// stateTimeoutMsg fires when a 15-min approval/question timer elapses.
// The timer is armed on entering awaiting* and stopped on exit; whoever
// reaches the mailbox first (response or timeout) wins, the loser finds a
// mismatched id and is dropped.
type stateTimeoutMsg struct {
	ID string
}

// editRegenerateMsg truncates the tail and starts a fresh turn.
// Accepted ONLY in idle (simpler than v1's branches).
// Deprecated: use discardAndResendMsg (atomic, never loses the text).
type editRegenerateMsg struct {
	Keep          int
	AttachmentIDs []string
	Model         string
	Reply         chan any // promptResult
}

// discardAndResendMsg is the ATOMIC discard&resend / regenerate primitive.
// One operation, one durable commit:
//  1. stop the running turn (sendNow semantics: flag + cancel, the
//     finalizer continues — no fighting "turn already in flight");
//  2. cut every row with TurnIndex >= TurnID (the boundary user row
//     included) and insert the new user row in its place;
//  3. persist BEFORE starting the turn — a failed turn start can never
//     lose the message (it is already a durable user row);
//  4. start the turn with Seeded semantics (the worker runs Continue:
//     the user row already exists, no duplicate).
//
// Empty Text = regenerate (reuses the boundary row's original text).
// TurnID is the turn INDEX (provider.Message.TurnIndex) that the edited
// user message started.
type discardAndResendMsg struct {
	TurnID        int
	Text          string
	AttachmentIDs []string
	Model         string
	YOLO          bool
	Options       *SessionOptions
	Reply         chan any // discardResendResult
}

// discardResendResult answers discardAndResendMsg. Error is ALWAYS set on
// failure (no silent returns): the client keeps its edit text and retries.
type discardResendResult struct {
	Error string
	// TurnSeq is the new turn's index (0 when the resend was queued).
	TurnSeq int
	Queued  bool
}

// truncateAndRunMsg is the ATOMIC edit-and-run primitive (audit bug 43).
// One message, one durable commit: cut the transcript at Keep, insert the
// new user row and start the turn — a failed start can never lose the text
// (the row is durable first). Replaces the two-step editRegenerateMsg +
// userPromptMsg that truncateAndRun used (a failed second leg lost the
// edit text after a persisted truncation).
//   - Keep = number of raw messages to KEEP (truncate at that boundary).
//   - Empty Text = regenerate the kept tail (no new row needed beyond the
//     original boundary semantics).
type truncateAndRunMsg struct {
	Keep          int
	Text          string
	AttachmentIDs []string
	Model         string
	YOLO          bool
	Options       *SessionOptions
	Reply         chan any // truncateRunResult
}

// truncateRunResult answers truncateAndRunMsg. Error is ALWAYS set on
// failure (the client keeps its edit text and retries).
type truncateRunResult struct {
	Error   string
	TurnSeq int
}

// forkAndResendMsg forks the prefix ABOVE the turn at TurnID into a new
// session (the boundary turn is NOT included) and starts a turn there with
// Text. The new user row is persisted INTO the fork before the turn starts
// (same no-loss guarantee as discardAndResendMsg).
type forkAndResendMsg struct {
	TurnID        int
	Text          string
	AttachmentIDs []string
	Model         string
	YOLO          bool
	Options       *SessionOptions
	Reply         chan any // forkResendResult
}

// forkResendResult answers forkAndResendMsg.
type forkResendResult struct {
	Error string
	NewID string
}

// seededStartMsg starts a turn whose user row is already durable in the
// record (fork&resend continuation: the row was persisted into the fork).
type seededStartMsg struct {
	TurnSeq       int
	Model         string
	YOLO          bool
	Options       *SessionOptions
	AttachmentIDs []string
	Reply         chan any // seededStartResult
}

// seededStartResult answers seededStartMsg.
type seededStartResult struct {
	Error string
}

// forkReqMsg snapshots a prefix of this session into a new session id.
type forkReqMsg struct {
	NewID string
	Keep  int
	Title string
	Reply chan any // forkResult
}

// readReqMsg serves history_page/session_data from actor RAM. If the session
// is passivated the supervisor loads it from disk first (see supervisor.go).
type readReqMsg struct {
	What         string // "summary" | "session" | "data" | "sessionData" | "history" | "historyBlock" | "turnChanges"
	Limit        int
	BeforeTurn   int      // historyBlock cursor (older)
	AfterTurn    int      // historyBlock cursor (newer)
	AroundTurn   int      // jump around turn
	AroundMsgIdx *int     // jump around global raw message index (0 is valid)
	Reply        chan any // readResult
}

// tickFlushMsg flushes the WAL buffer (periodic self-timer).
type tickFlushMsg struct{}

// markSeenMsg advances SeenSeq up to Seq (or AttentionSeq when Seq <= 0)
// without touching UpdatedAt.
type markSeenMsg struct {
	Seq int64
}

// subagentNoticeMsg delivers a settled child subagent's completion notice from
// the durable outbox into the parent session actor.
type subagentNoticeMsg struct {
	NoticeID       string
	ChildSessionID string
	Role           string
	Agent          string
	Status         string
	Text           string
}

// sessionGrantAddMsg fans a validated session-scoped PermissionRule from an
// approved child up to its parent (and across active sibling children) so
// matching pending approval asks auto-resolve without duplicate prompts.
type sessionGrantAddMsg struct {
	Rule          tools.PermissionRule
	SourceChildID string
}

// parentAccessSyncMsg propagates an ancestor's live Access mode ("ask" | "auto" | "full")
// and Jailed state down to active subagents and swarm workers, persisting the
// change, cascading to descendants, and re-evaluating any paused approval.
type parentAccessSyncMsg struct {
	Access   string
	Jailed   bool
	SourceID string
	Seq      uint64
}

var parentAccessSeqCounter atomic.Uint64

func nextParentAccessSeq() uint64 {
	return parentAccessSeqCounter.Add(1)
}

// configPolicyChangedMsg notifies resident session actors that host-level
// permission rules or high-risk guard policies changed so any paused approval
// can be re-evaluated immediately under the updated host settings.
type configPolicyChangedMsg struct{}

// swarmWakeAck reports how sessionActor handled a swarmWakeMsg.
// AlreadyDelivered=true tells swarmSupervisor that the wake was a duplicate (or
// targeted a killed member) and no turn was started, so any tentative lease
// claimed for this delivery must be released immediately.
type swarmWakeAck struct {
	Accepted         bool
	AlreadyDelivered bool
}

// swarmWakeMsg delivers a swarm assignment, board wake, error notification, or
// restart notice to a swarm member's sessionActor (idempotent by WakeID).
type swarmWakeMsg struct {
	SwarmID    string
	WakeID     string
	LeaseEpoch int64
	Model      string
	Text       string
	Ack        chan swarmWakeAck
}

// swarmModelSwitchMsg hot-swaps a swarm member's model in place while
// preserving conversationId, transcript, compaction, and workspace.
type swarmModelSwitchMsg struct {
	SwarmID    string
	Model      string
	LeaseEpoch int64
	ResumeTurn bool
	ResumeText string
	Reply      chan string
}

// ---- control lane (control, priority: senders wait or answer busy,
// cancellations are never silently dropped) ----

// cancelTurnMsg aborts the running turn. Discards awaiting* state.
type cancelTurnMsg struct {
	Reason string
}

// watchdogPingMsg asks for a liveness report. Answered immediately.
type watchdogPingMsg struct {
	Reply chan any // watchdogReport
}

// passivateMsg commits the WAL, closes it and terminates the actor.
// State persists on disk; the next message re-spawns transparently.
type passivateMsg struct{ Reply chan bool }

// shutdownMsg commits the WAL and terminates the actor.
type shutdownMsg struct{}

// ---- replies ----

type promptResult struct {
	Accepted     bool
	Queued       bool
	Delivery     string
	Interrupting bool
	Error        string
}

type queueOpResult struct {
	Error string
	Items []QueuedMessage
}

type forkResult struct {
	Error string
	NewID string
}

type readResult struct {
	Error   string
	Payload any
	// Extra carries the actor-owned transient client overlay (V2-004):
	// the outstanding decision (if any) + live turn state, answered from
	// the actor's own loop so it is ordered with surrounding stream events.
	Extra map[string]any
}

// watchdogReport is the session actor's liveness answer.
type watchdogReport struct {
	Alive         bool
	LastProgress  int64 // unix milli of last useful message
	State         string
	QueueDepth    int
	ResidentBytes int64
	// V2-001: expected blocking wait in effect — WaitUntil > now means the
	// watchdog must not judge this worker by missing progress events.
	WaitOp    string
	WaitUntil int64 // unix milli
}

// ---- results shared with the supervisor ----

// spawnResult answers a route request. Done closes when the actor loop
// returns, so callers can wait for passivate/shutdown to finish.
type spawnResult struct {
	Inbox   chan Envelope
	Control chan any
	Done    <-chan struct{}
	Error   string
}

// ---- worker -> actor (sent by the turn worker, handled on the actor loop) ----

// walAppendMsg appends one WAL event + applies it to the in-memory record.
// gen is the worker's turn generation (set by turnBridge.sendInbox). A
// quarantined worker keeps its old incarnation: after recovery a fresh
// prompt bumps gen without changing epoch, so gen is the guard that stops
// a zombie worker's late appends from landing in the NEW turn (B1).
type walAppendMsg struct {
	gen       int
	ev        walEvent
	liveReset bool // assistant message started: clear live tail
}

// workerRefreshMsg asks the actor for current model/options (BeforeRequest / AutoCompact).
type workerRefreshMsg struct {
	gen        int
	allowSteer bool
	Reply      chan any
}

type workerRefreshResult struct {
	stale         bool
	model         string
	options       SessionOptions
	jailed        bool
	context       []provider.Message
	sessionGrants []tools.PermissionRule
	swarmID       string
	// skills is the CURRENT session skill map (complete snapshot): the
	// worker re-resolves the skill policy and rebuilds the ephemeral
	// <skill> prefix from it before every provider request.
	skills     map[string]skills.SessionSkill
	goalActive bool
	goalWrapUp bool
}

// workerApprovalReqMsg: worker blocked in approveTool or mid-execution runner IPC;
// actor moves to awaitingApproval, emits tool_approval_request, arms the 15-min timer.
type workerApprovalReqMsg struct {
	gen          int
	id           string
	tool         string
	args         json.RawMessage
	callID       string
	meta         *tools.ToolApprovalMeta
	mcpBinding   *mcpToolBinding
	midExec      bool
	secretPrompt bool
	reply        chan approvalOutcome
}

// workerQuestionReqMsg: same for the question tool.
type workerQuestionReqMsg struct {
	gen   int
	id    string
	req   tools.QuestionRequest
	reply chan questionOutcome
}

// workerConvertReqMsg: worker blocked in requestConvert; the actor emits
// convert_request to the browser, arms a 60s timer, and wakes the worker on
// convert_response/timeout/cancel.
type workerConvertReqMsg struct {
	gen      int
	id       string
	filename string
	data     string
	reply    chan any // convertOutcome
}

// convertResponseMsg routes a browser convert_response to the actor.
type convertResponseMsg struct {
	id    string
	text  string
	err   string
	stale bool // worker gone: just emit convert_resolved
}

// turnBalloonMsg carries the finished file-changes balloon. gen guard as
// in walAppendMsg: a zombie worker's balloon must not anchor to a new turn.
type turnBalloonMsg struct {
	gen     int
	balloon filetrack.TurnChanges
}

// workerTitleReqMsg / workerTitleMsg: gen-guarded auto-title handshake.
type workerTitleReqMsg struct {
	gen   int
	Reply chan any
}

type workerTitleResult struct {
	stale     bool
	firstText string
	original  string
}

type workerTitleMsg struct {
	gen       int
	title     string
	original  string
	firstText string
}

// ---- V2.3 session commands (ws_server -> session actor) ----

// renameMsg renames the session (TitleSource=manual).
type renameMsg struct {
	Title string
	Reply chan any
}

// togglePinMsg flips Pinned.
type togglePinMsg struct{}

// todosOpenMsg sets TodosOpen.
type todosOpenMsg struct {
	Open bool
}

// configureMsg applies model + options (BeforeRequest picks them up).
type configureMsg struct {
	Model   string
	Options SessionOptions
}

// skillsUpdateMsg applies a granular frontend skill edit: per-skill
// set/unset of active + usable, plus a full reorder for drag-to-sort.
// The daemon answers with a complete skills snapshot; there is no
// compatibility validation (the frontend owns usable-lock validation).
type skillsUpdateMsg struct {
	gen int
	// Set carries the per-skill edits (name is the map key).
	Set map[string]skills.SessionSkill
	// Unset names skills to remove from the session map entirely.
	Unset []string
	// Order, when non-empty, renumbers Priority by this name order
	// (unknown names keep their relative position at the tail).
	Order []string
}

// queueSendNowMsg stages a queued item as "steer" while running, or pops and
// starts it immediately when idle.
type queueSendNowMsg struct {
	QueueID string
}

// queueCancelSendMsg unstages a "steer" item back to passive "queue" at its
// original relative Seq slot.
type queueCancelSendMsg struct {
	QueueID string
}

// queueInterruptNowMsg promotes a queued item to "interrupt" and aborts the
// running turn so finishTurn immediately launches the item.
type queueInterruptNowMsg struct {
	QueueID string
}

// editApplyMsg applies a saved (non-regen) edit to message Index.
type editApplyMsg struct {
	Index         int
	Text          string
	AttachmentIDs []string
	Reply         chan any
}

type editApplyResult struct {
	Error string
}

// compactNowMsg triggers manual compaction (runs inside the turn worker
// when idle: starts a compaction-only turn).
type compactNowMsg struct{}

// slashReplyMsg appends a deterministic user/assistant pair (a slash
// command and its canned reply) with no model call — v1 /help parity.
// It is the only deterministic transcript seeder, so the black-box tests
// rely on it; keeping it actor-owned keeps the record single-writer.
type slashReplyMsg struct {
	Command string
	Reply   string
	Ack     chan any
}

// jailMsg sets the session access mode / sandbox lock.
type jailMsg struct {
	Jail    bool
	Access  string // "" | "auto" | "ask" | "full"
	Command string
}

// attachUploadMsg stores an attachment upload.
type attachUploadMsg struct {
	Name  string
	Mime  string
	Data  string
	Text  string
	Reply chan any
}

type attachUploadResult struct {
	Error      string
	Attachment messageAttachment
}

// workerEmitMsg fences streaming events from a quarantined turn.
type workerEmitMsg struct {
	gen   int
	event any
}

// ---- Goal Mode mailbox messages ----

// goalCmdMsg executes a user-initiated Goal Mode command (/goal or WS command).
type goalCmdMsg struct {
	Op              string // "set" | "pause" | "resume" | "clear" | "status" | "get"
	RawPrompt       string
	TimeSpec        string
	HasTimeSpec     bool
	ClearDeadline   bool
	Replace         bool
	DeadlineAt      int64 // optional explicit unix ms (for direct WS API callers)
	TotalDurationMs int64
	AttachmentIDs   []string
	Model           string
	YOLO            bool
	Options         *SessionOptions
	FromSlash       bool
	SlashRaw        string
	Reply           chan any // goalCmdResult
}

type goalCmdResult struct {
	Accepted bool
	Goal     *core.GoalState
	Message  string
	Error    string
}

// goalToolReqMsg routes a main-agent `goal` tool invocation to sessionActor.
type goalToolReqMsg struct {
	gen   int
	req   tools.GoalToolRequest
	Reply chan any // goalToolRes
}

type goalToolRes struct {
	resp tools.GoalToolResponse
	err  string
}

// goalDistillResultMsg delivers an asynchronous Goal Distiller result back to
// sessionActor, fenced by opID so cancelled/superseded distill runs are dropped.
type goalDistillResultMsg struct {
	opID uint64
	res  goalDistillResult
	err  string
}

// goalTimerFireMsg fires when the single actor-managed goal deadline/milestone
// timer elapses. Fenced by timerGen so stale timers after reschedule/pause are ignored.
type goalTimerFireMsg struct {
	timerGen uint64
}

// goalWrapUpReadyMsg arrives after deadline expiration finishes cancelling active
// subagents and Swarm workers (preserving worktrees) outside the actor loop.
type goalWrapUpReadyMsg struct {
	opID              uint64
	canceledSubagents int
	canceledWorkers   int
}

// goalJudgeResultMsg delivers the isolated read-only Goal Judge verdict back to
// sessionActor, fenced by opID and expected Goal revision.
type goalJudgeResultMsg struct {
	opID            uint64
	goalRevision    int64
	verdict         core.GoalJudgeRecord
	err             string
	turnMetrics     goalTurnMetrics
	nextJudgeMsgIdx int
}

// goalBootRecoverMsg triggers crash auto-recovery for an active, non-human-paused
// goal on daemon boot / cold load.
type goalBootRecoverMsg struct {
	crashLockout *goalCrashLockoutInfo
}

// goalCompactionReanchorMsg asks sessionActor for the 1-shot post-compaction
// goal re-anchor reminder (returning "" if already sent for CompactionRev).
type goalCompactionReanchorMsg struct {
	gen           int
	CompactionRev int
	Reply         chan any // goalCompactionReanchorResult
}

type goalCompactionReanchorResult struct {
	Reminder string
}

// clearAppSessionMsg wipes the conversation transcript/history of a linked
// app_builder session while keeping the session identity, AppID, CWD, locked
// app_builder skill, options, model, and all app files untouched.
type clearAppSessionMsg struct {
	AppID string
	Reply chan error
}
