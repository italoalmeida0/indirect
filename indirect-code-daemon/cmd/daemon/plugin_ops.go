package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/plugins"
)

const (
	pluginInstallMaxConcurrent = 2
	pluginInstallGitTimeout    = 120 * time.Second
	pluginInstallLocalTimeout  = 60 * time.Second
	pluginRulePreviewMaxBytes  = 24 * 1024
)

func (s *wsServer) lookupResolvedPlugin(scope, wsPath, dir string) *resolvedPlugin {
	if s == nil || s.plugins == nil {
		return nil
	}
	sc := normalizePluginScope(scope)
	wsKey := ""
	if sc == plugins.ScopeWorkspace && strings.TrimSpace(wsPath) != "" {
		if canon, err := canonicalTrustPath(wsPath); err == nil {
			wsKey = workspaceKey(canon)
		}
	}
	snap := s.plugins.Snapshot()
	if rp := snap.ByKey[pluginLookupKey(sc, wsKey, dir)]; rp != nil {
		return rp
	}
	if sc == plugins.ScopeWorkspace && strings.TrimSpace(wsPath) != "" {
		s.plugins.RefreshWorkspace(wsPath)
		snap = s.plugins.Snapshot()
		if rp := snap.ByKey[pluginLookupKey(sc, wsKey, dir)]; rp != nil {
			return rp
		}
	}
	// Fallback match by scope+dir if workspacePath was omitted.
	for _, rp := range snap.Plugins {
		if rp.Plugin.Scope == sc && rp.Plugin.Dir == dir && (wsKey == "" || rp.WorkspaceKey == wsKey) {
			return rp
		}
	}
	return nil
}

func (s *wsServer) sendPluginsCall(payload any, timeout time.Duration) (any, error) {
	if s == nil || s.plugins == nil {
		return nil, fmt.Errorf("plugins subsystem unavailable")
	}
	if timeout <= 0 {
		timeout = replyTimeout
	}
	reply := make(chan any, 1)
	switch m := payload.(type) {
	case pluginsRefreshMsg:
		m.Reply = reply
		payload = m
	case pluginsSetEnabledMsg:
		m.Reply = reply
		payload = m
	case pluginsSetTrustMsg:
		m.Reply = reply
		payload = m
	case pluginsRecordInstallMsg:
		m.Reply = reply
		payload = m
	case pluginsDeleteStateMsg:
		m.Reply = reply
		payload = m
	case pluginsSetServerOverrideMsg:
		m.Reply = reply
		payload = m
	case pluginsRefreshWorkspaceDigestMsg:
		m.Reply = reply
		payload = m
	default:
		return nil, fmt.Errorf("unsupported plugins call")
	}

	select {
	case s.plugins.inbox <- Envelope{Payload: payload}:
	case <-s.plugins.done:
		return nil, fmt.Errorf("plugins actor stopped")
	case <-time.After(timeout):
		return nil, fmt.Errorf("plugins actor busy")
	}
	select {
	case res := <-reply:
		if err, ok := res.(error); ok && err != nil {
			return nil, err
		}
		return res, nil
	case <-s.plugins.done:
		return nil, fmt.Errorf("plugins actor stopped")
	case <-time.After(timeout):
		return nil, fmt.Errorf("plugins operation timed out")
	}
}

