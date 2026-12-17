package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

func makeValidTestPNG(t testing.TB, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*7 + int(seed)*13) & 0xff),
				G: uint8((y*11 + int(seed)*5) & 0xff),
				B: uint8(((x ^ y) + int(seed)*17) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func writeFakePDFFile(t testing.TB, dir, name, payload string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	data := []byte("%PDF-1.7\n% " + payload + "\n1 0 obj<<>>endobj\n%%EOF\n")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write fake pdf: %v", err)
	}
	return p
}

type fakePDFEngine struct {
	mu       sync.Mutex
	opens    int
	openHook func(ctx context.Context, data []byte, password string) (pdfDocBackend, error)
	makeDoc  func(data []byte) pdfDocBackend
}

func (e *fakePDFEngine) Open(ctx context.Context, data []byte, password string) (pdfDocBackend, error) {
	e.mu.Lock()
	e.opens++
	hook := e.openHook
	mk := e.makeDoc
	e.mu.Unlock()
	if hook != nil {
		return hook(ctx, data, password)
	}
	return mk(data), nil
}

func (e *fakePDFEngine) openCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.opens
}

type fakePDFDoc struct {
	pageCount int
	pagePNG   func(pageIdx int) pdfRenderedPage
	pageImgs  func(pageIdx int) []pdfExtractedImage
	pageText  func(pageIdx int) string
	closed    atomic.Bool
}

func (d *fakePDFDoc) PageCount() int { return d.pageCount }

func (d *fakePDFDoc) RenderPagePNG(ctx context.Context, pageIdx int, _ int) (pdfRenderedPage, error) {
	if err := ctx.Err(); err != nil {
		return pdfRenderedPage{}, err
	}
	return d.pagePNG(pageIdx), nil
}

func (d *fakePDFDoc) ExtractPageImages(ctx context.Context, pageIdx int, _ int) ([]pdfExtractedImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.pageImgs == nil {
		return nil, nil
	}
	return d.pageImgs(pageIdx), nil
}

func (d *fakePDFDoc) ExtractPageText(ctx context.Context, pageIdx int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if d.pageText == nil {
		return "", nil
	}
	return d.pageText(pageIdx), nil
}

func (d *fakePDFDoc) Close(context.Context) error {
	d.closed.Store(true)
	return nil
}

type stubVisionClient struct {
	mu       sync.Mutex
	requests []provider.Request
	handler  func(ctx context.Context, callIdx int, req provider.Request) (string, provider.Usage, error)
}

func (c *stubVisionClient) Name() string { return "anthropic" }

func (c *stubVisionClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	c.mu.Lock()
	idx := len(c.requests)
	c.requests = append(c.requests, req)
	h := c.handler
	c.mu.Unlock()

	text, usage, err := h(ctx, idx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan provider.Event, 4)
	ch <- provider.EventStart{Model: req.Model, Provider: "anthropic"}
	if text != "" {
		ch <- provider.EventTextDelta{Delta: text}
	}
	if usage.InputTokens > 0 || usage.OutputTokens > 0 {
		ch <- provider.EventUsage{Usage: usage}
	}
	ch <- provider.EventDone{
		Stop: provider.StopEnd,
		Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: []provider.Content{provider.TextBlock{Text: text}},
		},
	}
	close(ch)
	return ch, nil
}

