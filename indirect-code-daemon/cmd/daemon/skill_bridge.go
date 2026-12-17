package main

import (
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/skills"
)

// skillUseRecord notes one use_skill call of this turn (kept on the worker
// for diagnostics/fold matching; the durable activation is the immediate
// skillActivateMsg).
type skillUseRecord struct {
	name string
	once bool
}

// LoadSkill implements tools.UseSkillHost: returns the skill body after the
// usable policy check (effective usable = file original + session
// override; a missing file usable is a deny original). "usable: deny"
// skills are invisible; "ask" requires human approval (the caller-approval
// route via approveTool); "yolo" runs free. The approvalMode never takes
// part here, and a skill pinned to another mode is never served. The body
// text appears exactly once per turn: when it is already in context — it
// rode an earlier use_skill tool_result, or the skill is active and its
// body is in this request's <skill> prefix — the tool answers with a short
// loaded ack instead.
// Hard role/profile security boundaries enforced AFTER add-on skill layering
// so higher-priority add-ons (or autonomous use_skill loads) can never bypass
// child, read-only, or Swarm-mode restrictions.
var subagentToolNames = map[string]bool{
	"invoke_subagent":  true,
	"send_message":     true,
	"await_subagents":  true,
	"manage_subagents": true,
}

var readOnlyDeniedTools = map[string]bool{
	"write":       true,
	"edit":        true,
	"patch":       true,
	"exec_script": true,
	"widget_set":  true,
	"widget_edit": true,
}

var swarmMonitorAllowedTools = map[string]bool{
	"read_board":   true,
	"post_message": true,
	"swarm_wait":   true,
}

func isSwarmMonitorProfile(agentRole, agentProfile string, active map[string]skills.SessionSkill) bool {
	return agentRole == swarmRoleMonitor || agentProfile == "swarm_monitor" || active["swarm_monitor"].Active
}

func isExploreProfile(agentRole, agentProfile string, active map[string]skills.SessionSkill) bool {
	return agentRole == "explore" || agentProfile == "subagent_explore" || active["subagent_explore"].Active
}

func isReadOnlyRoleProfile(agentRole, agentProfile string, active map[string]skills.SessionSkill) bool {
	if isExploreProfile(agentRole, agentProfile, active) || isSwarmMonitorProfile(agentRole, agentProfile, active) {
		return true
	}
	return false
}

func subagentToolsForbidden(sessionKind, agentRole, agentProfile string, active map[string]skills.SessionSkill) bool {
	if sessionKind == SessionKindSwarmWorker {
		return true
	}
	if active["swarm"].Active || active["swarm_worker"].Active || active["swarm_monitor"].Active || active["subagent_explore"].Active {
		return true
	}
	if agentRole == "explore" || agentProfile == "subagent_explore" ||
		agentRole == swarmRoleMonitor || agentProfile == "swarm_monitor" ||
		agentProfile == "swarm_worker" {
		return true
	}
	return false
}

func isSkillForbiddenForSession(skillName, sessionKind string, active map[string]skills.SessionSkill) bool {
	if active["swarm_monitor"].Active {
		return skillName != "swarm_monitor"
	}
	if skillName != "subagents" {
		return false
	}
	if isChildSessionKind(sessionKind) || active["swarm"].Active {
		return true
	}
	return active["subagent_general"].Active ||
		active["subagent_explore"].Active ||
		active["swarm_worker"].Active ||
		active["swarm_monitor"].Active
}

