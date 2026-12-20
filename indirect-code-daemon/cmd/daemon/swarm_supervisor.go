package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

const swarmMaxShardCount = 20

type swarmMemberIndexRef struct {
	SwarmID    string
	MemberName string
	Role       string
	AddedBy    string
	Title      string
	Killed     bool
	LeaseEpoch int64
}

type swarmSupIndex struct {
	rollupsByCoord map[string]*SwarmRollup
	activeByCoord  map[string]bool
	byMemberConv   map[string]swarmMemberIndexRef
}

type swarmSupervisor struct {
	dataDir  string
	cfg      *configCell
	sessions *sessionSupervisor
	bg       *bgSupervisor
	plugins  *pluginsActor

	emit   func(any)
	notify func(string)
	hostID func() string

	inbox    chan Envelope
	control  chan any
	stopping chan struct{}
	done     chan struct{}
	bootDone chan struct{}

	actorsMu      sync.RWMutex
	actors        map[string]*swarmActor // swarmID (= coordinatorSessionID) -> actor
	purgingSwarms map[string]bool        // swarmID currently undergoing parent-first purge

	indexMu       sync.Mutex
	rollups       map[string]*SwarmRollup
	activeWorkers map[string]bool
	memberIndex   map[string]swarmMemberIndexRef
	snap          atomic.Pointer[swarmSupIndex]

	models    swarmModelCache
	bgMu      sync.Mutex
	bgStopped bool
	bgWG      sync.WaitGroup
}

func newSwarmSupervisor(dataDir string, cfg *configCell, sessions *sessionSupervisor, bg *bgSupervisor) *swarmSupervisor {
	s := &swarmSupervisor{
		dataDir:       dataDir,
		cfg:           cfg,
		sessions:      sessions,
		bg:            bg,
		inbox:         make(chan Envelope, inboxCap),
		control:       make(chan any, controlCap),
		stopping:      make(chan struct{}),
		done:          make(chan struct{}),
		bootDone:      make(chan struct{}),
		actors:        map[string]*swarmActor{},
		purgingSwarms: map[string]bool{},
		rollups:       map[string]*SwarmRollup{},
		activeWorkers: map[string]bool{},
		memberIndex:   map[string]swarmMemberIndexRef{},
	}
	s.publishIndexLocked()
	return s
}

func (s *swarmSupervisor) rootDir() string {
	return newDiskStore(s.dataDir).rootDir()
}

// SwarmScratchDir ensures and returns the shared per-swarm scratch directory
// (<root>/swarms/<swarmID>/scratch) used by the coordinator and all swarm
// workers for unpacked archives, extracted notes, temp scripts, and screenshots.
// Returns "" for invalid, purging, or purged swarm IDs.
func (s *swarmSupervisor) SwarmScratchDir(swarmID string) string {
	if s == nil {
		return ""
	}
	swarmID = strings.TrimSpace(swarmID)
	if !validSessionID(swarmID) {
		return ""
	}
	if s.isPurgingSwarm(swarmID) || (s.sessions != nil && s.sessions.isDeleted(swarmID)) || sessionPurged(s.dataDir, swarmID) {
		return ""
	}
	return ensureSwarmScratchDir(s.rootDir(), swarmID)
}

func (s *swarmSupervisor) host() string {
	if s.hostID != nil {
		return s.hostID()
	}
	if s.cfg != nil {
		if cfg := s.cfg.load(); cfg != nil {
			return cfg.HostID
		}
	}
	return ""
}

func (s *swarmSupervisor) pingSessions() {
	if s.notify != nil {
		s.notify("sessions")
	}
}

func (s *swarmSupervisor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(s.done)
	s.boot()
	for {
		select {
		case msg := <-s.control:
			if s.handleControl(msg) {
				return
			}
			continue
		default:
		}
		select {
		case msg := <-s.control:
			if s.handleControl(msg) {
				return
			}
		case <-s.inbox:
		}
	}
}

func (s *swarmSupervisor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case swarmPingMsg:
		s.actorsMu.RLock()
		n := len(s.actors)
		s.actorsMu.RUnlock()
		m.Reply <- infraHealth{Alive: true, QueueDepth: len(s.inbox), Jobs: n}
	case shutdownMsg:
		s.shutdownActors()
		return true
	}
	return false
}

func (s *swarmSupervisor) startBG(fn func()) bool {
	if s == nil {
		return false
	}
	s.bgMu.Lock()
	if s.bgStopped {
		s.bgMu.Unlock()
		return false
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
	return true
}

func (s *swarmSupervisor) shutdownActors() {
	s.bgMu.Lock()
	s.bgStopped = true
	if s.stopping != nil {
		select {
		case <-s.stopping:
		default:
			close(s.stopping)
		}
	}
	s.bgMu.Unlock()

	s.actorsMu.Lock()
	actors := make([]*swarmActor, 0, len(s.actors))
	for _, a := range s.actors {
		actors = append(actors, a)
	}
	s.actors = map[string]*swarmActor{}
	s.actorsMu.Unlock()

	for _, a := range actors {
		select {
		case a.control <- shutdownMsg{}:
		case <-a.done:
		case <-time.After(2 * time.Second):
		}
		select {
		case <-a.done:
		case <-time.After(3 * time.Second):
		}
	}
	bgDone := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
	case <-time.After(2 * time.Second):
	}
}

// waitBoot blocks until boot() has finished loading persisted swarms from disk
// (or the supervisor shuts down). Callers starting run() should await waitBoot
// before serving requests so boot never races with ensureSwarmForCoordinator.
func (s *swarmSupervisor) waitBoot() {
	if s == nil || s.bootDone == nil {
		return
	}
	select {
	case <-s.bootDone:
	case <-s.done:
	}
}

// boot scans <root>/swarms/*/state.json, recovers torn board.jsonl tails, marks
// previously "working" members as "stopped" (zero surprise LLM spend on boot),
// preserves all cursors/boards, and marks RestartNoticePending if swarm was open.
func (s *swarmSupervisor) boot() {
	if s.bootDone != nil {
		defer close(s.bootDone)
	}
	swarmsRoot := filepath.Join(s.rootDir(), "swarms")
	entries, err := os.ReadDir(swarmsRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !validSessionID(e.Name()) {
			continue
		}
		swarmID := e.Name()
		if sessionPurged(s.dataDir, swarmID) {
			_ = os.RemoveAll(filepath.Join(swarmsRoot, swarmID))
			continue
		}
		s.actorsMu.RLock()
		_, alreadyLoaded := s.actors[swarmID]
		purging := s.purgingSwarms[swarmID]
		s.actorsMu.RUnlock()
		if alreadyLoaded || purging {
			continue
		}
		stPath := swarmStatePath(s.rootDir(), swarmID)
		st, err := loadSwarmDiskState(stPath)
		if err != nil || st == nil {
			continue
		}
		if st.SwarmID == "" {
			st.SwarmID = swarmID
		}
		if st.CoordinatorSessionID == "" {
			st.CoordinatorSessionID = swarmID
		}
		board, _ := loadSwarmBoard(swarmBoardPath(s.rootDir(), swarmID))
		plan, _ := loadSwarmPlan(swarmPlanPath(s.rootDir(), swarmID))

		hadWorking := false
		hasLiveWorkers := false
		for _, m := range st.Members {
			if m == nil {
				continue
			}
			if !m.Killed && m.Role != swarmRoleCoordinator {
				hasLiveWorkers = true
			}
			if !m.Killed && m.RunState == swarmRunWorking {
				m.RunState = swarmRunStopped
				m.LeaseEpoch++ // fence any pre-restart executor
				m.LeaseUntil = 0
				m.TurnOwnPostSeq = 0
				m.TurnWaitRequested = false
				if m.WakeMode == swarmWakeWorking {
					m.WakeMode = swarmWakeMentions
				}
				hadWorking = true
			}
		}
		// Never auto-fire surprise LLM wakes on boot; coordinator revives on demand.
		st.PendingWakes = nil
		if st.Phase == swarmPhaseOpen && (hadWorking || hasLiveWorkers) {
			st.RestartNoticePending = true
		}

		s.actorsMu.Lock()
		if _, exists := s.actors[swarmID]; exists || s.purgingSwarms[swarmID] {
			s.actorsMu.Unlock()
			continue
		}
		_ = saveSwarmDiskState(stPath, st)
		act := newSwarmActor(s, s.rootDir(), st, board, plan)
		s.actors[swarmID] = act
		s.actorsMu.Unlock()
		act.publishRollup()
		go act.run()
	}
}

// ---- Lock-free Index Reads ----

func (s *swarmSupervisor) updateActorIndex(swarmID, coordSID string, rollup *SwarmRollup, hasActive bool, refs map[string]swarmMemberIndexRef) {
	if s == nil {
		return
	}
	s.indexMu.Lock()
	if rollup == nil {
		delete(s.rollups, coordSID)
		delete(s.activeWorkers, coordSID)
	} else {
		cp := *rollup
		s.rollups[coordSID] = &cp
		s.activeWorkers[coordSID] = hasActive
	}
	for convID, ref := range s.memberIndex {
		if ref.SwarmID == swarmID {
			delete(s.memberIndex, convID)
		}
	}
	for convID, ref := range refs {
		s.memberIndex[convID] = ref
	}
	s.publishIndexLocked()
	s.indexMu.Unlock()
	s.pingSessions()
}

func (s *swarmSupervisor) markActorIndexPurging(swarmID, coordSID string) {
	if s == nil {
		return
	}
	s.indexMu.Lock()
	delete(s.rollups, coordSID)
	delete(s.activeWorkers, coordSID)
	for convID, ref := range s.memberIndex {
		if ref.SwarmID == swarmID {
			ref.Killed = true
			s.memberIndex[convID] = ref
		}
	}
	s.publishIndexLocked()
	s.indexMu.Unlock()
	s.pingSessions()
}

func (s *swarmSupervisor) isPurgingSwarm(swarmID string) bool {
	if s == nil || swarmID == "" {
		return false
	}
	s.actorsMu.RLock()
	purging := s.purgingSwarms[swarmID]
	s.actorsMu.RUnlock()
	return purging
}

func (s *swarmSupervisor) removeActorIndex(swarmID, coordSID string) {
	if s == nil {
		return
	}
	s.indexMu.Lock()
	delete(s.rollups, coordSID)
	delete(s.activeWorkers, coordSID)
	for convID, ref := range s.memberIndex {
		if ref.SwarmID == swarmID {
			delete(s.memberIndex, convID)
		}
	}
	s.publishIndexLocked()
	s.indexMu.Unlock()
	s.pingSessions()
}

func (s *swarmSupervisor) publishIndexLocked() {
	rollups := make(map[string]*SwarmRollup, len(s.rollups))
	for k, v := range s.rollups {
		if v != nil {
			cp := *v
			rollups[k] = &cp
		}
	}
	active := make(map[string]bool, len(s.activeWorkers))
	for k, v := range s.activeWorkers {
		active[k] = v
	}
	members := make(map[string]swarmMemberIndexRef, len(s.memberIndex))
	for k, v := range s.memberIndex {
		members[k] = v
	}
	s.snap.Store(&swarmSupIndex{
		rollupsByCoord: rollups,
		activeByCoord:  active,
		byMemberConv:   members,
	})
}

