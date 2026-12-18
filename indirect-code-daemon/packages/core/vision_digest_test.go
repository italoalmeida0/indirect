package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/provider"
)

type fakeImageReadTool struct{}

func (fakeImageReadTool) Name() string        { return "read" }
func (fakeImageReadTool) Description() string { return "Read image" }
func (fakeImageReadTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
}
func (fakeImageReadTool) Execute(_ context.Context, raw json.RawMessage, _ func(string)) (ToolResult, error) {
	var args struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(raw, &args)
	payload := []byte("img-bytes-for-" + args.Path)
	img := provider.ImageBlock{
		MimeType:   "image/jpeg",
		Data:       payload,
		SourcePath: args.Path,
		Width:      1568,
		Height:     882,
		OrigWidth:  3840,
		OrigHeight: 2160,
	}
	img.SHA256 = provider.ImageKey(img)
	return ToolResult{
		Content: []provider.Content{
			provider.TextBlock{Text: "Read image file [image/jpeg]"},
			img,
		},
		Attrs: []Attr{{Key: "path", Value: args.Path}, {Key: "media", Value: "image/jpeg"}},
	}, nil
}

func countRequestLiveImages(msgs []provider.Message) (int, []string) {
	count := 0
	var paths []string
	for _, m := range msgs {
		for _, c := range m.Content {
			switch b := c.(type) {
			case provider.ImageBlock:
				count++
				paths = append(paths, b.SourcePath)
			case provider.ToolResultBlock:
				for _, inner := range b.Content {
					if ib, ok := inner.(provider.ImageBlock); ok {
						count++
						paths = append(paths, ib.SourcePath)
					}
				}
			}
		}
	}
	return count, paths
}

type scriptedVisionClient struct {
	mu              sync.Mutex
	mainRequests    []provider.Request
	visionCalls     []string
	visionRequests  []provider.Request
	nextReadPath    string
	failVision      bool
	onVisionStream  func(ctx context.Context, src string) (string, error)
	mainHandler     func(callIdx int, req provider.Request) (provider.Message, error)
	warmForkErr     error
	standaloneCalls []provider.Request
}

func (c *scriptedVisionClient) Name() string { return "anthropic" }

func (c *scriptedVisionClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	if req.System == VisionTranscriberSystemPrompt {
		_, paths := countRequestLiveImages(req.Messages)
		src := "unknown"
		if len(paths) > 0 {
			src = paths[0]
		}
		c.visionCalls = append(c.visionCalls, src)
		reqCopy := req
		reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
		c.visionRequests = append(c.visionRequests, reqCopy)
		fail := c.failVision
		hook := c.onVisionStream
		c.mu.Unlock()
		if hook != nil {
			reply, err := hook(ctx, src)
			if err != nil {
				return nil, err
			}
			return singleMessageStream(req.Model, reply, provider.Usage{InputTokens: 250, OutputTokens: 45}), nil
		}
		if fail {
			return nil, errors.New("anthropic http 400: vision unavailable on sub-endpoint")
		}
		reply := fmt.Sprintf("- OCR from %s: `ERR_CODE_%s` visible in top banner\n- Layout: 1568x882 dashboard", src, strings.ToUpper(strings.TrimSuffix(src, ".png")))
		return singleMessageStream(req.Model, reply, provider.Usage{InputTokens: 250, OutputTokens: 45}), nil
	}

	isWarmFork := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Meta["compaction"] == "summarizer_fork"
	if isWarmFork {
		err := c.warmForkErr
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return singleMessageStream(req.Model, "## Goal\n- Warm fork summary.", provider.Usage{InputTokens: 100, OutputTokens: 30}), nil
	}
	if req.System == SummarizationSystemPrompt {
		reqCopy := req
		reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
		c.standaloneCalls = append(c.standaloneCalls, reqCopy)
		c.mu.Unlock()
		evs := submitCompactionSummaryEvents(
			req.Model,
			"tc_vision_standalone",
			"## Goal\n- Standalone narrative summary preserving OCR details.\n\n## Progress\n- Completed cleanly.",
			provider.Usage{InputTokens: 120, OutputTokens: 40},
		)
		out := make(chan provider.Event, len(evs))
		for _, ev := range evs {
			out <- ev
		}
		close(out)
		return out, nil
	}

	reqCopy := req
	reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
	c.mainRequests = append(c.mainRequests, reqCopy)
	callIdx := len(c.mainRequests) - 1
	readPath := c.nextReadPath
	c.nextReadPath = ""
	handler := c.mainHandler
	c.mu.Unlock()

	if handler != nil {
		msg, err := handler(callIdx, reqCopy)
		if err != nil {
			return nil, err
		}
		out := make(chan provider.Event, 8)
		go func() {
			defer close(out)
			out <- provider.EventStart{Provider: "anthropic", Model: req.Model}
			out <- provider.EventUsage{Usage: provider.Usage{InputTokens: 100, OutputTokens: 20}}
			out <- provider.EventDone{Stop: provider.StopEnd, Message: msg}
		}()
		return out, nil
	}

	if readPath != "" {
		rawArgs, _ := json.Marshal(map[string]string{"path": readPath})
		tc := provider.ToolCallBlock{ID: fmt.Sprintf("tc_%d", callIdx+1), Name: "read", Arguments: rawArgs}
		out := make(chan provider.Event, 8)
		go func() {
			defer close(out)
			out <- provider.EventStart{Provider: "anthropic", Model: req.Model}
			out <- provider.EventToolStart{ID: tc.ID, Name: tc.Name}
			out <- provider.EventToolArgs{ID: tc.ID, Delta: string(rawArgs)}
			out <- provider.EventToolEnd{ID: tc.ID}
			out <- provider.EventUsage{Usage: provider.Usage{InputTokens: 100, OutputTokens: 25}}
			out <- provider.EventDone{
				Stop: provider.StopToolUse,
				Message: provider.Message{
					Role:    provider.RoleAssistant,
					Content: []provider.Content{tc},
				},
			}
		}()
		return out, nil
	}

	return singleMessageStream(req.Model, fmt.Sprintf("Inspected step %d", callIdx+1), provider.Usage{InputTokens: 100, OutputTokens: 20}), nil
}

func singleMessageStream(model, text string, usage provider.Usage) <-chan provider.Event {
	out := make(chan provider.Event, 8)
	go func() {
		defer close(out)
		out <- provider.EventStart{Provider: "anthropic", Model: model}
		out <- provider.EventTextDelta{Delta: text}
		out <- provider.EventUsage{Usage: usage}
		out <- provider.EventDone{
			Stop: provider.StopEnd,
			Message: provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: text}},
			},
		}
	}()
	return out
}

