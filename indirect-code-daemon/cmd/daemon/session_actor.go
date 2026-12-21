package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/searchindex"
	"indirect/indirect-code-daemon/packages/sessionstore"
	"indirect/indirect-code-daemon/packages/skills"
)

var _ = core.StripLeadingSystemPrompt

// Turn timeout: 15 min per approval/question request.
// Overridable via ICD_AWAIT_TIMEOUT (see tuning.go).
var awaitTimeout = tuneAwaitTimeout

// actorState names.
const (
	stateIdle      = "idle"
	stateRunning   = "running"
	stateAwaitAppr = "awaitingApproval"
	stateAwaitQ    = "awaitingQuestion"
	stateCancel    = "cancelling"
	stateOrphaned  = "orphaned"
	statePersist   = "persisting"
)

// pendingAsk describes one outstanding human decision.
type pendingAsk struct {
	id       string
	kind     string // "approval" | "question"
	timer    *time.Timer
	deadline int64 // unix milli, persisted in rec.ApprovalDeadlineUnix
	// approval resume data (V2-004: enough to re-render the original
	// request after a reconnect — correlation id, tool, arguments).
	args         json.RawMessage
	meta         *tools.ToolApprovalMeta
	mcpBinding   *mcpToolBinding
	midExec      bool
	secretPrompt bool
	forceHuman   bool
	// question resume data
	recommended [][]string
	notice      string
	tool        string
	question    *tools.QuestionRequest
	// goalClarify, when non-nil, binds this question popup to Goal Mode
	// clarification (reusing the standard awaitingQuestion flow without a worker turn).
	goalClarify *pendingGoalActivation
}

// pendingResendOp is the stashed form of a discard&resend-family operation
// (applied by the finalizer when a running turn gives way).
type pendingResendOp struct {
	kind string // "discard_and_resend" | "fork_and_resend"
	msg  discardAndResendMsg
	fork forkAndResendMsg
}

// swarmMidTurnNoticeMsg delivers a lightweight mid-turn board @mention
// reminder into an actively running swarm member (coordinator or worker).
// Always buffered via deferredNotices and persisted + acknowledged ONLY at
// the workerRefreshMsg boundary so open tool batches are never split and
// RAM vs disk/WAL message indices (and EvictedImages keys) never drift.
type swarmMidTurnNoticeMsg struct {
	SwarmID string
	Member  string
	WakeID  string
	Seq     int
	Author  string
	Channel string
	Text    string
}

// deferredNotice buffers a mid-turn notice (background completion, subagent
// completion, skill deactivation, or swarm board @mention) while a worker step
// or open tool batch is in flight so appending RoleUser never splits a
// tool_use -> tool_result batch or desynchronizes worker RAM vs WAL/disk
// message indices. Deferred bg, subagent, and swarm notices remain
// UNACKNOWLEDGED until durably persisted on refresh (or replayed on idle for
// bg/subagent, or woken from durable PendingWakes for swarm), preserving crash
// recovery durability.
type deferredNotice struct {
	kind     string // "bg" | "subagent" | "skill" | "swarm" | "goal"
	bg       bgNoticeMsg
	subagent subagentNoticeMsg
	skill    string
	swarm    swarmMidTurnNoticeMsg
	goal     goalDeferredNotice
}

// sessionActor owns one SessionRecord. Single goroutine, no locks.
// The turn itself runs in worker (daughter goroutine); all state changes
// come back as mailbox messages.
type sessionActor struct {
	transcript transcriptState
	id         string
	store      *diskStore
	wsSend     func(any)
	ws         *wsActor
	bg         *bgSupervisor
	subagents  *subagentSupervisor
	swarms     *swarmSupervisor
	plugins    *pluginsActor
	mcpSup     *mcpSupervisor
	appsSup    *appsSupervisor
	pdfIngest  *pdfIngestService
	secrets    *secretsStore
	supCfg                    *configCell             // supervisor-owned config; worker reads via load()
	onEvent                   func(collection string) // change ping fan-out (notifyChange)
	notifyConfigPolicyChanged func()                  // notifies other resident actors when "Always allow" updates config
	lastParentAccessSeq       uint64                  // monotonic sequence guard for parentAccessSyncMsg

	inbox   chan Envelope
	control chan any
	done    chan struct{} // closed when run() returns

	rec   *SessionRecord
	wal   *walWriter
	state string
	gen   int

	cancel     context.CancelFunc // worker ctx
	workerDone chan struct{}

	persistErr      error
	finishOK        bool
	closing         bool
	pendingContext  []provider.Message
	deferredNotices []deferredNotice
	workerInStep    bool
	pending         *pendingAsk
	// live is the worker's streaming overlay (V2-004), actor-owned so a
	// reconnect snapshot can restore it.
	live *liveSnapshot

	// pendingBalloon holds the finished file-changes balloon until the
	// finalizer appends it with the true message count.
	pendingBalloon *filetrack.TurnChanges
	// liveIncoming is the worker's latest file-tracker snapshot (WAL
	// walTypeIncoming). It rebuilds the LIVE file-changes balloon for
	// get_turn_changes while the turn runs — without it a mid-turn refresh
	// only sees committed balloons (empty) and the live balloon vanishes.
	liveIncoming []filetrack.TrackedFile

	// Session-scoped in-memory prompt/context caches preserved across turns
	// strictly by value copy (snapshotTurn -> workerFinishedMsg) so actor and
	// worker never share locks.
	skillEpoch        SkillEpochState
	seenNestedAgents  []string
	seenPathRules     []string
	knownReadFiles    []string
	knownWrittenFiles []string
	readLedger        []tools.ReadLedgerEntry
	cacheBaseline     core.CacheBaseline

	// approvalWaiters correlates workerApprovalReqMsg ids to worker channels.
	approvalWaiters map[string]chan approvalOutcome
	questionWaiters map[string]chan questionOutcome
	convertWaiters  map[string]chan any
	convertServer   func(msg map[string]any)

	// jailed locks the sandbox for future turns (v1 jail flag).
	jailed bool

	// pendingResend, when non-nil, is a discard&resend/fork&resend
	// that arrived while a turn was running: stashed and applied by the
	// finalizer (the single running→idle transition), so it never fights
	// "turn already in flight".
	pendingResend *pendingResendOp
	// routeFn reaches another session's actor (fork&resend continuation).
	routeFn func(id string) (chan Envelope, chan any, bool)
	// bgDirty marks unpersisted bg chunk output while idle; flushed on the
	// next tick or at terminal.
	bgDirty bool
	// cancelRounds counts consecutive watchdog cancels without worker exit
	// (F3 escalation → quarantine).
	cancelRounds     int
	cancelReason     string
	lastTurnErr        string
	lastTurnErrKind    string
	activeSwarmLease   int64
	lastSwarmLeasePing int64 // unix milli, throttles RAM-only swarm lease progress pings

	// epoch is this incarnation's spawn number (supervisor assigns;
	// worker mail carrying another epoch is dropped — see handleData).
	epoch int
	// resumeSnap, when non-nil, carries a crash-resume snapshot: after the
	// actor loop starts, the supervisor spawns a Continue worker on the
	// same turn index (v1 resumeAgentTurn parity).
	resumeSnap *workerSnapshot

	lastProgress  int64       // unix milli, for watchdog
	waitOp        string      // expected blocking op (V2-001), e.g. "provider", "tool"
	waitUntil     int64       // unix milli; > now = declared wait in effect
	residentBytes int64
	activeFlag        atomic.Bool // true when state is non-idle/non-orphaned (lock-free maintenance yield check)
	autoTitleInFlight bool
	search            *searchindex.Engine

	// Goal Mode actor-owned state (never touched outside sessionActor.run()).
	goalTimer            *time.Timer
	goalTimerGen         uint64
	goalOpID             uint64
	goalOpCancel         context.CancelFunc
	goalPendingAct       *pendingGoalActivation
	goalPendingReminders []string
	goalPendingWrapUp       bool
	goalInWrapUpTurn        bool
	goalJudgeInFlight       bool
	goalInitReminder        string
	pendingGoalCrashLockout *goalCrashLockoutInfo
	lastTurnCompact         bool
	goalClock            func() time.Time
	goalClientFn         goalProviderFn

	// startWorker runs the turn. Production: defaultStartWorker (agent loop).
	// Tests use newTestActor (test-only constructor below) to substitute a
	// stub. The field is set once at construction, never reassigned.
	startWorker func(snap workerSnapshot, env workerEnv, ctx context.Context)
}

func newSessionActor(id string, rec *SessionRecord, store *diskStore, wsSend func(any), bg *bgSupervisor, onEvent func(string)) *sessionActor {
	ensureTranscriptIDs(rec)
	cfg := new(configCell)
	cfg.store(&DaemonConfig{})
	var jailed bool
	if rec != nil {
		jailed = effectiveSessionJailed(rec.Options.Access, rec.Jailed)
	}
	return &sessionActor{
		id: id, store: store, wsSend: wsSend, bg: bg, onEvent: onEvent, supCfg: cfg, jailed: jailed,
		inbox: make(chan Envelope, inboxCap), control: make(chan any, controlCap), done: make(chan struct{}),
		rec: rec, state: stateIdle, lastProgress: time.Now().UnixMilli(),
		startWorker:     defaultStartWorker,
		approvalWaiters: map[string]chan approvalOutcome{},
		questionWaiters: map[string]chan questionOutcome{},
		convertWaiters:  map[string]chan any{},
	}
}

func (a *sessionActor) touch() {
	a.lastProgress = time.Now().UnixMilli()
	a.pingSwarmLeaseProgress()
}

func (a *sessionActor) activeSwarmID() string {
	if a == nil || a.swarms == nil || a.rec == nil {
		return ""
	}
	if a.rec.SwarmID != "" {
		return a.rec.SwarmID
	}
	if ref, ok := a.swarms.MemberIdentity(a.id); ok && !ref.Killed {
		return ref.SwarmID
	}
	return ""
}

func (a *sessionActor) notifySwarmBgChanged() {
	swarmID := a.activeSwarmID()
	if swarmID == "" {
		return
	}
	a.swarms.OnMemberBgChanged(swarmID)
}

// pingSwarmLeaseProgress sends a throttled, non-blocking, RAM-only lease
// renewal heartbeat to swarmActor while this sessionActor is actively running
// a turn. Never blocks sessionActor and never triggers disk writes.
func (a *sessionActor) pingSwarmLeaseProgress() {
	if a.swarms == nil || a.rec == nil {
		return
	}
	if a.state != stateRunning && a.state != stateAwaitAppr && a.state != stateAwaitQ && a.state != stateCancel {
		return
	}
	swarmID := a.activeSwarmID()
	if swarmID == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	intervalMs := swarmLeaseProgressInterval.Milliseconds()
	if intervalMs > 0 && a.lastSwarmLeasePing > 0 && nowMs-a.lastSwarmLeasePing < intervalMs {
		return
	}
	a.lastSwarmLeasePing = nowMs
	a.swarms.OnMemberProgress(swarmID, a.id, a.activeSwarmLease)
}

// setState is the ONLY way to change a.state. Every transition is traced
// (dev) with before/after + gen, so a trace file tells the exact story of
// a session: idle->running->awaitingApproval->running->idle, etc.
func (a *sessionActor) setState(next string) {
	if a.state == next {
		return
	}
	trace("actor.state", map[string]any{"sid": a.id, "from": a.state, "to": next, "gen": a.gen})
	a.state = next
	a.activeFlag.Store(next != stateIdle && next != stateOrphaned)
}

func randomID8() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Report item 6: never panic the process on CSPRNG failure in the
		// hot path — fall back to a time-seeded mix (ids stay unique
		// enough; worst case is a queue-id collision, not a crash).
		fmt.Printf("[WARN] crypto/rand failed, using fallback ids: %v\n", err)
		return fallbackID8()
	}
	return fmt.Sprintf("%x", b[:])
}

// run is the actor loop. It terminates on passivate/shutdown.
func (a *sessionActor) run() {
	if a.done == nil {
		a.done = make(chan struct{})
	}
	defer close(a.done)
	flushTick := time.NewTicker(time.Second)
	defer flushTick.Stop()
	for {
		// INV#4: drain priority control first so cancellations and watchdog
		// pings are never delayed behind queued data messages.
		for len(a.control) > 0 {
			if done := a.handleControl(<-a.control); done {
				return
			}
		}
		// Process a bounded data batch while checking control before each
		// item so an incoming cancellation preempts a burst immediately.
		for n := min(len(a.inbox), 64); n > 0; n-- {
			for len(a.control) > 0 {
				if done := a.handleControl(<-a.control); done {
					return
				}
			}
			a.handleData(<-a.inbox)
		}
		for len(a.control) > 0 {
			if done := a.handleControl(<-a.control); done {
				return
			}
		}

		select {
		case msg := <-a.control:
			if done := a.handleControl(msg); done {
				return
			}
		case env := <-a.inbox:
			a.handleData(env)
		case <-flushTick.C:
			if a.state == stateIdle && a.persistErr != nil {
				if err := a.persistIdleMetaOrRecord(); err == nil {
					a.persistErr = nil
					a.pingChange()
				}
			}
			if a.bgDirty && a.wal == nil {
				a.bgDirty = false
				if err := a.persistIdleMetaOrRecord(); err == nil {
					a.pingChange()
				} else {
					a.storageError(err)
				}
			}
			if a.state == statePersist {
				a.finishTurn(a.finishOK)
			}
			if a.wal != nil {
				_ = a.wal.flush()
			}
		}
	}
}

func (a *sessionActor) handleData(env Envelope) {
	trace("actor.msg", map[string]any{"sid": a.id, "type": msgType(env.Payload), "state": a.state, "gen": a.gen})
	// Epoch gate: worker mail (finish/heartbeat/WAL appends) from a stale
	// incarnation is dropped. Dispatcher/client mail uses epoch 0 and
	// always passes (it carries its own gen/id correlation).
	// INV#5: stale-worker rejections must be traced (audit bug 51).
	if env.Epoch != 0 && a.epoch != 0 && env.Epoch != a.epoch {
		trace("actor.epoch.stale", map[string]any{"sid": a.id, "epoch": env.Epoch, "current": a.epoch, "type": msgType(env.Payload)})
		return
	}
	switch m := env.Payload.(type) {
	case userPromptMsg:
		a.onUserPrompt(m)
	case queueOpMsg:
		a.onQueueOp(m)
	case approvalResponseMsg:
		a.onApprovalResponse(m)
	case questionResponseMsg:
		a.onQuestionResponse(m)
	case stateTimeoutMsg:
		a.onStateTimeout(m)
	case editRegenerateMsg:
		a.onEditRegenerate(m)
	case discardAndResendMsg:
		a.onDiscardAndResend(m)
	case truncateAndRunMsg:
		a.onTruncateAndRun(m)
	case forkAndResendMsg:
		a.onForkAndResend(m)
	case seededStartMsg:
		a.onSeededStart(m)
	case forkReqMsg:
		a.onFork(m)
	case readReqMsg:
		a.onRead(m)
	case hookMsg:
		if m.fn != nil {
			m.fn()
		}
		if m.fnActor != nil {
			m.fnActor(a)
		}
	case walAppendMsg:
		a.onWALAppend(m)
	case workerEmitMsg:
		if m.gen == a.gen && a.state != stateOrphaned {
			a.pingSwarmLeaseProgress()
			a.emit(m.event)
		}
	case workerRefreshMsg:
		if m.gen != a.gen || a.closing || a.state == stateCancel || a.state == stateOrphaned {
			select {
			case m.Reply <- workerRefreshResult{stale: true}:
			default:
			}
		} else if a.persistErr != nil {
			select {
			case m.Reply <- workerRefreshError{err: a.persistErr}:
			default:
			}
		} else {
			a.touch()
			a.flushDeferredNoticesForRefresh()
			if a.persistErr != nil {
				select {
				case m.Reply <- workerRefreshError{err: a.persistErr}:
				default:
				}
				break
			}
			if m.allowSteer && a.state == stateRunning {
				var steers []QueuedMessage
				var remaining []QueuedMessage
				for _, item := range a.rec.Queue {
					if normalizeDelivery(item.Delivery) == deliverySteer {
						steers = append(steers, item)
					} else {
						remaining = append(remaining, item)
					}
				}
				if len(steers) > 0 {
					prevModel := a.rec.Model
					prevOpts := a.rec.Options
					prevMsgsLen := len(a.rec.Messages)
					var injected []provider.Message
					failedAt := -1
					modelChanged := false
					optsChanged := false
					prevAccess := effectiveSessionAccess(prevOpts.Access, a.rec.Jailed || a.jailed)
					for i, item := range steers {
						if item.Model != "" && item.Model != a.rec.Model {
							a.rec.Model = item.Model
							modelChanged = true
						}
						if item.Options != nil {
							lockedMode := a.rec.Options.Mode
							nextOpts := normalizedOptions(*item.Options)
							if lockedMode != "" {
								nextOpts.Mode = canonicalSessionMode(lockedMode)
							}
							a.rec.Options = nextOpts
							optsChanged = true
						}
						if item.YOLO && (item.Options == nil || item.Options.Access == "") && a.rec.Options.Access != "full" {
							a.rec.Options.Access = "full"
							optsChanged = true
						}
						msg := a.buildQueuedUserMessage(item)
						a.rec.Messages = append(a.rec.Messages, msg)
						if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
							a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
							failedAt = i
							break
						}
						injected = append(injected, msg)
					}
					if failedAt == 0 {
						a.rec.Model = prevModel
						a.rec.Options = prevOpts
						a.rec.Messages = a.rec.Messages[:prevMsgsLen]
					} else {
						if failedAt > 0 {
							remaining = append(append([]QueuedMessage(nil), steers[failedAt:]...), remaining...)
							sortQueueByDelivery(remaining)
						}
						a.rec.Queue = remaining
						if modelChanged {
							_ = a.saveOrAppend(walEvent{Type: walTypeModel, Model: a.rec.Model})
						}
						if optsChanged {
							opts := a.rec.Options
							_ = a.saveOrAppend(walEvent{Type: walTypeOptions, Options: &opts})
							nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
							if nextAccess != prevAccess {
								a.jailed = nextAccess != "full"
								a.rec.Jailed = a.jailed
								jailed := a.rec.Jailed
								_ = a.saveOrAppend(walEvent{Type: walTypeMeta, Jailed: &jailed})
								a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
							}
						}
						_ = a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: a.rec.Queue})
						a.pendingContext = append(a.pendingContext, injected...)
						a.emit(map[string]any{"type": "session_queue", "hostId": a.hostID(), "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
						a.pingChange()
					}
				}
			}
			if a.persistErr != nil {
				select {
				case m.Reply <- workerRefreshError{err: a.persistErr}:
				default:
				}
				break
			}
			select {
			case m.Reply <- workerRefreshResult{
				model:         a.rec.Model,
				options:       normalizedOptionsWithJail(a.rec.Options, a.rec.Jailed || a.jailed),
				jailed:        effectiveSessionJailed(a.rec.Options.Access, a.rec.Jailed || a.jailed),
				context:       a.pendingContext,
				skills:        cloneSkillsMap(a.rec.Skills),
				sessionGrants: append([]tools.PermissionRule(nil), a.rec.SessionGrants...),
				swarmID:       a.rec.SwarmID,
				goalActive:    a.hasActiveGoal(),
				goalWrapUp:    a.isGoalWrapUp(),
			}:
				a.pendingContext = nil
				a.workerInStep = true
			default:
				// Worker stopped waiting (cancelled/timeout): drop.
			}
		}
	case workerApprovalReqMsg:
		a.onWorkerApprovalReq(m)
	case workerQuestionReqMsg:
		a.onWorkerQuestionReq(m)
	case workerConvertReqMsg:
		a.onWorkerConvertReq(m)
	case convertResponseMsg:
		a.onConvertResponse(m)
	case bgNoticeMsg:
		a.onBgNotice(m)
	case subagentNoticeMsg:
		a.onSubagentNotice(m)
	case swarmWakeMsg:
		a.onSwarmWake(m)
	case swarmMidTurnNoticeMsg:
		a.onSwarmMidTurnNotice(m)
	case swarmModelSwitchMsg:
		a.onSwarmModelSwitch(m)
	case sessionGrantAddMsg:
		a.onSessionGrantAdd(m)
	case parentAccessSyncMsg:
		a.onParentAccessSync(m)
	case configPolicyChangedMsg:
		a.onConfigPolicyChanged()
	case bgTaskRegisterMsg:
		a.onBgTaskRegister(m)
	case bgTaskChunkMsg:
		a.onBgTaskChunk(m)
	case bgTaskFinishMsg:
		a.onBgTaskFinish(m)
	case bgTaskRecoverMsg:
		a.onBgTaskRecover(m)
	case bgTaskRecoverChunkMsg:
		a.onRecoveredBgChunk(m)
	case bgTaskReadMsg:
		a.onBgTaskRead(m)
	case bgTaskListMsg:
		a.onBgTaskList(m)
	case widgetStoreMsg:
		a.onWidgetStore(m)
	case skillActivateMsg:
		a.onSkillActivate(m)
	case skillsUpdateMsg:
		a.onSkillsUpdate(m)
	case goalCmdMsg:
		a.onGoalCmd(m)
	case goalToolReqMsg:
		a.onGoalTool(m)
	case goalDistillResultMsg:
		a.onGoalDistillResult(m)
	case goalTimerFireMsg:
		a.onGoalTimerFire(m)
	case goalWrapUpReadyMsg:
		a.onGoalWrapUpReady(m)
	case goalJudgeResultMsg:
		a.onGoalJudgeResult(m)
	case goalBootRecoverMsg:
		a.onGoalBootRecover(m)
	case goalCompactionReanchorMsg:
		a.onGoalCompactionReanchor(m)
	case turnBalloonMsg:
		// Stashed until finishTurn appends it with the final message count.
		// Gen gate (B1): a zombie worker's balloon must not anchor to a new
		// turn. gen==0 is the legacy/pre-gen caller and is accepted.
		if m.gen != 0 && m.gen != a.gen {
			trace("actor.balloon.stale", map[string]any{"sid": a.id, "gen": m.gen, "cur": a.gen})
			break
		}
		a.pendingBalloon = &m.balloon
	case workerTitleReqMsg:
		var res workerTitleResult
		if a.closing || a.state == stateOrphaned || (m.gen != 0 && m.gen > a.gen) {
			res = workerTitleResult{stale: true}
		} else if a.autoTitleInFlight || !needsAutoTitle(a.rec) {
			res = workerTitleResult{stale: true}
		} else {
			ft := firstUserText(a.rec)
			if ft == "" {
				res = workerTitleResult{stale: true}
			} else {
				a.autoTitleInFlight = true
				res = workerTitleResult{firstText: ft, original: a.rec.Title}
			}
		}
		select {
		case m.Reply <- res:
		default:
		}
	case renameMsg:
		if killed, msg := a.isKilledChild(); killed {
			m.Reply <- fmt.Errorf("%s", msg)
			break
		}
		a.touch()
		a.autoTitleInFlight = false
		a.rec.Title = m.Title
		a.rec.TitleSource = "manual"
		a.rec.UpdatedAt = time.Now().UnixMilli()
		err := a.saveOrAppend(walEvent{Type: walTypeTitle, Title: m.Title, TitleSource: "manual"})
		if err == nil {
			if a.search != nil {
				_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
			}
			a.pingChange()
		}
		m.Reply <- err
	case togglePinMsg:
		if killed, msg := a.isKilledChild(); killed {
			a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": msg})
			break
		}
		a.touch()
		a.rec.Pinned = !a.rec.Pinned
		a.rec.UpdatedAt = time.Now().UnixMilli()
		a.saveOrAppend(walEvent{Type: walTypeMeta})
		a.pingChange()
		// v1 parity: clients track the pin badge from this event (the frozen
		// protocol declares session_pinned). v2 dropped the emit.
		a.emit(map[string]any{"type": "session_pinned", "hostId": a.hostID(), "sessionId": a.id, "pinned": a.rec.Pinned})
	case todosOpenMsg:
		if killed, msg := a.isKilledChild(); killed {
			a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": msg})
			break
		}
		a.touch()
		open := m.Open
		a.rec.TodosOpen = &open
		a.rec.UpdatedAt = time.Now().UnixMilli()
		a.saveOrAppend(walEvent{Type: walTypeMeta})
		a.pingChange()
	case configureMsg:
		if killed, msg := a.isKilledChild(); killed {
			a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": msg})
			a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec)})
			break
		}
		a.touch()
		// The session MODE is the wire's mode: the frontend derives it from
		// the primary skill when the session is created and then keeps it
		// LOCKED (every configure re-sends the same mode; the picker only
		// offers mode skills of that base mode). normalizedOptions below
		// canonicalizes it (invalid falls back to "talk"). The daemon never
		// derives it.
		if m.Model != "" {
			a.rec.Model = m.Model
			a.saveOrAppend(walEvent{Type: walTypeModel, Model: m.Model})
		}
		lockedMode := a.rec.Options.Mode
		prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
		nextOpts := normalizedOptions(m.Options)
		if isHarnessAssistantRecord(a.rec) {
			nextOpts.Mode = "agentic"
			ensureHarnessAssistantSkillLocked(a.rec)
		} else if isAppBuilderRecord(a.rec) {
			nextOpts.Mode = "agentic"
			if nextOpts.Access == "full" {
				nextOpts.Access = "auto"
			}
			ensureAppBuilderSkillLocked(a.rec)
		} else if lockedMode != "" {
			nextOpts.Mode = canonicalSessionMode(lockedMode)
		}
		a.rec.Options = nextOpts
		a.jailed = a.rec.Options.Access == "ask" || a.rec.Options.Access == "auto"
		a.rec.Jailed = a.jailed
		opts := a.rec.Options
		jailed := a.rec.Jailed
		a.saveOrAppend(walEvent{Type: walTypeOptions, Options: &opts})
		a.saveOrAppend(walEvent{Type: walTypeMeta, Jailed: &jailed})
		a.rec.UpdatedAt = time.Now().UnixMilli()
		if a.persistErr != nil {
			break
		}
		if m.Model != "" {
			a.notifyChildModelChanged(m.Model)
		}
		a.pingChange()
		nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
		metaChanged := false
		if nextAccess != prevAccess {
			a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
			metaChanged = a.reEvaluatePendingApprovalLocked()
		}
		if a.state == stateAwaitAppr && a.pending != nil && a.pending.meta != nil {
			if a.pending.meta.AccessMode != nextAccess {
				a.pending.meta.AccessMode = nextAccess
				metaChanged = true
			}
		}
		// v1 parity: configuring a session acks with the updated snapshot so
		// the composer reflects the new options immediately. v2 dropped this
		// and clients saw stale options until the next turn.
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
		if metaChanged && isChildSession(a.rec) && a.state == stateAwaitAppr && a.pending != nil {
			a.emit(approvalEventPayload(a.hostID(), a.id, a.pending.id, a.pending.tool, a.pending.args, a.pending.meta))
		}
	case queueSendNowMsg:
		a.onQueueSendNow(m)
	case queueCancelSendMsg:
		a.onQueueCancelSend(m)
	case queueInterruptNowMsg:
		a.onQueueInterruptNow(m)
	case editApplyMsg:
		m.Reply <- a.onEditApply(m)
	case compactNowMsg:
		a.onCompactNow()
	case slashReplyMsg:
		a.onSlashReply(m)
	case markSeenMsg:
		a.onMarkSeen(m)
	case clearAppSessionMsg:
		m.Reply <- a.onClearAppSession(m)
	case jailMsg:
		if killed, msg := a.isKilledChild(); killed {
			a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": msg})
			a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec)})
			break
		}
		a.touch()
		prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
		targetAccess := strings.ToLower(strings.TrimSpace(m.Access))
		switch targetAccess {
		case "auto", "ask", "full":
		default:
			if m.Jail {
				targetAccess = "auto"
			} else {
				targetAccess = "full"
			}
		}
		if isAppBuilderRecord(a.rec) && targetAccess == "full" {
			targetAccess = "auto"
		}
		jailed := targetAccess != "full"
		a.jailed = jailed
		a.rec.Jailed = jailed
		a.rec.Options = normalizedOptions(SessionOptions{
			Effort: a.rec.Options.Effort,
			Mode:   a.rec.Options.Mode,
			Access: targetAccess,
		})
		opts := a.rec.Options
		a.rec.UpdatedAt = time.Now().UnixMilli()
		a.saveOrAppend(walEvent{Type: walTypeOptions, Options: &opts})
		a.saveOrAppend(walEvent{Type: walTypeMeta, Jailed: &jailed})
		if a.persistErr != nil {
			break
		}
		a.pingChange()
		if targetAccess != prevAccess {
			a.propagateAccessToChildrenLocked(targetAccess, jailed)
		}
		metaChanged := a.reEvaluatePendingApprovalLocked()
		if a.state == stateAwaitAppr && a.pending != nil && a.pending.meta != nil {
			if a.pending.meta.AccessMode != targetAccess {
				a.pending.meta.AccessMode = targetAccess
				metaChanged = true
			}
		}
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
		if metaChanged && isChildSession(a.rec) && a.state == stateAwaitAppr && a.pending != nil {
			a.emit(approvalEventPayload(a.hostID(), a.id, a.pending.id, a.pending.tool, a.pending.args, a.pending.meta))
		}
		a.emit(map[string]any{"type": "notice", "hostId": a.hostID(), "sessionId": a.id, "message": accessModeNotice(targetAccess, m.Command)})
	case attachUploadMsg:
		m.Reply <- a.onAttachUpload(m)
	case workerTitleMsg:
		if a.closing || a.state == stateOrphaned || (m.gen != 0 && m.gen > a.gen) {
			break
		}
		a.autoTitleInFlight = false
		if a.rec.Title == m.original && needsAutoTitle(a.rec) {
			if m.firstText != "" {
				if curFirst := firstUserText(a.rec); curFirst != "" && curFirst != m.firstText {
					break
				}
			}
			title := sanitizeGeneratedTitle(m.title)
			if title == "" || isTitleRefusal(title) {
				title = fallbackTitle(firstUserText(a.rec))
			}
			if title == "" || isTitleRefusal(title) {
				break
			}
			a.rec.Title = title
			a.rec.TitleSource = "generated"
			a.rec.UpdatedAt = time.Now().UnixMilli()
			a.saveOrAppend(walEvent{Type: walTypeTitle, Title: title, TitleSource: "generated"})
			if a.search != nil {
				_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
			}
			a.pingChange()
			a.emit(map[string]any{"type": "session_renamed", "hostId": a.hostID(), "sessionId": a.id, "title": title, "auto": true})
		}
	case tickFlushMsg:
		if a.wal != nil {
			_ = a.wal.flush()
		}
	case workerHeartbeatMsg:
		if m.gen == a.gen {
			a.touch()
		}
	case workerWaitMsg:
		// V2-001: declare/clear an expected blocking window. Stamped with
		// the turn generation — a stale worker cannot extend a new turn.
		// Both declaring and clearing a wait prove active worker progress:
		// refreshing lastProgress prevents a long healthy wait (>2*tuneWatchEvery)
		// from immediately tripping watchdog_stale the instant it clears.
		if m.gen == a.gen {
			a.touch()
			if m.until > time.Now().UnixMilli() {
				a.waitOp, a.waitUntil = m.op, m.until
			} else {
				a.waitOp, a.waitUntil = "", 0
			}
		}
	case workerLiveMsg:
		// V2-004: the live turn overlay (tool starts/progress, thinking) is
		// actor-owned so a reconnect snapshot can restore it.
		if m.gen == a.gen {
			a.live = m.live
			a.pingSwarmLeaseProgress()
		}
	case workerFinishedMsg:
		a.onWorkerFinished(m)
	}
}

