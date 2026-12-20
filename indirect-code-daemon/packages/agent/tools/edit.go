package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/qjs"
)

// EditTool edits a single file using exact text replacement: every
// edits[].old_text must match a unique, non-overlapping region of the
// ORIGINAL file (edits are not applied incrementally), with fuzzy matching
// (trailing whitespace / smart quotes / dashes / special spaces
// normalization) as a fallback when an exact match fails.
type EditTool struct {
	CWD     string
	Sandbox *Sandbox
	Changes ChangeTracker
	// BrainDir is the absolute path of the per-session private workspace.
	// Scratch-space edits are never tracked: they are not user-facing changes.
	BrainDir string
	// FileTracker optionally records edited files for session overwrite tracking.
	FileTracker *FileTracker
	// CompactedFileAdvisory optionally returns a concise summary of earlier
	// compacted eras/decisions touching absPath; appended only when edit target
	// matching fails (valid edits are never blocked or altered).
	CompactedFileAdvisory func(absPath string) string
	// PathRulesContext optionally returns formatted path-scoped rules matched
	// for absPath (deduplicated once per session by the host's PathRuleMatcher).
	PathRulesContext func(absPath string) string
}

// textEdit is one targeted replacement. UnmarshalJSON also tolerates a
// JSON-encoded object string (a common LLM glitch on large edit batches).
type textEdit struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

func (e *textEdit) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return err
		}
		trimmed = bytes.TrimSpace([]byte(inner))
	}
	type plainTextEdit textEdit
	var raw plainTextEdit
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	*e = textEdit(raw)
	return nil
}

type editArgs struct {
	Path  string     `json:"path"`
	Edits []textEdit `json:"edits"`
}

const editSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Path to the file to edit (relative or absolute)"},"edits":{"type":"array","description":"One or more targeted replacements. Each edit is matched against the original file, not incrementally. Do not include overlapping or nested edits. If two changes touch the same block or nearby lines, merge them into one edit instead.","items":{"type":"object","properties":{"old_text":{"type":"string","description":"Exact text for one targeted replacement. It must be unique in the original file and must not overlap with any other edits[].old_text in the same call."},"new_text":{"type":"string","description":"Replacement text for this targeted edit."}},"required":["old_text","new_text"]}}},"required":["path","edits"]}`

func (t *EditTool) Name() string { return "edit" }
func (t *EditTool) Description() string {
	return "Edit a single file using exact text replacement. Every edits[].old_text must match a unique, non-overlapping region of the original file. If two changes affect the same block or nearby lines, merge them into one edit instead of emitting overlapping edits. Do not include large unchanged regions just to connect distant changes."
}
func (t *EditTool) Schema() json.RawMessage { return json.RawMessage(editSchema) }

func (t *EditTool) ToolConcurrencyClass(json.RawMessage) string { return "write_path" }

func (t *EditTool) ToolTargetPaths(raw json.RawMessage) []string {
	a, err := prepareEditArguments(raw)
	if err != nil || strings.TrimSpace(a.Path) == "" {
		return nil
	}
	if p := canonicalTargetPath(t.CWD, a.Path); p != "" {
		return []string{p}
	}
	return nil
}

// Preview validates the edit against current files and returns the diff without writing.
func (t *EditTool) Preview(ctx context.Context, raw json.RawMessage) (core.ToolResult, error) {
	return t.executeInternal(ctx, raw, true, nil)
}

func (t *EditTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	return t.executeInternal(ctx, raw, false, progress)
}

// prepareEditArguments normalizes the raw arguments: applies collision-checked
// cross-harness aliases (top-level and inside edits[]), and tolerates edits as
// a JSON string or a single edit object. All shapes are normalized into the
// canonical {path, edits[]} form.
func prepareEditArguments(raw json.RawMessage) (editArgs, error) {
	canon, err := CanonicalizeToolArgsForTool("edit", raw)
	if err != nil {
		return editArgs{}, fmt.Errorf("invalid args: %w", err)
	}
	trimmed := bytes.TrimSpace(canon)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return editArgs{}, nil
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &generic); err != nil {
		return editArgs{}, fmt.Errorf("invalid args: %w", err)
	}

	var a editArgs
	if v, ok := generic["path"]; ok {
		_ = json.Unmarshal(v, &a.Path)
	}

	if editsRaw, ok := generic["edits"]; ok {
		// edits as JSON string (some models send degenerate input).
		var s string
		if err := json.Unmarshal(editsRaw, &s); err == nil {
			trimmed := strings.TrimSpace(s)
			if trimmed != "" {
				var arr []textEdit
				if err := json.Unmarshal([]byte(trimmed), &arr); err == nil && len(arr) > 0 {
					a.Edits = append(a.Edits, arr...)
				} else {
					var one textEdit
					if err := json.Unmarshal([]byte(trimmed), &one); err == nil && (one.OldText != "" || one.NewText != "") {
						a.Edits = append(a.Edits, one)
					}
				}
				// Unparseable string: leave empty; validation below reports
				// it with the invalid-input message below.
			}
		} else if err := json.Unmarshal(editsRaw, &a.Edits); err == nil {
			// edits as array.
		} else {
			// edits as a single edit object.
			var one textEdit
			if err := json.Unmarshal(editsRaw, &one); err == nil && (one.OldText != "" || one.NewText != "") {
				a.Edits = append(a.Edits, one)
			}
			// Any other shape: leave empty; validation below reports it.
		}
	}
	return a, nil
}

