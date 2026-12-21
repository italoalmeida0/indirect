package main

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
)

// root wires every actor together and owns shutdown. No global lock:
// each actor owns its state; the root only passes constructor callbacks.

type root struct {
	dataDir    string
	configPath string

	cfg configCell

	// health is the root watchdog state: last ping round over
	// the infra actors. Served on the health endpoint (see health.go).
	healthMu   sync.Mutex
	healthLast map[string]infraHealth
	healthAt   int64

	sessionSup *sessionSupervisor
	bgSup      *bgSupervisor
	subagents  *subagentSupervisor
	swarms     *swarmSupervisor
	ws         *wsActor
	projects   *projectsActor
	plugins    *pluginsActor
	mcpSup     *mcpSupervisor
	appsSup    *appsSupervisor
	pdfIngest       *pdfIngestService
	secrets         *secretsStore
	vaultHandoffKey []byte
	server          *wsServer
	admin      *sessionAdmin
	maint      *maintenanceWorker
	wg         sync.WaitGroup

	// skillsStop ends the skill-directory watcher (closed once by
	// shutdown); see startSkillWatcher.
	skillsStop     chan struct{}
	skillsStopOnce sync.Once
}

func newRoot(dataDir string) *root {
	return &root{dataDir: dataDir, skillsStop: make(chan struct{})}
}

// startSkillWatcher re-scans <data-dir>/skills in the background: an
// added, edited or removed skill file reloads the registry (the next turn
// request resolves against it) and pings the "config" collection so every
// client re-pulls the skill listing — no daemon restart needed.
func (r *root) startSkillWatcher() {
	store := skillRegistry()
	go store.watch(r.skillsStop, func() {
		if r.server != nil {
			r.server.notifyChange("config")
		}
	})
}

// stopSkillWatcher ends the watcher; safe to call more than once (and on a
// root built without newRoot, whose channel is nil).
func (r *root) stopSkillWatcher() {
	r.skillsStopOnce.Do(func() {
		if r.skillsStop != nil {
			close(r.skillsStop)
		}
	})
}

func (r *root) stopMaintenance() {
	if r != nil && r.maint != nil {
		r.maint.stop()
	}
}

func (r *root) closePDFIngest() {
	if r != nil && r.pdfIngest != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.pdfIngest.Close(ctx)
		cancel()
	}
}

