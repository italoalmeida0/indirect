package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// CanonicalToolName normalizes legacy tool names to their canonical name so
// alias normalization, policy evaluation, and validation agree everywhere.
func CanonicalToolName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "patch":
		return "edit"
	case "exec_script", "python":
		return "run_code"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// toolTopLevelAliases defines safe per-tool cross-harness parameter aliases
// (lowercase alias -> canonical parameter name). No alias collides with any
// real parameter of its tool.
var toolTopLevelAliases = map[string]map[string]string{
	"read": {
		"file_path":     "path",
		"filepath":      "path",
		"filename":      "path",
		"file":          "path",
		"absolute_path": "path",
		"start_line":    "offset",
		"line":          "offset",
		"lines":         "limit",
		"max_lines":     "limit",
	},
	"edit": {
		"file_path":     "path",
		"filepath":      "path",
		"filename":      "path",
		"file":          "path",
		"absolute_path": "path",
		"old_string":    "old_text",
		"old_str":       "old_text",
		"old":           "old_text",
		"new_string":    "new_text",
		"new_str":       "new_text",
		"new":           "new_text",
	},
	"write": {
		"file_path":     "path",
		"filepath":      "path",
		"filename":      "path",
		"file":          "path",
		"absolute_path": "path",
		"contents":      "content",
		"text":          "content",
		"data":          "content",
	},
	"bash": {
		"cmd":    "command",
		"script": "command",
	},
	"run_code": {
		"script": "code",
	},
	"search": {
		"file_path": "path",
		"filepath":  "path",
		"directory": "path",
		"dir":       "path",
	},
	"glob": {
		"file_path": "path",
		"filepath":  "path",
		"directory": "path",
		"dir":       "path",
	},
	"inspect": {
		"file_path": "path",
		"filepath":  "path",
		"directory": "path",
		"dir":       "path",
	},
}

var editItemAliases = map[string]string{
	"old_string": "old_text",
	"old_str":    "old_text",
	"old":        "old_text",
	"new_string": "new_text",
	"new_str":    "new_text",
	"new":        "new_text",
}

// HasToolArgAliases reports whether toolName has built-in cross-harness
// argument aliases configured.
func HasToolArgAliases(toolName string) bool {
	_, ok := toolTopLevelAliases[CanonicalToolName(toolName)]
	return ok
}

// CanonicalizeToolArgs decodes a top-level JSON object, folds its top-level keys
// to lowercase, and rejects any duplicate or case-colliding keys (e.g. "path"
// and "Path") so policy checks and tool unmarshaling always inspect the exact
// same key set. Empty, whitespace-only, and literal "null" inputs are returned
// unchanged without error.
func CanonicalizeToolArgs(raw json.RawMessage) (json.RawMessage, error) {
	canon, _, err := CanonicalizeToolArgsForTool("", raw)
	return canon, err
}

// CanonicalizeToolArgsForTool folds top-level JSON object keys to lowercase,
// applies safe per-tool cross-harness argument aliases (including nested edit
// items inside `edits`), and strictly rejects duplicate, case-colliding, or
// alias-colliding keys (e.g. both `file_path` and `path`, or two aliases
// mapping to the same canonical key) so security policy and tool execution
// always inspect identical canonical JSON.
func CanonicalizeToolArgsForTool(toolName string, raw json.RawMessage) (json.RawMessage, []string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return trimmed, nil, nil
	}

	canonTool := CanonicalToolName(toolName)
	aliasMap := toolTopLevelAliases[canonTool]

	out, repairs, err := canonicalizeJSONObjectKeys(trimmed, canonTool, aliasMap, "")
	if err != nil {
		return nil, nil, err
	}

	if canonTool == "edit" {
		editsRaw, hasEdits := out["edits"]
		oldVal, hasOld := out["old_text"]
		newVal, hasNew := out["new_text"]

		if hasEdits && (hasOld || hasNew) {
			return nil, nil, fmt.Errorf("conflicting tool arguments for %q: cannot specify both \"edits\" and top-level \"old_text\"/\"new_text\"", canonTool)
		}
		if hasEdits {
			normEdits, editRepairs, err := canonicalizeEditField(editsRaw)
			if err != nil {
				return nil, nil, err
			}
			out["edits"] = normEdits
			repairs = append(repairs, editRepairs...)
		} else if hasOld && hasNew {
			// Promote top-level {old_text, new_text} (including aliased
			// old_string/new_string) into canonical edits[] so both policy
			// checks and EditTool see the exact same canonical shape.
			itemObj := map[string]json.RawMessage{
				"old_text": oldVal,
				"new_text": newVal,
			}
			arrBytes, err := json.Marshal([]map[string]json.RawMessage{itemObj})
			if err != nil {
				return nil, nil, err
			}
			out["edits"] = json.RawMessage(arrBytes)
			delete(out, "old_text")
			delete(out, "new_text")
			repairs = append(repairs, `wrapped top-level old_text/new_text into "edits"`)
		}
	}

	canon, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return json.RawMessage(canon), repairs, nil
}

