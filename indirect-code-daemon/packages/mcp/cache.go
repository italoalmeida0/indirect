package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// ToolIndexEntry is one compact row inside <mcpRoot>/<safeServer>/index.json.
type ToolIndexEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	File        string `json:"file"`
}

type materializedToolDoc struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// MaterializeServer writes per-tool JSON schemas (<safeTool>.json), index.json,
// and optional instructions.md atomically under <mcpRoot>/<safeServer>/,
// cleaning up stale .json files from earlier tools/list responses.
//
// Returns the materialized server directory path and a bidirectional-ready map
// wireToOrig mapping cross-provider safe eager wire names (`mcp_<srv>_<tool>`)
// to the server's original MCP tool names.
func MaterializeServer(mcpRoot, serverName, instructions string, tools []Tool) (dir string, wireToOrig map[string]string, err error) {
	mcpRoot = strings.TrimSpace(mcpRoot)
	serverName = strings.TrimSpace(serverName)
	if mcpRoot == "" {
		return "", nil, fmt.Errorf("mcp cache: mcpRoot is required")
	}
	if serverName == "" {
		return "", nil, fmt.Errorf("mcp cache: serverName is required")
	}
	if len(tools) > MaxToolsPerServer {
		return "", nil, fmt.Errorf("%w: server %q has %d tools (max %d)", ErrTooManyTools, serverName, len(tools), MaxToolsPerServer)
	}

	absRoot, err := filepath.Abs(mcpRoot)
	if err != nil {
		return "", nil, fmt.Errorf("mcp cache root: %w", err)
	}
	if err := ensureNonSymlinkDir(absRoot); err != nil {
		return "", nil, err
	}

	safeServer := SanitizePathSegment(serverName)
	serverDir := filepath.Join(absRoot, safeServer)
	if filepath.Clean(filepath.Dir(serverDir)) != filepath.Clean(absRoot) {
		return "", nil, fmt.Errorf("mcp cache: invalid server directory %q", serverName)
	}
	if err := ensureNonSymlinkDir(serverDir); err != nil {
		return "", nil, err
	}

	// Deterministic sort by original tool name so wire disambiguation and
	// index.json stay stable across reconnects (prompt-cache friendly).
	sorted := make([]Tool, len(tools))
	copy(sorted, tools)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	type preparedToolFile struct {
		fileName string
		path     string
		data     []byte
	}

	wireToOrig = make(map[string]string, len(sorted))
	usedFilesLower := map[string]bool{"index": true}
	writtenFiles := map[string]bool{"index.json": true}
	indexEntries := make([]ToolIndexEntry, 0, len(sorted))
	prepared := make([]preparedToolFile, 0, len(sorted))

	// Pass 1: validate all tool names, paths, symlinks, and 64 KiB JSON caps
	// before writing anything so a failing call leaves existing cache intact.
	for _, t := range sorted {
		if strings.TrimSpace(t.Name) == "" {
			return "", nil, fmt.Errorf("mcp cache: empty tool name")
		}

		wireName := SanitizeMCPName(serverName, t.Name)
		if prev, exists := wireToOrig[wireName]; exists && prev != t.Name {
			wireName = DisambiguateMCPName(serverName, t.Name)
		}
		wireToOrig[wireName] = t.Name

		safeTool := SanitizePathSegment(t.Name)
		if usedFilesLower[strings.ToLower(safeTool)] {
			safeTool = DisambiguatePathSegment(t.Name)
		}
		usedFilesLower[strings.ToLower(safeTool)] = true

		fileName := safeTool + ".json"
		toolPath := filepath.Join(serverDir, fileName)
		if filepath.Clean(filepath.Dir(toolPath)) != filepath.Clean(serverDir) {
			return "", nil, fmt.Errorf("mcp cache: unsafe tool path for %q", t.Name)
		}
		if err := rejectSymlink(toolPath); err != nil {
			return "", nil, err
		}

		schema := t.InputSchema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		doc := materializedToolDoc{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  schema,
		}
		data, merr := json.MarshalIndent(doc, "", "  ")
		if merr != nil {
			return "", nil, fmt.Errorf("mcp cache: marshal tool %q: %w", t.Name, merr)
		}
		if len(data) > MaxToolJSONBytes {
			return "", nil, fmt.Errorf("%w: tool %q (%d bytes)", ErrToolSchemaTooLarge, t.Name, len(data))
		}
		prepared = append(prepared, preparedToolFile{
			fileName: fileName,
			path:     toolPath,
			data:     data,
		})
		writtenFiles[fileName] = true
		indexEntries = append(indexEntries, ToolIndexEntry{
			Name:        t.Name,
			Description: firstLineSummary(t.Description, 200),
			File:        fileName,
		})
	}

	indexPath := filepath.Join(serverDir, "index.json")
	if err := rejectSymlink(indexPath); err != nil {
		return "", nil, err
	}
	instPath := filepath.Join(serverDir, "instructions.md")
	if err := rejectSymlink(instPath); err != nil {
		return "", nil, err
	}

	// Pass 2: atomically commit all validated tool files.
	for _, pf := range prepared {
		if werr := atomicWriteFile(pf.path, pf.data, 0o600); werr != nil {
			return "", nil, fmt.Errorf("mcp cache: write %s: %w", pf.fileName, werr)
		}
	}

	// Write index.json atomically.
	indexBytes, err := json.MarshalIndent(indexEntries, "", "  ")
	if err != nil {
		return "", nil, fmt.Errorf("mcp cache: marshal index.json: %w", err)
	}
	if err := atomicWriteFile(indexPath, indexBytes, 0o600); err != nil {
		return "", nil, fmt.Errorf("mcp cache: write index.json: %w", err)
	}

	// Write or remove instructions.md.
	if strings.TrimSpace(instructions) != "" {
		clipped := truncateUTF8Bytes(instructions, MaxInstructionsBytes)
		if err := atomicWriteFile(instPath, []byte(clipped), 0o600); err != nil {
			return "", nil, fmt.Errorf("mcp cache: write instructions.md: %w", err)
		}
	} else {
		_ = os.Remove(instPath)
	}

	// Clean stale .json files removed since the previous tools/list.
	if entries, rerr := os.ReadDir(serverDir); rerr == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			if !writtenFiles[e.Name()] {
				_ = os.Remove(filepath.Join(serverDir, e.Name()))
			}
		}
	}

	return serverDir, wireToOrig, nil
}

