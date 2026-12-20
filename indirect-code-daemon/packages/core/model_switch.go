package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/provider"
)

const (
	modelSwitchMaxTotalRunes      = 3200
	modelSwitchMaxCheckpointRunes = 1200
	modelSwitchMaxExtraRunes      = 1000
	modelSwitchMaxLedgerMsgs      = 40
	modelSwitchMaxModifiedFiles   = 12
	modelSwitchMaxReadFiles       = 8
	modelSwitchMaxRecentCommands  = 5
	modelSwitchMaxCommandRunes    = 96
)

// LastObservedAssistantModel scans msgs backward for the most recent non-empty
// RoleAssistant message and returns the model that produced it (checking
// Meta["model"] first, then ReasoningBlock.SourceModel). When the latest
// assistant message carries neither (e.g. a legacy transcript), or when msgs
// has no assistant messages at all, fallback is returned.
func LastObservedAssistantModel(msgs []provider.Message, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != provider.RoleAssistant || len(m.Content) == 0 {
			continue
		}
		if m.Meta != nil {
			if model := strings.TrimSpace(m.Meta["model"]); model != "" {
				return model
			}
		}
		for _, c := range m.Content {
			if rb, ok := c.(provider.ReasoningBlock); ok {
				if sm := strings.TrimSpace(rb.SourceModel); sm != "" {
					return sm
				}
			}
		}
		return fallback
	}
	return fallback
}

// maybeInjectModelSwitchHandoff detects mid-session model switches right before
// building a provider request and appends a deterministic, zero-LLM
// <model_switch> continuity handoff (idempotent across retries).
func (a *Agent) maybeInjectModelSwitchHandoff(sink func(AgentEvent)) {
	a.mu.Lock()
	curModel := strings.TrimSpace(a.Model)
	if curModel == "" {
		a.mu.Unlock()
		return
	}
	hasAssistant := false
	for i := len(a.messages) - 1; i >= 0; i-- {
		if a.messages[i].Role == provider.RoleAssistant && len(a.messages[i].Content) > 0 {
			hasAssistant = true
			break
		}
	}
	hasPriorHistory := hasAssistant || a.baseMsgIdx > 0 || (a.compactionState != nil && a.compactionState.Count > 0)
	fallback := ""
	if hasPriorHistory {
		fallback = strings.TrimSpace(a.LastModel)
	}
	prevModel := LastObservedAssistantModel(a.messages, fallback)
	if prevModel == "" || strings.EqualFold(prevModel, curModel) {
		a.mu.Unlock()
		return
	}
	// Idempotency: scan backward until the latest non-empty RoleAssistant.
	// If a model_switch handoff targeting curModel already follows it (e.g. on
	// provider retry or re-prepare), do not inject a duplicate.
	for i := len(a.messages) - 1; i >= 0; i-- {
		m := a.messages[i]
		if m.Role == provider.RoleAssistant && len(m.Content) > 0 {
			break
		}
		if m.Meta != nil && m.Meta["model_switch"] == "true" && strings.EqualFold(strings.TrimSpace(m.Meta["to_model"]), curModel) {
			a.mu.Unlock()
			return
		}
	}
	extraFn := a.ModelSwitchExtra
	projected := projectMessagesAt(append([]provider.Message(nil), a.messages...), a.baseMsgIdx, a.compactionStateLocked())
	a.mu.Unlock()

	extra := ""
	if extraFn != nil {
		extra = strings.TrimSpace(extraFn())
	}

	handoff := BuildModelSwitchHandoff(prevModel, curModel, projected, extra)
	a.NotePrefixShift()
	a.appendNudgeWithMeta(handoff, map[string]string{
		"model_switch": "true",
		"from_model":   prevModel,
		"to_model":     curModel,
	}, sink)
}

var xmlAttrReplacer = strings.NewReplacer(
	"&", "&amp;",
	`"`, "&quot;",
	"<", "&lt;",
	">", "&gt;",
	"\n", " ",
	"\r", " ",
)

func escapeXMLAttr(s string) string {
	return xmlAttrReplacer.Replace(strings.TrimSpace(s))
}

// truncateExactRunes caps s to at most maxRunes Unicode code points (appending
// "…" when truncated), snapping cleanly to whitespace/newlines when possible.
func truncateExactRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	budget := maxRunes - 1
	runes := []rune(s)
	cut := budget
	minSnap := cut - cut/5
	if minSnap < 1 {
		minSnap = 1
	}
	snap := -1
	for i := cut; i >= minSnap; i-- {
		if runes[i] == '\n' {
			snap = i
			break
		}
		if snap < 0 && (runes[i] == ' ' || runes[i] == '\t') {
			snap = i
		}
	}
	if snap > 0 {
		cut = snap
	}
	return strings.TrimRight(string(runes[:cut]), " \t\n\r") + "…"
}

