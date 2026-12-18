//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRegressionHeartbeatAndTerminalState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The heartbeat/terminal-write race is platform-independent; this
	// unit uses a POSIX shell. The Windows lanes cover the same code path
	// through the daemon regression suite (real shell resolution).
	spec := Spec{
		JobID:           "race",
		SessionID:       "s",
		Kind:            "bash",
		Path:            "/bin/sh",
		Args:            []string{"-c", "sleep 0.18"},
		Env:             os.Environ(),
		Root:            root,
		RunnerVersion:   "test",
		OutPath:         filepath.Join(root, "out.log"),
		BrainPath:       filepath.Join(root, "brain.log"),
		StateWriteEvery: 50 * time.Millisecond,
	}
	if code := Run(spec); code != 0 {
		t.Fatalf("exit %d", code)
	}
	st, err := ReadState(StatePath(root, "race"))
	if err != nil {
		t.Fatalf("read terminal state: %v", err)
	}
	if !st.Terminal() || st.Status != StatusDone {
		t.Fatalf("expected terminal done state, got %+v", st)
	}
}
