package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"indirect/indirect-code-daemon/packages/core"
)

type mockAppBridge struct {
	stageIn      AppStageInput
	stageErr     error
	manifestIn   AppManifestInput
	manifestMsg  string
	manifestPend bool
	manifestErr  error
	backendCode  string
	backendRes   AppBackendTestResult
	backendErr   error
	lintOpts     AppFrontendLintOptions
	lintRes      AppFrontendLintResult
	lintErr      error
	deployCalled bool
	deployRes    AppDeployResult
	deployErr    error
	logsTail     int
	logsLines    []string
	logsErr      error
}

func (m *mockAppBridge) UpdateStage(_ context.Context, in AppStageInput) error {
	m.stageIn = in
	return m.stageErr
}

func (m *mockAppBridge) SetManifest(_ context.Context, in AppManifestInput) (string, bool, error) {
	m.manifestIn = in
	return m.manifestMsg, m.manifestPend, m.manifestErr
}

func (m *mockAppBridge) TestBackend(_ context.Context, testCode string) (AppBackendTestResult, error) {
	m.backendCode = testCode
	return m.backendRes, m.backendErr
}

func (m *mockAppBridge) LintFrontend(_ context.Context, opts AppFrontendLintOptions) (AppFrontendLintResult, error) {
	m.lintOpts = opts
	return m.lintRes, m.lintErr
}

func (m *mockAppBridge) Deploy(_ context.Context) (AppDeployResult, error) {
	m.deployCalled = true
	return m.deployRes, m.deployErr
}

func (m *mockAppBridge) ReadLogs(_ context.Context, tail int) ([]string, error) {
	m.logsTail = tail
	return m.logsLines, m.logsErr
}

func TestAppToolsSchemasAndConcurrencyClasses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		tool      core.Tool
		wantName  string
		wantClass string
	}{
		{NewAppStageTool(nil), "app_stage", core.ToolConcurrencyRead},
		{NewAppManifestSetTool(nil), "app_manifest_set", core.ToolConcurrencyExclusive},
		{NewAppBackendTestTool(nil), "app_backend_test", core.ToolConcurrencyExclusive},
		{NewAppFrontendLintTool(nil), "app_frontend_lint", core.ToolConcurrencyExclusive},
		{NewAppDeployTool(nil), "app_deploy", core.ToolConcurrencyExclusive},
		{NewAppServerLogsTool(nil), "app_server_logs", core.ToolConcurrencyRead},
	}

	for _, tc := range cases {
		if tc.tool.Name() != tc.wantName {
			t.Fatalf("Name() = %q, want %q", tc.tool.Name(), tc.wantName)
		}
		if strings.TrimSpace(tc.tool.Description()) == "" {
			t.Fatalf("%s has empty description", tc.wantName)
		}
		cc, ok := tc.tool.(core.ToolConcurrencyClassifier)
		if !ok {
			t.Fatalf("%s does not implement ToolConcurrencyClassifier", tc.wantName)
		}
		if got := cc.ToolConcurrencyClass(nil); got != tc.wantClass {
			t.Fatalf("%s concurrency class = %q, want %q", tc.wantName, got, tc.wantClass)
		}

		raw := tc.tool.Schema()
		if !json.Valid(raw) {
			t.Fatalf("%s schema invalid JSON: %s", tc.wantName, raw)
		}
		var shape struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(raw, &shape); err != nil {
			t.Fatalf("%s schema unmarshal: %v", tc.wantName, err)
		}
		if shape.Type != "object" {
			t.Fatalf("%s schema type = %q, want object", tc.wantName, shape.Type)
		}
		for _, req := range shape.Required {
			if _, ok := shape.Properties[req]; !ok {
				t.Fatalf("%s requires %q which is missing from properties", tc.wantName, req)
			}
		}
	}
}

