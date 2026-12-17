package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"indirect/indirect-code-daemon/packages/plugins"
)

const (
	WorkspaceModeInherit = "inherit"
	WorkspaceModeShare   = "share"
	WorkspaceModeBranch  = "branch"
)

// workspaceBaseDirOverride is a test-only seam; empty in production.
var workspaceBaseDirOverride string

// ProvisionedWorkspace describes the working directory provisioned for a
// subagent or swarm worker.
type ProvisionedWorkspace struct {
	Mode          string
	WorkspacePath string // working directory passed as child session CWD
	IsolationRoot string // top-level isolated checkout directory (empty for inherit)
	SourceCWD     string
	RepoRoot      string
	BaseRevision  string
	DirtyWarning  string
	Isolated      bool
}

func normalizeWorkspaceMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", WorkspaceModeInherit:
		return WorkspaceModeInherit, nil
	case WorkspaceModeShare:
		return WorkspaceModeShare, nil
	case WorkspaceModeBranch:
		return WorkspaceModeBranch, nil
	default:
		return "", fmt.Errorf("invalid workspace mode %q (expected inherit, share, or branch)", mode)
	}
}

// workspaceBaseDir returns the host-local directory for isolated subagent/swarm
// checkouts: <os.UserCacheDir()>/ic-sw (strictly outside ~/.indirect-code/ so
// isSensitiveDaemonTarget never blocks child bash/exec_script tools).
func workspaceBaseDir() string {
	if strings.TrimSpace(workspaceBaseDirOverride) != "" {
		if abs, err := filepath.Abs(workspaceBaseDirOverride); err == nil {
			return abs
		}
		return filepath.Clean(workspaceBaseDirOverride)
	}
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	out := filepath.Join(base, "ic-sw")
	if abs, err := filepath.Abs(out); err == nil {
		return abs
	}
	return filepath.Clean(out)
}

func shortWorkspaceHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:4]) // 8 hex chars
}

func randomHex4() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%04x", time.Now().UnixNano()&0xffff)
	}
	return hex.EncodeToString(b[:])
}

func sanitizeWorkspaceSlug(slug string) string {
	slug = strings.ToLower(strings.TrimSpace(slug))
	var b strings.Builder
	lastDash := false
	for _, r := range slug {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 20 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "agent"
	}
	return out
}

func runGitCommand(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	configureHiddenCmd(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return stdout.String(), fmt.Errorf("git %s: %s (%w)", strings.Join(args, " "), msg, err)
		}
		return stdout.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func isSymlinkCheckoutErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "symlink") ||
		strings.Contains(s, "symbolic link") ||
		strings.Contains(s, "required privilege is not held") ||
		strings.Contains(s, "unable to create symlink")
}

func resolveLocalGitRepo(ctx context.Context, sourceCWD string) (repoRoot string, headSHA string, dirtyWarning string, err error) {
	absSource, err := filepath.Abs(resolvePath(sourceCWD))
	if err != nil {
		return "", "", "", fmt.Errorf("resolve source workspace: %w", err)
	}
	info, err := os.Stat(absSource)
	if err != nil || !info.IsDir() {
		return "", "", "", fmt.Errorf("source workspace %q is not an accessible directory", absSource)
	}
	top, err := runGitCommand(ctx, absSource, "-c", "core.hooksPath=/dev/null", "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(top) == "" {
		return "", "", "", fmt.Errorf("workspace isolation requires a git repository (use workspace='inherit' for non-git folders): %w", err)
	}
	topAbs, err := filepath.Abs(filepath.Clean(top))
	if err != nil {
		topAbs = filepath.Clean(top)
	}
	// Strictly validate that topAbs is an existing local directory (never a remote URL).
	topInfo, statErr := os.Stat(topAbs)
	if statErr != nil || !topInfo.IsDir() {
		return "", "", "", fmt.Errorf("resolved git repository root %q is not a local directory", topAbs)
	}
	head, err := runGitCommand(ctx, topAbs, "-c", "core.hooksPath=/dev/null", "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(head) == "" {
		return "", "", "", fmt.Errorf("git repository has no commits yet (HEAD unborn); commit first or use workspace='inherit'")
	}
	statusOut, sErr := runGitCommand(ctx, topAbs, "-c", "core.hooksPath=/dev/null", "status", "--porcelain")
	if sErr == nil && strings.TrimSpace(statusOut) != "" {
		shortSHA := head
		if len(shortSHA) > 10 {
			shortSHA = shortSHA[:10]
		}
		dirtyWarning = fmt.Sprintf("source repository has uncommitted changes; isolated workspace starts from HEAD %s and does not include uncommitted edits", shortSHA)
	}
	return topAbs, head, dirtyWarning, nil
}

