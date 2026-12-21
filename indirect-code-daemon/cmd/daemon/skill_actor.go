package main

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// onSkillActivate applies a use_skill activation immediately (mid-turn).
// The skill joins the session's skill map marked active + byAI; when its
// body rode the tool_result (m.delivered) it is also inContext, so the
// rebuilt <skill> prefix (next request) never repeats it. With once=true
// the skill is deactivated again at turn end (finishTurn). A skill the
// USER already activated is left exactly as the user set it: the AI
// "loading" it never turns a persistent user activation into a once one,
// nor claims it as an AI activation. The transcript is untouched here —
// the use_skill call/result pair is stripped before the turn commits
// (stripSkillArtifacts).
func (a *sessionActor) onSkillActivate(m skillActivateMsg) {
	if m.gen != a.gen || m.name == "" {
		return
	}
	store := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
	sk, ok := store[m.name]
	if !ok || sk.Base {
		return
	}
	if isSwarmMonitorProfile(a.rec.AgentRole, a.rec.AgentProfile, a.rec.Skills) || isSkillForbiddenForSession(m.name, a.rec.SessionKind, a.rec.Skills) {
		return
	}
	if usable, err := skills.UsableValue(sk, ""); err == nil && usable == "never" {
		return
	}
	if !skills.RequirementsMet(sk, skills.Satisfied(store, a.rec.Skills)) {
		return
	}
	a.touch()
	if a.rec.Skills == nil {
		a.rec.Skills = map[string]skills.SessionSkill{}
	}
	st, exists := a.rec.Skills[m.name]
	if !(st.Active && !st.ByAI) {
		// AI activation (new entry, an inactive one, or the AI's own
		// skill again): the AI's choice of once applies.
		st.ByAI = true // last activation is the AI's: user deactivation notices
		st.Once = m.once
	}
	st.Active = true
	if m.delivered {
		st.InContext = true // the body rode the tool_result this turn
	}
	if !exists || st.Priority == 0 {
		st.Priority = nextSkillPriority(a.rec.Skills)
	}
	a.rec.Skills[m.name] = st
	a.saveSkills()
}

// nextSkillPriority is one past the highest stored priority: a new entry
// lands after every existing one even when deletions left gaps (the map
// size would collide with a surviving priority).
func nextSkillPriority(m map[string]skills.SessionSkill) int {
	top := 0
	for _, st := range m {
		if st.Priority > top {
			top = st.Priority
		}
	}
	return top + 1
}

