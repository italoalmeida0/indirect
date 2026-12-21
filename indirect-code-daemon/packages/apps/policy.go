package apps

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	notifyRateLimitMax    = 10
	notifyRateLimitWindow = time.Minute
)

var (
	// alwaysProtectedFileNames are blocked unconditionally anywhere on disk,
	// matching tools.IsHardBlockedDaemonSecretPath.
	alwaysProtectedFileNames = map[string]bool{
		"secrets.json":          true,
		"secrets.enc":           true,
		"secrets_transport.key": true,
		"mcp_secrets.json":      true,
		"mcp_oauth_tokens.json": true,
		"admin-ipc.json":        true,
		"daemon-token":          true,
	}

	// daemonDirProtectedFileNames are blocked whenever located under a daemon
	// config/slot directory (while still allowing an app's own data/files/config.json).
	daemonDirProtectedFileNames = map[string]bool{
		"config.json":     true,
		"mcp_config.json": true,
		"projects.json":   true,
	}

	// IPv6 transition / embedding CIDR blocks used to prevent SSRF bypasses.
	_, cidrNAT64WellKnown, _ = net.ParseCIDR("64:ff9b::/96")
	_, cidrNAT64Local, _     = net.ParseCIDR("64:ff9b:1::/48")
	_, cidr6to4, _           = net.ParseCIDR("2002::/16")
	_, cidrTeredo, _         = net.ParseCIDR("2001::/32")
)

type resolvedFolderRule struct {
	root   string
	access string // "read" | "read-write"
}

// AppPolicy enforces filesystem, network, AI, notification, secret, and shell
// capabilities for one Personal App backend instance.
type AppPolicy struct {
	appDir               string
	appDirReal           string
	metaDirReal          string
	filesDir             string
	filesDirReal         string
	configDir            string
	configReal           string
	rootDir              string
	daemonDataDir        string
	protectedDaemonRoots []string
	caps                 AppCapabilities

	folderRules  []resolvedFolderRule
	secretSet    map[string]bool
	blockedPorts map[int]bool

	notifyMu    sync.Mutex
	notifyTimes []time.Time
}

// NewAppPolicy constructs an AppPolicy for an app runtime.
// filesDir defaults to <appDir>/data/files when empty.
// Optional extraDaemonDirs may pass daemon rootDir, dataDir, etc. to isolate
// the full Indirect daemon storage tree from this app.
func NewAppPolicy(appDir, filesDir, configDir string, caps AppCapabilities, blockedLoopbackPorts []int, extraDaemonDirs ...string) *AppPolicy {
	dirs := DaemonProtectedDirs{ConfigDir: configDir}
	var extras []string
	if len(extraDaemonDirs) >= 1 {
		dirs.RootDir = extraDaemonDirs[0]
	}
	if len(extraDaemonDirs) >= 2 {
		dirs.DataDir = extraDaemonDirs[1]
	}
	if len(extraDaemonDirs) > 2 {
		extras = extraDaemonDirs[2:]
	}
	return newAppPolicy(appDir, filesDir, dirs, caps, blockedLoopbackPorts, extras...)
}

// NewAppPolicyWithDaemonDirs constructs an AppPolicy with explicit Indirect
// daemon protected directories (rootDir, dataDir, configDir).
func NewAppPolicyWithDaemonDirs(appDir, filesDir string, daemonDirs DaemonProtectedDirs, caps AppCapabilities, blockedLoopbackPorts []int) *AppPolicy {
	return newAppPolicy(appDir, filesDir, daemonDirs, caps, blockedLoopbackPorts)
}

