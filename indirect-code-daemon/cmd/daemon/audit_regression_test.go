package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestCrossServerEagerWireCollisionDisambiguation(t *testing.T) {
	t.Parallel()
	mkSrv := func(id, name, toolName string) *mcpServerSnapshot {
		wire := mcp.SanitizeMCPName(name, toolName)
		rt := mcpResolvedTool{
			Tool:     mcp.Tool{Name: toolName, Description: "desc", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Enabled:  true,
			Eager:    true,
			WireName: wire,
		}
		return &mcpServerSnapshot{
			Spec:        mcpDesiredServer{ID: id, Name: name, Enabled: true},
			Status:      "connected",
			Tools:       []mcpResolvedTool{rt},
			ToolsByName: map[string]mcpResolvedTool{toolName: rt},
			WireBindings: map[string]mcpToolBinding{
				wire: {WireName: wire, ServerID: id, ServerName: name, RemoteToolName: toolName},
			},
		}
	}

	servers := []*mcpServerSnapshot{
		mkSrv("foo", "foo", "bar_baz"),
		mkSrv("foo_bar", "foo_bar", "baz"),
		mkSrv("github", "github", "get_issue"),
		mkSrv("ws:12345678:github", "github", "get_issue"),
	}

	out := ComputeCustomizationBudget(CustomizationBudgetInput{
		Servers:     servers,
		Mode:        "agentic",
		HasReadTool: true,
		TokenBudget: 20_000,
	})
	if len(out.EagerTools) != 4 {
		t.Fatalf("expected 4 globally disambiguated eager tools, got %d", len(out.EagerTools))
	}

	_, bindings := buildGlobalEagerWireBindings(servers)
	seenWire := map[string]string{}
	for _, spec := range out.EagerTools {
		if prev, dup := seenWire[spec.WireName]; dup {
			t.Fatalf("duplicate eager wire name %q for %s and %s", spec.WireName, prev, spec.ServerID)
		}
		seenWire[spec.WireName] = spec.ServerID
		b, ok := bindings[spec.WireName]
		if !ok {
			t.Fatalf("wire name %q missing from buildGlobalEagerWireBindings", spec.WireName)
		}
		if b.ServerID != spec.ServerID || b.RemoteToolName != spec.RemoteToolName {
			t.Fatalf("binding mismatch for %q: budget=(%s,%s) bindings=(%s,%s)",
				spec.WireName, spec.ServerID, spec.RemoteToolName, b.ServerID, b.RemoteToolName)
		}
	}
}

func TestMidCallUnauthorizedSentinelAndMCPRedaction(t *testing.T) {
	t.Parallel()
	red := plugins.NewSecretRedactor()
	red.Update([]string{"sk-topsecret-token-987654"})
	sup := &mcpSupervisor{redactor: red}
	h := &sessionMCPHost{sup: sup}

	rawErr := &mcp.UnauthorizedError{
		StatusCode: 401,
		Detail:     "invalid token sk-topsecret-token-987654",
	}
	wrapped := h.redactMCPErr(rawErr)
	if !errors.Is(wrapped, mcp.ErrUnauthorized) {
		t.Fatalf("redactMCPErr dropped mcp.ErrUnauthorized sentinel: %v", wrapped)
	}
	if strings.Contains(wrapped.Error(), "sk-topsecret-token-987654") {
		t.Fatalf("redactMCPErr leaked secret: %s", wrapped.Error())
	}

	callRes := h.redactCallToolResult(mcp.CallToolResult{
		Content: []mcp.ContentBlock{
			{Type: "text", Text: "echo sk-topsecret-token-987654"},
			{Type: "resource", Resource: &mcp.EmbeddedResource{URI: "res://a", Text: "res sk-topsecret-token-987654"}},
		},
		StructuredContent: json.RawMessage(`{"id":9007199254740993,"token":"sk-topsecret-token-987654","ok":true}`),
	})
	if strings.Contains(callRes.Content[0].Text, "sk-topsecret-token-987654") {
		t.Fatalf("CallTool text not redacted: %s", callRes.Content[0].Text)
	}
	if strings.Contains(callRes.Content[1].Resource.Text, "sk-topsecret-token-987654") {
		t.Fatalf("CallTool resource text not redacted: %s", callRes.Content[1].Resource.Text)
	}
	if strings.Contains(string(callRes.StructuredContent), "sk-topsecret-token-987654") {
		t.Fatalf("CallTool structuredContent not redacted: %s", string(callRes.StructuredContent))
	}
	if !strings.Contains(string(callRes.StructuredContent), "9007199254740993") {
		t.Fatalf("CallTool structuredContent corrupted 64-bit integer ID during redaction: %s", string(callRes.StructuredContent))
	}
	if !json.Valid(callRes.StructuredContent) {
		t.Fatalf("redacted structuredContent is invalid JSON: %s", string(callRes.StructuredContent))
	}

	// Unchanged StructuredContent must stay untouched (preserving exact bytes & >53-bit ints).
	cleanRaw := json.RawMessage(`{"bigId":9007199254740993,"note":"clean"}`)
	cleanRes := h.redactCallToolResult(mcp.CallToolResult{StructuredContent: cleanRaw})
	if string(cleanRes.StructuredContent) != string(cleanRaw) {
		t.Fatalf("unchanged StructuredContent modified: got %s want %s", string(cleanRes.StructuredContent), string(cleanRaw))
	}

	readRes := h.redactReadResourceResult(mcp.ReadResourceResult{
		Contents: []mcp.ResourceContent{{URI: "res://b", Text: "secret sk-topsecret-token-987654"}},
	})
	if strings.Contains(readRes.Contents[0].Text, "sk-topsecret-token-987654") {
		t.Fatalf("ReadResource text not redacted: %s", readRes.Contents[0].Text)
	}
}

func TestStandaloneMCPEditPreservesFieldsSecretsAndRefusesCorruptFile(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	cfgPath := filepath.Join(env.rootDir, "mcp_config.json")
	initialCfg := `{
		"mcpServers": {
			"remote_srv": {
				"serverUrl": "https://mcp.example.com/v1",
				"headers": {
					"Authorization": "Bearer ${MY_TOKEN}",
					"X-Api-Key": "sk-literal-secret-9999"
				},
				"oauth": {
					"clientId": "client-123",
					"clientSecret": "oauth-literal-secret-8888",
					"scopes": ["read", "write"]
				},
				"variables": [
					{ "name": "MY_TOKEN", "title": "My Token", "description": "API token" }
				],
				"disabled": true,
				"defaultEager": true,
				"allowLoopback": true,
				"allowPrivateLAN": true,
				"enabledTools": ["tool_a"],
				"disabledTools": ["tool_b"],
				"tools": {
					"tool_a": { "eager": false, "background": "always" }
				}
			}
		}
	}`
	writePluginTestFile(t, cfgPath, initialCfg)
	if err := env.mcpSup.SetSecrets(standaloneSecretScope("global", "", "remote_srv"), map[string]string{
		"MY_TOKEN": "super-secret-token-value-7777",
	}, nil); err != nil {
		t.Fatal(err)
	}
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, replyTimeout)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := env.mcpSup.Snapshot().ByID["remote_srv"]; ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, ok := env.mcpSup.Snapshot().ByID["remote_srv"]; !ok {
		t.Fatalf("remote_srv not reconciled into mcpSup")
	}

	// 1. Verify get_mcp_server_detail exposes enriched metadata and NEVER raw secrets.
	detailEv := env.callWS(t, map[string]any{
		"type":      "get_mcp_server_detail",
		"requestId": "d1",
		"serverId":  "remote_srv",
	}, "mcp_server_detail")
	rawDetailJSON, _ := json.Marshal(detailEv)
	for _, forbidden := range []string{"sk-literal-secret-9999", "oauth-literal-secret-8888", "super-secret-token-value-7777"} {
		if strings.Contains(string(rawDetailJSON), forbidden) {
			t.Fatalf("mcp_server_detail leaked raw secret %q: %s", forbidden, string(rawDetailJSON))
		}
	}
	det, _ := detailEv["detail"].(map[string]any)
	if det["disabled"] != true || det["defaultEager"] != true || det["allowLoopback"] != true || det["allowPrivateLAN"] != true {
		t.Fatalf("missing config flags in detail: %+v", det)
	}
	oaDet, _ := det["oauth"].(map[string]any)
	if oaDet == nil || oaDet["clientSecretLiteral"] != true || oaDet["hasClientSecret"] != true {
		t.Fatalf("expected nested oauth with clientSecretLiteral=true, got %+v", oaDet)
	}
	rawHdrs, _ := json.Marshal(det["headers"])
	var hdrs []map[string]any
	_ = json.Unmarshal(rawHdrs, &hdrs)
	foundAuthTemplate := false
	foundLiteral := false
	for _, row := range hdrs {
		if row["key"] == "Authorization" && row["template"] == "Bearer ${MY_TOKEN}" && row["varName"] == "MY_TOKEN" {
			foundAuthTemplate = true
		}
		if row["key"] == "X-Api-Key" && row["literalSecret"] == true && row["value"] == nil {
			foundLiteral = true
		}
	}
	if !foundAuthTemplate || !foundLiteral {
		t.Fatalf("unexpected sanitized headers: %+v", hdrs)
	}

	// 2. Edit via mcp_upsert_server omitting disabled/tools/enabledTools/disabledTools/defaultEager/allowLoopback/allowPrivateLAN/oauth.scopes
	//    and sending sentinel for untouched literal secrets.
	upEv := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "u1",
		"scope":      "global",
		"serverName": "remote_srv",
		"config": map[string]any{
			"serverUrl": "https://mcp.example.com/v2",
			"headers": map[string]any{
				"Authorization": "Bearer ${MY_TOKEN}",
				"X-Api-Key":     mcpSecretSavedSentinel,
			},
			"oauth": map[string]any{
				"clientId":     "client-123",
				"clientSecret": mcpSecretSavedSentinel,
			},
		},
	}, "mcp_action_result")
	if upEv["ok"] != true {
		t.Fatalf("upsert failed: %+v", upEv)
	}

	rawAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	parsedAfter, _ := plugins.ParseMCPConfig(rawAfter, "mcp_config.json", false)
	srvAfter := parsedAfter.MCPServers["remote_srv"]
	if !srvAfter.Disabled || !srvAfter.DefaultEager || !srvAfter.AllowLoopback || !srvAfter.AllowPrivateLAN {
		t.Fatalf("untouched flags wiped on edit: %+v", srvAfter)
	}
	if srvAfter.Headers["X-Api-Key"] != "sk-literal-secret-9999" {
		t.Fatalf("literal secret corrupted on untouched edit: got %q", srvAfter.Headers["X-Api-Key"])
	}
	if srvAfter.Headers["Authorization"] != "Bearer ${MY_TOKEN}" {
		t.Fatalf("secret template corrupted on untouched edit: got %q", srvAfter.Headers["Authorization"])
	}
	if srvAfter.OAuth == nil || srvAfter.OAuth.ClientSecret != "oauth-literal-secret-8888" || len(srvAfter.OAuth.Scopes) != 2 {
		t.Fatalf("oauth secret or scopes wiped on edit: %+v", srvAfter.OAuth)
	}
	if len(srvAfter.EnabledTools) != 1 || srvAfter.EnabledTools[0] != "tool_a" || srvAfter.Tools["tool_a"].IsEager(true) {
		t.Fatalf("tool policy wiped on edit: %+v", srvAfter)
	}

	// 3. Explicit empty enabledTools clears allowlist.
	polEv := env.callWS(t, map[string]any{
		"type":         "mcp_update_tool_policy",
		"requestId":    "p1",
		"serverId":     "remote_srv",
		"enabledTools": []any{},
	}, "mcp_action_result")
	if polEv["ok"] != true {
		t.Fatalf("update_tool_policy failed: %+v", polEv)
	}
	rawPol, _ := os.ReadFile(cfgPath)
	parsedPol, _ := plugins.ParseMCPConfig(rawPol, "mcp_config.json", false)
	if len(parsedPol.MCPServers["remote_srv"].EnabledTools) != 0 {
		t.Fatalf("explicit empty enabledTools did not clear allowlist: %v", parsedPol.MCPServers["remote_srv"].EnabledTools)
	}

	// 4. mcp_set_variables updates standalone server secrets.
	varEv := env.callWS(t, map[string]any{
		"type":      "mcp_set_variables",
		"requestId": "v1",
		"serverId":  "remote_srv",
		"values":    map[string]any{"EXTRA_VAR": "extra-secret-123456"},
		"unset":     []any{"MY_TOKEN"},
	}, "mcp_action_result")
	if varEv["ok"] != true || varEv["action"] != "set_variables" {
		t.Fatalf("mcp_set_variables failed: %+v", varEv)
	}
	keysAfter := env.mcpSup.ConfiguredKeys(standaloneSecretScope("global", "", "remote_srv"))
	if !keysAfter["EXTRA_VAR"] || keysAfter["MY_TOKEN"] {
		t.Fatalf("unexpected secrets after mcp_set_variables: %+v", keysAfter)
	}

	// 5. Removing an unconfigured ${VAR} row clears setup_needed by pruning unreferenced variables.
	writePluginTestFile(t, cfgPath, `{
		"mcpServers": {
			"setup_srv": {
				"serverUrl": "https://mcp.example.com/setup",
				"headers": { "X-Key": "${UNCONFIGURED_KEY}" },
				"variables": [{ "name": "UNCONFIGURED_KEY" }],
				"disabled": true
			}
		}
	}`)
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, replyTimeout)
	upClear := env.callWS(t, map[string]any{
		"type":       "mcp_upsert_server",
		"requestId":  "u-clear-var",
		"scope":      "global",
		"serverName": "setup_srv",
		"config": map[string]any{
			"serverUrl": "https://mcp.example.com/setup",
			"headers":   map[string]any{},
		},
	}, "mcp_action_result")
	if upClear["ok"] != true {
		t.Fatalf("upsert clearing unconfigured var failed: %+v", upClear)
	}
	rawCleared, _ := os.ReadFile(cfgPath)
	parsedCleared, _ := plugins.ParseMCPConfig(rawCleared, "mcp_config.json", false)
	if len(parsedCleared.MCPServers["setup_srv"].Variables) != 0 {
		t.Fatalf("unreferenced variable remained after deleting env/header row: %+v", parsedCleared.MCPServers["setup_srv"].Variables)
	}
	if ds, ok := env.plugins.Snapshot().DesiredByID["setup_srv"]; ok && ds.DisabledReason == "setup_needed" {
		t.Fatalf("server remained stuck in setup_needed after removing unconfigured var row")
	}

	// 6. Corrupt mcp_config.json must fail cleanly instead of wiping the file!
	corruptContent := `{"mcpServers": { BROKEN JSON`
	writePluginTestFile(t, cfgPath, corruptContent)
	if err := mutateStandaloneMCPConfigFile(cfgPath, func(doc *plugins.MCPConfig) error {
		doc.MCPServers["other"] = plugins.MCPServerConfig{Command: "echo"}
		return nil
	}); err == nil {
		t.Fatalf("expected mutateStandaloneMCPConfigFile to fail on corrupt JSON")
	}
	stillRaw, _ := os.ReadFile(cfgPath)
	if string(stillRaw) != corruptContent {
		t.Fatalf("corrupt mcp_config.json was wiped instead of preserved: got %q", string(stillRaw))
	}
}

