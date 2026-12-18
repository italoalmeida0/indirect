package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/core"
)

const (
	// ArrivalSpillThresholdBytes is the foreground synchronous output size
	// above which BashTool, ExecScriptTool, and FetchURLTool spill the full
	// lossless output to <BrainDir>/tool-<sanitizedCallID>.log and return a
	// compact inline preview to the LLM.
	ArrivalSpillThresholdBytes = 20 * 1024
	// MCPMaxOutputBytes is the spillover/truncation threshold for MCP tool
	// responses (10 KiB), writing full output to <BrainDir>/mcp-<callID>.log.
	MCPMaxOutputBytes = 10 * 1024

	arrivalSpillHeadLines     = 35
	arrivalSpillTailLines     = 25
	arrivalSpillContextRadius = 2

	arrivalSpillHeadBudgetBytes   = 2200
	arrivalSpillMiddleBudgetBytes = 1800
	arrivalSpillTailBudgetBytes   = 1600
	arrivalSpillMaxPreviewBytes   = 6 * 1024
)

var arrivalSpillFallbackSeq atomic.Uint64

// ArrivalSpillResult describes a spilled tool output written to BrainDir.
type ArrivalSpillResult struct {
	Path    string
	Preview string
	Lines   int
	Bytes   int
}

type arrivalSpillResult = ArrivalSpillResult

// maybeSpillOutput atomically writes fullText to <brainDir>/tool-<callID>.log
// when brainDir is configured and len(fullText) > ArrivalSpillThresholdBytes.
// On write error it fails open (returns ok=false) so tool execution still succeeds.
func maybeSpillOutput(ctx context.Context, brainDir string, fullText string) (arrivalSpillResult, bool) {
	return MaybeSpillOutputAt(ctx, brainDir, fullText, ArrivalSpillThresholdBytes, "tool-")
}

// MaybeSpillOutputAt atomically writes fullText to <brainDir>/<prefix><callID>.log
// when brainDir is configured and len(fullText) > thresholdBytes. On write error
// it fails open (returns ok=false) so tool execution still succeeds.
func MaybeSpillOutputAt(ctx context.Context, brainDir, fullText string, thresholdBytes int, prefix string) (ArrivalSpillResult, bool) {
	cleanBrain := strings.TrimSpace(brainDir)
	if thresholdBytes <= 0 {
		thresholdBytes = ArrivalSpillThresholdBytes
	}
	if cleanBrain == "" || len(fullText) <= thresholdBytes {
		return ArrivalSpillResult{}, false
	}
	cleanBrain = filepath.Clean(cleanBrain)

	callID := core.ToolCallID(ctx)
	if callID == "" {
		callID = core.ExecutionID(ctx)
	}
	safeID := sanitizeSpillCallID(callID)
	safePrefix := sanitizeSpillPrefix(prefix)
	spillPath := filepath.Join(cleanBrain, safePrefix+safeID+".log")
	if filepath.Clean(filepath.Dir(spillPath)) != cleanBrain {
		return ArrivalSpillResult{}, false
	}

	if err := durable.Write(spillPath, []byte(fullText)); err != nil {
		return ArrivalSpillResult{}, false
	}

	preview, totalLines, totalBytes := buildArrivalSpillPreview(fullText, spillPath)
	return ArrivalSpillResult{
		Path:    spillPath,
		Preview: preview,
		Lines:   totalLines,
		Bytes:   totalBytes,
	}, true
}

func sanitizeSpillPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return "tool-"
	}
	var b strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "tool-"
	}
	return out
}

// applySpillAttrs updates envelope attrs for a spilled tool result.
func applySpillAttrs(attrs []core.Attr, res arrivalSpillResult) []core.Attr {
	return ApplySpillAttrs(attrs, res)
}

