package mcp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMaterializeServerAndStaleCleanup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tools := []Tool{
		{
			Name:        "read_query",
			Description: "Run a read-only SQL query\nSecond line details",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}},"required":["sql"]}`),
		},
		{
			Name:        "index", // Must not collide with index.json
			Description: "Tool literally named index",
		},
		{
			Name:        "../escape/tool",
			Description: "Path traversal attempt in tool name",
		},
	}

	dir, wireMap, err := MaterializeServer(root, "../evil-srv/v1", "Use read_query carefully.", tools)
	if err != nil {
		t.Fatalf("MaterializeServer failed: %v", err)
	}
	if filepath.Dir(dir) != root {
		t.Fatalf("server dir escaped root: dir=%q root=%q", dir, root)
	}
	if len(wireMap) != 3 {
		t.Fatalf("expected 3 wire mappings, got %d: %+v", len(wireMap), wireMap)
	}

	// Check exact 3-key schema format for read_query.json.
	raw, err := os.ReadFile(filepath.Join(dir, "read_query.json"))
	if err != nil {
		t.Fatalf("read read_query.json: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal read_query.json: %v", err)
	}
	if len(obj) != 3 || obj["name"] != "read_query" || obj["description"] == nil || obj["parameters"] == nil {
		t.Fatalf("unexpected materialized JSON keys: %+v", obj)
	}

	// Verify index.json contains all 3 tools and was NOT overwritten by tool named "index".
	idxRaw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatalf("read index.json: %v", err)
	}
	var idx []ToolIndexEntry
	if err := json.Unmarshal(idxRaw, &idx); err != nil {
		t.Fatalf("unmarshal index.json: %v", err)
	}
	if len(idx) != 3 {
		t.Fatalf("expected 3 index entries, got %d", len(idx))
	}
	for _, entry := range idx {
		if entry.File == "index.json" {
			t.Fatalf("tool %q collided with index.json", entry.Name)
		}
		if _, err := os.Stat(filepath.Join(dir, entry.File)); err != nil {
			t.Fatalf("indexed file %q missing: %v", entry.File, err)
		}
	}

	// Verify instructions.md written.
	inst, err := os.ReadFile(filepath.Join(dir, "instructions.md"))
	if err != nil || string(inst) != "Use read_query carefully." {
		t.Fatalf("unexpected instructions.md: %q err=%v", string(inst), err)
	}

	// Re-materialize with fewer tools and empty instructions: stale files must be removed.
	_, _, err = MaterializeServer(root, "../evil-srv/v1", "", tools[:1])
	if err != nil {
		t.Fatalf("second MaterializeServer failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "instructions.md")); !os.IsNotExist(err) {
		t.Fatalf("expected stale instructions.md to be removed")
	}
	entries, _ := os.ReadDir(dir)
	var jsonFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonFiles = append(jsonFiles, e.Name())
		}
	}
	if len(jsonFiles) != 2 { // read_query.json + index.json
		t.Fatalf("expected stale tool json removed, remaining: %v", jsonFiles)
	}

	// RemoveServerCache deletes directory.
	if err := RemoveServerCache(root, "../evil-srv/v1"); err != nil {
		t.Fatalf("RemoveServerCache failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected server cache dir to be deleted")
	}
}

func TestMaterializeServerSizeCapsAndSymlinkRejection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// > 64 KiB tool JSON rejected.
	hugeSchema := `{"type":"object","description":"` + strings.Repeat("A", MaxToolJSONBytes+100) + `"}`
	if _, _, err := MaterializeServer(root, "cap-srv", "", []Tool{{Name: "huge", InputSchema: json.RawMessage(hugeSchema)}}); !errors.Is(err, ErrToolSchemaTooLarge) {
		t.Fatalf("expected ErrToolSchemaTooLarge, got %v", err)
	}

	// > 500 tools rejected.
	many := make([]Tool, MaxToolsPerServer+1)
	for i := range many {
		many[i] = Tool{Name: "t_" + strings.Repeat("x", 1) + "_" + string(rune('a'+i%26)) + "_" + strings.ReplaceAll(filepath.Base(t.Name()), " ", "") + "_" + string(rune('0'+(i/100)%10)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10))}
	}
	if _, _, err := MaterializeServer(root, "many-srv", "", many); !errors.Is(err, ErrTooManyTools) {
		t.Fatalf("expected ErrTooManyTools, got %v", err)
	}

	// > 24 KiB instructions truncated cleanly on UTF-8 boundary.
	longInst := strings.Repeat("line of instructions — é\n", 2000)
	dir, _, err := MaterializeServer(root, "inst-srv", longInst, []Tool{{Name: "ok"}})
	if err != nil {
		t.Fatalf("MaterializeServer inst-srv failed: %v", err)
	}
	instBytes, err := os.ReadFile(filepath.Join(dir, "instructions.md"))
	if err != nil {
		t.Fatalf("read instructions.md: %v", err)
	}
	if len(instBytes) > MaxInstructionsBytes || len(instBytes) == 0 {
		t.Fatalf("instructions.md length out of bounds: %d", len(instBytes))
	}

	// Symlink at server directory must be refused.
	outside := t.TempDir()
	linkPath := filepath.Join(root, "sym-srv")
	if err := os.Symlink(outside, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("skipping symlink test on Windows without symlink privilege: %v", err)
			return
		}
		t.Fatalf("create symlink: %v", err)
	}
	if _, _, err := MaterializeServer(root, "sym-srv", "", []Tool{{Name: "ok"}}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
}
