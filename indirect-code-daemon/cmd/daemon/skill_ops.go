package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/skills"
)

const (
	skillMaxSourceBytes        = 128 * 1024
	skillValidateMaxConcurrent = 2
	skillValidateTimeout       = 1 * time.Second
)

var (
	skillStemRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	skillExistingStemRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

func isWindowsReservedDeviceName(stem string) bool {
	switch strings.ToLower(strings.TrimSpace(stem)) {
	case "con", "prn", "aux", "nul",
		"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9":
		return true
	}
	return false
}

func validateSkillStemSyntax(stem string) error {
	if !skillStemRe.MatchString(stem) {
		return fmt.Errorf("invalid skill stem %q (must match ^[a-z0-9][a-z0-9_-]{0,63}$)", stem)
	}
	if isWindowsReservedDeviceName(stem) {
		return fmt.Errorf("skill stem %q is a reserved device name", stem)
	}
	return nil
}

func validateSkillStem(stem string) error {
	if err := validateSkillStemSyntax(stem); err != nil {
		return err
	}
	if isReservedBuiltinStem(stem) {
		return fmt.Errorf("skill stem %q is reserved by a built-in skill", stem)
	}
	return nil
}

// validateExistingSkillStemSyntax permits uppercase ASCII letters for existing
// hand-created or broken files on disk (used by skill_delete, get_skill_detail
// broken-file fallback, and skill_upsert previousStem) while still enforcing
// strict confinement and blocking Windows reserved device names.
func validateExistingSkillStemSyntax(stem string) error {
	if !skillExistingStemRe.MatchString(stem) {
		return fmt.Errorf("invalid skill stem %q (must match ^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$)", stem)
	}
	if isWindowsReservedDeviceName(stem) {
		return fmt.Errorf("skill stem %q is a reserved device name", stem)
	}
	return nil
}

func validateExistingSkillStem(stem string) error {
	if err := validateExistingSkillStemSyntax(stem); err != nil {
		return err
	}
	if isReservedBuiltinStem(stem) {
		return fmt.Errorf("skill stem %q is reserved by a built-in skill", stem)
	}
	return nil
}

func (s *wsServer) standaloneSkillsDir() string {
	if dir := skillRegistry().skillsDirPath(); dir != "" {
		return dir
	}
	if s != nil && s.dataDir != "" {
		return skillsDir(s.dataDir)
	}
	return ""
}

func (s *wsServer) skillValidateSem() chan struct{} {
	if s.skillValSem != nil {
		return s.skillValSem
	}
	return nil
}

func (s *wsServer) mutateDisabledSkills(fn func(disabled map[string]bool) error) error {
	if s == nil || s.cfg == nil {
		return fmt.Errorf("daemon config unavailable")
	}
	mu := s.cfg.writeLock()
	mu.Lock()
	defer mu.Unlock()

	cur := s.cfg.load()
	var next DaemonConfig
	if cur != nil {
		next = *cur
	} else {
		next = *defaultConfig()
	}
	disabled := cloneBoolMap(next.DisabledSkills)
	if disabled == nil {
		disabled = map[string]bool{}
	}
	if err := fn(disabled); err != nil {
		return err
	}
	// Strip false and builtin entries so DisabledSkills stays minimal and clean.
	for k, v := range disabled {
		if !v || isReservedBuiltinName(k) {
			delete(disabled, k)
		}
	}
	if len(disabled) == 0 {
		next.DisabledSkills = nil
	} else {
		next.DisabledSkills = disabled
	}
	cfgDir := s.configDir
	if cfgDir == "" {
		cfgDir = s.dataDir
	}
	if err := saveDaemonConfig(cfgDir, &next); err != nil {
		return err
	}
	s.cfg.store(&next)
	skillRegistry().setDisabledSkills(next.DisabledSkills)
	s.notifyChange("config")
	return nil
}

func ensureConfinedSkillsDir(dir string, create bool) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("skills directory unavailable")
	}
	cleanDir := filepath.Clean(dir)
	fi, err := os.Lstat(cleanDir)
	if err != nil {
		if os.IsNotExist(err) && create {
			if mkErr := os.MkdirAll(cleanDir, 0o700); mkErr != nil {
				return "", mkErr
			}
			fi, err = os.Lstat(cleanDir)
		}
		if err != nil {
			return "", err
		}
	}
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return "", fmt.Errorf("skills directory must not be a symlink")
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("skills path is not a directory")
	}
	return cleanDir, nil
}

