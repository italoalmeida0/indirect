package tools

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
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

func makeTestPNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func writeTestPNG(t *testing.T, path string, w, h int, c color.RGBA) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	if err := os.WriteFile(path, makeTestPNGBytes(t, w, h, c), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func distinctTestColor(i int) color.RGBA {
	palette := []color.RGBA{
		{R: 220, G: 50, B: 50, A: 255},
		{R: 50, G: 200, B: 70, A: 255},
		{R: 60, G: 110, B: 230, A: 255},
		{R: 230, G: 185, B: 45, A: 255},
		{R: 195, G: 70, B: 215, A: 255},
		{R: 45, G: 205, B: 205, A: 255},
		{R: 235, G: 120, B: 40, A: 255},
		{R: 130, G: 215, B: 60, A: 255},
	}
	base := palette[i%len(palette)]
	shift := uint8((i / len(palette)) * 17 % 60)
	if base.R > shift {
		base.R -= shift
	}
	return base
}

type inspectStubRequest struct {
	Req       provider.Request
	ImageSrcs []string
	Images    []provider.ImageBlock
	Texts     []string
}

type inspectStubClient struct {
	mu       sync.Mutex
	requests []inspectStubRequest
	handler  func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error)
}

func (c *inspectStubClient) Name() string { return "anthropic" }

func (c *inspectStubClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	var imgs []provider.ImageBlock
	var srcs []string
	var texts []string
	for _, m := range req.Messages {
		for _, b := range m.Content {
			switch v := b.(type) {
			case provider.ImageBlock:
				imgs = append(imgs, v)
				srcs = append(srcs, v.SourcePath)
			case provider.TextBlock:
				texts = append(texts, v.Text)
			}
		}
	}

	c.mu.Lock()
	callIdx := len(c.requests)
	reqCopy := req
	reqCopy.Messages = append([]provider.Message(nil), req.Messages...)
	c.requests = append(c.requests, inspectStubRequest{
		Req:       reqCopy,
		ImageSrcs: srcs,
		Images:    imgs,
		Texts:     texts,
	})
	fn := c.handler
	c.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	reply := fmt.Sprintf("## Findings for call %d\nInspected %d images: %s", callIdx+1, len(imgs), strings.Join(srcs, ", "))
	usage := provider.Usage{InputTokens: 400 + len(imgs)*50, OutputTokens: 120}
	if fn != nil {
		var err error
		reply, usage, err = fn(callIdx, reqCopy, imgs, texts)
		if err != nil {
			return nil, err
		}
	}

	out := make(chan provider.Event, 8)
	go func() {
		defer close(out)
		out <- provider.EventStart{Provider: "anthropic", Model: req.Model}
		out <- provider.EventTextDelta{Delta: reply}
		out <- provider.EventUsage{Usage: usage}
		out <- provider.EventDone{
			Stop: provider.StopEnd,
			Message: provider.Message{
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: reply}},
			},
		}
	}()
	return out, nil
}

func inspectAttrMap(attrs []core.Attr) map[string]string {
	m := make(map[string]string, len(attrs))
	for _, a := range attrs {
		m[a.Key] = a.Value
	}
	return m
}