func hardDeniedToolReason(
	toolName string,
	sessionKind string,
	agentRole string,
	agentProfile string,
	depth int,
	forceReadOnly bool,
	active map[string]skills.SessionSkill,
) string {
	if isSwarmMonitorProfile(agentRole, agentProfile, active) {
		if !swarmMonitorAllowedTools[toolName] {
			return fmt.Sprintf("tool %q is disabled for swarm_monitor", toolName)
		}
		return ""
	}
	if isChildSessionKind(sessionKind) {
		switch toolName {
		case "question", "summary", completionToolName:
			return fmt.Sprintf("tool %q is disabled for subagents", toolName)
		}
		if sessionKind == SessionKindSwarmWorker && toolName == messageUserToolName {
			return fmt.Sprintf("tool %q is disabled for swarm workers (use post_message instead)", toolName)
		}
		if toolName == "invoke_subagent" && depth >= maxSubagentDepth {
			return fmt.Sprintf("subagent depth limit reached (max depth %d)", maxSubagentDepth)
		}
	}
	if subagentToolNames[toolName] && subagentToolsForbidden(sessionKind, agentRole, agentProfile, active) {
		return fmt.Sprintf("tool %q is disabled for this session role", toolName)
	}
	if forceReadOnly || isReadOnlyRoleProfile(agentRole, agentProfile, active) {
		if readOnlyDeniedTools[toolName] || skills.IsMCPTool(toolName) {
			return fmt.Sprintf("tool %q is disabled in read-only profile", toolName)
		}
		if toolName == "explore" && isExploreProfile(agentRole, agentProfile, active) {
			return fmt.Sprintf("tool %q is disabled in explore profile", toolName)
		}
	}
	return ""
}

func (w *turnBridge) sessionSkillStore() map[string]skills.Skill {
	return skillRegistry().allWithWorkspace(w.env.plugins, w.sessionCWD)
}

func (w *turnBridge) LoadSkill(name string) (string, error) {
	store := w.sessionSkillStore()
	sk, ok := store[name]
	if !ok {
		return "", fmt.Errorf("unknown skill (ask the user to check the skill name)")
	}
	if sk.Base {
		return "", fmt.Errorf("base skills cannot be activated by the model")
	}
	if sk.DisableModelInvocation {
		return "", fmt.Errorf("skill cannot be invoked autonomously by the model")
	}
	if isSwarmMonitorProfile(w.snap.agentRole, w.snap.agentProfile, w.snap.skills) || isSkillForbiddenForSession(name, w.snap.sessionKind, w.snap.skills) {
		return "", fmt.Errorf("skill is not available for this session role")
	}
	if !skillModeMatches(sk, w.skillEff.Mode) {
		return "", fmt.Errorf("skill is not available in this mode")
	}
	usable, err := skills.UsableValue(sk, w.skillUsableOverride(name))
	if err != nil {
		return "", err
	}
	switch usable {
	case "deny", "never":
		// deny: AI cannot load it (the user may still activate it from the
		// frontend). never: base-only — not even the user sees it, it
		// only contributes when another module imports it.
		return "", fmt.Errorf("skill is not available")
	}
	if !skills.RequirementsMet(sk, w.skillEff.Satisfied) {
		return "", fmt.Errorf("skill requires an active parent skill")
	}
	unlockedHint := formatUnlockedSkillsHint(skillRegistry().newlyUnlockedSkillsForSessionWithStore(store, w.skillEff.Mode, w.snap.skills, w.snap.sessionKind, name))
	if w.skillBodyInContext(name) {
		w.lastSkillDelivered = false
		ack := skillFoldPlaceholder(name)
		if unlockedHint != "" {
			return ack + "\n\n" + unlockedHint, nil
		}
		return ack, nil
	}
	if w.skillsSent == nil {
		w.skillsSent = map[string]bool{}
	}
	w.skillsSent[name] = true
	w.lastSkillDelivered = true
	body := sk.Body
	if unlockedHint != "" {
		if body == "" {
			body = unlockedHint
		} else {
			body = strings.TrimRight(body, "\n") + "\n\n" + unlockedHint
		}
	}
	return body, nil
}

// skillBodyInContext reports whether the skill's body is already in this
// turn's context: delivered by an earlier use_skill result (this turn's
// eff.Delivered, or an earlier call of this very worker the actor has not
// echoed back yet) or carried by the <skill> prefix of the current request
// (active skill in the resolved prefix order).
func (w *turnBridge) skillBodyInContext(name string) bool {
	if w.skillEff.Delivered[name] || w.skillsSent[name] {
		return true
	}
	for _, active := range w.skillEff.Order {
		if active == name {
			return true
		}
	}
	return false
}

