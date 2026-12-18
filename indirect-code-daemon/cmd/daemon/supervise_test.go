package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSuperviseLoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "marker")
	code, _ := execDaemon(exe, dir, []string{"--test-fake-supervise", marker})
	if code != 42 {
		t.Fatalf("first run code = %d; want 42", code)
	}
	code, err = execDaemon(exe, dir, []string{"--test-fake-supervise", marker})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if code != 0 {
		t.Fatalf("second run code = %d; want 0", code)
	}
	fmt.Println("supervise codes OK: 42 then 0")
}
