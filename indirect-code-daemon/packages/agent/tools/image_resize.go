package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
	"strings"

	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

const (
	// MaxRawImageFileBytes is the hard pre-read / pre-decode input ceiling (50 MiB).
	MaxRawImageFileBytes = 50 * 1024 * 1024

	// maxImageInputDimension and maxImageInputPixels reject pixel-bomb image headers
	// before decodeImage allocates a full RGBA buffer.
	maxImageInputDimension = 16384
	maxImageInputPixels    = 40_000_000

	// maxImageDimension caps the longest edge at Anthropic/OpenAI optimal tile size,
	// avoiding multi-tile token explosion and Anthropic's >20-image 2000px cliff.
	maxImageDimension = 1568

	// maxImageRawBytes caps wire image bytes (~1.5 MiB base64).
	maxImageRawBytes = 1_125_000

	// passthroughMaxRawBytes allows small, already-compact supported images through verbatim.
	passthroughMaxRawBytes = 260 * 1024

	// transparentPNGMaxRawBytes preserves alpha as PNG only when compact.
	transparentPNGMaxRawBytes = 450 * 1024

	previewMaxDimension    = 320
	previewMaxDataURLBytes = 48 * 1024
)

var jpegQualitySchedule = []int{82, 72, 60, 45}

// ImageRegion selects a rectangular crop region in normalized 0.0..1.0
// coordinates ("norm", default) or original full-resolution pixels ("px").
type ImageRegion struct {
	X1    *float64 `json:"x1"`
	Y1    *float64 `json:"y1"`
	X2    *float64 `json:"x2"`
	Y2    *float64 `json:"y2"`
	Units string   `json:"units,omitempty"` // "" / "norm" (default) | "px"
}

