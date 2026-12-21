package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/provider"
)

// appToolBridge connects the 6 App Builder tools in packages/agent/tools to
// the daemon's appsSupervisor and gateway frontend lint endpoint.
type appToolBridge struct {
	w     *turnBridge
	appID string
	sup   *appsSupervisor
}

var _ tools.AppToolBridge = (*appToolBridge)(nil)

func newAppToolBridge(w *turnBridge) *appToolBridge {
	if w == nil || w.env.appsSup == nil || strings.TrimSpace(w.snap.appID) == "" {
		return nil
	}
	return &appToolBridge{
		w:     w,
		appID: strings.TrimSpace(w.snap.appID),
		sup:   w.env.appsSup,
	}
}

func (b *appToolBridge) UpdateStage(ctx context.Context, in tools.AppStageInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b == nil || b.sup == nil {
		return fmt.Errorf("apps supervisor unavailable")
	}
	return b.sup.UpdateBuildStage(b.appID, apps.AppBuildStageId(in.Stage), in.Label, in.Detail)
}

func (b *appToolBridge) SetManifest(ctx context.Context, in tools.AppManifestInput) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if b == nil || b.sup == nil {
		return "", false, fmt.Errorf("apps supervisor unavailable")
	}

	// Load prior record & state BEFORE saving manifest.json so omitted
	// capabilities.fs preserves previously granted/draft full-pc or folders access.
	prevRec, _ := b.sup.store.LoadApp(b.appID)
	state := b.sup.readAppState(b.appID, prevRec)

	var manifest apps.AppManifest
	if err := json.Unmarshal(in.Manifest, &manifest); err != nil {
		return "", false, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	var rawCapsCheck struct {
		Capabilities *struct {
			FS *struct {
				Mode *string `json:"mode"`
			} `json:"fs"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(in.Manifest, &rawCapsCheck)
	fsProvided := rawCapsCheck.Capabilities != nil &&
		rawCapsCheck.Capabilities.FS != nil &&
		rawCapsCheck.Capabilities.FS.Mode != nil &&
		strings.TrimSpace(*rawCapsCheck.Capabilities.FS.Mode) != ""
	if !fsProvided {
		if state.GrantedCapabilities.FS.Mode != "" && state.GrantedCapabilities.FS.Mode != apps.FsModeSandbox {
			manifest.Capabilities.FS = state.GrantedCapabilities.FS
		} else if prevRec != nil && prevRec.Manifest.Capabilities.FS.Mode != "" && prevRec.Manifest.Capabilities.FS.Mode != apps.FsModeSandbox {
			manifest.Capabilities.FS = prevRec.Manifest.Capabilities.FS
		}
	}

	// Pin manifest ID to this session's owning app ID so disk layout stays 1:1.
	manifest.ID = b.appID
	if manifest.SchemaVersion == 0 {
		manifest.SchemaVersion = apps.CurrentManifestSchemaVersion
	}
	manifest.Category = normalizeIncomingAppCategory(string(manifest.Category))
	manifest.Frontend.Entry = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(manifest.Frontend.Entry), "./"), "frontend/")
	manifest.Backend.Entry = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(manifest.Backend.Entry), "./"), "backend/")
	if strings.TrimSpace(manifest.Icon) == "" {
		manifest.Icon = "icon.svg"
	}
	if err := apps.ValidateManifest(&manifest); err != nil {
		return "", false, err
	}

	var sanitizedSVG string
	if strings.TrimSpace(in.IconSVG) != "" {
		clean, err := b.sup.store.SaveIconSVG(b.appID, in.IconSVG)
		if err != nil {
			return "", false, fmt.Errorf("icon_svg validation failed: %w", err)
		}
		sanitizedSVG = clean
		manifest.Icon = "icon.svg"
	}

	if err := b.sup.store.SaveManifest(b.appID, manifest); err != nil {
		return "", false, err
	}

	// Preserve existing user-granted permissions (including any AI revocation)
	// while keeping safe sandboxed storage granted.
	state.GrantedCapabilities.Storage = true
	if err := apps.NormalizeCapabilities(&state.GrantedCapabilities); err != nil {
		return "", false, err
	}
	pendingApproval := apps.CapabilitiesRequireApproval(manifest.Capabilities, state.GrantedCapabilities)
	if state.Phase == apps.PhaseDraft || state.Phase == apps.PhaseError {
		state.Phase = apps.PhaseBuilding
	}
	if err := b.sup.store.SaveState(b.appID, state); err != nil {
		return "", false, err
	}

	// Keep linked app_builder session title synced to the app's name.
	if state.SessionID != "" && strings.TrimSpace(manifest.Name) != "" {
		b.sup.renameLinkedSession(state.SessionID, manifest.Name)
	}

	stage := apps.BuildStageManifest
	label := "Configured " + manifest.Name
	if state.BuildProgress != nil && state.BuildProgress.Stage != "" {
		stage = state.BuildProgress.Stage
		if state.BuildProgress.Label != "" {
			label = state.BuildProgress.Label
		}
	}
	ev := map[string]any{
		"type":        "app_build_stage",
		"hostId":      b.sup.host(),
		"appId":       b.appID,
		"stage":       string(stage),
		"label":       label,
		"percent":     stageDefaultPercent(stage),
		"phase":       string(state.Phase),
		"name":        manifest.Name,
		"description": manifest.Description,
	}
	if sanitizedSVG != "" {
		ev["iconSvg"] = sanitizedSVG
	}
	b.sup.emitEvent(ev)
	b.sup.notifyApps()
	b.sup.notifySessions()

	summary := fmt.Sprintf("Saved manifest for %q (%s, backend=%s).", manifest.Name, manifest.Category, manifest.Backend.Mode)
	return summary, pendingApproval, nil
}

func appStageRank(s apps.AppBuildStageId) int {
	switch s {
	case apps.BuildStageManifest:
		return 1
	case apps.BuildStageBackend:
		return 2
	case apps.BuildStageFrontend:
		return 3
	case apps.BuildStageVerify:
		return 4
	case apps.BuildStageReady:
		return 5
	default:
		return 0
	}
}

func (b *appToolBridge) advanceStageIfEarlier(target apps.AppBuildStageId, label string) {
	if b == nil || b.sup == nil {
		return
	}
	rec, _ := b.sup.store.LoadApp(b.appID)
	st := b.sup.readAppState(b.appID, rec)
	if st.Phase != apps.PhaseBuilding {
		return
	}
	cur := apps.AppBuildStageId("")
	if st.BuildProgress != nil {
		cur = st.BuildProgress.Stage
	}
	if appStageRank(cur) < appStageRank(target) {
		_ = b.sup.UpdateBuildStage(b.appID, target, label, "")
	}
}

func (b *appToolBridge) TestBackend(ctx context.Context, testCode string) (tools.AppBackendTestResult, error) {
	if err := ctx.Err(); err != nil {
		return tools.AppBackendTestResult{}, err
	}
	if b == nil || b.sup == nil {
		return tools.AppBackendTestResult{}, fmt.Errorf("apps supervisor unavailable")
	}
	b.advanceStageIfEarlier(apps.BuildStageBackend, "Testing logic and data storage...")
	rec, err := b.sup.store.LoadApp(b.appID)
	if err != nil {
		return tools.AppBackendTestResult{}, err
	}
	appDir, err := b.sup.store.AppDir(b.appID)
	if err != nil {
		return tools.AppBackendTestResult{}, err
	}

	gwBase, gwToken, defaultModel := b.sup.gatewayAIParams()
	testCaps := rec.GrantedCapabilities
	testCaps.Storage = true
	testCaps.AI = true

	res, err := apps.TestAppBackend(ctx, apps.TestBackendConfig{
		AppID:               b.appID,
		AppDir:              appDir,
		Manifest:            rec.Manifest,
		GrantedCapabilities: testCaps,
		Secrets:   b.sup.resolveGrantedSecrets(rec.GrantedCapabilities.Secrets),
		RootDir:   b.sup.rootDir,
		DataDir:   b.sup.dataDir,
		ConfigDir: b.sup.configDir,
		TestCode:  testCode,
		Timeout:             20 * time.Second,
		GatewayBaseURL:      gwBase,
		GatewayToken:        gwToken,
		DefaultAIModel:      defaultModel,
	})
	if err != nil && !res.OK && res.Error == "" {
		res.Error = err.Error()
	}
	return tools.AppBackendTestResult{
		OK:         res.OK,
		Methods:    res.Methods,
		Schedules:  res.Schedules,
		Output:     res.Output,
		Error:      res.Error,
		DurationMs: res.DurationMs,
	}, nil
}

const (
	appLintMaxResponseBytes   = 8 << 20 // 8 MiB to accommodate PNG screenshot base64 payloads
	appPreviewMaxPNGBytes     = 4 << 20
	appPreviewMaxRetainedPNGs = 16
)

var pngMagicHeader = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

func (b *appToolBridge) savePreviewScreenshot(screenshotName, b64 string) (string, error) {
	pngBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", fmt.Errorf("invalid screenshot base64: %w", err)
	}
	if len(pngBytes) < len(pngMagicHeader) || len(pngBytes) > appPreviewMaxPNGBytes || !bytes.Equal(pngBytes[:len(pngMagicHeader)], pngMagicHeader) {
		return "", fmt.Errorf("invalid screenshot PNG header or size (%d bytes)", len(pngBytes))
	}
	appDir, err := b.sup.store.AppDir(b.appID)
	if err != nil {
		return "", err
	}
	previewDir := filepath.Join(appDir, "_preview")
	if fi, lerr := os.Lstat(previewDir); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("preview directory must not be a symlink")
	}
	if err := os.MkdirAll(previewDir, 0o700); err != nil {
		return "", err
	}
	safeName := tools.SanitizeAppScreenshotName(screenshotName)
	fileName := safeName + ".png"
	dstPath := filepath.Clean(filepath.Join(previewDir, fileName))
	if filepath.Dir(dstPath) != filepath.Clean(previewDir) {
		return "", fmt.Errorf("unsafe preview screenshot path %q", screenshotName)
	}
	if err := durable.Write(dstPath, pngBytes); err != nil {
		return "", err
	}
	prunePreviewScreenshots(previewDir, fileName, appPreviewMaxRetainedPNGs)
	return "_preview/" + fileName, nil
}

func prunePreviewScreenshots(previewDir, keepFileName string, maxKeep int) {
	if maxKeep <= 0 {
		return
	}
	entries, err := os.ReadDir(previewDir)
	if err != nil {
		return
	}
	type pngFile struct {
		name    string
		modTime time.Time
	}
	var files []pngFile
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".png") {
			continue
		}
		fi, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, pngFile{name: name, modTime: fi.ModTime()})
	}
	if len(files) <= maxKeep {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		// Always treat the newly written file as newest so it is never pruned.
		iKeep := strings.EqualFold(files[i].name, keepFileName)
		jKeep := strings.EqualFold(files[j].name, keepFileName)
		if iKeep != jKeep {
			return !iKeep
		}
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].name < files[j].name
	})
	toDelete := len(files) - maxKeep
	for i := 0; i < toDelete; i++ {
		if strings.EqualFold(files[i].name, keepFileName) {
			continue
		}
		_ = os.Remove(filepath.Join(previewDir, files[i].name))
	}
}

func (b *appToolBridge) LintFrontend(ctx context.Context, opts tools.AppFrontendLintOptions) (tools.AppFrontendLintResult, error) {
	if err := ctx.Err(); err != nil {
		return tools.AppFrontendLintResult{}, err
	}
	if b == nil || b.sup == nil || b.w == nil {
		return tools.AppFrontendLintResult{}, fmt.Errorf("app lint bridge unavailable")
	}
	b.advanceStageIfEarlier(apps.BuildStageVerify, "Checking the interface and visual preview...")
	bundle, err := b.sup.store.ReadFrontendBundle(b.appID)
	if err != nil {
		return tools.AppFrontendLintResult{}, err
	}
	if len(bundle.Files) == 0 {
		return tools.AppFrontendLintResult{
			OK: false,
			Errors: []tools.AppFrontendLintError{{
				Phase:   "compile",
				Message: "no frontend files found under frontend/ (expected frontend/App.tsx)",
			}},
		}, nil
	}

	cfg := b.w.cfg
	base, err := gatewayHTTPBaseURL(cfg.GatewayURL)
	if err != nil || base == "" || strings.TrimSpace(cfg.DaemonToken) == "" {
		return tools.AppFrontendLintResult{}, fmt.Errorf("no gateway configured for app frontend lint")
	}

	rec, _ := b.sup.store.LoadApp(b.appID)
	meta := map[string]any{"id": b.appID}
	if rec != nil {
		meta["name"] = rec.Manifest.Name
		meta["description"] = rec.Manifest.Description
		meta["capabilities"] = capabilitySummaryTokens(rec.Manifest.Capabilities)
		if rec.HasBackend {
			meta["backendStatus"] = "connected"
		} else {
			meta["backendStatus"] = "ready"
		}
	}

	captureScreenshot := true
	if opts.Screenshot != nil {
		captureScreenshot = *opts.Screenshot
	}
	theme := strings.ToLower(strings.TrimSpace(opts.Theme))
	if theme != "light" {
		theme = "dark"
	}

	reqPayload := map[string]any{
		"appId":      b.appID,
		"entry":      bundle.Entry,
		"files":      bundle.Files,
		"meta":       meta,
		"screenshot": captureScreenshot,
		"theme":      theme,
	}
	if strings.TrimSpace(opts.Test) != "" {
		reqPayload["test"] = opts.Test
	}
	if trimmedMock := bytes.TrimSpace(opts.MockRPC); len(trimmedMock) > 0 && !bytes.Equal(trimmedMock, []byte("null")) {
		reqPayload["mockRpc"] = json.RawMessage(trimmedMock)
	}
	if opts.ViewportWidth > 0 || opts.ViewportHeight > 0 {
		vp := map[string]int{}
		if opts.ViewportWidth > 0 {
			vp["width"] = opts.ViewportWidth
		}
		if opts.ViewportHeight > 0 {
			vp["height"] = opts.ViewportHeight
		}
		reqPayload["viewport"] = vp
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return tools.AppFrontendLintResult{}, err
	}

	lintCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(lintCtx, http.MethodPost, base+"/api/indirect-code/apps/lint", bytes.NewReader(body))
	if err != nil {
		return tools.AppFrontendLintResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.DaemonToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return tools.AppFrontendLintResult{}, fmt.Errorf("gateway app lint unreachable: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, appLintMaxResponseBytes))
	if err != nil {
		return tools.AppFrontendLintResult{}, fmt.Errorf("app lint response unreadable (status %d): %w", resp.StatusCode, err)
	}

	var res tools.AppFrontendLintResult
	if err := json.Unmarshal(raw, &res); err != nil {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return tools.AppFrontendLintResult{}, fmt.Errorf("bad app lint response (status %d): %v; body: %s", resp.StatusCode, err, snippet)
	}
	rawScreenshotB64 := strings.TrimSpace(res.ScreenshotBase64)
	res.ScreenshotBase64 = "" // NEVER pass raw base64 back into LLM context or transcript.

	if resp.StatusCode != http.StatusOK {
		if len(res.Errors) == 0 {
			snippet := strings.TrimSpace(string(raw))
			if len(snippet) > 300 {
				snippet = snippet[:300] + "…"
			}
			return tools.AppFrontendLintResult{}, fmt.Errorf("app lint failed (status %d): %s", resp.StatusCode, snippet)
		}
		res.OK = false
	}
	if captureScreenshot && rawScreenshotB64 != "" {
		if savedPath, saveErr := b.savePreviewScreenshot(opts.ScreenshotName, rawScreenshotB64); saveErr == nil && savedPath != "" {
			res.ScreenshotPath = savedPath
			if strings.TrimSpace(res.Theme) == "" {
				res.Theme = theme
			}
		} else {
			res.ScreenshotWidth = 0
			res.ScreenshotHeight = 0
		}
	} else {
		res.ScreenshotWidth = 0
		res.ScreenshotHeight = 0
	}
	return res, nil
}

func (b *appToolBridge) Deploy(ctx context.Context) (tools.AppDeployResult, error) {
	if err := ctx.Err(); err != nil {
		return tools.AppDeployResult{}, err
	}
	if b == nil || b.sup == nil {
		return tools.AppDeployResult{}, fmt.Errorf("apps supervisor unavailable")
	}
	return b.sup.DeployApp(ctx, b.appID)
}

func (b *appToolBridge) ReadLogs(ctx context.Context, tail int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b == nil || b.sup == nil {
		return nil, fmt.Errorf("apps supervisor unavailable")
	}
	lines, err := b.sup.ReadLogs(b.appID, tail, false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(lines))
	for _, ll := range lines {
		ts := time.UnixMilli(ll.TS).UTC().Format(time.RFC3339)
		lvl := strings.ToUpper(strings.TrimSpace(ll.Level))
		if lvl == "" {
			lvl = "INFO"
		}
		out = append(out, fmt.Sprintf("[%s] [%s] %s", ts, lvl, ll.Message))
	}
	return out, nil
}

// canonicalizeAppWritePath resolves symlinks component-by-component (including
// dangling leaf symlinks) so symlink indirection cannot bypass app_builder write guards.
func canonicalizeAppWritePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	sep := string(filepath.Separator)
	for hops := 0; hops < 40; hops++ {
		vol := filepath.VolumeName(cur)
		rest := strings.TrimPrefix(cur[len(vol):], sep)
		if runtime.GOOS == "windows" {
			rest = strings.TrimPrefix(rest, "/")
		}
		var parts []string
		if rest != "" {
			parts = strings.FieldsFunc(rest, func(r rune) bool {
				return r == filepath.Separator || (runtime.GOOS == "windows" && r == '/')
			})
		}
		built := vol + sep
		redirected := false
		for idx, part := range parts {
			if part == "" || part == "." {
				continue
			}
			cand := filepath.Join(built, part)
			fi, lerr := os.Lstat(cand)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					return filepath.Clean(filepath.Join(append([]string{built}, parts[idx:]...)...)), nil
				}
				return "", lerr
			}
			isLink := fi.Mode()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && fi.Mode()&os.ModeIrregular != 0)
			if isLink {
				target, rerr := os.Readlink(cand)
				if rerr == nil && target != "" {
					if runtime.GOOS == "windows" {
						target = strings.TrimPrefix(target, `\??\`)
						target = strings.TrimPrefix(target, `\\?\`)
						if strings.HasPrefix(strings.ToUpper(target), `UNC\`) {
							target = `\\` + target[4:]
						}
					}
					if !filepath.IsAbs(target) {
						target = filepath.Join(built, target)
					}
					if idx+1 < len(parts) {
						target = filepath.Join(append([]string{target}, parts[idx+1:]...)...)
					}
					cur = filepath.Clean(target)
					redirected = true
					break
				}
			}
			built = cand
		}
		if !redirected {
			return filepath.Clean(built), nil
		}
	}
	return "", fmt.Errorf("ELOOP: too many symlinks in %q", p)
}

func checkAppBuilderProtectedRel(base, target string) string {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return ""
	}
	relSlash := filepath.ToSlash(rel)
	parts := strings.Split(relSlash, "/")
	if len(parts) == 0 {
		return ""
	}
	first := strings.TrimRight(strings.ToLower(parts[0]), ". ")
	if first == ".meta" {
		return "Refused: .meta/ is managed exclusively by the Personal Apps daemon (use app_manifest_set, app_stage, and app_deploy instead)."
	}
	if len(parts) == 1 && (first == "manifest.json" || first == "icon.svg") {
		return "Refused: manifest.json and icon.svg must be updated via app_manifest_set (never direct write/edit) so manifest validation and SVG icon sanitization stay enforced."
	}
	return ""
}

// appBuilderMetaWriteRefusal prevents an app_builder session from modifying
// daemon-managed files (<appDir>/.meta/, manifest.json, icon.svg) directly via write/edit.
func (w *turnBridge) appBuilderMetaWriteRefusal(call provider.ToolCallBlock) string {
	if w == nil || !isAppBuilderSession(w.snap.sessionKind) {
		return ""
	}
	if call.Name != "write" && call.Name != "edit" {
		return ""
	}
	var args struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ""
	}
	rawPath := strings.TrimSpace(args.Path)
	if rawPath == "" {
		rawPath = strings.TrimSpace(args.FilePath)
	}
	if rawPath == "" {
		return ""
	}
	baseDir := strings.TrimSpace(w.sessionCWD)
	if baseDir == "" {
		baseDir = strings.TrimSpace(w.snap.cwd)
	}
	var target string
	if filepath.IsAbs(rawPath) {
		target = filepath.Clean(rawPath)
	} else if baseDir != "" {
		target = filepath.Clean(filepath.Join(baseDir, rawPath))
	} else {
		target = filepath.Clean(rawPath)
	}
	if baseDir != "" {
		if absBase, err := filepath.Abs(baseDir); err == nil {
			if absTarget, err := filepath.Abs(target); err == nil {
				if msg := checkAppBuilderProtectedRel(absBase, absTarget); msg != "" {
					return msg
				}
			}
		}
		if canonBase, err := canonicalizeAppWritePath(baseDir); err == nil {
			if canonTarget, err := canonicalizeAppWritePath(target); err == nil {
				if msg := checkAppBuilderProtectedRel(canonBase, canonTarget); msg != "" {
					return msg
				}
				// Also refuse writes targeting any sibling app's .meta directory via symlink.
				slashParts := strings.Split(strings.ToLower(filepath.ToSlash(canonTarget)), "/")
				for i := 0; i+2 < len(slashParts); i++ {
					if slashParts[i] == "apps" && slashParts[i+1] != "" && strings.TrimRight(slashParts[i+2], ". ") == ".meta" {
						return "Refused: .meta/ is managed exclusively by the Personal Apps daemon (use app_manifest_set, app_stage, and app_deploy instead)."
					}
				}
			}
		}
	}
	return ""
}
