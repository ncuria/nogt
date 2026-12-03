//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func hideWindow(cmd *exec.Cmd) {} // only Windows opens console windows for child processes

// connReset: the other end reset the connection.
func connReset(err error) bool { return errors.Is(err, syscall.ECONNRESET) }

// lockFD: an exclusive flock on f; with wait false, errLocked if it's held elsewhere.
func lockFD(f *os.File, wait bool) error {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	err := syscall.Flock(int(f.Fd()), how)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errLocked
	}
	return err
}

// ancestry returns pid and its ancestors up to the nearest claude (included), and the first
// controlling tty on the way. Hook commands may run without a tty of their own, so we walk up to
// claude's. Stopping at the nearest claude matters when one claude runs another (claude -p from
// its Bash tool): the inner one's events must not count for the outer session. Claude waits for
// hooks on every tool call, so this is quick: straight from the kernel where the system allows it
// (fastLookup), otherwise one ps call.
func ancestry(pid int) ([]int, string) {
	lookup := fastLookup()
	if lookup == nil {
		lookup = psLookup()
	}
	// An npm-installed Claude shows as "node", so no claude is found and the walk goes up to init:
	// hook events still match, just without the nested-claude protection.
	return walkAncestry(pid, lookup)
}

// psLookup: process facts from one ps call (none when ps fails, so the walk stops at once).
func psLookup() func(int) (int, string, string, bool) {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,tty=,comm=").Output()
	if err != nil {
		return func(int) (int, string, string, bool) { return 0, "", "", false }
	}
	type proc struct {
		ppid int
		tty  string
		name string
	}
	procs := map[int]proc{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		pp, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		procs[p] = proc{pp, f[2], filepath.Base(strings.Join(f[3:], " "))}
	}
	return func(p int) (int, string, string, bool) {
		x, ok := procs[p]
		return x.ppid, x.tty, x.name, ok
	}
}