// onPluginInstall executes plugin installation off-lane under a bounded
// semaphore so git clones / archive extractions never block hostLane.
func (s *wsServer) onPluginInstall(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	emitErr := func(msg string, findings []plugins.ValidationFinding) {
		if findings == nil {
			findings = []plugins.ValidationFinding{}
		}
		s.emit(map[string]any{
			"type":      "plugin_install_result",
			"requestId": reqID,
			"hostId":    hostID,
			"ok":        false,
			"findings":  findings,
			"error":     redactSecretText(msg),
		})
	}

	if s.plugins == nil {
		emitErr("plugins subsystem unavailable", nil)
		return
	}

	sourceType := strings.TrimSpace(strings.ToLower(stringField(raw, "sourceType")))
	source := strings.TrimSpace(stringField(raw, "source"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	if scope == plugins.ScopeBuiltin {
		emitErr("cannot install plugins into builtin scope", nil)
		return
	}
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	mode := strings.TrimSpace(strings.ToLower(stringField(raw, "mode")))
	ref := strings.TrimSpace(stringField(raw, "ref"))
	subpath := strings.TrimSpace(stringField(raw, "subpath"))
	dir := strings.TrimSpace(stringField(raw, "dir"))
	dryRun := boolField(raw, "dryRun")
	overwrite := boolField(raw, "overwrite")

	if source == "" {
		emitErr("source is required", nil)
		return
	}

	var pluginsDir string
	var canonWS string
	wasTrusted := false
	if scope == plugins.ScopeWorkspace {
		if wsPath == "" {
			emitErr("workspacePath is required for workspace plugin installation", nil)
			return
		}
		var err error
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			emitErr(fmt.Sprintf("invalid workspacePath: %v", err), nil)
			return
		}
		if broad, reason := isBroadTrustRoot(canonWS, s.rootDir(), s.dataDir); broad {
			emitErr("cannot install workspace plugin into broad/protected directory: "+reason, nil)
			return
		}
		if st, err := os.Stat(canonWS); err != nil || !st.IsDir() {
			emitErr("workspace directory does not exist", nil)
			return
		}
		wasTrusted = s.plugins.EvaluateTrust(canonWS).State == "trusted"
		pluginsDir, err = ensureConfinedWorkspaceSubpath(canonWS, true, ".indirect", "plugins")
		if err != nil {
			emitErr("invalid workspace plugins path: "+err.Error(), nil)
			return
		}
	} else {
		pluginsDir = filepath.Join(s.rootDir(), "plugins")
	}

	// Acquire bounded install semaphore off-lane.
	if s.installSem != nil {
		select {
		case s.installSem <- struct{}{}:
			defer func() { <-s.installSem }()
		default:
			emitErr("another plugin installation is already in progress; try again shortly", nil)
			return
		}
	}

	opts := plugins.InstallOptions{
		PluginsDir: pluginsDir,
		Dir:        dir,
		Mode:       mode,
		Ref:        ref,
		Subpath:    subpath,
		Scope:      scope,
		DryRun:     dryRun,
		Overwrite:  overwrite,
		Strict:     false,
	}
	// On overwrite, stop any running MCP servers for the resolved targetDir
	// right before atomic commit so Windows NTFS handles are released cleanly
	// across local, git, and archive upgrades (even when dir == "").
	if overwrite && !dryRun && s.mcpSup != nil {
		wsKey := ""
		if canonWS != "" {
			wsKey = workspaceKey(canonWS)
		}
		opts.BeforeCommit = func(targetDir string) {
			if targetDir != "" {
				s.mcpSup.StopPluginServers(scope, wsKey, targetDir)
			}
		}
	}

	var (
		res *plugins.InstallResult
		err error
	)
	switch sourceType {
	case "local":
		ctx, cancel := context.WithTimeout(context.Background(), pluginInstallLocalTimeout)
		defer cancel()
		res, err = plugins.InstallLocal(ctx, resolvePath(source), opts)
	case "git":
		ctx, cancel := context.WithTimeout(context.Background(), pluginInstallGitTimeout)
		defer cancel()
		res, err = plugins.InstallGit(ctx, source, opts)
	case "archive":
		ctx, cancel := context.WithTimeout(context.Background(), pluginInstallLocalTimeout)
		defer cancel()
		res, err = plugins.InstallArchive(ctx, resolvePath(source), opts)
	default:
		emitErr(fmt.Sprintf("unsupported sourceType %q (expected local, git, or archive)", sourceType), nil)
		return
	}

	var findings []plugins.ValidationFinding
	if res != nil && res.Findings != nil {
		findings = res.Findings
	}
	if findings == nil {
		findings = []plugins.ValidationFinding{}
	}
	if err != nil {
		emitErr(err.Error(), findings)
		return
	}

	if dryRun {
		payload := map[string]any{
			"type":      "plugin_install_result",
			"requestId": reqID,
			"hostId":    hostID,
			"ok":        true,
			"dir":       res.Dir,
			"findings":  findings,
		}
		if res.Plugin != nil {
			payload["plugin"] = previewPluginPayload(res.Plugin, hostID, scope, canonWS)
		}
		s.emit(payload)
		return
	}

	// Ensure persistent writable plugin_data directory exists.
	dataDirName := res.Dir
	if scope == plugins.ScopeWorkspace && canonWS != "" {
		dataDirName = "ws_" + shortHash8(workspaceKey(canonWS)) + "_" + res.Dir
	}
	_ = os.MkdirAll(filepath.Join(s.rootDir(), "plugin_data", dataDirName), 0o700)

	// If installing into an already-trusted workspace via user action, update
	// ONLY the newly installed plugin's pinned digest so concurrent tampering
	// with unrelated .indirect/ files still forces re-approval.
	if scope == plugins.ScopeWorkspace && wasTrusted {
		_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
			WorkspacePath: canonWS,
			OnlyKey:       ".indirect/plugins/" + res.Dir,
		}, replyTimeout)
	}

	now := time.Now().UnixMilli()
	digest := ""
	if res.Plugin != nil {
		digest = res.Plugin.Digest
	}
	state := PluginState{
		Source:         sourceType,
		SourceRef:      source,
		Mode:           mode,
		InstalledAt:    now,
		UpdatedAt:      now,
		ApprovedDigest: digest,
	}
	if _, err := s.sendPluginsCall(pluginsRecordInstallMsg{
		Dir:           res.Dir,
		Scope:         scope,
		WorkspacePath: canonWS,
		State:         state,
	}, replyTimeout); err != nil {
		emitErr("plugin installed on disk, but failed to persist state: "+err.Error(), findings)
		return
	}

	payload := map[string]any{
		"type":      "plugin_install_result",
		"requestId": reqID,
		"hostId":    hostID,
		"ok":        true,
		"dir":       res.Dir,
		"findings":  findings,
	}
	if rp := s.lookupResolvedPlugin(scope, canonWS, res.Dir); rp != nil {
		payload["plugin"] = rp.toWirePluginRecord(hostID)
	}
	s.emit(payload)
}