func newAppPolicy(appDir, filesDir string, daemonDirs DaemonProtectedDirs, caps AppCapabilities, blockedLoopbackPorts []int, extraDirs ...string) *AppPolicy {
	_ = NormalizeCapabilities(&caps)
	absApp, _ := filepath.Abs(appDir)
	appReal, err := canonicalOrParent(absApp)
	if err != nil {
		appReal = filepath.Clean(absApp)
	}
	appReal = filepath.Clean(stripWindowsExtendedPrefix(appReal))

	if filesDir == "" {
		filesDir = filepath.Join(absApp, "data", "files")
	}
	absFiles, _ := filepath.Abs(filesDir)
	filesReal, err := canonicalOrParent(absFiles)
	if err != nil {
		filesReal = filepath.Clean(absFiles)
	}
	filesReal = filepath.Clean(stripWindowsExtendedPrefix(filesReal))

	metaReal := filepath.Clean(filepath.Join(appReal, ".meta"))

	resolveCanonicalDir := func(dir string) string {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return ""
		}
		absD, aerr := filepath.Abs(trimmed)
		if aerr != nil {
			return ""
		}
		if r, cerr := canonicalOrParent(absD); cerr == nil {
			return filepath.Clean(stripWindowsExtendedPrefix(r))
		}
		return filepath.Clean(stripWindowsExtendedPrefix(absD))
	}

	configDir := strings.TrimSpace(daemonDirs.ConfigDir)
	configReal := resolveCanonicalDir(configDir)

	var protectedDaemonRoots []string
	seenProtected := make(map[string]bool)
	addProtectedRoot := func(cand string, expandSlotsParent bool) {
		c := filepath.Clean(stripWindowsExtendedPrefix(strings.TrimSpace(cand)))
		if c == "" || filepath.Dir(c) == c {
			return
		}
		key := c
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if !seenProtected[key] {
			seenProtected[key] = true
			protectedDaemonRoots = append(protectedDaemonRoots, c)
		}
		if expandSlotsParent {
			parent := filepath.Dir(c)
			if strings.EqualFold(filepath.Base(parent), "slots") {
				if grand := filepath.Dir(parent); grand != parent && filepath.Dir(grand) != grand {
					gKey := grand
					if runtime.GOOS == "windows" {
						gKey = strings.ToLower(gKey)
					}
					if !seenProtected[gKey] {
						seenProtected[gKey] = true
						protectedDaemonRoots = append(protectedDaemonRoots, grand)
					}
				}
			}
		}
	}

	if configReal != "" {
		addProtectedRoot(configReal, true)
	}
	if rootReal := resolveCanonicalDir(daemonDirs.RootDir); rootReal != "" {
		addProtectedRoot(rootReal, true)
	}
	if dataReal := resolveCanonicalDir(daemonDirs.DataDir); dataReal != "" {
		addProtectedRoot(dataReal, true)
	}
	for _, ex := range extraDirs {
		if exReal := resolveCanonicalDir(ex); exReal != "" {
			addProtectedRoot(exReal, true)
		}
	}
	// Protect <appsParent> whenever this app resides inside an "apps/" container
	// directory so sibling apps and .meta-builtins.json are always isolated,
	// without broadening to an enclosing temp directory in unit tests.
	if appParentReal := filepath.Dir(appReal); strings.EqualFold(filepath.Base(appParentReal), "apps") {
		addProtectedRoot(appParentReal, false)
	} else if appParentAbs := filepath.Dir(absApp); strings.EqualFold(filepath.Base(appParentAbs), "apps") {
		if resolvedParent := resolveCanonicalDir(appParentAbs); resolvedParent != "" {
			addProtectedRoot(resolvedParent, false)
		}
	}

	var folderRules []resolvedFolderRule
	for _, r := range caps.FS.Paths {
		expanded := expandTildePath(r.Path)
		absR, aerr := filepath.Abs(expanded)
		if aerr != nil {
			continue
		}
		realR, cerr := canonicalOrParent(absR)
		if cerr != nil {
			realR = filepath.Clean(absR)
		}
		realR = filepath.Clean(stripWindowsExtendedPrefix(realR))
		access := r.Access
		if access == "" {
			access = "read"
		}
		folderRules = append(folderRules, resolvedFolderRule{root: realR, access: access})
	}

	secretSet := make(map[string]bool, len(caps.Secrets))
	for _, s := range caps.Secrets {
		secretSet[s] = true
	}

	blockedPorts := make(map[int]bool, len(blockedLoopbackPorts))
	for _, p := range blockedLoopbackPorts {
		if p > 0 {
			blockedPorts[p] = true
		}
	}

	return &AppPolicy{
		appDir:               absApp,
		appDirReal:           appReal,
		metaDirReal:          metaReal,
		filesDir:             absFiles,
		filesDirReal:         filesReal,
		configDir:            configDir,
		configReal:           configReal,
		rootDir:              strings.TrimSpace(daemonDirs.RootDir),
		daemonDataDir:        strings.TrimSpace(daemonDirs.DataDir),
		protectedDaemonRoots: protectedDaemonRoots,
		caps:                 caps,
		folderRules:          folderRules,
		secretSet:            secretSet,
		blockedPorts:         blockedPorts,
	}
}

// BlockLoopbackPort adds a loopback port that must NEVER be reachable from the app.
func (p *AppPolicy) BlockLoopbackPort(port int) {
	if port > 0 {
		p.blockedPorts[port] = true
	}
}

// AppDataDir returns the app's sandboxed data/files directory.
func (p *AppPolicy) AppDataDir() string {
	return p.filesDir
}

// Roots returns the list of filesystem roots accessible under the current FS mode.
func (p *AppPolicy) Roots() []AppFsPathRule {
	switch p.caps.FS.Mode {
	case FsModeFullPC:
		out := []AppFsPathRule{
			{Path: p.filesDir, Access: "read-write"},
		}
		return append(out, enumerateFullPCRoots()...)
	case FsModeFolders:
		out := []AppFsPathRule{
			{Path: p.filesDir, Access: "read-write"},
		}
		for _, r := range p.folderRules {
			out = append(out, AppFsPathRule{Path: r.root, Access: r.access})
		}
		return out
	default:
		return []AppFsPathRule{
			{Path: p.filesDir, Access: "read-write"},
		}
	}
}

