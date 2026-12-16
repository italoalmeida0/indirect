package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
)

const mcpOAuthFlowTTL = 10 * time.Minute

var standaloneVarRefRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// deriveOAuthURLs derives the OAuth callback RedirectURI and optional public
// HTTPS CIMD ClientMetadataURL strictly from the daemon's paired GatewayURL.
// Client-supplied redirectUri values are never accepted.
func deriveOAuthURLs(gatewayURL string) (redirectURI string, clientMetadataURL string, err error) {
	base, err := gatewayHTTPBaseURL(gatewayURL)
	if err != nil {
		return "", "", fmt.Errorf("gateway URL unavailable for OAuth callback: %w", err)
	}
	redirectURI = base + "/api/indirect-code/mcp/oauth/callback"
	if isPublicHTTPSGateway(base) {
		clientMetadataURL = base + "/api/indirect-code/mcp/oauth/client-metadata.json"
	}
	return redirectURI, clientMetadataURL, nil
}

func isPublicHTTPSGateway(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return false
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if host == "" || !strings.Contains(host, ".") || isLoopbackHost(host) {
		return false
	}
	if strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return false
		}
	}
	return true
}

func (s *wsServer) lookupMCPServerSnapshot(serverID string) (*mcpServerSnapshot, bool) {
	if s == nil || s.mcpSup == nil || strings.TrimSpace(serverID) == "" {
		return nil, false
	}
	snap := s.mcpSup.Snapshot()
	if srv, ok := snap.ByID[serverID]; ok && srv != nil {
		return srv, true
	}
	for _, srv := range snap.Servers {
		if srv.Spec.Name == serverID {
			return srv, true
		}
	}
	return nil, false
}

// ---- OAuth WS handlers ----

