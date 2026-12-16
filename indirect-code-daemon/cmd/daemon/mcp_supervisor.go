package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
)

const (
	mcpMaxConcurrentConnects = 4
	mcpShutdownDeadline      = 5 * time.Second
)

// MCPSnapshot is the immutable, lock-free snapshot published by mcpSupervisor.
// It never exposes raw secrets; UI mirror pulls only emit lean metadata.
type MCPSnapshot struct {
	UpdatedAt int64
	Servers   []*mcpServerSnapshot
	ByID      map[string]*mcpServerSnapshot
}

// ---- mcpSupervisor mailbox messages ----

type mcpPingMsg struct{ Reply chan any }

type mcpReconcileMsg struct {
	Servers []mcpDesiredServer
}

type mcpServerStateUpdateMsg struct {
	Snap         *mcpServerSnapshot
	CloseWaiters []chan struct{}
}

type mcpEnsureWorkspaceMsg struct {
	WorkspaceKey string
	CanonCWD     string
	Reply        chan []<-chan struct{}
}

type mcpStopPluginServersMsg struct {
	PluginScope  string
	WorkspaceKey string
	PluginDir    string
	Reply        chan struct{}
}

type mcpRefreshServerMsg struct {
	ServerID string
	Reply    chan error
}

type mcpRefreshPluginServersMsg struct {
	PluginScope  string
	WorkspaceKey string
	PluginDir    string
}

type mcpGetClientMsg struct {
	ServerID string
	Reply    chan *mcpServerActor
}

type mcpReportAuthFailedMsg struct {
	ServerID string
	WWWAuth  string
}

type mcpCleanupCacheMsg struct {
	CacheName string
	Done      chan struct{}
}

type mcpPendingStateUpdate struct {
	snap    *mcpServerSnapshot
	waiters []chan struct{}
}

// mcpSupervisor owns per-server MCP actors, mcp_secrets.json,
// mcp_oauth_tokens.json, SecretRedactor, and OAuthManager.
type mcpSupervisor struct {
	rootDir   string
	dataDir   string
	configDir string
	cfg       *configCell

	inbox    chan Envelope
	control  chan any
	stopping chan struct{}
	stopOnce sync.Once
	done     chan struct{}

	// Coalesced non-blocking ingress channels breaking all two-actor mailbox cycles
	// (pluginsActor -> mcpSupervisor.Reconcile, mcpServerActor -> publishState).
	reconcileMu     sync.Mutex
	hasPendingRec   bool
	pendingRec      []mcpDesiredServer
	reconcileNotify chan struct{}

	stateMu       sync.Mutex
	stateStopped  bool
	pendingStates map[string]*mcpPendingStateUpdate
	stateNotify   chan struct{}

	secrets    *plugins.SecretStore
	oauthStore *mcp.OAuthTokenStore
	redactor   *plugins.SecretRedactor
	oauthMgr   *mcp.OAuthManager
	connectSem chan struct{}

	// Lock-free external collaborators.
	notify              func(collection string)
	onStatusForPlugins  func()
	activeControlPorts  func() map[int]struct{}

	// Actor-owned state (only accessed on mcpSupervisor's goroutine).
	actors           map[string]*mcpServerActor
	desired          map[string]mcpDesiredServer
	states           map[string]*mcpServerSnapshot
	lastPluginRollup map[string]string // serverID -> last settled "status|authStatus" forwarded to pluginsActor
	lastWireSig      string
	actorWG          sync.WaitGroup

	snap atomic.Pointer[MCPSnapshot]
}

