package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

const (
	// ExploreDefaultMaxTurns caps the in-process explore subagent loop.
	// Generous enough for deep multi-package exploration in large monorepos.
	ExploreDefaultMaxTurns = 40
)

const exploreSystemPrompt = `You are an isolated, read-only codebase and session-history research subagent.
Your job is to investigate the assigned task thoroughly using ONLY the provided read-only tools and return a complete, structured, high-signal technical synthesis.

Rules:
- You are strictly read-only: never attempt to modify files or run commands.
- Prefer targeted search/glob/inspect first, then read specific line ranges rather than dumping unrelated boilerplate.
- Cite exact file paths, line numbers, symbol names, code snippets, and key invariants discovered.
- Return every relevant finding completely and cleanly without omitting important details so the caller never has to repeat your investigation.`

// ExploreArgs holds the input arguments for the explore tool.
type ExploreArgs struct {
	Task       string   `json:"task"`
	FocusPaths []string `json:"focus_paths,omitempty"`
}

// ExploreTool runs a bounded, isolated read-only core.Agent in-process so broad
// multi-file codebase or session-history exploration stays out of the caller's
// main context window while accurately forwarding token usage.
type ExploreTool struct {
	Client    provider.Client
	Model     string
	CWD       string
	Sandbox   *Sandbox
	BrainDir  string
	Reasoning            string
	MaxTokens            int
	ContextWindow        int
	AutoCompactThreshold int
	MaxTurns             int
	SessionID            string

	// SessionHistory or HistorySource optionally enables session_history inside
	// the explore subagent alongside read, glob, search, and inspect.
	SessionHistory *SessionHistoryTool
	HistorySource  SessionHistorySource

	// PDFIngest optionally enables native PDF ingestion for ReadTool inside the
	// explore subagent.
	PDFIngest PDFIngestFunc

	// PDFRenderPage optionally enables high-DPI PDF page/region rendering for
	// ReadTool inside the explore subagent.
	PDFRenderPage PDFRenderPageFunc

	// OnUsage receives incremental provider.Usage deltas from each subagent
	// model turn so session/billing usage accounting remains exact.
	OnUsage func(provider.Usage)

	// BeforeSubTool optionally validates every subagent tool call (for example
	// enforcing parent skill tool decisions or argument restrictions). Returning
	// allowed=false rejects the sub-tool call with reason.
	BeforeSubTool func(tool string, args json.RawMessage) (allowed bool, reason string)

	// RedactText and RedactToolResult optionally scrub sensitive values from
	// sub-tool progress chunks, errors, and outputs inside the explore subagent.
	RedactText       func(string) string
	RedactToolResult func(core.ToolResult) core.ToolResult
}

const exploreSchema = `{"type":"object","required":["task"],"properties":{"task":{"type":"string","description":"Concrete codebase or session-history research question to investigate."},"focus_paths":{"type":"array","items":{"type":"string"},"description":"Optional file or directory paths to prioritize first."}}}`

func (t *ExploreTool) Name() string { return "explore" }

func (t *ExploreTool) Description() string {
	return "Delegate broad multi-file codebase or session-history research to an isolated read-only subagent so raw search/read noise stays out of the main context. Params: `task` (required), `focus_paths` (optional array of paths). Runs a read-only subagent (`read`, `glob`, `search`, `inspect`, `session_history`) and returns its full, untruncated technical synthesis."
}

func (t *ExploreTool) Schema() json.RawMessage {
	return json.RawMessage(exploreSchema)
}

