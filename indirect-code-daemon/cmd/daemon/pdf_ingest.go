package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/pdf"
	"indirect/indirect-code-daemon/packages/provider"
)

const (
	pdfIntegritySchemaVersion = 1
	pdfRenderMaxDim           = 1568
	pdfExtractMinDim          = 64
	pdfSmallDocMaxPages       = 15
	pdfDefaultChunkPages      = 8
	pdfDenseChunkPages        = 6
	pdfDenseAvgPNGBytes       = 600 * 1024
	pdfMaxConcurrentBatches   = 2
	pdfVisionUnsupportedTTL   = 10 * time.Minute
	pdfHeartbeatInterval      = 2 * time.Second
	pdfLowTextDensityChars    = 20
	pdfBatchCallTimeout       = 4 * time.Minute
	pdfMaxTransientRetries    = 2
	pdfRetryBaseDelay         = 1 * time.Second
	pdfMaxNativeTextPerPage   = 24 * 1024
)

const pdfVisionSystemPrompt = `You are a meticulous PDF document transcription subagent producing clean, faithful Markdown for an autonomous engineering assistant.

Rules:
- Transcribe EVERY provided page in exact page order. Start each page with an exact HTML comment header: <!-- page N --> (using the 1-based page number).
- Preserve ALL text verbatim: headings, paragraphs, bullet/numbered lists, footnotes, exact numbers, currencies, dates, identifiers, equations, URLs, code snippets, and structured Markdown tables.
- Cross-check the attached native extracted text for exact spelling, accents, numbers, and URLs, and rely on the rendered page image for visual structure, multi-column reading order, tables, headers/footers, and any text embedded in graphics or scans.
- RICH INLINE VISUAL MARKERS: For every meaningful visual element (chart, graph, diagram, flowchart, schematic, 3D model/render, photo, product illustration, map, infographic, UI screenshot), insert a descriptive Markdown blockquote right where it appears in the reading flow. Describe what is shown thoroughly (visual type, title, axes/units/data points/trends for charts; components and relationships for diagrams; subject, geometry, colors, callouts, and labels for photos or 3D renders) and cite the exact relative file path(s) from the page's asset inventory — e.g.:
  > **[Visual — Chart: Title]** (` + "`images/p003-img01.png`" + `, full page: ` + "`pages/page-003.png`" + `)
  > Detailed description of values, labels, layout, and key takeaways.
  If a visual has no separate extracted raster file in images/, cite its rendered page path (` + "`pages/page-NNN.png`" + `).
- Do NOT summarize away paragraphs, omit sections, or add conversational preamble or closing remarks. Output ONLY the Markdown transcription.`

// Decoupled backend interfaces wired to packages/pdf.Engine during integration.
type pdfExtractedImage struct {
	PageIndex int
	Index     int
	Width     int
	Height    int
	SHA256    string
	PNG       []byte
}

type pdfRenderedPage struct {
	PageIndex int
	Width     int
	Height    int
	PNG       []byte
}

type pdfDocBackend interface {
	PageCount() int
	RenderPagePNG(ctx context.Context, pageIdx int, maxDim int) (pdfRenderedPage, error)
	RenderPageRegionPNG(ctx context.Context, pageIdx int, region *pdf.PageRegion, maxDim int, maxDPI float64) (*pdf.RenderedPageRegion, error)
	ExtractPageImages(ctx context.Context, pageIdx int, minDim int) ([]pdfExtractedImage, error)
	ExtractPageText(ctx context.Context, pageIdx int) (string, error)
	Close(ctx context.Context) error
}

type pdfEngineBackend interface {
	Open(ctx context.Context, data []byte, password string) (pdfDocBackend, error)
}

type wazeroPDFDoc struct {
	doc pdf.Document
}

func (d *wazeroPDFDoc) PageCount() int {
	return d.doc.PageCount()
}

func (d *wazeroPDFDoc) RenderPagePNG(ctx context.Context, pageIdx int, maxDim int) (pdfRenderedPage, error) {
	rp, err := d.doc.RenderPagePNG(ctx, pageIdx, maxDim)
	if err != nil {
		return pdfRenderedPage{}, err
	}
	return pdfRenderedPage{
		PageIndex: rp.PageIndex,
		Width:     rp.Width,
		Height:    rp.Height,
		PNG:       rp.PNG,
	}, nil
}

func (d *wazeroPDFDoc) RenderPageRegionPNG(ctx context.Context, pageIdx int, region *pdf.PageRegion, maxDim int, maxDPI float64) (*pdf.RenderedPageRegion, error) {
	return d.doc.RenderPageRegionPNG(ctx, pageIdx, region, maxDim, maxDPI)
}

func (d *wazeroPDFDoc) ExtractPageImages(ctx context.Context, pageIdx int, minDim int) ([]pdfExtractedImage, error) {
	imgs, err := d.doc.ExtractPageImages(ctx, pageIdx, minDim)
	if err != nil {
		return nil, err
	}
	out := make([]pdfExtractedImage, 0, len(imgs))
	for _, img := range imgs {
		out = append(out, pdfExtractedImage{
			PageIndex: img.PageIndex,
			Index:     img.Index,
			Width:     img.Width,
			Height:    img.Height,
			SHA256:    img.SHA256,
			PNG:       img.PNG,
		})
	}
	return out, nil
}

func (d *wazeroPDFDoc) ExtractPageText(ctx context.Context, pageIdx int) (string, error) {
	return d.doc.ExtractPageText(ctx, pageIdx)
}

func (d *wazeroPDFDoc) Close(ctx context.Context) error {
	return d.doc.Close(ctx)
}

// wazeroPDFBackend adapts packages/pdf.Engine to pdfEngineBackend with lazy
// initialization and clean shutdown. Compilation cache is stored separately
// from pdf_tmp (e.g. <rootDir>/cache/wazero-pdf) so pdf_tmp GC never touches it.
type wazeroPDFBackend struct {
	cacheDir string

	mu     sync.Mutex
	closed bool
	engine *pdf.Engine
}

func newWazeroPDFBackend(cacheDir string) *wazeroPDFBackend {
	return &wazeroPDFBackend{cacheDir: cacheDir}
}

func (b *wazeroPDFBackend) ensureEngine() (*pdf.Engine, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("pdf engine is closed")
	}
	if b.engine != nil {
		return b.engine, nil
	}
	eng, err := pdf.NewEngine(pdf.EngineOptions{CacheDir: b.cacheDir})
	if err != nil && b.cacheDir != "" {
		// Fall back to in-memory compilation cache if cacheDir is unwritable.
		eng, err = pdf.NewEngine(pdf.EngineOptions{})
	}
	if err != nil {
		return nil, err
	}
	b.engine = eng
	return eng, nil
}

func (b *wazeroPDFBackend) Open(ctx context.Context, data []byte, password string) (pdfDocBackend, error) {
	eng, err := b.ensureEngine()
	if err != nil {
		return nil, err
	}
	doc, err := eng.Open(ctx, data, password)
	if err != nil {
		return nil, err
	}
	return &wazeroPDFDoc{doc: doc}, nil
}

func (b *wazeroPDFBackend) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	eng := b.engine
	b.engine = nil
	b.mu.Unlock()
	if eng != nil {
		return eng.Close(ctx)
	}
	return nil
}

// PDFIngestCallOpts supplies the caller's model configuration and hooks for
// native PDF ingestion.
type PDFIngestCallOpts struct {
	Client    provider.Client
	Model     provider.Model
	ModelID   string
	SessionID string
	Password  string
	OnUsage   func(provider.Usage)
	Progress  func(string)
}

type pdfIntegrityFile struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	Kind        string `json:"kind,omitempty"`
	PageRange   string `json:"pageRange,omitempty"`
	Description string `json:"description,omitempty"`
}

type pdfIntegrityManifest struct {
	SchemaVersion int                `json:"schemaVersion"`
	SourceSHA256  string             `json:"sourceSha256"`
	SourceBytes   int64              `json:"sourceBytes"`
	SourceName    string             `json:"sourceName"`
	Mode          string             `json:"mode"` // "vision" | "text"
	ModelID       string             `json:"modelId,omitempty"`
	PageCount     int                `json:"pageCount"`
	ChunkSize     int                `json:"chunkSize"`
	Warning       string             `json:"warning,omitempty"`
	CreatedAt     string             `json:"createdAt"`
	Files         []pdfIntegrityFile `json:"files"`
}

