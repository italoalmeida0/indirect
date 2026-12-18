package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrTruncatedToolArgs is returned when tool arguments appear truncated
// mid-string (unterminated JSON string literal) or structurally incomplete so
// partial write/edit arguments never silently corrupt files.
var ErrTruncatedToolArgs = errors.New("tool arguments truncated mid-string")

// ToolCallRepairResult holds the normalized tool name, repaired JSON arguments,
// and concise descriptions of any repairs applied.
type ToolCallRepairResult struct {
	Name    string
	Args    json.RawMessage
	Repairs []string
}

// Note formats a concise single-line <tool-repair> annotation when repairs
// were applied, or "" when no repair was needed.
func (r ToolCallRepairResult) Note() string {
	if len(r.Repairs) == 0 {
		return ""
	}
	return "<tool-repair>" + strings.Join(r.Repairs, "; ") + "</tool-repair>"
}

// RepairToolCall applies centralized, conservative pre-validation repairs to a
// model-emitted tool call before unmarshaling or execution:
//  1. Strip stray XML/delimiter tags stuck onto tool names when the cleaned
//     base matches a registered tool.
//  2. Refuse to silently close unterminated JSON strings (prevents partial
//     write/edit payloads from corrupting files).
//  3. Escape raw unescaped ASCII control characters (U+0000..U+001F) inside
//     JSON string literals.
//  4. Trim trailing XML/text junk after a balanced root JSON object `}`.
//  5. Schema-guided unwrapping of double-encoded JSON array/object strings and
//     "true"/"false" string-to-boolean coercion.
func RepairToolCall(name string, rawArgs json.RawMessage, reg Registry) (ToolCallRepairResult, error) {
	res := ToolCallRepairResult{
		Name: name,
		Args: rawArgs,
	}

	// 1. Strip stray XML tags or trailing delimiter junk stuck onto tool names
	// (e.g. "read<|call|>", "edit</arg>", "search<tool_call>") when clean base
	// matches a registered tool.
	cleanName, nameRepaired := stripToolNameJunk(name, reg)
	if nameRepaired {
		res.Name = cleanName
		res.Repairs = append(res.Repairs, fmt.Sprintf("stripped stray tag from tool name %q -> %q", name, cleanName))
	}
	// Legacy tool-name compatibility alias: seamlessly map calls to
	// "exec_script" onto "run_code" when "run_code" is registered.
	if res.Name == "exec_script" && reg != nil {
		if _, hasDirect := reg["exec_script"]; !hasDirect {
			if _, hasRunCode := reg["run_code"]; hasRunCode {
				res.Name = "run_code"
			}
		}
	}

	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 {
		res.Args = json.RawMessage("{}")
		return res, nil
	}

	// 2. CRITICAL SAFETY GUARD: detect unterminated string literals (e.g. output
	// cut off mid-file content) and REFUSE to auto-close or silently repair.
	if hasUnterminatedString(trimmed) {
		return res, fmt.Errorf("%w: tool %q has an unterminated JSON string; refusing to auto-close partial arguments to prevent data corruption — split large edits/writes into smaller chunks and retry", ErrTruncatedToolArgs, res.Name)
	}

	working := trimmed

	// 3. Escape raw unescaped ASCII control chars (U+0000..U+001F) inside JSON strings.
	if escaped, changed := escapeRawControlCharsInStrings(working); changed {
		working = escaped
		res.Repairs = append(res.Repairs, "escaped raw control characters in JSON string")
	}

	// 4. Trim trailing XML/text junk after the closing root `}` when balanced.
	if trimmedObj, changed := trimTrailingAfterRootObject(working); changed {
		working = trimmedObj
		res.Repairs = append(res.Repairs, "trimmed trailing text after closing JSON object")
	}

	// Check whether JSON is valid now before attempting schema-guided coercion.
	if !json.Valid(working) {
		// Never synthesize missing closing braces/strings — return the working
		// slice unchanged if it cannot be safely parsed so normal validation
		// rejects it cleanly without corrupting partial input.
		if hasUnclosedJSONContainer(working) {
			return res, fmt.Errorf("%w: tool %q arguments have unclosed JSON structure; refusing to auto-close partial arguments — split into smaller calls and retry", ErrTruncatedToolArgs, res.Name)
		}
		res.Args = working
		return res, nil
	}

	// 5. Collision-checked cross-harness argument alias normalization (strictly
	// upstream of policy evaluation, approval, and tool execution) followed by
	// schema-guided unwrapping of double-encoded JSON strings (array/object) and
	// "true"/"false" boolean coercion.
	if HasToolArgAliases(res.Name) {
		canon, aliasRepairs, cerr := CanonicalizeToolArgsForTool(res.Name, working)
		if cerr != nil {
			return res, cerr
		}
		if len(canon) > 0 {
			working = canon
		}
		if len(aliasRepairs) > 0 {
			res.Repairs = append(res.Repairs, aliasRepairs...)
		}
	}

	var schemaRaw json.RawMessage
	if reg != nil {
		if t, err := reg.Get(res.Name); err == nil && t != nil {
			schemaRaw = t.Schema()
		}
	}
	if len(schemaRaw) > 0 {
		coerced, schemaRepairs := coerceArgsWithSchema(working, schemaRaw)
		if len(schemaRepairs) > 0 {
			working = coerced
			res.Repairs = append(res.Repairs, schemaRepairs...)
			if HasToolArgAliases(res.Name) {
				canon, aliasRepairs, cerr := CanonicalizeToolArgsForTool(res.Name, working)
				if cerr != nil {
					return res, cerr
				}
				if len(canon) > 0 {
					working = canon
				}
				if len(aliasRepairs) > 0 {
					res.Repairs = append(res.Repairs, aliasRepairs...)
				}
			}
		}
	}

	res.Args = working
	return res, nil
}

