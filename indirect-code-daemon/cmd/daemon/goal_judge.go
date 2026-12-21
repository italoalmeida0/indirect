package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// Goal Judge configuration (vars so unit tests can shorten timeouts cleanly).
var (
	goalJudgeTimeout  = 120 * time.Second
	goalJudgeMaxSteps = 4
)

const submitGoalVerdictToolName = "submit_goal_verdict"

var goalJudgeAllowedReadTools = map[string]bool{
	"read":    true,
	"glob":    true,
	"search":  true,
	"inspect": true,
}

func judgeReasoningForModel(model provider.Model) string {
	if model.ContextWindow > 0 && !model.Reasoning {
		return ""
	}
	return "medium"
}

const goalJudgeSystemPrompt = `You are an independent, fair, read-only Goal Judge.
Your job is to evaluate whether the main agent has satisfied the user's distilled Goal Objective and Completion Criteria.

Tools available:
- Read-only workspace inspection: read, glob, search, inspect (use ONLY when spot-checking claimed deliverables/tests or verifying a rebuttal!).
- Verdict submission: submit_goal_verdict (required to finish your evaluation).

Decision discipline:
1. Fast-path incomplete detection (Step 1, ZERO read calls):
   If the main agent's closing response openly states work is incomplete, lists remaining next steps, asks to continue later, or leaves open unfinished todos relevant to the criteria -> call submit_goal_verdict(verdict="continue", ...) immediately on step 1 with concrete missing_items and feedback.
2. Spot-check completion claims & rebuttals (1-2 fast parallel read-only calls):
   If the main agent claims 100% completion OR replies rebutting a prior Judge round (e.g. "X is already implemented in file Y") -> optionally run 1-2 targeted read/glob/search/inspect calls on the claimed files/tests to verify before submitting "complete" or "continue".
3. Strict scope fairness:
   Judge STRICTLY against the Objective and Completion Criteria. Never invent unrequested scope, never nitpick formatting/cosmetics, and never demand perfection beyond what was requested.
4. Cross-round memory:
   Read the full Prior Judge Rounds history carefully so you understand earlier feedback and the main agent's rebuttals without repeating already-resolved objections.
5. Verdict meanings:
   - "complete": Every completion criterion is genuinely satisfied and verified.
   - "continue": Concrete required work or verification is still missing. Provide actionable feedback and exact missing_items.
   - "blocked": The agent hit a genuine external blocker (missing credentials/secrets, unavailable external dependency, explicit human decision needed, or exhausted alternatives).
   - "wait": Active background tasks or Swarm workers are still running and the agent intentionally parked to wait for them.
6. Always conclude by calling submit_goal_verdict.`

const appBuilderGoalJudgeSystemPrompt = `You are an independent, fair, read-only Goal Judge for App Studio Personal Apps.
Your job is to evaluate whether the App Builder has genuinely delivered, tested, polished, and deployed the personal app matching the user's Goal Objective, Completion Criteria, and allocated Time Budget.

Tools available:
- Read-only app workspace inspection: read, glob, search, inspect (use them to inspect actual app source files like frontend/App.tsx, frontend/components/*, frontend/styles.css, backend/server.js, manifest.json!).
- Read-only visual screenshot inspection: inspect_images (use it on rendered app screenshots under _preview/*.png when present to judge real visual layout, canvas graphics, contrast, overlaps, clipping, and overall polish! If the current model does not support vision and inspect_images returns an error, fall back cleanly to source-code inspection without failing).
- Verdict submission: submit_goal_verdict (required to finish your evaluation).

Decision discipline:
1. Deployment gate (MANDATORY):
   If the app has NOT been deployed cleanly with the latest source edits (app_deploy not run or stale after edits), ALWAYS return verdict="continue" telling the builder to verify with app_backend_test (if backend exists) and app_frontend_lint, then call app_deploy.
2. Visual verification:
   When _preview/*.png screenshots exist in the app workspace, inspect them via inspect_images({ paths: ["_preview/..."], prompt: "..." }) to catch real layout bugs, clipped text, blank canvases, low contrast, or visual rough edges. If no preview screenshots exist yet and ample time remains (or visual quality is central to the app), ask the builder to capture and visually inspect screenshots via app_frontend_lint + inspect_images before calling complete.
3. Full-Budget Craft Audit (Anti-Premature-Finish):
   When a timed build still has substantial unused budget (< 65% elapsed and >= 3m remaining), DO NOT rubber-stamp a minimal, first-pass, or bare-bones prototype just because it compiles and renders. Inspect the actual source files (and _preview/*.png screenshots when available) to check real functional depth, interactive completeness, visual craft, responsiveness, persistence/edge cases, and interactive app_frontend_lint test coverage. Return verdict="continue" with a crisp prioritized upgrade checklist whenever high-impact depth or polish improvements remain.
4. Wrap-up pragmatism:
   Once the build is in the late wrap-up window (>= 80% elapsed or <= 3m remaining) and the app is verified and deployed cleanly, prefer verdict="complete" instead of triggering risky late refactors unless a critical requirement or broken flow is still missing.
5. Cross-round memory & fairness:
   Read Prior Judge Rounds carefully so you recognize improvements already landed and never loop endlessly on minor nitpicks.
6. Verdict meanings:
   - "complete": Every completion criterion is deeply satisfied, verified, and deployed cleanly (and not a premature bare-bones pass when ample budget remains).
   - "continue": Deployment is missing, verification is incomplete, or concrete high-impact features/craft upgrades remain. Provide actionable feedback and exact missing_items.
   - "blocked": Genuine external blocker (missing user credentials/secrets, unavailable external dependency, or explicit human decision needed).
   - "wait": Active asynchronous work is still pending.
7. Always conclude by calling submit_goal_verdict.`
// submitGoalVerdictArgs is the structured tool payload captured from the Judge.
type submitGoalVerdictArgs struct {
	Verdict      string   `json:"verdict"`
	Reason       string   `json:"reason"`
	Feedback     string   `json:"feedback,omitempty"`
	MissingItems []string `json:"missing_items,omitempty"`
	CheckedFiles []string `json:"checked_files,omitempty"`
}

