package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"indirect/indirect-code-daemon/packages/provider"
)

// ContinueNudgeText is the synthetic user message the agent loop appends
// when the model returns a terminal stop with no visible text and no tool
// calls (typically a thinking-only early stop): instead of ending the
// turn, the loop nudges the model to continue. Frontends hide user
// messages whose trimmed text is wrapped in <system-reminder>...</system-reminder>
// (same idea as TODO activity, which is also transcript-real but display-hidden).
const ContinueNudgeText = "<system-warn>Automated system notice (not from the user): Your previous response was empty or interrupted. Continue your work silently using tools.</system-warn>"

// TalkContinueNudgeText is the conversational equivalent used in Talk mode so
// empty responses are never told to work silently through workspace tools.
const TalkContinueNudgeText = "<system-warn>Automated system notice (not from the user): Your previous response produced no visible reply. Answer the user directly now, or call a tool only if strictly needed.</system-warn>"

// Talk-mode thinking handoff thresholds. When a Talk step streams pure
// reasoning past the phase-aware budget without producing any visible output or
// tool call, the loop harvests the reasoning notes, hands off immediately with
// thinking disabled ("" — 9k tail-weighted design notes on Handoff #1; 4k
// final-attempt notes on Handoff #2), and restores the user's configured
// reasoning effort on the next step.
//
// Phase budgets:
//   - Fast chat / routing:  18s /  3,500 chars
//   - Widget authoring:     28s / 10,000 chars (after loading a Gen-UI skill)
//   - Lint/warning repair:  14s /  3,500 chars (after LINT FAILED or interactive warnings)
const (
	DefaultTalkThinkingHandoffAfter          = 18 * time.Second
	DefaultTalkThinkingHandoffMinChars       = 3500
	DefaultTalkWidgetThinkingHandoffAfter    = 28 * time.Second
	DefaultTalkWidgetThinkingHandoffMinChars = 10000
	DefaultTalkRepairThinkingHandoffAfter    = 14 * time.Second
	DefaultTalkRepairThinkingHandoffMinChars = 3500
	maxThinkingHandoffNotesChars             = 9000
	maxThinkingHandoffFinalNotesChars        = 4000
	maxThinkingHandoffsPerStep               = 2
)

// ErrThinkingHandoffExhausted is returned when a model keeps streaming
// reasoning without producing visible output or tool calls even after
// forced-off thinking handoffs exhaust their retry budget.
var ErrThinkingHandoffExhausted = errors.New("model kept streaming reasoning after thinking handoffs without producing output — try lowering reasoning effort")

// completionNudgeTemplate is the discarded-text nudge. The turn-ending tool
// name is spliced in by the loop (a.CompletionTool), so the nudge always
// names the tool the model can actually call.
const completionNudgeTemplate = "<system-warn>Automated system notice (not from the user): Your conversational text was discarded; the user cannot read it and it is not saved in your context. If the ENTIRE request is finished (every requested change implemented and validated) or the user only asked a question, call %s with final_message_to_user — that parameter delivers your final response. Never call it after an intermediate step. If you need user input, call question. Otherwise, keep working silently through tools, using the checkpoint tool for progress updates.</system-warn>"

const DiscardedTextNudge = "<system-warn>Automated system notice (not from the user): You are sending too much conversational text alongside tool calls. That text is discarded; the user cannot read it and it is not saved in your context. Use reasoning for private thoughts, checkpoint for progress updates, question for user input, and the current mode's completion tool with final_message_to_user for your final response. Continue silently through tools.</system-warn>"

// DefaultLongThinkingNudgeAfter is the per-step thinking duration threshold
// above which the agent loop injects LongThinkingNudgeText before the next
// model call.
const DefaultLongThinkingNudgeAfter = 2 * time.Minute

// DefaultCumulativeThinkingNudgeAfter is the per-turn cumulative thinking
// duration window at which the agent loop injects a gentle non-blocking
// reminder encouraging concrete action (fires at most once per window).
const DefaultCumulativeThinkingNudgeAfter = 5 * time.Minute

// LongThinkingNudgeText is the synthetic <system-reminder> appended after a
// single model step spends at least LongThinkingNudgeAfter thinking. It is
// transcript-real (sent to the provider on the next step; MetaHidden is NOT
// set because filterHidden drops MetaHidden messages before provider calls)
// and display-hidden in the chat UI by the <system-reminder> nudge filter.
const LongThinkingNudgeText = "<system-reminder>\nMinimize thinking tokens. Reason only as much as necessary. Do not loop, re-evaluate correct ideas, or generate long theoretical discussions. Prefer action and verification over endless deliberation. Be concise in both thinking and final response.\n</system-reminder>"

// CumulativeThinkingNudgeText is the gentle non-blocking reminder injected once
// per cumulative thinking window (default 5m) within a single turn.
const CumulativeThinkingNudgeText = "<system-reminder>\nMinimize thinking tokens. You have accumulated substantial thinking time in this turn. Reason only as much as necessary — do not re-plan settled work or over-deliberate trivial commands. Prefer decisive action, writing deliverables, and concrete verification.\n</system-reminder>"

// ParaphraseReasoningNudgeText is the gentle non-blocking reminder injected
// when LoopGuard detects circular paraphrased reasoning below the hard break
// threshold.
const ParaphraseReasoningNudgeText = "<system-reminder>\nYour recent reasoning appears to be repeating the same points in circles. Stop re-evaluating and take a concrete next action (call a tool, make an edit, or report findings).\n</system-reminder>"

// BatchingReminderText is the one-shot advisory reminder injected when a turn
// executes 12+ consecutive single-tool scouting calls without batching.
const BatchingReminderText = "<system-reminder>\nTip: You can batch multiple independent read, search, glob, and inspect calls together in a single turn to run them in parallel (or use run_code with tools.* when available to query across many files in one step).\n</system-reminder>"

// ConsecutiveToolErrorNudgeText is the diagnostic reminder injected after 3
// consecutive steps where every tool call returned an error.
const ConsecutiveToolErrorNudgeText = "<system-reminder>\nThe last 3 consecutive tool steps all failed. Pause, re-read the exact error messages and tool schemas, inspect the relevant files or state, and try a different approach instead of repeating failing calls.\n</system-reminder>"

// EvidenceStagnationNudgeText is the non-blocking reminder injected when
// consecutive read/search calls keep returning identical output (no new evidence).
const EvidenceStagnationNudgeText = "<system-reminder>\nYour recent read/search calls returned identical output (no new evidence). Broaden or change your search pattern, inspect directory structure with glob/inspect, or pivot strategy instead of tweaking flags on the same empty query.\n</system-reminder>"

// StopLengthContinueNudgeText is the concise continuation nudge injected after
// a text-only response truncated at max_tokens (stop_reason=length).
const StopLengthContinueNudgeText = "<system-reminder>\nYour previous response was truncated at max_tokens (stop_reason=length). Continue directly from where you left off without repeating earlier text, or break remaining work into smaller steps.\n</system-reminder>"

// ThinkingStopLengthNudgeText is injected when max_tokens was exhausted solely
// inside reasoning (zero visible text and zero tool calls), preventing the
// amnesiac "continue from where you left off" loop.
const ThinkingStopLengthNudgeText = "<system-reminder>\nYour previous attempt exhausted max_tokens inside reasoning without producing any visible answer or tool call. Do NOT restart long planning. Immediately execute the next concrete action (call a tool or reply directly to the user) with minimal thinking.\n</system-reminder>"

func thinkingStopLengthNudge(completionTool string) string {
	if completionTool != "" {
		return fmt.Sprintf("<system-reminder>\nYour previous attempt exhausted max_tokens inside reasoning without producing a tool call. Do NOT restart long planning. Immediately call your next workspace tool (or %s if finished) with minimal thinking.\n</system-reminder>", completionTool)
	}
	return ThinkingStopLengthNudgeText
}

// StopLengthTruncatedToolMsg is the synthetic error returned for every tool
// call present in a StopLength assistant message (never executed!).
const StopLengthTruncatedToolMsg = "Tool call truncated at max_tokens (stop_reason=length) and was NOT executed to prevent partial or corrupted arguments. Split large edits/writes into smaller chunks or separate calls and retry."

// ErrConsecutiveToolErrors is returned when a turn stops cleanly after
// consecutiveToolErrorStopAt consecutive all-failed tool steps.
var ErrConsecutiveToolErrors = errors.New("stopped after 6 consecutive failed tool steps")

// CheckpointWarnNudge is the first overdue progress notice of a turn. It grants
// a checkpoint slot and encourages calling checkpoint in the SAME tool batch
// alongside the next work tools (zero extra turn cost).
var CheckpointWarnNudge = "<system-warn>Automated system notice (not from the user): Multiple work steps have completed without a progress checkpoint. Call the checkpoint tool now (you can include it in the SAME tool batch alongside your next work tools at zero extra turn cost) with 'status' (20-500 chars user-facing progress delta: what just changed/verified + immediate next step) and 'working_notes' (compact private bullets of verified file paths, symbols, commands/errors, decisions, and next step). Do not send conversational text messages.</system-warn>"

// CheckpointGateNudge is the second overdue progress notice while the previous
// one was never answered. It puts every other tool on hold until a valid
// checkpoint is recorded; checkpoint may still be batched with next work tools
// because Phase-A hoisting executes checkpoint first and lifts the hold.
var CheckpointGateNudge = "<system-warn>Automated system notice (not from the user): A progress checkpoint is overdue: this is the SECOND notice of this turn and no checkpoint was recorded after the first one. Other tools are on hold until a valid checkpoint is recorded. Include the checkpoint tool FIRST in your next response with 'status' (20-500 chars user-facing progress delta) and 'working_notes' (compact private bullets of verified file paths, symbols, commands/errors, decisions, and next step) — you may still include your next work tools in the SAME batch because checkpoint runs first and unlocks them. Do not send conversational text messages.</system-warn>"

// Checkpoint tool names, voluntary threshold, and gate refusal strings. The
// block prefix is a stable contract shared with the frontend's synthetic system
// message filter.
const (
	checkpointToolName          = "checkpoint"
	messageUserToolName         = "message_user"
	voluntaryCheckpointMinSteps = 2

	// CheckpointGateBlockPrefix opens the tool error returned while the
	// checkpoint gate holds every other tool.
	CheckpointGateBlockPrefix = "Blocked: a progress checkpoint is required first. Other tools are on hold until checkpoint is recorded."

	// CheckpointCooldownText is the soft cooldown error returned when
	// checkpoint is called back-to-back or before completing enough work steps
	// without an active runtime notice.
	CheckpointCooldownText = "A checkpoint was already recorded recently (or no work steps have completed yet). Continue working through tools and call checkpoint after making meaningful progress, at your next phase transition, or when requested."
)

// checkpointGate is the per-turn availability state of the checkpoint tool.
// Voluntary checkpoints are allowed once workSteps >= voluntaryCheckpointMinSteps;
// a runtime notice also arms credit, and a second unanswered notice escalates to
// hold, blocking every tool except checkpoint until a valid checkpoint succeeds.
type checkpointGate struct {
	credit    bool
	hold      bool
	workSteps int
}

// CompletionNudgeText returns the discarded-text nudge naming toolName as the
// turn-ending tool.
func CompletionNudgeText(toolName string) string {
	return fmt.Sprintf(completionNudgeTemplate, toolName)
}

// Count non-whitespace characters across tool responses, independent of chunking.
const discardedTextNudgeThreshold = 500

// maxContinueNudges caps consecutive empty-response nudges per turn so a
// model stuck returning nothing cannot burn requests forever; the turn
// then ends normally.
const maxContinueNudges = 3

// maxCompletionNudges caps consecutive completion-prompt nudges per turn.
const maxCompletionNudges = 3

const (
	maxStopLengthContinueNudges          = 2
	maxTurnThinkingStopLengths           = 3
	maxStopLengthTruncatedToolRecoveries = 3
	consecutiveToolErrorWarnAt           = 3
	consecutiveToolErrorStopAt           = 6
	singleReadBatchReminderThreshold     = 12
	evidenceStagnationThreshold          = 4
	maxParallelTools                     = 10
)

type stepOverrides struct {
	forceReasoning    bool
	reasoningValue    string
	handoffAttempt    int
	ephemeralReminder string
}

func forcedOffHandoffAfter(base time.Duration) time.Duration {
	half := base / 2
	if base >= DefaultTalkThinkingHandoffAfter {
		return min(12*time.Second, max(8*time.Second, half))
	}
	if half < 10*time.Millisecond && base >= 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	if half <= 0 {
		return base
	}
	return half
}

func hardSafetyHandoffAfter(base time.Duration) time.Duration {
	if base >= DefaultTalkThinkingHandoffAfter {
		return min(36*time.Second, max(30*time.Second, base))
	}
	return base * 2
}

func hardSafetyHandoffMinChars(minChars int) int {
	quad := minChars * 4
	if minChars >= DefaultTalkThinkingHandoffMinChars {
		return min(24000, max(16000, quad))
	}
	return max(1, quad)
}

type thinkingHandoffError struct {
	Reasoning string
	Elapsed   time.Duration
}

func (e *thinkingHandoffError) Error() string {
	return fmt.Sprintf("thinking handoff after %s", e.Elapsed.Round(time.Second))
}

func stepDownReasoning(current string, attempt int) string {
	cur := provider.NormalizeReasoning(current)
	chain := []string{"max", "xhigh", "high", "medium", "low", "minimum", ""}
	start := -1
	for i, lvl := range chain {
		if lvl == cur {
			start = i
			break
		}
	}
	if start < 0 {
		if attempt > 0 {
			return ""
		}
		return "low"
	}
	idx := start + 1 + max(0, attempt)
	if idx >= len(chain) {
		return ""
	}
	return chain[idx]
}

func extractReasoning(msg provider.Message) string {
	var b strings.Builder
	for _, c := range msg.Content {
		if r, ok := c.(provider.ReasoningBlock); ok && strings.TrimSpace(r.Summary) != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(r.Summary)
		}
	}
	return b.String()
}

func compactThinkingNotes(raw string, maxChars int) string {
	s := strings.TrimSpace(raw)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	const sep = "\n...[middle omitted]...\n"
	if maxChars <= len(sep) {
		return truncateUTF8Prefix(s, maxChars)
	}
	// Tail-weighted compaction (25% head + 75% tail) so finalized design
	// invariants at the end of thinking survive intact.
	budget := maxChars - len(sep)
	headBudget := budget / 4
	tailBudget := budget - headBudget
	head := truncateUTF8Prefix(s, headBudget)
	tail := truncateUTF8Suffix(s, tailBudget)
	return head + sep + tail
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && (s[i]&0xc0) == 0x80 {
		i--
	}
	return s[:i]
}

func truncateUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && (s[i]&0xc0) == 0x80 {
		i++
	}
	return s[i:]
}

type toolCallInfo struct {
	name string
	args json.RawMessage
}

type toolBatchEntry struct {
	callName string
	callArgs json.RawMessage
	result   provider.ToolResultBlock
}

// isRealUserTurnMessage reports whether m is a genuine user-authored turn
// boundary rather than a purely synthetic <system-*> loop nudge. Daemon turns
// frequently prepend <system-reminder>...</system-reminder> blocks (date
// rollover, active todos, running background tasks) ahead of real user text,
// so we strip all leading system wrapper tags before checking for real content.
func isRealUserTurnMessage(m provider.Message) bool {
	if m.Role != provider.RoleUser {
		return false
	}
	if m.Meta["turn_prompt"] == "true" {
		return true
	}
	for _, c := range m.Content {
		if _, ok := c.(provider.TextBlock); !ok {
			return true
		}
	}
	text := strings.TrimSpace(extractText(m))
	for {
		stripped := false
		for _, tag := range []string{"<system-reminder>", "<system_prompt>", "<system-warn>"} {
			closeTag := "</" + tag[1:]
			if strings.HasPrefix(text, tag) {
				if endIdx := strings.Index(text, closeTag); endIdx != -1 {
					text = strings.TrimSpace(text[endIdx+len(closeTag):])
					stripped = true
				}
			}
		}
		if !stripped {
			break
		}
	}
	return text != "" && !strings.HasPrefix(text, "<system-")
}

func currentTurnStartIdx(msgs []provider.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if isRealUserTurnMessage(msgs[i]) {
			return i + 1
		}
	}
	return 0
}

// latestToolBatchInCurrentTurn returns the most recent completed tool-result
// batch at the tail of msgs (within the current turn, ignoring trailing
// <system-*> nudges), along with the index of its triggering assistant message.
func latestToolBatchInCurrentTurn(msgs []provider.Message) ([]toolBatchEntry, int) {
	end := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == provider.RoleTool {
			end = i
			break
		}
		if m.Role == provider.RoleAssistant && strings.TrimSpace(extractText(m)) != "" {
			return nil, -1
		}
		if isRealUserTurnMessage(m) {
			return nil, -1
		}
	}
	if end < 0 {
		return nil, -1
	}
	start := end
	for start > 0 && msgs[start-1].Role == provider.RoleTool {
		start--
	}
	assistantIdx := -1
	calls := map[string]toolCallInfo{}
	for j := start - 1; j >= 0; j-- {
		if msgs[j].Role == provider.RoleAssistant {
			assistantIdx = j
			for _, c := range msgs[j].Content {
				if tc, ok := c.(provider.ToolCallBlock); ok {
					calls[tc.ID] = toolCallInfo{name: tc.Name, args: tc.Arguments}
				}
			}
			break
		}
		if isRealUserTurnMessage(msgs[j]) {
			break
		}
	}
	var entries []toolBatchEntry
	for i := start; i <= end; i++ {
		for _, c := range msgs[i].Content {
			if tr, ok := c.(provider.ToolResultBlock); ok {
				info := calls[tr.CallID]
				entries = append(entries, toolBatchEntry{
					callName: info.name,
					callArgs: info.args,
					result:   tr,
				})
			}
		}
	}
	return entries, assistantIdx
}

func isWidgetLintToolName(name string) bool {
	return name == "widget_set" || name == "widget_edit" || name == "widget_lint"
}