// RemoveServerCache deletes <mcpRoot>/<safeServer> after verifying no symlink
// traversal escapes mcpRoot.
func RemoveServerCache(mcpRoot, serverName string) error {
	mcpRoot = strings.TrimSpace(mcpRoot)
	serverName = strings.TrimSpace(serverName)
	if mcpRoot == "" || serverName == "" {
		return nil
	}
	absRoot, err := filepath.Abs(mcpRoot)
	if err != nil {
		return err
	}
	if err := rejectSymlink(absRoot); err != nil {
		return err
	}
	safeServer := SanitizePathSegment(serverName)
	serverDir := filepath.Join(absRoot, safeServer)
	if filepath.Clean(filepath.Dir(serverDir)) != filepath.Clean(absRoot) {
		return fmt.Errorf("mcp cache: invalid server directory %q", serverName)
	}
	if err := rejectSymlink(serverDir); err != nil {
		return err
	}
	return os.RemoveAll(serverDir)
}

func ensureNonSymlinkDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("mcp cache: refusing symlink directory %q", dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("mcp cache: %q exists and is not a directory", dir)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

func rejectSymlink(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("mcp cache: refusing symlink at %q", path)
	}
	return nil
}

func firstLineSummary(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes])) + "…"
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	// Prefer a newline boundary in the last 512 bytes when available.
	if nl := strings.LastIndexByte(s[:end], '\n'); nl > 0 && end-nl <= 512 {
		return s[:nl+1]
	}
	return s[:end]
}