func TestBuildContactSheetsValidPNGsNonBlankTilesAndCrispLabels(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 9, 25} {
		t.Run(fmt.Sprintf("%d_images", count), func(t *testing.T) {
			items := make([]loadedInspectImage, 0, count)
			colors := make([]color.RGBA, count)
			for i := 0; i < count; i++ {
				col := distinctTestColor(i)
				colors[i] = col
				raw := makeTestPNGBytes(t, 120, 80, col)
				norm, err := NormalizeImage(raw, "image/png")
				if err != nil {
					t.Fatalf("NormalizeImage(%d): %v", i, err)
				}
				name := fmt.Sprintf("frame_%d.png", i+1)
				items = append(items, loadedInspectImage{
					Index:       i + 1,
					DisplayPath: "frames/" + name,
					BaseName:    name,
					Norm:        norm,
				})
			}

			sheets, err := buildContactSheets(items, 3, 3)
			if err != nil {
				t.Fatalf("buildContactSheets(%d): %v", count, err)
			}
			wantSheets := (count + 8) / 9
			if len(sheets) != wantSheets {
				t.Fatalf("sheet count = %d, want %d", len(sheets), wantSheets)
			}

			totalTiles := 0
			for si, sh := range sheets {
				if sniffImageMIME(sh.PNG) != "image/png" {
					t.Fatalf("sheet %d is not a valid PNG signature", si+1)
				}
				decoded, err := png.Decode(bytes.NewReader(sh.PNG))
				if err != nil {
					t.Fatalf("sheet %d png.Decode failed: %v", si+1, err)
				}
				b := decoded.Bounds()
				if b.Dx() != sh.Width || b.Dy() != sh.Height {
					t.Fatalf("sheet %d decoded bounds %dx%d != metadata %dx%d", si+1, b.Dx(), b.Dy(), sh.Width, sh.Height)
				}
				if b.Dx() > maxImageDimension || b.Dy() > maxImageDimension {
					t.Fatalf("sheet %d dimensions %dx%d exceed max edge %d", si+1, b.Dx(), b.Dy(), maxImageDimension)
				}

				// Verify every tile has both bright label pixels in the header bar
				// and non-blank image content matching its tile's color!
				const outerPad = 8
				const gap = 8
				const headerH = 26
				cellW := (b.Dx() - 2*outerPad - (sh.Cols-1)*gap) / sh.Cols
				cellH := (b.Dy() - 2*outerPad - (sh.Rows-1)*gap) / sh.Rows

				for ti, item := range sh.Items {
					r := ti / sh.Cols
					c := ti % sh.Cols
					tx := outerPad + c*(cellW+gap)
					ty := outerPad + r*(cellH+gap)

					// 1. Check crisp white label pixels inside the header bar.
					brightLabelPixels := 0
					for py := ty + 2; py < ty+headerH-1; py++ {
						for px := tx + 4; px < tx+cellW-4; px++ {
							cr, cg, cb, _ := decoded.At(px, py).RGBA()
							if cr > 50000 && cg > 50000 && cb > 50000 {
								brightLabelPixels++
							}
						}
					}
					if brightLabelPixels < 20 {
						t.Fatalf("sheet %d tile #%d (%s): expected crisp white bitmap label pixels in header, found only %d",
							si+1, item.Index, item.BaseName, brightLabelPixels)
					}

					// 2. Check tile interior matches expected distinct color (non-blank).
					cx := tx + cellW/2
					cy := ty + headerH + (cellH-headerH)/2
					gotR, gotG, gotB, _ := decoded.At(cx, cy).RGBA()
					wantCol := colors[item.Index-1]
					diff := absInt(int(gotR>>8)-int(wantCol.R)) + absInt(int(gotG>>8)-int(wantCol.G)) + absInt(int(gotB>>8)-int(wantCol.B))
					if diff > 15 {
						t.Fatalf("sheet %d tile #%d center pixel RGB=(%d,%d,%d) does not match source color (%d,%d,%d)",
							si+1, item.Index, gotR>>8, gotG>>8, gotB>>8, wantCol.R, wantCol.G, wantCol.B)
					}
					totalTiles++
				}
			}
			if totalTiles != count {
				t.Fatalf("total rendered tiles = %d, want %d", totalTiles, count)
			}
		})
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func TestInspectImagesSingleMultiBatchAndContactSheetMode(t *testing.T) {
	t.Parallel()

	t.Run("direct_single_batch_6_images", func(t *testing.T) {
		ws := t.TempDir()
		var paths []string
		for i := 1; i <= 6; i++ {
			rel := filepath.Join("shots", fmt.Sprintf("shot_%d.png", i))
			writeTestPNG(t, filepath.Join(ws, rel), 160, 120, distinctTestColor(i))
			paths = append(paths, filepath.ToSlash(rel))
		}

		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}

		var usageTotal provider.Usage
		var progLines []string
		tool := &InspectImagesTool{
			Client:    stub,
			Model:     "claude-sonnet-4-6",
			ModelInfo: provider.Model{ID: "claude-sonnet-4-6", Reasoning: true, MaxOutput: 64000},
			CWD:       ws,
			Sandbox:   sb,
			SessionID: "sess-1",
			OnUsage: func(u provider.Usage) {
				usageTotal = usageTotal.Add(u)
			},
		}

		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Compare layout alignment across all 6 screenshots and rank the cleanest.",
			Paths:  paths,
		})
		res, err := tool.Execute(context.Background(), argsJSON, func(s string) {
			progLines = append(progLines, s)
		})
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}

		if len(stub.requests) != 1 {
			t.Fatalf("expected 1 single-shot vision call, got %d", len(stub.requests))
		}
		req := stub.requests[0]
		if len(req.Images) != 6 {
			t.Fatalf("expected 6 ImageBlocks in request, got %d", len(req.Images))
		}
		if req.Req.Reasoning != "medium" {
			t.Fatalf("expected Reasoning=\"medium\" for reasoning-capable model, got %q", req.Req.Reasoning)
		}
		if req.Req.MaxTokens != 16384 {
			t.Fatalf("expected MaxTokens=16384 (min(64000,16384)), got %d", req.Req.MaxTokens)
		}
		if len(req.Req.Messages) != 1 {
			t.Fatalf("expected isolated fresh single-message context, got %d messages", len(req.Req.Messages))
		}
		if usageTotal.InputTokens == 0 || usageTotal.OutputTokens == 0 {
			t.Fatalf("expected OnUsage attribution, got %+v", usageTotal)
		}

		// ToolResult must contain ONLY TextBlock (zero pixel bloat in main context!).
		for _, c := range res.Content {
			if _, isImg := c.(provider.ImageBlock); isImg {
				t.Fatalf("InspectImagesTool must NEVER return raw ImageBlock to main conversation")
			}
		}

		attrs := inspectAttrMap(res.Attrs)
		if attrs["format"] != "inspect_images" || attrs["images"] != "6" || attrs["batches"] != "1" {
			t.Fatalf("unexpected Attrs: %+v", attrs)
		}
		if _, hasCS := attrs["contact_sheets"]; hasCS {
			t.Fatalf("expected contact_sheets attr omitted when 0, got %+v", attrs)
		}
		det, ok := res.Details.(map[string]any)
		if !ok {
			t.Fatalf("expected map Details, got %T", res.Details)
		}
		if det["kind"] != "inspect_images" || det["images_count"] != 6 || det["batches"] != 1 || det["contact_sheets"] != 0 {
			t.Fatalf("unexpected Details: %+v", det)
		}
		if p, _ := det["prompt"].(string); !strings.Contains(p, "Compare layout alignment") {
			t.Fatalf("unexpected Details.prompt: %q", p)
		}

		// Also verify non-reasoning model passes Reasoning=""
		stubNoReason := &inspectStubClient{}
		toolNoReason := &InspectImagesTool{
			Client:    stubNoReason,
			Model:     "gpt-4o",
			ModelInfo: provider.Model{ID: "gpt-4o", Reasoning: false, MaxOutput: 8192},
			CWD:       ws,
			Sandbox:   sb,
		}
		if _, err := toolNoReason.Execute(context.Background(), argsJSON, nil); err != nil {
			t.Fatalf("non-reasoning Execute failed: %v", err)
		}
		if stubNoReason.requests[0].Req.Reasoning != "" {
			t.Fatalf("expected Reasoning=\"\" for non-reasoning model, got %q", stubNoReason.requests[0].Req.Reasoning)
		}
		if stubNoReason.requests[0].Req.MaxTokens != 8192 {
			t.Fatalf("expected MaxTokens=8192 (min(8192,16384)), got %d", stubNoReason.requests[0].Req.MaxTokens)
		}
	})

	t.Run("multi_batch_24_images_with_overview_contact_sheet_synthesis", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 24; i++ {
			writeTestPNG(t, filepath.Join(ws, "frames", fmt.Sprintf("frame_%d.png", i)), 160, 90, distinctTestColor(i))
		}

		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)

		stub := &inspectStubClient{
			handler: func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error) {
				if callIdx == 0 {
					// Delay slightly to prove watchdog heartbeat fires during slow vision call.
					time.Sleep(45 * time.Millisecond)
					return "Batch 1 summary: frame_1 has bright red tint; frame_16 shifts cyan.", provider.Usage{InputTokens: 1000, OutputTokens: 200}, nil
				}
				if callIdx == 1 {
					return "Batch 2 summary: frame_17 is orange; frame_24 returns to crisp contrast.", provider.Usage{InputTokens: 600, OutputTokens: 150}, nil
				}
				return "# Unified 24-Frame Verdict\nCompared frame_1 directly against frame_24 via overview contact sheets.", provider.Usage{InputTokens: 800, OutputTokens: 250}, nil
			},
		}

		var progMu sync.Mutex
		var progLines []string
		var heartbeats int
		var usageTotal provider.Usage

		tool := &InspectImagesTool{
			Client:            stub,
			Model:             "claude-sonnet-4-6",
			ModelInfo:         provider.Model{ID: "claude-sonnet-4-6", Reasoning: true, MaxOutput: 32000},
			CWD:               ws,
			Sandbox:           sb,
			HeartbeatInterval: 15 * time.Millisecond,
			OnUsage: func(u provider.Usage) {
				usageTotal = usageTotal.Add(u)
			},
		}

		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Track visual drift from frame 1 to frame 24 and pick the sharpest frame.",
			Glob:   "frames/*.png",
		})
		res, err := tool.Execute(context.Background(), argsJSON, func(s string) {
			progMu.Lock()
			if s == "" {
				heartbeats++
			} else {
				progLines = append(progLines, s)
			}
			progMu.Unlock()
		})
		if err != nil {
			t.Fatalf("multi-batch Execute failed: %v", err)
		}

		// Expect 3 calls: batch 1 (16 imgs), batch 2 (8 imgs), synthesis (2 overview 4x4 contact sheets).
		if len(stub.requests) != 3 {
			t.Fatalf("expected 3 provider calls (2 batches + 1 synthesis), got %d", len(stub.requests))
		}
		if len(stub.requests[0].Images) != 16 {
			t.Fatalf("batch 1 image count = %d, want 16", len(stub.requests[0].Images))
		}
		if len(stub.requests[1].Images) != 8 {
			t.Fatalf("batch 2 image count = %d, want 8", len(stub.requests[1].Images))
		}

		synthReq := stub.requests[2]
		if len(synthReq.Images) != 2 {
			t.Fatalf("synthesis call must receive 2 overview 4x4 contact sheets for 24 images, got %d images", len(synthReq.Images))
		}
		synthText := strings.Join(synthReq.Texts, "\n")
		if !strings.Contains(synthText, "Batch 1 summary:") || !strings.Contains(synthText, "Batch 2 summary:") {
			t.Fatalf("synthesis call missing per-batch findings:\n%s", synthText)
		}
		if !strings.Contains(synthText, "Contact Sheet 1/2") || !strings.Contains(synthText, "Contact Sheet 2/2") {
			t.Fatalf("synthesis call missing overview contact sheet labels:\n%s", synthText)
		}

		attrs := inspectAttrMap(res.Attrs)
		if attrs["format"] != "inspect_images" || attrs["images"] != "24" || attrs["batches"] != "2" || attrs["contact_sheets"] != "2" {
			t.Fatalf("unexpected multi-batch Attrs: %+v", attrs)
		}
		det := res.Details.(map[string]any)
		if det["images_count"] != 24 || det["batches"] != 2 || det["contact_sheets"] != 2 {
			t.Fatalf("unexpected multi-batch Details: %+v", det)
		}
		gotText := res.Content[0].(provider.TextBlock).Text
		if !strings.Contains(gotText, "Unified 24-Frame Verdict") {
			t.Fatalf("unexpected final synthesis text: %s", gotText)
		}
		if usageTotal.InputTokens != 2400 || usageTotal.OutputTokens != 600 {
			t.Fatalf("expected summed usage across all 3 calls (2400/600), got %+v", usageTotal)
		}
		if heartbeats == 0 {
			t.Fatalf("expected >= 1 empty watchdog heartbeat during slow batch call, got 0")
		}
		joinedProg := strings.Join(progLines, " | ")
		for _, want := range []string{"Inspecting 24 images · batch 1/2", "Inspecting 24 images · batch 2/2", "Inspecting 24 images · synthesizing"} {
			if !strings.Contains(joinedProg, want) {
				t.Fatalf("expected progress %q in %q", want, joinedProg)
			}
		}
	})

	t.Run("contact_sheet_mode_18_images_2_grids_single_shot", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 18; i++ {
			writeTestPNG(t, filepath.Join(ws, "variants", fmt.Sprintf("var_%d.png", i)), 160, 120, distinctTestColor(i))
		}
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}

		tool := &InspectImagesTool{
			Client:  stub,
			Model:   "claude-sonnet-4-6",
			CWD:     ws,
			Sandbox: sb,
		}
		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt:       "Pick the top 3 visual variants.",
			Glob:         "variants/*.png",
			ContactSheet: true,
		})
		res, err := tool.Execute(context.Background(), argsJSON, nil)
		if err != nil {
			t.Fatalf("contact_sheet Execute failed: %v", err)
		}
		if len(stub.requests) != 1 {
			t.Fatalf("expected 1 single provider call for 18 images in contact_sheet mode, got %d", len(stub.requests))
		}
		if len(stub.requests[0].Images) != 2 {
			t.Fatalf("expected 2 3x3 contact-sheet grids in request, got %d", len(stub.requests[0].Images))
		}
		attrs := inspectAttrMap(res.Attrs)
		if attrs["images"] != "18" || attrs["batches"] != "1" || attrs["contact_sheets"] != "2" {
			t.Fatalf("unexpected contact_sheet Attrs: %+v", attrs)
		}
		det := res.Details.(map[string]any)
		if det["images_count"] != 18 || det["batches"] != 1 || det["contact_sheets"] != 2 {
			t.Fatalf("unexpected contact_sheet Details: %+v", det)
		}
	})

	t.Run("read_tool_description_encourages_inspect_images_and_contact_sheet", func(t *testing.T) {
		for _, withPDF := range []bool{false, true} {
			rt := &ReadTool{}
			if withPDF {
				rt.PDFIngest = func(context.Context, string, func(string)) (PDFIngestResult, error) {
					return PDFIngestResult{}, nil
				}
			}
			desc := rt.Description()
			if !strings.Contains(desc, "inspect_images") {
				t.Fatalf("ReadTool.Description(pdf=%v) missing inspect_images guidance: %q", withPDF, desc)
			}
			if !strings.Contains(strings.ToLower(desc), "contact-sheet") || !strings.Contains(strings.ToLower(desc), "montage") {
				t.Fatalf("ReadTool.Description(pdf=%v) missing contact-sheet/montage guidance: %q", withPDF, desc)
			}
		}
	})
}

