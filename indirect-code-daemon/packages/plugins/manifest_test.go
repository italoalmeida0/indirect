package plugins

import (
	"strings"
	"testing"
)

func TestParseManifestStrictAndFlexible(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		// JSONC manifest
		"name": "github-tools",
		"displayName": "GitHub Tools",
		"description": "Manage issues and PRs",
		"version": "1.2.3",
		"disabled": false,
		"logo": "assets/logo.svg",
		"suggestedPrompts": ["Prompt 1", "Prompt 2", "Prompt 3", "Prompt 4"],
		"author": { "name": "Indirect", "email": "dev@example.com", "url": "https://example.com" },
		"homepage": "https://example.com/github-tools",
		"repository": "https://github.com/example/github-tools",
		"license": "MIT",
		"keywords": ["git", "github", "git"],
		"futureField": 123,
	}`)

	m, findings := ParseManifest(raw, "gh-dir", true)
	if HasErrorFindings(findings) {
		t.Fatalf("unexpected error findings: %+v", findings)
	}
	if m.Name != "github-tools" || m.DisplayName != "GitHub Tools" || m.Version != "1.2.3" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if len(m.SuggestedPrompts) != 3 {
		t.Fatalf("suggestedPrompts len = %d, want 3 (capped)", len(m.SuggestedPrompts))
	}
	if m.Author == nil || m.Author.Name != "Indirect" || m.Author.Email != "dev@example.com" {
		t.Fatalf("unexpected author: %+v", m.Author)
	}
	if m.Repository == nil || m.Repository.URL != "https://github.com/example/github-tools" {
		t.Fatalf("unexpected repository: %+v", m.Repository)
	}
	if len(m.Keywords) != 2 {
		t.Fatalf("keywords deduplication failed: %+v", m.Keywords)
	}
	// Should have warnings for unknown key and >3 suggestedPrompts
	var sawUnknown, sawPrompts bool
	for _, f := range findings {
		if f.Severity == SeverityWarning && f.Code == "unknown_key" {
			sawUnknown = true
		}
		if f.Severity == SeverityWarning && f.Code == "too_many_suggested_prompts" {
			sawPrompts = true
		}
	}
	if !sawUnknown || !sawPrompts {
		t.Fatalf("expected unknown_key and too_many_suggested_prompts warnings, got %+v", findings)
	}
}

func TestParseManifestWrongTypesFailLoad(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
	}{
		{"disabled string", `{"name":"demo","disabled":"true"}`},
		{"name number", `{"name":123}`},
		{"invalid kebab name", `{"name":"Bad_Name"}`},
		{"suggestedPrompts non-array", `{"name":"demo","suggestedPrompts":"hi"}`},
		{"suggestedPrompts int elem", `{"name":"demo","suggestedPrompts":[1]}`},
		{"author bad type", `{"name":"demo","author":42}`},
		{"repository empty obj", `{"name":"demo","repository":{"type":"git"}}`},
		{"null value", `{"name":"demo","description":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, findings := ParseManifest([]byte(tc.raw), "demo", false)
			if !HasErrorFindings(findings) {
				t.Fatalf("expected error finding for %s, got %+v", tc.name, findings)
			}
		})
	}
}

func TestParseManifestLogoRejection(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"https://evil.example/logo.png",
		"data:image/png;base64,AAAA",
		"../outside.png",
		"/etc/passwd.png",
		"assets/logo.exe",
	} {
		raw := `{"name":"demo","logo":"` + bad + `"}`
		m, findings := ParseManifest([]byte(raw), "demo", false)
		if m.Logo != "" {
			t.Fatalf("expected bad logo %q to be cleared, got %q", bad, m.Logo)
		}
		if len(findings) == 0 {
			t.Fatalf("expected warning for bad logo %q", bad)
		}
	}
}

func TestParseMCPConfigValidation(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		"mcpServers": {
			"local": {
				"command": "node",
				"args": ["${PLUGIN_ROOT}/dist/server.js", "--data=${PLUGIN_DATA}"],
				"env": {
					"API_KEY": "${API_KEY}",
					"AMBIENT": "${HOME}"
				},
				"variables": [
					{ "name": "API_KEY", "title": "API Key" }
				],
				"tools": {
					"search": { "eager": true, "background": "always" }
				}
			},
			"remote": {
				"serverUrl": "https://mcp.example.com/mcp",
				"headers": { "X-Api-Key": "${REMOTE_TOKEN}" },
				"variables": [
					{ "name": "REMOTE_TOKEN", "secret": true }
				],
				"oauth": { "clientId": "cid", "scopes": ["read"] }
			},
			"legacy": {
				"sseUrl": "https://legacy.example.com/sse"
			},
			"ambiguous": {
				"command": "npx",
				"serverUrl": "https://both.example.com"
			}
		}
	}`)

	cfg, findings := ParseMCPConfig(raw, "mcp_config.json", true)
	if cfg == nil {
		t.Fatal("expected non-nil cfg")
	}
	if _, ok := cfg.MCPServers["local"]; !ok {
		t.Fatal("expected valid local server to be kept")
	}
	if cfg.MCPServers["local"].Transport() != "stdio" {
		t.Fatalf("local transport = %q, want stdio", cfg.MCPServers["local"].Transport())
	}
	if cfg.MCPServers["remote"].Transport() != "streamable-http" {
		t.Fatalf("remote transport = %q, want streamable-http", cfg.MCPServers["remote"].Transport())
	}
	if _, ok := cfg.MCPServers["legacy"]; ok {
		t.Fatal("legacy sseUrl server should be rejected")
	}
	if _, ok := cfg.MCPServers["ambiguous"]; ok {
		t.Fatal("ambiguous server should be rejected")
	}

	var sawLegacy, sawAmbiguous, sawUndeclared bool
	for _, f := range findings {
		switch f.Code {
		case "legacy_sse_unsupported":
			if f.Severity == SeverityError && strings.Contains(f.Message, "mcp-remote") {
				sawLegacy = true
			}
		case "ambiguous_transport":
			if f.Severity == SeverityError {
				sawAmbiguous = true
			}
		case "undeclared_variable":
			if f.Severity == SeverityWarning && strings.Contains(f.Message, "${HOME}") {
				sawUndeclared = true
			}
		}
	}
	if !sawLegacy || !sawAmbiguous || !sawUndeclared {
		t.Fatalf("missing expected findings: legacy=%v ambiguous=%v undeclared=%v all=%+v", sawLegacy, sawAmbiguous, sawUndeclared, findings)
	}
}

func TestParseHooksSummary(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		"security": {
			"enabled": true,
			"SessionStart": [
				{ "type": "command", "command": "echo start", "timeout": 10 }
			],
			"PreToolUse": [
				{
					"matcher": "bash",
					"hooks": [
						{ "type": "command", "command": "node check.js" }
					]
				}
			]
		},
		"muted": {
			"enabled": false,
			"Stop": [
				{ "type": "command", "command": "echo bye" }
			]
		}
	}`)
	hs, findings := ParseHooksSummary(raw, "hooks.json")
	if HasErrorFindings(findings) {
		t.Fatalf("unexpected hook errors: %+v", findings)
	}
	if hs == nil || hs.Groups != 2 || hs.HandlerCount != 3 || len(hs.SHA256) != 64 {
		t.Fatalf("unexpected HooksSummary: %+v", hs)
	}
	if !hs.Disabled["muted"] || hs.Events["PreToolUse"] != 1 || hs.Events["SessionStart"] != 1 {
		t.Fatalf("unexpected hook breakdown: %+v", hs)
	}
}
