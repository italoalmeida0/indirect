package main

import (
	"encoding/json"
	"regexp"
	"strings"

	"indirect/indirect-code-daemon/packages/provider"
)

var (
	replyAskFencedRe       = regexp.MustCompile("(?s)```[^\\n]*\\n.*?```|~~~[^\\n]*\\n.*?~~~")
	replyAskDetailsRe      = regexp.MustCompile(`(?is)<details\b[^>]*>.*?</details>`)
	replyAskInlineCodeRe   = regexp.MustCompile("`[^`\\n]+`")
	replyAskMdLinkRe       = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	replyAskBareURLRe      = regexp.MustCompile(`https?://[^\s<>()]+`)
	replyAskDoubleQuoteRe  = regexp.MustCompile(`"[^"\n]*"|“[^”\n]*”`)
	replyAskSingleQuoteRe  = regexp.MustCompile(`(^|[\s(\[{])'([^'\n]+)'`)
	replyAskTrailingJunkRe = regexp.MustCompile(`[\s)"'\]*_\x60]+$`)
)

// extractReplyAsk implements the hardened coordinator question detector:
// strips code blocks, <details>, blockquotes, markdown tables, headings,
// inline code, markdown links, bare URLs, double-quoted strings, and '?'
// inside single-quoted spans (preserving contractions like "don't").
// Returns up to 200 runes ONLY when a genuine question (> 3 runes) ends in '?'.
func extractReplyAsk(text string) string {
	s := strings.TrimSpace(text)
	if s == "" || !strings.ContainsRune(s, '?') {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = replyAskFencedRe.ReplaceAllString(s, "\n")
	s = replyAskDetailsRe.ReplaceAllString(s, "\n")

	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		// Skip blockquotes, markdown table rows, and markdown headings.
		if strings.HasPrefix(t, ">") || strings.HasPrefix(t, "|") {
			continue
		}
		if isMarkdownHeadingLine(t) {
			continue
		}
		kept = append(kept, t)
	}
	if len(kept) == 0 {
		return ""
	}
	cleaned := strings.Join(kept, "\n")
	cleaned = replyAskInlineCodeRe.ReplaceAllString(cleaned, " ")
	cleaned = replyAskMdLinkRe.ReplaceAllString(cleaned, "$1")
	cleaned = replyAskBareURLRe.ReplaceAllString(cleaned, " ")
	cleaned = replyAskDoubleQuoteRe.ReplaceAllString(cleaned, " ")
	cleaned = replyAskSingleQuoteRe.ReplaceAllStringFunc(cleaned, func(match string) string {
		// Strip '?' inside single-quoted phrases while leaving contractions untouched.
		return strings.ReplaceAll(match, "?", "")
	})
	if !strings.ContainsRune(cleaned, '?') {
		return ""
	}

	// Scan lines in reverse to pick the final real question directed at the user.
	finalLines := strings.Split(cleaned, "\n")
	for i := len(finalLines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(finalLines[i])
		if !strings.ContainsRune(line, '?') {
			continue
		}
		// Split by sentence terminators while keeping '?' attached to questions.
		trimmed := replyAskTrailingJunkRe.ReplaceAllString(line, "")
		if !strings.HasSuffix(trimmed, "?") {
			// Check if an earlier sentence on the same line ended in '?'.
			qIdx := strings.LastIndex(line, "?")
			if qIdx < 0 {
				continue
			}
			// Only accept if nothing substantive follows the '?'.
			after := strings.TrimSpace(replyAskTrailingJunkRe.ReplaceAllString(line[qIdx+1:], ""))
			if after != "" {
				continue
			}
			trimmed = strings.TrimSpace(line[:qIdx+1])
		}
		// Extract the last sentence ending at trimmed's '?'.
		sentence := lastQuestionSentence(trimmed)
		sentence = strings.Join(strings.Fields(sentence), " ")
		runes := []rune(sentence)
		if len(runes) <= 3 || !strings.HasSuffix(sentence, "?") {
			continue
		}
		if len(runes) > 200 {
			sentence = strings.TrimSpace(string(runes[:199])) + "…"
		}
		return sentence
	}
	return ""
}

func isMarkdownHeadingLine(trimmed string) bool {
	hashes := 0
	for hashes < len(trimmed) && trimmed[hashes] == '#' {
		hashes++
	}
	return hashes >= 1 && hashes <= 6 && hashes < len(trimmed) && (trimmed[hashes] == ' ' || trimmed[hashes] == '\t')
}

func lastQuestionSentence(s string) string {
	// Walk backwards from before the trailing '?' to find sentence break (. or !).
	if len(s) <= 1 {
		return s
	}
	body := s[:len(s)-1]
	cut := -1
	for i := len(body) - 1; i >= 0; i-- {
		ch := body[i]
		if (ch == '.' || ch == '!' || ch == '\n') && i+1 < len(body) && body[i+1] == ' ' {
			cut = i + 2
			break
		}
	}
	if cut > 0 && cut < len(s) {
		return strings.TrimSpace(s[cut:])
	}
	// Strip leading list bullet ("- ", "* ", "1. ").
	out := strings.TrimSpace(s)
	out = strings.TrimLeft(out, "-*• \t")
	return strings.TrimSpace(out)
}

// extractCoordinatorFinalReply returns the user-facing final reply text from the
// coordinator's latest turn (either finish_entire_request.final_message_to_user
// or a plain no-tool assistant text message). Returns "" if the turn ended via
// swarm_wait (no message delivered to the user).
func extractCoordinatorFinalReply(rec *SessionRecord) string {
	if rec == nil || len(rec.Messages) == 0 {
		return ""
	}
	targetTurn := rec.TurnSeq
	for i := len(rec.Messages) - 1; i >= 0; i-- {
		msg := rec.Messages[i]
		if targetTurn > 0 && msg.TurnIndex > 0 && msg.TurnIndex < targetTurn {
			break
		}
		if msg.Role != provider.RoleAssistant {
			continue
		}
		hasToolCall := false
		var textParts []string
		for _, blk := range msg.Content {
			switch b := blk.(type) {
			case provider.ToolCallBlock:
				hasToolCall = true
				if b.Name == "swarm_wait" {
					return ""
				}
				if b.Name == completionToolName {
					var args struct {
						FinalMessageToUser string `json:"final_message_to_user"`
					}
					if json.Unmarshal(b.Arguments, &args) == nil && strings.TrimSpace(args.FinalMessageToUser) != "" {
						return strings.TrimSpace(args.FinalMessageToUser)
					}
				}
			case provider.TextBlock:
				if strings.TrimSpace(b.Text) != "" {
					textParts = append(textParts, b.Text)
				}
			}
		}
		if !hasToolCall && len(textParts) > 0 {
			return strings.TrimSpace(strings.Join(textParts, "\n"))
		}
		break
	}
	return ""
}
