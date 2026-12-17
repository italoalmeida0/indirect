package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/skills"
)

// SkillFileErrorEntry reports one broken standalone .js file under
// <slot>/skills/ so the Skills manager can surface and open/delete it.
type SkillFileErrorEntry struct {
	Stem      string `json:"stem"`
	File      string `json:"file"`
	Source    string `json:"source"`
	Editable  bool   `json:"editable"`
	Deletable bool   `json:"deletable"`
	Error     string `json:"error"`
}

// SkillTemplateEntry lists a base-only mixin module (usable: "never") that
// custom skills may import via `import base from "skill:<stem>"`.
type SkillTemplateEntry struct {
	Stem        string `json:"stem"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Mode        string `json:"mode,omitempty"`
	Source      string `json:"source"`
	Editable    bool   `json:"editable"`
	Deletable   bool   `json:"deletable"`
}

// skillStore is the daemon's per-installation skill registry: *.js skill
// definitions in <data-dir>/skills. Each daemon (each machine) owns its own
// skill files — custom skills are individual per installation. The store is
// read-mostly: reload() re-scans the directory, readers get snapshots, and
// watch() re-runs reload whenever the directory's contents change, so an
// edited or new skill file reaches the next turn and the frontend picker
// without a daemon restart.
type skillStore struct {
	mu                   sync.RWMutex
	dir                  string
	baseList             map[string]skills.Skill // builtins + standalone user skills (all loaded)
	pluginSkills         map[string]skills.Skill // enabled builtin/global plugin skills (all loaded)
	disabledPluginSkills map[string]skills.Skill // disabled builtin/global plugin skills (UI listing/detail only)
	disabled             map[string]bool         // persisted DaemonConfig.DisabledSkills (builtins always ignored)
	list                 map[string]skills.Skill // runtime-enabled merged view (builtins + enabled standalone + enabled plugin skills)
	errs                 []error
	fileErrs             []SkillFileErrorEntry
	pluginErrs           []string
	// sig is the directory signature the current list was loaded from
	// (see dirSignature); watch() reloads when it changes.
	sig string
}

// skillRegistryPtr is the process-wide store. Initialized at boot from the
// data dir; tests replace it. Before initialization it serves empty (never
// nil derefs).
//
// The pointer is atomic, not a plain package variable: request goroutines read
// the registry from the dispatch lane (sessionPayload -> skillsApprovalMode)
// while boot and tests swap it, which the race detector flags as an
// unsynchronized read. The store's own contents are guarded by its mutex.
var skillRegistryPtr atomic.Pointer[skillStore]

func init() { skillRegistryPtr.Store(&skillStore{}) }

// skillRegistry returns the current store.
func skillRegistry() *skillStore { return skillRegistryPtr.Load() }

// swapSkillRegistry installs next and returns the store it replaced (tests use
// it to restore the previous registry).
func swapSkillRegistry(next *skillStore) *skillStore { return skillRegistryPtr.Swap(next) }

// skillsDir returns the skill directory under a data dir root.
func skillsDir(dataDir string) string {
	return filepath.Join(dataDir, "skills")
}

// initFrom points the registry at <dataDir>/skills and loads it.
func (s *skillStore) initFrom(dataDir string) {
	s.mu.Lock()
	s.dir = skillsDir(dataDir)
	s.mu.Unlock()
	s.reload()
}

// reload re-scans the skill directory and rebuilds the merged view:
// embedded builtin skills first, then the disk's *.js for every name a
// builtin does not already take. Disk skills may import builtin modules by
// stem. Builtin names are RESERVED — a user
// skill with the same name as a builtin is ignored (builtins cannot be
// overridden from the skills directory) and reported as a load error.
// Parse errors are kept for listing (a hand-edited broken file must not
// crash the daemon) and returned to the caller for logging.
func (s *skillStore) reload() []error {
	s.mu.RLock()
	dir := s.dir
	s.mu.RUnlock()
	sig := dirSignature(dir)
	builtins, builtinErrs := builtinSkills()
	// Copy the builtin errors: they are a process-wide slice, and appending
	// the disk errors onto it in place would race between reloads.
	errs := append([]error(nil), builtinErrs...)
	merged := make(map[string]skills.Skill, len(builtins))
	for k, v := range builtins {
		merged[k] = v
	}
	var fileErrs []SkillFileErrorEntry
	if dir != "" {
		list, loadErrs := skills.LoadWithModules(dir, builtinSkillSources())
		errs = append(errs, loadErrs...)
		seenFileErr := map[string]bool{}
		recordFileErr := func(rawErr error) {
			if rawErr == nil {
				return
			}
			msg := sanitizeSkillErrorPath(rawErr.Error(), dir)
			stem, file, ok := parseSkillFileError(msg)
			if !ok {
				return
			}
			key := strings.ToLower(stem)
			if seenFileErr[key] {
				return
			}
			seenFileErr[key] = true
			fileErrs = append(fileErrs, SkillFileErrorEntry{
				Stem:      stem,
				File:      file,
				Source:    "global",
				Editable:  true,
				Deletable: true,
				Error:     msg,
			})
		}
		for _, e := range loadErrs {
			recordFileErr(e)
		}
		for k, v := range list {
			if _, isBuiltin := builtins[k]; isBuiltin {
				// Builtin wins: same-name user skill is ignored.
				shadowErr := fmt.Errorf("skill %s: name %q is reserved by a builtin skill; the user skill is ignored", filepath.Base(v.Path), k)
				errs = append(errs, shadowErr)
				recordFileErr(shadowErr)
				continue
			}
			merged[k] = v
		}
		sort.Slice(fileErrs, func(i, j int) bool {
			return fileErrs[i].Stem < fileErrs[j].Stem
		})
	}
	s.mu.Lock()
	s.baseList = merged
	s.errs = errs
	s.fileErrs = fileErrs
	s.sig = sig
	s.rebuildEnabledLocked()
	s.mu.Unlock()
	for _, e := range errs {
		trace("skills.load.error", map[string]any{"err": e.Error()})
	}
	return errs
}

func sanitizeSkillErrorPath(msg, dir string) string {
	if dir != "" {
		msg = strings.ReplaceAll(msg, dir+string(filepath.Separator), "skills/")
		msg = strings.ReplaceAll(msg, filepath.ToSlash(dir)+"/", "skills/")
	}
	return msg
}

func parseSkillFileError(msg string) (stem, file string, ok bool) {
	if !strings.HasPrefix(msg, "skill ") {
		return "", "", false
	}
	rest := msg[len("skill "):]
	colon := strings.Index(rest, ": ")
	if colon <= 0 {
		return "", "", false
	}
	name := strings.TrimSpace(rest[:colon])
	if !strings.HasSuffix(strings.ToLower(name), ".js") {
		return "", "", false
	}
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	stem = skills.ModuleStem(base)
	if stem == "" {
		return "", "", false
	}
	return stem, "skills/" + base, true
}

// rebuildEnabledLocked reconstructs the runtime-active s.list from loaded
// baseList + enabled pluginSkills, filtering out DisabledSkills while ensuring
// builtins remain unconditionally enabled and disabledPluginSkills never enter
// the runtime store. Caller must hold s.mu.Lock().
func (s *skillStore) rebuildEnabledLocked() {
	builtins, _ := builtinSkills()
	out := make(map[string]skills.Skill, len(s.baseList)+len(s.pluginSkills))
	for k, v := range s.baseList {
		if _, isBuiltin := builtins[k]; !isBuiltin && s.disabled[k] {
			continue
		}
		out[k] = v
	}
	for k, v := range s.pluginSkills {
		if _, exists := out[k]; exists {
			continue
		}
		if _, existsInBase := s.baseList[k]; existsInBase {
			continue
		}
		if s.disabled[k] {
			continue
		}
		out[k] = v
	}
	s.list = out
}

// setDisabledSkills updates the per-skill disable mask from DaemonConfig.
// Builtin skill names are structurally ignored so builtins are always enabled.
func (s *skillStore) setDisabledSkills(disabled map[string]bool) {
	if s == nil {
		return
	}
	clean := make(map[string]bool, len(disabled))
	for k, v := range disabled {
		if !v || isReservedBuiltinName(k) {
			continue
		}
		clean[k] = true
	}
	s.mu.Lock()
	if s.baseList == nil && len(s.list) > 0 {
		s.baseList = make(map[string]skills.Skill, len(s.list))
		for k, v := range s.list {
			if v.PluginDir == "" {
				s.baseList[k] = v
			}
		}
	}
	s.disabled = clean
	s.rebuildEnabledLocked()
	s.mu.Unlock()
}

// isSkillDisabled reports whether a non-builtin skill is individually disabled
// in DaemonConfig.DisabledSkills. Builtins always return false.
func (s *skillStore) isSkillDisabled(name string) bool {
	if s == nil || name == "" || isReservedBuiltinName(name) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.disabled[name]
}

// setPluginSkills replaces the enabled and disabled builtin/global plugin
// skills merged into the global skill registry (called by pluginsActor on
// rescan). Disabled plugin skills are kept strictly out of s.list (runtime)
// and exposed only via skillsListing / get_skill_detail.
func (s *skillStore) setPluginSkills(enabled, disabled map[string]skills.Skill, errs []string) {
	if s == nil {
		return
	}
	enCp := make(map[string]skills.Skill, len(enabled))
	for k, v := range enabled {
		enCp[k] = v
	}
	disCp := make(map[string]skills.Skill, len(disabled))
	for k, v := range disabled {
		disCp[k] = v
	}
	errCp := append([]string(nil), errs...)
	s.mu.Lock()
	if s.baseList == nil && len(s.list) > 0 {
		// Preserve test-seeded stores constructed directly as &skillStore{list: ...}.
		s.baseList = make(map[string]skills.Skill, len(s.list))
		for k, v := range s.list {
			if v.PluginDir == "" {
				s.baseList[k] = v
			}
		}
	}
	s.pluginSkills = enCp
	s.disabledPluginSkills = disCp
	s.pluginErrs = errCp
	s.rebuildEnabledLocked()
	s.mu.Unlock()
}

// allLoadedSnapshots returns copies of all loaded skill buckets (including
// individually disabled standalone skills and disabled global/builtin plugin
// skills) for UI management endpoints.
func (s *skillStore) allLoadedSnapshots() (
	baseMap map[string]skills.Skill,
	enabledPluginMap map[string]skills.Skill,
	disabledPluginMap map[string]skills.Skill,
	disabledMask map[string]bool,
) {
	if s == nil {
		return map[string]skills.Skill{}, map[string]skills.Skill{}, map[string]skills.Skill{}, map[string]bool{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	srcBase := s.baseList
	if srcBase == nil && len(s.list) > 0 {
		srcBase = s.list
	}
	baseMap = make(map[string]skills.Skill, len(srcBase))
	for k, v := range srcBase {
		baseMap[k] = v
	}
	enabledPluginMap = make(map[string]skills.Skill, len(s.pluginSkills))
	for k, v := range s.pluginSkills {
		enabledPluginMap[k] = v
	}
	disabledPluginMap = make(map[string]skills.Skill, len(s.disabledPluginSkills))
	for k, v := range s.disabledPluginSkills {
		disabledPluginMap[k] = v
	}
	disabledMask = make(map[string]bool, len(s.disabled))
	for k, v := range s.disabled {
		if v {
			disabledMask[k] = true
		}
	}
	return baseMap, enabledPluginMap, disabledPluginMap, disabledMask
}

// getLoaded looks up a skill by name across all loaded buckets (including
// disabled standalone and disabled global/builtin plugin skills).
func (s *skillStore) getLoaded(name string) (sk skills.Skill, ok bool) {
	if s == nil || name == "" {
		return skills.Skill{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v, found := s.baseList[name]; found {
		return v, true
	}
	if v, found := s.pluginSkills[name]; found {
		return v, true
	}
	if v, found := s.disabledPluginSkills[name]; found {
		return v, true
	}
	if v, found := s.list[name]; found {
		return v, true
	}
	return skills.Skill{}, false
}

// skillsDirPath returns the configured standalone skills directory path.
func (s *skillStore) skillsDirPath() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dir
}

// allWithWorkspace returns the global skill store overlaid with enabled
// workspace plugin skills when cwd belongs to a currently-trusted workspace.
func (s *skillStore) allWithWorkspace(pa *pluginsActor, cwd string) map[string]skills.Skill {
	out := s.all()
	if pa == nil || strings.TrimSpace(cwd) == "" {
		return out
	}
	trust := pa.EvaluateTrust(cwd)
	if !trust.Trusted {
		return out
	}
	snap := pa.Snapshot()
	if snap == nil || len(snap.WorkspacePluginSkills) == 0 {
		return out
	}
	// Check exact workspace key and trusted ancestor (if inherited).
	checkKeys := []string{trust.Key}
	if trust.InheritedFrom != "" {
		checkKeys = append(checkKeys, workspaceKey(trust.InheritedFrom))
	}
	for _, k := range checkKeys {
		for name, sk := range snap.WorkspacePluginSkills[k] {
			if s.isSkillDisabled(name) {
				continue
			}
			if _, exists := out[name]; !exists {
				out[name] = sk
			}
		}
	}
	return out
}

// dirSignature fingerprints the skill directory's *.js files (name, size,
// modification time). A missing or unreadable directory has the empty
// signature. Polling a signature keeps the watcher dependency-free and
// portable (no inotify/FSEvents/ReadDirectoryChanges bindings).
func dirSignature(dir string) string {
	if dir == "" {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".js") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "%s\x00%d\x00%d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
	}
	return b.String()
}

// skillWatchInterval is how often watch() fingerprints the skill directory.
var skillWatchInterval = 2 * time.Second

// watch polls the skill directory until stop closes and reloads the store
// whenever its signature changes, then calls onChange (the daemon pings the
// "config" collection so clients re-pull the skill listing). Turns resolve
// against the store on every request, so the next model call already sees
// the new definitions.
func (s *skillStore) watch(stop <-chan struct{}, onChange func()) {
	ticker := time.NewTicker(skillWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		s.mu.RLock()
		dir, last := s.dir, s.sig
		s.mu.RUnlock()
		if dirSignature(dir) == last {
			continue
		}
		errs := s.reload()
		trace("skills.reload", map[string]any{"dir": dir, "errors": len(errs)})
		if onChange != nil {
			onChange()
		}
	}
}

// get returns one skill by name.
func (s *skillStore) get(name string) (skills.Skill, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sk, ok := s.list[name]
	return sk, ok
}

// all returns a copy of the whole store.
func (s *skillStore) all() map[string]skills.Skill {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]skills.Skill, len(s.list))
	for k, v := range s.list {
		out[k] = v
	}
	return out
}

// errors returns the last load errors (for WS listing).
func (s *skillStore) loadErrors() []error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]error, len(s.errs))
	copy(out, s.errs)
	return out
}

// resolveSession computes the effective policy for one session's skill
// map under the session's own mode (rec.Options.Mode — received from the
// frontend on create/configure, canonicalized at ingestion). The daemon
// never derives the mode from the skill selection.
func (s *skillStore) resolveSession(active map[string]skills.SessionSkill, mode string) (skills.Effective, error) {
	return s.resolveSessionWithOpts(active, mode, skills.ResolveOptions{})
}

func (s *skillStore) resolveSessionWithOpts(active map[string]skills.SessionSkill, mode string, opts skills.ResolveOptions) (skills.Effective, error) {
	s.mu.RLock()
	store := s.list
	s.mu.RUnlock()
	return skills.ResolveWithOptions(store, active, mode, opts)
}

// normalizeSessionSkills relaxes one set of session skill entries into a
// persisted copy. Ingestion is PASSIVE — the frontend owns validation:
// unknown names drop silently (a deleted skill never breaks a session), a
// missing active means false, a missing usable means no session override
// (stored "", resolving to the skill file's original at resolve time), a
// present usable is stored VERBATIM (never validated or second-guessed
// here), and daemon-owned markers (once/inContext/byAI) are never
// accepted from the wire. Base-only skills (file original usable "never")
// cannot be direct selections and drop.
func (s *skillStore) normalizeSessionSkills(in map[string]skills.SessionSkill) map[string]skills.SessionSkill {
	store := s.all()
	out := make(map[string]skills.SessionSkill, len(in))
	for name, st := range in {
		sk, ok := store[name]
		if !ok {
			continue // deleted or disabled skill never breaks a session
		}
		if usable, err := skills.UsableValue(sk, ""); err == nil && usable == "never" {
			continue // base-only: invisible to the AI AND to the user
		}
		out[name] = skills.SessionSkill{Priority: st.Priority, Active: st.Active, Usable: st.Usable}
	}
	// Enforce at most ONE active base: true skill (lowest priority / name wins).
	var activeBases []string
	for name, st := range out {
		if st.Active && store[name].Base {
			activeBases = append(activeBases, name)
		}
	}
	if len(activeBases) > 1 {
		sort.Slice(activeBases, func(i, j int) bool {
			pi, pj := out[activeBases[i]].Priority, out[activeBases[j]].Priority
			if pi != pj {
				return pi < pj
			}
			return activeBases[i] < activeBases[j]
		})
		for _, extra := range activeBases[1:] {
			st := out[extra]
			if st.Usable == "" {
				delete(out, extra)
			} else {
				st.Active = false
				out[extra] = st
			}
		}
	}
	// Never persist unsatisfied gated subskills as Active: if the parent later
	// activates, a dormant Active:true entry would silently turn effective
	// without going through use_skill or approval.
	satisfied := skills.Satisfied(store, out)
	for name, st := range out {
		if !st.Active {
			continue
		}
		sk := store[name]
		if !sk.IsGated() || skills.RequirementsMet(sk, satisfied) {
			continue
		}
		if st.Usable == "" {
			delete(out, name)
		} else {
			st.Active = false
			out[name] = st
		}
	}
	// Enforce mutual exclusion: a swarm-mode session must not persist active "subagents".
	if out["swarm"].Active {
		if subSt, ok := out["subagents"]; ok && subSt.Active {
			if subSt.Usable == "" {
				delete(out, "subagents")
			} else {
				subSt.Active = false
				out["subagents"] = subSt
			}
		}
	}
	return out
}

// cloneSkillsMap deep-copies a session skill map (WAL replace events copy).
func cloneSkillsMap(in map[string]skills.SessionSkill) map[string]skills.SessionSkill {
	if in == nil {
		return nil
	}
	out := make(map[string]skills.SessionSkill, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// skillModeMatches reports whether a skill may serve a session of the given
// (canonical) mode: unpinned skills serve every mode, pinned ones only
// their own. The use_skill listing, the use_skill gate and LoadSkill all
// apply this same rule.
func skillModeMatches(sk skills.Skill, mode string) bool {
	return sk.Mode == "" || sk.Mode == canonicalSessionMode(mode)
}

// skillsDescription renders the model-facing skill listing for the
// use_skill tool description: one line per skill the AI may activate
// (effective usable ask/yolo only, matching mode, and with any gated
// requires/requiresAny parent satisfied). The system prompt never lists
// skills — the tool description is the single source. Bodies ride the
// ephemeral <skill> prefix of the turns where they are active.
func (s *skillStore) listVisibleSkillsWithStore(store map[string]skills.Skill, mode string, active map[string]skills.SessionSkill) []skills.Skill {
	return s.listVisibleSkillsForSessionWithStore(store, mode, active, SessionKindMain)
}

func (s *skillStore) listVisibleSkillsForSessionWithStore(store map[string]skills.Skill, mode string, active map[string]skills.SessionSkill, sessionKind string) []skills.Skill {
	satisfied := skills.Satisfied(store, active)
	names := make([]string, 0, len(store))
	for name := range store {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []skills.Skill
	for _, name := range names {
		sk := store[name]
		if sk.Base {
			continue // base skills are user-selected only, never AI-activatable
		}
		if sk.DisableModelInvocation {
			continue
		}
		if isSkillForbiddenForSession(name, sessionKind, active) {
			continue
		}
		if !skillModeMatches(sk, mode) {
			continue
		}
		usable, err := skills.UsableValue(sk, active[name].Usable)
		if err != nil || usable == "deny" || usable == "never" {
			continue // AI cannot activate it directly
		}
		if !skills.RequirementsMet(sk, satisfied) {
			continue // gated behind an inactive parent skill
		}
		out = append(out, sk)
	}
	return out
}

func (s *skillStore) skillsDescription(mode string, active map[string]skills.SessionSkill) string {
	return s.skillsDescriptionWithStore(s.all(), mode, active)
}

func (s *skillStore) skillsDescriptionWithStore(store map[string]skills.Skill, mode string, active map[string]skills.SessionSkill) string {
	visible := s.listVisibleSkillsWithStore(store, mode, active)
	if len(visible) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Skills available (name exactly as listed):\n")
	for _, sk := range visible {
		fmt.Fprintf(&b, "- %s: %s\n", sk.Name, sk.Description)
	}
	return b.String()
}

// newlyUnlockedSkills returns the gated subskills (sorted by name) that become
// visible and callable via use_skill in mode as a direct result of activating
// the named skill. Used to notify the model immediately inside the parent
// skill's use_skill tool_result (in addition to updating use_skill's tool
// description on the next step).
func (s *skillStore) newlyUnlockedSkills(mode string, active map[string]skills.SessionSkill, activating string) []skills.Skill {
	return s.newlyUnlockedSkillsWithStore(s.all(), mode, active, activating)
}

func (s *skillStore) newlyUnlockedSkillsWithStore(store map[string]skills.Skill, mode string, active map[string]skills.SessionSkill, activating string) []skills.Skill {
	return s.newlyUnlockedSkillsForSessionWithStore(store, mode, active, SessionKindMain, activating)
}

func (s *skillStore) newlyUnlockedSkillsForSessionWithStore(store map[string]skills.Skill, mode string, active map[string]skills.SessionSkill, sessionKind string, activating string) []skills.Skill {
	before := skills.Satisfied(store, active)
	afterActive := cloneSkillsMap(active)
	if afterActive == nil {
		afterActive = map[string]skills.SessionSkill{}
	}
	st := afterActive[activating]
	st.Active = true
	afterActive[activating] = st
	after := skills.Satisfied(store, afterActive)

	names := make([]string, 0, len(store))
	for name := range store {
		names = append(names, name)
	}
	sort.Strings(names)
	var unlocked []skills.Skill
	for _, name := range names {
		if name == activating || active[name].Active {
			continue
		}
		sk := store[name]
		if sk.Base || sk.DisableModelInvocation || !sk.IsGated() || !skillModeMatches(sk, mode) {
			continue
		}
		if isSkillForbiddenForSession(name, sessionKind, afterActive) {
			continue
		}
		usable, err := skills.UsableValue(sk, active[name].Usable)
		if err != nil || usable == "deny" || usable == "never" {
			continue
		}
		if !skills.RequirementsMet(sk, before) && skills.RequirementsMet(sk, after) {
			unlocked = append(unlocked, sk)
		}
	}
	return unlocked
}

func formatUnlockedSkillsHint(unlocked []skills.Skill) string {
	if len(unlocked) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Newly unlocked skills now available via use_skill:\n")
	for _, sk := range unlocked {
		fmt.Fprintf(&b, "- %s: %s\n", sk.Name, sk.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

// skillsListing renders the whole skill store for the config pull (the
// frontend's skill manager and session-creation picker), including disabled
// standalone skills and skills belonging to disabled global/builtin plugins.
func skillsListing() map[string]any {
	baseMap, enabledPlugins, disabledPlugins, disabledMask := skillRegistry().allLoadedSnapshots()
	builtins, _ := builtinSkills()
	out := make(map[string]any, len(baseMap)+len(enabledPlugins)+len(disabledPlugins))

	addEntry := func(name string, sk skills.Skill, source string, parentEnabled *bool) {
		usable, err := skills.UsableValue(sk, "")
		if err != nil {
			trace("skills.load.error", map[string]any{"err": err.Error()})
			return
		}
		if usable == "never" {
			return // base-only: listed in skillTemplates, never in skills
		}
		editable := source == "global"
		deletable := source == "global"
		canDisable := source == "global" || source == "plugin"
		var effEnabled bool
		switch source {
		case "builtin":
			effEnabled = true
			canDisable = false
		case "plugin":
			pEn := parentEnabled != nil && *parentEnabled
			skDis := disabledMask[name]
			effEnabled = pEn && !skDis
		default:
			effEnabled = !disabledMask[name]
		}

		entry := map[string]any{
			"name":         sk.Name,
			"description":  sk.Description,
			"enabled":      effEnabled,
			"usable":       usable,
			"mode":         sk.Mode,
			"approvalMode": sk.ApprovalMode,
			"base":         sk.Base,
			"source":       source,
			"editable":     editable,
			"deletable":    deletable,
			"canDisable":   canDisable,
		}
		if sk.Icon != "" {
			entry["icon"] = sk.Icon
		}
		if stem := skills.ModuleStem(sk.Path); stem != "" {
			entry["stem"] = stem
		}
		if sk.DisplayName != "" {
			entry["displayName"] = sk.DisplayName
		}
		if sk.Order != 0 {
			entry["order"] = sk.Order
		}
		if sk.SilentNotify {
			entry["silentNotify"] = true
		}
		if len(sk.Requires) > 0 {
			entry["requires"] = sk.Requires
		}
		if len(sk.RequiresAny) > 0 {
			entry["requiresAny"] = sk.RequiresAny
		}
		if len(sk.Provides) > 0 {
			entry["provides"] = sk.Provides
		}
		if source == "plugin" {
			entry["pluginDir"] = sk.PluginDir
			entry["pluginName"] = sk.PluginName
			entry["pluginDisplayName"] = sk.PluginDisplayName
			entry["parentEnabled"] = parentEnabled != nil && *parentEnabled
			entry["skillDisabled"] = disabledMask[name]
		}
		if sk.DisableSlashCommand {
			entry["disableSlashCommand"] = true
		}
		if sk.DisableModelInvocation {
			entry["disableModelInvocation"] = true
		}
		out[name] = entry
	}

	for name, sk := range baseMap {
		source := "global"
		if sk.PluginDir != "" {
			pEn := true
			addEntry(name, sk, "plugin", &pEn)
			continue
		}
		if _, isBuiltin := builtins[name]; isBuiltin {
			source = "builtin"
		} else if sk.Scope != "" {
			source = sk.Scope
		}
		addEntry(name, sk, source, nil)
	}
	for name, sk := range enabledPlugins {
		if _, exists := out[name]; exists {
			continue
		}
		pEn := true
		addEntry(name, sk, "plugin", &pEn)
	}
	for name, sk := range disabledPlugins {
		if _, exists := out[name]; exists {
			continue
		}
		pEn := false
		addEntry(name, sk, "plugin", &pEn)
	}
	return out
}

// skillFileErrorsListing returns structured per-file load errors for broken
// standalone .js files under <slot>/skills/. Always non-nil so JSON marshals [].
func skillFileErrorsListing() []SkillFileErrorEntry {
	store := skillRegistry()
	if store == nil {
		return []SkillFileErrorEntry{}
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if len(store.fileErrs) == 0 {
		return []SkillFileErrorEntry{}
	}
	out := make([]SkillFileErrorEntry, len(store.fileErrs))
	copy(out, store.fileErrs)
	return out
}

// skillTemplatesListing returns base-only mixin modules (`usable: "never"`)
// available for `import base from "skill:<stem>"` from standalone user skills
// (builtins + global standalone skills only; plugin modules cannot be imported
// by standalone skills and are intentionally excluded). Always non-nil so JSON
// marshals [].
func skillTemplatesListing() []SkillTemplateEntry {
	baseMap, _, _, _ := skillRegistry().allLoadedSnapshots()
	builtins, _ := builtinSkills()
	out := []SkillTemplateEntry{}

	addTemplate := func(name string, sk skills.Skill, source string) {
		usable, err := skills.UsableValue(sk, "")
		if err != nil || usable != "never" {
			return
		}
		stem := skills.ModuleStem(sk.Path)
		if stem == "" {
			stem = sk.Name
		}
		out = append(out, SkillTemplateEntry{
			Stem:        stem,
			Name:        sk.Name,
			Description: sk.Description,
			Mode:        sk.Mode,
			Source:      source,
			Editable:    source == "global",
			Deletable:   source == "global",
		})
	}
	for name, sk := range baseMap {
		if sk.PluginDir != "" {
			continue
		}
		source := "global"
		if _, isBuiltin := builtins[name]; isBuiltin {
			source = "builtin"
		}
		addTemplate(name, sk, source)
	}
	sourceRank := func(src string) int {
		if src == "builtin" {
			return 0
		}
		return 1
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := sourceRank(out[i].Source), sourceRank(out[j].Source)
		if ri != rj {
			return ri < rj
		}
		if out[i].Stem != out[j].Stem {
			return out[i].Stem < out[j].Stem
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// skillLoadErrors renders the last load errors for the config pull, so a
// broken hand-edited skill file is visible in the skill picker instead of
// silently missing. Messages name the file relative to the skill directory
// (the absolute data-dir path stays on the daemon).
func skillLoadErrors() []string {
	store := skillRegistry()
	store.mu.RLock()
	dir := store.dir
	pluginErrs := append([]string(nil), store.pluginErrs...)
	store.mu.RUnlock()
	errs := store.loadErrors()
	out := make([]string, 0, len(errs)+len(pluginErrs))
	for _, e := range errs {
		out = append(out, sanitizeSkillErrorPath(e.Error(), dir))
	}
	out = append(out, pluginErrs...)
	return out
}
