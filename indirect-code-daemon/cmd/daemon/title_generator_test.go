package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/provider"
)

type titleStubClient struct {
	mu       sync.Mutex
	requests []provider.Request
	handler  func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error)
}

func (c *titleStubClient) Name() string { return "anthropic" }

func (c *titleStubClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	attempt := len(c.requests)
	c.requests = append(c.requests, req)
	h := c.handler
	c.mu.Unlock()
	return h(ctx, attempt, req)
}

func (c *titleStubClient) recorded() []provider.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]provider.Request, len(c.requests))
	copy(out, c.requests)
	return out
}

func closedTitleStream(events ...provider.Event) <-chan provider.Event {
	ch := make(chan provider.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

func withFastTitleTimers(t *testing.T) {
	t.Helper()
	origTimeout := autoTitleTimeout
	origBackoff := autoTitleRetryBackoff
	autoTitleTimeout = 5 * time.Second
	autoTitleRetryBackoff = 5 * time.Millisecond
	t.Cleanup(func() {
		autoTitleTimeout = origTimeout
		autoTitleRetryBackoff = origBackoff
	})
}

func TestAutoTitleAlwaysThinkingModelUsesLowReasoningAndGenerousMaxTokens(t *testing.T) {
	withFastTitleTimers(t)

	client := &titleStubClient{
		handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
			return closedTitleStream(
				provider.EventReasoningDelta{Delta: "The user wants a complete plan for MighT based on indirect..."},
				provider.EventTextDelta{Delta: "Plano Completo do Projeto MighT"},
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role: provider.RoleAssistant,
						Content: []provider.Content{
							provider.ReasoningBlock{Summary: "Internal reasoning"},
							provider.TextBlock{Text: "Plano Completo do Projeto MighT"},
						},
					},
				},
			), nil
		},
	}

	rawInput := "<system-reminder>\nCurrent date: Friday, 2026-12-18\n</system-reminder>\n\nleia projeto e crie um plano completo 1:1 usando C:\\Users\\italo\\Documents\\Dev\\indirect"
	model := provider.Model{
		ID:            "deepseek-flash",
		ContextWindow: 524288,
		MaxOutput:     65536,
		Reasoning:     true,
	}

	got := autoTitleForModel(context.Background(), rawInput, client, model, model.ID, "sess_123")
	if got != "Plano Completo do Projeto MighT" {
		t.Fatalf("got title %q, want %q", got, "Plano Completo do Projeto MighT")
	}

	reqs := client.recorded()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM request, got %d", len(reqs))
	}
	req := reqs[0]
	if req.Reasoning != "low" {
		t.Fatalf("expected Reasoning=%q for always-thinking model, got %q", "low", req.Reasoning)
	}
	if req.MaxTokens < 4096 {
		t.Fatalf("expected generous MaxTokens >= 4096, got %d", req.MaxTokens)
	}
	if req.SessionID != "sess_123" {
		t.Fatalf("expected SessionID=%q, got %q", "sess_123", req.SessionID)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Content) != 1 {
		t.Fatalf("unexpected request messages: %+v", req.Messages)
	}
	userMsg := req.Messages[0].Content[0].(provider.TextBlock).Text
	if !strings.Contains(userMsg, "<user_message>") || !strings.Contains(userMsg, "</user_message>") {
		t.Fatalf("expected framed <user_message> wrapper, got: %q", userMsg)
	}
	if strings.Contains(userMsg, "<system-reminder>") || strings.Contains(userMsg, "Current date:") {
		t.Fatalf("expected <system-reminder> stripped from title input, got: %q", userMsg)
	}
}

func TestAutoTitleExplicitNonReasoningModelDisablesReasoning(t *testing.T) {
	withFastTitleTimers(t)

	client := &titleStubClient{
		handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
			return closedTitleStream(
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "OAuth Token Refresh Fix"}},
					},
				},
			), nil
		},
	}

	model := provider.Model{
		ID:            "fast-non-reasoning",
		ContextWindow: 128000,
		MaxOutput:     2048,
		Reasoning:     false,
	}

	got := autoTitleForModel(context.Background(), "Fix OAuth token refresh race condition", client, model, model.ID, "")
	if got != "OAuth Token Refresh Fix" {
		t.Fatalf("got %q, want %q", got, "OAuth Token Refresh Fix")
	}
	reqs := client.recorded()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	if reqs[0].Reasoning != "" {
		t.Fatalf("expected Reasoning disabled (%q) for known non-reasoning model, got %q", "", reqs[0].Reasoning)
	}
	if reqs[0].MaxTokens != 2048 {
		t.Fatalf("expected MaxTokens clamped to model.MaxOutput=2048, got %d", reqs[0].MaxTokens)
	}
}