type pdfFlightWaiter struct {
	cbMu     sync.Mutex
	detached bool
	progress func(string)
}

func (w *pdfFlightWaiter) notify(msg string) {
	if w == nil || w.progress == nil {
		return
	}
	w.cbMu.Lock()
	if !w.detached {
		w.progress(msg)
	}
	w.cbMu.Unlock()
}

func (w *pdfFlightWaiter) detach() {
	if w == nil {
		return
	}
	w.cbMu.Lock()
	w.detached = true
	w.cbMu.Unlock()
}

type pdfFlight struct {
	sha256       string
	wantVision   bool
	flightCtx    context.Context
	flightCancel context.CancelFunc
	done         chan struct{}

	mu           sync.Mutex
	waiters      map[int]*pdfFlightWaiter
	nextWaiterID int
	cancelled    bool
	lastProgress time.Time
	res          tools.PDFIngestResult
	err          error
}

func (f *pdfFlight) emitProgress(msg string) {
	f.mu.Lock()
	f.lastProgress = time.Now()
	waiters := make([]*pdfFlightWaiter, 0, len(f.waiters))
	for _, w := range f.waiters {
		if w != nil && w.progress != nil {
			waiters = append(waiters, w)
		}
	}
	f.mu.Unlock()
	for _, w := range waiters {
		w.notify(msg)
	}
}

func (f *pdfFlight) emitHeartbeatIfIdle(interval time.Duration) {
	f.mu.Lock()
	if !f.lastProgress.IsZero() && time.Since(f.lastProgress) < interval {
		f.mu.Unlock()
		return
	}
	f.lastProgress = time.Now()
	waiters := make([]*pdfFlightWaiter, 0, len(f.waiters))
	for _, w := range f.waiters {
		if w != nil && w.progress != nil {
			waiters = append(waiters, w)
		}
	}
	f.mu.Unlock()
	for _, w := range waiters {
		w.notify("")
	}
}

// pdfIngestService manages content-addressed PDF extraction, integrity
// verification, ref-counted single-flight coordination, and paginated
// vision/text transcription.
type pdfIngestService struct {
	rootDir string
	engine  pdfEngineBackend

	// Overridable timings for unit tests.
	heartbeatInterval time.Duration
	unsupportedTTL    time.Duration
	batchTimeout      time.Duration
	retryBaseDelay    time.Duration
	nowFn             func() time.Time

	mu             sync.Mutex
	flights        map[string]*pdfFlight
	unsupportedMod map[string]time.Time
}

func newPDFIngestService(rootDir string, engine pdfEngineBackend) *pdfIngestService {
	svc := &pdfIngestService{
		rootDir:           rootDir,
		engine:            engine,
		heartbeatInterval: pdfHeartbeatInterval,
		unsupportedTTL:    pdfVisionUnsupportedTTL,
		batchTimeout:      pdfBatchCallTimeout,
		retryBaseDelay:    pdfRetryBaseDelay,
		nowFn:             time.Now,
		flights:           make(map[string]*pdfFlight),
		unsupportedMod:    make(map[string]time.Time),
	}
	if rootDir != "" {
		_ = os.MkdirAll(svc.CacheRoot(), 0o700)
		_ = os.MkdirAll(svc.TmpRoot(), 0o700)
	}
	return svc
}

func (s *pdfIngestService) CacheRoot() string {
	return filepath.Join(s.rootDir, "pdf_cache")
}

func (s *pdfIngestService) TmpRoot() string {
	return filepath.Join(s.rootDir, "pdf_tmp")
}

// Close cancels active PDF ingestion flights and shuts down the PDF engine backend.
func (s *pdfIngestService) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	flights := make([]*pdfFlight, 0, len(s.flights))
	for _, f := range s.flights {
		flights = append(flights, f)
	}
	s.mu.Unlock()

	for _, f := range flights {
		f.mu.Lock()
		f.cancelled = true
		cancel := f.flightCancel
		f.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	for _, f := range flights {
		select {
		case <-f.done:
		case <-ctx.Done():
		}
	}
	if closer, ok := s.engine.(interface{ Close(context.Context) error }); ok {
		return closer.Close(ctx)
	}
	return nil
}

// ActiveHashes returns a snapshot of SHA-256 keys currently in flight so
// sessionstore disk GC skips active entries and their staging directories.
func (s *pdfIngestService) ActiveHashes() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.flights) == 0 {
		return nil
	}
	out := make(map[string]bool, len(s.flights))
	for h := range s.flights {
		out[h] = true
	}
	return out
}

func (s *pdfIngestService) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *pdfIngestService) effectiveHeartbeatInterval() time.Duration {
	if s.heartbeatInterval > 0 {
		return s.heartbeatInterval
	}
	return pdfHeartbeatInterval
}

func (s *pdfIngestService) effectiveUnsupportedTTL() time.Duration {
	if s.unsupportedTTL > 0 {
		return s.unsupportedTTL
	}
	return pdfVisionUnsupportedTTL
}

func (s *pdfIngestService) effectiveBatchTimeout() time.Duration {
	if s.batchTimeout > 0 {
		return s.batchTimeout
	}
	return pdfBatchCallTimeout
}

func (s *pdfIngestService) effectiveRetryBaseDelay() time.Duration {
	if s.retryBaseDelay > 0 {
		return s.retryBaseDelay
	}
	return pdfRetryBaseDelay
}

func (s *pdfIngestService) effectiveModelID(opts PDFIngestCallOpts) string {
	if id := strings.TrimSpace(opts.ModelID); id != "" {
		return id
	}
	return strings.TrimSpace(opts.Model.ID)
}

