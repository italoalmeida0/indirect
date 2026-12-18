package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"indirect/indirect-code-daemon/packages/plugins"
)

const (
	swarmMaxScreenshots     = 48
	swarmMaxScreenshotBytes = 20 << 20 // 20 MiB
	swarmMaxCaptionRunes    = 80
)

var (
	swarmScreenshotLineRe = regexp.MustCompile(`(?i)^\s*Screenshot:\s*(.+?)\s*(?:\|\s*(.*))?$`)
	windowsAbsDriveRe     = regexp.MustCompile(`^[A-Za-z]:[/\\]`)
)

// normalizeCrossPlatformAbsPath accepts both POSIX absolute paths ("/...") and
// Windows absolute drive paths ("C:\...", "C:/..."), plus Windows MSYS/Git-Bash
// drive paths ("/c/...", "/cygdrive/c/...") on Windows, while rejecting relative
// paths, UNC paths ("\\server\share"), NUL bytes, and URL-encoded traversals.
func normalizeCrossPlatformAbsPath(raw string) (string, bool) {
	return normalizeCrossPlatformAbsPathForOS(raw, runtime.GOOS == "windows")
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// convertWindowsMSYSAbsPath converts MSYS/Git-Bash drive paths ("/c/...",
// "/C/...", "/cygdrive/c/...") into "C:/..." drive paths while leaving
// non-drive POSIX paths ("/etc/passwd", "/tmp/foo", "/cygdrive/foo/bar")
// untouched.
func convertWindowsMSYSAbsPath(p string) (string, bool) {
	if len(p) < 2 || p[0] != '/' {
		return "", false
	}
	if len(p) >= len("/cygdrive/c") && strings.EqualFold(p[:len("/cygdrive/")], "/cygdrive/") {
		rest := p[len("/cygdrive/"):]
		if len(rest) >= 1 && isASCIIAlphaByte(rest[0]) && (len(rest) == 1 || rest[1] == '/' || rest[1] == '\\') {
			drive := strings.ToUpper(rest[:1])
			if len(rest) == 1 {
				return drive + ":/", true
			}
			return drive + ":" + strings.ReplaceAll(rest[1:], `\`, `/`), true
		}
		return "", false
	}
	if isASCIIAlphaByte(p[1]) && (len(p) == 2 || p[2] == '/' || p[2] == '\\') {
		drive := strings.ToUpper(p[1:2])
		if len(p) == 2 {
			return drive + ":/", true
		}
		return drive + ":" + strings.ReplaceAll(p[2:], `\`, `/`), true
	}
	return "", false
}

func normalizeCrossPlatformAbsPathForOS(raw string, isWindows bool) (string, bool) {
	p := strings.TrimSpace(raw)
	// Strip optional wrapping quotes or backticks.
	if len(p) >= 2 && ((p[0] == '`' && p[len(p)-1] == '`') || (p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'')) {
		p = strings.TrimSpace(p[1 : len(p)-1])
	}
	if p == "" || strings.ContainsRune(p, 0) {
		return "", false
	}
	// Reject UNC / extended device paths.
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return "", false
	}
	if isWindows {
		if converted, ok := convertWindowsMSYSAbsPath(p); ok {
			p = converted
		}
	}
	if windowsAbsDriveRe.MatchString(p) {
		// Normalize drive letter uppercase and forward slashes for portable identity.
		drive := strings.ToUpper(p[:1])
		rest := strings.ReplaceAll(p[2:], `\`, `/`)
		cleanRest := cleanSlashPath(rest)
		if !strings.HasPrefix(cleanRest, "/") {
			cleanRest = "/" + cleanRest
		}
		return drive + ":" + cleanRest, true
	}
	if strings.HasPrefix(p, "/") {
		return cleanSlashPath(strings.ReplaceAll(p, `\`, `/`)), true
	}
	return "", false
}

func cleanSlashPath(p string) string {
	parts := strings.Split(p, "/")
	stack := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		stack = append(stack, part)
	}
	return "/" + strings.Join(stack, "/")
}

func screenshotDedupKey(normPath string) string {
	if windowsAbsDriveRe.MatchString(normPath) || runtime.GOOS == "windows" {
		return strings.ToLower(normPath)
	}
	return normPath
}

func screenshotIDForPath(normPath string) string {
	sum := sha256.Sum256([]byte(screenshotDedupKey(normPath)))
	return "shot_" + hex.EncodeToString(sum[:6])
}

// extractScreenshotsFromPost parses "Screenshot: <abs_path> | <caption>" lines
// ONLY from worker posts (ignoring coordinator and monitor posts so briefs do
// not pollute the timeline).
func extractScreenshotsFromPost(post SwarmBoardMessage, authorRole string) []SwarmScreenshotRef {
	if post.Kind == swarmMsgKindControl || authorRole != swarmRoleWorker {
		return nil
	}
	if isSwarmObserverRoleOrName(authorRole, post.Agent) {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(post.Text, "\r\n", "\n"), "\n")
	var out []SwarmScreenshotRef
	seen := map[string]bool{}
	for _, line := range lines {
		m := swarmScreenshotLineRe.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		normPath, ok := normalizeCrossPlatformAbsPath(m[1])
		if !ok {
			continue
		}
		key := screenshotDedupKey(normPath)
		if seen[key] {
			continue
		}
		seen[key] = true
		caption := ""
		if len(m) >= 3 {
			caption = trimRunesExact(strings.TrimSpace(m[2]), swarmMaxCaptionRunes)
		}
		out = append(out, SwarmScreenshotRef{
			ID:      screenshotIDForPath(normPath),
			Seq:     post.Seq,
			Agent:   post.Agent,
			Path:    normPath,
			Caption: caption,
			Time:    post.Time,
		})
	}
	return out
}

// screenshotFileExists reports whether normPath currently exists on disk as a
// regular file (following symlinks, matching readConfinedSwarmScreenshot).
func screenshotFileExists(normPath string) bool {
	if strings.TrimSpace(normPath) == "" {
		return false
	}
	fi, err := os.Stat(filepath.FromSlash(normPath))
	if err != nil {
		return false
	}
	return fi.Mode().IsRegular()
}

// pruneMissingScreenshots removes entries whose backing file is no longer a
// regular file on disk, preserving chronological order and reporting whether
// any entry was dropped.
func pruneMissingScreenshots(shots []SwarmScreenshotRef) ([]SwarmScreenshotRef, bool) {
	if len(shots) == 0 {
		return shots, false
	}
	var kept []SwarmScreenshotRef
	dropped := false
	for i, s := range shots {
		if screenshotFileExists(s.Path) {
			if kept != nil {
				kept = append(kept, s)
			}
			continue
		}
		if !dropped {
			dropped = true
			kept = make([]SwarmScreenshotRef, 0, len(shots)-1)
			kept = append(kept, shots[:i]...)
		}
	}
	if !dropped {
		return shots, false
	}
	return kept, true
}

// upsertSwarmScreenshots merges incoming worker screenshot refs into existing
// using a newest-preserving sliding window capped at maxKeep:
//   - When checkExists is true, missing files in existing and incoming are
//     pruned/skipped before enforcing the cap.
//   - Re-posting an already registered resolved path replaces the prior entry
//     with refreshed metadata and advances it to the newest chronological position.
//   - When total entries exceed maxKeep, the oldest entries are evicted.
// Returns the updated screenshot window and the subset of incoming refs retained.
func upsertSwarmScreenshots(existing, incoming []SwarmScreenshotRef, checkExists bool, maxKeep int) ([]SwarmScreenshotRef, []SwarmScreenshotRef) {
	if maxKeep <= 0 {
		maxKeep = swarmMaxScreenshots
	}
	cur := existing
	if checkExists {
		cur, _ = pruneMissingScreenshots(cur)
	}
	out := append([]SwarmScreenshotRef(nil), cur...)
	var accepted []SwarmScreenshotRef
	for _, ref := range incoming {
		if checkExists && !screenshotFileExists(ref.Path) {
			continue
		}
		k := screenshotDedupKey(ref.Path)
		for i := 0; i < len(out); i++ {
			if screenshotDedupKey(out[i].Path) == k {
				out = append(out[:i], out[i+1:]...)
				break
			}
		}
		out = append(out, ref)
		accepted = append(accepted, ref)
	}
	if len(out) > maxKeep {
		out = append([]SwarmScreenshotRef(nil), out[len(out)-maxKeep:]...)
	}
	if len(accepted) > maxKeep {
		accepted = append([]SwarmScreenshotRef(nil), accepted[len(accepted)-maxKeep:]...)
	}
	return out, accepted
}

// rebuildScreenshots extracts up to swarmMaxScreenshots newest unique worker
// screenshots across posts in chronological order. Re-posted paths refresh
// their metadata and move to the newest position. When checkExists is true,
// files missing from disk are skipped before enforcing the sliding-window cap.
func rebuildScreenshots(posts []SwarmBoardMessage, roster map[string]*swarmMemberState, checkExists bool) []SwarmScreenshotRef {
	var out []SwarmScreenshotRef
	idxByKey := map[string]int{}
	var existsCache map[string]bool
	if checkExists {
		existsCache = map[string]bool{}
	}
	for _, p := range posts {
		if p.Kind == swarmMsgKindControl {
			continue
		}
		role := ""
		if m, ok := roster[p.Agent]; ok && m != nil {
			role = m.Role
		}
		if role != swarmRoleWorker {
			continue
		}
		for _, ref := range extractScreenshotsFromPost(p, role) {
			k := screenshotDedupKey(ref.Path)
			if checkExists {
				ok, cached := existsCache[k]
				if !cached {
					ok = screenshotFileExists(ref.Path)
					existsCache[k] = ok
				}
				if !ok {
					continue
				}
			}
			if oldIdx, exists := idxByKey[k]; exists {
				out[oldIdx].Path = ""
			}
			idxByKey[k] = len(out)
			out = append(out, ref)
		}
	}
	compacted := out[:0]
	for _, ref := range out {
		if ref.Path != "" {
			compacted = append(compacted, ref)
		}
	}
	if len(compacted) == 0 {
		return nil
	}
	if len(compacted) > swarmMaxScreenshots {
		compacted = compacted[len(compacted)-swarmMaxScreenshots:]
	}
	return append([]SwarmScreenshotRef(nil), compacted...)
}

// detectAllowedImageMIME validates magic bytes and allows ONLY png, jpeg, webp, gif.
func detectAllowedImageMIME(data []byte) (string, bool) {
	if len(data) < 12 {
		return "", false
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if bytes.HasPrefix(data, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}) {
		return "image/png", true
	}
	// JPEG: FF D8 FF
	if bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
		return "image/jpeg", true
	}
	// GIF: GIF87a or GIF89a
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif", true
	}
	// WEBP: RIFF....WEBP
	if bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	return "", false
}

// readConfinedSwarmScreenshot validates that rawPath resolves via EvalPath
// strictly inside one of allowedRoots (swarm worker brain dirs or workspace /
// worktree roots), is a regular file <= 20 MiB with allowed image magic bytes,
// and returns (mediaType, base64Data, sha256Hex, err).
func readConfinedSwarmScreenshot(rawPath string, allowedRoots []string) (mediaType, b64Data, sumHex string, err error) {
	normPath, ok := normalizeCrossPlatformAbsPath(rawPath)
	if !ok {
		return "", "", "", fmt.Errorf("invalid screenshot path")
	}
	osPath := filepath.FromSlash(normPath)
	evalTarget, err := plugins.EvalPath(osPath)
	if err != nil {
		return "", "", "", fmt.Errorf("screenshot file unavailable: %w", err)
	}
	evalTarget = filepath.Clean(evalTarget)

	// Verify strict confinement within at least one canonical allowed root.
	confined := false
	for _, root := range allowedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		evalRoot, rerr := plugins.EvalPath(root)
		if rerr != nil {
			continue
		}
		evalRoot = filepath.Clean(evalRoot)
		if isPathStrictlyInside(evalRoot, evalTarget) {
			confined = true
			break
		}
	}
	if !confined {
		return "", "", "", fmt.Errorf("screenshot path is outside allowed swarm workspace/brain directories")
	}

	fi, err := os.Stat(evalTarget)
	if err != nil {
		return "", "", "", fmt.Errorf("stat screenshot: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", "", "", fmt.Errorf("screenshot path is not a regular file")
	}
	if fi.Size() > swarmMaxScreenshotBytes {
		return "", "", "", fmt.Errorf("screenshot exceeds 20 MiB limit (%d bytes)", fi.Size())
	}

	f, err := os.Open(evalTarget)
	if err != nil {
		return "", "", "", fmt.Errorf("open screenshot: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, swarmMaxScreenshotBytes+1))
	if err != nil {
		return "", "", "", fmt.Errorf("read screenshot: %w", err)
	}
	if len(data) > swarmMaxScreenshotBytes {
		return "", "", "", fmt.Errorf("screenshot exceeds 20 MiB limit")
	}
	mime, valid := detectAllowedImageMIME(data)
	if !valid {
		return "", "", "", fmt.Errorf("unsupported screenshot format (expected PNG, JPEG, WebP, or GIF)")
	}
	sum := sha256.Sum256(data)
	return mime, base64.StdEncoding.EncodeToString(data), hex.EncodeToString(sum[:]), nil
}

func isPathStrictlyInside(root, target string) bool {
	if runtime.GOOS == "windows" {
		root = strings.ToLower(root)
		target = strings.ToLower(target)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(rel, "../") {
		return false
	}
	return true
}

func trimRunesExact(s string, maxRunes int) string {
	runes := []rune(s)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}
