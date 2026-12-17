package pdf

import (
	"fmt"
	"path/filepath"
	"strings"
)

// FormatNativeTextMarkdown formats raw native PDF text extracted from a page into
// clean, layout-preserving Markdown suitable for pure-text fallback ingestion.
// pageNum is 1-based; pageImages lists relative paths to extracted embedded raster
// images (e.g. "images/p001-img01.png"); pagePNG is the relative path to the full
// rendered page PNG (e.g. "pages/page-001.png").
func FormatNativeTextMarkdown(pageNum int, rawText string, pageImages []string, pagePNG string) string {
	var b strings.Builder

	if pageNum > 0 {
		fmt.Fprintf(&b, "<!-- page %d -->\n", pageNum)
	}

	normalized := normalizePageText(rawText)
	if normalized == "" {
		b.WriteString("*(No extractable native text on this page.)*\n")
	} else {
		b.WriteString(normalized)
		if !strings.HasSuffix(normalized, "\n") {
			b.WriteByte('\n')
		}
	}

	hasAssets := len(pageImages) > 0 || strings.TrimSpace(pagePNG) != ""
	if hasAssets {
		b.WriteByte('\n')
		for idx, imgPath := range pageImages {
			p := strings.ReplaceAll(filepath.ToSlash(strings.TrimSpace(imgPath)), "\\", "/")
			if p == "" {
				continue
			}
			fmt.Fprintf(&b, "> [Visual: Embedded image %d on page %d — `%s`]\n", idx+1, pageNum, p)
		}
		if p := strings.ReplaceAll(filepath.ToSlash(strings.TrimSpace(pagePNG)), "\\", "/"); p != "" {
			fmt.Fprintf(&b, "> [Page Render: Full page %d PNG — `%s`]\n", pageNum, p)
		}
	}

	return b.String()
}

func normalizePageText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	// Replace form feeds / vertical tabs with paragraph breaks.
	s = strings.ReplaceAll(s, "\f", "\n\n")
	s = strings.ReplaceAll(s, "\v", "\n")

	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		// Preserve leading indentation (tables, code, nested lists) while stripping trailing spaces.
		trimmedRight := strings.TrimRight(line, " \t")
		if trimmedRight == "" {
			if len(cleaned) == 0 {
				continue
			}
			blankRun++
			if blankRun <= 1 {
				cleaned = append(cleaned, "")
			}
			continue
		}
		blankRun = 0
		cleaned = append(cleaned, trimmedRight)
	}

	// Trim trailing blank lines.
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	return strings.Join(cleaned, "\n")
}
