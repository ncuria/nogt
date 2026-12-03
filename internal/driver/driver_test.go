package driver

import (
	"testing"
	"time"
)

func TestCleanErr(t *testing.T) {
	in := "drivers/x: execution error: Error: Error: no tab with tty /dev/ttys9 (-2700)"
	if got := cleanErr(in); got != "no tab with tty /dev/ttys9" {
		t.Errorf("cleanErr = %q", got)
	}
	if got := cleanErr(""); got != "driver failed" {
		t.Errorf("empty: %q", got)
	}
}

func TestArgv(t *testing.T) {
	if a := argv("/x/nogt-driver-terminal-app"); len(a) != 1 {
		t.Errorf("a program runs as itself: %q", a)
	}
	if a := argv(`C:\x\nogt-driver-windows-console.PS1`); a[0] != "powershell.exe" || a[len(a)-1] != `C:\x\nogt-driver-windows-console.PS1` {
		t.Errorf("a .ps1 runs through PowerShell: %q", a)
	}
}

// A hub-only machine's driver answers every command with an error, never a crash.
func TestNoneRefusesWithoutCrashing(t *testing.T) {
	d := None()
	if _, err := d.Exec(nil, time.Second, "host"); err == nil {
		t.Error("Exec on none should be an error")
	}
	if raw, err := d.Call(nil, "list"); err != nil || string(raw) != "[]" {
		t.Errorf("list on none is empty: %s %v", raw, err)
	}
	if d.Optional("host") != nil {
		t.Error("Optional on none is nil")
	}
}
