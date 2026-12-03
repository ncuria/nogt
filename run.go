//go:build !windows

package main

// `nogt run`: keep one `nogt serve` running. Restart it if it exits, stops answering, or the LAN
// address changes; with --acme-home, renew the certificate every 12 h and restart on change.
//
// Start it from a terminal (on macOS: Terminal.app) rather than launchd/ssh, so the driver uses
// the terminal's existing automation permission; a new permission dialog can't be answered from
// a phone while the machine is locked.

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// heldRunLock keeps nogt run's pidfile lock (and so its open file) for the life of the process.
var (
	heldRunLock  func()
	heldLockFile *os.File // the same lock's file, to pass across a re-exec
)

// runLockFD names the descriptor of the pidfile lock a re-executed nogt run takes over.
const runLockFD = "NOGT_RUN_LOCK_FD"

// reExec replaces this process with bin, handing it the pidfile lock: the descriptor is kept open
// across the exec (it's normally closed there) and its number passed in the environment.
func reExec(bin string) error {
	env := os.Environ()
	if heldLockFile != nil {
		fd := heldLockFile.Fd()
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0); errno != 0 {
			return errno
		}
		env = append(env, runLockFD+"="+strconv.Itoa(int(fd)))
		defer syscall.CloseOnExec(int(fd)) // only reached if the exec failed: closed on exec again
	}
	return syscall.Exec(bin, os.Args, env)
}