func previewPluginPayload(pl *plugins.Plugin, hostID, scope, wsPath string) map[string]any {
	errCount, warnCount := countFindings(pl.Findings)
	rp := &resolvedPlugin{
		ID:               makePluginID(scope, workspaceKey(wsPath), pl.Dir),
		Plugin:           pl,
		WorkspacePath:    wsPath,
		Enabled:          errCount == 0 && !pl.Manifest.Disabled,
		ManifestDisabled: pl.Manifest.Disabled,
		Status:           "enabled",
		ErrorCount:       errCount,
		WarningCount:     warnCount,
	}
	if errCount > 0 {
		rp.Status = "error"
	}
	return rp.toWirePluginRecord(hostID)
}

func (s *wsServer) onPluginSetEnabled(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	enabled := boolField(raw, "enabled")

	_, err := s.sendPluginsCall(pluginsSetEnabledMsg{
		Dir:           dir,
		Scope:         scope,
		WorkspacePath: wsPath,
		Enabled:       enabled,
	}, replyTimeout)
	res := map[string]any{
		"type":      "plugin_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "set_enabled",
		"dir":       dir,
		"ok":        err == nil,
	}
	if err != nil {
		res["error"] = redactSecretText(err.Error())
	}
	s.emit(res)
}

func (s *wsServer) onPluginUninstall(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	purgeData := boolField(raw, "purgeData")

	fail := func(msg string) {
		s.emit(map[string]any{
			"type":      "plugin_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "uninstall",
			"dir":       dir,
			"ok":        false,
			"error":     redactSecretText(msg),
		})
	}

	if !plugins.IsValidInstallDir(dir) {
		fail(fmt.Sprintf("invalid plugin directory %q", dir))
		return
	}
	if scope == plugins.ScopeBuiltin {
		fail("built-in plugins cannot be uninstalled")
		return
	}
	if scope == plugins.ScopeWorkspace {
		fail("workspace plugins live in the repository (.indirect/plugins/) and cannot be uninstalled from the daemon")
		return
	}

	rp := s.lookupResolvedPlugin(scope, wsPath, dir)
	if rp == nil {
		fail(fmt.Sprintf("plugin %q not found", dir))
		return
	}
	if rp.Plugin.IsBuiltin {
		fail("built-in plugins cannot be uninstalled")
		return
	}

	// Stop all MCP server children belonging to this plugin FIRST so Windows
	// NTFS file handles are released before removing the directory.
	if s.mcpSup != nil {
		s.mcpSup.StopPluginServers(scope, rp.WorkspaceKey, dir)
	}

	targetDir := filepath.Join(s.rootDir(), "plugins", dir)
	if st, err := os.Lstat(targetDir); err == nil {
		if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if err := os.Remove(targetDir); err != nil {
				fail("failed to remove plugin link: " + err.Error())
				return
			}
		} else if err := plugins.RemoveDirWithRetry(targetDir); err != nil {
			fail("failed to remove plugin directory: " + err.Error())
			return
		}
	}

	if purgeData {
		dataDir := filepath.Join(s.rootDir(), "plugin_data", dir)
		_ = plugins.RemoveDirWithRetry(dataDir)
	}

	if s.mcpSup != nil {
		_ = s.mcpSup.DeletePluginCredentials(rp.SecretScope, scope, rp.WorkspaceKey, dir)
	}

	if _, err := s.sendPluginsCall(pluginsDeleteStateMsg{
		Dir:           dir,
		PluginName:    rp.Plugin.EffectiveName(),
		Scope:         scope,
		WorkspacePath: wsPath,
	}, replyTimeout); err != nil {
		fail("plugin removed from disk, but failed to update state: " + err.Error())
		return
	}

	s.emit(map[string]any{
		"type":      "plugin_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "uninstall",
		"dir":       dir,
		"ok":        true,
	})
}

