package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/image/bmp"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func TestDebugPayloadHookScrubsLargeBase64WhileWireStaysIntact(t *testing.T) {
	t.Parallel()
	largeRaw := bytes.Repeat([]byte("A1B2C3D4"), 1024) // 8192 raw bytes -> 10924 base64 chars (> 4096 threshold)
	expectedB64 := base64.StdEncoding.EncodeToString(largeRaw)

	var wireMu sync.Mutex
	var wireBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		wireMu.Lock()
		wireBody = b
		wireMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	var emittedMu sync.Mutex
	var emittedEvents []any
	sid := "sess_debug_scrub_test"
	clearSessionDebugPayloads(sid)
	defer clearSessionDebugPayloads(sid)

	tb := &turnBridge{
		env: workerEnv{
			actorID: sid,
			emit: func(ev any) {
				emittedMu.Lock()
				emittedEvents = append(emittedEvents, ev)
				emittedMu.Unlock()
			},
		},
		snap: workerSnapshot{turnIndex: 1},
		cfg:  DaemonConfig{HostID: "h1"},
	}

	client := tb.wrapClient(provider.NewGatewayAnthropic("test-key", srv.URL, provider.Model{ID: "claude-sonnet-4-6"}))
	stream, err := client.Stream(context.Background(), provider.Request{
		Model:     "claude-sonnet-4-6",
		MaxTokens: 128,
		Messages: []provider.Message{
			{
				Role: provider.RoleUser,
				Content: []provider.Content{
					provider.TextBlock{Text: "check screenshot"},
					provider.ImageBlock{MimeType: "image/jpeg", Data: largeRaw, SourcePath: "shot.jpg"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	for range stream {
	}

	// 1. Real wire request body MUST still contain the exact full base64 payload untouched!
	wireMu.Lock()
	gotWire := string(wireBody)
	wireMu.Unlock()
	if !strings.Contains(gotWire, expectedB64) {
		t.Fatalf("expected wire HTTP body to preserve full %d-char base64 untouched", len(expectedB64))
	}

	// 2. Stored sessionDebugRecords MUST scrub inline base64 in both RawPayload and Messages!
	sessionDebugMu.RLock()
	recs := append([]SessionDebugPayload(nil), sessionDebugRecords[sid]...)
	sessionDebugMu.RUnlock()
	if len(recs) != 1 {
		t.Fatalf("expected 1 recorded debug payload, got %d", len(recs))
	}
	wantPlaceholder := "[base64 omitted: "
	rawDebugStr := string(recs[0].RawPayload)
	if strings.Contains(rawDebugStr, expectedB64) || !strings.Contains(rawDebugStr, wantPlaceholder) {
		t.Fatalf("expected RawPayload to omit base64 with placeholder, got: %s", rawDebugStr)
	}
	msgJSON, _ := json.Marshal(recs[0].Messages)
	if strings.Contains(string(msgJSON), expectedB64) {
		t.Fatalf("expected debug Messages ImageBlock.Data to be scrubbed")
	}

	// 3. Emitted WS debug_llm_request event MUST also carry scrubbed payload.
	emittedMu.Lock()
	evs := append([]any(nil), emittedEvents...)
	emittedMu.Unlock()
	if len(evs) == 0 {
		t.Fatalf("expected emitted debug_llm_request event")
	}
	evBytes, _ := json.Marshal(evs[0])
	if strings.Contains(string(evBytes), expectedB64) || !strings.Contains(string(evBytes), wantPlaceholder) {
		t.Fatalf("expected WS debug_llm_request event to scrub base64, got: %s", string(evBytes))
	}
}

func clearSessionDebugPayloads(sid string) {
	sessionDebugMu.Lock()
	delete(sessionDebugRecords, sid)
	sessionDebugMu.Unlock()
}

func TestBuildTurnPromptNormalizes4KPNGAndBMPAttachmentsKeepingDiskFilesIntact(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create 4K opaque PNG attachment on disk.
	img4K := image.NewRGBA(image.Rect(0, 0, 3840, 2160))
	for y := 0; y < 2160; y++ {
		for x := 0; x < 3840; x++ {
			img4K.SetRGBA(x, y, color.RGBA{
				R: uint8((x*7 + y*13) & 0xff),
				G: uint8((x*19 + y*5) & 0xff),
				B: uint8((x ^ y) & 0xff),
				A: 255,
			})
		}
	}
	var pngBuf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&pngBuf, img4K); err != nil {
		t.Fatalf("encode 4k png: %v", err)
	}
	pngPath := filepath.Join(dir, "att-4k.png")
	origPNGBytes := pngBuf.Bytes()
	if err := os.WriteFile(pngPath, origPNGBytes, 0o600); err != nil {
		t.Fatalf("write png attachment: %v", err)
	}

	// Create BMP attachment on disk.
	bmpImg := image.NewRGBA(image.Rect(0, 0, 200, 120))
	var bmpBuf bytes.Buffer
	if err := bmp.Encode(&bmpBuf, bmpImg); err != nil {
		t.Fatalf("encode bmp: %v", err)
	}
	bmpPath := filepath.Join(dir, "att-shot.bmp")
	origBMPBytes := bmpBuf.Bytes()
	if err := os.WriteFile(bmpPath, origBMPBytes, 0o600); err != nil {
		t.Fatalf("write bmp attachment: %v", err)
	}

	refs := []AttachmentRef{
		{ID: "a1", Name: "paste-4k.png", Mime: "image/png", Size: int64(len(origPNGBytes)), Path: pngPath},
		{ID: "a2", Name: "capture.bmp", Mime: "image/bmp", Size: int64(len(origBMPBytes)), Path: bmpPath},
	}

	fullText, images := buildTurnPrompt(refs, "Analyze both", []string{"a1", "a2"}, "build")
	if len(images) != 2 {
		t.Fatalf("expected 2 normalized ImageBlocks, got %d", len(images))
	}
	if images[0].MimeType != "image/jpeg" || images[0].Width != 1568 || images[0].Height != 882 || images[0].OrigWidth != 3840 || len(images[0].SHA256) != 64 {
		t.Fatalf("unexpected normalized 4K attachment ImageBlock: mime=%s %dx%d orig=%dx%d sha=%s", images[0].MimeType, images[0].Width, images[0].Height, images[0].OrigWidth, images[0].OrigHeight, images[0].SHA256)
	}
	if images[1].MimeType != "image/jpeg" && images[1].MimeType != "image/png" {
		t.Fatalf("expected BMP attachment converted to jpeg/png, got %s", images[1].MimeType)
	}
	if !strings.Contains(fullText, "displayed at 1568x882") {
		t.Fatalf("expected coordinate scale hint in attachment prompt text, got:\n%s", fullText)
	}

	// Disk attachment files MUST remain untouched for UI display!
	diskPNG, err := os.ReadFile(pngPath)
	if err != nil || !bytes.Equal(diskPNG, origPNGBytes) {
		t.Fatalf("expected disk PNG attachment to remain byte-for-byte untouched")
	}
}

func TestCompactionVisionStatePersistsAcrossDiskStoreWALAndSilentHysteresis(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := newDiskStore(dir)

	capVal := 2
	origComp := &core.CompactionState{
		ImageDigests: map[string]string{
			strings.Repeat("b", 64): "- OCR: `FATAL: database \"prod\" does not exist`",
		},
		EvictedImages: map[string]bool{
			"0:1:" + strings.Repeat("b", 64): true,
			"4:1:" + strings.Repeat("c", 64): true,
		},
		LearnedMaxImages: &capVal,
	}

	rec := &SessionRecord{
		ID:         "sess_vision_persist",
		CWD:        dir,
		Title:      "Vision Persistence",
		Model:      "claude-sonnet-4-6",
		Status:     "idle",
		Options:    SessionOptions{Mode: "agentic", Access: "full"},
		TurnSeq:    2,
		Compaction: origComp.Clone(),
		Messages: []provider.Message{
			{ID: "m0", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "turn 1"}}},
			{ID: "m1", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "ok 1"}}},
			{ID: "m2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "turn 2"}}},
			{ID: "m3", Role: provider.RoleAssistant, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "ok 2"}}},
		},
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatalf("saveSessionSync: %v", err)
	}

	loaded, err := store.loadSession(rec.ID)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	if loaded.Compaction == nil || loaded.Compaction.LearnedMaxImages == nil || *loaded.Compaction.LearnedMaxImages != 2 {
		t.Fatalf("expected LearnedMaxImages=2 after reload, got %+v", loaded.Compaction)
	}
	if loaded.Compaction.ImageDigests[strings.Repeat("b", 64)] == "" || !loaded.Compaction.EvictedImages["0:1:"+strings.Repeat("b", 64)] {
		t.Fatalf("expected ImageDigests and EvictedImages preserved after reload, got %+v", loaded.Compaction)
	}

	// Truncating at message index 2 must prune EvictedImages at msgIdx=4 while keeping msgIdx=0, ImageDigests, and LearnedMaxImages!
	truncated := truncateSessionCompaction(loaded.Compaction, 2)
	if truncated == nil {
		t.Fatalf("expected non-nil CompactionState preserving vision state across tail cut")
	}
	if !truncated.EvictedImages["0:1:"+strings.Repeat("b", 64)] || truncated.EvictedImages["4:1:"+strings.Repeat("c", 64)] {
		t.Fatalf("expected EvictedImages pruned above cut=2 only, got %+v", truncated.EvictedImages)
	}
	if truncated.LearnedMaxImages == nil || *truncated.LearnedMaxImages != 2 {
		t.Fatalf("expected LearnedMaxImages preserved across cut, got %+v", truncated.LearnedMaxImages)
	}

	// Verify turnBridge.onCompactionState journals vision-only hysteresis updates to WAL without emitting spurious "session_compacted" toast!
	inbox := make(chan Envelope, 8)
	var emittedTypes []string
	tb := &turnBridge{
		env: workerEnv{
			actorID: rec.ID,
			inbox:   inbox,
			done:    make(chan struct{}),
		},
		snap:        workerSnapshot{gen: 1, turnIndex: 3},
		cfg:         DaemonConfig{HostID: "h1"},
		agent:       core.NewAgent(nil, "m", "sys", core.NewRegistry()),
		lastFoldSig: foldSigOf(nil),
	}
	tb.onCompactionState(truncated)

	// Drain inbox: expect walAppendMsg(walTypeCompaction) and ZERO workerEmitMsg("session_compacted").
	close(inbox)
	walCompCount := 0
	for env := range inbox {
		switch p := env.Payload.(type) {
		case walAppendMsg:
			if p.ev.Type == walTypeCompaction && p.ev.Compaction != nil {
				walCompCount++
			}
		case workerEmitMsg:
			if m, ok := p.event.(map[string]any); ok {
				if tp, _ := m["type"].(string); tp != "" {
					emittedTypes = append(emittedTypes, tp)
				}
			}
		}
	}
	if walCompCount != 1 {
		t.Fatalf("expected 1 walTypeCompaction write, got %d", walCompCount)
	}
	if len(emittedTypes) != 0 {
		t.Fatalf("expected silent vision hysteresis update (no session_compacted toast), got emitted events: %v", emittedTypes)
	}
}

