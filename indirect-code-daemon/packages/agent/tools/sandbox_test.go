package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxLockedBlocksOutside(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "a.txt")
	os.WriteFile(outsideFile, []byte("secret"), 0o644)

	sb := NewSandbox(root)
	sb.Lock()

	if err := sb.CheckPath(outsideFile); err == nil {
		t.Fatal("expected outside path to be blocked")
	}
	inside := filepath.Join(root, "ok.txt")
	if err := sb.CheckPath(inside); err != nil {
		t.Fatalf("inside path blocked unexpectedly: %v", err)
	}
}

func TestSandboxExtraRootAllowedWhenLocked(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	brain := t.TempDir()
	other := t.TempDir()

	sb := NewSandbox(root)
	sb.AllowExtra(brain)
	sb.Lock()

	brainFile := filepath.Join(brain, "scratch.txt")
	if err := sb.CheckPath(brainFile); err != nil {
		t.Fatalf("extra root blocked unexpectedly: %v", err)
	}
	if err := sb.CheckCommand("cat " + brainFile); err != nil {
		t.Fatalf("shell path in extra root blocked unexpectedly: %v", err)
	}
	if err := sb.CheckCommand("cd " + brain + " && ls"); err != nil {
		t.Fatalf("cd into extra root blocked unexpectedly: %v", err)
	}
	if err := sb.CheckPath(filepath.Join(other, "a.txt")); err == nil {
		t.Fatal("expected path outside root and extra roots to be blocked")
	}
	if err := sb.CheckCommand("cd " + other + " && ls"); err == nil {
		t.Fatal("expected cd outside root and extra roots to be blocked")
	}
}

func TestSandboxUnlockedAllows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	sb := NewSandbox(root)
	if err := sb.CheckPath(filepath.Join(outside, "a.txt")); err != nil {
		t.Fatalf("unlocked should allow: %v", err)
	}
}

func TestSandboxCommandBanned(t *testing.T) {
	t.Parallel()
	sb := NewSandbox(t.TempDir())
	sb.Lock()
	cases := []string{
		"sudo apt-get install foo",
		"rm -rf /",
		"cd /etc && ls",
		"cd .. && rm foo",
	}
	for _, c := range cases {
		if err := sb.CheckCommand(c); err == nil {
			t.Fatalf("expected %q to be banned", c)
		}
	}
	// Allowed:
	for _, c := range []string{"ls", "go test ./...", "cd subdir && ls"} {
		if err := sb.CheckCommand(c); err != nil {
			t.Fatalf("expected %q to be allowed: %v", c, err)
		}
	}
}

// TestBashToolRejectsOutsidePathWhenLocked is a regression for issue #94.
func TestBashToolRejectsOutsidePathWhenLocked(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := NewSandbox(root)
	sb.Lock()
	tool := &BashTool{CWD: root, Sandbox: sb}

	_, err := tool.Execute(context.Background(), mustJSONRaw(t, map[string]any{"command": "cat " + outsideFile, "summary": "Outside file read attempt"}), nil)
	if err == nil {
		t.Fatal("expected jailed bash to reject outside path")
	}
	if strings.Contains(err.Error(), "summary is required") {
		t.Fatalf("expected jail rejection, got summary validation error: %v", err)
	}
}

func TestSandboxAllowsNullDeviceRedirectionWhenLocked(t *testing.T) {
	t.Parallel()
	sb := NewSandbox(t.TempDir())
	sb.Lock()

	allowed := []string{
		"command -v go >" + os.DevNull + " 2>&1",
		"cat <" + os.DevNull,
		"cat \"" + os.DevNull + "\"",
	}
	for _, command := range allowed {
		if err := sb.CheckCommand(command); err != nil {
			t.Errorf("expected %q to be allowed: %v", command, err)
		}
	}

	blocked := []string{"cat /dev/zero", "cat /dev/null/child"}
	for _, command := range blocked {
		if err := sb.CheckCommand(command); err == nil {
			t.Errorf("expected null-device lookalike %q to be blocked", command)
		}
	}
}

// TestSandboxAllowsCDIntoSubdir is the regression for issue #39: a `cd`
// into a subdirectory of the sandbox root, spelled as an absolute path,
// must be allowed. The old guard rejected any `cd /...` outright, which
// wasted turns and nudged the model toward trying to break out of jail.
func TestSandboxAllowsCDIntoSubdir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sub := filepath.Join(root, "packages", "provider")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	sb := NewSandbox(root)
	sb.Lock()

	insideFile := filepath.Join(root, "inside file.txt")
	if err := os.WriteFile(insideFile, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"cd " + sub + " && go build ./...",
		"cd " + root + " && go build ./...",
		"cd " + root, // bare cd to root
		"cd packages/provider && go build",
		"cd \"" + sub + "\" && ls", // quoted absolute path
		"cat \"" + insideFile + "\"",
	}
	for _, c := range allowed {
		if err := sb.CheckCommand(c); err != nil {
			t.Fatalf("expected %q to be allowed: %v", c, err)
		}
	}

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked := []string{
		"cd /etc",
		"cd / && ls",
		"cd ..",                    // parent of root escapes
		"cd " + filepath.Dir(root), // explicit parent
		"cat " + outsideFile,
		"cat <" + outsideFile,
		"grep secret ../secret.txt",
		"cat ${HOME}/.ssh/config",
	}
	for _, c := range blocked {
		if err := sb.CheckCommand(c); err == nil {
			t.Fatalf("expected %q to be blocked", c)
		}
	}
}

