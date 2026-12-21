package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// SessionDebugPayload is the captured LLM request for inspection.
type SessionDebugPayload struct {
	TurnIndex  int                `json:"turnIndex"`
	Step       int                `json:"step"`
	Endpoint   string             `json:"endpoint"`
	Model      string             `json:"model"`
	System     string             `json:"system"`
	Reasoning  string             `json:"reasoning"`
	MaxTokens  int                `json:"maxTokens"`
	SessionID  string             `json:"sessionId"`
	Tools      []provider.Tool    `json:"tools"`
	Messages   []provider.Message `json:"messages"`
	RawPayload json.RawMessage    `json:"rawPayload"`
	Timestamp  int64              `json:"timestamp"`
}

// DebugToolInfo describes a native tool and its schema for the dev inspection page.
type DebugToolInfo struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Schema       json.RawMessage `json:"schema"`
	AllowedModes []string        `json:"allowedModes"`
	IsAuto       bool            `json:"isAuto"`
	Deferred     bool            `json:"deferred"`
}

var (
	sessionDebugMu      sync.RWMutex
	sessionDebugRecords = make(map[string][]SessionDebugPayload)
)

const (
	maxSessionDebugRecords         = 3
	maxSessionDebugSessions        = 64
	maxSessionDebugTotalBytes      = 16 << 20 // 16 MiB global cap across all sessions
	maxSessionDebugStringBytes     = 16 << 10 // 16 KiB per-string cap
	maxSessionDebugRawPayloadBytes = 48 << 10 // 48 KiB cap on RawPayload JSON preview
	maxSessionDebugMessagesBytes   = 32 << 10 // 32 KiB cap on total Messages payload
	maxSessionDebugToolsBytes      = 24 << 10 // 24 KiB cap on total Tools payload
)

func prepareSessionDebugPayload(p SessionDebugPayload) SessionDebugPayload {
	p = scrubLargeDebugStrings(p, maxSessionDebugStringBytes)
	p.Tools = capDebugTools(p.Tools, maxSessionDebugToolsBytes)
	p.Messages = capDebugMessages(p.Messages, maxSessionDebugMessagesBytes)
	p.RawPayload = capDebugRawPayload(p.RawPayload, maxSessionDebugRawPayloadBytes)
	p = redactSessionDebugPayload(p)
	return p
}

func recordSessionDebugPayload(sessionID string, p SessionDebugPayload) SessionDebugPayload {
	p = prepareSessionDebugPayload(p)
	if sessionID == "" {
		return p
	}

	sessionDebugMu.Lock()
	defer sessionDebugMu.Unlock()

	records := sessionDebugRecords[sessionID]
	records = append(records, p)
	if len(records) > maxSessionDebugRecords {
		records = append([]SessionDebugPayload(nil), records[len(records)-maxSessionDebugRecords:]...)
	}
	sessionDebugRecords[sessionID] = records

	for len(sessionDebugRecords) > maxSessionDebugSessions {
		evictOldestDebugSessionLocked(sessionID)
	}
	for totalSessionDebugBytesLocked() > maxSessionDebugTotalBytes {
		if evictOldestDebugSessionLocked(sessionID) {
			continue
		}
		cur := sessionDebugRecords[sessionID]
		if len(cur) > 1 {
			sessionDebugRecords[sessionID] = append([]SessionDebugPayload(nil), cur[1:]...)
			continue
		}
		delete(sessionDebugRecords, sessionID)
		break
	}
	return p
}

func evictOldestDebugSessionLocked(preserveSID string) bool {
	var oldestSID string
	var oldestTS int64
	for sid, recs := range sessionDebugRecords {
		if sid == preserveSID {
			continue
		}
		var ts int64
		if len(recs) > 0 {
			ts = recs[len(recs)-1].Timestamp
		}
		if oldestSID == "" || ts < oldestTS {
			oldestSID = sid
			oldestTS = ts
		}
	}
	if oldestSID == "" {
		return false
	}
	delete(sessionDebugRecords, oldestSID)
	return true
}

func totalSessionDebugBytesLocked() int64 {
	var total int64
	for sid, recs := range sessionDebugRecords {
		total += int64(len(sid)) + 64
		for i := range recs {
			total += estimateDebugPayloadBytes(&recs[i])
		}
	}
	return total
}