func (t *EditTool) executeInternal(ctx context.Context, raw json.RawMessage, isPreview bool, progress func(string)) (core.ToolResult, error) {
	canon, err := CanonicalizeToolArgsForTool(t.Name(), raw)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if err := core.ValidateRequiredToolArgs(t.Name(), canon, t.Schema()); err != nil {
		return core.ToolResult{}, err
	}
	a, err := prepareEditArguments(canon)
	if err != nil {
		return core.ToolResult{}, err
	}
	if a.Path == "" {
		return core.ToolResult{}, requiredFieldErr("path is required", t.Schema())
	}
	if len(a.Edits) == 0 {
		// Empty edits are invalid.
		return core.ToolResult{}, requiredFieldErr("Edit tool input is invalid. edits must contain at least one replacement.", t.Schema())
	}

	path := a.Path
	abs := resolvePath(t.CWD, path)
	if err := t.Sandbox.CheckWritePath(abs); err != nil {
		return core.ToolResult{}, err
	}

	// Check if file exists and is readable/writable.
	if _, err := os.Stat(abs); err != nil {
		return core.ToolResult{}, fmt.Errorf("Could not edit file: %s. %s.", path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("Could not edit file: %s. %s.", path, err)
	}
	// Daemon safety rails (these guards keep pathological
	// inputs from corrupting binary files or burning daemon memory).
	if !isText(data) {
		return core.ToolResult{}, fmt.Errorf("Could not edit file: %s. binary file rejected.", path)
	}
	if len(data) > 2*1024*1024 {
		return core.ToolResult{}, fmt.Errorf("Could not edit file: %s. file too large (>2MB).", path)
	}

	// Change tracking: snapshot the content BEFORE the edit (first sighting
	// only). The tmp content is compared after the edit for the live diff.
	// Scratch-space edits are never tracked: they are not user-facing changes.
	isScratch := IsBrainPath(t.BrainDir, abs) || (t.Sandbox != nil && t.Sandbox.IsScratchPath(abs))
	if t.Changes != nil && !isScratch {
		if capped, tooLarge := cappedSnapshot(data); tooLarge {
			t.Changes.NoteBinaryEdit(abs, true)
		} else {
			t.Changes.NoteEditBefore(abs, capped)
		}
	}

	// Strip BOM before matching. The model will not include an invisible BOM
	// in old_text.
	bom := ""
	content := string(data)
	if strings.HasPrefix(content, "\uFEFF") {
		bom = "\uFEFF"
		content = content[len(bom):]
	}
	originalEnding := detectLineEnding(content)
	lineEndings := extractLineEndings(content)
	normalizedContent := normalizeToLF(content)

	baseContent, newContent, matchedEdits, err := applyEditsWithMatches(normalizedContent, a.Edits, path)
	if err != nil {
		if !isScratch && t.CompactedFileAdvisory != nil && isEditTargetMatchFailure(err) {
			if adv := strings.TrimSpace(t.CompactedFileAdvisory(abs)); adv != "" {
				err = fmt.Errorf("%w\n\nCompacted history note for %s: %s\nHint: call read(%q) to inspect the current file contents or session_history to review prior compacted changes before retrying edit.", err, path, adv, path)
			}
		}
		return core.ToolResult{}, err
	}

	finalContent := bom + reconstructMixedLineEndings(normalizedContent, lineEndings, originalEnding, matchedEdits)
	if !isPreview {
		st, statErr := os.Stat(abs)
		mode := os.FileMode(0o644)
		if statErr == nil {
			mode = st.Mode().Perm()
		}
		if err := durable.Replace(abs, bytes.NewReader([]byte(finalContent)), mode); err != nil {
			return core.ToolResult{}, fmt.Errorf("Could not edit file: %s. %s.", path, err)
		}
		if t.FileTracker != nil {
			t.FileTracker.MarkWritten(abs)
		}
	}

	// Frontend-only rendering: the APPLIED + numbered-diff view shown
	// by the UI transcript.
	display := t.renderDisplay(path, baseContent, newContent, len(a.Edits))

	// Post-edit numbered verification snippet (±4 lines around each edited
	// region) + instant syntax check (<5ms) so the model does not waste an
	// extra read turn verifying its edit.
	snippet := buildPostEditSnippet(normalizedContent, newContent, matchedEdits)
	syntaxWarn := checkEditedSyntax(path, newContent)

	bodyParts := make([]string, 0, 3)
	if snippet != "" {
		bodyParts = append(bodyParts, snippet)
	}
	if syntaxWarn != "" {
		bodyParts = append(bodyParts, syntaxWarn)
	}
	if !isPreview && !isScratch && t.PathRulesContext != nil {
		if pr := strings.TrimSpace(t.PathRulesContext(abs)); pr != "" {
			bodyParts = append(bodyParts, pr)
		}
	}
	var resultContent []provider.Content
	if len(bodyParts) > 0 {
		resultContent = []provider.Content{provider.TextBlock{Text: strings.Join(bodyParts, "\n")}}
	}

	attrs := []core.Attr{
		{Key: "info", Value: fmt.Sprintf("Successfully replaced %d block%s in %s.", len(a.Edits), pluralS(len(a.Edits)), path)},
		{Key: "path", Value: path},
		{Key: "edits", Value: fmt.Sprintf("%d", len(a.Edits))},
	}
	if syntaxWarn != "" {
		attrs = append(attrs, core.Attr{Key: "syntax_warning", Value: "true"})
	}

	return core.ToolResult{
		Content: resultContent,
		Attrs:   attrs,
		Details: map[string]any{
			"display": display,
			"diff":    DiffText(baseContent, newContent),
			"path":    abs,
			"files":   []string{path},
			"edits":   len(a.Edits),
			"dry_run": isPreview,
		},
	}, nil
}

// renderDisplay builds the presentation for the UI: notice, "APPLIED.", the
// per-file check mark with match count, and the numbered context diff.
func (t *EditTool) renderDisplay(path, baseContent, newContent string, matches int) string {
	var b strings.Builder
	b.WriteString(LinePrefixNotice)
	b.WriteString("APPLIED.\n")
	fmt.Fprintf(&b, "\n✓ %s (%d match%s)\n", slash(path), matches, plural(matches))
	aiDiff := DiffTextNumbered(baseContent, newContent)
	if aiDiff != "" {
		b.WriteString(aiDiff)
		if !strings.HasSuffix(aiDiff, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Edit engine (exact + fuzzy text replacement)
// ---------------------------------------------------------------------------

// normalizeToLF converts CRLF/CR line endings to LF.
func normalizeToLF(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// restoreLineEndings converts LF back to the original ending.
func restoreLineEndings(text, ending string) string {
	switch ending {
	case "\r\n":
		return strings.ReplaceAll(text, "\n", "\r\n")
	case "\r":
		return strings.ReplaceAll(text, "\n", "\r")
	default:
		return text
	}
}

// extractLineEndings records the exact line ending ("\r\n", "\n", "\r", or ""
// for an unterminated final line) for every line in raw content before LF
// normalization. Its indices correspond 1:1 with lines in normalizeToLF(content).
func extractLineEndings(content string) []string {
	var endings []string
	i := 0
	for i < len(content) {
		switch content[i] {
		case '\r':
			if i+1 < len(content) && content[i+1] == '\n' {
				endings = append(endings, "\r\n")
				i += 2
			} else {
				endings = append(endings, "\r")
				i++
			}
		case '\n':
			endings = append(endings, "\n")
			i++
		default:
			i++
		}
	}
	// If there is content after the last line ending (or empty string), record "" for it.
	if len(content) > 0 && content[len(content)-1] != '\n' && content[len(content)-1] != '\r' {
		endings = append(endings, "")
	}
	return endings
}

// reconstructMixedLineEndings re-applies sorted matchedEdits onto normalizedContent
// while preserving each untouched line's original line ending ("\r\n", "\n", or "\r")
// and applying the local region's dominant line ending to newlines inside replacements.
func reconstructMixedLineEndings(normalizedContent string, lineEndings []string, defaultEnding string, matched []matchedEdit) string {
	var b strings.Builder
	b.Grow(len(normalizedContent) + len(lineEndings))

	curLine := 0
	writeOriginalSpan := func(start, end int) {
		for i := start; i < end; i++ {
			if normalizedContent[i] == '\n' {
				if curLine < len(lineEndings) && lineEndings[curLine] != "" {
					b.WriteString(lineEndings[curLine])
				} else {
					b.WriteByte('\n')
				}
				curLine++
			} else {
				b.WriteByte(normalizedContent[i])
			}
		}
	}

	pos := 0
	for _, m := range matched {
		if m.matchIndex > pos {
			writeOriginalSpan(pos, m.matchIndex)
		}
		matchEnd := m.matchIndex + m.matchLen
		spanNewlines := strings.Count(normalizedContent[m.matchIndex:matchEnd], "\n")
		regionEnding := ""
		for k := curLine; k <= curLine+spanNewlines && k < len(lineEndings); k++ {
			if lineEndings[k] != "" {
				regionEnding = lineEndings[k]
				break
			}
		}
		if regionEnding == "" {
			regionEnding = defaultEnding
		}
		b.WriteString(restoreLineEndings(m.newText, regionEnding))
		curLine += spanNewlines
		pos = matchEnd
	}
	if pos < len(normalizedContent) {
		writeOriginalSpan(pos, len(normalizedContent))
	}
	return b.String()
}

// detectLineEnding detects the file ending: the first occurrence wins.
func detectLineEnding(content string) string {
	crlfIdx := strings.Index(content, "\r\n")
	lfIdx := strings.Index(content, "\n")
	if lfIdx == -1 {
		return "\n"
	}
	if crlfIdx == -1 {
		return "\n"
	}
	if crlfIdx < lfIdx {
		return "\r\n"
	}
	return "\n"
}

// normalizeForFuzzyMatch prepares text for fuzzy search: strip trailing
// whitespace per line, normalize smart quotes to ASCII, Unicode dashes/hyphens
// to ASCII hyphen, and special Unicode spaces to regular space. (NFKC-style
// normalization; the explicit replacements below cover the practical cases.)
func normalizeForFuzzyMatch(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRightFunc(line, unicode.IsSpace)
	}
	text = strings.Join(lines, "\n")
	return fuzzyReplacer.Replace(text)
}

// fuzzyRune is one normalized rune together with the original byte span
// [start,end) it came from. A normalized rune may expand the original
// (a smart quote is 3 UTF-8 bytes normalizing to 1) or the original may
// expand the normalized (trailing whitespace is dropped entirely).
type fuzzyRune struct {
	r     rune
	start int
	end   int
}

// fuzzyFoldRune maps a rune to its fuzzy-normalized form (see
// fuzzyReplacer). Unmapped runes fold to themselves.
func fuzzyFoldRune(r rune) rune {
	switch r {
	case '\u2018', '\u2019', '\u201a', '\u201b':
		return '\''
	case '\u201c', '\u201d', '\u201e', '\u201f':
		return '"'
	case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212':
		return '-'
	case '\u00a0', '\u2002', '\u2003', '\u2004', '\u2005', '\u2006', '\u2007',
		'\u2008', '\u2009', '\u200a', '\u202f', '\u205f', '\u3000':
		return ' '
	}
	return r
}

// normalizeRunesForFuzzy folds text into normalized runes while keeping
// the original byte span of every rune, so a match found in normalized
// space maps back onto the exact original bytes. Per-line trailing
// whitespace is dropped (it is not part of the match).
func normalizeRunesForFuzzy(text string) []fuzzyRune {
	out := make([]fuzzyRune, 0, len(text))
	pending := make([]fuzzyRune, 0, 8) // trailing whitespace of the current line
	for i, r := range text {
		end := i + len(string(r))
		if r == '\n' {
			// Per-line trailing whitespace is dropped before the newline.
			pending = pending[:0]
			out = append(out, fuzzyRune{r: '\n', start: i, end: end})
			continue
		}
		if unicode.IsSpace(r) {
			pending = append(pending, fuzzyRune{r: fuzzyFoldRune(r), start: i, end: end})
			continue
		}
		out = append(out, pending...)
		pending = pending[:0]
		out = append(out, fuzzyRune{r: fuzzyFoldRune(r), start: i, end: end})
	}
	// Whitespace at EOF is trailing whitespace too: drop it.
	return out
}

// fuzzyRuneString renders the normalized runes (the search space).
func fuzzyRuneString(rs []fuzzyRune) string {
	var b strings.Builder
	for _, fr := range rs {
		b.WriteRune(fr.r)
	}
	return b.String()
}

var fuzzyReplacer = strings.NewReplacer(
	// Smart single quotes → '
	"‘", "'",
	"’", "'",
	"‚", "'",
	"‛", "'",
	// Smart double quotes → "
	"“", `"`,
	"”", `"`,
	"„", `"`,
	"‟", `"`,
	// Various dashes/hyphens → -
	"‐", "-",
	"‑", "-",
	"‒", "-",
	"–", "-",
	"—", "-",
	"―", "-",
	"−", "-",
	// Special spaces → regular space
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	" ", " ",
	"　", " ",
)

type fuzzyMatchResult struct {
	found     bool
	index     int
	matchLen  int
	usedFuzzy bool
}

// fuzzyFindText locates text: exact match first, then fuzzy
// match in normalized space. Fuzzy matches are mapped back onto the
// original bytes via rune spans, so index/matchLen always address the
// content passed in — never the normalized space.
func fuzzyFindText(content, oldText string) fuzzyMatchResult {
	if oldText == "" {
		return fuzzyMatchResult{found: false}
	}
	if idx := strings.Index(content, oldText); idx != -1 {
		return fuzzyMatchResult{found: true, index: idx, matchLen: len(oldText), usedFuzzy: false}
	}
	runes := normalizeRunesForFuzzy(content)
	fuzzyContent := fuzzyRuneString(runes)
	fuzzyOldText := normalizeForFuzzyMatch(oldText)
	if fuzzyOldText == "" {
		// oldText was pure whitespace (or whitespace + newline): it folds
		// to nothing and must never match an empty span at offset 0.
		return fuzzyMatchResult{found: false}
	}
	pos := strings.Index(fuzzyContent, fuzzyOldText)
	if pos == -1 {
		return fuzzyMatchResult{found: false}
	}
	// Map the normalized match back to original bytes. strings.Index
	// returns a byte offset; the span table is indexed by rune.
	runePos := utf8.RuneCountInString(fuzzyContent[:pos])
	runeLen := utf8.RuneCountInString(fuzzyOldText)
	if runePos+runeLen > len(runes) {
		return fuzzyMatchResult{found: false}
	}
	start := runes[runePos].start
	last := runes[runePos+runeLen-1]
	return fuzzyMatchResult{found: true, index: start, matchLen: last.end - start, usedFuzzy: true}
}

// countOccurrences counts non-overlapping occurrences of oldText in
// content, in the same space the match was found: exact space when the
// text matches exactly, fuzzy space otherwise. A text that exists exactly
// once is never reported as duplicated because of a fuzzy twin.
func countOccurrences(content, oldText string) int {
	if oldText == "" {
		return 0
	}
	if n := strings.Count(content, oldText); n > 0 {
		return n
	}
	fuzzyContent := normalizeForFuzzyMatch(content)
	fuzzyOldText := normalizeForFuzzyMatch(oldText)
	if fuzzyOldText == "" {
		return 0
	}
	return strings.Count(fuzzyContent, fuzzyOldText)
}

// indentTolerantFind locates oldText in content when the only differences
// are leading whitespace: every line of oldText must equal the
// corresponding content line after stripping leading whitespace. The
// match spans whole lines — from the first line's first non-space byte
// back to its line start, through the last line's end. The last line's
// trailing newline is included only when oldText itself ends with one,
// so replacements keep the file's line structure 1:1. Substring matches
// inside a line are handled by the exact/fuzzy stages; this stage only
// fires for line-aligned blocks.
func indentTolerantFind(content, oldText string) (index, length int, ok bool) {
	oldLines := splitMatchLines(oldText)
	if len(oldLines) == 0 {
		return 0, 0, false
	}
	blankOnly := true
	for _, l := range oldLines {
		if strings.TrimSpace(l) != "" {
			blankOnly = false
			break
		}
	}
	if blankOnly {
		return 0, 0, false
	}
	wantTrailingNL := strings.HasSuffix(oldText, "\n")
	contentLines := splitLinesWithEndings(content)
	for i := 0; i+len(oldLines) <= len(contentLines); i++ {
		match := true
		for j := range oldLines {
			fileLine := strings.TrimSuffix(contentLines[i+j], "\n")
			if !indentTolerantLineEquals(fileLine, oldLines[j]) {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		start := 0
		for k := 0; k < i; k++ {
			start += len(contentLines[k])
		}
		end := start
		for k := i; k < i+len(oldLines); k++ {
			end += len(contentLines[k])
		}
		// Keep the last line's trailing newline in the span only when the
		// old text ends with one (or the file line has none, e.g. EOF).
		if end > start && content[end-1] == '\n' && !wantTrailingNL {
			end--
		}
		return start, end - start, true
	}
	return 0, 0, false
}

// countIndentTolerantOccurrences counts non-overlapping line-aligned
// matches of oldText modulo leading whitespace.
func countIndentTolerantOccurrences(content, oldText string) int {
	oldLines := splitMatchLines(oldText)
	if len(oldLines) == 0 {
		return 0
	}
	contentLines := splitLinesWithEndings(content)
	count := 0
	for i := 0; i+len(oldLines) <= len(contentLines); i++ {
		match := true
		for j := range oldLines {
			fileLine := strings.TrimSuffix(contentLines[i+j], "\n")
			if !indentTolerantLineEquals(fileLine, oldLines[j]) {
				match = false
				break
			}
		}
		if match {
			count++
			i += len(oldLines) - 1
		}
	}
	return count
}

// splitMatchLines splits text into lines for indent-tolerant matching,
// dropping the single empty element a trailing newline produces.
func splitMatchLines(text string) []string {
	lines := strings.Split(text, "\n")
	if n := len(lines); n > 1 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

func trimLeadingSpace(s string) string {
	return strings.TrimLeft(s, " \t")
}

// indentTolerantLineEquals compares a file line and an old_text line
// modulo leading whitespace AND fuzzy-normalized characters (smart
// quotes, dashes, special spaces, trailing whitespace), so an edit that
// needs both tolerance levels still lands.
func indentTolerantLineEquals(fileLine, oldLine string) bool {
	return normalizeForFuzzyMatch(trimLeadingSpace(fileLine)) ==
		normalizeForFuzzyMatch(trimLeadingSpace(oldLine))
}

// transferIndent re-indents newText to the matched file region: each new
// line keeps its indentation relative to the corresponding old line,
// shifted by the file-vs-old indentation difference, so an edit written
// against re-indented text lands with the file's own indentation.
func transferIndent(fileRegion, oldText, newText string) string {
	oldLines := splitMatchLines(oldText)
	fileLines := splitMatchLines(fileRegion)
	trailingNL := strings.HasSuffix(newText, "\n")
	newLines := splitMatchLines(newText)
	if len(oldLines) == 0 || len(fileLines) == 0 {
		return newText
	}
	for j, line := range newLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		ref := j
		if ref >= len(oldLines) {
			ref = len(oldLines) - 1
		}
		if ref >= len(fileLines) {
			ref = len(fileLines) - 1
		}
		ni, oi, fi := leadingSpace(line), leadingSpace(oldLines[ref]), leadingSpace(fileLines[ref])
		newLines[j] = shiftLineIndent(ni, oi, fi) + line[len(ni):]
	}
	out := strings.Join(newLines, "\n")
	if trailingNL {
		out += "\n"
	}
	return out
}

// shiftLineIndent maps a new line's indent onto the file's indentation:
// the indent beyond the old line's indent is kept after the file's indent;
// a dedented new line drops the same number of indent characters from the
// file's indent (clamped). Divergent indent styles fall back to the new
// line's own indent.
func shiftLineIndent(ni, oi, fi string) string {
	switch {
	case ni == oi:
		return fi
	case strings.HasPrefix(ni, oi): // deeper: keep the extra indent
		return fi + ni[len(oi):]
	case strings.HasPrefix(oi, ni): // shallower: drop the difference
		drop := len(oi) - len(ni)
		if drop >= len(fi) {
			return ni
		}
		return fi[:len(fi)-drop]
	default: // tabs vs spaces style mismatch: keep the new indent
		return ni
	}
}

func leadingSpace(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' {
			return s[:i]
		}
	}
	return s
}

func isEditTargetMatchFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "Could not find ") || strings.HasPrefix(msg, "Found ")
}

func getNotFoundError(path string, editIndex, totalEdits int) error {
	if totalEdits == 1 {
		return fmt.Errorf("Could not find the exact text in %s. The old text must match exactly including all whitespace and newlines.", path)
	}
	return fmt.Errorf("Could not find edits[%d] in %s. The old_text must match exactly including all whitespace and newlines.", editIndex, path)
}

const (
	postEditContextLines = 4
	postEditMaxLines     = 60
	postEditMaxBytes     = 4096
	notFoundMaxLines     = 12
)

// buildPostEditSnippet builds a compact numbered verification view (±4 lines
// around each edited region in the new file) so the model immediately sees the
// resulting lines without spending a follow-up read turn.
func buildPostEditSnippet(origNormalized, newContent string, matched []matchedEdit) string {
	if len(matched) == 0 {
		return ""
	}
	newLines := splitLinesForCounting(newContent)
	if len(newLines) == 0 {
		return ""
	}
	type lineWindow struct {
		start int // 1-based inclusive
		end   int // 1-based inclusive
	}
	windows := make([]lineWindow, 0, len(matched))
	lineDelta := 0
	for _, m := range matched {
		origStartLine := 1 + strings.Count(origNormalized[:m.matchIndex], "\n")
		oldNL := strings.Count(origNormalized[m.matchIndex:m.matchIndex+m.matchLen], "\n")
		newNL := strings.Count(m.newText, "\n")

		newStart := origStartLine + lineDelta
		newEnd := newStart + newNL
		// If newText ended with a newline right before an existing line, avoid
		// extending past the replaced content unless the line itself was added.
		if strings.HasSuffix(m.newText, "\n") && newEnd > newStart {
			newEnd--
		}
		lineDelta += newNL - oldNL

		ws := max(1, newStart-postEditContextLines)
		we := min(len(newLines), newEnd+postEditContextLines)
		if ws > we {
			ws = max(1, min(len(newLines), newStart))
			we = ws
		}
		if len(windows) > 0 && ws <= windows[len(windows)-1].end+1 {
			if we > windows[len(windows)-1].end {
				windows[len(windows)-1].end = we
			}
		} else {
			windows = append(windows, lineWindow{start: ws, end: we})
		}
	}

	var sb strings.Builder
	linesEmitted := 0
	truncated := false
	for wi, w := range windows {
		if wi > 0 {
			sb.WriteString("...\n")
		}
		for ln := w.start; ln <= w.end; ln++ {
			lineStr := fmt.Sprintf("%d: %s\n", ln, clipSnippetLine(newLines[ln-1], 200))
			if linesEmitted >= postEditMaxLines || (linesEmitted > 0 && sb.Len()+len(lineStr) > postEditMaxBytes) {
				truncated = true
				break
			}
			sb.WriteString(lineStr)
			linesEmitted++
		}
		if truncated {
			break
		}
	}
	if truncated {
		fmt.Fprintf(&sb, "... [snippet truncated; %d edited region%s]\n", len(windows), pluralS(len(windows)))
	}
	return strings.TrimRight(sb.String(), "\n")
}

func clipSnippetLine(s string, maxBytes int) string {
	s = strings.TrimRight(s, "\r")
	if len(s) <= maxBytes {
		return s
	}
	return snapUTF8Prefix(s, maxBytes) + "…"
}

var (
	reQjsSyntaxLine = regexp.MustCompile(`(?m):(\d+)(?::\d+)?\)?$`)
	reQjsSyntaxMsg  = regexp.MustCompile(`SyntaxError:\s*([^\r\n]+)`)
)

// checkEditedSyntax runs a fast (<5ms), zero-external-tool syntax check on
// edited .go, .json, and .js/.mjs files. It never blocks writing — it only
// returns a crisp warning line when a parse error is detected.
func checkEditedSyntax(path, content string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return checkGoSyntax(path, content)
	case ".json":
		return checkJSONSyntax(content)
	case ".js", ".mjs":
		return checkJSSyntax(path, content, ext == ".mjs")
	default:
		return ""
	}
}

func checkGoSyntax(path, content string) string {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, path, content, parser.AllErrors)
	if err == nil {
		return ""
	}
	var errList scanner.ErrorList
	if errors.As(err, &errList) && len(errList) > 0 {
		first := errList[0]
		if first.Pos.Line > 0 {
			return fmt.Sprintf("[Syntax warning: line %d: %s]", first.Pos.Line, first.Msg)
		}
		return fmt.Sprintf("[Syntax warning: %s]", first.Msg)
	}
	return fmt.Sprintf("[Syntax warning: %s]", err.Error())
}

