// Package skills loads agent skills written as JavaScript modules. A skill
// file is a .js ES module whose default export describes the skill:
//
//	export default {
//	  name: "review",
//	  description: "Strict read-only code review.",
//	  usable: "ask",           // deny (default) | never | ask | yolo
//	  mode: "agentic",         // optional: agentic | talk
//	  approvalMode: "ask",     // optional: ask | yolo
//	  provides: ["review"],    // optional: extra identities satisfied when active
//	  requires: ["parent"],    // optional: ALL listed skills/identities must be active
//	  requiresAny: ["a", "b"], // optional: AT LEAST ONE listed skill/identity must be active
//	  permissions: {
//	    read: "inherit",
//	    edit: "deny",
//	    widget_set: { policy: "inherit", args: { src_file: "deny" } },
//	  },
//	  body: `...prompt text injected inside <skill>...</skill>...`,
//	};
//
// Skills compose in JavaScript, with JavaScript. `import base from
// "skill:agentic_base"` links another skill module into the same VM (the
// only import scheme that resolves), and the module decides what to keep:
//
//	import base from "skill:agentic_base";
//
//	export default {
//	  ...base,
//	  name: "review",
//	  description: "Strict read-only code review.",
//	  permissions: { ...base.permissions, edit: "deny", write: "deny" },
//	  body: base.body + "\n" + `Review only. Never edit.`,
//	};
//
// There is no `inherit` key and no Go-side merge: spread, concatenation and
// template literals ARE the composition, so what a skill contains is exactly
// what its module evaluated to. Go only decodes the resulting object.
//
// JavaScript runs restricted and pure inside QuickJS: one fresh runtime and
// context per module graph, imports limited to `skill:<name>` modules, no
// filesystem, network, process, os/io or package access, no way to compile
// code (eval, Function and the derived constructors are removed), graph
// cycle and size limits, a per-graph timeout and a plain-data snapshot
// boundary. A broken or hostile .js file is dropped with a load error —
// never a crash: a hand-edited skill must not take the daemon down. Only
// .js modules are skills; any other file in the directory is ignored.
package skills

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/qjs"
)

// Policy is how a tool (or one of its argument keys) may run.
type Policy string

const (
	// PolicyDeny removes the tool from the model-facing registry.
	PolicyDeny Policy = "deny"
	// PolicyInherit follows the skill chain's resolved approval mode.
	PolicyInherit Policy = "inherit"
	// PolicyAsk forces human approval even when the chain resolves to yolo.
	PolicyAsk Policy = "ask"
	// PolicyYolo runs without approval even when the chain resolves to ask.
	PolicyYolo Policy = "yolo"
)

// PermSpec is one tool's permission entry: a tool-level policy plus optional
// per-argument-key overrides. Overrides scope to ARGUMENT KEYS only — they
// decide whether the tool may use that argument at all, never inspect the
// argument's value or content.
type PermSpec struct {
	Policy Policy            `json:"policy"`
	Args   map[string]Policy `json:"args,omitempty"`
}

// Skill is one loaded skill definition. Body is the prompt text injected
// inside the <skill></skill> tag.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Usable is the skill file's ORIGINAL activation policy: ask (human
	// approval), yolo (free use), deny (AI-hidden and blocked from
	// use_skill, but the user may still activate it from the frontend) or
	// never (base-only: not even the user sees it — it only contributes
	// when another module imports it and spreads its values). There is no
	// file-level "inherit" value: if the module omits the key, the original
	// is deny. "inherit" exists only at session level, where it means "use
	// this original" (no override).
	Usable string `json:"usable,omitempty"`
	// Mode is the skill's declared base mode ("agentic" or "talk"; empty =
	// unpinned). The FRONTEND derives the session mode from the primary
	// skill and sends it on create/configure; the daemon never derives it,
	// but uses this field to keep other-mode skills out of the model's
	// use_skill listing.
	Mode string `json:"mode,omitempty"`
	// ApprovalMode is "ask" or "yolo"; empty inherits (default "ask" for
	// the first skill in the priority queue).
	ApprovalMode string `json:"approvalMode,omitempty"`
	// Base marks this skill as a mutually exclusive session base skill (at most
	// one active per session). Base skills must declare mode ("agentic"|"talk"),
	// usable: "deny", and cannot carry gating requirements.
	Base bool `json:"base,omitempty"`
	// Icon is an optional normalized icon identifier ("lucide:<name>" or
	// "mdi:<name>"). Bare names normalize to "lucide:<name>".
	Icon string `json:"icon,omitempty"`
	// DisplayName is an optional user-facing label override (max 64 runes).
	DisplayName string `json:"displayName,omitempty"`
	// Order is an optional sort hint for UI listings (0..10000, default 0).
	Order int `json:"order,omitempty"`
	// SilentNotify suppresses chat-level activation/deactivation notices for
	// skills whose behavior is already signaled elsewhere (e.g. learning).
	SilentNotify bool `json:"silentNotify,omitempty"`
	// Imports records the sorted, deduplicated `skill:` module stems imported
	// when evaluating this skill. Daemon-populated only; never accepted as a
	// JS export key.
	Imports []string `json:"imports,omitempty"`
	// Provides lists optional capability or parent identities this skill
	// satisfies when active (in addition to its own Name). Because skills
	// compose via plain JS spread, a base module like generative_ui_talk can
	// publish `provides: ["generative_ui", "generative_ui_talk"]` and any
	// module that spreads it (e.g. talk) automatically satisfies those
	// requirements without Go-side merging.
	Provides []string `json:"provides,omitempty"`
	// Requires lists skill names or provided identities that must ALL be
	// active for this skill to be visible in use_skill, activatable, or
	// effective.
	Requires []string `json:"requires,omitempty"`
	// RequiresAny lists skill names or provided identities where AT LEAST
	// ONE must be active for this skill to be visible in use_skill,
	// activatable, or effective. May be combined with Requires (both apply).
	RequiresAny []string `json:"requiresAny,omitempty"`
	// Permissions doubles as the tool GRANT list: a tool listed here with
	// any policy except deny is granted by this skill (the base registry
	// carries only the mode's auto tools). deny still blocks.
	Permissions map[string]PermSpec `json:"permissions,omitempty"`
	Body        string              `json:"body"`
	Path        string              `json:"path,omitempty"`
	// Optional plugin provenance & invocation metadata (set for plugin-bundled skills).
	PluginDir              string `json:"pluginDir,omitempty"`
	PluginName             string `json:"pluginName,omitempty"`
	PluginDisplayName      string `json:"pluginDisplayName,omitempty"`
	Scope                  string `json:"scope,omitempty"` // "builtin" | "global" | "workspace"
	DisableSlashCommand    bool   `json:"disableSlashCommand,omitempty"`
	DisableModelInvocation bool   `json:"disableModelInvocation,omitempty"`
}