func (s *wsServer) onPluginSetVariables(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	enableAfter := boolField(raw, "enableAfter")

	fail := func(msg string) {
		s.emit(map[string]any{
			"type":      "plugin_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "set_variables",
			"dir":       dir,
			"ok":        false,
			"error":     redactSecretText(msg),
		})
	}

	rp := s.lookupResolvedPlugin(scope, wsPath, dir)
	if rp == nil {
		fail(fmt.Sprintf("plugin %q not found", dir))
		return
	}
	if s.mcpSup == nil {
		fail("MCP secret store unavailable")
		return
	}

	rawVars, _ := raw["variables"].(map[string]any)
	setVals := map[string]string{}
	var unsetKeys []string
	for k, v := range rawVars {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		if v == nil {
			unsetKeys = append(unsetKeys, name)
			continue
		}
		sv, ok := v.(string)
		if !ok || sv == "" {
			unsetKeys = append(unsetKeys, name)
			continue
		}
		setVals[name] = sv
	}

	if err := s.mcpSup.SetSecrets(rp.SecretScope, setVals, unsetKeys); err != nil {
		fail("failed to save plugin variables: " + err.Error())
		return
	}

	// Rescan so UnsetVariableCount reflects the updated SecretStore.
	_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: rp.WorkspacePath, Notify: true}, replyTimeout)

	updated := s.lookupResolvedPlugin(scope, rp.WorkspacePath, dir)
	enabledAfter := updated != nil && updated.Enabled
	warningMsg := ""
	if enableAfter {
		switch {
		case updated == nil:
			warningMsg = "Variables saved, but the plugin could not be reloaded"
		case updated.ErrorCount > 0:
			warningMsg = "Variables saved, but the plugin has validation errors and could not be enabled"
		case scope == plugins.ScopeWorkspace && !updated.Trust.Trusted:
			warningMsg = "Variables saved, but the workspace must be trusted before enabling this plugin"
		case updated.UnsetVariableCount > 0:
			warningMsg = fmt.Sprintf("Variables saved, but %d required variable(s) are still unset", updated.UnsetVariableCount)
		default:
			if _, err := s.sendPluginsCall(pluginsSetEnabledMsg{
				Dir:           dir,
				Scope:         scope,
				WorkspacePath: rp.WorkspacePath,
				Enabled:       true,
			}, replyTimeout); err != nil {
				fail(err.Error())
				return
			}
			if post := s.lookupResolvedPlugin(scope, rp.WorkspacePath, dir); post != nil {
				enabledAfter = post.Enabled
			} else {
				enabledAfter = true
			}
		}
	}

	// Restart running MCP servers for this plugin so new variable values apply.
	s.mcpSup.RefreshPluginServers(scope, rp.WorkspaceKey, dir)

	res := map[string]any{
		"type":      "plugin_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "set_variables",
		"dir":       dir,
		"ok":        true,
		"enabled":   enabledAfter,
	}
	if warningMsg != "" {
		res["warning"] = warningMsg
	}
	s.emit(res)
}

