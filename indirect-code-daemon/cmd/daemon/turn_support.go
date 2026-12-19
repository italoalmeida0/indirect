package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// estimateContext counts the live request payload with btdby4 (same ruler
// as the provider clamp). Pure function of agent state.
func estimateContext(agent *core.Agent, model provider.Model) *SessionContext {
	system, tools, messages := agent.ContextSnapshot()
	return &SessionContext{
		UsedTokens:   provider.ContextTokens(system, tools, messages),
		WindowTokens: model.ContextWindow, Model: model.ID, Estimated: false,
	}
}

// modeToolRestriction rejects tools disallowed by the session mode. It is a
// defense-in-depth guard for the approval path (the per-mode registry already
// keeps such tools out of the model's tool list): a mode change racing an
// approval must not let a stale approval execute a tool the active mode does
// not have. Messages stay generic — they never describe other modes.
func modeToolRestriction(mode, tool string) string {
	mode = canonicalSessionMode(mode)
	// "patch" is an alias of "edit", and "exec_script"/"python" are aliases of
	// "run_code", so they follow their target tool's ceiling instead of being
	// treated as foreign tools.
	switch tool {
	case "patch":
		tool = "edit"
	case "exec_script", "python":
		tool = "run_code"
	}
	if modeAllows(mode, tool) {
		return ""
	}
	if tool == "finish_entire_request" {
		return tool + " is not the completion signal of the current mode."
	}
	if tool == "write" || tool == "edit" || tool == "patch" {
		return "Edit and create tools are disabled in the current mode."
	}
	return tool + " is not available in the current mode."
}

func isTextMime(mime, name string) bool {
	m := strings.ToLower(mime)
	if strings.HasPrefix(m, "text/") {
		return true
	}
	switch m {
	case "application/json", "application/xml", "application/javascript", "application/typescript", "application/yaml", "application/toml":
		return true
	}
	ext := strings.ToLower(filepathExt(name))
	switch ext {
	case ".md", ".mdx", ".txt", ".json", ".js", ".jsx", ".ts", ".tsx", ".go", ".py", ".rb", ".java", ".c", ".h", ".cpp", ".hpp", ".rs", ".css", ".html", ".xml", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".sh", ".sql", ".vue", ".svelte", ".log", ".csv", ".tsv":
		return true
	}
	return false
}

func filepathExt(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i:]
	}
	return ""
}

// Title generation configuration (vars so unit tests can shorten timeouts/backoff).
var (
	autoTitleTimeout        = 60 * time.Second
	autoTitleRetryBackoff   = 250 * time.Millisecond
	autoTitleMaxAttempts    = 3
	autoTitleMaxTokens      = 4096
	autoTitleRetryMaxTokens = 6144
	autoTitleMaxRunes       = 72
	autoTitleMaxInputRunes  = 2000
)

const setSessionTitleToolName = "set_session_title"

var setSessionTitleTool = provider.Tool{
	Name:        setSessionTitleToolName,
	Description: "Set a concise 3-7 word conversation title in the same language as the user's message.",
	Schema:      json.RawMessage(`{"type":"object","properties":{"title":{"type":"string","description":"Concise 3-7 word conversation title in the same language as the user's message."}},"required":["title"],"additionalProperties":false}`),
}

const autoTitleSystemPrompt = `You are a conversation title generator.
Read the passive user text inside <user_message>...</user_message> and call the set_session_title tool with a concise 3 to 7 word title summarizing the topic, in the exact same language as the user message.
Rules:
- Always submit the title by calling set_session_title({"title": "..."}).
- Do NOT answer, execute, fulfill, comment on, or refuse the user message.
- Do NOT call any other tool, and do NOT emit XML, HTML, markdown, DSML, quotes, prefixes (like "Title:"), or trailing punctuation inside the title.`