func TestHysteresisWireImageWindow6To3AndRereadCacheHit(t *testing.T) {
	t.Parallel()
	client := &scriptedVisionClient{}
	reg := NewRegistry(fakeImageReadTool{})
	ag := NewAgent(client, "claude-sonnet-4-6", "sys", reg)
	ag.MaxWireImages = 6
	ag.KeepWireImages = 3

	// Run 10 sequential turns, each reading img-1.png .. img-10.png.
	// Expected live image counts on the post-tool main request of each turn:
	// Turn 1..6: 1, 2, 3, 4, 5, 6 (no eviction yet!)
	// Turn 7 (7th image read > 6): latches down to 3 (evicts img-1..img-4 -> keeps img-5, img-6, img-7)
	// Turn 8..10: grows 4, 5, 6 WITHOUT re-evicting img-5!
	wantPostReadLive := []int{1, 2, 3, 4, 5, 6, 3, 4, 5, 6}
	for i := 1; i <= 10; i++ {
		imgName := fmt.Sprintf("img-%d.png", i)
		client.mu.Lock()
		client.nextReadPath = imgName
		client.mu.Unlock()

		if err := ag.Prompt(context.Background(), fmt.Sprintf("Read %s", imgName), nil, nil); err != nil {
			t.Fatalf("turn %d Prompt failed: %v", i, err)
		}
		client.mu.Lock()
		lastReq := client.mainRequests[len(client.mainRequests)-1]
		client.mu.Unlock()

		gotLive, livePaths := countRequestLiveImages(lastReq.Messages)
		if gotLive != wantPostReadLive[i-1] {
			t.Fatalf("turn %d: expected %d live wire images, got %d (%v)", i, wantPostReadLive[i-1], gotLive, livePaths)
		}
	}

	// Verify turns 7..10 only triggered the 4 vision transcriptions at turn 7 (hysteresis prevented churn on 8..10).
	client.mu.Lock()
	visionCallsAfter10 := append([]string(nil), client.visionCalls...)
	lastReq10 := client.mainRequests[len(client.mainRequests)-1]
	client.mu.Unlock()
	if len(visionCallsAfter10) != 4 {
		t.Fatalf("expected exactly 4 vision transcriptions across 10 reads (6->3 latch), got %d: %v", len(visionCallsAfter10), visionCallsAfter10)
	}

	// Verify dehydrated wire blocks carry [Visual Digest — img-1.png ...] + OCR text,
	// while raw ag.History() still preserves all 10 ImageBlocks untouched for WAL/UI!
	serializedWire := SerializeConversation(lastReq10.Messages)
	if !strings.Contains(serializedWire, "[Visual Digest — img-1.png") || !strings.Contains(serializedWire, "ERR_CODE_IMG-1") {
		t.Fatalf("expected wire messages to contain Visual Digest + OCR for img-1.png, got:\n%s", serializedWire)
	}
	rawLive, _ := countRequestLiveImages(ag.History())
	if rawLive != 10 {
		t.Fatalf("expected raw agent history to preserve all 10 ImageBlocks untouched, got %d", rawLive)
	}
	if ag.Cost().InputTokens <= 20*100 {
		t.Fatalf("expected subagent vision usage recorded on agent.Cost(), got %+v", ag.Cost())
	}

	// Turn 11: re-read img-1.png at a NEW msgIdx!
	// Now live count reaches 7 -> latches down to 3 (img-9, img-10, and the NEW img-1!).
	// Moreover img-1's SHA256 digest is ALREADY cached, while img-5..img-8 get transcribed (4 new vision calls, NOT re-transcribing img-1).
	client.mu.Lock()
	client.nextReadPath = "img-1.png"
	client.mu.Unlock()
	if err := ag.Prompt(context.Background(), "Re-read img-1.png fresh", nil, nil); err != nil {
		t.Fatalf("turn 11 re-read failed: %v", err)
	}
	client.mu.Lock()
	lastReq11 := client.mainRequests[len(client.mainRequests)-1]
	visionCallsAfter11 := append([]string(nil), client.visionCalls...)
	client.mu.Unlock()

	gotLive11, livePaths11 := countRequestLiveImages(lastReq11.Messages)
	if gotLive11 != 3 || livePaths11[len(livePaths11)-1] != "img-1.png" {
		t.Fatalf("expected re-read img-1.png at new msgIdx to stay LIVE in 3-image tail, got %d (%v)", gotLive11, livePaths11)
	}
	img1Transcriptions := 0
	for _, p := range visionCallsAfter11 {
		if p == "img-1.png" {
			img1Transcriptions++
		}
	}
	if img1Transcriptions != 1 {
		t.Fatalf("expected img-1.png to be transcribed only ONCE thanks to SHA256 digest cache, got %d (%v)", img1Transcriptions, visionCallsAfter11)
	}
}

func TestVisionDigestDeterministicFallbackAndWarmPrefix400FallbackToSummarizer(t *testing.T) {
	// 1. Deterministic fallback when vision transcription errors: extracts metadata + nearby assistant observations.
	client := &scriptedVisionClient{
		failVision:  true,
		warmForkErr: errors.New(`anthropic http 400: {"type":"error","error":{"type":"invalid_request_error","message":"Too many images: 8 > 5"}}`),
	}
	reg := NewRegistry(fakeImageReadTool{})
	ag := NewAgent(client, "claude-sonnet-4-6", "sys", reg)
	ag.MaxWireImages = 2
	ag.KeepWireImages = 1

	img1 := provider.ImageBlock{MimeType: "image/jpeg", Data: []byte("raw-1"), SourcePath: "auth-error.png", Width: 1568, Height: 882, OrigWidth: 3840, OrigHeight: 2160}
	img2 := provider.ImageBlock{MimeType: "image/jpeg", Data: []byte("raw-2"), SourcePath: "net-panel.png", Width: 1280, Height: 720}
	img3 := provider.ImageBlock{MimeType: "image/jpeg", Data: []byte("raw-3"), SourcePath: "final-fix.png", Width: 1280, Height: 720}

	ag.SetMessages([]provider.Message{
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Inspect auth screenshot"}, img1}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "The screenshot shows HTTP 502 Bad Gateway and ECONNREFUSED on 127.0.0.1:5432."}}},
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Here is network panel"}, img2}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "Network waterfall confirms /api/login timed out after 30000ms."}}},
		{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "And final fix"}, img3}},
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "Login succeeded with 200 OK."}}},
	})

	if err := ag.Prompt(context.Background(), "Summarize status", nil, nil); err != nil {
		t.Fatalf("Prompt with fallback digests failed: %v", err)
	}
	chain := ag.CompactionChain()
	if chain == nil {
		t.Fatalf("expected non-nil CompactionState with cached fallback digests")
	}
	d1 := chain.ImageDigests[provider.ImageKey(img1)]
	if !strings.Contains(d1, "auth-error.png") || !strings.Contains(d1, "ECONNREFUSED") {
		t.Fatalf("expected deterministic fallback digest to include metadata + nearby assistant observation, got:\n%s", d1)
	}

	// Verify SerializeConversationWithDigests includes [Visual Digest — ...] for user/tool images.
	ser := SerializeConversationWithDigests(ag.History(), chain.ImageDigests)
	if !strings.Contains(ser, "[Visual Digest — auth-error.png") || !strings.Contains(ser, "ECONNREFUSED") {
		t.Fatalf("expected SerializeConversationWithDigests to include digest text, got:\n%s", ser)
	}

	// 2. Compact: warm-prefix fork fails with 400 Too many images -> MUST fall back to standalone runSummarizer
	// (NOT MechanicalBlockSummary!) and pass digested text to standalone summarizer.
	summary, err := ag.Compact(context.Background(), 2, nil)
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if !strings.Contains(summary, "Standalone narrative summary preserving OCR details") {
		t.Fatalf("expected standalone LLM summarizer output instead of mechanical summary, got:\n%s", summary)
	}
	client.mu.Lock()
	standaloneCount := len(client.standaloneCalls)
	var standalonePrompt string
	if standaloneCount > 0 {
		standalonePrompt = SerializeConversation(client.standaloneCalls[0].Messages)
	}
	client.mu.Unlock()
	if standaloneCount != 1 || !strings.Contains(standalonePrompt, "ECONNREFUSED") {
		t.Fatalf("expected 1 pixel-free standalone summarizer call carrying OCR digest, got %d calls, prompt:\n%s", standaloneCount, standalonePrompt)
	}
}

