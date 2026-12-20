package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/plugins"
)

const (
	projectFilesMaxEntries         = 2000
	sessionFileSniffBytes          = 8 * 1024
	sessionFileImageHeaderMaxBytes = 256 * 1024
	sessionFileSingleFrameMaxBytes = 1536 * 1024 // 1.5 MiB
	sessionFileChunkSize           = 1 << 20     // 1 MiB raw (~1.33 MiB base64)
	sessionFileTextMaxBytes        = 4 << 20     // 4 MiB UTF-8 preview ceiling
	sessionFileBinaryMaxBytes      = 100 << 20   // 100 MiB hard binary ceiling
	sessionFileOutboxHighWater     = 16          // max queued frames before pacing
	sessionFileRangeChunkSize       = 256 * 1024        // 256 KiB raw (~341 KiB base64) for low-latency Range streaming
	sessionFileRangeDefaultWindow   = 4 << 20           // 4 MiB default slice for open-ended Range: bytes=N-
	sessionFileRangeMaxWindow       = 8 << 20           // 8 MiB ceiling per single Range response
	sessionFileRangeMaxFullDownload = 256 * 1024 * 1024 // 256 MiB ceiling for non-Range full downloads
)

type projectFileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	RelPath   string `json:"relPath"`
	IsDir     bool   `json:"isDir"`
	Size      int64  `json:"size"`
	ModTimeMs int64  `json:"modTimeMs"`
	Ext       string `json:"ext"`
	Kind      string `json:"kind"`
	Protected bool   `json:"protected"`
}

type projectFilesListing struct {
	Root      string
	RootName  string
	Path      string
	RelPath   string
	Parent    string
	Entries   []projectFileEntry
	Truncated bool
}

type resolvedSessionFile struct {
	EvalTarget  string
	RelPath     string
	RootKind    string
	MatchedRoot string
}

type sessionFileClassification struct {
	Kind       string
	MediaType  string
	IsText     bool
	RasterMIME string
}

// ---- Off-lane file-read queue & cancellation registry ----

func (s *wsServer) enqueueFileRead(fn func(), onBusy func()) {
	s.fileReadMu.Lock()
	if len(s.fileReadQueue) >= tuneDispatchQueue {
		s.fileReadMu.Unlock()
		s.fileReadBusy.Add(1)
		if onBusy != nil {
			onBusy()
		}
		return
	}
	s.fileReadQueue = append(s.fileReadQueue, fn)
	start := !s.fileReadDispatching
	if start {
		s.fileReadDispatching = true
		s.bgWg.Add(1)
	}
	s.fileReadMu.Unlock()
	if start {
		go s.drainFileReadQueue()
	}
}

func (s *wsServer) drainFileReadQueue() {
	defer s.bgWg.Done()
	sem := s.fileReadSemChan()
	for {
		sem <- struct{}{}
		s.fileReadMu.Lock()
		if len(s.fileReadQueue) == 0 {
			s.fileReadDispatching = false
			s.fileReadMu.Unlock()
			<-sem
			return
		}
		fn := s.fileReadQueue[0]
		s.fileReadQueue[0] = nil
		s.fileReadQueue = s.fileReadQueue[1:]
		empty := len(s.fileReadQueue) == 0
		if empty {
			s.fileReadQueue = nil
			s.fileReadDispatching = false
		}
		s.bgWg.Add(1)
		s.fileReadMu.Unlock()

		go func(run func()) {
			defer s.bgWg.Done()
			defer func() { <-sem }()
			run()
		}(fn)

		if empty {
			return
		}
	}
}

func (s *wsServer) registerFileReadCancel(requestID string) (context.Context, uint64) {
	ctx, cancel := context.WithCancel(context.Background())
	s.fileReadCancelMu.Lock()
	if s.fileReadCancels == nil {
		s.fileReadCancels = map[string]fileReadCancelEntry{}
	}
	s.fileReadTokenSeq++
	token := s.fileReadTokenSeq
	key := requestID
	if key == "" {
		key = fmt.Sprintf("\x00anon-%d", token)
	} else if prev, exists := s.fileReadCancels[key]; exists && prev.cancel != nil {
		prev.cancel()
	}
	s.fileReadCancels[key] = fileReadCancelEntry{token: token, cancel: cancel}
	s.fileReadCancelMu.Unlock()
	return ctx, token
}

func (s *wsServer) finishFileReadCancel(requestID string, token uint64) {
	s.fileReadCancelMu.Lock()
	key := requestID
	if key == "" {
		key = fmt.Sprintf("\x00anon-%d", token)
	}
	var cancel context.CancelFunc
	if entry, exists := s.fileReadCancels[key]; exists && entry.token == token {
		cancel = entry.cancel
		delete(s.fileReadCancels, key)
	}
	s.fileReadCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *wsServer) cancelFileRead(requestID string) {
	if s == nil || requestID == "" {
		return
	}
	s.fileReadCancelMu.Lock()
	var cancel context.CancelFunc
	if entry, exists := s.fileReadCancels[requestID]; exists {
		cancel = entry.cancel
		delete(s.fileReadCancels, requestID)
	}
	s.fileReadCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *wsServer) cancelAllFileReads() {
	if s == nil {
		return
	}
	s.fileReadCancelMu.Lock()
	if len(s.fileReadCancels) == 0 {
		s.fileReadCancelMu.Unlock()
		return
	}
	cancels := make([]context.CancelFunc, 0, len(s.fileReadCancels))
	for k, entry := range s.fileReadCancels {
		if entry.cancel != nil {
			cancels = append(cancels, entry.cancel)
		}
		delete(s.fileReadCancels, k)
	}
	s.fileReadCancelMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *wsServer) emitFileFrame(ctx context.Context, ev any) error {
	if s.ws == nil {
		return nil
	}
	return s.ws.emitPaced(ctx, ev, sessionFileOutboxHighWater, s.fileReadEmitTimeout)
}

// ---- Shared path / root helpers ----

func sameCanonicalPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func isPathWithinOrEqual(root, target string) bool {
	return sameCanonicalPath(root, target) || isPathStrictlyInside(root, target)
}

func expandLeadingTilde(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
		return resolvePath(trimmed)
	}
	return trimmed
}

func (s *wsServer) daemonRootsForPolicy() (rootDir string, daemonRoots []string) {
	if s.dataDir != "" {
		rootDir = newDiskStore(s.dataDir).rootDir()
	}
	if strings.TrimSpace(rootDir) != "" {
		daemonRoots = append(daemonRoots, rootDir)
	}
	if strings.TrimSpace(s.dataDir) != "" && !sameCanonicalPath(s.dataDir, rootDir) {
		daemonRoots = append(daemonRoots, s.dataDir)
	}
	return rootDir, daemonRoots
}

func (s *wsServer) resolveProjectPath(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ""
	}
	var items []map[string]any
	if s.projects != nil {
		reply := make(chan any, 1)
		select {
		case s.projects.inbox <- Envelope{Payload: projListMsg{Reply: reply}}:
			select {
			case r := <-reply:
				items, _ = r.([]map[string]any)
			case <-time.After(replyTimeout):
			}
		case <-time.After(replyTimeout):
		}
		if len(items) == 0 {
			for _, pr := range s.projects.snapshot() {
				items = append(items, map[string]any{
					"id":        pr.ID,
					"path":      pr.Path,
					"protected": pr.Protected,
				})
			}
		}
	}

	var protectedPath string
	for _, it := range items {
		id, _ := it["id"].(string)
		p, _ := it["path"].(string)
		if id == projectID && strings.TrimSpace(p) != "" {
			return expandLeadingTilde(p)
		}
		if prot, _ := it["protected"].(bool); prot && strings.TrimSpace(p) != "" && protectedPath == "" {
			protectedPath = p
		}
	}
	if strings.EqualFold(projectID, "home") {
		if protectedPath != "" {
			return expandLeadingTilde(protectedPath)
		}
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			return home
		}
	}
	return ""
}