func (s *wsServer) onPluginValidate(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))

	rp := s.lookupResolvedPlugin(scope, wsPath, dir)
	if rp == nil {
		s.emit(map[string]any{
			"type":      "plugin_validation_result",
			"requestId": reqID,
			"hostId":    hostID,
			"dir":       dir,
			"ok":        false,
			"findings":  []plugins.ValidationFinding{},
			"error":     fmt.Sprintf("plugin %q not found", dir),
		})
		return
	}

	_, findings := plugins.ValidateDir(rp.Plugin.RootDir, true)
	if findings == nil {
		findings = []plugins.ValidationFinding{}
	}
	_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: rp.WorkspacePath, Notify: true}, replyTimeout)

	s.emit(map[string]any{
		"type":      "plugin_validation_result",
		"requestId": reqID,
		"hostId":    hostID,
		"dir":       dir,
		"ok":        !plugins.HasErrorFindings(findings),
		"findings":  findings,
	})
}

func (s *wsServer) onPluginRefresh(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))

	_, err := s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: wsPath, Notify: true}, replyTimeout)
	res := map[string]any{
		"type":      "plugin_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "refresh",
		"ok":        err == nil,
	}
	if err != nil {
		res["error"] = redactSecretText(err.Error())
	}
	s.emit(res)
}