// ApplySpillAttrs updates envelope attrs for a spilled tool result, preserving
// command status/exit/duration attrs while marking truncated=true, spilled=true,
// and recording spill_file (basename only), spill_lines, and spill_bytes.
func ApplySpillAttrs(attrs []core.Attr, res ArrivalSpillResult) []core.Attr {
	out := make([]core.Attr, 0, len(attrs)+5)
	hasTruncated := false
	for _, a := range attrs {
		switch a.Key {
		case "page", "next", "partial_last_line", "dropped_bytes", "info",
			"spilled", "spill_file", "spill_lines", "spill_bytes":
			// Superseded by the spilled head+diagnostics+tail preview / rewritten below.
			continue
		case "truncated":
			out = append(out, core.Attr{Key: "truncated", Value: "true"})
			hasTruncated = true
		default:
			out = append(out, a)
		}
	}
	if !hasTruncated {
		out = append([]core.Attr{{Key: "truncated", Value: "true"}}, out...)
	}
	out = append(out, core.Attr{Key: "spilled", Value: "true"})
	if base := filepath.Base(res.Path); res.Path != "" && base != "." && base != string(filepath.Separator) {
		out = append(out, core.Attr{Key: "spill_file", Value: base})
	}
	out = append(out,
		core.Attr{Key: "spill_lines", Value: strconv.Itoa(res.Lines)},
		core.Attr{Key: "spill_bytes", Value: strconv.Itoa(res.Bytes)},
	)
	return out
}

// sanitizeSpillCallID normalizes a tool call ID into a safe flat filename stem.
func sanitizeSpillCallID(callID string) string {
	trimmed := strings.TrimSpace(callID)
	if trimmed != "" {
		var b strings.Builder
		b.Grow(len(trimmed))
		for _, r := range trimmed {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
				b.WriteRune(r)
			} else {
				b.WriteByte('_')
			}
		}
		cleaned := strings.Trim(b.String(), "._-")
		if len(cleaned) > 80 {
			cleaned = strings.Trim(cleaned[:80], "._-")
		}
		if cleaned != "" {
			return cleaned
		}
	}
	seq := arrivalSpillFallbackSeq.Add(1)
	return fmt.Sprintf("call-%d-%d", time.Now().UnixNano(), seq)
}

type lineSpan struct {
	start int // inclusive 0-based line index
	end   int // inclusive 0-based line index
}

// CollapseCarriageReturns normalizes CRLF ("\r\n") to LF ("\n"), then for any
// line containing carriage-return ('\r') overwrites (such as curl, pip, or
// pytest progress bars), splits on '\r' and keeps the last non-empty segment
// (or empty string if all segments are empty). Apply ONLY to model-facing
// inline output and spill previews — never to raw lossless logs on disk.
func CollapseCarriageReturns(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if !strings.ContainsRune(line, '\r') {
			continue
		}
		parts := strings.Split(line, "\r")
		kept := ""
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j] != "" {
				kept = parts[j]
				break
			}
		}
		lines[i] = kept
	}
	return strings.Join(lines, "\n")
}

// buildArrivalSpillPreview constructs a compact (~4KB–6KB) deterministic preview:
// for valid top-level JSON arrays it builds a raw-slice structural preview
// ([0] + up to 3 error/failure elements + [N-1], preserving 64-bit integers
// byte-exact); otherwise [head 35 lines] + [extracted error/fail/panic/traceback
// lines with ±2 context] + [tail 25 lines] + [Full output saved to <path> ...].
func buildArrivalSpillPreview(fullText, spillPath string) (string, int, int) {
	totalBytes := len(fullText)
	totalLines := countLogicalLines(fullText)
	footer := fmt.Sprintf("[Full output saved to %s (%d lines, %d bytes) — use read/search on this file if more lines are needed]",
		spillPath, totalLines, totalBytes)
	if jsonPreview, ok := buildJSONArraySpillPreview(fullText, totalBytes, footer); ok {
		return jsonPreview, totalLines, totalBytes
	}
	return buildDiagnosticPreviewWithFooter(CollapseCarriageReturns(fullText), footer), totalLines, totalBytes
}

