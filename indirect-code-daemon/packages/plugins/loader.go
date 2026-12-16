package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	ScopeBuiltin   = "builtin"
	ScopeGlobal    = "global"
	ScopeWorkspace = "workspace"

	MaxManifestBytes   = 512 * 1024
	MaxMCPConfigBytes  = 512 * 1024
	MaxHooksBytes      = 512 * 1024
	MaxLogoRasterBytes = 256 * 1024
	MaxLogoSVGBytes    = 64 * 1024
	MaxReadmeBytes     = 128 * 1024
)

var (
	// ErrPathEscape is returned when a file or symlink resolves outside the plugin root.
	ErrPathEscape = errors.New("path escapes plugin root")
	// ErrFileTooLarge is returned when a plugin asset exceeds its maximum size cap.
	ErrFileTooLarge = errors.New("file exceeds size limit")
)

// defaultLogoCandidates are checked in deterministic order when plugin.json does
// not specify an explicit "logo" relative path.
var defaultLogoCandidates = []string{
	"assets/logo.svg",
	"assets/logo.png",
	"assets/logo.webp",
	"assets/logo.jpg",
	"assets/logo.jpeg",
}

// LoadDir performs a 1-level scan of pluginsDir/<dir>/, loading every candidate
// Indirect Code plugin directory in sorted order. Hidden directories (including
// .staging-* and .backup-*) are skipped. When scope is ScopeWorkspace, symlinks
// that are broken or resolve outside pluginsDir are rejected before calling
// LoadPlugin so untrusted repositories cannot walk external directories.
// Duplicate logical plugin names within the same directory scope mark the later
// directory (lexicographically) with an Error finding so collisions are deterministic.
func LoadDir(pluginsDir, scope string) ([]*Plugin, []ValidationFinding) {
	if strings.TrimSpace(pluginsDir) == "" {
		return nil, nil
	}
	var canonPluginsDir string
	if scope == ScopeWorkspace {
		var err error
		canonPluginsDir, err = canonicalRootDir(pluginsDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, []ValidationFinding{{
				Severity: SeverityError,
				Code:     "read_plugins_dir",
				File:     pluginsDir,
				Message:  fmt.Sprintf("failed to resolve workspace plugins directory: %v", err),
			}}
		}
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []ValidationFinding{{
			Severity: SeverityError,
			Code:     "read_plugins_dir",
			File:     pluginsDir,
			Message:  fmt.Sprintf("failed to read plugins directory: %v", err),
		}}
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var (
		out      []*Plugin
		dirFinds []ValidationFinding
		seenName = map[string]string{} // logical name -> first dir
	)

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := filepath.Join(pluginsDir, name)
		isLinkOrReparse := entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0
		if scope == ScopeWorkspace && isLinkOrReparse {
			resolved, rErr := filepath.EvalSymlinks(fullPath)
			if rErr != nil {
				dirFinds = append(dirFinds, ValidationFinding{
					Severity: SeverityError,
					Code:     "broken_symlink",
					File:     name,
					Message:  fmt.Sprintf("workspace plugin symlink %q is broken: %v", name, rErr),
				})
				continue
			}
			if !isPathWithinRoot(canonPluginsDir, filepath.Clean(resolved)) {
				dirFinds = append(dirFinds, ValidationFinding{
					Severity: SeverityError,
					Code:     "symlink_escape",
					File:     name,
					Message:  fmt.Sprintf("workspace plugin symlink %q resolves outside %s", name, pluginsDir),
				})
				continue
			}
		}
		isDir := entry.IsDir()
		if !isDir && isLinkOrReparse {
			if st, statErr := os.Stat(fullPath); statErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		if !IsValidInstallDir(name) {
			dirFinds = append(dirFinds, ValidationFinding{
				Severity: SeverityError,
				Code:     "invalid_dir_name",
				File:     name,
				Message:  fmt.Sprintf("plugin directory %q is not a valid install ID", name),
			})
			continue
		}

		p := LoadPlugin(fullPath, scope, false)
		logicalName := p.EffectiveName()
		if logicalName != "" {
			if prevDir, dup := seenName[logicalName]; dup {
				p.Findings = append(p.Findings, ValidationFinding{
					Severity: SeverityError,
					Code:     "duplicate_plugin_name",
					File:     "plugin.json",
					Message:  fmt.Sprintf("plugin name %q collides with already-loaded plugin directory %q", logicalName, prevDir),
				})
			} else if !p.HasErrors() {
				seenName[logicalName] = p.Dir
			}
		}
		out = append(out, p)
	}

	return out, dirFinds
}

// LoadWorkspaceDir discovers workspace plugins under <workspaceRoot>/.indirect/plugins/
// while verifying that both .indirect and .indirect/plugins resolve strictly inside
// canonical workspaceRoot (rejecting escaping symlinks before scanning).
func LoadWorkspaceDir(workspaceRoot string) ([]*Plugin, []ValidationFinding) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil, nil
	}
	canonWS, err := canonicalRootDir(workspaceRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []ValidationFinding{{
			Severity: SeverityError,
			Code:     "invalid_workspace",
			File:     workspaceRoot,
			Message:  fmt.Sprintf("failed to resolve workspace root: %v", err),
		}}
	}
	if _, err := os.Lstat(filepath.Join(canonWS, ".indirect")); os.IsNotExist(err) {
		return nil, nil
	}
	if _, err := resolveConfinedPath(canonWS, ".indirect"); err != nil {
		return nil, []ValidationFinding{{
			Severity: SeverityError,
			Code:     "symlink_escape",
			File:     ".indirect",
			Message:  fmt.Sprintf(".indirect escapes workspace root: %v", err),
		}}
	}
	pluginsPath, err := resolveConfinedPath(canonWS, ".indirect/plugins")
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []ValidationFinding{{
			Severity: SeverityError,
			Code:     "symlink_escape",
			File:     ".indirect/plugins",
			Message:  fmt.Sprintf(".indirect/plugins escapes workspace root: %v", err),
		}}
	}
	if !isDirStat(pluginsPath) {
		return nil, nil
	}
	return LoadDir(pluginsPath, ScopeWorkspace)
}