func (s *swarmSupervisor) RollupForCoordinator(coordSID string) *SwarmRollup {
	if s == nil || coordSID == "" {
		return nil
	}
	idx := s.snap.Load()
	if idx == nil {
		return nil
	}
	r := idx.rollupsByCoord[coordSID]
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

func (s *swarmSupervisor) HasActiveWorkers(coordSID string) bool {
	if s == nil || coordSID == "" {
		return false
	}
	idx := s.snap.Load()
	if idx == nil {
		return false
	}
	return idx.activeByCoord[coordSID]
}

// SwarmGoalStatus returns the coordinator's swarm phase, active worker count
// (excluding coordinator, killed members, and monitor/observer helpers), and a
// concise roster summary for Goal Judge and parking arbitration.
func (s *swarmSupervisor) SwarmGoalStatus(coordSID string) swarmGoalStatusResult {
	if s == nil || coordSID == "" {
		return swarmGoalStatusResult{}
	}
	act := s.getActor(coordSID)
	if act == nil {
		return swarmGoalStatusResult{}
	}
	reply := make(chan swarmGoalStatusResult, 1)
	if err := sendSwarmActor(act, swarmGoalStatusMsg{Reply: reply}); err != nil {
		return swarmGoalStatusResult{}
	}
	select {
	case res := <-reply:
		return res
	case <-act.done:
		return swarmGoalStatusResult{}
	case <-time.After(replyTimeout):
		return swarmGoalStatusResult{}
	}
}

// StopAllWorkersPreserveWorkspaces stops every non-killed Swarm worker's active
// turn and background jobs cleanly WITHOUT marking them killed or deleting any
// share/branch worktrees so completed work and commits are preserved on deadline
// expiration or user Stop.
func (s *swarmSupervisor) StopAllWorkersPreserveWorkspaces(ctx context.Context, swarmID, reason string) int {
	if s == nil || swarmID == "" {
		return 0
	}
	act := s.getActor(swarmID)
	if act == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reply := make(chan []string, 1)
	if err := sendSwarmActor(act, swarmStopWorkersMsg{Reason: reason, Reply: reply}); err != nil {
		return 0
	}
	convIDs, err := awaitSwarmReply(ctx, act, reply)
	if err != nil || len(convIDs) == 0 {
		return 0
	}
	if reason == "" {
		reason = "goal_deadline_expired"
	}
	s.stopConvIDsPreserveWorkspaces(ctx, convIDs, reason)
	return len(convIDs)
}

// StopWorkerHelpersPreserveWorkspaces stops every non-killed transitive helper
// spawned by workerConvID (via the AddedBy chain), clears pending wakes for the
// stopped worker and its helpers, cancels helper turns and background jobs, and
// drops pending background notices without deleting any workspaces.
func (s *swarmSupervisor) StopWorkerHelpersPreserveWorkspaces(ctx context.Context, swarmID, workerConvID, reason string) int {
	if s == nil || workerConvID == "" {
		return 0
	}
	act := s.resolveActorForConv(swarmID, workerConvID)
	if act == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reply := make(chan []string, 1)
	if err := sendSwarmActor(act, swarmStopWorkerHelpersMsg{
		WorkerConvID: workerConvID,
		Reason:       reason,
		Reply:        reply,
	}); err != nil {
		return 0
	}
	helperConvIDs, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return 0
	}
	// Also drop any pending background completion notices for the stopped worker itself.
	if s.bg != nil {
		select {
		case s.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: workerConvID}}:
		case <-s.bg.done:
		case <-time.After(2 * time.Second):
		}
	}
	if len(helperConvIDs) == 0 {
		return 0
	}
	if reason == "" {
		reason = "user"
	}
	s.stopConvIDsPreserveWorkspaces(ctx, helperConvIDs, reason)
	return len(helperConvIDs)
}

func (s *swarmSupervisor) stopConvIDsPreserveWorkspaces(ctx context.Context, convIDs []string, reason string) {
	if s == nil || len(convIDs) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Map "user" -> "swarm_stopped" on fanned-out worker cancels so workers treat
	// the cancellation as a user cancel (no spurious error/cancelled unread bump)
	// without re-entering cascadeUserStopToChildren recursively.
	childCancelReason := reason
	if childCancelReason == "user" {
		childCancelReason = "swarm_stopped"
	}

	// Phase 1: fan out cancelTurnMsg to ALL resident workers in parallel BEFORE
	// waiting on waitIdleOrStopped (do not gate on IsSessionTurnRunning when
	// resident so workers paused in stateAwaitAppr / stateAwaitQ cancel immediately).
	type residentTarget struct {
		convID  string
		control chan any
		done    <-chan struct{}
	}
	var targets []residentTarget
	if s.sessions != nil {
		s.sessions.mu.Lock()
		for _, convID := range convIDs {
			if convID == "" {
				continue
			}
			if ent := s.sessions.resident[convID]; ent != nil && ent.handle != nil {
				select {
				case <-ent.handle.done:
				default:
					targets = append(targets, residentTarget{
						convID:  convID,
						control: ent.handle.control,
						done:    ent.handle.done,
					})
				}
			}
		}
		s.sessions.mu.Unlock()
	}

	var wg sync.WaitGroup
	// Fire all cancelTurnMsg sends immediately, then await idle concurrently.
	for _, tgt := range targets {
		wg.Add(1)
		go func(t residentTarget) {
			defer wg.Done()
			select {
			case t.control <- cancelTurnMsg{Reason: childCancelReason}:
			case <-t.done:
				return
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			s.sessions.waitIdleOrStopped(ctx, t.convID, 3*time.Second)
		}(tgt)
	}

	// Phase 2: drop pending bg notices and cancel active bg jobs for every
	// stopped worker so a finishing bg job can never wake a stopped worker.
	if s.bg != nil {
		for _, convID := range convIDs {
			if convID == "" {
				continue
			}
			wg.Add(1)
			go func(cid string) {
				defer wg.Done()
				select {
				case s.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: cid}}:
				case <-s.bg.done:
					return
				case <-time.After(2 * time.Second):
				}
				jobs := s.queryActiveBgJobs(cid)
				for _, j := range jobs {
					creply := make(chan any, 1)
					select {
					case s.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: j.ID, Reply: creply}}:
						select {
						case <-creply:
						case <-s.bg.done:
							return
						case <-time.After(3 * time.Second):
						}
					case <-s.bg.done:
						return
					case <-time.After(2 * time.Second):
					}
				}
				if len(jobs) > 0 {
					select {
					case s.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: cid}}:
					case <-s.bg.done:
					case <-time.After(2 * time.Second):
					}
				}
			}(convID)
		}
	}
	wg.Wait()
}

// IsLeaseCurrent reports whether epoch has not been superseded by a newer
// LeaseEpoch (or member kill) for convID in swarmID. Lock-free via snap.
func (s *swarmSupervisor) IsLeaseCurrent(swarmID, convID string, epoch int64) bool {
	if s == nil || convID == "" || epoch <= 0 {
		return true
	}
	idx := s.snap.Load()
	if idx == nil {
		return true
	}
	ref, ok := idx.byMemberConv[convID]
	if !ok {
		return false
	}
	if swarmID != "" && ref.SwarmID != swarmID {
		return false
	}
	if ref.Killed {
		return false
	}
	if ref.LeaseEpoch > 0 && epoch < ref.LeaseEpoch {
		return false
	}
	return true
}

func (s *swarmSupervisor) MemberIdentity(convID string) (swarmMemberIndexRef, bool) {
	if s == nil || convID == "" {
		return swarmMemberIndexRef{}, false
	}
	idx := s.snap.Load()
	if idx == nil {
		return swarmMemberIndexRef{}, false
	}
	ref, ok := idx.byMemberConv[convID]
	return ref, ok
}

func (s *swarmSupervisor) getActor(swarmID string) *swarmActor {
	if s == nil || swarmID == "" {
		return nil
	}
	s.actorsMu.RLock()
	a := s.actors[swarmID]
	s.actorsMu.RUnlock()
	return a
}

// resolveSwarmForCaller finds the swarmActor owning callerSessionID (whether
// caller is the coordinator or a worker). If createIfCoordinator is true and
// caller is a main coordinator session without an active swarm yet, creates it.
func (s *swarmSupervisor) resolveSwarmForCaller(callerSessionID string, createIfCoordinator bool) (*swarmActor, error) {
	if s == nil || !validSessionID(callerSessionID) {
		return nil, fmt.Errorf("invalid session id")
	}
	if ref, ok := s.MemberIdentity(callerSessionID); ok {
		if a := s.getActor(ref.SwarmID); a != nil {
			return a, nil
		}
	}
	if a := s.getActor(callerSessionID); a != nil {
		return a, nil
	}
	if !createIfCoordinator {
		return nil, fmt.Errorf("no active swarm for session %s", callerSessionID)
	}
	caller, err := s.loadSessionRecord(callerSessionID)
	if err != nil {
		return nil, err
	}
	if isChildSession(caller) {
		if caller.SwarmID != "" {
			if a := s.getActor(caller.SwarmID); a != nil {
				return a, nil
			}
		}
		return nil, fmt.Errorf("worker session %s is not attached to an active swarm", callerSessionID)
	}
	if canonicalSessionMode(caller.Options.Mode) == "talk" {
		return nil, fmt.Errorf("swarm mode is only available in agentic sessions")
	}
	return s.ensureSwarmForCoordinator(caller)
}