// IsGated reports whether this skill has conditional parent requirements
// (requires or requiresAny).
func (s Skill) IsGated() bool {
	return len(s.Requires) > 0 || len(s.RequiresAny) > 0
}

// Source is one in-memory JavaScript skill module: Path is the
// display/identity path used in errors and as the module stem, Data is the
// module source.
type Source struct {
	Path string
	Data []byte
}

// moduleTimeout bounds one module evaluation, requires included. Tests
// shrink it to prove a runaway module cannot stall the daemon.
var moduleTimeout = qjs.DefaultTimeout

// Parse loads one standalone JavaScript skill. It can compute freely, but
// a `skill:` import has no other module to resolve against — cross-skill
// imports need one of the set loaders below.
func Parse(filename string, data []byte) (Skill, error) {
	list, errs := LoadSet([]Source{{Path: filename, Data: data}}, nil)
	for _, sk := range list {
		return sk, nil
	}
	if len(errs) > 0 {
		return Skill{}, errs[0]
	}
	return Skill{}, fmt.Errorf("skill %s: no skill returned", filepath.Base(filename))
}

// LoadSet evaluates one set of skill modules. Roots become skills in the
// result (keyed by declared name; on duplicate names the first file in
// sorted order wins and the others are reported). Modules are extra sources
// — the builtin layer disk skills may import — and never appear in the
// result. Invalid files are reported and skipped.
func LoadSet(roots, modules []Source) (map[string]Skill, []error) {
	return newSkillLoader(roots, modules).load()
}

// Load parses every top-level *.js in dir. A missing directory is an empty
// store, not an error. Other extensions are ignored entirely.
func Load(dir string) (map[string]Skill, []error) {
	return LoadWithModules(dir, nil)
}

// LoadWithModules is Load plus extra module sources (the builtin layer).
func LoadWithModules(dir string, modules []Source) (map[string]Skill, []error) {
	roots, errs, ok := readDirSources(dir)
	if !ok {
		return map[string]Skill{}, errs
	}
	list, loadErrs := LoadSet(roots, modules)
	return list, append(errs, loadErrs...)
}

// LoadPluginSkills loads top-level *.js skills from a plugin's skillsDir using
// the pure QuickJS sandbox. `skill:` imports resolve builtins plus sibling .js
// modules inside the same plugin. Returned skills are namespaced as
// "<pluginName>:<stem>" and tagged with plugin provenance metadata.
func LoadPluginSkills(pluginDir, pluginName, pluginDisplayName, scope, skillsDir string, builtins []Source) (map[string]Skill, []error) {
	roots, errs, ok := readDirSources(skillsDir)
	if !ok {
		return map[string]Skill{}, errs
	}
	loaded, loadErrs := LoadPluginSkillSources(pluginDir, pluginName, pluginDisplayName, scope, roots, builtins)
	return loaded, append(errs, loadErrs...)
}

