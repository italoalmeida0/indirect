package pdf

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rc4"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const localPortugueseSamplePDF = `C:\Users\italo\Documents\Proc\MighT\Desafio-MighT-Briefing-PT.pdf`

var sharedWazeroCacheDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pdf-wazero-cache-*")
	if err == nil {
		// Pre-warm the wazero compilation cache once before parallel tests read from it,
		// avoiding repeated cold PDFium WASM JIT compilations while keeping
		// TestCompilationCachePersistence strictly isolated on its own fresh TempDir.
		if eng, err := NewEngine(EngineOptions{CacheDir: dir, MaxConcurrent: 1}); err == nil {
			_ = eng.ensureCompiled()
			_ = eng.Close(context.Background())
		}
		sharedWazeroCacheDir = dir
	}
	code := m.Run()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

// pdfBuilder constructs valid, self-contained PDF 1.4 byte streams with accurate xref tables.
type pdfBuilder struct {
	objects []string
}

func (b *pdfBuilder) addObject(body string) int {
	b.objects = append(b.objects, body)
	return len(b.objects) // 1-based object number
}

func (b *pdfBuilder) build(rootObj int, encryptObj int, fileID []byte) []byte {
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xE2\xE3\xCF\xD3\n")

	offsets := make([]int, len(b.objects)+1)
	for i, body := range b.objects {
		offsets[i+1] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}

	xrefPos := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", len(b.objects)+1)
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(b.objects); i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}

	out.WriteString("trailer\n<<\n")
	fmt.Fprintf(&out, "/Size %d\n/Root %d 0 R\n", len(b.objects)+1, rootObj)
	if encryptObj > 0 {
		fmt.Fprintf(&out, "/Encrypt %d 0 R\n", encryptObj)
	}
	if len(fileID) > 0 {
		idHex := strings.ToUpper(hex.EncodeToString(fileID))
		fmt.Fprintf(&out, "/ID [<%s> <%s>]\n", idHex, idHex)
	}
	out.WriteString(">>\nstartxref\n")
	fmt.Fprintf(&out, "%d\n%%%%EOF\n", xrefPos)
	return out.Bytes()
}

// encodeWinAnsiPDFHex encodes a Latin-1/WinAnsi string as a PDF hex string (<...>)
// so Portuguese accents (ç ã é õ à â ê í ó ô ú) are unambiguous in PDF content streams.
func encodeWinAnsiPDFHex(s string) string {
	var out bytes.Buffer
	out.WriteByte('<')
	for _, r := range s {
		var b byte
		switch {
		case r <= 0xFF:
			b = byte(r)
		case r == '—':
			b = 0x97
		case r == '–':
			b = 0x96
		default:
			b = '?'
		}
		fmt.Fprintf(&out, "%02X", b)
	}
	out.WriteByte('>')
	return out.String()
}

func makeRGBGradientBytes(w, h int, seed byte) []byte {
	buf := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 3
			buf[off+0] = byte((x*255/max(w-1, 1) + int(seed)) % 256)
			buf[off+1] = byte((y*255/max(h-1, 1) + int(seed*2)) % 256)
			buf[off+2] = byte(((x ^ y) + int(seed*3)) % 256)
		}
	}
	return buf
}