// onSkillsUpdate applies a granular frontend skill edit: per-skill set/unset
// of active + usable, plus a full reorder for drag-to-sort. Ingestion is
// passive (the frontend owns validation): unknown names drop silently, a
// missing usable means inherit, a present usable is stored VERBATIM. A
// user (re)activation is persistent — it clears the once marker and
// records the user as the activation source. The session MODE is NOT
// touched here: it arrives via create/configure, and the frontend keeps it
// locked for the session's lifetime (the primary skill can only change
// within the same base mode).
func (a *sessionActor) onSkillsUpdate(m skillsUpdateMsg) {
	if killed, msg := a.isKilledChild(); killed {
		a.emit(map[string]any{"type": "error", "hostId": a.hostID(), "sessionId": a.id, "message": msg})
		a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": sessionPayloadPaged(a.rec, 0)})
		return
	}
	a.touch()
	if a.rec.Skills == nil {
		a.rec.Skills = map[string]skills.SessionSkill{}
	}
	wsStore := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
	isBaseSkill := func(name string) bool {
		if sk, ok := wsStore[name]; ok {
			return sk.Base
		}
		if sk, ok := skillRegistry().getLoaded(name); ok {
			return sk.Base
		}
		return false
	}
	// Child/worker sessions keep their internal profile skill (usable: "never",
	// e.g. subagent_general, subagent_explore, swarm_worker, swarm_monitor)
	// locked at the head of priority order while freely toggling add-on skills.
	// Harness Assistant and App Builder sessions similarly lock their internal
	// skill at priority 1 and never allow switching to any other base: true skill.
	childSession := isChildSession(a.rec)
	harnessSession := isHarnessAssistantRecord(a.rec)
	appBuilderSession := isAppBuilderRecord(a.rec)
	isMonitor := isSwarmMonitorProfile(a.rec.AgentRole, a.rec.AgentProfile, a.rec.Skills)
	protectedInternal := map[string]bool{}
	if harnessSession {
		a.rec.Options.Mode = "agentic"
		protectedInternal["harness_assistant"] = true
		ensureHarnessAssistantSkillLocked(a.rec)
	}
	if appBuilderSession {
		a.rec.Options.Mode = "agentic"
		protectedInternal["app_builder"] = true
		ensureAppBuilderSkillLocked(a.rec)
	}
	if childSession {
		if a.rec.AgentProfile != "" {
			if _, exists := a.rec.Skills[a.rec.AgentProfile]; exists {
				protectedInternal[a.rec.AgentProfile] = true
			}
		}
		for name, st := range a.rec.Skills {
			if !st.Active {
				continue
			}
			sk, ok := wsStore[name]
			if !ok {
				sk, ok = skillRegistry().getLoaded(name)
			}
			if ok {
				if usable, err := skills.UsableValue(sk, ""); err == nil && usable == "never" {
					protectedInternal[name] = true
				}
			}
		}
	}
	// Mode-switch guard: refuse switching base:true away from "swarm" while
	// non-killed swarm workers exist on this coordinator session.
	if a.swarms != nil && a.swarms.HasActiveWorkers(a.id) && a.rec.Skills["swarm"].Active {
		leavingSwarm := false
		if upd, ok := m.Set["swarm"]; ok && !upd.Active {
			leavingSwarm = true
		}
		for _, u := range m.Unset {
			if u == "swarm" {
				leavingSwarm = true
				break
			}
		}
		if !leavingSwarm {
			for name, upd := range m.Set {
				if name != "swarm" && upd.Active && isBaseSkill(name) {
					leavingSwarm = true
					break
				}
			}
		}
		if leavingSwarm {
			a.emit(map[string]any{
				"type":      "error",
				"hostId":    a.hostID(),
				"sessionId": a.id,
				"message":   "Cannot switch away from Swarm mode while active swarm workers exist; finish or kill all workers first.",
			})
			a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": sessionPayloadPaged(a.rec, 0)})
			return
		}
	}
	setNames := make([]string, 0, len(m.Set))
	for name := range m.Set {
		setNames = append(setNames, name)
	}
	sort.Strings(setNames)
	// Determine whether the "swarm" base skill will be active after this update
	// so activating "subagents" in the same request (or while "swarm" is active)
	// is rejected cleanly regardless of alphabetical map order.
	targetSwarmActive := a.rec.Skills["swarm"].Active
	if !childSession {
		for _, u := range m.Unset {
			if u == "swarm" {
				targetSwarmActive = false
			}
		}
		for _, name := range setNames {
			upd := m.Set[name]
			sk, ok := wsStore[name]
			if !ok {
				if name == "swarm" && !upd.Active {
					targetSwarmActive = false
				}
				continue
			}
			if name == "swarm" && !upd.Active {
				targetSwarmActive = false
			}
			if upd.Active && sk.Base && skillModeMatches(sk, a.rec.Options.Mode) {
				targetSwarmActive = (name == "swarm")
			}
		}
	}
	activatedBase := ""
	for _, name := range setNames {
		upd := m.Set[name]
		if !harnessSession && name == "harness_assistant" {
			continue // harness_assistant can never be activated on non-harness sessions
		}
		if !appBuilderSession && name == "app_builder" {
			continue // app_builder can never be activated on non-app-builder sessions
		}
		if (childSession || harnessSession || appBuilderSession) && protectedInternal[name] {
			upd.Active = true
			if (harnessSession && name == "harness_assistant") || (appBuilderSession && name == "app_builder") {
				upd.Usable = "never"
			}
		}
		if isMonitor && name != "swarm_monitor" {
			continue // swarm_monitor cannot activate or attach any add-on skills
		}
		sk, ok := wsStore[name]
		if !ok {
			// Disabled or deleted skill: allow deactivating an already-present
			// entry, but refuse activating a disabled/unknown skill.
			if !upd.Active && !protectedInternal[name] {
				if st, exists := a.rec.Skills[name]; exists {
					if st.Active && st.ByAI {
						a.noticeSkillDeactivation(name)
					}
					st.Active = false
					st.ByAI = false
					st.Once = false
					st.Usable = upd.Usable
					a.rec.Skills[name] = st
				}
			}
			continue
		}
		if !protectedInternal[name] {
			if usable, err := skills.UsableValue(sk, ""); err == nil && usable == "never" {
				// Internal / base-only profiles (usable: "never") must never be
				// activated (or inserted) by client skill updates.
				if upd.Active {
					continue
				}
				if _, exists := a.rec.Skills[name]; !exists {
					continue
				}
			}
		}
		if (childSession || harnessSession || appBuilderSession) && upd.Active && sk.Base && !protectedInternal[name] {
			continue // child/worker, harness_assistant, and app_builder sessions cannot switch to other base modes
		}
		if name == "subagents" && upd.Active && (childSession || targetSwarmActive) {
			continue // child sessions and swarm coordinators cannot activate subagents add-on
		}
		if upd.Active && sk.Base {
			if !skillModeMatches(sk, a.rec.Options.Mode) {
				continue // base skill must match the session's immutable mode
			}
			// Atomically deactivate every other active base: true skill.
			for otherName, otherSt := range a.rec.Skills {
				if otherName == name || !otherSt.Active {
					continue
				}
				if isBaseSkill(otherName) {
					otherSt.Active = false
					otherSt.ByAI = false
					otherSt.Once = false
					otherSt.InContext = false
					a.rec.Skills[otherName] = otherSt
				}
			}
			activatedBase = name
		}
		st := a.rec.Skills[name]
		// Passive: the usable override is stored verbatim (missing key =
		// "" = inherit the skill file's default at resolve time).
		usable := upd.Usable
		switch {
		case upd.Active && !st.Active:
			// User activation: persistent, never once; the user is the
			// activation source. InContext stays as it is — a skill whose
			// body already rode this turn's context is not re-sent.
			st.ByAI = false
			st.Once = false
		case !upd.Active && st.Active:
			// User deactivation of an AI-activated skill: the AI gets one
			// ephemeral notice (a turn-scoped transcript row stripped before
			// commit). The deactivation clears ByAI, so a second
			// deactivation after re-activation never notices again.
			if st.ByAI {
				a.noticeSkillDeactivation(name)
			}
			st.ByAI = false
			st.Once = false
		}
		st.Active = upd.Active
		st.Usable = usable
		if st.Priority == 0 {
			// New entry without a reorder: append, never jump to primary.
			st.Priority = nextSkillPriority(a.rec.Skills)
		}
		a.rec.Skills[name] = st
	}
	for _, name := range m.Unset {
		if protectedInternal[name] {
			continue
		}
		st, ok := a.rec.Skills[name]
		if !ok {
			continue
		}
		if st.Active && st.ByAI {
			a.noticeSkillDeactivation(name)
		}
		delete(a.rec.Skills, name)
	}
	if len(m.Order) > 0 {
		prio := 1
		seen := map[string]bool{}
		for _, name := range m.Order {
			st, ok := a.rec.Skills[name]
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			st.Priority = prio
			a.rec.Skills[name] = st
			prio++
		}
		// Anything the reorder did not name keeps its relative position at
		// the tail (stable by current priority, then name).
		rest := make([]string, 0, len(a.rec.Skills)-len(seen))
		for name := range a.rec.Skills {
			if !seen[name] {
				rest = append(rest, name)
			}
		}
		sortSkillsByNamePriority(a.rec.Skills, rest)
		for _, name := range rest {
			st := a.rec.Skills[name]
			st.Priority = prio
			a.rec.Skills[name] = st
			prio++
		}
	}
	// Pin the active base: true skill (if any) at priority 1 so add-ons always
	// layer cleanly on top of the base skill.
	if activatedBase == "" {
		var activeBases []string
		for name, st := range a.rec.Skills {
			if st.Active && isBaseSkill(name) {
				activeBases = append(activeBases, name)
			}
		}
		if len(activeBases) > 0 {
			sortSkillsByNamePriority(a.rec.Skills, activeBases)
			activatedBase = activeBases[0]
			for _, extra := range activeBases[1:] {
				st := a.rec.Skills[extra]
				st.Active = false
				st.ByAI = false
				st.Once = false
				st.InContext = false
				a.rec.Skills[extra] = st
			}
		}
	}
	if activatedBase != "" {
		if baseSt, ok := a.rec.Skills[activatedBase]; ok && baseSt.Active {
			others := make([]string, 0, len(a.rec.Skills)-1)
			for name := range a.rec.Skills {
				if name != activatedBase {
					others = append(others, name)
				}
			}
			sortSkillsByNamePriority(a.rec.Skills, others)
			baseSt.Priority = 1
			a.rec.Skills[activatedBase] = baseSt
			prio := 2
			for _, name := range others {
				st := a.rec.Skills[name]
				st.Priority = prio
				a.rec.Skills[name] = st
				prio++
			}
		}
	}
	if (childSession || harnessSession || appBuilderSession) && len(protectedInternal) > 0 {
		pinned := make([]string, 0, len(protectedInternal))
		others := make([]string, 0, len(a.rec.Skills))
		for name, st := range a.rec.Skills {
			if protectedInternal[name] {
				if !st.Active {
					st.Active = true
				}
				if (harnessSession && name == "harness_assistant") || (appBuilderSession && name == "app_builder") {
					st.Usable = "never"
				}
				a.rec.Skills[name] = st
				pinned = append(pinned, name)
			} else {
				if (harnessSession || appBuilderSession) && st.Active && isBaseSkill(name) {
					st.Active = false
					st.ByAI = false
					st.Once = false
					st.InContext = false
					a.rec.Skills[name] = st
				}
				others = append(others, name)
			}
		}
		sortSkillsByNamePriority(a.rec.Skills, pinned)
		sortSkillsByNamePriority(a.rec.Skills, others)
		prio := 1
		for _, name := range pinned {
			st := a.rec.Skills[name]
			st.Priority = prio
			a.rec.Skills[name] = st
			prio++
		}
		for _, name := range others {
			st := a.rec.Skills[name]
			st.Priority = prio
			a.rec.Skills[name] = st
			prio++
		}
	}
	if isMonitor {
		for name, st := range a.rec.Skills {
			if name == "swarm_monitor" || !st.Active {
				continue
			}
			if st.ByAI {
				a.noticeSkillDeactivation(name)
			}
			st.Active = false
			st.ByAI = false
			st.Once = false
			st.InContext = false
			a.rec.Skills[name] = st
		}
	}
	// Enforce mutual exclusion: when "swarm" base skill is active on a
	// coordinator (or on any child session), ensure "subagents" is deactivated.
	if childSession || a.rec.Skills["swarm"].Active {
		if subSt, exists := a.rec.Skills["subagents"]; exists && subSt.Active {
			if subSt.ByAI {
				a.noticeSkillDeactivation("subagents")
			}
			subSt.Active = false
			subSt.ByAI = false
			subSt.Once = false
			subSt.InContext = false
			a.rec.Skills["subagents"] = subSt
		}
	}
	a.pruneUnsatisfiedGatedSkills(true)
	a.saveSkills()
	// Complete snapshot back to the client (same shape as the mirror pull).
	a.emit(map[string]any{"type": "session_data", "hostId": a.hostID(), "session": stampHarnessSessionPayload(sessionPayloadPaged(a.rec, 0), a.rec)})
}