// BuildDiagnosticPreview constructs a compact (~4KB–6KB) inline diagnostic
// preview for finished background job output (reusing arrival_spill's head +
// error/fail/panic/traceback middle extraction + tail logic). Short outputs
// within the inline preview budget are returned verbatim with the optional footer.
func BuildDiagnosticPreview(fullText, footer string) string {
	collapsed := CollapseCarriageReturns(fullText)
	trimmed := strings.TrimSuffix(collapsed, "\n")
	if trimmed == "" {
		return footer
	}
	if len(trimmed) <= arrivalSpillMaxPreviewBytes-len(footer)-4 && countLogicalLines(trimmed) <= arrivalSpillHeadLines+arrivalSpillTailLines {
		if footer == "" {
			return trimmed
		}
		return trimmed + "\n\n" + footer
	}
	return buildDiagnosticPreviewWithFooter(collapsed, footer)
}

type jsonByteSpan struct {
	start int
	end   int
}

const (
	jsonArrayPreviewMaxErrorElems = 3
	jsonArrayPreviewMaxElemBytes  = 900
)

// buildJSONArraySpillPreview slices a valid top-level JSON array directly from
// raw bytes (zero json.Unmarshal/json.Marshal re-encoding so 64-bit integer IDs
// stay byte-exact), reporting total element count + byte size + element [0] +
// up to 3 error/failure elements + element [N-1] + lossless spill footer.
func buildJSONArraySpillPreview(fullText string, totalBytes int, footer string) (string, bool) {
	trimmed := strings.TrimSpace(fullText)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return "", false
	}
	if !json.Valid([]byte(trimmed)) {
		return "", false
	}
	spans, ok := scanTopLevelJSONArraySpans(trimmed)
	if !ok {
		return "", false
	}

	n := len(spans)
	var sb strings.Builder
	fmt.Fprintf(&sb, "[JSON array: %d element%s, %d bytes — structural preview]\n", n, pluralS(n), totalBytes)

	if n == 0 {
		sb.WriteString("[]")
		if footer != "" {
			sb.WriteString("\n\n")
			sb.WriteString(footer)
		}
		return enforcePreviewCeiling(sb.String(), footer), true
	}

	var errIndices []int
	for idx := 1; idx < n-1 && len(errIndices) < jsonArrayPreviewMaxErrorElems; idx++ {
		rawElem := trimmed[spans[idx].start:spans[idx].end]
		if jsonElemHasErrorMarker(rawElem) {
			errIndices = append(errIndices, idx)
		}
	}

	shownCount := 1
	if n > 1 {
		shownCount++
	}
	shownCount += len(errIndices)

	overhead := len(footer) + 320
	avail := arrivalSpillMaxPreviewBytes - overhead
	perElemCap := jsonArrayPreviewMaxElemBytes
	if avail > 0 && shownCount > 0 {
		if share := avail / shownCount; share < perElemCap {
			perElemCap = max(200, share)
		}
	}

	fmt.Fprintf(&sb, "[0]: %s\n", clipRawJSONElement(trimmed[spans[0].start:spans[0].end], perElemCap))

	if len(errIndices) > 0 {
		fmt.Fprintf(&sb, "--- [middle: %d error/failure element%s extracted from indices 1..%d] ---\n",
			len(errIndices), pluralS(len(errIndices)), n-2)
		for _, idx := range errIndices {
			fmt.Fprintf(&sb, "[%d]: %s\n", idx, clipRawJSONElement(trimmed[spans[idx].start:spans[idx].end], perElemCap))
		}
	} else if n > 2 {
		fmt.Fprintf(&sb, "--- [%d middle element%s omitted (indices 1..%d)] ---\n", n-2, pluralS(n-2), n-2)
	}

	if n > 1 {
		fmt.Fprintf(&sb, "[%d]: %s", n-1, clipRawJSONElement(trimmed[spans[n-1].start:spans[n-1].end], perElemCap))
	}

	preview := strings.TrimRight(sb.String(), "\n")
	if footer != "" {
		preview += "\n\n" + footer
	}
	return enforcePreviewCeiling(preview, footer), true
}