func (s *wsServer) resolveBrowseRoot(projectID, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	projectID = strings.TrimSpace(projectID)

	root := ""
	if sessionID != "" {
		if s.dataDir == "" {
			return "", fmt.Errorf("session storage unavailable")
		}
		if sessionPurged(s.dataDir, sessionID) || (s.sessions != nil && s.sessions.isDeleted(sessionID)) {
			return "", fmt.Errorf("session was deleted")
		}
		rec := s.readRecord(sessionID)
		if rec == nil {
			return "", fmt.Errorf("session not found")
		}
		root = expandLeadingTilde(rec.CWD)
		if root == "" && projectID != "" {
			root = s.resolveProjectPath(projectID)
		}
	} else if projectID != "" {
		root = s.resolveProjectPath(projectID)
	} else {
		return "", fmt.Errorf("sessionId or projectId is required")
	}

	if root == "" {
		return "", fmt.Errorf("project workspace not found")
	}
	canonRoot, err := plugins.EvalPath(root)
	if err != nil {
		return "", fmt.Errorf("workspace unavailable: %w", err)
	}
	canonRoot = filepath.Clean(canonRoot)
	fi, err := os.Stat(canonRoot)
	if err != nil {
		return "", fmt.Errorf("workspace unavailable: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("workspace path is not a directory")
	}
	return canonRoot, nil
}

// ---- 1. Confined Read-Only Project Directory Listing ----

func (s *wsServer) onBrowseProjectFiles(requestID, projectID, sessionID, rawPath string, showHidden bool) {
	sendErr := func(errMsg string) {
		s.emit(map[string]any{
			"type":      "project_files",
			"hostId":    s.host(),
			"requestId": requestID,
			"root":      "",
			"rootName":  "",
			"path":      "",
			"relPath":   "",
			"parent":    "",
			"entries":   []projectFileEntry{},
			"truncated": false,
			"error":     errMsg,
		})
	}

	rawTrim := strings.TrimSpace(rawPath)
	isFileURL := len(rawTrim) >= 7 && strings.EqualFold(rawTrim[:7], "file://")
	isSessionVarPath := strings.HasPrefix(rawTrim, "$BRAIN_DIR") ||
		strings.HasPrefix(rawTrim, "${BRAIN_DIR}") ||
		strings.HasPrefix(rawTrim, "$SWARM_SCRATCH") ||
		strings.HasPrefix(rawTrim, "${SWARM_SCRATCH}")
	if isSessionVarPath && strings.TrimSpace(sessionID) == "" {
		sendErr("sessionId is required for session directory paths")
		return
	}
	browsePath := rawPath
	if rawTrim != "" && (strings.TrimSpace(sessionID) != "" || strings.TrimSpace(projectID) != "") {
		projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, scopeErr := s.resolveSessionFileScope(sessionID, projectID)
		if scopeErr != nil {
			if isSessionVarPath || isFileURL {
				sendErr(scopeErr.Error())
				return
			}
		} else {
			resolved, rerr := resolveAndAuthorizeSessionFile(rawTrim, projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, s.dataDir)
			if rerr != nil {
				if isSessionVarPath || isFileURL {
					sendErr(rerr.Error())
					return
				}
			} else if resolved.RootKind == "workspace" {
				browsePath = resolved.RelPath
			} else {
				listing, lerr := listConfinedDirWithPolicy(resolved.MatchedRoot, resolved.EvalTarget, showHidden, nil, true, projectFilesMaxEntries)
				if lerr != nil {
					sendErr(lerr.Error())
					return
				}
				var prefix string
				switch resolved.RootKind {
				case "brain":
					listing.RootName = "$BRAIN_DIR"
					prefix = "$BRAIN_DIR"
				case "scratch":
					listing.RootName = "$SWARM_SCRATCH"
					prefix = "$SWARM_SCRATCH"
				case "pdf_cache":
					listing.RootName = "pdf_cache"
					if sameCanonicalPath(listing.Root, listing.Path) {
						listing.Parent = ""
					} else {
						parentDir := filepath.Clean(filepath.Dir(listing.Path))
						if isPathWithinOrEqual(listing.Root, parentDir) && !sameCanonicalPath(parentDir, listing.Path) {
							listing.Parent = parentDir
						} else {
							listing.Parent = ""
						}
					}
					for i := range listing.Entries {
						listing.Entries[i].RelPath = ""
					}
				}
				if prefix != "" {
					if listing.RelPath == "" {
						listing.RelPath = prefix
					} else {
						listing.RelPath = prefix + "/" + listing.RelPath
					}
					for i := range listing.Entries {
						if listing.Entries[i].RelPath != "" {
							listing.Entries[i].RelPath = prefix + "/" + listing.Entries[i].RelPath
						}
					}
				}
				s.emit(map[string]any{
					"type":      "project_files",
					"hostId":    s.host(),
					"requestId": requestID,
					"root":      listing.Root,
					"rootName":  listing.RootName,
					"path":      listing.Path,
					"relPath":   listing.RelPath,
					"parent":    listing.Parent,
					"entries":   listing.Entries,
					"truncated": listing.Truncated,
					"error":     "",
				})
				return
			}
		}
	}

	canonRoot, err := s.resolveBrowseRoot(projectID, sessionID)
	if err != nil {
		sendErr(err.Error())
		return
	}
	_, daemonRoots := s.daemonRootsForPolicy()
	listing, err := listConfinedProjectDir(canonRoot, browsePath, showHidden, daemonRoots, projectFilesMaxEntries)
	if err != nil {
		sendErr(err.Error())
		return
	}

	s.emit(map[string]any{
		"type":      "project_files",
		"hostId":    s.host(),
		"requestId": requestID,
		"root":      listing.Root,
		"rootName":  listing.RootName,
		"path":      listing.Path,
		"relPath":   listing.RelPath,
		"parent":    listing.Parent,
		"entries":   listing.Entries,
		"truncated": listing.Truncated,
		"error":     "",
	})
}

func isProtectedBrowseEntry(canonRoot, entryAbs, evalEntry string, daemonRoots []string, allowDaemonSubtree bool) bool {
	if prot, _ := tools.IsProtectedWorkspacePath(canonRoot, entryAbs, false); prot {
		return true
	}
	if evalEntry != "" && !sameCanonicalPath(entryAbs, evalEntry) {
		if prot, _ := tools.IsProtectedWorkspacePath(canonRoot, evalEntry, false); prot {
			return true
		}
	}
	if tools.IsHardBlockedDaemonSecretPath(entryAbs) {
		return true
	}
	if evalEntry != "" && !sameCanonicalPath(entryAbs, evalEntry) && tools.IsHardBlockedDaemonSecretPath(evalEntry) {
		return true
	}
	if !allowDaemonSubtree {
		if tools.IsSensitiveDaemonPathWithRoots(entryAbs, daemonRoots) {
			return true
		}
		if evalEntry != "" && !sameCanonicalPath(entryAbs, evalEntry) {
			if tools.IsSensitiveDaemonPathWithRoots(evalEntry, daemonRoots) {
				return true
			}
		}
	}
	return false
}

func listConfinedProjectDir(canonRoot, rawSubPath string, showHidden bool, daemonRoots []string, maxEntries int) (projectFilesListing, error) {
	return listConfinedDirWithPolicy(canonRoot, rawSubPath, showHidden, daemonRoots, false, maxEntries)
}

func listConfinedDirWithPolicy(canonRoot, rawSubPath string, showHidden bool, daemonRoots []string, allowDaemonSubtree bool, maxEntries int) (projectFilesListing, error) {
	canonRoot = filepath.Clean(canonRoot)
	if maxEntries <= 0 {
		maxEntries = projectFilesMaxEntries
	}

	sub := strings.TrimSpace(rawSubPath)
	if strings.ContainsRune(sub, 0) {
		return projectFilesListing{}, fmt.Errorf("invalid directory path")
	}
	if strings.HasPrefix(sub, `\\`) || strings.HasPrefix(sub, "//") {
		return projectFilesListing{}, fmt.Errorf("UNC paths are not allowed")
	}

	var candTarget string
	if sub == "" || sub == "." {
		candTarget = canonRoot
	} else {
		normSub := tools.NormalizePlatformPath(sub)
		if filepath.IsAbs(normSub) || windowsAbsDriveRe.MatchString(normSub) {
			candTarget = filepath.Clean(filepath.FromSlash(normSub))
		} else {
			candTarget = filepath.Join(canonRoot, filepath.FromSlash(normSub))
		}
	}

	evalTarget, err := plugins.EvalPath(candTarget)
	if err != nil {
		return projectFilesListing{}, fmt.Errorf("directory unavailable: %w", err)
	}
	evalTarget = filepath.Clean(evalTarget)

	atRoot := sameCanonicalPath(canonRoot, evalTarget)
	if !atRoot && !isPathStrictlyInside(canonRoot, evalTarget) {
		return projectFilesListing{}, fmt.Errorf("path is outside project root")
	}
	if !atRoot && isProtectedBrowseEntry(canonRoot, candTarget, evalTarget, daemonRoots, allowDaemonSubtree) {
		return projectFilesListing{}, fmt.Errorf("permission denied: protected directory")
	}

	fi, err := os.Stat(evalTarget)
	if err != nil {
		return projectFilesListing{}, fmt.Errorf("directory unavailable: %w", err)
	}
	if !fi.IsDir() {
		return projectFilesListing{}, fmt.Errorf("path is not a directory")
	}

	parent := ""
	relPath := ""
	if !atRoot {
		p := filepath.Dir(evalTarget)
		if !sameCanonicalPath(p, evalTarget) {
			parent = p
		}
		if rel, rerr := filepath.Rel(canonRoot, evalTarget); rerr == nil && rel != "." {
			relPath = filepath.ToSlash(rel)
		}
	}

	rootName := filepath.Base(canonRoot)
	if rootName == "." || rootName == "" || rootName == string(filepath.Separator) {
		rootName = canonRoot
	}

	dirFile, err := os.Open(evalTarget)
	if err != nil {
		return projectFilesListing{}, fmt.Errorf("open directory: %w", err)
	}
	defer dirFile.Close()

	entries := make([]projectFileEntry, 0, 64)
	truncated := false
	const readBatch = 512

readLoop:
	for {
		batch, rerr := dirFile.ReadDir(readBatch)
		for _, de := range batch {
			name := de.Name()
			if !showHidden && strings.HasPrefix(name, ".") {
				continue
			}

			entryAbs := filepath.Join(evalTarget, name)
			evalEntry := entryAbs
			var info os.FileInfo
			var ierr error

			if de.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				resolved, serr := plugins.EvalPath(entryAbs)
				if serr != nil {
					continue
				}
				resolved = filepath.Clean(resolved)
				if !sameCanonicalPath(canonRoot, resolved) && !isPathStrictlyInside(canonRoot, resolved) {
					continue
				}
				evalEntry = resolved
				info, ierr = os.Stat(evalEntry)
				if ierr != nil {
					continue
				}
			} else {
				info, ierr = de.Info()
				if ierr != nil {
					continue
				}
			}

			isDir := info.IsDir()
			if !isDir && !info.Mode().IsRegular() {
				continue
			}

			if len(entries) >= maxEntries {
				truncated = true
				break readLoop
			}

			entryRel := name
			if rel, relErr := filepath.Rel(canonRoot, entryAbs); relErr == nil && rel != "." {
				entryRel = filepath.ToSlash(rel)
			}

			var size int64
			ext := ""
			kind := "dir"
			if !isDir {
				size = info.Size()
				ext = strings.ToLower(filepath.Ext(name))
				kind = classifyFileEntryKind(name, ext)
			}

			entries = append(entries, projectFileEntry{
				Name:      name,
				Path:      entryAbs,
				RelPath:   entryRel,
				IsDir:     isDir,
				Size:      size,
				ModTimeMs: info.ModTime().UnixMilli(),
				Ext:       ext,
				Kind:      kind,
				Protected: isProtectedBrowseEntry(canonRoot, entryAbs, evalEntry, daemonRoots, allowDaemonSubtree),
			})
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return projectFilesListing{}, fmt.Errorf("read directory: %w", rerr)
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		li := strings.ToLower(entries[i].Name)
		lj := strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})

	return projectFilesListing{
		Root:      canonRoot,
		RootName:  rootName,
		Path:      evalTarget,
		RelPath:   relPath,
		Parent:    parent,
		Entries:   entries,
		Truncated: truncated,
	}, nil
}

