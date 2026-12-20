// Package driver runs nogt's terminal drivers and speaks their contract (docs/design.md, §3). A
// driver is a separate program, nogt-driver-<name>, speaking JSON. The persistent `serve` mode is
// preferred (one long-lived process, JSON lines); a driver that dies or hangs is restarted, and a
// read falls back to one process per call.
package driver

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Contract is the version of the driver contract this package speaks. A driver reporting any other
// version is refused rather than half-understood.
const Contract = 1

// Error means the driver ran and refused (bad id, unsupported key): not a transport problem.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

// Capabilities is a driver's answer to `capabilities`.
type Capabilities struct {
	Driver         string   `json:"driver"`
	Version        int      `json:"version"`
	Keys           []string `json:"keys"`
	SubmitOptional bool     `json:"submit_optional"`
	WorksLocked    bool     `json:"works_locked"`
	StealsFocus    bool     `json:"steals_focus"`
	Serve          bool     `json:"serve"`
	KeysAddReturn  bool     `json:"keys_add_return"`
	Seq            bool     `json:"seq,omitempty"` // `seq <id> <key>...`: Up, Down and Right presses in one send, then the Return it adds
}

// Session is one entry of the driver's `list` answer.
type Session struct {
	ID         string `json:"id"` // the driver's own: a tty, a pid, a pane
	Pid        int    `json:"pid"`
	Cwd        string `json:"cwd"`
	Title      string `json:"title"`
	LastOutput int64  `json:"last_output"`
	LastInput  int64  `json:"last_input"`
	Tail       string `json:"tail"`            // with list --tail: the screen's last lines
	Agent      string `json:"agent,omitempty"` // "claude" or "codex"; a driver that doesn't say runs Claude
}

// Options are what the driver runner needs from its host program.
type Options struct {
	Prepare func(*exec.Cmd)               // adjusts each driver process before it starts (Windows: no console window)
	Logf    func(format string, a ...any) // the driver's own error output, and fallbacks
}

type Driver struct {
	Name, Path string
	Caps       Capabilities
	Timeout    time.Duration // per call; zero means 20 s (tests shorten it)

	argv []string // how to start it: [path] or [powershell.exe ... -File path]
	opts Options

	mu    sync.Mutex
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
	done  chan struct{} // closed when this serve process is dropped, so its reader goroutine ends
	seq   int
	shut  bool // Close was called: no serve process is started again

	// While the terminal app doesn't answer (a read timed out), reads aren't sent at all until
	// quietUntil, a wait that doubles from minQuiet to maxQuiet: a hung app gains nothing from a
	// queue of requests, and each new one would only wait out its own timeout. See Call.
	qmu         sync.Mutex
	quietUntil  time.Time
	quietFor    time.Duration
	stuckSince  time.Time
	lastSlowLog time.Time
}

const (
	minQuiet  = 30 * time.Second
	maxQuiet  = 5 * time.Minute
	slowAfter = 2 * time.Second // a call that took longer is logged (at most once a minute)
)

// errNotAnswering: reads are paused while the terminal app doesn't answer.
var errNotAnswering = errors.New("the terminal app isn’t answering; nogt asks again now and then")

// None is the driver of a hub-only machine: no sessions of its own.
func None() *Driver { return &Driver{Name: "none", Caps: Capabilities{Driver: "none"}} }

// Open starts using the driver at path: it asks for its capabilities and checks the contract version.
func Open(name, path string, o Options) (*Driver, error) {
	d := &Driver{Name: name, Path: path, argv: argv(path), opts: o}
	raw, err := d.Exec(nil, 10*time.Second, "capabilities")
	if err != nil {
		return nil, fmt.Errorf("driver %s: %w", name, err)
	}
	if err := json.Unmarshal(raw, &d.Caps); err != nil {
		return nil, fmt.Errorf("driver %s capabilities: %w", name, err)
	}
	if d.Caps.Version != Contract {
		return nil, fmt.Errorf("driver %s speaks contract version %d; this nogt speaks %d", name, d.Caps.Version, Contract)
	}
	return d, nil
}

// Close stops the driver's serve process, if one is running, and keeps a call that comes after
// (a refresher still finishing its last round) from starting another.
func (d *Driver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shut = true
	d.killServe()
}

