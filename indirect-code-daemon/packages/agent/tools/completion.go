package tools

import (
	"context"
	"encoding/json"
	"strings"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// FinishEntireRequestTool is the ONLY way a turn ends with a user-visible
// message. There is no second, near-synonymous completion tool: plan, build
// and learning modes all expose this same name and differ only in the
// description variant selected by Mode ("", "build", "learning" and "plan"
// are accepted; anything else falls back to the build text).
type FinishEntireRequestTool struct {
	// OnFinish runs before the tool reports success (it records the turn as
	// completed). It is required in practice: without it the turn does not
	// end.
	OnFinish func() error
	// IncompleteCheck, when set, runs before OnFinish. A non-empty
	// return BLOCKS the finish: it becomes the tool error, OnFinish
	// does not run and the turn continues so the model can resolve
	// the block (open checklist items) and call again.
	IncompleteCheck func() string
	Mode            string
}

// finishArgs is the model-facing argument set. There are no aliases or
// fallbacks: final_message_to_user is the one and only accepted key.
type finishArgs struct {
	FinalMessageToUser string `json:"final_message_to_user"`
}

const finishArgsJSON = `{"type":"object","properties":{"final_message_to_user":{"type":"string","description":"The complete final answer delivered to the user when the turn finishes (Markdown). Free conversational text outside tools is discarded and private working_notes are never shown (only checkpoint status updates and message_user appear mid-turn). Write the full answer here — what changed and where, how it was validated, and anything the user must know or do next."}},"required":["final_message_to_user"]}`

func (*FinishEntireRequestTool) Name() string { return "finish_entire_request" }

// Description is mode-dependent: Build/Learning report finished work, Plan
// reports a finished plan for review.
func (t *FinishEntireRequestTool) Description() string {
	switch t.Mode {
	case "plan":
		return "Finish the turn and hand your implementation plan to the user for review. Call this tool when the relevant files and interfaces are verified and the plan is concrete and decision-complete — never between plan steps or while a blocking clarification is still pending. Put the complete final plan in final_message_to_user: free conversational text outside tools is discarded and private working_notes are never shown (only checkpoint status updates and message_user appear mid-turn)."
	case "learning":
		return "Finish the turn and deliver your report to the learner. Call this tool once, when the current checks are verified and your guidance is ready — never between steps. Put the complete final report in final_message_to_user: what you read, tested and verified, your observations, hints and the next guiding question — never the solution itself. Free conversational text outside tools is discarded and private working_notes are never shown (only checkpoint status updates and message_user appear mid-turn)."
	case "swarm":
		return "Finish the current coordinator turn and deliver your message to the user. In Swarm mode, use this tool to send a concise kickoff (including [Open Swarm Board](swarm:board)), post a concise 1-paragraph mid-swarm progress update (which parks you at zero tokens while workers execute), ask a blocking decision, or deliver the final verified result. Before delivering the final result of a completed swarm: verify all active workers finished cleanly, integrate isolated workspaces before killing workers, and post a final [done] summary (with no @mention) on the board so the monitor goes dormant. Answering the user already parks you at zero tokens — never call swarm_wait as the coordinator."
	default:
		return "Finish the turn and deliver your answer to the user. Call this tool once when the request is complete — all requested changes implemented and validated — immediately when the user only asked a question, or with a concise 1-paragraph progress update when handing back control while background subagents are still running. Never call it after an intermediate step with no running subagents, while a checklist item is still open (unless subagents are actively working on it), or while dependent background shell tasks are still running; once verification is green, call it promptly rather than re-checking in circles. Put everything the user must know in final_message_to_user as the complete final answer delivered when the turn finishes: free conversational text outside tools is discarded and private working_notes are never shown (only checkpoint status updates and message_user appear mid-turn)."
	}
}

func (*FinishEntireRequestTool) Schema() json.RawMessage {
	return json.RawMessage(finishArgsJSON)
}

func (t *FinishEntireRequestTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args finishArgs
	_ = json.Unmarshal(raw, &args)
	message := strings.TrimSpace(args.FinalMessageToUser)
	if message == "" {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: "final_message_to_user is required: write the complete final answer for the user (Markdown). Free conversational text outside tools is discarded."}},
		}, nil
	}
	if t.IncompleteCheck != nil {
		if warning := strings.TrimSpace(t.IncompleteCheck()); warning != "" {
			return core.ToolResult{
				IsError: true,
				Content: []provider.Content{provider.TextBlock{Text: warning}},
			}, nil
		}
	}
	if t.OnFinish != nil {
		if err := t.OnFinish(); err != nil {
			return core.ToolResult{}, err
		}
	}
	const done = "Request finished; final_message_to_user delivered to the user."
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: done}},
		Attrs:   []core.Attr{{Key: "info", Value: done}},
	}, nil
}
