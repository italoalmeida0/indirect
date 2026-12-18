package core

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

var (
	// ErrRepetitionLoop is returned when the model enters an infinite repetitive loop in text or thinking.
	ErrRepetitionLoop = errors.New("repetition loop detected in model output")
)

const (
	maxRollingWindow         = 4096
	maxParaphraseWindow      = 16384
	minUnitLength            = 15
	maxUnitLength            = 1024
	shortUnitMax             = 60
	shortMinRepeats          = 4
	shortMinChars            = 120
	longMinRepeats           = 3
	longMinChars             = 180
	strideCheckChars         = 64
	paraphraseStrideChars    = 192
	minLineRepeatLen         = 20
	minLineRepeats           = 4
	paraphraseMinWords       = 10
	paraphraseMinChars       = 60
	paraphraseTrigramJaccard = 0.80
	paraphraseSSOverlap      = 0.55
	paraphraseMinBigramGate  = 0.25
	paraphraseWarnPairs      = 2
	paraphraseBreakPairs     = 4
	paraphraseStrongBreak    = 3
)

// LoopGuard tracks streamed content in a rolling window and detects repetition loops.
type LoopGuard struct {
	textTail             string
	reasoningTail        string
	reasoningParaBuf     string
	textSinceScan        int
	reasSinceScan        int
	reasParaSinceScan    int
	paraphraseWarned     bool
	paraphraseWarnDetail string
	active               bool
}

// NewLoopGuard creates a new LoopGuard.
func NewLoopGuard() *LoopGuard {
	return &LoopGuard{
		active: true,
	}
}

// ParaphraseWarning reports whether a moderate paraphrase reasoning loop was
// observed without breaking the stream, allowing the agent loop to inject a
// gentle non-blocking reminder after the step.
func (g *LoopGuard) ParaphraseWarning() (bool, string) {
	if g == nil || !g.paraphraseWarned {
		return false, ""
	}
	return true, g.paraphraseWarnDetail
}

// FeedText feeds text delta and returns true if a repetition loop is detected.
func (g *LoopGuard) FeedText(delta string) (bool, string) {
	if !g.active || delta == "" {
		return false, ""
	}
	g.textTail += delta
	if len(g.textTail) > maxRollingWindow {
		g.textTail = g.textTail[len(g.textTail)-maxRollingWindow:]
	}
	g.textSinceScan += len(delta)
	if g.textSinceScan >= strideCheckChars || strings.Contains(delta, "\n") {
		g.textSinceScan = 0
		if detected, detail := detectLoopInTail(g.textTail); detected {
			return true, "text: " + detail
		}
	}
	return false, ""
}

// FeedReasoning feeds reasoning delta and returns true if a severe repetition
// or circular paraphrase loop is detected. Moderate paraphrase loops set
// ParaphraseWarning() without breaking the stream.
func (g *LoopGuard) FeedReasoning(delta string) (bool, string) {
	if !g.active || delta == "" {
		return false, ""
	}
	g.reasoningTail += delta
	if len(g.reasoningTail) > maxRollingWindow {
		g.reasoningTail = g.reasoningTail[len(g.reasoningTail)-maxRollingWindow:]
	}
	g.reasoningParaBuf += delta
	if len(g.reasoningParaBuf) > maxParaphraseWindow {
		g.reasoningParaBuf = g.reasoningParaBuf[len(g.reasoningParaBuf)-maxParaphraseWindow:]
	}
	g.reasSinceScan += len(delta)
	if g.reasSinceScan >= strideCheckChars || strings.Contains(delta, "\n") {
		g.reasSinceScan = 0
		if detected, detail := detectLoopInTail(g.reasoningTail); detected {
			return true, "reasoning: " + detail
		}
	}
	g.reasParaSinceScan += len(delta)
	if g.reasParaSinceScan >= paraphraseStrideChars || strings.Contains(delta, "\n\n") {
		g.reasParaSinceScan = 0
		severity, detail := detectParaphraseLoop(g.reasoningParaBuf)
		if severity >= 2 {
			g.paraphraseWarned = true
			g.paraphraseWarnDetail = detail
			return true, "reasoning: " + detail
		}
		if severity == 1 && !g.paraphraseWarned {
			g.paraphraseWarned = true
			g.paraphraseWarnDetail = detail
		}
	}
	return false, ""
}

