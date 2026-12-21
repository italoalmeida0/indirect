package apps

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
)

const (
	MaxFrontendBundleBytes = 2 << 20 // 2 MiB
	MaxLogBytes            = 2 << 20 // 2 MiB
	logTrimTargetBytes     = 1 << 20 // keep newest ~1 MiB on rotation
)

var allowedFrontendExts = map[string]bool{
	".ts":   true,
	".tsx":  true,
	".js":   true,
	".jsx":  true,
	".css":  true,
	".json": true,
}

// Store manages the on-disk Personal Apps layout under <slotDir>/apps/<appId>/.
type Store struct {
	slotDir string
	appsDir string

	logMuMapMu sync.Mutex
	logLocks   map[string]*sync.Mutex
}

// NewStore creates a Store rooted at <slotDir>/apps.
func NewStore(slotDir string) *Store {
	cleanSlot := filepath.Clean(slotDir)
	return &Store{
		slotDir:  cleanSlot,
		appsDir:  filepath.Join(cleanSlot, "apps"),
		logLocks: make(map[string]*sync.Mutex),
	}
}

// AppsDir returns the root directory containing all Personal Apps.
func (s *Store) AppsDir() string {
	return s.appsDir
}

// AppDir validates appID and returns its path-traversal-safe directory.
func (s *Store) AppDir(appID string) (string, error) {
	if err := ValidateAppID(appID); err != nil {
		return "", err
	}
	dir := filepath.Join(s.appsDir, appID)
	if !isUnderPath(s.appsDir, dir) || filepath.Dir(dir) != s.appsDir {
		return "", fmt.Errorf("invalid app path for %q", appID)
	}
	return dir, nil
}

// SafeSubPath resolves relative segments strictly inside an app directory.
func (s *Store) SafeSubPath(appID string, relParts ...string) (string, error) {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return "", err
	}
	parts := append([]string{appDir}, relParts...)
	for _, p := range relParts {
		if strings.ContainsRune(p, '\x00') || filepath.IsAbs(p) {
			return "", fmt.Errorf("invalid relative path segment %q", p)
		}
	}
	joined := filepath.Clean(filepath.Join(parts...))
	if !isUnderPath(appDir, joined) {
		return "", fmt.Errorf("path escapes app directory %q", appID)
	}
	return joined, nil
}

func (s *Store) logMutex(appID string) *sync.Mutex {
	s.logMuMapMu.Lock()
	defer s.logMuMapMu.Unlock()
	m := s.logLocks[appID]
	if m == nil {
		m = &sync.Mutex{}
		s.logLocks[appID] = m
	}
	return m
}

// CreateApp validates manifest (and optional iconSVG), creates the app folder
// layout on disk using atomic writes, and returns the created AppRecord.
func (s *Store) CreateApp(manifest AppManifest, iconSVG string, sessionID string) (*AppRecord, error) {
	if err := ValidateManifest(&manifest); err != nil {
		return nil, err
	}
	var cleanSVG string
	if strings.TrimSpace(iconSVG) != "" {
		var err error
		cleanSVG, err = ValidateAndSanitizeIconSVG(iconSVG)
		if err != nil {
			return nil, err
		}
	}

	appDir, err := s.AppDir(manifest.ID)
	if err != nil {
		return nil, err
	}
	if _, statErr := os.Stat(appDir); statErr == nil {
		return nil, fmt.Errorf("app %q: %w", manifest.ID, os.ErrExist)
	}

	for _, sub := range []string{
		filepath.Join(appDir, "frontend"),
		filepath.Join(appDir, "backend"),
		filepath.Join(appDir, "data", "files"),
		filepath.Join(appDir, "data", "logs"),
		filepath.Join(appDir, ".meta"),
	} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			_ = os.RemoveAll(appDir)
			return nil, fmt.Errorf("create app directory %s: %w", sub, err)
		}
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = os.RemoveAll(appDir)
		return nil, err
	}
	if err := durable.Write(filepath.Join(appDir, "manifest.json"), manifestBytes); err != nil {
		_ = os.RemoveAll(appDir)
		return nil, err
	}

	if cleanSVG != "" {
		if err := durable.Write(filepath.Join(appDir, "icon.svg"), []byte(cleanSVG)); err != nil {
			_ = os.RemoveAll(appDir)
			return nil, err
		}
	}

	now := time.Now().UnixMilli()
	state := AppState{
		SessionID: sessionID,
		Phase:     PhaseDraft,
		CreatedAt: now,
		UpdatedAt: now,
	}
	stateBytes, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		_ = os.RemoveAll(appDir)
		return nil, err
	}
	if err := durable.Write(filepath.Join(appDir, ".meta", "state.json"), stateBytes); err != nil {
		_ = os.RemoveAll(appDir)
		return nil, err
	}

	return s.LoadApp(manifest.ID)
}

