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

const (
	mcpOAuthFlowTTL         = 10 * time.Minute
	mcpSecretSavedSentinel  = "__INDIRECT_SECRET_SAVED__"
)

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
	// Align with gateway resolvePublicCimdOrigin: CIMD is only served at root path.
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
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

func (s *wsServer) emitMCPOpBusy(cmdType string, raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))
	const msg = "too many concurrent MCP network operations in progress; try again shortly"
	if cmdType == "mcp_oauth_start" {
		s.emit(map[string]any{
			"type":      "mcp_oauth_authorize",
			"requestId": reqID,
			"hostId":    hostID,
			"serverId":  serverID,
			"error":     msg,
		})
		return
	}
	action := "refresh"
	switch cmdType {
	case "mcp_oauth_complete":
		action = "oauth_complete"
	case "mcp_oauth_signout":
		action = "oauth_signout"
	}
	s.emit(map[string]any{
		"type":      "mcp_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    action,
		"serverId":  serverID,
		"ok":        false,
		"error":     msg,
	})
}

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
		AllowPrivateLAN:   expanded.AllowPrivateLAN,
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
	// Reconnect immediately with the freshly stored OAuth token and report any failure.
	if err := s.mcpSup.RefreshServer(serverID); err != nil {
		emitRes(false, "OAuth tokens saved, but MCP server reconnect failed: "+err.Error())
		return
	}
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

	// Read existing standalone server config (failing loudly if existing file
	// has syntax errors) so untouched fields and literal secrets are preserved.
	var existingCfg plugins.MCPServerConfig
	hasExisting := false
	if existingDoc, rErr := readExistingStandaloneMCPConfig(configFilePath); rErr != nil {
		emitRes(serverID, false, rErr.Error())
		return
	} else if existingDoc != nil {
		existingCfg, hasExisting = existingDoc.MCPServers[serverName]
	}

	// Build a shallow copy of rawCfg resolving preserved literal secret sentinels
	// and handling explicit `"oauth": null` before running strict ParseMCPConfig.
	parseCfg := make(map[string]any, len(rawCfg))
	for k, v := range rawCfg {
		parseCfg[k] = v
	}
	clearOAuth := false
	if rawOA, hasOA := parseCfg["oauth"]; hasOA && rawOA == nil {
		clearOAuth = true
		delete(parseCfg, "oauth")
	}
	if hasExisting {
		if rawEnv, ok := parseCfg["env"].(map[string]any); ok {
			cpEnv := make(map[string]any, len(rawEnv))
			for k, v := range rawEnv {
				if sv, isStr := v.(string); isStr && sv == mcpSecretSavedSentinel {
					if prev, exists := existingCfg.Env[k]; exists {
						cpEnv[k] = prev
						continue
					}
				}
				cpEnv[k] = v
			}
			parseCfg["env"] = cpEnv
		}
		if rawHdrs, ok := parseCfg["headers"].(map[string]any); ok {
			cpHdrs := make(map[string]any, len(rawHdrs))
			for k, v := range rawHdrs {
				if sv, isStr := v.(string); isStr && sv == mcpSecretSavedSentinel {
					if prev, exists := existingCfg.Headers[k]; exists {
						cpHdrs[k] = prev
						continue
					}
				}
				cpHdrs[k] = v
			}
			parseCfg["headers"] = cpHdrs
		}
		if rawOA, ok := parseCfg["oauth"].(map[string]any); ok && existingCfg.OAuth != nil {
			cpOA := make(map[string]any, len(rawOA))
			for k, v := range rawOA {
				cpOA[k] = v
			}
			if sv, isStr := cpOA["clientSecret"].(string); isStr && sv == mcpSecretSavedSentinel {
				cpOA["clientSecret"] = existingCfg.OAuth.ClientSecret
			}
			parseCfg["oauth"] = cpOA
		}
	}

	// Validate the single server config through the strict native parser.
	wrapperBytes, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{serverName: parseCfg},
	})
	if err != nil {
		emitRes(serverID, false, "invalid server config: "+err.Error())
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
		emitRes(serverID, false, strings.Join(msgs, "; "))
		return
	}
	srvCfg := parsed.MCPServers[serverName]

	// Preserve untouched fields from existingCfg on edit unless explicitly provided.
	if hasExisting {
		if _, ok := rawCfg["disabled"]; !ok {
			srvCfg.Disabled = existingCfg.Disabled
		}
		if _, ok := rawCfg["defaultEager"]; !ok {
			srvCfg.DefaultEager = existingCfg.DefaultEager
		}
		if _, ok := rawCfg["tools"]; !ok {
			srvCfg.Tools = existingCfg.Tools
		}
		if _, ok := rawCfg["enabledTools"]; !ok {
			srvCfg.EnabledTools = existingCfg.EnabledTools
		}
		if _, ok := rawCfg["disabledTools"]; !ok {
			srvCfg.DisabledTools = existingCfg.DisabledTools
		}
		if _, ok := rawCfg["allowLoopback"]; !ok {
			srvCfg.AllowLoopback = existingCfg.AllowLoopback
		}
		if _, ok := rawCfg["allowPrivateLAN"]; !ok {
			srvCfg.AllowPrivateLAN = existingCfg.AllowPrivateLAN
		}
		if clearOAuth {
			srvCfg.OAuth = nil
		} else if rawOA, hasOA := rawCfg["oauth"]; hasOA {
			if oaMap, ok := rawOA.(map[string]any); ok && existingCfg.OAuth != nil && srvCfg.OAuth != nil {
				if _, hasScopes := oaMap["scopes"]; !hasScopes {
					srvCfg.OAuth.Scopes = existingCfg.OAuth.Scopes
				}
			}
		} else if srvCfg.Transport() == "streamable-http" && existingCfg.OAuth != nil {
			oaCopy := *existingCfg.OAuth
			if existingCfg.OAuth.Scopes != nil {
				oaCopy.Scopes = append([]string(nil), existingCfg.OAuth.Scopes...)
			}
			srvCfg.OAuth = &oaCopy
		}
	}

	// Persist secrets (if any) in SecretStore FIRST so the server has them on
	// first reconcile. Support both `secrets: { KEY: null|"" }` and `unsetSecrets: ["KEY"]`.
	rawSecretKeys := map[string]bool{}
	setVals := map[string]string{}
	unsetSet := map[string]bool{}
	var unsetKeys []string
	addUnset := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || unsetSet[name] {
			return
		}
		unsetSet[name] = true
		unsetKeys = append(unsetKeys, name)
	}
	if rawSecrets, ok := raw["secrets"].(map[string]any); ok && len(rawSecrets) > 0 {
		for k, v := range rawSecrets {
			name := strings.TrimSpace(k)
			if name == "" {
				continue
			}
			if v == nil {
				addUnset(name)
				continue
			}
			sv, isStr := v.(string)
			if !isStr || sv == "" {
				addUnset(name)
				continue
			}
			rawSecretKeys[name] = true
			setVals[name] = sv
		}
	}
	if rawUnset, exists := raw["unsetSecrets"]; exists {
		for _, name := range parseStringSlice(rawUnset) {
			if _, setting := setVals[name]; !setting {
				addUnset(name)
			}
		}
	}
	if s.mcpSup != nil && (len(setVals) > 0 || len(unsetKeys) > 0) {
		if err := s.mcpSup.SetSecrets(secScope, setVals, unsetKeys); err != nil {
			emitRes(serverID, false, "failed to save server secrets: "+err.Error())
			return
		}
	}

	// Preserve existing declared variable metadata (title/description/link/secret)
	// unless explicitly supplied in rawCfg, keeping only variables that are still
	// referenced in srvCfg so deleting an unconfigured ${VAR} row clears setup_needed.
	if _, hasVars := rawCfg["variables"]; !hasVars && hasExisting && len(existingCfg.Variables) > 0 {
		refs := collectServerVarRefs(&srvCfg)
		for _, v := range existingCfg.Variables {
			if !refs[v.Name] {
				continue
			}
			srvCfg.Variables = append(srvCfg.Variables, v)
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

	// Preserve untouched MCPServerOverrides fields; only clear fields that were
	// explicitly supplied in this upsert payload.
	_, hasDisabled := rawCfg["disabled"]
	_, hasEnabledTools := rawCfg["enabledTools"]
	_, hasDisabledTools := rawCfg["disabledTools"]
	_, hasTools := rawCfg["tools"]
	if hasDisabled || hasEnabledTools || hasDisabledTools || hasTools {
		_, _ = s.sendPluginsCall(pluginsSetServerOverrideMsg{
			ServerID: serverID,
			Update: func(cur MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
				if hasDisabled {
					cur.Disabled = nil
				}
				if hasEnabledTools {
					cur.EnabledTools = nil
				}
				if hasDisabledTools {
					cur.DisabledTools = nil
				}
				if hasTools {
					cur.Tools = nil
				}
				keep := cur.Disabled != nil || cur.EnabledTools != nil || cur.DisabledTools != nil || len(cur.Tools) > 0
				return cur, keep
			},
		}, replyTimeout)
	}

	if scope == "workspace" && wasTrusted {
		_, _ = s.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
			WorkspacePath: canonWS,
			OnlyKey:       ".indirect/mcp_config.json",
		}, replyTimeout)
	}
	// pluginsRefreshMsg reconciles the updated spec (with secret-aware
	// computeConnectSig) so running servers reconnect once cleanly while
	// lazy workspace servers are not spuriously woken.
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
	if boolField(raw, "clearEnabledTools") {
		hasEnabledTools = true
		enabledTools = []string{}
	} else if rawList, exists := raw["enabledTools"]; exists {
		hasEnabledTools = true
		if rawList == nil {
			enabledTools = []string{}
		} else {
			enabledTools = parseStringSlice(rawList)
			if enabledTools == nil {
				enabledTools = []string{}
			}
		}
	}
	hasDisabledTools := false
	var disabledTools []string
	if rawList, exists := raw["disabledTools"]; exists {
		hasDisabledTools = true
		if rawList == nil {
			disabledTools = []string{}
		} else {
			disabledTools = parseStringSlice(rawList)
			if disabledTools == nil {
				disabledTools = []string{}
			}
		}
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
				cp := append([]string{}, enabledTools...)
				cur.EnabledTools = &cp
			}
			if hasDisabledTools {
				cp := append([]string{}, disabledTools...)
				cur.DisabledTools = &cp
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

func (s *wsServer) onMCPSetVariables(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	serverID := strings.TrimSpace(stringField(raw, "serverId"))

	emitRes := func(ok bool, errMsg string) {
		ev := map[string]any{
			"type":      "mcp_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "set_variables",
			"serverId":  serverID,
			"ok":        ok,
		}
		if errMsg != "" {
			ev["error"] = redactSecretText(errMsg)
		}
		s.emit(ev)
	}

	if s.mcpSup == nil {
		emitRes(false, "MCP secret store unavailable")
		return
	}
	srv, ok := s.lookupMCPServerSnapshot(serverID)
	if !ok {
		emitRes(false, fmt.Sprintf("MCP server %q not found", serverID))
		return
	}
	serverID = srv.Spec.ID

	setVals := map[string]string{}
	unsetSeen := map[string]bool{}
	var unsetKeys []string
	addUnset := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || unsetSeen[name] {
			return
		}
		unsetSeen[name] = true
		unsetKeys = append(unsetKeys, name)
	}

	// Accept canonical "values" map as well as "variables" alias.
	rawVals, _ := raw["values"].(map[string]any)
	if rawVals == nil {
		rawVals, _ = raw["variables"].(map[string]any)
	}
	for k, v := range rawVals {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		if v == nil {
			addUnset(name)
			continue
		}
		sv, isStr := v.(string)
		if !isStr || sv == "" {
			addUnset(name)
			continue
		}
		setVals[name] = sv
	}
	if rawUnset, exists := raw["unset"]; exists {
		for _, name := range parseStringSlice(rawUnset) {
			if _, setting := setVals[name]; !setting {
				addUnset(name)
			}
		}
	}

	if err := s.mcpSup.SetSecrets(srv.Spec.SecretScope, setVals, unsetKeys); err != nil {
		emitRes(false, "failed to save MCP server variables: "+err.Error())
		return
	}
	// pluginsRefreshMsg reconciles the updated secrets via secret-aware
	// computeConnectSig, reconnecting active servers once cleanly while
	// respecting LazyConnect for unwoken workspace servers.
	_, _ = s.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: srv.Spec.WorkspacePath, Notify: true}, replyTimeout)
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
			"secret":     v.IsSecret(),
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

	enabledToolsCopy := append([]string{}, cfg.EnabledTools...)
	disabledToolsCopy := append([]string{}, cfg.DisabledTools...)
	toolPoliciesCopy := make(map[string]plugins.MCPToolConfig, len(cfg.Tools))
	for k, tc := range cfg.Tools {
		toolPoliciesCopy[k] = tc
	}

	detail := map[string]any{
		"id":              srv.Spec.ID,
		"name":            srv.Spec.Name,
		"transport":       transport,
		"scope":           srv.Spec.Scope,
		"enabled":         srv.Spec.Enabled,
		"disabled":        cfg.Disabled,
		"defaultEager":    cfg.DefaultEager,
		"enabledTools":    enabledToolsCopy,
		"disabledTools":   disabledToolsCopy,
		"toolPolicies":    toolPoliciesCopy,
		"allowLoopback":   cfg.AllowLoopback,
		"allowPrivateLAN": cfg.AllowPrivateLAN,
		"status":          srv.Status,
		"authStatus":      srv.AuthStatus,
		"tools":           toolsList,
		"resources":       resList,
		"variables":       varSpecs,
		"stderrTail":      stderrTail,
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
		oaDetail := map[string]any{
			"hasClientSecret": false,
		}
		if cfg.OAuth.ClientID != "" {
			if valueReferencesSecret(cfg.OAuth.ClientID, secretVarNames) {
				oaDetail["clientIdTemplate"] = redactSecretText(cfg.OAuth.ClientID)
			} else {
				detail["oauthClientId"] = cfg.OAuth.ClientID
				oaDetail["clientId"] = cfg.OAuth.ClientID
			}
		}
		if len(cfg.OAuth.Scopes) > 0 {
			oaDetail["scopes"] = append([]string{}, cfg.OAuth.Scopes...)
		}
		if cfg.OAuth.ClientSecret != "" {
			hasSec := valueConfigured(cfg.OAuth.ClientSecret, configured)
			detail["hasOauthClientSecret"] = hasSec
			oaDetail["hasClientSecret"] = hasSec
			refs := extractVarRefs(cfg.OAuth.ClientSecret)
			if len(refs) > 0 {
				oaDetail["clientSecretTemplate"] = redactSecretText(cfg.OAuth.ClientSecret)
				if len(refs) == 1 {
					oaDetail["clientSecretVarName"] = refs[0]
				}
			} else if strings.TrimSpace(cfg.OAuth.ClientSecret) != "" {
				oaDetail["clientSecretLiteral"] = true
			}
		}
		detail["oauth"] = oaDetail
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

func extractVarRefs(val string) []string {
	if !strings.Contains(val, "${") {
		return nil
	}
	matches := standaloneVarRefRe.FindAllStringSubmatch(val, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range matches {
		name := m[1]
		if name == "PLUGIN_ROOT" || name == "PLUGIN_DATA" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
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
		refs := extractVarRefs(val)
		isSec := looksLikeSecretKey(k) || valueReferencesSecret(val, secretVars)
		row := map[string]any{
			"key":        k,
			"isSecret":   isSec,
			"configured": valueConfigured(val, configured),
		}
		if !isSec {
			row["value"] = redactSecretText(val)
		} else {
			// NEVER emit raw secret values over the wire; expose only safe ${VAR}
			// templates (like `Bearer ${MY_TOKEN}`) or flag literal secrets.
			if len(refs) > 0 {
				row["template"] = redactSecretText(val)
				if len(refs) == 1 {
					row["varName"] = refs[0]
				}
			} else if strings.TrimSpace(val) != "" {
				row["literalSecret"] = true
			}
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
func collectServerVarRefs(srv *plugins.MCPServerConfig) map[string]bool {
	referenced := map[string]bool{}
	if srv == nil {
		return referenced
	}
	scan := func(s string) {
		for _, name := range extractVarRefs(s) {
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
	return referenced
}

func ensureStandaloneSecretVariables(srv *plugins.MCPServerConfig, configured, submitted map[string]bool) {
	if srv == nil {
		return
	}
	declared := make(map[string]bool, len(srv.Variables))
	for _, v := range srv.Variables {
		declared[v.Name] = true
	}
	referenced := collectServerVarRefs(srv)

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

func readExistingStandaloneMCPConfig(path string) (*plugins.MCPConfig, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to mutate symlink %s", filepath.Base(path))
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
		}
	} else if os.IsNotExist(err) {
		return nil, nil
	} else {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return &plugins.MCPConfig{MCPServers: map[string]plugins.MCPServerConfig{}}, nil
	}
	parsed, findings := plugins.ParseMCPConfig(raw, filepath.Base(path), false)
	if parsed == nil || plugins.HasErrorFindings(findings) {
		var msgs []string
		for _, f := range findings {
			if f.Severity == plugins.SeverityError {
				msgs = append(msgs, f.Message)
			}
		}
		if len(msgs) == 0 {
			msgs = append(msgs, "invalid JSON")
		}
		return nil, fmt.Errorf("existing %s has parse errors and cannot be safely modified: %s", filepath.Base(path), strings.Join(msgs, "; "))
	}
	if parsed.MCPServers == nil {
		parsed.MCPServers = map[string]plugins.MCPServerConfig{}
	}
	return parsed, nil
}

func mutateStandaloneMCPConfigFile(path string, fn func(doc *plugins.MCPConfig) error) error {
	doc, err := readExistingStandaloneMCPConfig(path)
	if err != nil {
		return err
	}
	if doc == nil {
		doc = &plugins.MCPConfig{MCPServers: map[string]plugins.MCPServerConfig{}}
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
