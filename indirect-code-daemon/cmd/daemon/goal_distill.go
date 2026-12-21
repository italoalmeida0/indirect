package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// Goal distiller configuration (vars so unit tests can shorten timeouts/backoff).
var (
	goalDistillTimeout        = 60 * time.Second
	goalDistillRetryBackoff   = 250 * time.Millisecond
	goalDistillMaxAttempts    = 3
	goalDistillMaxTokens      = 4096
	goalDistillRetryMaxTokens = 6144
	goalDistillMaxInputRunes  = 6000
	goalObjectiveMaxRunes     = 420
	goalNotesMaxRunes         = 1000
)

const (
	setGoalDefinitionToolName    = "set_goal_definition"
	askGoalClarificationToolName = "ask_goal_clarification"
)

var setGoalDefinitionTool = provider.Tool{
	Name:        setGoalDefinitionToolName,
	Description: "Record the distilled concise goal objective and verifiable completion criteria in the exact same language the user wrote (never translate into English or another language).",
	Schema: json.RawMessage(`{
		"type":"object",
		"properties":{
			"objective":{"type":"string","description":"Concise 1-2 sentence distilled objective written in the user's original language (never copy long raw prompts verbatim)."},
			"completion_criteria":{
				"type":"array",
				"minItems":1,
				"maxItems":12,
				"items":{"type":"string"},
				"description":"Concrete, verifiable acceptance criteria proving the goal is 100% done, written in the user's original language."
			},
			"notes":{"type":"string","description":"Optional brief constraints, scope boundaries, or user preferences, written in the user's original language."}
		},
		"required":["objective","completion_criteria"],
		"additionalProperties":false
	}`),
}

var askGoalClarificationTool = provider.Tool{
	Name:        askGoalClarificationToolName,
	Description: "Ask 1-4 brief clarifying questions in the user's original language (never translate into English or another language) ONLY when the user's goal or success criteria are genuinely ambiguous or underspecified.",
	Schema: json.RawMessage(`{
		"type":"object",
		"properties":{
			"questions":{
				"type":"array",
				"minItems":1,
				"maxItems":4,
				"items":{
					"type":"object",
					"properties":{
						"header":{"type":"string","description":"Short 1-3 word header label in the user's original language."},
						"question":{"type":"string","description":"Focused clarifying question in the user's original language."},
						"options":{
							"type":"array",
							"minItems":2,
							"maxItems":6,
							"items":{"type":"string"},
							"description":"Concrete selectable options in the user's original language."
						},
						"multi_select":{"type":"boolean","description":"Allow selecting multiple options."}
					},
					"required":["question","options"],
					"additionalProperties":false
				}
			}
		},
		"required":["questions"],
		"additionalProperties":false
	}`),
}

const goalDistillSystemPromptAllowClarify = `You are a fast Goal Mode distiller.
Read the user's goal prompt (and any prior goal when updating) and choose ONE structured tool call:
1. Call set_goal_definition when the goal is clear enough to act on (this is the common default — prefer proceeding immediately on clear requests).
   - objective: crisp 1-2 sentence summary of the desired outcome (NEVER copy giant raw prompts verbatim).
   - completion_criteria: 1-8 concrete, verifiable acceptance criteria (observable files, tests, behaviors, outputs).
   - notes: optional brief constraints or preferences.
2. Call ask_goal_clarification ONLY when critical ambiguity or missing success criteria would otherwise cause the wrong implementation or wasted work. Ask at most 1-3 concise multiple-choice questions with concrete options.

Rules:
- ALWAYS respond via a tool call (set_goal_definition or ask_goal_clarification).
- Do NOT execute, implement, or answer the user's task yourself.
- Language (STRICT): Detect the language the user wrote in <user_goal_prompt> and write EVERY field strictly in that exact same language — including objective, completion_criteria, notes, and (when clarifying) every header, question, and selectable option. NEVER translate the goal or questions into English or another language.
- Keep objective concise.`