func (s *wsServer) onMCPOAuthStart(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))
	fail := func(msg string) {
		s.emit(map[string]any{
			"type":      "mcp_oauth_authorize",
			"requestId": reqID,
			"hostId":    hostID,
			"serverId":  serverID,
			"error":     redactSecretText(msg),
		})
	}
	if s.mcpSup == nil || s.mcpSup.oauthMgr == nil {
		fail("MCP OAuth manager unavailable")
		return
	}
	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		fail(fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID
	if srv.Spec.WorkspacePath != "" {
		if s.plugins == nil || !s.plugins.EvaluateTrust(srv.Spec.WorkspacePath).Trusted {
			fail("workspace must be trusted before authenticating workspace MCP servers")
			return
		}
	}
	if srv.Spec.Config.Transport() != "streamable-http" {
		fail("OAuth is only supported for Streamable HTTP MCP servers")
		return
	}

	cfg := s.cfg.load()
	if cfg == nil || strings.TrimSpace(cfg.GatewayURL) == "" {
		fail("gateway URL is not configured")
		return
	}
	redirectURI, cimdURL, err := deriveOAuthURLs(cfg.GatewayURL)
	if err != nil {
		fail(err.Error())
		return
	}

	secrets := s.mcpSup.secrets.GetScope(srv.Spec.SecretScope)
	expanded, _ := plugins.ExpandServerConfig(srv.Spec.Config, srv.Spec.PluginRoot, srv.Spec.PluginData, secrets, srv.Spec.PluginScoped)

	req := mcp.OAuthStartRequest{
		ServerID:          srv.Spec.ID,
		ServerURL:         expanded.EffectiveURL(),
		RedirectURI:       redirectURI,
		ClientMetadataURL: cimdURL,
		WWWAuthenticate:   srv.WWWAuthenticate,
	}
	if expanded.OAuth != nil {
		req.ManualClientID = expanded.OAuth.ClientID
		req.ManualClientSecret = expanded.OAuth.ClientSecret
		req.ExtraScopes = expanded.OAuth.Scopes
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	authURL, state, err := s.mcpSup.oauthMgr.StartAuth(ctx, req)
	if err != nil {
		fail(err.Error())
		return
	}

	s.emit(map[string]any{
		"type":         "mcp_oauth_authorize",
		"requestId":    reqID,
		"hostId":       hostID,
		"serverId":     srv.Spec.ID,
		"authorizeUrl": authURL,
		"state":        state,
		"expiresAt":    time.Now().Add(mcpOAuthFlowTTL).UnixMilli(),
	})
}

func (s *wsServer) onMCPOAuthComplete(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))
	state := strings.TrimSpace(stringField(raw, "state"))
	code := strings.TrimSpace(stringField(raw, "code"))
	cbErr := strings.TrimSpace(stringField(raw, "error"))
	cbDesc := strings.TrimSpace(stringField(raw, "errorDescription"))

	emitRes := func(ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "oauth_complete",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	if s.mcpSup == nil || s.mcpSup.oauthMgr == nil {
		emitRes(false, "MCP OAuth manager unavailable")
		return
	}
	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		emitRes(false, fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID
	if srv.Spec.WorkspacePath != "" {
		if s.plugins == nil || !s.plugins.EvaluateTrust(srv.Spec.WorkspacePath).Trusted {
			emitRes(false, "workspace must be trusted before authenticating workspace MCP servers")
			return
		}
	}
	if cbErr != "" {
		msg := cbErr
		if cbDesc != "" {
			msg += ": " + cbDesc
		}
		emitRes(false, "OAuth authorization failed: "+msg)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.mcpSup.oauthMgr.CompleteAuth(ctx, serverID, state, code); err != nil {
		emitRes(false, err.Error())
		return
	}
	s.mcpSup.refreshRedactor()
	// Reconnect immediately with the freshly stored OAuth token.
	_ = s.mcpSup.RefreshServer(serverID)
	emitRes(true, "")
}

func (s *wsServer) onMCPOAuthSignOut(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))

	emitRes := func(ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "oauth_signout",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	if s.mcpSup == nil || s.mcpSup.oauthMgr == nil {
		emitRes(false, "MCP OAuth manager unavailable")
		return
	}
	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		emitRes(false, fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID
	if srv.Spec.WorkspacePath != "" {
		if s.plugins == nil || !s.plugins.EvaluateTrust(srv.Spec.WorkspacePath).Trusted {
			emitRes(false, "workspace must be trusted before authenticating workspace MCP servers")
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.mcpSup.oauthMgr.SignOut(ctx, serverID); err != nil {
		emitRes(false, err.Error())
		return
	}
	s.mcpSup.refreshRedactor()
	s.mcpSup.reportAuthFailed(serverID, "")
	emitRes(true, "")
}

// ---- Standalone MCP CRUD, policy, refresh & detail WS handlers ----

func (s *wsServer) onMCPUpsertServer(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	scope := strings.TrimSpace(strings.ToLower(stringField(raw, "scope")))
	if scope == "" {
		scope = "global"
	}
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	serverName := strings.TrimSpace(stringField(raw, "serverName"))

	emitRes := func(serverID string, ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "upsert",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	if serverName == "" {
		emitRes("", false, "serverName is required")
		return
	}
	rawCfg, ok := raw["config"].(map[string]any)
	if !ok || rawCfg == nil {
		emitRes("", false, "config object is required")
		return
	}
	if err := mcp.ValidateTransportConfig(
		stringField(rawCfg, "type"),
		stringField(rawCfg, "sseUrl"),
		stringField(rawCfg, "httpUrl"),
	); err != nil {
		emitRes("", false, err.Error())
		return
	}

	// Validate the single server config through the strict native parser.
	wrapperBytes, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{serverName: rawCfg},
	})
	if err != nil {
		emitRes("", false, "invalid server config: "+err.Error())
		return
	}
	parsed, findings := plugins.ParseMCPConfig(wrapperBytes, "mcp_config.json", false)
	if plugins.HasErrorFindings(findings) || parsed == nil {
		var msgs []string
		for _, f := range findings {
			if f.Severity == plugins.SeverityError {
				msgs = append(msgs, f.Message)
			}
		}
		if len(msgs) == 0 {
			msgs = append(msgs, "invalid MCP server config")
		}
		emitRes("", false, strings.Join(msgs, "; "))
		return
	}
	srvCfg := parsed.MCPServers[serverName]

	var (
		configFilePath string
		canonWS        string
		wsKey          string
		wasTrusted     bool
	)
	switch scope {
	case "global":
		configFilePath = filepath.Join(s.rootDir(), "mcp_config.json")
	case "workspace":
		if wsPath == "" {
			emitRes("", false, "workspacePath is required for workspace MCP server")
			return
		}
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			emitRes("", false, fmt.Sprintf("invalid workspacePath: %v", err))
			return
		}
		if broad, reason := isBroadTrustRoot(canonWS, s.rootDir(), s.dataDir); broad {
			emitRes("", false, "cannot configure workspace MCP server in broad/protected directory: "+reason)
			return
		}
		if st, serr := os.Stat(canonWS); serr != nil || !st.IsDir() {
			emitRes("", false, "workspace directory does not exist")
			return
		}
		wsKey = workspaceKey(canonWS)
		if s.plugins != nil {
			wasTrusted = s.plugins.EvaluateTrust(canonWS).State == "trusted"
		}
		configFilePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
		if err != nil {
			emitRes("", false, "invalid workspace mcp_config.json path: "+err.Error())
			return
		}
	default:
		emitRes("", false, fmt.Sprintf("unsupported MCP server scope %q", scope))
		return
	}

	serverID := makeStandaloneMCPServerID(scope, wsKey, serverName)
	secScope := standaloneSecretScope(scope, wsKey, serverName)

	// Persist secrets (if any) in SecretStore FIRST so the server has them on
	// first reconcile. Track which secret keys are referenced so standalone UI
	// submissions (which emit ${VAR} without config.variables) declare them in
	// srvCfg.Variables for ExpandServerConfig.
	rawSecretKeys := map[string]bool{}
	if rawSecrets, ok := raw["secrets"].(map[string]any); ok && len(rawSecrets) > 0 {
		setVals := map[string]string{}
		var unsetKeys []string
		for k, v := range rawSecrets {
			name := strings.TrimSpace(k)
			if name == "" {
				continue
			}
			rawSecretKeys[name] = true
			if v == nil {
				unsetKeys = append(unsetKeys, name)
				continue
			}
			sv, isStr := v.(string)
			if !isStr || sv == "" {
				unsetKeys = append(unsetKeys, name)
				continue
			}
			setVals[name] = sv
		}
		if s.mcpSup != nil {
			if err := s.mcpSup.SetSecrets(secScope, setVals, unsetKeys); err != nil {
				emitRes(serverID, false, "failed to save server secrets: "+err.Error())
				return
			}
		}
	}

	var configuredAfter map[string]bool
	if s.mcpSup != nil {
		configuredAfter = s.mcpSup.ConfiguredKeys(secScope)
	}
	ensureStandaloneSecretVariables(&srvCfg, configuredAfter, rawSecretKeys)

	if err := mutateStandaloneMCPConfigFile(configFilePath, func(doc *plugins.MCPConfig) error {
		if doc.MCPServers == nil {
			doc.MCPServers = map[string]plugins.MCPServerConfig{}
		}
		doc.MCPServers[serverName] = srvCfg
		return nil
	}); err != nil {
		emitRes(serverID, false, "failed to write mcp_config.json: "+err.Error())
		return
	}

	// Clear any stale config override for this standalone server since the
	// authoritative mcp_config.json was just updated directly.
	_, _ = s.sendPluginsCall(pluginsSetServerOverrideMsg{
		ServerID: serverID,
		Update: func(_ MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
			return MCPServerPolicyOverride{}, false
		},
	}, replyTimeout)

	if scope == "workspace" && wasTrusted {
		_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
			WorkspacePath: canonWS,
			OnlyKey:       ".indirect/mcp_config.json",
		}, replyTimeout)
	}
	_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: canonWS, Notify: true}, replyTimeout)
	emitRes(serverID, true, "")
}