func (t *ExploreTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var a ExploreArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	task := strings.TrimSpace(a.Task)
	if task == "" {
		return core.ToolResult{}, fmt.Errorf("explore: `task` is required")
	}
	if t.Client == nil {
		return core.ToolResult{}, fmt.Errorf("explore: model client unavailable")
	}
	if strings.TrimSpace(t.Model) == "" {
		return core.ToolResult{}, fmt.Errorf("explore: model name unavailable")
	}

	maxTurns := t.MaxTurns
	if maxTurns <= 0 {
		maxTurns = ExploreDefaultMaxTurns
	}

	roSandbox := cloneReadOnlySandbox(t.Sandbox, t.CWD, t.BrainDir)
	reg := t.buildReadOnlyRegistry(roSandbox)

	sub := core.NewAgent(t.Client, t.Model, exploreSystemPrompt, reg)
	sub.Reasoning = t.Reasoning
	sub.MaxTokens = t.MaxTokens
	sub.SessionID = t.SessionID
	sub.CompletionTool = "" // Conversational synthesis; never require finish_entire_request.
	sub.RedactText = t.RedactText
	sub.RedactToolResult = t.RedactToolResult

	currentStep := 0
	turnsUsed := 0
	toolCallsRun := 0
	stoppedByCap := false

	var usageMu sync.Mutex
	var totalUsage provider.Usage
	lastPing := started
	maybeHeartbeat := func() {
		if progress != nil && time.Since(lastPing) >= toolHeartbeatInterval {
			lastPing = time.Now()
			progress("")
		}
	}

	// Track all subagent LLM usage (regular turns + proactive/reactive compaction)
	// via cumulative OnUsage deltas so compaction token costs are never dropped
	// and regular turns are never double-counted.
	sub.OnUsage = func(cum provider.Usage) {
		usageMu.Lock()
		delta := provider.Usage{
			InputTokens:          cum.InputTokens - totalUsage.InputTokens,
			OutputTokens:         cum.OutputTokens - totalUsage.OutputTokens,
			ReasoningTokens:      cum.ReasoningTokens - totalUsage.ReasoningTokens,
			ReasoningTokensKnown: cum.ReasoningTokensKnown,
			CacheReadTokens:      cum.CacheReadTokens - totalUsage.CacheReadTokens,
			CacheWriteTokens:     cum.CacheWriteTokens - totalUsage.CacheWriteTokens,
			CostUSD:              cum.CostUSD - totalUsage.CostUSD,
			CostInputUSD:         cum.CostInputUSD - totalUsage.CostInputUSD,
			CostCacheUSD:         cum.CostCacheUSD - totalUsage.CostCacheUSD,
			CostOutputUSD:        cum.CostOutputUSD - totalUsage.CostOutputUSD,
		}
		totalUsage = cum
		usageMu.Unlock()
		if t.OnUsage != nil {
			t.OnUsage(delta)
		}
	}

	if t.ContextWindow > 0 {
		win := t.ContextWindow
		threshold := t.AutoCompactThreshold
		if threshold <= 0 {
			threshold = 80
		}
		sub.AutoCompact = func(cctx context.Context, _ func(core.AgentEvent)) error {
			notified := false
			_, err := sub.MaybeAutoCompactAt(cctx, win, threshold, func(string) {
				if !notified {
					notified = true
					lastPing = time.Now()
					if progress != nil {
						progress(fmt.Sprintf("step %d · compacting context…", toolCallsRun))
					}
					return
				}
				maybeHeartbeat()
			})
			return err
		}
	}

	sub.BeforeTurn = func(step int) (bool, string) {
		currentStep = step
		if step > maxTurns {
			stoppedByCap = true
			return false, fmt.Sprintf("explore turn cap (%d) reached", maxTurns)
		}
		turnsUsed = step
		return true, ""
	}

	sub.BeforeToolExecute = func(call provider.ToolCallBlock) (bool, string, json.RawMessage) {
		if !isAllowedExploreTool(call.Name) {
			return false, fmt.Sprintf("tool %q is not permitted in read-only explore subagent", call.Name), nil
		}
		canonArgs, err := CanonicalizeToolArgsForTool(call.Name, call.Arguments)
		if err != nil {
			return false, fmt.Sprintf("invalid args: %v", err), nil
		}
		if t.BeforeSubTool != nil {
			if ok, reason := t.BeforeSubTool(call.Name, canonArgs); !ok {
				return false, nonEmpty(reason, fmt.Sprintf("tool %q is not permitted", call.Name)), nil
			}
		}
		if t.Sandbox != nil {
			if mode, interactive := t.Sandbox.InteractiveAccessMode(); interactive {
				ws := t.CWD
				if t.Sandbox.Root != "" {
					ws = t.Sandbox.Root
				}
				ev := EvaluateToolCallWithOptions(call.Name, canonArgs, mode, ws, t.BrainDir, true, t.Sandbox.EffectiveRules(), ToolPolicyOptions{
					ExtraReadOnlyRoots:           t.Sandbox.ReadOnlyExtraRoots(),
					ExtraScratchRoots:            t.Sandbox.ScratchRoots(),
					BlockedLoopbackPorts:         t.Sandbox.BlockedLoopbackPortsCopy(),
					HarnessAssistant:             t.Sandbox.IsHarnessAssistant(),
					AllowedCLIExe:                t.Sandbox.AllowedCLIExeCopy(),
					SensitiveDaemonReadPolicy:    t.Sandbox.SensitiveDaemonReadPolicy(),
					ShellPipeToInterpreterPolicy: t.Sandbox.ShellPipeToInterpreterPolicy(),
				})
				switch ev.Verdict {
				case VerdictDeny:
					return false, nonEmpty(ev.Meta.Reason, fmt.Sprintf("tool %q blocked by permission policy", call.Name)), nil
				case VerdictAsk:
					return false, nonEmpty(ev.Meta.Reason, fmt.Sprintf("tool %q requires user approval and cannot run autonomously inside explore", call.Name)), nil
				}
			}
		}
		return true, "", canonArgs
	}

	sub.RequestMessages = func(msgs []provider.Message) []provider.Message {
		if maxTurns > 1 && currentStep == maxTurns {
			out := make([]provider.Message, len(msgs)+1)
			copy(out, msgs)
			out[len(msgs)] = provider.Message{
				Role: provider.RoleUser,
				Content: []provider.Content{
					provider.TextBlock{
						Text: "<system-reminder>Final explore turn reached: do not call any more tools. Synthesize all findings gathered so far concisely with exact file paths and line numbers.</system-reminder>",
					},
				},
			}
			return out
		}
		return msgs
	}

	prompt := buildExplorePrompt(task, a.FocusPaths)

	err := sub.Prompt(ctx, prompt, nil, func(ev core.AgentEvent) {
		switch e := ev.(type) {
		case core.EvUsage:
			maybeHeartbeat()
		case core.EvToolExecutionStart:
			toolCallsRun++
			lastPing = time.Now()
			if progress != nil {
				progress(formatExploreStepProgress(toolCallsRun, e.Name, e.Args))
			}
		case core.EvTurnStart, core.EvTextDelta, core.EvReasoningDelta, core.EvToolProgress, core.EvRetry:
			maybeHeartbeat()
		}
	})
	if err != nil {
		return core.ToolResult{}, err
	}

	usageMu.Lock()
	finalUsage := totalUsage
	usageMu.Unlock()

	elapsed := time.Since(started)
	synthesis := strings.TrimSpace(extractExploreSynthesis(sub.History(), turnsUsed, toolCallsRun, stoppedByCap))

	attrs := []core.Attr{
		{Key: "turns", Value: strconv.Itoa(turnsUsed)},
		{Key: "tool_calls", Value: strconv.Itoa(toolCallsRun)},
		{Key: "duration", Value: formatExploreDuration(elapsed)},
	}
	if finalUsage.InputTokens > 0 {
		attrs = append(attrs, core.Attr{Key: "in_tokens", Value: strconv.Itoa(finalUsage.InputTokens)})
	}
	if finalUsage.OutputTokens > 0 {
		attrs = append(attrs, core.Attr{Key: "out_tokens", Value: strconv.Itoa(finalUsage.OutputTokens)})
	}
	if stoppedByCap {
		attrs = append(attrs, core.Attr{Key: "turn_cap_reached", Value: "true"})
	}

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: synthesis}},
		Attrs:   attrs,
		Details: map[string]any{
			"turns":            turnsUsed,
			"tool_calls":       toolCallsRun,
			"focus_paths":      a.FocusPaths,
			"input_tokens":     finalUsage.InputTokens,
			"output_tokens":    finalUsage.OutputTokens,
			"turn_cap_reached": stoppedByCap,
			"duration_ms":      elapsed.Milliseconds(),
		},
	}, nil
}

