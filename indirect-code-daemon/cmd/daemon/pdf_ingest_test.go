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

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/pdf"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/sessionstore"
	"indirect/indirect-code-daemon/packages/skills"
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
	pageCount  int
	pagePNG    func(pageIdx int) pdfRenderedPage
	pageRegion func(pageIdx int, region *pdf.PageRegion, maxDim int, maxDPI float64) (*pdf.RenderedPageRegion, error)
	pageImgs   func(pageIdx int) []pdfExtractedImage
	pageText   func(pageIdx int) string
	closed     atomic.Bool
}

func (d *fakePDFDoc) PageCount() int { return d.pageCount }

func (d *fakePDFDoc) RenderPagePNG(ctx context.Context, pageIdx int, _ int) (pdfRenderedPage, error) {
	if err := ctx.Err(); err != nil {
		return pdfRenderedPage{}, err
	}
	return d.pagePNG(pageIdx), nil
}

func (d *fakePDFDoc) RenderPageRegionPNG(ctx context.Context, pageIdx int, region *pdf.PageRegion, maxDim int, maxDPI float64) (*pdf.RenderedPageRegion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.pageRegion != nil {
		return d.pageRegion(pageIdx, region, maxDim, maxDPI)
	}
	rp := d.pagePNG(pageIdx)
	return &pdf.RenderedPageRegion{
		PNG:        rp.PNG,
		Width:      rp.Width,
		Height:     rp.Height,
		FullWidth:  rp.Width,
		FullHeight: rp.Height,
		DPI:        150.0,
		PageCount:  d.pageCount,
		PageNumber: pageIdx + 1,
		Region:     region,
	}, nil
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
	t.Parallel()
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
	t.Parallel()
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
				pageText: func(pageIdx int) string {
					return fmt.Sprintf("Page %d clean text for integrity verification.", pageIdx+1)
				},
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
	t.Parallel()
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
	if outB.err != nil || outB.mode != "vision" || outB.cache != "coalesced" {
		t.Fatalf("expected Caller B (attached waiter) to succeed with mode=vision cache=coalesced, got %+v", outB)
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

	// Verify concurrent completion without cancel: initiator receives CacheStatus="miss",
	// attached waiter receives an independent copy with CacheStatus="coalesced".
	coalesceStarted := make(chan struct{})
	releaseCoalesce := make(chan struct{})
	coalesceClient := &stubVisionClient{
		handler: func(ctx context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			close(coalesceStarted)
			select {
			case <-releaseCoalesce:
				return "<!-- page 1 -->\nCoalesced concurrent result", provider.Usage{InputTokens: 200, OutputTokens: 40}, nil
			case <-ctx.Done():
				return "", provider.Usage{}, ctx.Err()
			}
		},
	}
	pdfCoalesce := writeFakePDFFile(t, workDir, "swarm-coalesced.pdf", "swarm-coalesced-unique")
	opensBefore := engine.openCount()
	type ingestOut struct {
		res tools.PDFIngestResult
		err error
	}
	initCh := make(chan ingestOut, 1)
	waiterCh := make(chan ingestOut, 1)
	var waiterHB atomic.Int64

	go func() {
		res, err := svc.Ingest(context.Background(), pdfCoalesce, PDFIngestCallOpts{
			Client:  coalesceClient,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
		})
		initCh <- ingestOut{res: res, err: err}
	}()
	<-coalesceStarted

	go func() {
		res, err := svc.Ingest(context.Background(), pdfCoalesce, PDFIngestCallOpts{
			Client:  coalesceClient,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
			Progress: func(msg string) {
				if msg == "" {
					waiterHB.Add(1)
				}
			},
		})
		waiterCh <- ingestOut{res: res, err: err}
	}()

	hbDeadline := time.Now().Add(2 * time.Second)
	for waiterHB.Load() == 0 && time.Now().Before(hbDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if waiterHB.Load() == 0 {
		t.Fatalf("expected attached waiter to receive heartbeat before release")
	}
	close(releaseCoalesce)

	initOut := <-initCh
	waiterOut := <-waiterCh
	if initOut.err != nil || waiterOut.err != nil {
		t.Fatalf("unexpected concurrent ingest errors: init=%v waiter=%v", initOut.err, waiterOut.err)
	}
	if initOut.res.CacheStatus != "miss" {
		t.Fatalf("expected initiator CacheStatus=\"miss\", got %q", initOut.res.CacheStatus)
	}
	if waiterOut.res.CacheStatus != "coalesced" {
		t.Fatalf("expected attached waiter CacheStatus=\"coalesced\", got %q", waiterOut.res.CacheStatus)
	}
	if initOut.res.Mode != "vision" || waiterOut.res.Mode != "vision" ||
		initOut.res.SHA256 != waiterOut.res.SHA256 || initOut.res.CacheDir != waiterOut.res.CacheDir {
		t.Fatalf("mismatched initiator vs waiter results: init=%+v waiter=%+v", initOut.res, waiterOut.res)
	}
	if len(initOut.res.Files) == 0 || len(initOut.res.Files) != len(waiterOut.res.Files) {
		t.Fatalf("expected matching non-empty Files slices: init=%d waiter=%d", len(initOut.res.Files), len(waiterOut.res.Files))
	}
	waiterOut.res.Files[0].Path = "mutated-by-waiter"
	if initOut.res.Files[0].Path == "mutated-by-waiter" {
		t.Fatalf("waiter Files slice aliased initiator Files slice")
	}
	if engine.openCount() != opensBefore+1 || coalesceClient.callCount() != 1 {
		t.Fatalf("single-flight dedup violation: opensDelta=%d llmCalls=%d", engine.openCount()-opensBefore, coalesceClient.callCount())
	}

	// Verify concurrent monotonic upgrade: initiator receives "upgraded", attached waiter receives "coalesced".
	pdfUpgrade := writeFakePDFFile(t, workDir, "swarm-upgrade-coalesced.pdf", "swarm-upgrade-coalesced-unique")
	textRes, err := svc.Ingest(context.Background(), pdfUpgrade, PDFIngestCallOpts{
		Model:   provider.Model{ID: "text-only", InputModalities: []string{"text"}},
		ModelID: "text-only",
	})
	if err != nil || textRes.Mode != "text" || textRes.CacheStatus != "miss" {
		t.Fatalf("failed to seed text cache for upgrade coalescing test: res=%+v err=%v", textRes, err)
	}
	upgStarted := make(chan struct{})
	releaseUpg := make(chan struct{})
	upgClient := &stubVisionClient{
		handler: func(ctx context.Context, _ int, _ provider.Request) (string, provider.Usage, error) {
			close(upgStarted)
			select {
			case <-releaseUpg:
				return "<!-- page 1 -->\nUpgraded vision result", provider.Usage{InputTokens: 180, OutputTokens: 35}, nil
			case <-ctx.Done():
				return "", provider.Usage{}, ctx.Err()
			}
		},
	}
	upgInitCh := make(chan ingestOut, 1)
	upgWaiterCh := make(chan ingestOut, 1)
	var upgWaiterHB atomic.Int64
	go func() {
		res, err := svc.Ingest(context.Background(), pdfUpgrade, PDFIngestCallOpts{
			Client:  upgClient,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
		})
		upgInitCh <- ingestOut{res: res, err: err}
	}()
	<-upgStarted
	go func() {
		res, err := svc.Ingest(context.Background(), pdfUpgrade, PDFIngestCallOpts{
			Client:  upgClient,
			Model:   provider.Model{ID: "vision-m", InputModalities: []string{"text", "image"}},
			ModelID: "vision-m",
			Progress: func(msg string) {
				if msg == "" {
					upgWaiterHB.Add(1)
				}
			},
		})
		upgWaiterCh <- ingestOut{res: res, err: err}
	}()
	upgDeadline := time.Now().Add(2 * time.Second)
	for upgWaiterHB.Load() == 0 && time.Now().Before(upgDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if upgWaiterHB.Load() == 0 {
		t.Fatalf("expected upgrade attached waiter to receive heartbeat before release")
	}
	close(releaseUpg)
	upgInit := <-upgInitCh
	upgWaiter := <-upgWaiterCh
	if upgInit.err != nil || upgWaiter.err != nil {
		t.Fatalf("unexpected concurrent upgrade errors: init=%v waiter=%v", upgInit.err, upgWaiter.err)
	}
	if upgInit.res.CacheStatus != "upgraded" || upgWaiter.res.CacheStatus != "coalesced" {
		t.Fatalf("expected upgrade initiator=upgraded waiter=coalesced, got init=%q waiter=%q", upgInit.res.CacheStatus, upgWaiter.res.CacheStatus)
	}
	if upgClient.callCount() != 1 {
		t.Fatalf("expected single vision upgrade LLM call, got %d", upgClient.callCount())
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
	t.Parallel()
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
	t.Parallel()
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

// buildSyntheticPTPTTestPDF creates a real 2-page PDF 1.4 document with valid
// xref offsets, Portuguese (PT-PT) WinAnsi text, and a 96x80 RGB raster image.
func buildSyntheticPTPTTestPDF() []byte {
	encodeWinAnsiHex := func(s string) string {
		var b strings.Builder
		b.WriteByte('<')
		for _, r := range s {
			if r <= 0xFF {
				fmt.Fprintf(&b, "%02X", byte(r))
			} else {
				b.WriteString("3F")
			}
		}
		b.WriteByte('>')
		return b.String()
	}

	makeRGB := func(w, h int) string {
		buf := make([]byte, w*h*3)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				off := (y*w + x) * 3
				buf[off+0] = byte((x * 255) / max(w-1, 1))
				buf[off+1] = byte((y * 255) / max(h-1, 1))
				buf[off+2] = byte((x ^ y) & 0xff)
			}
		}
		return string(buf)
	}

	var objs []string
	addObj := func(body string) int {
		objs = append(objs, body)
		return len(objs)
	}

	// 1: Catalog, 2: Pages, 3: Font (Helvetica WinAnsi),
	// 4: Page 1, 5: Page 1 content, 6: Image 96x80,
	// 7: Page 2, 8: Page 2 content
	rootObj := addObj("<< /Type /Catalog /Pages 2 0 R >>")
	_ = addObj("<< /Type /Pages /Kids [4 0 R 7 0 R] /Count 2 >>")
	_ = addObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")

	_ = addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] " +
		"/Resources << /Font << /F1 3 0 R >> /XObject << /Im1 6 0 R >> >> " +
		"/Contents 5 0 R >>")
	p1Line1 := encodeWinAnsiHex("Atenção: solução rápida e função de organização")
	p1Line2 := encodeWinAnsiHex("Acentos PT-PT: ç ã é õ à â ê í ó ô ú")
	p1Stream := fmt.Sprintf(
		"BT\n/F1 18 Tf\n50 760 Td\n%s Tj\n0 -28 Td\n%s Tj\nET\n"+
			"q 192 0 0 160 50 520 cm /Im1 Do Q\n",
		p1Line1, p1Line2,
	)
	_ = addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(p1Stream), p1Stream))

	rgb := makeRGB(96, 80)
	_ = addObj(fmt.Sprintf(
		"<< /Type /XObject /Subtype /Image /Width 96 /Height 80 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream",
		len(rgb), rgb,
	))

	_ = addObj("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] " +
		"/Resources << /Font << /F1 3 0 R >> >> /Contents 8 0 R >>")
	p2Line := encodeWinAnsiHex("Página 2: verificação de gráficos e informação")
	p2Stream := fmt.Sprintf("BT\n/F1 16 Tf\n50 740 Td\n%s Tj\nET\n", p2Line)
	_ = addObj(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(p2Stream), p2Stream))

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefPos := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", len(objs)+1)
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&out, "trailer\n<<\n/Size %d\n/Root %d 0 R\n>>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, rootObj, xrefPos)
	return out.Bytes()
}