// LoadPluginSkillSources evaluates in-memory plugin skill sources (used by
// LoadPluginSkills and embedded builtin plugins).
func LoadPluginSkillSources(pluginDir, pluginName, pluginDisplayName, scope string, roots, builtins []Source) (map[string]Skill, []error) {
	if len(roots) == 0 {
		return map[string]Skill{}, nil
	}
	ns := strings.TrimSpace(pluginName)
	if ns == "" {
		ns = strings.TrimSpace(pluginDir)
	}
	rawSkills, errs := LoadSet(roots, builtins)
	out := make(map[string]Skill, len(rawSkills))
	// Process deterministically by raw skill name.
	keys := make([]string, 0, len(rawSkills))
	for k := range rawSkills {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sk := rawSkills[k]
		stem := moduleStem(sk.Path)
		if stem == "" {
			stem = sk.Name
		}
		namespaced := stem
		if ns != "" {
			namespaced = ns + ":" + stem
		}
		sk.Name = namespaced
		sk.PluginDir = pluginDir
		sk.PluginName = ns
		sk.PluginDisplayName = pluginDisplayName
		sk.Scope = scope
		if _, dup := out[namespaced]; dup {
			errs = append(errs, fmt.Errorf("skill %s: duplicate namespaced plugin skill %q", displayBase(sk.Path), namespaced))
			continue
		}
		out[namespaced] = sk
	}
	return out, errs
}

const (
	maxSkillFilesPerDir      = 256
	maxTotalSkillSourceBytes = 16 << 20
)

func readSkillFileBounded(p string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("skill %s: must be a regular file (got %s)", filepath.Base(p), linfo.Mode().Type())
	}
	if linfo.Size() > maxBytes {
		return nil, fmt.Errorf("skill %s: source too large (%d bytes, max %d)", filepath.Base(p), linfo.Size(), maxBytes)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("skill %s: must be a regular file (got %s)", filepath.Base(p), finfo.Mode().Type())
	}
	if finfo.Size() > maxBytes {
		return nil, fmt.Errorf("skill %s: source too large (%d bytes, max %d)", filepath.Base(p), finfo.Size(), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("skill %s: source too large (%d bytes, max %d)", filepath.Base(p), len(data), maxBytes)
	}
	return data, nil
}

// readDirSources reads the top-level *.js files of an OS directory.
// ok=false means "no store here": a missing dir (empty, no error) or an
// unreadable one (the error rides errs).
func readDirSources(dir string) (roots []Source, errs []error, ok bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, false
		}
		return nil, []error{err}, false
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !isSkillFile(e.Name()) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) > maxSkillFilesPerDir {
		errs = append(errs, fmt.Errorf("skills directory %s has too many .js files (%d, max %d)", dir, len(names), maxSkillFilesPerDir))
		names = names[:maxSkillFilesPerDir]
	}
	roots = make([]Source, 0, len(names))
	var totalBytes int64
	for _, name := range names {
		p := filepath.Join(dir, name)
		data, err := readSkillFileBounded(p, qjs.MaxSourceBytes)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		totalBytes += int64(len(data))
		if totalBytes > maxTotalSkillSourceBytes {
			errs = append(errs, fmt.Errorf("skill %s: skills directory exceeds total source budget (%d bytes)", name, maxTotalSkillSourceBytes))
			break
		}
		roots = append(roots, Source{Path: p, Data: data})
	}
	return roots, errs, true
}

// isSkillFile reports whether name is a JavaScript skill module.
func isSkillFile(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".js")
}

// ModuleStem returns the stem that names a module in a `skill:` import specifier.
func ModuleStem(p string) string {
	return moduleStem(p)
}

// moduleStem is the stem that names a module in an import specifier.
func moduleStem(p string) string {
	base := displayBase(p)
	if strings.HasSuffix(strings.ToLower(base), ".js") {
		return base[:len(base)-len(".js")]
	}
	return base
}

// displayBase is the file label used in errors, for OS and FS paths alike.
func displayBase(p string) string {
	base := pathpkg.Base(strings.ReplaceAll(p, "\\", "/"))
	if base == "." || base == "/" || base == "" {
		return p
	}
	return base
}