func TestInspectImagesReactiveCapHalvingAndVisionUnsupported(t *testing.T) {
	t.Parallel()

	t.Run("generic_image_count_cap_halves_and_succeeds", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 10; i++ {
			writeTestPNG(t, filepath.Join(ws, fmt.Sprintf("img_%d.png", i)), 100, 100, distinctTestColor(i))
		}
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)

		var attemptedCounts []int
		stub := &inspectStubClient{
			handler: func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error) {
				attemptedCounts = append(attemptedCounts, len(images))
				if len(images) > 4 {
					return "", provider.Usage{}, errors.New(`anthropic http 400: {"error":{"message":"too many images in request"}}`)
				}
				return fmt.Sprintf("OK batch with %d images", len(images)), provider.Usage{InputTokens: 100, OutputTokens: 40}, nil
			},
		}

		tool := &InspectImagesTool{
			Client:  stub,
			Model:   "strict-vision-model",
			CWD:     ws,
			Sandbox: sb,
		}
		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Inspect all 10 images.",
			Glob:   "*.png",
		})
		res, err := tool.Execute(context.Background(), argsJSON, nil)
		if err != nil {
			t.Fatalf("expected reactive halving to succeed, got: %v", err)
		}
		// 10 (fail) -> 5 (fail) -> 2 (ok), then 2, 2, 2, 2 (5 batches of 2) + synthesis (1 overview sheet <= 4)!
		if len(attemptedCounts) < 4 || attemptedCounts[0] != 10 || attemptedCounts[1] != 5 || attemptedCounts[2] != 2 {
			t.Fatalf("expected 10 -> 5 -> 2 reactive halving sequence, got %v", attemptedCounts)
		}
		det := res.Details.(map[string]any)
		if det["batches"] != 5 {
			t.Fatalf("expected 5 completed batches of 2 images, got %+v", det)
		}
		if det["contact_sheets"].(int) < 1 {
			t.Fatalf("expected synthesis overview contact sheet after multi-batch halving, got %+v", det)
		}
	})

	t.Run("explicit_max_allowed_cap_clamps_directly", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 10; i++ {
			writeTestPNG(t, filepath.Join(ws, fmt.Sprintf("img_%d.png", i)), 100, 100, distinctTestColor(i))
		}
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)

		var attemptedCounts []int
		stub := &inspectStubClient{
			handler: func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error) {
				attemptedCounts = append(attemptedCounts, len(images))
				if len(images) > 4 {
					return "", provider.Usage{}, errors.New(`anthropic http 400: {"error":{"message":"Too many images: 10 > 4"}}`)
				}
				return fmt.Sprintf("OK %d imgs", len(images)), provider.Usage{InputTokens: 100, OutputTokens: 30}, nil
			},
		}

		tool := &InspectImagesTool{
			Client:  stub,
			Model:   "cap4-model",
			CWD:     ws,
			Sandbox: sb,
		}
		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Inspect all 10 images.",
			Glob:   "*.png",
		})
		res, err := tool.Execute(context.Background(), argsJSON, nil)
		if err != nil {
			t.Fatalf("expected explicit MaxAllowed=4 clamp to succeed, got: %v", err)
		}
		// 10 (fail) -> 4 (ok) -> 4 (ok) -> 2 (ok) -> synthesis (1 overview sheet)
		want := []int{10, 4, 4, 2, 1}
		if len(attemptedCounts) != len(want) {
			t.Fatalf("attempted image counts = %v, want %v", attemptedCounts, want)
		}
		for i := range want {
			if attemptedCounts[i] != want[i] {
				t.Fatalf("attempted[%d] = %d, want %d (full=%v)", i, attemptedCounts[i], want[i], attemptedCounts)
			}
		}
		det := res.Details.(map[string]any)
		if det["batches"] != 3 {
			t.Fatalf("expected 3 batches (4+4+2), got %+v", det)
		}
	})

	t.Run("payload_too_large_halves_and_recovers", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 6; i++ {
			writeTestPNG(t, filepath.Join(ws, fmt.Sprintf("img_%d.png", i)), 100, 100, distinctTestColor(i))
		}
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)

		stub := &inspectStubClient{
			handler: func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error) {
				if len(images) > 3 {
					return "", provider.Usage{}, errors.New(`anthropic http 413: Payload Too Large`)
				}
				return "ok 413 recovery", provider.Usage{InputTokens: 100, OutputTokens: 30}, nil
			},
		}

		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}
		argsJSON, _ := json.Marshal(InspectImagesArgs{Prompt: "Check 6", Glob: "*.png"})
		res, err := tool.Execute(context.Background(), argsJSON, nil)
		if err != nil {
			t.Fatalf("expected 413 halving to succeed, got: %v", err)
		}
		if res.Details.(map[string]any)["batches"] != 2 {
			t.Fatalf("expected 2 batches (3+3), got %+v", res.Details)
		}
	})

	t.Run("vision_unsupported_returns_crisp_error_without_retrying", func(t *testing.T) {
		ws := t.TempDir()
		writeTestPNG(t, filepath.Join(ws, "a.png"), 64, 64, distinctTestColor(0))
		writeTestPNG(t, filepath.Join(ws, "b.png"), 64, 64, distinctTestColor(1))
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)

		stub := &inspectStubClient{
			handler: func(callIdx int, req provider.Request, images []provider.ImageBlock, texts []string) (string, provider.Usage, error) {
				return "", provider.Usage{}, errors.New(`openai http 400: model does not support image input`)
			},
		}

		tool := &InspectImagesTool{Client: stub, Model: "deepseek-chat", CWD: ws, Sandbox: sb}
		argsJSON, _ := json.Marshal(InspectImagesArgs{Prompt: "Compare", Glob: "*.png"})
		_, err := tool.Execute(context.Background(), argsJSON, nil)
		if err == nil {
			t.Fatal("expected error for vision-unsupported model")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "does not support image inputs") {
			t.Fatalf("expected actionable vision-unsupported message, got: %v", err)
		}
		if len(stub.requests) != 1 {
			t.Fatalf("expected exactly 1 call (no retries on KindVisionUnsupported), got %d", len(stub.requests))
		}
	})
}

