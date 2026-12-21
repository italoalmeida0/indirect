package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"weak"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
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
	"run_code":    true,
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

var appBuilderToolNames = map[string]bool{
	"app_stage":         true,
	"app_manifest_set":  true,
	"app_backend_test":  true,
	"app_frontend_lint": true,
	"app_deploy":        true,
	"app_server_logs":   true,
}

func isSkillForbiddenForSession(skillName, sessionKind string, active map[string]skills.SessionSkill) bool {
	if skillName == "harness_assistant" && !isHarnessAssistantSession(sessionKind) {
		return true
	}
	if skillName == "app_builder" && !isAppBuilderSession(sessionKind) {
		return true
	}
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

// harnessExtraPaths returns the scoped writable ExtraRoots and read-only
// ReadOnlyExtraRoots granted to a harness_assistant session. All hard-blocked
// secrets/credentials/slot config.json files remain unconditionally denied.
func harnessExtraPaths(rootDir, dataDir string) (writable []string, readOnly []string) {
	if rootDir == "" && dataDir != "" {
		rootDir = newDiskStore(dataDir).rootDir()
	}
	addUnique := func(dst *[]string, p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		for _, cur := range *dst {
			if pathSamePlatform(cur, clean) {
				return
			}
		}
		*dst = append(*dst, clean)
	}
	if dataDir != "" {
		addUnique(&writable, filepath.Join(dataDir, "skills"))
		addUnique(&writable, filepath.Join(dataDir, "plugins"))
		addUnique(&writable, filepath.Join(dataDir, "sessions"))
		addUnique(&writable, filepath.Join(dataDir, "backups"))
	}
	if rootDir != "" {
		addUnique(&writable, filepath.Join(rootDir, "plugins"))
		addUnique(&writable, filepath.Join(rootDir, "brain"))
		addUnique(&readOnly, filepath.Join(rootDir, "logs"))
	}
	return writable, readOnly
}

// harnessHardBlockedToolPath inspects common path-bearing tool arguments for a
// harness_assistant session so pre-tool approval immediately returns VerdictDeny
// (never prompting) when targeting hard-blocked secret/config files.
func harnessHardBlockedToolPath(tool string, args json.RawMessage, cwd string) string {
	switch tool {
	case "read", "write", "edit", "glob", "search", "inspect", "inspect_images", "widget_set", "run_code":
	default:
		return ""
	}
	var m map[string]any
	if len(args) == 0 || json.Unmarshal(args, &m) != nil {
		return ""
	}
	checkVal := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		if tools.IsHardBlockedDaemonSecretPath(raw) {
			return raw
		}
		cand := tools.NormalizePlatformPath(raw)
		if !filepath.IsAbs(cand) && cwd != "" {
			cand = filepath.Join(cwd, cand)
		}
		if tools.IsHardBlockedDaemonSecretPath(cand) {
			return raw
		}
		return ""
	}
	for _, key := range []string{"path", "file_path", "filePath", "absolute_path", "dir", "workdir", "work_dir", "src_file", "glob"} {
		if v, ok := m[key].(string); ok {
			if hit := checkVal(v); hit != "" {
				return hit
			}
		}
	}
	if list, ok := m["paths"].([]any); ok {
		for _, item := range list {
			if v, ok := item.(string); ok {
				if hit := checkVal(v); hit != "" {
					return hit
				}
			}
		}
	} else if v, ok := m["paths"].(string); ok {
		if hit := checkVal(v); hit != "" {
			return hit
		}
	}
	return ""
}

func (w *turnBridge) harnessDirs() (rootDir, dataDir string) {
	if w.env.store != nil {
		dataDir = w.env.store.dataDir
		rootDir = w.env.store.rootDir()
	}
	if rootDir == "" {
		rootDir = w.env.rootDir
	}
	if dataDir == "" {
		dataDir = rootDir
	}
	return rootDir, dataDir
}

