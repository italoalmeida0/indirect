package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	swarmActorInboxCap       = 128
	swarmActorControlCap     = 32
	swarmOutboxRetryEvery    = 2 * time.Second
	swarmParkingGuardTTL     = 300 * time.Millisecond
	swarmWakeDeferredBackoff = 300 * time.Millisecond
	swarmWakeMinBackoff      = 250 * time.Millisecond
	swarmWakeMaxBackoff      = 500 * time.Millisecond
)

// swarmWakeBusyBackoff bounds the safety re-check interval when a pending wake
// is deferred because the member's sessionActor is still actively running a turn.
// Normal flushing happens immediately on OnMemberTurnFinished; this timer is
// strictly a generous safety net (never a tight spin loop). Overridable in tests.
var swarmWakeBusyBackoff = 10 * time.Second

type swarmParkingGuard struct {
	LeaseEpoch int64
	Until      time.Time
}

// swarmActor owns one swarm's state, board.jsonl, state.json, plan.json,
// mention routing, Stop hook arbitration, wake outbox, and stall monitor.
// Single goroutine, zero cross-actor locks (Daemon Actor Invariants #1-#6).
type swarmActor struct {
	sup     *swarmSupervisor
	rootDir string
	swarmID string

	inbox   chan Envelope
	control chan any
	done    chan struct{}

	// Actor-owned mutable state (never touched outside run()).
	state           *swarmDiskState
	board           []SwarmBoardMessage
	plan            *SwarmPlan
	screenshots     []SwarmScreenshotRef
	reserved        map[string]bool              // in-flight `add` reservations before workspace/session finish
	parkingLease    map[string]swarmParkingGuard // exiting turns between onTryPark and OnMemberTurnFinished
	wakeBackoff     map[string]time.Time         // bounded backoff after deferred wake delivery
	busyDeferred    map[string]bool              // members held in working while a wake waits for a busy sessionActor
	midTurnAcked    map[string]map[int]bool      // per-member board seqs durably absorbed mid-turn (prevents duplicate wakes/stop-blocks)
	deferredTimer   *time.Timer
	deferredTimerCh <-chan time.Time
	deferredAt      time.Time
	errWakeSeq      int64
	closing         bool
}

// ---- swarmActor mailbox payloads ----

type swarmPingMsg struct{ Reply chan any }

type swarmGetSnapshotMsg struct {
	Tail  int
	Reply chan SwarmStateSnapshot
}

type swarmGetBoardPageMsg struct {
	BeforeSeq int
	Since     int
	FromSeq   int
	Limit     int
	Reply     chan swarmBoardPageResult
}

type swarmBoardPageResult struct {
	Messages    []SwarmBoardMessage
	HasMore     bool
	EarliestSeq int
	HeadSeq     int
}

type swarmSetTitleMsg struct {
	CallerConvID string
	Title        string
	Reply        chan swarmCmdResult
}

type swarmReserveAddMsg struct {
	CallerConvID string
	Names        []string
	Channels     []string
	ForkSource   string
	Reply        chan swarmReserveAddResult
}

type swarmReserveAddResult struct {
	Err              string
	CallerName       string
	CallerRole       string
	CallerChannels   []string
	ForkSourceConvID string
	ForkSourceName   string
	TargetChannels   []string
	CoordinatorID    string
	Title            string
	FirstWorker      bool
}

type swarmReleaseAddMsg struct {
	Names []string
}

type swarmCommitAddEntry struct {
	Name             string
	ConversationID   string
	Role             string
	AddedBy          string
	Model            string
	ModelDisplayName string
	WorkspaceMode    string
	WorkspacePath    string
	SourceCWD        string
	BaseRevision     string
	Brief            string
	ForkSource       string
}

type swarmCommitAddMsg struct {
	CallerName     string
	Entries        []swarmCommitAddEntry
	TargetChannels []string
	Reply          chan swarmCommitAddResult
}

type swarmCommitAddResult struct {
	Err        string
	BriefSeqs  map[string]int
	LeaseByMem map[string]int64
	HeadSeq    int
}

type swarmStatusMsg struct {
	CallerConvID string
	Reply        chan swarmCmdResult
}

type swarmPostMsg struct {
	CallerConvID string
	LeaseEpoch   int64
	Text         string
	Channel      string
	RequestID    string
	Reply        chan swarmCmdResult
}

type swarmReadMsg struct {
	CallerConvID string
	Since        int
	HasSince     bool
	Limit        int
	Seqs         []int
	Status       bool
	Channel      string
	Reply        chan swarmCmdResult
}

type swarmWaitMsg struct {
	CallerConvID string
	LeaseEpoch   int64
	Since        int
	MentionsOnly bool
	Reply        chan swarmWaitOutcome
}

type swarmWaitOutcome struct {
	Err            string
	EffectiveSince int
	WakeMode       string
	Text           string
}

type swarmTryParkMsg struct {
	MemberConvID string
	LeaseEpoch   int64
	Reply        chan swarmTryParkOutcome
}

type swarmTryParkOutcome struct {
	Blocked    bool
	Nudge      string
	BlockedSeq int
}

type swarmPlanUpdateMsg struct {
	CallerConvID string
	Plan         *SwarmPlan
	Reply        chan swarmCmdResult
}

type swarmChannelOpMsg struct {
	CallerConvID string
	Op           string
	Channel      string
	Topic        string
	MemberName   string
	Reply        chan swarmCmdResult
}

type swarmLookupMemberMsg struct {
	CallerConvID string
	Name         string
	Reply        chan swarmLookupMemberOutcome
}

type swarmLookupMemberOutcome struct {
	Err            string
	Name           string
	Role           string
	ConversationID string
	RunState       string
	Killed         bool
}

type swarmKillReqMsg struct {
	CallerConvID string
	FromClient   bool
	Name         string
	Reply        chan swarmKillOutcome
}

type swarmKillTarget struct {
	Name           string
	ConversationID string
	WorkspaceMode  string
	WorkspacePath  string
	SourceCWD      string
}

type swarmKillOutcome struct {
	Err     string
	Targets []swarmKillTarget
}

type swarmModelSwitchReqMsg struct {
	CallerConvID     string
	FromClient       bool
	TargetName       string
	Model            string
	ModelDisplayName string
	Reply            chan swarmModelSwitchOutcome
}

type swarmModelSwitchOutcome struct {
	Err              string
	TargetName       string
	TargetConvID     string
	TargetRole       string
	SelfSwitch       bool
	Model            string
	ModelDisplayName string
	LeaseEpoch       int64
}

type swarmSteerReqMsg struct {
	TargetName string
	Message    string
	Reply      chan swarmSteerOutcome
}

type swarmSteerOutcome struct {
	Err          string
	TargetName   string
	TargetConvID string
	LeaseEpoch   int64
	ClaimedLease bool
}

type swarmMemberTurnStartMsg struct {
	ConvID     string
	LeaseEpoch int64
}

type swarmMemberProgressMsg struct {
	ConvID     string
	LeaseEpoch int64
}

type swarmMemberTurnFinishMsg struct {
	ConvID       string
	LeaseEpoch   int64
	OK           bool
	CancelReason string
	Err          string
	ErrKind      string
	FinalReply   string
}

type swarmMemberApprovalMsg struct {
	ConvID  string
	Pending bool
}

type swarmMemberModelChangedMsg struct {
	ConvID      string
	Model       string
	DisplayName string
}

type swarmMemberBgChangedMsg struct{}

type swarmMidTurnAckMsg struct {
	Member string
	WakeID string
	Seq    int
}

type swarmMidTurnDispatch struct {
	convID string
	notice swarmMidTurnNoticeMsg
}

type swarmWakeAckMsg struct {
	Member       string
	WakeID       string
	ReleaseLease bool
	LeaseEpoch   int64
	SkipFlush    bool
}

type swarmWakeDeferredMsg struct {
	Member         string
	ConvID         string
	LeaseEpoch     int64
	PrevLeaseEpoch int64
	SessionBusy    bool
	ForceRelease   bool
	RetryAfter     time.Duration
}

type swarmRunStallCheckMsg struct {
	Now   time.Time
	Reply chan struct{}
}

type swarmRecoverLeasesMsg struct {
	Now   time.Time
	Reply chan bool
}

type swarmScreenshotInfoMsg struct {
	Reply chan swarmScreenshotInfo
}

type swarmScreenshotInfo struct {
	Screenshots  []SwarmScreenshotRef
	AllowedRoots []string
	Coordinator  string
}

type swarmPurgePrepareMsg struct {
	Reply chan []swarmKillTarget
}

type swarmStopWorkersMsg struct {
	Reason string
	Reply  chan []string
}

type swarmStopWorkerHelpersMsg struct {
	WorkerConvID string
	Reason       string
	Reply        chan []string
}

type swarmGoalStatusMsg struct {
	Reply chan swarmGoalStatusResult
}

type swarmGoalStatusResult struct {
	HasSwarm       bool
	IsOpen         bool
	WorkingWorkers int
	TotalWorkers   int
	WorkerSummary  string
}

type swarmCmdResult struct {
	Err     string
	Text    string
	Details map[string]any
}

func newSwarmActor(sup *swarmSupervisor, rootDir string, st *swarmDiskState, board []SwarmBoardMessage, plan *SwarmPlan) *swarmActor {
	if st.Members == nil {
		st.Members = map[string]*swarmMemberState{}
	}
	if st.Phase == "" {
		st.Phase = swarmPhaseOpen
	}
	// Rebuild channel cache and screenshots deterministically from board.jsonl.
	chState := rebuildChannelStateAt(board, 0)
	for name, m := range st.Members {
		if m == nil {
			continue
		}
		if subs, ok := chState.MemberChans[name]; ok {
			m.Channels = subs
		}
	}
	maxSeq := 0
	for _, p := range board {
		if p.Seq > maxSeq {
			maxSeq = p.Seq
		}
	}
	if st.NextSeq <= maxSeq {
		st.NextSeq = maxSeq + 1
	}
	if st.NextSeq <= 0 {
		st.NextSeq = 1
	}
	checkExists := rootDir != "" || (sup != nil && sup.rootDir() != "")
	a := &swarmActor{
		sup:          sup,
		rootDir:      rootDir,
		swarmID:      st.SwarmID,
		inbox:        make(chan Envelope, swarmActorInboxCap),
		control:      make(chan any, swarmActorControlCap),
		done:         make(chan struct{}),
		state:        st,
		board:        board,
		plan:         plan,
		screenshots:  rebuildScreenshots(board, st.Members, checkExists),
		reserved:     map[string]bool{},
		parkingLease: map[string]swarmParkingGuard{},
		wakeBackoff:  map[string]time.Time{},
		busyDeferred: map[string]bool{},
		midTurnAcked: map[string]map[int]bool{},
	}
	return a
}

func (a *swarmActor) run() {
	defer close(a.done)
	defer func() {
		if a.deferredTimer != nil {
			a.deferredTimer.Stop()
		}
	}()
	stallInterval := swarmStallTickInterval
	if stallInterval <= 0 {
		stallInterval = 60 * time.Second
	}
	stallTick := time.NewTicker(stallInterval)
	defer stallTick.Stop()
	retryTick := time.NewTicker(swarmOutboxRetryEvery)
	defer retryTick.Stop()

	for {
		// Priority drain control lane first (Daemon Actor Invariant #4).
		select {
		case msg := <-a.control:
			if a.handleControl(msg) {
				return
			}
			continue
		default:
		}
		select {
		case msg := <-a.control:
			if a.handleControl(msg) {
				return
			}
		case env := <-a.inbox:
			a.handle(env)
		case <-a.deferredTimerCh:
			a.deferredTimerCh = nil
			a.deferredAt = time.Time{}
			a.flushPendingWakesLocked()
		case <-retryTick.C:
			a.flushPendingWakesLocked()
		case now := <-stallTick.C:
			a.runStallCheck(now)
		}
	}
}

func (a *swarmActor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case swarmPingMsg:
		m.Reply <- infraHealth{Alive: true, QueueDepth: len(a.inbox), Jobs: len(a.state.Members)}
	case swarmPurgePrepareMsg:
		a.closing = true
		var targets []swarmKillTarget
		for _, mem := range a.state.Members {
			if mem == nil || mem.Role == swarmRoleCoordinator {
				continue
			}
			targets = append(targets, swarmKillTarget{
				Name:           mem.Name,
				ConversationID: mem.ConversationID,
				WorkspaceMode:  mem.WorkspaceMode,
				WorkspacePath:  mem.WorkspacePath,
				SourceCWD:      mem.SourceCWD,
			})
			mem.Killed = true
			mem.RunState = swarmRunKilled
		}
		a.state.PendingWakes = nil
		m.Reply <- targets
		return true
	case shutdownMsg:
		a.closing = true
		a.persistStateLocked()
		return true
	}
	return false
}

