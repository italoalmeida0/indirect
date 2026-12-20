package migrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/sessionstore"
)

// v6 canonicalizes all persisted tool names, arguments, permission rules,
// background task kinds, session modes, checkpoint block prefixes, and legacy
// generative_ui widget fences across every storage surface in a slot:
//
//   - v2 segmented sessions (<slotDir>/sessions/<id>/meta.json + Warm/Cold segments)
//   - flat legacy JSONL sessions (<slotDir>/sessions/*.jsonl)
//   - in-flight WAL files (<slotDir>/sessions/*.wal.jsonl and <id>/*.wal.jsonl)
//   - slot config (<slotDir>/config.json)
//   - best-effort root runner state files (<rootDir>/runners/*.state.json)
//
// Every file modification uses durable.Write (atomic temp + fsync + rename) so
// hardlinked sibling slot copies are never mutated in place. Runs with nothing
// to convert write zero bytes (strictly idempotent).

func init() {
	register(Migration{
		Version: 6,
		Name:    "canonicalize tool vocabulary, modes, rules, and widget fences",
		Apply:   applyV6,
		Verify:  verifyV6,
	})
}

const (
	v6LegacyCheckpointBlockPrefix = "Blocked: a progress summary is required first. Other tools are on hold until the progress summary is recorded."
	v6CanonCheckpointBlockPrefix  = "Blocked: a progress checkpoint is required first. Other tools are on hold until checkpoint is recorded."
)

// v6ToolRenames maps every historical tool name to its canonical v6 name.
var v6ToolRenames = map[string]string{
	"summary":                       "checkpoint",
	"exec_script":                   "run_code",
	"python":                        "run_code",
	"patch":                         "edit",
	"todowrite":                     "todo",
	"todoread":                      "todo",
	"bg_list":                       "bg_check",
	"bg_tail":                       "bg_check",
	"mark_task_as_complete":         "finish_entire_request",
	"mark_plan_as_ready_to_execute": "finish_entire_request",
	"sleep":                         "bg_await",
}

// v6RuleToolRenames maps legacy kind=="tool" permission rule patterns to
// canonical tool names (lowercase lookup).
var v6RuleToolRenames = map[string]string{
	"exec_script":                   "run_code",
	"python":                        "run_code",
	"patch":                         "edit",
	"summary":                       "checkpoint",
	"todowrite":                     "todo",
	"todoread":                      "todo",
	"bg_list":                       "bg_check",
	"bg_tail":                       "bg_check",
	"mark_task_as_complete":         "finish_entire_request",
	"mark_plan_as_ready_to_execute": "finish_entire_request",
	"sleep":                         "bg_await",
}

func v6NormalizeBgKind(kind string) (string, bool) {
	switch kind {
	case "exec_script", "python":
		return "run_code", true
	default:
		return kind, false
	}
}

func v6LegacyModeBase(mode string) (legacyLower, base string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(mode))
	b, found := v5LegacyModes[lower]
	return lower, b, found
}

func applyV6(slotDir string) error {
	home, _ := os.UserHomeDir()
	store := sessionstore.New(slotDir)

	sessionsDir := filepath.Join(slotDir, "sessions")
	if entries, err := os.ReadDir(sessionsDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(sessionsDir, name)
			if e.IsDir() {
				if isV2SessionDir(full) {
					if err := migrateV6V2Session(store, full, name, home); err != nil {
						return fmt.Errorf("session %s: %w", name, err)
					}
				}
				if err := migrateV6DirWALs(full); err != nil {
					return fmt.Errorf("session %s wal: %w", name, err)
				}
				continue
			}
			if strings.HasSuffix(name, ".wal.jsonl") {
				if err := migrateV6WALFile(full); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				continue
			}
			if strings.HasSuffix(name, ".jsonl") {
				if err := migrateV6FlatJSONL(full, home); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := migrateV6ConfigFile(filepath.Join(slotDir, "config.json")); err != nil {
		return fmt.Errorf("config.json: %w", err)
	}

	// Best-effort rewrite of root runner state files when slotDir sits under <rootDir>/slots/<slot>
	// as well as standalone --data-dir flat-root <slotDir>/runners.
	cleanSlot := filepath.Clean(slotDir)
	migrateV6RootRunnersBestEffort(filepath.Join(cleanSlot, "runners"))
	if filepath.Base(filepath.Dir(cleanSlot)) == "slots" {
		rootDir := filepath.Dir(filepath.Dir(cleanSlot))
		migrateV6RootRunnersBestEffort(filepath.Join(rootDir, "runners"))
	}

	return nil
}

func isV2SessionDir(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "meta.json")); err == nil && st.Mode().IsRegular() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "manifest.json")); err == nil && st.Mode().IsRegular() {
		return true
	}
	return false
}

