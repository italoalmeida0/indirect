package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

type persistentClient struct {
	stream func(context.Context, provider.Request) (<-chan provider.Event, error)
}

func (c persistentClient) Name() string { return "persistent-test" }
func (c persistentClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	return c.stream(ctx, req)
}
func terminalEvents(stop provider.StopReason, content ...provider.Content) <-chan provider.Event {
	ch := make(chan provider.Event, 1)
	ch <- provider.EventDone{Stop: stop, Message: provider.Message{Role: provider.RoleAssistant, Content: content}}
	close(ch)
	return ch
}

func TestPersistentTurnRespectsConsecutiveNudgeBudget(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", " \t\n", "Still working"} {
		t.Run(text, func(t *testing.T) {
			calls := 0
			c := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
				calls++
				return terminalEvents(provider.StopEnd, provider.TextBlock{Text: text}), nil
			}}
			a := NewAgent(c, "m", "", NewRegistry(&dummyTool{name: "finish_entire_request"}))
			a.PersistentTurns = true
			if err := a.Prompt(context.Background(), "work", nil, func(ev AgentEvent) {
				if e, ok := ev.(EvUserMessage); ok && extractText(e.Message) != "work" {
					want := CompletionNudgeText("finish_entire_request")
					if textCharacterCount(text) == 0 {
						want = ContinueNudgeText
					}
					if got := extractText(e.Message); got != want {
						t.Fatalf("wrong nudge for %q: %q", text, got)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			limit := maxCompletionNudges
			if textCharacterCount(text) == 0 {
				limit = maxContinueNudges
			}
			if calls != limit+1 {
				t.Fatalf("calls=%d, expected %d nudges then stop", calls, limit)
			}
		})
	}
}

func TestPersistentTurnRetriesRequestDeadlineAndCompaction(t *testing.T) {
	t.Parallel()
	calls, compacts := 0, 0
	c := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			// Only the request expired; the parent turn is still live.
			return nil, context.DeadlineExceeded
		}
		return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "Recovered"}), nil
	}}
	a := NewAgent(c, "m", "", Registry{})
	a.PersistentTurns = true
	a.RetrySchedule = []time.Duration{0}
	a.AutoCompact = func(context.Context, func(AgentEvent)) error {
		compacts++
		if compacts == 1 {
			return errors.New("temporary provider failure")
		}
		return nil
	}
	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || compacts != 2 {
		t.Fatalf("calls=%d compactions=%d", calls, compacts)
	}
}

func TestPersistentRequestFailureDoesNotCancelTheParentTurn(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			calls := 0
			client := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
				calls++
				if calls == 1 {
					return nil, failure
				}
				return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "Recovered"}), nil
			}}
			a := NewAgent(client, "m", "", Registry{})
			a.PersistentTurns = true
			a.RetrySchedule = []time.Duration{0}
			if err := a.Prompt(context.Background(), "continue", nil, nil); err != nil || calls != 2 {
				t.Fatalf("request failure ended the turn: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestPersistentTurnFailsFastOnNonRetryableUpstreamError(t *testing.T) {
	t.Parallel()
	for _, msg := range []string{
		"anthropic: http 401: unauthorized",
		"codex error: unsupported parameter: reasoning",
		"http 400: invalid_request_error",
	} {
		t.Run(msg, func(t *testing.T) {
			calls := 0
			client := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
				calls++
				return nil, errors.New(msg)
			}}
			a := NewAgent(client, "m", "", Registry{})
			a.PersistentTurns = true
			a.RetrySchedule = []time.Duration{0}
			err := a.Prompt(context.Background(), "work", nil, nil)
			if err == nil {
				t.Fatalf("expected non-retryable error, got nil")
			}
			if calls != 1 {
				t.Fatalf("expected 1 call before fail-fast, got calls=%d", calls)
			}
		})
	}
}

func TestPersistentTurnRejectsTruncatedStreamsAndUncommittedOutput(t *testing.T) {
	t.Parallel()
	calls := 0
	persisted := []provider.Message{}
	c := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			return terminalEvents(provider.StopAborted, provider.TextBlock{Text: "Partial"}), nil
		}
		if calls == 2 {
			ch := make(chan provider.Event)
			close(ch)
			return ch, nil
		}
		return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "Recovered"}), nil
	}}
	a := NewAgent(c, "m", "", Registry{})
	a.PersistentTurns = true
	a.RetrySchedule = []time.Duration{0}
	a.OnMessageAppended = func(m provider.Message) { persisted = append(persisted, m) }
	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || len(persisted) != 2 || extractText(persisted[1]) != "Recovered" {
		t.Fatalf("calls=%d persisted=%v", calls, persisted)
	}
}

