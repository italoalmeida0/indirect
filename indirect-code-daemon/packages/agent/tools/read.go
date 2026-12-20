// Package tools implements the built-in tools: read, write, edit, bash, glob.
package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// LinePrefixNotice is frontend-only. It is never included in the AI-visible
// read/write/edit content.
const LinePrefixNotice = "[Note: The line prefix \"<number>:\" is for line identification only and is not part of the file content.]\n"

// MaxPDFIngestBytes is the hard file-size limit for native PDF ingestion
// (250 MiB). There is no arbitrary page-count cap.
const MaxPDFIngestBytes int64 = 250 << 20

// PDFIngestFile describes one generated file inside a PDF ingestion cache dir.
type PDFIngestFile struct {
	Path        string `json:"path"` // relative inside CacheDir, e.g. "index.md", "images/p001-img01.png"
	Kind        string `json:"kind"` // "index" | "markdown" | "image" | "page"
	Size        int64  `json:"size"`
	PageRange   string `json:"page_range,omitempty"`
	Description string `json:"description,omitempty"`
}

// PDFIngestResult summarizes the cached output of native PDF ingestion.
type PDFIngestResult struct {
	CacheDir    string          `json:"cache_dir"`
	SHA256      string          `json:"sha256"`
	SourceName  string          `json:"source_name"`
	SourceBytes int64           `json:"source_bytes"`
	PageCount   int             `json:"page_count"`
	Mode        string          `json:"mode"`  // "vision" | "text"
	CacheStatus string          `json:"cache"` // "hit" | "miss" | "upgraded"
	Warning     string          `json:"warning,omitempty"`
	Files       []PDFIngestFile `json:"files"`
}

// PDFIngestFunc extracts a PDF at absPath into a read-only cache directory and
// returns its structured index.
type PDFIngestFunc func(ctx context.Context, absPath string, progress func(string)) (PDFIngestResult, error)

// PDFPageRenderResult holds a high-DPI rasterized PDF page or normalized crop region.
type PDFPageRenderResult struct {
	PNG        []byte
	Width      int
	Height     int
	FullWidth  int
	FullHeight int
	DPI        float64
	PageCount  int
	PageNumber int // 1-based page number
}

// PDFRenderPageFunc renders a 1-based PDF page (or normalized 0..1 region on
// that page) directly from the vector PDF at high DPI.
type PDFRenderPageFunc func(ctx context.Context, absPath string, page int, region *ImageRegion) (*PDFPageRenderResult, error)

type ReadTool struct {
	CWD     string
	Sandbox *Sandbox
	Changes ChangeTracker
	// BrainDir is the absolute path of the per-session private workspace.
	// Scratch-space reads are never tracked: they are not user-facing changes.
	BrainDir string
	// FileTracker optionally records files read during this session so
	// WriteTool can guard against overwriting unread existing files.
	FileTracker *FileTracker
	// NestedAgents, when wired, lazily discovers nested AGENTS.md files along
	// ancestor directories between workspace root and each read file's directory
	// (deduplicated per session).
	NestedAgents *NestedAgentsTracker
	// OnNestedAgents, when set, receives newly discovered nested AGENTS.md
	// documents instead of appending them directly to the read result.
	OnNestedAgents func(docs []NestedAgentsDoc)
	// PathRulesContext optionally returns formatted path-scoped rules matched
	// for absPath (deduplicated once per session by the host's PathRuleMatcher).
	PathRulesContext func(absPath string) string
	// PDFIngest, when set, handles PDF files natively (detected by %PDF- magic
	// bytes) into a content-addressed read-only cache of Markdown, extracted
	// images, and rendered page PNGs instead of browser conversion.
	PDFIngest PDFIngestFunc
	// PDFRenderPage, when set, renders a single 1-based PDF page or normalized
	// region directly at high vector DPI (up to 600 DPI).
	PDFRenderPage PDFRenderPageFunc
	// Convert, when set, asks a connected browser to convert files the tool
	// cannot parse natively (PDF, docx, odt, epub, rtf, rst, ipynb) using the
	// same pipeline as attachments. Nil means no browser assist: binary
	// files are refused as before.
	Convert func(ctx context.Context, filename string, b64data string) (string, error)
}

type readArgs struct {
	Path   string       `json:"path"`
	Offset int          `json:"offset,omitempty"`
	Limit  int          `json:"limit,omitempty"`
	Page   int          `json:"page,omitempty"`
	Region *ImageRegion `json:"region,omitempty"`
}

const readSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Path to the file to read (relative or absolute)"},"offset":{"type":"integer","description":"Line number to start reading from (1-indexed, text files only)"},"limit":{"type":"integer","description":"Maximum number of lines to read (text files only)"},"page":{"type":"integer","minimum":1,"description":"1-based page number to render as a crisp image (PDF files only). Combine with region for high-DPI vector zoom."},"region":{"type":"object","description":"Optional crop/zoom region for images (full-resolution crop before resize) or PDF pages (high-DPI vector render).","properties":{"x1":{"type":"number","description":"Left coordinate (0.0..1.0 in norm units, or pixels when units='px')"},"y1":{"type":"number","description":"Top coordinate (0.0..1.0 in norm units, or pixels when units='px')"},"x2":{"type":"number","description":"Right coordinate (must be > x1)"},"y2":{"type":"number","description":"Bottom coordinate (must be > y1)"},"units":{"type":"string","enum":["norm","px"],"description":"Coordinate units: 'norm' (default, 0.0..1.0) or 'px' (images only)"}},"required":["x1","y1","x2","y2"]}},"required":["path"]}`