func detectLoopInTail(tail string) (bool, string) {
	// 1. Line repetition check (e.g. repeated identical log line or instruction)
	lines := strings.Split(tail, "\n")
	if len(lines) >= minLineRepeats {
		lastLine := strings.TrimSpace(lines[len(lines)-1])
		if lastLine == "" && len(lines) >= minLineRepeats+1 {
			lastLine = strings.TrimSpace(lines[len(lines)-2])
		}
		if len(lastLine) >= minLineRepeatLen && hasLetters(lastLine) && !isTrivialFill(lastLine) {
			repeats := 0
			for i := len(lines) - 1; i >= 0; i-- {
				cur := strings.TrimSpace(lines[i])
				if cur == "" {
					continue
				}
				if cur == lastLine {
					repeats++
					if repeats >= minLineRepeats {
						return true, "repeated line (" + truncateSample(lastLine, 40) + ")"
					}
				} else {
					break
				}
			}
		}
	}

	// 2. Exact suffix cycle check
	n := len(tail)
	if n < minUnitLength*longMinRepeats {
		return false, ""
	}

	for l := minUnitLength; l <= maxUnitLength && l*longMinRepeats <= n; l++ {
		unit := tail[n-l : n]
		if isTrivialFill(unit) || !hasLetters(unit) {
			continue
		}

		repeats := 1
		requiredRepeats := longMinRepeats
		minTotalChars := longMinChars
		if l <= shortUnitMax {
			requiredRepeats = shortMinRepeats
			minTotalChars = shortMinChars
		}

		pos := n - l
		for pos-l >= 0 && tail[pos-l:pos] == unit {
			repeats++
			pos -= l
			if repeats >= requiredRepeats && (repeats*l) >= minTotalChars {
				return true, fmt.Sprintf("exact cycle of length %d (%s)", l, truncateSample(unit, 40))
			}
		}
	}

	return false, ""
}

func isTrivialFill(s string) bool {
	seen := make(map[rune]bool)
	hasLetter := false
	for _, r := range s {
		seen[r] = true
		if unicode.IsLetter(r) {
			hasLetter = true
		}
	}
	if len(seen) <= 3 || !hasLetter {
		return true
	}
	trimmed := strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsDigit(r) || r == '|' || r == '-' || r == '='
	})
	return len(trimmed) == 0
}

