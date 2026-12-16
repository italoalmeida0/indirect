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