func (t *ReadTool) Name() string { return "read" }
func (t *ReadTool) Description() string {
	const regionZoomHint = " Pass `region` ({x1,y1,x2,y2, units?:'norm'|'px'}) on an image to crop full-resolution pixels before resizing and zoom into fine text or visual details."
	const batchVisionHint = " For comparing or analyzing many images or frames at once (e.g. 10-64 video frames, generated variants, or multi-screen QA), prefer inspect_images (runs in a fresh isolated context without bloating your main conversation) or compose a labeled contact-sheet/montage grid combining multiple frames into a single comparison image so you can inspect them side-by-side in one read."
	if t.PDFIngest != nil || t.PDFRenderPage != nil {
		return "Read the contents of a file. Supports text files, images (jpg, png, gif, webp, bmp), and PDFs (natively extracted into a read-only cache of Markdown files, extracted images, and rendered page PNGs). Images are sent as attachments." + regionZoomHint + " On PDFs, pass `page` (1-based) and optional normalized `region` (0.0..1.0) to render crisp high-DPI vector zooms of tables, small text, charts, or diagrams." + batchVisionHint + " docx, odt, epub, rtf, rst and ipynb are converted to text when a browser is connected, otherwise refused as binary. For text files, output is truncated to 2000 lines or 50KB (whichever is hit first). Use offset/limit for large files. When you need the full file, continue with offset until complete."
	}
	return "Read the contents of a file. Supports text files and images (jpg, png, gif, webp, bmp). Images are sent as attachments." + regionZoomHint + batchVisionHint + " PDF, docx, odt, epub, rtf, rst and ipynb are converted to text when a browser is connected, otherwise refused as binary. For text files, output is truncated to 2000 lines or 50KB (whichever is hit first). Use offset/limit for large files. When you need the full file, continue with offset until complete."
}
func (t *ReadTool) Schema() json.RawMessage { return json.RawMessage(readSchema) }

func (t *ReadTool) ToolConcurrencyClass(json.RawMessage) string { return "read" }

func (t *ReadTool) ToolTargetPaths(raw json.RawMessage) []string {
	var a struct {
		Path string `json:"path"`
	}
	if err := unmarshalToolArgsNoRequired(t.Name(), raw, &a); err != nil || strings.TrimSpace(a.Path) == "" {
		return nil
	}
	if p := canonicalTargetPath(t.CWD, a.Path); p != "" {
		return []string{p}
	}
	return nil
}

