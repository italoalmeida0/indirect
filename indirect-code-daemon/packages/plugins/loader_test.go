package plugins

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var minimalValidPNG = []byte{
	0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
}

func createSamplePlugin(t *testing.T, root, name string) {
	t.Helper()
	mustWrite := func(rel string, data []byte) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("plugin.json", []byte(`{
		"name": "`+name+`",
		"displayName": "Demo Plugin",
		"description": "Demo description",
		"version": "1.0.0"
	}`))
	mustWrite("mcp_config.json", []byte(`{
		"mcpServers": {
			"srv": {
				"command": "node",
				"args": ["${PLUGIN_ROOT}/index.js"],
				"env": { "TOKEN": "${TOKEN}", "PATH_TEST": "${PLUGIN_DATA}" },
				"variables": [{ "name": "TOKEN" }]
			}
		}
	}`))
	mustWrite("skills/helper.js", []byte(`export default { name: "helper", description: "h", body: "hi" };`))
	mustWrite("skills/README.md", []byte(`# ignored non-js`))
	mustWrite("rules/AGENTS.md", []byte(`Always be concise.`))
	mustWrite("hooks.json", []byte(`{"g":{"SessionStart":[{"type":"command","command":"echo hi"}]}}`))
	mustWrite("README.md", []byte(`# Demo README`))
	mustWrite("assets/logo.png", minimalValidPNG)
}

func TestLoadDirAndCollision(t *testing.T) {
	tmp := t.TempDir()
	// Hidden/staging directories must be ignored.
	if err := os.MkdirAll(filepath.Join(tmp, ".staging-123"), 0o755); err != nil {
		t.Fatal(err)
	}
	createSamplePlugin(t, filepath.Join(tmp, "alpha-dir"), "same-name")
	createSamplePlugin(t, filepath.Join(tmp, "beta-dir"), "same-name")

	loaded, dirFinds := LoadDir(tmp, ScopeGlobal)
	if len(dirFinds) != 0 {
		t.Fatalf("unexpected dir findings: %+v", dirFinds)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded = %d, want 2", len(loaded))
	}
	// alpha-dir succeeds, beta-dir collides deterministically
	if loaded[0].Dir != "alpha-dir" || loaded[0].HasErrors() {
		t.Fatalf("first plugin should load cleanly: %+v", loaded[0].Findings)
	}
	if loaded[0].EffectiveName() != "same-name" {
		t.Fatalf("name = %q, want same-name", loaded[0].EffectiveName())
	}
	if len(loaded[0].SkillFiles) != 1 || !strings.HasSuffix(loaded[0].SkillFiles[0], "helper.js") {
		t.Fatalf("expected only .js skill file, got %+v", loaded[0].SkillFiles)
	}
	if len(loaded[0].RuleFiles) != 1 || !loaded[0].HasReadme || !loaded[0].HasLogo || loaded[0].Hooks == nil {
		t.Fatalf("missing discovered components: %+v", loaded[0])
	}
	if loaded[1].Dir != "beta-dir" || !loaded[1].HasErrors() {
		t.Fatalf("second colliding plugin should fail with duplicate_plugin_name: %+v", loaded[1].Findings)
	}
}

func TestExpandServerConfigNeverReadsAmbientOSEnv(t *testing.T) {
	t.Setenv("SECRET_OS_LEAK", "DO_NOT_EXPAND")
	srv := MCPServerConfig{
		Command: "${PLUGIN_ROOT}/bin/srv",
		Args:    []string{"--data", "${PLUGIN_DATA}", "--leak", "${SECRET_OS_LEAK}"},
		Env: map[string]string{
			"TOKEN": "${API_TOKEN}",
			"OS":    "${SECRET_OS_LEAK}",
		},
		Variables: []MCPVariable{{Name: "API_TOKEN"}, {Name: "MISSING_VAR"}},
	}
	expanded, missing := ExpandServerConfig(srv, "/p/root", "/p/data", map[string]string{
		"API_TOKEN": "tok-12345678",
	}, true)

	if expanded.Command != "/p/root/bin/srv" {
		t.Fatalf("command = %q", expanded.Command)
	}
	if expanded.Args[1] != "/p/data" {
		t.Fatalf("PLUGIN_DATA not expanded: %+v", expanded.Args)
	}
	if expanded.Args[3] != "${SECRET_OS_LEAK}" || expanded.Env["OS"] != "${SECRET_OS_LEAK}" {
		t.Fatalf("ambient OS env var leaked into expansion! args=%+v env=%+v", expanded.Args, expanded.Env)
	}
	if expanded.Env["TOKEN"] != "tok-12345678" {
		t.Fatalf("declared variable not expanded: %+v", expanded.Env)
	}
	if len(missing) != 1 || missing[0] != "MISSING_VAR" {
		t.Fatalf("missing = %+v, want [MISSING_VAR]", missing)
	}
}