func (a *swarmActor) handle(env Envelope) {
	if a.closing {
		return
	}
	switch m := env.Payload.(type) {
	case swarmGetSnapshotMsg:
		a.refreshActiveBgLocked()
		m.Reply <- a.buildSnapshotLocked(m.Tail)
	case swarmGetBoardPageMsg:
		m.Reply <- a.buildBoardPageLocked(m.BeforeSeq, m.Since, m.FromSeq, m.Limit)
	case swarmSetTitleMsg:
		m.Reply <- a.onSetTitle(m)
	case swarmReserveAddMsg:
		m.Reply <- a.onReserveAdd(m)
	case swarmReleaseAddMsg:
		for _, n := range m.Names {
			delete(a.reserved, n)
		}
	case swarmCommitAddMsg:
		m.Reply <- a.onCommitAdd(m)
	case swarmStatusMsg:
		a.refreshActiveBgLocked()
		m.Reply <- a.onStatus(m)
	case swarmPostMsg:
		m.Reply <- a.onPost(m)
	case swarmReadMsg:
		a.refreshActiveBgLocked()
		m.Reply <- a.onRead(m)
	case swarmWaitMsg:
		m.Reply <- a.onWait(m)
	case swarmTryParkMsg:
		m.Reply <- a.onTryPark(m)
	case swarmPlanUpdateMsg:
		m.Reply <- a.onPlanUpdate(m)
	case swarmChannelOpMsg:
		m.Reply <- a.onChannelOp(m)
	case swarmLookupMemberMsg:
		m.Reply <- a.onLookupMember(m)
	case swarmKillReqMsg:
		m.Reply <- a.onKillReq(m)
	case swarmModelSwitchReqMsg:
		m.Reply <- a.onModelSwitchReq(m)
	case swarmSteerReqMsg:
		m.Reply <- a.onSteerReq(m)
	case swarmMemberTurnStartMsg:
		a.onMemberTurnStart(m)
	case swarmMemberProgressMsg:
		a.onMemberProgress(m)
	case swarmMemberTurnFinishMsg:
		a.onMemberTurnFinish(m)
	case swarmMemberApprovalMsg:
		a.onMemberApproval(m)
	case swarmMemberModelChangedMsg:
		a.onMemberModelChanged(m)
	case swarmMemberBgChangedMsg:
		if a.refreshActiveBgLocked() {
			a.persistStateLocked()
			a.emitRosterUpdateLocked()
		}
	case swarmMidTurnAckMsg:
		a.onMidTurnAck(m)
	case swarmWakeAckMsg:
		a.onWakeAck(m)
	case swarmWakeDeferredMsg:
		a.onWakeDeferred(m)
	case swarmRunStallCheckMsg:
		now := m.Now
		if now.IsZero() {
			now = time.Now()
		}
		a.runStallCheck(now)
		close(m.Reply)
	case swarmRecoverLeasesMsg:
		now := m.Now
		if now.IsZero() {
			now = time.Now()
		}
		m.Reply <- a.recoverExpiredLeasesLocked(now)
	case swarmScreenshotInfoMsg:
		m.Reply <- a.screenshotInfoLocked()
	case swarmStopWorkersMsg:
		m.Reply <- a.onStopWorkersPreserveWorkspaces(m.Reason)
	case swarmStopWorkerHelpersMsg:
		m.Reply <- a.onStopWorkerHelpersPreserveWorkspaces(m.WorkerConvID, m.Reason)
	case swarmGoalStatusMsg:
		m.Reply <- a.onGoalStatus()
	case swarmConsumeRestartMsg:
		if a.state.RestartNoticePending {
			a.state.RestartNoticePending = false
			a.persistStateLocked()
			m.Reply <- "[Notice] All your subagents and background tasks have been stopped due to server restart. If you want a subagent to continue working, it needs to be revived by sending it a new message. If resuming work, please check on status and restart as needed."
		} else {
			m.Reply <- ""
		}
	}
}

func (a *swarmActor) emit(ev any) {
	if a.sup != nil && a.sup.emit != nil {
		a.sup.emit(ev)
	}
}

func (a *swarmActor) headSeqLocked() int {
	if len(a.board) == 0 {
		return 0
	}
	return a.board[len(a.board)-1].Seq
}

func (a *swarmActor) memberByConvIDLocked(convID string) *swarmMemberState {
	for _, m := range a.state.Members {
		if m != nil && m.ConversationID == convID {
			return m
		}
	}
	return nil
}

func (a *swarmActor) persistStateLocked() {
	a.state.UpdatedAt = time.Now().UnixMilli()
	p := swarmStatePath(a.rootDir, a.swarmID)
	if p != "" {
		_ = saveSwarmDiskState(p, a.state)
	}
}