func TestSessionPayloadProjectsLightweightVisionCountsAndStripsFrontendImageBytesAndPreviewURL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := newDiskStore(dir)

	capVal := 2
	hugeDigest := strings.Repeat("OCR_LINE_DATA ", 500)
	previewURL := "data:image/jpeg;base64,/9j/4AAQSkZJRgABAQEASABIAAD/"
	rawImgBytes := []byte("fake-jpeg-binary-payload-bytes")

	rec := &SessionRecord{
		ID:      "sess_wire_projection",
		CWD:     dir,
		Title:   "Wire Projection",
		Model:   "claude-sonnet-4-6",
		Status:  "idle",
		Options: SessionOptions{Mode: "agentic", Access: "full"},
		TurnSeq: 1,
		Compaction: &core.CompactionState{
			PreviousSummary: "## Goal\nCheck screenshot.",
			Count:           1,
			KeepFrom:        2,
			ImageDigests: map[string]string{
				strings.Repeat("1", 64): hugeDigest,
				strings.Repeat("2", 64): "second digest",
			},
			EvictedImages: map[string]bool{
				"1:0:" + strings.Repeat("1", 64): true,
			},
			LearnedMaxImages: &capVal,
		},
		Messages: []provider.Message{
			{
				ID:        "m0",
				Role:      provider.RoleUser,
				TurnIndex: 1,
				Content:   []provider.Content{provider.TextBlock{Text: "read hero.png"}},
			},
			{
				ID:        "m1",
				Role:      provider.RoleAssistant,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "call_img_1", Name: "read", Arguments: json.RawMessage(`{"path":"hero.png"}`)},
				},
			},
			{
				ID:        "m2",
				Role:      provider.RoleTool,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolResultBlock{
						CallID: "call_img_1",
						Content: []provider.Content{
							provider.TextBlock{Text: `<tool_result type="ok" media="image/jpeg" orig_media="image/png" width="1568" height="998" orig_width="2200" orig_height="1400" bytes="84000" orig_bytes="920000">Read image file [image/jpeg]</tool_result>`},
							provider.ImageBlock{MimeType: "image/jpeg", Data: rawImgBytes, Width: 1568, Height: 998},
						},
						Details: map[string]any{
							"path":             "hero.png",
							"media":            "image/jpeg",
							"orig_media":       "image/png",
							"width":            1568,
							"height":           998,
							"preview_data_url": previewURL,
						},
					},
				},
			},
		},
	}

	// 1. Verify frontend WS sessionPayload omits raw ImageDigests text, ImageBlock binary bytes, and preview_data_url.
	wsPayload := sessionPayload(rec)
	wsJSONBytes, err := json.Marshal(wsPayload)
	if err != nil {
		t.Fatalf("marshal sessionPayload: %v", err)
	}
	wsJSON := string(wsJSONBytes)
	if strings.Contains(wsJSON, "OCR_LINE_DATA") {
		t.Fatalf("expected sessionPayload to omit raw ImageDigests text over WS")
	}
	if strings.Contains(wsJSON, base64.StdEncoding.EncodeToString(rawImgBytes)) {
		t.Fatalf("expected sessionPayload to omit ToolResultBlock ImageBlock binary data over WS")
	}
	if strings.Contains(wsJSON, "preview_data_url") {
		t.Fatalf("expected sessionPayload to omit transient preview_data_url over WS")
	}
	if !strings.Contains(wsJSON, `"imageDigestCount":2`) || !strings.Contains(wsJSON, `"evictedImageCount":1`) || !strings.Contains(wsJSON, `"learnedMaxImages":2`) {
		t.Fatalf("expected compact vision counts on WS compaction payload, got: %s", wsJSON)
	}

	// 2. Verify disk/WAL persistence strips preview_data_url while preserving ImageBlock for LLM context!
	walEvJSON, _ := json.Marshal(walMsgEvent(rec.Messages[2]))
	if bytes.Contains(walEvJSON, []byte("preview_data_url")) {
		t.Fatalf("expected walMsgEvent to strip preview_data_url")
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatalf("saveSessionSync: %v", err)
	}
	walBytes, err := os.ReadFile(filepath.Join(dir, "sessions", rec.ID+".jsonl"))
	if err != nil {
		t.Fatalf("read session jsonl: %v", err)
	}
	if bytes.Contains(walBytes, []byte("preview_data_url")) {
		t.Fatalf("expected session WAL on disk to strip preview_data_url")
	}
	loaded, err := store.loadSession(rec.ID)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	tr, ok := loaded.Messages[2].Content[0].(provider.ToolResultBlock)
	if !ok || len(tr.Content) != 2 {
		t.Fatalf("expected ToolResultBlock with TextBlock + ImageBlock preserved on disk reload, got %#v", loaded.Messages[2].Content)
	}
	if img, ok := tr.Content[1].(provider.ImageBlock); !ok || !bytes.Equal(img.Data, rawImgBytes) {
		t.Fatalf("expected ImageBlock bytes preserved on disk reload, got %#v", tr.Content[1])
	}
}