// LoadPlugin loads and parses a single Indirect Code plugin directory using the
// native layout exclusively: plugin.json, mcp_config.json, skills/*.js,
// rules/AGENTS.md, hooks.json, README.md, and local logo asset.
func LoadPlugin(pluginRoot, scope string, strict bool) *Plugin {
	cleaned := filepath.Clean(pluginRoot)
	dir := filepath.Base(cleaned)
	if scope == "" {
		scope = ScopeGlobal
	}
	p := &Plugin{
		Dir:       dir,
		RootDir:   cleaned,
		Scope:     scope,
		IsBuiltin: scope == ScopeBuiltin,
	}

	addErr := func(code, file, msg string) {
		p.Findings = append(p.Findings, ValidationFinding{
			Severity: SeverityError, Code: code, File: file, Message: msg,
		})
	}
	addWarn := func(code, file, msg string) {
		p.Findings = append(p.Findings, ValidationFinding{
			Severity: SeverityWarning, Code: code, File: file, Message: msg,
		})
	}

	canonRoot, err := canonicalRootDir(cleaned)
	if err != nil {
		addErr("invalid_root", ".", fmt.Sprintf("cannot resolve plugin directory: %v", err))
		return p
	}
	p.RootDir = canonRoot

	// 1. plugin.json (required native manifest)
	manifestRaw, err := readConfinedFile(canonRoot, "plugin.json", MaxManifestBytes)
	if err != nil {
		if os.IsNotExist(err) {
			addErr("missing_manifest", "plugin.json", "plugin.json is required")
		} else {
			addErr("read_manifest", "plugin.json", err.Error())
		}
	} else {
		m, mFindings := ParseManifest(manifestRaw, dir, strict)
		p.Manifest = m
		p.Findings = append(p.Findings, mFindings...)
	}

	// 2. mcp_config.json (optional native MCP config)
	if mcpRaw, err := readConfinedFile(canonRoot, "mcp_config.json", MaxMCPConfigBytes); err == nil {
		cfg, mcpFindings := ParseMCPConfig(mcpRaw, "mcp_config.json", true)
		p.MCPConfig = cfg
		p.Findings = append(p.Findings, mcpFindings...)
	} else if !os.IsNotExist(err) {
		addErr("read_mcp_config", "mcp_config.json", err.Error())
	}

	// 3. skills/*.js (native QuickJS ES modules only; non-.js ignored per AGENTS.md)
	skillsDirPath := filepath.Join(canonRoot, "skills")
	if st, statErr := os.Lstat(skillsDirPath); statErr == nil {
		resolvedSkillsDir, rErr := resolveConfinedPath(canonRoot, "skills")
		if rErr != nil {
			addErr("symlink_escape", "skills", fmt.Sprintf("skills directory escapes plugin root: %v", rErr))
		} else if st.IsDir() || isDirStat(resolvedSkillsDir) {
			entries, rdErr := os.ReadDir(resolvedSkillsDir)
			if rdErr != nil {
				addErr("read_skills_dir", "skills", rdErr.Error())
			} else {
				sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
				for _, e := range entries {
					ename := e.Name()
					if strings.HasPrefix(ename, ".") || !strings.HasSuffix(ename, ".js") {
						continue
					}
					rel := path.Join("skills", ename)
					resolved, fErr := resolveConfinedRegularFile(canonRoot, rel)
					if fErr != nil {
						addErr("invalid_skill_file", rel, fErr.Error())
						continue
					}
					p.SkillFiles = append(p.SkillFiles, resolved)
				}
			}
		}
	}

	// 4. rules/AGENTS.md (Phase 1 always_on rule)
	if resolvedRule, err := resolveConfinedRegularFile(canonRoot, "rules/AGENTS.md"); err == nil {
		p.RuleFiles = append(p.RuleFiles, resolvedRule)
	} else if !os.IsNotExist(err) {
		addErr("invalid_rule_file", "rules/AGENTS.md", err.Error())
	}

	// 5. hooks.json (Phase 1 validation + hash-pinning)
	if hooksRaw, err := readConfinedFile(canonRoot, "hooks.json", MaxHooksBytes); err == nil {
		hs, hFindings := ParseHooksSummary(hooksRaw, "hooks.json")
		p.Hooks = hs
		p.Findings = append(p.Findings, hFindings...)
	} else if !os.IsNotExist(err) {
		addErr("read_hooks", "hooks.json", err.Error())
	}

	// 6. README.md (optional UI documentation; never injected into LLM prompt)
	for _, candidate := range []string{"README.md", "readme.md"} {
		resolved, rErr := resolveConfinedRegularFile(canonRoot, candidate)
		if rErr == nil {
			if st, sErr := os.Stat(resolved); sErr == nil {
				if st.Size() > MaxReadmeBytes {
					addWarn("readme_too_large", candidate, fmt.Sprintf("%s exceeds maximum size of %d bytes", candidate, MaxReadmeBytes))
				} else {
					p.HasReadme = true
					p.ReadmePath = candidate
				}
			}
			break
		} else if !os.IsNotExist(rErr) {
			addWarn("invalid_readme", candidate, rErr.Error())
			break
		}
	}

	// 7. Logo asset (explicit manifest.Logo or default assets/logo.*)
	if p.Manifest.Logo != "" {
		_, data, lErr := LoadLogo(canonRoot, p.Manifest.Logo)
		if lErr != nil {
			if strict {
				addErr("invalid_logo", p.Manifest.Logo, lErr.Error())
			} else {
				addWarn("invalid_logo", p.Manifest.Logo, lErr.Error())
			}
		} else {
			sum := sha256.Sum256(data)
			p.HasLogo = true
			p.LogoPath = p.Manifest.Logo
			p.LogoHash = hex.EncodeToString(sum[:8])
		}
	} else {
		for _, cand := range defaultLogoCandidates {
			if _, data, lErr := LoadLogo(canonRoot, cand); lErr == nil {
				sum := sha256.Sum256(data)
				p.HasLogo = true
				p.LogoPath = cand
				p.LogoHash = hex.EncodeToString(sum[:8])
				break
			}
		}
	}

	// 8. Deterministic SHA-256 digest over manifest & executable components
	if digest, dErr := ComputePluginDigest(canonRoot); dErr == nil {
		p.Digest = digest
	} else {
		addErr("digest_error", ".", dErr.Error())
	}

	return p
}

