package core

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Byte cuts split multibyte runes and inject invalid UTF-8 into prompts and
// persisted text. Every truncation helper must cut on a rune boundary.
func TestTruncateRunesKeepsValidUTF8(t *testing.T) {
	t.Parallel()
	cases := []string{
		strings.Repeat("ã", 10),  // 2-byte runes
		strings.Repeat("项目", 20), // 3-byte runes
		strings.Repeat("🙂", 10),  // 4-byte runes
		"mixed 中文 text with emoji 🙂 and accents ãõ",
	}
	for _, s := range cases {
		for _, max := range []int{1, 2, 3, 4, 5, 7, 80} {
			out := truncateRunes(s, max)
			if !utf8.ValidString(out) {
				t.Fatalf("truncateRunes(%q, %d) produced invalid UTF-8: %q", s, max, out)
			}
			if len(out) > max {
				t.Fatalf("truncateRunes(%q, %d) exceeded budget: %d bytes", s, max, len(out))
			}
			if !strings.HasPrefix(s, out) {
				t.Fatalf("truncateRunes(%q, %d) is not a prefix: %q", s, max, out)
			}
		}
	}
}

func TestTruncateForSummaryKeepsValidUTF8(t *testing.T) {
	t.Parallel()
	s := strings.Repeat("ã", 10)
	out := truncateForSummary(s, 5)
	if !utf8.ValidString(out) {
		t.Fatalf("truncateForSummary produced invalid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "...[truncated]") {
		t.Fatalf("missing truncation marker: %q", out)
	}
	// Short input is untouched.
	if got := truncateForSummary("abc", 5); got != "abc" {
		t.Fatalf("short input altered: %q", got)
	}
}

func TestTruncateRunesSnapsToCleanWordAndLineBoundaries(t *testing.T) {
	t.Parallel()
	if got := truncateRunes("hello world", 0); got != "" {
		t.Fatalf("limit 0: got %q, want empty", got)
	}
	if got := truncateRunes("hello world", -5); got != "" {
		t.Fatalf("negative limit: got %q, want empty", got)
	}

	// 1. Mid-word cut on prose snaps cleanly before "(bar-chart)" instead of "(bar-cha".
	prefix := strings.Repeat("metric value ", 184) // 2392 bytes
	prose := prefix + "(bar-chart) trailing panel summary"
	gotProse := truncateRunes(prose, 2400)
	if len(gotProse) > 2400 || utf8.RuneCountInString(gotProse) > 2400 {
		t.Fatalf("prose exceeded cap: len=%d runes=%d", len(gotProse), utf8.RuneCountInString(gotProse))
	}
	if !strings.HasPrefix(prose, gotProse) {
		t.Fatalf("prose result is not a prefix of input")
	}
	if strings.HasSuffix(gotProse, "(bar-cha") || strings.Contains(gotProse, "(bar-cha") {
		t.Fatalf("prose sliced word mid-token: tail=%q", gotProse[len(gotProse)-24:])
	}
	if gotProse != strings.TrimSpace(prefix) {
		t.Fatalf("expected clean snap before (bar-chart), got tail=%q", gotProse[len(gotProse)-30:])
	}

	// 2. Multi-line Markdown bullets prefer clean newline boundary when near end (last 12.5%).
	var bullets strings.Builder
	for i := 1; i <= 35; i++ {
		bullets.WriteString("- Bullet ")
		bullets.WriteString(strings.Repeat("data ", 16))
		bullets.WriteString("end\n")
	}
	bulletText := strings.TrimSpace(bullets.String())
	gotLines := truncateRunes(bulletText, 2400)
	if len(gotLines) > 2400 || !utf8.ValidString(gotLines) || !strings.HasPrefix(bulletText, gotLines) {
		t.Fatalf("invalid multiline truncation: len=%d", len(gotLines))
	}
	if !strings.HasSuffix(gotLines, "end") {
		t.Fatalf("expected clean line boundary ending with 'end', got tail=%q", gotLines[len(gotLines)-40:])
	}
	if len(gotLines) < len(bulletText) && bulletText[len(gotLines)] != '\n' {
		t.Fatalf("expected next char after snapped multiline cut to be newline, got %q", bulletText[len(gotLines)])
	}

	// 3. Long paragraph (>12.5% since last newline) snaps to space instead of discarding whole line.
	longLine := "- Header\n- " + strings.Repeat("alpha ", 420) + "(bar-chart) end"
	gotLong := truncateRunes(longLine, 2400)
	if len(gotLong) > 2400 || len(gotLong) < 2350 {
		t.Fatalf("expected word-boundary snap keeping most of long line, got len=%d", len(gotLong))
	}
	if strings.Contains(gotLong, "(bar-cha") {
		t.Fatalf("sliced word in long line: tail=%q", gotLong[len(gotLong)-24:])
	}
	if next := longLine[len(gotLong)]; next != ' ' {
		t.Fatalf("expected space after snapped word boundary, got %q", next)
	}

	// 4. Unbroken token with no whitespace in tail window falls back cleanly to UTF-8 rune cut.
	unbroken := "prefix " + strings.Repeat("项目", 1000)
	gotUnbroken := truncateRunes(unbroken, 2400)
	if !utf8.ValidString(gotUnbroken) || len(gotUnbroken) > 2400 || len(gotUnbroken) < 2396 {
		t.Fatalf("unbroken fallback unexpected: valid=%v len=%d", utf8.ValidString(gotUnbroken), len(gotUnbroken))
	}
}
