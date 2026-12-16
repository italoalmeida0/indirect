package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/skills"
)

const (
	pluginWatchEvery      = 2 * time.Second
	pluginSigMaxDepth     = 4
	pluginSigMaxEntries   = 2048
	pluginMaxGitdirBytes  = 4096
)

// WorkspaceTrustStatus is the resolved trust verdict for one directory.
type WorkspaceTrustStatus struct {
	CanonicalPath string
	Key           string
	State         string // "trusted" | "untrusted" | "reapproval_required"
	Trusted       bool
	Reason        string
	InheritedFrom string
}

// mcpDesiredServer is the desired-state spec sent from pluginsActor to mcpSup
// over mcpSup.inbox. All fields are immutable once published.
type mcpDesiredServer struct {
	ID             string
	Name           string
	ServerKey      string
	CacheName      string // safe name for <root>/mcp/<safe>/
	Scope          string // "global" | "workspace" | "plugin"
	PluginDir      string
	PluginName     string
	PluginScope    string // "builtin" | "global" | "workspace" | ""
	PluginRoot     string
	PluginData     string
	ProjectID      string
	WorkspacePath  string
	WorkspaceKey   string
	SecretScope    string
	Config         plugins.MCPServerConfig
	Enabled        bool
	DisabledReason string // "" | "disabled" | "trust_required" | "reapproval_required" | "setup_needed" | "error"
	UnsetVars      []string
	LazyConnect    bool
	PluginScoped   bool
}

// resolvedPlugin combines a discovered plugins.Plugin with its persisted
// PluginState, trust evaluation, secret readiness, and derived UI status.
type resolvedPlugin struct {
	ID                 string
	Plugin             *plugins.Plugin
	State              PluginState
	ProjectID          string
	WorkspacePath      string
	WorkspaceKey       string
	DataPath           string
	SecretScope        string
	Enabled            bool
	UserEnabled        *bool
	ManifestDisabled   bool
	Status             string // "enabled"|"disabled"|"setup_needed"|"auth_needed"|"trust_required"|"reapproval_required"|"error"|"warning"
	ErrorCount         int
	WarningCount       int
	UnsetVariableCount int
	MissingVars        map[string]bool
	ConfiguredVars     map[string]bool
	Trust              WorkspaceTrustStatus
}

// pluginSnapshot is the immutable, lock-free snapshot published by pluginsActor
// and read concurrently by ws_server, projectsActor, turn_options, and
// session_actor without acquiring any lock.
type pluginSnapshot struct {
	UpdatedAt             int64
	Plugins               []*resolvedPlugin
	ByKey                 map[string]*resolvedPlugin // key = scope + "\x00" + wsKey + "\x00" + dir
	DesiredServers        []mcpDesiredServer
	DesiredByID           map[string]mcpDesiredServer
	GlobalRuleFiles            []string
	WorkspaceRuleFiles         map[string][]string               // wsKey -> enabled trusted workspace plugin rules/AGENTS.md
	GlobalPluginSkills         map[string]skills.Skill           // enabled global/builtin plugin skills
	DisabledGlobalPluginSkills map[string]skills.Skill           // loaded metadata for disabled global/builtin plugins (UI listing only, never runtime)
	GlobalSkillErrors          []string                          // load errors from global/builtin plugin skills
	WorkspacePluginSkills      map[string]map[string]skills.Skill // wsKey -> enabled trusted workspace plugin skills
	WorkspaceTrust             map[string]WorkspaceTrustStatus   // wsKey -> last evaluated status
}

func pluginLookupKey(scope, wsKey, dir string) string {
	return scope + "\x00" + wsKey + "\x00" + dir
}

// ---- pluginsActor mailbox messages ----

type pluginsPingMsg struct{ Reply chan any }

type pluginsRefreshMsg struct {
	WorkspacePath string
	Notify        bool
	Reply         chan any
}

type pluginsSetEnabledMsg struct {
	Dir           string
	Scope         string
	WorkspacePath string
	Enabled       bool
	Reply         chan any
}

type pluginsSetTrustMsg struct {
	ProjectID string
	Path      string
	Trusted   bool
	Reply     chan any
}

type pluginsRecordInstallMsg struct {
	Dir           string
	Scope         string
	WorkspacePath string
	State         PluginState
	Reply         chan any
}

type pluginsDeleteStateMsg struct {
	Dir           string
	PluginName    string
	Scope         string
	WorkspacePath string
	Reply         chan any
}

type pluginsSetServerOverrideMsg struct {
	ServerID string
	Update   func(cur MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) // returns (next, keep)
	Reply    chan any
}

type pluginsRefreshWorkspaceDigestMsg struct {
	WorkspacePath string
	OnlyKey       string
	Reply         chan any
}

type pluginsMCPStatusChangedMsg struct{}

type pluginsUnwatchWorkspaceMsg struct {
	WorkspacePath string
}

// pluginsActor owns plugin discovery, Workspace Trust evaluation, and
// DaemonConfig.{Plugins, WorkspacePlugins, TrustedWorkspaces, MCPServerOverrides}
// persistence.
type pluginsActor struct {
	rootDir   string
	dataDir   string
	configDir string
	cfg       *configCell

	inbox   chan Envelope
	control chan any
	done    chan struct{}

	// Lock-free external collaborators (injected by root.bootActors).
	hostID         func() string
	notify         func(collection string)
	projects       func() []ProjectEntry
	configuredKeys func(scope string) map[string]bool
	mcpSnapshot    func() *MCPSnapshot
	reconcileMCP   func(servers []mcpDesiredServer)
	onPluginSkills func(enabled, disabled map[string]skills.Skill, errs []string)

	// Actor-owned state (only touched on the actor goroutine).
	lastGlobalSig string
	lastProjSig   string
	watchedWS     map[string]string // wsKey -> canonical path
	lastProjectWS map[string]bool   // wsKeys seen from projects() on last rescan
	wsSigs        map[string]string // wsKey -> last .indirect signature
	lastPluginSig string
	lastMCPSig    string
	lastSkillSig  string

	snap atomic.Pointer[pluginSnapshot]
}

func newPluginsActor(rootDir, dataDir, configDir string, cfg *configCell) *pluginsActor {
	p := &pluginsActor{
		rootDir:   rootDir,
		dataDir:   dataDir,
		configDir: configDir,
		cfg:       cfg,
		inbox:     make(chan Envelope, inboxCap),
		control:   make(chan any, controlCap),
		done:      make(chan struct{}),
		watchedWS:     map[string]string{},
		lastProjectWS: map[string]bool{},
		wsSigs:        map[string]string{},
	}
	p.snap.Store(&pluginSnapshot{
		ByKey:                      map[string]*resolvedPlugin{},
		DesiredByID:                map[string]mcpDesiredServer{},
		WorkspaceRuleFiles:         map[string][]string{},
		GlobalPluginSkills:         map[string]skills.Skill{},
		DisabledGlobalPluginSkills: map[string]skills.Skill{},
		WorkspacePluginSkills:      map[string]map[string]skills.Skill{},
		WorkspaceTrust:             map[string]WorkspaceTrustStatus{},
	})
	return p
}

// Snapshot returns the latest immutable plugin snapshot lock-free.
func (p *pluginsActor) Snapshot() *pluginSnapshot {
	if p == nil {
		return &pluginSnapshot{}
	}
	if s := p.snap.Load(); s != nil {
		return s
	}
	return &pluginSnapshot{}
}

// TrustOf evaluates Workspace Trust for rawPath lock-free using current
// DaemonConfig and live SHA-256 digests. Safe to call from projectsActor,
// turn_options, session_actor, and ws_server without mailbox hops.
func (p *pluginsActor) TrustOf(rawPath string) (string, bool, string) {
	if p == nil {
		return "untrusted", false, ""
	}
	st := p.EvaluateTrust(rawPath)
	return st.State, st.Trusted, st.Reason
}

// EvaluateTrust returns full WorkspaceTrustStatus lock-free.
func (p *pluginsActor) EvaluateTrust(rawPath string) WorkspaceTrustStatus {
	if p == nil {
		return WorkspaceTrustStatus{State: "untrusted"}
	}
	var cfg *DaemonConfig
	if p.cfg != nil {
		cfg = p.cfg.load()
	}
	return evaluateWorkspaceTrust(rawPath, cfg, p.rootDir, p.dataDir)
}

// RefreshWorkspace synchronously triggers a workspace scan if the workspace's
// .indirect/ signature changed or has not been scanned yet.
func (p *pluginsActor) RefreshWorkspace(workspacePath string) {
	if p == nil || strings.TrimSpace(workspacePath) == "" {
		return
	}
	reply := make(chan any, 1)
	select {
	case p.inbox <- Envelope{Payload: pluginsRefreshMsg{WorkspacePath: workspacePath, Notify: true, Reply: reply}}:
	case <-p.done:
		return
	case <-time.After(replyTimeout):
		return
	}
	select {
	case <-reply:
	case <-p.done:
	case <-time.After(replyTimeout):
	}
}

// NotifyMCPStatusChanged tells pluginsActor that MCP server auth/status changed
// so plugin statuses (e.g. auth_needed) and mirrors can update. Non-blocking.
func (p *pluginsActor) NotifyMCPStatusChanged() {
	if p == nil {
		return
	}
	select {
	case p.inbox <- Envelope{Payload: pluginsMCPStatusChangedMsg{}}:
	default:
	}
}

// UnwatchWorkspace removes a deleted project's workspace from watchedWS and
// rescans immediately so its workspace plugins and MCP servers unload.
func (p *pluginsActor) UnwatchWorkspace(workspacePath string) {
	if p == nil || strings.TrimSpace(workspacePath) == "" {
		return
	}
	select {
	case p.inbox <- Envelope{Payload: pluginsUnwatchWorkspaceMsg{WorkspacePath: workspacePath}}:
	case <-p.done:
	default:
	}
}