func hasLetters(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func truncateSample(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", "\\n")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

type reasoningSeg struct {
	raw          string
	trigrams     map[string]struct{}
	bigrams      map[string]struct{}
	contentWords map[string]struct{}
}

// reasoningStopWords excludes high-frequency function words from
// Szymkiewicz-Simpson content-word overlap so ordinary prose scaffolding
// never triggers false positives.
var reasoningStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "this": true,
	"with": true, "from": true, "are": true, "was": true, "were": true,
	"not": true, "but": true, "have": true, "has": true, "had": true,
	"can": true, "will": true, "would": true, "should": true, "could": true,
	"may": true, "might": true, "must": true, "need": true, "let": true,
	"just": true, "also": true, "then": true, "than": true, "now": true,
	"here": true, "there": true, "what": true, "when": true, "where": true,
	"which": true, "who": true, "how": true, "why": true, "about": true,
	"into": true, "onto": true, "more": true, "some": true, "only": true,
	"very": true, "its": true, "our": true, "your": true, "their": true,
	"they": true, "them": true, "been": true, "being": true, "does": true,
	"did": true, "doing": true, "done": true, "still": true, "already": true,
	"actually": true, "wait": true, "okay": true, "well": true, "make": true,
	"sure": true, "look": true, "see": true, "check": true, "use": true,
	"using": true, "used": true,
}

// detectParaphraseLoop scans trailing reasoning segments for circular
// paraphrasing using word-trigram Jaccard (>= 0.80) and Szymkiewicz-Simpson
// content-word overlap (>= 0.55).
// Returns severity: 0 = none, 1 = gentle warning, 2 = severe (break stream).
func detectParaphraseLoop(buf string) (int, string) {
	segs := splitReasoningSegments(buf)
	if len(segs) < 3 {
		return 0, ""
	}
	if len(segs) > 10 {
		segs = segs[len(segs)-10:]
	}

	parsed := make([]reasoningSeg, 0, len(segs))
	for _, raw := range segs {
		words := extractNormalizedWords(raw)
		if len(words) < paraphraseMinWords || len(raw) < paraphraseMinChars {
			continue
		}
		if isTrivialFill(raw) {
			continue
		}
		parsed = append(parsed, buildReasoningSeg(raw, words))
	}
	if len(parsed) < 3 {
		return 0, ""
	}

	// Evaluate consecutive (period-1) and alternating (period-2) circularity
	// ending at the most recent segment.
	bestStrong := 0
	bestPara := 0
	var lastTriJ, lastSS float64
	for _, period := range []int{1, 2} {
		strongStreak := 0
		paraStreak := 0
		for i := len(parsed) - 1; i-period >= 0; i-- {
			a, b := parsed[i-period], parsed[i]
			triJ := setJaccard(a.trigrams, b.trigrams)
			ss := szymkiewiczSimpson(a.contentWords, b.contentWords)
			biJ := setJaccard(a.bigrams, b.bigrams)

			isStrong := len(a.trigrams) >= 6 && len(b.trigrams) >= 6 && triJ >= paraphraseTrigramJaccard
			isPara := isStrong || (len(a.contentWords) >= 5 && len(b.contentWords) >= 5 &&
				ss >= paraphraseSSOverlap &&
				(biJ >= paraphraseMinBigramGate || triJ >= 0.15 || ss >= 0.75))

			if isPara {
				paraStreak++
				if isStrong {
					strongStreak++
				} else {
					strongStreak = 0
				}
				if i == len(parsed)-1 {
					lastTriJ = triJ
					lastSS = ss
				}
			} else {
				break
			}
		}
		if strongStreak > bestStrong {
			bestStrong = strongStreak
		}
		if paraStreak > bestPara {
			bestPara = paraStreak
		}
	}

	if bestStrong >= paraphraseStrongBreak || bestPara >= paraphraseBreakPairs {
		return 2, fmt.Sprintf("paraphrase loop (streak=%d, trigram_jaccard=%.2f, content_overlap=%.2f: %s)",
			bestPara, lastTriJ, lastSS, truncateSample(parsed[len(parsed)-1].raw, 40))
	}
	if bestStrong >= paraphraseWarnPairs || bestPara >= paraphraseWarnPairs {
		return 1, fmt.Sprintf("circular reasoning detected (streak=%d, trigram_jaccard=%.2f, content_overlap=%.2f)",
			bestPara, lastTriJ, lastSS)
	}
	return 0, ""
}

func splitReasoningSegments(buf string) []string {
	norm := strings.ReplaceAll(buf, "\r\n", "\n")
	rawParts := strings.Split(norm, "\n\n")
	var paras []string
	for _, p := range rawParts {
		t := strings.TrimSpace(p)
		if t != "" {
			paras = append(paras, t)
		}
	}
	if len(paras) >= 3 {
		return paras
	}
	// Fallback when reasoning is emitted with single newlines rather than blank lines.
	lines := strings.Split(norm, "\n")
	var nonEmpty []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) >= 3 {
		return nonEmpty
	}
	// Final fallback: split a single dense paragraph on sentence boundaries.
	var sentences []string
	start := 0
	for i := 0; i < len(norm)-1; i++ {
		if (norm[i] == '.' || norm[i] == '?' || norm[i] == '!') && unicode.IsSpace(rune(norm[i+1])) {
			s := strings.TrimSpace(norm[start : i+1])
			if s != "" {
				sentences = append(sentences, s)
			}
			start = i + 1
		}
	}
	if tail := strings.TrimSpace(norm[start:]); tail != "" {
		sentences = append(sentences, tail)
	}
	return sentences
}

func extractNormalizedWords(s string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return words
}

func buildReasoningSeg(raw string, words []string) reasoningSeg {
	seg := reasoningSeg{
		raw:          raw,
		trigrams:     make(map[string]struct{}, max(0, len(words)-2)),
		bigrams:      make(map[string]struct{}, max(0, len(words)-1)),
		contentWords: make(map[string]struct{}, len(words)),
	}
	for i, w := range words {
		if len(w) >= 3 && !reasoningStopWords[w] {
			seg.contentWords[w] = struct{}{}
		}
		if i+1 < len(words) {
			seg.bigrams[w+"\x00"+words[i+1]] = struct{}{}
		}
		if i+2 < len(words) {
			seg.trigrams[w+"\x00"+words[i+1]+"\x00"+words[i+2]] = struct{}{}
		}
	}
	return seg
}

func setJaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(a) > len(b) {
		small, large = b, a
	}
	inter := 0
	for k := range small {
		if _, ok := large[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func szymkiewiczSimpson(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(a) > len(b) {
		small, large = b, a
	}
	inter := 0
	for k := range small {
		if _, ok := large[k]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(small))
}