type recentCommandEntry struct {
	label string
	isErr bool
}

// BuildModelSwitchHandoff synthesizes a deterministic, zero-LLM continuity
// handoff wrapped in <system-reminder><model_switch ...>...</model_switch></system-reminder>
// and hard-capped at ~3,200 runes.
func BuildModelSwitchHandoff(prevModel, curModel string, msgs []provider.Message, extra string) string {
	openTag := fmt.Sprintf("<system-reminder>\n<model_switch from=\"%s\" to=\"%s\">\n", escapeXMLAttr(prevModel), escapeXMLAttr(curModel))
	const closeTag = "\n</model_switch>\n</system-reminder>"

	var sections []string

	// 1. Two-line orientation.
	orientation := fmt.Sprintf(
		"Model switched mid-session from %s to %s.\nPrior turns' private thinking/reasoning from %s is not visible to you; rely on the transcript, recorded checkpoints, and workspace ledger below to continue seamlessly without repeating finished work.",
		strings.TrimSpace(prevModel),
		strings.TrimSpace(curModel),
		strings.TrimSpace(prevModel),
	)
	sections = append(sections, orientation)

	// 2. Up to 2 most recent unique checkpoint working_notes (~1,200 runes).
	if cps := ExtractSummaryCheckpoints(msgs); len(cps) > 0 {
		if len(cps) > 2 {
			cps = cps[len(cps)-2:]
		}
		var cpBuilder strings.Builder
		cpBuilder.WriteString("Recent checkpoints (working_notes):")
		for _, cp := range cps {
			cpBuilder.WriteString("\n- ")
			cpBuilder.WriteString(strings.TrimSpace(cp))
		}
		sections = append(sections, truncateExactRunes(cpBuilder.String(), modelSwitchMaxCheckpointRunes))
	}

	// 3. Optional live session state (~1,000 runes).
	if trimmedExtra := strings.TrimSpace(extra); trimmedExtra != "" {
		sections = append(sections, "Live session state:\n"+truncateExactRunes(trimmedExtra, modelSwitchMaxExtraRunes))
	}

	// 4. Deterministic workspace ledger from messages after latest compaction (or last 40 msgs).
	if ledger := buildModelSwitchWorkspaceLedger(msgs); ledger != "" {
		sections = append(sections, ledger)
	}

	// 5. Closing 1-line pointer.
	const closingNote = "Use session_history if you need earlier transcript details, and call checkpoint at major phase transitions to keep working_notes current."

	bodyBudget := modelSwitchMaxTotalRunes - utf8.RuneCountInString(openTag) - utf8.RuneCountInString(closeTag)
	closingRunes := utf8.RuneCountInString(closingNote) + 2 // "\n\n" + closingNote

	mainBody := strings.Join(sections, "\n\n")
	if utf8.RuneCountInString(mainBody)+closingRunes > bodyBudget {
		avail := bodyBudget - closingRunes
		if avail < 64 {
			avail = 64
		}
		mainBody = truncateExactRunes(mainBody, avail)
	}
	body := mainBody + "\n\n" + closingNote
	if utf8.RuneCountInString(body) > bodyBudget {
		body = truncateExactRunes(body, bodyBudget)
	}
	return openTag + body + closeTag
}