func newMCPSupervisor(rootDir, dataDir, configDir string, cfg *configCell, activeControlPorts func() map[int]struct{}) *mcpSupervisor {
	secPath := filepath.Join(configDir, "mcp_secrets.json")
	secStore, err := plugins.NewSecretStore(secPath)
	if err != nil {
		fmt.Printf("[WARN] mcp secrets load: %v\n", err)
		secStore, _ = plugins.NewSecretStore("")
	}

	tokPath := filepath.Join(configDir, "mcp_oauth_tokens.json")
	tokStore, err := mcp.NewOAuthTokenStore(tokPath)
	if err != nil {
		fmt.Printf("[WARN] mcp oauth store load: %v\n", err)
		tokStore, _ = mcp.NewOAuthTokenStore("")
	}

	var insecureTLS bool
	var httpProxy string
	if cfg != nil {
		if c := cfg.load(); c != nil {
			insecureTLS = c.Settings.Insecure
			httpProxy = c.Settings.HTTPProxy
		}
	}

	redactor := plugins.NewSecretRedactor()
	oauthMgr := mcp.NewOAuthManager(tokStore, mcp.OAuthManagerOptions{
		AllowLoopbackHTTP:  true, // OAuthManager gates loopback strictly to loopback serverURLs
		InsecureTLS:        insecureTLS,
		HTTPProxy:          httpProxy,
		ActiveControlPorts: activeControlPorts,
	})

	s := &mcpSupervisor{
		rootDir:            rootDir,
		dataDir:            dataDir,
		configDir:          configDir,
		cfg:                cfg,
		inbox:              make(chan Envelope, inboxCap),
		control:            make(chan any, controlCap),
		stopping:           make(chan struct{}),
		done:               make(chan struct{}),
		reconcileNotify:    make(chan struct{}, 1),
		pendingStates:      map[string]*mcpPendingStateUpdate{},
		stateNotify:        make(chan struct{}, 1),
		secrets:            secStore,
		oauthStore:         tokStore,
		redactor:           redactor,
		oauthMgr:           oauthMgr,
		connectSem:         make(chan struct{}, mcpMaxConcurrentConnects),
		activeControlPorts: activeControlPorts,
		actors:             map[string]*mcpServerActor{},
		desired:            map[string]mcpDesiredServer{},
		states:             map[string]*mcpServerSnapshot{},
		lastPluginRollup:   map[string]string{},
	}
	s.refreshRedactor()
	setGlobalSecretRedactor(s.redactor)
	s.snap.Store(&MCPSnapshot{
		ByID: map[string]*mcpServerSnapshot{},
	})
	return s
}

func (s *mcpSupervisor) mcpCacheDir() string { return filepath.Join(s.rootDir, "mcp") }
func (s *mcpSupervisor) pidDir() string      { return filepath.Join(s.rootDir, "mcp_pids") }

func (s *mcpSupervisor) Snapshot() *MCPSnapshot {
	if s == nil {
		return &MCPSnapshot{ByID: map[string]*mcpServerSnapshot{}}
	}
	if p := s.snap.Load(); p != nil {
		return p
	}
	return &MCPSnapshot{ByID: map[string]*mcpServerSnapshot{}}
}

func (s *mcpSupervisor) redact(text string) string {
	if s == nil || s.redactor == nil || text == "" {
		return text
	}
	return s.redactor.Redact(text)
}

func (s *mcpSupervisor) refreshRedactor() {
	if s == nil || s.redactor == nil {
		return
	}
	var all []string
	if s.secrets != nil {
		all = append(all, s.secrets.AllValues()...)
	}
	if s.oauthStore != nil {
		all = append(all, s.oauthStore.AllSecrets()...)
	}
	if s.cfg != nil {
		if c := s.cfg.load(); c != nil {
			if c.APIKey != "" {
				all = append(all, c.APIKey)
			}
			if c.DaemonToken != "" {
				all = append(all, c.DaemonToken)
			}
		}
	}
	s.redactor.Update(all)
}

// ConfiguredKeys returns configured variable names for scope (never values).
func (s *mcpSupervisor) ConfiguredKeys(scope string) map[string]bool {
	if s == nil || s.secrets == nil {
		return map[string]bool{}
	}
	return s.secrets.ConfiguredKeys(scope)
}

// SetSecrets persists secret key/value mutations and refreshes SecretRedactor.
func (s *mcpSupervisor) SetSecrets(scope string, setVals map[string]string, unsetKeys []string) error {
	if s == nil || s.secrets == nil {
		return fmt.Errorf("secret store unavailable")
	}
	if err := s.secrets.Set(scope, setVals, unsetKeys); err != nil {
		return err
	}
	s.refreshRedactor()
	return nil
}