// LoadApp reads an app's manifest, icon, and metadata state into an AppRecord.
func (s *Store) LoadApp(appID string) (*AppRecord, error) {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return nil, err
	}
	rawManifest, err := os.ReadFile(filepath.Join(appDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var manifest AppManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest.json for %q: %w", appID, err)
	}
	if err := ValidateManifest(&manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest.json for %q: %w", appID, err)
	}

	var state AppState
	if rawState, serr := os.ReadFile(filepath.Join(appDir, ".meta", "state.json")); serr == nil {
		_ = json.Unmarshal(rawState, &state)
	}
	if state.Phase == "" {
		state.Phase = PhaseDraft
	}
	_ = NormalizeCapabilities(&state.GrantedCapabilities)

	iconPath := filepath.Join(appDir, filepath.FromSlash(manifest.Icon))
	var iconSVG string
	if isUnderPath(appDir, iconPath) {
		appReal, aerr := canonicalOrParent(appDir)
		iconReal, ierr := canonicalOrParent(iconPath)
		if aerr == nil && ierr == nil && isUnderPath(appReal, iconReal) {
			if fi, lerr := os.Lstat(iconPath); lerr == nil && fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 && fi.Size() <= MaxIconSVGBytes {
				if f, oerr := os.Open(iconPath); oerr == nil {
					rawIcon, rerr := io.ReadAll(io.LimitReader(f, MaxIconSVGBytes+1))
					_ = f.Close()
					if rerr == nil && len(rawIcon) <= MaxIconSVGBytes {
						if cleanSVG, verr := ValidateAndSanitizeIconSVG(string(rawIcon)); verr == nil {
							iconSVG = cleanSVG
						}
					}
				}
			}
		}
	}

	hasSnapshot := false
	if _, serr := os.Stat(filepath.Join(appDir, ".meta", "snapshots", "last-good", "manifest.json")); serr == nil {
		hasSnapshot = true
	}

	hasBackend := manifest.Backend.Mode != BackendNone && manifest.Backend.Mode != ""
	pendingApproval := CapabilitiesRequireApproval(manifest.Capabilities, state.GrantedCapabilities)

	return &AppRecord{
		ID:                  manifest.ID,
		Manifest:            manifest,
		IconSvg:             iconSVG,
		SessionID:           state.SessionID,
		Phase:               state.Phase,
		BuildProgress:       state.BuildProgress,
		GrantedCapabilities: state.GrantedCapabilities,
		BuildHash:           state.BuildHash,
		CreatedAt:           state.CreatedAt,
		UpdatedAt:           state.UpdatedAt,
		LastOpenedAt:        state.LastOpenedAt,
		HasBackend:          hasBackend,
		RuntimeStatus:       RuntimeIdle,
		PendingApproval:     pendingApproval,
		HasSnapshot:         hasSnapshot,
	}, nil
}

// ListApps loads all valid apps under <slotDir>/apps, sorted by UpdatedAt desc then ID asc.
func (s *Store) ListApps() ([]*AppRecord, error) {
	entries, err := os.ReadDir(s.appsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []*AppRecord{}, nil
		}
		return nil, err
	}
	records := make([]*AppRecord, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if ValidateAppID(id) != nil {
			continue
		}
		rec, err := s.LoadApp(id)
		if err != nil {
			continue
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].UpdatedAt != records[j].UpdatedAt {
			return records[i].UpdatedAt > records[j].UpdatedAt
		}
		return records[i].ID < records[j].ID
	})
	return records, nil
}

// SaveManifest validates and atomically writes manifest.json.
func (s *Store) SaveManifest(appID string, manifest AppManifest) error {
	if err := ValidateManifest(&manifest); err != nil {
		return err
	}
	if manifest.ID != appID {
		return fmt.Errorf("manifest.id %q does not match target app %q", manifest.ID, appID)
	}
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(appDir); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(filepath.Join(appDir, "manifest.json"), raw)
}

// SaveIconSVG validates, sanitizes, and atomically writes icon.svg.
func (s *Store) SaveIconSVG(appID string, svg string) (string, error) {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(appDir); err != nil {
		return "", err
	}
	clean, err := ValidateAndSanitizeIconSVG(svg)
	if err != nil {
		return "", err
	}
	if err := durable.Write(filepath.Join(appDir, "icon.svg"), []byte(clean)); err != nil {
		return "", err
	}
	return clean, nil
}