// ---- 2. Universal Confined File Reader with Chunked Streaming ----

type sessionFileRangeRequest struct {
	RequestID string
	SessionID string
	ProjectID string
	Path      string
	HasRange  bool
	Start     int64
	End       int64 // -1 = open-ended
	Suffix    int64 // >0 = bytes=-suffix
	HeadOnly  bool
}

func (s *wsServer) resolveSessionFileScope(sessionID, projectID string) (projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir string, err error) {
	sessionID = strings.TrimSpace(sessionID)
	projectID = strings.TrimSpace(projectID)
	rootDir, _ = s.daemonRootsForPolicy()

	if sessionID != "" {
		if s.dataDir == "" {
			return "", "", "", "", "", fmt.Errorf("session storage unavailable")
		}
		if sessionPurged(s.dataDir, sessionID) || (s.sessions != nil && s.sessions.isDeleted(sessionID)) {
			return "", "", "", "", "", fmt.Errorf("session was deleted")
		}
		rec := s.readRecord(sessionID)
		if rec == nil {
			return "", "", "", "", "", fmt.Errorf("session not found")
		}
		store := newDiskStore(s.dataDir)
		rootDir = store.rootDir()
		projectDir = expandLeadingTilde(rec.CWD)
		if projectDir == "" && projectID != "" {
			projectDir = s.resolveProjectPath(projectID)
		}
		brainDir = store.brainDir(sessionID)
		swarmScratch = passiveSwarmScratchDir(rootDir, sessionID, rec.SessionKind, rec.SwarmID, rec.Skills, nil, s.swarms)
		if rootDir != "" {
			pdfCacheDir = filepath.Join(rootDir, "pdf_cache")
		}
		return projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, nil
	}
	if projectID != "" {
		projectDir = s.resolveProjectPath(projectID)
		if projectDir == "" {
			return "", "", "", "", "", fmt.Errorf("project not found")
		}
		return projectDir, "", "", "", rootDir, nil
	}
	return "", "", "", "", "", fmt.Errorf("sessionId or projectId is required")
}