// handleControl returns true when the actor must terminate.
func (a *sessionActor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case cancelTurnMsg:
		a.doCancel(m.Reason)
	case watchdogPingMsg:
		depth := len(a.inbox)
		a.residentBytes = estimateResidentBytes(a.rec)
		m.Reply <- watchdogReport{Alive: true, LastProgress: a.lastProgress, State: a.state, QueueDepth: depth, ResidentBytes: a.residentBytes, WaitOp: a.waitOp, WaitUntil: a.waitUntil}
	case passivateMsg:
		ok := a.state == stateIdle && a.persistErr == nil && len(a.inbox) == 0 && !a.hasGoalInProgress()
		if ok {
			a.doPassivate()
			ok = a.persistErr == nil
		}
		if m.Reply != nil {
			m.Reply <- ok
		}
		return ok
	case shutdownMsg:
		a.doShutdown()
		return true
	case stateTimeoutMsg:
		a.onStateTimeout(m)
	case convertResponseMsg:
		a.onConvertResponse(m)
	}
	return false
}

// hostID reads the supervisor config nil-safely (tests may leave supCfg empty).
func (a *sessionActor) hostID() string {
	if a == nil || a.supCfg == nil {
		return ""
	}
	if cfg := a.supCfg.load(); cfg != nil {
		return cfg.HostID
	}
	return ""
}

func (a *sessionActor) resolveMidTurnDelivery(raw string) string {
	if strings.TrimSpace(raw) != "" {
		return normalizeDelivery(raw)
	}
	if a != nil && a.supCfg != nil {
		if cfg := a.supCfg.load(); cfg != nil {
			return normalizeDelivery(cfg.Settings.MidTurnSend)
		}
	}
	return deliveryQueue
}

func (a *sessionActor) isKilledChild() (bool, string) {
	if a == nil || a.rec == nil {
		return false, ""
	}
	if a.rec.SessionKind == SessionKindSwarmWorker && a.swarms != nil && a.swarms.IsWorkerKilled(a.rec.SwarmID, a.id) {
		return true, "This swarm worker has been killed and is read-only"
	}
	if a.rec.SessionKind == SessionKindSubagent && (a.rec.SubagentKilled || (a.subagents != nil && a.subagents.IsKilled(a.id))) {
		return true, "This subagent has been killed and is read-only"
	}
	return false, ""
}

func stampChildApprovalProvenance(m map[string]any, rec *SessionRecord) {
	if m == nil || !isChildSession(rec) {
		return
	}
	rootSID := rec.RootSessionID
	if rootSID == "" {
		rootSID = rec.ParentSessionID
	}
	agentName := rec.AgentName
	if agentName == "" {
		agentName = rec.Title
	}
	agentRole := rec.AgentRole
	if agentRole == "" {
		agentRole = "general"
	}
	source := "subagent"
	if rec.SessionKind == SessionKindSwarmWorker {
		source = "swarm"
	}
	m["sessionId"] = rec.ID
	m["parentSessionId"] = rec.ParentSessionID
	m["rootSessionId"] = rootSID
	m["sessionKind"] = rec.SessionKind
	m["agentName"] = agentName
	m["agentRole"] = agentRole
	m["source"] = source
	if rec.SwarmID != "" {
		m["swarmId"] = rec.SwarmID
	}
}

func (a *sessionActor) emit(ev any) {
	a.prepareTranscriptEvent(ev)
	if a.wsSend == nil {
		return
	}
	if m, ok := ev.(map[string]any); ok {
		if hid, _ := m["hostId"].(string); hid == "" {
			if h := a.hostID(); h != "" {
				m["hostId"] = h
			}
		}
		evType, _ := m["type"].(string)
		forwardToParent, _ := m["forwardToParent"].(bool)
		delete(m, "forwardToParent")
		if evType == "session_data" && isChildSession(a.rec) {
			if sess, ok := m["session"].(map[string]any); ok && sess != nil {
				if a.rec.SessionKind == SessionKindSwarmWorker && a.swarms != nil && a.swarms.IsWorkerKilled(a.rec.SwarmID, a.id) {
					sess["swarmKilled"] = true
				}
				if a.rec.SessionKind == SessionKindSubagent && (a.rec.SubagentKilled || (a.subagents != nil && a.subagents.IsKilled(a.id))) {
					sess["subagentKilled"] = true
				}
			}
		}
		if isChildSession(a.rec) {
			rootSID := a.rec.RootSessionID
			if rootSID == "" {
				rootSID = a.rec.ParentSessionID
			}
			switch evType {
			case "tool_approval_request":
				stampChildApprovalProvenance(m, a.rec)
				a.wsSend(ev)
				return
			case "approval_resolved", "secrets_unlock_required", "secrets_unlock_resolved":
				m["parentSessionId"] = a.rec.ParentSessionID
				m["rootSessionId"] = rootSID
				m["sessionKind"] = a.rec.SessionKind
				if a.rec.SwarmID != "" {
					m["swarmId"] = a.rec.SwarmID
				}
				a.wsSend(ev)
				return
			case "system_notice":
				if forwardToParent {
					m["parentSessionId"] = a.rec.ParentSessionID
					m["rootSessionId"] = rootSID
					m["sessionKind"] = a.rec.SessionKind
					if a.rec.SwarmID != "" {
						m["swarmId"] = a.rec.SwarmID
					}
					if a.rec.AgentName != "" {
						m["agentName"] = a.rec.AgentName
					}
					if a.rec.AgentRole != "" {
						m["agentRole"] = a.rec.AgentRole
					}
					a.wsSend(ev)
					return
				}
				if a.ws == nil || !a.ws.IsSubscribed(a.id) {
					return
				}
				m["parentSessionId"] = a.rec.ParentSessionID
				m["rootSessionId"] = rootSID
				m["sessionKind"] = a.rec.SessionKind
			default:
				if a.ws == nil || !a.ws.IsSubscribed(a.id) {
					return
				}
				m["parentSessionId"] = a.rec.ParentSessionID
				m["rootSessionId"] = rootSID
				m["sessionKind"] = a.rec.SessionKind
			}
		}
	}
	a.wsSend(ev)
}

func (a *sessionActor) sessionDataPayload() map[string]any {
	p := stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec)
	for k, v := range a.clientOverlay() {
		p[k] = v
	}
	return p
}

func (a *sessionActor) pingChange() {
	if isChildSession(a.rec) {
		return
	}
	if a.onEvent != nil {
		a.onEvent("sessions")
	}
}

func isUserCancelReason(reason string) bool {
	switch reason {
	case "user", "interrupt_and_send", "discard_and_resend", "fork_and_resend", "swarm_stopped":
		return true
	default:
		return false
	}
}

func (a *sessionActor) markUserSeen() bool {
	if a.rec == nil || (a.rec.SeenSeq >= a.rec.AttentionSeq && a.rec.AttentionKind == "") {
		return false
	}
	a.rec.SeenSeq = a.rec.AttentionSeq
	a.rec.AttentionKind = ""
	return true
}

func (a *sessionActor) resolveMidTurnAttention() {
	if a.rec == nil {
		return
	}
	if a.rec.AttentionSeq > a.rec.SeenSeq && (a.rec.AttentionKind == "approval" || a.rec.AttentionKind == "question") {
		a.rec.SeenSeq = a.rec.AttentionSeq
		a.rec.AttentionKind = ""
		_ = a.saveOrAppend(walEvent{Type: walTypeMeta})
		a.pingChange()
	}
}

func (a *sessionActor) onMarkSeen(m markSeenMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil {
		return
	}
	target := a.rec.AttentionSeq
	if m.Seq > 0 && m.Seq < target {
		target = m.Seq
	}
	if target <= a.rec.SeenSeq {
		return
	}
	prevSeen, prevKind := a.rec.SeenSeq, a.rec.AttentionKind
	a.rec.SeenSeq = target
	if a.rec.SeenSeq >= a.rec.AttentionSeq {
		a.rec.AttentionKind = ""
	}
	var err error
	if a.wal != nil {
		attSeq, seen, kind := a.rec.AttentionSeq, a.rec.SeenSeq, a.rec.AttentionKind
		err = appendWALEvent(a.wal, walEvent{
			Type: walTypeMeta, AttentionSeq: &attSeq, SeenSeq: &seen, AttentionKind: &kind, noTouchUpdatedAt: true,
		})
	} else {
		err = a.store.rewriteMetaOnly(a.id, recordMeta(a.rec))
	}
	if err != nil {
		a.rec.SeenSeq, a.rec.AttentionKind = prevSeen, prevKind
		a.storageError(err)
		return
	}
	trace("actor.attention", map[string]any{"sid": a.id, "op": "mark_seen", "attentionSeq": a.rec.AttentionSeq, "seenSeq": a.rec.SeenSeq, "attentionKind": a.rec.AttentionKind})
	a.pingChange()
}

// ---- prompts & queue ----

func (a *sessionActor) notifyChildModelChanged(model string) {
	if model == "" || a.rec == nil || !isChildSession(a.rec) {
		return
	}
	if a.rec.SessionKind == SessionKindSubagent && a.subagents != nil {
		a.subagents.OnChildModelChanged(a.id, model)
	}
	if a.rec.SessionKind == SessionKindSwarmWorker && a.swarms != nil {
		a.swarms.OnWorkerModelChanged(a.rec.SwarmID, a.id, model)
	}
}

func (a *sessionActor) onUserPrompt(m userPromptMsg) {
	if a.closing || a.persistErr != nil {
		m.Reply <- promptResult{Error: "Session storage is unavailable; retry after recovery"}
		return
	}
	if killed, msg := a.isKilledChild(); killed {
		m.Reply <- promptResult{Error: msg}
		return
	}
	a.touch()
	if a.state == stateOrphaned {
		// F3 recovery: a fresh prompt un-quarantines (new turn, new gen,
		// stuck worker's gen is stale so its late finish is ignored).
		a.rec.Status = "idle"
		a.setState(stateIdle)
		a.pingChange()
	}
	if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ || a.state == stateCancel {
		if len(a.rec.Queue) >= maxQueueItems {
			m.Reply <- promptResult{Error: "queue_full"}
			return
		}
		if err := validateAttachmentIDs(a.rec, m.AttachmentIDs); err != nil {
			m.Reply <- promptResult{Error: err.Error()}
			return
		}
		delivery := a.resolveMidTurnDelivery(m.MidTurnDelivery)
		previous := cloneQueueSlice(a.rec.Queue)
		prevSeen, prevKind := a.rec.SeenSeq, a.rec.AttentionKind
		seenChanged := a.markUserSeen()
		if delivery == deliveryInterrupt {
			demoteInterruptToSteer(a.rec.Queue)
		}
		seq := nextQueueSeq(a.rec.Queue)
		a.rec.Queue = append(a.rec.Queue, QueuedMessage{
			ID:            randomID8(),
			Text:          m.Text,
			AttachmentIDs: append([]string(nil), m.AttachmentIDs...),
			Model:         m.Model,
			YOLO:          m.YOLO,
			Options:       cloneQueuedOptions(m.Options),
			CreatedAt:     time.Now().UnixMilli(),
			Delivery:      delivery,
			Seq:           seq,
		})
		sortQueueByDelivery(a.rec.Queue)
		if err := a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: a.rec.Queue}); err != nil {
			a.rec.Queue = previous
			a.rec.SeenSeq, a.rec.AttentionKind = prevSeen, prevKind
			m.Reply <- promptResult{Error: err.Error()}
			return
		}
		if m.SwarmLeaseEpoch > 0 && m.SwarmLeaseEpoch > a.activeSwarmLease {
			a.activeSwarmLease = m.SwarmLeaseEpoch
		}
		if seenChanged && a.wal != nil {
			_ = a.saveOrAppend(walEvent{Type: walTypeMeta})
		}
		a.pingChange()
		a.emit(map[string]any{"type": "session_queue", "hostId": a.hostID(), "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
		if delivery == deliveryInterrupt {
			if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
				a.doCancel("interrupt_and_send")
			}
			m.Reply <- promptResult{Accepted: true, Queued: true, Delivery: deliveryInterrupt, Interrupting: true}
			return
		}
		m.Reply <- promptResult{Accepted: true, Queued: true, Delivery: delivery}
		return
	}
	if a.state != stateIdle {
		m.Reply <- promptResult{Error: "Session storage is unavailable; retry after recovery"}
		return
	}
	if err := validateAttachmentIDs(a.rec, m.AttachmentIDs); err != nil {
		m.Reply <- promptResult{Error: err.Error()}
		return
	}
	// startTurn persists model/options with the accepted WAL header. Do not
	// perform redundant session replacements before admitting the prompt.
	// Instant provisional title (v1 startPrompt parity): sidebar feedback
	// before the LLM title lands.
	if t := instantTitle(m.Text); t != "" && needsAutoTitle(a.rec) && (a.rec.Title == "" || a.rec.Title == "New conversation") {
		a.rec.Title = t
		a.rec.TitleSource = "pending"
		if a.search != nil {
			_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, time.Now().UnixMilli())
		}
		a.emit(map[string]any{"type": "session_renamed", "hostId": a.hostID(), "sessionId": a.id, "title": t, "auto": true})
	}
	prevSeen, prevKind := a.rec.SeenSeq, a.rec.AttentionKind
	a.markUserSeen()
	promptText := m.Text
	if a.swarms != nil && !isChildSession(a.rec) {
		if notice := a.swarms.ConsumeRestartNotice(a.id); notice != "" {
			promptText = "<system-reminder>\n" + notice + "\n</system-reminder>\n\n" + promptText
		}
	}
	var turnMeta map[string]string
	if m.SwarmLeaseEpoch > 0 {
		turnMeta = map[string]string{
			"swarm_lease_epoch": fmt.Sprintf("%d", m.SwarmLeaseEpoch),
		}
		if m.SwarmID != "" {
			turnMeta["swarm_id"] = m.SwarmID
		}
	}
	if a.goalJudgeInFlight {
		a.cancelGoalOp()
	}
	a.applyTurnOptionsAndSyncChildren(m.YOLO, m.Options)
	if err := a.startTurnWithMetaOpts(promptText, m.AttachmentIDs, m.Model, turnMeta, false); err != nil {
		a.rec.SeenSeq, a.rec.AttentionKind = prevSeen, prevKind
		m.Reply <- promptResult{Error: err.Error()}
		return
	}
	m.Reply <- promptResult{Accepted: true}
}

func (a *sessionActor) onQueueOp(m queueOpMsg) {
	if killed, msg := a.isKilledChild(); killed {
		m.Reply <- queueOpResult{Error: msg}
		return
	}
	previous := cloneQueueSlice(a.rec.Queue)
	prevSeen, prevKind := a.rec.SeenSeq, a.rec.AttentionKind
	seenChanged := false
	addedInterrupt := false
	switch m.Op {
	case "add":
		if len(a.rec.Queue) >= maxQueueItems {
			m.Reply <- queueOpResult{Error: "queue_full"}
			return
		}
		// Validate like the direct prompt path: a queued item must never
		// carry attachment ids that do not belong to this conversation
		// (they would silently vanish at promote time).
		if err := validateAttachmentIDs(a.rec, m.AttachmentIDs); err != nil {
			m.Reply <- queueOpResult{Error: err.Error()}
			return
		}
		seenChanged = a.markUserSeen()
		delivery := normalizeDelivery(m.Delivery)
		if a.state != stateRunning && a.state != stateAwaitAppr && a.state != stateAwaitQ && a.state != stateCancel {
			delivery = deliveryQueue
		}
		if delivery == deliveryInterrupt {
			demoteInterruptToSteer(a.rec.Queue)
		}
		seq := nextQueueSeq(a.rec.Queue)
		a.rec.Queue = append(a.rec.Queue, QueuedMessage{
			ID:            randomID8(),
			Text:          m.Text,
			AttachmentIDs: append([]string(nil), m.AttachmentIDs...),
			Model:         m.Model,
			YOLO:          m.YOLO,
			Options:       cloneQueuedOptions(m.Options),
			CreatedAt:     time.Now().UnixMilli(),
			Delivery:      delivery,
			Seq:           seq,
		})
		sortQueueByDelivery(a.rec.Queue)
		addedInterrupt = delivery == deliveryInterrupt
	case "update":
		found := false
		for i, q := range a.rec.Queue {
			if q.ID == m.ID {
				if m.AttachmentIDs != nil {
					// Full-item update (the wire protocol always sends text +
					// attachments together): an empty text CLEARS the item.
					if err := validateAttachmentIDs(a.rec, m.AttachmentIDs); err != nil {
						m.Reply <- queueOpResult{Error: err.Error()}
						return
					}
					a.rec.Queue[i].AttachmentIDs = append([]string(nil), m.AttachmentIDs...)
				}
				a.rec.Queue[i].Text = m.Text
				if m.Model != "" {
					a.rec.Queue[i].Model = m.Model
				}
				if m.Options != nil {
					a.rec.Queue[i].Options = cloneQueuedOptions(m.Options)
				}
				found = true
				break
			}
		}
		if !found {
			m.Reply <- queueOpResult{Error: "not found"}
			return
		}
	case "remove":
		kept := make([]QueuedMessage, 0, len(a.rec.Queue))
		for _, q := range a.rec.Queue {
			if q.ID != m.ID {
				kept = append(kept, q)
			}
		}
		if len(kept) == 0 {
			a.rec.Queue = nil
		} else {
			a.rec.Queue = kept
		}
	case "reorder":
		a.rec.Queue = reorderQueueItems(a.rec.Queue, m.IDs)
	case "clear":
		var kept []QueuedMessage
		for _, q := range a.rec.Queue {
			if normalizeDelivery(q.Delivery) != deliveryQueue {
				kept = append(kept, q)
			}
		}
		a.rec.Queue = kept
	default:
		m.Reply <- queueOpResult{Error: "unknown op"}
		return
	}
	if err := a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: a.rec.Queue}); err != nil {
		a.rec.Queue = previous
		a.rec.SeenSeq, a.rec.AttentionKind = prevSeen, prevKind
		m.Reply <- queueOpResult{Error: err.Error()}
		return
	}
	if seenChanged && a.wal != nil {
		_ = a.saveOrAppend(walEvent{Type: walTypeMeta})
	}
	a.pingChange()
	if addedInterrupt && (a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ) {
		a.doCancel("interrupt_and_send")
	}
	m.Reply <- queueOpResult{Items: cloneQueueSlice(a.rec.Queue)}
}

// ---- turn lifecycle ----

func applyTurnOptionsAndAccess(rec *SessionRecord, actorJailed *bool, yolo bool, options *SessionOptions) {
	prevAccess := rec.Options.Access
	prevMode := rec.Options.Mode
	prevJailed := rec.Jailed
	if actorJailed != nil && *actorJailed {
		prevJailed = true
	}
	hasExplicitAccess := options != nil && strings.TrimSpace(options.Access) != ""
	if options != nil {
		nextOpts := normalizedOptions(*options)
		if isHarnessAssistantRecord(rec) {
			nextOpts.Mode = "agentic"
		} else if isAppBuilderRecord(rec) {
			nextOpts.Mode = "agentic"
			if nextOpts.Access == "full" {
				nextOpts.Access = "auto"
			}
		} else if prevMode != "" {
			nextOpts.Mode = canonicalSessionMode(prevMode)
		}
		rec.Options = nextOpts
	} else if isHarnessAssistantRecord(rec) || isAppBuilderRecord(rec) {
		rec.Options.Mode = "agentic"
	}
	if isHarnessAssistantRecord(rec) {
		ensureHarnessAssistantSkillLocked(rec)
	}
	if isAppBuilderRecord(rec) {
		ensureAppBuilderSkillLocked(rec)
	}
	if !hasExplicitAccess {
		if yolo && !isAppBuilderRecord(rec) {
			rec.Options.Access = "full"
		} else {
			rec.Options.Access = effectiveSessionAccess(prevAccess, prevJailed)
			if isAppBuilderRecord(rec) && rec.Options.Access == "full" {
				rec.Options.Access = "auto"
			}
		}
	} else if isAppBuilderRecord(rec) && rec.Options.Access == "full" {
		rec.Options.Access = "auto"
	}
	jailed := rec.Options.Access == "ask" || rec.Options.Access == "auto"
	rec.Jailed = jailed
	if actorJailed != nil {
		*actorJailed = jailed
	}
}

func (a *sessionActor) applyTurnOptionsAndSyncChildren(yolo bool, options *SessionOptions) {
	prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	applyTurnOptionsAndAccess(a.rec, &a.jailed, yolo, options)
	nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	if nextAccess != prevAccess {
		a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
	}
}

func (a *sessionActor) startTurn(prompt string, attachmentIDs []string, model string, yolo bool, options *SessionOptions) error {
	a.applyTurnOptionsAndSyncChildren(yolo, options)
	return a.startTurnWithMetaOpts(prompt, attachmentIDs, model, nil, false)
}

func (a *sessionActor) startQueuedTurn(item QueuedMessage) error {
	return a.startQueuedTurnWithLease(item, 0)
}

func (a *sessionActor) startQueuedTurnWithLease(item QueuedMessage, swarmLease int64) error {
	a.applyTurnOptionsAndSyncChildren(item.YOLO, item.Options)
	var meta map[string]string
	if swarmLease > 0 {
		meta = map[string]string{
			"swarm_lease_epoch": fmt.Sprintf("%d", swarmLease),
		}
		if a.rec != nil && a.rec.SwarmID != "" {
			meta["swarm_id"] = a.rec.SwarmID
		}
	}
	return a.startTurnWithMetaOpts(item.Text, item.AttachmentIDs, item.Model, meta, true)
}

// startTurnWithMeta seeds the opening user message with extra meta (used by
// background wake-up turns for background_delivery). Refuses when not idle:
// callers racing a fresh user turn fold the notice as late-result instead.
func (a *sessionActor) startTurnWithMeta(prompt string, attachmentIDs []string, model string, meta map[string]string) error {
	return a.startTurnWithMetaOpts(prompt, attachmentIDs, model, meta, false)
}

func (a *sessionActor) startTurnWithMetaOpts(prompt string, attachmentIDs []string, model string, meta map[string]string, emitQueue bool) error {
	if killed, msg := a.isKilledChild(); killed {
		return fmt.Errorf("%s", msg)
	}
	if a.state != stateIdle || a.persistErr != nil || a.closing {
		return fmt.Errorf("session is busy or cannot persist")
	}
	if !a.store.v2.HasV2Session(a.id) && !a.store.v2.HasLegacySession(a.id) {
		if err := a.store.saveSessionSync(a.rec); err != nil {
			a.storageError(err)
			return err
		}
	}
	previous := *a.rec
	a.gen++
	if model != "" {
		a.rec.Model = model
	}
	a.rec.TurnSeq++
	a.rec.Status = "running"
	a.rec.Turn = &TurnActivity{StartedAt: time.Now().UnixMilli(), Status: "running"}
	a.rec.UpdatedAt = time.Now().UnixMilli()
	h := &walHeader{TurnIndex: a.rec.TurnSeq, StartedAt: a.rec.Turn.StartedAt, Model: a.rec.Model, Prompt: prompt, AttachmentIDs: attachmentIDs, PromptMeta: meta}
	wal, err := a.store.openWAL(a.id, h)
	if err != nil {
		*a.rec = previous
		a.storageError(err)
		return err
	}
	a.wal = wal
	a.cancelReason = ""
	// Persist turn configuration and queue consumption with the header. A
	// crash before the opening message must retain enough to resume once.
	attSeq, seenSeq, attKind := a.rec.AttentionSeq, a.rec.SeenSeq, a.rec.AttentionKind
	jailed := a.rec.Jailed
	for _, ev := range []walEvent{
		{Type: walTypeOptions, Options: &a.rec.Options},
		{Type: walTypeQueue, Queue: a.rec.Queue},
		{Type: walTypeTitle, Title: a.rec.Title, TitleSource: a.rec.TitleSource},
		{Type: walTypeMeta, Jailed: &jailed, AttentionSeq: &attSeq, SeenSeq: &seenSeq, AttentionKind: &attKind},
	} {
		if err := appendWALEvent(a.wal, ev); err != nil {
			a.storageError(err)
			a.setState(statePersist)
			a.finishOK = false
			return err
		}
	}
	// NOTE (v1 parity): the actor does NOT seed the user message here.
	// The worker's agent.PromptWithMeta appends it (fires OnMessageAppended
	// → walAppendMsg → record + WAL). Seeding here AND in the agent would
	// duplicate the user turn (caught by live E2E: 2× user + 1× assistant).
	_ = meta
	a.setState(stateRunning)
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.workerDone = make(chan struct{})
	// Race discipline: snapshot on-loop (snapshotTurn copies act.* while
	// we own this goroutine). The goroutine below captures ONLY values —
	// the pre-split code closed over `a` and raced with the loop's next
	// mutation (caught by -race in TestQuarantinePath).
	gen := a.gen
	snap, env := snapshotTurn(a, gen, prompt, meta)
	a.lastTurnCompact = snap.compact
	if !snap.compact && !isChildSession(a.rec) {
		var initParts []string
		if a.goalInitReminder != "" {
			initParts = append(initParts, a.goalInitReminder)
			a.goalInitReminder = ""
		}
		if meta["goal_delivery"] != "wrap_up" && a.hasActiveGoal() {
			if pendingRem := a.consumePendingGoalReminders(); pendingRem != "" {
				initParts = append(initParts, pendingRem)
			}
		} else if !a.hasActiveGoal() {
			a.goalPendingReminders = nil
		}
		if len(initParts) > 0 {
			snap.goalInitReminder = strings.Join(initParts, "\n\n")
		}
	}
	a.pendingContext = nil // Already included in the new worker history.
	a.workerInStep = false
	snap.attachIDs = append([]string(nil), attachmentIDs...)
	// Publish running status (and updated queue when launching a queued item)
	// BEFORE spawning the worker goroutine so any observer synchronized on
	// worker start sees the transition events already emitted.
	a.pingChange()
	// Foreground contract (v1 parity): running status so the UI flips to
	// Stop immediately, not only when the first delta arrives.
	hostID := a.hostID()
	a.emit(map[string]any{
		"type": "session_status", "hostId": hostID, "sessionId": a.id,
		"status": "running", "turn": map[string]any{"startedAt": a.rec.Turn.StartedAt, "status": "running"},
	})
	if emitQueue {
		a.emit(map[string]any{"type": "session_queue", "hostId": hostID, "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
	}
	if model != "" && model != previous.Model {
		a.notifyChildModelChanged(model)
	}
	a.activeSwarmLease = parseSwarmLeaseEpoch(meta)
	a.lastSwarmLeasePing = time.Now().UnixMilli()
	if isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent {
		a.subagents.OnChildTurnStarted(a.id)
	}
	if a.swarms != nil {
		if a.rec.SessionKind == SessionKindSwarmWorker {
			a.swarms.OnMemberTurnStarted(a.rec.SwarmID, a.id, a.activeSwarmLease)
		} else if a.swarms.getActor(a.id) != nil {
			a.swarms.OnMemberTurnStarted(a.id, a.id, a.activeSwarmLease)
		}
	}
	if isAppBuilderRecord(a.rec) && a.rec.AppID != "" && a.appsSup != nil {
		// Transition a draft app into Focused Build Stage immediately on first turn.
		a.appsSup.MarkBuilding(a.rec.AppID, apps.BuildStageManifest, "Understanding your request...")
	}
	startFn := a.startWorker
	workerDone := a.workerDone
	go func() {
		defer close(workerDone)
		startFn(snap, env, ctx)
	}()
	return nil
}

// onClearAppSession clears only conversation history/turns/compaction/balloons/
// todos of an app_builder session while keeping the session identity, AppID,
// CWD, locked app_builder skill, options, model, and all app files untouched.
func (a *sessionActor) onClearAppSession(m clearAppSessionMsg) error {
	if a.closing || a.rec == nil {
		return fmt.Errorf("session unavailable")
	}
	if !isAppBuilderRecord(a.rec) {
		return fmt.Errorf("session is not an app builder session")
	}
	if m.AppID != "" && a.rec.AppID != "" && m.AppID != a.rec.AppID {
		return fmt.Errorf("session does not belong to app %s", m.AppID)
	}
	if a.state != stateIdle && a.state != stateOrphaned {
		return fmt.Errorf("session is busy")
	}
	a.touch()
	a.clearPending()
	hadGoal := a.rec.Goal != nil
	a.clearGoalTimers()
	a.cancelGoalOp()
	a.goalPendingAct = nil
	a.goalPendingWrapUp = false
	a.goalInWrapUpTurn = false
	a.goalInitReminder = ""
	a.goalPendingReminders = nil
	if a.bg != nil {
		bgTimeout := 2 * time.Second
		reply := make(chan any, 1)
		select {
		case a.bg.inbox <- Envelope{Payload: bgJobsOfMsg{SessionID: a.id, Reply: reply}}:
			select {
			case r := <-reply:
				if ids, ok := r.([]string); ok {
					for _, jid := range ids {
						creply := make(chan any, 1)
						select {
						case a.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: jid, By: "model", Reply: creply}}:
							select {
							case <-creply:
							case <-time.After(bgTimeout):
							}
						case <-time.After(bgTimeout):
						}
					}
				}
			case <-time.After(bgTimeout):
			}
		case <-time.After(bgTimeout):
		}
		select {
		case a.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: a.id}}:
		case <-time.After(bgTimeout):
		}
		a.bg.PurgeSessionBookkeeping(a.id)
	}
	_ = os.RemoveAll(filepath.Join(a.store.sessionsDir(), a.id, "attachments"))
	if a.wal != nil {
		_ = a.wal.close()
		a.wal = nil
	}
	_ = os.Remove(a.store.walPath(a.id))

	a.rec.Messages = nil
	a.rec.Attachments = nil
	a.rec.Widgets = nil
	a.rec.Goal = nil
	a.rec.Compaction = nil
	a.rec.Turn = nil
	a.rec.TurnSeq = 0
	a.rec.FileBalloons = nil
	a.rec.Todos = nil
	a.rec.TodosOpen = nil
	a.rec.Queue = nil
	a.rec.Usage = provider.Usage{}
	a.rec.Context = nil
	a.rec.BgTasks = nil
	a.rec.LastDate = ""
	a.rec.LastMode = ""
	a.rec.LastModel = ""
	a.rec.ApprovalDeadlineUnix = 0
	a.rec.AttentionSeq = 0
	a.rec.SeenSeq = 0
	a.rec.AttentionKind = ""
	a.rec.Status = "idle"
	a.rec.HotBaseTurn = 0
	a.rec.HotBaseMsgIdx = 0
	a.rec.TotalTurns = 0
	a.rec.TotalMsgs = 0
	a.rec.UpdatedAt = time.Now().UnixMilli()
	ensureAppBuilderSkillLocked(a.rec)

	a.transcript = transcriptState{}
	a.skillEpoch = SkillEpochState{}
	a.seenNestedAgents = nil
	a.seenPathRules = nil
	a.knownReadFiles = nil
	a.knownWrittenFiles = nil
	a.readLedger = nil
	a.cacheBaseline = core.CacheBaseline{}
	a.pendingContext = nil
	a.deferredNotices = nil
	a.pendingBalloon = nil
	a.liveIncoming = nil
	a.live = nil
	a.lastTurnErr = ""
	a.lastTurnErrKind = ""
	a.persistErr = nil
	a.setState(stateIdle)

	if a.store.v2.HasV2Session(a.id) {
		if err := a.store.v2.TruncateAfterMsg(a.id, 0); err != nil {
			a.storageError(err)
			return err
		}
		if err := a.store.writeMetaV2(a.id, recordMeta(a.rec)); err != nil {
			a.storageError(err)
			return err
		}
	} else {
		if err := a.store.saveSessionSync(a.rec); err != nil {
			a.storageError(err)
			return err
		}
	}
	clearSessionDebug(a.id)
	if a.search != nil {
		_ = a.search.TruncateSessionFromTurn(a.id, 0)
		_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
	}
	if hadGoal {
		a.emit(map[string]any{
			"type":      "goal_updated",
			"hostId":    a.hostID(),
			"sessionId": a.id,
			"goal":      nil,
		})
	}
	a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
	a.settleAppBuilderIfIdle(false, "user", "")
	a.pingChange()
	return nil
}

