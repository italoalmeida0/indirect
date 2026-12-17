//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

func setChildPgid(cmd *exec.Cmd) {}

func configureHiddenCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return
	}
	cmd.SysProcAttr.HideWindow = true
}
