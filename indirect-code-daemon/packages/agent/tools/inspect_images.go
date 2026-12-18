package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	stdDraw "image/draw"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	xdraw "golang.org/x/image/draw"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

const (
	// MaxInspectImages caps images analyzed in a single inspect_images call.
	MaxInspectImages = 64

	// defaultInspectBatchImages is the default batch size when total images
	// exceed smallPayloadMaxBatchImages or exceed the compact byte threshold.
	defaultInspectBatchImages = 16

	// smallPayloadMaxBatchImages allows up to 20 images in a single shot when
	// aggregate raw bytes remain within smallPayloadMaxBatchBytes.
	smallPayloadMaxBatchImages = 20
	smallPayloadMaxBatchBytes  = 16 << 20

	// defaultInspectBatchBytes caps aggregate raw image bytes per vision call.
	defaultInspectBatchBytes = 16 << 20

	// defaultInspectMaxTokens bounds output tokens per isolated vision call.
	defaultInspectMaxTokens = 16384

	// defaultInspectBatchTimeout bounds a single isolated vision call.
	defaultInspectBatchTimeout = 4 * time.Minute

	// defaultInspectHeartbeat emits empty progress pings to keep the daemon
	// watchdog wait window fresh during long vision calls.
	defaultInspectHeartbeat = 15 * time.Second

	// maxInspectGlobWalkMatches bounds glob expansion so huge directories fail
	// cleanly with the >64 image error without unbounded scanning.
	maxInspectGlobWalkMatches = 512

	inspectMaxTransientRetries = 2
	inspectRetryBaseDelay      = 1 * time.Second
)

const inspectImagesSystemPrompt = `You are a specialized visual inspection and comparison subagent for a software engineering assistant.
Analyze ONLY the provided images (which may be full images, zoomed crop regions, multi-region crops from one source, or high-DPI rendered PDF pages/regions) and the user's request thoroughly and objectively.

Rules:
- Reference items explicitly by their [#N] index and path/filename or region label (e.g., ` + "`[#3 frames/frame_3.png]`" + ` or ` + "`[#1 header (0.00,0.00-1.00,0.20)]`" + `).
- Directly answer the user's prompt: compare, rank, spot visual regressions or differences, transcribe visible text/OCR verbatim, inspect layout/color/alignment/artifacts, or extract requested details.
- Ground every claim in visible evidence: cite concrete visual details, text/numbers, layout/color anomalies, and frame-to-frame progressions. Never fabricate details that are not clearly visible.
- Output clean, well-structured, complete Markdown directly answering the prompt with no conversational filler.`

// InspectImageRegion extends ImageRegion with an optional short label used for
// multi-region inspection titles and contact-sheet tile headers.
type InspectImageRegion struct {
	X1    *float64 `json:"x1"`
	Y1    *float64 `json:"y1"`
	X2    *float64 `json:"x2"`
	Y2    *float64 `json:"y2"`
	Units string   `json:"units,omitempty"` // "" / "norm" (default) | "px"
	Label string   `json:"label,omitempty"`
}

func (r InspectImageRegion) toImageRegion() *ImageRegion {
	return &ImageRegion{
		X1:    r.X1,
		Y1:    r.Y1,
		X2:    r.X2,
		Y2:    r.Y2,
		Units: r.Units,
	}
}

// InspectImagesArgs holds the input arguments for inspect_images.
type InspectImagesArgs struct {
	Prompt       string               `json:"prompt"`
	Paths        []string             `json:"paths,omitempty"`
	Glob         string               `json:"glob,omitempty"`
	ContactSheet bool                 `json:"contact_sheet,omitempty"`
	Region       *ImageRegion         `json:"region,omitempty"`
	Regions      []InspectImageRegion `json:"regions,omitempty"`
	Page         int                  `json:"page,omitempty"`
}

// InspectImagesTool inspects and compares batches of up to 64 images in an
// isolated vision subagent context (using the parent's active model with zero
// main-context pixel bloat), supporting automatic batching, reactive provider
// image-cap halving, full-resolution region/multi-region crops, high-DPI PDF
// page/region renders, and pure-Go labeled contact-sheet grids.
type InspectImagesTool struct {
	Client    provider.Client
	Model     string
	ModelInfo provider.Model
	MaxTokens int
	CWD       string
	Sandbox   *Sandbox
	BrainDir  string
	SessionID string

	// PDFRenderPage, when set, renders 1-based PDF pages or normalized 0..1
	// regions directly from vector PDF primitives at high DPI.
	PDFRenderPage PDFRenderPageFunc

	// ResolveProvider, when set, dynamically resolves the active parent model
	// and subagent client at Execute time.
	ResolveProvider func() (client provider.Client, model provider.Model, modelID string)

	// OnUsage receives usage from each vision subagent request so session and
	// billing accounting stays exact.
	OnUsage func(provider.Usage)

	// Optional overrides for deterministic testing (zero selects production defaults).
	BatchTimeout      time.Duration
	HeartbeatInterval time.Duration
	RetryBaseDelay    time.Duration
	MaxBatchImages    int
	MaxBatchBytes     int
}

const inspectImagesSchema = `{"type":"object","required":["prompt"],"properties":{"prompt":{"type":"string","description":"Clear instructions on what to compare, inspect, rank, or extract across the images."},"paths":{"type":"array","items":{"type":"string"},"description":"Explicit list of image or PDF file paths (relative to workspace or absolute in workspace, $BRAIN_DIR, $SWARM_SCRATCH, or pdf_cache/). PDF paths require ` + "`page`" + `."},"glob":{"type":"string","description":"Glob pattern matching image files (.png, .jpg, .jpeg, .webp, .gif, .bmp), naturally sorted (frame_2.png before frame_10.png). At least one of paths or glob is required."},"contact_sheet":{"type":"boolean","description":"When true, stitches images (or cropped regions) into labeled 3x3 comparison contact-sheet grid(s) so the vision model sees up to 9 tiles side-by-side per grid."},"region":{"type":"object","description":"Optional uniform crop applied to every loaded image (or PDF page) BEFORE resize and BEFORE contact-sheet tiling. Mutually exclusive with regions.","properties":{"x1":{"type":"number","description":"Left coordinate (0.0..1.0 in norm units, or pixels when units='px')"},"y1":{"type":"number","description":"Top coordinate (0.0..1.0 in norm units, or pixels when units='px')"},"x2":{"type":"number","description":"Right coordinate (must be > x1)"},"y2":{"type":"number","description":"Bottom coordinate (must be > y1)"},"units":{"type":"string","enum":["norm","px"],"description":"Coordinate units: 'norm' (default, 0.0..1.0) or 'px' (images only)"}},"required":["x1","y1","x2","y2"]},"regions":{"type":"array","description":"Optional array of up to 64 labeled crop regions extracted from a single input image (or single PDF + page) for multi-region zoom inspection or contact-sheet tiling. Mutually exclusive with region.","items":{"type":"object","properties":{"x1":{"type":"number"},"y1":{"type":"number"},"x2":{"type":"number"},"y2":{"type":"number"},"label":{"type":"string","description":"Optional short tile label (e.g. 'header', 'chart-legend')"},"units":{"type":"string","enum":["norm","px"],"description":"Coordinate units: 'norm' (default, 0.0..1.0) or 'px' (images only)"}},"required":["x1","y1","x2","y2"]}},"page":{"type":"integer","minimum":1,"description":"Optional 1-based page number when inspecting a PDF path (renders full page or high-DPI vector region(s))."}}}`

func (t *InspectImagesTool) Name() string { return "inspect_images" }

func (t *InspectImagesTool) Description() string {
	return "Inspect, compare, rank, or extract details across up to 64 images (or zoomed regions / PDF pages) in a fresh isolated vision context without bloating your main conversation. Params: `prompt` (required), `paths` (optional array of image or PDF paths), `glob` (optional naturally-sorted image glob pattern; at least one of `paths` or `glob` is required), `contact_sheet` (optional bool; stitches frames/regions into labeled 3x3 comparison grids), `region` (optional uniform crop applied to every image before resize/tiling), `regions` (optional array of up to 64 labeled crops from a single image or PDF page, mutually exclusive with `region`), `page` (optional 1-based PDF page number for high-DPI vector renders). Automatically handles batching, provider image-cap halving, and multi-batch comparative synthesis."
}

func (t *InspectImagesTool) Schema() json.RawMessage {
	return json.RawMessage(inspectImagesSchema)
}

func (t *InspectImagesTool) ToolConcurrencyClass(json.RawMessage) string { return "read" }

func (t *InspectImagesTool) ToolTargetPaths(raw json.RawMessage) []string {
	var a struct {
		Paths []string `json:"paths"`
	}
	if err := unmarshalArgs(raw, &a); err != nil || len(a.Paths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a.Paths))
	out := make([]string, 0, len(a.Paths))
	for _, rawP := range a.Paths {
		if p := canonicalTargetPath(t.CWD, rawP); p != "" {
			k := fileTrackerKey(p)
			if !seen[k] {
				seen[k] = true
				out = append(out, p)
			}
		}
	}
	return out
}