func (s *wsServer) onGetSessionFileRangeWithContext(ctx context.Context, req sessionFileRangeRequest) {
	if ctx == nil {
		ctx = context.Background()
	}
	sendHeadErr := func(status int, errMsg string, totalBytes int64, cancelled bool) {
		ev := map[string]any{
			"type":       "session_file_range_head",
			"hostId":     s.host(),
			"requestId":  req.RequestID,
			"sessionId":  req.SessionID,
			"path":       req.Path,
			"status":     status,
			"totalBytes": totalBytes,
			"error":      errMsg,
		}
		if req.ProjectID != "" {
			ev["projectId"] = req.ProjectID
		}
		if cancelled {
			ev["cancelled"] = true
		}
		s.emit(ev)
	}

	if ctx.Err() != nil {
		sendHeadErr(499, "cancelled", 0, true)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		sendHeadErr(400, "path is required", 0, false)
		return
	}

	projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, err := s.resolveSessionFileScope(req.SessionID, req.ProjectID)
	if err != nil {
		status := 404
		if strings.Contains(strings.ToLower(err.Error()), "required") {
			status = 400
		}
		sendHeadErr(status, err.Error(), 0, false)
		return
	}

	resolved, err := resolveAndAuthorizeSessionFile(req.Path, projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, s.dataDir)
	if err != nil {
		msg := err.Error()
		status := 403
		if os.IsNotExist(err) || strings.Contains(strings.ToLower(msg), "no such file") || strings.Contains(strings.ToLower(msg), "cannot find") {
			status = 404
		}
		sendHeadErr(status, msg, 0, false)
		return
	}

	statInfo, err := os.Stat(resolved.EvalTarget)
	if err != nil {
		status := 500
		if os.IsNotExist(err) {
			status = 404
		} else if os.IsPermission(err) {
			status = 403
		}
		sendHeadErr(status, fmt.Sprintf("stat file: %v", err), 0, false)
		return
	}
	if statInfo.IsDir() {
		ev := map[string]any{
			"type":       "session_file_range_head",
			"hostId":     s.host(),
			"requestId":  req.RequestID,
			"sessionId":  req.SessionID,
			"path":       resolved.EvalTarget,
			"relPath":    resolved.RelPath,
			"name":       filepath.Base(resolved.EvalTarget),
			"kind":       "directory",
			"isDir":      true,
			"status":     400,
			"totalBytes": int64(0),
			"error":      "path is a directory",
		}
		if req.ProjectID != "" {
			ev["projectId"] = req.ProjectID
		}
		s.emit(ev)
		return
	}
	if !statInfo.Mode().IsRegular() {
		sendHeadErr(400, "path is not a regular file", 0, false)
		return
	}

	f, err := os.Open(resolved.EvalTarget)
	if err != nil {
		status := 500
		if os.IsNotExist(err) {
			status = 404
		} else if os.IsPermission(err) {
			status = 403
		}
		sendHeadErr(status, fmt.Sprintf("open file: %v", err), 0, false)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		sendHeadErr(500, fmt.Sprintf("stat file: %v", err), 0, false)
		return
	}
	if !fi.Mode().IsRegular() {
		sendHeadErr(400, "path is not a regular file", 0, false)
		return
	}

	totalBytes := fi.Size()
	sniffBuf := make([]byte, sessionFileSniffBytes)
	sniffN, sniffErr := io.ReadFull(f, sniffBuf)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != io.ErrUnexpectedEOF {
		sendHeadErr(500, fmt.Sprintf("read file: %v", sniffErr), totalBytes, false)
		return
	}
	cls := classifySessionFile(resolved.EvalTarget, sniffBuf[:sniffN], totalBytes)

	// Never bypass secret redaction for brain/ text, binary, or SVG files via raw range reads.
	if resolved.RootKind == "brain" && !(cls.RasterMIME != "" || cls.Kind == "pdf" || cls.Kind == "video" || cls.Kind == "audio") {
		sendHeadErr(403, "use get_session_file for brain files", totalBytes, false)
		return
	}

	var (
		rangeStart int64
		rangeEnd   int64
		length     int64
		partial    bool
		httpStatus = 200
	)
	if totalBytes == 0 {
		if req.HasRange {
			sendHeadErr(416, "range not satisfiable", 0, false)
			return
		}
		rangeStart = 0
		rangeEnd = -1
		length = 0
		partial = false
	} else if req.HasRange {
		if req.Suffix > 0 {
			want := req.Suffix
			if want > totalBytes {
				want = totalBytes
			}
			if want > sessionFileRangeMaxWindow {
				want = sessionFileRangeMaxWindow
			}
			rangeStart = totalBytes - want
			rangeEnd = totalBytes - 1
		} else {
			if req.Start < 0 || req.Start >= totalBytes {
				sendHeadErr(416, "range not satisfiable", totalBytes, false)
				return
			}
			rangeStart = req.Start
			if req.End < 0 {
				rangeEnd = rangeStart + sessionFileRangeDefaultWindow - 1
			} else {
				if req.End < rangeStart {
					sendHeadErr(416, "range not satisfiable", totalBytes, false)
					return
				}
				rangeEnd = req.End
				if rangeEnd-rangeStart+1 > sessionFileRangeMaxWindow {
					rangeEnd = rangeStart + sessionFileRangeMaxWindow - 1
				}
			}
			if rangeEnd >= totalBytes {
				rangeEnd = totalBytes - 1
			}
		}
		length = rangeEnd - rangeStart + 1
		partial = true
		httpStatus = 206
	} else {
		if !req.HeadOnly && totalBytes > sessionFileRangeMaxFullDownload {
			sendHeadErr(413, "file exceeds 256 MiB direct download limit; copy locally on the host", totalBytes, false)
			return
		}
		rangeStart = 0
		rangeEnd = totalBytes - 1
		length = totalBytes
		partial = false
		httpStatus = 200
	}

	if ctx.Err() != nil {
		sendHeadErr(499, "cancelled", totalBytes, true)
		return
	}

	headEv := map[string]any{
		"type":       "session_file_range_head",
		"hostId":     s.host(),
		"requestId":  req.RequestID,
		"sessionId":  req.SessionID,
		"path":       resolved.EvalTarget,
		"relPath":    resolved.RelPath,
		"name":       filepath.Base(resolved.EvalTarget),
		"kind":       cls.Kind,
		"mediaType":  cls.MediaType,
		"totalBytes": totalBytes,
		"start":      rangeStart,
		"end":        rangeEnd,
		"length":     length,
		"partial":    partial,
		"status":     httpStatus,
		"modTimeMs":  fi.ModTime().UnixMilli(),
		"error":      "",
	}
	if req.ProjectID != "" {
		headEv["projectId"] = req.ProjectID
	}
	if err := s.emitFileFrame(ctx, headEv); err != nil {
		return
	}
	if req.HeadOnly {
		return
	}

	emitTerminal := func(chunkIdx int, cancelled bool, errMsg string) {
		ev := map[string]any{
			"type":       "session_file_range_chunk",
			"hostId":     s.host(),
			"requestId":  req.RequestID,
			"chunkIndex": chunkIdx,
			"data":       "",
			"done":       true,
		}
		if cancelled {
			ev["cancelled"] = true
		}
		if errMsg != "" {
			ev["error"] = errMsg
		}
		s.emit(ev)
	}

	if length == 0 {
		emitTerminal(0, false, "")
		return
	}
	if _, err := f.Seek(rangeStart, io.SeekStart); err != nil {
		emitTerminal(0, false, fmt.Sprintf("seek file: %v", err))
		return
	}

	buf := make([]byte, sessionFileRangeChunkSize)
	remaining := length
	chunkIdx := 0
	for remaining > 0 {
		if ctx.Err() != nil {
			emitTerminal(chunkIdx, true, "")
			return
		}
		want := int(sessionFileRangeChunkSize)
		if remaining < int64(want) {
			want = int(remaining)
		}
		n, rerr := io.ReadFull(f, buf[:want])
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			emitTerminal(chunkIdx, false, fmt.Sprintf("read chunk: %v", rerr))
			return
		}
		if n == 0 {
			emitTerminal(chunkIdx, false, "file truncated during read")
			return
		}
		remaining -= int64(n)
		truncatedMidRead := remaining > 0 && (rerr == io.EOF || rerr == io.ErrUnexpectedEOF)
		isFinal := remaining <= 0
		chunkEv := map[string]any{
			"type":       "session_file_range_chunk",
			"hostId":     s.host(),
			"requestId":  req.RequestID,
			"chunkIndex": chunkIdx,
			"data":       base64.StdEncoding.EncodeToString(buf[:n]),
			"done":       isFinal,
		}
		if err := s.emitFileFrame(ctx, chunkEv); err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				emitTerminal(chunkIdx, true, "")
			} else {
				emitTerminal(chunkIdx, false, err.Error())
			}
			return
		}
		chunkIdx++
		if truncatedMidRead {
			emitTerminal(chunkIdx, false, "file truncated during read")
			return
		}
		if isFinal {
			return
		}
	}
}

