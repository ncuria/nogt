package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// fastLookup reads a process's parent, tty and name straight from the kernel: about 15 µs a
// process, against about 100 ms for one `ps` call, and hooks run on every tool call. The name is
// the base of argv[0], which is what ps shows (Claude's own binary is named after its version).
func fastLookup() func(int) (int, string, string, bool) {
	return func(pid int) (int, string, string, bool) {
		k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil || int(k.Proc.P_pid) != pid {
			return 0, "", "", false
		}
		tty := "??"
		if k.Eproc.Tdev != -1 {
			tty = fmt.Sprintf("ttys%03d", uint32(k.Eproc.Tdev)&0xffffff)
		}
		name := unix.ByteSliceToString(k.Proc.P_comm[:])
		if a := argv0(pid); a != "" {
			name = filepath.Base(a)
		}
		return int(k.Eproc.Ppid), tty, name, true
	}
}

// argv0: a process's first argument, from kern.procargs2 (argc, the executable's path, padding,
// then the arguments, each ending in a NUL). Empty if it can't be read.
func argv0(pid int) string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 4 || binary.LittleEndian.Uint32(b) == 0 {
		return ""
	}
	b = b[4:]
	i := bytes.IndexByte(b, 0) // the end of the executable's path
	if i < 0 {
		return ""
	}
	b = bytes.TrimLeft(b[i:], "\x00")
	if j := bytes.IndexByte(b, 0); j >= 0 {
		return string(b[:j])
	}
	return ""
}