func (p *pluginsActor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(p.done)

	// Initial scan at boot so snapshots and MCP desired state are ready
	// immediately.
	p.rescan("", false)

	tick := time.NewTicker(pluginWatchEvery)
	defer tick.Stop()

	for {
		// Drain control channel with priority (actor invariant #4).
		select {
		case msg := <-p.control:
			if p.handleControl(msg) {
				return
			}
			continue
		default:
		}

		select {
		case msg := <-p.control:
			if p.handleControl(msg) {
				return
			}
		case env := <-p.inbox:
			p.handle(env)
		case <-tick.C:
			p.onPollTick()
		}
	}
}

func (p *pluginsActor) handleControl(msg any) bool {
	switch m := msg.(type) {
	case shutdownMsg:
		return true
	case pluginsPingMsg:
		if m.Reply != nil {
			m.Reply <- true
		}
	}
	return false
}

func (p *pluginsActor) handle(env Envelope) {
	switch m := env.Payload.(type) {
	case pluginsPingMsg:
		if m.Reply != nil {
			m.Reply <- true
		}
	case pluginsRefreshMsg:
		p.rescan(m.WorkspacePath, m.Notify)
		if m.Reply != nil {
			m.Reply <- nil
		}
	case pluginsSetEnabledMsg:
		err := p.onSetEnabled(m)
		if m.Reply != nil {
			m.Reply <- err
		}
	case pluginsSetTrustMsg:
		res, err := p.onSetTrust(m)
		if m.Reply != nil {
			if err != nil {
				m.Reply <- err
			} else {
				m.Reply <- res
			}
		}
	case pluginsRecordInstallMsg:
		err := p.onRecordInstall(m)
		if m.Reply != nil {
			m.Reply <- err
		}
	case pluginsDeleteStateMsg:
		err := p.onDeleteState(m)
		if m.Reply != nil {
			m.Reply <- err
		}
	case pluginsSetServerOverrideMsg:
		err := p.onSetServerOverride(m)
		if m.Reply != nil {
			m.Reply <- err
		}
	case pluginsRefreshWorkspaceDigestMsg:
		err := p.onRefreshWorkspaceDigest(m.WorkspacePath, m.OnlyKey)
		if m.Reply != nil {
			m.Reply <- err
		}
	case pluginsMCPStatusChangedMsg:
		p.rescan("", true)
	case pluginsUnwatchWorkspaceMsg:
		if canon, err := canonicalTrustPath(m.WorkspacePath); err == nil && canon != "" {
			k := workspaceKey(canon)
			delete(p.watchedWS, k)
			delete(p.wsSigs, k)
		} else {
			rawClean := filepath.Clean(strings.TrimSpace(m.WorkspacePath))
			for k, ws := range p.watchedWS {
				if pathSamePlatform(ws, rawClean) {
					delete(p.watchedWS, k)
					delete(p.wsSigs, k)
				}
			}
		}
		p.rescan("", true)
	}
}

func (p *pluginsActor) onPollTick() {
	gSig := p.computeGlobalSignature()
	pSig := p.computeProjectsSignature()
	changed := gSig != p.lastGlobalSig || pSig != p.lastProjSig
	if !changed {
		for k, ws := range p.watchedWS {
			sig := computeWorkspaceIndirectSignature(ws)
			if p.wsSigs[k] != sig {
				changed = true
				break
			}
		}
	}
	if changed {
		p.rescan("", true)
	}
}

func (p *pluginsActor) computeGlobalSignature() string {
	var b strings.Builder
	writeDirSig(&b, filepath.Join(p.rootDir, "plugins"), pluginSigMaxDepth, pluginSigMaxEntries)
	b.WriteByte('|')
	writeFileSig(&b, filepath.Join(p.rootDir, "mcp_config.json"))
	b.WriteByte('|')
	writeDirSig(&b, filepath.Join(p.rootDir, "rules"), pluginSigMaxDepth, pluginSigMaxEntries)
	return b.String()
}

func (p *pluginsActor) computeProjectsSignature() string {
	if p.projects == nil {
		return ""
	}
	list := p.projects()
	var b strings.Builder
	for _, pr := range list {
		b.WriteString(pr.ID)
		b.WriteByte('=')
		b.WriteString(pr.Path)
		b.WriteByte(';')
	}
	return b.String()
}

func computeWorkspaceIndirectSignature(wsPath string) string {
	if wsPath == "" {
		return ""
	}
	var b strings.Builder
	writeDirSig(&b, filepath.Join(wsPath, ".indirect"), pluginSigMaxDepth, pluginSigMaxEntries)
	return b.String()
}

func writeFileSig(b *strings.Builder, path string) {
	st, err := os.Stat(path)
	if err != nil {
		b.WriteString("!")
		return
	}
	b.WriteString(strconv.FormatInt(st.Size(), 10))
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(st.ModTime().UnixNano(), 10))
}

func writeDirSig(b *strings.Builder, root string, maxDepth, maxEntries int) {
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		b.WriteString("-")
		return
	}
	count := 0
	_ = filepath.WalkDir(root, func(curr string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		rel, err := filepath.Rel(root, curr)
		if err != nil {
			return nil
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".staging-") || strings.HasPrefix(name, ".backup-") || name == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		depth := strings.Count(filepath.ToSlash(rel), "/") + 1
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		count++
		if count > maxEntries {
			return fs.SkipAll
		}
		b.WriteString(rel)
		b.WriteByte('=')
		if info, err := d.Info(); err == nil {
			b.WriteString(strconv.FormatInt(info.Size(), 10))
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
		}
		b.WriteByte(';')
		return nil
	})
}

