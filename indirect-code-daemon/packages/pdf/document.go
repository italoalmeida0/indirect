package pdf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/tetratelabs/wazero/api"
)

const (
	fpdfLibraryConfigVersion = 2

	fpdfErrPassword = 4

	fpdfRenderFlagAnnot = 0x01
	fpdfColorWhite      = uint64(0xFFFFFFFF)

	fpdfBitmapGray = 1
	fpdfBitmapBGR  = 2
	fpdfBitmapBGRx = 3
	fpdfBitmapBGRA = 4

	fpdfPageObjImage = 3
	fpdfPageObjForm  = 5
)

type pdfiumFuncs struct {
	malloc                     api.Function
	free                       api.Function
	initLibraryWithConfig      api.Function
	destroyLibrary             api.Function
	loadMemDocument            api.Function
	closeDocument              api.Function
	getLastError               api.Function
	getPageCount               api.Function
	getPageSizeByIndex         api.Function
	loadPage                   api.Function
	closePage                  api.Function
	renderPageBitmap           api.Function
	bitmapCreate               api.Function
	bitmapFillRect             api.Function
	bitmapGetFormat            api.Function
	bitmapGetWidth             api.Function
	bitmapGetHeight            api.Function
	bitmapGetStride            api.Function
	bitmapGetBuffer            api.Function
	bitmapDestroy              api.Function
	pageCountObjects           api.Function
	pageGetObject              api.Function
	pageObjGetType             api.Function
	formObjCountObjects        api.Function
	formObjGetObject           api.Function
	imageObjGetRenderedBitmap  api.Function
	imageObjGetBitmap          api.Function
	textLoadPage               api.Function
	textClosePage              api.Function
	textCountChars             api.Function
	textGetText                api.Function
}

func resolvePDFiumFuncs(mod api.Module) (pdfiumFuncs, error) {
	var f pdfiumFuncs
	lookup := func(name string) (api.Function, error) {
		fn := mod.ExportedFunction(name)
		if fn == nil {
			return nil, fmt.Errorf("pdf: pdfium.wasm missing export %q", name)
		}
		return fn, nil
	}
	var err error
	if f.malloc, err = lookup("malloc"); err != nil {
		return f, err
	}
	if f.free, err = lookup("free"); err != nil {
		return f, err
	}
	if f.initLibraryWithConfig, err = lookup("FPDF_InitLibraryWithConfig"); err != nil {
		return f, err
	}
	if f.destroyLibrary, err = lookup("FPDF_DestroyLibrary"); err != nil {
		return f, err
	}
	if f.loadMemDocument, err = lookup("FPDF_LoadMemDocument"); err != nil {
		return f, err
	}
	if f.closeDocument, err = lookup("FPDF_CloseDocument"); err != nil {
		return f, err
	}
	if f.getLastError, err = lookup("FPDF_GetLastError"); err != nil {
		return f, err
	}
	if f.getPageCount, err = lookup("FPDF_GetPageCount"); err != nil {
		return f, err
	}
	if f.getPageSizeByIndex, err = lookup("FPDF_GetPageSizeByIndex"); err != nil {
		return f, err
	}
	if f.loadPage, err = lookup("FPDF_LoadPage"); err != nil {
		return f, err
	}
	if f.closePage, err = lookup("FPDF_ClosePage"); err != nil {
		return f, err
	}
	if f.renderPageBitmap, err = lookup("FPDF_RenderPageBitmap"); err != nil {
		return f, err
	}
	if f.bitmapCreate, err = lookup("FPDFBitmap_Create"); err != nil {
		return f, err
	}
	if f.bitmapFillRect, err = lookup("FPDFBitmap_FillRect"); err != nil {
		return f, err
	}
	if f.bitmapGetFormat, err = lookup("FPDFBitmap_GetFormat"); err != nil {
		return f, err
	}
	if f.bitmapGetWidth, err = lookup("FPDFBitmap_GetWidth"); err != nil {
		return f, err
	}
	if f.bitmapGetHeight, err = lookup("FPDFBitmap_GetHeight"); err != nil {
		return f, err
	}
	if f.bitmapGetStride, err = lookup("FPDFBitmap_GetStride"); err != nil {
		return f, err
	}
	if f.bitmapGetBuffer, err = lookup("FPDFBitmap_GetBuffer"); err != nil {
		return f, err
	}
	if f.bitmapDestroy, err = lookup("FPDFBitmap_Destroy"); err != nil {
		return f, err
	}
	if f.pageCountObjects, err = lookup("FPDFPage_CountObjects"); err != nil {
		return f, err
	}
	if f.pageGetObject, err = lookup("FPDFPage_GetObject"); err != nil {
		return f, err
	}
	if f.pageObjGetType, err = lookup("FPDFPageObj_GetType"); err != nil {
		return f, err
	}
	if f.formObjCountObjects, err = lookup("FPDFFormObj_CountObjects"); err != nil {
		return f, err
	}
	if f.formObjGetObject, err = lookup("FPDFFormObj_GetObject"); err != nil {
		return f, err
	}
	if f.imageObjGetRenderedBitmap, err = lookup("FPDFImageObj_GetRenderedBitmap"); err != nil {
		return f, err
	}
	if f.imageObjGetBitmap, err = lookup("FPDFImageObj_GetBitmap"); err != nil {
		return f, err
	}
	if f.textLoadPage, err = lookup("FPDFText_LoadPage"); err != nil {
		return f, err
	}
	if f.textClosePage, err = lookup("FPDFText_ClosePage"); err != nil {
		return f, err
	}
	if f.textCountChars, err = lookup("FPDFText_CountChars"); err != nil {
		return f, err
	}
	if f.textGetText, err = lookup("FPDFText_GetText"); err != nil {
		return f, err
	}
	return f, nil
}