func TestAutoTitleRetriesOnEmptyMaxTokensExhaustionAndBumpsHeadroom(t *testing.T) {
	withFastTitleTimers(t)

	client := &titleStubClient{
		handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
			if attempt == 0 {
				// Simulate always-thinking model exhausting max_tokens in hidden reasoning.
				return closedTitleStream(
					provider.EventReasoningDelta{Delta: "Thinking very hard about the prompt..."},
					provider.EventDone{
						Stop: provider.StopLength,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.ReasoningBlock{Summary: "Exhausted budget"}},
						},
					},
				), nil
			}
			return closedTitleStream(
				provider.EventTextDelta{Delta: "SQLite Migration Rollback Fix"},
				provider.EventDone{
					Stop: provider.StopEnd,
					Message: provider.Message{
						Role:    provider.RoleAssistant,
						Content: []provider.Content{provider.TextBlock{Text: "SQLite Migration Rollback Fix"}},
					},
				},
			), nil
		},
	}

	model := provider.Model{ID: "deepseek-flash", ContextWindow: 524288, MaxOutput: 65536, Reasoning: true}
	got := autoTitleForModel(context.Background(), "Investigate SQLite migration rollback failure on Windows", client, model, model.ID, "")
	if got != "SQLite Migration Rollback Fix" {
		t.Fatalf("got %q, want %q", got, "SQLite Migration Rollback Fix")
	}

	reqs := client.recorded()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 attempts (initial + retry), got %d", len(reqs))
	}
	if reqs[1].MaxTokens <= reqs[0].MaxTokens {
		t.Fatalf("expected retry to bump MaxTokens (%d -> %d)", reqs[0].MaxTokens, reqs[1].MaxTokens)
	}
	if reqs[0].Reasoning != "low" || reqs[1].Reasoning != "low" {
		t.Fatalf("expected Reasoning=low on both attempts, got %q and %q", reqs[0].Reasoning, reqs[1].Reasoning)
	}
}

func TestAutoTitleRetriesTransientErrorAndFallsBackCleanlyIfAllFail(t *testing.T) {
	withFastTitleTimers(t)

	t.Run("transient error recovers on retry", func(t *testing.T) {
		client := &titleStubClient{
			handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
				if attempt == 0 {
					return nil, errors.New("503 upstream temporarily unavailable")
				}
				return closedTitleStream(
					provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "Docker Build Cache Optimization"}},
						},
					},
				), nil
			},
		}
		got := autoTitleFor("Optimize Docker multi-stage build caching for Bun", client, "deepseek-flash")
		if got != "Docker Build Cache Optimization" {
			t.Fatalf("got %q, want %q", got, "Docker Build Cache Optimization")
		}
		if len(client.recorded()) != 2 {
			t.Fatalf("expected 2 requests, got %d", len(client.recorded()))
		}
	})

	t.Run("persistent failure falls back cleanly without system reminder", func(t *testing.T) {
		client := &titleStubClient{
			handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
				return closedTitleStream(provider.EventDone{Stop: provider.StopError, Err: errors.New("gateway timeout")}), nil
			},
		}
		input := "<system-reminder>\nCurrent date: Friday, 2026-12-18\n</system-reminder>\n\nFix Windows ARM64 zig linker error in daemon build"
		got := autoTitleFor(input, client, "deepseek-flash")
		if got == "" {
			t.Fatal("expected clean heuristic fallback, got empty string")
		}
		if strings.Contains(got, "system-reminder") || strings.Contains(got, "Current date") {
			t.Fatalf("fallback leaked system-reminder: %q", got)
		}
		if !strings.Contains(got, "Fix Windows ARM64") {
			t.Fatalf("unexpected fallback title: %q", got)
		}
		if len(client.recorded()) != 2 {
			t.Fatalf("expected 2 attempts before fallback, got %d", len(client.recorded()))
		}
	})
}

