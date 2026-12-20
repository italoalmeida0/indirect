package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

// loadFullSessionMessages reads the complete transcript for sessionID,
// combining any cold V2 archived turns on disk with hot in-memory actor
// messages (when active) or loading the full session from disk (when idle/passivated).
func loadFullSessionMessages(dataDir string, sessions *sessionSupervisor, sessionID string) ([]provider.Message, *SessionRecord, error) {
	if !validSessionID(sessionID) {
		return nil, nil, fmt.Errorf("invalid session id %q", sessionID)
	}
	if sessions != nil && sessions.isDeleted(sessionID) {
		return nil, nil, fmt.Errorf("session %s has been deleted", sessionID)
	}
	st := newDiskStore(dataDir)
	if sessions != nil {
		res := sessions.route(sessionID, true)
		if res.Error == "" {
			rr := make(chan any, 1)
			select {
			case res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}:
			case <-time.After(replyTimeout):
				return nil, nil, fmt.Errorf("session %s busy", sessionID)
			}
			select {
			case r := <-rr:
				if rd, ok := r.(readResult); ok && rd.Error == "" {
					if rec, ok := rd.Payload.(*SessionRecord); ok && rec != nil {
						msgs := rec.Messages
						if rec.HotBaseMsgIdx > 0 {
							full, err := st.loadSession(sessionID)
							if err != nil {
								return nil, nil, fmt.Errorf("load archived transcript prefix for %s: %w", sessionID, err)
							}
							if full == nil || rec.HotBaseMsgIdx > len(full.Messages) {
								return nil, nil, fmt.Errorf("archived transcript prefix for %s is incomplete (need %d messages)", sessionID, rec.HotBaseMsgIdx)
							}
							merged := make([]provider.Message, 0, rec.HotBaseMsgIdx+len(msgs))
							merged = append(merged, full.Messages[:rec.HotBaseMsgIdx]...)
							merged = append(merged, msgs...)
							msgs = merged
						}
						return msgs, rec, nil
					}
				}
			case <-time.After(replyTimeout):
				return nil, nil, fmt.Errorf("session %s busy", sessionID)
			}
		} else if sessions.isDeleted(sessionID) {
			return nil, nil, fmt.Errorf("session %s has been deleted", sessionID)
		}
	}
	rec, err := st.loadSession(sessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("load session %s: %w", sessionID, err)
	}
	return rec.Messages, rec, nil
}

// formatSessionTranscript renders an untruncated, structured transcript of a
// child subagent or swarm worker session for parent/coordinator inspection.
// Optional offset (0-based) and limit (>0) slice the message window; omitting
// limit returns every message from offset to the end.
func formatSessionTranscript(label, sessionID, status string, msgs []provider.Message, offset, limit int) string {
	total := len(msgs)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := total
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}

	// Map tool call IDs -> tool names across all messages so tool results display cleanly.
	callNames := make(map[string]string)
	for _, m := range msgs {
		if m.Role != provider.RoleAssistant {
			continue
		}
		for _, c := range m.Content {
			if tc, ok := c.(provider.ToolCallBlock); ok && tc.ID != "" {
				callNames[tc.ID] = tc.Name
			}
		}
	}

	var b strings.Builder
	if total == 0 {
		fmt.Fprintf(&b, "=== Transcript: %s (sessionId=%s, status=%s, 0 messages) ===\n(no messages recorded yet)\n", label, sessionID, status)
		return b.String()
	}
	if offset >= end {
		fmt.Fprintf(&b, "=== Transcript: %s (sessionId=%s, status=%s, total=%d messages) ===\n(no messages in requested range offset=%d limit=%d)\n", label, sessionID, status, total, offset, limit)
		return b.String()
	}
	fmt.Fprintf(&b, "=== Transcript: %s (sessionId=%s, status=%s, messages #%d..#%d of %d) ===\n", label, sessionID, status, offset, end-1, total)

	for idx := offset; idx < end; idx++ {
		m := msgs[idx]
		if m.Meta != nil && (m.Meta["model_switch"] == "true" || m.Meta["hidden"] == "true" || m.Meta["compaction"] == "true") {
			continue
		}
		var bodyParts []string
		switch m.Role {
		case provider.RoleUser:
			for _, c := range m.Content {
				switch blk := c.(type) {
				case provider.TextBlock:
					if t := strings.TrimSpace(blk.Text); t != "" {
						bodyParts = append(bodyParts, t)
					}
				case provider.ImageBlock:
					bodyParts = append(bodyParts, "[image attachment]")
				}
			}

		case provider.RoleAssistant:
			for _, c := range m.Content {
				switch blk := c.(type) {
				case provider.TextBlock:
					if t := strings.TrimSpace(blk.Text); t != "" {
						bodyParts = append(bodyParts, t)
					}
				case provider.ToolCallBlock:
					switch blk.Name {
					case messageUserToolName:
						if msgText := extractJSONStringArg(blk.Arguments, "message"); msgText != "" {
							bodyParts = append(bodyParts, "[message_user]\n"+msgText)
						}
					case completionToolName:
						if msgText := extractJSONStringArg(blk.Arguments, "final_message_to_user"); msgText != "" {
							bodyParts = append(bodyParts, "[finish_entire_request]\n"+msgText)
						}
					case "checkpoint":
						if msgText := extractJSONStringArg(blk.Arguments, "status"); msgText != "" {
							bodyParts = append(bodyParts, "[checkpoint]\n"+msgText)
						}
					default:
						argsText := strings.TrimSpace(string(blk.Arguments))
						if argsText == "" {
							argsText = "{}"
						}
						bodyParts = append(bodyParts, fmt.Sprintf("[tool_call %s] %s", blk.Name, argsText))
					}
				}
			}

		case provider.RoleTool:
			for _, c := range m.Content {
				switch blk := c.(type) {
				case provider.ToolResultBlock:
					toolName := callNames[blk.CallID]
					if (toolName == messageUserToolName || toolName == completionToolName || toolName == "checkpoint") && !blk.IsError {
						continue
					}
					var resParts []string
					for _, rc := range blk.Content {
						switch rblk := rc.(type) {
						case provider.TextBlock:
							if t := strings.TrimSpace(rblk.Text); t != "" {
								resParts = append(resParts, t)
							}
						case provider.ImageBlock:
							resParts = append(resParts, "[image]")
						}
					}
					header := "[tool_result"
					if toolName != "" {
						header += " " + toolName
					}
					if blk.IsError {
						header += " ERROR"
					}
					header += "]"
					if len(resParts) > 0 {
						bodyParts = append(bodyParts, header+"\n"+strings.Join(resParts, "\n"))
					} else {
						bodyParts = append(bodyParts, header)
					}
				case provider.TextBlock:
					if t := strings.TrimSpace(blk.Text); t != "" {
						bodyParts = append(bodyParts, t)
					}
				}
			}
		}
		if len(bodyParts) == 0 {
			continue
		}
		if m.TurnIndex > 0 {
			fmt.Fprintf(&b, "\n[msg #%d | turn %d | %s]\n", idx, m.TurnIndex, m.Role)
		} else {
			fmt.Fprintf(&b, "\n[msg #%d | %s]\n", idx, m.Role)
		}
		b.WriteString(strings.Join(bodyParts, "\n\n"))
		b.WriteString("\n")
	}
	if end < total {
		fmt.Fprintf(&b, "\n(%d more messages available; pass offset=%d to continue reading)\n", total-end, end)
	}
	return b.String()
}

func extractJSONStringArg(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