func scanTopLevelJSONArraySpans(s string) ([]jsonByteSpan, bool) {
	if len(s) < 2 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, false
	}
	i := skipJSONASCIIWS(s, 1)
	if i >= len(s) {
		return nil, false
	}
	if s[i] == ']' {
		return nil, skipJSONASCIIWS(s, i+1) == len(s)
	}

	var spans []jsonByteSpan
	for i < len(s) {
		elemStart := i
		depth := 0
		inString := false
		escaped := false
		doneElem := false
		closedArray := false
		for i < len(s) {
			b := s[i]
			if inString {
				if escaped {
					escaped = false
				} else if b == '\\' {
					escaped = true
				} else if b == '"' {
					inString = false
				}
				i++
				continue
			}
			switch b {
			case '"':
				inString = true
				i++
			case '{', '[':
				depth++
				i++
			case '}':
				if depth <= 0 {
					return nil, false
				}
				depth--
				i++
			case ']':
				if depth == 0 {
					elemEnd := trimTrailingJSONASCIIWS(s, elemStart, i)
					if elemEnd <= elemStart {
						return nil, false
					}
					spans = append(spans, jsonByteSpan{start: elemStart, end: elemEnd})
					i++
					doneElem = true
					closedArray = true
				} else {
					depth--
					i++
				}
			case ',':
				if depth == 0 {
					elemEnd := trimTrailingJSONASCIIWS(s, elemStart, i)
					if elemEnd <= elemStart {
						return nil, false
					}
					spans = append(spans, jsonByteSpan{start: elemStart, end: elemEnd})
					i = skipJSONASCIIWS(s, i+1)
					doneElem = true
				} else {
					i++
				}
			default:
				i++
			}
			if doneElem {
				break
			}
		}
		if !doneElem {
			return nil, false
		}
		if closedArray {
			return spans, skipJSONASCIIWS(s, i) == len(s)
		}
	}
	return nil, false
}

func skipJSONASCIIWS(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func trimTrailingJSONASCIIWS(s string, start, end int) int {
	for end > start {
		switch s[end-1] {
		case ' ', '\t', '\n', '\r':
			end--
		default:
			return end
		}
	}
	return end
}

func clipRawJSONElement(raw string, maxBytes int) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if len(raw) <= maxBytes {
		return raw
	}
	suffix := fmt.Sprintf(" … [element truncated, %d bytes total]", len(raw))
	budget := maxBytes - len(suffix)
	if budget < 32 {
		budget = 32
	}
	return snapUTF8Prefix(raw, budget) + suffix
}

// jsonElemHasErrorMarker checks whether a raw JSON element contains an
// error/failure marker ("error", "failed", "exception", or "status":"error"
// case-insensitively) while ignoring benign empty/falsy fields such as
// "error":null, "error":false, "error":"", "failed":false, or "failed":0.
func jsonElemHasErrorMarker(raw string) bool {
	lower := strings.ToLower(raw)
	if hasJSONStatusError(lower) {
		return true
	}
	for _, kw := range []string{"error", "failed", "exception"} {
		if hasActiveJSONErrorKeyword(lower, kw) {
			return true
		}
	}
	return false
}

func hasJSONStatusError(lower string) bool {
	offset := 0
	for {
		idx := strings.Index(lower[offset:], `"status"`)
		if idx < 0 {
			return false
		}
		pos := offset + idx + len(`"status"`)
		p := skipJSONASCIIWS(lower, pos)
		if p < len(lower) && lower[p] == ':' {
			p = skipJSONASCIIWS(lower, p+1)
			if strings.HasPrefix(lower[p:], `"error"`) || strings.HasPrefix(lower[p:], `"failed"`) {
				return true
			}
		}
		offset = pos
	}
}

func hasActiveJSONErrorKeyword(lower, kw string) bool {
	offset := 0
	for {
		idx := strings.Index(lower[offset:], kw)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(kw)
		offset = end

		// If kw is a JSON object key (`"error": ...` / `"failed": ...` / `"exception": ...`),
		// skip benign falsy/empty values like null, false, "", 0, [], {}.
		if pos > 0 && lower[pos-1] == '"' && end < len(lower) && lower[end] == '"' {
			afterKey := skipJSONASCIIWS(lower, end+1)
			if afterKey < len(lower) && lower[afterKey] == ':' {
				valPos := skipJSONASCIIWS(lower, afterKey+1)
				if isBenignJSONErrorVal(lower[valPos:]) {
					continue
				}
				return true
			}
		}

		// Skip benign zero-error phrases inside string values.
		ctxStart := max(0, pos-12)
		ctxEnd := min(len(lower), end+12)
		snippet := lower[ctxStart:ctxEnd]
		if strings.Contains(snippet, "0 error") ||
			strings.Contains(snippet, "0 failed") ||
			strings.Contains(snippet, "no error") ||
			strings.Contains(snippet, "without error") ||
			strings.Contains(snippet, "error=nil") ||
			strings.Contains(snippet, "errors: 0") ||
			strings.Contains(snippet, "failed: 0") {
			continue
		}
		return true
	}
}