func (s *wsServer) onMCPRemoveServer(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	scope := strings.TrimSpace(strings.ToLower(stringField(raw, "scope")))
	if scope == "" {
		scope = "global"
	}
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	serverName := strings.TrimSpace(stringField(raw, "serverName"))

	emitRes := func(serverID string, ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "remove",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	if serverName == "" {
		emitRes("", false, "serverName is required")
		return
	}
	var (
		configFilePath string
		canonWS        string
		wsKey          string
		wasTrusted     bool
		err            error
	)
	switch scope {
	case "global":
		configFilePath = filepath.Join(s.rootDir(), "mcp_config.json")
	case "workspace":
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			emitRes("", false, "valid workspacePath is required")
			return
		}
		wsKey = workspaceKey(canonWS)
		if s.plugins != nil {
			wasTrusted = s.plugins.EvaluateTrust(canonWS).State == "trusted"
		}
		configFilePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
		if err != nil {
			emitRes("", false, "invalid workspace mcp_config.json path: "+err.Error())
			return
		}
	default:
		emitRes("", false, "only standalone global or workspace MCP servers can be removed")
		return
	}

	serverID := makeStandaloneMCPServerID(scope, wsKey, serverName)

	if err := mutateStandaloneMCPConfigFile(configFilePath, func(doc *plugins.MCPConfig) error {
		if doc.MCPServers != nil {
			delete(doc.MCPServers, serverName)
		}
		return nil
	}); err != nil {
		emitRes(serverID, false, "failed to update mcp_config.json: "+err.Error())
		return
	}

	if s.mcpSup != nil {
		s.mcpSup.DeleteServerCredentials(serverID, standaloneSecretScope(scope, wsKey, serverName))
	}
	_, _ = s.sendPluginsCall(pluginsSetServerOverrideMsg{
		ServerID: serverID,
		Update: func(_ MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
			return MCPServerPolicyOverride{}, false
		},
	}, replyTimeout)

	if scope == "workspace" && wasTrusted {
		_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
			WorkspacePath: canonWS,
			OnlyKey:       ".indirect/mcp_config.json",
		}, replyTimeout)
	}
	_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: canonWS, Notify: true}, replyTimeout)
	emitRes(serverID, true, "")
}

