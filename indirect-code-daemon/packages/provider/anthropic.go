package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// anthropicDefaultBaseURL is only a fallback; the daemon always points this
// client at the gateway's forced Anthropic surface (…/anthropic/v1).
const anthropicDefaultBaseURL = "https://api.anthropic.com"

const anthropicVersion = "2023-06-01"

// anthropicEmptyTextPlaceholder stands in for a message whose content would
// serialize empty after trimming (e.g. a history filter cut every text block
// of the turn). The Anthropic API rejects empty text blocks and empty
// content, so a lone "..." keeps the turn replayable. It never replaces
// thinking: reasoning/redacted_thinking blocks replay untouched, and turns
// that carry no wire-visible text at all (reasoning-only, server-tool-only)
// are dropped exactly as before.
const anthropicEmptyTextPlaceholder = "..."

// PayloadHook is invoked before sending an HTTP request, carrying the target endpoint,
// raw wire JSON body bytes, and the provider Request struct.
type PayloadHook func(endpoint string, reqBody []byte, req Request)

type anthropicClient struct {
	apiKey        string
	baseURL       string
	http          *http.Client
	modelOverride *Model // gateway registry metadata, scoped to this client
	onPayload     PayloadHook
}

// WithPayloadHook attaches a PayloadHook to the client.
func WithPayloadHook(c Client, hook PayloadHook) Client {
	if v, ok := c.(*anthropicClient); ok {
		v.onPayload = hook
	}
	return c
}

// BuildWireRequest exports wire building for any Client that supports it.
func BuildWireRequest(c Client, req Request) (any, []byte, error) {
	if ac, ok := c.(*anthropicClient); ok {
		return ac.BuildWireRequest(req)
	}
	return nil, nil, fmt.Errorf("client does not support BuildWireRequest")
}

// BuildWireRequest formats the request as an Anthropic API payload and serializes it to JSON without streaming.
func (c *anthropicClient) BuildWireRequest(req Request) (any, []byte, error) {
	wire, err := c.buildRequest(req)
	if err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, nil, err
	}
	return wire, body, nil
}

// NewGatewayAnthropic creates a client speaking the Anthropic Messages API
// against the gateway. baseURL must be the gateway's forced Anthropic
// surface (…/anthropic/v1). There is no OpenAI fallback: providers without a
// native Anthropic endpoint are served by the gateway's Anthropic→OpenAI
// translation.
func NewGatewayAnthropic(apiKey, baseURL string, model Model) Client {
	c := NewAnthropic(apiKey, baseURL).(*anthropicClient)
	c.modelOverride = &model
	return c
}

// NewAnthropic creates an Anthropic client. baseURL may be empty.
func NewAnthropic(apiKey, baseURL string) Client {
	if baseURL == "" {
		baseURL = anthropicDefaultBaseURL
	}
	return &anthropicClient{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    NewHTTPClient(false),
	}
}

func (c *anthropicClient) Name() string { return "anthropic" }

// ---- wire types ----

type anthCacheControl struct {
	Type string `json:"type"` // "ephemeral"
}

type anthSystemBlock struct {
	Type         string            `json:"type"` // "text"
	Text         string            `json:"text"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthTextBlock struct {
	Type         string            `json:"type"` // "text"
	Text         string            `json:"text"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthImageBase64Source struct {
	Type      string `json:"type"` // "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type anthImageURLSource struct {
	Type string `json:"type"` // "url"
	URL  string `json:"url"`
}

type anthImageBlock struct {
	Type         string            `json:"type"` // "image"
	Source       any               `json:"source"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

func buildAnthImageBlock(v ImageBlock) anthImageBlock {
	if len(v.Data) == 0 && v.URL != "" {
		return anthImageBlock{
			Type:   "image",
			Source: anthImageURLSource{Type: "url", URL: v.URL},
		}
	}
	return anthImageBlock{
		Type: "image",
		Source: anthImageBase64Source{
			Type:      "base64",
			MediaType: v.MimeType,
			Data:      base64.StdEncoding.EncodeToString(v.Data),
		},
	}
}

type anthToolUseBlock struct {
	Type  string          `json:"type"` // "tool_use"
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// anthThinkingBlock replays an assistant thinking block verbatim in position.
// Native Anthropic models require Signature; DeepSeek/OpenAI-Chat models
// routed through the gateway accept unsigned thinking text which translates
// to reasoning_content.
type anthThinkingBlock struct {
	Type      string `json:"type"` // "thinking"
	Thinking  string `json:"thinking"`
	Signature string `json:"signature,omitempty"`
}

// anthRedactedThinkingBlock is replayed verbatim: the encrypted payload the
// provider emitted must come back unchanged on the next turn, in position.
type anthRedactedThinkingBlock struct {
	Type string `json:"type"` // "redacted_thinking"
	Data string `json:"data"`
}

type anthMetadata struct {
	UserID string `json:"user_id,omitempty"`
}

type anthToolResultBlock struct {
	Type         string            `json:"type"` // "tool_result"
	ToolUseID    string            `json:"tool_use_id"`
	Content      interface{}       `json:"content,omitempty"` // string or []block
	IsError      bool              `json:"is_error,omitempty"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthMessage struct {
	Role    string      `json:"role"` // "user" | "assistant"
	Content interface{} `json:"content"`
}

type anthTool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	InputSchema  json.RawMessage   `json:"input_schema"`
	CacheControl *anthCacheControl `json:"cache_control,omitempty"`
}

type anthThinking struct {
	Type         string `json:"type"` // "enabled" | "disabled"
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthRequest struct {
	Model        string            `json:"model"`
	System       interface{}       `json:"system,omitempty"` // []anthSystemBlock
	Messages     []anthMessage     `json:"messages"`
	Tools        []anthTool        `json:"tools,omitempty"`
	MaxTokens    int               `json:"max_tokens"`
	Thinking     *anthThinking     `json:"thinking,omitempty"`
	OutputConfig *anthOutputConfig `json:"output_config,omitempty"`
	Metadata     *anthMetadata     `json:"metadata,omitempty"`
	Stream       bool              `json:"stream"`
}

// reAnthropicAdaptiveModel identifies Claude 4.6+ adaptive-effort models where
// output_config.effort controls reasoning depth without manual budget_tokens.
var (
	reAnthropicAdaptiveVariantFirst = regexp.MustCompile(`(?i)(?:^|[/:_-])claude.*(?:opus|sonnet|haiku)[.-](?:4[.-][6-9]|[5-9])(?:[^0-9]|$)`)
	reAnthropicAdaptiveVersionFirst = regexp.MustCompile(`(?i)(?:^|[/:_-])claude[.-](?:4[.-][6-9]|[5-9])(?:[.-](?:opus|sonnet|haiku)|[^0-9]|$)`)
)

func isAnthropicAdaptiveModel(modelID string) bool {
	m := strings.TrimSpace(modelID)
	return reAnthropicAdaptiveVariantFirst.MatchString(m) || reAnthropicAdaptiveVersionFirst.MatchString(m)
}

// modelSupportsUnsignedThinking reports whether modelID belongs to an
// OpenAI-Chat / DeepSeek reasoning family whose gateway translation replays
// unsigned Anthropic thinking blocks as assistant reasoning_content.
func modelSupportsUnsignedThinking(modelID string) bool {
	m := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(m, "deepseek") ||
		strings.Contains(m, "kimi") ||
		strings.Contains(m, "glm") ||
		strings.Contains(m, "qwen") ||
		strings.Contains(m, "minimax") ||
		strings.Contains(m, "mimo")
}

func assistantHasNonReasoningContent(blocks []Content) bool {
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			if strings.TrimSpace(v.Text) != "" {
				return true
			}
		case ToolCallBlock:
			if !v.Server {
				return true
			}
		case ImageBlock:
			return true
		}
	}
	return false
}