// ensureHarnessAssistantSkillLocked guarantees a harness_assistant session
// always keeps "harness_assistant" active at priority 1 with usable="never"
// and no competing base: true skill active.
func ensureHarnessAssistantSkillLocked(rec *SessionRecord) {
	if !isHarnessAssistantRecord(rec) {
		return
	}
	if rec.Skills == nil {
		rec.Skills = map[string]skills.SessionSkill{}
	}
	st := rec.Skills["harness_assistant"]
	st.Active = true
	st.Priority = 1
	st.Usable = "never"
	st.ByAI = false
	st.Once = false
	rec.Skills["harness_assistant"] = st
	others := make([]string, 0, len(rec.Skills))
	for name, cur := range rec.Skills {
		if name == "harness_assistant" {
			continue
		}
		if sk, ok := skillRegistry().getLoaded(name); ok && sk.Base && cur.Active {
			cur.Active = false
			cur.ByAI = false
			cur.Once = false
			cur.InContext = false
			rec.Skills[name] = cur
		}
		others = append(others, name)
	}
	sortSkillsByNamePriority(rec.Skills, others)
	prio := 2
	for _, name := range others {
		cur := rec.Skills[name]
		cur.Priority = prio
		rec.Skills[name] = cur
		prio++
	}
}

// ensureAppBuilderSkillLocked guarantees an app_builder session always keeps
// "app_builder" active at priority 1 with usable="never" and no competing
// base: true skill active.
func ensureAppBuilderSkillLocked(rec *SessionRecord) {
	if !isAppBuilderRecord(rec) {
		return
	}
	if rec.Skills == nil {
		rec.Skills = map[string]skills.SessionSkill{}
	}
	st := rec.Skills["app_builder"]
	st.Active = true
	st.Priority = 1
	st.Usable = "never"
	st.ByAI = false
	st.Once = false
	rec.Skills["app_builder"] = st
	others := make([]string, 0, len(rec.Skills))
	for name, cur := range rec.Skills {
		if name == "app_builder" {
			continue
		}
		if sk, ok := skillRegistry().getLoaded(name); ok && sk.Base && cur.Active {
			cur.Active = false
			cur.ByAI = false
			cur.Once = false
			cur.InContext = false
			rec.Skills[name] = cur
		}
		others = append(others, name)
	}
	sortSkillsByNamePriority(rec.Skills, others)
	prio := 2
	for _, name := range others {
		cur := rec.Skills[name]
		cur.Priority = prio
		rec.Skills[name] = cur
		prio++
	}
}