// stripToolNameJunk strips stray XML tags or control delimiters attached to a
// tool name (e.g. `read<|...`, `edit</arg>`, `glob<tool>`) ONLY when the
// original name is not registered and the stripped prefix matches a registered
// tool.
func stripToolNameJunk(name string, reg Registry) (string, bool) {
	if reg == nil || name == "" {
		return name, false
	}
	if _, err := reg.Get(name); err == nil {
		return name, false
	}

	candidate := strings.TrimSpace(name)
	// Strip leading quotes/backticks if present.
	candidate = strings.TrimLeft(candidate, "`\"'")
	// Cut at the first XML/tag delimiter or whitespace/punctuation terminator.
	if idx := strings.IndexAny(candidate, "<| \t\r\n`\"'()[]{}"); idx > 0 {
		candidate = candidate[:idx]
	}
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || candidate == name {
		return name, false
	}
	if _, err := reg.Get(candidate); err == nil {
		return candidate, true
	}
	return name, false
}

// hasUnterminatedString reports whether raw JSON bytes end while inside an
// unclosed JSON string literal. Raw unescaped control bytes (such as raw
// newlines inside a string) do not close the string; only an unescaped `"`
// does.
func hasUnterminatedString(raw []byte) bool {
	inString := false
	escaped := false
	for _, b := range raw {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inString = false
			}
			continue
		}
		if b == '"' {
			inString = true
		}
	}
	return inString
}

// hasUnclosedJSONContainer reports whether raw begins with '{' or '[' and ends
// with a positive nesting depth outside strings (indicating truncation).
func hasUnclosedJSONContainer(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '{' && raw[0] != '[') {
		return false
	}
	inString := false
	escaped := false
	depth := 0
	for _, b := range raw {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth > 0
}

// escapeRawControlCharsInStrings escapes unescaped ASCII control characters
// (U+0000..U+001F) appearing inside JSON string literals.
func escapeRawControlCharsInStrings(raw []byte) ([]byte, bool) {
	var out bytes.Buffer
	inString := false
	escaped := false
	changed := false
	for i, b := range raw {
		if inString {
			if escaped {
				escaped = false
				if changed {
					out.WriteByte(b)
				}
				continue
			}
			if b == '\\' {
				escaped = true
				if changed {
					out.WriteByte(b)
				}
				continue
			}
			if b == '"' {
				inString = false
				if changed {
					out.WriteByte(b)
				}
				continue
			}
			if b < 0x20 {
				if !changed {
					out.Grow(len(raw) + 16)
					out.Write(raw[:i])
					changed = true
				}
				switch b {
				case '\n':
					out.WriteString(`\n`)
				case '\r':
					out.WriteString(`\r`)
				case '\t':
					out.WriteString(`\t`)
				case '\b':
					out.WriteString(`\b`)
				case '\f':
					out.WriteString(`\f`)
				default:
					fmt.Fprintf(&out, `\u%04x`, b)
				}
				continue
			}
			if changed {
				out.WriteByte(b)
			}
			continue
		}
		if b == '"' {
			inString = true
		}
		if changed {
			out.WriteByte(b)
		}
	}
	if !changed {
		return raw, false
	}
	return out.Bytes(), true
}