const (
	anthropicMaxInputReserve   = 4096
	anthropicInputSafetyPad    = 256
	anthropicMaxInputSafetyPad = 4096
	anthropicMinOutputHeadroom = 256
	anthropicMinThinkingBudget = 1024
	anthropicMinThinkingMaxTok = anthropicMinThinkingBudget + 1 // Anthropic requires max_tokens > budget_tokens (>= 1024)
	anthropicMinOutputReserve  = 1024
	anthropicMaxOutputReserve  = 4096
)

// ---- request building ----

func (c *anthropicClient) buildRequest(req Request) (*anthRequest, error) {
	m := Model{
		ID:            req.Model,
		ContextWindow: 32768,
		MaxOutput:     8192,
	}
	if c.modelOverride != nil {
		m = *c.modelOverride
	}

	// Normalize messages before estimating request tokens so stripped orphaned
	// tool results never inflate inputEst and empty-turn placeholders are counted.
	req.Messages = placeholderEmptyUserTurns(req.Messages)
	req.Messages = RepairOrphanedToolResults(req.Messages)

	// Resolve effective reasoning level before headroom clamping so tight
	// windows account for thinking's minimum budget (1024 + >=1 output token).
	level := NormalizeReasoning(req.Reasoning)
	if c.modelOverride != nil {
		level = ClampReasoningForModel(m, level)
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = m.MaxOutput
	}
	// Anthropic requires max_tokens; never send zero.
	if maxTok <= 0 {
		maxTok = 4096
	}
	if m.ContextWindow > 0 {
		estReq := req
		if estReq.SystemDynamic != "" {
			if estReq.System != "" {
				estReq.System = estReq.System + "\n" + estReq.SystemDynamic
			} else {
				estReq.System = estReq.SystemDynamic
			}
		}
		inputEst := estimateRequestTokens(estReq)
		reserve := min(m.ContextWindow/8, anthropicMaxInputReserve)
		safetyPad := max(anthropicInputSafetyPad, min(anthropicMaxInputSafetyPad, m.ContextWindow/256))
		safetyPad = min(safetyPad, max(1, m.ContextWindow/8))
		if padded := inputEst + safetyPad; padded > reserve {
			reserve = padded
		}
		clamped := m.ContextWindow - reserve
		minHeadroom := anthropicMinOutputHeadroom
		if level != "" {
			minHeadroom = anthropicMinThinkingMaxTok
		}
		// Scale proportionally on tiny synthetic windows and never require more
		// headroom than the caller actually requested.
		if capFloor := max(1, m.ContextWindow/4); minHeadroom > capFloor {
			minHeadroom = capFloor
		}
		if minHeadroom > maxTok {
			minHeadroom = maxTok
		}
		if clamped < minHeadroom {
			return nil, fmt.Errorf(
				"%s: prompt is too long: estimated input (%d tokens) exceeds the context window of %d tokens",
				c.Name(), inputEst, m.ContextWindow,
			)
		}
		if maxTok > clamped {
			maxTok = clamped
		}
	}

	out := &anthRequest{
		Model:     req.Model,
		MaxTokens: maxTok,
		Stream:    true,
	}
	// The session's selected effort MUST reach the gateway: emit it as
	// adaptive output_config.effort (exact tier for translated egresses)
	// plus a manual thinking budget (native Anthropic). Levels the
	// active model doesn't advertise clamp to the nearest tier.
	if level == "" {
		out.Thinking = &anthThinking{Type: "disabled"}
	} else {
		// Reserve real visible output headroom so thinking never starves visible
		// text or tool calls down to 1 token. When remaining max_tokens cannot
		// fit both the minimum thinking budget (1024) and the output reserve
		// (1024..4096), cleanly disable thinking so max_tokens goes to visible output.
		outputReserve := min(anthropicMaxOutputReserve, max(anthropicMinOutputReserve, maxTok/4))
		maxBudget := maxTok - outputReserve
		if budget := min(ReasoningBudget(level), maxBudget); budget >= anthropicMinThinkingBudget {
			out.OutputConfig = &anthOutputConfig{Effort: AnthropicAdaptiveEffort(level)}
			if isAnthropicAdaptiveModel(req.Model) || isAnthropicAdaptiveModel(m.ID) {
				// Adaptive-effort models (Claude 4.6+) control reasoning depth
				// via thinking: { type: "adaptive" } + output_config.effort
				// without manual budget_tokens.
				out.Thinking = &anthThinking{Type: "adaptive"}
			} else {
				out.Thinking = &anthThinking{Type: "enabled", BudgetTokens: budget}
			}
		} else {
			out.Thinking = &anthThinking{Type: "disabled"}
		}
	}
	var cacheCtl *anthCacheControl
	if !req.NoCache {
		cacheCtl = &anthCacheControl{Type: "ephemeral"}
		if ck := req.EffectiveCacheKey(); ck != "" {
			if len(ck) > 256 {
				sum := sha256.Sum256([]byte(ck))
				ck = hex.EncodeToString(sum[:])
			}
			out.Metadata = &anthMetadata{UserID: ck}
		}
	}
	if req.System != "" || req.SystemDynamic != "" {
		var sysBlocks []anthSystemBlock
		if req.System != "" {
			sysBlocks = append(sysBlocks, anthSystemBlock{
				Type:         "text",
				Text:         req.System,
				CacheControl: cacheCtl,
			})
		}
		if req.SystemDynamic != "" {
			var dynCache *anthCacheControl
			if req.System == "" {
				dynCache = cacheCtl
			}
			sysBlocks = append(sysBlocks, anthSystemBlock{
				Type:         "text",
				Text:         req.SystemDynamic,
				CacheControl: dynCache,
			})
		}
		out.System = sysBlocks
	}

	compactionCacheIdx := -1
	for i, m := range req.Messages {
		if m.Role == RoleUser && m.Meta != nil && m.Meta["compaction_last_block"] == "true" {
			compactionCacheIdx = i
		}
	}
	lastCacheableUserMsgIdx := -1
	lastCacheableUserBlockIdx := -1
	appendMessage := func(role string, blocks []interface{}, cacheableUser bool) {
		if len(blocks) == 0 {
			return
		}
		if len(out.Messages) > 0 && out.Messages[len(out.Messages)-1].Role == role {
			if prevBlocks, ok := out.Messages[len(out.Messages)-1].Content.([]interface{}); ok {
				curIdx := len(out.Messages) - 1
				if role == "user" {
					// Anthropic requires all tool_result blocks in a user
					// message to appear contiguously before any text/image
					// blocks. Legacy/corrupt transcripts that interleaved a
					// user notice between parallel tool_results would
					// otherwise serialize as [tool_result, text, tool_result]
					// and trigger HTTP 400. Hoist incoming tool_result blocks
					// immediately after any leading tool_result blocks while
					// preserving relative order and cache_control indices.
					hasIncomingTR := false
					for _, b := range blocks {
						if _, ok := b.(anthToolResultBlock); ok {
							hasIncomingTR = true
							break
						}
					}
					insertPos := len(prevBlocks)
					if hasIncomingTR {
						for i, b := range prevBlocks {
							if _, ok := b.(anthToolResultBlock); !ok {
								insertPos = i
								break
							}
						}
					}
					if hasIncomingTR && insertPos < len(prevBlocks) {
						var trBlocks, otherBlocks []interface{}
						for _, b := range blocks {
							if _, ok := b.(anthToolResultBlock); ok {
								trBlocks = append(trBlocks, b)
							} else {
								otherBlocks = append(otherBlocks, b)
							}
						}
						combined := make([]interface{}, 0, len(prevBlocks)+len(blocks))
						combined = append(combined, prevBlocks[:insertPos]...)
						combined = append(combined, trBlocks...)
						combined = append(combined, prevBlocks[insertPos:]...)
						combined = append(combined, otherBlocks...)
						out.Messages[curIdx].Content = combined
						if lastCacheableUserMsgIdx == curIdx && lastCacheableUserBlockIdx >= insertPos {
							lastCacheableUserBlockIdx += len(trBlocks)
						}
						if cacheableUser {
							if len(otherBlocks) > 0 {
								lastCacheableUserMsgIdx = curIdx
								lastCacheableUserBlockIdx = len(combined) - 1
							} else {
								trEnd := insertPos + len(trBlocks) - 1
								if lastCacheableUserMsgIdx != curIdx || trEnd > lastCacheableUserBlockIdx {
									lastCacheableUserMsgIdx = curIdx
									lastCacheableUserBlockIdx = trEnd
								}
							}
						}
						return
					}
				}
				combined := append(prevBlocks, blocks...)
				out.Messages[curIdx].Content = combined
				if role == "user" && cacheableUser {
					lastCacheableUserMsgIdx = curIdx
					lastCacheableUserBlockIdx = len(combined) - 1
				}
				return
			}
		}
		out.Messages = append(out.Messages, anthMessage{Role: role, Content: blocks})
		if role == "user" && cacheableUser {
			lastCacheableUserMsgIdx = len(out.Messages) - 1
			lastCacheableUserBlockIdx = len(blocks) - 1
		}
	}
	for msgIdx, msg := range req.Messages {
		switch msg.Role {
		case RoleUser:
			isSummarizerFork := msg.Meta != nil && msg.Meta["compaction"] == "summarizer_fork"
			blocks := buildAnthUserContent(msg.Content)
			if !req.NoCache && msgIdx == compactionCacheIdx && len(blocks) > 0 {
				stampLastBlockCacheControl(blocks)
			}
			appendMessage("user", blocks, !isSummarizerFork)
		case RoleAssistant:
			var blocks []interface{}
			var text strings.Builder
			hadText := false
			flushText := func() {
				if text.Len() > 0 {
					blocks = append(blocks, anthTextBlock{Type: "text", Text: text.String()})
					text.Reset()
				}
			}
			for _, b := range msg.Content {
				switch v := b.(type) {
				case TextBlock:
					hadText = true
					if strings.TrimSpace(v.Text) == "" {
						continue
					}
					if text.Len() > 0 {
						text.WriteString("\n")
					}
					text.WriteString(v.Text)
				case ToolCallBlock:
					if v.Server {
						continue
					}
					flushText()
					args := v.Arguments
					if len(args) == 0 || !json.Valid(args) {
						args = json.RawMessage("{}")
					}
					blocks = append(blocks, anthToolUseBlock{
						Type: "tool_use", ID: v.ID, Name: v.Name, Input: args,
					})
				case ReasoningBlock:
					// Cross-model switch guard: never replay thinking or opaque
					// blobs produced by a different model (avoids Anthropic
					// invalid-signature HTTP 400s when switching models mid-session).
					if v.SourceModel != "" && req.Model != "" && v.SourceModel != req.Model {
						continue
					}
					if v.Encrypted != "" {
						flushText()
						blocks = append(blocks, anthRedactedThinkingBlock{
							Type: "redacted_thinking", Data: v.Encrypted,
						})
					} else if v.Signature != "" {
						flushText()
						blocks = append(blocks, anthThinkingBlock{
							Type:      "thinking",
							Thinking:  v.Summary,
							Signature: v.Signature,
						})
					} else if v.Summary != "" && modelSupportsUnsignedThinking(req.Model) && assistantHasNonReasoningContent(msg.Content) {
						flushText()
						blocks = append(blocks, anthThinkingBlock{
							Type:     "thinking",
							Thinking: v.Summary,
						})
					}
				}
			}
			flushText()
			// A turn whose text was cut (filters/trimming) must not replay as
			// an empty or invisible assistant message. If the turn carried
			// text at all but nothing survived, keep it visible with a
			// placeholder. Pure thinking/server-tool turns stay dropped: they
			// have no client-visible content and adding text would forge an
			// assistant reply that was never generated.
			if hadText && len(blocks) == 0 {
				blocks = append(blocks, anthTextBlock{Type: "text", Text: anthropicEmptyTextPlaceholder})
			}
			appendMessage("assistant", blocks, false)
		case RoleTool:
			// All results of one message share a single user turn, as the
			// Anthropic format requires.
			var blocks []interface{}
			for _, b := range msg.Content {
				if tr, ok := b.(ToolResultBlock); ok {
					blocks = append(blocks, anthToolResultBlock{
						Type:      "tool_result",
						ToolUseID: tr.CallID,
						Content:   buildAnthToolResultContent(tr.Content, tr.IsError),
						IsError:   tr.IsError,
					})
				}
			}
			appendMessage("user", blocks, true)
		}
	}

	// Cache the conversation history by setting cache_control on the last
	// cacheable user block (including tool results, while excluding one-shot
	// summarizer_fork directives so they never displace Breakpoint 4).
	if !req.NoCache && lastCacheableUserMsgIdx >= 0 {
		if blocks, ok := out.Messages[lastCacheableUserMsgIdx].Content.([]interface{}); ok {
			stampBlockCacheControl(blocks, lastCacheableUserBlockIdx)
			out.Messages[lastCacheableUserMsgIdx].Content = blocks
		}
	}

	activatedTools := activatedToolNames(req.Messages)
	for _, t := range req.Tools {
		if t.Deferred && !activatedTools[t.Name] {
			continue
		}
		schema := t.Schema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out.Tools = append(out.Tools, anthTool{
			Name: t.Name, Description: t.Description, InputSchema: schema,
		})
	}
	if !req.NoCache && len(out.Tools) > 0 {
		out.Tools[len(out.Tools)-1].CacheControl = &anthCacheControl{Type: "ephemeral"}
	}

	return out, nil
}