// buildRichTestPDF creates a genuine 2-page PDF containing:
//   - Page 1 (A4 portrait 595x842 pt): unembedded Helvetica WinAnsi Portuguese text (ç ã é õ),
//     one 96x80 RGB raster image (kept at minDim=64), and one 32x32 tiny icon (filtered at minDim=64).
//   - Page 2 (A4 landscape 842x595 pt): Portuguese text + Form XObject wrapping an 84x72 RGB image.
func buildRichTestPDF() []byte {
	var b pdfBuilder

	// Reserve object slots:
	// 1: Catalog, 2: Pages, 3: Font (Helvetica WinAnsi),
	// 4: Page 1, 5: Page 1 content, 6: Image 96x80, 7: Tiny icon 32x32,
	// 8: Page 2, 9: Page 2 content, 10: Form XObject, 11: Form-nested Image 84x72
	catalogObj := b.addObject("<< /Type /Catalog /Pages 2 0 R >>")
	_ = b.addObject("<< /Type /Pages /Kids [4 0 R 8 0 R] /Count 2 >>")
	_ = b.addObject("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")

	// Page 1
	_ = b.addObject("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] " +
		"/Resources << /Font << /F1 3 0 R >> /XObject << /Im1 6 0 R /ImTiny 7 0 R >> >> " +
		"/Contents 5 0 R >>")

	line1 := encodeWinAnsiPDFHex("Atenção: solução rápida e função de organização")
	line2 := encodeWinAnsiPDFHex("Acentos PT-PT: ç ã é õ à â ê í ó ô ú Ç Ã É Õ")
	p1Stream := fmt.Sprintf(
		"BT\n/F1 18 Tf\n50 760 Td\n%s Tj\n0 -28 Td\n%s Tj\nET\n"+
			"q 192 0 0 160 50 520 cm /Im1 Do Q\n"+
			"q 32 0 0 32 300 520 cm /ImTiny Do Q\n",
		line1, line2,
	)
	_ = b.addObject(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(p1Stream), p1Stream))

	img96 := makeRGBGradientBytes(96, 80, 17)
	_ = b.addObject(fmt.Sprintf(
		"<< /Type /XObject /Subtype /Image /Width 96 /Height 80 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream",
		len(img96), string(img96),
	))

	imgTiny := makeRGBGradientBytes(32, 32, 99)
	_ = b.addObject(fmt.Sprintf(
		"<< /Type /XObject /Subtype /Image /Width 32 /Height 32 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream",
		len(imgTiny), string(imgTiny),
	))

	// Page 2 (landscape + Form XObject containing an 84x72 image)
	_ = b.addObject("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 842 595] " +
		"/Resources << /Font << /F1 3 0 R >> /XObject << /Fm1 10 0 R >> >> " +
		"/Contents 9 0 R >>")

	p2Line := encodeWinAnsiPDFHex("Página 2: verificação de gráficos e informação")
	p2Stream := fmt.Sprintf(
		"BT\n/F1 16 Tf\n60 520 Td\n%s Tj\nET\n"+
			"q 1 0 0 1 60 220 cm /Fm1 Do Q\n",
		p2Line,
	)
	_ = b.addObject(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(p2Stream), p2Stream))

	formStream := "q 168 0 0 144 0 0 cm /ImForm Do Q\n"
	_ = b.addObject(fmt.Sprintf(
		"<< /Type /XObject /Subtype /Form /BBox [0 0 200 200] /Resources << /XObject << /ImForm 11 0 R >> >> /Length %d >>\nstream\n%s\nendstream",
		len(formStream), formStream,
	))

	imgForm := makeRGBGradientBytes(84, 72, 53)
	_ = b.addObject(fmt.Sprintf(
		"<< /Type /XObject /Subtype /Image /Width 84 /Height 72 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream",
		len(imgForm), string(imgForm),
	))

	return b.build(catalogObj, 0, nil)
}

// buildEncryptedTestPDF generates a spec-compliant RC4-40 (Standard Security Handler V=1, R=2)
// password-protected PDF following PDF 1.7 Algorithms 3.1-3.5.
func buildEncryptedTestPDF(userPass, ownerPass string) []byte {
	padding := []byte{
		0x28, 0xBF, 0x4E, 0x5E, 0x4E, 0x75, 0x8A, 0x41,
		0x64, 0x00, 0x4E, 0x56, 0xFF, 0xFA, 0x01, 0x08,
		0x2E, 0x2E, 0x00, 0xB6, 0xD0, 0x68, 0x3E, 0x80,
		0x2F, 0x0C, 0xA9, 0xFE, 0x64, 0x53, 0x69, 0x7A,
	}
	padPwd := func(p string) []byte {
		out := make([]byte, 32)
		n := copy(out, []byte(p))
		copy(out[n:], padding[:32-n])
		return out
	}
	rc4XOR := func(key, data []byte) []byte {
		c, _ := rc4.NewCipher(key)
		dst := make([]byte, len(data))
		c.XORKeyStream(dst, data)
		return dst
	}

	fileID := []byte("0123456789ABCDEF")
	perm := int32(-4) // all permissions granted

	// Algorithm 3.3 (R=2): Compute O entry
	ownerHash := md5.Sum(padPwd(ownerPass))
	ownerKey := ownerHash[:5]
	oEntry := rc4XOR(ownerKey, padPwd(userPass))

	// Algorithm 3.2 (R=2): Compute file encryption key
	h := md5.New()
	h.Write(padPwd(userPass))
	h.Write(oEntry)
	var permBytes [4]byte
	binary.LittleEndian.PutUint32(permBytes[:], uint32(perm))
	h.Write(permBytes[:])
	h.Write(fileID)
	encKey := h.Sum(nil)[:5]

	// Algorithm 3.4 (R=2): Compute U entry
	uEntry := rc4XOR(encKey, padding)

	// Algorithm 3.1: Encrypt object stream/string for object (objNum, gen=0)
	encryptObjData := func(objNum int, plain []byte) []byte {
		kh := md5.New()
		kh.Write(encKey)
		kh.Write([]byte{byte(objNum), byte(objNum >> 8), byte(objNum >> 16), 0, 0})
		objKey := kh.Sum(nil)[:10] // min(n+5, 16) = 10 for n=5
		return rc4XOR(objKey, plain)
	}

	var b pdfBuilder
	catalogObj := b.addObject("<< /Type /Catalog /Pages 2 0 R >>")
	_ = b.addObject("<< /Type /Pages /Kids [4 0 R] /Count 1 >>")
	_ = b.addObject("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	_ = b.addObject("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 400 300] /Resources << /Font << /F1 3 0 R >> >> /Contents 5 0 R >>")

	plainStream := []byte(fmt.Sprintf("BT\n/F1 16 Tf\n40 200 Td\n%s Tj\nET\n", encodeWinAnsiPDFHex("Segredo protegido: ação confidencial")))
	encStream := encryptObjData(5, plainStream)
	_ = b.addObject(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(encStream), string(encStream)))

	encryptObj := b.addObject(fmt.Sprintf(
		"<< /Filter /Standard /V 1 /R 2 /Length 40 /P %d /O <%s> /U <%s> >>",
		perm,
		strings.ToUpper(hex.EncodeToString(oEntry)),
		strings.ToUpper(hex.EncodeToString(uEntry)),
	))

	return b.build(catalogObj, encryptObj, fileID)
}

func assertValidPNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
	if !bytes.HasPrefix(data, pngMagic) {
		t.Fatalf("expected valid PNG magic header, got %x", data[:min(len(data), 8)])
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	return img
}

func countNonWhitePixels(img image.Image) int {
	bounds := img.Bounds()
	nonWhite := 0
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			if r != 0xFFFF || g != 0xFFFF || b != 0xFFFF || a != 0xFFFF {
				nonWhite++
			}
		}
	}
	return nonWhite
}

func TestEngineRenderExtractTextAndImages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{
		CacheDir:      sharedWazeroCacheDir,
		MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() {
		if err := eng.Close(ctx); err != nil {
			t.Errorf("Engine.Close: %v", err)
		}
	}()

	pdfBytes := buildRichTestPDF()
	doc, err := eng.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := doc.Close(ctx); err != nil {
			t.Errorf("Document.Close: %v", err)
		}
	}()

	if got := doc.PageCount(); got != 2 {
		t.Fatalf("PageCount = %d, want 2", got)
	}

	// 1. Render Page 0 (A4 portrait) with default maxDim (1568)
	rendered, err := doc.RenderPagePNG(ctx, 0, 0)
	if err != nil {
		t.Fatalf("RenderPagePNG(0): %v", err)
	}
	if rendered.PageIndex != 0 {
		t.Fatalf("rendered.PageIndex = %d, want 0", rendered.PageIndex)
	}
	if rendered.Width <= 0 || rendered.Height <= 0 || rendered.Width > 1568 || rendered.Height > 1568 {
		t.Fatalf("rendered dimensions out of bounds: %dx%d", rendered.Width, rendered.Height)
	}
	if rendered.Height != 1568 {
		t.Fatalf("A4 portrait at 150 DPI should clamp height to 1568, got %dx%d", rendered.Width, rendered.Height)
	}
	img := assertValidPNG(t, rendered.PNG)
	if img.Bounds().Dx() != rendered.Width || img.Bounds().Dy() != rendered.Height {
		t.Fatalf("decoded PNG size %v != metadata %dx%d", img.Bounds(), rendered.Width, rendered.Height)
	}
	// Verify white background fill (top-left corner must be opaque white, not black or transparent).
	r, g, b, a := img.At(0, 0).RGBA()
	if r != 0xFFFF || g != 0xFFFF || b != 0xFFFF || a != 0xFFFF {
		t.Fatalf("expected opaque white background at (0,0), got RGBA(%d,%d,%d,%d)", r, g, b, a)
	}
	if nonWhite := countNonWhitePixels(img); nonWhite < 1000 {
		t.Fatalf("expected substantial rendered content, got only %d non-white pixels", nonWhite)
	}

	// 2. Extract embedded images on Page 0 (minDim=64 must keep 96x80 and skip 32x32)
	imgs0, err := doc.ExtractPageImages(ctx, 0, 64)
	if err != nil {
		t.Fatalf("ExtractPageImages(0, 64): %v", err)
	}
	if len(imgs0) != 1 {
		t.Fatalf("ExtractPageImages(0, 64) returned %d images, want 1", len(imgs0))
	}
	if imgs0[0].PageIndex != 0 || imgs0[0].Index != 1 {
		t.Fatalf("unexpected image metadata: %+v", imgs0[0])
	}
	if imgs0[0].Width < 64 || imgs0[0].Height < 64 {
		t.Fatalf("expected >= 64x64 image, got %dx%d", imgs0[0].Width, imgs0[0].Height)
	}
	decoded0 := assertValidPNG(t, imgs0[0].PNG)
	if decoded0.Bounds().Dx() != imgs0[0].Width || decoded0.Bounds().Dy() != imgs0[0].Height {
		t.Fatalf("extracted image PNG bounds %v != %dx%d", decoded0.Bounds(), imgs0[0].Width, imgs0[0].Height)
	}
	wantHash := sha256.Sum256(imgs0[0].PNG)
	if imgs0[0].SHA256 != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("SHA256 mismatch: got %q, want %q", imgs0[0].SHA256, hex.EncodeToString(wantHash[:]))
	}

	// With minDim=16, BOTH the 96x80 image and the 32x32 tiny icon should be extracted.
	imgs0Small, err := doc.ExtractPageImages(ctx, 0, 16)
	if err != nil {
		t.Fatalf("ExtractPageImages(0, 16): %v", err)
	}
	if len(imgs0Small) != 2 {
		t.Fatalf("ExtractPageImages(0, 16) returned %d images, want 2", len(imgs0Small))
	}

	// 3. Extract embedded image inside Form XObject on Page 1 (recursive descent!)
	imgs1, err := doc.ExtractPageImages(ctx, 1, 64)
	if err != nil {
		t.Fatalf("ExtractPageImages(1, 64): %v", err)
	}
	if len(imgs1) != 1 {
		t.Fatalf("ExtractPageImages(1, 64) inside Form XObject returned %d images, want 1", len(imgs1))
	}
	if imgs1[0].PageIndex != 1 || imgs1[0].Index != 1 {
		t.Fatalf("unexpected page 1 image metadata: %+v", imgs1[0])
	}
	assertValidPNG(t, imgs1[0].PNG)

	// 4. Extract Portuguese accented text on Page 0 & Page 1
	text0, err := doc.ExtractPageText(ctx, 0)
	if err != nil {
		t.Fatalf("ExtractPageText(0): %v", err)
	}
	if strings.Contains(text0, "\r") {
		t.Fatalf("ExtractPageText(0) contained unnormalized CR: %q", text0)
	}
	for _, want := range []string{"Atenção", "solução", "rápida", "função", "organização", "ç", "ã", "é", "õ", "Ç", "Ã", "É", "Õ"} {
		if !strings.Contains(text0, want) {
			t.Errorf("ExtractPageText(0) missing %q; got:\n%s", want, text0)
		}
	}

	text1, err := doc.ExtractPageText(ctx, 1)
	if err != nil {
		t.Fatalf("ExtractPageText(1): %v", err)
	}
	for _, want := range []string{"Página 2", "verificação", "gráficos", "informação"} {
		if !strings.Contains(text1, want) {
			t.Errorf("ExtractPageText(1) missing %q; got:\n%s", want, text1)
		}
	}
}