func isBenignJSONErrorVal(rest string) bool {
	switch {
	case strings.HasPrefix(rest, "null"),
		strings.HasPrefix(rest, "false"),
		strings.HasPrefix(rest, `""`),
		strings.HasPrefix(rest, "[]"),
		strings.HasPrefix(rest, "{}"):
		return true
	case strings.HasPrefix(rest, "0"):
		if len(rest) == 1 {
			return true
		}
		next := rest[1]
		return next == ',' || next == '}' || next == ']' || next == ' ' || next == '\t' || next == '\n' || next == '\r'
	default:
		return false
	}
}

func buildDiagnosticPreviewWithFooter(fullText, footer string) string {
	trimmed := strings.TrimSuffix(fullText, "\n")
	if trimmed == "" {
		return footer
	}
	lines := strings.Split(trimmed, "\n")
	n := len(lines)

	// Single-line or ultra-few-line giant payload (e.g. minified JSON): show
	// bounded head + tail slices of the raw text so preview stays ~4KB–6KB.
	if n == 1 && len(lines[0]) > arrivalSpillHeadBudgetBytes+arrivalSpillTailBudgetBytes {
		line := lines[0]
		head := snapUTF8Prefix(line, arrivalSpillHeadBudgetBytes)
		tail := snapUTF8Suffix(line, arrivalSpillTailBudgetBytes)
		omitted := len(line) - len(head) - len(tail)
		if omitted < 0 {
			omitted = 0
		}
		var sb strings.Builder
		sb.WriteString(head)
		fmt.Fprintf(&sb, "\n… [%d bytes omitted on line 1] …\n", omitted)
		sb.WriteString(tail)
		if footer != "" {
			sb.WriteString("\n\n")
			sb.WriteString(footer)
		}
		return enforcePreviewCeiling(sb.String(), footer)
	}

	headEnd := arrivalSpillHeadLines
	if headEnd > n {
		headEnd = n
	}
	tailStart := n - arrivalSpillTailLines
	if tailStart < headEnd {
		tailStart = headEnd
	}

	renderPass := func(lineCap, headBudget, midBudget, tailBudget int) string {
		headRendered, headShown := renderHeadLines(lines[:headEnd], lineCap, headBudget)
		tailRendered, tailActualStart := renderTailLines(lines, tailStart, n, lineCap, tailBudget)

		midStart := headShown
		midEnd := tailActualStart
		if midEnd < midStart {
			midEnd = midStart
		}
		midLineCount := midEnd - midStart

		middleSection := ""
		if midLineCount > 0 {
			diagBody, diagSpans, omittedSpans := renderMiddleDiagnostics(lines, midStart, midEnd, lineCap, midBudget)
			if diagSpans > 0 {
				var mb strings.Builder
				fmt.Fprintf(&mb, "--- [middle: %d lines (L%d-L%d); extracted error/failure context (±%d lines)] ---\n",
					midLineCount, midStart+1, midEnd, arrivalSpillContextRadius)
				mb.WriteString(diagBody)
				if omittedSpans > 0 {
					fmt.Fprintf(&mb, "\n… (%d more diagnostic span%s in saved file)", omittedSpans, pluralS(omittedSpans))
				}
				middleSection = mb.String()
			} else {
				middleSection = fmt.Sprintf("--- [middle: %d lines omitted (L%d-L%d)] ---", midLineCount, midStart+1, midEnd)
			}
		}

		var sb strings.Builder
		if headRendered != "" {
			sb.WriteString(headRendered)
		}
		if middleSection != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(middleSection)
		}
		if tailRendered != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			if midLineCount > 0 {
				tailLines := n - tailActualStart
				fmt.Fprintf(&sb, "--- [tail: last %d line%s (L%d-L%d)] ---\n", tailLines, pluralS(tailLines), tailActualStart+1, n)
			}
			sb.WriteString(tailRendered)
		}
		if footer != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(footer)
		}
		return sb.String()
	}

	lineCap := 160
	if n <= 5 {
		lineCap = 900
	}
	candidate := renderPass(lineCap, 4200, arrivalSpillMiddleBudgetBytes, 3000)
	if len(candidate) > arrivalSpillMaxPreviewBytes {
		candidate = renderPass(76, 3000, 750, 2100)
	}
	return enforcePreviewCeiling(candidate, footer)
}