func (a *swarmActor) sortedMembersLocked() []SwarmMember {
	out := make([]SwarmMember, 0, len(a.state.Members))
	for _, m := range a.state.Members {
		if m != nil {
			out = append(out, cloneSwarmMember(m.SwarmMember))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role == swarmRoleCoordinator && out[j].Role != swarmRoleCoordinator {
			return true
		}
		if out[j].Role == swarmRoleCoordinator && out[i].Role != swarmRoleCoordinator {
			return false
		}
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (a *swarmActor) computeRollupLocked() *SwarmRollup {
	pendingForMember := make(map[string]bool, len(a.state.PendingWakes))
	for _, w := range a.state.PendingWakes {
		if w.Member != "" {
			pendingForMember[w.Member] = true
		}
	}
	working := 0
	total := 0
	needsYou := 0
	for _, m := range a.state.Members {
		if m == nil {
			continue
		}
		if m.Role == swarmRoleCoordinator {
			if m.LastError != "" || strings.TrimSpace(a.state.ReplyAsk) != "" {
				needsYou++
			}
			continue
		}
		if isSwarmObserverRoleOrName(m.Role, m.Name) {
			continue
		}
		if !m.Killed {
			total++
			if m.RunState == swarmRunWorking || m.ActiveBgCount > 0 || pendingForMember[m.Name] {
				working++
			}
			if m.HasPendingApproval || m.LastErrorKind == "quota" {
				needsYou++
			}
		}
	}
	stalled := a.state.StallBanner != nil && !a.state.StallBanner.Resolved
	return &SwarmRollup{
		Active:   a.state.Phase == swarmPhaseOpen && total > 0,
		Working:  working,
		Total:    total,
		NeedsYou: needsYou,
		Stalled:  stalled,
	}
}

func (a *swarmActor) publishRollup() {
	if a.sup == nil {
		return
	}
	rollup := a.computeRollupLocked()
	activeWorkers := rollup.Total > 0
	memberRefs := make(map[string]swarmMemberIndexRef, len(a.state.Members))
	for _, m := range a.state.Members {
		if m != nil {
			memberRefs[m.ConversationID] = swarmMemberIndexRef{
				SwarmID:    a.swarmID,
				MemberName: m.Name,
				Role:       m.Role,
				AddedBy:    m.AddedBy,
				Title:      a.state.Title,
				Killed:     m.Killed,
				LeaseEpoch: m.LeaseEpoch,
			}
		}
	}
	a.sup.updateActorIndex(a.swarmID, a.state.CoordinatorSessionID, rollup, activeWorkers, memberRefs)
}

func (a *swarmActor) emitRosterUpdateLocked() {
	a.publishRollup()
	ev := map[string]any{
		"type":      "swarm_roster_update",
		"hostId":    a.sup.host(),
		"sessionId": a.state.CoordinatorSessionID,
		"swarmId":   a.state.SwarmID,
		"title":     a.state.Title,
		"phase":     a.state.Phase,
		"members":   a.sortedMembersLocked(),
	}
	if chs := channelListSorted(a.board); len(chs) > 0 {
		ev["channels"] = chs
	}
	ev["replyAsk"] = a.state.ReplyAsk
	a.emit(ev)
}

func (a *swarmActor) refreshActiveBgLocked() bool {
	if a.sup == nil || a.sup.bg == nil {
		return false
	}
	changed := false
	for _, m := range a.state.Members {
		if m == nil || m.Killed {
			continue
		}
		jobs := a.sup.queryActiveBgJobs(m.ConversationID)
		cnt := len(jobs)
		label := ""
		if cnt > 0 {
			label = jobs[0].Label
		}
		if m.ActiveBgCount != cnt || m.ActiveBgLabel != label {
			m.ActiveBgCount = cnt
			m.ActiveBgLabel = label
			changed = true
		}
	}
	return changed
}

// appendBoardLocked appends one entry to board.jsonl + RAM, resolves mentions,
// records durable wake outbox entries, extracts worker screenshots, and emits
// swarm_board_message. Handles request_id idempotency.
func (a *swarmActor) appendBoardLocked(agent, channel, kind, text, requestID string, ctrl *SwarmControlPayload) (SwarmBoardMessage, error) {
	ch := normalizeBoardChannel(channel)
	if requestID != "" {
		for _, existing := range a.board {
			if existing.RequestID == requestID {
				if existing.Agent == agent && normalizeBoardChannel(existing.Channel) == ch && existing.Text == text && existing.Kind == kind {
					return existing, nil
				}
				return SwarmBoardMessage{}, fmt.Errorf("request_id %q already used with a different payload", requestID)
			}
		}
	}

	seq := a.state.NextSeq
	if seq <= a.headSeqLocked() {
		seq = a.headSeqLocked() + 1
	}
	var refs []int
	if kind != swarmMsgKindControl {
		refs = extractBoardRefs(text, seq-1)
	}
	msg := SwarmBoardMessage{
		Seq:       seq,
		Agent:     agent,
		Text:      text,
		Time:      swarmNowISO(),
		RequestID: requestID,
		Kind:      kind,
		Refs:      refs,
		Control:   ctrl,
	}
	if ch != "main" {
		msg.Channel = ch
	}

	if err := appendSwarmBoardLine(swarmBoardPath(a.rootDir, a.swarmID), msg); err != nil {
		return SwarmBoardMessage{}, fmt.Errorf("persist board message: %w", err)
	}
	a.board = append(a.board, msg)
	a.state.NextSeq = seq + 1

	// Update author post metadata, turn ownPostSeq, and contiguous LastReadSeq.
	authorRole := ""
	if author := a.state.Members[agent]; author != nil {
		authorRole = author.Role
		if kind != swarmMsgKindControl {
			author.LastPostSeq = seq
			author.LastPostTime = msg.Time
			if seq > author.TurnOwnPostSeq {
				author.TurnOwnPostSeq = seq
			}
			// Advance author.LastReadSeq on own posts/briefs only when contiguous
			// (no unread non-control messages exist between LastReadSeq and seq).
			if author.LastReadSeq < seq && !a.hasUnreadNonControlBetweenLocked(author.LastReadSeq, seq) {
				prevRead := author.LastReadSeq
				author.LastReadSeq = seq
				if author.WaitSince == prevRead {
					author.WaitSince = seq
				}
				a.pruneMidTurnAckedLocked(author.Name, author.LastReadSeq)
			}
		}
	}

	// Extract cross-platform worker screenshots (workers ONLY!).
	var newShots []SwarmScreenshotRef
	if kind != swarmMsgKindControl && authorRole == swarmRoleWorker {
		if refs := extractScreenshotsFromPost(msg, authorRole); len(refs) > 0 {
			checkExists := a.shouldPruneMissingScreenshotsLocked()
			if checkExists {
				if _, dropped := pruneMissingScreenshots(a.screenshots); dropped {
					a.screenshots = rebuildScreenshots(a.board[:len(a.board)-1], a.state.Members, true)
				}
			}
			a.screenshots, newShots = upsertSwarmScreenshots(a.screenshots, refs, checkExists, swarmMaxScreenshots)
		}
	}

	// Phase transitions & stall banner resolution.
	if kind != swarmMsgKindControl {
		if isCoordinatorDonePost(msg, a.state.Members) {
			a.state.Phase = swarmPhaseClosed
			a.state.StallMonitor = swarmStallMonitorState{LastBoardHead: seq}
			a.resolveStallBannerLocked()
		} else if agent != swarmRoleMonitor {
			if a.state.Phase == swarmPhaseClosed {
				a.state.Phase = swarmPhaseOpen
				a.state.StallMonitor = swarmStallMonitorState{LastBoardHead: seq}
			}
			// Any new non-monitor team post clears active stall banner.
			a.resolveStallBannerLocked()
		}
	}

	// Enqueue durable wakes (and collect mid-turn notices for working targets)
	// strictly for normal board posts — NEVER for control rows and NEVER for
	// kind=="brief" prose (whose sole addressee already receives its startup
	// brief directly from onCommitAdd/startWorkerTurn).
	var midTurnDispatches []swarmMidTurnDispatch
	if kind != swarmMsgKindControl && kind != swarmMsgKindBrief {
		midTurnDispatches = a.enqueueBoardWakesLocked(msg)
	}

	a.persistStateLocked()
	a.publishRollup()

	ev := map[string]any{
		"type":      "swarm_board_message",
		"hostId":    a.sup.host(),
		"sessionId": a.state.CoordinatorSessionID,
		"swarmId":   a.state.SwarmID,
		"message":   cloneSwarmBoardMessage(msg),
		"headSeq":   seq,
	}
	if len(newShots) > 0 {
		ev["screenshots"] = newShots
	}
	a.emit(ev)
	for _, d := range midTurnDispatches {
		go a.sup.deliverSwarmMidTurnNotice(d.convID, d.notice)
	}
	return msg, nil
}

const swarmMidTurnPreviewMaxRunes = 1200

func (a *swarmActor) hasUnreadNonControlBetweenLocked(afterSeq, beforeSeq int) bool {
	for i := len(a.board) - 1; i >= 0; i-- {
		p := a.board[i]
		if p.Seq >= beforeSeq {
			continue
		}
		if p.Seq <= afterSeq {
			break
		}
		if p.Kind != swarmMsgKindControl {
			return true
		}
	}
	return false
}

func (a *swarmActor) pruneMidTurnAckedLocked(member string, maxSeq int) {
	acked := a.midTurnAcked[member]
	if len(acked) == 0 {
		return
	}
	for seq := range acked {
		if seq <= maxSeq {
			delete(acked, seq)
		}
	}
	if len(acked) == 0 {
		delete(a.midTurnAcked, member)
	}
}

func (a *swarmActor) formatMidTurnNoticeLocked(m *swarmMemberState, post SwarmBoardMessage) string {
	ch := normalizeBoardChannel(post.Channel)
	header := fmt.Sprintf("[swarm] mid-turn board mention #%d from @%s (#%s)", post.Seq, post.Agent, ch)

	body := strings.TrimSpace(post.Text)
	truncated := false
	if runes := []rune(body); len(runes) > swarmMidTurnPreviewMaxRunes {
		body = strings.TrimSpace(string(runes[:swarmMidTurnPreviewMaxRunes])) + "…"
		truncated = true
	}

	var hint string
	hasIntervening := a.hasUnreadNonControlBetweenLocked(m.LastReadSeq, post.Seq)
	switch {
	case truncated && hasIntervening:
		hint = fmt.Sprintf(
			"Preview truncated — call read_board({ seqs: [%d] }) for the full post, or read_board({ since: %d }) for earlier unread messages (you have read up to #%d).",
			post.Seq, m.LastReadSeq, m.LastReadSeq,
		)
	case truncated:
		hint = fmt.Sprintf(
			"Preview truncated — call read_board({ seqs: [%d] }) for the full post (you have read up to #%d).",
			post.Seq, m.LastReadSeq,
		)
	case hasIntervening:
		hint = fmt.Sprintf(
			"You have read up to #%d and there are earlier unread board messages. Call read_board({ since: %d }) if you need intervening context; otherwise act on #%d now.",
			m.LastReadSeq, m.LastReadSeq, post.Seq,
		)
	default:
		hint = fmt.Sprintf(
			"You have read up to #%d. Act on #%d now if it affects your current work (or call read_board({ since: %d }) to inspect the board).",
			m.LastReadSeq, post.Seq, m.LastReadSeq,
		)
	}

	return "<system-reminder>\n" + header + "\n\n" + body + "\n\n" + hint + "\n</system-reminder>"
}

func (a *swarmActor) enqueueBoardWakesLocked(post SwarmBoardMessage) []swarmMidTurnDispatch {
	if post.Kind == swarmMsgKindControl || post.Kind == swarmMsgKindBrief {
		return nil
	}
	now := time.Now().UnixMilli()
	var midTurn []swarmMidTurnDispatch
	for _, m := range a.state.Members {
		if m == nil || m.Killed || strings.EqualFold(m.Name, post.Agent) {
			continue
		}
		// Never wake a monitor via board mentions unless explicitly revived.
		if m.Role == swarmRoleMonitor {
			continue
		}
		// Evaluate wake eligibility:
		//   - Direct @name / @prefix / @all / @#channel wakes members in waiting/stopped/working (coalesced!).
		//   - Non-mention posts wake only members parked with wakeMode == "anything" who see the channel.
		direct := postDirectlyTargetsMember(a.board, post, m, a.state.Members)
		anyMode := m.WakeMode == swarmWakeAnything && postWakesMember(a.board, post, m, swarmWakeAnything, a.state.Members)
		if !direct && !anyMode {
			continue
		}
		// Skip if already covered by wait_since when member is parked (waiting/stopped).
		if (m.RunState == swarmRunWaiting || m.RunState == swarmRunStopped) && post.Seq <= m.WaitSince {
			continue
		}
		wakeID := fmt.Sprintf("sw_%s_%d", m.Name, post.Seq)
		a.upsertPendingWakeLocked(swarmWakeOutboxEntry{
			ID:         wakeID,
			Member:     m.Name,
			TriggerSeq: post.Seq,
			Kind:       "board",
			CreatedAt:  now,
		})
		// Mid-turn injection: if a direct @mention targets an actively running
		// member (worker or coordinator), also push a lightweight mid-turn
		// <system-reminder> notice to its running sessionActor. The durable
		// PendingWakes entry above stays intact until sessionActor durably
		// flushes & acknowledges the mid-turn notice at workerRefreshMsg, so
		// exiting/crashing before refresh still falls back to a clean wake.
		if direct && m.RunState == swarmRunWorking && a.sup != nil && a.sup.IsSessionTurnRunning(m.ConversationID) {
			midTurn = append(midTurn, swarmMidTurnDispatch{
				convID: m.ConversationID,
				notice: swarmMidTurnNoticeMsg{
					SwarmID: a.swarmID,
					Member:  m.Name,
					WakeID:  wakeID,
					Seq:     post.Seq,
					Author:  post.Agent,
					Channel: normalizeBoardChannel(post.Channel),
					Text:    a.formatMidTurnNoticeLocked(m, post),
				},
			})
		}
	}
	return midTurn
}

func memberErrorDedupKey(w swarmWakeOutboxEntry) string {
	if key := strings.TrimSpace(w.DedupKey); key != "" {
		return strings.ToLower(key)
	}
	if strings.HasPrefix(w.ID, "err_") {
		rest := strings.TrimPrefix(w.ID, "err_")
		if idx := strings.LastIndexByte(rest, '_'); idx > 0 {
			return strings.ToLower(rest[:idx])
		}
		return strings.ToLower(rest)
	}
	return ""
}

// upsertPendingWakeLocked coalesces multiple board wakes for the same member
// into a single highest-seq board wake, and deduplicates pending member_error
// wakes for the same (recipient, failing worker) into one fresh consolidated
// error wake so repeated worker failures before the coordinator wakes never spam.
func (a *swarmActor) upsertPendingWakeLocked(entry swarmWakeOutboxEntry) {
	if entry.Kind == "board" {
		for i := range a.state.PendingWakes {
			if a.state.PendingWakes[i].Member == entry.Member && a.state.PendingWakes[i].Kind == "board" {
				if entry.TriggerSeq > a.state.PendingWakes[i].TriggerSeq {
					a.state.PendingWakes[i].TriggerSeq = entry.TriggerSeq
					a.state.PendingWakes[i].ID = entry.ID
				}
				return
			}
		}
	}
	if entry.Kind == "member_error" {
		key := memberErrorDedupKey(entry)
		if key != "" {
			for i := range a.state.PendingWakes {
				cur := &a.state.PendingWakes[i]
				if cur.Member == entry.Member && cur.Kind == "member_error" && memberErrorDedupKey(*cur) == key {
					cur.ID = entry.ID
					cur.TriggerSeq = entry.TriggerSeq
					cur.DedupKey = key
					cur.Text = entry.Text
					cur.CreatedAt = entry.CreatedAt
					cur.Attempts = 0
					return
				}
			}
		}
	}
	a.state.PendingWakes = append(a.state.PendingWakes, entry)
}

func (a *swarmActor) scheduleDeferredFlushLocked(at time.Time) {
	if a.closing {
		return
	}
	if a.deferredTimer != nil && !a.deferredAt.IsZero() && !at.Before(a.deferredAt) {
		return
	}
	d := time.Until(at)
	if d < 10*time.Millisecond {
		d = 10 * time.Millisecond
	}
	if a.deferredTimer == nil {
		a.deferredTimer = time.NewTimer(d)
	} else {
		if !a.deferredTimer.Stop() {
			select {
			case <-a.deferredTimer.C:
			default:
			}
		}
		a.deferredTimer.Reset(d)
	}
	a.deferredTimerCh = a.deferredTimer.C
	a.deferredAt = at
}

func (a *swarmActor) flushPendingWakesLocked() {
	if a.closing || a.sup == nil || a.sup.sessions == nil || len(a.state.PendingWakes) == 0 {
		return
	}
	now := time.Now()
	head := a.headSeqLocked()
	dispatched := false
	stateChanged := false
	type pendingWakeDispatch struct {
		swarmID     string
		convID      string
		wake        swarmWakeOutboxEntry
		leaseEpoch  int64
		prevLease   int64
		memberModel string
		text        string
	}
	var dispatches []pendingWakeDispatch
	for i := range a.state.PendingWakes {
		w := &a.state.PendingWakes[i]
		m := a.state.Members[w.Member]
		if m == nil || m.Killed {
			continue
		}
		// If a previous wake was deferred because the sessionActor was actively
		// running a turn, only re-check liveness after the generous safety backoff
		// (normal flush happens immediately on OnMemberTurnFinished).
		if a.busyDeferred[m.Name] && m.RunState == swarmRunWorking {
			if until, ok := a.wakeBackoff[m.Name]; ok && now.Before(until) {
				a.scheduleDeferredFlushLocked(until)
				continue
			}
			if a.sup.IsSessionTurnRunning(m.ConversationID) {
				// Still genuinely working: refresh lease in RAM, re-arm safety timer,
				// zero LeaseEpoch bumps, zero state.json writes, zero WS spam.
				m.LeaseUntil = now.Add(swarmLeaseTTL).UnixMilli()
				nextUntil := now.Add(swarmWakeBusyBackoff)
				if a.wakeBackoff == nil {
					a.wakeBackoff = map[string]time.Time{}
				}
				a.wakeBackoff[m.Name] = nextUntil
				a.scheduleDeferredFlushLocked(nextUntil)
				continue
			}
			// sessionActor is now idle (e.g. OnMemberTurnFinished was missed):
			// release busy-deferred working state cleanly and fall through to dispatch.
			delete(a.busyDeferred, m.Name)
			delete(a.wakeBackoff, m.Name)
			m.RunState = swarmRunWaiting
			if m.WakeMode == swarmWakeWorking {
				m.WakeMode = swarmWakeMentions
			}
			m.LeaseUntil = 0
			m.TurnOwnPostSeq = 0
			m.TurnWaitRequested = false
			stateChanged = true
		}
		// Max 1 active turn per conversationId: never dispatch while working!
		if m.RunState == swarmRunWorking {
			continue
		}
		// Guard window between onTryPark (inside core.Agent.OnNaturalStop) and
		// sessionActor.finishTurn (OnMemberTurnFinished): do not bump LeaseEpoch
		// or dispatch a competing wake while the exiting turn is closing.
		if pg, ok := a.parkingLease[m.Name]; ok {
			if pg.LeaseEpoch == m.LeaseEpoch && now.Before(pg.Until) {
				a.scheduleDeferredFlushLocked(pg.Until)
				continue
			}
			delete(a.parkingLease, m.Name)
		}
		if until, ok := a.wakeBackoff[m.Name]; ok {
			if now.Before(until) {
				a.scheduleDeferredFlushLocked(until)
				continue
			}
			delete(a.wakeBackoff, m.Name)
		}
		if w.Kind == "board" && w.TriggerSeq <= m.LastNudgedSeq && w.TriggerSeq <= m.LastReadSeq {
			continue
		}
		// Pre-dispatch liveness guard: never bump LeaseEpoch or dispatch a
		// competing wake when sessionActor is still actively running a turn.
		// Restore working state, refresh LeaseUntil in RAM, and wait cleanly
		// for OnMemberTurnFinished (with a generous safety backoff).
		if a.sup.IsSessionTurnRunning(m.ConversationID) {
			if m.RunState != swarmRunWorking || m.WakeMode != swarmWakeWorking {
				m.RunState = swarmRunWorking
				m.WakeMode = swarmWakeWorking
				stateChanged = true
			}
			m.LeaseUntil = now.Add(swarmLeaseTTL).UnixMilli()
			if a.busyDeferred == nil {
				a.busyDeferred = map[string]bool{}
			}
			a.busyDeferred[m.Name] = true
			nextUntil := now.Add(swarmWakeBusyBackoff)
			if a.wakeBackoff == nil {
				a.wakeBackoff = map[string]time.Time{}
			}
			a.wakeBackoff[m.Name] = nextUntil
			a.scheduleDeferredFlushLocked(nextUntil)
			continue
		}
		// Claim lease before dispatching to sessionActor.
		prevLease := m.LeaseEpoch
		m.LeaseEpoch++
		m.LeaseUntil = now.Add(swarmLeaseTTL).UnixMilli()
		m.RunState = swarmRunWorking
		m.WakeMode = swarmWakeWorking
		m.TurnOwnPostSeq = 0
		m.TurnWaitRequested = false
		if w.TriggerSeq > m.LastNudgedSeq {
			m.LastNudgedSeq = w.TriggerSeq
		}
		w.Attempts++
		dispatched = true

		text := a.formatWakePromptLocked(m, *w, head)
		dispatches = append(dispatches, pendingWakeDispatch{
			swarmID:     a.swarmID,
			convID:      m.ConversationID,
			wake:        *w,
			leaseEpoch:  m.LeaseEpoch,
			prevLease:   prevLease,
			memberModel: m.Model,
			text:        text,
		})
	}
	if dispatched || stateChanged {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}
	for _, d := range dispatches {
		go a.sup.deliverSwarmWakeWithPrev(d.swarmID, d.convID, d.wake, d.leaseEpoch, d.prevLease, d.memberModel, d.text)
	}
}

func (a *swarmActor) formatWakePromptLocked(m *swarmMemberState, w swarmWakeOutboxEntry, head int) string {
	var parts []string
	switch w.Kind {
	case "board":
		parts = append(parts, fmt.Sprintf("[swarm] new board message #%d", w.TriggerSeq))
		if head > m.LastReadSeq {
			if m.Role == swarmRoleCoordinator {
				parts = append(parts, fmt.Sprintf("[board] the latest message is #%d (you have read up to #%d). Read anything you have missed, take any needed coordination action, and conclude via finish_entire_request with a concise 1-paragraph progress update for the user explaining what finished, what you dispatched/changed, and what is running next (answering via finish_entire_request automatically parks you at zero tokens while workers execute — never call swarm_wait as coordinator).", head, m.LastReadSeq))
			} else {
				parts = append(parts, fmt.Sprintf("[board] the latest message is #%d (you have read up to #%d). Read anything you have missed, and wait for messages when you have nothing left to do.", head, m.LastReadSeq))
			}
		}
	case "member_error":
		parts = append(parts, w.Text)
	case "restart":
		parts = append(parts, w.Text)
	case "steer":
		parts = append(parts, w.Text)
	default:
		if w.Text != "" {
			parts = append(parts, w.Text)
		}
	}
	if m.Role == swarmRoleCoordinator && w.Kind != "board" {
		parts = append(parts, "After handling this update, conclude via finish_entire_request with a concise 1-paragraph progress update for the user explaining what happened and what workers are doing next (answering via finish_entire_request already parks you at zero tokens while workers execute — never call swarm_wait as coordinator).")
	}
	return "<system-reminder>\n" + strings.Join(parts, "\n\n") + "\n</system-reminder>"
}

// ---- Command Handlers ----

func (a *swarmActor) onSetTitle(m swarmSetTitleMsg) swarmCmdResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil || caller.Role != swarmRoleCoordinator {
		return swarmCmdResult{Err: "only the coordinator can set the swarm title"}
	}
	title := strings.TrimSpace(m.Title)
	if title == "" {
		return swarmCmdResult{Err: "title is required"}
	}
	a.state.Title = truncateRunes(title, 120)
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	out, _ := json.Marshal(map[string]any{"status": "titled", "title": a.state.Title})
	return swarmCmdResult{
		Text:    string(out),
		Details: map[string]any{"action": "title", "title": a.state.Title},
	}
}

func (a *swarmActor) onReserveAdd(m swarmReserveAddMsg) swarmReserveAddResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil || caller.Killed {
		return swarmReserveAddResult{Err: "caller is not an active member of this swarm"}
	}
	if caller.Role == swarmRoleMonitor {
		return swarmReserveAddResult{Err: "monitor cannot add swarm workers"}
	}
	for _, name := range m.Names {
		if err := validateSwarmMemberName(name); err != nil {
			return swarmReserveAddResult{Err: err.Error()}
		}
		if _, exists := a.state.Members[name]; exists {
			return swarmReserveAddResult{Err: fmt.Sprintf("the swarm already has a member named %q", name)}
		}
		if a.reserved[name] {
			return swarmReserveAddResult{Err: fmt.Sprintf("a worker named %q is already being created", name)}
		}
	}
	// Resolve fork source if requested.
	var forkConvID, forkName string
	if fs := strings.TrimSpace(m.ForkSource); fs != "" {
		target := a.state.Members[fs]
		if target == nil && strings.EqualFold(fs, swarmRoleCoordinator) {
			target = a.state.Members[swarmRoleCoordinator]
		}
		if target == nil {
			return swarmReserveAddResult{Err: fmt.Sprintf("fork source %q not found in swarm roster", fs)}
		}
		forkConvID = target.ConversationID
		forkName = target.Name
	}

	// Validate target channels (helpers inherit creator channels when omitted).
	targetChannels := dedupeChannelList(m.Channels)
	if len(targetChannels) == 0 && caller.Role != swarmRoleCoordinator {
		targetChannels = cloneStringSlice(caller.Channels)
	}
	chState := rebuildChannelStateAt(a.board, 0)
	for _, ch := range targetChannels {
		if err := validateSwarmChannelName(ch); err != nil {
			return swarmReserveAddResult{Err: err.Error()}
		}
		if info, exists := chState.Channels[ch]; exists && info.ArchivedSeq > 0 {
			return swarmReserveAddResult{Err: fmt.Sprintf("channel %q is archived and cannot accept new workers", ch)}
		}
	}

	// Reserve names atomically.
	for _, name := range m.Names {
		a.reserved[name] = true
	}
	workerCount := 0
	for _, mem := range a.state.Members {
		if mem != nil && mem.Role != swarmRoleCoordinator {
			workerCount++
		}
	}
	return swarmReserveAddResult{
		CallerName:       caller.Name,
		CallerRole:       caller.Role,
		CallerChannels:   cloneStringSlice(caller.Channels),
		ForkSourceConvID: forkConvID,
		ForkSourceName:   forkName,
		TargetChannels:   targetChannels,
		CoordinatorID:    a.state.CoordinatorSessionID,
		Title:            a.state.Title,
		FirstWorker:      workerCount == 0,
	}
}

func (a *swarmActor) onCommitAdd(m swarmCommitAddMsg) swarmCommitAddResult {
	defer func() {
		for _, ent := range m.Entries {
			delete(a.reserved, ent.Name)
		}
	}()
	now := time.Now()
	nowMs := now.UnixMilli()

	// Ensure any requested non-main channels exist and subscribe newly added members via control rows.
	chState := rebuildChannelStateAt(a.board, 0)
	for _, ch := range m.TargetChannels {
		if _, exists := chState.Channels[ch]; !exists {
			ctrl := &SwarmControlPayload{Op: "create", Channel: ch}
			_, _ = a.appendBoardLocked(m.CallerName, "main", swarmMsgKindControl, fmt.Sprintf("created channel #%s", ch), "", ctrl)
			chState = rebuildChannelStateAt(a.board, 0)
		}
	}
	if len(m.TargetChannels) > 0 {
		for _, ch := range m.TargetChannels {
			prev := map[string][]string{}
			next := map[string][]string{}
			var addedNames []string
			for _, ent := range m.Entries {
				prev[ent.Name] = nil
				next[ent.Name] = cloneStringSlice(m.TargetChannels)
				addedNames = append(addedNames, ent.Name)
			}
			ctrl := &SwarmControlPayload{
				Op:      "subscribe",
				Channel: ch,
				Members: addedNames,
				Prev:    prev,
				Next:    next,
			}
			_, _ = a.appendBoardLocked(m.CallerName, "main", swarmMsgKindControl, fmt.Sprintf("subscribed %s to #%s", strings.Join(addedNames, ", "), ch), "", ctrl)
		}
	}

	briefChannel := "main"
	if len(m.TargetChannels) > 0 {
		briefChannel = m.TargetChannels[0]
	}

	briefSeqs := make(map[string]int, len(m.Entries))
	leaseByMem := make(map[string]int64, len(m.Entries))
	addedNames := make([]string, 0, len(m.Entries))
	for _, ent := range m.Entries {
		role := ent.Role
		if role == "" {
			if isSwarmObserverRoleOrName("", ent.Name) {
				role = swarmRoleMonitor
			} else {
				role = swarmRoleWorker
			}
		}
		mem := &swarmMemberState{
			SwarmMember: SwarmMember{
				Name:             ent.Name,
				ConversationID:   ent.ConversationID,
				Role:             role,
				AddedBy:          ent.AddedBy,
				RunState:         swarmRunWorking,
				WakeMode:         swarmWakeWorking,
				WaitSince:        0,
				LastReadSeq:      0,
				Model:            ent.Model,
				ModelDisplayName: ent.ModelDisplayName,
				WorkspaceMode:    ent.WorkspaceMode,
				WorkspacePath:    ent.WorkspacePath,
				BaseRevision:     ent.BaseRevision,
				Channels:         cloneStringSlice(m.TargetChannels),
				CreatedAt:        nowMs,
			},
			SourceCWD:    ent.SourceCWD,
			DesiredModel: ent.Model,
			AppliedModel: ent.Model,
			LeaseEpoch:   1,
			LeaseUntil:   now.Add(swarmLeaseTTL).UnixMilli(),
			ForkSource:   ent.ForkSource,
		}
		a.state.Members[ent.Name] = mem
		addedNames = append(addedNames, ent.Name)

		briefText := fmt.Sprintf("@%s %s", ent.Name, strings.TrimSpace(ent.Brief))
		post, err := a.appendBoardLocked(m.CallerName, briefChannel, swarmMsgKindBrief, briefText, "", nil)
		if err != nil {
			// Roll back ALL shards added so far in this batch so partial failure
			// never strands ghost members in a.state.Members after caller rollback.
			head := a.headSeqLocked()
			for _, added := range addedNames {
				delete(a.state.Members, added)
				a.dropPendingBoardWakeLocked(added, head)
			}
			a.persistStateLocked()
			a.publishRollup()
			return swarmCommitAddResult{Err: err.Error()}
		}
		// Fresh worker starts with cursor positioned at its startup brief (receives brief directly).
		// Monitor starts at 0 so it reads the entire board.
		if role == swarmRoleMonitor {
			mem.LastReadSeq = 0
			mem.WaitSince = 0
		} else {
			mem.LastReadSeq = post.Seq
			mem.WaitSince = post.Seq
		}
		mem.LastNudgedSeq = post.Seq
		mem.InitialBriefSeq = post.Seq
		briefSeqs[ent.Name] = post.Seq
		leaseByMem[ent.Name] = mem.LeaseEpoch
		// Remove redundant self-brief board wake from pending wakes (startup prompt delivers brief directly).
		a.dropPendingBoardWakeLocked(ent.Name, post.Seq)
	}
	a.state.Phase = swarmPhaseOpen
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	a.flushPendingWakesLocked()

	return swarmCommitAddResult{
		BriefSeqs:  briefSeqs,
		LeaseByMem: leaseByMem,
		HeadSeq:    a.headSeqLocked(),
	}
}

func (a *swarmActor) dropPendingBoardWakeLocked(member string, maxSeq int) {
	kept := a.state.PendingWakes[:0]
	for _, w := range a.state.PendingWakes {
		if w.Member == member && w.Kind == "board" && w.TriggerSeq <= maxSeq {
			continue
		}
		kept = append(kept, w)
	}
	a.state.PendingWakes = kept
}

func (a *swarmActor) onStatus(_ swarmStatusMsg) swarmCmdResult {
	head := a.headSeqLocked()
	tailFrom := 1
	if head > swarmDefaultTailLimit {
		tailFrom = head - swarmDefaultTailLimit + 1
	}
	members := a.sortedMembersLocked()
	wireMembers := make([]map[string]any, 0, len(members))
	for _, m := range members {
		state := m.RunState
		if !m.Killed && m.ActiveBgCount > 0 && state == swarmRunWaiting {
			state = swarmRunWorking
		}
		row := map[string]any{
			"name":          m.Name,
			"role":          m.Role,
			"model":         m.Model,
			"state":         state,
			"wake_mode":     m.WakeMode,
			"killed":        m.Killed,
			"last_read_seq": m.LastReadSeq,
		}
		if m.ModelDisplayName != "" {
			row["model_display_name"] = m.ModelDisplayName
		}
		if m.AddedBy != "" {
			row["added_by"] = m.AddedBy
		}
		if m.LastPostSeq > 0 {
			row["last_post_seq"] = m.LastPostSeq
		}
		if m.LastPostTime != "" {
			row["last_post_time"] = m.LastPostTime
		}
		if m.WorkspaceMode != "" && m.WorkspaceMode != WorkspaceModeInherit {
			row["workspace_mode"] = m.WorkspaceMode
			row["workspace"] = m.WorkspacePath
		}
		if len(m.Channels) > 0 {
			row["channels"] = m.Channels
		}
		if m.ActiveBgCount > 0 {
			row["active_bg_count"] = m.ActiveBgCount
			row["active_bg_label"] = m.ActiveBgLabel
		}
		if m.LastError != "" {
			row["last_error"] = m.LastError
			row["last_error_kind"] = m.LastErrorKind
		}
		wireMembers = append(wireMembers, row)
	}
	payload := map[string]any{
		"title":         a.state.Title,
		"phase":         a.state.Phase,
		"head":          head,
		"tail_from_seq": tailFrom,
		"open_board":    "[Open Swarm Board](swarm:board)",
		"members":       wireMembers,
	}
	raw, _ := json.Marshal(payload)
	return swarmCmdResult{Text: string(raw), Details: payload}
}

func (a *swarmActor) onPost(m swarmPostMsg) swarmCmdResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil {
		return swarmCmdResult{Err: "caller is not a member of this swarm"}
	}
	if caller.Killed {
		return swarmCmdResult{Err: fmt.Sprintf("member %q has been killed and cannot post", caller.Name)}
	}
	// Lease fencing: reject posts from stale/expired executors!
	if m.LeaseEpoch > 0 && caller.LeaseEpoch > 0 && m.LeaseEpoch != caller.LeaseEpoch {
		return swarmCmdResult{Err: fmt.Sprintf("stale lease epoch (%d != %d): turn lost ownership", m.LeaseEpoch, caller.LeaseEpoch)}
	}
	// Active board post proves live turn progress: refresh active LeaseUntil in RAM.
	if caller.RunState == swarmRunWorking && caller.LeaseUntil > 0 {
		if next := time.Now().Add(swarmLeaseTTL).UnixMilli(); next > caller.LeaseUntil {
			caller.LeaseUntil = next
		}
	}

	// Determine target channel (default: member's first subscribed channel, or "main").
	ch := strings.TrimSpace(m.Channel)
	if ch == "" {
		if len(caller.Channels) > 0 && caller.Role == swarmRoleWorker {
			ch = caller.Channels[0]
		} else {
			ch = "main"
		}
	}
	ch = normalizeBoardChannel(ch)
	chState := rebuildChannelStateAt(a.board, 0)
	if ch != "main" {
		info, exists := chState.Channels[ch]
		if !exists {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q does not exist", ch)}
		}
		if info.ArchivedSeq > 0 {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q is archived and cannot accept new posts", ch)}
		}
	}

	// Reject @#main and @#<archived> pings cleanly!
	pm := parseBoardMentions(m.Text, a.state.Members)
	if pm.InvalidMainPing {
		return swarmCmdResult{Err: "@#main is not allowed; use @all to address the whole swarm"}
	}
	for _, pingedCh := range pm.Channels {
		info, exists := chState.Channels[pingedCh]
		if exists && info.ArchivedSeq > 0 {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q is archived and cannot be pinged with @#%s", pingedCh, pingedCh)}
		}
	}

	post, err := a.appendBoardLocked(caller.Name, ch, swarmMsgKindPost, m.Text, m.RequestID, nil)
	if err != nil {
		return swarmCmdResult{Err: err.Error()}
	}
	// Dispatch newly enqueued wakes immediately.
	a.flushPendingWakesLocked()

	resp := map[string]any{"status": "posted", "seq": post.Seq}
	if post.Channel != "" {
		resp["channel"] = post.Channel
	}
	raw, _ := json.Marshal(resp)
	return swarmCmdResult{Text: string(raw), Details: resp}
}