func TestReactiveVisionSheddingAndFiniteOverflowTermination(t *testing.T) {
	t.Parallel()
	mkImages := func(n int) []provider.Message {
		var msgs []provider.Message
		for i := 1; i <= n; i++ {
			img := provider.ImageBlock{
				MimeType:   "image/jpeg",
				Data:       []byte(fmt.Sprintf("bytes-%d", i)),
				SourcePath: fmt.Sprintf("shot-%d.png", i),
				Width:      1024,
				Height:     768,
			}
			msgs = append(msgs,
				provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("img %d", i)}, img}},
				provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("observed %d", i)}}},
			)
		}
		return msgs
	}

	t.Run("400_too_many_images_escaped_gt_learns_cap_and_recovers", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			live, _ := countRequestLiveImages(req.Messages)
			if live > 2 {
				return provider.Message{}, errors.New(`anthropic http 400: {"error":{"message":"Too many images: 5 \u003e 2"}}`)
			}
			return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "recovered at <=2 images"}}}, nil
		}
		ag := NewAgent(client, "m", "sys", NewRegistry())
		ag.SetMessages(mkImages(5))
		if err := ag.Prompt(context.Background(), "go", nil, nil); err != nil {
			t.Fatalf("expected reactive recovery on 5 > 2 cap, got: %v", err)
		}
		st := ag.CompactionChain()
		if st == nil || st.LearnedMaxImages == nil || *st.LearnedMaxImages != 2 {
			t.Fatalf("expected *LearnedMaxImages == 2, got %+v", st)
		}
		if len(client.mainRequests) != 2 {
			t.Fatalf("expected 2 main requests (1 fail + 1 immediate recovery), got %d", len(client.mainRequests))
		}
	})

	t.Run("400_vision_unsupported_learns_zero_without_vision_subcalls", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			live, _ := countRequestLiveImages(req.Messages)
			if live > 0 {
				return provider.Message{}, errors.New(`openai http 400: model does not support image input`)
			}
			return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "text-only recovered"}}}, nil
		}
		ag := NewAgent(client, "deepseek-chat", "sys", NewRegistry())
		ag.SetMessages(mkImages(3))
		if err := ag.Prompt(context.Background(), "go", nil, nil); err != nil {
			t.Fatalf("expected reactive recovery for text-only model, got: %v", err)
		}
		st := ag.CompactionChain()
		if st == nil || st.LearnedMaxImages == nil || *st.LearnedMaxImages != 0 {
			t.Fatalf("expected *LearnedMaxImages == 0, got %+v", st)
		}
		if len(client.visionCalls) != 0 {
			t.Fatalf("expected ZERO vision transcription subcalls when model rejects vision, got %v", client.visionCalls)
		}
	})

	t.Run("413_payload_too_large_halves_down_and_recovers", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			live, _ := countRequestLiveImages(req.Messages)
			if live > 1 {
				return provider.Message{}, errors.New(`anthropic http 413: Payload Too Large`)
			}
			return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "413 recovered"}}}, nil
		}
		ag := NewAgent(client, "m", "sys", NewRegistry())
		ag.SetMessages(mkImages(4))
		if err := ag.Prompt(context.Background(), "go", nil, nil); err != nil {
			t.Fatalf("expected 413 halving recovery (4 -> 2 -> 1), got: %v", err)
		}
		if len(client.mainRequests) != 3 {
			t.Fatalf("expected 3 main requests (4 -> 2 -> 1), got %d", len(client.mainRequests))
		}
	})

	t.Run("context_overflow_dehydrates_images_and_terminates_finitely_after_pass_2", func(t *testing.T) {
		client := &scriptedVisionClient{}
		var seenLiveCounts []int
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			live, _ := countRequestLiveImages(req.Messages)
			seenLiveCounts = append(seenLiveCounts, live)
			return provider.Message{}, errors.New(`anthropic http 400: prompt is too long: 250000 tokens > 200000 maximum`)
		}
		ag := NewAgent(client, "m", "sys", NewRegistry())
		ag.SetMessages(mkImages(4))
		err := ag.Prompt(context.Background(), "go", nil, nil)
		if err == nil || !IsContextOverflow(err) {
			t.Fatalf("expected terminal context overflow error after Pass 2, got: %v", err)
		}
		// CRITICAL: must NEVER enter infinite retry loop! Exactly 3 main attempts:
		// Attempt 1 (initial: 4 images) -> Pass 1 (<=2 images) -> Pass 2 (0 images) -> STOP!
		if len(seenLiveCounts) != 3 {
			t.Fatalf("expected finite termination in exactly 3 main attempts (no infinite retry loop!), got %d attempts: %v", len(seenLiveCounts), seenLiveCounts)
		}
		if seenLiveCounts[1] > 2 {
			t.Fatalf("expected Overflow Pass 1 to cap live images <= 2, got %d", seenLiveCounts[1])
		}
		if seenLiveCounts[2] != 0 {
			t.Fatalf("expected Overflow Pass 2 to dehydrate live images to 0, got %d", seenLiveCounts[2])
		}
	})
}

