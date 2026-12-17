package pdf

import (
	"embed"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

//go:embed assets/pdfium.wasm.zst assets/fallback-font.ttf.zst
var embeddedAssets embed.FS

const (
	pdfiumWASMCompressedPath   = "assets/pdfium.wasm.zst"
	fallbackFontCompressedPath = "assets/fallback-font.ttf.zst"
)

func loadCompressedAsset(path string) ([]byte, error) {
	compressed, err := embeddedAssets.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("pdf: read embedded asset %s: %w", path, err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("pdf: create zstd decoder: %w", err)
	}
	defer dec.Close()

	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("pdf: decompress asset %s: %w", path, err)
	}
	return raw, nil
}
