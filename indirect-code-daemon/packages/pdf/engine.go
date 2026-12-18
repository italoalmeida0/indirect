package pdf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing/fstest"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/emscripten"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

var (
	// ErrPasswordRequired is returned when opening an encrypted PDF without a valid password.
	ErrPasswordRequired = errors.New("pdf is password-protected")
	// ErrInvalidPDF is returned when PDF bytes are malformed, corrupted, or cause a WASM fault.
	ErrInvalidPDF = errors.New("invalid or corrupted pdf")
)

const (
	defaultMaxConcurrent    = 2
	defaultMemoryLimitPages = uint32(8192) // 512 MiB (8192 * 64 KiB pages)
	defaultRenderMaxDim     = 1568
	defaultRenderDPI        = 150.0
	defaultRenderMaxDPI     = 600.0
	minRenderDPI            = 72.0
	maxVirtualFullDim       = 1_000_000
	defaultMinImageDim      = 64
	maxFormRecursionDepth   = 16
	maxBitmapPixels         = 32_000_000
)

// EngineOptions configures the PDFium WASM engine.
type EngineOptions struct {
	CacheDir         string // optional wazero compilation cache dir (avoids repeated cold JIT!)
	MaxConcurrent    int    // default 2 (global WASM semaphore)
	MemoryLimitPages uint32 // default 8192 (512 MiB cap per WASM instance)
}

// ExtractedImage holds an embedded raster image extracted from a PDF page.
type ExtractedImage struct {
	PageIndex int
	Index     int // 1-based on page
	Width     int
	Height    int
	SHA256    string
	PNG       []byte
}

// RenderedPage holds a full-page rasterization encoded as PNG.
type RenderedPage struct {
	PageIndex int
	Width     int
	Height    int
	PNG       []byte
}

// PageRegion selects a normalized [0.0, 1.0] rectangular region of a PDF page
// using top-left origin coordinates.
type PageRegion struct {
	X1 float64
	Y1 float64
	X2 float64
	Y2 float64
}

// RenderedPageRegion holds a PNG rasterization of a full PDF page or a
// high-DPI vector-rendered cropped region of a PDF page.
type RenderedPageRegion struct {
	PNG        []byte
	Width      int
	Height     int
	FullWidth  int
	FullHeight int
	DPI        float64
	PageCount  int
	PageNumber int // 1-based page number
	Region     *PageRegion
}

// Document represents an open PDF document backed by an isolated PDFium WASM instance.
// Callers must call Close when done to reclaim WASM memory and release the concurrency slot.
type Document interface {
	PageCount() int
	RenderPagePNG(ctx context.Context, pageIdx int, maxDim int) (RenderedPage, error)
	RenderPageRegionPNG(ctx context.Context, pageIdx int, region *PageRegion, maxDim int, maxDPI float64) (*RenderedPageRegion, error)
	ExtractPageImages(ctx context.Context, pageIdx int, minDim int) ([]ExtractedImage, error)
	ExtractPageText(ctx context.Context, pageIdx int) (string, error)
	Close(ctx context.Context) error
}

// Engine manages a compiled PDFium WASM module and spawns isolated per-document instances.
type Engine struct {
	opts EngineOptions
	sem  chan struct{}

	engineCtx    context.Context
	engineCancel context.CancelFunc

	compileOnce sync.Once
	compileErr  error

	mu         sync.RWMutex
	closed     bool
	cache      wazero.CompilationCache
	runtime    wazero.Runtime
	compiled   wazero.CompiledModule
	fallbackFS fs.FS

	// disableHostFonts is an internal test hook simulating bare containers without host font dirs.
	disableHostFonts bool
}

// NewEngine creates a PDF engine using the embedded compressed PDFium WASM module.
// Module decompression and compilation occur lazily on the first Open call.
func NewEngine(opts EngineOptions) (*Engine, error) {
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultMaxConcurrent
	}
	if opts.MemoryLimitPages == 0 {
		opts.MemoryLimitPages = defaultMemoryLimitPages
	}

	var cache wazero.CompilationCache
	if opts.CacheDir != "" {
		if err := os.MkdirAll(opts.CacheDir, 0o755); err != nil {
			return nil, fmt.Errorf("pdf: create compilation cache dir: %w", err)
		}
		var err error
		cache, err = wazero.NewCompilationCacheWithDir(opts.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("pdf: init compilation cache: %w", err)
		}
	}

	engineCtx, engineCancel := context.WithCancel(context.Background())
	return &Engine{
		opts:         opts,
		sem:          make(chan struct{}, opts.MaxConcurrent),
		engineCtx:    engineCtx,
		engineCancel: engineCancel,
		cache:        cache,
	}, nil
}