func (c *stubVisionClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func countRequestImages(req provider.Request) int {
	n := 0
	for _, m := range req.Messages {
		for _, blk := range m.Content {
			if _, ok := blk.(provider.ImageBlock); ok {
				n++
			}
		}
	}
	return n
}

func requestTextConcat(req provider.Request) string {
	var sb strings.Builder
	for _, m := range req.Messages {
		for _, blk := range m.Content {
			if tb, ok := blk.(provider.TextBlock); ok {
				sb.WriteString(tb.Text)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String()
}

func TestPDFIngestVisionMissLayoutSmallAndLargeAndCacheHit(t *testing.T) {
	rootDir := t.TempDir()
	workDir := t.TempDir()

	sharedLogoPNG := makeValidTestPNG(t, 96, 96, 1)
	chartPNG := makeValidTestPNG(t, 128, 96, 2)
	tinyIconPNG := makeValidTestPNG(t, 32, 32, 3) // <64x64 must be filtered out!
	pagePNG := makeValidTestPNG(t, 160, 200, 4)

	var lastDoc *fakePDFDoc
	engine := &fakePDFEngine{
		makeDoc: func(_ []byte) pdfDocBackend {
			doc := &fakePDFDoc{
				pageCount: 20,
				pagePNG: func(pageIdx int) pdfRenderedPage {
					return pdfRenderedPage{PageIndex: pageIdx, Width: 160, Height: 200, PNG: pagePNG}
				},
				pageImgs: func(pageIdx int) []pdfExtractedImage {
					switch pageIdx {
					case 0:
						return []pdfExtractedImage{
							{PageIndex: 0, Index: 1, Width: 96, Height: 96, PNG: sharedLogoPNG},
							{PageIndex: 0, Index: 2, Width: 32, Height: 32, PNG: tinyIconPNG},
						}
					case 2:
						// Duplicate sharedLogoPNG (must deduplicate!) + unique chartPNG.
						return []pdfExtractedImage{
							{PageIndex: 2, Index: 1, Width: 96, Height: 96, PNG: sharedLogoPNG},
							{PageIndex: 2, Index: 2, Width: 128, Height: 96, PNG: chartPNG},
						}
					default:
						return nil
					}
				},
				pageText: func(pageIdx int) string {
					return fmt.Sprintf("Relatório Técnico — Página %d: verificação de métricas ç ã é õ.", pageIdx+1)
				},
			}
			lastDoc = doc
			return doc
		},
	}

	client := &stubVisionClient{
		handler: func(_ context.Context, _ int, req provider.Request) (string, provider.Usage, error) {
			if req.Reasoning != "medium" {
				return "", provider.Usage{}, fmt.Errorf("expected effort=medium, got %q", req.Reasoning)
			}
			imgCount := countRequestImages(req)
			if imgCount == 0 || imgCount > 8 {
				return "", provider.Usage{}, fmt.Errorf("unexpected image count %d", imgCount)
			}
			txt := requestTextConcat(req)
			// Verify native text grounding and asset paths are supplied to the subagent.
			if !strings.Contains(txt, "Native extracted text") || !strings.Contains(txt, "pages/page-") {
				return "", provider.Usage{}, errors.New("missing native text grounding or page path")
			}
			return fmt.Sprintf("<!-- page batch (%d imgs) -->\n\n## Secção Transcrita\n\nConteúdo com marcador visual `images/p001-img01.png`.\n", imgCount),
				provider.Usage{InputTokens: 500, OutputTokens: 120}, nil
		},
	}

	svc := newPDFIngestService(rootDir, engine)
	svc.retryBaseDelay = time.Millisecond

	pdf20 := writeFakePDFFile(t, workDir, "briefing-20p.pdf", "20-page-briefing")
	var totalUsage provider.Usage
	var progressMsgs []string

	opts := PDFIngestCallOpts{
		Client:    client,
		Model:     provider.Model{ID: "claude-sonnet", Reasoning: true, InputModalities: []string{"text", "image"}},
		ModelID:   "claude-sonnet",
		SessionID: "sess_1",
		OnUsage: func(u provider.Usage) {
			totalUsage = totalUsage.Add(u)
		},
		Progress: func(msg string) {
			if msg != "" {
				progressMsgs = append(progressMsgs, msg)
			}
		},
	}

	// 1. Cold cache MISS -> vision ingestion (20 pages => 3 sections: 1-8, 9-16, 17-20).
	res1, err := svc.Ingest(context.Background(), pdf20, opts)
	if err != nil {
		t.Fatalf("Ingest cold miss failed: %v", err)
	}
	if res1.CacheStatus != "miss" || res1.Mode != "vision" || res1.PageCount != 20 {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if !lastDoc.closed.Load() {
		t.Fatalf("expected PDF document backend closed after extraction")
	}
	if client.callCount() != 3 {
		t.Fatalf("expected 3 vision batch calls for 20 pages (8+8+4), got %d", client.callCount())
	}
	if totalUsage.InputTokens != 1500 || totalUsage.OutputTokens != 360 {
		t.Fatalf("unexpected accumulated OnUsage: %+v", totalUsage)
	}
	if len(progressMsgs) == 0 {
		t.Fatalf("expected live progress updates during render/transcribe")
	}

	// Verify exact on-disk layout: index.md, sections/pages-001-008.md, 009-016, 017-020,
	// deduplicated images/ (only 2 files: sharedLogo + chart; tiny 32x32 excluded),
	// pages/page-001.png .. page-020.png, integrity.json, .last_access.
	for _, rel := range []string{
		"index.md",
		"integrity.json",
		".last_access",
		"sections/pages-001-008.md",
		"sections/pages-009-016.md",
		"sections/pages-017-020.md",
		"images/p001-img01.png",
		"images/p003-img01.png",
		"pages/page-001.png",
		"pages/page-020.png",
	} {
		if _, err := os.Stat(filepath.Join(res1.CacheDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected %s in cache dir: %v", rel, err)
		}
	}
	imgEntries, err := os.ReadDir(filepath.Join(res1.CacheDir, "images"))
	if err != nil || len(imgEntries) != 2 {
		t.Fatalf("expected exactly 2 deduplicated >=64x64 images, got %d (err=%v)", len(imgEntries), err)
	}
	// Verify integrity.json passes full independent verification.
	if _, err := verifyPDFCacheDir(res1.CacheDir, res1.SHA256); err != nil {
		t.Fatalf("verifyPDFCacheDir failed on freshly built cache: %v", err)
	}

	// 2. Second call -> instant cache HIT with ZERO LLM calls and ZERO engine opens!
	res2, err := svc.Ingest(context.Background(), pdf20, opts)
	if err != nil {
		t.Fatalf("Ingest cache hit failed: %v", err)
	}
	if res2.CacheStatus != "hit" || res2.Mode != "vision" || res2.CacheDir != res1.CacheDir {
		t.Fatalf("expected cache hit, got %+v", res2)
	}
	if client.callCount() != 3 || engine.openCount() != 1 {
		t.Fatalf("cache hit must not re-run engine or LLM: llm=%d opens=%d", client.callCount(), engine.openCount())
	}

	// 3. Small PDF (<= 15 pages, e.g. 5 pages) -> writes single content.md + index.md!
	smallEngine := &fakePDFEngine{
		makeDoc: func(_ []byte) pdfDocBackend {
			return &fakePDFDoc{
				pageCount: 5,
				pagePNG: func(pageIdx int) pdfRenderedPage {
					return pdfRenderedPage{PageIndex: pageIdx, Width: 160, Height: 200, PNG: pagePNG}
				},
				pageText: func(pageIdx int) string {
					return fmt.Sprintf("Small doc page %d text.", pageIdx+1)
				},
			}
		},
	}
	smallSvc := newPDFIngestService(t.TempDir(), smallEngine)
	pdf5 := writeFakePDFFile(t, workDir, "small-5p.pdf", "5-page-small")
	resSmall, err := smallSvc.Ingest(context.Background(), pdf5, opts)
	if err != nil {
		t.Fatalf("small PDF ingest failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(resSmall.CacheDir, "content.md")); err != nil {
		t.Fatalf("expected content.md for <=15 page PDF: %v", err)
	}
	if _, err := os.Stat(filepath.Join(resSmall.CacheDir, "sections")); !os.IsNotExist(err) {
		t.Fatalf("did not expect sections/ dir for <=15 page PDF")
	}
}

func TestPDFIngestIntegrityTamperMissingAndSymlinkReingests(t *testing.T) {
	rootDir := t.TempDir()
	workDir := t.TempDir()
	pagePNG := makeValidTestPNG(t, 100, 120, 7)
	imgPNG := makeValidTestPNG(t, 80, 80, 8)

	engine := &fakePDFEngine{
		makeDoc: func(_ []byte) pdfDocBackend {
			return &fakePDFDoc{
				pageCount: 2,
				pagePNG: func(pageIdx int) pdfRenderedPage {
					return pdfRenderedPage{PageIndex: pageIdx, Width: 100, Height: 120, PNG: pagePNG}
				},
				pageImgs: func(pageIdx int) []pdfExtractedImage {
					if pageIdx == 0 {
						return []pdfExtractedImage{{PageIndex: 0, Index: 1, Width: 80, Height: 80, PNG: imgPNG}}
					}
					return nil
				},
				pageText: func(pageIdx int) string { return fmt.Sprintf("Page %d clean text for integrity verification.", pageIdx+1) },
			}
		},
	}

	svc := newPDFIngestService(rootDir, engine)
	pdfPath := writeFakePDFFile(t, workDir, "integrity.pdf", "integrity-test")
	textOpts := PDFIngestCallOpts{
		Model:   provider.Model{ID: "text-only", InputModalities: []string{"text"}},
		ModelID: "text-only",
	}

	res1, err := svc.Ingest(context.Background(), pdfPath, textOpts)
	if err != nil || res1.CacheStatus != "miss" || engine.openCount() != 1 {
		t.Fatalf("initial ingest failed: res=%+v err=%v opens=%d", res1, err, engine.openCount())
	}

	// Case 1: Tamper 1 byte in content.md (preserving EXACT file size!) -> must detect SHA256 mismatch & re-ingest.
	var resAfterMissingCacheDir string
	t.Run("tamper_single_byte_same_size", func(t *testing.T) {
		contentPath := filepath.Join(res1.CacheDir, "content.md")
		origBytes, err := os.ReadFile(contentPath)
		if err != nil {
			t.Fatal(err)
		}
		tampered := bytes.Clone(origBytes)
		tampered[len(tampered)-2] ^= 0x01
		if err := os.WriteFile(contentPath, tampered, 0o600); err != nil {
			t.Fatal(err)
		}
		resTamper, err := svc.Ingest(context.Background(), pdfPath, textOpts)
		if err != nil || resTamper.CacheStatus != "miss" || engine.openCount() != 2 {
			t.Fatalf("expected re-ingest on 1-byte tamper: res=%+v err=%v opens=%d", resTamper, err, engine.openCount())
		}
		restored, _ := os.ReadFile(contentPath)
		if !bytes.Equal(restored, origBytes) {
			t.Fatalf("expected content.md restored after tamper recovery")
		}
	})

	// Case 2: Delete an extracted image file -> must detect missing file & re-ingest.
	t.Run("missing_extracted_image", func(t *testing.T) {
		imgPath := filepath.Join(res1.CacheDir, "images", "p001-img01.png")
		if err := os.Remove(imgPath); err != nil {
			t.Fatal(err)
		}
		resMissing, err := svc.Ingest(context.Background(), pdfPath, textOpts)
		if err != nil || resMissing.CacheStatus != "miss" || engine.openCount() != 3 {
			t.Fatalf("expected re-ingest on missing file: res=%+v err=%v opens=%d", resMissing, err, engine.openCount())
		}
		if _, err := os.Stat(imgPath); err != nil {
			t.Fatalf("expected missing image restored: %v", err)
		}
		resAfterMissingCacheDir = resMissing.CacheDir
	})

	// Case 3: Plant a rogue symlink inside cache dir -> must detect symlink, quarantine & re-ingest without harming target!
	t.Run("rogue_symlink_inside_cache", func(t *testing.T) {
		outside := t.TempDir()
		outsideSecret := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("untouched-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		rogueLink := filepath.Join(resAfterMissingCacheDir, "rogue-link")
		if err := os.Symlink(outsideSecret, rogueLink); err != nil {
			t.Skipf("symlinks unavailable on host: %v", err)
		}
		resSymlink, err := svc.Ingest(context.Background(), pdfPath, textOpts)
		if err != nil || resSymlink.CacheStatus != "miss" || engine.openCount() != 4 {
			t.Fatalf("expected re-ingest on symlink inside cache: res=%+v err=%v opens=%d", resSymlink, err, engine.openCount())
		}
		if _, err := os.Lstat(rogueLink); !os.IsNotExist(err) {
			t.Fatalf("expected rogue symlink removed after re-ingest")
		}
		if raw, err := os.ReadFile(outsideSecret); err != nil || string(raw) != "untouched-secret" {
			t.Fatalf("external symlink target was harmed: %q err=%v", raw, err)
		}
	})
}

func TestPDFIngestSingleFlightConcurrentAndRefCountedCancel(t *testing.T) {
	rootDir := t.TempDir()
	workDir := t.TempDir()
	pagePNG := makeValidTestPNG(t, 120, 120, 9)

	engine := &fakePDFEngine{
		makeDoc: func(_ []byte) pdfDocBackend {
			return &fakePDFDoc{
				pageCount: 3,
				pagePNG: func(pageIdx int) pdfRenderedPage {
					return pdfRenderedPage{PageIndex: pageIdx, Width: 120, Height: 120, PNG: pagePNG}
				},
				pageText: func(pageIdx int) string { return fmt.Sprintf("Swarm doc page %d text.", pageIdx+1) },
			}
		},
	}

	batchStarted := make(chan struct{})
	releaseBatch := make(chan struct{})
	var flightCtxCancelled atomic.Bool

	client := &stubVisionClient{
		handler: func(ctx context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			close(batchStarted)
			select {
			case <-releaseBatch:
				return "<!-- page 1 -->\nSwarm shared result", provider.Usage{InputTokens: 300, OutputTokens: 50}, nil
			case <-ctx.Done():
				flightCtxCancelled.Store(true)
				return "", provider.Usage{}, ctx.Err()
			}
		},
	}

	svc := newPDFIngestService(rootDir, engine)
	svc.heartbeatInterval = 25 * time.Millisecond
	pdfPath := writeFakePDFFile(t, workDir, "swarm-shared.pdf", "swarm-single-flight")

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelB()

	var usageA, usageB atomic.Int64
	var heartbeatsB atomic.Int64

	doneA := make(chan error, 1)
	go func() {
		_, err := svc.Ingest(ctxA, pdfPath, PDFIngestCallOpts{
			Client:  client,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
			OnUsage: func(u provider.Usage) { usageA.Add(int64(u.InputTokens)) },
		})
		doneA <- err
	}()

	// Wait until flight is inside the LLM batch call.
	<-batchStarted

	// Verify ActiveHashes reports this SHA256 while in-flight.
	active := svc.ActiveHashes()
	if len(active) != 1 {
		t.Fatalf("expected 1 active hash in flight, got %+v", active)
	}

	// Caller B attaches to the same in-flight job!
	doneB := make(chan struct {
		mode  string
		cache string
		err   error
	}, 1)
	go func() {
		res, err := svc.Ingest(ctxB, pdfPath, PDFIngestCallOpts{
			Client:  client,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
			OnUsage: func(u provider.Usage) { usageB.Add(int64(u.InputTokens)) },
			Progress: func(msg string) {
				if msg == "" {
					heartbeatsB.Add(1)
				}
			},
		})
		doneB <- struct {
			mode  string
			cache string
			err   error
		}{mode: res.Mode, cache: res.CacheStatus, err: err}
	}()

	// Wait until Caller B receives at least one heartbeat (proving B is registered as waiter).
	deadline := time.Now().Add(2 * time.Second)
	for heartbeatsB.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if heartbeatsB.Load() == 0 {
		t.Fatalf("expected Caller B to receive heartbeat ticks while waiting")
	}

	// Caller A cancels mid-flight -> Caller A returns immediately, flight MUST continue for Caller B!
	cancelA()
	errA := <-doneA
	if !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected Caller A to receive context.Canceled, got %v", errA)
	}
	time.Sleep(30 * time.Millisecond)
	if flightCtxCancelled.Load() {
		t.Fatalf("flightCtx was cancelled even though Caller B is still waiting!")
	}

	// Now allow the flight to complete -> Caller B succeeds with single engine open & single LLM call!
	close(releaseBatch)
	outB := <-doneB
	if outB.err != nil || outB.mode != "vision" {
		t.Fatalf("expected Caller B to succeed with vision mode, got %+v", outB)
	}
	if engine.openCount() != 1 || client.callCount() != 1 {
		t.Fatalf("single-flight violation: opens=%d llmCalls=%d", engine.openCount(), client.callCount())
	}
	if usageA.Load() != 300 || usageB.Load() != 0 {
		t.Fatalf("usage must attribute to initiator only: A=%d B=%d", usageA.Load(), usageB.Load())
	}
	if len(svc.ActiveHashes()) != 0 {
		t.Fatalf("expected ActiveHashes empty after completion, got %+v", svc.ActiveHashes())
	}

	// Verify that when ALL waiters cancel, flightCtx cancels cleanly and leaves no partial cache.
	allCancelStarted := make(chan struct{})
	allCancelDone := make(chan struct{})
	cancelClient := &stubVisionClient{
		handler: func(ctx context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			close(allCancelStarted)
			<-ctx.Done()
			close(allCancelDone)
			return "", provider.Usage{}, ctx.Err()
		},
	}
	pdfCancel := writeFakePDFFile(t, workDir, "all-cancel.pdf", "all-cancel-unique")
	ctxOnly, cancelOnly := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := svc.Ingest(ctxOnly, pdfCancel, PDFIngestCallOpts{
			Client:  cancelClient,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
		})
		errCh <- err
	}()
	<-allCancelStarted
	cancelOnly()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	select {
	case <-allCancelDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected flightCtx cancelled when last waiter left")
	}
	// Wait briefly for runFlight defer cleanup.
	time.Sleep(30 * time.Millisecond)
	if entries, _ := os.ReadDir(svc.TmpRoot()); len(entries) != 0 {
		t.Fatalf("expected pdf_tmp cleaned up on cancel, leftover=%d", len(entries))
	}
}

func TestPDFIngestReactiveImageCountCapAndPayloadAdaptation(t *testing.T) {
	pagePNG := makeValidTestPNG(t, 100, 100, 11)

	tests := []struct {
		name     string
		errText  string
		maxImgs  int
		pages    int
		wantPass bool
	}{
		{
			name:     "explicit_max_2_images_cap",
			errText:  "http 400: too many images: 8 > 2",
			maxImgs:  2,
			pages:    10,
			wantPass: true,
		},
		{
			name:     "generic_too_many_images_halves_down",
			errText:  "http 400: too many images in request",
			maxImgs:  2,
			pages:    6,
			wantPass: true,
		},
		{
			name:     "payload_413_halves_batch_size",
			errText:  "http 413: request entity too large",
			maxImgs:  3,
			pages:    8,
			wantPass: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rootDir := t.TempDir()
			workDir := t.TempDir()
			engine := &fakePDFEngine{
				makeDoc: func(_ []byte) pdfDocBackend {
					return &fakePDFDoc{
						pageCount: tc.pages,
						pagePNG: func(pageIdx int) pdfRenderedPage {
							return pdfRenderedPage{PageIndex: pageIdx, Width: 100, Height: 100, PNG: pagePNG}
						},
						pageText: func(pageIdx int) string { return fmt.Sprintf("Page %d text.", pageIdx+1) },
					}
				},
			}

			var rejectedCalls, acceptedCalls atomic.Int32
			client := &stubVisionClient{
				handler: func(_ context.Context, _ int, req provider.Request) (string, provider.Usage, error) {
					n := countRequestImages(req)
					if n > tc.maxImgs {
						rejectedCalls.Add(1)
						return "", provider.Usage{}, errors.New(tc.errText)
					}
					acceptedCalls.Add(1)
					return fmt.Sprintf("<!-- ok %d imgs -->\nTranscribed %d pages.", n, n), provider.Usage{InputTokens: 100, OutputTokens: 30}, nil
				},
			}

			svc := newPDFIngestService(rootDir, engine)
			svc.retryBaseDelay = time.Millisecond
			pdfPath := writeFakePDFFile(t, workDir, tc.name+".pdf", tc.name)

			res, err := svc.Ingest(context.Background(), pdfPath, PDFIngestCallOpts{
				Client:  client,
				Model:   provider.Model{ID: "capped-vision", InputModalities: []string{"text", "image"}},
				ModelID: "capped-vision",
			})
			if err != nil {
				t.Fatalf("expected reactive adaptation to succeed, got err=%v", err)
			}
			if res.Mode != "vision" || res.PageCount != tc.pages {
				t.Fatalf("unexpected result: %+v", res)
			}
			if rejectedCalls.Load() == 0 || acceptedCalls.Load() == 0 {
				t.Fatalf("expected rejections then adapted successes: rejected=%d accepted=%d", rejectedCalls.Load(), acceptedCalls.Load())
			}
			// For explicit max=2 on 10 pages (sections 1-8 and 9-10), section 0 hits 400 ONCE
			// and section 1 immediately uses learned batchLimit=2 (ZERO additional 400s!).
			if tc.name == "explicit_max_2_images_cap" && rejectedCalls.Load() != 1 {
				t.Fatalf("expected exactly 1 rejected probe call with explicit MaxAllowed=2, got %d", rejectedCalls.Load())
			}
		})
	}
}

func TestPDFIngestVisionUnsupportedFallbackAndMonotonicUpgrade(t *testing.T) {
	rootDir := t.TempDir()
	workDir := t.TempDir()
	pagePNG := makeValidTestPNG(t, 120, 150, 14)
	imgPNG := makeValidTestPNG(t, 80, 80, 15)

	engine := &fakePDFEngine{
		makeDoc: func(_ []byte) pdfDocBackend {
			return &fakePDFDoc{
				pageCount: 4,
				pagePNG: func(pageIdx int) pdfRenderedPage {
					return pdfRenderedPage{PageIndex: pageIdx, Width: 120, Height: 150, PNG: pagePNG}
				},
				pageImgs: func(pageIdx int) []pdfExtractedImage {
					if pageIdx == 0 {
						return []pdfExtractedImage{{PageIndex: 0, Index: 1, Width: 80, Height: 80, PNG: imgPNG}}
					}
					return nil
				},
				// Sparse text (<20 chars/page) to trigger scanned-PDF warning in text mode.
				pageText: func(pageIdx int) string { return fmt.Sprintf("P%d", pageIdx+1) },
			}
		},
	}

	unsupportedClient := &stubVisionClient{
		handler: func(_ context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			return "", provider.Usage{}, errors.New("http 400: image input is not supported for this model")
		},
	}

	svc := newPDFIngestService(rootDir, engine)
	pdfPath := writeFakePDFFile(t, workDir, "scanned.pdf", "fallback-upgrade")

	// 1. Model A has empty/unknown InputModalities -> tries vision -> KindVisionUnsupported
	// -> falls back cleanly to mode="text", memoizes Model A, keeps images/ & pages/, emits low-text warning.
	optsA := PDFIngestCallOpts{
		Client:  unsupportedClient,
		Model:   provider.Model{ID: "model-unknown-text"},
		ModelID: "model-unknown-text",
	}
	res1, err := svc.Ingest(context.Background(), pdfPath, optsA)
	if err != nil {
		t.Fatalf("fallback ingest failed: %v", err)
	}
	if res1.Mode != "text" || res1.CacheStatus != "miss" {
		t.Fatalf("expected text fallback miss, got %+v", res1)
	}
	if !strings.Contains(res1.Warning, "Low extractable text density") {
		t.Fatalf("expected low-text density warning, got %q", res1.Warning)
	}
	if unsupportedClient.callCount() != 1 {
		t.Fatalf("expected 1 probe call before fallback, got %d", unsupportedClient.callCount())
	}
	// Verify BOTH images/ and pages/ exist in text mode too!
	for _, rel := range []string{"index.md", "content.md", "images/p001-img01.png", "pages/page-001.png", "pages/page-004.png"} {
		if _, err := os.Stat(filepath.Join(res1.CacheDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected %s present in text mode cache: %v", rel, err)
		}
	}

	// 2. Second call with Model A (now memoized vision-unsupported) -> instant text cache HIT, 0 LLM calls!
	res2, err := svc.Ingest(context.Background(), pdfPath, optsA)
	if err != nil || res2.Mode != "text" || res2.CacheStatus != "hit" {
		t.Fatalf("expected memoized text cache hit, got res=%+v err=%v", res2, err)
	}
	if unsupportedClient.callCount() != 1 {
		t.Fatalf("memoized unsupported model must not re-probe vision, calls=%d", unsupportedClient.callCount())
	}

	// 3. Explicit text-only Model B -> instant text cache HIT, 0 LLM calls!
	explicitTextClient := &stubVisionClient{
		handler: func(_ context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			return "", provider.Usage{}, errors.New("should never be called for explicit text-only model")
		},
	}
	optsB := PDFIngestCallOpts{
		Client:  explicitTextClient,
		Model:   provider.Model{ID: "deepseek-r1", InputModalities: []string{"text"}},
		ModelID: "deepseek-r1",
	}
	res3, err := svc.Ingest(context.Background(), pdfPath, optsB)
	if err != nil || res3.Mode != "text" || res3.CacheStatus != "hit" || explicitTextClient.callCount() != 0 {
		t.Fatalf("expected text-only model hit without LLM call: res=%+v err=%v calls=%d", res3, err, explicitTextClient.callCount())
	}

	// 4. Another unknown model that ALSO turns out vision-unsupported attempts upgrade ->
	// MUST preserve existing valid text cache untouched and return CacheStatus="hit"!
	manifestBefore, err := os.ReadFile(filepath.Join(res1.CacheDir, "integrity.json"))
	if err != nil {
		t.Fatal(err)
	}
	optsAnotherUnsupported := PDFIngestCallOpts{
		Client:  unsupportedClient,
		Model:   provider.Model{ID: "model-unknown-text-2"},
		ModelID: "model-unknown-text-2",
	}
	resPreserve, err := svc.Ingest(context.Background(), pdfPath, optsAnotherUnsupported)
	if err != nil || resPreserve.Mode != "text" || resPreserve.CacheStatus != "hit" {
		t.Fatalf("failed upgrade on KindVisionUnsupported must preserve text cache as hit: res=%+v err=%v", resPreserve, err)
	}
	manifestAfter, err := os.ReadFile(filepath.Join(res1.CacheDir, "integrity.json"))
	if err != nil || !bytes.Equal(manifestBefore, manifestAfter) {
		t.Fatalf("existing valid text cache integrity.json was mutated during failed upgrade!")
	}

	// 5. Vision-capable Model C -> monotonically upgrades cache atomically to mode="vision"!
	visionClient := &stubVisionClient{
		handler: func(_ context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			return "<!-- page 1 -->\n# Full Vision Transcription\n\n> **[Visual — Photo]** (`images/p001-img01.png`, full page: `pages/page-001.png`)\n> Detailed scene description.",
				provider.Usage{InputTokens: 400, OutputTokens: 90}, nil
		},
	}
	optsC := PDFIngestCallOpts{
		Client:  visionClient,
		Model:   provider.Model{ID: "claude-opus", Reasoning: true, InputModalities: []string{"text", "image"}},
		ModelID: "claude-opus",
	}
	resUpgrade, err := svc.Ingest(context.Background(), pdfPath, optsC)
	if err != nil {
		t.Fatalf("monotonic upgrade failed: %v", err)
	}
	if resUpgrade.Mode != "vision" || resUpgrade.CacheStatus != "upgraded" {
		t.Fatalf("expected mode=vision cache=upgraded, got %+v", resUpgrade)
	}
	if resUpgrade.Warning != "" {
		t.Fatalf("vision upgrade should clear low-text warning, got %q", resUpgrade.Warning)
	}
	// Verify integrity.json now has mode="vision" and passes verification.
	rawM, err := os.ReadFile(filepath.Join(resUpgrade.CacheDir, "integrity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed pdfIntegrityManifest
	if err := json.Unmarshal(rawM, &parsed); err != nil || parsed.Mode != "vision" || parsed.ModelID != "claude-opus" {
		t.Fatalf("unexpected upgraded manifest: %+v err=%v", parsed, err)
	}
	if _, err := verifyPDFCacheDir(resUpgrade.CacheDir, resUpgrade.SHA256); err != nil {
		t.Fatalf("upgraded cache failed verification: %v", err)
	}

	// 6. Now text-only Model B gets an instant HIT on the upgraded mode="vision" cache!
	resFinal, err := svc.Ingest(context.Background(), pdfPath, optsB)
	if err != nil || resFinal.Mode != "vision" || resFinal.CacheStatus != "hit" || explicitTextClient.callCount() != 0 {
		t.Fatalf("text-only model should hit upgraded vision cache: res=%+v err=%v", resFinal, err)
	}
}