// defaultStartWorker runs the real agent turn (values only — the snapshot
// ran on-loop in startTurnWithMeta, so this never touches the actor).
func defaultStartWorker(snap workerSnapshot, env workerEnv, ctx context.Context) {
	runTurnWorker(ctx, env, snap)
}

// hookMsg runs fn (or fnActor) on the actor goroutine. Production use: none;
// tests use it to inspect or drive actor state deterministically without races.
type hookMsg struct {
	fn      func()
	fnActor func(*sessionActor)
}

// workerHeartbeatMsg proves the worker is alive and making progress.
// Sent periodically by the turn loop (stream deltas, tool events); the
// actor only touches lastProgress. Never triggers any state change.
type workerHeartbeatMsg struct {
	gen int
}

// workerWaitMsg declares an EXPECTED blocking wait (provider request incl.
// retry backoff, foreground tool execution) with its own deadline (V2-001).
// While a declared wait is live the watchdog must not infer failure from
// missing progress events; past the deadline the normal stale rule applies.
// until <= now clears the declaration (operation finished).
type workerWaitMsg struct {
	gen   int
	op    string
	until int64 // unix milli
}

// workerLiveMsg carries the compact live turn overlay (V2-004) from the
// worker to the actor so reconnect snapshots can restore tool progress,
// tool start times and thinking time without replaying deltas.
type workerLiveMsg struct {
	gen  int
	live *liveSnapshot
}

// workerFinishedMsg is sent by the worker when it exits.
type workerFinishedMsg struct {
	gen               int
	cancelled         bool
	err               string
	errKind           string
	skillEpoch        *SkillEpochState
	seenNestedAgents  []string
	seenPathRules     []string
	knownReadFiles    []string
	knownWrittenFiles []string
	hasReadLedger     bool
	readLedger        []tools.ReadLedgerEntry
	hasCacheBaseline  bool
	cacheBaseline     core.CacheBaseline
	goalCrashLockout  *goalCrashLockoutInfo
}

func (a *sessionActor) onWorkerFinished(m workerFinishedMsg) {
	if m.gen != a.gen {
		return // stale worker
	}
	if a.state == stateOrphaned {
		return // quarantined: the stuck worker's late exit changes nothing
	}
	a.pendingGoalCrashLockout = m.goalCrashLockout
	if m.skillEpoch != nil {
		a.skillEpoch = m.skillEpoch.Clone()
	}
	if len(m.seenNestedAgents) > 0 {
		a.seenNestedAgents = append([]string(nil), m.seenNestedAgents...)
	}
	if len(m.seenPathRules) > 0 {
		a.seenPathRules = append([]string(nil), m.seenPathRules...)
	}
	if len(m.knownReadFiles) > 0 {
		a.knownReadFiles = append([]string(nil), m.knownReadFiles...)
	}
	if len(m.knownWrittenFiles) > 0 {
		a.knownWrittenFiles = append([]string(nil), m.knownWrittenFiles...)
	}
	if m.hasReadLedger {
		a.readLedger = cloneReadLedgerEntries(m.readLedger)
	}
	if m.hasCacheBaseline {
		a.cacheBaseline = m.cacheBaseline
	}
	a.cancelRounds = 0
	a.lastTurnErr = m.err
	a.lastTurnErrKind = m.errKind
	if a.rec.Turn != nil {
		switch {
		case m.cancelled:
			a.rec.Turn.Status = "cancelled"
		case m.err != "":
			a.rec.Turn.Status = "failed"
		default:
			a.rec.Turn.Status = "completed"
		}
	}
	a.finishTurn(!m.cancelled && m.err == "")
}

// finishTurn commits (or retries) the WAL and promotes the queue head.
func msgType(p any) string { return fmt.Sprintf("%T", p) }

func (a *sessionActor) finishTurn(ok bool) {
	a.clearPending()
	a.waitOp, a.waitUntil = "", 0 // the turn's waits end with the turn
	a.live = nil                  // the turn's overlay ends with the turn
	// Turn-end skill rules (before any index math): once skills deactivate,
	// the daemon-owned turn markers reset, and the turn's use_skill
	// artifacts + skill notices leave the transcript BEFORE the commit
	// (skill bodies live only in the ephemeral <skill> prefix; nothing
	// activation-related is durable).
	a.endTurnSkills()
	a.pendingContext = nil // unconsumed notices are turn-scoped: drop them
	a.dropTurnScopedDeferredNotices()
	a.rec.Messages = stripSkillArtifactsWithCompactionAt(a.rec.Messages, a.rec.HotBaseMsgIdx, a.rec.TurnSeq, a.rec.Compaction)
	a.rec.TotalMsgs = a.rec.globalMsgCount()
	a.rec.TotalTurns = max(a.rec.TotalTurns, a.rec.TurnSeq)
	if a.rec.Compaction != nil && len(a.rec.Compaction.Blocks) > 0 && len(a.rec.Compaction.ActiveBlocks()) == 0 {
		a.rec.Compaction = nil
	}
	if a.cancel != nil {
		a.cancel = nil
	}
	if a.rec.Turn != nil {
		if a.rec.Turn.Status == "running" || a.rec.Turn.Status == "cancelling" {
			if ok {
				a.rec.Turn.Status = "completed"
			} else {
				a.rec.Turn.Status = "cancelled"
			}
		}
		if a.rec.Turn.EndedAt == 0 {
			a.rec.Turn.EndedAt = time.Now().UnixMilli()
		}
	}
	if a.pendingBalloon != nil {
		b := *a.pendingBalloon
		b.MessageIndex = a.rec.globalMsgCount()
		a.rec.FileBalloons = append(a.rec.FileBalloons, b)
		a.pendingBalloon = nil
	}
	a.liveIncoming = nil // the live preview is superseded by the committed balloon
	a.rec.Status = "idle"
	a.rec.ApprovalDeadlineUnix = 0
	a.finishOK = ok
	killedChild, _ := a.isKilledChild()
	if killedChild || a.cancelReason == "swarm_killed" || a.cancelReason == "subagent_killed" {
		a.rec.Queue = nil
		a.pendingResend = nil
	}
	willPromote := !a.closing && !killedChild && a.pendingResend == nil && len(a.rec.Queue) > 0 &&
		(ok || normalizeDelivery(a.rec.Queue[0].Delivery) == deliveryInterrupt)
	if !willPromote && demoteStagedQueueItems(a.rec.Queue) {
		sortQueueByDelivery(a.rec.Queue)
	}
	activeChildren, hasReplyAsk := a.hasActiveChildrenForTurnEnd()
	goalInProgress := !isChildSession(a.rec) && a.hasGoalInProgress()
	if a.state != statePersist {
		if willPromote {
			if a.cancelReason == "interrupt_and_send" {
				a.rec.SeenSeq = a.rec.AttentionSeq
				a.rec.AttentionKind = ""
			}
		} else if ok {
			if (!activeChildren || hasReplyAsk) && !goalInProgress {
				a.rec.AttentionSeq++
				a.rec.AttentionKind = "completed"
			}
		} else if isUserCancelReason(a.cancelReason) {
			a.rec.SeenSeq = a.rec.AttentionSeq
			a.rec.AttentionKind = ""
		} else if a.rec.Turn != nil && a.rec.Turn.Status == "failed" {
			a.rec.AttentionSeq++
			a.rec.AttentionKind = "error"
		} else {
			a.rec.AttentionSeq++
			a.rec.AttentionKind = "cancelled"
		}
	}
	if err := a.store.commitWAL(a.id, a.rec, a.wal); err != nil {
		a.storageError(err)
		a.setState(statePersist)
		return
	}
	if a.search != nil && a.rec.TurnSeq > 0 {
		a.indexCommittedTurn(a.rec.TurnSeq)
		_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
	}
	a.trimHotWindow()
	cancelReason := a.cancelReason
	turnErr := a.lastTurnErr
	turnErrKind := a.lastTurnErrKind
	swarmLease := a.activeSwarmLease
	a.cancelReason = ""
	a.lastTurnErr = ""
	a.lastTurnErrKind = ""
	a.activeSwarmLease = 0
	a.lastSwarmLeasePing = 0
	a.persistErr = nil
	a.wal = nil
	a.workerInStep = false
	a.setState(stateIdle)
	a.pingChange()
	// Foreground contract (v1 parity): completion snapshot first (closing
	// metadata + last two turns + history cursor — the client merges by id),
	// then session_status idle (drives the Stop button + turn notify).
	// turn_finished is kept for compat with v2-only listeners.
	snapshot := stampHarnessSessionPayload(completionPayload(a.rec), a.rec)
	hostID := a.hostID()
	if b := lastBalloon(a.rec); b != nil {
		a.emit(map[string]any{
			"type": "turn_file_changes", "hostId": hostID, "sessionId": a.id,
			"live": false, "balloon": fileBalloonPayload(*b),
		})
	}
	a.emit(map[string]any{"type": "session_data", "hostId": hostID, "session": snapshot})
	idleStatus := map[string]any{"type": "session_status", "hostId": hostID, "sessionId": a.id, "status": "idle"}
	if !isChildSession(a.rec) {
		idleStatus["activeChildren"] = activeChildren && !hasReplyAsk
	}
	if goalInProgress {
		idleStatus["goalActive"] = true
	}
	a.emit(idleStatus)
	a.emit(map[string]any{"type": "turn_finished", "hostId": hostID, "sessionId": a.id, "ok": ok})
	// discard&resend-family stash: the user OP is applied FIRST (the single
	// running→idle transition) — it is the user's latest intent and decides
	// the next turn. Applied before queue promotion: promoting first would
	// run the stash's destructive cut against the freshly promoted turn and
	// then lose the edit (the seeded start fails "session is busy").
	if op := a.pendingResend; op != nil {
		a.pendingResend = nil
		switch op.kind {
		case "discard_and_resend":
			a.applyDiscardAndResend(op.msg)
		case "fork_and_resend":
			a.applyForkAndResend(op.fork)
		}
	}
	// Promote queue head (only the finalizer promotes): a normally completed
	// turn promotes the head; a cancelled/aborted turn promotes ONLY when the
	// head is explicitly staged as "interrupt". Plain user Stop demotes all
	// staged items to "queue" so it never launches a new turn.
	shouldPromote := !killedChild && (ok || (len(a.rec.Queue) > 0 && normalizeDelivery(a.rec.Queue[0].Delivery) == deliveryInterrupt))
	if !a.closing && !killedChild && a.state == stateIdle && len(a.rec.Queue) > 0 && shouldPromote {
		head := a.rec.Queue[0]
		a.rec.Queue = a.rec.Queue[1:]
		if demoteInterruptToSteer(a.rec.Queue) {
			sortQueueByDelivery(a.rec.Queue)
		}
		if err := a.startQueuedTurnWithLease(head, swarmLease); err != nil {
			head.Delivery = deliveryQueue
			a.rec.Queue = append([]QueuedMessage{head}, a.rec.Queue...)
			demoteStagedQueueItems(a.rec.Queue)
			sortQueueByDelivery(a.rec.Queue)
			_ = a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: a.rec.Queue})
			a.pingChange()
			a.emit(map[string]any{"type": "session_queue", "hostId": hostID, "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
		}
	}
	a.drainDeferredNoticesOnTurnEnd(ok, killedChild)
	if isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent && a.state == stateIdle {
		childStatus := "done"
		if !ok {
			if (a.rec.Turn != nil && a.rec.Turn.Status == "failed") || turnErr != "" {
				childStatus = "error"
			} else {
				childStatus = "cancelled"
			}
		}
		summary := extractSubagentTurnSummary(a.rec)
		suppress := cancelReason == "parent_purged" || cancelReason == "subagent_killed" || cancelReason == "subagent_cancelled"
		a.subagents.OnChildTurnFinished(a.id, childStatus, summary, turnErr, suppress)
	}
	if a.swarms != nil && a.state == stateIdle {
		if a.rec.SessionKind == SessionKindSwarmWorker {
			a.swarms.OnMemberTurnFinished(a.rec.SwarmID, a.id, swarmLease, ok, cancelReason, turnErr, turnErrKind, "")
		} else if a.swarms.getActor(a.id) != nil {
			finalReply := ""
			if ok {
				finalReply = extractCoordinatorFinalReply(a.rec)
			}
			a.swarms.OnMemberTurnFinished(a.id, a.id, swarmLease, ok, cancelReason, turnErr, turnErrKind, finalReply)
		}
	}
	a.onGoalTurnFinished(ok, cancelReason, turnErr)
	allowAppSettle := !a.hasGoalInProgress() ||
		(!ok && !isUserCancelReason(cancelReason) && !a.goalPendingWrapUp && !a.goalInWrapUpTurn && !a.goalJudgeInFlight && a.goalPendingAct == nil)
	if !a.closing && isAppBuilderRecord(a.rec) && a.rec.AppID != "" && a.appsSup != nil && a.state == stateIdle && allowAppSettle {
		errMsg := turnErr
		if !ok && errMsg == "" && a.rec.Turn != nil && a.rec.Turn.Status == "failed" {
			errMsg = "build turn failed"
		}
		a.appsSup.OnBuilderTurnFinished(a.rec.AppID, ok, cancelReason, errMsg)
	}
}

func (a *sessionActor) cascadeUserStopToChildren() {
	if a == nil || a.rec == nil {
		return
	}
	sid := a.id
	if !isChildSession(a.rec) && a.swarms != nil {
		if a.swarms.getActor(sid) != nil {
			swarms := a.swarms
			go swarms.StopAllWorkersPreserveWorkspaces(context.Background(), sid, "user")
		}
	} else if a.rec.SessionKind == SessionKindSwarmWorker && a.swarms != nil && a.rec.SwarmID != "" {
		swarms := a.swarms
		swarmID := a.rec.SwarmID
		go swarms.StopWorkerHelpersPreserveWorkspaces(context.Background(), swarmID, sid, "user")
	}
	if a.subagents != nil {
		subagents := a.subagents
		go func() {
			subagents.DropParentOutbox(sid)
			subagents.CancelAllSubagents(context.Background(), sid, true)
			subagents.DropParentOutbox(sid)
		}()
	}
}

func (a *sessionActor) hasActiveChildrenForTurnEnd() (activeChildren bool, hasReplyAsk bool) {
	if a == nil || a.rec == nil || isChildSession(a.rec) {
		return false, false
	}
	if a.subagents != nil {
		if r := a.subagents.RollupForParent(a.id); r != nil && r.Running > 0 {
			activeChildren = true
		}
	}
	if a.swarms != nil {
		if r := a.swarms.RollupForCoordinator(a.id); r != nil && r.Active && r.Working > 0 {
			activeChildren = true
		}
	}
	if activeChildren && extractReplyAsk(extractCoordinatorFinalReply(a.rec)) != "" {
		hasReplyAsk = true
	}
	return activeChildren, hasReplyAsk
}

func (a *sessionActor) doCancel(reason string) {
	trace("actor.cancel", map[string]any{"sid": a.id, "reason": reason, "state": a.state, "gen": a.gen})
	a.waitOp, a.waitUntil = "", 0 // cancellation ends any declared wait
	if reason == "swarm_killed" || reason == "subagent_killed" {
		if reason == "subagent_killed" && a.rec != nil && !a.rec.SubagentKilled {
			a.rec.SubagentKilled = true
			if a.state != statePersist {
				killedTrue := true
				_ = a.saveOrAppend(walEvent{Type: walTypeMeta, SubagentKilled: &killedTrue})
				a.pingChange()
			}
		}
		if op := a.pendingResend; op != nil {
			a.pendingResend = nil
			errMsg := "This child session has been killed and is read-only"
			if reason == "swarm_killed" {
				errMsg = "This swarm worker has been killed and is read-only"
			} else if reason == "subagent_killed" {
				errMsg = "This subagent has been killed and is read-only"
			}
			switch op.kind {
			case "discard_and_resend":
				replyResend(op.msg.Reply, discardResendResult{Error: errMsg})
			case "fork_and_resend":
				replyForkResend(op.fork.Reply, forkResendResult{Error: errMsg})
			}
		}
		if len(a.rec.Queue) > 0 {
			a.rec.Queue = nil
			if a.state != statePersist {
				_ = a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: nil})
				a.pingChange()
			}
			a.emit(map[string]any{"type": "session_queue", "hostId": a.hostID(), "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
		}
	}
	if (reason == "user" || reason == "swarm_stopped") && a.state != statePersist && demoteStagedQueueItems(a.rec.Queue) {
		sortQueueByDelivery(a.rec.Queue)
		_ = a.saveOrAppend(walEvent{Type: walTypeQueue, Queue: a.rec.Queue})
		a.pingChange()
		a.emit(map[string]any{"type": "session_queue", "hostId": a.hostID(), "sessionId": a.id, "queue": queuePayload(a.rec.Queue)})
	}
	if reason == "user" {
		a.pauseGoalByHuman("user_cancel")
		a.cascadeUserStopToChildren()
	}
	if a.state == stateAwaitQ && a.pending != nil && a.pending.goalClarify != nil {
		qid := a.pending.id
		a.clearPending()
		a.setState(stateIdle)
		a.cancelReason = ""
		a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": qid})
		a.emit(map[string]any{"type": "session_status", "hostId": a.hostID(), "sessionId": a.id, "status": "idle"})
		a.settleAppBuilderIfIdle(false, reason, "")
		a.pingChange()
		return
	}
	if a.state == stateIdle || a.state == statePersist {
		if a.state == stateIdle && reason == "user" {
			a.settleAppBuilderIfIdle(false, reason, "")
		}
		if a.state == stateIdle && (reason == "subagent_killed" || reason == "swarm_killed") && a.rec != nil {
			a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec)})
		}
		return
	}
	if a.cancelReason == "" || isUserCancelReason(reason) {
		a.cancelReason = reason
	}
	if a.state == stateOrphaned {
		// Quarantined: the stuck worker is fenced (gen bump) and its
		// workerFinishedMsg is gen-dropped, so nothing will ever call
		// finishTurn. Finalize here (turn cancelled → idle): entering
		// stateCancel would wedge the session in "cancelling" forever and
		// silently lose the admitted cancel (V2-006).
		a.finishTurn(false)
		return
	}
	// F3: cancelling escalation. Each watchdog cancel bumps cancelRounds;
	// a fresh worker exit (finishTurn) resets it. Past the limit the worker
	// is declared stuck: quarantine instead of pinning the session forever.
	a.cancelRounds++
	// Wake blocked workers as stale so no worker hangs forever, and notify
	// connected clients so open approval/question cards dismiss immediately.
	emittedAppr := make(map[string]bool, len(a.approvalWaiters))
	for id, ch := range a.approvalWaiters {
		delete(a.approvalWaiters, id)
		emittedAppr[id] = true
		a.emit(map[string]any{"type": "approval_resolved", "sessionId": a.id, "callId": id, "approved": false})
		select {
		case ch <- approvalOutcome{stale: true}:
		default:
		}
	}
	emittedQ := make(map[string]bool, len(a.questionWaiters))
	for id, ch := range a.questionWaiters {
		delete(a.questionWaiters, id)
		emittedQ[id] = true
		a.emit(map[string]any{"type": "question_resolved", "sessionId": a.id, "questionId": id})
		select {
		case ch <- questionOutcome{stale: true}:
		default:
		}
	}
	for id, ch := range a.convertWaiters {
		delete(a.convertWaiters, id)
		a.emit(map[string]any{"type": "convert_resolved", "sessionId": a.id, "requestId": id})
		select {
		case ch <- convertOutcome{stale: true}:
		default:
		}
	}
	if a.pending != nil {
		switch a.pending.kind {
		case "approval":
			if !emittedAppr[a.pending.id] {
				a.emit(map[string]any{"type": "approval_resolved", "hostId": a.hostID(), "sessionId": a.id, "callId": a.pending.id, "approved": false, "decision": "deny"})
			}
		case "question":
			if !emittedQ[a.pending.id] {
				a.emit(map[string]any{"type": "question_resolved", "sessionId": a.id, "questionId": a.pending.id})
			}
		}
	}
	a.clearPending()
	if reason == "watchdog_quarantine" && a.cancelRounds >= maxCancelRounds {
		a.quarantine()
		return
	}
	if a.rec.Turn != nil {
		a.rec.Turn.Status = "cancelling"
	}
	if a.wal != nil {
		_ = appendWALEvent(a.wal, walEvent{Type: walTypeTurnState, TurnStatus: "cancelling"})
	}
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	// Worker exit funnels through workerFinishedMsg → finishTurn(cancelled).
	// If no worker is running (awaiting* with dead worker), finish directly.
	if a.workerDone == nil {
		a.finishTurn(false)
		return
	}
	wasCancelling := a.state == stateCancel
	a.setState(stateCancel)
	if !wasCancelling && a.rec.Turn != nil {
		a.pingChange()
		a.emit(map[string]any{
			"type": "session_status", "hostId": a.hostID(), "sessionId": a.id,
			"status": "running", "turn": map[string]any{"startedAt": a.rec.Turn.StartedAt, "status": "cancelling"},
		})
	}
	_ = reason
}

// ---- approval / question ----

// enterAwait moves the actor to awaiting* and arms the 15-min timer.
// The deadline is persisted so a respawn recomputes the remainder.
func (a *sessionActor) enterAwait(kind, id string, recommended [][]string) {
	now := time.Now().UnixMilli()
	deadline := now + int64(awaitTimeout/time.Millisecond)
	// Respawn clamp: a persisted deadline from before the crash
	// wins over a fresh 15-min window — a restart never extends the wait.
	if a.rec.ApprovalDeadlineUnix > 0 && a.rec.ApprovalDeadlineUnix < deadline {
		deadline = a.rec.ApprovalDeadlineUnix
	}
	a.rec.ApprovalDeadlineUnix = deadline
	if !(a.rec.AttentionSeq > a.rec.SeenSeq && a.rec.AttentionKind == kind) {
		a.rec.AttentionSeq++
		a.rec.AttentionKind = kind
	}
	a.saveOrAppend(walEvent{Type: walTypeMeta, UpdatedAt: now, ApprovalDeadlineUnix: deadline})
	a.pingChange()
	myID := id
	if myID == "" {
		myID = randomID8()
	}
	remaining := time.Duration(deadline - time.Now().UnixMilli())
	if remaining < 0 {
		remaining = 0
	}
	a.pending = &pendingAsk{id: myID, kind: kind, deadline: deadline, recommended: recommended}
	a.pending.timer = time.AfterFunc(remaining*time.Millisecond, func() {
		select {
		case a.inbox <- Envelope{Payload: stateTimeoutMsg{ID: myID}}:
		case <-a.done:
		}
	})
	if kind == "approval" {
		a.setState(stateAwaitAppr)
	} else {
		a.setState(stateAwaitQ)
	}
}

func (a *sessionActor) clearPending() {
	hadApproval := a.pending != nil && a.pending.kind == "approval"
	if a.pending != nil && a.pending.timer != nil {
		a.pending.timer.Stop()
	}
	a.pending = nil
	if a.rec.ApprovalDeadlineUnix != 0 {
		a.rec.ApprovalDeadlineUnix = 0
		if a.wal != nil {
			a.saveOrAppend(walEvent{Type: walTypeMeta, ClearApprovalDeadline: true})
		}
	}
	if hadApproval && isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent {
		a.subagents.OnChildApprovalState(a.id, false)
	}
	if hadApproval && a.swarms != nil && a.rec.SessionKind == SessionKindSwarmWorker {
		a.swarms.OnMemberApprovalState(a.rec.SwarmID, a.id, false)
	}
}

