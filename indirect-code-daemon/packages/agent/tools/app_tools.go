package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// AppStageInput describes a human-facing milestone shown on the App Studio Build Stage.
type AppStageInput struct {
	Stage  string `json:"stage"`  // "manifest" | "backend" | "frontend" | "verify" | "ready"
	Label  string `json:"label"`  // Short, clean human-facing status (NO internal technical jargon!)
	Detail string `json:"detail,omitempty"`
}

// AppManifestInput carries the app's manifest JSON and optional bespoke 128x128 SVG icon.
type AppManifestInput struct {
	Manifest json.RawMessage `json:"manifest"`
	IconSVG  string          `json:"icon_svg,omitempty"`
}

// AppBackendTestResult summarizes a sandboxed backend verification run.
type AppBackendTestResult struct {
	OK         bool     `json:"ok"`
	Methods    []string `json:"methods,omitempty"`
	Schedules  []string `json:"schedules,omitempty"`
	Output     string   `json:"output,omitempty"`
	Error      string   `json:"error,omitempty"`
	DurationMs int64    `json:"durationMs"`
}

// AppFrontendLintError is one compile, audit, render, or test finding from frontend lint.
type AppFrontendLintError struct {
	File    string `json:"file,omitempty"`
	Phase   string `json:"phase"`
	Message string `json:"message"`
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
}

// AppFrontendLintOptions configures a frontend lint, smoke-render, test, and screenshot run.
type AppFrontendLintOptions struct {
	Test           string
	MockRPC        json.RawMessage
	Screenshot     *bool  // default true
	ScreenshotName string // default "latest"
	Theme          string // "dark" | "light", default "dark"
	ViewportWidth  int
	ViewportHeight int
}

// AppFrontendLintResult summarizes a frontend build, smoke-render, test, and screenshot lint pass.
type AppFrontendLintResult struct {
	OK               bool                   `json:"ok"`
	Errors           []AppFrontendLintError `json:"errors,omitempty"`
	Warnings         []string               `json:"warnings,omitempty"`
	Output           string                 `json:"output,omitempty"`
	DurationMs       int64                  `json:"durationMs"`
	ScreenshotBase64 string                 `json:"screenshotBase64,omitempty"`
	ScreenshotPath   string                 `json:"screenshotPath,omitempty"`
	ScreenshotWidth  int                    `json:"screenshotWidth,omitempty"`
	ScreenshotHeight int                    `json:"screenshotHeight,omitempty"`
	Theme            string                 `json:"theme,omitempty"`
}

// AppDeployResult reports the outcome of snapshotting and launching/restarting the app.
type AppDeployResult struct {
	OK              bool   `json:"ok"`
	RuntimeStatus   string `json:"runtimeStatus"`
	BuildHash       string `json:"buildHash"`
	Error           string `json:"error,omitempty"`
	PendingApproval bool   `json:"pendingApproval,omitempty"`
}

// AppToolBridge decouples App Builder tools from daemon internals (cmd/daemon).
type AppToolBridge interface {
	UpdateStage(ctx context.Context, in AppStageInput) error
	SetManifest(ctx context.Context, in AppManifestInput) (summary string, pendingApproval bool, err error)
	TestBackend(ctx context.Context, testCode string) (AppBackendTestResult, error)
	LintFrontend(ctx context.Context, opts AppFrontendLintOptions) (AppFrontendLintResult, error)
	Deploy(ctx context.Context) (AppDeployResult, error)
	ReadLogs(ctx context.Context, tail int) ([]string, error)
}

var (
	_ core.Tool                      = (*AppStageTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppStageTool)(nil)
	_ core.Tool                      = (*AppManifestSetTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppManifestSetTool)(nil)
	_ core.Tool                      = (*AppBackendTestTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppBackendTestTool)(nil)
	_ core.Tool                      = (*AppFrontendLintTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppFrontendLintTool)(nil)
	_ core.Tool                      = (*AppDeployTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppDeployTool)(nil)
	_ core.Tool                      = (*AppServerLogsTool)(nil)
	_ core.ToolConcurrencyClassifier = (*AppServerLogsTool)(nil)
)