func checkJSONSyntax(content string) string {
	b := []byte(content)
	if json.Valid(b) {
		return ""
	}
	var v any
	err := json.Unmarshal(b, &v)
	if err == nil {
		return ""
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		off := int(se.Offset)
		if off < 0 {
			off = 0
		}
		if off > len(content) {
			off = len(content)
		}
		line := 1 + strings.Count(content[:off], "\n")
		return fmt.Sprintf("[Syntax warning: line %d: %s]", line, se.Error())
	}
	return fmt.Sprintf("[Syntax warning: %s]", err.Error())
}

var errSyntaxCheckStop = errors.New("__syntax_check_stop__")

func checkJSSyntax(path, content string, isMJS bool) string {
	if len(content) == 0 || len(content) > 512*1024 {
		return ""
	}
	// Neutralize leading hashbang without shifting line numbers.
	src := content
	if strings.HasPrefix(src, "#!") {
		src = "//" + src[2:]
	}
	// Appending an import statement at the end forces QuickJS to compile the
	// entire module syntax FIRST (preserving exact 1-based line numbers) and
	// then invoke Resolve BEFORE executing a single instruction.
	probe := src + "\n;import \"skill:__syntax_check_stop__\";\n"
	resolveCalled := false
	_, err := qjs.EvalModule(qjs.Module{
		Name:    filepath.Base(path),
		Source:  []byte(probe),
		Timeout: 200 * time.Millisecond,
		Resolve: func(string) ([]byte, error) {
			resolveCalled = true
			return nil, errSyntaxCheckStop
		},
	})
	if resolveCalled || err == nil || errors.Is(err, errSyntaxCheckStop) || errors.Is(err, qjs.ErrTimeout) {
		return ""
	}
	msg := err.Error()
	// If QuickJS finished syntax parsing and moved on to resolving user imports,
	// qjs.EvalModule rejects non-`skill:` specifiers via checkSpecifier. Those
	// link-time errors mean the JS syntax itself compiled cleanly!
	if strings.Contains(msg, "skills import other skills as") ||
		strings.Contains(msg, "must be a module name, not a path") ||
		strings.Contains(msg, "no module name") {
		return ""
	}
	// Classic CommonJS / non-strict .js files may contain top-level `return`,
	// `with`, or legacy octal literals disallowed in ES modules; do not false-warn.
	if !isMJS && (strings.Contains(msg, "return not in a function") ||
		strings.Contains(msg, "with statements are not allowed") ||
		strings.Contains(msg, "octal")) {
		return ""
	}
	detail := ""
	if m := reQjsSyntaxMsg.FindStringSubmatch(msg); len(m) == 2 {
		detail = strings.TrimSpace(m[1])
	}
	lineNum := 0
	for _, rawLn := range strings.Split(msg, "\n") {
		ln := strings.TrimSpace(rawLn)
		if ln == "" {
			continue
		}
		if detail == "" && !strings.HasPrefix(ln, "at ") {
			detail = strings.TrimPrefix(ln, "SyntaxError:")
			detail = strings.TrimSpace(detail)
		}
		if lineNum == 0 {
			if m := reQjsSyntaxLine.FindStringSubmatch(ln); len(m) == 2 {
				if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > 0 {
					lineNum = n
				}
			}
		}
	}
	if detail == "" {
		detail = strings.TrimSpace(msg)
	}
	// Clamp line number if it pointed at our synthetic trailing import line.
	totalOrig := 1 + strings.Count(content, "\n")
	if lineNum > totalOrig {
		lineNum = totalOrig
	}
	if lineNum > 0 {
		return fmt.Sprintf("[Syntax warning: line %d: %s]", lineNum, detail)
	}
	return fmt.Sprintf("[Syntax warning: %s]", detail)
}