// bootActors starts the infra and session actors (called by main after pairing/config).
func (r *root) bootActors() {
	r.cfg.configDir = r.configPathDir()
	tools.RegisterProtectedDaemonRoot(r.rootDir())
	if r.dataDir != "" && r.dataDir != r.rootDir() {
		tools.RegisterProtectedDaemonRoot(r.dataDir)
	}

	r.ws = newWSActor()
	r.bgSup = newBGSupervisor(r.dataDir)
	r.projects = newProjectsActor(r.dataDir)
	baseControlPorts := func() map[int]struct{} {
		var base map[int]struct{}
		if r.bgSup != nil {
			base = r.bgSup.ActiveControlPorts()
		}
		ipc := currentAdminIPCInfo(r.rootDir())
		if len(base) == 0 && (!ipc.Running || ipc.Port <= 0) {
			return nil
		}
		out := make(map[int]struct{}, len(base)+1)
		for p := range base {
			out[p] = struct{}{}
		}
		if ipc.Running && ipc.Port > 0 {
			out[ipc.Port] = struct{}{}
		}
		return out
	}
	activeControlPorts := func() map[int]struct{} {
		base := baseControlPorts()
		var appPorts map[int]struct{}
		if r.appsSup != nil {
			appPorts = r.appsSup.ActiveControlPorts()
		}
		if len(base) == 0 && len(appPorts) == 0 {
			return nil
		}
		out := make(map[int]struct{}, len(base)+len(appPorts))
		for p := range base {
			out[p] = struct{}{}
		}
		for p := range appPorts {
			out[p] = struct{}{}
		}
		return out
	}
	r.mcpSup = newMCPSupervisor(r.rootDir(), r.dataDir, r.configPathDir(), &r.cfg, activeControlPorts)
	r.plugins = newPluginsActor(r.rootDir(), r.dataDir, r.configPathDir(), &r.cfg)
	r.pdfIngest = newPDFIngestService(r.rootDir(), newWazeroPDFBackend(filepath.Join(r.rootDir(), "cache", "wazero-pdf")))
	r.secrets = newSecretsStore(r.configPathDir())
	r.secrets.SetRecoveryClient(newGatewayRecoveryClient(&r.cfg))
	if len(r.vaultHandoffKey) == secretsKeyBytes {
		_ = r.secrets.UnlockWithKey(r.vaultHandoffKey)
		clear(r.vaultHandoffKey)
		r.vaultHandoffKey = nil
	}
	r.appsSup = newAppsSupervisor(r.rootDir(), r.dataDir, r.configPathDir(), &r.cfg, r.secrets, baseControlPorts)
	r.sessionSup = newSessionSupervisor(r.dataDir, &r.cfg, r.ws, r.bgSup)
	r.subagents = newSubagentSupervisor(r.dataDir, &r.cfg, r.sessionSup, r.bgSup)
	r.swarms = newSwarmSupervisor(r.dataDir, &r.cfg, r.sessionSup, r.bgSup)
	r.sessionSup.plugins = r.plugins
	r.sessionSup.mcpSup = r.mcpSup
	r.sessionSup.appsSup = r.appsSup
	r.sessionSup.pdfIngest = r.pdfIngest
	r.sessionSup.secrets = r.secrets
	r.sessionSup.subagents = r.subagents
	r.sessionSup.swarms = r.swarms

	hostOf := func() string {
		if cfg := r.cfg.load(); cfg != nil {
			return cfg.HostID
		}
		return ""
	}
	emitTo := func(ev any) { r.ws.emit(ev) }
	notifyTo := func(collection string) {
		if r.server != nil {
			r.server.notifyChange(collection)
		}
	}

	// Plugins & MCP supervisor lock-free wiring (strictly mailboxes + atomic snapshots).
	r.plugins.hostID = hostOf
	r.plugins.notify = notifyTo
	r.plugins.projects = r.projects.snapshot
	r.plugins.configuredKeys = r.mcpSup.ConfiguredKeys
	r.plugins.mcpSnapshot = r.mcpSup.Snapshot
	r.plugins.reconcileMCP = r.mcpSup.Reconcile
	if cfg := r.cfg.load(); cfg != nil && len(cfg.DisabledSkills) > 0 {
		skillRegistry().setDisabledSkills(cfg.DisabledSkills)
	}
	r.plugins.onPluginSkills = skillRegistry().setPluginSkills
	r.mcpSup.notify = notifyTo
	r.mcpSup.onStatusForPlugins = r.plugins.NotifyMCPStatusChanged
	r.projects.trustOf = r.plugins.TrustOf
	r.projects.onProjectDeleted = r.plugins.UnwatchWorkspace

	// Session supervisor & subagent supervisor callbacks.
	r.sessionSup.emitFn = emitTo
	r.sessionSup.notifyFn = notifyTo
	r.subagents.plugins = r.plugins
	r.subagents.emit = emitTo
	r.subagents.notify = notifyTo
	r.subagents.hostID = hostOf
	r.swarms.plugins = r.plugins
	r.swarms.emit = emitTo
	r.swarms.notify = notifyTo
	r.swarms.hostID = hostOf

	// BG supervisor callbacks.
	r.bgSup.hostID = hostOf
	r.bgSup.emit = emitTo
	r.bgSup.session = func(id string) (chan Envelope, chan any, bool) {
		res := r.sessionSup.route(id, false)
		if res.Error != "" {
			return nil, nil, false
		}
		return res.Inbox, res.Control, true
	}

	// Admin + projects callbacks.
	r.admin = &sessionAdmin{
		dataDir:   r.dataDir,
		route:     r.sessionSup.route,
		cfg:       &r.cfg,
		emit:      emitTo,
		onEvent:   notifyTo,
		bg:        r.bgSup,
		subagents: r.subagents,
		swarms:    r.swarms,
		search:    r.sessionSup.searchRef(),
	}
	r.admin.purge = r.sessionSup.purge
	r.projects.emit = emitTo
	r.projects.hostID = hostOf
	r.projects.onEvent = notifyTo
	r.projects.purgeSession = r.admin.purgeSession
	r.appsSup.admin = r.admin
	r.appsSup.emit = emitTo
	r.appsSup.notify = notifyTo
	r.appsSup.hostID = hostOf

	// WS dispatch server.
	r.server = newWSServer(r.dataDir, &r.cfg, r.sessionSup, r.bgSup, r.projects, r.admin, r.ws)
	r.server.root = r
	r.server.configDir = r.configPathDir()
	r.server.plugins = r.plugins
	r.server.mcpSup = r.mcpSup
	r.server.appsSup = r.appsSup
	r.server.secrets = r.secrets
	r.server.secretsTransport = newSecretsTransportStore(r.configPathDir())
	r.server.subagents = r.subagents
	r.server.swarms = r.swarms
	r.server.onRemoteKill = r.shutdown
	r.sessionSup.onPurge = r.server.deleteLane

	// Root watchdog: ping infra actors, remember the round.
	go r.watchdogLoop()

	for _, child := range []interface{ run(*sync.WaitGroup) }{
		r.projects, r.ws, r.bgSup, r.subagents, r.swarms, r.mcpSup, r.plugins, r.appsSup,
	} {
		r.wg.Add(1)
		go child.run(&r.wg)
	}
	r.subagents.waitBoot()
	r.swarms.waitBoot()
	r.wg.Add(1)
	go r.sessionSup.run(&r.wg)

	r.maint = startMaintenanceWorker(r.rootDir(), r.dataDir, r.sessionSup, r.sessionSup.searchRef(), r.pdfIngest)
}

