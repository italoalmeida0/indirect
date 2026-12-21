package apps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testGoodIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><rect x="8" y="8" width="112" height="112" rx="28" fill="#2563EB"/><circle cx="64" cy="64" r="28" fill="#FFFFFF"/></svg>`

func TestStore_LifecycleSnapshotRollbackBundleAndLogs(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)

	// Path traversal rejected.
	if _, err := store.AppDir("../escape"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}

	rec, err := store.CreateApp(AppManifest{
		ID:       "habit-tracker",
		Name:     "Habit Tracker",
		Category: CategoryProductivity,
		Backend:  AppBackendSpec{Mode: BackendOnDemand},
		Capabilities: AppCapabilities{
			Storage: true,
			AI:      true,
		},
	}, testGoodIconSVG, "sess-123")
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	if !rec.HasBackend || !rec.PendingApproval || rec.HasSnapshot || rec.SessionID != "sess-123" {
		t.Fatalf("unexpected initial AppRecord flags: %+v", rec)
	}

	// Duplicate create fails.
	if _, err := store.CreateApp(rec.Manifest, testGoodIconSVG, "sess-2"); err == nil {
		t.Fatalf("expected duplicate CreateApp to fail")
	}

	// Populate frontend, backend, and app data.
	appDir, err := store.AppDir("habit-tracker")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("export default () => <div>v1</div>;"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(appDir, "frontend", "components"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "components", "Card.css"), []byte(".card { color: red; }"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "README.md"), []byte("ignored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte("// v1 backend"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "data", "files", "user.txt"), []byte("keep-my-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ReadFrontendBundle includes .tsx/.css and ignores .md.
	bundle, err := store.ReadFrontendBundle("habit-tracker")
	if err != nil {
		t.Fatalf("ReadFrontendBundle: %v", err)
	}
	if bundle.Entry != "App.tsx" || len(bundle.Files) != 2 || bundle.Files["components/Card.css"] != ".card { color: red; }" {
		t.Fatalf("unexpected frontend bundle: %+v", bundle)
	}

	// Snapshot v1, mutate to broken v2, then rollback.
	if err := store.SnapshotLastGood("habit-tracker"); err != nil {
		t.Fatalf("SnapshotLastGood: %v", err)
	}
	loaded, err := store.LoadApp("habit-tracker")
	if err != nil || !loaded.HasSnapshot {
		t.Fatalf("expected HasSnapshot=true after SnapshotLastGood (err=%v)", err)
	}

	mutManifest := loaded.Manifest
	mutManifest.Name = "Broken v2"
	if err := store.SaveManifest("habit-tracker", mutManifest); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte("BROKEN"), 0o600)
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "stray.ts"), []byte("STRAY"), 0o600)
	_ = os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte("BROKEN"), 0o600)

	if err := store.RollbackLastGood("habit-tracker"); err != nil {
		t.Fatalf("RollbackLastGood: %v", err)
	}
	restored, err := store.LoadApp("habit-tracker")
	if err != nil || restored.Manifest.Name != "Habit Tracker" {
		t.Fatalf("manifest not restored: %+v (err=%v)", restored, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(appDir, "frontend", "App.tsx")); string(raw) != "export default () => <div>v1</div>;" {
		t.Fatalf("frontend App.tsx not restored: %q", string(raw))
	}
	if _, err := os.Stat(filepath.Join(appDir, "frontend", "stray.ts")); !os.IsNotExist(err) {
		t.Fatalf("stray file should have been removed during rollback")
	}
	if raw, _ := os.ReadFile(filepath.Join(appDir, "data", "files", "user.txt")); string(raw) != "keep-my-data" {
		t.Fatalf("rollback must preserve data/files")
	}

	// SaveState approves capabilities -> PendingApproval becomes false.
	if err := store.SaveState("habit-tracker", AppState{
		SessionID:           "sess-123",
		Phase:               PhaseReady,
		GrantedCapabilities: restored.Manifest.Capabilities,
	}); err != nil {
		t.Fatal(err)
	}
	approved, err := store.LoadApp("habit-tracker")
	if err != nil || approved.PendingApproval || approved.Phase != PhaseReady {
		t.Fatalf("expected PendingApproval=false and Phase=ready, got %+v", approved)
	}

	// SaveIconSVG rejects emoji SVG.
	if _, err := store.SaveIconSVG("habit-tracker", `<svg viewBox="0 0 128 128"><g id="🔥"/></svg>`); err == nil {
		t.Fatalf("expected emoji icon rejection")
	}

	// Rotating bounded logs.
	for i := 0; i < 60; i++ {
		if err := store.AppendLog("habit-tracker", LogLine{
			Level:   "info",
			Message: strings.Repeat("x", 45000), // ~45 KB * 60 = ~2.7 MB -> triggers rotation
		}); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}
	logPath := filepath.Join(appDir, "data", "logs", "server.log")
	fi, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > MaxLogBytes {
		t.Fatalf("expected server.log <= %d bytes after rotation, got %d", MaxLogBytes, fi.Size())
	}
	logs, err := store.ReadLogs("habit-tracker", 5)
	if err != nil || len(logs) != 5 {
		t.Fatalf("ReadLogs(5) returned %d lines (err=%v)", len(logs), err)
	}
	if err := store.ClearLogs("habit-tracker"); err != nil {
		t.Fatal(err)
	}
	logsAfterClear, err := store.ReadLogs("habit-tracker", 0)
	if err != nil || len(logsAfterClear) != 0 {
		t.Fatalf("expected 0 logs after ClearLogs, got %d", len(logsAfterClear))
	}

	// ResetAppData clears user data while preserving app code/manifest.
	if err := store.ResetAppData("habit-tracker"); err != nil {
		t.Fatalf("ResetAppData: %v", err)
	}
	if _, err := os.Stat(filepath.Join(appDir, "data", "files", "user.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected user.txt removed by ResetAppData")
	}
	if _, err := os.Stat(filepath.Join(appDir, "manifest.json")); err != nil {
		t.Fatalf("ResetAppData must keep manifest.json")
	}

	// ListApps & DeleteApp.
	list, err := store.ListApps()
	if err != nil || len(list) != 1 || list[0].ID != "habit-tracker" {
		t.Fatalf("unexpected ListApps: %+v (err=%v)", list, err)
	}
	if err := store.DeleteApp("habit-tracker"); err != nil {
		t.Fatal(err)
	}
	list2, err := store.ListApps()
	if err != nil || len(list2) != 0 {
		t.Fatalf("expected empty ListApps after delete, got %d", len(list2))
	}
}