// buildAnthUserContent renders a user turn. Text blocks that are empty
// after a trim are skipped (the API rejects them); when nothing survives —
// a filter cut the turn down to [] or "" — the placeholder keeps the
// message replayable instead of serializing an empty content.
// placeholderEmptyUserTurns keeps cut-to-empty user turns on the wire.
// History filters may empty a user message (content cut to [], or text that
// is blank after trimming); both would serialize as an empty content —
// rejected by the API and dropped by RepairOrphanedToolResults. Substitute
// the placeholder so the turn stays replayable. Assistant turns are never
// synthesized here (a fabricated assistant reply would be forged output),
// and turns that already carry any wire payload (text, image, tool call or
// tool result) are left untouched.
func placeholderEmptyUserTurns(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == RoleUser {
			hasPayload := false
			for _, b := range m.Content {
				switch v := b.(type) {
				case TextBlock:
					if strings.TrimSpace(v.Text) != "" {
						hasPayload = true
					}
				case ImageBlock, ToolCallBlock, ToolResultBlock:
					hasPayload = true
				}
			}
			if !hasPayload {
				m.Content = []Content{TextBlock{Text: anthropicEmptyTextPlaceholder}}
			}
		}
		out = append(out, m)
	}
	return out
}

func buildAnthUserContent(blocks []Content) []interface{} {
	var out []interface{}
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			if strings.TrimSpace(v.Text) == "" {
				continue
			}
			out = append(out, anthTextBlock{Type: "text", Text: v.Text})
		case ImageBlock:
			out = append(out, buildAnthImageBlock(v))
		}
	}
	if len(out) == 0 {
		return []interface{}{anthTextBlock{Type: "text", Text: anthropicEmptyTextPlaceholder}}
	}
	return out
}