// notFoundHint appends a nearest-match diagnosis to a not-found error:
// 1. First checks whether new_text is ALREADY present in the file (already-applied hint).
// 2. Otherwise reports how many of old_text's lines exist in the file and returns
//    up to 12 numbered closest lines around the best fuzzy/LCS match so the model
//    can copy the real bytes in 1 turn instead of re-reading the file.
func notFoundHint(content, oldText, newText string) string {
	if strings.TrimSpace(oldText) == "" || content == "" {
		return ""
	}
	fileLines := strings.Split(content, "\n")
	if len(fileLines) > 0 && fileLines[len(fileLines)-1] == "" && strings.HasSuffix(content, "\n") {
		fileLines = fileLines[:len(fileLines)-1]
	}

	// 1. Check if new_text is already applied in the file.
	if trimmedNew := strings.TrimSpace(newText); trimmedNew != "" && normalizeForFuzzyMatch(newText) != normalizeForFuzzyMatch(oldText) {
		alreadyIdx := -1
		if m := fuzzyFindText(content, newText); m.found {
			alreadyIdx = m.index
		} else if idx, _, ok := indentTolerantFind(content, newText); ok {
			alreadyIdx = idx
		}
		if alreadyIdx >= 0 {
			lineNum := 1 + strings.Count(content[:alreadyIdx], "\n")
			window := renderNumberedWindow(fileLines, lineNum-1, notFoundMaxLines)
			return fmt.Sprintf(" Note: new_text is already present in the file at line %d (this edit may already be applied):\n%s", lineNum, window)
		}
	}

	lines := strings.Split(strings.Trim(normalizeToLF(oldText), "\n"), "\n")
	var nonEmpty []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			nonEmpty = append(nonEmpty, l)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	present := 0
	for _, l := range nonEmpty {
		if strings.Contains(content, l) {
			present++
		}
	}
	hint := fmt.Sprintf(" Only %d of its %d lines exist in the file", present, len(nonEmpty))
	if present == 0 {
		hint = " None of its lines exist in the file"
	}
	if bestIdx := closestMatchLineIndex(fileLines, nonEmpty); bestIdx >= 0 {
		window := renderNumberedWindow(fileLines, bestIdx, notFoundMaxLines)
		hint += fmt.Sprintf("; the closest text is at line %d:\n%s", bestIdx+1, window)
	}
	return hint + "\nRe-read the file or copy the exact text above to retry."
}