func hasWidgetLintWarnings(text string) bool {
	return strings.Contains(text, "INTERACTIVE WARNINGS")
}

func hasPriorWidgetLintOrEditInTurn(msgs []provider.Message, beforeIdx int) bool {
	if beforeIdx <= 0 {
		return false
	}
	if beforeIdx > len(msgs) {
		beforeIdx = len(msgs)
	}
	turnStart := currentTurnStartIdx(msgs)
	widgetCallIDs := map[string]bool{}
	for i := turnStart; i < beforeIdx; i++ {
		m := msgs[i]
		switch m.Role {
		case provider.RoleAssistant:
			for _, c := range m.Content {
				if tc, ok := c.(provider.ToolCallBlock); ok && isWidgetLintToolName(tc.Name) {
					widgetCallIDs[tc.ID] = true
				}
			}
		case provider.RoleTool:
			for _, c := range m.Content {
				tr, ok := c.(provider.ToolResultBlock)
				if !ok || tr.IsError || !widgetCallIDs[tr.CallID] {
					continue
				}
				hasLintOK := false
				hasLintFailed := false
				for _, inner := range tr.Content {
					tb, ok := inner.(provider.TextBlock)
					if !ok {
						continue
					}
					if strings.Contains(tb.Text, "LINT FAILED") {
						hasLintFailed = true
					}
					if strings.Contains(tb.Text, "LINT OK") {
						hasLintOK = true
					}
				}
				if hasLintOK && !hasLintFailed {
					return true
				}
			}
		}
	}
	return false
}

func isWidgetWorkSkillName(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(s, "genui_") || strings.HasPrefix(s, "generative_ui") {
		return true
	}
	switch s {
	case "mnemonist", "graphology", "talisman", "obliterator", "pandemonium":
		return true
	}
	return false
}

func extractSkillNameFromEntry(e toolBatchEntry) string {
	if len(e.callArgs) > 0 {
		var parsed struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(e.callArgs, &parsed); err == nil && strings.TrimSpace(parsed.Name) != "" {
			return parsed.Name
		}
	}
	if m, ok := e.result.Details.(map[string]any); ok {
		if s, _ := m["skill"].(string); strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func lastToolPassedWidgetLint(msgs []provider.Message) bool {
	entries, assistantIdx := latestToolBatchInCurrentTurn(msgs)
	if len(entries) == 0 {
		return false
	}
	sawLintOK := false
	sawWarnings := false
	for _, e := range entries {
		if e.result.IsError {
			return false
		}
		isWidgetLintTool := isWidgetLintToolName(e.callName)
		for _, inner := range e.result.Content {
			tb, ok := inner.(provider.TextBlock)
			if !ok {
				continue
			}
			if strings.Contains(tb.Text, "LINT FAILED") {
				return false
			}
			if isWidgetLintTool && strings.Contains(tb.Text, "LINT OK") {
				sawLintOK = true
				if hasWidgetLintWarnings(tb.Text) {
					sawWarnings = true
				}
			}
		}
	}
	if !sawLintOK {
		return false
	}
	if !sawWarnings {
		return true
	}
	// Interactive warnings were reported on an otherwise passing lint.
	// Allow at most ONE repair pass in this turn: lock immediately once a prior
	// widget lint/set/edit already ran earlier in this turn so no polish loops
	// can ever happen.
	return hasPriorWidgetLintOrEditInTurn(msgs, assistantIdx)
}

func lastToolIsWidgetRepairStep(msgs []provider.Message) bool {
	if lastToolPassedWidgetLint(msgs) {
		return false
	}
	entries, _ := latestToolBatchInCurrentTurn(msgs)
	if len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if e.callName == "widget_read" && !e.result.IsError {
			return true
		}
		isWidgetLint := isWidgetLintToolName(e.callName)
		if isWidgetLint && e.result.IsError {
			return true
		}
		for _, inner := range e.result.Content {
			tb, ok := inner.(provider.TextBlock)
			if !ok {
				continue
			}
			if isWidgetLint && (strings.Contains(tb.Text, "LINT FAILED") || hasWidgetLintWarnings(tb.Text)) {
				return true
			}
		}
	}
	return false
}

func lastToolIsWidgetWorkStep(msgs []provider.Message) bool {
	// Once a widget passed clean lint (or exhausted its 1 repair pass), the
	// next step is a fast final-reply step rather than widget authoring.
	if lastToolPassedWidgetLint(msgs) {
		return false
	}
	entries, _ := latestToolBatchInCurrentTurn(msgs)
	if len(entries) == 0 {
		return false
	}
	for _, e := range entries {
		if e.callName == "use_skill" && !e.result.IsError {
			if isWidgetWorkSkillName(extractSkillNameFromEntry(e)) {
				return true
			}
		}
	}
	return false
}

func buildPostWidgetLintReplyReminder() string {
	return "<system-reminder>\n" +
		"Your widget ALREADY compiled and passed live render LINT OK in the previous step.\n" +
		"Stop reasoning and DO NOT call widget_set, widget_edit, widget_read, or widget_lint again in this turn.\n" +
		"Reply immediately to the user starting on line 1 with a triple-backtick fenced block (BOTH opening ```generative_ui and closing ``` are REQUIRED so the widget mounts live):\n" +
		"```generative_ui\n" +
		"widget_id: <your_widget_id>\n" +
		"placeholder: <3-8 word label>\n" +
		"state: <optional JSON object>\n" +
		"```\n" +
		"Follow the fence with a concise controls/summary note.\n" +
		"</system-reminder>"
}

func buildThinkingHandoffReminder(notes string, talkMode bool, completionTool string, justPassedWidgetLint bool, attempt int) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	if attempt >= maxThinkingHandoffsPerStep {
		b.WriteString("FINAL EXECUTION ATTEMPT: Previous attempts spent too long reasoning without producing output. STOP ALL DELIBERATION IMMEDIATELY and output your concrete tool call or final answer NOW with ZERO further reasoning.\n")
	}
	if talkMode && justPassedWidgetLint {
		b.WriteString("Your widget ALREADY compiled and passed live render LINT OK in the previous step. Stop reasoning and DO NOT call widget_set, widget_edit, widget_read, or widget_lint again in this turn.\n")
		b.WriteString("Reply directly to the user RIGHT NOW starting on line 1 with a triple-backtick fenced block (BOTH opening ```generative_ui and closing ``` are REQUIRED):\n```generative_ui\nwidget_id: <your_widget_id>\nplaceholder: <3-8 word label>\nstate: <optional JSON object>\n```\nFollowed by a concise controls/summary note.\n")
	} else if talkMode {
		if attempt < maxThinkingHandoffsPerStep {
			b.WriteString("You have finished upfront planning for this step (key design notes preserved below). Stop reasoning and execute your concrete next action IMMEDIATELY:\n")
		}
		b.WriteString("- If you still need a domain craft subskill, call use_skill right now.\n")
		b.WriteString("- If calling widget_set, ship ONE clean, complete, high-craft widget (~180-380 lines for tools/visualizers/dashboards, ~240-440 lines for 3D/RPG games; zero bloated boilerplate). Prefer built-in helpers from \"indirect/kit\".\n")
		b.WriteString("- Resolve CSS variables via cssVar/getComputedStyle before passing colors to Canvas 2D or Chart.js, and use `import type` for TypeScript-only types like CSSProperties.\n")
		b.WriteString("- Once a widget passes clean LINT OK, do NOT call widget_set or widget_edit again — reply immediately to the user with the generative_ui fence at the top. If lint reports INTERACTIVE WARNINGS, fix them in ONE targeted widget_edit call, then reply.\n")
		b.WriteString("- Otherwise call the next tool (widget_edit, web_search, fetch_url) or write your final answer directly to the user.\n")
	} else if completionTool != "" {
		if attempt < maxThinkingHandoffsPerStep {
			b.WriteString("You have finished upfront planning for this step (key design notes preserved below). ")
		}
		b.WriteString("Stop reasoning and execute your next concrete workspace tool call IMMEDIATELY, or call ")
		b.WriteString(completionTool)
		b.WriteString(" if all work is complete and verified.\n")
	} else {
		if attempt < maxThinkingHandoffsPerStep {
			b.WriteString("You have finished upfront planning for this step (key design notes preserved below). ")
		}
		b.WriteString("Stop reasoning and execute your next concrete tool call or write your response directly to the user IMMEDIATELY.\n")
	}
	if strings.TrimSpace(notes) != "" {
		b.WriteString("\n[Design notes from your reasoning]\n")
		b.WriteString(notes)
		b.WriteString("\n")
	}
	b.WriteString("</system-reminder>")
	return b.String()
}

// SanitizeUserText keeps a user-authored message distinguishable from
// synthetic system prompt nudges: when the trimmed text contains or is wrapped in
// system tags (like <system-reminder>, <system_prompt>, or <system-warn>), the tags are stripped so
// the frontend's nudge filter never hides a real user message and users cannot forge system directives.
func SanitizeUserText(s string) string {
	for _, tag := range []string{"system-reminder", "system_prompt", "system-warn"} {
		open := "<" + tag + ">"
		closeTag := "</" + tag + ">"
		t := strings.TrimSpace(s)
		if strings.HasPrefix(t, open) && strings.HasSuffix(t, closeTag) {
			inner := strings.TrimPrefix(t, open)
			inner = strings.TrimSuffix(inner, closeTag)
			s = strings.TrimSpace(inner)
		}
		if strings.Contains(s, open) || strings.Contains(s, closeTag) {
			res := strings.ReplaceAll(s, open, "")
			res = strings.ReplaceAll(res, closeTag, "")
			s = strings.TrimSpace(res)
		}
	}
	return s
}

// StripLeadingSystemPrompt removes any synthetic leading <system-reminder>...</system-reminder>
// or legacy <system_prompt>...</system_prompt> block from a message (e.g. date/mode directives)
// returning the underlying user text. A message may carry MULTIPLE stacked
// blocks (date + mode + custom directives) — strip all of them, not just
// the first (caught on Windows: fork/resend matching saw the second block
// and the stamp poll never matched).
func StripLeadingSystemPrompt(text string) string {
	for {
		stripped := false
		for _, tag := range []string{"<system-reminder>", "<system_prompt>"} {
			closeTag := "</" + tag[1:]
			trimmed := strings.TrimSpace(text)
			if strings.HasPrefix(trimmed, tag) {
				endIdx := strings.Index(trimmed, closeTag)
				if endIdx != -1 {
					text = strings.TrimSpace(trimmed[endIdx+len(closeTag):])
					stripped = true
				}
			}
		}
		if !stripped {
			return text
		}
	}
}

// Agent is a stateful conversation bound to a provider client, a model,
// and a set of tools.
type Agent struct {
	Client provider.Client
	Model  string
	System string
	// SystemDynamic holds volatile per-turn runtime context emitted as a
	// separate uncached system block after System so block 0 stays KV-cache
	// invariant across turns and runtime state changes.
	SystemDynamic string
	Tools         Registry
	Reasoning     string

	// MaxTokens caps the model's output tokens per turn. Zero leaves
	// the field unset on the provider request, letting each provider
	// apply its own default (which can be conservative, e.g. Bedrock
	// defaults to 4096, truncating long writes/edits). Hosts populate
	// this from the resolved model's MaxOutput so large single-turn
	// responses aren't silently cut off with stopReason=length.
	MaxTokens int

	// SessionID is the conversation id, forwarded to providers that
	// support sticky routing. Empty means omitted.
	SessionID string

	// CacheKey, when set, identifies the shared prompt-cache affinity scope
	// (e.g. the root session ID for forked subagents and swarm workers) so
	// child requests share the parent's warm KV-cache prefix.
	CacheKey string

	// MaxToolCalls caps provider-executed server-tool calls per turn.
	// Zero leaves the field unset.
	MaxToolCalls int

	// BeforeToolExecute, if set, is called immediately before each
	// tool runs. Returning (allowed=false, reason) short-circuits
	// the call with an error result containing reason. Optionally,
	// returning a non-nil modifiedArgs replaces the JSON args the
	// tool will see, which lets guards redact / augment / patch the
	// model's request without rewriting the transcript. Empty or
	// malformed modifiedArgs is ignored.
	BeforeToolExecute func(call provider.ToolCallBlock) (allowed bool, reason string, modifiedArgs json.RawMessage)

	// RedactText, if set, scrubs sensitive values (such as configured secret
	// values) from live tool progress chunks, tool errors, and emitted
	// tool-start args. Nil when no secrets are active (zero-overhead fast path).
	RedactText func(string) string

	// RedactToolResult, if set, scrubs sensitive values from the final
	// ToolResult (Content text blocks, Attrs, and Details) before wrapping,
	// persistence, or UI emission. Nil when no secrets are active.
	RedactToolResult func(ToolResult) ToolResult

	// BeforeStart replaces the complete system prompt once per runtime session
	// or explicit prompt/model reset, before any turn starts. It is not called
	// for ordinary follow-up messages or tool-loop steps.
	BeforeStart func(context.Context, string) string

	// BeforeTurn, if set, is called before each turn's model call.
	// Returning (allowed=false, reason) aborts the turn; reason is
	// surfaced as an assistant-like status line. Used for rate-
	// limiting, business-hour gates, and deny-by-default setups.
	BeforeTurn func(step int) (allowed bool, reason string)

	// BeforeRequest refreshes runtime configuration on the agent goroutine before
	// every provider request, including retries. In-flight requests are untouched.
	// Kept as-is: it mutates runtime config, not message context.
	BeforeRequest func(context.Context) error

	// CheckpointNudgeExtra, when set, supplies host state text folded
	// into every SECOND progress-checkpoint notice of a turn (the 2nd,
	// 4th, ... notice; odd notices stay plain). It runs on the agent
	// goroutine at notice time, so it can read live host state; an
	// empty return adds nothing.
	CheckpointNudgeExtra func() string

	// ModelSwitchExtra, when set, supplies optional live host state text
	// (such as active goals, checklist, or subagents) folded into the
	// automatic <model_switch> continuity handoff when a session changes
	// models mid-conversation. Runs outside a.mu.
	ModelSwitchExtra func() string

	// LastModel records the most recent model name that produced an assistant
	// turn for this session. Hosts seed it from persisted session metadata on
	// resume so hot-window restarts still detect cross-model switches.
	LastModel string

	// CompletionTool selects the tool-only response protocol. When nonempty,
	// free assistant text is discarded at ingress, before events or persistence.
	// Thinking and tool content survive. Empty enables conversational text.
	// Hosts refresh this alongside the tool registry before each request.
	CompletionTool string

	// DisableCheckpointTool disables the per-turn checkpoint gate and periodic
	// checkpoint progress nudges (used on child/worker agents).
	DisableCheckpointTool bool

	// LongThinkingNudgeAfter configures the per-step thinking duration threshold
	// at or above which the loop appends LongThinkingNudgeText before the next
	// LLM call. Zero selects DefaultLongThinkingNudgeAfter (2 minutes); any
	// negative value disables the nudge.
	LongThinkingNudgeAfter time.Duration

	// CumulativeThinkingNudgeAfter configures the per-turn cumulative thinking
	// duration window at which the loop appends CumulativeThinkingNudgeText
	// (once per window). Zero selects DefaultCumulativeThinkingNudgeAfter
	// (5 minutes); any negative value disables the nudge.
	CumulativeThinkingNudgeAfter time.Duration

	// TalkMode marks conversational Talk sessions: uses Talk-appropriate empty
	// nudges and enables the mid-stream ThinkingHandoffAfter guard by default.
	TalkMode bool

	// ThinkingHandoffAfter, when > 0 (or zero with TalkMode=true, which selects
	// DefaultTalkThinkingHandoffAfter), interrupts a runaway thinking-only
	// stream, preserves its design notes in an ephemeral handoff reminder, and
	// runs one immediate execution call with thinking disabled. Negative
	// disables the handoff even when TalkMode is true.
	ThinkingHandoffAfter time.Duration

	// ThinkingHandoffMinChars sets the minimum reasoning chars accumulated
	// before ThinkingHandoffAfter can trigger (zero selects
	// DefaultTalkThinkingHandoffMinChars).
	ThinkingHandoffMinChars int

	// OnNaturalStop, if set, is invoked right before runLoop emits EvDone{}
	// on a natural stop (no tool calls, not cancelled/aborted, after empty/
	// completion nudges). Returning (nudge != "", done == false) appends nudge
	// and continues the loop instead of finishing the turn.
	OnNaturalStop func(ctx context.Context, lastMsg provider.Message) (nudge string, done bool)

	// MaxRateLimitRetries, when > 0, caps consecutive retries for transient
	// rate-limit / capacity rejections (QuotaKindCapacityRateLimit) before
	// returning a structured *QuotaOrCapacityError instead of spinning in
	// long backoff. Zero keeps the default unlimited retry schedule.
	MaxRateLimitRetries int

	// CompactionExtraContext, when set, supplies live host context (such as
	// an active <subagents> snapshot) preserved across compaction summaries.
	CompactionExtraContext func() string

	// RetrySchedule overrides the backoff between upstream attempts (nil
	// selects the default schedule). The last entry repeats forever: a
	// retryable upstream failure never ends the turn — only success or
	// context cancellation (user stop / shutdown) does.
	RetrySchedule []time.Duration

	// OnEvent, if set, mirrors every AgentEvent the loop emits to
	// this callback in addition to the per-Prompt sink. Used by the
	// extension manager to fan events out to subscribed extensions
	// without each caller having to compose sinks manually.
	OnEvent func(AgentEvent)

	// OnMessageAppended, if set, fires every time a message is
	// appended to the in-memory transcript by the agent loop — the
	// initial user prompt, each finalised assistant message, and
	// each tool-results message. Derived context (provider image
	// mirrors) never fires this hook: it exists only in the
	// request, never in the transcript.
	// Hosts wire this to the on-disk session so that turns are
	// durable as soon as they happen, instead of only being
	// flushed on a clean exit.
	OnMessageAppended func(provider.Message)

	// TurnIndex is the host's current turn sequence, stamped onto every
	// message the agent appends (user, assistant, tool). Unique per
	// session only. Hosts set it before each turn; zero leaves
	// messages unstamped (readers derive boundaries).
	TurnIndex int
	// PersistentTurns keeps daemon tasks alive across provider/compaction
	// failures and per-request deadlines. The parent context owns Stop.
	// Completion tools or exhausted consecutive nudge budgets end a task;
	// failed requests retry with backoff without spending the nudge budget.
	PersistentTurns bool

	// OnUsage, if set, fires after every turn's usage row arrives,
	// carrying the cumulative usage for the session. Hosts wire
	// this to the on-disk session so the persisted total stays
	// current and a crash recovers the right cost figure.
	OnUsage func(cumulative provider.Usage)

	// OnCompactionState, if set, fires after every successful Compact
	// with the new incremental chain head (previous summary + merged
	// file ops + KeepFrom anchor + count). Hosts persist it on the
	// session record so the next summarization — even after a restart —
	// is an update, not a from-scratch re-summary, and so projection
	// can re-derive the compacted context.
	// This is the ONLY state a host needs to persist for compaction:
	// the transcript log itself is append-only and unchanged.
	OnCompactionState func(state *CompactionState)

	// OnReadLedgerReset, if set, fires after compaction commits or when
	// ViewLatch.PrunedBefore / cold-cache pruning clears older context so
	// hosts can reset FileTracker ReadLedger covered ranges without losing
	// unread-overwrite-guard tracking. Runs outside a.mu.
	OnReadLedgerReset func()

	// OnPostCompactionReminder, if set, fires once after a real compaction
	// commit advances CompactionState.Count. Returning a non-empty reminder
	// appends a single append-only <system-reminder> message (never mutating
	// earlier messages or static prefix) so active Goals re-anchor once after
	// compaction while staying 100% KV-cache invariant on subsequent steps.
	// Runs outside a.mu.
	OnPostCompactionReminder func(compactionRev int) string

	// OnCacheMissAnomaly, if set, fires with a structured diagnostic event
	// when a step completes inside CacheMissTTLWindow with an unexplained
	// prompt-cache read drop (no intentional prefix shift). Runs outside a.mu
	// and never injects model prompt noise.
	OnCacheMissAnomaly func(CacheMissAnomaly)

	// LastRequestAt records the timestamp when the most recent provider
	// request started. Used by MaybeFlushColdCacheViewLatch to opportunistically
	// advance ViewLatch once the prompt cache is already cold (> 5 minutes).
	LastRequestAt time.Time

	// Now, when set, overrides wall-clock time for prompt-cache TTL monitoring
	// and cold-cache ViewLatch checks (defaults to time.Now).
	Now func() time.Time

	// AutoCompact, if set, runs before EVERY model request of the
	// agent loop — including mid-loop between tool batches — so a
	// long run compacts proactively instead of burning a failed
	// overflowing request first. The hook owns the window/threshold
	// policy (hosts know the model); it typically calls
	// a.MaybeAutoCompact. Returning an error aborts the loop. Runs
	// outside a.mu, so the hook may call any Agent method.
	AutoCompact func(ctx context.Context, sink func(AgentEvent)) error

	// MaxWireImages, KeepWireImages, and MaxWireImageBytes tune the live-image
	// hysteresis wire window (zero values select DefaultMaxWireImages=16,
	// DefaultKeepWireImages=10, DefaultMaxWireImageBytes=24MiB).
	MaxWireImages     int
	KeepWireImages    int
	MaxWireImageBytes int

	// RequestMessages, if set, transforms the request-only message list
	// right before it goes to the provider. The daemon uses it to inject
	// the ephemeral <skill></skill> prefix before the current turn's
	// message: it is computed per request and NEVER feeds back into the
	// transcript, so skill prefixes never pollute the persisted history.
	// Runs inside a.mu (keep it fast and pure).
	RequestMessages func([]provider.Message) []provider.Message

	// Preparation caches the effective prompt separately from its unmodified
	// base so a model or session reset cannot stack extension appendices.
	startPrepared                                    bool
	startGeneration                                  uint64
	startBase, startSystem, startModel, startSession string

	mu       sync.Mutex
	messages []provider.Message
	// baseMsgIdx is the global raw transcript index corresponding to messages[0]
	// when a host trims older compacted prefix turns out of resident RAM.
	// Zero means messages starts at global index 0.
	baseMsgIdx int
	// compactionState is the incremental chain head. Seeded from the session file on resume
	// (SeedCompactionState) and advanced by every Compact call.
	compactionState *CompactionState
	// contextWindow caches the last known model context window reported to
	// MaybeAutoCompactAt so Tier-2 merge checks can enforce the 15% cap.
	contextWindow int
	// rev increments whenever the transcript slice is replaced or a
	// message is appended. The UI uses it as a cheap redraw cache key
	// so typing doesn't copy/rebuild a long transcript on
	// every keypress.
	rev  uint64
	cost CostTracker

	// recentToolKeys is the sliding loop-prevention window: the last
	// toolLoopWindow non-exempt canonical call keys, oldest first.
	recentToolKeys []string

	// Provider-anchored context calibration & compaction hysteresis state (guarded by mu).
	lastReportedInputTokens  int
	lastReportedEstTokens    int
	lastReportedCompactCount int
	underestimateFactor      float64
	lastPostCompactTokens    int

	// Runtime prompt-cache miss detector state (guarded by mu).
	lastCacheReqAt        time.Time
	lastCachePromptTokens int
	lastCacheModel        string
	cachePrefixEpoch      uint64

	// Speculative background FoldBlock preparation state (guarded by specMu).
	specMu       sync.Mutex
	specInFlight bool
	specCancel   context.CancelFunc
	specDone     chan struct{}
	specPrepared *preparedFoldBlock

	// checkpointGate is the per-turn checkpoint availability state. It is reset
	// by every runLoop (so a resumed turn restarts clean) and owned by the same
	// mutex as the transcript.
	checkpointGate checkpointGate
}