// pruneUnsatisfiedGatedSkills deactivates any currently active gated subskill
// whose parent requirements are no longer satisfied (e.g. after the user
// unchecks a parent skill or a once parent expires at turn end).
func (a *sessionActor) pruneUnsatisfiedGatedSkills(emitNotice bool) bool {
	if len(a.rec.Skills) == 0 {
		return false
	}
	store := skillRegistry().allWithWorkspace(a.plugins, a.rec.CWD)
	satisfied := skills.Satisfied(store, a.rec.Skills)
	names := make([]string, 0, len(a.rec.Skills))
	for name := range a.rec.Skills {
		names = append(names, name)
	}
	sort.Strings(names)
	changed := false
	for _, name := range names {
		st := a.rec.Skills[name]
		if !st.Active {
			continue
		}
		sk, ok := store[name]
		if !ok || !sk.IsGated() {
			continue
		}
		if skills.RequirementsMet(sk, satisfied) {
			continue
		}
		if emitNotice && st.ByAI {
			a.noticeSkillDeactivation(name)
		}
		st.Active = false
		st.Once = false
		st.InContext = false
		st.ByAI = false
		a.rec.Skills[name] = st
		changed = true
	}
	return changed
}

// noticeSkillDeactivation queues the ephemeral system notice for the AI:
// the user deactivated a skill the AI activated this turn. The notice is a
// turn-scoped transcript row (its meta tag keeps it out of the UI) so the
// worker history and a.rec.Messages stay index-aligned for compaction; it
// is stripped before the turn commits and dropped at turn end when no
// request consumes it.
func (a *sessionActor) noticeSkillDeactivation(name string) {
	if a.state != stateRunning && a.state != stateAwaitAppr && a.state != stateAwaitQ {
		return // no worker to tell — the notice is turn-scoped
	}
	if a.shouldDeferRunningNotice() {
		a.enqueueDeferredNotice(deferredNotice{kind: "skill", skill: name})
		return
	}
	msg := skillNoticeMessage(name)
	msg.TurnIndex = a.rec.TurnSeq
	a.rec.Messages = append(a.rec.Messages, msg)
	a.rec.TotalMsgs = a.rec.globalMsgCount()
	if err := a.saveOrAppend(walMsgEvent(msg)); err != nil {
		a.rec.Messages = a.rec.Messages[:len(a.rec.Messages)-1]
		a.rec.TotalMsgs = a.rec.globalMsgCount()
		return
	}
	a.pendingContext = append(a.pendingContext, msg)
}