func (s *wsServer) onMCPSetEnabled(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))
	enabled := boolField(raw, "enabled")

	emitRes := func(ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "set_enabled",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		emitRes(false, fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID

	if srv.Spec.Scope == "global" || srv.Spec.Scope == "workspace" {
		var filePath string
		wasTrusted := false
		if srv.Spec.Scope == "global" {
			filePath = filepath.Join(s.rootDir(), "mcp_config.json")
		} else {
			canonWS, err := canonicalTrustPath(srv.Spec.WorkspacePath)
			if err != nil || canonWS == "" {
				emitRes(false, "invalid workspacePath")
				return
			}
			if s.plugins != nil {
				wasTrusted = s.plugins.EvaluateTrust(canonWS).State == "trusted"
			}
			filePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
			if err != nil {
				emitRes(false, "invalid workspace mcp_config.json path: "+err.Error())
				return
			}
		}
		if err := mutateStandaloneMCPConfigFile(filePath, func(doc *plugins.MCPConfig) error {
			cur, exists := doc.MCPServers[srv.Spec.ServerKey]
			if !exists {
				return fmt.Errorf("server %q not found in mcp_config.json", srv.Spec.ServerKey)
			}
			cur.Disabled = !enabled
			doc.MCPServers[srv.Spec.ServerKey] = cur
			return nil
		}); err != nil {
			emitRes(false, err.Error())
			return
		}
		if srv.Spec.Scope == "workspace" && wasTrusted {
			_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
				WorkspacePath: srv.Spec.WorkspacePath,
				OnlyKey:       ".indirect/mcp_config.json",
			}, replyTimeout)
		}
		_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: srv.Spec.WorkspacePath, Notify: true}, replyTimeout)
		emitRes(true, "")
		return
	}

	// Plugin-bundled MCP server: persist disabled override in DaemonConfig.
	disabled := !enabled
	if _, err := s.sendPluginsCall(pluginsSetServerOverrideMsg{
		ServerID: serverID,
		Update: func(cur MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
			cur.Disabled = &disabled
			return cur, true
		},
	}, replyTimeout); err != nil {
		emitRes(false, err.Error())
		return
	}
	emitRes(true, "")
}