func (p *pluginsActor) rescan(extraWS string, allowNotify bool) {
	p.lastGlobalSig = p.computeGlobalSignature()
	p.lastProjSig = p.computeProjectsSignature()

	cfg := &DaemonConfig{}
	if p.cfg != nil {
		if loaded := p.cfg.load(); loaded != nil {
			cfg = loaded
		}
	}

	// Build workspace set: registered projects + previously watched + extraWS.
	wsPaths := map[string]string{}     // wsKey -> canonPath
	wsProjectID := map[string]string{} // wsKey -> projectID
	addWS := func(raw, projID string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		canon, err := canonicalTrustPath(raw)
		if err != nil || canon == "" {
			return
		}
		if st, err := os.Stat(canon); err != nil || !st.IsDir() {
			return
		}
		// Never scan broad roots as plugin workspaces (e.g. Home project).
		if broad, _ := isBroadTrustRoot(canon, p.rootDir, p.dataDir); broad {
			return
		}
		k := workspaceKey(canon)
		wsPaths[k] = canon
		if projID != "" && wsProjectID[k] == "" {
			wsProjectID[k] = projID
		}
	}
	curProjectWS := map[string]bool{}
	if p.projects != nil {
		for _, pr := range p.projects() {
			if pr.Protected {
				continue
			}
			before := len(wsPaths)
			addWS(pr.Path, pr.ID)
			if canon, err := canonicalTrustPath(strings.TrimSpace(pr.Path)); err == nil && canon != "" {
				k := workspaceKey(canon)
				if _, present := wsPaths[k]; present || len(wsPaths) > before {
					curProjectWS[k] = true
				}
			}
		}
	}
	// Prune any previously watched workspace that belonged to a now-deleted project.
	for k, ws := range p.watchedWS {
		if p.lastProjectWS[k] && !curProjectWS[k] {
			continue
		}
		addWS(ws, "")
	}
	if extraWS != "" {
		addWS(extraWS, "")
	}
	p.lastProjectWS = curProjectWS
	p.watchedWS = wsPaths
	nextWSSigs := make(map[string]string, len(wsPaths))
	for k, ws := range wsPaths {
		nextWSSigs[k] = computeWorkspaceIndirectSignature(ws)
	}
	p.wsSigs = nextWSSigs

	var liveMCP *MCPSnapshot
	if p.mcpSnapshot != nil {
		liveMCP = p.mcpSnapshot()
	}

	snap := &pluginSnapshot{
		UpdatedAt:                  time.Now().UnixMilli(),
		ByKey:                      map[string]*resolvedPlugin{},
		DesiredByID:                map[string]mcpDesiredServer{},
		WorkspaceRuleFiles:         map[string][]string{},
		GlobalPluginSkills:         map[string]skills.Skill{},
		DisabledGlobalPluginSkills: map[string]skills.Skill{},
		WorkspacePluginSkills:      map[string]map[string]skills.Skill{},
		WorkspaceTrust:             map[string]WorkspaceTrustStatus{},
	}

	builtinSources := builtinSkillSources()
	usedLogicalNames := map[string]string{} // name -> scope:dir for global/builtin collision detection

	addResolvedPlugin := func(pl *plugins.Plugin, scope, wsPath, wsKey, projectID string, trust WorkspaceTrustStatus) {
		if pl == nil {
			return
		}
		var state PluginState
		if scope == plugins.ScopeWorkspace {
			if wsMap := cfg.WorkspacePlugins[wsKey]; wsMap != nil {
				state = wsMap[pl.Dir]
			}
		} else if cfg.Plugins != nil {
			state = cfg.Plugins[pl.Dir]
		}

		// Detect cross-scope logical name collision between builtin and global.
		if scope == plugins.ScopeBuiltin || scope == plugins.ScopeGlobal {
			lname := pl.EffectiveName()
			if lname != "" {
				if prev, dup := usedLogicalNames[lname]; dup {
					pl.Findings = append(pl.Findings, plugins.ValidationFinding{
						Severity: plugins.SeverityError,
						Code:     "duplicate_plugin_name",
						File:     "plugin.json",
						Message:  fmt.Sprintf("plugin name %q collides with %s", lname, prev),
					})
				} else if !pl.HasErrors() {
					usedLogicalNames[lname] = scope + ":" + pl.Dir
				}
			}
		}

		secretScope := pluginSecretScope(scope, wsKey, pl.Dir)
		configured := map[string]bool{}
		if p.configuredKeys != nil {
			configured = p.configuredKeys(secretScope)
		}

		reqVars := pl.RequiredVariables()
		missingVars := map[string]bool{}
		for _, v := range reqVars {
			if !configured[v.Name] {
				missingVars[v.Name] = true
			}
		}

		errCount, warnCount := countFindings(pl.Findings)
		desiredEnabled := !pl.Manifest.Disabled
		if state.Enabled != nil {
			desiredEnabled = *state.Enabled
		}

		enabled := false
		status := "disabled"
		switch {
		case errCount > 0:
			enabled = false
			status = "error"
		case scope == plugins.ScopeWorkspace && trust.State == "reapproval_required":
			enabled = false
			status = "reapproval_required"
		case scope == plugins.ScopeWorkspace && !trust.Trusted:
			enabled = false
			status = "trust_required"
		case len(missingVars) > 0:
			enabled = false
			status = "setup_needed"
		case !desiredEnabled:
			enabled = false
			status = "disabled"
		default:
			enabled = true
			status = "enabled"
			if warnCount > 0 {
				status = "warning"
			}
		}

		dataPath := ""
		if scope == plugins.ScopeWorkspace {
			dataPath = filepath.Join(p.rootDir, "plugin_data", "ws_"+shortHash8(wsKey)+"_"+pl.Dir)
		} else {
			dataPath = filepath.Join(p.rootDir, "plugin_data", pl.Dir)
		}

		rp := &resolvedPlugin{
			ID:                 makePluginID(scope, wsKey, pl.Dir),
			Plugin:             pl,
			State:              state,
			ProjectID:          projectID,
			WorkspacePath:      wsPath,
			WorkspaceKey:       wsKey,
			DataPath:           dataPath,
			SecretScope:        secretScope,
			Enabled:            enabled,
			UserEnabled:        state.Enabled,
			ManifestDisabled:   pl.Manifest.Disabled,
			Status:             status,
			ErrorCount:         errCount,
			WarningCount:       warnCount,
			UnsetVariableCount: len(missingVars),
			MissingVars:        missingVars,
			ConfiguredVars:     configured,
			Trust:              trust,
		}

		// Export plugin MCP servers to desired list (and upgrade plugin status to
		// auth_needed if any enabled server needs OAuth).
		if pl.MCPConfig != nil && len(pl.MCPConfig.MCPServers) > 0 {
			srvKeys := make([]string, 0, len(pl.MCPConfig.MCPServers))
			for k := range pl.MCPConfig.MCPServers {
				srvKeys = append(srvKeys, k)
			}
			sort.Strings(srvKeys)

			hasAuthNeeded := false
			for _, srvKey := range srvKeys {
				srvCfg := pl.MCPConfig.MCPServers[srvKey]
				srvID := makePluginMCPServerID(scope, wsKey, pl.Dir, srvKey)
				srvName := pl.EffectiveName() + "_" + srvKey
				cacheName := makeMCPCacheName(srvID, srvName)

				if ov, ok := cfg.MCPServerOverrides[srvID]; ok {
					srvCfg = applyMCPServerOverride(srvCfg, ov)
				}

				var srvMissing []string
				for _, v := range srvCfg.Variables {
					if !configured[v.Name] {
						srvMissing = append(srvMissing, v.Name)
					}
				}
				sort.Strings(srvMissing)

				srvEnabled := enabled && !srvCfg.Disabled && len(srvMissing) == 0
				reason := ""
				switch {
				case errCount > 0:
					srvEnabled = false
					reason = "error"
				case scope == plugins.ScopeWorkspace && trust.State == "reapproval_required":
					srvEnabled = false
					reason = "reapproval_required"
				case scope == plugins.ScopeWorkspace && !trust.Trusted:
					srvEnabled = false
					reason = "trust_required"
				case len(srvMissing) > 0:
					srvEnabled = false
					reason = "setup_needed"
				case !enabled || srvCfg.Disabled:
					srvEnabled = false
					reason = "disabled"
				}

				if srvEnabled && liveMCP != nil {
					if liveSrv, ok := liveMCP.ByID[srvID]; ok && liveSrv.AuthStatus == "auth_needed" {
						hasAuthNeeded = true
					}
				}

				ds := mcpDesiredServer{
					ID:             srvID,
					Name:           srvName,
					ServerKey:      srvKey,
					CacheName:      cacheName,
					Scope:          "plugin",
					PluginDir:      pl.Dir,
					PluginName:     pl.EffectiveName(),
					PluginScope:    scope,
					PluginRoot:     pl.RootDir,
					PluginData:     dataPath,
					ProjectID:      projectID,
					WorkspacePath:  wsPath,
					WorkspaceKey:   wsKey,
					SecretScope:    secretScope,
					Config:         srvCfg,
					Enabled:        srvEnabled,
					DisabledReason: reason,
					UnsetVars:      srvMissing,
					LazyConnect:    scope == plugins.ScopeWorkspace,
					PluginScoped:   true,
				}
				snap.DesiredServers = append(snap.DesiredServers, ds)
				snap.DesiredByID[ds.ID] = ds
			}
			if enabled && hasAuthNeeded {
				rp.Status = "auth_needed"
			}
		}

		// Atomic enablement: disabled plugins export ZERO runtime skills and ZERO rules.
		// For disabled global/builtin plugins ONLY (NEVER untrusted workspace plugins),
		// preserve loaded skill metadata in DisabledGlobalPluginSkills so the Skills UI
		// can render the disabled plugin group with an "Enable plugin" CTA.
		if enabled {
			if len(pl.RuleFiles) > 0 {
				if scope == plugins.ScopeWorkspace {
					snap.WorkspaceRuleFiles[wsKey] = append(snap.WorkspaceRuleFiles[wsKey], pl.RuleFiles...)
				} else {
					snap.GlobalRuleFiles = append(snap.GlobalRuleFiles, pl.RuleFiles...)
				}
			}
			if len(pl.SkillFiles) > 0 {
				loadedSkills, skillErrs := loadConfinedPluginSkills(pl, scope, builtinSources)
				if scope == plugins.ScopeWorkspace {
					if snap.WorkspacePluginSkills[wsKey] == nil {
						snap.WorkspacePluginSkills[wsKey] = map[string]skills.Skill{}
					}
					for k, sk := range loadedSkills {
						snap.WorkspacePluginSkills[wsKey][k] = sk
					}
					for _, err := range skillErrs {
						snap.GlobalSkillErrors = append(snap.GlobalSkillErrors, fmt.Sprintf("%s: %v", pl.EffectiveName(), err))
					}
				} else {
					for k, sk := range loadedSkills {
						snap.GlobalPluginSkills[k] = sk
					}
					for _, err := range skillErrs {
						snap.GlobalSkillErrors = append(snap.GlobalSkillErrors, fmt.Sprintf("%s: %v", pl.EffectiveName(), err))
					}
				}
			}
		} else if scope != plugins.ScopeWorkspace && len(pl.SkillFiles) > 0 {
			loadedSkills, _ := loadConfinedPluginSkills(pl, scope, builtinSources)
			for k, sk := range loadedSkills {
				snap.DisabledGlobalPluginSkills[k] = sk
			}
		}

		snap.Plugins = append(snap.Plugins, rp)
		snap.ByKey[pluginLookupKey(scope, wsKey, pl.Dir)] = rp
	}

	// 1. Built-in plugins.
	for _, pl := range loadBuiltinPlugins(p.rootDir) {
		addResolvedPlugin(pl, plugins.ScopeBuiltin, "", "", "", WorkspaceTrustStatus{State: "trusted", Trusted: true})
	}

	// 2. Global plugins (<root>/plugins/*).
	globalPlugins, _ := plugins.LoadDir(filepath.Join(p.rootDir, "plugins"), plugins.ScopeGlobal)
	for _, pl := range globalPlugins {
		addResolvedPlugin(pl, plugins.ScopeGlobal, "", "", "", WorkspaceTrustStatus{State: "trusted", Trusted: true})
	}

	// 3. Global standalone MCP servers (<root>/mcp_config.json).
	p.appendStandaloneMCPServers(snap, filepath.Join(p.rootDir, "mcp_config.json"), "global", "", "", "", WorkspaceTrustStatus{State: "trusted", Trusted: true}, cfg)

	// 4. Workspace plugins & standalone MCPs (deterministic sorted order).
	wsKeys := make([]string, 0, len(wsPaths))
	for k := range wsPaths {
		wsKeys = append(wsKeys, k)
	}
	sort.Strings(wsKeys)
	for _, k := range wsKeys {
		wsPath := wsPaths[k]
		projID := wsProjectID[k]
		trust := evaluateWorkspaceTrust(wsPath, cfg, p.rootDir, p.dataDir)
		snap.WorkspaceTrust[k] = trust

		wsPlugins, _ := plugins.LoadWorkspaceDir(wsPath)
		for _, pl := range wsPlugins {
			addResolvedPlugin(pl, plugins.ScopeWorkspace, wsPath, k, projID, trust)
		}

		// Confined read of <ws>/.indirect/mcp_config.json (only if .indirect doesn't escape).
		if mcpFile, ok := resolveConfinedWorkspaceFile(wsPath, ".indirect/mcp_config.json"); ok {
			p.appendStandaloneMCPServers(snap, mcpFile, "workspace", wsPath, k, projID, trust, cfg)
		}
	}

	sort.Strings(snap.GlobalSkillErrors)

	p.snap.Store(snap)

	// Push updated plugin skills into skillStore.
	skillSig := computeSkillMapSignature(snap.GlobalPluginSkills, snap.DisabledGlobalPluginSkills, snap.GlobalSkillErrors)
	if p.onPluginSkills != nil {
		p.onPluginSkills(snap.GlobalPluginSkills, snap.DisabledGlobalPluginSkills, snap.GlobalSkillErrors)
	}

	// Reconcile MCP supervisor with desired server set.
	if p.reconcileMCP != nil {
		p.reconcileMCP(snap.DesiredServers)
	}

	pluginSig := computePluginListSignature(snap.Plugins)
	mcpSig := computeDesiredServersSignature(snap.DesiredServers)

	if allowNotify && p.notify != nil {
		if pluginSig != p.lastPluginSig {
			p.notify("plugins")
		}
		if mcpSig != p.lastMCPSig {
			p.notify("mcps")
		}
		if skillSig != p.lastSkillSig {
			p.notify("config")
		}
	}
	p.lastPluginSig = pluginSig
	p.lastMCPSig = mcpSig
	p.lastSkillSig = skillSig
}