func (s *swarmSupervisor) ensureSwarmForCoordinator(coord *SessionRecord) (*swarmActor, error) {
	if s.sessions != nil && s.sessions.isDeleted(coord.ID) {
		return nil, fmt.Errorf("session %s has been deleted", coord.ID)
	}
	s.actorsMu.Lock()
	if existing := s.actors[coord.ID]; existing != nil {
		s.actorsMu.Unlock()
		return existing, nil
	}
	if s.purgingSwarms[coord.ID] || (s.sessions != nil && s.sessions.isDeleted(coord.ID)) || sessionPurged(s.dataDir, coord.ID) {
		s.actorsMu.Unlock()
		return nil, fmt.Errorf("session %s has been deleted", coord.ID)
	}
	now := time.Now().UnixMilli()
	title := strings.TrimSpace(coord.Title)
	if title == "" || title == "New conversation" {
		title = "Swarm"
	}
	st := &swarmDiskState{
		Version:              1,
		SwarmID:              coord.ID,
		CoordinatorSessionID: coord.ID,
		Title:                title,
		Phase:                swarmPhaseOpen,
		NextSeq:              1,
		Members: map[string]*swarmMemberState{
			swarmRoleCoordinator: {
				SwarmMember: SwarmMember{
					Name:          swarmRoleCoordinator,
					ConversationID: coord.ID,
					Role:          swarmRoleCoordinator,
					RunState:      swarmRunWorking,
					WakeMode:      swarmWakeWorking,
					Model:         coord.Model,
					WorkspaceMode: WorkspaceModeInherit,
					WorkspacePath: coord.CWD,
					CreatedAt:     now,
				},
				SourceCWD:    coord.CWD,
				DesiredModel: coord.Model,
				AppliedModel: coord.Model,
				LeaseEpoch:   1,
			},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := saveSwarmDiskState(swarmStatePath(s.rootDir(), coord.ID), st); err != nil {
		s.actorsMu.Unlock()
		return nil, fmt.Errorf("initialize swarm state: %w", err)
	}
	act := newSwarmActor(s, s.rootDir(), st, nil, nil)
	s.actors[coord.ID] = act
	s.actorsMu.Unlock()
	act.publishRollup()
	go act.run()
	return act, nil
}

func (s *swarmSupervisor) loadSessionRecord(sid string) (*SessionRecord, error) {
	if !validSessionID(sid) {
		return nil, fmt.Errorf("invalid session id")
	}
	if s.sessions != nil {
		res := s.sessions.route(sid, true)
		if res.Error == "" {
			rr := make(chan any, 1)
			select {
			case res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}:
			case <-time.After(replyTimeout):
				return nil, fmt.Errorf("session %s busy", sid)
			}
			select {
			case r := <-rr:
				if rd, ok := r.(readResult); ok && rd.Error == "" {
					if rec, ok := rd.Payload.(*SessionRecord); ok && rec != nil {
						return rec, nil
					}
				}
			case <-time.After(replyTimeout):
				return nil, fmt.Errorf("session %s busy", sid)
			}
		}
	}
	st := newDiskStore(s.dataDir)
	meta, err := st.readMeta(sid)
	if err != nil {
		return nil, fmt.Errorf("session not found: %w", err)
	}
	return recordFromMeta(meta), nil
}

func (s *swarmSupervisor) queryActiveBgJobs(sessionID string) []bgActiveJobInfo {
	if s == nil || s.bg == nil || sessionID == "" {
		return nil
	}
	return s.bg.ActiveJobsForSession(sessionID)
}

// ---- tools.SwarmHost Implementation ----

func (s *swarmSupervisor) SwarmAction(ctx context.Context, callerSessionID string, leaseEpoch int64, req tools.SwarmToolRequest) (tools.SwarmToolOutput, error) {
	switch req.Action {
	case "models":
		return s.handleModelsAction(ctx, callerSessionID, req.All)
	case "title":
		act, err := s.resolveSwarmForCaller(callerSessionID, true)
		if err != nil {
			return tools.SwarmToolOutput{}, err
		}
		reply := make(chan swarmCmdResult, 1)
		if err := sendSwarmActor(act, swarmSetTitleMsg{CallerConvID: callerSessionID, Title: req.Title, Reply: reply}); err != nil {
			return tools.SwarmToolOutput{}, err
		}
		res, err := awaitSwarmReply(ctx, act, reply)
		if err != nil {
			return tools.SwarmToolOutput{}, err
		}
		if res.Err != "" {
			return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
		}
		return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil

	case "status":
		act, err := s.resolveSwarmForCaller(callerSessionID, false)
		if err != nil {
			// Before any worker/title exists, return clean empty status.
			caller, cerr := s.loadSessionRecord(callerSessionID)
			if cerr != nil {
				return tools.SwarmToolOutput{}, err
			}
			empty := map[string]any{
				"title":         caller.Title,
				"phase":         swarmPhaseOpen,
				"head":          0,
				"tail_from_seq": 1,
				"open_board":    "[Open Swarm Board](swarm:board)",
				"members": []map[string]any{{
					"name":          swarmRoleCoordinator,
					"role":          swarmRoleCoordinator,
					"model":         caller.Model,
					"state":         swarmRunWorking,
					"killed":        false,
					"last_read_seq": 0,
				}},
			}
			raw, _ := json.Marshal(empty)
			return tools.SwarmToolOutput{Text: string(raw), Details: empty}, nil
		}
		reply := make(chan swarmCmdResult, 1)
		if err := sendSwarmActor(act, swarmStatusMsg{CallerConvID: callerSessionID, Reply: reply}); err != nil {
			return tools.SwarmToolOutput{}, err
		}
		res, err := awaitSwarmReply(ctx, act, reply)
		if err != nil {
			return tools.SwarmToolOutput{}, err
		}
		if res.Err != "" {
			return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
		}
		return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil

	case "add":
		return s.handleAddAction(ctx, callerSessionID, req)

	case "kill":
		return s.handleKillAction(ctx, callerSessionID, false, req.Name)

	case "model":
		return s.handleModelSwitchAction(ctx, callerSessionID, false, req.Name, req.Model)

	case "channel":
		act, err := s.resolveSwarmForCaller(callerSessionID, true)
		if err != nil {
			return tools.SwarmToolOutput{}, err
		}
		reply := make(chan swarmCmdResult, 1)
		if err := sendSwarmActor(act, swarmChannelOpMsg{
			CallerConvID: callerSessionID,
			Op:           req.Op,
			Channel:      req.Channel,
			Topic:        req.Topic,
			MemberName:   req.Name,
			Reply:        reply,
		}); err != nil {
			return tools.SwarmToolOutput{}, err
		}
		res, err := awaitSwarmReply(ctx, act, reply)
		if err != nil {
			return tools.SwarmToolOutput{}, err
		}
		if res.Err != "" {
			return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
		}
		return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil

	case "transcript":
		return s.handleTranscriptAction(ctx, callerSessionID, req.Name, req.Offset, req.Limit)

	default:
		return tools.SwarmToolOutput{}, fmt.Errorf("unknown swarm action %q", req.Action)
	}
}

func (s *swarmSupervisor) handleTranscriptAction(ctx context.Context, callerSessionID, name string, offset, limit int) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, false)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	reply := make(chan swarmLookupMemberOutcome, 1)
	if err := sendSwarmActor(act, swarmLookupMemberMsg{
		CallerConvID: callerSessionID,
		Name:         name,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}
	msgs, _, err := loadFullSessionMessages(s.dataDir, s.sessions, res.ConversationID)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	status := res.RunState
	if res.Killed {
		status = swarmRunKilled
	}
	text := formatSessionTranscript(res.Name, res.ConversationID, status, msgs, offset, limit)
	return tools.SwarmToolOutput{
		Text: strings.TrimSpace(text),
		Details: map[string]any{
			"action":          "transcript",
			"name":            res.Name,
			"conversation_id": res.ConversationID,
			"status":          status,
			"total_messages":  len(msgs),
		},
	}, nil
}

func (s *swarmSupervisor) handleModelsAction(ctx context.Context, callerSessionID string, all bool) (tools.SwarmToolOutput, error) {
	cfg := s.cfg.load()
	entries, err := s.models.getModels(ctx, cfg)
	if err != nil && len(entries) == 0 {
		// Fall back to caller's current model so models action stays usable offline/in tests.
		if rec, rerr := s.loadSessionRecord(callerSessionID); rerr == nil && rec.Model != "" {
			entries = []swarmModelEntry{{ID: rec.Model, DisplayName: rec.Model}}
		}
	}
	quota := s.models.getQuota(ctx, cfg)
	ids := make([]string, 0, len(entries))
	displayNames := make(map[string]string, len(entries))
	quotas := make(map[string]map[string]any, len(entries))
	limit := len(entries)
	if !all && limit > 12 {
		limit = 12
	}
	for _, e := range entries[:limit] {
		ids = append(ids, e.ID)
		displayNames[e.ID] = e.DisplayName
		if quota.Available {
			mq := quotaForModel(quota, e.ID)
			qEntry := map[string]any{}
			if mq.RemainingPercent != nil {
				qEntry["quota_remaining"] = fmt.Sprintf("%d%%", int(*mq.RemainingPercent+0.5))
			} else if mq.Exhausted {
				qEntry["quota_remaining"] = "0%"
			}
			if mq.ResetsAt != "" {
				qEntry["quota_resets"] = mq.ResetsAt
			}
			if mq.Note != "" {
				qEntry["quota_note"] = mq.Note
			}
			if len(qEntry) > 0 {
				quotas[e.ID] = qEntry
			}
		}
	}
	payload := map[string]any{
		"models":        ids,
		"display_names": displayNames,
		"quotas":        quotas,
	}
	raw, _ := json.Marshal(payload)
	return tools.SwarmToolOutput{Text: string(raw), Details: payload}, nil
}