// SaveState atomically persists .meta/state.json.
func (s *Store) SaveState(appID string, state AppState) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(appDir); err != nil {
		return err
	}
	if err := NormalizeCapabilities(&state.GrantedCapabilities); err != nil {
		return err
	}
	if state.Phase == "" {
		state.Phase = PhaseDraft
	}
	now := time.Now().UnixMilli()
	if state.CreatedAt == 0 {
		state.CreatedAt = now
	}
	state.UpdatedAt = now
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(filepath.Join(appDir, ".meta", "state.json"), raw)
}

// DeleteApp removes an app directory completely, retrying briefly on transient
// Windows handle-release races right after a child worker exits.
func (s *Store) DeleteApp(appID string) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(appDir); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		if err := os.RemoveAll(appDir); err == nil || os.IsNotExist(err) {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(time.Duration(attempt+1) * 40 * time.Millisecond)
	}
	return lastErr
}

// ResetAppData clears the app's local DB, WAL, files, and logs while keeping
// manifest, icon, frontend, backend, and metadata intact.
func (s *Store) ResetAppData(appID string) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(appDir); err != nil {
		return err
	}
	mu := s.logMutex(appID)
	mu.Lock()
	defer mu.Unlock()

	dataDir := filepath.Join(appDir, "data")
	if err := os.RemoveAll(dataDir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "files"), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "logs"), 0o700); err != nil {
		return err
	}
	return nil
}

// SnapshotLastGood captures an immutable snapshot of manifest.json, icon.svg,
// frontend/**, and backend/** into .meta/snapshots/last-good/.
func (s *Store) SnapshotLastGood(appID string) error {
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
	stageDir := filepath.Join(snapshotsDir, ".stage-"+hex.EncodeToString(rnd[:]))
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

	finalDir := filepath.Join(snapshotsDir, "last-good")
	backupDir := filepath.Join(snapshotsDir, ".prev-"+hex.EncodeToString(rnd[:]))
	hadPrev := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return fmt.Errorf("rotate old snapshot: %w", err)
		}
		hadPrev = true
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if hadPrev {
			_ = os.Rename(backupDir, finalDir)
		}
		return fmt.Errorf("publish snapshot: %w", err)
	}
	if hadPrev {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// RollbackLastGood restores manifest.json, icon.svg, frontend/**, and backend/**
// from .meta/snapshots/last-good/ without modifying data/ or .meta/.
func (s *Store) RollbackLastGood(appID string) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	snapDir := filepath.Join(appDir, ".meta", "snapshots", "last-good")
	if _, err := os.Stat(filepath.Join(snapDir, "manifest.json")); err != nil {
		return fmt.Errorf("no last-good snapshot for %q: %w", appID, err)
	}

	if err := durable.Copy(filepath.Join(snapDir, "manifest.json"), filepath.Join(appDir, "manifest.json")); err != nil {
		return fmt.Errorf("restore manifest.json: %w", err)
	}
	if _, err := os.Stat(filepath.Join(snapDir, "icon.svg")); err == nil {
		if err := durable.Copy(filepath.Join(snapDir, "icon.svg"), filepath.Join(appDir, "icon.svg")); err != nil {
			return fmt.Errorf("restore icon.svg: %w", err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(filepath.Join(appDir, "icon.svg"))
	}

	for _, sub := range []string{"frontend", "backend"} {
		targetDir := filepath.Join(appDir, sub)
		srcDir := filepath.Join(snapDir, sub)
		if err := os.RemoveAll(targetDir); err != nil {
			return fmt.Errorf("clear %s for rollback: %w", sub, err)
		}
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			return err
		}
		if err := copyTreeDurable(srcDir, targetDir); err != nil {
			return fmt.Errorf("restore %s: %w", sub, err)
		}
	}
	return nil
}

func copyTreeDurable(srcRoot, dstRoot string) error {
	info, err := os.Stat(srcRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", srcRoot)
	}
	canonicalSrc, err := canonicalOrParent(srcRoot)
	if err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink inside app bundle: %s", p)
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		realP, err := canonicalOrParent(p)
		if err != nil || !isUnderPath(canonicalSrc, realP) {
			return fmt.Errorf("path escapes bundle root: %s", p)
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		return durable.Copy(p, dst)
	})
}