// NewAgent returns an Agent with sensible defaults.
func NewAgent(client provider.Client, model, system string, tools Registry) *Agent {
	a := &Agent{
		Client: client,
		Model:  model,
		System: system,
		Tools:  tools,
	}
	// NewAgent enables the tool-only protocol when the registry carries the
	// single turn-ending tool. Without it the agent keeps conversational text.
	if _, ok := tools["finish_entire_request"]; ok {
		a.CompletionTool = "finish_entire_request"
	}
	return a
}

// Messages returns a copy of the effective model context: the
// append-only history projected through the compaction chain head
// (latest summary + kept tail). Use History for the full log.
func (a *Agent) Messages() []provider.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	return append([]provider.Message(nil), out...)
}

// SetBaseMsgIdx sets the global raw transcript offset corresponding to
// Messages/History index 0 when older compacted turns have been trimmed from RAM.
func (a *Agent) SetBaseMsgIdx(n int) {
	if n < 0 {
		n = 0
	}
	a.mu.Lock()
	a.baseMsgIdx = n
	a.rev++
	a.mu.Unlock()
}

// BaseMsgIdx returns the global raw transcript offset of History()[0].
func (a *Agent) BaseMsgIdx() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.baseMsgIdx
}

// History returns a copy of the full append-only transcript — every
// message ever appended, including ones the compaction chain has
// summarized away. The history is the source of truth persisted by
// hosts; the model never sees it
// directly, only its projection.
func (a *Agent) History() []provider.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]provider.Message, len(a.messages))
	copy(out, a.messages)
	return out
}

// ContextSnapshot returns the provider-neutral inputs that make up the
// current model context. Hosts use the snapshot for read-only inspection
// and token estimation without racing a tool-registry replacement or
// transcript append. Messages reflect the actual post-projection,
// post-filter, post-ViewLatch, and post-RequestMessages context.
func (a *Agent) ContextSnapshot() (system string, tools []provider.Tool, messages []provider.Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	msgs := a.BuildContextLocked()
	if a.RequestMessages != nil {
		msgs = a.RequestMessages(msgs)
	}
	messages = append([]provider.Message(nil), msgs...)
	return combineSystemPrompt(a.System, a.SystemDynamic), a.Tools.Specs(), messages
}

// Revision returns a monotonically increasing transcript version.
// It is cheap to query and changes whenever Messages() would return
// different transcript content because of append/set operations.
func (a *Agent) Revision() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rev
}

// SetTools swaps the tool registry. Used by /reload-ext to hand
// the agent a fresh registry after extension subprocesses have been
// respawned (and their freshly-registered tools merged in).
func (a *Agent) SetTools(reg Registry) {
	a.mu.Lock()
	a.Tools = reg
	a.mu.Unlock()
}

// SetMessages replaces the append-only history (used when resuming a
// session). Pair with SeedCompactionState so projection can re-derive
// the effective context; the slice must be the full log, not an
// already-compacted view.
func (a *Agent) SetMessages(msgs []provider.Message) {
	a.CancelSpeculativeFold()
	a.mu.Lock()
	defer a.mu.Unlock()
	prevLen := len(a.messages)
	a.messages = append(a.messages[:0], msgs...)
	if len(msgs) == 0 {
		a.resetStartLocked()
		a.lastReportedInputTokens = 0
		a.lastReportedEstTokens = 0
		a.lastReportedCompactCount = 0
		a.underestimateFactor = 0
		a.lastPostCompactTokens = 0
		a.notePrefixShiftLocked()
	} else if len(msgs) < prevLen {
		a.notePrefixShiftLocked()
	}
	a.rev++
}

// AppendUserContext adds a user-role message to the transcript without
// starting a model turn. Hosts use it for context gathered outside the agent
// loop, such as the output of an explicitly invoked shell command.
func (a *Agent) AppendUserContext(text string, meta map[string]string) {
	msg := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    meta,
	}
	a.stampTurn(&msg)
	a.mu.Lock()
	a.messages = append(a.messages, msg)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(msg)
}

// Cost returns the cumulative usage.
func (a *Agent) Cost() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.Total
}

// SeedCost sets the cumulative usage as a baseline before the first
// turn runs. Used when transferring state from another agent (model
// or provider switch) so the running cost meter doesn't reset to 0.
func (a *Agent) SeedCost(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.Seed(u)
}

// LastTurnUsage returns the per-turn usage of the most recent
// completed turn. Metrics only (per-turn usage event for the UI):
// it never drives context occupancy, which is always counted locally.
func (a *Agent) LastTurnUsage() provider.Usage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cost.LastTurn
}

// SeedLastTurnUsage primes the per-turn snapshot. Used on resume so
// the per-turn usage event reflects the last turn in the session file
// instead of starting at zero.
func (a *Agent) SeedLastTurnUsage(u provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cost.LastTurn = u
}

// AddSubagentUsage atomically folds subagent usage into both the cumulative
// session total and the active turn's LastTurn usage snapshot.
func (a *Agent) AddSubagentUsage(delta provider.Usage) (total, last provider.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cost.hasTotal {
		a.cost.Total = a.cost.Total.Add(delta)
	} else {
		a.cost.Total = delta
		a.cost.hasTotal = true
	}
	a.cost.LastTurn = a.cost.LastTurn.Add(delta)
	return a.cost.Total, a.cost.LastTurn
}

// stampTurn tags m with the current turn before it joins the transcript.
// An already-stamped message keeps its id (fork prefixes, repairs).
func (a *Agent) stampTurn(m *provider.Message) {
	if m.ID == "" {
		m.ID = provider.NewMessageID()
	}
	if m.TurnIndex == 0 {
		m.TurnIndex = a.TurnIndex
	}
}

// fireMessageAppended invokes OnMessageAppended without holding the
// agent mutex, so the host's persistence callback can take its own
// locks without deadlocking the agent loop. Tolerates a nil hook so
// non-persisting callers (tests, RPC mode) don't have to set it.
func (a *Agent) fireMessageAppended(m provider.Message) {
	a.mu.Lock()
	cb := a.OnMessageAppended
	a.mu.Unlock()
	if cb != nil {
		cb(m)
	}
}

// Prompt sends a user message and runs the agent loop until the model
// stops or an error occurs. Events are delivered via sink in order.
// sink must not block the caller for long; buffer as needed.
func (a *Agent) Prompt(ctx context.Context, text string, images []provider.ImageBlock, sink func(AgentEvent)) error {
	return a.PromptWithMeta(ctx, text, images, nil, sink)
}

// PromptWithMeta preserves host-owned display and attachment metadata alongside
// the provider content. Providers only serialize their supported wire fields.
func (a *Agent) PromptWithMeta(ctx context.Context, text string, images []provider.ImageBlock, meta map[string]string, sink func(AgentEvent)) error {
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	content := []provider.Content{}
	if text != "" {
		content = append(content, provider.TextBlock{Text: text})
	}
	for _, img := range images {
		content = append(content, img)
	}
	user := provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now(), Meta: meta}
	a.stampTurn(&user)

	a.mu.Lock()
	a.messages = append(a.messages, user)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(user)
	sink(EvUserMessage{Message: user})

	return a.runLoop(ctx, sink)
}

// Continue runs the agent loop against the existing transcript. Used
// after appending tool results manually or to retry.
func (a *Agent) Continue(ctx context.Context, sink func(AgentEvent)) error {
	if sink == nil {
		sink = func(AgentEvent) {}
	}
	sink = a.wrapSink(sink)
	if a.PersistentTurns {
		var assistant provider.Message
		turnCompleted := false
		for _, msg := range a.History() {
			if msg.TurnIndex != a.TurnIndex {
				continue
			}
			switch msg.Role {
			case provider.RoleAssistant:
				assistant = msg
				turnCompleted = msg.Meta["turn_completed"] == "true"
			case provider.RoleUser:
				turnCompleted = false
			case provider.RoleTool:
				if successfulCompletion(a.completionNames(), assistant, msg) {
					sink(EvDone{})
					return nil
				}
				turnCompleted = false
			}
		}
		if turnCompleted {
			sink(EvDone{})
			return nil
		}
	}
	return a.runLoop(ctx, sink)
}

// wrapSink composes the per-call sink with a.OnEvent (if set) so the
// extension manager (or any other observer) sees every AgentEvent
// without having to thread itself through every Prompt callsite.
func (a *Agent) wrapSink(sink func(AgentEvent)) func(AgentEvent) {
	if a.OnEvent == nil {
		return sink
	}
	obs := a.OnEvent
	return func(ev AgentEvent) {
		obs(ev)
		sink(ev)
	}
}