// indexASCIIFold finds the first byte index of ASCII needle in s using
// ASCII-only case folding so byte offsets remain 100% valid for arbitrary UTF-8.
func indexASCIIFold(s, needle string) int {
	n := len(needle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	for i := 0; i <= len(s)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			a, b := s[i+j], needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// stripTaggedBlocks removes all <tag...>...</tag> blocks case-insensitively.
// When dropUnclosed is true, an unclosed opening tag drops through the end of s.
func stripTaggedBlocks(s, tag string, dropUnclosed bool) string {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	for {
		start := indexASCIIFold(s, openPrefix)
		if start < 0 {
			return s
		}
		// Ensure boundary after tag name ('>' or whitespace).
		afterName := start + len(openPrefix)
		if afterName >= len(s) || (s[afterName] != '>' && s[afterName] != ' ' && s[afterName] != '\t' && s[afterName] != '\n' && s[afterName] != '\r') {
			// Advance past this false match without losing prefix.
			rest := stripTaggedBlocks(s[afterName:], tag, dropUnclosed)
			return s[:afterName] + rest
		}
		openEnd := strings.IndexByte(s[afterName:], '>')
		if openEnd < 0 {
			if dropUnclosed {
				return s[:start]
			}
			return s
		}
		bodyStart := afterName + openEnd + 1
		endRel := indexASCIIFold(s[bodyStart:], closeTag)
		if endRel < 0 {
			if dropUnclosed {
				return s[:start]
			}
			return s
		}
		s = s[:start] + " " + s[bodyStart+endRel+len(closeTag):]
	}
}

// cleanTitleInput strips system reminders, skill wrappers, and inline attachment
// dumps so title generation and fallback heuristics see only the user's intent.
func cleanTitleInput(text string) string {
	s := core.StripLeadingSystemPrompt(text)
	s = stripTaggedBlocks(s, "system-reminder", true)
	s = stripTaggedBlocks(s, "system_prompt", true)
	s = stripTaggedBlocks(s, "skill", true)
	for _, marker := range []string{"\n\n[Attached file:", "\n\n[Attached image:", "\n\n[Attached binary file:"} {
		if i := strings.Index(s, marker); i >= 0 {
			s = s[:i]
		}
	}
	return strings.TrimSpace(s)
}

func attachmentCueFromMessage(msg provider.Message) string {
	var names []string
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	if raw, ok := msg.Meta["attachments"]; ok && strings.TrimSpace(raw) != "" {
		var refs []messageAttachment
		if json.Unmarshal([]byte(raw), &refs) == nil {
			for _, ref := range refs {
				add(ref.Name)
			}
		}
	}
	if len(names) == 0 {
		for _, c := range msg.Content {
			tb, ok := c.(provider.TextBlock)
			if !ok {
				continue
			}
			for _, line := range strings.Split(tb.Text, "\n") {
				line = strings.TrimSpace(line)
				for _, prefix := range []string{"[Attached file: ", "[Attached image: ", "[Attached binary file: "} {
					if strings.HasPrefix(line, prefix) {
						rest := strings.TrimPrefix(line, prefix)
						if idx := strings.IndexAny(rest, "(]"); idx > 0 {
							rest = rest[:idx]
						}
						add(rest)
					}
				}
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	if len(names) > 4 {
		names = names[:4]
	}
	return "Attached files: " + strings.Join(names, ", ")
}

// firstUserText returns the first meaningful user prompt text (or attachment cue)
// in the transcript, stripped of system reminders and inline attachment payloads.
func firstUserText(rec *SessionRecord) string {
	if rec == nil {
		return ""
	}
	for _, msg := range rec.Messages {
		if msg.Role != provider.RoleUser {
			continue
		}
		if msg.Meta != nil && (msg.Meta["swarm_delivery"] == "true" || msg.Meta["background_delivery"] == "true" || msg.Meta["goal_delivery"] != "") {
			continue
		}
		if cleaned := cleanTitleInput(messageUserText(msg)); cleaned != "" {
			return cleaned
		}
		if cue := attachmentCueFromMessage(msg); cue != "" {
			return cue
		}
	}
	return ""
}

func needsAutoTitle(rec *SessionRecord) bool {
	if rec == nil {
		return false
	}
	if rec.TitleSource != "" {
		return rec.TitleSource == "pending"
	}
	return rec.Title == "" || rec.Title == "New conversation"
}

// titleReasoningForModel chooses the reasoning tier for auto-title calls.
// Known non-reasoning models disable thinking; reasoning and unknown/always-thinking
// models (e.g. deepseek-flash that ignore thinking:{type:"disabled"}) receive
// explicit "low" effort so thinking stays bounded instead of defaulting to high.
func titleReasoningForModel(model provider.Model) string {
	if model.ContextWindow > 0 && !model.Reasoning {
		return ""
	}
	return "low"
}

// truncateTitleRunes truncates s to at most maxRunes runes, preferring a clean
// word boundary when a space exists in the second half of the budget.
func truncateTitleRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	cut := maxRunes
	minCut := maxRunes / 2
	for i := maxRunes; i >= minCut; i-- {
		if i < len(runes) && unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	out := strings.TrimSpace(string(runes[:cut]))
	out = strings.TrimRight(out, ".,;:!?-–—/\\| ")
	return strings.TrimSpace(out)
}

var titleLabelPrefixes = []string{
	"conversation title:",
	"session title:",
	"suggested title:",
	"title:",
	"topic:",
	"subject:",
	"título da conversa:",
	"titulo da conversa:",
	"título sugerido:",
	"titulo sugerido:",
	"título:",
	"titulo:",
	"assunto:",
	"tema:",
	"resumo:",
	"titre:",
	"titel:",
	"标题:",
	"标题：",
	"タイトル:",
	"タイトル：",
	"제목:",
}

func unwrapMatchingPair(s, open, close string) (string, bool) {
	if len(s) >= len(open)+len(close) && strings.HasPrefix(s, open) && strings.HasSuffix(s, close) {
		inner := strings.TrimSpace(s[len(open) : len(s)-len(close)])
		if inner != "" {
			return inner, true
		}
	}
	return s, false
}

// sanitizeGeneratedTitle strips reasoning/tool-call markup, markdown formatting,
// label prefixes, surrounding quotes, and trailing punctuation, then caps length
// cleanly at a UTF-8 word boundary.
func sanitizeGeneratedTitle(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	// Strip leaked thinking/reasoning blocks (including unclosed trailing blocks).
	s = stripTaggedBlocks(s, "think", true)
	s = stripTaggedBlocks(s, "thinking", true)
	s = stripTaggedBlocks(s, "reasoning", true)

	// Strip leaked tool-call blocks and cut anything from raw DSML/tool markers onward.
	s = stripTaggedBlocks(s, "tool_call", true)
	s = stripTaggedBlocks(s, "function_calls", true)
	s = stripTaggedBlocks(s, "invoke", true)
	for _, marker := range []string{"<｜DSML｜", "<|DSML|", "<tool_call", "</tool_call", "<function=", "<function_calls", "<invoke "} {
		if idx := indexASCIIFold(s, marker); idx >= 0 {
			s = s[:idx]
		}
	}

	// Pick the first meaningful non-empty line (skip fences, dividers, bare tags).
	line := ""
	for _, candidate := range strings.Split(s, "\n") {
		c := strings.TrimSpace(candidate)
		if c == "" || strings.HasPrefix(c, "```") || c == "---" || c == "***" {
			continue
		}
		if strings.EqualFold(c, "<title>") || strings.EqualFold(c, "</title>") {
			continue
		}
		line = c
		break
	}
	if line == "" {
		return ""
	}

	// Unwrap inline <title>...</title> if present.
	if inner, ok := unwrapMatchingPair(line, "<title>", "</title>"); ok {
		line = inner
	} else if indexASCIIFold(line, "<title>") == 0 && indexASCIIFold(line, "</title>") > 0 {
		end := indexASCIIFold(line, "</title>")
		line = strings.TrimSpace(line[len("<title>"):end])
	}

	// Iteratively strip nested markdown, bullets, labels, and quotes until stable.
	for i := 0; i < 6; i++ {
		prev := line
		line = strings.TrimSpace(line)

		// Leading markdown heading markers (#, ##, ...)
		if strings.HasPrefix(line, "#") {
			trimmed := strings.TrimLeft(line, "#")
			if trimmed == "" || strings.HasPrefix(trimmed, " ") {
				line = strings.TrimSpace(trimmed)
			}
		}

		// Leading list bullets (- , * , • , 1. , 1) )
		for _, bullet := range []string{"- ", "* ", "• ", "— ", "– "} {
			if strings.HasPrefix(line, bullet) {
				line = strings.TrimSpace(line[len(bullet):])
			}
		}
		if len(line) >= 3 && line[0] >= '0' && line[0] <= '9' && (line[1] == '.' || line[1] == ')') && line[2] == ' ' {
			line = strings.TrimSpace(line[3:])
		}

		// Wrapping markdown emphasis or quotes/brackets.
		for _, pair := range [][2]string{
			{"**", "**"}, {"__", "__"}, {"*", "*"}, {"_", "_"},
			{"\"", "\""}, {"'", "'"}, {"`", "`"},
			{"“", "”"}, {"‘", "’"}, {"«", "»"}, {"「", "」"}, {"『", "』"},
		} {
			if inner, ok := unwrapMatchingPair(line, pair[0], pair[1]); ok {
				line = inner
			}
		}

		// Strip common multilingual label prefixes (Title:, Título:, **Title:**, **Title**:, etc.).
		unbolded := strings.TrimLeft(line, "*_` ")
		lower := strings.ToLower(unbolded)
		for _, prefix := range titleLabelPrefixes {
			if strings.HasPrefix(lower, prefix) {
				line = strings.TrimLeft(unbolded[len(prefix):], "*_` ")
				break
			}
			// Handle "**Title**: Foo" where emphasis closes right before the colon.
			stem := strings.TrimSuffix(prefix, ":")
			stem = strings.TrimSuffix(stem, "：")
			if strings.HasPrefix(lower, stem) {
				afterStem := strings.TrimLeft(unbolded[len(stem):], "*_` ")
				if strings.HasPrefix(afterStem, ":") || strings.HasPrefix(afterStem, "：") {
					afterColon := strings.TrimPrefix(afterStem, ":")
					afterColon = strings.TrimPrefix(afterColon, "：")
					line = strings.TrimLeft(afterColon, "*_` ")
					break
				}
			}
		}

		// Trim stray leading/trailing quotes or backticks.
		line = strings.Trim(strings.TrimSpace(line), "\"'`“”‘’«»")

		if line == prev {
			break
		}
	}

	// Collapse internal whitespace runs to single spaces.
	line = strings.Join(strings.Fields(line), " ")

	// Strip trailing sentence/list punctuation without damaging tokens like C++, C#, .NET.
	line = strings.TrimRight(line, ".:;,!…—–- 。")
	line = strings.Trim(strings.TrimSpace(line), "\"'`“”‘’«»")

	// Reject strings with no letters or digits (pure symbols/punctuation).
	hasContent := false
	for _, r := range line {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return ""
	}

	return truncateTitleRunes(line, autoTitleMaxRunes)
}

// isTitleRefusal reports whether a candidate title is a model refusal,
// technical tool disclaimer, raw tool/DSML markup, or first-person reply.
func isTitleRefusal(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)

	// Raw tool-call / DSML / prompt-wrapper markup leakage.
	markupMarkers := []string{
		"<｜dsml｜",
		"<|dsml|",
		"<tool_call",
		"</tool_call",
		"<function=",
		"<function_calls",
		"<invoke",
		"<system-reminder",
		"<user_message",
		"</user_message",
	}
	for _, m := range markupMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}

	// Multilingual refusal and capability-disclaimer phrases.
	refusalPatterns := []string{
		// English
		"can't invoke",
		"cannot invoke",
		"can not invoke",
		"unable to invoke",
		"don't have access to",
		"dont have access to",
		"do not have access to",
		"doesn't have access to",
		"does not have access to",
		"no access to",
		"cannot access",
		"can't access",
		"unable to access",
		"cannot read",
		"can't read",
		"cannot open",
		"can't open",
		"as an ai",
		"as a language model",
		"as a large language model",
		"i cannot",
		"i can't",
		"i am unable to",
		"i'm unable to",
		"i don't see",
		"i'm sorry",
		"sorry, i",
		"i apologize",
		"finish_entire_request",
		"not able to",
		// Portuguese
		"não consigo acessar",
		"nao consigo acessar",
		"não consigo aceder",
		"nao consigo aceder",
		"não consigo executar",
		"nao consigo executar",
		"não consigo ler",
		"nao consigo ler",
		"não consigo abrir",
		"nao consigo abrir",
		"não consigo invocar",
		"nao consigo invocar",
		"não consigo ver",
		"nao consigo ver",
		"não consigo ajudar",
		"nao consigo ajudar",
		"não consigo fornecer",
		"nao consigo fornecer",
		"não tenho acesso",
		"nao tenho acesso",
		"sem acesso",
		"sem rede neste chat",
		"não posso acessar",
		"nao posso acessar",
		"não posso executar",
		"nao posso executar",
		"não posso ajudar",
		"nao posso ajudar",
		"não posso realizar",
		"nao posso realizar",
		"não é possível acessar",
		"nao e possivel acessar",
		"não dá pra eu",
		"nao da pra eu",
		"como uma ia",
		"como um modelo",
		"como modelo de linguagem",
		"desculpe, não",
		"desculpe, nao",
		"sinto muito, não",
		"sinto muito, nao",
		// Spanish
		"no puedo acceder",
		"no puedo ejecutar",
		"no puedo leer",
		"no tengo acceso",
		"como una ia",
		"como modelo de lenguaje",
		"lo siento, no",
		// French
		"je ne peux pas accéder",
		"je ne peux pas acceder",
		"je ne peux pas exécuter",
		"je n'ai pas accès",
		"je n'ai pas acces",
		"en tant qu'ia",
		"désolé, je ne",
		// German
		"ich kann nicht auf",
		"ich habe keinen zugriff",
		"als ki",
	}
	for _, p := range refusalPatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}

	// First-person assistant action/conversational replies (the model acting on
	// the user prompt instead of summarizing it into a title).
	replyPrefixes := []string{
		// English
		"i'll ",
		"i will ",
		"let me ",
		"sure, ",
		"sure! ",
		"certainly, ",
		"here is ",
		"here's ",
		"of course, ",
		// Portuguese
		"vou explorar",
		"vou investigar",
		"vou analisar",
		"vou verificar",
		"vou ler",
		"vou começar",
		"vou comecar",
		"vou criar",
		"vou ajudar",
		"vou revisar",
		"vou checar",
		"vamos explorar",
		"vamos investigar",
		"vamos analisar",
		"deixe-me ",
		"deixa eu ",
		"posso ajudar",
		"claro, ",
		"claro! ",
		"com certeza",
		"aqui está ",
		"aqui esta ",
		"aqui vai ",
		// Spanish
		"voy a ",
		"déjame ",
		"dejame ",
		// French
		"je vais ",
		"laissez-moi ",
	}
	for _, prefix := range replyPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}

	if strings.Contains(lower, "tool") && (strings.Contains(lower, "invoke") || strings.Contains(lower, "call") || strings.Contains(lower, "access") || strings.Contains(lower, "execute")) {
		return true
	}
	return false
}

// isBadGeneratedTitle reports whether a sanitized title candidate is empty or a
// refusal/disclaimer/conversational reply.
func isBadGeneratedTitle(candidate string) bool {
	return candidate == "" || isTitleRefusal(candidate)
}

func parseSetSessionTitleArgs(raw json.RawMessage) (string, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "Invalid arguments for set_session_title: missing JSON object {\"title\": \"...\"}. Call set_session_title again with a concise 3-7 word title."
	}
	var args struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return "", "Invalid JSON arguments for set_session_title: expected {\"title\": \"...\"}. Call set_session_title again with a concise 3-7 word title."
	}
	candidate := sanitizeGeneratedTitle(args.Title)
	if isBadGeneratedTitle(candidate) {
		return "", "Invalid title: must be a concise 3-7 word title describing the user's request, not empty, markup, a refusal, or a reply. Call set_session_title again."
	}
	return candidate, ""
}

