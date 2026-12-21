package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/searchindex"
)

// Session lifecycle TTLs.
// Session TTLs: single source of truth is tuning.go (F4).
var (
	// idleCacheTTL keeps a never-used (passively loaded) session in RAM.
	idleCacheTTL = tuneIdleTTL
	// postTurnTTL keeps a session after its turn truly ends.
	postTurnTTL = tunePostTurnTTL
)

// maxCancelRounds bounds F3 escalation: ~4 rounds x 30s ≈ 2min of an
// ignored context before the actor quarantines itself.
const maxCancelRounds = 4

// Memory budget for resident sessions. Single source of truth:
// tuning.go (F4); vars because env overrides resolve at startup, not const.
var (
	sessionMemoryBudget = tuneMemBudget
	maxResidentActors   = tuneMaxResidents
)

// routeMsg asks the supervisor for a session handle, spawning on demand.
// Spawn replays disk + WAL (loadSessionFused); a WAL with an uncommitted
// turn resumes as running state (worker Continue plugs in with the real
// agent loop; until then the actor holds the WAL open for append).
type routeMsg struct {
	SessionID string
	ForRead   bool // passive load (history/data): short idle TTL
	Reply     chan any
}

type sessionHandle struct {
	inbox   chan Envelope
	control chan any
	done    <-chan struct{}
	// epoch identifies this incarnation. A respawned actor for the same id
	// gets epoch+1; stale writers (orphaned passivate, late worker) carry
	// the old epoch and are refused by epoch-guarded paths.
	epoch int
}

// sessionSupervisor owns map[id]sessionHandle. Spawn-on-demand with
// disk/WAL replay when absent; passivate on eviction; watchdog pings.
// Rebuilding the map is always possible (spawn-on-lookup), so a supervisor
// restart loses nothing.
// flightGroup dedupes concurrent cold loads for the same session id
// (report item 5): N prompts for a cold session share ONE loadSessionFused
// + ONE spawn instead of N loads + N-1 synchronous teardowns.
type flightGroup struct {
	mu      sync.Mutex
	pending map[string]*flightCall
}

type flightCall struct {
	done chan struct{}
	res  spawnResult
}

func (g *flightGroup) do(id string, fn func() spawnResult) spawnResult {
	g.mu.Lock()
	if g.pending == nil {
		g.pending = map[string]*flightCall{}
	}
	if c, ok := g.pending[id]; ok {
		g.mu.Unlock()
		<-c.done
		return c.res
	}
	c := &flightCall{done: make(chan struct{})}
	g.pending[id] = c
	g.mu.Unlock()
	c.res = fn()
	g.mu.Lock()
	delete(g.pending, id)
	g.mu.Unlock()
	close(c.done)
	return c.res
}

type sessionSupervisor struct {
	watchdogAt   atomic.Int64
	unresponsive atomic.Bool
	dataDir      string
	cfg          *configCell
	ws           *wsActor
	bg           *bgSupervisor

	inbox   chan Envelope
	control chan any

	mu           sync.Mutex // guards residents ONLY; never held during I/O or actor calls
	resident     map[string]*residentEntry
	flights      flightGroup
	evictMu      sync.Mutex
	maxResidents int
	memoryBudget int64
	stopping     bool
	deleted      map[string]bool
	epochs       map[string]int
	maintaining  map[string]chan struct{}

	emitFn   func(any)
	notifyFn func(string)
	onPurge  func(string)
	search          *searchindex.Engine
	plugins         *pluginsActor
	mcpSup          *mcpSupervisor
	appsSup         *appsSupervisor
	pdfIngest       *pdfIngestService
	secrets         *secretsStore
	subagents        *subagentSupervisor
	swarms           *swarmSupervisor
	testStartWorker  func(snap workerSnapshot, env workerEnv, ctx context.Context)
	testGoalClientFn goalProviderFn
	testGoalClock    func() time.Time
	bgWG             sync.WaitGroup
}

func (s *sessionSupervisor) setTestGoalClientFn(fn goalProviderFn) {
	s.mu.Lock()
	s.testGoalClientFn = fn
	s.mu.Unlock()
}

func (s *sessionSupervisor) getTestGoalClientFn() goalProviderFn {
	s.mu.Lock()
	fn := s.testGoalClientFn
	s.mu.Unlock()
	return fn
}

func (s *sessionSupervisor) setTestGoalClock(fn func() time.Time) {
	s.mu.Lock()
	s.testGoalClock = fn
	s.mu.Unlock()
}

func (s *sessionSupervisor) getTestGoalClock() func() time.Time {
	s.mu.Lock()
	fn := s.testGoalClock
	s.mu.Unlock()
	return fn
}

// notifyResidentsConfigPolicyChanged delivers a non-blocking policy refresh
// hint to all currently resident session actors so any paused approval is
// immediately re-evaluated after Host Settings permission/guard updates.
func (s *sessionSupervisor) notifyResidentsConfigPolicyChanged() {
	if s == nil {
		return
	}
	type target struct {
		id    string
		inbox chan Envelope
	}
	s.mu.Lock()
	if s.stopping || len(s.resident) == 0 {
		s.mu.Unlock()
		return
	}
	targets := make([]target, 0, len(s.resident))
	for id, ent := range s.resident {
		if ent == nil || ent.closing != nil || ent.handle == nil || ent.handle.inbox == nil {
			continue
		}
		targets = append(targets, target{id: id, inbox: ent.handle.inbox})
	}
	s.mu.Unlock()
	for _, t := range targets {
		select {
		case t.inbox <- Envelope{SessionID: t.id, Payload: configPolicyChangedMsg{}}:
		default:
			trace("sup.policy_notify.drop", map[string]any{"sid": t.id})
		}
	}
}

func newSessionSupervisor(dataDir string, cfg *configCell, ws *wsActor, bg *bgSupervisor) *sessionSupervisor {
	sec := newSecretsStore(dataDir)
	sec.SetRecoveryClient(newGatewayRecoveryClient(cfg))
	return &sessionSupervisor{
		dataDir: dataDir, cfg: cfg, ws: ws, bg: bg,
		search:       getSearchEngine(dataDir),
		secrets:      sec,
		inbox:        make(chan Envelope, inboxCap),
		control:      make(chan any, controlCap),
		maxResidents: maxResidentActors, memoryBudget: sessionMemoryBudget,
		resident: map[string]*residentEntry{}, deleted: map[string]bool{}, epochs: map[string]int{},
		maintaining: map[string]chan struct{}{},
	}
}

func (s *sessionSupervisor) searchRef() *searchindex.Engine {
	if s == nil {
		return nil
	}
	if s.search != nil {
		return s.search
	}
	return getSearchEngine(s.dataDir)
}