// decodeSkill validates one module's returned snapshot into a Skill. The
// rules mirror the retired frontmatter contract: name and description are
// required; usable has no file-level "inherit" and defaults to deny;
// mode/approvalMode are closed enums; a listed tool or argument key must
// carry an explicit policy; unknown keys are errors. Keys starting with
// "_" are private composition metadata and are ignored everywhere — bases
// can publish values for combos without polluting the skill schema.
// approvalMode/permissions may sit at the top level (canonical) or under a
// nested `tools` object (the old frontmatter grouping), never both.
func decodeSkill(path string, v any, permKeyOrder ...string) (Skill, error) {
	file := displayBase(path)
	top, ok := v.(map[string]any)
	if !ok {
		return Skill{}, fmt.Errorf("skill %s: module must export one object, got %s", file, snapshotType(v))
	}
	allowed := map[string]bool{
		"name": true, "description": true, "usable": true, "mode": true,
		"approvalMode": true, "provides": true, "requires": true, "requiresAny": true,
		"permissions": true, "tools": true, "body": true,
		"disableSlashCommand": true, "disableModelInvocation": true,
		"base": true, "icon": true, "displayName": true, "order": true,
		"silentNotify": true,
	}
	for key := range top {
		if strings.HasPrefix(key, "_") {
			continue
		}
		if key == "inherit" {
			return Skill{}, fmt.Errorf(
				"skill %s: `inherit` was removed: import the base module and spread it, "+
					"e.g. import base from \"skill:agentic_base\"; export default { ...base, name: %q, ... }",
				file, moduleStem(file))
		}
		if !allowed[key] {
			return Skill{}, fmt.Errorf("skill %s: unknown key %q (allowed: name, description, usable, mode, approvalMode, base, icon, displayName, order, silentNotify, provides, requires, requiresAny, permissions, tools, body, disableSlashCommand, disableModelInvocation)", file, key)
		}
	}

	var err error
	sk := Skill{Path: path}
	if sk.Name, err = stringField(top, "name", file); err != nil {
		return Skill{}, err
	}
	if strings.TrimSpace(sk.Name) == "" {
		return Skill{}, fmt.Errorf("skill %s: key 'name' is required", file)
	}
	if sk.Description, err = stringField(top, "description", file); err != nil {
		return Skill{}, err
	}
	if strings.TrimSpace(sk.Description) == "" {
		return Skill{}, fmt.Errorf("skill %s: key 'description' is required", file)
	}
	if _, present := top["usable"]; present {
		if sk.Usable, err = stringField(top, "usable", file); err != nil {
			return Skill{}, err
		}
		if err := checkEnum("usable", sk.Usable, []string{"deny", "never", "ask", "yolo"}); err != nil {
			return Skill{}, fmt.Errorf("skill %s: %v (there is no file-level \"inherit\"; omit the key for deny)", file, err)
		}
	} else {
		sk.Usable = "deny" // no usable key in the skill file: deny original
	}
	if _, present := top["mode"]; present {
		if sk.Mode, err = stringField(top, "mode", file); err != nil {
			return Skill{}, err
		}
		if sk.Mode != "agentic" && sk.Mode != "talk" {
			return Skill{}, fmt.Errorf("skill %s: `mode` must be agentic or talk, got %q", file, sk.Mode)
		}
	}
	if sk.Provides, err = stringListField(top, "provides", file); err != nil {
		return Skill{}, err
	}
	if sk.Requires, err = stringListField(top, "requires", file); err != nil {
		return Skill{}, err
	}
	if sk.RequiresAny, err = stringListField(top, "requiresAny", file); err != nil {
		return Skill{}, err
	}
	approval, hasApproval := top["approvalMode"]
	perms, hasPerms := top["permissions"]
	if toolsVal, present := top["tools"]; present {
		tools, ok := toolsVal.(map[string]any)
		if !ok {
			return Skill{}, fmt.Errorf("skill %s: `tools` must be an object, got %s", file, snapshotType(toolsVal))
		}
		for key := range tools {
			if strings.HasPrefix(key, "_") {
				continue
			}
			if key != "approvalMode" && key != "permissions" {
				return Skill{}, fmt.Errorf("skill %s: unknown key %q under `tools` (allowed: approvalMode, permissions)", file, key)
			}
		}
		if v, ok := tools["approvalMode"]; ok {
			if hasApproval {
				return Skill{}, fmt.Errorf("skill %s: `approvalMode` is defined both at top level and under `tools`", file)
			}
			approval, hasApproval = v, true
		}
		if v, ok := tools["permissions"]; ok {
			if hasPerms {
				return Skill{}, fmt.Errorf("skill %s: `permissions` is defined both at top level and under `tools`", file)
			}
			perms, hasPerms = v, true
		}
	}
	if hasApproval {
		s, ok := approval.(string)
		if !ok {
			return Skill{}, fmt.Errorf("skill %s: `approvalMode` must be a string, got %s", file, snapshotType(approval))
		}
		if err := checkEnum("approvalMode", s, []string{"ask", "yolo"}); err != nil {
			return Skill{}, fmt.Errorf("skill %s: %v", file, err)
		}
		sk.ApprovalMode = s
	}
	if hasPerms {
		if sk.Permissions, err = decodePermissions(perms, file, permKeyOrder); err != nil {
			return Skill{}, err
		}
	}
	if _, present := top["body"]; present {
		if sk.Body, err = stringField(top, "body", file); err != nil {
			return Skill{}, err
		}
	}
	if sk.DisableSlashCommand, err = boolField(top, "disableSlashCommand", file); err != nil {
		return Skill{}, err
	}
	if sk.DisableModelInvocation, err = boolField(top, "disableModelInvocation", file); err != nil {
		return Skill{}, err
	}
	if sk.Base, err = boolField(top, "base", file); err != nil {
		return Skill{}, err
	}
	if sk.SilentNotify, err = boolField(top, "silentNotify", file); err != nil {
		return Skill{}, err
	}
	if _, present := top["icon"]; present {
		rawIcon, err := stringField(top, "icon", file)
		if err != nil {
			return Skill{}, err
		}
		normIcon, err := validateIcon(rawIcon, file)
		if err != nil {
			return Skill{}, err
		}
		sk.Icon = normIcon
	}
	if _, present := top["displayName"]; present {
		rawDN, err := stringField(top, "displayName", file)
		if err != nil {
			return Skill{}, err
		}
		dn, err := validateDisplayName(rawDN, file)
		if err != nil {
			return Skill{}, err
		}
		sk.DisplayName = dn
	}
	if _, present := top["order"]; present {
		ord, err := intRangeField(top, "order", 0, 10000, file)
		if err != nil {
			return Skill{}, err
		}
		sk.Order = ord
	}
	if sk.Base {
		if sk.Mode != "agentic" && sk.Mode != "talk" {
			return Skill{}, fmt.Errorf("skill %s: base skills must declare `mode: \"agentic\"` or `mode: \"talk\"`", file)
		}
		if sk.Usable != "deny" {
			if sk.Usable == "never" {
				return Skill{}, fmt.Errorf("skill %s: base skills cannot have `usable: \"never\"` (set `usable: \"deny\"` when extending `skill:agentic_base` or `skill:talk_base`, or omit `base: true` for a mixin)", file)
			}
			return Skill{}, fmt.Errorf("skill %s: base skills must have `usable: \"deny\"`, got %q (set `base: false` if creating an add-on skill that extends a base skill)", file, sk.Usable)
		}
		if sk.IsGated() {
			return Skill{}, fmt.Errorf("skill %s: base skills cannot declare `requires` or `requiresAny`", file)
		}
	}
	sk.Body = strings.TrimRight(strings.ReplaceAll(sk.Body, "\r\n", "\n"), "\n")
	return sk, nil
}

var iconNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?$`)

func validateIcon(raw, file string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	if len(s) > 64 {
		return "", fmt.Errorf("skill %s: key \"icon\" must be at most 64 bytes, got %d", file, len(s))
	}
	if strings.Contains(s, ":") {
		prefix, name, _ := strings.Cut(s, ":")
		if (prefix != "lucide" && prefix != "mdi") || !iconNameRe.MatchString(name) {
			return "", fmt.Errorf("skill %s: invalid icon %q (must be a bare icon name or start with \"lucide:\" or \"mdi:\" using lowercase letters, digits, and hyphens)", file, raw)
		}
		return prefix + ":" + name, nil
	}
	if !iconNameRe.MatchString(s) {
		return "", fmt.Errorf("skill %s: invalid icon %q (must use lowercase letters, digits, and hyphens, without leading or trailing hyphens)", file, raw)
	}
	norm := "lucide:" + s
	if len(norm) > 64 {
		return "", fmt.Errorf("skill %s: key \"icon\" normalized length exceeds 64 bytes", file)
	}
	return norm, nil
}

func validateDisplayName(raw, file string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > 64 {
		return "", fmt.Errorf("skill %s: key \"displayName\" must be at most 64 characters", file)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("skill %s: key \"displayName\" must not contain control characters", file)
		}
	}
	return s, nil
}

func intRangeField(top map[string]any, key string, minVal, maxVal int, file string) (int, error) {
	v, present := top[key]
	if !present {
		return 0, nil
	}
	f, ok := v.(float64)
	if !ok {
		return 0, fmt.Errorf("skill %s: key %q must be a number, got %s", file, key, snapshotType(v))
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, fmt.Errorf("skill %s: key %q must be an integer between %d and %d, got %v", file, key, minVal, maxVal, f)
	}
	n := int(f)
	if n < minVal || n > maxVal {
		return 0, fmt.Errorf("skill %s: key %q must be between %d and %d, got %d", file, key, minVal, maxVal, n)
	}
	return n, nil
}

// snapshotType names a decoded snapshot value in error messages.
func snapshotType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func stringField(top map[string]any, key, file string) (string, error) {
	v, present := top[key]
	if !present {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("skill %s: key %q must be a string, got %s", file, key, snapshotType(v))
	}
	return s, nil
}

func boolField(top map[string]any, key, file string) (bool, error) {
	v, present := top[key]
	if !present {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("skill %s: key %q must be a boolean, got %s", file, key, snapshotType(v))
	}
	return b, nil
}

func stringListField(top map[string]any, key, file string) ([]string, error) {
	v, present := top[key]
	if !present {
		return nil, nil
	}
	raw, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("skill %s: key %q must be an array of strings, got %s", file, key, snapshotType(v))
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for i, elem := range raw {
		s, ok := elem.(string)
		if !ok {
			return nil, fmt.Errorf("skill %s: %s[%d] must be a string, got %s", file, key, i, snapshotType(elem))
		}
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return nil, fmt.Errorf("skill %s: %s[%d] must not be empty", file, key, i)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out, nil
}

func checkEnum(what, value string, allowed []string) error {
	for _, a := range allowed {
		if value == a {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s, got %q", what, strings.Join(allowed, "|"), value)
}

// decodePermissions reads the permissions map: tool name to permission
// entry. Each entry is a policy string, or an object with `policy` plus
// argument-key policies — in an `args` object, as direct keys of the spec
// object, or both merged (a module may compose specs from a base, so the
// two forms can meet; conflicting policies for one argument are an error).
// Keys starting with "_" are private composition metadata.
func decodePermissions(v any, file string, keyOrder []string) (map[string]PermSpec, error) {
	raw, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("skill %s: `permissions` must be an object, got %s", file, snapshotType(v))
	}
	out := make(map[string]PermSpec, len(raw))
	ordered := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, k := range keyOrder {
		if _, exists := raw[k]; exists && !seen[k] {
			seen[k] = true
			ordered = append(ordered, k)
		}
	}
	if len(ordered) < len(raw) {
		rest := make([]string, 0, len(raw)-len(ordered))
		for k := range raw {
			if !seen[k] {
				rest = append(rest, k)
			}
		}
		sort.Strings(rest)
		// When order is unavailable, ensure legacy keys apply before canonical run_code.
		for _, legacy := range []string{"python", "exec_script"} {
			for i, k := range rest {
				if k == legacy {
					ordered = append(ordered, k)
					rest = append(rest[:i], rest[i+1:]...)
					break
				}
			}
		}
		ordered = append(ordered, rest...)
	}
	for _, tool := range ordered {
		entry := raw[tool]
		if strings.HasPrefix(tool, "_") {
			continue
		}
		if tool == "" {
			return nil, fmt.Errorf("skill %s: permission tool names must not be empty", file)
		}
		spec, err := decodePermSpec(entry, file, tool)
		if err != nil {
			return nil, err
		}
		out[tool] = spec
		// Legacy aliases map cleanly onto canonical "run_code" in JS property order,
		// so both `{ ...base.permissions, exec_script: "yolo" }` and
		// `{ ...legacy.permissions, run_code: "deny" }` preserve JS spread precedence.
		if tool == "exec_script" || tool == "python" {
			out["run_code"] = spec
		}
	}
	return out, nil
}

// snapshotPermissionKeyOrder extracts the exact key order of the `permissions`
// object (top-level or nested under `tools`) from the QuickJS JSON snapshot so
// legacy aliases obey JS object-spread precedence.
func snapshotPermissionKeyOrder(snapshot string) []string {
	extractObjectKeys := func(raw []byte) []string {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		tok, err := dec.Token()
		if err != nil || tok != json.Delim('{') {
			return nil
		}
		var keys []string
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return keys
			}
			if k, ok := kTok.(string); ok {
				keys = append(keys, k)
			}
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return keys
			}
		}
		return keys
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(snapshot), &top); err != nil {
		return nil
	}
	if pRaw, ok := top["permissions"]; ok && len(pRaw) > 0 {
		return extractObjectKeys(pRaw)
	}
	if tRaw, ok := top["tools"]; ok && len(tRaw) > 0 {
		var toolsObj map[string]json.RawMessage
		if err := json.Unmarshal(tRaw, &toolsObj); err == nil {
			if pRaw, ok := toolsObj["permissions"]; ok && len(pRaw) > 0 {
				return extractObjectKeys(pRaw)
			}
		}
	}
	return nil
}

// decodePermSpec reads one permission entry: a policy string, or an object
// with `policy` plus argument-key policies. A listed tool or argument key
// must carry an explicit policy — that is what makes an entry a GRANT.
func decodePermSpec(entry any, file, tool string) (PermSpec, error) {
	if s, ok := entry.(string); ok {
		if err := checkEnum("policy for tool "+tool, s, []string{"deny", "inherit", "ask", "yolo"}); err != nil {
			return PermSpec{}, fmt.Errorf("skill %s: %v (a listed tool must carry a value; leave the key out to inherit)", file, err)
		}
		return PermSpec{Policy: Policy(s)}, nil
	}
	spec, ok := entry.(map[string]any)
	if !ok {
		return PermSpec{}, fmt.Errorf("skill %s: permission for tool %q must be a policy string or an object, got %s", file, tool, snapshotType(entry))
	}
	policyRaw, present := spec["policy"]
	if !present {
		return PermSpec{}, fmt.Errorf("skill %s: permission for tool %q must carry a `policy` value (leave the tool out to inherit)", file, tool)
	}
	policy, ok := policyRaw.(string)
	if !ok {
		return PermSpec{}, fmt.Errorf("skill %s: policy for tool %q must be a string, got %s", file, tool, snapshotType(policyRaw))
	}
	if err := checkEnum("policy for tool "+tool, policy, []string{"deny", "inherit", "ask", "yolo"}); err != nil {
		return PermSpec{}, fmt.Errorf("skill %s: %v", file, err)
	}
	out := PermSpec{Policy: Policy(policy)}
	args := map[string]Policy{}
	if rawArgs, hasArgs := spec["args"]; hasArgs {
		inner, ok := rawArgs.(map[string]any)
		if !ok {
			return PermSpec{}, fmt.Errorf("skill %s: `args` for tool %q must be an object, got %s", file, tool, snapshotType(rawArgs))
		}
		for arg, raw := range inner {
			if strings.HasPrefix(arg, "_") {
				continue
			}
			p, err := decodeArgPolicy(raw, file, tool, arg)
			if err != nil {
				return PermSpec{}, err
			}
			args[arg] = p
		}
	}
	// a module may compose specs from a base, so direct argument keys and an `args`
	// object can meet on one entry; equal policies collapse, conflicting
	// ones are an error rather than a silent winner.
	for key, raw := range spec {
		if key == "policy" || key == "args" || strings.HasPrefix(key, "_") {
			continue
		}
		p, err := decodeArgPolicy(raw, file, tool, key)
		if err != nil {
			return PermSpec{}, err
		}
		if existing, dup := args[key]; dup && existing != p {
			return PermSpec{}, fmt.Errorf("skill %s: argument %q of tool %q has conflicting policies %q and %q", file, key, tool, existing, p)
		}
		args[key] = p
	}
	if _, hasArgs := spec["args"]; hasArgs || len(args) > 0 {
		out.Args = args
	}
	return out, nil
}

// decodeArgPolicy reads one argument-key policy: an explicit value always,
// never a value inspection.
func decodeArgPolicy(v any, file, tool, arg string) (Policy, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("skill %s: policy for argument %q of tool %q must be a string, got %s", file, arg, tool, snapshotType(v))
	}
	if err := checkEnum("policy for argument "+arg+" of tool "+tool, s, []string{"deny", "inherit", "ask", "yolo"}); err != nil {
		return "", fmt.Errorf("skill %s: %v (a listed argument must carry a value; leave the key out to inherit)", file, err)
	}
	return Policy(s), nil
}

// moduleSource is one module in the resolution set.
type moduleSource struct {
	src  Source
	stem string
}

// skillLoader evaluates one set of skill modules. Cross-module imports are
// resolved by specifier: `skill:<stem>` names another module by its file
// stem (agentic_base.js is `skill:agentic_base`). The engine owns the graph
// (one VM per root, imports linked into the same context), so this loader
// only maps specifiers to sources — it never merges skill objects.
// Single-goroutine by construction: the QuickJS loader callback runs on the
// same goroutine that started the evaluation.
type skillLoader struct {
	roots     []*moduleSource
	byStem    map[string]*moduleSource
	byLowStem map[string]*moduleSource
	// errsBySource caches the evaluation failure of one module SOURCE. It
	// is keyed by the source itself, never by stem: a broken disk file whose
	// stem matches a builtin module must not poison the imports that
	// resolve to that builtin.
	errsBySource map[*moduleSource]error
}

func newSkillLoader(roots, modules []Source) *skillLoader {
	l := &skillLoader{
		byStem:       map[string]*moduleSource{},
		byLowStem:    map[string]*moduleSource{},
		errsBySource: map[*moduleSource]error{},
	}
	toSources := func(list []Source) []*moduleSource {
		out := make([]*moduleSource, 0, len(list))
		for _, src := range list {
			out = append(out, &moduleSource{src: src, stem: moduleStem(src.Path)})
		}
		sort.SliceStable(out, func(i, j int) bool {
			bi, bj := displayBase(out[i].src.Path), displayBase(out[j].src.Path)
			if bi != bj {
				return bi < bj
			}
			return out[i].src.Path < out[j].src.Path
		})
		return out
	}
	// Modules are the extra layer (builtins the disk skills may import);
	// roots are the skills that become entries in the result. Modules are
	// indexed first, so they win a stem clash with a disk file.
	moduleSet := toSources(modules)
	l.roots = toSources(roots)
	for _, ms := range append(moduleSet, l.roots...) {
		if ms.stem == "" {
			continue
		}
		if _, taken := l.byStem[ms.stem]; !taken {
			l.byStem[ms.stem] = ms
		}
		low := strings.ToLower(ms.stem)
		if _, taken := l.byLowStem[low]; !taken {
			l.byLowStem[low] = ms
		}
	}
	return l
}

func (l *skillLoader) load() (map[string]Skill, []error) {
	out := map[string]Skill{}
	var errs []error
	for _, root := range l.roots {
		snapshot, imports, err := l.runModule(root, moduleTimeout)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		value, err := decodeSnapshot(root.src.Path, snapshot)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sk, err := decodeSkill(root.src.Path, value, snapshotPermissionKeyOrder(snapshot)...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sk.Imports = imports
		if _, dup := out[sk.Name]; dup {
			errs = append(errs, fmt.Errorf("skill %s: duplicate name %q (already defined by an earlier file)", displayBase(root.src.Path), sk.Name))
			continue
		}
		out[sk.Name] = sk
	}
	return out, errs
}

// ValidateSource evaluates unsaved skill JS source in a pure QuickJS sandbox
// without writing to disk. existingModules maps module stem -> JS source (e.g.
// builtins plus other standalone skills). Any entry in existingModules whose
// stem matches stem (case-insensitively) is excluded so self-imports and cycles
// involving the edited module are detected accurately.
func ValidateSource(stem, source string, existingModules map[string]string) (*Skill, []string, error) {
	return ValidateSourceWithTimeout(stem, source, existingModules, moduleTimeout)
}

// ValidateSourceWithTimeout is ValidateSource with an explicit per-evaluation
// QuickJS timeout (used by interactive validation RPCs).
func ValidateSourceWithTimeout(stem, source string, existingModules map[string]string, timeout time.Duration) (*Skill, []string, error) {
	cleanStem := strings.TrimSpace(stem)
	if strings.HasSuffix(strings.ToLower(cleanStem), ".js") {
		cleanStem = cleanStem[:len(cleanStem)-len(".js")]
	}
	if cleanStem == "" {
		return nil, nil, fmt.Errorf("skill stem is required")
	}
	if timeout <= 0 {
		timeout = moduleTimeout
	}
	root := Source{Path: cleanStem + ".js", Data: []byte(source)}
	modules := make([]Source, 0, len(existingModules))
	for modStem, modSrc := range existingModules {
		ms := strings.TrimSpace(modStem)
		if strings.HasSuffix(strings.ToLower(ms), ".js") {
			ms = ms[:len(ms)-len(".js")]
		}
		if ms == "" || strings.EqualFold(ms, cleanStem) {
			continue
		}
		modules = append(modules, Source{Path: ms + ".js", Data: []byte(modSrc)})
	}
	l := newSkillLoader([]Source{root}, modules)
	if len(l.roots) == 0 {
		return nil, nil, fmt.Errorf("skill %s.js: no module to evaluate", cleanStem)
	}
	snapshot, imports, err := l.runModule(l.roots[0], timeout)
	if err != nil {
		return nil, nil, err
	}
	value, err := decodeSnapshot(l.roots[0].src.Path, snapshot)
	if err != nil {
		return nil, nil, err
	}
	sk, err := decodeSkill(l.roots[0].src.Path, value, snapshotPermissionKeyOrder(snapshot)...)
	if err != nil {
		return nil, nil, err
	}
	sk.Imports = imports
	return &sk, imports, nil
}

// decodeSnapshot parses one module's JSON snapshot with numbers as float64
// (the decoder's value language).
func decodeSnapshot(path, snapshot string) (any, error) {
	var value any
	dec := json.NewDecoder(strings.NewReader(snapshot))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("skill %s: module snapshot is not valid JSON: %w", displayBase(path), err)
	}
	return normalizeJSON(value), nil
}

// normalizeJSON converts decoded JSON into the value language the decoder
// uses: objects are map[string]any, arrays []any, numbers float64.
func normalizeJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, raw := range v {
			v[key] = normalizeJSON(raw)
		}
		return v
	case []any:
		for i, raw := range v {
			v[i] = normalizeJSON(raw)
		}
		return v
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	default:
		return v
	}
}

// moduleFor resolves one import specifier to a source. Only `skill:<stem>`
// is accepted (the engine rejects every other scheme before reaching here),
// and the stem match is case-insensitive so a hand-written import does not
// fail on capitalization.
func (l *skillLoader) moduleFor(specifier string) (*moduleSource, error) {
	name := strings.TrimPrefix(specifier, qjs.ModuleSpecifierPrefix)
	if ms, ok := l.byStem[name]; ok {
		return ms, nil
	}
	if ms, ok := l.byLowStem[strings.ToLower(name)]; ok {
		return ms, nil
	}
	return nil, fmt.Errorf("no skill module %q: import another skill file by its name without .js (available: %s)",
		name, strings.Join(l.moduleNames(), ", "))
}

// moduleNames lists the known module stems for error messages.
func (l *skillLoader) moduleNames() []string {
	names := make([]string, 0, len(l.byStem))
	for stem := range l.byStem {
		names = append(names, stem)
	}
	sort.Strings(names)
	return names
}

// runModule evaluates one root module graph in a fresh QuickJS sandbox and
// returns the JSON snapshot of its default export along with the sorted,
// deduplicated list of imported module stems. Imports are served from
// the module set by specifier; the engine links them into the same VM and
// owns cycle/size/time limits. Panics in the engine become load errors — a
// skill file must never crash the daemon.
func (l *skillLoader) runModule(ms *moduleSource, timeout time.Duration) (out string, imports []string, err error) {
	file := displayBase(ms.src.Path)
	defer func() {
		if r := recover(); r != nil {
			out = ""
			imports = nil
			err = fmt.Errorf("skill %s: %v", file, r)
		}
	}()
	seenImports := map[string]bool{}
	resolve := func(specifier string) ([]byte, error) {
		target, err := l.moduleFor(specifier)
		if err != nil {
			return nil, err
		}
		if failure, failed := l.errsBySource[target]; failed {
			return nil, failure
		}
		if target.stem != "" && !seenImports[target.stem] {
			seenImports[target.stem] = true
		}
		return target.src.Data, nil
	}
	if timeout <= 0 {
		timeout = moduleTimeout
	}
	snapshot, err := qjs.EvalModule(qjs.Module{
		Name:    ms.src.Path,
		Source:  ms.src.Data,
		Timeout: timeout,
		Resolve: resolve,
	})
	if err != nil {
		l.errsBySource[ms] = err
		return "", nil, fmt.Errorf("skill %s: %w", file, err)
	}
	if len(seenImports) > 0 {
		imports = make([]string, 0, len(seenImports))
		for stem := range seenImports {
			imports = append(imports, stem)
		}
		sort.Strings(imports)
	}
	return snapshot, imports, nil
}
