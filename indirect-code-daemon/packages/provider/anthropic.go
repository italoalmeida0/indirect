package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

// anthRedactedThinkingBlock is replayed verbatim: the encrypted payload the
// provider emitted must come back unchanged on the next turn, in position.
type anthRedactedThinkingBlock struct {
	Type string `json:"type"` // "redacted_thinking"
	Data string `json:"data"`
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
	Stream       bool              `json:"stream"`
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
		inputEst := estimateRequestTokens(req)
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
			out.Thinking = &anthThinking{Type: "enabled", BudgetTokens: budget}
		} else {
			out.Thinking = &anthThinking{Type: "disabled"}
		}
	}
	if req.System != "" {
		out.System = []anthSystemBlock{
			{
				Type:         "text",
				Text:         req.System,
				CacheControl: &anthCacheControl{Type: "ephemeral"},
			},
		}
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
			if msgIdx == compactionCacheIdx && len(blocks) > 0 {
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
					// A redacted thinking blob replays verbatim, in position;
					// a bare human-readable summary has no signature and is
					// transcript-only, never sent.
					if v.Encrypted != "" {
						flushText()
						blocks = append(blocks, anthRedactedThinkingBlock{
							Type: "redacted_thinking", Data: v.Encrypted,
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
						Content:   buildAnthToolResultContent(tr.Content),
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
	if lastCacheableUserMsgIdx >= 0 {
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
	if len(out.Tools) > 0 {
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

func buildAnthToolResultContent(blocks []Content) interface{} {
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
	newReq := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("content-type", "application/json")
		httpReq.Header.Set("accept", "text/event-stream")
		httpReq.Header.Set("x-api-key", c.apiKey)
		httpReq.Header.Set("anthropic-version", anthropicVersion)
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

	out := make(chan Event, 16)
	go c.runStream(ctx, resp, req, out)
	return out, nil
}

func (c *anthropicClient) runStream(ctx context.Context, resp *http.Response, req Request, out chan<- Event) {
	defer close(out)
	bodyReader := newStreamIdleReadCloser(resp.Body, ProviderStreamIdleTimeout)
	defer bodyReader.Close()

	var model Model
	if c.modelOverride != nil {
		model = *c.modelOverride
	} else {
		model = Model{ID: req.Model}
	}
	out <- EventStart{Model: req.Model, Provider: c.Name()}

	rawDone := make(chan struct{})
	defer close(rawDone)
	raw := make(chan sseEvent, 16)
	go readSSEUntil(rawDone, bodyReader, raw)

	type blockEntry struct {
		kind      string // "text" | "tool_use" | "redacted"
		textBuf   strings.Builder
		toolID    string
		toolName  string
		toolArgs  strings.Builder
		announced bool
		// redacted holds the whole encrypted thinking payload, which arrives
		// complete inside content_block_start (redacted blocks have no deltas).
		redacted string
	}
	blocks := map[int]*blockEntry{}
	var (
		reasoningBuf strings.Builder
		usage        Usage
		stop         StopReason = StopEnd
		finalErr     error
		// sawMessageStart records whether the stream opened a structured
		// Anthropic message; if sawMessageStart && !sawStop, the stream was
		// truncated mid-flight (network reset, proxy drop) and must retry.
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

	ordered := func() []*blockEntry {
		// Content blocks arrive in index order but indexes may be sparse
		// (a tool_use can be index 0); map iteration is random, so sort.
		max := -1
		for i := range blocks {
			if i > max {
				max = i
			}
		}
		out := make([]*blockEntry, 0, len(blocks))
		for i := 0; i <= max; i++ {
			if b, ok := blocks[i]; ok {
				out = append(out, b)
			}
		}
		return out
	}

	assembleMsg := func() Message {
		content := []Content{}
		for _, b := range ordered() {
			switch b.kind {
			case "redacted":
				content = append(content, ReasoningBlock{Encrypted: b.redacted})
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
		if reasoningBuf.Len() > 0 {
			content = append(content, ReasoningBlock{Summary: reasoningBuf.String()})
		}
		return Message{Role: RoleAssistant, Content: content, Time: time.Now()}
	}

	sendDone := func() {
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
		StampCost(model, &usage)
		out <- EventUsage{Usage: usage}
		out <- EventDone{Stop: stop, Err: finalErr, Message: msg}
	}

	for {
		select {
		case <-ctx.Done():
			stop = StopAborted
			finalErr = ctx.Err()
			sendDone()
			return
		case ev, ok := <-raw:
			if !ok {
				if ctx.Err() != nil {
					stop = StopAborted
					finalErr = ctx.Err()
				}
				sendDone()
				return
			}
			if ev.Err != nil {
				if ctx.Err() != nil {
					stop = StopAborted
					finalErr = ctx.Err()
				} else {
					stop = StopError
					finalErr = fmt.Errorf("%s: stream interrupted: %w", c.Name(), ev.Err)
				}
				sendDone()
				return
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
					sendDone()
					return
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
						Type string `json:"type"`
						ID   string `json:"id"`
						Name string `json:"name"`
						Data string `json:"data"`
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
				case "tool_use":
					b := &blockEntry{kind: "tool_use"}
					b.toolID = st.ContentBlock.ID
					b.toolName = st.ContentBlock.Name
					blocks[st.Index] = b
					if b.toolID != "" && b.toolName != "" {
						b.announced = true
						out <- EventToolStart{ID: b.toolID, Name: b.toolName}
					}
				default:
					// text and thinking blocks stream as text-like deltas.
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
					out <- EventTextDelta{Delta: d.Delta.Text}
				case "input_json_delta":
					if b.kind != "tool_use" {
						b.kind = "tool_use"
					}
					// Late id/name (block start without them): announce now.
					if !b.announced && b.toolID != "" && b.toolName != "" {
						b.announced = true
						out <- EventToolStart{ID: b.toolID, Name: b.toolName}
					}
					b.toolArgs.WriteString(d.Delta.PartialJSON)
					if b.announced {
						out <- EventToolArgs{ID: b.toolID, Delta: d.Delta.PartialJSON}
					}
				case "thinking_delta", "signature_delta":
					if d.Delta.Thinking != "" {
						reasoningBuf.WriteString(d.Delta.Thinking)
						out <- EventReasoningDelta{Delta: d.Delta.Thinking}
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
								out <- EventToolEnd{ID: b.toolID}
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
				// message_stop. sendDone runs when the body closes.
				// (Duplicate message_stop frames after a provider
				// retry carry no payload — the first stop reason wins.)
				sawStop = true
			}
		}
	}
}