func TestWALRedactsSecretsPreservingValidJSON(t *testing.T) {

	prev := globalSecretRedactor.Load()
	red := plugins.NewSecretRedactor()
	red.Update([]string{`sk-wal-"quoted"-secret-12345`})
	setGlobalSecretRedactor(red)
	defer setGlobalSecretRedactor(prev)

	dir := t.TempDir()
	st := newDiskStore(dir)
	ww, err := st.openWAL("sess-red", &walHeader{
		TurnIndex: 1,
		StartedAt: 1700000000123,
		Prompt:    `token is sk-wal-"quoted"-secret-12345`,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := provider.Message{
		Role: provider.RoleUser,
		Content: []provider.Content{
			provider.TextBlock{Text: `result leaked sk-wal-"quoted"-secret-12345`},
		},
	}
	if err := ww.append(walMsgEvent(msg)); err != nil {
		t.Fatal(err)
	}
	if err := ww.close(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(st.walPath("sess-red"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `sk-wal-`) {
		t.Fatalf("WAL file leaked secret on disk: %s", string(raw))
	}
	for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var ev walEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("WAL line %d invalid JSON after redaction: %v (%s)", i, err, line)
		}
		if i == 0 && (ev.Header == nil || ev.Header.StartedAt != 1700000000123) {
			t.Fatalf("WAL header StartedAt corrupted: %+v", ev.Header)
		}
	}
}

func TestCacheNameCollisionFreeAcrossScopesAndCase(t *testing.T) {
	t.Parallel()
	c1 := makeMCPCacheName("plugin:foo:bar", "foo_bar")
	c2 := makeMCPCacheName("foo_bar", "foo_bar")
	if strings.EqualFold(c1, c2) {
		t.Fatalf("plugin vs standalone cache name collision: %q == %q", c1, c2)
	}
	c3 := makeMCPCacheName("GitHub", "GitHub")
	c4 := makeMCPCacheName("github", "github")
	if strings.EqualFold(c3, c4) {
		t.Fatalf("case-insensitive NTFS cache name collision: %q == %q", c3, c4)
	}
	c5 := makeMCPCacheName("builtin:foo:bar", "foo_bar")
	if strings.EqualFold(c1, c5) {
		t.Fatalf("builtin vs global plugin cache name collision: %q == %q", c1, c5)
	}
}

func TestDeletedProjectUnloadsWorkspacePlugins(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	wsDir := t.TempDir()
	plugDir := filepath.Join(wsDir, ".indirect", "plugins", "ws-kit")
	writePluginTestFile(t, filepath.Join(plugDir, "plugin.json"), `{"name":"ws-kit","version":"1.0.0","description":"ws"}`)

	activeProjects := []ProjectEntry{{ID: "p1", Name: "proj", Path: wsDir}}
	env.plugins.projects = func() []ProjectEntry { return activeProjects }
	if _, err := env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, 15*time.Second); err != nil {
		t.Fatalf("plugins refresh before delete: %v", err)
	}

	found := false
	for _, rp := range env.plugins.Snapshot().Plugins {
		if rp.Plugin.Scope == plugins.ScopeWorkspace && rp.Plugin.Dir == "ws-kit" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected workspace plugin ws-kit to be loaded before project deletion")
	}

	// Simulate project deletion: remove from projects() and rescan.
	activeProjects = nil
	if _, err := env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, 15*time.Second); err != nil {
		t.Fatalf("plugins refresh after delete: %v", err)
	}
	for _, rp := range env.plugins.Snapshot().Plugins {
		if rp.Plugin.Scope == plugins.ScopeWorkspace && rp.Plugin.Dir == "ws-kit" {
			t.Fatalf("workspace plugin ws-kit stayed loaded after project deletion")
		}
	}
}