func canonicalizeJSONObjectKeys(
	trimmed []byte,
	toolLabel string,
	aliasMap map[string]string,
	fieldPrefix string,
) (map[string]json.RawMessage, []string, error) {
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid JSON tool args: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, nil, fmt.Errorf("tool args must be a JSON object")
	}
	out := make(map[string]json.RawMessage)
	seenOrig := make(map[string]string)
	var repairs []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, fmt.Errorf("invalid JSON tool args key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, fmt.Errorf("tool args key must be a string")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, nil, fmt.Errorf("invalid JSON tool args value for %q: %w", key, err)
		}
		lower := strings.ToLower(key)
		canonKey := lower
		if aliasMap != nil {
			if mapped, isAlias := aliasMap[lower]; isAlias {
				canonKey = mapped
			}
		}
		if prevKey, exists := seenOrig[canonKey]; exists {
			if strings.EqualFold(prevKey, key) {
				if fieldPrefix != "" {
					return nil, nil, fmt.Errorf("duplicate or case-colliding tool argument key %q in %s", key, fieldPrefix)
				}
				return nil, nil, fmt.Errorf("duplicate or case-colliding tool argument key %q", key)
			}
			scope := toolLabel
			if fieldPrefix != "" {
				scope = toolLabel + "." + fieldPrefix
			}
			return nil, nil, fmt.Errorf("conflicting tool arguments for %q: %q and %q both map to %q", scope, prevKey, key, canonKey)
		}
		seenOrig[canonKey] = key
		out[canonKey] = val
		if canonKey != lower {
			if fieldPrefix != "" {
				repairs = append(repairs, fmt.Sprintf("aliased %s.%s -> %s.%s", fieldPrefix, key, fieldPrefix, canonKey))
			} else {
				repairs = append(repairs, fmt.Sprintf("aliased %q -> %q", key, canonKey))
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid JSON tool args: %w", err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, nil, fmt.Errorf("unexpected JSON token in tool args")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, fmt.Errorf("trailing data in JSON tool args")
	}
	return out, repairs, nil
}

func canonicalizeEditField(raw json.RawMessage) (json.RawMessage, []string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw, nil, nil
	}
	// If edits was sent as a JSON-encoded string holding an array or object,
	// canonicalize the embedded JSON so aliases and collisions inside it are
	// enforced identically.
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			inner := bytes.TrimSpace([]byte(s))
			if len(inner) > 0 && (inner[0] == '[' || inner[0] == '{') && json.Valid(inner) {
				return canonicalizeEditField(json.RawMessage(inner))
			}
		}
		return raw, nil, nil
	}
	switch trimmed[0] {
	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return raw, nil, nil
		}
		var allRepairs []string
		changed := false
		for i, elem := range elems {
			et := bytes.TrimSpace(elem)
			if len(et) == 0 || et[0] != '{' {
				continue
			}
			prefix := fmt.Sprintf("edits[%d]", i)
			obj, reps, err := canonicalizeJSONObjectKeys(et, "edit", editItemAliases, prefix)
			if err != nil {
				return nil, nil, err
			}
			marshaled, err := json.Marshal(obj)
			if err != nil {
				return nil, nil, err
			}
			elems[i] = json.RawMessage(marshaled)
			if len(reps) > 0 || !bytes.Equal(et, marshaled) {
				changed = true
			}
			allRepairs = append(allRepairs, reps...)
		}
		if !changed {
			return raw, allRepairs, nil
		}
		out, err := json.Marshal(elems)
		if err != nil {
			return nil, nil, err
		}
		return json.RawMessage(out), allRepairs, nil
	case '{':
		obj, reps, err := canonicalizeJSONObjectKeys(trimmed, "edit", editItemAliases, "edits")
		if err != nil {
			return nil, nil, err
		}
		out, err := json.Marshal(obj)
		if err != nil {
			return nil, nil, err
		}
		return json.RawMessage(out), reps, nil
	default:
		return raw, nil, nil
	}
}