func stampBlockCacheControl(blocks []interface{}, idx int) {
	if idx < 0 || idx >= len(blocks) {
		return
	}
	switch b := blocks[idx].(type) {
	case anthTextBlock:
		b.CacheControl = &anthCacheControl{Type: "ephemeral"}
		blocks[idx] = b
	case anthImageBlock:
		b.CacheControl = &anthCacheControl{Type: "ephemeral"}
		blocks[idx] = b
	case anthToolResultBlock:
		b.CacheControl = &anthCacheControl{Type: "ephemeral"}
		blocks[idx] = b
	}
}

func stampLastBlockCacheControl(blocks []interface{}) {
	stampBlockCacheControl(blocks, len(blocks)-1)
}

func buildAnthToolResultContent(blocks []Content, isError bool) interface{} {
	var out []interface{}
	for _, b := range blocks {
		switch v := b.(type) {
		case TextBlock:
			// No empty text blocks on the wire; a result whose text was cut
			// down to nothing falls through to the empty-content case below.
			if strings.TrimSpace(v.Text) == "" {
				continue
			}
			out = append(out, anthTextBlock{Type: "text", Text: v.Text})
		case ImageBlock:
			if isError {
				// Anthropic rejects image blocks inside is_error: true
				// tool_result payloads with HTTP 400. Replace inline images
				// with a concise text note instead.
				note := "[image omitted from error tool_result]"
				if v.SourcePath != "" {
					note = fmt.Sprintf("[image omitted from error tool_result: %s]", v.SourcePath)
				}
				out = append(out, anthTextBlock{Type: "text", Text: note})
				continue
			}
			out = append(out, buildAnthImageBlock(v))
		}
	}
	if len(out) == 0 {
		return ""
	}
	if len(out) == 1 {
		if t, ok := out[0].(anthTextBlock); ok {
			return t.Text
		}
	}
	return out
}