// CropRect holds exact full-resolution pixel bounds and normalized 0..1 bounds
// for an extracted image crop.
type CropRect struct {
	X1     int     `json:"x1"`
	Y1     int     `json:"y1"`
	X2     int     `json:"x2"`
	Y2     int     `json:"y2"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	NormX1 float64 `json:"norm_x1"`
	NormY1 float64 `json:"norm_y1"`
	NormX2 float64 `json:"norm_x2"`
	NormY2 float64 `json:"norm_y2"`
}

// NormalizedImage holds wire-safe image bytes, dimensions, content hash, and UI preview.
type NormalizedImage struct {
	Data           string
	RawBytes       []byte
	MimeType       string
	OrigMime       string
	Width          int
	Height         int
	OrigWidth      int
	OrigHeight     int
	OrigBytes      int
	SHA256         string
	PreviewDataURL string
	Hints          []string
}

var (
	// ErrInvalidImageRegion marks invalid crop region arguments (caller error).
	ErrInvalidImageRegion = errors.New("invalid image region")

	errUnsupportedImage = errors.New("[Image omitted: could not be converted to a supported inline image format.]")
	errImageTooLarge    = errors.New("[Image omitted: could not be resized below the inline image size limit.]")
)

// ValidateImageRegionSyntax validates region coordinates and units without
// needing image pixel dimensions. Returns canonical units ("norm" or "px") and
// the four finite coordinate values.
func ValidateImageRegionSyntax(region *ImageRegion) (units string, x1, y1, x2, y2 float64, err error) {
	if region == nil {
		return "", 0, 0, 0, 0, fmt.Errorf("%w: region is required", ErrInvalidImageRegion)
	}
	var missing []string
	if region.X1 == nil {
		missing = append(missing, "x1")
	}
	if region.Y1 == nil {
		missing = append(missing, "y1")
	}
	if region.X2 == nil {
		missing = append(missing, "x2")
	}
	if region.Y2 == nil {
		missing = append(missing, "y2")
	}
	if len(missing) > 0 {
		return "", 0, 0, 0, 0, fmt.Errorf("%w: missing required field(s): %s", ErrInvalidImageRegion, strings.Join(missing, ", "))
	}

	x1, y1, x2, y2 = *region.X1, *region.Y1, *region.X2, *region.Y2
	for _, pair := range []struct {
		name string
		val  float64
	}{
		{"x1", x1}, {"y1", y1}, {"x2", x2}, {"y2", y2},
	} {
		if math.IsNaN(pair.val) || math.IsInf(pair.val, 0) {
			return "", 0, 0, 0, 0, fmt.Errorf("%w: %s must be a finite number", ErrInvalidImageRegion, pair.name)
		}
	}

	units = strings.ToLower(strings.TrimSpace(region.Units))
	switch units {
	case "", "norm":
		units = "norm"
	case "px":
	default:
		return "", 0, 0, 0, 0, fmt.Errorf("%w: unknown units %q (expected \"norm\" or \"px\")", ErrInvalidImageRegion, region.Units)
	}

	if x1 >= x2 || y1 >= y2 {
		return "", 0, 0, 0, 0, fmt.Errorf("%w: require x1 < x2 and y1 < y2 (got x1=%g, y1=%g, x2=%g, y2=%g)", ErrInvalidImageRegion, x1, y1, x2, y2)
	}

	if units == "norm" {
		if x1 < 0 || x2 > 1 || y1 < 0 || y2 > 1 {
			return "", 0, 0, 0, 0, fmt.Errorf("%w: normalized coordinates must be within 0.0..1.0 (got x1=%g, y1=%g, x2=%g, y2=%g); pass units: \"px\" for pixel coordinates", ErrInvalidImageRegion, x1, y1, x2, y2)
		}
	} else {
		if x1 < 0 || y1 < 0 {
			return "", 0, 0, 0, 0, fmt.Errorf("%w: pixel coordinates must be >= 0 (got x1=%g, y1=%g, x2=%g, y2=%g)", ErrInvalidImageRegion, x1, y1, x2, y2)
		}
	}

	return units, x1, y1, x2, y2, nil
}

// ValidateNormalizedRegion validates region strictly as normalized 0.0..1.0
// coordinates (rejecting units: "px"). Used for vector PDF page regions.
func ValidateNormalizedRegion(region *ImageRegion) (x1, y1, x2, y2 float64, err error) {
	if region != nil && strings.EqualFold(strings.TrimSpace(region.Units), "px") {
		return 0, 0, 0, 0, fmt.Errorf("%w: units: \"px\" is not supported for PDF vector rendering; use normalized 0.0..1.0 coordinates (units: \"norm\")", ErrInvalidImageRegion)
	}
	_, x1, y1, x2, y2, err = ValidateImageRegionSyntax(region)
	return x1, y1, x2, y2, err
}

// ResolveCropRect validates region against origW x origH and maps it to exact
// full-resolution pixel bounds and normalized 0.0..1.0 coordinates.
func ResolveCropRect(region *ImageRegion, origW, origH int) (*CropRect, error) {
	if origW <= 0 || origH <= 0 {
		return nil, fmt.Errorf("%w: invalid source dimensions %dx%d", ErrInvalidImageRegion, origW, origH)
	}
	units, x1, y1, x2, y2, err := ValidateImageRegionSyntax(region)
	if err != nil {
		return nil, err
	}

	var px1, py1, px2, py2 int
	var normX1, normY1, normX2, normY2 float64

	if units == "norm" {
		px1 = int(math.Floor(x1 * float64(origW)))
		py1 = int(math.Floor(y1 * float64(origH)))
		px2 = int(math.Round(x2 * float64(origW)))
		py2 = int(math.Round(y2 * float64(origH)))
		if px1 < 0 {
			px1 = 0
		}
		if px1 >= origW {
			px1 = origW - 1
		}
		if py1 < 0 {
			py1 = 0
		}
		if py1 >= origH {
			py1 = origH - 1
		}
		if px2 <= px1 {
			px2 = px1 + 1
		}
		if px2 > origW {
			px2 = origW
		}
		if py2 <= py1 {
			py2 = py1 + 1
		}
		if py2 > origH {
			py2 = origH
		}
		normX1, normY1, normX2, normY2 = x1, y1, x2, y2
	} else {
		if x2 > float64(origW) || y2 > float64(origH) {
			return nil, fmt.Errorf("%w: pixel coordinates out of bounds for %dx%d image (got x1=%g, y1=%g, x2=%g, y2=%g)", ErrInvalidImageRegion, origW, origH, x1, y1, x2, y2)
		}
		px1 = int(math.Floor(x1))
		py1 = int(math.Floor(y1))
		px2 = int(math.Ceil(x2))
		py2 = int(math.Ceil(y2))
		if px1 < 0 {
			px1 = 0
		}
		if px1 >= origW {
			px1 = origW - 1
		}
		if py1 < 0 {
			py1 = 0
		}
		if py1 >= origH {
			py1 = origH - 1
		}
		if px2 <= px1 {
			px2 = px1 + 1
		}
		if px2 > origW {
			px2 = origW
		}
		if py2 <= py1 {
			py2 = py1 + 1
		}
		if py2 > origH {
			py2 = origH
		}
		normX1 = float64(px1) / float64(origW)
		normY1 = float64(py1) / float64(origH)
		normX2 = float64(px2) / float64(origW)
		normY2 = float64(py2) / float64(origH)
	}

	return &CropRect{
		X1:     px1,
		Y1:     py1,
		X2:     px2,
		Y2:     py2,
		Width:  px2 - px1,
		Height: py2 - py1,
		NormX1: normX1,
		NormY1: normY1,
		NormX2: normX2,
		NormY2: normY2,
	}, nil
}

// CropDecodedImage extracts region from an already-decoded full-resolution
// image into an independent 0-based NRGBA buffer preserving exact alpha.
func CropDecodedImage(img image.Image, region *ImageRegion) (image.Image, *CropRect, error) {
	if img == nil {
		return nil, nil, errUnsupportedImage
	}
	b := img.Bounds()
	origW, origH := b.Dx(), b.Dy()
	rect, err := ResolveCropRect(region, origW, origH)
	if err != nil {
		return nil, nil, err
	}
	dst := image.NewNRGBA(image.Rect(0, 0, rect.Width, rect.Height))
	srcPt := image.Pt(b.Min.X+rect.X1, b.Min.Y+rect.Y1)
	draw.Draw(dst, dst.Bounds(), img, srcPt, draw.Src)
	return dst, rect, nil
}

// DecodeImageForCrop validates input caps and pixel-bomb limits and decodes the
// full-resolution image once so callers can extract multiple regions efficiently.
func DecodeImageForCrop(data []byte, mimeHint string) (image.Image, string, int, int, error) {
	if len(data) == 0 {
		return nil, "", 0, 0, errUnsupportedImage
	}
	if len(data) > MaxRawImageFileBytes {
		return nil, "", 0, 0, fmt.Errorf("[Image omitted: %d bytes exceeds 50MB input limit.]", len(data))
	}
	origMime := canonicalSourceMIME(sniffImageMIME(data))
	if origMime == "" {
		origMime = canonicalSourceMIME(mimeHint)
	}
	if origMime == "" {
		return nil, "", 0, 0, errUnsupportedImage
	}
	cfg, format, err := decodeImageConfig(data)
	if err != nil {
		return nil, "", 0, 0, errUnsupportedImage
	}
	origW, origH := cfg.Width, cfg.Height
	if origW <= 0 || origH <= 0 {
		return nil, "", 0, 0, errUnsupportedImage
	}
	if origW > maxImageInputDimension || origH > maxImageInputDimension || int64(origW)*int64(origH) > maxImageInputPixels {
		return nil, "", 0, 0, fmt.Errorf("[Image omitted: dimensions %dx%d exceed maximum allowed pixel limit (%dpx max edge, %d max pixels).]", origW, origH, maxImageInputDimension, maxImageInputPixels)
	}
	img, err := decodeImage(data, format)
	if err != nil {
		return nil, "", 0, 0, errUnsupportedImage
	}
	return img, origMime, origW, origH, nil
}

// CropAndNormalizeImage decodes the full-resolution image first, crops region
// from the original pixels, and runs the standard <=1568px resize + smart
// PNG/JPEG encode + <=320px thumbnail pipeline on the cropped pixels.
// When region is nil, it behaves identically to NormalizeImage.
func CropAndNormalizeImage(data []byte, mimeHint string, region *ImageRegion) (*NormalizedImage, *CropRect, error) {
	if region == nil {
		norm, err := NormalizeImage(data, mimeHint)
		if err != nil {
			return nil, nil, err
		}
		return &norm, nil, nil
	}
	if _, _, _, _, _, err := ValidateImageRegionSyntax(region); err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, errUnsupportedImage
	}
	if len(data) > MaxRawImageFileBytes {
		return nil, nil, fmt.Errorf("[Image omitted: %d bytes exceeds 50MB input limit.]", len(data))
	}
	origMime := canonicalSourceMIME(sniffImageMIME(data))
	if origMime == "" {
		origMime = canonicalSourceMIME(mimeHint)
	}
	if origMime == "" {
		return nil, nil, errUnsupportedImage
	}
	cfg, format, err := decodeImageConfig(data)
	if err != nil {
		return nil, nil, errUnsupportedImage
	}
	origW, origH := cfg.Width, cfg.Height
	if origW <= 0 || origH <= 0 {
		return nil, nil, errUnsupportedImage
	}
	if origW > maxImageInputDimension || origH > maxImageInputDimension || int64(origW)*int64(origH) > maxImageInputPixels {
		return nil, nil, fmt.Errorf("[Image omitted: dimensions %dx%d exceed maximum allowed pixel limit (%dpx max edge, %d max pixels).]", origW, origH, maxImageInputDimension, maxImageInputPixels)
	}
	// Validate pixel bounds before allocating the full-resolution pixel buffer.
	if _, err := ResolveCropRect(region, origW, origH); err != nil {
		return nil, nil, err
	}

	img, err := decodeImage(data, format)
	if err != nil {
		return nil, nil, errUnsupportedImage
	}
	cropped, cropRect, err := CropDecodedImage(img, region)
	if err != nil {
		return nil, nil, err
	}
	norm, err := NormalizeCroppedImage(cropped, origMime, origW, origH, len(data), cropRect)
	if err != nil {
		return nil, nil, err
	}
	return &norm, cropRect, nil
}

// NormalizeCroppedImage runs the <=1568px resize + smart PNG/JPEG encode +
// <=320px preview pipeline on an already-cropped image while recording full
// original dimensions and emitting a crisp crop hint.
func NormalizeCroppedImage(cropped image.Image, origMime string, origW, origH, origBytes int, crop *CropRect) (NormalizedImage, error) {
	if cropped == nil {
		return NormalizedImage{}, errUnsupportedImage
	}
	cb := cropped.Bounds()
	cropW, cropH := cb.Dx(), cb.Dy()
	if cropW <= 0 || cropH <= 0 {
		return NormalizedImage{}, errUnsupportedImage
	}
	return normalizeDecodedImage(cropped, cropW, cropH, origMime, origW, origH, origBytes, crop)
}

// NormalizeImage validates, resizes (<=1568px), smart-compresses (opaque -> JPEG first,
// transparent -> PNG only if <=450 KiB), hashes, and builds a <=320px UI thumbnail.
func NormalizeImage(data []byte, mimeHint string) (NormalizedImage, error) {
	if len(data) == 0 {
		return NormalizedImage{}, errUnsupportedImage
	}
	if len(data) > MaxRawImageFileBytes {
		return NormalizedImage{}, fmt.Errorf("[Image omitted: %d bytes exceeds 50MB input limit.]", len(data))
	}

	origMime := canonicalSourceMIME(sniffImageMIME(data))
	if origMime == "" {
		origMime = canonicalSourceMIME(mimeHint)
	}
	if origMime == "" {
		return NormalizedImage{}, errUnsupportedImage
	}

	origBytes := len(data)
	cfg, format, err := decodeImageConfig(data)
	if err != nil {
		// Extended/animated WebP variants that golang.org/x/image/webp cannot
		// decode can still pass through verbatim when within the wire byte cap.
		if origMime == "image/webp" {
			if len(data) <= maxImageRawBytes {
				rawCopy := bytes.Clone(data)
				return NormalizedImage{
					Data:      base64.StdEncoding.EncodeToString(rawCopy),
					RawBytes:  rawCopy,
					MimeType:  "image/webp",
					OrigMime:  "image/webp",
					OrigBytes: origBytes,
					SHA256:    sha256Hex(rawCopy),
				}, nil
			}
			return NormalizedImage{}, errImageTooLarge
		}
		return NormalizedImage{}, errUnsupportedImage
	}

	origW, origH := cfg.Width, cfg.Height
	if origW <= 0 || origH <= 0 {
		return NormalizedImage{}, errUnsupportedImage
	}
	if origW > maxImageInputDimension || origH > maxImageInputDimension || int64(origW)*int64(origH) > maxImageInputPixels {
		return NormalizedImage{}, fmt.Errorf("[Image omitted: dimensions %dx%d exceed maximum allowed pixel limit (%dpx max edge, %d max pixels).]", origW, origH, maxImageInputDimension, maxImageInputPixels)
	}

	canPassthroughFormat := origMime == "image/jpeg" ||
		(origMime == "image/png" && format == "png") ||
		origMime == "image/gif" ||
		origMime == "image/webp"

	if canPassthroughFormat && origW <= maxImageDimension && origH <= maxImageDimension && len(data) <= passthroughMaxRawBytes {
		rawCopy := bytes.Clone(data)
		b64 := base64.StdEncoding.EncodeToString(rawCopy)
		preview := buildPassthroughPreview(rawCopy, b64, format, origMime, origW, origH)
		return NormalizedImage{
			Data:           b64,
			RawBytes:       rawCopy,
			MimeType:       origMime,
			OrigMime:       origMime,
			Width:          origW,
			Height:         origH,
			OrigWidth:      origW,
			OrigHeight:     origH,
			OrigBytes:      origBytes,
			SHA256:         sha256Hex(rawCopy),
			PreviewDataURL: preview,
		}, nil
	}

	img, err := decodeImage(data, format)
	if err != nil {
		if origMime == "image/webp" && len(data) <= maxImageRawBytes {
			rawCopy := bytes.Clone(data)
			return NormalizedImage{
				Data:       base64.StdEncoding.EncodeToString(rawCopy),
				RawBytes:   rawCopy,
				MimeType:   "image/webp",
				OrigMime:   "image/webp",
				Width:      origW,
				Height:     origH,
				OrigWidth:  origW,
				OrigHeight: origH,
				OrigBytes:  origBytes,
				SHA256:     sha256Hex(rawCopy),
			}, nil
		}
		return NormalizedImage{}, errUnsupportedImage
	}

	return normalizeDecodedImage(img, origW, origH, origMime, origW, origH, origBytes, nil)
}

func normalizeDecodedImage(img image.Image, srcW, srcH int, origMime string, origW, origH, origBytes int, crop *CropRect) (NormalizedImage, error) {
	baseW, baseH := fitDimensions(srcW, srcH, maxImageDimension, maxImageDimension)
	scaleSteps := []float64{1.0, 0.75, 0.5}
	targetW, targetH := baseW, baseH

	for stepIdx := 0; ; stepIdx++ {
		if stepIdx < len(scaleSteps) {
			s := scaleSteps[stepIdx]
			if s < 1.0 {
				targetW = maxInt(1, int(math.Round(float64(baseW)*s)))
				targetH = maxInt(1, int(math.Round(float64(baseH)*s)))
			}
		} else {
			if targetW == 1 && targetH == 1 {
				break
			}
			nextW := maxInt(1, int(math.Floor(float64(targetW)*0.75)))
			nextH := maxInt(1, int(math.Floor(float64(targetH)*0.75)))
			if nextW == targetW && nextH == targetH {
				break
			}
			targetW, targetH = nextW, nextH
		}

		working := resizeImageIfNeeded(img, srcW, srcH, targetW, targetH)
		opaque := isOpaque(working)

		chosen, ok := selectSmartEncoding(working, opaque)
		if !ok {
			if targetW == 1 && targetH == 1 {
				break
			}
			continue
		}

		var hints []string
		if chosen.mimeType != origMime {
			hints = append(hints, "[Image converted from "+origMime+" to "+chosen.mimeType+".]")
		}
		if crop != nil {
			hints = append(hints, fmt.Sprintf(
				"[Cropped region (%.2f,%.2f)-(%.2f,%.2f) = %dx%d px at (%d,%d) of original %dx%d; displayed at %dx%d.]",
				crop.NormX1, crop.NormY1, crop.NormX2, crop.NormY2,
				crop.Width, crop.Height, crop.X1, crop.Y1,
				origW, origH, targetW, targetH,
			))
		} else if targetW != origW || targetH != origH {
			scale := float64(origW) / float64(targetW)
			hints = append(hints, "[Image: original "+strconv.Itoa(origW)+"x"+strconv.Itoa(origH)+", displayed at "+strconv.Itoa(targetW)+"x"+strconv.Itoa(targetH)+". Multiply coordinates by "+strconv.FormatFloat(scale, 'f', 2, 64)+" to map to original image.]")
		}

		b64 := base64.StdEncoding.EncodeToString(chosen.data)
		preview := buildPreviewFromDecoded(working, targetW, targetH, opaque, chosen.mimeType, b64)
		return NormalizedImage{
			Data:           b64,
			RawBytes:       chosen.data,
			MimeType:       chosen.mimeType,
			OrigMime:       origMime,
			Width:          targetW,
			Height:         targetH,
			OrigWidth:      origW,
			OrigHeight:     origH,
			OrigBytes:      origBytes,
			SHA256:         sha256Hex(chosen.data),
			PreviewDataURL: preview,
			Hints:          hints,
		}, nil
	}

	return NormalizedImage{}, errImageTooLarge
}

type encodedImage struct {
	data     []byte
	mimeType string
}

func resizeImageIfNeeded(src image.Image, srcW, srcH, targetW, targetH int) image.Image {
	if srcW == targetW && srcH == targetH && src.Bounds().Min == image.Pt(0, 0) {
		return src
	}
	dst := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

// isOpaque reports whether every pixel in img has full alpha (100% opaque).
func isOpaque(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				return false
			}
		}
	}
	return true
}

func compositeOverNeutral(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	bg := image.NewUniform(color.RGBA{R: 248, G: 249, B: 250, A: 255})
	draw.Draw(dst, dst.Bounds(), bg, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	return dst
}

func selectSmartEncoding(img image.Image, opaque bool) (encodedImage, bool) {
	if !opaque {
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, img); err == nil {
			pngBytes := pngBuf.Bytes()
			if len(pngBytes) <= transparentPNGMaxRawBytes && len(pngBytes) <= maxImageRawBytes {
				return encodedImage{data: pngBytes, mimeType: "image/png"}, true
			}
		}
		img = compositeOverNeutral(img)
	}

	for _, q := range jpegQualitySchedule {
		var jpegBuf bytes.Buffer
		if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: q}); err == nil {
			jb := jpegBuf.Bytes()
			if len(jb) <= maxImageRawBytes {
				return encodedImage{data: jb, mimeType: "image/jpeg"}, true
			}
		}
	}
	return encodedImage{}, false
}

func buildPassthroughPreview(raw []byte, rawB64, format, mime string, w, h int) string {
	if w <= previewMaxDimension && h <= previewMaxDimension {
		url := "data:" + mime + ";base64," + rawB64
		if len(url) <= previewMaxDataURLBytes {
			return url
		}
	}
	img, err := decodeImage(raw, format)
	if err != nil {
		return ""
	}
	return buildPreviewFromDecoded(img, w, h, isOpaque(img), mime, rawB64)
}

func buildPreviewFromDecoded(img image.Image, w, h int, opaque bool, chosenMime, chosenB64 string) string {
	if w <= previewMaxDimension && h <= previewMaxDimension && chosenB64 != "" {
		url := "data:" + chosenMime + ";base64," + chosenB64
		if len(url) <= previewMaxDataURLBytes {
			return url
		}
	}
	pw, ph := fitDimensions(w, h, previewMaxDimension, previewMaxDimension)
	thumb := resizeImageIfNeeded(img, w, h, pw, ph)
	if !opaque {
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, thumb); err == nil {
			url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBuf.Bytes())
			if len(url) <= previewMaxDataURLBytes {
				return url
			}
		}
		thumb = compositeOverNeutral(thumb)
	}
	for _, q := range []int{75, 60, 45, 30} {
		var jpegBuf bytes.Buffer
		if err := jpeg.Encode(&jpegBuf, thumb, &jpeg.Options{Quality: q}); err == nil {
			url := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBuf.Bytes())
			if len(url) <= previewMaxDataURLBytes {
				return url
			}
		}
	}
	return ""
}

// SniffImageMIME returns the canonical raster image MIME type ("image/png",
// "image/jpeg", "image/gif", "image/webp", "image/bmp") identified strictly by
// magic bytes, or "" if unrecognized (rejecting SVG, HTML, text, PDF, etc.).
func SniffImageMIME(data []byte) string {
	return sniffImageMIME(data)
}

// DecodeImageDimensions decodes image header dimensions (without full pixel
// allocation) and validates pixel-bomb ceilings (16384px edge, 40M pixels).
func DecodeImageDimensions(data []byte) (width, height int, format string, err error) {
	cfg, fmtName, err := decodeImageConfig(data)
	if err != nil {
		return 0, 0, "", err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, "", errUnsupportedImage
	}
	if cfg.Width > maxImageInputDimension || cfg.Height > maxImageInputDimension || int64(cfg.Width)*int64(cfg.Height) > maxImageInputPixels {
		return 0, 0, "", fmt.Errorf("[Image omitted: dimensions %dx%d exceed maximum allowed pixel limit (%dpx max edge, %d max pixels).]", cfg.Width, cfg.Height, maxImageInputDimension, maxImageInputPixels)
	}
	return cfg.Width, cfg.Height, fmtName, nil
}

func decodeImageConfig(data []byte) (image.Config, string, error) {
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		return cfg, format, nil
	}
	if cfg, err := webp.DecodeConfig(bytes.NewReader(data)); err == nil {
		return cfg, "webp", nil
	}
	if cfg, err := bmp.DecodeConfig(bytes.NewReader(data)); err == nil {
		return cfg, "bmp", nil
	}
	return image.Config{}, "", errors.New("unsupported image")
}

func decodeImage(data []byte, format string) (image.Image, error) {
	switch format {
	case "webp":
		return webp.Decode(bytes.NewReader(data))
	case "bmp":
		return bmp.Decode(bytes.NewReader(data))
	case "gif":
		return gif.Decode(bytes.NewReader(data))
	default:
		img, _, err := image.Decode(bytes.NewReader(data))
		return img, err
	}
}

func canonicalSourceMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch mime {
	case "image/png":
		return "image/png"
	case "image/jpeg", "image/jpg":
		return "image/jpeg"
	case "image/gif":
		return "image/gif"
	case "image/webp":
		return "image/webp"
	case "image/bmp", "image/x-bmp", "image/x-ms-bmp":
		return "image/bmp"
	default:
		return ""
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func fitDimensions(width, height, maxWidth, maxHeight int) (int, int) {
	w, h := width, height
	if w > maxWidth {
		h = int(math.Round(float64(h) * float64(maxWidth) / float64(w)))
		w = maxWidth
	}
	if h > maxHeight {
		w = int(math.Round(float64(w) * float64(maxHeight) / float64(h)))
		h = maxHeight
	}
	return maxInt(1, w), maxInt(1, h)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