const (
	appIconSVGMaxBytes  = 20 * 1024
	appOutputTruncBytes = 8000
	appLogsMaxBytes     = 50 * 1024
	appLogsDefaultTail  = 80
	appLogsMinTail      = 1
	appLogsMaxTail      = 500
)

var (
	svgDangerousEventRe  = regexp.MustCompile(`(?i)\bon[a-z]+\s*=`)
	svgDangerousProtoRe  = regexp.MustCompile(`(?i)(?:javascript|vbscript|data\s*:\s*text/html)\s*:`)
	appScreenshotNameRe  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)
)

// SanitizeAppScreenshotName converts an arbitrary screenshot_name into a safe
// file stem matching [a-zA-Z0-9_-]{1,48}, defaulting to "latest".
func SanitizeAppScreenshotName(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 4 && strings.EqualFold(s[len(s)-4:], ".png") {
		s = s[:len(s)-4]
	}
	if s == "" {
		return "latest"
	}
	if appScreenshotNameRe.MatchString(s) {
		return s
	}
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			prevSep = false
		} else if !prevSep && b.Len() > 0 {
			b.WriteByte('-')
			prevSep = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	cleaned := strings.Trim(b.String(), "-_")
	if cleaned == "" || !appScreenshotNameRe.MatchString(cleaned) {
		return "latest"
	}
	return cleaned
}

func unmarshalAppArgsStrict(raw json.RawMessage, target any, allowEmpty bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("empty args")
	}
	canon, err := CanonicalizeToolArgs(trimmed)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(canon, target); err != nil {
		return fmt.Errorf("invalid args: %w", err)
	}
	return nil
}

func truncateAppText(s string, maxBytes int) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n... [truncated]"
}

func truncateAppLogsTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	if nl := strings.IndexByte(s[start:], '\n'); nl >= 0 && start+nl+1 < len(s) {
		start += nl + 1
	}
	return "... [older lines truncated]\n" + s[start:]
}

// isEmojiRune returns true for Unicode pictographic emoji, dingbat/symbol emoji,
// regional flag indicators, and emoji presentation / joiner codepoints.
func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F600 && r <= 0x1F64F: // Emoticons
		return true
	case r >= 0x1F300 && r <= 0x1F5FF: // Misc Symbols and Pictographs
		return true
	case r >= 0x1F680 && r <= 0x1F6FF: // Transport and Map Symbols
		return true
	case r >= 0x1F900 && r <= 0x1F9FF: // Supplemental Symbols and Pictographs
		return true
	case r >= 0x1FA00 && r <= 0x1FAFF: // Symbols and Pictographs Extended-A & Chess
		return true
	case r >= 0x1F1E6 && r <= 0x1F1FF: // Regional Indicator Symbols (flags)
		return true
	case r >= 0x1F000 && r <= 0x1F0FF: // Mahjong / Domino / Playing Cards
		return true
	case r >= 0x1F100 && r <= 0x1F2FF: // Enclosed Alphanumeric/Ideographic Supplement
		return true
	case r >= 0x2600 && r <= 0x26FF: // Misc Symbols
		return true
	case r >= 0x2700 && r <= 0x27BF: // Dingbats
		return true
	case r == 0x231A || r == 0x231B || r == 0x2328 || r == 0x23CF || (r >= 0x23E9 && r <= 0x23FA):
		return true
	case r == 0x25AA || r == 0x25AB || r == 0x25B6 || r == 0x25C0 || (r >= 0x25FB && r <= 0x25FE):
		return true
	case (r >= 0x2B05 && r <= 0x2B07) || r == 0x2B1B || r == 0x2B1C || r == 0x2B50 || r == 0x2B55:
		return true
	case r == 0x3030 || r == 0x303D || r == 0x3297 || r == 0x3299:
		return true
	case r == 0xFE0F || r == 0x20E3 || r == 0x200D: // VS16, keycap, ZWJ
		return true
	default:
		return false
	}
}

func containsEmoji(s string) bool {
	decoded := html.UnescapeString(s)
	for _, r := range decoded {
		if isEmojiRune(r) {
			return true
		}
	}
	return false
}