func TestAutoTitleRejectsProductionRefusalsDSMLAndFirstPersonReplies(t *testing.T) {
	withFastTitleTimers(t)

	badOutputs := []string{
		"Não consigo acessar `C:\\Users\\italo\\Documents\\Dev\\indirect` — não tenho acesso a",
		"Não consigo acessar a URL daqui (sem rede neste chat), então não dá pra eu baixa",
		"<｜DSML｜ calls>",
		"<|DSML|function_calls><invoke name=\"read\">",
		"Vou explorar o repositório primeiro para entender o setup.<tool_call><function=Bash>",
		"Vou investigar o projeto primeiro.",
		"I can't invoke the todo or finish_entire_request tools in this mode",
		"Let me inspect the repository files first.",
		"I'll start by reading package.json.",
		"No puedo acceder a los archivos locales.",
		"Je ne peux pas accéder au répertoire demandé.",
		"<think>Unclosed thinking cut off before any visible title",
	}

	for _, bad := range badOutputs {
		t.Run(bad[:min(len(bad), 32)], func(t *testing.T) {
			client := &titleStubClient{
				handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
					if attempt == 0 {
						return closedTitleStream(provider.EventDone{
							Stop: provider.StopEnd,
							Message: provider.Message{
								Role:    provider.RoleAssistant,
								Content: []provider.Content{provider.TextBlock{Text: bad}},
							},
						}), nil
					}
					return closedTitleStream(provider.EventDone{
						Stop: provider.StopEnd,
						Message: provider.Message{
							Role:    provider.RoleAssistant,
							Content: []provider.Content{provider.TextBlock{Text: "Plano de Arquitetura MighT"}},
						},
					}), nil
				},
			}

			got := autoTitleFor("leia projeto e crie um plano completo usando indirect", client, "deepseek-flash")
			if got != "Plano de Arquitetura MighT" {
				t.Fatalf("for bad attempt-1 %q: got %q, want %q", bad, got, "Plano de Arquitetura MighT")
			}
			reqs := client.recorded()
			if len(reqs) != 2 {
				t.Fatalf("for bad attempt-1 %q: expected retry (2 calls), got %d", bad, len(reqs))
			}
			retryPrompt := reqs[1].Messages[0].Content[0].(provider.TextBlock).Text
			if !strings.Contains(retryPrompt, "Important: Output ONLY 3-7 plain words") {
				t.Fatalf("expected stricter anti-execution reinforcement on retry, got: %q", retryPrompt)
			}
		})
	}
}

func TestSanitizeGeneratedTitleFormattingThinkLeakAndWordBoundary(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "strip think block before title",
			raw:  "<think>The user wants to fix auth.\nKeep it under 5 words.</think>\nFix OAuth Token Refresh",
			want: "Fix OAuth Token Refresh",
		},
		{
			name: "strip thinking block plus markdown bold and quotes",
			raw:  "<thinking>analyzing...</thinking>\n**Title: \"Refactor SQLite WAL Writer.\"**",
			want: "Refactor SQLite WAL Writer",
		},
		{
			name: "strip bold label colon variant",
			raw:  "**Título**: «Plano Completo do Projeto MighT.»",
			want: "Plano Completo do Projeto MighT",
		},
		{
			name: "strip markdown heading and trailing explanation line",
			raw:  "## Fix Windows Glob Sandboxing\nThis captures the main bug.",
			want: "Fix Windows Glob Sandboxing",
		},
		{
			name: "strip code fence and numbered list prefix",
			raw:  "```text\n1. Add Relay Health Check.\n```",
			want: "Add Relay Health Check",
		},
		{
			name: "preserve technical punctuation C++ and .NET",
			raw:  "Title: C++ and .NET Memory Leak Fix.",
			want: "C++ and .NET Memory Leak Fix",
		},
		{
			name: "strip inline tool call suffix after valid text",
			raw:  "Debug API Latency<tool_call><function=bash></tool_call>",
			want: "Debug API Latency",
		},
		{
			name: "pure DSML becomes empty",
			raw:  "<｜DSML｜ calls>",
			want: "",
		},
		{
			name: "unclosed think block becomes empty",
			raw:  "<think>Still thinking when max_tokens hit",
			want: "",
		},
		{
			name: "preserve Japanese title",
			raw:  "タイトル：データベース移行スクリプトの修正。",
			want: "データベース移行スクリプトの修正",
		},
		{
			name: "preserve Chinese title with label",
			raw:  "标题：修复 Windows ARM64 构建错误",
			want: "修复 Windows ARM64 构建错误",
		},
		{
			name: "preserve French accents",
			raw:  "Titre: Configuration du serveur OAuth2.",
			want: "Configuration du serveur OAuth2",
		},
		{
			name: "preserve German umlauts",
			raw:  "Titel: \"Fehlerbehebung für Container-Build\"",
			want: "Fehlerbehebung für Container-Build",
		},
		{
			name: "word boundary truncation never slices mid-word",
			raw:  "Comprehensive Architectural Plan for Migrating Legacy Authentication Middleware to OAuth2 Tokens",
			want: "Comprehensive Architectural Plan for Migrating Legacy Authentication",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeGeneratedTitle(tc.raw)
			if got != tc.want {
				t.Fatalf("sanitizeGeneratedTitle(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8 output: %q", got)
			}
			if len([]rune(got)) > autoTitleMaxRunes {
				t.Fatalf("output exceeded max runes (%d > %d): %q", len([]rune(got)), autoTitleMaxRunes, got)
			}
		})
	}
}