func buildModelSwitchWorkspaceLedger(msgs []provider.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	startIdx := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Meta != nil && msgs[i].Meta["compaction"] == "true" {
			startIdx = i + 1
			break
		}
	}
	window := msgs[startIdx:]
	if len(window) > modelSwitchMaxLedgerMsgs {
		window = window[len(window)-modelSwitchMaxLedgerMsgs:]
	}
	if len(window) == 0 {
		return ""
	}

	// Index tool results by CallID so we know which calls succeeded or errored.
	resultByID := make(map[string]provider.ToolResultBlock)
	for _, m := range window {
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.CallID != "" {
				resultByID[tr.CallID] = tr
			}
		}
	}

	isCallError := func(callID string) bool {
		tr, ok := resultByID[callID]
		if !ok {
			return false
		}
		if tr.IsError {
			return true
		}
		raw := strings.TrimSpace(toolResultText(tr))
		if env, envOK := ParseToolEnvelope(raw); envOK {
			if env.Type == "error" {
				return true
			}
			if ec := strings.TrimSpace(env.Attrs["exit"]); ec != "" && ec != "0" {
				return true
			}
		}
		return false
	}

	// Collect all relevant calls in chronological order, then retain the most recent unique entries.
	var modOrder []string
	var readOrder []string
	var cmdOrder []recentCommandEntry

	for _, m := range window {
		if m.Role != provider.RoleAssistant {
			continue
		}
		for _, c := range m.Content {
			tc, ok := c.(provider.ToolCallBlock)
			if !ok || tc.Server {
				continue
			}
			name := strings.ToLower(strings.TrimSpace(tc.Name))
			switch name {
			case "write", "edit":
				if isCallError(tc.ID) {
					continue
				}
				if p := extractLedgerFilePath(tc.Arguments, false); p != "" {
					modOrder = append(modOrder, p)
				}
			case "widget_set", "widget_edit":
				if isCallError(tc.ID) {
					continue
				}
				if p := extractLedgerFilePath(tc.Arguments, true); p != "" {
					modOrder = append(modOrder, p)
				}
			case "read":
				if isCallError(tc.ID) {
					continue
				}
				if p := extractLedgerFilePath(tc.Arguments, false); p != "" {
					readOrder = append(readOrder, p)
				}
			case "bash", "run_code":
				label := extractLedgerCommandLabel(name, tc.Arguments)
				if label != "" {
					cmdOrder = append(cmdOrder, recentCommandEntry{
						label: label,
						isErr: isCallError(tc.ID),
					})
				}
			}
		}
	}

	// Deduplicate keeping the MOST RECENT entries (in chronological order of their latest occurrence).
	allModSet := make(map[string]bool, len(modOrder))
	for _, p := range modOrder {
		allModSet[p] = true
	}
	modified := recentUniqueStrings(modOrder, modelSwitchMaxModifiedFiles, nil)
	readFiles := recentUniqueStrings(readOrder, modelSwitchMaxReadFiles, allModSet)
	if len(cmdOrder) > modelSwitchMaxRecentCommands {
		cmdOrder = cmdOrder[len(cmdOrder)-modelSwitchMaxRecentCommands:]
	}

	if len(modified) == 0 && len(readFiles) == 0 && len(cmdOrder) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("Workspace ledger (recent):")
	if len(modified) > 0 {
		sb.WriteString("\n- Modified: ")
		sb.WriteString(strings.Join(modified, ", "))
	}
	if len(readFiles) > 0 {
		sb.WriteString("\n- Read: ")
		sb.WriteString(strings.Join(readFiles, ", "))
	}
	if len(cmdOrder) > 0 {
		sb.WriteString("\n- Commands:")
		for _, cmd := range cmdOrder {
			status := "[ok]"
			if cmd.isErr {
				status = "[error]"
			}
			sb.WriteString("\n  * ")
			sb.WriteString(cmd.label)
			sb.WriteString(" ")
			sb.WriteString(status)
		}
	}
	return sb.String()
}

func recentUniqueStrings(items []string, limit int, exclude map[string]bool) []string {
	if len(items) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	rev := make([]string, 0, min(limit, len(items)))
	for i := len(items) - 1; i >= 0 && len(rev) < limit; i-- {
		p := items[i]
		if p == "" || seen[p] || (exclude != nil && exclude[p]) {
			continue
		}
		seen[p] = true
		rev = append(rev, p)
	}
	// Restore chronological order (oldest -> newest among the retained recent entries).
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func extractLedgerFilePath(raw json.RawMessage, isWidget bool) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	if isWidget {
		for _, k := range []string{"id", "widget_id"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				return "widget:" + strings.TrimSpace(s)
			}
		}
		for _, k := range []string{"src_file", "path", "file_path"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	for _, k := range []string{"path", "file_path", "filepath", "file", "absolute_path"} {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractLedgerCommandLabel(toolName string, raw json.RawMessage) string {
	var obj map[string]any
	if len(raw) > 0 && json.Unmarshal(raw, &obj) == nil {
		for _, k := range []string{"summary", "description"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				collapsed := strings.Join(strings.Fields(s), " ")
				return fmt.Sprintf("%s: %s", toolName, truncateExactRunes(collapsed, modelSwitchMaxCommandRunes))
			}
		}
		for _, k := range []string{"command", "cmd", "code"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				collapsed := strings.Join(strings.Fields(s), " ")
				return fmt.Sprintf("`%s`", truncateExactRunes(collapsed, modelSwitchMaxCommandRunes))
			}
		}
	}
	if toolName != "" {
		return toolName
	}
	return ""
}