// trimTrailingAfterRootObject strips trailing XML/text junk after a balanced
// root JSON object `{ ... }` when the extracted object is valid JSON.
func trimTrailingAfterRootObject(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, false
	}
	inString := false
	escaped := false
	depth := 0
	endIdx := -1
	for i, b := range trimmed {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				endIdx = i
			}
		}
		if endIdx >= 0 {
			break
		}
	}
	if endIdx < 0 || endIdx == len(trimmed)-1 {
		return raw, false
	}
	trailing := bytes.TrimSpace(trimmed[endIdx+1:])
	if len(trailing) == 0 {
		return raw, false
	}
	candidate := trimmed[:endIdx+1]
	if !json.Valid(candidate) {
		return raw, false
	}
	return candidate, true
}

type repairSchemaNode struct {
	Type       any                          `json:"type"`
	Properties map[string]*repairSchemaNode `json:"properties"`
	Items      *repairSchemaNode            `json:"items"`
}

func (n *repairSchemaNode) allowsType(target string) bool {
	if n == nil || n.Type == nil {
		return false
	}
	switch v := n.Type.(type) {
	case string:
		return v == target
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == target {
				return true
			}
		}
	}
	return false
}

func coerceArgsWithSchema(raw []byte, schemaRaw json.RawMessage) ([]byte, []string) {
	var schema repairSchemaNode
	if err := json.Unmarshal(schemaRaw, &schema); err != nil || len(schema.Properties) == 0 {
		return raw, nil
	}

	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return raw, nil
	}

	var repairs []string
	if coerceObjectWithSchema(obj, &schema, "", &repairs) {
		out, err := json.Marshal(obj)
		if err == nil {
			return out, repairs
		}
	}
	return raw, nil
}

func coerceObjectWithSchema(obj map[string]any, schema *repairSchemaNode, prefix string, repairs *[]string) bool {
	if schema == nil || len(schema.Properties) == 0 {
		return false
	}
	keys := make([]string, 0, len(schema.Properties))
	for k := range schema.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	changed := false
	for _, k := range keys {
		prop := schema.Properties[k]
		val, exists := obj[k]
		if !exists || val == nil || prop == nil {
			continue
		}
		fieldPath := k
		if prefix != "" {
			fieldPath = prefix + "." + k
		}
		if s, isStr := val.(string); isStr && !prop.allowsType("string") {
			trimmed := strings.TrimSpace(s)
			switch {
			case prop.allowsType("array") && strings.HasPrefix(trimmed, "[") && json.Valid([]byte(trimmed)):
				var arr []any
				dec := json.NewDecoder(strings.NewReader(trimmed))
				dec.UseNumber()
				if err := dec.Decode(&arr); err == nil && arr != nil {
					if prop.Items != nil {
						for _, elem := range arr {
							if m, ok := elem.(map[string]any); ok {
								coerceObjectWithSchema(m, prop.Items, fieldPath+"[]", repairs)
							}
						}
					}
					obj[k] = arr
					*repairs = append(*repairs, fmt.Sprintf("unwrapped double-encoded array %q", fieldPath))
					changed = true
				}
			case prop.allowsType("object") && strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)):
				var nested map[string]any
				dec := json.NewDecoder(strings.NewReader(trimmed))
				dec.UseNumber()
				if err := dec.Decode(&nested); err == nil && nested != nil {
					coerceObjectWithSchema(nested, prop, fieldPath, repairs)
					obj[k] = nested
					*repairs = append(*repairs, fmt.Sprintf("unwrapped double-encoded object %q", fieldPath))
					changed = true
				}
			case prop.allowsType("boolean"):
				if strings.EqualFold(trimmed, "true") {
					obj[k] = true
					*repairs = append(*repairs, fmt.Sprintf("coerced boolean %q", fieldPath))
					changed = true
				} else if strings.EqualFold(trimmed, "false") {
					obj[k] = false
					*repairs = append(*repairs, fmt.Sprintf("coerced boolean %q", fieldPath))
					changed = true
				}
			}
			continue
		}
		if nested, ok := val.(map[string]any); ok && len(prop.Properties) > 0 {
			if coerceObjectWithSchema(nested, prop, fieldPath, repairs) {
				changed = true
			}
		} else if arr, ok := val.([]any); ok && prop.Items != nil {
			for _, elem := range arr {
				if m, ok := elem.(map[string]any); ok {
					if coerceObjectWithSchema(m, prop.Items, fieldPath+"[]", repairs) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}
