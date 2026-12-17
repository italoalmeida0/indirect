package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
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
	mcpMaxRetries          = 5
	mcpToolsDebounce       = 250 * time.Millisecond
	mcpWorkspaceIdleTTL    = 10 * time.Minute
	mcpServerStopDeadline  = 5 * time.Second
)

var mcpBackoffSchedule = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	32 * time.Second,
	60 * time.Second,
}

// mcpResolvedTool is one discovered MCP tool with effective enablement,
// eager/lazy classification, background mode, and cross-provider wire name.
type mcpResolvedTool struct {
	Tool             mcp.Tool
	Enabled          bool
	Eager            bool
	Background       string // "off" | "always"
	WireName         string
	MaterializedFile string // basename inside MaterializedDir (e.g. "search.json")
}

// mcpToolBinding maps an eager wire tool name (`mcp_<srv>_<tool>`) back to its
// canonical server and remote tool name without splitting on `_`.
type mcpToolBinding struct {
	WireName       string
	ServerID       string
	ServerName     string
	RemoteToolName string
	WorkspaceKey   string
	WorkspacePath  string
	IsWorkspace    bool
	Background     string
	UIResourceURI  string
}

// mcpServerSnapshot is the immutable, lock-free view of one MCP server inside
// MCPSnapshot. NEVER includes raw secrets or expanded secret headers/env.
type mcpServerSnapshot struct {
	Spec              mcpDesiredServer
	Status            string // "connected"|"initializing"|"idle"|"auth_needed"|"setup_needed"|"trust_required"|"reapproval_required"|"error"|"disabled"
	AuthStatus        string // "none"|"authed"|"auth_needed"
	OAuthExpiresAt    int64
	CommandSummary    string
	URLHost           string
	Instructions      string
	HasInstructions   bool
	HasResourcesCap   bool
	HasUI             bool
	Tools             []mcpResolvedTool
	ToolsByName       map[string]mcpResolvedTool
	WireBindings      map[string]mcpToolBinding
	Resources         []mcp.Resource
	ToolCount         int
	EagerToolCount    int
	LazyToolCount     int
	ResourceCount     int
	MaterializedDir   string
	MaterializeFailed bool
	LastError         string
	LastConnectedAt   int64
	ConnectLatencyMs  int64
	WWWAuthenticate   string
	StderrTail        []string
	TimeoutSeconds    int
}

func (s *mcpServerSnapshot) toWireRecord(hostID string) map[string]any {
	transport := s.Spec.Config.Transport()
	if transport == "" {
		transport = "stdio"
	}
	out := map[string]any{
		"id":                 s.Spec.ID,
		"hostId":             hostID,
		"name":               s.Spec.Name,
		"transport":          transport,
		"scope":              s.Spec.Scope,
		"enabled":            s.Spec.Enabled,
		"status":             s.Status,
		"toolCount":          s.ToolCount,
		"eagerToolCount":     s.EagerToolCount,
		"lazyToolCount":      s.LazyToolCount,
		"resourceCount":      s.ResourceCount,
		"hasInstructions":    s.HasInstructions,
		"hasUI":              s.HasUI,
		"authStatus":         s.AuthStatus,
		"unsetVariableCount": len(s.Spec.UnsetVars),
	}
	if s.Spec.PluginDir != "" {
		out["pluginDir"] = s.Spec.PluginDir
	}
	if s.Spec.PluginName != "" {
		out["pluginName"] = s.Spec.PluginName
	}
	if s.Spec.ProjectID != "" {
		out["projectId"] = s.Spec.ProjectID
	}
	if s.Spec.WorkspacePath != "" {
		out["workspacePath"] = s.Spec.WorkspacePath
	}
	if s.CommandSummary != "" {
		out["commandSummary"] = s.CommandSummary
	}
	if s.URLHost != "" {
		out["urlHost"] = s.URLHost
	}
	if s.OAuthExpiresAt > 0 {
		out["oauthExpiresAt"] = s.OAuthExpiresAt
	}
	if s.LastError != "" {
		out["lastError"] = s.LastError
	}
	if s.LastConnectedAt > 0 {
		out["lastConnectedAt"] = s.LastConnectedAt
	}
	if s.TimeoutSeconds != 0 {
		out["timeoutSeconds"] = s.TimeoutSeconds
	}
	return out
}

// ---- per-server actor messages ----

type mcpActorUpdateSpecMsg struct {
	Spec mcpDesiredServer
}

type mcpActorWakeMsg struct {
	Reply chan struct{}
}

type mcpActorRefreshMsg struct {
	Reply chan error
}

type mcpActorAuthFailedMsg struct {
	WWWAuth string
}

type mcpActorTransportClosedMsg struct {
	Gen uint64
	Err error
}

type mcpActorConnectDoneMsg struct {
	Gen              uint64
	Client           *mcp.Client
	InitRes          mcp.InitializeResult
	RawTools         []mcp.Tool
	Resources        []mcp.Resource
	ConnectLatencyMs int64
	Err              error
}

