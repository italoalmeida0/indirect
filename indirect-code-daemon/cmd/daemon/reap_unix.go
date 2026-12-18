//go:build !windows

package main

import (
	"syscall"
	"time"

	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/proctable"
	"indirect/indirect-code-daemon/packages/runner"
)

// reapStoredCommand kills the command's group from the durable state
// (V2R-002): used when the runner died without reaping its own tree.
func reapStoredCommand(st *runner.State) {
	reapStoredCommandWithGrace(st, 0)
}

func reapStoredCommandWithGrace(st *runner.State, grace time.Duration) {
	if !processutil.Matches(st.CmdPID, st.CommandIdentity) {
		return
	}
	pgid := st.CmdPgid
	if pgid <= 0 {
		pgid = st.CmdPID
	}
	if pgid <= 0 {
		return
	}
	if syscall.Kill(-pgid, 0) != nil {
		return
	}
	grace = runner.EffectiveKillGrace(grace)
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	proctable.KillTree(pgid, int(syscall.SIGTERM))
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Reparented survivors are reachable through the group, not a ppid walk.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	proctable.KillTree(pgid, int(syscall.SIGKILL))
}

// reapCommandFromState kills the command's group read from the runner's
// state file (V2R-002) — the fallback that makes Stop a guarantee even if
// the runner never gets to run its own reap.
func reapCommandFromState(root, jobID string) {
	reapCommandFromStateWithGrace(root, jobID, 0)
}

func reapCommandFromStateWithGrace(root, jobID string, grace time.Duration) {
	st, err := runner.ReadState(runner.StatePath(root, jobID))
	if err != nil {
		return
	}
	reapStoredCommandWithGrace(st, grace)
}
