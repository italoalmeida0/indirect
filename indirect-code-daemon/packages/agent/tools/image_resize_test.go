package tools

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"strings"
	"testing"

	"golang.org/x/image/bmp"
)

func TestNormalizeImageOpaque4KPNGConvertsToCompactJPEG(t *testing.T) {
	t.Parallel()
	img := image.NewRGBA(image.Rect(0, 0, 3840, 2160))
	seed := uint32(0x12345678)
	for y := 0; y < 2160; y++ {
		baseG := uint8((y * 255) / 2160)
		for x := 0; x < 3840; x++ {
			seed = seed*1664525 + 1013904223
			dither := uint8((seed >> 28) & 0x07)
			baseR := uint8((x * 255) / 3840)
			img.SetRGBA(x, y, color.RGBA{
				R: baseR ^ dither,
				G: baseG ^ dither,
				B: uint8(((x/16 + y/16) * 7) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode 4k png: %v", err)
	}
	rawPNG := buf.Bytes()
	if len(rawPNG) <= passthroughMaxRawBytes {
		t.Fatalf("expected 4k screenshot PNG > 260 KiB, got %d bytes", len(rawPNG))
	}

	norm, err := NormalizeImage(rawPNG, "image/png")
	if err != nil {
		t.Fatalf("NormalizeImage failed: %v", err)
	}
	if norm.MimeType != "image/jpeg" {
		t.Fatalf("expected opaque 4K PNG to compress as image/jpeg, got %s", norm.MimeType)
	}
	if norm.OrigMime != "image/png" {
		t.Fatalf("expected OrigMime image/png, got %s", norm.OrigMime)
	}
	if norm.OrigWidth != 3840 || norm.OrigHeight != 2160 {
		t.Fatalf("unexpected OrigWidthxOrigHeight: %dx%d", norm.OrigWidth, norm.OrigHeight)
	}
	if norm.Width != 1568 || norm.Height != 882 {
		t.Fatalf("expected 1568x882 target dimensions, got %dx%d", norm.Width, norm.Height)
	}
	if len(norm.RawBytes) > maxImageRawBytes {
		t.Fatalf("wire bytes %d exceed maxImageRawBytes %d", len(norm.RawBytes), maxImageRawBytes)
	}
	if len(norm.RawBytes) >= len(rawPNG)/2 {
		t.Fatalf("expected substantial byte reduction from %d PNG bytes, got %d JPEG bytes", len(rawPNG), len(norm.RawBytes))
	}
	if len(norm.SHA256) != 64 {
		t.Fatalf("expected 64-char SHA256 hex, got %q", norm.SHA256)
	}
	if !strings.HasPrefix(norm.PreviewDataURL, "data:image/jpeg;base64,") {
		t.Fatalf("expected jpeg preview data URL, got prefix %q", norm.PreviewDataURL[:min(32, len(norm.PreviewDataURL))])
	}
	if len(norm.PreviewDataURL) > 66_000 {
		t.Fatalf("preview data URL too large: %d chars", len(norm.PreviewDataURL))
	}
	joinedHints := strings.Join(norm.Hints, "\n")
	if !strings.Contains(joinedHints, "converted from image/png to image/jpeg") {
		t.Fatalf("expected format conversion hint, got %q", joinedHints)
	}
	if !strings.Contains(joinedHints, "displayed at 1568x882") {
		t.Fatalf("expected coordinate scale hint, got %q", joinedHints)
	}
}

func TestNormalizeImageTransparentPNGPreservedWhenCompactAndFlattenedWhenHuge(t *testing.T) {
	t.Parallel()
	// 1. Compact semi-transparent PNG (>1568px wide so it goes through encode path, <=450 KiB output).
	smallAlpha := image.NewNRGBA(image.Rect(0, 0, 1800, 600))
	for y := 0; y < 600; y++ {
		for x := 0; x < 1800; x++ {
			alpha := uint8(255)
			if x < 200 {
				alpha = 96
			}
			smallAlpha.SetNRGBA(x, y, color.NRGBA{R: 30, G: 120, B: 210, A: alpha})
		}
	}
	var smallBuf bytes.Buffer
	if err := png.Encode(&smallBuf, smallAlpha); err != nil {
		t.Fatalf("encode small alpha png: %v", err)
	}
	normAlpha, err := NormalizeImage(smallBuf.Bytes(), "image/png")
	if err != nil {
		t.Fatalf("NormalizeImage compact alpha failed: %v", err)
	}
	if normAlpha.MimeType != "image/png" {
		t.Fatalf("expected compact transparent image to stay image/png, got %s", normAlpha.MimeType)
	}
	if normAlpha.Width != 1568 {
		t.Fatalf("expected resized width 1568, got %d", normAlpha.Width)
	}
	if len(normAlpha.RawBytes) > transparentPNGMaxRawBytes {
		t.Fatalf("expected PNG <= %d bytes, got %d", transparentPNGMaxRawBytes, len(normAlpha.RawBytes))
	}

	// 2. High-entropy semi-transparent PNG whose PNG encoding exceeds 450 KiB -> flattened to JPEG.
	noisyAlpha := image.NewNRGBA(image.Rect(0, 0, 1400, 1400))
	seed := uint32(0x9e3779b9)
	for y := 0; y < 1400; y++ {
		for x := 0; x < 1400; x++ {
			seed = seed*1664525 + 1013904223
			a := uint8(255)
			if x == 0 && y == 0 {
				a = 128 // single translucent pixel triggers !isOpaque
			}
			noisyAlpha.SetNRGBA(x, y, color.NRGBA{
				R: uint8(seed >> 24),
				G: uint8(seed >> 16),
				B: uint8(seed >> 8),
				A: a,
			})
		}
	}
	var noisyBuf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&noisyBuf, noisyAlpha); err != nil {
		t.Fatalf("encode noisy alpha png: %v", err)
	}
	normNoisy, err := NormalizeImage(noisyBuf.Bytes(), "image/png")
	if err != nil {
		t.Fatalf("NormalizeImage noisy alpha failed: %v", err)
	}
	if normNoisy.MimeType != "image/jpeg" {
		t.Fatalf("expected >450 KiB transparent PNG to composite & encode as image/jpeg, got %s", normNoisy.MimeType)
	}
	if len(normNoisy.RawBytes) > maxImageRawBytes {
		t.Fatalf("expected output <= %d bytes, got %d", maxImageRawBytes, len(normNoisy.RawBytes))
	}
}

func TestNormalizeImageSmallPassthroughBMPConversionWebPAnd50MBCap(t *testing.T) {
	t.Parallel()
	// 1. Small JPEG passthrough verbatim.
	tiny := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			tiny.SetRGBA(x, y, color.RGBA{R: 20, G: 60, B: 100, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, tiny, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	normJPG, err := NormalizeImage(jpgBuf.Bytes(), "image/jpeg")
	if err != nil {
		t.Fatalf("NormalizeImage small jpeg: %v", err)
	}
	if !bytes.Equal(normJPG.RawBytes, jpgBuf.Bytes()) {
		t.Fatalf("expected small JPEG bytes to pass through verbatim")
	}
	if normJPG.Width != 120 || normJPG.Height != 80 || normJPG.PreviewDataURL == "" {
		t.Fatalf("unexpected passthrough metadata: %+v", normJPG)
	}

	// 2. BMP always converts even when small.
	var bmpBuf bytes.Buffer
	if err := bmp.Encode(&bmpBuf, tiny); err != nil {
		t.Fatalf("encode bmp: %v", err)
	}
	normBMP, err := NormalizeImage(bmpBuf.Bytes(), "image/bmp")
	if err != nil {
		t.Fatalf("NormalizeImage bmp: %v", err)
	}
	if normBMP.OrigMime != "image/bmp" {
		t.Fatalf("expected OrigMime image/bmp, got %s", normBMP.OrigMime)
	}
	if normBMP.MimeType != "image/jpeg" && normBMP.MimeType != "image/png" {
		t.Fatalf("expected BMP converted to jpeg/png, got %s", normBMP.MimeType)
	}

	// 3. Undecodable/animated WebP container <= maxImageRawBytes passes through gracefully; > maxImageRawBytes errors cleanly.
	webpHeader := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X"), make([]byte, 300*1024)...)
	normWebP, err := NormalizeImage(webpHeader, "image/webp")
	if err != nil {
		t.Fatalf("expected undecodable WebP <= maxImageRawBytes to pass through, got %v", err)
	}
	if normWebP.MimeType != "image/webp" || len(normWebP.SHA256) != 64 {
		t.Fatalf("unexpected WebP passthrough result: mime=%s sha=%s", normWebP.MimeType, normWebP.SHA256)
	}
	oversizeWebP := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8X"), make([]byte, maxImageRawBytes+1024)...)
	if _, err := NormalizeImage(oversizeWebP, "image/webp"); err == nil {
		t.Fatalf("expected oversize undecodable WebP to fail cleanly")
	}

	// 4. Hard 50 MiB input cap rejected immediately.
	huge := make([]byte, MaxRawImageFileBytes+1)
	if _, err := NormalizeImage(huge, "image/png"); err == nil || !strings.Contains(err.Error(), "50MB") {
		t.Fatalf("expected 50MB cap error, got %v", err)
	}
}

func f64Ptr(v float64) *float64 { return &v }

func TestCropAndNormalizeImageFullResolutionQuadrantsAndAlpha(t *testing.T) {
	t.Parallel()
	// 4K image (3840x2160) split into 4 distinct solid quadrants:
	//   Top-left:     Red   (220, 30, 30)
	//   Top-right:    Green (30, 200, 40)
	//   Bottom-left:  Blue  (30, 60, 220)
	//   Bottom-right: Amber (230, 180, 20)
	img := image.NewRGBA(image.Rect(0, 0, 3840, 2160))
	for y := 0; y < 2160; y++ {
		for x := 0; x < 3840; x++ {
			var c color.RGBA
			switch {
			case x < 1920 && y < 1080:
				c = color.RGBA{R: 220, G: 30, B: 30, A: 255}
			case x >= 1920 && y < 1080:
				c = color.RGBA{R: 30, G: 200, B: 40, A: 255}
			case x < 1920 && y >= 1080:
				c = color.RGBA{R: 30, G: 60, B: 220, A: 255}
			default:
				c = color.RGBA{R: 230, G: 180, B: 20, A: 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode 4k quadrant png: %v", err)
	}
	raw := buf.Bytes()

	// 1. Normalized crop of top-right quadrant (0.5..1.0, 0.0..0.5) = 1920x1080 -> resized to 1568x882!
	norm, rect, err := CropAndNormalizeImage(raw, "image/png", &ImageRegion{
		X1: f64Ptr(0.5), Y1: f64Ptr(0.0), X2: f64Ptr(1.0), Y2: f64Ptr(0.5),
	})
	if err != nil {
		t.Fatalf("CropAndNormalizeImage norm: %v", err)
	}
	if rect.X1 != 1920 || rect.Y1 != 0 || rect.X2 != 3840 || rect.Y2 != 1080 || rect.Width != 1920 || rect.Height != 1080 {
		t.Fatalf("unexpected crop rect: %+v", rect)
	}
	if norm.OrigWidth != 3840 || norm.OrigHeight != 2160 {
		t.Fatalf("expected OrigWidthxOrigHeight 3840x2160, got %dx%d", norm.OrigWidth, norm.OrigHeight)
	}
	if norm.Width != 1568 || norm.Height != 882 {
		t.Fatalf("expected displayed 1568x882, got %dx%d", norm.Width, norm.Height)
	}
	if len(norm.SHA256) != 64 || norm.PreviewDataURL == "" {
		t.Fatalf("expected 64-char sha256 and preview, got sha=%q previewLen=%d", norm.SHA256, len(norm.PreviewDataURL))
	}
	if !strings.Contains(strings.Join(norm.Hints, "\n"), "Cropped region (0.50,0.00)-(1.00,0.50) = 1920x1080 px at (1920,0) of original 3840x2160; displayed at 1568x882") {
		t.Fatalf("unexpected crop hints: %v", norm.Hints)
	}
	decoded, _, err := image.Decode(bytes.NewReader(norm.RawBytes))
	if err != nil {
		t.Fatalf("decode cropped bytes: %v", err)
	}
	r, g, b, _ := decoded.At(decoded.Bounds().Dx()/2, decoded.Bounds().Dy()/2).RGBA()
	if !(g>>8 > 160 && r>>8 < 80 && b>>8 < 80) {
		t.Fatalf("expected green top-right quadrant pixel, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// 2. Pixel-units crop of small sub-region inside bottom-left quadrant (blue) preserves 1:1 resolution (<1568px)!
	pxNorm, pxRect, err := CropAndNormalizeImage(raw, "image/png", &ImageRegion{
		X1: f64Ptr(100), Y1: f64Ptr(1200), X2: f64Ptr(900), Y2: f64Ptr(1800), Units: "px",
	})
	if err != nil {
		t.Fatalf("CropAndNormalizeImage px: %v", err)
	}
	if pxRect.X1 != 100 || pxRect.Y1 != 1200 || pxRect.Width != 800 || pxRect.Height != 600 {
		t.Fatalf("unexpected px crop rect: %+v", pxRect)
	}
	if pxNorm.Width != 800 || pxNorm.Height != 600 {
		t.Fatalf("expected unscaled 800x600 crop, got %dx%d", pxNorm.Width, pxNorm.Height)
	}
	if pxNorm.SHA256 == norm.SHA256 {
		t.Fatalf("expected distinct SHA256 for different crops")
	}
	pxDecoded, _, err := image.Decode(bytes.NewReader(pxNorm.RawBytes))
	if err != nil {
		t.Fatalf("decode px crop: %v", err)
	}
	r, g, b, _ = pxDecoded.At(400, 300).RGBA()
	if !(b>>8 > 180 && r>>8 < 80 && g>>8 < 100) {
		t.Fatalf("expected blue bottom-left quadrant pixel, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// 3. Alpha preservation on transparent PNG crop.
	alphaImg := image.NewNRGBA(image.Rect(0, 0, 400, 400))
	for y := 0; y < 400; y++ {
		for x := 0; x < 400; x++ {
			a := uint8(255)
			if x >= 200 && y >= 200 {
				a = 90
			}
			alphaImg.SetNRGBA(x, y, color.NRGBA{R: 40, G: 130, B: 220, A: a})
		}
	}
	var alphaBuf bytes.Buffer
	if err := png.Encode(&alphaBuf, alphaImg); err != nil {
		t.Fatalf("encode alpha png: %v", err)
	}
	alphaNorm, _, err := CropAndNormalizeImage(alphaBuf.Bytes(), "image/png", &ImageRegion{
		X1: f64Ptr(0.5), Y1: f64Ptr(0.5), X2: f64Ptr(1.0), Y2: f64Ptr(1.0),
	})
	if err != nil {
		t.Fatalf("CropAndNormalizeImage alpha: %v", err)
	}
	if alphaNorm.MimeType != "image/png" {
		t.Fatalf("expected compact transparent crop to preserve image/png, got %s", alphaNorm.MimeType)
	}
	alphaDec, err := png.Decode(bytes.NewReader(alphaNorm.RawBytes))
	if err != nil {
		t.Fatalf("decode alpha crop png: %v", err)
	}
	_, _, _, aa := alphaDec.At(100, 100).RGBA()
	if aa>>8 != 90 {
		t.Fatalf("expected preserved alpha=90, got %d", aa>>8)
	}

	// 4. Tiny normalized region clamps safely to >= 1x1 within bounds.
	tinyRect, err := ResolveCropRect(&ImageRegion{
		X1: f64Ptr(0.9999), Y1: f64Ptr(0.9999), X2: f64Ptr(1.0), Y2: f64Ptr(1.0),
	}, 100, 100)
	if err != nil {
		t.Fatalf("tiny normalized region failed: %v", err)
	}
	if tinyRect.Width != 1 || tinyRect.Height != 1 || tinyRect.X1 != 99 || tinyRect.Y1 != 99 {
		t.Fatalf("expected 1x1 clamped corner rect, got %+v", tinyRect)
	}
}

func TestImageRegionValidationErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		region     *ImageRegion
		wantSubstr string
	}{
		{
			name:       "missing y2",
			region:     &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(0.5)},
			wantSubstr: "y2",
		},
		{
			name:       "NaN coord",
			region:     &ImageRegion{X1: f64Ptr(math.NaN()), Y1: f64Ptr(0), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)},
			wantSubstr: "finite",
		},
		{
			name:       "Inf coord",
			region:     &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(math.Inf(1)), Y2: f64Ptr(0.5)},
			wantSubstr: "finite",
		},
		{
			name:       "unknown units",
			region:     &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(0.5), Y2: f64Ptr(0.5), Units: "percent"},
			wantSubstr: "unknown units",
		},
		{
			name:       "inverted x",
			region:     &ImageRegion{X1: f64Ptr(0.6), Y1: f64Ptr(0.1), X2: f64Ptr(0.4), Y2: f64Ptr(0.5)},
			wantSubstr: "x1 < x2",
		},
		{
			name:       "equal y",
			region:     &ImageRegion{X1: f64Ptr(0.1), Y1: f64Ptr(0.5), X2: f64Ptr(0.5), Y2: f64Ptr(0.5)},
			wantSubstr: "y1 < y2",
		},
		{
			name:       "norm out of range hints px",
			region:     &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(500), Y2: f64Ptr(300)},
			wantSubstr: `units: "px"`,
		},
		{
			name:       "px out of image bounds",
			region:     &ImageRegion{X1: f64Ptr(0), Y1: f64Ptr(0), X2: f64Ptr(200), Y2: f64Ptr(50), Units: "px"},
			wantSubstr: "out of bounds",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveCropRect(tc.region, 100, 100)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !errors.Is(err, ErrInvalidImageRegion) {
				t.Fatalf("expected ErrInvalidImageRegion, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q missing %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}
