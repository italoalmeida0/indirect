package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/ignore"
	"indirect/indirect-code-daemon/packages/provider"
)

type InspectArgs struct {
	// Path scopes the listing (workspace-relative file or dir, default ".").
	Path string `json:"path,omitempty"`
	// Depth limits recursion (default 1, max 5).
	Depth int `json:"depth,omitempty"`
	// ShowHidden includes dotfiles (default false).
	ShowHidden bool `json:"show_hidden,omitempty"`
	// GitStatus annotates files with git status flags (default true).
	GitStatus *bool `json:"git_status,omitempty"`
	// MaxEntries caps returned entries (default 200, max 1000).
	MaxEntries int `json:"max_entries,omitempty"`
	// Include limits entries by glob(s).
	Include []string `json:"include,omitempty"`
	// Exclude skips entries by glob(s).
	Exclude []string `json:"exclude,omitempty"`
	// CaseInsensitive matches include/exclude globs case-insensitively
	// (find -iname semantics for the name filters).
	CaseInsensitive bool `json:"case_insensitive,omitempty"`
	// Type filters entries: "f" files only, "d" directories only
	// (find -type). Empty means both.
	Type string `json:"type,omitempty"`
	// Symbols enables compact top-level symbol outline mode (functions, types,
	// classes, methods, headings + line ranges) for source/markdown files.
	Symbols bool `json:"symbols,omitempty"`
	// Mode optionally selects an output mode ("symbols" is equivalent to symbols: true).
	Mode string `json:"mode,omitempty"`
}

type inspectEntry struct {
	rel     string
	isDir   bool
	size    int64
	modTime time.Time
}

// InspectTool replaces ls/cat/head/wc -l with one structured call: a tree
// with sizes, line counts for text files, and git status flags (M/A/D/??)
// beside each entry — rendered as a clickable tree in the dashboard.
type InspectTool struct {
	CWD     string
	Sandbox *Sandbox
}

func (t *InspectTool) Name() string { return "inspect" }

func (t *InspectTool) Description() string {
	return "List a directory tree with sizes, line counts, mtimes and git status flags, or extract a compact symbol outline (`symbols: true` or `mode: \"symbols\"`) for .go/.ts/.tsx/.js/.jsx/.py/.rs/.md files. Params: `path` (default '.'), `depth` (default 1, max 5), `show_hidden` (default false), `git_status` (default true), `max_entries` (default 200, max 1000), `include`/`exclude` globs, `case_insensitive` (iname-style name filters), `type` (\"f\" files / \"d\" dirs), `symbols` (boolean outline view), `mode` (\"symbols\"). Single files report size + line count + git flag (or top-level symbols + line ranges when `symbols: true`)."
}

const inspectSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Directory or file path to inspect (defaults to '.')."},"depth":{"type":"number","description":"Maximum directory recursion depth (default 1, max 5)."},"show_hidden":{"type":"boolean","description":"Include hidden files and dotfiles (default false)."},"git_status":{"type":"boolean","description":"Annotate files with git status flags (M/A/D/??) (default true)."},"max_entries":{"type":"number","description":"Maximum entries to return (default 200, max 1000)."},"include":{"type":"array","items":{"type":"string"},"description":"Glob patterns to include."},"exclude":{"type":"array","items":{"type":"string"},"description":"Glob patterns to exclude."},"case_insensitive":{"type":"boolean","description":"Match include/exclude globs case-insensitively (default false)."},"type":{"type":"string","description":"Entry type filter: \"f\" files only, \"d\" directories only (default both)."},"symbols":{"type":"boolean","description":"When true, returns a compact top-level symbol outline with line ranges (Go, TS/JS, Python, Rust, Markdown) instead of raw directory metadata."},"mode":{"type":"string","enum":["tree","symbols"],"description":"Output mode: \"tree\" (default) or \"symbols\" (equivalent to symbols: true)."}}}`

func (t *InspectTool) Schema() json.RawMessage { return json.RawMessage(inspectSchema) }

func (t *InspectTool) ToolConcurrencyClass(json.RawMessage) string { return "read" }

func (t *InspectTool) ToolTargetPaths(raw json.RawMessage) []string {
	var a struct {
		Path string `json:"path"`
	}
	_ = unmarshalToolArgsNoRequired(t.Name(), raw, &a)
	scope := strings.TrimSpace(a.Path)
	if scope == "" {
		scope = "."
	}
	if p := canonicalTargetPath(t.CWD, scope); p != "" {
		return []string{p}
	}
	return nil
}

func (t *InspectTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	var a InspectArgs
	if err := unmarshalToolArgs(t.Name(), t.Schema(), raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	scope := strings.TrimSpace(a.Path)
	if scope == "" {
		scope = "."
	}
	abs := resolvePath(t.CWD, scope)
	if err := t.Sandbox.CheckReadPath(abs); err != nil {
		return core.ToolResult{}, fmt.Errorf("inspect: invalid path: %v", err)
	}
	depth := a.Depth
	if depth <= 0 {
		depth = 1
	}
	if depth > 5 {
		depth = 5
	}
	maxEntries := a.MaxEntries
	if maxEntries <= 0 {
		maxEntries = 200
	}
	if maxEntries > 1000 {
		maxEntries = 1000
	}
	wantGit := true
	if a.GitStatus != nil {
		wantGit = *a.GitStatus
	}
	if a.Type != "" && a.Type != "f" && a.Type != "d" {
		return core.ToolResult{}, fmt.Errorf("inspect: type must be \"f\" or \"d\"")
	}
	include := a.Include
	exclude := a.Exclude
	if a.CaseInsensitive {
		include = lowerGlobs(a.Include)
		exclude = lowerGlobs(a.Exclude)
	}

	includeMatch, excludeMatch := compileGlobFilter(include, true), compileGlobFilter(exclude, false)

	st, err := os.Stat(abs)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("inspect: path not found: %s", scope)
	}

	if wantGit && t.Sandbox != nil {
		rules := t.Sandbox.EffectiveRules()
		if eff, _ := MatchRules(rules, "exec", "git", t.Sandbox.Root); eff == "deny" {
			wantGit = false
		} else if eff, _ := MatchRules(rules, "exec", "git status", t.Sandbox.Root); eff == "deny" {
			wantGit = false
		}
	}

	var gitFlags map[string]string
	if wantGit {
		gitFlags = gitStatusMap(ctx, t.CWD)
	}

	wantSymbols := a.Symbols || strings.EqualFold(strings.TrimSpace(a.Mode), "symbols")

	var b strings.Builder
	if !st.IsDir() {
		rel, _ := filepath.Rel(t.CWD, abs)
		flag := gitFlags[slash(rel)]
		if wantSymbols {
			return formatSingleFileSymbols(abs, slash(rel), flag, st.Size())
		}
		lines := ""
		if data, err := os.ReadFile(abs); err == nil && isText(data) {
			lines = fmt.Sprintf(", %d lines", countLines(data))
		}
		fmt.Fprintf(&b, "%s  %s (%s%s)\n", flagField(flag), slash(rel), humanBytes(st.Size()), lines)
		return core.ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: b.String()}},
			Attrs:   []core.Attr{{Key: "total", Value: "1"}},
		}, nil
	}

	gi := ignore.Load(abs)
	var entries []inspectEntry
	truncated := false
	started := time.Now()
	lastPing := started
	rootDepth := strings.Count(filepath.Clean(abs), string(os.PathSeparator))
	err = filepath.WalkDir(abs, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if progress != nil && time.Since(lastPing) >= toolHeartbeatInterval {
			lastPing = time.Now()
			progress("")
		}
		if searchSoftTimeout > 0 && time.Since(started) >= searchSoftTimeout {
			truncated = true
			return filepath.SkipAll
		}
		if p == abs {
			return nil
		}
		if t.Sandbox != nil {
			if cerr := t.Sandbox.CheckWalkedReadEntry(p, d); cerr != nil {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		rel, _ := filepath.Rel(t.CWD, p)
		relSlash := slash(rel)
		base := filepath.Base(p)
		if !a.ShowHidden && strings.HasPrefix(base, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			name := base
			if name == ".git" || name == "node_modules" || name == ".hg" || name == ".svn" {
				return filepath.SkipDir
			}
			if gi != nil && gi.Match(relSlash+"/", true) {
				return filepath.SkipDir
			}
		} else {
			if gi != nil && gi.Match(relSlash, false) {
				return nil
			}
		}
		matchTarget := relSlash
		if a.CaseInsensitive {
			matchTarget = strings.ToLower(relSlash)
		}
		curDepth := strings.Count(filepath.Clean(p), string(os.PathSeparator)) - rootDepth
		if curDepth > depth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Exclusions apply even when a directory itself misses include;
		// include controls emitted rows, while traversal can reach matching children.
		if excludeMatch(matchTarget) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !includeMatch(matchTarget) {
			return nil
		}

		var size int64
		var modTime time.Time
		if info, err := d.Info(); err == nil {
			modTime = info.ModTime()
			if !d.IsDir() {
				size = info.Size()
			}
		}
		if a.Type == "f" && d.IsDir() {
			// Still descend: children may match.
			return nil
		}
		if a.Type == "d" && !d.IsDir() {
			return nil
		}
		entries = append(entries, inspectEntry{rel: relSlash, isDir: d.IsDir(), size: size, modTime: modTime})
		if len(entries) >= maxEntries {
			truncated = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && err != filepath.SkipAll {
		return core.ToolResult{}, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].isDir != entries[j].isDir {
			return entries[i].isDir
		}
		return entries[i].rel < entries[j].rel
	})

	if wantSymbols {
		return formatDirSymbols(t.CWD, scope, entries)
	}

	scopeSlash := slash(scope)
	if scopeSlash == "." {
		scopeSlash = ""
	}
	var attrs []core.Attr
	attrs = append(attrs, core.Attr{Key: "total", Value: fmt.Sprintf("%d", len(entries))})
	if truncated {
		attrs = append(attrs, core.Attr{Key: "truncated", Value: "true"})
	}
	if len(entries) == 0 {
		attrs = append(attrs, core.Attr{Key: "info", Value: "no entries"})
	}
	fmt.Fprintf(&b, "%s/\n", scope)
	for _, e := range entries {
		name := e.rel
		if scopeSlash != "" {
			name = strings.TrimPrefix(name, scopeSlash+"/")
		}
		indent := strings.Repeat("  ", strings.Count(name, "/"))
		base := filepath.Base(name)
		flag := gitFlags[e.rel]
		mtime := ""
		if !e.modTime.IsZero() {
			mtime = ", " + e.modTime.Format("2006-01-02 15:04")
		}
		if e.isDir {
			size := dirSize(filepath.Join(t.CWD, filepath.FromSlash(e.rel)), t.Sandbox)
			fmt.Fprintf(&b, "%s%s%s/ (%s%s)\n", indent, flagField(flag), base, humanBytes(size), mtime)
			continue
		}
		extra := ""
		if e.size < 256*1024 {
			if data, err := os.ReadFile(filepath.Join(t.CWD, filepath.FromSlash(e.rel))); err == nil && isText(data) {
				extra = fmt.Sprintf(", %d lines", countLines(data))
			}
		}
		fmt.Fprintf(&b, "%s%s%s (%s%s%s)\n", indent, flagField(flag), base, humanBytes(e.size), extra, mtime)
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: b.String()}},
		Attrs:   attrs,
	}, nil
}

// lowerGlobs lowercases glob patterns for case-insensitive matching.
func lowerGlobs(patterns []string) []string {
	out := make([]string, len(patterns))
	for i, p := range patterns {
		out[i] = strings.ToLower(p)
	}
	return out
}

// dirSize sums file sizes under dir (single level walk, best-effort).
// Symlink loops and unreadable entries are skipped silently.
func dirSize(dir string, sb *Sandbox) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == dir {
			return nil
		}
		if sb != nil {
			if cerr := sb.CheckWalkedReadEntry(p, d); cerr != nil {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func flagField(flag string) string {
	if flag == "" {
		return "    "
	}
	return fmt.Sprintf("[%s] ", flag)
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

// gitStatusMap runs `git status --porcelain -z` once and maps paths to flags.
// Returns nil when not a repo or git is missing (no error — flags just empty).
func gitStatusMap(ctx context.Context, cwd string) map[string]string {
	out, err := runGit(ctx, cwd, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return nil
	}
	m := map[string]string{}
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		ln := entries[i]
		if len(ln) < 4 {
			continue
		}
		xy := ln[:2]
		path := ln[3:]
		// With -z, renamed/copied entries list destination then source;
		// names are raw bytes, never quoted or split on embedded newlines.
		if strings.ContainsAny(xy, "RC") {
			i++
		}

		flag := "M"
		switch {
		case strings.Contains(xy, "A"):
			flag = "A"
		case strings.Contains(xy, "D"):
			flag = "D"
		case strings.Contains(xy, "?"):
			flag = "??"
		case strings.Contains(xy, "R"):
			flag = "R"
		}
		m[path] = flag
		// Also flag parent dirs so the tree shows where changes live.
		dir := path
		for {
			d := slash(filepath.Dir(dir))
			if d == "." || d == "/" || d == dir {
				break
			}
			if _, ok := m[d]; !ok {
				m[d] = "•"
			}
			dir = d
		}
	}
	return m
}

// countLines counts lines like wc -l plus a final partial line.
func countLines(data []byte) int {
	n := strings.Count(string(data), "\n")
	if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
		n++
	}
	if n == 0 && len(data) > 0 {
		n = 1
	}
	return n
}

// runGit executes git with a fixed timeout derived from ctx, no pager, no color,
// disabled repository fsmonitor/hooks, isolated global/system config, and no
// interactive prompts. Moved here from the removed git tool — inspect's
// git-status flags are its only remaining user (git ops go via bash).
func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	baseArgs := []string{
		"-c", "color.ui=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"--no-pager",
	}
	cmd := exec.CommandContext(gitCtx, "git", append(baseArgs, args...)...)
	cmd.Dir = cwd
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

// ---------------------------------------------------------------------------
// Compact symbol outline extractor (`symbols: true` / `mode: "symbols"`)
// ---------------------------------------------------------------------------

type fileSymbol struct {
	StartLine int
	EndLine   int
	Label     string
}

const (
	maxInspectSymbolFileBytes = 2 << 20 // 2 MiB
	maxSymbolsPerFile         = 200
	maxSymbolDirFiles         = 20
	maxSymbolsPerDir          = 250
)

func formatSingleFileSymbols(abs, relSlash, flag string, size int64) (core.ToolResult, error) {
	if size > maxInspectSymbolFileBytes {
		return core.ToolResult{}, fmt.Errorf("inspect: file %s is too large for symbol outline (%s)", relSlash, humanBytes(size))
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("inspect: read %s: %w", relSlash, err)
	}
	if !isText(data) {
		return core.ToolResult{}, fmt.Errorf("inspect: %s looks binary; symbol outline requires a text file", relSlash)
	}
	lineCount := countLines(data)
	syms, supported := extractFileSymbols(abs, data)

	var b strings.Builder
	if !supported {
		fmt.Fprintf(&b, "%s  %s (%s, %d lines) — symbol outline not supported for %s\n", flagField(flag), relSlash, humanBytes(size), lineCount, filepath.Ext(abs))
		return core.ToolResult{
			Content: []provider.Content{provider.TextBlock{Text: b.String()}},
			Attrs: []core.Attr{
				{Key: "mode", Value: "symbols"},
				{Key: "total", Value: "0"},
			},
		}, nil
	}

	truncated := false
	shown := syms
	if len(shown) > maxSymbolsPerFile {
		shown = shown[:maxSymbolsPerFile]
		truncated = true
	}
	fmt.Fprintf(&b, "%s (%s, %d lines) — %d symbol%s:\n", relSlash, humanBytes(size), lineCount, len(syms), pluralS(len(syms)))
	for _, s := range shown {
		if s.EndLine > s.StartLine {
			fmt.Fprintf(&b, "L%d-%d: %s\n", s.StartLine, s.EndLine, s.Label)
		} else {
			fmt.Fprintf(&b, "L%d: %s\n", s.StartLine, s.Label)
		}
	}
	if truncated {
		fmt.Fprintf(&b, "... [%d more symbols omitted]\n", len(syms)-len(shown))
	}
	attrs := []core.Attr{
		{Key: "mode", Value: "symbols"},
		{Key: "total", Value: fmt.Sprintf("%d", len(syms))},
	}
	if truncated {
		attrs = append(attrs, core.Attr{Key: "truncated", Value: "true"})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: b.String()}},
		Attrs:   attrs,
	}, nil
}

func formatDirSymbols(cwd, scope string, entries []inspectEntry) (core.ToolResult, error) {
	var b strings.Builder
	filesShown := 0
	totalSymbols := 0
	truncated := false

	for _, e := range entries {
		if e.isDir || e.size > maxInspectSymbolFileBytes {
			continue
		}
		abs := filepath.Join(cwd, filepath.FromSlash(e.rel))
		if !isSymbolSupportedExt(abs) {
			continue
		}
		if filesShown >= maxSymbolDirFiles || totalSymbols >= maxSymbolsPerDir {
			truncated = true
			break
		}
		data, err := os.ReadFile(abs)
		if err != nil || !isText(data) {
			continue
		}
		syms, ok := extractFileSymbols(abs, data)
		if !ok {
			continue
		}
		filesShown++
		fmt.Fprintf(&b, "%s (%d lines, %d symbol%s):\n", e.rel, countLines(data), len(syms), pluralS(len(syms)))
		for _, s := range syms {
			if totalSymbols >= maxSymbolsPerDir {
				truncated = true
				break
			}
			if s.EndLine > s.StartLine {
				fmt.Fprintf(&b, "  L%d-%d: %s\n", s.StartLine, s.EndLine, s.Label)
			} else {
				fmt.Fprintf(&b, "  L%d: %s\n", s.StartLine, s.Label)
			}
			totalSymbols++
		}
	}

	if filesShown == 0 {
		fmt.Fprintf(&b, "%s/ (no symbol-supported files matched)\n", scope)
	} else if truncated {
		b.WriteString("... [directory symbol outline truncated; narrow `path` or `include`]\n")
	}

	attrs := []core.Attr{
		{Key: "mode", Value: "symbols"},
		{Key: "files", Value: fmt.Sprintf("%d", filesShown)},
		{Key: "total", Value: fmt.Sprintf("%d", totalSymbols)},
	}
	if truncated {
		attrs = append(attrs, core.Attr{Key: "truncated", Value: "true"})
	}
	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: b.String()}},
		Attrs:   attrs,
	}, nil
}

func isSymbolSupportedExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".rs", ".md", ".markdown":
		return true
	default:
		return false
	}
}

func extractFileSymbols(path string, data []byte) ([]fileSymbol, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	src := normalizeToLF(string(data))
	switch ext {
	case ".go":
		return extractGoSymbols(path, src), true
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return extractTSJSSymbols(src), true
	case ".py":
		return extractPythonSymbols(src), true
	case ".rs":
		return extractRustSymbols(src), true
	case ".md", ".markdown":
		return extractMarkdownHeadings(src), true
	default:
		return nil, false
	}
}

func extractGoSymbols(path, src string) []fileSymbol {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	if file == nil && err != nil {
		return nil
	}
	var syms []fileSymbol
	if file.Name != nil && file.Package.IsValid() {
		ln := fset.Position(file.Package).Line
		syms = append(syms, fileSymbol{StartLine: ln, EndLine: ln, Label: "package " + file.Name.Name})
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			var label strings.Builder
			label.WriteString("func ")
			if d.Recv != nil && len(d.Recv.List) > 0 {
				label.WriteString("(")
				label.WriteString(formatGoExpr(d.Recv.List[0].Type))
				label.WriteString(") ")
			}
			label.WriteString(d.Name.Name)
			label.WriteString("(")
			if d.Type != nil && d.Type.Params != nil {
				label.WriteString(formatGoFieldList(d.Type.Params))
			}
			label.WriteString(")")
			if d.Type != nil && d.Type.Results != nil && len(d.Type.Results.List) > 0 {
				res := formatGoFieldList(d.Type.Results)
				if len(d.Type.Results.List) > 1 || len(d.Type.Results.List[0].Names) > 0 {
					label.WriteString(" (" + res + ")")
				} else {
					label.WriteString(" " + res)
				}
			}
			syms = append(syms, fileSymbol{StartLine: start, EndLine: end, Label: label.String()})
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					start := fset.Position(ts.Pos()).Line
					end := fset.Position(ts.End()).Line
					kind := ""
					switch ts.Type.(type) {
					case *ast.StructType:
						kind = " struct"
					case *ast.InterfaceType:
						kind = " interface"
					}
					syms = append(syms, fileSymbol{StartLine: start, EndLine: end, Label: "type " + ts.Name.Name + kind})
				}
			case token.CONST, token.VAR:
				var names []string
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, n := range vs.Names {
						if n.Name != "_" {
							names = append(names, n.Name)
						}
					}
				}
				if len(names) > 0 {
					start := fset.Position(d.Pos()).Line
					end := fset.Position(d.End()).Line
					summary := strings.Join(names, ", ")
					if len(names) > 5 {
						summary = fmt.Sprintf("%s (+%d more)", strings.Join(names[:5], ", "), len(names)-5)
					}
					syms = append(syms, fileSymbol{StartLine: start, EndLine: end, Label: d.Tok.String() + " " + summary})
				}
			}
		}
	}
	return syms
}

func formatGoFieldList(fl *ast.FieldList) string {
	if fl == nil {
		return ""
	}
	parts := make([]string, 0, len(fl.List))
	for _, f := range fl.List {
		typ := formatGoExpr(f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, typ)
			continue
		}
		names := make([]string, len(f.Names))
		for i, n := range f.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+typ)
	}
	s := strings.Join(parts, ", ")
	if len(s) > 80 {
		s = snapUTF8Prefix(s, 79) + "…"
	}
	return s
}

func formatGoExpr(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return "*" + formatGoExpr(x.X)
	case *ast.SelectorExpr:
		return formatGoExpr(x.X) + "." + x.Sel.Name
	case *ast.ArrayType:
		return "[]" + formatGoExpr(x.Elt)
	case *ast.MapType:
		return "map[" + formatGoExpr(x.Key) + "]" + formatGoExpr(x.Value)
	case *ast.Ellipsis:
		return "..." + formatGoExpr(x.Elt)
	case *ast.FuncType:
		return "func(...)"
	case *ast.InterfaceType:
		return "any"
	case *ast.ChanType:
		return "chan " + formatGoExpr(x.Value)
	case *ast.IndexExpr:
		return formatGoExpr(x.X) + "[" + formatGoExpr(x.Index) + "]"
	case *ast.IndexListExpr:
		return formatGoExpr(x.X) + "[...]"
	default:
		return "..."
	}
}

var (
	reTSJSDecl = regexp.MustCompile(`^(?:export\s+(?:default\s+)?)?(?:declare\s+)?(?:abstract\s+)?(?:async\s+)?(function\*?|class|interface|type|enum)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	reTSJSVar  = regexp.MustCompile(`^(?:export\s+)?(const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=\s*(?:async\s+)?(?:function\b|\([^)]*\)\s*(?::[^=]+)?=>|[A-Za-z_$][A-Za-z0-9_$]*\s*=>)`)
	reTSJSMeth = regexp.MustCompile(`^(?:public\s+|private\s+|protected\s+|static\s+|readonly\s+|override\s+|async\s+|get\s+|set\s+)*([A-Za-z_$#][A-Za-z0-9_$]*)\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::[^{;]+)?\{`)
)