type wasmDocument struct {
	engine      *Engine
	mod         api.Module
	fn          pdfiumFuncs
	docHandle   uint64
	pdfDataPtr  uint32
	pageCount   int

	mu          sync.Mutex
	closed      bool
	releaseOnce sync.Once
}

func newWasmDocument(ctx context.Context, engine *Engine, mod api.Module, fontPaths []string, data []byte, password string) (*wasmDocument, error) {
	fn, err := resolvePDFiumFuncs(mod)
	if err != nil {
		return nil, err
	}

	d := &wasmDocument{
		engine: engine,
		mod:    mod,
		fn:     fn,
	}

	if err := d.initLibraryWithFonts(ctx, fontPaths); err != nil {
		return nil, err
	}

	if len(data) > math.MaxInt32 {
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, fmt.Errorf("%w: pdf size %d exceeds wasm32 limit", ErrInvalidPDF, len(data))
	}

	// Copy PDF bytes into WASM linear memory; buffer must remain valid until FPDF_CloseDocument.
	dataPtr, err := d.malloc(ctx, uint32(len(data)))
	if err != nil {
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, err
	}
	if !d.mod.Memory().Write(dataPtr, data) {
		_ = d.free(context.Background(), dataPtr)
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, fmt.Errorf("%w: write pdf bytes to wasm memory", ErrInvalidPDF)
	}
	d.pdfDataPtr = dataPtr

	var pwdPtr uint32
	if password != "" {
		pwdPtr, err = d.writeCString(ctx, password)
		if err != nil {
			_ = d.free(context.Background(), dataPtr)
			_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
			return nil, err
		}
	}

	res, err := d.callSafe(ctx, d.fn.loadMemDocument, uint64(dataPtr), uint64(len(data)), uint64(pwdPtr))
	if pwdPtr != 0 {
		_ = d.free(context.Background(), pwdPtr)
	}
	if err != nil {
		_ = d.free(context.Background(), dataPtr)
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, err
	}

	docHandle := res[0]
	if docHandle == 0 {
		errRes, errCall := d.callSafe(ctx, d.fn.getLastError)
		_ = d.free(context.Background(), dataPtr)
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		if errCall == nil && len(errRes) > 0 && uint32(errRes[0]) == fpdfErrPassword {
			return nil, ErrPasswordRequired
		}
		if errCall == nil && len(errRes) > 0 {
			return nil, fmt.Errorf("%w (pdfium error %d)", ErrInvalidPDF, uint32(errRes[0]))
		}
		return nil, ErrInvalidPDF
	}
	d.docHandle = docHandle

	countRes, err := d.callSafe(ctx, d.fn.getPageCount, d.docHandle)
	if err != nil {
		_, _ = d.callSafe(context.Background(), d.fn.closeDocument, d.docHandle)
		_ = d.free(context.Background(), dataPtr)
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, err
	}
	pageCount := int(int32(countRes[0]))
	if pageCount <= 0 {
		_, _ = d.callSafe(context.Background(), d.fn.closeDocument, d.docHandle)
		_ = d.free(context.Background(), dataPtr)
		_, _ = d.callSafe(context.Background(), d.fn.destroyLibrary)
		return nil, fmt.Errorf("%w: document has no pages", ErrInvalidPDF)
	}
	d.pageCount = pageCount
	return d, nil
}

