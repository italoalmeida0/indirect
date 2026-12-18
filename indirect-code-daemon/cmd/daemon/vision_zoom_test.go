package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/image/bmp"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/sessionstore"
	"indirect/indirect-code-daemon/packages/skills"
)

func buildMinimalVectorQuadrantPDF() []byte {
	var objs []string
	addObj := func(body string) int {
		objs = append(objs, body)
		return len(objs)
	}
	rootObj := addObj("<< /Type /Catalog /Pages 2 0 R >>")
	_ = addObj("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	_ = addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Contents 4 0 R >>")
	stream := "1 0 0 rg 20 420 260 360 re f\n0 0 1 rg 320 20 260 360 re f\n"
	_ = addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, rootObj, xrefPos)
	return out.Bytes()
}

func makeSolidTestPNG(t testing.TB, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func f64p(v float64) *float64 { return &v }

func TestPDFIngestServiceRenderPageHighDPIAndIndexGuidance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), ".indirect-code")
	ws := t.TempDir()
	pdfPath := filepath.Join(ws, "quadrants.pdf")
	if err := os.WriteFile(pdfPath, buildMinimalVectorQuadrantPDF(), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := newWazeroPDFBackend(filepath.Join(rootDir, "cache", "wazero-pdf"))
	svc := newPDFIngestService(rootDir, backend)
	defer svc.Close(ctx)

	// 1. Full page render.
	full, err := svc.RenderPage(ctx, pdfPath, 1, nil)
	if err != nil {
		t.Fatalf("RenderPage full: %v", err)
	}
	if full.PageNumber != 1 || full.PageCount != 1 || len(full.PNG) == 0 {
		t.Fatalf("unexpected full page result: %+v", full)
	}

	// 2. High-DPI cropped top-left quadrant render.
	crop, err := svc.RenderPage(ctx, pdfPath, 1, &tools.ImageRegion{
		X1: f64p(0.1), Y1: f64p(0.1), X2: f64p(0.45), Y2: f64p(0.45),
	})
	if err != nil {
		t.Fatalf("RenderPage crop: %v", err)
	}
	if crop.DPI <= full.DPI {
		t.Fatalf("expected crop DPI (%v) > full DPI (%v)", crop.DPI, full.DPI)
	}
	decoded, err := png.Decode(bytes.NewReader(crop.PNG))
	if err != nil {
		t.Fatalf("decode crop png: %v", err)
	}
	r, g, b, _ := decoded.At(decoded.Bounds().Dx()/2, decoded.Bounds().Dy()/2).RGBA()
	if !(r>>8 > 220 && g>>8 < 30 && b>>8 < 30) {
		t.Fatalf("expected red top-left quadrant, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// 3. Reject out-of-range page and units: "px".
	if _, err := svc.RenderPage(ctx, pdfPath, 2, nil); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("expected out of range error, got %v", err)
	}
	if _, err := svc.RenderPage(ctx, pdfPath, 1, &tools.ImageRegion{
		X1: f64p(0), Y1: f64p(0), X2: f64p(100), Y2: f64p(100), Units: "px",
	}); err == nil || !strings.Contains(err.Error(), "norm") {
		t.Fatalf("expected norm-only error, got %v", err)
	}

	// 4. Ingest produces index.md with high-DPI vector zoom guidance.
	ing, err := svc.Ingest(ctx, pdfPath, PDFIngestCallOpts{})
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	idxBytes, err := os.ReadFile(filepath.Join(ing.CacheDir, "index.md"))
	if err != nil {
		t.Fatalf("read index.md: %v", err)
	}
	if !strings.Contains(string(idxBytes), "page: N, region: { x1, y1, x2, y2 }") {
		t.Fatalf("index.md missing vector zoom guidance:\n%s", string(idxBytes))
	}
}

func TestEagerLiveCASPutOnToolResultAndDetailScrubbingPreservesZoomMetadata(t *testing.T) {
	t.Parallel()
	rootDir := filepath.Join(t.TempDir(), ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := newDiskStore(slotDir)

	pngBytes := makeSolidTestPNG(t, 64, 48, color.RGBA{R: 40, G: 150, B: 230, A: 255})
	sum := sha256.Sum256(pngBytes)
	wantSHA := hex.EncodeToString(sum[:])

	var emitted []any
	var mu sync.Mutex
	w := &turnBridge{
		cfg: DaemonConfig{HostID: "h1"},
		env: workerEnv{
			store:   store,
			actorID: "sess-live-cas",
			emit: func(ev any) {
				mu.Lock()
				emitted = append(emitted, ev)
				mu.Unlock()
			},
		},
		snap: workerSnapshot{gen: 1, epoch: 1},
		ctx:  context.Background(),
	}

	details := map[string]any{
		"media":            "image/png",
		"blob_sha256":      wantSHA,
		"preview_data_url": "data:image/png;base64,AAAA",
		"crop_region":      map[string]float64{"x1": 0.1, "y1": 0.2, "x2": 0.5, "y2": 0.6},
		"crop_rect":        map[string]int{"x1": 10, "y1": 20, "x2": 50, "y2": 60, "width": 40, "height": 40},
		"pdf_page":         3,
		"pdf_pages":        12,
		"pdf_dpi":          300,
	}

	w.handleEvent(core.EvToolResult{
		ID: "call-1",
		Result: core.ToolResult{
			Content: []provider.Content{
				provider.TextBlock{Text: "Read image file [image/png]"},
				provider.ImageBlock{
					MimeType: "image/png",
					Data:     pngBytes,
					SHA256:   wantSHA,
					Width:    64,
					Height:   48,
				},
			},
		},
		Details: details,
	})

	// 1. Eager CAS store MUST already contain the blob right after EvToolResult!
	if !store.cas.Has(wantSHA) {
		t.Fatalf("expected CAS to contain %s immediately after EvToolResult", wantSHA)
	}
	gotBytes, gotMime, err := store.cas.GetBlob(wantSHA)
	if err != nil || gotMime != "image/png" || !bytes.Equal(gotBytes, pngBytes) {
		t.Fatalf("CAS GetBlob mismatch: err=%v mime=%q len=%d want=%d", err, gotMime, len(gotBytes), len(pngBytes))
	}

	// 2. Both ScrubMessageDetails and stripTransientMessageDetails strip ONLY preview_data_url
	//    and keep blob_sha256, crop_region, crop_rect, pdf_page, pdf_pages, pdf_dpi intact.
	msg := provider.Message{
		Role: provider.RoleTool,
		Content: []provider.Content{
			provider.ToolResultBlock{
				CallID:  "call-1",
				Details: details,
			},
		},
	}
	assertPreserved := func(label string, m provider.Message) {
		t.Helper()
		tr := m.Content[0].(provider.ToolResultBlock)
		det := tr.Details.(map[string]any)
		if _, hasPrev := det["preview_data_url"]; hasPrev {
			t.Fatalf("%s must strip preview_data_url", label)
		}
		for _, keepKey := range []string{"blob_sha256", "crop_region", "crop_rect", "pdf_page", "pdf_pages", "pdf_dpi"} {
			if _, ok := det[keepKey]; !ok {
				t.Fatalf("%s dropped required metadata key %q: %+v", label, keepKey, det)
			}
		}
		if det["blob_sha256"] != wantSHA {
			t.Fatalf("%s blob_sha256 = %v, want %s", label, det["blob_sha256"], wantSHA)
		}
	}
	assertPreserved("ScrubMessageDetails", sessionstore.ScrubMessageDetails(msg))
	assertPreserved("stripTransientMessageDetails", stripTransientMessageDetails(msg))
}

func TestGetAttachmentRequestIDEchoAndGetSessionImageRelay(t *testing.T) {
	t.Parallel()
	baseTmp := t.TempDir()
	rootDir := filepath.Join(baseTmp, ".indirect-code")
	slotDir := filepath.Join(rootDir, "slots", "slot-a")
	ws := filepath.Join(baseTmp, "workspace")
	outsideDir := filepath.Join(baseTmp, "outside")
	for _, d := range []string{slotDir, ws, filepath.Join(ws, "sub"), filepath.Join(ws, ".git"), filepath.Join(ws, ".indirect-code", "slots", "slot-a"), outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	store := newDiskStore(slotDir)
	sessionID := "sess-img-relay"
	swarmID := "swarm-abc123"
	brainDir := store.ensureBrainDir(sessionID)
	scratchDir := ensureSwarmScratchDir(rootDir, swarmID)
	pdfCacheEntryDir := filepath.Join(rootDir, "pdf_cache", strings.Repeat("a", 64), "pages")
	if err := os.MkdirAll(pdfCacheEntryDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create valid attachment file & session record.
	attFile := filepath.Join(brainDir, "att-1.png")
	attPNG := makeSolidTestPNG(t, 32, 24, color.RGBA{R: 10, G: 200, B: 80, A: 255})
	if err := os.WriteFile(attFile, attPNG, 0o600); err != nil {
		t.Fatal(err)
	}

	rec := &SessionRecord{
		ID:          sessionID,
		CWD:         ws,
		Title:       "Image Relay Test",
		Model:       "test-model",
		Status:      "idle",
		SessionKind: SessionKindSwarmWorker,
		SwarmID:     swarmID,
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:      map[string]skills.SessionSkill{"swarm_worker": {Active: true}},
		Attachments: []AttachmentRef{
			{ID: "att-1", Name: "att-1.png", Mime: "image/png", Size: int64(len(attPNG)), Path: attFile},
		},
	}
	if err := store.saveSessionSync(rec); err != nil {
		t.Fatalf("saveSessionSync: %v", err)
	}

	// Write test assets across workspace, brain, swarm scratch, pdf_cache, and forbidden locations.
	wsPNG := makeSolidTestPNG(t, 80, 60, color.RGBA{R: 220, G: 40, B: 40, A: 255})
	wsImgPath := filepath.Join(ws, "sub", "my chart.png")
	if err := os.WriteFile(wsImgPath, wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}

	// BMP inside workspace (must convert via NormalizeImage).
	var bmpBuf bytes.Buffer
	bmpImg := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			bmpImg.SetRGBA(x, y, color.RGBA{R: 120, G: 90, B: 200, A: 255})
		}
	}
	if err := bmp.Encode(&bmpBuf, bmpImg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "diagram.bmp"), bmpBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	brainPNG := makeSolidTestPNG(t, 48, 36, color.RGBA{R: 20, G: 90, B: 220, A: 255})
	if err := os.WriteFile(filepath.Join(brainDir, "brain-shot.png"), brainPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	scratchPNG := makeSolidTestPNG(t, 50, 50, color.RGBA{R: 200, G: 180, B: 30, A: 255})
	if err := os.WriteFile(filepath.Join(scratchDir, "compare.png"), scratchPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	pdfPagePNG := makeSolidTestPNG(t, 70, 90, color.RGBA{R: 90, G: 210, B: 180, A: 255})
	pdfPagePath := filepath.Join(pdfCacheEntryDir, "page-001.png")
	if err := os.WriteFile(pdfPagePath, pdfPagePNG, 0o600); err != nil {
		t.Fatal(err)
	}

	// Forbidden files (even with PNG magic bytes where testing path-based security!).
	outsidePNG := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsidePNG, wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	slotCfgPath := filepath.Join(slotDir, "config.json")
	if err := os.WriteFile(slotCfgPath, wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	nestedDaemonCfg := filepath.Join(ws, ".indirect-code", "slots", "slot-a", "config.json")
	if err := os.WriteFile(nestedDaemonCfg, wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "vector.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "fake.png"), []byte("plain text not a png"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a minimal wsServer reading directly from wsActor.outbound.
	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	takeLastEvent := func() map[string]any {
		t.Helper()
		select {
		case rawEv := <-wsAct.outbound:
			ev, ok := rawEv.(map[string]any)
			if !ok {
				t.Fatalf("unexpected outbound event type %T", rawEv)
			}
			return ev
		default:
			t.Fatalf("expected an emitted event, got none")
			return nil
		}
	}
	callWS := func(req map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleRaw(raw)
		return takeLastEvent()
	}

	// --- Part A: get_attachment requestId echo (success & error) ---
	attOK := callWS(map[string]any{
		"type":         "get_attachment",
		"requestId":    "req-att-1",
		"sessionId":    sessionID,
		"attachmentId": "att-1",
	})
	if attOK["type"] != "attachment_data" || attOK["requestId"] != "req-att-1" || attOK["sessionId"] != sessionID {
		t.Fatalf("get_attachment success mismatch: %+v", attOK)
	}
	attObj, _ := attOK["attachment"].(map[string]any)
	if attObj == nil || attObj["id"] != "att-1" || attObj["data"] == "" {
		t.Fatalf("get_attachment missing payload: %+v", attOK)
	}

	attMissing := callWS(map[string]any{
		"type":         "get_attachment",
		"requestId":    "req-att-404",
		"sessionId":    sessionID,
		"attachmentId": "does-not-exist",
	})
	if attMissing["type"] != "attachment_data" || attMissing["requestId"] != "req-att-404" || attMissing["error"] == "" {
		t.Fatalf("get_attachment missing error must echo requestId: %+v", attMissing)
	}

	attNoSession := callWS(map[string]any{
		"type":         "get_attachment",
		"requestId":    "req-att-nosess",
		"sessionId":    "no-such-session",
		"attachmentId": "att-1",
	})
	if attNoSession["type"] != "attachment_data" || attNoSession["requestId"] != "req-att-nosess" || attNoSession["error"] == "" {
		t.Fatalf("get_attachment missing session must echo requestId: %+v", attNoSession)
	}

	// --- Part B: get_session_image positive cases ---
	// 1. Workspace relative path with space.
	evWS := callWS(map[string]any{
		"type":      "get_session_image",
		"requestId": "img-ws",
		"sessionId": sessionID,
		"path":      "sub/my chart.png",
	})
	if evWS["type"] != "session_image_data" || evWS["requestId"] != "img-ws" || evWS["error"] != nil {
		t.Fatalf("workspace image failed: %+v", evWS)
	}
	if evWS["mediaType"] != "image/png" || evWS["width"] != 80 || evWS["height"] != 60 || evWS["bytes"] != len(wsPNG) {
		t.Fatalf("unexpected workspace image metadata: %+v", evWS)
	}
	decWS, err := base64.StdEncoding.DecodeString(evWS["data"].(string))
	if err != nil || !bytes.Equal(decWS, wsPNG) {
		t.Fatalf("workspace image bytes mismatch (verbatim expected)")
	}

	// 2. file:/// URL with URL-encoded %20 space!
	slashWS := filepath.ToSlash(wsImgPath)
	var fileURL string
	if strings.HasPrefix(slashWS, "/") {
		fileURL = "file://" + strings.ReplaceAll(url.PathEscape(slashWS), "%2F", "/")
	} else {
		fileURL = "file:///" + strings.ReplaceAll(strings.ReplaceAll(url.PathEscape(slashWS), "%2F", "/"), "%3A", ":")
	}
	evURL := callWS(map[string]any{
		"type":      "get_session_image",
		"requestId": "img-url",
		"sessionId": sessionID,
		"path":      fileURL,
	})
	if evURL["error"] != nil || evURL["mediaType"] != "image/png" || evURL["width"] != 80 || evURL["requestId"] != "img-url" {
		t.Fatalf("file:/// URL image failed (%q): %+v", fileURL, evURL)
	}

	// 3. $BRAIN_DIR expansion AND relative fallback to brainDir.
	for _, p := range []string{"$BRAIN_DIR/brain-shot.png", "${BRAIN_DIR}/brain-shot.png", "brain-shot.png"} {
		evBrain := callWS(map[string]any{
			"type":      "get_session_image",
			"requestId": "img-brain-" + p,
			"sessionId": sessionID,
			"path":      p,
		})
		if evBrain["error"] != nil || evBrain["width"] != 48 || evBrain["height"] != 36 {
			t.Fatalf("brain image %q failed: %+v", p, evBrain)
		}
	}

	// 4. $SWARM_SCRATCH expansion.
	evScratch := callWS(map[string]any{
		"type":      "get_session_image",
		"requestId": "img-scratch",
		"sessionId": sessionID,
		"path":      "$SWARM_SCRATCH/compare.png",
	})
	if evScratch["error"] != nil || evScratch["width"] != 50 || evScratch["height"] != 50 {
		t.Fatalf("swarm scratch image failed: %+v", evScratch)
	}

	// 5. pdf_cache image.
	evPDFCache := callWS(map[string]any{
		"type":      "get_session_image",
		"requestId": "img-pdf-cache",
		"sessionId": sessionID,
		"path":      pdfPagePath,
	})
	if evPDFCache["error"] != nil || evPDFCache["width"] != 70 || evPDFCache["height"] != 90 {
		t.Fatalf("pdf_cache image failed: %+v", evPDFCache)
	}

	// 6. BMP converts cleanly via NormalizeImage.
	evBMP := callWS(map[string]any{
		"type":      "get_session_image",
		"requestId": "img-bmp",
		"sessionId": sessionID,
		"path":      "diagram.bmp",
	})
	if evBMP["error"] != nil || (evBMP["mediaType"] != "image/jpeg" && evBMP["mediaType"] != "image/png") || evBMP["width"] != 64 || evBMP["height"] != 48 {
		t.Fatalf("BMP image conversion failed: %+v", evBMP)
	}

	// 7. Windows MSYS path (/c/...) on Windows.
	if runtime.GOOS == "windows" && len(slashWS) >= 3 && slashWS[1] == ':' {
		msysPath := "/" + strings.ToLower(slashWS[:1]) + slashWS[2:]
		evMSYS := callWS(map[string]any{
			"type":      "get_session_image",
			"requestId": "img-msys",
			"sessionId": sessionID,
			"path":      msysPath,
		})
		if evMSYS["error"] != nil || evMSYS["width"] != 80 {
			t.Fatalf("MSYS path %q failed: %+v", msysPath, evMSYS)
		}
	}

	// --- Part C: Security negative tests (ALL MUST BE REJECTED!) ---
	negCases := []struct {
		name string
		path string
	}{
		{"outside_abs", outsidePNG},
		{"dotdot_escape", "../outside/secret.png"},
		{"daemon_slot_config", slotCfgPath},
		{"nested_indirect_code_config", ".indirect-code/slots/slot-a/config.json"},
		{"dot_env_even_with_png_magic", ".env"},
		{"git_config_even_with_png_magic", ".git/config"},
		{"svg_rejected", "vector.svg"},
		{"non_image_text_rejected", "fake.png"},
		{"remote_file_url", "file://evil.example/share/a.png"},
		{"unc_path", `\\server\share\a.png`},
	}
	for _, tc := range negCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			ev := callWS(map[string]any{
				"type":      "get_session_image",
				"requestId": "neg-" + tc.name,
				"sessionId": sessionID,
				"path":      tc.path,
			})
			if ev["type"] != "session_image_data" {
				t.Fatalf("unexpected type: %+v", ev)
			}
			if ev["requestId"] != "neg-"+tc.name || ev["sessionId"] != sessionID || ev["path"] != tc.path {
				t.Fatalf("error response must echo requestId/sessionId/path: %+v", ev)
			}
			if errMsg, _ := ev["error"].(string); errMsg == "" {
				t.Fatalf("expected error for %s (%q), but got success: %+v", tc.name, tc.path, ev)
			}
			if _, hasData := ev["data"]; hasData {
				t.Fatalf("rejected response must not leak data: %+v", ev)
			}
		})
	}

	// Verify agentic system prompt includes concise Markdown image hint and talk omits it.
	agenticPrompt := sessionSystemPrompt(DaemonConfig{}, ws, SessionOptions{Mode: "agentic", Access: "auto"})
	if !strings.Contains(agenticPrompt, "![short caption](path/to/image.png)") {
		t.Fatalf("agentic system prompt missing inline Markdown image hint:\n%s", agenticPrompt)
	}
	talkPrompt := sessionSystemPrompt(DaemonConfig{}, ws, SessionOptions{Mode: "talk", Access: "auto"})
	if strings.Contains(talkPrompt, "BRAIN_DIR") || strings.Contains(talkPrompt, "![short caption]") {
		t.Fatalf("talk system prompt must not include local image/BRAIN_DIR hint:\n%s", talkPrompt)
	}
}

func TestSessionImageAndAttachmentOffLaneDispatch(t *testing.T) {
	root := t.TempDir()
	slotDir := filepath.Join(root, "slots", "slot-a")
	ws := t.TempDir()
	if err := os.MkdirAll(slotDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sessionID := "sess_offlane_media"
	st := newDiskStore(slotDir)
	brainDir := st.ensureBrainDir(sessionID)
	wsPNG := makeSolidTestPNG(t, 40, 30, color.RGBA{R: 50, G: 120, B: 230, A: 255})
	if err := os.WriteFile(filepath.Join(ws, "chart.png"), wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	attPath := filepath.Join(brainDir, "att-offlane.png")
	if err := os.WriteFile(attPath, wsPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &SessionRecord{
		ID:        sessionID,
		Title:     "Off-lane Media Test",
		CWD:       ws,
		Model:     "test-model",
		Status:    "idle",
		Options:   SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: 1,
		UpdatedAt: 1,
		Attachments: []AttachmentRef{
			{ID: "att-offlane", Name: "att-offlane.png", Mime: "image/png", Size: int64(len(wsPNG)), Path: attPath},
		},
	}
	if err := st.saveSessionSync(rec); err != nil {
		t.Fatal(err)
	}

	cfgCell := &configCell{}
	cfgCell.store(&DaemonConfig{HostID: "test-host"})
	wsAct := newWSActor()
	srv := newWSServer(slotDir, cfgCell, nil, nil, nil, nil, wsAct)
	defer srv.waitForLanes()

	dispatchJSON := func(m map[string]any) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		srv.dispatch(raw)
	}
	readEvent := func(timeout time.Duration) map[string]any {
		t.Helper()
		select {
		case rawEv := <-wsAct.outbound:
			ev, ok := rawEv.(map[string]any)
			if !ok {
				t.Fatalf("unexpected event type %T", rawEv)
			}
			return ev
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for outbound event")
			return nil
		}
	}

	// 1. Block the session's serialized pushSessionLane completely!
	laneEntered := make(chan struct{})
	laneRelease := make(chan struct{})
	defer close(laneRelease)
	lane := &dispatchLane{}
	srv.lanesMu.Lock()
	srv.lanes[sessionID] = lane
	srv.lanesMu.Unlock()
	lane.pushFn(func() {
		close(laneEntered)
		<-laneRelease
	}, func() {
		t.Error("unexpected busy on fresh session lane")
	})
	<-laneEntered

	// While pushSessionLane(sessionID) is blocked, BOTH get_session_image and
	// get_attachment MUST resolve immediately off-lane!
	dispatchJSON(map[string]any{
		"type":      "get_session_image",
		"requestId": "off-img-1",
		"sessionId": sessionID,
		"path":      "chart.png",
	})
	dispatchJSON(map[string]any{
		"type":         "get_attachment",
		"requestId":    "off-att-1",
		"sessionId":    sessionID,
		"attachmentId": "att-offlane",
	})

	got := map[string]map[string]any{}
	for i := 0; i < 2; i++ {
		ev := readEvent(3 * time.Second)
		rid, _ := ev["requestId"].(string)
		got[rid] = ev
	}
	if ev := got["off-img-1"]; ev == nil || ev["type"] != "session_image_data" || ev["error"] != nil || ev["width"] != 40 {
		t.Fatalf("off-lane get_session_image failed while session lane blocked: %+v", ev)
	}
	if ev := got["off-att-1"]; ev == nil || ev["type"] != "attachment_data" || ev["error"] != nil {
		t.Fatalf("off-lane get_attachment failed while session lane blocked: %+v", ev)
	}

	// 2. Burst of 8 concurrent requests (> 4 worker sem) must queue & ALL succeed
	// without spurious "Host busy" errors.
	const burstN = 8
	for i := 0; i < burstN; i++ {
		if i%2 == 0 {
			dispatchJSON(map[string]any{
				"type":      "get_session_image",
				"requestId": fmt.Sprintf("burst-%d", i),
				"sessionId": sessionID,
				"path":      "chart.png",
			})
		} else {
			dispatchJSON(map[string]any{
				"type":         "get_attachment",
				"requestId":    fmt.Sprintf("burst-%d", i),
				"sessionId":    sessionID,
				"attachmentId": "att-offlane",
			})
		}
	}
	for i := 0; i < burstN; i++ {
		ev := readEvent(5 * time.Second)
		if ev["error"] != nil {
			t.Fatalf("burst media request unexpectedly failed: %+v", ev)
		}
	}

	// 3. Saturate mediaSem and exceed tuneDispatchQueue -> immediate "Host busy"
	// with bounded goroutines, then release and verify all admitted succeed!
	sem := srv.mediaSem()
	held := cap(sem)
	for i := 0; i < held; i++ {
		sem <- struct{}{}
	}
	released := false
	defer func() {
		if !released {
			for i := 0; i < held; i++ {
				<-sem
			}
		}
	}()
	baseG := runtime.NumGoroutine()
	const overflow = 4
	total := tuneDispatchQueue + overflow
	for i := 0; i < total; i++ {
		if i%2 == 0 {
			dispatchJSON(map[string]any{
				"type":      "get_session_image",
				"requestId": fmt.Sprintf("ovf-%d", i),
				"sessionId": sessionID,
				"path":      "chart.png",
			})
		} else {
			dispatchJSON(map[string]any{
				"type":         "get_attachment",
				"requestId":    fmt.Sprintf("ovf-%d", i),
				"sessionId":    sessionID,
				"attachmentId": "att-offlane",
			})
		}
	}
	for i := tuneDispatchQueue; i < total; i++ {
		ev := readEvent(3 * time.Second)
		if ev["error"] != "Host busy" {
			t.Fatalf("expected Host busy on overflow, got %+v", ev)
		}
	}
	if srv.mediaBusy.Load() != overflow {
		t.Fatalf("mediaBusy = %d, want %d", srv.mediaBusy.Load(), overflow)
	}
	if gDelta := runtime.NumGoroutine() - baseG; gDelta > 16 {
		t.Fatalf("unbounded goroutine growth during media burst: delta=%d", gDelta)
	}

	released = true
	for i := 0; i < held; i++ {
		<-sem
	}
	for i := 0; i < tuneDispatchQueue; i++ {
		ev := readEvent(5 * time.Second)
		if ev["error"] != nil {
			t.Fatalf("admitted media request failed after sem release: %+v", ev)
		}
	}
}
