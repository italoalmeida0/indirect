//go:build !windows

package mcp

import (
	"os/exec"
	"syscall"
	"time"

	"indirect/indirect-code-daemon/packages/proctable"
)

type osProcHandle struct{}

func (h *osProcHandle) Close() {}

func configureProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func processGroupOf(pid int) int {
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid > 0 {
		return pgid
	}
	return pid
}

func attachProcOwnership(_ *exec.Cmd) (*osProcHandle, error) {
	return &osProcHandle{}, nil
}

func validateCommandArgsForPlatform(_ string, _ []string) error {
	return nil
}

func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	return syscall.Kill(-pgid, 0) == nil
}

func stopProcessTree(pid, pgid int, _ *osProcHandle, waitDone <-chan struct{}) {
	if pgid <= 0 {
		pgid = pid
	}
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	}
	if pid > 0 {
		proctable.KillTree(pid, int(syscall.SIGTERM))
	}

	deadline := time.Now().Add(stdioTermGrace)
	for time.Now().Before(deadline) {
		exited := false
		if waitDone != nil {
			select {
			case <-waitDone:
				exited = true
			default:
			}
		}
		if (exited || waitDone == nil) && !groupAlive(pgid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if pid > 0 {
		proctable.KillTree(pid, int(syscall.SIGKILL))
	}
}

func cleanupExitedTree(pid, pgid int, _ *osProcHandle) {
	if pgid <= 0 {
		pgid = pid
	}
	if !groupAlive(pgid) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	proctable.KillTree(pid, int(syscall.SIGTERM))
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !groupAlive(pgid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	proctable.KillTree(pid, int(syscall.SIGKILL))
}

func reapOrphanProcess(pid, pgid int) {
	stopProcessTree(pid, pgid, nil, nil)
}
