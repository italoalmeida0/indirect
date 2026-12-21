package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// skillPrefixMetaKey marks the current turn's user message: the ephemeral
// <skill> prefix is injected before its text at REQUEST time and never
// persisted (spec: prefix is built on the fly, outside the stored history).
const skillPrefixMetaKey = "skill_prefix"

// buildSkillPrefix renders the active skills as <skill id="...">body</skill>
// blocks in priority order. Skills whose body already rode a use_skill
// tool_result THIS turn (eff.Delivered) are excluded: the body text appears
// exactly once per turn. Empty when nothing is left to inject.
func buildSkillPrefix(eff skills.Effective) string {
	if len(eff.Order) == 0 {
		return ""
	}
	var b strings.Builder
	for _, name := range eff.Order {
		if eff.Delivered[name] {
			continue // body already in context via use_skill tool_result
		}
		body, ok := eff.Bodies[name]
		if !ok {
			continue
		}
		b.WriteString("<skill id=\"")
		b.WriteString(name)
		b.WriteString("\">")
		b.WriteString(body)
		b.WriteString("</skill>\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// SkillSnapshot captures the canonical active skill bodies in priority order
// at a point in an epoch so later turns can emit minimal append-only
// <skill-update> deltas without mutating earlier user turns.
type SkillSnapshot struct {
	Fingerprint string            `json:"fingerprint"`
	Order       []string          `json:"order,omitempty"`
	Bodies      map[string]string `json:"bodies,omitempty"`
}

// SkillEpochEntry records one immutable request-time skill injection (either
// the epoch's opening <skill> anchor or a subsequent append-only
// <skill-update> delta) bound to a specific user message anchor key.
type SkillEpochEntry struct {
	AnchorKey   string        `json:"anchor_key"`
	Fingerprint string        `json:"fingerprint"`
	Rendered    string        `json:"rendered"`
	Snapshot    SkillSnapshot `json:"snapshot"`
}

// SkillEpochState tracks anchored skill injections for the current compaction
// epoch (messages strictly after the latest compaction FoldBlock). Replaying
// recorded entries verbatim keeps earlier turns byte-identical for KV caching;
// only genuine skill-set or body changes emit an append-only <skill-update>
// delta on the new user turn.
type SkillEpochState struct {
	EpochCompactionKey string            `json:"epoch_compaction_key,omitempty"`
	Entries            []SkillEpochEntry `json:"entries,omitempty"`
}

// Clone returns a deep copy of s so session actors and turn workers never
// share mutable slices or maps.
func (s SkillEpochState) Clone() SkillEpochState {
	out := SkillEpochState{EpochCompactionKey: s.EpochCompactionKey}
	if len(s.Entries) == 0 {
		return out
	}
	out.Entries = make([]SkillEpochEntry, len(s.Entries))
	for i, e := range s.Entries {
		cp := e
		if len(e.Snapshot.Order) > 0 {
			cp.Snapshot.Order = append([]string(nil), e.Snapshot.Order...)
		}
		if len(e.Snapshot.Bodies) > 0 {
			cp.Snapshot.Bodies = make(map[string]string, len(e.Snapshot.Bodies))
			for k, v := range e.Snapshot.Bodies {
				cp.Snapshot.Bodies[k] = v
			}
		}
		out.Entries[i] = cp
	}
	return out
}

// SnapshotEffectiveSkills extracts the prefix-eligible active skills (in
// priority order, excluding skills whose body already rode a use_skill
// tool_result this turn) and computes a deterministic content fingerprint.
func SnapshotEffectiveSkills(eff skills.Effective) SkillSnapshot {
	if len(eff.Order) == 0 {
		return SkillSnapshot{}
	}
	order := make([]string, 0, len(eff.Order))
	bodies := make(map[string]string, len(eff.Order))
	h := sha256.New()
	for _, name := range eff.Order {
		if eff.Delivered[name] {
			continue
		}
		body, ok := eff.Bodies[name]
		if !ok {
			continue
		}
		order = append(order, name)
		bodies[name] = body
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write([]byte(body))
		h.Write([]byte{0})
	}
	if len(order) == 0 {
		return SkillSnapshot{}
	}
	return SkillSnapshot{
		Fingerprint: hex.EncodeToString(h.Sum(nil))[:16],
		Order:       order,
		Bodies:      bodies,
	}
}

// SkillFingerprint returns a deterministic short hash of the active
// prefix-eligible skills and their bodies/order, or "" when none are active.
func SkillFingerprint(eff skills.Effective) string {
	return SnapshotEffectiveSkills(eff).Fingerprint
}

// BuildSkillUpdateDelta renders a compact append-only <skill-update> block
// describing ONLY the changes from prev to cur. Returns "" when fingerprints
// match so unchanged turns emit zero extra tokens and keep KV cache warm.
func BuildSkillUpdateDelta(prev, cur SkillSnapshot) string {
	if prev.Fingerprint == cur.Fingerprint {
		return ""
	}
	var addedOrUpdated []string
	for _, name := range cur.Order {
		body := cur.Bodies[name]
		if oldBody, existed := prev.Bodies[name]; !existed || oldBody != body {
			addedOrUpdated = append(addedOrUpdated, name)
		}
	}
	var removed []string
	for _, name := range prev.Order {
		if _, stillActive := cur.Bodies[name]; !stillActive {
			removed = append(removed, name)
		}
	}
	var b strings.Builder
	b.WriteString("<skill-update>\n")
	for _, name := range addedOrUpdated {
		b.WriteString("<skill id=\"")
		b.WriteString(name)
		b.WriteString("\">")
		b.WriteString(cur.Bodies[name])
		b.WriteString("</skill>\n")
	}
	if len(removed) > 0 {
		b.WriteString("Deactivated skills (their instructions no longer apply): ")
		b.WriteString(strings.Join(removed, ", "))
		b.WriteString("\n")
	}
	if len(addedOrUpdated) == 0 && len(removed) == 0 && len(cur.Order) > 0 {
		b.WriteString("Active skill priority order updated: ")
		b.WriteString(strings.Join(cur.Order, ", "))
		b.WriteString("\n")
	}
	b.WriteString("</skill-update>")
	return b.String()
}

func latestCompactionEpoch(msgs []provider.Message) (lastCompactionIdx int, epochKey string) {
	lastCompactionIdx = -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == provider.RoleUser && msgs[i].Meta["compaction"] == "true" {
			lastCompactionIdx = i
			if bid := msgs[i].Meta["block_id"]; bid != "" {
				epochKey = "block:" + bid
			} else if msgs[i].ID != "" {
				epochKey = "id:" + msgs[i].ID
			} else {
				epochKey = fmt.Sprintf("idx:%d", i)
			}
			break
		}
	}
	return lastCompactionIdx, epochKey
}

func skillMessageAnchorKey(msg provider.Message, relIdx int) string {
	if msg.ID != "" {
		return "id:" + msg.ID
	}
	return fmt.Sprintf("rel:%d", relIdx)
}

func prependTextBlock(msg provider.Message, text string) provider.Message {
	content := make([]provider.Content, 0, len(msg.Content)+1)
	content = append(content, provider.TextBlock{Text: text})
	content = append(content, msg.Content...)
	msg.Content = content
	return msg
}

// Inject anchors active skills once on the opening marked user turn of the
// current compaction epoch, replays earlier anchored blocks untouched in place
// on subsequent turns, and emits a compact append-only <skill-update> delta on
// the new user turn ONLY when the active skills fingerprint changes.
func (s *SkillEpochState) Inject(msgs []provider.Message, eff skills.Effective) []provider.Message {
	if s == nil {
		return injectSkillsPrefix(msgs, buildSkillPrefix(eff))
	}
	lastCompactionIdx, epochKey := latestCompactionEpoch(msgs)
	epochStart := lastCompactionIdx + 1

	indexByKey := make(map[string]int, len(msgs)-epochStart)
	for i := epochStart; i < len(msgs); i++ {
		if msgs[i].Role == provider.RoleUser {
			indexByKey[skillMessageAnchorKey(msgs[i], i-epochStart)] = i
		}
	}

	// Reset epoch state when a new compaction boundary landed or when any
	// anchored message was rewound/discarded from the epoch.
	reset := s.EpochCompactionKey != epochKey
	if !reset {
		for _, entry := range s.Entries {
			if entry.AnchorKey == "" {
				continue
			}
			if _, ok := indexByKey[entry.AnchorKey]; !ok {
				reset = true
				break
			}
		}
	}
	if reset {
		s.EpochCompactionKey = epochKey
		s.Entries = nil
	}

	curSnap := SnapshotEffectiveSkills(eff)
	if len(s.Entries) == 0 && curSnap.Fingerprint == "" {
		return msgs
	}

	out := make([]provider.Message, len(msgs))
	copy(out, msgs)

	// Replay every anchored entry verbatim onto its original user message so
	// earlier turns remain byte-identical across the epoch.
	anchoredKeys := make(map[string]bool, len(s.Entries))
	fallbackIdx := -1
	for i, entry := range s.Entries {
		if entry.AnchorKey == "" {
			fallbackIdx = i
			continue
		}
		if msgIdx, ok := indexByKey[entry.AnchorKey]; ok {
			out[msgIdx] = prependTextBlock(out[msgIdx], entry.Rendered)
			anchoredKeys[entry.AnchorKey] = true
		}
	}

	// If a split-turn compaction fallback anchor exists and a marked user turn
	// has since arrived in the same epoch without any non-fallback anchor, keep
	// the fallback anchor at epochStart so the prefix never jumps.
	var insertFallback *SkillEpochEntry
	if fallbackIdx >= 0 {
		cp := s.Entries[fallbackIdx]
		insertFallback = &cp
	}

	if len(s.Entries) == 0 {
		prefix := buildSkillPrefix(eff)
		if prefix == "" {
			return msgs
		}
		// Anchor on the FIRST marked user turn in this epoch.
		for i := epochStart; i < len(out); i++ {
			if out[i].Role == provider.RoleUser && out[i].Meta[skillPrefixMetaKey] == "1" {
				key := skillMessageAnchorKey(out[i], i-epochStart)
				out[i] = prependTextBlock(out[i], prefix)
				s.Entries = append(s.Entries, SkillEpochEntry{
					AnchorKey:   key,
					Fingerprint: curSnap.Fingerprint,
					Rendered:    prefix,
					Snapshot:    curSnap,
				})
				return out
			}
		}
		if lastCompactionIdx < 0 {
			return msgs
		}
		entry := SkillEpochEntry{
			AnchorKey:   "",
			Fingerprint: curSnap.Fingerprint,
			Rendered:    prefix,
			Snapshot:    curSnap,
		}
		s.Entries = append(s.Entries, entry)
		insertFallback = &entry
	} else {
		lastEntry := s.Entries[len(s.Entries)-1]
		if curSnap.Fingerprint != lastEntry.Fingerprint {
			delta := BuildSkillUpdateDelta(lastEntry.Snapshot, curSnap)
			if delta != "" {
				// Attach the append-only <skill-update> to the latest unanchored
				// marked user turn in this epoch. If the change occurred mid-turn
				// (before any new user turn exists), append a request-only user
				// message at the tail so earlier turns stay untouched.
				targetIdx := -1
				for i := len(out) - 1; i >= epochStart; i-- {
					if out[i].Role != provider.RoleUser || out[i].Meta[skillPrefixMetaKey] != "1" {
						continue
					}
					key := skillMessageAnchorKey(out[i], i-epochStart)
					if !anchoredKeys[key] {
						targetIdx = i
						break
					}
				}
				if targetIdx >= 0 {
					key := skillMessageAnchorKey(out[targetIdx], targetIdx-epochStart)
					out[targetIdx] = prependTextBlock(out[targetIdx], delta)
					s.Entries = append(s.Entries, SkillEpochEntry{
						AnchorKey:   key,
						Fingerprint: curSnap.Fingerprint,
						Rendered:    delta,
						Snapshot:    curSnap,
					})
				} else {
					out = append(out, provider.Message{
						Role:    provider.RoleUser,
						Content: []provider.Content{provider.TextBlock{Text: delta}},
						Meta:    map[string]string{skillPrefixMetaKey: "update"},
					})
				}
			}
		}
	}

	if insertFallback != nil {
		withFallback := make([]provider.Message, 0, len(out)+1)
		withFallback = append(withFallback, out[:epochStart]...)
		withFallback = append(withFallback, provider.Message{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: insertFallback.Rendered}},
			Meta:    map[string]string{skillPrefixMetaKey: "fallback"},
		})
		withFallback = append(withFallback, out[epochStart:]...)
		return withFallback
	}
	return out
}