func extractTSJSSymbols(src string) []fileSymbol {
	lines := strings.Split(src, "\n")
	cleanLines := strings.Split(stripJSCommentsAndStrings(src), "\n")
	var syms []fileSymbol
	braceDepth := 0
	inClassDepth := -1
	className := ""

	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		clean := ""
		if i < len(cleanLines) {
			clean = cleanLines[i]
		}
		if braceDepth == 0 && trimmed != "" {
			if m := reTSJSDecl.FindStringSubmatch(trimmed); len(m) == 3 {
				kind, name := m[1], m[2]
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: kind + " " + name})
				if kind == "class" {
					inClassDepth = braceDepth + 1
					className = name
				}
			} else if m := reTSJSVar.FindStringSubmatch(trimmed); len(m) == 3 {
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: m[1] + " " + m[2]})
			}
		} else if inClassDepth > 0 && braceDepth == inClassDepth && trimmed != "" {
			if m := reTSJSMeth.FindStringSubmatch(trimmed); len(m) == 2 {
				name := m[1]
				switch name {
				case "if", "for", "while", "switch", "catch", "with", "return":
				default:
					end := findBraceBlockEnd(cleanLines, i)
					syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: className + "." + name + "()"})
				}
			}
		}
		braceDepth += strings.Count(clean, "{") - strings.Count(clean, "}")
		if braceDepth < 0 {
			braceDepth = 0
		}
		if inClassDepth > 0 && braceDepth < inClassDepth {
			inClassDepth = -1
			className = ""
		}
	}
	return syms
}

