package plugins

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/proctable"
)

const (
	MaxArchiveCompressedBytes   int64 = 100 * 1024 * 1024 // 100 MiB
	MaxArchiveUncompressedBytes int64 = 200 * 1024 * 1024 // 200 MiB
	MaxArchiveFiles                   = 5000
	DefaultGitCloneTimeout            = 120 * time.Second
)

var (
	ErrPluginExists       = errors.New("plugin directory already exists")
	ErrValidationFailed   = errors.New("plugin validation failed")
	ErrUnsafeArchiveEntry = errors.New("unsafe archive entry")
	ErrArchiveTooLarge    = errors.New("archive exceeds safety limits")
	ErrInvalidGitSource   = errors.New("invalid git repository source")
)

// InstallOptions controls plugin staging, validation, and atomic commit.
type InstallOptions struct {
	PluginsDir string        // destination plugins directory (required)
	Scope      string        // optional plugin scope ("global" default, or "workspace")
	Dir        string        // optional explicit install directory ID
	Mode       string        // for InstallLocal: "copy" (default) or "link"
	Ref        string        // for InstallGit: optional branch/tag/commit
	Subpath    string        // optional relative subdirectory inside source
	DryRun     bool          // validate in staging without committing
	Overwrite  bool          // atomically swap existing install dir with rollback
	Strict       bool                    // pass strict=true to ValidateDir
	GitTimeout   time.Duration           // defaults to DefaultGitCloneTimeout (120s)
	GitBinary    string                  // optional override for git binary (tests)
	BeforeCommit func(targetDir string)  // optional hook called right before atomic commit (e.g. stop running plugin MCP servers)
}

// InstallResult describes the outcome of a plugin install or dry-run validation.
type InstallResult struct {
	Dir        string              `json:"dir"`
	TargetPath string              `json:"targetPath,omitempty"`
	Plugin     *Plugin             `json:"plugin,omitempty"`
	Findings   []ValidationFinding `json:"findings,omitempty"`
	Replaced   bool                `json:"replaced,omitempty"`
}

// SweepStagingOrphans removes leftover .staging-* and .backup-* directories in
// pluginsDir older than maxAge (typically called at daemon boot).
func SweepStagingOrphans(pluginsDir string, maxAge time.Duration) error {
	if strings.TrimSpace(pluginsDir) == "" {
		return nil
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, ".staging-") && !strings.HasPrefix(name, ".backup-") {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		if maxAge <= 0 || info.ModTime().Before(cutoff) {
			_ = RemoveDirWithRetry(filepath.Join(pluginsDir, name))
		}
	}
	return nil
}