func (p *pluginsActor) appendStandaloneMCPServers(
	snap *pluginSnapshot,
	filePath string,
	scope string,
	wsPath, wsKey, projectID string,
	trust WorkspaceTrustStatus,
	cfg *DaemonConfig,
) {
	raw, err := os.ReadFile(filePath)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return
	}
	parsed, _ := plugins.ParseMCPConfig(raw, filepath.Base(filePath), false)
	if parsed == nil || len(parsed.MCPServers) == 0 {
		return
	}
	keys := make([]string, 0, len(parsed.MCPServers))
	for k := range parsed.MCPServers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, srvKey := range keys {
		srvCfg := parsed.MCPServers[srvKey]
		srvID := makeStandaloneMCPServerID(scope, wsKey, srvKey)
		cacheName := makeMCPCacheName(srvID, srvKey)
		if ov, ok := cfg.MCPServerOverrides[srvID]; ok {
			srvCfg = applyMCPServerOverride(srvCfg, ov)
		}

		secretScope := standaloneSecretScope(scope, wsKey, srvKey)
		configured := map[string]bool{}
		if p.configuredKeys != nil {
			configured = p.configuredKeys(secretScope)
		}
		var missing []string
		for _, v := range srvCfg.Variables {
			if !configured[v.Name] {
				missing = append(missing, v.Name)
			}
		}
		sort.Strings(missing)

		enabled := !srvCfg.Disabled && len(missing) == 0
		reason := ""
		switch {
		case scope == "workspace" && trust.State == "reapproval_required":
			enabled = false
			reason = "reapproval_required"
		case scope == "workspace" && !trust.Trusted:
			enabled = false
			reason = "trust_required"
		case len(missing) > 0:
			enabled = false
			reason = "setup_needed"
		case srvCfg.Disabled:
			enabled = false
			reason = "disabled"
		}

		ds := mcpDesiredServer{
			ID:             srvID,
			Name:           srvKey,
			ServerKey:      srvKey,
			CacheName:      cacheName,
			Scope:          scope,
			ProjectID:      projectID,
			WorkspacePath:  wsPath,
			WorkspaceKey:   wsKey,
			SecretScope:    secretScope,
			Config:         srvCfg,
			Enabled:        enabled,
			DisabledReason: reason,
			UnsetVars:      missing,
			LazyConnect:    scope == "workspace",
			PluginScoped:   false,
		}
		snap.DesiredServers = append(snap.DesiredServers, ds)
		snap.DesiredByID[ds.ID] = ds
	}
}

func applyMCPServerOverride(base plugins.MCPServerConfig, ov MCPServerPolicyOverride) plugins.MCPServerConfig {
	out := base
	if ov.Disabled != nil {
		out.Disabled = *ov.Disabled
	}
	if ov.EnabledTools != nil {
		out.EnabledTools = append([]string(nil), (*ov.EnabledTools)...)
	}
	if ov.DisabledTools != nil {
		out.DisabledTools = append([]string(nil), (*ov.DisabledTools)...)
	}
	if ov.Tools != nil {
		cp := make(map[string]plugins.MCPToolConfig, len(ov.Tools))
		for k, v := range ov.Tools {
			if v.Eager != nil {
				b := *v.Eager
				v.Eager = &b
			}
			cp[k] = v
		}
		out.Tools = cp
	}
	return out
}

// ---- Config mutations owned exclusively by pluginsActor ----

func (p *pluginsActor) mutateConfig(fn func(cfg *DaemonConfig) error) error {
	if p.cfg == nil {
		return fmt.Errorf("daemon config unavailable")
	}
	mu := p.cfg.writeLock()
	mu.Lock()
	defer mu.Unlock()

	cur := p.cfg.load()
	var next DaemonConfig
	if cur != nil {
		next = *cur
	} else {
		next = *defaultConfig()
	}
	// Deep-copy plugin/trust/override maps so readers of the old pointer never race.
	next.Plugins = clonePluginStateMap(next.Plugins)
	next.WorkspacePlugins = cloneWorkspacePluginStateMap(next.WorkspacePlugins)
	next.TrustedWorkspaces = cloneTrustedWorkspacesMap(next.TrustedWorkspaces)
	next.MCPServerOverrides = cloneMCPOverridesMap(next.MCPServerOverrides)
	next.DisabledSkills = cloneBoolMap(next.DisabledSkills)

	if err := fn(&next); err != nil {
		return err
	}
	if err := saveDaemonConfig(p.configDir, &next); err != nil {
		return err
	}
	p.cfg.store(&next)
	return nil
}

func (p *pluginsActor) onSetEnabled(m pluginsSetEnabledMsg) error {
	scope := normalizePluginScope(m.Scope)
	dir := strings.TrimSpace(m.Dir)
	if !plugins.IsValidInstallDir(dir) {
		return fmt.Errorf("invalid plugin directory %q", dir)
	}
	wsKey := ""
	wsPath := ""
	if scope == plugins.ScopeWorkspace {
		canon, err := canonicalTrustPath(m.WorkspacePath)
		if err != nil || canon == "" {
			return fmt.Errorf("workspace path is required for workspace plugin")
		}
		wsPath = canon
		wsKey = workspaceKey(canon)
	}

	// Ensure snapshot is up-to-date for this workspace before checking status.
	if wsPath != "" {
		p.rescan(wsPath, false)
	}
	snap := p.Snapshot()
	rp := snap.ByKey[pluginLookupKey(scope, wsKey, dir)]
	if rp == nil {
		return fmt.Errorf("plugin %q not found", dir)
	}
	if m.Enabled {
		if rp.ErrorCount > 0 {
			return fmt.Errorf("plugin %q has validation errors and cannot be enabled", rp.Plugin.EffectiveDisplayName())
		}
		if scope == plugins.ScopeWorkspace && !rp.Trust.Trusted {
			if rp.Trust.State == "reapproval_required" {
				return fmt.Errorf("workspace files changed since last approval; re-trust workspace before enabling plugin")
			}
			return fmt.Errorf("workspace must be trusted before enabling plugin")
		}
		if rp.UnsetVariableCount > 0 {
			return fmt.Errorf("configure all required variables before enabling plugin %q", rp.Plugin.EffectiveDisplayName())
		}
	}

	enabledVal := m.Enabled
	now := time.Now().UnixMilli()
	if err := p.mutateConfig(func(cfg *DaemonConfig) error {
		if scope == plugins.ScopeWorkspace {
			if cfg.WorkspacePlugins == nil {
				cfg.WorkspacePlugins = map[string]map[string]PluginState{}
			}
			if cfg.WorkspacePlugins[wsKey] == nil {
				cfg.WorkspacePlugins[wsKey] = map[string]PluginState{}
			}
			st := cfg.WorkspacePlugins[wsKey][dir]
			st.Enabled = &enabledVal
			st.UpdatedAt = now
			if rp.Plugin != nil && rp.Plugin.Digest != "" {
				st.ApprovedDigest = rp.Plugin.Digest
			}
			cfg.WorkspacePlugins[wsKey][dir] = st
		} else {
			if cfg.Plugins == nil {
				cfg.Plugins = map[string]PluginState{}
			}
			st := cfg.Plugins[dir]
			st.Enabled = &enabledVal
			st.UpdatedAt = now
			if rp.Plugin != nil && rp.Plugin.Digest != "" {
				st.ApprovedDigest = rp.Plugin.Digest
			}
			cfg.Plugins[dir] = st
		}
		return nil
	}); err != nil {
		return err
	}

	p.rescan(wsPath, true)
	return nil
}