type mcpActorToolsChangedMsg struct {
	Gen uint64
}

type mcpActorResourcesChangedMsg struct {
	Gen uint64
}

type mcpActorStopMsg struct{}

// mcpServerActor owns the connection lifecycle of exactly one MCP server.
type mcpServerActor struct {
	id  string
	sup *mcpSupervisor

	inbox      chan any
	control    chan any
	done       chan struct{}
	stopping   chan struct{}
	stopOnce   sync.Once
	bgWG       sync.WaitGroup
	specMu     sync.Mutex
	pendingSp  *mcpDesiredServer
	specNotify chan struct{}

	// Concurrency-safe handles for live RPC dispatch from mcp_bridge.
	clientPtr    atomic.Pointer[mcp.Client]
	lastActivity atomic.Int64

	// Actor-owned state (only accessed on this actor's goroutine).
	spec             mcpDesiredServer
	configSig        string
	gen              uint64
	connectCancel    context.CancelFunc
	connecting       bool
	woken            bool // for LazyConnect workspace servers
	retryCount       int
	retryTimer       *time.Timer
	toolsDebounce    *time.Timer
	idleTimer        *time.Timer
	status           string
	authStatus       string
	oauthExpiresAt   int64
	wwwAuthenticate  string
	lastError        string
	lastConnectedAt  int64
	connectLatencyMs int64
	instructions     string
	hasResourcesCap  bool
	rawTools         []mcp.Tool
	resources        []mcp.Resource
	materializedDir  string
	materializeFail  bool
	stderrTail       []string
	wakeWaiters      []chan struct{}
	refreshWaiters   []chan error
}

func newMCPServerActor(sup *mcpSupervisor, spec mcpDesiredServer) *mcpServerActor {
	a := &mcpServerActor{
		id:         spec.ID,
		sup:        sup,
		inbox:      make(chan any, 64),
		control:    make(chan any, 16),
		done:       make(chan struct{}),
		stopping:   make(chan struct{}),
		specNotify: make(chan struct{}, 1),
		spec:       spec,
		status:     initialServerStatus(spec),
	}
	a.configSig = a.computeConnectSig(spec)
	a.lastActivity.Store(time.Now().UnixMilli())
	return a
}

// enqueueSpecUpdate coalesces the latest desired spec without ever blocking
// mcpSupervisor, eliminating any two-actor mailbox deadlock cycle.
func (a *mcpServerActor) enqueueSpecUpdate(spec mcpDesiredServer) {
	if a == nil {
		return
	}
	cp := spec
	a.specMu.Lock()
	a.pendingSp = &cp
	a.specMu.Unlock()
	select {
	case a.specNotify <- struct{}{}:
	default:
	}
}

func (a *mcpServerActor) takePendingSpec() (mcpDesiredServer, bool) {
	a.specMu.Lock()
	sp := a.pendingSp
	a.pendingSp = nil
	a.specMu.Unlock()
	if sp == nil {
		return mcpDesiredServer{}, false
	}
	return *sp, true
}

func (a *mcpServerActor) Client() *mcp.Client {
	if a == nil {
		return nil
	}
	return a.clientPtr.Load()
}

func (a *mcpServerActor) Touch() {
	if a != nil {
		a.lastActivity.Store(time.Now().UnixMilli())
	}
}

func (a *mcpServerActor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(a.done)
	defer a.cleanupOnExit()

	a.syncOAuthStatus()
	a.publishState()

	if a.spec.Enabled && !a.spec.LazyConnect {
		a.startConnect()
	}

	idleCheck := time.NewTicker(time.Minute)
	defer idleCheck.Stop()

	for {
		// Control channel has priority (actor invariant #4).
		select {
		case msg := <-a.control:
			if a.handleControl(msg) {
				return
			}
			continue
		default:
		}
		// Drain coalesced spec updates before regular inbox messages so a
		// refresh/wake following Reconcile always sees the latest spec.
		select {
		case <-a.specNotify:
			if sp, ok := a.takePendingSpec(); ok {
				a.onUpdateSpec(sp)
			}
			continue
		default:
		}

		var retryC <-chan time.Time
		if a.retryTimer != nil {
			retryC = a.retryTimer.C
		}
		var toolsC <-chan time.Time
		if a.toolsDebounce != nil {
			toolsC = a.toolsDebounce.C
		}

		select {
		case msg := <-a.control:
			if a.handleControl(msg) {
				return
			}
		case <-a.specNotify:
			if sp, ok := a.takePendingSpec(); ok {
				a.onUpdateSpec(sp)
			}
		case msg := <-a.inbox:
			// Apply any coalesced spec update before inbox commands so a wake
			// or refresh arriving alongside Reconcile never observes a stale spec.
			if sp, ok := a.takePendingSpec(); ok {
				a.onUpdateSpec(sp)
			}
			a.handle(msg)
		case <-retryC:
			a.retryTimer = nil
			if a.spec.Enabled && (!a.spec.LazyConnect || a.woken) && a.status == "error" {
				a.startConnect()
			}
		case <-toolsC:
			a.toolsDebounce = nil
			a.refreshToolsInPlace()
		case <-idleCheck.C:
			a.checkIdlePassivation()
		}
	}
}