func (w *turnBridge) configureHarnessSandbox() {
	if w == nil || w.sandbox == nil {
		return
	}
	rootDir, dataDir := w.harnessDirs()
	ipc := currentAdminIPCInfo(rootDir)
	if isHarnessAssistantSession(w.snap.sessionKind) {
		w.sandbox.SetHarnessAssistant(true)
		writable, readOnly := harnessExtraPaths(rootDir, dataDir)
		for _, p := range writable {
			w.sandbox.AllowExtra(p)
		}
		for _, p := range readOnly {
			w.sandbox.AllowReadOnlyExtra(p)
		}
		extraEnv := map[string]string{}
		if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
			w.sandbox.SetAllowedCLIExe(exe)
			extraEnv[envIndirectBin] = exe
		}
		if dataDir != "" {
			extraEnv[envIndirectDataDir] = dataDir
		}
		if rootDir != "" {
			extraEnv[envIndirectRootDir] = rootDir
		}
		if ipc.Running && ipc.Port > 0 {
			w.sandbox.AllowLoopbackPort(ipc.Port)
			if ipc.Addr != "" {
				extraEnv[envAdminIPCAddr] = ipc.Addr
			}
			ipcTok := strings.TrimSpace(ipc.AssistantToken)
			if ipcTok == "" {
				ipcTok = strings.TrimSpace(ipc.Token)
			}
			if ipcTok != "" {
				extraEnv[envAdminIPCToken] = ipcTok
			}
		}
		w.sandbox.SetExtraEnv(extraEnv)
		return
	}
	if ipc.Running && ipc.Port > 0 {
		w.sandbox.BlockLoopbackPort(ipc.Port)
	}
	if w.env.appsSup != nil {
		for p := range w.env.appsSup.ActiveControlPorts() {
			w.sandbox.BlockLoopbackPort(p)
		}
	}
	if isAppBuilderSession(w.snap.sessionKind) {
		if strings.TrimSpace(w.sessionCWD) != "" {
			w.sandbox.AllowScratch(w.sessionCWD)
		}
		w.sandbox.Lock()
	}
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
		case "question", completionToolName, "goal":
			return fmt.Sprintf("tool %q is disabled for subagents", toolName)
		}
		if sessionKind == SessionKindSwarmWorker && toolName == messageUserToolName {
			return fmt.Sprintf("tool %q is disabled for swarm workers (use post_message instead)", toolName)
		}
		if toolName == "invoke_subagent" && depth >= maxSubagentDepth {
			return fmt.Sprintf("subagent depth limit reached (max depth %d)", maxSubagentDepth)
		}
	}
	if appBuilderToolNames[toolName] && !isAppBuilderSession(sessionKind) {
		return fmt.Sprintf("tool %q is only available inside App Studio builder sessions", toolName)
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
	w.configureHarnessSandbox()
	eff, err := skills.ResolveWithOptions(
		w.sessionSkillStore(),
		w.snap.skills,
		w.snap.options.Mode,
		skills.ResolveOptions{AllowInternalNever: isChildSessionKind(w.snap.sessionKind) || isHarnessAssistantSession(w.snap.sessionKind) || isAppBuilderSession(w.snap.sessionKind)},
	)
	if err != nil {
		return err
	}
	curFP := SnapshotEffectiveSkills(eff).Fingerprint
	w.skillMu.Lock()
	shifted := false
	if w.skillPolicyInit {
		if curFP != w.lastSkillFP || eff.Mode != w.lastSkillMode || !stringSlicesEqual(eff.Order, w.lastSkillOrder) {
			shifted = true
		}
	}
	w.skillPolicyInit = true
	w.lastSkillFP = curFP
	w.lastSkillMode = eff.Mode
	w.lastSkillOrder = append([]string(nil), eff.Order...)
	w.skillEff = eff
	w.skillMu.Unlock()
	if shifted && w.agent != nil {
		w.agent.NotePrefixShift()
	}
	return nil
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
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

	if isHarnessAssistantSession(w.snap.sessionKind) {
		rootDir, dataDir := w.harnessDirs()
		ipc := currentAdminIPCInfo(rootDir)
		slot := ipc.Slot
		if slot == "" {
			slot = inferSlotName(rootDir, dataDir)
		}
		hc := buildHarnessContext(rootDir, dataDir, slot, ipc.Running, ipc.Addr, len(skillFileErrorsListing()))
		if hc != "" {
			if strings.TrimSpace(w.mcpPromptSection) != "" {
				w.mcpPromptSection = strings.TrimRight(w.mcpPromptSection, "\n") + "\n\n" + hc
			} else {
				w.mcpPromptSection = hc
			}
		}
	}

	if t, ok := reg["use_skill"].(*tools.UseSkillTool); ok {
		reg["use_skill"] = &tools.UseSkillTool{
			Host:    t.Host,
			Listing: budgetOut.SkillListing,
		}
	}

	// Goal Mode tool: strictly conditional — visible ONLY on root/main sessions
	// while a goal is active and NOT in forced deadline wrap-up (never on
	// subagents, Swarm workers, non-goal sessions, or WrapUpRequested turns).
	if !isChildSessionKind(w.snap.sessionKind) && w.snap.goalActive && !w.snap.goalWrapUp {
		if gt, ok := w.reg["goal"]; ok {
			reg["goal"] = gt
		}
	} else {
		delete(reg, "goal")
	}

	// Forced deadline wrap-up on App Builder sessions: deterministically lock
	// the tool surface to `app_deploy` + `finish_entire_request` (plus
	// `app_server_logs` for diagnosing a deploy error) so the model cannot
	// keep writing/editing/linting for minutes past the hard deadline.
	isAppBuilderWrapUp := w.snap.goalWrapUp && isAppBuilderSession(w.snap.sessionKind)
	if isAppBuilderWrapUp {
		for toolName := range reg {
			switch toolName {
			case "app_deploy", "finish_entire_request", "app_server_logs":
			default:
				delete(reg, toolName)
			}
		}
	}

	catalogHardDenied := func(toolName string) bool {
		if toolName == "goal" && (!w.snap.goalActive || w.snap.goalWrapUp || isChildSessionKind(w.snap.sessionKind)) {
			return true
		}
		if isAppBuilderWrapUp {
			switch toolName {
			case "app_deploy", "finish_entire_request", "app_server_logs":
			default:
				return true
			}
		}
		return mcpHardDenied(toolName)
	}

	// Preserve monotonically previously-advertised tools within this turn so
	// mid-turn skill deactivation or Plan <-> Build transitions never shrink
	// req.Tools and bust the prompt KV cache. Execution-time permissions remain
	// strictly enforced by BeforeToolExecute + unish.Jail (and fail-closed
	// policy-denied tool wrappers). Hard role/profile denials always strip.
	return turnBridgeCatalog(w).Merge(reg, catalogHardDenied)
}