func defaultConfig() *DaemonConfig {
	return &DaemonConfig{Settings: HarnessSettings{
		AutoCompactThreshold:         80,
		RespectGitignore:             true,
		ToolRender:                   "box",
		MidTurnSend:                  deliveryQueue,
		Reasoning:                    "medium",
		DefaultAccess:                "auto",
		SensitiveDaemonReadPolicy:    "ask",
		ShellPipeToInterpreterPolicy: "ask",
		JailByDefault:                true,
	}}
}

// infraHealth is one actor's answer to a root ping round.
type infraHealth struct {
	Alive      bool  `json:"alive"`
	QueueDepth int   `json:"queueDepth"`
	Dropped    int64 `json:"dropped,omitempty"`
	Jobs       int   `json:"jobs,omitempty"`
}

// watchdogLoop pings bg/projects/ws every 30s. A silent actor is logged;
// recovery is restart-scoped (a wedged infra actor cannot self-heal, and
// the process manager owns full restarts). Sessions have their own
// supervisor watchdog; this covers the infra actors.
func (r *root) watchdogLoop() {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for range tick.C {
		round := map[string]infraHealth{}
		// bg supervisor: query round-trips the mailbox (alive proxy).
		bgOK := false
		func() {
			defer func() { _ = recover() }()
			reply := make(chan any, 1)
			select {
			case r.bgSup.inbox <- Envelope{Payload: bgQueryMsg{JobID: "", Reply: reply}}:
			case <-time.After(5 * time.Second):
				return
			}
			select {
			case resp := <-reply:
				if _, ok := resp.(bgQueryResult); ok {
					bgOK = true
				}
			case <-time.After(5 * time.Second):
			}
		}()
		round["bg"] = infraHealth{Alive: bgOK}
		// projects actor: list round-trip.
		projOK := false
		func() {
			defer func() { _ = recover() }()
			reply := make(chan any, 1)
			select {
			case r.projects.inbox <- Envelope{Payload: projListMsg{Reply: reply}}:
			case <-time.After(5 * time.Second):
				return
			}
			select {
			case <-reply:
				projOK = true
			case <-time.After(5 * time.Second):
			}
		}()
		round["projects"] = infraHealth{Alive: projOK}
		// ws actor: stats ping.
		wsH := infraHealth{}
		func() {
			defer func() { _ = recover() }()
			reply := make(chan any, 1)
			select {
			case r.ws.control <- wsPingMsg{Reply: reply}:
			case <-time.After(5 * time.Second):
				return
			}
			select {
			case resp := <-reply:
				if st, ok := resp.(wsStats); ok {
					wsH = infraHealth{Alive: true, QueueDepth: st.QueueDepth, Dropped: st.Dropped}
				}
			case <-time.After(5 * time.Second):
			}
		}()
		round["ws"] = wsH
		// plugins actor: control ping.
		if r.plugins != nil {
			plugOK := false
			func() {
				defer func() { _ = recover() }()
				reply := make(chan any, 1)
				select {
				case r.plugins.control <- pluginsPingMsg{Reply: reply}:
				case <-time.After(5 * time.Second):
					return
				}
				select {
				case <-reply:
					plugOK = true
				case <-time.After(5 * time.Second):
				}
			}()
			round["plugins"] = infraHealth{Alive: plugOK}
		}
		// mcp supervisor: control ping.
		if r.mcpSup != nil {
			mcpOK := false
			func() {
				defer func() { _ = recover() }()
				reply := make(chan any, 1)
				select {
				case r.mcpSup.control <- mcpPingMsg{Reply: reply}:
				case <-time.After(5 * time.Second):
					return
				}
				select {
				case <-reply:
					mcpOK = true
				case <-time.After(5 * time.Second):
				}
			}()
			round["mcp"] = infraHealth{Alive: mcpOK}
		}
		// apps supervisor: control ping.
		if r.appsSup != nil {
			appsOK := false
			func() {
				defer func() { _ = recover() }()
				reply := make(chan any, 1)
				select {
				case r.appsSup.control <- appsPingMsg{Reply: reply}:
				case <-time.After(5 * time.Second):
					return
				}
				select {
				case <-reply:
					appsOK = true
				case <-time.After(5 * time.Second):
				}
			}()
			round["apps"] = infraHealth{Alive: appsOK}
		}
		if r.subagents != nil {
			saH := infraHealth{}
			func() {
				defer func() { _ = recover() }()
				reply := make(chan any, 1)
				select {
				case r.subagents.control <- subagentPingMsg{Reply: reply}:
				case <-time.After(5 * time.Second):
					return
				}
				select {
				case resp := <-reply:
					if h, ok := resp.(infraHealth); ok {
						saH = h
					} else {
						saH = infraHealth{Alive: true}
					}
				case <-time.After(5 * time.Second):
				}
			}()
			round["subagents"] = saH
		}
		if r.swarms != nil {
			swH := infraHealth{}
			func() {
				defer func() { _ = recover() }()
				reply := make(chan any, 1)
				select {
				case r.swarms.control <- swarmPingMsg{Reply: reply}:
				case <-time.After(5 * time.Second):
					return
				}
				select {
				case resp := <-reply:
					if h, ok := resp.(infraHealth); ok {
						swH = h
					} else {
						swH = infraHealth{Alive: true}
					}
				case <-time.After(5 * time.Second):
				}
			}()
			round["swarms"] = swH
		}
		healthy := r.sessionSup.watchdogHealthy()
		for _, h := range round {
			healthy = healthy && h.Alive
		}
		reportParentHealth(healthy)
		r.healthMu.Lock()
		r.healthLast = round
		r.healthAt = time.Now().UnixMilli()
		r.healthMu.Unlock()
		for name, h := range round {
			if !h.Alive {
				fmt.Printf("[WARN] root watchdog: infra actor %q unresponsive\n", name)
			}
		}
	}
}

// healthSnapshot returns the last infra ping round (nil before first round).
func (r *root) healthSnapshot() (map[string]infraHealth, int64) {
	r.healthMu.Lock()
	defer r.healthMu.Unlock()
	return r.healthLast, r.healthAt
}