func (t *ReadTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var a readArgs
	if err := unmarshalToolArgs(t.Name(), t.Schema(), raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if a.Path == "" {
		return core.ToolResult{}, requiredFieldErr("path is required", t.Schema())
	}
	if a.Page < 0 {
		return core.ToolResult{}, fmt.Errorf("page must be a 1-based positive integer")
	}
	path := resolvePath(t.CWD, a.Path)
	if err := t.Sandbox.CheckReadPath(path); err != nil {
		return core.ToolResult{}, err
	}
	shown := t.Sandbox.DisplayPath(path, a.Path)

	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if suggestions := suggestSiblingFiles(path, t.Sandbox); len(suggestions) > 0 {
				return core.ToolResult{}, fmt.Errorf("%w (Did you mean: %s?)", err, strings.Join(suggestions, ", "))
			}
		}
		return core.ToolResult{}, err
	}
	if info.IsDir() {
		return core.ToolResult{}, fmt.Errorf("%s is a directory", shown)
	}

	// Image detection is based on magic bytes, not the file extension. Image
	// files deliberately bypass the text input cap because they are resized
	// before being put in the provider request, subject to the 50MB pre-read cap.
	if mime := detectImageMIME(path); mime != "" {
		if a.Page > 0 {
			return core.ToolResult{}, fmt.Errorf("page is only supported for PDF files")
		}
		if a.Region != nil {
			if _, _, _, _, _, err := ValidateImageRegionSyntax(a.Region); err != nil {
				return core.ToolResult{}, err
			}
		}
		if info.Size() > MaxRawImageFileBytes {
			return core.ToolResult{}, fmt.Errorf("%s is %.1f MB (exceeds 50 MB image limit)", shown, float64(info.Size())/(1024*1024))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return core.ToolResult{}, err
		}
		if sniffed := sniffImageMIME(data); sniffed != "" {
			mime = sniffed
		}
		var norm NormalizedImage
		var cropRect *CropRect
		var normErr error
		if a.Region != nil {
			var normPtr *NormalizedImage
			normPtr, cropRect, normErr = CropAndNormalizeImage(data, mime, a.Region)
			if normErr != nil {
				if errors.Is(normErr, ErrInvalidImageRegion) {
					return core.ToolResult{}, normErr
				}
				return core.ToolResult{Content: []provider.Content{
					provider.TextBlock{Text: fmt.Sprintf("Image %s [%s]\n%s", shown, mime, normErr)},
				}, Attrs: []core.Attr{{Key: "media", Value: mime}}}, nil
			}
			norm = *normPtr
		} else {
			norm, normErr = NormalizeImage(data, mime)
			if normErr != nil {
				return core.ToolResult{Content: []provider.Content{
					provider.TextBlock{Text: fmt.Sprintf("Image %s [%s]\n%s", shown, mime, normErr)},
				}, Attrs: []core.Attr{{Key: "media", Value: mime}}}, nil
			}
		}
		text := fmt.Sprintf("Image %s [%s]", shown, norm.MimeType)
		if len(norm.Hints) > 0 {
			text += "\n" + strings.Join(norm.Hints, "\n")
		}
		shaPrefix := norm.SHA256
		if len(shaPrefix) > 16 {
			shaPrefix = shaPrefix[:16]
		}
		attrs := []core.Attr{
			{Key: "media", Value: norm.MimeType},
			{Key: "orig_media", Value: norm.OrigMime},
			{Key: "width", Value: strconv.Itoa(norm.Width)},
			{Key: "height", Value: strconv.Itoa(norm.Height)},
			{Key: "orig_width", Value: strconv.Itoa(norm.OrigWidth)},
			{Key: "orig_height", Value: strconv.Itoa(norm.OrigHeight)},
			{Key: "bytes", Value: strconv.Itoa(len(norm.RawBytes))},
			{Key: "orig_bytes", Value: strconv.Itoa(norm.OrigBytes)},
			{Key: "sha256", Value: shaPrefix},
		}
		details := map[string]any{
			"media":            norm.MimeType,
			"orig_media":       norm.OrigMime,
			"width":            norm.Width,
			"height":           norm.Height,
			"orig_width":       norm.OrigWidth,
			"orig_height":      norm.OrigHeight,
			"bytes":            len(norm.RawBytes),
			"orig_bytes":       norm.OrigBytes,
			"path":             shown,
			"blob_sha256":      norm.SHA256,
			"preview_data_url": norm.PreviewDataURL,
		}
		if cropRect != nil {
			attrs = append(attrs,
				core.Attr{Key: "crop_region", Value: fmt.Sprintf("%.3f,%.3f,%.3f,%.3f", cropRect.NormX1, cropRect.NormY1, cropRect.NormX2, cropRect.NormY2)},
				core.Attr{Key: "crop_px", Value: fmt.Sprintf("%d,%d,%d,%d", cropRect.X1, cropRect.Y1, cropRect.X2, cropRect.Y2)},
			)
			details["crop_region"] = map[string]float64{
				"x1": cropRect.NormX1,
				"y1": cropRect.NormY1,
				"x2": cropRect.NormX2,
				"y2": cropRect.NormY2,
			}
			details["crop_rect"] = map[string]int{
				"x1":     cropRect.X1,
				"y1":     cropRect.Y1,
				"x2":     cropRect.X2,
				"y2":     cropRect.Y2,
				"width":  cropRect.Width,
				"height": cropRect.Height,
			}
		}
		return core.ToolResult{
			Content: []provider.Content{
				provider.TextBlock{Text: text},
				provider.ImageBlock{
					MimeType:   norm.MimeType,
					MediaType:  norm.MimeType,
					Data:       norm.RawBytes,
					SourcePath: shown,
					SHA256:     norm.SHA256,
					Width:      norm.Width,
					Height:     norm.Height,
					OrigWidth:  norm.OrigWidth,
					OrigHeight: norm.OrigHeight,
				},
			},
			Attrs:   attrs,
			Details: details,
		}, nil
	}

	// Native PDF handling detects PDFs by magic bytes (%PDF- within first 1024
	// bytes per PDF §7.5.2), bypassing the 100 MB text buffer cap and the 4 MB
	// browser-conversion cap. PDFs are never change-tracked.
	if isPDFMagic(path) {
		if a.Page == 0 && a.Region != nil {
			return core.ToolResult{}, fmt.Errorf("region on a PDF file requires a 1-based page number")
		}
		if a.Page >= 1 {
			if t.PDFRenderPage == nil {
				return core.ToolResult{}, fmt.Errorf("PDF page rendering is unavailable")
			}
			var regX1, regY1, regX2, regY2 float64
			if a.Region != nil {
				var regErr error
				regX1, regY1, regX2, regY2, regErr = ValidateNormalizedRegion(a.Region)
				if regErr != nil {
					return core.ToolResult{}, regErr
				}
			}
			if info.Size() > MaxPDFIngestBytes {
				return core.ToolResult{}, fmt.Errorf("%s is %.1f MiB (exceeds 250 MiB PDF limit)", shown, float64(info.Size())/(1024*1024))
			}
			rendered, rerr := t.PDFRenderPage(ctx, path, a.Page, a.Region)
			if rerr != nil {
				return core.ToolResult{}, rerr
			}
			norm, normErr := NormalizeImage(rendered.PNG, "image/png")
			if normErr != nil {
				return core.ToolResult{}, fmt.Errorf("normalize rendered PDF page %d: %w", a.Page, normErr)
			}
			dpiRounded := int(math.Round(rendered.DPI))
			var pdfHint string
			if a.Region != nil {
				pdfHint = fmt.Sprintf("[PDF page %d/%d region (%.2f,%.2f)-(%.2f,%.2f) rendered at %d DPI (%dx%d; virtual full page %dx%d).]",
					rendered.PageNumber, rendered.PageCount, regX1, regY1, regX2, regY2, dpiRounded, norm.Width, norm.Height, rendered.FullWidth, rendered.FullHeight)
			} else {
				pdfHint = fmt.Sprintf("[PDF page %d/%d rendered at %d DPI (%dx%d).]",
					rendered.PageNumber, rendered.PageCount, dpiRounded, norm.Width, norm.Height)
			}
			text := fmt.Sprintf("Image %s [%s]\n%s", shown, norm.MimeType, pdfHint)
			shaPrefix := norm.SHA256
			if len(shaPrefix) > 16 {
				shaPrefix = shaPrefix[:16]
			}
			attrs := []core.Attr{
				{Key: "media", Value: norm.MimeType},
				{Key: "orig_media", Value: norm.OrigMime},
				{Key: "width", Value: strconv.Itoa(norm.Width)},
				{Key: "height", Value: strconv.Itoa(norm.Height)},
				{Key: "orig_width", Value: strconv.Itoa(norm.OrigWidth)},
				{Key: "orig_height", Value: strconv.Itoa(norm.OrigHeight)},
				{Key: "bytes", Value: strconv.Itoa(len(norm.RawBytes))},
				{Key: "orig_bytes", Value: strconv.Itoa(norm.OrigBytes)},
				{Key: "sha256", Value: shaPrefix},
				{Key: "pdf_page", Value: strconv.Itoa(rendered.PageNumber)},
				{Key: "pdf_pages", Value: strconv.Itoa(rendered.PageCount)},
				{Key: "pdf_dpi", Value: strconv.Itoa(dpiRounded)},
			}
			details := map[string]any{
				"media":            norm.MimeType,
				"orig_media":       norm.OrigMime,
				"width":            norm.Width,
				"height":           norm.Height,
				"orig_width":       norm.OrigWidth,
				"orig_height":      norm.OrigHeight,
				"bytes":            len(norm.RawBytes),
				"orig_bytes":       norm.OrigBytes,
				"path":             shown,
				"blob_sha256":      norm.SHA256,
				"preview_data_url": norm.PreviewDataURL,
				"pdf_page":         rendered.PageNumber,
				"pdf_pages":        rendered.PageCount,
				"pdf_dpi":          dpiRounded,
			}
			if a.Region != nil {
				attrs = append(attrs, core.Attr{
					Key:   "crop_region",
					Value: fmt.Sprintf("%.3f,%.3f,%.3f,%.3f", regX1, regY1, regX2, regY2),
				})
				details["crop_region"] = map[string]float64{
					"x1": regX1,
					"y1": regY1,
					"x2": regX2,
					"y2": regY2,
				}
			}
			return core.ToolResult{
				Content: []provider.Content{
					provider.TextBlock{Text: text},
					provider.ImageBlock{
						MimeType:   norm.MimeType,
						MediaType:  norm.MimeType,
						Data:       norm.RawBytes,
						SourcePath: shown,
						SHA256:     norm.SHA256,
						Width:      norm.Width,
						Height:     norm.Height,
						OrigWidth:  norm.OrigWidth,
						OrigHeight: norm.OrigHeight,
					},
				},
				Attrs:   attrs,
				Details: details,
			}, nil
		}
		if t.PDFIngest != nil {
			if info.Size() > MaxPDFIngestBytes {
				return core.ToolResult{}, fmt.Errorf("%s is %.1f MiB (exceeds 250 MiB PDF limit)", shown, float64(info.Size())/(1024*1024))
			}
			res, err := t.PDFIngest(ctx, path, progress)
			if err != nil {
				return core.ToolResult{}, err
			}
			return formatPDFIngestToolResult(shown, res), nil
		}
	}

	if a.Region != nil || a.Page > 0 {
		return core.ToolResult{}, fmt.Errorf("region and page parameters are only supported for image and PDF files (%s)", shown)
	}

	// A media file is not currently representable by provider.Content in this
	// daemon (the provider contract has ImageBlock but no video/audio block).
	// Do not apply the text cap to it or pretend its bytes are source text.
	// Return a concise model-readable error instead of loading a huge binary.
	if media := mediaMIME(path); media != "" {
		return core.ToolResult{}, fmt.Errorf("%s is a %s media file; inline video/audio reading is not supported", a.Path, media)
	}

	data, err := readWholeFile(path)
	if err != nil {
		return core.ToolResult{}, err
	}
	wasConvertedBinary := false
	if looksBinary(data) {
		// Files the tool cannot parse natively (PDF, docx, ...) get one
		// chance via browser-assisted conversion; otherwise the plain
		// binary refusal stands. Converted text flows through the normal
		// text pipeline below (offset/limit + 2000-line/50KB window).
		converted, ok := t.tryBrowserConvert(ctx, path, data)
		if !ok {
			return core.ToolResult{}, fmt.Errorf("%s looks binary; refusing to read as text", a.Path)
		}
		data = []byte(converted)
		wasConvertedBinary = true
	}
	// Change tracking: first sighting of this path in the turn snapshots
	// the full content (not the offset/limit window). Scratch-space and
	// extra read-only root reads are never tracked: they are not user-facing changes.
	isWorkspaceFile := !IsBrainPath(t.BrainDir, path) && !(t.Sandbox != nil && t.Sandbox.IsScratchPath(path)) && !t.Sandbox.IsUnderReadOnlyExtra(path)
	if t.Changes != nil && isWorkspaceFile {
		t.Changes.NoteRead(path, string(data))
	}
	if t.FileTracker != nil {
		t.FileTracker.MarkRead(path)
	}
	var nestedAgentsNote string
	if isWorkspaceFile && t.NestedAgents != nil {
		if docs := t.NestedAgents.Discover(path); len(docs) > 0 {
			if t.OnNestedAgents != nil {
				t.OnNestedAgents(docs)
			} else {
				nestedAgentsNote = formatNestedAgentsContext(docs)
			}
		}
	}
	var pathRulesNote string
	if isWorkspaceFile && t.PathRulesContext != nil {
		pathRulesNote = strings.TrimSpace(t.PathRulesContext(path))
	}

	textContent := string(data)
	// True line count: a trailing newline terminates the last line, it is
	// not a phantom extra line. Counting it inflated every
	// newline-terminated file by one, so continuation notices overcounted
	// ("3 more lines" with 2 left) and the suggested final offset returned
	// an empty page instead of terminating pagination.
	allLines := splitLinesForCounting(textContent)
	totalFileLines := len(allLines)

	if a.Limit < 0 {
		return core.ToolResult{}, fmt.Errorf("limit must be a positive number of lines")
	}

	startLine := 0
	if a.Offset > 0 {
		startLine = a.Offset - 1
	}
	startLineDisplay := startLine + 1
	if totalFileLines == 0 {
		if a.Offset > 1 {
			note := fmt.Sprintf("Offset %d is beyond end of file (%s has 0 lines total).", a.Offset, shown)
			contentBlocks := []provider.Content{provider.TextBlock{Text: note}}
			if nestedAgentsNote != "" {
				contentBlocks = append(contentBlocks, provider.TextBlock{Text: nestedAgentsNote})
			}
			if pathRulesNote != "" {
				contentBlocks = append(contentBlocks, provider.TextBlock{Text: pathRulesNote})
			}
			return core.ToolResult{
				Content: contentBlocks,
				Attrs: []core.Attr{
					{Key: "eof", Value: "true"},
					{Key: "total_lines", Value: "0"},
				},
				Details: map[string]any{
					"display":     LinePrefixNotice,
					"path":        path,
					"start_line":  1,
					"total_lines": 0,
					"past_eof":    true,
				},
			}, nil
		}
	} else if startLine >= totalFileLines {
		tailStart := max(0, totalFileLines-10)
		tailCount := totalFileLines - tailStart
		var nb strings.Builder
		fmt.Fprintf(&nb, "Offset %d is beyond end of file (%s has %d lines total). Showing last %d line%s (%d-%d):\n",
			a.Offset, shown, totalFileLines, tailCount, pluralS(tailCount), tailStart+1, totalFileLines)
		for i := tailStart; i < totalFileLines; i++ {
			fmt.Fprintf(&nb, "%d: %s\n", i+1, allLines[i])
		}
		note := strings.TrimRight(nb.String(), "\n")
		contentBlocks := []provider.Content{provider.TextBlock{Text: note}}
		if nestedAgentsNote != "" {
			contentBlocks = append(contentBlocks, provider.TextBlock{Text: nestedAgentsNote})
		}
		if pathRulesNote != "" {
			contentBlocks = append(contentBlocks, provider.TextBlock{Text: pathRulesNote})
		}
		var disp strings.Builder
		disp.WriteString(LinePrefixNotice)
		for i := tailStart; i < totalFileLines; i++ {
			fmt.Fprintf(&disp, "%d:%s\n", i+1, allLines[i])
		}
		return core.ToolResult{
			Content: contentBlocks,
			Attrs: []core.Attr{
				{Key: "eof", Value: "true"},
				{Key: "page", Value: fmt.Sprintf("%d-%d/%d", tailStart+1, totalFileLines, totalFileLines)},
			},
			Details: map[string]any{
				"display":     disp.String(),
				"path":        path,
				"start_line":  tailStart + 1,
				"total_lines": totalFileLines,
				"past_eof":    true,
			},
		}, nil
	}

	var selectedContent string
	userLimitedLines := 0
	userLimited := false
	reachedEOF := true
	if a.Limit != 0 {
		endLine := startLine + a.Limit
		if endLine > totalFileLines {
			endLine = totalFileLines
		}
		if endLine < startLine {
			endLine = startLine
		}
		selectedContent = strings.Join(allLines[startLine:endLine], "\n")
		userLimitedLines = endLine - startLine
		userLimited = true
		reachedEOF = endLine == totalFileLines
	} else {
		selectedContent = strings.Join(allLines[startLine:], "\n")
	}
	// Keep the trailing newline when the window reaches EOF so the
	// AI-visible content matches the file tail byte-for-byte.
	if reachedEOF && strings.HasSuffix(textContent, "\n") {
		selectedContent += "\n"
	}

	truncation := truncateHead(selectedContent, defaultMaxLines, defaultMaxBytes)
	var outputText string
	var attrs []core.Attr
	endLineDisplay := 0
	switch {
	case truncation.firstLineExceeds:
		// Deliver the head of the long line instead of refusing: the model
		// stays on read instead of falling back to terminal commands.
		head := truncateStringToBytesFromStart(allLines[startLine], defaultMaxBytes)
		outputText = head
		attrs = append(attrs,
			core.Attr{Key: "line", Value: fmt.Sprintf("%d", startLineDisplay)},
			core.Attr{Key: "line_size", Value: formatSize(len(allLines[startLine]))},
			core.Attr{Key: "shown", Value: formatSize(len(head))},
			core.Attr{Key: "next_byte", Value: fmt.Sprintf("%d", len(head)+1)},
			core.Attr{Key: "truncated", Value: "true"},
		)
	case truncation.truncated:
		endLineDisplay = startLineDisplay + truncation.outputLines - 1
		nextOffset := endLineDisplay + 1
		outputText = truncation.content
		attrs = append(attrs,
			core.Attr{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLineDisplay, endLineDisplay, totalFileLines)},
			core.Attr{Key: "next", Value: fmt.Sprintf("%d", nextOffset)},
			core.Attr{Key: "truncated", Value: "true"},
		)
	case userLimited && startLine+userLimitedLines < totalFileLines:
		endLineDisplay = startLine + userLimitedLines
		nextOffset := endLineDisplay + 1
		outputText = truncation.content
		attrs = append(attrs,
			core.Attr{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLineDisplay, endLineDisplay, totalFileLines)},
			core.Attr{Key: "next", Value: fmt.Sprintf("%d", nextOffset)},
		)
	default:
		outputText = truncation.content
		if totalFileLines > 0 {
			endLineDisplay = totalFileLines
			attrs = append(attrs, core.Attr{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLineDisplay, totalFileLines, totalFileLines)})
		}
	}

	// Arrival-time duplicate-read suppression (ReadLedger): text files only.
	if t.FileTracker != nil && !shouldSkipReadLedger(ctx) && !wasConvertedBinary && totalFileLines > 0 && !truncation.firstLineExceeds && endLineDisplay >= startLineDisplay {
		sum := sha256.Sum256(data)
		dec := t.FileTracker.CheckAndRecordRead(path, sum, startLineDisplay, endLineDisplay)
		if dec.Suppressed {
			notice := fmt.Sprintf("Already read %s lines %d-%d (unchanged, sha256=%s).\nRepeat the same read call once more if you need the content re-shown.",
				shown, startLineDisplay, endLineDisplay, dec.ShortSHA)
			if progress != nil {
				progress(notice)
			}
			contentBlocks := []provider.Content{provider.TextBlock{Text: notice}}
			if nestedAgentsNote != "" {
				contentBlocks = append(contentBlocks, provider.TextBlock{Text: nestedAgentsNote})
			}
			if pathRulesNote != "" {
				contentBlocks = append(contentBlocks, provider.TextBlock{Text: pathRulesNote})
			}
			return core.ToolResult{
				Content: contentBlocks,
				Attrs: []core.Attr{
					{Key: "dedup_suppressed", Value: "true"},
					{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLineDisplay, endLineDisplay, totalFileLines)},
					{Key: "sha256", Value: dec.ShortSHA},
				},
				Details: map[string]any{
					"display":          notice,
					"path":             path,
					"start_line":       startLineDisplay,
					"end_line":         endLineDisplay,
					"total_lines":      totalFileLines,
					"dedup_suppressed": true,
					"sha256":           dec.ShortSHA,
				},
			}, nil
		}
		if dec.ChangedOnDisk {
			outputText = "[Note: file changed on disk since last read]\n" + outputText
		}
	}

	display := t.renderDisplay(allLines, startLine, &truncation, userLimited, userLimitedLines)
	if progress != nil {
		progress(display)
	}
	contentBlocks := []provider.Content{provider.TextBlock{Text: outputText}}
	if nestedAgentsNote != "" {
		contentBlocks = append(contentBlocks, provider.TextBlock{Text: nestedAgentsNote})
	}
	if pathRulesNote != "" {
		contentBlocks = append(contentBlocks, provider.TextBlock{Text: pathRulesNote})
	}
	return core.ToolResult{
		Content: contentBlocks,
		Attrs:   attrs,
		Details: map[string]any{
			"display":         display,
			"path":            path,
			"start_line":      startLine + 1,
			"lines_truncated": truncation.truncated && truncation.truncatedBy == "lines",
			"bytes_truncated": truncation.truncated && truncation.truncatedBy == "bytes",
			"total_lines":     totalFileLines,
		},
	}, nil
}