func (s *wsServer) onGetSessionFileWithContext(ctx context.Context, requestID, sessionID, projectID, rawPath string) {
	if ctx == nil {
		ctx = context.Background()
	}
	sendErr := func(errMsg string, cancelled bool) {
		ev := map[string]any{
			"type":      "session_file_data",
			"hostId":    s.host(),
			"requestId": requestID,
			"sessionId": sessionID,
			"path":      rawPath,
			"error":     errMsg,
		}
		if projectID != "" {
			ev["projectId"] = projectID
		}
		if cancelled {
			ev["cancelled"] = true
		}
		s.emit(ev)
	}

	if ctx.Err() != nil {
		sendErr("cancelled", true)
		return
	}
	if strings.TrimSpace(rawPath) == "" {
		sendErr("path is required", false)
		return
	}

	sessionID = strings.TrimSpace(sessionID)
	projectID = strings.TrimSpace(projectID)

	projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, err := s.resolveSessionFileScope(sessionID, projectID)
	if err != nil {
		sendErr(err.Error(), false)
		return
	}

	resolved, err := resolveAndAuthorizeSessionFile(rawPath, projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, s.dataDir)
	if err != nil {
		sendErr(err.Error(), false)
		return
	}

	statInfo, err := os.Stat(resolved.EvalTarget)
	if err != nil {
		sendErr(fmt.Sprintf("stat file: %v", err), false)
		return
	}
	if statInfo.IsDir() {
		ev := map[string]any{
			"type":      "session_file_data",
			"hostId":    s.host(),
			"requestId": requestID,
			"sessionId": sessionID,
			"path":      resolved.EvalTarget,
			"relPath":   resolved.RelPath,
			"name":      filepath.Base(resolved.EvalTarget),
			"kind":      "directory",
			"isDir":     true,
			"modTimeMs": statInfo.ModTime().UnixMilli(),
			"chunked":   false,
			"error":     "",
		}
		if projectID != "" {
			ev["projectId"] = projectID
		}
		if ctx.Err() != nil {
			sendErr("cancelled", true)
			return
		}
		if err := s.emitFileFrame(ctx, ev); err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				sendErr("cancelled", true)
			}
		}
		return
	}
	if !statInfo.Mode().IsRegular() {
		sendErr("path is not a regular file", false)
		return
	}

	f, err := os.Open(resolved.EvalTarget)
	if err != nil {
		sendErr(fmt.Sprintf("open file: %v", err), false)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		sendErr(fmt.Sprintf("stat file: %v", err), false)
		return
	}
	if !fi.Mode().IsRegular() {
		sendErr("path is not a regular file", false)
		return
	}

	totalBytes := fi.Size()
	sniffBuf := make([]byte, sessionFileSniffBytes)
	sniffN, sniffErr := io.ReadFull(f, sniffBuf)
	if sniffErr != nil && sniffErr != io.EOF && sniffErr != io.ErrUnexpectedEOF {
		sendErr(fmt.Sprintf("read file: %v", sniffErr), false)
		return
	}
	sniff := sniffBuf[:sniffN]

	cls := classifySessionFile(resolved.EvalTarget, sniff, totalBytes)
	if !cls.IsText && totalBytes > sessionFileBinaryMaxBytes {
		sendErr(fmt.Sprintf("file exceeds 100 MiB limit (%d bytes)", totalBytes), false)
		return
	}

	streamBytes := totalBytes
	truncated := false
	if cls.IsText && totalBytes > sessionFileTextMaxBytes {
		streamBytes = snapUTF8FileLimit(f, sessionFileTextMaxBytes)
		truncated = true
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		sendErr(fmt.Sprintf("seek file: %v", err), false)
		return
	}

	name := filepath.Base(resolved.EvalTarget)
	ext := strings.ToLower(filepath.Ext(name))
	modTimeMs := fi.ModTime().UnixMilli()

	// Single-frame fast path (<= 1.5 MiB).
	if streamBytes <= sessionFileSingleFrameMaxBytes {
		if ctx.Err() != nil {
			sendErr("cancelled", true)
			return
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, streamBytes))
		if rerr != nil {
			sendErr(fmt.Sprintf("read file: %v", rerr), false)
			return
		}
		if truncated {
			raw = trimIncompleteUTF8Tail(raw)
		}
		if cls.IsText && resolved.RootKind == "brain" && s.secretsStore().Count() > 0 {
			raw = []byte(s.secretsStore().RedactText(string(raw)))
		}
		sum := sha256.Sum256(raw)
		shaHex := hex.EncodeToString(sum[:])

		ev := map[string]any{
			"type":       "session_file_data",
			"hostId":     s.host(),
			"requestId":  requestID,
			"sessionId":  sessionID,
			"path":       resolved.EvalTarget,
			"relPath":    resolved.RelPath,
			"name":       name,
			"ext":        ext,
			"kind":       cls.Kind,
			"mediaType":  cls.MediaType,
			"size":       int64(len(raw)),
			"totalBytes": totalBytes,
			"truncated":  truncated,
			"modTimeMs":  modTimeMs,
			"sha256":     shaHex,
			"chunked":    false,
			"error":      "",
		}
		if projectID != "" {
			ev["projectId"] = projectID
		}
		if cls.IsText {
			ev["text"] = string(raw)
		} else {
			ev["data"] = base64.StdEncoding.EncodeToString(raw)
			if cls.RasterMIME != "" {
				if w, h, _, dimErr := tools.DecodeImageDimensions(raw); dimErr == nil && w > 0 && h > 0 {
					ev["width"] = w
					ev["height"] = h
				}
			}
			if cls.MediaType == "image/svg+xml" && bytes.IndexByte(raw, 0) < 0 && utf8.Valid(raw) {
				ev["text"] = string(raw)
			}
		}
		if ctx.Err() != nil {
			sendErr("cancelled", true)
			return
		}
		if err := s.emitFileFrame(ctx, ev); err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				sendErr("cancelled", true)
			}
		}
		return
	}

	// Chunked streaming path (> 1.5 MiB).
	var chunkSrc io.Reader = f
	if cls.IsText && resolved.RootKind == "brain" && s.secretsStore().Count() > 0 {
		// Redact bounded brain/ logs before chunking so no secret split across
		// a 256 KiB chunk boundary can bypass redaction over the relay.
		raw, rerr := io.ReadAll(io.LimitReader(f, streamBytes))
		if rerr != nil {
			sendErr(fmt.Sprintf("read file: %v", rerr), false)
			return
		}
		if truncated {
			raw = trimIncompleteUTF8Tail(raw)
		}
		raw = []byte(s.secretsStore().RedactText(string(raw)))
		streamBytes = int64(len(raw))
		chunkSrc = bytes.NewReader(raw)
	}
	chunkSize := int64(sessionFileChunkSize)
	totalChunks := int((streamBytes + chunkSize - 1) / chunkSize)
	if totalChunks < 1 {
		totalChunks = 1
	}

	var imgW, imgH int
	if cls.RasterMIME != "" {
		imgW, imgH = decodeFileImageDimensions(f)
	}

	if ctx.Err() != nil {
		sendErr("cancelled", true)
		return
	}

	headerEv := map[string]any{
		"type":        "session_file_data",
		"hostId":      s.host(),
		"requestId":   requestID,
		"sessionId":   sessionID,
		"path":        resolved.EvalTarget,
		"relPath":     resolved.RelPath,
		"name":        name,
		"ext":         ext,
		"kind":        cls.Kind,
		"mediaType":   cls.MediaType,
		"size":        streamBytes,
		"totalBytes":  totalBytes,
		"streamBytes": streamBytes,
		"truncated":   truncated,
		"modTimeMs":   modTimeMs,
		"chunked":     true,
		"encoding":    "base64",
		"chunkSize":   sessionFileChunkSize,
		"totalChunks": totalChunks,
		"error":       "",
	}
	if projectID != "" {
		headerEv["projectId"] = projectID
	}
	if imgW > 0 && imgH > 0 {
		headerEv["width"] = imgW
		headerEv["height"] = imgH
	}
	if err := s.emitFileFrame(ctx, headerEv); err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			sendErr("cancelled", true)
		}
		return
	}

	emitTerminalChunk := func(chunkIdx int, cancelled bool, errMsg, shaHex string) {
		ev := map[string]any{
			"type":        "session_file_chunk",
			"hostId":      s.host(),
			"requestId":   requestID,
			"sessionId":   sessionID,
			"chunkIndex":  chunkIdx,
			"totalChunks": totalChunks,
			"data":        "",
			"done":        true,
			"sha256":      shaHex,
		}
		if cancelled {
			ev["cancelled"] = true
		}
		if errMsg != "" {
			ev["error"] = errMsg
		}
		s.emit(ev)
	}

	buf := make([]byte, sessionFileChunkSize)
	hasher := sha256.New()
	remaining := streamBytes
	chunkIdx := 0

	for remaining > 0 {
		if ctx.Err() != nil {
			emitTerminalChunk(chunkIdx, true, "", "")
			return
		}
		want := int(chunkSize)
		if remaining < chunkSize {
			want = int(remaining)
		}
		n, rerr := io.ReadFull(chunkSrc, buf[:want])
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			emitTerminalChunk(chunkIdx, false, fmt.Sprintf("read chunk: %v", rerr), "")
			return
		}
		if n == 0 {
			emitTerminalChunk(chunkIdx, false, "", hex.EncodeToString(hasher.Sum(nil)))
			return
		}

		chunk := buf[:n]
		hasher.Write(chunk)
		remaining -= int64(n)
		isFinal := remaining <= 0 || rerr == io.EOF || rerr == io.ErrUnexpectedEOF
		shaHex := ""
		if isFinal {
			shaHex = hex.EncodeToString(hasher.Sum(nil))
		}

		chunkEv := map[string]any{
			"type":        "session_file_chunk",
			"hostId":      s.host(),
			"requestId":   requestID,
			"sessionId":   sessionID,
			"chunkIndex":  chunkIdx,
			"totalChunks": totalChunks,
			"data":        base64.StdEncoding.EncodeToString(chunk),
			"done":        isFinal,
			"sha256":      shaHex,
		}
		if err := s.emitFileFrame(ctx, chunkEv); err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				emitTerminalChunk(chunkIdx, true, "", "")
			} else {
				emitTerminalChunk(chunkIdx, false, err.Error(), "")
			}
			return
		}

		chunkIdx++
		if isFinal {
			return
		}
	}
}