func validateAppIconSVG(svg string) error {
	trimmed := strings.TrimSpace(svg)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > appIconSVGMaxBytes {
		return fmt.Errorf("icon_svg is too large (%d bytes, max %d)", len(trimmed), appIconSVGMaxBytes)
	}
	if containsEmoji(trimmed) {
		return fmt.Errorf("icon_svg must not contain emojis — craft a clean custom geometric SVG emblem instead")
	}
	lower := strings.ToLower(trimmed)
	if !strings.Contains(lower, "<svg") || !strings.Contains(lower, "</svg>") {
		return fmt.Errorf("icon_svg must be a complete <svg ...>...</svg> document")
	}
	if strings.Contains(lower, "<script") || strings.Contains(lower, "<foreignobject") {
		return fmt.Errorf("icon_svg must not contain <script> or <foreignObject> elements")
	}
	if svgDangerousEventRe.MatchString(trimmed) || svgDangerousProtoRe.MatchString(trimmed) {
		return fmt.Errorf("icon_svg must not contain inline event handlers or executable URI schemes")
	}
	return nil
}

/* ---------------- app_stage ---------------- */

// AppStageTool updates the calm human-facing Build Stage indicator while building an app.
type AppStageTool struct {
	Bridge AppToolBridge
}

// NewAppStageTool creates the app_stage tool backed by b.
func NewAppStageTool(b AppToolBridge) *AppStageTool {
	return &AppStageTool{Bridge: b}
}

func (*AppStageTool) Name() string { return "app_stage" }

func (*AppStageTool) Description() string {
	return "Update the user-visible Build Stage milestone while creating or updating an app. Call at each phase transition ('manifest', 'backend', 'frontend', 'verify', 'ready') with a short, friendly human-facing 'label' and optional 'detail' — never include internal technical jargon."
}

func (*AppStageTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"stage":{"type":"string","enum":["manifest","backend","frontend","verify","ready"],"description":"Current build phase milestone."},"label":{"type":"string","description":"Short, friendly human-facing status line (no internal technical jargon)."},"detail":{"type":"string","description":"Optional brief human-friendly note describing what is happening now."}},"required":["stage","label"],"additionalProperties":false}`)
}

func (*AppStageTool) ToolConcurrencyClass(json.RawMessage) string { return core.ToolConcurrencyRead }

func (t *AppStageTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var in AppStageInput
	if err := unmarshalAppArgsStrict(raw, &in, false); err != nil {
		return core.ToolResult{}, err
	}
	in.Stage = strings.ToLower(strings.TrimSpace(in.Stage))
	switch in.Stage {
	case "manifest", "backend", "frontend", "verify", "ready":
	default:
		return core.ToolResult{}, fmt.Errorf("invalid stage %q: must be one of manifest, backend, frontend, verify, ready", in.Stage)
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Label == "" {
		return core.ToolResult{}, fmt.Errorf("label is required and must be a non-empty human-facing status")
	}
	if runes := []rune(in.Label); len(runes) > 200 {
		in.Label = string(runes[:200]) + "…"
	}
	in.Detail = strings.TrimSpace(in.Detail)
	if runes := []rune(in.Detail); len(runes) > 500 {
		in.Detail = string(runes[:500]) + "…"
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}
	if err := t.Bridge.UpdateStage(ctx, in); err != nil {
		return core.ToolResult{}, err
	}
	msg := fmt.Sprintf("Stage updated: %s — %s", in.Stage, in.Label)
	if in.Detail != "" {
		msg += " (" + in.Detail + ")"
	}
	if progress != nil {
		progress(msg)
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: msg}},
		Attrs: []core.Attr{
			{Key: "stage", Value: in.Stage},
			{Key: "info", Value: in.Label},
		},
		Details: map[string]any{
			"stage":  in.Stage,
			"label":  in.Label,
			"detail": in.Detail,
		},
	}, nil
}

/* ---------------- app_manifest_set ---------------- */

// AppManifestSetTool validates and stores the app manifest and bespoke 128x128 SVG icon.
type AppManifestSetTool struct {
	Bridge AppToolBridge
}

// NewAppManifestSetTool creates the app_manifest_set tool backed by b.
func NewAppManifestSetTool(b AppToolBridge) *AppManifestSetTool {
	return &AppManifestSetTool{Bridge: b}
}

func (*AppManifestSetTool) Name() string { return "app_manifest_set" }

func (*AppManifestSetTool) Description() string {
	return "Validate and save the app's manifest and optional custom 128x128 SVG app icon ('icon_svg'). Always craft a refined geometric SVG emblem with gradients and depth — emojis and scripts in icon_svg are rejected. Requests minimal required capabilities and reports if user approval is needed."
}

func (*AppManifestSetTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"manifest":{"type":"object","description":"App manifest object defining name, description, entry points, capabilities, schedules, and permissions."},"icon_svg":{"type":"string","description":"Optional bespoke 128x128 SVG app icon (<svg viewBox=\"0 0 128 128\">...</svg>). Must be clean custom vector art with zero emojis and zero scripts."}},"required":["manifest"],"additionalProperties":false}`)
}