func TestAppStageToolValidationAndExecution(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{}
	tool := NewAppStageTool(b)

	// Invalid stages and empty labels must fail.
	for _, raw := range []string{
		`{}`,
		`{"stage":"deploy","label":"Deploying"}`,
		`{"stage":"manifest","label":"   "}`,
		`{"stage":"backend"}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(raw), nil); err == nil {
			t.Fatalf("expected error for args %s", raw)
		}
	}

	// Valid stage updates bridge cleanly (normalizing case & trimming).
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"stage":" Frontend ","label":"  Building your interactive dashboard  ","detail":"Adding live filters"}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b.stageIn.Stage != "frontend" || b.stageIn.Label != "Building your interactive dashboard" || b.stageIn.Detail != "Adding live filters" {
		t.Fatalf("unexpected stageIn: %+v", b.stageIn)
	}
	if got := envAttr(res, "stage"); got != "frontend" {
		t.Fatalf("stage attr = %q, want frontend", got)
	}
	if txt := extractResultText(res); !strings.Contains(txt, "Building your interactive dashboard") {
		t.Fatalf("unexpected output text: %q", txt)
	}

	// Bridge error propagates.
	b.stageErr = errors.New("stage broadcast failed")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"stage":"ready","label":"Your app is ready"}`), nil); err == nil || !strings.Contains(err.Error(), "stage broadcast failed") {
		t.Fatalf("expected bridge error, got: %v", err)
	}

	// Nil bridge fails cleanly.
	if _, err := NewAppStageTool(nil).Execute(context.Background(), json.RawMessage(`{"stage":"manifest","label":"Designing app"}`), nil); err == nil {
		t.Fatal("expected nil bridge error")
	}
}

func TestAppManifestSetToolValidationEmojiRejectionAndOutput(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{manifestMsg: "Manifest saved (v1, 2 capabilities).", manifestPend: true}
	tool := NewAppManifestSetTool(b)

	// Bad manifest shapes rejected.
	for _, raw := range []string{
		`{}`,
		`{"manifest":null}`,
		`{"manifest":"not-an-object"}`,
		`{"manifest":[]}`,
		`{"manifest":{}}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(raw), nil); err == nil {
			t.Fatalf("expected manifest error for %s", raw)
		}
	}

	// Emojis in icon_svg (UTF-8 and numeric XML entities) and unsafe SVG rejected.
	badIcons := []string{
		`<svg viewBox="0 0 128 128"><text x="64" y="64">🚀</text></svg>`,
		`<svg viewBox="0 0 128 128"><text x="64" y="64">✨</text></svg>`,
		`<svg viewBox="0 0 128 128"><text x="64" y="64">⚡</text></svg>`,
		`<svg viewBox="0 0 128 128"><text x="64" y="64">&#x1F680;</text></svg>`,
		`<svg viewBox="0 0 128 128"><text x="64" y="64">&#128293;</text></svg>`,
		`not an svg at all`,
		`<svg viewBox="0 0 128 128"><script>alert(1)</script></svg>`,
		`<svg viewBox="0 0 128 128" onload="alert(1)"><rect width="128" height="128"/></svg>`,
		`<svg viewBox="0 0 128 128"><foreignObject><div>x</div></foreignObject></svg>`,
	}
	for _, svg := range badIcons {
		payload, _ := json.Marshal(map[string]any{
			"manifest": map[string]any{"name": "Tracker", "displayName": "Game Tracker"},
			"icon_svg": svg,
		})
		if _, err := tool.Execute(context.Background(), payload, nil); err == nil {
			t.Fatalf("expected icon_svg rejection for: %s", svg)
		}
	}

	// Clean bespoke geometric SVG + camelCase nested manifest keys preserved verbatim.
	goodSVG := `<svg viewBox="0 0 128 128" xmlns="http://www.w3.org/2000/svg"><defs><linearGradient id="bg" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#1E3A8A"/><stop offset="100%" stop-color="#3B82F6"/></linearGradient></defs><rect width="128" height="128" rx="28" fill="url(#bg)"/><circle cx="64" cy="64" r="30" fill="#FFFFFF" fill-opacity="0.92"/></svg>`
	payload, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{
			"name":        "game-tracker",
			"displayName": "Game Tracker",
			"fs":          map[string]any{"mode": "sandbox"},
		},
		"icon_svg": goodSVG,
	})
	res, err := tool.Execute(context.Background(), payload, nil)
	if err != nil {
		t.Fatalf("unexpected error for valid manifest + SVG: %v", err)
	}
	if !strings.Contains(string(b.manifestIn.Manifest), `"displayName"`) {
		t.Fatalf("nested manifest key casing was altered: %s", b.manifestIn.Manifest)
	}
	if b.manifestIn.IconSVG != goodSVG {
		t.Fatalf("icon_svg mismatch")
	}
	if envAttr(res, "pending_approval") != "true" {
		t.Fatalf("expected pending_approval=true attr, got %+v", res.Attrs)
	}
	if txt := extractResultText(res); !strings.Contains(txt, "Pending user approval") {
		t.Fatalf("expected pending approval notice in output, got: %q", txt)
	}

	// Bridge error propagation.
	b.manifestErr = errors.New("invalid capability grant")
	if _, err := tool.Execute(context.Background(), payload, nil); err == nil || !strings.Contains(err.Error(), "invalid capability grant") {
		t.Fatalf("expected bridge error, got: %v", err)
	}
}