func (s *sessionSupervisor) hasActiveTurn() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ent := range s.resident {
		if ent != nil && ent.active != nil && ent.active.Load() {
			return true
		}
	}
	return false
}

type residentEntry struct {
	closing     chan struct{}
	handle      *sessionHandle
	active      *atomic.Bool
	idleTTL     time.Duration
	epoch       int
	staleRounds int
	// workerAlive tracks whether the actor's turn goroutine was observed
	// running (via workerDone channel). A reap that would orphan a live
	// goroutine sharing the WAL is forbidden: cancel first, reap only
	// after the worker exits.
}

func (s *sessionSupervisor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	if err := s.boot(); err != nil {
		fmt.Printf("[WARN] session supervisor boot: %v\n", err)
	}
	evictTick := time.NewTicker(tuneEvictEvery)
	defer evictTick.Stop()
	watchTick := time.NewTicker(tuneWatchEvery)
	defer watchTick.Stop()
	for {
		select {
		case env := <-s.inbox:
			if rm, ok := env.Payload.(routeMsg); ok {
				// Spawn off-loop: loadSessionFused is disk I/O and must
				// not stall eviction/watchdog/shutdown on run(). Reply
				// ordering per caller is preserved (one reply per msg).
				go func(rm routeMsg) {
					rm.Reply <- s.route(rm.SessionID, rm.ForRead)
				}(rm)
			}
		case msg := <-s.control:
			switch msg.(type) {
			case shutdownMsg:
				s.shutdownAll()
				return
			case passivateMsg:
				// passivate-all (memory pressure from root): evict every idle resident
				s.evictIdle(true)
			}
		case <-evictTick.C:
			s.evictIdle(false)
		case <-watchTick.C:
			s.watchdogRound()
		}
	}
}

// store returns a diskStore bound to the data dir.
func (s *sessionSupervisor) disk() *diskStore { return newDiskStore(s.dataDir) }

// boot scans disk: sessions left "running" WITHOUT a WAL are flipped back
// to idle (no turn can be in flight at boot). Sessions WITH a WAL keep it;
// the WAL is replayed on first route (spawn), which resumes the turn.
func (s *sessionSupervisor) boot() error {
	st := s.disk()
	var activeGoalIDs []string
	for _, sid := range st.listSessionIDs() {
		if _, err := os.Stat(st.walPath(sid)); err == nil {
			if fused, _, ferr := st.loadSessionHotFused(sid, false); ferr == nil && fused != nil && !isChildSession(fused) && fused.Goal != nil && fused.Goal.IsActive() {
				activeGoalIDs = append(activeGoalIDs, sid)
			}
			continue // WAL owns this session; replay on route
		}
		meta, err := st.readMeta(sid)
		if err != nil {
			continue
		}
		if !isChildSessionKind(meta.SessionKind) && meta.Goal != nil && meta.Goal.IsActive() {
			activeGoalIDs = append(activeGoalIDs, sid)
		}
		qChanged := demoteStagedQueueItems(meta.Queue)
		if qChanged {
			sortQueueByDelivery(meta.Queue)
		}
		statusChanged := false
		if meta.Status == "running" {
			meta.Status = "idle"
			statusChanged = true
			if meta.Turn != nil && (meta.Turn.Status == "running" || meta.Turn.Status == "cancelling") {
				meta.Turn.Status = "cancelled"
			}
			meta.AttentionSeq++
			meta.AttentionKind = "cancelled"
		}
		if !statusChanged && !qChanged {
			continue
		}
		if err := st.rewriteMetaOnly(sid, meta); err != nil {
			fmt.Printf("[WARN] reset stale running %s: %v\n", sid, err)
			continue
		}
		if statusChanged {
			fmt.Printf("[INFO] Reset stale running session: %s\n", sid)
		}
	}
	if len(activeGoalIDs) > 0 {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.recoverActiveGoals(activeGoalIDs)
		}()
	}
	return nil
}

// recoverActiveGoals eagerly routes active, non-human-paused Goal sessions at
// daemon boot so deadline timers re-arm immediately and interrupted goals
// auto-recover without waiting for a user reconnect.
func (s *sessionSupervisor) recoverActiveGoals(ids []string) {
	for _, sid := range ids {
		s.mu.Lock()
		stopping := s.stopping || s.deleted[sid]
		s.mu.Unlock()
		if stopping {
			return
		}
		_ = s.route(sid, false)
	}
}

// route returns the resident handle, spawning the actor on demand.
func (s *sessionSupervisor) route(id string, forRead bool) spawnResult {
	if !validSessionID(id) {
		return spawnResult{Error: "invalid session id"}
	}
	s.mu.Lock()
	if s.stopping || s.deleted[id] {
		s.mu.Unlock()
		return spawnResult{Error: "session unavailable"}
	}
	if maintCh := s.maintaining[id]; maintCh != nil {
		s.mu.Unlock()
		select {
		case <-maintCh:
			return s.route(id, forRead)
		case <-time.After(replyTimeout):
			return spawnResult{Error: "session is under maintenance"}
		}
	}
	if ent, ok := s.resident[id]; ok {
		if ent.closing != nil {
			closing := ent.closing
			s.mu.Unlock()
			select {
			case <-closing:
				return s.route(id, forRead)
			case <-time.After(replyTimeout):
				return spawnResult{Error: "session is closing"}
			}
		}
		select {
		case <-ent.handle.done:
			delete(s.resident, id)
			s.mu.Unlock()
			return s.route(id, forRead)
		default:
		}

		if !forRead && ent.idleTTL == idleCacheTTL {
			ent.idleTTL = postTurnTTL // promoted to active use
		}
		h := ent.handle
		s.mu.Unlock()
		return spawnResult{Inbox: h.inbox, Control: h.control, Done: h.done}
	}
	s.mu.Unlock()

	return s.flights.do(id, func() spawnResult {
		return s.routeCold(id, forRead)
	})
}