func (a *mcpServerActor) handleControl(msg any) bool {
	switch msg.(type) {
	case mcpActorStopMsg, shutdownMsg:
		return true
	}
	return false
}

func (a *mcpServerActor) handle(msg any) {
	switch m := msg.(type) {
	case mcpActorUpdateSpecMsg:
		a.onUpdateSpec(m.Spec)
	case mcpActorWakeMsg:
		a.onWake(m.Reply)
	case mcpActorRefreshMsg:
		a.onRefresh(m.Reply)
	case mcpActorAuthFailedMsg:
		a.onAuthFailed(m.WWWAuth)
	case mcpActorTransportClosedMsg:
		a.onTransportClosed(m.Gen, m.Err)
	case mcpActorConnectDoneMsg:
		a.onConnectDone(m)
	case mcpActorToolsChangedMsg:
		if m.Gen == a.gen {
			a.scheduleToolsDebounce()
		}
	case mcpActorToolsRefreshedMsg:
		if m.Gen == a.gen && a.spec.Enabled {
			a.rawTools = m.Tools
			a.rematerializeTools()
			a.publishState()
		}
	case mcpActorResourcesChangedMsg:
		if m.Gen == a.gen {
			a.refreshResourcesInPlace()
		}
	case mcpActorResourcesRefreshedMsg:
		if m.Gen == a.gen && a.spec.Enabled {
			a.resources = m.Resources
			a.publishState()
		}
	}
}

func (a *mcpServerActor) cleanupOnExit() {
	a.stopOnce.Do(func() { close(a.stopping) })
	a.stopRetryTimer()
	a.stopToolsDebounce()
	a.disconnectCurrent()
	a.resolveWakeWaiters()
	a.resolveRefreshWaiters(fmt.Errorf("server stopped"))
	// Wait for any in-flight connect / stale-close / refresh goroutines to
	// tear down stdio children and PID files before actor exit completes.
	drained := make(chan struct{})
	go func() {
		a.bgWG.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(4 * time.Second):
	}
}

func (a *mcpServerActor) stopRetryTimer() {
	if a.retryTimer != nil {
		a.retryTimer.Stop()
		a.retryTimer = nil
	}
}

func (a *mcpServerActor) stopToolsDebounce() {
	if a.toolsDebounce != nil {
		a.toolsDebounce.Stop()
		a.toolsDebounce = nil
	}
}

func (a *mcpServerActor) resolveWakeWaiters() {
	for _, ch := range a.wakeWaiters {
		close(ch)
	}
	a.wakeWaiters = nil
}

func (a *mcpServerActor) resolveRefreshWaiters(err error) {
	for _, ch := range a.refreshWaiters {
		select {
		case ch <- err:
		default:
		}
	}
	a.refreshWaiters = nil
}

func (a *mcpServerActor) disconnectCurrent() {
	a.gen++
	if a.connectCancel != nil {
		a.connectCancel()
		a.connectCancel = nil
	}
	a.connecting = false
	if c := a.clientPtr.Swap(nil); c != nil {
		a.stderrTail = append([]string(nil), c.StderrTail()...)
		ctx, cancel := context.WithTimeout(context.Background(), mcpServerStopDeadline)
		_ = c.Close(ctx)
		cancel()
	}
}

func (a *mcpServerActor) onUpdateSpec(next mcpDesiredServer) {
	prevSig := a.configSig
	nextSig := a.computeConnectSig(next)
	wasEnabled := a.spec.Enabled
	a.spec = next
	a.configSig = nextSig
	a.syncOAuthStatus()

	if !next.Enabled {
		a.stopRetryTimer()
		a.stopToolsDebounce()
		a.disconnectCurrent()
		a.woken = false
		a.rawTools = nil
		a.resources = nil
		a.instructions = ""
		a.hasResourcesCap = false
		a.lastError = ""
		a.status = initialServerStatus(next)
		_ = mcp.RemoveServerCache(a.sup.mcpCacheDir(), next.CacheName)
		a.materializedDir = ""
		a.publishState()
		a.resolveWakeWaiters()
		return
	}

	// Enabled and already connected with identical connection parameters:
	// only tool policy (enabledTools/disabledTools/tools) or metadata changed.
	if wasEnabled && prevSig == nextSig && a.clientPtr.Load() != nil {
		a.rematerializeTools()
		a.publishState()
		return
	}

	// Connection config/secrets changed or newly enabled:
	// restart connection once cleanly (respecting LazyConnect when not woken).
	// Identical-spec reconciles while already in error backoff must NOT reset
	// retryCount or disturb the exponential backoff timer.
	if prevSig != nextSig || !wasEnabled {
		a.stopRetryTimer()
		a.retryCount = 0
		a.disconnectCurrent()
		if !next.LazyConnect || a.woken {
			a.startConnect()
		} else {
			a.status = "idle"
			a.publishState()
		}
		return
	}

	a.publishState()
}