// saveSkills persists the session skill map (full-replace WAL event) and
// pings the mirror.
func (a *sessionActor) saveSkills() {
	a.rec.UpdatedAt = time.Now().UnixMilli()
	_ = a.saveOrAppend(walEvent{Type: walTypeSkills, Skills: cloneSkillsMap(a.rec.Skills), UpdatedAt: a.rec.UpdatedAt})
	a.pingChange()
}

// endTurnSkills runs the turn-end skill rules: every once skill
// deactivates and the turn-scoped markers (once/inContext) reset — they
// only describe THIS turn. byAI is NOT turn-scoped: it records who made
// the last activation and survives until the user deactivates or
// re-activates the skill. Reports whether anything changed.
func (a *sessionActor) endTurnSkills() bool {
	changed := false
	for name, st := range a.rec.Skills {
		if !st.Once && !st.InContext {
			continue
		}
		if st.Once {
			st.Active = false
		}
		st.Once, st.InContext = false, false
		a.rec.Skills[name] = st
		changed = true
	}
	if a.pruneUnsatisfiedGatedSkills(false) {
		changed = true
	}
	return changed
}

// stripSkillArtifacts removes the CURRENT turn's use_skill tool
// calls/results — and the ephemeral skill-deactivation notices — from the
// message list before the turn commits. The skill bodies live in the
// ephemeral <skill> prefix of the turns where the skill is active, so the
// raw activation artifacts must never join the persisted context (they
// would duplicate the body forever); notices are request-only by
// contract. Results are matched by the CALL ID of the stripped use_skill
// calls (plus the Details marker), so a refused or failed use_skill —
// whose error result carries no Details — never leaves an orphan
// tool_result behind. An assistant step that carried a use_skill call and
// has nothing visible left afterwards (reasoning only) is dropped with it,
// so the next step does not inherit an empty thinking-only bubble. Only
// messages of turn turnIdx are touched: older committed turns may carry
// their own pre-folded placeholders and stay as they are.
//
// anchor is a.rec.Compaction.KeepFrom (negative when there is no
// compaction state). Every removed message at an index below it shifts the
// kept tail left, so the returned anchor subtracts those removals and is
// clamped to the new transcript length.
func stripSkillArtifactsWithCompactionAt(msgs []provider.Message, baseMsgIdx int, turnIdx int, comp *core.CompactionState) []provider.Message {
	anchor := -1
	if comp != nil {
		anchor = comp.KeepFrom
	}
	out, _ := stripSkillArtifactsOnAt(msgs, baseMsgIdx, turnIdx, anchor, comp)
	return out
}