// ExpandPluginVars substitutes ${PLUGIN_ROOT}, ${PLUGIN_DATA} (only when
// isPlugin is true), and ${VAR} placeholders present in declaredVars. It NEVER
// reads ambient OS environment variables. Unknown placeholders are left intact.
func ExpandPluginVars(s, pluginRoot, pluginData string, declaredVars map[string]string, isPlugin bool) string {
	if s == "" || !strings.Contains(s, "${") {
		return s
	}
	return varRefRe.ReplaceAllStringFunc(s, func(match string) string {
		key := match[2 : len(match)-1]
		if isPlugin {
			switch key {
			case "PLUGIN_ROOT":
				if pluginRoot != "" {
					return pluginRoot
				}
				return match
			case "PLUGIN_DATA":
				if pluginData != "" {
					return pluginData
				}
				return match
			}
		}
		if declaredVars != nil {
			if val, ok := declaredVars[key]; ok {
				return val
			}
		}
		return match
	})
}

// ExpandServerConfig expands ${PLUGIN_ROOT}, ${PLUGIN_DATA} (when isPlugin),
// and declared server variables (from secretValues) into a copy of srv. It
// never reads ambient OS environment variables. It also returns sorted names of
// any declared variables missing from secretValues.
func ExpandServerConfig(srv MCPServerConfig, pluginRoot, pluginData string, secretValues map[string]string, isPlugin bool) (MCPServerConfig, []string) {
	declared := make(map[string]string, len(srv.Variables))
	var missing []string
	for _, v := range srv.Variables {
		val := ""
		if secretValues != nil {
			val = secretValues[v.Name]
		}
		if val == "" {
			missing = append(missing, v.Name)
		} else {
			declared[v.Name] = val
		}
	}
	sort.Strings(missing)

	exp := func(s string, allowPathVars bool) string {
		if allowPathVars {
			return ExpandPluginVars(s, pluginRoot, pluginData, declared, isPlugin)
		}
		return ExpandPluginVars(s, "", "", declared, false)
	}

	out := srv
	out.Command = exp(srv.Command, true)
	out.Cwd = exp(srv.Cwd, true)
	out.ServerURL = exp(srv.ServerURL, false)
	out.URL = exp(srv.URL, false)

	if len(srv.Args) > 0 {
		out.Args = make([]string, len(srv.Args))
		for i, a := range srv.Args {
			out.Args[i] = exp(a, true)
		}
	}
	if len(srv.Env) > 0 {
		out.Env = make(map[string]string, len(srv.Env))
		for k, v := range srv.Env {
			out.Env[k] = exp(v, true)
		}
	}
	if len(srv.Headers) > 0 {
		out.Headers = make(map[string]string, len(srv.Headers))
		for k, v := range srv.Headers {
			out.Headers[k] = exp(v, false)
		}
	}
	if srv.OAuth != nil {
		cp := *srv.OAuth
		cp.ClientID = exp(cp.ClientID, false)
		cp.ClientSecret = exp(cp.ClientSecret, false)
		if len(srv.OAuth.Scopes) > 0 {
			cp.Scopes = append([]string(nil), srv.OAuth.Scopes...)
		}
		out.OAuth = &cp
	}
	return out, missing
}

