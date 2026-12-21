package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/internal/migrations"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/searchindex"
	"indirect/indirect-code-daemon/packages/skills"
)

// wsServer is the v2 WS boundary: one read loop (JSON dispatch, NO global
// lock — envelope parsed lock-free, each command routes to an actor) plus
// the ws actor as the single writer. It replaces v1's handleMessage +
// sendWS + notifyChange trinity.
//
// Wiring (from root): sessions, bg, projects, admin, cfg, ws.

const (
	changeDebounceDelay    = 300 * time.Millisecond
	changeDebounceMaxDelay = 1 * time.Second
)

type wsServer struct {
	dataDir string
	cfg     *configCell
	// configDir is where config.json lives (== dataDir unless --config).
	configDir    string
	onRemoteKill func(reason string)

	sessions  *sessionSupervisor
	bg        *bgSupervisor
	subagents *subagentSupervisor
	swarms    *swarmSupervisor
	projects  *projectsActor
	plugins          *pluginsActor
	mcpSup           *mcpSupervisor
	appsSup          *appsSupervisor
	secretsMu        sync.Mutex
	secrets          *secretsStore
	secretsTransport *secretsTransportStore
	admin            *sessionAdmin
	ws       *wsActor
	root     *root
	// installSem bounds concurrent off-lane plugin_install workers.
	installSem chan struct{}
	// skillValSem bounds concurrent off-lane skill_validate workers (cap 2).
	skillValSem chan struct{}
	// mcpOpSem bounds concurrent off-lane MCP OAuth/refresh operations so
	// 15-60s network handshakes never starve hostLane.
	mcpOpSem chan struct{}
	// swarmShotSem bounds concurrent off-lane get_swarm_screenshot reads.
	swarmShotSem chan struct{}
	// sessionImgSem bounds concurrent off-lane get_session_image, get_attachment, get_widget, and browse_project_files reads.
	sessionImgSem chan struct{}
	mediaSemOnce  sync.Once
	// fileReadSem bounds concurrent off-lane get_session_file reads (including chunked streaming).
	fileReadSem     chan struct{}
	fileReadSemOnce sync.Once
	// resyncFlush single-flights the V2-002 gap-recovery flusher.
	resyncFlush atomic.Bool
	// lanes dispatch per-session command lanes + the host lane (V2-006).
	lanesMu  sync.Mutex
	lanes    map[string]*dispatchLane
	hostLane *dispatchLane
	// updates is the brutal-update protocol host (check/apply/toggle);
	// nil in tests that never boot the update flow.
	updates *DaemonServer

	debounceMu    sync.Mutex
	debounce      map[string]*time.Timer
	debounceSince map[string]time.Time
	debounceGen   map[string]uint64

	searchEngine *searchindex.Engine
	searchOnce   sync.Once
	searchSem    chan struct{}
	searchMu     sync.Mutex
	searchCancel context.CancelFunc
	bgWg         sync.WaitGroup

	blobMu          sync.Mutex
	blobQueue       []blobReq
	blobDispatching bool
	blobBusy        atomic.Uint64

	mediaMu          sync.Mutex
	mediaQueue       []func()
	mediaDispatching bool
	mediaBusy        atomic.Uint64

	fileReadMu          sync.Mutex
	fileReadQueue       []func()
	fileReadDispatching bool
	fileReadBusy        atomic.Uint64

	fileReadCancelMu    sync.Mutex
	fileReadCancels     map[string]fileReadCancelEntry
	fileReadTokenSeq    uint64
	fileReadEmitTimeout time.Duration

	appRPCMu      sync.Mutex
	appRPCCancels map[string]*appRPCCancelEntry
	appSubscribed map[string]int
}

type appRPCCancelEntry struct {
	cancel context.CancelFunc
}

type fileReadCancelEntry struct {
	token  uint64
	cancel context.CancelFunc
}

type blobReq struct {
	sha256    string
	requestID string
	sessionID string
}

type convertOutcome struct {
	text  string
	err   string
	stale bool
}

func newWSServer(dataDir string, cfg *configCell, sessions *sessionSupervisor, bg *bgSupervisor, projects *projectsActor, admin *sessionAdmin, ws *wsActor) *wsServer {
	var secStore *secretsStore
	if sessions != nil && sessions.secrets != nil {
		secStore = sessions.secrets
		secStore.ensureRecoveryClient(newGatewayRecoveryClient(cfg))
	} else {
		secStore = newSecretsStore(dataDir)
		secStore.SetRecoveryClient(newGatewayRecoveryClient(cfg))
		if sessions != nil {
			sessions.secrets = secStore
		}
	}
	s := &wsServer{
		dataDir: dataDir, configDir: dataDir, cfg: cfg, sessions: sessions, bg: bg,
		projects: projects, secrets: secStore, secretsTransport: newSecretsTransportStore(dataDir), admin: admin, ws: ws,
		debounce:      map[string]*time.Timer{},
		debounceSince: map[string]time.Time{},
		debounceGen:   map[string]uint64{},
		lanes:        map[string]*dispatchLane{},
		hostLane:     &dispatchLane{},
		searchEngine: getSearchEngine(dataDir),
		searchSem:    make(chan struct{}, 4),
		installSem:   make(chan struct{}, pluginInstallMaxConcurrent),
		skillValSem:  make(chan struct{}, skillValidateMaxConcurrent),
		mcpOpSem:      make(chan struct{}, 8),
		swarmShotSem:    make(chan struct{}, 4),
		sessionImgSem:   make(chan struct{}, 4),
		fileReadSem:     make(chan struct{}, 6),
		fileReadCancels: map[string]fileReadCancelEntry{},
		appRPCCancels:   map[string]*appRPCCancelEntry{},
		appSubscribed:   map[string]int{},
	}
	if sessions != nil && sessions.onPurge == nil {
		sessions.onPurge = s.deleteLane
	}
	// V2-002: when outbox room appears (the writer caught up), flush any
	// sessions whose event stream had gaps so the client gets an explicit
	// resync instead of a silent hole.
	ws.onSpace = s.scheduleResyncFlush
	return s
}

func (s *wsServer) sem() chan struct{} {
	s.searchOnce.Do(func() {
		if s.searchSem == nil {
			s.searchSem = make(chan struct{}, 4)
		}
	})
	return s.searchSem
}

func (s *wsServer) mediaSem() chan struct{} {
	s.mediaSemOnce.Do(func() {
		if s.sessionImgSem == nil {
			s.sessionImgSem = make(chan struct{}, 4)
		}
	})
	return s.sessionImgSem
}

func (s *wsServer) fileReadSemChan() chan struct{} {
	s.fileReadSemOnce.Do(func() {
		if s.fileReadSem == nil {
			s.fileReadSem = make(chan struct{}, 6)
		}
	})
	return s.fileReadSem
}

func (s *wsServer) deleteLane(sid string) {
	if s == nil || sid == "" {
		return
	}
	if s.ws != nil {
		s.ws.UnsubscribeSession(sid)
	}
	s.lanesMu.Lock()
	delete(s.lanes, sid)
	s.lanesMu.Unlock()
}

