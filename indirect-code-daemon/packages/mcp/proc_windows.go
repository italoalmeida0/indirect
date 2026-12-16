//go:build windows

package mcp

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"indirect/indirect-code-daemon/packages/proctable"
)

var (
	modKernel32UTF8  = syscall.NewLazyDLL("kernel32.dll")
	procSetOutputCP  = modKernel32UTF8.NewProc("SetConsoleOutputCP")
	procSetConsoleCP = modKernel32UTF8.NewProc("SetConsoleCP")
)

const cpUTF8 = 65001

func init() {
	// Best effort: ensure UTF-8 console codepage for Windows stdio children.
	_, _, _ = procSetOutputCP.Call(uintptr(cpUTF8))
	_, _, _ = procSetConsoleCP.Call(uintptr(cpUTF8))
}

type jobAccounting struct {
	TotalUserTime, TotalKernelTime, PeriodUserTime, PeriodKernelTime               int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses uint32
}

type osProcHandle struct {
	job windows.Handle
}

func (h *osProcHandle) Close() {
	if h == nil || h.job == 0 {
		return
	}
	_ = windows.CloseHandle(h.job)
	h.job = 0
}

func (h *osProcHandle) Terminate() error {
	if h == nil || h.job == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(h.job, 1); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var accounting jobAccounting
		err := windows.QueryInformationJobObject(
			h.job,
			windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&accounting)),
			uint32(unsafe.Sizeof(accounting)),
			nil,
		)
		if err != nil {
			return err
		}
		if accounting.ActiveProcesses == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mcp job object did not drain")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func configureProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func processGroupOf(pid int) int { return pid }

func attachProcOwnership(cmd *exec.Cmd) (*osProcHandle, error) {
	if cmd == nil || cmd.Process == nil {
		return nil, fmt.Errorf("nil process")
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	err = windows.AssignProcessToJobObject(job, p)
	_ = windows.CloseHandle(p)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	return &osProcHandle{job: job}, nil
}

func validateCommandArgsForPlatform(cmdStr string, args []string) error {
	resolved := cmdStr
	if looked, err := exec.LookPath(cmdStr); err == nil && looked != "" {
		resolved = looked
	}
	if err := validateWindowsBatchArgs(resolved, args); err != nil {
		return err
	}
	return validateWindowsBatchArgs(cmdStr, args)
}

func stopProcessTree(pid, _ int, handle *osProcHandle, _ <-chan struct{}) {
	if handle != nil && handle.job != 0 {
		_ = handle.Terminate()
	}
	if pid > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
		configureProcAttr(cmd)
		_ = cmd.Run()
		proctable.KillTree(pid, 9)
	}
}

func cleanupExitedTree(pid, _ int, handle *osProcHandle) {
	if handle != nil && handle.job != 0 {
		_ = handle.Terminate()
	}
	if pid > 0 {
		proctable.KillTree(pid, 9)
	}
}

func reapOrphanProcess(pid, _ int) {
	stopProcessTree(pid, 0, nil, nil)
}