func (a *mcpServerActor) onWake(reply chan struct{}) {
	a.Touch()
	if !a.spec.Enabled {
		if reply != nil {
			close(reply)
		}
		return
	}
	a.woken = true
	if a.clientPtr.Load() != nil || a.status == "auth_needed" || a.status == "setup_needed" {
		if reply != nil {
			close(reply)
		}
		return
	}
	if reply != nil {
		a.wakeWaiters = append(a.wakeWaiters, reply)
	}
	if !a.connecting {
		a.stopRetryTimer()
		a.retryCount = 0
		a.startConnect()
	}
}

func (a *mcpServerActor) onRefresh(reply chan error) {
	a.Touch()
	if !a.spec.Enabled {
		if reply != nil {
			reply <- nil
		}
		return
	}
	a.woken = true
	a.stopRetryTimer()
	a.retryCount = 0
	a.disconnectCurrent()
	if reply != nil {
		a.refreshWaiters = append(a.refreshWaiters, reply)
	}
	a.startConnect()
}

func (a *mcpServerActor) onAuthFailed(wwwAuth string) {
	a.stopRetryTimer()
	a.disconnectCurrent()
	a.wwwAuthenticate = wwwAuth
	a.status = "auth_needed"
	a.authStatus = "auth_needed"
	a.lastError = "Authentication required"
	a.publishState(a.takeWakeWaiters())
	a.resolveRefreshWaiters(mcp.ErrUnauthorized)
}

func (a *mcpServerActor) onTransportClosed(gen uint64, err error) {
	if gen != a.gen {
		return
	}
	if c := a.clientPtr.Swap(nil); c != nil {
		a.stderrTail = append([]string(nil), c.StderrTail()...)
	}
	if !a.spec.Enabled {
		return
	}
	if errors.Is(err, mcp.ErrUnauthorized) {
		var uerr *mcp.UnauthorizedError
		www := ""
		if errors.As(err, &uerr) {
			www = uerr.WWWAuthenticate
		}
		a.onAuthFailed(www)
		return
	}
	a.status = "error"
	if err != nil {
		a.lastError = a.sup.redact(err.Error())
	} else {
		a.lastError = "MCP server disconnected unexpectedly"
	}
	a.publishState()
	a.scheduleRetry()
}

func (a *mcpServerActor) checkIdlePassivation() {
	if !a.spec.LazyConnect || !a.woken {
		return
	}
	if a.clientPtr.Load() == nil && !a.connecting {
		return
	}
	last := time.UnixMilli(a.lastActivity.Load())
	if time.Since(last) >= mcpWorkspaceIdleTTL {
		a.stopRetryTimer()
		a.stopToolsDebounce()
		a.disconnectCurrent()
		a.woken = false
		a.status = "idle"
		a.publishState()
		trace("mcp.passivate", map[string]any{"server": a.spec.ID})
	}
}

func (a *mcpServerActor) startConnect() {
	if a.connecting || !a.spec.Enabled {
		return
	}
	a.gen++
	gen := a.gen
	ctx, cancel := context.WithCancel(context.Background())
	a.connectCancel = cancel
	a.connecting = true
	a.status = "initializing"
	a.lastError = ""
	a.publishState()

	spec := a.spec
	sup := a.sup

	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		// Acquire bounded connect semaphore (max 4 concurrent connects).
		select {
		case sup.connectSem <- struct{}{}:
			defer func() { <-sup.connectSem }()
		case <-ctx.Done():
			a.post(mcpActorConnectDoneMsg{Gen: gen, Err: ctx.Err()})
			return
		}
		if ctx.Err() != nil {
			a.post(mcpActorConnectDoneMsg{Gen: gen, Err: ctx.Err()})
			return
		}

		start := time.Now()
		client, initRes, toolsList, resources, err := a.connectOnce(ctx, gen, spec)
		latency := time.Since(start).Milliseconds()
		if !a.post(mcpActorConnectDoneMsg{
			Gen:              gen,
			Client:           client,
			InitRes:          initRes,
			RawTools:         toolsList,
			Resources:        resources,
			ConnectLatencyMs: latency,
			Err:              err,
		}) {
			// Actor stopped before connect result could be delivered: close
			// the live client immediately so stdio child processes never leak.
			if client != nil {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = client.Close(closeCtx)
				closeCancel()
			}
		}
	}()
}