// waitForLanes blocks until every dispatch lane is idle and no resync
// flusher is running (V2-006). Admitted commands must finish before their
// sessions' storage goes away (shutdown, test cleanup).
func (s *wsServer) waitForLanes() {
	deadline := time.Now().Add(30 * time.Second)
	bgDone := make(chan struct{})
	go func() {
		s.bgWg.Wait()
		close(bgDone)
	}()
	for {
		s.lanesMu.Lock()
		lanes := make([]*dispatchLane, 0, len(s.lanes)+1)
		for _, l := range s.lanes {
			if l != nil {
				lanes = append(lanes, l)
			}
		}
		if s.hostLane != nil {
			lanes = append(lanes, s.hostLane)
		}
		s.lanesMu.Unlock()
		busy := s.resyncFlush.Load()
		select {
		case <-bgDone:
		default:
			busy = true
		}
		for _, l := range lanes {
			l.mu.Lock()
			if l.running || len(l.queue) > 0 {
				busy = true
			}
			l.mu.Unlock()
		}
		if !busy || time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// scheduleResyncFlush runs the resync flusher single-flight, OFF the ws
// writer goroutine (session snapshots round-trip actors and must never
// stall the socket writer).
func (s *wsServer) scheduleResyncFlush() {
	if !s.resyncFlush.CompareAndSwap(false, true) {
		return // the writer's retry tick will pick up remaining marks
	}
	go func() {
		defer s.resyncFlush.Store(false)
		// ONE pass per trigger (V2R-007): a resync dropped because the
		// outbox is still full re-marks its session (the event carries a
		// top-level sessionId) and waits for the NEXT onSpace signal —
		// looping here would spin forever against a full queue.
		for _, sid := range s.ws.takeResyncs() {
			ev, errMsg := s.buildSessionData(sid, "")
			if ev == nil {
				if errMsg != "Session not found" {
					s.ws.markResync(sid)
				}
				continue
			}
			if sess, ok := ev["session"].(map[string]any); ok {
				if kind, _ := sess["kind"].(string); isChildSessionKind(kind) && !s.ws.IsSubscribed(sid) {
					continue
				}
			}
			ev["resync"] = true
			ev["sessionId"] = sid
			s.emit(ev)
		}
	}()
}

func (s *wsServer) host() string {
	if s.cfg == nil {
		return ""
	}
	if cfg := s.cfg.load(); cfg != nil {
		return cfg.HostID
	}
	return ""
}

func (s *wsServer) hostID() string { return s.host() }

func (s *wsServer) rootDir() string {
	if s.root != nil {
		return s.root.rootDir()
	}
	if filepath.Base(filepath.Dir(s.dataDir)) == "slots" {
		return filepath.Dir(filepath.Dir(s.dataDir))
	}
	return s.dataDir
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

func (s *wsServer) emit(ev any) { s.ws.emit(ev) }

// buildSessionData assembles the full client snapshot for one session:
// the persistent record PLUS the actor-owned transient overlay (V2-004)
// — the outstanding decision and the live turn state. Shared by
// get_session and the V2-002 resync flushes (one snapshot contract).
// Returns (nil, errMsg) when the session cannot be read right now.
func (s *wsServer) buildSessionData(sid, requestID string) (map[string]any, string) {
	return s.buildSessionDataOpts(sid, requestID, historyQuery{})
}

func (s *wsServer) buildSessionDataOpts(sid, requestID string, q historyQuery) (map[string]any, string) {
	res := s.sessions.route(sid, true)
	if res.Error != "" {
		if !validSessionID(sid) || res.Error == "session unavailable" || res.Error == "deleted" {
			return nil, "Session not found"
		}
		st := newDiskStore(s.dataDir)
		if !st.v2.HasV2Session(sid) && !st.v2.HasLegacySession(sid) {
			return nil, "Session not found"
		}
		return nil, "Session busy"
	}
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{Payload: readReqMsg{
		What:         "sessionData",
		BeforeTurn:   q.BeforeTurn,
		AroundTurn:   q.AroundTurn,
		AroundMsgIdx: q.AroundMsgIdx,
		Reply:        rr,
	}}:
	case <-time.After(replyTimeout):
		return nil, "Session busy"
	}
	select {
	case r := <-rr:
		if rd, ok := r.(readResult); ok && rd.Error == "" {
			if p, ok := rd.Payload.(map[string]any); ok {
				for k, v := range rd.Extra {
					p[k] = v
				}
				ev := map[string]any{"type": "session_data", "requestId": requestID, "hostId": s.host(), "session": p}
				if kind, _ := p["kind"].(string); kind == SessionKindSwarmWorker && s.swarms != nil {
					swarmID, _ := p["swarmId"].(string)
					if s.swarms.IsWorkerKilled(swarmID, sid) {
						p["swarmKilled"] = true
					}
				} else if kind == SessionKindSubagent && s.subagents != nil && s.subagents.IsKilled(sid) {
					p["subagentKilled"] = true
				}
				if s.subagents != nil {
					if subs := s.subagents.SubagentsForSession(sid); len(subs) > 0 {
						p["subagents"] = subs
						ev["subagents"] = subs
					}
				}
				return ev, ""
			}
		}
		return nil, "Session busy"
	case <-time.After(replyTimeout):
		return nil, "Session busy"
	}
}

func (s *wsServer) isHarnessAssistantSessionID(sid string) bool {
	if s == nil || !validSessionID(sid) || s.dataDir == "" {
		return false
	}
	meta, err := newDiskStore(s.dataDir).readMeta(sid)
	return err == nil && isHarnessAssistantSession(meta.SessionKind)
}

func (s *wsServer) isAppBuilderSessionID(sid string) bool {
	if s == nil || !validSessionID(sid) || s.dataDir == "" {
		return false
	}
	meta, err := newDiskStore(s.dataDir).readMeta(sid)
	return err == nil && isAppBuilderSession(meta.SessionKind)
}

func (s *wsServer) error(sessionID, requestID, msg string) {
	s.emit(map[string]any{"type": "error", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "message": msg})
}

// notifyChange broadcasts the debounced {type:"change", collection} ping
// (300ms per collection, v1 semantics), bounded by a 1s max-delay ceiling so
// continuous rapid updates can never starve change invalidation pings.
func (s *wsServer) notifyChange(collection string) {
	now := time.Now()
	s.debounceMu.Lock()
	if s.debounce == nil {
		s.debounce = map[string]*time.Timer{}
	}
	if s.debounceSince == nil {
		s.debounceSince = map[string]time.Time{}
	}
	if s.debounceGen == nil {
		s.debounceGen = map[string]uint64{}
	}
	if t, ok := s.debounce[collection]; ok && t != nil {
		t.Stop()
	}
	firstAt, hasFirst := s.debounceSince[collection]
	if !hasFirst {
		firstAt = now
		s.debounceSince[collection] = firstAt
	}
	gen := s.debounceGen[collection] + 1
	s.debounceGen[collection] = gen

	delay := changeDebounceDelay
	if remaining := changeDebounceMaxDelay - now.Sub(firstAt); remaining < delay {
		if remaining <= 0 {
			delete(s.debounce, collection)
			delete(s.debounceSince, collection)
			s.debounceMu.Unlock()
			s.emit(map[string]any{"type": "change", "hostId": s.host(), "collection": collection})
			return
		}
		delay = remaining
	}

	c := collection
	s.debounce[c] = time.AfterFunc(delay, func() {
		s.debounceMu.Lock()
		if s.debounceGen[c] != gen {
			s.debounceMu.Unlock()
			return
		}
		delete(s.debounce, c)
		delete(s.debounceSince, c)
		s.debounceMu.Unlock()
		// v1 parity: the ping carries hostId so multi-host clients can
		// attribute the invalidation (the frozen protocol declares it).
		s.emit(map[string]any{"type": "change", "hostId": s.host(), "collection": c})
	})
	s.debounceMu.Unlock()
}

// dispatch routes one inbound WS message. No global lock: parse the
// envelope, then hand to the owning actor (the Phase-0 fix, by construction).
func (s *wsServer) dispatch(raw []byte) {
	// V2-006: admission only — never block the socket reader on an actor
	// round-trip. Session commands run in order on their session's lane;
	// host-level commands have their own lane so one busy session cannot
	// delay unrelated work. Saturation answers with an explicit busy
	// error instead of queueing unboundedly.
	var base struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionId"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return
	}
	// Session-level live-event subscription toggles (for inspecting subagents /
	// swarm workers without spamming raw agent_event frames for every child).
	// Handled synchronously at admission so subscribe_session followed by
	// get_session is strictly ordered without lane races.
	if base.Type == "subscribe_session" {
		if validSessionID(base.SessionID) && s.ws != nil {
			s.ws.SubscribeSession(base.SessionID)
		}
		return
	}
	if base.Type == "unsubscribe_session" {
		if base.SessionID != "" && s.ws != nil {
			s.ws.UnsubscribeSession(base.SessionID)
		}
		return
	}
	if base.Type == "cancel_subagent" || base.Type == "cancel_subagents" || base.Type == "steer_subagent" {
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onSubagentCommand(cmdType, rawCopy)
		}()
		return
	}
	if isSwarmClientCommand(base.Type) {
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onSwarmCommand(cmdType, rawCopy)
		}()
		return
	}
	if isAppClientCommand(base.Type) {
		if base.Type == "app_rpc_cancel" {
			s.onAppCommand(base.Type, raw)
			return
		}
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onAppCommand(cmdType, rawCopy)
		}()
		return
	}
	// Off-hostLane cancellable BM25F search: supersedes any previous in-flight
	// search immediately and runs on a bounded worker pool so search never
	// stalls or queues behind hostLane/session lanes.
	if base.Type == "search" {
		var req struct {
			Query     string `json:"query"`
			Limit     int    `json:"limit"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.searchMu.Lock()
		if s.searchCancel != nil {
			s.searchCancel()
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.searchCancel = cancel
		s.searchMu.Unlock()
		sem := s.sem()
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			defer cancel()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			s.onSearchWithContext(ctx, req.Query, req.Limit, req.RequestID)
		}()
		return
	}
	if base.Type == "plugin_install" {
		rawCopy := append([]byte(nil), raw...)
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			var m map[string]any
			if err := json.Unmarshal(rawCopy, &m); err != nil {
				return
			}
			s.onPluginInstall(m)
		}()
		return
	}
	if base.Type == "skill_validate" {
		rawCopy := append([]byte(nil), raw...)
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			var m map[string]any
			if err := json.Unmarshal(rawCopy, &m); err != nil {
				return
			}
			s.onSkillValidate(m)
		}()
		return
	}
	if base.Type == "mcp_oauth_start" || base.Type == "mcp_oauth_complete" ||
		base.Type == "mcp_oauth_signout" || base.Type == "mcp_refresh_server" {
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			var m map[string]any
			if err := json.Unmarshal(rawCopy, &m); err != nil {
				return
			}
			if s.mcpOpSem != nil {
				select {
				case s.mcpOpSem <- struct{}{}:
					defer func() { <-s.mcpOpSem }()
				default:
					s.emitMCPOpBusy(cmdType, m)
					return
				}
			}
			switch cmdType {
			case "mcp_oauth_start":
				s.onMCPOAuthStart(m)
			case "mcp_oauth_complete":
				s.onMCPOAuthComplete(m)
			case "mcp_oauth_signout":
				s.onMCPOAuthSignOut(m)
			case "mcp_refresh_server":
				s.onMCPRefreshServer(m)
			}
		}()
		return
	}
	// Off-hostLane CAS blob hydration: serves externalized image bytes directly
	// from CAS without blocking hostLane or spawning a sessionActor, bounded at
	// tuneDispatchQueue queued requests (Actor Invariant #3).
	if base.Type == "get_blob" {
		var req struct {
			SHA256    string `json:"sha256"`
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		item := blobReq{
			sha256:    req.SHA256,
			requestID: req.RequestID,
			sessionID: req.SessionID,
		}
		s.blobMu.Lock()
		if len(s.blobQueue) >= tuneDispatchQueue {
			s.blobMu.Unlock()
			s.blobBusy.Add(1)
			ev := map[string]any{
				"type":   "blob_data",
				"hostId": s.host(),
				"sha256": req.SHA256,
				"error":  "Host busy",
			}
			if req.RequestID != "" {
				ev["requestId"] = req.RequestID
			}
			if req.SessionID != "" {
				ev["sessionId"] = req.SessionID
			}
			s.emit(ev)
			return
		}
		s.blobQueue = append(s.blobQueue, item)
		start := !s.blobDispatching
		if start {
			s.blobDispatching = true
			s.bgWg.Add(1)
		}
		s.blobMu.Unlock()
		if start {
			go s.drainBlobQueue()
		}
		return
	}
	// Off-sessionLane read-only image, attachment, and widget hydration: reads
	// session metadata (actor copy / disk fallback) and local/attachment files
	// without blocking behind pushSessionLane, bounded at tuneDispatchQueue
	// queued requests and 4 concurrent workers (Actor Invariant #3).
	if base.Type == "get_session_image" {
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			Path      string `json:"path"`
		}
		_ = json.Unmarshal(raw, &req)
		s.enqueueMediaRead(func() {
			s.onGetSessionImage(req.RequestID, req.SessionID, req.Path)
		}, func() {
			s.emit(map[string]any{
				"type":      "session_image_data",
				"hostId":    s.host(),
				"requestId": req.RequestID,
				"sessionId": req.SessionID,
				"path":      req.Path,
				"error":     "Host busy",
			})
		})
		return
	}
	if base.Type == "get_attachment" {
		var req struct {
			RequestID    string `json:"requestId"`
			SessionID    string `json:"sessionId"`
			AttachmentID string `json:"attachmentId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.enqueueMediaRead(func() {
			s.onGetAttachment(req.RequestID, req.SessionID, req.AttachmentID)
		}, func() {
			ev := map[string]any{
				"type":         "attachment_data",
				"hostId":       s.host(),
				"sessionId":    req.SessionID,
				"attachmentId": req.AttachmentID,
				"error":        "Host busy",
			}
			if req.RequestID != "" {
				ev["requestId"] = req.RequestID
			}
			s.emit(ev)
		})
		return
	}
	if base.Type == "get_widget" {
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			WidgetID  string `json:"widgetId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.enqueueMediaRead(func() {
			s.onGetWidget(req.RequestID, req.SessionID, req.WidgetID)
		}, func() {
			ev := map[string]any{
				"type":      "widget_data",
				"hostId":    s.host(),
				"sessionId": req.SessionID,
				"widgetId":  req.WidgetID,
				"busy":      true,
				"error":     "Host busy",
			}
			if req.RequestID != "" {
				ev["requestId"] = req.RequestID
			}
			s.emit(ev)
		})
		return
	}
	if base.Type == "browse_project_files" {
		var req struct {
			RequestID  string `json:"requestId"`
			ProjectID  string `json:"projectId"`
			SessionID  string `json:"sessionId"`
			Path       string `json:"path"`
			ShowHidden bool   `json:"showHidden"`
		}
		_ = json.Unmarshal(raw, &req)
		s.enqueueMediaRead(func() {
			s.onBrowseProjectFiles(req.RequestID, req.ProjectID, req.SessionID, req.Path, req.ShowHidden)
		}, func() {
			s.emit(map[string]any{
				"type":      "project_files",
				"hostId":    s.host(),
				"requestId": req.RequestID,
				"root":      "",
				"rootName":  "",
				"path":      "",
				"relPath":   "",
				"parent":    "",
				"entries":   []projectFileEntry{},
				"truncated": false,
				"error":     "Host busy",
			})
		})
		return
	}
	if base.Type == "cancel_file_read" {
		var req struct {
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.cancelFileRead(req.RequestID)
		return
	}
	if base.Type == "get_session_file_range" {
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
			Path      string `json:"path"`
			HasRange  bool   `json:"hasRange"`
			Start     int64  `json:"start"`
			End       int64  `json:"end"`
			Suffix    int64  `json:"suffix"`
			HeadOnly  bool   `json:"headOnly"`
		}
		_ = json.Unmarshal(raw, &req)
		ctx, token := s.registerFileReadCancel(req.RequestID)
		s.enqueueFileRead(func() {
			defer s.finishFileReadCancel(req.RequestID, token)
			s.onGetSessionFileRangeWithContext(ctx, sessionFileRangeRequest{
				RequestID: req.RequestID,
				SessionID: req.SessionID,
				ProjectID: req.ProjectID,
				Path:      req.Path,
				HasRange:  req.HasRange,
				Start:     req.Start,
				End:       req.End,
				Suffix:    req.Suffix,
				HeadOnly:  req.HeadOnly,
			})
		}, func() {
			s.finishFileReadCancel(req.RequestID, token)
			s.emit(map[string]any{
				"type":      "session_file_range_head",
				"hostId":    s.host(),
				"requestId": req.RequestID,
				"sessionId": req.SessionID,
				"path":      req.Path,
				"status":    503,
				"error":     "Host busy",
			})
		})
		return
	}
	if base.Type == "get_session_file" {
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
			Path      string `json:"path"`
		}
		_ = json.Unmarshal(raw, &req)
		ctx, token := s.registerFileReadCancel(req.RequestID)
		s.enqueueFileRead(func() {
			defer s.finishFileReadCancel(req.RequestID, token)
			s.onGetSessionFileWithContext(ctx, req.RequestID, req.SessionID, req.ProjectID, req.Path)
		}, func() {
			s.finishFileReadCancel(req.RequestID, token)
			ev := map[string]any{
				"type":      "session_file_data",
				"hostId":    s.host(),
				"requestId": req.RequestID,
				"sessionId": req.SessionID,
				"path":      req.Path,
				"error":     "Host busy",
			}
			if req.ProjectID != "" {
				ev["projectId"] = req.ProjectID
			}
			s.emit(ev)
		})
		return
	}
	// A draft configure_session has no session actor. It still updates the
	// host's remembered selection, and must be admitted to the host lane so a
	// subsequent config pull observes the write. (The session lane below is
	// only for an existing session.)
	if base.Type == "configure_session" && base.SessionID == "" {
		s.hostLane.pushFn(func() {
			var req struct {
				RequestID string         `json:"requestId"`
				Model     string         `json:"model"`
				Options   SessionOptions `json:"options"`
			}
			_ = json.Unmarshal(raw, &req)
			if err := s.rememberSelection(req.Model, req.Options); err != nil {
				s.emit(map[string]any{"type": "error", "hostId": s.host(), "requestId": req.RequestID, "message": err.Error()})
			}
		}, func() {
			s.emit(map[string]any{"type": "error", "hostId": s.host(), "requestId": base.RequestID, "message": "Host busy"})
		})
		return
	}
	if base.SessionID == "" || base.Type == "cancel" || base.Type == "secrets_unlock_cancel" {
		// Host lane: host-level commands plus CANCELLATION — a cancel must
		// never queue behind the very command it exists to stop (V2-006);
		// its work is a control-lane send, which cannot block on the session.
		s.hostLane.push(raw, s.handleRaw, func() {
			ev := map[string]any{"type": "error", "hostId": s.host(), "requestId": base.RequestID, "message": "Host busy"}
			if base.SessionID != "" {
				ev["sessionId"] = base.SessionID
			}
			s.emit(ev)
		})
		return
	}
	sid := base.SessionID
	// configure_session has a host-state half (rememberSelection, read
	// back by `pull config`): enqueue that half on the host lane AT
	// ADMISSION so later host reads are ordered after it (read-after-write
	// across lanes). The actor half rides the session lane below.
	// Child/worker and harness_assistant sessions never overwrite host-wide
	// lastSelection so tweaking their model/effort/access never hijacks new chats.
	if base.Type == "configure_session" && !s.sessions.isChildSessionID(sid) && !s.isHarnessAssistantSessionID(sid) && !s.isAppBuilderSessionID(sid) {
		s.hostLane.pushFn(func() {
			var req struct {
				Model   string         `json:"model"`
				Options SessionOptions `json:"options"`
			}
			_ = json.Unmarshal(raw, &req)
			if err := s.rememberSelection(req.Model, req.Options); err != nil {
				s.emit(map[string]any{"type": "error", "hostId": s.host(), "requestId": base.RequestID, "sessionId": base.SessionID, "message": err.Error()})
			}
		}, func() {
			s.emit(map[string]any{"type": "error", "hostId": s.host(), "requestId": base.RequestID, "sessionId": base.SessionID, "message": "Host busy"})
		})
	}
	s.pushSessionLane(sid, raw, func() {
		s.error(sid, base.RequestID, "Session busy")
	})
}

func (s *wsServer) pushSessionLane(sid string, raw []byte, onBusy func()) {
	s.lanesMu.Lock()
	if s.lanes == nil {
		s.lanes = map[string]*dispatchLane{}
	}
	l := s.lanes[sid]
	if l == nil {
		var lane *dispatchLane
		lane = &dispatchLane{
			onIdle: func() {
				s.lanesMu.Lock()
				if s.lanes[sid] == lane {
					lane.mu.Lock()
					idle := !lane.running && len(lane.queue) == 0
					lane.mu.Unlock()
					if idle {
						delete(s.lanes, sid)
					}
				}
				s.lanesMu.Unlock()
			},
		}
		l = lane
		s.lanes[sid] = l
	}
	l.push(raw, s.handleRaw, onBusy)
	s.lanesMu.Unlock()
}

// dispatchLane is one in-order command lane (V2-006). A single worker
// drains it at a time: dependent commands to the same session keep their
// order, while unrelated lanes advance independently. Bounded: overflow
// is refused with an explicit error, and the worker goroutine lives only
// while the lane has work.
type dispatchLane struct {
	mu      sync.Mutex
	queue   []func()
	running bool
	onIdle  func()
}

func (l *dispatchLane) push(raw []byte, run func([]byte), onBusy func()) {
	l.pushFn(func() { run(raw) }, onBusy)
}

func (l *dispatchLane) pushFn(fn func(), onBusy func()) {
	l.mu.Lock()
	if len(l.queue) >= tuneDispatchQueue {
		l.mu.Unlock()
		onBusy()
		return
	}
	l.queue = append(l.queue, fn)
	if l.running {
		l.mu.Unlock()
		return
	}
	l.running = true
	l.mu.Unlock()
	go l.drain()
}

func (l *dispatchLane) drain() {
	for {
		l.mu.Lock()
		if len(l.queue) == 0 {
			l.running = false
			onIdle := l.onIdle
			l.mu.Unlock()
			if onIdle != nil {
				onIdle()
			}
			return
		}
		fn := l.queue[0]
		l.queue = l.queue[1:]
		l.mu.Unlock()
		fn()
	}
}

// handleRaw runs one admitted command on its lane's worker goroutine.
func (s *wsServer) handleRaw(raw []byte) {
	var base struct {
		Type      string `json:"type"`
		HostID    string `json:"hostId"`
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &base); err != nil {
		return
	}
	// Session-level live-event subscription toggles (for inspecting subagents /
	// swarm workers without spamming raw agent_event frames for every child).
	// Handled synchronously at admission so subscribe_session followed by
	// get_session is strictly ordered without lane races.
	if base.Type == "subscribe_session" {
		if validSessionID(base.SessionID) && s.ws != nil {
			s.ws.SubscribeSession(base.SessionID)
		}
		return
	}
	if base.Type == "unsubscribe_session" {
		if base.SessionID != "" && s.ws != nil {
			s.ws.UnsubscribeSession(base.SessionID)
		}
		return
	}
	if base.Type == "cancel_subagent" || base.Type == "cancel_subagents" || base.Type == "steer_subagent" {
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onSubagentCommand(cmdType, rawCopy)
		}()
		return
	}
	if isSwarmClientCommand(base.Type) {
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onSwarmCommand(cmdType, rawCopy)
		}()
		return
	}
	if isAppClientCommand(base.Type) {
		if base.Type == "app_rpc_cancel" {
			s.onAppCommand(base.Type, raw)
			return
		}
		rawCopy := append([]byte(nil), raw...)
		cmdType := base.Type
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			s.onAppCommand(cmdType, rawCopy)
		}()
		return
	}
	trace("ws.dispatch", map[string]any{"type": base.Type, "sid": base.SessionID})
	switch base.Type {
	case "shutdown", "disconnected":
		// Remote kill from the gateway (host row deleted while online).
		// Self-terminate instead of reconnecting: the host row is gone, so
		// any redial would 401 anyway (v1 gracefulShutdown parity). Runs
		// async: dispatch must never block the socket read loop.
		if s.onRemoteKill != nil {
			go s.onRemoteKill("[REMOTE] Host removed from gateway, shutting down.")
		}
		return

	case "prompt":
		var req struct {
			RequestID       string          `json:"requestId"`
			Options         *SessionOptions `json:"options"`
			SessionID       string          `json:"sessionId"`
			Text            string          `json:"text"`
			Model           string          `json:"model"`
			YOLO            bool            `json:"yolo"`
			AttachmentIDs   []string        `json:"attachmentIds"`
			MidTurnDelivery string          `json:"midTurnDelivery"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onPrompt(req.SessionID, req.Text, req.AttachmentIDs, req.Model, req.YOLO, req.Options, req.MidTurnDelivery, req.RequestID)

	case "cancel":
		var req struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			// The control lane carries cancellation: an admitted cancel is
			// NEVER silently dropped (V2-006) — wait for room and answer
			// busy only when the actor is wedged.
			select {
			case res.Control <- cancelTurnMsg{Reason: "user"}:
			case <-time.After(replyTimeout):
				s.error(req.SessionID, "", "Session busy")
			}
		}

	case "mark_session_seen":
		var req struct {
			SessionID string `json:"sessionId"`
			SeenSeq   int64  `json:"seenSeq"`
			Seq       int64  `json:"seq"`
		}
		_ = json.Unmarshal(raw, &req)
		seq := req.SeenSeq
		if seq == 0 {
			seq = req.Seq
		}
		if req.SessionID != "" {
			res := s.sessions.route(req.SessionID, false)
			if strings.HasPrefix(res.Error, "session quarantined:") {
				res = s.sessions.route(req.SessionID, true)
			}
			if res.Error == "" {
				select {
				case res.Inbox <- Envelope{SessionID: req.SessionID, Payload: markSeenMsg{Seq: seq}}:
				case <-time.After(replyTimeout):
				}
			}
		}

	case "get_session":
		var req struct {
			SessionID    string `json:"sessionId"`
			RequestID    string `json:"requestId"`
			BeforeTurn   int    `json:"beforeTurn"`
			AroundTurn   int    `json:"aroundTurn"`
			AroundMsgIdx *int   `json:"aroundMsgIdx"`
		}
		_ = json.Unmarshal(raw, &req)
		ev, errMsg := s.buildSessionDataOpts(req.SessionID, req.RequestID, historyQuery{
			BeforeTurn:   req.BeforeTurn,
			AroundTurn:   req.AroundTurn,
			AroundMsgIdx: req.AroundMsgIdx,
		})
		if ev == nil {
			s.error(req.SessionID, req.RequestID, errMsg)
			return
		}
		s.emit(ev)
		for _, pending := range s.secretsStore().PendingUnlocksForSession(req.SessionID) {
			s.emit(map[string]any{
				"type":        "secrets_unlock_required",
				"hostId":      s.host(),
				"sessionId":   pending.SessionID,
				"requestId":   pending.RequestID,
				"reason":      "tool",
				"toolName":    pending.ToolName,
				"secretNames": pending.SecretNames,
			})
		}

	case "get_history":
		var req struct {
			SessionID    string `json:"sessionId"`
			BeforeTurn   int    `json:"beforeTurn"`
			AfterTurn    int    `json:"afterTurn"`
			AroundTurn   int    `json:"aroundTurn"`
			AroundMsgIdx *int   `json:"aroundMsgIdx"`
			RequestID    string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.SessionID == "" || (req.BeforeTurn <= 0 && req.AfterTurn <= 0 && req.AroundTurn <= 0 && req.AroundMsgIdx == nil) {
			return
		}
		res := s.sessions.route(req.SessionID, true)
		if res.Error != "" {
			s.error(req.SessionID, req.RequestID, "Session not found")
			return
		}
		rr := make(chan any, 1)
		select {
		case res.Inbox <- Envelope{Payload: readReqMsg{
			What:         "historyBlock",
			BeforeTurn:   req.BeforeTurn,
			AfterTurn:    req.AfterTurn,
			AroundTurn:   req.AroundTurn,
			AroundMsgIdx: req.AroundMsgIdx,
			Reply:        rr,
		}}:
		case <-time.After(replyTimeout):
			return
		}
		select {
		case r := <-rr:
			if rd, ok := r.(readResult); ok && rd.Error == "" {
				if block, ok := rd.Payload.(historyBlock); ok {
					atts := block.Attachments
					ev := map[string]any{
						"type": "session_content", "hostId": s.host(), "sessionId": req.SessionID, "page": true, "requestId": req.RequestID,
						"messages":     sanitizeMessagesForFrontend(block.Mode, block.Messages, atts),
						"fileBalloons": fileBalloonPayloads(block.Balloons),
						"history":      historyCursorMap(block),
					}
					if block.Direction != "" {
						ev["direction"] = block.Direction
					}
					s.emit(ev)
				}
			}
		case <-time.After(replyTimeout):
		}

	case "health":
		// Infra observability (report item 4): serve the root watchdog's
		// last ping round over the existing socket. polled by dashboards,
		// costs one message, no HTTP surface on the daemon by design.
		if s.root != nil {
			infra, at := s.root.healthSnapshot()
			trace("ws.health", map[string]any{"n": len(infra), "asOf": at})
			s.emit(map[string]any{"type": "health", "hostId": s.host(), "infra": infra, "asOf": at})
		} else {
			s.emit(map[string]any{"type": "health", "hostId": s.host(), "infra": map[string]any{}, "asOf": 0})
		}

	case "pull":
		var req struct {
			ID         json.RawMessage `json:"id"`
			Collection string          `json:"collection"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onPull(req.ID, req.Collection)

	case "create_session":
		var req struct {
			Options          SessionOptions `json:"options"`
			RequestID        string         `json:"requestId"`
			CWD              string         `json:"cwd"`
			Title            string         `json:"title"`
			Model            string         `json:"model"`
			YOLO             bool           `json:"yolo"`
			SessionKind      string         `json:"sessionKind"`
			HarnessAssistant bool           `json:"harnessAssistant"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.YOLO && strings.TrimSpace(req.Options.Access) == "" {
			req.Options.Access = "full"
		}
		sessionKind := strings.TrimSpace(req.SessionKind)
		if isAppBuilderSession(sessionKind) {
			s.error("", req.RequestID, "App builder sessions must be created via create_app")
			return
		}
		if sessionKind == "" && req.HarnessAssistant {
			sessionKind = SessionKindHarnessAssist
		}
		if !isHarnessAssistantSession(sessionKind) {
			sessionKind = ""
		}
		if s.admin.createSessionWithKind(req.CWD, req.Title, req.Model, req.Options, sessionKind, req.RequestID) {
			if !isHarnessAssistantSession(sessionKind) {
				_ = s.rememberSelection(req.Model, req.Options)
			}
		}

	case "delete_session":
		var req struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.admin.purgeSession(req.SessionID)

	case "rename_session":
		var req struct {
			SessionID string `json:"sessionId"`
			Title     string `json:"title"`
		}
		_ = json.Unmarshal(raw, &req)
		title := strings.TrimSpace(req.Title)
		if req.SessionID == "" || title == "" {
			return
		}
		if runes := []rune(title); len(runes) > 120 {
			title = string(runes[:120])
		}
		res := s.sessions.route(req.SessionID, false)
		if res.Error != "" {
			return
		}
		rr := make(chan any, 1)
		select {
		case res.Inbox <- Envelope{Payload: renameMsg{Title: title, Reply: rr}}:
		case <-time.After(replyTimeout):
			return
		}
		select {
		case result := <-rr:
			if err, ok := result.(error); ok {
				s.error(req.SessionID, "", err.Error())
				return
			}
			s.emit(map[string]any{"type": "session_renamed", "hostId": s.host(), "sessionId": req.SessionID, "title": title})
		case <-time.After(replyTimeout):
		}

	case "toggle_pin":
		var req struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			select {
			case res.Inbox <- Envelope{Payload: togglePinMsg{}}:
			case <-time.After(replyTimeout):
			}
		}

	case "set_todos_open":
		var req struct {
			SessionID string `json:"sessionId"`
			Open      bool   `json:"open"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.SessionID != "" {
			if res := s.sessions.route(req.SessionID, false); res.Error == "" {
				select {
				case res.Inbox <- Envelope{Payload: todosOpenMsg{Open: req.Open}}:
				case <-time.After(replyTimeout):
				}
			}
		}

	case "configure_session":
		var req struct {
			SessionID string         `json:"sessionId"`
			Model     string         `json:"model"`
			Options   SessionOptions `json:"options"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			select {
			case res.Inbox <- Envelope{Payload: configureMsg{Model: req.Model, Options: req.Options}}:
			case <-time.After(replyTimeout):
			}
		}
		// The host half (rememberSelection — read back via `pull config`)
		// runs on the host lane at admission time (V2-006, see dispatch).

	case "set_skills", "update_skills":
		// Granular skill edit: per-skill set/unset of active + usable plus a
		// full reorder. The daemon answers with a complete skills snapshot
		// (session_data) and never validates skill/mode compatibility.
		var req struct {
			SessionID string                         `json:"sessionId"`
			Set       map[string]skills.SessionSkill `json:"set"`
			Unset     []string                       `json:"unset"`
			Order     []string                       `json:"order"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			select {
			case res.Inbox <- Envelope{Payload: skillsUpdateMsg{Set: req.Set, Unset: req.Unset, Order: req.Order}}:
			case <-time.After(replyTimeout):
			}
		}

	case "set_goal", "pause_goal", "resume_goal", "clear_goal", "get_goal":
		s.onGoalWSCommand(base.Type, raw)

	case "queue_add":
		var req struct {
			SessionID     string          `json:"sessionId"`
			Text          string          `json:"text"`
			Model         string          `json:"model"`
			YOLO          bool            `json:"yolo"`
			Options       *SessionOptions `json:"options"`
			Delivery      string          `json:"delivery"`
			AttachmentIDs []string        `json:"attachmentIds"`
		}
		_ = json.Unmarshal(raw, &req)
		s.actorQueueOp(req.SessionID, queueOpMsg{Op: "add", Text: req.Text, Model: req.Model, YOLO: req.YOLO, Options: req.Options, Delivery: req.Delivery, AttachmentIDs: req.AttachmentIDs})
	case "queue_remove":
		var req struct {
			SessionID string `json:"sessionId"`
			QueueID   string `json:"queueId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.actorQueueOp(req.SessionID, queueOpMsg{Op: "remove", ID: req.QueueID})
	case "queue_update":
		// attachmentIds contract (queue_update): omitted or null = the
		// item's attachments are UNCHANGED; [] clears them; [ids] replaces
		// them. The full-item form (a list, even empty) also applies `text`
		// ("" clears it); the partial form (no list) applies `text` only
		// when non-empty. A text-only edit MUST omit the field — sending
		// the draft's shorter list would silently drop the attachments the
		// draft never loaded. The pointer keeps omitted distinct from [].
		var req struct {
			SessionID     string    `json:"sessionId"`
			QueueID       string    `json:"queueId"`
			Text          string    `json:"text"`
			YOLO          bool      `json:"yolo"`
			AttachmentIDs *[]string `json:"attachmentIds"`
		}
		_ = json.Unmarshal(raw, &req)
		var ids []string
		if req.AttachmentIDs != nil {
			ids = *req.AttachmentIDs
		}
		s.actorQueueOp(req.SessionID, queueOpMsg{Op: "update", ID: req.QueueID, Text: req.Text, YOLO: req.YOLO, AttachmentIDs: ids})
	case "queue_send_now":
		var req struct {
			SessionID string `json:"sessionId"`
			QueueID   string `json:"queueId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onQueueSendNow(req.SessionID, req.QueueID)
	case "queue_cancel_send":
		var req struct {
			SessionID string `json:"sessionId"`
			QueueID   string `json:"queueId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onQueueCancelSend(req.SessionID, req.QueueID)
	case "queue_interrupt_now":
		var req struct {
			SessionID string `json:"sessionId"`
			QueueID   string `json:"queueId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onQueueInterruptNow(req.SessionID, req.QueueID)
	case "queue_reorder":
		var req struct {
			SessionID string   `json:"sessionId"`
			QueueIDs  []string `json:"queueIds"`
		}
		_ = json.Unmarshal(raw, &req)
		s.actorQueueOp(req.SessionID, queueOpMsg{Op: "reorder", IDs: req.QueueIDs})
	case "queue_clear":
		var req struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.actorQueueOp(req.SessionID, queueOpMsg{Op: "clear"})

	case "fork_session":
		var req struct {
			SessionID     string          `json:"sessionId"`
			Index         int             `json:"index"`
			RequestID     string          `json:"requestId"`
			EditText      string          `json:"editText"`
			EditModel     string          `json:"model"`
			YOLO          bool            `json:"yolo"`
			Options       *SessionOptions `json:"options"`
			AttachmentIDs []string        `json:"attachmentIds"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.EditText != "" {
			// Fork&resend (edit + resend in a copy): rides the ATOMIC
			// primitive (the row is durable in the fork before its turn).
			// Compat: `index` is a raw row index -> resolve its turn id.
			turnID := req.Index
			if rec := s.readFullRecord(req.SessionID); rec != nil && req.Index >= 0 && req.Index < len(rec.Messages) {
				turnID = rec.Messages[req.Index].TurnIndex
			}
			s.onForkAndResend(req.SessionID, req.RequestID, forkAndResendMsg{
				TurnID: turnID, Text: req.EditText, AttachmentIDs: req.AttachmentIDs,
				Model: req.EditModel, YOLO: req.YOLO, Options: req.Options,
			})
			return
		}
		s.onFork(req.SessionID, req.Index, req.RequestID, req.EditText, req.EditModel, req.YOLO, req.AttachmentIDs, req.Options)

	case "regenerate":
		var req struct {
			SessionID string          `json:"sessionId"`
			Index     int             `json:"index"`
			Text      string          `json:"text"`
			Model     string          `json:"model"`
			YOLO      bool            `json:"yolo"`
			Options   *SessionOptions `json:"options"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onRegenerate(req.SessionID, req.Index, req.Text, req.Model, req.YOLO, req.Options)

	case "edit_message":
		var req struct {
			SessionID     string          `json:"sessionId"`
			RequestID     string          `json:"requestId"`
			Index         int             `json:"index"`
			Text          string          `json:"text"`
			Model         string          `json:"model"`
			Regen         bool            `json:"regenerate"`
			YOLO          bool            `json:"yolo"`
			Options       *SessionOptions `json:"options"`
			AttachmentIDs *[]string       `json:"attachmentIds"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.Regen {
			// Regenerate/discard&resend rides the ATOMIC primitive now (turn
			// id resolved from the row index below).
			s.onEditMessage(req.SessionID, req.RequestID, req.Index, req.Text, req.Model, req.Regen, req.YOLO, req.AttachmentIDs, req.Options)
			return
		}
		s.onEditMessage(req.SessionID, req.RequestID, req.Index, req.Text, req.Model, req.Regen, req.YOLO, req.AttachmentIDs, req.Options)

	case "discard_and_resend":
		// ATOMIC discard&resend / regenerate (turnId = the boundary turn's
		// index). Reply event always: discard_and_resend_result.
		var req struct {
			SessionID     string          `json:"sessionId"`
			TurnID        int             `json:"turnId"`
			Text          string          `json:"text"`
			Model         string          `json:"model"`
			YOLO          bool            `json:"yolo"`
			Options       *SessionOptions `json:"options"`
			AttachmentIDs []string        `json:"attachmentIds"`
			RequestID     string          `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onDiscardAndResend(req.SessionID, req.RequestID, discardAndResendMsg{
			TurnID: req.TurnID, Text: req.Text, AttachmentIDs: req.AttachmentIDs,
			Model: req.Model, YOLO: req.YOLO, Options: req.Options,
		})

	case "fork_and_resend":
		// Fork the prefix ABOVE the turn + start a turn there with Text.
		// Reply event always: fork_and_resend_result.
		var req struct {
			SessionID     string          `json:"sessionId"`
			TurnID        int             `json:"turnId"`
			Text          string          `json:"text"`
			Model         string          `json:"model"`
			YOLO          bool            `json:"yolo"`
			Options       *SessionOptions `json:"options"`
			AttachmentIDs []string        `json:"attachmentIds"`
			RequestID     string          `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onForkAndResend(req.SessionID, req.RequestID, forkAndResendMsg{
			TurnID: req.TurnID, Text: req.Text, AttachmentIDs: req.AttachmentIDs,
			Model: req.Model, YOLO: req.YOLO, Options: req.Options,
		})

	case "create_project":
		var req struct {
			RequestID string `json:"requestId"`
			Path      string `json:"path"`
			Name      string `json:"name"`
		}
		_ = json.Unmarshal(raw, &req)
		reply := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projCreateMsg{Path: req.Path, Name: req.Name, Reply: reply}}:
		case <-time.After(replyTimeout):
			return
		}
		select {
		case r := <-reply:
			if m, ok := r.(map[string]any); ok {
				m["requestId"] = req.RequestID
				s.emit(m)
			}
		case <-time.After(replyTimeout):
		}

	case "delete_project":
		var req struct {
			ProjectID string `json:"projectId"`
		}
		_ = json.Unmarshal(raw, &req)
		reply := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projDeleteMsg{ProjectID: req.ProjectID, Reply: reply}}:
		case <-time.After(replyTimeout):
			return
		}
		select {
		case r := <-reply:
			if m, ok := r.(map[string]any); ok {
				s.emit(m)
			}
		case <-time.After(replyTimeout):
		}

	case "set_project_collapsed":
		var req struct {
			ProjectID string `json:"projectId"`
			Collapsed bool   `json:"collapsed"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.ProjectID != "" {
			select {
			case s.projects.inbox <- Envelope{Payload: projCollapseMsg{ProjectID: req.ProjectID, Collapsed: req.Collapsed}}:
			case <-time.After(replyTimeout):
			}
		}

	case "bg_cancel":
		var req struct {
			JobID     string `json:"jobId"`
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		// Ownership check (dashboard parity with the model path's
		// bgSupervisor.cancelJob): a frame may only cancel a job of the
		// session it names. The job's owner comes from the supervisor via
		// bgQueryMsg before anything is cancelled. Unowned/unknown jobs and
		// session-less frames are refused (fail closed).
		if req.SessionID == "" {
			s.error("", "", "bg_cancel: sessionId is required")
			return
		}
		owner, found := "", false
		qreply := make(chan any, 1)
		select {
		case s.bg.inbox <- Envelope{Payload: bgQueryMsg{JobID: req.JobID, Reply: qreply}}:
		case <-s.bg.done:
			s.error(req.SessionID, "", "bg supervisor unreachable")
			return
		case <-time.After(replyTimeout):
			s.error(req.SessionID, "", "bg supervisor unreachable")
			return
		}
		select {
		case r := <-qreply:
			if q, ok := r.(bgQueryResult); ok && q.Found {
				owner, found = q.Owner, true
			}
		case <-s.bg.done:
			s.error(req.SessionID, "", "bg supervisor unreachable")
			return
		case <-time.After(replyTimeout):
			s.error(req.SessionID, "", "bg supervisor unreachable")
			return
		}
		if !found || req.SessionID == "" || owner != req.SessionID {
			s.error(req.SessionID, "", fmt.Sprintf("bg_cancel: no background task %q in this session", req.JobID))
			return
		}
		creply := make(chan any, 1)
		select {
		case s.bg.inbox <- Envelope{Payload: bgCancelMsg{JobID: req.JobID, By: "user", Reply: creply}}:
		case <-s.bg.done:
			return
		case <-time.After(replyTimeout):
			return
		}
		select {
		case <-creply:
		case <-s.bg.done:
		case <-time.After(replyTimeout):
		}

	case "tool_approval_response":
		var req struct {
			Always    bool   `json:"always"`
			SessionID string `json:"sessionId"`
			CallID    string `json:"callId"`
			Approved  bool   `json:"approved"`
			Decision  string `json:"decision"`
			RuleScope string `json:"ruleScope"`
			Feedback  string `json:"feedback"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onApprovalResponse(req.SessionID, req.CallID, req.Approved, req.Always, req.Decision, req.RuleScope, req.Feedback)

	case "question_response":
		var req struct {
			SessionID  string     `json:"sessionId"`
			QuestionID string     `json:"questionId"`
			Answers    [][]string `json:"answers"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			select {
			case res.Inbox <- Envelope{SessionID: req.SessionID, Payload: questionResponseMsg{ID: req.QuestionID, Answers: req.Answers}}:
			case <-time.After(replyTimeout):
			}
		}

	case "convert_response":
		var req struct {
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
			Text      string `json:"text"`
			Error     string `json:"error"`
		}
		_ = json.Unmarshal(raw, &req)
		if res := s.sessions.route(req.SessionID, false); res.Error == "" {
			select {
			case res.Inbox <- Envelope{SessionID: req.SessionID, Payload: convertResponseMsg{id: req.RequestID, text: req.Text, err: req.Error}}:
			case <-time.After(replyTimeout):
			}
		}

	case "upload_attachment":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			Name      string `json:"name"`
			Mime      string `json:"mime"`
			Data      string `json:"data"`
			Text      string `json:"text"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onUploadAttachment(req.RequestID, req.SessionID, req.Name, req.Mime, req.Data, req.Text)

	case "get_attachment":
		var req struct {
			RequestID    string `json:"requestId"`
			SessionID    string `json:"sessionId"`
			AttachmentID string `json:"attachmentId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onGetAttachment(req.RequestID, req.SessionID, req.AttachmentID)

	case "get_session_image":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			Path      string `json:"path"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onGetSessionImage(req.RequestID, req.SessionID, req.Path)

	case "browse_project_files":
		var req struct {
			RequestID  string `json:"requestId"`
			ProjectID  string `json:"projectId"`
			SessionID  string `json:"sessionId"`
			Path       string `json:"path"`
			ShowHidden bool   `json:"showHidden"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onBrowseProjectFiles(req.RequestID, req.ProjectID, req.SessionID, req.Path, req.ShowHidden)

	case "get_session_file_range":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
			Path      string `json:"path"`
			HasRange  bool   `json:"hasRange"`
			Start     int64  `json:"start"`
			End       int64  `json:"end"`
			Suffix    int64  `json:"suffix"`
			HeadOnly  bool   `json:"headOnly"`
		}
		_ = json.Unmarshal(raw, &req)
		ctx, token := s.registerFileReadCancel(req.RequestID)
		defer s.finishFileReadCancel(req.RequestID, token)
		s.onGetSessionFileRangeWithContext(ctx, sessionFileRangeRequest{
			RequestID: req.RequestID,
			SessionID: req.SessionID,
			ProjectID: req.ProjectID,
			Path:      req.Path,
			HasRange:  req.HasRange,
			Start:     req.Start,
			End:       req.End,
			Suffix:    req.Suffix,
			HeadOnly:  req.HeadOnly,
		})

	case "get_session_file":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
			Path      string `json:"path"`
		}
		_ = json.Unmarshal(raw, &req)
		ctx, token := s.registerFileReadCancel(req.RequestID)
		defer s.finishFileReadCancel(req.RequestID, token)
		s.onGetSessionFileWithContext(ctx, req.RequestID, req.SessionID, req.ProjectID, req.Path)

	case "cancel_file_read":
		var req struct {
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.cancelFileRead(req.RequestID)

	case "get_widget":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			WidgetID  string `json:"widgetId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onGetWidget(req.RequestID, req.SessionID, req.WidgetID)

	case "search_files":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
			Query     string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onSearchFiles(req.RequestID, req.SessionID, req.ProjectID, req.Query)

	case "search":
		var req struct {
			Query     string `json:"query"`
			Limit     int    `json:"limit"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onSearchWithContext(context.Background(), req.Query, req.Limit, req.RequestID)

	case "get_blob":
		var req struct {
			SHA256    string `json:"sha256"`
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onGetBlob(req.SHA256, req.RequestID, req.SessionID)

	case "browse_folders":
		var req struct {
			Path      string `json:"path"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		path, parent, folders, err := browseFolders(req.Path)
		response := map[string]any{"type": "folders", "hostId": s.host(), "requestId": req.RequestID, "path": path, "parent": parent, "folders": folders}
		if err != nil {
			response["error"] = err.Error()
		}
		s.emit(response)

	case "check_workspace":
		var req struct {
			RequestID string `json:"requestId"`
			SessionID string `json:"sessionId"`
			ProjectID string `json:"projectId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onCheckWorkspace(req.RequestID, req.SessionID, req.ProjectID)

	case "get_turn_changes":
		var req struct {
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.onGetTurnChanges(req.SessionID, req.RequestID)

	case "update_config":
		s.onUpdateConfig(raw)

	case "get_secrets":
		s.onGetSecrets(raw)

	case "secrets_setup":
		s.onSecretsSetup(raw)

	case "secrets_unlock":
		s.onSecretsUnlock(raw)

	case "secrets_lock":
		s.onSecretsLock(raw)

	case "secrets_change_password":
		s.onSecretsChangePassword(raw)

	case "secrets_reset":
		s.onSecretsReset(raw)

	case "secrets_recover":
		s.onSecretsRecover(raw)

	case "set_secrets":
		s.onSetSecrets(raw)

	case "secrets_unlock_cancel":
		s.onSecretsUnlockCancel(raw)

	case "secrets_key_exchange":
		s.onSecretsKeyExchange(raw)

	case "secrets_sealed":
		s.onSecretsSealed(raw)

	case "plugin_install", "plugin_set_enabled", "plugin_uninstall", "plugin_set_variables",
		"plugin_validate", "plugin_refresh", "get_plugin_detail", "get_plugin_logo",
		"set_workspace_trust",
		"skill_validate", "skill_upsert", "skill_delete", "skill_set_enabled",
		"skill_set_plugin_enabled_all", "get_skill_detail",
		"mcp_upsert_server", "mcp_remove_server", "mcp_set_enabled", "mcp_update_tool_policy",
		"mcp_set_variables", "mcp_refresh_server", "get_mcp_server_detail",
		"mcp_oauth_start", "mcp_oauth_complete", "mcp_oauth_signout":
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return
		}
		switch base.Type {
		case "skill_validate":
			s.onSkillValidate(m)
		case "skill_upsert":
			s.onSkillUpsert(m)
		case "skill_delete":
			s.onSkillDelete(m)
		case "skill_set_enabled":
			s.onSkillSetEnabled(m)
		case "skill_set_plugin_enabled_all":
			s.onSkillSetPluginEnabledAll(m)
		case "get_skill_detail":
			s.onGetSkillDetail(m)
		case "plugin_install":
			s.onPluginInstall(m)
		case "plugin_set_enabled":
			s.onPluginSetEnabled(m)
		case "plugin_uninstall":
			s.onPluginUninstall(m)
		case "plugin_set_variables":
			s.onPluginSetVariables(m)
		case "plugin_validate":
			s.onPluginValidate(m)
		case "plugin_refresh":
			s.onPluginRefresh(m)
		case "get_plugin_detail":
			s.onGetPluginDetail(m)
		case "get_plugin_logo":
			s.onGetPluginLogo(m)
		case "set_workspace_trust":
			s.onSetWorkspaceTrust(m)
		case "mcp_upsert_server":
			s.onMCPUpsertServer(m)
		case "mcp_remove_server":
			s.onMCPRemoveServer(m)
		case "mcp_set_enabled":
			s.onMCPSetEnabled(m)
		case "mcp_update_tool_policy":
			s.onMCPUpdateToolPolicy(m)
		case "mcp_set_variables":
			s.onMCPSetVariables(m)
		case "mcp_refresh_server":
			s.onMCPRefreshServer(m)
		case "get_mcp_server_detail":
			s.onGetMCPServerDetail(m)
		case "mcp_oauth_start":
			s.onMCPOAuthStart(m)
		case "mcp_oauth_complete":
			s.onMCPOAuthComplete(m)
		case "mcp_oauth_signout":
			s.onMCPOAuthSignOut(m)
		}

	case "daemon_update_check":
		// Async only: checkForUpdates fetches the manifest and broadcasts
		// daemon_update at the end (dispatch must never block the read loop).
		if s.updates != nil {
			go s.updates.checkForUpdates("manual")
		}
	case "daemon_update_apply":
		// Brutal update: clean slot -> fetch app -> spawn
		// --update-start (SIGKILLs us, copies slot, runs app --update,
		// watches fail/done). Failure before the spawn aborts in place,
		// the serving WS is never dropped.
		if s.updates != nil {
			go s.updates.beginHandoff()
		}
	case "daemon_update_toggle":
		var treq struct {
			Enabled bool `json:"enabled"`
		}
		_ = json.Unmarshal(raw, &treq)
		if s.updates != nil {
			s.updates.setAutoUpdate(treq.Enabled)
			go s.updates.checkForUpdates("toggle")
		}
	case "debug_mirror":
		// E2E forensics: report what the daemon's own download path resolves
		// (gateway base from slot config, manifest version from the daemon's
		// poll, app asset bytes head). Never fails the caller.
		if s.updates != nil {
			go s.updates.debugMirror(raw)
		}
	case "get_session_debug":
		var req struct {
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.handleGetSessionDebug(req.SessionID, req.RequestID)
	case "preview_prompt":
		var req struct {
			SessionID string `json:"sessionId"`
			Text      string `json:"text"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		s.handlePreviewPrompt(req.SessionID, req.Text, req.RequestID)
	case "test_mcp":
		// Removed (MCP deleted): silent no-op. Emitting a replyTo-less
		// error would toast on the generic handler for no user benefit.
		_ = base
	}
}

// ---- command implementations ----

func (s *wsServer) onPrompt(sessionID, text string, attachmentIDs []string, model string, yolo bool, options *SessionOptions, midTurnDelivery, requestID string) {
	text = core.SanitizeUserText(text)
	if s.secretsStore().IsLocked() {
		if names := extractAnySecretPlaceholders(text); len(names) > 0 {
			s.emit(map[string]any{
				"type":        "secrets_unlock_required",
				"hostId":      s.host(),
				"sessionId":   sessionID,
				"requestId":   requestID,
				"reason":      "prompt",
				"secretNames": names,
			})
			s.emit(map[string]any{
				"type":      "error",
				"hostId":    s.host(),
				"sessionId": sessionID,
				"requestId": requestID,
				"replyTo":   "prompt",
				"code":      "secrets_locked",
				"error":     "Secrets vault is locked",
				"message":   "Secrets vault is locked",
			})
			return
		}
	}
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		s.error(sessionID, requestID, "Session not found")
		return
	}
	// Slash commands are worker-side concerns in v2 (compact/clear/jail/goal):
	// resolve them here against a refresh round-trip.
	if strings.HasPrefix(text, "/") {
		if isGoalSlashCommand(text) {
			now := time.Now()
			if s.sessions != nil {
				if clk := s.sessions.getTestGoalClock(); clk != nil {
					now = clk()
				}
			}
			parsed, parseErr := core.ParseGoalCommand(text, now)
			if parseErr != nil {
				s.error(sessionID, requestID, parseErr.Error())
				return
			}
			s.sendGoalCmd(res, sessionID, requestID, goalCmdMsg{
				Op:              parsed.Action,
				RawPrompt:       parsed.RawPrompt,
				TimeSpec:        parsed.TimeSpec,
				HasTimeSpec:     parsed.HasTimeSpec && !parsed.ClearDeadline,
				ClearDeadline:   parsed.ClearDeadline,
				DeadlineAt:      parsed.DeadlineAt,
				TotalDurationMs: parsed.TotalDurationMs,
				AttachmentIDs:   attachmentIDs,
				Model:           model,
				YOLO:            yolo,
				Options:         options,
				FromSlash:       true,
				SlashRaw:        text,
			})
			return
		}
		if s.onSlashCommand(res, sessionID, text) {
			return
		}
		if rewritten, ok := s.tryPluginSkillSlashCommand(res, sessionID, text); ok {
			text = rewritten
		}
	}
	resolvedDelivery := strings.TrimSpace(midTurnDelivery)
	if resolvedDelivery == "" && s.cfg != nil {
		if cfg := s.cfg.load(); cfg != nil {
			resolvedDelivery = cfg.Settings.MidTurnSend
		}
	}
	resolvedDelivery = normalizeDelivery(resolvedDelivery)
	reply := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: userPromptMsg{
		Text: text, AttachmentIDs: attachmentIDs, Model: model, YOLO: yolo,
		Options: options, MidTurnDelivery: resolvedDelivery, Reply: reply,
	}}:
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
		return
	}
	select {
	case r := <-reply:
		if pr, ok := r.(promptResult); ok {
			if pr.Error != "" {
				s.error(sessionID, requestID, pr.Error)
			} else if requestID != "" {
				ev := map[string]any{"type": "prompt_accepted", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "queued": pr.Queued}
				if pr.Delivery != "" {
					ev["delivery"] = pr.Delivery
				}
				if pr.Interrupting {
					ev["interrupting"] = true
				}
				s.emit(ev)
			}
		}
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Prompt confirmation timed out; reload the session before retrying")
	}
}

func (s *wsServer) actorQueueOp(sessionID string, op queueOpMsg) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	op.Reply = make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: op}:
	case <-time.After(replyTimeout):
		return
	}
	select {
	case r := <-replyOf(op):
		if qr, ok := r.(queueOpResult); ok {
			if qr.Error != "" {
				s.error(sessionID, "", qr.Error)
				return
			}
			s.emit(map[string]any{"type": "session_queue", "hostId": s.host(), "sessionId": sessionID, "queue": queuePayload(qr.Items)})
		}
	case <-time.After(replyTimeout):
	}
}