// DeletePluginCredentials deletes plugin secrets and OAuth tokens for any server
// belonging to the uninstalled plugin.
func (s *mcpSupervisor) DeletePluginCredentials(secretScope, pluginScope, wsKey, pluginDir string) error {
	if s == nil {
		return nil
	}
	if s.secrets != nil && secretScope != "" {
		_ = s.secrets.DeleteScope(secretScope)
	}
	if s.oauthStore != nil {
		prefix := "plugin:" + pluginDir + ":"
		if pluginScope == plugins.ScopeWorkspace {
			prefix = "wsplugin:" + shortHash8(wsKey) + ":" + pluginDir + ":"
		}
		for srvID := range s.oauthStore.List() {
			if strings.HasPrefix(srvID, prefix) {
				_ = s.oauthStore.Delete(srvID)
			}
		}
	}
	s.refreshRedactor()
	return nil
}

// DeleteServerCredentials deletes standalone secrets and OAuth token for server.
func (s *mcpSupervisor) DeleteServerCredentials(serverID, secretScope string) {
	if s == nil {
		return
	}
	if s.secrets != nil && secretScope != "" {
		_ = s.secrets.DeleteScope(secretScope)
	}
	if s.oauthStore != nil && serverID != "" {
		_ = s.oauthStore.Delete(serverID)
	}
	s.refreshRedactor()
}

// Reconcile posts desired MCP servers from pluginsActor to mcpSupervisor
// without blocking pluginsActor (coalesced latest-wins delivery).
func (s *mcpSupervisor) Reconcile(servers []mcpDesiredServer) {
	if s == nil {
		return
	}
	cp := append([]mcpDesiredServer(nil), servers...)
	s.reconcileMu.Lock()
	s.pendingRec = cp
	s.hasPendingRec = true
	s.reconcileMu.Unlock()
	select {
	case s.reconcileNotify <- struct{}{}:
	default:
	}
}

func (s *mcpSupervisor) takePendingReconcile() ([]mcpDesiredServer, bool) {
	s.reconcileMu.Lock()
	if !s.hasPendingRec {
		s.reconcileMu.Unlock()
		return nil, false
	}
	servers := s.pendingRec
	s.pendingRec = nil
	s.hasPendingRec = false
	s.reconcileMu.Unlock()
	return servers, true
}

// enqueueStateUpdate coalesces the latest snapshot from an mcpServerActor
// without ever blocking the child actor goroutine.
func (s *mcpSupervisor) enqueueStateUpdate(serverID string, snap *mcpServerSnapshot, waiters []chan struct{}) {
	if s == nil {
		for _, ch := range waiters {
			close(ch)
		}
		return
	}
	s.stateMu.Lock()
	if s.stateStopped {
		s.stateMu.Unlock()
		for _, ch := range waiters {
			close(ch)
		}
		return
	}
	entry := s.pendingStates[serverID]
	if entry == nil {
		entry = &mcpPendingStateUpdate{}
		s.pendingStates[serverID] = entry
	}
	entry.snap = snap
	if len(waiters) > 0 {
		entry.waiters = append(entry.waiters, waiters...)
	}
	s.stateMu.Unlock()
	select {
	case s.stateNotify <- struct{}{}:
	default:
	}
}

func (s *mcpSupervisor) drainPendingStates() {
	s.stateMu.Lock()
	if len(s.pendingStates) == 0 {
		s.stateMu.Unlock()
		return
	}
	batch := s.pendingStates
	s.pendingStates = make(map[string]*mcpPendingStateUpdate, len(batch))
	s.stateMu.Unlock()

	for _, entry := range batch {
		s.onServerStateUpdate(entry.snap, entry.waiters)
	}
}