func (s *swarmSupervisor) handleAddAction(ctx context.Context, callerSessionID string, req tools.SwarmToolRequest) (tools.SwarmToolOutput, error) {
	baseName := strings.TrimSpace(req.Name)
	brief := strings.TrimSpace(req.Brief)
	if baseName == "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("name is required for swarm add")
	}
	if brief == "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("brief is required for swarm add")
	}
	if req.N > 0 && len(req.Tasks) > 0 {
		return tools.SwarmToolOutput{}, fmt.Errorf("cannot specify both n and tasks in swarm add")
	}

	// Build concrete member names and per-worker briefs.
	var names []string
	var briefs []string
	switch {
	case len(req.Tasks) > 0:
		if len(req.Tasks) > swarmMaxShardCount {
			return tools.SwarmToolOutput{}, fmt.Errorf("tasks count %d exceeds maximum shard count %d", len(req.Tasks), swarmMaxShardCount)
		}
		for i, task := range req.Tasks {
			names = append(names, fmt.Sprintf("%s-%d", baseName, i+1))
			briefs = append(briefs, fmt.Sprintf("%s\n\nAssigned slice: %s", brief, strings.TrimSpace(task)))
		}
	case req.N > 0:
		if req.N > swarmMaxShardCount {
			return tools.SwarmToolOutput{}, fmt.Errorf("n=%d exceeds maximum shard count %d", req.N, swarmMaxShardCount)
		}
		for i := 1; i <= req.N; i++ {
			names = append(names, fmt.Sprintf("%s-%d", baseName, i))
			briefs = append(briefs, brief)
		}
	default:
		names = []string{baseName}
		briefs = []string{brief}
	}

	// Validate EVERY generated name upfront (including <= 24 chars with -<k> suffix!).
	for _, n := range names {
		if err := validateSwarmMemberName(n); err != nil {
			return tools.SwarmToolOutput{}, err
		}
	}
	wsMode, err := normalizeWorkspaceMode(req.Workspace)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}

	caller, err := s.loadSessionRecord(callerSessionID)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	targetModel := strings.TrimSpace(req.Model)
	if targetModel == "" {
		targetModel = caller.Model
	}
	// Check quota upfront before creating anything!
	if err := s.models.checkModelQuota(ctx, s.cfg.load(), targetModel); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	displayName := s.models.resolveDisplayName(ctx, s.cfg.load(), targetModel)
	if displayName == "" {
		displayName = targetModel
	}

	act, err := s.resolveSwarmForCaller(callerSessionID, true)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}

	// 1. Atomically validate permissions, uniqueness, channels, and reserve names.
	resReply := make(chan swarmReserveAddResult, 1)
	if err := sendSwarmActor(act, swarmReserveAddMsg{
		CallerConvID: callerSessionID,
		Names:        names,
		Channels:     req.Channels,
		ForkSource:   req.Fork,
		Reply:        resReply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, resReply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}

	// 2. Provision workspaces and create/fork worker sessions OUTSIDE swarmActor.
	type createdWorker struct {
		entry      swarmCommitAddEntry
		prov       ProvisionedWorkspace
		dirtyWarn  string
		forkSource string
	}
	created := make([]createdWorker, 0, len(names))
	rollback := func() {
		_ = sendSwarmActorBounded(act, swarmReleaseAddMsg{Names: names}, 5*time.Second)
		for _, cw := range created {
			if s.sessions != nil {
				_ = s.sessions.purge(cw.entry.ConversationID)
			}
			if cw.prov.Isolated {
				_ = teardownIsolatedWorkspace(context.Background(), cw.prov.Mode, cw.prov.SourceCWD, cw.prov.WorkspacePath)
			}
		}
	}

	callerAccess := effectiveSessionAccess(caller.Options.Access, caller.Jailed)
	callerJailed := effectiveSessionJailed(callerAccess, caller.Jailed)
	store := skillRegistry().allWithWorkspace(s.plugins, caller.CWD)
	callerEff, _ := skills.ResolveWithOptions(store, caller.Skills, caller.Options.Mode, skills.ResolveOptions{
		AllowInternalNever: isChildSession(caller),
	})
	callerReadOnly := caller.ForceReadOnly ||
		(callerEff.ToolDecision("write") == skills.PolicyDeny && callerEff.ToolDecision("edit") == skills.PolicyDeny) ||
		isReadOnlySubagent(caller)
	sourceCWD := caller.CWD
	if caller.SourceCWD != "" && wsMode != WorkspaceModeInherit {
		sourceCWD = caller.SourceCWD
	}

	for i, wName := range names {
		prov, perr := provisionIsolatedWorkspace(ctx, wsMode, sourceCWD, res.CoordinatorID, wName)
		if perr != nil {
			rollback()
			return tools.SwarmToolOutput{}, perr
		}

		role := swarmRoleWorker
		skillName := "swarm_worker"
		if isSwarmObserverRoleOrName("", wName) {
			role = swarmRoleMonitor
			skillName = "swarm_monitor"
		}
		workerSkills := map[string]skills.SessionSkill{
			skillName: {Priority: 1, Active: true},
		}
		workerID := "sess_sw_" + randomID8() + randomID8()
		now := time.Now().UnixMilli()
		workerRec := &SessionRecord{
			ID:              workerID,
			CWD:             prov.WorkspacePath,
			Title:           fmt.Sprintf("Swarm Worker (%s)", wName),
			TitleSource:     "manual",
			Model:           targetModel,
			Status:          "idle",
			Jailed:          callerJailed,
			CreatedAt:       now,
			UpdatedAt:       now,
			Options: SessionOptions{
				Mode:   "agentic",
				Effort: caller.Options.Effort,
				Access: callerAccess,
			},
			Skills:          workerSkills,
			SessionGrants:   append([]tools.PermissionRule(nil), caller.SessionGrants...),
			SessionKind:     SessionKindSwarmWorker,
			ParentSessionID: res.CoordinatorID,
			RootSessionID:   res.CoordinatorID,
			SwarmID:         act.swarmID,
			AgentName:       wName,
			AgentRole:       role,
			AgentProfile:    skillName,
			WorkspaceMode:   prov.Mode,
			SourceCWD:       prov.SourceCWD,
			BaseRevision:    prov.BaseRevision,
			AddedBy:         res.CallerName,
			Depth:           1,
			ForceReadOnly:   callerReadOnly,
		}

		if res.ForkSourceConvID != "" {
			if ferr := s.cloneSessionForSwarmFork(res.ForkSourceConvID, workerRec); ferr != nil {
				if prov.Isolated {
					_ = teardownIsolatedWorkspace(context.Background(), prov.Mode, prov.SourceCWD, prov.WorkspacePath)
				}
				rollback()
				return tools.SwarmToolOutput{}, fmt.Errorf("fork %q for worker %q: %w", res.ForkSourceName, wName, ferr)
			}
		} else {
			if werr := newDiskStore(s.dataDir).writeMetaV2(workerID, recordMeta(workerRec)); werr != nil {
				if prov.Isolated {
					_ = teardownIsolatedWorkspace(context.Background(), prov.Mode, prov.SourceCWD, prov.WorkspacePath)
				}
				rollback()
				return tools.SwarmToolOutput{}, fmt.Errorf("create worker session %q: %w", wName, werr)
			}
		}

		addedBy := ""
		if res.CallerRole != swarmRoleCoordinator {
			addedBy = res.CallerName
		}
		created = append(created, createdWorker{
			entry: swarmCommitAddEntry{
				Name:             wName,
				ConversationID:   workerID,
				Role:             role,
				AddedBy:          addedBy,
				Model:            targetModel,
				ModelDisplayName: displayName,
				WorkspaceMode:    prov.Mode,
				WorkspacePath:    prov.WorkspacePath,
				SourceCWD:        prov.SourceCWD,
				BaseRevision:     prov.BaseRevision,
				Brief:            briefs[i],
				ForkSource:       res.ForkSourceName,
			},
			prov:       prov,
			dirtyWarn:  prov.DirtyWarning,
			forkSource: res.ForkSourceName,
		})
	}

	// 3. Commit all newly provisioned workers into swarmActor (publishes briefs & persists state.json).
	entries := make([]swarmCommitAddEntry, len(created))
	for i, cw := range created {
		entries[i] = cw.entry
	}
	commitReply := make(chan swarmCommitAddResult, 1)
	if err := sendSwarmActor(act, swarmCommitAddMsg{
		CallerName:     res.CallerName,
		Entries:        entries,
		TargetChannels: res.TargetChannels,
		Reply:          commitReply,
	}); err != nil {
		rollback()
		return tools.SwarmToolOutput{}, err
	}
	commitRes, err := awaitSwarmReply(ctx, act, commitReply)
	if err != nil {
		rollback()
		return tools.SwarmToolOutput{}, err
	}
	if commitRes.Err != "" {
		rollback()
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", commitRes.Err)
	}

	// 4. Re-check coordinator's live access after commit so a mode switch while
	// provisioning workspaces is propagated immediately to the newly spawned workers.
	// Allocate Seq STRICTLY BEFORE reading coordinator so any concurrent live
	// transition after our read gets a strictly higher Seq and always wins.
	spawnSyncSeq := nextParentAccessSeq()
	latestAccess, latestJailed, needAccessSync := callerAccess, callerJailed, false
	if latestCoord, lerr := s.loadSessionRecord(res.CoordinatorID); lerr == nil && latestCoord != nil {
		latestAccess = effectiveSessionAccess(latestCoord.Options.Access, latestCoord.Jailed)
		latestJailed = latestAccess != "full"
		needAccessSync = latestAccess != callerAccess || latestJailed != callerJailed
	}

	// 5. Start each worker's initial turn with its brief (+ fork disambiguation if forked + low quota warning).
	qWarn := s.models.lowQuotaWarning(ctx, s.cfg.load(), targetModel)
	for _, cw := range created {
		bSeq := commitRes.BriefSeqs[cw.entry.Name]
		lease := commitRes.LeaseByMem[cw.entry.Name]
		startupText := formatSwarmStartupPrompt(cw.entry.Name, bSeq, cw.entry.Brief, cw.forkSource, qWarn)
		swarmID, convID, name, model, text, wakeID := act.swarmID, cw.entry.ConversationID, cw.entry.Name, targetModel, startupText, fmt.Sprintf("init_%s_%d", cw.entry.Name, bSeq)
		s.startBG(func() {
			if needAccessSync && s.sessions != nil {
				if r := s.sessions.route(convID, false); r.Error == "" {
					select {
					case r.Inbox <- Envelope{
						SessionID: convID,
						Payload: parentAccessSyncMsg{
							Access:   latestAccess,
							Jailed:   latestJailed,
							SourceID: res.CoordinatorID,
							Seq:      spawnSyncSeq,
						},
					}:
					case <-s.stopping:
						return
					case <-s.done:
						return
					case <-time.After(replyTimeout):
					}
				}
			}
			s.startWorkerTurn(swarmID, convID, name, lease, model, text, wakeID)
		})
	}

	// Build response matching Antigravity's contract.
	note := "Worker started with its brief posted to the board."
	if res.CallerRole != swarmRoleCoordinator {
		note = fmt.Sprintf("Helper added with added_by=%q. Have it report back to @%s (not @coordinator), integrate its results, and kill it before you finish.", res.CallerName, res.CallerName)
	} else if res.FirstWorker {
		note = "After spawning the initial workers and calling swarm_plan, immediately call finish_entire_request with a concise kickoff summary and [Open Swarm Board](swarm:board) on its own line. Answering the user via finish_entire_request parks you at zero tokens while workers execute (it does NOT end the swarm); do not also call swarm_wait or keep working."
	}

	if len(created) == 1 {
		cw := created[0]
		bSeq := commitRes.BriefSeqs[cw.entry.Name]
		resp := map[string]any{
			"status":             "added",
			"name":               cw.entry.Name,
			"model":              cw.entry.Model,
			"model_display_name": cw.entry.ModelDisplayName,
			"conversation_id":    cw.entry.ConversationID,
			"brief_seq":          bSeq,
			"workspace_mode":     cw.entry.WorkspaceMode,
			"note":               note,
		}
		if res.CallerRole == swarmRoleCoordinator {
			resp["open_board"] = "[Open Swarm Board](swarm:board)"
		}
		if cw.entry.WorkspaceMode != WorkspaceModeInherit {
			resp["workspace"] = cw.entry.WorkspacePath
			resp["base_revision"] = cw.entry.BaseRevision
		}
		if cw.dirtyWarn != "" {
			resp["warning"] = cw.dirtyWarn
		}
		raw, _ := json.Marshal(resp)
		return tools.SwarmToolOutput{Text: string(raw), Details: resp}, nil
	}

	addedList := make([]map[string]any, 0, len(created))
	for _, cw := range created {
		item := map[string]any{
			"name":            cw.entry.Name,
			"conversation_id": cw.entry.ConversationID,
			"brief_seq":       commitRes.BriefSeqs[cw.entry.Name],
			"workspace_mode":  cw.entry.WorkspaceMode,
		}
		if cw.entry.WorkspaceMode != WorkspaceModeInherit {
			item["workspace"] = cw.entry.WorkspacePath
			item["base_revision"] = cw.entry.BaseRevision
		}
		addedList = append(addedList, item)
	}
	resp := map[string]any{
		"status":             "added",
		"members":            addedList,
		"model":              targetModel,
		"model_display_name": displayName,
		"note":               note,
	}
	if res.CallerRole == swarmRoleCoordinator {
		resp["open_board"] = "[Open Swarm Board](swarm:board)"
	}
	raw, _ := json.Marshal(resp)
	return tools.SwarmToolOutput{Text: string(raw), Details: resp}, nil
}

func formatSwarmStartupPrompt(memberName string, briefSeq int, brief, forkSource, lowQuotaWarn string) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("[swarm] new board message #%d", briefSeq))
	parts = append(parts, fmt.Sprintf("You have just started. Your assignment (recorded on the board as #%d for @%s):\n\n@%s %s", briefSeq, memberName, memberName, strings.TrimSpace(brief)))
	if forkSource != "" {
		parts = append(parts, fmt.Sprintf(
			"You are @%s. Everything before this turn is @%s's memory, copied when you were started, and @%s is still working with its own copy — so the plans in it are not assignments to you, and anything it was part-way through it is still doing. Follow your assignment in this turn, coordinate on the board, and do not repeat @%s's work.",
			memberName, forkSource, forkSource, forkSource,
		))
	}
	if lowQuotaWarn != "" {
		parts = append(parts, lowQuotaWarn)
	}
	return "<system-reminder>\n" + strings.Join(parts, "\n\n") + "\n</system-reminder>"
}