func replyOf(op queueOpMsg) chan any { return op.Reply }

func (s *wsServer) onQueueSendNow(sessionID, queueID string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: queueSendNowMsg{QueueID: queueID}}:
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onQueueCancelSend(sessionID, queueID string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: queueCancelSendMsg{QueueID: queueID}}:
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onQueueInterruptNow(sessionID, queueID string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: queueInterruptNowMsg{QueueID: queueID}}:
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onApprovalResponse(sessionID, callID string, approved, always bool, decision ...string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	var dec, ruleScope, feedback string
	if len(decision) > 0 {
		dec = decision[0]
	}
	if len(decision) > 1 {
		ruleScope = decision[1]
	}
	if len(decision) > 2 {
		feedback = strings.TrimSpace(decision[2])
	}
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: approvalResponseMsg{ID: callID, Approved: approved, Always: always, Decision: dec, RuleScope: ruleScope, Feedback: feedback}}:
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onPull(id json.RawMessage, collection string) {
	reply := func(items []map[string]any, errMsg string) {
		msg := map[string]any{"type": "pull-response", "hostId": s.host(), "id": id, "collection": collection}
		if errMsg != "" {
			msg["error"] = errMsg
		} else {
			msg["items"] = items
		}
		s.emit(msg)
	}
	switch collection {
	case "projects":
		replyCh := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projListMsg{Reply: replyCh}}:
		case <-time.After(replyTimeout):
			reply(nil, "projects busy")
			return
		}
		select {
		case r := <-replyCh:
			if items, ok := r.([]map[string]any); ok {
				reply(items, "")
			} else {
				reply(nil, "projects busy")
			}
		case <-time.After(replyTimeout):
			reply(nil, "projects busy")
		}
	case "sessions":
		items, err := s.sessions.mirrorSummaries()
		if err != nil {
			reply(nil, err.Error())
		} else {
			reply(items, "")
		}
	case "config":
		cfg := s.cfg.load()
		settings := defaultConfig().Settings
		var last *ModelSelection
		name := ""
		if cfg != nil {
			settings = normalizedHarness(cfg.Settings)
			last = cfg.LastSelection
			name = cfg.Name
		}
		secConfigured, secLocked, secCount := s.secretsStore().Status()
		reply([]map[string]any{{
			"id": "daemon", "revision": configRevision(cfg),
			"storageVersion": migrations.CurrentVersion,
			"settings":       settings, "lastSelection": last,
			"mcpServers": map[string]any{}, "skills": skillsListing(),
			"skillErrors":              skillLoadErrors(),
			"skillFileErrors":          skillFileErrorsListing(),
			"skillTemplates":           skillTemplatesListing(),
			"name":                     name,
			"secretsConfigured":        secConfigured,
			"secretsLocked":            secLocked,
			"secretsCount":             secCount,
			"secretsRev":               s.secretsStore().Revision(),
			"secretsRecoveryAvailable": s.secretsStore().RecoveryAvailable(),
		}}, "")
	case "plugins":
		if s.plugins == nil {
			reply([]map[string]any{}, "")
			return
		}
		reply(s.plugins.pullPayload(s.host()), "")
	case "mcps":
		if s.mcpSup == nil {
			reply([]map[string]any{}, "")
			return
		}
		reply(s.mcpSup.pullPayload(s.host()), "")
	case "apps":
		if s.appsSup == nil {
			reply([]map[string]any{}, "")
			return
		}
		reply(s.appsSup.PullPayload(s.host()), "")
	default:
		reply(nil, "unknown collection")
	}
}