func (p *pluginsActor) onSetTrust(m pluginsSetTrustMsg) (WorkspaceTrustStatus, error) {
	rawPath := strings.TrimSpace(m.Path)
	if rawPath == "" && strings.TrimSpace(m.ProjectID) != "" && p.projects != nil {
		for _, pr := range p.projects() {
			if pr.ID == m.ProjectID {
				rawPath = pr.Path
				break
			}
		}
	}
	if rawPath == "" {
		return WorkspaceTrustStatus{}, fmt.Errorf("workspace path or projectId is required")
	}
	canon, err := canonicalTrustPath(rawPath)
	if err != nil || canon == "" {
		return WorkspaceTrustStatus{}, fmt.Errorf("cannot resolve workspace path: %v", err)
	}
	if m.Trusted {
		if broad, reason := isBroadTrustRoot(canon, p.rootDir, p.dataDir); broad {
			return WorkspaceTrustStatus{}, fmt.Errorf("cannot trust broad or protected directory: %s", reason)
		}
		if st, err := os.Stat(canon); err != nil || !st.IsDir() {
			return WorkspaceTrustStatus{}, fmt.Errorf("workspace directory does not exist: %s", canon)
		}
	}

	key := workspaceKey(canon)
	var digests map[string]string
	if m.Trusted {
		d, err := plugins.ComputeWorkspaceDigests(canon)
		if err != nil {
			return WorkspaceTrustStatus{}, fmt.Errorf("compute workspace digests: %w", err)
		}
		digests = d
	}

	if err := p.mutateConfig(func(cfg *DaemonConfig) error {
		if cfg.TrustedWorkspaces == nil {
			cfg.TrustedWorkspaces = map[string]WorkspaceTrustEntry{}
		}
		if m.Trusted {
			cfg.TrustedWorkspaces[key] = WorkspaceTrustEntry{
				CanonicalPath:   canon,
				TrustedAt:       time.Now().UnixMilli(),
				ApprovedDigests: digests,
			}
		} else {
			delete(cfg.TrustedWorkspaces, key)
		}
		return nil
	}); err != nil {
		return WorkspaceTrustStatus{}, err
	}

	p.rescan(canon, true)
	if p.notify != nil {
		p.notify("projects")
		p.notify("plugins")
		p.notify("mcps")
	}
	return p.EvaluateTrust(canon), nil
}

func (p *pluginsActor) onRecordInstall(m pluginsRecordInstallMsg) error {
	scope := normalizePluginScope(m.Scope)
	dir := strings.TrimSpace(m.Dir)
	wsPath := ""
	wsKey := ""
	if scope == plugins.ScopeWorkspace {
		canon, err := canonicalTrustPath(m.WorkspacePath)
		if err != nil || canon == "" {
			return fmt.Errorf("invalid workspace path")
		}
		wsPath = canon
		wsKey = workspaceKey(canon)
	}
	if err := p.mutateConfig(func(cfg *DaemonConfig) error {
		if scope == plugins.ScopeWorkspace {
			if cfg.WorkspacePlugins == nil {
				cfg.WorkspacePlugins = map[string]map[string]PluginState{}
			}
			if cfg.WorkspacePlugins[wsKey] == nil {
				cfg.WorkspacePlugins[wsKey] = map[string]PluginState{}
			}
			prev := cfg.WorkspacePlugins[wsKey][dir]
			next := m.State
			// Preserve user enablement choice across upgrades.
			if prev.Enabled != nil && next.Enabled == nil {
				next.Enabled = prev.Enabled
			}
			if prev.InstalledAt > 0 && next.InstalledAt == 0 {
				next.InstalledAt = prev.InstalledAt
			}
			cfg.WorkspacePlugins[wsKey][dir] = next
		} else {
			if cfg.Plugins == nil {
				cfg.Plugins = map[string]PluginState{}
			}
			prev := cfg.Plugins[dir]
			next := m.State
			if prev.Enabled != nil && next.Enabled == nil {
				next.Enabled = prev.Enabled
			}
			if prev.InstalledAt > 0 && next.InstalledAt == 0 {
				next.InstalledAt = prev.InstalledAt
			}
			cfg.Plugins[dir] = next
		}
		return nil
	}); err != nil {
		return err
	}
	p.rescan(wsPath, true)
	return nil
}