func (a *Agent) runLoop(ctx context.Context, sink func(AgentEvent)) error {
	// Unbounded by design: a turn runs until the model stops asking
	// for more work or the context is cancelled. Provider errors
	// retry forever on the backoff schedule — only AI conclusion or
	// user cancel (context cancellation) ends a turn.
	nudges := 0
	checkpointNotices := 0
	completionNudges := 0
	stopLengthNudges := 0
	turnThinkingStopLengths := 0
	stopLengthToolRecoveries := 0
	stopLengthCompacted := false
	nextStepOv := stepOverrides{}
	consecutiveAllErrors := 0
	singleReadSteps := 0
	batchReminderSent := false
	cumThinking := time.Duration(0)
	cumThinkWindow := a.cumulativeThinkingThreshold()
	nextCumThinkAt := cumThinkWindow
	evidenceTracker := &evidenceVelocityTracker{}
	completedInTurn := false
	lastBatchHadMessageUser := false
	preparationAttempt := 0
	lastCheckpointAt := a.now()
	stepsSinceCheckpoint := 0
	discardedSinceNudge := 0
	// Every turn restarts the checkpoint gate clean: voluntary checkpoints open
	// after voluntaryCheckpointMinSteps work steps, a notice arms credit, and a
	// second unanswered notice escalates to hold.
	a.resetCheckpointGate()
	for step := 1; ; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Preparation is cached across steps and user messages. Only an
		// explicit prompt/model/session change invokes BeforeStart again.
		if err := a.prepareStart(ctx); err != nil {
			// Configuration may be repaired while the same task is waiting.
			// A failed request does not impersonate an explicit Stop.
			if a.PersistentTurns && ctx.Err() == nil {
				delay := a.retryDelay(preparationAttempt)
				preparationAttempt++
				sink(EvRetry{Attempt: preparationAttempt, Delay: delay, Err: err})
				if err := sleepRetry(ctx, delay); err != nil {
					return err
				}
				continue
			}
			sink(EvDone{})
			return err
		}
		// Dehydrate older screenshots beyond MaxWireImages BEFORE autoCompact
		// evaluates ContextTokens so a burst of 6–10 screenshot reads reclaims
		// older raw-image tokens first instead of triggering premature compaction
		// with un-evicted raw images.
		a.prepareWireImagesWithProgress(ctx, func(string) {
			if sink != nil {
				sink(EvToolProgress{Text: ""})
			}
		})
		if err := ctx.Err(); err != nil {
			return err
		}
		// Cold-cache opportunistic ViewLatch flush: when the prompt cache is
		// already cold (> 5m since LastRequestAt), advance ViewLatch and commit
		// pending Stage-1 superseded reads with a 4 KiB threshold before
		// AutoCompact measures context tokens.
		a.MaybeFlushColdCacheViewLatch()
		// Stage-1 model-free pruning & dedup (cache-aware): batch-commits
		// superseded read rewrites ONLY once recoverable bytes cross 64 KiB.
		a.MaybeCommitStage1Dedup(false)
		// Proactive in-run compaction, evaluated before EVERY model
		// response — including mid-run, right after tool results.
		// Evaluated inside the loop instead of
		// only at turn boundaries. The hook owns the window policy;
		// core provides MaybeAutoCompact as the trigger.
		a.mu.Lock()
		autoCompact := a.AutoCompact
		a.mu.Unlock()
		if autoCompact != nil {
			if err := autoCompact(ctx, sink); err != nil {
				// Keep the task recoverable while compaction retries.
				if a.PersistentTurns && ctx.Err() == nil {
					delay := a.retryDelay(preparationAttempt)
					preparationAttempt++
					sink(EvRetry{Attempt: preparationAttempt, Delay: delay, Err: err})
					if err := sleepRetry(ctx, delay); err != nil {
						return err
					}
					continue
				}
				sink(EvDone{})
				return err
			}
		}

		preparationAttempt = 0
		sink(EvTurnStart{Step: step})
		if a.BeforeTurn != nil {
			if allowed, reason := a.BeforeTurn(step); !allowed {
				if reason == "" {
					reason = "turn blocked by extension guard"
				}
				sink(EvTurnEnd{Stop: provider.StopError, Err: fmt.Errorf("%s", reason)})
				sink(EvDone{})
				return nil
			}
		}

		var (
			stop                 provider.StopReason
			assistantMsg         provider.Message
			discardedChars       int
			thinkingTime         time.Duration
			paraphraseWarned     bool
			err                  error
			overflowPasses       int
			visionShedPasses     int
			opaque400ShedPasses  int
			thinkingHandoffCount int
			lastHandoffNotes     string
		)
		stepOv := nextStepOv
		nextStepOv = stepOverrides{}
		thinkingHandoffCount = stepOv.handoffAttempt
		a.mu.Lock()
		talkPostLintOK := a.TalkMode && !stepOv.forceReasoning && lastToolPassedWidgetLint(a.messages)
		a.mu.Unlock()
		if talkPostLintOK {
			stepOv = stepOverrides{
				forceReasoning:    true,
				reasoningValue:    "",
				ephemeralReminder: buildPostWidgetLintReplyReminder(),
			}
		}
		for attempt := 0; ; attempt++ {
			stop, assistantMsg, discardedChars, thinkingTime, paraphraseWarned, err = a.oneTurnStep(ctx, step, stepOv, sink)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				err = ctx.Err()
				stop = provider.StopAborted
				break
			}
			var thErr *thinkingHandoffError
			if errors.As(err, &thErr) {
				if thinkingHandoffCount < maxThinkingHandoffsPerStep {
					thinkingHandoffCount++
					notesBudget := maxThinkingHandoffNotesChars
					rawNotes := thErr.Reasoning
					if thinkingHandoffCount >= maxThinkingHandoffsPerStep {
						notesBudget = maxThinkingHandoffFinalNotesChars
						if lastHandoffNotes != "" && strings.TrimSpace(rawNotes) != "" {
							rawNotes = lastHandoffNotes + "\n---\n" + strings.TrimSpace(rawNotes)
						} else if strings.TrimSpace(rawNotes) == "" {
							rawNotes = lastHandoffNotes
						}
					}
					notes := compactThinkingNotes(rawNotes, notesBudget)
					lastHandoffNotes = notes
					a.mu.Lock()
					talkMode := a.TalkMode
					completionTool := a.CompletionTool
					justLintedOK := talkMode && lastToolPassedWidgetLint(a.messages)
					a.mu.Unlock()
					stepOv = stepOverrides{
						forceReasoning:    true,
						reasoningValue:    "",
						handoffAttempt:    thinkingHandoffCount,
						ephemeralReminder: buildThinkingHandoffReminder(notes, talkMode, completionTool, justLintedOK, thinkingHandoffCount),
					}
					progressText := "Turning plan into output…"
					if thinkingHandoffCount >= maxThinkingHandoffsPerStep {
						progressText = "Forcing final output…"
					}
					sink(EvToolProgress{Text: progressText})
					sink(EvRetry{Attempt: attempt + 1, Delay: 0, Err: thErr})
					continue
				}
				err = fmt.Errorf("%w (streamed %d reasoning chars over %s)", ErrThinkingHandoffExhausted, len(thErr.Reasoning), thErr.Elapsed.Round(time.Second))
				stop = provider.StopError
				break
			}
			pulseProgress := func(string) {
				if sink != nil {
					sink(EvToolProgress{Text: ""})
				}
			}
			// Reactive multimodal & payload-cliff shedding (up to 3 passes per step).
			if visionShedPasses < 3 {
				if vErr := ClassifyVisionOrPayloadError(err); vErr != nil {
					currentLive := a.liveWireImageCount()
					switch vErr.Kind {
					case KindVisionUnsupported:
						if currentLive > 0 {
							zero := 0
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, &zero, 0, true, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Model does not support inline images — summarizing images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					case KindImageCountCap:
						if currentLive > 0 {
							capVal := currentLive / 2
							if vErr.HasMax {
								capVal = vErr.MaxAllowed
							}
							if capVal >= currentLive {
								capVal = currentLive - 1
							}
							if capVal < 0 {
								capVal = 0
							}
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, &capVal, capVal, capVal == 0, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Image limit reached — summarizing older images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					case KindImagePayloadTooLarge:
						if currentLive > 0 {
							nextKeep := currentLive / 2
							if currentLive <= 1 {
								nextKeep = 0
							}
							evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, nextKeep, nextKeep == 0, pulseProgress)
							if ctx.Err() != nil {
								err = ctx.Err()
								stop = provider.StopAborted
								break
							}
							if evicted > 0 {
								visionShedPasses++
								sink(EvToolProgress{Text: "Payload too large — summarizing older images and retrying…"})
								if !a.PersistentTurns {
									a.dropLastAssistantMessage()
								}
								continue
							}
						}
					}
					if ctx.Err() != nil {
						break
					}
				}
			}
			// Bounded reactive fallback for opaque HTTP 400 invalid_request_error
			// responses while live wire images are still in flight (e.g. an upstream
			// with an undocumented image cap or strict image validator returning a
			// generic 400 body). Sheds live wire images to visual digests without
			// permanently latching LearnedMaxImages=0 and retries at most once.
			if opaque400ShedPasses < 1 && isOpaqueBadRequestError(err) {
				if currentLive := a.liveWireImageCount(); currentLive > 0 {
					evicted, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, 0, false, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					if evicted > 0 {
						opaque400ShedPasses++
						sink(EvToolProgress{Text: "Request rejected with images attached — summarizing images and retrying…"})
						if !a.PersistentTurns {
							a.dropLastAssistantMessage()
						}
						continue
					}
				}
			}
			// Reactive recovery: if the provider rejected due to context overflow,
			// run up to 2 escalating compaction/latching passes (learning the real
			// upstream context ceiling, skipping warm-prefix re-uploads, shedding
			// wire images, latching oversized tool outputs, and rolling up FoldBlocks)
			// before terminating finitely if still overflowing.
			if IsContextOverflow(err) {
				learnedWin := a.noteOverflowCeiling(err)
				if overflowPasses < 2 {
					overflowPasses++
					sink(EvToolProgress{Text: "Context limit reached — compacting older context…"})
					keepBudget := CompactionKeepRecentTokens / 2
					if learnedWin > 0 && learnedWin/4 < keepBudget {
						keepBudget = max(2048, learnedWin/4)
					}
					imgKeep := 2
					latchBudget := keepBudget
					if overflowPasses > 1 {
						keepBudget = 512
						latchBudget = 1
						imgKeep = 0
					}
					shedCount, _ := a.shedWireImagesReactiveWithProgress(ctx, nil, imgKeep, overflowPasses > 1, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					summary, compactErr := a.CompactOverflow(ctx, keepBudget, pulseProgress)
					if ctx.Err() != nil {
						err = ctx.Err()
						stop = provider.StopAborted
						break
					}
					compacted := compactErr == nil && summary != ""
					latched := false
					if !compacted || overflowPasses > 1 {
						latched = a.latchOverflowTail(latchBudget)
					}
					rolledUp := false
					if overflowPasses > 1 {
						rolledUp = a.forceRollupActiveBlocks()
					}
					if compacted || latched || shedCount > 0 || rolledUp {
						if !a.PersistentTurns {
							a.dropLastAssistantMessage()
						}
						continue
					}
				}
				break
			}
			if ClassifyVisionOrPayloadError(err) != nil {
				break
			}
			if errors.Is(err, ErrRepetitionLoop) {
				if attempt >= maxRepetitionLoopRetries {
					err = fmt.Errorf("%w: terminated after %d retries", err, maxRepetitionLoopRetries)
					break
				}
				a.mu.Lock()
				baseReason := a.Reasoning
				a.mu.Unlock()
				nextReason := ""
				if stepOv.forceReasoning {
					if stepOv.reasoningValue != "" {
						nextReason = stepDownReasoning(stepOv.reasoningValue, 0)
					}
				} else {
					nextReason = stepDownReasoning(baseReason, attempt)
				}
				stepOv = stepOverrides{
					forceReasoning:    true,
					reasoningValue:    nextReason,
					handoffAttempt:    stepOv.handoffAttempt,
					ephemeralReminder: "<system-reminder>\nYour previous attempt entered a repetition loop and was aborted. Break out of the loop, keep reasoning brief, and immediately produce a clean non-repetitive response or tool call.\n</system-reminder>",
				}
				sink(EvToolProgress{Text: "Repetition detected — retrying response…"})
			}
			if ctx.Err() != nil || !a.canRetryError(err, attempt) {
				if qErr := ClassifyQuotaOrCapacityError(err); qErr != nil {
					err = wrapQuotaOrCapacityError(err)
				}
				break
			}
			if !a.PersistentTurns {
				a.dropLastAssistantMessage()
			}
			delay := a.retryDelay(attempt)
			sink(EvRetry{Attempt: attempt + 1, Delay: delay, Err: err})
			if sleepErr := sleepRetry(ctx, delay); sleepErr != nil {
				sink(EvTurnEnd{Stop: provider.StopError, Err: sleepErr})
				return sleepErr
			}
		}
		sink(EvTurnEnd{Stop: stop, Err: err})
		if err != nil {
			return err
		}

		longThinking := a.exceededLongThinking(thinkingTime)
		cumThinking += thinkingTime
		cumThinkingHit := false
		if cumThinkWindow > 0 && cumThinking >= nextCumThinkAt {
			cumThinkingHit = true
			for nextCumThinkAt <= cumThinking {
				nextCumThinkAt += cumThinkWindow
			}
		}
		emitStepThinkingNudges := func() {
			if longThinking {
				a.appendThinkingNudge(sink)
			} else if cumThinkingHit {
				a.appendCumulativeThinkingNudge(sink)
			}
			if paraphraseWarned {
				a.appendNudgeWithMeta(ParaphraseReasoningNudgeText, map[string]string{"thinking_nudge": "true"}, sink)
			}
		}

		// StopLength recovery:
		// 1) When truncated at max_tokens WITH ToolCallBlocks: NEVER execute
		//    truncated tool calls! Synthesize explicit error ToolResultBlocks
		//    explaining truncation and asking the model to split into smaller calls.
		// 2) When truncated at max_tokens with NO tool calls: allow 1 forced
		//    compaction attempt if near context limit + up to 2 concise continuation
		//    nudges (instead of infinite blind ContinueNudgeText loops).
		if stop == provider.StopLength && ctx.Err() == nil {
			truncatedCalls := extractClientToolCalls(assistantMsg)
			if len(truncatedCalls) > 0 {
				a.synthesizeStopLengthToolErrors(truncatedCalls, sink)
				stopLengthToolRecoveries++
				if stopLengthToolRecoveries > maxStopLengthTruncatedToolRecoveries {
					sink(EvDone{})
					return fmt.Errorf("tool call repeatedly truncated at max_tokens (%d consecutive attempts)", stopLengthToolRecoveries)
				}
				emitStepThinkingNudges()
				continue
			}
			if !stopLengthCompacted && a.isNearContextLimitForStopLength() {
				stopLengthCompacted = true
				sink(EvToolProgress{Text: "Response truncated near context limit — compacting older context…"})
				_, _ = a.CompactToTokenBudget(ctx, CompactionKeepRecentTokens/2, func(string) {
					if sink != nil {
						sink(EvToolProgress{Text: ""})
					}
				})
				if err := ctx.Err(); err != nil {
					sink(EvDone{})
					return err
				}
			}
			if discardedChars == 0 && strings.TrimSpace(extractText(assistantMsg)) == "" {
				// Thinking-only StopLength (zero visible/discarded text and zero tool calls):
				// harvest reasoning notes into an ephemeral handoff and step down/disable
				// reasoning for the retry instead of repeating the same amnesiac loop.
				turnThinkingStopLengths++
				if stopLengthNudges < maxStopLengthContinueNudges && turnThinkingStopLengths <= maxTurnThinkingStopLengths {
					stopLengthNudges++
					notesBudget := maxThinkingHandoffNotesChars
					if turnThinkingStopLengths >= maxThinkingHandoffsPerStep {
						notesBudget = maxThinkingHandoffFinalNotesChars
					}
					notes := compactThinkingNotes(extractReasoning(assistantMsg), notesBudget)
					a.mu.Lock()
					curReason := a.Reasoning
					talkMode := a.TalkMode
					completionTool := a.CompletionTool
					handoffEnabled := a.thinkingHandoffThresholdLocked() > 0
					justLintedOK := talkMode && lastToolPassedWidgetLint(a.messages)
					a.mu.Unlock()
					nextReason := stepDownReasoning(curReason, turnThinkingStopLengths-1)
					if handoffEnabled {
						nextReason = ""
					}
					nextStepOv = stepOverrides{
						forceReasoning:    true,
						reasoningValue:    nextReason,
						handoffAttempt:    min(turnThinkingStopLengths, maxThinkingHandoffsPerStep-1),
						ephemeralReminder: buildThinkingHandoffReminder(notes, talkMode, completionTool, justLintedOK, turnThinkingStopLengths),
					}
					emitStepThinkingNudges()
					a.appendNudge(thinkingStopLengthNudge(completionTool), sink)
					continue
				}
				sink(EvDone{})
				return fmt.Errorf("model exhausted max_tokens during reasoning without producing a response — try lowering reasoning effort")
			}
			if stopLengthNudges < maxStopLengthContinueNudges {
				stopLengthNudges++
				emitStepThinkingNudges()
				a.appendNudge(StopLengthContinueNudgeText, sink)
				continue
			}
			sink(EvDone{})
			return nil
		}

		if stop == provider.StopToolUse {
			// Real progress: the model asked for more work, so the
			// empty-response and StopLength nudge budgets renew from here.
			nudges = 0
			completionNudges = 0
			stopLengthNudges = 0
			stopLengthToolRecoveries = 0
			for _, c := range assistantMsg.Content {
				if tc, ok := c.(provider.ToolCallBlock); ok {
					if !a.PersistentTurns && a.isCompletionCall(tc.Name) {
						completedInTurn = true
					}
				}
			}
			// Execute client tool calls (effect-aware parallel waves), append
			// tool-results message in exact original index order, continue.
			toolMsg, _, endTurn, batchStats := a.executeToolsBatchWithStats(ctx, assistantMsg, consecutiveAllErrors, sink)
			if !a.PersistentTurns && len(toolMsg.Content) > 0 {
				a.appendToolMessage(toolMsg)
			}
			// Note: the provider image mirror (openai/openai-codex) is
			// derived per-turn inside BuildContext now — it is request-only
			// and never appended to the transcript.
			// If context was cancelled during tool execution, bail out.
			if err := ctx.Err(); err != nil {
				sink(EvDone{})
				return err
			}
			if batchStats.clientCalls > 0 {
				if batchStats.allErrors {
					consecutiveAllErrors++
				} else {
					consecutiveAllErrors = 0
				}
			}
			if endTurn {
				if a.OnNaturalStop != nil && ctx.Err() == nil {
					if nudge, done := a.OnNaturalStop(ctx, assistantMsg); !done && strings.TrimSpace(nudge) != "" {
						emitStepThinkingNudges()
						a.appendNudge(nudge, sink)
						continue
					}
				}
				sink(EvDone{})
				return nil
			}
			if a.PersistentTurns && successfulCompletion(a.completionNames(), assistantMsg, toolMsg) {
				sink(EvDone{})
				return nil
			}
			if consecutiveAllErrors >= consecutiveToolErrorStopAt {
				sink(EvDone{})
				return fmt.Errorf("%w (%d consecutive all-error tool steps)", ErrConsecutiveToolErrors, consecutiveAllErrors)
			}
			emitStepThinkingNudges()
			if evidenceTracker.observeBatch(batchStats.observations) {
				a.appendNudge(EvidenceStagnationNudgeText, sink)
			}
			if batchStats.clientCalls == 1 && isSingleStepBatchableTool(batchStats.singleToolName) {
				singleReadSteps++
			} else if batchStats.clientCalls > 0 {
				singleReadSteps = 0
			}
			if singleReadSteps >= singleReadBatchReminderThreshold && !batchReminderSent {
				batchReminderSent = true
				a.appendNudge(BatchingReminderText, sink)
			}
			discardedSinceNudge += discardedChars
			if discardedSinceNudge >= discardedTextNudgeThreshold {
				discardedSinceNudge = 0
				a.appendNudge(DiscardedTextNudge, sink)
			}

			hadCheckpoint := false
			hadMessageUser := false
			hadNonCheckpointWork := false
			a.mu.Lock()
			regSnap := a.Tools
			a.mu.Unlock()
			for _, content := range toolMsg.Content {
				if res, ok := content.(provider.ToolResultBlock); ok {
					isCheckpointRes := false
					for _, c := range assistantMsg.Content {
						if tc, ok := c.(provider.ToolCallBlock); ok && tc.ID == res.CallID {
							cleanName, _ := stripToolNameJunk(tc.Name, regSnap)
							canonName := CanonicalToolName(cleanName)
							if canonName == checkpointToolName {
								isCheckpointRes = true
								if !res.IsError {
									hadCheckpoint = true
								}
							} else if canonName == messageUserToolName && !res.IsError {
								hadMessageUser = true
							}
							break
						}
					}
					if !isCheckpointRes {
						hadNonCheckpointWork = true
					}
				}
			}
			lastBatchHadMessageUser = hadMessageUser
			if hadNonCheckpointWork {
				stepsSinceCheckpoint++
				a.noteCheckpointWorkStep()
			}
			if hadCheckpoint {
				stepsSinceCheckpoint = 0
				lastCheckpointAt = a.now()
				a.clearCheckpointGate()
			} else if hadMessageUser && !a.checkpointHoldActive() {
				stepsSinceCheckpoint = 0
				lastCheckpointAt = a.now()
			}

			hasCheckpoint := a.hasCheckpointTool()
			a.mu.Lock()
			cpExtra := a.CheckpointNudgeExtra
			a.mu.Unlock()
			if hasCheckpoint && ((a.now().Sub(lastCheckpointAt) >= 60*time.Second && stepsSinceCheckpoint >= 6) || stepsSinceCheckpoint >= 12) {
				stepsSinceCheckpoint = 0
				lastCheckpointAt = a.now()
				checkpointNotices++
				a.appendNudge(checkpointNoticeText(a.grantCheckpointUse(), checkpointNotices, cpExtra), sink)
			}

			continue
		}

		// Terminal stop (end, error, aborted).
		if ctx.Err() != nil || stop == provider.StopAborted {
			sink(EvDone{})
			if a.PersistentTurns {
				return ctx.Err()
			}
			return nil
		}

		hasText := discardedChars > 0 || strings.TrimSpace(extractText(assistantMsg)) != ""

		// An empty terminal response — no tool calls and no visible text after trim,
		// typically a thinking-only early stop — does NOT end the turn:
		// append a hidden user nudge and ask the model again, so the
		// turn only completes on real output. Capped per turn; cancelled
		// and aborted turns still end immediately.
		// Exception: when CompletionTool is empty (e.g. a subagent) and the
		// immediately preceding tool batch delivered a message_user reply, an
		// empty terminal stop is a clean finish rather than an accidental drop.
		answeredViaMessageTool := a.CompletionTool == "" && lastBatchHadMessageUser
		if !hasText && !completedInTurn && !answeredViaMessageTool && nudges < maxContinueNudges {
			nudges++
			emitStepThinkingNudges()
			a.mu.Lock()
			isTalk := a.TalkMode
			a.mu.Unlock()
			if isTalk {
				a.appendNudge(TalkContinueNudgeText, sink)
			} else {
				a.appendNudge(ContinueNudgeText, sink)
			}
			continue
		}

		// Discarded speech is not an empty response: ask for the active mode's
		// completion tool, without retaining the speech to make that decision.
		if hasText && !completedInTurn && completionNudges < maxCompletionNudges {
			// One turn-ending tool in every mode: the nudge names it
			// directly instead of switching on a mode-specific name.
			completionNudgeText := ""
			if a.CompletionTool != "" {
				completionNudgeText = CompletionNudgeText(a.CompletionTool)
			}

			if completionNudgeText != "" {
				completionNudges++
				discardedSinceNudge = 0
				emitStepThinkingNudges()
				a.appendNudge(completionNudgeText, sink)
				continue
			}
		}

		if a.OnNaturalStop != nil && ctx.Err() == nil {
			if nudge, done := a.OnNaturalStop(ctx, assistantMsg); !done && strings.TrimSpace(nudge) != "" {
				emitStepThinkingNudges()
				a.appendNudge(nudge, sink)
				continue
			}
			// Stop hook allowed termination: now mark the final assistant row completed.
			if a.PersistentTurns && a.CompletionTool == "" && strings.TrimSpace(extractText(assistantMsg)) != "" {
				a.mu.Lock()
				for i := len(a.messages) - 1; i >= 0; i-- {
					if a.messages[i].Role == provider.RoleAssistant && a.messages[i].TurnIndex == a.TurnIndex {
						meta := map[string]string{}
						for k, v := range a.messages[i].Meta {
							meta[k] = v
						}
						meta["turn_completed"] = "true"
						a.messages[i].Meta = meta
						break
					}
				}
				a.mu.Unlock()
			}
		}

		sink(EvDone{})
		return nil
	}
}