func renderHeadLines(lines []string, lineCap, budget int) (string, int) {
	var out []string
	used := 0
	for i, ln := range lines {
		clipped := clipPreviewLine(ln, lineCap)
		cost := len(clipped) + 1
		if i > 0 && used+cost > budget {
			return strings.Join(out, "\n"), i
		}
		out = append(out, clipped)
		used += cost
	}
	return strings.Join(out, "\n"), len(lines)
}

func renderTailLines(allLines []string, tailStart, n, lineCap, budget int) (string, int) {
	if tailStart >= n {
		return "", n
	}
	var rev []string
	used := 0
	actualStart := n
	for i := n - 1; i >= tailStart; i-- {
		clipped := clipPreviewLine(allLines[i], lineCap)
		cost := len(clipped) + 1
		if len(rev) > 0 && used+cost > budget {
			break
		}
		rev = append(rev, clipped)
		used += cost
		actualStart = i
	}
	for l, r := 0, len(rev)-1; l < r; l, r = l+1, r-1 {
		rev[l], rev[r] = rev[r], rev[l]
	}
	return strings.Join(rev, "\n"), actualStart
}

func renderMiddleDiagnostics(lines []string, midStart, midEnd, lineCap, budget int) (body string, includedSpans int, omittedSpans int) {
	var rawSpans []lineSpan
	for idx := midStart; idx < midEnd; idx++ {
		if !isDiagnosticErrorLine(lines[idx]) {
			continue
		}
		s := idx - arrivalSpillContextRadius
		if s < midStart {
			s = midStart
		}
		e := idx + arrivalSpillContextRadius
		if e >= midEnd {
			e = midEnd - 1
		}
		if len(rawSpans) > 0 && s <= rawSpans[len(rawSpans)-1].end+1 {
			if e > rawSpans[len(rawSpans)-1].end {
				rawSpans[len(rawSpans)-1].end = e
			}
		} else {
			rawSpans = append(rawSpans, lineSpan{start: s, end: e})
		}
	}
	if len(rawSpans) == 0 {
		return "", 0, 0
	}

	diagLineCap := max(lineCap, 240)
	var renderedSpans []string
	used := 0
	for spanIdx, sp := range rawSpans {
		var spanLines []string
		for lineIdx := sp.start; lineIdx <= sp.end; lineIdx++ {
			prefix := fmt.Sprintf("L%d: ", lineIdx+1)
			capForLine := lineCap
			if isDiagnosticErrorLine(lines[lineIdx]) {
				capForLine = diagLineCap
			}
			spanLines = append(spanLines, prefix+clipPreviewLine(lines[lineIdx], capForLine))
		}
		block := strings.Join(spanLines, "\n")
		sepLen := 0
		if len(renderedSpans) > 0 {
			sepLen = 5 // "\n...\n"
		}
		if used+sepLen+len(block) > budget {
			// If even the first span exceeds budget because it coalesced many
			// lines, keep only the anchor diagnostic lines inside this span.
			if len(renderedSpans) == 0 {
				var anchors []string
				for lineIdx := sp.start; lineIdx <= sp.end; lineIdx++ {
					if !isDiagnosticErrorLine(lines[lineIdx]) {
						continue
					}
					entry := fmt.Sprintf("L%d: %s", lineIdx+1, clipPreviewLine(lines[lineIdx], diagLineCap))
					if used+len(entry)+1 > budget && len(anchors) > 0 {
						break
					}
					anchors = append(anchors, entry)
					used += len(entry) + 1
				}
				if len(anchors) > 0 {
					renderedSpans = append(renderedSpans, strings.Join(anchors, "\n"))
					includedSpans++
					omittedSpans = len(rawSpans) - 1
					break
				}
			}
			omittedSpans = len(rawSpans) - spanIdx
			break
		}
		renderedSpans = append(renderedSpans, block)
		used += sepLen + len(block)
		includedSpans++
	}

	return strings.Join(renderedSpans, "\n...\n"), includedSpans, omittedSpans
}