// InstallLocal installs a plugin from a local directory using either "copy"
// (default, rejecting escaping symlinks and preserving 0755 permissions) or
// "link" (symlink for local development).
func InstallLocal(ctx context.Context, srcPath string, opts InstallOptions) (*InstallResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !opts.DryRun {
		if err := ensurePluginsDir(opts.PluginsDir); err != nil {
			return nil, err
		}
	}
	canonSrc, err := canonicalRootDir(srcPath)
	if err != nil {
		return nil, fmt.Errorf("invalid source directory: %w", err)
	}
	if opts.Subpath != "" {
		sub, sErr := validateRelativeSubpath(opts.Subpath)
		if sErr != nil {
			return nil, sErr
		}
		resolvedSub, rErr := resolveConfinedPath(canonSrc, sub)
		if rErr != nil {
			return nil, fmt.Errorf("subpath %q: %w", opts.Subpath, rErr)
		}
		if !isDirStat(resolvedSub) {
			return nil, fmt.Errorf("subpath %q is not a directory", opts.Subpath)
		}
		canonSrc = resolvedSub
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "copy"
	}
	if mode != "copy" && mode != "link" {
		return nil, fmt.Errorf("unsupported install mode %q (expected copy or link)", opts.Mode)
	}

	if mode == "link" {
		p, findings := ValidateDir(canonSrc, opts.Strict)
		res := &InstallResult{Plugin: p, Findings: findings}
		if HasErrorFindings(findings) {
			return res, ErrValidationFailed
		}
		targetDir, dErr := resolveInstallDir(opts.Dir, p, filepath.Base(canonSrc))
		if dErr != nil {
			return res, dErr
		}
		res.Dir = targetDir
		if opts.DryRun {
			return res, nil
		}

		stagingRoot, err := createStagingDir(opts.PluginsDir)
		if err != nil {
			return res, err
		}
		defer RemoveDirWithRetry(stagingRoot)

		stagedLink := filepath.Join(stagingRoot, targetDir)
		if err := createPluginLink(canonSrc, stagedLink); err != nil {
			return res, err
		}
		if opts.BeforeCommit != nil {
			opts.BeforeCommit(targetDir)
		}
		targetPath, replaced, err := commitStagedEntry(opts.PluginsDir, stagedLink, targetDir, opts.Overwrite)
		if err != nil {
			return res, err
		}
		res.TargetPath = targetPath
		res.Replaced = replaced
		res.Plugin = LoadPlugin(targetPath, effectiveInstallScope(opts.Scope), opts.Strict)
		return res, nil
	}

	// Copy mode: stage into <pluginsDir>/.staging-<rand>/payload (or os.TempDir for dryRun)
	stagingRoot, err := createStagingDirForInstall(opts)
	if err != nil {
		return nil, err
	}
	defer RemoveDirWithRetry(stagingRoot)

	payloadDir := filepath.Join(stagingRoot, "payload")
	if err := copyPluginTree(ctx, canonSrc, payloadDir); err != nil {
		return nil, err
	}
	return validateAndCommitStaged(payloadDir, filepath.Base(canonSrc), opts)
}

// InstallGit clones an HTTPS Git repository into staging with hardened git
// environment/config flags, strips .git/, validates the plugin, and commits it
// atomically into opts.PluginsDir.
func InstallGit(ctx context.Context, repoURL string, opts InstallOptions) (*InstallResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanURL, err := ValidateGitURL(repoURL)
	if err != nil {
		return nil, err
	}
	if opts.Ref != "" {
		if err := ValidateGitRef(opts.Ref); err != nil {
			return nil, err
		}
	}
	var cleanSubpath string
	if opts.Subpath != "" {
		cleanSubpath, err = validateRelativeSubpath(opts.Subpath)
		if err != nil {
			return nil, err
		}
	}
	if !opts.DryRun {
		if err := ensurePluginsDir(opts.PluginsDir); err != nil {
			return nil, err
		}
	}

	stagingRoot, err := createStagingDirForInstall(opts)
	if err != nil {
		return nil, err
	}
	defer RemoveDirWithRetry(stagingRoot)

	repoDir := filepath.Join(stagingRoot, "repo")
	timeout := opts.GitTimeout
	if timeout <= 0 {
		timeout = DefaultGitCloneTimeout
	}
	gitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	gitBin := strings.TrimSpace(opts.GitBinary)
	if gitBin == "" {
		gitBin = "git"
	}

	baseFlags := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.symlinks=false",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
	}

	ref := strings.TrimSpace(opts.Ref)
	isFullSHA := fullHexSHARe.MatchString(ref)

	cloneArgs := append([]string{}, baseFlags...)
	cloneArgs = append(cloneArgs, "clone", "--depth", "1", "--no-tags")
	if ref != "" && !isFullSHA {
		cloneArgs = append(cloneArgs, "--single-branch", "--branch", ref)
	}
	cloneArgs = append(cloneArgs, "--", cleanURL, repoDir)

	if err := runHardenedGit(gitCtx, gitBin, "", cloneArgs); err != nil {
		return nil, fmt.Errorf("git clone failed: %w", err)
	}

	if ref != "" && isFullSHA {
		fetchArgs := append([]string{}, baseFlags...)
		fetchArgs = append(fetchArgs, "fetch", "--depth", "1", "origin", "--", ref)
		if err := runHardenedGit(gitCtx, gitBin, repoDir, fetchArgs); err != nil {
			return nil, fmt.Errorf("git fetch ref %q failed: %w", ref, err)
		}
		checkoutArgs := append([]string{}, baseFlags...)
		checkoutArgs = append(checkoutArgs, "checkout", "--detach", "FETCH_HEAD")
		if err := runHardenedGit(gitCtx, gitBin, repoDir, checkoutArgs); err != nil {
			return nil, fmt.Errorf("git checkout ref %q failed: %w", ref, err)
		}
	}

	// Strip .git/ completely before validating or committing.
	if err := RemoveDirWithRetry(filepath.Join(repoDir, ".git")); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("strip .git directory: %w", err)
	}

	payloadDir := repoDir
	if cleanSubpath != "" {
		canonRepo, cErr := canonicalRootDir(repoDir)
		if cErr != nil {
			return nil, cErr
		}
		resolvedSub, rErr := resolveConfinedPath(canonRepo, cleanSubpath)
		if rErr != nil {
			return nil, fmt.Errorf("subpath %q: %w", opts.Subpath, rErr)
		}
		if !isDirStat(resolvedSub) {
			return nil, fmt.Errorf("subpath %q is not a directory", opts.Subpath)
		}
		payloadDir = resolvedSub
	}

	if err := enforceTreeLimits(payloadDir, MaxArchiveUncompressedBytes, MaxArchiveFiles); err != nil {
		return nil, err
	}

	fallbackName := deriveRepoDirFallback(cleanURL)
	if cleanSubpath != "" {
		fallbackName = path.Base(cleanSubpath)
	}
	return validateAndCommitStaged(payloadDir, fallbackName, opts)
}