func (*AppManifestSetTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyExclusive
}

func (t *AppManifestSetTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var in AppManifestInput
	if err := unmarshalAppArgsStrict(raw, &in, false); err != nil {
		return core.ToolResult{}, err
	}
	manifestBytes := bytes.TrimSpace(in.Manifest)
	if len(manifestBytes) == 0 || bytes.Equal(manifestBytes, []byte("null")) {
		return core.ToolResult{}, fmt.Errorf("manifest is required and must be a JSON object")
	}
	var manifestObj map[string]json.RawMessage
	if err := json.Unmarshal(manifestBytes, &manifestObj); err != nil || manifestObj == nil {
		return core.ToolResult{}, fmt.Errorf("manifest must be a valid JSON object")
	}
	if len(manifestObj) == 0 {
		return core.ToolResult{}, fmt.Errorf("manifest object must not be empty")
	}
	in.Manifest = manifestBytes
	in.IconSVG = strings.TrimSpace(in.IconSVG)
	if err := validateAppIconSVG(in.IconSVG); err != nil {
		return core.ToolResult{}, err
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}

	summary, pendingApproval, err := t.Bridge.SetManifest(ctx, in)
	if err != nil {
		return core.ToolResult{}, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		summary = "App manifest saved."
	}
	var b strings.Builder
	b.WriteString(summary)
	if pendingApproval {
		b.WriteString("\nPending user approval for requested capabilities.")
	}
	text := b.String()
	if progress != nil {
		progress(text)
	}
	attrs := []core.Attr{
		{Key: "info", Value: summary},
	}
	if pendingApproval {
		attrs = append(attrs, core.Attr{Key: "pending_approval", Value: "true"})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs:   attrs,
		Details: map[string]any{
			"display":          text,
			"summary":          summary,
			"pending_approval": pendingApproval,
			"has_icon":         in.IconSVG != "",
		},
	}, nil
}

/* ---------------- app_backend_test ---------------- */

// AppBackendTestTool verifies backend/server.js and optional test assertions against an isolated sandbox database.
type AppBackendTestTool struct {
	Bridge AppToolBridge
}

// NewAppBackendTestTool creates the app_backend_test tool backed by b.
func NewAppBackendTestTool(b AppToolBridge) *AppBackendTestTool {
	return &AppBackendTestTool{Bridge: b}
}

func (*AppBackendTestTool) Name() string { return "app_backend_test" }

func (*AppBackendTestTool) Description() string {
	return "Load backend/server.js in an isolated sandbox with a temporary database, verify registered RPC methods and schedules, and optionally run an async JavaScript 'test' snippet. Inside 'test', these helpers are pre-bound: `rpc(method, payload)` (alias `call` / `app.call`), `assert(cond, msg)`, and `app`."
}