func TestPersistentCompletionNeedsSuccessfulToolAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	calls := 0
	c := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
		calls++
		return terminalEvents(provider.StopToolUse, provider.TextBlock{Text: "Done"}, provider.ToolCallBlock{ID: "finish", Name: "finish_entire_request"}), nil
	}}
	a := NewAgent(c, "m", "", NewRegistry(&dummyTool{name: "finish_entire_request"}))
	a.PersistentTurns = true
	a.TurnIndex = 7
	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("completion made another provider request")
	}
	restored := NewAgent(c, "m", "", a.Tools)
	restored.PersistentTurns = true
	restored.TurnIndex = 7
	restored.SetMessages(a.History())
	if err := restored.Continue(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("restart repeated an already committed completion")
	}
	assistant := provider.Message{Content: []provider.Content{provider.ToolCallBlock{ID: "finish", Name: "finish_entire_request"}}}
	rejected := provider.Message{Content: []provider.Content{provider.ToolResultBlock{CallID: "finish", IsError: true}}}
	if successfulCompletion([]string{"finish_entire_request"}, assistant, rejected) {
		t.Fatal("rejected tool concluded the task")
	}
}

func TestPersistentTextCompletionSurvivesFinalizationCrash(t *testing.T) {
	t.Parallel()
	calls := 0
	c := persistentClient{stream: func(context.Context, provider.Request) (<-chan provider.Event, error) {
		calls++
		return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "Done"}), nil
	}}
	a := NewAgent(c, "m", "", Registry{})
	a.PersistentTurns = true
	a.TurnIndex = 1
	if err := a.Prompt(context.Background(), "work", nil, nil); err != nil {
		t.Fatal(err)
	}
	restored := NewAgent(c, "m", "", Registry{})
	restored.PersistentTurns = true
	restored.TurnIndex = 1
	restored.SetMessages(a.History())
	if err := restored.Continue(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("recovery made another request after committed text completion")
	}
}

func TestPersistentNaturalStopBlockDefersTurnCompleted(t *testing.T) {
	t.Parallel()
	calls := 0
	var persisted []provider.Message
	c := persistentClient{stream: func(ctx context.Context, _ provider.Request) (<-chan provider.Event, error) {
		calls++
		if calls == 1 {
			return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "First draft"}), nil
		}
		return terminalEvents(provider.StopEnd, provider.TextBlock{Text: "Final answer"}), nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := NewAgent(c, "m", "", Registry{})
	a.PersistentTurns = true
	a.CompletionTool = ""
	a.TurnIndex = 3
	a.OnMessageAppended = func(m provider.Message) {
		persisted = append(persisted, m)
		// Simulate crash right after the Stop hook appends the continuation nudge!
		if m.Role == provider.RoleUser && extractText(m) == "more work arrived" {
			cancel()
		}
	}
	stopCalls := 0
	a.OnNaturalStop = func(context.Context, provider.Message) (string, bool) {
		stopCalls++
		if stopCalls == 1 {
			return "more work arrived", false
		}
		return "", true
	}
	_ = a.Prompt(ctx, "work", nil, nil)
	if calls != 1 {
		t.Fatalf("expected crash before 2nd provider call, got calls=%d", calls)
	}
	for _, m := range persisted {
		if m.Role == provider.RoleAssistant && m.Meta["turn_completed"] == "true" {
			t.Fatalf("assistant row must NOT have turn_completed=true when OnNaturalStop blocked: %+v", m.Meta)
		}
	}

	// Simulate recovery via Continue(): MUST resume and make the 2nd provider call instead of exiting prematurely!
	restored := NewAgent(c, "m", "", Registry{})
	restored.PersistentTurns = true
	restored.CompletionTool = ""
	restored.TurnIndex = 3
	restored.SetMessages(persisted)
	restored.OnNaturalStop = func(context.Context, provider.Message) (string, bool) {
		return "", true
	}
	if err := restored.Continue(context.Background(), nil); err != nil {
		t.Fatalf("Continue after Stop-hook crash: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected Continue() to execute 2nd provider call after blocked Stop hook, got calls=%d", calls)
	}
	hist := restored.History()
	last := hist[len(hist)-1]
	if last.Role != provider.RoleAssistant || last.Meta["turn_completed"] != "true" {
		t.Fatalf("expected final approved assistant row marked turn_completed=true, got role=%s meta=%+v", last.Role, last.Meta)
	}
}