func estimateDebugPayloadBytes(p *SessionDebugPayload) int64 {
	var n int64 = 128
	n += int64(len(p.Endpoint) + len(p.Model) + len(p.System) + len(p.Reasoning) + len(p.SessionID) + len(p.RawPayload))
	for i := range p.Tools {
		n += int64(len(p.Tools[i].Name) + len(p.Tools[i].Description) + len(p.Tools[i].Schema) + 32)
	}
	for i := range p.Messages {
		n += estimateMessageBytes(p.Messages[i])
	}
	return n
}

func scrubLargeString(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	omitted := len(s) - maxBytes
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	// Clone into a fresh string so the original backing array is released.
	return strings.Clone(s[:cut]) + fmt.Sprintf("...[truncated %d bytes]", omitted)
}

func scrubLargeDebugStrings(p SessionDebugPayload, maxBytes int) SessionDebugPayload {
	if maxBytes <= 0 {
		maxBytes = maxSessionDebugStringBytes
	}
	p.System = scrubLargeString(p.System, maxBytes)
	if len(p.Tools) > 0 {
		toolsCp := make([]provider.Tool, len(p.Tools))
		for i, t := range p.Tools {
			t.Description = scrubLargeString(t.Description, maxBytes)
			if len(t.Schema) > maxBytes {
				t.Schema = scrubLargeDebugJSONStrings(t.Schema, maxBytes)
			}
			toolsCp[i] = t
		}
		p.Tools = toolsCp
	}
	if len(p.Messages) > 0 {
		msgsCp := make([]provider.Message, len(p.Messages))
		for i, m := range p.Messages {
			msgsCp[i] = scrubLargeDebugMessage(m, maxBytes)
		}
		p.Messages = msgsCp
	}
	if len(p.RawPayload) > maxBytes {
		p.RawPayload = scrubLargeDebugJSONStrings(p.RawPayload, maxBytes)
	} else if len(p.RawPayload) > 0 {
		p.RawPayload = json.RawMessage(bytes.Clone(p.RawPayload))
	}
	return p
}

// capDebugRawPayload ensures RawPayload stays valid JSON within maxBytes so WS
// debug_llm_request broadcasts and get_session_debug snapshots never ship multi-MB
// request bodies over wsActor.
func capDebugRawPayload(raw json.RawMessage, maxBytes int) json.RawMessage {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return raw
	}
	origLen := len(raw)
	previewBudget := max(512, maxBytes-512)
	for attempts := 0; attempts < 6; attempts++ {
		preview := scrubLargeString(string(raw), previewBudget)
		wrapped, err := json.Marshal(map[string]any{
			"_truncated":    true,
			"originalBytes": origLen,
			"note":          fmt.Sprintf("rawPayload truncated from %d bytes to fit %d-byte debug cap", origLen, maxBytes),
			"preview":       preview,
		})
		if err != nil {
			return json.RawMessage(`{"_truncated":true}`)
		}
		if len(wrapped) <= maxBytes || previewBudget <= 256 {
			return json.RawMessage(wrapped)
		}
		next := previewBudget * (maxBytes - 256) / max(len(wrapped), 1)
		if next >= previewBudget {
			next = previewBudget / 2
		}
		previewBudget = max(256, next)
	}
	wrapped, err := json.Marshal(map[string]any{
		"_truncated":    true,
		"originalBytes": origLen,
		"note":          fmt.Sprintf("rawPayload truncated from %d bytes", origLen),
	})
	if err != nil {
		return json.RawMessage(`{"_truncated":true}`)
	}
	return json.RawMessage(wrapped)
}

