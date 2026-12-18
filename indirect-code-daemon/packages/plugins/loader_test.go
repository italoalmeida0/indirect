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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

	// Dangerous SVGs (DOCTYPE, ENTITY, ProcInst, active elements, obfuscated URIs, external refs, oversized)
	badSVGs := map[string][]byte{
		"doctype.svg":   []byte(`<!DOCTYPE svg [<!ENTITY x "a">]><svg/>`),
		"procinst.svg":  []byte(`<?xml version="1.0"?><?xml-stylesheet type="text/xsl" href="https://evil.example/x.xsl"?><svg xmlns="http://www.w3.org/2000/svg"/>`),
		"script.svg":    []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"onload.svg":    []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`),
		"animate.svg":   []byte(`<svg xmlns="http://www.w3.org/2000/svg"><animate attributeName="href" values="a;javascript:alert(1)"/></svg>`),
		"set.svg":       []byte(`<svg xmlns="http://www.w3.org/2000/svg"><set attributeName="onbegin" to="alert(1)"/></svg>`),
		"iframe.svg":    []byte(`<svg xmlns="http://www.w3.org/2000/svg"><iframe src="https://evil.example"/></svg>`),
		"embed.svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"><embed src="https://evil.example/x"/></svg>`),
		"object.svg":    []byte(`<svg xmlns="http://www.w3.org/2000/svg"><object data="https://evil.example/x"/></svg>`),
		"styletag.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><style>@import url(https://evil.example/a.css);</style></svg>`),
		"obfjs.svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"><a href="java&#x09;script:alert(1)"/></svg>`),
		"semidata.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><a href="foo;data:text/html,hi"/></svg>`),
		"exthref.svg":   []byte(`<svg xmlns="http://www.w3.org/2000/svg"><image href="https://evil.example/track.png"/></svg>`),
		"xlinkext.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><use xlink:href="//evil.example/a.svg#x"/></svg>`),
		"styleurl.svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect style="fill:url(https://evil.example/a)"/></svg>`),
		"extcssurl.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect fill="url(https://evil.example/a)"/></svg>`),
		"nonroot.svg":   []byte(`<html><body>hi</body></html>`),
		"big.svg":       []byte(`<svg>` + strings.Repeat("a", MaxLogoSVGBytes) + `</svg>`),
	}
	for name, body := range badSVGs {
		if err := os.WriteFile(filepath.Join(assets, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadLogo(root, "assets/"+name); err == nil {
			t.Fatalf("expected dangerous SVG %s to be rejected", name)
		}
	}

	// Valid SVG with <?xml?> declaration and internal fragment fill="url(#grad)" is allowed.
	gradSVG := []byte(`<?xml version="1.0" encoding="UTF-8"?><svg xmlns="http://www.w3.org/2000/svg"><defs><linearGradient id="grad"/></defs><rect fill="url(#grad)"/></svg>`)
	if err := os.WriteFile(filepath.Join(assets, "grad.svg"), gradSVG, 0o644); err != nil {
		t.Fatal(err)
	}
	if mime, _, err := LoadLogo(root, "assets/grad.svg"); err != nil || mime != "image/svg+xml" {
		t.Fatalf("expected valid gradient SVG to pass, got mime=%q err=%v", mime, err)
	}

	// Traversal rejected
	if _, _, err := LoadLogo(root, "../outside.png"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
}

func TestLoadWorkspaceDirAndSymlinkEscape(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	outside := t.TempDir()
	createSamplePlugin(t, outside, "outside-leak")
	createSamplePlugin(t, filepath.Join(ws, ".indirect", "plugins", "good"), "good-ws")

	// Valid workspace plugin loads cleanly
	loaded, dirFinds := LoadWorkspaceDir(ws)
	if len(dirFinds) != 0 || len(loaded) != 1 || loaded[0].Scope != ScopeWorkspace || loaded[0].EffectiveName() != "good-ws" {
		t.Fatalf("LoadWorkspaceDir valid: loaded=%+v finds=%+v", loaded, dirFinds)
	}

	// Escaping symlink inside .indirect/plugins/ must be rejected before calling LoadPlugin
	escapeLink := filepath.Join(ws, ".indirect", "plugins", "leak")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}
	loaded2, dirFinds2 := LoadWorkspaceDir(ws)
	if len(loaded2) != 1 {
		t.Fatalf("escaping symlink must not be loaded as plugin, got %d plugins", len(loaded2))
	}
	sawEscape := false
	for _, f := range dirFinds2 {
		if f.Severity == SeverityError && f.Code == "symlink_escape" && f.File == "leak" {
			sawEscape = true
		}
	}
	if !sawEscape {
		t.Fatalf("expected symlink_escape Error finding for workspace plugin symlink, got %+v", dirFinds2)
	}
}

func TestValidateDirCapsRuleFileSize(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	createSamplePlugin(t, root, "rule-cap")

	// 30 KB (> 24 KB warn, < 1 MiB hard cap) -> warning only, no error
	if err := os.WriteFile(filepath.Join(root, "rules", "AGENTS.md"), bytes.Repeat([]byte("a"), 30_000), 0o644); err != nil {
		t.Fatal(err)
	}
	_, findings := ValidateDir(root, true)
	if HasErrorFindings(findings) {
		t.Fatalf("30 KB rule file should warn, not error: %+v", findings)
	}
	sawWarn := false
	for _, f := range findings {
		if f.Severity == SeverityWarning && f.Code == "rule_file_truncated" {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected rule_file_truncated warning, got %+v", findings)
	}

	// > 1 MiB -> Error finding (bounded read prevents OOM)
	if err := os.WriteFile(filepath.Join(root, "rules", "AGENTS.md"), bytes.Repeat([]byte("b"), maxValidateRuleFileBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	_, findings2 := ValidateDir(root, true)
	if !HasErrorFindings(findings2) {
		t.Fatalf("expected oversized (>1 MiB) rule file to produce an Error finding, got %+v", findings2)
	}
}

func TestLoadReadmeCap(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	root := t.TempDir()
	createSamplePlugin(t, root, "valid-demo")
	p, findings := ValidateDir(root, true)
	if p == nil || HasErrorFindings(findings) {
		t.Fatalf("expected clean validation, got %+v", findings)
	}
}
