package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

const (
	maxSubagentDepth               = 2
	subagentMaxRecentSteps         = 5
	subagentCompactionSummaryRunes = 800
	subagentCompactionErrorRunes   = 400
	subagentOutboxRetryEvery       = 2 * time.Second
	subagentHeartbeatEvery         = 5 * time.Second
	subagentCompactionMaxOld       = 10
)

// subagentOutboxEntry is a durable completion or mid-turn message notice queued
// for a parent session under <root>/brain/<parentID>/subagent_outbox.json until acknowledged.
type subagentOutboxEntry struct {
	ID               string `json:"id"`
	Kind             string `json:"kind,omitempty"` // "" | "result" | "message"
	ChildSessionID   string `json:"childSessionId"`
	ParentSessionID  string `json:"parentSessionId"`
	Role             string `json:"role"`
	Agent            string `json:"agent"`
	WorkspaceMode    string `json:"workspaceMode,omitempty"`
	WorkspacePath    string `json:"workspacePath,omitempty"`
	Status           string `json:"status"` // "running" | "done" | "error" | "cancelled"
	Summary          string `json:"summary,omitempty"`
	Error            string `json:"error,omitempty"`
	AlreadyDelivered bool   `json:"alreadyDelivered,omitempty"`
	CreatedAt        int64  `json:"createdAt"`
	Attempts         int    `json:"attempts,omitempty"`
}

// subagentRecord is the supervisor-owned mutable entry for one child session.
type subagentRecord struct {
	info               SubagentInfo
	sourceCWD          string
	agentProfile       string
	forceReadOnly      bool
	killed             bool
	pendingSummary     string
	sentMessagesInTurn []string
	suppressNotice     bool
	quiesceGen         int
	quiesceStop        chan struct{}
}

// subagentReadSnapshot is an immutable projection published atomically for
// lock-free reads by mirrorSummaries, session_data hydration, and compaction.
type subagentReadSnapshot struct {
	byChild         map[string]SubagentInfo
	directByParent  map[string][]SubagentInfo
	subtreeByRoot   map[string][]SubagentInfo
	rollupsByParent map[string]*SubagentRollup
	killed          map[string]bool
	sourceCWD       map[string]string
}

// ---- supervisor mailbox messages ----

type subagentRegisterMsg struct {
	Rec   *subagentRecord
	Reply chan error
}

type subagentTurnStartMsg struct {
	ChildID string
}

type subagentToolStartMsg struct {
	ChildID string
	Tool    string
	Summary string
}

type subagentToolResultMsg struct {
	ChildID string
	Tool    string
	IsError bool
}

type subagentApprovalStateMsg struct {
	ChildID string
	Pending bool
}

type subagentModelChangedMsg struct {
	ChildID string
	Model   string
}

type subagentTurnFinishMsg struct {
	ChildID        string
	Status         string // "done" | "error" | "cancelled"
	Summary        string
	Error          string
	SuppressNotice bool
}

type subagentChildMessageMsg struct {
	ChildID string
	Message string
	Reply   chan error
}

type subagentQuiesceResultMsg struct {
	ChildID      string
	Gen          int
	HasRunningBg bool
}

type subagentMarkKilledMsg struct {
	ChildID        string
	SuppressNotice bool
	Reply          chan subagentKillMeta
}

type subagentKillMeta struct {
	Found         bool
	SessionID     string
	ParentID      string
	WorkspaceMode string
	WorkspacePath string
	SourceCWD     string
	Descendants   []subagentKillMeta
}

type subagentOutboxAckMsg struct {
	ParentID string
	NoticeID string
}

type subagentOutboxDrainDoneMsg struct {
	ParentID string
	CancelCh chan struct{}
}

type subagentDropParentOutboxMsg struct {
	ParentID string
	Reply    chan struct{}
}

type subagentParentStoppingMsg struct {
	ParentID string
	Reply    chan []subagentKillMeta
}

type subagentParentPurgedMsg struct {
	ParentID string
	Reply    chan struct{}
}

type subagentChildRemovedMsg struct {
	ChildID string
}

type subagentAwaitAddMsg struct {
	ParentID string
	ChildIDs map[string]bool // nil/empty = all direct children of ParentID
	WaitFor  string          // "all" | "any"
	Ch       chan struct{}
}

type subagentAwaitRemoveMsg struct {
	Ch chan struct{}
}

type subagentPingMsg struct {
	Reply chan any
}

type subagentAwaiter struct {
	parentID string
	childIDs map[string]bool
	waitFor  string
	ch       chan struct{}
}

// subagentSupervisor owns the lifecycle, status projection, quiescence holding,
// and durable parent outbox for all Phase-1 subagent sessions.
type subagentSupervisor struct {
	dataDir  string
	cfg      *configCell
	sessions *sessionSupervisor
	bg       *bgSupervisor
	plugins  *pluginsActor

	emit   func(any)
	notify func(string)
	hostID func() string

	inbox     chan Envelope
	control   chan any
	stopping  chan struct{}
	done      chan struct{}
	bootDone  chan struct{}
	bgMu      sync.Mutex
	bgStopped bool
	bgWG      sync.WaitGroup

	// Actor-owned state (only accessed on run() goroutine).
	children        map[string]*subagentRecord
	outbox          map[string][]*subagentOutboxEntry // parentID -> pending entries (FIFO)
	outboxDraining  map[string]bool                   // parentID -> single sequential drainer active
	outboxDirty     map[string]bool                   // parentID -> new entries queued while draining
	outboxCancel    map[string]chan struct{}          // parentID -> cancel channel for active drainer
	stoppingParents map[string]bool
	awaiters        map[chan struct{}]*subagentAwaiter

	// Lock-free immutable snapshot for readers.
	snap atomic.Pointer[subagentReadSnapshot]
}

func newSubagentSupervisor(dataDir string, cfg *configCell, sessions *sessionSupervisor, bg *bgSupervisor) *subagentSupervisor {
	s := &subagentSupervisor{
		dataDir:         dataDir,
		cfg:             cfg,
		sessions:        sessions,
		bg:              bg,
		inbox:           make(chan Envelope, inboxCap),
		control:         make(chan any, controlCap),
		stopping:        make(chan struct{}),
		done:            make(chan struct{}),
		bootDone:        make(chan struct{}),
		children:        map[string]*subagentRecord{},
		outbox:          map[string][]*subagentOutboxEntry{},
		outboxDraining:  map[string]bool{},
		outboxDirty:     map[string]bool{},
		outboxCancel:    map[string]chan struct{}{},
		stoppingParents: map[string]bool{},
		awaiters:        map[chan struct{}]*subagentAwaiter{},
	}
	s.publishSnapshot()
	return s
}

func (s *subagentSupervisor) host() string {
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

func (s *subagentSupervisor) rootDir() string {
	return newDiskStore(s.dataDir).rootDir()
}

func (s *subagentSupervisor) outboxPath(parentID string) string {
	brain := newDiskStore(s.dataDir).brainDir(parentID)
	if brain == "" {
		return ""
	}
	return filepath.Join(brain, "subagent_outbox.json")
}

func (s *subagentSupervisor) waitBoot() {
	if s == nil || s.bootDone == nil {
		return
	}
	select {
	case <-s.bootDone:
	case <-s.done:
	}
}

func (s *subagentSupervisor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(s.done)
	defer func() {
		for _, rec := range s.children {
			stopQuiesceWatcher(rec)
		}
		for ch := range s.awaiters {
			delete(s.awaiters, ch)
			close(ch)
		}
	}()
	s.boot()
	retry := time.NewTicker(subagentOutboxRetryEvery)
	defer retry.Stop()
	for {
		// Priority drain control lane first (Actor Invariant #4).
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
		case env := <-s.inbox:
			s.handle(env)
		case <-retry.C:
			s.flushAllOutboxes()
		}
	}
}

func (s *subagentSupervisor) startBG(fn func()) bool {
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

func (s *subagentSupervisor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case subagentPingMsg:
		m.Reply <- infraHealth{Alive: true, QueueDepth: len(s.inbox), Jobs: len(s.children)}
	case shutdownMsg:
		s.bgMu.Lock()
		s.bgStopped = true
		select {
		case <-s.stopping:
		default:
			close(s.stopping)
		}
		s.bgMu.Unlock()
		s.bgWG.Wait()
		return true
	}
	return false
}

func (s *subagentSupervisor) boot() {
	if s.bootDone != nil {
		defer close(s.bootDone)
	}
	st := newDiskStore(s.dataDir)
	for _, id := range st.listSessionIDs() {
		meta, err := st.readMeta(id)
		if err != nil || meta.ID != id {
			continue
		}
		if meta.SessionKind != SessionKindSubagent || meta.ParentSessionID == "" {
			continue
		}
		status := "done"
		var startedAt, finishedAt int64
		startedAt = meta.CreatedAt
		if meta.Turn != nil {
			if meta.Turn.StartedAt > 0 {
				startedAt = meta.Turn.StartedAt
			}
			finishedAt = meta.Turn.EndedAt
			switch meta.Turn.Status {
			case "completed":
				status = "done"
			case "error":
				status = "error"
			case "cancelled", "cancelling", "running":
				status = "cancelled"
			}
		} else if meta.Status == "running" {
			status = "cancelled"
		}
		role := meta.AgentName
		if role == "" {
			role = meta.Title
		}
		agent := meta.AgentRole
		if agent == "" {
			agent = "general"
		}
		wsMode := meta.WorkspaceMode
		if wsMode == "" {
			wsMode = WorkspaceModeInherit
		}
		rootID := meta.RootSessionID
		if rootID == "" {
			rootID = meta.ParentSessionID
		}
		depth := meta.Depth
		if depth <= 0 {
			depth = 1
		}
		s.children[id] = &subagentRecord{
			info: SubagentInfo{
				SessionID:       id,
				ParentSessionID: meta.ParentSessionID,
				RootSessionID:   rootID,
				Role:            role,
				Agent:           agent,
				Model:           meta.Model,
				WorkspaceMode:   wsMode,
				WorkspacePath:   meta.CWD,
				Status:          status,
				RecentSteps:     []SubagentStep{},
				StartedAt:       startedAt,
				UpdatedAt:       meta.UpdatedAt,
				FinishedAt:      finishedAt,
				Depth:           depth,
				Killed:          meta.SubagentKilled,
			},
			sourceCWD:     meta.SourceCWD,
			agentProfile:  meta.AgentProfile,
			forceReadOnly: meta.ForceReadOnly || isReadOnlyRoleProfile(meta.AgentRole, meta.AgentProfile, meta.Skills),
			killed:        meta.SubagentKilled,
		}
	}
	s.loadPersistedOutboxes()
	s.publishSnapshot()
	s.flushAllOutboxes()
}

func (s *subagentSupervisor) loadPersistedOutboxes() {
	brainRoot := filepath.Join(s.rootDir(), "brain")
	entries, err := os.ReadDir(brainRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !validSessionID(e.Name()) {
			continue
		}
		parentID := e.Name()
		if sessionPurged(s.dataDir, parentID) {
			_ = os.Remove(filepath.Join(brainRoot, parentID, "subagent_outbox.json"))
			continue
		}
		raw, err := os.ReadFile(filepath.Join(brainRoot, parentID, "subagent_outbox.json"))
		if err != nil || len(raw) == 0 {
			continue
		}
		var list []*subagentOutboxEntry
		if err := json.Unmarshal(raw, &list); err != nil {
			continue
		}
		if len(list) > 0 {
			s.outbox[parentID] = list
		}
	}
}