// capDebugMessages bounds total debug message bytes while keeping the newest
// messages and prepending a compact omission summary when earlier turns are dropped.
func capDebugMessages(msgs []provider.Message, maxBytes int) []provider.Message {
	if maxBytes <= 0 || len(msgs) == 0 {
		return msgs
	}
	var total int64
	sizes := make([]int64, len(msgs))
	for i, m := range msgs {
		sz := estimateMessageBytes(m)
		sizes[i] = sz
		total += sz
	}
	if total <= int64(maxBytes) {
		return msgs
	}
	budget := int64(maxBytes) - 256
	if budget < 512 {
		budget = int64(maxBytes)
	}
	var kept []provider.Message
	var keptBytes int64
	startIdx := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		sz := sizes[i]
		if sz > budget && len(kept) == 0 {
			tightCap := max(512, int(budget)/max(2, len(m.Content)*2))
			m = scrubLargeDebugMessage(m, tightCap)
			if len(m.Content) > 8 {
				omittedBlocks := len(m.Content) - 8
				trimmed := make([]provider.Content, 0, 9)
				trimmed = append(trimmed, provider.TextBlock{
					Text: fmt.Sprintf("[debug truncated: omitted %d earlier content blocks]", omittedBlocks),
				})
				trimmed = append(trimmed, m.Content[len(m.Content)-8:]...)
				m.Content = trimmed
			}
			sz = estimateMessageBytes(m)
			kept = append(kept, m)
			keptBytes += sz
			startIdx = i
			break
		}
		if keptBytes+sz > budget {
			break
		}
		kept = append(kept, m)
		keptBytes += sz
		startIdx = i
	}
	for l, r := 0, len(kept)-1; l < r; l, r = l+1, r-1 {
		kept[l], kept[r] = kept[r], kept[l]
	}
	if startIdx == 0 {
		return kept
	}
	omittedBytes := total - keptBytes
	if omittedBytes < 0 {
		omittedBytes = 0
	}
	notice := provider.Message{
		Role: provider.RoleUser,
		Content: []provider.Content{
			provider.TextBlock{
				Text: fmt.Sprintf("[debug truncated: omitted %d earlier messages (%d bytes)]", startIdx, omittedBytes),
			},
		},
	}
	out := make([]provider.Message, 0, 1+len(kept))
	out = append(out, notice)
	out = append(out, kept...)
	return out
}

func capDebugTools(tls []provider.Tool, maxBytes int) []provider.Tool {
	if maxBytes <= 0 || len(tls) == 0 {
		return tls
	}
	var total int
	for i := range tls {
		total += len(tls[i].Name) + len(tls[i].Description) + len(tls[i].Schema) + 32
	}
	if total <= maxBytes {
		return tls
	}
	out := make([]provider.Tool, len(tls))
	perToolCap := max(256, maxBytes/max(len(tls)*2, 1))
	running := 0
	for i, t := range tls {
		t.Description = scrubLargeString(t.Description, perToolCap)
		if len(t.Schema) > perToolCap {
			t.Schema = json.RawMessage(`{"_truncated":true}`)
		}
		sz := len(t.Name) + len(t.Description) + len(t.Schema) + 32
		if running+sz > maxBytes {
			t.Description = scrubLargeString(t.Description, 128)
			t.Schema = nil
			sz = len(t.Name) + len(t.Description) + 32
		}
		running += sz
		out[i] = t
	}
	return out
}

func scrubLargeDebugMessage(m provider.Message, maxBytes int) provider.Message {
	if len(m.Content) == 0 {
		return m
	}
	cp := m
	cp.Content = make([]provider.Content, len(m.Content))
	for i, c := range m.Content {
		cp.Content[i] = scrubLargeDebugContent(c, maxBytes)
	}
	return cp
}

func scrubLargeDebugContent(c provider.Content, maxBytes int) provider.Content {
	switch v := c.(type) {
	case provider.TextBlock:
		v.Text = scrubLargeString(v.Text, maxBytes)
		v.ThoughtSignature = scrubLargeString(v.ThoughtSignature, maxBytes)
		return v
	case provider.ReasoningBlock:
		v.Summary = scrubLargeString(v.Summary, maxBytes)
		v.Encrypted = scrubLargeString(v.Encrypted, maxBytes)
		return v
	case provider.ImageBlock:
		if len(v.Data) > maxBytes {
			v.Data = nil
		}
		return v
	case provider.ToolCallBlock:
		if len(v.Arguments) > maxBytes {
			v.Arguments = scrubLargeDebugJSONStrings(v.Arguments, maxBytes)
			if len(v.Arguments) > 2*maxBytes {
				b, _ := json.Marshal(scrubLargeString(string(v.Arguments), maxBytes))
				v.Arguments = json.RawMessage(b)
			}
		}
		return v
	case provider.ToolResultBlock:
		if len(v.Content) > 0 {
			inner := make([]provider.Content, len(v.Content))
			for i, ic := range v.Content {
				inner[i] = scrubLargeDebugContent(ic, maxBytes)
			}
			v.Content = inner
		}
		if v.Details != nil {
			if raw, err := json.Marshal(v.Details); err == nil && len(raw) > maxBytes {
				v.Details = nil
			}
		}
		return v
	default:
		return c
	}
}