// routeCold performs the cold spawn (disk I/O + actor start). At most one
// routeCold per id runs at a time (flightGroup); losers share the winner.
func (s *sessionSupervisor) routeCold(id string, forRead bool) spawnResult {
	s.mu.Lock()
	if s.stopping || s.deleted[id] {
		s.mu.Unlock()
		return spawnResult{Error: "session unavailable"}
	}
	if s.maintaining[id] != nil {
		s.mu.Unlock()
		return spawnResult{Error: "session is under maintenance"}
	}
	if ent := s.resident[id]; ent != nil {
		s.mu.Unlock()
		return s.route(id, forRead)
	}
	s.mu.Unlock()
	// NOTE (F1): this disk I/O runs WITHOUT s.mu held (map ops above and
	// below are lock-only, microsecond-scale). route() blocks its CALLER
	// during load, but never the supervisor loop — route is invoked from
	// dispatch goroutines, not from run(). Only evict/watchdog run on the
	// loop, and both now fan-out (see evictIdle/watchdogRound).
	st := s.disk()
	rec, _, err := st.loadSessionHotFused(id, true)
	if err != nil {
		return spawnResult{Error: err.Error()}
	}
	if rec.Status == stateOrphaned && !forRead {
		return spawnResult{Error: "session quarantined: turn worker stuck (context ignored); start a new turn to recover"}
	}
	// Epoch first: the incarnation number must exist before any worker
	// can be spawned (resume path below stamps it on the snapshot).
	s.mu.Lock()
	s.epochs[id]++
	prevEpoch := s.epochs[id] - 1
	s.mu.Unlock()
	act := newSessionActor(id, rec, st, s.emit, s.bg, s.onEvent)
	if s.testStartWorker != nil {
		act.startWorker = s.testStartWorker
	}
	if fn := s.getTestGoalClientFn(); fn != nil {
		act.goalClientFn = fn
	}
	if clk := s.getTestGoalClock(); clk != nil {
		act.goalClock = clk
	}
	if !isChildSession(rec) {
		act.search = s.searchRef()
	}
	// Fork&resend continuation: the actor reaches OTHER session actors
	// (the fork's actor spawns transparently on first route).
	act.routeFn = func(other string) (chan Envelope, chan any, bool) {
		r := s.route(other, false)
		if r.Error != "" {
			return nil, nil, false
		}
		return r.Inbox, r.Control, true
	}
	act.epoch = prevEpoch + 1
	act.supCfg = s.cfg
	act.ws = s.ws
	act.subagents = s.subagents
	act.swarms = s.swarms
	act.plugins = s.plugins
	act.mcpSup = s.mcpSup
	act.appsSup = s.appsSup
	act.pdfIngest = s.pdfIngest
	act.secrets = s.secrets
	act.notifyConfigPolicyChanged = s.notifyResidentsConfigPolicyChanged
	act.convertServer = func(msg map[string]any) {
		if host := s.cfg.load(); host != nil {
			msg["hostId"] = host.HostID
		}
		s.emit(msg)
	}
	// Uncommitted WAL? Reopen for append, restore the persisted approval
	// deadline, and RESUME the turn: spawn a worker in Continue mode on the
	// same turn index (v1 resumeAgentTurn parity). Abandoned WALs (turn
	// already completed/cancelled, balloon present, or empty prompt with no
	// messages) are discarded instead.
	_, walStatErr := os.Stat(st.walPath(id))
	hadWAL := walStatErr == nil
	resumeHeader, resumeWAL := turnResumeCandidate(rec, st, id)
	qChanged := demoteStagedQueueItems(rec.Queue)
	if qChanged {
		sortQueueByDelivery(rec.Queue)
	}
	var goalCrashRecovery *goalCrashLockoutInfo
	goalCrashClosed := false
	if resumeHeader != nil && !isChildSession(rec) && rec.Goal != nil && rec.Goal.IsActive() && !rec.Goal.WrapUpRequested {
		scope := executionHash(fmt.Sprintf("%s:%d:%d:%s", id, resumeHeader.TurnIndex, resumeHeader.StartedAt, resumeHeader.ExecutionScope))
		if info := inspectGoalScopeCrashLockout(st.rootDir(), id, scope); info.lockedOut {
			rec.TurnSeq = max(rec.TurnSeq, resumeHeader.TurnIndex)
			act.endTurnSkills()
			rec.Messages = stripSkillArtifactsWithCompactionAt(rec.Messages, rec.HotBaseMsgIdx, rec.TurnSeq, rec.Compaction)
			rec.TotalTurns = max(rec.TotalTurns, rec.TurnSeq)
			rec.TotalMsgs = rec.globalMsgCount()
			rec.Status = "idle"
			rec.ApprovalDeadlineUnix = 0
			if rec.Turn == nil {
				rec.Turn = &TurnActivity{StartedAt: resumeHeader.StartedAt}
			}
			rec.Turn.Status = "cancelled"
			if rec.Turn.EndedAt == 0 {
				rec.Turn.EndedAt = time.Now().UnixMilli()
			}
			if cerr := st.commitWAL(id, rec, resumeWAL); cerr == nil {
				trace("goal.recover.crash_scope_closed", map[string]any{
					"sid":         id,
					"turn":        resumeHeader.TurnIndex,
					"scope":       scope,
					"jobs":        info.jobIDs,
					"partialLogs": info.partialLogs,
				})
				cp := info
				goalCrashRecovery = &cp
			} else {
				trace("goal.recover.crash_scope_commit_failed", map[string]any{"sid": id, "error": cerr.Error()})
				act.persistErr = cerr
			}
			resumeHeader = nil
			resumeWAL = nil
			goalCrashClosed = true
		}
	}
	if resumeHeader != nil {
		if qChanged {
			_ = appendWALEvent(resumeWAL, walEvent{Type: walTypeQueue, Queue: rec.Queue})
		}
		act.wal = resumeWAL
		act.state = stateRunning
		act.activeFlag.Store(true)
		if rec.Turn == nil || rec.Turn.Status != "running" {
			rec.Turn = &TurnActivity{StartedAt: resumeHeader.StartedAt, Status: "running"}
			if rec.Turn.StartedAt <= 0 {
				rec.Turn.StartedAt = time.Now().UnixMilli()
			}
		}
		if rec.Status != "running" {
			rec.Status = "running"
		}
		rec.TurnSeq = max(rec.TurnSeq, resumeHeader.TurnIndex)
		act.activeSwarmLease = parseSwarmLeaseEpoch(resumeHeader.PromptMeta)
		act.resumeSnap = newResumeSnapshot(rec, resumeHeader)
		// enterAwait reuses this deadline, including already-expired waits.
		// Clearing it here would silently grant a fresh timeout on restart.
	} else if !goalCrashClosed {
		statusChanged := false
		if rec.Status == "running" {
			rec.Status = "idle"
			statusChanged = true
			if rec.Turn != nil && (rec.Turn.Status == "running" || rec.Turn.Status == "cancelling") {
				rec.Turn.Status = "cancelled"
			}
			rec.AttentionSeq++
			rec.AttentionKind = "cancelled"
		}
		if qChanged || statusChanged || (hadWAL && len(rec.Queue) > 0) {
			if !hadWAL {
				_ = st.rewriteMetaOnly(id, recordMeta(rec))
			} else {
				_ = st.saveSessionSync(rec)
			}
		}
	}
	if act.done == nil {
		act.done = make(chan struct{})
	}
	s.mu.Lock()
	if s.stopping || s.deleted[id] || s.maintaining[id] != nil {
		maint := s.maintaining[id] != nil
		s.mu.Unlock()
		if act.wal != nil {
			_ = act.wal.close()
		}
		close(act.done)
		if maint {
			return spawnResult{Error: "session is under maintenance"}
		}
		return spawnResult{Error: "session unavailable"}
	}
	s.mu.Unlock()
	resumed := false
	if act.resumeSnap != nil {
		snap := act.resumeSnap
		act.resumeSnap = nil
		// Spawn the Continue worker on the actor goroutine so gen/cancel
		// assignment races nothing (route runs off-actor, but the actor
		// loop hasn't processed any message yet — still, be strict).
		snap.gen = act.gen + 1
		act.gen = snap.gen
		snap.epoch = act.epoch
		ctx, cancel := context.WithCancel(context.Background())
		act.cancel = cancel
		act.workerDone = make(chan struct{})
		workerDone := act.workerDone
		// Pre-loop single-threaded: the actor isn't running yet, so
		// reading act.* here races nothing. The goroutine captures only
		// values (env/snap); runTurnWorker never touches the actor.
		inbox, done, gen, epoch := act.inbox, act.done, snap.gen, snap.epoch
		emitFn := act.emit
		if inbox != nil {
			emitFn = func(ev any) {
				select {
				case inbox <- Envelope{Payload: workerEmitMsg{gen: gen, event: ev}, Epoch: epoch}:
				case <-done:
				}
			}
		}
		cfgRef, store := act.cfgRef(), act.store
		rootDir := ""
		if store != nil {
			rootDir = store.rootDir()
		}
		env := workerEnv{
			cfg: cfgRef, store: store, emit: emitFn, inbox: inbox,
			actorID: act.id, bg: act.bg, subagents: act.subagents, swarms: act.swarms, plugins: act.plugins, mcpSup: act.mcpSup, appsSup: act.appsSup, pdfIngest: act.pdfIngest, secrets: act.secrets,
			rootDir:  rootDir,
			done:     done,
			hostID:   func() string { return cfgRef.load().HostID },
			brainDir: func(sid string) string { return store.ensureBrainDir(sid) },
		}
		go func() {
			defer close(workerDone)
			runResumeWorker(env, ctx, snap)
		}()
		hostID := ""
		if cfg := s.cfg.load(); cfg != nil {
			hostID = cfg.HostID
		}
		act.emit(map[string]any{
			"type": "session_status", "hostId": hostID, "sessionId": id,
			"status": "running", "turn": map[string]any{"startedAt": rec.Turn.StartedAt}, "resumed": true,
		})
		resumed = true
	}
	h := &sessionHandle{inbox: act.inbox, control: act.control, done: act.done, epoch: act.epoch}
	ttl := postTurnTTL
	if forRead && act.state == stateIdle {
		ttl = idleCacheTTL
	}
	s.mu.Lock()
	if s.stopping || s.deleted[id] || s.maintaining[id] != nil {
		maint := s.maintaining[id] != nil
		s.mu.Unlock()
		if act.cancel != nil {
			act.cancel()
		}
		if act.workerDone != nil {
			select {
			case <-act.workerDone:
			case <-time.After(5 * time.Second):
			}
		}
		if act.wal != nil {
			_ = act.wal.close()
		}
		close(act.done)
		if maint {
			return spawnResult{Error: "session is under maintenance"}
		}
		return spawnResult{Error: "session unavailable"}
	}
	go act.run()
	s.resident[id] = &residentEntry{handle: h, active: &act.activeFlag, idleTTL: ttl, epoch: h.epoch}
	n := len(s.resident)
	s.mu.Unlock()
	if !isChildSession(rec) && rec.Goal != nil && rec.Goal.IsActive() {
		select {
		case h.inbox <- Envelope{SessionID: id, Payload: goalBootRecoverMsg{crashLockout: goalCrashRecovery}}:
		default:
		}
	}
	if n > s.maxResidents {
		go s.evictIdle(false)
	}
	trace("sup.route", map[string]any{"sid": id, "forRead": forRead, "resumed": resumed})
	return spawnResult{Inbox: h.inbox, Control: h.control, Done: h.done}
}