func checkConfinedSkillFile(dir, stem string, createDir, requireRegularIfExists bool) (string, bool, error) {
	cleanDir, err := ensureConfinedSkillsDir(dir, createDir)
	if err != nil {
		return "", false, err
	}
	target := filepath.Join(cleanDir, stem+".js")
	if filepath.Dir(target) != cleanDir {
		return "", false, fmt.Errorf("skill path escapes skills directory")
	}
	fi, lerr := os.Lstat(target)
	if lerr != nil {
		if os.IsNotExist(lerr) {
			return target, false, nil
		}
		return "", false, lerr
	}
	if requireRegularIfExists {
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !fi.Mode().IsRegular() {
			return "", true, fmt.Errorf("skill file %q must be a regular file (symlinks are not allowed)", stem+".js")
		}
	}
	return target, true, nil
}

func readRegularFileBounded(path string, maxBytes int64) (string, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("file %q must be a regular file", filepath.Base(path))
	}
	if linfo.Size() > maxBytes {
		return "", fmt.Errorf("source exceeds maximum size of %d bytes", maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() {
		return "", fmt.Errorf("file %q must be a regular file", filepath.Base(path))
	}
	if finfo.Size() > maxBytes {
		return "", fmt.Errorf("source exceeds maximum size of %d bytes", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("source exceeds maximum size of %d bytes", maxBytes)
	}
	return string(data), nil
}

func collectExistingSkillModules(dir string, excludeStems ...string) map[string]string {
	out := map[string]string{}
	// Builtins are indexed first (and never overwritten by disk stems).
	builtinStems := map[string]bool{}
	for _, src := range builtinSkillSources() {
		st := skills.ModuleStem(src.Path)
		if st == "" {
			continue
		}
		out[st] = string(src.Data)
		builtinStems[strings.ToLower(st)] = true
	}
	if strings.TrimSpace(dir) == "" {
		return out
	}
	excluded := map[string]bool{}
	for _, ex := range excludeStems {
		if clean := strings.TrimSpace(ex); clean != "" {
			excluded[strings.ToLower(clean)] = true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".js") {
			continue
		}
		st := skills.ModuleStem(e.Name())
		low := strings.ToLower(st)
		if st == "" || excluded[low] || builtinStems[low] {
			continue
		}
		data, rerr := readRegularFileBounded(filepath.Join(dir, e.Name()), skillMaxSourceBytes)
		if rerr != nil {
			continue
		}
		out[st] = data
	}
	return out
}

func computeSkillWarnings(sk *skills.Skill) []string {
	warnings := []string{}
	if sk == nil {
		return warnings
	}
	if sk.Base && strings.TrimSpace(sk.Body) == "" {
		warnings = append(warnings, "base skill has an empty prompt body")
	}
	if !sk.Base && sk.Usable != "never" && strings.TrimSpace(sk.Body) == "" && len(sk.Permissions) == 0 {
		warnings = append(warnings, "skill defines neither prompt body nor tool permissions")
	}
	return warnings
}

func skillPreviewPayload(sk *skills.Skill, imports []string) map[string]any {
	usable, _ := skills.UsableValue(*sk, "")
	p := map[string]any{
		"name":        sk.Name,
		"description": sk.Description,
		"usable":      usable,
		"base":        sk.Base,
		"gated":       sk.IsGated(),
	}
	if sk.DisplayName != "" {
		p["displayName"] = sk.DisplayName
	}
	if sk.Mode != "" {
		p["mode"] = sk.Mode
	}
	if sk.ApprovalMode != "" {
		p["approvalMode"] = sk.ApprovalMode
	}
	if sk.Icon != "" {
		p["icon"] = sk.Icon
	}
	if sk.Order != 0 {
		p["order"] = sk.Order
	}
	if sk.SilentNotify {
		p["silentNotify"] = true
	}
	if len(imports) > 0 {
		p["imports"] = imports
	}
	if len(sk.Permissions) > 0 {
		p["permissions"] = sk.Permissions
	}
	return p
}

// validateStandaloneSkillCandidate runs full stem, source-size, UTF-8, QuickJS
// dry-run, reserved-name, namespace, and standalone duplicate-name validation.
func (s *wsServer) validateStandaloneSkillCandidate(stem, source, previousStem string) (*skills.Skill, []string, []string, []string) {
	var errs []string
	if err := validateSkillStem(stem); err != nil {
		errs = append(errs, err.Error())
	}
	if !utf8.ValidString(source) {
		errs = append(errs, "skill source must be valid UTF-8")
	}
	if len(source) > skillMaxSourceBytes {
		errs = append(errs, fmt.Sprintf("skill source is too large (%d bytes, max %d bytes)", len(source), skillMaxSourceBytes))
	}
	if len(errs) > 0 {
		return nil, nil, []string{}, errs
	}

	dir := s.standaloneSkillsDir()
	existing := collectExistingSkillModules(dir, stem, previousStem)
	sk, imports, err := skills.ValidateSourceWithTimeout(stem, source, existing, skillValidateTimeout)
	if err != nil {
		return nil, nil, []string{}, []string{err.Error()}
	}
	if strings.Contains(sk.Name, ":") {
		errs = append(errs, fmt.Sprintf("skill name %q cannot contain ':' (reserved for plugin namespaces)", sk.Name))
	}
	if isReservedBuiltinName(sk.Name) {
		errs = append(errs, fmt.Sprintf("skill name %q is reserved by a built-in skill", sk.Name))
	}
	// Check duplicate name collision with other standalone disk skills (excluding stem & previousStem).
	baseMap, _, _, _ := skillRegistry().allLoadedSnapshots()
	for otherName, otherSk := range baseMap {
		if otherName != sk.Name || isReservedBuiltinName(otherName) || otherSk.PluginDir != "" {
			continue
		}
		otherStem := skills.ModuleStem(otherSk.Path)
		if strings.EqualFold(otherStem, stem) || (previousStem != "" && strings.EqualFold(otherStem, previousStem)) {
			continue
		}
		errs = append(errs, fmt.Sprintf("skill name %q is already defined by skills/%s.js", sk.Name, otherStem))
		break
	}
	warnings := computeSkillWarnings(sk)
	if len(errs) > 0 {
		return nil, nil, warnings, errs
	}
	return sk, imports, warnings, nil
}

// 1. skill_validate (dispatched OFF hostLane behind skillValSem)
func (s *wsServer) onSkillValidate(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	stem := strings.TrimSpace(stringField(raw, "stem"))
	source := stringField(raw, "source")
	previousStem := strings.TrimSpace(stringField(raw, "previousStem"))

	if sem := s.skillValidateSem(); sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			s.emit(map[string]any{
				"type":      "skill_validation_result",
				"requestId": reqID,
				"hostId":    hostID,
				"ok":        false,
				"stem":      stem,
				"errors":    []string{"too many concurrent skill validations; try again shortly"},
				"warnings":  []string{},
			})
			return
		}
	}

	sk, imports, warnings, errs := s.validateStandaloneSkillCandidate(stem, source, previousStem)
	if len(errs) > 0 {
		s.emit(map[string]any{
			"type":      "skill_validation_result",
			"requestId": reqID,
			"hostId":    hostID,
			"ok":        false,
			"stem":      stem,
			"errors":    errs,
			"warnings":  warnings,
		})
		return
	}
	s.emit(map[string]any{
		"type":      "skill_validation_result",
		"requestId": reqID,
		"hostId":    hostID,
		"ok":        true,
		"stem":      stem,
		"errors":    []string{},
		"warnings":  warnings,
		"skill":     skillPreviewPayload(sk, imports),
	})
}