func (a *sessionActor) onApprovalResponse(m approvalResponseMsg) {
	if a.state != stateAwaitAppr || a.pending == nil || m.ID != a.pending.id {
		// Visible stale: without this line a 3am "approval stuck" debug
		// cannot tell stale-response from lost-waiter from dead-worker.
		cur := ""
		if a.pending != nil {
			cur = a.pending.id
		}
		trace("actor.approval.stale", map[string]any{"sid": a.id, "id": m.ID, "state": a.state, "pending": cur})
		return
	}
	a.touch()
	decision := strings.ToLower(strings.TrimSpace(m.Decision))
	var approved bool
	switch decision {
	case "once", "session", "always":
		approved = true
	case "deny":
		approved = false
	default:
		if !m.Approved {
			decision = "deny"
			approved = false
		} else if m.Always {
			decision = "always"
			approved = true
		} else {
			decision = "once"
			approved = true
		}
	}
	if approved && !a.pending.midExec && modeToolRestriction(a.rec.Options.Mode, a.pending.tool) != "" {
		approved = false
		decision = "deny"
	}

	grantErrMsg := ""
	// Live mid-turn re-check for MCP calls before honoring approval: closes
	// TOCTOU if the server/plugin was disabled or workspace trust was revoked /
	// .indirect/ files changed while the approval card was open.
	if approved && !a.pending.midExec && skills.IsMCPTool(a.pending.tool) {
		if _, _, liveErr := a.resolveMCPCallTarget(a.pending.tool, a.pending.args, a.pending.mcpBinding); liveErr != nil {
			approved = false
			decision = "deny"
			grantErrMsg = liveErr.Error()
		}
	}

	pendingMeta := a.pending.meta
	if approved {
		sensitiveReadPol, shellPipePol := a.guardPolicies()
		effectiveRules := a.effectivePermissionRules()
		effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
		if pendingMeta != nil {
			if denyReason, _, _ := midExecGuardStatus(pendingMeta, a.rec.CWD, sensitiveReadPol, shellPipePol); denyReason != "" {
				approved = false
				decision = "deny"
				grantErrMsg = denyReason
			} else if a.pending.midExec {
				if effRule, r := tools.MatchRules(effectiveRules, pendingMeta.Capability, pendingMeta.Target, a.rec.CWD); effRule == "deny" {
					approved = false
					decision = "deny"
					grantErrMsg = fmt.Sprintf("Permission denied by rule %q", r.Pattern)
				}
			}
		}
		// Live policy re-check for non-midExec approvals closes any race where
		// a late approval click beats configPolicyChangedMsg after a new deny
		// rule or tightened host guard policy was saved. Every real tool call
		// populates pendingMeta via onWorkerApprovalReq; synthetic unit tests
		// without metadata skip re-evaluating default skill policy.
		if approved && pendingMeta != nil && !a.pending.midExec && !a.pending.secretPrompt && !a.pending.forceHuman && a.pending.tool != "" {
			if skills.IsMCPTool(a.pending.tool) {
				if srvName, targetTool, liveErr := a.resolveMCPCallTarget(a.pending.tool, a.pending.args, a.pending.mcpBinding); liveErr == nil {
					eval := tools.EvaluateMCPToolCall(srvName, targetTool, effAccess, effectiveRules)
					if eval.Verdict == tools.VerdictDeny {
						approved = false
						decision = "deny"
						grantErrMsg = eval.Meta.Reason
						if grantErrMsg == "" {
							grantErrMsg = fmt.Sprintf("Blocked by permission policy for mcp: %s", eval.Meta.Target)
						}
					} else if eval.Verdict == tools.VerdictAsk {
						nextMeta := eval.Meta
						nextMeta.AccessMode = effAccess
						pendingMeta = &nextMeta
					}
				}
			} else {
				options := normalizedOptions(a.rec.Options)
				store := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
				if eff, err := skills.ResolveWithOptions(store, a.rec.Skills, options.Mode, skills.ResolveOptions{
					AllowInternalNever: isChildSession(a.rec) || isHarnessAssistantRecord(a.rec) || isAppBuilderRecord(a.rec),
				}); err == nil {
					sp := skillsApproval(eff, a.pending.tool, a.pending.args)
					if sp == skills.PolicyDeny {
						approved = false
						decision = "deny"
						grantErrMsg = "tool denied by the active skill policy"
					} else if isHarnessAssistantRecord(a.rec) {
						if blocked := harnessHardBlockedToolPath(a.pending.tool, a.pending.args, a.rec.CWD); blocked != "" {
							approved = false
							decision = "deny"
							grantErrMsg = fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", blocked)
						}
					}
					if approved {
						ro := (eff.ToolDecision("write") == skills.PolicyDeny && eff.ToolDecision("edit") == skills.PolicyDeny) || isReadOnlySubagent(a.rec)
						evalAccess := effAccess
						if sp == skills.PolicyYolo && !eff.AskAutoApprove && evalAccess == "ask" {
							evalAccess = "auto"
						}
						policyOpts := a.buildToolPolicyOptions(&eff)
						eval := tools.EvaluateToolCallWithOptions(a.pending.tool, a.pending.args, evalAccess, a.rec.CWD, a.brainDir(), ro, effectiveRules, policyOpts)
						if eval.Verdict == tools.VerdictDeny {
							approved = false
							decision = "deny"
							grantErrMsg = eval.Meta.Reason
							if grantErrMsg == "" {
								grantErrMsg = fmt.Sprintf("Blocked by permission policy for %s: %s", eval.Meta.Capability, eval.Meta.Target)
							}
						} else if eval.Verdict == tools.VerdictAsk {
							nextMeta := eval.Meta
							nextMeta.AccessMode = effAccess
							pendingMeta = &nextMeta
						}
					}
				}
			}
		}
	}
	var grantedRule *tools.PermissionRule
	if approved && (decision == "session" || decision == "always") {
		if pendingMeta != nil {
			allowPersist := (decision == "session" && pendingMeta.CanAllowSession) ||
				(decision == "always" && pendingMeta.CanAllowAlways)
			// Strictly select between daemon-generated ProposedRule and
			// AlternateRule via enum ruleScope ("tool" | "server") — NEVER
			// accept arbitrary client patterns.
			chosen := pendingMeta.ProposedRule
			if strings.EqualFold(strings.TrimSpace(m.RuleScope), "server") && pendingMeta.AlternateRule != nil {
				chosen = pendingMeta.AlternateRule
			}
			if allowPersist && chosen != nil {
				if normRule, err := tools.ValidateAndNormalizeRule(*chosen); err == nil {
					grantedRule = &normRule
				}
			}
		} else if a.pending.tool != "" && !skills.IsMCPTool(a.pending.tool) {
			if normRule, err := tools.ValidateAndNormalizeRule(tools.PermissionRule{
				Effect:  "allow",
				Kind:    "tool",
				Pattern: a.pending.tool,
			}); err == nil {
				grantedRule = &normRule
			}
		}
	}

	persistedGrant := false
	notifiedConfig := false
	if approved && grantedRule != nil {
		// Scoped grant persistence is part of this validated approval transaction:
		// grants MUST reach durable storage before the worker wakes, and NEVER
		// mutate SessionOptions.Access to "full".
		prevGrants := append([]tools.PermissionRule(nil), a.rec.SessionGrants...)
		nextGrants, _ := tools.UpsertPermissionRule(a.rec.SessionGrants, *grantedRule)
		a.rec.SessionGrants = nextGrants
		if err := a.saveOrAppend(walEvent{Type: walTypeSessionGrants, SessionGrants: a.rec.SessionGrants}); err != nil {
			a.rec.SessionGrants = prevGrants
			approved = false
			decision = "deny"
			grantedRule = nil
			grantErrMsg = "Could not persist session permission grant: " + err.Error()
		} else if decision == "always" && a.supCfg != nil {
			mu := a.supCfg.writeLock()
			mu.Lock()
			curCfg := a.supCfg.load()
			var nextCfg DaemonConfig
			if curCfg != nil {
				nextCfg = *curCfg
			}
			nextCfg.Settings.PermissionRules, _ = tools.UpsertPermissionRule(nextCfg.Settings.PermissionRules, *grantedRule)
			nextCfg.Settings = normalizedHarness(nextCfg.Settings)
			cfgDir := a.configDir()
			var cfgErr error
			if cfgDir != "" {
				cfgErr = saveDaemonConfig(cfgDir, &nextCfg)
			}
			if cfgErr == nil {
				a.supCfg.store(&nextCfg)
				notifiedConfig = true
			}
			mu.Unlock()
			if cfgErr != nil {
				a.rec.SessionGrants = prevGrants
				_ = a.saveOrAppend(walEvent{Type: walTypeSessionGrants, SessionGrants: a.rec.SessionGrants})
				approved = false
				decision = "deny"
				grantedRule = nil
				grantErrMsg = "Could not save global permission rule: " + cfgErr.Error()
			} else {
				persistedGrant = true
			}
		} else {
			persistedGrant = true
		}
	}

	a.resolveMidTurnAttention()
	trace("actor.approval", map[string]any{"sid": a.id, "id": m.ID, "approved": approved, "decision": decision})
	a.clearPending()
	a.setState(stateRunning)
	approved = approved && a.persistErr == nil
	denyReason := grantErrMsg
	if !approved {
		decision = "deny"
		grantedRule = nil
		if grantErrMsg == "" && a.persistErr != nil {
			grantErrMsg = "Session storage is unavailable: " + a.persistErr.Error()
			denyReason = grantErrMsg
		} else if denyReason == "" && strings.TrimSpace(m.Feedback) != "" {
			denyReason = "Permission denied by user: " + strings.TrimSpace(m.Feedback)
		}
	}
	if persistedGrant && approved {
		a.pingChange()
		if notifiedConfig {
			if a.onEvent != nil {
				a.onEvent("config")
			}
			if a.notifyConfigPolicyChanged != nil {
				a.notifyConfigPolicyChanged()
			}
		}
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
		if decision == "session" && grantedRule != nil && isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent && a.rec.ParentSessionID != "" {
			a.subagents.OnChildSessionGrant(a.id, a.rec.ParentSessionID, *grantedRule)
		}
		if decision == "session" && grantedRule != nil && a.rec.SessionKind == SessionKindSwarmWorker && a.swarms != nil && a.rec.SwarmID != "" {
			a.swarms.OnWorkerSessionGrant(a.rec.SwarmID, a.id, *grantedRule)
		}
	}
	var callGrants []tools.PermissionRule
	if approved && pendingMeta != nil {
		callGrants = append([]tools.PermissionRule(nil), pendingMeta.CallGrants...)
	}
	effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	sensitiveReadPol, shellPipePol := a.guardPolicies()
	a.wakeApprovalOutcome(m.ID, approvalOutcome{
		reason:                       denyReason,
		approved:                     approved,
		decision:                     decision,
		meta:                         pendingMeta,
		grantedRule:                  grantedRule,
		callGrants:                   callGrants,
		effectiveRules:               a.effectivePermissionRules(),
		hasPolicySync:                true,
		accessMode:                   effAccess,
		sensitiveDaemonReadPolicy:    sensitiveReadPol,
		shellPipeToInterpreterPolicy: shellPipePol,
	})
	resolvedEv := map[string]any{
		"type":      "approval_resolved",
		"hostId":    a.hostID(),
		"sessionId": a.id,
		"callId":    m.ID,
		"approved":  approved,
		"decision":  decision,
	}
	if grantErrMsg != "" {
		resolvedEv["error"] = grantErrMsg
	}
	a.emit(resolvedEv)
}

func (a *sessionActor) onQuestionResponse(m questionResponseMsg) {
	if a.state != stateAwaitQ || a.pending == nil || m.ID != a.pending.id {
		cur := ""
		if a.pending != nil {
			cur = a.pending.id
		}
		trace("actor.question.stale", map[string]any{"sid": a.id, "id": m.ID, "state": a.state, "pending": cur})
		return
	}
	if a.pending.question != nil {
		if err := a.pending.question.ValidateAnswers(m.Answers); err != nil {
			// Validation failure keeps the question pending for retry —
			// emit question_error (not the generic error) so the client can
			// clear its submitting state and re-enable the submit (audit bug 80).
			a.emit(map[string]any{"type": "question_error", "sessionId": a.id, "questionId": m.ID, "message": err.Error()})
			return
		}
	}
	a.touch()
	a.resolveMidTurnAttention()
	trace("actor.question", map[string]any{"sid": a.id, "id": m.ID, "nAnswers": len(m.Answers)})
	goalClarify := a.pending.goalClarify
	a.clearPending()
	if goalClarify != nil {
		a.setState(stateIdle)
		a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": m.ID})
		a.onGoalClarificationResolved(goalClarify, m.Answers, false)
		return
	}
	a.setState(stateRunning)
	a.wakeQuestion(m.ID, m.Answers)
	a.emit(map[string]any{"type": "question_resolved", "sessionId": a.id, "questionId": m.ID})
}

func (a *sessionActor) onStateTimeout(m stateTimeoutMsg) {
	if a.pending == nil || m.ID != a.pending.id {
		return // loser of response-vs-timeout race
	}
	a.touch()
	switch a.pending.kind {
	case "question":
		if a.state != stateAwaitQ {
			return
		}
		id := a.pending.id
		rec := append([][]string{}, a.pending.recommended...)
		goalClarify := a.pending.goalClarify
		a.resolveMidTurnAttention()
		a.clearPending()
		if goalClarify != nil {
			a.setState(stateIdle)
			trace("actor.timeout", map[string]any{"sid": a.id, "kind": "goal_clarify", "id": id})
			a.emit(map[string]any{"type": "question_resolved", "hostId": a.hostID(), "sessionId": a.id, "questionId": id})
			a.onGoalClarificationResolved(goalClarify, rec, true)
			return
		}
		a.setState(stateRunning)
		a.emit(map[string]any{"type": "system_notice", "sessionId": a.id, "text": "No response after 15 min — proceeding with the recommended option."})
		trace("actor.timeout", map[string]any{"sid": a.id, "kind": "question", "id": id})
		a.wakeQuestion(id, rec)
		a.emit(map[string]any{"type": "question_resolved", "sessionId": a.id, "questionId": id})
	case "approval":
		if a.state != stateAwaitAppr {
			return
		}
		timeoutID := a.pending.id
		pendingMeta := a.pending.meta
		a.resolveMidTurnAttention()
		a.clearPending()
		a.setState(stateRunning)
		trace("actor.timeout", map[string]any{"sid": a.id, "kind": "approval", "id": timeoutID})
		a.emit(map[string]any{
			"type":            "system_notice",
			"hostId":          a.hostID(),
			"sessionId":       a.id,
			"text":            "Approval timed out after 15 min — tool denied automatically.",
			"forwardToParent": true,
		})
		effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
		sensitiveReadPol, shellPipePol := a.guardPolicies()
		a.wakeApprovalOutcome(timeoutID, approvalOutcome{
			approved:                     false,
			decision:                     "deny",
			reason:                       "Approval timed out after 15 min — automatically denied. Proceed without this action or choose a safer alternative.",
			meta:                         pendingMeta,
			effectiveRules:               a.effectivePermissionRules(),
			hasPolicySync:                true,
			accessMode:                   effAccess,
			sensitiveDaemonReadPolicy:    sensitiveReadPol,
			shellPipeToInterpreterPolicy: shellPipePol,
		})
		a.emit(map[string]any{
			"type":      "approval_resolved",
			"hostId":    a.hostID(),
			"sessionId": a.id,
			"callId":    timeoutID,
			"approved":  false,
			"decision":  "deny",
		})
	}
}

// ---- edit / fork / read ----

// onDiscardAndResend is the ATOMIC discard&resend / regenerate primitive.
// One durable commit: the tail (boundary turn included) is cut AND the new
// user row is inserted before the turn starts — a failed turn start can
// never lose the message (it is already a durable row). Empty text =
// regenerate (reuses the boundary row's original text).
//
// Running turn: sendNow semantics — stash + cancel; the finalizer (the
// single running→idle transition) applies it, so it never fights
// "turn already in flight".
func (a *sessionActor) onDiscardAndResend(m discardAndResendMsg) {
	if killed, msg := a.isKilledChild(); killed {
		replyResend(m.Reply, discardResendResult{Error: msg})
		return
	}
	if a.state != stateIdle {
		if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
			a.pendingResend = &pendingResendOp{kind: "discard_and_resend", msg: m}
			a.doCancel("discard_and_resend")
			return // the finalizer answers m.Reply
		}
		replyResend(m.Reply, discardResendResult{Error: "session is busy"})
		return
	}
	a.applyDiscardAndResend(m)
}

// applyDiscardResend runs the atomic cut+insert+start on the actor loop.
func (a *sessionActor) applyDiscardAndResend(m discardAndResendMsg) {
	if killed, msg := a.isKilledChild(); killed {
		replyResend(m.Reply, discardResendResult{Error: msg})
		return
	}
	if a.persistErr != nil {
		replyResend(m.Reply, discardResendResult{Error: "session storage is failing; try again"})
		return
	}
	if a.rec.HotBaseTurn > 1 && m.TurnID > 0 && m.TurnID < a.rec.HotBaseTurn {
		if err := a.hydrateFullRecordForCut(); err != nil {
			replyResend(m.Reply, discardResendResult{Error: "Could not load turn history: " + err.Error()})
			return
		}
	}
	// Boundary: the first row of the turn (its initiating user row).
	idx := -1
	for i, msg := range a.rec.Messages {
		if msg.TurnIndex == m.TurnID {
			idx = i
			break
		}
	}
	if idx < 0 || m.TurnID <= 0 {
		replyResend(m.Reply, discardResendResult{Error: "turn not found"})
		return
	}
	boundary := a.rec.Messages[idx]
	if boundary.Role != provider.RoleUser {
		replyResend(m.Reply, discardResendResult{Error: "the turn does not start with a user message"})
		return
	}
	// Text: explicit edit wins; empty = regenerate (reuse the original).
	text := core.SanitizeUserText(m.Text)
	ids := append([]string(nil), m.AttachmentIDs...)
	if m.AttachmentIDs == nil {
		ids = messageAttachmentIDs(boundary, a.rec.Attachments)
	}
	if strings.TrimSpace(text) == "" && m.AttachmentIDs == nil {
		text = messageUserText(boundary)
	}
	if strings.TrimSpace(text) == "" && len(ids) == 0 {
		replyResend(m.Reply, discardResendResult{Error: "Message cannot be empty"})
		return
	}
	if err := validateAttachmentIDs(a.rec, ids); err != nil {
		replyResend(m.Reply, discardResendResult{Error: err.Error()})
		return
	}
	previous := cloneRecord(a.rec)
	prevJailed := a.jailed
	prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	if a.goalJudgeInFlight {
		a.cancelGoalOp()
	}
	applyTurnOptionsAndAccess(a.rec, &a.jailed, m.YOLO, m.Options)
	a.markUserSeen()
	globalCut := a.rec.HotBaseMsgIdx + idx
	prevTotal := a.rec.globalMsgCount()
	// Cut the boundary turn and everything below it.
	a.rec.Messages = append([]provider.Message(nil), a.rec.Messages[:idx]...)
	a.rec.FileBalloons = filterBalloonsBelow(a.rec.FileBalloons, m.TurnID)
	// Truncate compaction blocks straddling or above the cut boundary while
	// preserving earlier completed FoldBlocks strictly below the cut.
	a.rec.Compaction = truncateSessionCompaction(a.rec.Compaction, globalCut)
	a.recomputeLastModelAfterTailCutLocked(prevTotal)
	// Attachments are only kept when a surviving row or the new row (ids)
	// still references them; discarded turns must not leak files.
	a.pruneOrphanAttachments(ids)
	// Insert the new user row in the boundary's place (same turn number:
	// a re-run of that turn, like a tool retry — numbering stays stable).
	row := a.externalizeMsg(seededUserMessage(a.rec, text, ids, a.secrets))
	row.TurnIndex = m.TurnID
	a.rec.Messages = append(a.rec.Messages, row)
	a.rec.TotalTurns = m.TurnID
	a.rec.TotalMsgs = a.rec.globalMsgCount()
	// ONE durable commit: the cut AND the new row land together.
	if err := a.store.persistEdited(a.id, m.TurnID, a.rec.Messages[idx:], nil, recordMeta(a.rec)); err != nil {
		a.rec = previous
		a.jailed = prevJailed
		replyResend(m.Reply, discardResendResult{Error: "Could not save: " + err.Error()})
		return
	}
	a.readLedger = nil
	a.cacheBaseline.LastCacheReqAt = time.Time{}
	a.cacheBaseline.LastCachePromptTokens = 0
	if a.search != nil {
		_ = a.search.TruncateSessionFromTurn(a.id, m.TurnID)
		indexTurnSliceIntoSearch(a.search, a.rec, m.TurnID, globalCut, a.rec.Messages[idx:])
	}
	a.emit(map[string]any{"type": "session_truncated", "hostId": a.hostID(), "sessionId": a.id, "keepIndex": globalCut - 1})
	a.emit(tailContentEvent(a.hostID(), a.id, "session_content", a.rec, 0, nil))
	a.pingChange()
	if nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed); nextAccess != prevAccess {
		a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
	}
	// Start the turn SEEDED (the row exists; the worker runs Continue).
	if err := a.startSeededTurn(m.TurnID, m.Model, m.YOLO, ids, m.Options); err != nil {
		// The message is SAFE (durable row above) — report, never lose.
		replyResend(m.Reply, discardResendResult{Error: "Message saved, but the turn did not start: " + err.Error()})
		return
	}
	replyResend(m.Reply, discardResendResult{TurnSeq: m.TurnID})
}

// onTruncateAndRun is the ATOMIC edit-and-run (audit bug 43): cut at Keep,
// insert the new user row and start the turn — one durable commit, so a
// failed start can never lose the edit text (the row is durable first).
// Replaces the two-step editRegenerateMsg + userPromptMsg.
func (a *sessionActor) onTruncateAndRun(m truncateAndRunMsg) {
	if killed, msg := a.isKilledChild(); killed {
		select {
		case m.Reply <- truncateRunResult{Error: msg}:
		default:
		}
		return
	}
	if a.state != stateIdle {
		select {
		case m.Reply <- truncateRunResult{Error: "session is busy"}:
		default:
		}
		return
	}
	if a.persistErr != nil {
		select {
		case m.Reply <- truncateRunResult{Error: "session storage is failing; try again"}:
		default:
		}
		return
	}
	keep := m.Keep
	if keep < 0 {
		keep = 0
	}
	if keep > a.rec.globalMsgCount() {
		keep = a.rec.globalMsgCount()
	}
	if a.rec.HotBaseMsgIdx > 0 && keep < a.rec.HotBaseMsgIdx {
		if err := a.hydrateFullRecordForCut(); err != nil {
			select {
			case m.Reply <- truncateRunResult{Error: "Could not load turn history: " + err.Error()}:
			default:
			}
			return
		}
	}
	text := core.SanitizeUserText(m.Text)
	ids := append([]string(nil), m.AttachmentIDs...)
	if strings.TrimSpace(text) == "" && len(ids) == 0 {
		select {
		case m.Reply <- truncateRunResult{Error: "Message cannot be empty"}:
		default:
		}
		return
	}
	if err := validateAttachmentIDs(a.rec, ids); err != nil {
		select {
		case m.Reply <- truncateRunResult{Error: err.Error()}:
		default:
		}
		return
	}
	previous := cloneRecord(a.rec)
	prevJailed := a.jailed
	prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	if a.goalJudgeInFlight {
		a.cancelGoalOp()
	}
	applyTurnOptionsAndAccess(a.rec, &a.jailed, m.YOLO, m.Options)
	a.markUserSeen()
	localKeep := keep - a.rec.HotBaseMsgIdx
	prevTotal := a.rec.globalMsgCount()
	// Cut at Keep + the same three repairs onEditApply applies.
	a.rec.Messages = append([]provider.Message(nil), a.rec.Messages[:localKeep]...)
	a.rec.FileBalloons = dropBalloonsAbove(a.rec.FileBalloons, keep)
	a.rec.Messages = provider.RepairOrphanedToolResults(a.rec.Messages)
	// Truncate compaction blocks straddling or above the cut prefix while
	// preserving earlier completed FoldBlocks strictly below the cut.
	a.rec.Compaction = truncateSessionCompaction(a.rec.Compaction, a.rec.globalMsgCount())
	a.recomputeLastModelAfterTailCutLocked(prevTotal)
	// ids are the new row's attachments (the edited message's or fresh
	// uploads); without them pruning would delete the files the row inlines.
	a.pruneOrphanAttachments(ids)
	// Insert the new user row (same turn number: a re-run of that turn).
	row := a.externalizeMsg(seededUserMessage(a.rec, text, ids, a.secrets))
	row.TurnIndex = a.nextTurnAfterPrefix()
	insertStart := len(a.rec.Messages)
	a.rec.Messages = append(a.rec.Messages, row)
	a.rec.TotalTurns = row.TurnIndex
	a.rec.TotalMsgs = a.rec.globalMsgCount()
	// ONE durable commit: the cut AND the new row land together.
	if err := a.store.persistEdited(a.id, row.TurnIndex, a.rec.Messages[insertStart:], nil, recordMeta(a.rec)); err != nil {
		a.rec = previous
		a.jailed = prevJailed
		select {
		case m.Reply <- truncateRunResult{Error: "Could not save: " + err.Error()}:
		default:
		}
		return
	}
	if a.search != nil {
		_ = a.search.TruncateSessionFromTurn(a.id, row.TurnIndex)
		indexTurnSliceIntoSearch(a.search, a.rec, row.TurnIndex, a.rec.HotBaseMsgIdx+insertStart, a.rec.Messages[insertStart:])
	}
	a.emit(map[string]any{"type": "session_truncated", "hostId": a.hostID(), "sessionId": a.id, "keepIndex": keep - 1})
	a.emit(tailContentEvent(a.hostID(), a.id, "session_content", a.rec, 0, nil))
	a.pingChange()
	if nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed); nextAccess != prevAccess {
		a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
	}
	if err := a.startSeededTurn(row.TurnIndex, m.Model, m.YOLO, ids, m.Options); err != nil {
		// The message is SAFE (durable row above) — report, never lose.
		select {
		case m.Reply <- truncateRunResult{Error: "Message saved, but the turn did not start: " + err.Error()}:
		default:
		}
		return
	}
	select {
	case m.Reply <- truncateRunResult{TurnSeq: row.TurnIndex}:
	default:
	}
}

// startSeededTurn starts a turn whose user row already exists in the
// record (atomic discard&resend / fork&resend). Same contract as
// startTurnWithMeta minus the TurnSeq bump: the row carries turnSeq.
func (a *sessionActor) startSeededTurn(turnSeq int, model string, yolo bool, attachIDs []string, options ...*SessionOptions) error {
	if killed, msg := a.isKilledChild(); killed {
		return fmt.Errorf("%s", msg)
	}
	if a.state != stateIdle || a.persistErr != nil || a.closing {
		return fmt.Errorf("session is busy or cannot persist")
	}
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	previous := *a.rec
	prevJailed := a.jailed
	prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	applyTurnOptionsAndAccess(a.rec, &a.jailed, yolo, opt)
	a.gen++
	if model != "" {
		a.rec.Model = model
	}
	a.rec.TurnSeq = turnSeq
	a.rec.Status = "running"
	a.rec.Turn = &TurnActivity{StartedAt: time.Now().UnixMilli(), Status: "running"}
	a.rec.UpdatedAt = time.Now().UnixMilli()
	h := &walHeader{TurnIndex: turnSeq, StartedAt: a.rec.Turn.StartedAt, Model: a.rec.Model, Prompt: "", AttachmentIDs: attachIDs}
	wal, err := a.store.openWAL(a.id, h)
	if err != nil {
		*a.rec = previous
		a.jailed = prevJailed
		a.storageError(err)
		return err
	}
	if nextAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed); nextAccess != prevAccess {
		a.propagateAccessToChildrenLocked(nextAccess, a.rec.Jailed)
	}
	a.wal = wal
	a.cancelReason = ""
	attSeq, seenSeq, attKind := a.rec.AttentionSeq, a.rec.SeenSeq, a.rec.AttentionKind
	jailed := a.rec.Jailed
	for _, ev := range []walEvent{
		{Type: walTypeOptions, Options: &a.rec.Options},
		{Type: walTypeQueue, Queue: a.rec.Queue},
		{Type: walTypeTitle, Title: a.rec.Title, TitleSource: a.rec.TitleSource},
		{Type: walTypeMeta, Jailed: &jailed, AttentionSeq: &attSeq, SeenSeq: &seenSeq, AttentionKind: &attKind},
	} {
		if err := appendWALEvent(a.wal, ev); err != nil {
			a.storageError(err)
			a.setState(statePersist)
			a.finishOK = false
			return err
		}
	}
	a.setState(stateRunning)
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.workerDone = make(chan struct{})
	gen := a.gen
	snap, env := snapshotTurn(a, gen, "", nil)
	snap.seeded = true
	a.pendingContext = nil
	a.workerInStep = false
	a.pingChange()
	hostID := a.hostID()
	a.emit(map[string]any{
		"type": "session_status", "hostId": hostID, "sessionId": a.id,
		"status": "running", "turn": map[string]any{"startedAt": a.rec.Turn.StartedAt, "status": "running"},
	})
	if model != "" && model != previous.Model {
		a.notifyChildModelChanged(model)
	}
	a.activeSwarmLease = 0
	a.lastSwarmLeasePing = time.Now().UnixMilli()
	if isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent {
		a.subagents.OnChildTurnStarted(a.id)
	}
	if a.swarms != nil {
		if a.rec.SessionKind == SessionKindSwarmWorker {
			a.swarms.OnMemberTurnStarted(a.rec.SwarmID, a.id, a.activeSwarmLease)
		} else if a.swarms.getActor(a.id) != nil {
			a.swarms.OnMemberTurnStarted(a.id, a.id, a.activeSwarmLease)
		}
	}
	if isAppBuilderRecord(a.rec) && a.rec.AppID != "" && a.appsSup != nil {
		// Transition a draft app into Focused Build Stage immediately on first turn.
		a.appsSup.MarkBuilding(a.rec.AppID, apps.BuildStageManifest, "Understanding your request...")
	}
	startFn := a.startWorker
	workerDone := a.workerDone
	go func() {
		defer close(workerDone)
		startFn(snap, env, ctx)
	}()
	return nil
}

// onForkAndResend forks the prefix ABOVE the turn at TurnID (the boundary
// turn excluded) into a new session, inserts the new user row there and
// starts the turn — the row is durable in the FORK before the turn starts.
func (a *sessionActor) onForkAndResend(m forkAndResendMsg) {
	if isChildSession(a.rec) {
		replyForkResend(m.Reply, forkResendResult{Error: "Subagent and Swarm worker sessions cannot be forked"})
		return
	}
	if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
		a.pendingResend = &pendingResendOp{kind: "fork_and_resend", fork: m}
		a.doCancel("fork_and_resend")
		return
	}
	if a.state != stateIdle {
		replyForkResend(m.Reply, forkResendResult{Error: "session is busy"})
		return
	}
	a.applyForkAndResend(m)
}

func (a *sessionActor) applyForkAndResend(m forkAndResendMsg) {
	// Boundary: first row of the turn — the fork EXCLUDES it (above only).
	globalBoundaryIdx := -1
	var boundary provider.Message
	if m.TurnID > 0 {
		if m.TurnID < a.rec.HotBaseTurn && a.store != nil && a.store.v2.HasV2Session(a.id) {
			if entries, err := a.store.v2.ReadTurnIndex(a.id); err == nil {
				for _, e := range entries {
					if e.TurnSeq == m.TurnID && e.MsgCount() > 0 {
						if msgs, _, rerr := a.store.v2.ReadTurnRange(a.id, m.TurnID, m.TurnID); rerr == nil && len(msgs) > 0 {
							globalBoundaryIdx = e.FirstMsgIdx
							boundary = msgs[0]
						}
						break
					}
				}
			}
		} else {
			for i, msg := range a.rec.Messages {
				if msg.TurnIndex == m.TurnID {
					globalBoundaryIdx = a.rec.HotBaseMsgIdx + i
					boundary = msg
					break
				}
			}
		}
	}
	if globalBoundaryIdx < 0 || m.TurnID <= 0 {
		replyForkResend(m.Reply, forkResendResult{Error: "turn not found (or nothing above it)"})
		return
	}
	if boundary.Role != provider.RoleUser {
		replyForkResend(m.Reply, forkResendResult{Error: "the turn does not start with a user message"})
		return
	}
	text := core.SanitizeUserText(m.Text)
	ids := append([]string(nil), m.AttachmentIDs...)
	if m.AttachmentIDs == nil {
		ids = messageAttachmentIDs(boundary, a.rec.Attachments)
	}
	if strings.TrimSpace(text) == "" && m.AttachmentIDs == nil {
		text = messageUserText(boundary)
	}
	if strings.TrimSpace(text) == "" && len(ids) == 0 {
		replyForkResend(m.Reply, forkResendResult{Error: "Message cannot be empty"})
		return
	}
	if err := validateAttachmentIDs(a.rec, ids); err != nil {
		replyForkResend(m.Reply, forkResendResult{Error: err.Error()})
		return
	}
	if a.state == stateIdle && a.markUserSeen() {
		if err := a.store.rewriteMetaOnly(a.id, recordMeta(a.rec)); err == nil {
			a.pingChange()
		}
	}
	// Fork the prefix ABOVE the boundary (Keep = globalBoundaryIdx-1 includes it + tools).
	fr := forkResult{}
	fch := make(chan any, 1)
	a.onFork(forkReqMsg{Keep: globalBoundaryIdx - 1, Title: a.rec.Title + " (fork)", Reply: fch})
	fr = (<-fch).(forkResult)
	if fr.Error != "" {
		replyForkResend(m.Reply, forkResendResult{Error: fr.Error})
		return
	}
	// Insert the new user row INTO the fork (durable before the turn) without slurping full history.
	forkRec, _, err := a.store.loadSessionHotFused(fr.NewID, false)
	if err != nil {
		a.removeForkSession(fr.NewID)
		replyForkResend(m.Reply, forkResendResult{Error: "Could not load the fork: " + err.Error()})
		return
	}
	if err := a.copySelectedForkAttachments(forkRec, ids); err != nil {
		a.removeForkSession(fr.NewID)
		replyForkResend(m.Reply, forkResendResult{Error: "Could not copy attachment: " + err.Error()})
		return
	}
	applyTurnOptionsAndAccess(forkRec, nil, m.YOLO, m.Options)
	if m.Model != "" {
		forkRec.Model = m.Model
	}
	newTurn := max(forkRec.TurnSeq, forkRec.TotalTurns) + 1
	firstMsgIdx := forkRec.globalMsgCount()
	row := a.externalizeMsg(seededUserMessage(forkRec, text, ids, a.secrets))
	row.TurnIndex = newTurn
	forkRec.Messages = append(forkRec.Messages, row)
	forkRec.TurnSeq = newTurn
	forkRec.TotalTurns = newTurn
	forkRec.TotalMsgs = forkRec.globalMsgCount()
	var saveErr error
	if a.store.v2.HasV2Session(fr.NewID) {
		_, saveErr = a.store.v2.AppendTurns(fr.NewID, []sessionstore.TurnWrite{{
			TurnSeq:  newTurn,
			Messages: []provider.Message{row},
		}})
		if saveErr == nil {
			saveErr = a.store.writeMetaV2(fr.NewID, recordMeta(forkRec))
		}
	} else {
		saveErr = a.store.saveSessionSync(forkRec)
	}
	if saveErr != nil {
		a.removeForkSession(fr.NewID)
		replyForkResend(m.Reply, forkResendResult{Error: "Could not save the fork: " + saveErr.Error()})
		return
	}
	if a.search != nil {
		_ = a.search.UpdateSessionMeta(fr.NewID, forkRec.Title, forkRec.CWD, forkRec.UpdatedAt)
		indexTurnSliceIntoSearch(a.search, forkRec, newTurn, firstMsgIdx, []provider.Message{row})
	}
	// Start the seeded turn in the FORK (its actor spawns on this message)
	// BEFORE answering: the client must learn whether the turn actually
	// started. The fork and its user row are already durable either way.
	if err := a.startForkedSeeded(fr.NewID, newTurn, m.Model, m.YOLO, ids, m.Options); err != nil {
		replyForkResend(m.Reply, forkResendResult{NewID: fr.NewID, Error: "Fork created but the turn did not start: " + err.Error()})
		return
	}
	replyForkResend(m.Reply, forkResendResult{NewID: fr.NewID})
}