type countingPDFBackend struct {
	inner pdfEngineBackend
	opens atomic.Int32
}

func (c *countingPDFBackend) Open(ctx context.Context, data []byte, password string) (pdfDocBackend, error) {
	c.opens.Add(1)
	return c.inner.Open(ctx, data, password)
}

func (c *countingPDFBackend) Close(ctx context.Context) error {
	if closer, ok := c.inner.(interface{ Close(context.Context) error }); ok {
		return closer.Close(ctx)
	}
	return nil
}

func TestPDFIngestEndToEndRealWASMAndSandbox(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	wsDir := t.TempDir()
	brainDir := filepath.Join(rootDir, "brain", "sess_pdf_e2e")
	mcpDir := filepath.Join(rootDir, "mcp")
	pdfCacheDir := filepath.Join(rootDir, "pdf_cache")
	wazeroCacheDir := filepath.Join(rootDir, "cache", "wazero-pdf")
	for _, d := range []string{brainDir, mcpDir, pdfCacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tools.RegisterProtectedDaemonRoot(rootDir)

	// Write a genuine 2-page PT-PT PDF with an embedded 96x80 raster image.
	pdfPath := filepath.Join(wsDir, "briefing-pt.pdf")
	if err := os.WriteFile(pdfPath, buildSyntheticPTPTTestPDF(), 0o600); err != nil {
		t.Fatalf("write synthetic pdf: %v", err)
	}

	backend := &countingPDFBackend{inner: newWazeroPDFBackend(wazeroCacheDir)}
	svc := newPDFIngestService(rootDir, backend)
	defer func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Errorf("svc.Close failed: %v", err)
		}
	}()

	var sawEffort string
	var sawImageBlocks int
	var sawP1Text, sawP2Text bool
	var sawImgRef bool
	visionClient := &stubVisionClient{
		handler: func(_ context.Context, _ int, req provider.Request) (string, provider.Usage, error) {
			sawEffort = req.Reasoning
			for _, msg := range req.Messages {
				for _, blk := range msg.Content {
					switch b := blk.(type) {
					case provider.ImageBlock:
						if b.MimeType == "image/png" && len(b.Data) > 0 {
							sawImageBlocks++
						}
					case provider.TextBlock:
						if strings.Contains(b.Text, "Atenção") {
							sawP1Text = true
						}
						if strings.Contains(b.Text, "Página 2") {
							sawP2Text = true
						}
						if strings.Contains(b.Text, "images/p001-img01.png") {
							sawImgRef = true
						}
					}
				}
			}
			md := "<!-- page 1 -->\n# Briefing PT-PT\n\nAtenção: solução rápida e função de organização.\nAcentos PT-PT: ç ã é õ à â ê í ó ô ú.\n\n" +
				"> **[Visual — Graphic: Gradient Sample]** (`images/p001-img01.png`, full page: `pages/page-001.png`)\n" +
				"> Embedded 96x80 color gradient figure on page 1.\n\n" +
				"<!-- page 2 -->\n## Página 2\n\nVerificação de gráficos e informação."
			return md, provider.Usage{InputTokens: 320, OutputTokens: 110}, nil
		},
	}

	var totalUsage provider.Usage
	var usageMu sync.Mutex
	onUsage := func(u provider.Usage) {
		usageMu.Lock()
		totalUsage = totalUsage.Add(u)
		usageMu.Unlock()
	}

	newToolsForAccess := func(access string) (*tools.Sandbox, *turnFileChanges, *tools.ReadTool, *tools.WriteTool, *tools.EditTool, *tools.BashTool) {
		sb := tools.NewSandbox(wsDir)
		sb.AllowExtra(brainDir)
		sb.AllowReadOnlyExtra(mcpDir)
		sb.AllowReadOnlyExtra(pdfCacheDir)
		sb.SetInteractivePolicy(access, nil)
		if access != "full" {
			sb.Lock()
		}
		tfc := beginTurnTracking(wsDir, 1, brainDir)
		pdfFn := func(ctx context.Context, absPath string, progress func(string)) (tools.PDFIngestResult, error) {
			return svc.Ingest(ctx, absPath, PDFIngestCallOpts{
				Client:    visionClient,
				Model:     provider.Model{ID: "claude-opus-e2e", Reasoning: true, InputModalities: []string{"text", "image"}},
				ModelID:   "claude-opus-e2e",
				SessionID: "sess_pdf_e2e",
				OnUsage:   onUsage,
				Progress:  progress,
			})
		}
		rt := &tools.ReadTool{CWD: wsDir, Sandbox: sb, Changes: tfc.tracker, BrainDir: brainDir, PDFIngest: pdfFn}
		wt := &tools.WriteTool{CWD: wsDir, Sandbox: sb, Changes: tfc.tracker, BrainDir: brainDir}
		et := &tools.EditTool{CWD: wsDir, Sandbox: sb, Changes: tfc.tracker, BrainDir: brainDir}
		bt := &tools.BashTool{CWD: wsDir, Sandbox: sb, BrainDir: brainDir}
		return sb, tfc, rt, wt, et, bt
	}

	// 1. First read(briefing-pt.pdf) -> real PDFium WASM render + image extraction + vision batch subagent.
	_, tfc1, readToolAuto, _, _, _ := newToolsForAccess("auto")
	var progMu sync.Mutex
	var progressMsgs []string
	args1, _ := json.Marshal(map[string]any{"path": "briefing-pt.pdf"})
	res1, err := readToolAuto.Execute(context.Background(), args1, func(s string) {
		if s == "" {
			return
		}
		progMu.Lock()
		progressMsgs = append(progressMsgs, s)
		progMu.Unlock()
	})
	if err != nil {
		t.Fatalf("first read(briefing-pt.pdf) failed: %v", err)
	}
	if backend.opens.Load() != 1 {
		t.Fatalf("expected 1 real WASM Open call, got %d", backend.opens.Load())
	}
	if visionClient.callCount() != 1 {
		t.Fatalf("expected 1 vision LLM call, got %d", visionClient.callCount())
	}
	if sawEffort != "medium" {
		t.Fatalf("vision subagent effort = %q, want medium", sawEffort)
	}
	if sawImageBlocks != 2 {
		t.Fatalf("expected 2 real rendered page PNG ImageBlocks in vision batch, got %d", sawImageBlocks)
	}
	if !sawP1Text || !sawP2Text {
		t.Fatalf("vision batch missing real PDFium-extracted Portuguese native text grounding (p1=%v p2=%v)", sawP1Text, sawP2Text)
	}
	if !sawImgRef {
		t.Fatalf("vision batch missing real extracted raster image reference images/p001-img01.png")
	}
	if tfc1.tracker.Count() != 0 {
		t.Fatalf("reading PDF must not create change tracking entries, got %d", tfc1.tracker.Count())
	}
	usageMu.Lock()
	gotTokens := totalUsage.InputTokens + totalUsage.OutputTokens
	usageMu.Unlock()
	if gotTokens != 430 {
		t.Fatalf("expected subagent usage forwarded (430 tokens), got %d", gotTokens)
	}

	det1, ok := res1.Details.(map[string]any)
	if !ok {
		t.Fatalf("expected map details from PDF read, got %T", res1.Details)
	}
	cacheDir, _ := det1["cache_dir"].(string)
	shaHex, _ := det1["sha256"].(string)
	if det1["kind"] != "pdf_ingest" || det1["mode"] != "vision" || det1["cache"] != "miss" || cacheDir == "" || shaHex == "" {
		t.Fatalf("unexpected PDF read details: %+v", det1)
	}
	if !strings.HasPrefix(filepath.Clean(cacheDir), filepath.Clean(pdfCacheDir)) {
		t.Fatalf("cacheDir %q not under pdfCacheDir %q", cacheDir, pdfCacheDir)
	}

	// Verify progress lines emitted.
	joinedProg := strings.Join(progressMsgs, "\n")
	for _, want := range []string{"PDF · rendering 1/2", "PDF · rendering 2/2", "PDF · transcribing 1-2/2"} {
		if !strings.Contains(joinedProg, want) {
			t.Fatalf("missing progress %q in %q", want, joinedProg)
		}
	}

	// Verify all expected cache files + integrity.json + wazero compilation cache location.
	for _, rel := range []string{
		"integrity.json",
		"index.md",
		"content.md",
		"images/p001-img01.png",
		"pages/page-001.png",
		"pages/page-002.png",
	} {
		st, statErr := os.Stat(filepath.Join(cacheDir, filepath.FromSlash(rel)))
		if statErr != nil || st.Size() == 0 {
			t.Fatalf("expected non-empty cached file %s: err=%v", rel, statErr)
		}
	}
	if _, err := verifyPDFCacheDir(cacheDir, shaHex); err != nil {
		t.Fatalf("verifyPDFCacheDir failed on real WASM cache: %v", err)
	}
	if entries, err := os.ReadDir(wazeroCacheDir); err != nil || len(entries) == 0 {
		t.Fatalf("expected wazero compilation cache populated at %s: entries=%d err=%v", wazeroCacheDir, len(entries), err)
	}

	indexPath := filepath.Join(cacheDir, "index.md")
	contentPath := filepath.Join(cacheDir, "content.md")
	imgPath := filepath.Join(cacheDir, "images", "p001-img01.png")

	// 2. Normal read(index.md), read(content.md), and read(images/...) succeed in
	//    BOTH jailed "auto" AND "full" mode with ZERO approval prompts and ZERO change balloons.
	for _, access := range []string{"auto", "full"} {
		_, tfc, rt, _, _, _ := newToolsForAccess(access)
		for _, target := range []string{indexPath, contentPath, imgPath} {
			rawArgs, _ := json.Marshal(map[string]any{"path": target})
			ev := tools.EvaluateToolCallWithRoots("read", rawArgs, access, wsDir, brainDir, false, nil, []string{mcpDir, pdfCacheDir}, nil)
			if ev.Verdict != tools.VerdictAllow {
				t.Fatalf("mode=%s read(%s) verdict=%v, want VerdictAllow (zero approval prompt); meta=%+v", access, target, ev.Verdict, ev.Meta)
			}
			out, execErr := rt.Execute(context.Background(), rawArgs, nil)
			if execErr != nil {
				t.Fatalf("mode=%s ReadTool(%s) failed: %v", access, target, execErr)
			}
			if target == imgPath {
				hasImg := false
				for _, blk := range out.Content {
					if ib, ok := blk.(provider.ImageBlock); ok && len(ib.Data) > 0 {
						hasImg = true
					}
				}
				if !hasImg {
					t.Fatalf("mode=%s ReadTool(%s) did not return ImageBlock", access, target)
				}
			} else if target == contentPath {
				var txt strings.Builder
				for _, blk := range out.Content {
					if tb, ok := blk.(provider.TextBlock); ok {
						txt.WriteString(tb.Text)
					}
				}
				if !strings.Contains(txt.String(), "Atenção: solução rápida") || !strings.Contains(txt.String(), "images/p001-img01.png") {
					t.Fatalf("mode=%s content.md missing expected PT-PT transcription:\n%s", access, txt.String())
				}
			}
		}
		if tfc.tracker.Count() != 0 {
			t.Fatalf("mode=%s reading pdf_cache files must produce 0 change balloons, got %d", access, tfc.tracker.Count())
		}
	}

	// 3. Attempting write / edit / bash rm inside <rootDir>/pdf_cache/... is HARD-DENIED in ALL modes (including "full")!
	for _, access := range []string{"ask", "auto", "full"} {
		_, _, _, wt, et, bt := newToolsForAccess(access)

		writeArgs, _ := json.Marshal(map[string]any{"path": indexPath, "content": "tampered"})
		if ev := tools.EvaluateToolCallWithRoots("write", writeArgs, access, wsDir, brainDir, false, nil, []string{mcpDir, pdfCacheDir}, nil); ev.Verdict != tools.VerdictDeny {
			t.Fatalf("mode=%s write policy inside pdf_cache = %v, want VerdictDeny", access, ev.Verdict)
		}
		if _, werr := wt.Execute(context.Background(), writeArgs, nil); werr == nil {
			t.Fatalf("mode=%s WriteTool inside pdf_cache MUST be hard-denied", access)
		}

		editArgs, _ := json.Marshal(map[string]any{"path": indexPath, "old_string": "Briefing", "new_string": "Tampered"})
		if ev := tools.EvaluateToolCallWithRoots("edit", editArgs, access, wsDir, brainDir, false, nil, []string{mcpDir, pdfCacheDir}, nil); ev.Verdict != tools.VerdictDeny {
			t.Fatalf("mode=%s edit policy inside pdf_cache = %v, want VerdictDeny", access, ev.Verdict)
		}
		if _, eerr := et.Execute(context.Background(), editArgs, nil); eerr == nil {
			t.Fatalf("mode=%s EditTool inside pdf_cache MUST be hard-denied", access)
		}

		rmCmd := fmt.Sprintf("rm -f %q", filepath.ToSlash(indexPath))
		bashArgs, _ := json.Marshal(map[string]any{"command": rmCmd, "summary": "Delete cached PDF index"})
		if ev := tools.EvaluateToolCallWithRoots("bash", bashArgs, access, wsDir, brainDir, false, nil, []string{mcpDir, pdfCacheDir}, nil); ev.Verdict != tools.VerdictDeny {
			t.Fatalf("mode=%s bash rm policy inside pdf_cache = %v, want VerdictDeny (meta=%+v)", access, ev.Verdict, ev.Meta)
		}
		resBash, berr := bt.Execute(context.Background(), bashArgs, nil)
		// BashTool either errors directly (CheckCommand/jail) or returns a non-zero exit with index.md intact.
		if berr == nil {
			if _, statErr := os.Stat(indexPath); statErr != nil {
				t.Fatalf("mode=%s bash rm deleted protected pdf_cache file! res=%+v", access, resBash)
			}
		}
	}
	if _, err := verifyPDFCacheDir(cacheDir, shaHex); err != nil {
		t.Fatalf("pdf_cache integrity damaged after write/edit/bash-rm attempts: %v", err)
	}

	// 4. Second read(briefing-pt.pdf) -> instant cache HIT (0 additional WASM renders, 0 additional LLM calls).
	res2, err := readToolAuto.Execute(context.Background(), args1, nil)
	if err != nil {
		t.Fatalf("second read(briefing-pt.pdf) failed: %v", err)
	}
	det2, _ := res2.Details.(map[string]any)
	if det2["cache"] != "hit" || det2["mode"] != "vision" {
		t.Fatalf("expected instant vision cache hit on second read, got %+v", det2)
	}
	if backend.opens.Load() != 1 {
		t.Fatalf("expected 0 additional WASM opens on cache hit (total=1), got %d", backend.opens.Load())
	}
	if visionClient.callCount() != 1 {
		t.Fatalf("expected 0 additional LLM calls on cache hit (total=1), got %d", visionClient.callCount())
	}

	// 5. RunDiskGC sweeps orphaned pdf_tmp staging dirs while preserving <rootDir>/cache/wazero-pdf and fresh pdf_cache.
	orphanTmp := filepath.Join(svc.TmpRoot(), "orphan-stage-dir")
	if err := os.MkdirAll(orphanTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(orphanTmp, oldTime, oldTime)

	gcStats, err := sessionstore.RunDiskGC(context.Background(), rootDir, rootDir, sessionstore.GCPolicy{
		PDFCacheDir:     svc.CacheRoot(),
		PDFTmpDir:       svc.TmpRoot(),
		ActivePDFHashes: svc.ActiveHashes,
	})
	if err != nil {
		t.Fatalf("RunDiskGC failed: %v", err)
	}
	if gcStats.DeletedPDFTmps != 1 {
		t.Fatalf("expected 1 orphaned pdf_tmp deleted, got %+v", gcStats)
	}
	if entries, err := os.ReadDir(wazeroCacheDir); err != nil || len(entries) == 0 {
		t.Fatalf("RunDiskGC must NEVER delete <rootDir>/cache/wazero-pdf: entries=%d err=%v", len(entries), err)
	}
	if _, err := verifyPDFCacheDir(cacheDir, shaHex); err != nil {
		t.Fatalf("fresh pdf_cache entry damaged by RunDiskGC: %v", err)
	}
}