// findBraceBlockEnd scans from startLine to find the matching closing '}' line
// (0-based). For single-line declarations with no '{', returns startLine.
func findBraceBlockEnd(cleanLines []string, startLine int) int {
	depth := 0
	opened := false
	maxScan := min(len(cleanLines), startLine+2000)
	for i := startLine; i < maxScan; i++ {
		ln := cleanLines[i]
		for j := 0; j < len(ln); j++ {
			switch ln[j] {
			case '{':
				depth++
				opened = true
			case '}':
				if opened {
					depth--
					if depth == 0 {
						return i
					}
				}
			}
		}
		if !opened && (strings.Contains(ln, ";") || i > startLine+4) {
			return startLine
		}
	}
	return startLine
}

var rePythonSym = regexp.MustCompile(`^([ \t]*)(async\s+def|def|class)\s+([A-Za-z_][A-Za-z0-9_]*)`)

func extractPythonSymbols(src string) []fileSymbol {
	lines := strings.Split(src, "\n")
	var syms []fileSymbol
	curClass := ""
	curClassIndent := -1

	for i, raw := range lines {
		m := rePythonSym.FindStringSubmatch(raw)
		if len(m) != 4 {
			if t := strings.TrimSpace(raw); t != "" && !strings.HasPrefix(t, "#") {
				ind := pyIndentWidth(raw)
				if curClassIndent >= 0 && ind <= curClassIndent {
					curClass = ""
					curClassIndent = -1
				}
			}
			continue
		}
		ind := pyIndentWidth(m[1])
		kind := strings.Join(strings.Fields(m[2]), " ")
		name := m[3]
		if ind == 0 {
			curClass = ""
			curClassIndent = -1
		} else if curClassIndent < 0 || ind <= curClassIndent {
			// Skip deeply nested local helpers outside class scope.
			continue
		}
		end := findPythonBlockEnd(lines, i, ind)
		label := kind + " " + name
		if kind == "class" && ind == 0 {
			curClass = name
			curClassIndent = ind
		} else if curClass != "" && ind > curClassIndent {
			label = kind + " " + curClass + "." + name
		}
		syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: label})
	}
	return syms
}