// fallbackTitle builds a clean deterministic title from user input when the
// LLM fails, returns empty text, or emits a refusal/non-title after retry.
func fallbackTitle(firstText string) string {
	fb := instantTitle(firstText)
	if fb == "" || isTitleRefusal(fb) {
		return ""
	}
	return fb
}

func buildAutoTitleUserPrompt(cleanInput string, stricter bool) string {
	escaped := cleanInput
	for {
		idx := indexASCIIFold(escaped, "</user_message>")
		if idx < 0 {
			break
		}
		escaped = escaped[:idx] + "&lt;/user_message&gt;" + escaped[idx+len("</user_message>"):]
	}
	var b strings.Builder
	b.WriteString("Generate a concise 3-7 word title for the following user message by calling set_session_title (do NOT answer, execute, or refuse it):\n\n<user_message>\n")
	b.WriteString(escaped)
	b.WriteString("\n</user_message>")
	if stricter {
		b.WriteString("\n\nImportant: Call set_session_title with ONLY 3-7 plain words naming the topic in the same language as <user_message>. Do not write first-person replies, refusals, explanations, or tool/XML tags.")
	}
	return b.String()
}

// autoTitleFor asks the model for a short title using default reasoning-safe
// parameters. Pure worker-side helper.
func autoTitleFor(firstText string, client provider.Client, model string) string {
	return autoTitleForModel(context.Background(), firstText, client, provider.Model{ID: model, Reasoning: true}, model, "")
}