func scrubLargeDebugJSONStrings(raw []byte, maxBytes int) json.RawMessage {
	if len(raw) <= maxBytes {
		return json.RawMessage(bytes.Clone(raw))
	}
	var out bytes.Buffer
	out.Grow(min(len(raw), 64*1024))
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			out.WriteByte(raw[i])
			i++
			continue
		}
		strEnd, _ := scanJSONStringEnd(raw, i)
		if strEnd < 0 {
			out.Write(raw[i:])
			break
		}
		next := skipJSONSpace(raw, strEnd+1)
		isKey := next < len(raw) && raw[next] == ':'
		strByteLen := strEnd - i - 1
		if !isKey && strByteLen > maxBytes {
			var decoded string
			if err := json.Unmarshal(raw[i:strEnd+1], &decoded); err == nil && len(decoded) > maxBytes {
				repl, _ := json.Marshal(scrubLargeString(decoded, maxBytes))
				out.Write(repl)
			} else if err != nil {
				fmt.Fprintf(&out, `"[string truncated: %d bytes]"`, strByteLen)
			} else {
				out.Write(raw[i : strEnd+1])
			}
		} else {
			out.Write(raw[i : strEnd+1])
		}
		i = strEnd + 1
	}
	return json.RawMessage(bytes.Clone(out.Bytes()))
}

// redactSessionDebugPayload scrubs any configured secrets (mcp_secrets.json,
// OAuth tokens, daemon credentials) from debug request payloads before they
// are stored in memory or broadcast to clients.
func redactSessionDebugPayload(p SessionDebugPayload) SessionDebugPayload {
	if globalSecretRedactor.Load() == nil {
		return p
	}
	p.System = redactSecretText(p.System)
	if len(p.Tools) > 0 {
		toolsCp := make([]provider.Tool, len(p.Tools))
		for i, t := range p.Tools {
			t.Description = redactSecretText(t.Description)
			if len(t.Schema) > 0 {
				t.Schema = json.RawMessage(redactSecretText(string(t.Schema)))
			}
			toolsCp[i] = t
		}
		p.Tools = toolsCp
	}
	if len(p.Messages) > 0 {
		msgsCp := make([]provider.Message, len(p.Messages))
		for i, m := range p.Messages {
			msgsCp[i] = redactDebugMessage(m)
		}
		p.Messages = msgsCp
	}
	if len(p.RawPayload) > 0 {
		p.RawPayload = json.RawMessage(redactSecretText(string(p.RawPayload)))
	}
	return p
}

func redactDebugMessage(m provider.Message) provider.Message {
	if len(m.Content) == 0 {
		return m
	}
	cp := m
	cp.Content = make([]provider.Content, len(m.Content))
	for i, c := range m.Content {
		cp.Content[i] = redactDebugContent(c)
	}
	return cp
}

func redactDebugContent(c provider.Content) provider.Content {
	switch v := c.(type) {
	case provider.TextBlock:
		v.Text = redactSecretText(v.Text)
		return v
	case provider.ReasoningBlock:
		v.Summary = redactSecretText(v.Summary)
		return v
	case provider.ToolCallBlock:
		if len(v.Arguments) > 0 {
			v.Arguments = json.RawMessage(redactSecretText(string(v.Arguments)))
		}
		return v
	case provider.ToolResultBlock:
		if len(v.Content) > 0 {
			inner := make([]provider.Content, len(v.Content))
			for i, ic := range v.Content {
				inner[i] = redactDebugContent(ic)
			}
			v.Content = inner
		}
		if v.Details != nil {
			if raw, err := json.Marshal(v.Details); err == nil {
				var parsed any
				if json.Unmarshal([]byte(redactSecretText(string(raw))), &parsed) == nil {
					v.Details = parsed
				}
			}
		}
		return v
	default:
		return c
	}
}

func clearSessionDebug(sessionID string) {
	purgeSessionDebugPayloads(sessionID)
}

func purgeSessionDebugPayloads(sessionID string) {
	if sessionID == "" {
		return
	}
	sessionDebugMu.Lock()
	delete(sessionDebugRecords, sessionID)
	sessionDebugMu.Unlock()
}

func getSessionDebugPayloads(sessionID string) []SessionDebugPayload {
	sessionDebugMu.RLock()
	defer sessionDebugMu.RUnlock()

	records, ok := sessionDebugRecords[sessionID]
	if !ok || len(records) == 0 {
		return []SessionDebugPayload{}
	}
	out := make([]SessionDebugPayload, len(records))
	copy(out, records)
	return out
}