type resolvedImageTarget struct {
	absPath     string
	displayHint string
}

type loadedInspectImage struct {
	Index       int // 1-based
	AbsPath     string
	DisplayPath string
	BaseName    string
	TileLabel   string // optional override for contact sheet header (e.g. multi-region label)
	CropNote    string // optional crop/DPI suffix for text manifest
	Norm        NormalizedImage
}

type contactSheet struct {
	SheetIndex int // 1-based
	PNG        []byte
	Width      int
	Height     int
	Cols       int
	Rows       int
	Items      []loadedInspectImage
}

type visionUnit struct {
	Label      string
	Image      provider.ImageBlock
	RawBytes   int
	StartIndex int // 1-based image index
	EndIndex   int // 1-based image index
	IsSheet    bool
}

type batchFinding struct {
	BatchIndex int
	StartImage int
	EndImage   int
	Text       string
}

func (t *InspectImagesTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}

	var a InspectImagesArgs
	if err := unmarshalArgs(raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	prompt := strings.TrimSpace(a.Prompt)
	if prompt == "" {
		return core.ToolResult{}, fmt.Errorf("inspect_images: `prompt` is required")
	}

	var cleanPaths []string
	for _, p := range a.Paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			cleanPaths = append(cleanPaths, trimmed)
		}
	}
	globPattern := strings.TrimSpace(a.Glob)
	if len(cleanPaths) == 0 && globPattern == "" {
		return core.ToolResult{}, fmt.Errorf("inspect_images: at least one of `paths` or `glob` is required")
	}
	if a.Page < 0 {
		return core.ToolResult{}, fmt.Errorf("inspect_images: `page` must be a 1-based positive integer")
	}
	if a.Region != nil && len(a.Regions) > 0 {
		return core.ToolResult{}, fmt.Errorf("inspect_images: `region` and `regions` are mutually exclusive")
	}
	if len(a.Regions) > MaxInspectImages {
		return core.ToolResult{}, fmt.Errorf("inspect_images: requested %d regions, exceeding the maximum of %d per call", len(a.Regions), MaxInspectImages)
	}
	var singleRegionUnits string
	if a.Region != nil {
		u, _, _, _, _, err := ValidateImageRegionSyntax(a.Region)
		if err != nil {
			return core.ToolResult{}, fmt.Errorf("inspect_images: %w", err)
		}
		singleRegionUnits = u
	}
	for i, r := range a.Regions {
		if _, _, _, _, _, err := ValidateImageRegionSyntax(r.toImageRegion()); err != nil {
			return core.ToolResult{}, fmt.Errorf("inspect_images: regions[%d]: %w", i, err)
		}
	}

	client, modelInfo, modelID := t.resolveProvider()
	if client == nil {
		return core.ToolResult{}, fmt.Errorf("inspect_images: model client unavailable")
	}
	if strings.TrimSpace(modelID) == "" {
		return core.ToolResult{}, fmt.Errorf("inspect_images: model name unavailable")
	}

	targets, err := t.resolveTargets(ctx, cleanPaths, globPattern)
	if err != nil {
		return core.ToolResult{}, err
	}
	if len(targets) == 0 {
		return core.ToolResult{}, fmt.Errorf("inspect_images: no matching image files found")
	}
	if len(a.Regions) > 0 && len(targets) != 1 {
		return core.ToolResult{}, fmt.Errorf("inspect_images: `regions` requires exactly 1 input file (got %d)", len(targets))
	}
	if len(targets) > MaxInspectImages {
		return core.ToolResult{}, fmt.Errorf(
			"inspect_images: matched %d images, exceeding the maximum of %d images per call; narrow `paths`/`glob` or split into multiple inspect_images calls",
			len(targets), MaxInspectImages,
		)
	}

	var progMu sync.Mutex
	emitProgress := func(msg string) {
		if progress == nil {
			return
		}
		progMu.Lock()
		progress(msg)
		progMu.Unlock()
	}

	loaded, err := t.loadAndNormalizeImages(ctx, targets, a.Region, a.Regions, a.Page)
	if err != nil {
		return core.ToolResult{}, err
	}

	totalImages := len(loaded)
	var units []visionUnit
	contactSheetsCount := 0

	if a.ContactSheet {
		sheets, err := buildContactSheets(loaded, 3, 3)
		if err != nil {
			return core.ToolResult{}, fmt.Errorf("inspect_images: failed to build contact sheets: %w", err)
		}
		contactSheetsCount = len(sheets)
		units, err = contactSheetsToUnits(sheets, len(sheets))
		if err != nil {
			return core.ToolResult{}, fmt.Errorf("inspect_images: failed to prepare contact sheets: %w", err)
		}
	} else {
		units = make([]visionUnit, 0, len(loaded))
		for _, img := range loaded {
			units = append(units, visionUnit{
				Label:      formatSingleImageLabel(img),
				Image:      inspectImageBlock(img.Norm, img.DisplayPath),
				RawBytes:   len(img.Norm.RawBytes),
				StartIndex: img.Index,
				EndIndex:   img.Index,
				IsSheet:    false,
			})
		}
	}

	batchLimit, batchByteCap := t.initialBatchLimits(units)
	reasoning := ""
	if modelInfo.Reasoning || len(modelInfo.ReasoningLevelMap) > 0 {
		reasoning = "medium"
	}
	maxTokens := t.effectiveMaxTokens(modelInfo)

	var findings []batchFinding
	learnedCap := 0
	cursor := 0

	for cursor < len(units) {
		if err := ctx.Err(); err != nil {
			return core.ToolResult{}, err
		}

		for {
			if err := ctx.Err(); err != nil {
				return core.ToolResult{}, err
			}
			end, batchBytes := sliceVisionBatch(units, cursor, batchLimit, batchByteCap)
			batchUnits := units[cursor:end]
			isSingleShot := len(findings) == 0 && end == len(units)

			if isSingleShot {
				if a.ContactSheet {
					emitProgress(fmt.Sprintf("Inspecting %d %s · %d contact %s",
						totalImages, imageNoun(totalImages), len(batchUnits), sheetNoun(len(batchUnits))))
				} else {
					emitProgress(fmt.Sprintf("Inspecting %d %s", totalImages, imageNoun(totalImages)))
				}
			} else {
				estRem := estimateRemainingBatches(units[cursor:], batchLimit, batchByteCap)
				totalEst := len(findings) + maxInt(1, estRem)
				emitProgress(fmt.Sprintf("Inspecting %d %s · batch %d/%d",
					totalImages, imageNoun(totalImages), len(findings)+1, totalEst))
			}

			var userBlocks []provider.Content
			if isSingleShot {
				userBlocks = buildDirectVisionBlocks(prompt, loaded, batchUnits, a.ContactSheet)
			} else {
				userBlocks = buildBatchVisionBlocks(prompt, totalImages, len(findings)+1, batchUnits, a.ContactSheet)
			}

			req := provider.Request{
				Model:     modelID,
				System:    inspectImagesSystemPrompt,
				MaxTokens: maxTokens,
				Reasoning: reasoning,
				SessionID: t.SessionID,
				Messages: []provider.Message{
					{
						Role:    provider.RoleUser,
						Content: userBlocks,
						Time:    time.Now(),
						Meta:    map[string]string{"inspect_images": "true"},
					},
				},
			}

			text, callErr := t.callVisionWithRetries(ctx, client, req, emitProgress)
			if callErr == nil {
				findings = append(findings, batchFinding{
					BatchIndex: len(findings) + 1,
					StartImage: batchUnits[0].StartIndex,
					EndImage:   batchUnits[len(batchUnits)-1].EndIndex,
					Text:       strings.TrimSpace(text),
				})
				cursor = end
				break
			}
			if ctx.Err() != nil {
				return core.ToolResult{}, ctx.Err()
			}

			curCount := len(batchUnits)
			if vErr := core.ClassifyVisionOrPayloadError(callErr); vErr != nil {
				switch vErr.Kind {
				case core.KindVisionUnsupported:
					return core.ToolResult{}, fmt.Errorf("inspect_images: current model (%s) does not support image inputs: %w", modelID, callErr)
				case core.KindImageCountCap:
					if vErr.HasMax && vErr.MaxAllowed == 0 {
						return core.ToolResult{}, fmt.Errorf("inspect_images: current model (%s) does not support image inputs: %w", modelID, callErr)
					}
					if curCount <= 1 {
						return core.ToolResult{}, fmt.Errorf("inspect_images: provider rejected single-image batch: %w", callErr)
					}
					nextLimit := curCount / 2
					if vErr.HasMax && vErr.MaxAllowed > 0 && vErr.MaxAllowed < curCount {
						nextLimit = vErr.MaxAllowed
					}
					if nextLimit < 1 {
						nextLimit = 1
					}
					batchLimit = minInt(batchLimit, nextLimit)
					if learnedCap == 0 || nextLimit < learnedCap {
						learnedCap = nextLimit
					}
					continue
				case core.KindImagePayloadTooLarge:
					if curCount <= 1 {
						return core.ToolResult{}, fmt.Errorf("inspect_images: single-image batch payload too large: %w", callErr)
					}
					nextLimit := maxInt(1, curCount/2)
					batchLimit = minInt(batchLimit, nextLimit)
					if batchBytes > 0 {
						batchByteCap = maxInt(1<<20, batchBytes/2)
					}
					continue
				}
			}

			if core.IsContextOverflow(callErr) && curCount > 1 {
				nextLimit := maxInt(1, curCount/2)
				batchLimit = minInt(batchLimit, nextLimit)
				continue
			}

			return core.ToolResult{}, fmt.Errorf("inspect_images: vision request failed: %w", callErr)
		}
	}

	batchesRun := len(findings)
	var finalReport string

	if batchesRun == 1 {
		finalReport = findings[0].Text
	} else {
		emitProgress(fmt.Sprintf("Inspecting %d %s · synthesizing", totalImages, imageNoun(totalImages)))
		synthText, synthSheets, err := t.runGlobalSynthesis(ctx, client, modelID, maxTokens, reasoning, prompt, loaded, findings, learnedCap, emitProgress)
		if err != nil {
			return core.ToolResult{}, err
		}
		contactSheetsCount += synthSheets
		finalReport = strings.TrimSpace(synthText)
	}

	if finalReport == "" {
		finalReport = "No visual findings were returned by the model."
	}

	attrs := []core.Attr{
		{Key: "format", Value: "inspect_images"},
		{Key: "images", Value: strconv.Itoa(totalImages)},
		{Key: "batches", Value: strconv.Itoa(batchesRun)},
	}
	if contactSheetsCount > 0 {
		attrs = append(attrs, core.Attr{Key: "contact_sheets", Value: strconv.Itoa(contactSheetsCount)})
	}
	if a.Region != nil {
		attrs = append(attrs, core.Attr{Key: "region", Value: formatInspectRegionAttr(a.Region, singleRegionUnits)})
	}
	if len(a.Regions) > 0 {
		attrs = append(attrs, core.Attr{Key: "regions", Value: strconv.Itoa(len(a.Regions))})
	}
	if a.Page > 0 {
		attrs = append(attrs, core.Attr{Key: "pdf_page", Value: strconv.Itoa(a.Page)})
	}

	details := map[string]any{
		"kind":           "inspect_images",
		"images_count":   totalImages,
		"batches":        batchesRun,
		"contact_sheets": contactSheetsCount,
		"prompt":         clipPromptPreview(prompt, 160),
	}
	if a.Region != nil {
		details["region"] = map[string]any{
			"x1":    *a.Region.X1,
			"y1":    *a.Region.Y1,
			"x2":    *a.Region.X2,
			"y2":    *a.Region.Y2,
			"units": singleRegionUnits,
		}
	}
	if len(a.Regions) > 0 {
		details["regions_count"] = len(a.Regions)
	}
	if a.Page > 0 {
		details["pdf_page"] = a.Page
	}

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: finalReport}},
		Attrs:   attrs,
		Details: details,
	}, nil
}