func (s *pdfIngestService) shouldAttemptVision(model provider.Model, modelID string, client provider.Client) bool {
	if client == nil || strings.TrimSpace(modelID) == "" {
		return false
	}
	known, supported := model.SupportsVision()
	if known && !supported {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if exp, ok := s.unsupportedMod[modelID]; ok {
		if s.now().Before(exp) {
			return false
		}
		delete(s.unsupportedMod, modelID)
	}
	return true
}

func (s *pdfIngestService) markVisionUnsupported(modelID string) {
	if strings.TrimSpace(modelID) == "" {
		return
	}
	s.mu.Lock()
	s.unsupportedMod[modelID] = s.now().Add(s.effectiveUnsupportedTTL())
	s.mu.Unlock()
}

// RenderPage renders a 1-based page (or normalized 0.0..1.0 region on that page)
// of the PDF at absPath directly from PDF vector primitives at high DPI.
func (s *pdfIngestService) RenderPage(ctx context.Context, absPath string, page int, region *tools.ImageRegion) (*tools.PDFPageRenderResult, error) {
	if s == nil || s.engine == nil {
		return nil, errors.New("pdf engine unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if page < 1 {
		return nil, fmt.Errorf("page must be a 1-based positive integer (got %d)", page)
	}
	var pdfRegion *pdf.PageRegion
	if region != nil {
		x1, y1, x2, y2, err := tools.ValidateNormalizedRegion(region)
		if err != nil {
			return nil, err
		}
		pdfRegion = &pdf.PageRegion{X1: x1, Y1: y1, X2: x2, Y2: y2}
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", filepath.Base(absPath))
	}
	if info.Size() > tools.MaxPDFIngestBytes {
		return nil, fmt.Errorf("%s is %.1f MiB (exceeds 250 MiB PDF limit)", filepath.Base(absPath), float64(info.Size())/(1024*1024))
	}

	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, tools.MaxPDFIngestBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > tools.MaxPDFIngestBytes {
		return nil, fmt.Errorf("%s exceeds 250 MiB PDF limit", filepath.Base(absPath))
	}
	headLen := min(len(data), 1024)
	if !bytes.Contains(data[:headLen], []byte("%PDF-")) {
		return nil, fmt.Errorf("%s does not contain a valid %%PDF- header", filepath.Base(absPath))
	}

	doc, err := s.engine.Open(ctx, data, "")
	if err != nil {
		return nil, err
	}
	defer doc.Close(context.Background())

	pageCount := doc.PageCount()
	if page > pageCount {
		return nil, fmt.Errorf("page %d out of range (%s has %d pages)", page, filepath.Base(absPath), pageCount)
	}

	rendered, err := doc.RenderPageRegionPNG(ctx, page-1, pdfRegion, pdfRenderMaxDim, 600.0)
	if err != nil {
		return nil, fmt.Errorf("render %s page %d: %w", filepath.Base(absPath), page, err)
	}
	return &tools.PDFPageRenderResult{
		PNG:        rendered.PNG,
		Width:      rendered.Width,
		Height:     rendered.Height,
		FullWidth:  rendered.FullWidth,
		FullHeight: rendered.FullHeight,
		DPI:        rendered.DPI,
		PageCount:  rendered.PageCount,
		PageNumber: rendered.PageNumber,
	}, nil
}

// Ingest ensures absPath is extracted and verified in <rootDir>/pdf_cache/<sha256>
// and returns the structured cache manifest for ReadTool.
func (s *pdfIngestService) Ingest(ctx context.Context, absPath string, opts PDFIngestCallOpts) (tools.PDFIngestResult, error) {
	if err := ctx.Err(); err != nil {
		return tools.PDFIngestResult{}, err
	}
	if strings.TrimSpace(s.rootDir) == "" {
		return tools.PDFIngestResult{}, errors.New("pdf ingest service has no root directory")
	}

	sourceSHA, sourceBytes, err := hashPDFFile(absPath)
	if err != nil {
		return tools.PDFIngestResult{}, err
	}
	sourceName := filepath.Base(absPath)
	modelID := s.effectiveModelID(opts)
	opts.ModelID = modelID

	// At most 2–3 iterations: e.g. waiting for a cancelled flight to finish
	// unwinding, or joining a text-only flight and then upgrading to vision.
	for attempt := 0; attempt < 4; attempt++ {
		if err := ctx.Err(); err != nil {
			return tools.PDFIngestResult{}, err
		}
		wantVision := s.shouldAttemptVision(opts.Model, modelID, opts.Client)

		s.mu.Lock()
		existing, active := s.flights[sourceSHA]
		if active {
			existing.mu.Lock()
			isCancelled := existing.cancelled
			var waiterID int
			if !isCancelled {
				waiterID = existing.nextWaiterID
				existing.nextWaiterID++
				existing.waiters[waiterID] = &pdfFlightWaiter{progress: opts.Progress}
			}
			existing.mu.Unlock()
			s.mu.Unlock()

			if isCancelled {
				// Previous flight is winding down after all its waiters cancelled;
				// wait for cleanup and start a clean flight.
				select {
				case <-existing.done:
					continue
				case <-ctx.Done():
					return tools.PDFIngestResult{}, ctx.Err()
				}
			}

			res, err := s.waitForFlight(ctx, existing, waiterID)
			if err != nil {
				return tools.PDFIngestResult{}, err
			}
			// If we joined a text-only flight but our caller is vision-capable
			// (and not memoized unsupported), loop once to monotonically upgrade.
			if res.Mode == "text" && s.shouldAttemptVision(opts.Model, modelID, opts.Client) {
				continue
			}
			// Attached waiters share the initiator's in-flight ingest/upgrade
			// without starting a new render/LLM job; distinguish them from the
			// initiator ("miss"/"upgraded") while preserving plain cache "hit".
			if res.CacheStatus == "miss" || res.CacheStatus == "upgraded" {
				res.CacheStatus = "coalesced"
			}
			return res, nil
		}

		// Start a new single-flight entry for this SHA-256.
		fCtx, fCancel := context.WithCancel(context.Background())
		f := &pdfFlight{
			sha256:       sourceSHA,
			wantVision:   wantVision,
			flightCtx:    fCtx,
			flightCancel: fCancel,
			done:         make(chan struct{}),
			waiters: map[int]*pdfFlightWaiter{
				0: {progress: opts.Progress},
			},
			nextWaiterID: 1,
		}
		s.flights[sourceSHA] = f
		s.mu.Unlock()

		go s.runFlight(f, absPath, sourceName, sourceBytes, opts)

		return s.waitForFlight(ctx, f, 0)
	}

	return tools.PDFIngestResult{}, errors.New("pdf ingestion exceeded coordination retries")
}

func (s *pdfIngestService) waitForFlight(ctx context.Context, f *pdfFlight, waiterID int) (tools.PDFIngestResult, error) {
	select {
	case <-f.done:
		res := f.res
		if len(res.Files) > 0 {
			res.Files = append([]tools.PDFIngestFile(nil), res.Files...)
		}
		return res, f.err
	case <-ctx.Done():
		s.mu.Lock()
		f.mu.Lock()
		w := f.waiters[waiterID]
		delete(f.waiters, waiterID)
		remaining := len(f.waiters)
		if remaining == 0 && !f.cancelled {
			f.cancelled = true
			f.mu.Unlock()
			f.flightCancel()
		} else {
			f.mu.Unlock()
		}
		s.mu.Unlock()
		// Wait for any in-flight progress callback on this waiter to finish and
		// prevent late progress deliveries after Ingest returns.
		w.detach()
		return tools.PDFIngestResult{}, ctx.Err()
	}
}

func (s *pdfIngestService) runFlight(f *pdfFlight, absPath, sourceName string, sourceBytes int64, opts PDFIngestCallOpts) {
	stopHB := make(chan struct{})
	var hbWG sync.WaitGroup
	hbInterval := s.effectiveHeartbeatInterval()
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopHB:
				return
			case <-f.flightCtx.Done():
				return
			case <-ticker.C:
				f.emitHeartbeatIfIdle(hbInterval)
			}
		}
	}()

	var res tools.PDFIngestResult
	var err error
	defer func() {
		close(stopHB)
		hbWG.Wait()
		f.flightCancel()

		f.res = res
		f.err = err

		s.mu.Lock()
		if s.flights[f.sha256] == f {
			delete(s.flights, f.sha256)
		}
		s.mu.Unlock()
		close(f.done)
	}()

	cacheDir := filepath.Join(s.CacheRoot(), f.sha256)
	var existingTextManifest *pdfIntegrityManifest
	upgrading := false

	// 1. Check and fully verify any existing cache directory under single-flight lock.
	if _, lerr := os.Lstat(cacheDir); lerr == nil {
		manifest, verr := verifyPDFCacheDir(cacheDir, f.sha256)
		if verr == nil {
			if manifest.Mode == "vision" {
				_ = touchLastAccess(cacheDir, s.now())
				res = manifestToToolResult(cacheDir, manifest, "hit")
				return
			}
			if manifest.Mode == "text" && !f.wantVision {
				_ = touchLastAccess(cacheDir, s.now())
				res = manifestToToolResult(cacheDir, manifest, "hit")
				return
			}
			if manifest.Mode == "text" && f.wantVision {
				// Monotonic upgrade candidate: keep existing valid text cache
				// untouched until the vision stage is completely ready.
				upgrading = true
				existingTextManifest = manifest
			}
		} else {
			// Corrupted, tampered, incomplete, or symlink-poisoned cache entry:
			// quarantine and remove under lock, then re-ingest cleanly.
			s.quarantineBrokenCacheDir(cacheDir, f.sha256)
		}
	}

	if err = f.flightCtx.Err(); err != nil {
		return
	}
	if s.engine == nil {
		err = errors.New("pdf engine unavailable")
		return
	}

	// 2. Read full PDF bytes (verified against expected SHA-256).
	pdfBytes, rerr := readPDFBytesVerified(absPath, f.sha256, tools.MaxPDFIngestBytes)
	if rerr != nil {
		err = rerr
		return
	}
	if err = f.flightCtx.Err(); err != nil {
		return
	}

	// 3. Create isolated staging directory outside read-only pdf_cache root.
	if mkErr := os.MkdirAll(s.TmpRoot(), 0o700); mkErr != nil {
		err = fmt.Errorf("create pdf tmp root: %w", mkErr)
		return
	}
	if mkErr := os.MkdirAll(s.CacheRoot(), 0o700); mkErr != nil {
		err = fmt.Errorf("create pdf cache root: %w", mkErr)
		return
	}
	stageDir := filepath.Join(s.TmpRoot(), fmt.Sprintf("%s-%s", f.sha256, randomHex(6)))
	if mkErr := os.MkdirAll(stageDir, 0o700); mkErr != nil {
		err = fmt.Errorf("create pdf stage dir: %w", mkErr)
		return
	}
	swapped := false
	defer func() {
		if !swapped {
			_ = os.RemoveAll(stageDir)
		}
	}()

	// 4. Open document via PDF backend and extract text, rendered page PNGs,
	// and embedded raster images (>= 64x64) in BOTH vision and text modes.
	extracted, eerr := s.extractDocumentToStage(f.flightCtx, pdfBytes, opts.Password, stageDir, f.emitProgress)
	if eerr != nil {
		err = eerr
		return
	}
	if err = f.flightCtx.Err(); err != nil {
		return
	}

	chunkSize := selectPDFChunkSize(extracted.pages)
	mode := "text"
	usedModelID := ""
	warning := ""
	var sectionOutputs []pdfSectionOutput

	// 5. Run paginated vision transcription when model supports (or may support) vision.
	if f.wantVision {
		visionSections, unsupported, verr := s.runVisionTranscription(
			f.flightCtx, opts, sourceName, extracted.pages, chunkSize, f.emitProgress,
		)
		if verr != nil {
			err = verr
			return
		}
		if unsupported {
			s.markVisionUnsupported(opts.ModelID)
			if upgrading && existingTextManifest != nil {
				// Preserve the already-valid text cache untouched!
				_ = touchLastAccess(cacheDir, s.now())
				res = manifestToToolResult(cacheDir, existingTextManifest, "hit")
				return
			}
			// Fall back seamlessly to text mode on the staged pages/images.
			mode = "text"
		} else {
			mode = "vision"
			usedModelID = opts.ModelID
			sectionOutputs = visionSections
		}
	}

	if mode == "text" {
		sectionOutputs, warning = buildTextModeSections(extracted.pages, chunkSize)
	}

	if err = f.flightCtx.Err(); err != nil {
		return
	}

	// 6. Write content.md (<=15 pages) or sections/pages-XXX-YYY.md (>15 pages)
	// plus index.md, compute integrity hashes, and write integrity.json + .last_access.
	manifest, werr := s.finalizeStageFiles(
		stageDir, f.sha256, sourceBytes, sourceName, mode, usedModelID,
		len(extracted.pages), chunkSize, warning, sectionOutputs, extracted,
	)
	if werr != nil {
		err = werr
		return
	}

	if err = f.flightCtx.Err(); err != nil {
		return
	}

	// 7. Atomically swap staging directory into <rootDir>/pdf_cache/<sha256>.
	if swapErr := s.swapStageIntoCache(stageDir, cacheDir, f.sha256); swapErr != nil {
		err = swapErr
		return
	}
	swapped = true

	cacheStatus := "miss"
	if upgrading {
		cacheStatus = "upgraded"
	}
	res = manifestToToolResult(cacheDir, manifest, cacheStatus)
}