func TestFirstUserTextStripsSystemRemindersAndHandlesAttachmentOnly(t *testing.T) {
	t.Run("prefers clean user_text and strips system reminder", func(t *testing.T) {
		rec := &SessionRecord{
			Messages: []provider.Message{
				{
					Role: provider.RoleUser,
					Meta: map[string]string{
						"user_text": "<system-reminder>\nRestart notice\n</system-reminder>\n\nBuild a live metrics dashboard",
					},
					Content: []provider.Content{
						provider.TextBlock{Text: "<system-reminder>\nCurrent date: 2026-12-18\n</system-reminder>\n\nBuild a live metrics dashboard\n\n[Attached file: data.csv]\ncol1,col2"},
					},
				},
			},
		}
		got := firstUserText(rec)
		if got != "Build a live metrics dashboard" {
			t.Fatalf("firstUserText = %q, want %q", got, "Build a live metrics dashboard")
		}
	})

	t.Run("attachment-only turn extracts attachment filenames", func(t *testing.T) {
		rec := &SessionRecord{
			Messages: []provider.Message{
				{
					Role: provider.RoleUser,
					Meta: map[string]string{
						"user_text":   "",
						"attachments": `[{"id":"a1","name":"invoice-2026.pdf","mime":"application/pdf","size":1234},{"id":"a2","name":"mockup.png","mime":"image/png","size":5678}]`,
					},
					Content: []provider.Content{
						provider.TextBlock{Text: "<system-reminder>\nCurrent date: 2026-12-18\n</system-reminder>\n\n[Attached image: mockup.png]"},
					},
				},
			},
		}
		got := firstUserText(rec)
		if got != "Attached files: invoice-2026.pdf, mockup.png" {
			t.Fatalf("firstUserText = %q, want %q", got, "Attached files: invoice-2026.pdf, mockup.png")
		}
	})
}

func TestAutoTitleNeverOverwritesManualRenameUnderConcurrency(t *testing.T) {
	withFastTitleTimers(t)

	a, _ := darActor(t, &SessionRecord{
		ID:          "sess-manual-race",
		CWD:         t.TempDir(),
		Title:       "Investigate flaky test…",
		TitleSource: "pending",
		Messages: []provider.Message{
			{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: "Investigate flaky test in runner"}},
			},
		},
	})
	a.gen = 1
	go a.run()
	defer func() {
		a.control <- shutdownMsg{}
		<-a.done
	}()

	started := make(chan struct{})
	release := make(chan struct{})
	client := &titleStubClient{
		handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
			close(started)
			<-release
			return closedTitleStream(provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "Flaky Runner Test Investigation"}},
				},
			}), nil
		},
	}

	w := &turnBridge{
		env: workerEnv{
			inbox:   a.inbox,
			done:    a.done,
			actorID: a.id,
		},
		snap:       workerSnapshot{gen: 1, epoch: a.epoch},
		client:     client,
		modelInfo:  provider.Model{ID: "deepseek-flash", ContextWindow: 524288, Reasoning: true},
		modelToUse: "deepseek-flash",
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.maybeAutoTitle()
	}()

	// Wait until the background LLM title call is actively in flight.
	<-started

	// User manually renames the session while auto-title is in flight.
	renameReply := make(chan any, 1)
	a.inbox <- Envelope{Payload: renameMsg{Title: "My Custom Manual Title", Reply: renameReply}}
	if err, ok := (<-renameReply).(error); ok && err != nil {
		t.Fatalf("manual rename failed: %v", err)
	}

	// Let the auto-title goroutine finish and deliver workerTitleMsg.
	close(release)
	wg.Wait()

	// Synchronize with actor loop via read hook.
	doneSync := make(chan struct{})
	var finalTitle, finalSource string
	a.inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
		finalTitle = act.rec.Title
		finalSource = act.rec.TitleSource
		close(doneSync)
	}}}
	<-doneSync

	if finalTitle != "My Custom Manual Title" || finalSource != "manual" {
		t.Fatalf("manual title was overwritten! title=%q source=%q", finalTitle, finalSource)
	}
}