// EnsureWorkspaceConnected triggers lazy-connect for all enabled trusted
// workspace servers matching workspacePath and waits briefly for them to finish
// initializing so the first turn can immediately see their tools.
func (s *mcpSupervisor) EnsureWorkspaceConnected(workspacePath string, waitTimeout time.Duration) {
	if s == nil || strings.TrimSpace(workspacePath) == "" {
		return
	}
	canon, err := canonicalTrustPath(workspacePath)
	if err != nil || canon == "" {
		return
	}
	wsKey := workspaceKey(canon)
	reply := make(chan []<-chan struct{}, 1)
	select {
	case s.inbox <- Envelope{Payload: mcpEnsureWorkspaceMsg{WorkspaceKey: wsKey, CanonCWD: canon, Reply: reply}}:
	case <-s.done:
		return
	case <-time.After(replyTimeout):
		return
	}
	var waiters []<-chan struct{}
	select {
	case waiters = <-reply:
	case <-s.done:
		return
	case <-time.After(replyTimeout):
		return
	}
	if len(waiters) == 0 || waitTimeout <= 0 {
		return
	}
	deadline := time.After(waitTimeout)
	for _, ch := range waiters {
		select {
		case <-ch:
		case <-deadline:
			return
		case <-s.done:
			return
		}
	}
}

// StopPluginServers synchronously stops all MCP servers owned by the given
// plugin and waits until their child processes exit (preventing Windows NTFS
// sharing violations during uninstall/overwrite).
func (s *mcpSupervisor) StopPluginServers(pluginScope, wsKey, pluginDir string) {
	if s == nil || pluginDir == "" {
		return
	}
	reply := make(chan struct{}, 1)
	select {
	case s.inbox <- Envelope{Payload: mcpStopPluginServersMsg{
		PluginScope:  pluginScope,
		WorkspaceKey: wsKey,
		PluginDir:    pluginDir,
		Reply:        reply,
	}}:
	case <-s.done:
		return
	case <-time.After(mcpShutdownDeadline):
		return
	}
	select {
	case <-reply:
	case <-s.done:
	case <-time.After(mcpShutdownDeadline):
	}
}

// RefreshServer reconnects one server (or all enabled servers when serverID == "").
func (s *mcpSupervisor) RefreshServer(serverID string) error {
	if s == nil {
		return fmt.Errorf("MCP supervisor unavailable")
	}
	reply := make(chan error, 1)
	select {
	case s.inbox <- Envelope{Payload: mcpRefreshServerMsg{ServerID: serverID, Reply: reply}}:
	case <-s.done:
		return fmt.Errorf("MCP supervisor stopped")
	case <-time.After(replyTimeout):
		return fmt.Errorf("MCP supervisor busy")
	}
	select {
	case err := <-reply:
		return err
	case <-s.done:
		return fmt.Errorf("MCP supervisor stopped")
	case <-time.After(30 * time.Second):
		// Connection may still proceed asynchronously in the background.
		return nil
	}
}

// RefreshPluginServers restarts all enabled MCP servers belonging to a plugin.
func (s *mcpSupervisor) RefreshPluginServers(pluginScope, wsKey, pluginDir string) {
	if s == nil {
		return
	}
	select {
	case s.inbox <- Envelope{Payload: mcpRefreshPluginServersMsg{
		PluginScope:  pluginScope,
		WorkspaceKey: wsKey,
		PluginDir:    pluginDir,
	}}:
	case <-s.done:
	}
}

func (s *mcpSupervisor) lookupActor(serverID string) *mcpServerActor {
	if s == nil || serverID == "" {
		return nil
	}
	reply := make(chan *mcpServerActor, 1)
	select {
	case s.inbox <- Envelope{Payload: mcpGetClientMsg{ServerID: serverID, Reply: reply}}:
	case <-s.done:
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
	select {
	case a := <-reply:
		return a
	case <-s.done:
		return nil
	case <-time.After(replyTimeout):
		return nil
	}
}

func (s *mcpSupervisor) reportAuthFailed(serverID, wwwAuth string) {
	if s == nil || serverID == "" {
		return
	}
	select {
	case s.inbox <- Envelope{Payload: mcpReportAuthFailedMsg{ServerID: serverID, WWWAuth: wwwAuth}}:
	case <-s.done:
	default:
	}
}

func (s *mcpSupervisor) pullPayload(hostID string) []map[string]any {
	snap := s.Snapshot()
	out := make([]map[string]any, 0, len(snap.Servers))
	for _, srv := range snap.Servers {
		out = append(out, srv.toWireRecord(hostID))
	}
	return out
}

func (s *mcpSupervisor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(s.done)

	for {
		// Control channel has priority (actor invariant #4).
		select {
		case msg := <-s.control:
			if s.handleControl(msg) {
				s.shutdownAllActors()
				return
			}
			continue
		default:
		}
		// Drain pending reconciles before regular inbox commands so callers
		// issuing RefreshServer/EnsureWorkspace right after pluginsRefreshMsg
		// always observe the freshly reconciled server actors.
		select {
		case <-s.reconcileNotify:
			if servers, ok := s.takePendingReconcile(); ok {
				s.onReconcile(servers)
			}
			continue
		default:
		}

		select {
		case msg := <-s.control:
			if s.handleControl(msg) {
				s.shutdownAllActors()
				return
			}
		case <-s.reconcileNotify:
			if servers, ok := s.takePendingReconcile(); ok {
				s.onReconcile(servers)
			}
		case <-s.stateNotify:
			s.drainPendingStates()
		case env := <-s.inbox:
			// Apply any pending reconcile before inbox commands so EnsureWorkspace /
			// RefreshServer arriving alongside Reconcile always see fresh specs.
			if servers, ok := s.takePendingReconcile(); ok {
				s.onReconcile(servers)
			}
			s.handle(env)
		}
	}
}

func (s *mcpSupervisor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case shutdownMsg:
		return true
	case mcpPingMsg:
		if m.Reply != nil {
			m.Reply <- true
		}
	}
	return false
}