func (a *Agent) appendNudge(text string, sink func(AgentEvent)) {
	a.appendNudgeWithMeta(text, nil, sink)
}

func (a *Agent) appendNudgeWithMeta(text string, meta map[string]string, sink func(AgentEvent)) {
	nudge := provider.Message{
		Role:    provider.RoleUser,
		Content: []provider.Content{provider.TextBlock{Text: text}},
		Time:    time.Now(),
		Meta:    meta,
	}
	a.stampTurn(&nudge)
	a.mu.Lock()
	a.messages = append(a.messages, nudge)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(nudge)
	if sink != nil {
		sink(EvUserMessage{Message: nudge})
	}
}

func (a *Agent) appendThinkingNudge(sink func(AgentEvent)) {
	// Do NOT set MetaHidden here: filterHidden drops MetaHidden messages from
	// BuildContext() before provider requests. The <system-reminder>...</system-reminder>
	// wrapper keeps the nudge hidden from the chat UI via isSyntheticNudge while
	// remaining transcript-real so the provider receives it.
	a.appendNudgeWithMeta(LongThinkingNudgeText, map[string]string{"thinking_nudge": "true"}, sink)
}

func (a *Agent) appendCumulativeThinkingNudge(sink func(AgentEvent)) {
	a.appendNudgeWithMeta(CumulativeThinkingNudgeText, map[string]string{"thinking_nudge": "true"}, sink)
}

// longThinkingThreshold returns the active per-step thinking threshold.
// Zero selects DefaultLongThinkingNudgeAfter; negative disables the nudge.
func (a *Agent) longThinkingThreshold() time.Duration {
	a.mu.Lock()
	d := a.LongThinkingNudgeAfter
	a.mu.Unlock()
	if d == 0 {
		return DefaultLongThinkingNudgeAfter
	}
	return d
}

// cumulativeThinkingThreshold returns the active per-turn cumulative thinking
// window. Zero selects DefaultCumulativeThinkingNudgeAfter; negative disables.
func (a *Agent) cumulativeThinkingThreshold() time.Duration {
	a.mu.Lock()
	d := a.CumulativeThinkingNudgeAfter
	a.mu.Unlock()
	if d == 0 {
		return DefaultCumulativeThinkingNudgeAfter
	}
	return d
}

func (a *Agent) exceededLongThinking(thinkingTime time.Duration) bool {
	threshold := a.longThinkingThreshold()
	return threshold > 0 && thinkingTime >= threshold
}

func (a *Agent) effectiveRequestSessionIDLocked() string {
	if ck := strings.TrimSpace(a.CacheKey); ck != "" {
		return ck
	}
	return a.SessionID
}

const maxRepetitionLoopRetries = 3

// canRetryError reports whether a failed model call is worth another
// attempt. Transient provider errors (rate limits, 5xx, network) retry on the
// backoff schedule; ErrRepetitionLoop retries up to maxRepetitionLoopRetries
// times with backoff before failing cleanly; client rejections (400/auth) and
// context cancellation stop immediately.
func (a *Agent) canRetryError(err error, attempt int) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrThinkingHandoffExhausted) {
		return false
	}
	var thErr *thinkingHandoffError
	if errors.As(err, &thErr) {
		return false
	}
	if errors.Is(err, ErrRepetitionLoop) {
		return attempt < maxRepetitionLoopRetries
	}
	// Non-retryable upstream rejections: retrying forever burns quota and
	// hangs the turn until the user notices. This includes bad-request
	// errors (400 invalid_request_error — e.g. a model rejecting tools +
	// reasoning, bad params) and auth errors. Rate limits (429) and 5xx
	// still retry forever (transient by nature).
	if !isRetryableUpstream(err) {
		return false
	}
	if a.MaxRateLimitRetries > 0 {
		if qErr := ClassifyQuotaOrCapacityError(err); qErr != nil && attempt >= a.MaxRateLimitRetries {
			return false
		}
	}
	// The caller checks the TURN context before retrying. An individual
	// request deadline/cancellation is not an explicit stop of that turn.
	if a.PersistentTurns {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

// defaultRetrySchedule is the backoff between upstream attempts: 1s x3,
// 5s x2, 10s x2, 30s x2, 1m x2, 5m x2, 10m x2, 30m x2, then hourly
// forever. Attempts never stop on error — only success or context
// cancellation (user stop / shutdown) ends the turn.
var defaultRetrySchedule = []time.Duration{
	time.Second, time.Second, time.Second,
	5 * time.Second, 5 * time.Second,
	10 * time.Second, 10 * time.Second,
	30 * time.Second, 30 * time.Second,
	time.Minute, time.Minute,
	5 * time.Minute, 5 * time.Minute,
	10 * time.Minute, 10 * time.Minute,
	30 * time.Minute, 30 * time.Minute,
}

const retryScheduleSteady = time.Hour

func (a *Agent) retryDelay(attempt int) time.Duration {
	if sched := a.RetrySchedule; len(sched) > 0 {
		if attempt < len(sched) {
			return sched[attempt]
		}
		return sched[len(sched)-1]
	}
	if attempt < len(defaultRetrySchedule) {
		return defaultRetrySchedule[attempt]
	}
	return retryScheduleSteady
}

func sleepRetry(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Agent) dropLastAssistantMessage() {
	a.CancelSpeculativeFold()
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := len(a.messages); n > 0 && a.messages[n-1].Role == provider.RoleAssistant {
		globalDropped := a.baseMsgIdx + n - 1
		a.messages = a.messages[:n-1]
		ShiftCompactionOnDrop(a.compactionState, globalDropped)
		a.rev++
	}
}

// BuildContext derives the request context for the next model call
// from the live transcript without mutating it.
//
// Pipeline: snapshot + projection (FoldBlocks + monotonic ViewLatch) ->
// filterHidden -> repairToolUseResultPairs -> provider image mirror.
//
// Steps after the snapshot are request-only: mirrors never persist
// and never feed back into a.messages. Callers hold no lock; the
// snapshot is taken under mu and every step after that works on the
// copy.
func (a *Agent) BuildContext() []provider.Message {
	a.mu.Lock()
	msgs := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	clientName := ""
	if a.Client != nil {
		clientName = a.Client.Name()
	}
	a.mu.Unlock()

	return a.buildContextFromLocked(msgs, clientName)
}

// buildContextFromLocked runs the derivation pipeline over an
// already-snapshotted transcript. Both BuildContext (unlocked) and
// BuildContextLocked share it so the pipeline exists in one place.
// Sliding PruneOldToolResults is intentionally NOT run here: monotonic
// ViewLatch inside projectMessages keeps middle bytes 100% cache-stable.
func (a *Agent) buildContextFromLocked(msgs []provider.Message, clientName string) []provider.Message {
	msgs = filterHidden(msgs)
	msgs = repairToolUseResultPairs(msgs)
	msgs = stripOrphanedToolResults(msgs)
	if mirror := mirrorImagesForProvider(clientName, msgs); mirror != nil {
		msgs = append(msgs, *mirror)
	}
	return msgs
}

// noteOverflowCeiling records the real upstream context ceiling learned from a
// context-overflow error so proactive auto-compaction on subsequent steps clamps
// to the concrete target's limit even when a gateway alias advertises more.
func (a *Agent) noteOverflowCeiling(err error) int {
	limit := ParseUpstreamContextLimit(err)
	if limit <= 0 {
		system, tools, msgs := a.ContextSnapshot()
		if used := provider.ContextTokens(system, tools, msgs); used >= 4096 {
			limit = max(4096, used*85/100)
		}
	}
	if limit <= 0 {
		return 0
	}
	a.mu.Lock()
	state := a.compactionStateLocked()
	if state == nil {
		state = &CompactionState{}
	}
	changed := false
	if state.LearnedContextModel != a.Model || state.LearnedContextWindow <= 0 || limit < state.LearnedContextWindow {
		state.LearnedContextWindow = limit
		state.LearnedContextModel = a.Model
		changed = true
	}
	eff := state.LearnedContextWindow
	var onState func(*CompactionState)
	if changed {
		if a.contextWindow <= 0 || eff < a.contextWindow {
			a.contextWindow = eff
		}
		a.setCompactionStateLocked(state)
		a.rev++
		onState = a.OnCompactionState
	}
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	return eff
}

// forceRollupActiveBlocks consolidates multiple active FoldBlocks into one
// compact mechanical Tier-2 FoldBlock during deep overflow recovery (pass >= 3).
func (a *Agent) forceRollupActiveBlocks() bool {
	a.mu.Lock()
	state := a.compactionStateLocked()
	if state == nil {
		a.mu.Unlock()
		return false
	}
	active := state.ActiveBlocks()
	if len(active) < 2 {
		a.mu.Unlock()
		return false
	}
	var (
		readFiles      []string
		modFiles       []string
		fileSpans      []string
		activatedTools []string
		failedCmds     []FailedCommandSummary
		sourceIDs      []string
		rawToksSum     int
	)
	for _, b := range active {
		readFiles = MergeFileOps(readFiles, b.ReadFiles)
		modFiles = MergeFileOps(modFiles, b.ModifiedFiles)
		fileSpans = MergeFileOps(fileSpans, b.FileSpans)
		activatedTools = MergeFileOps(activatedTools, b.ActivatedTools)
		failedCmds = unionFailedCommands(failedCmds, b.FailedCommands)
		sourceIDs = append(sourceIDs, b.ID)
		rawToksSum += b.RawTokens
	}
	summary := mechanicalTier2Summary(active)
	t2ID := state.allocBlockID()
	t2 := FoldBlock{
		ID:             t2ID,
		Tier:           2,
		StartIdx:       active[0].StartIdx,
		EndIdx:         active[len(active)-1].EndIdx,
		Topic:          deriveTier2Topic(active, summary),
		Summary:        summary,
		ReadFiles:      readFiles,
		ModifiedFiles:  modFiles,
		FileSpans:      fileSpans,
		ActivatedTools: activatedTools,
		FailedCommands: failedCmds,
		SourceBlockIDs: sourceIDs,
		RawTokens:      rawToksSum,
		CreatedAt:      time.Now().UnixMilli(),
	}
	t2.BlockTokens = estimateFoldBlockTokens(t2)
	retireSet := map[string]bool{}
	for _, id := range sourceIDs {
		retireSet[id] = true
	}
	for i := range state.Blocks {
		if retireSet[state.Blocks[i].ID] && state.Blocks[i].RetiredByBlockID == "" {
			state.Blocks[i].RetiredByBlockID = t2ID
		}
	}
	state.Blocks = append(state.Blocks, t2)
	state.Count++
	state.SyncMirrors()
	a.setCompactionStateLocked(state)
	a.notePrefixShiftLocked()
	a.rev++
	onState := a.OnCompactionState
	onReadLedgerReset := a.OnReadLedgerReset
	onPostCompaction := a.OnPostCompactionReminder
	compactionRev := state.Count
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	if onReadLedgerReset != nil {
		onReadLedgerReset()
	}
	if onPostCompaction != nil {
		if reminder := strings.TrimSpace(onPostCompaction(compactionRev)); reminder != "" {
			a.appendNudgeWithMeta(reminder, map[string]string{"goal_delivery": "compaction_reanchor"}, nil)
		}
	}
	return true
}

// latchOverflowTail advances CompactionState.PrunedBefore as a last-resort
// overflow recovery step when no further raw messages can be folded away.
func (a *Agent) latchOverflowTail(protectTokens int) bool {
	a.mu.Lock()
	history := append([]provider.Message(nil), a.messages...)
	baseMsgIdx := a.baseMsgIdx
	state := a.compactionStateLocked()
	if state == nil {
		state = &CompactionState{}
	}
	wm := ComputeLatchWatermarkAt(history, baseMsgIdx, state.KeepFrom, protectTokens)
	if wm <= state.PrunedBefore {
		a.mu.Unlock()
		return false
	}
	state.PrunedBefore = wm
	a.setCompactionStateLocked(state)
	a.notePrefixShiftLocked()
	a.rev++
	onState := a.OnCompactionState
	onReadLedgerReset := a.OnReadLedgerReset
	onPostCompaction := a.OnPostCompactionReminder
	compactionRev := state.Count
	a.mu.Unlock()
	if onState != nil {
		onState(a.CompactionChain())
	}
	if onReadLedgerReset != nil {
		onReadLedgerReset()
	}
	if onPostCompaction != nil {
		if reminder := strings.TrimSpace(onPostCompaction(compactionRev)); reminder != "" {
			a.appendNudgeWithMeta(reminder, map[string]string{"goal_delivery": "compaction_reanchor"}, nil)
		}
	}
	return true
}

// BuildContextLocked is BuildContext for callers already holding mu.
// oneTurn uses it so the start-generation check and the transcript
// snapshot stay under the same lock; external callers use
// BuildContext.
func (a *Agent) BuildContextLocked() []provider.Message {
	msgs := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	clientName := ""
	if a.Client != nil {
		clientName = a.Client.Name()
	}
	return a.buildContextFromLocked(msgs, clientName)
}

func (a *Agent) thinkingHandoffThresholdLocked() time.Duration {
	if a.ThinkingHandoffAfter < 0 {
		return 0
	}
	if a.ThinkingHandoffAfter > 0 {
		return a.ThinkingHandoffAfter
	}
	if a.TalkMode {
		if lastToolIsWidgetRepairStep(a.messages) {
			return DefaultTalkRepairThinkingHandoffAfter
		}
		if lastToolIsWidgetWorkStep(a.messages) {
			return DefaultTalkWidgetThinkingHandoffAfter
		}
		return DefaultTalkThinkingHandoffAfter
	}
	return 0
}

func (a *Agent) thinkingHandoffMinCharsLocked() int {
	if a.ThinkingHandoffMinChars > 0 {
		return a.ThinkingHandoffMinChars
	}
	if a.TalkMode {
		if lastToolIsWidgetRepairStep(a.messages) {
			return DefaultTalkRepairThinkingHandoffMinChars
		}
		if lastToolIsWidgetWorkStep(a.messages) {
			return DefaultTalkWidgetThinkingHandoffMinChars
		}
	}
	return DefaultTalkThinkingHandoffMinChars
}

// oneTurn calls the LLM once, forwards events, returns the stop reason
// and the assembled assistant message (already appended to the transcript).
func (a *Agent) oneTurn(ctx context.Context, sink func(AgentEvent)) (provider.StopReason, provider.Message, int, error) {
	stop, msg, discarded, _, _, err := a.oneTurnStep(ctx, 1, stepOverrides{}, sink)
	return stop, msg, discarded, err
}

// oneTurnStep executes a single provider request and also returns the measured
// thinking duration and whether a moderate paraphrase reasoning warning fired.
func (a *Agent) oneTurnStep(ctx context.Context, step int, ov stepOverrides, sink func(AgentEvent)) (provider.StopReason, provider.Message, int, time.Duration, bool, error) {
	if a.BeforeRequest != nil {
		if err := a.BeforeRequest(ctx); err != nil {
			return provider.StopError, provider.Message{}, 0, 0, false, err
		}
	}
	a.prepareWireImagesWithProgress(ctx, func(string) {
		if sink != nil {
			sink(EvToolProgress{Text: ""})
		}
	})
	if err := ctx.Err(); err != nil {
		return provider.StopAborted, provider.Message{}, 0, 0, false, err
	}
	// Cold-cache opportunistic ViewLatch flush (covers direct oneTurn callers
	// and >5m retry backoffs before stamping LastRequestAt below).
	a.MaybeFlushColdCacheViewLatch()
	var (
		req                   provider.Request
		reqCompactCount       int
		prevCacheReqAt        time.Time
		prevCachePromptTokens int
		prevCacheModel        string
		reqPrefixEpoch        uint64
		handoffAfter          time.Duration
		handoffMinChars       int
	)
	for {
		if err := a.prepareStart(ctx); err != nil {
			return provider.StopError, provider.Message{}, 0, 0, false, err
		}
		a.maybeInjectModelSwitchHandoff(sink)
		a.mu.Lock()
		// A reset can also arrive after runLoop's preparation, for example
		// while BeforeTurn waits. Validate and snapshot under the same lock
		// so this request never receives an unprepared replacement prompt.
		if a.BeforeStart != nil && !a.startCurrentLocked() {
			a.mu.Unlock()
			continue
		}
		if a.compactionState != nil {
			reqCompactCount = a.compactionState.Count
		}
		reqStart := a.nowLocked()
		prevCacheReqAt = a.lastCacheReqAt
		prevCachePromptTokens = a.lastCachePromptTokens
		prevCacheModel = a.lastCacheModel
		reqPrefixEpoch = a.cachePrefixEpoch
		handoffAfter = a.thinkingHandoffThresholdLocked()
		handoffMinChars = a.thinkingHandoffMinCharsLocked()
		a.LastRequestAt = reqStart
		req = provider.Request{
			Model:         a.Model,
			System:        a.System,
			SystemDynamic: a.SystemDynamic,
			// Derived request context: BuildContext snapshots the live
			// transcript and runs the context pipeline (hidden
			// filter -> prune -> repair -> provider mirror).
			// Request-only output never feeds back into a.messages.
			Messages:     a.BuildContextLocked(),
			Tools:        a.Tools.Specs(),
			Reasoning:    a.Reasoning,
			MaxTokens:    a.MaxTokens,
			SessionID:    a.effectiveRequestSessionIDLocked(),
			CacheKey:     a.CacheKey,
			MaxToolCalls: a.MaxToolCalls,
		}
		if a.RequestMessages != nil {
			req.Messages = a.RequestMessages(req.Messages)
		}
		if ov.forceReasoning {
			req.Reasoning = ov.reasoningValue
		}
		if ov.ephemeralReminder != "" {
			msgs := make([]provider.Message, len(req.Messages)+1)
			copy(msgs, req.Messages)
			msgs[len(req.Messages)] = provider.Message{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: ov.ephemeralReminder}},
				Time:    reqStart,
			}
			req.Messages = msgs
		}
		a.mu.Unlock()
		break
	}
	// BeforeRequest selected the mode for this response. Keep it fixed while streaming.
	discardText := a.CompletionTool != ""
	discardedChars := 0
	guard := NewLoopGuard()
	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()

	stream, err := a.Client.Stream(reqCtx, req)
	if err != nil {
		return provider.StopError, provider.Message{}, 0, 0, false, err
	}

	messageID := provider.NewMessageID()
	sink(EvAssistantStart{ID: messageID})

	var (
		stop             provider.StopReason
		finalErr         error
		finalMsg         provider.Message
		loopErr          error
		handoffErr       *thinkingHandoffError
		exhaustedErr     error
		stepMaxInput     int
		stepBestUsage    provider.Usage
		reqEstTokens     int
		reqEstValid      bool
		sawVisibleOrTool bool
		reasoningBuf     strings.Builder
	)
	gotDone := false
	var thinkingStart time.Time
	var thinkingTime time.Duration
	var hadThinking bool
	finishThinking := func() {
		if !thinkingStart.IsZero() {
			thinkingTime += time.Since(thinkingStart)
			thinkingStart = time.Time{}
		}
	}