// cloneSessionForSwarmFork cleanly clones sourceConvID's transcript, attachments,
// and compaction state into workerRec:
//   - Copies disk turns via v2.CloneSessionUpTo + live in-memory turns via AppendTurns
//   - Closes ANY trailing unmatched tool_use with a synthetic tool_result
//     ("Forked worker spawned here") so Anthropic/OpenAI wire format stays 100% valid!
//   - Copies attachments without touching <root>/swarms/ and NEVER rewrites UUIDs!
//   - Resets worker skills, CWD, todos, bgTasks, queue, and turn state.
func (s *swarmSupervisor) cloneSessionForSwarmFork(sourceConvID string, workerRec *SessionRecord) error {
	st := newDiskStore(s.dataDir)
	sourceRec, err := s.loadSessionRecord(sourceConvID)
	if err != nil {
		return fmt.Errorf("load fork source %s: %w", sourceConvID, err)
	}

	entries, err := st.v2.ReadTurnIndex(sourceConvID)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read fork source turn index: %w", err)
	}
	diskMsgs := 0
	if len(entries) > 0 {
		diskMsgs = entries[len(entries)-1].LastMsgIdx + 1
	}

	// Determine total messages across disk + live in-memory hot window.
	liveEndGlobal := sourceRec.globalMsgCount()
	totalMsgs := max(diskMsgs, liveEndGlobal)
	maxTurn := max(sourceRec.TurnSeq, sourceRec.TotalTurns)
	if len(entries) > 0 && entries[len(entries)-1].TurnSeq > maxTurn {
		maxTurn = entries[len(entries)-1].TurnSeq
	}

	// Copy source attachments (never copying <root>/swarms/ and never rewriting UUIDs).
	if len(sourceRec.Attachments) > 0 {
		attDir := filepath.Join(st.sessionsDir(), workerRec.ID, "attachments")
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
					continue // best-effort if old scratch attachment was removed
				}
				*pair.dst = target
			}
			workerRec.Attachments = append(workerRec.Attachments, att)
		}
	}

	// Clone committed disk turns.
	if diskMsgs > 0 {
		if err := st.v2.CloneSessionUpTo(sourceConvID, workerRec.ID, diskMsgs); err != nil {
			return fmt.Errorf("clone session turns: %w", err)
		}
	}

	// Collect any live in-memory messages beyond diskMsgs (e.g., mid-turn fork!).
	var liveTail []provider.Message
	if liveEndGlobal > diskMsgs {
		liveStart := max(0, diskMsgs-sourceRec.HotBaseMsgIdx)
		if liveStart < len(sourceRec.Messages) {
			liveTail = cloneMessages(sourceRec.Messages[liveStart:])
		}
	}

	// Inspect the trailing transcript for unmatched tool_use blocks!
	// When forking mid-turn (e.g., coordinator calling swarm{action:"add", fork:"coordinator"}),
	// the trailing assistant message contains an in-flight tool_use with no tool_result yet.
	var tailCheck []provider.Message
	if len(liveTail) > 0 {
		tailCheck = liveTail
	} else if len(sourceRec.Messages) > 0 {
		tailCheck = sourceRec.Messages
	} else if len(entries) > 0 {
		lastSeq := entries[len(entries)-1].TurnSeq
		if msgs, _, rerr := st.v2.ReadTurnRange(sourceConvID, lastSeq, lastSeq); rerr == nil {
			tailCheck = msgs
		}
	}
	syntheticToolMsg, needSynthetic := buildSyntheticCloseToolResult(tailCheck, max(1, maxTurn))
	if needSynthetic {
		liveTail = append(liveTail, syntheticToolMsg)
		totalMsgs++
	}

	if len(liveTail) > 0 {
		// Group liveTail into TurnWrites and append to the forked v2 store.
		tws := buildTurnWritesFromRecord(&SessionRecord{
			Messages: liveTail,
		}, 0)
		// Ensure turn numbers stay strictly increasing above cloned disk turns.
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
		if _, err := st.v2.AppendTurns(workerRec.ID, tws); err != nil {
			return fmt.Errorf("append forked live turns: %w", err)
		}
	}

	workerRec.TurnSeq = maxTurn
	workerRec.TotalTurns = maxTurn
	workerRec.TotalMsgs = totalMsgs
	workerRec.Compaction = core.TruncateCompaction(sourceRec.Compaction, totalMsgs)
	workerRec.Todos = nil
	workerRec.BgTasks = nil
	workerRec.Queue = nil
	workerRec.Turn = nil
	workerRec.Status = "idle"

	return st.writeMetaV2(workerRec.ID, recordMeta(workerRec))
}

// buildSyntheticCloseToolResult inspects the tail of msgs for an assistant
// message whose ToolCallBlocks lack matching ToolResultBlocks, and constructs
// a synthetic RoleTool message closing every unmatched tool_use with
// "Forked worker spawned here" so Anthropic/OpenAI wire format stays 100% valid.
func buildSyntheticCloseToolResult(msgs []provider.Message, turnIdx int) (provider.Message, bool) {
	if len(msgs) == 0 {
		return provider.Message{}, false
	}
	// Walk backwards to find the latest assistant message (skipping trailing tool messages).
	asstIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == provider.RoleAssistant {
			asstIdx = i
			break
		}
		if msgs[i].Role == provider.RoleUser {
			return provider.Message{}, false
		}
	}
	if asstIdx < 0 {
		return provider.Message{}, false
	}
	var callIDs []string
	for _, blk := range msgs[asstIdx].Content {
		if tc, ok := blk.(provider.ToolCallBlock); ok && !tc.Server && tc.ID != "" {
			callIDs = append(callIDs, tc.ID)
		}
	}
	if len(callIDs) == 0 {
		return provider.Message{}, false
	}
	answered := map[string]bool{}
	for i := asstIdx + 1; i < len(msgs); i++ {
		if msgs[i].Role != provider.RoleTool {
			continue
		}
		for _, blk := range msgs[i].Content {
			if tr, ok := blk.(provider.ToolResultBlock); ok && tr.CallID != "" {
				answered[tr.CallID] = true
			}
		}
	}
	var missing []provider.Content
	for _, id := range callIDs {
		if answered[id] {
			continue
		}
		missing = append(missing, provider.ToolResultBlock{
			CallID:  id,
			Content: []provider.Content{provider.TextBlock{Text: "Forked worker spawned here"}},
			IsError: false,
		})
	}
	if len(missing) == 0 {
		return provider.Message{}, false
	}
	tIdx := msgs[asstIdx].TurnIndex
	if tIdx <= 0 {
		tIdx = turnIdx
	}
	return provider.Message{
		ID:        provider.NewMessageID(),
		Role:      provider.RoleTool,
		Content:   missing,
		Time:      time.Now(),
		TurnIndex: tIdx,
	}, true
}

func (s *swarmSupervisor) handleKillAction(ctx context.Context, callerSessionID string, fromClient bool, name string) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, false)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	reply := make(chan swarmKillOutcome, 1)
	if err := sendSwarmActor(act, swarmKillReqMsg{
		CallerConvID: callerSessionID,
		FromClient:   fromClient,
		Name:         name,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}

	// Stop worker actors, reap bg jobs, and teardown isolated workspaces OUTSIDE swarmActor.
	killedNames := make([]string, 0, len(res.Targets))
	for _, tgt := range res.Targets {
		killedNames = append(killedNames, tgt.Name)
		s.stopAndTeardownWorker(ctx, tgt, "swarm_killed")
	}
	payload := map[string]any{"status": "killed", "name": name}
	if len(killedNames) > 1 {
		payload["killed"] = killedNames
	}
	raw, _ := json.Marshal(payload)
	return tools.SwarmToolOutput{Text: string(raw), Details: payload}, nil
}

func (s *swarmSupervisor) stopAndTeardownWorker(ctx context.Context, tgt swarmKillTarget, reason string) {
	s.stopAndTeardownWorkerWithPurge(ctx, tgt, reason, nil)
}

func (s *swarmSupervisor) stopAndTeardownWorkerWithPurge(ctx context.Context, tgt swarmKillTarget, reason string, purgeFn func(string) error) {
	// 1. Cancel running sessionActor turn and wait boundedly for turn exit.
	if s.sessions != nil && tgt.ConversationID != "" {
		if r := s.sessions.route(tgt.ConversationID, false); r.Error == "" {
			select {
			case r.Control <- cancelTurnMsg{Reason: reason}:
			case <-time.After(2 * time.Second):
			}
		}
		s.sessions.waitIdleOrStopped(ctx, tgt.ConversationID, 5*time.Second)
	}
	// 2. Cancel & reap any running background tasks (critical on Windows to release file handles before worktree removal!).
	if s.bg != nil && tgt.ConversationID != "" {
		jobs := s.queryActiveBgJobs(tgt.ConversationID)
		for _, j := range jobs {
			creply := make(chan any, 1)
			select {
			case s.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: j.ID, Reply: creply}}:
				select {
				case <-creply:
				case <-s.bg.done:
				case <-time.After(5 * time.Second):
				}
			case <-s.bg.done:
			case <-time.After(2 * time.Second):
			}
		}
		select {
		case s.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: tgt.ConversationID}}:
		case <-s.bg.done:
		case <-time.After(2 * time.Second):
		}
	}
	// 3. Purge or passivate the worker session actor BEFORE tearing down its isolated workspace.
	if purgeFn != nil && tgt.ConversationID != "" {
		_ = purgeFn(tgt.ConversationID)
	} else if s.sessions != nil && tgt.ConversationID != "" {
		s.sessions.passivate(tgt.ConversationID)
	}
	// 4. Remove isolated share/branch workspace (inherit is untouched) AFTER actor & bg processes exited.
	if tgt.WorkspaceMode != "" && tgt.WorkspaceMode != WorkspaceModeInherit && tgt.WorkspacePath != "" {
		_ = teardownIsolatedWorkspace(ctx, tgt.WorkspaceMode, tgt.SourceCWD, tgt.WorkspacePath)
	}
}

func (s *swarmSupervisor) handleModelSwitchAction(ctx context.Context, callerSessionID string, fromClient bool, targetName, model string) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, false)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	modelID := strings.TrimSpace(model)
	if modelID == "" && !fromClient {
		if rec, rerr := s.loadSessionRecord(callerSessionID); rerr == nil {
			modelID = rec.Model
		}
	}
	if modelID == "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("model is required")
	}
	// Refuse models with 0% / exhausted quota!
	if err := s.models.checkModelQuota(ctx, s.cfg.load(), modelID); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	displayName := s.models.resolveDisplayName(ctx, s.cfg.load(), modelID)
	if displayName == "" {
		displayName = modelID
	}

	reply := make(chan swarmModelSwitchOutcome, 1)
	if err := sendSwarmActor(act, swarmModelSwitchReqMsg{
		CallerConvID:     callerSessionID,
		FromClient:       fromClient,
		TargetName:       targetName,
		Model:            modelID,
		ModelDisplayName: displayName,
		Reply:            reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}

	// Mutate rec.Model in place on target's sessionActor, preserving conversationId/transcript/workspace,
	// and inject resume <SYSTEM_MESSAGE> for external waiting workers!
	releaseLease := func() {
		if !res.SelfSwitch && res.LeaseEpoch > 0 {
			_ = sendSwarmActorBounded(act, swarmWakeDeferredMsg{
				Member:       res.TargetName,
				ConvID:       res.TargetConvID,
				LeaseEpoch:   res.LeaseEpoch,
				ForceRelease: true,
				RetryAfter:   swarmWakeDeferredBackoff,
			}, 5*time.Second)
		}
	}
	if s.sessions == nil || res.TargetConvID == "" {
		releaseLease()
		if !res.SelfSwitch {
			return tools.SwarmToolOutput{}, fmt.Errorf("session supervisor unavailable for %s", res.TargetName)
		}
	} else {
		r := s.sessions.route(res.TargetConvID, false)
		if r.Error != "" {
			releaseLease()
			return tools.SwarmToolOutput{}, fmt.Errorf("route target session %s: %s", res.TargetName, r.Error)
		}
		var resumeText string
		if res.TargetRole == swarmRoleCoordinator {
			resumeText = fmt.Sprintf("<system-reminder>\nYou switched to the model %s. If your coordination work is unfinished, carry on where you left off; otherwise conclude via finish_entire_request with a concise 1-paragraph progress update for the user explaining the current status and what workers are doing next (answering via finish_entire_request already parks you at zero tokens — never call swarm_wait as coordinator).\n</system-reminder>", res.Model)
		} else {
			resumeText = fmt.Sprintf("<system-reminder>\nYou switched to the model %s. If your assignment is unfinished, carry on with it where you left off; otherwise call swarm_wait.\n</system-reminder>", res.Model)
		}
		ack := make(chan string, 1)
		select {
		case r.Inbox <- Envelope{
			SessionID: res.TargetConvID,
			Payload: swarmModelSwitchMsg{
				SwarmID:    act.swarmID,
				Model:      res.Model,
				LeaseEpoch: res.LeaseEpoch,
				ResumeTurn: !res.SelfSwitch,
				ResumeText: resumeText,
				Reply:      ack,
			},
		}:
			select {
			case errStr := <-ack:
				if errStr != "" {
					releaseLease()
					return tools.SwarmToolOutput{}, fmt.Errorf("apply model switch: %s", errStr)
				}
			case <-ctx.Done():
				releaseLease()
				return tools.SwarmToolOutput{}, ctx.Err()
			case <-time.After(replyTimeout):
				releaseLease()
				return tools.SwarmToolOutput{}, fmt.Errorf("timed out applying model switch to %s", res.TargetName)
			}
		case <-ctx.Done():
			releaseLease()
			return tools.SwarmToolOutput{}, ctx.Err()
		case <-time.After(replyTimeout):
			releaseLease()
			return tools.SwarmToolOutput{}, fmt.Errorf("target session %s busy", res.TargetName)
		}
	}

	payload := map[string]any{
		"status":             "switched",
		"name":               res.TargetName,
		"model":              res.Model,
		"model_display_name": res.ModelDisplayName,
	}
	raw, _ := json.Marshal(payload)
	return tools.SwarmToolOutput{Text: string(raw), Details: payload}, nil
}