func (s *wsServer) onGetPluginDetail(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))

	rp := s.lookupResolvedPlugin(scope, wsPath, dir)
	if rp == nil {
		s.emit(map[string]any{
			"type":      "plugin_detail",
			"requestId": reqID,
			"hostId":    hostID,
			"dir":       dir,
			"scope":     scope,
			"error":     fmt.Sprintf("plugin %q not found", dir),
		})
		return
	}

	pl := rp.Plugin
	snap := s.plugins.Snapshot()
	var liveMCP *MCPSnapshot
	if s.mcpSup != nil {
		liveMCP = s.mcpSup.Snapshot()
	}

	readme, _ := plugins.LoadReadme(pl.RootDir)

	// Build variable specs (configured boolean only — NEVER raw values).
	configured := rp.ConfiguredVars
	if configured == nil {
		configured = map[string]bool{}
	}
	var allVars []map[string]any
	seenVars := map[string]bool{}
	mcpSummaries := []map[string]any{}

	for _, ds := range snap.DesiredServers {
		if ds.Scope != "plugin" || ds.PluginDir != pl.Dir || ds.PluginScope != pl.Scope || ds.WorkspaceKey != rp.WorkspaceKey {
			continue
		}
		srvVars := make([]map[string]any, 0, len(ds.Config.Variables))
		for _, v := range ds.Config.Variables {
			vSpec := map[string]any{
				"name":       v.Name,
				"configured": configured[v.Name],
				"serverName": ds.ServerKey,
			}
			if v.Title != "" {
				vSpec["title"] = v.Title
			}
			if v.Description != "" {
				vSpec["description"] = v.Description
			}
			if v.Link != "" {
				vSpec["link"] = v.Link
			}
			srvVars = append(srvVars, vSpec)
			if !seenVars[v.Name] {
				seenVars[v.Name] = true
				allVars = append(allVars, vSpec)
			}
		}

		status := ds.DisabledReason
		if status == "" {
			status = "disabled"
			if ds.Enabled {
				if ds.LazyConnect {
					status = "idle"
				} else {
					status = "initializing"
				}
			}
		}
		authStatus := "none"
		toolCount, eagerCount, lazyCount := 0, 0, 0
		lastError := ""
		if liveMCP != nil {
			if live, ok := liveMCP.ByID[ds.ID]; ok {
				status = live.Status
				authStatus = live.AuthStatus
				toolCount = live.ToolCount
				eagerCount = live.EagerToolCount
				lazyCount = live.LazyToolCount
				lastError = live.LastError
			}
		}
		transport := ds.Config.Transport()
		if transport == "" {
			transport = "stdio"
		}
		summary := map[string]any{
			"serverId":       ds.ID,
			"serverKey":      ds.ServerKey,
			"transport":      transport,
			"status":         status,
			"authStatus":     authStatus,
			"enabled":        ds.Enabled,
			"toolCount":      toolCount,
			"eagerToolCount": eagerCount,
			"lazyToolCount":  lazyCount,
			"variables":      srvVars,
		}
		if lastError != "" {
			summary["lastError"] = redactSecretText(lastError)
		}
		mcpSummaries = append(mcpSummaries, summary)
	}
	if allVars == nil {
		allVars = []map[string]any{}
	}

	// Skills detail (parsed safely in QuickJS even if plugin is currently disabled,
	// so the user can review skills before enabling; strictly confined to pl.RootDir).
	skillDetails := []map[string]any{}
	if len(pl.SkillFiles) > 0 {
		loaded, _ := loadConfinedPluginSkills(pl, pl.Scope, builtinSkillSources())
		names := make([]string, 0, len(loaded))
		for k := range loaded {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			sk := loaded[name]
			relFile := sk.Path
			if r, err := filepath.Rel(pl.RootDir, sk.Path); err == nil {
				relFile = filepath.ToSlash(r)
			}
			usable := string(sk.Usable)
			if usable == "" {
				usable = "deny"
			}
			skillDisabled := skillRegistry().isSkillDisabled(sk.Name)
			parentEnabled := rp.Enabled
			canDisable := usable != "never" && pl.Scope != plugins.ScopeWorkspace
			effEnabled := parentEnabled && !skillDisabled
			if !canDisable {
				effEnabled = parentEnabled
			}
			item := map[string]any{
				"name":                   sk.Name,
				"description":            sk.Description,
				"usable":                 usable,
				"mode":                   sk.Mode,
				"approvalMode":           sk.ApprovalMode,
				"base":                   sk.Base,
				"enabled":                effEnabled,
				"parentEnabled":          parentEnabled,
				"skillDisabled":          skillDisabled,
				"canDisable":             canDisable,
				"body":                   sk.Body,
				"file":                   relFile,
				"disableSlashCommand":    sk.DisableSlashCommand,
				"disableModelInvocation": sk.DisableModelInvocation,
			}
			if sk.Icon != "" {
				item["icon"] = sk.Icon
			}
			if sk.DisplayName != "" {
				item["displayName"] = sk.DisplayName
			}
			if sk.Order != 0 {
				item["order"] = sk.Order
			}
			skillDetails = append(skillDetails, item)
		}
	}

	// Rules detail.
	ruleDetails := []map[string]any{}
	for _, rulePath := range pl.RuleFiles {
		resolvedRule, rErr := resolveConfinedPluginFilePath(pl.RootDir, rulePath)
		if rErr != nil {
			continue
		}
		relFile := filepath.Base(resolvedRule)
		if r, err := filepath.Rel(pl.RootDir, resolvedRule); err == nil {
			relFile = filepath.ToSlash(r)
		}
		var content string
		var size int64
		if st, err := os.Stat(resolvedRule); err == nil {
			size = st.Size()
		}
		if preview, _, err := readBoundedPreview(resolvedRule, pluginRulePreviewMaxBytes); err == nil {
			content = preview
		}
		ruleDetails = append(ruleDetails, map[string]any{
			"file":    relFile,
			"trigger": "always_on",
			"bytes":   size,
			"content": content,
		})
	}

	// Hooks detail (Phase 1 inspection; strictly confined inside pl.RootDir).
	hookDetails := loadPluginHookDetails(pl)

	keywords := pl.Manifest.Keywords
	if keywords == nil {
		keywords = []string{}
	}
	prompts := pl.Manifest.SuggestedPrompts
	if prompts == nil {
		prompts = []string{}
	}
	findings := pl.Findings
	if findings == nil {
		findings = []plugins.ValidationFinding{}
	}

	detail := map[string]any{
		"dir":              pl.Dir,
		"name":             pl.EffectiveName(),
		"displayName":      pl.EffectiveDisplayName(),
		"description":      pl.Manifest.Description,
		"version":          pl.Manifest.Version,
		"keywords":         keywords,
		"scope":            pl.Scope,
		"installPath":      pl.RootDir,
		"dataPath":         rp.DataPath,
		"isBuiltin":        pl.IsBuiltin,
		"enabled":          rp.Enabled,
		"status":           rp.Status,
		"suggestedPrompts": prompts,
		"findings":         findings,
		"variables":        allVars,
		"mcpServers":       mcpSummaries,
		"skills":           skillDetails,
		"rules":            ruleDetails,
		"hooks":            hookDetails,
	}
	if pl.Manifest.Author != nil {
		if pl.Manifest.Author.Name != "" {
			detail["author"] = pl.Manifest.Author.Name
		}
		if pl.Manifest.Author.URL != "" {
			detail["authorUrl"] = pl.Manifest.Author.URL
		}
	}
	if pl.Manifest.Homepage != "" {
		detail["homepage"] = pl.Manifest.Homepage
	}
	if pl.Manifest.Repository != nil && pl.Manifest.Repository.URL != "" {
		detail["repository"] = pl.Manifest.Repository.URL
	}
	if pl.Manifest.License != "" {
		detail["license"] = pl.Manifest.License
	}
	if rp.WorkspacePath != "" {
		detail["workspacePath"] = rp.WorkspacePath
	}
	if readme != "" {
		detail["readme"] = readme
	}

	s.emit(map[string]any{
		"type":      "plugin_detail",
		"requestId": reqID,
		"hostId":    hostID,
		"dir":       pl.Dir,
		"scope":     pl.Scope,
		"detail":    detail,
	})
}