// InstallArchive extracts a .tar.gz, .tgz, or .zip archive into staging while
// enforcing strict size, file-count, traversal, symlink/hardlink/device, and
// drive-letter defenses, validates the plugin, and commits it atomically.
func InstallArchive(ctx context.Context, archivePath string, opts InstallOptions) (*InstallResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !opts.DryRun {
		if err := ensurePluginsDir(opts.PluginsDir); err != nil {
			return nil, err
		}
	}
	var cleanSubpath string
	if opts.Subpath != "" {
		var err error
		cleanSubpath, err = validateRelativeSubpath(opts.Subpath)
		if err != nil {
			return nil, err
		}
	}

	st, err := os.Stat(archivePath)
	if err != nil {
		return nil, fmt.Errorf("stat archive: %w", err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("archive %q is not a regular file", archivePath)
	}
	if st.Size() > MaxArchiveCompressedBytes {
		return nil, fmt.Errorf("%w: compressed archive is %d bytes (max %d)", ErrArchiveTooLarge, st.Size(), MaxArchiveCompressedBytes)
	}

	stagingRoot, err := createStagingDirForInstall(opts)
	if err != nil {
		return nil, err
	}
	defer RemoveDirWithRetry(stagingRoot)

	extractDir := filepath.Join(stagingRoot, "extracted")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return nil, err
	}

	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		if err := extractZipSafe(ctx, archivePath, extractDir); err != nil {
			return nil, err
		}
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		if err := extractTarGzSafe(ctx, archivePath, extractDir); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported archive format %q (expected .tar.gz, .tgz, or .zip)", filepath.Base(archivePath))
	}

	// Auto-unwrap a single top-level directory when plugin.json isn't at root.
	payloadDir := unwrapSingleTopDir(extractDir)
	if cleanSubpath != "" {
		canonPayload, cErr := canonicalRootDir(payloadDir)
		if cErr != nil {
			return nil, cErr
		}
		resolvedSub, rErr := resolveConfinedPath(canonPayload, cleanSubpath)
		if rErr != nil {
			return nil, fmt.Errorf("subpath %q: %w", opts.Subpath, rErr)
		}
		if !isDirStat(resolvedSub) {
			return nil, fmt.Errorf("subpath %q is not a directory", opts.Subpath)
		}
		payloadDir = resolvedSub
	}

	fallbackName := deriveArchiveDirFallback(archivePath)
	return validateAndCommitStaged(payloadDir, fallbackName, opts)
}

