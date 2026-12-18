package mcp

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestSanitizeMCPName(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$`)

	// Clean names within 64 chars pass through unchanged.
	if got := SanitizeMCPName("github", "list_issues"); got != "mcp_github_list_issues" {
		t.Fatalf("got %q, want mcp_github_list_issues", got)
	}

	// Special characters are sanitized and hashed deterministically.
	a := SanitizeMCPName("my.server/v1", "read query:all")
	b := SanitizeMCPName("my.server/v1", "read query:all")
	c := SanitizeMCPName("my_server_v1", "read_query_all")
	if a != b {
		t.Fatalf("non-deterministic sanitize: %q vs %q", a, b)
	}
	if !re.MatchString(a) {
		t.Fatalf("sanitized name %q violates regex", a)
	}
	if a == c {
		t.Fatalf("lossy sanitized name %q collided with clean name %q", a, c)
	}

	// Names exceeding 64 chars are truncated to <= 64 with deterministic hash suffix.
	longSrv := strings.Repeat("server", 8)
	longTool := strings.Repeat("toolname", 8)
	short1 := SanitizeMCPName(longSrv, longTool+"1")
	short2 := SanitizeMCPName(longSrv, longTool+"2")
	if len(short1) > 64 || len(short2) > 64 {
		t.Fatalf("exceeded 64 chars: %d, %d", len(short1), len(short2))
	}
	if !re.MatchString(short1) || !re.MatchString(short2) {
		t.Fatalf("shortened names violate regex: %q, %q", short1, short2)
	}
	if short1 == short2 {
		t.Fatalf("distinct long names collided: %q", short1)
	}
}

func TestSanitizePathSegment(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

	if got := SanitizePathSegment("sqlite-explorer"); got != "sqlite-explorer" {
		t.Fatalf("got %q, want sqlite-explorer", got)
	}
	cases := []string{
		"",
		"..",
		"../etc/passwd",
		`foo\bar/baz`,
		"CON",
		"nul",
		"COM1",
		strings.Repeat("a", 80),
		"tool with spaces & symbols!",
	}
	for _, tc := range cases {
		got := SanitizePathSegment(tc)
		if !re.MatchString(got) {
			t.Errorf("SanitizePathSegment(%q) = %q violates regex", tc, got)
		}
		if strings.Contains(got, "..") || strings.ContainsAny(got, `/\`) {
			t.Errorf("SanitizePathSegment(%q) = %q contains path separator", tc, got)
		}
		if isWindowsReservedName(got) {
			t.Errorf("SanitizePathSegment(%q) = %q is Windows reserved name", tc, got)
		}
	}
}

func TestExtractUIMeta(t *testing.T) {
	t.Parallel()
	// Standard _meta.ui app-only tool.
	uri, vis, appOnly := ExtractUIMeta(map[string]json.RawMessage{
		"ui": json.RawMessage(`{"resourceUri":"ui://tasks/app.html","visibility":["app"]}`),
	})
	if uri != "ui://tasks/app.html" || len(vis) != 1 || vis[0] != "app" || !appOnly {
		t.Fatalf("unexpected result: uri=%q vis=%v appOnly=%v", uri, vis, appOnly)
	}

	// Both model and app visibility -> not appOnly.
	uri, vis, appOnly = ExtractUIMeta(map[string]json.RawMessage{
		"ui": json.RawMessage(`{"resourceUri":"ui://tasks/app.html","visibility":["model","app"]}`),
	})
	if uri != "ui://tasks/app.html" || len(vis) != 2 || appOnly {
		t.Fatalf("unexpected model+app result: uri=%q vis=%v appOnly=%v", uri, vis, appOnly)
	}

	// Legacy flat _meta["ui/resourceUri"].
	uri, _, appOnly = ExtractUIMeta(map[string]json.RawMessage{
		"ui/resourceUri": json.RawMessage(`"ui://legacy/view.html"`),
	})
	if uri != "ui://legacy/view.html" || appOnly {
		t.Fatalf("unexpected legacy result: uri=%q appOnly=%v", uri, appOnly)
	}

	// Non-ui:// URI must be rejected.
	uri, _, _ = ExtractUIMeta(map[string]json.RawMessage{
		"ui": json.RawMessage(`{"resourceUri":"https://evil.example/app.html"}`),
	})
	if uri != "" {
		t.Fatalf("expected non-ui:// URI to be ignored, got %q", uri)
	}
}

func TestExpandVariablesStrictAndSinglePass(t *testing.T) {
	t.Setenv("AMBIENT_OS_SECRET", "must-never-expand")
	if os.Getenv("AMBIENT_OS_SECRET") != "must-never-expand" {
		t.Fatal("failed to set env")
	}

	vars := map[string]string{
		"TOKEN": "tok_${OTHER}",
		"OTHER": "should-not-recurse",
	}

	// Declared var expands once (no recursion), plugin paths expand when enabled,
	// undeclared OS env var stays literal.
	got := ExpandVariables("${PLUGIN_ROOT}/bin --data ${PLUGIN_DATA} --tok ${TOKEN} --os ${AMBIENT_OS_SECRET}", vars, "/p/root", "/p/data", true)
	want := "/p/root/bin --data /p/data --tok tok_${OTHER} --os ${AMBIENT_OS_SECRET}"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// When allowPluginPaths is false, PLUGIN_ROOT stays literal.
	gotNoPlugin := ExpandVariables("${PLUGIN_ROOT}/srv ${TOKEN}", vars, "/p/root", "/p/data", false)
	wantNoPlugin := "${PLUGIN_ROOT}/srv tok_${OTHER}"
	if gotNoPlugin != wantNoPlugin {
		t.Fatalf("got %q, want %q", gotNoPlugin, wantNoPlugin)
	}
}

func TestScrubDaemonEnv(t *testing.T) {
	t.Parallel()
	in := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"INDIRECT_DAEMON_TOKEN=secret1",
		"__INDIRECT_RUNTIME_JAIL_SPEC={}",
		"GATEWAY_SECRET=secret2",
		"META_API_KEY=secret3",
		"ADMIN_PASSWORD=secret4",
		"CUSTOM_ALLOWED=ok",
	}
	out := scrubDaemonEnv(in)
	joined := strings.Join(out, "\n")
	for _, forbidden := range []string{"INDIRECT_DAEMON_TOKEN", "__INDIRECT_RUNTIME_JAIL_SPEC", "GATEWAY_SECRET", "META_API_KEY", "ADMIN_PASSWORD"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("scrubbed env still contains %s", forbidden)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin", "HOME=/home/user", "CUSTOM_ALLOWED=ok"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("scrubbed env dropped %s", kept)
		}
	}
}

func TestValidateWindowsBatchArgs(t *testing.T) {
	t.Parallel()
	if err := validateWindowsBatchArgs(`C:\Program Files\nodejs\npx.cmd`, []string{"-y", "@modelcontextprotocol/server-memory"}); err != nil {
		t.Fatalf("safe npx.cmd args rejected: %v", err)
	}
	for _, bad := range []string{"foo&calc", "a|b", "a>out", "a<in", "a^b", "%PATH%", "!VAR!", "a\nb", "a\rb"} {
		if err := validateWindowsBatchArgs(`npx.cmd`, []string{bad}); err == nil {
			t.Errorf("expected metacharacter arg %q to be rejected for .cmd", bad)
		}
		if err := validateWindowsBatchArgs(`tool.BAT`, []string{bad}); err == nil {
			t.Errorf("expected metacharacter arg %q to be rejected for .BAT", bad)
		}
	}
	// Non-batch executables allow normal characters.
	if err := validateWindowsBatchArgs(`node.exe`, []string{"--filter=a&b"}); err != nil {
		t.Fatalf("non-batch exe should allow &: %v", err)
	}
}

func TestParseWWWAuthenticate(t *testing.T) {
	t.Parallel()
	rm, scope := ParseWWWAuthenticate(`Bearer realm="mcp", resource_metadata="https://api.example.com/.well-known/oauth-protected-resource", scope="mcp:read mcp:write"`)
	if rm != "https://api.example.com/.well-known/oauth-protected-resource" {
		t.Fatalf("resource_metadata = %q", rm)
	}
	if scope != "mcp:read mcp:write" {
		t.Fatalf("scope = %q", scope)
	}
}