streamLoop:
	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventStart:
			// nothing
		case provider.EventTextDelta:
			sawVisibleOrTool = true
			finishThinking()
			if hit, detail := guard.FeedText(e.Delta); hit {
				loopErr = fmt.Errorf("%w: %s", ErrRepetitionLoop, detail)
				cancelReq()
				break
			}
			if discardText {
				chars := textCharacterCount(e.Delta)
				discardedChars += chars
				sink(EvTextDiscarded{Characters: chars})
			} else {
				sink(EvTextDelta{Delta: e.Delta})
			}
		case provider.EventReasoningDelta:
			hadThinking = true
			if thinkingStart.IsZero() {
				thinkingStart = time.Now()
			}
			if e.Delta != "" {
				reasoningBuf.WriteString(e.Delta)
			}
			if hit, detail := guard.FeedReasoning(e.Delta); hit {
				loopErr = fmt.Errorf("%w: %s", ErrRepetitionLoop, detail)
				cancelReq()
				break
			}
			sink(EvReasoningDelta{Delta: e.Delta})
			if !sawVisibleOrTool && handoffAfter > 0 && handoffErr == nil && exhaustedErr == nil && loopErr == nil {
				elapsed := thinkingTime + time.Since(thinkingStart)
				rLen := reasoningBuf.Len()
				if ov.handoffAttempt >= maxThinkingHandoffsPerStep {
					hardAfter := hardSafetyHandoffAfter(handoffAfter)
					hardMinChars := hardSafetyHandoffMinChars(handoffMinChars)
					hardCeilingChars := max(24000, min(48000, handoffMinChars*6))
					if (elapsed >= hardAfter && rLen >= hardMinChars) || rLen >= hardCeilingChars {
						exhaustedErr = fmt.Errorf("%w (streamed %d reasoning chars over %s)", ErrThinkingHandoffExhausted, rLen, elapsed.Round(time.Second))
						cancelReq()
						go func() {
							for range stream {
							}
						}()
						break streamLoop
					}
				} else if ov.forceReasoning && ov.reasoningValue == "" {
					after := forcedOffHandoffAfter(handoffAfter)
					minChars := min(DefaultTalkThinkingHandoffMinChars/2, max(1, handoffMinChars/2))
					maxForcedOffChars := max(8000, min(12000, handoffMinChars*2))
					if (elapsed >= after && rLen >= minChars) || rLen >= maxForcedOffChars {
						handoffErr = &thinkingHandoffError{
							Reasoning: reasoningBuf.String(),
							Elapsed:   elapsed,
						}
						cancelReq()
						go func() {
							for range stream {
							}
						}()
						break streamLoop
					}
				} else if elapsed >= handoffAfter && rLen >= handoffMinChars {
					handoffErr = &thinkingHandoffError{
						Reasoning: reasoningBuf.String(),
						Elapsed:   elapsed,
					}
					cancelReq()
					go func() {
						for range stream {
						}
					}()
					break streamLoop
				}
			}
		case provider.EventToolStart:
			sawVisibleOrTool = true
			finishThinking()
			sink(EvToolUseStart{ID: e.ID, Name: e.Name})
		case provider.EventToolArgs:
			sink(EvToolUseArgs{ID: e.ID, Delta: e.Delta})
		case provider.EventToolEnd:
			sink(EvToolUseEnd{ID: e.ID})
		case provider.EventUsage:
			if totalInput := e.Usage.InputTokens + e.Usage.CacheReadTokens + e.Usage.CacheWriteTokens; totalInput > stepMaxInput {
				stepMaxInput = totalInput
				stepBestUsage = e.Usage
				if !reqEstValid {
					reqEstTokens = provider.ContextTokens(combineSystemPrompt(req.System, req.SystemDynamic), req.Tools, req.Messages)
					reqEstValid = true
				}
				a.recordProviderContextCalibration(reqEstTokens, totalInput, reqCompactCount)
			}
			a.mu.Lock()
			cum := a.cost.Add(e.Usage)
			onUsage := a.OnUsage
			a.mu.Unlock()
			sink(EvUsage{Usage: e.Usage, Cumulative: cum})
			if onUsage != nil {
				onUsage(cum)
			}
		case provider.EventDone:
			finishThinking()
			gotDone = true
			stop = e.Stop
			finalErr = e.Err
			finalMsg = e.Message
			if discardText {
				content := make([]provider.Content, 0, len(finalMsg.Content))
				chars := 0
				for _, c := range finalMsg.Content {
					if text, ok := c.(provider.TextBlock); ok {
						chars += textCharacterCount(text.Text)
					} else {
						content = append(content, c)
					}
				}
				finalMsg.Content = content
				// Final-only responses still count; streamed text must not count twice.
				discardedChars = max(discardedChars, chars)
			}
		}
	}
	finalMsg.ID = messageID
	finishThinking()
	if handoffErr != nil {
		if ctx.Err() != nil {
			return provider.StopAborted, provider.Message{}, 0, thinkingTime, false, ctx.Err()
		}
		return provider.StopAborted, provider.Message{}, 0, thinkingTime, false, handoffErr
	}
	if exhaustedErr != nil {
		if ctx.Err() != nil {
			return provider.StopAborted, provider.Message{}, 0, thinkingTime, false, ctx.Err()
		}
		return provider.StopError, provider.Message{}, 0, thinkingTime, false, exhaustedErr
	}
	if loopErr != nil {
		finalErr = loopErr
		stop = provider.StopError
	} else if a.PersistentTurns && finalErr == nil && (!gotDone || stop == provider.StopError || stop == provider.StopAborted) {
		finalErr = io.ErrUnexpectedEOF
	}
	if !hadThinking {
		for _, c := range finalMsg.Content {
			if _, ok := c.(provider.ReasoningBlock); ok {
				hadThinking = true
				break
			}
		}
	}
	if hadThinking || thinkingTime > 0 {
		meta := map[string]string{}
		for k, v := range finalMsg.Meta {
			meta[k] = v
		}
		meta["thinking_ms"] = fmt.Sprintf("%d", max(1, thinkingTime.Milliseconds()))
		finalMsg.Meta = meta
	}

	// On StopLength, sanitize any truncated/invalid JSON in ToolCallBlock.Arguments
	// BEFORE appending to transcript/WAL so WAL json.Marshal never fails and
	// replay stays valid JSON (runLoop refuses to execute StopLength tool calls).
	// Also tag partial-text StopLength turns so the frontend preserves Part 1
	// across continuation reasoning/text steps.
	if stop == provider.StopLength {
		hasToolCalls := false
		for i, c := range finalMsg.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok && !tc.Server {
				hasToolCalls = true
				if len(tc.Arguments) == 0 || !json.Valid(tc.Arguments) {
					safe, _ := json.Marshal(map[string]any{
						"_truncated": true,
						"_raw_bytes": len(tc.Arguments),
					})
					tc.Arguments = safe
					finalMsg.Content[i] = tc
				}
			}
		}
		if !hasToolCalls && strings.TrimSpace(extractText(finalMsg)) != "" {
			meta := map[string]string{}
			for k, v := range finalMsg.Meta {
				meta[k] = v
			}
			meta["stop_length_continuation"] = "true"
			finalMsg.Meta = meta
		}
	}

	// Append assistant message to transcript. Aborted turns (Esc / Ctrl+C)
	// produce partial content. Preserve visible text and reasoning, removing
	// only unfinished calls so the next request has no unmatched tool_use.
	keep := len(finalMsg.Content) > 0 && loopErr == nil
	if stop == provider.StopAborted && keep {
		content := []provider.Content{}
		for _, c := range finalMsg.Content {
			if _, ok := c.(provider.ToolCallBlock); !ok {
				content = append(content, c)
			}
		}
		finalMsg.Content = content
		keep = len(content) > 0
	}
	if keep && (!a.PersistentTurns || finalErr == nil || ctx.Err() != nil) {
		// Commit text-mode completion with the response itself when no Stop hook
		// can block termination. When OnNaturalStop is configured, defer stamping
		// turn_completed until after OnNaturalStop approves stopping so a crash
		// mid-continuation never causes Continue() to exit prematurely.
		if a.PersistentTurns && finalErr == nil && ctx.Err() == nil && stop != provider.StopToolUse && stop != provider.StopLength && strings.TrimSpace(extractText(finalMsg)) != "" {
			if a.CompletionTool == "" && a.OnNaturalStop == nil {
				meta := map[string]string{}
				for key, value := range finalMsg.Meta {
					meta[key] = value
				}
				meta["turn_completed"] = "true"
				finalMsg.Meta = meta
			}
		}
		if req.Model != "" {
			meta := map[string]string{}
			for key, value := range finalMsg.Meta {
				meta[key] = value
			}
			meta["model"] = req.Model
			finalMsg.Meta = meta
		}
		a.stampTurn(&finalMsg)
		a.mu.Lock()
		a.messages = append(a.messages, finalMsg)
		if req.Model != "" && (finalErr == nil || ctx.Err() != nil) {
			a.LastModel = req.Model
		}
		a.rev++
		a.mu.Unlock()
		a.fireMessageAppended(finalMsg)
		sink(EvAssistantMessage{Message: finalMsg})
		// Now surface tool calls as EvToolCall events so UIs can render them
		// in order before the tool results arrive.
		for _, c := range finalMsg.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok {
				sink(EvToolCall{ID: tc.ID, Name: tc.Name, Args: tc.Arguments})
			}
		}
	}

	// Runtime prompt-cache miss detector: flag unexplained cache-read drops
	// inside CacheMissTTLWindow when no intentional prefix shift occurred.
	if finalErr == nil && stepMaxInput > 0 {
		finishedAt := a.now()
		var (
			anomaly   *CacheMissAnomaly
			onAnomaly func(CacheMissAnomaly)
		)
		a.mu.Lock()
		if a.cachePrefixEpoch == reqPrefixEpoch &&
			!prevCacheReqAt.IsZero() &&
			(prevCacheModel == "" || prevCacheModel == req.Model) {
			elapsed := finishedAt.Sub(prevCacheReqAt)
			if elapsed >= 0 && elapsed <= CacheMissTTLWindow &&
				prevCachePromptTokens >= CacheMissMinPromptTokens &&
				stepBestUsage.CacheReadTokens < prevCachePromptTokens/2 {
				anomaly = &CacheMissAnomaly{
					Step:            step,
					ExpectedMin:     prevCachePromptTokens / 2,
					ActualCacheRead: stepBestUsage.CacheReadTokens,
					CacheWrite:      stepBestUsage.CacheWriteTokens,
					InputTokens:     stepBestUsage.InputTokens,
					ElapsedMs:       elapsed.Milliseconds(),
				}
				onAnomaly = a.OnCacheMissAnomaly
			}
		}
		a.lastCacheReqAt = finishedAt
		a.lastCachePromptTokens = stepMaxInput
		a.lastCacheModel = req.Model
		a.mu.Unlock()
		if anomaly != nil && onAnomaly != nil {
			onAnomaly(*anomaly)
		}
	}

	paraphraseWarned, _ := guard.ParaphraseWarning()
	return stop, finalMsg, discardedChars, thinkingTime, paraphraseWarned, finalErr
}

// executeTools runs every tool call in the assistant message and returns
// a single tool-role message carrying all results.
func (a *Agent) executeTools(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool) {
	toolMsg, hadError, _ := a.executeToolsBatch(ctx, msg, sink)
	return toolMsg, hadError
}

// executeToolsBatch runs every tool call in the assistant message and returns
// a single tool-role message carrying all results, whether any call errored,
// and whether any successful call requested ending the turn cleanly after the
// batch completes.
func (a *Agent) executeToolsBatch(ctx context.Context, msg provider.Message, sink func(AgentEvent)) (provider.Message, bool, bool) {
	toolMsg, hadError, endTurn, _ := a.executeToolsBatchWithStats(ctx, msg, 0, sink)
	return toolMsg, hadError, endTurn
}

type toolObservation struct {
	name            string
	digitNormKey    string
	evidenceHash    string
	isError         bool
	isReadOrSearch  bool
}

type toolBatchStats struct {
	clientCalls    int
	allErrors      bool
	singleToolName string
	observations   []toolObservation
}

type waveItem struct {
	origIdx int
	tc      provider.ToolCallBlock
	class   string
	paths   []string
}

type preExecutedTool struct {
	resolvedName string
	res          ToolResult
}

type preparedToolCall struct {
	tc                  provider.ToolCallBlock
	tool                Tool
	args                json.RawMessage
	checkpointCall      bool
	checkpointPrevState checkpointGate
	repairNote          string
}

func extractClientToolCalls(msg provider.Message) []provider.ToolCallBlock {
	var calls []provider.ToolCallBlock
	for _, c := range msg.Content {
		if tc, ok := c.(provider.ToolCallBlock); ok && !tc.Server {
			calls = append(calls, tc)
		}
	}
	return calls
}

func (a *Agent) synthesizeStopLengthToolErrors(calls []provider.ToolCallBlock, sink func(AgentEvent)) {
	var results []provider.Content
	now := time.Now()
	for _, tc := range calls {
		res := ToolResult{
			StartedAt: now.UnixMilli(),
			Content:   []provider.Content{provider.TextBlock{Text: StopLengthTruncatedToolMsg}},
			IsError:   true,
		}
		res.Content = WrapToolResultContent(res)
		trb := provider.ToolResultBlock{
			StartedAt: res.StartedAt,
			CallID:    tc.ID,
			Content:   res.Content,
			IsError:   true,
		}
		results = append(results, trb)
		if a.PersistentTurns {
			a.appendToolMessage(provider.Message{
				Role:    provider.RoleTool,
				Content: []provider.Content{trb},
				Time:    time.Now(),
			})
		}
		if sink != nil {
			sink(EvToolResult{ID: tc.ID, Result: res})
		}
	}
	if !a.PersistentTurns && len(results) > 0 {
		a.appendToolMessage(provider.Message{
			Role:    provider.RoleTool,
			Content: results,
			Time:    time.Now(),
		})
	}
}