// frozenSpecTool preserves a previously-advertised tool's exact wire-level
// definition (Name, Description, Schema, Deferred) for KV-cache invariance
// while delegating Execute to the live tool when granted or failing closed
// when the active skill policy denies the tool.
type frozenSpecTool struct {
	live         core.Tool
	deniedReason string
	spec         provider.Tool
}

func (t *frozenSpecTool) Name() string            { return t.spec.Name }
func (t *frozenSpecTool) Description() string     { return t.spec.Description }
func (t *frozenSpecTool) Schema() json.RawMessage { return t.spec.Schema }
func (t *frozenSpecTool) Deferred() bool          { return t.spec.Deferred }

func (t *frozenSpecTool) Execute(ctx context.Context, args json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if t.live != nil {
		return t.live.Execute(ctx, args, progress)
	}
	reason := t.deniedReason
	if reason == "" {
		reason = fmt.Sprintf("tool %q is currently disabled by the active skill policy", t.spec.Name)
	}
	return core.ToolResult{
		IsError: true,
		Content: []provider.Content{provider.TextBlock{Text: reason}},
	}, nil
}

// ToolConcurrencyClass forwards optional structural concurrency metadata when
// backed by a live tool so wrapping never degrades parallel tool scheduling.
func (t *frozenSpecTool) ToolConcurrencyClass(args json.RawMessage) string {
	if t.live == nil {
		return "exclusive"
	}
	if c, ok := t.live.(interface{ ToolConcurrencyClass(json.RawMessage) string }); ok {
		return c.ToolConcurrencyClass(args)
	}
	return "exclusive"
}