func TestCancelledVisionTranscriptionNeverPoisonsDigestsOrEvictsImages(t *testing.T) {
	t.Parallel()
	var seeded []provider.Message
	var imgKeys []string
	for i := 1; i <= 7; i++ {
		img := provider.ImageBlock{
			MimeType:   "image/jpeg",
			Data:       []byte(fmt.Sprintf("cancel-test-bytes-%d", i)),
			SourcePath: fmt.Sprintf("img-%d.png", i),
			Width:      1568,
			Height:     882,
		}
		imgKeys = append(imgKeys, provider.ImageKey(img))
		seeded = append(seeded,
			provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("Inspect %d", i)}, img}},
			provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("Observed %d", i)}}},
		)
	}

	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()

	client := &scriptedVisionClient{
		onVisionStream: func(ctx context.Context, src string) (string, error) {
			// Simulate user clicking Stop while LLM OCR transcription is in flight.
			cancelTurn()
			return "", ctx.Err()
		},
	}
	ag := NewAgent(client, "claude-sonnet-4-6", "sys", NewRegistry())
	ag.MaxWireImages = 6
	ag.KeepWireImages = 3
	ag.SetMessages(seeded)

	var stateMu sync.Mutex
	onStateCalls := 0
	ag.OnCompactionState = func(_ *CompactionState) {
		stateMu.Lock()
		onStateCalls++
		stateMu.Unlock()
	}

	// 1. Cancelled Prompt mid-transcription must NOT persist deterministic fallback digests or evict images.
	err := ag.Prompt(turnCtx, "Analyze all 7 screenshots", nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from stopped turn, got: %v", err)
	}
	if st := ag.CompactionChain(); st != nil && (len(st.ImageDigests) > 0 || len(st.EvictedImages) > 0) {
		t.Fatalf("expected cancelled turn to leave ImageDigests and EvictedImages completely untouched, got: %+v", st)
	}
	stateMu.Lock()
	gotCallsAfterCancel := onStateCalls
	stateMu.Unlock()
	if gotCallsAfterCancel != 0 {
		t.Fatalf("expected OnCompactionState NOT to fire on cancelled turn, got %d calls", gotCallsAfterCancel)
	}

	// 2. Direct pre-cancelled context calls into prepareWireImages / shedWireImagesReactive / ensureSpanImageDigests
	// must also leave CompactionState untouched.
	preCancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	ag.prepareWireImagesWithProgress(preCancelled, nil)
	capTwo := 2
	shed, _ := ag.shedWireImagesReactiveWithProgress(preCancelled, &capTwo, 2, false, nil)
	if shed != 0 {
		t.Fatalf("expected shedWireImagesReactiveWithProgress with cancelled ctx to shed 0 images, got %d", shed)
	}
	spanState := &CompactionState{}
	ag.ensureSpanImageDigestsAt(preCancelled, ag.History(), 0, 0, len(ag.History()), spanState, nil)
	if len(spanState.ImageDigests) != 0 {
		t.Fatalf("expected ensureSpanImageDigests with cancelled ctx to write 0 digests, got %v", spanState.ImageDigests)
	}
	if st := ag.CompactionChain(); st != nil && (len(st.ImageDigests) > 0 || len(st.EvictedImages) > 0 || st.LearnedMaxImages != nil) {
		t.Fatalf("expected pre-cancelled helpers to leave CompactionState clean, got: %+v", st)
	}

	// 3. Follow-up uncancelled turn MUST run real LLM OCR transcription (never stuck on metadata-only fallback!)
	// and evict 7 -> 3 cleanly.
	client.mu.Lock()
	client.onVisionStream = nil
	client.visionCalls = nil
	client.mu.Unlock()

	if err := ag.Prompt(context.Background(), "Retry after stop", nil, nil); err != nil {
		t.Fatalf("expected follow-up Prompt after stop to succeed, got: %v", err)
	}

	st := ag.CompactionChain()
	if st == nil || len(st.ImageDigests) != 4 || len(st.EvictedImages) != 4 {
		t.Fatalf("expected 4 genuine OCR digests and 4 evicted occurrences on follow-up turn, got: %+v", st)
	}
	for i := 0; i < 4; i++ {
		d := st.ImageDigests[imgKeys[i]]
		wantTag := fmt.Sprintf("ERR_CODE_IMG-%d", i+1)
		if !strings.Contains(d, wantTag) || strings.Contains(d, "Image metadata:") {
			t.Fatalf("expected genuine LLM OCR digest (%s) for img-%d.png without metadata-only poisoning, got:\n%s", wantTag, i+1, d)
		}
	}

	client.mu.Lock()
	lastReq := client.mainRequests[len(client.mainRequests)-1]
	client.mu.Unlock()
	liveCount, livePaths := countRequestLiveImages(lastReq.Messages)
	if liveCount != 3 {
		t.Fatalf("expected 3 live wire images after 7->3 latch, got %d (%v)", liveCount, livePaths)
	}
	stateMu.Lock()
	gotCallsAfterRetry := onStateCalls
	stateMu.Unlock()
	if gotCallsAfterRetry != 1 {
		t.Fatalf("expected OnCompactionState to fire once on uncancelled turn, got %d", gotCallsAfterRetry)
	}
}