// ---- streaming ----

func (c *anthropicClient) messagesURL() string {
	return strings.TrimRight(c.baseURL, "/") + "/messages"
}

func closedEventChan() <-chan Event {
	out := make(chan Event)
	close(out)
	return out
}

func sanitizeSessionHeader(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	valid := len(s) <= 256
	if valid {
		for i := 0; i < len(s); i++ {
			if s[i] < 0x21 || s[i] > 0x7e {
				valid = false
				break
			}
		}
	}
	if valid {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "ind-sid-" + hex.EncodeToString(sum[:24])
}

func (c *anthropicClient) Stream(ctx context.Context, req Request) (<-chan Event, error) {
	endpoint := c.messagesURL()
	wire, err := c.buildRequest(req)
	if err != nil {
		return closedEventChan(), err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return closedEventChan(), err
	}
	if c.onPayload != nil {
		c.onPayload(endpoint, body, req)
	}
	sessionHeader := sanitizeSessionHeader(req.EffectiveCacheKey())
	newReq := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("content-type", "application/json")
		httpReq.Header.Set("accept", "text/event-stream")
		httpReq.Header.Set("x-api-key", c.apiKey)
		httpReq.Header.Set("anthropic-version", anthropicVersion)
		if sessionHeader != "" {
			httpReq.Header.Set("x-session-id", sessionHeader)
		}
		return httpReq, nil
	}

	resp, err := doStreamWithRetry(ctx, c.http, newReq)
	if err != nil {
		// Failed before any response: return a CLOSED channel so callers
		// ranging over it terminate. A nil channel would block forever
		// (caught on Windows: fork/regenerate/queue turns spun 10-30s
		// on 'unsupported protocol scheme' instead of failing fast).
		return closedEventChan(), fmt.Errorf("%s: %w", c.Name(), err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return closedEventChan(), fmt.Errorf("%s: http %d: %s", c.Name(), resp.StatusCode, strings.TrimSpace(string(b)))
	}

	openNext := func() (*http.Response, error) {
		r, err := doStreamWithRetry(ctx, c.http, newReq)
		if err != nil {
			return nil, err
		}
		if r.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			return nil, fmt.Errorf("http %d: %s", r.StatusCode, strings.TrimSpace(string(b)))
		}
		return r, nil
	}

	out := make(chan Event, 16)
	go c.runStreamWithRetry(ctx, resp, openNext, req, out)
	return out, nil
}