type schemaParamSpec struct {
	Type any `json:"type"`
}

type toolSchemaSummary struct {
	Properties map[string]schemaParamSpec `json:"properties"`
	Required   []string                   `json:"required"`
}

func formatSchemaParamType(t any) string {
	switch v := t.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	case []any:
		var parts []string
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "|")
		}
	}
	return "any"
}

func formatSchemaParamsList(schema toolSchemaSummary) string {
	if len(schema.Properties) == 0 {
		return ""
	}
	reqSet := make(map[string]bool, len(schema.Required))
	for _, r := range schema.Required {
		reqSet[r] = true
	}
	var reqNames, optNames []string
	for name := range schema.Properties {
		if reqSet[name] {
			reqNames = append(reqNames, name)
		} else {
			optNames = append(optNames, name)
		}
	}
	sort.Strings(reqNames)
	sort.Strings(optNames)

	parts := make([]string, 0, len(reqNames)+len(optNames))
	for _, name := range reqNames {
		parts = append(parts, fmt.Sprintf("%s (%s, required)", name, formatSchemaParamType(schema.Properties[name].Type)))
	}
	for _, name := range optNames {
		parts = append(parts, fmt.Sprintf("%s (%s, optional)", name, formatSchemaParamType(schema.Properties[name].Type)))
	}
	return strings.Join(parts, ", ")
}

// FormatToolSchemaHint returns a concise listing of all valid parameters from
// schemaRaw (`Valid parameters: name (type, required|optional), ...`), or ""
// when schemaRaw has no properties.
func FormatToolSchemaHint(schemaRaw json.RawMessage) string {
	if len(bytes.TrimSpace(schemaRaw)) == 0 {
		return ""
	}
	var schema toolSchemaSummary
	if err := json.Unmarshal(schemaRaw, &schema); err != nil {
		return ""
	}
	list := formatSchemaParamsList(schema)
	if list == "" {
		return ""
	}
	return "Valid parameters: " + list
}

func hasNonNullJSONKey(m map[string]json.RawMessage, key string) bool {
	val, ok := m[key]
	if !ok {
		return false
	}
	t := bytes.TrimSpace(val)
	return len(t) > 0 && !bytes.Equal(t, []byte("null"))
}

// ValidateRequiredToolArgs checks canonicalized JSON args against the tool
// schema's `required` list. When any required parameter is absent or null, it
// returns a clear error naming the missing key(s) AND listing all valid
// parameters (name, type, required/optional) from the schema.
func ValidateRequiredToolArgs(toolName string, args json.RawMessage, schemaRaw json.RawMessage) error {
	if len(bytes.TrimSpace(schemaRaw)) == 0 {
		return nil
	}
	var schema toolSchemaSummary
	if err := json.Unmarshal(schemaRaw, &schema); err != nil || len(schema.Required) == 0 {
		return nil
	}

	trimmed := bytes.TrimSpace(args)
	var m map[string]json.RawMessage
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		m = map[string]json.RawMessage{}
	} else {
		if err := json.Unmarshal(trimmed, &m); err != nil {
			// Malformed/non-object JSON is reported by JSON parsing itself.
			return nil
		}
	}

	canonTool := CanonicalToolName(toolName)
	var missing []string
	for _, req := range schema.Required {
		if hasNonNullJSONKey(m, req) {
			continue
		}
		// Preserve legacy fallback keys explicitly accepted by bg_await.
		if canonTool == "bg_await" && req == "summary" &&
			(hasNonNullJSONKey(m, "reason") || hasNonNullJSONKey(m, "description")) {
			continue
		}
		missing = append(missing, req)
	}
	if len(missing) == 0 {
		return nil
	}

	paramsList := formatSchemaParamsList(schema)
	displayTool := toolName
	if strings.TrimSpace(displayTool) == "" {
		displayTool = "tool"
	}
	if len(missing) == 1 {
		k := missing[0]
		if paramsList != "" {
			return fmt.Errorf("missing required parameter %q for %q (%s is required). Valid parameters: %s", k, displayTool, k, paramsList)
		}
		return fmt.Errorf("missing required parameter %q for %q (%s is required)", k, displayTool, k)
	}
	if paramsList != "" {
		return fmt.Errorf("missing required parameters for %q: %s. Valid parameters: %s", displayTool, strings.Join(missing, ", "), paramsList)
	}
	return fmt.Errorf("missing required parameters for %q: %s", displayTool, strings.Join(missing, ", "))
}