func pyIndentWidth(s string) int {
	w := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			w++
		case '\t':
			w += 4
		default:
			return w
		}
	}
	return w
}

func findPythonBlockEnd(lines []string, startLine, baseIndent int) int {
	lastBody := startLine
	for i := startLine + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if pyIndentWidth(lines[i]) <= baseIndent {
			break
		}
		lastBody = i
	}
	return lastBody
}

var (
	reRustSym  = regexp.MustCompile(`^(?:pub(?:\([^)]*\))?\s+)?(?:unsafe\s+)?(?:async\s+)?(?:const\s+)?(?:extern\s+"[^"]*"\s+)?(fn|struct|enum|trait|mod|type|const|static)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reRustImpl = regexp.MustCompile(`^(?:unsafe\s+)?impl(?:<[^>]*>)?\s+([^{;]+)`)
	reRustMac  = regexp.MustCompile(`^macro_rules!\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

func extractRustSymbols(src string) []fileSymbol {
	lines := strings.Split(src, "\n")
	cleanLines := strings.Split(stripJSCommentsAndStrings(src), "\n")
	var syms []fileSymbol
	braceDepth := 0
	inImplDepth := -1
	implTarget := ""

	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		clean := ""
		if i < len(cleanLines) {
			clean = cleanLines[i]
		}
		if braceDepth == 0 && trimmed != "" {
			if m := reRustSym.FindStringSubmatch(trimmed); len(m) == 3 {
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: m[1] + " " + m[2]})
			} else if m := reRustImpl.FindStringSubmatch(trimmed); len(m) == 2 {
				target := strings.TrimSpace(m[1])
				if len(target) > 60 {
					target = snapUTF8Prefix(target, 59) + "…"
				}
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: "impl " + target})
				inImplDepth = braceDepth + 1
				implTarget = target
			} else if m := reRustMac.FindStringSubmatch(trimmed); len(m) == 2 {
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: "macro_rules! " + m[1]})
			}
		} else if inImplDepth > 0 && braceDepth == inImplDepth && trimmed != "" {
			if m := reRustSym.FindStringSubmatch(trimmed); len(m) == 3 && m[1] == "fn" {
				end := findBraceBlockEnd(cleanLines, i)
				syms = append(syms, fileSymbol{StartLine: i + 1, EndLine: end + 1, Label: "fn " + implTarget + "::" + m[2]})
			}
		}
		braceDepth += strings.Count(clean, "{") - strings.Count(clean, "}")
		if braceDepth < 0 {
			braceDepth = 0
		}
		if inImplDepth > 0 && braceDepth < inImplDepth {
			inImplDepth = -1
			implTarget = ""
		}
	}
	return syms
}

var reMarkdownHeading = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*$`)

func extractMarkdownHeadings(src string) []fileSymbol {
	lines := strings.Split(src, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" && strings.HasSuffix(src, "\n") {
		lines = lines[:len(lines)-1]
	}
	type mdHeading struct {
		level int
		line  int // 1-based
		text  string
	}
	var headings []mdHeading
	inFence := false
	fenceChar := byte(0)

	for i, raw := range lines {
		t := strings.TrimSpace(raw)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			ch := t[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			continue
		}
		if inFence {
			continue
		}
		if m := reMarkdownHeading.FindStringSubmatch(t); len(m) == 3 {
			headings = append(headings, mdHeading{
				level: len(m[1]),
				line:  i + 1,
				text:  m[1] + " " + strings.TrimSpace(m[2]),
			})
		}
	}

	totalLines := len(lines)
	syms := make([]fileSymbol, len(headings))
	for i, h := range headings {
		end := totalLines
		for j := i + 1; j < len(headings); j++ {
			if headings[j].level <= h.level {
				end = headings[j].line - 1
				break
			}
		}
		if end < h.line {
			end = h.line
		}
		syms[i] = fileSymbol{StartLine: h.line, EndLine: end, Label: h.text}
	}
	return syms
}