func (t *InspectImagesTool) resolveProvider() (provider.Client, provider.Model, string) {
	if t.ResolveProvider != nil {
		c, m, id := t.ResolveProvider()
		if id == "" {
			id = m.ID
		}
		return c, m, id
	}
	id := strings.TrimSpace(t.Model)
	if id == "" {
		id = strings.TrimSpace(t.ModelInfo.ID)
	}
	return t.Client, t.ModelInfo, id
}

func (t *InspectImagesTool) effectiveMaxTokens(m provider.Model) int {
	out := defaultInspectMaxTokens
	if t.MaxTokens > 0 && t.MaxTokens < out {
		out = t.MaxTokens
	}
	if m.MaxOutput > 0 && m.MaxOutput < out {
		out = m.MaxOutput
	}
	if out <= 0 {
		return defaultInspectMaxTokens
	}
	return out
}

func (t *InspectImagesTool) effectiveBatchTimeout() time.Duration {
	if t.BatchTimeout > 0 {
		return t.BatchTimeout
	}
	return defaultInspectBatchTimeout
}

func (t *InspectImagesTool) effectiveHeartbeat() time.Duration {
	if t.HeartbeatInterval > 0 {
		return t.HeartbeatInterval
	}
	return defaultInspectHeartbeat
}

func (t *InspectImagesTool) effectiveRetryDelay() time.Duration {
	if t.RetryBaseDelay > 0 {
		return t.RetryBaseDelay
	}
	return inspectRetryBaseDelay
}

func (t *InspectImagesTool) initialBatchLimits(units []visionUnit) (int, int) {
	byteCap := t.MaxBatchBytes
	if byteCap <= 0 {
		byteCap = defaultInspectBatchBytes
	}
	if t.MaxBatchImages > 0 {
		return t.MaxBatchImages, byteCap
	}
	totalBytes := 0
	for _, u := range units {
		totalBytes += u.RawBytes
	}
	if len(units) <= smallPayloadMaxBatchImages && totalBytes <= smallPayloadMaxBatchBytes {
		return maxInt(1, len(units)), byteCap
	}
	return defaultInspectBatchImages, byteCap
}

func sliceVisionBatch(units []visionUnit, start, maxImages, maxBytes int) (int, int) {
	if maxImages < 1 {
		maxImages = 1
	}
	end := start
	totalBytes := 0
	for end < len(units) && (end-start) < maxImages {
		nextBytes := units[end].RawBytes
		if end > start && maxBytes > 0 && totalBytes+nextBytes > maxBytes {
			break
		}
		totalBytes += nextBytes
		end++
	}
	if end == start && start < len(units) {
		end = start + 1
		totalBytes = units[start].RawBytes
	}
	return end, totalBytes
}

func estimateRemainingBatches(rem []visionUnit, maxImages, maxBytes int) int {
	if len(rem) == 0 {
		return 0
	}
	batches := 0
	for i := 0; i < len(rem); {
		next, _ := sliceVisionBatch(rem, i, maxImages, maxBytes)
		if next <= i {
			break
		}
		batches++
		i = next
	}
	return batches
}

func (t *InspectImagesTool) resolveTargets(ctx context.Context, paths []string, globPattern string) ([]resolvedImageTarget, error) {
	seen := make(map[string]bool)
	var out []resolvedImageTarget

	addTarget := func(absPath, hint string) {
		key := dedupPathKey(absPath)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, resolvedImageTarget{absPath: absPath, displayHint: hint})
	}

	for _, rawP := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		abs := resolvePath(t.CWD, rawP)
		if err := t.Sandbox.CheckReadPath(abs); err != nil {
			return nil, err
		}
		addTarget(abs, rawP)
	}

	if globPattern != "" {
		globMatches, err := t.expandImageGlob(ctx, globPattern)
		if err != nil {
			return nil, err
		}
		for _, m := range globMatches {
			addTarget(m.absPath, m.displayHint)
		}
	}

	return out, nil
}

func dedupPathKey(absPath string) string {
	canon, err := canonicalOrParent(absPath)
	if err != nil {
		canon = filepath.Clean(absPath)
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(canon)
	}
	return canon
}

func isSupportedImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp":
		return true
	default:
		return false
	}
}