func (s *mcpSupervisor) handle(env Envelope) {
	switch m := env.Payload.(type) {
	case mcpPingMsg:
		if m.Reply != nil {
			m.Reply <- true
		}
	case mcpReconcileMsg:
		s.onReconcile(m.Servers)
	case mcpServerStateUpdateMsg:
		s.onServerStateUpdate(m.Snap, m.CloseWaiters)
	case mcpEnsureWorkspaceMsg:
		s.onEnsureWorkspace(m)
	case mcpStopPluginServersMsg:
		s.onStopPluginServers(m)
	case mcpRefreshServerMsg:
		s.onRefreshServer(m)
	case mcpRefreshPluginServersMsg:
		s.onRefreshPluginServers(m)
	case mcpGetClientMsg:
		m.Reply <- s.actors[m.ServerID]
	case mcpReportAuthFailedMsg:
		if a := s.actors[m.ServerID]; a != nil {
			a.tryPost(mcpActorAuthFailedMsg{WWWAuth: m.WWWAuth})
		}
	case mcpCleanupCacheMsg:
		s.onCleanupCache(m)
	}
}

func (s *mcpSupervisor) onCleanupCache(m mcpCleanupCacheMsg) {
	if m.Done != nil {
		defer close(m.Done)
	}
	if m.CacheName == "" {
		return
	}
	// Guard against recreate races: never delete a cache directory currently
	// owned by any active or newly re-created server actor.
	for id := range s.actors {
		if st := s.states[id]; st != nil && st.Spec.CacheName == m.CacheName {
			return
		}
		if d, ok := s.desired[id]; ok && d.CacheName == m.CacheName {
			return
		}
	}
	_ = mcp.RemoveServerCache(s.mcpCacheDir(), m.CacheName)
}

func (s *mcpSupervisor) onReconcile(desired []mcpDesiredServer) {
	prevDesired := s.desired
	want := make(map[string]mcpDesiredServer, len(desired))
	for _, d := range desired {
		want[d.ID] = d
	}
	s.desired = want

	// Stop actors that are no longer in desired set.
	for id, act := range s.actors {
		if _, ok := want[id]; ok {
			continue
		}
		cacheName := ""
		if st := s.states[id]; st != nil {
			cacheName = st.Spec.CacheName
		} else if prev, ok := prevDesired[id]; ok {
			cacheName = prev.CacheName
		}
		delete(s.actors, id)
		delete(s.states, id)
		delete(s.lastPluginRollup, id)
		select {
		case act.control <- mcpActorStopMsg{}:
		case <-act.done:
		}
		if cacheName != "" {
			actDone := act.done
			go func(cn string, doneCh <-chan struct{}) {
				<-doneCh
				select {
				case s.inbox <- Envelope{Payload: mcpCleanupCacheMsg{CacheName: cn}}:
				case <-s.stopping:
				case <-s.done:
				}
			}(cacheName, actDone)
		}
	}

	// Spawn or update actors for desired servers.
	for _, d := range desired {
		if act, ok := s.actors[d.ID]; ok {
			act.enqueueSpecUpdate(d)
			continue
		}
		act := newMCPServerActor(s, d)
		s.actors[d.ID] = act
		initSnap := act.buildSnapshot()
		s.states[d.ID] = initSnap
		if initSnap.Spec.Scope == "plugin" && isSettledMCPPluginStatus(initSnap.Status) {
			s.lastPluginRollup[d.ID] = initSnap.Status + "|" + initSnap.AuthStatus
		}
		s.actorWG.Add(1)
		go act.run(&s.actorWG)
	}

	s.publishSnapshot(true)
}