func (s *sessionSupervisor) emit(ev any) {
	if s.emitFn != nil {
		s.emitFn(ev)
	}
}

func (s *sessionSupervisor) onEvent(collection string) {
	if s.notifyFn != nil {
		s.notifyFn(collection)
	}
}

// evictIdle passivates idle residents past TTL (or all idle when force).
// Memory budget: over budget evicts oldest-idle first regardless of TTL.
func (s *sessionSupervisor) evictIdle(force bool) {
	s.evictMu.Lock()
	defer s.evictMu.Unlock()
	type cand struct {
		id         string
		lastActive int64
		bytes      int64
	}
	now := time.Now().UnixMilli()
	s.mu.Lock()
	ids := make([]string, 0, len(s.resident))
	for id := range s.resident {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	// F1: fan-out pings in parallel with ONE collective deadline. Sequential
	// ping() is 2x5s worst-case per resident on the supervisor loop — with
	// 64 residents that stalls route() (same goroutine) for minutes.
	type res struct {
		id  string
		rep *watchdogReport
	}
	repCh := make(chan res, len(ids))
	for _, id := range ids {
		go func(id string) { repCh <- res{id, s.ping(id)} }(id)
	}
	var cands []cand
	var totalBytes int64
	timeout := time.After(6 * time.Second)
	for range ids {
		select {
		case r := <-repCh:
			if r.rep == nil {
				continue // dead; watchdog round reaps it
			}
			totalBytes += r.rep.ResidentBytes
			if r.rep.State == stateIdle {
				cands = append(cands, cand{id: r.id, lastActive: r.rep.LastProgress, bytes: r.rep.ResidentBytes})
			}
		case <-timeout:
			// Collective deadline: slow actors are simply skipped this
			// round (the watchdog, not eviction, judges liveness).
			goto decided
		}
	}
decided:
	s.mu.Lock()
	ttls := map[string]time.Duration{}
	count := len(s.resident)
	for id, ent := range s.resident {
		ttls[id] = ent.idleTTL
	}
	s.mu.Unlock()
	sort.Slice(cands, func(i, j int) bool { return cands[i].lastActive < cands[j].lastActive })
	var evict []string
	for _, c := range cands {
		ttl, ok := ttls[c.id]
		if !ok {
			continue
		}
		if force || now-c.lastActive > int64(ttl/time.Millisecond) || totalBytes > s.memoryBudget || count > s.maxResidents {
			evict = append(evict, c.id)
			totalBytes -= c.bytes
			count--
		}
	}
	trace("sup.evict", map[string]any{"n": len(evict), "force": force})
	for _, id := range evict {
		s.passivate(id)
	}
}

// waitIdleOrStopped waits up to timeout for a resident session actor to reach
// stateIdle (or exit/become non-resident). Used before tearing down an isolated
// worktree/clone so a cancelling turn releases directory/file handles first.
func (s *sessionSupervisor) waitIdleOrStopped(ctx context.Context, id string, timeout time.Duration) {
	if s == nil || id == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		rep := s.ping(id)
		if rep == nil || rep.State == stateIdle || rep.State == stateOrphaned || rep.State == statePersist {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// passivate commits the WAL and drops the actor from RAM. Next route
// re-spawns transparently from disk.
func (s *sessionSupervisor) passivate(id string) {
	s.mu.Lock()
	ent, ok := s.resident[id]
	if !ok || ent.closing != nil {
		s.mu.Unlock()
		return
	}
	closing := make(chan struct{})
	ent.closing = closing
	defer func() { s.mu.Lock(); ent.closing = nil; close(closing); s.mu.Unlock() }()
	// F2: do NOT delete-then-send. The entry stays mapped while the actor
	// drains; a concurrent route() hits the SAME handle (no double spawn,
	// no dual WAL writer). Removal happens after done closes.
	handle := ent.handle
	s.mu.Unlock()
	// Blocking send with watchdog timeout (a `default`-swallowed passivate
	// would orphan a live actor with an open WAL).
	reply := make(chan bool, 1)
	select {
	case handle.control <- passivateMsg{Reply: reply}:
	case <-time.After(5 * time.Second):
		fmt.Printf("[WARN] passivate %s: control lane stuck\n", id)
		return // stays mapped; watchdog judges liveness, route reuses it
	}
	select {
	case ok := <-reply:
		if !ok {
			return
		}
	case <-handle.done:
	case <-time.After(5 * time.Second):
		return
	}
	select {
	case <-handle.done:
		trace("sup.passivate", map[string]any{"sid": id, "ok": true})
	case <-time.After(15 * time.Second):
		trace("sup.passivate", map[string]any{"sid": id, "ok": false})
		fmt.Printf("[WARN] passivate %s: actor did not exit, keeping mapped (no orphan, no double spawn)\n", id)
		return
	}
	s.mu.Lock()
	if cur, ok := s.resident[id]; ok && cur.handle == handle {
		delete(s.resident, id)
	}
	s.mu.Unlock()
	clearSessionDebug(id)
}

// evictIfIdle synchronously checks whether session id is resident and idle; if
// idle it passivates and drops the actor from RAM so on-disk maintenance (such
// as session repair or doctor --fix) never races a live resident actor.
// Returns:
//   - (false, false) when id is not resident (already cold on disk)
//   - (true, false)  when id was resident and idle and has exited cleanly
//   - (false, true)  when id is actively running/busy or could not be evicted
func (s *sessionSupervisor) evictIfIdle(id string) (evicted bool, active bool) {
	if s == nil || !validSessionID(id) {
		return false, false
	}
	for {
		s.mu.Lock()
		ent, ok := s.resident[id]
		if !ok {
			s.mu.Unlock()
			return false, false
		}
		if ent.closing != nil {
			closing := ent.closing
			s.mu.Unlock()
			select {
			case <-closing:
				continue
			case <-time.After(5 * time.Second):
				return false, true
			}
		}
		select {
		case <-ent.handle.done:
			delete(s.resident, id)
			s.mu.Unlock()
			clearSessionDebug(id)
			return true, false
		default:
		}
		if ent.active != nil && ent.active.Load() {
			s.mu.Unlock()
			return false, true
		}
		closing := make(chan struct{})
		ent.closing = closing
		handle := ent.handle
		s.mu.Unlock()

		finishClosing := func() {
			s.mu.Lock()
			ent.closing = nil
			close(closing)
			s.mu.Unlock()
		}

		reply := make(chan bool, 1)
		select {
		case handle.control <- passivateMsg{Reply: reply}:
		case <-handle.done:
			s.mu.Lock()
			if cur, exists := s.resident[id]; exists && cur.handle == handle {
				delete(s.resident, id)
			}
			s.mu.Unlock()
			finishClosing()
			clearSessionDebug(id)
			return true, false
		case <-time.After(5 * time.Second):
			finishClosing()
			return false, true
		}

		accepted := false
		select {
		case ok := <-reply:
			accepted = ok
		case <-handle.done:
			accepted = true
		case <-time.After(5 * time.Second):
			finishClosing()
			return false, true
		}
		if !accepted {
			finishClosing()
			return false, true
		}

		select {
		case <-handle.done:
			s.mu.Lock()
			if cur, exists := s.resident[id]; exists && cur.handle == handle {
				delete(s.resident, id)
			}
			s.mu.Unlock()
			finishClosing()
			clearSessionDebug(id)
			trace("sup.evict_if_idle", map[string]any{"sid": id, "ok": true})
			return true, false
		case <-time.After(15 * time.Second):
			finishClosing()
			trace("sup.evict_if_idle", map[string]any{"sid": id, "ok": false})
			return false, true
		}
	}
}

// acquireSessionMaintenance atomically verifies that session id is not active,
// evicts any idle resident actor, and blocks respawns of id until release() is
// called. When active is true, no hold is kept and release is nil.
func (s *sessionSupervisor) acquireSessionMaintenance(id string) (release func(), active bool) {
	if s == nil || !validSessionID(id) {
		return func() {}, false
	}
	var ch chan struct{}
	for {
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return nil, true
		}
		if s.maintaining == nil {
			s.maintaining = map[string]chan struct{}{}
		}
		if existing := s.maintaining[id]; existing != nil {
			s.mu.Unlock()
			select {
			case <-existing:
				continue
			case <-time.After(replyTimeout):
				return nil, true
			}
		}
		ch = make(chan struct{})
		s.maintaining[id] = ch
		s.mu.Unlock()
		break
	}

	var releaseOnce sync.Once
	releaseFn := func() {
		releaseOnce.Do(func() {
			s.mu.Lock()
			if s.maintaining[id] == ch {
				delete(s.maintaining, id)
			}
			s.mu.Unlock()
			close(ch)
		})
	}

	// Drain any concurrent cold load so it observes the maintenance fence.
	s.flights.do(id, func() spawnResult { return spawnResult{Error: "session is under maintenance"} })

	if _, isActive := s.evictIfIdle(id); isActive {
		releaseFn()
		return nil, true
	}
	return releaseFn, false
}

// ping asks one resident for its watchdog report (nil = dead).
func (s *sessionSupervisor) ping(id string) *watchdogReport {
	s.mu.Lock()
	ent, ok := s.resident[id]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	reply := make(chan any, 1)
	select {
	case ent.handle.control <- watchdogPingMsg{Reply: reply}:
	case <-ent.handle.done:
		return nil
	case <-time.After(5 * time.Second):
		return nil
	}
	select {
	case <-ent.handle.done:
		return nil
	case r := <-reply:
		if rep, ok := r.(watchdogReport); ok {
			return &rep
		}
		return nil
	case <-time.After(5 * time.Second):
		return nil
	}
}

// watchdogRound implements the 3-level policy: no reply → reap
// (next route respawns from disk/WAL); alive+stale+awaiting → normal;
// alive+stale+running → cancel (repeatedly, never reap: a live worker
// goroutine sharing the WAL must not be orphaned — see stale-running
// branch below).
func (s *sessionSupervisor) watchdogRound() {
	now := time.Now().UnixMilli()
	s.mu.Lock()
	ids := make([]string, 0, len(s.resident))
	for id := range s.resident {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	type wdRes struct {
		id  string
		rep *watchdogReport
	}
	wdCh := make(chan wdRes, len(ids))
	for _, id := range ids {
		go func(id string) { wdCh <- wdRes{id, s.ping(id)} }(id)
	}
	collected := make([]wdRes, 0, len(ids))
	wdTimeout := time.After(6 * time.Second)
	for range ids {
		select {
		case r := <-wdCh:
			collected = append(collected, r)
		case <-wdTimeout:
			goto judged
		}
	}
judged:
	s.watchdogAt.Store(time.Now().UnixMilli())
	s.unresponsive.Store(len(collected) != len(ids))
	trace("sup.watchdog", map[string]any{"n": len(collected)})
	for _, r := range collected {
		id, rep := r.id, r.rep
		if rep == nil {
			// F2: no reply does NOT mean dead — the goroutine may be wedged
			// but alive (and holding the WAL). Deleting the handle here and
			// spawning fresh on next route() would create the dual-writer
			// the old code warned about. Instead: keep mapped, escalate.
			// Only delete when done is provably closed (actor really dead).
			s.mu.Lock()
			ent, ok := s.resident[id]
			s.mu.Unlock()
			if !ok {
				continue
			}
			select {
			case <-ent.handle.done:
				s.mu.Lock()
				if cur, ok := s.resident[id]; ok && cur.handle == ent.handle {
					delete(s.resident, id)
					fmt.Printf("[WARN] watchdog: session %s dead, handle reaped\n", id)
				}
				s.mu.Unlock()
				continue
			default:
			}
			fmt.Printf("[WARN] watchdog: session %s unresponsive but possibly alive, keeping mapped (no dual-writer spawn)\n", id)
			s.mu.Lock()
			if ent2, ok := s.resident[id]; ok && ent2.handle == ent.handle {
				ent2.staleRounds++
				if ent2.staleRounds >= maxCancelRounds {
					s.unresponsive.Store(true)
				}
			}
			s.mu.Unlock()
			continue
		}
		// V2-001: a DECLARED wait (provider request, foreground tool, retry
		// backoff) is expected silence — the operation's own deadline bounds
		// it; missing progress only means wedged when no wait is live. The
		// stale threshold scales with the watch interval (default 2x15s): a
		// healthy stream heartbeats every event, so 2 missed rounds outside
		// a declared wait means wedged, regardless of the configured cadence.
		waitLive := rep.WaitUntil > now
		stale := !waitLive && now-rep.LastProgress > int64((2*tuneWatchEvery)/time.Millisecond)
		if !stale && rep.State != stateCancel {
			s.mu.Lock()
			if ent, ok := s.resident[id]; ok {
				ent.staleRounds = 0
			}
			s.mu.Unlock()
			continue
		}
		switch rep.State {
		case stateAwaitAppr, stateAwaitQ:
			// Waiting on a human: normal. The §8 timer bounds it.
		case stateRunning, stateCancel:
			s.mu.Lock()
			ent, ok := s.resident[id]
			if ok {
				ent.staleRounds++
			}
			s.mu.Unlock()
			if !ok {
				continue
			}
			// F3 escalation ladder: cancel → re-cancel → quarantine.
			// Never reap-while-alive (F2): the actor quarantines ITSELF
			// (close WAL, mark orphaned) after maxCancelRounds, and route()
			// refuses orphaned sessions with an explicit error.
			reason := "watchdog_stale"
			if ent.staleRounds > 1 {
				reason = "watchdog_stale_retry"
			}
			if ent.staleRounds >= maxCancelRounds {
				reason = "watchdog_quarantine"
				trace("watchdog.quarantine", map[string]any{"sid": id, "rounds": ent.staleRounds})
				fmt.Printf("[WARN] watchdog: session %s stuck %d rounds, quarantining\n", id, ent.staleRounds)
			}
			// The control lane carries cancellation (V2-006): an admitted
			// cancel is NEVER silently dropped — same contract as the ws
			// cancel path. Wait for room (bounded); on timeout keep the
			// escalation honest with a visible trace.
			select {
			case ent.handle.control <- cancelTurnMsg{Reason: reason}:
			case <-time.After(replyTimeout):
				trace("watchdog.cancel_dropped", map[string]any{"sid": id, "reason": reason, "rounds": ent.staleRounds})
				fmt.Printf("[WARN] watchdog: cancel for session %s dropped (control lane full)\n", id)
			}
		}
	}
}

// shutdownAll commits every resident in parallel with a deadline, then returns.
func (s *sessionSupervisor) shutdownAll() {
	s.mu.Lock()
	s.stopping = true
	ids := make([]string, 0, len(s.resident))
	for id := range s.resident {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			s.mu.Lock()
			ent, ok := s.resident[id]
			s.mu.Unlock()
			if !ok {
				return
			}
			select {
			case ent.handle.control <- shutdownMsg{}:
			case <-ent.handle.done:
				return
			case <-time.After(5 * time.Second):
				return
			}
			select {
			case <-ent.handle.done:
			case <-time.After(5 * time.Second):
			}
		}(id)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		fmt.Printf("[WARN] session supervisor shutdown timed out\n")
	}
	closeSearchEngine(s.dataDir)
}

// turnResumeCandidate mirrors v1 turnResumeAbandoned (inverted): returns the
// WAL header + reopened append handle when the WAL holds an uncommitted
// turn worth resuming, else (nil, nil). Committed/abandoned WALs are removed
// by the caller path (committed) or left for the actor to discard.
func turnResumeCandidate(rec *SessionRecord, st *diskStore, id string) (*walHeader, *walWriter) {
	if _, err := os.Stat(filepath.Join(st.sessionsDir(), id+".wal.jsonl")); err != nil {
		return nil, nil
	}
	if rec != nil && (rec.SessionKind == SessionKindSwarmWorker || (rec.SessionKind == SessionKindSubagent && rec.SubagentKilled) || (rec.Goal != nil && rec.Goal.PausedByHuman)) {
		// Zero-surprise-LLM-spend, killed-child, & human-pause-priority invariant:
		// previously working swarm workers are marked "stopped" at boot and
		// revived only on demand, killed subagents are permanently read-only,
		// and a human-paused Goal MUST NEVER auto-resume on restart. Persist
		// any replayed partial rows and discard the uncommitted WAL instead.
		if rec.Status == "running" {
			rec.Status = "idle"
			if rec.Turn != nil && (rec.Turn.Status == "running" || rec.Turn.Status == "cancelling") {
				rec.Turn.Status = "cancelled"
			}
		}
		_ = st.saveSessionSync(rec)
		_ = os.Remove(st.walPath(id))
		return nil, nil
	}
	header, herr := st.readWALHeader(id)
	if herr != nil || header == nil || header.TurnIndex <= 0 {
		// Unreadable/invalid WAL can never be resumed: remove it now
		// (Bug 12) — leaving it replays dead events on every load and
		// pins the session in "running" with no resume path.
		st.removeStaleWAL(id, rec)
		return nil, nil
	}
	if rec.TurnSeq > header.TurnIndex {
		// WAL of an already-committed turn: dead events, never resumable.
		st.removeStaleWAL(id, rec)
		return nil, nil
	}
	if rec.TurnSeq == header.TurnIndex && rec.Turn != nil &&
		(rec.Turn.Status == "completed" || rec.Turn.Status == "cancelled" || rec.Turn.Status == "cancelling") {
		_ = os.Remove(st.walPath(id))
		return nil, nil
	}
	for _, b := range rec.FileBalloons {
		if b.TurnIndex == header.TurnIndex {
			_ = os.Remove(st.walPath(id))
			return nil, nil
		}
	}
	hasMessages := false
	for _, m := range rec.Messages {
		if m.TurnIndex == header.TurnIndex {
			hasMessages = true
			break
		}
	}
	if !hasMessages && header.Prompt == "" && len(header.AttachmentIDs) == 0 && header.PromptMeta["operation"] != "compact" {
		_ = os.Remove(st.walPath(id))
		return nil, nil
	}
	ww, werr := st.openWALAppend(id)
	if werr != nil {
		// Interior corruption is fail-closed: never resumable, so the WAL
		// must not linger (every load would replay dead events).
		st.removeStaleWAL(id, rec)
		return nil, nil
	}
	return header, ww
}

// newResumeSnapshot builds the Continue-mode snapshot for a crash-resumed
// turn. gen is assigned at spawn (act.gen+1); the sentinel is gone —
// callers must set gen before use (route() does).
func newResumeSnapshot(rec *SessionRecord, header *walHeader) *workerSnapshot {
	opened := false
	for _, msg := range rec.Messages {
		if msg.TurnIndex == header.TurnIndex {
			opened = true
			break
		}
	}
	return &workerSnapshot{
		// gen assigned at spawn (route sets act.gen+1).
		jailed:        effectiveSessionJailed(rec.Options.Access, rec.Jailed),
		turnIndex:     header.TurnIndex,
		hotBaseTurn:   rec.HotBaseTurn,
		hotBaseMsgIdx: rec.HotBaseMsgIdx,
		totalTurns:    rec.TotalTurns,
		totalMsgs:     rec.globalMsgCount(),
		model:         rec.Model,
		options:       normalizedOptionsWithJail(rec.Options, rec.Jailed),
		sessionGrants: append([]tools.PermissionRule(nil), rec.SessionGrants...),
		messages:      cloneMessages(rec.Messages),
		usage:         rec.Usage,
		compaction:    cloneJSON(rec.Compaction),
		context:       cloneJSON(rec.Context),
		attachments:   append([]AttachmentRef(nil), rec.Attachments...),
		todos:         append([]tools.TodoItem(nil), rec.Todos...),
		widgets:       append([]tools.WidgetFile(nil), rec.Widgets...),
		skills:        cloneSkillsMap(rec.Skills),
		bgTasks:       runningBgTasks(rec.BgTasks),
		cwd:           rec.CWD,
		prompt:        header.Prompt,
		promptMeta:    cloneJSON(header.PromptMeta),
		compact:       header.PromptMeta["operation"] == "compact",
		lastDate:      rec.LastDate, lastMode: rec.LastMode, lastModel: rec.LastModel,
		attachIDs:       append([]string(nil), header.AttachmentIDs...),
		incoming:        append([]filetrack.TrackedFile(nil), header.Incoming...),
		resume:          opened,
		sessionKind:     rec.SessionKind,
		appID:           rec.AppID,
		parentSessionID: rec.ParentSessionID,
		rootSessionID:   rec.RootSessionID,
		swarmID:         rec.SwarmID,
		agentName:       rec.AgentName,
		agentRole:       rec.AgentRole,
		agentProfile:    rec.AgentProfile,
		addedBy:         rec.AddedBy,
		swarmLeaseEpoch: parseSwarmLeaseEpoch(header.PromptMeta),
		depth:           rec.Depth,
		forceReadOnly:   isReadOnlySubagent(rec),
		goalActive:      !isChildSession(rec) && rec.Goal != nil && rec.Goal.IsActive(),
		goalWrapUp:      !isChildSession(rec) && rec.Goal != nil && rec.Goal.WrapUpRequested,
	}
}

func walIsResumable(rec *SessionRecord, header *walHeader) bool {
	if rec == nil || header == nil || header.TurnIndex <= 0 {
		return false
	}
	if rec.SessionKind == SessionKindSwarmWorker || (rec.SessionKind == SessionKindSubagent && rec.SubagentKilled) || (rec.Goal != nil && rec.Goal.PausedByHuman) {
		return false
	}
	if rec.TurnSeq > header.TurnIndex {
		return false
	}
	if rec.TurnSeq == header.TurnIndex && rec.Turn != nil &&
		(rec.Turn.Status == "completed" || rec.Turn.Status == "cancelled" || rec.Turn.Status == "cancelling") {
		return false
	}
	for _, b := range rec.FileBalloons {
		if b.TurnIndex == header.TurnIndex {
			return false
		}
	}
	hasMessages := false
	for _, m := range rec.Messages {
		if m.TurnIndex == header.TurnIndex {
			hasMessages = true
			break
		}
	}
	if !hasMessages && header.Prompt == "" && len(header.AttachmentIDs) == 0 && header.PromptMeta["operation"] != "compact" {
		return false
	}
	return true
}

// Merge cold metadata with owner-provided summaries. Do not read stale disk
// projections for residents whose current turn is still in the WAL.
func (s *sessionSupervisor) mirrorSummaries() ([]map[string]any, error) {
	byID := map[string]map[string]any{}
	for _, summary := range listSessionSummaries(s.dataDir) {
		byID[summary.ID] = sessionListItem(summary)
	}
	s.mu.Lock()
	handles := map[string]*sessionHandle{}
	for id, ent := range s.resident {
		handles[id] = ent.handle
	}
	deleted := map[string]bool{}
	for id := range s.deleted {
		deleted[id] = true
	}
	s.mu.Unlock()
	// Cold sessions with an uncommitted WAL on disk (e.g. right after crash
	// boot before their first route) have post-WAL state not yet folded into
	// the .jsonl meta tail; project the fused record without touching the WAL.
	st := s.disk()
	for _, wid := range st.scanWALs() {
		if deleted[wid] {
			delete(byID, wid)
			continue
		}
		if _, live := handles[wid]; live {
			continue
		}
		fused, header, err := st.loadSessionHotFused(wid, false)
		if err != nil || fused == nil || fused.ID != wid {
			continue
		}
		if isChildSession(fused) {
			delete(byID, wid)
			continue
		}
		if walIsResumable(fused, header) {
			if fused.Turn == nil || fused.Turn.Status != "running" {
				fused.Turn = &TurnActivity{StartedAt: header.StartedAt, Status: "running"}
			}
			fused.Status = "running"
		} else if fused.Status == "running" {
			fused.Status = "idle"
			if fused.Turn != nil && (fused.Turn.Status == "running" || fused.Turn.Status == "cancelling") {
				fused.Turn.Status = "cancelled"
			}
			fused.AttentionSeq++
			fused.AttentionKind = "cancelled"
		}
		byID[wid] = sessionListItem(summaryFromMeta(recordMeta(fused)))
	}
	type result struct {
		id   string
		item map[string]any
		err  bool
	}
	results := make(chan result, len(handles))
	for id, h := range handles {
		go func() {
			reply := make(chan any, 1)
			v, ok := replyWithTimeout(h.inbox, Envelope{Payload: readReqMsg{What: "summary", Reply: reply}, Reply: reply})
			if r, valid := v.(readResult); ok && valid {
				item, valid := r.Payload.(map[string]any)
				results <- result{id, item, !valid}
				return
			}
			results <- result{id: id, err: true}
		}()
	}
	for range handles {
		r := <-results
		if r.err {
			return nil, fmt.Errorf("session %s is busy; retry mirror pull", r.id)
		}
		if kind, _ := r.item["kind"].(string); isChildSessionKind(kind) {
			delete(byID, r.id)
			continue
		}
		byID[r.id] = r.item
	}
	out := make([]map[string]any, 0, len(byID))
	for id, item := range byID {
		if s.subagents != nil {
			if rollup := s.subagents.RollupForParent(id); rollup != nil {
				item["subagentCount"] = rollup
			}
		}
		if s.swarms != nil {
			if rollup := s.swarms.RollupForCoordinator(id); rollup != nil {
				item["swarmSummary"] = rollup
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *sessionSupervisor) isDeleted(id string) bool {
	if s == nil {
		return false
	}
	if sessionPurged(s.dataDir, id) {
		return true
	}
	s.mu.Lock()
	del := s.deleted[id]
	s.mu.Unlock()
	return del
}

// isChildSessionID reports whether id is a subagent or Swarm worker session
// without blocking on any session actor turn.
func (s *sessionSupervisor) isChildSessionID(id string) bool {
	if s == nil || id == "" {
		return false
	}
	if s.subagents != nil && s.subagents.IsKnownChild(id) {
		return true
	}
	if s.swarms != nil {
		if ref, ok := s.swarms.MemberIdentity(id); ok && ref.Role != swarmRoleCoordinator {
			return true
		}
	}
	if validSessionID(id) {
		if meta, err := s.disk().readMeta(id); err == nil {
			return isChildSessionKind(meta.SessionKind)
		}
	}
	return false
}

// purge fences cold loads before stopping the owner. No recovery worker is
// started merely to delete a cold session, and no late writer can resurrect it.
func (s *sessionSupervisor) purge(id string) error {
	if !validSessionID(id) {
		return fmt.Errorf("invalid session id")
	}
	s.mu.Lock()
	s.deleted[id] = true
	s.mu.Unlock()
	// The fence only guards THIS purge: once it ends (files gone on
	// success, session still alive on error) the marker must not linger —
	// it would block a legitimately surviving session forever and grow
	// the map without bound.
	defer func() {
		s.mu.Lock()
		delete(s.deleted, id)
		s.mu.Unlock()
	}()
	// Wait for an in-progress cold load to observe the deletion fence.
	s.flights.do(id, func() spawnResult { return spawnResult{Error: "deleted"} })
	s.mu.Lock()
	ent := s.resident[id]
	s.mu.Unlock()
	if ent != nil {
		select {
		case ent.handle.control <- shutdownMsg{}:
		case <-ent.handle.done:
		case <-time.After(replyTimeout):
			return fmt.Errorf("session is busy; deletion was not completed")
		}
		select {
		case <-ent.handle.done:
		case <-time.After(5 * time.Second):
			return fmt.Errorf("session shutdown timed out; deletion was not completed")
		}
	}
	st := s.disk()
	// Tombstone (audit bug 77): set BEFORE removing disk files and search
	// index entries so concurrent migrators, agers, writers, and off-lane
	// cold search indexers are fenced and cannot resurrect the deleted session.
	markSessionPurged(s.dataDir, id)
	if err := st.v2.PurgeSession(st.rootDir(), id); err != nil {
		return err
	}
	clearSessionDebug(id)
	purgeSessionFromSearch(s.dataDir, s.searchRef(), id)
	if s.onPurge != nil {
		s.onPurge(id)
	}
	// The purged session's background bookkeeping dies with it (Bug 20):
	// bg/<job>.pid.json and bg/<job>.notice.json would otherwise leak as
	// orphan files and get re-delivered to a session that no longer exists.
	if s.bg != nil {
		s.bg.PurgeSessionBookkeeping(id)
	}
	s.mu.Lock()
	delete(s.resident, id)
	delete(s.epochs, id)
	s.mu.Unlock()
	return nil
}

// The first watchdog round gets the boot grace; stale rounds cannot make the
// external monitor mistake a wedged session supervisor for a healthy worker.
func (s *sessionSupervisor) watchdogHealthy() bool {
	at := s.watchdogAt.Load()
	return !s.unresponsive.Load() && (at != 0 && time.Since(time.UnixMilli(at)) < workerHealthDeadline/2)
}