// Close shuts down the underlying wazero runtime and compilation cache.
func (e *Engine) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.engineCancel()
	rt := e.runtime
	cache := e.cache
	e.runtime = nil
	e.compiled = nil
	e.cache = nil
	e.mu.Unlock()

	var errs []error
	if rt != nil {
		if err := rt.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if cache != nil {
		if err := cache.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) isClosed() bool {
	e.mu.RLock()
	closed := e.closed
	e.mu.RUnlock()
	return closed
}

func (e *Engine) ensureCompiled() error {
	if e.isClosed() {
		return errors.New("pdf: engine is closed")
	}

	e.compileOnce.Do(func() {
		wasmBytes, err := loadCompressedAsset(pdfiumWASMCompressedPath)
		if err != nil {
			e.compileErr = err
			return
		}
		fontBytes, err := loadCompressedAsset(fallbackFontCompressedPath)
		if err != nil {
			e.compileErr = err
			return
		}

		e.mu.RLock()
		if e.closed {
			e.mu.RUnlock()
			e.compileErr = errors.New("pdf: engine is closed")
			return
		}
		cache := e.cache
		e.mu.RUnlock()

		// PDFium WASM uses WebAssembly exception handling instructions for C++ setjmp/longjmp.
		rtCfg := wazero.NewRuntimeConfig().
			WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
			WithMemoryLimitPages(e.opts.MemoryLimitPages).
			WithCloseOnContextDone(true)
		if cache != nil {
			rtCfg = rtCfg.WithCompilationCache(cache)
		}

		rt := wazero.NewRuntimeWithConfig(e.engineCtx, rtCfg)

		if _, err := wasi_snapshot_preview1.Instantiate(e.engineCtx, rt); err != nil {
			_ = rt.Close(context.Background())
			e.compileErr = fmt.Errorf("pdf: instantiate wasi_snapshot_preview1: %w", err)
			return
		}

		compiled, err := rt.CompileModule(e.engineCtx, wasmBytes)
		if err != nil {
			_ = rt.Close(context.Background())
			e.compileErr = fmt.Errorf("pdf: compile pdfium.wasm: %w", err)
			return
		}

		if err := instantiateEnvHostModule(e.engineCtx, rt, compiled); err != nil {
			_ = rt.Close(context.Background())
			e.compileErr = fmt.Errorf("pdf: instantiate env host module: %w", err)
			return
		}

		fallbackFS := fstest.MapFS{
			"fallback.ttf": &fstest.MapFile{
				Data: fontBytes,
				Mode: 0o444,
			},
		}

		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			_ = rt.Close(context.Background())
			e.compileErr = errors.New("pdf: engine is closed")
			return
		}
		e.runtime = rt
		e.compiled = compiled
		e.fallbackFS = fallbackFS
		e.mu.Unlock()
	})

	if e.compileErr != nil {
		return e.compileErr
	}
	if e.isClosed() {
		return errors.New("pdf: engine is closed")
	}
	return nil
}

// instantiateEnvHostModule wires Emscripten imports plus minimal zero-returning stubs
// for any remaining optional PDFium C callback imports verified against mod.ImportedFunctions().
func instantiateEnvHostModule(ctx context.Context, rt wazero.Runtime, mod wazero.CompiledModule) error {
	builder := rt.NewHostModuleBuilder("env")

	exporter, err := emscripten.NewFunctionExporterForModule(mod)
	if err != nil {
		return err
	}
	exporter.ExportFunctions(builder)

	seen := map[string]bool{}
	for _, fn := range mod.ImportedFunctions() {
		modName, fnName, ok := fn.Import()
		if !ok || modName != "env" {
			continue
		}
		// Emscripten exporter registers emscripten_notify_memory_growth,
		// emscripten_resize_heap, and invoke_* trampolines.
		if strings.HasPrefix(fnName, "emscripten_") || strings.HasPrefix(fnName, "invoke_") {
			continue
		}
		if seen[fnName] {
			continue
		}
		seen[fnName] = true

		params := fn.ParamTypes()
		results := fn.ResultTypes()
		resultCount := len(results)
		builder.NewFunctionBuilder().
			WithGoModuleFunction(api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
				for i := 0; i < resultCount; i++ {
					stack[i] = 0
				}
			}), params, results).
			Export(fnName)
	}

	_, err = builder.Instantiate(ctx)
	return err
}