func (a *mcpServerActor) connectOnce(ctx context.Context, gen uint64, spec mcpDesiredServer) (*mcp.Client, mcp.InitializeResult, []mcp.Tool, []mcp.Resource, error) {
	secrets := a.sup.secrets.GetScope(spec.SecretScope)
	expanded, missing := plugins.ExpandServerConfig(spec.Config, spec.PluginRoot, spec.PluginData, secrets, spec.PluginScoped)
	if len(missing) > 0 {
		return nil, mcp.InitializeResult{}, nil, nil, fmt.Errorf("missing required variables: %s", strings.Join(missing, ", "))
	}

	var transport mcp.Transport
	switch expanded.Transport() {
	case "stdio":
		if spec.PluginData != "" {
			_ = os.MkdirAll(spec.PluginData, 0o700)
		}
		cwd := expanded.Cwd
		if cwd == "" {
			if spec.WorkspacePath != "" {
				cwd = spec.WorkspacePath
			} else if spec.PluginRoot != "" {
				cwd = spec.PluginRoot
			}
		}
		transport = mcp.NewStdioTransport(mcp.StdioConfig{
			ServerID:       spec.ID,
			Command:        expanded.Command,
			Args:           expanded.Args,
			Env:            expanded.Env,
			Cwd:            cwd,
			PluginRoot:     spec.PluginRoot,
			PluginData:     spec.PluginData,
			Variables:      nil,  // already expanded strictly per-server by plugins.ExpandServerConfig
			PreExpanded:    true, // prevent double expansion or cross-server secret leakage
			IsPlugin:       spec.PluginScoped,
			PIDDir:         a.sup.pidDir(),
			Redact:         a.sup.redact,
			TimeoutSeconds: expanded.TimeoutSeconds,
		})
	case "streamable-http":
		var insecureTLS bool
		var httpProxy string
		if a.sup.cfg != nil {
			if c := a.sup.cfg.load(); c != nil {
				insecureTLS = c.Settings.Insecure
				httpProxy = c.Settings.HTTPProxy
			}
		}
		allowLoopback := expanded.AllowLoopback
		if !allowLoopback {
			if u, err := url.Parse(expanded.EffectiveURL()); err == nil && isLoopbackHost(u.Hostname()) {
				// Explicit loopback URL configured by the user allows loopback connect.
				allowLoopback = true
			}
		}
		transport = mcp.NewHTTPTransport(mcp.HTTPConfig{
			ServerID:           spec.ID,
			URL:                expanded.EffectiveURL(),
			Headers:            expanded.Headers,
			AllowLoopback:      allowLoopback,
			AllowPrivateLAN:    expanded.AllowPrivateLAN,
			AllowInsecureHTTP:  false,
			InsecureTLS:        insecureTLS,
			HTTPProxy:          httpProxy,
			ActiveControlPorts: a.sup.activeControlPorts,
			TokenProvider: func(tctx context.Context) (string, error) {
				if a.sup.oauthMgr == nil {
					return "", nil
				}
				return a.sup.oauthMgr.ValidToken(tctx, spec.ID)
			},
			RefreshToken: func(tctx context.Context) (string, error) {
				if a.sup.oauthMgr == nil {
					return "", nil
				}
				tok, err := a.sup.oauthMgr.RefreshToken(tctx, spec.ID)
				if err == nil {
					a.sup.refreshRedactor()
				}
				return tok, err
			},
			OnUnauthorized: func(wwwAuth string) {
				a.post(mcpActorAuthFailedMsg{WWWAuth: wwwAuth})
			},
			Redact:         a.sup.redact,
			TimeoutSeconds: expanded.TimeoutSeconds,
		})
	default:
		return nil, mcp.InitializeResult{}, nil, nil, fmt.Errorf("invalid MCP server config: must set either command or serverUrl")
	}

	client := mcp.NewClient(transport, mcp.ClientOptions{
		ClientInfo: mcp.ClientInfo{
			Name:    "indirect-code",
			Version: daemonVersion,
		},
		TimeoutSeconds: expanded.TimeoutSeconds,
		OnToolsChanged: func() {
			a.post(mcpActorToolsChangedMsg{Gen: gen})
		},
		OnResourcesChanged: func() {
			a.post(mcpActorResourcesChangedMsg{Gen: gen})
		},
		OnTransportClosed: func(err error) {
			a.post(mcpActorTransportClosedMsg{Gen: gen, Err: err})
		},
	})

	initRes, err := client.Initialize(ctx)
	if err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = client.Close(closeCtx)
		closeCancel()
		return nil, mcp.InitializeResult{}, nil, nil, err
	}

	toolsList, err := client.ListTools(ctx)
	if err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = client.Close(closeCtx)
		closeCancel()
		return nil, mcp.InitializeResult{}, nil, nil, err
	}

	var resources []mcp.Resource
	if initRes.Capabilities.Resources != nil {
		if resList, rErr := client.ListResources(ctx); rErr == nil {
			resources = resList
		}
	}

	return client, initRes, toolsList, resources, nil
}

