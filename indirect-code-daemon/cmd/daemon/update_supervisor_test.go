package main

import (
	"errors"
	"os"
	"testing"
)

func TestSupervisorDistinguishesUpdateFromCrash(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"update", "stale", "crash"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			_, err := execDaemon(exe, dir, []string{"--test-fake-update", mode})
			if mode == "update" {
				if !errors.Is(err, errUpdateHandoff) {
					t.Fatalf("supervisor would restart during update: %v", err)
				}
			} else if err == nil || errors.Is(err, errUpdateHandoff) {
				t.Fatalf("ordinary crash lost supervision: %v", err)
			}
		})
	}
}