func (s *wsServer) onFork(sessionID string, index int, requestID, editText, editModel string, yolo bool, attachmentIDs []string, options ...*SessionOptions) {
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	res := s.sessions.route(sessionID, true)
	if res.Error != "" {
		s.error(sessionID, requestID, "Session not found")
		return
	}
	newID := "sess_" + randomID8() + randomID8()
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: forkReqMsg{NewID: newID, Keep: index, Title: "", Reply: rr}}:
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
		return
	}
	var fr forkResult
	select {
	case r := <-rr:
		var ok bool
		fr, ok = r.(forkResult)
		if !ok || fr.Error != "" {
			msg := "Fork failed"
			if ok {
				msg = fr.Error
			}
			s.error(sessionID, requestID, msg)
			return
		}
		// The actor wrote the forked file; route it to emit session_forked.
		nres := s.sessions.route(fr.NewID, true)
		if nres.Error != "" {
			s.error(sessionID, requestID, "Fork failed")
			return
		}
		nr := make(chan any, 1)
		select {
		case nres.Inbox <- Envelope{Payload: readReqMsg{What: "sessionData", Reply: nr}}:
		case <-time.After(replyTimeout):
			s.error(sessionID, requestID, "Fork failed")
			return
		}
		select {
		case r2 := <-nr:
			if rd, ok := r2.(readResult); ok && rd.Error == "" {
				if p, ok := rd.Payload.(map[string]any); ok {
					s.emit(map[string]any{"type": "session_forked", "requestId": requestID, "hostId": s.host(), "session": p})
					s.notifyChange("sessions")
					if strings.TrimSpace(editText) != "" || attachmentIDs != nil {
						keepIdx := 0
						if forkRec := s.readRecord(fr.NewID); forkRec != nil {
							keepIdx = forkRec.globalMsgCount()
						}
						s.truncateAndRun(fr.NewID, keepIdx, editText, editModel, yolo, attachmentIDs, opt)
					}
					return
				}
			}
			s.error(sessionID, requestID, "Fork failed")
		case <-time.After(replyTimeout):
			s.error(sessionID, requestID, "Fork failed")
		}
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
	}
}