func (p *pluginsActor) onDeleteState(m pluginsDeleteStateMsg) error {
	scope := normalizePluginScope(m.Scope)
	dir := strings.TrimSpace(m.Dir)
	wsPath := ""
	wsKey := ""
	if scope == plugins.ScopeWorkspace && m.WorkspacePath != "" {
		if canon, err := canonicalTrustPath(m.WorkspacePath); err == nil {
			wsPath = canon
			wsKey = workspaceKey(canon)
		}
	}
	if err := p.mutateConfig(func(cfg *DaemonConfig) error {
		if scope == plugins.ScopeWorkspace {
			if cfg.WorkspacePlugins != nil && cfg.WorkspacePlugins[wsKey] != nil {
				delete(cfg.WorkspacePlugins[wsKey], dir)
				if len(cfg.WorkspacePlugins[wsKey]) == 0 {
					delete(cfg.WorkspacePlugins, wsKey)
				}
			}
		} else if cfg.Plugins != nil {
			delete(cfg.Plugins, dir)
		}
		// Clean up any per-server overrides belonging to this uninstalled plugin.
		prefix := "plugin:" + dir + ":"
		if scope == plugins.ScopeWorkspace {
			prefix = "wsplugin:" + shortHash8(wsKey) + ":" + dir + ":"
		}
		for srvID := range cfg.MCPServerOverrides {
			if strings.HasPrefix(srvID, prefix) {
				delete(cfg.MCPServerOverrides, srvID)
			}
		}
		// Prune per-skill disabled entries belonging to the uninstalled plugin.
		if len(cfg.DisabledSkills) > 0 {
			var skillPrefixes []string
			if ns := strings.TrimSpace(m.PluginName); ns != "" {
				skillPrefixes = append(skillPrefixes, ns+":")
			}
			if dir != "" && dir != strings.TrimSpace(m.PluginName) {
				skillPrefixes = append(skillPrefixes, dir+":")
			}
			for skillKey := range cfg.DisabledSkills {
				for _, sp := range skillPrefixes {
					if strings.HasPrefix(skillKey, sp) {
						delete(cfg.DisabledSkills, skillKey)
						break
					}
				}
			}
			if len(cfg.DisabledSkills) == 0 {
				cfg.DisabledSkills = nil
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if cfg := p.cfg.load(); cfg != nil {
		skillRegistry().setDisabledSkills(cfg.DisabledSkills)
	}
	p.rescan(wsPath, true)
	return nil
}

func (p *pluginsActor) onSetServerOverride(m pluginsSetServerOverrideMsg) error {
	if strings.TrimSpace(m.ServerID) == "" || m.Update == nil {
		return fmt.Errorf("serverId is required")
	}
	if err := p.mutateConfig(func(cfg *DaemonConfig) error {
		if cfg.MCPServerOverrides == nil {
			cfg.MCPServerOverrides = map[string]MCPServerPolicyOverride{}
		}
		cur := cfg.MCPServerOverrides[m.ServerID]
		next, keep := m.Update(cur)
		if !keep {
			delete(cfg.MCPServerOverrides, m.ServerID)
		} else {
			cfg.MCPServerOverrides[m.ServerID] = next
		}
		return nil
	}); err != nil {
		return err
	}
	p.rescan("", true)
	return nil
}

// onRefreshWorkspaceDigest updates ONLY the specified single key in
// ApprovedDigests for a workspace that is currently trusted, and ONLY if every
// other approved/live key under .indirect/ still matches identically. If an
// unrelated file (for example .indirect/hooks.json) changed concurrently during
// an async operation such as a slow git install, ApprovedDigests is left
// untouched so the workspace enters reapproval_required.
func (p *pluginsActor) onRefreshWorkspaceDigest(rawWS, onlyKey string) error {
	onlyKey = strings.TrimSpace(onlyKey)
	if onlyKey == "" {
		return fmt.Errorf("onlyKey is required for workspace digest refresh")
	}
	canon, err := canonicalTrustPath(rawWS)
	if err != nil || canon == "" {
		return nil
	}
	key := workspaceKey(canon)
	return p.mutateConfig(func(cfg *DaemonConfig) error {
		if cfg.TrustedWorkspaces == nil {
			return nil
		}
		ent, ok := cfg.TrustedWorkspaces[key]
		if !ok {
			return nil
		}
		live, err := plugins.ComputeWorkspaceDigests(canon)
		if err != nil {
			return err
		}
		for k, approvedHash := range ent.ApprovedDigests {
			if k == onlyKey {
				continue
			}
			if liveHash, exists := live[k]; !exists || liveHash != approvedHash {
				return nil
			}
		}
		for k := range live {
			if k == onlyKey {
				continue
			}
			if _, exists := ent.ApprovedDigests[k]; !exists {
				return nil
			}
		}
		next := make(map[string]string, len(ent.ApprovedDigests)+1)
		for k, v := range ent.ApprovedDigests {
			next[k] = v
		}
		if v, exists := live[onlyKey]; exists {
			next[onlyKey] = v
		} else {
			delete(next, onlyKey)
		}
		ent.ApprovedDigests = next
		cfg.TrustedWorkspaces[key] = ent
		return nil
	})
}

// ---- Workspace Trust evaluation (canonical, broad-root, bidirectional Git worktree, hash-pinning) ----

func evaluateWorkspaceTrust(rawPath string, cfg *DaemonConfig, daemonRoot, slotDir string) WorkspaceTrustStatus {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return WorkspaceTrustStatus{State: "untrusted", Trusted: false}
	}
	canon, err := canonicalTrustPath(rawPath)
	if err != nil || canon == "" {
		return WorkspaceTrustStatus{State: "untrusted", Trusted: false, Reason: "Path cannot be resolved"}
	}
	key := workspaceKey(canon)
	out := WorkspaceTrustStatus{
		CanonicalPath: canon,
		Key:           key,
		State:         "untrusted",
		Trusted:       false,
	}

	if broad, reason := isBroadTrustRoot(canon, daemonRoot, slotDir); broad {
		out.Reason = reason
		return out
	}

	if cfg == nil || len(cfg.TrustedWorkspaces) == 0 {
		return out
	}

	// 1. Direct exact trust entry on canonical path.
	if ent, ok := cfg.TrustedWorkspaces[key]; ok {
		live, dErr := plugins.ComputeWorkspaceDigests(canon)
		if dErr != nil {
			out.State = "reapproval_required"
			out.Reason = fmt.Sprintf("Unable to verify .indirect/ digests: %v", dErr)
			return out
		}
		if plugins.DigestsEqual(live, ent.ApprovedDigests) {
			out.State = "trusted"
			out.Trusted = true
			return out
		}
		out.State = "reapproval_required"
		out.Reason = "Workspace .indirect/ files changed since last approval"
		return out
	}

	// 2. Bidirectional Git worktree verification: inherit trust from the
	// verified main repository worktree ONLY when .git -> commondir ->
	// worktrees/<name>/gitdir points back to <canon>/.git.
	if mainRoot, ok := resolveVerifiedGitMainWorktree(canon); ok {
		if broad, _ := isBroadTrustRoot(mainRoot, daemonRoot, slotDir); !broad {
			if mainEnt, ok := cfg.TrustedWorkspaces[workspaceKey(mainRoot)]; ok {
				mainLive, mErr := plugins.ComputeWorkspaceDigests(mainRoot)
				if mErr != nil || !plugins.DigestsEqual(mainLive, mainEnt.ApprovedDigests) {
					out.State = "reapproval_required"
					out.Reason = "Main repository .indirect/ files changed since last approval"
					out.InheritedFrom = mainRoot
					return out
				}
				live, dErr := plugins.ComputeWorkspaceDigests(canon)
				if dErr != nil {
					out.State = "reapproval_required"
					out.Reason = fmt.Sprintf("Unable to verify worktree .indirect/ digests: %v", dErr)
					out.InheritedFrom = mainRoot
					return out
				}
				if len(live) == 0 || plugins.DigestsEqual(live, mainEnt.ApprovedDigests) {
					out.State = "trusted"
					out.Trusted = true
					out.InheritedFrom = mainRoot
					return out
				}
				out.State = "reapproval_required"
				out.Reason = "Git worktree .indirect/ files differ from approved repository digests"
				out.InheritedFrom = mainRoot
				return out
			}
		}
	}

	// 3. Ancestor directory inheritance (never crossing a broad root, and never
	// auto-trusting a child directory that introduces its own .indirect/).
	cur := filepath.Dir(canon)
	for cur != "" && cur != canon {
		if broad, _ := isBroadTrustRoot(cur, daemonRoot, slotDir); broad {
			break
		}
		ancKey := workspaceKey(cur)
		if ancEnt, ok := cfg.TrustedWorkspaces[ancKey]; ok {
			// Child has its own .indirect/ -> require explicit trust on child.
			if childDigests, dErr := plugins.ComputeWorkspaceDigests(canon); dErr != nil || len(childDigests) > 0 {
				return out
			}
			ancLive, dErr := plugins.ComputeWorkspaceDigests(cur)
			if dErr != nil || !plugins.DigestsEqual(ancLive, ancEnt.ApprovedDigests) {
				out.State = "reapproval_required"
				out.Reason = "Parent workspace .indirect/ files changed since last approval"
				out.InheritedFrom = cur
				return out
			}
			out.State = "trusted"
			out.Trusted = true
			out.InheritedFrom = cur
			return out
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	return out
}

// resolveVerifiedGitMainWorktree verifies that canonWS is a real linked Git
// worktree of a main repository using bidirectional pointers:
//  1. <canonWS>/.git is a regular file (not a symlink) containing "gitdir: <path>"
//  2. <gitdir> is inside <commonGitDir>/worktrees/ (via <gitdir>/commondir)
//  3. <gitdir>/gitdir points BACK to <canonWS>/.git
func resolveVerifiedGitMainWorktree(canonWS string) (string, bool) {
	dotGit := filepath.Join(canonWS, ".git")
	st, err := os.Lstat(dotGit)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	raw, err := readBoundedFile(dotGit, pluginMaxGitdirBytes)
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(raw))
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = strings.TrimSpace(line[:nl])
	}
	const prefix = "gitdir:"
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return "", false
	}
	gitDirRef := strings.TrimSpace(line[len(prefix):])
	if gitDirRef == "" {
		return "", false
	}
	if !filepath.IsAbs(gitDirRef) {
		gitDirRef = filepath.Join(canonWS, gitDirRef)
	}
	gitDir, err := canonicalTrustPath(gitDirRef)
	if err != nil {
		return "", false
	}
	if gst, err := os.Stat(gitDir); err != nil || !gst.IsDir() {
		return "", false
	}

	// Read <gitDir>/commondir to locate the main repository's .git directory.
	commonPath := filepath.Join(gitDir, "commondir")
	cst, err := os.Lstat(commonPath)
	if err != nil || !cst.Mode().IsRegular() {
		return "", false
	}
	commonRaw, err := readBoundedFile(commonPath, pluginMaxGitdirBytes)
	if err != nil {
		return "", false
	}
	commonRef := strings.TrimSpace(string(commonRaw))
	if commonRef == "" {
		return "", false
	}
	if !filepath.IsAbs(commonRef) {
		commonRef = filepath.Join(gitDir, commonRef)
	}
	commonGitDir, err := canonicalTrustPath(commonRef)
	if err != nil {
		return "", false
	}
	// Require commonGitDir to be an actual ".git" directory so non-.git subtrees
	// inside a trusted repo (e.g. trusted/vendor/worktrees/w1) cannot spoof
	// linked-worktree trust inheritance. Match case-insensitively on Windows.
	baseGit := filepath.Base(commonGitDir)
	if (runtime.GOOS == "windows" && !strings.EqualFold(baseGit, ".git")) || (runtime.GOOS != "windows" && baseGit != ".git") {
		return "", false
	}
	if cstDir, err := os.Stat(commonGitDir); err != nil || !cstDir.IsDir() {
		return "", false
	}
	// Verify gitDir sits inside <commonGitDir>/worktrees/<name>.
	worktreesDir := filepath.Join(commonGitDir, "worktrees")
	if !pathSamePlatform(filepath.Dir(gitDir), worktreesDir) {
		return "", false
	}

	// Bidirectional back-pointer: <gitDir>/gitdir must point back to <canonWS>/.git.
	backFile := filepath.Join(gitDir, "gitdir")
	bst, err := os.Lstat(backFile)
	if err != nil || !bst.Mode().IsRegular() {
		return "", false
	}
	backRaw, err := readBoundedFile(backFile, pluginMaxGitdirBytes)
	if err != nil {
		return "", false
	}
	backRef := strings.TrimSpace(string(backRaw))
	if backRef == "" {
		return "", false
	}
	if !filepath.IsAbs(backRef) {
		backRef = filepath.Join(gitDir, backRef)
	}
	backCanon, err := canonicalTrustPath(backRef)
	if err != nil {
		return "", false
	}
	expectedDotGit, err := canonicalTrustPath(dotGit)
	if err != nil {
		expectedDotGit = filepath.Clean(dotGit)
	}
	if !pathSamePlatform(backCanon, expectedDotGit) {
		return "", false
	}

	mainRoot := filepath.Dir(commonGitDir)
	if mainRoot == "" || mainRoot == commonGitDir {
		return "", false
	}
	mainCanon, err := canonicalTrustPath(mainRoot)
	if err != nil {
		return "", false
	}
	if pathSamePlatform(mainCanon, canonWS) {
		return "", false
	}
	return mainCanon, true
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return data, nil
}

// readBoundedPreview reads up to maxBytes of UTF-8 text from path, returning a
// cleanly truncated preview (instead of empty output) when the file is larger.
func readBoundedPreview(path string, maxBytes int64) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", false, err
	}
	if int64(len(data)) <= maxBytes {
		return string(data), false, nil
	}
	trimmed := data[:maxBytes]
	// Trim any partial trailing multi-byte UTF-8 sequence (at most 3 bytes).
	for i := 0; i < 4 && len(trimmed) > 0 && !utf8.Valid(trimmed); i++ {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return string(trimmed) + "\n… [truncated]", true, nil
}

// ensureConfinedWorkspaceSubpath verifies that every existing component along
// <canonWS>/<relParts...> is NOT a symlink, resolves strictly within canonWS,
// and matches the expected directory/regular-file type before any workspace
// mutation under .indirect/.
func ensureConfinedWorkspaceSubpath(canonWS string, expectDir bool, relParts ...string) (string, error) {
	if strings.TrimSpace(canonWS) == "" || len(relParts) == 0 {
		return "", fmt.Errorf("invalid workspace path")
	}
	cur := filepath.Clean(canonWS)
	for i, part := range relParts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`) {
			return "", fmt.Errorf("invalid workspace subpath component %q", part)
		}
		next := filepath.Join(cur, part)
		isLast := i == len(relParts)-1
		fi, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				rem := append([]string{cur}, relParts[i:]...)
				return filepath.Join(rem...), nil
			}
			return "", err
		}
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", fmt.Errorf("refusing to follow symlink or junction at %s", strings.Join(relParts[:i+1], "/"))
		}
		resolved, err := plugins.EvalPath(next)
		if err != nil {
			return "", err
		}
		resolved = filepath.Clean(resolved)
		if !pathWithinOrEqual(canonWS, resolved) {
			return "", fmt.Errorf("path %s escapes workspace root", strings.Join(relParts[:i+1], "/"))
		}
		if !isLast {
			if !fi.IsDir() {
				return "", fmt.Errorf("workspace path %s is not a directory", strings.Join(relParts[:i+1], "/"))
			}
		} else {
			if expectDir && !fi.IsDir() {
				return "", fmt.Errorf("workspace path %s is not a directory", strings.Join(relParts[:i+1], "/"))
			}
			if !expectDir && !fi.Mode().IsRegular() {
				return "", fmt.Errorf("workspace path %s is not a regular file", strings.Join(relParts[:i+1], "/"))
			}
		}
		cur = resolved
	}
	return cur, nil
}

// resolveConfinedPluginPath verifies that <pluginRoot>/<relParts...> exists,
// resolves strictly inside canonical pluginRoot, and matches expectDir.
func resolveConfinedPluginPath(pluginRoot string, expectDir bool, relParts ...string) (string, error) {
	canonRoot, err := canonicalTrustPath(pluginRoot)
	if err != nil || canonRoot == "" {
		return "", fmt.Errorf("invalid plugin root")
	}
	parts := append([]string{canonRoot}, relParts...)
	candidate := filepath.Join(parts...)
	if _, err := os.Lstat(candidate); err != nil {
		return "", err
	}
	resolved, err := plugins.EvalPath(candidate)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if !pathWithinOrEqual(canonRoot, resolved) {
		return "", fmt.Errorf("path escapes plugin root")
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if expectDir && !st.IsDir() {
		return "", fmt.Errorf("expected directory")
	}
	if !expectDir && !st.Mode().IsRegular() {
		return "", fmt.Errorf("expected regular file")
	}
	return resolved, nil
}

// resolveConfinedPluginFilePath verifies that targetPath resolves to a regular
// file strictly inside canonical pluginRoot.
func resolveConfinedPluginFilePath(pluginRoot, targetPath string) (string, error) {
	canonRoot, err := canonicalTrustPath(pluginRoot)
	if err != nil || canonRoot == "" {
		return "", fmt.Errorf("invalid plugin root")
	}
	if _, err := os.Lstat(targetPath); err != nil {
		return "", err
	}
	resolved, err := plugins.EvalPath(targetPath)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if !pathWithinOrEqual(canonRoot, resolved) {
		return "", fmt.Errorf("path escapes plugin root")
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("expected regular file")
	}
	return resolved, nil
}

const maxConfinedPluginSkillBytes = 512 * 1024

// loadConfinedPluginSkills loads only the validated SkillFiles of pl inside a
// confined skills/ directory under pl.RootDir, ensuring escaping directory or
// file symlinks are never opened.
func loadConfinedPluginSkills(pl *plugins.Plugin, scope string, builtins []skills.Source) (map[string]skills.Skill, []error) {
	if pl == nil || len(pl.SkillFiles) == 0 {
		return map[string]skills.Skill{}, nil
	}
	skillsDir, err := resolveConfinedPluginPath(pl.RootDir, true, "skills")
	if err != nil {
		return map[string]skills.Skill{}, nil
	}
	roots := make([]skills.Source, 0, len(pl.SkillFiles))
	var errs []error
	for _, sf := range pl.SkillFiles {
		resolved, rErr := resolveConfinedPluginFilePath(pl.RootDir, sf)
		if rErr != nil || !pathWithinOrEqual(skillsDir, resolved) {
			errs = append(errs, fmt.Errorf("skill %s: path escapes plugin skills directory", filepath.Base(sf)))
			continue
		}
		data, bErr := readBoundedFile(resolved, maxConfinedPluginSkillBytes)
		if bErr != nil {
			errs = append(errs, fmt.Errorf("skill %s: %w", filepath.Base(sf), bErr))
			continue
		}
		roots = append(roots, skills.Source{Path: resolved, Data: data})
	}
	if len(roots) == 0 {
		return map[string]skills.Skill{}, errs
	}
	loaded, loadErrs := skills.LoadPluginSkillSources(
		pl.Dir,
		pl.EffectiveName(),
		pl.EffectiveDisplayName(),
		scope,
		roots,
		builtins,
	)
	errs = append(errs, loadErrs...)
	if scope == plugins.ScopeWorkspace {
		keys := make([]string, 0, len(loaded))
		for k := range loaded {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sk := loaded[k]
			if sk.Base {
				delete(loaded, k)
				errs = append(errs, fmt.Errorf("skill %s: workspace plugin skill %q cannot declare base: true (base skills are host-wide only)", filepath.Base(sk.Path), k))
			}
		}
	}
	return loaded, errs
}

// canonicalTrustPath resolves ~, makes path absolute, and resolves symlinks on
// the path or its deepest existing ancestor (same semantics as canonicalOrParent).
func canonicalTrustPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty path")
	}
	p := resolvePath(raw)
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	if resolved, err := plugins.EvalPath(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Walk upward until an existing ancestor can be EvalPath'd.
	var suffix []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		suffix = append([]string{filepath.Base(cur)}, suffix...)
		cur = parent
		if resolved, err := plugins.EvalPath(cur); err == nil {
			parts := append([]string{filepath.Clean(resolved)}, suffix...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func workspaceKey(canonPath string) string {
	c := filepath.Clean(canonPath)
	if runtime.GOOS == "windows" {
		return strings.ToLower(c)
	}
	return c
}

func pathSamePlatform(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func pathWithinOrEqual(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	if pathSamePlatform(r, t) {
		return true
	}
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	sep := string(filepath.Separator)
	prefix := strings.TrimRight(r, sep) + sep
	return strings.HasPrefix(t, prefix)
}

func isBroadTrustRoot(canonPath, daemonRoot, slotDir string) (bool, string) {
	clean := filepath.Clean(canonPath)
	if filepath.Dir(clean) == clean {
		return true, "Filesystem root cannot be trusted"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if hCanon, err := canonicalTrustPath(home); err == nil && pathSamePlatform(clean, hCanon) {
			return true, "Home directory cannot be trusted as a workspace"
		}
		if pathSamePlatform(clean, filepath.Clean(home)) {
			return true, "Home directory cannot be trusted as a workspace"
		}
	}
	if tmp := os.TempDir(); tmp != "" {
		if tCanon, err := canonicalTrustPath(tmp); err == nil && pathSamePlatform(clean, tCanon) {
			return true, "Temporary directory root cannot be trusted"
		}
		if pathSamePlatform(clean, filepath.Clean(tmp)) {
			return true, "Temporary directory root cannot be trusted"
		}
	}
	slashed := strings.ToLower(filepath.ToSlash(clean))
	switch slashed {
	case "/tmp", "/var", "/var/tmp", "/private/tmp", "/etc", "/usr", "/opt", "/users", "/home",
		"c:/users", "c:/windows", "c:/program files", "c:/program files (x86)":
		return true, "System directory cannot be trusted"
	}
	if daemonRoot != "" {
		if dr, err := canonicalTrustPath(daemonRoot); err == nil && pathWithinOrEqual(dr, clean) {
			return true, "Daemon data directory cannot be trusted as a workspace"
		}
	}
	if slotDir != "" {
		if sd, err := canonicalTrustPath(slotDir); err == nil && pathWithinOrEqual(sd, clean) {
			return true, "Daemon slot directory cannot be trusted as a workspace"
		}
	}
	return false, ""
}

func resolveConfinedWorkspaceFile(canonWS, relSlash string) (string, bool) {
	if canonWS == "" {
		return "", false
	}
	indirectPath := filepath.Join(canonWS, ".indirect")
	if _, err := os.Lstat(indirectPath); err != nil {
		return "", false
	}
	resolvedIndirect, err := plugins.EvalPath(indirectPath)
	if err != nil || !pathWithinOrEqual(canonWS, resolvedIndirect) {
		return "", false
	}
	full := filepath.Join(canonWS, filepath.FromSlash(relSlash))
	if _, err := os.Lstat(full); err != nil {
		return "", false
	}
	resolved, err := plugins.EvalPath(full)
	if err != nil || !pathWithinOrEqual(canonWS, resolved) {
		return "", false
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
}

// ---- ID & serialization helpers ----

func shortHash8(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func normalizePluginScope(s string) string {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case plugins.ScopeBuiltin:
		return plugins.ScopeBuiltin
	case plugins.ScopeWorkspace:
		return plugins.ScopeWorkspace
	default:
		return plugins.ScopeGlobal
	}
}

func makePluginID(scope, wsKey, dir string) string {
	if scope == plugins.ScopeWorkspace {
		return "workspace:" + shortHash8(wsKey) + ":" + dir
	}
	return scope + ":" + dir
}

func pluginSecretScope(scope, wsKey, dir string) string {
	if scope == plugins.ScopeWorkspace {
		return plugins.SecretScopePlugin("ws:" + shortHash8(wsKey) + ":" + dir)
	}
	return plugins.SecretScopePlugin(dir)
}

func makePluginMCPServerID(scope, wsKey, dir, serverKey string) string {
	if scope == plugins.ScopeWorkspace {
		return "wsplugin:" + shortHash8(wsKey) + ":" + dir + ":" + serverKey
	}
	if scope == plugins.ScopeBuiltin {
		return "builtin:" + dir + ":" + serverKey
	}
	return "plugin:" + dir + ":" + serverKey
}

func makeMCPCacheName(serverID, label string) string {
	san := strings.ToLower(mcp.SanitizePathSegment(label))
	if san == "" {
		san = "srv"
	}
	if len(san) > 55 {
		san = strings.TrimRight(san[:55], "_")
	}
	if san == "" {
		san = "srv"
	}
	return san + "_" + shortHash8(serverID)
}

func makeStandaloneMCPServerID(scope, wsKey, serverKey string) string {
	if scope == "workspace" {
		return "ws:" + shortHash8(wsKey) + ":" + serverKey
	}
	return serverKey
}

func standaloneSecretScope(scope, wsKey, serverKey string) string {
	if scope == "workspace" {
		return plugins.SecretScopeStandalone("ws:" + shortHash8(wsKey) + ":" + serverKey)
	}
	return plugins.SecretScopeStandalone(serverKey)
}

func countFindings(findings []plugins.ValidationFinding) (errors, warnings int) {
	for _, f := range findings {
		switch f.Severity {
		case plugins.SeverityError:
			errors++
		case plugins.SeverityWarning:
			warnings++
		}
	}
	return
}

// toWirePluginRecord builds the lean RcPlugin mirror object (ZERO README,
// logos, secrets, or schemas).
func (rp *resolvedPlugin) toWirePluginRecord(hostID string) map[string]any {
	pl := rp.Plugin
	mcpCount := 0
	if pl.MCPConfig != nil {
		mcpCount = len(pl.MCPConfig.MCPServers)
	}
	hookCount := 0
	if pl.Hooks != nil {
		hookCount = pl.Hooks.HandlerCount
	}
	keywords := pl.Manifest.Keywords
	if keywords == nil {
		keywords = []string{}
	}
	prompts := pl.Manifest.SuggestedPrompts
	if prompts == nil {
		prompts = []string{}
	}
	out := map[string]any{
		"id":               rp.ID,
		"hostId":           hostID,
		"dir":              pl.Dir,
		"name":             pl.EffectiveName(),
		"displayName":      pl.EffectiveDisplayName(),
		"description":      pl.Manifest.Description,
		"version":          pl.Manifest.Version,
		"keywords":         keywords,
		"scope":            pl.Scope,
		"isBuiltin":        pl.IsBuiltin,
		"enabled":          rp.Enabled,
		"manifestDisabled": rp.ManifestDisabled,
		"status":           rp.Status,
		"hasLogo":          pl.HasLogo,
		"hasReadme":        pl.HasReadme,
		"suggestedPrompts": prompts,
		"counts": map[string]int{
			"mcps":   mcpCount,
			"skills": len(pl.SkillFiles),
			"rules":  len(pl.RuleFiles),
			"hooks":  hookCount,
		},
		"errorCount":         rp.ErrorCount,
		"warningCount":       rp.WarningCount,
		"unsetVariableCount": rp.UnsetVariableCount,
	}
	if pl.Manifest.Author != nil && pl.Manifest.Author.Name != "" {
		out["author"] = pl.Manifest.Author.Name
	}
	if pl.Manifest.Homepage != "" {
		out["homepage"] = pl.Manifest.Homepage
	}
	if pl.Manifest.Repository != nil && pl.Manifest.Repository.URL != "" {
		out["repository"] = pl.Manifest.Repository.URL
	}
	if pl.Manifest.License != "" {
		out["license"] = pl.Manifest.License
	}
	if rp.ProjectID != "" {
		out["projectId"] = rp.ProjectID
	}
	if rp.WorkspacePath != "" {
		out["workspacePath"] = rp.WorkspacePath
	}
	if rp.UserEnabled != nil {
		out["userEnabled"] = *rp.UserEnabled
	}
	if pl.LogoHash != "" {
		out["logoHash"] = pl.LogoHash
	}
	if rp.State.Source != "" {
		out["source"] = rp.State.Source
	}
	if rp.State.SourceRef != "" {
		out["sourceRef"] = rp.State.SourceRef
	}
	if rp.State.InstalledAt > 0 {
		out["installedAt"] = rp.State.InstalledAt
	}
	if rp.State.UpdatedAt > 0 {
		out["updatedAt"] = rp.State.UpdatedAt
	}
	return out
}

func (p *pluginsActor) pullPayload(hostID string) []map[string]any {
	snap := p.Snapshot()
	out := make([]map[string]any, 0, len(snap.Plugins))
	for _, rp := range snap.Plugins {
		out = append(out, rp.toWirePluginRecord(hostID))
	}
	return out
}

// ---- Signature & clone helpers ----

func computePluginListSignature(list []*resolvedPlugin) string {
	var b strings.Builder
	for _, rp := range list {
		b.WriteString(rp.ID)
		b.WriteByte(':')
		b.WriteString(rp.Status)
		b.WriteByte(':')
		if rp.Enabled {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteByte(':')
		b.WriteString(rp.Plugin.Digest)
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(rp.UnsetVariableCount))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(rp.ErrorCount))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(rp.WarningCount))
		b.WriteByte(';')
	}
	return b.String()
}

func computeDesiredServersSignature(list []mcpDesiredServer) string {
	h := sha256.New()
	for _, s := range list {
		_, _ = fmt.Fprintf(h, "ID:%s|N:%s|CN:%s|SC:%s|EN:%v|DR:%s|LC:%v|CMD:%s|URL:%s|CWD:%s|TO:%d|DIS:%v|DE:%v|LB:%v|LAN:%v|",
			s.ID, s.Name, s.CacheName, s.Scope, s.Enabled, s.DisabledReason, s.LazyConnect,
			s.Config.Command, s.Config.EffectiveURL(), s.Config.Cwd, s.Config.TimeoutSeconds,
			s.Config.Disabled, s.Config.DefaultEager, s.Config.AllowLoopback, s.Config.AllowPrivateLAN)
		for _, a := range s.Config.Args {
			_, _ = fmt.Fprintf(h, "A:%s|", a)
		}
		envKeys := make([]string, 0, len(s.Config.Env))
		for k := range s.Config.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			_, _ = fmt.Fprintf(h, "E:%s=%s|", k, s.Config.Env[k])
		}
		hdrKeys := make([]string, 0, len(s.Config.Headers))
		for k := range s.Config.Headers {
			hdrKeys = append(hdrKeys, k)
		}
		sort.Strings(hdrKeys)
		for _, k := range hdrKeys {
			_, _ = fmt.Fprintf(h, "H:%s=%s|", k, s.Config.Headers[k])
		}
		for _, et := range s.Config.EnabledTools {
			_, _ = fmt.Fprintf(h, "ET:%s|", et)
		}
		for _, dt := range s.Config.DisabledTools {
			_, _ = fmt.Fprintf(h, "DT:%s|", dt)
		}
		toolKeys := make([]string, 0, len(s.Config.Tools))
		for k := range s.Config.Tools {
			toolKeys = append(toolKeys, k)
		}
		sort.Strings(toolKeys)
		for _, k := range toolKeys {
			tc := s.Config.Tools[k]
			eagerStr := "nil"
			if tc.Eager != nil {
				eagerStr = strconv.FormatBool(*tc.Eager)
			}
			_, _ = fmt.Fprintf(h, "T:%s=%s,%s|", k, eagerStr, tc.Background)
		}
		for _, v := range s.Config.Variables {
			_, _ = fmt.Fprintf(h, "V:%s|%s|%s|%s|%v|", v.Name, v.Title, v.Description, v.Link, v.IsSecret())
		}
		for _, u := range s.UnsetVars {
			_, _ = fmt.Fprintf(h, "U:%s|", u)
		}
		if s.Config.OAuth != nil {
			_, _ = fmt.Fprintf(h, "OA:%s|%s|%s|", s.Config.OAuth.ClientID, s.Config.OAuth.ClientSecret, strings.Join(s.Config.OAuth.Scopes, ","))
		}
		_, _ = h.Write([]byte(";"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeSkillMapSignature(enabled, disabled map[string]skills.Skill, errs []string) string {
	h := sha256.New()
	writeMap := func(tag string, m map[string]skills.Skill) {
		names := make([]string, 0, len(m))
		for k := range m {
			names = append(names, k)
		}
		sort.Strings(names)
		_, _ = fmt.Fprintf(h, "[%s]", tag)
		for _, n := range names {
			sk := m[n]
			_, _ = fmt.Fprintf(h, "N:%s|D:%s|DN:%s|M:%s|U:%s|A:%s|BASE:%v|IC:%s|ORD:%d|SN:%v|DSC:%v|DMI:%v|SC:%s|PN:%s|PD:%s|REQ:%s|B:%s;",
				n, sk.Description, sk.DisplayName, sk.Mode, sk.Usable, sk.ApprovalMode,
				sk.Base, sk.Icon, sk.Order, sk.SilentNotify,
				sk.DisableSlashCommand, sk.DisableModelInvocation,
				sk.Scope, sk.PluginName, sk.PluginDir, strings.Join(sk.Requires, ","), sk.Body)
		}
	}
	writeMap("E", enabled)
	writeMap("D", disabled)
	_, _ = h.Write([]byte("|"))
	for _, e := range errs {
		_, _ = fmt.Fprintf(h, "%s;", e)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			out[k] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func clonePluginStateMap(src map[string]PluginState) map[string]PluginState {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]PluginState, len(src))
	for k, v := range src {
		if v.Enabled != nil {
			b := *v.Enabled
			v.Enabled = &b
		}
		out[k] = v
	}
	return out
}

func cloneWorkspacePluginStateMap(src map[string]map[string]PluginState) map[string]map[string]PluginState {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]map[string]PluginState, len(src))
	for k, v := range src {
		out[k] = clonePluginStateMap(v)
	}
	return out
}

func cloneTrustedWorkspacesMap(src map[string]WorkspaceTrustEntry) map[string]WorkspaceTrustEntry {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]WorkspaceTrustEntry, len(src))
	for k, v := range src {
		if len(v.ApprovedDigests) > 0 {
			cp := make(map[string]string, len(v.ApprovedDigests))
			for dk, dv := range v.ApprovedDigests {
				cp[dk] = dv
			}
			v.ApprovedDigests = cp
		}
		out[k] = v
	}
	return out
}

func cloneMCPOverridesMap(src map[string]MCPServerPolicyOverride) map[string]MCPServerPolicyOverride {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]MCPServerPolicyOverride, len(src))
	for k, v := range src {
		if v.Disabled != nil {
			b := *v.Disabled
			v.Disabled = &b
		}
		if v.EnabledTools != nil {
			cp := append([]string(nil), (*v.EnabledTools)...)
			v.EnabledTools = &cp
		}
		if v.DisabledTools != nil {
			cp := append([]string(nil), (*v.DisabledTools)...)
			v.DisabledTools = &cp
		}
		if v.Tools != nil {
			cp := make(map[string]plugins.MCPToolConfig, len(v.Tools))
			for tk, tv := range v.Tools {
				if tv.Eager != nil {
					b := *tv.Eager
					tv.Eager = &b
				}
				cp[tk] = tv
			}
			v.Tools = cp
		}
		out[k] = v
	}
	return out
}