// ComputePluginDigest computes a deterministic SHA-256 hex digest covering
// every regular file inside pluginRoot (manifest, mcp_config.json, hooks.json,
// skills/*.js, scripts/*, etc., skipping .git). Any escaping or broken symlink
// causes an error. This guarantees that modifying any script or asset inside a
// workspace plugin (for example after git pull) invalidates Workspace Trust.
func ComputePluginDigest(pluginRoot string) (string, error) {
	canonRoot, err := canonicalRootDir(pluginRoot)
	if err != nil {
		return "", err
	}

	var relFiles []string
	entriesSeen := 0
	walkErr := filepath.WalkDir(canonRoot, func(curr string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(canonRoot, curr)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" && d.IsDir() {
			return filepath.SkipDir
		}
		entriesSeen++
		if entriesSeen > MaxArchiveFiles {
			return fmt.Errorf("%w: plugin exceeds %d entries", ErrArchiveTooLarge, MaxArchiveFiles)
		}
		relSlash := filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			resolved, rErr := filepath.EvalSymlinks(curr)
			if rErr != nil {
				return fmt.Errorf("%s: broken symlink: %w", relSlash, rErr)
			}
			resolved = filepath.Clean(resolved)
			if !isPathWithinRoot(canonRoot, resolved) {
				return fmt.Errorf("%s: %w", relSlash, ErrPathEscape)
			}
			st, sErr := os.Stat(resolved)
			if sErr != nil {
				return sErr
			}
			if st.Mode().IsRegular() {
				relFiles = append(relFiles, relSlash)
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		relFiles = append(relFiles, relSlash)
		return nil
	})
	if walkErr != nil {
		return "", walkErr
	}
	sort.Strings(relFiles)

	h := sha256.New()
	h.Write([]byte("indirect-plugin-digest-v1\n"))
	var totalBytes int64
	for _, rel := range relFiles {
		resolved, err := resolveConfinedRegularFile(canonRoot, rel)
		if err != nil {
			return "", fmt.Errorf("%s: %w", rel, err)
		}
		st, err := os.Stat(resolved)
		if err != nil {
			return "", err
		}
		totalBytes += st.Size()
		if totalBytes > MaxArchiveUncompressedBytes {
			return "", fmt.Errorf("%w: plugin exceeds %d bytes", ErrArchiveTooLarge, MaxArchiveUncompressedBytes)
		}
		f, err := os.Open(resolved)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "FILE %s %d\n", rel, st.Size())
		_, copyErr := io.Copy(h, io.LimitReader(f, st.Size()+1))
		_ = f.Close()
		if copyErr != nil {
			return "", copyErr
		}
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeWorkspaceDigests computes the SHA-256 digest map for every executable
// customization under <workspaceRoot>/.indirect/ used by Workspace Trust
// hash-pinning (.indirect/mcp_config.json, .indirect/hooks.json, and each
// plugin directory under .indirect/plugins/<dir>).
func ComputeWorkspaceDigests(workspaceRoot string) (map[string]string, error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return map[string]string{}, nil
	}
	canonWS, err := canonicalRootDir(workspaceRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}

	digests := map[string]string{}
	indirectPath := filepath.Join(canonWS, ".indirect")
	if _, err := os.Lstat(indirectPath); os.IsNotExist(err) {
		return digests, nil
	}
	if _, err := resolveConfinedPath(canonWS, ".indirect"); err != nil {
		return nil, fmt.Errorf(".indirect: %w", err)
	}

	for _, rel := range []string{".indirect/mcp_config.json", ".indirect/hooks.json"} {
		resolved, err := resolveConfinedRegularFile(canonWS, rel)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		digests[rel] = hex.EncodeToString(sum[:])
	}

	pluginsDirRel := ".indirect/plugins"
	resolvedPluginsDir, err := resolveConfinedPath(canonWS, pluginsDirRel)
	if err != nil {
		if os.IsNotExist(err) {
			return digests, nil
		}
		return nil, fmt.Errorf("%s: %w", pluginsDirRel, err)
	}
	if !isDirStat(resolvedPluginsDir) {
		return digests, nil
	}

	entries, err := os.ReadDir(resolvedPluginsDir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !IsValidInstallDir(name) {
			continue
		}
		rel := path.Join(pluginsDirRel, name)
		resolvedPlugin, pErr := resolveConfinedPath(canonWS, rel)
		if pErr != nil {
			return nil, fmt.Errorf("%s: %w", rel, pErr)
		}
		if !isDirStat(resolvedPlugin) {
			continue
		}
		d, dErr := ComputePluginDigest(resolvedPlugin)
		if dErr != nil {
			return nil, fmt.Errorf("%s: %w", rel, dErr)
		}
		digests[rel] = d
	}

	return digests, nil
}