// 2. skill_upsert (hostLane)
func (s *wsServer) onSkillUpsert(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	stem := strings.TrimSpace(stringField(raw, "stem"))
	source := stringField(raw, "source")
	createOnly := boolField(raw, "createOnly")
	previousStem := strings.TrimSpace(stringField(raw, "previousStem"))
	var enabledPtr *bool
	if v, present := raw["enabled"]; present && v != nil {
		if b, ok := v.(bool); ok {
			enabledPtr = &b
		}
	}

	emitErr := func(errMsg string, errs []string, warnings []string) {
		ev := map[string]any{
			"type":      "skill_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "upsert",
			"stem":      stem,
			"ok":        false,
			"error":     errMsg,
		}
		if len(errs) > 0 {
			ev["errors"] = errs
		}
		if len(warnings) > 0 {
			ev["warnings"] = warnings
		}
		s.emit(ev)
	}

	if err := validateSkillStem(stem); err != nil {
		emitErr(err.Error(), []string{err.Error()}, nil)
		return
	}
	if previousStem != "" && previousStem != stem {
		if err := validateExistingSkillStem(previousStem); err != nil {
			emitErr("invalid previousStem: "+err.Error(), []string{err.Error()}, nil)
			return
		}
	}

	dir := s.standaloneSkillsDir()
	targetPath, targetExists, err := checkConfinedSkillFile(dir, stem, true, true)
	if err != nil {
		emitErr(err.Error(), []string{err.Error()}, nil)
		return
	}
	if createOnly && targetExists {
		msg := fmt.Sprintf("skill file %q already exists", stem+".js")
		emitErr(msg, []string{msg}, nil)
		return
	}
	renaming := previousStem != "" && previousStem != stem
	var prevPath string
	if renaming {
		var prevExists bool
		prevPath, prevExists, err = checkConfinedSkillFile(dir, previousStem, false, true)
		if err != nil {
			emitErr(err.Error(), []string{err.Error()}, nil)
			return
		}
		if !prevExists {
			msg := fmt.Sprintf("previous skill file %q does not exist", previousStem+".js")
			emitErr(msg, []string{msg}, nil)
			return
		}
		if targetExists {
			// Allow case-only rename on case-insensitive filesystems when targetPath
			// and prevPath refer to the exact same file; reject distinct collisions.
			sameFile := false
			if tf, err1 := os.Lstat(targetPath); err1 == nil {
				if pf, err2 := os.Lstat(prevPath); err2 == nil {
					sameFile = os.SameFile(tf, pf)
				}
			}
			if !sameFile {
				msg := fmt.Sprintf("target skill file %q already exists", stem+".js")
				emitErr(msg, []string{msg}, nil)
				return
			}
		}
	}

	// Capture any existing standalone skill name at previousStem (or stem) before
	// writing so we can clean up / carry over DisabledSkills cleanly on rename.
	oldStemForLookup := stem
	if renaming {
		oldStemForLookup = previousStem
	}
	oldName := ""
	baseMap, _, _, _ := skillRegistry().allLoadedSnapshots()
	for k, v := range baseMap {
		if !isReservedBuiltinName(k) && v.PluginDir == "" && strings.EqualFold(skills.ModuleStem(v.Path), oldStemForLookup) {
			oldName = k
			break
		}
	}

	// Dry-run validate in QuickJS BEFORE writing to disk.
	sk, _, warnings, errs := s.validateStandaloneSkillCandidate(stem, source, previousStem)
	if len(errs) > 0 {
		emitErr(errs[0], errs, warnings)
		return
	}

	// Atomic write (durable.Write creates a fresh 0600 temp file and renames,
	// breaking POSIX hardlinks from copyToSlot).
	if err := durable.Write(targetPath, []byte(source)); err != nil {
		emitErr("failed to write skill file: "+err.Error(), nil, warnings)
		return
	}
	if renaming && prevPath != "" {
		// Re-verify non-symlink regular file and ensure we never delete the newly
		// written file on a case-insensitive filesystem during a case-only rename.
		if pfi, lerr := os.Lstat(prevPath); lerr == nil && pfi.Mode().IsRegular() && pfi.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			sameFile := false
			if tfi, terr := os.Lstat(targetPath); terr == nil {
				sameFile = os.SameFile(pfi, tfi)
			}
			if !sameFile {
				_ = os.Remove(prevPath)
			}
		}
	}

	// Reload disk store FIRST so mutateDisabledSkills's config notification always
	// observes the newly written file and reload is never skipped on config error.
	skillRegistry().reload()

	usable, _ := skills.UsableValue(*sk, "")
	needDisabledSync := enabledPtr != nil ||
		(oldName != "" && oldName != sk.Name && skillRegistry().isSkillDisabled(oldName)) ||
		(usable == "never" && skillRegistry().isSkillDisabled(sk.Name))
	if needDisabledSync {
		if err := s.mutateDisabledSkills(func(disabled map[string]bool) error {
			wasDisabled := oldName != "" && disabled[oldName]
			if oldName != "" && oldName != sk.Name {
				delete(disabled, oldName)
			}
			if usable == "never" {
				delete(disabled, sk.Name)
				return nil
			}
			if enabledPtr != nil {
				if *enabledPtr {
					delete(disabled, sk.Name)
				} else {
					disabled[sk.Name] = true
				}
			} else if wasDisabled {
				disabled[sk.Name] = true
			}
			return nil
		}); err != nil {
			s.notifyChange("config")
			emitErr("skill saved, but failed to update enabled state: "+err.Error(), nil, warnings)
			return
		}
	} else {
		s.notifyChange("config")
	}

	res := map[string]any{
		"type":      "skill_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "upsert",
		"name":      sk.Name,
		"stem":      stem,
		"ok":        true,
	}
	if len(warnings) > 0 {
		res["warnings"] = warnings
	}
	s.emit(res)
}