func TestOpaque400InvalidRequestShedsImagesBoundedAndRecovers(t *testing.T) {
	t.Parallel()
	const opaqueErr = `anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"The provider rejected this request (type: invalid_request_error)."}}`

	mkImages := func(n int) []provider.Message {
		var msgs []provider.Message
		for i := 1; i <= n; i++ {
			img := provider.ImageBlock{
				MimeType:   "image/jpeg",
				Data:       []byte(fmt.Sprintf("opaque-img-%d", i)),
				SourcePath: fmt.Sprintf("guide-%d.jpg", i),
				Width:      1200,
				Height:     900,
			}
			msgs = append(msgs,
				provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("img %d", i)}, img}},
				provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("noted %d", i)}}},
			)
		}
		return msgs
	}

	t.Run("recovers_from_opaque_400_with_live_images_without_latching_vision_off", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			live, _ := countRequestLiveImages(req.Messages)
			if live > 2 {
				return provider.Message{}, errors.New(opaqueErr)
			}
			return provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "recovered after opaque 400"}}}, nil
		}
		ag := NewAgent(client, "claude-opus-4-6", "sys", NewRegistry())
		ag.SetMessages(mkImages(3))

		if err := ag.Prompt(context.Background(), "continue analysis", nil, nil); err != nil {
			t.Fatalf("expected opaque-400 image shedding recovery, got error: %v", err)
		}
		if len(client.mainRequests) != 2 {
			t.Fatalf("expected exactly 2 main requests (1 fail + 1 retry), got %d", len(client.mainRequests))
		}
		liveAttempt1, _ := countRequestLiveImages(client.mainRequests[0].Messages)
		liveAttempt2, _ := countRequestLiveImages(client.mainRequests[1].Messages)
		if liveAttempt1 != 3 || liveAttempt2 != 0 {
			t.Fatalf("expected live images 3 -> 0 across opaque-400 retry, got %d -> %d", liveAttempt1, liveAttempt2)
		}
		if !strings.Contains(SerializeConversation(client.mainRequests[1].Messages), "[Visual Digest — guide-1.jpg") {
			t.Fatalf("expected shed retry request to include visual digest text")
		}
		st := ag.CompactionChain()
		if st == nil || len(st.EvictedImages) != 3 {
			t.Fatalf("expected 3 evicted image occurrences persisted, got %+v", st)
		}
		if st.LearnedMaxImages != nil {
			t.Fatalf("opaque 400 fallback must NOT permanently latch LearnedMaxImages, got %d", *st.LearnedMaxImages)
		}

		// Turn 2 must succeed on the first try (not bricked by resurrected images).
		if err := ag.Prompt(context.Background(), "follow-up question", nil, nil); err != nil {
			t.Fatalf("follow-up Turn 2 failed: %v", err)
		}
		if len(client.mainRequests) != 3 {
			t.Fatalf("expected Turn 2 to succeed on 1st attempt (3 total main requests), got %d", len(client.mainRequests))
		}
	})

	t.Run("terminates_finitely_after_one_retry_when_400_unrelated_to_images", func(t *testing.T) {
		client := &scriptedVisionClient{failVision: true}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			return provider.Message{}, errors.New(opaqueErr)
		}
		ag := NewAgent(client, "claude-opus-4-6", "sys", NewRegistry())
		ag.SetMessages(mkImages(3))

		err := ag.Prompt(context.Background(), "continue", nil, nil)
		if err == nil {
			t.Fatal("expected error when opaque 400 persists after shedding images")
		}
		if len(client.mainRequests) != 2 {
			t.Fatalf("expected exactly 2 main attempts (initial + 1 bounded shed retry, never looping), got %d", len(client.mainRequests))
		}
	})

	t.Run("zero_live_images_fails_fast_without_retry", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			return provider.Message{}, errors.New(opaqueErr)
		}
		ag := NewAgent(client, "claude-opus-4-6", "sys", NewRegistry())

		err := ag.Prompt(context.Background(), "text only", nil, nil)
		if err == nil {
			t.Fatal("expected opaque 400 error to fail")
		}
		if len(client.mainRequests) != 1 {
			t.Fatalf("expected 1 main attempt with 0 live images, got %d", len(client.mainRequests))
		}
	})

	t.Run("explicit_non_image_400_does_not_shed_images", func(t *testing.T) {
		client := &scriptedVisionClient{}
		client.mainHandler = func(callIdx int, req provider.Request) (provider.Message, error) {
			return provider.Message{}, errors.New(`anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"messages.2.content.0: unexpected tool_use_id found in tool_result blocks"}}`)
		}
		ag := NewAgent(client, "claude-opus-4-6", "sys", NewRegistry())
		ag.SetMessages(mkImages(2))

		err := ag.Prompt(context.Background(), "continue", nil, nil)
		if err == nil {
			t.Fatal("expected tool_use_id 400 error to fail")
		}
		if len(client.mainRequests) != 1 {
			t.Fatalf("expected explicit tool_use_id 400 to fail fast without shedding images (1 attempt), got %d", len(client.mainRequests))
		}
		if st := ag.CompactionChain(); st != nil && len(st.EvictedImages) > 0 {
			t.Fatalf("explicit tool_use_id 400 must not evict live images: %+v", st)
		}
	})
}