func buildNativeToolsList(cwd string, mode string) []DebugToolInfo {
	sb := tools.NewSandbox(cwd)
	baseTools := []core.Tool{
		&tools.ReadTool{CWD: cwd, Sandbox: sb},
		&tools.WriteTool{CWD: cwd, Sandbox: sb},
		&tools.EditTool{CWD: cwd, Sandbox: sb},
		&tools.BashTool{CWD: cwd, Sandbox: sb},
		&tools.GlobTool{CWD: cwd, Sandbox: sb},
		&tools.SearchTool{CWD: cwd, Sandbox: sb},
		&tools.InspectTool{CWD: cwd, Sandbox: sb},
		&tools.WebSearchTool{CWD: cwd, Sandbox: sb},
		&tools.FetchURLTool{CWD: cwd, Sandbox: sb},
		&tools.ExecScriptTool{CWD: cwd, Sandbox: sb},
		&tools.BgCancelTool{},
		&tools.BgCheckTool{},
		&tools.BgAwaitTool{},
		&tools.QuestionTool{},
		&tools.TodoTool{},
		&tools.WidgetSetTool{CWD: cwd, Sandbox: sb},
		&tools.WidgetListTool{},
		&tools.WidgetLintTool{},
		&tools.WidgetReadTool{},
		&tools.WidgetEditTool{},
		&tools.FinishEntireRequestTool{Mode: mode},
		&tools.CheckpointTool{},
		&tools.MessageUserTool{},
		&tools.UseSkillTool{},
		&tools.SessionHistoryTool{},
		&tools.ExploreTool{CWD: cwd, Sandbox: sb},
		&tools.InspectImagesTool{CWD: cwd, Sandbox: sb},
		tools.NewAppStageTool(nil),
		tools.NewAppManifestSetTool(nil),
		tools.NewAppBackendTestTool(nil),
		tools.NewAppFrontendLintTool(nil),
		tools.NewAppDeployTool(nil),
		tools.NewAppServerLogsTool(nil),
	}

	normMode := canonicalSessionMode(mode)
	autoTools := map[string]bool{}
	for _, a := range modeAutoTools(normMode) {
		autoTools[a] = true
	}

	out := make([]DebugToolInfo, 0, len(baseTools))
	for _, t := range baseTools {
		name := t.Name()
		var allowed []string
		for m := range modeExclusive {
			if modeAllows(m, name) {
				allowed = append(allowed, m)
			}
		}
		deferred := false
		if d, ok := t.(interface{ Deferred() bool }); ok {
			deferred = d.Deferred()
		}
		out = append(out, DebugToolInfo{
			Name:         name,
			Description:  t.Description(),
			Schema:       t.Schema(),
			AllowedModes: allowed,
			IsAuto:       autoTools[name],
			Deferred:     deferred,
		})
	}
	return out
}

func simulateSessionPrompt(dcfg DaemonConfig, rec *SessionRecord, promptText string, brainDir string) (*SessionDebugPayload, error) {
	return simulateSessionPromptWithRuntime(dcfg, rec, promptText, brainDir, "", nil, nil)
}