// ---- Security confinement & path normalization ----

func stripPathQueryAndFragment(p string) string {
	if idx := strings.IndexByte(p, '#'); idx >= 0 {
		p = p[:idx]
	}
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	return p
}

func normalizeAndResolveSessionFilePath(rawPath, projectDir, brainDir, swarmScratchDir string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid file path")
	}

	isFileURL := len(p) >= 7 && strings.EqualFold(p[:7], "file://")
	if isFileURL {
		rest := stripPathQueryAndFragment(p[7:])
		if len(rest) >= len("localhost/") && strings.EqualFold(rest[:len("localhost/")], "localhost/") {
			rest = rest[len("localhost"):]
		}
		if !strings.HasPrefix(rest, "/") {
			if !(len(rest) >= 3 && isASCIIAlphaByte(rest[0]) && rest[1] == ':' && (rest[2] == '/' || rest[2] == '\\')) {
				return "", fmt.Errorf("remote file:// URLs are not allowed")
			}
		}
		if unesc, err := url.PathUnescape(rest); err == nil {
			rest = unesc
		}
		if len(rest) >= 4 && rest[0] == '/' && isASCIIAlphaByte(rest[1]) && rest[2] == ':' && (rest[3] == '/' || rest[3] == '\\') {
			rest = rest[1:]
		}
		p = rest
		return resolveNormalizedFileCandidate(p, projectDir, brainDir, swarmScratchDir)
	}

	// For non-file:// paths, try the literal path first (preserving filenames
	// that legitimately contain '#' like C#.cs), and if that does not exist on
	// disk, retry with #L10-L25 / #anchor / ?query stripped.
	stripped := stripPathQueryAndFragment(p)
	if stripped != p {
		if cand, err := resolveNormalizedFileCandidate(p, projectDir, brainDir, swarmScratchDir); err == nil {
			if _, statErr := os.Lstat(cand); statErr == nil {
				return cand, nil
			}
		}
		p = stripped
	}
	return resolveNormalizedFileCandidate(p, projectDir, brainDir, swarmScratchDir)
}

func resolveNormalizedFileCandidate(p, projectDir, brainDir, swarmScratchDir string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid file path")
	}

	if expanded, ok, err := expandLeadingSessionVar(p, "$BRAIN_DIR", "${BRAIN_DIR}", brainDir); err != nil {
		return "", err
	} else if ok {
		p = expanded
	} else if expanded, ok, err := expandLeadingSessionVar(p, "$SWARM_SCRATCH", "${SWARM_SCRATCH}", swarmScratchDir); err != nil {
		return "", err
	} else if ok {
		p = expanded
	}

	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("UNC paths are not allowed")
	}

	p = tools.NormalizePlatformPath(p)
	if filepath.IsAbs(p) || windowsAbsDriveRe.MatchString(p) {
		return filepath.Clean(filepath.FromSlash(p)), nil
	}

	relOS := filepath.FromSlash(p)
	cleanRelSlash := filepath.ToSlash(filepath.Clean(relOS))
	hasEscape := cleanRelSlash == ".." || strings.HasPrefix(cleanRelSlash, "../")

	if projectDir != "" {
		wsCand := filepath.Join(projectDir, relOS)
		if _, err := os.Lstat(wsCand); err == nil || hasEscape || brainDir == "" {
			return filepath.Clean(wsCand), nil
		}
	}
	if brainDir != "" && !hasEscape {
		return filepath.Clean(filepath.Join(brainDir, relOS)), nil
	}
	if projectDir != "" {
		return filepath.Clean(filepath.Join(projectDir, relOS)), nil
	}
	return "", fmt.Errorf("cannot resolve relative file path without project workspace")
}