func (s *wsServer) onMCPUpdateToolPolicy(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))

	emitRes := func(ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "update_tool_policy",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		emitRes(false, fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID

	hasEnabledTools := false
	var enabledTools []string
	if rawList, exists := raw["enabledTools"]; exists {
		hasEnabledTools = true
		enabledTools = parseStringSlice(rawList)
	}
	hasDisabledTools := false
	var disabledTools []string
	if rawList, exists := raw["disabledTools"]; exists {
		hasDisabledTools = true
		disabledTools = parseStringSlice(rawList)
	}
	hasToolsMap := false
	var toolsMap map[string]plugins.MCPToolConfig
	if rawTools, exists := raw["tools"]; exists && rawTools != nil {
		hasToolsMap = true
		toolsMap = map[string]plugins.MCPToolConfig{}
		if b, err := json.Marshal(rawTools); err == nil {
			_ = json.Unmarshal(b, &toolsMap)
		}
		for k, tc := range toolsMap {
			bg := strings.ToLower(strings.TrimSpace(tc.Background))
			if bg != "" && bg != "off" && bg != "always" {
				emitRes(false, fmt.Sprintf("tool %q: invalid background mode %q", k, tc.Background))
				return
			}
			tc.Background = bg
			toolsMap[k] = tc
		}
	}

	if srv.Spec.Scope == "global" || srv.Spec.Scope == "workspace" {
		var filePath string
		wasTrusted := false
		if srv.Spec.Scope == "global" {
			filePath = filepath.Join(s.rootDir(), "mcp_config.json")
		} else {
			canonWS, err := canonicalTrustPath(srv.Spec.WorkspacePath)
			if err != nil || canonWS == "" {
				emitRes(false, "invalid workspacePath")
				return
			}
			if s.plugins != nil {
				wasTrusted = s.plugins.EvaluateTrust(canonWS).State == "trusted"
			}
			filePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
			if err != nil {
				emitRes(false, "invalid workspace mcp_config.json path: "+err.Error())
				return
			}
		}
		if err := mutateStandaloneMCPConfigFile(filePath, func(doc *plugins.MCPConfig) error {
			cur, exists := doc.MCPServers[srv.Spec.ServerKey]
			if !exists {
				return fmt.Errorf("server %q not found in mcp_config.json", srv.Spec.ServerKey)
			}
			if hasEnabledTools {
				cur.EnabledTools = enabledTools
			}
			if hasDisabledTools {
				cur.DisabledTools = disabledTools
			}
			if hasToolsMap {
				cur.Tools = toolsMap
			}
			doc.MCPServers[srv.Spec.ServerKey] = cur
			return nil
		}); err != nil {
			emitRes(false, err.Error())
			return
		}
		if srv.Spec.Scope == "workspace" && wasTrusted {
			_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
				WorkspacePath: srv.Spec.WorkspacePath,
				OnlyKey:       ".indirect/mcp_config.json",
			}, replyTimeout)
		}
		_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: srv.Spec.WorkspacePath, Notify: true}, replyTimeout)
		emitRes(true, "")
		return
	}

	// Plugin-bundled MCP server: persist tool policy override in DaemonConfig.
	if _, err := s.sendPluginsCall(pluginsSetServerOverrideMsg{
		ServerID: serverID,
		Update: func(cur MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
			if hasEnabledTools {
				cur.EnabledTools = enabledTools
			}
			if hasDisabledTools {
				cur.DisabledTools = disabledTools
			}
			if hasToolsMap {
				cur.Tools = toolsMap
			}
			return cur, true
		},
	}, replyTimeout); err != nil {
		emitRes(false, err.Error())
		return
	}
	emitRes(true, "")
}

func (s *wsServer) onMCPRefreshServer(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))
	if serverID != "" {
		if srv, ok := s.lookupMCPServerSnapshot(serverID); ok {
			serverID = srv.Spec.ID
		}
	}

	var err error
	if s.mcpSup != nil {
		err = s.mcpSup.RefreshServer(serverID)
	} else {
		err = fmt.Errorf("MCP supervisor unavailable")
	}
	ev := map[string]any{
		"type":      "mcp_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "refresh",
		"ok":        err == nil,
	}
	if serverID != "" {
		ev["serverId"] = serverID
	}
	if err != nil {
		ev["error"] = redactSecretText(err.Error())
	}
	s.emit(ev)
}

