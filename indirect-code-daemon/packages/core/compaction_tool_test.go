package core

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"indirect/indirect-code-daemon/packages/provider"
)

func compactionToolEvents(model, callID, toolName, rawArgs string, usage provider.Usage) []provider.Event {
	evs := []provider.Event{
		provider.EventStart{Provider: "anthropic", Model: model},
		provider.EventToolStart{ID: callID, Name: toolName},
		provider.EventToolArgs{ID: callID, Delta: rawArgs},
		provider.EventToolEnd{ID: callID},
	}
	if usage != (provider.Usage{}) {
		evs = append(evs, provider.EventUsage{Usage: usage})
	}
	evs = append(evs, provider.EventDone{
		Stop: provider.StopToolUse,
		Message: provider.Message{
			Role: provider.RoleAssistant,
			Content: []provider.Content{
				provider.ToolCallBlock{
					ID:        callID,
					Name:      toolName,
					Arguments: json.RawMessage(rawArgs),
				},
			},
		},
	})
	return evs
}

func submitCompactionSummaryEvents(model, callID, summary string, usage provider.Usage) []provider.Event {
	raw, _ := json.Marshal(map[string]string{"summary": summary})
	return compactionToolEvents(model, callID, submitCompactionSummaryToolName, string(raw), usage)
}

func assertHasSubmitCompactionSummaryTool(t *testing.T, req provider.Request) {
	t.Helper()
	if len(req.Tools) != 1 || req.Tools[0].Name != submitCompactionSummaryToolName {
		t.Fatalf("expected single tool %q, got %+v", submitCompactionSummaryToolName, req.Tools)
	}
	var schema map[string]any
	if err := json.Unmarshal(req.Tools[0].Schema, &schema); err != nil {
		t.Fatalf("invalid tool schema JSON: %v", err)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("expected additionalProperties=false, got %#v", schema["additionalProperties"])
	}
	props, _ := schema["properties"].(map[string]any)
	sumProp, _ := props["summary"].(map[string]any)
	if sumProp == nil || sumProp["type"] != "string" {
		t.Fatalf("expected string summary property in schema, got %#v", schema)
	}
}