const goalDistillSystemPromptMustDefine = `You are a fast Goal Mode distiller.
Read the user's goal prompt, any prior goal, and any clarification answers, and call set_goal_definition.
- objective: crisp 1-2 sentence summary of the desired outcome (NEVER copy giant raw prompts verbatim).
- completion_criteria: 1-8 concrete, verifiable acceptance criteria (observable files, tests, behaviors, outputs).
- notes: optional brief constraints or preferences.

Rules:
- ALWAYS call set_goal_definition. Do NOT ask further questions and do NOT answer or execute the task yourself.
- Language (STRICT): Detect the language the user wrote in <user_goal_prompt> and write EVERY field (objective, completion_criteria, notes) strictly in that exact same language. NEVER translate the goal into English or another language.
- Keep objective concise.`

const appBuilderGoalDistillSystemPromptAllowClarify = `You are a fast App Studio Goal distiller for Personal Apps.
Read the user's app request (plus any existing app context or prior goal when editing) and choose ONE structured tool call:
1. Call set_goal_definition when the request is clear enough to design and build right away (prefer proceeding immediately whenever the request is clear!).
   - objective: crisp 1-2 sentence summary of the personal app or upgrade to build (NEVER copy long raw prompts verbatim).
   - completion_criteria: 3-10 concrete, ambitious, verifiable acceptance criteria calibrated to the FULL allocated Time budget (e.g. for 15m, 30m, or 1h+, specify rich core systems, deep interactive functionality, visual craft & responsiveness, real persistence/edge cases, and complete verification). NEVER dumb down a complex request (such as an RPG, voxel sandbox, ERP, dashboard, or media/video app) into a toy prototype!
   - ALWAYS include concrete app verification criteria: backend tests via app_backend_test (when a backend is needed), interactive UI and user-flow tests via app_frontend_lint with real test assertions, and a verified live deployment via app_deploy.
   - notes: optional brief product preferences, visual direction, or scope boundaries.
2. Call ask_goal_clarification ONLY when genuine product/experience ambiguity would risk building the wrong app.
   - Ask 1-3 concise, warm, plain-language product/experience questions with concrete options (e.g. core style, key workflow, visual vibe, or feature focus).
   - ZERO technical jargon! NEVER ask about React, QuickJS, CSS frameworks, RPC protocols, databases, or internal architecture.

Rules:
- ALWAYS respond via a tool call (set_goal_definition or ask_goal_clarification).
- Do NOT implement or answer the request yourself.
- Language (STRICT): Detect the exact language the user wrote in <user_goal_prompt> and write EVERY field strictly in that exact same language — including objective, completion_criteria, notes, and (when clarifying) every header, question, and selectable option. NEVER translate into English or another language.
- Keep objective concise.`

const appBuilderGoalDistillSystemPromptMustDefine = `You are a fast App Studio Goal distiller for Personal Apps.
Read the user's app request, any existing app context, any prior goal, and any clarification answers, and call set_goal_definition.
- objective: crisp 1-2 sentence summary of the personal app or upgrade to build (NEVER copy long raw prompts verbatim).
- completion_criteria: 3-10 concrete, ambitious, verifiable acceptance criteria calibrated to the FULL allocated Time budget (e.g. for 15m, 30m, or 1h+, specify rich core systems, deep interactive functionality, visual craft & responsiveness, real persistence/edge cases, and complete verification). NEVER dumb down a complex request (such as an RPG, voxel sandbox, ERP, dashboard, or media/video app) into a toy prototype!
- ALWAYS include concrete app verification criteria: backend tests via app_backend_test (when a backend is needed), interactive UI and user-flow tests via app_frontend_lint with real test assertions, and a verified live deployment via app_deploy.
- notes: optional brief product preferences, visual direction, or scope boundaries (zero technical jargon).

Rules:
- ALWAYS call set_goal_definition. Do NOT ask further questions and do NOT implement or answer the request yourself.
- Language (STRICT): Detect the exact language the user wrote in <user_goal_prompt> and write EVERY field (objective, completion_criteria, notes) strictly in that exact same language. NEVER translate into English or another language.
- Keep objective concise.`