// provisionIsolatedWorkspace creates an isolated workspace for mode "share"
// (git worktree --detach HEAD) or "branch" (local git clone --no-hardlinks), or
// returns sourceCWD unchanged for "inherit".
func provisionIsolatedWorkspace(ctx context.Context, mode, sourceCWD, rootSeed, slug string) (ProvisionedWorkspace, error) {
	normMode, err := normalizeWorkspaceMode(mode)
	if err != nil {
		return ProvisionedWorkspace{}, err
	}
	absSource, err := filepath.Abs(resolvePath(sourceCWD))
	if err != nil {
		return ProvisionedWorkspace{}, fmt.Errorf("resolve workspace path: %w", err)
	}
	if normMode == WorkspaceModeInherit {
		return ProvisionedWorkspace{
			Mode:          WorkspaceModeInherit,
			WorkspacePath: absSource,
			SourceCWD:     absSource,
			Isolated:      false,
		}, nil
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		if normMode == WorkspaceModeBranch {
			ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		} else {
			ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		}
		defer cancel()
	}

	repoRoot, headSHA, dirtyWarning, err := resolveLocalGitRepo(ctx, absSource)
	if err != nil {
		return ProvisionedWorkspace{}, err
	}

	seed := strings.TrimSpace(rootSeed)
	if seed == "" {
		seed = repoRoot
	}
	baseDir := workspaceBaseDir()
	bucketDir := filepath.Join(baseDir, shortWorkspaceHash(seed))
	if err := os.MkdirAll(bucketDir, 0o700); err != nil {
		return ProvisionedWorkspace{}, fmt.Errorf("create workspace bucket: %w", err)
	}
	// Canonicalize bucketDir so Windows 8.3 short paths (e.g. RUNNER~1) and
	// macOS /var -> /private/var symlinks resolve consistently with git output.
	if eval, eerr := filepath.EvalSymlinks(bucketDir); eerr == nil && strings.TrimSpace(eval) != "" {
		bucketDir = eval
	}

	cleanSlug := sanitizeWorkspaceSlug(slug)
	var targetRoot string
	for attempt := 0; attempt < 8; attempt++ {
		cand := filepath.Join(bucketDir, cleanSlug+"-"+randomHex4())
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			targetRoot = cand
			break
		}
	}
	if targetRoot == "" {
		return ProvisionedWorkspace{}, fmt.Errorf("could not allocate unique isolated workspace path")
	}

	switch normMode {
	case WorkspaceModeShare:
		args := []string{
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.longpaths=true",
			"worktree", "add", "--detach", targetRoot, "HEAD",
		}
		if _, err := runGitCommand(ctx, repoRoot, args...); err != nil {
			if runtime.GOOS == "windows" && isSymlinkCheckoutErr(err) {
				_, _ = runGitCommand(ctx, repoRoot, "-c", "core.hooksPath=/dev/null", "worktree", "remove", "--force", targetRoot)
				_ = plugins.RemoveDirWithRetry(targetRoot)
				retryArgs := []string{
					"-c", "core.hooksPath=/dev/null",
					"-c", "core.longpaths=true",
					"-c", "core.symlinks=false",
					"worktree", "add", "--detach", targetRoot, "HEAD",
				}
				if _, rerr := runGitCommand(ctx, repoRoot, retryArgs...); rerr != nil {
					_ = plugins.RemoveDirWithRetry(targetRoot)
					return ProvisionedWorkspace{}, fmt.Errorf("provision git worktree: %w", rerr)
				}
			} else {
				_ = plugins.RemoveDirWithRetry(targetRoot)
				return ProvisionedWorkspace{}, fmt.Errorf("provision git worktree: %w", err)
			}
		}

	case WorkspaceModeBranch:
		args := []string{
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.longpaths=true",
			"-c", "protocol.file.allow=always",
			"clone", "--local", "--no-hardlinks", "--", repoRoot, targetRoot,
		}
		if _, err := runGitCommand(ctx, bucketDir, args...); err != nil {
			if runtime.GOOS == "windows" && isSymlinkCheckoutErr(err) {
				_ = plugins.RemoveDirWithRetry(targetRoot)
				retryArgs := []string{
					"-c", "core.hooksPath=/dev/null",
					"-c", "core.longpaths=true",
					"-c", "core.symlinks=false",
					"-c", "protocol.file.allow=always",
					"clone", "--local", "--no-hardlinks", "--", repoRoot, targetRoot,
				}
				if _, rerr := runGitCommand(ctx, bucketDir, retryArgs...); rerr != nil {
					_ = plugins.RemoveDirWithRetry(targetRoot)
					return ProvisionedWorkspace{}, fmt.Errorf("provision git clone: %w", rerr)
				}
			} else {
				_ = plugins.RemoveDirWithRetry(targetRoot)
				return ProvisionedWorkspace{}, fmt.Errorf("provision git clone: %w", err)
			}
		}
	}

	// Preserve monorepo subdirectory offset if sourceCWD is below repoRoot.
	workPath := targetRoot
	canonSource := absSource
	if eval, eerr := filepath.EvalSymlinks(absSource); eerr == nil {
		canonSource = eval
	}
	canonRepo := repoRoot
	if eval, eerr := filepath.EvalSymlinks(repoRoot); eerr == nil {
		canonRepo = eval
	}
	if rel, rerr := filepath.Rel(canonRepo, canonSource); rerr == nil && rel != "." && rel != "" && !strings.HasPrefix(rel, "..") {
		sub := filepath.Join(targetRoot, rel)
		if info, serr := os.Stat(sub); serr == nil && info.IsDir() {
			workPath = sub
		}
	}

	return ProvisionedWorkspace{
		Mode:          normMode,
		WorkspacePath: workPath,
		IsolationRoot: targetRoot,
		SourceCWD:     absSource,
		RepoRoot:      repoRoot,
		BaseRevision:  headSHA,
		DirtyWarning:  dirtyWarning,
		Isolated:      true,
	}, nil
}