// 3. skill_delete (hostLane)
func (s *wsServer) onSkillDelete(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	name := strings.TrimSpace(stringField(raw, "name"))
	stem := strings.TrimSpace(stringField(raw, "stem"))

	emitErr := func(msg string) {
		ev := map[string]any{
			"type":      "skill_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "delete",
			"ok":        false,
			"error":     msg,
		}
		if name != "" {
			ev["name"] = name
		}
		if stem != "" {
			ev["stem"] = stem
		}
		s.emit(ev)
	}

	if name == "" && stem == "" {
		emitErr("name or stem is required")
		return
	}

	baseMap, enabledPlugins, disabledPlugins, _ := skillRegistry().allLoadedSnapshots()
	resolvedName := name
	resolvedStem := stem

	if name != "" {
		if isReservedBuiltinName(name) {
			emitErr("built-in skills cannot be deleted")
			return
		}
		if strings.Contains(name, ":") {
			emitErr("plugin skills cannot be deleted individually; uninstall the parent plugin instead")
			return
		}
		if _, isPl := enabledPlugins[name]; isPl {
			emitErr("plugin skills cannot be deleted individually; uninstall the parent plugin instead")
			return
		}
		if _, isDisPl := disabledPlugins[name]; isDisPl {
			emitErr("plugin skills cannot be deleted individually; uninstall the parent plugin instead")
			return
		}
		if sk, ok := baseMap[name]; ok {
			if sk.PluginDir != "" {
				emitErr("plugin skills cannot be deleted individually; uninstall the parent plugin instead")
				return
			}
			resolvedStem = skills.ModuleStem(sk.Path)
		} else if resolvedStem == "" {
			emitErr(fmt.Sprintf("skill %q not found", name))
			return
		}
	} else {
		if isReservedBuiltinStem(resolvedStem) {
			emitErr("built-in skills cannot be deleted")
			return
		}
		if err := validateExistingSkillStemSyntax(resolvedStem); err != nil {
			emitErr(err.Error())
			return
		}
		for k, sk := range baseMap {
			if !isReservedBuiltinName(k) && sk.PluginDir == "" && strings.EqualFold(skills.ModuleStem(sk.Path), resolvedStem) {
				resolvedName = k
				break
			}
		}
	}

	if err := validateExistingSkillStem(resolvedStem); err != nil {
		emitErr(err.Error())
		return
	}
	dir := s.standaloneSkillsDir()
	targetPath, exists, err := checkConfinedSkillFile(dir, resolvedStem, false, true)
	if err != nil {
		emitErr(err.Error())
		return
	}
	if !exists {
		emitErr(fmt.Sprintf("skill file %q not found", resolvedStem+".js"))
		return
	}
	if err := os.Remove(targetPath); err != nil {
		emitErr("failed to delete skill file: " + err.Error())
		return
	}
	if resolvedName != "" && skillRegistry().isSkillDisabled(resolvedName) {
		_ = s.mutateDisabledSkills(func(disabled map[string]bool) error {
			delete(disabled, resolvedName)
			return nil
		})
	}
	skillRegistry().reload()
	s.notifyChange("config")

	res := map[string]any{
		"type":      "skill_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "delete",
		"stem":      resolvedStem,
		"ok":        true,
	}
	if resolvedName != "" {
		res["name"] = resolvedName
	}
	s.emit(res)
}