func (*AppBackendTestTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"test":{"type":"string","description":"Optional async JavaScript test snippet. Pre-bound globals: rpc(method, payload), call(method, payload), assert(cond, msg), and app (with app.call, app.db)."}},"additionalProperties":false}`)
}

func (*AppBackendTestTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyExclusive
}

func renderAppBackendTestText(res AppBackendTestResult) string {
	var b strings.Builder
	if res.OK {
		fmt.Fprintf(&b, "BACKEND TEST OK (%dms)\n", res.DurationMs)
	} else {
		fmt.Fprintf(&b, "BACKEND TEST FAILED (%dms)\n", res.DurationMs)
	}
	if len(res.Methods) > 0 {
		fmt.Fprintf(&b, "Methods: %s\n", strings.Join(res.Methods, ", "))
	}
	if len(res.Schedules) > 0 {
		fmt.Fprintf(&b, "Schedules: %s\n", strings.Join(res.Schedules, ", "))
	}
	if errMsg := strings.TrimSpace(res.Error); errMsg != "" {
		fmt.Fprintf(&b, "Error: %s\n", errMsg)
	}
	if out := strings.TrimSpace(res.Output); out != "" {
		fmt.Fprintf(&b, "Output:\n%s\n", truncateAppText(res.Output, appOutputTruncBytes))
	}
	return b.String()
}

func (t *AppBackendTestTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var args struct {
		Test string `json:"test"`
	}
	if err := unmarshalAppArgsStrict(raw, &args, true); err != nil {
		return core.ToolResult{}, err
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}
	res, err := t.Bridge.TestBackend(ctx, args.Test)
	if err != nil {
		return core.ToolResult{}, err
	}
	text := renderAppBackendTestText(res)
	if progress != nil {
		progress(text)
	}
	attrs := []core.Attr{
		{Key: "ok", Value: fmt.Sprintf("%t", res.OK)},
		{Key: "methods", Value: fmt.Sprintf("%d", len(res.Methods))},
		{Key: "duration_ms", Value: fmt.Sprintf("%d", res.DurationMs)},
	}
	if !res.OK {
		attrs = append(attrs, core.Attr{Key: "warning", Value: "backend test failed"})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs:   attrs,
		Details: map[string]any{
			"display": text,
			"ok":      res.OK,
			"result":  res,
		},
	}, nil
}

/* ---------------- app_frontend_lint ---------------- */

// AppFrontendLintTool compiles, audits, smoke-renders, and optionally tests the app's frontend bundle.
type AppFrontendLintTool struct {
	Bridge AppToolBridge
}

// NewAppFrontendLintTool creates the app_frontend_lint tool backed by b.
func NewAppFrontendLintTool(b AppToolBridge) *AppFrontendLintTool {
	return &AppFrontendLintTool{Bridge: b}
}

func (*AppFrontendLintTool) Name() string { return "app_frontend_lint" }

func (*AppFrontendLintTool) Description() string {
	return "Compile, audit, smoke-render, and visually capture frontend/App.tsx (and imported modules) in a real headless browser with optional 'mock_rpc' responses and an async JavaScript 'test' snippet. By default (screenshot: true), renders and saves a PNG screenshot to _preview/<screenshot_name>.png (default _preview/latest.png) capturing either the initial screen or the exact post-'test' interactive state, which you can inspect visually via inspect_images. Supports 'theme' ('dark' | 'light'), optional 'viewport' ({ width, height }) for mobile/tablet layout checks, and screenshot: false to run the full unmount resource-leak audit. In 'test', `assert(cond, msg)` and `setInputValue(el, value)` (for controlled React inputs/textareas/selects) are pre-bound globals."
}

func (*AppFrontendLintTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"test":{"type":"string","description":"Optional JavaScript/TypeScript test snippet asserting on rendered UI and interactive flows. Pre-bound globals: assert(cond, msg) and setInputValue(el, value). When screenshot is true, the captured PNG reflects the UI state after test finishes."},"mock_rpc":{"type":"object","description":"Optional map of RPC method names to mock JSON return values used during smoke render and tests."},"screenshot":{"type":"boolean","default":true,"description":"When true (default), captures a real headless-browser PNG screenshot to _preview/<screenshot_name>.png in the same run. Set false to skip screenshot capture and run the full unmount resource-leak audit."},"screenshot_name":{"type":"string","description":"Optional safe slug for the saved preview PNG under _preview/ (e.g. 'home', 'combat', 'inventory', 'mobile'; defaults to 'latest')."},"theme":{"type":"string","enum":["dark","light"],"default":"dark","description":"Theme mode applied during render and screenshot capture ('dark' or 'light', default 'dark')."},"viewport":{"type":"object","description":"Optional explicit container dimensions for responsive/mobile/tablet layout previews (width clamped to 320..1920, height clamped to 320..1440).","properties":{"width":{"type":"integer","minimum":320,"maximum":1920},"height":{"type":"integer","minimum":320,"maximum":1440}},"additionalProperties":false}},"additionalProperties":false}`)
}