func TestVisionDigestDisablesReasoningAndUsesSafeMaxTokens(t *testing.T) {
	t.Parallel()
	seedImages := func() []provider.Message {
		var seeded []provider.Message
		for i := 1; i <= 3; i++ {
			img := provider.ImageBlock{
				MimeType:   "image/png",
				Data:       []byte(fmt.Sprintf("png-%d", i)),
				SourcePath: fmt.Sprintf("screen-%d.png", i),
				Width:      1280,
				Height:     720,
			}
			seeded = append(seeded,
				provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("img %d", i)}, img}},
				provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("ok %d", i)}}},
			)
		}
		return seeded
	}

	if VisionTranscriberTimeout != 60*time.Second {
		t.Fatalf("VisionTranscriberTimeout = %v, want %v", VisionTranscriberTimeout, 60*time.Second)
	}
	if VisionTranscriberMaxTokens != 6144 {
		t.Fatalf("VisionTranscriberMaxTokens = %d, want 6144", VisionTranscriberMaxTokens)
	}

	t.Run("reasoning_enabled_uses_low_tier_and_6144_max_tokens_and_60s_timeout", func(t *testing.T) {
		var dlMu sync.Mutex
		var seenDeadlines []time.Duration
		client := &scriptedVisionClient{
			onVisionStream: func(ctx context.Context, src string) (string, error) {
				if dl, ok := ctx.Deadline(); ok {
					dlMu.Lock()
					seenDeadlines = append(seenDeadlines, time.Until(dl))
					dlMu.Unlock()
				}
				return fmt.Sprintf("- OCR from %s: ok", src), nil
			},
		}
		ag := NewAgent(client, "deepseek-flash", "sys", NewRegistry(fakeImageReadTool{}))
		ag.Reasoning = "high"
		ag.MaxWireImages = 2
		ag.KeepWireImages = 1
		ag.SetMessages(seedImages())

		if err := ag.Prompt(context.Background(), "inspect", nil, nil); err != nil {
			t.Fatalf("Prompt failed: %v", err)
		}
		client.mu.Lock()
		vReqs := append([]provider.Request(nil), client.visionRequests...)
		client.mu.Unlock()
		if len(vReqs) == 0 {
			t.Fatalf("expected vision digest requests, got 0")
		}
		if len(seenDeadlines) != len(vReqs) {
			t.Fatalf("expected deadline on every vision call, got %d of %d", len(seenDeadlines), len(vReqs))
		}
		for i, rem := range seenDeadlines {
			if rem < 45*time.Second || rem > 65*time.Second {
				t.Fatalf("vision request %d timeout remaining = %v, want ~60s", i, rem)
			}
		}
		for i, vr := range vReqs {
			if vr.Reasoning != "low" {
				t.Fatalf("vision request %d Reasoning = %q, want %q", i, vr.Reasoning, "low")
			}
			if vr.MaxTokens != VisionTranscriberMaxTokens {
				t.Fatalf("vision request %d MaxTokens = %d, want %d", i, vr.MaxTokens, VisionTranscriberMaxTokens)
			}
			// Verify wire serialization through GatewayAnthropic for deepseek-flash
			// emits thinking:{type:"enabled",budget_tokens:2048}, output_config:{effort:"low"},
			// and max_tokens:6144 (leaving ample visible output headroom even after thinking bursts).
			anth := provider.NewGatewayAnthropic("gw_k", "http://gw/anthropic/v1", provider.Model{
				ID:                "deepseek-flash",
				Reasoning:         true,
				ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "xhigh": "xhigh", "max": "max"},
				ContextWindow:     524288,
				MaxOutput:         65536,
			})
			_, body, err := provider.BuildWireRequest(anth, vr)
			if err != nil {
				t.Fatalf("BuildWireRequest failed: %v", err)
			}
			var wire map[string]any
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("unmarshal wire: %v", err)
			}
			thinking, _ := wire["thinking"].(map[string]any)
			if thinking == nil || thinking["type"] != "enabled" || int(thinking["budget_tokens"].(float64)) != 2048 {
				t.Fatalf("wire thinking = %#v, want {type: enabled, budget_tokens: 2048}; raw=%s", thinking, string(body))
			}
			outCfg, _ := wire["output_config"].(map[string]any)
			if outCfg == nil || outCfg["effort"] != "low" {
				t.Fatalf("wire output_config = %#v, want {effort: low}; raw=%s", outCfg, string(body))
			}
			if int(wire["max_tokens"].(float64)) != 6144 {
				t.Fatalf("wire max_tokens = %v, want 6144", wire["max_tokens"])
			}

			// Verify a non-reasoning model clamps "low" cleanly back to disabled on the wire.
			nonReasonAnth := provider.NewGatewayAnthropic("gw_k", "http://gw/anthropic/v1", provider.Model{
				ID:            "gpt-4o",
				Reasoning:     false,
				ContextWindow: 128000,
				MaxOutput:     16384,
			})
			_, nrBody, err := provider.BuildWireRequest(nonReasonAnth, vr)
			if err != nil {
				t.Fatalf("BuildWireRequest(non-reasoning) failed: %v", err)
			}
			var nrWire map[string]any
			if err := json.Unmarshal(nrBody, &nrWire); err != nil {
				t.Fatalf("unmarshal non-reasoning wire: %v", err)
			}
			nrThinking, _ := nrWire["thinking"].(map[string]any)
			if nrThinking == nil || nrThinking["type"] != "disabled" {
				t.Fatalf("non-reasoning wire thinking = %#v, want {type: disabled}; raw=%s", nrThinking, string(nrBody))
			}
			if _, hasOutCfg := nrWire["output_config"]; hasOutCfg {
				t.Fatalf("non-reasoning wire request must omit output_config: %s", string(nrBody))
			}
		}
	})

	t.Run("reasoning_off_session_keeps_reasoning_disabled_with_6144_max_tokens", func(t *testing.T) {
		for _, offVal := range []string{"", "off"} {
			client := &scriptedVisionClient{}
			ag := NewAgent(client, "deepseek-flash", "sys", NewRegistry(fakeImageReadTool{}))
			ag.Reasoning = offVal
			ag.MaxWireImages = 2
			ag.KeepWireImages = 1
			ag.SetMessages(seedImages())

			if err := ag.Prompt(context.Background(), "inspect", nil, nil); err != nil {
				t.Fatalf("Prompt(reasoning=%q) failed: %v", offVal, err)
			}
			client.mu.Lock()
			vReqs := append([]provider.Request(nil), client.visionRequests...)
			client.mu.Unlock()
			if len(vReqs) == 0 {
				t.Fatalf("reasoning=%q: expected vision digest requests, got 0", offVal)
			}
			for i, vr := range vReqs {
				if vr.Reasoning != "" {
					t.Fatalf("reasoning=%q vision request %d Reasoning = %q, want empty", offVal, i, vr.Reasoning)
				}
				if vr.MaxTokens != VisionTranscriberMaxTokens {
					t.Fatalf("reasoning=%q vision request %d MaxTokens = %d, want %d", offVal, i, vr.MaxTokens, VisionTranscriberMaxTokens)
				}
				anth := provider.NewGatewayAnthropic("gw_k", "http://gw/anthropic/v1", provider.Model{
					ID:                "deepseek-flash",
					Reasoning:         true,
					ReasoningLevelMap: map[string]string{"low": "low", "high": "high", "xhigh": "xhigh", "max": "max"},
					ContextWindow:     524288,
					MaxOutput:         65536,
				})
				_, body, err := provider.BuildWireRequest(anth, vr)
				if err != nil {
					t.Fatalf("BuildWireRequest failed: %v", err)
				}
				var wire map[string]any
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatalf("unmarshal wire: %v", err)
				}
				thinking, _ := wire["thinking"].(map[string]any)
				if thinking == nil || thinking["type"] != "disabled" {
					t.Fatalf("reasoning=%q wire thinking = %#v, want {type: disabled}; raw=%s", offVal, thinking, string(body))
				}
				if _, hasOutCfg := wire["output_config"]; hasOutCfg {
					t.Fatalf("reasoning=%q vision wire request must omit output_config: %s", offVal, string(body))
				}
				if int(wire["max_tokens"].(float64)) != 6144 {
					t.Fatalf("reasoning=%q wire max_tokens = %v, want 6144", offVal, wire["max_tokens"])
				}
			}
		}
	})

	t.Run("zero_visible_text_falls_back_cleanly_to_deterministic_digest", func(t *testing.T) {
		client := &scriptedVisionClient{
			onVisionStream: func(_ context.Context, _ string) (string, error) {
				// Simulate max_tokens exhausted during thinking with zero visible text.
				return "   ", nil
			},
		}
		ag := NewAgent(client, "deepseek-flash", "sys", NewRegistry(fakeImageReadTool{}))
		ag.Reasoning = "max"
		ag.MaxWireImages = 2
		ag.KeepWireImages = 1
		ag.SetMessages(seedImages())

		if err := ag.Prompt(context.Background(), "inspect", nil, nil); err != nil {
			t.Fatalf("Prompt failed on zero-text vision response: %v", err)
		}
		st := ag.CompactionChain()
		if st == nil || len(st.ImageDigests) == 0 {
			t.Fatalf("expected fallback deterministic digests stored, got %+v", st)
		}
		for k, d := range st.ImageDigests {
			if !strings.Contains(d, "Image metadata:") {
				t.Fatalf("digest[%s] = %q, want deterministic metadata fallback", k, d)
			}
		}
	})
}