func stripSkillArtifactsOnAt(msgs []provider.Message, baseMsgIdx int, turnIdx int, anchor int, comp *core.CompactionState) ([]provider.Message, int) {
	callIDs := map[string]bool{}
	for _, msg := range msgs {
		if msg.TurnIndex != turnIdx {
			continue
		}
		for _, c := range msg.Content {
			if block, ok := c.(provider.ToolCallBlock); ok && block.Name == "use_skill" && block.ID != "" {
				callIDs[block.ID] = true
			}
		}
	}
	out := make([]provider.Message, 0, len(msgs))
	adjusted := anchor
	for i, msg := range msgs {
		dropped := false
		if msg.TurnIndex != turnIdx {
			out = append(out, msg)
			continue
		}
		if _, isNotice := msg.Meta[skillNoticeMetaKey]; isNotice {
			dropped = true // ephemeral notice: never committed
		} else {
			hadUseSkill := false
			content := make([]provider.Content, 0, len(msg.Content))
			for _, c := range msg.Content {
				switch block := c.(type) {
				case provider.ToolCallBlock:
					if block.Name == "use_skill" {
						hadUseSkill = true
						continue
					}
				case provider.ToolResultBlock:
					if callIDs[block.CallID] || isUseSkillResult(block) {
						continue
					}
				}
				content = append(content, c)
			}
			switch {
			case len(content) == 0:
				dropped = true
			case hadUseSkill && reasoningOnlyContent(content):
				dropped = true
			default:
				msg.Content = content
				out = append(out, msg)
			}
		}
		if dropped {
			if comp != nil {
				// baseMsgIdx+len(out) is the dropped message's global index in the
				// progressively shifted transcript after all earlier drops.
				core.ShiftCompactionOnDrop(comp, baseMsgIdx+len(out))
			}
			if baseMsgIdx+i < anchor {
				adjusted--
			}
		}
	}
	globalLen := baseMsgIdx + len(out)
	if adjusted >= 0 && adjusted > globalLen {
		adjusted = globalLen
	}
	if comp != nil {
		if comp.KeepFrom > globalLen {
			comp.KeepFrom = globalLen
		}
		if comp.PrunedBefore > globalLen {
			comp.PrunedBefore = globalLen
		}
		for i := range comp.Blocks {
			if comp.Blocks[i].EndIdx > globalLen {
				comp.Blocks[i].EndIdx = globalLen
			}
		}
		comp.SyncMirrors()
	}
	return out, adjusted
}