func (*AppFrontendLintTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyExclusive
}

func renderAppFrontendLintText(res AppFrontendLintResult) string {
	var b strings.Builder
	for _, e := range res.Errors {
		phase := strings.TrimSpace(e.Phase)
		if phase == "" {
			phase = "lint"
		}
		var loc string
		file := strings.TrimSpace(e.File)
		switch {
		case file != "" && e.Line > 0 && e.Column > 0:
			loc = fmt.Sprintf(" %s:%d:%d", file, e.Line, e.Column)
		case file != "" && e.Line > 0:
			loc = fmt.Sprintf(" %s:%d", file, e.Line)
		case file != "":
			loc = " " + file
		case e.Line > 0 && e.Column > 0:
			loc = fmt.Sprintf(" line %d:%d", e.Line, e.Column)
		case e.Line > 0:
			loc = fmt.Sprintf(" line %d", e.Line)
		}
		msg := strings.TrimRight(e.Message, "\n")
		if strings.Contains(msg, "\n") {
			fmt.Fprintf(&b, "[%s]%s\n%s\n", phase, loc, msg)
		} else {
			fmt.Fprintf(&b, "[%s]%s: %s\n", phase, loc, msg)
		}
	}
	if out := strings.TrimSpace(res.Output); out != "" {
		fmt.Fprintf(&b, "%s\n", truncateAppText(res.Output, appOutputTruncBytes))
	}
	warnings := nonEmptyWarnings(res.Warnings)
	if res.OK {
		if len(warnings) > 0 {
			fmt.Fprintf(&b, "FRONTEND LINT OK — WARNINGS (%dms)\n", res.DurationMs)
			for _, w := range warnings {
				fmt.Fprintf(&b, "- %s\n", w)
			}
		} else {
			fmt.Fprintf(&b, "FRONTEND LINT OK (%dms)\n", res.DurationMs)
		}
	} else {
		if len(warnings) > 0 {
			b.WriteString("WARNINGS:\n")
			for _, w := range warnings {
				fmt.Fprintf(&b, "- %s\n", w)
			}
		}
		fmt.Fprintf(&b, "FRONTEND LINT FAILED (%d error%s, %dms)\n", len(res.Errors), pluralS(len(res.Errors)), res.DurationMs)
	}
	if p := strings.TrimSpace(res.ScreenshotPath); p != "" {
		theme := strings.TrimSpace(res.Theme)
		if theme == "" {
			theme = "dark"
		}
		var metaParts []string
		if res.ScreenshotWidth > 0 && res.ScreenshotHeight > 0 {
			metaParts = append(metaParts, fmt.Sprintf("%dx%d", res.ScreenshotWidth, res.ScreenshotHeight))
		}
		metaParts = append(metaParts, theme)
		fmt.Fprintf(&b, "Screenshot saved: %s (%s) — call inspect_images({ paths: [%q], prompt: \"...\" }) to visually inspect the rendered UI, layout, canvas graphics, contrast, and polish.\n",
			p, strings.Join(metaParts, ", "), p)
	}
	return b.String()
}