func (s *mcpSupervisor) onServerStateUpdate(snap *mcpServerSnapshot, closeWaiters []chan struct{}) {
	defer func() {
		for _, ch := range closeWaiters {
			close(ch)
		}
	}()
	if snap == nil {
		return
	}
	if _, ok := s.actors[snap.Spec.ID]; !ok {
		return // ignore late update from removed actor
	}
	prev := s.states[snap.Spec.ID]
	s.states[snap.Spec.ID] = snap
	s.publishSnapshot(true)
	if snap.Spec.Scope == "plugin" && s.onStatusForPlugins != nil {
		// Notify pluginsActor only when auth state changes or a settled
		// plugin-rollup status transitions — never on transient
		// initializing <-> error retry churn when the settled status is unchanged.
		authChanged := prev != nil && prev.AuthStatus != snap.AuthStatus
		rollupChanged := false
		if isSettledMCPPluginStatus(snap.Status) {
			if s.lastPluginRollup == nil {
				s.lastPluginRollup = map[string]string{}
			}
			key := snap.Status + "|" + snap.AuthStatus
			if s.lastPluginRollup[snap.Spec.ID] != key {
				s.lastPluginRollup[snap.Spec.ID] = key
				rollupChanged = true
			}
		}
		if authChanged || rollupChanged {
			s.onStatusForPlugins()
		}
	}
}

func (s *mcpSupervisor) onEnsureWorkspace(m mcpEnsureWorkspaceMsg) {
	var waiters []<-chan struct{}
	for id, act := range s.actors {
		d, ok := s.desired[id]
		if !ok || !d.Enabled {
			continue
		}
		match := d.WorkspaceKey == m.WorkspaceKey ||
			(d.WorkspacePath != "" && m.CanonCWD != "" && pathWithinOrEqual(d.WorkspacePath, m.CanonCWD))
		if !match {
			continue
		}
		if st := s.states[id]; st != nil && st.Status == "connected" && st.Spec.Enabled {
			act.Touch()
			continue
		}
		ch := make(chan struct{})
		if act.tryPost(mcpActorWakeMsg{Reply: ch}) {
			waiters = append(waiters, ch)
		} else {
			close(ch)
		}
	}
	m.Reply <- waiters
}

func (s *mcpSupervisor) onStopPluginServers(m mcpStopPluginServersMsg) {
	type stoppedTarget struct {
		done      <-chan struct{}
		cacheName string
	}
	var stopped []stoppedTarget
	for id, act := range s.actors {
		st := s.states[id]
		if st == nil || st.Spec.Scope != "plugin" || st.Spec.PluginDir != m.PluginDir {
			continue
		}
		if m.PluginScope != "" && st.Spec.PluginScope != m.PluginScope {
			continue
		}
		if m.WorkspaceKey != "" && st.Spec.WorkspaceKey != m.WorkspaceKey {
			continue
		}
		cacheName := st.Spec.CacheName
		delete(s.actors, id)
		delete(s.states, id)
		delete(s.lastPluginRollup, id)
		select {
		case act.control <- mcpActorStopMsg{}:
		case <-act.done:
		}
		stopped = append(stopped, stoppedTarget{done: act.done, cacheName: cacheName})
	}
	s.publishSnapshot(true)

	// Wait off-loop so supervisor mailbox stays responsive while stdio children
	// reap, and only remove cache directories AFTER each actor exits and is
	// confirmed not recreated.
	go func() {
		defer close(m.Reply)
		deadline := time.After(mcpShutdownDeadline)
		for _, t := range stopped {
			select {
			case <-t.done:
			case <-deadline:
				return
			}
			if t.cacheName != "" {
				ack := make(chan struct{})
				select {
				case s.inbox <- Envelope{Payload: mcpCleanupCacheMsg{CacheName: t.cacheName, Done: ack}}:
					select {
					case <-ack:
					case <-deadline:
						return
					case <-s.done:
						return
					}
				case <-s.stopping:
					return
				case <-s.done:
					return
				}
			}
		}
	}()
}