type extractedImgAsset struct {
	RelPath string
	Width   int
	Height  int
	Size    int64
	SHA256  string
	Pages   []int // 1-based page numbers referencing this image
}

type extractedPageData struct {
	PageNum     int // 1-based
	PagePNGPath string
	PagePNGSize int64
	PagePNGSHA  string
	PNGBytes    []byte
	Width       int
	Height      int
	NativeText  string
	ImageRefs   []extractedImgRef
}

type extractedImgRef struct {
	RelPath string
	Width   int
	Height  int
}

type extractedDocData struct {
	pages  []extractedPageData
	images []*extractedImgAsset
}

func (s *pdfIngestService) extractDocumentToStage(
	ctx context.Context,
	pdfBytes []byte,
	password string,
	stageDir string,
	emitProgress func(string),
) (*extractedDocData, error) {
	doc, err := s.engine.Open(ctx, pdfBytes, password)
	if err != nil {
		return nil, err
	}
	defer doc.Close(context.Background())

	pageCount := doc.PageCount()
	if pageCount <= 0 {
		return nil, errors.New("pdf contains no pages")
	}

	pagesDir := filepath.Join(stageDir, "pages")
	if err := os.MkdirAll(pagesDir, 0o700); err != nil {
		return nil, fmt.Errorf("create pages dir: %w", err)
	}
	imagesDir := filepath.Join(stageDir, "images")
	imagesDirCreated := false

	digits := pageNumDigits(pageCount)
	pages := make([]extractedPageData, 0, pageCount)
	seenImgBySHA := make(map[string]*extractedImgAsset)
	var allImages []*extractedImgAsset

	for p := 0; p < pageCount; p++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pageNum := p + 1
		emitProgress(fmt.Sprintf("PDF · rendering %d/%d", pageNum, pageCount))

		rawText, err := doc.ExtractPageText(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("extract text page %d: %w", pageNum, err)
		}
		normText := normalizeExtractedText(rawText)

		rendered, err := doc.RenderPagePNG(ctx, p, pdfRenderMaxDim)
		if err != nil {
			return nil, fmt.Errorf("render page %d: %w", pageNum, err)
		}
		if len(rendered.PNG) == 0 {
			return nil, fmt.Errorf("render page %d returned empty image", pageNum)
		}
		pageRel := fmt.Sprintf("pages/page-%0*d.png", digits, pageNum)
		pageFull := filepath.Join(stageDir, filepath.FromSlash(pageRel))
		if err := writeFileStrict(pageFull, rendered.PNG); err != nil {
			return nil, fmt.Errorf("write %s: %w", pageRel, err)
		}
		pageSHA := sha256HexBytes(rendered.PNG)

		rawImgs, err := doc.ExtractPageImages(ctx, p, pdfExtractMinDim)
		if err != nil {
			return nil, fmt.Errorf("extract images page %d: %w", pageNum, err)
		}

		var pageImgRefs []extractedImgRef
		seenOnThisPage := make(map[string]bool)
		localImgIdx := 0
		for _, img := range rawImgs {
			if len(img.PNG) == 0 {
				continue
			}
			if img.Width > 0 && img.Width < pdfExtractMinDim {
				continue
			}
			if img.Height > 0 && img.Height < pdfExtractMinDim {
				continue
			}
			imgSHA := strings.ToLower(strings.TrimSpace(img.SHA256))
			if len(imgSHA) != 64 {
				imgSHA = sha256HexBytes(img.PNG)
			}

			asset, exists := seenImgBySHA[imgSHA]
			if !exists {
				if !imagesDirCreated {
					if err := os.MkdirAll(imagesDir, 0o700); err != nil {
						return nil, fmt.Errorf("create images dir: %w", err)
					}
					imagesDirCreated = true
				}
				localImgIdx++
				imgRel := fmt.Sprintf("images/p%0*d-img%02d.png", digits, pageNum, localImgIdx)
				imgFull := filepath.Join(stageDir, filepath.FromSlash(imgRel))
				if err := writeFileStrict(imgFull, img.PNG); err != nil {
					return nil, fmt.Errorf("write %s: %w", imgRel, err)
				}
				asset = &extractedImgAsset{
					RelPath: imgRel,
					Width:   img.Width,
					Height:  img.Height,
					Size:    int64(len(img.PNG)),
					SHA256:  imgSHA,
					Pages:   []int{pageNum},
				}
				seenImgBySHA[imgSHA] = asset
				allImages = append(allImages, asset)
			} else if !containsInt(asset.Pages, pageNum) {
				asset.Pages = append(asset.Pages, pageNum)
			}

			if !seenOnThisPage[asset.RelPath] {
				seenOnThisPage[asset.RelPath] = true
				pageImgRefs = append(pageImgRefs, extractedImgRef{
					RelPath: asset.RelPath,
					Width:   asset.Width,
					Height:  asset.Height,
				})
			}
		}

		pages = append(pages, extractedPageData{
			PageNum:     pageNum,
			PagePNGPath: pageRel,
			PagePNGSize: int64(len(rendered.PNG)),
			PagePNGSHA:  pageSHA,
			PNGBytes:    rendered.PNG,
			Width:       rendered.Width,
			Height:      rendered.Height,
			NativeText:  normText,
			ImageRefs:   pageImgRefs,
		})
	}

	return &extractedDocData{
		pages:  pages,
		images: allImages,
	}, nil
}

type pdfSectionSpec struct {
	startIdx int // inclusive 0-based
	endIdx   int // exclusive 0-based
}

type pdfSectionOutput struct {
	startPage int // 1-based
	endPage   int // 1-based
	markdown  string
}

func selectPDFChunkSize(pages []extractedPageData) int {
	if len(pages) == 0 {
		return pdfDefaultChunkPages
	}
	var totalBytes int64
	totalImgs := 0
	for _, p := range pages {
		totalBytes += int64(len(p.PNGBytes))
		totalImgs += len(p.ImageRefs)
	}
	avgBytes := totalBytes / int64(len(pages))
	if avgBytes > pdfDenseAvgPNGBytes || totalImgs > len(pages)*2 {
		return pdfDenseChunkPages
	}
	return pdfDefaultChunkPages
}