type streamAttemptResult struct {
	msg      Message
	usage    Usage
	stop     StopReason
	err      error
	proven   bool
	buffered []Event
}

func (c *anthropicClient) runStream(ctx context.Context, resp *http.Response, req Request, out chan<- Event) {
	c.runStreamWithRetry(ctx, resp, nil, req, out)
}

func (c *anthropicClient) runStreamWithRetry(
	ctx context.Context,
	resp *http.Response,
	openNext func() (*http.Response, error),
	req Request,
	out chan<- Event,
) {
	defer close(out)

	var model Model
	if c.modelOverride != nil {
		model = *c.modelOverride
	} else {
		model = Model{ID: req.Model}
	}
	out <- EventStart{Model: req.Model, Provider: c.Name()}

	var totalUsage Usage
	curResp := resp
	for attempt := 0; ; attempt++ {
		res := c.consumeStreamAttempt(ctx, curResp, req, out)
		totalUsage = addRetryUsage(totalUsage, res.usage)

		canRetry := openNext != nil && attempt < emptyStreamRetryAttempts && ctx.Err() == nil && !res.proven
		emptyCleanStop := res.stop == StopEnd && res.err == nil && !messageHasStreamContent(res.msg)
		preContentDrop := res.stop == StopError && res.err != nil && isRetryablePreContentStreamError(res.err)
		if !canRetry || (!emptyCleanStop && !preContentDrop) {
			if !res.proven && len(res.buffered) > 0 && res.err == nil && res.stop != StopAborted {
				for _, ev := range res.buffered {
					out <- ev
				}
			}
			StampCost(model, &totalUsage)
			out <- EventUsage{Usage: totalUsage}
			out <- EventDone{Stop: res.stop, Err: res.err, Message: res.msg}
			return
		}

		delay := emptyStreamRetryBackoff(attempt + 1)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				StampCost(model, &totalUsage)
				out <- EventUsage{Usage: totalUsage}
				out <- EventDone{Stop: StopAborted, Err: ctx.Err(), Message: res.msg}
				return
			case <-timer.C:
			}
		}

		nextResp, err := openNext()
		if err != nil {
			stop := StopError
			finalErr := fmt.Errorf("%s: %w", c.Name(), err)
			if ctx.Err() != nil {
				stop = StopAborted
				finalErr = ctx.Err()
			}
			StampCost(model, &totalUsage)
			out <- EventUsage{Usage: totalUsage}
			out <- EventDone{
				Stop:    stop,
				Err:     finalErr,
				Message: Message{Role: RoleAssistant, Content: []Content{}, Time: time.Now()},
			}
			return
		}
		curResp = nextResp
	}
}