func (s *wsServer) onGetMCPServerDetail(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))

	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		s.emit(map[string]any{
			"type":      "mcp_server_detail",
			"requestId": reqID,
			"hostId":    hostID,
			"serverId":  serverID,
			"error":     fmt.Sprintf("MCP server %q not found", serverID),
		})
		return
	}

	cfg := srv.Spec.Config
	configured := map[string]bool{}
	if s.mcpSup != nil {
		configured = s.mcpSup.ConfiguredKeys(srv.Spec.SecretScope)
	}

	secretVarNames := map[string]bool{}
	varSpecs := make([]map[string]any, 0, len(cfg.Variables))
	for _, v := range cfg.Variables {
		if v.IsSecret() {
			secretVarNames[v.Name] = true
		}
		row := map[string]any{
			"name":       v.Name,
			"configured": configured[v.Name],
			"serverName": srv.Spec.ServerKey,
		}
		if v.Title != "" {
			row["title"] = v.Title
		}
		if v.Description != "" {
			row["description"] = v.Description
		}
		if v.Link != "" {
			row["link"] = v.Link
		}
		varSpecs = append(varSpecs, row)
	}

	toolsList := make([]map[string]any, 0, len(srv.Tools))
	for _, rt := range srv.Tools {
		item := map[string]any{
			"name":        rt.Tool.Name,
			"description": rt.Tool.Description,
			"enabled":     rt.Enabled,
			"eager":       rt.Eager,
			"background":  rt.Background,
			"hasUI":       rt.Tool.HasUI,
			"appOnly":     rt.Tool.AppOnly,
		}
		if len(rt.Tool.InputSchema) > 0 {
			var parsedSchema map[string]any
			if json.Unmarshal(rt.Tool.InputSchema, &parsedSchema) == nil {
				item["inputSchema"] = parsedSchema
			}
		}
		toolsList = append(toolsList, item)
	}

	resList := make([]map[string]any, 0, len(srv.Resources))
	for _, r := range srv.Resources {
		item := map[string]any{"uri": r.URI}
		if r.Name != "" {
			item["name"] = r.Name
		}
		if r.Description != "" {
			item["description"] = r.Description
		}
		if r.MimeType != "" {
			item["mimeType"] = r.MimeType
		}
		resList = append(resList, item)
	}

	stderrTail := srv.StderrTail
	if stderrTail == nil {
		stderrTail = []string{}
	}

	transport := cfg.Transport()
	if transport == "" {
		transport = "stdio"
	}

	detail := map[string]any{
		"id":         srv.Spec.ID,
		"name":       srv.Spec.Name,
		"transport":  transport,
		"scope":      srv.Spec.Scope,
		"enabled":    srv.Spec.Enabled,
		"status":     srv.Status,
		"authStatus": srv.AuthStatus,
		"tools":      toolsList,
		"resources":  resList,
		"variables":  varSpecs,
		"stderrTail": stderrTail,
	}
	if srv.Spec.PluginDir != "" {
		detail["pluginDir"] = srv.Spec.PluginDir
	}
	if srv.Spec.PluginName != "" {
		detail["pluginName"] = srv.Spec.PluginName
	}
	if srv.Spec.WorkspacePath != "" {
		detail["workspacePath"] = srv.Spec.WorkspacePath
	}
	if srv.OAuthExpiresAt > 0 {
		detail["oauthExpiresAt"] = srv.OAuthExpiresAt
	}
	if cfg.Command != "" {
		detail["command"] = cfg.Command
	}
	if len(cfg.Args) > 0 {
		redactedArgs := make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			redactedArgs[i] = redactSecretText(a)
		}
		detail["args"] = redactedArgs
	}
	if cfg.Cwd != "" {
		detail["cwd"] = cfg.Cwd
	}
	if len(cfg.Env) > 0 {
		detail["env"] = sanitizeConfigKV(cfg.Env, secretVarNames, configured)
	}
	if u := cfg.EffectiveURL(); u != "" {
		detail["url"] = redactSecretText(u)
	}
	if len(cfg.Headers) > 0 {
		detail["headers"] = sanitizeConfigKV(cfg.Headers, secretVarNames, configured)
	}
	if cfg.OAuth != nil {
		if cfg.OAuth.ClientID != "" && !valueReferencesSecret(cfg.OAuth.ClientID, secretVarNames) {
			detail["oauthClientId"] = cfg.OAuth.ClientID
		}
		if cfg.OAuth.ClientSecret != "" {
			detail["hasOauthClientSecret"] = valueConfigured(cfg.OAuth.ClientSecret, configured)
		}
	}
	if cfg.TimeoutSeconds != 0 {
		detail["timeoutSeconds"] = cfg.TimeoutSeconds
	}
	if srv.Instructions != "" {
		detail["instructions"] = redactSecretText(srv.Instructions)
	}
	if srv.LastError != "" {
		detail["lastError"] = redactSecretText(srv.LastError)
	}
	if srv.LastConnectedAt > 0 {
		detail["lastConnectedAt"] = srv.LastConnectedAt
	}
	if srv.ConnectLatencyMs > 0 {
		detail["connectLatencyMs"] = srv.ConnectLatencyMs
	}

	s.emit(map[string]any{
		"type":      "mcp_server_detail",
		"requestId": reqID,
		"hostId":    hostID,
		"serverId":  srv.Spec.ID,
		"detail":    detail,
	})
}

