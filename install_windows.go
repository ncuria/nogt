//go:build windows

package main

// Windows background mode: `nogt install` registers a per-user Scheduled Task that runs
// `nogt service` at logon, in the user's own session (a Windows service would run in session 0
// and couldn't reach the user's consoles). No admin rights needed.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const taskName = "nogt"

// FreeConsole, loaded from the system folder only (never a kernel32.dll next to nogt.exe).
var freeConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole")

func powershell(script string) (string, error) {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func installMain(args []string) {
	cfg, err := loadJoin()
	if err != nil {
		fmt.Fprintln(os.Stderr, "not joined yet: run `nogt join <hub-url> <join-code>` once first (it saves ~/.nogt/join.json)")
		os.Exit(1)
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "can't find this program:", err)
		os.Exit(1)
	}
	dest := installedPath() // Windows' standard place for per-user programs (no admin); settings, token and log stay in ~/.nogt
	stopInstalled(dest)     // an installed copy holds the .exe (Windows can't replace a running binary)
	copied := !strings.EqualFold(filepath.Clean(self), filepath.Clean(dest))
	if copied {
		if err := copyFile(self, dest); err != nil {
			fmt.Fprintln(os.Stderr, "copy to", dest, "failed:", err)
			os.Exit(1)
		}
	}
	script := `$ErrorActionPreference = 'Stop'
$me = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$a = New-ScheduledTaskAction -Execute ` + psQuote(dest) + ` -Argument 'service'
$t = New-ScheduledTaskTrigger -AtLogOn -User $me
$s = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable ` +
		`-ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew
$p = New-ScheduledTaskPrincipal -UserId $me -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName ` + psQuote(taskName) + ` -Action $a -Trigger $t -Settings $s -Principal $p -Force ` +
		`-Description ` + psQuote("nogt: keeps this machine joined to "+cfg.Hub) + ` | Out-Null
Start-ScheduledTask -TaskName ` + psQuote(taskName) + `
"registered for $me"`
	out, err := powershell(script)
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not register the scheduled task:", out)
		os.Exit(1)
	}
	fmt.Println("installed", dest)
	// Hooks installed from the downloaded copy point at a file that's about to be deleted: point
	// them at the installed one. The installed copy writes them, so the path is its own.
	if hooksPointElsewhere(dest) {
		if out, err := exec.Command(dest, "hook", "--install").CombinedOutput(); err != nil {
			fmt.Fprintln(os.Stderr, "updating the hooks to the installed copy failed:", strings.TrimSpace(string(out)))
		} else {
			fmt.Println("hooks now run", dest)
		}
	}
	fmt.Println("scheduled task", taskName, out, "- runs at logon, restarts if it stops; started now")
	fmt.Println("log:", filepath.Join(nogtDir, "nogt.log"))
	fmt.Println("If a `nogt join` window is still open, close it (Ctrl+C): one copy per machine.")
	if copied {
		fmt.Println("The file you ran is no longer needed and can be deleted:", self)
	}
}

// hooksPointElsewhere: nogt's hooks are installed, but at least one runs a program other than bin.
func hooksPointElsewhere(bin string) bool {
	b, err := os.ReadFile(claudeSettings())
	if err != nil {
		return false
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(b, &settings) != nil {
		return false
	}
	for _, groups := range settings.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if isNogtHook(h) && !strings.EqualFold(filepath.Clean(h["command"].(string)), filepath.Clean(bin)) {
					return true
				}
			}
		}
	}
	return false
}

// installedPath is where `nogt install` puts the program.
func installedPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = filepath.Join(home, "AppData", "Local")
	}
	return filepath.Join(base, "Programs", "nogt", "nogt.exe")
}

// stopInstalled stops the scheduled task (the supervisor) and the server it started, which keeps
// running on its own. It never stops this process: running `install` or `uninstall` from the
// installed copy itself is fine. (PowerShell's own $PID would name PowerShell, not nogt.)
func stopInstalled(dest string) {
	_, _ = powershell(`Stop-ScheduledTask -TaskName ` + psQuote(taskName) + ` -ErrorAction SilentlyContinue; ` +
		`Get-Process -Name nogt -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq ` + psQuote(dest) +
		` -and $_.Id -ne ` + strconv.Itoa(os.Getpid()) + ` } | Stop-Process -Force -ErrorAction SilentlyContinue; ` +
		`Start-Sleep -Milliseconds 500`) // nothing to stop is fine too
}