func (t *InspectImagesTool) expandImageGlob(ctx context.Context, rawGlob string) ([]resolvedImageTarget, error) {
	givenBaseDir, rawBase, relPattern, hasWild := splitImageGlobPattern(t.CWD, rawGlob)
	if !hasWild {
		if err := t.Sandbox.CheckReadPath(givenBaseDir); err != nil {
			return nil, err
		}
		info, err := os.Stat(givenBaseDir)
		if err != nil {
			return nil, fmt.Errorf("inspect_images: %w", err)
		}
		if !info.IsDir() {
			return []resolvedImageTarget{{absPath: givenBaseDir, displayHint: rawGlob}}, nil
		}
		relPattern = "*"
		rawBase = rawGlob
	}

	if err := t.Sandbox.CheckReadPath(givenBaseDir); err != nil {
		return nil, err
	}
	info, err := os.Stat(givenBaseDir)
	if err != nil {
		return nil, fmt.Errorf("inspect_images: glob %q: %w", rawGlob, err)
	}
	if !info.IsDir() {
		shown := t.Sandbox.DisplayPath(givenBaseDir, nonEmpty(rawBase, rawGlob))
		return nil, fmt.Errorf("inspect_images: %s is not a directory", shown)
	}

	searchDir, err := filepath.EvalSymlinks(givenBaseDir)
	if err != nil {
		return nil, err
	}
	if err := t.Sandbox.CheckReadPath(searchDir); err != nil {
		return nil, err
	}

	normPat := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPattern)))
	normPat = strings.TrimPrefix(normPat, "./")
	if normPat == "" {
		normPat = "*"
	}
	re, hasSlash, err := compileGlob(normPat)
	if err != nil {
		return nil, fmt.Errorf("inspect_images: %w", err)
	}
	directOnly := !hasSlash && !strings.Contains(normPat, "**")

	rootSep := strings.Count(searchDir, string(os.PathSeparator))
	var matches []resolvedImageTarget
	var firstSecurityErr error

	walkErr := filepath.WalkDir(searchDir, func(p string, d os.DirEntry, werr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if werr != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == searchDir {
			return nil
		}

		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			if directOnly {
				return filepath.SkipDir
			}
			if t.Sandbox != nil {
				if cerr := t.Sandbox.CheckWalkedReadEntry(p, d); cerr != nil {
					return filepath.SkipDir
				}
			}
			if strings.Count(p, string(os.PathSeparator))-rootSep >= maxGlobDepth {
				return filepath.SkipDir
			}
			return nil
		}

		if !isSupportedImageExt(d.Name()) {
			return nil
		}

		rel, relErr := filepath.Rel(searchDir, p)
		if relErr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		matched := false
		if hasSlash {
			matched = re.MatchString(strings.ToLower(relSlash))
		} else {
			matched = re.MatchString(strings.ToLower(d.Name()))
		}
		if !matched {
			return nil
		}

		if t.Sandbox != nil {
			if cerr := t.Sandbox.CheckWalkedReadEntry(p, d); cerr != nil {
				if firstSecurityErr == nil {
					firstSecurityErr = cerr
				}
				return nil
			}
			if cerr := t.Sandbox.CheckReadPath(p); cerr != nil {
				if firstSecurityErr == nil {
					firstSecurityErr = cerr
				}
				return nil
			}
		}

		hint := relSlash
		if rawBase != "" && rawBase != "." {
			hint = strings.TrimRight(filepath.ToSlash(rawBase), "/") + "/" + relSlash
		}
		matches = append(matches, resolvedImageTarget{
			absPath:     p,
			displayHint: hint,
		})
		if len(matches) >= maxInspectGlobWalkMatches {
			return filepath.SkipAll
		}
		return nil
	})
	if walkErr != nil && walkErr != filepath.SkipAll {
		return nil, walkErr
	}
	if len(matches) == 0 && firstSecurityErr != nil {
		return nil, firstSecurityErr
	}

	sort.Slice(matches, func(i, j int) bool {
		return naturalLess(matches[i].displayHint, matches[j].displayHint)
	})
	return matches, nil
}

func (t *InspectImagesTool) loadAndNormalizeImages(
	ctx context.Context,
	targets []resolvedImageTarget,
	uniformRegion *ImageRegion,
	multiRegions []InspectImageRegion,
	pdfPage int,
) ([]loadedInspectImage, error) {
	if len(multiRegions) > 0 {
		return t.loadMultiRegionTarget(ctx, targets[0], multiRegions, pdfPage)
	}

	loaded := make([]loadedInspectImage, 0, len(targets))
	for i, tgt := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := t.Sandbox.CheckReadPath(tgt.absPath); err != nil {
			return nil, err
		}
		shown := t.Sandbox.DisplayPath(tgt.absPath, tgt.displayHint)

		info, err := os.Stat(tgt.absPath)
		if err != nil {
			return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("inspect_images: %s is a directory", shown)
		}

		isPDF := isPDFMagic(tgt.absPath) || strings.EqualFold(filepath.Ext(tgt.absPath), ".pdf")
		if isPDF {
			if !isPDFMagic(tgt.absPath) {
				return nil, fmt.Errorf("inspect_images: %s does not contain a valid %%PDF- header", shown)
			}
			if pdfPage <= 0 {
				return nil, fmt.Errorf("inspect_images: %s is a PDF file; pass `page` (1-based) to render a page or regions, or use `read({ path: %q })` to ingest the full PDF", shown, shown)
			}
			if t.PDFRenderPage == nil {
				return nil, fmt.Errorf("inspect_images: PDF page rendering is unavailable")
			}
			if info.Size() > MaxPDFIngestBytes {
				return nil, fmt.Errorf("inspect_images: %s is %.1f MiB (exceeds 250 MiB PDF limit)", shown, float64(info.Size())/(1024*1024))
			}
			var cropNote string
			if uniformRegion != nil {
				x1, y1, x2, y2, verr := ValidateNormalizedRegion(uniformRegion)
				if verr != nil {
					return nil, fmt.Errorf("inspect_images: %s: %w", shown, verr)
				}
				cropNote = fmt.Sprintf("p.%d region (%.2f,%.2f-%.2f,%.2f)", pdfPage, x1, y1, x2, y2)
			}
			rendered, rerr := t.PDFRenderPage(ctx, tgt.absPath, pdfPage, uniformRegion)
			if rerr != nil {
				return nil, fmt.Errorf("inspect_images: %s: %w", shown, rerr)
			}
			norm, nerr := NormalizeImage(rendered.PNG, "image/png")
			if nerr != nil {
				return nil, fmt.Errorf("inspect_images: %s: %w", shown, nerr)
			}
			if cropNote == "" {
				cropNote = fmt.Sprintf("p.%d/%d %d DPI", rendered.PageNumber, rendered.PageCount, int(math.Round(rendered.DPI)))
			} else {
				cropNote = fmt.Sprintf("%s · %d DPI", cropNote, int(math.Round(rendered.DPI)))
			}
			loaded = append(loaded, loadedInspectImage{
				Index:       i + 1,
				AbsPath:     tgt.absPath,
				DisplayPath: shown,
				BaseName:    fmt.Sprintf("%s p.%d", filepath.Base(tgt.absPath), pdfPage),
				CropNote:    cropNote,
				Norm:        norm,
			})
			continue
		}

		if pdfPage > 0 {
			return nil, fmt.Errorf("inspect_images: `page` is only supported for PDF files (%s is not a PDF)", shown)
		}
		if info.Size() > MaxRawImageFileBytes {
			return nil, fmt.Errorf("inspect_images: %s is %.1f MB (exceeds 50 MB image limit)", shown, float64(info.Size())/(1024*1024))
		}

		mime := detectImageMIME(tgt.absPath)
		if mime == "" {
			return nil, fmt.Errorf("inspect_images: %s is not a supported image (invalid or unsupported image signature)", shown)
		}

		data, err := os.ReadFile(tgt.absPath)
		if err != nil {
			return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
		}
		if sniffed := sniffImageMIME(data); sniffed != "" {
			mime = sniffed
		} else {
			return nil, fmt.Errorf("inspect_images: %s is not a supported image (invalid or unsupported image signature)", shown)
		}

		var norm NormalizedImage
		var cropNote string
		if uniformRegion != nil {
			normPtr, cropRect, cerr := CropAndNormalizeImage(data, mime, uniformRegion)
			if cerr != nil {
				return nil, fmt.Errorf("inspect_images: %s: %w", shown, cerr)
			}
			norm = *normPtr
			cropNote = fmt.Sprintf("crop (%.2f,%.2f-%.2f,%.2f) %dx%d",
				cropRect.NormX1, cropRect.NormY1, cropRect.NormX2, cropRect.NormY2, cropRect.Width, cropRect.Height)
		} else {
			norm, err = NormalizeImage(data, mime)
			if err != nil {
				return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
			}
		}

		loaded = append(loaded, loadedInspectImage{
			Index:       i + 1,
			AbsPath:     tgt.absPath,
			DisplayPath: shown,
			BaseName:    filepath.Base(tgt.absPath),
			CropNote:    cropNote,
			Norm:        norm,
		})
	}
	return loaded, nil
}

