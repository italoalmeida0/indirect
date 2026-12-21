package migrations

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMigrateV9AppsCreatesLayoutAndStampsVersion(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()

	// Stamp v8 so Migrate runs only v9.
	if err := os.WriteFile(filepath.Join(slotDir, "storage_version.json"), []byte(`{"version": 8}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a clean v2 session (must not be rewritten), a malformed-appId v2
	// session, a whitespace-only appId v2 session, and a flat JSONL session.
	cleanV2Dir := filepath.Join(slotDir, "sessions", "sess-clean")
	paddedV2Dir := filepath.Join(slotDir, "sessions", "sess-padded")
	blankV2Dir := filepath.Join(slotDir, "sessions", "sess-blank")
	for _, dir := range []string{cleanV2Dir, paddedV2Dir, blankV2Dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cleanMeta := []byte(`{"kind":"meta","id":"sess-clean","appId":"my-app","title":"Clean"}`)
	paddedMeta := []byte(`{"kind":"meta","id":"sess-padded","appId":"  tracker-app \t","title":"Padded"}`)
	blankMeta := []byte(`{"kind":"meta","id":"sess-blank","appId":"   ","title":"Blank"}`)

	cleanMetaPath := filepath.Join(cleanV2Dir, "meta.json")
	paddedMetaPath := filepath.Join(paddedV2Dir, "meta.json")
	blankMetaPath := filepath.Join(blankV2Dir, "meta.json")

	if err := os.WriteFile(cleanMetaPath, cleanMeta, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paddedMetaPath, paddedMeta, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blankMetaPath, blankMeta, 0o600); err != nil {
		t.Fatal(err)
	}

	flatPath := filepath.Join(slotDir, "sessions", "flat-app.jsonl")
	flatContent := strings.Join([]string{
		`{"v":1,"kind":"turn","turn":1,"messages":[]}`,
		`{"v":1,"kind":"meta","id":"flat-app","appId":"  flat-id  ","title":"Flat"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(flatPath, []byte(flatContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pin an old mtime on the already-clean file to prove zero writes.
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(cleanMetaPath, past, past); err != nil {
		t.Fatal(err)
	}
	cleanStatBefore, err := os.Stat(cleanMetaPath)
	if err != nil {
		t.Fatal(err)
	}

	// Run v8 -> v9 migration.
	applied, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("Migrate v8->v9 failed: %v", err)
	}
	if len(applied) != CurrentVersion-8 || applied[0] != 9 || applied[len(applied)-1] != CurrentVersion {
		t.Fatalf("applied = %v, want chain 9..%d", applied, CurrentVersion)
	}
	if v, err := StoredVersion(slotDir); err != nil || v != CurrentVersion {
		t.Fatalf("StoredVersion = %d (err=%v), want %d", v, err, CurrentVersion)
	}

	// Verify <slotDir>/apps exists and is a directory.
	appsSt, err := os.Stat(filepath.Join(slotDir, "apps"))
	if err != nil {
		t.Fatalf("apps dir stat failed: %v", err)
	}
	if !appsSt.IsDir() {
		t.Fatal("apps path must be a directory")
	}

	// Clean session meta must have been untouched (exact bytes + mtime).
	cleanStatAfter, err := os.Stat(cleanMetaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cleanStatAfter.ModTime().Equal(cleanStatBefore.ModTime()) {
		t.Fatalf("clean meta.json was rewritten: mtime %v -> %v", cleanStatBefore.ModTime(), cleanStatAfter.ModTime())
	}
	gotClean, _ := os.ReadFile(cleanMetaPath)
	if !bytes.Equal(gotClean, cleanMeta) {
		t.Fatalf("clean meta.json bytes changed: %s", gotClean)
	}

	// Padded v2 appId trimmed.
	gotPaddedRaw, err := os.ReadFile(paddedMetaPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotPadded map[string]any
	if err := json.Unmarshal(gotPaddedRaw, &gotPadded); err != nil {
		t.Fatal(err)
	}
	if gotPadded["appId"] != "tracker-app" || gotPadded["title"] != "Padded" {
		t.Fatalf("padded meta = %#v, want appId=tracker-app, title=Padded", gotPadded)
	}

	// Whitespace-only v2 appId removed cleanly.
	gotBlankRaw, err := os.ReadFile(blankMetaPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotBlank map[string]any
	if err := json.Unmarshal(gotBlankRaw, &gotBlank); err != nil {
		t.Fatal(err)
	}
	if _, exists := gotBlank["appId"]; exists {
		t.Fatalf("whitespace-only appId should be deleted, got %#v", gotBlank)
	}

	// Flat JSONL meta line trimmed while preserving turn line.
	gotFlat, err := os.ReadFile(flatPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotFlat), `"appId":"flat-id"`) {
		t.Fatalf("flat JSONL meta appId not trimmed:\n%s", gotFlat)
	}
	if !strings.Contains(string(gotFlat), `"kind":"turn"`) {
		t.Fatalf("flat JSONL turn line lost:\n%s", gotFlat)
	}

	// Idempotency: second Migrate returns 0 applied migrations.
	applied2, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if len(applied2) != 0 {
		t.Fatalf("second Migrate applied = %v, want empty", applied2)
	}

	// Re-running applyV9 + verifyV9 must perform zero file rewrites.
	mtimesBefore := map[string]time.Time{}
	if err := filepath.Walk(slotDir, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() {
			return walkErr
		}
		if err := os.Chtimes(p, past, past); err != nil {
			return err
		}
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(slotDir, p)
		mtimesBefore[rel] = st.ModTime()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := applyV9(slotDir); err != nil {
		t.Fatalf("second applyV9 failed: %v", err)
	}
	if err := verifyV9(slotDir); err != nil {
		t.Fatalf("second verifyV9 failed: %v", err)
	}
	for rel, beforeTime := range mtimesBefore {
		st, err := os.Stat(filepath.Join(slotDir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(beforeTime) {
			t.Fatalf("idempotent applyV9 rewrote %s (%v -> %v)", rel, beforeTime, st.ModTime())
		}
	}
}

func TestMigrateV9FreshSlotBaselineStampsV9(t *testing.T) {
	t.Parallel()
	slotDir := t.TempDir()

	applied, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("fresh Migrate failed: %v", err)
	}
	if CurrentVersion != 9 {
		t.Fatalf("CurrentVersion = %d, want 9", CurrentVersion)
	}
	if len(applied) != 1 || applied[0] != CurrentVersion {
		t.Fatalf("fresh applied = %v, want [%d]", applied, CurrentVersion)
	}
	if v, err := StoredVersion(slotDir); err != nil || v != CurrentVersion {
		t.Fatalf("StoredVersion = %d (err=%v), want %d", v, err, CurrentVersion)
	}
	// Second Migrate is a no-op.
	applied2, err := Migrate(slotDir)
	if err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if len(applied2) != 0 {
		t.Fatalf("second Migrate applied = %v, want empty", applied2)
	}
}

func TestV9HardlinkSafetyAcrossSiblingSlots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	slotA := filepath.Join(root, "slotA")
	slotB := filepath.Join(root, "slotB")

	sessDir := filepath.Join(slotA, "sessions", "s1")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "meta.json"), []byte(`{"id":"s1","appId":"  my-app  "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotA, "sessions", "flat.jsonl"), []byte(`{"v":1,"kind":"meta","id":"flat","appId":"  flat-app  "}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hardlinkTree(t, slotA, slotB)
	snapBefore := snapshotTree(t, slotA)

	if err := applyV9(slotB); err != nil {
		t.Fatalf("applyV9(slotB): %v", err)
	}
	if err := verifyV9(slotB); err != nil {
		t.Fatalf("verifyV9(slotB): %v", err)
	}

	snapAfter := snapshotTree(t, slotA)
	for rel, orig := range snapBefore {
		if !bytes.Equal(orig, snapAfter[rel]) {
			t.Fatalf("hardlink mutation detected in sibling slotA file %s", rel)
		}
	}
}

func TestVerifyV9ChecksAppsDirAndMalformedAppID(t *testing.T) {
	t.Parallel()

	t.Run("missing apps dir", func(t *testing.T) {
		t.Parallel()
		slotDir := t.TempDir()
		if err := verifyV9(slotDir); err == nil {
			t.Fatal("verifyV9 must fail when apps directory is missing")
		}
	})

	t.Run("apps path is regular file", func(t *testing.T) {
		t.Parallel()
		slotDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(slotDir, "apps"), []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyV9(slotDir); err == nil {
			t.Fatal("verifyV9 must fail when apps path is a file")
		}
	})

	t.Run("unmigrated whitespace appId rejected until applyV9", func(t *testing.T) {
		t.Parallel()
		slotDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(slotDir, "apps"), 0o700); err != nil {
			t.Fatal(err)
		}
		sessDir := filepath.Join(slotDir, "sessions", "s1")
		if err := os.MkdirAll(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sessDir, "meta.json"), []byte(`{"id":"s1","appId":" spaced "}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyV9(slotDir); err == nil {
			t.Fatal("verifyV9 must reject untrimmed appId in v2 meta.json")
		}
		if err := applyV9(slotDir); err != nil {
			t.Fatalf("applyV9 failed: %v", err)
		}
		if err := verifyV9(slotDir); err != nil {
			t.Fatalf("verifyV9 failed after applyV9: %v", err)
		}
	})
}