func TestPDFDaemonWiringSkillPolicyActorApprovalAndWatchdog(t *testing.T) {
	skillRegistry().initFrom(t.TempDir())
	rootDir := t.TempDir()
	wsDir := t.TempDir()
	brainDir := filepath.Join(rootDir, "brain", "sess_pdf_wiring")
	mcpDir := filepath.Join(rootDir, "mcp")
	pdfCacheDir := filepath.Join(rootDir, "pdf_cache")
	for _, d := range []string{brainDir, mcpDir, pdfCacheDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tools.RegisterProtectedDaemonRoot(rootDir)

	mcpFile := filepath.Join(mcpDir, "srv", "tool.json")
	pdfFile := filepath.Join(pdfCacheDir, strings.Repeat("a", 64), "index.md")
	for p, body := range map[string]string{mcpFile: `{"name":"t"}`, pdfFile: "# Index\n"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Latent bug fix: applySandboxSkillPolicy with netDenied=true and readDenied=false
	//    MUST keep BOTH mcpCacheDir and pdfCacheDir readable while hard-denying writes.
	sb := tools.NewSandbox(wsDir)
	sb.AllowExtra(brainDir)
	sb.AllowReadOnlyExtra(mcpDir)
	sb.AllowReadOnlyExtra(pdfCacheDir)
	w := &turnBridge{
		env: workerEnv{
			actorID:  "sess_pdf_wiring",
			rootDir:  rootDir,
			brainDir: func(string) string { return brainDir },
		},
		sessionCWD:  wsDir,
		brainDir:    brainDir,
		mcpCacheDir: mcpDir,
		pdfCacheDir: pdfCacheDir,
		sandbox:     sb,
		skillEff: skills.Effective{
			Mode: "agentic",
			Chain: []skills.Skill{
				{
					Name: "offline_reader",
					Permissions: map[string]skills.PermSpec{
						"read":       {Policy: skills.PolicyYolo},
						"fetch_url":  {Policy: skills.PolicyDeny},
						"web_search": {Policy: skills.PolicyDeny},
					},
				},
			},
		},
		snap: workerSnapshot{
			options: SessionOptions{Mode: "agentic", Access: "auto"},
		},
	}
	w.applySandboxSkillPolicy()

	if err := sb.CheckReadPath(mcpFile); err != nil {
		t.Fatalf("net-denied skill must still allow reading mcpCacheDir: %v", err)
	}
	if err := sb.CheckReadPath(pdfFile); err != nil {
		t.Fatalf("net-denied skill must still allow reading pdfCacheDir: %v", err)
	}
	if err := sb.CheckWritePath(mcpFile); err == nil {
		t.Fatalf("mcpCacheDir must remain write-denied under net-denied skill")
	}
	if err := sb.CheckWritePath(pdfFile); err == nil {
		t.Fatalf("pdfCacheDir must remain write-denied under net-denied skill")
	}

	// 2. sessionActor.pdfCacheDir() + onWorkerApprovalReq pre-tool evaluation.
	st := newDiskStore(rootDir)
	rec := &SessionRecord{
		ID:      "sess_pdf_actor",
		CWD:     wsDir,
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		Skills:  map[string]skills.SessionSkill{"build": {Active: true, Priority: 1}},
	}
	act := newSessionActor(rec.ID, rec, st, func(any) {}, nil, nil)
	act.state = stateRunning
	act.gen = 1
	act.supCfg = &configCell{}
	act.supCfg.store(defaultConfig())
	if act.pdfCacheDir() != pdfCacheDir {
		t.Fatalf("sessionActor.pdfCacheDir() = %q, want %q", act.pdfCacheDir(), pdfCacheDir)
	}

	readReply := make(chan approvalOutcome, 1)
	readArgs, _ := json.Marshal(map[string]any{"path": pdfFile})
	act.onWorkerApprovalReq(workerApprovalReqMsg{
		gen:   1,
		id:    "req-read-pdf-cache",
		tool:  "read",
		args:  readArgs,
		reply: readReply,
	})
	if out := <-readReply; !out.approved {
		t.Fatalf("sessionActor must auto-approve read inside pdf_cache without human prompt: %+v", out)
	}

	for _, access := range []string{"auto", "full"} {
		act.rec.Options.Access = access
		writeReply := make(chan approvalOutcome, 1)
		writeArgs, _ := json.Marshal(map[string]any{"path": pdfFile, "content": "nope"})
		act.onWorkerApprovalReq(workerApprovalReqMsg{
			gen:   1,
			id:    "req-write-pdf-cache-" + access,
			tool:  "write",
			args:  writeArgs,
			reply: writeReply,
		})
		if out := <-writeReply; out.approved || out.decision != "deny" {
			t.Fatalf("sessionActor mode=%s must hard-deny write inside pdf_cache: %+v", access, out)
		}
	}

	// 3. turnBridge.handleEvent extends watchdog wait to >= tuneWaitProvider on read
	//    start + progress, emits tool_progress for non-empty status, and suppresses "" heartbeats.
	inbox := make(chan Envelope, 64)
	wb := &turnBridge{
		env: workerEnv{
			actorID: "sess_pdf_wd",
			inbox:   inbox,
			done:    make(chan struct{}),
		},
		live: &liveTracker{},
		snap: workerSnapshot{gen: 1, epoch: 1, turnIndex: 1},
	}

	beforeStart := time.Now()
	wb.handleEvent(core.EvToolExecutionStart{ID: "tc_pdf", Name: "read", StartedAt: beforeStart.UnixMilli()})
	wb.handleEvent(core.EvToolProgress{ID: "tc_pdf", Text: "PDF · rendering 1/2"})
	wb.handleEvent(core.EvToolProgress{ID: "tc_pdf", Text: ""})

	// Check emitted workerEmitMsg events AND workerWaitMsg deadlines on inbox.
	var sawProgress string
	progressCount := 0
	var maxWaitUntil int64
	for len(inbox) > 0 {
		env := <-inbox
		switch msg := env.Payload.(type) {
		case workerWaitMsg:
			if msg.op == "tool" && msg.until > maxWaitUntil {
				maxWaitUntil = msg.until
			}
		case workerEmitMsg:
			if m, ok := msg.event.(map[string]any); ok {
				if inner, _ := m["event"].(map[string]any); inner != nil && inner["type"] == "tool_progress" {
					progressCount++
					sawProgress, _ = inner["text"].(string)
				}
			}
		}
	}
	if progressCount != 1 || sawProgress != "PDF · rendering 1/2" {
		t.Fatalf("expected exactly 1 non-empty tool_progress event 'PDF · rendering 1/2', got count=%d text=%q", progressCount, sawProgress)
	}
	minExpected := beforeStart.Add(tuneWaitProvider - 2*time.Second).UnixMilli()
	if maxWaitUntil < minExpected {
		t.Fatalf("expected read PDF progress wait deadline >= %d (tuneWaitProvider=%s), got %d", minExpected, tuneWaitProvider, maxWaitUntil)
	}
}