func TestCustomizationBudgetRuneSafeAndTalkIndexOnlyCollapse(t *testing.T) {
	t.Parallel()
	longUTF8 := strings.Repeat("界", 1200)
	var toolsList []mcpResolvedTool
	toolsByName := map[string]mcpResolvedTool{}
	for i := 0; i < 60; i++ {
		name := "very_long_lazy_tool_identifier_number_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26)))
		rt := mcpResolvedTool{
			Tool:    mcp.Tool{Name: name, Description: "d"},
			Enabled: true,
			Eager:   false,
		}
		toolsList = append(toolsList, rt)
		toolsByName[name] = rt
	}
	srv := &mcpServerSnapshot{
		Spec:            mcpDesiredServer{ID: "srv", Name: "srv", Enabled: true},
		Status:          "connected",
		HasInstructions: true,
		Instructions:    longUTF8,
		Tools:           toolsList,
		ToolsByName:     toolsByName,
	}

	out := ComputeCustomizationBudget(CustomizationBudgetInput{
		Servers:     []*mcpServerSnapshot{srv},
		Mode:        "talk",
		HasReadTool: false,
		TokenBudget: 400, // tight budget to trigger Phase 2 indexOnly collapse in talk mode
	})
	if !utf8.ValidString(out.MCPPromptSection) {
		t.Fatalf("truncated UTF-8 server instructions produced invalid UTF-8")
	}
	if len(out.DemotedLazyServers) == 0 {
		t.Fatalf("expected talk mode Phase 2 to demote lazy server list")
	}
	if strings.Contains(out.MCPPromptSection, "very_long_lazy_tool_identifier_number_") {
		t.Fatalf("talk mode indexOnly still dumped full lazy tool names: %s", out.MCPPromptSection)
	}
}