func simulateSessionPromptWithRuntime(
	dcfg DaemonConfig,
	rec *SessionRecord,
	promptText string,
	brainDir string,
	rootDir string,
	pa *pluginsActor,
	mcpSup *mcpSupervisor,
) (*SessionDebugPayload, error) {
	ctx := context.Background()
	modelName := rec.Model
	if modelName == "" {
		modelName = "default"
	}
	modelInfo := gatewayModel(ctx, dcfg.GatewayURL, dcfg.DaemonToken, modelName)
	if effort := canonicalReasoning(rec.Options.Effort); effort != "" && effort != "none" {
		modelInfo.Reasoning = true
	}
	apiBase := gatewayAPIBase(dcfg.GatewayURL)
	client := provider.NewGatewayAnthropic(dcfg.APIKey, apiBase, modelInfo)

	opt := rec.Options
	if opt.Mode == "" {
		opt.Mode = "agentic"
	}

	sb := tools.NewSandbox(rec.CWD)
	baseTools := []core.Tool{
		&tools.ReadTool{CWD: rec.CWD, Sandbox: sb},
		&tools.WriteTool{CWD: rec.CWD, Sandbox: sb},
		&tools.EditTool{CWD: rec.CWD, Sandbox: sb},
		&tools.BashTool{CWD: rec.CWD, Sandbox: sb, LogDir: brainDir},
		&tools.GlobTool{CWD: rec.CWD, Sandbox: sb},
		&tools.SearchTool{CWD: rec.CWD, Sandbox: sb},
		&tools.InspectTool{CWD: rec.CWD, Sandbox: sb},
		&tools.WebSearchTool{CWD: rec.CWD, Sandbox: sb},
		&tools.FetchURLTool{CWD: rec.CWD, Sandbox: sb},
		&tools.ExecScriptTool{CWD: rec.CWD, Sandbox: sb, LogDir: brainDir},
		&tools.BgCancelTool{},
		&tools.BgCheckTool{},
		&tools.BgAwaitTool{},
		&tools.QuestionTool{},
		&tools.TodoTool{},
		&tools.WidgetSetTool{CWD: rec.CWD, Sandbox: sb},
		&tools.WidgetListTool{},
		&tools.WidgetLintTool{},
		&tools.WidgetReadTool{},
		&tools.WidgetEditTool{},
		&tools.FinishEntireRequestTool{Mode: opt.Mode},
		&tools.CheckpointTool{},
		&tools.MessageUserTool{Recipient: messageUserRecipient(rec.SessionKind)},
		&tools.UseSkillTool{},
		&tools.SessionHistoryTool{},
		&tools.ExploreTool{CWD: rec.CWD, Sandbox: sb},
		&tools.InspectImagesTool{CWD: rec.CWD, Sandbox: sb},
		&tools.InvokeSubagentTool{SessionID: rec.ID},
		&tools.SendMessageTool{SessionID: rec.ID},
		&tools.AwaitSubagentsTool{SessionID: rec.ID},
		&tools.ManageSubagentsTool{SessionID: rec.ID},
	}
	if isAppBuilderRecord(rec) {
		baseTools = append(baseTools,
			tools.NewAppStageTool(nil),
			tools.NewAppManifestSetTool(nil),
			tools.NewAppBackendTestTool(nil),
			tools.NewAppFrontendLintTool(nil),
			tools.NewAppDeployTool(nil),
			tools.NewAppServerLogsTool(nil),
		)
	}
	masterReg := core.NewRegistry(baseTools...)
	store := skillRegistry().allWithWorkspace(pa, rec.CWD)
	eff, _ := skills.ResolveWithOptions(store, rec.Skills, opt.Mode, skills.ResolveOptions{AllowInternalNever: isChildSession(rec) || isHarnessAssistantRecord(rec) || isAppBuilderRecord(rec)})

	activeServers := ActiveServersForSession(mcpSup, pa, rec.CWD)
	hasActiveMCP := len(activeServers) > 0
	effReg := skillsRegistryWithMCP(masterReg, eff, hasActiveMCP)
	for toolName := range effReg {
		if hardDeniedToolReason(toolName, rec.SessionKind, rec.AgentRole, rec.AgentProfile, rec.Depth, isReadOnlySubagent(rec), rec.Skills) != "" {
			delete(effReg, toolName)
		}
	}
	_, hasRead := effReg["read"]
	var visibleSkills []skills.Skill
	if !isSwarmMonitorProfile(rec.AgentRole, rec.AgentProfile, rec.Skills) {
		visibleSkills = skillRegistry().listVisibleSkillsForSessionWithStore(store, eff.Mode, rec.Skills, rec.SessionKind)
	}

	mcpHardDenied := func(toolName string) bool {
		return hardDeniedToolReason(toolName, rec.SessionKind, rec.AgentRole, rec.AgentProfile, rec.Depth, isReadOnlySubagent(rec), rec.Skills) != ""
	}
	mcpAllowed := hasActiveMCP && !mcpHardDenied("call_mcp_tool") && effectiveMCPToolDecision(eff, "call_mcp_tool", true) != skills.PolicyDeny
	budgetServers := activeServers
	if !mcpAllowed {
		budgetServers = nil
	}

	budgetOut := ComputeCustomizationBudget(CustomizationBudgetInput{
		Servers:     budgetServers,
		Skills:      visibleSkills,
		Mode:        eff.Mode,
		HasReadTool: hasRead,
	})

	mcpSection := ""
	if mcpAllowed {
		mcpSection = budgetOut.MCPPromptSection
		host := newSessionMCPHost(mcpSup, pa, rec.CWD)
		mcpBrainDir := ""
		if canonicalSessionMode(eff.Mode) == "agentic" {
			mcpBrainDir = brainDir
		}
		effReg["call_mcp_tool"] = tools.NewCallMCPTool(host, mcpBrainDir, nil)
		hasResources := false
		for _, srv := range activeServers {
			if srv.HasResourcesCap {
				hasResources = true
				break
			}
		}
		if hasResources {
			if !mcpHardDenied("list_resources") && effectiveMCPToolDecision(eff, "list_resources", true) != skills.PolicyDeny {
				effReg["list_resources"] = tools.NewListMCPResourcesTool(host, mcpBrainDir)
			}
			if !mcpHardDenied("read_resource") && effectiveMCPToolDecision(eff, "read_resource", true) != skills.PolicyDeny {
				effReg["read_resource"] = tools.NewReadMCPResourceTool(host, mcpBrainDir)
			}
		}
		if !hasRead && !mcpHardDenied("mcp_tool_schema") && effectiveMCPToolDecision(eff, "mcp_tool_schema", true) != skills.PolicyDeny {
			effReg["mcp_tool_schema"] = tools.NewMCPToolSchemaTool(host)
		}
		for _, spec := range budgetOut.EagerTools {
			if mcpHardDenied(spec.WireName) || effectiveMCPToolDecision(eff, spec.WireName, true) == skills.PolicyDeny {
				continue
			}
			effReg[spec.WireName] = tools.NewEagerMCPTool(host, spec, mcpBrainDir, nil)
		}
	}

	if t, ok := effReg["use_skill"].(*tools.UseSkillTool); ok {
		effReg["use_skill"] = &tools.UseSkillTool{
			Host:    t.Host,
			Listing: budgetOut.SkillListing,
		}
	}

	swarmScratch := passiveSwarmScratchDir(rootDir, rec.ID, rec.SessionKind, rec.SwarmID, rec.Skills, &eff, nil)
	sysParts, _ := BuildSystemPromptParts(dcfg, rec.CWD, opt, brainDir, swarmScratch, rootDir, pa, mcpSection, rec.SessionGrants...)
	system := sysParts.Combined()
	toolSpecs := effReg.Specs()

	msgs := cloneMessages(rec.Messages)
	if rec.Compaction != nil && len(rec.Compaction.Blocks) > 0 {
		msgs = rec.Compaction.ProjectMessagesAt(msgs, rec.HotBaseMsgIdx)
	}
	if promptText != "" {
		meta := map[string]string{}
		markTurnPrompt(meta)
		userMsg := provider.Message{
			Role:    provider.RoleUser,
			Content: []provider.Content{provider.TextBlock{Text: promptText}},
			Time:    time.Now(),
			Meta:    meta,
		}
		msgs = append(msgs, userMsg)
	}
	msgs = injectSkillsPrefix(msgs, buildSkillPrefix(eff))

	cacheKey := rec.ID
	if id := strings.TrimSpace(rec.RootSessionID); id != "" {
		cacheKey = id
	} else if rec.SessionKind == SessionKindSwarmWorker && strings.TrimSpace(rec.SwarmID) != "" {
		cacheKey = strings.TrimSpace(rec.SwarmID)
	} else if id := strings.TrimSpace(rec.ParentSessionID); id != "" {
		cacheKey = id
	}

	req := provider.Request{
		Model:         modelName,
		System:        sysParts.Static,
		SystemDynamic: sysParts.Dynamic,
		Messages:      msgs,
		Tools:         toolSpecs,
		Reasoning:     rec.Options.Effort,
		MaxTokens:     maxOutputTokens(modelInfo),
		SessionID:     rec.ID,
		CacheKey:      cacheKey,
	}

	_, rawBody, err := provider.BuildWireRequest(client, req)
	if err != nil {
		return nil, fmt.Errorf("failed to build wire request: %w", err)
	}

	const debugBase64OmitThreshold = 4096

	endpoint := strings.TrimRight(apiBase, "/") + "/messages"
	return &SessionDebugPayload{
		TurnIndex:  rec.TurnSeq + 1,
		Step:       0,
		Endpoint:   endpoint,
		Model:      modelName,
		System:     system,
		Reasoning:  rec.Options.Effort,
		MaxTokens:  maxOutputTokens(modelInfo),
		SessionID:  rec.ID,
		Tools:      toolSpecs,
		Messages:   scrubDebugMessages(msgs, debugBase64OmitThreshold),
		RawPayload: scrubDebugJSONBase64(rawBody, debugBase64OmitThreshold),
		Timestamp:  time.Now().UnixMilli(),
	}, nil
}