var (
	fullHexSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	gitRefSafeRe = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)
)

// ValidateGitURL enforces that a plugin Git source URL is strictly https://,
// does not start with '-', contains no embedded credentials (u.User), has a
// valid non-loopback/non-link-local/non-metadata host, and has no control chars.
func ValidateGitURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: repository URL is empty", ErrInvalidGitSource)
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("%w: repository URL must not start with '-'", ErrInvalidGitSource)
	}
	if strings.ContainsAny(s, "\r\n\t\x00 ") {
		return "", fmt.Errorf("%w: repository URL contains whitespace or control characters", ErrInvalidGitSource)
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidGitSource, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: only https:// repositories are allowed (got %q)", ErrInvalidGitSource, u.Scheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: embedded credentials in git URL are not allowed", ErrInvalidGitSource)
	}
	host := strings.TrimSpace(u.Hostname())
	if u.Host == "" || host == "" {
		return "", fmt.Errorf("%w: repository URL missing host", ErrInvalidGitSource)
	}
	if err := validateGitRemoteHost(host); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidGitSource, err)
	}
	return s, nil
}

func validateGitRemoteHost(rawHost string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if h == "" {
		return fmt.Errorf("empty host")
	}
	// Reject loopback and cloud instance metadata hostnames.
	switch h {
	case "localhost", "metadata", "metadata.google.internal", "instance-data":
		return fmt.Errorf("host %q is blocked", rawHost)
	}
	if strings.HasSuffix(h, ".localhost") {
		return fmt.Errorf("loopback host %q is blocked", rawHost)
	}
	// Reject non-canonical integer/hex/octal IPv4 literals (e.g. 2130706433, 0x7f000001, 0177.0.0.1).
	if isNonCanonicalGitIPHost(h) {
		return fmt.Errorf("non-canonical IP literal %q is blocked", rawHost)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		if isBlockedGitAddr(addr) {
			return fmt.Errorf("loopback, link-local, or metadata address %q is blocked", rawHost)
		}
	}
	return nil
}

func isBlockedGitAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		// 127.0.0.0/8, 0.0.0.0/8, 169.254.0.0/16 (incl. 169.254.169.254), 100.100.100.200 (Alibaba IMDS)
		if b[0] == 127 || b[0] == 0 || (b[0] == 169 && b[1] == 254) {
			return true
		}
		if b[0] == 100 && b[1] == 100 && b[2] == 100 && b[3] == 200 {
			return true
		}
		return false
	}
	b := addr.As16()
	// AWS IPv6 IMDS fd00:ec2::254
	if addr == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	// IPv6 transition prefixes embedding IPv4: NAT64 (64:ff9b::/96), deprecated ::/96, 6to4 (2002::/16)
	if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		v4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return isBlockedGitAddr(v4)
	}
	if b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		v4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return isBlockedGitAddr(v4)
	}
	if b[0] == 0x20 && b[1] == 0x02 {
		v4 := netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
		return isBlockedGitAddr(v4)
	}
	return false
}

func isNonCanonicalGitIPHost(h string) bool {
	if h == "" || strings.Contains(h, ":") {
		return false
	}
	// Single numeric/hex token (e.g. 2130706433, 0x7f000001)
	if strings.HasPrefix(h, "0x") {
		for _, r := range h[2:] {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
				return false
			}
		}
		return len(h) > 2
	}
	parts := strings.Split(h, ".")
	allNumeric := true
	hasWeirdPart := false
	for _, p := range parts {
		if p == "" {
			return false
		}
		if strings.HasPrefix(p, "0x") && len(p) > 2 {
			for _, r := range p[2:] {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
					allNumeric = false
					break
				}
			}
			hasWeirdPart = true
			continue
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				allNumeric = false
				break
			}
		}
		if !allNumeric {
			break
		}
		if len(p) > 1 && p[0] == '0' {
			hasWeirdPart = true
		}
	}
	if !allNumeric {
		return false
	}
	// Purely numeric host with != 4 dotted parts (e.g. 127.1, 2130706433) or hex/leading-zero octets.
	return len(parts) != 4 || hasWeirdPart
}