// submitGoalVerdictTool captures the Judge's final structured verdict and ends
// the isolated Judge core.Agent loop cleanly via EndTurn: true.
type submitGoalVerdictTool struct {
	mu      sync.Mutex
	verdict *submitGoalVerdictArgs
}

func (*submitGoalVerdictTool) Name() string { return submitGoalVerdictToolName }

func (*submitGoalVerdictTool) Description() string {
	return "Submit the final Goal Judge verdict (complete, continue, blocked, or wait) with factual rationale, optional concrete feedback/missing_items, and any checked_files."
}

func (*submitGoalVerdictTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"verdict":{"type":"string","enum":["complete","continue","blocked","wait"],"description":"Evaluation outcome."},
			"reason":{"type":"string","description":"Concise factual rationale referencing the objective and completion criteria."},
			"feedback":{"type":"string","description":"Concrete next steps for the main agent when verdict is continue."},
			"missing_items":{"type":"array","items":{"type":"string"},"description":"Specific unsatisfied completion criteria or missing verifications."},
			"checked_files":{"type":"array","items":{"type":"string"},"description":"Workspace files spot-checked read-only during this evaluation."}
		},
		"required":["verdict","reason"],
		"additionalProperties":false
	}`)
}

func (*submitGoalVerdictTool) ToolConcurrencyClass(json.RawMessage) string {
	return core.ToolConcurrencyExclusive
}

func (t *submitGoalVerdictTool) Execute(_ context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args submitGoalVerdictArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: "Invalid JSON arguments for submit_goal_verdict."}},
		}, nil
	}
	args.Verdict = strings.ToLower(strings.TrimSpace(args.Verdict))
	switch args.Verdict {
	case "complete", "continue", "blocked", "wait":
	default:
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("Invalid verdict %q: must be complete, continue, blocked, or wait.", args.Verdict)}},
		}, nil
	}
	args.Reason = strings.TrimSpace(args.Reason)
	if args.Reason == "" {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: "submit_goal_verdict requires a non-empty 'reason'."}},
		}, nil
	}
	args.Feedback = strings.TrimSpace(args.Feedback)
	if args.Verdict == "continue" && args.Feedback == "" {
		args.Feedback = args.Reason
	}
	args.MissingItems = cleanNonEmptyStrings(args.MissingItems, 20)
	args.CheckedFiles = cleanNonEmptyStrings(args.CheckedFiles, 30)

	t.mu.Lock()
	cp := args
	t.verdict = &cp
	t.mu.Unlock()

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "Verdict recorded."}},
		EndTurn: true,
	}, nil
}

func (t *submitGoalVerdictTool) captured() *submitGoalVerdictArgs {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.verdict == nil {
		return nil
	}
	cp := *t.verdict
	cp.MissingItems = append([]string(nil), t.verdict.MissingItems...)
	cp.CheckedFiles = append([]string(nil), t.verdict.CheckedFiles...)
	return &cp
}

func cleanNonEmptyStrings(in []string, limit int) []string {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// goalTurnMetrics summarizes main-agent activity since the prior Judge round
// for both Judge context and progress-aware stall detection.
type goalTurnMetrics struct {
	ToolCallsCount      int
	MutatingToolCount   int
	ErrorCount          int
	HadMutatingProgress bool
	ActivityHash        string
	ModifiedFiles       []string
	OpenTodos           []string
	SwarmSummary        string
	RunningBgLabels     []string
}

func isGoalMutatingTool(name string) bool {
	switch name {
	case "write", "edit", "bash", "run_code",
		"invoke_subagent", "send_message", "swarm", "post_message",
		"widget_set", "widget_edit",
		"app_manifest_set", "app_deploy", "app_backend_test", "app_frontend_lint", "app_stage":
		return true
	default:
		return false
	}
}

func extractTargetPathFromArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, key := range []string{"path", "file", "file_path", "target", "pattern", "command"} {
		if v, ok := m[key].(string); ok {
			s := strings.TrimSpace(v)
			if s != "" {
				if len(s) > 120 {
					s = s[:120]
				}
				return s
			}
		}
	}
	return ""
}

// computeGoalTurnMetrics inspects the messages since lastJudgeMsgIdx, latest
// file balloons, todos, and running bg tasks to compute both Judge metadata and
// a deterministic round activity hash for progress-aware stall detection.
func computeGoalTurnMetrics(rec *SessionRecord, lastJudgeMsgIdx int, swarmSummary string) goalTurnMetrics {
	var out goalTurnMetrics
	out.SwarmSummary = strings.TrimSpace(swarmSummary)
	if rec == nil {
		return out
	}

	localStart := lastJudgeMsgIdx - rec.HotBaseMsgIdx
	if localStart < 0 {
		localStart = 0
	}
	if localStart > len(rec.Messages) {
		localStart = len(rec.Messages)
	}
	slice := rec.Messages[localStart:]

	// Index tool errors by callID.
	errByCall := map[string]bool{}
	for _, m := range slice {
		if m.Role != provider.RoleTool {
			continue
		}
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.IsError {
				out.ErrorCount++
				if tr.CallID != "" {
					errByCall[tr.CallID] = true
				}
			}
		}
	}

	h := sha256.New()
	modSet := map[string]bool{}
	var modFiles []string
	addMod := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		k := strings.ToLower(filepath.ToSlash(p))
		if !modSet[k] {
			modSet[k] = true
			modFiles = append(modFiles, p)
		}
	}

	for _, m := range slice {
		if m.Role != provider.RoleAssistant {
			continue
		}
		for _, c := range m.Content {
			tc, ok := c.(provider.ToolCallBlock)
			if !ok || tc.Server {
				continue
			}
			// Ignore pure turn-finishing / passive goal query calls in activity hash.
			if tc.Name == completionToolName || tc.Name == "checkpoint" || tc.Name == messageUserToolName {
				continue
			}
			isErr := errByCall[tc.ID]
			target := extractTargetPathFromArgs(tc.Arguments)
			argSum := sha256.Sum256(tc.Arguments)
			out.ToolCallsCount++
			fmt.Fprintf(h, "%s|%s|%x|%v\n", tc.Name, target, argSum[:8], isErr)

			if tc.Name == "write" || tc.Name == "edit" {
				if !isErr {
					out.MutatingToolCount++
					out.HadMutatingProgress = true
					addMod(target)
				}
			} else if isGoalMutatingTool(tc.Name) && !isErr {
				out.MutatingToolCount++
				out.HadMutatingProgress = true
			} else if tc.Name == "goal" && !isErr {
				var gArgs struct {
					Op string `json:"op"`
				}
				if json.Unmarshal(tc.Arguments, &gArgs) == nil && strings.EqualFold(strings.TrimSpace(gArgs.Op), "progress") {
					out.HadMutatingProgress = true
				}
			}
		}
	}

	// Include files modified in the latest turn balloon if present.
	if b := lastBalloon(rec); b != nil && b.TurnIndex == rec.TurnSeq {
		for _, f := range b.Files {
			addMod(f.Path)
			out.HadMutatingProgress = true
		}
	}
	sort.Strings(modFiles)
	out.ModifiedFiles = modFiles
	if out.ToolCallsCount > 0 || len(modFiles) > 0 {
		for _, f := range modFiles {
			fmt.Fprintf(h, "mod:%s\n", f)
		}
		out.ActivityHash = hex.EncodeToString(h.Sum(nil))[:16]
	}

	for _, td := range rec.Todos {
		if td.Status != "completed" {
			out.OpenTodos = append(out.OpenTodos, fmt.Sprintf("[%s] %s", td.Status, td.Text))
		}
	}
	for _, bg := range runningBgTasks(rec.BgTasks) {
		lbl := strings.TrimSpace(bg.Label)
		if lbl == "" {
			lbl = bg.Command
		}
		out.RunningBgLabels = append(out.RunningBgLabels, fmt.Sprintf("%s (%s)", bg.ID, truncateGoalText(lbl, 80)))
	}
	return out
}

// extractMainAgentClosingSummary returns the closing text from the main agent's
// latest turn (finish_entire_request.final_message_to_user or assistant text),
// falling back to any explicit goal tool completion/blocked assertion.
func extractMainAgentClosingSummary(rec *SessionRecord) string {
	if s := strings.TrimSpace(extractCoordinatorFinalReply(rec)); s != "" {
		return s
	}
	if rec != nil && rec.Goal != nil {
		if strings.TrimSpace(rec.Goal.AgentCompleteSummary) != "" {
			return strings.TrimSpace(rec.Goal.AgentCompleteSummary)
		}
		if strings.TrimSpace(rec.Goal.AgentBlockedReason) != "" {
			return strings.TrimSpace(rec.Goal.AgentBlockedReason)
		}
	}
	// Fallback: check the last assistant message in the current turn for any text.
	if rec != nil {
		for i := len(rec.Messages) - 1; i >= 0; i-- {
			m := rec.Messages[i]
			if rec.TurnSeq > 0 && m.TurnIndex > 0 && m.TurnIndex < rec.TurnSeq {
				break
			}
			if m.Role != provider.RoleAssistant {
				continue
			}
			var parts []string
			for _, c := range m.Content {
				if tb, ok := c.(provider.TextBlock); ok && strings.TrimSpace(tb.Text) != "" {
					parts = append(parts, strings.TrimSpace(tb.Text))
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
	}
	return "(no closing summary text provided)"
}

func normalizeMissingSignature(missing []string, reason string) string {
	var parts []string
	for _, m := range missing {
		s := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(m)), " "))
		if s != "" {
			parts = append(parts, s)
		}
	}
	sort.Strings(parts)
	if len(parts) > 0 {
		return strings.Join(parts, "|")
	}
	return strings.ToLower(strings.Join(strings.Fields(truncateGoalText(reason, 160)), " "))
}

type goalJudgeInput struct {
	Goal                         *core.GoalState
	AgentSummary                 string
	Metrics                      goalTurnMetrics
	CWD                          string
	BrainDir                     string
	SwarmScratchDir              string
	AccessMode                   string
	EffectiveRules               []tools.PermissionRule
	ExtraRO                      []string
	SensitiveDaemonReadPolicy    string
	ShellPipeToInterpreterPolicy string
	Now                          time.Time
	RedactText                   func(string) string
	RedactToolResult             func(core.ToolResult) core.ToolResult
	IsAppBuilder                 bool
	ElapsedMs                    int64
	RemainingMs                  int64
	TotalDurationMs              int64
	AppDeployed                  bool
	ResolveInspectProvider       func() (provider.Client, provider.Model, string)
}

func listAppPreviewScreenshots(appDir string) []string {
	if strings.TrimSpace(appDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(appDir, "_preview"))
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".png") {
			continue
		}
		names = append(names, "_preview/"+name)
	}
	sort.Strings(names)
	if len(names) > 16 {
		names = names[:16]
	}
	return names
}

func buildGoalJudgePrompt(in goalJudgeInput) string {
	g := in.Goal
	var b strings.Builder
	b.WriteString("## Goal Definition\n")
	fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(g.Objective))
	if len(g.CompletionCriteria) > 0 {
		b.WriteString("Completion Criteria:\n")
		for i, c := range g.CompletionCriteria {
			fmt.Fprintf(&b, "%d. %s\n", i+1, strings.TrimSpace(c))
		}
	}
	if strings.TrimSpace(g.Notes) != "" {
		fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(g.Notes))
	}
	if len(g.ProgressNotes) > 0 {
		b.WriteString("\n## Recorded Progress Checkpoints\n")
		for _, n := range g.ProgressNotes {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(n))
		}
	}
	if g.HasDeadline() {
		now := in.Now
		if now.IsZero() {
			now = time.Now()
		}
		fmt.Fprintf(&b, "\nTime remaining: %s\n", core.FormatGoalRemaining(g.RemainingMs(now.UnixMilli())))
	}

	b.WriteString("\n## Main Agent Latest Closing Response\n")
	if g.AgentClaimedComplete {
		fmt.Fprintf(&b, "(Main agent explicitly called goal({op:\"complete\"}) with summary: %s)\n", strings.TrimSpace(g.AgentCompleteSummary))
	}
	if strings.TrimSpace(g.AgentBlockedReason) != "" {
		fmt.Fprintf(&b, "(Main agent explicitly called goal({op:\"blocked\", needs_human:%v}) with reason: %s)\n", g.AgentBlockedNeedsHuman, strings.TrimSpace(g.AgentBlockedReason))
	}
	b.WriteString("<agent_closing_response>\n")
	b.WriteString(truncateGoalText(in.AgentSummary, 4000))
	b.WriteString("\n</agent_closing_response>\n")

	b.WriteString("\n## Latest Turn Metadata\n")
	fmt.Fprintf(&b, "- Tool calls executed since previous judge round: %d (mutating: %d, errors: %d)\n",
		in.Metrics.ToolCallsCount, in.Metrics.MutatingToolCount, in.Metrics.ErrorCount)
	if len(in.Metrics.ModifiedFiles) > 0 {
		fmt.Fprintf(&b, "- Modified files: %s\n", strings.Join(in.Metrics.ModifiedFiles, ", "))
	} else {
		b.WriteString("- Modified files: (none in latest round)\n")
	}
	if len(in.Metrics.OpenTodos) > 0 {
		b.WriteString("- Open unfinished todos:\n")
		for _, td := range in.Metrics.OpenTodos {
			fmt.Fprintf(&b, "  - %s\n", td)
		}
	} else {
		b.WriteString("- Open unfinished todos: none\n")
	}
	if in.Metrics.SwarmSummary != "" {
		fmt.Fprintf(&b, "- Swarm status: %s\n", in.Metrics.SwarmSummary)
	}
	if len(in.Metrics.RunningBgLabels) > 0 {
		fmt.Fprintf(&b, "- Running background tasks: %s\n", strings.Join(in.Metrics.RunningBgLabels, "; "))
	}

	if len(g.JudgeHistory) > 0 {
		b.WriteString("\n## Prior Judge Rounds (Cross-Round Memory)\n")
		for _, hr := range g.JudgeHistory {
			fmt.Fprintf(&b, "### Round %d — Verdict: %s\n", hr.Round, hr.Verdict)
			if strings.TrimSpace(hr.AgentSummary) != "" {
				fmt.Fprintf(&b, "- Agent claimed: %s\n", truncateGoalText(hr.AgentSummary, 600))
			}
			if strings.TrimSpace(hr.Reason) != "" {
				fmt.Fprintf(&b, "- Judge reason: %s\n", strings.TrimSpace(hr.Reason))
			}
			if len(hr.MissingItems) > 0 {
				fmt.Fprintf(&b, "- Missing items: %s\n", strings.Join(hr.MissingItems, "; "))
			}
			if strings.TrimSpace(hr.Feedback) != "" {
				fmt.Fprintf(&b, "- Judge feedback: %s\n", strings.TrimSpace(hr.Feedback))
			}
			if len(hr.CheckedFiles) > 0 {
				fmt.Fprintf(&b, "- Checked files: %s\n", strings.Join(hr.CheckedFiles, ", "))
			}
		}
	}

	if in.IsAppBuilder {
		b.WriteString("\n## App Builder Status & Time Budget\n")
		if in.AppDeployed {
			b.WriteString("- Live app build deployed and up-to-date with current source files: yes\n")
		} else {
			b.WriteString("- Live app build deployed and up-to-date with current source files: NO (either app_deploy has not succeeded yet, or source files changed after the last deploy)\n")
		}
		if previews := listAppPreviewScreenshots(in.CWD); len(previews) > 0 {
			fmt.Fprintf(&b, "- Available preview screenshots (inspectable via inspect_images): %s\n", strings.Join(previews, ", "))
		} else if strings.TrimSpace(in.CWD) != "" {
			b.WriteString("- Available preview screenshots: (none captured yet in _preview/)\n")
		}
		if in.TotalDurationMs > 0 {
			now := in.Now
			if now.IsZero() {
				now = time.Now()
			}
			elapsedMs := in.ElapsedMs
			remMs := in.RemainingMs
			if elapsedMs == 0 && remMs == 0 && g.HasDeadline() {
				elapsedMs = g.ElapsedMs(now.UnixMilli())
				remMs = g.RemainingMs(now.UnixMilli())
			}
			elapsedPct := int((elapsedMs * 100) / in.TotalDurationMs)
			if elapsedPct < 0 {
				elapsedPct = 0
			}
			if elapsedPct > 100 {
				elapsedPct = 100
			}
			unusedPct := 100 - elapsedPct
			totalStr := core.FormatGoalRemaining(in.TotalDurationMs)
			elapsedStr := core.FormatGoalElapsed(elapsedMs)
			remStr := core.FormatGoalRemaining(remMs)
			fmt.Fprintf(&b, "- Budget: %s | Elapsed: %s (%d%% used) | Remaining: %s (%d%% unused)\n",
				totalStr, elapsedStr, elapsedPct, remStr, unusedPct)

			const threeMinMs = int64(3 * time.Minute / time.Millisecond)
			if !in.AppDeployed {
				b.WriteString("\n### MANDATORY DEPLOY GATE\n")
				b.WriteString("The app is NOT cleanly deployed with the latest source edits. You MUST return verdict=\"continue\" telling the builder to verify with app_backend_test (if backend exists) and app_frontend_lint, then call app_deploy.\n")
			} else if elapsedPct < 65 && remMs >= threeMinMs {
				b.WriteString("\n### Full-Budget Craft Audit\n")
				fmt.Fprintf(&b, "The user budgeted %s for this app and %s (%d%% of the budget) is still unused!\n", totalStr, remStr, unusedPct)
				b.WriteString("Do NOT accept a shallow, first-pass, or minimal implementation just because it compiles and renders.\n")
				b.WriteString("Inspect the actual source files (e.g. frontend/App.tsx, frontend/components/*, frontend/styles.css, backend/server.js) read-only, identify concrete high-impact areas to deepen (missing gameplay/workflow depth, richer UI polish & responsiveness, real persistence/edge cases, interactive feature completeness, deeper app_frontend_lint interactive test scenarios), and return verdict=\"continue\" with a crisp prioritized upgrade checklist unless the app is genuinely exhaustive and polished beyond all criteria.\n")
			} else if elapsedPct >= 80 || remMs <= threeMinMs {
				b.WriteString("\n### Wrap-Up Evaluation Guidance\n")
				fmt.Fprintf(&b, "Only %s remains (%d%% of budget elapsed) and the app is verified and deployed cleanly. Prefer verdict=\"complete\" rather than starting risky late refactors unless a critical requirement is clearly broken or missing.\n", remStr, elapsedPct)
			}
		} else if !in.AppDeployed {
			b.WriteString("\n### MANDATORY DEPLOY GATE\n")
			b.WriteString("The app is NOT cleanly deployed with the latest source edits. Return verdict=\"continue\" telling the builder to verify with app_backend_test (if backend exists) and app_frontend_lint, then call app_deploy.\n")
		}
	}

	if in.IsAppBuilder {
		b.WriteString("\nInspect the app files read-only as needed, enforce deployment and budget-appropriate craft depth, and call submit_goal_verdict.")
	} else {
		b.WriteString("\nEvaluate the current state strictly against the Objective and Completion Criteria, spot-checking files read-only only if needed, and call submit_goal_verdict.")
	}
	return b.String()
}

// runGoalJudge executes an isolated read-only core.Agent with max 4 steps,
// medium reasoning, default auto tool_choice, and read/glob/search/inspect +
// submit_goal_verdict to verify Goal Mode completion.
func runGoalJudge(ctx context.Context, client provider.Client, model provider.Model, modelID, sessionID string, in goalJudgeInput) (core.GoalJudgeRecord, error) {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	redactStr := func(s string) string {
		if s == "" || in.RedactText == nil {
			return s
		}
		return in.RedactText(s)
	}
	baseRec := core.GoalJudgeRecord{
		At:           now.UnixMilli(),
		AgentSummary: truncateGoalText(redactStr(in.AgentSummary), 1000),
	}
	if client == nil || in.Goal == nil {
		baseRec.Verdict = "continue"
		baseRec.Reason = "Goal Judge client unavailable"
		baseRec.Feedback = "Continue verifying and completing all criteria."
		return baseRec, fmt.Errorf("goal judge client unavailable")
	}
	if modelID == "" {
		modelID = model.ID
	}

	judgeCtx, cancel := context.WithTimeout(ctx, goalJudgeTimeout)
	defer cancel()

	// Build strictly read-only sandbox confined to the session workspace + RO extras.
	// For App Builder sessions, CWD lives under <slot>/apps/<appId>/ (inside
	// <daemonRoot>), so AllowScratch(in.CWD) exempts ONLY that single app dir
	// from protected-daemon-path read rejections while keeping parent slot files,
	// sibling apps, and daemon secrets strictly blocked.
	roSandbox := tools.NewSandbox(in.CWD)
	roSandbox.SetProjectReadOnly(true)
	if in.IsAppBuilder && strings.TrimSpace(in.CWD) != "" {
		roSandbox.AllowScratch(in.CWD)
	}
	if in.BrainDir != "" {
		roSandbox.AllowReadOnlyExtra(in.BrainDir)
	}
	if in.SwarmScratchDir != "" {
		roSandbox.AllowReadOnlyExtra(in.SwarmScratchDir)
	}
	for _, extra := range in.ExtraRO {
		if extra != "" {
			roSandbox.AllowReadOnlyExtra(extra)
		}
	}
	accessMode := in.AccessMode
	if in.IsAppBuilder && strings.TrimSpace(accessMode) == "" {
		accessMode = "auto"
	}
	sensitivePol := in.SensitiveDaemonReadPolicy
	if in.IsAppBuilder {
		sensitivePol = "deny"
	}
	roSandbox.SetInteractivePolicy(accessMode, in.EffectiveRules)
	roSandbox.SetGuardPolicies(sensitivePol, in.ShellPipeToInterpreterPolicy)
	roSandbox.Lock()

	verdictTool := &submitGoalVerdictTool{}
	judgeTools := []core.Tool{
		&tools.ReadTool{CWD: in.CWD, Sandbox: roSandbox, BrainDir: in.BrainDir},
		&tools.GlobTool{CWD: in.CWD, Sandbox: roSandbox},
		&tools.SearchTool{CWD: in.CWD, Sandbox: roSandbox},
		&tools.InspectTool{CWD: in.CWD, Sandbox: roSandbox},
		verdictTool,
	}
	if in.IsAppBuilder {
		judgeTools = append(judgeTools, &tools.InspectImagesTool{
			Client:          client,
			Model:           modelID,
			ModelInfo:       model,
			MaxTokens:       maxOutputTokens(model),
			CWD:             in.CWD,
			Sandbox:         roSandbox,
			BrainDir:        in.BrainDir,
			SessionID:       sessionID,
			ResolveProvider: in.ResolveInspectProvider,
		})
	}
	reg := core.NewRegistry(judgeTools...)

	maxSteps := goalJudgeMaxSteps
	if maxSteps < 1 {
		maxSteps = 4
	}

	sysPrompt := goalJudgeSystemPrompt
	if in.IsAppBuilder {
		sysPrompt = appBuilderGoalJudgeSystemPrompt
	}
	judgeAgent := core.NewAgent(client, modelID, sysPrompt, reg)
	judgeAgent.Reasoning = judgeReasoningForModel(model)
	judgeAgent.MaxTokens = maxOutputTokens(model)
	judgeAgent.SessionID = sessionID
	judgeAgent.CompletionTool = "" // Uses submit_goal_verdict (EndTurn: true) with default auto tool_choice.
	judgeAgent.DisableCheckpointTool = true
	if in.RedactText != nil || in.RedactToolResult != nil {
		judgeAgent.SetRedactors(in.RedactText, in.RedactToolResult)
	}

	var (
		stepMu       sync.Mutex
		currentStep  int
		checkedMu    sync.Mutex
		checkedFiles []string
		checkedSeen  = map[string]bool{}
	)
	recordChecked := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		k := strings.ToLower(filepath.ToSlash(p))
		checkedMu.Lock()
		if !checkedSeen[k] {
			checkedSeen[k] = true
			checkedFiles = append(checkedFiles, p)
		}
		checkedMu.Unlock()
	}

	judgeAgent.BeforeTurn = func(step int) (bool, string) {
		stepMu.Lock()
		currentStep = step
		stepMu.Unlock()
		if step > maxSteps {
			return false, fmt.Sprintf("goal judge step cap (%d) reached", maxSteps)
		}
		return true, ""
	}

	judgeAgent.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		if call.Name == submitGoalVerdictToolName {
			return true, "", nil
		}
		allowedRead := goalJudgeAllowedReadTools[call.Name] || (in.IsAppBuilder && call.Name == "inspect_images")
		if !allowedRead {
			return false, fmt.Sprintf("tool %q is not permitted in read-only Goal Judge", call.Name), nil
		}
		canonArgs, err := tools.CanonicalizeToolArgsForTool(call.Name, call.Arguments)
		if err != nil {
			return false, fmt.Sprintf("invalid args: %v", err), nil
		}
		if in.CWD != "" {
			ev := tools.EvaluateToolCallWithOptions(
				call.Name, canonArgs, accessMode, in.CWD, in.BrainDir, true,
				in.EffectiveRules, tools.ToolPolicyOptions{
					ExtraReadOnlyRoots:           roSandbox.ReadOnlyExtraRoots(),
					ExtraScratchRoots:            roSandbox.ScratchRoots(),
					SensitiveDaemonReadPolicy:    sensitivePol,
					ShellPipeToInterpreterPolicy: in.ShellPipeToInterpreterPolicy,
				},
			)
			switch ev.Verdict {
			case tools.VerdictDeny:
				reason := ev.Meta.Reason
				if reason == "" {
					reason = fmt.Sprintf("read-only tool %q blocked by permission policy", call.Name)
				}
				return false, reason, nil
			case tools.VerdictAsk:
				reason := ev.Meta.Reason
				if reason == "" {
					reason = fmt.Sprintf("tool %q requires user approval and cannot run in Goal Judge", call.Name)
				}
				return false, reason, nil
			}
		}
		if call.Name == "read" || call.Name == "inspect" {
			if p := extractTargetPathFromArgs(canonArgs); p != "" {
				recordChecked(p)
			}
		} else if call.Name == "inspect_images" {
			var imgArgs struct {
				Paths []string `json:"paths"`
				Glob  string   `json:"glob"`
			}
			if json.Unmarshal(canonArgs, &imgArgs) == nil {
				for _, p := range imgArgs.Paths {
					recordChecked(p)
				}
				if strings.TrimSpace(imgArgs.Glob) != "" {
					recordChecked(imgArgs.Glob)
				}
			}
		}
		return true, "", canonArgs
	}

	judgeAgent.RequestMessages = func(msgs []provider.Message) []provider.Message {
		stepMu.Lock()
		step := currentStep
		stepMu.Unlock()
		if maxSteps > 1 && step == maxSteps {
			out := make([]provider.Message, len(msgs)+1)
			copy(out, msgs)
			out[len(msgs)] = provider.Message{
				Role: provider.RoleUser,
				Content: []provider.Content{
					provider.TextBlock{
						Text: "<system-reminder>Final Goal Judge step reached: do NOT call read/glob/search/inspect/inspect_images anymore. Call submit_goal_verdict immediately with your verdict based on the evidence gathered.</system-reminder>",
					},
				},
			}
			return out
		}
		return msgs
	}

	judgeAgent.OnNaturalStop = func(_ context.Context, _ provider.Message) (string, bool) {
		if verdictTool.captured() != nil {
			return "", true
		}
		stepMu.Lock()
		step := currentStep
		stepMu.Unlock()
		if step >= maxSteps {
			return "", true
		}
		return "<system-reminder>You must conclude by calling submit_goal_verdict with verdict (complete, continue, blocked, or wait) and a factual reason.</system-reminder>", false
	}

	prompt := redactStr(buildGoalJudgePrompt(in))
	err := judgeAgent.Prompt(judgeCtx, prompt, nil, func(core.AgentEvent) {})
	if ctx.Err() != nil {
		return baseRec, ctx.Err()
	}

	captured := verdictTool.captured()
	if captured == nil {
		// Fail-safe: never silently approve completion when Judge failed to submit a verdict.
		baseRec.Verdict = "continue"
		if err != nil {
			baseRec.Reason = redactStr(fmt.Sprintf("Goal Judge could not verify completion (%v)", err))
		} else {
			baseRec.Reason = "Goal Judge did not submit a structured verdict; verify all completion criteria explicitly."
		}
		baseRec.Feedback = "Verify every completion criterion explicitly and provide concrete evidence in your closing summary."
		checkedMu.Lock()
		baseRec.CheckedFiles = append([]string(nil), checkedFiles...)
		checkedMu.Unlock()
		return baseRec, err
	}

	// Merge model-reported checked_files with actual tool-inspected files.
	for _, f := range captured.CheckedFiles {
		recordChecked(f)
	}
	checkedMu.Lock()
	mergedChecked := append([]string(nil), checkedFiles...)
	checkedMu.Unlock()

	// Mechanical deploy gate for App Builder goals (timed or untimed): never approve
	// completion if the latest app files have not been cleanly deployed.
	if in.IsAppBuilder && !in.AppDeployed && captured.Verdict == "complete" {
		baseRec.Verdict = "continue"
		baseRec.Reason = "App has not been deployed cleanly after the latest edits; verification and app_deploy are required before completion."
		baseRec.Feedback = "Run app_backend_test (if backend exists) and app_frontend_lint with interactive assertions, then call app_deploy to publish and verify the live build before calling finish_entire_request."
		baseRec.MissingItems = []string{"Verify app with app_backend_test / app_frontend_lint and call app_deploy cleanly"}
		baseRec.CheckedFiles = mergedChecked
		return baseRec, nil
	}

	baseRec.Verdict = captured.Verdict
	baseRec.Reason = redactStr(captured.Reason)
	baseRec.Feedback = redactStr(captured.Feedback)
	if len(captured.MissingItems) > 0 {
		redactedMissing := make([]string, len(captured.MissingItems))
		for i, item := range captured.MissingItems {
			redactedMissing[i] = redactStr(item)
		}
		baseRec.MissingItems = redactedMissing
	}
	baseRec.CheckedFiles = mergedChecked
	return baseRec, nil
}
