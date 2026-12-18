//go:build !windows

package runner

import (
	"os/exec"
	"time"
)

func ownCommand(cmd *exec.Cmd, grace time.Duration) (kill func() error, close func(), err error) {
	pgid := cmd.Process.Pid
	return func() error { reapCommandTreeWithGrace(pgid, grace); return nil }, func() {}, nil
}
