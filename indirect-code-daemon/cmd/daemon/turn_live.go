package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

// liveBlock is a transient replay of only the current assistant response.
// Completed messages live in SessionRecord; these deltas never become
// mirrored data. Arguments are strings because streaming tool JSON can
// still be incomplete.
type liveBlock struct {
	Text      string `json:"text,omitempty"`
	Summary   string `json:"summary,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type liveAssistant struct {
	ID        string      `json:"id"`
	TurnIndex int         `json:"turnIndex"`
	Streaming bool        `json:"streaming"`
	Role      string      `json:"role"`
	Content   []liveBlock `json:"content"`
}

// liveTracker tracks worker activity metadata. Transcript text is projected
// by the actor together with its ordered transport cursor.
type liveTracker struct {
	toolStarts        map[string]int64
	toolProgress      map[string]string
	thinkingStartedAt int64
	dirty             bool // overlay changed since last snapshot (V2-004)
}

// liveSnapshot is the compact client-restore overlay for a streaming turn
// (V2-004): enough to rebuild the live UI after a reconnect without
// replaying deltas. Transient — never persisted.
type liveSnapshot struct {
	ToolStarts        map[string]int64  `json:"toolStarts,omitempty"`
	ToolProgress      map[string]string `json:"toolProgress,omitempty"`
	ThinkingStartedAt int64             `json:"thinkingStartedAt,omitempty"`
}

// snapshot copies the overlay when it changed since the last call.
func (t *liveTracker) snapshot() *liveSnapshot {
	if !t.dirty {
		return nil
	}
	t.dirty = false
	s := &liveSnapshot{ThinkingStartedAt: t.thinkingStartedAt}
	if len(t.toolStarts) > 0 {
		s.ToolStarts = make(map[string]int64, len(t.toolStarts))
		for k, v := range t.toolStarts {
			s.ToolStarts[k] = v
		}
	}
	if len(t.toolProgress) > 0 {
		s.ToolProgress = make(map[string]string, len(t.toolProgress))
		for k, v := range t.toolProgress {
			s.ToolProgress[k] = v
		}
	}
	return s
}

func (t *liveTracker) track(event core.AgentEvent) {
	if _, ok := event.(core.EvAssistantStart); ok {
		t.thinkingStartedAt = 0
		t.dirty = true
		return
	}
	switch e := event.(type) {
	case core.EvToolExecutionStart:
		t.thinkingStartedAt = 0
		if t.toolStarts == nil {
			t.toolStarts = map[string]int64{}
		}
		t.toolStarts[e.ID] = e.StartedAt
		t.dirty = true
	case core.EvReasoningDelta:
		if t.thinkingStartedAt == 0 {
			t.thinkingStartedAt = time.Now().UnixMilli()
			t.dirty = true
		}
	case core.EvTextDelta, core.EvTextDiscarded, core.EvToolUseStart, core.EvToolCall, core.EvAssistantMessage, core.EvTurnEnd, core.EvRetry:
		if t.thinkingStartedAt != 0 {
			t.thinkingStartedAt = 0
			t.dirty = true
		}
	case core.EvToolProgress:
		if e.ID == "" {
			break
		}
		if t.toolProgress == nil {
			t.toolProgress = map[string]string{}
		}
		text := t.toolProgress[e.ID] + e.Text
		if len(text) > 64*1024 {
			text = text[len(text)-64*1024:]
		}
		t.toolProgress[e.ID] = text
		t.dirty = true
	case core.EvToolResult:
		delete(t.toolProgress, e.ID)
		delete(t.toolStarts, e.ID)
		t.dirty = true
	}
}

// assistantTextSilenced keeps legacy transcripts (saved before ingress
// suppression) display-compatible. New assistant messages are already clean
// before persistence and live emission in core.Agent.
func assistantTextSilenced(mode string) bool {
	return normalizedOptions(SessionOptions{Mode: mode}).Mode != "talk"
}

// stripAssistantText returns a copy of msg with every TextBlock removed.
// Tool calls, tool results and reasoning are preserved in order, and the
// message itself is kept even when empty so transcript indices keep
// mapping 1:1 to the raw daemon transcript (srcIdx bookkeeping).
func stripAssistantText(msg provider.Message) provider.Message {
	clean := make([]provider.Content, 0, len(msg.Content))
	for _, c := range msg.Content {
		if _, ok := c.(provider.TextBlock); !ok {
			clean = append(clean, c)
		}
	}
	msg.Content = clean
	return msg
}

func sanitizeImageBlockForFrontend(ib provider.ImageBlock) provider.ImageBlock {
	if ib.MimeType == "" && ib.MediaType != "" {
		ib.MimeType = ib.MediaType
	}
	if ib.BlobSHA256 != "" {
		if ib.ByteLen == 0 && len(ib.Data) > 0 {
			ib.ByteLen = len(ib.Data)
		}
		ib.Data = nil
	}
	return ib
}

// sanitizeMessagesForFrontend strips daemon-internal content (tool result
// line-prefix notices), resolves legacy user_text meta and — for workspace
// modes — removes free assistant text (Silent Execution Protocol). Same
// behavior as v1 otherwise; pure function, no actor state.
func sanitizeMessagesForFrontend(mode string, msgs []provider.Message, attachments ...[]AttachmentRef) []provider.Message {
	if len(msgs) == 0 {
		return msgs
	}
	silent := assistantTextSilenced(mode)
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		if silent && m.Role == provider.RoleAssistant {
			m = stripAssistantText(m)
		}
		if _, modern := m.Meta["user_text"]; m.Role == provider.RoleUser && !modern && len(attachments) > 0 {
			if ids := messageAttachmentIDs(m, attachments[0]); len(ids) > 0 {
				meta := attachmentMessageMeta(messageUserText(m), ids, attachments[0])
				for k, v := range m.Meta {
					meta[k] = v
				}
				m.Meta = meta
			}
		}
		if text, ok := m.Meta["user_text"]; m.Role == provider.RoleUser && ok {
			m.Content = []provider.Content{provider.TextBlock{Text: text}}
		}
		if m.Role != provider.RoleTool {
			needsCopy := false
			for _, c := range m.Content {
				if ib, ok := c.(provider.ImageBlock); ok && ((ib.BlobSHA256 != "" && len(ib.Data) > 0) || (ib.MimeType == "" && ib.MediaType != "")) {
					needsCopy = true
					break
				}
			}
			if needsCopy {
				cpBlocks := make([]provider.Content, len(m.Content))
				for j, c := range m.Content {
					if ib, ok := c.(provider.ImageBlock); ok {
						cpBlocks[j] = sanitizeImageBlockForFrontend(ib)
					} else {
						cpBlocks[j] = c
					}
				}
				m.Content = cpBlocks
			}
			out[i] = m
			continue
		}
		newBlocks := make([]provider.Content, len(m.Content))
		for j, c := range m.Content {
			tr, ok := c.(provider.ToolResultBlock)
			if !ok {
				newBlocks[j] = c
				continue
			}
			innerContent := make([]provider.Content, 0, len(tr.Content))
			for _, inner := range tr.Content {
				if tb, ok := inner.(provider.TextBlock); ok {
					cleaned := strings.ReplaceAll(tb.Text, tools.LinePrefixNotice, "")
					innerContent = append(innerContent, provider.TextBlock{
						Text:             cleaned,
						ThoughtSignature: tb.ThoughtSignature,
					})
				} else if ib, isImg := inner.(provider.ImageBlock); isImg {
					// Emit CAS reference metadata (blobSha256, byteLen, width, height)
					// while omitting inline binary Data over WS.
					if ib.BlobSHA256 != "" {
						innerContent = append(innerContent, sanitizeImageBlockForFrontend(ib))
					}
				} else {
					innerContent = append(innerContent, inner)
				}
			}
			tr.Content = innerContent
			tr.Details = stripTransientToolDetails(tr.Details)
			newBlocks[j] = tr
		}
		mCopy := m
		mCopy.Content = newBlocks
		out[i] = mCopy
	}
	return out
}

// stripTransientToolDetails removes live-only base64 thumbnails (preview_data_url)
// from persisted WAL/session records and frontend snapshot payloads while keeping
// compact structured metadata intact.
func stripTransientToolDetails(details any) any {
	switch d := details.(type) {
	case nil:
		return nil
	case map[string]any:
		if _, has := d["preview_data_url"]; !has {
			return details
		}
		cp := make(map[string]any, len(d)-1)
		for k, v := range d {
			if k != "preview_data_url" {
				cp[k] = v
			}
		}
		if len(cp) == 0 {
			return nil
		}
		return cp
	case json.RawMessage:
		if !bytes.Contains(d, []byte("preview_data_url")) {
			return details
		}
		var m map[string]any
		if err := json.Unmarshal(d, &m); err != nil {
			return details
		}
		delete(m, "preview_data_url")
		if len(m) == 0 {
			return nil
		}
		out, err := json.Marshal(m)
		if err != nil {
			return details
		}
		return json.RawMessage(out)
	default:
		return details
	}
}

// stripTransientMessageDetails returns a shallow copy of m with transient
// tool-result preview thumbnails removed before disk/WAL serialization.
// Provider ImageBlocks inside ToolResultBlock.Content remain intact on disk
// for LLM context and crash recovery.
func stripTransientMessageDetails(m provider.Message) provider.Message {
	if m.Role != provider.RoleTool || len(m.Content) == 0 {
		return m
	}
	changed := false
	for _, c := range m.Content {
		if tr, ok := c.(provider.ToolResultBlock); ok && tr.Details != nil {
			if stripped := stripTransientToolDetails(tr.Details); !detailsUnchanged(tr.Details, stripped) {
				changed = true
				break
			}
		}
	}
	if !changed {
		return m
	}
	cp := m
	blocks := make([]provider.Content, len(m.Content))
	for i, c := range m.Content {
		if tr, ok := c.(provider.ToolResultBlock); ok && tr.Details != nil {
			tr.Details = stripTransientToolDetails(tr.Details)
			blocks[i] = tr
		} else {
			blocks[i] = c
		}
	}
	cp.Content = blocks
	return cp
}

func detailsUnchanged(before, after any) bool {
	if before == nil && after == nil {
		return true
	}
	if (before == nil) != (after == nil) {
		return false
	}
	switch b := before.(type) {
	case map[string]any:
		a, ok := after.(map[string]any)
		return ok && len(a) == len(b)
	case json.RawMessage:
		a, ok := after.(json.RawMessage)
		return ok && bytes.Equal(a, b)
	default:
		return true
	}
}

// compactionWirePayload projects core.CompactionState for browser WebSocket
// snapshots, replacing full ImageDigests OCR strings and EvictedImages maps
// with compact integer counts so session snapshots never ship hundreds of KBs
// of cached digest text over the relay.
type compactionWirePayload struct {
	PreviousSummary   string            `json:"previousSummary,omitempty"`
	ReadFiles         []string          `json:"readFiles,omitempty"`
	ModifiedFiles     []string          `json:"modifiedFiles,omitempty"`
	FirstKeptEntryID  string            `json:"firstKeptEntryId,omitempty"`
	Count             int               `json:"count,omitempty"`
	KeepFrom          int               `json:"keepFrom,omitempty"`
	Usage             *provider.Usage   `json:"usage,omitempty"`
	Blocks            []core.FoldBlock  `json:"blocks,omitempty"`
	NextBlockSeq      int               `json:"nextBlockSeq,omitempty"`
	PrunedBefore      int               `json:"prunedBefore,omitempty"`
	PinnedInitialGoal string            `json:"pinnedInitialGoal,omitempty"`
	ImageDigestCount  int               `json:"imageDigestCount,omitempty"`
	EvictedImageCount int               `json:"evictedImageCount,omitempty"`
	LearnedMaxImages  *int              `json:"learnedMaxImages,omitempty"`
}

func compactionPayload(cs *core.CompactionState) any {
	if cs == nil {
		return nil
	}
	evictedCount := 0
	for _, v := range cs.EvictedImages {
		if v {
			evictedCount++
		}
	}
	return &compactionWirePayload{
		PreviousSummary:   cs.PreviousSummary,
		ReadFiles:         cs.ReadFiles,
		ModifiedFiles:     cs.ModifiedFiles,
		FirstKeptEntryID:  cs.FirstKeptEntryID,
		Count:             cs.Count,
		KeepFrom:          cs.KeepFrom,
		Usage:             cs.Usage,
		Blocks:            cs.Blocks,
		NextBlockSeq:      cs.NextBlockSeq,
		PrunedBefore:      cs.PrunedBefore,
		PinnedInitialGoal: cs.PinnedInitialGoal,
		ImageDigestCount:  len(cs.ImageDigests),
		EvictedImageCount: evictedCount,
		LearnedMaxImages:  cs.LearnedMaxImages,
	}
}

func sanitizeModeForRecord(rec *SessionRecord) string {
	if isChildSession(rec) {
		return "talk"
	}
	if rec == nil {
		return ""
	}
	return rec.Options.Mode
}

// sessionPayloadMeta serializes only session-level metadata for the web client,
// NEVER cloning or sanitizing full rec.Messages / rec.FileBalloons.
func sessionPayloadMeta(rec *SessionRecord) map[string]any {
	out := map[string]any{
		"id": rec.ID, "cwd": rec.CWD, "title": rec.Title, "model": rec.Model, "status": rec.Status,
		"jailed": effectiveSessionJailed(rec.Options.Access, rec.Jailed),
		"pinned": rec.Pinned, "usage": rec.Usage, "context": rec.Context, "options": normalizedOptionsWithJail(rec.Options, rec.Jailed),
		"turn": rec.Turn, "todos": rec.Todos, "todosOpen": rec.TodosOpen,
		"workspace": inspectWorkspace(rec.CWD),
		"createdAt": rec.CreatedAt, "updatedAt": rec.UpdatedAt,
		"attachments": rec.Attachments,
		"queue":       queuePayload(rec.Queue),
		"compaction":  compactionPayload(rec.Compaction),
		"turnSeq":     rec.TurnSeq,
		"bgTasks":     bgTaskPayloads(rec.BgTasks),
		// Widget METADATA only: sources are fetched on demand (get_widget).
		"widgets": widgetPayloads(rec.Widgets),
		// Skill selection (priority/active/usable per skill name) and the
		// resolved approval mode: "yolo" hides the YOLO/ASK selector in the
		// UI (always yolo), "ask" shows it (spec 4.2).
		"skills":        skillsPayload(rec.Skills),
		"sessionGrants": sessionGrantsPayload(rec.SessionGrants),
		"approvalMode":  skillsApprovalMode(rec),
		"attentionSeq":  rec.AttentionSeq,
		"seenSeq":       rec.SeenSeq,
		"attentionKind": rec.AttentionKind,
	}
	if isChildSession(rec) || isHarnessAssistantRecord(rec) || isAppBuilderRecord(rec) {
		out["kind"] = rec.SessionKind
		out["sessionKind"] = rec.SessionKind
	}
	if rec.AppID != "" {
		out["appId"] = rec.AppID
	}
	if rec.ParentSessionID != "" {
		out["parentSessionId"] = rec.ParentSessionID
	}
	if rec.RootSessionID != "" {
		out["rootSessionId"] = rec.RootSessionID
	}
	if rec.SwarmID != "" {
		out["swarmId"] = rec.SwarmID
	}
	if rec.AgentName != "" {
		out["agentName"] = rec.AgentName
	}
	if rec.AgentRole != "" {
		out["agentRole"] = rec.AgentRole
	}
	if rec.AgentProfile != "" {
		out["agentProfile"] = rec.AgentProfile
	}
	if rec.WorkspaceMode != "" {
		out["workspaceMode"] = rec.WorkspaceMode
	}
	if rec.SourceCWD != "" {
		out["sourceCwd"] = rec.SourceCWD
	}
	if rec.BaseRevision != "" {
		out["baseRevision"] = rec.BaseRevision
	}
	if rec.Depth > 0 {
		out["depth"] = rec.Depth
	}
	if rec.SubagentKilled {
		out["subagentKilled"] = true
	}
	if rec.Goal != nil {
		out["goal"] = rec.Goal.Clone()
	}
	return out
}

// sessionPayloadWithBlock attaches a single historyBlock window to sessionPayloadMeta.
func sessionPayloadWithBlock(rec *SessionRecord, block historyBlock) map[string]any {
	p := sessionPayloadMeta(rec)
	p["messages"] = sanitizeMessagesForFrontend(sanitizeModeForRecord(rec), block.Messages, rec.Attachments)
	p["fileBalloons"] = fileBalloonPayloads(block.Balloons)
	p["history"] = historyCursorMap(block)
	return p
}

// sessionPayload serializes a full record for callers/tests inspecting full state.
func sessionPayload(rec *SessionRecord) map[string]any {
	p := sessionPayloadMeta(rec)
	p["messages"] = sanitizeMessagesForFrontend(sanitizeModeForRecord(rec), rec.Messages, rec.Attachments)
	p["fileBalloons"] = fileBalloonPayloads(rec.FileBalloons)
	return p
}

func sessionGrantsPayload(in []tools.PermissionRule) []tools.PermissionRule {
	if len(in) == 0 {
		return []tools.PermissionRule{}
	}
	return append([]tools.PermissionRule(nil), in...)
}

// skillsApprovalMode resolves the session's effective approval display for
// the UI ("ask" | "yolo"): the main skill's approvalMode. When
// it is "yolo", every resolved "ask" auto-approves (the main skill bypasses the
// user's ask rules), so the YOLO/ASK selector is hidden. "ask" (default,
// including no skills) shows the selector.
func skillsApprovalMode(rec *SessionRecord) string {
	if isChildSession(rec) || isHarnessAssistantRecord(rec) || isAppBuilderRecord(rec) {
		eff, err := skillRegistry().resolveSessionWithOpts(rec.Skills, rec.Options.Mode, skills.ResolveOptions{AllowInternalNever: true})
		if err == nil && eff.AskAutoApprove {
			return "yolo"
		}
		return "ask"
	}
	return skillsApprovalModeFor(rec.Skills, rec.Options.Mode)
}

// skillsApprovalModeFor is the map/mode form of skillsApprovalMode: the
// mirror summary is built from a meta line (no full record), so it resolves
// the same display mode from the persisted skill map and session mode.
func skillsApprovalModeFor(sessionSkills map[string]skills.SessionSkill, mode string) string {
	eff, err := skillRegistry().resolveSession(sessionSkills, mode)
	if err == nil && eff.AskAutoApprove {
		return "yolo"
	}
	return "ask"
}

// skillsPayload serializes the session skill selection for the web client
// (complete snapshot: priority/active/usable plus the daemon-owned turn
// markers, so the UI can show once/delivered state).
func skillsPayload(in map[string]skills.SessionSkill) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for name, st := range in {
		out[name] = map[string]any{
			"priority": st.Priority, "active": st.Active, "usable": st.Usable,
			"once": st.Once, "inContext": st.InContext, "byAI": st.ByAI,
		}
	}
	return out
}

// bgTaskPayloads serializes session-global bg tasks for the web client.
// Content ships trimmed (last 20KB) — the full tail pages via bg_check.
func bgTaskPayloads(tasks []BgTask) []map[string]any {
	out := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		content := t.Content
		if len(content) > 20*1024 {
			content = content[len(content)-20*1024:]
			// The byte cut can split a multibyte rune: realign to a rune
			// boundary before shipping, or the client receives invalid UTF-8.
			for len(content) > 0 && !utf8.RuneStart(content[0]) {
				content = content[1:]
			}
			if i := indexByte(content, '\n'); i >= 0 {
				content = content[i+1:]
			}
		}
		item := map[string]any{
			"id": t.ID, "kind": t.Kind, "label": t.Label, "status": t.Status,
			"startedAt": t.StartedAt, "endedAt": t.EndedAt, "exitCode": t.ExitCode,
			"content": content, "totalLines": t.TotalLines, "droppedLines": t.DroppedLines,
			"totalBytes": t.TotalBytes, "seq": t.Seq,
			"contentFrom": t.TotalLines - int64(countLines(content)) + 1,
		}
		if t.Command != "" {
			item["command"] = t.Command
		}
		out = append(out, item)
	}
	return out
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

// sessionPayloadPaged builds the gradual-loading session payload directly
// from sessionPayloadMeta + the requested window slice, NEVER cloning or
// sanitizing full rec.Messages / rec.FileBalloons.
func sessionPayloadPaged(rec *SessionRecord, beforeTurn int) map[string]any {
	block := sliceHistoryBlockForRecord(rec, beforeTurn)
	return sessionPayloadWithBlock(rec, block)
}

// messageAttachment is the wire shape for attachment references in message meta.
type messageAttachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

func attachmentMessageMeta(text string, ids []string, attachments []AttachmentRef) map[string]string {
	refs := []messageAttachment{}
	for _, id := range ids {
		for _, a := range attachments {
			if a.ID == id {
				refs = append(refs, messageAttachment{a.ID, a.Name, a.Mime, a.Size})
				break
			}
		}
	}
	data, _ := json.Marshal(refs)
	return map[string]string{"user_text": text, "attachments": string(data)}
}

func messageUserText(msg provider.Message) string {
	if text, ok := msg.Meta["user_text"]; ok {
		return text
	}
	parts := []string{}
	for _, c := range msg.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			parts = append(parts, tb.Text)
		}
	}
	text := core.StripLeadingSystemPrompt(strings.Join(parts, "\n"))
	for _, marker := range []string{"\n\n[Attached file:", "\n\n[Attached image:", "\n\n[Attached binary file:"} {
		if i := strings.Index(text, marker); i >= 0 {
			text = text[:i]
		}
	}
	return text
}

func messageAttachmentIDs(msg provider.Message, attachments []AttachmentRef) []string {
	if raw, ok := msg.Meta["attachments"]; ok {
		var refs []messageAttachment
		if json.Unmarshal([]byte(raw), &refs) == nil {
			ids := []string{}
			for _, ref := range refs {
				ids = append(ids, ref.ID)
			}
			return ids
		}
	}
	ids := []string{}
	for _, a := range attachments {
		matched := false
		for _, c := range msg.Content {
			switch b := c.(type) {
			case provider.TextBlock:
				if a.Path != "" && strings.Contains(b.Text, a.Path) {
					matched = true
				}
				for _, marker := range []string{"[Attached file: " + a.Name + "]", "[Attached file: " + a.Name + " (", "[Attached binary file: " + a.Name + " ("} {
					if strings.Contains(b.Text, marker) {
						matched = true
					}
				}
			case provider.ImageBlock:
				if data, err := os.ReadFile(a.Path); err == nil {
					if len(b.Data) > 0 && bytes.Equal(data, b.Data) {
						matched = true
					} else {
						ref := b.BlobSHA256
						if ref == "" {
							ref = b.SHA256
						}
						if ref != "" {
							sum := sha256.Sum256(data)
							if hex.EncodeToString(sum[:]) == ref {
								matched = true
							}
						}
					}
				}
				if a.Name != "" && b.SourcePath == a.Name {
					matched = true
				}
			}
		}
		if matched {
			ids = append(ids, a.ID)
		}
	}
	return ids
}