func TestCompactionStandaloneSubmitToolAndHighReasoning(t *testing.T) {
	t.Parallel()
	modelMeta := provider.Model{
		ID:                "deepseek-flash",
		Reasoning:         true,
		ReasoningLevelMap: map[string]string{"low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max"},
		ContextWindow:     524288,
		MaxOutput:         65536,
	}

	for _, tc := range []struct {
		name           string
		sessionReason  string
		agentMaxTokens int
		wantReqReason  string
		wantMaxTokens  int
		wantThinkType  string
		wantThinkBudg  int
		wantEffort     string
	}{
		{"low_elevates_to_high", "low", 64000, "high", 20480, "enabled", 16384, "high"},
		{"medium_elevates_to_high", "medium", 64000, "high", 20480, "enabled", 16384, "high"},
		{"high_stays_high", "high", 64000, "high", 20480, "enabled", 16384, "high"},
		{"max_maps_to_high", "max", 64000, "high", 20480, "enabled", 16384, "high"},
		{"clamped_to_agent_max_tokens", "high", 16384, "high", 16384, "enabled", 12288, "high"},
		{"disabled_empty_stays_off", "", 64000, "", 16384, "disabled", 0, ""},
		{"disabled_none_stays_off", "none", 64000, "", 16384, "disabled", 0, ""},
		{"disabled_off_stays_off", "off", 64000, "", 16384, "disabled", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqs []provider.Request
			client := &scriptedEventClient{
				handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
					reqs = append(reqs, req)
					return submitCompactionSummaryEvents(
						req.Model,
						"tc_sum_1",
						"## Goal\n- Preserve structured summary via tool.\n\n## Next Steps\n- Ship tests.",
						provider.Usage{InputTokens: 320, OutputTokens: 85},
					), nil
				},
			}
			a := NewAgent(client, "deepseek-flash", "sys", nil)
			a.Reasoning = tc.sessionReason
			a.MaxTokens = tc.agentMaxTokens

			got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize this era", nil)
			if err != nil || stopLen {
				t.Fatalf("runSummarizer: err=%v stopLen=%v", err, stopLen)
			}
			if !strings.Contains(got, "Preserve structured summary via tool.") {
				t.Fatalf("unexpected summary: %q", got)
			}
			if len(reqs) != 1 {
				t.Fatalf("expected 1 step (capture-and-stop immediately), got %d", len(reqs))
			}
			if usage.InputTokens != 320 || usage.OutputTokens != 85 {
				t.Fatalf("unexpected usage: %+v", usage)
			}

			req := reqs[0]
			assertHasSubmitCompactionSummaryTool(t, req)
			if req.Reasoning != tc.wantReqReason {
				t.Fatalf("Reasoning = %q, want %q", req.Reasoning, tc.wantReqReason)
			}
			if req.MaxTokens != tc.wantMaxTokens {
				t.Fatalf("MaxTokens = %d, want %d", req.MaxTokens, tc.wantMaxTokens)
			}

			anth := provider.NewGatewayAnthropic("gw_k", "http://gw/anthropic/v1", modelMeta)
			_, body, err := provider.BuildWireRequest(anth, req)
			if err != nil {
				t.Fatalf("BuildWireRequest failed: %v", err)
			}
			var wire map[string]any
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("unmarshal wire: %v", err)
			}
			if _, hasToolChoice := wire["tool_choice"]; hasToolChoice {
				t.Fatalf("standalone compaction must NOT force tool_choice (breaks thinking): %s", string(body))
			}
			thinking, _ := wire["thinking"].(map[string]any)
			if thinking == nil || thinking["type"] != tc.wantThinkType {
				t.Fatalf("wire thinking = %#v, want type=%q; raw=%s", thinking, tc.wantThinkType, string(body))
			}
			if tc.wantThinkBudg > 0 {
				if gotBudg := int(thinking["budget_tokens"].(float64)); gotBudg != tc.wantThinkBudg {
					t.Fatalf("wire budget_tokens = %d, want %d; raw=%s", gotBudg, tc.wantThinkBudg, string(body))
				}
				outCfg, _ := wire["output_config"].(map[string]any)
				if outCfg == nil || outCfg["effort"] != tc.wantEffort {
					t.Fatalf("wire output_config = %#v, want effort=%q; raw=%s", outCfg, tc.wantEffort, string(body))
				}
			}
		})
	}

	t.Run("streamed_only_tool_call_without_done_message_captured", func(t *testing.T) {
		client := &scriptedEventClient{
			handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
				return []provider.Event{
					provider.EventStart{Provider: "anthropic", Model: req.Model},
					provider.EventToolStart{ID: "stream_sum_1", Name: submitCompactionSummaryToolName},
					provider.EventToolArgs{ID: "stream_sum_1", Delta: `{"summary":"## Goal\n- Streamed `},
					provider.EventToolArgs{ID: "stream_sum_1", Delta: `compaction summary."}`},
					provider.EventToolEnd{ID: "stream_sum_1"},
					provider.EventUsage{Usage: provider.Usage{InputTokens: 111, OutputTokens: 22}},
					provider.EventDone{Stop: provider.StopToolUse},
				}, nil
			},
		}
		a := NewAgent(client, "deepseek-flash", "sys", nil)
		a.Reasoning = "low"
		got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize", nil)
		if err != nil || stopLen {
			t.Fatalf("runSummarizer: err=%v stopLen=%v", err, stopLen)
		}
		if got != "## Goal\n- Streamed compaction summary." {
			t.Fatalf("got %q", got)
		}
		if usage.InputTokens != 111 || usage.OutputTokens != 22 {
			t.Fatalf("usage = %+v", usage)
		}
		if len(client.reqs) != 1 {
			t.Fatalf("expected 1 step, got %d", len(client.reqs))
		}
	})
}