func TestAppBackendTestToolFormattingAndErrors(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{
		backendRes: AppBackendTestResult{
			OK:         true,
			Methods:    []string{"listBosses", "markDefeated"},
			Schedules:  []string{"wikiSync"},
			Output:     "all 4 assertions passed",
			DurationMs: 42,
		},
	}
	tool := NewAppBackendTestTool(b)

	// Empty args allowed.
	res, err := tool.Execute(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error on empty args: %v", err)
	}
	txt := extractResultText(res)
	for _, want := range []string{"BACKEND TEST OK (42ms)", "listBosses, markDefeated", "wikiSync", "all 4 assertions passed"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("missing %q in output:\n%s", want, txt)
		}
	}
	if envAttr(res, "ok") != "true" {
		t.Fatalf("ok attr = %q, want true", envAttr(res, "ok"))
	}

	// Failed test run formats clearly without returning transport error.
	b.backendRes = AppBackendTestResult{
		OK:         false,
		Error:      "ReferenceError: bossId is not defined",
		DurationMs: 17,
	}
	res, err = tool.Execute(context.Background(), json.RawMessage(`{"test":"await rpc('markDefeated', {})"}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b.backendCode != "await rpc('markDefeated', {})" {
		t.Fatalf("backend test code = %q", b.backendCode)
	}
	if envAttr(res, "ok") != "false" || envAttr(res, "warning") == "" {
		t.Fatalf("expected failed attrs, got %+v", res.Attrs)
	}
	if txt := extractResultText(res); !strings.Contains(txt, "BACKEND TEST FAILED (17ms)") || !strings.Contains(txt, "bossId is not defined") {
		t.Fatalf("unexpected failure output:\n%s", txt)
	}

	// Bridge transport error propagates.
	b.backendErr = errors.New("sandbox boot timeout")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil); err == nil || !strings.Contains(err.Error(), "sandbox boot timeout") {
		t.Fatalf("expected bridge error, got: %v", err)
	}
}

func TestAppFrontendLintToolFormattingAndValidation(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{
		lintRes: AppFrontendLintResult{
			OK: false,
			Errors: []AppFrontendLintError{
				{
					File:    "frontend/components/Board.tsx",
					Phase:   "compile",
					Line:    24,
					Column:  15,
					Message: "Unexpected token\n  23 | export function Board() {\n> 24 |   return <div>{items.map(</div>;\n     |               ^\n  25 | }",
				},
			},
			Warnings:   []string{"Button 'Export' has no click handler"},
			DurationMs: 310,
		},
	}
	tool := NewAppFrontendLintTool(b)

	// Non-object mock_rpc rejected.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"mock_rpc":[1,2,3]}`), nil); err == nil {
		t.Fatal("expected non-object mock_rpc to fail")
	}

	// Valid mock_rpc preserves nested RPC names and renders code frame + warnings.
	res, err := tool.Execute(context.Background(), json.RawMessage(`{"test":"assert(true)","mock_rpc":{"listBosses":[{"id":"1"}]}}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(b.lintOpts.MockRPC), `"listBosses"`) {
		t.Fatalf("mock_rpc lost nested key casing: %s", b.lintOpts.MockRPC)
	}
	if b.lintOpts.ScreenshotName != "latest" || b.lintOpts.Theme != "dark" || b.lintOpts.Screenshot != nil {
		t.Fatalf("unexpected default lint options: %+v", b.lintOpts)
	}
	txt := extractResultText(res)
	for _, want := range []string{
		"[compile] frontend/components/Board.tsx:24:15",
		"> 24 |   return <div>{items.map(</div>;",
		"WARNINGS:",
		"Button 'Export' has no click handler",
		"FRONTEND LINT FAILED (1 error, 310ms)",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("missing %q in lint output:\n%s", want, txt)
		}
	}
	if envAttr(res, "ok") != "false" {
		t.Fatalf("ok attr = %q, want false", envAttr(res, "ok"))
	}

	// Invalid theme or non-positive viewport rejected.
	for _, bad := range []string{
		`{"theme":"sepia"}`,
		`{"viewport":{"width":0}}`,
		`{"viewport":{"height":-5}}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(bad), nil); err == nil {
			t.Fatalf("expected error for args %s", bad)
		}
	}

	// Clean OK pass with screenshot metadata, clamped viewport, sanitized screenshot_name, and stripped base64.
	b.lintRes = AppFrontendLintResult{
		OK:               true,
		DurationMs:       120,
		ScreenshotBase64: "SHOULD_NEVER_LEAK_BASE64",
		ScreenshotPath:   "_preview/combat-view.png",
		ScreenshotWidth:  1280,
		ScreenshotHeight: 720,
		Theme:            "light",
	}
	res, err = tool.Execute(context.Background(), json.RawMessage(`{"screenshot":true,"screenshot_name":"../combat/view.png","theme":"light","viewport":{"width":200,"height":3000}}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b.lintOpts.Screenshot == nil || !*b.lintOpts.Screenshot {
		t.Fatalf("expected Screenshot=true, got %+v", b.lintOpts.Screenshot)
	}
	if b.lintOpts.ScreenshotName != "combat-view" {
		t.Fatalf("expected sanitized ScreenshotName=combat-view, got %q", b.lintOpts.ScreenshotName)
	}
	if b.lintOpts.Theme != "light" || b.lintOpts.ViewportWidth != 320 || b.lintOpts.ViewportHeight != 1440 {
		t.Fatalf("unexpected normalized lint opts: %+v", b.lintOpts)
	}
	txt = extractResultText(res)
	if !strings.Contains(txt, "FRONTEND LINT OK (120ms)") {
		t.Fatalf("unexpected OK text: %q", txt)
	}
	wantShotLine := `Screenshot saved: _preview/combat-view.png (1280x720, light) — call inspect_images({ paths: ["_preview/combat-view.png"], prompt: "..." }) to visually inspect the rendered UI, layout, canvas graphics, contrast, and polish.`
	if !strings.Contains(txt, wantShotLine) {
		t.Fatalf("missing screenshot guidance line:\nwant: %s\ngot:\n%s", wantShotLine, txt)
	}
	if strings.Contains(txt, "SHOULD_NEVER_LEAK_BASE64") {
		t.Fatalf("raw base64 leaked into tool output text")
	}
	if envAttr(res, "screenshot") != "_preview/combat-view.png" {
		t.Fatalf("expected screenshot attr, got %+v", res.Attrs)
	}
	detMap, _ := res.Details.(map[string]any)
	if detLint, ok := detMap["lint"].(AppFrontendLintResult); !ok || detLint.ScreenshotBase64 != "" {
		t.Fatalf("raw base64 leaked into Details[lint]: %+v", res.Details)
	}

	// Bridge error propagation.
	b.lintErr = errors.New("gateway lint unreachable")
	if _, err := tool.Execute(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), "gateway lint unreachable") {
		t.Fatalf("expected bridge error, got: %v", err)
	}
}

func TestAppDeployToolExecutionAndStatuses(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{
		deployRes: AppDeployResult{
			OK:            true,
			RuntimeStatus: "running",
			BuildHash:     "sha256:abc123",
		},
	}
	tool := NewAppDeployTool(b)

	// Unexpected arguments rejected.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"force":true}`), nil); err == nil {
		t.Fatal("expected unknown args error for app_deploy")
	}

	res, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !b.deployCalled {
		t.Fatal("expected Deploy to be called")
	}
	if envAttr(res, "ok") != "true" || envAttr(res, "status") != "running" || envAttr(res, "build_hash") != "sha256:abc123" {
		t.Fatalf("unexpected deploy attrs: %+v", res.Attrs)
	}
	if txt := extractResultText(res); !strings.Contains(txt, "APP DEPLOYED") || !strings.Contains(txt, "sha256:abc123") {
		t.Fatalf("unexpected deploy output: %q", txt)
	}

	// Pending approval case.
	b.deployRes = AppDeployResult{
		OK:              false,
		RuntimeStatus:   "pending_approval",
		PendingApproval: true,
	}
	res, err = tool.Execute(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if envAttr(res, "pending_approval") != "true" || !strings.Contains(extractResultText(res), "DEPLOY PENDING APPROVAL") {
		t.Fatalf("unexpected pending deploy result: attrs=%+v text=%q", res.Attrs, extractResultText(res))
	}

	// Failure case.
	b.deployRes = AppDeployResult{
		OK:            false,
		RuntimeStatus: "crashed",
		Error:         "port bind failed",
	}
	res, err = tool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if envAttr(res, "ok") != "false" || !strings.Contains(extractResultText(res), "port bind failed") {
		t.Fatalf("unexpected failed deploy result: attrs=%+v text=%q", res.Attrs, extractResultText(res))
	}

	// Bridge error propagation.
	b.deployErr = errors.New("snapshot write failed")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil); err == nil || !strings.Contains(err.Error(), "snapshot write failed") {
		t.Fatalf("expected bridge error, got: %v", err)
	}
}