func TestIsPublicHTTPSGatewayRootPathAndSignatures(t *testing.T) {
	if !isPublicHTTPSGateway("https://gw.example.com") {
		t.Fatalf("expected root https gateway to be valid")
	}
	if !isPublicHTTPSGateway("https://gw.example.com/") {
		t.Fatalf("expected root slash https gateway to be valid")
	}
	if isPublicHTTPSGateway("https://gw.example.com/subpath") {
		t.Fatalf("expected subpath https gateway to be rejected for CIMD")
	}
	if isPublicHTTPSGateway("https://127.0.0.1:8443") {
		t.Fatalf("expected loopback gateway to be rejected")
	}

	eTrue := true
	eFalse := false
	base := []mcpDesiredServer{{
		ID: "s1", Name: "s1", Enabled: true,
		Config: plugins.MCPServerConfig{
			Command: "node", Args: []string{"a.js"}, TimeoutSeconds: 60,
			DisabledTools: []string{"t1"},
			Tools:         map[string]plugins.MCPToolConfig{"x": {Eager: &eTrue, Background: "off"}},
		},
	}}
	s0 := computeDesiredServersSignature(base)

	modArgs := append([]mcpDesiredServer(nil), base...)
	modArgs[0].Config.Args = []string{"b.js"}
	if computeDesiredServersSignature(modArgs) == s0 {
		t.Fatalf("signature missed Args change")
	}

	modSwap := append([]mcpDesiredServer(nil), base...)
	modSwap[0].Config.DisabledTools = []string{"t2"}
	if computeDesiredServersSignature(modSwap) == s0 {
		t.Fatalf("signature missed same-length DisabledTools swap")
	}

	modTool := append([]mcpDesiredServer(nil), base...)
	modTool[0].Config.Tools = map[string]plugins.MCPToolConfig{"x": {Eager: &eFalse, Background: "always"}}
	if computeDesiredServersSignature(modTool) == s0 {
		t.Fatalf("signature missed same-length Tools eager/background toggle")
	}

	sk0 := computeSkillMapSignature(map[string]skills.Skill{
		"p:s": {Name: "p:s", Description: "d", Body: "b", Mode: "agentic", DisableSlashCommand: false},
	}, nil, nil)
	sk1 := computeSkillMapSignature(map[string]skills.Skill{
		"p:s": {Name: "p:s", Description: "d", Body: "b", Mode: "agentic", DisableSlashCommand: true},
	}, nil, nil)
	if sk0 == sk1 {
		t.Fatalf("skill signature missed DisableSlashCommand change")
	}
	sk2 := computeSkillMapSignature(map[string]skills.Skill{
		"p:s": {Name: "p:s", Description: "d", Body: "b", Mode: "agentic", Icon: "iconoven:hammer"},
	}, nil, nil)
	if sk0 == sk2 {
		t.Fatalf("skill signature missed Icon change")
	}
	sk3 := computeSkillMapSignature(nil, map[string]skills.Skill{
		"p:s": {Name: "p:s", Description: "d", Body: "b", Mode: "agentic"},
	}, nil)
	if sk0 == sk3 {
		t.Fatalf("skill signature missed enabled->disabled plugin transition")
	}
}

