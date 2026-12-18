package plugins

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestInstallLocalCopyDryRunAndOverwrite(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	createSamplePlugin(t, src, "local-demo")
	// Add a .git directory to ensure it is stripped during copy.
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Add executable script to check mode preservation.
	if err := os.MkdirAll(filepath.Join(src, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "scripts", "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	// DryRun should validate without writing to dest.
	dry, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: dest,
		DryRun:     true,
		Strict:     true,
	})
	if err != nil {
		t.Fatalf("DryRun failed: %v (findings=%+v)", err, dry.Findings)
	}
	if dry.Dir != "local-demo" {
		t.Fatalf("DryRun dir = %q, want local-demo", dry.Dir)
	}
	if _, statErr := os.Stat(filepath.Join(dest, "local-demo")); !os.IsNotExist(statErr) {
		t.Fatal("DryRun should not commit plugin directory")
	}

	// Real install
	res, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: dest,
		Strict:     true,
	})
	if err != nil {
		t.Fatalf("InstallLocal failed: %v", err)
	}
	if res.Replaced || res.TargetPath == "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(res.TargetPath, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git directory should have been excluded from installed plugin")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(res.TargetPath, "scripts", "run.sh"))
		if err != nil || st.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected 0755 executable bit preserved, got mode %v err %v", st.Mode(), err)
		}
	}

	// Re-install without overwrite must fail with ErrPluginExists.
	if _, err := InstallLocal(context.Background(), src, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrPluginExists) {
		t.Fatalf("expected ErrPluginExists, got %v", err)
	}

	// Overwrite swaps atomically and honors optional Scope.
	res2, err := InstallLocal(context.Background(), src, InstallOptions{
		PluginsDir: dest,
		Scope:      ScopeWorkspace,
		Overwrite:  true,
	})
	if err != nil || !res2.Replaced || res2.Plugin == nil || res2.Plugin.Scope != ScopeWorkspace {
		t.Fatalf("expected Overwrite to succeed with Replaced=true and Scope=workspace, got res=%+v err=%v", res2, err)
	}
}

func TestInstallLocalRejectsEscapingSymlink(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	createSamplePlugin(t, src, "sym-escape")
	if err := os.Symlink(secretFile, filepath.Join(src, "leak.txt")); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}

	dest := t.TempDir()
	_, err := InstallLocal(context.Background(), src, InstallOptions{PluginsDir: dest})
	if !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for escaping symlink, got %v", err)
	}
}

func TestInstallArchiveZipAndTarGz(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// Build a valid .zip with a single top-level directory (auto-unwrapped).
	zipPath := filepath.Join(tmp, "demo-v1.zip")
	buildZip(t, zipPath, []zipEntry{
		{name: "demo-1.0.0/plugin.json", body: `{"name":"zip-plugin","version":"1.0.0"}`},
		{name: "demo-1.0.0/rules/AGENTS.md", body: "Rule from zip"},
	})
	dest := t.TempDir()
	res, err := InstallArchive(context.Background(), zipPath, InstallOptions{PluginsDir: dest})
	if err != nil {
		t.Fatalf("InstallArchive(.zip) failed: %v", err)
	}
	if res.Dir != "zip-plugin" || len(res.Plugin.RuleFiles) != 1 {
		t.Fatalf("unexpected zip install result: %+v", res)
	}

	// Build a valid .tar.gz
	tgzPath := filepath.Join(tmp, "demo.tar.gz")
	buildTarGz(t, tgzPath, []tarEntry{
		{name: "plugin.json", typeflag: tar.TypeReg, body: `{"name":"tgz-plugin","version":"1.0.0"}`},
		{name: "skills/one.js", typeflag: tar.TypeReg, body: `export default { name:"one", description:"d", body:"b" };`},
	})
	res2, err := InstallArchive(context.Background(), tgzPath, InstallOptions{PluginsDir: dest})
	if err != nil {
		t.Fatalf("InstallArchive(.tar.gz) failed: %v", err)
	}
	if res2.Dir != "tgz-plugin" || len(res2.Plugin.SkillFiles) != 1 {
		t.Fatalf("unexpected tar.gz install result: %+v", res2)
	}
}