func (a *swarmActor) onRead(m swarmReadMsg) swarmCmdResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil {
		return swarmCmdResult{Err: "caller is not a member of this swarm"}
	}
	if caller.RunState == swarmRunWorking && caller.LeaseUntil > 0 {
		if next := time.Now().Add(swarmLeaseTTL).UnixMilli(); next > caller.LeaseUntil {
			caller.LeaseUntil = next
		}
	}
	head := a.headSeqLocked()

	// Compact live-roster status table (never advances last_read_seq).
	if m.Status {
		return a.formatReadStatusTableLocked(head)
	}

	// Point read by exact seqs: NEVER advances caller.LastReadSeq!
	if len(m.Seqs) > 0 {
		bySeq := make(map[int]SwarmBoardMessage, len(a.board))
		for _, p := range a.board {
			bySeq[p.Seq] = p
		}
		var matched []SwarmBoardMessage
		for _, seq := range m.Seqs {
			if p, ok := bySeq[seq]; ok {
				matched = append(matched, cloneSwarmBoardMessage(p))
			}
		}
		resp := map[string]any{"messages": matched, "head": head}
		raw, _ := json.Marshal(resp)
		return swarmCmdResult{Text: string(raw), Details: map[string]any{"head": head, "count": len(matched), "pointRead": true}}
	}

	limit := m.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > swarmDefaultTailLimit {
		limit = swarmDefaultTailLimit
	}

	chFilter := strings.ToLower(strings.TrimSpace(m.Channel))
	var eligible []SwarmBoardMessage
	for _, p := range a.board {
		if p.Kind == swarmMsgKindControl {
			continue
		}
		if m.HasSince && p.Seq <= m.Since {
			continue
		}
		if chFilter == "*" {
			eligible = append(eligible, p)
		} else if chFilter != "" {
			if normalizeBoardChannel(p.Channel) == chFilter {
				eligible = append(eligible, p)
			}
		} else {
			if postVisibleInDefaultFeed(a.board, p, caller, a.state.Members) {
				eligible = append(eligible, p)
			}
		}
	}

	hasMore := false
	var page []SwarmBoardMessage
	if !m.HasSince {
		// Without since: return the most recent `limit` messages (oldest first).
		if len(eligible) > limit {
			page = eligible[len(eligible)-limit:]
		} else {
			page = eligible
		}
	} else {
		// With since: return the oldest `limit` messages after since.
		if len(eligible) > limit {
			page = eligible[:limit]
			hasMore = true
		} else {
			page = eligible
		}
	}

	// Advance caller.LastReadSeq monotonically on feed reads (NOT point reads).
	nextCursor := caller.LastReadSeq
	if len(page) > 0 {
		lastSeq := page[len(page)-1].Seq
		if lastSeq > nextCursor {
			nextCursor = lastSeq
		}
	}
	if nextCursor > caller.LastReadSeq {
		caller.LastReadSeq = nextCursor
		a.pruneMidTurnAckedLocked(caller.Name, caller.LastReadSeq)
		if chFilter == "" || chFilter == "*" {
			a.dropPendingBoardWakeLocked(caller.Name, caller.LastReadSeq)
		} else if len(page) > 0 {
			seenSeq := make(map[int]bool, len(page))
			for _, p := range page {
				seenSeq[p.Seq] = true
			}
			kept := a.state.PendingWakes[:0]
			for _, w := range a.state.PendingWakes {
				if w.Member == caller.Name && w.Kind == "board" && seenSeq[w.TriggerSeq] {
					continue
				}
				kept = append(kept, w)
			}
			a.state.PendingWakes = kept
		}
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}

	outMsgs := make([]SwarmBoardMessage, len(page))
	for i, p := range page {
		outMsgs[i] = cloneSwarmBoardMessage(p)
	}
	resp := map[string]any{
		"messages":    outMsgs,
		"head":        head,
		"next_cursor": nextCursor,
		"has_more":    hasMore,
	}
	raw, _ := json.Marshal(resp)
	return swarmCmdResult{
		Text:    string(raw),
		Details: map[string]any{"head": head, "count": len(outMsgs), "nextCursor": nextCursor, "hasMore": hasMore},
	}
}