func (d *wasmDocument) initLibraryWithFonts(ctx context.Context, fontPaths []string) error {
	// Keep the tiny font path array and strings alive for the lifetime of this WASM instance
	// (reclaimed automatically when d.mod.Close destroys the instance).
	var arrayPtr uint32
	if len(fontPaths) > 0 {
		arrBytes := uint32((len(fontPaths) + 1) * 4)
		var err error
		arrayPtr, err = d.malloc(ctx, arrBytes)
		if err != nil {
			return err
		}
		for i, path := range fontPaths {
			strPtr, err := d.writeCString(ctx, path)
			if err != nil {
				return err
			}
			if !d.mod.Memory().WriteUint32Le(arrayPtr+uint32(i*4), strPtr) {
				return fmt.Errorf("%w: write font path pointer", ErrInvalidPDF)
			}
		}
		// NULL-terminate const char** array.
		if !d.mod.Memory().WriteUint32Le(arrayPtr+uint32(len(fontPaths)*4), 0) {
			return fmt.Errorf("%w: write font path terminator", ErrInvalidPDF)
		}
	}

	// FPDF_LIBRARY_CONFIG (wasm32):
	//   0: int version (= 2)
	//   4: const char** m_pUserFontPaths
	//   8: void* m_pIsolate (= 0)
	//  12: unsigned int m_v8EmbedderSlot (= 0)
	cfgPtr, err := d.malloc(ctx, 16)
	if err != nil {
		return err
	}
	var cfgBuf [16]byte
	binary.LittleEndian.PutUint32(cfgBuf[0:4], fpdfLibraryConfigVersion)
	binary.LittleEndian.PutUint32(cfgBuf[4:8], arrayPtr)
	if !d.mod.Memory().Write(cfgPtr, cfgBuf[:]) {
		return fmt.Errorf("%w: write FPDF_LIBRARY_CONFIG", ErrInvalidPDF)
	}

	_, err = d.callSafe(ctx, d.fn.initLibraryWithConfig, uint64(cfgPtr))
	return err
}

func (d *wasmDocument) callSafe(ctx context.Context, fn api.Function, params ...uint64) (res []uint64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	defer func() {
		if r := recover(); r != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
				return
			}
			err = fmt.Errorf("%w: wasm panic: %v", ErrInvalidPDF, r)
		}
	}()
	res, err = fn.Call(ctx, params...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: wasm call %s: %v", ErrInvalidPDF, fn.Definition().Name(), err)
	}
	return res, nil
}

func (d *wasmDocument) malloc(ctx context.Context, size uint32) (uint32, error) {
	if size == 0 {
		size = 1
	}
	res, err := d.callSafe(ctx, d.fn.malloc, uint64(size))
	if err != nil {
		return 0, err
	}
	ptr := uint32(res[0])
	if ptr == 0 {
		return 0, fmt.Errorf("%w: wasm malloc(%d) failed", ErrInvalidPDF, size)
	}
	return ptr, nil
}

func (d *wasmDocument) free(ctx context.Context, ptr uint32) error {
	if ptr == 0 {
		return nil
	}
	_, err := d.callSafe(ctx, d.fn.free, uint64(ptr))
	return err
}

func (d *wasmDocument) writeCString(ctx context.Context, s string) (uint32, error) {
	buf := make([]byte, len(s)+1)
	copy(buf, s)
	ptr, err := d.malloc(ctx, uint32(len(buf)))
	if err != nil {
		return 0, err
	}
	if !d.mod.Memory().Write(ptr, buf) {
		_ = d.free(context.Background(), ptr)
		return 0, fmt.Errorf("%w: write cstring to wasm memory", ErrInvalidPDF)
	}
	return ptr, nil
}

// PageCount returns the total number of pages in the open document.
func (d *wasmDocument) PageCount() int {
	return d.pageCount
}

func (d *wasmDocument) checkOpenAndPage(ctx context.Context, pageIdx int) error {
	if d.closed {
		return errors.New("pdf: document is closed")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if pageIdx < 0 || pageIdx >= d.pageCount {
		return fmt.Errorf("pdf: page index %d out of range [0, %d)", pageIdx, d.pageCount)
	}
	return nil
}

// RenderPagePNG renders a PDF page at ~150 DPI onto an opaque white background,
// clamping the longest edge to maxDim (default 1568), and returns PNG bytes.
func (d *wasmDocument) RenderPagePNG(ctx context.Context, pageIdx int, maxDim int) (RenderedPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkOpenAndPage(ctx, pageIdx); err != nil {
		return RenderedPage{}, err
	}
	if maxDim <= 0 {
		maxDim = defaultRenderMaxDim
	}

	ptW, ptH, err := d.getPageSizePoints(ctx, pageIdx)
	if err != nil {
		return RenderedPage{}, err
	}
	if ptW <= 0 || ptH <= 0 || math.IsNaN(ptW) || math.IsNaN(ptH) || math.IsInf(ptW, 0) || math.IsInf(ptH, 0) {
		return RenderedPage{}, fmt.Errorf("%w: invalid page dimensions %gx%g", ErrInvalidPDF, ptW, ptH)
	}

	w, h := computeRenderDimensions(ptW, ptH, defaultRenderDPI, maxDim)
	if int64(w)*int64(h) > maxBitmapPixels {
		return RenderedPage{}, fmt.Errorf("%w: rendered bitmap %dx%d exceeds safety cap", ErrInvalidPDF, w, h)
	}

	pageRes, err := d.callSafe(ctx, d.fn.loadPage, d.docHandle, uint64(pageIdx))
	if err != nil {
		return RenderedPage{}, err
	}
	pageHandle := pageRes[0]
	if pageHandle == 0 {
		return RenderedPage{}, fmt.Errorf("%w: failed to load page %d", ErrInvalidPDF, pageIdx)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.closePage, pageHandle)
	}()

	// alpha=1 allocates an FPDFBitmap_BGRA bitmap.
	bmpRes, err := d.callSafe(ctx, d.fn.bitmapCreate, uint64(w), uint64(h), 1)
	if err != nil {
		return RenderedPage{}, err
	}
	bmpHandle := bmpRes[0]
	if bmpHandle == 0 {
		return RenderedPage{}, fmt.Errorf("%w: failed to allocate %dx%d bitmap", ErrInvalidPDF, w, h)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.bitmapDestroy, bmpHandle)
	}()

	// Fill opaque white before rendering so transparent PDFs never render on black.
	if _, err := d.callSafe(ctx, d.fn.bitmapFillRect, bmpHandle, 0, 0, uint64(w), uint64(h), fpdfColorWhite); err != nil {
		return RenderedPage{}, err
	}
	if _, err := d.callSafe(ctx, d.fn.renderPageBitmap, bmpHandle, pageHandle, 0, 0, uint64(w), uint64(h), 0, fpdfRenderFlagAnnot); err != nil {
		return RenderedPage{}, err
	}

	pngBytes, imgW, imgH, err := d.bitmapToPNG(ctx, bmpHandle)
	if err != nil {
		return RenderedPage{}, err
	}
	return RenderedPage{
		PageIndex: pageIdx,
		Width:     imgW,
		Height:    imgH,
		PNG:       pngBytes,
	}, nil
}