func planPDFSections(pageCount, chunkSize int) []pdfSectionSpec {
	if chunkSize <= 0 {
		chunkSize = pdfDefaultChunkPages
	}
	var specs []pdfSectionSpec
	for start := 0; start < pageCount; start += chunkSize {
		end := min(start+chunkSize, pageCount)
		specs = append(specs, pdfSectionSpec{startIdx: start, endIdx: end})
	}
	return specs
}

func (s *pdfIngestService) runVisionTranscription(
	ctx context.Context,
	opts PDFIngestCallOpts,
	sourceName string,
	pages []extractedPageData,
	chunkSize int,
	emitProgress func(string),
) ([]pdfSectionOutput, bool, error) {
	specs := planPDFSections(len(pages), chunkSize)
	if len(specs) == 0 {
		return nil, false, nil
	}

	visionCtx, visionCancel := context.WithCancel(ctx)
	defer visionCancel()

	var stateMu sync.Mutex
	batchLimit := chunkSize
	visionUnsupported := false
	var firstErr error
	var usageMu sync.Mutex

	getBatchLimit := func() int {
		stateMu.Lock()
		defer stateMu.Unlock()
		return batchLimit
	}
	shrinkBatchLimit := func(next int) {
		if next < 1 {
			next = 1
		}
		stateMu.Lock()
		if next < batchLimit {
			batchLimit = next
		}
		stateMu.Unlock()
	}
	markUnsupported := func() {
		stateMu.Lock()
		visionUnsupported = true
		stateMu.Unlock()
		visionCancel()
	}
	recordErr := func(err error) {
		stateMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		stateMu.Unlock()
		visionCancel()
	}
	reportUsage := func(u provider.Usage) {
		if opts.OnUsage == nil {
			return
		}
		if u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 && u.CacheWriteTokens == 0 && u.CostUSD == 0 {
			return
		}
		usageMu.Lock()
		opts.OnUsage(u)
		usageMu.Unlock()
	}

	results := make([]pdfSectionOutput, len(specs))

	runSection := func(idx int) {
		spec := specs[idx]
		md, unsup, err := s.transcribeSectionAdaptive(
			visionCtx, opts, sourceName, pages, spec.startIdx, spec.endIdx,
			getBatchLimit, shrinkBatchLimit, reportUsage, emitProgress,
		)
		if unsup {
			markUnsupported()
			return
		}
		if err != nil {
			recordErr(err)
			return
		}
		results[idx] = pdfSectionOutput{
			startPage: spec.startIdx + 1,
			endPage:   spec.endIdx,
			markdown:  md,
		}
	}

	// Probe section 0 first so KindVisionUnsupported fails in a single call and
	// KindImageCountCap learns the provider's max image count before fanning out.
	runSection(0)
	stateMu.Lock()
	if visionUnsupported {
		stateMu.Unlock()
		return nil, true, nil
	}
	if firstErr != nil {
		err := firstErr
		stateMu.Unlock()
		return nil, false, err
	}
	stateMu.Unlock()

	if len(specs) == 1 {
		return results, false, nil
	}

	// Fan out remaining sections with bounded concurrency (2 concurrent workers).
	sem := make(chan struct{}, pdfMaxConcurrentBatches)
	var wg sync.WaitGroup
	for i := 1; i < len(specs); i++ {
		if visionCtx.Err() != nil {
			break
		}
		sem <- struct{}{}
		if visionCtx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(secIdx int) {
			defer wg.Done()
			defer func() { <-sem }()
			runSection(secIdx)
		}(i)
	}
	wg.Wait()

	stateMu.Lock()
	defer stateMu.Unlock()
	if visionUnsupported {
		return nil, true, nil
	}
	if firstErr != nil {
		return nil, false, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return results, false, nil
}

func (s *pdfIngestService) transcribeSectionAdaptive(
	ctx context.Context,
	opts PDFIngestCallOpts,
	sourceName string,
	allPages []extractedPageData,
	startIdx, endIdx int,
	getBatchLimit func() int,
	shrinkBatchLimit func(int),
	reportUsage func(provider.Usage),
	emitProgress func(string),
) (string, bool, error) {
	totalPages := len(allPages)
	var chunks []string

	for cur := startIdx; cur < endIdx; {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		limit := getBatchLimit()
		if limit < 1 {
			limit = 1
		}
		subEnd := min(cur+limit, endIdx)
		transientRetries := 0

		for {
			if err := ctx.Err(); err != nil {
				return "", false, err
			}
			if subEnd-cur == 1 {
				emitProgress(fmt.Sprintf("PDF · transcribing %d/%d", cur+1, totalPages))
			} else {
				emitProgress(fmt.Sprintf("PDF · transcribing %d-%d/%d", cur+1, subEnd, totalPages))
			}

			md, callErr := s.callVisionBatch(ctx, opts, sourceName, allPages[cur:subEnd], totalPages, reportUsage, emitProgress)
			if callErr == nil {
				trimmed := strings.TrimSpace(md)
				if trimmed == "" {
					// Defensive fallback if model returned empty prose.
					trimmed = formatFallbackSpanMarkdown(allPages[cur:subEnd])
				}
				chunks = append(chunks, trimmed)
				cur = subEnd
				break
			}
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}

			if vErr := core.ClassifyVisionOrPayloadError(callErr); vErr != nil {
				switch vErr.Kind {
				case core.KindVisionUnsupported:
					return "", true, nil
				case core.KindImageCountCap:
					if vErr.HasMax && vErr.MaxAllowed == 0 {
						return "", true, nil
					}
					curCount := subEnd - cur
					if curCount <= 1 {
						return "", false, fmt.Errorf("pdf vision batch pages %d-%d rejected: %w", cur+1, subEnd, callErr)
					}
					nextLimit := curCount / 2
					if vErr.HasMax && vErr.MaxAllowed > 0 && vErr.MaxAllowed < curCount {
						nextLimit = vErr.MaxAllowed
					}
					if nextLimit < 1 {
						nextLimit = 1
					}
					shrinkBatchLimit(nextLimit)
					subEnd = cur + nextLimit
					transientRetries = 0
					continue
				case core.KindImagePayloadTooLarge:
					curCount := subEnd - cur
					if curCount <= 1 {
						return "", false, fmt.Errorf("pdf vision page %d payload too large: %w", cur+1, callErr)
					}
					nextLimit := max(1, curCount/2)
					shrinkBatchLimit(nextLimit)
					subEnd = cur + nextLimit
					transientRetries = 0
					continue
				}
			}

			if core.IsContextOverflow(callErr) {
				curCount := subEnd - cur
				if curCount > 1 {
					nextLimit := max(1, curCount/2)
					shrinkBatchLimit(nextLimit)
					subEnd = cur + nextLimit
					transientRetries = 0
					continue
				}
				return "", false, fmt.Errorf("pdf vision page %d exceeded context window: %w", cur+1, callErr)
			}

			if qErr := core.ClassifyQuotaOrCapacityError(callErr); qErr != nil && qErr.IsTerminalQuota() {
				return "", false, callErr
			}

			if transientRetries < pdfMaxTransientRetries {
				transientRetries++
				delay := s.effectiveRetryBaseDelay() * time.Duration(1<<(transientRetries-1))
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return "", false, ctx.Err()
				case <-timer.C:
				}
				continue
			}

			return "", false, fmt.Errorf("pdf vision batch pages %d-%d failed: %w", cur+1, subEnd, callErr)
		}
	}

	return strings.Join(chunks, "\n\n"), false, nil
}