func TestCompactionStandaloneToolMistakeRecoveryAndUsageAccumulation(t *testing.T) {
	t.Parallel()
	t.Run("unknown_tool_bash_receives_tool_error_and_recovers", func(t *testing.T) {
		client := &scriptedEventClient{
			handler: func(_ context.Context, callIdx int, req provider.Request) ([]provider.Event, error) {
				if callIdx == 0 {
					return compactionToolEvents(
						req.Model,
						"tc_unknown_bash",
						"bash",
						`{"command":"git status"}`,
						provider.Usage{InputTokens: 500, OutputTokens: 40},
					), nil
				}
				return submitCompactionSummaryEvents(
					req.Model,
					"tc_valid_2",
					"## Goal\n- Recovered after unknown tool error.",
					provider.Usage{InputTokens: 600, OutputTokens: 90},
				), nil
			},
		}
		a := NewAgent(client, "claude-opus-4-6", "sys", nil)
		a.Reasoning = "medium"
		a.MaxTokens = 64000

		got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize conversation", nil)
		if err != nil || stopLen {
			t.Fatalf("runSummarizer: err=%v stopLen=%v", err, stopLen)
		}
		if got != "## Goal\n- Recovered after unknown tool error." {
			t.Fatalf("got %q", got)
		}
		if len(client.reqs) != 2 {
			t.Fatalf("expected 2 steps, got %d", len(client.reqs))
		}
		if usage.InputTokens != 1100 || usage.OutputTokens != 130 {
			t.Fatalf("expected accumulated usage (1100 in, 130 out), got %+v", usage)
		}
		step2 := client.reqs[1].Messages
		if len(step2) != 3 || step2[1].Role != provider.RoleAssistant || step2[2].Role != provider.RoleTool {
			t.Fatalf("unexpected step 2 messages: %+v", step2)
		}
		tr, ok := step2[2].Content[0].(provider.ToolResultBlock)
		if !ok || !tr.IsError || tr.CallID != "tc_unknown_bash" {
			t.Fatalf("expected RoleTool error for tc_unknown_bash, got %+v", step2[2].Content)
		}
		errTxt := tr.Content[0].(provider.TextBlock).Text
		if !strings.Contains(errTxt, "bash") || !strings.Contains(errTxt, submitCompactionSummaryToolName) {
			t.Fatalf("unexpected error text: %q", errTxt)
		}
	})

	t.Run("empty_or_invalid_submit_args_recover_via_tool_error", func(t *testing.T) {
		for _, badArgs := range []string{`{}`, `{"summary":""}`, `{"summary":"   "}`, `{bad-json`} {
			t.Run(badArgs, func(t *testing.T) {
				client := &scriptedEventClient{
					handler: func(_ context.Context, callIdx int, req provider.Request) ([]provider.Event, error) {
						if callIdx == 0 {
							return compactionToolEvents(
								req.Model,
								"tc_bad_args",
								submitCompactionSummaryToolName,
								badArgs,
								provider.Usage{InputTokens: 200, OutputTokens: 20},
							), nil
						}
						return submitCompactionSummaryEvents(
							req.Model,
							"tc_good_args",
							"## Goal\n- Clean retry summary.",
							provider.Usage{InputTokens: 250, OutputTokens: 55},
						), nil
					},
				}
				a := NewAgent(client, "claude-opus-4-6", "sys", nil)
				a.Reasoning = "low"
				got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize", nil)
				if err != nil || stopLen || got != "## Goal\n- Clean retry summary." {
					t.Fatalf("badArgs=%s: got=(%q, stopLen=%v, err=%v)", badArgs, got, stopLen, err)
				}
				if len(client.reqs) != 2 {
					t.Fatalf("badArgs=%s: expected 2 steps, got %d", badArgs, len(client.reqs))
				}
				if usage.InputTokens != 450 || usage.OutputTokens != 75 {
					t.Fatalf("badArgs=%s: expected accumulated usage (450, 75), got %+v", badArgs, usage)
				}
				tr := client.reqs[1].Messages[2].Content[0].(provider.ToolResultBlock)
				if !tr.IsError || tr.CallID != "tc_bad_args" {
					t.Fatalf("badArgs=%s: expected RoleTool error for tc_bad_args, got %+v", badArgs, tr)
				}
			})
		}
	})

	t.Run("plain_text_without_tool_call_nudges_and_recovers_on_step_2", func(t *testing.T) {
		client := &scriptedEventClient{
			handler: func(_ context.Context, callIdx int, req provider.Request) ([]provider.Event, error) {
				if callIdx == 0 {
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventTextDelta{Delta: "## Goal\n- Draft plain text without tool."},
						provider.EventUsage{Usage: provider.Usage{InputTokens: 300, OutputTokens: 50}},
						provider.EventDone{
							Stop: provider.StopEnd,
							Message: provider.Message{
								Role:    provider.RoleAssistant,
								Content: []provider.Content{provider.TextBlock{Text: "## Goal\n- Draft plain text without tool."}},
							},
						},
					}, nil
				}
				return submitCompactionSummaryEvents(
					req.Model,
					"tc_after_nudge",
					"## Goal\n- Submitted via tool after nudge.",
					provider.Usage{InputTokens: 360, OutputTokens: 65},
				), nil
			},
		}
		a := NewAgent(client, "claude-opus-4-6", "sys", nil)
		a.Reasoning = "high"

		got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize", nil)
		if err != nil || stopLen {
			t.Fatalf("runSummarizer: err=%v stopLen=%v", err, stopLen)
		}
		if got != "## Goal\n- Submitted via tool after nudge." {
			t.Fatalf("got %q", got)
		}
		if len(client.reqs) != 2 {
			t.Fatalf("expected plain text on attempt 0 to nudge for tool call (2 steps), got %d", len(client.reqs))
		}
		if usage.InputTokens != 660 || usage.OutputTokens != 115 {
			t.Fatalf("expected accumulated usage (660, 115), got %+v", usage)
		}
		step2 := client.reqs[1].Messages
		if len(step2) != 3 || step2[1].Role != provider.RoleAssistant || step2[2].Role != provider.RoleUser {
			t.Fatalf("expected [user, assistant, corrective user] on step 2, got %+v", step2)
		}
		nudge := step2[2].Content[0].(provider.TextBlock).Text
		if !strings.Contains(nudge, submitCompactionSummaryToolName) {
			t.Fatalf("expected nudge mentioning %s, got %q", submitCompactionSummaryToolName, nudge)
		}
	})

	t.Run("multiple_bad_tool_calls_emit_matching_tool_result_per_call_id", func(t *testing.T) {
		client := &scriptedEventClient{
			handler: func(_ context.Context, callIdx int, req provider.Request) ([]provider.Event, error) {
				if callIdx == 0 {
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventDone{
							Stop: provider.StopToolUse,
							Message: provider.Message{
								Role: provider.RoleAssistant,
								Content: []provider.Content{
									provider.ToolCallBlock{ID: "tc_multi_1", Name: "read", Arguments: json.RawMessage(`{"path":"a.go"}`)},
									provider.ToolCallBlock{ID: "tc_multi_2", Name: submitCompactionSummaryToolName, Arguments: json.RawMessage(`{"summary":""}`)},
								},
							},
						},
					}, nil
				}
				return submitCompactionSummaryEvents(req.Model, "tc_multi_ok", "## Goal\n- Multi-call recovered.", provider.Usage{}), nil
			},
		}
		a := NewAgent(client, "claude-opus-4-6", "sys", nil)
		got, stopLen, _, err := a.runSummarizer(context.Background(), "Summarize", nil)
		if err != nil || stopLen || got != "## Goal\n- Multi-call recovered." {
			t.Fatalf("got=(%q, %v, %v)", got, stopLen, err)
		}
		toolMsg := client.reqs[1].Messages[2]
		if toolMsg.Role != provider.RoleTool || len(toolMsg.Content) != 2 {
			t.Fatalf("expected 2 ToolResultBlocks for 2 parallel calls, got %+v", toolMsg)
		}
		tr1 := toolMsg.Content[0].(provider.ToolResultBlock)
		tr2 := toolMsg.Content[1].(provider.ToolResultBlock)
		if tr1.CallID != "tc_multi_1" || !tr1.IsError || tr2.CallID != "tc_multi_2" || !tr2.IsError {
			t.Fatalf("mismatched ToolResultBlocks: %+v, %+v", tr1, tr2)
		}
	})
}

