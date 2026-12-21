package apps

import (
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
)

//go:embed all:builtin_apps
var builtinAppsFS embed.FS

// canonicalBuiltinOrder pins the presentation order for flagship built-in apps
// while allowing additional embedded builtin_apps/<id>/ directories to be discovered.
var canonicalBuiltinOrder = []string{"files", "terminal"}

var builtinDismissMu sync.Mutex

type builtinsMetaFile struct {
	Dismissed []string `json:"dismissed,omitempty"`
}

// BuiltinAppIDs returns the IDs of all embedded built-in Personal Apps whose
// manifest.json is present in the binary.
func BuiltinAppIDs() []string {
	seen := make(map[string]struct{})
	var ids []string

	hasManifest := func(id string) bool {
		if ValidateAppID(id) != nil {
			return false
		}
		info, err := fs.Stat(builtinAppsFS, path.Join("builtin_apps", id, "manifest.json"))
		return err == nil && !info.IsDir()
	}

	for _, id := range canonicalBuiltinOrder {
		if hasManifest(id) {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}

	entries, err := fs.ReadDir(builtinAppsFS, "builtin_apps")
	if err == nil {
		var extra []string
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			id := entry.Name()
			if _, ok := seen[id]; ok {
				continue
			}
			if hasManifest(id) {
				seen[id] = struct{}{}
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		ids = append(ids, extra...)
	}

	return ids
}

// IsBuiltinAppID reports whether id matches an embedded built-in Personal App.
func IsBuiltinAppID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, bid := range BuiltinAppIDs() {
		if bid == id {
			return true
		}
	}
	return false
}

// LoadBuiltinFiles returns every embedded file for built-in app id (keyed by
// clean relative POSIX path such as "manifest.json", "icon.svg",
// "backend/server.js", "frontend/App.tsx") along with a deterministic SHA-256
// content build hash matching the daemon's build-hash format.
func LoadBuiltinFiles(id string) (map[string][]byte, string, error) {
	if err := ValidateAppID(id); err != nil {
		return nil, "", err
	}
	if !IsBuiltinAppID(id) {
		return nil, "", fmt.Errorf("unknown built-in app %q", id)
	}

	root := path.Join("builtin_apps", id)
	files := make(map[string][]byte)
	err := fs.WalkDir(builtinAppsFS, root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(p, root+"/")
		if rel == "" || rel == p {
			return nil
		}
		cleaned := path.Clean(rel)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return fmt.Errorf("invalid embedded path %q in built-in app %q", rel, id)
		}
		raw, rerr := fs.ReadFile(builtinAppsFS, p)
		if rerr != nil {
			return rerr
		}
		cp := make([]byte, len(raw))
		copy(cp, raw)
		files[cleaned] = cp
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if _, ok := files["manifest.json"]; !ok {
		return nil, "", fmt.Errorf("built-in app %q is missing manifest.json", id)
	}

	return files, computeBuiltinBuildHash(files), nil
}

// computeBuiltinBuildHash matches cmd/daemon's computeAppBuildHash ordering:
// manifest.json, icon.svg (if present), sorted frontend/**, sorted backend/**.
func computeBuiltinBuildHash(files map[string][]byte) string {
	h := sha256.New()
	add := func(rel string) {
		raw, ok := files[rel]
		if !ok {
			return
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	add("manifest.json")
	add("icon.svg")

	for _, prefix := range []string{"frontend/", "backend/"} {
		var sub []string
		for rel := range files {
			if strings.HasPrefix(rel, prefix) {
				sub = append(sub, rel)
			}
		}
		sort.Strings(sub)
		for _, rel := range sub {
			add(rel)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func builtinsMetaPath(store *Store) string {
	if store == nil {
		return ""
	}
	return filepath.Join(store.AppsDir(), ".meta-builtins.json")
}

func readBuiltinsMetaLocked(store *Store) builtinsMetaFile {
	p := builtinsMetaPath(store)
	if p == "" {
		return builtinsMetaFile{}
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return builtinsMetaFile{}
	}
	var meta builtinsMetaFile
	if err := json.Unmarshal(raw, &meta); err != nil {
		return builtinsMetaFile{}
	}
	return meta
}

// IsBuiltinDismissed reports whether the user has explicitly deleted built-in
// app id so the daemon will not re-materialize it on subsequent boots.
func IsBuiltinDismissed(store *Store, id string) bool {
	if store == nil || strings.TrimSpace(id) == "" {
		return false
	}
	builtinDismissMu.Lock()
	defer builtinDismissMu.Unlock()
	meta := readBuiltinsMetaLocked(store)
	for _, d := range meta.Dismissed {
		if d == id {
			return true
		}
	}
	return false
}

// MarkBuiltinDismissed atomically records built-in app id as dismissed in
// <appsDir>/.meta-builtins.json so it stays deleted across restarts.
func MarkBuiltinDismissed(store *Store, id string) error {
	if store == nil {
		return errors.New("app store is required")
	}
	if err := ValidateAppID(id); err != nil {
		return err
	}
	builtinDismissMu.Lock()
	defer builtinDismissMu.Unlock()

	if err := os.MkdirAll(store.AppsDir(), 0o700); err != nil {
		return fmt.Errorf("create apps directory: %w", err)
	}
	meta := readBuiltinsMetaLocked(store)
	for _, d := range meta.Dismissed {
		if d == id {
			return nil
		}
	}
	meta.Dismissed = append(meta.Dismissed, id)
	sort.Strings(meta.Dismissed)
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(builtinsMetaPath(store), raw)
}

// SnapshotCurrent captures manifest.json, icon.svg, frontend/**, and backend/**
// into .meta/snapshots/current/ atomically so future AI edits rotate the
// pristine build into last-good for rollback.
func (s *Store) SnapshotCurrent(appID string) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(appDir, "manifest.json")); err != nil {
		return err
	}

	snapshotsDir := filepath.Join(appDir, ".meta", "snapshots")
	if err := os.MkdirAll(snapshotsDir, 0o700); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	stageDir := filepath.Join(snapshotsDir, ".stage-cur-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	if err := durable.Copy(filepath.Join(appDir, "manifest.json"), filepath.Join(stageDir, "manifest.json")); err != nil {
		return fmt.Errorf("snapshot manifest.json: %w", err)
	}
	if _, err := os.Stat(filepath.Join(appDir, "icon.svg")); err == nil {
		if err := durable.Copy(filepath.Join(appDir, "icon.svg"), filepath.Join(stageDir, "icon.svg")); err != nil {
			return fmt.Errorf("snapshot icon.svg: %w", err)
		}
	}
	for _, sub := range []string{"frontend", "backend"} {
		srcSub := filepath.Join(appDir, sub)
		dstSub := filepath.Join(stageDir, sub)
		if err := os.MkdirAll(dstSub, 0o700); err != nil {
			return err
		}
		if err := copyTreeDurable(srcSub, dstSub); err != nil {
			return fmt.Errorf("snapshot %s: %w", sub, err)
		}
	}

	finalDir := filepath.Join(snapshotsDir, "current")
	backupDir := filepath.Join(snapshotsDir, ".prev-cur-"+hex.EncodeToString(rnd[:]))
	hadPrev := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return fmt.Errorf("rotate old current snapshot: %w", err)
		}
		hadPrev = true
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if hadPrev {
			_ = os.Rename(backupDir, finalDir)
		}
		return fmt.Errorf("publish current snapshot: %w", err)
	}
	if hadPrev {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// writeBuiltinSnapshot stages manifest.json, icon.svg, frontend/**, and
// backend/** directly from the in-memory embedded files map into
// <appDir>/.meta/snapshots/<snapName> atomically so snapshots can be written
// before <appDir>/manifest.json commits the materialization.
func writeBuiltinSnapshot(appDir, snapName string, files map[string][]byte) error {
	snapshotsDir := filepath.Join(appDir, ".meta", "snapshots")
	if err := os.MkdirAll(snapshotsDir, 0o700); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	stageDir := filepath.Join(snapshotsDir, ".stage-"+snapName+"-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	for _, sub := range []string{"frontend", "backend"} {
		if err := os.MkdirAll(filepath.Join(stageDir, sub), 0o700); err != nil {
			return err
		}
	}

	relPaths := make([]string, 0, len(files))
	for rel := range files {
		if rel == "manifest.json" || rel == "icon.svg" ||
			strings.HasPrefix(rel, "frontend/") || strings.HasPrefix(rel, "backend/") {
			relPaths = append(relPaths, rel)
		}
	}
	sort.Strings(relPaths)
	for _, rel := range relPaths {
		dst := filepath.Join(stageDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := durable.Write(dst, files[rel]); err != nil {
			return fmt.Errorf("snapshot %s %q: %w", snapName, rel, err)
		}
	}

	finalDir := filepath.Join(snapshotsDir, snapName)
	backupDir := filepath.Join(snapshotsDir, ".prev-"+snapName+"-"+hex.EncodeToString(rnd[:]))
	hadPrev := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return fmt.Errorf("rotate old %s snapshot: %w", snapName, err)
		}
		hadPrev = true
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if hadPrev {
			_ = os.Rename(backupDir, finalDir)
		}
		return fmt.Errorf("publish %s snapshot: %w", snapName, err)
	}
	if hadPrev {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// EnsureBuiltinOnDisk materializes an embedded built-in app into store if it
// has neither been dismissed nor already materialized on disk. Existing user
// modifications are never overwritten. Optional purgeSession callbacks are
// invoked during rollback cleanup if materialization fails after createSession
// succeeds. Returns (true, nil) when materialized.
func EnsureBuiltinOnDisk(store *Store, id string, createSession func(appDir, title string) (string, error), purgeSession ...func(sessionID string)) (bool, error) {
	if store == nil {
		return false, errors.New("app store is required")
	}
	if err := ValidateAppID(id); err != nil {
		return false, err
	}
	if !IsBuiltinAppID(id) {
		return false, fmt.Errorf("unknown built-in app %q", id)
	}
	if IsBuiltinDismissed(store, id) {
		return false, nil
	}

	appDir, err := store.AppDir(id)
	if err != nil {
		return false, err
	}
	manifestPath := filepath.Join(appDir, "manifest.json")
	if _, statErr := os.Stat(manifestPath); statErr == nil {
		return false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, fmt.Errorf("stat built-in manifest %q: %w", id, statErr)
	}

	files, buildHash, err := LoadBuiltinFiles(id)
	if err != nil {
		return false, err
	}

	var manifest AppManifest
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		return false, fmt.Errorf("parse built-in manifest %q: %w", id, err)
	}
	if err := ValidateManifest(&manifest); err != nil {
		return false, fmt.Errorf("validate built-in manifest %q: %w", id, err)
	}
	if manifest.ID != id {
		return false, fmt.Errorf("built-in manifest id %q does not match directory %q", manifest.ID, id)
	}
	if rawIcon, ok := files["icon.svg"]; ok {
		if _, err := ValidateAndSanitizeIconSVG(string(rawIcon)); err != nil {
			return false, fmt.Errorf("validate built-in icon %q: %w", id, err)
		}
	}

	createdDir := false
	if _, statErr := os.Stat(appDir); errors.Is(statErr, os.ErrNotExist) {
		createdDir = true
	} else if statErr != nil {
		return false, fmt.Errorf("stat built-in app dir %q: %w", id, statErr)
	}

	var sessionID string
	cleanup := func() {
		if sessionID != "" {
			for _, fn := range purgeSession {
				if fn != nil {
					fn(sessionID)
				}
			}
		}
		if createdDir {
			_ = os.RemoveAll(appDir)
		}
	}

	for _, sub := range []string{
		filepath.Join(appDir, "frontend"),
		filepath.Join(appDir, "backend"),
		filepath.Join(appDir, "data", "files"),
		filepath.Join(appDir, "data", "logs"),
		filepath.Join(appDir, ".meta"),
	} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			cleanup()
			return false, fmt.Errorf("create built-in app dir %s: %w", sub, err)
		}
	}

	// Write non-manifest files, .meta/state.json, and snapshots BEFORE writing
	// manifest.json so manifest.json is the true final atomic commit marker.
	relPaths := make([]string, 0, len(files))
	for rel := range files {
		if rel == "manifest.json" {
			continue
		}
		relPaths = append(relPaths, rel)
	}
	sort.Strings(relPaths)

	for _, rel := range relPaths {
		dst, serr := store.SafeSubPath(id, strings.Split(rel, "/")...)
		if serr != nil {
			cleanup()
			return false, fmt.Errorf("invalid built-in file %q: %w", rel, serr)
		}
		if err := durable.Write(dst, files[rel]); err != nil {
			cleanup()
			return false, fmt.Errorf("write built-in file %q: %w", rel, err)
		}
	}

	if createSession != nil {
		sessionID, err = createSession(appDir, manifest.Name)
		if err != nil {
			cleanup()
			return false, fmt.Errorf("create built-in app builder session for %q: %w", id, err)
		}
	}

	now := time.Now().UnixMilli()
	state := AppState{
		SessionID:           sessionID,
		Phase:               PhaseReady,
		GrantedCapabilities: manifest.Capabilities,
		BuildHash:           buildHash,
		BuildProgress: &AppBuildProgress{
			Stage:     BuildStageReady,
			Label:     "Your app is ready",
			Percent:   100,
			UpdatedAt: now,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := store.SaveState(id, state); err != nil {
		cleanup()
		return false, fmt.Errorf("save built-in app state %q: %w", id, err)
	}

	if err := writeBuiltinSnapshot(appDir, "current", files); err != nil {
		cleanup()
		return false, fmt.Errorf("snapshot current built-in %q: %w", id, err)
	}
	if err := writeBuiltinSnapshot(appDir, "last-good", files); err != nil {
		cleanup()
		return false, fmt.Errorf("snapshot last-good built-in %q: %w", id, err)
	}

	if err := durable.Write(manifestPath, files["manifest.json"]); err != nil {
		cleanup()
		return false, fmt.Errorf("write built-in manifest %q: %w", id, err)
	}

	return true, nil
}
