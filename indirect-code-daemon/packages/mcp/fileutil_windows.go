//go:build windows

package mcp

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func renameFile(src, dst string) error {
	deadline := time.Now().Add(time.Second)
	for delay := 5 * time.Millisecond; ; delay = min(delay*2, 100*time.Millisecond) {
		err := os.Rename(src, dst)
		if err == nil || time.Now().After(deadline) ||
			(!errors.Is(err, windows.ERROR_SHARING_VIOLATION) &&
				!errors.Is(err, windows.ERROR_LOCK_VIOLATION) &&
				!errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(delay)
	}
}