func validatePageRegion(region *PageRegion) error {
	if region == nil {
		return nil
	}
	for _, v := range []float64{region.X1, region.Y1, region.X2, region.Y2} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("pdf: region coordinates must be finite numbers")
		}
	}
	if region.X1 < 0 || region.X2 > 1 || region.Y1 < 0 || region.Y2 > 1 {
		return fmt.Errorf("pdf: region coordinates must be within [0.0, 1.0] (got x1=%g, y1=%g, x2=%g, y2=%g)",
			region.X1, region.Y1, region.X2, region.Y2)
	}
	if region.X1 >= region.X2 || region.Y1 >= region.Y2 {
		return fmt.Errorf("pdf: region requires x1 < x2 and y1 < y2 (got x1=%g, y1=%g, x2=%g, y2=%g)",
			region.X1, region.Y1, region.X2, region.Y2)
	}
	return nil
}

// RenderPageRegionPNG renders a full PDF page (when region == nil) or a
// normalized [0.0, 1.0] cropped region directly from vector PDF primitives at
// high DPI (up to maxDPI, default 600), allocating only the bounded output
// bitmap (<= maxDim, default 1568px).
func (d *wasmDocument) RenderPageRegionPNG(ctx context.Context, pageIdx int, region *PageRegion, maxDim int, maxDPI float64) (*RenderedPageRegion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validatePageRegion(region); err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkOpenAndPage(ctx, pageIdx); err != nil {
		return nil, err
	}
	if maxDim <= 0 {
		maxDim = defaultRenderMaxDim
	}
	if maxDPI <= 0 || math.IsNaN(maxDPI) || math.IsInf(maxDPI, 0) {
		maxDPI = defaultRenderMaxDPI
	}

	ptW, ptH, err := d.getPageSizePoints(ctx, pageIdx)
	if err != nil {
		return nil, err
	}
	if ptW <= 0 || ptH <= 0 || math.IsNaN(ptW) || math.IsNaN(ptH) || math.IsInf(ptW, 0) || math.IsInf(ptH, 0) {
		return nil, fmt.Errorf("%w: invalid page dimensions %gx%g", ErrInvalidPDF, ptW, ptH)
	}

	var (
		fullW, fullH int
		cropX, cropY int
		cropW, cropH int
		dpi          float64
	)

	if region == nil {
		baseDPI := defaultRenderDPI
		if maxDPI < baseDPI {
			baseDPI = maxDPI
		}
		cropW, cropH = computeRenderDimensions(ptW, ptH, baseDPI, maxDim)
		fullW, fullH = cropW, cropH
		dpi = math.Min(baseDPI, float64(maxDim)*72.0/math.Max(ptW, ptH))
	} else {
		regionWPt := ptW * (region.X2 - region.X1)
		regionHPt := ptH * (region.Y2 - region.Y1)
		maxRegionPt := math.Max(regionWPt, regionHPt)
		if maxRegionPt <= 0 {
			return nil, fmt.Errorf("pdf: degenerate page region")
		}
		fitDPI := float64(maxDim) * 72.0 / maxRegionPt
		dpi = math.Min(maxDPI, fitDPI)
		if dpi < minRenderDPI && fitDPI >= minRenderDPI {
			dpi = minRenderDPI
		}
		if dpi <= 0 {
			dpi = minRenderDPI
		}

		fullW = int(math.Round(ptW * dpi / 72.0))
		fullH = int(math.Round(ptH * dpi / 72.0))
		if fullW < 1 {
			fullW = 1
		}
		if fullH < 1 {
			fullH = 1
		}
		if fullW > maxVirtualFullDim || fullH > maxVirtualFullDim {
			scale := float64(maxVirtualFullDim) / float64(max(fullW, fullH))
			dpi *= scale
			fullW = max(1, int(math.Round(ptW*dpi/72.0)))
			fullH = max(1, int(math.Round(ptH*dpi/72.0)))
			if fullW > maxVirtualFullDim {
				fullW = maxVirtualFullDim
			}
			if fullH > maxVirtualFullDim {
				fullH = maxVirtualFullDim
			}
		}

		cropX = int(math.Floor(region.X1 * float64(fullW)))
		cropY = int(math.Floor(region.Y1 * float64(fullH)))
		if cropX < 0 {
			cropX = 0
		}
		if cropX >= fullW {
			cropX = fullW - 1
		}
		if cropY < 0 {
			cropY = 0
		}
		if cropY >= fullH {
			cropY = fullH - 1
		}

		cropW = int(math.Round((region.X2 - region.X1) * float64(fullW)))
		cropH = int(math.Round((region.Y2 - region.Y1) * float64(fullH)))
		if cropW < 1 {
			cropW = 1
		}
		if cropH < 1 {
			cropH = 1
		}
		if cropW > maxDim {
			cropW = maxDim
		}
		if cropH > maxDim {
			cropH = maxDim
		}
		if cropX+cropW > fullW {
			cropW = fullW - cropX
		}
		if cropY+cropH > fullH {
			cropH = fullH - cropY
		}
		if cropW < 1 {
			cropW = 1
		}
		if cropH < 1 {
			cropH = 1
		}
	}

	if int64(cropW)*int64(cropH) > maxBitmapPixels {
		return nil, fmt.Errorf("%w: rendered bitmap %dx%d exceeds safety cap", ErrInvalidPDF, cropW, cropH)
	}

	pageRes, err := d.callSafe(ctx, d.fn.loadPage, d.docHandle, uint64(pageIdx))
	if err != nil {
		return nil, err
	}
	pageHandle := pageRes[0]
	if pageHandle == 0 {
		return nil, fmt.Errorf("%w: failed to load page %d", ErrInvalidPDF, pageIdx)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.closePage, pageHandle)
	}()

	// Allocate ONLY the bounded (cropW x cropH) BGRA bitmap.
	bmpRes, err := d.callSafe(ctx, d.fn.bitmapCreate, uint64(cropW), uint64(cropH), 1)
	if err != nil {
		return nil, err
	}
	bmpHandle := bmpRes[0]
	if bmpHandle == 0 {
		return nil, fmt.Errorf("%w: failed to allocate %dx%d bitmap", ErrInvalidPDF, cropW, cropH)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.bitmapDestroy, bmpHandle)
	}()

	if _, err := d.callSafe(ctx, d.fn.bitmapFillRect, bmpHandle, 0, 0, uint64(cropW), uint64(cropH), fpdfColorWhite); err != nil {
		return nil, err
	}
	if _, err := d.callSafe(
		ctx,
		d.fn.renderPageBitmap,
		bmpHandle,
		pageHandle,
		api.EncodeI32(int32(-cropX)),
		api.EncodeI32(int32(-cropY)),
		uint64(fullW),
		uint64(fullH),
		0,
		fpdfRenderFlagAnnot,
	); err != nil {
		return nil, err
	}

	pngBytes, imgW, imgH, err := d.bitmapToPNG(ctx, bmpHandle)
	if err != nil {
		return nil, err
	}
	var regCopy *PageRegion
	if region != nil {
		cp := *region
		regCopy = &cp
	}
	return &RenderedPageRegion{
		PNG:        pngBytes,
		Width:      imgW,
		Height:     imgH,
		FullWidth:  fullW,
		FullHeight: fullH,
		DPI:        dpi,
		PageCount:  d.pageCount,
		PageNumber: pageIdx + 1,
		Region:     regCopy,
	}, nil
}