func (s *subagentSupervisor) persistOutbox(parentID string) {
	p := s.outboxPath(parentID)
	if p == "" {
		return
	}
	list := s.outbox[parentID]
	if len(list) == 0 {
		_ = os.Remove(p)
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	_ = writeAtomicFile(p, data)
}

func (s *subagentSupervisor) handle(env Envelope) {
	switch m := env.Payload.(type) {
	case subagentRegisterMsg:
		if s.stoppingParents[m.Rec.info.ParentSessionID] || s.stoppingParents[m.Rec.info.RootSessionID] ||
			(s.sessions != nil && s.sessions.isDeleted(m.Rec.info.ParentSessionID)) {
			m.Reply <- fmt.Errorf("parent session is being deleted")
			return
		}
		if m.Rec.info.RecentSteps == nil {
			m.Rec.info.RecentSteps = []SubagentStep{}
		}
		s.children[m.Rec.info.SessionID] = m.Rec
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_registered", m.Rec.info)
		s.pingSessions()
		m.Reply <- nil

	case subagentTurnStartMsg:
		rec := s.children[m.ChildID]
		if rec == nil || rec.killed {
			return
		}
		stopQuiesceWatcher(rec)
		rec.quiesceGen++
		rec.info.Status = "running"
		rec.info.FinishedAt = 0
		rec.info.Error = ""
		rec.info.UpdatedAt = time.Now().UnixMilli()
		rec.sentMessagesInTurn = nil
		rec.suppressNotice = false
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)
		s.pingSessions()

	case subagentToolStartMsg:
		rec := s.children[m.ChildID]
		if rec == nil || rec.killed {
			return
		}
		rec.info.CurrentTool = m.Tool
		rec.info.UpdatedAt = time.Now().UnixMilli()
		step := SubagentStep{Tool: m.Tool, Summary: m.Summary, Status: "running"}
		rec.info.RecentSteps = append(rec.info.RecentSteps, step)
		if len(rec.info.RecentSteps) > subagentMaxRecentSteps {
			rec.info.RecentSteps = append([]SubagentStep(nil), rec.info.RecentSteps[len(rec.info.RecentSteps)-subagentMaxRecentSteps:]...)
		}
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)

	case subagentToolResultMsg:
		rec := s.children[m.ChildID]
		if rec == nil || rec.killed {
			return
		}
		stepStatus := "done"
		if m.IsError {
			stepStatus = "error"
		}
		for i := len(rec.info.RecentSteps) - 1; i >= 0; i-- {
			if rec.info.RecentSteps[i].Tool == m.Tool && rec.info.RecentSteps[i].Status == "running" {
				rec.info.RecentSteps[i].Status = stepStatus
				break
			}
		}
		if rec.info.CurrentTool == m.Tool {
			rec.info.CurrentTool = ""
		}
		rec.info.UpdatedAt = time.Now().UnixMilli()
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)

	case subagentApprovalStateMsg:
		rec := s.children[m.ChildID]
		if rec == nil || rec.killed {
			return
		}
		if rec.info.HasPendingApproval == m.Pending {
			return
		}
		rec.info.HasPendingApproval = m.Pending
		rec.info.UpdatedAt = time.Now().UnixMilli()
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)
		s.pingSessions()

	case subagentModelChangedMsg:
		rec := s.children[m.ChildID]
		if rec == nil || rec.killed || m.Model == "" || rec.info.Model == m.Model {
			return
		}
		rec.info.Model = m.Model
		rec.info.UpdatedAt = time.Now().UnixMilli()
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)

	case subagentTurnFinishMsg:
		s.onTurnFinish(m)

	case subagentChildMessageMsg:
		rec := s.children[m.ChildID]
		if rec == nil {
			m.Reply <- nil
			return
		}
		if rec.killed {
			m.Reply <- fmt.Errorf("subagent has been killed")
			return
		}
		msg := strings.TrimSpace(m.Message)
		if msg == "" {
			m.Reply <- nil
			return
		}
		parentID := rec.info.ParentSessionID
		if parentID == "" || s.stoppingParents[parentID] || (s.sessions != nil && s.sessions.isDeleted(parentID)) {
			m.Reply <- nil
			return
		}
		now := time.Now().UnixMilli()
		rec.sentMessagesInTurn = append(rec.sentMessagesInTurn, msg)
		rec.info.UpdatedAt = now
		entry := &subagentOutboxEntry{
			ID:              "sam_" + randomID8() + randomID8(),
			Kind:            "message",
			ChildSessionID:  rec.info.SessionID,
			ParentSessionID: parentID,
			Role:            rec.info.Role,
			Agent:           rec.info.Agent,
			WorkspaceMode:   rec.info.WorkspaceMode,
			WorkspacePath:   rec.info.WorkspacePath,
			Status:          rec.info.Status,
			Summary:         msg,
			CreatedAt:       now,
		}
		s.outbox[parentID] = append(s.outbox[parentID], entry)
		s.persistOutbox(parentID)
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)
		s.kickOutboxDrainLocked(parentID)
		m.Reply <- nil

	case subagentQuiesceResultMsg:
		s.onQuiesceResult(m)

	case subagentMarkKilledMsg:
		rec := s.children[m.ChildID]
		if rec == nil {
			m.Reply <- subagentKillMeta{Found: false}
			return
		}
		meta := s.collectSubtreeKillMeta(m.ChildID)
		// Mark target and all descendants cancelled/killed immediately.
		now := time.Now().UnixMilli()
		var mark func(id string, isTarget bool)
		mark = func(id string, isTarget bool) {
			r := s.children[id]
			if r == nil {
				return
			}
			for _, child := range s.children {
				if child.info.ParentSessionID == id {
					mark(child.info.SessionID, false)
				}
			}
			stopQuiesceWatcher(r)
			r.quiesceGen++
			r.killed = true
			r.info.Killed = true
			r.info.CurrentTool = ""
			r.info.HasPendingApproval = false
			if r.info.Status == "running" || r.info.Status == "waiting" {
				r.info.Status = "cancelled"
				r.info.FinishedAt = now
			}
			r.info.UpdatedAt = now
			if isTarget && !m.SuppressNotice {
				s.enqueueOutbox(r, false)
			}
			s.emitSubagentEvent("subagent_finished", r.info)
		}
		mark(m.ChildID, true)
		s.publishSnapshot()
		s.pingSessions()
		s.checkAwaiters()
		m.Reply <- meta

	case subagentOutboxAckMsg:
		list := s.outbox[m.ParentID]
		if len(list) == 0 {
			return
		}
		kept := list[:0]
		for _, e := range list {
			if e.ID != m.NoticeID {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(s.outbox, m.ParentID)
		} else {
			s.outbox[m.ParentID] = kept
		}
		s.persistOutbox(m.ParentID)

	case subagentOutboxDrainDoneMsg:
		if s.outboxCancel[m.ParentID] == m.CancelCh {
			delete(s.outboxCancel, m.ParentID)
		}
		delete(s.outboxDraining, m.ParentID)
		dirty := s.outboxDirty[m.ParentID]
		delete(s.outboxDirty, m.ParentID)
		if dirty && len(s.outbox[m.ParentID]) > 0 && !s.stoppingParents[m.ParentID] {
			s.kickOutboxDrainLocked(m.ParentID)
		}

	case subagentDropParentOutboxMsg:
		if ch := s.outboxCancel[m.ParentID]; ch != nil {
			close(ch)
			delete(s.outboxCancel, m.ParentID)
		}
		delete(s.outbox, m.ParentID)
		delete(s.outboxDirty, m.ParentID)
		s.persistOutbox(m.ParentID)
		if m.Reply != nil {
			close(m.Reply)
		}

	case subagentParentStoppingMsg:
		s.stoppingParents[m.ParentID] = true
		if ch := s.outboxCancel[m.ParentID]; ch != nil {
			close(ch)
			delete(s.outboxCancel, m.ParentID)
		}
		delete(s.outbox, m.ParentID)
		delete(s.outboxDirty, m.ParentID)
		s.persistOutbox(m.ParentID)
		// BFS all descendants (direct children + grandchildren).
		var out []subagentKillMeta
		queue := []string{m.ParentID}
		visited := map[string]bool{m.ParentID: true}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for cid, rec := range s.children {
				if rec.info.ParentSessionID == cur && !visited[cid] {
					visited[cid] = true
					s.stoppingParents[cid] = true
					delete(s.outbox, cid)
					delete(s.outboxDirty, cid)
					s.persistOutbox(cid)
					stopQuiesceWatcher(rec)
					rec.quiesceGen++
					rec.killed = true
					rec.info.Killed = true
					rec.suppressNotice = true
					out = append(out, subagentKillMeta{
						Found:         true,
						ParentID:      rec.info.ParentSessionID,
						WorkspaceMode: rec.info.WorkspaceMode,
						WorkspacePath: rec.info.WorkspacePath,
						SourceCWD:     rec.sourceCWD,
					})
					// Attach child SessionID in Descendants[0].ParentID? No: add SessionID field!
					out[len(out)-1].SessionID = cid
					queue = append(queue, cid)
				}
			}
		}
		// Reverse so deepest descendants appear first (safe bottom-up teardown).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		m.Reply <- out

	case subagentParentPurgedMsg:
		delete(s.stoppingParents, m.ParentID)
		s.publishSnapshot()
		if m.Reply != nil {
			close(m.Reply)
		}

	case subagentChildRemovedMsg:
		if rec := s.children[m.ChildID]; rec != nil {
			stopQuiesceWatcher(rec)
			delete(s.children, m.ChildID)
		}
		delete(s.stoppingParents, m.ChildID)
		delete(s.outbox, m.ChildID)
		delete(s.outboxDirty, m.ChildID)
		s.publishSnapshot()
		s.pingSessions()
		s.checkAwaiters()

	case subagentAwaitAddMsg:
		w := &subagentAwaiter{
			parentID: m.ParentID,
			childIDs: m.ChildIDs,
			waitFor:  m.WaitFor,
			ch:       m.Ch,
		}
		if s.awaiterSatisfied(w) {
			close(m.Ch)
			return
		}
		s.awaiters[m.Ch] = w

	case subagentAwaitRemoveMsg:
		if _, ok := s.awaiters[m.Ch]; ok {
			delete(s.awaiters, m.Ch)
			close(m.Ch)
		}
	}
}

func stopQuiesceWatcher(rec *subagentRecord) {
	if rec != nil && rec.quiesceStop != nil {
		close(rec.quiesceStop)
		rec.quiesceStop = nil
	}
}

func (s *subagentSupervisor) hasActiveChildren(parentID string) bool {
	for _, rec := range s.children {
		if rec.info.ParentSessionID == parentID && (rec.info.Status == "running" || rec.info.Status == "waiting") {
			return true
		}
	}
	return false
}

func (s *subagentSupervisor) onTurnFinish(m subagentTurnFinishMsg) {
	rec := s.children[m.ChildID]
	if rec == nil || rec.killed {
		return
	}
	// Guard against overwriting an already-terminal subagent (done/error/cancelled)
	// with a racing cancel or duplicate turn-finish notice.
	if rec.info.Status != "running" && rec.info.Status != "waiting" && !rec.info.HasPendingApproval {
		return
	}
	rec.info.CurrentTool = ""
	rec.info.HasPendingApproval = false

	// Failed or cancelled children settle IMMEDIATELY (no quiescence holding).
	if m.Status == "error" || m.Status == "cancelled" {
		stopQuiesceWatcher(rec)
		rec.quiesceGen++
		s.finalizeChild(rec, m.Status, m.Summary, m.Error, m.SuppressNotice)
		return
	}

	// Succeeded child: check subtree quiescence (running grandchildren or running
	// non-daemon bgSup jobs belonging to this child).
	stopQuiesceWatcher(rec)
	rec.quiesceGen++
	gen := rec.quiesceGen
	rec.pendingSummary = m.Summary
	rec.suppressNotice = m.SuppressNotice

	hasGrandchildren := s.hasActiveChildren(rec.info.SessionID)
	if !hasGrandchildren && s.bg == nil {
		s.finalizeChild(rec, "done", m.Summary, "", m.SuppressNotice)
		return
	}
	if hasGrandchildren {
		rec.info.Status = "waiting"
		rec.info.UpdatedAt = time.Now().UnixMilli()
		s.publishSnapshot()
		s.emitSubagentEvent("subagent_update", rec.info)
		s.pingSessions()
	}
	if s.bg != nil {
		stopCh := make(chan struct{})
		rec.quiesceStop = stopCh
		go s.watchChildBgQuiescence(rec.info.SessionID, gen, stopCh)
	}
}