// seededUserMessage is the actor-side equivalent of PromptWithMeta's
// opening-message construction. Seeded turns call Continue, which bypasses
// the worker's buildTurnPrompt path, so the durable row must already contain
// attachment text/images and any current date/mode directives.
func seededUserMessage(rec *SessionRecord, text string, ids []string, secrets ...*secretsStore) provider.Message {
	options := normalizedOptions(rec.Options)
	snap := workerSnapshot{options: options, todos: append([]tools.TodoItem(nil), rec.Todos...), bgTasks: runningBgTasks(rec.BgTasks)}
	fullText, images := buildTurnPrompt(rec.Attachments, text, ids, options.Mode)
	sysBlock := buildTurnSystemDirectives(&snap, time.Now())
	if len(secrets) > 0 && secrets[0] != nil {
		if secHint := buildSecretHintReminder(fullText, secrets[0]); secHint != "" {
			if sysBlock == "" {
				sysBlock = secHint
			} else {
				sysBlock = sysBlock + "\n\n" + secHint
			}
		}
	}
	rec.LastDate, rec.LastMode = snap.lastDate, snap.lastMode
	content := make([]provider.Content, 0, 1+len(images))
	if sysBlock != "" {
		// Keep the directive in the model-facing row while retaining a
		// separate ordinary text block for exact user text and attachments.
		// The frontend replaces modern user rows from Meta.user_text.
		content = append(content, provider.TextBlock{Text: sysBlock})
	}
	if fullText != "" {
		content = append(content, provider.TextBlock{Text: fullText})
	}
	for _, image := range images {
		content = append(content, image)
	}
	meta := attachmentMessageMeta(text, ids, rec.Attachments)
	if meta == nil {
		meta = map[string]string{}
	}
	// The seeded row IS the current turn's user row (seamless resend runs
	// Continue on it): the ephemeral <skill> prefix attaches to it at
	// request time and is never persisted.
	markTurnPrompt(meta)
	return provider.Message{
		ID: provider.NewMessageID(), Role: provider.RoleUser, Time: time.Now(),
		Content: content, Meta: meta,
	}
}

func (a *sessionActor) removeForkSession(id string) {
	if !validSessionID(id) {
		return
	}
	for _, path := range []string{a.store.sessionFile(id), a.store.walPath(id)} {
		_ = os.Remove(path)
	}
	_ = os.RemoveAll(filepath.Join(a.store.sessionsDir(), id))
	_ = os.RemoveAll(a.store.brainDir(id))
}

// copySelectedForkAttachments adds boundary/newly selected attachments that
// are not referenced by the copied prefix. onFork only copies attachments
// used by that prefix, while fork&resend needs them for its new user row.
func (a *sessionActor) copySelectedForkAttachments(rec *SessionRecord, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	present := make(map[string]bool, len(rec.Attachments))
	for _, attachment := range rec.Attachments {
		present[attachment.ID] = true
	}
	dir := filepath.Join(a.store.sessionsDir(), rec.ID, "attachments")
	for _, id := range ids {
		if present[id] {
			continue
		}
		var source AttachmentRef
		found := false
		for _, attachment := range a.rec.Attachments {
			if attachment.ID == id {
				source = attachment
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown attachment %s", id)
		}
		copyRef := source
		copyRef.UploadKey = ""
		for _, pair := range []struct {
			source string
			target *string
		}{{source.Path, &copyRef.Path}, {source.TextPath, &copyRef.TextPath}} {
			if pair.source == "" {
				continue
			}
			target := filepath.Join(dir, filepath.Base(pair.source))
			if err := copyForkAttachment(pair.source, target); err != nil {
				return err
			}
			*pair.target = target
		}
		rec.Attachments = append(rec.Attachments, copyRef)
		present[id] = true
	}
	return nil
}

// startForkedSeeded routes a seededStartMsg to the fork's actor (spawned
// transparently by the supervisor) and reports whether the turn actually
// started. A failure here never loses the fork's durable user row, but the
// caller must surface it instead of claiming success.
func (a *sessionActor) startForkedSeeded(forkID string, turnSeq int, model string, yolo bool, attachIDs []string, options ...*SessionOptions) error {
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	inbox, control, ok := a.sessionRoute(forkID)
	_ = control
	if !ok {
		return fmt.Errorf("fork session is not routable")
	}
	reply := make(chan any, 1)
	select {
	case inbox <- Envelope{SessionID: forkID, Payload: seededStartMsg{TurnSeq: turnSeq, Model: model, YOLO: yolo, Options: opt, AttachmentIDs: attachIDs, Reply: reply}}:
	case <-time.After(replyTimeout):
		return fmt.Errorf("fork session busy")
	}
	select {
	case r := <-reply:
		if res, ok := r.(seededStartResult); ok && res.Error != "" {
			trace("fork.seeded.start_failed", map[string]any{"sid": forkID, "error": res.Error})
			return fmt.Errorf("%s", res.Error)
		}
	case <-time.After(replyTimeout):
		return fmt.Errorf("fork session busy")
	}
	return nil
}

// onSeededStart starts a turn whose user row already exists (fork&resend
// continuation). The row is durable in the fork; a failure here never
// loses it.
func (a *sessionActor) onSeededStart(m seededStartMsg) {
	if a.state != stateIdle {
		select {
		case m.Reply <- seededStartResult{Error: "session is busy"}:
		default:
		}
		return
	}
	last := len(a.rec.Messages) - 1
	if last < 0 || a.rec.Messages[last].Role != provider.RoleUser || a.rec.Messages[last].TurnIndex != m.TurnSeq {
		select {
		case m.Reply <- seededStartResult{Error: "no seeded user row for this turn"}:
		default:
		}
		return
	}
	ids := messageAttachmentIDs(a.rec.Messages[last], a.rec.Attachments)
	if err := a.startSeededTurn(m.TurnSeq, m.Model, m.YOLO, ids, m.Options); err != nil {
		select {
		case m.Reply <- seededStartResult{Error: err.Error()}:
		default:
		}
		return
	}
	select {
	case m.Reply <- seededStartResult{}:
	default:
	}
}

// sessionRoute reaches another session's actor (fork continuation). Wired
// once at construction from the supervisor (nil in tests).
func (a *sessionActor) sessionRoute(id string) (chan Envelope, chan any, bool) {
	if a.routeFn == nil {
		return nil, nil, false
	}
	return a.routeFn(id)
}

// replyResend/replyClear/replyForkResend answer ALWAYS (no silent drops).
func replyResend(ch chan any, r discardResendResult) {
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}
func replyForkResend(ch chan any, r forkResendResult) {
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}

// filterBalloonsBelow keeps balloons of turns strictly below turnID.
func filterBalloonsBelow(balloons []filetrack.TurnChanges, turnID int) []filetrack.TurnChanges {
	out := make([]filetrack.TurnChanges, 0, len(balloons))
	for _, b := range balloons {
		if b.TurnIndex < turnID {
			out = append(out, b)
		}
	}
	return out
}

// truncateSessionCompaction rolls back compaction blocks straddling or above
// effectiveCut when raw history is cut or edited. Legacy single-summary states
// (len(Blocks)==0) lack exact span bounds and clear their summary whenever
// effectiveCut <= KeepFrom, while preserving cached visual digests and learned
// vision limits when effectiveCut > 0.
func truncateSessionCompaction(state *core.CompactionState, effectiveCut int) *core.CompactionState {
	if state == nil {
		return nil
	}
	if len(state.Blocks) == 0 && effectiveCut <= state.KeepFrom {
		cp := state.Clone()
		cp.PreviousSummary = ""
		cp.KeepFrom = 0
		cp.FirstKeptEntryID = ""
		cp.Count = 0
		cp.ReadFiles = nil
		cp.ModifiedFiles = nil
		return core.TruncateCompaction(cp, effectiveCut)
	}
	return core.TruncateCompaction(state, effectiveCut)
}

func (a *sessionActor) onEditRegenerate(m editRegenerateMsg) {
	if killed, msg := a.isKilledChild(); killed {
		m.Reply <- promptResult{Error: msg}
		return
	}
	if a.state != stateIdle {
		m.Reply <- promptResult{Error: "stop the turn first"}
		return
	}
	a.touch()
	keep := m.Keep
	if keep < 0 {
		keep = 0
	}
	if keep > a.rec.globalMsgCount() {
		keep = a.rec.globalMsgCount()
	}
	if a.rec.HotBaseMsgIdx > 0 && keep < a.rec.HotBaseMsgIdx {
		if err := a.hydrateFullRecordForCut(); err != nil {
			m.Reply <- promptResult{Error: err.Error()}
			return
		}
	}
	a.gen++
	localKeep := keep - a.rec.HotBaseMsgIdx
	prevTotal := a.rec.globalMsgCount()
	a.rec.Messages = append([]provider.Message(nil), a.rec.Messages[:localKeep]...)
	// The same three repairs onEditApply applies after its cut (audit bug
	// 44): balloons describing cut messages must go, orphaned tool_use pairs
	// must be re-paired and orphaned attachments pruned — otherwise the
	// persisted record keeps stale balloons and unpaired rows.
	a.rec.FileBalloons = dropBalloonsAbove(a.rec.FileBalloons, keep)
	a.rec.Messages = provider.RepairOrphanedToolResults(a.rec.Messages)
	a.rec.TotalMsgs = a.rec.globalMsgCount()
	a.rec.Compaction = truncateSessionCompaction(a.rec.Compaction, a.rec.globalMsgCount())
	a.recomputeLastModelAfterTailCutLocked(prevTotal)
	a.pruneOrphanAttachments(nil)
	a.markUserSeen()
	a.rec.Status = "idle"
	a.rec.UpdatedAt = time.Now().UnixMilli()
	keepTurn := a.nextTurnAfterPrefix()
	a.rec.TotalTurns = max(0, keepTurn-1)
	if err := a.store.truncateTail(a.id, keepTurn, recordMeta(a.rec)); err != nil {
		m.Reply <- promptResult{Error: err.Error()}
		return
	}
	if a.search != nil {
		_ = a.search.TruncateSessionFromTurn(a.id, keepTurn)
		_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
	}
	a.pingChange()
	m.Reply <- promptResult{Accepted: true}
}

func (a *sessionActor) onFork(m forkReqMsg) {
	if isChildSession(a.rec) {
		m.Reply <- forkResult{Error: "Subagent and Swarm worker sessions cannot be forked"}
		return
	}
	totalMsgs := a.rec.globalMsgCount()
	if m.Keep < -1 || m.Keep >= totalMsgs {
		m.Reply <- forkResult{Error: "Select a completed message to fork"}
		return
	}
	if a.rec.HotBaseMsgIdx > 0 && a.store != nil && a.store.v2.HasV2Session(a.id) {
		a.onForkFromV2(m)
		return
	}
	if m.Keep >= 0 {
		boundary := a.rec.Messages[m.Keep]
		if boundary.Role != provider.RoleUser && boundary.Role != provider.RoleAssistant && boundary.Role != provider.RoleTool {
			m.Reply <- forkResult{Error: "Select a user, assistant, or tool message to fork"}
			return
		}
	}
	// The fork INCLUDES the boundary's whole turn (user + assistant + tool
	// results): every row with the same TurnIndex, stopping at the next
	// turn's first row. (Role-based extents missed the assistant reply of
	// a user boundary and rejected a tool-row boundary — fork&resend keeps
	// can land on either.)
	end := m.Keep + 1
	boundaryTurn := -1
	if m.Keep >= 0 {
		boundaryTurn = a.rec.Messages[m.Keep].TurnIndex
	}
	for end < len(a.rec.Messages) && a.rec.Messages[end].TurnIndex == boundaryTurn {
		end++
	}
	now := time.Now().UnixMilli()
	newID := "sess_" + randomID8() + randomID8()
	if m.NewID != "" {
		newID = m.NewID
	}
	title := a.rec.Title + " (fork)"
	if m.Title != "" {
		title = m.Title
	}
	rec := a.newForkSkeleton(newID, title, now)
	brainDir := a.store.brainDir(a.id)
	swarmScratch := a.passiveSwarmScratchDir()
	for _, b := range stripBrainBalloonFiles(a.rec.FileBalloons, brainDir, swarmScratch) {
		if b.MessageIndex > 0 && b.MessageIndex <= end {
			rec.FileBalloons = append(rec.FileBalloons, b)
		}
	}
	attachments := append([]AttachmentRef{}, a.rec.Attachments...)
	for _, msg := range a.rec.Messages[:end] {
		data, err := json.Marshal(msg)
		if err != nil {
			m.Reply <- forkResult{Error: "Could not copy the conversation: " + err.Error()}
			return
		}
		cp, err := core.HydrateMessageObject(data)
		if err != nil {
			m.Reply <- forkResult{Error: "Could not copy the conversation: " + err.Error()}
			return
		}
		rec.Messages = append(rec.Messages, cp)
	}
	maxTurn := 0
	for _, msg := range rec.Messages {
		if msg.TurnIndex > maxTurn {
			maxTurn = msg.TurnIndex
		}
	}
	if len(rec.Messages) == 0 {
		rec.LastModel = ""
	} else if observed := core.LastObservedAssistantModel(rec.Messages, ""); observed != "" {
		rec.LastModel = observed
	} else if end < len(a.rec.Messages) {
		rec.LastModel = ""
	}
	rec.TurnSeq = maxTurn
	rec.TotalTurns = maxTurn
	rec.TotalMsgs = len(rec.Messages)
	rec.Compaction = core.TruncateCompaction(a.rec.Compaction, end)
	used := map[string]bool{}
	for _, msg := range rec.Messages {
		for _, id := range messageAttachmentIDs(msg, attachments) {
			used[id] = true
		}
	}
	dir := filepath.Join(a.store.sessionsDir(), rec.ID, "attachments")
	committed := false
	defer func() {
		if !committed {
			a.removeForkSession(rec.ID)
		}
	}()
	for _, attachment := range attachments {
		if !used[attachment.ID] {
			continue
		}
		attachment.UploadKey = ""
		paths := map[string]string{}
		ok := true
		for _, pair := range []struct {
			source string
			target *string
		}{{attachment.Path, &attachment.Path}, {attachment.TextPath, &attachment.TextPath}} {
			if pair.source == "" {
				continue
			}
			target := filepath.Join(dir, filepath.Base(pair.source))
			if err := copyForkAttachment(pair.source, target); err != nil {
				m.Reply <- forkResult{Error: "Could not copy attachment " + attachment.Name}
				ok = false
				break
			}
			paths[pair.source] = target
			*pair.target = target
		}
		if !ok {
			return
		}
		for i := range rec.Messages {
			rec.Messages[i].Content = forkContentPaths(rec.Messages[i].Content, paths)
		}
		rec.Attachments = append(rec.Attachments, attachment)
	}
	if err := a.store.saveSessionSync(rec); err != nil {
		m.Reply <- forkResult{Error: "Could not save the fork: " + err.Error()}
		return
	}
	if a.search != nil {
		indexColdSessionIntoSearch(a.store, a.search, rec.ID)
	}
	committed = true
	m.Reply <- forkResult{NewID: rec.ID}
}

func (a *sessionActor) newForkSkeleton(newID, title string, now int64) *SessionRecord {
	jailed := effectiveSessionJailed(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	rec := &SessionRecord{
		ID: newID, CWD: resolvePath(a.rec.CWD),
		Title: title, TitleSource: "manual", Model: a.rec.Model,
		SessionKind: a.rec.SessionKind,
		Options: normalizedOptionsWithJail(a.rec.Options, jailed), Status: "idle", Jailed: jailed,
		CreatedAt: now, UpdatedAt: now,
		LastDate: a.rec.LastDate, LastMode: a.rec.LastMode, LastModel: a.rec.LastModel,
		AttentionSeq: 0, SeenSeq: 0, AttentionKind: "",
	}
	if a.rec.Skills != nil {
		rec.Skills = make(map[string]skills.SessionSkill, len(a.rec.Skills))
		for k, v := range a.rec.Skills {
			rec.Skills[k] = v
		}
	}
	if len(a.rec.SessionGrants) > 0 {
		rec.SessionGrants = append([]tools.PermissionRule(nil), a.rec.SessionGrants...)
	}
	if a.rec.Widgets != nil {
		rec.Widgets = append([]tools.WidgetFile(nil), a.rec.Widgets...)
	}
	if a.rec.Todos != nil {
		rec.Todos = append([]tools.TodoItem(nil), a.rec.Todos...)
	}
	if a.rec.TodosOpen != nil {
		v := *a.rec.TodosOpen
		rec.TodosOpen = &v
	}
	for _, t := range a.rec.BgTasks {
		if t.Status != BgStatusRunning {
			cp := t
			rec.BgTasks = append(rec.BgTasks, cp)
		}
	}
	return rec
}

func observeAssistantModel(msgs []provider.Message) (string, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == provider.RoleAssistant && len(msgs[i].Content) > 0 {
			return core.LastObservedAssistantModel(msgs[i:i+1], ""), true
		}
	}
	return "", false
}

// recomputeLastModelAfterTailCutLocked refreshes a.rec.LastModel after
// a.rec.Messages has been sliced to a shorter prefix (edit / truncate / resend)
// so a later turn never compares against a discarded future model.
func (a *sessionActor) recomputeLastModelAfterTailCutLocked(prevTotal int) {
	curTotal := a.rec.globalMsgCount()
	if curTotal == 0 {
		a.rec.LastModel = ""
		return
	}
	observed, sawAssistant := observeAssistantModel(a.rec.Messages)
	if !sawAssistant && a.rec.HotBaseMsgIdx > 0 && a.store != nil && a.store.v2.HasV2Session(a.id) {
		if entries, err := a.store.v2.ReadTurnIndex(a.id); err == nil {
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].FirstMsgIdx >= a.rec.HotBaseMsgIdx {
					continue
				}
				msgs, _, rerr := a.store.v2.ReadTurnRange(a.id, entries[i].TurnSeq, entries[i].TurnSeq)
				if rerr != nil {
					continue
				}
				if model, saw := observeAssistantModel(msgs); saw {
					observed = model
					sawAssistant = true
					break
				}
			}
		}
	}
	if observed != "" {
		a.rec.LastModel = observed
	} else if curTotal < prevTotal || !sawAssistant {
		a.rec.LastModel = ""
	}
}

func (a *sessionActor) onForkFromV2(m forkReqMsg) {
	entries, err := a.store.v2.ReadTurnIndex(a.id)
	if err != nil {
		m.Reply <- forkResult{Error: "Could not read turn index: " + err.Error()}
		return
	}
	endGlobal := 0
	maxTurn := 0
	if m.Keep >= 0 {
		var boundary provider.Message
		found := false
		if m.Keep >= a.rec.HotBaseMsgIdx {
			localKeep := m.Keep - a.rec.HotBaseMsgIdx
			if localKeep >= 0 && localKeep < len(a.rec.Messages) {
				boundary = a.rec.Messages[localKeep]
				found = true
				bt := boundary.TurnIndex
				endLocal := localKeep + 1
				for endLocal < len(a.rec.Messages) && a.rec.Messages[endLocal].TurnIndex == bt {
					endLocal++
				}
				endGlobal = a.rec.HotBaseMsgIdx + endLocal
				maxTurn = bt
			}
		} else {
			for _, e := range entries {
				if m.Keep >= e.FirstMsgIdx && m.Keep <= e.LastMsgIdx {
					msgs, _, rerr := a.store.v2.ReadTurnRange(a.id, e.TurnSeq, e.TurnSeq)
					if rerr == nil && m.Keep-e.FirstMsgIdx < len(msgs) {
						boundary = msgs[m.Keep-e.FirstMsgIdx]
						found = true
						endGlobal = e.LastMsgIdx + 1
						maxTurn = e.TurnSeq
					}
					break
				}
			}
		}
		if !found {
			m.Reply <- forkResult{Error: "Select a completed message to fork"}
			return
		}
		if boundary.Role != provider.RoleUser && boundary.Role != provider.RoleAssistant && boundary.Role != provider.RoleTool {
			m.Reply <- forkResult{Error: "Select a user, assistant, or tool message to fork"}
			return
		}
	}
	now := time.Now().UnixMilli()
	newID := "sess_" + randomID8() + randomID8()
	if m.NewID != "" {
		newID = m.NewID
	}
	title := a.rec.Title + " (fork)"
	if m.Title != "" {
		title = m.Title
	}
	rec := a.newForkSkeleton(newID, title, now)
	rec.TurnSeq = maxTurn
	rec.TotalTurns = maxTurn
	rec.TotalMsgs = endGlobal
	rec.Compaction = core.TruncateCompaction(a.rec.Compaction, endGlobal)

	committed := false
	defer func() {
		if !committed {
			a.removeForkSession(rec.ID)
		}
	}()
	// Copy attachments available on disk so references remain intact in the fork.
	dir := filepath.Join(a.store.sessionsDir(), rec.ID, "attachments")
	for _, attachment := range a.rec.Attachments {
		attachment.UploadKey = ""
		for _, pair := range []struct {
			source string
			target *string
		}{{attachment.Path, &attachment.Path}, {attachment.TextPath, &attachment.TextPath}} {
			if pair.source == "" {
				continue
			}
			target := filepath.Join(dir, filepath.Base(pair.source))
			if err := copyForkAttachment(pair.source, target); err != nil {
				m.Reply <- forkResult{Error: "Could not copy attachment " + attachment.Name}
				return
			}
			*pair.target = target
		}
		rec.Attachments = append(rec.Attachments, attachment)
	}

	diskMsgs := 0
	if len(entries) > 0 {
		last := entries[len(entries)-1]
		diskMsgs = last.LastMsgIdx + 1
	}
	diskUpTo := min(endGlobal, diskMsgs)
	if err := a.store.v2.CloneSessionUpTo(a.id, rec.ID, diskUpTo); err != nil {
		m.Reply <- forkResult{Error: "Could not copy the conversation: " + err.Error()}
		return
	}
	var liveTail []provider.Message
	if endGlobal > diskMsgs {
		liveStart := max(0, diskMsgs-a.rec.HotBaseMsgIdx)
		liveEnd := min(len(a.rec.Messages), endGlobal-a.rec.HotBaseMsgIdx)
		if liveEnd > liveStart {
			liveTail = a.rec.Messages[liveStart:liveEnd]
			tws := buildTurnWritesFromRecord(&SessionRecord{
				Messages:     liveTail,
				FileBalloons: a.rec.FileBalloons,
			}, 0)
			if _, err := a.store.v2.AppendTurns(rec.ID, tws); err != nil {
				m.Reply <- forkResult{Error: "Could not copy live turns: " + err.Error()}
				return
			}
		}
	}
	if endGlobal == 0 {
		rec.LastModel = ""
	} else {
		observed, sawAssistant := observeAssistantModel(liveTail)
		if !sawAssistant && diskUpTo > 0 {
			if forkEntries, rerr := a.store.v2.ReadTurnIndex(rec.ID); rerr == nil {
				for i := len(forkEntries) - 1; i >= 0; i-- {
					if len(liveTail) > 0 && forkEntries[i].FirstMsgIdx >= diskUpTo {
						continue
					}
					msgs, _, terr := a.store.v2.ReadTurnRange(rec.ID, forkEntries[i].TurnSeq, forkEntries[i].TurnSeq)
					if terr != nil {
						continue
					}
					if model, saw := observeAssistantModel(msgs); saw {
						observed = model
						sawAssistant = true
						break
					}
				}
			}
		}
		parentTotal := max(a.rec.TotalMsgs, a.rec.globalMsgCount())
		if observed != "" {
			rec.LastModel = observed
		} else if endGlobal < parentTotal {
			rec.LastModel = ""
		}
	}
	if err := a.store.writeMetaV2(rec.ID, recordMeta(rec)); err != nil {
		m.Reply <- forkResult{Error: "Could not save fork metadata: " + err.Error()}
		return
	}
	if a.search != nil {
		indexColdSessionIntoSearch(a.store, a.search, rec.ID)
	}
	committed = true
	m.Reply <- forkResult{NewID: rec.ID}
}

// cloneConversationHistoryForFork clones sourceRec's committed v2 disk turns,
// live in-memory hot tail, attachments, and compaction state into targetRec so
// a forked child session (e.g. invoke_subagent with fork: true) inherits the
// parent's full conversation prefix and warm KV-cache history without mutating
// the parent. Any trailing unmatched in-flight tool_use calls from a mid-turn
// fork are closed cleanly with a synthetic tool_result carrying closeText.
func cloneConversationHistoryForFork(st *diskStore, sourceRec *SessionRecord, targetRec *SessionRecord, closeText string) error {
	if st == nil || sourceRec == nil || targetRec == nil {
		return fmt.Errorf("fork source or target unavailable")
	}
	if closeText == "" {
		closeText = "Forked subagent spawned here"
	}

	entries, err := st.v2.ReadTurnIndex(sourceRec.ID)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read fork source turn index: %w", err)
	}
	diskMsgs := 0
	if len(entries) > 0 {
		diskMsgs = entries[len(entries)-1].LastMsgIdx + 1
	}

	liveEndGlobal := sourceRec.globalMsgCount()
	totalMsgs := max(diskMsgs, liveEndGlobal)
	maxTurn := max(sourceRec.TurnSeq, sourceRec.TotalTurns)
	if len(entries) > 0 && entries[len(entries)-1].TurnSeq > maxTurn {
		maxTurn = entries[len(entries)-1].TurnSeq
	}

	// Copy source attachments into target's session directory (best-effort).
	var copiedPaths map[string]string
	if len(sourceRec.Attachments) > 0 {
		attDir := filepath.Join(st.sessionsDir(), targetRec.ID, "attachments")
		copiedPaths = map[string]string{}
		for _, att := range sourceRec.Attachments {
			att.UploadKey = ""
			for _, pair := range []struct {
				src string
				dst *string
			}{{att.Path, &att.Path}, {att.TextPath, &att.TextPath}} {
				if pair.src == "" {
					continue
				}
				target := filepath.Join(attDir, filepath.Base(pair.src))
				if cerr := copyForkAttachment(pair.src, target); cerr != nil {
					continue
				}
				copiedPaths[pair.src] = target
				*pair.dst = target
			}
			targetRec.Attachments = append(targetRec.Attachments, att)
		}
	}

	if diskMsgs > 0 {
		if err := st.v2.CloneSessionUpTo(sourceRec.ID, targetRec.ID, diskMsgs); err != nil {
			return fmt.Errorf("clone session turns: %w", err)
		}
	}

	var liveTail []provider.Message
	if liveEndGlobal > diskMsgs {
		liveStart := max(0, diskMsgs-sourceRec.HotBaseMsgIdx)
		if liveStart < len(sourceRec.Messages) {
			liveTail = cloneMessages(sourceRec.Messages[liveStart:])
			if len(copiedPaths) > 0 {
				for i := range liveTail {
					liveTail[i].Content = forkContentPaths(liveTail[i].Content, copiedPaths)
				}
			}
		}
	}

	// Inspect trailing messages for any unmatched in-flight tool_use calls
	// (e.g. parent mid-turn calling invoke_subagent{fork: true}) and synthesize
	// matching tool_result blocks so Anthropic/OpenAI wire format stays valid.
	var tailCheck []provider.Message
	if len(liveTail) > 0 {
		tailCheck = liveTail
	} else if len(sourceRec.Messages) > 0 {
		tailCheck = sourceRec.Messages
	} else if len(entries) > 0 {
		lastSeq := entries[len(entries)-1].TurnSeq
		if msgs, _, rerr := st.v2.ReadTurnRange(sourceRec.ID, lastSeq, lastSeq); rerr == nil {
			tailCheck = msgs
		}
	}
	if synMsg, needSyn := buildSyntheticCloseToolResultWithText(tailCheck, max(1, maxTurn), closeText); needSyn {
		liveTail = append(liveTail, synMsg)
		totalMsgs++
	}

	if len(liveTail) > 0 {
		tws := buildTurnWritesFromRecord(&SessionRecord{Messages: liveTail}, 0)
		minNextTurn := 1
		if len(entries) > 0 {
			minNextTurn = entries[len(entries)-1].TurnSeq + 1
		}
		for i := range tws {
			if tws[i].TurnSeq < minNextTurn {
				tws[i].TurnSeq = minNextTurn
			}
			minNextTurn = tws[i].TurnSeq + 1
			if tws[i].TurnSeq > maxTurn {
				maxTurn = tws[i].TurnSeq
			}
		}
		if _, err := st.v2.AppendTurns(targetRec.ID, tws); err != nil {
			return fmt.Errorf("append forked live turns: %w", err)
		}
	}

	targetRec.TurnSeq = maxTurn
	targetRec.TotalTurns = maxTurn
	targetRec.TotalMsgs = totalMsgs
	targetRec.Compaction = core.TruncateCompaction(sourceRec.Compaction, totalMsgs)
	targetRec.LastDate = sourceRec.LastDate
	targetRec.LastMode = sourceRec.LastMode
	targetRec.LastModel = sourceRec.LastModel
	targetRec.Todos = nil
	targetRec.BgTasks = nil
	targetRec.Queue = nil
	targetRec.Turn = nil
	targetRec.Status = "idle"
	return nil
}

func buildSyntheticCloseToolResultWithText(msgs []provider.Message, turnIdx int, closeText string) (provider.Message, bool) {
	syn, ok := buildSyntheticCloseToolResult(msgs, turnIdx)
	if !ok {
		return syn, false
	}
	if closeText == "" {
		return syn, true
	}
	for i, c := range syn.Content {
		if tr, isTR := c.(provider.ToolResultBlock); isTR {
			tr.Content = []provider.Content{provider.TextBlock{Text: closeText}}
			syn.Content[i] = tr
		}
	}
	return syn, true
}