func TestAutoTitleSurvivesTurn2GenBumpAndDeduplicatesConcurrentRequests(t *testing.T) {
	withFastTitleTimers(t)

	a, _ := darActor(t, &SessionRecord{
		ID:          "sess-gen-bump",
		CWD:         t.TempDir(),
		Title:       "Plano completo do projeto…",
		TitleSource: "pending",
		Messages: []provider.Message{
			{
				Role:    provider.RoleUser,
				Content: []provider.Content{provider.TextBlock{Text: "Plano completo do projeto MighT"}},
			},
		},
	})
	a.gen = 1
	go a.run()
	defer func() {
		a.control <- shutdownMsg{}
		<-a.done
	}()

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	client := &titleStubClient{
		handler: func(ctx context.Context, attempt int, req provider.Request) (<-chan provider.Event, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return closedTitleStream(provider.EventDone{
				Stop: provider.StopEnd,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{provider.TextBlock{Text: "Plano do Projeto MighT"}},
				},
			}), nil
		},
	}

	w1 := &turnBridge{
		env:        workerEnv{inbox: a.inbox, done: a.done, actorID: a.id},
		snap:       workerSnapshot{gen: 1, epoch: a.epoch},
		client:     client,
		modelInfo:  provider.Model{ID: "deepseek-flash", ContextWindow: 524288, Reasoning: true},
		modelToUse: "deepseek-flash",
	}
	w2 := &turnBridge{
		env:        workerEnv{inbox: a.inbox, done: a.done, actorID: a.id},
		snap:       workerSnapshot{gen: 2, epoch: a.epoch},
		client:     client,
		modelInfo:  provider.Model{ID: "deepseek-flash", ContextWindow: 524288, Reasoning: true},
		modelToUse: "deepseek-flash",
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w1.maybeAutoTitle()
	}()
	<-started

	// Simulate Turn 2 starting (e.g., Swarm board wake or queued turn) while
	// Turn 1's auto-title call is still in flight.
	bumped := make(chan struct{})
	a.inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
		act.gen = 2
		close(bumped)
	}}}
	<-bumped

	// Concurrent Turn-2 maybeAutoTitle must deduplicate via autoTitleInFlight.
	wg.Add(1)
	go func() {
		defer wg.Done()
		w2.maybeAutoTitle()
	}()

	// Allow w1 to finish and deliver the generated title.
	close(release)
	wg.Wait()

	doneSync := make(chan struct{})
	var finalTitle, finalSource string
	var inFlight bool
	a.inbox <- Envelope{Payload: hookMsg{fnActor: func(act *sessionActor) {
		finalTitle = act.rec.Title
		finalSource = act.rec.TitleSource
		inFlight = act.autoTitleInFlight
		close(doneSync)
	}}}
	<-doneSync

	if finalTitle != "Plano do Projeto MighT" || finalSource != "generated" {
		t.Fatalf("expected Turn-1 title to survive Turn-2 gen bump; got title=%q source=%q", finalTitle, finalSource)
	}
	if inFlight {
		t.Fatal("expected autoTitleInFlight to be cleared after workerTitleMsg")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected concurrent maybeAutoTitle to deduplicate to 1 LLM call, got %d", calls.Load())
	}
}