func (s *wsServer) onRegenerate(sessionID string, index int, text, model string, yolo bool, options ...*SessionOptions) {
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	// Last user message at/before index, drop it + tail, re-run with its text.
	rec := s.readFullRecord(sessionID)
	if rec == nil {
		return
	}
	upper := index
	if upper >= len(rec.Messages) || upper < 0 {
		upper = len(rec.Messages) - 1
	}
	userIdx := -1
	userText := ""
	for i := upper; i >= 0; i-- {
		if rec.Messages[i].Role == provider.RoleUser {
			var parts []string
			for _, c := range rec.Messages[i].Content {
				if tb, ok := c.(provider.TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
					parts = append(parts, tb.Text)
				}
			}
			if len(parts) > 0 {
				userText = core.StripLeadingSystemPrompt(strings.Join(parts, "\n"))
				userIdx = i
				break
			}
		}
	}
	if userText == "" && strings.TrimSpace(text) != "" {
		userText = core.StripLeadingSystemPrompt(strings.TrimSpace(text))
	}
	if userIdx < 0 || userText == "" {
		s.emit(map[string]any{"type": "discard_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "ok": false, "error": "no user message to regenerate"})
		return
	}
	// Regenerate rides the ATOMIC primitive (empty text = reuse original).
	s.onDiscardAndResend(sessionID, "", discardAndResendMsg{
		TurnID: rec.Messages[userIdx].TurnIndex,
		Model:  model, YOLO: yolo, Options: opt,
		AttachmentIDs: messageAttachmentIDs(rec.Messages[userIdx], rec.Attachments),
	})
}

func (s *wsServer) onEditMessage(sessionID, requestID string, index int, text, model string, regen bool, yolo bool, attachmentIDs *[]string, options ...*SessionOptions) {
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	// Every failure path answers the client (edit_message_result): a silent
	// return used to lose the user's edited text forever (the frontend had
	// already dropped its edit buffer).
	fail := func(err string) {
		s.emit(map[string]any{"type": "edit_message_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": err})
	}
	rec := s.readFullRecord(sessionID)
	if rec == nil {
		fail("session not found")
		return
	}
	if index < 0 || index >= len(rec.Messages) {
		fail("stale message index — the transcript changed; try again")
		return
	}
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		fail(res.Error)
		return
	}
	// Must be idle.
	repCh := make(chan any, 1)
	select {
	case res.Control <- watchdogPingMsg{Reply: repCh}:
	case <-time.After(replyTimeout):
		fail("session busy")
		return
	}
	state := ""
	select {
	case r := <-repCh:
		if rep, ok := r.(watchdogReport); ok {
			state = rep.State
		}
	case <-time.After(replyTimeout):
		fail("session busy")
		return
	}
	if state != stateIdle {
		fail("Stop the current turn before editing")
		return
	}
	msg := rec.Messages[index]
	if msg.Role != provider.RoleUser {
		fail("only user messages can be edited")
		return
	}
	text = core.SanitizeUserText(text)
	ids := messageAttachmentIDs(msg, rec.Attachments)
	if attachmentIDs != nil {
		ids = *attachmentIDs
	}
	if err := validateAttachmentIDs(rec, ids); err != nil {
		fail(err.Error())
		return
	}
	if strings.TrimSpace(text) == "" && len(ids) == 0 {
		fail("Message cannot be empty")
		return
	}
	if regen {
		// Discard&resend rides the ATOMIC primitive: the turn id is the
		// boundary row's turn (index -> TurnIndex).
		s.onDiscardAndResend(sessionID, requestID, discardAndResendMsg{
			TurnID: msg.TurnIndex, Text: text, AttachmentIDs: ids,
			Model: model, YOLO: yolo, Options: opt,
		})
		return
	}
	er := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: editApplyMsg{Index: index, Text: text, AttachmentIDs: ids, Reply: er}}:
	case <-time.After(replyTimeout):
		fail("session busy")
		return
	}
	select {
	case r := <-er:
		if er2, ok := r.(editApplyResult); ok && er2.Error == "" {
			s.notifyChange("sessions")
			s.emit(map[string]any{"type": "edit_message_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": true})
		} else if ok && er2.Error != "" {
			fail(er2.Error)
		}
	case <-time.After(replyTimeout):
		fail("session busy")
	}
}

// onDiscardAndResend routes the ATOMIC discard&resend to the actor and
// ALWAYS answers the client (discard_and_resend_result): no silent
// returns — a failure keeps the user's edit text on screen.
func (s *wsServer) onDiscardAndResend(sessionID, requestID string, msg discardAndResendMsg) {
	if s.secretsStore().IsLocked() {
		if names := extractAnySecretPlaceholders(msg.Text); len(names) > 0 {
			s.emit(map[string]any{
				"type":        "secrets_unlock_required",
				"hostId":      s.host(),
				"sessionId":   sessionID,
				"requestId":   requestID,
				"reason":      "prompt",
				"secretNames": names,
			})
			s.emit(map[string]any{
				"type":      "discard_and_resend_result",
				"hostId":    s.host(),
				"sessionId": sessionID,
				"requestId": requestID,
				"ok":        false,
				"code":      "secrets_locked",
				"error":     "Secrets vault is locked",
			})
			return
		}
	}
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		s.emit(map[string]any{"type": "discard_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": res.Error})
		return
	}
	msg.Reply = make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: msg}:
	case <-time.After(replyTimeout):
		s.emit(map[string]any{"type": "discard_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": "session busy"})
		return
	}
	select {
	case r := <-msg.Reply:
		dr, _ := r.(discardResendResult)
		s.emit(map[string]any{"type": "discard_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": dr.Error == "", "error": dr.Error, "queued": dr.Queued})
	case <-time.After(replyTimeout):
		s.emit(map[string]any{"type": "discard_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": "session busy"})
	}
}

// onForkAndResend routes fork&resend and ALWAYS answers (fork_and_resend_result).
func (s *wsServer) onForkAndResend(sessionID, requestID string, msg forkAndResendMsg) {
	if s.secretsStore().IsLocked() {
		if names := extractAnySecretPlaceholders(msg.Text); len(names) > 0 {
			s.emit(map[string]any{
				"type":        "secrets_unlock_required",
				"hostId":      s.host(),
				"sessionId":   sessionID,
				"requestId":   requestID,
				"reason":      "prompt",
				"secretNames": names,
			})
			s.emit(map[string]any{
				"type":      "fork_and_resend_result",
				"hostId":    s.host(),
				"sessionId": sessionID,
				"requestId": requestID,
				"ok":        false,
				"code":      "secrets_locked",
				"error":     "Secrets vault is locked",
			})
			return
		}
	}
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		s.emit(map[string]any{"type": "fork_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": res.Error})
		return
	}
	msg.Reply = make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: msg}:
	case <-time.After(replyTimeout):
		s.emit(map[string]any{"type": "fork_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": "session busy"})
		return
	}
	select {
	case r := <-msg.Reply:
		fr, _ := r.(forkResendResult)
		s.emit(map[string]any{"type": "fork_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": fr.Error == "", "error": fr.Error, "newSessionId": fr.NewID})
	case <-time.After(replyTimeout):
		s.emit(map[string]any{"type": "fork_and_resend_result", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "ok": false, "error": "session busy"})
	}
}

func (s *wsServer) readRecord(sessionID string) *SessionRecord {
	if s.sessions == nil {
		if rec, _, err := newDiskStore(s.dataDir).loadSessionHotFused(sessionID, false); err == nil {
			return rec
		}
		return nil
	}
	res := s.sessions.route(sessionID, true)
	if res.Error != "" {
		if res.Error == "invalid session id" || res.Error == "session unavailable" {
			return nil
		}
		if s.dataDir != "" && !sessionPurged(s.dataDir, sessionID) && !s.sessions.isDeleted(sessionID) {
			st := newDiskStore(s.dataDir)
			if st.v2.HasV2Session(sessionID) || st.v2.HasLegacySession(sessionID) {
				if rec, _, err := st.loadSessionHotFused(sessionID, false); err == nil {
					return rec
				}
			}
		}
		return nil
	}
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{Payload: readReqMsg{What: "data", Reply: rr}}:
	case <-time.After(replyTimeout):
		// Fall back to disk (passivated or busy).
		if rec, _, err := newDiskStore(s.dataDir).loadSessionHotFused(sessionID, false); err == nil {
			return rec
		}
		return nil
	}
	select {
	case r := <-rr:
		if rd, ok := r.(readResult); ok && rd.Error == "" {
			if rec, ok := rd.Payload.(*SessionRecord); ok {
				return rec
			}
		}
	case <-time.After(replyTimeout):
	}
	if rec, _, err := newDiskStore(s.dataDir).loadSessionHotFused(sessionID, false); err == nil {
		return rec
	}
	return nil
}

// readFullRecord returns a 0-based full SessionRecord when raw global message
// index lookup is required (regenerate, edit_message, fork_session with editText).
func (s *wsServer) readFullRecord(sessionID string) *SessionRecord {
	rec := s.readRecord(sessionID)
	if rec == nil {
		return nil
	}
	if rec.HotBaseMsgIdx == 0 {
		return rec
	}
	full, err := newDiskStore(s.dataDir).loadSession(sessionID)
	if err != nil || full == nil {
		return rec
	}
	if rec.HotBaseMsgIdx <= len(full.Messages) {
		merged := make([]provider.Message, 0, rec.HotBaseMsgIdx+len(rec.Messages))
		merged = append(merged, full.Messages[:rec.HotBaseMsgIdx]...)
		merged = append(merged, rec.Messages...)
		full.Messages = merged
		full.TotalMsgs = len(merged)
	}
	full.Attachments = rec.Attachments
	full.Compaction = rec.Compaction
	return full
}