// ValidateGitRef rejects leading dashes, control characters, and traversal in git refs.
func ValidateGitRef(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%w: git ref must not start with '-'", ErrInvalidGitSource)
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, "\r\n\t\x00 ") {
		return fmt.Errorf("%w: invalid git ref %q", ErrInvalidGitSource, raw)
	}
	if !gitRefSafeRe.MatchString(s) {
		return fmt.Errorf("%w: git ref %q contains unsupported characters", ErrInvalidGitSource, raw)
	}
	return nil
}

func validateRelativeSubpath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("subpath %q must not start with '-'", raw)
	}
	return validateSafeArchiveEntryPath(s)
}

func validateSafeArchiveEntryPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: empty entry path", ErrUnsafeArchiveEntry)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: NUL byte in entry path", ErrUnsafeArchiveEntry)
	}
	slashed := strings.ReplaceAll(raw, `\`, `/`)
	if strings.HasPrefix(slashed, "/") || strings.HasPrefix(slashed, "//") {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafeArchiveEntry, raw)
	}
	// Reject Windows drive letters like C:... or c:/...
	if len(slashed) >= 2 && ((slashed[0] >= 'a' && slashed[0] <= 'z') || (slashed[0] >= 'A' && slashed[0] <= 'Z')) && slashed[1] == ':' {
		return "", fmt.Errorf("%w: drive-letter path %q", ErrUnsafeArchiveEntry, raw)
	}
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal in %q", ErrUnsafeArchiveEntry, raw)
		}
		if strings.Contains(seg, ":") {
			return "", fmt.Errorf("%w: colon in path segment %q", ErrUnsafeArchiveEntry, raw)
		}
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == "" {
		return ".", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: path escapes root %q", ErrUnsafeArchiveEntry, raw)
	}
	return cleaned, nil
}

func runHardenedGit(ctx context.Context, gitBin, workDir string, args []string) error {
	cmd := exec.CommandContext(ctx, gitBin, args...)
	configureHiddenCmd(cmd)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = hardenedGitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return fmt.Errorf("%w: %s", err, msg)
			}
			return err
		}
		return nil
	case <-ctx.Done():
		if cmd.Process != nil {
			proctable.KillTree(cmd.Process.Pid, int(syscall.SIGKILL))
		}
		<-done
		return ctx.Err()
	}
}

func hardenedGitEnv() []string {
	keep := []string{"PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "WINDIR", "TMP", "TEMP", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR"}
	env := make([]string, 0, len(keep)+6)
	for _, k := range keep {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"LC_ALL=C",
	)
	return env
}

func extractTarGzSafe(ctx context.Context, archivePath, destRoot string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(io.LimitReader(f, MaxArchiveCompressedBytes+1))
	if err != nil {
		return fmt.Errorf("invalid gzip archive: %w", err)
	}
	defer gz.Close()

	// Bound total decompressed tar stream (file bytes + tar headers/padding) to block header bombs.
	const maxTarStreamBytes = MaxArchiveUncompressedBytes + 32*1024*1024
	tr := tar.NewReader(io.LimitReader(gz, maxTarStreamBytes))
	var (
		totalBytes int64
		fileCount  int
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}

		// Explicitly reject symlinks, hardlinks, devices, FIFOs, and non-regular types.
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir:
			// allowed
		case tar.TypeXHeader, tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("%w: unsupported tar entry type %q for %q (symlinks/hardlinks/devices are rejected)", ErrUnsafeArchiveEntry, hdr.Typeflag, hdr.Name)
		}

		cleanRel, err := validateSafeArchiveEntryPath(hdr.Name)
		if err != nil {
			return err
		}
		if cleanRel == "." {
			continue
		}

		fileCount++
		if fileCount > MaxArchiveFiles {
			return fmt.Errorf("%w: archive exceeds %d entries", ErrArchiveTooLarge, MaxArchiveFiles)
		}

		targetPath := filepath.Join(destRoot, filepath.FromSlash(cleanRel))
		if !isPathWithinRoot(destRoot, targetPath) {
			return fmt.Errorf("%w: %q escapes extraction root", ErrUnsafeArchiveEntry, hdr.Name)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}

		if hdr.Size < 0 || totalBytes+hdr.Size > MaxArchiveUncompressedBytes {
			return fmt.Errorf("%w: uncompressed archive exceeds %d bytes", ErrArchiveTooLarge, MaxArchiveUncompressedBytes)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}

		perm := sanitizeFileMode(os.FileMode(hdr.Mode))
		n, err := writeLimitedFile(targetPath, tr, MaxArchiveUncompressedBytes-totalBytes, perm)
		if err != nil {
			return err
		}
		totalBytes += n
	}
	return nil
}

func extractZipSafe(ctx context.Context, archivePath, destRoot string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	var (
		totalBytes int64
		fileCount  int
	)
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		mode := zf.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q rejected in zip archive", ErrUnsafeArchiveEntry, zf.Name)
		}
		if mode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket) != 0 {
			return fmt.Errorf("%w: special file %q rejected in zip archive", ErrUnsafeArchiveEntry, zf.Name)
		}

		cleanRel, err := validateSafeArchiveEntryPath(zf.Name)
		if err != nil {
			return err
		}
		if cleanRel == "." {
			continue
		}

		fileCount++
		if fileCount > MaxArchiveFiles {
			return fmt.Errorf("%w: archive exceeds %d entries", ErrArchiveTooLarge, MaxArchiveFiles)
		}

		targetPath := filepath.Join(destRoot, filepath.FromSlash(cleanRel))
		if !isPathWithinRoot(destRoot, targetPath) {
			return fmt.Errorf("%w: %q escapes extraction root", ErrUnsafeArchiveEntry, zf.Name)
		}

		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		perm := sanitizeFileMode(mode)
		n, wErr := writeLimitedFile(targetPath, rc, MaxArchiveUncompressedBytes-totalBytes, perm)
		_ = rc.Close()
		if wErr != nil {
			return wErr
		}
		totalBytes += n
	}
	return nil
}

func writeLimitedFile(dstPath string, src io.Reader, remaining int64, perm os.FileMode) (int64, error) {
	if remaining < 0 {
		return 0, fmt.Errorf("%w: uncompressed limit exceeded", ErrArchiveTooLarge)
	}
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, io.LimitReader(src, remaining+1))
	closeErr := out.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	if n > remaining {
		return n, fmt.Errorf("%w: uncompressed archive exceeds %d bytes", ErrArchiveTooLarge, MaxArchiveUncompressedBytes)
	}
	// Ensure executable bit is preserved on POSIX regardless of umask.
	if runtime.GOOS != "windows" && perm&0o111 != 0 {
		_ = os.Chmod(dstPath, perm)
	}
	return n, nil
}

func sanitizeFileMode(m os.FileMode) os.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func copyPluginTree(ctx context.Context, srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	var (
		totalBytes int64
		fileCount  int
	)
	return filepath.WalkDir(srcRoot, func(curr string, d fs.DirEntry, wErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(srcRoot, curr)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" && d.IsDir() {
			return filepath.SkipDir
		}

		fileCount++
		if fileCount > MaxArchiveFiles {
			return fmt.Errorf("%w: directory exceeds %d entries", ErrArchiveTooLarge, MaxArchiveFiles)
		}

		dstPath := filepath.Join(dstRoot, rel)
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			resolved, rErr := EvalPath(curr)
			if rErr != nil {
				return fmt.Errorf("%w: broken symlink %q", ErrPathEscape, rel)
			}
			resolved = filepath.Clean(resolved)
			if !isPathWithinRoot(srcRoot, resolved) {
				return fmt.Errorf("%w: symlink %q points outside source plugin directory", ErrPathEscape, rel)
			}
			st, sErr := os.Stat(resolved)
			if sErr != nil {
				return sErr
			}
			if st.IsDir() {
				return fmt.Errorf("%w: directory symlink %q is not allowed in copy mode", ErrPathEscape, rel)
			}
			if !st.Mode().IsRegular() {
				return fmt.Errorf("%w: non-regular symlink target %q", ErrPathEscape, rel)
			}
			n, cErr := copyRegularFile(resolved, dstPath, MaxArchiveUncompressedBytes-totalBytes, sanitizeFileMode(st.Mode()))
			if cErr != nil {
				return cErr
			}
			totalBytes += n
			return nil
		}

		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular file %q", ErrUnsafeArchiveEntry, rel)
		}
		n, cErr := copyRegularFile(curr, dstPath, MaxArchiveUncompressedBytes-totalBytes, sanitizeFileMode(info.Mode()))
		if cErr != nil {
			return cErr
		}
		totalBytes += n
		return nil
	})
}

func copyRegularFile(srcPath, dstPath string, remaining int64, perm os.FileMode) (int64, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, err
	}
	return writeLimitedFile(dstPath, in, remaining, perm)
}

func enforceTreeLimits(root string, maxBytes int64, maxFiles int) error {
	var (
		total int64
		count int
	)
	return filepath.WalkDir(root, func(curr string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		count++
		if count > maxFiles {
			return fmt.Errorf("%w: exceeds %d entries", ErrArchiveTooLarge, maxFiles)
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			resolved, err := EvalPath(curr)
			if err != nil || !isPathWithinRoot(root, filepath.Clean(resolved)) {
				return fmt.Errorf("%w: symlink escapes plugin root", ErrPathEscape)
			}
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
				if total > maxBytes {
					return fmt.Errorf("%w: total size exceeds %d bytes", ErrArchiveTooLarge, maxBytes)
				}
			}
		}
		return nil
	})
}

func unwrapSingleTopDir(extractDir string) string {
	if _, err := os.Stat(filepath.Join(extractDir, "plugin.json")); err == nil {
		return extractDir
	}
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return extractDir
	}
	var dirs []string
	var files int
	for _, e := range entries {
		name := e.Name()
		if name == "__MACOSX" || strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			dirs = append(dirs, name)
		} else {
			files++
		}
	}
	if len(dirs) == 1 && files == 0 {
		return filepath.Join(extractDir, dirs[0])
	}
	return extractDir
}

func validateAndCommitStaged(payloadDir, fallbackDir string, opts InstallOptions) (*InstallResult, error) {
	p, findings := ValidateDir(payloadDir, opts.Strict)
	res := &InstallResult{
		Plugin:   p,
		Findings: findings,
	}
	if HasErrorFindings(findings) {
		return res, ErrValidationFailed
	}

	targetDir, err := resolveInstallDir(opts.Dir, p, fallbackDir)
	if err != nil {
		return res, err
	}
	res.Dir = targetDir
	if opts.DryRun {
		return res, nil
	}
	if opts.BeforeCommit != nil {
		opts.BeforeCommit(targetDir)
	}

	targetPath, replaced, err := commitStagedEntry(opts.PluginsDir, payloadDir, targetDir, opts.Overwrite)
	if err != nil {
		return res, err
	}
	res.TargetPath = targetPath
	res.Replaced = replaced
	res.Plugin = LoadPlugin(targetPath, effectiveInstallScope(opts.Scope), opts.Strict)
	return res, nil
}

func effectiveInstallScope(scope string) string {
	switch strings.TrimSpace(scope) {
	case ScopeWorkspace, ScopeBuiltin, ScopeGlobal:
		return strings.TrimSpace(scope)
	default:
		return ScopeGlobal
	}
}

func resolveInstallDir(explicit string, p *Plugin, fallback string) (string, error) {
	candidate := strings.TrimSpace(explicit)
	if candidate == "" && p != nil {
		candidate = strings.TrimSpace(p.Manifest.Name)
	}
	if candidate == "" {
		candidate = strings.TrimSpace(fallback)
	}
	candidate = strings.ToLower(candidate)
	if !IsValidInstallDir(candidate) {
		return "", fmt.Errorf("invalid plugin install directory ID %q", candidate)
	}
	return candidate, nil
}

func commitStagedEntry(pluginsDir, stagedPath, targetDir string, overwrite bool) (string, bool, error) {
	targetPath := filepath.Join(pluginsDir, targetDir)
	_, statErr := os.Lstat(targetPath)
	exists := statErr == nil

	if exists && !overwrite {
		return "", false, fmt.Errorf("%w: %s", ErrPluginExists, targetDir)
	}

	if !exists {
		if err := RenameWithRetry(stagedPath, targetPath); err != nil {
			return "", false, fmt.Errorf("commit plugin %q: %w", targetDir, err)
		}
		_ = durable.SyncDir(pluginsDir)
		return targetPath, false, nil
	}

	// Atomic swap with rollback backup.
	backupPath := filepath.Join(pluginsDir, ".backup-"+randomHex(8))
	if err := RenameWithRetry(targetPath, backupPath); err != nil {
		return "", false, fmt.Errorf("move existing plugin %q to backup: %w", targetDir, err)
	}
	if err := RenameWithRetry(stagedPath, targetPath); err != nil {
		// Attempt rollback so the previous plugin install stays intact.
		_ = RenameWithRetry(backupPath, targetPath)
		return "", false, fmt.Errorf("swap plugin %q into place: %w", targetDir, err)
	}
	_ = durable.SyncDir(pluginsDir)
	_ = RemoveDirWithRetry(backupPath)
	return targetPath, true, nil
}

func ensurePluginsDir(pluginsDir string) error {
	if strings.TrimSpace(pluginsDir) == "" {
		return fmt.Errorf("PluginsDir is required")
	}
	return os.MkdirAll(pluginsDir, 0o755)
}

func createStagingDirForInstall(opts InstallOptions) (string, error) {
	if opts.DryRun {
		return os.MkdirTemp("", "indirect-plugin-dryrun-*")
	}
	return createStagingDir(opts.PluginsDir)
}

func createStagingDir(pluginsDir string) (string, error) {
	dir := filepath.Join(pluginsDir, ".staging-"+randomHex(8))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func deriveRepoDirFallback(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil {
		return ""
	}
	base := path.Base(strings.TrimSuffix(u.Path, "/"))
	base = strings.TrimSuffix(base, ".git")
	return strings.ToLower(base)
}

func deriveArchiveDirFallback(archivePath string) string {
	base := filepath.Base(archivePath)
	lower := strings.ToLower(base)
	for _, suf := range []string{".tar.gz", ".tgz", ".zip"} {
		if strings.HasSuffix(lower, suf) {
			return strings.ToLower(base[:len(base)-len(suf)])
		}
	}
	return strings.ToLower(base)
}

// RenameWithRetry renames oldPath to newPath with brief retries on Windows
// where transient NTFS/AV handles can briefly return sharing/access-denied errors.
func RenameWithRetry(oldPath, newPath string) error {
	var err error
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 6
	}
	for i := 0; i < attempts; i++ {
		err = durable.Rename(oldPath, newPath)
		if err == nil {
			return nil
		}
		if runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(time.Duration(25*(i+1)) * time.Millisecond)
	}
	return err
}

// RemoveDirWithRetry removes a directory tree with brief retries on Windows
// NTFS handle release.
func RemoveDirWithRetry(dir string) error {
	if dir == "" {
		return nil
	}
	var err error
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 6
	}
	for i := 0; i < attempts; i++ {
		err = os.RemoveAll(dir)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(time.Duration(30*(i+1)) * time.Millisecond)
	}
	return err
}
