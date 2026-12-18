package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
)

// WriteTool writes content to a file, creating parent directories.
type WriteTool struct {
	CWD     string
	Sandbox *Sandbox
	Changes ChangeTracker
	// BrainDir is the absolute path of the per-session private workspace.
	// Access-only: the sandbox allowlists it and scratch writes skip
	// change tracking. It is advertised through the mode instructions,
	// never through this tool's description.
	BrainDir string
	// FileTracker, when wired, tracks files read or written during this session
	// so WriteTool guards against blindly overwriting an existing non-empty
	// workspace file that was never read unless `overwrite: true` is passed.
	FileTracker *FileTracker
	// HasReadPath is an optional predicate alternative to FileTracker.
	HasReadPath func(absPath string) bool
	// CompactedFileAdvisory optionally returns a concise summary of earlier
	// compacted eras/decisions touching absPath when overwriting an existing file.
	CompactedFileAdvisory func(absPath string) string
}

// isBrainPath reports whether an absolute path lives in the scratch space
// (either the per-session brain directory or a shared Swarm scratch root).
func (t *WriteTool) isBrainPath(abs string) bool {
	return IsBrainPath(t.BrainDir, abs) || (t.Sandbox != nil && t.Sandbox.IsScratchPath(abs))
}

type writeArgs struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

const writeSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Path to the file to write (relative or absolute)"},"content":{"type":"string","description":"Content to write to the file"},"overwrite":{"type":"boolean","description":"Set to true to explicitly overwrite an existing non-empty file without reading it first."}},"required":["path","content"]}`

func (t *WriteTool) Name() string { return "write" }
func (t *WriteTool) Description() string {
	return "Write content to a file. Creates the file if it doesn't exist, overwrites if it does. Automatically creates parent directories."
}
func (t *WriteTool) Schema() json.RawMessage { return json.RawMessage(writeSchema) }

func (t *WriteTool) ToolConcurrencyClass(json.RawMessage) string { return "write_path" }

func (t *WriteTool) ToolTargetPaths(raw json.RawMessage) []string {
	var a struct {
		Path string `json:"path"`
	}
	if err := unmarshalToolArgsNoRequired(t.Name(), raw, &a); err != nil || strings.TrimSpace(a.Path) == "" {
		return nil
	}
	if p := canonicalTargetPath(t.CWD, a.Path); p != "" {
		return []string{p}
	}
	return nil
}

func (t *WriteTool) hasOverwriteGuard() bool {
	return t.FileTracker != nil || t.HasReadPath != nil
}

func (t *WriteTool) wasKnownInSession(abs string) bool {
	if t.FileTracker != nil && t.FileTracker.WasTouched(abs) {
		return true
	}
	if t.HasReadPath != nil && t.HasReadPath(abs) {
		return true
	}
	return false
}

func (t *WriteTool) Execute(ctx context.Context, raw json.RawMessage, progress func(string)) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, err
	}
	var a writeArgs
	if err := unmarshalToolArgs(t.Name(), t.Schema(), raw, &a); err != nil {
		return core.ToolResult{}, fmt.Errorf("invalid args: %w", err)
	}
	if a.Path == "" {
		return core.ToolResult{}, requiredFieldErr("path is required", t.Schema())
	}
	path := resolvePath(t.CWD, a.Path)
	if err := t.Sandbox.CheckWritePath(path); err != nil {
		return core.ToolResult{}, err
	}
	stBefore, statBeforeErr := os.Stat(path)
	existed := statBeforeErr == nil

	// Smart overwrite guard: when a session FileTracker / HasReadPath is wired,
	// refuse blind overwrites of existing non-empty workspace files that have
	// not been read or created in this session unless overwrite=true.
	if existed && !stBefore.IsDir() && stBefore.Size() > 0 && !t.isBrainPath(path) && !a.Overwrite && t.hasOverwriteGuard() {
		if !t.wasKnownInSession(path) {
			return core.ToolResult{}, fmt.Errorf(
				"Refusing to overwrite existing non-empty file %s (%d bytes) because it has not been read in this session. Call read(%q) first to inspect its contents, use edit for targeted changes, or pass overwrite: true to replace the entire file.",
				a.Path, stBefore.Size(), a.Path,
			)
		}
	}

	// Change tracking (first sighting only): if the file existed, snapshot
	// its old content; if not, mark it as new without storing content
	// (the final content is read at end of turn). Scratch-space writes
	// are never tracked: they are not user-facing changes.
	if t.Changes != nil && !t.isBrainPath(path) {
		if old, err := os.ReadFile(path); err == nil {
			capped, tooLarge := cappedSnapshot(old)
			if looksBinary(old) {
				t.Changes.NoteBinaryEdit(path, tooLarge)
			} else if tooLarge {
				t.Changes.NoteBinaryEdit(path, true)
			} else {
				t.Changes.NoteWrite(path, true, capped)
			}
		} else if os.IsNotExist(err) {
			t.Changes.NoteWrite(path, false, "")
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return core.ToolResult{}, err
	}
	mode := os.FileMode(0o644)
	if existed && !stBefore.IsDir() {
		mode = stBefore.Mode().Perm()
	}
	if err := durable.Replace(path, bytes.NewReader([]byte(a.Content)), mode); err != nil {
		return core.ToolResult{}, err
	}
	if t.FileTracker != nil {
		t.FileTracker.MarkWritten(path)
	}

	// Frontend-only rendering: the line-prefixed echo of the written
	// content, kept identical so the UI transcript looks unchanged.
	lines := strings.Split(a.Content, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" && strings.HasSuffix(a.Content, "\n") {
		lines = lines[:n-1]
	}
	var sb strings.Builder
	sb.WriteString(LinePrefixNotice)
	for i, line := range lines {
		fmt.Fprintf(&sb, "%d:%s\n", i+1, line)
	}
	display := sb.String()

	totalLines := strings.Count(a.Content, "\n")
	if len(a.Content) > 0 && !strings.HasSuffix(a.Content, "\n") {
		totalLines++ // count the last unterminated line
	}
	attrs := []core.Attr{
		{Key: "info", Value: fmt.Sprintf("Successfully wrote to %s", a.Path)},
		{Key: "path", Value: a.Path},
		{Key: "lines", Value: fmt.Sprintf("%d", totalLines)},
	}
	var content []provider.Content
	if existed && !t.isBrainPath(path) && t.CompactedFileAdvisory != nil {
		if adv := strings.TrimSpace(t.CompactedFileAdvisory(path)); adv != "" {
			note := fmt.Sprintf("[Compacted history advisory for %s]\n%s", a.Path, adv)
			content = []provider.Content{provider.TextBlock{Text: note}}
			attrs = append(attrs, core.Attr{Key: "compacted_advisory", Value: "true"})
		}
	}
	return core.ToolResult{
		Content: content,
		Attrs:   attrs,
		Details: map[string]any{
			"display":     display,
			"path":        path,
			"bytes":       len(a.Content),
			"total_lines": totalLines,
			"start_line":  1,
			"created":     !existed,
		},
	}, nil
}