// skillUsableOverride reads the session's usable override for one skill.
func (w *turnBridge) skillUsableOverride(name string) string {
	if st, ok := w.snap.skills[name]; ok {
		return st.Usable
	}
	return ""
}

// RecordSkillUse implements tools.UseSkillHost. The activation lands in the
// session record IMMEDIATELY (skillActivateMsg through the actor inbox):
// the skill is active + byAI from this call on, and in-context when its
// body rode this result, so the next request's <skill> prefix omits it.
// Turn-end bookkeeping (once deactivation, artifact drop, marker reset) is
// the actor's job. Always called right after LoadSkill on the same
// goroutine (UseSkillTool.Execute), which is what lastSkillDelivered
// relies on.
func (w *turnBridge) RecordSkillUse(name string, once bool) string {
	delivered := w.lastSkillDelivered
	w.lastSkillDelivered = false
	w.sendInbox(skillActivateMsg{gen: w.snap.gen, name: name, once: once, delivered: delivered})
	w.skillUses = append(w.skillUses, skillUseRecord{name: name, once: once})
	// Mirror the activation onto the worker's local snapshot immediately so
	// consecutive use_skill calls in the same assistant step see the newly
	// active parent (BeforeRequest overwrites w.snap.skills from the actor on
	// the next model step).
	nextSkills := cloneSkillsMap(w.snap.skills)
	if nextSkills == nil {
		nextSkills = map[string]skills.SessionSkill{}
	}
	st, exists := nextSkills[name]
	if !(st.Active && !st.ByAI) {
		st.ByAI = true
		st.Once = once
	}
	st.Active = true
	if delivered {
		st.InContext = true
	}
	if !exists || st.Priority == 0 {
		st.Priority = nextSkillPriority(nextSkills)
	}
	nextSkills[name] = st
	w.snap.skills = nextSkills
	_ = w.resolveSkillPolicy()
	return name
}

// resolveSkillPolicy computes the effective skill policy for this turn and
// projects it onto the registry. Called at turn start and again on every
// mid-turn refresh (the skill map can change live). The resolved policy
// drives the tool list, the approval gate and the ephemeral prefix; the
// MODE is the session's own mode (snapshot options, frontend-derived).
func (w *turnBridge) resolveSkillPolicy() error {
	eff, err := skills.ResolveWithOptions(
		w.sessionSkillStore(),
		w.snap.skills,
		w.snap.options.Mode,
		skills.ResolveOptions{AllowInternalNever: isChildSessionKind(w.snap.sessionKind)},
	)
	if err != nil {
		return err
	}
	w.skillEff = eff
	return nil
}

