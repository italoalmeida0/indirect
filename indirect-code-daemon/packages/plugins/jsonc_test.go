package plugins

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStripJSONC(t *testing.T) {
	t.Parallel()
	input := "\xef\xbb\xbf" + `{
  // single line comment
  "name": "demo-plugin", // trailing inline comment
  /* multi-line
     comment with "quotes" and // nested slashes */
  "url": "https://example.com/a/*not-a-comment*/?x=1",
  "escaped": "quote \" // still string",
  "list": [
    "a",
    "b",
  ],
}`
	out, err := StripJSONC([]byte(input))
	if err != nil {
		t.Fatalf("StripJSONC unexpected error: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("stripped output is not valid JSON: %v\noutput:\n%s", err, string(out))
	}
	if got["name"] != "demo-plugin" {
		t.Fatalf("name = %v, want demo-plugin", got["name"])
	}
	if got["url"] != "https://example.com/a/*not-a-comment*/?x=1" {
		t.Fatalf("url corrupted: %v", got["url"])
	}
	if got["escaped"] != `quote " // still string` {
		t.Fatalf("escaped corrupted: %v", got["escaped"])
	}
	// Line count preserved for error reporting
	if strings.Count(string(out), "\n") != strings.Count(input, "\n") {
		t.Fatalf("line count changed: got %d want %d", strings.Count(string(out), "\n"), strings.Count(input, "\n"))
	}
}

func TestStripJSONCUnterminatedBlockComment(t *testing.T) {
	t.Parallel()
	_, err := StripJSONC([]byte(`{ /* unterminated`))
	if err == nil {
		t.Fatal("expected error for unterminated block comment")
	}
}
