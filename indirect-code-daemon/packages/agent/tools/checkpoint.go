package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// CheckpointTool records a concise user-facing progress delta (`status`) and
// compact private working memory (`working_notes`) kept in the transcript across
// compaction and cross-model switches.
type CheckpointTool struct {
	OnCheckpoint func(status, workingNotes string) error
}

// CheckpointArgs are the model-facing arguments of the checkpoint tool.
type CheckpointArgs struct {
	Status       string `json:"status"`
	WorkingNotes string `json:"working_notes"`
}

func (*CheckpointTool) Name() string { return "checkpoint" }

func (*CheckpointTool) Description() string {
	return "Record a concise progress checkpoint and save portable working memory. Call proactively at major phase transitions (after completing work steps) OR immediately when requested by a <system-warn> notice — you can call checkpoint in the SAME tool batch alongside your next work tools (zero extra turn cost). Two required args: 'status' — a concise user-facing progress delta (20-500 chars, ~1-2 sentences rendered as a live update bubble: ONLY what just changed or was verified plus the immediate next step, never recap earlier history) — and 'working_notes' — compact private working memory (short bullets) saved in your transcript (ONLY current/new verified file paths, symbols, commands/errors, active decisions, blockers, and immediate next step). 'working_notes' is never shown to the user; it is preserved across compaction and is essential when switching models mid-session where prior private thinking is invisible."
}

func (*CheckpointTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","description":"Concise user-facing progress delta (20-500 chars, ~1-2 sentences) rendered as a live update bubble. Include ONLY what just changed or was verified plus the immediate next step; never recap earlier history."},"working_notes":{"type":"string","description":"Compact private working memory (short bullets) saved in your transcript: ONLY current/new verified file paths, symbols, commands/errors, active decisions, blockers, and immediate next step. Never shown to the user; preserved across compaction and cross-model switches."}},"required":["status","working_notes"]}`)
}

func (*CheckpointTool) ToolConcurrencyClass(json.RawMessage) string { return "read" }

func (t *CheckpointTool) Execute(ctx context.Context, raw json.RawMessage, _ func(string)) (core.ToolResult, error) {
	var args CheckpointArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("invalid arguments for checkpoint: %v", err)}},
		}, nil
	}

	status := strings.TrimSpace(args.Status)
	notes := strings.TrimSpace(args.WorkingNotes)

	statusRunes := []rune(status)
	if len(statusRunes) < 20 {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("status is too short (must be at least 20 characters; received %d characters). Provide a concise 1-2 sentence progress delta of what just changed/verified and your immediate next step.", len(statusRunes))}},
		}, nil
	}
	if len(statusRunes) > 500 {
		status = string(statusRunes[:500]) + "…"
	}

	if notes == "" {
		return core.ToolResult{
			IsError: true,
			Content: []provider.Content{provider.TextBlock{Text: "working_notes is required: provide compact private working memory (verified file paths, symbols, commands/errors, active decisions, blockers, and immediate next step) so progress carries cleanly across next steps, compaction, and mid-session model switches."}},
		}, nil
	}

	if t != nil && t.OnCheckpoint != nil {
		if err := t.OnCheckpoint(status, notes); err != nil {
			return core.ToolResult{}, err
		}
	}

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: "Checkpoint saved. Continue your work."}},
		Attrs: []core.Attr{
			{Key: "info", Value: "Checkpoint saved."},
		},
	}, nil
}