func TestCompactionStandalonePlainTextFallbackOnFinalAttempt(t *testing.T) {
	t.Parallel()
	client := &scriptedEventClient{
		handler: func(_ context.Context, callIdx int, req provider.Request) ([]provider.Event, error) {
			return []provider.Event{
				provider.EventStart{Provider: "anthropic", Model: req.Model},
				provider.EventTextDelta{Delta: "## Goal\n- Plain text summary on final fallback."},
				provider.EventUsage{Usage: provider.Usage{InputTokens: 100, OutputTokens: 30}},
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "## Goal\n- Plain text summary on final fallback."}},
					},
				},
			}, nil
		},
	}
	a := NewAgent(client, "claude-opus-4-6", "sys", nil)
	a.Reasoning = "low"

	got, stopLen, usage, err := a.runSummarizer(context.Background(), "Summarize", nil)
	if err != nil || stopLen {
		t.Fatalf("runSummarizer: err=%v stopLen=%v", err, stopLen)
	}
	if got != "## Goal\n- Plain text summary on final fallback." {
		t.Fatalf("got %q", got)
	}
	if len(client.reqs) != standaloneSummarizerMaxAttempts {
		t.Fatalf("expected %d attempts before final-attempt plain-text fallback, got %d", standaloneSummarizerMaxAttempts, len(client.reqs))
	}
	if usage.InputTokens != 100*standaloneSummarizerMaxAttempts || usage.OutputTokens != 30*standaloneSummarizerMaxAttempts {
		t.Fatalf("unexpected accumulated usage: %+v", usage)
	}
}