func TestFallbackFontOnlyRendering(t *testing.T) {
	t.Parallel()
	// Simulates a bare Alpine container with NO host font directories — only /fonts/fallback.ttf.
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{CacheDir: sharedWazeroCacheDir, MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.disableHostFonts = true
	defer eng.Close(ctx)

	doc, err := eng.Open(ctx, buildRichTestPDF(), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer doc.Close(ctx)

	rendered, err := doc.RenderPagePNG(ctx, 0, 1024)
	if err != nil {
		t.Fatalf("RenderPagePNG: %v", err)
	}
	img := assertValidPNG(t, rendered.PNG)

	// Check the top text band (y in [5%..25%] of page height) has dark rendered text pixels
	// drawn using the embedded Liberation Sans fallback font.
	b := img.Bounds()
	yStart := b.Dy() * 5 / 100
	yEnd := b.Dy() * 25 / 100
	darkTextPixels := 0
	for y := yStart; y < yEnd; y++ {
		for x := 0; x < b.Dx(); x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if r < 0x8000 && g < 0x8000 && bl < 0x8000 {
				darkTextPixels++
			}
		}
	}
	if darkTextPixels < 150 {
		t.Fatalf("expected rendered Portuguese text glyphs in top band using fallback font, got only %d dark pixels", darkTextPixels)
	}
}

func TestBGRAChannelAccuracy(t *testing.T) {
	t.Parallel()
	// Build a single-page PDF containing a 96x96 RGB image split into pure Red, Green, Blue vertical stripes
	// to prove BGRA -> NRGBA channel conversion never swaps R and B channels.
	const w, h = 96, 96
	rawRGB := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := (y*w + x) * 3
			switch {
			case x < 32:
				rawRGB[off+0] = 255 // Pure Red
			case x < 64:
				rawRGB[off+1] = 255 // Pure Green
			default:
				rawRGB[off+2] = 255 // Pure Blue
			}
		}
	}

	var b pdfBuilder
	cat := b.addObject("<< /Type /Catalog /Pages 2 0 R >>")
	_ = b.addObject("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	_ = b.addObject("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 96 96] /Resources << /XObject << /ImRGB 5 0 R >> >> /Contents 4 0 R >>")
	stream := "q 96 0 0 96 0 0 cm /ImRGB Do Q\n"
	_ = b.addObject(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	_ = b.addObject(fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d >>\nstream\n%s\nendstream", w, h, len(rawRGB), string(rawRGB)))
	pdfBytes := b.build(cat, 0, nil)

	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{CacheDir: sharedWazeroCacheDir, MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	doc, err := eng.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer doc.Close(ctx)

	assertRGBStripes := func(label string, img image.Image) {
		t.Helper()
		b := img.Bounds()
		midY := b.Min.Y + b.Dy()/2
		check := func(name string, xFrac float64, wantR, wantG, wantB uint8) {
			x := b.Min.X + int(float64(b.Dx())*xFrac)
			r16, g16, b16, a16 := img.At(x, midY).RGBA()
			r, g, bl, a := uint8(r16>>8), uint8(g16>>8), uint8(b16>>8), uint8(a16>>8)
			if r != wantR || g != wantG || bl != wantB || a != 255 {
				t.Errorf("%s %s stripe at (%d,%d): got RGBA(%d,%d,%d,%d), want (%d,%d,%d,255)",
					label, name, x, midY, r, g, bl, a, wantR, wantG, wantB)
			}
		}
		check("red", 1.0/6.0, 255, 0, 0)
		check("green", 3.0/6.0, 0, 255, 0)
		check("blue", 5.0/6.0, 0, 0, 255)
	}

	rp, err := doc.RenderPagePNG(ctx, 0, 512)
	if err != nil {
		t.Fatalf("RenderPagePNG: %v", err)
	}
	assertRGBStripes("RenderPagePNG", assertValidPNG(t, rp.PNG))

	imgs, err := doc.ExtractPageImages(ctx, 0, 64)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("ExtractPageImages: err=%v len=%d", err, len(imgs))
	}
	assertRGBStripes("ExtractPageImages", assertValidPNG(t, imgs[0].PNG))
}

func TestMalformedPDFsAndSemaphoreRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{CacheDir: sharedWazeroCacheDir, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	badInputs := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"garbage", []byte("this is definitely not a PDF document")},
		{"truncated_header", []byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\n")},
		{"corrupt_xref", []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\nxref\n0 999\ntrailer\n<< /Root 99 0 R >>\nstartxref\n999999\n%%EOF\n")},
		{"zero_pages", func() []byte {
			var b pdfBuilder
			cat := b.addObject("<< /Type /Catalog /Pages 2 0 R >>")
			_ = b.addObject("<< /Type /Pages /Kids [] /Count 0 >>")
			return b.build(cat, 0, nil)
		}()},
	}

	// Open > MaxConcurrent malformed PDFs to prove semaphore slots are NEVER leaked.
	for _, tc := range badInputs {
		doc, err := eng.Open(ctx, tc.data, "")
		if doc != nil {
			_ = doc.Close(ctx)
			t.Fatalf("%s: expected nil doc", tc.name)
		}
		if !errors.Is(err, ErrInvalidPDF) {
			t.Fatalf("%s: expected ErrInvalidPDF, got %v", tc.name, err)
		}
	}

	// Verify both semaphore slots are still available by opening 2 valid docs simultaneously.
	valid := buildRichTestPDF()
	d1, err := eng.Open(ctx, valid, "")
	if err != nil {
		t.Fatalf("valid open #1 after malformed PDFs failed: %v", err)
	}
	defer d1.Close(ctx)

	d2, err := eng.Open(ctx, valid, "")
	if err != nil {
		t.Fatalf("valid open #2 after malformed PDFs failed: %v", err)
	}
	defer d2.Close(ctx)
}

func TestPasswordProtectedPDF(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{CacheDir: sharedWazeroCacheDir, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	encPDF := buildEncryptedTestPDF("segredo-pt", "dono-pt")

	// Missing password -> ErrPasswordRequired
	if doc, err := eng.Open(ctx, encPDF, ""); !errors.Is(err, ErrPasswordRequired) {
		if doc != nil {
			_ = doc.Close(ctx)
		}
		t.Fatalf("empty password: got (%v, %v), want ErrPasswordRequired", doc, err)
	}

	// Wrong password -> ErrPasswordRequired
	if doc, err := eng.Open(ctx, encPDF, "senha-errada"); !errors.Is(err, ErrPasswordRequired) {
		if doc != nil {
			_ = doc.Close(ctx)
		}
		t.Fatalf("wrong password: got (%v, %v), want ErrPasswordRequired", doc, err)
	}

	// Correct password -> opens and decrypts PT-PT text cleanly
	doc, err := eng.Open(ctx, encPDF, "segredo-pt")
	if err != nil {
		t.Fatalf("correct password failed: %v", err)
	}
	defer doc.Close(ctx)

	if doc.PageCount() != 1 {
		t.Fatalf("PageCount = %d, want 1", doc.PageCount())
	}
	txt, err := doc.ExtractPageText(ctx, 0)
	if err != nil {
		t.Fatalf("ExtractPageText: %v", err)
	}
	if !strings.Contains(txt, "ação confidencial") {
		t.Fatalf("decrypted text missing expected phrase; got %q", txt)
	}
}

func TestConcurrentOpensRespectSemaphore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{CacheDir: sharedWazeroCacheDir, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	pdfBytes := buildRichTestPDF()

	// Part 1: 4 concurrent goroutines with MaxConcurrent=2 -> zero race, zero deadlock, all succeed.
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			doc, err := eng.Open(ctx, pdfBytes, "")
			if err != nil {
				errs <- fmt.Errorf("worker %d Open: %w", workerID, err)
				return
			}
			defer doc.Close(ctx)

			if doc.PageCount() != 2 {
				errs <- fmt.Errorf("worker %d PageCount=%d", workerID, doc.PageCount())
				return
			}
			rp, err := doc.RenderPagePNG(ctx, workerID%2, 512)
			if err != nil {
				errs <- fmt.Errorf("worker %d RenderPagePNG: %w", workerID, err)
				return
			}
			if len(rp.PNG) < 100 {
				errs <- fmt.Errorf("worker %d tiny PNG: %d bytes", workerID, len(rp.PNG))
				return
			}
			txt, err := doc.ExtractPageText(ctx, 0)
			if err != nil {
				errs <- fmt.Errorf("worker %d ExtractPageText: %w", workerID, err)
				return
			}
			if !strings.Contains(txt, "Atenção") {
				errs <- fmt.Errorf("worker %d missing accented text: %q", workerID, txt)
				return
			}
			imgs, err := doc.ExtractPageImages(ctx, 0, 64)
			if err != nil {
				errs <- fmt.Errorf("worker %d ExtractPageImages: %w", workerID, err)
				return
			}
			if len(imgs) != 1 {
				errs <- fmt.Errorf("worker %d expected 1 image, got %d", workerID, len(imgs))
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Part 2: Verify semaphore actually blocks a 3rd open until one closes (respecting ctx timeout).
	d1, err := eng.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open d1: %v", err)
	}
	defer d1.Close(ctx)
	d2, err := eng.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open d2: %v", err)
	}
	defer d2.Close(ctx)

	shortCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	if d3, err := eng.Open(shortCtx, pdfBytes, ""); !errors.Is(err, context.DeadlineExceeded) {
		if d3 != nil {
			_ = d3.Close(ctx)
		}
		t.Fatalf("3rd concurrent Open should block until timeout; got (%v, %v)", d3, err)
	}
}

func TestCompilationCachePersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "wazero-cache")
	pdfBytes := buildRichTestPDF()

	eng1, err := NewEngine(EngineOptions{CacheDir: cacheDir, MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("NewEngine #1: %v", err)
	}
	t0 := time.Now()
	doc1, err := eng1.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open #1: %v", err)
	}
	coldDur := time.Since(t0)
	_ = doc1.Close(ctx)
	if err := eng1.Close(ctx); err != nil {
		t.Fatalf("Close #1: %v", err)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persisted wazero cache entries in %s, got err=%v count=%d", cacheDir, err, len(entries))
	}

	eng2, err := NewEngine(EngineOptions{CacheDir: cacheDir, MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("NewEngine #2: %v", err)
	}
	defer eng2.Close(ctx)

	t1 := time.Now()
	doc2, err := eng2.Open(ctx, pdfBytes, "")
	if err != nil {
		t.Fatalf("Open #2 (warm cache): %v", err)
	}
	warmDur := time.Since(t1)
	defer doc2.Close(ctx)

	txt, err := doc2.ExtractPageText(ctx, 0)
	if err != nil || !strings.Contains(txt, "solução") {
		t.Fatalf("warm cache ExtractPageText failed: err=%v txt=%q", err, txt)
	}
	t.Logf("compilation cache timing: cold=%s warm=%s entries=%d", coldDur.Round(time.Millisecond), warmDur.Round(time.Millisecond), len(entries))
}