// effectiveRegistry combines the base mode allowlist with the resolved
// skill policy, applies the shared 20,000-token customization budget across
// eager MCP schemas, <mcp_servers>, and non-builtin skills, and attaches
// MCP bridge + eager tools when >= 1 active MCP server is connected.
func (w *turnBridge) effectiveRegistry() core.Registry {
	activeServers := ActiveServersForSession(w.env.mcpSup, w.env.plugins, w.sessionCWD)
	hasActiveMCP := len(activeServers) > 0

	reg := skillsRegistryWithMCP(w.reg, w.skillEff, hasActiveMCP)
	for toolName := range reg {
		if hardDeniedToolReason(toolName, w.snap.sessionKind, w.snap.agentRole, w.snap.agentProfile, w.snap.depth, w.snap.forceReadOnly, w.snap.skills) != "" {
			delete(reg, toolName)
		}
	}
	_, hasRead := reg["read"]

	store := w.sessionSkillStore()
	var visibleSkills []skills.Skill
	if !isSwarmMonitorProfile(w.snap.agentRole, w.snap.agentProfile, w.snap.skills) {
		visibleSkills = skillRegistry().listVisibleSkillsForSessionWithStore(store, w.skillEff.Mode, w.snap.skills, w.snap.sessionKind)
	}

	mcpHardDenied := func(toolName string) bool {
		return hardDeniedToolReason(toolName, w.snap.sessionKind, w.snap.agentRole, w.snap.agentProfile, w.snap.depth, w.snap.forceReadOnly, w.snap.skills) != ""
	}
	mcpAllowed := hasActiveMCP && !mcpHardDenied("call_mcp_tool") && effectiveMCPToolDecision(w.skillEff, "call_mcp_tool", true) != skills.PolicyDeny
	budgetServers := activeServers
	if !mcpAllowed {
		budgetServers = nil
	}

	budgetOut := ComputeCustomizationBudget(CustomizationBudgetInput{
		Servers:     budgetServers,
		Skills:      visibleSkills,
		Mode:        w.skillEff.Mode,
		HasReadTool: hasRead,
	})

	if mcpAllowed {
		w.mcpPromptSection = budgetOut.MCPPromptSection
		isAgentic := canonicalSessionMode(w.skillEff.Mode) == "agentic"
		mcpBrainDir := ""
		if isAgentic {
			mcpBrainDir = w.brainDir
		}
		host := newSessionMCPHost(w.env.mcpSup, w.env.plugins, w.sessionCWD)
		// Only attach SlowHook when bg_check is available in agentic mode so
		// `background: "always"` MCP tools run foreground in talk mode instead
		// of detaching to an unreachable bg_check tool.
		var slow tools.SlowHook
		if _, hasBgCheck := reg["bg_check"]; hasBgCheck && isAgentic {
			slow = w.slowHook()
		}

		reg["call_mcp_tool"] = tools.NewCallMCPTool(host, mcpBrainDir, slow)

		hasResources := false
		for _, srv := range activeServers {
			if srv.HasResourcesCap {
				hasResources = true
				break
			}
		}
		if hasResources {
			if !mcpHardDenied("list_resources") && effectiveMCPToolDecision(w.skillEff, "list_resources", true) != skills.PolicyDeny {
				reg["list_resources"] = tools.NewListMCPResourcesTool(host, mcpBrainDir)
			}
			if !mcpHardDenied("read_resource") && effectiveMCPToolDecision(w.skillEff, "read_resource", true) != skills.PolicyDeny {
				reg["read_resource"] = tools.NewReadMCPResourceTool(host, mcpBrainDir)
			}
		}
		if !hasRead {
			if !mcpHardDenied("mcp_tool_schema") && effectiveMCPToolDecision(w.skillEff, "mcp_tool_schema", true) != skills.PolicyDeny {
				reg["mcp_tool_schema"] = tools.NewMCPToolSchemaTool(host)
			}
		}
		registeredEager := make(map[string]mcpToolBinding, len(budgetOut.EagerTools))
		for _, spec := range budgetOut.EagerTools {
			if mcpHardDenied(spec.WireName) || effectiveMCPToolDecision(w.skillEff, spec.WireName, true) == skills.PolicyDeny {
				continue
			}
			reg[spec.WireName] = tools.NewEagerMCPTool(host, spec, mcpBrainDir, slow)
			registeredEager[spec.WireName] = mcpToolBinding{
				WireName:       spec.WireName,
				ServerID:       spec.ServerID,
				ServerName:     spec.ServerName,
				RemoteToolName: spec.RemoteToolName,
				Background:     spec.BackgroundMode,
				UIResourceURI:  spec.UIResourceURI,
			}
		}
		w.setEagerBindings(registeredEager)
	} else {
		w.mcpPromptSection = ""
		w.setEagerBindings(nil)
	}

	if t, ok := reg["use_skill"].(*tools.UseSkillTool); ok {
		reg["use_skill"] = &tools.UseSkillTool{
			Host:    t.Host,
			Listing: budgetOut.SkillListing,
		}
	}
	return reg
}