func clampIntRange(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func (t *AppFrontendLintTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var args struct {
		Test           string          `json:"test"`
		MockRPC        json.RawMessage `json:"mock_rpc"`
		Screenshot     *bool           `json:"screenshot"`
		ScreenshotName string          `json:"screenshot_name"`
		Theme          string          `json:"theme"`
		Viewport       *struct {
			Width  *float64 `json:"width"`
			Height *float64 `json:"height"`
		} `json:"viewport"`
	}
	if err := unmarshalAppArgsStrict(raw, &args, true); err != nil {
		return core.ToolResult{}, err
	}
	mockRPC := bytes.TrimSpace(args.MockRPC)
	if len(mockRPC) > 0 && !bytes.Equal(mockRPC, []byte("null")) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(mockRPC, &obj); err != nil || obj == nil {
			return core.ToolResult{}, fmt.Errorf("mock_rpc must be a JSON object mapping RPC names to mock responses")
		}
	} else {
		mockRPC = nil
	}
	theme := strings.ToLower(strings.TrimSpace(args.Theme))
	switch theme {
	case "", "dark":
		theme = "dark"
	case "light":
	default:
		return core.ToolResult{}, fmt.Errorf("invalid theme %q: must be 'dark' or 'light'", args.Theme)
	}
	var vpW, vpH int
	if args.Viewport != nil {
		if args.Viewport.Width != nil {
			w := *args.Viewport.Width
			if math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
				return core.ToolResult{}, fmt.Errorf("viewport.width must be a positive number")
			}
			if w >= 1920 {
				vpW = 1920
			} else if w <= 320 {
				vpW = 320
			} else {
				vpW = clampIntRange(int(math.Round(w)), 320, 1920)
			}
		}
		if args.Viewport.Height != nil {
			h := *args.Viewport.Height
			if math.IsNaN(h) || math.IsInf(h, 0) || h <= 0 {
				return core.ToolResult{}, fmt.Errorf("viewport.height must be a positive number")
			}
			if h >= 1440 {
				vpH = 1440
			} else if h <= 320 {
				vpH = 320
			} else {
				vpH = clampIntRange(int(math.Round(h)), 320, 1440)
			}
		}
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}
	opts := AppFrontendLintOptions{
		Test:           args.Test,
		MockRPC:        mockRPC,
		Screenshot:     args.Screenshot,
		ScreenshotName: SanitizeAppScreenshotName(args.ScreenshotName),
		Theme:          theme,
		ViewportWidth:  vpW,
		ViewportHeight: vpH,
	}
	res, err := t.Bridge.LintFrontend(ctx, opts)
	if err != nil {
		return core.ToolResult{}, err
	}
	// Never allow raw PNG base64 bytes to leak into tool content, details, or transcript.
	res.ScreenshotBase64 = ""
	text := renderAppFrontendLintText(res)
	if progress != nil {
		progress(text)
	}
	warnings := nonEmptyWarnings(res.Warnings)
	attrs := []core.Attr{
		{Key: "ok", Value: fmt.Sprintf("%t", res.OK)},
		{Key: "duration_ms", Value: fmt.Sprintf("%d", res.DurationMs)},
	}
	if p := strings.TrimSpace(res.ScreenshotPath); p != "" {
		attrs = append(attrs, core.Attr{Key: "screenshot", Value: p})
	}
	if !res.OK {
		attrs = append(attrs, core.Attr{Key: "warning", Value: fmt.Sprintf("frontend lint failed (%d error%s)", len(res.Errors), pluralS(len(res.Errors)))})
	} else if len(warnings) > 0 {
		attrs = append(attrs, core.Attr{Key: "warning", Value: fmt.Sprintf("%d warning%s", len(warnings), pluralS(len(warnings)))})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs:   attrs,
		Details: map[string]any{
			"display": text,
			"ok":      res.OK,
			"lint":    res,
		},
	}, nil
}

/* ---------------- app_deploy ---------------- */

// AppDeployTool snapshots the verified build, starts or restarts the app service, and opens the live app.
type AppDeployTool struct {
	Bridge AppToolBridge
}

// NewAppDeployTool creates the app_deploy tool backed by b.
func NewAppDeployTool(b AppToolBridge) *AppDeployTool {
	return &AppDeployTool{Bridge: b}
}

func (*AppDeployTool) Name() string { return "app_deploy" }

func (*AppDeployTool) Description() string {
	return "Snapshot the verified build as last-known-good, boot or restart the app's background service, and switch the user view to the live running app. Call only after backend tests (if any) and frontend lint pass."
}

func (*AppDeployTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}

func (*AppDeployTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyExclusive
}