func TestComputeWorkspaceDigestsAndChanges(t *testing.T) {
	ws := t.TempDir()
	pDir := filepath.Join(ws, ".indirect", "plugins", "demo")
	createSamplePlugin(t, pDir, "demo")
	if err := os.WriteFile(filepath.Join(ws, ".indirect", "mcp_config.json"), []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	d1, err := ComputeWorkspaceDigests(ws)
	if err != nil {
		t.Fatalf("ComputeWorkspaceDigests: %v", err)
	}
	if d1[".indirect/mcp_config.json"] == "" || d1[".indirect/plugins/demo"] == "" {
		t.Fatalf("unexpected digest map: %+v", d1)
	}

	// Mutating a skill inside the plugin changes the digest (catches git pull tampering)
	if err := os.WriteFile(filepath.Join(pDir, "skills", "helper.js"), []byte(`export default { name: "helper", description: "tampered", body: "x" };`), 0o644); err != nil {
		t.Fatal(err)
	}
	d2, err := ComputeWorkspaceDigests(ws)
	if err != nil {
		t.Fatalf("ComputeWorkspaceDigests after edit: %v", err)
	}
	if DigestsEqual(d1, d2) {
		t.Fatal("expected workspace digests to change after skill modification")
	}
}

func TestLoadLogoSecurityAndValidation(t *testing.T) {
	root := t.TempDir()
	assets := filepath.Join(root, "assets")
	if err := os.MkdirAll(assets, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid PNG
	if err := os.WriteFile(filepath.Join(assets, "ok.png"), minimalValidPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	mime, _, err := LoadLogo(root, "assets/ok.png")
	if err != nil || mime != "image/png" {
		t.Fatalf("valid png failed: mime=%q err=%v", mime, err)
	}

	// Spoofed PNG (actually text)
	if err := os.WriteFile(filepath.Join(assets, "fake.png"), []byte("not a png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadLogo(root, "assets/fake.png"); err == nil {
		t.Fatal("expected spoofed PNG to be rejected")
	}

	// Oversized raster (> 256 KiB)
	bigPNG := append(append([]byte{}, minimalValidPNG...), bytes.Repeat([]byte{'A'}, MaxLogoRasterBytes)...)
	if err := os.WriteFile(filepath.Join(assets, "big.png"), bigPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadLogo(root, "assets/big.png"); err == nil {
		t.Fatal("expected oversized PNG to be rejected")
	}

	// Valid SVG
	validSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="6"/></svg>`)
	if err := os.WriteFile(filepath.Join(assets, "ok.svg"), validSVG, 0o644); err != nil {
		t.Fatal(err)
	}
	mime, _, err = LoadLogo(root, "assets/ok.svg")
	if err != nil || mime != "image/svg+xml" {
		t.Fatalf("valid svg failed: mime=%q err=%v", mime, err)
	}

	// Dangerous SVGs (DOCTYPE, ENTITY, script, event handler, oversized)
	badSVGs := map[string][]byte{
		"doctype.svg": []byte(`<!DOCTYPE svg [<!ENTITY x "a">]><svg/>`),
		"script.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"onload.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`),
		"nonroot.svg": []byte(`<html><body>hi</body></html>`),
		"big.svg":     []byte(`<svg>` + strings.Repeat("a", MaxLogoSVGBytes) + `</svg>`),
	}
	for name, body := range badSVGs {
		if err := os.WriteFile(filepath.Join(assets, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadLogo(root, "assets/"+name); err == nil {
			t.Fatalf("expected dangerous SVG %s to be rejected", name)
		}
	}

	// Traversal rejected
	if _, _, err := LoadLogo(root, "../outside.png"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
}

func TestLoadReadmeCap(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("# Hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadReadme(root)
	if err != nil || s != "# Hello" {
		t.Fatalf("LoadReadme = %q, %v", s, err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), bytes.Repeat([]byte("x"), MaxReadmeBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReadme(root); err == nil {
		t.Fatal("expected oversized README to fail")
	}
}

func TestValidateDirStrict(t *testing.T) {
	root := t.TempDir()
	createSamplePlugin(t, root, "valid-demo")
	p, findings := ValidateDir(root, true)
	if p == nil || HasErrorFindings(findings) {
		t.Fatalf("expected clean validation, got %+v", findings)
	}
}