// DigestsEqual reports whether two Workspace Trust digest maps match identically.
func DigestsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

// LoadLogo loads and validates a plugin logo relative to pluginRoot.
// Enforces path confinement (no escaping symlinks), strict size caps (<=256 KiB
// raster, <=64 KiB SVG), magic-byte sniffing for PNG/JPEG/WebP, and strict
// UTF-8 XML validation without <!DOCTYPE / <!ENTITY / script content for SVG.
func LoadLogo(pluginRoot, relPath string) (string, []byte, error) {
	if err := validateRelativeLogoPath(relPath); err != nil {
		return "", nil, err
	}
	canonRoot, err := canonicalRootDir(pluginRoot)
	if err != nil {
		return "", nil, err
	}
	cleanedRel := path.Clean(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, `/`))
	ext := strings.ToLower(path.Ext(cleanedRel))

	maxBytes := int64(MaxLogoRasterBytes)
	if ext == ".svg" {
		maxBytes = MaxLogoSVGBytes
	}

	data, err := readConfinedFile(canonRoot, cleanedRel, maxBytes)
	if err != nil {
		return "", nil, err
	}
	if len(data) == 0 {
		return "", nil, fmt.Errorf("logo %q is empty", relPath)
	}

	if ext == ".svg" {
		if err := validateSVGBytes(data); err != nil {
			return "", nil, fmt.Errorf("invalid SVG logo %q: %w", relPath, err)
		}
		return "image/svg+xml", data, nil
	}

	mime, err := sniffRasterLogoMIME(data)
	if err != nil {
		return "", nil, fmt.Errorf("invalid raster logo %q: %w", relPath, err)
	}
	return mime, data, nil
}