func computeRenderDimensions(ptW, ptH, dpi float64, maxDim int) (int, int) {
	scale := dpi / 72.0
	w := math.Round(ptW * scale)
	h := math.Round(ptH * scale)
	if math.Max(w, h) > float64(maxDim) {
		clampScale := float64(maxDim) / math.Max(ptW, ptH)
		w = math.Round(ptW * clampScale)
		h = math.Round(ptH * clampScale)
	}
	iw := int(w)
	ih := int(h)
	if iw < 1 {
		iw = 1
	}
	if ih < 1 {
		ih = 1
	}
	if iw > maxDim {
		iw = maxDim
	}
	if ih > maxDim {
		ih = maxDim
	}
	return iw, ih
}

func (d *wasmDocument) getPageSizePoints(ctx context.Context, pageIdx int) (float64, float64, error) {
	bufPtr, err := d.malloc(ctx, 16)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		_ = d.free(context.Background(), bufPtr)
	}()

	wPtr := bufPtr
	hPtr := bufPtr + 8
	res, err := d.callSafe(ctx, d.fn.getPageSizeByIndex, d.docHandle, uint64(pageIdx), uint64(wPtr), uint64(hPtr))
	if err != nil {
		return 0, 0, err
	}
	if int32(res[0]) == 0 {
		return 0, 0, fmt.Errorf("%w: could not read page %d size", ErrInvalidPDF, pageIdx)
	}

	wBits, okW := d.mod.Memory().ReadUint64Le(wPtr)
	hBits, okH := d.mod.Memory().ReadUint64Le(hPtr)
	if !okW || !okH {
		return 0, 0, fmt.Errorf("%w: read page size from wasm memory", ErrInvalidPDF)
	}
	return math.Float64frombits(wBits), math.Float64frombits(hBits), nil
}