func (d *Driver) logf(format string, a ...any) {
	if d.opts.Logf != nil {
		d.opts.Logf(format, a...)
	}
}

func (d *Driver) prepare(cmd *exec.Cmd) {
	if d.opts.Prepare != nil {
		d.opts.Prepare(cmd)
	}
}

func argv(path string) []string {
	if strings.EqualFold(filepath.Ext(path), ".ps1") {
		// Windows PowerShell 5.1 ships with every Windows. Bypass applies to this process only.
		return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path}
	}
	return []string{path}
}

var osaNoise = regexp.MustCompile(`\s*\(-?\d+\)$`)

// cleanErr strips osascript's wrapping ("...execution error: Error: Error: msg (-2700)").
func cleanErr(stderr string) string {
	msg := strings.TrimSpace(stderr)
	if i := strings.LastIndex(msg, "execution error: "); i >= 0 {
		msg = msg[i+len("execution error: "):]
	}
	for strings.HasPrefix(msg, "Error: ") {
		msg = strings.TrimPrefix(msg, "Error: ")
	}
	msg = osaNoise.ReplaceAllString(msg, "")
	if msg == "" {
		msg = "driver failed"
	}
	return msg
}

// Exec runs the driver once.
func (d *Driver) Exec(stdin *string, timeout time.Duration, args ...string) (json.RawMessage, error) {
	if d.Name == "none" {
		return nil, &Error{"this machine is hub-only (no terminal driver)"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.argv[0], append(d.argv[1:], args...)...)
	d.prepare(cmd)
	if stdin != nil {
		cmd.Stdin = strings.NewReader(*stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("driver timed out")
		}
		msg := cleanErr(errb.String())
		if msg == "driver failed" { // it said nothing: say how it ended
			msg = "driver failed: " + err.Error()
		}
		return nil, &Error{msg}
	}
	return json.RawMessage(bytes.TrimSpace(out.Bytes())), nil
}

func (d *Driver) startServe() error {
	cmd := exec.Command(d.argv[0], append(d.argv[1:], "serve")...)
	d.prepare(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	errs, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	lines, done := make(chan string, 4), make(chan struct{})
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(out, 1<<20)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				select {
				case lines <- line:
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { // the driver's own error output, which would otherwise be lost
		sc := bufio.NewScanner(errs)
		for sc.Scan() {
			if t := strings.TrimSpace(sc.Text()); t != "" {
				d.logf("driver: %.300s", t)
			}
		}
	}()
	// Wait runs alongside the readers; it can cut off the last output of a driver that is dying,
	// which is fine: a driver that dies is restarted anyway.
	go cmd.Wait()
	d.cmd, d.stdin, d.lines, d.done = cmd, in, lines, done
	return nil
}

func (d *Driver) killServe() {
	if d.cmd != nil && d.cmd.Process != nil {
		d.cmd.Process.Kill()
	}
	if d.done != nil {
		close(d.done)
	}
	d.cmd, d.stdin, d.lines, d.done = nil, nil, nil, nil
}

type serveResp struct {
	ID     int             `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

func (d *Driver) serveCall(stdin *string, timeout time.Duration, args []string) (json.RawMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil {
		if d.shut {
			return nil, &Error{"driver closed"}
		}
		if err := d.startServe(); err != nil {
			return nil, err
		}
	}
	d.seq++
	req := map[string]any{"id": d.seq, "cmd": args[0], "args": args[1:]}
	if stdin != nil {
		req["stdin"] = *stdin
	}
	b, _ := json.Marshal(req)
	// The write gets the same deadline as the answer: a driver that stops reading would otherwise
	// block a large send here forever, holding d.mu and stalling every other call.
	deadline := time.After(timeout)
	wrote := make(chan error, 1)
	go func(w io.Writer) { _, err := w.Write(append(b, '\n')); wrote <- err }(d.stdin)
	select {
	case err := <-wrote:
		if err != nil {
			d.killServe()
			return nil, err
		}
	case <-deadline:
		d.killServe() // the driver exits, its end of the pipe closes, and the stuck write fails with EPIPE
		return nil, errors.New("driver did not take the request")
	}
	select {
	case line, ok := <-d.lines:
		if !ok {
			d.killServe()
			return nil, errors.New("driver exited")
		}
		var r serveResp
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.ID != d.seq {
			d.killServe()
			return nil, errors.New("driver answered out of order")
		}
		if !r.OK {
			return nil, &Error{r.Error}
		}
		return r.Result, nil
	case <-deadline:
		d.killServe() // unknown state: start a fresh one next time
		return nil, errors.New("driver did not answer")
	}
}

// readOnly: the driver commands that only look, and so may be tried a second time.
var readOnly = map[string]bool{"capabilities": true, "list": true, "read": true, "host": true}

// Call prefers serve mode. A read falls back to a one-shot process on transport problems. While
// the terminal app doesn't answer, reads wait (see quietUntil); anything else is still tried,
// since a person asked for it.
func (d *Driver) Call(stdin *string, args ...string) (json.RawMessage, error) {
	if d.Name == "none" {
		if len(args) > 0 && args[0] == "list" {
			return json.RawMessage("[]"), nil
		}
		return nil, &Error{"this machine is hub-only (no terminal driver)"}
	}
	read := len(args) > 0 && readOnly[args[0]]
	if read && d.quiet() {
		return nil, errNotAnswering
	}
	t0 := time.Now()
	raw, err := d.call(stdin, args)
	if read {
		d.noteAnswer(err, time.Since(t0))
	}
	if took := time.Since(t0); err == nil && took > slowAfter {
		d.qmu.Lock()
		if time.Since(d.lastSlowLog) > time.Minute {
			d.lastSlowLog = time.Now()
			d.logf("driver: %s took %.1f s", args[0], took.Seconds())
		}
		d.qmu.Unlock()
	}
	return raw, err
}

// quiet: reads are paused, the terminal app having stopped answering.
func (d *Driver) quiet() bool {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	return time.Now().Before(d.quietUntil)
}

// noteAnswer: a read that timed out starts or lengthens the pause; one that answered ends it.
func (d *Driver) noteAnswer(err error, took time.Duration) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if err == nil || !timedOut(err) {
		if !d.stuckSince.IsZero() {
			d.logf("driver: answering again, after %s without", time.Since(d.stuckSince).Round(time.Second))
		}
		d.stuckSince, d.quietFor, d.quietUntil = time.Time{}, 0, time.Time{}
		return
	}
	if d.stuckSince.IsZero() {
		d.stuckSince = time.Now().Add(-took)
	}
	d.quietFor = min(max(2*d.quietFor, minQuiet), maxQuiet)
	d.quietUntil = time.Now().Add(d.quietFor)
	d.logf("driver: no answer in %.0f s; asking again in %s", took.Seconds(), d.quietFor)
}

// timedOut: the driver (and so, most likely, the terminal app behind it) gave no answer in time.
func timedOut(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "timed out") || strings.Contains(msg, "did not answer") || strings.Contains(msg, "did not take")
}

func (d *Driver) call(stdin *string, args []string) (json.RawMessage, error) {
	timeout := cmp.Or(d.Timeout, 20*time.Second)
	if d.Caps.Serve {
		raw, err := d.serveCall(stdin, timeout, args)
		var de *Error
		if err == nil || errors.As(err, &de) {
			return raw, err
		}
		// Only reads are tried again. Anything else may have happened already (a driver that
		// timed out may still have typed the input) and a second try would do it twice; the
		// person sees the error and decides.
		if len(args) == 0 || !readOnly[args[0]] {
			return nil, fmt.Errorf("the driver didn’t confirm the input (%v); check the screen before sending again", err)
		}
		d.logf("driver serve mode failed (%v); one-shot fallback", err)
	}
	return d.Exec(stdin, timeout, args...)
}

// CheckServe asks a serve process for the driver's capabilities, with no fallback, then stops
// it: for nogt doctor, to show that serve mode itself works.
func (d *Driver) CheckServe(timeout time.Duration) (json.RawMessage, error) {
	raw, err := d.serveCall(nil, timeout, []string{"capabilities"})
	d.Close()
	return raw, err
}

// Optional runs a command the driver may not implement; nil on any failure.
func (d *Driver) Optional(args ...string) json.RawMessage {
	if d.Name == "none" {
		return nil
	}
	raw, err := d.Exec(nil, 5*time.Second, args...)
	if err != nil {
		return nil
	}
	return raw
}
