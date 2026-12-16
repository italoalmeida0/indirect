//go:build windows

package plugins

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func configureHiddenCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func normalizeWindowsLinkTarget(target string) string {
	// Windows Readlink on NTFS junctions/reparse points may return `\??\C:\...`
	// or `\\?\C:\...` (or `\??\UNC\server\share`).
	for _, prefix := range []string{`\??\`, `\\?\`} {
		if strings.HasPrefix(target, prefix) {
			rest := target[len(prefix):]
			if strings.HasPrefix(strings.ToUpper(rest), `UNC\`) {
				return `\\` + rest[4:]
			}
			if len(rest) >= 2 && rest[1] == ':' {
				return rest
			}
		}
	}
	return target
}

// EvalPath resolves symlinks AND Windows NTFS directory junctions (which Go's
// os.Lstat marks os.ModeIrregular and filepath.EvalSymlinks does not traverse).
func EvalPath(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	const maxHops = 64
	cur := abs
	for hops := 0; hops < maxHops; hops++ {
		vol := filepath.VolumeName(cur)
		rest := strings.TrimPrefix(cur, vol)
		rest = strings.TrimLeft(rest, `/\`)
		base := vol + string(filepath.Separator)
		if rest == "" {
			resolved, eErr := filepath.EvalSymlinks(cur)
			if eErr != nil {
				return "", eErr
			}
			return filepath.Clean(resolved), nil
		}
		parts := strings.Split(rest, string(filepath.Separator))
		prefix := base
		restarted := false
		for i, part := range parts {
			if part == "" || part == "." {
				continue
			}
			next := filepath.Join(prefix, part)
			fi, lErr := os.Lstat(next)
			if lErr != nil {
				return "", lErr
			}
			if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				target, rErr := os.Readlink(next)
				if rErr != nil {
					prefix = next
					continue
				}
				target = normalizeWindowsLinkTarget(target)
				if !filepath.IsAbs(target) {
					target = filepath.Join(prefix, target)
				}
				rem := parts[i+1:]
				if len(rem) > 0 {
					cur = filepath.Clean(filepath.Join(append([]string{target}, rem...)...))
				} else {
					cur = filepath.Clean(target)
				}
				restarted = true
				break
			}
			prefix = next
		}
		if !restarted {
			resolved, eErr := filepath.EvalSymlinks(prefix)
			if eErr != nil {
				return "", eErr
			}
			return filepath.Clean(resolved), nil
		}
	}
	return "", fmt.Errorf("too many symlink or junction hops resolving %q", p)
}

// createPluginLink creates a directory symlink on Windows and falls back to an
// NTFS Directory Junction (via hidden cmd.exe mklink /J with validated paths)
// when os.Symlink fails due to missing SeCreateSymbolicLinkPrivilege (non-admin
// Windows without Developer Mode).
func createPluginLink(target, linkPath string) error {
	symlinkErr := os.Symlink(target, linkPath)
	if symlinkErr == nil {
		return nil
	}

	cleanTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return fmt.Errorf("create plugin symlink: %w (hint: enable Windows Developer Mode or use mode \"copy\")", symlinkErr)
	}
	cleanLink, err := filepath.Abs(filepath.Clean(linkPath))
	if err != nil {
		return fmt.Errorf("create plugin symlink: %w (hint: enable Windows Developer Mode or use mode \"copy\")", symlinkErr)
	}
	if st, statErr := os.Stat(cleanTarget); statErr != nil || !st.IsDir() {
		return fmt.Errorf("create plugin symlink: %w", symlinkErr)
	}
	// Reject cmd.exe metacharacters, quotes, or control chars before invoking mklink.
	const badChars = "\"&|<>^%!\r\n\x00"
	if strings.ContainsAny(cleanTarget, badChars) || strings.ContainsAny(cleanLink, badChars) {
		return fmt.Errorf("create plugin symlink: %w (Windows NTFS junction fallback unavailable for paths containing shell metacharacters; enable Windows Developer Mode or use mode \"copy\")", symlinkErr)
	}

	// Use raw CmdLine so Go's argv quoting cannot mis-escape mklink syntax while
	// our strict character check above guarantees no metacharacter injection.
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		CmdLine:    fmt.Sprintf(`cmd.exe /d /c mklink /J "%s" "%s"`, cleanLink, cleanTarget),
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if jErr := cmd.Run(); jErr != nil {
		detail := strings.TrimSpace(out.String())
		if detail != "" {
			return fmt.Errorf("create plugin symlink (%v) and NTFS directory junction fallback failed (%v: %s); enable Windows Developer Mode or use mode \"copy\"", symlinkErr, jErr, detail)
		}
		return fmt.Errorf("create plugin symlink (%v) and NTFS directory junction fallback failed (%v); enable Windows Developer Mode or use mode \"copy\"", symlinkErr, jErr)
	}
	return nil
}