// 4. skill_set_enabled (hostLane)
func (s *wsServer) onSkillSetEnabled(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	name := strings.TrimSpace(stringField(raw, "name"))
	enabled := boolField(raw, "enabled")

	emitErr := func(msg string) {
		s.emit(map[string]any{
			"type":      "skill_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "set_enabled",
			"name":      name,
			"enabled":   enabled,
			"ok":        false,
			"error":     msg,
		})
	}

	if name == "" {
		emitErr("skill name is required")
		return
	}
	if isReservedBuiltinName(name) {
		emitErr("built-in skills are always enabled and cannot be disabled")
		return
	}

	baseMap, enabledPlugins, disabledPlugins, _ := skillRegistry().allLoadedSnapshots()
	var sk skills.Skill
	found := false
	inDisabledPlugin := false
	if v, ok := baseMap[name]; ok {
		sk, found = v, true
	} else if v, ok := enabledPlugins[name]; ok {
		sk, found = v, true
	} else if v, ok := disabledPlugins[name]; ok {
		sk, found = v, true
		inDisabledPlugin = true
	}
	if !found {
		emitErr(fmt.Sprintf("unknown skill %q", name))
		return
	}
	usable, err := skills.UsableValue(sk, "")
	if err != nil || usable == "never" {
		emitErr(fmt.Sprintf("base-only mixin skill %q cannot be toggled", name))
		return
	}
	if inDisabledPlugin && enabled {
		emitErr(fmt.Sprintf("cannot enable skill %q while its parent plugin %q is disabled; enable the plugin first", name, sk.PluginDir))
		return
	}

	if err := s.mutateDisabledSkills(func(disabled map[string]bool) error {
		if enabled {
			delete(disabled, name)
		} else {
			disabled[name] = true
		}
		return nil
	}); err != nil {
		emitErr("failed to persist skill state: " + err.Error())
		return
	}

	s.emit(map[string]any{
		"type":      "skill_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "set_enabled",
		"name":      name,
		"enabled":   enabled,
		"ok":        true,
	})
}