func sanitizeConfigKV(m map[string]string, secretVars, configured map[string]bool) []map[string]any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		val := m[k]
		isSec := looksLikeSecretKey(k) || valueReferencesSecret(val, secretVars)
		row := map[string]any{
			"key":        k,
			"isSecret":   isSec,
			"configured": valueConfigured(val, configured),
		}
		if !isSec {
			row["value"] = redactSecretText(val)
		}
		out = append(out, row)
	}
	return out
}

func looksLikeSecretKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	for _, tok := range []string{"secret", "token", "password", "passwd", "apikey", "api_key", "api-key", "authorization", "cookie", "credential", "private_key", "private-key"} {
		if strings.Contains(lk, tok) {
			return true
		}
	}
	return false
}

func valueReferencesSecret(val string, secretVars map[string]bool) bool {
	if !strings.Contains(val, "${") {
		return false
	}
	for name := range secretVars {
		if strings.Contains(val, "${"+name+"}") {
			return true
		}
	}
	return false
}

func valueConfigured(val string, configured map[string]bool) bool {
	if strings.TrimSpace(val) == "" {
		return false
	}
	if !strings.Contains(val, "${") {
		return true
	}
	// If value references ${VAR}, check every referenced variable is configured.
	rem := val
	for {
		idx := strings.Index(rem, "${")
		if idx < 0 {
			return true
		}
		end := strings.Index(rem[idx+2:], "}")
		if end < 0 {
			return true
		}
		varName := rem[idx+2 : idx+2+end]
		if varName != "PLUGIN_ROOT" && varName != "PLUGIN_DATA" && !configured[varName] {
			return false
		}
		rem = rem[idx+2+end+1:]
	}
}

// ensureStandaloneSecretVariables auto-declares any ${VAR} referenced in srvCfg
// that corresponds to a configured or submitted secret so plugins.ExpandServerConfig
// expands standalone UI secrets (e.g. env/headers/oauth.clientSecret) without
// requiring callers to duplicate every secret into config.variables.
func ensureStandaloneSecretVariables(srv *plugins.MCPServerConfig, configured, submitted map[string]bool) {
	if srv == nil {
		return
	}
	declared := make(map[string]bool, len(srv.Variables))
	for _, v := range srv.Variables {
		declared[v.Name] = true
	}
	referenced := map[string]bool{}
	scan := func(s string) {
		if !strings.Contains(s, "${") {
			return
		}
		for _, m := range standaloneVarRefRe.FindAllStringSubmatch(s, -1) {
			name := m[1]
			if name == "PLUGIN_ROOT" || name == "PLUGIN_DATA" {
				continue
			}
			referenced[name] = true
		}
	}
	scan(srv.Command)
	for _, a := range srv.Args {
		scan(a)
	}
	scan(srv.Cwd)
	for _, v := range srv.Env {
		scan(v)
	}
	scan(srv.ServerURL)
	scan(srv.URL)
	for _, v := range srv.Headers {
		scan(v)
	}
	if srv.OAuth != nil {
		scan(srv.OAuth.ClientID)
		scan(srv.OAuth.ClientSecret)
	}

	var toAdd []string
	for name := range referenced {
		if declared[name] {
			continue
		}
		if configured[name] || submitted[name] {
			toAdd = append(toAdd, name)
		}
	}
	sort.Strings(toAdd)
	for _, name := range toAdd {
		isSecret := true
		srv.Variables = append(srv.Variables, plugins.MCPVariable{
			Name:   name,
			Secret: &isSecret,
		})
	}
}

func mutateStandaloneMCPConfigFile(path string, fn func(doc *plugins.MCPConfig) error) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to mutate symlink %s", filepath.Base(path))
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", filepath.Base(path))
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	doc := &plugins.MCPConfig{MCPServers: map[string]plugins.MCPServerConfig{}}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if parsed, _ := plugins.ParseMCPConfig(raw, filepath.Base(path), false); parsed != nil && parsed.MCPServers != nil {
			doc.MCPServers = parsed.MCPServers
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fn(doc); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicFile(path, data)
}

func parseStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
			out = append(out, strings.TrimSpace(sv))
		}
	}
	return out
}
