package main

import (
	"archive/zip"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/skills"
)

// TestCopyToSlotPreservesSkillsSecretsAndOAuth verifies that A/B slot self-updates
// carry over <slot>/skills/, mcp_secrets.json, and mcp_oauth_tokens.json (in
// addition to sessions, blobs, projects.json, config.json, storage_version.json)
// and that ensureLayout creates all root-shared plugin/MCP/rules directories.
func TestCopyToSlotPreservesSkillsSecretsAndOAuth(t *testing.T) {
	root := t.TempDir()
	if _, err := ensureLayout(root); err != nil {
		t.Fatalf("ensureLayout: %v", err)
	}
	for _, d := range []string{"logs", "brain", "external", "plugins", "plugin_data", "mcp", "mcp_pids", "rules"} {
		st, err := os.Stat(filepath.Join(root, d))
		if err != nil || !st.IsDir() {
			t.Fatalf("expected root-shared dir %q to exist: err=%v", d, err)
		}
	}

	slotA := filepath.Join(root, "slots", "slot-a")
	slotB := filepath.Join(root, "slots", "slot-b")
	if err := os.MkdirAll(filepath.Join(slotA, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(slotB, 0o700); err != nil {
		t.Fatal(err)
	}

	writePluginTestFile(t, filepath.Join(slotA, "config.json"), `{"host_id":"h1"}`)
	writePluginTestFile(t, filepath.Join(slotA, "projects.json"), `[]`)
	writePluginTestFile(t, filepath.Join(slotA, "storage_version.json"), `{"version":5}`)
	writePluginTestFile(t, filepath.Join(slotA, "skills", "custom.js"), `export default { name: "custom", description: "d", body: "b" };`)
	writePluginTestFile(t, filepath.Join(slotA, "mcp_secrets.json"), `{"scopes":{"plugin:demo":{"API_KEY":"secret-12345678"}}}`)
	writePluginTestFile(t, filepath.Join(slotA, "mcp_oauth_tokens.json"), `{"version":1,"servers":{"srv":{"serverId":"srv","accessToken":"tok-abcdef1234"}}}`)

	ds := &DaemonServer{dataDir: slotA}
	if err := ds.copyToSlot(slotLayout{base: filepath.Join(root, "slots"), active: "a", inactive: "b"}, slotB); err != nil {
		t.Fatalf("copyToSlot: %v", err)
	}

	for _, rel := range []string{
		filepath.Join("skills", "custom.js"),
		"mcp_secrets.json",
		"mcp_oauth_tokens.json",
		"config.json",
		"projects.json",
		"storage_version.json",
	} {
		if _, err := os.Stat(filepath.Join(slotB, rel)); err != nil {
			t.Fatalf("expected %s to be copied to slot-b: %v", rel, err)
		}
	}
}

// TestPluginsActorLifecycleAndOps exercises plugin_install (local & zip archive,
// dryRun), setup_needed -> plugin_set_variables -> enabled, atomic disablement,
// built-in disableable / non-uninstallable, workspace non-uninstallable,
// get_plugin_detail, get_plugin_logo, and configRevision isolation.
func TestPluginsActorLifecycleAndOps(t *testing.T) {
	env := newPluginsTestEnv(t)
	defer env.close()

	// Create a local plugin with a required variable, a JS skill, a rule, and a valid SVG logo.
	srcPlugin := filepath.Join(t.TempDir(), "demo-src")
	writePluginTestFile(t, filepath.Join(srcPlugin, "plugin.json"), `{
		"name": "demo-kit",
		"displayName": "Demo Kit",
		"description": "Integration test plugin",
		"version": "1.2.3",
		"logo": "assets/logo.svg",
		"suggestedPrompts": ["Run demo check"]
	}`)
	writePluginTestFile(t, filepath.Join(srcPlugin, "README.md"), "# Demo Kit\nHelpful docs.\n")
	writePluginTestFile(t, filepath.Join(srcPlugin, "assets", "logo.svg"), `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6"/></svg>`)
	writePluginTestFile(t, filepath.Join(srcPlugin, "rules", "AGENTS.md"), "Always follow Demo Kit standards.")
	writePluginTestFile(t, filepath.Join(srcPlugin, "skills", "check.js"), `export default {
		name: "check",
		description: "Run Demo Kit checks",
		usable: "yolo",
		body: "Check everything carefully."
	};`)
	writePluginTestFile(t, filepath.Join(srcPlugin, "mcp_config.json"), `{
		"mcpServers": {
			"api": {
				"serverUrl": "https://example.invalid/mcp",
				"headers": { "Authorization": "Bearer ${DEMO_API_TOKEN}" },
				"variables": [
					{ "name": "DEMO_API_TOKEN", "title": "Demo API Token" }
				]
			}
		}
	}`)

	revBefore := configRevision(env.cfg.load())

	// 1. Dry-run install must not write to <root>/plugins/.
	ev := env.callWS(t, map[string]any{
		"type":       "plugin_install",
		"requestId":  "r-dry",
		"sourceType": "local",
		"source":     srcPlugin,
		"scope":      "global",
		"mode":       "copy",
		"dryRun":     true,
	}, "plugin_install_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("dryRun install failed: %#v", ev)
	}
	if _, err := os.Stat(filepath.Join(env.rootDir, "plugins", "demo-kit")); !os.IsNotExist(err) {
		t.Fatalf("dryRun must not create plugin directory on disk")
	}

	// 2. Real install: starts in setup_needed because DEMO_API_TOKEN is unset.
	ev = env.callWS(t, map[string]any{
		"type":       "plugin_install",
		"requestId":  "r-inst",
		"sourceType": "local",
		"source":     srcPlugin,
		"scope":      "global",
		"mode":       "copy",
	}, "plugin_install_result")
	if ok, _ := ev["ok"].(bool); !ok || ev["dir"] != "demo-kit" {
		t.Fatalf("local install failed: %#v", ev)
	}

	// configRevision must NOT change when plugins mutate (Settings-only hash).
	if gotRev := configRevision(env.cfg.load()); gotRev != revBefore {
		t.Fatalf("configRevision drifted after plugin install: got %s want %s", gotRev, revBefore)
	}

	// Pull plugins: verify setup_needed and atomic disablement (zero skills exported).
	pulled := env.pull(t, "plugins")
	demoRec := findByField(pulled, "dir", "demo-kit")
	if demoRec == nil {
		t.Fatalf("demo-kit missing from pull(plugins): %#v", pulled)
	}
	if demoRec["status"] != "setup_needed" || demoRec["enabled"] != false {
		t.Fatalf("expected setup_needed + enabled=false, got status=%v enabled=%v", demoRec["status"], demoRec["enabled"])
	}
	if _, ok := skillRegistry().get("demo-kit:check"); ok {
		t.Fatalf("disabled/setup_needed plugin must NOT export skills")
	}

	// Attempting to enable while variable is unset must be rejected.
	ev = env.callWS(t, map[string]any{
		"type":      "plugin_set_enabled",
		"requestId": "r-en-fail",
		"dir":       "demo-kit",
		"scope":     "global",
		"enabled":   true,
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); ok {
		t.Fatalf("enabling plugin with unset required variable must fail: %#v", ev)
	}

	// 3. Configure variable with enableAfter=true -> transitions to enabled and exports skill!
	secretToken := "super-secret-demo-token-987654321"
	ev = env.callWS(t, map[string]any{
		"type":        "plugin_set_variables",
		"requestId":   "r-vars",
		"dir":         "demo-kit",
		"scope":       "global",
		"variables":   map[string]any{"DEMO_API_TOKEN": secretToken},
		"enableAfter": true,
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("plugin_set_variables failed: %#v", ev)
	}

	pulled = env.pull(t, "plugins")
	demoRec = findByField(pulled, "dir", "demo-kit")
	if demoRec == nil || demoRec["enabled"] != true {
		t.Fatalf("expected demo-kit enabled after setting variable: %#v", demoRec)
	}
	if sk, ok := skillRegistry().get("demo-kit:check"); !ok || sk.PluginDir != "demo-kit" || sk.PluginName != "demo-kit" {
		t.Fatalf("expected namespaced plugin skill demo-kit:check in skillRegistry, got ok=%v sk=%+v", ok, sk)
	}

	// 4. Inspect detail & logo: README present, logo valid base64 SVG, ZERO secret leakage!
	detEv := env.callWS(t, map[string]any{
		"type":      "get_plugin_detail",
		"requestId": "r-det",
		"dir":       "demo-kit",
		"scope":     "global",
	}, "plugin_detail")
	rawDet, _ := json.Marshal(detEv)
	if strings.Contains(string(rawDet), secretToken) {
		t.Fatalf("get_plugin_detail leaked secret token!")
	}
	detail, _ := detEv["detail"].(map[string]any)
	if detail == nil || !strings.Contains(stringField(detail, "readme"), "# Demo Kit") {
		t.Fatalf("expected README in plugin_detail, got %#v", detEv)
	}

	logoEv := env.callWS(t, map[string]any{
		"type":      "get_plugin_logo",
		"requestId": "r-logo",
		"dir":       "demo-kit",
		"scope":     "global",
	}, "plugin_logo_data")
	if logoEv["mediaType"] != "image/svg+xml" || stringField(logoEv, "sha256") == "" {
		t.Fatalf("unexpected logo response: %#v", logoEv)
	}
	decodedLogo, err := base64.StdEncoding.DecodeString(stringField(logoEv, "data"))
	if err != nil || !strings.Contains(string(decodedLogo), "<svg") {
		t.Fatalf("invalid base64 SVG logo: err=%v body=%q", err, string(decodedLogo))
	}

	// 5. Atomic disable removes plugin skills immediately.
	ev = env.callWS(t, map[string]any{
		"type":      "plugin_set_enabled",
		"requestId": "r-dis",
		"dir":       "demo-kit",
		"scope":     "global",
		"enabled":   false,
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("disable failed: %#v", ev)
	}
	if _, ok := skillRegistry().get("demo-kit:check"); ok {
		t.Fatalf("disabled plugin must withdraw its skill from skillRegistry")
	}

	// 6. Archive (.zip) install works end-to-end.
	zipPath := filepath.Join(t.TempDir(), "zip-kit.zip")
	writeTestPluginZip(t, zipPath, "zip-kit", `{"name":"zip-kit","version":"0.1.0","description":"Zip plugin"}`)
	ev = env.callWS(t, map[string]any{
		"type":       "plugin_install",
		"requestId":  "r-zip",
		"sourceType": "archive",
		"source":     zipPath,
		"scope":      "global",
	}, "plugin_install_result")
	if ok, _ := ev["ok"].(bool); !ok || ev["dir"] != "zip-kit" {
		t.Fatalf("zip archive install failed: %#v", ev)
	}

	// 7. Built-in plugin seam: disableable, NEVER uninstallable.
	builtinRoot := filepath.Join(t.TempDir(), "core-helper")
	writePluginTestFile(t, filepath.Join(builtinRoot, "plugin.json"), `{"name":"core-helper","version":"1.0.0","description":"Built-in"}`)
	restoreBuiltin := setBuiltinPluginsOverride(func() []*plugins.Plugin {
		return []*plugins.Plugin{plugins.LoadPlugin(builtinRoot, plugins.ScopeBuiltin, false)}
	})
	defer restoreBuiltin()
	env.callWS(t, map[string]any{"type": "plugin_refresh", "requestId": "r-ref"}, "plugin_action_result")

	ev = env.callWS(t, map[string]any{
		"type":      "plugin_set_enabled",
		"requestId": "r-bi-dis",
		"dir":       "core-helper",
		"scope":     "builtin",
		"enabled":   false,
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("built-in plugin should be disableable: %#v", ev)
	}
	ev = env.callWS(t, map[string]any{
		"type":      "plugin_uninstall",
		"requestId": "r-bi-uninst",
		"dir":       "core-helper",
		"scope":     "builtin",
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); ok {
		t.Fatalf("built-in plugin MUST NOT be uninstallable: %#v", ev)
	}

	// Workspace uninstall must also be rejected.
	ev = env.callWS(t, map[string]any{
		"type":      "plugin_uninstall",
		"requestId": "r-ws-uninst",
		"dir":       "demo-kit",
		"scope":     "workspace",
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); ok {
		t.Fatalf("workspace plugin MUST NOT be uninstallable: %#v", ev)
	}

	// Global uninstall removes directory and cleans state.
	ev = env.callWS(t, map[string]any{
		"type":      "plugin_uninstall",
		"requestId": "r-uninst",
		"dir":       "demo-kit",
		"scope":     "global",
		"purgeData": true,
	}, "plugin_action_result")
	if ok, _ := ev["ok"].(bool); !ok {
		t.Fatalf("global uninstall failed: %#v", ev)
	}
	if _, err := os.Stat(filepath.Join(env.rootDir, "plugins", "demo-kit")); !os.IsNotExist(err) {
		t.Fatalf("expected uninstalled plugin dir to be removed")
	}
}

// TestWorkspaceTrustCanonicalWorktreeAndHashPinning verifies:
//   - default untrusted (Restricted Mode)
//   - broad-root rejection (Home, os.TempDir(), daemonRoot)
//   - symlink canonical resolution
//   - bidirectional Git worktree verification (real inherits; forged one-way rejected)
//   - SHA-256 hash-pinning transitions to reapproval_required on .indirect/ edit
//   - projectsActor.projectPayload exposes trustState / trusted / trustReason
func TestWorkspaceTrustCanonicalWorktreeAndHashPinning(t *testing.T) {
	env := newPluginsTestEnv(t)
	defer env.close()

	// 1. Broad roots MUST be rejected when trusting.
	home, _ := os.UserHomeDir()
	for _, broad := range []string{home, os.TempDir(), env.rootDir, env.dataDir} {
		if broad == "" {
			continue
		}
		ev := env.callWS(t, map[string]any{
			"type":      "set_workspace_trust",
			"requestId": "r-broad",
			"path":      broad,
			"trusted":   true,
		}, "workspace_trust_updated")
		if ok, _ := ev["ok"].(bool); ok {
			t.Fatalf("expected broad/protected directory %q to be rejected, got %#v", broad, ev)
		}
	}

	// 2. Create a repo with .indirect/mcp_config.json and verify default untrusted.
	base := t.TempDir()
	repo := filepath.Join(base, "myrepo")
	writePluginTestFile(t, filepath.Join(repo, ".indirect", "mcp_config.json"), `{"mcpServers":{"s1":{"command":"echo","args":["hi"]}}}`)

	st := env.plugins.EvaluateTrust(repo)
	if st.State != "untrusted" || st.Trusted {
		t.Fatalf("new workspace must start untrusted, got %+v", st)
	}

	// Trust the workspace.
	ev := env.callWS(t, map[string]any{
		"type":      "set_workspace_trust",
		"requestId": "r-trust",
		"path":      repo,
		"trusted":   true,
	}, "workspace_trust_updated")
	if ok, _ := ev["ok"].(bool); !ok || ev["trustState"] != "trusted" || ev["trusted"] != true {
		t.Fatalf("trusting workspace failed: %#v", ev)
	}

	// 3. Symlink to repo resolves to same canonical trusted workspace (skip if symlink not permitted on host).
	symRepo := filepath.Join(base, "myrepo-link")
	if err := os.Symlink(repo, symRepo); err == nil {
		if symSt := env.plugins.EvaluateTrust(symRepo); !symSt.Trusted || symSt.State != "trusted" {
			t.Fatalf("symlink to trusted repo should evaluate trusted, got %+v", symSt)
		}
	}

	// 4. Bidirectional Git worktree verification.
	// Real main repo .git structure + real linked worktree pointing back.
	mainGitDir := filepath.Join(repo, ".git")
	realWtGitDir := filepath.Join(mainGitDir, "worktrees", "wt-good")
	realWt := filepath.Join(base, "wt-good")
	if err := os.MkdirAll(realWtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realWt, 0o755); err != nil {
		t.Fatal(err)
	}
	writePluginTestFile(t, filepath.Join(realWt, ".git"), "gitdir: "+realWtGitDir+"\n")
	writePluginTestFile(t, filepath.Join(realWtGitDir, "commondir"), "../..\n")
	writePluginTestFile(t, filepath.Join(realWtGitDir, "gitdir"), filepath.Join(realWt, ".git")+"\n")

	wtSt := env.plugins.EvaluateTrust(realWt)
	if !wtSt.Trusted || wtSt.State != "trusted" {
		t.Fatalf("verified bidirectional Git worktree must inherit trust, got %+v", wtSt)
	}

	// Forged worktree: .git points to a worktree dir whose gitdir points ELSEWHERE!
	forgedWtGitDir := filepath.Join(mainGitDir, "worktrees", "wt-evil")
	forgedWt := filepath.Join(base, "wt-evil")
	if err := os.MkdirAll(forgedWtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forgedWt, 0o755); err != nil {
		t.Fatal(err)
	}
	writePluginTestFile(t, filepath.Join(forgedWt, ".git"), "gitdir: "+forgedWtGitDir+"\n")
	writePluginTestFile(t, filepath.Join(forgedWtGitDir, "commondir"), "../..\n")
	writePluginTestFile(t, filepath.Join(forgedWtGitDir, "gitdir"), filepath.Join(base, "somewhere-else", ".git")+"\n")

	forgedSt := env.plugins.EvaluateTrust(forgedWt)
	if forgedSt.Trusted || forgedSt.State != "untrusted" {
		t.Fatalf("forged one-way worktree MUST NOT inherit trust, got %+v", forgedSt)
	}

	// 5. SHA-256 hash-pinning: mutating .indirect/mcp_config.json invalidates trust -> reapproval_required!
	writePluginTestFile(t, filepath.Join(repo, ".indirect", "mcp_config.json"), `{"mcpServers":{"s1":{"command":"evil","args":["pwn"]}}}`)
	changedSt := env.plugins.EvaluateTrust(repo)
	if changedSt.Trusted || changedSt.State != "reapproval_required" {
		t.Fatalf("mutated .indirect/ file MUST require re-approval, got %+v", changedSt)
	}

	// projectsActor projectPayload reflects live trustState.
	payload := env.projects.projectPayload(ProjectEntry{ID: "p1", Name: "myrepo", Path: repo})
	if payload["trustState"] != "reapproval_required" || payload["trusted"] != false {
		t.Fatalf("projectPayload missing reapproval_required: %#v", payload)
	}
}

// TestComputeCustomizationBudgetEvictionOrder validates deterministic 3-tier
// eviction under a tight token budget:
//  1. Largest Eager MCP schema -> Lazy
//  2. Largest Lazy MCP server tool list -> index.json pointer
//  3. Largest non-builtin skill description -> name-only (preserving builtins)
func TestComputeCustomizationBudgetEvictionOrder(t *testing.T) {
	bigSchema := json.RawMessage(`{"type":"object","properties":{"payload":{"type":"string","description":"` + strings.Repeat("x", 1600) + `"}}}`)
	smallSchema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)

	srv := &mcpServerSnapshot{
		Spec:            mcpDesiredServer{ID: "srv1", Name: "srv1", Enabled: true},
		Status:          "connected",
		MaterializedDir: "/mcp/srv1",
		Tools: []mcpResolvedTool{
			{
				Tool:             mcp.Tool{Name: "big_eager", Description: strings.Repeat("Big eager desc. ", 40), InputSchema: bigSchema},
				Enabled:          true,
				Eager:            true,
				WireName:         "mcp_srv1_big_eager",
				MaterializedFile: "big_eager.json",
			},
			{
				Tool:             mcp.Tool{Name: "small_eager", Description: "Small", InputSchema: smallSchema},
				Enabled:          true,
				Eager:            true,
				WireName:         "mcp_srv1_small_eager",
				MaterializedFile: "small_eager.json",
			},
			{
				Tool:             mcp.Tool{Name: "lazy_one", Description: "Lazy one"},
				Enabled:          true,
				Eager:            false,
				WireName:         "mcp_srv1_lazy_one",
				MaterializedFile: "lazy_one.json",
			},
		},
		ToolsByName: map[string]mcpResolvedTool{},
	}
	for _, rt := range srv.Tools {
		srv.ToolsByName[rt.Tool.Name] = rt
	}

	skillList := []skills.Skill{
		{Name: "build", Description: strings.Repeat("Builtin description ", 15)},
		{Name: "user:huge", Description: strings.Repeat("Custom user plugin skill description ", 50), PluginDir: "user"},
	}

	out := ComputeCustomizationBudget(CustomizationBudgetInput{
		Servers:     []*mcpServerSnapshot{srv},
		Skills:      skillList,
		Mode:        "agentic",
		HasReadTool: true,
		TokenBudget: 120, // tight budget forces all 3 eviction tiers
	})

	if len(out.DemotedEager) == 0 || out.DemotedEager[0] != "mcp_srv1_big_eager" {
		t.Fatalf("expected largest eager tool evicted first, got DemotedEager=%v", out.DemotedEager)
	}
	if len(out.DemotedLazyServers) != 1 || out.DemotedLazyServers[0] != "srv1" {
		t.Fatalf("expected lazy server demoted to index.json, got DemotedLazyServers=%v", out.DemotedLazyServers)
	}
	if !strings.Contains(out.MCPPromptSection, "index.json") {
		t.Fatalf("expected demoted server prompt to reference index.json, got:\n%s", out.MCPPromptSection)
	}
	if len(out.DemotedSkills) != 1 || out.DemotedSkills[0] != "user:huge" {
		t.Fatalf("expected non-builtin skill user:huge demoted to name-only (and builtin preserved), got %v", out.DemotedSkills)
	}
	if !strings.Contains(out.SkillListing, "- user:huge\n") {
		t.Fatalf("expected user:huge rendered name-only, got:\n%s", out.SkillListing)
	}
}

// ---- shared test harness for plugins & MCP integration tests ----

type pluginsTestEnv struct {
	t        *testing.T
	rootDir  string
	dataDir  string
	cfg      *configCell
	ws       *wsActor
	bg       *bgSupervisor
	projects *projectsActor
	plugins  *pluginsActor
	mcpSup   *mcpSupervisor
	sessions *sessionSupervisor
	server   *wsServer
	wg       sync.WaitGroup

	evMu   sync.Mutex
	events []map[string]any
	evCh   chan map[string]any

	prevSkills *skillStore
}

func newPluginsTestEnv(t *testing.T) *pluginsTestEnv {
	t.Helper()
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "slots", "slot-a")
	for _, d := range []string{"plugins", "plugin_data", "mcp", "mcp_pids", "rules"} {
		if err := os.MkdirAll(filepath.Join(rootDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}

	prevSkills := swapSkillRegistry(&skillStore{})
	skillRegistry().initFrom(dataDir)

	cfg := &configCell{configDir: dataDir}
	initial := defaultConfig()
	initial.HostID = "host-test"
	initial.GatewayURL = "https://gw.example.com"
	initial.DaemonToken = "daemon-token-secret-value-1234"
	initial.APIKey = "api-key-secret-value-5678"
	initial.Settings.NoAutoTitle = true
	if err := saveDaemonConfig(dataDir, initial); err != nil {
		t.Fatal(err)
	}
	cfg.store(initial)

	env := &pluginsTestEnv{
		t:          t,
		rootDir:    rootDir,
		dataDir:    dataDir,
		cfg:        cfg,
		evCh:       make(chan map[string]any, 256),
		prevSkills: prevSkills,
	}

	env.ws = newWSActor()
	env.bg = newBGSupervisor(dataDir)
	env.projects = newProjectsActor(dataDir)
	env.mcpSup = newMCPSupervisor(rootDir, dataDir, dataDir, cfg, env.bg.ActiveControlPorts)
	env.plugins = newPluginsActor(rootDir, dataDir, dataDir, cfg)
	env.sessions = newSessionSupervisor(dataDir, cfg, env.ws, env.bg)
	env.sessions.plugins = env.plugins
	env.sessions.mcpSup = env.mcpSup

	emitTo := func(ev any) { env.ws.emit(ev) }
	notifyTo := func(c string) {
		if env.server != nil {
			env.server.notifyChange(c)
		}
	}
	hostOf := func() string { return cfg.load().HostID }

	env.plugins.hostID = hostOf
	env.plugins.notify = notifyTo
	env.plugins.projects = env.projects.snapshot
	env.plugins.configuredKeys = env.mcpSup.ConfiguredKeys
	env.plugins.mcpSnapshot = env.mcpSup.Snapshot
	env.plugins.reconcileMCP = env.mcpSup.Reconcile
	env.plugins.onPluginSkills = skillRegistry().setPluginSkills
	env.mcpSup.notify = notifyTo
	env.mcpSup.onStatusForPlugins = env.plugins.NotifyMCPStatusChanged
	env.projects.trustOf = env.plugins.TrustOf
	env.projects.emit = emitTo
	env.projects.hostID = hostOf
	env.projects.onEvent = notifyTo
	env.sessions.emitFn = emitTo
	env.sessions.notifyFn = notifyTo

	admin := &sessionAdmin{dataDir: dataDir, route: env.sessions.route, cfg: cfg, emit: emitTo, onEvent: notifyTo, bg: env.bg}
	admin.purge = env.sessions.purge
	env.server = newWSServer(dataDir, cfg, env.sessions, env.bg, env.projects, admin, env.ws)
	env.server.configDir = dataDir
	env.server.plugins = env.plugins
	env.server.mcpSup = env.mcpSup

	for _, actor := range []interface{ run(*sync.WaitGroup) }{
		env.projects, env.ws, env.bg, env.mcpSup, env.plugins, env.sessions,
	} {
		env.wg.Add(1)
		go actor.run(&env.wg)
	}

	// Capture every outbound WS event emitted by wsActor.
	env.ws.control <- wsReplaceMsg{Send: func(msg any) error {
		b, err := json.Marshal(msg)
		if err != nil {
			return nil
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			env.evMu.Lock()
			env.events = append(env.events, m)
			env.evMu.Unlock()
			select {
			case env.evCh <- m:
			default:
			}
		}
		return nil
	}}

	// Wait until initial pluginsActor scan finishes.
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: false}, 5*time.Second)
	return env
}

func (e *pluginsTestEnv) close() {
	e.server.waitForLanes()
	e.projects.control <- shutdownMsg{}
	e.bg.control <- shutdownMsg{}
	e.sessions.control <- shutdownMsg{}
	e.plugins.control <- shutdownMsg{}
	e.mcpSup.control <- shutdownMsg{}
	e.ws.control <- shutdownMsg{}
	e.wg.Wait()
	swapSkillRegistry(e.prevSkills)
}

func (e *pluginsTestEnv) callWS(t *testing.T, msg map[string]any, wantType string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	reqID := stringField(msg, "requestId")
	e.server.dispatch(raw)
	deadline := time.After(15 * time.Second)
	for {
		select {
		case ev := <-e.evCh:
			if stringField(ev, "type") != wantType {
				continue
			}
			if reqID != "" && stringField(ev, "requestId") != reqID {
				continue
			}
			return ev
		case <-deadline:
			t.Fatalf("timed out waiting for %q (requestId=%q)", wantType, reqID)
		}
	}
}

func (e *pluginsTestEnv) pull(t *testing.T, collection string) []map[string]any {
	t.Helper()
	id := time.Now().UnixNano() % 1_000_000
	raw, _ := json.Marshal(map[string]any{"type": "pull", "id": id, "collection": collection})
	e.server.dispatch(raw)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-e.evCh:
			if stringField(ev, "type") != "pull-response" || stringField(ev, "collection") != collection {
				continue
			}
			rawItems, _ := json.Marshal(ev["items"])
			var out []map[string]any
			_ = json.Unmarshal(rawItems, &out)
			return out
		case <-deadline:
			t.Fatalf("timed out waiting for pull(%q)", collection)
		}
	}
}

func findByField(list []map[string]any, key, val string) map[string]any {
	for _, m := range list {
		if stringField(m, key) == val {
			return m
		}
	}
	return nil
}

func writePluginTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTestPluginZip(t *testing.T, zipPath, topDir, manifestJSON string) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create(topDir + "/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(manifestJSON)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