// truncateAndRun is the ATOMIC edit-and-run (audit bug 43): one actor
// message does cut + insert + start in a single durable commit. The old
// two-step (editRegenerateMsg then userPromptMsg) could lose the edit text
// when the second leg failed after a persisted truncation.
func (s *wsServer) truncateAndRun(sessionID string, index int, text, model string, yolo bool, attachmentIDs []string, options ...*SessionOptions) {
	var opt *SessionOptions
	if len(options) > 0 {
		opt = options[0]
	}
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		return
	}
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: truncateAndRunMsg{Keep: index, Text: text, AttachmentIDs: attachmentIDs, Model: model, YOLO: yolo, Options: opt, Reply: rr}}:
	case <-time.After(replyTimeout):
		s.error(sessionID, "", "Session busy")
		return
	}
	select {
	case r := <-rr:
		if tr, ok := r.(truncateRunResult); ok && tr.Error != "" {
			s.error(sessionID, "", tr.Error)
		}
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onSlashCommand(res spawnResult, sessionID, text string) bool {
	// v2 slash subset: /clear /compact /jail /unjail /help. /skills /mcp gone.
	// Command names are case-insensitive, matching the frontend's router
	// (`/Compact` must not become a billed model turn).
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	command := strings.ToLower(fields[0])
	switch command {
	case "/clear":
		// Handled by the frontend (new conversation = UI-only). Nothing to
		// do here — the old path started an EMPTY turn (the model answered
		// a blank prompt).
		return true
	case "/compact":
		select {
		case res.Inbox <- Envelope{SessionID: sessionID, Payload: compactNowMsg{}}:
		case <-time.After(replyTimeout):
		}
		return true
	case "/jail", "/unjail", "/auto", "/ask", "/full":
		var msg jailMsg
		msg.Command = command
		switch command {
		case "/auto", "/jail":
			msg.Jail = true
			msg.Access = "auto"
		case "/ask":
			msg.Jail = true
			msg.Access = "ask"
		case "/full", "/unjail":
			msg.Jail = false
			msg.Access = "full"
		}
		select {
		case res.Inbox <- Envelope{SessionID: sessionID, Payload: msg}:
		case <-time.After(replyTimeout):
		}
		return true
	case "/help":
		// v1 parity: /help is a transcript turn (user command + canned
		// assistant reply), not a transient toast. The frontend and the
		// black-box tests both rely on it as a deterministic, model-free
		// way to seed a [user, assistant] pair.
		s.slashReply(sessionID, text, "### Indirect Code Slash Commands\n"+
			"- `/goal [duration] <objective>` — Activate or live-edit Goal Mode (also `/goal pause`, `/goal resume`, `/goal status`, `/goal clear`)\n"+
			"- `/compact` — Summarize and compact conversation to free up context\n"+
			"- `/clear` — Start a fresh blank session (history is kept)\n"+
			"- `/auto` — Smart sandboxed autonomy (prompts on risky/outside actions)\n"+
			"- `/ask` — Ask for approval mode (prompts before tool actions)\n"+
			"- `/full` — Full host access without sandbox restrictions\n"+
			"- `/jail` — Lock session sandbox (alias for `/auto`)\n"+
			"- `/unjail` — Unlock session sandbox (alias for `/full`)")
		return true
	}
	return false
}

func isGoalSlashCommand(text string) bool {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	return lower == "/goal" || strings.HasPrefix(lower, "/goal ") || strings.HasPrefix(lower, "/goal\t") || strings.HasPrefix(lower, "/goal\n")
}

func (s *wsServer) onGoalWSCommand(cmdType string, raw []byte) {
	var req struct {
		SessionID       string          `json:"sessionId"`
		RequestID       string          `json:"requestId"`
		Prompt          string          `json:"prompt"`
		Text            string          `json:"text"`
		TimeSpec        string          `json:"timeSpec"`
		Time            string          `json:"time"`
		ClearDeadline   bool            `json:"clearDeadline"`
		Replace         bool            `json:"replace,omitempty"`
		DeadlineAt      int64           `json:"deadlineAt"`
		TotalDurationMs int64           `json:"totalDurationMs"`
		AttachmentIDs   []string        `json:"attachmentIds"`
		Model           string          `json:"model"`
		YOLO            bool            `json:"yolo"`
		Options         *SessionOptions `json:"options"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return
	}
	if req.SessionID == "" {
		s.error("", req.RequestID, "Session not found")
		return
	}
	res := s.sessions.route(req.SessionID, cmdType == "get_goal")
	if res.Error != "" {
		s.error(req.SessionID, req.RequestID, "Session not found")
		return
	}
	var op string
	switch cmdType {
	case "set_goal":
		op = "set"
	case "pause_goal":
		op = "pause"
	case "resume_goal":
		op = "resume"
	case "clear_goal":
		op = "clear"
	case "get_goal":
		op = "get"
	default:
		return
	}
	rawPrompt := strings.TrimSpace(req.Prompt)
	if rawPrompt == "" {
		rawPrompt = strings.TrimSpace(req.Text)
	}
	timeSpec := strings.TrimSpace(req.TimeSpec)
	if timeSpec == "" {
		timeSpec = strings.TrimSpace(req.Time)
	}
	s.sendGoalCmd(res, req.SessionID, req.RequestID, goalCmdMsg{
		Op:              op,
		RawPrompt:       rawPrompt,
		TimeSpec:        timeSpec,
		HasTimeSpec:     timeSpec != "",
		ClearDeadline:   req.ClearDeadline,
		Replace:         req.Replace,
		DeadlineAt:      req.DeadlineAt,
		TotalDurationMs: req.TotalDurationMs,
		AttachmentIDs:   req.AttachmentIDs,
		Model:           req.Model,
		YOLO:            req.YOLO,
		Options:         req.Options,
	})
}

func (s *wsServer) sendGoalCmd(res spawnResult, sessionID, requestID string, msg goalCmdMsg) {
	reply := make(chan any, 1)
	msg.Reply = reply
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: msg}:
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
		return
	}
	select {
	case r := <-reply:
		gr, ok := r.(goalCmdResult)
		if !ok {
			s.error(sessionID, requestID, "Goal command failed")
			return
		}
		if gr.Error != "" {
			s.error(sessionID, requestID, gr.Error)
			return
		}
		ev := map[string]any{
			"type":      "goal_data",
			"hostId":    s.host(),
			"sessionId": sessionID,
			"op":        msg.Op,
			"goal":      gr.Goal,
		}
		if gr.Message != "" {
			ev["message"] = gr.Message
		}
		if requestID != "" {
			ev["requestId"] = requestID
		}
		s.emit(ev)
		if msg.FromSlash && requestID != "" {
			s.emit(map[string]any{
				"type":      "prompt_accepted",
				"hostId":    s.host(),
				"sessionId": sessionID,
				"requestId": requestID,
				"queued":    false,
			})
		}
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Goal command timed out")
	}
}

// tryPluginSkillSlashCommand handles `/<plugin>:<skill> [prompt]` slash
// invocations: activates the matching plugin skill on the session (respecting
// disableSlashCommand and Workspace Trust) and returns the rewritten user
// prompt text for normal turn submission.
func (s *wsServer) tryPluginSkillSlashCommand(res spawnResult, sessionID, text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return text, false
	}
	first := trimmed
	rest := ""
	if idx := strings.IndexAny(trimmed, " \t\r\n"); idx >= 0 {
		first = trimmed[:idx]
		rest = strings.TrimSpace(trimmed[idx+1:])
	}
	skillName := strings.TrimPrefix(first, "/")
	if !strings.Contains(skillName, ":") {
		return text, false
	}

	// Read session CWD so trusted workspace plugin skills resolve cleanly.
	cwd := ""
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: readReqMsg{What: "summary", Reply: rr}}:
		select {
		case r := <-rr:
			if rd, ok := r.(readResult); ok {
				switch v := rd.Payload.(type) {
				case SessionSummary:
					cwd = v.CWD
				case map[string]any:
					cwd = stringField(v, "cwd")
				}
			}
		case <-time.After(replyTimeout):
		}
	case <-time.After(replyTimeout):
	}
	if s.plugins != nil && cwd != "" {
		s.plugins.RefreshWorkspace(cwd)
	}

	store := skillRegistry().allWithWorkspace(s.plugins, cwd)
	sk, ok := store[skillName]
	if !ok || sk.DisableSlashCommand || sk.Base {
		return text, false
	}
	if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
		return text, false
	}

	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{sk.Name: {Active: true}},
	}}:
	case <-time.After(replyTimeout):
		return text, false
	}

	if rest == "" {
		return fmt.Sprintf("Use the %s skill to assist with this request.", sk.Name), true
	}
	return rest, true
}

// slashReply appends a deterministic user/assistant pair to the transcript
// (no model call) and pushes the tail to clients. Kept actor-owned so the
// record stays single-writer; v1 did the same under the session lock.
func (s *wsServer) slashReply(sessionID, command, reply string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		s.error(sessionID, "", "Session not found")
		return
	}
	er := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: slashReplyMsg{Command: core.SanitizeUserText(command), Reply: reply, Ack: er}}:
	case <-time.After(replyTimeout):
		s.error(sessionID, "", "Session busy")
		return
	}
	select {
	case <-er:
	case <-time.After(replyTimeout):
	}
}

func (s *wsServer) onUploadAttachment(requestID, sessionID, name, mime, data, text string) {
	res := s.sessions.route(sessionID, false)
	if res.Error != "" {
		s.error(sessionID, requestID, "Session not found")
		return
	}
	rr := make(chan any, 1)
	select {
	case res.Inbox <- Envelope{SessionID: sessionID, Payload: attachUploadMsg{Name: name, Mime: mime, Data: data, Text: text, Reply: rr}}:
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
		return
	}
	select {
	case r := <-rr:
		if ar, ok := r.(attachUploadResult); ok {
			if ar.Error != "" {
				s.error(sessionID, requestID, ar.Error)
				return
			}
			s.emit(map[string]any{"type": "attachment_uploaded", "requestId": requestID, "hostId": s.host(), "sessionId": sessionID, "attachment": ar.Attachment})
		}
	case <-time.After(replyTimeout):
		s.error(sessionID, requestID, "Session busy")
	}
}

func (s *wsServer) onGetAttachment(requestID, sessionID, attachmentID string) {
	emitErr := func(errMsg string) {
		ev := map[string]any{
			"type":         "attachment_data",
			"hostId":       s.host(),
			"sessionId":    sessionID,
			"attachmentId": attachmentID,
			"error":        errMsg,
		}
		if requestID != "" {
			ev["requestId"] = requestID
		}
		s.emit(ev)
	}
	if s.dataDir != "" && sessionID != "" && (sessionPurged(s.dataDir, sessionID) || (s.sessions != nil && s.sessions.isDeleted(sessionID))) {
		emitErr("session was deleted")
		return
	}
	rec := s.readRecord(sessionID)
	if rec == nil {
		emitErr("session not found")
		return
	}
	for _, a := range rec.Attachments {
		if a.ID != attachmentID {
			continue
		}
		// v1 parity: the payload carries the file bytes (base64) plus the
		// extracted text. v2 emitted only the ref, so clients got no data.
		payload := map[string]any{"id": a.ID, "name": a.Name, "mime": a.Mime, "size": a.Size}
		if data, err := os.ReadFile(a.Path); err == nil {
			payload["data"] = base64.StdEncoding.EncodeToString(data)
		}
		if a.TextPath != "" {
			if text, err := os.ReadFile(a.TextPath); err == nil {
				chars := []rune(string(text))
				if len(chars) > 256*1024 {
					chars = chars[:256*1024]
					payload["textTruncated"] = true
				}
				payload["text"] = string(chars)
			}
		}
		ev := map[string]any{"type": "attachment_data", "hostId": s.host(), "sessionId": sessionID, "attachment": payload}
		if requestID != "" {
			ev["requestId"] = requestID
		}
		s.emit(ev)
		return
	}
	emitErr("attachment not found")
}

func (s *wsServer) onSearchFiles(requestID, sessionID, projectID, query string) {
	root := ""
	if sessionID != "" {
		if rec := s.readRecord(sessionID); rec != nil {
			root = rec.CWD
		}
	}
	if root == "" && projectID != "" {
		reply := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projListMsg{Reply: reply}}:
		case <-time.After(replyTimeout):
		}
		select {
		case r := <-reply:
			if items, ok := r.([]map[string]any); ok {
				for _, it := range items {
					if it["id"] == projectID {
						root, _ = it["path"].(string)
					}
				}
			}
		case <-time.After(replyTimeout):
		}
	}
	payload := map[string]any{"type": "file_matches", "hostId": s.host(), "requestId": requestID, "sessionId": sessionID, "files": []string{}}
	if root == "" {
		payload["error"] = "Select an available project to mention files"
	} else if files, truncated, err := mentionFiles(root, query); err != nil {
		payload["error"] = "Could not search this workspace"
	} else {
		payload["files"] = files
		payload["truncated"] = truncated
	}
	s.emit(payload)
}

func (s *wsServer) onSearchWithContext(ctx context.Context, query string, limit int, requestID string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	emitResults := func(results []any) {
		if ctx.Err() != nil {
			return
		}
		if results == nil {
			results = []any{}
		}
		ev := map[string]any{
			"type":    "search_results",
			"hostId":  s.host(),
			"query":   query,
			"results": results,
		}
		if requestID != "" {
			ev["requestId"] = requestID
		}
		s.emit(ev)
	}

	trimmed := strings.TrimSpace(query)
	if len([]rune(trimmed)) < 2 {
		emitResults([]any{})
		return
	}
	if ctx.Err() != nil {
		return
	}

	eng := s.searchEngine
	if eng == nil && s.sessions != nil {
		eng = s.sessions.searchRef()
	}
	tempOpen := false
	if eng == nil && s.dataDir != "" {
		var err error
		eng, err = searchindex.Open(filepath.Join(s.dataDir, "search"))
		if err != nil {
			emitResults([]any{})
			return
		}
		tempOpen = true
	}
	if tempOpen {
		defer func() { _ = eng.Close() }()
	}
	if eng == nil {
		emitResults([]any{})
		return
	}

	isDeleted := func(id string) bool {
		return sessionPurged(s.dataDir, id) || (s.sessions != nil && s.sessions.isDeleted(id))
	}

	// Synchronous catch-up for any cold/seeded sessions not yet indexed in BM25F.
	st := newDiskStore(s.dataDir)
	for _, sid := range st.listSessionIDs() {
		if ctx.Err() != nil {
			return
		}
		if isDeleted(sid) {
			continue
		}
		maxTurn, ok := eng.HasSession(sid)
		if !ok {
			indexColdSessionIntoSearchFenced(st, eng, sid, isDeleted)
			continue
		}
		if maxTurn < 0 {
			hasTurns := st.v2.HasLegacySession(sid)
			if !hasTurns && st.v2.HasV2Session(sid) {
				if entries, err := st.v2.ReadTurnIndex(sid); err == nil && len(entries) > 0 {
					hasTurns = true
				}
			}
			if hasTurns && !isDeleted(sid) {
				indexColdSessionIntoSearchFenced(st, eng, sid, isDeleted)
			}
		}
	}

	hits, err := eng.Search(ctx, searchindex.Query{
		Text:  trimmed,
		Limit: limit,
	})
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	if err != nil {
		emitResults([]any{})
		return
	}

	results := make([]any, 0, len(hits))
	for _, h := range hits {
		if isDeleted(h.SessionID) {
			continue
		}
		item := map[string]any{
			"sessionId":  h.SessionID,
			"title":      h.Title,
			"cwd":        h.CWD,
			"updatedAt":  h.UpdatedAt,
			"snippet":    h.Snippet,
			"matchCount": h.MatchCount,
			"score":      h.Score,
			"field":      h.Field,
		}
		if h.MessageIdx >= 0 {
			item["messageIdx"] = h.MessageIdx
		}
		if h.TurnIndex >= 0 {
			item["turnIndex"] = h.TurnIndex
		}
		results = append(results, item)
	}
	emitResults(results)
}

func (s *wsServer) enqueueMediaRead(fn func(), onBusy func()) {
	s.mediaMu.Lock()
	if len(s.mediaQueue) >= tuneDispatchQueue {
		s.mediaMu.Unlock()
		s.mediaBusy.Add(1)
		if onBusy != nil {
			onBusy()
		}
		return
	}
	s.mediaQueue = append(s.mediaQueue, fn)
	start := !s.mediaDispatching
	if start {
		s.mediaDispatching = true
		s.bgWg.Add(1)
	}
	s.mediaMu.Unlock()
	if start {
		go s.drainMediaQueue()
	}
}

func (s *wsServer) drainMediaQueue() {
	defer s.bgWg.Done()
	sem := s.mediaSem()
	for {
		sem <- struct{}{}
		s.mediaMu.Lock()
		if len(s.mediaQueue) == 0 {
			s.mediaDispatching = false
			s.mediaMu.Unlock()
			<-sem
			return
		}
		fn := s.mediaQueue[0]
		s.mediaQueue[0] = nil
		s.mediaQueue = s.mediaQueue[1:]
		empty := len(s.mediaQueue) == 0
		if empty {
			s.mediaQueue = nil
			s.mediaDispatching = false
		}
		s.bgWg.Add(1)
		s.mediaMu.Unlock()

		go func(run func()) {
			defer s.bgWg.Done()
			defer func() { <-sem }()
			run()
		}(fn)

		if empty {
			return
		}
	}
}

func (s *wsServer) drainBlobQueue() {
	defer s.bgWg.Done()
	sem := s.sem()
	for {
		sem <- struct{}{}
		s.blobMu.Lock()
		if len(s.blobQueue) == 0 {
			s.blobDispatching = false
			s.blobMu.Unlock()
			<-sem
			return
		}
		item := s.blobQueue[0]
		s.blobQueue[0] = blobReq{}
		s.blobQueue = s.blobQueue[1:]
		empty := len(s.blobQueue) == 0
		if empty {
			s.blobQueue = nil
			s.blobDispatching = false
		}
		s.bgWg.Add(1)
		s.blobMu.Unlock()

		go func(r blobReq) {
			defer s.bgWg.Done()
			defer func() { <-sem }()
			s.onGetBlob(r.sha256, r.requestID, r.sessionID)
		}(item)

		if empty {
			return
		}
	}
}

func (s *wsServer) onGetBlob(sha256Hex, requestID, sessionID string) {
	ev := map[string]any{
		"type":   "blob_data",
		"hostId": s.host(),
		"sha256": sha256Hex,
	}
	if requestID != "" {
		ev["requestId"] = requestID
	}
	if sessionID != "" {
		ev["sessionId"] = sessionID
	}
	if sessionID != "" && (sessionPurged(s.dataDir, sessionID) || (s.sessions != nil && s.sessions.isDeleted(sessionID))) {
		ev["error"] = "session was deleted"
		s.emit(ev)
		return
	}
	if strings.TrimSpace(sha256Hex) == "" || s.dataDir == "" {
		ev["error"] = "invalid blob sha256"
		s.emit(ev)
		return
	}
	data, mediaType, err := newDiskStore(s.dataDir).cas.GetBlob(sha256Hex)
	if err != nil {
		ev["error"] = err.Error()
		s.emit(ev)
		return
	}
	ev["mediaType"] = mediaType
	ev["data"] = base64.StdEncoding.EncodeToString(data)
	s.emit(ev)
}

func (s *wsServer) onCheckWorkspace(requestID, sessionID, projectID string) {
	cwd := ""
	if sessionID != "" {
		if rec := s.readRecord(sessionID); rec != nil {
			cwd = rec.CWD
		}
	}
	if cwd == "" && projectID != "" {
		reply := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projListMsg{Reply: reply}}:
		case <-time.After(replyTimeout):
		}
		select {
		case r := <-reply:
			if items, ok := r.([]map[string]any); ok {
				for _, it := range items {
					if it["id"] == projectID {
						cwd, _ = it["path"].(string)
					}
				}
			}
		case <-time.After(replyTimeout):
		}
	}
	if cwd == "" {
		return
	}
	info := inspectWorkspace(cwd)
	s.emit(map[string]any{"type": "workspace_status", "requestId": requestID, "hostId": s.host(), "workspace": map[string]any{"status": info.Status, "path": cwd}})
}

func (s *wsServer) onGetTurnChanges(sessionID, requestID string) {
	// Ask the actor first: it serves committed balloons PLUS the live
	// preview of the running turn. A mid-turn refresh must not replace the
	// floating live balloon with an empty committed list (the balloon
	// vanished until the next tool event repainted it).
	res := s.sessions.route(sessionID, true)
	if res.Error == "" {
		rr := make(chan any, 1)
		select {
		case res.Inbox <- Envelope{Payload: readReqMsg{What: "turnChanges", Reply: rr}}:
			select {
			case r := <-rr:
				if rd, ok := r.(readResult); ok && rd.Error == "" {
					if out, ok := rd.Payload.(map[string]any); ok {
						msg := map[string]any{"type": "turn_changes", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID}
						for k, v := range out {
							msg[k] = v
						}
						s.emit(msg)
						return
					}
				}
			case <-time.After(replyTimeout):
			}
		case <-time.After(replyTimeout):
		}
	}
	// Fallback (passivated/busy): disk state, committed balloons only.
	rec := s.readRecord(sessionID)
	if rec == nil {
		return
	}
	s.emit(map[string]any{"type": "turn_changes", "hostId": s.host(), "sessionId": sessionID, "requestId": requestID, "balloons": fileBalloonPayloads(rec.FileBalloons)})
}

func (s *wsServer) onUpdateConfig(raw []byte) {
	var req struct {
		RequestID        string         `json:"requestId"`
		ExpectedRevision *string        `json:"expectedRevision"`
		Settings         map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": "Invalid config update: " + err.Error()})
		return
	}
	// v2: settings only (mcpServers/skills ignored — removed domains).
	// Serialize the read-modify-save-store sequence (audit bug 75): without
	// this, a concurrent rememberSelection copies the pre-update config and
	// its save silently drops this update (or vice versa).
	s.cfg.writeLock().Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			s.cfg.writeLock().Unlock()
		}
	}()
	cfg := s.cfg.load()
	if cfg == nil {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": "no config"})
		return
	}
	currentRevision := configRevision(cfg)
	if req.ExpectedRevision != nil && *req.ExpectedRevision != currentRevision {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": "Configuration changed; reload settings before saving"})
		return
	}
	next := *cfg
	// Deep-copy slice so a failed patch cannot alias cfg.Settings.PermissionRules.
	if len(cfg.Settings.PermissionRules) > 0 {
		next.Settings.PermissionRules = append(cfg.Settings.PermissionRules[:0:0], cfg.Settings.PermissionRules...)
	}
	if err := applySettingsMap(&next.Settings, req.Settings); err != nil {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": "Invalid agent settings: " + err.Error()})
		return
	}
	if err := validateEditableConfig(&next); err != nil {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": err.Error()})
		return
	}
	next.Settings = normalizedHarness(next.Settings)
	cfgDir := s.configDir
	if cfgDir == "" {
		cfgDir = s.dataDir
	}
	if err := saveDaemonConfig(cfgDir, &next); err != nil {
		s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": false, "error": err.Error()})
		return
	}
	// Disk is the durable source of truth. Publish the new pointer only after
	// the atomic save succeeds, so a failed write cannot leave RAM ahead of
	// the next daemon restart.
	s.cfg.store(&next)
	unlocked = true
	s.cfg.writeLock().Unlock()
	s.emit(map[string]any{"type": "config_updated", "requestId": req.RequestID, "hostId": s.host(), "success": true, "revision": configRevision(&next)})
	s.notifyChange("config")
	if s.sessions != nil {
		s.sessions.notifyResidentsConfigPolicyChanged()
	}
}

func (s *wsServer) secretsStore() *secretsStore {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.secrets != nil {
		return s.secrets
	}
	dir := s.configDir
	if dir == "" {
		dir = s.dataDir
	}
	st := newSecretsStore(dir)
	st.SetRecoveryClient(newGatewayRecoveryClient(s.cfg))
	s.secrets = st
	if s.sessions != nil && s.sessions.secrets == nil {
		s.sessions.secrets = st
	}
	return st
}

func (s *wsServer) secretsTransportStore() *secretsTransportStore {
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if s.secretsTransport != nil {
		return s.secretsTransport
	}
	dir := s.configDir
	if dir == "" {
		dir = s.dataDir
	}
	st := newSecretsTransportStore(dir)
	s.secretsTransport = st
	return st
}

func (s *wsServer) clearSecretsTransport() {
	if s == nil {
		return
	}
	s.secretsMu.Lock()
	tr := s.secretsTransport
	s.secretsMu.Unlock()
	if tr != nil {
		tr.ClearAll()
	}
}

func (s *wsServer) emitSecretsData(requestID string, configured, locked, recoveryAvailable bool, entries []SecretEntry, errMsg string) {
	count := 0
	if configured && !locked {
		count = len(entries)
	}
	ev := map[string]any{
		"type":              "secrets_data",
		"hostId":            s.host(),
		"requestId":         requestID,
		"configured":        configured,
		"locked":            locked,
		"recoveryAvailable": configured && recoveryAvailable,
		"count":             count,
		"error":             errMsg,
	}
	if configured && !locked {
		if entries == nil {
			entries = []SecretEntry{}
		}
		ev["secrets"] = entries
	}
	s.emit(ev)
}

func (s *wsServer) emitUnlockResolved(woken []secretUnlockSnapshot, outcome string) {
	for _, w := range woken {
		s.emit(map[string]any{
			"type":      "secrets_unlock_resolved",
			"hostId":    s.host(),
			"sessionId": w.SessionID,
			"requestId": w.RequestID,
			"outcome":   outcome,
		})
	}
}

type secretsOpResult struct {
	configured        bool
	locked            bool
	recoveryAvailable bool
	entries           []SecretEntry
	errMsg            string
	changed           bool
	woken             []secretUnlockSnapshot
	wakeOutcome       string
	clearTransport    bool
	resetTransport    bool
}

func (s *wsServer) executeSecretsOp(op, password, currentPassword, newPassword, recoveryKey string, secrets []SecretEntry) secretsOpResult {
	store := s.secretsStore()
	switch op {
	case "get_secrets":
		cfg, locked, entries := store.State()
		return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: entries}
	case "secrets_setup":
		entries, err := store.Setup(password)
		if err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		return secretsOpResult{configured: true, locked: false, recoveryAvailable: store.RecoveryAvailable(), entries: entries, changed: true}
	case "secrets_unlock":
		entries, err := store.Unlock(password)
		if err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		woken := store.WakeAllWaiters("unlocked")
		return secretsOpResult{configured: true, locked: false, recoveryAvailable: store.RecoveryAvailable(), entries: entries, changed: true, woken: woken, wakeOutcome: "unlocked"}
	case "secrets_lock":
		store.Lock()
		cfg, locked, entries := store.State()
		return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: entries, changed: true, clearTransport: true}
	case "secrets_change_password":
		entries, err := store.ChangePassword(currentPassword, newPassword)
		if err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		return secretsOpResult{configured: true, locked: false, recoveryAvailable: store.RecoveryAvailable(), entries: entries, changed: true}
	case "secrets_recover":
		entries, err := store.Recover(recoveryKey, newPassword)
		if err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		woken := store.WakeAllWaiters("unlocked")
		return secretsOpResult{configured: true, locked: false, recoveryAvailable: store.RecoveryAvailable(), entries: entries, changed: true, woken: woken, wakeOutcome: "unlocked"}
	case "secrets_reset":
		if err := store.Reset(); err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		woken := store.WakeAllWaiters("reset")
		return secretsOpResult{configured: false, locked: false, recoveryAvailable: false, changed: true, woken: woken, wakeOutcome: "reset", resetTransport: true}
	case "set_secrets":
		saved, err := store.SetSecrets(secrets)
		if err != nil {
			cfg, locked, cur := store.State()
			return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: err.Error()}
		}
		return secretsOpResult{configured: true, locked: false, recoveryAvailable: store.RecoveryAvailable(), entries: saved, changed: true}
	default:
		cfg, locked, cur := store.State()
		return secretsOpResult{configured: cfg, locked: locked, recoveryAvailable: store.RecoveryAvailable(), entries: cur, errMsg: "Unsupported secrets operation"}
	}
}

func (s *wsServer) applySecretsPostEffects(res secretsOpResult, broadcastStatusOnly bool) {
	if res.resetTransport {
		s.secretsTransportStore().ResetKey()
	} else if res.clearTransport {
		s.clearSecretsTransport()
	}
	if len(res.woken) > 0 && res.wakeOutcome != "" {
		s.emitUnlockResolved(res.woken, res.wakeOutcome)
	}
	if broadcastStatusOnly && (res.clearTransport || res.resetTransport) && res.errMsg == "" {
		// Notify other open browser tabs of lock/reset immediately without secrets array.
		s.emitSecretsData("", res.configured, res.locked, res.recoveryAvailable, nil, "")
	}
	if res.changed {
		s.notifyChange("config")
	}
}

func (s *wsServer) onGetSecrets(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(raw, &req)
	res := s.executeSecretsOp("get_secrets", "", "", "", "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
}

func (s *wsServer) onSecretsSetup(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
		Password  string `json:"password"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		store := s.secretsStore()
		configured, locked, entries := store.State()
		s.emitSecretsData(req.RequestID, configured, locked, store.RecoveryAvailable(), entries, "Invalid request")
		return
	}
	res := s.executeSecretsOp("secrets_setup", req.Password, "", "", "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsUnlock(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
		Password  string `json:"password"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		store := s.secretsStore()
		configured, locked, entries := store.State()
		s.emitSecretsData(req.RequestID, configured, locked, store.RecoveryAvailable(), entries, "Invalid request")
		return
	}
	res := s.executeSecretsOp("secrets_unlock", req.Password, "", "", "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsLock(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(raw, &req)
	res := s.executeSecretsOp("secrets_lock", "", "", "", "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsChangePassword(raw []byte) {
	var req struct {
		RequestID       string `json:"requestId"`
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		store := s.secretsStore()
		configured, locked, entries := store.State()
		s.emitSecretsData(req.RequestID, configured, locked, store.RecoveryAvailable(), entries, "Invalid request")
		return
	}
	res := s.executeSecretsOp("secrets_change_password", "", req.CurrentPassword, req.NewPassword, "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsRecover(raw []byte) {
	var req struct {
		RequestID   string `json:"requestId"`
		RecoveryKey string `json:"recoveryKey"`
		NewPassword string `json:"newPassword"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		store := s.secretsStore()
		configured, locked, entries := store.State()
		s.emitSecretsData(req.RequestID, configured, locked, store.RecoveryAvailable(), entries, "Invalid request")
		return
	}
	res := s.executeSecretsOp("secrets_recover", "", "", req.NewPassword, req.RecoveryKey, nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsReset(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
	}
	_ = json.Unmarshal(raw, &req)
	res := s.executeSecretsOp("secrets_reset", "", "", "", "", nil)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSetSecrets(raw []byte) {
	var req struct {
		RequestID string        `json:"requestId"`
		Secrets   []SecretEntry `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		store := s.secretsStore()
		configured, locked, cur := store.State()
		s.emitSecretsData(req.RequestID, configured, locked, store.RecoveryAvailable(), cur, "Invalid secrets payload")
		return
	}
	res := s.executeSecretsOp("set_secrets", "", "", "", "", req.Secrets)
	s.emitSecretsData(req.RequestID, res.configured, res.locked, res.recoveryAvailable, res.entries, res.errMsg)
	s.applySecretsPostEffects(res, false)
}

func (s *wsServer) onSecretsUnlockCancel(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(raw, &req)
	woken := s.secretsStore().CancelUnlockWaiters(req.RequestID, req.SessionID)
	if len(woken) > 0 {
		s.emitUnlockResolved(woken, "cancelled")
		return
	}
	if req.RequestID != "" || req.SessionID != "" {
		s.emit(map[string]any{
			"type":      "secrets_unlock_resolved",
			"hostId":    s.host(),
			"sessionId": req.SessionID,
			"requestId": req.RequestID,
			"outcome":   "cancelled",
		})
	}
}

func (s *wsServer) onSecretsKeyExchange(raw []byte) {
	var req struct {
		RequestID string `json:"requestId"`
		ClientPub string `json:"clientPub"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_key_exchange",
			"error":     "Invalid key exchange request",
			"message":   "Invalid key exchange request",
		})
		return
	}
	exchangeID, daemonPub, err := s.secretsTransportStore().Exchange(req.ClientPub)
	if err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_key_exchange",
			"error":     err.Error(),
			"message":   err.Error(),
		})
		return
	}
	s.emit(map[string]any{
		"type":       "secrets_key_exchange_ok",
		"hostId":     s.host(),
		"requestId":  req.RequestID,
		"exchangeId": exchangeID,
		"daemonPub":  daemonPub,
	})
}