// 5. skill_set_plugin_enabled_all (hostLane)
func (s *wsServer) onSkillSetPluginEnabledAll(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	pluginDir := strings.TrimSpace(stringField(raw, "pluginDir"))
	enabled := boolField(raw, "enabled")

	emitErr := func(msg string) {
		s.emit(map[string]any{
			"type":      "skill_action_result",
			"requestId": reqID,
			"hostId":    hostID,
			"action":    "set_plugin_enabled_all",
			"pluginDir": pluginDir,
			"enabled":   enabled,
			"ok":        false,
			"error":     msg,
		})
	}

	if pluginDir == "" {
		emitErr("pluginDir is required")
		return
	}
	if s.plugins == nil {
		emitErr("plugins subsystem unavailable")
		return
	}
	snap := s.plugins.Snapshot()
	var target *resolvedPlugin
	for _, rp := range snap.Plugins {
		if rp == nil || rp.Plugin == nil || rp.Plugin.Scope == plugins.ScopeWorkspace {
			continue
		}
		if rp.Plugin.Dir == pluginDir {
			target = rp
			break
		}
	}
	if target == nil {
		emitErr(fmt.Sprintf("plugin %q not found", pluginDir))
		return
	}
	if !target.Enabled {
		emitErr(fmt.Sprintf("cannot toggle skills while plugin %q is disabled; enable the plugin first", pluginDir))
		return
	}

	_, enabledPlugins, _, _ := skillRegistry().allLoadedSnapshots()
	var skillNames []string
	for name, sk := range enabledPlugins {
		if sk.PluginDir != pluginDir {
			continue
		}
		if usable, err := skills.UsableValue(sk, ""); err != nil || usable == "never" {
			continue
		}
		skillNames = append(skillNames, name)
	}
	sort.Strings(skillNames)

	if err := s.mutateDisabledSkills(func(disabled map[string]bool) error {
		for _, name := range skillNames {
			if enabled {
				delete(disabled, name)
			} else {
				disabled[name] = true
			}
		}
		return nil
	}); err != nil {
		emitErr("failed to persist plugin skill states: " + err.Error())
		return
	}

	s.emit(map[string]any{
		"type":      "skill_action_result",
		"requestId": reqID,
		"hostId":    hostID,
		"action":    "set_plugin_enabled_all",
		"pluginDir": pluginDir,
		"enabled":   enabled,
		"ok":        true,
	})
}