// LoadReadme loads the plugin's README.md (or readme.md) confined inside
// pluginRoot, enforcing the 128 KiB size cap and rejecting escaping symlinks.
func LoadReadme(pluginRoot string) (string, error) {
	canonRoot, err := canonicalRootDir(pluginRoot)
	if err != nil {
		return "", err
	}
	for _, name := range []string{"README.md", "readme.md"} {
		data, rErr := readConfinedFile(canonRoot, name, MaxReadmeBytes)
		if rErr == nil {
			return string(data), nil
		}
		if !os.IsNotExist(rErr) {
			return "", rErr
		}
	}
	return "", os.ErrNotExist
}

func sniffRasterLogoMIME(data []byte) (string, error) {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "image/png", nil
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg", nil
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", nil
	}
	return "", fmt.Errorf("unrecognized raster image header (expected PNG, JPEG, or WebP)")
}

func validateSVGBytes(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("SVG must be valid UTF-8")
	}
	// Quick case-insensitive guard before XML tokenization.
	lower := strings.ToLower(string(data))
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<!entity") {
		return fmt.Errorf("SVG must not contain <!DOCTYPE or <!ENTITY declarations")
	}

	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{} // disable custom XML entity expansion

	sawRoot := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("malformed XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			return fmt.Errorf("SVG XML directives (DOCTYPE/ENTITY) are forbidden")
		case xml.ProcInst:
			if !strings.EqualFold(strings.TrimSpace(t.Target), "xml") {
				return fmt.Errorf("SVG processing instruction <?%s?> is forbidden", t.Target)
			}
		case xml.StartElement:
			tag := strings.ToLower(t.Name.Local)
			if !sawRoot {
				if tag != "svg" {
					return fmt.Errorf("SVG root element must be <svg>, got <%s>", t.Name.Local)
				}
				sawRoot = true
			}
			switch tag {
			case "script", "foreignobject", "iframe", "embed", "object",
				"animate", "set", "animatemotion", "animatetransform",
				"handler", "listener", "style":
				return fmt.Errorf("SVG element <%s> is forbidden", t.Name.Local)
			}
			for _, attr := range t.Attr {
				aname := strings.ToLower(attr.Name.Local)
				if strings.HasPrefix(aname, "on") {
					return fmt.Errorf("SVG event handler attribute %q is forbidden", attr.Name.Local)
				}
				compact := strings.ToLower(stripASCIIWhitespaceAndControls(attr.Value))
				if hasForbiddenSVGURI(compact) {
					return fmt.Errorf("SVG attribute %q contains forbidden script/data URI", attr.Name.Local)
				}
				if aname == "href" || aname == "src" || strings.HasSuffix(aname, ":href") {
					if strings.HasPrefix(compact, "http://") || strings.HasPrefix(compact, "https://") || strings.HasPrefix(compact, "//") {
						return fmt.Errorf("SVG attribute %q must not reference external URLs", attr.Name.Local)
					}
				}
				if aname == "style" {
					if strings.Contains(compact, "url(") || strings.Contains(compact, "@import") || strings.Contains(compact, "expression(") {
						return fmt.Errorf("SVG style attribute contains forbidden url()/@import/expression()")
					}
				} else if hasExternalOrUnsafeCSSURL(compact) {
					return fmt.Errorf("SVG attribute %q contains non-fragment url() reference", attr.Name.Local)
				}
			}
		}
	}
	if !sawRoot {
		return fmt.Errorf("SVG contains no root <svg> element")
	}
	return nil
}

func stripASCIIWhitespaceAndControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasForbiddenSVGURI(compactLower string) bool {
	if strings.Contains(compactLower, "javascript:") || strings.Contains(compactLower, "vbscript:") {
		return true
	}
	for _, seg := range strings.Split(compactLower, ";") {
		if strings.HasPrefix(seg, "javascript:") || strings.HasPrefix(seg, "vbscript:") || strings.HasPrefix(seg, "data:") {
			return true
		}
	}
	return false
}

// hasExternalOrUnsafeCSSURL permits internal fragment refs like fill="url(#grad)"
// while rejecting url(http://...), url(https://...), url(//...), url(data:...), etc.
func hasExternalOrUnsafeCSSURL(compactLower string) bool {
	rem := compactLower
	for {
		idx := strings.Index(rem, "url(")
		if idx < 0 {
			return false
		}
		after := rem[idx+4:]
		after = strings.TrimLeft(after, `"'`)
		if !strings.HasPrefix(after, "#") {
			return true
		}
		rem = after
	}
}

func canonicalRootDir(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%q is not a directory", root)
	}
	return filepath.Clean(resolved), nil
}

func resolveConfinedPath(canonRoot, relSlash string) (string, error) {
	if strings.ContainsRune(relSlash, 0) {
		return "", ErrPathEscape
	}
	cleaned := path.Clean(strings.ReplaceAll(relSlash, `\`, `/`))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", ErrPathEscape
	}
	candidate := filepath.Join(canonRoot, filepath.FromSlash(cleaned))
	if _, err := os.Lstat(candidate); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	resolved = filepath.Clean(resolved)
	if !isPathWithinRoot(canonRoot, resolved) {
		return "", ErrPathEscape
	}
	return resolved, nil
}

func resolveConfinedRegularFile(canonRoot, relSlash string) (string, error) {
	resolved, err := resolveConfinedPath(canonRoot, relSlash)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", relSlash)
	}
	return resolved, nil
}

func readConfinedFile(canonRoot, relSlash string, maxBytes int64) ([]byte, error) {
	resolved, err := resolveConfinedRegularFile(canonRoot, relSlash)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if maxBytes > 0 {
		if st, err := f.Stat(); err == nil && st.Size() > maxBytes {
			return nil, fmt.Errorf("%w (%s: %d > %d bytes)", ErrFileTooLarge, relSlash, st.Size(), maxBytes)
		}
		lr := io.LimitReader(f, maxBytes+1)
		data, err := io.ReadAll(lr)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("%w (%s exceeds %d bytes)", ErrFileTooLarge, relSlash, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(f)
}

func isPathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	if filepath.IsAbs(rel) {
		return false
	}
	if runtime.GOOS == "windows" {
		// Ensure volume names match case-insensitively on Windows.
		if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(target)) {
			return false
		}
	}
	return true
}

func isDirStat(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