// InjectSkillsEpoch is a convenience entry point for session_actor/turn_worker
// callers that maintain a per-session SkillEpochState across turns.
func InjectSkillsEpoch(state *SkillEpochState, msgs []provider.Message, eff skills.Effective) []provider.Message {
	if state == nil {
		return injectSkillsPrefix(msgs, buildSkillPrefix(eff))
	}
	return state.Inject(msgs, eff)
}

// injectSkillsPrefix anchors the ephemeral <skill> block once on the FIRST
// marked user turn of the current compaction epoch (Turn 1, or the first marked
// user turn strictly after the latest compaction FoldBlock) inside the
// REQUEST-ONLY message list. Earlier turns keep their anchored <skill> block
// untouched in place when subsequent turns open — never removing <skill> from
// Turn k-1 to move it to Turn k — so the prompt KV-cache prefix stays
// byte-identical across turns in the same epoch.
//
// When mid-turn split-turn compaction folds the opening skill_prefix="1" user
// message into a FoldBlock, the fallback anchors the active <skill> block as a
// request-only user message immediately after the last compaction FoldBlock so
// active skill instructions stay live for the remainder of the turn without
// mutating any cached FoldBlock prefix.
func injectSkillsPrefix(msgs []provider.Message, prefix string) []provider.Message {
	if prefix == "" {
		return msgs
	}
	lastCompactionIdx, _ := latestCompactionEpoch(msgs)
	epochStart := lastCompactionIdx + 1
	for i := epochStart; i < len(msgs); i++ {
		if msgs[i].Role != provider.RoleUser {
			continue
		}
		if msgs[i].Meta[skillPrefixMetaKey] != "1" {
			continue
		}
		out := make([]provider.Message, len(msgs))
		copy(out, msgs)
		out[i] = prependTextBlock(out[i], prefix)
		return out
	}
	if lastCompactionIdx < 0 {
		return msgs
	}
	insertAt := lastCompactionIdx + 1
	out := make([]provider.Message, 0, len(msgs)+1)
	out = append(out, msgs[:insertAt]...)
	out = append(out, provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: prefix}},
		Meta:    map[string]string{skillPrefixMetaKey: "fallback"},
	})
	out = append(out, msgs[insertAt:]...)
	return out
}