func TestInstallArchiveSecurityRejections(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dest := t.TempDir()

	// 1. Zip-slip traversal
	zipSlip := filepath.Join(tmp, "slip.zip")
	buildZip(t, zipSlip, []zipEntry{
		{name: "../evil.txt", body: "pwn"},
	})
	if _, err := InstallArchive(context.Background(), zipSlip, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrUnsafeArchiveEntry) {
		t.Fatalf("expected ErrUnsafeArchiveEntry for zip-slip, got %v", err)
	}

	// 2. Zip drive-letter path
	zipDrive := filepath.Join(tmp, "drive.zip")
	buildZip(t, zipDrive, []zipEntry{
		{name: "C:/Windows/evil.txt", body: "pwn"},
	})
	if _, err := InstallArchive(context.Background(), zipDrive, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrUnsafeArchiveEntry) {
		t.Fatalf("expected ErrUnsafeArchiveEntry for drive letter, got %v", err)
	}

	// 3. Zip symlink
	zipSym := filepath.Join(tmp, "sym.zip")
	buildZip(t, zipSym, []zipEntry{
		{name: "link", body: "/etc/passwd", mode: os.ModeSymlink | 0o777},
	})
	if _, err := InstallArchive(context.Background(), zipSym, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrUnsafeArchiveEntry) {
		t.Fatalf("expected ErrUnsafeArchiveEntry for zip symlink, got %v", err)
	}

	// 4. Tar symlink & hardlink
	tarSym := filepath.Join(tmp, "sym.tar.gz")
	buildTarGz(t, tarSym, []tarEntry{
		{name: "escape", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	})
	if _, err := InstallArchive(context.Background(), tarSym, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrUnsafeArchiveEntry) {
		t.Fatalf("expected ErrUnsafeArchiveEntry for tar symlink, got %v", err)
	}

	tarHard := filepath.Join(tmp, "hard.tar.gz")
	buildTarGz(t, tarHard, []tarEntry{
		{name: "hard", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
	})
	if _, err := InstallArchive(context.Background(), tarHard, InstallOptions{PluginsDir: dest}); !errors.Is(err, ErrUnsafeArchiveEntry) {
		t.Fatalf("expected ErrUnsafeArchiveEntry for tar hardlink, got %v", err)
	}
}

func TestValidateGitURLAndRef(t *testing.T) {
	t.Parallel()
	validURLs := []string{
		"https://github.com/org/plugin.git",
		"https://gitlab.com/org/plugin",
	}
	for _, u := range validURLs {
		if _, err := ValidateGitURL(u); err != nil {
			t.Fatalf("ValidateGitURL(%q) unexpected error: %v", u, err)
		}
	}
	invalidURLs := []string{
		"",
		"http://github.com/org/plugin.git",
		"file:///etc/passwd",
		"ssh://git@github.com/org/plugin.git",
		"git@github.com:org/plugin.git",
		"--upload-pack=evil",
		"-c core.hooksPath=/tmp",
		"https://github.com/org/plugin\n--evil",
		// Embedded credentials
		"https://user:pass@github.com/org/plugin.git",
		"https://ghp_secret@github.com/org/plugin.git",
		// Loopback / unspecified / non-canonical IP literals
		"https://localhost/org/plugin.git",
		"https://foo.localhost/org/plugin.git",
		"https://127.0.0.1/org/plugin.git",
		"https://[::1]/org/plugin.git",
		"https://0.0.0.0/org/plugin.git",
		"https://2130706433/org/plugin.git",
		"https://0x7f000001/org/plugin.git",
		"https://0177.0.0.1/org/plugin.git",
		// Cloud metadata / link-local / IPv6 transition
		"https://169.254.169.254/latest/meta-data",
		"https://169.254.170.2/v2/credentials",
		"https://100.100.100.200/latest/meta-data",
		"https://[fd00:ec2::254]/latest/meta-data",
		"https://[fe80::1]/org/plugin.git",
		"https://[64:ff9b::169.254.169.254]/latest",
		"https://metadata.google.internal/computeMetadata",
		"https://metadata/org/plugin.git",
		"https://instance-data/org/plugin.git",
	}
	for _, u := range invalidURLs {
		if _, err := ValidateGitURL(u); err == nil {
			t.Fatalf("expected ValidateGitURL(%q) to fail", u)
		}
	}

	if err := ValidateGitRef("v1.2.3"); err != nil {
		t.Fatalf("valid ref rejected: %v", err)
	}
	for _, badRef := range []string{"--branch", "-main", "a..b", "ref with space"} {
		if err := ValidateGitRef(badRef); err == nil {
			t.Fatalf("expected ValidateGitRef(%q) to fail", badRef)
		}
	}
}

func TestSweepStagingOrphans(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldStage := filepath.Join(dir, ".staging-old")
	keepDir := filepath.Join(dir, "real-plugin")
	if err := os.MkdirAll(oldStage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldStage, oldTime, oldTime)

	if err := SweepStagingOrphans(dir, time.Hour); err != nil {
		t.Fatalf("SweepStagingOrphans: %v", err)
	}
	if _, err := os.Stat(oldStage); !os.IsNotExist(err) {
		t.Fatal("old staging orphan should have been removed")
	}
	if _, err := os.Stat(keepDir); err != nil {
		t.Fatal("real plugin directory should remain untouched")
	}
}

type zipEntry struct {
	name string
	body string
	mode os.FileMode
}

func buildZip(t *testing.T, dst string, entries []zipEntry) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

func buildTarGz(t *testing.T, dst string, entries []tarEntry) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}