// closestMatchLineIndex returns the 0-based file line index with the strongest
// fuzzy/LCS match against queryLines (scoring multi-line windows when queryLines
// has multiple lines). Returns -1 if no reasonable match exists.
func closestMatchLineIndex(fileLines, queryLines []string) int {
	if len(fileLines) == 0 || len(queryLines) == 0 {
		return -1
	}
	normQuery := make([]string, len(queryLines))
	for i, ql := range queryLines {
		normQuery[i] = strings.TrimSpace(normalizeForFuzzyMatch(ql))
	}
	bestScore, bestLine := 0, -1
	for i, fl := range fileLines {
		nfl := strings.TrimSpace(normalizeForFuzzyMatch(fl))
		if len(nfl) < 3 {
			continue
		}
		for qi, nql := range normQuery {
			if len(nql) < 3 {
				continue
			}
			s := lcsLength(nfl, nql)
			if s < 3 {
				continue
			}
			// Bonus when neighboring lines in the file also match subsequent query lines.
			score := s
			if len(normQuery) > 1 && qi == 0 {
				limit := min(len(normQuery), 4)
				for k := 1; k < limit && i+k < len(fileLines); k++ {
					nk := strings.TrimSpace(normalizeForFuzzyMatch(fileLines[i+k]))
					if len(nk) >= 3 && len(normQuery[k]) >= 3 {
						score += lcsLength(nk, normQuery[k]) / 2
					}
				}
			}
			if score > bestScore {
				bestScore, bestLine = score, i
			}
		}
	}
	if bestLine < 0 || bestScore < 3 {
		return -1
	}
	return bestLine
}