func (a *sessionActor) onRead(m readReqMsg) {
	ensureTranscriptIDs(a.rec)
	// Served from actor RAM / sessionstore window. Payloads are COPIES: the
	// caller reads off-goroutine, so handing out the live *SessionRecord
	// (or its backing array) is a data race.
	switch m.What {
	case "summary":
		meta := recordMeta(a.rec)
		m.Reply <- readResult{Payload: sessionListItem(summaryFromMeta(meta))}
	case "sessionData":
		block := a.queryHistoryBlock(historyQuery{
			BeforeTurn:   m.BeforeTurn,
			AfterTurn:    m.AfterTurn,
			AroundTurn:   m.AroundTurn,
			AroundMsgIdx: m.AroundMsgIdx,
		})
		p := stampHarnessSessionPayload(sessionPayloadWithBlock(a.rec, block), a.rec)
		for k, v := range a.clientOverlay() {
			p[k] = v
		}
		m.Reply <- readResult{Payload: p}
	case "session", "data":
		m.Reply <- readResult{Payload: cloneRecord(a.rec), Extra: a.clientOverlay()}
	case "history":
		msgs := a.rec.Messages
		if m.Limit > 0 && len(msgs) > m.Limit {
			msgs = msgs[len(msgs)-m.Limit:]
		}
		m.Reply <- readResult{Payload: cloneMessages(msgs)}
	case "historyBlock":
		block := a.queryHistoryBlock(historyQuery{
			BeforeTurn:   m.BeforeTurn,
			AfterTurn:    m.AfterTurn,
			AroundTurn:   m.AroundTurn,
			AroundMsgIdx: m.AroundMsgIdx,
		})
		m.Reply <- readResult{Payload: block}
	case "turnChanges":
		// Committed balloons + the LIVE preview of the running turn. The
		// live half is what keeps a mid-turn refresh (get_turn_changes)
		// from replacing the floating balloon with an empty list.
		brainDir := a.store.brainDir(a.id)
		swarmScratch := a.passiveSwarmScratchDir()
		balloons := a.rec.FileBalloons
		if a.rec.HotBaseTurn > 1 && a.store != nil && a.store.v2.HasV2Session(a.id) {
			if _, prefixBals, err := a.store.v2.ReadTurnRange(a.id, 1, a.rec.HotBaseTurn-1); err == nil && len(prefixBals) > 0 {
				merged := make([]filetrack.TurnChanges, 0, len(prefixBals)+len(balloons))
				merged = append(merged, prefixBals...)
				merged = append(merged, balloons...)
				balloons = merged
			}
		}
		out := map[string]any{
			"balloons": fileBalloonPayloads(stripBrainBalloonFiles(balloons, brainDir, swarmScratch)),
		}
		if a.state != stateIdle && a.state != statePersist && len(a.liveIncoming) > 0 {
			files := filetrack.PreviewChanged(dropBrainTracked(append([]filetrack.TrackedFile(nil), a.liveIncoming...), brainDir, swarmScratch), a.rec.CWD)
			if a.secrets != nil {
				files = redactChangedFiles(files, a.secrets.RedactText)
			}
			if len(files) > 0 {
				out["live"] = map[string]any{"turnIndex": a.rec.TurnSeq, "files": files}
			}
		}
		m.Reply <- readResult{Payload: out}
	default:
		m.Reply <- readResult{Error: "unknown read"}
	}
}

// clientOverlay is the actor-owned transient client state (V2-004): the
// outstanding human decision (if any) + the live turn overlay. Built in
// the actor's own loop, so it is ordered consistently with the stream
// events surrounding it. Never persisted.
func (a *sessionActor) clientOverlay() map[string]any {
	extra := a.transcriptOverlay()
	if p := a.pending; p != nil {
		switch p.kind {
		case "approval":
			pa := pendingApprovalPayload(p)
			if isChildSession(a.rec) {
				stampChildApprovalProvenance(pa, a.rec)
			}
			extra["pendingApproval"] = pa
		case "question":
			if p.question != nil {
				extra["question"] = map[string]any{"id": p.id, "questions": p.question.Questions}
			}
		}
	}
	if l := a.live; l != nil {
		if len(l.ToolStarts) > 0 {
			extra["toolStarts"] = l.ToolStarts
		}
		if len(l.ToolProgress) > 0 {
			extra["toolProgress"] = l.ToolProgress
		}
		if l.ThinkingStartedAt != 0 {
			extra["thinkingStartedAt"] = l.ThinkingStartedAt
		}
	}
	return extra
}

// onWALAppend applies one worker event to the in-memory record + WAL.
// Runs on the actor goroutine: single ownership, no locks.
func (a *sessionActor) onWALAppend(m walAppendMsg) {
	// Gen gate (B1): a zombie worker from a quarantined incarnation keeps
	// the same epoch but an older gen. Without this check its late appends
	// pass the epoch gate and are written into the NEW turn's WAL — durable
	// corruption. gen==0 is the legacy/pre-gen caller (tests, older wire
	// shapes) and is accepted.
	if m.gen != 0 && m.gen != a.gen {
		trace("actor.wal.stale", map[string]any{"sid": a.id, "gen": m.gen, "cur": a.gen})
		return
	}
	// State gate: apply worker appends while the turn owns the open WAL.
	// stateCancel is included on purpose — a cancelled worker still emits
	// its partial assistant message (agent preserves visible text on abort)
	// before exiting, and dropping it lost that content (v1 kept it).
	if a.state != stateRunning && a.state != stateAwaitAppr && a.state != stateAwaitQ && a.state != stateCancel {
		return
	}
	a.touch()
	ev := m.ev
	switch ev.Type {
	case walTypeMsg:
		if len(ev.Msg) > 0 {
			// Hydrate through core (content blocks are interfaces —
			// plain Unmarshal yields nil Content and drops the text).
			if msg, err := core.HydrateMessageObject(ev.Msg); err == nil {
				msg = a.externalizeMsg(msg)
				a.rec.Messages = append(a.rec.Messages, msg)
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				if msg.TurnIndex > a.rec.TotalTurns {
					a.rec.TotalTurns = msg.TurnIndex
				}
				a.transcriptCommitted(msg)
				if m.gen != 0 && m.gen == a.gen {
					a.workerInStep = true
				}
			} else {
				fmt.Printf("[WARN] session %s: bad WAL msg: %v\n", a.id, err)
			}
		}
	case walTypeUsage:
		if ev.Usage != nil {
			a.rec.Usage = *ev.Usage
		}
		if ev.Context != nil {
			a.rec.Context = ev.Context
		}
	case walTypeTodos:
		a.rec.Todos = append([]tools.TodoItem{}, ev.Todos...)
	case walTypeCompaction:
		if ev.Compaction != nil {
			a.rec.Compaction = ev.Compaction.Clone()
		}
		if ev.Usage != nil {
			a.rec.Usage = *ev.Usage
		}
		if ev.Context != nil {
			a.rec.Context = ev.Context
		}
	case walTypeIncoming:
		// Tracker snapshot for the LIVE file-changes view: keep it so a
		// mid-turn get_turn_changes can rebuild the live balloon.
		a.liveIncoming = append([]filetrack.TrackedFile(nil), ev.Incoming...)
	case walTypeQueue, walTypeTitle, walTypeModel, walTypeOptions, walTypeTurnState, walTypeMeta, walTypeAttach, walTypeWidgets, walTypeSessionGrants, walTypeBgTask, walTypeBgChunk, walTypeBgFinish, walTypeGoal:
		a.applyControlWAL(ev)
	}
	a.rec.UpdatedAt = time.Now().UnixMilli()
	trace("actor.wal", map[string]any{"sid": a.id, "type": ev.Type, "turn": a.rec.TurnSeq, "msgs": len(a.rec.Messages)})
	a.saveOrAppend(ev)
}

// applyControlWAL applies non-transcript WAL events to the record.
func (a *sessionActor) applyControlWAL(ev walEvent) {
	switch ev.Type {
	case walTypeQueue:
		a.rec.Queue = append([]QueuedMessage(nil), ev.Queue...)
	case walTypeTitle:
		if ev.Title != "" {
			a.rec.Title = ev.Title
		}
		if ev.TitleSource != "" {
			a.rec.TitleSource = ev.TitleSource
		}
	case walTypeModel:
		if ev.Model != "" {
			a.rec.Model = ev.Model
		}
	case walTypeOptions:
		if ev.Options != nil {
			a.rec.Options = *ev.Options
		}
	case walTypeTurnState:
		if a.rec.Turn != nil && ev.TurnStatus != "" {
			a.rec.Turn.Status = ev.TurnStatus
		}
	case walTypeAttach:
		a.rec.Attachments = append([]AttachmentRef(nil), ev.Attachments...)
	case walTypeWidgets:
		a.rec.Widgets = append([]tools.WidgetFile(nil), ev.Widgets...)
	case walTypeSessionGrants:
		a.rec.SessionGrants = append([]tools.PermissionRule(nil), ev.SessionGrants...)
	case walTypeBgTask, walTypeBgChunk, walTypeBgFinish:
		a.applyBgWAL(ev)
	case walTypeGoal:
		if ev.ClearGoal {
			a.rec.Goal = nil
		} else if ev.Goal != nil {
			a.rec.Goal = ev.Goal.Clone()
		}
	case walTypeMeta:
		if ev.Pinned != nil {
			a.rec.Pinned = *ev.Pinned
		}
		if ev.Jailed != nil {
			a.rec.Jailed = *ev.Jailed
		}
		if ev.TodosOpen != nil {
			v := *ev.TodosOpen
			a.rec.TodosOpen = &v
		}
		// Commit marker / deadline persistence + LastDate/LastMode/LastModel (date/mode/model
		// directives fire once per change).
		if ev.LastDate != "" {
			a.rec.LastDate = ev.LastDate
		}
		if ev.LastMode != "" {
			a.rec.LastMode = ev.LastMode
		}
		if ev.LastModel != "" {
			a.rec.LastModel = ev.LastModel
		}
		if ev.AttentionSeq != nil {
			a.rec.AttentionSeq = *ev.AttentionSeq
		}
		if ev.SeenSeq != nil {
			a.rec.SeenSeq = *ev.SeenSeq
		}
		if ev.AttentionKind != nil {
			a.rec.AttentionKind = *ev.AttentionKind
		}
	}
}

// onWorkerApprovalReq moves to awaitingApproval, emits the WS request and
// arms the 15-min timer. The worker blocks on m.reply until the human
// answers, the timer fires, or the turn is cancelled.
func (a *sessionActor) onWorkerApprovalReq(m workerApprovalReqMsg) {
	if m.gen != a.gen || a.persistErr != nil || (a.state != stateRunning) {
		m.reply <- approvalOutcome{stale: true}
		return
	}
	options := normalizedOptions(a.rec.Options)
	effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	effectiveRules := a.effectivePermissionRules()
	sensitiveReadPol, shellPipePol := a.guardPolicies()
	syncOutcome := func(o approvalOutcome) approvalOutcome {
		o.effectiveRules = effectiveRules
		o.hasPolicySync = true
		o.accessMode = effAccess
		o.sensitiveDaemonReadPolicy = sensitiveReadPol
		o.shellPipeToInterpreterPolicy = shellPipePol
		return o
	}

	var reqMeta *tools.ToolApprovalMeta
	forceHuman := false
	if m.secretPrompt {
		// Ask-mode secrets ALWAYS prompt the user regardless of access mode
		// (even in "full" / YOLO mode) and never accept persistent grants.
		if m.meta != nil {
			cp := *m.meta
			cp.CanAllowSession = false
			cp.CanAllowAlways = false
			cp.ProposedRule = nil
			cp.AlternateRule = nil
			reqMeta = &cp
		}
	} else if m.midExec {
		if m.meta != nil {
			cp := *m.meta
			reqMeta = &cp
		}
		if reqMeta != nil && isHarnessAssistantRecord(a.rec) && (reqMeta.Capability == "fs_read" || reqMeta.Capability == "fs_write") {
			resolvedTarget := resolveMidExecTarget(a.rec.CWD, reqMeta.Target)
			if tools.IsHardBlockedDaemonSecretPath(reqMeta.Target) || (resolvedTarget != "" && tools.IsHardBlockedDaemonSecretPath(resolvedTarget)) {
				m.reply <- syncOutcome(approvalOutcome{
					approved: false,
					decision: "deny",
					reason:   fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", reqMeta.Target),
					meta:     reqMeta,
				})
				return
			}
		}
		guardDenyReason, guardRequiresAsk, activeGuardKind := midExecGuardStatus(reqMeta, a.rec.CWD, sensitiveReadPol, shellPipePol)
		if guardDenyReason != "" {
			m.reply <- syncOutcome(approvalOutcome{
				approved: false,
				decision: "deny",
				reason:   guardDenyReason,
				meta:     reqMeta,
			})
			return
		}
		if reqMeta != nil {
			reqMeta.GuardKind = activeGuardKind
		}
		explicitAsk := false
		if reqMeta != nil {
			if effRule, r := tools.MatchRules(effectiveRules, reqMeta.Capability, reqMeta.Target, a.rec.CWD); effRule == "deny" {
				m.reply <- syncOutcome(approvalOutcome{
					approved: false,
					decision: "deny",
					reason:   fmt.Sprintf("Permission denied by rule %q", r.Pattern),
					meta:     reqMeta,
				})
				return
			} else if effRule == "ask" {
				explicitAsk = true
			}
			if !explicitAsk && !guardRequiresAsk && midExecRuleAllows(effectiveRules, reqMeta.Capability, reqMeta.Target, a.rec.CWD) {
				m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
				return
			}
		}
		if effAccess == "full" && !explicitAsk && !guardRequiresAsk {
			m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
			return
		}
	} else {
		canonArgs, canonErr := canonicalizeToolArgs(m.args)
		if canonErr != nil {
			m.reply <- syncOutcome(approvalOutcome{
				approved: false,
				decision: "deny",
				reason:   fmt.Sprintf("invalid tool arguments: %v", canonErr),
			})
			return
		}
		m.args = canonArgs
		if reason := modeToolRestriction(options.Mode, m.tool); reason != "" {
			m.reply <- syncOutcome(approvalOutcome{reason: reason})
			return
		}
		store := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
		eff, err := skills.ResolveWithOptions(store, a.rec.Skills, options.Mode, skills.ResolveOptions{
			AllowInternalNever: isChildSession(a.rec) || isHarnessAssistantRecord(a.rec) || isAppBuilderRecord(a.rec),
		})
		if err != nil {
			m.reply <- syncOutcome(approvalOutcome{reason: "skill policy: " + err.Error()})
			return
		}
		if reason := hardDeniedToolReason(
			m.tool,
			a.rec.SessionKind,
			a.rec.AgentRole,
			a.rec.AgentProfile,
			a.rec.Depth,
			isReadOnlySubagent(a.rec),
			a.rec.Skills,
		); reason != "" {
			m.reply <- syncOutcome(approvalOutcome{reason: reason})
			return
		}
		if !skills.IsMCPTool(m.tool) {
			if reason := skillsArgRestriction(eff, m.tool, m.args); reason != "" {
				m.reply <- syncOutcome(approvalOutcome{reason: reason})
				return
			}
		}
		if m.tool == "checkpoint" || m.tool == completionToolName || m.tool == messageUserToolName {
			m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
			return
		}
		if m.tool == "goal" {
			if isChildSession(a.rec) {
				m.reply <- syncOutcome(approvalOutcome{reason: "tool \"goal\" is only available to the root session agent"})
				return
			}
			if !a.hasActiveGoal() {
				m.reply <- syncOutcome(approvalOutcome{reason: "tool \"goal\" is only available while a goal is active"})
				return
			}
			m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
			return
		}
		if m.tool == "use_skill" {
			switch verdict, reason := useSkillUsableGateForSessionWithStore(store, a.rec.Skills, options.Mode, a.rec.SessionKind, m.args); verdict {
			case "approve":
				m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
				return
			case "ask":
				forceHuman = true
				reqMeta = &tools.ToolApprovalMeta{
					Capability: "tool",
					Target:     extractUseSkillTarget(m.args),
					Reason:     "Skill requires approval before activation",
					Risk:       "low",
					AccessMode: effAccess,
				}
			default: // refuse
				m.reply <- syncOutcome(approvalOutcome{reason: reason})
				return
			}
		}
		if !forceHuman {
			if skills.IsMCPTool(m.tool) {
				hasActiveMCP := len(ActiveServersForSession(a.mcpSup, a.plugins, a.rec.CWD)) > 0
				mcpPol := effectiveMCPToolDecision(eff, m.tool, hasActiveMCP)
				if mcpPol == skills.PolicyDeny {
					m.reply <- syncOutcome(approvalOutcome{reason: "MCP tool denied by active skill policy or no active MCP server"})
					return
				}
				srvName, targetTool, liveErr := a.resolveMCPCallTarget(m.tool, m.args, m.mcpBinding)
				if liveErr != nil {
					m.reply <- syncOutcome(approvalOutcome{
						approved: false,
						decision: "deny",
						reason:   liveErr.Error(),
					})
					return
				}
				// mcp_tool_schema is read-only metadata inspection (talk-mode
				// equivalent of reading <root>/mcp/<srv>/<tool>.json): allow
				// unless explicitly denied by an mcp/tool deny rule.
				if m.tool == "mcp_tool_schema" {
					if effRule, r := tools.MatchRules(effectiveRules, "mcp", srvName+"/"+targetTool, a.rec.CWD); effRule == "deny" {
						m.reply <- syncOutcome(approvalOutcome{approved: false, decision: "deny", reason: fmt.Sprintf("Blocked by permission rule %q", r.Pattern)})
						return
					}
					if effRule, r := tools.MatchRules(effectiveRules, "tool", "mcp_tool_schema", a.rec.CWD); effRule == "deny" {
						m.reply <- syncOutcome(approvalOutcome{approved: false, decision: "deny", reason: fmt.Sprintf("Blocked by permission rule %q", r.Pattern)})
						return
					}
					m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
					return
				}
				// Evaluate strictly through Kind: "mcp" (Deny > Ask > Allow;
				// tool: "call_mcp_tool" rules never bypass Kind: "mcp").
				eval := tools.EvaluateMCPToolCall(srvName, targetTool, effAccess, effectiveRules)
				switch eval.Verdict {
				case tools.VerdictDeny:
					reason := eval.Meta.Reason
					if reason == "" {
						reason = fmt.Sprintf("Blocked by permission policy for mcp: %s", eval.Meta.Target)
					}
					m.reply <- syncOutcome(approvalOutcome{
						approved: false,
						decision: "deny",
						reason:   reason,
						meta:     &eval.Meta,
					})
					return
				case tools.VerdictAllow:
					m.reply <- syncOutcome(approvalOutcome{
						approved: true,
						decision: "once",
					})
					return
				default:
					cp := eval.Meta
					reqMeta = &cp
				}
			} else {
				sp := skillsApproval(eff, m.tool, m.args)
				if sp == skills.PolicyDeny {
					m.reply <- syncOutcome(approvalOutcome{reason: "tool denied by the active skill policy"})
					return
				}
				if m.tool == "question" || m.tool == "todo" || m.tool == "session_history" {
					if effRule, r := tools.MatchRules(effectiveRules, "tool", m.tool, a.rec.CWD); effRule == "deny" {
						m.reply <- syncOutcome(approvalOutcome{reason: fmt.Sprintf("Blocked by permission rule %q", r.Pattern)})
						return
					}
					m.reply <- syncOutcome(approvalOutcome{approved: true, decision: "once"})
					return
				}
				ro := (eff.ToolDecision("write") == skills.PolicyDeny && eff.ToolDecision("edit") == skills.PolicyDeny) || isReadOnlySubagent(a.rec)
				evalAccess := effAccess
				if sp == skills.PolicyYolo && !eff.AskAutoApprove && evalAccess == "ask" {
					evalAccess = "auto"
				}
				if isHarnessAssistantRecord(a.rec) {
					if blocked := harnessHardBlockedToolPath(m.tool, m.args, a.rec.CWD); blocked != "" {
						m.reply <- syncOutcome(approvalOutcome{
							approved: false,
							decision: "deny",
							reason:   fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", blocked),
						})
						return
					}
				}
				policyOpts := a.buildToolPolicyOptions(&eff)
				eval := tools.EvaluateToolCallWithOptions(m.tool, m.args, evalAccess, a.rec.CWD, a.brainDir(), ro, effectiveRules, policyOpts)
				switch eval.Verdict {
				case tools.VerdictDeny:
					reason := eval.Meta.Reason
					if reason == "" {
						reason = fmt.Sprintf("Blocked by permission policy for %s: %s", eval.Meta.Capability, eval.Meta.Target)
					}
					m.reply <- syncOutcome(approvalOutcome{
						approved: false,
						decision: "deny",
						reason:   reason,
						meta:     &eval.Meta,
					})
					return
				case tools.VerdictAllow:
					m.reply <- syncOutcome(approvalOutcome{
						approved:   true,
						decision:   "once",
						callGrants: eval.Meta.CallGrants,
					})
					return
				default:
					cp := eval.Meta
					reqMeta = &cp
				}
			}
		}
	}

	// The browser returns callId; use that identity for both sides.
	if m.callID != "" {
		m.id = m.callID
	}
	a.touch()
	a.approvalWaiters[m.id] = m.reply
	trace("actor.wait", map[string]any{"sid": a.id, "kind": "approval", "id": m.id, "tool": m.tool, "midExec": m.midExec})
	a.enterAwait("approval", m.id, nil)
	a.pending.tool = m.tool
	a.pending.args = m.args
	a.pending.meta = reqMeta
	a.pending.mcpBinding = m.mcpBinding
	a.pending.midExec = m.midExec
	a.pending.secretPrompt = m.secretPrompt
	a.pending.forceHuman = forceHuman
	if isChildSession(a.rec) && a.subagents != nil && a.rec.SessionKind == SessionKindSubagent {
		a.subagents.OnChildApprovalState(a.id, true)
	}
	if a.swarms != nil && a.rec.SessionKind == SessionKindSwarmWorker {
		a.swarms.OnMemberApprovalState(a.rec.SwarmID, a.id, true)
	}
	a.emit(approvalEventPayload(a.hostID(), a.id, m.id, m.tool, m.args, reqMeta))
}

// onWorkerQuestionReq: same for the question tool.
func (a *sessionActor) onWorkerQuestionReq(m workerQuestionReqMsg) {
	if m.gen != a.gen || (a.state != stateRunning) {
		m.reply <- questionOutcome{stale: true}
		return
	}
	a.touch()
	trace("actor.wait", map[string]any{"sid": a.id, "kind": "question", "id": m.id})
	a.questionWaiters[m.id] = m.reply
	var rec [][]string
	for _, q := range m.req.Questions {
		if len(q.Options) > 0 {
			rec = append(rec, []string{q.Options[0].Label})
		} else {
			rec = append(rec, nil)
		}
	}
	a.enterAwait("question", m.id, rec)
	a.pending.question = &m.req
	a.emit(map[string]any{"type": "question_request", "sessionId": a.id, "questionId": m.id, "question": map[string]any{"id": m.id, "questions": m.req.Questions}})
}

// wakeApprovalOutcome delivers the human decision to the blocked worker.
func (a *sessionActor) wakeApprovalOutcome(id string, out approvalOutcome) {
	ch, ok := a.approvalWaiters[id]
	if !ok {
		trace("actor.waiter.lost", map[string]any{"sid": a.id, "kind": "approval", "id": id})
		return
	}
	delete(a.approvalWaiters, id)
	select {
	case ch <- out:
	default:
	}
}

func (a *sessionActor) brainDir() string {
	if a == nil || a.store == nil || a.id == "" {
		return ""
	}
	return a.store.brainDir(a.id)
}

func (a *sessionActor) configDir() string {
	if a != nil && a.supCfg != nil && a.supCfg.configDir != "" {
		return a.supCfg.configDir
	}
	if a != nil && a.store != nil {
		return a.store.dataDir
	}
	return ""
}

func (a *sessionActor) globalPermissionRules() []tools.PermissionRule {
	if a == nil || a.supCfg == nil {
		return nil
	}
	if cfg := a.supCfg.load(); cfg != nil && len(cfg.Settings.PermissionRules) > 0 {
		return append([]tools.PermissionRule(nil), cfg.Settings.PermissionRules...)
	}
	return nil
}

func (a *sessionActor) effectivePermissionRules() []tools.PermissionRule {
	global := a.globalPermissionRules()
	var session []tools.PermissionRule
	if a != nil && a.rec != nil && len(a.rec.SessionGrants) > 0 {
		session = a.rec.SessionGrants
	}
	if len(global) == 0 && len(session) == 0 {
		return nil
	}
	out := make([]tools.PermissionRule, 0, len(session)+len(global))
	out = append(out, session...)
	out = append(out, global...)
	return out
}

func applyApprovalMetaToMap(dst map[string]any, meta *tools.ToolApprovalMeta) {
	if meta == nil {
		return
	}
	if meta.Capability != "" {
		dst["capability"] = meta.Capability
	}
	if meta.Target != "" {
		dst["target"] = meta.Target
	}
	if meta.Reason != "" {
		dst["reason"] = meta.Reason
	}
	if meta.Risk != "" {
		dst["risk"] = meta.Risk
	}
	if meta.AccessMode != "" {
		dst["accessMode"] = meta.AccessMode
	}
	if meta.GuardKind != "" {
		dst["guardKind"] = meta.GuardKind
	}
	if meta.ProposedRule != nil {
		dst["proposedRule"] = meta.ProposedRule
	}
	if meta.AlternateRule != nil {
		dst["alternateRule"] = meta.AlternateRule
	}
	dst["canAllowSession"] = meta.CanAllowSession
	dst["canAllowAlways"] = meta.CanAllowAlways
}

func (a *sessionActor) mcpCacheDir() string {
	if a == nil || a.store == nil {
		return ""
	}
	return filepath.Join(a.store.rootDir(), "mcp")
}

func (a *sessionActor) pdfCacheDir() string {
	if a == nil || a.store == nil {
		return ""
	}
	return filepath.Join(a.store.rootDir(), "pdf_cache")
}

func (a *sessionActor) swarmScratchDirWithEff(eff *skills.Effective) string {
	if a == nil || a.rec == nil || a.swarms == nil {
		return ""
	}
	return resolveSwarmScratchDir(a.swarms, a.id, a.rec.SessionKind, a.rec.SwarmID, a.rec.Skills, eff)
}

func (a *sessionActor) passiveSwarmScratchDir() string {
	if a == nil || a.rec == nil || a.store == nil {
		return ""
	}
	return passiveSwarmScratchDir(a.store.rootDir(), a.id, a.rec.SessionKind, a.rec.SwarmID, a.rec.Skills, nil, a.swarms)
}