func (s *pdfIngestService) callVisionBatch(
	ctx context.Context,
	opts PDFIngestCallOpts,
	sourceName string,
	batchPages []extractedPageData,
	totalPages int,
	reportUsage func(provider.Usage),
	emitProgress func(string),
) (string, error) {
	if len(batchPages) == 0 {
		return "", nil
	}

	blocks := make([]provider.Content, 0, len(batchPages)*2+2)
	startPage := batchPages[0].PageNum
	endPage := batchPages[len(batchPages)-1].PageNum
	blocks = append(blocks, provider.TextBlock{
		Text: fmt.Sprintf("Document: %s (%d pages total). Transcribe pages %d through %d faithfully into Markdown with rich inline visual markers.",
			sourceName, totalPages, startPage, endPage),
	})

	for _, p := range batchPages {
		var hdr strings.Builder
		fmt.Fprintf(&hdr, "--- PAGE %d of %d ---\n", p.PageNum, totalPages)
		fmt.Fprintf(&hdr, "Rendered full-page snapshot: %s", p.PagePNGPath)
		if p.Width > 0 && p.Height > 0 {
			fmt.Fprintf(&hdr, " (%dx%d)", p.Width, p.Height)
		}
		hdr.WriteByte('\n')
		if len(p.ImageRefs) > 0 {
			hdr.WriteString("Extracted embedded raster images on this page:\n")
			for _, ref := range p.ImageRefs {
				if ref.Width > 0 && ref.Height > 0 {
					fmt.Fprintf(&hdr, "- %s (%dx%d)\n", ref.RelPath, ref.Width, ref.Height)
				} else {
					fmt.Fprintf(&hdr, "- %s\n", ref.RelPath)
				}
			}
		} else {
			hdr.WriteString("Extracted embedded raster images on this page: none\n")
		}
		native := strings.TrimSpace(p.NativeText)
		if len(native) > pdfMaxNativeTextPerPage {
			native = native[:pdfMaxNativeTextPerPage] + "\n...[native text truncated]"
		}
		if native != "" {
			hdr.WriteString("Native extracted text (grounding reference):\n")
			hdr.WriteString(native)
			hdr.WriteByte('\n')
		} else {
			hdr.WriteString("Native extracted text: (empty — rely on the rendered page image)\n")
		}

		blocks = append(blocks, provider.TextBlock{Text: hdr.String()})
		blocks = append(blocks, buildVisionPageImageBlock(p))
	}

	blocks = append(blocks, provider.TextBlock{
		Text: fmt.Sprintf("Output complete Markdown for pages %d–%d now, starting with <!-- page %d -->.", startPage, endPage, startPage),
	})

	callCtx, cancel := context.WithTimeout(ctx, s.effectiveBatchTimeout())
	defer cancel()

	req := provider.Request{
		Model:     opts.ModelID,
		System:    pdfVisionSystemPrompt,
		MaxTokens: pdfVisionMaxTokens(opts.Model),
		Reasoning: "medium",
		SessionID: opts.SessionID,
		Messages: []provider.Message{
			{
				Role:    provider.RoleUser,
				Content: blocks,
				Time:    s.now(),
				Meta:    map[string]string{"pdf_ingest": "true"},
			},
		},
	}

	stream, err := opts.Client.Stream(callCtx, req)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	var finalMsgText strings.Builder
	var batchUsage provider.Usage
	var streamErr error
	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventTextDelta:
			sb.WriteString(e.Delta)
		case provider.EventUsage:
			batchUsage = batchUsage.Add(e.Usage)
		case provider.EventDone:
			if e.Err != nil {
				streamErr = e.Err
			}
			for _, c := range e.Message.Content {
				if tb, ok := c.(provider.TextBlock); ok {
					finalMsgText.WriteString(tb.Text)
				}
			}
		}
	}

	reportUsage(batchUsage)
	if emitProgress != nil {
		emitProgress("")
	}

	if streamErr != nil {
		return "", streamErr
	}
	if sb.Len() > 0 {
		return sb.String(), nil
	}
	return finalMsgText.String(), nil
}

func pdfVisionMaxTokens(model provider.Model) int {
	if model.Reasoning {
		return min(maxOutputTokens(model), 32000)
	}
	if model.MaxOutput > 0 {
		return min(model.MaxOutput, 16384)
	}
	return 16384
}

func buildVisionPageImageBlock(p extractedPageData) provider.ImageBlock {
	if norm, err := tools.NormalizeImage(p.PNGBytes, "image/png"); err == nil && len(norm.RawBytes) > 0 {
		return provider.ImageBlock{
			MimeType:   norm.MimeType,
			MediaType:  norm.MimeType,
			Data:       norm.RawBytes,
			SourcePath: p.PagePNGPath,
			Width:      norm.Width,
			Height:     norm.Height,
			OrigWidth:  norm.OrigWidth,
			OrigHeight: norm.OrigHeight,
			SHA256:     norm.SHA256,
		}
	}
	return provider.ImageBlock{
		MimeType:   "image/png",
		MediaType:  "image/png",
		Data:       bytes.Clone(p.PNGBytes),
		SourcePath: p.PagePNGPath,
		Width:      p.Width,
		Height:     p.Height,
		SHA256:     p.PagePNGSHA,
	}
}

func buildTextModeSections(pages []extractedPageData, chunkSize int) ([]pdfSectionOutput, string) {
	specs := planPDFSections(len(pages), chunkSize)
	outputs := make([]pdfSectionOutput, 0, len(specs))

	totalNonSpace := 0
	for _, p := range pages {
		for _, r := range p.NativeText {
			if !unicode.IsSpace(r) {
				totalNonSpace++
			}
		}
	}
	warning := ""
	if len(pages) > 0 && totalNonSpace/len(pages) < pdfLowTextDensityChars {
		warning = fmt.Sprintf("Low extractable text density (<%d chars/page) — this PDF appears to be scanned or image-heavy. A vision-capable model will automatically upgrade this cache, or inspect rendered pages in pages/ if needed.", pdfLowTextDensityChars)
	}

	for _, spec := range specs {
		outputs = append(outputs, pdfSectionOutput{
			startPage: spec.startIdx + 1,
			endPage:   spec.endIdx,
			markdown:  formatFallbackSpanMarkdown(pages[spec.startIdx:spec.endIdx]),
		})
	}
	return outputs, warning
}

func formatFallbackSpanMarkdown(pages []extractedPageData) string {
	var parts []string
	for _, p := range pages {
		var sb strings.Builder
		fmt.Fprintf(&sb, "<!-- page %d -->\n", p.PageNum)
		if text := strings.TrimSpace(p.NativeText); text != "" {
			sb.WriteByte('\n')
			sb.WriteString(text)
			sb.WriteByte('\n')
		} else {
			sb.WriteString("\n*(No extractable native text on this page.)*\n")
		}
		if len(p.ImageRefs) > 0 {
			fmt.Fprintf(&sb, "\n> **[Embedded Visuals — Page %d]** (full page: `%s`)\n", p.PageNum, p.PagePNGPath)
			for _, ref := range p.ImageRefs {
				if ref.Width > 0 && ref.Height > 0 {
					fmt.Fprintf(&sb, "> - `%s` (%dx%d)\n", ref.RelPath, ref.Width, ref.Height)
				} else {
					fmt.Fprintf(&sb, "> - `%s`\n", ref.RelPath)
				}
			}
		} else {
			fmt.Fprintf(&sb, "\n> **[Page Snapshot]** (`%s`)\n", p.PagePNGPath)
		}
		parts = append(parts, strings.TrimRight(sb.String(), "\n"))
	}
	return strings.Join(parts, "\n\n")
}