func renderNumberedWindow(fileLines []string, centerIdx, maxLines int) string {
	if len(fileLines) == 0 || maxLines <= 0 {
		return ""
	}
	if centerIdx < 0 {
		centerIdx = 0
	}
	if centerIdx >= len(fileLines) {
		centerIdx = len(fileLines) - 1
	}
	start := max(0, centerIdx-4)
	end := min(len(fileLines), start+maxLines)
	if end-start < maxLines && start > 0 {
		start = max(0, end-maxLines)
	}
	var sb strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&sb, "%d: %s\n", i+1, clipSnippetLine(fileLines[i], 160))
	}
	return strings.TrimRight(sb.String(), "\n")
}

// lcsLength returns the length of the longest common substring of a and
// b (rolling DP; inputs are single lines so this stays cheap).
func lcsLength(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 || len(br) == 0 {
		return 0
	}
	prev := make([]int, len(br)+1)
	best := 0
	for i := 1; i <= len(ar); i++ {
		cur := make([]int, len(br)+1)
		for j := 1; j <= len(br); j++ {
			if ar[i-1] == br[j-1] {
				cur[j] = prev[j-1] + 1
				if cur[j] > best {
					best = cur[j]
				}
			}
		}
		prev = cur
	}
	return best
}

func getDuplicateError(path string, editIndex, totalEdits, occurrences int) error {
	if totalEdits == 1 {
		return fmt.Errorf("Found %d occurrences of the text in %s. The text must be unique. Please provide more context to make it unique.", occurrences, path)
	}
	return fmt.Errorf("Found %d occurrences of edits[%d] in %s. Each old_text must be unique. Please provide more context to make it unique.", occurrences, editIndex, path)
}