func (a *mcpServerActor) onConnectDone(m mcpActorConnectDoneMsg) {
	if m.Gen != a.gen {
		// Stale connect result: close orphan client immediately.
		if m.Client != nil {
			a.bgWG.Add(1)
			go func() {
				defer a.bgWG.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = m.Client.Close(ctx)
				cancel()
			}()
		}
		return
	}
	a.connecting = false
	a.connectCancel = nil

	if m.Err != nil {
		if errors.Is(m.Err, mcp.ErrUnauthorized) {
			var uerr *mcp.UnauthorizedError
			www := ""
			if errors.As(m.Err, &uerr) {
				www = uerr.WWWAuthenticate
			}
			a.wwwAuthenticate = www
			a.status = "auth_needed"
			a.authStatus = "auth_needed"
			a.lastError = a.sup.redact(m.Err.Error())
			a.publishState(a.takeWakeWaiters())
			a.resolveRefreshWaiters(m.Err)
			return
		}
		a.status = "error"
		a.lastError = a.sup.redact(m.Err.Error())
		a.publishState(a.takeWakeWaiters())
		a.resolveRefreshWaiters(m.Err)
		a.scheduleRetry()
		return
	}

	a.clientPtr.Store(m.Client)
	a.retryCount = 0
	a.stopRetryTimer()
	a.status = "connected"
	a.lastError = ""
	a.wwwAuthenticate = ""
	a.lastConnectedAt = time.Now().UnixMilli()
	a.connectLatencyMs = m.ConnectLatencyMs
	a.instructions = m.InitRes.Instructions
	a.hasResourcesCap = m.InitRes.Capabilities.Resources != nil
	a.rawTools = m.RawTools
	a.resources = m.Resources
	a.stderrTail = append([]string(nil), m.Client.StderrTail()...)
	a.syncOAuthStatus()
	a.rematerializeTools()
	a.Touch()
	a.publishState(a.takeWakeWaiters())
	a.resolveRefreshWaiters(nil)
}

func (a *mcpServerActor) takeWakeWaiters() []chan struct{} {
	w := a.wakeWaiters
	a.wakeWaiters = nil
	return w
}

func (a *mcpServerActor) scheduleRetry() {
	if a.status != "error" || !a.spec.Enabled || a.retryCount >= mcpMaxRetries {
		return
	}
	idx := a.retryCount
	if idx >= len(mcpBackoffSchedule) {
		idx = len(mcpBackoffSchedule) - 1
	}
	delay := mcpBackoffSchedule[idx]
	a.retryCount++
	a.stopRetryTimer()
	a.retryTimer = time.NewTimer(delay)
}

func (a *mcpServerActor) scheduleToolsDebounce() {
	if a.toolsDebounce != nil {
		a.toolsDebounce.Reset(mcpToolsDebounce)
		return
	}
	a.toolsDebounce = time.NewTimer(mcpToolsDebounce)
}

func (a *mcpServerActor) refreshToolsInPlace() {
	c := a.clientPtr.Load()
	if c == nil || !a.spec.Enabled {
		return
	}
	gen := a.gen
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		toolsList, err := c.ListTools(ctx)
		if err != nil {
			return
		}
		a.post(mcpActorToolsRefreshedMsg{Gen: gen, Tools: toolsList})
	}()
}

type mcpActorToolsRefreshedMsg struct {
	Gen   uint64
	Tools []mcp.Tool
}

type mcpActorResourcesRefreshedMsg struct {
	Gen       uint64
	Resources []mcp.Resource
}

func (a *mcpServerActor) refreshResourcesInPlace() {
	c := a.clientPtr.Load()
	if c == nil || !a.spec.Enabled || !a.hasResourcesCap {
		return
	}
	gen := a.gen
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		resList, err := c.ListResources(ctx)
		if err != nil {
			return
		}
		a.post(mcpActorResourcesRefreshedMsg{Gen: gen, Resources: resList})
	}()
}

func (a *mcpServerActor) post(msg any) bool {
	if a == nil {
		return false
	}
	var supStopping <-chan struct{}
	if a.sup != nil {
		supStopping = a.sup.stopping
	}
	select {
	case a.inbox <- msg:
		return true
	case <-a.stopping:
		return false
	case <-a.done:
		return false
	case <-supStopping:
		return false
	}
}

func (a *mcpServerActor) tryPost(msg any) bool {
	if a == nil {
		return false
	}
	select {
	case a.inbox <- msg:
		return true
	case <-a.done:
		return false
	default:
		return false
	}
}

func (a *mcpServerActor) syncOAuthStatus() {
	if a.spec.Config.Transport() != "streamable-http" {
		a.authStatus = "none"
		a.oauthExpiresAt = 0
		return
	}
	if a.sup.oauthStore != nil {
		if rec, ok := a.sup.oauthStore.Get(a.spec.ID); ok && rec.AccessToken != "" {
			a.authStatus = "authed"
			a.oauthExpiresAt = rec.ExpiresAt
			return
		}
	}
	if a.status == "auth_needed" {
		a.authStatus = "auth_needed"
	} else {
		a.authStatus = "none"
	}
	a.oauthExpiresAt = 0
}