type fontDirMount struct {
	hostDir  string
	guestDir string
}

func (e *Engine) buildFontFSConfig() (wazero.FSConfig, []string) {
	fsCfg := wazero.NewFSConfig().WithFSMount(e.fallbackFS, "/fonts")
	fontPaths := make([]string, 0, 5)

	if !e.disableHostFonts {
		for _, m := range detectHostFontDirs() {
			fsCfg = fsCfg.WithReadOnlyDirMount(m.hostDir, m.guestDir)
			fontPaths = append(fontPaths, m.guestDir)
		}
	}

	// Always include the embedded fallback font directory so bare containers
	// (such as minimal Alpine images) never render tofu boxes on accented Latin text.
	fontPaths = append(fontPaths, "/fonts")
	return fsCfg, fontPaths
}

func detectHostFontDirs() []fontDirMount {
	var candidates []fontDirMount
	switch runtime.GOOS {
	case "windows":
		winFonts := `C:\Windows\Fonts`
		if windir := os.Getenv("WINDIR"); windir != "" {
			winFonts = filepath.Join(windir, "Fonts")
		}
		candidates = append(candidates, fontDirMount{
			hostDir:  winFonts,
			guestDir: "/host-fonts/windows",
		})
	case "darwin":
		candidates = append(candidates,
			fontDirMount{hostDir: "/Library/Fonts", guestDir: "/Library/Fonts"},
			fontDirMount{hostDir: "/System/Library/Fonts", guestDir: "/System/Library/Fonts"},
		)
	default:
		candidates = append(candidates,
			fontDirMount{hostDir: "/usr/share/fonts", guestDir: "/usr/share/fonts"},
		)
	}

	mounts := make([]fontDirMount, 0, len(candidates))
	for _, c := range candidates {
		if info, err := os.Stat(c.hostDir); err == nil && info.IsDir() {
			mounts = append(mounts, c)
		}
	}
	return mounts
}

// Open opens a PDF document from raw bytes in a fresh sandboxed WASM instance.
// It acquires one concurrency slot (released by doc.Close) and returns
// ErrPasswordRequired for encrypted PDFs or ErrInvalidPDF for malformed inputs.
func (e *Engine) Open(ctx context.Context, data []byte, password string) (Document, error) {
	if e == nil {
		return nil, errors.New("pdf: nil engine")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty pdf data", ErrInvalidPDF)
	}

	// Acquire global concurrency slot before spinning up a WASM instance.
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	slotTransferred := false
	defer func() {
		if !slotTransferred {
			<-e.sem
		}
	}()

	if err := e.ensureCompiled(); err != nil {
		return nil, err
	}

	e.mu.RLock()
	if e.closed || e.runtime == nil || e.compiled == nil {
		e.mu.RUnlock()
		return nil, errors.New("pdf: engine is closed")
	}
	rt := e.runtime
	compiled := e.compiled
	fsCfg, fontPaths := e.buildFontFSConfig()
	e.mu.RUnlock()

	modCfg := wazero.NewModuleConfig().
		WithName(""). // anonymous instance so concurrent opens never collide
		WithStartFunctions("_initialize").
		WithStdout(io.Discard).
		WithStderr(io.Discard).
		WithFSConfig(fsCfg)

	mod, err := instantiateModuleSafe(ctx, rt, compiled, modCfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: instantiate wasm: %v", ErrInvalidPDF, err)
	}

	doc, err := newWasmDocument(ctx, e, mod, fontPaths, data, password)
	if err != nil {
		_ = mod.Close(context.Background())
		return nil, err
	}

	slotTransferred = true
	return doc, nil
}

func instantiateModuleSafe(ctx context.Context, rt wazero.Runtime, compiled wazero.CompiledModule, cfg wazero.ModuleConfig) (mod api.Module, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("wasm panic during instantiation: %v", r)
		}
	}()
	return rt.InstantiateModule(ctx, compiled, cfg)
}