// TestSandboxDisplayPath covers issue #39's secondary cause: tool
// results / errors should present paths relative to the sandbox root
// when jailed, so the model isn't biased toward absolute paths.
func TestSandboxDisplayPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sub := filepath.Join(root, "pkg", "foo.go")
	outside := filepath.Join(t.TempDir(), "x.go")

	sb := NewSandbox(root)

	// Unlocked: returns the given form verbatim.
	if got := sb.DisplayPath(sub, "pkg/foo.go"); got != "pkg/foo.go" {
		t.Fatalf("unlocked DisplayPath = %q; want verbatim", got)
	}

	sb.Lock()
	if got := sb.DisplayPath(sub, sub); got != "./pkg/foo.go" {
		t.Fatalf("DisplayPath(abs inside) = %q; want ./pkg/foo.go", got)
	}
	if got := sb.DisplayPath(root, root); got != "." {
		t.Fatalf("DisplayPath(root) = %q; want .", got)
	}
	// Outside root: fall back to the given form (don't fabricate a path).
	if got := sb.DisplayPath(outside, "x.go"); got != "x.go" {
		t.Fatalf("DisplayPath(outside) = %q; want given fallback", got)
	}
}

func TestReadToolRejectsOutsideWhenLocked(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "a.txt")
	os.WriteFile(outsideFile, []byte("x"), 0o644)

	sb := NewSandbox(root)
	sb.Lock()
	tool := &ReadTool{CWD: root, Sandbox: sb}

	_, err := tool.Execute(context.Background(),
		mustJSONRaw(t, map[string]any{"path": outsideFile}), nil)
	if err == nil {
		t.Fatal("expected sandbox error")
	}
}

func mustJSONRaw(t *testing.T, v any) []byte {
	t.Helper()
	return mustJSON(t, v)
}

func TestSandboxReadOnlyBlocksGitFlagsAndNestedShell(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sb := NewSandbox(root)
	sb.SetProjectReadOnly(true)

	allowed := []string{
		"git status --short",
		"git -C . status",
		"git --no-pager log -n 5",
		"git -c color.ui=false diff",
		"ls -la",
		"cat README.md",
	}
	for _, cmd := range allowed {
		if err := sb.CheckCommand(cmd); err != nil {
			t.Fatalf("expected %q to be allowed in read-only mode, got: %v", cmd, err)
		}
	}

	blocked := []string{
		"git -C . commit -m pwned",
		"git --git-dir=.git push origin main",
		"git -c core.pager=touch_pwned log",
		"git -c core.hooksPath=/tmp status",
		"git -c alias.status=!rm status",
		"sh -c \"rm -rf /\"",
		"bash -c 'touch pwned'",
		"sh script.sh",
		"eval \"rm -f a.txt\"",
		"env rm -f a.txt",
		"command rm -f a.txt",
		"nice -n 10 rm a.txt",
		"echo $(rm a.txt)",
		"echo `touch a.txt`",
		"find . -name '*.tmp' -delete",
		"find . -exec rm {} +",
		"sed -i 's/a/b/' file.txt",
		"cat file.txt > out.txt",
		"cat file.txt >> out.txt",
		"python -c \"open('x','w').write('1')\"",
		"node -e \"require('fs').writeFileSync('x','1')\"",
		"perl -e 'open(F,\">x\")'",
		"ruby -e 'File.write(\"x\",\"1\")'",
		"go build ./...",
		"make all",
		"npm install",
		"exec_script ; rm -rf src",
	}
	for _, cmd := range blocked {
		if err := sb.CheckCommand(cmd); err == nil {
			t.Fatalf("expected %q to be blocked in read-only mode", cmd)
		}
	}

	sb.Lock()
	for _, lockedCmd := range []string{
		"sh -c 'cat $HOME/.ssh/id_rsa'",
		"bash -c \"cat ~/.ssh/id_rsa\"",
		"echo $(cat $HOME/.ssh/id_rsa)",
		"exec_script ; cd /etc",
	} {
		if err := sb.CheckCommand(lockedCmd); err == nil {
			t.Fatalf("expected %q to be blocked in locked mode", lockedCmd)
		}
	}

	perms := &PermissionSet{}
	perms.Bash.Mode = "allowlist"
	perms.Bash.Allow = []string{"exec_script", "node"}
	sb.Permissions = perms
	if err := sb.CheckExecScriptPermission(); err != nil {
		t.Fatalf("expected CheckExecScriptPermission to pass, got: %v", err)
	}
	if err := sb.CheckBashPermission("exec_script ; rm -rf src"); err == nil {
		t.Fatal("expected CheckBashPermission to reject 'exec_script ; rm -rf src'")
	}
}