func loadPluginHookDetails(pl *plugins.Plugin) []map[string]any {
	out := []map[string]any{}
	if pl == nil || pl.Hooks == nil {
		return out
	}
	hooksPath, err := resolveConfinedPluginPath(pl.RootDir, false, "hooks.json")
	if err != nil {
		return out
	}
	raw, err := readBoundedFile(hooksPath, plugins.MaxHooksBytes)
	if err != nil {
		return out
	}
	stripped, err := plugins.StripJSONC(raw)
	if err != nil {
		return out
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &top); err != nil {
		return out
	}
	const phaseNote = "Validated and hash-pinned (runtime execution arrives in Phase 2)"
	groupNames := make([]string, 0, len(top))
	for k := range top {
		if k != "$schema" {
			groupNames = append(groupNames, k)
		}
	}
	sort.Strings(groupNames)
	for _, gname := range groupNames {
		var group map[string]json.RawMessage
		if json.Unmarshal(top[gname], &group) != nil {
			continue
		}
		evNames := make([]string, 0, len(group))
		for k := range group {
			if k != "enabled" {
				evNames = append(evNames, k)
			}
		}
		sort.Strings(evNames)
		for _, ev := range evNames {
			switch ev {
			case "SessionStart", "PreInvocation", "PostInvocation", "Stop":
				var list []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				}
				if json.Unmarshal(group[ev], &list) == nil {
					for _, h := range list {
						if h.Command == "" {
							continue
						}
						item := map[string]any{
							"event":     ev,
							"command":   h.Command,
							"phaseNote": phaseNote,
						}
						if h.Timeout > 0 {
							item["timeout"] = h.Timeout
						}
						out = append(out, item)
					}
				}
			case "PreToolUse", "PostToolUse":
				var matchers []struct {
					Matcher string `json:"matcher"`
					Hooks   []struct {
						Type    string `json:"type"`
						Command string `json:"command"`
						Timeout int    `json:"timeout"`
					} `json:"hooks"`
				}
				if json.Unmarshal(group[ev], &matchers) == nil {
					for _, m := range matchers {
						for _, h := range m.Hooks {
							if h.Command == "" {
								continue
							}
							item := map[string]any{
								"event":     ev,
								"command":   h.Command,
								"phaseNote": phaseNote,
							}
							if m.Matcher != "" {
								item["matcher"] = m.Matcher
							}
							if h.Timeout > 0 {
								item["timeout"] = h.Timeout
							}
							out = append(out, item)
						}
					}
				}
			}
		}
	}
	return out
}