func (a *swarmActor) formatReadStatusTableLocked(head int) swarmCmdResult {
	killedCount := 0
	var live []*swarmMemberState
	for _, m := range a.state.Members {
		if m == nil {
			continue
		}
		if m.Killed {
			killedCount++
			continue
		}
		live = append(live, m)
	}
	sort.Slice(live, func(i, j int) bool {
		if live[i].Role == swarmRoleCoordinator && live[j].Role != swarmRoleCoordinator {
			return true
		}
		if live[j].Role == swarmRoleCoordinator && live[i].Role != swarmRoleCoordinator {
			return false
		}
		return live[i].Name < live[j].Name
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Swarm: %s (phase: %s, head: #%d, live: %d, killed: %d)\n", a.state.Title, a.state.Phase, head, len(live), killedCount)
	b.WriteString("| member | role | state | parked on | read | last post |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, m := range live {
		st := m.RunState
		if m.ActiveBgCount > 0 && st == swarmRunWaiting {
			st = fmt.Sprintf("working (bg:%d)", m.ActiveBgCount)
		}
		parked := "—"
		if m.RunState == swarmRunWaiting || m.RunState == swarmRunStopped {
			parked = fmt.Sprintf("%s >#%d", m.WakeMode, m.WaitSince)
		}
		lastPost := "—"
		if m.LastPostSeq > 0 {
			lastPost = fmt.Sprintf("#%d", m.LastPostSeq)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | #%d | %s |\n", m.Name, m.Role, st, parked, m.LastReadSeq, lastPost)
	}
	return swarmCmdResult{
		Text:    b.String(),
		Details: map[string]any{"status": true, "head": head, "live": len(live), "killed": killedCount},
	}
}

func (a *swarmActor) onWait(m swarmWaitMsg) swarmWaitOutcome {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil {
		return swarmWaitOutcome{Err: "caller is not a member of this swarm"}
	}
	if caller.Role == swarmRoleCoordinator {
		return swarmWaitOutcome{
			Err: "the coordinator must not park silently via swarm_wait — call finish_entire_request with a concise 1-paragraph progress update in final_message_to_user explaining what changed and what workers are doing next (answering via finish_entire_request already parks you at zero tokens while workers execute)",
		}
	}
	if caller.Killed {
		return swarmWaitOutcome{Err: fmt.Sprintf("member %q has been killed", caller.Name)}
	}
	if m.LeaseEpoch > 0 && caller.LeaseEpoch > 0 && m.LeaseEpoch != caller.LeaseEpoch {
		return swarmWaitOutcome{Err: fmt.Sprintf("stale lease epoch (%d != %d): turn lost ownership", m.LeaseEpoch, caller.LeaseEpoch)}
	}
	// Promote effective_since over caller's own post_message in this same turn!
	effectiveSince := m.Since
	if caller.TurnOwnPostSeq > effectiveSince {
		effectiveSince = caller.TurnOwnPostSeq
	}
	wakeMode := swarmWakeMentions
	if !m.MentionsOnly {
		wakeMode = swarmWakeAnything
	}
	caller.TurnWaitRequested = true
	caller.TurnWaitSince = effectiveSince
	caller.TurnWaitMode = wakeMode
	caller.WaitSince = effectiveSince
	caller.WakeMode = wakeMode
	a.persistStateLocked()

	var text string
	if m.MentionsOnly {
		text = fmt.Sprintf("Waiting for a message that calls on you by name, or on @all posted after #%d.", effectiveSince)
	} else {
		text = fmt.Sprintf("Waiting for any message posted after #%d.", effectiveSince)
	}
	return swarmWaitOutcome{
		EffectiveSince: effectiveSince,
		WakeMode:       wakeMode,
		Text:           text,
	}
}

// onTryPark is the synchronous Stop hook (invoked right before closing a turn).
// Runs serialized on the swarmActor goroutine — the exact same serialization as
// append — guaranteeing zero missed messages in BOTH park-before-append and
// append-before-park orderings!
func (a *swarmActor) onTryPark(m swarmTryParkMsg) swarmTryParkOutcome {
	member := a.memberByConvIDLocked(m.MemberConvID)
	if member == nil || member.Killed {
		return swarmTryParkOutcome{Blocked: false}
	}
	// Lease fencing: a stale executor cannot park or close the current turn.
	if m.LeaseEpoch > 0 && member.LeaseEpoch > 0 && m.LeaseEpoch != member.LeaseEpoch {
		return swarmTryParkOutcome{Blocked: false}
	}

	wakeMode := swarmWakeMentions
	effectiveSince := member.WaitSince
	if member.TurnWaitRequested {
		wakeMode = member.TurnWaitMode
		effectiveSince = member.TurnWaitSince
	} else {
		if member.LastReadSeq > effectiveSince {
			effectiveSince = member.LastReadSeq
		}
	}
	// Always promote over any own post_message in this turn (even if tool batch ran swarm_wait before post_message!).
	if member.TurnOwnPostSeq > effectiveSince {
		effectiveSince = member.TurnOwnPostSeq
	}
	member.WaitSince = effectiveSince
	member.WakeMode = wakeMode

	// Check if any eligible normal board post with seq > effectiveSince already exists!
	// Briefs (whose addressee already received its startup brief directly) and
	// posts already absorbed mid-turn during this turn must not spuriously block parking.
	for _, post := range a.board {
		if post.Seq <= effectiveSince {
			continue
		}
		if post.Kind == swarmMsgKindControl || post.Kind == swarmMsgKindBrief {
			continue
		}
		if a.midTurnAcked[member.Name][post.Seq] {
			continue
		}
		if postWakesMember(a.board, post, member, wakeMode, a.state.Members) {
			member.LastParkBlockedSeq = post.Seq
			member.TurnWaitRequested = false
			member.RunState = swarmRunWorking
			if member.LeaseUntil > 0 {
				if next := time.Now().Add(swarmLeaseTTL).UnixMilli(); next > member.LeaseUntil {
					member.LeaseUntil = next
				}
			}
			a.dropPendingBoardWakeLocked(member.Name, post.Seq)
			a.persistStateLocked()
			a.emitRosterUpdateLocked()

			head := a.headSeqLocked()
			var nudge string
			if member.Role == swarmRoleCoordinator {
				nudge = fmt.Sprintf(
					"<system-warn>Stop hook blocked termination: [board] new messages arrived; read_board before concluding\n[board] the latest message is #%d (you have read up to #%d). Read anything you have missed, take any needed coordination action, and conclude via finish_entire_request with a concise 1-paragraph progress update for the user explaining what changed and what workers are doing next (answering via finish_entire_request already parks you at zero tokens — never call swarm_wait as coordinator).</system-warn>",
					head, member.LastReadSeq,
				)
			} else {
				nudge = fmt.Sprintf(
					"<system-warn>Stop hook blocked termination: [board] new messages arrived; read_board before waiting again\n[board] the latest message is #%d (you have read up to #%d). Read anything you have missed, and wait for messages when you have nothing left to do.</system-warn>",
					head, member.LastReadSeq,
				)
			}
			return swarmTryParkOutcome{
				Blocked:    true,
				Nudge:      nudge,
				BlockedSeq: post.Seq,
			}
		}
	}

	// No eligible post exists yet: atomically transition member to waiting!
	// Any append arriving AFTER this point sees RunState == "waiting" and queues a wake.
	// Guard the brief window until sessionActor.finishTurn lands OnMemberTurnFinished
	// so flushPendingWakesLocked does not bump LeaseEpoch or dispatch into a
	// still-exiting turn.
	member.RunState = swarmRunWaiting
	member.TurnWaitRequested = false
	member.TurnOwnPostSeq = 0
	member.LeaseUntil = 0
	delete(a.busyDeferred, member.Name)
	a.dropPendingBoardWakeLocked(member.Name, effectiveSince)
	a.pruneMidTurnAckedLocked(member.Name, effectiveSince)
	if a.parkingLease == nil {
		a.parkingLease = map[string]swarmParkingGuard{}
	}
	a.parkingLease[member.Name] = swarmParkingGuard{
		LeaseEpoch: member.LeaseEpoch,
		Until:      time.Now().Add(swarmParkingGuardTTL),
	}
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	return swarmTryParkOutcome{Blocked: false}
}

func (a *swarmActor) onPlanUpdate(m swarmPlanUpdateMsg) swarmCmdResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil || caller.Role != swarmRoleCoordinator {
		return swarmCmdResult{Err: "only the coordinator can update swarm_plan"}
	}
	if err := validateSwarmPlanTasks(m.Plan); err != nil {
		return swarmCmdResult{Err: err.Error()}
	}
	if err := saveSwarmPlan(swarmPlanPath(a.rootDir, a.swarmID), m.Plan); err != nil {
		return swarmCmdResult{Err: err.Error()}
	}
	wasFirstPlan := a.plan == nil
	a.plan = cloneSwarmPlan(m.Plan)
	a.state.UpdatedAt = time.Now().UnixMilli()
	a.persistStateLocked()
	a.emit(map[string]any{
		"type":      "swarm_plan_update",
		"hostId":    a.sup.host(),
		"sessionId": a.state.CoordinatorSessionID,
		"swarmId":   a.state.SwarmID,
		"plan":      cloneSwarmPlan(a.plan),
	})
	resp := map[string]any{"status": "updated", "plan": a.plan}
	if wasFirstPlan {
		for _, mem := range a.state.Members {
			if mem != nil && !mem.Killed && mem.Role != swarmRoleCoordinator {
				resp["note"] = "Overview plan saved. Kickoff is complete — call finish_entire_request NOW with a concise kickoff summary and [Open Swarm Board](swarm:board) on its own line to park at zero tokens while workers execute (this does NOT end the swarm; you will wake automatically when workers report back). Do not keep reading files or duplicating worker work."
				break
			}
		}
	}
	raw, _ := json.Marshal(resp)
	return swarmCmdResult{Text: string(raw), Details: map[string]any{"status": "updated"}}
}

func (a *swarmActor) onChannelOp(m swarmChannelOpMsg) swarmCmdResult {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil || caller.Killed {
		return swarmCmdResult{Err: "caller is not an active member of this swarm"}
	}
	op := strings.ToLower(strings.TrimSpace(m.Op))
	chState := rebuildChannelStateAt(a.board, 0)

	if op == "list" {
		chs := channelListSorted(a.board)
		if chs == nil {
			chs = []SwarmChannelInfo{}
		}
		raw, _ := json.Marshal(map[string]any{"channels": chs})
		return swarmCmdResult{Text: string(raw), Details: map[string]any{"op": "list", "channels": chs}}
	}

	chName := strings.ToLower(strings.TrimSpace(m.Channel))
	if err := validateSwarmChannelName(chName); err != nil {
		return swarmCmdResult{Err: err.Error()}
	}

	switch op {
	case "create":
		if _, exists := chState.Channels[chName]; exists {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q already exists", chName)}
		}
		topic := truncateRunes(strings.TrimSpace(m.Topic), 140)
		ctrl := &SwarmControlPayload{Op: "create", Channel: chName, Topic: topic}
		post, err := a.appendBoardLocked(caller.Name, "main", swarmMsgKindControl, fmt.Sprintf("created channel #%s", chName), "", ctrl)
		if err != nil {
			return swarmCmdResult{Err: err.Error()}
		}
		a.emitRosterUpdateLocked()
		raw, _ := json.Marshal(map[string]any{"status": "created", "channel": chName, "seq": post.Seq})
		return swarmCmdResult{Text: string(raw), Details: map[string]any{"op": "create", "channel": chName, "seq": post.Seq}}

	case "subscribe", "unsubscribe":
		info, exists := chState.Channels[chName]
		if !exists {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q does not exist", chName)}
		}
		if op == "subscribe" && info.ArchivedSeq > 0 {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q is archived", chName)}
		}
		targetName := strings.TrimSpace(m.MemberName)
		if targetName == "" {
			targetName = caller.Name
		}
		target := a.state.Members[targetName]
		if target == nil || target.Killed {
			return swarmCmdResult{Err: fmt.Sprintf("member %q not found or killed", targetName)}
		}
		if caller.Role != swarmRoleCoordinator && target.Name != caller.Name && target.AddedBy != caller.Name {
			return swarmCmdResult{Err: fmt.Sprintf("member %q can only manage channels for itself or its own helpers", caller.Name)}
		}
		prevList := cloneStringSlice(chState.MemberChans[target.Name])
		var nextList []string
		if op == "subscribe" {
			nextList = dedupeChannelList(append(cloneStringSlice(prevList), chName))
		} else {
			for _, c := range prevList {
				if c != chName {
					nextList = append(nextList, c)
				}
			}
		}
		ctrl := &SwarmControlPayload{
			Op:      op,
			Channel: chName,
			Members: []string{target.Name},
			Prev:    map[string][]string{target.Name: prevList},
			Next:    map[string][]string{target.Name: nextList},
		}
		post, err := a.appendBoardLocked(caller.Name, "main", swarmMsgKindControl, fmt.Sprintf("%sd %s on #%s", op, target.Name, chName), "", ctrl)
		if err != nil {
			return swarmCmdResult{Err: err.Error()}
		}
		target.Channels = nextList
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
		raw, _ := json.Marshal(map[string]any{"status": op + "d", "channel": chName, "member": target.Name, "channels": nextList, "seq": post.Seq})
		return swarmCmdResult{Text: string(raw), Details: map[string]any{"op": op, "channel": chName, "member": target.Name}}

	case "archive":
		info, exists := chState.Channels[chName]
		if !exists {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q does not exist", chName)}
		}
		if info.ArchivedSeq > 0 {
			return swarmCmdResult{Err: fmt.Sprintf("channel %q is already archived", chName)}
		}
		if caller.Role != swarmRoleCoordinator && info.CreatedBy != caller.Name {
			return swarmCmdResult{Err: "only the coordinator or channel creator can archive a channel"}
		}
		ctrl := &SwarmControlPayload{Op: "archive", Channel: chName}
		post, err := a.appendBoardLocked(caller.Name, "main", swarmMsgKindControl, fmt.Sprintf("archived channel #%s", chName), "", ctrl)
		if err != nil {
			return swarmCmdResult{Err: err.Error()}
		}
		a.emitRosterUpdateLocked()
		raw, _ := json.Marshal(map[string]any{"status": "archived", "channel": chName, "seq": post.Seq})
		return swarmCmdResult{Text: string(raw), Details: map[string]any{"op": "archive", "channel": chName, "seq": post.Seq}}

	default:
		return swarmCmdResult{Err: fmt.Sprintf("unknown channel op %q (expected create, list, subscribe, unsubscribe, archive)", op)}
	}
}

func (a *swarmActor) onKillReq(m swarmKillReqMsg) swarmKillOutcome {
	var caller *swarmMemberState
	if !m.FromClient {
		caller = a.memberByConvIDLocked(m.CallerConvID)
		if caller == nil || caller.Killed {
			return swarmKillOutcome{Err: "caller is not an active member of this swarm"}
		}
	}
	name := strings.TrimSpace(m.Name)
	if name == "" {
		return swarmKillOutcome{Err: "member name is required"}
	}
	if name == swarmRoleCoordinator {
		return swarmKillOutcome{Err: "cannot kill coordinator"}
	}

	var matched []*swarmMemberState
	if exact := a.state.Members[name]; exact != nil {
		matched = append(matched, exact)
	} else {
		// Group prefix kill: matches non-killed <name>-<digits> shards.
		prefix := strings.ToLower(name)
		for _, mem := range a.state.Members {
			if mem == nil || mem.Killed || mem.Role == swarmRoleCoordinator {
				continue
			}
			if sm := swarmShardNameRe.FindStringSubmatch(strings.ToLower(mem.Name)); len(sm) == 2 && sm[1] == prefix {
				matched = append(matched, mem)
			}
		}
		sort.Slice(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	}
	if len(matched) == 0 {
		return swarmKillOutcome{Err: fmt.Sprintf("no member named %q in swarm", name)}
	}

	// Enforce added_by permission boundary before mutating anything!
	for _, target := range matched {
		if target.Role == swarmRoleCoordinator {
			return swarmKillOutcome{Err: "cannot kill coordinator"}
		}
		if target.Killed {
			return swarmKillOutcome{Err: fmt.Sprintf("member %q is already killed", target.Name)}
		}
		if !m.FromClient && caller.Role != swarmRoleCoordinator && target.AddedBy != caller.Name {
			return swarmKillOutcome{Err: fmt.Sprintf("worker %q can only kill helpers it added (not %q)", caller.Name, target.Name)}
		}
	}

	// Mark killed (NEVER kills helpers whose AddedBy == target.Name!).
	targets := make([]swarmKillTarget, 0, len(matched))
	killedSet := map[string]bool{}
	for _, target := range matched {
		target.Killed = true
		target.RunState = swarmRunKilled
		target.LeaseEpoch++
		target.LeaseUntil = 0
		target.HasPendingApproval = false
		target.ActiveBgCount = 0
		target.ActiveBgLabel = ""
		delete(a.busyDeferred, target.Name)
		delete(a.parkingLease, target.Name)
		delete(a.wakeBackoff, target.Name)
		delete(a.midTurnAcked, target.Name)
		killedSet[target.Name] = true
		targets = append(targets, swarmKillTarget{
			Name:           target.Name,
			ConversationID: target.ConversationID,
			WorkspaceMode:  target.WorkspaceMode,
			WorkspacePath:  target.WorkspacePath,
			SourceCWD:      target.SourceCWD,
		})
	}
	// Drop pending wakes for killed members.
	kept := a.state.PendingWakes[:0]
	for _, w := range a.state.PendingWakes {
		if !killedSet[w.Member] {
			kept = append(kept, w)
		}
	}
	a.state.PendingWakes = kept
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	return swarmKillOutcome{Targets: targets}
}

func (a *swarmActor) onModelSwitchReq(m swarmModelSwitchReqMsg) swarmModelSwitchOutcome {
	var caller *swarmMemberState
	if !m.FromClient {
		caller = a.memberByConvIDLocked(m.CallerConvID)
		if caller == nil || caller.Killed {
			return swarmModelSwitchOutcome{Err: "caller is not an active member of this swarm"}
		}
	}
	targetName := strings.TrimSpace(m.TargetName)
	if targetName == "" {
		if caller == nil {
			return swarmModelSwitchOutcome{Err: "member name is required"}
		}
		targetName = caller.Name
	}
	target := a.state.Members[targetName]
	if target == nil {
		return swarmModelSwitchOutcome{Err: fmt.Sprintf("member %q not found in swarm", targetName)}
	}
	if target.Killed {
		return swarmModelSwitchOutcome{Err: fmt.Sprintf("member %q is killed and cannot switch models", targetName)}
	}
	selfSwitch := caller != nil && caller.Name == target.Name
	if !m.FromClient && !selfSwitch && caller.Role != swarmRoleCoordinator && target.AddedBy != caller.Name {
		return swarmModelSwitchOutcome{Err: fmt.Sprintf("worker %q can only switch models for itself or helpers it added (not %q)", caller.Name, target.Name)}
	}
	if !selfSwitch && target.RunState == swarmRunWorking {
		return swarmModelSwitchOutcome{Err: fmt.Sprintf("member %q is currently working; wait until it is waiting before switching its model", target.Name)}
	}

	modelID := strings.TrimSpace(m.Model)
	if modelID == "" && caller != nil && !selfSwitch {
		modelID = caller.Model
	}
	if modelID == "" {
		return swarmModelSwitchOutcome{Err: "model is required"}
	}

	target.Model = modelID
	target.DesiredModel = modelID
	target.AppliedModel = modelID
	if m.ModelDisplayName != "" {
		target.ModelDisplayName = m.ModelDisplayName
	} else {
		target.ModelDisplayName = modelID
	}
	target.LastError = ""
	target.LastErrorKind = ""

	var nextLease int64
	if !selfSwitch {
		target.LeaseEpoch++
		target.LeaseUntil = time.Now().Add(swarmLeaseTTL).UnixMilli()
		target.RunState = swarmRunWorking
		target.WakeMode = swarmWakeWorking
		target.TurnOwnPostSeq = 0
		target.TurnWaitRequested = false
		nextLease = target.LeaseEpoch
	}
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	return swarmModelSwitchOutcome{
		TargetName:       target.Name,
		TargetConvID:     target.ConversationID,
		TargetRole:       target.Role,
		SelfSwitch:       selfSwitch,
		Model:            modelID,
		ModelDisplayName: target.ModelDisplayName,
		LeaseEpoch:       nextLease,
	}
}

func (a *swarmActor) onSteerReq(m swarmSteerReqMsg) swarmSteerOutcome {
	target := a.state.Members[strings.TrimSpace(m.TargetName)]
	if target == nil || target.Killed {
		return swarmSteerOutcome{Err: fmt.Sprintf("member %q not found or killed", m.TargetName)}
	}
	if strings.TrimSpace(m.Message) == "" {
		return swarmSteerOutcome{Err: "message is required"}
	}
	claimedLease := false
	if target.RunState != swarmRunWorking {
		target.LeaseEpoch++
		target.LeaseUntil = time.Now().Add(swarmLeaseTTL).UnixMilli()
		target.RunState = swarmRunWorking
		target.WakeMode = swarmWakeWorking
		target.TurnOwnPostSeq = 0
		target.TurnWaitRequested = false
		claimedLease = true
	}
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	return swarmSteerOutcome{
		TargetName:   target.Name,
		TargetConvID: target.ConversationID,
		LeaseEpoch:   target.LeaseEpoch,
		ClaimedLease: claimedLease,
	}
}

func (a *swarmActor) onMemberTurnStart(m swarmMemberTurnStartMsg) {
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil || mem.Killed {
		return
	}
	if m.LeaseEpoch > 0 && mem.LeaseEpoch > 0 && m.LeaseEpoch < mem.LeaseEpoch {
		return
	}
	if m.LeaseEpoch > mem.LeaseEpoch {
		mem.LeaseEpoch = m.LeaseEpoch
	}
	delete(a.parkingLease, mem.Name)
	delete(a.wakeBackoff, mem.Name)
	delete(a.busyDeferred, mem.Name)
	mem.RunState = swarmRunWorking
	mem.WakeMode = swarmWakeWorking
	mem.LeaseUntil = time.Now().Add(swarmLeaseTTL).UnixMilli()
	mem.TurnOwnPostSeq = 0
	mem.TurnWaitRequested = false
	if mem.Role == swarmRoleCoordinator {
		a.state.ReplyAsk = ""
	}
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
}

// onMemberProgress renews LeaseUntil in RAM when a running member's sessionActor
// reports turn progress (stream/tool/WAL activity). Deliberately performs ZERO
// disk writes and ZERO WS roster broadcasts.
func (a *swarmActor) onMemberProgress(m swarmMemberProgressMsg) {
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil || mem.Killed || mem.RunState != swarmRunWorking || mem.LeaseUntil <= 0 {
		return
	}
	if m.LeaseEpoch > 0 && mem.LeaseEpoch > 0 && m.LeaseEpoch != mem.LeaseEpoch {
		return
	}
	nextUntil := time.Now().Add(swarmLeaseTTL).UnixMilli()
	if nextUntil > mem.LeaseUntil {
		mem.LeaseUntil = nextUntil
	}
}

func (a *swarmActor) onMemberTurnFinish(m swarmMemberTurnFinishMsg) {
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil || mem.Killed {
		return
	}
	if m.LeaseEpoch > 0 && mem.LeaseEpoch > 0 && m.LeaseEpoch != mem.LeaseEpoch {
		// If a busy-deferred wake previously kept this member in working state
		// under a newer tentative LeaseEpoch while this older turn was running,
		// and sessionActor is now idle, transition cleanly back to waiting and
		// flush pending wakes immediately!
		if a.busyDeferred[mem.Name] && (a.sup == nil || !a.sup.IsSessionTurnRunning(mem.ConversationID)) {
			delete(a.busyDeferred, mem.Name)
			delete(a.parkingLease, mem.Name)
			delete(a.wakeBackoff, mem.Name)
			mem.RunState = swarmRunWaiting
			if mem.WakeMode == swarmWakeWorking {
				mem.WakeMode = swarmWakeMentions
			}
			mem.LeaseUntil = 0
			mem.TurnOwnPostSeq = 0
			mem.TurnWaitRequested = false
			a.persistStateLocked()
			a.emitRosterUpdateLocked()
			a.flushPendingWakesLocked()
			return
		}
		// If a deferred wake previously released a newer tentative lease while
		// this older turn was still finishing, clear backoff and flush now that
		// the sessionActor is idle (without overwriting newer state fields).
		if mem.RunState != swarmRunWorking {
			delete(a.parkingLease, mem.Name)
			if _, backedOff := a.wakeBackoff[mem.Name]; backedOff {
				delete(a.wakeBackoff, mem.Name)
				a.flushPendingWakesLocked()
			}
		}
		return
	}
	delete(a.parkingLease, mem.Name)
	delete(a.wakeBackoff, mem.Name)
	delete(a.busyDeferred, mem.Name)
	mem.LeaseUntil = 0
	mem.TurnOwnPostSeq = 0
	mem.TurnWaitRequested = false
	mem.HasPendingApproval = false

	shouldFlush := true
	if m.Err != "" {
		mem.RunState = swarmRunWaiting
		if mem.WakeMode == swarmWakeWorking {
			mem.WakeMode = swarmWakeMentions
		}
		mem.LastError = strings.TrimSpace(m.Err)
		kind := m.ErrKind
		if kind == "" {
			if isSwarmQuotaErrorString(mem.LastError) {
				kind = "quota"
			} else {
				kind = "error"
			}
		}
		mem.LastErrorKind = kind
		// Notify coordinator on worker failure/429 (coalesced per failing worker).
		if mem.Role != swarmRoleCoordinator {
			a.errWakeSeq++
			notice := fmt.Sprintf(
				"Swarm worker @%s (role: %s, session: %s) failed with an error and is now waiting: %s\nInspect its transcript with swarm({action:\"transcript\", name:%q}) or recover with swarm({action:\"model\", ...}) / post_message.",
				mem.Name, mem.Role, mem.ConversationID, mem.LastError, mem.Name,
			)
			a.upsertPendingWakeLocked(swarmWakeOutboxEntry{
				ID:         fmt.Sprintf("err_%s_%d_%d", mem.Name, a.errWakeSeq, time.Now().UnixNano()),
				Member:     swarmRoleCoordinator,
				TriggerSeq: a.headSeqLocked(),
				Kind:       "member_error",
				DedupKey:   mem.Name,
				Text:       notice,
				CreatedAt:  time.Now().UnixMilli(),
			})
		}
	} else if !m.OK {
		// Cancelled turn.
		mem.RunState = swarmRunStopped
		if mem.WakeMode == swarmWakeWorking {
			mem.WakeMode = swarmWakeMentions
		}
		// Drop queued wakes for the cancelled member (and all wakes on a user-stopped
		// coordinator) so a stopped turn cannot resurrect before swarmStopWorkersMsg lands.
		if len(a.state.PendingWakes) > 0 {
			if mem.Role == swarmRoleCoordinator && m.CancelReason == "user" {
				a.state.PendingWakes = nil
			} else {
				kept := a.state.PendingWakes[:0]
				for _, w := range a.state.PendingWakes {
					if w.Member == mem.Name {
						continue
					}
					kept = append(kept, w)
				}
				a.state.PendingWakes = kept
			}
		}
		if m.CancelReason == "user" || m.CancelReason == "swarm_stopped" {
			shouldFlush = false
		}
	} else {
		mem.LastError = ""
		mem.LastErrorKind = ""
		mem.RunState = swarmRunWaiting
		if mem.WakeMode == swarmWakeWorking {
			mem.WakeMode = swarmWakeMentions
		}
		if mem.Role == swarmRoleCoordinator {
			if strings.TrimSpace(m.FinalReply) != "" {
				a.state.ReplyAsk = extractReplyAsk(m.FinalReply)
				a.resolveStallBannerLocked()
			} else {
				a.state.ReplyAsk = ""
			}
			// Advance coordinator wait_since past read cursor so it only wakes on newer posts.
			if mem.LastReadSeq > mem.WaitSince {
				mem.WaitSince = mem.LastReadSeq
			}
			a.dropPendingBoardWakeLocked(mem.Name, mem.WaitSince)
		}
	}

	a.refreshActiveBgLocked()
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
	// Flush any wakes that arrived while this member was working (or right after TryPark!),
	// except when this turn was explicitly stopped by the user or swarm cascade stop.
	if shouldFlush {
		a.flushPendingWakesLocked()
	}
}

func (a *swarmActor) onMemberApproval(m swarmMemberApprovalMsg) {
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil || mem.Killed {
		return
	}
	if mem.HasPendingApproval == m.Pending {
		return
	}
	mem.HasPendingApproval = m.Pending
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
}

func (a *swarmActor) onMemberModelChanged(m swarmMemberModelChangedMsg) {
	model := strings.TrimSpace(m.Model)
	if model == "" {
		return
	}
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil || mem.Killed {
		return
	}
	clearedQuota := mem.LastErrorKind == "quota"
	dn := strings.TrimSpace(m.DisplayName)
	if dn == "" && a.sup != nil {
		dn = a.sup.models.resolveDisplayNameCached(model)
	}
	if dn == "" {
		dn = model
	}
	if mem.Model == model && mem.DesiredModel == model && mem.AppliedModel == model && mem.ModelDisplayName == dn && !clearedQuota {
		return
	}
	mem.Model = model
	mem.DesiredModel = model
	mem.AppliedModel = model
	mem.ModelDisplayName = dn
	if clearedQuota {
		mem.LastError = ""
		mem.LastErrorKind = ""
	}
	a.persistStateLocked()
	a.emitRosterUpdateLocked()
}

func (a *swarmActor) onMidTurnAck(m swarmMidTurnAckMsg) {
	mem := a.state.Members[m.Member]
	if mem == nil || mem.Killed {
		return
	}
	changed := false
	if m.Seq > 0 {
		if a.midTurnAcked == nil {
			a.midTurnAcked = map[string]map[int]bool{}
		}
		if a.midTurnAcked[mem.Name] == nil {
			a.midTurnAcked[mem.Name] = map[int]bool{}
		}
		a.midTurnAcked[mem.Name][m.Seq] = true
		if m.Seq > mem.LastNudgedSeq {
			mem.LastNudgedSeq = m.Seq
			changed = true
		}
		before := len(a.state.PendingWakes)
		a.dropPendingBoardWakeLocked(mem.Name, m.Seq)
		if len(a.state.PendingWakes) != before {
			changed = true
		}
	} else if m.WakeID != "" {
		kept := a.state.PendingWakes[:0]
		for _, w := range a.state.PendingWakes {
			if w.Member == mem.Name && w.ID == m.WakeID {
				continue
			}
			kept = append(kept, w)
		}
		if len(kept) != len(a.state.PendingWakes) {
			a.state.PendingWakes = kept
			changed = true
		}
	}
	if changed {
		a.persistStateLocked()
		a.publishRollup()
	}
}

func (a *swarmActor) onWakeAck(m swarmWakeAckMsg) {
	delete(a.busyDeferred, m.Member)
	delete(a.wakeBackoff, m.Member)
	changed := false
	kept := a.state.PendingWakes[:0]
	for _, w := range a.state.PendingWakes {
		if w.ID == m.WakeID && w.Member == m.Member {
			continue
		}
		kept = append(kept, w)
	}
	if len(kept) != len(a.state.PendingWakes) {
		a.state.PendingWakes = kept
		changed = true
	}
	released := false
	if m.ReleaseLease {
		if mem := a.state.Members[m.Member]; mem != nil && !mem.Killed &&
			(m.LeaseEpoch == 0 || mem.LeaseEpoch == 0 || mem.LeaseEpoch == m.LeaseEpoch) &&
			mem.RunState == swarmRunWorking {
			mem.RunState = swarmRunWaiting
			if mem.WakeMode == swarmWakeWorking {
				mem.WakeMode = swarmWakeMentions
			}
			mem.LeaseUntil = 0
			mem.TurnOwnPostSeq = 0
			mem.TurnWaitRequested = false
			released = true
			changed = true
		}
	}
	if changed {
		a.persistStateLocked()
	}
	if released {
		a.emitRosterUpdateLocked()
		if !m.SkipFlush {
			a.flushPendingWakesLocked()
		}
	} else if changed {
		a.publishRollup()
	}
}

// onWakeDeferred handles a deferred wake delivery when deliverSwarmWake
// receives ack(false), a route error, or a send/ack timeout.
//
// When the member's sessionActor is actively running a turn (busy), it keeps/
// restores RunState=working, refreshes LeaseUntil in RAM, rolls back any
// unaccepted tentative LeaseEpoch bump, avoids state.json/WS spam, and lets
// onMemberTurnFinish flush naturally (with a generous safety backoff >= 5s-15s).
//
// When the sessionActor is NOT running a turn, it releases the tentative lease
// cleanly back to waiting with bounded progressive backoff.
func (a *swarmActor) onWakeDeferred(m swarmWakeDeferredMsg) {
	mem := a.memberByConvIDLocked(m.ConvID)
	if mem == nil && m.Member != "" {
		mem = a.state.Members[m.Member]
	}
	if mem == nil || mem.Killed {
		return
	}
	if m.LeaseEpoch > 0 && mem.LeaseEpoch > 0 && m.LeaseEpoch != mem.LeaseEpoch {
		return
	}

	now := time.Now()
	sessionBusy := !m.ForceRelease && (m.SessionBusy || (a.sup != nil && a.sup.IsSessionTurnRunning(mem.ConversationID)))

	if sessionBusy {
		statusChanged := false
		if m.PrevLeaseEpoch > 0 && m.LeaseEpoch == mem.LeaseEpoch && m.PrevLeaseEpoch == mem.LeaseEpoch-1 {
			mem.LeaseEpoch = m.PrevLeaseEpoch
		}
		if mem.RunState != swarmRunWorking {
			mem.RunState = swarmRunWorking
			statusChanged = true
		}
		if mem.WakeMode != swarmWakeWorking {
			mem.WakeMode = swarmWakeWorking
			statusChanged = true
		}
		mem.LeaseUntil = now.Add(swarmLeaseTTL).UnixMilli()
		if a.busyDeferred == nil {
			a.busyDeferred = map[string]bool{}
		}
		a.busyDeferred[mem.Name] = true

		delay := m.RetryAfter
		if delay < swarmWakeBusyBackoff {
			delay = swarmWakeBusyBackoff
		}
		until := now.Add(delay)
		if a.wakeBackoff == nil {
			a.wakeBackoff = map[string]time.Time{}
		}
		a.wakeBackoff[mem.Name] = until

		hasPending := false
		for _, w := range a.state.PendingWakes {
			if w.Member == mem.Name {
				hasPending = true
				break
			}
		}
		if statusChanged {
			a.persistStateLocked()
			a.emitRosterUpdateLocked()
		}
		if hasPending {
			a.scheduleDeferredFlushLocked(until)
		}
		return
	}

	delete(a.busyDeferred, mem.Name)
	changed := false
	if m.PrevLeaseEpoch > 0 && m.LeaseEpoch == mem.LeaseEpoch && m.PrevLeaseEpoch == mem.LeaseEpoch-1 {
		mem.LeaseEpoch = m.PrevLeaseEpoch
	}
	if mem.RunState == swarmRunWorking {
		mem.RunState = swarmRunWaiting
		if mem.WakeMode == swarmWakeWorking {
			mem.WakeMode = swarmWakeMentions
		}
		changed = true
	}
	if mem.LeaseUntil != 0 {
		mem.LeaseUntil = 0
		changed = true
	}
	mem.TurnOwnPostSeq = 0
	mem.TurnWaitRequested = false

	delay := m.RetryAfter
	if delay < swarmWakeMinBackoff {
		delay = swarmWakeMinBackoff
	}
	maxAttempts := 0
	hasPending := false
	for _, w := range a.state.PendingWakes {
		if w.Member == mem.Name {
			hasPending = true
			if w.Attempts > maxAttempts {
				maxAttempts = w.Attempts
			}
		}
	}
	if maxAttempts > 1 {
		scaled := delay
		for i := 1; i < maxAttempts && i < 6; i++ {
			scaled *= 2
			if scaled >= swarmWakeBusyBackoff {
				scaled = swarmWakeBusyBackoff
				break
			}
		}
		delay = scaled
	} else if delay > swarmWakeMaxBackoff {
		delay = swarmWakeMaxBackoff
	}
	until := now.Add(delay)
	if a.wakeBackoff == nil {
		a.wakeBackoff = map[string]time.Time{}
	}
	a.wakeBackoff[mem.Name] = until

	if changed {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}
	if hasPending && mem.RunState != swarmRunWorking {
		a.scheduleDeferredFlushLocked(until)
	}
}

func (a *swarmActor) shouldPruneMissingScreenshotsLocked() bool {
	if a.rootDir != "" {
		return true
	}
	return a.sup != nil && a.sup.rootDir() != ""
}

func (a *swarmActor) pruneMissingScreenshotsLocked() {
	if !a.shouldPruneMissingScreenshotsLocked() || len(a.screenshots) == 0 {
		return
	}
	if _, dropped := pruneMissingScreenshots(a.screenshots); dropped {
		a.screenshots = rebuildScreenshots(a.board, a.state.Members, true)
	}
}

func (a *swarmActor) screenshotInfoLocked() swarmScreenshotInfo {
	a.pruneMissingScreenshotsLocked()
	st := newDiskStore(a.sup.dataDir)
	seen := map[string]bool{}
	var roots []string
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		roots = append(roots, p)
	}
	for _, m := range a.state.Members {
		if m == nil {
			continue
		}
		if b := st.brainDir(m.ConversationID); b != "" {
			addRoot(b)
		}
		if m.WorkspacePath != "" {
			addRoot(m.WorkspacePath)
		}
		if m.SourceCWD != "" {
			addRoot(m.SourceCWD)
		}
	}
	if b := st.brainDir(a.state.CoordinatorSessionID); b != "" {
		addRoot(b)
	}
	rootDir := a.rootDir
	if rootDir == "" && a.sup != nil {
		rootDir = a.sup.rootDir()
	}
	if scratch := swarmScratchDir(rootDir, a.swarmID); scratch != "" {
		addRoot(scratch)
	}
	shots := append([]SwarmScreenshotRef(nil), a.screenshots...)
	return swarmScreenshotInfo{
		Screenshots:  shots,
		AllowedRoots: roots,
		Coordinator:  a.state.CoordinatorSessionID,
	}
}

// ---- Snapshot & Pagination Builders ----

func (a *swarmActor) buildSnapshotLocked(tail int) SwarmStateSnapshot {
	a.pruneMissingScreenshotsLocked()
	if tail <= 0 {
		tail = swarmDefaultTailLimit
	}
	if tail > swarmMaxBoardPage {
		tail = swarmMaxBoardPage
	}
	head := a.headSeqLocked()
	total := len(a.board)

	startIdx := 0
	if total > tail {
		startIdx = total - tail
	}
	msgs := make([]SwarmBoardMessage, 0, total-startIdx)
	for _, p := range a.board[startIdx:] {
		msgs = append(msgs, cloneSwarmBoardMessage(p))
	}
	tailFrom := 1
	if len(msgs) > 0 {
		tailFrom = msgs[0].Seq
	}

	var pinned []SwarmBoardMessage
	if startIdx > 0 {
		pinned = a.buildPinnedPrefixLocked(startIdx)
	}

	var stallCopy *SwarmStallAlert
	if a.state.StallBanner != nil && !a.state.StallBanner.Resolved {
		cp := *a.state.StallBanner
		stallCopy = &cp
	}
	shots := append([]SwarmScreenshotRef(nil), a.screenshots...)

	return SwarmStateSnapshot{
		SwarmID:              a.state.SwarmID,
		CoordinatorSessionID: a.state.CoordinatorSessionID,
		Title:                a.state.Title,
		Phase:                a.state.Phase,
		HeadSeq:              head,
		TailFromSeq:          tailFrom,
		TotalMessages:        total,
		Members:              a.sortedMembersLocked(),
		Messages:             msgs,
		PinnedMessages:       pinned,
		Channels:             channelListSorted(a.board),
		Plan:                 cloneSwarmPlan(a.plan),
		Screenshots:          shots,
		StallBanner:          stallCopy,
		ReplyAsk:             a.state.ReplyAsk,
		CreatedAt:            a.state.CreatedAt,
		UpdatedAt:            a.state.UpdatedAt,
	}
}

func (a *swarmActor) buildPinnedPrefixLocked(startIdx int) []SwarmBoardMessage {
	prefix := a.board[:startIdx]
	keepIdx := map[int]bool{}

	// 1. First non-control team post.
	for i, p := range prefix {
		if p.Kind != swarmMsgKindControl {
			keepIdx[i] = true
			break
		}
	}
	// 2. Last [stall] post from monitor.
	for i := len(prefix) - 1; i >= 0; i-- {
		p := prefix[i]
		if p.Agent == swarmRoleMonitor && strings.Contains(strings.ToLower(p.Text), "[stall]") {
			keepIdx[i] = true
			break
		}
	}
	// 3. First brief per target & last post per member.
	firstBrief := map[string]bool{}
	lastByAgent := map[string]int{}
	for i, p := range prefix {
		if p.Kind == swarmMsgKindControl {
			continue
		}
		lastByAgent[p.Agent] = i
		if p.Kind == swarmMsgKindBrief {
			if target := briefTargetMemberName(p.Text, a.state.Members); target != "" {
				if !firstBrief[target] {
					firstBrief[target] = true
					keepIdx[i] = true
				}
			}
		}
	}
	for _, idx := range lastByAgent {
		keepIdx[idx] = true
	}
	// 4. Posts referenced by worker screenshots.
	shotSeqs := map[int]bool{}
	for _, s := range a.screenshots {
		shotSeqs[s.Seq] = true
	}
	for i, p := range prefix {
		if shotSeqs[p.Seq] {
			keepIdx[i] = true
		}
	}

	idxs := make([]int, 0, len(keepIdx))
	for idx := range keepIdx {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	out := make([]SwarmBoardMessage, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, cloneSwarmBoardMessage(prefix[idx]))
	}
	return out
}

func (a *swarmActor) onStopWorkersPreserveWorkspaces(reason string) []string {
	var convIDs []string
	changed := false
	for _, m := range a.state.Members {
		if m == nil || m.Killed {
			continue
		}
		if m.Role == swarmRoleCoordinator {
			if reason == "user" {
				if m.RunState == swarmRunWorking {
					m.RunState = swarmRunStopped
				}
				m.LeaseEpoch++
				m.LeaseUntil = 0
				m.TurnOwnPostSeq = 0
				m.TurnWaitRequested = false
				m.HasPendingApproval = false
				if m.WakeMode == swarmWakeWorking {
					m.WakeMode = swarmWakeMentions
				}
				delete(a.busyDeferred, m.Name)
				delete(a.parkingLease, m.Name)
				delete(a.wakeBackoff, m.Name)
				changed = true
			}
			continue
		}
		if m.ConversationID != "" {
			convIDs = append(convIDs, m.ConversationID)
		}
		m.RunState = swarmRunStopped
		m.LeaseEpoch++
		m.LeaseUntil = 0
		m.TurnOwnPostSeq = 0
		m.TurnWaitRequested = false
		m.HasPendingApproval = false
		if m.WakeMode == swarmWakeWorking {
			m.WakeMode = swarmWakeMentions
		}
		delete(a.busyDeferred, m.Name)
		delete(a.parkingLease, m.Name)
		delete(a.wakeBackoff, m.Name)
		changed = true
	}
	if len(a.state.PendingWakes) > 0 {
		if reason == "user" {
			a.state.PendingWakes = nil
			changed = true
		} else {
			kept := a.state.PendingWakes[:0]
			for _, w := range a.state.PendingWakes {
				if w.Member == swarmRoleCoordinator {
					kept = append(kept, w)
				} else {
					changed = true
				}
			}
			a.state.PendingWakes = kept
		}
	}
	if changed {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}
	return convIDs
}

func (a *swarmActor) onStopWorkerHelpersPreserveWorkspaces(workerConvID, reason string) []string {
	root := a.memberByConvIDLocked(workerConvID)
	if root == nil || root.Role == swarmRoleCoordinator {
		return nil
	}
	visited := map[string]bool{root.Name: true}
	queue := []string{root.Name}
	var helpers []*swarmMemberState
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, m := range a.state.Members {
			if m == nil || m.Role == swarmRoleCoordinator || visited[m.Name] {
				continue
			}
			if m.AddedBy == cur {
				visited[m.Name] = true
				queue = append(queue, m.Name)
				if !m.Killed {
					helpers = append(helpers, m)
				}
			}
		}
	}

	changed := false
	if !root.Killed {
		root.RunState = swarmRunStopped
		root.LeaseEpoch++
		root.LeaseUntil = 0
		root.TurnOwnPostSeq = 0
		root.TurnWaitRequested = false
		root.HasPendingApproval = false
		if root.WakeMode == swarmWakeWorking {
			root.WakeMode = swarmWakeMentions
		}
		delete(a.busyDeferred, root.Name)
		delete(a.parkingLease, root.Name)
		delete(a.wakeBackoff, root.Name)
		changed = true
	}

	var helperConvIDs []string
	for _, h := range helpers {
		if h.ConversationID != "" {
			helperConvIDs = append(helperConvIDs, h.ConversationID)
		}
		h.RunState = swarmRunStopped
		h.LeaseEpoch++
		h.LeaseUntil = 0
		h.TurnOwnPostSeq = 0
		h.TurnWaitRequested = false
		h.HasPendingApproval = false
		if h.WakeMode == swarmWakeWorking {
			h.WakeMode = swarmWakeMentions
		}
		delete(a.busyDeferred, h.Name)
		delete(a.parkingLease, h.Name)
		delete(a.wakeBackoff, h.Name)
		changed = true
	}

	if len(a.state.PendingWakes) > 0 {
		kept := a.state.PendingWakes[:0]
		for _, w := range a.state.PendingWakes {
			if visited[w.Member] {
				changed = true
				continue
			}
			kept = append(kept, w)
		}
		a.state.PendingWakes = kept
	}

	if changed {
		a.persistStateLocked()
		a.emitRosterUpdateLocked()
	}
	_ = reason
	return helperConvIDs
}

func (a *swarmActor) onGoalStatus() swarmGoalStatusResult {
	a.refreshActiveBgLocked()
	pendingForMember := map[string]bool{}
	for _, w := range a.state.PendingWakes {
		if w.Member != "" {
			pendingForMember[w.Member] = true
		}
	}
	res := swarmGoalStatusResult{
		HasSwarm: true,
		IsOpen:   a.state.Phase == swarmPhaseOpen,
	}
	var lines []string
	for _, mem := range a.sortedMembersLocked() {
		if mem.Role == swarmRoleCoordinator {
			continue
		}
		if isSwarmObserverRoleOrName(mem.Role, mem.Name) {
			continue
		}
		if mem.Killed {
			lines = append(lines, fmt.Sprintf("- %s: killed", mem.Name))
			continue
		}
		res.TotalWorkers++
		isWorking := mem.RunState == swarmRunWorking || mem.ActiveBgCount > 0 || pendingForMember[mem.Name]
		if isWorking {
			res.WorkingWorkers++
		}
		extra := ""
		if mem.ActiveBgCount > 0 {
			extra = fmt.Sprintf(", active_bg=%d", mem.ActiveBgCount)
		}
		if mem.LastError != "" {
			extra += ", last_error=" + mem.LastError
		}
		lines = append(lines, fmt.Sprintf("- %s: state=%s%s", mem.Name, mem.RunState, extra))
	}
	res.WorkerSummary = strings.Join(lines, "\n")
	return res
}

func (a *swarmActor) onLookupMember(m swarmLookupMemberMsg) swarmLookupMemberOutcome {
	caller := a.memberByConvIDLocked(m.CallerConvID)
	if caller == nil || caller.Killed {
		return swarmLookupMemberOutcome{Err: "caller is not an active member of this swarm"}
	}
	name := strings.TrimSpace(m.Name)
	if name == "" {
		return swarmLookupMemberOutcome{Err: "name is required for action='transcript'"}
	}
	target := a.state.Members[name]
	if target == nil {
		for _, mem := range a.state.Members {
			if mem != nil && strings.EqualFold(mem.Name, name) {
				target = mem
				break
			}
		}
	}
	if target == nil {
		return swarmLookupMemberOutcome{Err: fmt.Sprintf("swarm member %q not found", name)}
	}
	if target.Role == swarmRoleCoordinator && caller.Role != swarmRoleCoordinator {
		return swarmLookupMemberOutcome{Err: "only the coordinator can read the coordinator transcript"}
	}
	return swarmLookupMemberOutcome{
		Name:           target.Name,
		Role:           target.Role,
		ConversationID: target.ConversationID,
		RunState:       target.RunState,
		Killed:         target.Killed,
	}
}

func (a *swarmActor) buildBoardPageLocked(beforeSeq, since, fromSeq, limit int) swarmBoardPageResult {
	if limit <= 0 {
		limit = swarmDefaultTailLimit
	}
	if limit > swarmMaxBoardPage {
		limit = swarmMaxBoardPage
	}
	head := a.headSeqLocked()
	if len(a.board) == 0 {
		return swarmBoardPageResult{Messages: []SwarmBoardMessage{}, HasMore: false, EarliestSeq: 0, HeadSeq: 0}
	}

	var slice []SwarmBoardMessage
	var hasMore bool

	switch {
	case beforeSeq > 0 && fromSeq > 0 && fromSeq < beforeSeq:
		for _, p := range a.board {
			if p.Seq >= fromSeq && p.Seq < beforeSeq {
				slice = append(slice, cloneSwarmBoardMessage(p))
			}
		}
		if len(slice) > limit {
			slice = slice[:limit]
		}
		hasMore = len(slice) > 0 && slice[0].Seq > a.board[0].Seq

	case beforeSeq > 0:
		var older []SwarmBoardMessage
		for _, p := range a.board {
			if p.Seq < beforeSeq {
				older = append(older, p)
			}
		}
		if len(older) > limit {
			older = older[len(older)-limit:]
			hasMore = true
		} else {
			hasMore = false
		}
		slice = make([]SwarmBoardMessage, len(older))
		for i, p := range older {
			slice[i] = cloneSwarmBoardMessage(p)
		}

	case fromSeq > 0:
		for _, p := range a.board {
			if p.Seq >= fromSeq {
				slice = append(slice, cloneSwarmBoardMessage(p))
				if len(slice) >= limit {
					break
				}
			}
		}
		hasMore = len(slice) > 0 && slice[0].Seq > a.board[0].Seq

	case since > 0:
		for _, p := range a.board {
			if p.Seq > since {
				slice = append(slice, cloneSwarmBoardMessage(p))
				if len(slice) >= limit {
					break
				}
			}
		}
		hasMore = len(slice) > 0 && slice[len(slice)-1].Seq < head

	default:
		start := 0
		if len(a.board) > limit {
			start = len(a.board) - limit
			hasMore = true
		}
		slice = make([]SwarmBoardMessage, 0, len(a.board)-start)
		for _, p := range a.board[start:] {
			slice = append(slice, cloneSwarmBoardMessage(p))
		}
	}

	earliest := 0
	if len(slice) > 0 {
		earliest = slice[0].Seq
	}
	if slice == nil {
		slice = []SwarmBoardMessage{}
	}
	return swarmBoardPageResult{
		Messages:    slice,
		HasMore:     hasMore,
		EarliestSeq: earliest,
		HeadSeq:     head,
	}
}

func briefTargetMemberName(text string, roster map[string]*swarmMemberState) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "@") {
		return ""
	}
	runes := []rune(trimmed)
	j := 1
	for j < len(runes) && isSwarmNameRune(runes[j]) {
		j++
	}
	if j == 1 {
		return ""
	}
	tok := string(runes[1:j])
	if _, ok := roster[tok]; ok {
		return tok
	}
	for name := range roster {
		if strings.EqualFold(name, tok) {
			return name
		}
	}
	return ""
}

func isSwarmQuotaErrorString(msg string) bool {
	low := strings.ToLower(msg)
	for _, needle := range []string{
		"resource_exhausted", "quota", "429", "rate_limit", "rate limit",
		"exhausted your capacity", "insufficient_quota", "billing", "budget",
		"too many requests", "overloaded", "http 402", "payment required",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}
