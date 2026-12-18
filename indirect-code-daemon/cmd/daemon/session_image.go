package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/plugins"
)

const sessionImageVerbatimMaxBytes = 8 << 20 // 8 MiB

type sessionImagePayload struct {
	MediaType string
	Data      string
	SHA256    string
	Width     int
	Height    int
	Bytes     int
}

func (s *wsServer) onGetSessionImage(requestID, sessionID, rawPath string) {
	sendErr := func(errMsg string) {
		s.emit(map[string]any{
			"type":      "session_image_data",
			"hostId":    s.host(),
			"requestId": requestID,
			"sessionId": sessionID,
			"path":      rawPath,
			"error":     errMsg,
		})
	}

	if strings.TrimSpace(sessionID) == "" {
		sendErr("sessionId is required")
		return
	}
	if strings.TrimSpace(rawPath) == "" {
		sendErr("path is required")
		return
	}
	if s.dataDir == "" {
		sendErr("session storage unavailable")
		return
	}
	if sessionPurged(s.dataDir, sessionID) || (s.sessions != nil && s.sessions.isDeleted(sessionID)) {
		sendErr("session was deleted")
		return
	}

	if s.sessionImgSem != nil {
		select {
		case s.sessionImgSem <- struct{}{}:
			defer func() { <-s.sessionImgSem }()
		default:
			sendErr("Host busy")
			return
		}
	}

	rec := s.readRecord(sessionID)
	if rec == nil {
		sendErr("session not found")
		return
	}

	store := newDiskStore(s.dataDir)
	rootDir := store.rootDir()
	projectDir := strings.TrimSpace(rec.CWD)
	brainDir := store.brainDir(sessionID)
	swarmScratch := passiveSwarmScratchDir(rootDir, sessionID, rec.SessionKind, rec.SwarmID, rec.Skills, nil, s.swarms)
	pdfCacheDir := ""
	if rootDir != "" {
		pdfCacheDir = filepath.Join(rootDir, "pdf_cache")
	}

	payload, err := readConfinedSessionImage(rawPath, projectDir, brainDir, swarmScratch, pdfCacheDir, rootDir, s.dataDir)
	if err != nil {
		sendErr(err.Error())
		return
	}

	s.emit(map[string]any{
		"type":      "session_image_data",
		"hostId":    s.host(),
		"requestId": requestID,
		"sessionId": sessionID,
		"path":      rawPath,
		"mediaType": payload.MediaType,
		"data":      payload.Data,
		"sha256":    payload.SHA256,
		"width":     payload.Width,
		"height":    payload.Height,
		"bytes":     payload.Bytes,
	})
}