func (s *wsServer) onSecretsSealed(raw []byte) {
	var req struct {
		RequestID  string `json:"requestId"`
		ExchangeID string `json:"exchangeId"`
		Nonce      string `json:"nonce"`
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"error":     "Invalid sealed request",
			"message":   "Invalid sealed request",
		})
		return
	}
	tKey, ok := s.secretsTransportStore().LookupKey(req.ExchangeID)
	if !ok {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"code":      "secrets_exchange_expired",
			"error":     "Secrets transport session expired",
			"message":   "Secrets transport session expired",
		})
		return
	}
	defer clear(tKey)

	plain, err := decryptSealedSecretsRPC(tKey, req.ExchangeID, req.Nonce, req.Ciphertext)
	if err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"code":      "secrets_sealed_invalid",
			"error":     "Failed to decrypt sealed secrets request",
			"message":   "Failed to decrypt sealed secrets request",
		})
		return
	}
	defer clear(plain)

	var inner struct {
		Op              string        `json:"op"`
		Password        string        `json:"password"`
		CurrentPassword string        `json:"currentPassword"`
		NewPassword     string        `json:"newPassword"`
		RecoveryKey     string        `json:"recoveryKey"`
		Secrets         []SecretEntry `json:"secrets"`
	}
	if err := json.Unmarshal(plain, &inner); err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"error":     "Invalid sealed secrets payload",
			"message":   "Invalid sealed secrets payload",
		})
		return
	}

	res := s.executeSecretsOp(inner.Op, inner.Password, inner.CurrentPassword, inner.NewPassword, inner.RecoveryKey, inner.Secrets)
	count := 0
	if res.configured && !res.locked {
		count = len(res.entries)
	}
	respPayload := map[string]any{
		"op":                inner.Op,
		"configured":        res.configured,
		"locked":            res.locked,
		"recoveryAvailable": res.configured && res.recoveryAvailable,
		"count":             count,
		"error":             res.errMsg,
	}
	if res.configured && !res.locked {
		entries := res.entries
		if entries == nil {
			entries = []SecretEntry{}
		}
		respPayload["secrets"] = entries
	}
	respPlain, err := json.Marshal(respPayload)
	if err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"error":     "Failed to encode sealed response",
			"message":   "Failed to encode sealed response",
		})
		return
	}
	defer clear(respPlain)

	outNonce, outCT, err := encryptSealedSecretsRPC(tKey, req.ExchangeID, respPlain)
	if err != nil {
		s.emit(map[string]any{
			"type":      "error",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"replyTo":   "secrets_sealed",
			"error":     "Failed to encrypt sealed response",
			"message":   "Failed to encrypt sealed response",
		})
		return
	}
	s.emit(map[string]any{
		"type":       "secrets_sealed_data",
		"hostId":     s.host(),
		"requestId":  req.RequestID,
		"exchangeId": req.ExchangeID,
		"nonce":      outNonce,
		"ciphertext": outCT,
	})
	s.applySecretsPostEffects(res, true)
}

// rememberSelection persists the last explicit model/options choice as the
// default for new sessions (v1 parity: pull config exposes lastSelection).
func (s *wsServer) rememberSelection(model string, options SessionOptions) error {
	// Serialize with the other config writers (audit bug 75): same
	// read-modify-save-store sequence as onUpdateConfig — an interleaved
	// save loses the other writer's field.
	s.cfg.writeLock().Lock()
	defer s.cfg.writeLock().Unlock()
	cfg := s.cfg.load()
	if cfg == nil {
		return errors.New("no config")
	}
	if model == "" && cfg.LastSelection != nil {
		model = cfg.LastSelection.Model
	}
	next := *cfg
	// Unlike the persisted SESSION options (whose live selection is
	// SessionRecord.Skills), the remembered default keeps the skill choice:
	// it is how a fresh draft knows which mode skill the user picked last.
	// Unknown and base-only names drop.
	remembered := normalizedOptions(options)
	remembered.Skills = rememberableSkills(options.Skills)
	next.LastSelection = &ModelSelection{Model: model, SessionOptions: remembered}
	cfgDir := s.configDir
	if cfgDir == "" {
		cfgDir = s.dataDir
	}
	if err := saveDaemonConfig(cfgDir, &next); err != nil {
		return err
	}
	s.cfg.store(&next)
	s.notifyChange("config")
	return nil
}

// rememberableSkills filters a create/configure skill choice down to the
// skills the store knows and the user may see (never-usable bases and
// conditional gated subskills drop so AI-loaded subskills never leak into
// future fresh drafts). Always non-nil so the JSON carries [] rather than null.
func rememberableSkills(in []SkillChoice) []SkillChoice {
	out := []SkillChoice{}
	store := skillRegistry().all()
	baseSeen := false
	for _, choice := range in {
		sk, ok := store[choice.Name]
		if !ok {
			continue
		}
		if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
			continue
		}
		if sk.IsGated() {
			continue
		}
		if sk.Base {
			if baseSeen {
				continue
			}
			baseSeen = true
		}
		out = append(out, choice)
	}
	return out
}

func (s *wsServer) handleGetSessionDebug(sessionID, requestID string) {
	hostID := s.host()
	cfg := s.cfg.load()
	var dcfg DaemonConfig
	if cfg != nil {
		dcfg = *cfg
	}

	resp := map[string]any{
		"type":      "session_debug_data",
		"hostId":    hostID,
		"sessionId": sessionID,
		"requestId": requestID,
	}

	if sessionID != "" {
		res := s.sessions.route(sessionID, true)
		if res.Error == "" {
			rr := make(chan any, 1)
			select {
			case res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}:
				select {
				case r := <-rr:
					if rd, ok := r.(readResult); ok && rd.Error == "" {
						if rec, ok := rd.Payload.(*SessionRecord); ok && rec != nil {
							brainDir := s.sessions.disk().ensureBrainDir(rec.ID)
							sysPrompt := systemPromptWithBrain(dcfg, rec.CWD, rec.Options, brainDir, rec.SessionGrants...)
							resp["systemPrompt"] = sysPrompt
							resp["session"] = map[string]any{
								"id":      rec.ID,
								"title":   rec.Title,
								"cwd":     rec.CWD,
								"model":   rec.Model,
								"mode":    rec.Options.Mode,
								"effort":  rec.Options.Effort,
								"access":  rec.Options.Access,
								"status":  rec.Status,
								"pinned":  rec.Pinned,
								"turnSeq": rec.TurnSeq,
							}
							resp["tools"] = buildNativeToolsList(rec.CWD, rec.Options.Mode)
							resp["recentPayloads"] = getSessionDebugPayloads(rec.ID)
							s.emit(resp)
							return
						}
					}
				case <-time.After(replyTimeout):
				}
			case <-time.After(replyTimeout):
			}
		}
	}

	// Fallback when no session found or sessionID is empty
	defaultMode := "agentic"
	defaultSysPrompt := systemPromptWithBrain(dcfg, "", SessionOptions{Mode: defaultMode}, "")
	resp["systemPrompt"] = defaultSysPrompt
	resp["tools"] = buildNativeToolsList("", defaultMode)
	if sessionID != "" {
		resp["recentPayloads"] = getSessionDebugPayloads(sessionID)
	} else {
		resp["recentPayloads"] = []SessionDebugPayload{}
	}
	s.emit(resp)
}

func (s *wsServer) handlePreviewPrompt(sessionID, text, requestID string) {
	hostID := s.host()
	cfg := s.cfg.load()
	var dcfg DaemonConfig
	if cfg != nil {
		dcfg = *cfg
	}

	sendResult := func(p *SessionDebugPayload, errStr string) {
		resp := map[string]any{
			"type":      "preview_prompt_result",
			"hostId":    hostID,
			"sessionId": sessionID,
			"requestId": requestID,
			"simulated": true,
		}
		if errStr != "" {
			resp["error"] = errStr
		} else if p != nil {
			resp["payload"] = p
		}
		s.emit(resp)
	}

	var rec *SessionRecord
	var brainDir string

	if sessionID != "" {
		res := s.sessions.route(sessionID, true)
		if res.Error == "" {
			rr := make(chan any, 1)
			select {
			case res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}:
				select {
				case r := <-rr:
					if rd, ok := r.(readResult); ok && rd.Error == "" {
						if rRec, ok := rd.Payload.(*SessionRecord); ok && rRec != nil {
							rec = rRec
							brainDir = s.sessions.disk().ensureBrainDir(rec.ID)
						}
					}
				case <-time.After(replyTimeout):
				}
			case <-time.After(replyTimeout):
			}
		}
	}

	if rec == nil {
		model := ""
		if cfg != nil && cfg.LastSelection != nil {
			model = cfg.LastSelection.Model
		}
		if model == "" {
			model = "default"
		}
		rec = &SessionRecord{
			ID:      sessionID,
			Model:   model,
			Options: SessionOptions{Mode: "agentic", Effort: "default", Access: "full"},
		}
	}

	payload, err := simulateSessionPromptWithRuntime(dcfg, rec, text, brainDir, s.rootDir(), s.plugins, s.mcpSup)
	if err != nil {
		sendResult(nil, err.Error())
		return
	}
	sendResult(payload, "")
}

