package migrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/sessionstore"
)

// v8 renames the retired "search_web" tool to canonical "web_search" across
// every persisted storage surface in a slot:
//
//   - v2 segmented sessions (<slotDir>/sessions/<id>/meta.json, Warm/Cold turn
//     segments, and <id>/*.wal.jsonl)
//   - flat legacy JSONL sessions and root WALs (<slotDir>/sessions/*.jsonl,
//     <slotDir>/sessions/*.wal.jsonl)
//   - slot config (<slotDir>/config.json settings.permission_rules / permissionRules)
//   - user skills (<slotDir>/skills/*.js permissions keys)
//
// Inside renamed search_web tool calls, legacy argument "count" is renamed to
// "max_results" when "max_results" is absent.
//
// Every modification uses durable.Write (atomic temp + fsync + rename) so
// hardlinked sibling slot files are never mutated in place, and runs with
// nothing to convert write zero bytes (strictly idempotent).

func init() {
	register(Migration{
		Version: 8,
		Name:    "rename search_web tool to canonical web_search",
		Apply:   applyV8,
		Verify:  verifyV8,
	})
}

func applyV8(slotDir string) error {
	store := sessionstore.New(slotDir)

	sessionsDir := filepath.Join(slotDir, "sessions")
	if entries, err := os.ReadDir(sessionsDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			full := filepath.Join(sessionsDir, name)
			if e.IsDir() {
				if isV2SessionDir(full) {
					if err := migrateV8V2Session(store, full, name); err != nil {
						return fmt.Errorf("session %s: %w", name, err)
					}
				}
				if err := migrateV8DirWALs(full); err != nil {
					return fmt.Errorf("session %s wal: %w", name, err)
				}
				continue
			}
			if strings.HasSuffix(name, ".wal.jsonl") {
				if err := migrateV8WALFile(full); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				continue
			}
			if strings.HasSuffix(name, ".jsonl") {
				if err := migrateV8FlatJSONL(full); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := migrateV8ConfigFile(filepath.Join(slotDir, "config.json")); err != nil {
		return fmt.Errorf("config.json: %w", err)
	}

	if err := migrateV8SkillsDir(filepath.Join(slotDir, "skills")); err != nil {
		return fmt.Errorf("skills: %w", err)
	}

	return nil
}

func migrateV8V2Session(store *sessionstore.Store, sessDir, id string) error {
	metaPath := filepath.Join(sessDir, "meta.json")
	if raw, err := os.ReadFile(metaPath); err == nil {
		if updated, changed := rewriteV8Meta(bytes.TrimSpace(raw)); changed {
			if err := durable.Write(metaPath, updated); err != nil {
				return fmt.Errorf("meta.json: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read meta.json: %w", err)
	}

	if _, err := store.RewriteSessionRawTurns(id, transformV8Message); err != nil {
		return fmt.Errorf("rewrite segments: %w", err)
	}
	return nil
}

func migrateV8DirWALs(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".wal.jsonl") {
			if err := migrateV8WALFile(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateV8FlatJSONL(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	changed := false
	out := make([][]byte, 0, len(lines))

	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			out = append(out, line)
			continue
		}
		var probe struct {
			Kind     string            `json:"kind"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			out = append(out, line)
			continue
		}
		switch probe.Kind {
		case "turn":
			rewrote := false
			for i, m := range probe.Messages {
				if nm, ok := transformV8Message(m); ok {
					probe.Messages[i] = nm
					rewrote = true
				}
			}
			if !rewrote {
				out = append(out, line)
				continue
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				out = append(out, line)
				continue
			}
			msgsBytes, err := json.Marshal(probe.Messages)
			if err != nil {
				out = append(out, line)
				continue
			}
			obj["messages"] = msgsBytes
			nl, err := json.Marshal(obj)
			if err != nil {
				out = append(out, line)
				continue
			}
			out = append(out, nl)
			changed = true

		case "meta":
			if nl, ok := rewriteV8Meta(trimmed); ok {
				out = append(out, nl)
				changed = true
			} else {
				out = append(out, line)
			}

		default:
			out = append(out, line)
		}
	}
	if !changed {
		return nil
	}
	return durable.Write(path, bytes.Join(out, []byte("\n")))
}

func migrateV8WALFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.Split(raw, []byte("\n"))
	changed := false
	out := make([][]byte, 0, len(lines))

	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			out = append(out, line)
			continue
		}
		if nl, ok := rewriteV8WALLine(trimmed); ok {
			out = append(out, nl)
			changed = true
		} else {
			out = append(out, line)
		}
	}
	if !changed {
		return nil
	}
	return durable.Write(path, bytes.Join(out, []byte("\n")))
}

func rewriteV8WALLine(trimmed []byte) ([]byte, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	typeRaw, ok := obj["type"]
	if !ok {
		return nil, false
	}
	var evType string
	if err := json.Unmarshal(typeRaw, &evType); err != nil {
		return nil, false
	}
	changed := false
	switch evType {
	case "msg":
		if msgRaw, ok := obj["msg"]; ok {
			if nm, did := transformV8Message(msgRaw); did {
				obj["msg"] = nm
				changed = true
			}
		}
	case "session_grants":
		for _, key := range []string{"sessionGrants", "session_grants"} {
			if grantsRaw, ok := obj[key]; ok {
				if ng, did := rewriteV8PermissionRules(grantsRaw); did {
					obj[key] = ng
					changed = true
				}
			}
		}
	}
	if !changed {
		return nil, false
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func migrateV8ConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil
	}
	changed := false

	if settingsRaw, ok := obj["settings"]; ok {
		var settings map[string]json.RawMessage
		if err := json.Unmarshal(settingsRaw, &settings); err == nil && settings != nil {
			settingsChanged := false
			for _, key := range []string{"permission_rules", "permissionRules"} {
				if rulesRaw, hasRules := settings[key]; hasRules {
					if nr, did := rewriteV8PermissionRules(rulesRaw); did {
						settings[key] = nr
						settingsChanged = true
					}
				}
			}
			if settingsChanged {
				if enc, err := json.Marshal(settings); err == nil {
					obj["settings"] = enc
					changed = true
				}
			}
		}
	}

	for _, key := range []string{"permission_rules", "permissionRules"} {
		if rulesRaw, hasRules := obj[key]; hasRules {
			if nr, did := rewriteV8PermissionRules(rulesRaw); did {
				obj[key] = nr
				changed = true
			}
		}
	}

	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(path, out)
}

func isV8LegacyToolRule(kind, pattern string) bool {
	return strings.EqualFold(strings.TrimSpace(kind), "tool") &&
		strings.EqualFold(strings.TrimSpace(pattern), "search_web")
}

// rewriteV8PermissionRules rewrites kind=="tool" rules whose pattern matches
// "search_web" (case-insensitive) to "web_search", deduplicating identical
// (effect, "tool", "web_search") rules only when a legacy rule was rewritten.
func rewriteV8PermissionRules(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
		return nil, false
	}

	hasLegacy := false
	for _, item := range items {
		var probe struct {
			Kind    string `json:"kind"`
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal(item, &probe) == nil && isV8LegacyToolRule(probe.Kind, probe.Pattern) {
			hasLegacy = true
			break
		}
	}
	if !hasLegacy {
		return nil, false
	}

	type dedupKey struct {
		effect  string
		kind    string
		pattern string
	}
	seenWebSearch := make(map[dedupKey]bool, len(items))
	out := make([]json.RawMessage, 0, len(items))

	for _, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
			out = append(out, item)
			continue
		}
		var kind, pattern, effect string
		if kr, ok := obj["kind"]; ok {
			_ = json.Unmarshal(kr, &kind)
		}
		if pr, ok := obj["pattern"]; ok {
			_ = json.Unmarshal(pr, &pattern)
		}
		if er, ok := obj["effect"]; ok {
			_ = json.Unmarshal(er, &effect)
		}
		if !strings.EqualFold(strings.TrimSpace(kind), "tool") {
			out = append(out, item)
			continue
		}

		normPat := strings.ToLower(strings.TrimSpace(pattern))
		itemChanged := false
		if normPat == "search_web" {
			normPat = "web_search"
			obj["pattern"] = json.RawMessage(`"web_search"`)
			itemChanged = true
		}

		if normPat == "web_search" {
			key := dedupKey{
				effect:  strings.ToLower(strings.TrimSpace(effect)),
				kind:    "tool",
				pattern: "web_search",
			}
			if seenWebSearch[key] {
				continue
			}
			seenWebSearch[key] = true
		}

		if itemChanged {
			if enc, err := json.Marshal(obj); err == nil {
				out = append(out, enc)
				continue
			}
		}
		out = append(out, item)
	}

	enc, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return enc, true
}

func rewriteV8Meta(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	changed := false
	for _, key := range []string{"sessionGrants", "session_grants"} {
		if grantsRaw, ok := obj[key]; ok {
			if ng, did := rewriteV8PermissionRules(grantsRaw); did {
				obj[key] = ng
				changed = true
			}
		}
	}
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func transformV8Message(raw json.RawMessage) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	changed := false

	if namesRaw, ok := obj["added_tool_names"]; ok {
		if nn, did := renameV8ToolNameList(namesRaw); did {
			obj["added_tool_names"] = nn
			changed = true
		}
	}

	if contentRaw, ok := obj["content"]; ok {
		var blocks []json.RawMessage
		if err := json.Unmarshal(contentRaw, &blocks); err == nil && len(blocks) > 0 {
			blocksChanged := false
			for i, b := range blocks {
				if nb, did := transformV8ContentBlock(b); did {
					blocks[i] = nb
					blocksChanged = true
				}
			}
			if blocksChanged {
				if enc, err := json.Marshal(blocks); err == nil {
					obj["content"] = enc
					changed = true
				}
			}
		}
	}

	if !changed {
		return nil, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func renameV8ToolNameList(raw json.RawMessage) (json.RawMessage, bool) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, false
	}
	hasLegacy := false
	for _, n := range names {
		if n == "search_web" {
			hasLegacy = true
			break
		}
	}
	if !hasLegacy {
		return nil, false
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n == "search_web" {
			n = "web_search"
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return enc, true
}

func transformV8ContentBlock(raw json.RawMessage) (json.RawMessage, bool) {
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil || block == nil {
		return nil, false
	}
	nameRaw, hasName := block["name"]
	if !hasName {
		return nil, false
	}
	var name string
	if err := json.Unmarshal(nameRaw, &name); err != nil || name != "search_web" {
		return nil, false
	}

	block["name"] = json.RawMessage(`"web_search"`)

	for _, argsKey := range []string{"arguments", "input"} {
		if argsRaw, ok := block[argsKey]; ok {
			if na, did := rewriteV8WebSearchArgs(argsRaw); did {
				block[argsKey] = na
			}
		}
	}

	out, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	return out, true
}

func rewriteV8WebSearchArgs(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, false
	}

	// Standard raw JSON object shape (`{"query":"...","count":5}`).
	var args map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &args); err == nil && len(args) > 0 {
		if !renameArgKeyV6(args, "count", "max_results") {
			return nil, false
		}
		out, err := json.Marshal(args)
		if err != nil {
			return nil, false
		}
		return out, true
	}

	// JSON-encoded string shape (`"{\"query\":\"...\",\"count\":5}"`).
	var encodedStr string
	if err := json.Unmarshal(trimmed, &encodedStr); err == nil && strings.TrimSpace(encodedStr) != "" {
		var strArgs map[string]json.RawMessage
		if err := json.Unmarshal([]byte(encodedStr), &strArgs); err == nil && len(strArgs) > 0 {
			if !renameArgKeyV6(strArgs, "count", "max_results") {
				return nil, false
			}
			inner, err := json.Marshal(strArgs)
			if err != nil {
				return nil, false
			}
			out, err := json.Marshal(string(inner))
			if err != nil {
				return nil, false
			}
			return out, true
		}
	}

	return nil, false
}

// ---- User skills/*.js lexical scanner & rewriter ----

func skipJSWSAndComments(src string, i int) int {
	n := len(src)
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		break
	}
	return i
}

// skipJSTemplateLiteral starts at the opening backtick src[i] == '`' and
// returns the index just past the matching closing backtick (or len(src) if
// unterminated), handling escapes, `${ ... }` interpolations (including
// comments and quoted strings inside them), and nested template literals.
func skipJSTemplateLiteral(src string, i int) int {
	n := len(src)
	i++ // consume opening '`'
	for i < n {
		ch := src[i]
		if ch == '\\' {
			i += 2
			if i > n {
				i = n
			}
			continue
		}
		if ch == '$' && i+1 < n && src[i+1] == '{' {
			i = skipJSTemplateExpr(src, i+2)
			continue
		}
		if ch == '`' {
			return i + 1
		}
		i++
	}
	return n
}

// skipJSTemplateExpr starts immediately after `${` inside a template literal
// and returns the index just past the matching `}` (or len(src) if
// unterminated), skipping `//` and `/* ... */` comments, quoted strings, and
// nested template literals before counting `{` / `}`.
func skipJSTemplateExpr(src string, i int) int {
	n := len(src)
	depth := 1
	for i < n && depth > 0 {
		ic := src[i]
		if ic == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if ic == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		if ic == '\\' {
			i += 2
			if i > n {
				i = n
			}
			continue
		}
		if ic == '"' || ic == '\'' {
			iq := ic
			i++
			for i < n {
				if src[i] == '\\' {
					i += 2
					if i > n {
						i = n
					}
					continue
				}
				if src[i] == iq {
					i++
					break
				}
				i++
			}
			continue
		}
		if ic == '`' {
			i = skipJSTemplateLiteral(src, i)
			continue
		}
		if ic == '{' {
			depth++
		} else if ic == '}' {
			depth--
		}
		i++
	}
	return i
}

// scanV8SkillSource lexically walks a JavaScript skill module so comments and
// string/template literals outside `permissions` property keys are never
// altered, while rewriting `search_web:`, `"search_web":`, and `'search_web':`
// property keys inside `permissions: { ... }` objects to `web_search:` (preserving
// quotes and formatting).
//
// Both applyV8 and verifyV8 call this exact scanner so they can never disagree.
func scanV8SkillSource(src string) (rewritten string, hasLegacy bool) {
	var out strings.Builder
	out.Grow(len(src))
	n := len(src)

	type delimKind uint8
	const (
		delimBrace delimKind = iota
		delimPermissionsBrace
		delimParen
		delimBracket
	)
	type delimFrame struct {
		kind      delimKind
		savedProp string
	}

	// delimStack tracks open `{` (permissions vs non-permissions), `(`, and `[`
	// frames so `inPermissionsObj()` is only true when the top frame is a
	// permissions `{`, never inside nested `(...)` or `[...]`.
	var delimStack []delimFrame
	pendingProp := ""
	propValueDirect := false
	lastIdentOrStr := ""

	inPermissionsObj := func() bool {
		return len(delimStack) > 0 && delimStack[len(delimStack)-1].kind == delimPermissionsBrace
	}
	inBraceOrRoot := func() bool {
		if len(delimStack) == 0 {
			return true
		}
		top := delimStack[len(delimStack)-1].kind
		return top == delimBrace || top == delimPermissionsBrace
	}
	popDelim := func(match func(delimKind) bool) {
		if len(delimStack) > 0 && match(delimStack[len(delimStack)-1].kind) {
			saved := delimStack[len(delimStack)-1].savedProp
			delimStack = delimStack[:len(delimStack)-1]
			pendingProp = saved
		} else {
			pendingProp = ""
		}
		propValueDirect = false
		lastIdentOrStr = ""
	}

	for i := 0; i < n; {
		c := src[i]

		// Whitespace: copy verbatim without disturbing token state.
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			out.WriteByte(c)
			i++
			continue
		}

		// Line comment `// ...`
		if c == '/' && i+1 < n && src[i+1] == '/' {
			start := i
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			out.WriteString(src[start:i])
			continue
		}

		// Block comment `/* ... */`
		if c == '/' && i+1 < n && src[i+1] == '*' {
			start := i
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			out.WriteString(src[start:i])
			continue
		}

		// Property colon: promote lastIdentOrStr into pendingProp when directly inside `{ ... }`.
		if c == ':' {
			if lastIdentOrStr != "" && inBraceOrRoot() {
				pendingProp = lastIdentOrStr
				propValueDirect = true
				lastIdentOrStr = ""
			} else {
				if pendingProp == "" && inBraceOrRoot() {
					pendingProp = ":"
				}
				propValueDirect = false
				lastIdentOrStr = ""
			}
			out.WriteByte(c)
			i++
			continue
		}

		if c == '{' {
			kind := delimBrace
			if pendingProp == "permissions" && propValueDirect {
				kind = delimPermissionsBrace
			}
			delimStack = append(delimStack, delimFrame{kind: kind, savedProp: pendingProp})
			pendingProp = ""
			propValueDirect = false
			lastIdentOrStr = ""
			out.WriteByte(c)
			i++
			continue
		}

		if c == '}' {
			popDelim(func(k delimKind) bool {
				return k == delimBrace || k == delimPermissionsBrace
			})
			out.WriteByte(c)
			i++
			continue
		}

		if c == '(' {
			keepProp := false
			if propValueDirect && pendingProp == "permissions" {
				nextNonWS := skipJSWSAndComments(src, i+1)
				if nextNonWS < n && (src[nextNonWS] == '{' || src[nextNonWS] == '(') {
					keepProp = true
				}
			}
			delimStack = append(delimStack, delimFrame{kind: delimParen, savedProp: pendingProp})
			if !keepProp {
				pendingProp = ""
				propValueDirect = false
			}
			lastIdentOrStr = ""
			out.WriteByte(c)
			i++
			continue
		}

		if c == ')' {
			popDelim(func(k delimKind) bool { return k == delimParen })
			out.WriteByte(c)
			i++
			continue
		}

		if c == '[' {
			delimStack = append(delimStack, delimFrame{kind: delimBracket, savedProp: pendingProp})
			pendingProp = ""
			propValueDirect = false
			lastIdentOrStr = ""
			out.WriteByte(c)
			i++
			continue
		}

		if c == ']' {
			popDelim(func(k delimKind) bool { return k == delimBracket })
			out.WriteByte(c)
			i++
			continue
		}

		// Comma / semicolon end a property value expression.
		if c == ',' || c == ';' {
			pendingProp = ""
			propValueDirect = false
			lastIdentOrStr = ""
			out.WriteByte(c)
			i++
			continue
		}

		// Template literal (`` `...` ``).
		if c == '`' {
			start := i
			i = skipJSTemplateLiteral(src, i)
			out.WriteString(src[start:i])
			lastIdentOrStr = ""
			propValueDirect = false
			continue
		}

		// String literal (`"..."` or `'...'`).
		if c == '"' || c == '\'' {
			quote := c
			start := i
			i++
			for i < n {
				ch := src[i]
				if ch == '\\' {
					i += 2
					if i > n {
						i = n
					}
					continue
				}
				if ch == quote {
					i++
					break
				}
				i++
			}

			rawTok := src[start:i]
			inner := ""
			if len(rawTok) >= 2 && rawTok[len(rawTok)-1] == quote {
				inner = rawTok[1 : len(rawTok)-1]
			}

			nextNonWS := skipJSWSAndComments(src, i)
			isPropKey := nextNonWS < n && src[nextNonWS] == ':' && pendingProp == ""

			propValueDirect = false
			if isPropKey {
				if inPermissionsObj() && inner == "search_web" {
					hasLegacy = true
					out.WriteByte(quote)
					out.WriteString("web_search")
					out.WriteByte(quote)
					lastIdentOrStr = "web_search"
					continue
				}
				lastIdentOrStr = inner
				out.WriteString(rawTok)
				continue
			}

			out.WriteString(rawTok)
			lastIdentOrStr = ""
			continue
		}

		// Identifier token.
		if isJSIdentStart(c) {
			start := i
			i++
			for i < n && isJSIdentPart(src[i]) {
				i++
			}
			ident := src[start:i]
			nextNonWS := skipJSWSAndComments(src, i)
			isPropKey := nextNonWS < n && src[nextNonWS] == ':' && pendingProp == ""

			propValueDirect = false
			if isPropKey && inPermissionsObj() && ident == "search_web" {
				hasLegacy = true
				out.WriteString("web_search")
				lastIdentOrStr = "web_search"
				continue
			}

			out.WriteString(ident)
			if pendingProp == "" {
				lastIdentOrStr = ident
			} else {
				lastIdentOrStr = ""
			}
			continue
		}

		lastIdentOrStr = ""
		propValueDirect = false
		out.WriteByte(c)
		i++
	}

	return out.String(), hasLegacy
}

func rewriteV8SkillSource(src string) (string, bool) {
	out, _ := scanV8SkillSource(src)
	return out, out != src
}

func hasV8LegacySkillPermission(src string) bool {
	_, has := scanV8SkillSource(src)
	return has
}

func migrateV8SkillsDir(skillsDir string) error {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !isRegularV7SkillFile(e) {
			continue
		}
		fullPath := filepath.Join(skillsDir, e.Name())
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		rewritten, changed := rewriteV8SkillSource(string(raw))
		if !changed {
			continue
		}
		if err := durable.Write(fullPath, []byte(rewritten)); err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
	}
	return nil
}

// ---- Verification ----

func verifyV8(slotDir string) error {
	store := sessionstore.New(slotDir)

	if err := verifyV8ConfigFile(filepath.Join(slotDir, "config.json")); err != nil {
		return err
	}
	if err := verifyV8SkillsDir(filepath.Join(slotDir, "skills")); err != nil {
		return err
	}

	sessionsDir := filepath.Join(slotDir, "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(sessionsDir, name)
		if e.IsDir() {
			if isV2SessionDir(full) {
				if err := verifyV8V2Session(store, full, name); err != nil {
					return err
				}
			}
			if subEntries, err := os.ReadDir(full); err == nil {
				for _, se := range subEntries {
					if !se.IsDir() && strings.HasSuffix(se.Name(), ".wal.jsonl") {
						if err := verifyV8WALFile(filepath.Join(full, se.Name())); err != nil {
							return err
						}
					}
				}
			}
			continue
		}
		if strings.HasSuffix(name, ".wal.jsonl") {
			if err := verifyV8WALFile(full); err != nil {
				return err
			}
			continue
		}
		if strings.HasSuffix(name, ".jsonl") {
			if err := verifyV8FlatJSONL(full); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifyV8ConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cfg struct {
		Settings struct {
			PermissionRules      json.RawMessage `json:"permission_rules"`
			PermissionRulesCamel json.RawMessage `json:"permissionRules"`
		} `json:"settings"`
		PermissionRules      json.RawMessage `json:"permission_rules"`
		PermissionRulesCamel json.RawMessage `json:"permissionRules"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	for _, rulesRaw := range []json.RawMessage{
		cfg.Settings.PermissionRules,
		cfg.Settings.PermissionRulesCamel,
		cfg.PermissionRules,
		cfg.PermissionRulesCamel,
	} {
		if bad := findV8LegacyPermissionRule(rulesRaw); bad != "" {
			return fmt.Errorf("config.json: %s remains", bad)
		}
	}
	return nil
}

func verifyV8SkillsDir(skillsDir string) error {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !isRegularV7SkillFile(e) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(skillsDir, e.Name()))
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
		if hasV8LegacySkillPermission(string(raw)) {
			return fmt.Errorf("%s: legacy search_web permission key survived v8 migration", e.Name())
		}
	}
	return nil
}

func verifyV8V2Session(store *sessionstore.Store, sessDir, id string) error {
	metaPath := filepath.Join(sessDir, "meta.json")
	if raw, err := os.ReadFile(metaPath); err == nil {
		if bad := findV8LegacyMeta(bytes.TrimSpace(raw)); bad != "" {
			return fmt.Errorf("session %s/meta.json: %s remains", id, bad)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return store.VisitSessionRawMessages(id, func(turnSeq int, rm json.RawMessage) error {
		if bad := findV8LegacyMessage(rm); bad != "" {
			return fmt.Errorf("session %s turn %d: %s remains", id, turnSeq, bad)
		}
		return nil
	})
}

func verifyV8FlatJSONL(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	base := filepath.Base(path)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var probe struct {
			Kind     string            `json:"kind"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			continue
		}
		switch probe.Kind {
		case "meta":
			if bad := findV8LegacyMeta(trimmed); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		case "turn":
			for _, m := range probe.Messages {
				if bad := findV8LegacyMessage(m); bad != "" {
					return fmt.Errorf("%s: %s remains", base, bad)
				}
			}
		}
	}
	return nil
}

func verifyV8WALFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	base := filepath.Base(path)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev struct {
			Type               string          `json:"type"`
			Msg                json.RawMessage `json:"msg"`
			SessionGrants      json.RawMessage `json:"sessionGrants"`
			SessionGrantsSnake json.RawMessage `json:"session_grants"`
		}
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "msg":
			if bad := findV8LegacyMessage(ev.Msg); bad != "" {
				return fmt.Errorf("%s: %s remains", base, bad)
			}
		case "session_grants":
			for _, g := range []json.RawMessage{ev.SessionGrants, ev.SessionGrantsSnake} {
				if bad := findV8LegacyPermissionRule(g); bad != "" {
					return fmt.Errorf("%s: %s remains", base, bad)
				}
			}
		}
	}
	return nil
}

func findV8LegacyPermissionRule(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var rules []struct {
		Kind    string `json:"kind"`
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(trimmed, &rules); err != nil {
		return ""
	}
	for _, r := range rules {
		if isV8LegacyToolRule(r.Kind, r.Pattern) {
			return fmt.Sprintf("legacy tool permission rule %q", r.Pattern)
		}
	}
	return ""
}

func findV8LegacyMeta(raw []byte) string {
	var meta struct {
		SessionGrants      json.RawMessage `json:"sessionGrants"`
		SessionGrantsSnake json.RawMessage `json:"session_grants"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	for _, g := range []json.RawMessage{meta.SessionGrants, meta.SessionGrantsSnake} {
		if bad := findV8LegacyPermissionRule(g); bad != "" {
			return bad
		}
	}
	return ""
}

func findV8LegacyMessage(raw json.RawMessage) string {
	var obj struct {
		AddedToolNames []string          `json:"added_tool_names"`
		Content        []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	for _, n := range obj.AddedToolNames {
		if n == "search_web" {
			return `legacy added_tool_names entry "search_web"`
		}
	}
	for _, c := range obj.Content {
		var block struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(c, &block) == nil && block.Name == "search_web" {
			return `legacy tool call "search_web"`
		}
	}
	return ""
}
