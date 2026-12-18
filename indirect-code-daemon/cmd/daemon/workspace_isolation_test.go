package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initTestGitRepo(t *testing.T) (repoDir string, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	ctx := context.Background()
	if _, err := runGitCommand(ctx, repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGitCommand(ctx, repoDir, "config", "user.email", "test@example.com"); err != nil {
		t.Fatalf("git config email: %v", err)
	}
	if _, err := runGitCommand(ctx, repoDir, "config", "user.name", "Test User"); err != nil {
		t.Fatalf("git config name: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCommand(ctx, repoDir, "add", "README.md"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGitCommand(ctx, repoDir, "commit", "-m", "initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	sha, err := runGitCommand(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	return repoDir, sha
}

func TestWorkspaceIsolationBaseDirOutsideDaemonRoot(t *testing.T) {
	t.Parallel()
	base := workspaceBaseDir()
	if base == "" {
		t.Fatal("workspaceBaseDir returned empty path")
	}
	if filepath.Base(base) != "ic-sw" {
		t.Fatalf("expected workspaceBaseDir basename 'ic-sw', got %q", base)
	}
	if strings.Contains(strings.ToLower(filepath.ToSlash(base)), "/.indirect-code") {
		t.Fatalf("workspaceBaseDir must live outside ~/.indirect-code, got %q", base)
	}
}

func TestWorkspaceIsolationInheritShareBranchAndSafeTeardown(t *testing.T) {
	repoDir, headSHA := initTestGitRepo(t)
	// Isolate base dir inside test temp so parallel test runs stay tidy.
	prevOverride := workspaceBaseDirOverride
	workspaceBaseDirOverride = filepath.Join(t.TempDir(), "ic-sw")
	defer func() { workspaceBaseDirOverride = prevOverride }()

	ctx := context.Background()

	// 1. inherit mode: no isolation, teardown never deletes source repo.
	inh, err := provisionIsolatedWorkspace(ctx, WorkspaceModeInherit, repoDir, "root_1", "Reader")
	if err != nil {
		t.Fatalf("inherit provision failed: %v", err)
	}
	if inh.Isolated || inh.Mode != WorkspaceModeInherit {
		t.Fatalf("unexpected inherit result: %+v", inh)
	}
	if err := teardownIsolatedWorkspace(ctx, inh.Mode, inh.SourceCWD, inh.WorkspacePath); err != nil {
		t.Fatalf("inherit teardown failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("source repo damaged by inherit teardown: %v", err)
	}

	// Dirty the source repo before share/branch so dirty warning is verified.
	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. share mode: detached git worktree at HEAD + clean teardown.
	sh, err := provisionIsolatedWorkspace(ctx, WorkspaceModeShare, repoDir, "root_1", "Auth Auditor")
	if err != nil {
		t.Fatalf("share provision failed: %v", err)
	}
	if !sh.Isolated || sh.Mode != WorkspaceModeShare || sh.BaseRevision != headSHA {
		t.Fatalf("unexpected share result: %+v", sh)
	}
	if sh.DirtyWarning == "" {
		t.Fatal("expected dirty warning when source repo has uncommitted changes")
	}
	if _, err := os.Stat(filepath.Join(sh.WorkspacePath, "README.md")); err != nil {
		t.Fatalf("worktree missing README.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sh.WorkspacePath, "dirty.txt")); !os.IsNotExist(err) {
		t.Fatalf("worktree should start from HEAD and not contain uncommitted dirty.txt")
	}
	canonIsolationRoot := sh.IsolationRoot
	if eval, eerr := filepath.EvalSymlinks(sh.IsolationRoot); eerr == nil && eval != "" {
		canonIsolationRoot = eval
	}
	wtListBefore, err := runGitCommand(ctx, repoDir, "worktree", "list", "--porcelain")
	if err != nil || !strings.Contains(strings.ToLower(filepath.ToSlash(wtListBefore)), strings.ToLower(filepath.ToSlash(canonIsolationRoot))) {
		t.Fatalf("expected worktree in git worktree list: err=%v out=%q want=%q", err, wtListBefore, canonIsolationRoot)
	}
	if err := teardownIsolatedWorkspace(ctx, sh.Mode, sh.SourceCWD, sh.WorkspacePath); err != nil {
		t.Fatalf("share teardown failed: %v", err)
	}
	if _, err := os.Stat(sh.IsolationRoot); !os.IsNotExist(err) {
		t.Fatalf("expected share worktree dir to be removed, stat err=%v", err)
	}
	wtListAfter, _ := runGitCommand(ctx, repoDir, "worktree", "list", "--porcelain")
	if strings.Contains(strings.ToLower(filepath.ToSlash(wtListAfter)), strings.ToLower(filepath.ToSlash(canonIsolationRoot))) {
		t.Fatalf("expected pruned worktree list not to mention %q, got %q", canonIsolationRoot, wtListAfter)
	}

	// 3. branch mode: local clone (--local --no-hardlinks) + clean teardown.
	br, err := provisionIsolatedWorkspace(ctx, WorkspaceModeBranch, repoDir, "root_1", "Branch Worker")
	if err != nil {
		t.Fatalf("branch provision failed: %v", err)
	}
	if !br.Isolated || br.Mode != WorkspaceModeBranch || br.BaseRevision != headSHA {
		t.Fatalf("unexpected branch result: %+v", br)
	}
	gitDirInfo, err := os.Stat(filepath.Join(br.IsolationRoot, ".git"))
	if err != nil || !gitDirInfo.IsDir() {
		t.Fatalf("expected branch clone to have standalone .git directory, err=%v", err)
	}
	if err := os.WriteFile(filepath.Join(br.WorkspacePath, "README.md"), []byte("branch edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origReadme, _ := os.ReadFile(filepath.Join(repoDir, "README.md"))
	if string(origReadme) != "hello world\n" {
		t.Fatalf("branch clone edit leaked into source repo: %q", string(origReadme))
	}
	if err := teardownIsolatedWorkspace(ctx, br.Mode, br.SourceCWD, br.WorkspacePath); err != nil {
		t.Fatalf("branch teardown failed: %v", err)
	}
	if _, err := os.Stat(br.IsolationRoot); !os.IsNotExist(err) {
		t.Fatalf("expected branch clone dir to be removed, stat err=%v", err)
	}

	// 4. Safety guard: teardown refuses paths outside workspaceBaseDir().
	if err := teardownIsolatedWorkspace(ctx, WorkspaceModeShare, repoDir, repoDir); err == nil {
		t.Fatal("expected safety guard error when attempting teardown on source repo outside ic-sw")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "README.md")); err != nil {
		t.Fatalf("source repo must remain intact after refused teardown: %v", err)
	}

	// 5. Non-git folder rejects share mode cleanly.
	nonGit := t.TempDir()
	if _, err := provisionIsolatedWorkspace(ctx, WorkspaceModeShare, nonGit, "root_1", "NoGit"); err == nil {
		t.Fatal("expected error provisioning share workspace on non-git directory")
	}
}
