package plugins

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	maxValidateWalkEntries   = 5000
	maxSkillFileBytes        = 512 * 1024
	warnRuleFileBytes        = 24_000
	maxValidateRuleFileBytes = 1024 * 1024 // 1 MiB hard read cap to prevent OOM
)

// ValidateDir runs full structural and security validation on a plugin
// directory before installation or in response to plugin_validate.
// When strict is true, recommended manifest metadata warnings are emitted and
// non-SemVer versions or invalid declared logos become Errors.
func ValidateDir(dir string, strict bool) (*Plugin, []ValidationFinding) {
	p := LoadPlugin(dir, ScopeGlobal, strict)
	if p == nil {
		return nil, []ValidationFinding{{
			Severity: SeverityError,
			Code:     "load_failed",
			File:     dir,
			Message:  "failed to load plugin directory",
		}}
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

	canonRoot, err := canonicalRootDir(p.RootDir)
	if err != nil {
		return p, p.Findings
	}

	// Verify no symlinks anywhere inside the plugin tree escape canonRoot.
	count := 0
	walkErr := filepath.WalkDir(canonRoot, func(curr string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			rel, _ := filepath.Rel(canonRoot, curr)
			addErr("walk_error", filepath.ToSlash(rel), wErr.Error())
			return nil
		}
		count++
		if count > maxValidateWalkEntries {
			addErr("too_many_files", ".", fmt.Sprintf("plugin directory exceeds %d entries", maxValidateWalkEntries))
			return fs.SkipAll
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			rel, _ := filepath.Rel(canonRoot, curr)
			resolved, rErr := EvalPath(curr)
			if rErr != nil {
				addErr("broken_symlink", filepath.ToSlash(rel), fmt.Sprintf("broken symlink: %v", rErr))
				return nil
			}
			if !isPathWithinRoot(canonRoot, filepath.Clean(resolved)) {
				addErr("symlink_escape", filepath.ToSlash(rel), "symlink points outside plugin root")
			}
		}
		return nil
	})
	if walkErr != nil {
		addErr("walk_error", ".", walkErr.Error())
	}

	// Verify discovered skill .js files are valid UTF-8 and bounded in size.
	for _, skillPath := range p.SkillFiles {
		rel, _ := filepath.Rel(canonRoot, skillPath)
		relSlash := filepath.ToSlash(rel)
		data, rErr := readConfinedFile(canonRoot, relSlash, maxSkillFileBytes)
		if rErr != nil {
			addErr("invalid_skill_file", relSlash, rErr.Error())
			continue
		}
		if !utf8.Valid(data) {
			addErr("invalid_skill_utf8", relSlash, "skill .js file must be valid UTF-8")
		}
	}

	// Verify rule file UTF-8 with a bounded read cap, and warn if it exceeds the 24 KB prompt cap.
	for _, rulePath := range p.RuleFiles {
		rel, _ := filepath.Rel(canonRoot, rulePath)
		relSlash := filepath.ToSlash(rel)
		data, rErr := readConfinedFile(canonRoot, relSlash, maxValidateRuleFileBytes)
		if rErr != nil {
			addErr("invalid_rule_file", relSlash, rErr.Error())
			continue
		}
		if !utf8.Valid(data) {
			addErr("invalid_rule_utf8", relSlash, "rule file must be valid UTF-8")
		}
		if len(data) > warnRuleFileBytes {
			addWarn("rule_file_truncated", relSlash, fmt.Sprintf("rule file is %d bytes (will be truncated at %d bytes in prompt)", len(data), warnRuleFileBytes))
		}
	}

	// Warn when a plugin has no components at all (no MCPs, skills, rules, hooks).
	hasMCP := p.MCPConfig != nil && len(p.MCPConfig.MCPServers) > 0
	hasSkills := len(p.SkillFiles) > 0
	hasRules := len(p.RuleFiles) > 0
	hasHooks := p.Hooks != nil && p.Hooks.HandlerCount > 0
	if !hasMCP && !hasSkills && !hasRules && !hasHooks {
		addWarn("empty_plugin", "plugin.json", "plugin declares no MCP servers, skills, rules, or hooks")
	}

	// In strict mode, flag any non-kebab-case install directory if manifest didn't override.
	if strict && strings.TrimSpace(p.Manifest.Name) == "" {
		// ParseManifest already emitted missing_name error in strict mode.
	}

	return p, p.Findings
}