const exploreProgressMaxRunes = 72

func formatExploreStepProgress(step int, toolName string, rawArgs json.RawMessage) string {
	name := strings.Join(strings.Fields(toolName), " ")
	if name == "" {
		name = "tool"
	}
	hint := strings.Join(strings.Fields(extractExploreStepHint(name, rawArgs)), " ")
	var line string
	if hint != "" {
		line = fmt.Sprintf("step %d · %s %s", step, name, hint)
	} else {
		line = fmt.Sprintf("step %d · %s", step, name)
	}
	if utf8.RuneCountInString(line) <= exploreProgressMaxRunes {
		return line
	}
	runes := []rune(line)
	return strings.TrimRight(string(runes[:exploreProgressMaxRunes-1]), " ") + "…"
}

func extractExploreStepHint(toolName string, rawArgs json.RawMessage) string {
	if len(rawArgs) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(rawArgs, &m); err != nil || len(m) == 0 {
		return ""
	}
	pickStr := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
		return ""
	}
	switch toolName {
	case "glob", "search":
		return pickStr("pattern", "query", "path")
	case "session_history":
		if s := pickStr("query", "block_id"); s != "" {
			return s
		}
		if sm, ok := m["start_msg"].(float64); ok {
			if em, okEnd := m["end_msg"].(float64); okEnd && int(em) != int(sm) {
				return fmt.Sprintf("#%d-#%d", int(sm), int(em))
			}
			return fmt.Sprintf("#%d", int(sm))
		}
		return ""
	default:
		return pickStr("path", "pattern", "query", "block_id")
	}
}

func formatExploreDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < 10*time.Second {
		tenths := int((d + 50*time.Millisecond) / (100 * time.Millisecond))
		if tenths < 100 {
			return fmt.Sprintf("%d.%ds", tenths/10, tenths%10)
		}
	}
	totalSecs := int(d.Round(time.Second).Seconds())
	if totalSecs < 60 {
		return fmt.Sprintf("%ds", totalSecs)
	}
	if totalSecs < 3600 {
		m := totalSecs / 60
		s := totalSecs % 60
		if s > 0 {
			return fmt.Sprintf("%dm %ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	}
	h := totalSecs / 3600
	m := (totalSecs % 3600) / 60
	s := totalSecs % 60
	parts := fmt.Sprintf("%dh", h)
	if m > 0 {
		parts += fmt.Sprintf(" %dm", m)
	}
	if s > 0 {
		parts += fmt.Sprintf(" %ds", s)
	}
	return parts
}

func (t *ExploreTool) buildReadOnlyRegistry(roSandbox *Sandbox) core.Registry {
	reg := core.Registry{
		"read":    &ReadTool{CWD: t.CWD, Sandbox: roSandbox, BrainDir: t.BrainDir, PDFIngest: t.PDFIngest, PDFRenderPage: t.PDFRenderPage},
		"glob":    &GlobTool{CWD: t.CWD, Sandbox: roSandbox},
		"search":  &SearchTool{CWD: t.CWD, Sandbox: roSandbox},
		"inspect": &InspectTool{CWD: t.CWD, Sandbox: roSandbox},
	}
	histSrc := t.HistorySource
	if histSrc == nil && t.SessionHistory != nil {
		histSrc = t.SessionHistory.Source
	}
	if histSrc != nil {
		reg["session_history"] = &SessionHistoryTool{Source: histSrc}
	}
	return reg
}

func isAllowedExploreTool(name string) bool {
	switch name {
	case "read", "glob", "search", "inspect", "session_history":
		return true
	default:
		return false
	}
}

// cloneReadOnlySandbox clones parent without mutating the caller's Sandbox
// instance and enforces ProjectReadOnly=true on the clone.
func cloneReadOnlySandbox(parent *Sandbox, cwd, brainDir string) *Sandbox {
	root := cwd
	if parent != nil && parent.Root != "" {
		root = parent.Root
	}
	sb := NewSandbox(root)
	if parent != nil {
		sb.Permissions = parent.Permissions
		for _, extra := range parent.extraRootsCopy() {
			sb.AllowExtra(extra)
		}
		for _, scratch := range parent.ScratchRoots() {
			sb.AllowScratch(scratch)
		}
		for _, roExtra := range parent.ReadOnlyExtraRoots() {
			sb.AllowReadOnlyExtra(roExtra)
		}
		if mode, ok := parent.InteractiveAccessMode(); ok {
			sb.SetInteractivePolicy(mode, parent.EffectiveRules())
		} else if parent.Locked() {
			sb.Lock()
		}
		sb.SetGuardPolicies(parent.SensitiveDaemonReadPolicy(), parent.ShellPipeToInterpreterPolicy())
		if parent.IsHarnessAssistant() {
			sb.SetHarnessAssistant(true)
		}
		if cli := parent.AllowedCLIExeCopy(); cli != "" {
			sb.SetAllowedCLIExe(cli)
		}
		for _, p := range parent.BlockedLoopbackPortsCopy() {
			sb.BlockLoopbackPort(p)
		}
	}
	if strings.TrimSpace(brainDir) != "" {
		sb.AllowExtra(brainDir)
	}
	sb.SetProjectReadOnly(true)
	return sb
}

func buildExplorePrompt(task string, focusPaths []string) string {
	var cleanFocus []string
	for _, p := range focusPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			cleanFocus = append(cleanFocus, trimmed)
		}
	}
	if len(cleanFocus) == 0 {
		return task
	}
	var sb strings.Builder
	sb.WriteString(task)
	sb.WriteString("\n\nFocus paths to prioritize:\n")
	for _, p := range cleanFocus {
		fmt.Fprintf(&sb, "- %s\n", p)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func extractExploreSynthesis(history []provider.Message, turnsUsed, toolCallsRun int, stoppedByCap bool) string {
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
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
			text := strings.Join(parts, "\n\n")
			if stoppedByCap {
				text += fmt.Sprintf("\n\n[Note: explore reached its %d-turn cap after %d tool call%s.]", turnsUsed, toolCallsRun, pluralS(toolCallsRun))
			}
			return text
		}
	}

	// Fallback if the model exhausted its turn budget calling tools without emitting prose.
	var sb strings.Builder
	fmt.Fprintf(&sb, "Explore subagent stopped after %d turn%s and %d read-only tool call%s without a final prose synthesis.", turnsUsed, pluralS(turnsUsed), toolCallsRun, pluralS(toolCallsRun))
	var snippets []string
	for i := len(history) - 1; i >= 0 && len(snippets) < 10; i-- {
		m := history[i]
		if m.Role != provider.RoleTool {
			continue
		}
		for _, c := range m.Content {
			tr, ok := c.(provider.ToolResultBlock)
			if !ok || tr.IsError {
				continue
			}
			body := extractToolResultBodyAndAttrs(tr)
			body = strings.TrimSpace(body)
			if body != "" {
				snippets = append(snippets, body)
				if len(snippets) >= 10 {
					break
				}
			}
		}
	}
	if len(snippets) > 0 {
		sb.WriteString("\n\nMost recent gathered evidence:\n")
		for idx := len(snippets) - 1; idx >= 0; idx-- {
			sb.WriteString("\n---\n")
			sb.WriteString(snippets[idx])
		}
	}
	return sb.String()
}