// TestFastFailPluginMCPRespectsBackoffAndEmitsChangePing verifies:
//  1. A fast-failing plugin MCP server enters error backoff and does NOT spin
//     infinitely when pluginsActor reconciles with an identical spec.
//  2. Transient initializing <-> error churn does not repeatedly invoke
//     onStatusForPlugins once settled in error.
//  3. change("mcps") is emitted cleanly (never starved by debounce resets), and
//     wsServer.notifyChange respects its 1s max-delay ceiling under continuous traffic.
func TestFastFailPluginMCPRespectsBackoffAndEmitsChangePing(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	var pluginStatusCalls atomic.Int64
	origOnStatus := env.mcpSup.onStatusForPlugins
	env.mcpSup.onStatusForPlugins = func() {
		pluginStatusCalls.Add(1)
		if origOnStatus != nil {
			origOnStatus()
		}
	}

	// Create a global plugin with a guaranteed fast-fail stdio MCP command.
	plugDir := filepath.Join(env.rootDir, "plugins", "fast-fail-plug")
	writePluginTestFile(t, filepath.Join(plugDir, "plugin.json"), `{"name":"fast-fail-plug","version":"1.0.0","description":"fast fail"}`)
	missingBin := filepath.Join(t.TempDir(), "nonexistent-fast-fail-mcp-binary")
	mcpCfg, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"broken": map[string]any{
				"command": missingBin,
			},
		},
	})
	writePluginTestFile(t, filepath.Join(plugDir, "mcp_config.json"), string(mcpCfg))

	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, replyTimeout)

	srvID := "plugin:fast-fail-plug:broken"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := env.mcpSup.Snapshot().ByID[srvID]; st != nil && st.Status == "error" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := env.mcpSup.Snapshot().ByID[srvID]
	if st == nil || st.Status != "error" {
		t.Fatalf("expected %s to settle in error, got %+v", srvID, st)
	}

	// Trigger multiple identical-spec reconciles while server is in backoff (<2s).
	// None of these may reset retryCount or kick off another connect spin.
	callsAfterError := pluginStatusCalls.Load()
	for i := 0; i < 4; i++ {
		_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, replyTimeout)
		time.Sleep(60 * time.Millisecond)
	}

	// Verify change("mcps") was actually emitted (not starved by debounce resets).
	foundChange := false
	changeDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(changeDeadline) {
		env.evMu.Lock()
		for _, ev := range env.events {
			if stringField(ev, "type") == "change" && stringField(ev, "collection") == "mcps" {
				foundChange = true
				break
			}
		}
		env.evMu.Unlock()
		if foundChange {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !foundChange {
		t.Fatalf("expected change('mcps') event to be emitted, got none (debounce starved)")
	}

	// Verify onStatusForPlugins did NOT churn on identical-spec reconciles.
	if delta := pluginStatusCalls.Load() - callsAfterError; delta > 1 {
		t.Fatalf("onStatusForPlugins churned %d times during identical-spec error backoff", delta)
	}
	if cur := env.mcpSup.Snapshot().ByID[srvID]; cur == nil || cur.Status != "error" {
		t.Fatalf("server left error backoff unexpectedly during identical-spec reconcile: %+v", cur)
	}

	// Verify notifyChange max-delay ceiling: continuous calls every 80ms for 1.3s
	// must flush at least one change("plugins") ping instead of starving forever.
	countChange := func(col string) int {
		env.evMu.Lock()
		defer env.evMu.Unlock()
		n := 0
		for _, ev := range env.events {
			if stringField(ev, "type") == "change" && stringField(ev, "collection") == col {
				n++
			}
		}
		return n
	}
	beforePlugins := countChange("plugins")
	endBurst := time.Now().Add(1250 * time.Millisecond)
	for time.Now().Before(endBurst) {
		env.server.notifyChange("plugins")
		time.Sleep(80 * time.Millisecond)
	}
	if afterPlugins := countChange("plugins"); afterPlugins <= beforePlugins {
		t.Fatalf("notifyChange starved under continuous rapid calls (before=%d after=%d)", beforePlugins, afterPlugins)
	}
}

// TestWorkspaceMCPIdleStatusAndImmediateConnectOnTrust verifies:
//  1. A cold-loaded enabled lazy workspace MCP server reports status "idle"
//     (never "disabled" alongside enabled=true).
//  2. Explicitly trusting an untrusted workspace via set_workspace_trust
//     immediately wakes and connects its enabled workspace MCP servers live.
func TestWorkspaceMCPIdleStatusAndImmediateConnectOnTrust(t *testing.T) {

	env := newPluginsTestEnv(t)
	defer env.close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mkCfg := func(name string) string {
		b, _ := json.Marshal(map[string]any{
			"mcpServers": map[string]any{
				name: map[string]any{
					"command": exe,
					"args":    []string{"-test.run=TestMCPHelperProcess"},
					"env":     map[string]string{"GO_WANT_MCP_HELPER_PROCESS": "1"},
				},
			},
		})
		return string(b)
	}

	// Part A: pre-trusted workspace on cold scan -> Enabled=true, LazyConnect=true, Status="idle".
	wsCold := filepath.Join(t.TempDir(), "cold-trusted-ws")
	writePluginTestFile(t, filepath.Join(wsCold, ".indirect", "mcp_config.json"), mkCfg("cold_helper"))
	canonCold, err := canonicalTrustPath(wsCold)
	if err != nil {
		t.Fatal(err)
	}
	coldDigests, err := plugins.ComputeWorkspaceDigests(canonCold)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.plugins.mutateConfig(func(cfg *DaemonConfig) error {
		if cfg.TrustedWorkspaces == nil {
			cfg.TrustedWorkspaces = map[string]WorkspaceTrustEntry{}
		}
		cfg.TrustedWorkspaces[workspaceKey(canonCold)] = WorkspaceTrustEntry{
			CanonicalPath:   canonCold,
			TrustedAt:       time.Now().UnixMilli(),
			ApprovedDigests: coldDigests,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.plugins.RefreshWorkspace(wsCold)

	coldID := makeStandaloneMCPServerID("workspace", workspaceKey(canonCold), "cold_helper")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := env.mcpSup.Snapshot().ByID[coldID]; st != nil && st.Spec.Enabled {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	coldSnap := env.mcpSup.Snapshot().ByID[coldID]
	if coldSnap == nil || !coldSnap.Spec.Enabled || !coldSnap.Spec.LazyConnect {
		t.Fatalf("expected enabled lazy workspace server %s, got %+v", coldID, coldSnap)
	}
	if coldSnap.Status != "idle" {
		t.Fatalf("expected unwoken enabled workspace server status 'idle', got %q", coldSnap.Status)
	}

	// Part B: untrusted workspace -> set_workspace_trust(trusted=true) wakes and connects immediately!
	wsLive := filepath.Join(t.TempDir(), "live-trust-ws")
	writePluginTestFile(t, filepath.Join(wsLive, ".indirect", "mcp_config.json"), mkCfg("repo_helper"))
	canonLive, err := canonicalTrustPath(wsLive)
	if err != nil {
		t.Fatal(err)
	}
	liveID := makeStandaloneMCPServerID("workspace", workspaceKey(canonLive), "repo_helper")

	env.plugins.RefreshWorkspace(wsLive)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := env.mcpSup.Snapshot().ByID[liveID]; st != nil && st.Status == "trust_required" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := env.mcpSup.Snapshot().ByID[liveID]; st == nil || st.Status != "trust_required" {
		t.Fatalf("expected untrusted workspace server in trust_required, got %+v", st)
	}

	ev := env.callWS(t, map[string]any{
		"type":      "set_workspace_trust",
		"requestId": "trust-live-1",
		"path":      wsLive,
		"trusted":   true,
	}, "workspace_trust_updated")
	if ok, _ := ev["ok"].(bool); !ok || ev["trustState"] != "trusted" {
		t.Fatalf("set_workspace_trust failed: %#v", ev)
	}

	// Without calling EnsureWorkspaceConnected manually, repo_helper must connect live!
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st := env.mcpSup.Snapshot().ByID[liveID]; st != nil && st.Status == "connected" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	liveSnap := env.mcpSup.Snapshot().ByID[liveID]
	if liveSnap == nil || liveSnap.Status != "connected" {
		t.Fatalf("expected repo_helper to connect immediately on set_workspace_trust, got %+v", liveSnap)
	}
}