func (s *mcpSupervisor) onRefreshServer(m mcpRefreshServerMsg) {
	if strings.TrimSpace(m.ServerID) != "" {
		act := s.actors[m.ServerID]
		if act == nil {
			if m.Reply != nil {
				m.Reply <- fmt.Errorf("MCP server %q not found", m.ServerID)
			}
			return
		}
		if !act.tryPost(mcpActorRefreshMsg{Reply: m.Reply}) && m.Reply != nil {
			m.Reply <- fmt.Errorf("MCP server %q busy or stopped", m.ServerID)
		}
		return
	}
	// Refresh all enabled servers.
	for _, act := range s.actors {
		act.tryPost(mcpActorRefreshMsg{})
	}
	if m.Reply != nil {
		m.Reply <- nil
	}
}

func (s *mcpSupervisor) onRefreshPluginServers(m mcpRefreshPluginServersMsg) {
	for id, act := range s.actors {
		st := s.states[id]
		if st == nil || st.Spec.Scope != "plugin" || st.Spec.PluginDir != m.PluginDir {
			continue
		}
		if m.PluginScope != "" && st.Spec.PluginScope != m.PluginScope {
			continue
		}
		if m.WorkspaceKey != "" && st.Spec.WorkspaceKey != m.WorkspaceKey {
			continue
		}
		act.tryPost(mcpActorRefreshMsg{})
	}
}

func (s *mcpSupervisor) publishSnapshot(allowNotify bool) {
	list := make([]*mcpServerSnapshot, 0, len(s.states))
	byID := make(map[string]*mcpServerSnapshot, len(s.states))
	for id, st := range s.states {
		list = append(list, st)
		byID[id] = st
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Spec.Name != list[j].Spec.Name {
			return list[i].Spec.Name < list[j].Spec.Name
		}
		return list[i].Spec.ID < list[j].Spec.ID
	})

	next := &MCPSnapshot{
		UpdatedAt: time.Now().UnixMilli(),
		Servers:   list,
		ByID:      byID,
	}
	s.snap.Store(next)

	sig := computeMCPSnapshotSig(list)
	if allowNotify && sig != s.lastWireSig && s.notify != nil {
		s.notify("mcps")
	}
	s.lastWireSig = sig
}

func (s *mcpSupervisor) shutdownAllActors() {
	s.stopOnce.Do(func() { close(s.stopping) })
	s.stateMu.Lock()
	s.stateStopped = true
	pending := s.pendingStates
	s.pendingStates = nil
	s.stateMu.Unlock()
	for _, entry := range pending {
		for _, ch := range entry.waiters {
			close(ch)
		}
	}
	for _, act := range s.actors {
		select {
		case act.control <- mcpActorStopMsg{}:
		case <-act.done:
		}
	}
	done := make(chan struct{})
	go func() {
		s.actorWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(mcpShutdownDeadline):
		fmt.Println("[WARN] shutdown: mcpSupervisor actor stop timed out")
	}
}

func isSettledMCPPluginStatus(status string) bool {
	switch status {
	case "setup_needed", "auth_needed", "error", "connected", "disabled", "idle",
		"trust_required", "reapproval_required":
		return true
	default:
		return false
	}
}

func computeMCPSnapshotSig(list []*mcpServerSnapshot) string {
	var b strings.Builder
	for _, s := range list {
		fmt.Fprintf(&b, "%s:%s:%s:%v:%d:%d:%d:%d:%v:%s;",
			s.Spec.ID, s.Status, s.AuthStatus, s.Spec.Enabled,
			s.ToolCount, s.EagerToolCount, s.LazyToolCount, s.ResourceCount,
			s.HasUI, s.LastError)
	}
	return b.String()
}