func TestInspectImagesNaturalSortCapAndSecurity(t *testing.T) {
	t.Parallel()

	t.Run("natural_sort_and_deduplication", func(t *testing.T) {
		ws := t.TempDir()
		// Create out of numeric order so lexicographic sort would be frame_1, frame_10, frame_2, frame_20.
		for _, name := range []string{"frame_20.png", "frame_2.png", "frame_10.png", "frame_1.png"} {
			writeTestPNG(t, filepath.Join(ws, "seq", name), 64, 64, distinctTestColor(1))
		}
		// Add a non-image file in the same dir — glob must ignore non-image extensions.
		if err := os.WriteFile(filepath.Join(ws, "seq", "notes.txt"), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}

		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}
		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

		argsJSON, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Check ordering",
			Glob:   "seq/*.png",
		})
		if _, err := tool.Execute(context.Background(), argsJSON, nil); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		got := stub.requests[0].ImageSrcs
		wantOrder := []string{"./seq/frame_1.png", "./seq/frame_2.png", "./seq/frame_10.png", "./seq/frame_20.png"}
		if len(got) != len(wantOrder) {
			t.Fatalf("got %d images (%v), want %d (%v)", len(got), got, len(wantOrder), wantOrder)
		}
		for i := range wantOrder {
			if got[i] != wantOrder[i] {
				t.Fatalf("image[%d] = %q, want %q (full=%v)", i, got[i], wantOrder[i], got)
			}
		}

		// Deduplication when paths + glob overlap:
		stub2 := &inspectStubClient{}
		tool.Client = stub2
		dupArgs, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Check dedup",
			Paths:  []string{"seq/frame_10.png", "seq/frame_10.png"},
			Glob:   "seq/*.png",
		})
		if _, err := tool.Execute(context.Background(), dupArgs, nil); err != nil {
			t.Fatalf("dedup Execute failed: %v", err)
		}
		if len(stub2.requests[0].ImageSrcs) != 4 {
			t.Fatalf("expected 4 deduplicated images, got %d: %v", len(stub2.requests[0].ImageSrcs), stub2.requests[0].ImageSrcs)
		}
	})

	t.Run("64_image_cap_enforced", func(t *testing.T) {
		ws := t.TempDir()
		for i := 1; i <= 65; i++ {
			writeTestPNG(t, filepath.Join(ws, "many", fmt.Sprintf("f_%d.png", i)), 32, 32, distinctTestColor(i))
		}
		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}
		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

		argsJSON, _ := json.Marshal(InspectImagesArgs{Prompt: "Check all", Glob: "many/*.png"})
		_, err := tool.Execute(context.Background(), argsJSON, nil)
		if err == nil || !strings.Contains(err.Error(), "64") {
			t.Fatalf("expected >64 cap error, got: %v", err)
		}
		if len(stub.requests) != 0 {
			t.Fatalf("expected 0 provider calls when >64 cap triggers, got %d", len(stub.requests))
		}
	})

	t.Run("protected_daemon_path_blocked", func(t *testing.T) {
		ws := t.TempDir()
		daemonBase := t.TempDir()
		daemonSecret := filepath.Join(daemonBase, ".indirect-code", "slots", "slot-a", "secret.png")
		writeTestPNG(t, daemonSecret, 64, 64, distinctTestColor(0))

		for _, mode := range []string{"auto", "full"} {
			sb := NewSandbox(ws)
			sb.SetInteractivePolicy(mode, nil)
			stub := &inspectStubClient{}
			tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

			// Blocked via paths
			argsP, _ := json.Marshal(InspectImagesArgs{Prompt: "Leak", Paths: []string{daemonSecret}})
			if _, err := tool.Execute(context.Background(), argsP, nil); err == nil {
				t.Fatalf("mode=%s: protected daemon path MUST be blocked via paths", mode)
			}
			// Blocked via glob
			argsG, _ := json.Marshal(InspectImagesArgs{Prompt: "Leak", Glob: filepath.Join(filepath.Dir(daemonSecret), "*.png")})
			if _, err := tool.Execute(context.Background(), argsG, nil); err == nil {
				t.Fatalf("mode=%s: protected daemon path MUST be blocked via glob", mode)
			}
			if len(stub.requests) != 0 {
				t.Fatalf("mode=%s: expected 0 LLM calls on blocked daemon path, got %d", mode, len(stub.requests))
			}
		}
	})

	t.Run("escaping_symlink_blocked", func(t *testing.T) {
		ws := t.TempDir()
		outside := t.TempDir()
		secretImg := filepath.Join(outside, "secret.png")
		writeTestPNG(t, secretImg, 64, 64, distinctTestColor(2))

		// Escaping directory symlink/junction works unconditionally on both Windows and POSIX.
		escapeDir := filepath.Join(ws, "frames", "escape_dir")
		if err := os.MkdirAll(filepath.Dir(escapeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		createDirLinkOrJunction(t, escapeDir, outside)

		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}
		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

		argsDirPath, _ := json.Marshal(InspectImagesArgs{Prompt: "Read escape dir", Paths: []string{"frames/escape_dir/secret.png"}})
		if _, err := tool.Execute(context.Background(), argsDirPath, nil); err == nil {
			t.Fatal("escaping dir symlink/junction MUST be blocked via paths")
		}
		argsDirGlob, _ := json.Marshal(InspectImagesArgs{Prompt: "Read escape dir glob", Glob: "frames/escape_dir/*.png"})
		if _, err := tool.Execute(context.Background(), argsDirGlob, nil); err == nil {
			t.Fatal("escaping dir symlink/junction MUST be blocked via glob")
		}
		if ev := EvaluateToolCallWithRoots("inspect_images", argsDirPath, "auto", ws, "", false, nil, nil, nil); ev.Verdict != VerdictAsk {
			t.Fatalf("policy on escaping dir symlink/junction = %v, want VerdictAsk", ev.Verdict)
		}

		// File-level symlink (exercised on POSIX and developer-mode Windows).
		fileLink := filepath.Join(ws, "frames", "escape.png")
		if err := os.Symlink(secretImg, fileLink); err == nil {
			argsP, _ := json.Marshal(InspectImagesArgs{Prompt: "Read escape", Paths: []string{"frames/escape.png"}})
			if _, err := tool.Execute(context.Background(), argsP, nil); err == nil {
				t.Fatal("escaping file symlink MUST be blocked via paths")
			}
			argsG, _ := json.Marshal(InspectImagesArgs{Prompt: "Read escape", Glob: "frames/escape*.png"})
			if _, err := tool.Execute(context.Background(), argsG, nil); err == nil {
				t.Fatal("escaping file symlink MUST be blocked via glob")
			}
		}

		if len(stub.requests) != 0 {
			t.Fatalf("expected 0 LLM calls for escaping symlink/junction, got %d", len(stub.requests))
		}
	})

	t.Run("non_image_binary_file_blocked", func(t *testing.T) {
		ws := t.TempDir()
		fakePNG := filepath.Join(ws, "fake.png")
		if err := os.WriteFile(fakePNG, []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00, 0xde, 0xad, 0xbe, 0xef}, 0o644); err != nil {
			t.Fatal(err)
		}

		sb := NewSandbox(ws)
		sb.SetInteractivePolicy("auto", nil)
		stub := &inspectStubClient{}
		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

		argsP, _ := json.Marshal(InspectImagesArgs{Prompt: "Inspect binary", Paths: []string{"fake.png"}})
		if _, err := tool.Execute(context.Background(), argsP, nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not a supported image") {
			t.Fatalf("expected invalid image signature error, got: %v", err)
		}
		argsG, _ := json.Marshal(InspectImagesArgs{Prompt: "Inspect binary", Glob: "*.png"})
		if _, err := tool.Execute(context.Background(), argsG, nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not a supported image") {
			t.Fatalf("expected invalid image signature error via glob, got: %v", err)
		}
		if len(stub.requests) != 0 {
			t.Fatalf("expected 0 LLM calls for non-image binary, got %d", len(stub.requests))
		}
	})

	t.Run("pdf_cache_and_swarm_scratch_images_readable", func(t *testing.T) {
		ws := t.TempDir()
		fakeDaemon := filepath.Join(t.TempDir(), ".indirect-code")
		pdfCacheDir := filepath.Join(fakeDaemon, "pdf_cache")
		swarmScratchDir := filepath.Join(fakeDaemon, "swarms", "sw123", "scratch")

		pdfPage1 := filepath.Join(pdfCacheDir, "docsha", "pages", "page-001.png")
		pdfPage2 := filepath.Join(pdfCacheDir, "docsha", "pages", "page-002.png")
		scratchShot1 := filepath.Join(swarmScratchDir, "qa", "shot_1.png")
		scratchShot2 := filepath.Join(swarmScratchDir, "qa", "shot_2.png")

		writeTestPNG(t, pdfPage1, 80, 100, distinctTestColor(0))
		writeTestPNG(t, pdfPage2, 80, 100, distinctTestColor(1))
		writeTestPNG(t, scratchShot1, 100, 80, distinctTestColor(2))
		writeTestPNG(t, scratchShot2, 100, 80, distinctTestColor(3))

		sb := NewSandbox(ws)
		sb.AllowReadOnlyExtra(pdfCacheDir)
		sb.AllowScratch(swarmScratchDir)
		sb.SetInteractivePolicy("auto", nil)

		stub := &inspectStubClient{}
		tool := &InspectImagesTool{Client: stub, Model: "m", CWD: ws, Sandbox: sb}

		// Explicit paths spanning both pdf_cache/ and $SWARM_SCRATCH
		argsP, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Compare PDF page against swarm scratch screenshot.",
			Paths:  []string{pdfPage1, scratchShot1},
		})
		resP, err := tool.Execute(context.Background(), argsP, nil)
		if err != nil {
			t.Fatalf("pdf_cache + swarm_scratch explicit paths failed: %v", err)
		}
		if resP.Details.(map[string]any)["images_count"] != 2 {
			t.Fatalf("expected 2 images read, got %+v", resP.Details)
		}

		// Glob inside pdf_cache/
		argsPDFGlob, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Compare PDF pages.",
			Glob:   filepath.Join(pdfCacheDir, "docsha", "pages", "*.png"),
		})
		resPDF, err := tool.Execute(context.Background(), argsPDFGlob, nil)
		if err != nil {
			t.Fatalf("pdf_cache glob failed: %v", err)
		}
		if resPDF.Details.(map[string]any)["images_count"] != 2 {
			t.Fatalf("expected 2 pdf_cache images via glob, got %+v", resPDF.Details)
		}

		// Glob inside $SWARM_SCRATCH
		argsScratchGlob, _ := json.Marshal(InspectImagesArgs{
			Prompt: "Compare swarm scratch screenshots.",
			Glob:   filepath.Join(swarmScratchDir, "qa", "*.png"),
		})
		resScratch, err := tool.Execute(context.Background(), argsScratchGlob, nil)
		if err != nil {
			t.Fatalf("swarm_scratch glob failed: %v", err)
		}
		if resScratch.Details.(map[string]any)["images_count"] != 2 {
			t.Fatalf("expected 2 swarm_scratch images via glob, got %+v", resScratch.Details)
		}
	})
}