func (c *anthropicClient) consumeStreamAttempt(ctx context.Context, resp *http.Response, req Request, out chan<- Event) streamAttemptResult {
	bodyReader := newStreamIdleReadCloser(resp.Body, ProviderStreamIdleTimeout)
	defer bodyReader.Close()

	rawDone := make(chan struct{})
	defer close(rawDone)
	raw := make(chan sseEvent, 16)
	go readSSEUntil(rawDone, bodyReader, raw)

	type blockEntry struct {
		kind         string // "text" | "thinking" | "tool_use" | "redacted"
		textBuf      strings.Builder
		thinkingBuf  strings.Builder
		signatureBuf strings.Builder
		toolID       string
		toolName     string
		toolArgs     strings.Builder
		announced    bool
		// redacted holds the whole encrypted thinking payload, which arrives
		// complete inside content_block_start (redacted blocks have no deltas).
		redacted string
	}
	blocks := map[int]*blockEntry{}
	var (
		usage    Usage
		stop     StopReason = StopEnd
		finalErr error
		// proven becomes true as soon as any meaningful user-visible text,
		// reasoning delta, or tool_use start is flushed to out. Before proven,
		// leading whitespace deltas are buffered so empty/dropped streams can
		// retry silently without duplicating output.
		proven   bool
		buffered []Event
		// sawMessageStart records whether the stream opened a structured
		// Anthropic message; if sawMessageStart && !sawStop, the stream was
		// truncated mid-flight (network reset, proxy drop) and must error/retry.
		sawMessageStart bool
		// sawStop tracks a clean message_stop. Without it the stream was
		// cut (connection closed, gateway abort): any tool_use block in
		// the wreckage is incomplete and must error, never pass as a
		// finished turn.
		sawStop bool
		// gatewayUsageSeen marks the gateway's authoritative usage signal
		// (terminal comment). Body usage arriving after it is stale.
		gatewayUsageSeen bool
	)

	emitLive := func(ev Event, meaningful bool) {
		if proven {
			out <- ev
			return
		}
		if meaningful {
			proven = true
			for _, prev := range buffered {
				out <- prev
			}
			buffered = nil
			out <- ev
			return
		}
		buffered = append(buffered, ev)
	}

	ordered := func() []*blockEntry {
		// Content blocks arrive in index order but indexes may be sparse
		// (a tool_use can be index 0); map iteration is random, so sort.
		maxIdx := -1
		for i := range blocks {
			if i > maxIdx {
				maxIdx = i
			}
		}
		outBlocks := make([]*blockEntry, 0, len(blocks))
		for i := 0; i <= maxIdx; i++ {
			if b, ok := blocks[i]; ok {
				outBlocks = append(outBlocks, b)
			}
		}
		return outBlocks
	}

	assembleMsg := func() Message {
		content := []Content{}
		for _, b := range ordered() {
			switch b.kind {
			case "redacted":
				content = append(content, ReasoningBlock{
					Encrypted:   b.redacted,
					SourceModel: req.Model,
				})
			case "thinking":
				if b.thinkingBuf.Len() > 0 || b.signatureBuf.Len() > 0 {
					content = append(content, ReasoningBlock{
						Summary:     b.thinkingBuf.String(),
						Signature:   b.signatureBuf.String(),
						SourceModel: req.Model,
					})
				}
			case "text":
				if b.textBuf.Len() > 0 {
					content = append(content, TextBlock{Text: b.textBuf.String()})
				}
			case "tool_use":
				args := b.toolArgs.String()
				if args == "" || !json.Valid([]byte(args)) {
					args = "{}"
				}
				content = append(content, ToolCallBlock{
					ID: b.toolID, Name: b.toolName, Arguments: json.RawMessage(args),
				})
			}
		}
		return Message{Role: RoleAssistant, Content: content, Time: time.Now()}
	}

	finish := func() streamAttemptResult {
		msg := assembleMsg()
		if !sawStop && stop != StopAborted && finalErr == nil {
			for _, blk := range msg.Content {
				if tc, ok := blk.(ToolCallBlock); ok {
					stop = StopError
					finalErr = fmt.Errorf(
						"%s: truncated response: stream ended without message_stop with incomplete tool_use %q (%s)",
						c.Name(), tc.ID, tc.Name,
					)
					break
				}
			}
			if finalErr == nil && sawMessageStart {
				stop = StopError
				finalErr = fmt.Errorf("%s: truncated response: stream ended before message_stop", c.Name())
			}
		}
		return streamAttemptResult{
			msg:      msg,
			usage:    usage,
			stop:     stop,
			err:      finalErr,
			proven:   proven,
			buffered: buffered,
		}
	}

	for {
		select {
		case <-ctx.Done():
			stop = StopAborted
			finalErr = ctx.Err()
			return finish()
		case ev, ok := <-raw:
			if !ok {
				if ctx.Err() != nil {
					stop = StopAborted
					finalErr = ctx.Err()
				}
				return finish()
			}
			if ev.Err != nil {
				if ctx.Err() != nil {
					stop = StopAborted
					finalErr = ctx.Err()
				} else {
					stop = StopError
					finalErr = fmt.Errorf("%s: stream interrupted: %w", c.Name(), ev.Err)
				}
				return finish()
			}
			if ev.Event == "ping" {
				continue
			}
			// Gateway authoritative usage (terminal SSE comment): real
			// upstream figures when present, gateway estimate otherwise.
			// Preferred over body usage — apply verbatim, keep streaming.
			if ev.Event == gatewayUsageCommentPrefix {
				if inTok, cacheTok, outTok, reasonTok, ok := parseGatewayUsage(ev.Data); ok {
					applyGatewayUsage(&usage, inTok, cacheTok, outTok, reasonTok)
					gatewayUsageSeen = true
				}
				continue
			}
			if ev.Data == "" {
				continue
			}
			var msg struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(ev.Data), &msg); err != nil {
				continue
			}
			switch msg.Type {
			case "error":
				var errBody struct {
					Error struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(ev.Data), &errBody); err == nil {
					stop = StopError
					finalErr = fmt.Errorf("anthropic: %s: %s", errBody.Error.Type, errBody.Error.Message)
					return finish()
				}
			case "message_start":
				sawMessageStart = true
				var start struct {
					Message struct {
						Model string `json:"model"`
						Usage struct {
							InputTokens         int `json:"input_tokens"`
							CacheCreationTokens int `json:"cache_creation_input_tokens"`
							CacheReadTokens     int `json:"cache_read_input_tokens"`
						} `json:"usage"`
					} `json:"message"`
				}
				if err := json.Unmarshal([]byte(ev.Data), &start); err == nil && !gatewayUsageSeen {
					usage.InputTokens = start.Message.Usage.InputTokens
					usage.CacheWriteTokens = start.Message.Usage.CacheCreationTokens
					usage.CacheReadTokens = start.Message.Usage.CacheReadTokens
				}
			case "content_block_start":
				var st struct {
					Index        int `json:"index"`
					ContentBlock struct {
						Type      string `json:"type"`
						ID        string `json:"id"`
						Name      string `json:"name"`
						Data      string `json:"data"`
						Thinking  string `json:"thinking"`
						Signature string `json:"signature"`
					} `json:"content_block"`
				}
				if err := json.Unmarshal([]byte(ev.Data), &st); err != nil {
					continue
				}
				switch st.ContentBlock.Type {
				case "redacted_thinking":
					// Encrypted thinking arrives whole in the start event —
					// there are no deltas to wait for. Keep it verbatim so
					// the next turn replays it in position.
					if st.ContentBlock.Data != "" {
						blocks[st.Index] = &blockEntry{kind: "redacted", redacted: st.ContentBlock.Data}
					}
				case "thinking":
					b := &blockEntry{kind: "thinking"}
					if st.ContentBlock.Thinking != "" {
						b.thinkingBuf.WriteString(st.ContentBlock.Thinking)
						emitLive(EventReasoningDelta{Delta: st.ContentBlock.Thinking}, strings.TrimSpace(st.ContentBlock.Thinking) != "")
					}
					if st.ContentBlock.Signature != "" {
						b.signatureBuf.WriteString(st.ContentBlock.Signature)
					}
					blocks[st.Index] = b
				case "tool_use":
					b := &blockEntry{kind: "tool_use"}
					b.toolID = st.ContentBlock.ID
					b.toolName = st.ContentBlock.Name
					blocks[st.Index] = b
					if b.toolID != "" && b.toolName != "" {
						b.announced = true
						emitLive(EventToolStart{ID: b.toolID, Name: b.toolName}, true)
					}
				default:
					blocks[st.Index] = &blockEntry{kind: "text"}
				}
			case "content_block_delta":
				var d struct {
					Index int `json:"index"`
					Delta struct {
						Type        string `json:"type"`
						Text        string `json:"text"`
						PartialJSON string `json:"partial_json"`
						Thinking    string `json:"thinking"`
						Signature   string `json:"signature"`
					} `json:"delta"`
				}
				if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
					continue
				}
				b := blocks[d.Index]
				if b == nil {
					b = &blockEntry{kind: "text"}
					blocks[d.Index] = b
				}
				switch d.Delta.Type {
				case "text_delta":
					b.textBuf.WriteString(d.Delta.Text)
					emitLive(EventTextDelta{Delta: d.Delta.Text}, strings.TrimSpace(d.Delta.Text) != "")
				case "input_json_delta":
					if b.kind != "tool_use" {
						b.kind = "tool_use"
					}
					// Late id/name (block start without them): announce now.
					if !b.announced && b.toolID != "" && b.toolName != "" {
						b.announced = true
						emitLive(EventToolStart{ID: b.toolID, Name: b.toolName}, true)
					}
					b.toolArgs.WriteString(d.Delta.PartialJSON)
					if b.announced {
						emitLive(EventToolArgs{ID: b.toolID, Delta: d.Delta.PartialJSON}, true)
					}
				case "thinking_delta":
					if b.kind != "thinking" {
						b.kind = "thinking"
					}
					if d.Delta.Thinking != "" {
						b.thinkingBuf.WriteString(d.Delta.Thinking)
						emitLive(EventReasoningDelta{Delta: d.Delta.Thinking}, strings.TrimSpace(d.Delta.Thinking) != "")
					}
				case "signature_delta":
					if b.kind != "thinking" {
						b.kind = "thinking"
					}
					if d.Delta.Signature != "" {
						b.signatureBuf.WriteString(d.Delta.Signature)
					}
				}
			case "message_delta":
				var md struct {
					Delta struct {
						StopReason string `json:"stop_reason"`
					} `json:"delta"`
					Usage struct {
						OutputTokens        int  `json:"output_tokens"`
						InputTokens         *int `json:"input_tokens"`
						CacheReadTokens     *int `json:"cache_read_input_tokens"`
						CacheWriteTokens    *int `json:"cache_creation_input_tokens"`
						ReasoningTokens     *int `json:"reasoning_tokens"`
						OutputTokensDetails *struct {
							ThinkingTokens  int `json:"thinking_tokens"`
							ReasoningTokens int `json:"reasoning_tokens"`
						} `json:"output_tokens_details"`
					} `json:"usage"`
				}
				if err := json.Unmarshal([]byte(ev.Data), &md); err != nil {
					continue
				}
				if md.Usage.OutputTokens != 0 && !gatewayUsageSeen {
					usage.OutputTokens = md.Usage.OutputTokens
				}
				var rTok int
				if md.Usage.OutputTokensDetails != nil {
					if md.Usage.OutputTokensDetails.ThinkingTokens > 0 {
						rTok = md.Usage.OutputTokensDetails.ThinkingTokens
					} else if md.Usage.OutputTokensDetails.ReasoningTokens > 0 {
						rTok = md.Usage.OutputTokensDetails.ReasoningTokens
					}
				}
				if rTok == 0 && md.Usage.ReasoningTokens != nil && *md.Usage.ReasoningTokens > 0 {
					rTok = *md.Usage.ReasoningTokens
				}
				if rTok > 0 && usage.ReasoningTokens == 0 {
					usage.ReasoningTokens = rTok
					usage.ReasoningTokensKnown = true
				}
				if !gatewayUsageSeen {
					if md.Usage.InputTokens != nil {
						usage.InputTokens = *md.Usage.InputTokens
					}
					if md.Usage.CacheReadTokens != nil {
						usage.CacheReadTokens = *md.Usage.CacheReadTokens
					}
					if md.Usage.CacheWriteTokens != nil {
						usage.CacheWriteTokens = *md.Usage.CacheWriteTokens
					}
				}
				// A stop reason after message_stop is a stale replay
				// from a provider retry: usage above already applied,
				// the first stop reason wins.
				if !sawStop {
					switch md.Delta.StopReason {
					case "tool_use":
						stop = StopToolUse
						announcedAny := false
						for _, b := range ordered() {
							if b.kind == "tool_use" && b.announced {
								announcedAny = true
								emitLive(EventToolEnd{ID: b.toolID}, true)
							}
						}
						if !announcedAny {
							stop = StopEnd
						}
					case "max_tokens":
						stop = StopLength
					default:
						stop = StopEnd
					}
				}
			case "message_stop":
				// Do NOT finish here: the gateway appends its
				// authoritative `: x-gateway-usage` comment AFTER
				// message_stop. finish runs when the body closes.
				// (Duplicate message_stop frames after a provider
				// retry carry no payload — the first stop reason wins.)
				sawStop = true
			}
		}
	}
}