// ResolveAppFilePath resolves a path given to app.files.*:
// expands `~`, resolves relative paths against `<appDir>/data/files`.
func (p *AppPolicy) ResolveAppFilePath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." {
		return p.filesDir, nil
	}
	if strings.ContainsRune(s, '\x00') {
		return "", errors.New("EACCES: invalid null byte in path")
	}
	s = expandTildePath(s)
	if filepath.IsAbs(s) {
		return filepath.Clean(s), nil
	}
	return filepath.Clean(filepath.Join(p.filesDir, filepath.FromSlash(s))), nil
}

// CheckFSRead verifies whether reading targetPath is allowed and returns the resolved canonical path.
func (p *AppPolicy) CheckFSRead(targetPath string) (string, error) {
	return p.checkFS(targetPath, false)
}

// CheckFSWrite verifies whether writing/deleting targetPath is allowed and returns the resolved canonical path.
func (p *AppPolicy) CheckFSWrite(targetPath string) (string, error) {
	return p.checkFS(targetPath, true)
}

// CheckFSWriteNoFollowLeaf verifies write/remove/rename permission on targetPath
// WITHOUT dereferencing a symlink at the final path component. It canonicalizes
// only the parent directory, validates both the parent directory and the no-follow
// leaf path against capability mode and protected daemon rules, and rejects
// filesystem roots.
func (p *AppPolicy) CheckFSWriteNoFollowLeaf(targetPath string) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", errors.New("EACCES: empty path")
	}
	if strings.ContainsRune(targetPath, '\x00') {
		return "", errors.New("EACCES: invalid null byte in path")
	}
	normInput := stripWindowsExtendedPrefix(targetPath)
	if runtime.GOOS == "windows" && hasWindowsADS(normInput) {
		return "", fmt.Errorf("EACCES: NTFS alternate data streams are denied (%q)", targetPath)
	}
	abs, err := filepath.Abs(expandTildePath(normInput))
	if err != nil {
		return "", fmt.Errorf("EACCES: cannot resolve path %q: %w", targetPath, err)
	}
	abs = filepath.Clean(stripWindowsExtendedPrefix(abs))
	if filepath.Dir(abs) == abs {
		return "", fmt.Errorf("EACCES: write affecting filesystem root %q is denied", targetPath)
	}
	parent := filepath.Dir(abs)
	leaf := filepath.Base(abs)
	if leaf == "" || leaf == "." || leaf == ".." {
		return "", fmt.Errorf("EACCES: invalid leaf path %q", targetPath)
	}

	realParent, err := canonicalOrParent(parent)
	if err != nil {
		return "", fmt.Errorf("EACCES: cannot resolve parent path %q: %w", targetPath, err)
	}
	realParent = filepath.Clean(stripWindowsExtendedPrefix(realParent))
	if runtime.GOOS == "windows" && hasWindowsADS(realParent) {
		return "", fmt.Errorf("EACCES: NTFS alternate data streams are denied (%q)", targetPath)
	}

	noFollow := filepath.Clean(filepath.Join(realParent, leaf))
	if filepath.Dir(noFollow) == noFollow {
		return "", fmt.Errorf("EACCES: write affecting filesystem root %q is denied", targetPath)
	}
	// Resolve Windows 8.3 short names on existing non-symlink leaves without
	// ever dereferencing a symlink at the leaf component.
	if fi, lerr := os.Lstat(noFollow); lerr == nil {
		isLink := fi.Mode()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && fi.Mode()&os.ModeIrregular != 0)
		if !isLink {
			if evaled, eerr := filepath.EvalSymlinks(noFollow); eerr == nil && evaled != "" {
				noFollow = filepath.Clean(stripWindowsExtendedPrefix(evaled))
			}
		}
	}
	if runtime.GOOS == "windows" && hasWindowsADS(noFollow) {
		return "", fmt.Errorf("EACCES: NTFS alternate data streams are denied (%q)", targetPath)
	}
	if filepath.Dir(noFollow) == noFollow {
		return "", fmt.Errorf("EACCES: write affecting filesystem root %q is denied", targetPath)
	}

	if err := p.checkParentForWrite(realParent, parent, targetPath); err != nil {
		return "", err
	}
	if err := p.checkResolvedFS(noFollow, abs, targetPath, true); err != nil {
		return "", err
	}
	return noFollow, nil
}

func (p *AppPolicy) checkFS(targetPath string, write bool) (string, error) {
	if strings.TrimSpace(targetPath) == "" {
		return "", errors.New("EACCES: empty path")
	}
	if strings.ContainsRune(targetPath, '\x00') {
		return "", errors.New("EACCES: invalid null byte in path")
	}
	normInput := stripWindowsExtendedPrefix(targetPath)
	if runtime.GOOS == "windows" && hasWindowsADS(normInput) {
		return "", fmt.Errorf("EACCES: NTFS alternate data streams are denied (%q)", targetPath)
	}
	abs, err := filepath.Abs(expandTildePath(normInput))
	if err != nil {
		return "", fmt.Errorf("EACCES: cannot resolve path %q: %w", targetPath, err)
	}
	realTarget, err := canonicalOrParent(abs)
	if err != nil {
		return "", fmt.Errorf("EACCES: cannot resolve path %q: %w", targetPath, err)
	}
	realTarget = filepath.Clean(stripWindowsExtendedPrefix(realTarget))
	if runtime.GOOS == "windows" && hasWindowsADS(realTarget) {
		return "", fmt.Errorf("EACCES: NTFS alternate data streams are denied (%q)", targetPath)
	}

	if err := p.checkResolvedFS(realTarget, abs, targetPath, write); err != nil {
		return "", err
	}
	return realTarget, nil
}