func runMain(args []string) {
	var acmeHome string
	f := parseServeFlags("run", args, func(set *flag.FlagSet) {
		set.StringVar(&acmeHome, "acme-home", "", "acme.sh home dir; renews the cert in --tls-dir")
	})
	serveArgs := withoutFlag(args, "acme-home") // everything else is passed through to `nogt serve`
	logPath := filepath.Join(nogtDir, "web.log")
	if err := os.MkdirAll(nogtDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	keepLogTrimmed(logPath)
	pidname := fmt.Sprintf("nogt-run-%d.pid", f.port)
	if f.join && !f.portSet {
		pidname = "nogt-run-join.pid" // a machine that only joins has no port of its own
	}
	// One nogt run per port: a lock on the pidfile, which the system releases however this process
	// ends, so a crash or a reboot never leaves a stale "already running". The pid inside is for people.
	pidfile := filepath.Join(nogtDir, pidname)
	if fd, ok := os.LookupEnv(runLockFD); ok {
		// This process is nogt run re-executed as a newer build: it carries on with the lock the
		// previous one held (passed across the exec), so no second nogt run can start in between.
		os.Unsetenv(runLockFD)
		n, err := strconv.Atoi(fd)
		var st syscall.Stat_t
		if err != nil || n <= 2 || syscall.Fstat(n, &st) != nil { // never stdin/out/err, and it must be open
			fmt.Fprintln(os.Stderr, "nogt run: a bad", runLockFD, "value:", fd)
			os.Exit(1)
		}
		syscall.CloseOnExec(n) // held by this process alone again: not by the servers it starts
		heldLockFile = os.NewFile(uintptr(n), pidfile)
	} else if heldLockFile, err = openLocked(pidfile, false); err != nil {
		if errors.Is(err, errLocked) {
			b, _ := os.ReadFile(pidfile)
			fmt.Fprintf(os.Stderr, "nogt run (%s) already running (pid %s)\n", pidname, strings.TrimSpace(string(b)))
		} else {
			fmt.Fprintln(os.Stderr, "can't lock", pidfile, err)
		}
		os.Exit(1)
	}
	heldRunLock = func() { heldLockFile.Close() }
	_ = os.WriteFile(pidfile, []byte(strconv.Itoa(os.Getpid())), 0o600) // informational only
	say := func(format string, a ...any) {
		tag := strconv.Itoa(f.port)
		if f.join && !f.portSet {
			tag = "join"
		}
		fmt.Fprintf(logFile, "%s run[%s]: %s\n", time.Now().Format("2006-01-02 15:04:05"), tag, fmt.Sprintf(format, a...))
	}

	self, err := selfPath() // the real file, if it's reached through a link: that's what updates replace
	if err != nil {
		say("can't find this program: %v", err)
		os.Exit(1)
	}
	var running atomic.Pointer[os.Process] // the current server while it runs, for the signal handler
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		if p := running.Load(); p != nil {
			_ = p.Signal(syscall.SIGTERM) // it may have exited already
		}
		say("stopped")
		heldRunLock() // the system would release it anyway; this says where it ends
		os.Exit(0)
	}()

	d, err := NewDriver(f.driver)
	if err != nil {
		say("driver: %v", err)
		os.Exit(1)
	}
	// lanIP: the address to serve on. A moment when the driver can't tell keeps the last one
	// rather than falling back to 127.0.0.1, which would take the hub off the network.
	ip := ""
	lanIP := func() string {
		if f.host != "" {
			return f.host
		}
		if h := driverHost(d); h.LanIP != "" {
			return h.LanIP
		}
		return cmp.Or(ip, "127.0.0.1")
	}
	const scheme = "http" // /healthz answers on the plain side of the port, so the check needs no certificate
	certStamp := func() time.Time {
		if f.tlsDir == "" {
			return time.Time{}
		}
		st, err := os.Stat(filepath.Join(f.tlsDir, "fullchain.cer"))
		if err != nil {
			return time.Time{}
		}
		return st.ModTime()
	}
	binStamp := func() time.Time {
		st, err := os.Stat(self)
		if err != nil {
			return time.Time{}
		}
		return st.ModTime()
	}
	ownStamp := binStamp()                          // the build this supervisor itself runs
	probe := &http.Client{Timeout: 5 * time.Second} // plain HTTP to /healthz: no certificate involved
	nextRenew := time.Now().Add(12 * time.Hour)
	renewing := make(chan struct{}, 1) // one acme.sh run at a time, on the side
	trial := &probation{bin: self, say: say}
	cleanAside(self) // builds set aside by earlier updates, if no build is on trial

	say("starting (pid %d, %s %s)", os.Getpid(), "nogt", version)
	for {
		// A machine that only joins dials out: no listener to bind or health-check, no LAN address to follow.
		joinOnly := f.join && !f.portSet
		cargs := append([]string{"serve"}, serveArgs...)
		if !joinOnly {
			ip = lanIP()
			cargs = append([]string{"serve", "--host", ip}, serveArgs...)
		}
		stamp, childStamp := certStamp(), binStamp()
		child := exec.Command(self, cargs...)
		child.Env = append(os.Environ(), "NOGT_SUPERVISED=1") // this process restarts it, so it may update itself
		child.Stdout, child.Stderr = logFile, logFile
		if err := child.Start(); err != nil {
			say("start failed: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}
		t0, pid := time.Now(), child.Process.Pid
		_ = os.Remove(healthNote(pid)) // a note left under a reused pid isn't this server's
		running.Store(child.Process)
		done := make(chan error, 1)
		go func() { done <- child.Wait() }()
		if joinOnly {
			say("server pid %d (joined to a hub)", child.Process.Pid)
		} else {
			say("server pid %d on %s://%s:%d", child.Process.Pid, scheme, ip, f.port)
		}

		// exited: Wait's result is in (never read ProcessState while Wait may be setting it).
		// failed: the way it ended counts against its build, if that build is on trial.
		reason, exited, failed, reexec := "", false, false, false
		var waitErr error
		fails := 0
		ticker := time.NewTicker(10 * time.Second)
	watch:
		for {
			select {
			case waitErr = <-done:
				reason, exited, failed = fmt.Sprintf("exited (%v)", waitErr), true, failedExit(waitErr)
				break watch
			case <-ticker.C:
				if !binStamp().Equal(childStamp) {
					reason = "a new build was installed"
					break watch
				}
				if trial.check(pid, t0, time.Since(t0)) {
					reason, failed = fmt.Sprintf("not healthy after %v", unhealthyAfter), true
					break watch
				}
				// Once the build on disk is proven (by this supervisor or another), a supervisor still
				// running an older one becomes it too; not before, so a broken build can't take the
				// supervisor down with it.
				if !trial.onTrial() && !binStamp().Equal(ownStamp) {
					reason, reexec = "the installed build is proven", true
					break watch
				}
				if !certStamp().Equal(stamp) {
					reason = "certificate renewed"
					break watch
				}
				if acmeHome != "" && time.Now().After(nextRenew) {
					select {
					case renewing <- struct{}{}:
						nextRenew = time.Now().Add(12 * time.Hour)
						go func() {
							defer func() { <-renewing }()
							c := exec.Command(acmeScript(acmeHome), "--home", acmeHome, "--cron")
							c.Stdout, c.Stderr = logFile, logFile
							if err := c.Run(); err != nil {
								say("certificate renewal (acme.sh --cron) failed: %v", err)
							}
						}()
					default: // the last run is still going
					}
				}
				if joinOnly {
					continue // the machine reconnects to its hub by itself; nothing to probe here
				}
				if now := lanIP(); now != ip {
					reason = "LAN address changed " + ip + " -> " + now
					break watch
				}
				resp, err := probe.Get(fmt.Sprintf("%s://%s/healthz", scheme, net.JoinHostPort(ip, strconv.Itoa(f.port))))
				if err == nil {
					_ = resp.Body.Close() // only the status matters
					if resp.StatusCode != 200 {
						err = errors.New(resp.Status)
					}
				}
				if err == nil {
					fails = 0
				} else {
					fails++
					say("health check failed (%v), %d/3", err, fails)
					if fails >= 3 {
						reason, failed = "unresponsive", true // a hung build is as broken as one that crashes
						break watch
					}
				}
			}
		}
		ticker.Stop()
		if !exited {
			_ = child.Process.Signal(syscall.SIGTERM) // fails only if it has just exited, which done reports
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = child.Process.Kill() // same
				<-done
			}
		}
		running.Store(nil) // its pid may be reused from here on
		if trial.ended(pid, t0, failed) {
			reason += "; rolled back to the previous build"
		}
		if reexec {
			say("server stopped: %s; this supervisor now becomes it", reason)
			if err := reExec(self); err != nil {
				say("re-exec failed: %v; carrying on with this version", err)
				ownStamp = binStamp() // or every check would try again
			}
		}
		say("server down: %s; restarting in 2s", reason)
		time.Sleep(2 * time.Second)
	}
}

// acmeScript finds acme.sh: in its home (a standard install keeps it in ~/.acme.sh), then next to
// the home in a src folder (acme.sh run in place from a checkout), then on PATH.
func acmeScript(home string) string {
	for _, p := range []string{filepath.Join(home, "acme.sh"), filepath.Join(home, "..", "src", "acme.sh")} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("acme.sh"); err == nil {
		return p
	}
	return filepath.Join(home, "acme.sh") // fails with a clear "not found" in the log
}