func (s *subagentSupervisor) onQuiesceResult(m subagentQuiesceResultMsg) {
	rec := s.children[m.ChildID]
	if rec == nil || rec.killed || rec.quiesceGen != m.Gen {
		return
	}
	if m.HasRunningBg || s.hasActiveChildren(rec.info.SessionID) {
		if rec.info.Status != "waiting" {
			rec.info.Status = "waiting"
			rec.info.CurrentTool = ""
			rec.info.UpdatedAt = time.Now().UnixMilli()
			s.publishSnapshot()
			s.emitSubagentEvent("subagent_update", rec.info)
			s.pingSessions()
		}
		return
	}
	stopQuiesceWatcher(rec)
	s.finalizeChild(rec, "done", rec.pendingSummary, "", rec.suppressNotice)
}

func (s *subagentSupervisor) recheckWaitingParent(parentID string) {
	rec := s.children[parentID]
	if rec == nil || rec.killed || rec.info.Status != "waiting" {
		return
	}
	if s.hasActiveChildren(parentID) {
		return
	}
	gen := rec.quiesceGen
	if s.bg == nil {
		stopQuiesceWatcher(rec)
		s.finalizeChild(rec, "done", rec.pendingSummary, "", rec.suppressNotice)
		return
	}
	stopQuiesceWatcher(rec)
	stopCh := make(chan struct{})
	rec.quiesceStop = stopCh
	go s.watchChildBgQuiescence(parentID, gen, stopCh)
}

func (s *subagentSupervisor) queryRunningBgJobs(sessionID string) []string {
	if s.bg == nil {
		return nil
	}
	reply := make(chan any, 1)
	select {
	case s.bg.inbox <- Envelope{Payload: bgJobsOfMsg{SessionID: sessionID, Reply: reply}}:
	case <-time.After(replyTimeout):
		return nil
	}
	select {
	case r := <-reply:
		if ids, ok := r.([]string); ok {
			return ids
		}
	case <-time.After(replyTimeout):
	}
	return nil
}

// watchChildBgQuiescence checks whether childID has active bgSup jobs. If none,
// reports quiescent immediately; if running jobs exist, reports HasRunningBg=true
// and subscribes to bgSup finish notifications until all jobs finish.
func (s *subagentSupervisor) watchChildBgQuiescence(childID string, gen int, stopCh <-chan struct{}) {
	sendResult := func(hasBg bool) {
		select {
		case s.inbox <- Envelope{Payload: subagentQuiesceResultMsg{
			ChildID:      childID,
			Gen:          gen,
			HasRunningBg: hasBg,
		}}:
		case <-s.done:
		case <-stopCh:
		}
	}

	if len(s.queryRunningBgJobs(childID)) == 0 {
		sendResult(false)
		return
	}
	sendResult(true)

	for {
		// Subscribe BEFORE re-checking bgJobsOfMsg to close the finish race window.
		subDone := make(chan struct{})
		subReply := make(chan any, 1)
		select {
		case s.bg.inbox <- Envelope{Payload: bgSubscribeMsg{SessionID: childID, Done: subDone, Reply: subReply}}:
		case <-stopCh:
			close(subDone)
			return
		case <-s.done:
			close(subDone)
			return
		case <-time.After(replyTimeout):
			close(subDone)
			time.Sleep(250 * time.Millisecond)
			continue
		}
		var wake <-chan struct{}
		select {
		case r := <-subReply:
			if ch, ok := r.(chan struct{}); ok {
				wake = ch
			}
		case <-stopCh:
			close(subDone)
			return
		case <-s.done:
			close(subDone)
			return
		case <-time.After(replyTimeout):
			close(subDone)
			continue
		}

		if len(s.queryRunningBgJobs(childID)) == 0 {
			close(subDone)
			// Brief yield so a bg completion wake-up turn on childID can claim
			// subagentTurnStartMsg (incrementing quiesceGen) before we finalize.
			select {
			case <-time.After(35 * time.Millisecond):
			case <-stopCh:
				return
			case <-s.done:
				return
			}
			sendResult(false)
			return
		}

		select {
		case <-wake:
			close(subDone)
		case <-stopCh:
			close(subDone)
			return
		case <-s.done:
			close(subDone)
			return
		case <-time.After(5 * time.Second):
			close(subDone)
		}
	}
}

func (s *subagentSupervisor) finalizeChild(rec *subagentRecord, status, summary, errMsg string, suppressNotice bool) {
	now := time.Now().UnixMilli()
	trimmedSummary := strings.TrimSpace(summary)
	alreadyDelivered := false
	if trimmedSummary != "" && len(rec.sentMessagesInTurn) > 0 {
		lastSent := rec.sentMessagesInTurn[len(rec.sentMessagesInTurn)-1]
		joinedSent := strings.Join(rec.sentMessagesInTurn, "\n\n")
		alreadyDelivered = trimmedSummary == lastSent || trimmedSummary == joinedSent
	}
	rec.info.Status = status
	rec.info.CurrentTool = ""
	rec.info.HasPendingApproval = false
	rec.info.Summary = trimmedSummary
	rec.info.Error = strings.TrimSpace(errMsg)
	rec.info.UpdatedAt = now
	rec.info.FinishedAt = now
	rec.pendingSummary = ""
	rec.sentMessagesInTurn = nil

	s.publishSnapshot()
	s.emitSubagentEvent("subagent_finished", rec.info)
	s.pingSessions()
	s.checkAwaiters()

	if !suppressNotice && !s.stoppingParents[rec.info.ParentSessionID] {
		s.enqueueOutbox(rec, alreadyDelivered)
	}

	// If parent itself is a waiting depth-1 subagent, recheck its quiescence.
	if parent := s.children[rec.info.ParentSessionID]; parent != nil && parent.info.Status == "waiting" {
		s.recheckWaitingParent(parent.info.SessionID)
	}
}

func (s *subagentSupervisor) enqueueOutbox(rec *subagentRecord, alreadyDelivered bool) {
	if rec == nil || rec.info.ParentSessionID == "" {
		return
	}
	parentID := rec.info.ParentSessionID
	if s.stoppingParents[parentID] || (s.sessions != nil && s.sessions.isDeleted(parentID)) {
		return
	}
	entry := &subagentOutboxEntry{
		ID:               "san_" + randomID8() + randomID8(),
		Kind:             "result",
		ChildSessionID:   rec.info.SessionID,
		ParentSessionID:  parentID,
		Role:             rec.info.Role,
		Agent:            rec.info.Agent,
		WorkspaceMode:    rec.info.WorkspaceMode,
		WorkspacePath:    rec.info.WorkspacePath,
		Status:           rec.info.Status,
		Summary:          rec.info.Summary,
		Error:            rec.info.Error,
		AlreadyDelivered: alreadyDelivered,
		CreatedAt:        time.Now().UnixMilli(),
	}
	s.outbox[parentID] = append(s.outbox[parentID], entry)
	s.persistOutbox(parentID)
	s.kickOutboxDrainLocked(parentID)
}

func (s *subagentSupervisor) flushAllOutboxes() {
	for parentID, list := range s.outbox {
		if s.stoppingParents[parentID] || (s.sessions != nil && s.sessions.isDeleted(parentID)) {
			delete(s.outbox, parentID)
			delete(s.outboxDirty, parentID)
			s.persistOutbox(parentID)
			continue
		}
		if len(list) == 0 {
			continue
		}
		for _, e := range list {
			e.Attempts++
		}
		s.kickOutboxDrainLocked(parentID)
	}
}

// kickOutboxDrainLocked ensures at most one sequential drainer goroutine runs
// per parentID so <subagent_message> and <subagent_result> notices always reach
// the parent sessionActor's FIFO inbox in strict enqueue order.
func (s *subagentSupervisor) kickOutboxDrainLocked(parentID string) {
	list := s.outbox[parentID]
	if len(list) == 0 || s.stoppingParents[parentID] {
		return
	}
	if s.outboxDraining[parentID] {
		s.outboxDirty[parentID] = true
		return
	}
	s.outboxDraining[parentID] = true
	cancelCh := make(chan struct{})
	s.outboxCancel[parentID] = cancelCh
	batch := make([]subagentOutboxEntry, len(list))
	for i, e := range list {
		batch[i] = *e
	}
	pid := parentID
	items := batch
	cch := cancelCh
	if !s.startBG(func() {
		defer func() {
			select {
			case s.inbox <- Envelope{Payload: subagentOutboxDrainDoneMsg{ParentID: pid, CancelCh: cch}}:
			case <-s.stopping:
			case <-s.done:
			}
		}()
		for _, item := range items {
			select {
			case <-cch:
				return
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			if !s.deliverOutboxEntry(item, cch) {
				// Preserve strict FIFO ordering: stop draining this parent
				// batch on transient delivery failure and let the retry ticker
				// re-attempt from the undelivered head entry.
				return
			}
		}
	}) {
		s.outboxDraining[parentID] = false
		delete(s.outboxCancel, parentID)
	}
}

func (s *subagentSupervisor) deliverOutboxEntry(e subagentOutboxEntry, cancelCh <-chan struct{}) bool {
	select {
	case <-cancelCh:
		return false
	case <-s.stopping:
		return false
	case <-s.done:
		return false
	default:
	}
	if s.sessions == nil || s.sessions.isDeleted(e.ParentSessionID) {
		s.AckOutbox(e.ParentSessionID, e.ID)
		return true
	}
	res := s.sessions.route(e.ParentSessionID, false)
	if res.Error != "" {
		// Parent deleted/unavailable: retire notice so we never resurrect it.
		if res.Error == "session unavailable" || res.Error == "deleted" || strings.Contains(res.Error, "no such file") || os.IsNotExist(fmt.Errorf("%s", res.Error)) {
			if s.sessions.isDeleted(e.ParentSessionID) {
				s.AckOutbox(e.ParentSessionID, e.ID)
				return true
			}
		}
		return false
	}
	msg := subagentNoticeMsg{
		NoticeID:       e.ID,
		ChildSessionID: e.ChildSessionID,
		Role:           e.Role,
		Agent:          e.Agent,
		Status:         e.Status,
		Text:           formatSubagentDeliveryText(e),
	}
	select {
	case <-cancelCh:
		return false
	case res.Inbox <- Envelope{SessionID: e.ParentSessionID, Payload: msg}:
		return true
	case <-s.stopping:
		return false
	case <-s.done:
		return false
	case <-time.After(replyTimeout):
		return false
	}
}

func formatSubagentDeliveryText(e subagentOutboxEntry) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	if e.Kind == "message" {
		fmt.Fprintf(&b, "<subagent_message sessionId=%q role=%q agent=%q status=%q",
			e.ChildSessionID, e.Role, e.Agent, e.Status)
		if e.WorkspaceMode != "" && e.WorkspaceMode != WorkspaceModeInherit {
			fmt.Fprintf(&b, " workspaceMode=%q workspacePath=%q", e.WorkspaceMode, e.WorkspacePath)
		}
		b.WriteString(">\n")
		b.WriteString(e.Summary)
		b.WriteString("\n</subagent_message>\n")
		fmt.Fprintf(&b, "This subagent sent you a message while working. Reply with send_message if needed, or inspect its full transcript with manage_subagents({ action: \"transcript\", sessionIds: [%q] }). If you finish this turn while this or other subagents are still running, conclude via finish_entire_request with a concise 1-paragraph progress update explaining to the user what changed and what is still running.\n", e.ChildSessionID)
		b.WriteString("</system-reminder>")
		return b.String()
	}
	fmt.Fprintf(&b, "<subagent_result sessionId=%q role=%q agent=%q status=%q",
		e.ChildSessionID, e.Role, e.Agent, e.Status)
	if e.WorkspaceMode != "" && e.WorkspaceMode != WorkspaceModeInherit {
		fmt.Fprintf(&b, " workspaceMode=%q workspacePath=%q", e.WorkspaceMode, e.WorkspacePath)
	}
	b.WriteString(">\n")
	if e.Error != "" {
		fmt.Fprintf(&b, "Error: %s\n", e.Error)
	}
	if e.AlreadyDelivered && e.Error == "" {
		fmt.Fprintf(&b, "Subagent finished with status %q (its complete reply was already delivered above via <subagent_message>).\n", e.Status)
	} else if e.Summary != "" {
		b.WriteString(e.Summary)
		b.WriteString("\n")
	} else if e.Error == "" {
		fmt.Fprintf(&b, "Subagent finished with status %q.\n", e.Status)
	}
	b.WriteString("</subagent_result>\n")
	fmt.Fprintf(&b, "Integrate this subagent's result into your work, send a follow-up with send_message, or inspect its full transcript with manage_subagents({ action: \"transcript\", sessionIds: [%q] }) if needed. If you dispatch follow-up subagents or other subagents are still running when you finish this turn, conclude via finish_entire_request with a concise 1-paragraph progress update explaining to the user what completed and what is still running.\n", e.ChildSessionID)
	b.WriteString("</system-reminder>")
	return b.String()
}

