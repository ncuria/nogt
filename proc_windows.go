//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// connReset: the other end reset the connection (Windows reports it as WSAECONNRESET).
func connReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, windows.WSAECONNRESET)
}

// lockFD: an exclusive LockFileEx on f; with wait false, errLocked if it's held elsewhere.
func lockFD(f *os.File, wait bool) error {
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLocked
	}
	return err
}

// hideWindow keeps child processes (the PowerShell driver, git) from opening console windows.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

// ancestry returns pid and its ancestors up to the nearest Claude process (included), from a
// snapshot of all processes (Windows has no tty). The core matches a hook event to a session by
// finding the session's claude pid in this chain. See the Unix version for why it stops there.
func ancestry(pid int) ([]int, string) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return []int{pid}, ""
	}
	defer windows.CloseHandle(snap)
	type proc struct {
		ppid int
		name string
	}
	procs := map[int]proc{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := strings.ToLower(windows.UTF16ToString(e.ExeFile[:]))
		// An npm install of Claude Code runs as node.exe. Counting every node.exe as Claude is safe
		// here: the walk starts at the hook, which Claude starts through a shell, so the first node.exe
		// above it is that Claude.
		if name == "claude.exe" || name == "node.exe" {
			name = "claude"
		}
		procs[int(e.ProcessID)] = proc{int(e.ParentProcessID), name}
	}
	return walkAncestry(pid, func(p int) (int, string, string, bool) {
		x, ok := procs[p]
		return x.ppid, "", x.name, ok
	})
}