// ExtractPageImages walks all page objects (recursively descending into Form XObjects),
// extracts embedded raster images with both dimensions >= minDim (default 64), and encodes them as PNG.
func (d *wasmDocument) ExtractPageImages(ctx context.Context, pageIdx int, minDim int) ([]ExtractedImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkOpenAndPage(ctx, pageIdx); err != nil {
		return nil, err
	}
	if minDim <= 0 {
		minDim = defaultMinImageDim
	}

	pageRes, err := d.callSafe(ctx, d.fn.loadPage, d.docHandle, uint64(pageIdx))
	if err != nil {
		return nil, err
	}
	pageHandle := pageRes[0]
	if pageHandle == 0 {
		return nil, fmt.Errorf("%w: failed to load page %d", ErrInvalidPDF, pageIdx)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.closePage, pageHandle)
	}()

	var images []ExtractedImage
	if err := d.collectPageImages(ctx, pageHandle, pageHandle, false, 0, pageIdx, minDim, &images); err != nil {
		return nil, err
	}
	return images, nil
}

func (d *wasmDocument) collectPageImages(
	ctx context.Context,
	pageHandle uint64,
	containerHandle uint64,
	isForm bool,
	depth int,
	pageIdx int,
	minDim int,
	out *[]ExtractedImage,
) error {
	if depth > maxFormRecursionDepth {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	countFn := d.fn.pageCountObjects
	getFn := d.fn.pageGetObject
	if isForm {
		countFn = d.fn.formObjCountObjects
		getFn = d.fn.formObjGetObject
	}

	countRes, err := d.callSafe(ctx, countFn, containerHandle)
	if err != nil {
		return err
	}
	count := int(int32(countRes[0]))
	if count <= 0 {
		return nil
	}

	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		objRes, err := d.callSafe(ctx, getFn, containerHandle, uint64(i))
		if err != nil {
			return err
		}
		objHandle := objRes[0]
		if objHandle == 0 {
			continue
		}

		typeRes, err := d.callSafe(ctx, d.fn.pageObjGetType, objHandle)
		if err != nil {
			return err
		}
		objType := int(int32(typeRes[0]))

		switch objType {
		case fpdfPageObjForm:
			if err := d.collectPageImages(ctx, pageHandle, objHandle, true, depth+1, pageIdx, minDim, out); err != nil {
				return err
			}
		case fpdfPageObjImage:
			img, ok, err := d.extractImageObject(ctx, pageHandle, objHandle, pageIdx, len(*out)+1, minDim)
			if err != nil {
				return err
			}
			if ok {
				*out = append(*out, img)
			}
		}
	}
	return nil
}

func (d *wasmDocument) extractImageObject(
	ctx context.Context,
	pageHandle uint64,
	objHandle uint64,
	pageIdx int,
	oneBasedIdx int,
	minDim int,
) (ExtractedImage, bool, error) {
	// Prefer GetRenderedBitmap so image masks and transforms are respected;
	// fall back to GetBitmap if rendered bitmap is unavailable (e.g. inside nested Form XObjects).
	var bmpHandle uint64
	if res, err := d.callSafe(ctx, d.fn.imageObjGetRenderedBitmap, d.docHandle, pageHandle, objHandle); err == nil && len(res) > 0 {
		bmpHandle = res[0]
	} else if err != nil && ctx.Err() != nil {
		return ExtractedImage{}, false, ctx.Err()
	}
	if bmpHandle == 0 {
		res, err := d.callSafe(ctx, d.fn.imageObjGetBitmap, objHandle)
		if err != nil {
			if ctx.Err() != nil {
				return ExtractedImage{}, false, ctx.Err()
			}
			return ExtractedImage{}, false, nil
		}
		bmpHandle = res[0]
	}
	if bmpHandle == 0 {
		return ExtractedImage{}, false, nil
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.bitmapDestroy, bmpHandle)
	}()

	wRes, err := d.callSafe(ctx, d.fn.bitmapGetWidth, bmpHandle)
	if err != nil {
		return ExtractedImage{}, false, err
	}
	hRes, err := d.callSafe(ctx, d.fn.bitmapGetHeight, bmpHandle)
	if err != nil {
		return ExtractedImage{}, false, err
	}
	w := int(int32(wRes[0]))
	h := int(int32(hRes[0]))
	if w < minDim || h < minDim || w <= 0 || h <= 0 || int64(w)*int64(h) > maxBitmapPixels {
		return ExtractedImage{}, false, nil
	}

	pngBytes, imgW, imgH, err := d.bitmapToPNG(ctx, bmpHandle)
	if err != nil {
		return ExtractedImage{}, false, err
	}
	sum := sha256.Sum256(pngBytes)
	return ExtractedImage{
		PageIndex: pageIdx,
		Index:     oneBasedIdx,
		Width:     imgW,
		Height:    imgH,
		SHA256:    hex.EncodeToString(sum[:]),
		PNG:       pngBytes,
	}, true, nil
}