func (a *mcpServerActor) rematerializeTools() {
	if len(a.rawTools) == 0 && strings.TrimSpace(a.instructions) == "" {
		a.materializedDir = ""
		a.materializeFail = false
		return
	}
	// Materialize only enabled non-AppOnly tools so the model never sees
	// disabled or app-only schemas on disk.
	var visible []mcp.Tool
	for _, t := range a.rawTools {
		t.PopulateUIMeta()
		if t.AppOnly || !isMCPToolEnabled(t.Name, a.spec.Config) {
			continue
		}
		visible = append(visible, t)
	}
	dir, _, err := mcp.MaterializeServer(a.sup.mcpCacheDir(), a.spec.CacheName, a.instructions, visible)
	if err != nil {
		// Automatic fallback to Eager per plan §4.2 if cache materialization fails.
		a.materializedDir = ""
		a.materializeFail = true
		trace("mcp.materialize.fallback_eager", map[string]any{"server": a.spec.ID, "error": err.Error()})
		return
	}
	a.materializedDir = dir
	a.materializeFail = false
}

func (a *mcpServerActor) buildSnapshot() *mcpServerSnapshot {
	if c := a.clientPtr.Load(); c != nil {
		a.stderrTail = append([]string(nil), c.StderrTail()...)
	}

	sortedRaw := make([]mcp.Tool, len(a.rawTools))
	copy(sortedRaw, a.rawTools)
	sort.Slice(sortedRaw, func(i, j int) bool { return sortedRaw[i].Name < sortedRaw[j].Name })

	resolved := make([]mcpResolvedTool, 0, len(sortedRaw))
	byName := make(map[string]mcpResolvedTool, len(sortedRaw))
	wireBindings := make(map[string]mcpToolBinding, len(sortedRaw))
	usedWire := map[string]bool{}
	usedFilesLower := map[string]bool{"index": true}

	eagerCount := 0
	lazyCount := 0
	hasUI := false

	for _, t := range sortedRaw {
		t.PopulateUIMeta()
		if t.HasUI {
			hasUI = true
		}
		enabled := isMCPToolEnabled(t.Name, a.spec.Config)
		toolCfg := a.spec.Config.Tools[t.Name]
		eager := toolCfg.IsEager(a.spec.Config.DefaultEager) || a.materializeFail
		bg := strings.ToLower(strings.TrimSpace(toolCfg.Background))
		if bg != "always" {
			bg = "off"
		}

		wireName := mcp.SanitizeMCPName(a.spec.Name, t.Name)
		if usedWire[wireName] {
			wireName = mcp.DisambiguateMCPName(a.spec.Name, t.Name)
		}
		usedWire[wireName] = true

		fileName := ""
		if enabled && !t.AppOnly && a.materializedDir != "" {
			safeTool := mcp.SanitizePathSegment(t.Name)
			if usedFilesLower[strings.ToLower(safeTool)] {
				safeTool = mcp.DisambiguatePathSegment(t.Name)
			}
			usedFilesLower[strings.ToLower(safeTool)] = true
			fileName = safeTool + ".json"
		}

		rt := mcpResolvedTool{
			Tool:             t,
			Enabled:          enabled,
			Eager:            eager,
			Background:       bg,
			WireName:         wireName,
			MaterializedFile: fileName,
		}
		resolved = append(resolved, rt)
		byName[t.Name] = rt

		if enabled && !t.AppOnly {
			if eager {
				eagerCount++
			} else {
				lazyCount++
			}
			wireBindings[wireName] = mcpToolBinding{
				WireName:       wireName,
				ServerID:       a.spec.ID,
				ServerName:     a.spec.Name,
				RemoteToolName: t.Name,
				WorkspaceKey:   a.spec.WorkspaceKey,
				WorkspacePath:  a.spec.WorkspacePath,
				IsWorkspace:    a.spec.WorkspaceKey != "",
				Background:     bg,
				UIResourceURI:  t.UIResourceURI,
			}
		}
	}

	resCopy := append([]mcp.Resource(nil), a.resources...)
	stderrCopy := append([]string(nil), a.stderrTail...)
	for i := range stderrCopy {
		stderrCopy[i] = a.sup.redact(stderrCopy[i])
	}

	return &mcpServerSnapshot{
		Spec:              a.spec,
		Status:            a.status,
		AuthStatus:        a.authStatus,
		OAuthExpiresAt:    a.oauthExpiresAt,
		CommandSummary:    buildCommandSummary(a.spec.Config, a.sup.redact),
		URLHost:           extractURLHost(a.spec.Config.EffectiveURL()),
		Instructions:      a.instructions,
		HasInstructions:   strings.TrimSpace(a.instructions) != "",
		HasResourcesCap:   a.hasResourcesCap,
		HasUI:             hasUI,
		Tools:             resolved,
		ToolsByName:       byName,
		WireBindings:      wireBindings,
		Resources:         resCopy,
		ToolCount:         eagerCount + lazyCount,
		EagerToolCount:    eagerCount,
		LazyToolCount:     lazyCount,
		ResourceCount:     len(resCopy),
		MaterializedDir:   a.materializedDir,
		MaterializeFailed: a.materializeFail,
		LastError:         a.lastError,
		LastConnectedAt:   a.lastConnectedAt,
		ConnectLatencyMs:  a.connectLatencyMs,
		WWWAuthenticate:   a.wwwAuthenticate,
		StderrTail:        stderrCopy,
		TimeoutSeconds:    a.spec.Config.TimeoutSeconds,
	}
}