// isolatedRootForPath resolves the exact <workspaceBaseDir>/<8hex>/<slug>-<4hex>
// directory for workspacePath, or "" if workspacePath is not strictly beneath
// workspaceBaseDir(). This guarantees teardown can NEVER touch a user repo.
func isolatedRootForPath(workspacePath string) string {
	if strings.TrimSpace(workspacePath) == "" {
		return ""
	}
	base := workspaceBaseDir()
	absBase, err := filepath.Abs(base)
	if err != nil {
		absBase = filepath.Clean(base)
	}
	if eval, eerr := filepath.EvalSymlinks(absBase); eerr == nil {
		absBase = eval
	}
	absPath, err := filepath.Abs(filepath.Clean(workspacePath))
	if err != nil {
		return ""
	}
	if eval, eerr := filepath.EvalSymlinks(absPath); eerr == nil {
		absPath = eval
	}
	rel, err := filepath.Rel(absBase, absPath)
	if err != nil || rel == "." || rel == "" || strings.HasPrefix(rel, "..") {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 || parts[0] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "" || parts[1] == "." || parts[1] == ".." {
		return ""
	}
	return filepath.Join(absBase, parts[0], parts[1])
}

// teardownIsolatedWorkspace safely removes an isolated "share" git worktree or
// "branch" local clone. Callers MUST cancel the child actor and reap child
// background processes/trees BEFORE invoking teardown.
func teardownIsolatedWorkspace(ctx context.Context, mode, sourceCWD, workspacePath string) error {
	normMode, err := normalizeWorkspaceMode(mode)
	if err != nil || normMode == WorkspaceModeInherit {
		return nil
	}
	root := isolatedRootForPath(workspacePath)
	if root == "" {
		return fmt.Errorf("refusing workspace teardown outside isolated root: %q", workspacePath)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}

	if normMode == WorkspaceModeShare && strings.TrimSpace(sourceCWD) != "" {
		if repoRoot, _, _, rerr := resolveLocalGitRepo(ctx, sourceCWD); rerr == nil && repoRoot != "" {
			_, _ = runGitCommand(ctx, repoRoot, "-c", "core.hooksPath=/dev/null", "worktree", "remove", "--force", root)
			_, _ = runGitCommand(ctx, repoRoot, "-c", "core.hooksPath=/dev/null", "worktree", "prune")
		}
	}

	var rmErr error
	if _, err := os.Stat(root); err == nil {
		rmErr = plugins.RemoveDirWithRetry(root)
	}
	// Best-effort cleanup of empty parent bucket directory (<base>/<8hex>).
	bucket := filepath.Dir(root)
	baseCanon := workspaceBaseDir()
	if eval, eerr := filepath.EvalSymlinks(baseCanon); eerr == nil && strings.TrimSpace(eval) != "" {
		baseCanon = eval
	}
	if bucket != "" && !strings.EqualFold(filepath.Clean(bucket), filepath.Clean(baseCanon)) {
		_ = os.Remove(bucket)
	}
	return rmErr
}