func resolveAndAuthorizeSessionFile(rawPath, projectDir, brainDir, swarmScratchDir, pdfCacheDir, rootDir, dataDir string) (resolvedSessionFile, error) {
	candPath, err := normalizeAndResolveSessionFilePath(rawPath, projectDir, brainDir, swarmScratchDir)
	if err != nil {
		return resolvedSessionFile{}, err
	}

	evalTarget, err := plugins.EvalPath(candPath)
	if err != nil {
		return resolvedSessionFile{}, fmt.Errorf("file unavailable: %w", err)
	}
	evalTarget = filepath.Clean(evalTarget)

	absCand, err := filepath.Abs(candPath)
	if err != nil {
		absCand = filepath.Clean(candPath)
	}
	absCand = filepath.Clean(absCand)

	type rootEntry struct {
		kind  string // "workspace" | "brain" | "scratch" | "pdf_cache"
		raw   string
		canon string
	}
	addRoot := func(list *[]rootEntry, kind, dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		canon, rerr := plugins.EvalPath(dir)
		if rerr != nil {
			if abs, aerr := filepath.Abs(dir); aerr == nil {
				canon = filepath.Clean(abs)
			} else {
				return
			}
		} else {
			canon = filepath.Clean(canon)
		}
		*list = append(*list, rootEntry{kind: kind, raw: filepath.Clean(dir), canon: canon})
	}

	var roots []rootEntry
	addRoot(&roots, "workspace", projectDir)
	addRoot(&roots, "brain", brainDir)
	addRoot(&roots, "scratch", swarmScratchDir)
	addRoot(&roots, "pdf_cache", pdfCacheDir)
	if len(roots) == 0 {
		return resolvedSessionFile{}, fmt.Errorf("no allowed file directories for request")
	}

	// Prefer the most specific matching root so sessions rooted at Home (~)
	// match brain/scratch/pdf_cache subtrees under ~/.indirect-code instead of
	// falling into the broader workspace (~) root and tripping daemon-path blocks.
	var matchedEval *rootEntry
	for i := range roots {
		if !isPathWithinOrEqual(roots[i].canon, evalTarget) {
			continue
		}
		if matchedEval == nil || len(roots[i].canon) > len(matchedEval.canon) ||
			(len(roots[i].canon) == len(matchedEval.canon) && matchedEval.kind == "workspace" && roots[i].kind != "workspace") {
			matchedEval = &roots[i]
		}
	}
	if matchedEval == nil {
		return resolvedSessionFile{}, fmt.Errorf("file path is outside allowed directories")
	}

	// Prevent a symlink inside brain/scratch/pdf_cache from escaping into another root.
	for i := range roots {
		r := &roots[i]
		if r.kind == "workspace" {
			continue
		}
		if isPathWithinOrEqual(r.raw, absCand) || isPathWithinOrEqual(r.canon, absCand) {
			if !isPathWithinOrEqual(r.canon, evalTarget) {
				return resolvedSessionFile{}, fmt.Errorf("file path escapes %s directory", r.kind)
			}
		}
	}

	// Reject protected workspace/credential files everywhere (.env*, .git/config, .git/hooks, .indirect, keys, etc.).
	if prot, reason := tools.IsProtectedWorkspacePath(projectDir, absCand, false); prot {
		return resolvedSessionFile{}, fmt.Errorf("permission denied: %s", reason)
	}
	if prot, reason := tools.IsProtectedWorkspacePath(projectDir, evalTarget, false); prot {
		return resolvedSessionFile{}, fmt.Errorf("permission denied: %s", reason)
	}

	// Reject sensitive daemon paths outside the 3 explicit session subtrees (brain, swarm scratch, pdf_cache).
	var daemonRoots []string
	if strings.TrimSpace(rootDir) != "" {
		daemonRoots = append(daemonRoots, rootDir)
	}
	if strings.TrimSpace(dataDir) != "" {
		daemonRoots = append(daemonRoots, dataDir)
	}
	inAllowedDaemonSubtree := matchedEval.kind == "brain" || matchedEval.kind == "scratch" || matchedEval.kind == "pdf_cache"
	if !inAllowedDaemonSubtree {
		if tools.IsSensitiveDaemonPathWithRoots(absCand, daemonRoots) || tools.IsSensitiveDaemonPathWithRoots(evalTarget, daemonRoots) {
			return resolvedSessionFile{}, fmt.Errorf("permission denied: protected daemon path")
		}
	} else {
		if !isPathWithinOrEqual(matchedEval.raw, absCand) && !isPathWithinOrEqual(matchedEval.canon, absCand) {
			if tools.IsSensitiveDaemonPathWithRoots(absCand, daemonRoots) {
				return resolvedSessionFile{}, fmt.Errorf("permission denied: protected daemon path")
			}
		}
	}

	// Enforce the exact ReadTool locked sandbox check when projectDir exists.
	if projectDir != "" {
		if pfi, serr := os.Stat(projectDir); serr == nil && pfi.IsDir() {
			sb := tools.NewSandbox(projectDir)
			sb.SetInteractivePolicy("auto", nil)
			if brainDir != "" {
				sb.AllowExtra(brainDir)
			}
			if swarmScratchDir != "" {
				sb.AllowScratch(swarmScratchDir)
			}
			if pdfCacheDir != "" {
				sb.AllowReadOnlyExtra(pdfCacheDir)
			}
			if err := sb.CheckReadPath(absCand); err != nil {
				return resolvedSessionFile{}, err
			}
		}
	}

	relPath := filepath.Base(evalTarget)
	if rel, rerr := filepath.Rel(matchedEval.canon, evalTarget); rerr == nil {
		if rel == "." {
			switch matchedEval.kind {
			case "workspace":
				relPath = ""
			case "brain":
				relPath = "$BRAIN_DIR"
			case "scratch":
				relPath = "$SWARM_SCRATCH"
			case "pdf_cache":
				relPath = "pdf_cache"
			default:
				relPath = ""
			}
		} else {
			relSlash := filepath.ToSlash(rel)
			switch matchedEval.kind {
			case "workspace":
				relPath = relSlash
			case "brain":
				relPath = "$BRAIN_DIR/" + relSlash
			case "scratch":
				relPath = "$SWARM_SCRATCH/" + relSlash
			case "pdf_cache":
				relPath = "pdf_cache/" + relSlash
			default:
				relPath = relSlash
			}
		}
	}

	return resolvedSessionFile{
		EvalTarget:  evalTarget,
		RelPath:     relPath,
		RootKind:    matchedEval.kind,
		MatchedRoot: matchedEval.canon,
	}, nil
}

// ---- Classification & UTF-8 boundary helpers ----

var codeFileExtensions = map[string]bool{
	".ts": true, ".tsx": true, ".mts": true, ".cts": true,
	".js": true, ".jsx": true, ".mjs": true, ".cjs": true,
	".go": true, ".mod": true, ".sum": true,
	".py": true, ".pyi": true, ".pyw": true,
	".rs": true, ".c": true, ".h": true, ".cpp": true, ".cc": true, ".cxx": true, ".hpp": true, ".hh": true, ".hxx": true,
	".cs": true, ".java": true, ".kt": true, ".kts": true, ".scala": true, ".swift": true, ".dart": true,
	".rb": true, ".php": true, ".pl": true, ".pm": true, ".lua": true, ".r": true,
	".ex": true, ".exs": true, ".erl": true, ".clj": true, ".cljs": true, ".hs": true, ".ml": true, ".mli": true, ".fs": true, ".fsx": true,
	".zig": true, ".nim": true, ".v": true, ".sol": true,
	".sh": true, ".bash": true, ".zsh": true, ".fish": true, ".ps1": true, ".psm1": true, ".bat": true, ".cmd": true,
	".sql": true, ".graphql": true, ".gql": true, ".proto": true,
	".json": true, ".jsonc": true, ".json5": true, ".jsonl": true, ".ndjson": true,
	".yaml": true, ".yml": true, ".toml": true, ".ini": true, ".cfg": true, ".conf": true, ".properties": true,
	".xml": true, ".xhtml": true, ".html": true, ".htm": true,
	".css": true, ".scss": true, ".sass": true, ".less": true,
	".vue": true, ".svelte": true, ".astro": true,
	".dockerfile": true, ".makefile": true, ".mk": true, ".cmake": true, ".gradle": true,
	".tf": true, ".tfvars": true, ".hcl": true, ".nix": true,
	".tex": true, ".bib": true, ".awk": true, ".sed": true, ".diff": true, ".patch": true, ".lock": true,
}

