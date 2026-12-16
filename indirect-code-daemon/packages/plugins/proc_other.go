//go:build !windows

package plugins

import (
	"fmt"
	"os"
	"os/exec"
)

func configureHiddenCmd(_ *exec.Cmd) {}

func createPluginLink(target, linkPath string) error {
	if err := os.Symlink(target, linkPath); err != nil {
		return fmt.Errorf("create plugin symlink: %w", err)
	}
	return nil
}