func (a *mcpServerActor) publishState(closeWaiters ...[]chan struct{}) {
	snap := a.buildSnapshot()
	var waiters []chan struct{}
	for _, w := range closeWaiters {
		waiters = append(waiters, w...)
	}
	a.sup.enqueueStateUpdate(a.spec.ID, snap, waiters)
}

func (a *mcpServerActor) computeConnectSig(spec mcpDesiredServer) string {
	var sec map[string]string
	if a.sup != nil && a.sup.secrets != nil && spec.SecretScope != "" {
		sec = a.sup.secrets.GetScope(spec.SecretScope)
	}
	return serverConnectSignatureWithSecrets(spec, sec)
}

func initialServerStatus(spec mcpDesiredServer) string {
	if !spec.Enabled {
		if spec.DisabledReason != "" {
			return spec.DisabledReason
		}
		return "disabled"
	}
	if spec.LazyConnect {
		return "idle"
	}
	return "initializing"
}

func isMCPToolEnabled(toolName string, cfg plugins.MCPServerConfig) bool {
	if len(cfg.EnabledTools) > 0 {
		allowed := false
		for _, name := range cfg.EnabledTools {
			if name == toolName {
				allowed = true
				break
			}
		}
		if !allowed {
			return false
		}
	}
	for _, name := range cfg.DisabledTools {
		if name == toolName {
			return false
		}
	}
	return true
}

func buildCommandSummary(cfg plugins.MCPServerConfig, redact func(string) string) string {
	if cfg.Transport() != "stdio" {
		return ""
	}
	cmd := filepath.Base(strings.TrimSpace(cfg.Command))
	if cmd == "" || cmd == "." {
		return ""
	}
	if len(cfg.Args) == 0 {
		return cmd
	}
	// Show at most the first non-secret arg tokens (redacting BEFORE truncating
	// so partial secret prefixes can never leak into pull("mcps") snapshots).
	var shown []string
	shown = append(shown, cmd)
	for _, arg := range cfg.Args {
		if len(shown) >= 3 {
			break
		}
		if strings.Contains(arg, "${") {
			shown = append(shown, "…")
			continue
		}
		if redact != nil {
			arg = redact(arg)
		}
		if len(arg) > 32 {
			arg = arg[:29] + "…"
		}
		shown = append(shown, arg)
	}
	return strings.Join(shown, " ")
}

func extractURLHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// serverConnectSignature hashes only the connection-affecting fields of spec
// (so tool policy tweaks don't force a full transport reconnect).
func serverConnectSignature(spec mcpDesiredServer) string {
	return serverConnectSignatureWithSecrets(spec, nil)
}

func serverConnectSignatureWithSecrets(spec mcpDesiredServer, secrets map[string]string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%v|%v|%v|%d|",
		spec.ID, spec.PluginRoot, spec.PluginData, spec.WorkspacePath,
		spec.Config.Command, spec.Config.EffectiveURL(), spec.Config.Cwd, spec.Config.TimeoutSeconds)
	for _, a := range spec.Config.Args {
		_, _ = fmt.Fprintf(h, "A:%s|", a)
	}
	envKeys := make([]string, 0, len(spec.Config.Env))
	for k := range spec.Config.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		_, _ = fmt.Fprintf(h, "E:%s=%s|", k, spec.Config.Env[k])
	}
	hdrKeys := make([]string, 0, len(spec.Config.Headers))
	for k := range spec.Config.Headers {
		hdrKeys = append(hdrKeys, k)
	}
	sort.Strings(hdrKeys)
	for _, k := range hdrKeys {
		_, _ = fmt.Fprintf(h, "H:%s=%s|", k, spec.Config.Headers[k])
	}
	_, _ = fmt.Fprintf(h, "LP:%v|%v|", spec.Config.AllowLoopback, spec.Config.AllowPrivateLAN)
	if spec.Config.OAuth != nil {
		_, _ = fmt.Fprintf(h, "OA:%s|%s|%s|", spec.Config.OAuth.ClientID, spec.Config.OAuth.ClientSecret, strings.Join(spec.Config.OAuth.Scopes, ","))
	}
	if len(secrets) > 0 {
		secKeys := make([]string, 0, len(secrets))
		for k := range secrets {
			secKeys = append(secKeys, k)
		}
		sort.Strings(secKeys)
		for _, k := range secKeys {
			_, _ = fmt.Fprintf(h, "S:%s=%s|", k, secrets[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