var codeFileNames = map[string]bool{
	"dockerfile":     true,
	"makefile":       true,
	"gnumakefile":    true,
	"justfile":       true,
	"vagrantfile":    true,
	"gemfile":        true,
	"rakefile":       true,
	"procfile":       true,
	"cmakelists.txt": true,
	".gitignore":     true,
	".gitattributes": true,
	".gitmodules":    true,
	".editorconfig":  true,
	".dockerignore":  true,
	".prettierrc":    true,
	".eslintrc":      true,
	".babelrc":       true,
	".bashrc":        true,
	".zshrc":         true,
	".profile":       true,
	".env.example":   true,
	".env.sample":    true,
	".env.template":  true,
}

var plainTextExtensions = map[string]bool{
	".txt": true, ".log": true, ".csv": true, ".tsv": true,
	".rst": true, ".adoc": true, ".org": true, ".rtf": true,
}

var plainTextNames = map[string]bool{
	"readme":    true,
	"license":   true,
	"licence":   true,
	"changelog": true,
	"authors":   true,
	"notice":    true,
	"copying":   true,
}

var knownBinaryExtensions = map[string]bool{
	".bin": true, ".exe": true, ".dll": true, ".so": true, ".dylib": true, ".a": true, ".o": true, ".obj": true,
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true, ".7z": true, ".rar": true,
	".wasm": true, ".pyc": true, ".pyo": true, ".class": true, ".jar": true, ".war": true,
	".db": true, ".sqlite": true, ".sqlite3": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true, ".eot": true,
	".dmg": true, ".iso": true, ".img": true,
	".doc": true, ".docx": true, ".xls": true, ".xlsx": true, ".ppt": true, ".pptx": true,
}

func videoMediaTypeByExt(ext string) string {
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".ogv":
		return "video/ogg"
	case ".mkv":
		return "video/x-matroska"
	default:
		return ""
	}
}

func audioMediaTypeByExt(ext string) string {
	switch ext {
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".flac":
		return "audio/flac"
	case ".aac":
		return "audio/aac"
	case ".opus":
		return "audio/opus"
	default:
		return ""
	}
}

func isMarkdownExt(ext string) bool {
	return ext == ".md" || ext == ".mdx" || ext == ".markdown"
}

func isCodeFile(name, ext string) bool {
	if codeFileExtensions[ext] {
		return true
	}
	lowerName := strings.ToLower(name)
	if codeFileNames[lowerName] {
		return true
	}
	if strings.HasPrefix(lowerName, "dockerfile.") || strings.HasPrefix(lowerName, "makefile.") {
		return true
	}
	return false
}

// classifyFileEntryKind classifies a directory entry by name/extension without
// opening the file (used for fast directory listings in browse_project_files).
func classifyFileEntryKind(name, ext string) string {
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg", ".ico", ".avif":
		return "image"
	case ".pdf":
		return "pdf"
	}
	if videoMediaTypeByExt(ext) != "" {
		return "video"
	}
	if audioMediaTypeByExt(ext) != "" {
		return "audio"
	}
	if isMarkdownExt(ext) {
		return "markdown"
	}
	if isCodeFile(name, ext) {
		return "code"
	}
	if plainTextExtensions[ext] || plainTextNames[strings.ToLower(name)] {
		return "text"
	}
	return "binary"
}

func textMediaTypeByExt(ext string) string {
	switch ext {
	case ".json", ".jsonc", ".json5", ".jsonl", ".ndjson":
		return "application/json; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".xml", ".xhtml":
		return "application/xml; charset=utf-8"
	case ".csv":
		return "text/csv; charset=utf-8"
	case ".tsv":
		return "text/tab-separated-values; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

func classifySessionFile(filePath string, sniff []byte, totalBytes int64) sessionFileClassification {
	name := filepath.Base(filePath)
	ext := strings.ToLower(filepath.Ext(name))

	// 1. Magic-sniffed raster images (PNG, JPEG, GIF, WebP, BMP).
	if imgMIME := tools.SniffImageMIME(sniff); imgMIME != "" {
		return sessionFileClassification{
			Kind:       "image",
			MediaType:  imgMIME,
			IsText:     false,
			RasterMIME: imgMIME,
		}
	}

	// 2. SVG image (raw bytes for <img src={blobUrl}> + optional text source).
	if ext == ".svg" && bytes.IndexByte(sniff, 0) < 0 {
		return sessionFileClassification{
			Kind:      "image",
			MediaType: "image/svg+xml",
			IsText:    false,
		}
	}

	// 3. PDF (by extension or %PDF- magic header).
	if ext == ".pdf" || bytes.HasPrefix(sniff, []byte("%PDF-")) {
		return sessionFileClassification{
			Kind:      "pdf",
			MediaType: "application/pdf",
			IsText:    false,
		}
	}

	// 4. Video by extension.
	if vidMIME := videoMediaTypeByExt(ext); vidMIME != "" {
		return sessionFileClassification{
			Kind:      "video",
			MediaType: vidMIME,
			IsText:    false,
		}
	}

	// 5. Audio by extension.
	if audMIME := audioMediaTypeByExt(ext); audMIME != "" {
		return sessionFileClassification{
			Kind:      "audio",
			MediaType: audMIME,
			IsText:    false,
		}
	}

	// 6. Text / Markdown / Code check: no NUL bytes and valid UTF-8.
	if isValidUTF8TextSniff(sniff, totalBytes > int64(len(sniff))) && !(len(sniff) == 0 && knownBinaryExtensions[ext]) {
		if isMarkdownExt(ext) {
			return sessionFileClassification{
				Kind:      "markdown",
				MediaType: "text/markdown; charset=utf-8",
				IsText:    true,
			}
		}
		if isCodeFile(name, ext) {
			return sessionFileClassification{
				Kind:      "code",
				MediaType: textMediaTypeByExt(ext),
				IsText:    true,
			}
		}
		return sessionFileClassification{
			Kind:      "text",
			MediaType: textMediaTypeByExt(ext),
			IsText:    true,
		}
	}

	// 7. Fallback binary.
	mt := "application/octet-stream"
	if len(sniff) > 0 {
		mt = http.DetectContentType(sniff)
	}
	return sessionFileClassification{
		Kind:      "binary",
		MediaType: mt,
		IsText:    false,
	}
}

func isValidUTF8TextSniff(sniff []byte, moreBytes bool) bool {
	if len(sniff) == 0 {
		return true
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return false
	}
	check := sniff
	if moreBytes {
		check = trimIncompleteUTF8Tail(check)
	}
	return utf8.Valid(check)
}

// trimIncompleteUTF8Tail removes a partial trailing multi-byte UTF-8 sequence
// (1..3 bytes) when a stream is truncated at an arbitrary byte offset.
func trimIncompleteUTF8Tail(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	maxBack := 4
	if len(b) < maxBack {
		maxBack = len(b)
	}
	for back := 1; back <= maxBack; back++ {
		idx := len(b) - back
		if utf8.RuneStart(b[idx]) {
			if utf8.FullRune(b[idx:]) {
				return b
			}
			return b[:idx]
		}
	}
	return b
}

// snapUTF8FileLimit returns the largest byte length <= limit that ends on a
// valid UTF-8 rune boundary without reading the full file.
func snapUTF8FileLimit(f *os.File, limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	start := limit - 4
	if start < 0 {
		start = 0
	}
	tail := make([]byte, int(limit-start))
	n, err := f.ReadAt(tail, start)
	if err != nil && err != io.EOF {
		return limit
	}
	if n <= 0 {
		return limit
	}
	tail = tail[:n]
	trimmed := trimIncompleteUTF8Tail(tail)
	drop := len(tail) - len(trimmed)
	return start + int64(n) - int64(drop)
}

func decodeFileImageDimensions(f *os.File) (int, int) {
	head := make([]byte, sessionFileImageHeaderMaxBytes)
	n, err := f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return 0, 0
	}
	if n <= 0 {
		return 0, 0
	}
	w, h, _, dimErr := tools.DecodeImageDimensions(head[:n])
	if dimErr != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}