func TestBuildDeterministicImageDigestNeverScrapesReasoningOrUnrelatedTurns(t *testing.T) {
	t.Parallel()
	cardImg := provider.ImageBlock{
		MimeType:   "image/png",
		Data:       []byte("card-png-bytes"),
		SourcePath: "mockups/08. MighT Card.png",
		Width:      1440,
		Height:     900,
	}

	t.Run("ignores_reasoning_blocks_and_later_tool_turns", func(t *testing.T) {
		history := []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ToolCallBlock{ID: "tc1", Name: "read", Arguments: json.RawMessage(`{"path":"mockups/08. MighT Card.png"}`)},
			}},
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc1", Content: []provider.Content{
					provider.TextBlock{Text: "Read image"},
					cardImg,
				}},
			}},
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ReasoningBlock{Summary: "Now let's parse the .numbers Apple IWA protobuf archive next."},
				provider.ToolCallBlock{ID: "tc2", Name: "bash", Arguments: json.RawMessage(`{"command":"python parse.py","summary":"parse numbers"}`)},
			}},
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc2", Content: []provider.Content{
					provider.TextBlock{Text: "IWA protobuf stream decoded"},
				}},
			}},
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.TextBlock{Text: "The .numbers file uses Snappy-compressed IWA protobuf streams."},
			}},
		}
		got := BuildDeterministicImageDigest(history, 1, cardImg)
		if !strings.Contains(got, "mockups/08. MighT Card.png") {
			t.Fatalf("expected factual image metadata, got:\n%s", got)
		}
		for _, forbidden := range []string{"protobuf", ".numbers", "IWA", "Snappy", "Prior assistant observations"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("deterministic digest leaked %q from unrelated thinking/later turns:\n%s", forbidden, got)
			}
		}
	})

	t.Run("parallel_tool_batch_excludes_unrelated_file_text_but_keeps_named_image_observation", func(t *testing.T) {
		historyUnrelated := []provider.Message{
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc1", Content: []provider.Content{cardImg}},
			}},
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc2", Content: []provider.Content{provider.TextBlock{Text: "budget.numbers bytes"}}},
			}},
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ReasoningBlock{Summary: "secret thinking about protobuf"},
				provider.TextBlock{Text: "The budget.numbers spreadsheet has 4 sheets of pricing tables."},
			}},
		}
		gotUnrelated := BuildDeterministicImageDigest(historyUnrelated, 0, cardImg)
		if strings.Contains(gotUnrelated, "budget.numbers") || strings.Contains(gotUnrelated, "protobuf") {
			t.Fatalf("multi-tool batch attributed unrelated file commentary to image:\n%s", gotUnrelated)
		}

		historyNamed := []provider.Message{
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc1", Content: []provider.Content{cardImg}},
			}},
			{Role: provider.RoleTool, Content: []provider.Content{
				provider.ToolResultBlock{CallID: "tc2", Content: []provider.Content{provider.TextBlock{Text: "other.txt"}}},
			}},
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ReasoningBlock{Summary: "internal scratchpad should never leak"},
				provider.TextBlock{Text: "In 08. MighT Card.png, the card uses a purple gradient with white title."},
			}},
		}
		gotNamed := BuildDeterministicImageDigest(historyNamed, 0, cardImg)
		if !strings.Contains(gotNamed, "purple gradient") {
			t.Fatalf("expected named image observation to be retained, got:\n%s", gotNamed)
		}
		if strings.Contains(gotNamed, "internal scratchpad") {
			t.Fatalf("ReasoningBlock leaked into deterministic digest:\n%s", gotNamed)
		}
	})

	t.Run("user_attachment_keeps_immediate_visible_text_and_drops_reasoning", func(t *testing.T) {
		history := []provider.Message{
			{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Check this"}, cardImg}},
			{Role: provider.RoleAssistant, Content: []provider.Content{
				provider.ReasoningBlock{Summary: "private chain of thought about unrelated file"},
				provider.TextBlock{Text: "Visible error banner says HTTP 500 Internal Server Error."},
			}},
		}
		got := BuildDeterministicImageDigest(history, 0, cardImg)
		if !strings.Contains(got, "HTTP 500 Internal Server Error") {
			t.Fatalf("expected immediate assistant visible observation, got:\n%s", got)
		}
		if strings.Contains(got, "private chain of thought") {
			t.Fatalf("ReasoningBlock leaked into user-image deterministic digest:\n%s", got)
		}
	})
}

func TestDefaultWireImageHysteresis16To10(t *testing.T) {
	t.Parallel()
	if DefaultMaxWireImages != 16 || DefaultKeepWireImages != 10 || DefaultMaxWireImageBytes != 24<<20 {
		t.Fatalf("unexpected default wire image limits: max=%d keep=%d bytes=%d",
			DefaultMaxWireImages, DefaultKeepWireImages, DefaultMaxWireImageBytes)
	}

	client := &scriptedVisionClient{}
	ag := NewAgent(client, "claude-sonnet-4-6", "sys", NewRegistry())

	// Seed 16 images: all 16 stay live with ZERO evictions.
	var msgs []provider.Message
	for i := 1; i <= 16; i++ {
		img := provider.ImageBlock{
			MimeType:   "image/jpeg",
			Data:       []byte(fmt.Sprintf("default-window-%d", i)),
			SourcePath: fmt.Sprintf("frame-%d.png", i),
			Width:      1280,
			Height:     720,
		}
		msgs = append(msgs,
			provider.Message{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("frame %d", i)}, img}},
			provider.Message{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: fmt.Sprintf("noted %d", i)}}},
		)
	}
	ag.SetMessages(msgs)
	if err := ag.Prompt(context.Background(), "check 16 frames", nil, nil); err != nil {
		t.Fatalf("16-image prompt failed: %v", err)
	}
	client.mu.Lock()
	req16 := client.mainRequests[len(client.mainRequests)-1]
	client.mu.Unlock()
	if live, _ := countRequestLiveImages(req16.Messages); live != 16 {
		t.Fatalf("expected all 16 images to stay live under default cap, got %d", live)
	}

	// Add 17th image: triggers default 16 -> 10 hysteresis latch (evicts 7 oldest, keeps 10 newest).
	img17 := provider.ImageBlock{
		MimeType:   "image/jpeg",
		Data:       []byte("default-window-17"),
		SourcePath: "frame-17.png",
		Width:      1280,
		Height:     720,
	}
	if err := ag.Prompt(context.Background(), "check 17th frame", []provider.ImageBlock{img17}, nil); err != nil {
		t.Fatalf("17-image prompt failed: %v", err)
	}
	client.mu.Lock()
	req17 := client.mainRequests[len(client.mainRequests)-1]
	visionCount := len(client.visionCalls)
	client.mu.Unlock()
	if live, livePaths := countRequestLiveImages(req17.Messages); live != 10 {
		t.Fatalf("expected 17th image to latch down to 10 live wire images, got %d (%v)", live, livePaths)
	}
	if visionCount != 7 {
		t.Fatalf("expected 7 oldest images transcribed on 17 -> 10 latch, got %d", visionCount)
	}
}