const defaultDebugBase64Threshold = 4096

// scrubDebugJSONBase64 returns a cloned JSON payload with any `"data":"..."` string
// value exceeding maxChars replaced by `"[base64 omitted: <N> chars]"`.
// Preserves exact JSON structure, key order, and whitespace without mutating raw.
func scrubDebugJSONBase64(raw []byte, maxChars int) json.RawMessage {
	if maxChars <= 0 {
		maxChars = defaultDebugBase64Threshold
	}
	if len(raw) <= maxChars || !bytes.Contains(raw, []byte(`"data"`)) {
		return json.RawMessage(bytes.Clone(raw))
	}

	var out bytes.Buffer
	out.Grow(min(len(raw), 64*1024))

	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			out.WriteByte(raw[i])
			i++
			continue
		}
		keyEnd, _ := scanJSONStringEnd(raw, i)
		if keyEnd < 0 {
			out.Write(raw[i:])
			break
		}
		isDataKey := bytes.Equal(raw[i+1:keyEnd], []byte("data"))
		if !isDataKey {
			out.Write(raw[i : keyEnd+1])
			i = keyEnd + 1
			continue
		}

		colon := skipJSONSpace(raw, keyEnd+1)
		if colon >= len(raw) || raw[colon] != ':' {
			out.Write(raw[i : keyEnd+1])
			i = keyEnd + 1
			continue
		}

		valStart := skipJSONSpace(raw, colon+1)
		if valStart >= len(raw) || raw[valStart] != '"' {
			out.Write(raw[i : colon+1])
			i = colon + 1
			continue
		}

		valEnd, charCount := scanJSONStringEnd(raw, valStart)
		if valEnd < 0 {
			out.Write(raw[i:])
			break
		}
		if charCount > maxChars {
			out.Write(raw[i:valStart])
			fmt.Fprintf(&out, `"[base64 omitted: %d chars]"`, charCount)
		} else {
			out.Write(raw[i : valEnd+1])
		}
		i = valEnd + 1
	}

	return json.RawMessage(out.Bytes())
}

