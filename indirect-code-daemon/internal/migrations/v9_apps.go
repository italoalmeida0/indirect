package migrations

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"indirect/indirect-code-daemon/internal/durable"
)

// v9 prepares the slot layout for Indirect Code v3 Personal Apps:
//
//   - Ensures <slotDir>/apps exists as a directory (0o700).
//   - Scans existing session metadata (both v2 segmented sessions/<id>/meta.json
//     and legacy flat sessions/*.jsonl meta lines) and normalizes any malformed
//     leading/trailing whitespace in "appId" (trimming non-empty values or
//     removing whitespace-only values).
//
// Every rewrite uses durable.Write (atomic temp + fsync + rename) so hardlinked
// sibling slot files are never mutated in place, and clean files incur zero
// writes (strictly idempotent).

func init() {
	register(Migration{
		Version: 9,
		Name:    "apps_v3_layout",
		Apply:   applyV9,
		Verify:  verifyV9,
	})
}

func applyV9(slotDir string) error {
	appsDir := filepath.Join(slotDir, "apps")
	if err := os.MkdirAll(appsDir, 0o700); err != nil {
		return fmt.Errorf("create apps dir: %w", err)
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
			if err := migrateV9V2SessionMeta(full); err != nil {
				return fmt.Errorf("session %s: %w", name, err)
			}
			continue
		}
		if strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".wal.jsonl") {
			if err := migrateV9FlatJSONL(full); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

func migrateV9V2SessionMeta(sessDir string) error {
	metaPath := filepath.Join(sessDir, "meta.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read meta.json: %w", err)
	}
	updated, changed := rewriteV9Meta(bytes.TrimSpace(raw))
	if !changed {
		return nil
	}
	if err := durable.Write(metaPath, updated); err != nil {
		return fmt.Errorf("write meta.json: %w", err)
	}
	return nil
}

func migrateV9FlatJSONL(path string) error {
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
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(trimmed, &probe); err != nil || probe.Kind != "meta" {
			out = append(out, line)
			continue
		}
		if nl, ok := rewriteV9Meta(trimmed); ok {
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

// rewriteV9Meta cleans malformed leading/trailing whitespace in "appId".
// Returns (nil, false) when nothing needs rewriting so callers perform zero writes.
func rewriteV9Meta(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	appIDRaw, ok := obj["appId"]
	if !ok {
		return nil, false
	}
	var appID string
	if err := json.Unmarshal(appIDRaw, &appID); err != nil {
		return nil, false
	}
	trimmed := strings.TrimSpace(appID)
	if trimmed == appID {
		return nil, false
	}
	if trimmed == "" {
		delete(obj, "appId")
	} else {
		enc, err := json.Marshal(trimmed)
		if err != nil {
			return nil, false
		}
		obj["appId"] = enc
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func hasV9MalformedAppID(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return false
	}
	appIDRaw, ok := obj["appId"]
	if !ok {
		return false
	}
	var appID string
	if err := json.Unmarshal(appIDRaw, &appID); err != nil {
		return false
	}
	return strings.TrimSpace(appID) != appID
}

func verifyV9(slotDir string) error {
	appsDir := filepath.Join(slotDir, "apps")
	st, err := os.Stat(appsDir)
	if err != nil {
		return fmt.Errorf("apps directory missing: %w", err)
	}
	if !st.IsDir() {
		return fmt.Errorf("apps path %s is not a directory", appsDir)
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
			metaPath := filepath.Join(full, "meta.json")
			raw, err := os.ReadFile(metaPath)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("session %s read meta.json: %w", name, err)
			}
			if hasV9MalformedAppID(bytes.TrimSpace(raw)) {
				return fmt.Errorf("session %s meta.json still has malformed appId whitespace", name)
			}
			continue
		}
		if strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".wal.jsonl") {
			raw, err := os.ReadFile(full)
			if err != nil {
				return fmt.Errorf("read %s: %w", name, err)
			}
			for _, line := range bytes.Split(raw, []byte("\n")) {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) == 0 {
					continue
				}
				var probe struct {
					Kind string `json:"kind"`
				}
				if json.Unmarshal(trimmed, &probe) == nil && probe.Kind == "meta" {
					if hasV9MalformedAppID(trimmed) {
						return fmt.Errorf("%s meta line still has malformed appId whitespace", name)
					}
				}
			}
		}
	}
	return nil
}