func uninstallMain(args []string) {
	stopInstalled(installedPath()) // the server too, so the machine disconnects and the folder can be deleted
	out, err := powershell(`Unregister-ScheduledTask -TaskName ` + psQuote(taskName) + ` -Confirm:$false`)
	if err != nil {
		fmt.Fprintln(os.Stderr, "uninstall:", out)
		os.Exit(1)
	}
	fmt.Println("removed scheduled task", taskName, "(files in", nogtDir, "are kept)")
	// Hooks with nothing to read them would only cost every tool call, and once the program is
	// deleted, they'd fail on every one: they go too. Other hooks stay; a backup is kept.
	if err := installHooks(false); err != nil {
		fmt.Fprintln(os.Stderr, "removing nogt's Claude Code hooks failed:", err, "- run `nogt hook --uninstall`")
	}
}

// The original std files stay referenced after FreeConsole: if the GC finalized them it would
// close their handle numbers, which by then may have been reused by the Go runtime itself, and
// the runtime fails with "waitforsingleobject wait_failed; errno=6".
//
//lint:ignore U1000 never read on purpose: holding the references is the point
var keepStd []*os.File

// serviceMain is what the scheduled task runs. It hides its console and supervises the real
// server, a child started with no console at all (so no console-handle surprises there), and
// restarts it whenever it exits. Everything is logged to ~/.nogt/nogt.log.
func serviceMain(args []string) {
	keepStd = []*os.File{os.Stdin, os.Stdout, os.Stderr}
	_, _, _ = freeConsole.Call() // fails only when there's no console, which is what we want anyway
	logPath := filepath.Join(nogtDir, "nogt.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(1)
	}
	keepLogTrimmed(logPath)
	self, err := selfPath()
	if err != nil {
		fmt.Fprintf(logf, "%s service: can't find this program: %v\n", time.Now().Format("2006-01-02 15:04:05"), err)
		os.Exit(1)
	}
	say := func(format string, a ...any) {
		fmt.Fprintf(logf, "%s service: %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
	}
	say("starting %s (pid %d)", version, os.Getpid())
	_ = os.Remove(self + ".old")             // left by an earlier install over a running copy; still running only if that copy is
	cleanAside(self)                         // builds set aside by earlier updates, if no build is on trial
	trial := &probation{bin: self, say: say} // a new build is kept only once it proves healthy (upgrade.go)
	for {
		cmd := exec.Command(self, append([]string{"serve", "--join"}, args...)...)
		cmd.Env = append(os.Environ(), "NOGT_SUPERVISED=1") // this service restarts it, so it may update itself
		cmd.Stdout, cmd.Stderr = logf, logf
		hideWindow(cmd)
		t0 := time.Now()
		if err := cmd.Start(); err != nil {
			say("start failed: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}
		say("server pid %d", cmd.Process.Pid)
		_ = os.Remove(healthNote(cmd.Process.Pid)) // a note left under a reused pid isn't this server's
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		tick := time.NewTicker(10 * time.Second)
		failed := false
	wait:
		for {
			select {
			case err := <-done:
				say("server exited after %v: %v", time.Since(t0).Round(time.Second), err)
				failed = failedExit(err)
				break wait
			case <-tick.C:
				if trial.check(cmd.Process.Pid, t0, time.Since(t0)) {
					say("server not healthy after %v: stopping it", unhealthyAfter)
					_ = cmd.Process.Kill() // done reports the end
					<-done
					failed = true
					break wait
				}
			}
		}
		tick.Stop()
		trial.ended(cmd.Process.Pid, t0, failed)
		time.Sleep(5 * time.Second)
	}
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	// A running .exe can't be deleted but can be renamed: move any old copy aside first.
	if _, err := os.Stat(dst); err == nil {
		old := dst + ".old"
		_ = os.Remove(old) // may still be running from an earlier update; renameRetry then reports it
		if err := renameRetry(dst, old); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("%s is in use and can't be moved aside: %v", dst, err)
		}
	}
	if err := renameRetry(tmp, dst); err != nil {
		return fmt.Errorf("%v (antivirus may still be scanning it: wait a moment and run install again)", err)
	}
	return nil
}