// ReadFrontendBundle reads all .ts/.tsx/.js/.jsx/.css files under <appDir>/frontend/
// up to a 2 MiB total size budget.
func (s *Store) ReadFrontendBundle(appID string) (*FrontendBundle, error) {
	rec, err := s.LoadApp(appID)
	if err != nil {
		return nil, err
	}
	appDir, err := s.AppDir(appID)
	if err != nil {
		return nil, err
	}
	frontendDir := filepath.Join(appDir, "frontend")
	files := make(map[string]string)

	if _, err := os.Stat(frontendDir); errors.Is(err, os.ErrNotExist) {
		return &FrontendBundle{Entry: rec.Manifest.Frontend.Entry, Files: files}, nil
	}
	canonicalRoot, err := canonicalOrParent(frontendDir)
	if err != nil {
		return nil, err
	}

	var totalBytes int64
	err = filepath.WalkDir(frontendDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink not permitted in frontend bundle: %s", p)
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !allowedFrontendExts[ext] {
			return nil
		}
		realP, err := canonicalOrParent(p)
		if err != nil || !isUnderPath(canonicalRoot, realP) {
			return fmt.Errorf("frontend file escapes root: %s", p)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if totalBytes+fi.Size() > MaxFrontendBundleBytes {
			return fmt.Errorf("frontend bundle exceeds %d byte limit", MaxFrontendBundleBytes)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		totalBytes += int64(len(raw))
		if totalBytes > MaxFrontendBundleBytes {
			return fmt.Errorf("frontend bundle exceeds %d byte limit", MaxFrontendBundleBytes)
		}
		rel, err := filepath.Rel(frontendDir, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &FrontendBundle{
		Entry: rec.Manifest.Frontend.Entry,
		Files: files,
	}, nil
}

// AppendLog appends one structured LogLine to <appDir>/data/logs/server.log,
// rotating atomically whenever the log exceeds MaxLogBytes (2 MiB).
func (s *Store) AppendLog(appID string, line LogLine) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	if line.TS == 0 {
		line.TS = time.Now().UnixMilli()
	}
	if line.Level == "" {
		line.Level = "info"
	}
	if len(line.Message) > 64*1024 {
		line.Message = line.Message[:64*1024] + "...(truncated)"
	}

	b, err := json.Marshal(line)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	mu := s.logMutex(appID)
	mu.Lock()
	defer mu.Unlock()

	// Do not resurrect deleted app directories if a late log arrives after DeleteApp.
	if _, serr := os.Stat(filepath.Join(appDir, "manifest.json")); serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return nil
		}
		return serr
	}

	logDir := filepath.Join(appDir, "data", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(logDir, "server.log")

	var curSize int64
	if fi, serr := os.Stat(logPath); serr == nil {
		curSize = fi.Size()
	}

	if curSize+int64(len(b)) > MaxLogBytes {
		existing, _ := os.ReadFile(logPath)
		combined := append(existing, b...)
		if len(combined) > logTrimTargetBytes {
			cut := combined[len(combined)-logTrimTargetBytes:]
			if nl := bytes.IndexByte(cut, '\n'); nl >= 0 && nl+1 < len(cut) {
				cut = cut[nl+1:]
			}
			combined = cut
		}
		return durable.Write(logPath, combined)
	}

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ReadLogs returns the newest `limit` structured LogLines from server.log
// (all parsed lines when limit <= 0).
func (s *Store) ReadLogs(appID string, limit int) ([]LogLine, error) {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return nil, err
	}
	mu := s.logMutex(appID)
	mu.Lock()
	defer mu.Unlock()

	logPath := filepath.Join(appDir, "data", "logs", "server.log")
	f, err := os.Open(logPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []LogLine{}, nil
		}
		return nil, err
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	var lines []LogLine
	for {
		raw, rerr := reader.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		trimmed := bytesTrimSpace(raw)
		if len(trimmed) > 0 {
			var ll LogLine
			if json.Unmarshal(trimmed, &ll) == nil {
				lines = append(lines, ll)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
	}
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	if lines == nil {
		lines = []LogLine{}
	}
	return lines, nil
}

// ClearLogs truncates <appDir>/data/logs/server.log atomically.
func (s *Store) ClearLogs(appID string) error {
	appDir, err := s.AppDir(appID)
	if err != nil {
		return err
	}
	mu := s.logMutex(appID)
	mu.Lock()
	defer mu.Unlock()

	logPath := filepath.Join(appDir, "data", "logs", "server.log")
	if _, err := os.Stat(logPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return durable.Write(logPath, nil)
}

func isUnderPath(root, target string) bool {
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	if r == t {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(r, sep) {
		r += sep
	}
	return strings.HasPrefix(t, r)
}