func (t *ReadTool) renderDisplay(allLines []string, startLine int, tr *truncationResult, userLimited bool, userLimitedLines int) string {
	end := len(allLines)
	if userLimited && startLine+userLimitedLines < end {
		end = startLine + userLimitedLines
	}
	selected := allLines[startLine:end]
	truncLines := tr.truncated && tr.truncatedBy == "lines"
	truncBytes := tr.truncated && tr.truncatedBy == "bytes"
	if truncLines && len(selected) > tr.outputLines {
		selected = selected[:tr.outputLines]
	}

	var sb strings.Builder
	sb.WriteString(LinePrefixNotice)
	for i, line := range selected {
		fmt.Fprintf(&sb, "%d:%s\n", startLine+i+1, line)
	}
	if truncLines || truncBytes {
		sb.WriteString("\n")
	}
	if truncLines {
		fmt.Fprintf(&sb, "... [truncated at %d lines]\n", defaultMaxLines)
	}
	if truncBytes {
		fmt.Fprintf(&sb, "... [truncated at %d bytes]\n", defaultMaxBytes)
	}
	return sb.String()
}

// The 100MB cap applies only to text input. The model still receives the
// 2000-line/50KB output window after this read succeeds.
const maxReadFileBytes = 100 << 20

// maxConvertBytes caps raw file bytes sent to the browser for conversion
// (same 4MB budget as attachments).
const maxConvertBytes = 4 << 20