func (s *swarmSupervisor) PostBoardMessage(ctx context.Context, callerSessionID string, leaseEpoch int64, req tools.SwarmPostRequest) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, true)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	reply := make(chan swarmCmdResult, 1)
	if err := sendSwarmActor(act, swarmPostMsg{
		CallerConvID: callerSessionID,
		LeaseEpoch:   leaseEpoch,
		Text:         req.Text,
		Channel:      req.Channel,
		RequestID:    req.RequestID,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}
	return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil
}

func (s *swarmSupervisor) ReadBoard(ctx context.Context, callerSessionID string, req tools.SwarmReadRequest) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, false)
	if err != nil {
		// Return empty board cleanly if swarm has not been initialized yet.
		empty := map[string]any{"messages": []SwarmBoardMessage{}, "head": 0, "next_cursor": 0, "has_more": false}
		raw, _ := json.Marshal(empty)
		return tools.SwarmToolOutput{Text: string(raw), Details: empty}, nil
	}
	reply := make(chan swarmCmdResult, 1)
	if err := sendSwarmActor(act, swarmReadMsg{
		CallerConvID: callerSessionID,
		Since:        req.Since,
		HasSince:     req.HasSince,
		Limit:        req.Limit,
		Seqs:         req.Seqs,
		Status:       req.Status,
		Channel:      req.Channel,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}
	return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil
}

func (s *swarmSupervisor) SwarmWait(ctx context.Context, callerSessionID string, leaseEpoch int64, req tools.SwarmWaitRequest) (tools.SwarmToolOutput, error) {
	act, err := s.resolveSwarmForCaller(callerSessionID, false)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	reply := make(chan swarmWaitOutcome, 1)
	if err := sendSwarmActor(act, swarmWaitMsg{
		CallerConvID: callerSessionID,
		LeaseEpoch:   leaseEpoch,
		Since:        req.Since,
		MentionsOnly: req.MentionsOnly,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}
	return tools.SwarmToolOutput{
		Text:    res.Text,
		Details: map[string]any{"effectiveSince": res.EffectiveSince, "wakeMode": res.WakeMode},
		EndTurn: true,
	}, nil
}

func (s *swarmSupervisor) UpdateSwarmPlan(ctx context.Context, callerSessionID string, rawPlan json.RawMessage) (tools.SwarmToolOutput, error) {
	plan, err := validateAndParseSwarmPlan(rawPlan)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	act, err := s.resolveSwarmForCaller(callerSessionID, true)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	reply := make(chan swarmCmdResult, 1)
	if err := sendSwarmActor(act, swarmPlanUpdateMsg{
		CallerConvID: callerSessionID,
		Plan:         plan,
		Reply:        reply,
	}); err != nil {
		return tools.SwarmToolOutput{}, err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return tools.SwarmToolOutput{}, err
	}
	if res.Err != "" {
		return tools.SwarmToolOutput{}, fmt.Errorf("%s", res.Err)
	}
	return tools.SwarmToolOutput{Text: res.Text, Details: res.Details}, nil
}

// ---- Turn Lifecycle & Synchronous Stop Hook ----

// OnTurnNaturalStop implements the synchronous Stop hook for core.Agent.OnNaturalStop.
// Runs serialized on swarmActor to prevent any lost message in either park/append ordering.
func (s *swarmSupervisor) OnTurnNaturalStop(ctx context.Context, swarmID, convID string, leaseEpoch int64) (string, bool) {
	if s == nil || convID == "" {
		return "", true
	}
	act := s.getActor(swarmID)
	if act == nil {
		if ref, ok := s.MemberIdentity(convID); ok {
			act = s.getActor(ref.SwarmID)
		}
	}
	if act == nil {
		return "", true
	}
	reply := make(chan swarmTryParkOutcome, 1)
	if err := sendSwarmActor(act, swarmTryParkMsg{
		MemberConvID: convID,
		LeaseEpoch:   leaseEpoch,
		Reply:        reply,
	}); err != nil {
		return "", true
	}
	select {
	case out := <-reply:
		if out.Blocked {
			return out.Nudge, false
		}
		return "", true
	case <-act.done:
		return "", true
	case <-ctx.Done():
		return "", true
	case <-time.After(replyTimeout):
		return "", true
	}
}

func (s *swarmSupervisor) OnMemberTurnStarted(swarmID, convID string, leaseEpoch int64) {
	if s == nil || convID == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, convID)
	if act == nil {
		return
	}
	_ = sendSwarmActorBounded(act, swarmMemberTurnStartMsg{ConvID: convID, LeaseEpoch: leaseEpoch}, 5*time.Second)
}

// OnMemberProgress sends a non-blocking, RAM-only lease renewal heartbeat to
// swarmActor while a swarm member's sessionActor makes progress during a turn.
func (s *swarmSupervisor) OnMemberProgress(swarmID, convID string, leaseEpoch int64) {
	if s == nil || convID == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, convID)
	if act == nil {
		return
	}
	_ = sendSwarmActorNoWait(act, swarmMemberProgressMsg{ConvID: convID, LeaseEpoch: leaseEpoch})
}

// IsSessionTurnRunning reports whether convID currently has a live, resident
// sessionActor running an active turn (stateRunning, awaiting approval/question,
// cancelling, or persisting WAL). Returns false when idle, quarantined/orphaned,
// passivated, or exited. Never blocks on actor mailboxes or I/O.
func (s *swarmSupervisor) IsSessionTurnRunning(convID string) bool {
	if s == nil || s.sessions == nil || convID == "" {
		return false
	}
	s.sessions.mu.Lock()
	ent := s.sessions.resident[convID]
	s.sessions.mu.Unlock()
	if ent == nil || ent.handle == nil {
		return false
	}
	select {
	case <-ent.handle.done:
		return false
	default:
	}
	if ent.active == nil {
		return false
	}
	return ent.active.Load()
}

func (s *swarmSupervisor) OnMemberTurnFinished(swarmID, convID string, leaseEpoch int64, ok bool, cancelReason, errStr, errKind, finalReply string) {
	if s == nil || convID == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, convID)
	if act == nil {
		return
	}
	_ = sendSwarmActorBounded(act, swarmMemberTurnFinishMsg{
		ConvID:       convID,
		LeaseEpoch:   leaseEpoch,
		OK:           ok,
		CancelReason: cancelReason,
		Err:          errStr,
		ErrKind:      errKind,
		FinalReply:   finalReply,
	}, 5*time.Second)
}

func (s *swarmSupervisor) OnMemberApprovalState(swarmID, convID string, pending bool) {
	if s == nil || convID == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, convID)
	if act == nil {
		return
	}
	_ = sendSwarmActorBounded(act, swarmMemberApprovalMsg{ConvID: convID, Pending: pending}, 5*time.Second)
}

// OnMemberBgChanged notifies swarmActor to refresh activeBgCount/activeBgLabel
// immediately when a swarm member registers or finishes a background task.
func (s *swarmSupervisor) OnMemberBgChanged(swarmID string) {
	if s == nil || swarmID == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, swarmID)
	if act == nil {
		return
	}
	_ = sendSwarmActorBounded(act, swarmMemberBgChangedMsg{}, 5*time.Second)
}

// AckMidTurnNotice informs swarmActor that sessionActor durably persisted and
// delivered a mid-turn board @mention notice at workerRefreshMsg, retiring any
// redundant pending board wake up to seq.
func (s *swarmSupervisor) AckMidTurnNotice(swarmID, member, wakeID string, seq int) {
	if s == nil || swarmID == "" || member == "" {
		return
	}
	act := s.getActor(swarmID)
	if act == nil {
		return
	}
	_ = sendSwarmActorBounded(act, swarmMidTurnAckMsg{
		Member: member,
		WakeID: wakeID,
		Seq:    seq,
	}, 5*time.Second)
}

// deliverSwarmMidTurnNotice sends a lightweight mid-turn @mention reminder to
// an actively running swarm member's sessionActor without waking idle/passivated
// sessions. Always invoked in its own goroutine so swarmActor never blocks on
// sessionActor mailboxes.
func (s *swarmSupervisor) deliverSwarmMidTurnNotice(convID string, notice swarmMidTurnNoticeMsg) {
	if s == nil || s.sessions == nil || convID == "" || s.sessions.isDeleted(convID) {
		return
	}
	if !s.IsSessionTurnRunning(convID) {
		return
	}
	r := s.sessions.route(convID, false)
	if r.Error != "" {
		return
	}
	select {
	case r.Inbox <- Envelope{
		SessionID: convID,
		Payload:   notice,
	}:
	case <-time.After(replyTimeout):
		trace("swarm.midturn.timeout", map[string]any{"swarm": notice.SwarmID, "member": notice.Member, "seq": notice.Seq})
	}
}

// IsWorkerKilled reports whether convID belongs to a permanently killed Swarm
// worker (lock-free hot path via the atomic snapshot, with cold disk fallback).
func (s *swarmSupervisor) IsWorkerKilled(swarmID, convID string) bool {
	if s == nil || convID == "" {
		return false
	}
	if swarmID != "" {
		if s.isPurgingSwarm(swarmID) || sessionPurged(s.dataDir, swarmID) || (s.sessions != nil && s.sessions.isDeleted(swarmID)) {
			return true
		}
	}
	if ref, ok := s.MemberIdentity(convID); ok {
		if ref.Killed {
			return true
		}
		if ref.SwarmID != "" && (s.isPurgingSwarm(ref.SwarmID) || sessionPurged(s.dataDir, ref.SwarmID) || (s.sessions != nil && s.sessions.isDeleted(ref.SwarmID))) {
			return true
		}
		return false
	}
	if swarmID != "" {
		if st, err := loadSwarmDiskState(swarmStatePath(s.rootDir(), swarmID)); err == nil && st != nil {
			for _, m := range st.Members {
				if m != nil && m.ConversationID == convID {
					return m.Killed
				}
			}
		}
	}
	return false
}