func TestAppServerLogsToolDefaultsClampingAndOutput(t *testing.T) {
	t.Parallel()

	b := &mockAppBridge{logsLines: []string{"[info] booted", "[info] rpc ok"}}
	tool := NewAppServerLogsTool(b)

	// Omitted tail defaults to 80.
	res, err := tool.Execute(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if b.logsTail != 80 {
		t.Fatalf("default tail = %d, want 80", b.logsTail)
	}
	if txt := extractResultText(res); txt != "[info] booted\n[info] rpc ok" {
		t.Fatalf("unexpected log text: %q", txt)
	}

	// Clamps below 1 to 1 and above 500 to 500.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"tail":-10}`), nil); err != nil {
		t.Fatal(err)
	}
	if b.logsTail != 1 {
		t.Fatalf("clamped low tail = %d, want 1", b.logsTail)
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"tail":9999}`), nil); err != nil {
		t.Fatal(err)
	}
	if b.logsTail != 500 {
		t.Fatalf("clamped high tail = %d, want 500", b.logsTail)
	}

	// Numeric string tolerance via unmarshalArgs.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"tail":"45"}`), nil); err != nil {
		t.Fatal(err)
	}
	if b.logsTail != 45 {
		t.Fatalf("string numeric tail = %d, want 45", b.logsTail)
	}

	// Empty logs message.
	b.logsLines = nil
	res, err = tool.Execute(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if txt := extractResultText(res); txt != "(no runtime logs yet)" {
		t.Fatalf("empty logs text = %q", txt)
	}

	// Bridge error propagation.
	b.logsErr = errors.New("log file locked")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{}`), nil); err == nil || !strings.Contains(err.Error(), "log file locked") {
		t.Fatalf("expected bridge error, got: %v", err)
	}
}