func (s *subagentSupervisor) emitSubagentEvent(evType string, info SubagentInfo) {
	if s.emit == nil {
		return
	}
	cp := cloneSubagentInfo(info)
	s.emit(map[string]any{
		"type":      evType,
		"hostId":    s.host(),
		"sessionId": info.ParentSessionID,
		"subagent":  cp,
	})
	if info.RootSessionID != "" && info.RootSessionID != info.ParentSessionID {
		s.emit(map[string]any{
			"type":      evType,
			"hostId":    s.host(),
			"sessionId": info.RootSessionID,
			"subagent":  cloneSubagentInfo(info),
		})
	}
}

func (s *subagentSupervisor) pingSessions() {
	if s.notify != nil {
		s.notify("sessions")
	}
}

func cloneSubagentInfo(in SubagentInfo) SubagentInfo {
	cp := in
	if len(in.RecentSteps) > 0 {
		cp.RecentSteps = append([]SubagentStep(nil), in.RecentSteps...)
	} else {
		cp.RecentSteps = []SubagentStep{}
	}
	return cp
}

func (s *subagentSupervisor) publishSnapshot() {
	byChild := make(map[string]SubagentInfo, len(s.children))
	direct := map[string][]SubagentInfo{}
	subtree := map[string][]SubagentInfo{}
	rollups := map[string]*SubagentRollup{}
	killed := map[string]bool{}
	srcCWDs := map[string]string{}

	for id, rec := range s.children {
		cp := cloneSubagentInfo(rec.info)
		byChild[id] = cp
		if rec.killed {
			killed[id] = true
		}
		srcCWDs[id] = rec.sourceCWD

		pid := cp.ParentSessionID
		direct[pid] = append(direct[pid], cp)

		rid := cp.RootSessionID
		if rid == "" {
			rid = pid
		}
		subtree[rid] = append(subtree[rid], cp)
		if pid != rid {
			// Also include direct children when inspecting a depth-1 parent.
			subtree[pid] = append(subtree[pid], cp)
		}

		// Roll up counts to root (and direct parent if different).
		addRollup := func(owner string) {
			if owner == "" {
				return
			}
			r := rollups[owner]
			if r == nil {
				r = &SubagentRollup{}
				rollups[owner] = r
			}
			r.Total++
			if cp.Status == "running" || cp.Status == "waiting" {
				r.Running++
			}
			if cp.HasPendingApproval {
				r.NeedsYou++
			}
		}
		addRollup(rid)
		if pid != rid {
			addRollup(pid)
		}
	}

	sortInfos := func(list []SubagentInfo) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].StartedAt != list[j].StartedAt {
				return list[i].StartedAt < list[j].StartedAt
			}
			return list[i].SessionID < list[j].SessionID
		})
	}
	for k := range direct {
		sortInfos(direct[k])
	}
	for k := range subtree {
		sortInfos(subtree[k])
	}

	s.snap.Store(&subagentReadSnapshot{
		byChild:         byChild,
		directByParent:  direct,
		subtreeByRoot:   subtree,
		rollupsByParent: rollups,
		killed:          killed,
		sourceCWD:       srcCWDs,
	})
}

func (s *subagentSupervisor) snapshot() *subagentReadSnapshot {
	if s == nil {
		return nil
	}
	return s.snap.Load()
}

func (s *subagentSupervisor) awaiterSatisfied(w *subagentAwaiter) bool {
	var targets []*subagentRecord
	for id, rec := range s.children {
		if rec.info.ParentSessionID != w.parentID {
			continue
		}
		if len(w.childIDs) > 0 && !w.childIDs[id] {
			continue
		}
		targets = append(targets, rec)
	}
	if len(targets) == 0 {
		return true
	}
	if w.waitFor == "any" {
		for _, rec := range targets {
			if isTerminalSubagentStatus(rec.info.Status) {
				return true
			}
		}
		return false
	}
	for _, rec := range targets {
		if !isTerminalSubagentStatus(rec.info.Status) {
			return false
		}
	}
	return true
}

func (s *subagentSupervisor) checkAwaiters() {
	for ch, w := range s.awaiters {
		if s.awaiterSatisfied(w) {
			delete(s.awaiters, ch)
			close(ch)
		}
	}
}

func isTerminalSubagentStatus(status string) bool {
	return status == "done" || status == "error" || status == "cancelled"
}

func (s *subagentSupervisor) collectSubtreeKillMeta(id string) subagentKillMeta {
	rec := s.children[id]
	if rec == nil {
		return subagentKillMeta{}
	}
	out := subagentKillMeta{
		Found:         true,
		SessionID:     rec.info.SessionID,
		ParentID:      rec.info.ParentSessionID,
		WorkspaceMode: rec.info.WorkspaceMode,
		WorkspacePath: rec.info.WorkspacePath,
		SourceCWD:     rec.sourceCWD,
	}
	for cid, child := range s.children {
		if child.info.ParentSessionID == id {
			out.Descendants = append(out.Descendants, s.collectSubtreeKillMeta(cid))
		}
	}
	return out
}

// ---- Public lock-free read APIs ----

// IsKnownChild reports lock-free whether childID is a tracked subagent session.
func (s *subagentSupervisor) IsKnownChild(childID string) bool {
	if s == nil || childID == "" {
		return false
	}
	snap := s.snapshot()
	if snap == nil {
		return false
	}
	_, ok := snap.byChild[childID]
	return ok
}

// SubagentsForSession returns all subagent cards belonging to sessionID
// (direct children + any nested grandchildren under that root) for session_data hydration.
func (s *subagentSupervisor) SubagentsForSession(sessionID string) []SubagentInfo {
	snap := s.snapshot()
	if snap == nil || sessionID == "" {
		return nil
	}
	list := snap.subtreeByRoot[sessionID]
	if len(list) == 0 {
		return nil
	}
	out := make([]SubagentInfo, len(list))
	for i, item := range list {
		out[i] = cloneSubagentInfo(item)
	}
	return out
}

// DirectChildren returns direct children of parentID.
func (s *subagentSupervisor) DirectChildren(parentID string) []SubagentInfo {
	snap := s.snapshot()
	if snap == nil || parentID == "" {
		return nil
	}
	list := snap.directByParent[parentID]
	if len(list) == 0 {
		return nil
	}
	out := make([]SubagentInfo, len(list))
	for i, item := range list {
		out[i] = cloneSubagentInfo(item)
	}
	return out
}

// IsKilled reports lock-free whether childID has been permanently killed.
func (s *subagentSupervisor) IsKilled(childID string) bool {
	if s == nil || childID == "" {
		return false
	}
	snap := s.snapshot()
	if snap == nil {
		return false
	}
	return snap.killed[childID]
}

// RollupForParent returns a copy of the parent's SubagentRollup, or nil if it has no children.
func (s *subagentSupervisor) RollupForParent(parentID string) *SubagentRollup {
	snap := s.snapshot()
	if snap == nil || parentID == "" {
		return nil
	}
	r := snap.rollupsByParent[parentID]
	if r == nil || r.Total == 0 {
		return nil
	}
	cp := *r
	return &cp
}

// FormatCompactionSnapshot renders a compact <subagents> block containing all
// active children plus up to 10 most recent finished direct children of parentID.
func (s *subagentSupervisor) FormatCompactionSnapshot(parentID string) string {
	children := s.DirectChildren(parentID)
	if len(children) == 0 {
		return ""
	}
	var active, idle []SubagentInfo
	for _, c := range children {
		if c.Status == "running" || c.Status == "waiting" {
			active = append(active, c)
		} else {
			idle = append(idle, c)
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].UpdatedAt > idle[j].UpdatedAt })
	if len(idle) > subagentCompactionMaxOld {
		idle = idle[:subagentCompactionMaxOld]
	}
	var b strings.Builder
	b.WriteString("<subagents>\n")
	writeEntry := func(c SubagentInfo) {
		fmt.Fprintf(&b, "- sessionId=%s role=%q agent=%s status=%s workspace=%s",
			c.SessionID, c.Role, c.Agent, c.Status, c.WorkspaceMode)
		if c.WorkspaceMode != WorkspaceModeInherit && c.WorkspacePath != "" {
			fmt.Fprintf(&b, " path=%q", c.WorkspacePath)
		}
		if c.HasPendingApproval {
			b.WriteString(" awaiting_approval=true")
		}
		if c.Error != "" {
			fmt.Fprintf(&b, " error=%q", truncateRunes(c.Error, subagentCompactionErrorRunes))
		} else if c.Summary != "" {
			fmt.Fprintf(&b, " summary=%q", truncateRunes(strings.ReplaceAll(c.Summary, "\n", " "), subagentCompactionSummaryRunes))
		}
		b.WriteString("\n")
	}
	for _, c := range active {
		writeEntry(c)
	}
	for _, c := range idle {
		writeEntry(c)
	}
	b.WriteString("Use manage_subagents({ action: \"transcript\", sessionIds: [...] }) to recall any child subagent's full untruncated transcript.\n")
	b.WriteString("</subagents>")
	return b.String()
}

// ---- Non-blocking child actor lifecycle notifications ----

func (s *subagentSupervisor) sendAsync(payload any) {
	if s == nil {
		return
	}
	select {
	case s.inbox <- Envelope{Payload: payload}:
	case <-s.done:
	default:
		trace("subagent.inbox.full", map[string]any{"payload": fmt.Sprintf("%T", payload)})
	}
}

func (s *subagentSupervisor) OnChildTurnStarted(childID string) {
	s.sendAsync(subagentTurnStartMsg{ChildID: childID})
}

func (s *subagentSupervisor) OnChildToolStart(childID, toolName string, rawArgs json.RawMessage) {
	s.sendAsync(subagentToolStartMsg{
		ChildID: childID,
		Tool:    toolName,
		Summary: compactSubagentStepSummary(toolName, rawArgs),
	})
}

func (s *subagentSupervisor) OnChildToolResult(childID, toolName string, isError bool) {
	s.sendAsync(subagentToolResultMsg{
		ChildID: childID,
		Tool:    toolName,
		IsError: isError,
	})
}

func (s *subagentSupervisor) OnChildApprovalState(childID string, pending bool) {
	s.sendAsync(subagentApprovalStateMsg{ChildID: childID, Pending: pending})
}