func TestDebugLLMRequestWSBroadcastScrubsAndCapsLargeMessagesAndRawPayload(t *testing.T) {
	t.Parallel()
	newSSEStub := func(wireOut *[]byte, mu *sync.Mutex) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			*wireOut = b
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
	}

	t.Run("single_500KB_message_and_raw_payload", func(t *testing.T) {
		var wireMu sync.Mutex
		var wireBody []byte
		srv := newSSEStub(&wireBody, &wireMu)
		defer srv.Close()

		sid := "sess_debug_ws_500kb"
		clearSessionDebugPayloads(sid)
		defer clearSessionDebugPayloads(sid)

		var emittedMu sync.Mutex
		var emittedEvents []any
		tb := &turnBridge{
			env: workerEnv{
				actorID: sid,
				emit: func(ev any) {
					emittedMu.Lock()
					emittedEvents = append(emittedEvents, ev)
					emittedMu.Unlock()
				},
			},
			snap: workerSnapshot{turnIndex: 1},
			cfg:  DaemonConfig{HostID: "h1"},
		}

		big500KB := strings.Repeat("LARGE_PAYLOAD_CHUNK_", 25600) // ~512 KB
		client := tb.wrapClient(provider.NewGatewayAnthropic("test-key", srv.URL, provider.Model{ID: "claude-sonnet-4-6"}))
		stream, err := client.Stream(context.Background(), provider.Request{
			Model:     "claude-sonnet-4-6",
			System:    strings.Repeat("SYS_PROMPT_LINE_", 4000), // ~64 KB
			MaxTokens: 128,
			Messages: []provider.Message{
				{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: big500KB}}},
			},
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		for range stream {
		}

		// Real HTTP wire body MUST carry the untouched 500 KB message.
		wireMu.Lock()
		gotWireLen := len(wireBody)
		wireMu.Unlock()
		if gotWireLen < 500*1024 {
			t.Fatalf("expected untouched wire body >= 500 KB, got %d bytes", gotWireLen)
		}

		emittedMu.Lock()
		evs := append([]any(nil), emittedEvents...)
		emittedMu.Unlock()
		if len(evs) != 1 {
			t.Fatalf("expected 1 emitted debug_llm_request event, got %d", len(evs))
		}
		evBytes, err := json.Marshal(evs[0])
		if err != nil {
			t.Fatalf("marshal WS debug_llm_request event: %v", err)
		}
		if len(evBytes) >= 128*1024 {
			t.Fatalf("WS debug_llm_request event too large: %d bytes (must be well below 128 KB)", len(evBytes))
		}
		if !strings.Contains(string(evBytes), "...[truncated ") {
			t.Fatalf("expected WS debug_llm_request event to carry truncation marker")
		}

		recs := getSessionDebugPayloads(sid)
		if len(recs) != 1 || !json.Valid(recs[0].RawPayload) {
			t.Fatalf("expected 1 stored debug record with valid JSON RawPayload, got %d", len(recs))
		}
	})

	t.Run("multi_message_800KB_flood_below_per_string_threshold", func(t *testing.T) {
		var wireMu sync.Mutex
		var wireBody []byte
		srv := newSSEStub(&wireBody, &wireMu)
		defer srv.Close()

		sid := "sess_debug_ws_multi_msg_flood"
		clearSessionDebugPayloads(sid)
		defer clearSessionDebugPayloads(sid)

		var emittedMu sync.Mutex
		var emittedEvents []any
		tb := &turnBridge{
			env: workerEnv{
				actorID: sid,
				emit: func(ev any) {
					emittedMu.Lock()
					emittedEvents = append(emittedEvents, ev)
					emittedMu.Unlock()
				},
			},
			snap: workerSnapshot{turnIndex: 2},
			cfg:  DaemonConfig{HostID: "h1"},
		}

		// 80 messages x 10 KB each (~800 KB total) — every individual string is < 16 KiB!
		chunk10KB := strings.Repeat("0123456789", 1024)
		msgs := make([]provider.Message, 0, 80)
		for i := 0; i < 80; i++ {
			role := provider.RoleUser
			if i%2 == 1 {
				role = provider.RoleAssistant
			}
			msgs = append(msgs, provider.Message{
				Role:    role,
				Content: []provider.Content{provider.TextBlock{Text: chunk10KB}},
			})
		}
		msgs[len(msgs)-1].Content = []provider.Content{provider.TextBlock{Text: "LATEST_MESSAGE_MARKER"}}

		client := tb.wrapClient(provider.NewGatewayAnthropic("test-key", srv.URL, provider.Model{ID: "claude-sonnet-4-6"}))
		stream, err := client.Stream(context.Background(), provider.Request{
			Model:     "claude-sonnet-4-6",
			MaxTokens: 128,
			Messages:  msgs,
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		for range stream {
		}

		wireMu.Lock()
		gotWireLen := len(wireBody)
		wireMu.Unlock()
		if gotWireLen < 750*1024 {
			t.Fatalf("expected untouched wire body >= 750 KB, got %d bytes", gotWireLen)
		}

		emittedMu.Lock()
		evs := append([]any(nil), emittedEvents...)
		emittedMu.Unlock()
		if len(evs) != 1 {
			t.Fatalf("expected 1 emitted debug_llm_request event, got %d", len(evs))
		}
		evBytes, err := json.Marshal(evs[0])
		if err != nil {
			t.Fatalf("marshal WS debug_llm_request event: %v", err)
		}
		if len(evBytes) >= 128*1024 {
			t.Fatalf("multi-message WS debug_llm_request event too large: %d bytes (must be < 128 KB)", len(evBytes))
		}
		evStr := string(evBytes)
		if !strings.Contains(evStr, `"_truncated":true`) {
			t.Fatalf("expected capped RawPayload preview envelope with _truncated:true")
		}
		if !strings.Contains(evStr, "[debug truncated: omitted ") || !strings.Contains(evStr, "LATEST_MESSAGE_MARKER") {
			t.Fatalf("expected capped Messages omission notice + latest message preserved")
		}

		recs := getSessionDebugPayloads(sid)
		if len(recs) != 1 || !json.Valid(recs[0].RawPayload) || len(recs[0].RawPayload) > maxSessionDebugRawPayloadBytes {
			t.Fatalf("stored RawPayload must be valid JSON <= %d bytes, got %d (valid=%v)",
				maxSessionDebugRawPayloadBytes, len(recs[0].RawPayload), json.Valid(recs[0].RawPayload))
		}
	})
}
