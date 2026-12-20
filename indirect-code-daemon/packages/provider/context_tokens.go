package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	"github.com/italoalmeida0/btdby4"
	"golang.org/x/image/bmp"
	"golang.org/x/image/webp"
)

const (
	minImageTokenFloor     = 1600
	imageTileMarginTokens  = 1100
	maxImageByteBumpTokens = 4096
)

// EstimateImageTokens computes a conservative multi-provider token estimate for
// a single ImageBlock: max(1600, (w*h)/750 + 1100) plus a capped byte-size
// safety bump (base64Len/2048). Never returns 0 even on undecodable headers.
func EstimateImageTokens(b ImageBlock) int {
	w, h := b.Width, b.Height
	if (w <= 0 || h <= 0) && len(b.Data) > 0 {
		w, h = decodeImageDimensions(b.Data)
	}
	tile := minImageTokenFloor
	if w > 0 && h > 0 {
		if est := (w*h)/750 + imageTileMarginTokens; est > tile {
			tile = est
		}
	}
	rawLen := len(b.Data)
	if rawLen == 0 && b.ByteLen > 0 {
		rawLen = b.ByteLen
	}
	b64Len := base64.StdEncoding.EncodedLen(rawLen)
	byteBump := min(maxImageByteBumpTokens, b64Len/2048)
	return tile + byteBump
}

func decodeImageDimensions(data []byte) (int, int) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height
	}
	if cfg, err := webp.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height
	}
	if cfg, err := bmp.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height
	}
	return 0, 0
}

func messageWantedImageTokens(msg Message) int {
	total := 0
	for _, c := range msg.Content {
		switch v := c.(type) {
		case ImageBlock:
			total += EstimateImageTokens(v)
		case ToolResultBlock:
			for _, inner := range v.Content {
				if ib, ok := inner.(ImageBlock); ok {
					total += EstimateImageTokens(ib)
				}
			}
		}
	}
	return total
}

func totalWantedImageTokens(messages []Message) int {
	total := 0
	for _, m := range messages {
		total += messageWantedImageTokens(m)
	}
	return total
}