func migrateV6V2Session(store *sessionstore.Store, sessDir, id, home string) error {
	metaPath := filepath.Join(sessDir, "meta.json")
	if raw, err := os.ReadFile(metaPath); err == nil {
		if updated, changed := rewriteV6Meta(bytes.TrimSpace(raw), home); changed {
			if err := durable.Write(metaPath, updated); err != nil {
				return fmt.Errorf("meta.json: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read meta.json: %w", err)
	}

	if _, err := store.RewriteSessionRawTurns(id, transformV6Message); err != nil {
		return fmt.Errorf("rewrite segments: %w", err)
	}
	return nil
}

func migrateV6DirWALs(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".wal.jsonl") {
			if err := migrateV6WALFile(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateV6FlatJSONL(path, home string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	changed := false
	out := make([][]byte, 0, len(lines))

	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			out = append(out, line)
			continue
		}
		var probe struct {
			Kind     string            `json:"kind"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			out = append(out, line)
			continue
		}
		switch probe.Kind {
		case "turn":
			rewrote := false
			for i, m := range probe.Messages {
				if nm, ok := transformV6Message(m); ok {
					probe.Messages[i] = nm
					rewrote = true
				}
			}
			if !rewrote {
				out = append(out, line)
				continue
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				out = append(out, line)
				continue
			}
			msgsBytes, err := json.Marshal(probe.Messages)
			if err != nil {
				out = append(out, line)
				continue
			}
			obj["messages"] = msgsBytes
			nl, err := json.Marshal(obj)
			if err != nil {
				out = append(out, line)
				continue
			}
			out = append(out, nl)
			changed = true

		case "meta":
			if nl, ok := rewriteV6Meta(trimmed, home); ok {
				out = append(out, nl)
				changed = true
			} else {
				out = append(out, line)
			}

		default:
			out = append(out, line)
		}
	}
	if !changed {
		return nil
	}
	return durable.Write(path, bytes.Join(out, []byte("\n")))
}

func migrateV6WALFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	changed := false
	out := make([][]byte, 0, len(lines))

	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			out = append(out, line)
			continue
		}
		if nl, ok := rewriteV6WALLine(trimmed); ok {
			out = append(out, nl)
			changed = true
		} else {
			out = append(out, line)
		}
	}
	if !changed {
		return nil
	}
	return durable.Write(path, bytes.Join(out, []byte("\n")))
}

func rewriteV6WALLine(trimmed []byte) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	typeRaw, ok := obj["type"]
	if !ok {
		return nil, false
	}
	var evType string
	if err := json.Unmarshal(typeRaw, &evType); err != nil {
		return nil, false
	}
	changed := false
	switch evType {
	case "msg":
		if msgRaw, ok := obj["msg"]; ok {
			if nm, did := transformV6Message(msgRaw); did {
				obj["msg"] = nm
				changed = true
			}
		}
	case "bg_task":
		if bgRaw, ok := obj["bgTask"]; ok {
			if nb, did := rewriteV6BgTaskObject(bgRaw); did {
				obj["bgTask"] = nb
				changed = true
			}
		}
	case "session_grants":
		if grantsRaw, ok := obj["sessionGrants"]; ok {
			if ng, did := rewriteV6PermissionRules(grantsRaw); did {
				obj["sessionGrants"] = ng
				changed = true
			}
		}
	case "options":
		if optRaw, ok := obj["options"]; ok {
			var opts map[string]json.RawMessage
			if err := json.Unmarshal(optRaw, &opts); err == nil && opts != nil {
				if modeRaw, hasMode := opts["mode"]; hasMode {
					var mode string
					if err := json.Unmarshal(modeRaw, &mode); err == nil {
						if _, base, isLegacy := v6LegacyModeBase(mode); isLegacy {
							opts["mode"] = json.RawMessage(`"` + base + `"`)
							if enc, err := json.Marshal(opts); err == nil {
								obj["options"] = enc
								changed = true
							}
						}
					}
				}
			}
		}
	case "meta":
		if lmRaw, ok := obj["lastMode"]; ok {
			var lastMode string
			if err := json.Unmarshal(lmRaw, &lastMode); err == nil {
				if _, base, isLegacy := v6LegacyModeBase(lastMode); isLegacy {
					obj["lastMode"] = json.RawMessage(`"` + base + `"`)
					changed = true
				}
			}
		}
	case "queue":
		if qRaw, ok := obj["queue"]; ok {
			if nq, did := rewriteV6QueueArray(qRaw); did {
				obj["queue"] = nq
				changed = true
			}
		}
	}
	if !changed {
		return nil, false
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func migrateV6ConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil
	}
	changed := false

	if settingsRaw, ok := obj["settings"]; ok {
		var settings map[string]json.RawMessage
		if err := json.Unmarshal(settingsRaw, &settings); err == nil && settings != nil {
			if rulesRaw, hasRules := settings["permission_rules"]; hasRules {
				if nr, did := rewriteV6PermissionRules(rulesRaw); did {
					settings["permission_rules"] = nr
					if enc, err := json.Marshal(settings); err == nil {
						obj["settings"] = enc
						changed = true
					}
				}
			}
		}
	}

	if selRaw, ok := obj["last_selection"]; ok && len(bytes.TrimSpace(selRaw)) > 0 && string(bytes.TrimSpace(selRaw)) != "null" {
		var sel map[string]json.RawMessage
		if err := json.Unmarshal(selRaw, &sel); err == nil && sel != nil {
			if modeRaw, hasMode := sel["mode"]; hasMode {
				var mode string
				if err := json.Unmarshal(modeRaw, &mode); err == nil {
					if _, base, isLegacy := v6LegacyModeBase(mode); isLegacy {
						sel["mode"] = json.RawMessage(`"` + base + `"`)
						if enc, err := json.Marshal(sel); err == nil {
							obj["last_selection"] = enc
							changed = true
						}
					}
				}
			}
		}
	}

	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(path, out)
}

func migrateV6RootRunnersBestEffort(runnersDir string) {
	entries, err := os.ReadDir(runnersDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".state.json") {
			continue
		}
		p := filepath.Join(runnersDir, e.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			continue
		}
		kindRaw, ok := obj["kind"]
		if !ok {
			continue
		}
		var kind string
		if err := json.Unmarshal(kindRaw, &kind); err != nil {
			continue
		}
		nextKind, changed := v6NormalizeBgKind(kind)
		if !changed {
			continue
		}
		obj["kind"] = json.RawMessage(`"` + nextKind + `"`)
		enc, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		_ = durable.Write(p, enc)
	}
}

func rewriteV6BgTaskObject(raw json.RawMessage) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	kindRaw, ok := obj["kind"]
	if !ok {
		return nil, false
	}
	var kind string
	if err := json.Unmarshal(kindRaw, &kind); err != nil {
		return nil, false
	}
	nextKind, changed := v6NormalizeBgKind(kind)
	if !changed {
		return nil, false
	}
	obj["kind"] = json.RawMessage(`"` + nextKind + `"`)
	enc, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return enc, true
}

// rewriteV6PermissionRules normalizes kind=="tool" patterns in a PermissionRule
// array and deduplicates identical tool rules (same effect+kind+pattern).
func rewriteV6PermissionRules(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
		return nil, false
	}

	type dedupKey struct {
		effect  string
		kind    string
		pattern string
	}
	seenTool := make(map[dedupKey]bool, len(items))
	out := make([]json.RawMessage, 0, len(items))
	changed := false

	for _, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
			out = append(out, item)
			continue
		}
		var kind, pattern, effect string
		if kr, ok := obj["kind"]; ok {
			_ = json.Unmarshal(kr, &kind)
		}
		if pr, ok := obj["pattern"]; ok {
			_ = json.Unmarshal(pr, &pattern)
		}
		if er, ok := obj["effect"]; ok {
			_ = json.Unmarshal(er, &effect)
		}
		if strings.ToLower(strings.TrimSpace(kind)) != "tool" {
			out = append(out, item)
			continue
		}

		normPat := strings.ToLower(strings.TrimSpace(pattern))
		itemChanged := false
		if mapped, ok := v6RuleToolRenames[normPat]; ok {
			normPat = mapped
			if encPat, err := json.Marshal(mapped); err == nil {
				obj["pattern"] = encPat
				itemChanged = true
			}
		}

		key := dedupKey{
			effect:  strings.ToLower(strings.TrimSpace(effect)),
			kind:    "tool",
			pattern: normPat,
		}
		if seenTool[key] {
			changed = true
			continue
		}
		seenTool[key] = true

		if itemChanged {
			if enc, err := json.Marshal(obj); err == nil {
				out = append(out, enc)
				changed = true
				continue
			}
		}
		out = append(out, item)
	}

	if !changed {
		return nil, false
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return enc, true
}

// rewriteV6Meta rewrites one session meta object (meta.json or flat meta line).
func rewriteV6Meta(raw []byte, home string) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	changed := false

	// 1. bgTasks[].kind
	if bgRaw, ok := obj["bgTasks"]; ok {
		var tasks []json.RawMessage
		if err := json.Unmarshal(bgRaw, &tasks); err == nil && len(tasks) > 0 {
			tasksChanged := false
			for i, t := range tasks {
				if nt, did := rewriteV6BgTaskObject(t); did {
					tasks[i] = nt
					tasksChanged = true
				}
			}
			if tasksChanged {
				if enc, err := json.Marshal(tasks); err == nil {
					obj["bgTasks"] = enc
					changed = true
				}
			}
		}
	}

	// 2. sessionGrants[]
	if grantsRaw, ok := obj["sessionGrants"]; ok {
		if ng, did := rewriteV6PermissionRules(grantsRaw); did {
			obj["sessionGrants"] = ng
			changed = true
		}
	}

	// 3. options.mode collapse + skills base entry + talk-to-Home cwd move
	if optRaw, ok := obj["options"]; ok {
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(optRaw, &opts); err == nil && opts != nil {
			var mode string
			if m, hasMode := opts["mode"]; hasMode {
				_ = json.Unmarshal(m, &mode)
			}
			if legacyLower, base, isLegacy := v6LegacyModeBase(mode); isLegacy {
				opts["mode"] = json.RawMessage(`"` + base + `"`)
				if optEnc, err := json.Marshal(opts); err == nil {
					obj["options"] = optEnc
					changed = true
				}
				var skillsMap map[string]json.RawMessage
				if sRaw, hasSkills := obj["skills"]; hasSkills {
					_ = json.Unmarshal(sRaw, &skillsMap)
				}
				if skillsMap == nil {
					skillsMap = map[string]json.RawMessage{}
				}
				hasActiveBase := false
				for k, rawSkill := range skillsMap {
					if _, isBase := v5LegacyModes[k]; !isBase {
						continue
					}
					var sk struct {
						Active bool `json:"active"`
					}
					if json.Unmarshal(rawSkill, &sk) == nil && sk.Active {
						hasActiveBase = true
						break
					}
				}
				if !hasActiveBase {
					entry := map[string]any{"priority": 1, "active": true, "usable": "ask"}
					if eb, err := json.Marshal(entry); err == nil {
						skillsMap[legacyLower] = eb
						if sb, err := json.Marshal(skillsMap); err == nil {
							obj["skills"] = sb
						}
					}
				}
			} else if home != "" && strings.EqualFold(strings.TrimSpace(mode), "talk") {
				var cwd string
				if c, hasCWD := obj["cwd"]; hasCWD {
					_ = json.Unmarshal(c, &cwd)
				}
				if cwd == "" || filepath.Clean(cwd) != filepath.Clean(home) {
					if hb, err := json.Marshal(home); err == nil {
						obj["cwd"] = hb
						changed = true
					}
				}
			}
		}
	}

	// 4. lastMode
	if lmRaw, ok := obj["lastMode"]; ok {
		var lastMode string
		if err := json.Unmarshal(lmRaw, &lastMode); err == nil {
			if _, base, isLegacy := v6LegacyModeBase(lastMode); isLegacy {
				obj["lastMode"] = json.RawMessage(`"` + base + `"`)
				changed = true
			}
		}
	}

	// 5. queue[].options.mode
	if qRaw, ok := obj["queue"]; ok {
		if nq, did := rewriteV6QueueArray(qRaw); did {
			obj["queue"] = nq
			changed = true
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func rewriteV6QueueArray(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
		return nil, false
	}
	changed := false
	for i, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
			continue
		}
		optRaw, hasOpt := obj["options"]
		if !hasOpt || len(bytes.TrimSpace(optRaw)) == 0 || string(bytes.TrimSpace(optRaw)) == "null" {
			continue
		}
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(optRaw, &opts); err != nil || opts == nil {
			continue
		}
		modeRaw, hasMode := opts["mode"]
		if !hasMode {
			continue
		}
		var mode string
		if err := json.Unmarshal(modeRaw, &mode); err != nil {
			continue
		}
		if _, base, isLegacy := v6LegacyModeBase(mode); isLegacy {
			opts["mode"] = json.RawMessage(`"` + base + `"`)
			if encOpts, err := json.Marshal(opts); err == nil {
				obj["options"] = encOpts
				if encItem, err := json.Marshal(obj); err == nil {
					items[i] = encItem
					changed = true
				}
			}
		}
	}
	if !changed {
		return nil, false
	}
	enc, err := json.Marshal(items)
	if err != nil {
		return nil, false
	}
	return enc, true
}

// transformV6Message applies all v6 message-level canonicalizations to one
// persisted message JSON object. Returns (nil, false) when nothing changed.
func transformV6Message(raw json.RawMessage) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	changed := false

	var role string
	if roleRaw, ok := obj["role"]; ok {
		_ = json.Unmarshal(roleRaw, &role)
	}

	// 1. added_tool_names[]
	if namesRaw, ok := obj["added_tool_names"]; ok {
		if nn, did := renameV6ToolNameList(namesRaw); did {
			obj["added_tool_names"] = nn
			changed = true
		}
	}

	// 2. meta (summary_checkpoint for_me -> working_notes)
	if metaRaw, ok := obj["meta"]; ok {
		if nm, did := transformV6MessageMeta(metaRaw); did {
			obj["meta"] = nm
			changed = true
		}
	}

	// 3. content[]
	if contentRaw, ok := obj["content"]; ok {
		var blocks []json.RawMessage
		if err := json.Unmarshal(contentRaw, &blocks); err == nil && len(blocks) > 0 {
			blocksChanged := false
			for i, b := range blocks {
				if nb, did := transformV6ContentBlock(b, role); did {
					blocks[i] = nb
					blocksChanged = true
				}
			}
			if blocksChanged {
				if enc, err := json.Marshal(blocks); err == nil {
					obj["content"] = enc
					changed = true
				}
			}
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func renameV6ToolNameList(raw json.RawMessage) (json.RawMessage, bool) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, false
	}
	changed := false
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if mapped, ok := v6ToolRenames[n]; ok {
			n = mapped
			changed = true
		}
		if seen[n] {
			changed = true
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	if !changed {
		return nil, false
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return enc, true
}

func transformV6MessageMeta(raw json.RawMessage) (json.RawMessage, bool) {
	var meta map[string]string
	if err := json.Unmarshal(raw, &meta); err != nil || meta == nil {
		return nil, false
	}
	if meta["summary_checkpoint"] != "true" {
		return nil, false
	}
	forMe, hasForMe := meta["for_me"]
	if !hasForMe {
		return nil, false
	}
	if strings.TrimSpace(meta["working_notes"]) == "" && strings.TrimSpace(forMe) != "" {
		meta["working_notes"] = forMe
	}
	delete(meta, "for_me")
	enc, err := json.Marshal(meta)
	if err != nil {
		return nil, false
	}
	return enc, true
}

func transformV6ContentBlock(raw json.RawMessage, role string) (json.RawMessage, bool) {
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil || block == nil {
		return nil, false
	}

	// ToolCallBlock: has "name"
	if _, hasName := block["name"]; hasName {
		return transformV6ToolCallBlock(block)
	}

	// ToolResultBlock: has "call_id"
	if _, hasCallID := block["call_id"]; hasCallID {
		return transformV6ToolResultBlock(block)
	}

	// TextBlock: has "text" (and not reasoning/image)
	if textRaw, hasText := block["text"]; hasText {
		var text string
		if err := json.Unmarshal(textRaw, &text); err != nil {
			return nil, false
		}
		next := text
		changed := false
		if strings.Contains(next, v6LegacyCheckpointBlockPrefix) {
			next = strings.ReplaceAll(next, v6LegacyCheckpointBlockPrefix, v6CanonCheckpointBlockPrefix)
			changed = true
		}
		if role == "assistant" {
			if migrated, did := migrateLegacyWidgetFencesV6(next); did {
				next = migrated
				changed = true
			}
		}
		if !changed {
			return nil, false
		}
		encText, err := json.Marshal(next)
		if err != nil {
			return nil, false
		}
		block["text"] = encText
		out, err := json.Marshal(block)
		if err != nil {
			return nil, false
		}
		return out, true
	}

	return nil, false
}

func isEmptyV6JSON(raw json.RawMessage) bool {
	if isEmptyJSON(raw) {
		return true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) == "" {
		return true
	}
	return false
}

func renameArgKeyV6(args map[string]json.RawMessage, oldKey, newKey string) bool {
	val, exists := args[oldKey]
	if !exists {
		return false
	}
	if cur, hasCur := args[newKey]; !hasCur || isEmptyV6JSON(cur) {
		args[newKey] = val
	}
	delete(args, oldKey)
	return true
}

func transformV6ToolCallBlock(block map[string]json.RawMessage) (json.RawMessage, bool) {
	var name string
	if err := json.Unmarshal(block["name"], &name); err != nil || name == "" {
		return nil, false
	}
	changed := false
	if mapped, ok := v6ToolRenames[name]; ok {
		if enc, err := json.Marshal(mapped); err == nil {
			block["name"] = enc
			name = mapped
			changed = true
		}
	}

	if argsRaw, hasArgs := block["arguments"]; hasArgs {
		if na, did := transformV6ToolCallArgs(name, argsRaw); did {
			block["arguments"] = na
			changed = true
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	return out, true
}

func transformV6ToolCallArgs(toolName string, raw json.RawMessage) (json.RawMessage, bool) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || len(args) == 0 {
		return nil, false
	}
	changed := false

	switch toolName {
	case "checkpoint":
		if renameArgKeyV6(args, "for_user", "status") {
			changed = true
		}
		if renameArgKeyV6(args, "for_me", "working_notes") {
			changed = true
		}

	case "bg_await":
		if renameArgKeyV6(args, "reason", "summary") {
			changed = true
		}
		if renameArgKeyV6(args, "seconds", "max_wait_seconds") {
			changed = true
		}
		if renameArgKeyV6(args, "waitingFor", "waiting_for") {
			changed = true
		}

	case "todo":
		if renameArgKeyV6(args, "todos", "items") {
			changed = true
		}

	case "run_code":
		if scriptRaw, hasScript := args["script"]; hasScript {
			var scriptStr string
			if err := json.Unmarshal(scriptRaw, &scriptStr); err == nil && strings.TrimSpace(scriptStr) != "" {
				if cur, hasCode := args["code"]; !hasCode || isEmptyV6JSON(cur) {
					args["code"] = scriptRaw
				}
			}
			delete(args, "script")
			changed = true
		}
		if _, hasArgs := args["args"]; hasArgs {
			delete(args, "args")
			changed = true
		}
		if _, hasLegacyLang := args["legacy_lang"]; hasLegacyLang {
			delete(args, "legacy_lang")
			changed = true
		}

	case "finish_entire_request":
		if msgRaw, ok := args["final_message_to_user"]; ok {
			var s string
			if err := json.Unmarshal(msgRaw, &s); err == nil {
				if migrated, did := migrateLegacyWidgetFencesV6(s); did {
					if enc, err := json.Marshal(migrated); err == nil {
						args["final_message_to_user"] = enc
						changed = true
					}
				}
			}
		}

	case "message_user":
		if msgRaw, ok := args["message"]; ok {
			var s string
			if err := json.Unmarshal(msgRaw, &s); err == nil {
				if migrated, did := migrateLegacyWidgetFencesV6(s); did {
					if enc, err := json.Marshal(migrated); err == nil {
						args["message"] = enc
						changed = true
					}
				}
			}
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(args)
	if err != nil {
		return nil, false
	}
	return out, true
}

func transformV6ToolResultText(text string) (string, bool) {
	next := text
	if strings.Contains(next, v6LegacyCheckpointBlockPrefix) {
		next = strings.ReplaceAll(next, v6LegacyCheckpointBlockPrefix, v6CanonCheckpointBlockPrefix)
	}
	// Scope kind="exec_script" / kind="python" replacement strictly to the
	// opening <tool_result ...> tag so file-read bodies quoting Go source code
	// are never mutated.
	next = rewriteOpeningToolResultKindAttrV6(next)
	if strings.Contains(next, "Background Task (exec_script)") {
		next = strings.ReplaceAll(next, "Background Task (exec_script)", "Background Task (run_code)")
	}
	if strings.Contains(next, "Background Task (python)") {
		next = strings.ReplaceAll(next, "Background Task (python)", "Background Task (run_code)")
	}
	return next, next != text
}

func rewriteOpeningToolResultKindAttrV6(text string) string {
	trimmedLeft := strings.TrimLeft(text, " \t\r\n")
	leadLen := len(text) - len(trimmedLeft)
	if !strings.HasPrefix(trimmedLeft, "<tool_result") {
		return text
	}
	afterPrefix := trimmedLeft[len("<tool_result"):]
	if len(afterPrefix) == 0 || (afterPrefix[0] != ' ' && afterPrefix[0] != '\t' && afterPrefix[0] != '>') {
		return text
	}
	gt := strings.IndexByte(trimmedLeft, '>')
	if gt < 0 {
		return text
	}
	openTag := trimmedLeft[:gt+1]
	newTag := openTag
	if strings.Contains(newTag, `kind="exec_script"`) {
		newTag = strings.ReplaceAll(newTag, `kind="exec_script"`, `kind="run_code"`)
	}
	if strings.Contains(newTag, `kind="python"`) {
		newTag = strings.ReplaceAll(newTag, `kind="python"`, `kind="run_code"`)
	}
	if newTag == openTag {
		return text
	}
	return text[:leadLen] + newTag + trimmedLeft[gt+1:]
}

func transformV6ToolResultBlock(block map[string]json.RawMessage) (json.RawMessage, bool) {
	changed := false

	// 1. details.kind and details.env.kind
	if detailsRaw, ok := block["details"]; ok && len(bytes.TrimSpace(detailsRaw)) > 0 && string(bytes.TrimSpace(detailsRaw)) != "null" {
		var details map[string]json.RawMessage
		if err := json.Unmarshal(detailsRaw, &details); err == nil && details != nil {
			detailsChanged := false
			if kr, hasKind := details["kind"]; hasKind {
				var k string
				if err := json.Unmarshal(kr, &k); err == nil {
					if nk, did := v6NormalizeBgKind(k); did {
						details["kind"] = json.RawMessage(`"` + nk + `"`)
						detailsChanged = true
					}
				}
			}
			if envRaw, hasEnv := details["env"]; hasEnv {
				var envObj map[string]json.RawMessage
				if err := json.Unmarshal(envRaw, &envObj); err == nil && envObj != nil {
					if ekr, hasEnvKind := envObj["kind"]; hasEnvKind {
						var ek string
						if err := json.Unmarshal(ekr, &ek); err == nil {
							if nk, did := v6NormalizeBgKind(ek); did {
								envObj["kind"] = json.RawMessage(`"` + nk + `"`)
								if encEnv, err := json.Marshal(envObj); err == nil {
									details["env"] = encEnv
									detailsChanged = true
								}
							}
						}
					}
				}
			}
			if detailsChanged {
				if encDet, err := json.Marshal(details); err == nil {
					block["details"] = encDet
					changed = true
				}
			}
		}
	}

	// 2. nested content[] text blocks
	if contentRaw, ok := block["content"]; ok {
		var inner []json.RawMessage
		if err := json.Unmarshal(contentRaw, &inner); err == nil && len(inner) > 0 {
			innerChanged := false
			for i, item := range inner {
				var itemObj map[string]json.RawMessage
				if err := json.Unmarshal(item, &itemObj); err != nil || itemObj == nil {
					continue
				}
				textRaw, hasText := itemObj["text"]
				if !hasText {
					continue
				}
				var text string
				if err := json.Unmarshal(textRaw, &text); err != nil {
					continue
				}
				if next, did := transformV6ToolResultText(text); did {
					if encText, err := json.Marshal(next); err == nil {
						itemObj["text"] = encText
						if encItem, err := json.Marshal(itemObj); err == nil {
							inner[i] = encItem
							innerChanged = true
						}
					}
				}
			}
			if innerChanged {
				if encInner, err := json.Marshal(inner); err == nil {
					block["content"] = encInner
					changed = true
				}
			}
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	return out, true
}

// ---- Legacy generative_ui widget fence migration (ported from cmd/daemon/widgets_migrate.go) ----

// migrateLegacyWidgetFencesV6 rewrites pre-widget_id generative_ui fences:
//   - fences with an `@jsx` body -> plain ```jsx code fence carrying just the body
//   - fences with a first-cut `id:` header -> `widget_id:` header
//   - oldest headerless fences (no `@jsx` marker and no `id:`/`widget_id:`) -> dropped
//   - canonical `widget_id:` fences -> untouched
func migrateLegacyWidgetFencesV6(text string) (string, bool) {
	if !strings.Contains(text, "generative_ui") {
		return text, false
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	changed := false
	i := 0
	for i < len(lines) {
		ch, count, info, isFence := parseCodeFenceOpenV6(lines[i])
		if !isFence {
			out = append(out, lines[i])
			i++
			continue
		}
		// Outer non-generative_ui markdown code fence (```lang / ~~~lang / etc.):
		// pass opening, interior, and matching closing lines through verbatim so
		// literal ```generative_ui examples inside code blocks are never touched.
		if ch != '`' || info != "generative_ui" {
			out = append(out, lines[i])
			i++
			for i < len(lines) {
				out = append(out, lines[i])
				if isClosingCodeFenceV6(lines[i], ch, count) {
					i++
					break
				}
				i++
			}
			continue
		}

		ticks := strings.Repeat("`", count)
		start := i
		i++
		var body []string
		closed := false
		for i < len(lines) {
			if isClosingCodeFenceV6(lines[i], '`', count) {
				closed = true
				i++
				break
			}
			body = append(body, lines[i])
			i++
		}
		header, code, hasMarker := splitLegacyWidgetBodyV6(body)
		if hasMarker {
			changed = true
			out = append(out, ticks+"jsx")
			out = append(out, code...)
			if closed {
				out = append(out, ticks)
			}
			continue
		}
		if hasIDHeaderV6(header) {
			block := lines[start:i]
			if hasBareIDHeaderV6(header) {
				block = renameIDHeaderV6(block)
				changed = true
			}
			out = append(out, block...)
			continue
		}
		// Oldest headerless shape (no @jsx marker, no id/widget_id): drop entirely.
		changed = true
	}
	if !changed {
		return text, false
	}
	return strings.Join(out, "\n"), true
}

func parseCodeFenceOpenV6(line string) (ch byte, count int, info string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch = trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info = strings.TrimSpace(trimmed[n:])
	// Per CommonMark, backtick fence info strings cannot contain backticks
	// (prevents inline code spans like ```foo``` from opening a fenced block).
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func isClosingCodeFenceV6(line string, ch byte, minCount int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minCount {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return n >= minCount && strings.TrimSpace(trimmed[n:]) == ""
}

func splitLegacyWidgetBodyV6(body []string) (header, code []string, hasMarker bool) {
	seenCode := false
	for _, line := range body {
		trimmed := strings.TrimSpace(line)
		if !hasMarker && !seenCode && strings.HasPrefix(trimmed, "@jsx") {
			hasMarker = true
			continue
		}
		if !hasMarker && !seenCode {
			low := strings.ToLower(trimmed)
			if trimmed == "" || strings.HasPrefix(low, "placeholder:") ||
				strings.HasPrefix(low, "state:") || strings.HasPrefix(low, "id:") ||
				strings.HasPrefix(low, "widget_id:") {
				header = append(header, line)
				continue
			}
			seenCode = true
			code = append(code, line)
			continue
		}
		code = append(code, line)
	}
	return header, code, hasMarker
}

func hasIDHeaderV6(header []string) bool {
	for _, line := range header {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		if strings.HasPrefix(low, "widget_id:") || strings.HasPrefix(low, "id:") {
			return true
		}
	}
	return false
}

func hasBareIDHeaderV6(header []string) bool {
	for _, line := range header {
		low := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(low, "id:") {
			return true
		}
	}
	return false
}

func renameIDHeaderV6(block []string) []string {
	out := append([]string(nil), block...)
	for i, line := range out {
		low := strings.ToLower(strings.TrimSpace(line))
		if !strings.HasPrefix(low, "id:") {
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		rest := strings.TrimSpace(line)[len("id:"):]
		out[i] = indent + "widget_id:" + rest
	}
	return out
}

// ---- Verification ----

func verifyV6(slotDir string) error {
	home, _ := os.UserHomeDir()
	store := sessionstore.New(slotDir)

	if err := verifyV6ConfigFile(filepath.Join(slotDir, "config.json")); err != nil {
		return err
	}

	sessionsDir := filepath.Join(slotDir, "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(sessionsDir, name)
		if e.IsDir() {
			if isV2SessionDir(full) {
				if err := verifyV6V2Session(store, full, name, home); err != nil {
					return err
				}
			}
			if subEntries, err := os.ReadDir(full); err == nil {
				for _, se := range subEntries {
					if !se.IsDir() && strings.HasSuffix(se.Name(), ".wal.jsonl") {
						if err := verifyV6WALFile(filepath.Join(full, se.Name())); err != nil {
							return err
						}
					}
				}
			}
			continue
		}
		if strings.HasSuffix(name, ".wal.jsonl") {
			if err := verifyV6WALFile(full); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(name, ".jsonl") {
			if err := verifyV6FlatJSONL(full, home); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyV6ConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cfg struct {
		Settings struct {
			PermissionRules json.RawMessage `json:"permission_rules"`
		} `json:"settings"`
		LastSelection *struct {
			Mode string `json:"mode"`
		} `json:"last_selection"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	if bad := findV6LegacyPermissionRule(cfg.Settings.PermissionRules); bad != "" {
		return fmt.Errorf("config.json: %s remains", bad)
	}
	if cfg.LastSelection != nil {
		if _, _, isLegacy := v6LegacyModeBase(cfg.LastSelection.Mode); isLegacy {
			return fmt.Errorf("config.json: legacy last_selection.mode %q remains", cfg.LastSelection.Mode)
		}
	}
	return nil
}

func verifyV6V2Session(store *sessionstore.Store, sessDir, id, home string) error {
	metaPath := filepath.Join(sessDir, "meta.json")
	if raw, err := os.ReadFile(metaPath); err == nil {
		if bad := findV6LegacyMeta(bytes.TrimSpace(raw), home); bad != "" {
			return fmt.Errorf("session %s/meta.json: %s remains", id, bad)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return store.VisitSessionRawMessages(id, func(turnSeq int, rm json.RawMessage) error {
		if bad := findV6LegacyMessage(rm); bad != "" {
			return fmt.Errorf("session %s turn %d: %s remains", id, turnSeq, bad)
		}
		return nil
	})
}

func verifyV6FlatJSONL(path, home string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	base := filepath.Base(path)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var probe struct {
			Kind     string            `json:"kind"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			continue
		}
		switch probe.Kind {
		case "meta":
			if bad := findV6LegacyMeta(trimmed, home); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		case "turn":
			for _, m := range probe.Messages {
				if bad := findV6LegacyMessage(m); bad != "" {
					return fmt.Errorf("%s: %s remains", base, bad)
				}
			}
		}
	}
	return nil
}

func verifyV6WALFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	base := filepath.Base(path)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev struct {
			Type          string          `json:"type"`
			Msg           json.RawMessage `json:"msg"`
			BgTask        *struct {
				Kind string `json:"kind"`
			} `json:"bgTask"`
			SessionGrants json.RawMessage `json:"sessionGrants"`
			Options       *struct {
				Mode string `json:"mode"`
			} `json:"options"`
			LastMode string          `json:"lastMode"`
			Queue    json.RawMessage `json:"queue"`
		}
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "msg":
			if bad := findV6LegacyMessage(ev.Msg); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		case "bg_task":
			if ev.BgTask != nil {
				if _, isLegacy := v6NormalizeBgKind(ev.BgTask.Kind); isLegacy {
					return fmt.Errorf("%s: legacy bgTask kind %q remains", base, ev.BgTask.Kind)
				}
			}
		case "session_grants":
			if bad := findV6LegacyPermissionRule(ev.SessionGrants); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		case "options":
			if ev.Options != nil {
				if _, _, isLegacy := v6LegacyModeBase(ev.Options.Mode); isLegacy {
					return fmt.Errorf("%s: legacy options.mode %q remains", base, ev.Options.Mode)
				}
			}
		case "meta":
			if _, _, isLegacy := v6LegacyModeBase(ev.LastMode); isLegacy {
				return fmt.Errorf("%s: legacy lastMode %q remains", base, ev.LastMode)
			}
		case "queue":
			if bad := findV6LegacyQueue(ev.Queue); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		}
	}
	return nil
}

func findV6LegacyPermissionRule(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var rules []struct {
		Kind    string `json:"kind"`
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(trimmed, &rules); err != nil {
		return ""
	}
	for _, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.Kind)) != "tool" {
			continue
		}
		norm := strings.ToLower(strings.TrimSpace(r.Pattern))
		if _, isLegacy := v6RuleToolRenames[norm]; isLegacy {
			return fmt.Sprintf("legacy tool permission rule %q", r.Pattern)
		}
	}
	return ""
}

func findV6LegacyQueue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var items []struct {
		Options *struct {
			Mode string `json:"mode"`
		} `json:"options"`
	}
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return ""
	}
	for _, it := range items {
		if it.Options == nil {
			continue
		}
		if _, _, isLegacy := v6LegacyModeBase(it.Options.Mode); isLegacy {
			return fmt.Sprintf("legacy queue[].options.mode %q", it.Options.Mode)
		}
	}
	return ""
}

func findV6LegacyMeta(raw []byte, home string) string {
	var meta struct {
		CWD     string `json:"cwd"`
		Options *struct {
			Mode string `json:"mode"`
		} `json:"options"`
		LastMode string `json:"lastMode"`
		BgTasks  []struct {
			Kind string `json:"kind"`
		} `json:"bgTasks"`
		SessionGrants json.RawMessage `json:"sessionGrants"`
		Queue         json.RawMessage `json:"queue"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	for _, bt := range meta.BgTasks {
		if _, isLegacy := v6NormalizeBgKind(bt.Kind); isLegacy {
			return fmt.Sprintf("legacy bgTask kind %q", bt.Kind)
		}
	}
	if bad := findV6LegacyPermissionRule(meta.SessionGrants); bad != "" {
		return bad
	}
	if bad := findV6LegacyQueue(meta.Queue); bad != "" {
		return bad
	}
	if meta.Options != nil {
		if _, _, isLegacy := v6LegacyModeBase(meta.Options.Mode); isLegacy {
			return fmt.Sprintf("legacy options.mode %q", meta.Options.Mode)
		}
		if home != "" && strings.EqualFold(strings.TrimSpace(meta.Options.Mode), "talk") &&
			(meta.CWD == "" || filepath.Clean(meta.CWD) != filepath.Clean(home)) {
			return fmt.Sprintf("talk session outside Home (cwd %q)", meta.CWD)
		}
	}
	if _, _, isLegacy := v6LegacyModeBase(meta.LastMode); isLegacy {
		return fmt.Sprintf("legacy lastMode %q", meta.LastMode)
	}
	return ""
}

func findV6LegacyMessage(raw json.RawMessage) string {
	var obj struct {
		Role           string            `json:"role"`
		Meta           map[string]string `json:"meta"`
		AddedToolNames []string          `json:"added_tool_names"`
		Content        []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	for _, n := range obj.AddedToolNames {
		if _, isLegacy := v6ToolRenames[n]; isLegacy {
			return fmt.Sprintf("legacy added_tool_names entry %q", n)
		}
	}
	if obj.Meta != nil && obj.Meta["summary_checkpoint"] == "true" {
		if _, hasForMe := obj.Meta["for_me"]; hasForMe {
			return `legacy meta["for_me"] on summary_checkpoint`
		}
	}
	for _, c := range obj.Content {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(c, &block); err != nil || block == nil {
			continue
		}
		if nameRaw, hasName := block["name"]; hasName {
			var name string
			_ = json.Unmarshal(nameRaw, &name)
			if _, isLegacy := v6ToolRenames[name]; isLegacy {
				return fmt.Sprintf("legacy tool call %q", name)
			}
			if argsRaw, hasArgs := block["arguments"]; hasArgs {
				var args map[string]json.RawMessage
				if err := json.Unmarshal(argsRaw, &args); err == nil && len(args) > 0 {
					switch name {
					case "checkpoint":
						if _, ok := args["for_user"]; ok {
							return `legacy argument "for_user" of checkpoint`
						}
						if _, ok := args["for_me"]; ok {
							return `legacy argument "for_me" of checkpoint`
						}
					case "bg_await":
						for _, k := range []string{"reason", "seconds", "waitingFor"} {
							if _, ok := args[k]; ok {
								return fmt.Sprintf("legacy argument %q of bg_await", k)
							}
						}
					case "todo":
						if _, ok := args["todos"]; ok {
							return `legacy argument "todos" of todo`
						}
					case "run_code":
						for _, k := range []string{"script", "args", "legacy_lang"} {
							if _, ok := args[k]; ok {
								return fmt.Sprintf("legacy argument %q of run_code", k)
							}
						}
					case "finish_entire_request":
						if rawMsg, ok := args["final_message_to_user"]; ok {
							var s string
							if json.Unmarshal(rawMsg, &s) == nil {
								if _, changed := migrateLegacyWidgetFencesV6(s); changed {
									return "legacy generative_ui fence in finish_entire_request"
								}
							}
						}
					case "message_user":
						if rawMsg, ok := args["message"]; ok {
							var s string
							if json.Unmarshal(rawMsg, &s) == nil {
								if _, changed := migrateLegacyWidgetFencesV6(s); changed {
									return "legacy generative_ui fence in message_user"
								}
							}
						}
					}
				}
			}
			continue
		}
		if _, hasCallID := block["call_id"]; hasCallID {
			if detailsRaw, ok := block["details"]; ok {
				var det struct {
					Kind string `json:"kind"`
					Env  *struct {
						Kind string `json:"kind"`
					} `json:"env"`
				}
				if json.Unmarshal(detailsRaw, &det) == nil {
					if _, isLegacy := v6NormalizeBgKind(det.Kind); isLegacy {
						return fmt.Sprintf("legacy tool_result details.kind %q", det.Kind)
					}
					if det.Env != nil {
						if _, isLegacy := v6NormalizeBgKind(det.Env.Kind); isLegacy {
							return fmt.Sprintf("legacy tool_result details.env.kind %q", det.Env.Kind)
						}
					}
				}
			}
			if contentRaw, ok := block["content"]; ok {
				var inner []struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(contentRaw, &inner) == nil {
					for _, it := range inner {
						if _, changed := transformV6ToolResultText(it.Text); changed {
							return "legacy tool_result text"
						}
					}
				}
			}
			continue
		}
		if textRaw, hasText := block["text"]; hasText {
			var text string
			if json.Unmarshal(textRaw, &text) == nil {
				if strings.Contains(text, v6LegacyCheckpointBlockPrefix) {
					return "legacy checkpoint block prefix"
				}
				if obj.Role == "assistant" {
					if _, changed := migrateLegacyWidgetFencesV6(text); changed {
						return "legacy generative_ui fence in assistant text"
					}
				}
			}
		}
	}
	return ""
}