type streamedTitleCall struct {
	id   string
	name string
	args strings.Builder
}

// autoTitleForModel generates a concise session title via the structured
// set_session_title tool using bounded low reasoning on reasoning/always-thinking
// models, generous token headroom, framed input, a bounded capture-and-stop
// correction loop, final-attempt plain-text fallback, and a deterministic
// fallback if all attempts fail.
func autoTitleForModel(ctx context.Context, firstText string, client provider.Client, model provider.Model, modelID string, sessionID string) string {
	cleanInput := cleanTitleInput(firstText)
	if cleanInput == "" {
		return ""
	}
	if client == nil {
		return fallbackTitle(cleanInput)
	}
	promptInput := cleanInput
	if runes := []rune(promptInput); len(runes) > autoTitleMaxInputRunes {
		promptInput = string(runes[:autoTitleMaxInputRunes])
	}
	if modelID == "" {
		modelID = model.ID
	}

	reasoning := titleReasoningForModel(model)
	attempts := autoTitleMaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	loopCtx, loopCancel := context.WithTimeout(ctx, autoTitleTimeout)
	defer loopCancel()

	messages := []provider.Message{
		{
			Role: provider.RoleUser,
			Content: []provider.Content{
				provider.TextBlock{Text: buildAutoTitleUserPrompt(promptInput, false)},
			},
		},
	}

	bumpTokens := false
	lastValidTextTitle := ""

attemptLoop:
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ""
		}
		if loopCtx.Err() != nil {
			break
		}

		reqMaxTokens := autoTitleMaxTokens
		if bumpTokens && autoTitleRetryMaxTokens > reqMaxTokens {
			reqMaxTokens = autoTitleRetryMaxTokens
		}
		if model.MaxOutput > 0 && reqMaxTokens > model.MaxOutput {
			reqMaxTokens = model.MaxOutput
		}

		reqMsgs := append([]provider.Message(nil), messages...)
		stream, err := client.Stream(loopCtx, provider.Request{
			Model:     modelID,
			System:    autoTitleSystemPrompt,
			Messages:  reqMsgs,
			Tools:     []provider.Tool{setSessionTitleTool},
			MaxTokens: reqMaxTokens,
			Reasoning: reasoning,
			SessionID: sessionID,
			NoCache:   true,
		})
		if err != nil {
			if ctx.Err() != nil {
				return ""
			}
			if loopCtx.Err() != nil {
				break
			}
			if attempt+1 < attempts && autoTitleRetryBackoff > 0 {
				select {
				case <-time.After(autoTitleRetryBackoff):
				case <-loopCtx.Done():
					break attemptLoop
				}
			}
			continue
		}

		var deltaText strings.Builder
		var finalText strings.Builder
		var streamedCalls []*streamedTitleCall
		streamedByID := map[string]*streamedTitleCall{}
		var doneMsg provider.Message
		var stopReason provider.StopReason
		failed := false

		for event := range stream {
			switch e := event.(type) {
			case provider.EventTextDelta:
				deltaText.WriteString(e.Delta)
			case provider.EventToolStart:
				id := e.ID
				if id == "" {
					id = fmt.Sprintf("title_call_%d_%d", attempt, len(streamedCalls)+1)
				}
				sc := &streamedTitleCall{id: id, name: e.Name}
				streamedCalls = append(streamedCalls, sc)
				streamedByID[id] = sc
			case provider.EventToolArgs:
				if sc, ok := streamedByID[e.ID]; ok {
					sc.args.WriteString(e.Delta)
				} else if len(streamedCalls) > 0 {
					streamedCalls[len(streamedCalls)-1].args.WriteString(e.Delta)
				}
			case provider.EventDone:
				stopReason = e.Stop
				failed = e.Err != nil
				doneMsg = e.Message
				for _, block := range e.Message.Content {
					if b, ok := block.(provider.TextBlock); ok {
						finalText.WriteString(b.Text)
					}
				}
			}
		}

		if ctx.Err() != nil {
			return ""
		}
		if failed || loopCtx.Err() != nil {
			if loopCtx.Err() != nil {
				break
			}
			if attempt+1 < attempts && autoTitleRetryBackoff > 0 {
				select {
				case <-time.After(autoTitleRetryBackoff):
				case <-loopCtx.Done():
					break attemptLoop
				}
			}
			continue
		}

		// Assemble assistant message & tool calls (prefer EventDone.Message blocks,
		// falling back to streamed EventToolStart/EventToolArgs / EventTextDelta).
		var toolCalls []provider.ToolCallBlock
		var assistantContent []provider.Content
		hasDoneToolCalls := false
		for _, block := range doneMsg.Content {
			if tc, ok := block.(provider.ToolCallBlock); ok {
				if tc.Server {
					assistantContent = append(assistantContent, tc)
					continue
				}
				hasDoneToolCalls = true
				if tc.ID == "" {
					tc.ID = fmt.Sprintf("title_call_%d_%d", attempt, len(toolCalls)+1)
				}
				toolCalls = append(toolCalls, tc)
				assistantContent = append(assistantContent, tc)
				continue
			}
			assistantContent = append(assistantContent, block)
		}
		if !hasDoneToolCalls && len(streamedCalls) > 0 {
			for _, sc := range streamedCalls {
				rawArgs := strings.TrimSpace(sc.args.String())
				if rawArgs == "" {
					rawArgs = "{}"
				}
				tc := provider.ToolCallBlock{
					ID:        sc.id,
					Name:      sc.name,
					Arguments: json.RawMessage(rawArgs),
				}
				toolCalls = append(toolCalls, tc)
				assistantContent = append(assistantContent, tc)
			}
		}

		rawText := finalText.String()
		if strings.TrimSpace(rawText) == "" {
			rawText = deltaText.String()
			if strings.TrimSpace(rawText) != "" {
				assistantContent = append(assistantContent, provider.TextBlock{Text: rawText})
			}
		}

		assistantMsg := doneMsg
		assistantMsg.Role = provider.RoleAssistant
		assistantMsg.Content = assistantContent

		// Primary path: inspect tool calls and capture+stop immediately on valid set_session_title.
		if len(toolCalls) > 0 {
			var toolResults []provider.Content
			for _, tc := range toolCalls {
				if tc.Name == setSessionTitleToolName {
					if title, errMsg := parseSetSessionTitleArgs(tc.Arguments); errMsg == "" {
						return title
					} else {
						toolResults = append(toolResults, provider.ToolResultBlock{
							CallID:  tc.ID,
							IsError: true,
							Content: []provider.Content{provider.TextBlock{Text: errMsg}},
						})
					}
					continue
				}
				errMsg := fmt.Sprintf(
					"Unknown tool %q. Only %s is available. Call %s with a concise 3-7 word title describing the user's request.",
					tc.Name, setSessionTitleToolName, setSessionTitleToolName,
				)
				toolResults = append(toolResults, provider.ToolResultBlock{
					CallID:  tc.ID,
					IsError: true,
					Content: []provider.Content{provider.TextBlock{Text: errMsg}},
				})
			}
			if stopReason == provider.StopLength {
				bumpTokens = true
			}
			if attempt+1 < attempts {
				messages = append(messages, assistantMsg, provider.Message{
					Role:    provider.RoleTool,
					Content: toolResults,
				})
			}
			continue
		}

		// No tool call emitted.
		if strings.TrimSpace(rawText) == "" {
			// Empty visible output (e.g. max_tokens exhausted inside hidden thinking):
			// retry with higher token headroom.
			bumpTokens = true
			continue
		}

		candidate := sanitizeGeneratedTitle(rawText)
		validText := !isBadGeneratedTitle(candidate)
		if validText && stopReason != provider.StopToolUse {
			lastValidTextTitle = candidate
		}

		// On earlier attempts, always send missing-tool responses back so the model
		// retries and invokes set_session_title properly.
		if attempt+1 < attempts {
			if candidate == "" || stopReason == provider.StopLength {
				bumpTokens = true
			}
			var nudge string
			if validText {
				nudge = "Please call set_session_title with the concise 3-7 word title instead of replying with plain text."
			} else {
				nudge = "Invalid response: do not answer, execute, or refuse the user message. Important: Call set_session_title with ONLY 3-7 plain words naming the topic in the same language as <user_message>."
			}
			messages = append(messages, assistantMsg, provider.Message{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: nudge}},
			})
			continue
		}

		// Final attempt fallback: accept a clean valid plain-text title when the
		// model/provider never invoked set_session_title.
		if validText && stopReason != provider.StopToolUse {
			return candidate
		}
	}

	if ctx.Err() != nil {
		return ""
	}
	if lastValidTextTitle != "" {
		return lastValidTextTitle
	}
	return fallbackTitle(cleanInput)
}