func (a *Agent) isNearContextLimitForStopLength() bool {
	a.mu.Lock()
	win := a.contextWindow
	a.mu.Unlock()
	win = a.EffectiveContextWindow(win)
	if win <= 0 {
		return false
	}
	used := a.CalibratedContextTokens()
	return used >= win*75/100
}

func (a *Agent) classifyToolCall(tc provider.ToolCallBlock) (string, []string) {
	a.mu.Lock()
	reg := a.Tools
	a.mu.Unlock()

	cleanName, _ := stripToolNameJunk(tc.Name, reg)
	if a.isCompletionCall(cleanName) {
		return ToolConcurrencyExclusive, nil
	}
	tool, err := reg.Get(cleanName)
	if err != nil {
		return ToolConcurrencyExclusive, nil
	}
	classifier, ok := tool.(ToolConcurrencyClassifier)
	if !ok {
		return ToolConcurrencyExclusive, nil
	}

	args := tc.Arguments
	if rep, rerr := RepairToolCall(tc.Name, tc.Arguments, reg); rerr == nil && len(rep.Args) > 0 {
		args = rep.Args
	}
	cls := classifier.ToolConcurrencyClass(args)
	if cls != ToolConcurrencyRead && cls != ToolConcurrencyWritePath {
		return ToolConcurrencyExclusive, nil
	}

	var paths []string
	if tp, ok := tool.(ToolTargetPathProvider); ok {
		rawPaths := tp.ToolTargetPaths(args)
		seen := make(map[string]bool, len(rawPaths))
		for _, rp := range rawPaths {
			cp := canonicalToolTargetPath(rp)
			if cp != "" && !seen[cp] {
				seen[cp] = true
				paths = append(paths, cp)
			}
		}
		sort.Strings(paths)
	}
	if cls == ToolConcurrencyWritePath && len(paths) == 0 {
		return ToolConcurrencyExclusive, nil
	}
	return cls, paths
}

func (a *Agent) partitionToolWaves(calls []provider.ToolCallBlock, preExec map[int]preExecutedTool) [][]waveItem {
	var waves [][]waveItem
	var cur []waveItem
	curHasWrite := false
	curHasWildcardRead := false

	flush := func() {
		if len(cur) > 0 {
			waves = append(waves, cur)
			cur = nil
			curHasWrite = false
			curHasWildcardRead = false
		}
	}

	for origIdx, tc := range calls {
		if _, done := preExec[origIdx]; done {
			cur = append(cur, waveItem{origIdx: origIdx, tc: tc})
			continue
		}
		cls, paths := a.classifyToolCall(tc)
		item := waveItem{origIdx: origIdx, tc: tc, class: cls, paths: paths}
		if cls == ToolConcurrencyExclusive {
			flush()
			waves = append(waves, []waveItem{item})
			continue
		}
		isWrite := cls == ToolConcurrencyWritePath
		isWildcardRead := cls == ToolConcurrencyRead && len(paths) == 0
		// Do not run whole-tree reads (e.g. search/glob) concurrently with
		// write_path mutations in the same wave.
		if (isWrite && curHasWildcardRead) || (isWildcardRead && curHasWrite) {
			flush()
		}
		cur = append(cur, item)
		if isWrite {
			curHasWrite = true
		}
		if isWildcardRead {
			curHasWildcardRead = true
		}
	}
	flush()
	return waves
}

func (a *Agent) executeToolsBatchWithStats(ctx context.Context, msg provider.Message, priorConsecutiveErrors int, sink func(AgentEvent)) (provider.Message, bool, bool, toolBatchStats) {
	calls := extractClientToolCalls(msg)
	if len(calls) == 0 {
		return provider.Message{
			Role: provider.RoleTool,
			Time: time.Now(),
		}, false, false, toolBatchStats{}
	}

	var results []provider.Content
	var addedTools []string
	hadError := false
	allErrors := true
	endTurn := false
	settledCount := 0
	var observations []toolObservation

	settle := func(tc provider.ToolCallBlock, resolvedName string, res ToolResult) bool {
		settledCount++
		if res.IsError {
			hadError = true
		} else {
			allErrors = false
			if res.EndTurn {
				endTurn = true
			}
		}
		// Attach the step-3 consecutive-error diagnostic reminder directly onto
		// the final ToolResultBlock of the failing batch so all providers
		// receive it in-band without inserting a synthetic mid-turn RoleUser.
		if settledCount == len(calls) && allErrors && priorConsecutiveErrors+1 == consecutiveToolErrorWarnAt {
			res.Content = append(res.Content, provider.TextBlock{Text: ConsecutiveToolErrorNudgeText})
		}
		nameForStats := resolvedName
		if nameForStats == "" {
			nameForStats = tc.Name
		}
		observations = append(observations, buildToolObservation(nameForStats, tc.Arguments, res))

		trb := provider.ToolResultBlock{
			StartedAt:  res.StartedAt,
			DurationMs: res.DurationMs,
			CallID:     tc.ID,
			Content:    res.Content,
			IsError:    res.IsError,
			Details:    res.Details,
		}
		results = append(results, trb)
		for _, name := range res.ActivateTools {
			if _, err := a.Tools.Get(name); err == nil && !containsString(addedTools, name) {
				addedTools = append(addedTools, name)
			}
		}
		if a.PersistentTurns {
			// Commit each result in exact original call index order so WAL
			// recovery stays deterministic.
			a.appendToolMessage(provider.Message{
				Role:           provider.RoleTool,
				Content:        []provider.Content{trb},
				Time:           time.Now(),
				AddedToolNames: append([]string(nil), addedTools...),
			})
		}
		if sink != nil {
			sink(EvToolResult{ID: tc.ID, Result: res, Details: res.Details})
		}
		return a.PersistentTurns && !res.IsError && a.isCompletionCall(nameForStats)
	}

	// Phase-A checkpoint hoisting: when checkpoint gating is active, execute
	// any checkpoint calls in the batch synchronously FIRST so a valid
	// checkpoint lifts an active hold before sibling work tools preflight,
	// while preserving exact original call-index settlement order.
	var preExec map[int]preExecutedTool
	if a.hasCheckpointTool() {
		a.mu.Lock()
		regSnap := a.Tools
		a.mu.Unlock()
		for idx, tc := range calls {
			cleanName, _ := stripToolNameJunk(tc.Name, regSnap)
			if CanonicalToolName(cleanName) != checkpointToolName {
				continue
			}
			if preExec == nil {
				preExec = make(map[int]preExecutedTool)
			}
			var res ToolResult
			resolvedName := tc.Name
			if err := ctx.Err(); err != nil {
				res = abortedToolResult(err)
			} else {
				prep, earlyRes, ok := a.preflightTool(ctx, tc)
				if !ok {
					res = earlyRes
				} else {
					resolvedName = prep.tc.Name
					res = a.executePreparedTool(ctx, prep, sink)
				}
			}
			preExec[idx] = preExecutedTool{
				resolvedName: resolvedName,
				res:          res,
			}
		}
	}

	settleRemainingPreExec := func(afterOrigIdx int) {
		if len(preExec) == 0 {
			return
		}
		for idx := afterOrigIdx + 1; idx < len(calls); idx++ {
			if pre, ok := preExec[idx]; ok {
				_ = settle(calls[idx], pre.resolvedName, pre.res)
			}
		}
	}

	waves := a.partitionToolWaves(calls, preExec)
	for _, wave := range waves {
		// Single-call fast path: zero goroutine/channel overhead.
		if len(wave) == 1 {
			item := wave[0]
			tc := item.tc
			var res ToolResult
			resolvedName := tc.Name
			if pre, done := preExec[item.origIdx]; done {
				resolvedName = pre.resolvedName
				res = pre.res
			} else if err := ctx.Err(); err != nil {
				res = abortedToolResult(err)
			} else {
				prep, earlyRes, ok := a.preflightTool(ctx, tc)
				if !ok {
					res = earlyRes
				} else {
					resolvedName = prep.tc.Name
					res = a.executePreparedTool(ctx, prep, sink)
				}
			}
			if settle(tc, resolvedName, res) {
				settleRemainingPreExec(item.origIdx)
				break
			}
			continue
		}

		// Multi-call parallel wave:
		// Phase A: Sequential preflight (repair, checkpoint gate, loop guard,
		// BeforeToolExecute / approval prompts) in exact call index order 0..k-1.
		preps := make([]preparedToolCall, len(wave))
		ready := make([]bool, len(wave))
		waveResults := make([]ToolResult, len(wave))
		resolvedNames := make([]string, len(wave))

		for i, item := range wave {
			if pre, done := preExec[item.origIdx]; done {
				resolvedNames[i] = pre.resolvedName
				waveResults[i] = pre.res
				continue
			}
			resolvedNames[i] = item.tc.Name
			if err := ctx.Err(); err != nil {
				waveResults[i] = abortedToolResult(err)
				continue
			}
			prep, earlyRes, ok := a.preflightTool(ctx, item.tc)
			if !ok {
				waveResults[i] = earlyRes
				continue
			}
			resolvedNames[i] = prep.tc.Name
			preps[i] = prep
			ready[i] = true
		}

		// Phase B: Concurrent execution with bounded worker semaphore and
		// per-canonical-path DAG dependencies preserving read/write ordering.
		waveCtx, cancelWave := context.WithCancel(ctx)
		var sinkMu sync.Mutex
		safeSink := func(ev AgentEvent) {
			if sink == nil {
				return
			}
			sinkMu.Lock()
			sink(ev)
			sinkMu.Unlock()
		}

		sem := make(chan struct{}, maxParallelTools)
		lastWrite := map[string]chan struct{}{}
		readsSinceWrite := map[string][]chan struct{}{}
		doneChans := make([]chan struct{}, len(wave))
		deps := make([][]chan struct{}, len(wave))

		for i, item := range wave {
			if !ready[i] {
				continue
			}
			doneChans[i] = make(chan struct{})
			depSeen := map[chan struct{}]bool{}
			addDep := func(ch chan struct{}) {
				if ch != nil && !depSeen[ch] {
					depSeen[ch] = true
					deps[i] = append(deps[i], ch)
				}
			}
			for _, p := range item.paths {
				if item.class == ToolConcurrencyWritePath {
					addDep(lastWrite[p])
					for _, rch := range readsSinceWrite[p] {
						addDep(rch)
					}
					lastWrite[p] = doneChans[i]
					readsSinceWrite[p] = nil
				} else {
					addDep(lastWrite[p])
					readsSinceWrite[p] = append(readsSinceWrite[p], doneChans[i])
				}
			}
		}

		var wg sync.WaitGroup
		for i := range wave {
			if !ready[i] {
				continue
			}
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				defer close(doneChans[idx])

				// Wait on earlier overlapping path operations before acquiring a
				// semaphore slot so waiting calls cannot starve the worker pool.
				for _, dep := range deps[idx] {
					select {
					case <-dep:
					case <-waveCtx.Done():
						waveResults[idx] = abortedToolResult(waveCtx.Err())
						return
					}
				}
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-waveCtx.Done():
					waveResults[idx] = abortedToolResult(waveCtx.Err())
					return
				}

				if err := waveCtx.Err(); err != nil {
					waveResults[idx] = abortedToolResult(err)
					return
				}
				res := a.executePreparedTool(waveCtx, preps[idx], safeSink)
				waveResults[idx] = res
				if ctx.Err() != nil {
					cancelWave()
				}
			}(i)
		}
		wg.Wait()
		cancelWave()

		// Phase C: Deterministic settlement in exact original model call order.
		stopBatch := false
		for i, item := range wave {
			if settle(item.tc, resolvedNames[i], waveResults[i]) {
				settleRemainingPreExec(item.origIdx)
				stopBatch = true
				break
			}
		}
		if stopBatch {
			break
		}
	}

	stats := toolBatchStats{
		clientCalls:  len(calls),
		allErrors:    len(calls) > 0 && allErrors,
		observations: observations,
	}
	if len(calls) == 1 {
		stats.singleToolName = calls[0].Name
		if len(observations) == 1 && observations[0].name != "" {
			stats.singleToolName = observations[0].name
		}
	}

	return provider.Message{
		Role:           provider.RoleTool,
		Content:        results,
		Time:           time.Now(),
		AddedToolNames: addedTools,
	}, hadError, endTurn, stats
}

func abortedToolResult(err error) ToolResult {
	if err == nil {
		err = context.Canceled
	}
	res := ToolResult{
		StartedAt: time.Now().UnixMilli(),
		Content:   []provider.Content{provider.TextBlock{Text: "aborted: " + err.Error()}},
		IsError:   true,
	}
	res.Content = WrapToolResultContent(res)
	return res
}

// resetCheckpointGate restarts the turn's checkpoint availability state.
// runLoop calls this at entry so a resumed turn always restarts clean.
func (a *Agent) resetCheckpointGate() {
	a.mu.Lock()
	a.checkpointGate = checkpointGate{}
	a.mu.Unlock()
}

// noteCheckpointWorkStep increments the completed work-step counter used for
// voluntary checkpoint eligibility.
func (a *Agent) noteCheckpointWorkStep() {
	a.mu.Lock()
	a.checkpointGate.workSteps++
	a.mu.Unlock()
}

// grantCheckpointUse arms a checkpoint slot and returns the notice to send.
// The first overdue notice arms credit; a further notice while credit or hold
// is still active escalates to hold, blocking other tools until a valid
// checkpoint succeeds.
func (a *Agent) grantCheckpointUse() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checkpointGate.credit || a.checkpointGate.hold {
		a.checkpointGate.hold = true
		return CheckpointGateNudge
	}
	a.checkpointGate.credit = true
	return CheckpointWarnNudge
}

// checkpointNoticeText folds host extra state into every SECOND checkpoint
// notice of a turn (count 2, 4, ...), inside the system-warn envelope. Odd
// notices, a missing hook, and an empty extra all keep the plain notice.
func checkpointNoticeText(notice string, count int, extra func() string) string {
	if count%2 != 0 || extra == nil {
		return notice
	}
	text := strings.TrimSpace(extra())
	if text == "" {
		return notice
	}
	if strings.HasSuffix(notice, "</system-warn>") {
		return strings.TrimSuffix(notice, "</system-warn>") + "\n" + text + "\n</system-warn>"
	}
	return notice + "\n" + text
}

// takeCheckpointSlot claims a checkpoint execution slot and returns the prior
// gate snapshot so a validation failure can restore exact state without wasting
// a notice or penalizing voluntary retry.
func (a *Agent) takeCheckpointSlot() (bool, checkpointGate) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := a.checkpointGate
	if !prev.credit && !prev.hold && prev.workSteps < voluntaryCheckpointMinSteps {
		return false, checkpointGate{}
	}
	a.checkpointGate.credit = false
	a.checkpointGate.workSteps = 0
	return true, prev
}

// restoreCheckpointSlot restores the exact pre-call gate snapshot after a
// failed checkpoint validation or execution error.
func (a *Agent) restoreCheckpointSlot(prev checkpointGate) {
	a.mu.Lock()
	a.checkpointGate = prev
	a.mu.Unlock()
}

// clearCheckpointGate resets the gate after a recorded checkpoint: credit,
// hold, and workSteps are all cleared.
func (a *Agent) clearCheckpointGate() {
	a.mu.Lock()
	a.checkpointGate = checkpointGate{}
	a.mu.Unlock()
}

// checkpointAllowed reports whether checkpoint may run right now: either a
// notice armed credit, hold is active, or enough work steps completed for a
// voluntary checkpoint.
func (a *Agent) checkpointAllowed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkpointGate.credit || a.checkpointGate.hold || a.checkpointGate.workSteps >= voluntaryCheckpointMinSteps
}

// checkpointHoldActive reports whether the gate currently holds every tool
// except checkpoint itself.
func (a *Agent) checkpointHoldActive() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkpointGate.hold
}

// hasCheckpointTool reports whether the registry carries checkpoint and
// checkpoint gating is enabled. The gate is a no-op without it (talk mode,
// stripped toolsets, child/worker agents).
func (a *Agent) hasCheckpointTool() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.DisableCheckpointTool {
		return false
	}
	_, ok := a.Tools[checkpointToolName]
	return ok
}

// Loop prevention window: a call whose name+arguments already ran
// toolLoopMaxInWindow times within the last toolLoopWindow calls is
// refused. Alternating two identical calls (A B A B A) trips it just
// like three in a row; a key ages out as newer calls push it past
// the window.
const (
	toolLoopWindow      = 12
	toolLoopMaxInWindow = 2
)

// toolLoopExempt names polling/coordination and bookkeeping tools whose
// repeated invocations are normal operational behavior.
func toolLoopExempt(name string) bool {
	switch name {
	case "todo", "checkpoint",
		"bg_check", "bg_await",
		"manage_subagents", "await_subagents",
		"read_board", "swarm_wait", "swarm":
		return true
	}
	return false
}

// canonicalToolLoopKey produces a key-order-independent canonical signature for
// tool loop detection (recursively sorting JSON object keys and normalizing
// whitespace). Falls back cleanly to trimmed raw arguments when invalid JSON.
func canonicalToolLoopKey(name string, args json.RawMessage) string {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		return name + ":{}"
	}
	var val any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&val); err == nil {
		if canon, merr := json.Marshal(val); merr == nil {
			return name + ":" + string(canon)
		}
	}
	return name + ":" + string(trimmed)
}