func TestFormatNativeTextMarkdown(t *testing.T) {
	t.Parallel()
	md := FormatNativeTextMarkdown(
		3,
		"Título Principal  \r\n\r\n\r\n  Col1    Col2\r\n  Ação    100%\r\n",
		[]string{"images/p003-img01.png", `images\p003-img02.png`},
		"pages/page-003.png",
	)
	for _, want := range []string{
		"<!-- page 3 -->",
		"Título Principal",
		"  Col1    Col2",
		"  Ação    100%",
		"images/p003-img01.png",
		"images/p003-img02.png",
		"pages/page-003.png",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("FormatNativeTextMarkdown missing %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "\r") {
		t.Errorf("FormatNativeTextMarkdown contained CR")
	}
	if strings.Contains(md, "\n\n\n") {
		t.Errorf("FormatNativeTextMarkdown did not collapse excessive blank lines:\n%q", md)
	}

	emptyMD := FormatNativeTextMarkdown(1, "   \r\n\t ", nil, "pages/page-001.png")
	if !strings.Contains(emptyMD, "<!-- page 1 -->") || !strings.Contains(emptyMD, "No extractable native text") || !strings.Contains(emptyMD, "pages/page-001.png") {
		t.Fatalf("unexpected empty page markdown:\n%s", emptyMD)
	}
}

func TestLocalPortugueseBriefingPDF(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(localPortugueseSamplePDF)
	if err != nil {
		if os.IsNotExist(err) {
			t.Skipf("local sample PDF not present on this machine: %s", localPortugueseSamplePDF)
		}
		t.Fatalf("ReadFile(%s): %v", localPortugueseSamplePDF, err)
	}

	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{
		CacheDir:      sharedWazeroCacheDir,
		MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	startOpen := time.Now()
	doc, err := eng.Open(ctx, raw, "")
	if err != nil {
		t.Fatalf("Open local briefing PDF: %v", err)
	}
	defer doc.Close(ctx)

	pages := doc.PageCount()
	if pages <= 0 {
		t.Fatalf("expected positive PageCount, got %d", pages)
	}
	t.Logf("Opened %s (%d bytes, %d pages) in %s", filepath.Base(localPortugueseSamplePDF), len(raw), pages, time.Since(startOpen).Round(time.Millisecond))

	var allText strings.Builder
	totalImages := 0
	for p := 0; p < pages; p++ {
		tRender := time.Now()
		rp, err := doc.RenderPagePNG(ctx, p, 1568)
		if err != nil {
			t.Fatalf("RenderPagePNG(page %d): %v", p, err)
		}
		if rp.Width <= 0 || rp.Height <= 0 || rp.Width > 1568 || rp.Height > 1568 {
			t.Fatalf("page %d dimensions out of bounds: %dx%d", p, rp.Width, rp.Height)
		}
		img := assertValidPNG(t, rp.PNG)
		if countNonWhitePixels(img) == 0 {
			t.Errorf("page %d rendered completely blank", p)
		}

		imgs, err := doc.ExtractPageImages(ctx, p, 64)
		if err != nil {
			t.Fatalf("ExtractPageImages(page %d): %v", p, err)
		}
		for _, ei := range imgs {
			assertValidPNG(t, ei.PNG)
			if ei.Width < 64 || ei.Height < 64 {
				t.Errorf("page %d image %d below minDim: %dx%d", p, ei.Index, ei.Width, ei.Height)
			}
			if len(ei.SHA256) != 64 {
				t.Errorf("page %d image %d invalid sha256: %q", p, ei.Index, ei.SHA256)
			}
		}
		totalImages += len(imgs)

		txt, err := doc.ExtractPageText(ctx, p)
		if err != nil {
			t.Fatalf("ExtractPageText(page %d): %v", p, err)
		}
		allText.WriteString(txt)
		allText.WriteByte('\n')

		if p < 3 || p == pages-1 {
			t.Logf("  page %d/%d: render=%dx%d (%d KiB in %s), images=%d, text=%d runes",
				p+1, pages, rp.Width, rp.Height, len(rp.PNG)/1024, time.Since(tRender).Round(time.Millisecond), len(imgs), len([]rune(txt)))
		}
	}

	fullText := allText.String()
	t.Logf("Total extracted across %d pages: %d images (>=64px), %d runes of text", pages, totalImages, len([]rune(fullText)))
	if len(strings.TrimSpace(fullText)) < 50 {
		t.Fatalf("expected real text from Portuguese briefing PDF, got only %d chars", len(fullText))
	}
	// Verify real Portuguese diacritics survived PDFium UTF-16LE extraction cleanly.
	accentHits := 0
	for _, ch := range []string{"ç", "ã", "é", "õ", "á", "í", "ó", "ú"} {
		if strings.Contains(strings.ToLower(fullText), ch) {
			accentHits++
		}
	}
	if accentHits < 3 {
		t.Fatalf("expected Portuguese accented characters in briefing text, only matched %d distinct accents", accentHits)
	}
}

// buildQuadrantVectorTestPDF creates a 1-page 600x800 pt PDF with distinct vector
// colored rectangles in each quadrant (PDF user space has bottom-left origin):
//   - Top-left screen quadrant    (x: 20..280, y: 420..780): pure Red  (1 0 0 rg)
//   - Bottom-right screen quadrant (x: 320..580, y: 20..380): pure Blue (0 0 1 rg)
func buildQuadrantVectorTestPDF() []byte {
	var b pdfBuilder
	catalogObj := b.addObject("<< /Type /Catalog /Pages 2 0 R >>")
	_ = b.addObject("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	_ = b.addObject("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Contents 4 0 R >>")
	stream := "1 0 0 rg 20 420 260 360 re f\n0 0 1 rg 320 20 260 360 re f\n"
	_ = b.addObject(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	return b.build(catalogObj, 0, nil)
}

func TestRenderPageRegionPNG(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, err := NewEngine(EngineOptions{
		CacheDir:      sharedWazeroCacheDir,
		MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close(ctx)

	doc, err := eng.Open(ctx, buildQuadrantVectorTestPDF(), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer doc.Close(ctx)

	// 1. Full-page render (region == nil) matches RenderPagePNG dimensions & valid PNG.
	fullRef, err := doc.RenderPagePNG(ctx, 0, 1568)
	if err != nil {
		t.Fatalf("RenderPagePNG: %v", err)
	}
	full, err := doc.RenderPageRegionPNG(ctx, 0, nil, 0, 0)
	if err != nil {
		t.Fatalf("RenderPageRegionPNG(nil): %v", err)
	}
	if full.Width != fullRef.Width || full.Height != fullRef.Height {
		t.Fatalf("full region dims %dx%d != RenderPagePNG %dx%d", full.Width, full.Height, fullRef.Width, fullRef.Height)
	}
	if full.PageCount != 1 || full.PageNumber != 1 || full.Region != nil {
		t.Fatalf("unexpected full metadata: count=%d num=%d region=%v", full.PageCount, full.PageNumber, full.Region)
	}
	if full.DPI <= 0 {
		t.Fatalf("expected positive full DPI, got %v", full.DPI)
	}
	fullImg := assertValidPNG(t, full.PNG)
	if fullImg.Bounds().Dx() != full.Width || fullImg.Bounds().Dy() != full.Height {
		t.Fatalf("decoded full PNG %v != metadata %dx%d", fullImg.Bounds(), full.Width, full.Height)
	}

	// 2. Cropped region (0.1..0.5, 0.1..0.5) renders at higher DPI than full-page and within <=1568px.
	topLeftReg := &PageRegion{X1: 0.1, Y1: 0.1, X2: 0.5, Y2: 0.5}
	tl, err := doc.RenderPageRegionPNG(ctx, 0, topLeftReg, 0, 0)
	if err != nil {
		t.Fatalf("RenderPageRegionPNG(top-left): %v", err)
	}
	if tl.DPI <= full.DPI {
		t.Fatalf("expected cropped DPI (%v) > full-page DPI (%v)", tl.DPI, full.DPI)
	}
	if tl.Width <= 0 || tl.Height <= 0 || tl.Width > 1568 || tl.Height > 1568 {
		t.Fatalf("top-left dimensions out of bounds: %dx%d", tl.Width, tl.Height)
	}
	if tl.FullWidth <= tl.Width || tl.FullHeight <= tl.Height {
		t.Fatalf("expected virtual full dims (%dx%d) > crop dims (%dx%d)", tl.FullWidth, tl.FullHeight, tl.Width, tl.Height)
	}
	tlImg := assertValidPNG(t, tl.PNG)
	// Center of (0.1..0.5, 0.1..0.5) is (0.3, 0.3) -> inside Red top-left rectangle!
	r, g, b, _ := tlImg.At(tlImg.Bounds().Dx()/2, tlImg.Bounds().Dy()/2).RGBA()
	if !(r>>8 > 220 && g>>8 < 30 && b>>8 < 30) {
		t.Fatalf("expected pure red inside top-left region crop, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// 3. Bottom-right region (0.55..0.95, 0.55..0.95) captures pure Blue rectangle (distinct from top-left!).
	brReg := &PageRegion{X1: 0.55, Y1: 0.55, X2: 0.95, Y2: 0.95}
	br, err := doc.RenderPageRegionPNG(ctx, 0, brReg, 0, 0)
	if err != nil {
		t.Fatalf("RenderPageRegionPNG(bottom-right): %v", err)
	}
	brImg := assertValidPNG(t, br.PNG)
	r, g, b, _ = brImg.At(brImg.Bounds().Dx()/2, brImg.Bounds().Dy()/2).RGBA()
	if !(b>>8 > 220 && r>>8 < 30 && g>>8 < 30) {
		t.Fatalf("expected pure blue inside bottom-right region crop, got RGB(%d,%d,%d)", r>>8, g>>8, b>>8)
	}
	if bytes.Equal(tl.PNG, br.PNG) {
		t.Fatalf("expected top-left and bottom-right renders to differ")
	}

	// 4. Tiny region caps at maxDPI (600.0).
	tiny, err := doc.RenderPageRegionPNG(ctx, 0, &PageRegion{X1: 0.2, Y1: 0.2, X2: 0.25, Y2: 0.25}, 1568, 600.0)
	if err != nil {
		t.Fatalf("RenderPageRegionPNG(tiny): %v", err)
	}
	if math.Abs(tiny.DPI-600.0) > 0.01 {
		t.Fatalf("expected tiny region DPI capped at 600.0, got %v", tiny.DPI)
	}
	assertValidPNG(t, tiny.PNG)

	// 5. Out-of-bounds page & invalid regions return clean errors.
	if _, err := doc.RenderPageRegionPNG(ctx, -1, nil, 0, 0); err == nil {
		t.Fatalf("expected error for negative page index")
	}
	if _, err := doc.RenderPageRegionPNG(ctx, 1, nil, 0, 0); err == nil {
		t.Fatalf("expected error for out-of-range page index")
	}
	badRegions := []*PageRegion{
		{X1: 0.6, Y1: 0.1, X2: 0.4, Y2: 0.5},
		{X1: 0.1, Y1: 0.5, X2: 0.5, Y2: 0.5},
		{X1: -0.1, Y1: 0.0, X2: 0.5, Y2: 0.5},
		{X1: 0.0, Y1: 0.0, X2: 1.1, Y2: 0.5},
		{X1: math.NaN(), Y1: 0.0, X2: 0.5, Y2: 0.5},
		{X1: 0.0, Y1: 0.0, X2: math.Inf(1), Y2: 0.5},
	}
	for i, bad := range badRegions {
		if _, err := doc.RenderPageRegionPNG(ctx, 0, bad, 0, 0); err == nil {
			t.Fatalf("case %d: expected error for invalid region %+v", i, bad)
		}
	}
}