// ToolTargetPaths forwards optional structural target-path metadata when
// backed by a live tool.
func (t *frozenSpecTool) ToolTargetPaths(args json.RawMessage) []string {
	if t.live == nil {
		return nil
	}
	if p, ok := t.live.(interface{ ToolTargetPaths(json.RawMessage) []string }); ok {
		return p.ToolTargetPaths(args)
	}
	return nil
}

func toolSpecOf(t core.Tool) provider.Tool {
	deferred := false
	if d, ok := t.(interface{ Deferred() bool }); ok {
		deferred = d.Deferred()
	}
	schema := t.Schema()
	if len(schema) > 0 {
		schema = append(json.RawMessage(nil), schema...)
	}
	return provider.Tool{
		Name:        t.Name(),
		Description: t.Description(),
		Schema:      schema,
		Deferred:    deferred,
	}
}

// SentToolCatalog tracks the monotonic set of tool definitions advertised to
// the LLM in a session so switching Plan <-> Build or activating/deactivating
// skills mid-session never shrinks or reorders req.Tools and busts the prompt
// KV cache. Permissions are enforced at execution time by BeforeToolExecute +
// unish.Jail (and fail-closed wrappers for retained disabled tools).
type SentToolCatalog struct {
	mu          sync.Mutex
	freezeSpecs bool
	sent        map[string]provider.Tool
}

// NewSentToolCatalog creates a monotonic tool catalog. When freezeSpecs is
// true, every previously-advertised tool keeps its exact initial wire
// Description/Schema/Deferred snapshot across turns (maximum KV-cache
// invariance); when false, newly-updated active tool specs (such as an updated
// use_skill listing) take effect while never dropping previously-advertised
// tools.
func NewSentToolCatalog(freezeSpecs bool) *SentToolCatalog {
	return &SentToolCatalog{
		freezeSpecs: freezeSpecs,
		sent:        make(map[string]provider.Tool),
	}
}

// Seed restores previously-advertised tool definitions (e.g. from persisted
// session state across turns/restarts) without overwriting newer entries.
func (c *SentToolCatalog) Seed(defs []provider.Tool) {
	if c == nil || len(defs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = make(map[string]provider.Tool, len(defs))
	}
	for _, d := range defs {
		if d.Name == "" {
			continue
		}
		if _, exists := c.sent[d.Name]; !exists {
			cp := d
			if len(d.Schema) > 0 {
				cp.Schema = append(json.RawMessage(nil), d.Schema...)
			}
			c.sent[d.Name] = cp
		}
	}
}

// SentToolDefinitions returns a deterministic, name-sorted snapshot of all
// previously-advertised tool definitions (matching core.Registry.Specs order).
func (c *SentToolCatalog) SentToolDefinitions() []provider.Tool {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sent) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.sent))
	for name := range c.sent {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]provider.Tool, 0, len(names))
	for _, name := range names {
		d := c.sent[name]
		if len(d.Schema) > 0 {
			d.Schema = append(json.RawMessage(nil), d.Schema...)
		}
		out = append(out, d)
	}
	return out
}

// Merge combines current's active tools with previously-advertised tools in c
// so req.Tools never shrinks or mutates previously-declared schemas when
// switching Plan <-> Build or deactivating a skill. Tools rejected by
// hardDenied (role/profile security boundaries like swarm_monitor or
// subagent_explore) are always stripped.
func (c *SentToolCatalog) Merge(current core.Registry, hardDenied func(toolName string) bool) core.Registry {
	if c == nil {
		return current
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = make(map[string]provider.Tool, len(current))
	}
	if hardDenied != nil {
		for name := range c.sent {
			if hardDenied(name) {
				delete(c.sent, name)
			}
		}
	}
	out := make(core.Registry, max(len(current), len(c.sent)))
	for name, live := range current {
		if hardDenied != nil && hardDenied(name) {
			continue
		}
		if prevSpec, existed := c.sent[name]; existed {
			if c.freezeSpecs {
				out[name] = &frozenSpecTool{live: live, spec: prevSpec}
			} else {
				c.sent[name] = toolSpecOf(live)
				out[name] = live
			}
			continue
		}
		c.sent[name] = toolSpecOf(live)
		out[name] = live
	}
	for name, prevSpec := range c.sent {
		if _, active := out[name]; active {
			continue
		}
		out[name] = &frozenSpecTool{
			live:         nil,
			deniedReason: fmt.Sprintf("tool %q is currently disabled by the active skill policy", name),
			spec:         prevSpec,
		}
	}
	return out
}