func (s *pdfIngestService) finalizeStageFiles(
	stageDir string,
	sourceSHA string,
	sourceBytes int64,
	sourceName string,
	mode string,
	modelID string,
	pageCount int,
	chunkSize int,
	warning string,
	sections []pdfSectionOutput,
	extracted *extractedDocData,
) (*pdfIntegrityManifest, error) {
	digits := pageNumDigits(pageCount)
	var mdEntries []pdfIntegrityFile
	type tocEntry struct {
		relPath   string
		pageRange string
		headings  []string
	}
	var tocEntries []tocEntry

	if pageCount <= pdfSmallDocMaxPages {
		var all []string
		for _, sec := range sections {
			if t := strings.TrimSpace(sec.markdown); t != "" {
				all = append(all, t)
			}
		}
		body := strings.Join(all, "\n\n") + "\n"
		contentRel := "content.md"
		contentBytes := []byte(body)
		if err := writeFileStrict(filepath.Join(stageDir, contentRel), contentBytes); err != nil {
			return nil, fmt.Errorf("write content.md: %w", err)
		}
		pr := formatPageRange(1, pageCount)
		mdEntries = append(mdEntries, pdfIntegrityFile{
			Path:      contentRel,
			Size:      int64(len(contentBytes)),
			SHA256:    sha256HexBytes(contentBytes),
			Kind:      "markdown",
			PageRange: pr,
		})
		tocEntries = append(tocEntries, tocEntry{
			relPath:   contentRel,
			pageRange: pr,
			headings:  extractMarkdownHeadings(body, 20),
		})
	} else {
		if err := os.MkdirAll(filepath.Join(stageDir, "sections"), 0o700); err != nil {
			return nil, fmt.Errorf("create sections dir: %w", err)
		}
		for _, sec := range sections {
			rel := fmt.Sprintf("sections/pages-%0*d-%0*d.md", digits, sec.startPage, digits, sec.endPage)
			body := strings.TrimSpace(sec.markdown) + "\n"
			raw := []byte(body)
			if err := writeFileStrict(filepath.Join(stageDir, filepath.FromSlash(rel)), raw); err != nil {
				return nil, fmt.Errorf("write %s: %w", rel, err)
			}
			pr := formatPageRange(sec.startPage, sec.endPage)
			mdEntries = append(mdEntries, pdfIntegrityFile{
				Path:      rel,
				Size:      int64(len(raw)),
				SHA256:    sha256HexBytes(raw),
				Kind:      "markdown",
				PageRange: pr,
			})
			tocEntries = append(tocEntries, tocEntry{
				relPath:   rel,
				pageRange: pr,
				headings:  extractMarkdownHeadings(body, 6),
			})
		}
	}

	createdAt := s.now().UTC().Format(time.RFC3339)

	// Build index.md with metadata, usage guidance, section map / TOC, and visual asset inventory.
	var idx strings.Builder
	fmt.Fprintf(&idx, "# %s\n\n", sourceName)
	fmt.Fprintf(&idx, "- **Pages:** %d\n", pageCount)
	fmt.Fprintf(&idx, "- **Source size:** %d bytes\n", sourceBytes)
	fmt.Fprintf(&idx, "- **SHA-256:** `%s`\n", sourceSHA)
	fmt.Fprintf(&idx, "- **Extraction mode:** `%s`", mode)
	if modelID != "" {
		fmt.Fprintf(&idx, " (`%s`)", modelID)
	}
	idx.WriteByte('\n')
	fmt.Fprintf(&idx, "- **Created:** %s\n", createdAt)
	if warning != "" {
		fmt.Fprintf(&idx, "\n> **Warning:** %s\n", warning)
	}
	idx.WriteString("\n> **How to use this cache:** Read the Markdown files below first — they already contain full text, tables, and rich descriptions of all charts, diagrams, 3D renders, and images. ONLY inspect PNG files in `images/` or `pages/` if the user specifically asked to inspect an image or if you genuinely need fine visual detail beyond the Markdown description. For crisp high-DPI vector zoom on fine text, tables, charts, or diagrams, call `read({ path: \"<file.pdf>\", page: N, region: { x1, y1, x2, y2 } })`.\n")

	idx.WriteString("\n## Markdown Files & Table of Contents\n\n")
	for _, te := range tocEntries {
		fmt.Fprintf(&idx, "- `%s` (pages %s)\n", te.relPath, te.pageRange)
		for _, h := range te.headings {
			fmt.Fprintf(&idx, "  - %s\n", h)
		}
	}

	idx.WriteString("\n## Visual Asset Inventory\n\n")
	if len(extracted.images) > 0 {
		fmt.Fprintf(&idx, "### Extracted Embedded Images (`images/`, %d files)\n\n", len(extracted.images))
		for _, img := range extracted.images {
			fmt.Fprintf(&idx, "- `%s` (%s)\n", img.RelPath, formatImageAssetDesc(img))
		}
		idx.WriteByte('\n')
	} else {
		idx.WriteString("### Extracted Embedded Images (`images/`)\n\nNone (`>= 64x64px`).\n\n")
	}

	fmt.Fprintf(&idx, "### Rendered Page Snapshots (`pages/`, %d files)\n\n", len(extracted.pages))
	if len(extracted.pages) > 40 {
		first := extracted.pages[0].PagePNGPath
		last := extracted.pages[len(extracted.pages)-1].PagePNGPath
		fmt.Fprintf(&idx, "- `%s` .. `%s` (%d full-page PNGs)\n", first, last, len(extracted.pages))
	} else {
		for _, p := range extracted.pages {
			if p.Width > 0 && p.Height > 0 {
				fmt.Fprintf(&idx, "- `%s` (page %d, %dx%d)\n", p.PagePNGPath, p.PageNum, p.Width, p.Height)
			} else {
				fmt.Fprintf(&idx, "- `%s` (page %d)\n", p.PagePNGPath, p.PageNum)
			}
		}
	}

	indexBytes := []byte(idx.String())
	if err := writeFileStrict(filepath.Join(stageDir, "index.md"), indexBytes); err != nil {
		return nil, fmt.Errorf("write index.md: %w", err)
	}

	files := make([]pdfIntegrityFile, 0, 1+len(mdEntries)+len(extracted.images)+len(extracted.pages))
	files = append(files, pdfIntegrityFile{
		Path:   "index.md",
		Size:   int64(len(indexBytes)),
		SHA256: sha256HexBytes(indexBytes),
		Kind:   "index",
	})
	files = append(files, mdEntries...)
	for _, img := range extracted.images {
		files = append(files, pdfIntegrityFile{
			Path:        img.RelPath,
			Size:        img.Size,
			SHA256:      img.SHA256,
			Kind:        "image",
			Description: formatImageAssetDesc(img),
		})
	}
	for _, p := range extracted.pages {
		desc := ""
		if p.Width > 0 && p.Height > 0 {
			desc = fmt.Sprintf("%dx%d", p.Width, p.Height)
		}
		files = append(files, pdfIntegrityFile{
			Path:        p.PagePNGPath,
			Size:        p.PagePNGSize,
			SHA256:      p.PagePNGSHA,
			Kind:        "page",
			PageRange:   strconv.Itoa(p.PageNum),
			Description: desc,
		})
	}

	manifest := &pdfIntegrityManifest{
		SchemaVersion: pdfIntegritySchemaVersion,
		SourceSHA256:  sourceSHA,
		SourceBytes:   sourceBytes,
		SourceName:    sourceName,
		Mode:          mode,
		ModelID:       modelID,
		PageCount:     pageCount,
		ChunkSize:     chunkSize,
		Warning:       warning,
		CreatedAt:     createdAt,
		Files:         files,
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal integrity.json: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := writeFileStrict(filepath.Join(stageDir, "integrity.json"), manifestBytes); err != nil {
		return nil, fmt.Errorf("write integrity.json: %w", err)
	}
	_ = touchLastAccess(stageDir, s.now())

	return manifest, nil
}

// swapStageIntoCache atomically installs stageDir at finalDir using a
// Windows NTFS-safe dance: rename old -> pdf_tmp/old-*, rename stage -> final,
// remove old (with rollback if the second rename fails).
func (s *pdfIngestService) swapStageIntoCache(stageDir, finalDir, sourceSHA string) error {
	var oldBackup string
	if _, err := os.Lstat(finalDir); err == nil {
		oldBackup = filepath.Join(s.TmpRoot(), fmt.Sprintf("old-%s-%s", shortHash(sourceSHA), randomHex(6)))
		if err := durable.Rename(finalDir, oldBackup); err != nil {
			return fmt.Errorf("move previous pdf cache dir aside: %w", err)
		}
	}
	if err := durable.Rename(stageDir, finalDir); err != nil {
		if oldBackup != "" {
			_ = durable.Rename(oldBackup, finalDir)
		}
		return fmt.Errorf("publish pdf cache dir: %w", err)
	}
	if oldBackup != "" {
		_ = os.RemoveAll(oldBackup)
	}
	_ = durable.SyncDir(s.CacheRoot())
	return nil
}

func (s *pdfIngestService) quarantineBrokenCacheDir(cacheDir, sourceSHA string) {
	if fi, err := os.Lstat(cacheDir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(cacheDir)
		return
	}
	if err := os.MkdirAll(s.TmpRoot(), 0o700); err == nil {
		quarantine := filepath.Join(s.TmpRoot(), fmt.Sprintf("corrupt-%s-%s", shortHash(sourceSHA), randomHex(6)))
		if rerr := durable.Rename(cacheDir, quarantine); rerr == nil {
			_ = os.RemoveAll(quarantine)
			return
		}
	}
	_ = os.RemoveAll(cacheDir)
}

// verifyPDFCacheDir validates integrity.json, checks schema & metadata, rejects
// any symlink anywhere inside cacheDir (including cacheDir itself), and verifies
// exact byte size and SHA-256 of EVERY file listed in integrity.json.
func verifyPDFCacheDir(cacheDir, expectedSHA256 string) (*pdfIntegrityManifest, error) {
	dirInfo, err := os.Lstat(cacheDir)
	if err != nil {
		return nil, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, errors.New("pdf cache entry is not a real directory")
	}

	// Walk the entire cache tree first to reject any planted symlink (even if
	// unreferenced in integrity.json or disguising .last_access).
	if err := rejectAnySymlinkInTree(cacheDir); err != nil {
		return nil, err
	}

	manifestPath := filepath.Join(cacheDir, "integrity.json")
	mInfo, err := os.Lstat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("stat integrity.json: %w", err)
	}
	if mInfo.Mode()&os.ModeSymlink != 0 || !mInfo.Mode().IsRegular() {
		return nil, errors.New("integrity.json is not a regular file")
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read integrity.json: %w", err)
	}
	var m pdfIntegrityManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse integrity.json: %w", err)
	}

	if m.SchemaVersion != pdfIntegritySchemaVersion {
		return nil, fmt.Errorf("unsupported integrity schemaVersion %d", m.SchemaVersion)
	}
	if !strings.EqualFold(strings.TrimSpace(m.SourceSHA256), expectedSHA256) {
		return nil, fmt.Errorf("integrity sourceSha256 mismatch")
	}
	if m.PageCount <= 0 {
		return nil, fmt.Errorf("integrity pageCount %d must be > 0", m.PageCount)
	}
	if m.Mode != "vision" && m.Mode != "text" {
		return nil, fmt.Errorf("integrity invalid mode %q", m.Mode)
	}
	if len(m.Files) == 0 {
		return nil, errors.New("integrity files list is empty")
	}

	seen := make(map[string]bool, len(m.Files))
	hasIndex := false
	for _, f := range m.Files {
		cleanRel, ok := cleanManifestRelPath(f.Path)
		if !ok {
			return nil, fmt.Errorf("invalid manifest path %q", f.Path)
		}
		if seen[cleanRel] {
			return nil, fmt.Errorf("duplicate manifest path %q", cleanRel)
		}
		seen[cleanRel] = true
		if cleanRel == "index.md" {
			hasIndex = true
		}

		// Verify every parent directory inside cacheDir is a real dir (no symlink).
		parts := strings.Split(cleanRel, "/")
		cur := cacheDir
		for i := 0; i < len(parts)-1; i++ {
			cur = filepath.Join(cur, parts[i])
			pi, perr := os.Lstat(cur)
			if perr != nil || pi.Mode()&os.ModeSymlink != 0 || !pi.IsDir() {
				return nil, fmt.Errorf("invalid parent directory for %q", cleanRel)
			}
		}

		fullPath := filepath.Join(cacheDir, filepath.FromSlash(cleanRel))
		fi, serr := os.Lstat(fullPath)
		if serr != nil {
			return nil, fmt.Errorf("missing file %q: %w", cleanRel, serr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("file %q is not a regular file", cleanRel)
		}
		if fi.Size() != f.Size {
			return nil, fmt.Errorf("size mismatch for %q: got %d want %d", cleanRel, fi.Size(), f.Size)
		}
		gotSHA, herr := hashRegularFile(fullPath)
		if herr != nil {
			return nil, fmt.Errorf("hash %q: %w", cleanRel, herr)
		}
		if !strings.EqualFold(gotSHA, strings.TrimSpace(f.SHA256)) {
			return nil, fmt.Errorf("sha256 mismatch for %q", cleanRel)
		}
	}
	if !hasIndex {
		return nil, errors.New("integrity manifest missing index.md")
	}
	return &m, nil
}

