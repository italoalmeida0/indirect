package sessionstore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSweepPDFCacheAgeLRUActiveGraceAndOrphanTmp(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	slotDir := filepath.Join(rootDir, "slots", "a")
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	hashOldExpired := strings.Repeat("a", 64)
	hashOldActive := strings.Repeat("b", 64)
	hashLRUEvict := strings.Repeat("c", 64)
	hashLRUKeep := strings.Repeat("d", 64)
	hashGraceYoung := strings.Repeat("e", 64)
	hashFallbackManifest := strings.Repeat("f", 64)

	makeCacheEntry := func(hash string, payloadSize int, lastAccess *time.Time, manifestTime time.Time) string {
		dir := filepath.Join(rootDir, "pdf_cache", hash)
		if err := os.MkdirAll(filepath.Join(dir, "pages"), 0o700); err != nil {
			t.Fatal(err)
		}
		payload := bytes.Repeat([]byte("X"), payloadSize)
		pagePath := filepath.Join(dir, "pages", "page-001.png")
		if err := os.WriteFile(pagePath, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		manifestPath := filepath.Join(dir, "integrity.json")
		if err := os.WriteFile(manifestPath, []byte(`{"schemaVersion":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(manifestPath, manifestTime, manifestTime); err != nil {
			t.Fatal(err)
		}
		if lastAccess != nil {
			laPath := filepath.Join(dir, ".last_access")
			if err := os.WriteFile(laPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(laPath, *lastAccess, *lastAccess); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	t40d := now.Add(-40 * 24 * time.Hour)
	t10d := now.Add(-10 * 24 * time.Hour)
	t5d := now.Add(-5 * 24 * time.Hour)
	t2d := now.Add(-2 * 24 * time.Hour)
	t15m := now.Add(-15 * time.Minute)

	dirOldExpired := makeCacheEntry(hashOldExpired, 1000, &t40d, t40d)
	dirOldActive := makeCacheEntry(hashOldActive, 1000, &t40d, t40d)
	dirLRUEvict := makeCacheEntry(hashLRUEvict, 1000, &t10d, t10d)
	dirFallback := makeCacheEntry(hashFallbackManifest, 1000, nil, t5d) // no .last_access -> uses integrity.json mtime (5d)
	dirLRUKeep := makeCacheEntry(hashLRUKeep, 1000, &t2d, t2d)
	dirGraceYoung := makeCacheEntry(hashGraceYoung, 1000, &t15m, t15m)

	// pdf_tmp entries:
	// - orphanOld (3h old) -> sweep!
	// - orphanYoung (20m old) -> keep!
	// - activeStage (3h old, but prefix matches active hash) -> keep!
	tmpDir := filepath.Join(rootDir, "pdf_tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t3h := now.Add(-3 * time.Hour)
	t20m := now.Add(-20 * time.Minute)

	makeTmpDir := func(name string, mod time.Time) string {
		p := filepath.Join(tmpDir, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(p, "stage.bin")
		if err := os.WriteFile(f, bytes.Repeat([]byte("T"), 500), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(f, mod, mod)
		_ = os.Chtimes(p, mod, mod)
		return p
	}
	tmpOrphanOld := makeTmpDir("deadbeef-orphan", t3h)
	tmpOrphanYoung := makeTmpDir("recent-stage", t20m)
	tmpActiveStage := makeTmpDir(hashOldActive+"-inprogress", t3h)

	// Cap at 3500 bytes:
	// After Pass 1 deletes dirOldExpired (>30d), 5 entries remain (~1019 bytes each = ~5095 bytes).
	// Protected: dirOldActive (active), dirGraceYoung (<1h grace) => ~2038 bytes protected.
	// Unprotected sorted oldest-first: dirLRUEvict (10d), dirFallback (5d), dirLRUKeep (2d).
	// Evicting dirLRUEvict and dirFallback brings total to ~3057 bytes <= 3500, keeping dirLRUKeep!
	stats, err := RunDiskGC(context.Background(), rootDir, slotDir, GCPolicy{
		Now:                 now,
		PDFCacheMaxAge:      30 * 24 * time.Hour,
		PDFCacheMaxBytes:    3500,
		PDFCacheGracePeriod: 1 * time.Hour,
		ActivePDFHashes: func() map[string]bool {
			return map[string]bool{hashOldActive: true}
		},
	})
	if err != nil {
		t.Fatalf("RunDiskGC: %v", err)
	}

	mustGone := func(p, reason string) {
		t.Helper()
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s (%s) to be deleted, err=%v", p, reason, err)
		}
	}
	mustExist := func(p, reason string) {
		t.Helper()
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("expected %s (%s) to remain, err=%v", p, reason, err)
		}
	}

	mustGone(dirOldExpired, ">30d expired")
	mustGone(dirLRUEvict, "oldest LRU over cap")
	mustGone(dirFallback, "second-oldest LRU via integrity.json mtime")
	mustExist(dirOldActive, "active in-flight hash")
	mustExist(dirGraceYoung, "<1h grace period")
	mustExist(dirLRUKeep, "newest unprotected entry fitting under cap")

	mustGone(tmpOrphanOld, ">1h orphan pdf_tmp")
	mustExist(tmpOrphanYoung, "<1h pdf_tmp")
	mustExist(tmpActiveStage, "active hash pdf_tmp")

	if stats.DeletedPDFCaches != 3 || stats.DeletedPDFTmps != 1 {
		t.Fatalf("unexpected PDF GC stats: %+v", stats)
	}
	if stats.BytesReclaimed < 3500 {
		t.Fatalf("expected BytesReclaimed >= 3500, got %d", stats.BytesReclaimed)
	}

	// PurgeSessionDisk must NEVER delete pdf_cache!
	if err := PurgeSessionDisk(rootDir, slotDir, "sess_pdf_user"); err != nil {
		t.Fatalf("PurgeSessionDisk: %v", err)
	}
	mustExist(dirLRUKeep, "pdf_cache survives PurgeSessionDisk")
	mustExist(dirGraceYoung, "pdf_cache survives PurgeSessionDisk")
}

func TestSweepPDFCacheSkipsSymlinks(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	outside := t.TempDir()
	now := time.Now().Add(45 * 24 * time.Hour)

	outsideTarget := filepath.Join(outside, "precious")
	if err := os.MkdirAll(outsideTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outsideTarget, "data.txt")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	cacheRoot := filepath.Join(rootDir, "pdf_cache")
	tmpRoot := filepath.Join(rootDir, "pdf_tmp")
	if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	cacheLink := filepath.Join(cacheRoot, strings.Repeat("9", 64))
	tmpLink := filepath.Join(tmpRoot, "linked-tmp")
	if err := os.Symlink(outsideTarget, cacheLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(outsideTarget, tmpLink); err != nil {
		t.Fatal(err)
	}

	stats, err := RunDiskGC(context.Background(), rootDir, "", GCPolicy{
		Now:              now,
		PDFCacheMaxAge:   time.Hour,
		PDFCacheMaxBytes: 1,
	})
	if err != nil {
		t.Fatalf("RunDiskGC: %v", err)
	}
	if stats.DeletedPDFCaches != 0 || stats.DeletedPDFTmps != 0 {
		t.Fatalf("expected symlinks skipped, got stats=%+v", stats)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("external symlink target was harmed: %v", err)
	}
}