func readConfinedSessionImage(rawPath, projectDir, brainDir, swarmScratchDir, pdfCacheDir, rootDir, dataDir string) (sessionImagePayload, error) {
	candPath, err := normalizeAndResolveSessionImagePath(rawPath, projectDir, brainDir, swarmScratchDir)
	if err != nil {
		return sessionImagePayload{}, err
	}

	// Resolve symlinks on the target and verify it exists.
	evalTarget, err := plugins.EvalPath(candPath)
	if err != nil {
		return sessionImagePayload{}, fmt.Errorf("image unavailable: %w", err)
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
		return sessionImagePayload{}, fmt.Errorf("no allowed image directories for session")
	}

	var matchedEval *rootEntry
	for i := range roots {
		if isPathStrictlyInside(roots[i].canon, evalTarget) {
			matchedEval = &roots[i]
			break
		}
	}
	if matchedEval == nil {
		return sessionImagePayload{}, fmt.Errorf("image path is outside allowed session directories")
	}

	// Prevent a symlink inside brain/scratch/pdf_cache from escaping into another root.
	for i := range roots {
		r := &roots[i]
		if r.kind == "workspace" {
			continue
		}
		if isPathStrictlyInside(r.raw, absCand) || isPathStrictlyInside(r.canon, absCand) {
			if !isPathStrictlyInside(r.canon, evalTarget) {
				return sessionImagePayload{}, fmt.Errorf("image path escapes %s directory", r.kind)
			}
		}
	}

	// Reject protected workspace/credential files everywhere (.env*, .git/config, .git/hooks, .indirect, keys, etc.).
	if prot, reason := tools.IsProtectedWorkspacePath(projectDir, absCand, false); prot {
		return sessionImagePayload{}, fmt.Errorf("permission denied: %s", reason)
	}
	if prot, reason := tools.IsProtectedWorkspacePath(projectDir, evalTarget, false); prot {
		return sessionImagePayload{}, fmt.Errorf("permission denied: %s", reason)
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
			return sessionImagePayload{}, fmt.Errorf("permission denied: protected daemon path")
		}
	} else {
		// Even inside an allowed daemon subtree, verify the lexical path itself isn't pointing from outside into a sensitive path.
		if !isPathStrictlyInside(matchedEval.raw, absCand) && !isPathStrictlyInside(matchedEval.canon, absCand) {
			if tools.IsSensitiveDaemonPathWithRoots(absCand, daemonRoots) {
				return sessionImagePayload{}, fmt.Errorf("permission denied: protected daemon path")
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
				return sessionImagePayload{}, err
			}
		}
	}

	fi, err := os.Stat(evalTarget)
	if err != nil {
		return sessionImagePayload{}, fmt.Errorf("stat image: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return sessionImagePayload{}, fmt.Errorf("image path is not a regular file")
	}
	if fi.Size() > tools.MaxRawImageFileBytes {
		return sessionImagePayload{}, fmt.Errorf("image exceeds 50 MiB limit (%d bytes)", fi.Size())
	}

	f, err := os.Open(evalTarget)
	if err != nil {
		return sessionImagePayload{}, fmt.Errorf("open image: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, tools.MaxRawImageFileBytes+1))
	if err != nil {
		return sessionImagePayload{}, fmt.Errorf("read image: %w", err)
	}
	if len(data) > tools.MaxRawImageFileBytes {
		return sessionImagePayload{}, fmt.Errorf("image exceeds 50 MiB limit")
	}

	mime := tools.SniffImageMIME(data)
	if mime == "" {
		return sessionImagePayload{}, fmt.Errorf("unsupported file type (only PNG, JPEG, GIF, WebP, and BMP images are allowed)")
	}

	// Serve compact PNG/JPEG/GIF/WebP (<= 8 MiB) verbatim for crisp native fullscreen zoom.
	if mime != "image/bmp" && len(data) <= sessionImageVerbatimMaxBytes {
		w, h, _, dimErr := tools.DecodeImageDimensions(data)
		if dimErr != nil {
			if strings.Contains(dimErr.Error(), "exceed maximum allowed pixel limit") || mime != "image/webp" {
				return sessionImagePayload{}, fmt.Errorf("invalid or unsafe image: %w", dimErr)
			}
			// Extended/animated WebP containers unsupported by x/image/webp may still serve verbatim.
			w, h = 0, 0
		}
		sum := sha256.Sum256(data)
		return sessionImagePayload{
			MediaType: mime,
			Data:      base64.StdEncoding.EncodeToString(data),
			SHA256:    hex.EncodeToString(sum[:]),
			Width:     w,
			Height:    h,
			Bytes:     len(data),
		}, nil
	}

	// BMP or > 8 MiB images are converted/downscaled cleanly via NormalizeImage.
	norm, err := tools.NormalizeImage(data, mime)
	if err != nil {
		return sessionImagePayload{}, fmt.Errorf("normalize image: %w", err)
	}
	return sessionImagePayload{
		MediaType: norm.MimeType,
		Data:      norm.Data,
		SHA256:    norm.SHA256,
		Width:     norm.Width,
		Height:    norm.Height,
		Bytes:     len(norm.RawBytes),
	}, nil
}

func normalizeAndResolveSessionImagePath(rawPath, projectDir, brainDir, swarmScratchDir string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid image path")
	}

	// Strip optional file:// or file:/// prefix and URL-decode percent escapes.
	if len(p) >= 7 && strings.EqualFold(p[:7], "file://") {
		rest := p[7:]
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
	}
	if p == "" || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid image path")
	}

	// Expand leading $BRAIN_DIR / ${BRAIN_DIR} and $SWARM_SCRATCH / ${SWARM_SCRATCH}.
	if expanded, ok, err := expandLeadingSessionVar(p, "$BRAIN_DIR", "${BRAIN_DIR}", brainDir); err != nil {
		return "", err
	} else if ok {
		p = expanded
	} else if expanded, ok, err := expandLeadingSessionVar(p, "$SWARM_SCRATCH", "${SWARM_SCRATCH}", swarmScratchDir); err != nil {
		return "", err
	} else if ok {
		p = expanded
	}

	// Reject UNC / network share paths.
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("UNC paths are not allowed")
	}

	// Normalize Windows MSYS/Git-Bash paths (/c/..., /cygdrive/c/...).
	p = tools.NormalizePlatformPath(p)

	if filepath.IsAbs(p) || windowsAbsDriveRe.MatchString(p) {
		return filepath.Clean(filepath.FromSlash(p)), nil
	}

	// Relative path: try projectDir first; if not found and path does not escape
	// via "..", fall back to brainDir.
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
	return "", fmt.Errorf("cannot resolve relative image path without session workspace")
}

func expandLeadingSessionVar(p, shortVar, bracedVar, targetDir string) (string, bool, error) {
	for _, prefix := range []string{bracedVar, shortVar} {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := p[len(prefix):]
		if rest != "" && rest[0] != '/' && rest[0] != '\\' {
			continue
		}
		if strings.TrimSpace(targetDir) == "" {
			return "", true, fmt.Errorf("%s is unavailable for this session", shortVar)
		}
		tail := strings.TrimLeft(rest, `/\`)
		if tail == "" {
			return filepath.Clean(targetDir), true, nil
		}
		return filepath.Join(targetDir, filepath.FromSlash(tail)), true, nil
	}
	return "", false, nil
}