func (p *AppPolicy) checkParentForWrite(realParent, rawParent, targetPath string) error {
	if isUnderPath(p.metaDirReal, realParent) || isAnyAppMetaPath(realParent) || isAnyAppMetaPath(rawParent) ||
		p.isOwnAppDBPath(realParent) || p.isOwnAppDBPath(rawParent) {
		return fmt.Errorf("EACCES: access to app metadata/db parent %q is denied", targetPath)
	}
	if isUnderPath(p.filesDirReal, realParent) {
		return nil
	}
	if isUnderPath(p.appDirReal, realParent) {
		return fmt.Errorf("EACCES: write inside read-only app directory %q is denied", targetPath)
	}
	if p.isProtectedIndirectPath(realParent, false) || p.isProtectedIndirectPath(rawParent, false) {
		return fmt.Errorf("EACCES: access to protected Indirect daemon path %q is denied", targetPath)
	}
	return p.checkFSCapabilityMode(realParent, targetPath, true)
}

func (p *AppPolicy) checkResolvedFS(realTarget, abs, targetPath string, write bool) error {
	// 1. Always block <appDir>/.meta, ANY */apps/*/.meta, and own <appDir>/data/db*
	// (even in full-pc mode) so apps cannot tamper with state/capabilities/snapshots/DB.
	if isUnderPath(p.metaDirReal, realTarget) || isAnyAppMetaPath(realTarget) || isAnyAppMetaPath(abs) {
		return fmt.Errorf("EACCES: access to app metadata %q is denied", targetPath)
	}
	if p.isOwnAppDBPath(realTarget) || p.isOwnAppDBPath(abs) {
		return fmt.Errorf("EACCES: direct access to app database path %q is denied", targetPath)
	}
	if write && (isUnderPath(realTarget, p.metaDirReal) ||
		isUnderPath(realTarget, p.appDirReal) ||
		isUnderPath(realTarget, p.filesDirReal)) {
		return fmt.Errorf("EACCES: write affecting protected app root %q is denied", targetPath)
	}
	// Own appDir outside filesDirReal is strictly read-only even in full-pc mode.
	if write && isUnderPath(p.appDirReal, realTarget) && !isUnderPath(p.filesDirReal, realTarget) {
		return fmt.Errorf("EACCES: write to read-only app directory %q is denied", targetPath)
	}

	// 2. Always block Indirect daemon secret, config, root, data, and sibling-app paths (EVEN in full-pc mode!).
	if p.isProtectedIndirectPath(realTarget, write) || p.isProtectedIndirectPath(abs, write) {
		return fmt.Errorf("EACCES: access to protected Indirect daemon path %q is denied", targetPath)
	}

	// 3. Enforce FS capability mode.
	return p.checkFSCapabilityMode(realTarget, targetPath, write)
}

func (p *AppPolicy) checkFSCapabilityMode(realTarget, targetPath string, write bool) error {
	mode := p.caps.FS.Mode
	if mode == "" {
		mode = FsModeSandbox
	}

	switch mode {
	case FsModeFullPC:
		return nil

	case FsModeFolders:
		if p.allowedBySandbox(realTarget, write) {
			return nil
		}
		// Match the most specific (longest canonical root) folder rule.
		var best *resolvedFolderRule
		for i := range p.folderRules {
			rule := &p.folderRules[i]
			if !isUnderPath(rule.root, realTarget) {
				continue
			}
			if best == nil || len(rule.root) > len(best.root) || (len(rule.root) == len(best.root) && rule.access == "read-write") {
				best = rule
			}
		}
		if best != nil {
			if !write || best.access == "read-write" {
				return nil
			}
			return fmt.Errorf("EACCES: path %q is read-only under granted folders policy", targetPath)
		}
		return fmt.Errorf("EACCES: path %q is outside granted folders", targetPath)

	default: // FsModeSandbox
		if p.allowedBySandbox(realTarget, write) {
			return nil
		}
		if write {
			return fmt.Errorf("EACCES: write to %q is outside app sandbox files directory", targetPath)
		}
		return fmt.Errorf("EACCES: read of %q is outside app sandbox", targetPath)
	}
}

func (p *AppPolicy) allowedBySandbox(realTarget string, write bool) bool {
	if isUnderPath(p.filesDirReal, realTarget) {
		return true
	}
	if !write && isUnderPath(p.appDirReal, realTarget) {
		return true
	}
	return false
}

func normalizeBaseForSecretMatch(base string) string {
	b := strings.ToLower(strings.TrimSpace(base))
	// Strip Windows NTFS stream suffix or trailing dots/spaces if present.
	if idx := strings.IndexByte(b, ':'); idx >= 0 {
		b = b[:idx]
	}
	b = strings.TrimRight(b, ". ")
	return b
}

