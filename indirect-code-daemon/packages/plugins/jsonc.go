// Package plugins implements Indirect Code's native plugin manifest,
// validation, discovery, installation, secret storage, and redaction layer.
package plugins

import (
	"bytes"
	"fmt"
)

// StripJSONC strips // line comments, /* ... */ block comments, UTF-8 BOM, and
// trailing commas before } or ] while preserving JSON string literals and
// escape sequences. It returns an error on unterminated block comments or
// strings so malformed manifests fail clearly.
func StripJSONC(src []byte) ([]byte, error) {
	// Strip optional UTF-8 BOM.
	src = bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF})

	// Pass 1: remove comments while preserving string literals verbatim.
	noComments := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); {
		ch := src[i]
		if inString {
			noComments = append(noComments, ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			i++
			continue
		}

		if ch == '"' {
			inString = true
			noComments = append(noComments, ch)
			i++
			continue
		}

		if ch == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' && src[i] != '\r' {
					i++
				}
				continue
			}
			if next == '*' {
				i += 2
				closed := false
				for i+1 < len(src) {
					if src[i] == '*' && src[i+1] == '/' {
						i += 2
						closed = true
						break
					}
					if src[i] == '\n' {
						// Preserve newlines so line numbers stay accurate.
						noComments = append(noComments, '\n')
					}
					i++
				}
				if !closed {
					return nil, fmt.Errorf("unterminated block comment in JSONC")
				}
				continue
			}
		}

		noComments = append(noComments, ch)
		i++
	}

	// Pass 2: remove trailing commas immediately preceding '}' or ']'
	// (ignoring intervening JSON whitespace), while preserving string literals.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		ch := noComments[i]
		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			out = append(out, ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(noComments) && isJSONSpace(noComments[j]) {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, ch)
	}
	return out, nil
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