func (d *wasmDocument) bitmapToPNG(ctx context.Context, bmpHandle uint64) ([]byte, int, int, error) {
	wRes, err := d.callSafe(ctx, d.fn.bitmapGetWidth, bmpHandle)
	if err != nil {
		return nil, 0, 0, err
	}
	hRes, err := d.callSafe(ctx, d.fn.bitmapGetHeight, bmpHandle)
	if err != nil {
		return nil, 0, 0, err
	}
	strideRes, err := d.callSafe(ctx, d.fn.bitmapGetStride, bmpHandle)
	if err != nil {
		return nil, 0, 0, err
	}
	fmtRes, err := d.callSafe(ctx, d.fn.bitmapGetFormat, bmpHandle)
	if err != nil {
		return nil, 0, 0, err
	}
	bufRes, err := d.callSafe(ctx, d.fn.bitmapGetBuffer, bmpHandle)
	if err != nil {
		return nil, 0, 0, err
	}

	w := int(int32(wRes[0]))
	h := int(int32(hRes[0]))
	stride := int(int32(strideRes[0]))
	format := int(int32(fmtRes[0]))
	bufPtr := uint32(bufRes[0])

	if w <= 0 || h <= 0 || stride <= 0 || bufPtr == 0 {
		return nil, 0, 0, fmt.Errorf("%w: invalid bitmap metadata (%dx%d stride=%d fmt=%d)", ErrInvalidPDF, w, h, stride, format)
	}
	totalBytes := int64(stride) * int64(h)
	if totalBytes <= 0 || totalBytes > math.MaxUint32 {
		return nil, 0, 0, fmt.Errorf("%w: bitmap buffer size overflow", ErrInvalidPDF)
	}

	raw, ok := d.mod.Memory().Read(bufPtr, uint32(totalBytes))
	if !ok {
		return nil, 0, 0, fmt.Errorf("%w: read bitmap buffer from wasm memory", ErrInvalidPDF)
	}

	img, err := bitmapBytesToNRGBA(raw, w, h, stride, format)
	if err != nil {
		return nil, 0, 0, err
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, 0, 0, fmt.Errorf("pdf: encode png: %w", err)
	}
	return out.Bytes(), w, h, nil
}

func bitmapBytesToNRGBA(raw []byte, w, h, stride, format int) (*image.NRGBA, error) {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	dst := img.Pix

	switch format {
	case fpdfBitmapBGRA:
		if stride < w*4 {
			return nil, fmt.Errorf("%w: bgra stride %d < %d", ErrInvalidPDF, stride, w*4)
		}
		for y := 0; y < h; y++ {
			srcRow := raw[y*stride : y*stride+w*4]
			dstRow := dst[y*img.Stride : y*img.Stride+w*4]
			for x := 0; x < w*4; x += 4 {
				dstRow[x+0] = srcRow[x+2] // R
				dstRow[x+1] = srcRow[x+1] // G
				dstRow[x+2] = srcRow[x+0] // B
				dstRow[x+3] = srcRow[x+3] // A
			}
		}
	case fpdfBitmapBGRx:
		if stride < w*4 {
			return nil, fmt.Errorf("%w: bgrx stride %d < %d", ErrInvalidPDF, stride, w*4)
		}
		for y := 0; y < h; y++ {
			srcRow := raw[y*stride : y*stride+w*4]
			dstRow := dst[y*img.Stride : y*img.Stride+w*4]
			for x := 0; x < w*4; x += 4 {
				dstRow[x+0] = srcRow[x+2] // R
				dstRow[x+1] = srcRow[x+1] // G
				dstRow[x+2] = srcRow[x+0] // B
				dstRow[x+3] = 0xFF        // Opaque
			}
		}
	case fpdfBitmapBGR:
		if stride < w*3 {
			return nil, fmt.Errorf("%w: bgr stride %d < %d", ErrInvalidPDF, stride, w*3)
		}
		for y := 0; y < h; y++ {
			srcRow := raw[y*stride : y*stride+w*3]
			dstRow := dst[y*img.Stride : y*img.Stride+w*4]
			for sx, dx := 0, 0; sx < w*3; sx, dx = sx+3, dx+4 {
				dstRow[dx+0] = srcRow[sx+2] // R
				dstRow[dx+1] = srcRow[sx+1] // G
				dstRow[dx+2] = srcRow[sx+0] // B
				dstRow[dx+3] = 0xFF         // Opaque
			}
		}
	case fpdfBitmapGray:
		if stride < w {
			return nil, fmt.Errorf("%w: gray stride %d < %d", ErrInvalidPDF, stride, w)
		}
		for y := 0; y < h; y++ {
			srcRow := raw[y*stride : y*stride+w]
			dstRow := dst[y*img.Stride : y*img.Stride+w*4]
			for sx, dx := 0, 0; sx < w; sx, dx = sx+1, dx+4 {
				v := srcRow[sx]
				dstRow[dx+0] = v
				dstRow[dx+1] = v
				dstRow[dx+2] = v
				dstRow[dx+3] = 0xFF
			}
		}
	default:
		return nil, fmt.Errorf("%w: unsupported pdfium bitmap format %d", ErrInvalidPDF, format)
	}
	return img, nil
}