func getEmptyOldTextError(path string, editIndex, totalEdits int) error {
	if totalEdits == 1 {
		return fmt.Errorf("old_text must not be empty in %s.", path)
	}
	return fmt.Errorf("edits[%d].old_text must not be empty in %s.", editIndex, path)
}

func getNoChangeError(path string, totalEdits int) error {
	if totalEdits == 1 {
		return fmt.Errorf("No changes made to %s. The replacement produced identical content. This might indicate an issue with special characters or the text not existing as expected.", path)
	}
	return fmt.Errorf("No changes made to %s. The replacements produced identical content.", path)
}

type matchedEdit struct {
	editIndex  int
	matchIndex int
	matchLen   int
	newText    string
}

type textReplacement struct {
	matchIndex int
	matchLen   int
	newText    string
}

// applyEditsToNormalizedContent applies every edit: all
// edits are matched against the same original content; replacements are then
// applied in reverse order so offsets stay stable. Fuzzy matches are mapped
// back onto the original bytes (see normalizeRunesForFuzzy), so replacements
// only ever touch the exact bytes the edit targeted — characters outside the
// matched span keep their original form.
func applyEditsToNormalizedContent(normalizedContent string, edits []textEdit, path string) (string, string, error) {
	base, updated, _, err := applyEditsWithMatches(normalizedContent, edits, path)
	return base, updated, err
}

func applyEditsWithMatches(normalizedContent string, edits []textEdit, path string) (string, string, []matchedEdit, error) {
	normalizedEdits := make([]textEdit, len(edits))
	for i, e := range edits {
		normalizedEdits[i] = textEdit{
			OldText: normalizeToLF(e.OldText),
			NewText: normalizeToLF(e.NewText),
		}
	}

	for i, e := range normalizedEdits {
		if len(e.OldText) == 0 {
			return "", "", nil, getEmptyOldTextError(path, i, len(normalizedEdits))
		}
	}

	var matchedEdits []matchedEdit
	for i, e := range normalizedEdits {
		matchResult := fuzzyFindText(normalizedContent, e.OldText)
		if !matchResult.found {
			// Indentation-tolerant fallback: a line-aligned block that
			// matches modulo leading whitespace is accepted and
			// re-indented to the file's own whitespace.
			if idx, ln, ok := indentTolerantFind(normalizedContent, e.OldText); ok {
				if n := countIndentTolerantOccurrences(normalizedContent, e.OldText); n > 1 {
					return "", "", nil, getDuplicateError(path, i, len(normalizedEdits), n)
				}
				matchedEdits = append(matchedEdits, matchedEdit{
					editIndex:  i,
					matchIndex: idx,
					matchLen:   ln,
					newText:    transferIndent(normalizedContent[idx:idx+ln], e.OldText, e.NewText),
				})
				continue
			}
			hint := notFoundHint(normalizedContent, e.OldText, e.NewText)
			return "", "", nil, fmt.Errorf("%s%s", getNotFoundError(path, i, len(normalizedEdits)), hint)
		}
		occurrences := countOccurrences(normalizedContent, e.OldText)
		if occurrences > 1 {
			return "", "", nil, getDuplicateError(path, i, len(normalizedEdits), occurrences)
		}
		matchedEdits = append(matchedEdits, matchedEdit{
			editIndex:  i,
			matchIndex: matchResult.index,
			matchLen:   matchResult.matchLen,
			newText:    e.NewText,
		})
	}

	sort.SliceStable(matchedEdits, func(x, y int) bool {
		return matchedEdits[x].matchIndex < matchedEdits[y].matchIndex
	})
	for i := 1; i < len(matchedEdits); i++ {
		previous := matchedEdits[i-1]
		current := matchedEdits[i]
		if previous.matchIndex+previous.matchLen > current.matchIndex {
			return "", "", nil, fmt.Errorf(
				"edits[%d] and edits[%d] overlap in %s. Merge them into one edit or target disjoint regions.",
				previous.editIndex, current.editIndex, path)
		}
	}

	baseContent := normalizedContent
	newContent := applyReplacements(normalizedContent, toReplacements(matchedEdits), 0)

	if baseContent == newContent {
		return "", "", nil, getNoChangeError(path, len(normalizedEdits))
	}
	return baseContent, newContent, matchedEdits, nil
}