func (s *subagentSupervisor) OnChildModelChanged(childID, model string) {
	if s == nil || childID == "" || strings.TrimSpace(model) == "" {
		return
	}
	s.sendAsync(subagentModelChangedMsg{ChildID: childID, Model: strings.TrimSpace(model)})
}

func (s *subagentSupervisor) OnChildTurnFinished(childID, status, summary, errMsg string, suppressNotice bool) {
	if s == nil {
		return
	}
	// Reliable bounded send: never drop a terminal child finish.
	select {
	case s.inbox <- Envelope{Payload: subagentTurnFinishMsg{
		ChildID:        childID,
		Status:         status,
		Summary:        summary,
		Error:          errMsg,
		SuppressNotice: suppressNotice,
	}}:
	case <-s.done:
	case <-time.After(replyTimeout):
		trace("subagent.finish.dropped", map[string]any{"child": childID, "status": status})
	}
}

func (s *subagentSupervisor) SendChildMessageToParent(ctx context.Context, childSessionID, message string) error {
	if s == nil || childSessionID == "" {
		return nil
	}
	reply := make(chan error, 1)
	select {
	case s.inbox <- Envelope{Payload: subagentChildMessageMsg{
		ChildID: childSessionID,
		Message: message,
		Reply:   reply,
	}}:
	case <-s.done:
		return fmt.Errorf("daemon shutting down")
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(replyTimeout):
		return fmt.Errorf("subagent supervisor busy")
	}
	select {
	case err := <-reply:
		return err
	case <-s.done:
		return fmt.Errorf("daemon shutting down")
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(replyTimeout):
		return fmt.Errorf("subagent supervisor busy")
	}
}

func (s *subagentSupervisor) AckOutbox(parentID, noticeID string) {
	s.sendAsync(subagentOutboxAckMsg{ParentID: parentID, NoticeID: noticeID})
}

// DropParentOutbox clears queued and in-flight subagent completion/message
// outbox notices for parentID so a user Stop never wakes the stopped parent
// with stale <subagent_result> or <subagent_message> notices.
func (s *subagentSupervisor) DropParentOutbox(parentID string) {
	if s == nil || parentID == "" {
		return
	}
	reply := make(chan struct{})
	select {
	case s.inbox <- Envelope{Payload: subagentDropParentOutboxMsg{ParentID: parentID, Reply: reply}}:
	case <-s.stopping:
		return
	case <-s.done:
		return
	case <-time.After(replyTimeout):
		return
	}
	select {
	case <-reply:
	case <-s.stopping:
	case <-s.done:
	case <-time.After(replyTimeout):
	}
}