func (t *InspectImagesTool) loadMultiRegionTarget(
	ctx context.Context,
	tgt resolvedImageTarget,
	regions []InspectImageRegion,
	pdfPage int,
) ([]loadedInspectImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.Sandbox.CheckReadPath(tgt.absPath); err != nil {
		return nil, err
	}
	shown := t.Sandbox.DisplayPath(tgt.absPath, tgt.displayHint)

	info, err := os.Stat(tgt.absPath)
	if err != nil {
		return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("inspect_images: %s is a directory", shown)
	}

	isPDF := isPDFMagic(tgt.absPath) || strings.EqualFold(filepath.Ext(tgt.absPath), ".pdf")
	if isPDF {
		if !isPDFMagic(tgt.absPath) {
			return nil, fmt.Errorf("inspect_images: %s does not contain a valid %%PDF- header", shown)
		}
		if pdfPage <= 0 {
			return nil, fmt.Errorf("inspect_images: %s is a PDF file; pass `page` (1-based) to render regions, or use `read({ path: %q })` to ingest the full PDF", shown, shown)
		}
		if t.PDFRenderPage == nil {
			return nil, fmt.Errorf("inspect_images: PDF page rendering is unavailable")
		}
		if info.Size() > MaxPDFIngestBytes {
			return nil, fmt.Errorf("inspect_images: %s is %.1f MiB (exceeds 250 MiB PDF limit)", shown, float64(info.Size())/(1024*1024))
		}

		loaded := make([]loadedInspectImage, 0, len(regions))
		for idx, r := range regions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			imgReg := r.toImageRegion()
			x1, y1, x2, y2, verr := ValidateNormalizedRegion(imgReg)
			if verr != nil {
				return nil, fmt.Errorf("inspect_images: regions[%d]: %w", idx, verr)
			}
			rendered, rerr := t.PDFRenderPage(ctx, tgt.absPath, pdfPage, imgReg)
			if rerr != nil {
				return nil, fmt.Errorf("inspect_images: %s regions[%d]: %w", shown, idx, rerr)
			}
			norm, nerr := NormalizeImage(rendered.PNG, "image/png")
			if nerr != nil {
				return nil, fmt.Errorf("inspect_images: %s regions[%d]: %w", shown, idx, nerr)
			}
			tileLbl, dispLbl := formatMultiRegionLabels(idx+1, r.Label, x1, y1, x2, y2)
			loaded = append(loaded, loadedInspectImage{
				Index:       idx + 1,
				AbsPath:     tgt.absPath,
				DisplayPath: fmt.Sprintf("%s p.%d — %s", shown, pdfPage, dispLbl),
				BaseName:    filepath.Base(tgt.absPath),
				TileLabel:   tileLbl,
				CropNote:    fmt.Sprintf("%d DPI", int(math.Round(rendered.DPI))),
				Norm:        norm,
			})
		}
		return loaded, nil
	}

	if pdfPage > 0 {
		return nil, fmt.Errorf("inspect_images: `page` is only supported for PDF files (%s is not a PDF)", shown)
	}
	if info.Size() > MaxRawImageFileBytes {
		return nil, fmt.Errorf("inspect_images: %s is %.1f MB (exceeds 50 MB image limit)", shown, float64(info.Size())/(1024*1024))
	}
	mime := detectImageMIME(tgt.absPath)
	if mime == "" {
		return nil, fmt.Errorf("inspect_images: %s is not a supported image (invalid or unsupported image signature)", shown)
	}
	data, err := os.ReadFile(tgt.absPath)
	if err != nil {
		return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
	}
	if sniffed := sniffImageMIME(data); sniffed != "" {
		mime = sniffed
	} else {
		return nil, fmt.Errorf("inspect_images: %s is not a supported image (invalid or unsupported image signature)", shown)
	}

	// Decode the full-resolution image ONCE, then extract all N regions cleanly.
	decoded, origMime, origW, origH, err := DecodeImageForCrop(data, mime)
	if err != nil {
		return nil, fmt.Errorf("inspect_images: %s: %w", shown, err)
	}

	loaded := make([]loadedInspectImage, 0, len(regions))
	for idx, r := range regions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cropped, cropRect, cerr := CropDecodedImage(decoded, r.toImageRegion())
		if cerr != nil {
			return nil, fmt.Errorf("inspect_images: %s regions[%d]: %w", shown, idx, cerr)
		}
		norm, nerr := NormalizeCroppedImage(cropped, origMime, origW, origH, len(data), cropRect)
		if nerr != nil {
			return nil, fmt.Errorf("inspect_images: %s regions[%d]: %w", shown, idx, nerr)
		}
		tileLbl, dispLbl := formatMultiRegionLabels(idx+1, r.Label, cropRect.NormX1, cropRect.NormY1, cropRect.NormX2, cropRect.NormY2)
		loaded = append(loaded, loadedInspectImage{
			Index:       idx + 1,
			AbsPath:     tgt.absPath,
			DisplayPath: fmt.Sprintf("%s — %s", shown, dispLbl),
			BaseName:    filepath.Base(tgt.absPath),
			TileLabel:   tileLbl,
			CropNote:    fmt.Sprintf("%dx%d px at (%d,%d)", cropRect.Width, cropRect.Height, cropRect.X1, cropRect.Y1),
			Norm:        norm,
		})
	}
	return loaded, nil
}

func formatMultiRegionLabels(oneBasedIdx int, rawLabel string, x1, y1, x2, y2 float64) (tileLabel, displayLabel string) {
	coords := fmt.Sprintf("(%.2f,%.2f-%.2f,%.2f)", x1, y1, x2, y2)
	lbl := strings.Join(strings.Fields(strings.TrimSpace(rawLabel)), " ")
	if lbl != "" {
		full := fmt.Sprintf("%s %s", lbl, coords)
		return full, full
	}
	// Contact sheet header already prefixes "[#N ", so omit redundant "#N" in tileLabel.
	return coords, fmt.Sprintf("#%d %s", oneBasedIdx, coords)
}

func formatInspectRegionAttr(r *ImageRegion, units string) string {
	if r == nil || r.X1 == nil || r.Y1 == nil || r.X2 == nil || r.Y2 == nil {
		return ""
	}
	if units == "px" {
		return fmt.Sprintf("%.0f,%.0f,%.0f,%.0fpx", *r.X1, *r.Y1, *r.X2, *r.Y2)
	}
	return fmt.Sprintf("%.3f,%.3f,%.3f,%.3f", *r.X1, *r.Y1, *r.X2, *r.Y2)
}

func (t *InspectImagesTool) runGlobalSynthesis(
	ctx context.Context,
	client provider.Client,
	modelID string,
	maxTokens int,
	reasoning string,
	prompt string,
	loaded []loadedInspectImage,
	findings []batchFinding,
	learnedCap int,
	emitProgress func(string),
) (string, int, error) {
	sheets, err := buildContactSheets(loaded, 4, 4)
	if err != nil {
		// Fall back to text-only synthesis if sheet rendering somehow fails.
		sheets = nil
	}
	var overviewUnits []visionUnit
	if len(sheets) > 0 {
		if u, uErr := contactSheetsToUnits(sheets, len(sheets)); uErr == nil {
			overviewUnits = u
		}
	}
	if learnedCap > 0 && len(overviewUnits) > learnedCap {
		overviewUnits = overviewUnits[:learnedCap]
	}

	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		blocks := buildSynthesisBlocks(prompt, loaded, findings, overviewUnits)
		req := provider.Request{
			Model:     modelID,
			System:    inspectImagesSystemPrompt,
			MaxTokens: maxTokens,
			Reasoning: reasoning,
			SessionID: t.SessionID,
			Messages: []provider.Message{
				{
					Role:    provider.RoleUser,
					Content: blocks,
					Time:    time.Now(),
					Meta:    map[string]string{"inspect_images": "synthesis"},
				},
			},
		}

		text, callErr := t.callVisionWithRetries(ctx, client, req, emitProgress)
		if callErr == nil {
			return text, len(overviewUnits), nil
		}
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}

		// If the synthesis call hits an image count/payload cap, gracefully reduce
		// overview sheets down to 0 (text-only synthesis of per-batch findings) so
		// we never throw away completed batch analyses.
		if len(overviewUnits) > 0 {
			if vErr := core.ClassifyVisionOrPayloadError(callErr); vErr != nil {
				switch vErr.Kind {
				case core.KindVisionUnsupported:
					overviewUnits = nil
					continue
				case core.KindImageCountCap:
					if vErr.HasMax && vErr.MaxAllowed >= 0 && vErr.MaxAllowed < len(overviewUnits) {
						overviewUnits = overviewUnits[:vErr.MaxAllowed]
					} else {
						overviewUnits = overviewUnits[:len(overviewUnits)/2]
					}
					continue
				case core.KindImagePayloadTooLarge:
					overviewUnits = overviewUnits[:len(overviewUnits)/2]
					continue
				}
			}
			if core.IsContextOverflow(callErr) {
				overviewUnits = overviewUnits[:len(overviewUnits)/2]
				continue
			}
		}

		return "", 0, fmt.Errorf("inspect_images: synthesis failed: %w", callErr)
	}
}