// isDiagnosticErrorLine deterministically identifies error, failure, panic,
// exception, and traceback anchor lines without regex backtracking.
func isDiagnosticErrorLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "--- FAIL:") ||
		strings.HasPrefix(trimmed, "FAIL\t") ||
		strings.HasPrefix(trimmed, "FAIL:") ||
		trimmed == "FAIL" {
		return true
	}

	lower := strings.ToLower(trimmed)

	// Exclude common benign summary lines so "0 errors, 0 failed" is not noisy.
	if strings.Contains(lower, "0 error") ||
		strings.Contains(lower, "0 failed") ||
		strings.Contains(lower, "0 failures") ||
		strings.Contains(lower, "no error") ||
		strings.Contains(lower, "without error") ||
		strings.Contains(lower, "error=nil") ||
		strings.Contains(lower, "err=nil") ||
		strings.Contains(lower, "errors: 0") ||
		strings.Contains(lower, "failed: 0") {
		return false
	}

	substrings := []string{
		"panic:",
		"fatal:",
		"fatal error",
		"traceback (most recent call last)",
		"segmentation fault",
		"sigsegv",
		"syntaxerror",
		"typeerror",
		"referenceerror",
		"assertionerror",
		"unhandledpromiserejection",
		"caused by:",
		": error:",
		": error[",
		"error ts",
	}
	for _, needle := range substrings {
		if strings.Contains(lower, needle) {
			return true
		}
	}

	if strings.HasPrefix(lower, "error:") ||
		strings.HasPrefix(lower, "error ") ||
		strings.HasPrefix(lower, "error[") ||
		strings.HasPrefix(lower, "err:") {
		return true
	}

	return hasDiagnosticWord(lower, "error") ||
		hasDiagnosticWord(lower, "failed") ||
		hasDiagnosticWord(lower, "failure") ||
		hasDiagnosticWord(lower, "exception") ||
		hasDiagnosticWord(lower, "panic") ||
		hasDiagnosticWord(lower, "traceback")
}

func hasDiagnosticWord(lowerLine, word string) bool {
	offset := 0
	for {
		idx := strings.Index(lowerLine[offset:], word)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(word)
		leftOK := pos == 0 || !isWordChar(rune(lowerLine[pos-1]))
		rightOK := end == len(lowerLine) || !isWordChar(rune(lowerLine[end]))
		if leftOK && rightOK {
			return true
		}
		offset = pos + len(word)
	}
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func countLogicalLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func clipPreviewLine(line string, maxBytes int) string {
	line = strings.TrimRight(line, "\r")
	if len(line) <= maxBytes {
		return line
	}
	const suffix = " … [line truncated]"
	budget := maxBytes - len(suffix)
	if budget < 16 {
		budget = 16
	}
	return snapUTF8Prefix(line, budget) + suffix
}

func snapUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func snapUTF8Suffix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func enforcePreviewCeiling(preview, footer string) string {
	if len(preview) <= arrivalSpillMaxPreviewBytes {
		return preview
	}
	const marker = "\n… [preview clipped] …\n\n"
	room := arrivalSpillMaxPreviewBytes - len(footer) - len(marker)
	if room <= 0 {
		return snapUTF8Prefix(footer, arrivalSpillMaxPreviewBytes)
	}
	return snapUTF8Prefix(preview, room) + marker + footer
}