// OnChildSessionGrant fans a validated "session" PermissionRule approved on a
// child up to its parent (and root ancestor) and across active sibling children
// so matching pending approval requests auto-resolve immediately.
func (s *subagentSupervisor) OnChildSessionGrant(childID, parentID string, rule tools.PermissionRule) {
	if s == nil || s.sessions == nil || parentID == "" {
		return
	}
	normRule, err := tools.ValidateAndNormalizeRule(rule)
	if err != nil {
		return
	}
	s.startBG(func() {
		// 1. Fan up parent chain (parent -> grandparent/root).
		visited := map[string]bool{childID: true}
		snap := s.snapshot()
		cur := parentID
		for cur != "" && !visited[cur] {
			select {
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			visited[cur] = true
			if res := s.sessions.route(cur, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{SessionID: cur, Payload: sessionGrantAddMsg{
					Rule:          normRule,
					SourceChildID: childID,
				}}:
				case <-s.stopping:
					return
				case <-s.done:
					return
				case <-time.After(replyTimeout):
				}
			}
			if snap == nil {
				break
			}
			if info, ok := snap.byChild[cur]; ok {
				cur = info.ParentSessionID
			} else {
				break
			}
		}
		// 2. Fan across active direct siblings of childID.
		if snap == nil {
			return
		}
		for _, sib := range snap.directByParent[parentID] {
			select {
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			if sib.SessionID == childID || visited[sib.SessionID] {
				continue
			}
			if sib.Status != "running" && sib.Status != "waiting" && !sib.HasPendingApproval {
				continue
			}
			visited[sib.SessionID] = true
			if res := s.sessions.route(sib.SessionID, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{SessionID: sib.SessionID, Payload: sessionGrantAddMsg{
					Rule:          normRule,
					SourceChildID: childID,
				}}:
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

// PropagateParentAccess cascades a parent's live Access mode ("ask" | "auto" | "full")
// and Jailed state down to every non-killed descendant subagent (children,
// grandchildren, etc.) so subagents always stay synchronized with their parent
// and any paused child approvals are re-evaluated immediately.
func (s *subagentSupervisor) PropagateParentAccess(parentID, access string, jailed bool, seq uint64) {
	if s == nil || s.sessions == nil || parentID == "" {
		return
	}
	snap := s.snapshot()
	if snap == nil {
		return
	}
	var targets []string
	visited := map[string]bool{parentID: true}
	queue := []string{parentID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range snap.directByParent[cur] {
			if child.SessionID == "" || visited[child.SessionID] {
				continue
			}
			visited[child.SessionID] = true
			if snap.killed[child.SessionID] {
				continue
			}
			targets = append(targets, child.SessionID)
			queue = append(queue, child.SessionID)
		}
	}
	if len(targets) == 0 {
		return
	}
	s.startBG(func() {
		for _, childID := range targets {
			select {
			case <-s.stopping:
				return
			case <-s.done:
				return
			default:
			}
			if res := s.sessions.route(childID, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{
					SessionID: childID,
					Payload: parentAccessSyncMsg{
						Access:   access,
						Jailed:   jailed,
						SourceID: parentID,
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

// ---- tools.SubagentHost implementation ----

func (s *subagentSupervisor) loadCallerRecord(callerID string) (*SessionRecord, error) {
	if !validSessionID(callerID) {
		return nil, fmt.Errorf("invalid caller session id")
	}
	if s.sessions != nil {
		res := s.sessions.route(callerID, true)
		if res.Error == "" {
			rr := make(chan any, 1)
			select {
			case res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}:
			case <-time.After(replyTimeout):
				return nil, fmt.Errorf("caller session busy")
			}
			select {
			case r := <-rr:
				if rd, ok := r.(readResult); ok && rd.Error == "" {
					if rec, ok := rd.Payload.(*SessionRecord); ok && rec != nil {
						return rec, nil
					}
				}
			case <-time.After(replyTimeout):
				return nil, fmt.Errorf("caller session busy")
			}
		}
	}
	meta, err := newDiskStore(s.dataDir).readMeta(callerID)
	if err != nil {
		return nil, fmt.Errorf("caller session not found: %w", err)
	}
	return recordFromMeta(meta), nil
}

func (s *subagentSupervisor) InvokeSubagent(ctx context.Context, callerSessionID string, req tools.SubagentSpawnRequest) (tools.SubagentHandle, error) {
	if s == nil || s.sessions == nil {
		return tools.SubagentHandle{}, fmt.Errorf("subagent supervisor unavailable")
	}
	caller, err := s.loadCallerRecord(callerSessionID)
	if err != nil {
		return tools.SubagentHandle{}, err
	}
	// Continuation path when sessionId is supplied.
	if strings.TrimSpace(req.SessionID) != "" {
		if subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
			return tools.SubagentHandle{}, fmt.Errorf("subagent tools are disabled for this session role")
		}
		h, err := s.SendSubagentMessage(ctx, callerSessionID, strings.TrimSpace(req.SessionID), req.Prompt)
		if err != nil {
			return tools.SubagentHandle{}, err
		}
		h.Continued = true
		return h, nil
	}

	if caller.Depth >= maxSubagentDepth {
		return tools.SubagentHandle{}, fmt.Errorf("subagent depth limit reached (max depth %d); complete this task directly instead of spawning another subagent", maxSubagentDepth)
	}
	if subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
		return tools.SubagentHandle{}, fmt.Errorf("subagent tools are disabled for this session role")
	}
	if canonicalSessionMode(caller.Options.Mode) == "talk" {
		return tools.SubagentHandle{}, fmt.Errorf("subagents are only available in agentic sessions")
	}

	wsMode, err := normalizeWorkspaceMode(req.Workspace)
	if err != nil {
		return tools.SubagentHandle{}, err
	}
	agent := strings.TrimSpace(req.Agent)
	if agent == "" {
		agent = "general"
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "Subagent (" + agent + ")"
	}
	if runes := []rune(role); len(runes) > 100 {
		role = string(runes[:100])
	}

	// Resolve parent permission ceiling (never escalate above parent!).
	callerAccess := effectiveSessionAccess(caller.Options.Access, caller.Jailed)
	callerJailed := effectiveSessionJailed(callerAccess, caller.Jailed)
	store := skillRegistry().allWithWorkspace(s.plugins, caller.CWD)
	callerEff, _ := skills.ResolveWithOptions(store, caller.Skills, caller.Options.Mode, skills.ResolveOptions{
		AllowInternalNever: isChildSession(caller),
	})
	callerReadOnly := (callerEff.ToolDecision("write") == skills.PolicyDeny && callerEff.ToolDecision("edit") == skills.PolicyDeny) ||
		isReadOnlySubagent(caller)

	childSkills, agentProfile, forceReadOnly, err := resolveSubagentProfile(agent, caller.Skills, store, callerReadOnly)
	if err != nil {
		return tools.SubagentHandle{}, err
	}

	rootID := caller.RootSessionID
	if rootID == "" {
		rootID = caller.ID
	}
	childDepth := caller.Depth + 1
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = caller.Model
	}

	// Provision workspace (outside ~/.indirect-code/).
	prov, err := provisionIsolatedWorkspace(ctx, wsMode, caller.CWD, rootID, role)
	if err != nil {
		return tools.SubagentHandle{}, err
	}

	now := time.Now().UnixMilli()
	childID := "sess_sa_" + randomID8() + randomID8()
	childRec := &SessionRecord{
		ID:              childID,
		CWD:             prov.WorkspacePath,
		Title:           role,
		TitleSource:     "manual",
		Model:           model,
		Status:          "idle",
		Jailed:          callerJailed,
		CreatedAt:       now,
		UpdatedAt:       now,
		Options: SessionOptions{
			Mode:   "agentic",
			Effort: caller.Options.Effort,
			Access: callerAccess,
		},
		Skills:          childSkills,
		SessionGrants:   append([]tools.PermissionRule(nil), caller.SessionGrants...),
		SessionKind:     SessionKindSubagent,
		ParentSessionID: caller.ID,
		RootSessionID:   rootID,
		AgentName:       role,
		AgentRole:       agent,
		AgentProfile:    agentProfile,
		WorkspaceMode:   prov.Mode,
		SourceCWD:       prov.SourceCWD,
		BaseRevision:    prov.BaseRevision,
		AddedBy:         caller.ID,
		Depth:           childDepth,
		ForceReadOnly:   forceReadOnly,
	}

	st := newDiskStore(s.dataDir)
	if req.Fork {
		if ferr := cloneConversationHistoryForFork(st, caller, childRec, "Forked subagent spawned here"); ferr != nil {
			_ = os.RemoveAll(filepath.Join(st.sessionsDir(), childID))
			if prov.Isolated {
				_ = teardownIsolatedWorkspace(context.Background(), prov.Mode, prov.SourceCWD, prov.WorkspacePath)
			}
			return tools.SubagentHandle{}, fmt.Errorf("fork parent history into subagent: %w", ferr)
		}
	}
	if err := st.writeMetaV2(childID, recordMeta(childRec)); err != nil {
		if req.Fork {
			_ = os.RemoveAll(filepath.Join(st.sessionsDir(), childID))
		}
		if prov.Isolated {
			_ = teardownIsolatedWorkspace(context.Background(), prov.Mode, prov.SourceCWD, prov.WorkspacePath)
		}
		return tools.SubagentHandle{}, fmt.Errorf("create subagent session: %w", err)
	}

	rec := &subagentRecord{
		info: SubagentInfo{
			SessionID:       childID,
			ParentSessionID: caller.ID,
			RootSessionID:   rootID,
			Role:            role,
			Agent:           agent,
			Model:           model,
			WorkspaceMode:   prov.Mode,
			WorkspacePath:   prov.WorkspacePath,
			Status:          "running",
			RecentSteps:     []SubagentStep{},
			StartedAt:       now,
			UpdatedAt:       now,
			Depth:           childDepth,
		},
		sourceCWD:     prov.SourceCWD,
		agentProfile:  agentProfile,
		forceReadOnly: forceReadOnly,
	}

	regReply := make(chan error, 1)
	select {
	case s.inbox <- Envelope{Payload: subagentRegisterMsg{Rec: rec, Reply: regReply}}:
	case <-s.done:
		_ = s.rollbackFailedSpawn(childID, prov)
		return tools.SubagentHandle{}, fmt.Errorf("daemon shutting down")
	case <-time.After(replyTimeout):
		_ = s.rollbackFailedSpawn(childID, prov)
		return tools.SubagentHandle{}, fmt.Errorf("subagent supervisor busy")
	}
	select {
	case err := <-regReply:
		if err != nil {
			_ = s.rollbackFailedSpawn(childID, prov)
			return tools.SubagentHandle{}, err
		}
	case <-s.done:
		_ = s.rollbackFailedSpawn(childID, prov)
		return tools.SubagentHandle{}, fmt.Errorf("daemon shutting down")
	case <-ctx.Done():
		_ = s.rollbackFailedSpawn(childID, prov)
		return tools.SubagentHandle{}, ctx.Err()
	case <-time.After(replyTimeout):
		_ = s.rollbackFailedSpawn(childID, prov)
		return tools.SubagentHandle{}, fmt.Errorf("subagent supervisor busy")
	}

	// Route initial prompt asynchronously to child sessionActor.
	routeRes := s.sessions.route(childID, false)
	if routeRes.Error != "" {
		s.OnChildTurnFinished(childID, "error", "", routeRes.Error, true)
		return tools.SubagentHandle{}, fmt.Errorf("start subagent actor: %s", routeRes.Error)
	}
	// Re-check caller's live access after registration so a parent mode switch
	// during workspace provisioning is never lost on a newly spawned child.
	// Allocate Seq STRICTLY BEFORE reading caller so any concurrent live parent
	// transition after our read gets a strictly higher Seq and always wins.
	spawnSyncSeq := nextParentAccessSeq()
	if latestCaller, lerr := s.loadCallerRecord(callerSessionID); lerr == nil && latestCaller != nil {
		latestAccess := effectiveSessionAccess(latestCaller.Options.Access, latestCaller.Jailed)
		latestJailed := latestAccess != "full"
		if latestAccess != callerAccess || latestJailed != callerJailed {
			select {
			case routeRes.Inbox <- Envelope{
				SessionID: childID,
				Payload: parentAccessSyncMsg{
					Access:   latestAccess,
					Jailed:   latestJailed,
					SourceID: caller.ID,
					Seq:      spawnSyncSeq,
				},
			}:
			case <-s.stopping:
			case <-s.done:
			case <-ctx.Done():
			case <-time.After(replyTimeout):
			}
		}
	}
	initialPrompt := req.Prompt
	if req.Fork {
		initialPrompt = formatForkedSubagentPrompt(role, req.Prompt)
	}
	pReply := make(chan any, 1)
	select {
	case routeRes.Inbox <- Envelope{
		SessionID: childID,
		Payload: userPromptMsg{
			Text:  initialPrompt,
			Model: model,
			Reply: pReply,
		},
	}:
	case <-s.done:
		s.OnChildTurnFinished(childID, "error", "", "daemon shutting down", true)
		return tools.SubagentHandle{}, fmt.Errorf("daemon shutting down")
	case <-ctx.Done():
		s.OnChildTurnFinished(childID, "error", "", ctx.Err().Error(), true)
		return tools.SubagentHandle{}, ctx.Err()
	case <-time.After(replyTimeout):
		s.OnChildTurnFinished(childID, "error", "", "child actor inbox busy", true)
		return tools.SubagentHandle{}, fmt.Errorf("subagent session busy")
	}
	select {
	case r := <-pReply:
		if pr, ok := r.(promptResult); ok && pr.Error != "" {
			s.OnChildTurnFinished(childID, "error", "", pr.Error, true)
			return tools.SubagentHandle{}, fmt.Errorf("start subagent turn: %s", pr.Error)
		}
	case <-s.done:
		s.OnChildTurnFinished(childID, "error", "", "daemon shutting down", true)
		return tools.SubagentHandle{}, fmt.Errorf("daemon shutting down")
	case <-ctx.Done():
		s.OnChildTurnFinished(childID, "error", "", ctx.Err().Error(), true)
		return tools.SubagentHandle{}, ctx.Err()
	case <-time.After(replyTimeout):
		s.OnChildTurnFinished(childID, "error", "", "timed out starting child turn", true)
		return tools.SubagentHandle{}, fmt.Errorf("timed out starting subagent turn")
	}

	return tools.SubagentHandle{
		SessionID:     childID,
		ParentID:      caller.ID,
		Role:          role,
		Agent:         agent,
		Model:         model,
		WorkspaceMode: prov.Mode,
		WorkspacePath: prov.WorkspacePath,
		Status:        "running",
		Depth:         childDepth,
		Forked:        req.Fork,
		DirtyWarning:  prov.DirtyWarning,
	}, nil
}

func formatForkedSubagentPrompt(role, prompt string) string {
	return fmt.Sprintf(
		"<system-reminder>\nYou are a forked subagent (%s). The conversation above is a snapshot of your parent session's memory at the moment you were spawned; your parent is still continuing its own turn independently. Do not repeat the parent's in-progress work — focus strictly on the delegated task below and report your findings concisely.\n</system-reminder>\n\n%s",
		role, strings.TrimSpace(prompt),
	)
}

func (s *subagentSupervisor) rollbackFailedSpawn(childID string, prov ProvisionedWorkspace) error {
	if s.sessions != nil {
		_ = s.sessions.purge(childID)
	}
	if prov.Isolated {
		_ = teardownIsolatedWorkspace(context.Background(), prov.Mode, prov.SourceCWD, prov.WorkspacePath)
	}
	return nil
}

func resolveSubagentProfile(
	agent string,
	callerSkills map[string]skills.SessionSkill,
	store map[string]skills.Skill,
	callerReadOnly bool,
) (map[string]skills.SessionSkill, string, bool, error) {
	agentTrim := strings.TrimSpace(agent)
	agentNorm := strings.ToLower(agentTrim)
	switch agentNorm {
	case "", "general":
		if callerReadOnly {
			return map[string]skills.SessionSkill{
				"subagent_explore": {Priority: 1, Active: true},
			}, "subagent_explore", true, nil
		}
		return map[string]skills.SessionSkill{
			"subagent_general": {Priority: 1, Active: true},
		}, "subagent_general", false, nil

	case "explore", "subagent_explore":
		return map[string]skills.SessionSkill{
			"subagent_explore": {Priority: 1, Active: true},
		}, "subagent_explore", true, nil

	case "subagent_general":
		if callerReadOnly {
			return nil, "", false, fmt.Errorf("read-only parent cannot spawn read-write subagent profile %q", agentTrim)
		}
		return map[string]skills.SessionSkill{
			"subagent_general": {Priority: 1, Active: true},
		}, "subagent_general", false, nil

	case "self":
		copied := map[string]skills.SessionSkill{}
		for name, st := range callerSkills {
			if !st.Active {
				continue
			}
			if strings.EqualFold(name, "swarm") || isSkillForbiddenForSession(name, SessionKindSubagent, nil) {
				continue
			}
			copied[name] = skills.SessionSkill{
				Priority: st.Priority,
				Active:   true,
				Usable:   st.Usable,
			}
		}
		if len(copied) == 0 {
			if callerReadOnly {
				copied["subagent_explore"] = skills.SessionSkill{Priority: 1, Active: true}
			} else {
				copied["subagent_general"] = skills.SessionSkill{Priority: 1, Active: true}
			}
		}
		return copied, "self", callerReadOnly, nil

	default:
		if agentNorm == "swarm" || isSkillForbiddenForSession(agentTrim, SessionKindSubagent, nil) || isSkillForbiddenForSession(agentNorm, SessionKindSubagent, nil) {
			return nil, "", false, fmt.Errorf("skill %q cannot be used as a subagent profile", agentTrim)
		}
		sk, ok := store[agentTrim]
		if !ok {
			return nil, "", false, fmt.Errorf("unknown subagent profile %q (expected general, explore, self, or an installed skill name)", agentTrim)
		}
		if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
			return nil, "", false, fmt.Errorf("skill %q is internal (usable: never) and cannot be selected directly", agentTrim)
		}
		if sk.Mode != "" && canonicalSessionMode(sk.Mode) != "agentic" {
			return nil, "", false, fmt.Errorf("skill %q is pinned to %q mode and cannot be used by an agentic subagent", agentTrim, sk.Mode)
		}
		out := map[string]skills.SessionSkill{}
		if sk.Base {
			out[agentTrim] = skills.SessionSkill{Priority: 1, Active: true}
		} else {
			baseName := "subagent_general"
			if callerReadOnly {
				baseName = "subagent_explore"
			}
			out[baseName] = skills.SessionSkill{Priority: 1, Active: true}
			out[agentTrim] = skills.SessionSkill{Priority: 2, Active: true}
		}
		eff, err := skills.ResolveWithOptions(store, out, "agentic", skills.ResolveOptions{AllowInternalNever: true})
		profileReadOnly := err == nil && eff.ToolDecision("write") == skills.PolicyDeny && eff.ToolDecision("edit") == skills.PolicyDeny
		if callerReadOnly && sk.Base && !profileReadOnly {
			return nil, "", false, fmt.Errorf("read-only parent cannot spawn read-write profile %q", agentTrim)
		}
		ro := callerReadOnly || profileReadOnly
		return out, agentTrim, ro, nil
	}
}

func (s *subagentSupervisor) SendSubagentMessage(ctx context.Context, callerSessionID, childSessionID, message string) (tools.SubagentHandle, error) {
	if s == nil || s.sessions == nil {
		return tools.SubagentHandle{}, fmt.Errorf("subagent supervisor unavailable")
	}
	if caller, err := s.loadCallerRecord(callerSessionID); err == nil && subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
		return tools.SubagentHandle{}, fmt.Errorf("subagent tools are disabled for this session role")
	}
	snap := s.snapshot()
	if snap == nil {
		return tools.SubagentHandle{}, fmt.Errorf("subagent %q not found", childSessionID)
	}
	info, ok := snap.byChild[childSessionID]
	if !ok {
		return tools.SubagentHandle{}, fmt.Errorf("subagent %q not found", childSessionID)
	}
	if info.ParentSessionID != callerSessionID {
		return tools.SubagentHandle{}, fmt.Errorf("subagent %q does not belong to this session", childSessionID)
	}
	if snap.killed[childSessionID] {
		return tools.SubagentHandle{}, fmt.Errorf("subagent %q was killed and cannot be resumed", childSessionID)
	}
	return s.steerChild(ctx, info, message)
}

// SteerFromClient handles the WS steer_subagent command (verifies parentSessionId
// is either the direct parent or root ancestor of childSessionID).
func (s *subagentSupervisor) SteerFromClient(ctx context.Context, parentSessionID, childSessionID, message string) error {
	if s == nil || s.sessions == nil {
		return fmt.Errorf("subagent supervisor unavailable")
	}
	snap := s.snapshot()
	if snap == nil {
		return fmt.Errorf("subagent %q not found", childSessionID)
	}
	info, ok := snap.byChild[childSessionID]
	if !ok {
		return fmt.Errorf("subagent %q not found", childSessionID)
	}
	if parentSessionID != "" && info.ParentSessionID != parentSessionID && info.RootSessionID != parentSessionID {
		return fmt.Errorf("subagent %q does not belong to session %q", childSessionID, parentSessionID)
	}
	if snap.killed[childSessionID] {
		return fmt.Errorf("subagent %q was killed and cannot be steered", childSessionID)
	}
	_, err := s.steerChild(ctx, info, message)
	return err
}

func (s *subagentSupervisor) steerChild(_ context.Context, info SubagentInfo, message string) (tools.SubagentHandle, error) {
	message = strings.TrimSpace(message)
	if message == "" {
		return tools.SubagentHandle{}, fmt.Errorf("message is required")
	}
	res := s.sessions.route(info.SessionID, false)
	if res.Error != "" {
		return tools.SubagentHandle{}, fmt.Errorf("subagent unavailable: %s", res.Error)
	}
	reply := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{
		SessionID: info.SessionID,
		Payload: userPromptMsg{
			Text:            message,
			MidTurnDelivery: deliverySteer,
			Reply:           reply,
		},
	}:
	case <-time.After(replyTimeout):
		return tools.SubagentHandle{}, fmt.Errorf("subagent session busy")
	}
	select {
	case r := <-reply:
		if pr, ok := r.(promptResult); ok && pr.Error != "" {
			return tools.SubagentHandle{}, fmt.Errorf("%s", pr.Error)
		}
	case <-time.After(replyTimeout):
		return tools.SubagentHandle{}, fmt.Errorf("timed out delivering message to subagent")
	}
	s.OnChildTurnStarted(info.SessionID)
	return tools.SubagentHandle{
		SessionID:     info.SessionID,
		ParentID:      info.ParentSessionID,
		Role:          info.Role,
		Agent:         info.Agent,
		Model:         info.Model,
		WorkspaceMode: info.WorkspaceMode,
		WorkspacePath: info.WorkspacePath,
		Status:        "running",
		Depth:         info.Depth,
	}, nil
}

func (s *subagentSupervisor) AwaitSubagents(
	ctx context.Context,
	callerSessionID string,
	sessionIDs []string,
	waitFor string,
	maxWait time.Duration,
	heartbeat func(),
) (tools.SubagentAwaitResult, error) {
	if s == nil {
		return tools.SubagentAwaitResult{}, fmt.Errorf("subagent supervisor unavailable")
	}
	if caller, err := s.loadCallerRecord(callerSessionID); err == nil && subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
		return tools.SubagentAwaitResult{}, fmt.Errorf("subagent tools are disabled for this session role")
	}
	if waitFor != "any" {
		waitFor = "all"
	}
	if maxWait <= 0 {
		maxWait = time.Duration(tools.DefaultSubagentAwaitSeconds) * time.Second
	}
	if maxWait > time.Duration(tools.MaxSubagentAwaitSeconds)*time.Second {
		maxWait = time.Duration(tools.MaxSubagentAwaitSeconds) * time.Second
	}

	var filter map[string]bool
	if len(sessionIDs) > 0 {
		filter = make(map[string]bool, len(sessionIDs))
		snap := s.snapshot()
		for _, id := range sessionIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if snap == nil {
				return tools.SubagentAwaitResult{}, fmt.Errorf("subagent %q not found", id)
			}
			info, ok := snap.byChild[id]
			if !ok || info.ParentSessionID != callerSessionID {
				return tools.SubagentAwaitResult{}, fmt.Errorf("subagent %q does not belong to this session", id)
			}
			filter[id] = true
		}
	}

	collect := func() []tools.SubagentStatusSnapshot {
		children := s.DirectChildren(callerSessionID)
		var out []tools.SubagentStatusSnapshot
		for _, c := range children {
			if len(filter) > 0 && !filter[c.SessionID] {
				continue
			}
			out = append(out, toToolSubagentSnapshot(c))
		}
		return out
	}

	initial := collect()
	if len(initial) == 0 {
		return tools.SubagentAwaitResult{Condition: "no_active", Subagents: initial}, nil
	}

	// Register awaiter BEFORE blocking so no finish transition can be missed.
	wake := make(chan struct{})
	select {
	case s.inbox <- Envelope{Payload: subagentAwaitAddMsg{
		ParentID: callerSessionID,
		ChildIDs: filter,
		WaitFor:  waitFor,
		Ch:       wake,
	}}:
	case <-s.done:
		return tools.SubagentAwaitResult{Condition: "cancelled", Subagents: collect()}, nil
	case <-ctx.Done():
		return tools.SubagentAwaitResult{Condition: "cancelled", Subagents: collect()}, nil
	}
	defer func() {
		select {
		case s.inbox <- Envelope{Payload: subagentAwaitRemoveMsg{Ch: wake}}:
		case <-s.done:
		default:
		}
	}()

	start := time.Now()
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	hb := time.NewTicker(subagentHeartbeatEvery)
	defer hb.Stop()

	for {
		select {
		case <-wake:
			return tools.SubagentAwaitResult{
				Condition: "settled",
				WaitedSec: time.Since(start).Seconds(),
				Subagents: collect(),
			}, nil
		case <-timer.C:
			return tools.SubagentAwaitResult{
				Condition: "timeout",
				WaitedSec: time.Since(start).Seconds(),
				Subagents: collect(),
			}, nil
		case <-ctx.Done():
			return tools.SubagentAwaitResult{
				Condition: "cancelled",
				WaitedSec: time.Since(start).Seconds(),
				Subagents: collect(),
			}, nil
		case <-s.done:
			return tools.SubagentAwaitResult{
				Condition: "cancelled",
				WaitedSec: time.Since(start).Seconds(),
				Subagents: collect(),
			}, nil
		case <-hb.C:
			if heartbeat != nil {
				heartbeat()
			}
		}
	}
}

func (s *subagentSupervisor) ManageSubagents(
	ctx context.Context,
	callerSessionID, action string,
	sessionIDs []string,
) ([]tools.SubagentStatusSnapshot, string, error) {
	if s == nil {
		return nil, "", fmt.Errorf("subagent supervisor unavailable")
	}
	if caller, err := s.loadCallerRecord(callerSessionID); err == nil && subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
		return nil, "", fmt.Errorf("subagent tools are disabled for this session role")
	}
	children := s.DirectChildren(callerSessionID)
	byID := make(map[string]SubagentInfo, len(children))
	for _, c := range children {
		byID[c.SessionID] = c
	}

	switch action {
	case "list":
		out := make([]tools.SubagentStatusSnapshot, 0, len(children))
		for _, c := range children {
			out = append(out, toToolSubagentSnapshot(c))
		}
		return out, "", nil

	case "status":
		var out []tools.SubagentStatusSnapshot
		for _, id := range sessionIDs {
			c, ok := byID[strings.TrimSpace(id)]
			if !ok {
				return nil, "", fmt.Errorf("subagent %q does not belong to this session", id)
			}
			out = append(out, toToolSubagentSnapshot(c))
		}
		return out, "", nil

	case "cancel":
		for _, id := range sessionIDs {
			id = strings.TrimSpace(id)
			if _, ok := byID[id]; !ok {
				return nil, "", fmt.Errorf("subagent %q does not belong to this session", id)
			}
			if err := s.CancelSubagent(ctx, callerSessionID, id, false, true); err != nil {
				return nil, "", err
			}
		}
		updated := s.DirectChildren(callerSessionID)
		var out []tools.SubagentStatusSnapshot
		want := map[string]bool{}
		for _, id := range sessionIDs {
			want[strings.TrimSpace(id)] = true
		}
		for _, c := range updated {
			if want[c.SessionID] {
				out = append(out, toToolSubagentSnapshot(c))
			}
		}
		return out, fmt.Sprintf("Cancelled %d subagent(s).", len(out)), nil

	case "kill":
		for _, id := range sessionIDs {
			id = strings.TrimSpace(id)
			if _, ok := byID[id]; !ok {
				return nil, "", fmt.Errorf("subagent %q does not belong to this session", id)
			}
			if err := s.CancelSubagent(ctx, callerSessionID, id, true, true); err != nil {
				return nil, "", err
			}
		}
		updated := s.DirectChildren(callerSessionID)
		var out []tools.SubagentStatusSnapshot
		want := map[string]bool{}
		for _, id := range sessionIDs {
			want[strings.TrimSpace(id)] = true
		}
		for _, c := range updated {
			if want[c.SessionID] {
				out = append(out, toToolSubagentSnapshot(c))
			}
		}
		return out, fmt.Sprintf("Killed %d subagent(s) and cleaned isolated workspaces.", len(out)), nil

	case "kill_all":
		count := 0
		for _, c := range children {
			_ = s.CancelSubagent(ctx, callerSessionID, c.SessionID, true, true)
			count++
		}
		updated := s.DirectChildren(callerSessionID)
		out := make([]tools.SubagentStatusSnapshot, 0, len(updated))
		for _, c := range updated {
			out = append(out, toToolSubagentSnapshot(c))
		}
		return out, fmt.Sprintf("Killed %d subagent(s) and cleaned isolated workspaces.", count), nil

	default:
		return nil, "", fmt.Errorf("unknown action %q", action)
	}
}

func (s *subagentSupervisor) ReadSubagentTranscript(
	_ context.Context,
	callerSessionID string,
	sessionIDs []string,
	offset, limit int,
) ([]tools.SubagentStatusSnapshot, string, error) {
	if s == nil {
		return nil, "", fmt.Errorf("subagent supervisor unavailable")
	}
	if caller, err := s.loadCallerRecord(callerSessionID); err == nil && subagentToolsForbidden(caller.SessionKind, caller.AgentRole, caller.AgentProfile, caller.Skills) {
		return nil, "", fmt.Errorf("subagent tools are disabled for this session role")
	}
	children := s.DirectChildren(callerSessionID)
	byID := make(map[string]SubagentInfo, len(children))
	for _, c := range children {
		byID[c.SessionID] = c
	}
	if len(sessionIDs) == 0 {
		return nil, "", fmt.Errorf("sessionIds is required for action \"transcript\"")
	}
	var snaps []tools.SubagentStatusSnapshot
	var sections []string
	seen := make(map[string]bool, len(sessionIDs))
	for _, rawID := range sessionIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		c, ok := byID[id]
		if !ok {
			return nil, "", fmt.Errorf("subagent %q does not belong to this session", rawID)
		}
		msgs, _, err := loadFullSessionMessages(s.dataDir, s.sessions, c.SessionID)
		if err != nil {
			return nil, "", err
		}
		snaps = append(snaps, toToolSubagentSnapshot(c))
		label := c.Role
		if label == "" {
			label = c.Agent
		}
		sections = append(sections, formatSessionTranscript(label, c.SessionID, c.Status, msgs, offset, limit))
	}
	if len(snaps) == 0 {
		return nil, "", fmt.Errorf("sessionIds is required for action \"transcript\"")
	}
	return snaps, strings.Join(sections, "\n\n"), nil
}

// CancelSubagent cancels (or kills + cleans workspace when kill=true) a child
// and its entire descendant subtree. Called by WS cancel_subagent and manage_subagents.
func (s *subagentSupervisor) CancelSubagent(ctx context.Context, parentSessionID, childSessionID string, kill bool, suppressParentNotice bool) error {
	if s == nil || s.sessions == nil {
		return fmt.Errorf("subagent supervisor unavailable")
	}
	snap := s.snapshot()
	if snap == nil {
		return fmt.Errorf("subagent %q not found", childSessionID)
	}
	info, ok := snap.byChild[childSessionID]
	if !ok {
		return fmt.Errorf("subagent %q not found", childSessionID)
	}
	if parentSessionID != "" && info.ParentSessionID != parentSessionID && info.RootSessionID != parentSessionID {
		return fmt.Errorf("subagent %q does not belong to session %q", childSessionID, parentSessionID)
	}

	if kill {
		reply := make(chan subagentKillMeta, 1)
		select {
		case s.inbox <- Envelope{Payload: subagentMarkKilledMsg{
			ChildID:        childSessionID,
			SuppressNotice: suppressParentNotice,
			Reply:          reply,
		}}:
		case <-s.done:
			return fmt.Errorf("daemon shutting down")
		case <-time.After(replyTimeout):
			return fmt.Errorf("subagent supervisor busy")
		}
		var meta subagentKillMeta
		select {
		case meta = <-reply:
		case <-s.done:
			return fmt.Errorf("daemon shutting down")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(replyTimeout):
			return fmt.Errorf("subagent supervisor busy")
		}
		if !meta.Found {
			return fmt.Errorf("subagent %q not found", childSessionID)
		}
		s.stopAndCleanSubtree(ctx, meta, true)
		return nil
	}

	// Non-kill cancel: recursively cancel running turns + bgSup jobs of subtree,
	// preserving sessions, isolated workspaces, and already-terminal nodes.
	var cancelTree func(id string, isTarget bool)
	cancelTree = func(id string, isTarget bool) {
		for _, child := range s.DirectChildren(id) {
			cancelTree(child.SessionID, false)
		}
		if curSnap := s.snapshot(); curSnap != nil {
			if curInfo, exists := curSnap.byChild[id]; exists &&
				curInfo.Status != "running" && curInfo.Status != "waiting" && !curInfo.HasPendingApproval {
				return
			}
		}
		s.OnChildTurnFinished(id, "cancelled", "", "", suppressParentNotice || !isTarget)
		s.cancelSessionTurnAndBg(id, "subagent_cancelled")
	}
	cancelTree(childSessionID, true)
	return nil
}

// CancelAllSubagents cancels all active direct & descendant subagents of parentSessionID.
func (s *subagentSupervisor) CancelAllSubagents(ctx context.Context, parentSessionID string, suppressParentNotice bool) int {
	if s == nil {
		return 0
	}
	children := s.DirectChildren(parentSessionID)
	cancelled := 0
	for _, c := range children {
		if c.Status == "running" || c.Status == "waiting" || c.HasPendingApproval || s.hasActiveDescendantSnapshot(c.SessionID) {
			_ = s.CancelSubagent(ctx, parentSessionID, c.SessionID, false, suppressParentNotice)
			cancelled++
		}
	}
	return cancelled
}

func (s *subagentSupervisor) hasActiveDescendantSnapshot(parentSessionID string) bool {
	if s == nil || parentSessionID == "" {
		return false
	}
	for _, c := range s.DirectChildren(parentSessionID) {
		if c.Status == "running" || c.Status == "waiting" || c.HasPendingApproval || s.hasActiveDescendantSnapshot(c.SessionID) {
			return true
		}
	}
	return false
}

func (s *subagentSupervisor) cancelSessionTurnAndBg(sessionID, reason string) {
	if s.sessions != nil {
		if res := s.sessions.route(sessionID, false); res.Error == "" {
			select {
			case res.Control <- cancelTurnMsg{Reason: reason}:
			case <-time.After(2 * time.Second):
			}
		}
	}
	s.reapSessionBgJobs(sessionID)
}

func (s *subagentSupervisor) reapSessionBgJobs(sessionID string) {
	if s.bg == nil {
		return
	}
	ids := s.queryRunningBgJobs(sessionID)
	for _, jid := range ids {
		creply := make(chan any, 1)
		select {
		case s.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: jid, By: "", Reply: creply}}:
			select {
			case <-creply:
			case <-time.After(replyTimeout):
			}
		case <-time.After(replyTimeout):
		}
	}
	select {
	case s.bg.inbox <- Envelope{Payload: bgDropNoticesMsg{SessionID: sessionID}}:
	case <-time.After(2 * time.Second):
		s.bg.PurgeSessionBookkeeping(sessionID)
	}
}