func (t *InspectImagesTool) callVisionWithRetries(
	ctx context.Context,
	client provider.Client,
	req provider.Request,
	emitProgress func(string),
) (string, error) {
	retries := 0
	for {
		text, err := t.callVisionOnce(ctx, client, req, emitProgress)
		if err == nil {
			return text, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if core.ClassifyVisionOrPayloadError(err) != nil || core.IsContextOverflow(err) {
			return "", err
		}
		if qErr := core.ClassifyQuotaOrCapacityError(err); qErr != nil && qErr.IsTerminalQuota() {
			return "", err
		}
		if isInspectNonRetryableError(err) {
			return "", err
		}
		if retries >= inspectMaxTransientRetries {
			return "", err
		}
		retries++
		delay := t.effectiveRetryDelay() * time.Duration(1<<(retries-1))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func isInspectNonRetryableError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"http 400", "status code 400",
		"http 401", "status code 401",
		"http 403", "status code 403",
		"http 404", "status code 404",
		"http 413", "status code 413",
		"invalid_request_error", "authentication_error", "permission_error",
		"invalid_api_key", "incorrect api key", "model_not_found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func (t *InspectImagesTool) callVisionOnce(
	ctx context.Context,
	client provider.Client,
	req provider.Request,
	emitProgress func(string),
) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, t.effectiveBatchTimeout())
	defer cancel()

	stopHB := startInspectHeartbeat(callCtx, t.effectiveHeartbeat(), func() {
		if emitProgress != nil {
			emitProgress("")
		}
	})
	defer stopHB()

	stream, err := client.Stream(callCtx, req)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	var finalMsgText strings.Builder
	var callUsage provider.Usage
	var streamErr error

	for ev := range stream {
		switch e := ev.(type) {
		case provider.EventTextDelta:
			sb.WriteString(e.Delta)
		case provider.EventUsage:
			callUsage = callUsage.Add(e.Usage)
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

	if t.OnUsage != nil && (callUsage.InputTokens > 0 || callUsage.OutputTokens > 0 || callUsage.CacheReadTokens > 0 || callUsage.CacheWriteTokens > 0 || callUsage.CostUSD > 0) {
		t.OnUsage(callUsage)
	}

	if streamErr != nil {
		return "", streamErr
	}
	if sb.Len() > 0 {
		return sb.String(), nil
	}
	return finalMsgText.String(), nil
}

func startInspectHeartbeat(ctx context.Context, interval time.Duration, pulse func()) func() {
	if pulse == nil || interval <= 0 {
		return func() {}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				pulse()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}

func formatSingleImageLabel(img loadedInspectImage) string {
	var extra []string
	if img.CropNote != "" {
		extra = append(extra, img.CropNote)
	}
	if img.Norm.Width > 0 && img.Norm.Height > 0 && img.CropNote != "" {
		extra = append(extra, fmt.Sprintf("displayed %dx%d", img.Norm.Width, img.Norm.Height))
	} else if img.Norm.OrigWidth > 0 && img.Norm.OrigHeight > 0 {
		extra = append(extra, fmt.Sprintf("%dx%d", img.Norm.OrigWidth, img.Norm.OrigHeight))
	}
	if len(extra) > 0 {
		return fmt.Sprintf("[#%d] %s (%s)", img.Index, img.DisplayPath, strings.Join(extra, ", "))
	}
	return fmt.Sprintf("[#%d] %s", img.Index, img.DisplayPath)
}

func inspectImageBlock(norm NormalizedImage, sourcePath string) provider.ImageBlock {
	return provider.ImageBlock{
		MimeType:   norm.MimeType,
		MediaType:  norm.MimeType,
		Data:       norm.RawBytes,
		SourcePath: sourcePath,
		SHA256:     norm.SHA256,
		Width:      norm.Width,
		Height:     norm.Height,
		OrigWidth:  norm.OrigWidth,
		OrigHeight: norm.OrigHeight,
	}
}

func contactSheetsToUnits(sheets []contactSheet, totalSheets int) ([]visionUnit, error) {
	units := make([]visionUnit, 0, len(sheets))
	for _, sh := range sheets {
		norm, err := NormalizeImage(sh.PNG, "image/png")
		if err != nil {
			return nil, err
		}
		var legend []string
		for _, item := range sh.Items {
			legend = append(legend, formatSingleImageLabel(item))
		}
		startIdx := sh.Items[0].Index
		endIdx := sh.Items[len(sh.Items)-1].Index
		label := fmt.Sprintf("Contact Sheet %d/%d (%dx%d grid, images #%d..#%d):\n%s",
			sh.SheetIndex, totalSheets, sh.Cols, sh.Rows, startIdx, endIdx, strings.Join(legend, "\n"))
		sourcePath := fmt.Sprintf("contact_sheet_%d.png", sh.SheetIndex)
		units = append(units, visionUnit{
			Label:      label,
			Image:      inspectImageBlock(norm, sourcePath),
			RawBytes:   len(norm.RawBytes),
			StartIndex: startIdx,
			EndIndex:   endIdx,
			IsSheet:    true,
		})
	}
	return units, nil
}

func buildDirectVisionBlocks(prompt string, loaded []loadedInspectImage, units []visionUnit, isContactSheet bool) []provider.Content {
	blocks := make([]provider.Content, 0, len(units)*2+2)
	var intro strings.Builder
	fmt.Fprintf(&intro, "User inspection request:\n%s\n\n", prompt)
	if isContactSheet {
		fmt.Fprintf(&intro, "Total images: %d, arranged into %d labeled contact-sheet grid(s). Every tile carries its `[#N filename]` header label.\n", len(loaded), len(units))
	} else {
		fmt.Fprintf(&intro, "Total images: %d.\n", len(loaded))
	}
	blocks = append(blocks, provider.TextBlock{Text: intro.String()})

	for _, u := range units {
		blocks = append(blocks, provider.TextBlock{Text: u.Label})
		blocks = append(blocks, u.Image)
	}

	blocks = append(blocks, provider.TextBlock{
		Text: "Provide your complete comparative Markdown report answering the user's request above, citing specific `[#N filename]` image references.",
	})
	return blocks
}

func buildBatchVisionBlocks(prompt string, totalImages int, batchNum int, units []visionUnit, isContactSheet bool) []provider.Content {
	blocks := make([]provider.Content, 0, len(units)*2+2)
	startIdx := units[0].StartIndex
	endIdx := units[len(units)-1].EndIndex

	var intro strings.Builder
	fmt.Fprintf(&intro, "Overall inspection request:\n%s\n\n", prompt)
	fmt.Fprintf(&intro, "This is Batch %d covering images #%d through #%d (of %d total images).", batchNum, startIdx, endIdx, totalImages)
	if isContactSheet {
		intro.WriteString(" Images are provided as labeled contact-sheet grid(s) with `[#N filename]` tile headers.")
	}
	intro.WriteString("\nExtract thorough, concrete findings for EVERY image in this batch (referencing `[#N filename]`), including exact visible text/OCR, visual defects/differences, standout candidates, and intra-batch comparisons. A final synthesis pass will compare all batches together.")
	blocks = append(blocks, provider.TextBlock{Text: intro.String()})

	for _, u := range units {
		blocks = append(blocks, provider.TextBlock{Text: u.Label})
		blocks = append(blocks, u.Image)
	}

	blocks = append(blocks, provider.TextBlock{
		Text: fmt.Sprintf("Output your detailed structured Markdown findings for Batch %d (images #%d..#%d) now.", batchNum, startIdx, endIdx),
	})
	return blocks
}

func buildSynthesisBlocks(prompt string, loaded []loadedInspectImage, findings []batchFinding, overviewSheets []visionUnit) []provider.Content {
	blocks := make([]provider.Content, 0, len(overviewSheets)*2+2)
	var sb strings.Builder
	fmt.Fprintf(&sb, "Original inspection request:\n%s\n\n", prompt)
	fmt.Fprintf(&sb, "All %d images were inspected across %d batches.\n\n", len(loaded), len(findings))
	sb.WriteString("## Complete Image Manifest\n")
	for _, img := range loaded {
		fmt.Fprintf(&sb, "- %s\n", formatSingleImageLabel(img))
	}
	sb.WriteString("\n## Per-Batch Findings\n")
	for _, f := range findings {
		fmt.Fprintf(&sb, "\n### Batch %d (images #%d..#%d)\n%s\n", f.BatchIndex, f.StartImage, f.EndImage, f.Text)
	}
	if len(overviewSheets) > 0 {
		fmt.Fprintf(&sb, "\n## Global Visual Overview\nBelow are %d labeled overview contact sheet(s) spanning all %d images so you can visually cross-compare images from different batches side by side.\n",
			len(overviewSheets), len(loaded))
	}
	blocks = append(blocks, provider.TextBlock{Text: sb.String()})

	for _, sh := range overviewSheets {
		blocks = append(blocks, provider.TextBlock{Text: sh.Label})
		blocks = append(blocks, sh.Image)
	}

	blocks = append(blocks, provider.TextBlock{
		Text: fmt.Sprintf("Synthesize ALL batch findings and the visual overview into ONE unified, complete, untruncated Markdown report directly answering the original request across all %d images. Reconcile cross-batch comparisons and rankings consistently and cite exact `[#N filename]` references.", len(loaded)),
	})
	return blocks
}

// buildContactSheets renders pure-Go labeled PNG contact-sheet grid(s) with at
// most maxCols*maxRows tiles per sheet, keeping every canvas <= 1568px on its
// longest edge.
func buildContactSheets(items []loadedInspectImage, maxCols, maxRows int) ([]contactSheet, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if maxCols < 1 {
		maxCols = 1
	}
	if maxRows < 1 {
		maxRows = 1
	}
	perSheet := maxCols * maxRows
	var sheets []contactSheet
	for start := 0; start < len(items); start += perSheet {
		end := minInt(start+perSheet, len(items))
		chunk := items[start:end]
		sh, err := renderContactSheetPNG(chunk, len(sheets)+1, maxCols, maxRows)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, sh)
	}
	return sheets, nil
}

func contactSheetGridDims(n, maxCols, maxRows int) (int, int) {
	if n <= 1 {
		return 1, 1
	}
	if n <= 3 && maxCols >= n {
		return n, 1
	}
	cols := int(math.Ceil(math.Sqrt(float64(n))))
	if cols > maxCols {
		cols = maxCols
	}
	if cols < 1 {
		cols = 1
	}
	rows := (n + cols - 1) / cols
	for rows > maxRows && cols < maxCols {
		cols++
		rows = (n + cols - 1) / cols
	}
	return cols, rows
}

func renderContactSheetPNG(chunk []loadedInspectImage, sheetIdx, maxCols, maxRows int) (contactSheet, error) {
	cols, rows := contactSheetGridDims(len(chunk), maxCols, maxRows)

	decoded := make([]image.Image, len(chunk))
	ratios := make([]float64, 0, len(chunk))
	maxSrcW := 0
	for i, item := range chunk {
		_, format, err := decodeImageConfig(item.Norm.RawBytes)
		if err != nil {
			return contactSheet{}, fmt.Errorf("decode config %s: %w", item.DisplayPath, err)
		}
		img, err := decodeImage(item.Norm.RawBytes, format)
		if err != nil {
			return contactSheet{}, fmt.Errorf("decode %s: %w", item.DisplayPath, err)
		}
		decoded[i] = img
		b := img.Bounds()
		if b.Dx() > 0 && b.Dy() > 0 {
			ratios = append(ratios, float64(b.Dy())/float64(b.Dx()))
			if b.Dx() > maxSrcW {
				maxSrcW = b.Dx()
			}
		}
	}

	aspect := 0.75
	if len(ratios) > 0 {
		sort.Float64s(ratios)
		aspect = ratios[len(ratios)/2]
		if aspect < 0.55 {
			aspect = 0.55
		} else if aspect > 1.80 {
			aspect = 1.80
		}
	}

	const (
		outerPad = 8
		gap      = 8
		headerH  = 26
	)

	maxCellW := (maxImageDimension - 2*outerPad - (cols-1)*gap) / cols
	cellW := maxCellW
	if len(chunk) == 1 && maxSrcW > 0 {
		cellW = minInt(maxCellW, maxInt(360, maxSrcW+2))
	}
	tileImgH := int(math.Round(float64(cellW) * aspect))
	if tileImgH < 64 {
		tileImgH = 64
	}

	totalH := 2*outerPad + rows*(headerH+tileImgH) + (rows-1)*gap
	if totalH > maxImageDimension {
		availCellH := (maxImageDimension - 2*outerPad - (rows-1)*gap) / rows
		tileImgH = maxInt(64, availCellH-headerH)
		cellW = minInt(maxCellW, maxInt(200, int(math.Round(float64(tileImgH)/aspect))))
	}

	cellH := headerH + tileImgH
	canvasW := 2*outerPad + cols*cellW + (cols-1)*gap
	canvasH := 2*outerPad + rows*cellH + (rows-1)*gap

	canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	bgColor := color.RGBA{R: 15, G: 18, B: 26, A: 255}
	borderColor := color.RGBA{R: 62, G: 70, B: 92, A: 255}
	headerColor := color.RGBA{R: 26, G: 31, B: 46, A: 255}
	tileBgColor := color.RGBA{R: 22, G: 26, B: 36, A: 255}
	labelColor := color.RGBA{R: 245, G: 247, B: 252, A: 255}

	stdDraw.Draw(canvas, canvas.Bounds(), image.NewUniform(bgColor), image.Point{}, stdDraw.Src)

	fontScale := 2
	if cellW < 260 {
		fontScale = 1
	}

	for i, item := range chunk {
		r := i / cols
		c := i % cols
		tx := outerPad + c*(cellW+gap)
		ty := outerPad + r*(cellH+gap)

		tileRect := image.Rect(tx, ty, tx+cellW, ty+cellH)
		stdDraw.Draw(canvas, tileRect, image.NewUniform(borderColor), image.Point{}, stdDraw.Src)

		hdrRect := image.Rect(tx+1, ty+1, tx+cellW-1, ty+headerH)
		stdDraw.Draw(canvas, hdrRect, image.NewUniform(headerColor), image.Point{}, stdDraw.Src)

		imgArea := image.Rect(tx+1, ty+headerH, tx+cellW-1, ty+cellH-1)
		stdDraw.Draw(canvas, imgArea, image.NewUniform(tileBgColor), image.Point{}, stdDraw.Src)

		src := decoded[i]
		sb := src.Bounds()
		if sb.Dx() > 0 && sb.Dy() > 0 && imgArea.Dx() > 0 && imgArea.Dy() > 0 {
			fitW, fitH := fitDimensions(sb.Dx(), sb.Dy(), imgArea.Dx(), imgArea.Dy())
			dx := imgArea.Min.X + (imgArea.Dx()-fitW)/2
			dy := imgArea.Min.Y + (imgArea.Dy()-fitH)/2
			dstRect := image.Rect(dx, dy, dx+fitW, dy+fitH)
			xdraw.BiLinear.Scale(canvas, dstRect, src, sb, stdDraw.Over, nil)
		}

		var label string
		if item.TileLabel != "" {
			label = formatContactSheetRegionTileLabel(item.Index, item.TileLabel, hdrRect.Dx()-10, fontScale)
		} else {
			label = formatContactSheetTileLabel(item.Index, item.BaseName, hdrRect.Dx()-10, fontScale)
		}
		textH := 7 * fontScale
		textY := hdrRect.Min.Y + (hdrRect.Dy()-textH)/2
		drawBitmapText(canvas, hdrRect.Min.X+6, textY, label, fontScale, labelColor)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return contactSheet{}, fmt.Errorf("encode contact sheet PNG: %w", err)
	}

	return contactSheet{
		SheetIndex: sheetIdx,
		PNG:        buf.Bytes(),
		Width:      canvasW,
		Height:     canvasH,
		Cols:       cols,
		Rows:       rows,
		Items:      append([]loadedInspectImage(nil), chunk...),
	}, nil
}

func formatContactSheetTileLabel(index int, baseName string, maxPixels, scale int) string {
	charAdvance := 6 * scale
	if charAdvance <= 0 {
		charAdvance = 6
	}
	maxChars := maxPixels / charAdvance
	if maxChars < 4 {
		maxChars = 4
	}
	full := fmt.Sprintf("[#%d %s]", index, baseName)
	if len(full) <= maxChars {
		return full
	}
	prefix := fmt.Sprintf("[#%d ", index)
	avail := maxChars - len(prefix) - 1 // reserve closing ']'
	if avail <= 0 {
		short := fmt.Sprintf("[#%d]", index)
		if len(short) > maxChars {
			return short[:maxChars]
		}
		return short
	}
	if avail >= 6 && len(baseName) > avail {
		return prefix + "..." + baseName[len(baseName)-(avail-3):] + "]"
	}
	if len(baseName) > avail {
		return prefix + baseName[len(baseName)-avail:] + "]"
	}
	return prefix + baseName + "]"
}

func formatContactSheetRegionTileLabel(index int, tileLabel string, maxPixels, scale int) string {
	charAdvance := 6 * scale
	if charAdvance <= 0 {
		charAdvance = 6
	}
	maxChars := maxPixels / charAdvance
	if maxChars < 4 {
		maxChars = 4
	}
	full := fmt.Sprintf("[#%d %s]", index, tileLabel)
	if len(full) <= maxChars {
		return full
	}
	prefix := fmt.Sprintf("[#%d ", index)
	avail := maxChars - len(prefix) - 1
	if avail <= 0 {
		short := fmt.Sprintf("[#%d]", index)
		if len(short) > maxChars {
			return short[:maxChars]
		}
		return short
	}
	if avail >= 6 && len(tileLabel) > avail {
		return prefix + tileLabel[:avail-3] + "...]"
	}
	if len(tileLabel) > avail {
		return prefix + tileLabel[:avail] + "]"
	}
	return prefix + tileLabel + "]"
}

// naturalLess compares strings using natural numeric ordering (frame_2.png < frame_10.png)
// without integer overflow on arbitrarily long digit runs.
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isASCIIDigit(ca) && isASCIIDigit(cb) {
			ea := ia
			for ea < len(a) && isASCIIDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isASCIIDigit(b[eb]) {
				eb++
			}
			na := strings.TrimLeft(a[ia:ea], "0")
			nb := strings.TrimLeft(b[ib:eb], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			ia, ib = ea, eb
			continue
		}
		la, lb := toLowerASCII(ca), toLowerASCII(cb)
		if la != lb {
			return la < lb
		}
		ia++
		ib++
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func clipPromptPreview(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(collapsed) <= maxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return strings.TrimRight(string(runes[:maxRunes-1]), " ") + "…"
}

func imageNoun(n int) string {
	if n == 1 {
		return "image"
	}
	return "images"
}

func sheetNoun(n int) string {
	if n == 1 {
		return "sheet"
	}
	return "sheets"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// drawBitmapText renders crisp ASCII text onto dst using the built-in 5x7
// bitmap font (zero external font dependencies).
func drawBitmapText(dst *image.RGBA, x, y int, text string, scale int, col color.RGBA) {
	if scale < 1 {
		scale = 1
	}
	bounds := dst.Bounds()
	curX := x
	for _, r := range text {
		var glyph [7]uint8
		if r >= 32 && r <= 126 {
			glyph = bitmapFont5x7[r-32]
		} else {
			glyph = bitmapFont5x7['?'-32]
		}
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for bit := 0; bit < 5; bit++ {
				if bits&(1<<(4-bit)) == 0 {
					continue
				}
				px0 := curX + bit*scale
				py0 := y + row*scale
				for sy := 0; sy < scale; sy++ {
					py := py0 + sy
					if py < bounds.Min.Y || py >= bounds.Max.Y {
						continue
					}
					for sx := 0; sx < scale; sx++ {
						px := px0 + sx
						if px < bounds.Min.X || px >= bounds.Max.X {
							continue
						}
						dst.SetRGBA(px, py, col)
					}
				}
			}
		}
		curX += 6 * scale
	}
}

// bitmapFont5x7 covers printable ASCII 0x20 (' ') through 0x7E ('~').
// Each entry is 7 rows; bits 4..0 encode columns left-to-right.
var bitmapFont5x7 = [95][7]uint8{
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, // ' ' (32)
	{0x04, 0x04, 0x04, 0x04, 0x04, 0x00, 0x04}, // '!'
	{0x0A, 0x0A, 0x00, 0x00, 0x00, 0x00, 0x00}, // '"'
	{0x0A, 0x0A, 0x1F, 0x0A, 0x1F, 0x0A, 0x0A}, // '#'
	{0x04, 0x0F, 0x14, 0x0E, 0x05, 0x1E, 0x04}, // '$'
	{0x18, 0x19, 0x02, 0x04, 0x08, 0x13, 0x03}, // '%'
	{0x08, 0x14, 0x14, 0x08, 0x15, 0x12, 0x0D}, // '&'
	{0x04, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00}, // '\''
	{0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02}, // '('
	{0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08}, // ')'
	{0x00, 0x0A, 0x04, 0x1F, 0x04, 0x0A, 0x00}, // '*'
	{0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00}, // '+'
	{0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x08}, // ','
	{0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00}, // '-'
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C}, // '.'
	{0x01, 0x01, 0x02, 0x04, 0x08, 0x10, 0x10}, // '/'
	{0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E}, // '0'
	{0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E}, // '1'
	{0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F}, // '2'
	{0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E}, // '3'
	{0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02}, // '4'
	{0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E}, // '5'
	{0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E}, // '6'
	{0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08}, // '7'
	{0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E}, // '8'
	{0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C}, // '9'
	{0x00, 0x04, 0x04, 0x00, 0x04, 0x04, 0x00}, // ':'
	{0x00, 0x04, 0x04, 0x00, 0x04, 0x04, 0x08}, // ';'
	{0x02, 0x04, 0x08, 0x10, 0x08, 0x04, 0x02}, // '<'
	{0x00, 0x00, 0x1F, 0x00, 0x1F, 0x00, 0x00}, // '='
	{0x08, 0x04, 0x02, 0x01, 0x02, 0x04, 0x08}, // '>'
	{0x0E, 0x11, 0x01, 0x02, 0x04, 0x00, 0x04}, // '?'
	{0x0E, 0x11, 0x17, 0x15, 0x17, 0x10, 0x0E}, // '@'
	{0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11}, // 'A'
	{0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E}, // 'B'
	{0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E}, // 'C'
	{0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C}, // 'D'
	{0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F}, // 'E'
	{0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10}, // 'F'
	{0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F}, // 'G'
	{0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11}, // 'H'
	{0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E}, // 'I'
	{0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C}, // 'J'
	{0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11}, // 'K'
	{0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F}, // 'L'
	{0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11}, // 'M'
	{0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11}, // 'N'
	{0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E}, // 'O'
	{0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10}, // 'P'
	{0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D}, // 'Q'
	{0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11}, // 'R'
	{0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E}, // 'S'
	{0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04}, // 'T'
	{0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E}, // 'U'
	{0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04}, // 'V'
	{0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11}, // 'W'
	{0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11}, // 'X'
	{0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04}, // 'Y'
	{0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F}, // 'Z'
	{0x0E, 0x08, 0x08, 0x08, 0x08, 0x08, 0x0E}, // '['
	{0x10, 0x10, 0x08, 0x04, 0x02, 0x01, 0x01}, // '\\'
	{0x0E, 0x02, 0x02, 0x02, 0x02, 0x02, 0x0E}, // ']'
	{0x04, 0x0A, 0x11, 0x00, 0x00, 0x00, 0x00}, // '^'
	{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F}, // '_'
	{0x08, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00}, // '`'
	{0x00, 0x00, 0x0E, 0x01, 0x0F, 0x11, 0x0F}, // 'a'
	{0x10, 0x10, 0x1E, 0x11, 0x11, 0x11, 0x1E}, // 'b'
	{0x00, 0x00, 0x0E, 0x10, 0x10, 0x11, 0x0E}, // 'c'
	{0x01, 0x01, 0x0F, 0x11, 0x11, 0x11, 0x0F}, // 'd'
	{0x00, 0x00, 0x0E, 0x11, 0x1F, 0x10, 0x0E}, // 'e'
	{0x06, 0x08, 0x1E, 0x08, 0x08, 0x08, 0x08}, // 'f'
	{0x00, 0x00, 0x0F, 0x11, 0x0F, 0x01, 0x0E}, // 'g'
	{0x10, 0x10, 0x1E, 0x11, 0x11, 0x11, 0x11}, // 'h'
	{0x04, 0x00, 0x0C, 0x04, 0x04, 0x04, 0x0E}, // 'i'
	{0x02, 0x00, 0x06, 0x02, 0x02, 0x12, 0x0C}, // 'j'
	{0x10, 0x10, 0x12, 0x14, 0x18, 0x14, 0x12}, // 'k'
	{0x0C, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E}, // 'l'
	{0x00, 0x00, 0x1A, 0x15, 0x15, 0x11, 0x11}, // 'm'
	{0x00, 0x00, 0x1E, 0x11, 0x11, 0x11, 0x11}, // 'n'
	{0x00, 0x00, 0x0E, 0x11, 0x11, 0x11, 0x0E}, // 'o'
	{0x00, 0x00, 0x1E, 0x11, 0x1E, 0x10, 0x10}, // 'p'
	{0x00, 0x00, 0x0F, 0x11, 0x0F, 0x01, 0x01}, // 'q'
	{0x00, 0x00, 0x16, 0x18, 0x10, 0x10, 0x10}, // 'r'
	{0x00, 0x00, 0x0F, 0x10, 0x0E, 0x01, 0x1E}, // 's'
	{0x08, 0x08, 0x1E, 0x08, 0x08, 0x09, 0x06}, // 't'
	{0x00, 0x00, 0x11, 0x11, 0x11, 0x11, 0x0F}, // 'u'
	{0x00, 0x00, 0x11, 0x11, 0x11, 0x0A, 0x04}, // 'v'
	{0x00, 0x00, 0x11, 0x11, 0x15, 0x15, 0x0A}, // 'w'
	{0x00, 0x00, 0x11, 0x0A, 0x04, 0x0A, 0x11}, // 'x'
	{0x00, 0x00, 0x11, 0x11, 0x0F, 0x01, 0x0E}, // 'y'
	{0x00, 0x00, 0x1F, 0x02, 0x04, 0x08, 0x1F}, // 'z'
	{0x02, 0x04, 0x04, 0x08, 0x04, 0x04, 0x02}, // '{'
	{0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04}, // '|'
	{0x08, 0x04, 0x04, 0x02, 0x04, 0x04, 0x08}, // '}'
	{0x00, 0x08, 0x15, 0x02, 0x00, 0x00, 0x00}, // '~'
}