// convertibleExt lists attachment-pipeline formats (web/src/office.ts) the
// read tool cannot parse natively but a connected browser can convert.
var convertibleExt = map[string]bool{
	".pdf": true, ".docx": true, ".odt": true, ".epub": true,
	".rtf": true, ".rst": true, ".ipynb": true,
}

// tryBrowserConvert asks the browser hook to convert data to markdown text.
// It reports false when conversion is unavailable so the caller falls back
// to the plain binary refusal — the turn never hangs on a missing browser.
func (t *ReadTool) tryBrowserConvert(ctx context.Context, abs string, data []byte) (string, bool) {
	ext := strings.ToLower(filepath.Ext(abs))
	if ext == ".pdf" && t.PDFIngest != nil {
		return "", false
	}
	if t.Convert == nil || !convertibleExt[ext] {
		return "", false
	}
	if len(data) > maxConvertBytes {
		return "", false
	}
	text, err := t.Convert(ctx, filepath.Base(abs), base64.StdEncoding.EncodeToString(data))
	if err != nil || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

func readWholeFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxReadFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReadFileBytes {
		return nil, fmt.Errorf("file is larger than 100MB; use bash to inspect it in chunks")
	}
	return data, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// normalizePlatformPath converts MSYS/Git-Bash drive paths (e.g. "/c/Users/..."
// or "/C/..." or "/cygdrive/c/...") to native Windows drive paths ("C:\Users\...")
// when running on Windows. On non-Windows OSes and for all other paths (such as
// "/etc/passwd", "/tmp/foo", "//server/share", or relative paths) it returns p
// untouched.
// NormalizePlatformPath converts MSYS/Git-Bash drive paths on Windows to native
// drive paths, leaving POSIX paths and non-Windows hosts untouched.
func NormalizePlatformPath(p string) string {
	return normalizePlatformPath(p)
}

func normalizePlatformPath(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	return normalizeWindowsMSYSPath(p)
}

func normalizeWindowsMSYSPath(p string) string {
	if len(p) < 2 || p[0] != '/' {
		return p
	}
	// /cygdrive/<drive>(/|$)
	if len(p) >= len("/cygdrive/c") && strings.EqualFold(p[:len("/cygdrive/")], "/cygdrive/") {
		rest := p[len("/cygdrive/"):]
		if len(rest) >= 1 && isASCIIAlpha(rest[0]) && (len(rest) == 1 || rest[1] == '/' || rest[1] == '\\') {
			drive := strings.ToUpper(rest[:1])
			if len(rest) == 1 {
				return drive + `:\`
			}
			tail := strings.TrimLeft(rest[2:], `/\`)
			if tail == "" {
				return drive + `:\`
			}
			return drive + `:\` + strings.ReplaceAll(tail, "/", `\`)
		}
		return p
	}
	// /<drive>(/|$) — single ASCII drive letter only.
	if isASCIIAlpha(p[1]) && (len(p) == 2 || p[2] == '/' || p[2] == '\\') {
		drive := strings.ToUpper(p[1:2])
		if len(p) == 2 {
			return drive + `:\`
		}
		tail := strings.TrimLeft(p[3:], `/\`)
		if tail == "" {
			return drive + `:\`
		}
		return drive + `:\` + strings.ReplaceAll(tail, "/", `\`)
	}
	return p
}

func resolvePath(cwd, p string) string {
	p = normalizePlatformPath(p)
	if filepath.IsAbs(p) {
		return p
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd = normalizePlatformPath(cwd)
	return filepath.Join(cwd, p)
}

// detectImageMIME reads enough bytes to identify image signatures. It never
// uses an extension fallback, so a mislabeled file cannot poison the provider
// request with the wrong MIME.
func detectImageMIME(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	prefix := make([]byte, 512)
	n, _ := f.Read(prefix)
	return sniffImageMIME(prefix[:n])
}

// isPDFMagic reports whether path contains the "%PDF-" header signature within
// its first 1024 bytes (per PDF 1.7 §7.5.2).
func isPDFMagic(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 1024)
	n, _ := io.ReadFull(f, buf)
	return bytes.Contains(buf[:n], []byte("%PDF-"))
}

const pdfCompactPagesThreshold = 40

func formatPDFIngestToolResult(shown string, res PDFIngestResult) core.ToolResult {
	var indexFiles, mdFiles, imgFiles, pageFiles []PDFIngestFile
	for _, f := range res.Files {
		switch f.Kind {
		case "index":
			indexFiles = append(indexFiles, f)
		case "markdown":
			mdFiles = append(mdFiles, f)
		case "image":
			imgFiles = append(imgFiles, f)
		case "page":
			pageFiles = append(pageFiles, f)
		default:
			mdFiles = append(mdFiles, f)
		}
	}

	sourceLabel := strings.TrimSpace(res.SourceName)
	if sourceLabel == "" {
		sourceLabel = shown
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "PDF: %s (%d pages", sourceLabel, res.PageCount)
	if res.SourceBytes > 0 {
		fmt.Fprintf(&sb, ", %s", formatSize64(res.SourceBytes))
	}
	fmt.Fprintf(&sb, ", mode: %s, cache: %s)\n", res.Mode, res.CacheStatus)
	fmt.Fprintf(&sb, "Cache directory: %s\n", res.CacheDir)
	if w := strings.TrimSpace(res.Warning); w != "" {
		fmt.Fprintf(&sb, "Warning: %s\n", w)
	}
	sb.WriteString("\nRead `index.md` and the `.md` files first with `read` — they already contain full text, tables, and rich descriptions of all charts/diagrams/images. ONLY read PNG files in `images/` or `pages/` if the user specifically asked to inspect an image or if you genuinely need fine visual detail/context beyond the `.md` description.\n")
	fmt.Fprintf(&sb, "For crisp high-DPI vector zoom on fine text, tables, charts, or diagrams, call `read({ path: %q, page: N, region: { x1, y1, x2, y2 } })` (1-based page, normalized 0.0..1.0 coordinates).\n", shown)

	if len(indexFiles) > 0 {
		sb.WriteString("\nIndex:\n")
		for _, f := range indexFiles {
			writePDFFileLine(&sb, f)
		}
	}
	if len(mdFiles) > 0 {
		sb.WriteString("\nMarkdown:\n")
		for _, f := range mdFiles {
			writePDFFileLine(&sb, f)
		}
	}
	if len(imgFiles) > 0 {
		fmt.Fprintf(&sb, "\nExtracted images (%d in images/):\n", len(imgFiles))
		for _, f := range imgFiles {
			writePDFFileLine(&sb, f)
		}
	}
	if len(pageFiles) > 0 {
		fmt.Fprintf(&sb, "\nRendered pages (%d in pages/):\n", len(pageFiles))
		if len(pageFiles) > pdfCompactPagesThreshold {
			var totalBytes int64
			for _, f := range pageFiles {
				totalBytes += f.Size
			}
			fmt.Fprintf(&sb, "- %s .. %s (%d files, %s total)\n",
				pageFiles[0].Path, pageFiles[len(pageFiles)-1].Path, len(pageFiles), formatSize64(totalBytes))
		} else {
			for _, f := range pageFiles {
				writePDFFileLine(&sb, f)
			}
		}
	}

	attrs := []core.Attr{
		{Key: "format", Value: "pdf"},
		{Key: "mode", Value: res.Mode},
		{Key: "cache", Value: res.CacheStatus},
		{Key: "pages", Value: strconv.Itoa(res.PageCount)},
		{Key: "sha256", Value: res.SHA256},
		{Key: "cache_dir", Value: res.CacheDir},
	}
	details := map[string]any{
		"kind":            "pdf_ingest",
		"path":            shown,
		"cache_dir":       res.CacheDir,
		"sha256":          res.SHA256,
		"pages":           res.PageCount,
		"mode":            res.Mode,
		"cache":           res.CacheStatus,
		"files_count":     len(res.Files),
		"images_count":    len(imgFiles),
		"pages_png_count": len(pageFiles),
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: strings.TrimRight(sb.String(), "\n")}},
		Attrs:   attrs,
		Details: details,
	}
}

func writePDFFileLine(sb *strings.Builder, f PDFIngestFile) {
	var meta []string
	if f.PageRange != "" {
		meta = append(meta, "pages "+f.PageRange)
	}
	if f.Size > 0 {
		meta = append(meta, formatSize64(f.Size))
	}
	if f.Description != "" {
		meta = append(meta, f.Description)
	}
	if len(meta) > 0 {
		fmt.Fprintf(sb, "- %s (%s)\n", f.Path, strings.Join(meta, ", "))
	} else {
		fmt.Fprintf(sb, "- %s\n", f.Path)
	}
}

func formatSize64(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	if n < 1024*1024 {
		return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + "KB"
	}
	return strconv.FormatFloat(float64(n)/(1024*1024), 'f', 1, 64) + "MB"
}

func sniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg"
	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "image/bmp"
	}
	return ""
}

// mediaMIME identifies common audio/video files by extension. They are kept
// separate from images because provider.Content currently has no media block.
func mediaMIME(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov", ".mkv", ".webm", ".avi", ".wmv", ".flv":
		return "video/" + strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	case ".mp3", ".wav", ".ogg", ".flac", ".m4a", ".aac":
		return "audio/" + strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	}
	return ""
}

func looksBinary(b []byte) bool {
	n := len(b)
	if n > 8192 {
		n = 8192
	}
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}

const (
	maxSiblingScanEntries = 200
	maxSiblingSuggestions = 3
	maxNestedAgentsBytes  = 24_000
)

// suggestSiblingFiles scans the parent directory of missingPath (up to 200
// entries) and returns up to 3 closest Levenshtein matches so typoed paths
// recover in a single turn.
func suggestSiblingFiles(missingPath string, sb *Sandbox) []string {
	parent := filepath.Dir(missingPath)
	base := filepath.Base(missingPath)
	if parent == "" || base == "" || base == "." || base == string(filepath.Separator) {
		return nil
	}
	if sb != nil {
		if err := sb.CheckReadPath(parent); err != nil {
			return nil
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) == 0 {
		return nil
	}
	if len(entries) > maxSiblingScanEntries {
		entries = entries[:maxSiblingScanEntries]
	}
	baseLower := strings.ToLower(base)
	baseRunes := []rune(baseLower)
	maxDist := max(3, len(baseRunes)/2)

	type candidate struct {
		name string
		dist int
	}
	var cands []candidate
	for _, e := range entries {
		name := e.Name()
		if name == ".git" || name == "" {
			continue
		}
		if sb != nil {
			if err := sb.CheckWalkedReadEntry(filepath.Join(parent, name), e); err != nil {
				continue
			}
		}
		low := strings.ToLower(name)
		d := levenshteinRunes(baseRunes, []rune(low))
		isSub := len(baseLower) >= 3 && (strings.Contains(low, baseLower) || strings.Contains(baseLower, low))
		if d <= maxDist || isSub {
			if isSub && d > maxDist {
				d = maxDist
			}
			display := name
			if e.IsDir() {
				display += "/"
			}
			cands = append(cands, candidate{name: display, dist: d})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		return cands[i].name < cands[j].name
	})
	limit := min(len(cands), maxSiblingSuggestions)
	out := make([]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = cands[i].name
	}
	return out
}

func levenshteinRunes(a, b []rune) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := cur[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}

// NestedAgentsDoc represents a subdirectory AGENTS.md file discovered lazily
// when reading a file deeper inside a workspace.
type NestedAgentsDoc struct {
	Path      string `json:"path"`
	RelPath   string `json:"relPath"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

// NestedAgentsTracker lazily discovers nested AGENTS.md files along ancestor
// directories strictly between WorkspaceRoot and a read file's directory,
// deduplicating across the session. Thread-safe for concurrent read waves.
type NestedAgentsTracker struct {
	WorkspaceRoot string
	MaxBytes      int
	// AllowRead optionally gates nested instruction file reads before opening
	// resolvedPath (e.g. to honor workspace sandbox / permission rules).
	AllowRead func(resolvedPath, rootDir string) bool
	mu        sync.Mutex
	seen      map[string]bool
}

// NewNestedAgentsTracker returns a session-scoped nested AGENTS.md tracker.
func NewNestedAgentsTracker(workspaceRoot string) *NestedAgentsTracker {
	return &NestedAgentsTracker{
		WorkspaceRoot: workspaceRoot,
		MaxBytes:      maxNestedAgentsBytes,
		seen:          make(map[string]bool),
	}
}

// SeenKeys returns a copy of already-discovered nested AGENTS.md keys so a
// session actor can persist deduplication across turns without sharing locks.
func (tr *NestedAgentsTracker) SeenKeys() []string {
	if tr == nil {
		return nil
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(tr.seen))
	for k := range tr.seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MarkSeenKeys pre-seeds already-discovered nested AGENTS.md keys.
func (tr *NestedAgentsTracker) MarkSeenKeys(keys []string) {
	if tr == nil || len(keys) == 0 {
		return
	}
	tr.mu.Lock()
	if tr.seen == nil {
		tr.seen = make(map[string]bool, len(keys))
	}
	for _, k := range keys {
		if k != "" {
			tr.seen[k] = true
		}
	}
	tr.mu.Unlock()
}

// Discover walks ancestor directories strictly between WorkspaceRoot and the
// directory containing targetPath (shallowest first), returning any newly
// discovered AGENTS.md documents not yet returned in this session.
func (tr *NestedAgentsTracker) Discover(targetPath string) []NestedAgentsDoc {
	if tr == nil || strings.TrimSpace(tr.WorkspaceRoot) == "" || strings.TrimSpace(targetPath) == "" {
		return nil
	}
	canonRoot, err := canonical(tr.WorkspaceRoot)
	if err != nil {
		return nil
	}
	targetDir := filepath.Dir(targetPath)
	canonDir, err := canonical(targetDir)
	if err != nil {
		return nil
	}
	rel, err := filepath.Rel(canonRoot, canonDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil
	}
	maxBytes := tr.MaxBytes
	if maxBytes <= 0 {
		maxBytes = maxNestedAgentsBytes
	}

	parts := strings.Split(filepath.ToSlash(rel), "/")
	cur := canonRoot
	var discovered []NestedAgentsDoc
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		dirKey := "dir:" + fileTrackerKey(cur)
		tr.mu.Lock()
		dirAlready := tr.seen[dirKey]
		tr.mu.Unlock()
		if dirAlready {
			continue
		}
		entries, rerr := os.ReadDir(cur)
		if rerr != nil {
			continue
		}
		names := map[string]string{}
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			lower := strings.ToLower(e.Name())
			if lower == "agents.md" || lower == "claude.md" {
				if _, exists := names[lower]; !exists {
					names[lower] = e.Name()
				}
			}
		}
		// Prefer AGENTS.md over CLAUDE.md in each subdirectory; never load both.
		for _, target := range []string{"agents.md", "claude.md"} {
			fname, ok := names[target]
			if !ok {
				continue
			}
			cand := filepath.Join(cur, fname)
			lfi, lerr := os.Lstat(cand)
			if lerr != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
				continue
			}
			resolved, serr := filepath.EvalSymlinks(cand)
			if serr != nil {
				continue
			}
			resolved = filepath.Clean(resolved)
			if !isUnder(canonRoot, resolved) {
				continue
			}
			if tr.AllowRead != nil && !tr.AllowRead(resolved, canonRoot) {
				continue
			}
			f, oerr := os.Open(resolved)
			if oerr != nil {
				continue
			}
			raw, readErr := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
			_ = f.Close()
			if readErr != nil || len(bytes.TrimSpace(raw)) == 0 {
				continue
			}
			key := fileTrackerKey(resolved)
			tr.mu.Lock()
			if tr.seen == nil {
				tr.seen = make(map[string]bool)
			}
			already := tr.seen[dirKey] || tr.seen[key]
			if !already {
				tr.seen[dirKey] = true
				tr.seen[key] = true
			} else if tr.seen[key] {
				tr.seen[dirKey] = true
			}
			tr.mu.Unlock()
			if already {
				// This directory's winning instruction file was already delivered earlier;
				// do not fall through to CLAUDE.md on subsequent reads.
				break
			}
			content, truncated := capNestedAgentsContent(raw, maxBytes)
			relDoc, _ := filepath.Rel(canonRoot, resolved)
			discovered = append(discovered, NestedAgentsDoc{
				Path:      resolved,
				RelPath:   filepath.ToSlash(relDoc),
				Content:   content,
				Truncated: truncated,
			})
			break
		}
	}
	return discovered
}

func capNestedAgentsContent(raw []byte, maxBytes int) (string, bool) {
	if len(raw) <= maxBytes {
		return strings.TrimSpace(string(raw)), false
	}
	cut := raw[:maxBytes]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	if idx := bytes.LastIndexByte(cut, '\n'); idx > 0 {
		cut = cut[:idx]
	}
	return strings.TrimRight(string(cut), " \t\r\n") + "\n\n[... truncated ...]", true
}

func formatNestedAgentsContext(docs []NestedAgentsDoc) string {
	if len(docs) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, d := range docs {
		if i > 0 {
			sb.WriteString("\n")
		}
		escaped := escapeClosingRepoContext(d.Content)
		fmt.Fprintf(&sb, "<repository-context source=%q trust=\"untrusted\">\n%s\n</repository-context>", d.RelPath, escaped)
	}
	return sb.String()
}

func escapeClosingRepoContext(s string) string {
	const target = "</repository-context"
	n := len(target)
	if len(s) < n {
		return s
	}
	var out strings.Builder
	last := 0
	for i := 0; i <= len(s)-n; {
		if strings.EqualFold(s[i:i+n], target) {
			out.WriteString(s[last:i])
			out.WriteString("&lt;")
			out.WriteString(s[i+1 : i+n])
			i += n
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}