func TestVisionDigestPreservesUpToMaxImageDigestCharsAndTruncatesCleanly(t *testing.T) {
	t.Parallel()
	if MaxImageDigestChars != 2400 {
		t.Fatalf("MaxImageDigestChars = %d, want 2400", MaxImageDigestChars)
	}

	runDigestTurn := func(t *testing.T, imgName string, llmDigest string) string {
		t.Helper()
		client := &scriptedVisionClient{
			onVisionStream: func(_ context.Context, _ string) (string, error) {
				return llmDigest, nil
			},
		}
		ag := NewAgent(client, "deepseek-flash", "sys", NewRegistry(fakeImageReadTool{}))
		ag.MaxWireImages = 1
		ag.KeepWireImages = 0

		img1 := provider.ImageBlock{
			MimeType:   "image/png",
			Data:       []byte("bytes-" + imgName),
			SourcePath: imgName,
			Width:      1440,
			Height:     900,
		}
		img2 := provider.ImageBlock{
			MimeType:   "image/png",
			Data:       []byte("bytes-trigger-" + imgName),
			SourcePath: "trigger-" + imgName,
			Width:      1440,
			Height:     900,
		}
		ag.SetMessages([]provider.Message{
			{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "inspect 1"}, img1}},
			{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok 1"}}},
			{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "inspect 2"}, img2}},
			{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "ok 2"}}},
		})
		if err := ag.Prompt(context.Background(), "continue", nil, nil); err != nil {
			t.Fatalf("Prompt(%s) failed: %v", imgName, err)
		}
		st := ag.CompactionChain()
		if st == nil {
			t.Fatalf("expected CompactionState for %s", imgName)
		}
		got := st.ImageDigests[provider.ImageKey(img1)]
		if got == "" {
			t.Fatalf("missing cached visual digest for %s", imgName)
		}
		return got
	}

	t.Run("preserves_clean_end_turn_digests_between_1201_and_2400_runes", func(t *testing.T) {
		// Regression for Run 2 bug: transcribeImageViaLLM hardcoded 1200 instead of
		// MaxImageDigestChars (2400), clipping healthy 1,220-1,500+ char digests.
		digest1450 := "- Header: Analytics Dashboard\n" + strings.Repeat("- KPI metric row: revenue $12,345 (+4.5%) verified cleanly.\n", 23) + "- Footer: All widgets aligned (bar-chart)."
		if n := utf8.RuneCountInString(digest1450); n <= 1200 || n > MaxImageDigestChars {
			t.Fatalf("test fixture digest1450 runes = %d, want (1200, %d]", n, MaxImageDigestChars)
		}
		got1450 := runDigestTurn(t, "run2-1450.png", digest1450)
		if got1450 != digest1450 {
			t.Fatalf("1450-rune clean digest was truncated or altered:\ngot len=%d (runes=%d)\nwant len=%d (runes=%d)\ngot tail=%q",
				len(got1450), utf8.RuneCountInString(got1450), len(digest1450), utf8.RuneCountInString(digest1450), got1450[max(0, len(got1450)-40):])
		}

		// Upper boundary: digest right up to MaxImageDigestChars (2400) is preserved intact.
		body2360 := "- Summary: " + strings.Repeat("token ", 392) + "END_MARKER"
		if n := utf8.RuneCountInString(body2360); n < 2350 || n > MaxImageDigestChars {
			t.Fatalf("test fixture body2360 runes = %d, want [2350, %d]", n, MaxImageDigestChars)
		}
		got2360 := runDigestTurn(t, "run2-2360.png", body2360)
		if got2360 != body2360 {
			t.Fatalf("2360-rune clean digest was truncated: got len=%d, want len=%d", len(got2360), len(body2360))
		}
	})

	t.Run("truncates_over_max_prose_on_clean_word_boundary_not_mid_word", func(t *testing.T) {
		// Place "(bar-chart)" directly across the 2400-byte cut so raw slicing would yield "(bar-cha".
		lead := "- Panel breakdown: " + strings.Repeat("metric_ok ", 237) + "viz " // 19 + 2370 + 4 = 2393 bytes
		raw := lead + "(bar-chart) and extra trailing text that exceeds the cap cleanly."
		if len(lead) != 2393 || utf8.RuneCountInString(raw) <= MaxImageDigestChars {
			t.Fatalf("unexpected fixture lengths: lead=%d raw=%d", len(lead), len(raw))
		}

		got := runDigestTurn(t, "over-max-prose.png", raw)
		if !utf8.ValidString(got) {
			t.Fatalf("truncated digest is not valid UTF-8")
		}
		if len(got) > MaxImageDigestChars || utf8.RuneCountInString(got) > MaxImageDigestChars {
			t.Fatalf("truncated digest exceeded MaxImageDigestChars=%d: len=%d runes=%d",
				MaxImageDigestChars, len(got), utf8.RuneCountInString(got))
		}
		if !strings.HasPrefix(raw, got) {
			t.Fatalf("truncated digest is not a prefix of raw output")
		}
		if strings.Contains(got, "(bar-cha") {
			t.Fatalf("digest clipped word mid-token: tail=%q", got[max(0, len(got)-30):])
		}
		nextR, _ := utf8.DecodeRuneInString(raw[len(got):])
		if !unicode.IsSpace(nextR) {
			t.Fatalf("expected clean boundary followed by whitespace in raw text, got next rune %q at tail %q",
				nextR, got[max(0, len(got)-30):])
		}
	})

	t.Run("truncates_over_max_multiline_bullets_on_clean_line_boundary", func(t *testing.T) {
		var sb strings.Builder
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&sb, "- Row %02d: status=OK latency=42ms chart=(bar-chart) total=$1,234.56\n", i)
		}
		raw := strings.TrimSpace(sb.String())
		if utf8.RuneCountInString(raw) <= MaxImageDigestChars {
			t.Fatalf("expected multiline fixture > %d runes, got %d", MaxImageDigestChars, utf8.RuneCountInString(raw))
		}

		got := runDigestTurn(t, "over-max-bullets.png", raw)
		if !utf8.ValidString(got) || len(got) > MaxImageDigestChars || utf8.RuneCountInString(got) > MaxImageDigestChars {
			t.Fatalf("invalid truncated multiline digest: valid=%v len=%d runes=%d",
				utf8.ValidString(got), len(got), utf8.RuneCountInString(got))
		}
		if !strings.HasPrefix(raw, got) {
			t.Fatalf("truncated multiline digest is not a prefix of raw output")
		}
		if !strings.HasSuffix(got, "total=$1,234.56") {
			t.Fatalf("expected complete Markdown bullet line at truncation boundary, got tail=%q", got[max(0, len(got)-50):])
		}
		if raw[len(got)] != '\n' {
			t.Fatalf("expected newline right after truncated multiline digest, got %q", raw[len(got)])
		}
	})
}