// reasoningOnlyContent reports whether a stripped assistant step has no
// visible content left: reasoning and empty text only. Any image, tool
// call/result or real text keeps the message.
func reasoningOnlyContent(content []provider.Content) bool {
	for _, c := range content {
		switch block := c.(type) {
		case provider.ReasoningBlock:
		case provider.TextBlock:
			if strings.TrimSpace(block.Text) != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func skillNameFromDetails(details any) string {
	switch d := details.(type) {
	case map[string]any:
		if s, ok := d["skill"].(string); ok {
			return s
		}
	case json.RawMessage:
		var m map[string]any
		if err := json.Unmarshal(d, &m); err == nil {
			if s, ok := m["skill"].(string); ok {
				return s
			}
		}
	case []byte:
		var m map[string]any
		if err := json.Unmarshal(d, &m); err == nil {
			if s, ok := m["skill"].(string); ok {
				return s
			}
		}
	case string:
		var m map[string]any
		if err := json.Unmarshal([]byte(d), &m); err == nil {
			if s, ok := m["skill"].(string); ok {
				return s
			}
		}
	}
	return ""
}

// isUseSkillResult reports whether a tool result belongs to any use_skill
// call. Matching rides on the Details marker stamped by the tool result
// envelope (never on body text).
func isUseSkillResult(res provider.ToolResultBlock) bool {
	return skillNameFromDetails(res.Details) != ""
}

// isUseSkillResultFor reports whether a tool result belongs to a use_skill
// call of the named skill.
func isUseSkillResultFor(res provider.ToolResultBlock, name string) bool {
	return skillNameFromDetails(res.Details) == name
}

// sortSkillsByNamePriority orders names by their stored priority (then
// name) so an unnamed tail keeps its relative position after a reorder.
func sortSkillsByNamePriority(m map[string]skills.SessionSkill, names []string) {
	for i := 1; i < len(names); i++ {
		for j := i; j > 0; j-- {
			a, b := m[names[j-1]], m[names[j]]
			if a.Priority < b.Priority || (a.Priority == b.Priority && names[j-1] <= names[j]) {
				break
			}
			names[j-1], names[j] = names[j], names[j-1]
		}
	}
}

// useSkillUsableGate applies the usability table to a use_skill call
// (file original + session override, via UsableValue): "deny"/"never"
// refuse, "yolo" approves free, "ask" forces human approval. The session
// approvalMode NEVER influences this gate: there is no effective
// "inherit" left to resolve — a session "inherit" (or missing usable)
// simply means the file original applies, and a file without a usable
// key has deny as its original. A skill pinned to ANOTHER mode is refused
// too: the use_skill listing hides it, and guessing its name must not
// activate it (with all of its grants) in this session. Unknown skills are
// refused with a pointer back to the listing — asking a human to approve
// a load that can only fail would be noise.
func useSkillUsableGate(active map[string]skills.SessionSkill, mode string, args json.RawMessage) (verdict string, reason string) {
	return useSkillUsableGateWithStore(skillRegistry().all(), active, mode, args)
}

func useSkillUsableGateWithStore(store map[string]skills.Skill, active map[string]skills.SessionSkill, mode string, args json.RawMessage) (verdict string, reason string) {
	return useSkillUsableGateForSessionWithStore(store, active, mode, SessionKindMain, args)
}

func useSkillUsableGateForSessionWithStore(store map[string]skills.Skill, active map[string]skills.SessionSkill, mode string, sessionKind string, args json.RawMessage) (verdict string, reason string) {
	canon, err := canonicalizeToolArgs(args)
	if err != nil {
		return "refuse", "invalid use_skill arguments: " + err.Error()
	}
	var parsed struct {
		Name string `json:"name"`
	}
	if len(canon) > 0 {
		_ = json.Unmarshal(canon, &parsed)
	}
	sk, ok := store[parsed.Name]
	if !ok {
		return "refuse", "unknown skill (use a name exactly as listed in the use_skill description)"
	}
	if sk.Base {
		return "refuse", "base skills cannot be activated by the model"
	}
	if sk.DisableModelInvocation {
		return "refuse", "skill cannot be invoked autonomously by the model"
	}
	if isSkillForbiddenForSession(parsed.Name, sessionKind, active) {
		return "refuse", "skill is not available for this session role"
	}
	if !skillModeMatches(sk, mode) {
		return "refuse", "skill is not available in this mode"
	}
	usable, err := skills.UsableValue(sk, active[parsed.Name].Usable)
	if err != nil {
		return "refuse", err.Error()
	}
	switch usable {
	case "deny", "never":
		return "refuse", "skill is not available"
	case "ask", "yolo":
		if !skills.RequirementsMet(sk, skills.Satisfied(store, active)) {
			return "refuse", "skill requires an active parent skill"
		}
		if usable == "ask" {
			return "ask", ""
		}
		return "approve", ""
	default: // unreachable: UsableValue only returns the four originals
		return "refuse", "skill is not available"
	}
}