// markTurnPrompt tags the meta map of the current turn's user message so
// injectSkillsPrefix finds it after projection/prune/compaction.
func markTurnPrompt(meta map[string]string) {
	if meta == nil {
		return
	}
	meta[skillPrefixMetaKey] = "1"
}

// skillActivateMsg asks the actor to apply a use_skill activation
// immediately (mid-turn): the skill joins the session's skill map marked
// active + byAI (+ inContext when its body rode the tool_result), with the
// once marker when requested. The map change is persisted and mirrored to
// the frontend right away (the UI shows the skill active mid-turn); only
// the tool call/result pair is ephemeral (stripped before commit). The
// session's usable override is never part of the message: the actor's
// record is the only source of truth for it.
type skillActivateMsg struct {
	gen  int
	name string
	// once marks an AI activation with once=true (deactivated at turn end).
	once bool
	// delivered reports the skill BODY rode this use_skill tool_result
	// (false when the tool answered with the already-loaded ack because
	// the body is in the turn's <skill> prefix or an earlier result).
	delivered bool
}

// skillNoticeMessage builds the ephemeral system notice emitted when the
// user deactivates, during a turn, a skill whose last activation was the
// AI's. The message is turn-scoped (join the live transcript so indexes
// stay aligned, stripped before the turn commits) and its meta keeps it
// out of the UI.
func skillNoticeMessage(name string) provider.Message {
	return provider.Message{
		ID:      provider.NewMessageID(),
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: "[system notice] The user deactivated the skill " + name + " that you loaded; its instructions no longer apply."}},
		Meta:    map[string]string{skillNoticeMetaKey: name},
	}
}