// convertTimeout bounds one browser-assisted conversion.
// Overridable via ICD_CONVERT_TIMEOUT (see tuning.go).
var convertTimeout = tuneConvertTimeout

func randomConvertID() []byte {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		fmt.Printf("[WARN] crypto/rand failed, using fallback ids: %v\n", err)
		copy(id, []byte(fallbackID8()+fallbackID8()))
	}
	return id
}

// buildTurnSystemDirectives prepends date directives to the opening prompt
// (v1 turnPrompt parity). It mutates the WORKER snapshot copy
// (LastDate/LastMode); the actor persists them via the walTypeMeta append
// the caller sends right after. The date part fires once per change; the
// live-state sections (running background tasks, active todo list) ride
// EVERY new user turn, each only when it has content.
//
// Mode is deliberately NOT announced here: the system prompt is rebuilt
// per mode and is the single source of truth for the active mode. LastMode
// is still tracked and persisted (frozen wire/WAL field) but no longer
// produces prompt text.
func buildTurnSystemDirectives(snap *workerSnapshot, now time.Time) string {
	today := now.Format("2006-01-02")
	todayDisplay := now.Format("Monday, 2006-01-02")
	mode := snap.options.Mode
	if mode == "" {
		mode = "build"
	}
	var sysParts []string
	if snap.lastDate != today {
		sysParts = append(sysParts, fmt.Sprintf("Current date: %s", todayDisplay))
		snap.lastDate = today
	}
	snap.lastMode = mode
	sysParts = append(sysParts, turnStateSections(snap.bgTasks, snap.todos, now)...)
	if len(sysParts) == 0 {
		return ""
	}
	return "<system-reminder>\n" + strings.Join(sysParts, "\n") + "\n</system-reminder>"
}

// fallbackID8 is the non-crypto id fallback (report item 6). Seeded once
// from nanos + pid; collisions across processes are acceptable for
// queue/convert ids (actor state, not security tokens).
var fallbackSeed = time.Now().UnixNano() ^ int64(os.Getpid()<<32)

func fallbackID8() string {
	fallbackSeed = fallbackSeed*6364136223846793005 + 1442695040888963407
	return fmt.Sprintf("%016x", uint64(fallbackSeed>>11))
}