// MergeSentToolDefinitions is a pure helper returning the monotonic union of
// prev and current provider.Tool definitions in deterministic sorted name
// order. Previously-advertised definitions keep their exact byte-identical
// Description/Schema/Deferred snapshot unless stripped by hardDenied.
func MergeSentToolDefinitions(prev []provider.Tool, current []provider.Tool, hardDenied func(toolName string) bool) []provider.Tool {
	merged := make(map[string]provider.Tool, len(prev)+len(current))
	for _, d := range prev {
		if d.Name == "" || (hardDenied != nil && hardDenied(d.Name)) {
			continue
		}
		merged[d.Name] = d
	}
	for _, d := range current {
		if d.Name == "" || (hardDenied != nil && hardDenied(d.Name)) {
			continue
		}
		if _, existed := merged[d.Name]; !existed {
			merged[d.Name] = d
		}
	}
	names := make([]string, 0, len(merged))
	for name := range merged {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]provider.Tool, 0, len(names))
	for _, name := range names {
		out = append(out, merged[name])
	}
	return out
}

// ConstantModeToolCatalog projects a constant, mode-scoped tool catalog from
// master: every tool allowed by mode (and not hardDenied) stays declared with
// active grants routed to live implementations and currently-denied tools
// wrapped fail-closed. Switching Plan <-> Build keeps req.Tools 100% constant.
func ConstantModeToolCatalog(
	master core.Registry,
	active core.Registry,
	mode string,
	hardDenied func(toolName string) bool,
) core.Registry {
	out := make(core.Registry, len(master))
	for name, live := range master {
		if !modeAllows(mode, name) {
			continue
		}
		if hardDenied != nil && hardDenied(name) {
			continue
		}
		if activeTool, ok := active[name]; ok {
			out[name] = activeTool
			continue
		}
		out[name] = &frozenSpecTool{
			live:         nil,
			deniedReason: fmt.Sprintf("tool %q is currently disabled by the active skill policy", name),
			spec:         toolSpecOf(live),
		}
	}
	for name, activeTool := range active {
		if _, exists := out[name]; exists {
			continue
		}
		if hardDenied != nil && hardDenied(name) {
			continue
		}
		out[name] = activeTool
	}
	return out
}

// ToolDefinitionsFingerprint returns a deterministic short SHA-256 digest of
// the wire tool list for KV-cache invariance assertions and telemetry.
func ToolDefinitionsFingerprint(defs []provider.Tool) string {
	raw, _ := json.Marshal(defs)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// turnBridgeCatalogs associates a monotonic SentToolCatalog with each active
// turnBridge without mutating turn_worker.go's struct layout, auto-cleaning
// entries via runtime.AddCleanup when a turnBridge is garbage-collected.
var turnBridgeCatalogs sync.Map // map[weak.Pointer[turnBridge]]*SentToolCatalog

func turnBridgeCatalog(w *turnBridge) *SentToolCatalog {
	if w == nil {
		return NewSentToolCatalog(false)
	}
	key := weak.Make(w)
	if existing, ok := turnBridgeCatalogs.Load(key); ok {
		return existing.(*SentToolCatalog)
	}
	cat := NewSentToolCatalog(false)
	actual, loaded := turnBridgeCatalogs.LoadOrStore(key, cat)
	if !loaded {
		runtime.AddCleanup(w, func(k weak.Pointer[turnBridge]) {
			turnBridgeCatalogs.Delete(k)
		}, key)
	}
	return actual.(*SentToolCatalog)
}