// OnWorkerModelChanged syncs a direct Composer model change on a Swarm worker
// session back into swarm state (and clears any parked 429 quota error).
func (s *swarmSupervisor) OnWorkerModelChanged(swarmID, convID, model string) {
	model = strings.TrimSpace(model)
	if s == nil || convID == "" || model == "" {
		return
	}
	act := s.resolveActorForConv(swarmID, convID)
	if act == nil {
		return
	}
	dn := s.models.resolveDisplayNameCached(model)
	_ = sendSwarmActorBounded(act, swarmMemberModelChangedMsg{ConvID: convID, Model: model, DisplayName: dn}, 5*time.Second)
	if dn == "" && s.cfg != nil {
		cfg := s.cfg.load()
		if cfg != nil && strings.TrimSpace(cfg.GatewayURL) != "" && strings.TrimSpace(cfg.DaemonToken) != "" {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				if resolved := s.models.resolveDisplayName(ctx, cfg, model); resolved != "" && resolved != model {
					_ = sendSwarmActorBounded(act, swarmMemberModelChangedMsg{ConvID: convID, Model: model, DisplayName: resolved}, 5*time.Second)
				}
			}()
		}
	}
}

// OnWorkerSessionGrant fans a validated "session" PermissionRule approved on a
// swarm worker up to the coordinator and across active peer workers.
// Uses the lock-free atomic member index so sessionActor never blocks on swarmActor.
func (s *swarmSupervisor) OnWorkerSessionGrant(swarmID, sourceConvID string, rule tools.PermissionRule) {
	if s == nil || s.sessions == nil {
		return
	}
	normRule, err := tools.ValidateAndNormalizeRule(rule)
	if err != nil {
		return
	}
	idx := s.snap.Load()
	if idx == nil {
		return
	}
	var targets []string
	for convID, ref := range idx.byMemberConv {
		if ref.SwarmID != swarmID || ref.Killed || convID == "" || convID == sourceConvID {
			continue
		}
		targets = append(targets, convID)
	}
	if len(targets) == 0 {
		return
	}
	s.startBG(func() {
		for _, convID := range targets {
			select {
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			if res := s.sessions.route(convID, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{
					SessionID: convID,
					Payload:   sessionGrantAddMsg{Rule: normRule, SourceChildID: sourceConvID},
				}:
				case <-s.stopping:
					return
				case <-s.done:
					return
				case <-time.After(replyTimeout):
				}
			}
		}
	})
}

// PropagateCoordinatorAccess fans the coordinator's live Access mode and Jailed
// state down to every non-killed member of swarmID so swarm workers (and any
// subagents they spawned) immediately follow parent access changes and
// re-evaluate paused approvals.
func (s *swarmSupervisor) PropagateCoordinatorAccess(swarmID, sourceConvID, access string, jailed bool, seq uint64) {
	if s == nil || s.sessions == nil || swarmID == "" {
		return
	}
	idx := s.snap.Load()
	if idx == nil {
		return
	}
	var targets []string
	for convID, ref := range idx.byMemberConv {
		if ref.SwarmID != swarmID || ref.Killed || convID == "" || convID == sourceConvID {
			continue
		}
		targets = append(targets, convID)
	}
	if len(targets) == 0 {
		return
	}
	s.startBG(func() {
		for _, convID := range targets {
			select {
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			if res := s.sessions.route(convID, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{
					SessionID: convID,
					Payload: parentAccessSyncMsg{
						Access:   access,
						Jailed:   jailed,
						SourceID: sourceConvID,
						Seq:      seq,
					},
				}:
				case <-s.stopping:
					return
				case <-s.done:
					return
				case <-time.After(replyTimeout):
				}
			}
		}
	})
}

// ConsumeRestartNotice returns and clears the one-shot restart notice for a
// coordinator whose swarm was open when the daemon restarted.
func (s *swarmSupervisor) ConsumeRestartNotice(coordSID string) string {
	act := s.getActor(coordSID)
	if act == nil {
		return ""
	}
	// Query via a quick snapshot/helper message so we never race actor state.
	reply := make(chan string, 1)
	if err := sendSwarmActor(act, swarmConsumeRestartMsg{Reply: reply}); err != nil {
		return ""
	}
	select {
	case msg := <-reply:
		return msg
	case <-act.done:
		return ""
	case <-time.After(2 * time.Second):
		return ""
	}
}

type swarmConsumeRestartMsg struct {
	Reply chan string
}

func (s *swarmSupervisor) resolveActorForConv(swarmID, convID string) *swarmActor {
	if swarmID != "" {
		if a := s.getActor(swarmID); a != nil {
			return a
		}
	}
	if ref, ok := s.MemberIdentity(convID); ok {
		if a := s.getActor(ref.SwarmID); a != nil {
			return a
		}
	}
	return s.getActor(convID)
}

func (s *swarmSupervisor) startWorkerTurn(swarmID, convID, memberName string, leaseEpoch int64, model, text, wakeID string) {
	if s.sessions == nil || s.sessions.isDeleted(convID) {
		if a := s.getActor(swarmID); a != nil {
			_ = sendSwarmActorBounded(a, swarmWakeAckMsg{
				Member:       memberName,
				WakeID:       wakeID,
				ReleaseLease: true,
				LeaseEpoch:   leaseEpoch,
				SkipFlush:    true,
			}, 5*time.Second)
		}
		return
	}
	if !s.IsLeaseCurrent(swarmID, convID, leaseEpoch) {
		return
	}
	r := s.sessions.route(convID, false)
	if r.Error != "" {
		s.OnMemberTurnFinished(swarmID, convID, leaseEpoch, false, "", r.Error, "error", "")
		return
	}
	ack := make(chan swarmWakeAck, 1)
	select {
	case r.Inbox <- Envelope{
		SessionID: convID,
		Payload: swarmWakeMsg{
			SwarmID:    swarmID,
			WakeID:     wakeID,
			LeaseEpoch: leaseEpoch,
			Model:      model,
			Text:       text,
			Ack:        ack,
		},
	}:
	case <-s.stopping:
		return
	case <-s.done:
		return
	case <-time.After(replyTimeout):
		s.OnMemberTurnFinished(swarmID, convID, leaseEpoch, false, "", "worker session inbox busy", "error", "")
		return
	}
	select {
	case res := <-ack:
		if !res.Accepted {
			s.OnMemberTurnFinished(swarmID, convID, leaseEpoch, false, "", "worker session refused startup prompt", "error", "")
		} else if res.AlreadyDelivered {
			if a := s.getActor(swarmID); a != nil {
				_ = sendSwarmActorBounded(a, swarmWakeAckMsg{
					Member:       memberName,
					WakeID:       wakeID,
					ReleaseLease: true,
					LeaseEpoch:   leaseEpoch,
				}, 5*time.Second)
			}
		}
	case <-s.stopping:
		return
	case <-s.done:
		return
	case <-time.After(replyTimeout):
		s.OnMemberTurnFinished(swarmID, convID, leaseEpoch, false, "", "timed out starting worker turn", "error", "")
	}
}

func (s *swarmSupervisor) deliverSwarmWake(swarmID, convID string, wake swarmWakeOutboxEntry, leaseEpoch int64, model, text string) {
	s.deliverSwarmWakeWithPrev(swarmID, convID, wake, leaseEpoch, 0, model, text)
}

func (s *swarmSupervisor) deliverSwarmWakeWithPrev(swarmID, convID string, wake swarmWakeOutboxEntry, leaseEpoch, prevLeaseEpoch int64, model, text string) {
	deferWake := func(sessionBusy bool, rollbackPrev int64) {
		if a := s.getActor(swarmID); a != nil {
			_ = sendSwarmActorBounded(a, swarmWakeDeferredMsg{
				Member:         wake.Member,
				ConvID:         convID,
				LeaseEpoch:     leaseEpoch,
				PrevLeaseEpoch: rollbackPrev,
				SessionBusy:    sessionBusy,
				RetryAfter:     swarmWakeDeferredBackoff,
			}, 5*time.Second)
		}
	}
	if s.sessions == nil || s.sessions.isDeleted(convID) {
		if a := s.getActor(swarmID); a != nil {
			_ = sendSwarmActorBounded(a, swarmWakeAckMsg{
				Member:       wake.Member,
				WakeID:       wake.ID,
				ReleaseLease: true,
				LeaseEpoch:   leaseEpoch,
				SkipFlush:    true,
			}, 5*time.Second)
		}
		return
	}
	if model != "" && s.cfg != nil {
		if qWarn := s.models.lowQuotaWarning(context.Background(), s.cfg.load(), model); qWarn != "" {
			text = appendSystemReminderNote(text, qWarn)
		}
	}
	if !s.IsLeaseCurrent(swarmID, convID, leaseEpoch) {
		return
	}
	r := s.sessions.route(convID, false)
	if r.Error != "" {
		// Session unavailable right now: release tentative lease cleanly with bounded backoff (no 0ms spin).
		deferWake(s.IsSessionTurnRunning(convID), prevLeaseEpoch)
		return
	}
	ack := make(chan swarmWakeAck, 1)
	select {
	case r.Inbox <- Envelope{
		SessionID: convID,
		Payload: swarmWakeMsg{
			SwarmID:    swarmID,
			WakeID:     wake.ID,
			LeaseEpoch: leaseEpoch,
			Model:      model,
			Text:       text,
			Ack:        ack,
		},
	}:
	case <-time.After(replyTimeout):
		deferWake(s.IsSessionTurnRunning(convID), 0)
		return
	}
	select {
	case res := <-ack:
		if res.Accepted {
			if a := s.getActor(swarmID); a != nil {
				_ = sendSwarmActorBounded(a, swarmWakeAckMsg{
					Member:       wake.Member,
					WakeID:       wake.ID,
					ReleaseLease: res.AlreadyDelivered,
					LeaseEpoch:   leaseEpoch,
				}, 5*time.Second)
			}
		} else {
			// Session wasn't idle yet: report live busy state + prevLeaseEpoch so
			// swarmActor keeps working state without LeaseEpoch/state.json spin-storms.
			deferWake(s.IsSessionTurnRunning(convID), prevLeaseEpoch)
		}
	case <-time.After(replyTimeout):
		deferWake(s.IsSessionTurnRunning(convID), 0)
	}
}

// ---- Client WS API Helpers ----