func TestCompactionWarmForkPreservesParentToolsUsesHighEffortAndFallsBackToToolStandalone(t *testing.T) {
	t.Parallel()
	t.Run("warm_fork_keeps_parent_tools_and_reasoning_tiers", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			sessionReason string
			wantReason    string
		}{
			{"low_elevates_to_high", "low", "high"},
			{"medium_elevates_to_high", "medium", "high"},
			{"high_preserves_high", "high", "high"},
			{"max_preserves_max_for_kv_cache", "max", "max"},
			{"off_stays_disabled", "", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := &recordingWarmClient{
					forkReplies: []string{"## Goal\n- Warm fork preserved parent tools."},
				}
				reg := NewRegistry(stubLSMTool{name: "read"}, stubLSMTool{name: "grep"})
				a := NewAgent(rec, "claude-opus-4-6", "You are Indirect Code.", reg)
				a.Reasoning = tc.sessionReason
				a.MaxTokens = 64000
				a.SetMessages([]provider.Message{
					textMsg(provider.RoleUser, "Inspect codebase"),
					textMsg(provider.RoleAssistant, "Checked files"),
					textMsg(provider.RoleUser, "Next task"),
					textMsg(provider.RoleAssistant, "Ready"),
				})

				if _, err := a.Compact(context.Background(), 2, nil); err != nil {
					t.Fatalf("Compact failed: %v", err)
				}
				if len(rec.requests) != 1 {
					t.Fatalf("expected 1 warm-fork request, got %d", len(rec.requests))
				}
				forkReq := rec.requests[0]
				if forkReq.Reasoning != tc.wantReason {
					t.Fatalf("warm-fork Reasoning = %q, want %q", forkReq.Reasoning, tc.wantReason)
				}
				// Parent tools MUST remain byte-identical (NO submit_compaction_summary injected!).
				wantTools := a.Tools.Specs()
				if len(forkReq.Tools) != len(wantTools) || forkReq.Tools[0].Name != "grep" || forkReq.Tools[1].Name != "read" {
					t.Fatalf("warm-fork mutated parent Tools (busts KV cache!): got %+v, want %+v", forkReq.Tools, wantTools)
				}
				for _, tool := range forkReq.Tools {
					if tool.Name == submitCompactionSummaryToolName {
						t.Fatalf("warm-fork MUST NOT inject %s into parent Tools!", submitCompactionSummaryToolName)
					}
				}
			})
		}
	})

	t.Run("warm_fork_tool_call_falls_back_cleanly_to_standalone_tool_with_high_effort", func(t *testing.T) {
		var (
			mu             sync.Mutex
			warmReqs       []provider.Request
			standaloneReqs []provider.Request
		)
		client := &scriptedEventClient{
			handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
				isWarm := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Meta["compaction"] == "summarizer_fork"
				mu.Lock()
				if isWarm {
					warmReqs = append(warmReqs, req)
					mu.Unlock()
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventToolStart{ID: "bad_warm_tc", Name: "read"},
						provider.EventDone{Stop: provider.StopToolUse},
					}, nil
				}
				standaloneReqs = append(standaloneReqs, req)
				mu.Unlock()
				return submitCompactionSummaryEvents(
					req.Model,
					"tc_standalone_fallback",
					"## Goal\n- Fallback standalone structured summary after warm-fork tool call.",
					provider.Usage{InputTokens: 400, OutputTokens: 80},
				), nil
			},
		}

		reg := NewRegistry(stubLSMTool{name: "read"})
		a := NewAgent(client, "claude-opus-4-6", "You are Indirect Code.", reg)
		a.Reasoning = "low"
		a.MaxTokens = 64000
		a.SetMessages([]provider.Message{
			textMsg(provider.RoleUser, "Audit auth middleware"),
			textMsg(provider.RoleAssistant, "Inspected middleware"),
			textMsg(provider.RoleUser, "Keep tail"),
			textMsg(provider.RoleAssistant, "Ack"),
		})

		summary, err := a.Compact(context.Background(), 2, nil)
		if err != nil {
			t.Fatalf("Compact failed: %v", err)
		}
		if !strings.Contains(summary, "Fallback standalone structured summary after warm-fork tool call.") {
			t.Fatalf("unexpected fallback summary: %q", summary)
		}

		mu.Lock()
		gotWarm := append([]provider.Request(nil), warmReqs...)
		gotStandalone := append([]provider.Request(nil), standaloneReqs...)
		mu.Unlock()

		if len(gotWarm) != 1 {
			t.Fatalf("expected 1 warm-fork attempt, got %d", len(gotWarm))
		}
		if len(gotWarm[0].Tools) != 1 || gotWarm[0].Tools[0].Name != "read" {
			t.Fatalf("warm-fork did not preserve parent tools: %+v", gotWarm[0].Tools)
		}
		if gotWarm[0].Reasoning != "high" {
			t.Fatalf("warm-fork Reasoning = %q, want high", gotWarm[0].Reasoning)
		}

		if len(gotStandalone) != 1 {
			t.Fatalf("expected 1 standalone tool-calling fallback request, got %d", len(gotStandalone))
		}
		assertHasSubmitCompactionSummaryTool(t, gotStandalone[0])
		if gotStandalone[0].Reasoning != "high" {
			t.Fatalf("standalone fallback Reasoning = %q, want high", gotStandalone[0].Reasoning)
		}
	})

	t.Run("vision_digest_stays_on_low_reasoning_while_compaction_uses_high", func(t *testing.T) {
		var visionReasoning, compactReasoning string
		var sawVision atomic.Int32
		client := &scriptedEventClient{
			handler: func(_ context.Context, _ int, req provider.Request) ([]provider.Event, error) {
				if req.System == VisionTranscriberSystemPrompt {
					visionReasoning = req.Reasoning
					sawVision.Add(1)
					return []provider.Event{
						provider.EventStart{Provider: "anthropic", Model: req.Model},
						provider.EventTextDelta{Delta: "- OCR: HTTP 500 error"},
						provider.EventDone{Stop: provider.StopEnd},
					}, nil
				}
				compactReasoning = req.Reasoning
				return submitCompactionSummaryEvents(req.Model, "tc_cmp", "## Goal\n- Compacted with OCR.", provider.Usage{}), nil
			},
		}
		a := NewAgent(client, "deepseek-flash", "", nil)
		a.Reasoning = "high"
		a.MaxTokens = 64000
		a.SetMessages([]provider.Message{
			{
				Role: provider.RoleUser,
				Content: []provider.Content{
					provider.TextBlock{Text: "Check screenshot"},
					makeLargeTestImage("err.png", 4096),
				},
			},
			textMsg(provider.RoleAssistant, "Saw error"),
			textMsg(provider.RoleUser, "Next"),
			textMsg(provider.RoleAssistant, "OK"),
		})

		if _, err := a.Compact(context.Background(), 2, nil); err != nil {
			t.Fatalf("Compact failed: %v", err)
		}
		if sawVision.Load() != 1 {
			t.Fatalf("expected 1 vision digest call, got %d", sawVision.Load())
		}
		if visionReasoning != "low" {
			t.Fatalf("vision_digest Reasoning = %q, want \"low\" (must stay low!)", visionReasoning)
		}
		if compactReasoning != "high" {
			t.Fatalf("compaction Reasoning = %q, want \"high\"", compactReasoning)
		}
	})
}