func (s *subagentSupervisor) stopAndCleanSubtree(ctx context.Context, meta subagentKillMeta, cleanWorkspace bool) {
	// Deepest descendants first so grandchildren release resources before parents.
	for _, desc := range meta.Descendants {
		s.stopAndCleanSubtree(ctx, desc, cleanWorkspace)
	}
	// 1. Cancel running turn + reap bgSup jobs.
	s.cancelSessionTurnAndBg(meta.SessionID, "subagent_killed")
	// 2. Wait boundedly for turn exit, then passivate actor so no file handles remain open in worktree.
	if s.sessions != nil {
		s.sessions.waitIdleOrStopped(ctx, meta.SessionID, 5*time.Second)
		s.sessions.passivate(meta.SessionID)
	}
	// 3. Remove isolated workspace (worktree/clone) AFTER actor + bg trees are gone.
	if cleanWorkspace && meta.WorkspaceMode != "" && meta.WorkspaceMode != WorkspaceModeInherit && meta.WorkspacePath != "" {
		_ = teardownIsolatedWorkspace(ctx, meta.WorkspaceMode, meta.SourceCWD, meta.WorkspacePath)
	}
}

// BeginParentPurge marks parentID and all its descendants stopping and drops
// their outbox files BEFORE the caller deletes parentID. Returns descendants in
// bottom-up order for post-parent cascade teardown + purge.
func (s *subagentSupervisor) BeginParentPurge(parentID string) []subagentKillMeta {
	if s == nil {
		return nil
	}
	reply := make(chan []subagentKillMeta, 1)
	select {
	case s.inbox <- Envelope{Payload: subagentParentStoppingMsg{ParentID: parentID, Reply: reply}}:
	case <-s.done:
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
	select {
	case list := <-reply:
		return list
	case <-s.done:
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
}

// CascadePurgeDescendants tears down and purges all descendants collected by
// BeginParentPurge AFTER the parent session has already been deleted.
func (s *subagentSupervisor) CascadePurgeDescendants(parentID string, descendants []subagentKillMeta, purgeFn func(string) error) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sendReliable := func(payload any) bool {
		select {
		case s.inbox <- Envelope{Payload: payload}:
			return true
		case <-s.done:
			return false
		case <-time.After(replyTimeout):
			trace("subagent.inbox.full", map[string]any{"payload": fmt.Sprintf("%T", payload)})
			return false
		}
	}
	for _, desc := range descendants {
		// 1. Stop actor turn + reap bgSup jobs before deleting disk/worktree.
		s.cancelSessionTurnAndBg(desc.SessionID, "parent_purged")
		// 2. Purge child session record + WAL + brain dir (shuts down child actor).
		if purgeFn != nil {
			_ = purgeFn(desc.SessionID)
		}
		// 3. Remove isolated git worktree/clone AFTER actor & bg processes exited.
		if desc.WorkspaceMode != "" && desc.WorkspaceMode != WorkspaceModeInherit && desc.WorkspacePath != "" {
			_ = teardownIsolatedWorkspace(ctx, desc.WorkspaceMode, desc.SourceCWD, desc.WorkspacePath)
		}
		sendReliable(subagentChildRemovedMsg{ChildID: desc.SessionID})
	}
	// If parentID itself was a child session being purged directly, remove it too.
	sendReliable(subagentChildRemovedMsg{ChildID: parentID})
	// Synchronize on the actor loop so all child removals have published their
	// updated snapshot before purgeSession returns.
	done := make(chan struct{})
	if sendReliable(subagentParentPurgedMsg{ParentID: parentID, Reply: done}) {
		select {
		case <-done:
		case <-s.done:
		case <-time.After(replyTimeout):
		}
	}
}

func toToolSubagentSnapshot(info SubagentInfo) tools.SubagentStatusSnapshot {
	return tools.SubagentStatusSnapshot{
		SessionID:          info.SessionID,
		ParentSessionID:    info.ParentSessionID,
		Role:               info.Role,
		Agent:              info.Agent,
		Model:              info.Model,
		WorkspaceMode:      info.WorkspaceMode,
		WorkspacePath:      info.WorkspacePath,
		Status:             info.Status,
		CurrentTool:        info.CurrentTool,
		StartedAt:          info.StartedAt,
		UpdatedAt:          info.UpdatedAt,
		FinishedAt:         info.FinishedAt,
		Summary:            info.Summary,
		Error:              info.Error,
		Depth:              info.Depth,
		HasPendingApproval: info.HasPendingApproval,
	}
}

func isReadOnlySubagent(rec *SessionRecord) bool {
	if rec == nil {
		return false
	}
	return rec.ForceReadOnly || isReadOnlyRoleProfile(rec.AgentRole, rec.AgentProfile, rec.Skills)
}

func compactSubagentStepSummary(toolName string, rawArgs json.RawMessage) string {
	var args map[string]any
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}
	strArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	switch toolName {
	case "read":
		if p := strArg("path", "file_path"); p != "" {
			return "Read " + filepath.Base(p)
		}
		return "Read file"
	case "write":
		if p := strArg("path", "file_path"); p != "" {
			return "Write " + filepath.Base(p)
		}
		return "Write file"
	case "edit":
		if p := strArg("path", "file_path"); p != "" {
			return "Edit " + filepath.Base(p)
		}
		return "Edit file"
	case "glob":
		if p := strArg("pattern"); p != "" {
			return "Glob " + truncateRunes(p, 48)
		}
		return "Find files"
	case "search":
		if p := strArg("pattern", "query"); p != "" {
			return "Search " + truncateRunes(p, 48)
		}
		return "Search codebase"
	case "bash":
		if c := strArg("command"); c != "" {
			if nl := strings.IndexByte(c, '\n'); nl >= 0 {
				c = c[:nl]
			}
			return "Run " + truncateRunes(c, 52)
		}
		return "Run command"
	case "run_code":
		return "Run script"
	case "search_web":
		if q := strArg("query"); q != "" {
			return "Web search: " + truncateRunes(q, 44)
		}
		return "Web search"
	case "fetch_url":
		if u := strArg("url"); u != "" {
			return "Fetch " + truncateRunes(u, 50)
		}
		return "Fetch URL"
	case "invoke_subagent":
		if r := strArg("role"); r != "" {
			return "Spawn " + truncateRunes(r, 48)
		}
		return "Spawn subagent"
	case "message_user":
		return "Reply to parent"
	case "checkpoint":
		if text := strArg("status"); text != "" {
			for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
				if line := strings.TrimSpace(rawLine); line != "" {
					return truncateRunes(line, 64)
				}
			}
		}
		return "Progress checkpoint"
	default:
		return toolName
	}
}