func skipJSONSpace(b []byte, idx int) int {
	for idx < len(b) {
		switch b[idx] {
		case ' ', '\t', '\r', '\n':
			idx++
		default:
			return idx
		}
	}
	return idx
}

func scanJSONStringEnd(b []byte, openQuote int) (int, int) {
	chars := 0
	for i := openQuote + 1; i < len(b); {
		if b[i] == '\\' {
			if i+1 >= len(b) {
				return -1, chars
			}
			if b[i+1] == 'u' && i+5 < len(b) {
				i += 6
			} else {
				i += 2
			}
			chars++
			continue
		}
		if b[i] == '"' {
			return i, chars
		}
		i++
		chars++
	}
	return -1, chars
}

// scrubDebugMessages deep-copies messages that contain large inline ImageBlocks,
// dropping raw pixel bytes above maxChars base64 while retaining metadata so
// debug records and WS debug broadcasts do not duplicate multi-MB image buffers.
func scrubDebugMessages(msgs []provider.Message, maxChars int) []provider.Message {
	if maxChars <= 0 {
		maxChars = defaultDebugBase64Threshold
	}
	if len(msgs) == 0 {
		return nil
	}
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		if !messageHasLargeDebugImage(m, maxChars) {
			out[i] = m
			continue
		}
		cp := m
		cp.Content = make([]provider.Content, len(m.Content))
		for j, c := range m.Content {
			switch v := c.(type) {
			case provider.ImageBlock:
				if base64.StdEncoding.EncodedLen(len(v.Data)) > maxChars {
					v.Data = nil
				}
				cp.Content[j] = v
			case provider.ToolResultBlock:
				inner := make([]provider.Content, len(v.Content))
				for k, ic := range v.Content {
					if ib, ok := ic.(provider.ImageBlock); ok && base64.StdEncoding.EncodedLen(len(ib.Data)) > maxChars {
						ib.Data = nil
						inner[k] = ib
					} else {
						inner[k] = ic
					}
				}
				v.Content = inner
				cp.Content[j] = v
			default:
				cp.Content[j] = c
			}
		}
		out[i] = cp
	}
	return out
}

func messageHasLargeDebugImage(m provider.Message, maxChars int) bool {
	for _, c := range m.Content {
		switch v := c.(type) {
		case provider.ImageBlock:
			if base64.StdEncoding.EncodedLen(len(v.Data)) > maxChars {
				return true
			}
		case provider.ToolResultBlock:
			for _, ic := range v.Content {
				if ib, ok := ic.(provider.ImageBlock); ok && base64.StdEncoding.EncodedLen(len(ib.Data)) > maxChars {
					return true
				}
			}
		}
	}
	return false
}