func TestEvaluateToolCallInspectImagesPolicyParity(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	brain := t.TempDir()
	outside := t.TempDir()
	fakeDaemon := filepath.Join(t.TempDir(), ".indirect-code")
	pdfCache := filepath.Join(fakeDaemon, "pdf_cache")
	swarmScratch := filepath.Join(fakeDaemon, "swarms", "sw1", "scratch")
	daemonSecret := filepath.Join(fakeDaemon, "slots", "slot-a", "secret.png")

	writeTestPNG(t, filepath.Join(ws, "frames", "a.png"), 32, 32, distinctTestColor(0))
	writeTestPNG(t, filepath.Join(ws, "frames", "b.png"), 32, 32, distinctTestColor(1))
	writeTestPNG(t, filepath.Join(outside, "ext.png"), 32, 32, distinctTestColor(2))
	writeTestPNG(t, filepath.Join(pdfCache, "doc", "pages", "p1.png"), 32, 32, distinctTestColor(3))
	writeTestPNG(t, filepath.Join(swarmScratch, "shot.png"), 32, 32, distinctTestColor(4))
	writeTestPNG(t, daemonSecret, 32, 32, distinctTestColor(5))

	extraRO := []string{pdfCache}
	extraScratch := []string{swarmScratch}

	mkArgs := func(a InspectImagesArgs) json.RawMessage {
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// 1. Workspace paths/glob: allow in auto/full, ask in ask.
	wsArgs := mkArgs(InspectImagesArgs{Prompt: "compare", Paths: []string{"frames/a.png"}, Glob: "frames/*.png"})
	if ev := EvaluateToolCallWithRoots("inspect_images", wsArgs, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAllow {
		t.Fatalf("workspace inspect_images in auto = %v, want VerdictAllow", ev.Verdict)
	}
	if ev := EvaluateToolCallWithRoots("inspect_images", wsArgs, "full", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAllow {
		t.Fatalf("workspace inspect_images in full = %v, want VerdictAllow", ev.Verdict)
	}
	if ev := EvaluateToolCallWithRoots("inspect_images", wsArgs, "ask", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAsk {
		t.Fatalf("workspace inspect_images in ask = %v, want VerdictAsk", ev.Verdict)
	}

	// 2. Mixed workspace + outside path MUST prompt in auto!
	mixedOutside := mkArgs(InspectImagesArgs{Prompt: "compare", Paths: []string{"frames/a.png", filepath.Join(outside, "ext.png")}})
	if ev := EvaluateToolCallWithRoots("inspect_images", mixedOutside, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAsk {
		t.Fatalf("mixed outside path in auto = %v, want VerdictAsk", ev.Verdict)
	}

	// 3. Outside glob MUST prompt in auto and include /** CallGrant for one-shot approval.
	outsideGlob := mkArgs(InspectImagesArgs{Prompt: "compare", Glob: filepath.Join(outside, "*.png")})
	evOutGlob := EvaluateToolCallWithRoots("inspect_images", outsideGlob, "auto", ws, brain, false, nil, extraRO, extraScratch)
	if evOutGlob.Verdict != VerdictAsk {
		t.Fatalf("outside glob in auto = %v, want VerdictAsk", evOutGlob.Verdict)
	}
	hasSubtreeGrant := false
	for _, g := range evOutGlob.Meta.CallGrants {
		if g.Kind == "fs_read" && strings.HasSuffix(g.Pattern, "/**") {
			hasSubtreeGrant = true
		}
	}
	if !hasSubtreeGrant {
		t.Fatalf("expected /** CallGrant for outside glob one-shot approval, got %+v", evOutGlob.Meta.CallGrants)
	}

	// 4. Protected workspace path (.env) in paths MUST prompt with high risk even in auto.
	envArgs := mkArgs(InspectImagesArgs{Prompt: "compare", Paths: []string{"frames/a.png", ".env"}})
	evEnv := EvaluateToolCallWithRoots("inspect_images", envArgs, "auto", ws, brain, false, nil, extraRO, extraScratch)
	if evEnv.Verdict != VerdictAsk || evEnv.Meta.Risk != "high" {
		t.Fatalf("protected .env path in auto = (%v, risk=%q), want (VerdictAsk, high)", evEnv.Verdict, evEnv.Meta.Risk)
	}

	// 5. Protected daemon path via paths OR glob MUST require one-time approval (no persistable rule) even in full mode!
	for _, tc := range []struct {
		name string
		args json.RawMessage
	}{
		{"paths", mkArgs(InspectImagesArgs{Prompt: "leak", Paths: []string{"frames/a.png", daemonSecret}})},
		{"glob_dir", mkArgs(InspectImagesArgs{Prompt: "leak", Glob: filepath.Join(filepath.Dir(daemonSecret), "*.png")})},
		{"glob_suffix", mkArgs(InspectImagesArgs{Prompt: "leak", Glob: "**/.indirect-code/slots/slot-a/*.png"})},
	} {
		ev := EvaluateToolCallWithRoots("inspect_images", tc.args, "full", ws, brain, false, nil, extraRO, extraScratch)
		if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
			t.Fatalf("%s daemon path in full = (%v, session=%v, always=%v, prop=%v), want non-persistable VerdictAsk",
				tc.name, ev.Verdict, ev.Meta.CanAllowSession, ev.Meta.CanAllowAlways, ev.Meta.ProposedRule)
		}
	}

	// 6. Explicit fs_read Deny rule MUST win over VerdictAsk (Deny > Ask > Allow).
	denyRules := []PermissionRule{
		{ID: "r1", Effect: "deny", Kind: "fs_read", Pattern: filepath.ToSlash(filepath.Join(ws, "frames", "b.png"))},
	}
	denyPlusAsk := mkArgs(InspectImagesArgs{
		Prompt: "compare",
		Paths:  []string{filepath.Join(outside, "ext.png"), "frames/b.png"},
	})
	if ev := EvaluateToolCallWithRoots("inspect_images", denyPlusAsk, "auto", ws, brain, false, denyRules, extraRO, extraScratch); ev.Verdict != VerdictDeny {
		t.Fatalf("Deny must win over Ask across multiple paths, got %v", ev.Verdict)
	}

	// 7. pdf_cache/ (extraReadOnlyRoots) and $SWARM_SCRATCH (extraScratchRoots) allowed in auto via both paths and glob!
	pdfArgs := mkArgs(InspectImagesArgs{
		Prompt: "compare pdf pages",
		Paths:  []string{filepath.Join(pdfCache, "doc", "pages", "p1.png")},
		Glob:   filepath.Join(pdfCache, "doc", "pages", "*.png"),
	})
	if ev := EvaluateToolCallWithRoots("inspect_images", pdfArgs, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAllow {
		t.Fatalf("pdf_cache inspect_images in auto = %v (%s), want VerdictAllow", ev.Verdict, ev.Meta.Reason)
	}
	scratchArgs := mkArgs(InspectImagesArgs{
		Prompt: "compare scratch",
		Paths:  []string{filepath.Join(swarmScratch, "shot.png")},
		Glob:   filepath.Join(swarmScratch, "*.png"),
	})
	if ev := EvaluateToolCallWithRoots("inspect_images", scratchArgs, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAllow {
		t.Fatalf("swarm_scratch inspect_images in auto = %v (%s), want VerdictAllow", ev.Verdict, ev.Meta.Reason)
	}

	// 8. PDF paths + region/regions/page follow exact same workspace confinement policy.
	pdfInWs := mkArgs(InspectImagesArgs{
		Prompt: "inspect schematic",
		Paths:  []string{"docs/blueprint.pdf"},
		Page:   2,
		Region: &ImageRegion{X1: f64Ptr(0.1), Y1: f64Ptr(0.1), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)},
	})
	if ev := EvaluateToolCallWithRoots("inspect_images", pdfInWs, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAllow {
		t.Fatalf("workspace pdf inspect_images in auto = %v (%s), want VerdictAllow", ev.Verdict, ev.Meta.Reason)
	}
	pdfOutside := mkArgs(InspectImagesArgs{
		Prompt: "inspect external pdf",
		Paths:  []string{filepath.Join(outside, "secret.pdf")},
		Page:   1,
	})
	if ev := EvaluateToolCallWithRoots("inspect_images", pdfOutside, "auto", ws, brain, false, nil, extraRO, extraScratch); ev.Verdict != VerdictAsk {
		t.Fatalf("outside pdf inspect_images in auto = %v, want VerdictAsk", ev.Verdict)
	}
}

func TestInspectImagesUniformRegionMultiRegionsAndPDFPageZoom(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Build two 400x200 split images (left half red, right half green / blue).
	writeSplit := func(name string, left, right color.RGBA) {
		img := image.NewRGBA(image.Rect(0, 0, 400, 200))
		for y := 0; y < 200; y++ {
			for x := 0; x < 400; x++ {
				if x < 200 {
					img.SetRGBA(x, y, left)
				} else {
					img.SetRGBA(x, y, right)
				}
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSplit("a.png", color.RGBA{R: 220, G: 30, B: 30, A: 255}, color.RGBA{R: 30, G: 210, B: 40, A: 255})
	writeSplit("b.png", color.RGBA{R: 220, G: 30, B: 30, A: 255}, color.RGBA{R: 30, G: 60, B: 220, A: 255})
	if err := os.WriteFile(filepath.Join(dir, "blueprint.pdf"), []byte("%PDF-1.7\n1 0 obj<<>>endobj\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := &inspectStubClient{}
	var pdfCalls int
	tool := &InspectImagesTool{
		Client:    client,
		Model:     "test-vision",
		ModelInfo: provider.Model{ID: "test-vision"},
		CWD:       dir,
		Sandbox:   NewSandbox(dir),
		PDFRenderPage: func(_ context.Context, _ string, page int, region *ImageRegion) (*PDFPageRenderResult, error) {
			pdfCalls++
			c := color.RGBA{R: 20, G: 180, B: 200, A: 255}
			if region != nil && *region.X1 >= 0.5 {
				c = color.RGBA{R: 230, G: 120, B: 20, A: 255}
			}
			return &PDFPageRenderResult{
				PNG:        makeTestPNGBytes(t, 300, 200, c),
				Width:      300,
				Height:     200,
				FullWidth:  1200,
				FullHeight: 800,
				DPI:        300.0,
				PageCount:  4,
				PageNumber: page,
			}, nil
		},
	}

	// 1. Uniform region applied to 2 images BEFORE resize/tiling.
	rawUniform, _ := json.Marshal(InspectImagesArgs{
		Prompt: "Compare right halves",
		Paths:  []string{"a.png", "b.png"},
		Region: &ImageRegion{X1: f64Ptr(0.5), Y1: f64Ptr(0.0), X2: f64Ptr(1.0), Y2: f64Ptr(1.0)},
	})
	res, err := tool.Execute(context.Background(), rawUniform, nil)
	if err != nil {
		t.Fatalf("uniform region Execute failed: %v", err)
	}
	attrs := map[string]string{}
	for _, a := range res.Attrs {
		attrs[a.Key] = a.Value
	}
	if attrs["region"] != "0.500,0.000,1.000,1.000" {
		t.Fatalf("expected region attr, got %+v", attrs)
	}
	det := res.Details.(map[string]any)
	if _, ok := det["region"].(map[string]any); !ok {
		t.Fatalf("expected region in Details, got %+v", det)
	}
	if len(client.requests) != 1 || len(client.requests[0].Images) != 2 {
		t.Fatalf("expected 1 request with 2 cropped images, got %d reqs", len(client.requests))
	}
	if client.requests[0].Images[0].Width != 200 || client.requests[0].Images[0].Height != 200 {
		t.Fatalf("expected cropped 200x200 image sent to vision model, got %dx%d", client.requests[0].Images[0].Width, client.requests[0].Images[0].Height)
	}

	// 2. Multi-region regions[] on a single image with contact_sheet=true!
	rawMulti, _ := json.Marshal(InspectImagesArgs{
		Prompt:       "Inspect header and right pane",
		Paths:        []string{"a.png"},
		ContactSheet: true,
		Regions: []InspectImageRegion{
			{X1: f64Ptr(0.0), Y1: f64Ptr(0.0), X2: f64Ptr(0.5), Y2: f64Ptr(1.0), Label: "left-red"},
			{X1: f64Ptr(0.5), Y1: f64Ptr(0.0), X2: f64Ptr(1.0), Y2: f64Ptr(1.0)},
		},
	})
	multiRes, err := tool.Execute(context.Background(), rawMulti, nil)
	if err != nil {
		t.Fatalf("multi-region Execute failed: %v", err)
	}
	multiAttrs := map[string]string{}
	for _, a := range multiRes.Attrs {
		multiAttrs[a.Key] = a.Value
	}
	if multiAttrs["regions"] != "2" || multiAttrs["images"] != "2" || multiAttrs["contact_sheets"] != "1" {
		t.Fatalf("unexpected multi-region attrs: %+v", multiAttrs)
	}
	multiDet := multiRes.Details.(map[string]any)
	if multiDet["regions_count"] != 2 {
		t.Fatalf("expected regions_count=2, got %+v", multiDet)
	}
	joinedTexts := strings.Join(client.requests[1].Texts, "\n")
	if !strings.Contains(joinedTexts, "left-red (0.00,0.00-0.50,1.00)") || !strings.Contains(joinedTexts, "#2 (0.50,0.00-1.00,1.00)") {
		t.Fatalf("expected labeled and unlabeled region legends, got:\n%s", joinedTexts)
	}

	// 3. PDF + page + regions[] + contact_sheet=true renders each region via PDFRenderPage!
	rawPDF, _ := json.Marshal(InspectImagesArgs{
		Prompt:       "Inspect blueprint title block and legend",
		Paths:        []string{"blueprint.pdf"},
		Page:         2,
		ContactSheet: true,
		Regions: []InspectImageRegion{
			{X1: f64Ptr(0.0), Y1: f64Ptr(0.0), X2: f64Ptr(0.4), Y2: f64Ptr(0.4), Label: "top-left"},
			{X1: f64Ptr(0.6), Y1: f64Ptr(0.6), X2: f64Ptr(1.0), Y2: f64Ptr(1.0), Label: "legend"},
		},
	})
	pdfRes, err := tool.Execute(context.Background(), rawPDF, nil)
	if err != nil {
		t.Fatalf("PDF multi-region Execute failed: %v", err)
	}
	if pdfCalls != 2 {
		t.Fatalf("expected 2 PDFRenderPage calls, got %d", pdfCalls)
	}
	pdfAttrs := map[string]string{}
	for _, a := range pdfRes.Attrs {
		pdfAttrs[a.Key] = a.Value
	}
	if pdfAttrs["pdf_page"] != "2" || pdfAttrs["regions"] != "2" {
		t.Fatalf("unexpected PDF inspect attrs: %+v", pdfAttrs)
	}
	pdfDet := pdfRes.Details.(map[string]any)
	if pdfDet["pdf_page"] != 2 || pdfDet["regions_count"] != 2 {
		t.Fatalf("unexpected PDF inspect details: %+v", pdfDet)
	}

	// 4. Validation error cases: mutually exclusive, >1 file with regions, PDF without page, page on image.
	mutExcl, _ := json.Marshal(InspectImagesArgs{
		Prompt:  "x",
		Paths:   []string{"a.png"},
		Region:  &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)},
		Regions: []InspectImageRegion{{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)}},
	})
	if _, err := tool.Execute(context.Background(), mutExcl, nil); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error, got %v", err)
	}

	multiFiles, _ := json.Marshal(InspectImagesArgs{
		Prompt:  "x",
		Paths:   []string{"a.png", "b.png"},
		Regions: []InspectImageRegion{{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)}},
	})
	if _, err := tool.Execute(context.Background(), multiFiles, nil); err == nil || !strings.Contains(err.Error(), "exactly 1") {
		t.Fatalf("expected single-input error for regions, got %v", err)
	}

	pdfNoPage, _ := json.Marshal(InspectImagesArgs{
		Prompt: "x",
		Paths:  []string{"blueprint.pdf"},
	})
	if _, err := tool.Execute(context.Background(), pdfNoPage, nil); err == nil || !strings.Contains(err.Error(), "page") {
		t.Fatalf("expected missing page error for PDF, got %v", err)
	}

	imgWithPage, _ := json.Marshal(InspectImagesArgs{
		Prompt: "x",
		Paths:  []string{"a.png"},
		Page:   1,
	})
	if _, err := tool.Execute(context.Background(), imgWithPage, nil); err == nil || !strings.Contains(err.Error(), "PDF") {
		t.Fatalf("expected PDF-only page error for regular image, got %v", err)
	}
}