// resolveMCPCallTarget resolves an MCP bridge or eager tool invocation to its
// canonical (serverName, targetTool) pair using structured metadata (NEVER
// splitting eager wire names on `_`) while performing a live re-check of
// server enablement, tool enablement, AppOnly, and Workspace Trust digests.
func (a *sessionActor) resolveMCPCallTarget(tool string, args json.RawMessage, registeredBinding *mcpToolBinding) (serverName, targetTool string, err error) {
	switch tool {
	case "call_mcp_tool", "mcp_tool_schema":
		var in struct {
			ServerName string `json:"server_name"`
			ToolName   string `json:"tool_name"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", "", fmt.Errorf("invalid MCP arguments: %v", err)
		}
		srv, rt, verr := ValidateLiveMCPCall(a.mcpSup, a.plugins, a.rec.CWD, in.ServerName, in.ToolName)
		if verr != nil {
			return "", "", verr
		}
		return srv.Spec.Name, rt.Tool.Name, nil
	case "list_resources":
		var in struct {
			ServerName string `json:"server_name"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", "", fmt.Errorf("invalid MCP arguments: %v", err)
		}
		srv, _, verr := ValidateLiveMCPCall(a.mcpSup, a.plugins, a.rec.CWD, in.ServerName, "")
		if verr != nil {
			return "", "", verr
		}
		return srv.Spec.Name, "$list_resources", nil
	case "read_resource":
		var in struct {
			ServerName string `json:"server_name"`
			URI        string `json:"uri"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", "", fmt.Errorf("invalid MCP arguments: %v", err)
		}
		srv, _, verr := ValidateLiveMCPCall(a.mcpSup, a.plugins, a.rec.CWD, in.ServerName, "")
		if verr != nil {
			return "", "", verr
		}
		return srv.Spec.Name, "$read_resource", nil
	default:
		var binding mcpToolBinding
		if registeredBinding != nil && registeredBinding.ServerID != "" {
			binding = *registeredBinding
		} else {
			var ok bool
			binding, ok = ResolveEagerWireTool(a.mcpSup, a.plugins, a.rec.CWD, tool)
			if !ok {
				return "", "", fmt.Errorf("MCP tool %q is no longer available", tool)
			}
		}
		srv, rt, verr := ValidateLiveMCPCall(a.mcpSup, a.plugins, a.rec.CWD, binding.ServerID, binding.RemoteToolName)
		if verr != nil {
			return "", "", verr
		}
		return srv.Spec.Name, rt.Tool.Name, nil
	}
}

func approvalEventPayload(hostID, sessionID, callID, tool string, args json.RawMessage, meta *tools.ToolApprovalMeta) map[string]any {
	ev := map[string]any{
		"type":      "tool_approval_request",
		"sessionId": sessionID,
		"callId":    callID,
		"tool":      tool,
		"args":      args,
	}
	if hostID != "" {
		ev["hostId"] = hostID
	}
	applyApprovalMetaToMap(ev, meta)
	return ev
}

func pendingApprovalPayload(p *pendingAsk) map[string]any {
	m := map[string]any{
		"callId":   p.id,
		"tool":     p.tool,
		"args":     p.args,
		"deadline": p.deadline,
	}
	applyApprovalMetaToMap(m, p.meta)
	return m
}

func extractUseSkillTarget(raw json.RawMessage) string {
	var body struct {
		Name string `json:"name"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &body) == nil && strings.TrimSpace(body.Name) != "" {
		return strings.TrimSpace(body.Name)
	}
	return "use_skill"
}

func (a *sessionActor) wakeQuestion(id string, answers [][]string) {
	ch, ok := a.questionWaiters[id]
	if !ok {
		trace("actor.waiter.lost", map[string]any{"sid": a.id, "kind": "question", "id": id})
		return
	}
	delete(a.questionWaiters, id)
	select {
	case ch <- questionOutcome{answers: answers}:
	default:
	}
}

// applyBgWAL applies bg WAL events to the record (replay + live path).
func (a *sessionActor) applyBgWAL(ev walEvent) {
	switch ev.Type {
	case walTypeBgTask:
		if ev.BgTask != nil {
			upsertBgTask(a.rec, ev.BgTask)
		}
	case walTypeBgChunk:
		if ev.BgChunk != nil {
			applyBgChunk(a.rec, ev.BgChunk.JobID, ev.BgChunk.Text, bgLiveCap)
		}
	case walTypeBgFinish:
		if ev.BgFinish != nil {
			applyBgFinish(a.rec, ev.BgFinish)
		}
	}
}

// onBgTaskRegister registers a session-global bg task.
func (a *sessionActor) onBgTaskRegister(m bgTaskRegisterMsg) {
	a.touch()
	if findBgTask(a.rec, m.JobID) < 0 {
		startedAt := m.StartedAt
		if startedAt <= 0 {
			startedAt = time.Now().UnixMilli() - 10000
		}
		clippedLabel := tools.ClipLabel(m.Label)
		clippedCmd := tools.ClipLabel(m.Command)
		if clippedLabel == "" {
			clippedLabel = clippedCmd
		}
		task := &BgTask{ID: m.JobID, Kind: m.Kind, Label: clippedLabel, Command: clippedCmd, Status: BgStatusRunning, StartedAt: startedAt}
		upsertBgTask(a.rec, task)
		a.saveOrAppend(walEvent{Type: walTypeBgTask, BgTask: task})
		a.pingChange()
		ev := map[string]any{"type": "bg_task_registered", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "kind": m.Kind, "label": clippedLabel, "startedAt": task.StartedAt}
		if clippedCmd != "" {
			ev["command"] = clippedCmd
		}
		a.emit(ev)
	}
	a.notifySwarmBgChanged()
	if m.Reply != nil {
		select {
		case m.Reply <- bgTaskRegisterResult{}:
		default:
		}
	}
}

// onBgTaskChunk appends output to the session display tail. RAM is immediate
// and persistence is immediate too, while the runner/brain logs retain the
// complete output for recovery and inspection.
func (a *sessionActor) onBgTaskChunk(m bgTaskChunkMsg) {
	if m.Text == "" {
		return
	}
	if findBgTask(a.rec, m.JobID) < 0 {
		// The record may have lost the task (meta rewrite, crash window):
		// rebuild it from the runner's durable state before dropping the
		// chunk — the chunk is the only live copy of this output.
		if _, err := a.restoreRunnerTask(m.JobID); err != nil || findBgTask(a.rec, m.JobID) < 0 {
			trace("bg.chunk.dropped", map[string]any{"sid": a.id, "job": m.JobID})
			return
		}
	}
	a.touch()
	// Line math carries across chunk splits: a chunk continuing a partial
	// line adds one fewer line, and `from` counts only the NEW lines (a
	// mid-line split must not shift numbering). Seq is the authoritative
	// ordering for the client join.
	i := findBgTask(a.rec, m.JobID)
	partial := a.rec.BgTasks[i].Content != "" && !strings.HasSuffix(a.rec.BgTasks[i].Content, "\n")
	added := int64(countLines(m.Text))
	if partial {
		added--
	}
	applyBgChunk(a.rec, m.JobID, m.Text, bgLiveCap)
	if i := findBgTask(a.rec, m.JobID); i >= 0 {
		t := &a.rec.BgTasks[i]
		from := t.TotalLines - added + 1
		if from < 1 {
			from = 1
		}
		a.emit(map[string]any{"type": "bg_output", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "text": m.Text,
			"from": from, "total": t.TotalLines, "fromByte": t.TotalBytes - int64(len(m.Text)), "totalBytes": t.TotalBytes, "seq": t.Seq})
	}
	if err := a.saveOrAppend(walEvent{Type: walTypeBgChunk, BgChunk: &BgChunk{JobID: m.JobID, Text: m.Text}}); err == nil {
		a.bgDirty = false
		if a.wal == nil {
			a.pingChange()
		}
	} else {
		a.bgDirty = true
	}
}

// onBgTaskFinish marks a BgTask terminal and persists its display snapshot;
// the complete runner/brain logs remain available for recovery and reading.
func (a *sessionActor) onBgTaskFinish(m bgTaskFinishMsg) {
	defer a.notifySwarmBgChanged()
	i := findBgTask(a.rec, m.JobID)
	if i < 0 {
		return
	}
	// Cancelled is final and wins: the runner's death rattle (killed →
	// error) arrives after the user's Stop and must not overwrite it.
	if a.rec.BgTasks[i].Status == BgStatusCancelled && m.Status != BgStatusCancelled {
		return
	}
	a.touch()
	fin := &BgFinish{JobID: m.JobID, Status: m.Status, ExitCode: m.ExitCode, EndedAt: time.Now().UnixMilli()}
	applyBgFinish(a.rec, fin)
	a.bgDirty = false
	if err := a.saveOrAppend(walEvent{Type: walTypeBgFinish, BgFinish: fin}); err == nil {
		a.pingChange()
	}
	a.emit(map[string]any{"type": "bg_task_finished", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "status": m.Status, "exitCode": m.ExitCode})
}

// onBgTaskRead pages a BgTask's content for bg_check.
func (a *sessionActor) onBgTaskRead(m bgTaskReadMsg) {
	res := bgTaskReadResult{}
	i := findBgTask(a.rec, m.JobID)
	if i < 0 {
		if _, err := a.restoreRunnerTask(m.JobID); err == nil {
			i = findBgTask(a.rec, m.JobID)
		}
	}
	if i < 0 {
		res.Error = "unknown background task " + m.JobID + "." + listBgTaskIDs(a.rec)
	} else {
		t := &a.rec.BgTasks[i]
		res.Found = true
		res.Kind = t.Kind
		res.Label = t.Label
		res.Command = t.Command
		res.Status = t.Status
		res.ExitCode = t.ExitCode
		res.Total = t.TotalLines
		res.Dropped = t.DroppedLines
		text, from, to, trunc := bgReadPage(t, m.Offset, m.Limit)
		res.Text = text
		res.From = from
		res.To = to
		res.Truncated = trunc
	}
	if m.Reply != nil {
		select {
		case m.Reply <- res:
		default:
		}
	}
}

// onBgTaskList answers the running background tasks for live-state
// reminders (turn reminder, summary notices, finish-blocked warning).
func (a *sessionActor) onBgTaskList(m bgTaskListMsg) {
	if m.Reply == nil {
		return
	}
	select {
	case m.Reply <- bgTaskListResult{Tasks: runningBgTasks(a.rec.BgTasks)}:
	default:
	}
}

// hasOpenToolBatch reports whether msgs ends in an incomplete assistant
// tool-call batch (one or more client ToolCallBlocks on the latest assistant
// message lack a matching subsequent ToolResultBlock).
func hasOpenToolBatch(msgs []provider.Message) bool {
	satisfied := map[string]bool{}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		switch m.Role {
		case provider.RoleTool:
			for _, c := range m.Content {
				if tr, ok := c.(provider.ToolResultBlock); ok && tr.CallID != "" {
					satisfied[tr.CallID] = true
				}
			}
		case provider.RoleAssistant:
			for _, c := range m.Content {
				if tc, ok := c.(provider.ToolCallBlock); ok && !tc.Server && tc.ID != "" {
					if !satisfied[tc.ID] {
						return true
					}
				}
			}
			return false
		case provider.RoleUser:
			// Skip already-interleaved synthetic notices (e.g. legacy transcripts)
			// so an open tool batch behind them is still recognized.
			if m.Meta != nil && (m.Meta["background_delivery"] != "" || m.Meta["subagent_delivery"] != "" || m.Meta["swarm_delivery"] != "" || m.Meta["goal_delivery"] != "" || m.Meta["model_switch"] != "" || m.Meta[skillNoticeMetaKey] != "") {
				continue
			}
			return false
		default:
			return false
		}
	}
	return false
}

// shouldDeferRunningNotice reports whether a mid-turn notice must wait for the
// worker's next workerRefreshMsg boundary instead of appending directly to
// a.rec.Messages/WAL right now. Deferring whenever a tool batch is open OR a
// live worker step is in flight prevents RoleUser notices from splitting a
// tool_use -> tool_result batch or drifting message indices between worker RAM
// and disk/WAL (which would also invalidate EvictedImages index keys).
func (a *sessionActor) shouldDeferRunningNotice() bool {
	if a.rec == nil {
		return false
	}
	return a.workerInStep || hasOpenToolBatch(a.rec.Messages)
}

func (a *sessionActor) enqueueDeferredNotice(n deferredNotice) {
	for i := range a.deferredNotices {
		cur := &a.deferredNotices[i]
		if cur.kind != n.kind {
			continue
		}
		switch n.kind {
		case "bg":
			if cur.bg.JobID == n.bg.JobID {
				return
			}
		case "subagent":
			if cur.subagent.NoticeID == n.subagent.NoticeID {
				return
			}
		case "skill":
			if cur.skill == n.skill {
				return
			}
		case "swarm":
			if cur.swarm.WakeID == n.swarm.WakeID || (n.swarm.Seq > 0 && cur.swarm.Seq == n.swarm.Seq) {
				return
			}
		case "goal":
			if n.goal.dedupKey != "" && cur.goal.dedupKey == n.goal.dedupKey {
				return
			}
		}
	}
	if n.kind == "swarm" && n.swarm.Seq > 0 {
		for i := range a.deferredNotices {
			if a.deferredNotices[i].kind == "swarm" && a.deferredNotices[i].swarm.Seq > n.swarm.Seq {
				a.deferredNotices = append(a.deferredNotices, deferredNotice{})
				copy(a.deferredNotices[i+1:], a.deferredNotices[i:])
				a.deferredNotices[i] = n
				return
			}
		}
	}
	a.deferredNotices = append(a.deferredNotices, n)
}

func (a *sessionActor) dropTurnScopedDeferredNotices() {
	if len(a.deferredNotices) == 0 {
		return
	}
	kept := a.deferredNotices[:0]
	for _, item := range a.deferredNotices {
		if item.kind == "goal" {
			if a.hasActiveGoal() && !a.isGoalWrapUp() && strings.TrimSpace(item.goal.text) != "" {
				a.appendPendingGoalReminder(item.goal.text)
			}
			continue
		}
		if item.kind == "skill" || item.kind == "swarm" {
			continue
		}
		kept = append(kept, item)
	}
	if len(kept) == 0 {
		a.deferredNotices = nil
	} else {
		a.deferredNotices = kept
	}
}

// flushDeferredNoticesForRefresh atomically persists and acknowledges any
// deferred notices at the workerRefreshMsg synchronization boundary — right
// after every walAppendMsg for the completed step/tool batch has landed in
// a.rec.Messages and immediately before returning context to the worker.
func (a *sessionActor) flushDeferredNoticesForRefresh() {
	if len(a.deferredNotices) == 0 || a.rec == nil || hasOpenToolBatch(a.rec.Messages) {
		return
	}
	killed, _ := a.isKilledChild()
	var remaining []deferredNotice
	changed := false
	for i, item := range a.deferredNotices {
		switch item.kind {
		case "bg":
			m := item.bg
			if killed {
				a.ackNotice(m.JobID)
				continue
			}
			if _, err := a.restoreRunnerTask(m.JobID); err != nil {
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			if a.noticeDelivered(m.JobID) {
				a.ackNotice(m.JobID)
				continue
			}
			msg := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleUser,
				Content:   []provider.Content{provider.TextBlock{Text: m.Text}},
				TurnIndex: a.rec.TurnSeq,
				Meta:      map[string]string{"background_delivery": m.JobID},
			}
			a.rec.Messages = append(a.rec.Messages, msg)
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
				a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			a.emit(map[string]any{"type": "bg_notice", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "text": noticePreview(m.Text), "finished": m.Finished})
			a.pendingContext = append(a.pendingContext, msg)
			a.ackNotice(m.JobID)
			changed = true

		case "subagent":
			m := item.subagent
			if killed {
				a.ackSubagentNotice(m.NoticeID)
				continue
			}
			if a.subagentNoticeDelivered(m.NoticeID) {
				a.ackSubagentNotice(m.NoticeID)
				continue
			}
			meta := map[string]string{
				"subagent_delivery":   "true",
				"subagent_session_id": m.ChildSessionID,
				"subagent_notice_id":  m.NoticeID,
			}
			msg := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleUser,
				Content:   []provider.Content{provider.TextBlock{Text: m.Text}},
				TurnIndex: a.rec.TurnSeq,
				Meta:      meta,
			}
			a.rec.Messages = append(a.rec.Messages, msg)
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
				a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			a.pendingContext = append(a.pendingContext, msg)
			a.ackSubagentNotice(m.NoticeID)
			changed = true

		case "skill":
			msg := skillNoticeMessage(item.skill)
			msg.TurnIndex = a.rec.TurnSeq
			a.rec.Messages = append(a.rec.Messages, msg)
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
				a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			a.pendingContext = append(a.pendingContext, msg)

		case "swarm":
			m := item.swarm
			if killed {
				continue
			}
			if a.swarmWakeDelivered(m.WakeID) {
				a.ackSwarmMidTurnNotice(m.SwarmID, m.Member, m.WakeID, m.Seq)
				continue
			}
			meta := map[string]string{
				"swarm_delivery": "true",
				"swarm_midturn":  "true",
				"swarm_id":       m.SwarmID,
				"swarm_wake_id":  m.WakeID,
			}
			if m.Seq > 0 {
				meta["swarm_seq"] = fmt.Sprintf("%d", m.Seq)
			}
			msg := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleUser,
				Content:   []provider.Content{provider.TextBlock{Text: m.Text}},
				TurnIndex: a.rec.TurnSeq,
				Meta:      meta,
			}
			a.rec.Messages = append(a.rec.Messages, msg)
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
				a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			a.pendingContext = append(a.pendingContext, msg)
			a.ackSwarmMidTurnNotice(m.SwarmID, m.Member, m.WakeID, m.Seq)
			changed = true

		case "goal":
			m := item.goal
			if killed || strings.TrimSpace(m.text) == "" {
				continue
			}
			delivery := m.kind
			if delivery == "" {
				delivery = "reminder"
			}
			msg := provider.Message{
				ID:        provider.NewMessageID(),
				Role:      provider.RoleUser,
				Content:   []provider.Content{provider.TextBlock{Text: m.text}},
				Time:      time.Now(),
				TurnIndex: a.rec.TurnSeq,
				Meta:      map[string]string{"goal_delivery": delivery},
			}
			a.rec.Messages = append(a.rec.Messages, msg)
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
				a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
				a.rec.TotalMsgs = a.rec.globalMsgCount()
				remaining = append(remaining, a.deferredNotices[i:]...)
				goto done
			}
			a.pendingContext = append(a.pendingContext, msg)
			changed = true
		}
	}
done:
	a.deferredNotices = remaining
	if changed {
		a.pingChange()
	}
}

// drainDeferredNoticesOnTurnEnd handles unconsumed deferred notices once a
// turn commits and transitions to idle (or immediately promotes a queued turn).
func (a *sessionActor) drainDeferredNoticesOnTurnEnd(ok bool, killedChild bool) {
	if len(a.deferredNotices) == 0 {
		return
	}
	if killedChild {
		for _, item := range a.deferredNotices {
			switch item.kind {
			case "bg":
				a.ackNotice(item.bg.JobID)
			case "subagent":
				a.ackSubagentNotice(item.subagent.NoticeID)
			}
		}
		a.deferredNotices = nil
		return
	}
	if a.closing {
		// Leave unacknowledged so restart recovery redelivers them.
		a.deferredNotices = nil
		return
	}
	if a.state != stateIdle {
		// A resend or queued prompt already launched the next turn; keep
		// deferred bg/subagent notices so its first workerRefreshMsg flushes
		// them cleanly after the new prompt.
		return
	}
	if !ok {
		// Turn cancelled or failed: leave unacknowledged so bgSupervisor /
		// subagentSupervisor retains durability and retries on its schedule.
		a.deferredNotices = nil
		return
	}
	// Clean turn end while idle: wake on the first actionable deferred notice
	// and leave any additional notices queued for the wake-up turn's
	// workerRefreshMsg so they land in-order after the wake-up prompt.
	for a.state == stateIdle && len(a.deferredNotices) > 0 {
		head := a.deferredNotices[0]
		rest := a.deferredNotices[1:]
		if len(rest) == 0 {
			a.deferredNotices = nil
		} else {
			a.deferredNotices = append([]deferredNotice(nil), rest...)
		}
		switch head.kind {
		case "bg":
			a.onBgNotice(head.bg)
		case "subagent":
			a.onSubagentNotice(head.subagent)
		}
	}
}

// onBgNotice folds a completion/cancellation notice into the stream.
// v1 semantics: late-result into the live turn when running, otherwise a
// wake-up turn on the idle session carrying the notice as its prompt.
func (a *sessionActor) onBgNotice(m bgNoticeMsg) {
	if a.closing {
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		a.ackNotice(m.JobID)
		return
	}
	if _, err := a.restoreRunnerTask(m.JobID); err != nil {
		return
	}
	// V2-003: idempotent by transcript identity — a redelivered notice
	// must not append twice or start a second wake-up turn. The ack lets
	// the BG supervisor retire the pending delivery.
	if a.noticeDelivered(m.JobID) {
		a.ackNotice(m.JobID)
		return
	}
	a.touch()
	if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
		if a.shouldDeferRunningNotice() {
			a.enqueueDeferredNotice(deferredNotice{kind: "bg", bg: m})
			return
		}
		a.emit(map[string]any{"type": "bg_notice", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "text": noticePreview(m.Text), "finished": m.Finished})
		msg := provider.Message{ID: provider.NewMessageID(), Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: m.Text}}, TurnIndex: a.rec.TurnSeq, Meta: map[string]string{"background_delivery": m.JobID}}
		a.rec.Messages = append(a.rec.Messages, msg)
		a.rec.TotalMsgs = a.rec.globalMsgCount()
		// Publish the identity and worker context only after persistence.
		// Roll back the tentative RAM fold on failure so redelivery cannot
		// mistake it for a durable delivery and acknowledge it.
		if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
			a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			return
		}
		a.pendingContext = append(a.pendingContext, msg)
		a.pingChange()
		a.ackNotice(m.JobID)
		return
	}
	if a.state != stateIdle {
		return // transient (cancelling/orphaned): keep the notice pending
	}
	a.emit(map[string]any{"type": "bg_notice", "hostId": a.hostID(), "sessionId": a.id, "jobId": m.JobID, "text": noticePreview(m.Text), "finished": m.Finished})
	// Idle: wake-up turn. At most one per session: if a fresh user turn won
	// the race between our state check and startTurn, startTurn refuses
	// (state != idle) and the notice stays pending for the retry — the
	// background_delivery identity keeps redelivery idempotent.
	// The notice text is the turn prompt with background_delivery meta, so
	// the model sees exactly what v1 delivered via runAgentTurnWithMeta.
	if err := a.startTurnWithMeta(m.Text, nil, "", map[string]string{"background_delivery": m.JobID}); err == nil {
		a.ackNotice(m.JobID)
	}
}

// noticeDelivered reports whether this job's notice already landed in the
// transcript (its background_delivery identity, V2-003).
func (a *sessionActor) noticeDelivered(jobID string) bool {
	for _, msg := range a.rec.Messages {
		if msg.Meta["background_delivery"] == jobID {
			return true
		}
	}
	return false
}

// ackNotice retires the BG supervisor's pending delivery once the notice
// is safe in the transcript. A full BG inbox just delays retirement —
// redelivery stays idempotent.
func (a *sessionActor) ackNotice(jobID string) {
	if a.bg == nil {
		return
	}
	select {
	case a.bg.inbox <- Envelope{Payload: bgAckMsg{JobID: jobID, SessionID: a.id}}:
	default:
	}
}

func (a *sessionActor) subagentNoticeDelivered(noticeID string) bool {
	if noticeID == "" || a.rec == nil {
		return false
	}
	for _, msg := range a.rec.Messages {
		if msg.Meta["subagent_delivery"] != "" && msg.Meta["subagent_notice_id"] == noticeID {
			return true
		}
	}
	return false
}

func (a *sessionActor) ackSubagentNotice(noticeID string) {
	if a.subagents == nil || noticeID == "" {
		return
	}
	a.subagents.AckOutbox(a.id, noticeID)
}

func (a *sessionActor) onSubagentNotice(m subagentNoticeMsg) {
	if a.closing || a.rec == nil {
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		a.ackSubagentNotice(m.NoticeID)
		return
	}
	if a.subagentNoticeDelivered(m.NoticeID) {
		a.ackSubagentNotice(m.NoticeID)
		return
	}
	a.touch()
	meta := map[string]string{
		"subagent_delivery":   "true",
		"subagent_session_id": m.ChildSessionID,
		"subagent_notice_id":  m.NoticeID,
	}
	if a.state == stateRunning || a.state == stateAwaitAppr || a.state == stateAwaitQ {
		if a.shouldDeferRunningNotice() {
			a.enqueueDeferredNotice(deferredNotice{kind: "subagent", subagent: m})
			return
		}
		msg := provider.Message{
			ID:        provider.NewMessageID(),
			Role:      provider.RoleUser,
			Content:   []provider.Content{provider.TextBlock{Text: m.Text}},
			TurnIndex: a.rec.TurnSeq,
			Meta:      meta,
		}
		a.rec.Messages = append(a.rec.Messages, msg)
		a.rec.TotalMsgs = a.rec.globalMsgCount()
		if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
			a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
			a.rec.TotalMsgs = a.rec.globalMsgCount()
			return
		}
		a.pendingContext = append(a.pendingContext, msg)
		a.pingChange()
		a.ackSubagentNotice(m.NoticeID)
		return
	}
	if a.state != stateIdle {
		return
	}
	if err := a.startTurnWithMeta(m.Text, nil, "", meta); err == nil {
		a.ackSubagentNotice(m.NoticeID)
	}
}

func (a *sessionActor) swarmWakeDelivered(wakeID string) bool {
	if wakeID == "" || a.rec == nil {
		return false
	}
	for _, msg := range a.rec.Messages {
		if msg.Meta["swarm_delivery"] != "" && msg.Meta["swarm_wake_id"] == wakeID {
			return true
		}
	}
	return false
}

func (a *sessionActor) ackSwarmMidTurnNotice(swarmID, member, wakeID string, seq int) {
	if a.swarms == nil || swarmID == "" || member == "" {
		return
	}
	a.swarms.AckMidTurnNotice(swarmID, member, wakeID, seq)
}

func (a *sessionActor) onSwarmMidTurnNotice(m swarmMidTurnNoticeMsg) {
	if a.closing || a.rec == nil {
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		return
	}
	if a.swarmWakeDelivered(m.WakeID) {
		a.ackSwarmMidTurnNotice(m.SwarmID, m.Member, m.WakeID, m.Seq)
		return
	}
	if a.state != stateRunning && a.state != stateAwaitAppr && a.state != stateAwaitQ {
		// Turn is not actively running (idle/cancelling/persisting/orphaned):
		// leave unacknowledged so swarmActor's durable PendingWakes fires a
		// normal wake cleanly once the session is idle.
		return
	}
	a.touch()
	// Always defer until workerRefreshMsg so we never split an open tool_use ->
	// tool_result batch, never prepend before the opening user prompt, and
	// never drift worker RAM vs disk/WAL indices (or EvictedImages keys).
	a.enqueueDeferredNotice(deferredNotice{kind: "swarm", swarm: m})
}

func (a *sessionActor) onSwarmWake(m swarmWakeMsg) {
	ack := func(res swarmWakeAck) {
		if m.Ack != nil {
			select {
			case m.Ack <- res:
			default:
			}
		}
	}
	if a.closing || a.rec == nil {
		ack(swarmWakeAck{})
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		ack(swarmWakeAck{Accepted: true, AlreadyDelivered: true})
		return
	}
	if a.swarmWakeDelivered(m.WakeID) {
		ack(swarmWakeAck{Accepted: true, AlreadyDelivered: true})
		return
	}
	if a.swarms != nil && m.LeaseEpoch > 0 && !a.swarms.IsLeaseCurrent(m.SwarmID, a.id, m.LeaseEpoch) {
		ack(swarmWakeAck{})
		return
	}
	if a.state != stateIdle {
		ack(swarmWakeAck{})
		return
	}
	a.touch()
	meta := map[string]string{
		"swarm_delivery":    "true",
		"swarm_id":          m.SwarmID,
		"swarm_wake_id":     m.WakeID,
		"swarm_lease_epoch": fmt.Sprintf("%d", m.LeaseEpoch),
	}
	if err := a.startTurnWithMeta(m.Text, nil, m.Model, meta); err != nil {
		ack(swarmWakeAck{})
		return
	}
	ack(swarmWakeAck{Accepted: true})
}

func (a *sessionActor) onSwarmModelSwitch(m swarmModelSwitchMsg) {
	reply := func(errStr string) {
		if m.Reply != nil {
			select {
			case m.Reply <- errStr:
			default:
			}
		}
	}
	if a.closing || a.persistErr != nil || a.rec == nil {
		reply("session storage unavailable")
		return
	}
	if killed, msg := a.isKilledChild(); killed {
		reply(msg)
		return
	}
	a.touch()
	if m.Model != "" {
		a.rec.Model = m.Model
		a.rec.UpdatedAt = time.Now().UnixMilli()
		if err := a.saveOrAppend(walEvent{Type: walTypeModel, Model: m.Model}); err != nil {
			reply(err.Error())
			return
		}
		a.pingChange()
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
	}
	if m.ResumeTurn {
		if a.state != stateIdle {
			reply("worker is still busy; retry shortly")
			return
		}
		if strings.TrimSpace(m.ResumeText) == "" {
			reply("resume prompt is required")
			return
		}
		meta := map[string]string{
			"swarm_delivery":    "true",
			"swarm_id":          m.SwarmID,
			"swarm_lease_epoch": fmt.Sprintf("%d", m.LeaseEpoch),
		}
		if err := a.startTurnWithMeta(m.ResumeText, nil, m.Model, meta); err != nil {
			reply(err.Error())
			return
		}
	}
	reply("")
}

func (a *sessionActor) onSessionGrantAdd(m sessionGrantAddMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil {
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		return
	}
	normRule, err := tools.ValidateAndNormalizeRule(m.Rule)
	if err != nil {
		return
	}
	nextGrants, _ := tools.UpsertPermissionRule(a.rec.SessionGrants, normRule)
	a.rec.SessionGrants = nextGrants
	if err := a.saveOrAppend(walEvent{Type: walTypeSessionGrants, SessionGrants: a.rec.SessionGrants}); err != nil {
		return
	}
	a.pingChange()
	// If this session (e.g. a sibling subagent) is currently paused awaiting a
	// matching approval, auto-resolve it immediately with the fanned-up rule (or
	// emit updated metadata if a compound call remains paused on a different sub-op).
	if a.reEvaluatePendingApprovalLocked() && a.state == stateAwaitAppr && a.pending != nil {
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
		if isChildSession(a.rec) {
			a.emit(approvalEventPayload(a.hostID(), a.id, a.pending.id, a.pending.tool, a.pending.args, a.pending.meta))
		}
	}
}

func (a *sessionActor) guardPolicies() (string, string) {
	if a != nil && a.supCfg != nil {
		if cfg := a.supCfg.load(); cfg != nil {
			return tools.NormalizeGuardPolicy(cfg.Settings.SensitiveDaemonReadPolicy),
				tools.NormalizeGuardPolicy(cfg.Settings.ShellPipeToInterpreterPolicy)
		}
	}
	return "ask", "ask"
}

func (a *sessionActor) buildToolPolicyOptions(eff *skills.Effective) tools.ToolPolicyOptions {
	var extraRO []string
	if mcpDir := a.mcpCacheDir(); mcpDir != "" {
		extraRO = append(extraRO, mcpDir)
	}
	if pdfDir := a.pdfCacheDir(); pdfDir != "" {
		extraRO = append(extraRO, pdfDir)
	}
	var extraScratch []string
	if eff != nil {
		if scratchDir := a.swarmScratchDirWithEff(eff); scratchDir != "" {
			extraScratch = []string{scratchDir}
		}
	}
	sensitiveReadPol, shellPipePol := a.guardPolicies()
	policyOpts := tools.ToolPolicyOptions{
		ExtraReadOnlyRoots:           extraRO,
		ExtraScratchRoots:            extraScratch,
		SensitiveDaemonReadPolicy:    sensitiveReadPol,
		ShellPipeToInterpreterPolicy: shellPipePol,
	}
	if isHarnessAssistantRecord(a.rec) {
		policyOpts.HarnessAssistant = true
		if exe, eerr := os.Executable(); eerr == nil && strings.TrimSpace(exe) != "" {
			policyOpts.AllowedCLIExe = exe
		}
		if a.store != nil {
			hw, hro := harnessExtraPaths(a.store.rootDir(), a.store.dataDir)
			policyOpts.ExtraScratchRoots = append(policyOpts.ExtraScratchRoots, hw...)
			policyOpts.ExtraReadOnlyRoots = append(policyOpts.ExtraReadOnlyRoots, hro...)
		}
	} else {
		// App Builder sessions are confined strictly to their own <slot>/apps/<appId>/
		// directory, which lives under <daemonRoot>; exempt that single app directory
		// via ExtraScratchRoots so write/edit/read/glob/search work inside the app while
		// .meta/, manifest.json, icon.svg, sibling apps, and daemon secrets stay blocked.
		// Force SensitiveDaemonReadPolicy="deny" so stray probes outside the app dir
		// (e.g. parent .indirect-code/brain) fail closed immediately instead of stalling
		// the Build Stage on a human approval card.
		if isAppBuilderRecord(a.rec) {
			if strings.TrimSpace(a.rec.CWD) != "" {
				policyOpts.ExtraScratchRoots = append(policyOpts.ExtraScratchRoots, a.rec.CWD)
			}
			policyOpts.SensitiveDaemonReadPolicy = "deny"
		}
		rootDir := ""
		if a.store != nil {
			rootDir = a.store.rootDir()
		}
		if ipc := currentAdminIPCInfo(rootDir); ipc.Running && ipc.Port > 0 {
			policyOpts.BlockedLoopbackPorts = append(policyOpts.BlockedLoopbackPorts, ipc.Port)
		}
		if a.bg != nil {
			for p := range a.bg.ActiveControlPorts() {
				if p > 0 {
					policyOpts.BlockedLoopbackPorts = append(policyOpts.BlockedLoopbackPorts, p)
				}
			}
		}
	}
	return policyOpts
}