func rejectAnySymlinkInTree(root string) error {
	var walk func(string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, de := range entries {
			if de.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink detected inside pdf cache: %s", de.Name())
			}
			full := filepath.Join(dir, de.Name())
			fi, err := os.Lstat(full)
			if err != nil {
				return err
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink detected inside pdf cache: %s", de.Name())
			}
			if fi.IsDir() {
				if err := walk(full); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(root)
}

func cleanManifestRelPath(p string) (string, bool) {
	if p == "" || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return "", false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	if clean != p {
		return "", false
	}
	if clean == "integrity.json" || clean == ".last_access" {
		return "", false
	}
	return clean, true
}

func manifestToToolResult(cacheDir string, m *pdfIntegrityManifest, cacheStatus string) tools.PDFIngestResult {
	files := make([]tools.PDFIngestFile, 0, len(m.Files))
	for _, f := range m.Files {
		kind := f.Kind
		if kind == "" {
			kind = inferPDFFileKind(f.Path)
		}
		files = append(files, tools.PDFIngestFile{
			Path:        f.Path,
			Kind:        kind,
			Size:        f.Size,
			PageRange:   f.PageRange,
			Description: f.Description,
		})
	}
	return tools.PDFIngestResult{
		CacheDir:    cacheDir,
		SHA256:      strings.ToLower(m.SourceSHA256),
		SourceName:  m.SourceName,
		SourceBytes: m.SourceBytes,
		PageCount:   m.PageCount,
		Mode:        m.Mode,
		CacheStatus: cacheStatus,
		Warning:     m.Warning,
		Files:       files,
	}
}

func inferPDFFileKind(rel string) string {
	switch {
	case rel == "index.md":
		return "index"
	case strings.HasPrefix(rel, "images/"):
		return "image"
	case strings.HasPrefix(rel, "pages/"):
		return "page"
	default:
		return "markdown"
	}
}

func hashPDFFile(absPath string) (string, int64, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return "", 0, err
	}
	if info.IsDir() {
		return "", 0, fmt.Errorf("%s is a directory", absPath)
	}
	if info.Size() > tools.MaxPDFIngestBytes {
		return "", 0, fmt.Errorf("%s is %.1f MiB (exceeds 250 MiB PDF limit)", filepath.Base(absPath), float64(info.Size())/(1024*1024))
	}

	f, err := os.Open(absPath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	var total int64
	var header [1024]byte
	headerLen := 0
	buf := make([]byte, 64*1024)

	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			if headerLen < len(header) {
				take := min(n, len(header)-headerLen)
				copy(header[headerLen:headerLen+take], buf[:take])
				headerLen += take
			}
			total += int64(n)
			if total > tools.MaxPDFIngestBytes {
				return "", 0, fmt.Errorf("%s exceeds 250 MiB PDF limit", filepath.Base(absPath))
			}
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", 0, rerr
		}
	}
	if !bytes.Contains(header[:headerLen], []byte("%PDF-")) {
		return "", 0, fmt.Errorf("%s does not contain a valid %%PDF- header", filepath.Base(absPath))
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}

func readPDFBytesVerified(absPath, expectedSHA string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds 250 MiB PDF limit", filepath.Base(absPath))
	}
	if sha256HexBytes(data) != expectedSHA {
		return nil, fmt.Errorf("%s changed on disk during ingestion; retry read", filepath.Base(absPath))
	}
	return data, nil
}

func hashRegularFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func touchLastAccess(dir string, now time.Time) error {
	p := filepath.Join(dir, ".last_access")
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return errors.New(".last_access is a symlink")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Chtimes(p, now, now)
}

func writeFileStrict(dst string, data []byte) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func normalizeExtractedText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func pageNumDigits(pageCount int) int {
	d := len(strconv.Itoa(pageCount))
	if d < 3 {
		return 3
	}
	return d
}

func formatPageRange(start, end int) string {
	if start == end {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func formatImageAssetDesc(img *extractedImgAsset) string {
	var parts []string
	if img.Width > 0 && img.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", img.Width, img.Height))
	}
	if len(img.Pages) == 1 {
		parts = append(parts, fmt.Sprintf("page %d", img.Pages[0]))
	} else if len(img.Pages) > 1 {
		sorted := append([]int(nil), img.Pages...)
		sort.Ints(sorted)
		pStrs := make([]string, len(sorted))
		for i, p := range sorted {
			pStrs[i] = strconv.Itoa(p)
		}
		parts = append(parts, "pages "+strings.Join(pStrs, ", "))
	}
	return strings.Join(parts, ", ")
}

func extractMarkdownHeadings(md string, maxCount int) []string {
	var out []string
	for _, rawLine := range strings.Split(md, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		level := 0
		for level < len(line) && line[level] == '#' {
			level++
		}
		if level < 1 || level > 3 || level >= len(line) || line[level] != ' ' {
			continue
		}
		title := strings.TrimSpace(line[level+1:])
		if title == "" {
			continue
		}
		out = append(out, title)
		if len(out) >= maxCount {
			break
		}
	}
	return out
}

func containsInt(xs []int, target int) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}