// isAnyAppMetaPath reports whether target touches any `<anything>/apps/<appId>/.meta`
// directory or file inside it.
func isAnyAppMetaPath(target string) bool {
	cleaned := strings.ReplaceAll(stripWindowsExtendedPrefix(target), `\`, `/`)
	parts := strings.Split(cleaned, "/")
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "apps") && parts[i+1] != "" && strings.EqualFold(normalizeBaseForSecretMatch(parts[i+2]), ".meta") {
			return true
		}
	}
	return false
}

func (p *AppPolicy) isOwnAppDBPath(normTarget string) bool {
	appDataDir := filepath.Clean(filepath.Join(p.appDirReal, "data"))
	if !isUnderPath(appDataDir, normTarget) || isSamePath(appDataDir, normTarget) {
		return false
	}
	if isUnderPath(p.filesDirReal, normTarget) {
		return false
	}
	rel, err := filepath.Rel(appDataDir, normTarget)
	if err != nil {
		return false
	}
	first := strings.Split(filepath.ToSlash(rel), "/")[0]
	return strings.HasPrefix(normalizeBaseForSecretMatch(first), "db")
}

func (p *AppPolicy) isCarvedOutOwnAppPath(normTarget string, isWrite bool) bool {
	base := normalizeBaseForSecretMatch(filepath.Base(normTarget))
	if alwaysProtectedFileNames[base] {
		return false
	}
	if isUnderPath(p.metaDirReal, normTarget) || isAnyAppMetaPath(normTarget) || p.isOwnAppDBPath(normTarget) {
		return false
	}
	// Carve-out 1: app's own filesDirReal is read-write (except modifying filesDirReal itself).
	if isUnderPath(p.filesDirReal, normTarget) {
		if isWrite && isSamePath(p.filesDirReal, normTarget) {
			return false
		}
		return true
	}
	// Carve-out 2: app's own appDirReal is read-only (excluding .meta and data/db*).
	if !isWrite && isUnderPath(p.appDirReal, normTarget) {
		return true
	}
	return false
}

func hasIndirectCodeDirSegment(target string) bool {
	cleaned := strings.ReplaceAll(stripWindowsExtendedPrefix(target), `\`, `/`)
	for _, part := range strings.Split(cleaned, "/") {
		if normalizeBaseForSecretMatch(part) == ".indirect-code" {
			return true
		}
	}
	return false
}

func (p *AppPolicy) isProtectedIndirectPath(realTarget string, isWrite bool) bool {
	normTarget := filepath.Clean(stripWindowsExtendedPrefix(realTarget))
	slashLower := strings.ToLower(strings.ReplaceAll(normTarget, `\`, `/`))
	base := normalizeBaseForSecretMatch(filepath.Base(normTarget))

	// Unconditionally blocked daemon credential files anywhere on disk.
	if alwaysProtectedFileNames[base] {
		return true
	}
	// Block mcp_pids anywhere.
	if strings.Contains(slashLower, "/mcp_pids/") || strings.HasSuffix(slashLower, "/mcp_pids") {
		return true
	}
	// Block ANY */apps/*/.meta across all apps.
	if isAnyAppMetaPath(normTarget) {
		return true
	}
	// Block own app DB files anywhere under <appDir>/data/db*.
	if p.isOwnAppDBPath(normTarget) {
		return true
	}

	// If the path falls inside this app's explicitly carved-out own space
	// (filesDirReal rw, or appDirReal ro excluding .meta and data/db*), allow it.
	if p.isCarvedOutOwnAppPath(normTarget, isWrite) {
		return false
	}

	// Blanket isolation of <rootDir>, <dataDir>, <configDir>, <appsParent>,
	// and ANY /.indirect-code directory against all read, write, move, and remove
	// access outside the app's own carve-outs above.
	if hasIndirectCodeDirSegment(normTarget) {
		return true
	}
	for _, dir := range p.protectedDaemonRoots {
		if isUnderPath(dir, normTarget) {
			return true
		}
		// Prevent deleting/renaming any protected daemon root or its ancestors.
		if isWrite && isUnderPath(normTarget, dir) {
			return true
		}
	}

	return false
}

func isSamePath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// ---- Network / SSRF Policy ----

// CheckNetworkURL validates whether rawURL is allowed under capabilities.network.
func (p *AppPolicy) CheckNetworkURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("EINVAL: invalid URL %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("EACCES: unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return errors.New("EINVAL: URL hostname is empty")
	}
	port := defaultPortForScheme(scheme)
	if portStr := u.Port(); portStr != "" {
		n, perr := strconv.Atoi(portStr)
		if perr != nil || n <= 0 || n > 65535 {
			return fmt.Errorf("EINVAL: invalid URL port %q", portStr)
		}
		port = n
	}

	if ip := net.ParseIP(host); ip != nil {
		if err := p.checkIPAndPort(ip, port, host); err != nil {
			return err
		}
		if p.caps.Network.LocalNetwork && isPrivateOrLoopbackIP(ip) {
			return nil
		}
		if scheme == "https" && p.caps.Network.AllowAllHttps {
			return nil
		}
		if domainCoveredBy(host, p.caps.Network.Domains) {
			return nil
		}
		return fmt.Errorf("EACCES: network access to %q is not granted", host)
	}

	// Hostname checks.
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if p.blockedPorts[port] {
			return fmt.Errorf("EACCES: loopback IPC port %d is blocked", port)
		}
		if !p.caps.Network.LocalNetwork {
			return fmt.Errorf("EACCES: local network access to %q is not granted", host)
		}
		return nil
	}

	if domainCoveredBy(host, p.caps.Network.Domains) {
		return nil
	}
	if scheme == "https" && p.caps.Network.AllowAllHttps {
		return nil
	}
	if p.caps.Network.LocalNetwork && !strings.Contains(host, ".") {
		// Unqualified LAN hostname (resolved IPs will still be verified at dial time).
		return nil
	}
	return fmt.Errorf("EACCES: network access to %s://%s is not granted", scheme, host)
}

// CheckDialTarget validates a network target (used by both fetchJson and QJS net hooks).
func (p *AppPolicy) CheckDialTarget(target, origHostPort string) error {
	hostPort := target
	if hostPort == "" {
		hostPort = origHostPort
	}
	host, portStr, err := net.SplitHostPort(hostPort)
	port := 0
	if err != nil {
		host = strings.Trim(hostPort, "[]")
	} else {
		port, _ = strconv.Atoi(portStr)
	}
	host = strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	if host == "" {
		return errors.New("EACCES: empty network target")
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := p.checkIPAndPort(ip, port, host); err != nil {
			return err
		}
		if origHostPort != "" {
			origHost := origHostPort
			if h, _, serr := net.SplitHostPort(origHostPort); serr == nil {
				origHost = h
			}
			origHost = strings.ToLower(strings.Trim(strings.TrimSpace(origHost), "[]"))
			if origHost != "" && origHost != host {
				if !p.hostAllowed(origHost, port) {
					return fmt.Errorf("EACCES: network host %q is not granted", origHost)
				}
				return nil
			}
		}
		if isPrivateOrLoopbackIP(ip) && p.caps.Network.LocalNetwork {
			return nil
		}
		if domainCoveredBy(host, p.caps.Network.Domains) {
			return nil
		}
		if p.caps.Network.AllowAllHttps && port == 443 {
			return nil
		}
		return fmt.Errorf("EACCES: network target %q is not granted", hostPort)
	}
	if !p.hostAllowed(host, port) {
		return fmt.Errorf("EACCES: network host %q is not granted", host)
	}
	return nil
}

func (p *AppPolicy) hostAllowed(host string, port int) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if p.blockedPorts[port] {
			return false
		}
		return p.caps.Network.LocalNetwork
	}
	if domainCoveredBy(host, p.caps.Network.Domains) {
		return true
	}
	if p.caps.Network.AllowAllHttps && (port == 443 || port == 0) {
		return true
	}
	return false
}

// SafeDialContext resolves DNS and verifies every IP against SSRF/port rules
// before establishing a TCP connection (defeating DNS rebinding).
func (p *AppPolicy) SafeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("EACCES: invalid dial address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("EACCES: invalid dial port %q", portStr)
	}
	cleanHost := strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))

	var ips []net.IP
	if parsed := net.ParseIP(cleanHost); parsed != nil {
		ips = []net.IP{parsed}
	} else {
		resolved, rerr := net.DefaultResolver.LookupIPAddr(ctx, cleanHost)
		if rerr != nil {
			return nil, rerr
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for %q", cleanHost)
		}
		for _, r := range resolved {
			ips = append(ips, r.IP)
		}
	}

	var allowedIPs []net.IP
	for _, ip := range ips {
		if err := p.checkIPAndPort(ip, port, cleanHost); err != nil {
			return nil, err
		}
		allowedIPs = append(allowedIPs, ip)
	}

	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range allowedIPs {
		conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portStr))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("EACCES: no permitted address for %s", addr)
	}
	return nil, lastErr
}

// NewGuardedHTTPClient returns an http.Client that enforces AppPolicy on every
// dial AND every redirect hop.
func (p *AppPolicy) NewGuardedHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	tr := &http.Transport{
		DialContext:           p.SafeDialContext,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			return p.CheckNetworkURL(req.URL.String())
		},
	}
}

func (p *AppPolicy) checkIPAndPort(ip net.IP, port int, host string) error {
	if ip == nil {
		return fmt.Errorf("EACCES: invalid IP address (%s)", host)
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("EACCES: unspecified address %s (%s) is blocked", ip.String(), host)
	}
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 0 {
		return fmt.Errorf("EACCES: zero-network address %s (%s) is blocked", ip.String(), host)
	}
	if isCloudMetadataIP(ip) {
		return fmt.Errorf("EACCES: cloud metadata address %s (%s) is blocked", ip.String(), host)
	}
	if emb := embeddedIPv4FromTransitionIPv6(ip); emb != nil {
		if emb.IsUnspecified() || emb[0] == 0 {
			return fmt.Errorf("EACCES: unspecified transition address %s (%s) is blocked", ip.String(), host)
		}
		if isCloudMetadataIP(emb) {
			return fmt.Errorf("EACCES: cloud metadata transition address %s (%s) is blocked", ip.String(), host)
		}
		if emb.IsLoopback() && p.blockedPorts[port] {
			return fmt.Errorf("EACCES: loopback IPC port %d is blocked", port)
		}
	}
	if ip.IsLoopback() {
		if p.blockedPorts[port] {
			return fmt.Errorf("EACCES: loopback IPC port %d is blocked", port)
		}
		if !p.caps.Network.LocalNetwork {
			return fmt.Errorf("EACCES: loopback address %s is blocked (localNetwork not granted)", ip.String())
		}
		return nil
	}
	if isPrivateOrSpecialIP(ip) {
		if !p.caps.Network.LocalNetwork {
			return fmt.Errorf("EACCES: private/LAN address %s is blocked (localNetwork not granted)", ip.String())
		}
		return nil
	}
	return nil
}

// embeddedIPv4FromTransitionIPv6 extracts an embedded IPv4 address from NAT64
// (64:ff9b::/96, 64:ff9b:1::/48), 6to4 (2002::/16), Teredo (2001:0000::/32),
// or deprecated IPv4-compatible (::/96 excluding :: and ::1) IPv6 addresses.
func embeddedIPv4FromTransitionIPv6(ip net.IP) net.IP {
	if ip == nil || ip.To4() != nil {
		return nil
	}
	ip16 := ip.To16()
	if len(ip16) != net.IPv6len {
		return nil
	}
	if cidrNAT64WellKnown != nil && cidrNAT64WellKnown.Contains(ip16) {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	if cidrNAT64Local != nil && cidrNAT64Local.Contains(ip16) {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	if cidr6to4 != nil && cidr6to4.Contains(ip16) {
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5])
	}
	if cidrTeredo != nil && cidrTeredo.Contains(ip16) {
		// RFC 4380 stores client IPv4 obfuscated via bitwise NOT in bytes 12..15.
		return net.IPv4(^ip16[12], ^ip16[13], ^ip16[14], ^ip16[15])
	}
	if isDeprecatedIPv4Compat(ip16) {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
	}
	return nil
}

func isDeprecatedIPv4Compat(ip16 net.IP) bool {
	if len(ip16) != net.IPv6len {
		return false
	}
	for i := 0; i < 12; i++ {
		if ip16[i] != 0 {
			return false
		}
	}
	// Exclude :: (unspecified) and ::1 (loopback).
	if ip16[12] == 0 && ip16[13] == 0 && ip16[14] == 0 && (ip16[15] == 0 || ip16[15] == 1) {
		return false
	}
	return true
}

func isIPv6TransitionRange(ip net.IP) bool {
	if ip == nil || ip.To4() != nil {
		return false
	}
	ip16 := ip.To16()
	if len(ip16) != net.IPv6len {
		return false
	}
	if (cidrNAT64WellKnown != nil && cidrNAT64WellKnown.Contains(ip16)) ||
		(cidrNAT64Local != nil && cidrNAT64Local.Contains(ip16)) ||
		(cidr6to4 != nil && cidr6to4.Contains(ip16)) ||
		(cidrTeredo != nil && cidrTeredo.Contains(ip16)) ||
		isDeprecatedIPv4Compat(ip16) {
		return true
	}
	return false
}

func isCloudMetadataIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 169.254.0.0/16 (AWS/GCP/Azure link-local & IMDS 169.254.169.254)
		if ip4[0] == 169 && ip4[1] == 254 {
			return true
		}
		// Alibaba Cloud metadata 100.100.100.200
		if ip4[0] == 100 && ip4[1] == 100 && ip4[2] == 100 && ip4[3] == 200 {
			return true
		}
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	// AWS IPv6 IMDS fd00:ec2::254
	if strings.EqualFold(ip.String(), "fd00:ec2::254") {
		return true
	}
	if emb := embeddedIPv4FromTransitionIPv6(ip); emb != nil {
		return isCloudMetadataIP(emb)
	}
	return false
}

func isPrivateOrLoopbackIP(ip net.IP) bool {
	return ip.IsLoopback() || isPrivateOrSpecialIP(ip)
}

func isPrivateOrSpecialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Carrier-grade NAT 100.64.0.0/10
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		// 0.0.0.0/8
		if ip4[0] == 0 {
			return true
		}
		return false
	}
	if isIPv6TransitionRange(ip) {
		return true
	}
	return false
}

func defaultPortForScheme(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

// ---- Capability Checks ----

func (p *AppPolicy) CheckAI() error {
	if !p.caps.AI {
		return errors.New("EACCES: capability \"ai\" is not granted for this app")
	}
	return nil
}

func (p *AppPolicy) CheckShell() error {
	if !p.caps.Shell {
		return errors.New("EACCES: capability \"shell\" is not granted for this app")
	}
	return nil
}

func (p *AppPolicy) CheckSecret(name string) error {
	if !p.secretSet[name] {
		return fmt.Errorf("EACCES: secret %q is not granted for this app", name)
	}
	return nil
}

// AllowNotification verifies Notifications capability and enforces 10/min sliding rate limit.
func (p *AppPolicy) AllowNotification(now time.Time) error {
	if !p.caps.Notifications {
		return errors.New("EACCES: capability \"notifications\" is not granted for this app")
	}
	p.notifyMu.Lock()
	defer p.notifyMu.Unlock()
	cutoff := now.Add(-notifyRateLimitWindow)
	kept := p.notifyTimes[:0]
	for _, ts := range p.notifyTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	p.notifyTimes = kept
	if len(p.notifyTimes) >= notifyRateLimitMax {
		return fmt.Errorf("RATE_LIMITED: notification limit exceeded (max %d per minute)", notifyRateLimitMax)
	}
	p.notifyTimes = append(p.notifyTimes, now)
	return nil
}

// ---- Path canonicalization helpers ----

func expandTildePath(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, filepath.FromSlash(p[2:]))
		}
	}
	return p
}

func stripWindowsExtendedPrefix(p string) string {
	s := p
	for {
		lower := strings.ToLower(s)
		switch {
		case strings.HasPrefix(lower, `\\?\unc\`) || strings.HasPrefix(lower, `\??\unc\`):
			s = `\\` + s[8:]
		case strings.HasPrefix(s, `\\?\`) || strings.HasPrefix(s, `\??\`):
			s = s[4:]
		case strings.HasPrefix(lower, `//?/unc/`):
			s = `//` + s[8:]
		case strings.HasPrefix(s, `//?/`):
			s = s[4:]
		case strings.HasPrefix(lower, `/?/unc/`):
			s = `//` + s[7:]
		case strings.HasPrefix(s, `/?/`):
			s = s[3:]
		default:
			return s
		}
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func hasWindowsADS(p string) bool {
	s := stripWindowsExtendedPrefix(strings.TrimSpace(p))
	if s == "" {
		return false
	}
	if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		s = s[2:]
	}
	return strings.IndexByte(s, ':') >= 0
}