// ExtractPageText extracts UTF-8 text from the specified 0-based page,
// decoding PDFium UTF-16LE cleanly and normalizing CRLF/CR line endings to LF.
func (d *wasmDocument) ExtractPageText(ctx context.Context, pageIdx int) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.checkOpenAndPage(ctx, pageIdx); err != nil {
		return "", err
	}

	pageRes, err := d.callSafe(ctx, d.fn.loadPage, d.docHandle, uint64(pageIdx))
	if err != nil {
		return "", err
	}
	pageHandle := pageRes[0]
	if pageHandle == 0 {
		return "", fmt.Errorf("%w: failed to load page %d", ErrInvalidPDF, pageIdx)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.closePage, pageHandle)
	}()

	textRes, err := d.callSafe(ctx, d.fn.textLoadPage, pageHandle)
	if err != nil {
		return "", err
	}
	textHandle := textRes[0]
	if textHandle == 0 {
		return "", fmt.Errorf("%w: failed to load text for page %d", ErrInvalidPDF, pageIdx)
	}
	defer func() {
		_, _ = d.callSafe(context.Background(), d.fn.textClosePage, textHandle)
	}()

	countRes, err := d.callSafe(ctx, d.fn.textCountChars, textHandle)
	if err != nil {
		return "", err
	}
	charCount := int(int32(countRes[0]))
	if charCount <= 0 {
		return "", nil
	}

	// PDFium FPDFText_GetText writes up to charCount UTF-16LE code units plus a terminating NUL.
	bufUnits := charCount + 1
	bufBytes := uint32(bufUnits * 2)
	bufPtr, err := d.malloc(ctx, bufBytes)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = d.free(context.Background(), bufPtr)
	}()

	writtenRes, err := d.callSafe(ctx, d.fn.textGetText, textHandle, 0, uint64(charCount), uint64(bufPtr))
	if err != nil {
		return "", err
	}
	written := int(int32(writtenRes[0]))
	if written <= 0 {
		return "", nil
	}
	if written > bufUnits {
		written = bufUnits
	}

	raw, ok := d.mod.Memory().Read(bufPtr, uint32(written*2))
	if !ok {
		return "", fmt.Errorf("%w: read extracted text from wasm memory", ErrInvalidPDF)
	}

	u16 := make([]uint16, 0, written)
	for i := 0; i < written; i++ {
		code := binary.LittleEndian.Uint16(raw[i*2 : i*2+2])
		if code == 0 {
			continue
		}
		u16 = append(u16, code)
	}

	text := string(utf16.Decode(u16))
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text, nil
}

// Close closes the PDFium document, destroys the isolated WASM instance so all
// C++ heap memory is reclaimed, and releases the concurrency semaphore slot.
func (d *wasmDocument) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	docHandle := d.docHandle
	dataPtr := d.pdfDataPtr
	d.docHandle = 0
	d.pdfDataPtr = 0
	mod := d.mod
	d.mu.Unlock()

	defer d.releaseOnce.Do(func() {
		<-d.engine.sem
	})

	cleanupCtx := context.Background()
	if docHandle != 0 {
		_, _ = d.callSafe(cleanupCtx, d.fn.closeDocument, docHandle)
	}
	if dataPtr != 0 {
		_ = d.free(cleanupCtx, dataPtr)
	}
	_, _ = d.callSafe(cleanupCtx, d.fn.destroyLibrary)

	if mod != nil {
		if err := mod.Close(ctx); err != nil {
			// Ignore close error if module was already closed due to context cancellation or trap.
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
		}
	}
	return nil
}