func toReplacements(matched []matchedEdit) []textReplacement {
	out := make([]textReplacement, len(matched))
	for i, m := range matched {
		out[i] = textReplacement{matchIndex: m.matchIndex, matchLen: m.matchLen, newText: m.newText}
	}
	return out
}

func applyReplacements(content string, replacements []textReplacement, offset int) string {
	result := content
	for i := len(replacements) - 1; i >= 0; i-- {
		r := replacements[i]
		matchIndex := r.matchIndex - offset
		result = result[:matchIndex] + r.newText + result[matchIndex+r.matchLen:]
	}
	return result
}

// splitLinesWithEndings splits content into lines that keep their trailing
// newline (each line keeps its trailing newline).
func splitLinesWithEndings(content string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			lines = append(lines, content[start:i+1])
			start = i + 1
		}
	}
	if start < len(content) {
		lines = append(lines, content[start:])
	}
	return lines
}

// diffContextLines is the number of unchanged lines kept on each
// side of an edit when rendering the diff. 3 is the git-diff
// default and balances readability with transcript size.
const diffContextLines = 3

// DiffText is shared by edit results and the host's pending-change review.
func DiffText(a, b string) string { return unifiedDiff("", a, b) }

func unifiedDiff(name, a, b string) string {
	if a == b {
		return ""
	}
	aLines := strings.Split(a, "\n")
	bLines := strings.Split(b, "\n")
	ops := diffLines(aLines, bLines)

	// Mark ops that sit within diffContextLines of any +/- op.
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.kind == '+' || op.kind == '-' {
			keep[i] = true
			for d := 1; d <= diffContextLines; d++ {
				if i-d >= 0 {
					keep[i-d] = true
				}
				if i+d < len(ops) {
					keep[i+d] = true
				}
			}
		}
	}

	var sb strings.Builder
	prevKept := false
	anyOutput := false
	for i, op := range ops {
		if !keep[i] {
			if prevKept {
				sb.WriteString("...\n")
				prevKept = false
			}
			continue
		}
		if !prevKept && anyOutput {
			sb.WriteString("...\n")
		}
		switch op.kind {
		case ' ':
			fmt.Fprintf(&sb, " %s\n", op.line)
		case '-':
			fmt.Fprintf(&sb, "-%s\n", op.line)
		case '+':
			fmt.Fprintf(&sb, "+%s\n", op.line)
		}
		prevKept = true
		anyOutput = true
	}
	_ = name // header dropped; kept in signature for call-site stability
	return sb.String()
}

// DiffTextNumbered returns a context diff with 1-indexed line numbers (<number>:)
// for the frontend display.
func DiffTextNumbered(a, b string) string { return unifiedDiffNumbered("", a, b) }

func unifiedDiffNumbered(name, a, b string) string {
	if a == b {
		return ""
	}
	aLines := strings.Split(a, "\n")
	bLines := strings.Split(b, "\n")
	ops := diffLines(aLines, bLines)

	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.kind == '+' || op.kind == '-' {
			keep[i] = true
			for d := 1; d <= diffContextLines; d++ {
				if i-d >= 0 {
					keep[i-d] = true
				}
				if i+d < len(ops) {
					keep[i+d] = true
				}
			}
		}
	}

	var sb strings.Builder
	prevKept := false
	anyOutput := false
	lineA := 0
	lineB := 0
	for i, op := range ops {
		switch op.kind {
		case ' ':
			lineA++
			lineB++
		case '-':
			lineA++
		case '+':
			lineB++
		}
		if !keep[i] {
			if prevKept {
				sb.WriteString("...\n")
				prevKept = false
			}
			continue
		}
		if !prevKept && anyOutput {
			sb.WriteString("...\n")
		}
		switch op.kind {
		case ' ':
			fmt.Fprintf(&sb, "%d: %s\n", lineA, op.line)
		case '-':
			fmt.Fprintf(&sb, "%d:-%s\n", lineA, op.line)
		case '+':
			fmt.Fprintf(&sb, "%d:+%s\n", lineB, op.line)
		}
		prevKept = true
		anyOutput = true
	}
	_ = name
	return sb.String()
}

type diffOp struct {
	kind byte
	line string
}

func diffLines(a, b []string) []diffOp {
	// LCS table.
	m, n := len(a), len(b)
	// Bound memory for large rewrites. Retain common ends and display the
	// changed middle as a replacement when a full LCS would be too expensive.
	if int64(m)*int64(n) > 2_000_000 {
		prefix, suffix := 0, 0
		for prefix < m && prefix < n && a[prefix] == b[prefix] {
			prefix++
		}
		for suffix < m-prefix && suffix < n-prefix && a[m-1-suffix] == b[n-1-suffix] {
			suffix++
		}
		ops := make([]diffOp, 0, m+n)
		for _, line := range a[:prefix] {
			ops = append(ops, diffOp{' ', line})
		}
		for _, line := range a[prefix : m-suffix] {
			ops = append(ops, diffOp{'-', line})
		}
		for _, line := range b[prefix : n-suffix] {
			ops = append(ops, diffOp{'+', line})
		}
		for _, line := range a[m-suffix:] {
			ops = append(ops, diffOp{' ', line})
		}
		return ops
	}
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := 0; i < m; i++ {
		for j := 0; j < n; j++ {
			if a[i] == b[j] {
				dp[i+1][j+1] = dp[i][j] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i+1][j+1] = dp[i+1][j]
			} else {
				dp[i+1][j+1] = dp[i][j+1]
			}
		}
	}
	// Backtrack.
	var ops []diffOp
	i, j := m, n
	for i > 0 && j > 0 {
		if a[i-1] == b[j-1] {
			ops = append(ops, diffOp{' ', a[i-1]})
			i--
			j--
		} else if dp[i][j-1] >= dp[i-1][j] {
			ops = append(ops, diffOp{'+', b[j-1]})
			j--
		} else {
			ops = append(ops, diffOp{'-', a[i-1]})
			i--
		}
	}
	for i > 0 {
		ops = append(ops, diffOp{'-', a[i-1]})
		i--
	}
	for j > 0 {
		ops = append(ops, diffOp{'+', b[j-1]})
		j--
	}
	for i, j := 0, len(ops)-1; i < j; i, j = i+1, j-1 {
		ops[i], ops[j] = ops[j], ops[i]
	}
	return ops
}