func (s *wsServer) onSubagentCommand(cmdType string, raw []byte) {
	reply := func(reqID, parentSID, childSID string, ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "subagent_action_result",
			"hostId":    s.host(),
			"sessionId": parentSID,
			"ok":        ok,
		}
		if reqID != "" {
			ev["requestId"] = reqID
		}
		if childSID != "" {
			ev["childSessionId"] = childSID
		}
		if errMsg != "" {
			ev["error"] = errMsg
		}
		s.emit(ev)
	}

	switch cmdType {
	case "cancel_subagent":
		var req struct {
			SessionID      string `json:"sessionId"`
			ChildSessionID string `json:"childSessionId"`
			Kill           bool   `json:"kill"`
			RequestID      string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.subagents == nil {
			reply(req.RequestID, req.SessionID, req.ChildSessionID, false, "Subagent supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.subagents.CancelSubagent(ctx, req.SessionID, req.ChildSessionID, req.Kill, false); err != nil {
			reply(req.RequestID, req.SessionID, req.ChildSessionID, false, err.Error())
			return
		}
		reply(req.RequestID, req.SessionID, req.ChildSessionID, true, "")

	case "cancel_subagents":
		var req struct {
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.subagents == nil {
			reply(req.RequestID, req.SessionID, "", false, "Subagent supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.subagents.CancelAllSubagents(ctx, req.SessionID, false)
		reply(req.RequestID, req.SessionID, "", true, "")

	case "steer_subagent":
		var req struct {
			SessionID      string `json:"sessionId"`
			ChildSessionID string `json:"childSessionId"`
			Message        string `json:"message"`
			RequestID      string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.subagents == nil {
			reply(req.RequestID, req.SessionID, req.ChildSessionID, false, "Subagent supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.subagents.SteerFromClient(ctx, req.SessionID, req.ChildSessionID, req.Message); err != nil {
			reply(req.RequestID, req.SessionID, req.ChildSessionID, false, err.Error())
			return
		}
		reply(req.RequestID, req.SessionID, req.ChildSessionID, true, "")
	}
}

func isSwarmClientCommand(t string) bool {
	switch t {
	case "get_swarm", "get_swarm_board", "get_swarm_screenshot",
		"swarm_kill_member", "swarm_switch_model", "swarm_steer_member", "swarm_nudge_coordinator":
		return true
	}
	return false
}

func (s *wsServer) onSwarmCommand(cmdType string, raw []byte) {
	actionReply := func(reqID string, ok bool, errMsg string) {
		ev := map[string]any{
			"type":   "swarm_action_result",
			"hostId": s.host(),
			"ok":     ok,
		}
		if reqID != "" {
			ev["requestId"] = reqID
		}
		if errMsg != "" {
			ev["error"] = errMsg
		}
		s.emit(ev)
	}

	switch cmdType {
	case "get_swarm":
		var req struct {
			SessionID string `json:"sessionId"`
			Tail      int    `json:"tail"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		var snap *SwarmStateSnapshot
		if s.swarms != nil && validSessionID(req.SessionID) {
			snap = s.swarms.GetSwarm(req.SessionID, req.Tail)
		}
		ev := map[string]any{
			"type":      "swarm_state",
			"hostId":    s.host(),
			"sessionId": req.SessionID,
			"swarm":     snap,
		}
		if req.RequestID != "" {
			ev["requestId"] = req.RequestID
		}
		s.emit(ev)

	case "get_swarm_board":
		var req struct {
			SessionID string `json:"sessionId"`
			BeforeSeq int    `json:"beforeSeq"`
			Since     int    `json:"since"`
			FromSeq   int    `json:"fromSeq"`
			Limit     int    `json:"limit"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.swarms == nil {
			s.emit(map[string]any{
				"type":        "swarm_board_page",
				"hostId":      s.host(),
				"requestId":   req.RequestID,
				"sessionId":   req.SessionID,
				"swarmId":     req.SessionID,
				"messages":    []SwarmBoardMessage{},
				"hasMore":     false,
				"earliestSeq": 0,
				"headSeq":     0,
			})
			return
		}
		page, swarmID, err := s.swarms.GetSwarmBoard(req.SessionID, req.BeforeSeq, req.Since, req.FromSeq, req.Limit)
		if err != nil {
			s.emit(map[string]any{
				"type":        "swarm_board_page",
				"hostId":      s.host(),
				"requestId":   req.RequestID,
				"sessionId":   req.SessionID,
				"swarmId":     swarmID,
				"messages":    []SwarmBoardMessage{},
				"hasMore":     false,
				"earliestSeq": 0,
				"headSeq":     0,
			})
			return
		}
		s.emit(map[string]any{
			"type":        "swarm_board_page",
			"hostId":      s.host(),
			"requestId":   req.RequestID,
			"sessionId":   req.SessionID,
			"swarmId":     swarmID,
			"messages":    page.Messages,
			"hasMore":     page.HasMore,
			"earliestSeq": page.EarliestSeq,
			"headSeq":     page.HeadSeq,
		})

	case "get_swarm_screenshot":
		var req struct {
			SessionID string `json:"sessionId"`
			Path      string `json:"path"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		sendShotErr := func(swarmID, errMsg string) {
			s.emit(map[string]any{
				"type":      "swarm_screenshot_data",
				"hostId":    s.host(),
				"requestId": req.RequestID,
				"sessionId": req.SessionID,
				"swarmId":   swarmID,
				"path":      req.Path,
				"ok":        false,
				"error":     errMsg,
			})
		}
		if s.swarms == nil {
			sendShotErr("", "Swarm supervisor unavailable")
			return
		}
		if s.swarmShotSem != nil {
			select {
			case s.swarmShotSem <- struct{}{}:
				defer func() { <-s.swarmShotSem }()
			default:
				sendShotErr(req.SessionID, "Host busy")
				return
			}
		}
		swarmID, mediaType, data, sumHex, err := s.swarms.GetSwarmScreenshot(req.SessionID, req.Path)
		if err != nil {
			sendShotErr(swarmID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "swarm_screenshot_data",
			"hostId":    s.host(),
			"requestId": req.RequestID,
			"sessionId": req.SessionID,
			"swarmId":   swarmID,
			"path":      req.Path,
			"ok":        true,
			"mediaType": mediaType,
			"data":      data,
			"sha256":    sumHex,
		})

	case "swarm_kill_member":
		var req struct {
			SessionID string `json:"sessionId"`
			Name      string `json:"name"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.swarms == nil {
			actionReply(req.RequestID, false, "Swarm supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.swarms.KillMemberFromClient(ctx, req.SessionID, req.Name); err != nil {
			actionReply(req.RequestID, false, err.Error())
			return
		}
		actionReply(req.RequestID, true, "")

	case "swarm_switch_model":
		var req struct {
			SessionID string `json:"sessionId"`
			Name      string `json:"name"`
			Model     string `json:"model"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.swarms == nil {
			actionReply(req.RequestID, false, "Swarm supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.swarms.SwitchModelFromClient(ctx, req.SessionID, req.Name, req.Model); err != nil {
			actionReply(req.RequestID, false, err.Error())
			return
		}
		actionReply(req.RequestID, true, "")

	case "swarm_steer_member":
		var req struct {
			SessionID string `json:"sessionId"`
			Name      string `json:"name"`
			Message   string `json:"message"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.swarms == nil {
			actionReply(req.RequestID, false, "Swarm supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.swarms.SteerMemberFromClient(ctx, req.SessionID, req.Name, req.Message); err != nil {
			actionReply(req.RequestID, false, err.Error())
			return
		}
		actionReply(req.RequestID, true, "")

	case "swarm_nudge_coordinator":
		var req struct {
			SessionID string `json:"sessionId"`
			Text      string `json:"text"`
			RequestID string `json:"requestId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.swarms == nil {
			actionReply(req.RequestID, false, "Swarm supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.swarms.NudgeCoordinatorFromClient(ctx, req.SessionID, req.Text); err != nil {
			actionReply(req.RequestID, false, err.Error())
			return
		}
		actionReply(req.RequestID, true, "")
	}
}

func isAppClientCommand(cmd string) bool {
	switch cmd {
	case "create_app",
		"delete_app",
		"clear_app_session",
		"reset_app_data",
		"rollback_app",
		"app_start",
		"app_stop",
		"app_restart",
		"app_logs",
		"app_update_settings",
		"app_get_bundle",
		"app_rpc",
		"app_rpc_cancel",
		"app_subscribe",
		"app_unsubscribe":
		return true
	default:
		return false
	}
}

func (s *wsServer) cancelAllAppRPCs() {
	if s == nil {
		return
	}
	s.appRPCMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.appRPCCancels))
	for id, entry := range s.appRPCCancels {
		if entry != nil && entry.cancel != nil {
			cancels = append(cancels, entry.cancel)
		}
		delete(s.appRPCCancels, id)
	}
	subs := make(map[string]int, len(s.appSubscribed))
	for appID, count := range s.appSubscribed {
		if count > 0 {
			subs[appID] = count
		}
		delete(s.appSubscribed, appID)
	}
	s.appRPCMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	if s.appsSup != nil {
		for appID, count := range subs {
			for i := 0; i < count; i++ {
				s.appsSup.Unsubscribe(appID)
			}
		}
	}
}

func (s *wsServer) onAppCommand(cmdType string, raw []byte) {
	hostID := s.host()
	replyErr := func(respType, requestID, appID, errMsg string) {
		ev := map[string]any{
			"type":   respType,
			"hostId": hostID,
			"ok":     false,
			"error":  errMsg,
		}
		if requestID != "" {
			ev["requestId"] = requestID
		}
		if appID != "" {
			ev["appId"] = appID
		}
		s.emit(ev)
	}

	switch cmdType {
	case "create_app":
		var req struct {
			RequestID   string               `json:"requestId"`
			Name        string               `json:"name"`
			Description string               `json:"description"`
			Category    string               `json:"category"`
			FsMode      apps.AppFsAccessMode `json:"fsMode"`
			FsPaths     []apps.AppFsPathRule `json:"fsPaths"`
			Model       string               `json:"model"`
			Effort      string               `json:"effort"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_created", req.RequestID, "", "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rec, sessionID, err := s.appsSup.CreateApp(ctx, appCreateRequest{
			Name:        req.Name,
			Description: req.Description,
			Category:    req.Category,
			FsMode:      req.FsMode,
			FsPaths:     req.FsPaths,
			Model:       req.Model,
			Effort:      req.Effort,
		})
		if err != nil {
			replyErr("app_created", req.RequestID, "", err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_created",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"ok":        true,
			"app":       s.appsSup.appWireMap(rec, hostID),
			"sessionId": sessionID,
		})

	case "delete_app":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_deleted", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		if err := s.appsSup.DeleteApp(req.AppID); err != nil {
			replyErr("app_deleted", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_deleted",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
		})

	case "clear_app_session":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_session_cleared", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		if err := s.appsSup.ClearAppSession(req.AppID); err != nil {
			replyErr("app_session_cleared", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_session_cleared",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
		})

	case "reset_app_data":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_data_reset", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := s.appsSup.ResetAppData(ctx, req.AppID); err != nil {
			replyErr("app_data_reset", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_data_reset",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
		})

	case "rollback_app":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_rolled_back", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rec, err := s.appsSup.RollbackApp(ctx, req.AppID)
		if err != nil {
			replyErr("app_rolled_back", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_rolled_back",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
			"app":       s.appsSup.appWireMap(rec, hostID),
		})

	case "app_start":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_started", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := s.appsSup.StartApp(ctx, req.AppID); err != nil {
			replyErr("app_started", req.RequestID, req.AppID, err.Error())
			return
		}
		st, _, _ := s.appsSup.RuntimeSnapshot(req.AppID)
		if st == "" {
			st = apps.RuntimeRunning
		}
		s.emit(map[string]any{
			"type":          "app_started",
			"hostId":        hostID,
			"requestId":     req.RequestID,
			"appId":         req.AppID,
			"ok":            true,
			"runtimeStatus": string(st),
			"status":        string(st),
		})

	case "app_stop":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_stopped", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		if err := s.appsSup.StopApp(req.AppID); err != nil {
			replyErr("app_stopped", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":          "app_stopped",
			"hostId":        hostID,
			"requestId":     req.RequestID,
			"appId":         req.AppID,
			"ok":            true,
			"runtimeStatus": string(apps.RuntimeStopped),
			"status":        string(apps.RuntimeStopped),
		})

	case "app_restart":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_restarted", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := s.appsSup.RestartApp(ctx, req.AppID); err != nil {
			replyErr("app_restarted", req.RequestID, req.AppID, err.Error())
			return
		}
		st, _, _ := s.appsSup.RuntimeSnapshot(req.AppID)
		if st == "" {
			st = apps.RuntimeRunning
		}
		s.emit(map[string]any{
			"type":          "app_restarted",
			"hostId":        hostID,
			"requestId":     req.RequestID,
			"appId":         req.AppID,
			"ok":            true,
			"runtimeStatus": string(st),
			"status":        string(st),
		})

	case "app_logs":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
			Tail      int    `json:"tail"`
			Clear     bool   `json:"clear"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_logs_result", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		lines, err := s.appsSup.ReadLogs(req.AppID, req.Tail, req.Clear)
		if err != nil {
			replyErr("app_logs_result", req.RequestID, req.AppID, err.Error())
			return
		}
		if lines == nil {
			lines = []apps.LogLine{}
		}
		s.emit(map[string]any{
			"type":      "app_logs_result",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
			"logs":      lines,
		})

	case "app_update_settings":
		var req struct {
			RequestID      string                `json:"requestId"`
			AppID          string                `json:"appId"`
			Capabilities   *apps.AppCapabilities `json:"capabilities"`
			ApprovePending bool                  `json:"approvePending"`
			BackendMode    apps.AppBackendMode   `json:"backendMode"`
			MemoryMB       int                   `json:"memoryMb"`
			MemoryMBAlt    int                   `json:"memoryMB"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_settings_updated", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rec, err := s.appsSup.UpdateSettings(ctx, req.AppID, appSettingsPatch{
			Capabilities:   req.Capabilities,
			ApprovePending: req.ApprovePending,
			BackendMode:    req.BackendMode,
			MemoryMB:       req.MemoryMB,
			MemoryMBAlt:    req.MemoryMBAlt,
		})
		if err != nil {
			replyErr("app_settings_updated", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_settings_updated",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
			"app":       s.appsSup.appWireMap(rec, hostID),
		})

	case "app_get_bundle":
		var req struct {
			RequestID string `json:"requestId"`
			AppID     string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		if s.appsSup == nil {
			replyErr("app_bundle", req.RequestID, req.AppID, "Personal Apps supervisor unavailable")
			return
		}
		bundle, err := s.appsSup.GetBundle(req.AppID)
		if err != nil {
			replyErr("app_bundle", req.RequestID, req.AppID, err.Error())
			return
		}
		s.emit(map[string]any{
			"type":      "app_bundle",
			"hostId":    hostID,
			"requestId": req.RequestID,
			"appId":     req.AppID,
			"ok":        true,
			"entry":     bundle.Entry,
			"files":     bundle.Files,
			"buildHash": bundle.BuildHash,
			"meta":      bundle.Meta,
		})

	case "app_rpc":
		var req struct {
			RequestID string          `json:"requestId"`
			ReqID     string          `json:"reqId"`
			AppID     string          `json:"appId"`
			Method    string          `json:"method"`
			Payload   json.RawMessage `json:"payload"`
			Stream    bool            `json:"stream"`
		}
		_ = json.Unmarshal(raw, &req)
		rid := strings.TrimSpace(req.ReqID)
		if rid == "" {
			rid = strings.TrimSpace(req.RequestID)
		}
		emitRPCResult := func(ok bool, data any, errMsg string) {
			ev := map[string]any{
				"type":      "app_rpc_result",
				"hostId":    hostID,
				"reqId":     rid,
				"requestId": rid,
				"appId":     req.AppID,
				"ok":        ok,
			}
			if ok {
				ev["data"] = data
			} else {
				ev["error"] = errMsg
			}
			s.emit(ev)
		}
		if s.appsSup == nil {
			emitRPCResult(false, nil, "Personal Apps supervisor unavailable")
			return
		}
		rpcTimeout := 130 * time.Second
		if req.Stream {
			rpcTimeout = 5 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
		if rid != "" {
			entry := &appRPCCancelEntry{cancel: cancel}
			s.appRPCMu.Lock()
			if s.appRPCCancels == nil {
				s.appRPCCancels = map[string]*appRPCCancelEntry{}
			}
			if prev, exists := s.appRPCCancels[rid]; exists && prev != nil && prev.cancel != nil {
				prev.cancel()
			}
			s.appRPCCancels[rid] = entry
			s.appRPCMu.Unlock()
			defer func() {
				s.appRPCMu.Lock()
				if s.appRPCCancels[rid] == entry {
					delete(s.appRPCCancels, rid)
				}
				s.appRPCMu.Unlock()
				cancel()
			}()
		} else {
			defer cancel()
		}

		var payload any
		if len(req.Payload) > 0 && string(req.Payload) != "null" {
			_ = json.Unmarshal(req.Payload, &payload)
		}
		var onDelta func(delta any)
		if req.Stream {
			onDelta = func(delta any) {
				s.emit(map[string]any{
					"type":      "app_rpc_chunk",
					"hostId":    hostID,
					"reqId":     rid,
					"requestId": rid,
					"appId":     req.AppID,
					"delta":     delta,
				})
			}
		}
		res, err := s.appsSup.CallRPC(ctx, req.AppID, req.Method, payload, rid, req.Stream, onDelta)
		if err != nil {
			emitRPCResult(false, nil, err.Error())
			return
		}
		emitRPCResult(true, res, "")

	case "app_rpc_cancel":
		var req struct {
			RequestID string `json:"requestId"`
			ReqID     string `json:"reqId"`
		}
		_ = json.Unmarshal(raw, &req)
		rid := strings.TrimSpace(req.ReqID)
		if rid == "" {
			rid = strings.TrimSpace(req.RequestID)
		}
		if rid != "" {
			s.appRPCMu.Lock()
			entry := s.appRPCCancels[rid]
			delete(s.appRPCCancels, rid)
			s.appRPCMu.Unlock()
			if entry != nil && entry.cancel != nil {
				entry.cancel()
			}
		}

	case "app_subscribe":
		var req struct {
			AppID string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		appID := strings.TrimSpace(req.AppID)
		if appID != "" && s.appsSup != nil {
			s.appRPCMu.Lock()
			if s.appSubscribed == nil {
				s.appSubscribed = map[string]int{}
			}
			s.appSubscribed[appID]++
			s.appRPCMu.Unlock()
			s.appsSup.Subscribe(appID)
		}

	case "app_unsubscribe":
		var req struct {
			AppID string `json:"appId"`
		}
		_ = json.Unmarshal(raw, &req)
		appID := strings.TrimSpace(req.AppID)
		if appID != "" && s.appsSup != nil {
			s.appRPCMu.Lock()
			if s.appSubscribed[appID] > 0 {
				s.appSubscribed[appID]--
				if s.appSubscribed[appID] == 0 {
					delete(s.appSubscribed, appID)
				}
			}
			s.appRPCMu.Unlock()
			s.appsSup.Unsubscribe(appID)
		}
	}
}