func (s *swarmSupervisor) GetSwarm(sessionID string, tail int) *SwarmStateSnapshot {
	act := s.resolveActorForConv("", sessionID)
	if act == nil {
		return nil
	}
	reply := make(chan SwarmStateSnapshot, 1)
	if err := sendSwarmActor(act, swarmGetSnapshotMsg{Tail: tail, Reply: reply}); err != nil {
		return nil
	}
	select {
	case snap := <-reply:
		return &snap
	case <-act.done:
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
}

func (s *swarmSupervisor) GetSwarmBoard(sessionID string, beforeSeq, since, fromSeq, limit int) (swarmBoardPageResult, string, error) {
	act := s.resolveActorForConv("", sessionID)
	if act == nil {
		return swarmBoardPageResult{Messages: []SwarmBoardMessage{}}, "", fmt.Errorf("no active swarm for session")
	}
	reply := make(chan swarmBoardPageResult, 1)
	if err := sendSwarmActor(act, swarmGetBoardPageMsg{
		BeforeSeq: beforeSeq,
		Since:     since,
		FromSeq:   fromSeq,
		Limit:     limit,
		Reply:     reply,
	}); err != nil {
		return swarmBoardPageResult{}, act.swarmID, err
	}
	select {
	case page := <-reply:
		return page, act.swarmID, nil
	case <-act.done:
		return swarmBoardPageResult{}, act.swarmID, fmt.Errorf("swarm actor stopped")
	case <-time.After(replyTimeout):
		return swarmBoardPageResult{}, act.swarmID, fmt.Errorf("swarm busy")
	}
}

func (s *swarmSupervisor) GetSwarmScreenshot(sessionID, rawPath string) (swarmID, mediaType, b64Data, sumHex string, err error) {
	act := s.resolveActorForConv("", sessionID)
	if act == nil {
		return "", "", "", "", fmt.Errorf("no active swarm for session")
	}
	reply := make(chan swarmScreenshotInfo, 1)
	if err := sendSwarmActor(act, swarmScreenshotInfoMsg{Reply: reply}); err != nil {
		return act.swarmID, "", "", "", err
	}
	var info swarmScreenshotInfo
	select {
	case info = <-reply:
	case <-act.done:
		return act.swarmID, "", "", "", fmt.Errorf("swarm actor stopped")
	case <-time.After(replyTimeout):
		return act.swarmID, "", "", "", fmt.Errorf("swarm busy")
	}
	normReq, ok := normalizeCrossPlatformAbsPath(rawPath)
	if !ok {
		return act.swarmID, "", "", "", fmt.Errorf("invalid screenshot path")
	}
	reqKey := screenshotDedupKey(normReq)
	registered := false
	for _, ref := range info.Screenshots {
		if screenshotDedupKey(ref.Path) == reqKey {
			registered = true
			break
		}
	}
	if !registered {
		return act.swarmID, "", "", "", fmt.Errorf("screenshot path is not registered in this swarm")
	}
	mediaType, b64Data, sumHex, err = readConfinedSwarmScreenshot(normReq, info.AllowedRoots)
	return act.swarmID, mediaType, b64Data, sumHex, err
}

func (s *swarmSupervisor) KillMemberFromClient(ctx context.Context, sessionID, name string) error {
	_, err := s.handleKillAction(ctx, sessionID, true, name)
	return err
}

func (s *swarmSupervisor) SwitchModelFromClient(ctx context.Context, sessionID, name, model string) error {
	_, err := s.handleModelSwitchAction(ctx, sessionID, true, name, model)
	return err
}

func (s *swarmSupervisor) SteerMemberFromClient(ctx context.Context, sessionID, name, message string) error {
	act := s.resolveActorForConv("", sessionID)
	if act == nil {
		return fmt.Errorf("no active swarm for session")
	}
	reply := make(chan swarmSteerOutcome, 1)
	if err := sendSwarmActor(act, swarmSteerReqMsg{TargetName: name, Message: message, Reply: reply}); err != nil {
		return err
	}
	res, err := awaitSwarmReply(ctx, act, reply)
	if err != nil {
		return err
	}
	if res.Err != "" {
		return fmt.Errorf("%s", res.Err)
	}
	releaseLease := func() {
		if res.ClaimedLease && res.LeaseEpoch > 0 {
			_ = sendSwarmActorBounded(act, swarmWakeDeferredMsg{
				Member:       res.TargetName,
				ConvID:       res.TargetConvID,
				LeaseEpoch:   res.LeaseEpoch,
				ForceRelease: true,
				RetryAfter:   swarmWakeDeferredBackoff,
			}, 5*time.Second)
		}
	}
	if s.sessions == nil {
		releaseLease()
		return fmt.Errorf("session supervisor unavailable")
	}
	r := s.sessions.route(res.TargetConvID, false)
	if r.Error != "" {
		releaseLease()
		return fmt.Errorf("route worker %s: %s", res.TargetName, r.Error)
	}
	pReply := make(chan any, 1)
	select {
	case r.Inbox <- Envelope{
		SessionID: res.TargetConvID,
		Payload: userPromptMsg{
			Text:            strings.TrimSpace(message),
			MidTurnDelivery: deliverySteer,
			SwarmID:         act.swarmID,
			SwarmLeaseEpoch: res.LeaseEpoch,
			Reply:           pReply,
		},
	}:
	case <-ctx.Done():
		releaseLease()
		return ctx.Err()
	case <-time.After(replyTimeout):
		releaseLease()
		return fmt.Errorf("worker session busy")
	}
	select {
	case resp := <-pReply:
		if pr, ok := resp.(promptResult); ok && pr.Error != "" {
			releaseLease()
			return fmt.Errorf("%s", pr.Error)
		}
	case <-ctx.Done():
		releaseLease()
		return ctx.Err()
	case <-time.After(replyTimeout):
		releaseLease()
		return fmt.Errorf("timed out steering worker")
	}
	return nil
}

func (s *swarmSupervisor) NudgeCoordinatorFromClient(ctx context.Context, sessionID, text string) error {
	act := s.resolveActorForConv("", sessionID)
	if act == nil {
		return fmt.Errorf("no active swarm for session")
	}
	nudge := strings.TrimSpace(text)
	if nudge == "" {
		nudge = "Check swarm{action:\"status\"} and read_board to inspect current worker progress and unblock any waiting work."
	}
	return s.SteerMemberFromClient(ctx, act.swarmID, swarmRoleCoordinator, nudge)
}

// ---- Test & Deterministic Tick Hooks ----

func (s *swarmSupervisor) RunStallCheck(swarmID string, now time.Time) {
	act := s.getActor(swarmID)
	if act == nil {
		return
	}
	done := make(chan struct{})
	if err := sendSwarmActor(act, swarmRunStallCheckMsg{Now: now, Reply: done}); err != nil {
		return
	}
	select {
	case <-done:
	case <-act.done:
	case <-time.After(replyTimeout):
	}
}

func (s *swarmSupervisor) RecoverExpiredLeases(swarmID string, now time.Time) bool {
	act := s.getActor(swarmID)
	if act == nil {
		return false
	}
	reply := make(chan bool, 1)
	if err := sendSwarmActor(act, swarmRecoverLeasesMsg{Now: now, Reply: reply}); err != nil {
		return false
	}
	select {
	case changed := <-reply:
		return changed
	case <-act.done:
		return false
	case <-time.After(replyTimeout):
		return false
	}
}

// ---- Parent-First Cascade Purge ----

// BeginParentPurge stops the swarmActor for coordSID BEFORE the parent session
// is deleted, collecting every worker/helper target for cascade teardown.
func (s *swarmSupervisor) BeginParentPurge(coordSID string) []swarmKillTarget {
	if s == nil || coordSID == "" {
		return nil
	}
	s.actorsMu.Lock()
	if s.purgingSwarms == nil {
		s.purgingSwarms = map[string]bool{}
	}
	s.purgingSwarms[coordSID] = true
	act := s.actors[coordSID]
	delete(s.actors, coordSID)
	s.actorsMu.Unlock()

	var targets []swarmKillTarget
	if act != nil {
		reply := make(chan []swarmKillTarget, 1)
		select {
		case act.control <- swarmPurgePrepareMsg{Reply: reply}:
			select {
			case targets = <-reply:
			case <-act.done:
			case <-time.After(5 * time.Second):
			}
		case <-act.done:
		case <-time.After(2 * time.Second):
		}
		select {
		case <-act.done:
		case <-time.After(3 * time.Second):
		}
	} else {
		// Cold swarm on disk (e.g. supervisor wasn't loaded): read state.json to find workers.
		if st, err := loadSwarmDiskState(swarmStatePath(s.rootDir(), coordSID)); err == nil && st != nil {
			for _, m := range st.Members {
				if m == nil || m.Role == swarmRoleCoordinator {
					continue
				}
				targets = append(targets, swarmKillTarget{
					Name:           m.Name,
					ConversationID: m.ConversationID,
					WorkspaceMode:  m.WorkspaceMode,
					WorkspacePath:  m.WorkspacePath,
					SourceCWD:      m.SourceCWD,
				})
			}
		}
	}
	s.markActorIndexPurging(coordSID, coordSID)
	return targets
}

// AbortParentPurge clears the in-progress parent-purge state when the parent
// session purge itself fails, so the swarm does not stay stuck marked purging.
func (s *swarmSupervisor) AbortParentPurge(coordSID string) {
	if s == nil || coordSID == "" {
		return
	}
	s.removeActorIndex(coordSID, coordSID)
	s.actorsMu.Lock()
	delete(s.purgingSwarms, coordSID)
	s.actorsMu.Unlock()
}

// CascadePurgeSwarm stops and purges every worker/helper session, reaps their
// bg tasks, tears down isolated share/branch worktrees, and removes <root>/swarms/<coordSID>/.
func (s *swarmSupervisor) CascadePurgeSwarm(coordSID string, targets []swarmKillTarget, purgeFn func(string) error) {
	if s == nil || coordSID == "" {
		return
	}
	defer func() {
		s.removeActorIndex(coordSID, coordSID)
		s.actorsMu.Lock()
		delete(s.purgingSwarms, coordSID)
		s.actorsMu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, tgt := range targets {
		s.stopAndTeardownWorkerWithPurge(ctx, tgt, "parent_purged", purgeFn)
	}
	if dir := swarmDir(s.rootDir(), coordSID); dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// ---- Mailbox Send & Reply Helpers ----

func awaitSwarmReply[T any](ctx context.Context, act *swarmActor, reply <-chan T) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(replyTimeout)
	defer timer.Stop()
	select {
	case res := <-reply:
		return res, nil
	case <-act.done:
		return zero, fmt.Errorf("swarm actor stopped")
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-timer.C:
		return zero, fmt.Errorf("swarm actor busy")
	}
}

func appendSystemReminderNote(prompt, note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return prompt
	}
	const closeTag = "\n</system-reminder>"
	if strings.HasSuffix(prompt, closeTag) {
		return strings.TrimSuffix(prompt, closeTag) + "\n\n" + note + closeTag
	}
	if prompt == "" {
		return "<system-reminder>\n" + note + "\n</system-reminder>"
	}
	return prompt + "\n\n" + note
}

func sendSwarmActor(act *swarmActor, payload any) error {
	if act == nil {
		return fmt.Errorf("swarm actor unavailable")
	}
	select {
	case act.inbox <- Envelope{Payload: payload}:
		return nil
	case <-act.done:
		return fmt.Errorf("swarm closed")
	case <-time.After(replyTimeout):
		return fmt.Errorf("swarm actor busy")
	}
}

func sendSwarmActorBounded(act *swarmActor, payload any, timeout time.Duration) error {
	if act == nil {
		return fmt.Errorf("swarm actor unavailable")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case act.inbox <- Envelope{Payload: payload}:
		return nil
	case <-act.done:
		return fmt.Errorf("swarm closed")
	case <-timer.C:
		trace("swarm.inbox.timeout", map[string]any{"swarm": act.swarmID, "payload": fmt.Sprintf("%T", payload)})
		return fmt.Errorf("swarm actor inbox timeout")
	}
}

func sendSwarmActorNoWait(act *swarmActor, payload any) error {
	if act == nil {
		return fmt.Errorf("swarm actor unavailable")
	}
	select {
	case act.inbox <- Envelope{Payload: payload}:
		return nil
	case <-act.done:
		return fmt.Errorf("swarm closed")
	default:
		trace("swarm.inbox.full", map[string]any{"swarm": act.swarmID, "payload": fmt.Sprintf("%T", payload)})
		return fmt.Errorf("swarm actor inbox full")
	}
}

func parseSwarmLeaseEpoch(meta map[string]string) int64 {
	if len(meta) == 0 {
		return 0
	}
	raw := strings.TrimSpace(meta["swarm_lease_epoch"])
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}