func (s *wsServer) onGetPluginLogo(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	dir := strings.TrimSpace(stringField(raw, "dir"))
	scope := normalizePluginScope(stringField(raw, "scope"))
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))

	fail := func(msg string) {
		s.emit(map[string]any{
			"type":      "plugin_logo_data",
			"requestId": reqID,
			"hostId":    hostID,
			"dir":       dir,
			"scope":     scope,
			"error":     msg,
		})
	}

	rp := s.lookupResolvedPlugin(scope, wsPath, dir)
	if rp == nil {
		fail(fmt.Sprintf("plugin %q not found", dir))
		return
	}
	if !rp.Plugin.HasLogo || rp.Plugin.LogoPath == "" {
		fail("plugin has no logo")
		return
	}
	mime, data, err := plugins.LoadLogo(rp.Plugin.RootDir, rp.Plugin.LogoPath)
	if err != nil {
		fail(err.Error())
		return
	}
	sum := sha256.Sum256(data)
	s.emit(map[string]any{
		"type":      "plugin_logo_data",
		"requestId": reqID,
		"hostId":    hostID,
		"dir":       rp.Plugin.Dir,
		"scope":     rp.Plugin.Scope,
		"mediaType": mime,
		"data":      base64.StdEncoding.EncodeToString(data),
		"sha256":    hex.EncodeToString(sum[:]),
	})
}

func (s *wsServer) onSetWorkspaceTrust(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	projectID := strings.TrimSpace(stringField(raw, "projectId"))
	path := strings.TrimSpace(stringField(raw, "path"))
	trusted := boolField(raw, "trusted")

	res, err := s.sendPluginsCall(pluginsSetTrustMsg{
		ProjectID: projectID,
		Path:      path,
		Trusted:   trusted,
	}, replyTimeout)
	if err != nil {
		s.emit(map[string]any{
			"type":       "workspace_trust_updated",
			"requestId":  reqID,
			"hostId":     hostID,
			"ok":         false,
			"projectId":  projectID,
			"path":       path,
			"trusted":    false,
			"trustState": "untrusted",
			"error":      redactSecretText(err.Error()),
		})
		return
	}

	st, _ := res.(WorkspaceTrustStatus)
	if trusted && st.Trusted && st.CanonicalPath != "" && s.mcpSup != nil {
		// Immediately wake enabled workspace MCP servers when the user trusts
		// the folder so they transition live to connected in the UI.
		s.mcpSup.EnsureWorkspaceConnected(st.CanonicalPath, 0)
	}
	payload := map[string]any{
		"type":       "workspace_trust_updated",
		"requestId":  reqID,
		"hostId":     hostID,
		"ok":         true,
		"path":       st.CanonicalPath,
		"trusted":    st.Trusted,
		"trustState": st.State,
	}
	if projectID != "" {
		payload["projectId"] = projectID
	}
	s.emit(payload)
}