func buildAnthropicCountRequest(system string, tools []Tool, messages []Message) (btdby4.AnthropicRequest, []int) {
	req := btdby4.AnthropicRequest{}
	if system != "" {
		req.System = system
	}
	msgIdxMap := make([]int, 0, len(messages))
	for i, m := range messages {
		role, content := anthropicCountMessage(m)
		if content == nil {
			continue
		}
		req.Messages = append(req.Messages, btdby4.AnthropicMessage{Role: role, Content: content})
		msgIdxMap = append(msgIdxMap, i)
	}
	activated := activatedToolNames(messages)
	for _, t := range tools {
		if t.Deferred && !activated[t.Name] {
			continue
		}
		schema := t.Schema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		req.Tools = append(req.Tools, btdby4.AnthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}
	return req, msgIdxMap
}

func adjustRequestTotalForImageFloor(bd btdby4.Breakdown, messages []Message) int {
	if wantImg := totalWantedImageTokens(messages); wantImg > 0 {
		btdImg := bd.ImageTotal()
		if wantImg > btdImg {
			return bd.Total + (wantImg - btdImg)
		}
	}
	return bd.Total
}

// ContextTokens counts a provider-neutral request (system + tools +
// messages) as an Anthropic Messages payload with btdby4, the daemon's
// single ruler for context occupancy. Provider-reported usage numbers
// are metrics only (cost display, session stats) and never drive
// compaction, pruning, or budgeting decisions.
//
// The payload mirrors buildRequest's Anthropic serialization
// (buildAnthUserContent / buildAnthToolResultContent / assistant
// tool_use + redacted_thinking replay) so the count matches what
// actually rides the wire, including images, tool I/O, and replayed
// encrypted thinking. Returns the Total (content + small generic
// safety margin), which keeps proactive compaction conservative.
func ContextTokens(system string, tools []Tool, messages []Message) int {
	req, _ := buildAnthropicCountRequest(system, tools, messages)
	bd, err := btdby4.CountAnthropicRequest(req, btdby4.Options{})
	if err != nil {
		return totalWantedImageTokens(messages)
	}
	return adjustRequestTotalForImageFloor(bd, messages)
}

// ContextTokensByMessage counts like ContextTokens and also returns the
// per-message breakdown in strict 1:1 index alignment with messages
// (len(per) == len(messages); messages that serialize to nothing report 0).
// Uses a single CountAnthropicRequest pass via btdby4's ByMessage + ByMessageImages.
func ContextTokensByMessage(system string, tools []Tool, messages []Message) (int, []int) {
	if len(messages) == 0 {
		return ContextTokens(system, tools, nil), []int{}
	}
	req, msgIdxMap := buildAnthropicCountRequest(system, tools, messages)
	per := make([]int, len(messages))
	bd, err := btdby4.CountAnthropicRequest(req, btdby4.Options{})
	if err != nil {
		total := 0
		for i, m := range messages {
			w := messageWantedImageTokens(m)
			per[i] = w
			total += w
		}
		return total, per
	}
	total := adjustRequestTotalForImageFloor(bd, messages)
	for j, origIdx := range msgIdxMap {
		if j >= len(bd.ByMessage) {
			break
		}
		msgTok := bd.ByMessage[j]
		msgWantImg := messageWantedImageTokens(messages[origIdx])
		if msgWantImg > 0 {
			imgTok := 0
			if j < len(bd.ByMessageImages) {
				imgTok = bd.ByMessageImages[j]
			}
			textPart := max(0, msgTok-imgTok)
			per[origIdx] = textPart + max(imgTok, msgWantImg)
		} else {
			per[origIdx] = msgTok
		}
	}
	return total, per
}

// anthropicCountMessage serializes one provider-neutral message the same
// way buildRequest does for the Anthropic wire. Returns nil content for
// messages that serialize to nothing (blank text, server-only tool
// calls, transcript-only reasoning summaries).
func anthropicCountMessage(msg Message) (string, any) {
	switch msg.Role {
	case RoleUser:
		blocks := anthropicCountUserContent(msg.Content)
		if len(blocks) == 0 {
			return "", nil
		}
		return "user", blocks
	case RoleAssistant:
		var blocks []any
		var text string
		flush := func() {
			if text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
				text = ""
			}
		}
		for _, b := range msg.Content {
			switch v := b.(type) {
			case TextBlock:
				if v.Text == "" {
					continue
				}
				if text != "" {
					text += "\n"
				}
				text += v.Text
			case ToolCallBlock:
				if v.Server {
					continue
				}
				flush()
				args := v.Arguments
				if len(args) == 0 || !json.Valid(args) {
					args = json.RawMessage("{}")
				}
				blocks = append(blocks, map[string]any{
					"type": "tool_use", "id": v.ID, "name": v.Name, "input": args,
				})
				if v.ThoughtSignature != "" {
					// btdby4 auto-detects encrypted thinking payloads
					// anywhere in the payload (see doc.go).
					blocks = append(blocks, map[string]any{
						"type": "redacted_thinking", "data": v.ThoughtSignature,
					})
				}
			case ReasoningBlock:
				// Same rule as the wire: replayed encrypted blobs count,
				// bare summaries are transcript-only.
				if v.Encrypted != "" {
					flush()
					blocks = append(blocks, map[string]any{
						"type": "redacted_thinking", "data": v.Encrypted,
					})
				}
			}
		}
		flush()
		if len(blocks) == 0 {
			return "", nil
		}
		return "assistant", blocks
	case RoleTool:
		var blocks []any
		for _, b := range msg.Content {
			if tr, ok := b.(ToolResultBlock); ok {
				content := anthropicCountToolResultContent(tr.Content)
				block := map[string]any{"type": "tool_result", "tool_use_id": tr.CallID}
				if s, ok := content.(string); ok {
					block["content"] = s
				} else {
					block["content"] = content
				}
				if tr.IsError {
					block["is_error"] = true
				}
				blocks = append(blocks, block)
			}
		}
		if len(blocks) == 0 {
			return "", nil
		}
		return "user", blocks
	default:
		return "", nil
	}
}

func anthropicCountImageSource(v ImageBlock) map[string]any {
	if len(v.Data) == 0 && v.URL != "" {
		return map[string]any{"type": "url", "url": v.URL}
	}
	return map[string]any{
		"type": "base64", "media_type": v.MimeType,
		"data": v.Data,
	}
}

func anthropicCountUserContent(blocks []Content) []any {
	var out []any
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			out = append(out, map[string]any{"type": "text", "text": v.Text})
		case ImageBlock:
			out = append(out, map[string]any{
				"type":   "image",
				"source": anthropicCountImageSource(v),
			})
		}
		// btdby4 auto-detects encrypted thinking payloads anywhere in
		// the payload (see doc.go): feed signatures as redacted_thinking.
		if tb, ok := b.(TextBlock); ok && tb.ThoughtSignature != "" {
			out = append(out, map[string]any{
				"type": "redacted_thinking", "data": tb.ThoughtSignature,
			})
		}
		if ib, ok := b.(ImageBlock); ok && ib.ThoughtSignature != "" {
			out = append(out, map[string]any{
				"type": "redacted_thinking", "data": ib.ThoughtSignature,
			})
		}
	}
	return out
}

func anthropicCountToolResultContent(blocks []Content) any {
	var out []any
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			out = append(out, map[string]any{"type": "text", "text": v.Text})
		case ImageBlock:
			out = append(out, map[string]any{
				"type":   "image",
				"source": anthropicCountImageSource(v),
			})
		}
	}
	if len(out) == 0 {
		return ""
	}
	if len(out) == 1 {
		if tm, ok := out[0].(map[string]any); ok && tm["type"] == "text" {
			if s, ok := tm["text"].(string); ok {
				return s
			}
		}
	}
	return out
}
