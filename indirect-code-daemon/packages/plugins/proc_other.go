//go:build !windows

package plugins

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func configureHiddenCmd(_ *exec.Cmd) {}

// EvalPath resolves symlinks to a canonical cleaned path.
func EvalPath(p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func createPluginLink(target, linkPath string) error {
	if err := os.Symlink(target, linkPath); err != nil {
		return fmt.Errorf("create plugin symlink: %w", err)
	}
	return nil
}