// extractSubagentTurnSummary pulls the child's complete, untruncated final
// assistant answer text (or successful message_user reply) from the current
// turn (or most recent assistant message).
func extractSubagentTurnSummary(rec *SessionRecord) string {
	if rec == nil || len(rec.Messages) == 0 {
		return ""
	}
	errCalls := make(map[string]bool)
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		m := rec.Messages[i]
		if rec.TurnSeq > 0 && m.TurnIndex > 0 && m.TurnIndex < rec.TurnSeq {
			break
		}
		if m.Role != provider.RoleTool {
			continue
		}
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.IsError && tr.CallID != "" {
				errCalls[tr.CallID] = true
			}
		}
	}
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		m := rec.Messages[i]
		if m.Role != provider.RoleAssistant {
			continue
		}
		if rec.TurnSeq > 0 && m.TurnIndex > 0 && m.TurnIndex < rec.TurnSeq {
			break
		}
		var parts []string
		for _, c := range m.Content {
			switch blk := c.(type) {
			case provider.TextBlock:
				if t := strings.TrimSpace(blk.Text); t != "" {
					parts = append(parts, t)
				}
			case provider.ToolCallBlock:
				if blk.Name == messageUserToolName && !errCalls[blk.ID] {
					if msgText := extractJSONStringArg(blk.Arguments, "message"); msgText != "" {
						parts = append(parts, msgText)
					}
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n\n")
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "…"
}