// goalDistillQA pairs one clarification question with the user's selected answer(s).
type goalDistillQA struct {
	Question string
	Answers  []string
}

type goalDistillInput struct {
	RawPrompt          string
	PriorGoal          *core.GoalState
	Clarifications     []goalDistillQA
	AllowClarification bool
	HasDeadline        bool
	DeadlineSummary    string
	IsAppBuilder       bool
	AppContext         string
}

type goalDefinition struct {
	Objective          string
	CompletionCriteria []string
	Notes              string
}

type goalDistillResult struct {
	Definition    *goalDefinition
	Clarification *tools.QuestionRequest
	Fallback      bool
}

func truncateGoalText(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	cut := maxRunes
	minCut := maxRunes / 2
	for i := maxRunes; i >= minCut; i-- {
		if i < len(runes) && runes[i] == ' ' {
			cut = i
			break
		}
	}
	return strings.TrimSpace(string(runes[:cut])) + "…"
}

func parseSetGoalDefinitionArgs(raw json.RawMessage) (*goalDefinition, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, "Missing JSON arguments for set_goal_definition. Provide {\"objective\": \"...\", \"completion_criteria\": [\"...\"]}."
	}
	var args struct {
		Objective          string   `json:"objective"`
		CompletionCriteria []string `json:"completion_criteria"`
		Notes              string   `json:"notes"`
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, "Invalid JSON arguments for set_goal_definition. Provide {\"objective\": \"...\", \"completion_criteria\": [\"...\"]}."
	}
	obj := truncateGoalText(args.Objective, goalObjectiveMaxRunes)
	if obj == "" {
		return nil, "Invalid set_goal_definition: 'objective' must be a non-empty concise summary."
	}
	seen := map[string]bool{}
	var criteria []string
	for _, c := range args.CompletionCriteria {
		clean := truncateGoalText(c, 320)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		seen[key] = true
		criteria = append(criteria, clean)
		if len(criteria) >= 12 {
			break
		}
	}
	if len(criteria) == 0 {
		return nil, "Invalid set_goal_definition: provide at least 1 concrete verifiable entry in 'completion_criteria'."
	}
	notes := truncateGoalText(args.Notes, goalNotesMaxRunes)
	return &goalDefinition{
		Objective:          obj,
		CompletionCriteria: criteria,
		Notes:              notes,
	}, ""
}