// canonicalOrParent performs component-by-component os.Lstat + os.Readlink
// resolution (with loop cap and Windows extended-prefix normalization) so that
// BOTH existing paths AND dangling symlinks resolve to their true target path
// before any policy comparison.
func canonicalOrParent(p string) (string, error) {
	cleanedInput := stripWindowsExtendedPrefix(p)
	abs, err := filepath.Abs(cleanedInput)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(stripWindowsExtendedPrefix(abs))
	sep := string(filepath.Separator)

	const maxHops = 40
	for hops := 0; hops < maxHops; hops++ {
		cur = filepath.Clean(stripWindowsExtendedPrefix(cur))
		vol := filepath.VolumeName(cur)
		rest := cur[len(vol):]
		rest = strings.TrimPrefix(rest, sep)
		if runtime.GOOS == "windows" {
			rest = strings.TrimPrefix(rest, "/")
		}
		var parts []string
		if rest != "" {
			parts = strings.FieldsFunc(rest, func(r rune) bool {
				return r == filepath.Separator || (runtime.GOOS == "windows" && r == '/')
			})
		}

		built := vol + sep
		redirected := false
		for idx, part := range parts {
			if part == "" || part == "." {
				continue
			}
			cand := filepath.Join(built, part)
			fi, lerr := os.Lstat(cand)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					if evaled, eerr := filepath.EvalSymlinks(built); eerr == nil && evaled != "" {
						built = stripWindowsExtendedPrefix(evaled)
					}
					tail := parts[idx:]
					return filepath.Clean(filepath.Join(append([]string{built}, tail...)...)), nil
				}
				return "", lerr
			}
			isLink := fi.Mode()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && fi.Mode()&os.ModeIrregular != 0)
			if isLink {
				target, rerr := os.Readlink(cand)
				if rerr != nil {
					if fi.Mode()&os.ModeSymlink != 0 {
						return "", rerr
					}
					// Non-symlink irregular file (e.g. named pipe/socket) on Windows.
					built = cand
					continue
				}
				if target != "" {
					target = stripWindowsExtendedPrefix(target)
					if runtime.GOOS == "windows" && strings.HasPrefix(strings.ToUpper(target), `UNC\`) {
						target = `\\` + target[4:]
					}
					if !filepath.IsAbs(target) {
						target = filepath.Join(built, target)
					}
					if idx+1 < len(parts) {
						target = filepath.Join(append([]string{target}, parts[idx+1:]...)...)
					}
					cur = filepath.Clean(target)
					redirected = true
					break
				}
			}
			built = cand
		}
		if !redirected {
			if evaled, eerr := filepath.EvalSymlinks(built); eerr == nil && evaled != "" {
				built = stripWindowsExtendedPrefix(evaled)
			}
			return filepath.Clean(built), nil
		}
	}
	return "", fmt.Errorf("ELOOP: too many symbolic links encountered: %s", p)
}
