package plugins

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestParseMCPConfigDefaultEagerAndFalseOverride(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		"mcpServers": {
			"demo": {
				"command": "node",
				"args": ["server.js"],
				"defaultEager": true,
				"tools": {
					"slow_tool": { "eager": false, "background": "always" },
					"bg_only": { "background": "always" }
				}
			}
		}
	}`)
	cfg, findings := ParseMCPConfig(raw, "mcp_config.json", false)
	if HasErrorFindings(findings) || cfg == nil {
		t.Fatalf("unexpected parse errors: %+v", findings)
	}
	for _, f := range findings {
		if f.Code == "unknown_key" {
			t.Fatalf("defaultEager must not emit unknown_key warning: %+v", f)
		}
	}
	srv := cfg.MCPServers["demo"]
	if !srv.DefaultEager {
		t.Fatalf("expected DefaultEager=true")
	}
	if srv.Tools["slow_tool"].IsEager(srv.DefaultEager) {
		t.Fatalf("expected explicit eager:false override to win over defaultEager:true")
	}
	if !srv.Tools["bg_only"].IsEager(srv.DefaultEager) {
		t.Fatalf("expected tool without eager override to inherit defaultEager:true")
	}
	if !srv.Tools["unknown_tool"].IsEager(srv.DefaultEager) {
		t.Fatalf("expected unlisted tool to inherit defaultEager:true")
	}

	// JSON round-trip must preserve explicit eager:false.
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg2, f2 := ParseMCPConfig(b, "mcp_config.json", false)
	if HasErrorFindings(f2) || cfg2 == nil {
		t.Fatalf("round-trip parse failed: %+v", f2)
	}
	if cfg2.MCPServers["demo"].Tools["slow_tool"].IsEager(cfg2.MCPServers["demo"].DefaultEager) {
		t.Fatalf("explicit eager:false lost on JSON round-trip")
	}
}

func makeMinimalPluginDir(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := `{"name":"` + name + `","version":"1.0.0","description":"test"}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func makeMinimalPluginZip(t *testing.T, name string) string {
	t.Helper()
	zipPath := filepath.Join(t.TempDir(), name+".zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`{"name":"` + name + `","version":"1.0.0","description":"zip test"}`))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return zipPath
}

func TestInstallDryRunZeroDiskArtifacts(t *testing.T) {
	t.Parallel()
	src := makeMinimalPluginDir(t, "dry-plug")
	zipFile := makeMinimalPluginZip(t, "dry-zip")

	nonExistentRoot := filepath.Join(t.TempDir(), ".indirect", "plugins")

	// Local copy dry-run must leave nonExistentRoot completely absent.
	res, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: nonExistentRoot,
		Mode:       "copy",
		DryRun:     true,
	})
	if err != nil || res == nil || res.Dir != "dry-plug" {
		t.Fatalf("InstallLocal dryRun failed: res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Dir(nonExistentRoot)); !os.IsNotExist(statErr) {
		t.Fatalf("dryRun created .indirect directory on disk: statErr=%v", statErr)
	}

	// Local link dry-run must also leave zero artifacts.
	res, err = InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: nonExistentRoot,
		Mode:       "link",
		DryRun:     true,
	})
	if err != nil || res == nil || res.Dir != "dry-plug" {
		t.Fatalf("InstallLocal link dryRun failed: res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Dir(nonExistentRoot)); !os.IsNotExist(statErr) {
		t.Fatalf("link dryRun created .indirect directory on disk: statErr=%v", statErr)
	}

	// Archive dry-run must also leave zero artifacts.
	res, err = InstallArchive(context.Background(), zipFile, InstallOptions{
		PluginsDir: nonExistentRoot,
		DryRun:     true,
	})
	if err != nil || res == nil || res.Dir != "dry-zip" {
		t.Fatalf("InstallArchive dryRun failed: res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Dir(nonExistentRoot)); !os.IsNotExist(statErr) {
		t.Fatalf("archive dryRun created .indirect directory on disk: statErr=%v", statErr)
	}
}

func TestInstallBeforeCommitHookInvokedWithDerivedDir(t *testing.T) {
	t.Parallel()
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	zipFile := makeMinimalPluginZip(t, "upgrade-me")

	// Initial install.
	if _, err := InstallArchive(context.Background(), zipFile, InstallOptions{
		PluginsDir: pluginsDir,
	}); err != nil {
		t.Fatalf("initial archive install failed: %v", err)
	}

	// Overwrite with empty Dir must invoke BeforeCommit with derived "upgrade-me".
	calledWith := ""
	res, err := InstallArchive(context.Background(), zipFile, InstallOptions{
		PluginsDir: pluginsDir,
		Overwrite:  true,
		BeforeCommit: func(targetDir string) {
			calledWith = targetDir
		},
	})
	if err != nil || !res.Replaced {
		t.Fatalf("overwrite archive install failed: res=%+v err=%v", res, err)
	}
	if calledWith != "upgrade-me" {
		t.Fatalf("BeforeCommit got %q, want %q", calledWith, "upgrade-me")
	}
}

func TestInstallLocalLinkWorksOnCurrentPlatform(t *testing.T) {
	t.Parallel()
	src := makeMinimalPluginDir(t, "linked-plug")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")

	res, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: pluginsDir,
		Mode:       "link",
	})
	if err != nil {
		t.Fatalf("InstallLocal mode=link failed: %v", err)
	}
	if res.Dir != "linked-plug" {
		t.Fatalf("got dir %q, want linked-plug", res.Dir)
	}
	if res.Plugin == nil || res.Plugin.HasErrors() {
		t.Fatalf("InstallLocal returned plugin with errors: %+v", res.Plugin)
	}
	if res.Plugin.Manifest.Version != "1.0.0" || res.Plugin.Digest == "" {
		t.Fatalf("InstallLocal failed to load manifest/digest through link: version=%q digest=%q findings=%+v",
			res.Plugin.Manifest.Version, res.Plugin.Digest, res.Plugin.Findings)
	}

	loaded, findings := LoadDir(pluginsDir, ScopeGlobal)
	if HasErrorFindings(findings) || len(loaded) != 1 {
		t.Fatalf("LoadDir failed to load linked plugin: loaded=%d findings=%+v", len(loaded), findings)
	}
	if loaded[0].HasErrors() {
		t.Fatalf("linked plugin has load errors: %+v", loaded[0].Findings)
	}
	if loaded[0].EffectiveName() != "linked-plug" || loaded[0].Manifest.Version != "1.0.0" || loaded[0].Digest == "" {
		t.Fatalf("linked plugin metadata incomplete: name=%q version=%q digest=%q",
			loaded[0].EffectiveName(), loaded[0].Manifest.Version, loaded[0].Digest)
	}

	// Overwrite linked plugin and confirm source directory files are never touched by backup cleanup.
	res2, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: pluginsDir,
		Mode:       "link",
		Overwrite:  true,
	})
	if err != nil || !res2.Replaced || res2.Plugin == nil || res2.Plugin.HasErrors() {
		t.Fatalf("overwrite linked plugin failed: res=%+v err=%v", res2, err)
	}
	if _, statErr := os.Stat(filepath.Join(src, "plugin.json")); statErr != nil {
		t.Fatalf("source plugin.json was damaged after link overwrite: %v", statErr)
	}
}

func TestWorkspaceEscapingLinkOrJunctionRejected(t *testing.T) {
	t.Parallel()
	outside := makeMinimalPluginDir(t, "evil-outside")
	ws := t.TempDir()
	wsPlugins := filepath.Join(ws, ".indirect", "plugins")
	if err := os.MkdirAll(wsPlugins, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(wsPlugins, "evil-outside")
	if err := createPluginLink(outside, linkPath); err != nil {
		t.Fatalf("createPluginLink failed: %v", err)
	}
	defer os.Remove(linkPath)

	loaded, findings := LoadWorkspaceDir(ws)
	if len(loaded) != 0 {
		t.Fatalf("escaping workspace link/junction must not be loaded, got %d plugins", len(loaded))
	}
	foundEscape := false
	for _, f := range findings {
		if f.Code == "symlink_escape" {
			foundEscape = true
			break
		}
	}
	if !foundEscape {
		t.Fatalf("expected symlink_escape finding for escaping workspace link/junction, got %+v", findings)
	}
}