func parseAskGoalClarificationArgs(raw json.RawMessage) (*tools.QuestionRequest, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, "Missing JSON arguments for ask_goal_clarification. Provide {\"questions\": [{\"question\": \"...\", \"options\": [\"...\", \"...\"]}]}."
	}
	var args struct {
		Questions []struct {
			Header      string            `json:"header"`
			Question    string            `json:"question"`
			Options     []json.RawMessage `json:"options"`
			MultiSelect bool              `json:"multi_select"`
			Multiple    bool              `json:"multiple"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, "Invalid JSON arguments for ask_goal_clarification."
	}
	if len(args.Questions) < 1 || len(args.Questions) > 4 {
		return nil, "ask_goal_clarification requires between 1 and 4 questions."
	}
	req := &tools.QuestionRequest{
		Questions: make([]tools.Question, 0, len(args.Questions)),
	}
	for i, q := range args.Questions {
		qText := strings.TrimSpace(q.Question)
		if qText == "" {
			return nil, fmt.Sprintf("ask_goal_clarification: question %d has empty text.", i+1)
		}
		header := strings.TrimSpace(q.Header)
		if header == "" {
			header = fmt.Sprintf("Goal %d", i+1)
		}
		if len(header) > 100 {
			header = truncateGoalText(header, 40)
		}
		var opts []tools.QuestionOption
		seenOpt := map[string]bool{}
		for _, rawOpt := range q.Options {
			var asStr string
			var opt tools.QuestionOption
			if json.Unmarshal(rawOpt, &asStr) == nil {
				opt.Label = strings.TrimSpace(asStr)
			} else {
				_ = json.Unmarshal(rawOpt, &opt)
				opt.Label = strings.TrimSpace(opt.Label)
				opt.Description = strings.TrimSpace(opt.Description)
			}
			if opt.Label == "" {
				continue
			}
			if len(opt.Label) > 200 {
				opt.Label = truncateGoalText(opt.Label, 120)
			}
			key := strings.ToLower(opt.Label)
			if seenOpt[key] {
				continue
			}
			seenOpt[key] = true
			opts = append(opts, opt)
			if len(opts) >= 8 {
				break
			}
		}
		if len(opts) < 2 {
			return nil, fmt.Sprintf("ask_goal_clarification: question %d must provide at least 2 distinct options.", i+1)
		}
		req.Questions = append(req.Questions, tools.Question{
			Header:      header,
			Question:    qText,
			Options:     opts,
			Multiple:    q.MultiSelect || q.Multiple,
			DecideLater: true,
		})
	}
	if err := req.Validate(); err != nil {
		return nil, fmt.Sprintf("ask_goal_clarification validation failed: %v", err)
	}
	return req, ""
}

func buildGoalDistillUserPrompt(in goalDistillInput) string {
	var b strings.Builder
	if in.IsAppBuilder && strings.TrimSpace(in.AppContext) != "" {
		appCtx := strings.TrimSpace(in.AppContext)
		if runes := []rune(appCtx); len(runes) > 3500 {
			appCtx = string(runes[:3500]) + "…"
		}
		b.WriteString("<existing_app_context>\n")
		b.WriteString(appCtx)
		b.WriteString("\n</existing_app_context>\n\n")
	}
	if in.PriorGoal != nil && strings.TrimSpace(in.PriorGoal.Objective) != "" {
		b.WriteString("<prior_goal>\n")
		fmt.Fprintf(&b, "Objective: %s\n", strings.TrimSpace(in.PriorGoal.Objective))
		if len(in.PriorGoal.CompletionCriteria) > 0 {
			b.WriteString("Completion criteria:\n")
			for i, c := range in.PriorGoal.CompletionCriteria {
				fmt.Fprintf(&b, "%d. %s\n", i+1, c)
			}
		}
		if strings.TrimSpace(in.PriorGoal.Notes) != "" {
			fmt.Fprintf(&b, "Notes: %s\n", strings.TrimSpace(in.PriorGoal.Notes))
		}
		b.WriteString("</prior_goal>\n\n")
	}
	raw := strings.TrimSpace(in.RawPrompt)
	if runes := []rune(raw); len(runes) > goalDistillMaxInputRunes {
		raw = string(runes[:goalDistillMaxInputRunes]) + "…"
	}
	if in.PriorGoal != nil && strings.TrimSpace(in.PriorGoal.Objective) != "" {
		b.WriteString("Update the prior goal using the user's new instructions below:\n\n")
	} else {
		b.WriteString("Distill the user's goal prompt below:\n\n")
	}
	b.WriteString("<user_goal_prompt>\n")
	b.WriteString(raw)
	b.WriteString("\n</user_goal_prompt>")
	if in.HasDeadline && strings.TrimSpace(in.DeadlineSummary) != "" {
		fmt.Fprintf(&b, "\n\nTime budget: %s", strings.TrimSpace(in.DeadlineSummary))
	}
	if len(in.Clarifications) > 0 {
		b.WriteString("\n\n<clarification_answers>\n")
		for _, qa := range in.Clarifications {
			fmt.Fprintf(&b, "- Q: %s\n  A: %s\n", strings.TrimSpace(qa.Question), strings.Join(qa.Answers, ", "))
		}
		b.WriteString("</clarification_answers>")
	}
	return b.String()
}

func fallbackGoalDefinition(in goalDistillInput) *goalDefinition {
	obj := truncateGoalText(in.RawPrompt, 240)
	if obj == "" && in.PriorGoal != nil {
		obj = truncateGoalText(in.PriorGoal.Objective, 240)
	}
	if obj == "" {
		obj = "Complete the requested task"
	}
	var criteria []string
	if in.PriorGoal != nil && len(in.PriorGoal.CompletionCriteria) > 0 && strings.TrimSpace(in.RawPrompt) == "" {
		criteria = append([]string(nil), in.PriorGoal.CompletionCriteria...)
	} else if in.IsAppBuilder {
		criteria = []string{
			"Deliver a complete, polished, responsive personal app fulfilling every requirement in the prompt",
			"Verify backend endpoints with app_backend_test (when backend is used) and interactive UI flows with app_frontend_lint",
			"Deploy the verified app cleanly with app_deploy before concluding",
		}
	} else {
		criteria = []string{
			"Deliver all requirements stated in the user's goal prompt",
			"Verify correctness with concrete checks or tests before concluding",
		}
	}
	var notes string
	if len(in.Clarifications) > 0 {
		var parts []string
		for _, qa := range in.Clarifications {
			parts = append(parts, fmt.Sprintf("%s -> %s", strings.TrimSpace(qa.Question), strings.Join(qa.Answers, ", ")))
		}
		notes = truncateGoalText(strings.Join(parts, "; "), goalNotesMaxRunes)
	}
	return &goalDefinition{
		Objective:          obj,
		CompletionCriteria: criteria,
		Notes:              notes,
	}
}

// distillGoal runs the fast low-reasoning Goal Distiller LLM call using default
// `auto` tool_choice (never forced) and a 3-step self-correction loop, matching
// the proven autoTitleForModel architecture in turn_support.go.
func distillGoal(ctx context.Context, client provider.Client, model provider.Model, modelID, sessionID string, in goalDistillInput) goalDistillResult {
	if client == nil {
		return goalDistillResult{Definition: fallbackGoalDefinition(in), Fallback: true}
	}
	if modelID == "" {
		modelID = model.ID
	}

	reasoning := titleReasoningForModel(model)
	attempts := goalDistillMaxAttempts
	if attempts < 1 {
		attempts = 1
	}

	sysPrompt := goalDistillSystemPromptMustDefine
	availTools := []provider.Tool{setGoalDefinitionTool}
	if in.IsAppBuilder {
		if in.AllowClarification {
			sysPrompt = appBuilderGoalDistillSystemPromptAllowClarify
			availTools = []provider.Tool{setGoalDefinitionTool, askGoalClarificationTool}
		} else {
			sysPrompt = appBuilderGoalDistillSystemPromptMustDefine
		}
	} else if in.AllowClarification {
		sysPrompt = goalDistillSystemPromptAllowClarify
		availTools = []provider.Tool{setGoalDefinitionTool, askGoalClarificationTool}
	}

	loopCtx, loopCancel := context.WithTimeout(ctx, goalDistillTimeout)
	defer loopCancel()

	messages := []provider.Message{
		{
			Role: provider.RoleUser,
			Content: []provider.Content{
				provider.TextBlock{Text: buildGoalDistillUserPrompt(in)},
			},
		},
	}

	bumpTokens := false

attemptLoop:
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return goalDistillResult{Definition: fallbackGoalDefinition(in), Fallback: true}
		}
		if loopCtx.Err() != nil {
			break
		}

		reqMaxTokens := goalDistillMaxTokens
		if bumpTokens && goalDistillRetryMaxTokens > reqMaxTokens {
			reqMaxTokens = goalDistillRetryMaxTokens
		}
		if model.MaxOutput > 0 && reqMaxTokens > model.MaxOutput {
			reqMaxTokens = model.MaxOutput
		}

		reqMsgs := append([]provider.Message(nil), messages...)
		stream, err := client.Stream(loopCtx, provider.Request{
			Model:     modelID,
			System:    sysPrompt,
			Messages:  reqMsgs,
			Tools:     availTools, // default auto tool_choice — NEVER forced
			MaxTokens: reqMaxTokens,
			Reasoning: reasoning,
			SessionID: sessionID,
			NoCache:   true,
		})
		if err != nil {
			if ctx.Err() != nil || loopCtx.Err() != nil {
				break
			}
			if attempt+1 < attempts && goalDistillRetryBackoff > 0 {
				select {
				case <-time.After(goalDistillRetryBackoff):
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
					id = fmt.Sprintf("goal_distill_%d_%d", attempt, len(streamedCalls)+1)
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

		if ctx.Err() != nil || loopCtx.Err() != nil {
			break
		}
		if failed {
			if attempt+1 < attempts && goalDistillRetryBackoff > 0 {
				select {
				case <-time.After(goalDistillRetryBackoff):
				case <-loopCtx.Done():
					break attemptLoop
				}
			}
			continue
		}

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
					tc.ID = fmt.Sprintf("goal_distill_%d_%d", attempt, len(toolCalls)+1)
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

		if len(toolCalls) > 0 {
			var toolResults []provider.Content
			for _, tc := range toolCalls {
				switch tc.Name {
				case setGoalDefinitionToolName:
					if def, errMsg := parseSetGoalDefinitionArgs(tc.Arguments); errMsg == "" {
						return goalDistillResult{Definition: def}
					} else {
						toolResults = append(toolResults, provider.ToolResultBlock{
							CallID:  tc.ID,
							IsError: true,
							Content: []provider.Content{provider.TextBlock{Text: errMsg}},
						})
					}
				case askGoalClarificationToolName:
					if !in.AllowClarification {
						toolResults = append(toolResults, provider.ToolResultBlock{
							CallID:  tc.ID,
							IsError: true,
							Content: []provider.Content{provider.TextBlock{Text: "Clarification is not allowed on this pass. Call set_goal_definition now."}},
						})
						continue
					}
					if qReq, errMsg := parseAskGoalClarificationArgs(tc.Arguments); errMsg == "" {
						return goalDistillResult{Clarification: qReq}
					} else {
						toolResults = append(toolResults, provider.ToolResultBlock{
							CallID:  tc.ID,
							IsError: true,
							Content: []provider.Content{provider.TextBlock{Text: errMsg}},
						})
					}
				default:
					allowedList := setGoalDefinitionToolName
					if in.AllowClarification {
						allowedList = setGoalDefinitionToolName + " or " + askGoalClarificationToolName
					}
					toolResults = append(toolResults, provider.ToolResultBlock{
						CallID:  tc.ID,
						IsError: true,
						Content: []provider.Content{provider.TextBlock{
							Text: fmt.Sprintf("Unknown tool %q. Only %s may be called.", tc.Name, allowedList),
						}},
					})
				}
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

		if strings.TrimSpace(rawText) == "" || stopReason == provider.StopLength {
			bumpTokens = true
		}
		if attempt+1 < attempts {
			nudge := "Please call set_goal_definition with concise 'objective' and verifiable 'completion_criteria' instead of replying in plain text."
			if in.AllowClarification {
				nudge = "Please call set_goal_definition (or ask_goal_clarification if genuinely ambiguous) instead of replying in plain text."
			}
			messages = append(messages, assistantMsg, provider.Message{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: nudge}},
			})
		}
	}

	return goalDistillResult{Definition: fallbackGoalDefinition(in), Fallback: true}
}