// digitNormalizedToolKey collapses runs of ASCII digits in a canonical tool key
// for soft stagnation detection when paired with identical output evidence.
func digitNormalizedToolKey(name string, args json.RawMessage) string {
	base := canonicalToolLoopKey(name, args)
	var b strings.Builder
	b.Grow(len(base))
	inDigits := false
	for i := 0; i < len(base); i++ {
		c := base[i]
		if c >= '0' && c <= '9' {
			if !inDigits {
				b.WriteByte('#')
				inDigits = true
			}
			continue
		}
		inDigits = false
		b.WriteByte(c)
	}
	return b.String()
}

func isReadOrSearchTool(name string) bool {
	switch name {
	case "read", "search", "glob", "inspect", "session_history":
		return true
	}
	return false
}

func isSingleStepBatchableTool(name string) bool {
	switch name {
	case "read", "search", "glob", "bash", "inspect":
		return true
	}
	return false
}

func buildToolObservation(name string, args json.RawMessage, res ToolResult) toolObservation {
	var body strings.Builder
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			body.WriteString(tb.Text)
		}
	}
	text := strings.TrimSpace(body.String())
	if env, ok := ParseToolEnvelope(text); ok {
		text = strings.TrimSpace(env.Body)
	}
	normText := strings.Join(strings.Fields(text), " ")
	sum := sha256.Sum256([]byte(normText))
	return toolObservation{
		name:           name,
		digitNormKey:   digitNormalizedToolKey(name, args),
		evidenceHash:   hex.EncodeToString(sum[:8]),
		isError:        res.IsError,
		isReadOrSearch: isReadOrSearchTool(name),
	}
}

// evidenceVelocityTracker detects consecutive read/search calls producing the
// exact same normalized output hash (e.g. tweaking grep flags repeatedly on an
// empty query) and returns true once per stagnation streak to emit a gentle
// non-blocking nudge.
type evidenceVelocityTracker struct {
	lastHash     string
	lastDigitKey string
	sameHashRun  int
	sameDigitRun int
}

func (e *evidenceVelocityTracker) observeBatch(obs []toolObservation) bool {
	if len(obs) == 0 {
		return false
	}
	nudged := false
	for _, o := range obs {
		if !o.isReadOrSearch {
			// Non-scouting action (edit/write/bash/etc.): reset stagnation streak.
			e.lastHash = ""
			e.lastDigitKey = ""
			e.sameHashRun = 0
			e.sameDigitRun = 0
			continue
		}
		if o.evidenceHash == e.lastHash && o.evidenceHash != "" {
			e.sameHashRun++
		} else {
			e.lastHash = o.evidenceHash
			e.sameHashRun = 1
		}
		if o.digitNormKey == e.lastDigitKey && o.evidenceHash == e.lastHash && o.digitNormKey != "" {
			e.sameDigitRun++
		} else {
			e.lastDigitKey = o.digitNormKey
			e.sameDigitRun = 1
		}
		if e.sameHashRun >= evidenceStagnationThreshold || e.sameDigitRun >= evidenceStagnationThreshold {
			nudged = true
			e.sameHashRun = 0
			e.sameDigitRun = 0
		}
	}
	return nudged
}

func (a *Agent) preflightTool(ctx context.Context, tc provider.ToolCallBlock) (preparedToolCall, ToolResult, bool) {
	a.mu.Lock()
	reg := a.Tools
	a.mu.Unlock()

	// Centralized pre-validation repair (strip stray XML tags from tool names,
	// escape raw control chars in strings, trim trailing junk after root `}`,
	// schema-guided coercion, and refuse unterminated/truncated strings).
	repaired, repairErr := RepairToolCall(tc.Name, tc.Arguments, reg)
	if repairErr != nil {
		return preparedToolCall{}, ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: repairErr.Error()}},
			IsError: true,
		}, false
	}
	tc.Name = repaired.Name
	tc.Arguments = repaired.Args
	repairNote := repaired.Note()

	checkpointCall := tc.Name == checkpointToolName
	gateActive := a.hasCheckpointTool()

	// Checkpoint gate: voluntary calls open after completing work steps, notices
	// arm credit, and a second unanswered notice places other tools on hold.
	// Checked before side effects and loop detection so refused calls never feed
	// the loop detector.
	if gateActive {
		if checkpointCall {
			if !a.checkpointAllowed() {
				return preparedToolCall{}, ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: CheckpointCooldownText}},
					IsError: true,
				}, false
			}
		} else if a.checkpointHoldActive() {
			return preparedToolCall{}, ToolResult{
				Content: []provider.Content{provider.TextBlock{
					Text: CheckpointGateBlockPrefix + " Call the checkpoint tool now (status, working_notes); other tools are blocked until checkpoint is recorded.",
				}},
				IsError: true,
			}, false
		}
	}

	if !toolLoopExempt(tc.Name) {
		callKey := canonicalToolLoopKey(tc.Name, tc.Arguments)
		a.mu.Lock()
		seen := 0
		for _, k := range a.recentToolKeys {
			if k == callKey {
				seen++
			}
		}
		a.recentToolKeys = append(a.recentToolKeys, callKey)
		if len(a.recentToolKeys) > toolLoopWindow {
			a.recentToolKeys = a.recentToolKeys[len(a.recentToolKeys)-toolLoopWindow:]
		}
		a.mu.Unlock()

		if seen >= toolLoopMaxInWindow {
			return preparedToolCall{}, ToolResult{
				Content: []provider.Content{provider.TextBlock{
					Text: fmt.Sprintf("Loop prevention: tool %q was already called %d times with identical arguments within the last %d tool calls. Stop repeating the same call. Inspect previous outputs (for background jobs, read the finished job with bg_check) and change strategy.", tc.Name, seen, toolLoopWindow),
				}},
				IsError: true,
			}, false
		}
	}

	tool, err := reg.Get(tc.Name)
	if err != nil {
		return preparedToolCall{}, ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: err.Error()}},
			IsError: true,
		}, false
	}

	args := tc.Arguments

	// Intercept hook: an extension or other guard can refuse the
	// call before any side effect happens, OR rewrite the args
	// seen by the tool.
	if a.BeforeToolExecute != nil {
		allowed, reason, modified := a.BeforeToolExecute(tc)
		if !allowed {
			if reason == "" {
				reason = "tool call refused by extension guard"
			}
			return preparedToolCall{}, ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: reason}},
				IsError: true,
			}, false
		}
		if len(modified) > 0 && json.Valid(modified) {
			args = modified
		}
	}

	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	// Claim the checkpoint slot only now: a call refused by the intercept hook
	// never reaches the tool, so it must not consume credit or workSteps.
	var prevGate checkpointGate
	if checkpointCall && gateActive {
		var ok bool
		ok, prevGate = a.takeCheckpointSlot()
		if !ok {
			return preparedToolCall{}, ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: CheckpointCooldownText}},
				IsError: true,
			}, false
		}
	}

	return preparedToolCall{
		tc:                  tc,
		tool:                tool,
		args:                args,
		checkpointCall:      checkpointCall && gateActive,
		checkpointPrevState: prevGate,
		repairNote:          repairNote,
	}, ToolResult{}, true
}

// SetRedactors updates the optional text and ToolResult redaction hooks safely
// under the agent mutex. Pass nil for both to enable the zero-overhead fast path.
func (a *Agent) SetRedactors(redactText func(string) string, redactResult func(ToolResult) ToolResult) {
	a.mu.Lock()
	a.RedactText = redactText
	a.RedactToolResult = redactResult
	a.mu.Unlock()
}

func redactJSONValueStrings(v any, redact func(string) string) (any, bool) {
	switch x := v.(type) {
	case string:
		r := redact(x)
		return r, r != x
	case []any:
		var out []any
		changed := false
		for i, elem := range x {
			nv, c := redactJSONValueStrings(elem, redact)
			if c {
				if !changed {
					out = make([]any, len(x))
					copy(out, x)
					changed = true
				}
				out[i] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case map[string]any:
		var out map[string]any
		changed := false
		for k, val := range x {
			nv, c := redactJSONValueStrings(val, redact)
			if c {
				if !changed {
					out = make(map[string]any, len(x))
					for ok, ov := range x {
						out[ok] = ov
					}
					changed = true
				}
				out[k] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	default:
		return v, false
	}
}

func redactRawJSONArgs(raw json.RawMessage, redact func(string) string) json.RawMessage {
	if redact == nil || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return json.RawMessage(redact(string(raw)))
	}
	nv, changed := redactJSONValueStrings(parsed, redact)
	if !changed {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(nv); err != nil {
		return raw
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
}

func (a *Agent) executePreparedTool(ctx context.Context, prep preparedToolCall, sink func(AgentEvent)) ToolResult {
	tc := prep.tc
	args := prep.args

	a.mu.Lock()
	redactText := a.RedactText
	redactResult := a.RedactToolResult
	a.mu.Unlock()

	// Recover panics so a buggy tool does not crash the agent.
	started := time.Now()
	if sink != nil {
		eventArgs := args
		if redactText != nil && len(eventArgs) > 0 {
			eventArgs = redactRawJSONArgs(eventArgs, redactText)
		}
		sink(EvToolExecutionStart{ID: tc.ID, StartedAt: started.UnixMilli(), Name: tc.Name, Args: eventArgs})
	}
	var res ToolResult
	func() {
		defer func() {
			if r := recover(); r != nil {
				msg := fmt.Sprintf("panic: %v", r)
				if redactText != nil {
					msg = redactText(msg)
				}
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: msg}},
					IsError: true,
				}
			}
		}()
		if schema := prep.tool.Schema(); len(schema) > 0 {
			if verr := ValidateRequiredToolArgs(tc.Name, args, schema); verr != nil {
				msg := verr.Error()
				if redactText != nil {
					msg = redactText(msg)
				}
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: msg}},
					IsError: true,
				}
				return
			}
		}
		out, err := prep.tool.Execute(WithToolCallID(ctx, tc.ID), args, func(text string) {
			if sink != nil {
				if redactText != nil && text != "" {
					text = redactText(text)
				}
				sink(EvToolProgress{ID: tc.ID, Text: text})
			}
		})
		if err != nil {
			errMsg := err.Error()
			if redactText != nil && errMsg != "" {
				errMsg = redactText(errMsg)
			}
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: "aborted: " + errMsg}},
					IsError: true,
				}
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				res = ToolResult{
					Content: []provider.Content{provider.TextBlock{Text: "timed out: " + errMsg}},
					IsError: true,
				}
				return
			}
			res = ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: errMsg}},
				IsError: true,
			}
			return
		}
		res = out
	}()
	if redactResult != nil {
		res = redactResult(res)
	} else if redactText != nil && len(res.Content) > 0 {
		var copied []provider.Content
		for i, c := range res.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				if r := redactText(tb.Text); r != tb.Text {
					if copied == nil {
						copied = make([]provider.Content, len(res.Content))
						copy(copied, res.Content)
					}
					tb.Text = r
					copied[i] = tb
				}
			}
		}
		if copied != nil {
			res.Content = copied
		}
	}
	res.StartedAt = started.UnixMilli()
	res.DurationMs = time.Since(started).Milliseconds()
	// When ReadLedger suppresses a duplicate read and offers a 1-shot retry
	// escape hatch, pop this suppressed call from recentToolKeys so the
	// immediate retry is not blocked by toolLoopMaxInWindow (while a 4th repeat
	// is still caught by loop prevention).
	if !res.IsError && !toolLoopExempt(tc.Name) && toolResultHasAttr(res, "dedup_suppressed", "true") {
		callKey := canonicalToolLoopKey(tc.Name, tc.Arguments)
		a.mu.Lock()
		for i := len(a.recentToolKeys) - 1; i >= 0; i-- {
			if a.recentToolKeys[i] == callKey {
				a.recentToolKeys = append(a.recentToolKeys[:i], a.recentToolKeys[i+1:]...)
				break
			}
		}
		a.mu.Unlock()
	}
	// A failed checkpoint call (bad args, panic) must not waste the notice or
	// voluntary eligibility: restore the exact pre-call gate snapshot so retry
	// works cleanly. A recorded checkpoint clears the gate and lifts any hold
	// immediately so sibling calls in the same batch proceed normally.
	if prep.checkpointCall {
		if res.IsError {
			a.restoreCheckpointSlot(prep.checkpointPrevState)
		} else {
			a.clearCheckpointGate()
		}
	}
	if prep.repairNote != "" {
		res.Content = append(res.Content, provider.TextBlock{Text: prep.repairNote})
	}
	// Single choke point: every result body is pure tool content wrapped in
	// the <tool_result> envelope (type=error only for tool misuse).
	res.Content = WrapToolResultContent(res)
	return res
}

func (a *Agent) runOneTool(ctx context.Context, tc provider.ToolCallBlock, sink func(AgentEvent)) ToolResult {
	prep, earlyRes, ok := a.preflightTool(ctx, tc)
	if !ok {
		return earlyRes
	}
	return a.executePreparedTool(ctx, prep, sink)
}

// recordProviderContextCalibration anchors context estimation to the provider's
// actual reported input tokens and updates underestimateFactor = clamp(actual/est, 1.0, 3.0).
func (a *Agent) recordProviderContextCalibration(estTokens, actualInputTokens, compactCount int) {
	if actualInputTokens <= 0 || estTokens <= 0 {
		return
	}
	factor := float64(actualInputTokens) / float64(estTokens)
	if factor < 1.0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		factor = 1.0
	} else if factor > 3.0 {
		factor = 3.0
	}
	a.mu.Lock()
	a.lastReportedInputTokens = actualInputTokens
	a.lastReportedEstTokens = estTokens
	a.lastReportedCompactCount = compactCount
	if estTokens >= 500 || a.underestimateFactor == 0 {
		a.underestimateFactor = factor
	}
	if a.compactionState != nil {
		a.compactionState.LastReportedInputTokens = actualInputTokens
		a.compactionState.LastReportedEstTokens = estTokens
		a.compactionState.UnderestimateFactor = a.underestimateFactor
	}
	a.mu.Unlock()
}

// CalibratedContextTokens estimates the current projected wire context tokens,
// anchored to the provider's last reported total input tokens plus any trailing
// delta scaled by the calibrated underestimateFactor in [1.0, 3.0].
func (a *Agent) CalibratedContextTokens() int {
	system, tools, msgs := a.ContextSnapshot()
	curEst := provider.ContextTokens(system, tools, msgs)

	a.mu.Lock()
	reportedInput := a.lastReportedInputTokens
	reportedEst := a.lastReportedEstTokens
	reportedCompact := a.lastReportedCompactCount
	factor := a.underestimateFactor
	curCompact := 0
	if a.compactionState != nil {
		curCompact = a.compactionState.Count
		if factor == 0 && a.compactionState.UnderestimateFactor >= 1.0 {
			factor = a.compactionState.UnderestimateFactor
		}
		if reportedInput == 0 && a.compactionState.LastReportedInputTokens > 0 {
			reportedInput = a.compactionState.LastReportedInputTokens
			reportedEst = a.compactionState.LastReportedEstTokens
			reportedCompact = curCompact
		}
	}
	a.mu.Unlock()

	sameEpoch := reportedInput > 0 && reportedCompact == curCompact
	return CalibratedContextTokensEstimate(curEst, reportedInput, reportedEst, factor, sameEpoch)
}

// extractText concatenates all TextBlock content in a message. Used
// by BeforeAssistantMessage so guards see a single string instead of
// having to walk provider.Content themselves.
func mirrorToolImagesAsUser(msg provider.Message) provider.Message {
	var content []provider.Content
	for _, c := range msg.Content {
		tr, ok := c.(provider.ToolResultBlock)
		if !ok {
			continue
		}
		for _, inner := range tr.Content {
			switch v := inner.(type) {
			case provider.TextBlock:
				// Keep short textual context so the model understands why
				// the images appeared, but don't duplicate giant read
				// outputs verbatim.
				if len(v.Text) > 0 && len(v.Text) <= 500 {
					content = append(content, v)
				}
			case provider.ImageBlock:
				content = append(content, v)
			}
		}
	}
	if len(content) == 0 {
		return provider.Message{}
	}
	prefix := provider.TextBlock{Text: "Tool output included the following image content:"}
	content = append([]provider.Content{prefix}, content...)
	return provider.Message{Role: provider.RoleUser, Content: content, Time: time.Now()}
}

func toolResultHasAttr(res ToolResult, key, val string) bool {
	for _, attr := range res.Attrs {
		if attr.Key == key && attr.Value == val {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func extractText(msg provider.Message) string {
	var out string
	for _, c := range msg.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			if out != "" {
				out += "\n"
			}
			out += tb.Text
		}
	}
	return out
}

// textCharacterCount ignores whitespace so a blank response still uses the
// empty-response nudge, even when the provider splits it into many deltas.
func textCharacterCount(text string) int {
	count := 0
	for _, r := range text {
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

// successfulCompletion reports whether the assistant called the turn-ending
// tool and its result succeeded. The accepted name is passed in
// (Agent.CompletionTool) so a rename cannot silently stop ending turns.
func successfulCompletion(names []string, assistant, results provider.Message) bool {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	ids := map[string]bool{}
	for _, content := range assistant.Content {
		if call, ok := content.(provider.ToolCallBlock); ok && wanted[call.Name] {
			ids[call.ID] = true
		}
	}
	for _, content := range results.Content {
		if result, ok := content.(provider.ToolResultBlock); ok && ids[result.CallID] && !result.IsError {
			return true
		}
	}
	return false
}

// completionNames lists the tool names that end a turn. It is exactly
// Agent.CompletionTool: one name in every mode.
func (a *Agent) completionNames() []string {
	if a.CompletionTool == "" {
		return nil
	}
	return []string{a.CompletionTool}
}

// isCompletionCall reports whether name is the turn-ending tool.
func (a *Agent) isCompletionCall(name string) bool {
	return a.CompletionTool != "" && name == a.CompletionTool
}

func (a *Agent) appendToolMessage(message provider.Message) {
	a.stampTurn(&message)
	a.mu.Lock()
	a.messages = append(a.messages, message)
	a.rev++
	a.mu.Unlock()
	a.fireMessageAppended(message)
}