func (t *AppDeployTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var unused map[string]any
	if err := unmarshalAppArgsStrict(raw, &unused, true); err != nil {
		return core.ToolResult{}, err
	}
	if len(unused) > 0 {
		return core.ToolResult{}, fmt.Errorf("app_deploy accepts no arguments")
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}
	res, err := t.Bridge.Deploy(ctx)
	if err != nil {
		return core.ToolResult{}, err
	}

	var b strings.Builder
	switch {
	case res.PendingApproval:
		b.WriteString("DEPLOY PENDING APPROVAL")
		if res.RuntimeStatus != "" {
			fmt.Fprintf(&b, " (status: %s)", res.RuntimeStatus)
		}
		b.WriteString("\nWaiting for the user to approve the app's requested capabilities before starting.")
		if errMsg := strings.TrimSpace(res.Error); errMsg != "" {
			fmt.Fprintf(&b, "\nNote: %s", errMsg)
		}
	case res.OK:
		b.WriteString("APP DEPLOYED")
		if res.RuntimeStatus != "" {
			fmt.Fprintf(&b, " (status: %s", res.RuntimeStatus)
			if res.BuildHash != "" {
				fmt.Fprintf(&b, ", build: %s", res.BuildHash)
			}
			b.WriteString(")")
		} else if res.BuildHash != "" {
			fmt.Fprintf(&b, " (build: %s)", res.BuildHash)
		}
	default:
		b.WriteString("APP DEPLOY FAILED")
		if res.RuntimeStatus != "" {
			fmt.Fprintf(&b, " (status: %s)", res.RuntimeStatus)
		}
		if errMsg := strings.TrimSpace(res.Error); errMsg != "" {
			fmt.Fprintf(&b, ": %s", errMsg)
		}
	}
	text := b.String()
	if progress != nil {
		progress(text)
	}
	attrs := []core.Attr{
		{Key: "ok", Value: fmt.Sprintf("%t", res.OK)},
	}
	if res.RuntimeStatus != "" {
		attrs = append(attrs, core.Attr{Key: "status", Value: res.RuntimeStatus})
	}
	if res.BuildHash != "" {
		attrs = append(attrs, core.Attr{Key: "build_hash", Value: res.BuildHash})
	}
	if res.PendingApproval {
		attrs = append(attrs, core.Attr{Key: "pending_approval", Value: "true"})
	} else if !res.OK {
		attrs = append(attrs, core.Attr{Key: "warning", Value: "app deploy failed"})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs:   attrs,
		Details: map[string]any{
			"display": text,
			"ok":      res.OK,
			"deploy":  res,
		},
	}, nil
}

/* ---------------- app_server_logs ---------------- */

// AppServerLogsTool reads the trailing lines of the app's runtime log.
type AppServerLogsTool struct {
	Bridge AppToolBridge
}

// NewAppServerLogsTool creates the app_server_logs tool backed by b.
func NewAppServerLogsTool(b AppToolBridge) *AppServerLogsTool {
	return &AppServerLogsTool{Bridge: b}
}

func (*AppServerLogsTool) Name() string { return "app_server_logs" }

func (*AppServerLogsTool) Description() string {
	return "Read the most recent lines from the app's runtime server log (default 80 lines, clamped to 1..500) to diagnose runtime errors, schedule runs, or RPC issues."
}

func (*AppServerLogsTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"tail":{"type":"integer","minimum":1,"maximum":500,"default":80,"description":"Number of trailing log lines to read (default 80, clamped to 1..500)."}},"additionalProperties":false}`)
}

func (*AppServerLogsTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyRead
}

func (t *AppServerLogsTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var args struct {
		Tail *int `json:"tail"`
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := unmarshalArgs(trimmed, &args); err != nil {
			return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
		}
	}
	tail := appLogsDefaultTail
	if args.Tail != nil {
		tail = *args.Tail
		if tail < appLogsMinTail {
			tail = appLogsMinTail
		}
		if tail > appLogsMaxTail {
			tail = appLogsMaxTail
		}
	}
	if t == nil || t.Bridge == nil {
		return core.ToolResult{}, fmt.Errorf("app builder bridge unavailable")
	}
	lines, err := t.Bridge.ReadLogs(ctx, tail)
	if err != nil {
		return core.ToolResult{}, err
	}
	var text string
	if len(lines) == 0 {
		text = "(no runtime logs yet)"
	} else {
		text = truncateAppLogsTail(strings.Join(lines, "\n"), appLogsMaxBytes)
	}
	if progress != nil {
		progress(text)
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Attrs: []core.Attr{
			{Key: "lines", Value: fmt.Sprintf("%d", len(lines))},
			{Key: "tail", Value: fmt.Sprintf("%d", tail)},
		},
		Details: map[string]any{
			"display": text,
			"lines":   len(lines),
			"tail":    tail,
		},
	}, nil
}
