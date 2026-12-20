package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/provider"
)

// Simulates a crash right after writeTurnIndexFile during RewriteSessionRawTurns:
// turn.idx already points to the rewritten segments, but manifest.json still
// holds the transitional union of old + new segments and old segment files (plus
// an unreferenced stray segment file) remain on disk. Re-running
// RewriteSessionRawTurns with a no-op transform MUST finalize manifest.json and
// unlink all dead segment files while keeping subsequent runs strictly idempotent.
func TestRewriteSessionRawTurnsCrashRecoveryFinalizesManifestAndUnlinksOrphans(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := New(slotDir, WithWarmSegmentLimits(8*1024*1024, 1))
	sessionID := "sess-crash-recover"

	oldTS := time.Now().Add(-10 * 24 * time.Hour).Unix()
	nowTS := time.Now().Unix()

	if _, err := store.AppendTurns(sessionID, []TurnWrite{
		{
			TurnSeq:       1,
			CreatedAtUnix: oldTS,
			Messages: []provider.Message{{
				ID:      "m1",
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "legacy_token_cold"}},
			}},
		},
		{
			TurnSeq:       2,
			CreatedAtUnix: nowTS,
			Messages: []provider.Message{{
				ID:      "m2",
				Role:    provider.RoleAssistant,
				Content: []provider.Content{provider.TextBlock{Text: "legacy_token_warm"}},
			}},
		},
	}); err != nil {
		t.Fatalf("AppendTurns: %v", err)
	}
	if err := store.WriteMeta(sessionID, []byte(`{"id":"sess-crash-recover"}`)); err != nil {
		t.Fatalf("WriteMeta: %v", err)
	}
	if aged, err := store.AgeSession(context.Background(), sessionID, AgePolicy{
		HotKeepTurns: 1,
		WarmMaxAge:   time.Hour,
		Now:          time.Now(),
	}); err != nil || aged != 1 {
		t.Fatalf("AgeSession = (%d, %v), want (1, nil)", aged, err)
	}

	sessDir := store.sessionDir(sessionID)
	preManifest, err := readManifestFile(store.manifestPath(sessionID))
	if err != nil {
		t.Fatalf("readManifestFile pre: %v", err)
	}
	if len(preManifest.Segments) != 2 {
		t.Fatalf("expected 2 initial segments, got %+v", preManifest.Segments)
	}
	oldColdSeg := preManifest.Segments[0]
	oldWarmSeg := preManifest.Segments[1]

	// Run a real rewrite so turn.idx switches to new segments (seg 3 & seg 4).
	changed, err := store.RewriteSessionRawTurns(sessionID, func(raw json.RawMessage) (json.RawMessage, bool) {
		if bytes.Contains(raw, []byte("legacy_token_")) {
			return bytes.ReplaceAll(raw, []byte("legacy_token_"), []byte("canon_token_")), true
		}
		return nil, false
	})
	if err != nil || !changed {
		t.Fatalf("initial RewriteSessionRawTurns = (%v, %v), want (true, nil)", changed, err)
	}

	postManifest, err := readManifestFile(store.manifestPath(sessionID))
	if err != nil {
		t.Fatalf("readManifestFile post: %v", err)
	}
	if len(postManifest.Segments) != 2 {
		t.Fatalf("expected 2 post-rewrite segments, got %+v", postManifest.Segments)
	}

	// Simulate crash right after writeTurnIndexFile:
	// 1. Restore transitional manifest.json containing BOTH old and new segments.
	// 2. Recreate the superseded old segment files (cold + warm) on disk.
	// 3. Also drop an extra unreferenced orphan segment file (seg-000099.turns) on disk.
	transitional := Manifest{
		Version:       manifestFormatVersion,
		SessionID:     sessionID,
		NextSegmentID: postManifest.NextSegmentID,
		Segments:      []SegmentMeta{oldColdSeg, postManifest.Segments[0], oldWarmSeg, postManifest.Segments[1]},
		UpdatedAtUnix: postManifest.UpdatedAtUnix,
	}
	if err := writeManifestFile(store.manifestPath(sessionID), transitional); err != nil {
		t.Fatalf("write transitional manifest: %v", err)
	}
	deadFiles := []string{
		filepath.Join(sessDir, coldTurnsFilename(oldColdSeg.ID)),
		filepath.Join(sessDir, coldFrameIndexFilename(oldColdSeg.ID)),
		filepath.Join(sessDir, warmTurnsFilename(oldWarmSeg.ID)),
		filepath.Join(sessDir, warmTurnsFilename(99)),
		filepath.Join(sessDir, coldTurnsFilename(100)),
	}
	for _, p := range deadFiles {
		if err := os.WriteFile(p, []byte("stale-dead-segment"), 0o600); err != nil {
			t.Fatalf("write dead file %s: %v", p, err)
		}
	}

	// Re-run RewriteSessionRawTurns with the same transform (now a no-op on turns).
	changed2, err := store.RewriteSessionRawTurns(sessionID, func(raw json.RawMessage) (json.RawMessage, bool) {
		if bytes.Contains(raw, []byte("legacy_token_")) {
			return bytes.ReplaceAll(raw, []byte("legacy_token_"), []byte("canon_token_")), true
		}
		return nil, false
	})
	if err != nil {
		t.Fatalf("recovery RewriteSessionRawTurns: %v", err)
	}
	if changed2 {
		t.Fatalf("recovery pass had no turn modifications, expected changed=false")
	}

	// Raw manifest.json on disk must now be finalized to ONLY the 2 active segments.
	finalManifest, err := readManifestFile(store.manifestPath(sessionID))
	if err != nil {
		t.Fatalf("readManifestFile final: %v", err)
	}
	if len(finalManifest.Segments) != 2 ||
		finalManifest.Segments[0].ID != postManifest.Segments[0].ID ||
		finalManifest.Segments[1].ID != postManifest.Segments[1].ID {
		t.Fatalf("final manifest segments = %+v, want [%d, %d]", finalManifest.Segments, postManifest.Segments[0].ID, postManifest.Segments[1].ID)
	}
	if finalManifest.NextSegmentID <= 100 {
		t.Fatalf("expected NextSegmentID > 100 after recovering orphan seg 100, got %d", finalManifest.NextSegmentID)
	}

	// All dead/orphaned segment files must be unlinked from disk.
	for _, p := range deadFiles {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("dead segment file %s still exists (err=%v)", filepath.Base(p), err)
		}
	}

	// All turns remain intact and readable.
	msgs, _, err := store.ReadTurnRange(sessionID, 1, 2)
	if err != nil {
		t.Fatalf("ReadTurnRange after recovery: %v", err)
	}
	if len(msgs) != 2 ||
		msgs[0].Content[0].(provider.TextBlock).Text != "canon_token_cold" ||
		msgs[1].Content[0].(provider.TextBlock).Text != "canon_token_warm" {
		t.Fatalf("unexpected turns after recovery: %+v", msgs)
	}

	// Third run must write zero bytes (manifest bytes unchanged).
	manifestBefore, _ := os.ReadFile(store.manifestPath(sessionID))
	if changed3, err := store.RewriteSessionRawTurns(sessionID, func(raw json.RawMessage) (json.RawMessage, bool) {
		return nil, false
	}); err != nil || changed3 {
		t.Fatalf("idempotent pass = (%v, %v), want (false, nil)", changed3, err)
	}
	manifestAfter, _ := os.ReadFile(store.manifestPath(sessionID))
	if !bytes.Equal(manifestBefore, manifestAfter) {
		t.Fatal("idempotent pass unexpectedly rewrote manifest.json")
	}
}