func resolveMidExecTarget(cwd, target string) string {
	t := tools.NormalizePlatformPath(strings.TrimSpace(target))
	if t == "" {
		return ""
	}
	if filepath.IsAbs(t) || cwd == "" {
		return filepath.Clean(t)
	}
	return filepath.Clean(filepath.Join(cwd, t))
}

func midExecGuardStatus(meta *tools.ToolApprovalMeta, cwd, sensitiveReadPol, shellPipePol string) (denyReason string, requiresAsk bool, activeGuardKind string) {
	if meta == nil {
		return "", false, ""
	}
	hasSens := meta.GuardKind == tools.GuardKindSensitiveDaemonRead || meta.SensitiveDaemonGuard
	if !hasSens && meta.Capability == "fs_read" && meta.Target != "" {
		resolved := resolveMidExecTarget(cwd, meta.Target)
		if tools.IsSensitiveDaemonPath(meta.Target) || (resolved != "" && tools.IsSensitiveDaemonPath(resolved)) {
			hasSens = true
		}
	}
	hasPipe := meta.GuardKind == tools.GuardKindShellPipeToInterpreter || meta.ShellPipeGuard

	if hasSens && sensitiveReadPol == "deny" {
		return fmt.Sprintf("Reading protected daemon path %q is denied by host security settings", meta.Target), false, tools.GuardKindSensitiveDaemonRead
	}
	if hasPipe && shellPipePol == "deny" {
		return fmt.Sprintf("Piping output directly into an interpreter (%s) is denied by host security settings", meta.Target), false, tools.GuardKindShellPipeToInterpreter
	}
	if hasSens && sensitiveReadPol == "ask" {
		requiresAsk = true
		activeGuardKind = tools.GuardKindSensitiveDaemonRead
	}
	if hasPipe && shellPipePol == "ask" {
		requiresAsk = true
		if activeGuardKind == "" {
			activeGuardKind = tools.GuardKindShellPipeToInterpreter
		}
	}
	return "", requiresAsk, activeGuardKind
}

func approvalMetaChanged(a, b *tools.ToolApprovalMeta) bool {
	if a == nil && b == nil {
		return false
	}
	if a == nil || b == nil {
		return true
	}
	if a.Capability != b.Capability ||
		a.Target != b.Target ||
		a.Reason != b.Reason ||
		a.Risk != b.Risk ||
		a.AccessMode != b.AccessMode ||
		a.GuardKind != b.GuardKind ||
		a.SensitiveDaemonGuard != b.SensitiveDaemonGuard ||
		a.ShellPipeGuard != b.ShellPipeGuard ||
		a.CanAllowSession != b.CanAllowSession ||
		a.CanAllowAlways != b.CanAllowAlways {
		return true
	}
	if len(a.CallGrants) != len(b.CallGrants) {
		return true
	}
	for i := range a.CallGrants {
		if a.CallGrants[i] != b.CallGrants[i] {
			return true
		}
	}
	if (a.ProposedRule == nil) != (b.ProposedRule == nil) {
		return true
	}
	if a.ProposedRule != nil && *a.ProposedRule != *b.ProposedRule {
		return true
	}
	if (a.AlternateRule == nil) != (b.AlternateRule == nil) {
		return true
	}
	if a.AlternateRule != nil && *a.AlternateRule != *b.AlternateRule {
		return true
	}
	return false
}

func midExecRuleAllows(rules []tools.PermissionRule, capability, target, cwd string) bool {
	if capability == "fs_read" || capability == "fs_write" {
		if tools.AllowsPathByRule(rules, capability, target, cwd) {
			return true
		}
		if capability == "fs_read" && tools.AllowsPathByRule(rules, "fs_write", target, cwd) {
			return true
		}
		return false
	}
	eff, _ := tools.MatchRules(rules, capability, target, cwd)
	return eff == "allow"
}

func (a *sessionActor) propagateAccessToChildrenLocked(access string, jailed bool) {
	if a == nil || a.rec == nil {
		return
	}
	seq := nextParentAccessSeq()
	if a.subagents != nil {
		a.subagents.PropagateParentAccess(a.id, access, jailed, seq)
	}
	if a.swarms != nil && a.rec.SessionKind != SessionKindSwarmWorker {
		swarmID := a.rec.SwarmID
		if swarmID == "" {
			swarmID = a.id
		}
		a.swarms.PropagateCoordinatorAccess(swarmID, a.id, access, jailed, seq)
	}
}

func (a *sessionActor) onParentAccessSync(m parentAccessSyncMsg) {
	if a.closing || a.persistErr != nil || a.rec == nil {
		return
	}
	if killed, _ := a.isKilledChild(); killed {
		return
	}
	if m.Seq != 0 && m.Seq < a.lastParentAccessSeq {
		return
	}
	if m.Seq > a.lastParentAccessSeq {
		a.lastParentAccessSeq = m.Seq
	}
	targetAccess := strings.ToLower(strings.TrimSpace(m.Access))
	switch targetAccess {
	case "auto", "ask", "full":
	default:
		if m.Jailed {
			targetAccess = "auto"
		} else {
			targetAccess = "full"
		}
	}
	prevAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	prevJailed := a.rec.Jailed || a.jailed
	jailed := targetAccess != "full"
	changed := prevAccess != targetAccess || prevJailed != jailed
	if changed {
		a.touch()
		a.jailed = jailed
		a.rec.Jailed = jailed
		a.rec.Options = normalizedOptions(SessionOptions{
			Effort: a.rec.Options.Effort,
			Mode:   a.rec.Options.Mode,
			Access: targetAccess,
		})
		opts := a.rec.Options
		a.rec.UpdatedAt = time.Now().UnixMilli()
		_ = a.saveOrAppend(walEvent{Type: walTypeOptions, Options: &opts})
		_ = a.saveOrAppend(walEvent{Type: walTypeMeta, Jailed: &jailed})
		if a.persistErr != nil {
			return
		}
		a.pingChange()
	}
	metaChanged := a.reEvaluatePendingApprovalLocked()
	if a.state == stateAwaitAppr && a.pending != nil && a.pending.meta != nil {
		if a.pending.meta.AccessMode != targetAccess {
			a.pending.meta.AccessMode = targetAccess
			metaChanged = true
		}
	}
	if changed || metaChanged {
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
	}
	if metaChanged && isChildSession(a.rec) && a.state == stateAwaitAppr && a.pending != nil {
		a.emit(approvalEventPayload(a.hostID(), a.id, a.pending.id, a.pending.tool, a.pending.args, a.pending.meta))
	}
	// Swarm workers are reached via swarmSupervisor (not subagentSupervisor's
	// root BFS), so cascade down to any subagents spawned by this swarm worker.
	if a.rec.SessionKind == SessionKindSwarmWorker && a.subagents != nil {
		a.subagents.PropagateParentAccess(a.id, targetAccess, jailed, m.Seq)
	}
}

func (a *sessionActor) onConfigPolicyChanged() {
	if a.closing || a.persistErr != nil || a.rec == nil {
		return
	}
	if a.reEvaluatePendingApprovalLocked() && a.state == stateAwaitAppr && a.pending != nil {
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": a.sessionDataPayload()})
		if isChildSession(a.rec) {
			a.emit(approvalEventPayload(a.hostID(), a.id, a.pending.id, a.pending.tool, a.pending.args, a.pending.meta))
		}
	}
}

func (a *sessionActor) autoResolvePendingApproval(approved bool, denyReason string, extraCallGrants []tools.PermissionRule) {
	if a.state != stateAwaitAppr || a.pending == nil || a.pending.kind != "approval" {
		return
	}
	pendingID := a.pending.id
	pendingMeta := a.pending.meta
	a.touch()
	a.resolveMidTurnAttention()
	decision := "once"
	if !approved {
		decision = "deny"
	}
	trace("actor.approval", map[string]any{"sid": a.id, "id": pendingID, "approved": approved, "decision": decision, "auto": true})
	a.clearPending()
	a.setState(stateRunning)
	var callGrants []tools.PermissionRule
	if approved {
		if len(extraCallGrants) > 0 {
			callGrants = append([]tools.PermissionRule(nil), extraCallGrants...)
		} else if pendingMeta != nil && len(pendingMeta.CallGrants) > 0 {
			callGrants = append([]tools.PermissionRule(nil), pendingMeta.CallGrants...)
		}
	}
	effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	sensitiveReadPol, shellPipePol := a.guardPolicies()
	a.wakeApprovalOutcome(pendingID, approvalOutcome{
		reason:                       denyReason,
		approved:                     approved,
		decision:                     decision,
		meta:                         pendingMeta,
		callGrants:                   callGrants,
		effectiveRules:               a.effectivePermissionRules(),
		hasPolicySync:                true,
		accessMode:                   effAccess,
		sensitiveDaemonReadPolicy:    sensitiveReadPol,
		shellPipeToInterpreterPolicy: shellPipePol,
	})
	a.emit(map[string]any{
		"type":      "approval_resolved",
		"hostId":    a.hostID(),
		"sessionId": a.id,
		"callId":    pendingID,
		"approved":  approved,
		"decision":  decision,
	})
}

func (a *sessionActor) reEvaluatePendingApprovalLocked() bool {
	if a.state != stateAwaitAppr || a.pending == nil || a.pending.kind != "approval" {
		return false
	}
	// Ask-mode secrets and usable:"ask" skills ALWAYS require an explicit human
	// decision regardless of access mode or guard policy changes.
	if a.pending.secretPrompt || a.pending.forceHuman {
		return false
	}
	effAccess := effectiveSessionAccess(a.rec.Options.Access, a.rec.Jailed || a.jailed)
	effectiveRules := a.effectivePermissionRules()
	sensitiveReadPol, shellPipePol := a.guardPolicies()

	if a.pending.midExec {
		reqMeta := a.pending.meta
		if reqMeta != nil && isHarnessAssistantRecord(a.rec) && (reqMeta.Capability == "fs_read" || reqMeta.Capability == "fs_write") {
			resolvedTarget := resolveMidExecTarget(a.rec.CWD, reqMeta.Target)
			if tools.IsHardBlockedDaemonSecretPath(reqMeta.Target) || (resolvedTarget != "" && tools.IsHardBlockedDaemonSecretPath(resolvedTarget)) {
				a.autoResolvePendingApproval(false, fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", reqMeta.Target), nil)
				return false
			}
		}
		guardDenyReason, guardRequiresAsk, activeGuardKind := midExecGuardStatus(reqMeta, a.rec.CWD, sensitiveReadPol, shellPipePol)
		if guardDenyReason != "" {
			a.autoResolvePendingApproval(false, guardDenyReason, nil)
			return false
		}
		explicitAsk := false
		if reqMeta != nil {
			if effRule, r := tools.MatchRules(effectiveRules, reqMeta.Capability, reqMeta.Target, a.rec.CWD); effRule == "deny" {
				a.autoResolvePendingApproval(false, fmt.Sprintf("Permission denied by rule %q", r.Pattern), nil)
				return false
			} else if effRule == "ask" {
				explicitAsk = true
			}
			if !explicitAsk && !guardRequiresAsk && midExecRuleAllows(effectiveRules, reqMeta.Capability, reqMeta.Target, a.rec.CWD) {
				a.autoResolvePendingApproval(true, "", nil)
				return false
			}
		}
		if effAccess == "full" && !explicitAsk && !guardRequiresAsk {
			a.autoResolvePendingApproval(true, "", nil)
			return false
		}
		if reqMeta != nil {
			prevGuard := reqMeta.GuardKind
			prevMode := reqMeta.AccessMode
			reqMeta.GuardKind = activeGuardKind
			reqMeta.AccessMode = effAccess
			return prevGuard != activeGuardKind || prevMode != effAccess
		}
		return false
	}

	if a.pending.tool == "" {
		return false
	}
	if skills.IsMCPTool(a.pending.tool) {
		srvName, targetTool, liveErr := a.resolveMCPCallTarget(a.pending.tool, a.pending.args, a.pending.mcpBinding)
		if liveErr != nil {
			return false
		}
		eval := tools.EvaluateMCPToolCall(srvName, targetTool, effAccess, effectiveRules)
		switch eval.Verdict {
		case tools.VerdictAllow:
			a.autoResolvePendingApproval(true, "", nil)
		case tools.VerdictDeny:
			reason := eval.Meta.Reason
			if reason == "" {
				reason = fmt.Sprintf("Blocked by permission policy for mcp: %s", eval.Meta.Target)
			}
			a.autoResolvePendingApproval(false, reason, nil)
		case tools.VerdictAsk:
			nextMeta := eval.Meta
			nextMeta.AccessMode = effAccess
			if approvalMetaChanged(a.pending.meta, &nextMeta) {
				a.pending.meta = &nextMeta
				return true
			}
		}
		return false
	}

	options := normalizedOptions(a.rec.Options)
	store := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
	eff, err := skills.ResolveWithOptions(store, a.rec.Skills, options.Mode, skills.ResolveOptions{
		AllowInternalNever: isChildSession(a.rec) || isHarnessAssistantRecord(a.rec) || isAppBuilderRecord(a.rec),
	})
	if err != nil {
		return false
	}
	sp := skillsApproval(eff, a.pending.tool, a.pending.args)
	if sp == skills.PolicyDeny {
		a.autoResolvePendingApproval(false, "tool denied by the active skill policy", nil)
		return false
	}
	ro := (eff.ToolDecision("write") == skills.PolicyDeny && eff.ToolDecision("edit") == skills.PolicyDeny) || isReadOnlySubagent(a.rec)
	evalAccess := effAccess
	if sp == skills.PolicyYolo && !eff.AskAutoApprove && evalAccess == "ask" {
		evalAccess = "auto"
	}
	if isHarnessAssistantRecord(a.rec) {
		if blocked := harnessHardBlockedToolPath(a.pending.tool, a.pending.args, a.rec.CWD); blocked != "" {
			a.autoResolvePendingApproval(false, fmt.Sprintf("Protected daemon secret path: accessing %q is not allowed", blocked), nil)
			return false
		}
	}
	policyOpts := a.buildToolPolicyOptions(&eff)
	eval := tools.EvaluateToolCallWithOptions(a.pending.tool, a.pending.args, evalAccess, a.rec.CWD, a.brainDir(), ro, effectiveRules, policyOpts)
	switch eval.Verdict {
	case tools.VerdictAllow:
		a.autoResolvePendingApproval(true, "", eval.Meta.CallGrants)
	case tools.VerdictDeny:
		reason := eval.Meta.Reason
		if reason == "" {
			reason = fmt.Sprintf("Blocked by permission policy for %s: %s", eval.Meta.Capability, eval.Meta.Target)
		}
		a.autoResolvePendingApproval(false, reason, nil)
	case tools.VerdictAsk:
		nextMeta := eval.Meta
		nextMeta.AccessMode = effAccess
		if approvalMetaChanged(a.pending.meta, &nextMeta) {
			a.pending.meta = &nextMeta
			return true
		}
	}
	return false
}

func noticePreview(text string) string {
	// Truncate on a rune boundary: a byte cut can split a multibyte
	// character and corrupt the preview.
	runes := []rune(text)
	if len(runes) <= 500 {
		return text
	}
	return string(runes[:500]) + "…"
}

// saveOrAppend persists a control event: WAL when running, direct save idle.
func (a *sessionActor) storageError(err error) {
	a.persistErr = err
	a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": "Could not save session: " + err.Error()})
}

func (a *sessionActor) persistIdleMetaOrRecord() error {
	if a.store == nil {
		return nil
	}
	if a.store.v2.HasV2Session(a.id) || a.store.v2.HasLegacySession(a.id) {
		return a.store.rewriteMetaOnly(a.id, recordMeta(a.rec))
	}
	return a.store.saveSessionSync(a.rec)
}

func (a *sessionActor) saveOrAppend(ev walEvent) error {
	a.rec.UpdatedAt = time.Now().UnixMilli()
	var err error
	if a.wal != nil {
		if ev.Type == walTypeMeta {
			pinned, jailed := a.rec.Pinned, a.rec.Jailed
			ev.Pinned, ev.Jailed, ev.TodosOpen = &pinned, &jailed, a.rec.TodosOpen
			attSeq, seenSeq, attKind := a.rec.AttentionSeq, a.rec.SeenSeq, a.rec.AttentionKind
			ev.AttentionSeq, ev.SeenSeq, ev.AttentionKind = &attSeq, &seenSeq, &attKind
			if a.rec.SubagentKilled {
				subKilled := true
				ev.SubagentKilled = &subKilled
			}
		}
		err = appendWALEvent(a.wal, ev)
	} else if ev.Type == walTypeMsg {
		err = a.store.saveSessionSync(a.rec)
	} else {
		err = a.persistIdleMetaOrRecord()
	}
	if err != nil {
		a.storageError(err)
	}
	return err
}

// onWorkerConvertReq emits convert_request to the browser and arms a 60s
// timer. First valid response wins; stale replies can't answer a later
// request; cancel wakes the worker as stale.
func (a *sessionActor) onWorkerConvertReq(m workerConvertReqMsg) {
	if m.gen != a.gen {
		m.reply <- convertOutcome{stale: true}
		return
	}
	a.touch()
	a.convertWaiters[m.id] = m.reply
	if a.convertServer != nil {
		a.convertServer(map[string]any{"type": "convert_request", "sessionId": a.id, "requestId": m.id, "filename": m.filename, "data": m.data})
	}
	id := m.id
	time.AfterFunc(convertTimeout, func() {
		select {
		case a.inbox <- Envelope{Payload: convertResponseMsg{id: id, err: "no browser available for conversion"}}:
		default:
			select {
			case a.control <- convertResponseMsg{id: id, err: "no browser available for conversion"}:
			default:
			}
		}
	})
}

func (a *sessionActor) onConvertResponse(m convertResponseMsg) {
	ch, ok := a.convertWaiters[m.id]
	if !ok {
		return
	}
	delete(a.convertWaiters, m.id)
	a.emit(map[string]any{"type": "convert_resolved", "sessionId": a.id, "requestId": m.id})
	select {
	case ch <- convertOutcome{text: m.text, err: m.err, stale: m.stale}:
	default:
	}
}

// ---- passivate / shutdown ----

// quarantine (F3): the worker ignores context. Close the WAL, mark the
// record orphaned, go idle-but-refusing. route() surfaces stateOrphaned as
// an explicit error; a fresh prompt may un-quarantine (new turn, new gen).
func (a *sessionActor) quarantine() {
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	// The worker is fenced below (gen bump): its workerFinishedMsg is
	// gen-dropped, so nothing will ever consume workerDone. Zero it so a
	// later doCancel cannot mistake the dead channel for a live worker
	// and park the session in stateCancel forever.
	a.workerDone = nil
	rounds := a.cancelRounds
	a.gen++ // Fence any subsequent data or emits from the stuck worker.
	a.cancelRounds = 0
	if demoteStagedQueueItems(a.rec.Queue) {
		sortQueueByDelivery(a.rec.Queue)
	}
	a.clearPending()
	if a.state != statePersist {
		a.rec.AttentionSeq++
		a.rec.AttentionKind = "error"
	}
	a.rec.Status = "orphaned"
	a.rec.UpdatedAt = time.Now().UnixMilli()
	if err := a.store.commitWAL(a.id, a.rec, a.wal); err != nil {
		a.storageError(err)
		a.finishOK = false
		a.setState(statePersist)
		return
	}
	a.cancelReason = ""
	a.wal = nil
	a.workerInStep = false
	a.deferredNotices = nil
	trace("actor.quarantine", map[string]any{"sid": a.id, "gen": a.gen, "rounds": rounds})
	a.setState(stateOrphaned)
	a.pingChange()
	a.emit(map[string]any{"type": "session_status", "hostId": a.hostID(), "sessionId": a.id, "status": "orphaned",
		"error": "Turn stopped responding — send a message to continue."})
}

func (a *sessionActor) doPassivate() {
	a.clearGoalTimers()
	a.cancelGoalOp()
	if err := a.store.commitWAL(a.id, a.rec, a.wal); err != nil {
		a.storageError(err)
		return
	}
	a.persistErr, a.wal = nil, nil
	a.workerInStep = false
	a.deferredNotices = nil
	clearSessionDebug(a.id)
}

func (a *sessionActor) doShutdown() {
	a.closing = true
	a.clearGoalTimers()
	a.cancelGoalOp()
	if a.cancel != nil {
		a.cancel()
	}
	a.clearPending()
	// Keep processing worker mail while it unwinds; its terminal event is
	// sent before workerDone closes. Never commit an unfinished snapshot.
	if a.workerDone != nil {
		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case env := <-a.inbox:
				a.handleData(env)
			case <-a.workerDone:
				for len(a.inbox) > 0 {
					a.handleData(<-a.inbox)
				}
				if a.state != stateIdle && a.state != statePersist && a.state != stateOrphaned {
					a.finishTurn(false)
				}
				a.doPassivate()
				return
			case <-deadline.C:
				// Preserve the open turn for replay; no new incarnation runs
				// until this actor exits and rejects late mail by lifetime.
				if a.wal != nil {
					_ = a.wal.close()
				}
				return
			}
		}
	}
	a.doPassivate()
}

// instantTitle is the provisional sidebar title from the prompt's own first
// 6 content words (v1 startPrompt parity); the LLM title replaces it later.
func instantTitle(text string) string {
	cleanInput := cleanTitleInput(text)
	if cleanInput == "" {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r == '"' || r == '\'' || r == '`' {
			return -1
		}
		return r
	}, cleanInput)
	// Strip leading slash command prefix or heading markers without destroying paths/C++.
	clean = strings.TrimLeft(clean, "#>-*• ")
	words := strings.Fields(clean)
	if len(words) == 0 {
		return ""
	}
	cut := false
	if len(words) > 6 {
		words = words[:6]
		cut = true
	}
	out := strings.TrimSpace(strings.Join(words, " "))
	if r := []rune(out); len(r) > 60 {
		out = truncateTitleRunes(out, 59)
		cut = true
	}
	if out == "" {
		return ""
	}
	if cut {
		out = strings.TrimRight(out, ".,;:!?-–—… ") + "…"
	}
	return out
}

// estimateResidentBytes is the LRU-budget heuristic: resident Go heap bytes
// held by rec (hot-window messages, file-balloon diffs, bg-task tails,
// compaction summaries, widgets, queue, and attachment ref metadata — NEVER
// on-disk attachment file sizes or CAS-externalized image blobs).
func estimateResidentBytes(rec *SessionRecord) int64 {
	if rec == nil {
		return 0
	}
	var n int64
	for _, m := range rec.Messages {
		n += estimateMessageBytes(m) + 64
	}
	for _, a := range rec.Attachments {
		n += int64(len(a.ID) + len(a.UploadKey) + len(a.Name) + len(a.Mime) + len(a.Path) + len(a.TextPath) + 64)
	}
	for _, q := range rec.Queue {
		n += int64(len(q.ID) + len(q.Text) + len(q.Model) + len(q.Delivery) + 64)
	}
	for _, w := range rec.Widgets {
		n += int64(len(w.ID) + len(w.Placeholder) + len(w.Source) + 64)
	}
	for _, b := range rec.FileBalloons {
		n += 64
		for _, f := range b.Files {
			n += int64(len(f.Path) + len(f.Diff) + 64)
		}
	}
	for _, t := range rec.BgTasks {
		n += int64(len(t.ID) + len(t.Kind) + len(t.Label) + len(t.Content) + 80)
	}
	if g := rec.Goal; g != nil {
		n += int64(len(g.ID) + len(g.RawPrompt) + len(g.Objective) + len(g.Notes) + 256)
		for _, c := range g.CompletionCriteria {
			n += int64(len(c) + 16)
		}
		for _, p := range g.ProgressNotes {
			n += int64(len(p) + 16)
		}
		for _, h := range g.JudgeHistory {
			n += int64(len(h.AgentSummary) + len(h.Reason) + len(h.Feedback) + 96)
		}
	}
	if c := rec.Compaction; c != nil {
		n += int64(len(c.PreviousSummary) + len(c.FirstKeptEntryID) + 128)
		for _, f := range c.ReadFiles {
			n += int64(len(f) + 16)
		}
		for _, f := range c.ModifiedFiles {
			n += int64(len(f) + 16)
		}
		for _, b := range c.Blocks {
			n += int64(len(b.ID) + len(b.Topic) + len(b.Summary) + 96)
			for _, f := range b.ReadFiles {
				n += int64(len(f) + 16)
			}
			for _, f := range b.ModifiedFiles {
				n += int64(len(f) + 16)
			}
		}
		for k, v := range c.ImageDigests {
			n += int64(len(k) + len(v) + 32)
		}
	}
	// WAL buffer + actor overhead slack.
	n += 64 * 1024
	return n
}

// estimateMessageBytes sums every content block of a message, recursing
// into tool results (nested Content + frontend Details).
func estimateMessageBytes(m provider.Message) int64 {
	var n int64 = int64(len(m.ID) + len(m.Role))
	for _, c := range m.Content {
		n += estimateContentBytes(c)
	}
	for k, v := range m.Meta {
		n += int64(len(k) + len(v))
	}
	return n
}

func estimateContentBytes(c provider.Content) int64 {
	switch b := c.(type) {
	case provider.TextBlock:
		return int64(len(b.Text))
	case provider.ImageBlock:
		return int64(len(b.Data) + len(b.MimeType) + len(b.BlobSHA256) + len(b.SHA256) + len(b.SourcePath) + 48)
	case provider.ReasoningBlock:
		return int64(len(b.Summary) + len(b.Encrypted))
	case provider.ToolCallBlock:
		return int64(len(b.ID) + len(b.Name) + len(b.Arguments))
	case provider.ToolResultBlock:
		var n int64 = int64(len(b.CallID))
		for _, inner := range b.Content {
			n += estimateContentBytes(inner)
		}
		if b.Details != nil {
			if raw, err := json.Marshal(b.Details); err == nil {
				n += int64(len(raw))
			}
		}
		return n
	}
	return 0
}

func (a *sessionActor) externalizeMsg(m provider.Message) provider.Message {
	m = sessionstore.ScrubMessageDetails(m)
	if a.store != nil && a.store.cas != nil {
		if ext, err := a.store.cas.ExternalizeMessageImages([]provider.Message{m}); err == nil && len(ext) == 1 {
			m = ext[0]
		}
	}
	return m
}

func (a *sessionActor) trimHotWindow() {
	if a.rec == nil || a.store == nil || !a.store.v2.HasV2Session(a.id) {
		return
	}
	entries, err := a.store.v2.ReadTurnIndex(a.id)
	if err != nil || len(entries) == 0 {
		return
	}
	last := entries[len(entries)-1]
	diskTotalMsgs := last.LastMsgIdx + 1
	if diskTotalMsgs != a.rec.globalMsgCount() {
		return
	}
	a.rec.TotalTurns = max(a.rec.TotalTurns, last.TurnSeq)
	a.rec.TotalMsgs = diskTotalMsgs
	startEntry := computeHotWindowStartEntry(entries, a.rec.Compaction)
	if startEntry <= 0 || startEntry >= len(entries) {
		return
	}
	targetBaseMsg := entries[startEntry].FirstMsgIdx
	targetBaseTurn := entries[startEntry].TurnSeq
	if targetBaseMsg <= a.rec.HotBaseMsgIdx {
		return
	}
	cut := targetBaseMsg - a.rec.HotBaseMsgIdx
	if cut <= 0 || cut > len(a.rec.Messages) {
		return
	}
	a.rec.Messages = append([]provider.Message(nil), a.rec.Messages[cut:]...)
	a.rec.HotBaseMsgIdx = targetBaseMsg
	a.rec.HotBaseTurn = targetBaseTurn
	if len(a.rec.FileBalloons) > 0 {
		kept := make([]filetrack.TurnChanges, 0, len(a.rec.FileBalloons))
		for _, b := range a.rec.FileBalloons {
			if b.TurnIndex >= targetBaseTurn {
				kept = append(kept, b)
			}
		}
		a.rec.FileBalloons = kept
	}
	a.residentBytes = estimateResidentBytes(a.rec)
}

func (a *sessionActor) hydrateFullRecordForCut() error {
	if a.rec == nil || a.rec.HotBaseMsgIdx == 0 || a.store == nil {
		return nil
	}
	full, err := a.store.loadSession(a.id)
	if err != nil {
		return err
	}
	a.rec.Messages = full.Messages
	a.rec.FileBalloons = full.FileBalloons
	a.rec.HotBaseTurn = 0
	a.rec.HotBaseMsgIdx = 0
	a.rec.TotalMsgs = len(a.rec.Messages)
	ensureTranscriptIDs(a.rec)
	return nil
}

func (a *sessionActor) maxTurnInHotOrBase() int {
	maxTurn := 0
	if a.rec.HotBaseTurn > 1 {
		maxTurn = a.rec.HotBaseTurn - 1
	}
	for _, m := range a.rec.Messages {
		if m.TurnIndex > maxTurn {
			maxTurn = m.TurnIndex
		}
	}
	return maxTurn
}

func (a *sessionActor) nextTurnAfterPrefix() int {
	if len(a.rec.Messages) > 0 {
		return dropTurnForPrefix(a.rec.Messages)
	}
	if a.rec.HotBaseTurn > 1 {
		return a.rec.HotBaseTurn
	}
	return 1
}

func (a *sessionActor) pruneOrphanAttachments(keepExtra []string) {
	extra := append([]string(nil), keepExtra...)
	if a.rec.HotBaseTurn > 1 && a.store != nil && a.store.v2.HasV2Session(a.id) && len(a.rec.Attachments) > 0 {
		if prefixMsgs, _, err := a.store.v2.ReadTurnRange(a.id, 1, a.rec.HotBaseTurn-1); err == nil {
			for _, m := range prefixMsgs {
				extra = append(extra, messageAttachmentIDs(m, a.rec.Attachments)...)
			}
		}
	}
	pruneOrphanAttachments(a.rec, extra)
}

func (a *sessionActor) indexCommittedTurn(turnSeq int) {
	if a.search == nil || a.rec == nil || turnSeq <= 0 {
		return
	}
	if _, ok := a.search.HasSession(a.id); !ok {
		_ = a.search.UpdateSessionMeta(a.id, a.rec.Title, a.rec.CWD, a.rec.UpdatedAt)
	}
	startIdx := -1
	var turnMsgs []provider.Message
	for i, m := range a.rec.Messages {
		if m.TurnIndex == turnSeq {
			if startIdx < 0 {
				startIdx = i
			}
			turnMsgs = append(turnMsgs, m)
		}
	}
	if len(turnMsgs) == 0 {
		return
	}
	firstMsgIdx := a.rec.HotBaseMsgIdx
	if startIdx >= 0 {
		firstMsgIdx += startIdx
	}
	indexTurnSliceIntoSearch(a.search, a.rec, turnSeq, firstMsgIdx, turnMsgs)
}