// skillNoticeMetaKey tags the ephemeral skill-deactivation notices.
const skillNoticeMetaKey = "skill_notice"

// skillFoldPlaceholder is the folded body of a persisted use_skill result.
func skillFoldPlaceholder(name string) string {
	return "<skill id=\"" + name + "\" loaded and active>"
}

func inferSlotName(rootDir, dataDir string) string {
	if dataDir == "" {
		return ""
	}
	cleanData := filepath.Clean(dataDir)
	if strings.EqualFold(filepath.Base(filepath.Dir(cleanData)), "slots") {
		return filepath.Base(cleanData)
	}
	if rootDir != "" && pathSamePlatform(rootDir, cleanData) {
		return "root"
	}
	return filepath.Base(cleanData)
}

// buildHarnessContext formats the dynamic runtime <harness_context> block
// injected ONLY into harness_assistant sessions (via SystemDynamic so the
// static prompt prefix stays KV-cache invariant). Never includes bearer tokens
// or secrets.
func buildHarnessContext(rootDir, dataDir, slot string, ipcRunning bool, ipcAddr string, skillErrCount int) string {
	if rootDir == "" && dataDir == "" {
		return ""
	}
	if rootDir == "" {
		rootDir = newDiskStore(dataDir).rootDir()
	}
	if dataDir == "" {
		dataDir = rootDir
	}
	if slot == "" {
		slot = inferSlotName(rootDir, dataDir)
	}
	exePath, _ := os.Executable()
	ipcStatus := "offline"
	if ipcRunning {
		if ipcAddr != "" {
			ipcStatus = fmt.Sprintf("online (%s, pre-authenticated via env)", ipcAddr)
		} else {
			ipcStatus = "online (pre-authenticated via env)"
		}
	}
	var b strings.Builder
	b.WriteString("<harness_context>\n")
	fmt.Fprintf(&b, "platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "daemon_version: %s\n", daemonVersion)
	if slot != "" {
		fmt.Fprintf(&b, "active_slot: %s\n", slot)
	}
	if exePath != "" {
		fmt.Fprintf(&b, "indirect_bin: %s\n", exePath)
	}
	fmt.Fprintf(&b, "admin_ipc: %s\n", ipcStatus)
	fmt.Fprintf(&b, "skill_errors: %d\n", skillErrCount)
	b.WriteString("paths:\n")
	fmt.Fprintf(&b, "  root: %s\n", filepath.Clean(rootDir))
	fmt.Fprintf(&b, "  slot: %s\n", filepath.Clean(dataDir))
	fmt.Fprintf(&b, "  skills: %s\n", filepath.Join(dataDir, "skills"))
	fmt.Fprintf(&b, "  plugins: %s\n", filepath.Join(rootDir, "plugins"))
	fmt.Fprintf(&b, "  sessions: %s\n", filepath.Join(dataDir, "sessions"))
	fmt.Fprintf(&b, "  logs: %s\n", filepath.Join(rootDir, "logs"))
	fmt.Fprintf(&b, "  backups: %s\n", filepath.Join(dataDir, "backups"))
	b.WriteString("</harness_context>")
	return b.String()
}

// buildAppBuilderContext formats the dynamic <app_builder_context> block
// injected ONLY into app_builder sessions (via SystemDynamic) so even after
// "Clear conversation" the builder immediately sees the full app state, files,
// manifest capabilities, and live runtime status — NEVER secret values.
func buildAppBuilderContext(store *apps.Store, appID string, liveStatus apps.AppRuntimeStatus, liveErr string) string {
	appID = strings.TrimSpace(appID)
	if store == nil || appID == "" {
		return ""
	}
	rec, err := store.LoadApp(appID)
	if err != nil || rec == nil {
		return ""
	}
	appDir, err := store.AppDir(appID)
	if err != nil {
		return ""
	}

	status := liveStatus
	if status == "" {
		status = rec.RuntimeStatus
		if !rec.HasBackend && rec.Phase == apps.PhaseReady {
			status = "ready"
		}
	}

	var b strings.Builder
	b.WriteString("\n<app_builder_context>\n")
	fmt.Fprintf(&b, "app_id: %s\n", rec.ID)
	fmt.Fprintf(&b, "name: %s\n", rec.Manifest.Name)
	if rec.Manifest.Description != "" {
		fmt.Fprintf(&b, "description: %s\n", rec.Manifest.Description)
	}
	fmt.Fprintf(&b, "category: %s\n", rec.Manifest.Category)
	fmt.Fprintf(&b, "phase: %s\n", rec.Phase)
	fmt.Fprintf(&b, "backend_mode: %s\n", rec.Manifest.Backend.Mode)
	fmt.Fprintf(&b, "runtime_status: %s\n", status)
	if strings.TrimSpace(liveErr) != "" {
		fmt.Fprintf(&b, "runtime_error: %s\n", strings.TrimSpace(liveErr))
	}
	fmt.Fprintf(&b, "pending_approval: %t\n", rec.PendingApproval)
	fmt.Fprintf(&b, "has_snapshot: %t\n", rec.HasSnapshot)
	if rec.BuildHash != "" {
		fmt.Fprintf(&b, "build_hash: %s\n", rec.BuildHash)
	}
	fmt.Fprintf(&b, "has_icon_svg: %t\n", strings.TrimSpace(rec.IconSvg) != "")

	// Summarize manifest capabilities (secret NAMES only, NEVER values).
	caps := rec.Manifest.Capabilities
	b.WriteString("manifest_capabilities:\n")
	fmt.Fprintf(&b, "  ai: %t, storage: %t, notifications: %t, shell: %t\n", caps.AI, caps.Storage, caps.Notifications, caps.Shell)
	fsMode := caps.FS.Mode
	if fsMode == "" {
		fsMode = apps.FsModeSandbox
	}
	fmt.Fprintf(&b, "  fs_mode: %s\n", fsMode)
	if len(caps.FS.Paths) > 0 {
		var rules []string
		for _, r := range caps.FS.Paths {
			rules = append(rules, fmt.Sprintf("%s (%s)", r.Path, r.Access))
		}
		fmt.Fprintf(&b, "  fs_paths: %s\n", strings.Join(rules, ", "))
	}
	if caps.Network.AllowAllHttps || caps.Network.LocalNetwork || len(caps.Network.Domains) > 0 {
		fmt.Fprintf(&b, "  network: allowAllHttps=%t, localNetwork=%t, domains=[%s]\n",
			caps.Network.AllowAllHttps, caps.Network.LocalNetwork, strings.Join(caps.Network.Domains, ", "))
	}
	if len(caps.Secrets) > 0 {
		fmt.Fprintf(&b, "  secret_names: [%s]\n", strings.Join(caps.Secrets, ", "))
	}
	if len(rec.Manifest.Backend.Schedules) > 0 {
		b.WriteString("schedules:\n")
		for _, sc := range rec.Manifest.Backend.Schedules {
			fmt.Fprintf(&b, "  - %s (%s -> %s)\n", sc.ID, sc.Cron, sc.Handler)
		}
	}

	// List existing source files under frontend/ and backend/ (bounded to 64 files).
	listSub := func(sub string) []string {
		root := filepath.Join(appDir, sub)
		var out []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			rel, rerr := filepath.Rel(appDir, p)
			if rerr != nil {
				return nil
			}
			var sz int64
			if fi, ferr := d.Info(); ferr == nil {
				sz = fi.Size()
			}
			out = append(out, fmt.Sprintf("%s (%d bytes)", filepath.ToSlash(rel), sz))
			if len(out) >= 64 {
				return filepath.SkipAll
			}
			return nil
		})
		sort.Strings(out)
		return out
	}
	feFiles := listSub("frontend")
	beFiles := listSub("backend")
	if len(feFiles) > 0 {
		b.WriteString("frontend_files:\n")
		for _, f := range feFiles {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	} else {
		b.WriteString("frontend_files: (none yet)\n")
	}
	if len(beFiles) > 0 {
		b.WriteString("backend_files:\n")
		for _, f := range beFiles {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	} else {
		b.WriteString("backend_files: (none)\n")
	}
	b.WriteString("</app_builder_context>\n")
	return b.String()
}