// 6. get_skill_detail (hostLane)
func (s *wsServer) onGetSkillDetail(raw map[string]any) {
	reqID := stringField(raw, "requestId")
	hostID := s.hostID()
	name := strings.TrimSpace(stringField(raw, "name"))
	stem := strings.TrimSpace(stringField(raw, "stem"))

	emitErr := func(msg string) {
		s.emit(map[string]any{
			"type":      "skill_detail",
			"requestId": reqID,
			"hostId":    hostID,
			"error":     msg,
		})
	}

	if name == "" && stem == "" {
		emitErr("name or stem is required")
		return
	}

	builtins, _ := builtinSkills()
	baseMap, enabledPlugins, disabledPlugins, disabledMask := skillRegistry().allLoadedSnapshots()

	var (
		sk            skills.Skill
		found         bool
		source        string
		parentEnabled *bool
	)

	// 1. Lookup by name first.
	if name != "" {
		if v, ok := baseMap[name]; ok {
			sk, found = v, true
			if _, isB := builtins[name]; isB {
				source = "builtin"
			} else if v.PluginDir != "" {
				source = "plugin"
				t := true
				parentEnabled = &t
			} else {
				source = "global"
			}
		} else if v, ok := enabledPlugins[name]; ok {
			sk, found = v, true
			source = "plugin"
			t := true
			parentEnabled = &t
		} else if v, ok := disabledPlugins[name]; ok {
			sk, found = v, true
			source = "plugin"
			f := false
			parentEnabled = &f
		}
	}

	// 2. Fallback lookup by stem across loaded builtins & standalone skills.
	if !found && stem != "" {
		for k, v := range baseMap {
			if v.PluginDir != "" {
				continue
			}
			if strings.EqualFold(skills.ModuleStem(v.Path), stem) {
				sk, found = v, true
				if _, isB := builtins[k]; isB {
					source = "builtin"
				} else {
					source = "global"
				}
				break
			}
		}
	}

	// 3. Fallback for broken standalone disk files in skillFileErrors (by stem).
	if !found && stem != "" {
		if err := validateExistingSkillStemSyntax(stem); err != nil {
			emitErr(err.Error())
			return
		}
		if isReservedBuiltinStem(stem) {
			emitErr(fmt.Sprintf("skill %q not found", stem))
			return
		}
		dir := s.standaloneSkillsDir()
		targetPath, exists, err := checkConfinedSkillFile(dir, stem, false, true)
		if err != nil {
			emitErr(err.Error())
			return
		}
		if !exists {
			emitErr(fmt.Sprintf("skill %q not found", stem))
			return
		}
		srcCode, rerr := readRegularFileBounded(targetPath, skillMaxSourceBytes)
		if rerr != nil {
			emitErr(rerr.Error())
			return
		}
		loadErr := ""
		for _, fe := range skillFileErrorsListing() {
			if strings.EqualFold(fe.Stem, stem) {
				loadErr = fe.Error
				break
			}
		}
		detail := map[string]any{
			"name":        "",
			"stem":        stem,
			"file":        "skills/" + stem + ".js",
			"description": "",
			"usable":      "deny",
			"base":        false,
			"gated":       false,
			"source":      "global",
			"enabled":     false,
			"editable":    true,
			"deletable":   true,
			"canDisable":  false,
			"sourceCode":  srcCode,
		}
		if loadErr != "" {
			detail["loadError"] = loadErr
		}
		s.emit(map[string]any{
			"type":      "skill_detail",
			"requestId": reqID,
			"hostId":    hostID,
			"detail":    detail,
		})
		return
	}

	if !found {
		target := name
		if target == "" {
			target = stem
		}
		emitErr(fmt.Sprintf("skill %q not found", target))
		return
	}

	resolvedStem := skills.ModuleStem(sk.Path)
	if resolvedStem == "" {
		resolvedStem = sk.Name
	}
	var relFile, srcCode string
	switch source {
	case "builtin":
		relFile = "builtin/" + resolvedStem + ".js"
		if src, ok := builtinSkillSourceByName(sk.Name); ok {
			srcCode = string(src.Data)
			if len(srcCode) > skillMaxSourceBytes {
				srcCode = srcCode[:skillMaxSourceBytes]
			}
		}
	case "global":
		relFile = "skills/" + resolvedStem + ".js"
		dir := s.standaloneSkillsDir()
		targetPath, exists, err := checkConfinedSkillFile(dir, resolvedStem, false, true)
		if err != nil || !exists {
			emitErr("failed to read standalone skill source")
			return
		}
		srcCode, err = readRegularFileBounded(targetPath, skillMaxSourceBytes)
		if err != nil {
			emitErr(err.Error())
			return
		}
	case "plugin":
		relFile = "plugins/" + sk.PluginDir + "/skills/" + resolvedStem + ".js"
		srcCode = s.readPluginSkillSourceBounded(sk)
	}

	usable, _ := skills.UsableValue(sk, "")
	editable := source == "global"
	deletable := source == "global"
	canDisable := (source == "global" || source == "plugin") && usable != "never"
	effEnabled := true
	switch source {
	case "builtin":
		effEnabled = true
	case "global":
		effEnabled = !disabledMask[sk.Name]
	case "plugin":
		pEn := parentEnabled != nil && *parentEnabled
		effEnabled = pEn && !disabledMask[sk.Name]
		if usable == "never" {
			effEnabled = pEn
		}
	}

	detail := map[string]any{
		"name":        sk.Name,
		"stem":        resolvedStem,
		"file":        relFile,
		"description": sk.Description,
		"usable":      usable,
		"base":        sk.Base,
		"gated":       sk.IsGated(),
		"source":      source,
		"enabled":     effEnabled,
		"editable":    editable,
		"deletable":   deletable,
		"canDisable":  canDisable,
		"sourceCode":  srcCode,
	}
	if sk.DisplayName != "" {
		detail["displayName"] = sk.DisplayName
	}
	if sk.Mode != "" {
		detail["mode"] = sk.Mode
	}
	if sk.ApprovalMode != "" {
		detail["approvalMode"] = sk.ApprovalMode
	}
	if sk.Icon != "" {
		detail["icon"] = sk.Icon
	}
	if sk.Order != 0 {
		detail["order"] = sk.Order
	}
	if sk.SilentNotify {
		detail["silentNotify"] = true
	}
	if source == "plugin" {
		detail["pluginDir"] = sk.PluginDir
		detail["pluginName"] = sk.PluginName
		detail["pluginNs"] = sk.PluginName
		if sk.PluginDisplayName != "" {
			detail["pluginDisplayName"] = sk.PluginDisplayName
		}
		if sk.Scope != "" {
			detail["scope"] = sk.Scope
		}
		detail["parentEnabled"] = parentEnabled != nil && *parentEnabled
		detail["skillDisabled"] = disabledMask[sk.Name]
	}
	if sk.DisableSlashCommand {
		detail["disableSlashCommand"] = true
	}
	if sk.DisableModelInvocation {
		detail["disableModelInvocation"] = true
	}
	if len(sk.Requires) > 0 {
		detail["requires"] = sk.Requires
	}
	if len(sk.RequiresAny) > 0 {
		detail["requiresAny"] = sk.RequiresAny
	}
	if len(sk.Provides) > 0 {
		detail["provides"] = sk.Provides
	}
	if len(sk.Imports) > 0 {
		detail["imports"] = sk.Imports
	}
	if len(sk.Permissions) > 0 {
		detail["permissions"] = sk.Permissions
	}
	if sk.Body != "" {
		detail["body"] = sk.Body
	}

	s.emit(map[string]any{
		"type":      "skill_detail",
		"requestId": reqID,
		"hostId":    hostID,
		"detail":    detail,
	})
}

func (s *wsServer) readPluginSkillSourceBounded(sk skills.Skill) string {
	if s.plugins != nil {
		if sk.PluginDir == "" {
			return ""
		}
		snap := s.plugins.Snapshot()
		for _, rp := range snap.Plugins {
			if rp == nil || rp.Plugin == nil || rp.Plugin.Scope == plugins.ScopeWorkspace {
				continue
			}
			if rp.Plugin.Dir != sk.PluginDir {
				continue
			}
			if sk.Scope != "" && rp.Plugin.Scope != sk.Scope {
				continue
			}
			resolved, err := resolveConfinedPluginFilePath(rp.Plugin.RootDir, sk.Path)
			if err != nil {
				return ""
			}
			src, rerr := readRegularFileBounded(resolved, skillMaxSourceBytes)
			if rerr != nil {
				return ""
			}
			return src
		}
		return ""
	}
	if sk.Path != "" {
		if src, err := readRegularFileBounded(sk.Path, skillMaxSourceBytes); err == nil {
			return src
		}
	}
	return ""
}
