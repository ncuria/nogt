package main

// A machine's side of the fleet: joining a hub and doing what it asks (see fleet.go).
//
// One long-poll to the hub is always open. Commands run as they arrive: reads in parallel (up to
// four at a time), writes to one session in the order they came, updates on their own. Each
// answer goes back on its own short request as soon as it's ready, and the machine reports its
// sessions whenever its list changes, so the hub hears about a "needs you" at once instead of
// at the next poll.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

// syncFailure: what a failed sync says about this build. The network, a proxy saying the hub is
// down (502-504), or the hub no longer knowing this machine (401: removed, or its code expired)
// isn't the build's fault: "unreachable". Anything else that reached the hub and failed may be:
// "failing". The latest attempt decides.
func syncFailure(err error, status int) string {
	if unreachable(err) || status == http.StatusUnauthorized ||
		status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
		return stateUnreachable
	}
	return stateFailing
}

// unreachable: err means the hub couldn't be reached at all: no connection could be made, or its
// name couldn't be looked up. Anything after that (a TLS check, an answer, a timeout waiting for
// one) may be this build's own fault.
func unreachable(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial")
}

// joinConfig is how this machine reaches its hub. Only `nogt join`, run on this machine, writes it:
// nothing the hub sends can change which hub a machine trusts.
type joinConfig struct {
	Hub   string `json:"hub"`
	Token string `json:"token"`
	Pin   string `json:"pin,omitempty"` // the hub's key fingerprint; empty when its certificate is verified normally
}

func saveJoin(c joinConfig) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(joinFile(), b)
}

func loadJoin() (joinConfig, error) {
	var c joinConfig
	b, err := os.ReadFile(joinFile())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.Hub == "" || c.Token == "" {
		return c, errors.New("join.json needs hub and token")
	}
	return c, nil
}

// Defaults for the two waits in a machine's connection loop. They're Server settings (tests
// shorten them per server), never package variables a test would have to change and restore.
const (
	defaultJoinBackoff    = 2 * time.Second  // the first reconnect delay, doubling to 30 s
	defaultSupersededWait = 15 * time.Second // a copy whose poll was taken over waits this, plus up to as much again
)

// joinedAllowed: the requests a hub may make of a machine.
var joinedAllowed = map[string]bool{"/api/tail": true, "/api/send": true, "/api/keys": true, "/api/self-update": true,
	"/api/changes": true, "/api/diff": true, "/api/files": true, "/api/file": true, "/api/dir": true, "/api/answer": true}

// vouched: a request its hub sent this machine, with the hub's word that there was a step-up
// (see repo in web.go). Only a request from the hub carries that weight: on the machine's own
// page, its own step-up applies.
func vouched(r *http.Request) bool {
	return r.Context().Value(inProcessKey{}) != nil && r.URL.Query().Get("vouch") == "1"
}

type joiner struct {
	sv  *Server
	cfg joinConfig

	joinBackoff, supersededWait time.Duration // from the Server, or the defaults

	long, short *http.Client // the long-poll, and everything else

	duplicateAt atomic.Int64 // when this copy last read that its poll was taken over (unix nanoseconds)

	reads chan struct{} // up to 4 reads at once
	excl  sync.RWMutex  // updates run alone
	wmu   sync.Mutex
	wq    map[string]chan func() // per-session queues for writes
}

// post sends one JSON request to the hub and returns the answer's body.
func (j *joiner) post(ctx context.Context, path string, body any, long bool) ([]byte, int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(j.cfg.Hub, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+j.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	c := j.short
	if long {
		c = j.long
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return data, resp.StatusCode, err
}

func (j *joiner) syncBody(hold bool) fleet.SyncRequest {
	sessions, err := j.sv.s.localCached()
	driverErr, msg := "", ""
	if err != nil {
		driverErr = err.Error()
		msg = "join: this machine's list failed: " + driverErr
	}
	logOnce("join-list", msg)
	dup := time.Since(time.Unix(0, j.duplicateAt.Load())) < 2*time.Minute // reported for a while, so the hub can say so
	return fleet.SyncRequest{Proto: fleet.Proto, Hold: hold, Version: j.sv.s.version, OS: runtime.GOOS, Arch: runtime.GOARCH,
		UpdateErr: lastUpdateError(), Caps: j.sv.s.driver.Caps, Sessions: sessions, Duplicate: dup, Supervised: supervised(), DriverErr: driverErr}
}

// runJoin keeps this machine joined to its hub until ctx ends.
func (sv *Server) runJoin(ctx context.Context, cfg joinConfig) {
	j := &joiner{sv: sv, cfg: cfg, long: machineClient(cfg.Pin, 60*time.Second), short: machineClient(cfg.Pin, 15*time.Second),
		reads: make(chan struct{}, 4), wq: map[string]chan func(){},
		joinBackoff: cmp.Or(sv.joinBackoff, defaultJoinBackoff), supersededWait: cmp.Or(sv.supersededWait, defaultSupersededWait)}
	go j.reportChanges(ctx)
	// The watcher holds join.lock (nogt join's "already running here"): when this ends, so has it.
	wctx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { sv.watchJoinFile(wctx, cfg); close(watched) }()
	j.poll(ctx)
	stop()
	<-watched
}

// restart ends this process for its supervisor to start again (nogt run, or the Windows
// background task); only called when supervised.
func (sv *Server) restart() {
	if sv.onRestart != nil {
		sv.onRestart()
		return
	}
	os.Exit(0)
}

// A joined nogt that's running says so in joinRunningFile, under a lock that ends with the
// process, so that `nogt join` on a machine already set up hands over the new code rather than
// starting a second copy.
func joinLockFile() string    { return filepath.Join(nogtDir, "join.lock") }
func joinRunningFile() string { return filepath.Join(nogtDir, "join-running.json") }

type joinRunning struct {
	Pid        int  `json:"pid"`
	Supervised bool `json:"supervised"` // nogt run, or the Windows background task: it restarts nogt when it exits
}

// joinRunningHere: the joined nogt already running on this machine, if any.
func joinRunningHere() (joinRunning, bool) {
	unlock, err := tryLockFile(joinLockFile())
	if err == nil {
		unlock()
		return joinRunning{}, false
	}
	var r joinRunning
	if !errors.Is(err, errLocked) {
		return r, false
	}
	b, _ := os.ReadFile(joinRunningFile())
	_ = json.Unmarshal(b, &r)
	return r, true
}

// watchJoinFile: when `nogt join` saves a new code (the hub replaced this machine's), a
// supervised nogt exits so its supervisor starts it again with the new code; one started by hand
// says to restart it. It also holds the lock that tells nogt join this copy is running.
func (sv *Server) watchJoinFile(ctx context.Context, cfg joinConfig) {
	// The lock is tried again on every tick until it's held: someone checking it (nogt join, at
	// the moment this starts) holds it for an instant, and a second copy never gets it.
	var lock *os.File
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	hold := func() {
		if lock != nil {
			return
		}
		f, err := openLocked(joinLockFile(), false)
		if err != nil {
			return
		}
		b, _ := json.Marshal(joinRunning{Pid: os.Getpid(), Supervised: supervised()})
		if err := writeFileAtomic(joinRunningFile(), b); err != nil {
			f.Close() // without its record, holding it would say nothing true: try again next time
			return
		}
		lock = f
	}
	hold()
	t := time.NewTicker(cmp.Or(sv.joinWatchEvery, 3*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hold()
		now, err := loadJoin()
		if err != nil || now == cfg {
			continue
		}
		if !supervised() {
			logOnce("join-file", "join: "+joinFile()+" has a new join code: restart nogt to use it")
			continue
		}
		logf("join: %s has a new join code (nogt join); restarting to use it", joinFile())
		sv.restart()
		return
	}
}

// poll holds the long-poll open, round after round, and starts each command it brings.
func (j *joiner) poll(ctx context.Context) {
	backoff, fails, warned := j.joinBackoff, 0, false
	sleep := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	for ctx.Err() == nil {
		data, status, err := j.post(ctx, fleet.SyncPath, j.syncBody(true), true)
		if ctx.Err() != nil {
			return
		}
		if err != nil || status != 200 {
			fails++
			why := fmt.Sprint(err)
			if err == nil {
				why = fmt.Sprintf("%d %s", status, strings.TrimSpace(string(data)))
			}
			if err != nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || connReset(err)) {
				logf("join: the hub connection dropped (hub restarting?); reconnecting")
				if !sleep(time.Second) {
					return
				}
				continue
			}
			serverHealth.note(syncFailure(err, status))
			if status == http.StatusUnauthorized { // removed, or its code expired: only a new code helps
				logOnce("join-poll", fmt.Sprintf("join: %s: the hub doesn't accept this machine's join code (the machine was removed, or the code expired or was mistyped); join it again with a new code (nogt join). Checking again every 10 minutes.", j.cfg.Hub))
				if !sleep(10 * time.Minute) {
					return
				}
				continue
			}
			logOnce("join-poll", fmt.Sprintf("join: %s: %s (retrying, with growing waits up to 30s)", j.cfg.Hub, why))
			if !sleep(backoff) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if fails > 0 {
			logf("join: connected to %s", j.cfg.Hub)
			logOnce("join-poll", "")
		}
		backoff, fails = j.joinBackoff, 0
		var out fleet.SyncAnswer
		if err := json.Unmarshal(data, &out); err != nil || out.Proto != fleet.Proto {
			serverHealth.note(stateFailing)
			logf("join: the hub at %s runs an incompatible nogt; retrying in 30s", j.cfg.Hub)
			if !sleep(30 * time.Second) {
				return
			}
			continue
		}
		serverHealth.note(stateHealthy) // through to the hub, and speaking its protocol: this build works
		if out.Superseded {
			// Another poll with this join code took over from ours, and we're alive to read that:
			// a second copy of nogt is running with the same code. Back off rather than take turns
			// with it as fast as the network allows.
			j.duplicateAt.Store(time.Now().UnixNano())
			if !warned {
				logf("join: another nogt is connected to %s with this machine's join code; only one copy should run", j.cfg.Hub)
				warned = true
			}
			if !sleep(j.supersededWait + time.Duration(rand.Int64N(int64(j.supersededWait)))) {
				return
			}
			continue
		}
		if out.Active {
			j.sv.s.touch() // someone is watching on the hub: keep screens fresh here too
		}
		for _, c := range out.Commands {
			j.start(ctx, c)
		}
	}
}

// start runs one command in the right lane, then sends its answer to the hub.
func (j *joiner) start(ctx context.Context, c fleet.Cmd) {
	path, _, _ := strings.Cut(c.Path, "?")
	// The hub's wait, on this machine's clock. It starts when the command arrives, so a command
	// can still start up to one network trip after the hub gave up; that small overlap is accepted.
	deadline := time.Now().Add(time.Duration(c.TTLms) * time.Millisecond)
	finish := func() {
		// A command that waited in a lane past the hub's wait has no one to answer to; running
		// it now would type input the person already saw fail.
		if time.Now().After(deadline) {
			body, _ := json.Marshal(map[string]string{"error": "too late: the hub stopped waiting, so this wasn’t run"})
			j.sendResult(ctx, fleet.Result{ID: c.ID, Status: 410, Body: body})
			return
		}
		res := j.sv.execLocal(ctx, c)
		j.sendResult(ctx, res)
	}
	switch path {
	case "/api/self-update":
		go func() { j.excl.Lock(); defer j.excl.Unlock(); finish() }()
	case "/api/send", "/api/keys":
		var b struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(c.Body, &b) // a bad body is the handler's to refuse
		if !j.inOrder(b.ID, func() { j.excl.RLock(); defer j.excl.RUnlock(); finish() }) {
			body, _ := json.Marshal(map[string]string{"error": "too many messages waiting for this session; try again in a moment"})
			go j.sendResult(ctx, fleet.Result{ID: c.ID, Status: 503, Body: body})
		}
	default:
		go func() {
			j.excl.RLock()
			defer j.excl.RUnlock()
			select {
			case j.reads <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-j.reads }()
			finish()
		}()
	}
}

// inOrder runs writes to one session one after another, in the order they arrived. It reports
// false, and runs nothing, when that session already has 64 waiting.
func (j *joiner) inOrder(session string, fn func()) bool {
	j.wmu.Lock()
	defer j.wmu.Unlock()
	q, ok := j.wq[session]
	if !ok {
		q = make(chan func(), 64)
		j.wq[session] = q
		go func() {
			for {
				select {
				case f := <-q:
					f()
				case <-time.After(30 * time.Second):
					j.wmu.Lock()
					if len(q) == 0 { // idle: retire this queue (inOrder makes a new one if needed)
						delete(j.wq, session)
						j.wmu.Unlock()
						return
					}
					j.wmu.Unlock()
				}
			}
		}()
	}
	select {
	case q <- fn:
		return true
	default:
		logf("join: too many writes waiting for %s; one refused", session)
		return false
	}
}

func (j *joiner) sendResult(ctx context.Context, res fleet.Result) {
	body := fleet.ResultsRequest{Proto: fleet.Proto, Results: []fleet.Result{res}}
	for i := 0; i < 3 && ctx.Err() == nil; i++ {
		_, status, err := j.post(ctx, fleet.ResultsPath, body, false)
		if err == nil && status == 200 {
			return
		}
		select { // a little longer each time, but never past the end of the connection
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(i+1) * 500 * time.Millisecond):
		}
	}
	logf("join: an answer couldn't be delivered to %s", j.cfg.Hub)
}

// reportChanges sends a report-only sync whenever this machine's sessions or their statuses
// change, so the hub (and its notifications) hear about it within about a second.
func (j *joiner) reportChanges(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-j.sv.s.localChanged:
		}
		if _, status, err := j.post(ctx, fleet.SyncPath, j.syncBody(false), false); err != nil || status != 200 {
			continue // the next long-poll carries the same news
		}
		select { // at most two reports a second
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// inProcessKey marks a request execLocal runs inside this process: a command from the hub, which
// arrived over the machine's own TLS connection.
type inProcessKey struct{}

func inProcess(r *http.Request) bool { v, _ := r.Context().Value(inProcessKey{}).(bool); return v }

// memWriter collects a handler's answer for execLocal.
type memWriter struct {
	h    http.Header
	code int
	buf  bytes.Buffer
}

func (m *memWriter) Header() http.Header { return m.h }
func (m *memWriter) WriteHeader(c int) {
	if m.code == 0 {
		m.code = c
	}
}
func (m *memWriter) Write(b []byte) (int, error) {
	if m.code == 0 {
		m.code = 200
	}
	return m.buf.Write(b)
}

// execLocal runs one hub command against this machine's own handler, as if it came from its UI.
func (sv *Server) execLocal(ctx context.Context, c fleet.Cmd) fleet.Result {
	path, _, _ := strings.Cut(c.Path, "?")
	if !joinedAllowed[path] || (c.Method != "GET" && c.Method != "POST") {
		b, _ := json.Marshal(map[string]string{"error": "not allowed on a machine: " + path})
		return fleet.Result{ID: c.ID, Status: 403, Body: b}
	}
	req, err := http.NewRequestWithContext(ctx, c.Method, c.Path, bytes.NewReader(c.Body))
	if err != nil {
		b, _ := json.Marshal(map[string]string{"error": err.Error()})
		return fleet.Result{ID: c.ID, Status: 400, Body: b}
	}
	req = req.WithContext(context.WithValue(ctx, inProcessKey{}, true))
	req.RemoteAddr = "hub"
	req.AddCookie(&http.Cookie{Name: "nogt", Value: sv.token})
	req.Header.Set("Content-Type", "application/json")
	w := &memWriter{h: http.Header{}}
	sv.ServeHTTP(w, req)
	if w.code == 0 {
		w.code = 200
	}
	body := w.buf.Bytes()
	if !json.Valid(body) { // a plain-text answer (from the mux, say) still has to travel as JSON
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(w.code)
		}
		body, _ = json.Marshal(map[string]string{"error": msg})
	}
	return fleet.Result{ID: c.ID, Status: w.code, Body: body}
}

// joinMain: `nogt join <hub-url> <join-code>` saves the config, then serves joined.
func joinMain(args []string) {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: nogt join <hub-url> <join-code> [serve flags]")
		os.Exit(2)
	}
	if !strings.HasPrefix(args[0], "https://") {
		fmt.Fprintln(os.Stderr, "the hub address must start with https:// (every hub has TLS for its machines)")
		os.Exit(2)
	}
	tok, pin, err := fleet.ParseJoinCode(args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := joinConfig{Hub: args[0], Token: tok, Pin: pin}
	switch ok, why := checkJoin(cfg, 10*time.Second); {
	case !ok:
		fmt.Fprintln(os.Stderr, why)
		os.Exit(1)
	case why != "":
		fmt.Fprintln(os.Stderr, why) // a warning: the join goes ahead
	}
	before, _ := loadJoin()
	if err := saveJoin(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// Already set up here: the nogt that's running takes the new code over; no second copy.
	if r, ok := joinRunningHere(); ok {
		if before == cfg {
			fmt.Printf("already joined to %s with this code: the nogt running here (pid %d) is using it\n", cfg.Hub, r.Pid)
			return
		}
		if r.Supervised {
			fmt.Printf("saved %s; the nogt already running here (pid %d) restarts with the new code in a few seconds\n", joinFile(), r.Pid)
		} else {
			fmt.Printf("saved %s; a nogt started by hand is running here (pid %d) with the old code: stop it and start it again\n", joinFile(), r.Pid)
		}
		return
	}
	fmt.Println("saved", joinFile(), "- joining", cfg.Hub)
	serveMain(append([]string{"--join"}, args[2:]...))
}

// checkJoin tries the join code once, before nogt join saves it: a report-only sync. A definite
// "no", one that retrying can't fix, refuses the join, so it shows up now rather than later in a
// log: the hub doesn't accept the code (401); the server's key isn't the one the code was made
// for (a typo in the pin part, or the wrong address); its certificate can't be verified for this
// address (a hub with a real certificate reached by its IP, say); nothing there speaks TLS (the
// wrong port); or it speaks another protocol
// (409: and a hub can't update a machine whose syncs it refuses). Anything else (no connection, a
// timeout, the hub down behind its proxy) doesn't: the join is saved, and the machine keeps
// trying, as it would offline. why says what happened, for people; it's empty when the hub
// accepted the code.
func checkJoin(cfg joinConfig, timeout time.Duration) (ok bool, why string) {
	body, _ := json.Marshal(fleet.SyncRequest{Proto: fleet.Proto, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH})
	req, err := http.NewRequest("POST", strings.TrimRight(cfg.Hub, "/")+fleet.SyncPath, bytes.NewReader(body))
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := machineClient(cfg.Pin, timeout).Do(req)
	var badCert *tls.CertificateVerificationError
	var notTLS tls.RecordHeaderError
	switch {
	case errors.Is(err, errPinMismatch):
		return false, "the server at " + cfg.Hub + " isn't the hub this join code was made for, or the code is mistyped: check both, or make a new code on the hub's Machines page"
	case errors.As(err, &badCert):
		return false, "the hub's certificate isn't valid for " + cfg.Hub + ": use the address in the join command exactly (its name, not its IP)"
	case errors.As(err, &notTLS) || (err != nil && strings.Contains(err.Error(), "server gave HTTP response to HTTPS client")):
		// The second is net/http's own wording when what answered is plain HTTP; it has no type.
		return false, "nothing at " + cfg.Hub + " speaks TLS: check the port in the join command"
	}
	if err != nil {
		return true, "couldn't reach the hub to check the join code (" + err.Error() + "); it will keep trying in the background"
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, ""
	case http.StatusUnauthorized:
		return false, "the hub doesn't accept this join code: check it, or make a new one on the hub's Machines page"
	case http.StatusConflict:
		return false, "this nogt (" + version + ") and the hub speak different versions of the protocol: download nogt again from the hub's Machines page, which serves the matching build"
	}
	return true, fmt.Sprintf("the hub answered %d when checking the join code; it will keep trying in the background", resp.StatusCode)
}

// machineMain: `nogt machine add <name>`, on the hub, prints the command that joins <name>.
func machineMain(args []string) {
	usage := func() {
		fmt.Fprintln(os.Stderr, "usage: nogt machine add <name> [--replace] | list | remove <name>   (on the hub)")
		os.Exit(2)
	}
	if len(args) == 0 {
		usage()
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	switch {
	case args[0] == "list" && len(args) == 1:
		m, err := readJoinTokens()
		if err != nil {
			fail(err)
		}
		names := slices.Sorted(maps.Keys(m))
		if len(names) == 0 {
			fmt.Println("no machines have joined this hub")
		}
		for _, n := range names {
			switch r := m[n]; {
			case r.Expires == 0:
				fmt.Println(n)
			case r.valid(time.Now()):
				fmt.Printf("%s (join code not used yet; it stops working in %v)\n", n, time.Until(time.Unix(r.Expires, 0)).Round(time.Minute))
			}
		}
	case args[0] == "remove" && len(args) == 2:
		if err := removeJoinToken(args[1]); err != nil {
			fail(err)
		}
		fmt.Printf("removed %s: it can't connect again until it's given a new join code\n", args[1])
	case args[0] == "add" && (len(args) == 2 || len(args) == 3 && args[2] == "--replace"):
		h, err := loadHubInfo()
		if err != nil {
			fail(fmt.Errorf("start the hub first (nogt serve or nogt run): it writes %s", hubFile()))
		}
		if err := nameFree(args[1], h.Machine); err != nil {
			fail(err)
		}
		// As on the Machines page: a new code cuts off a machine using its current one, so only if asked.
		m, err := readJoinTokens()
		if err != nil {
			fail(err)
		}
		prev, had := m[args[1]]
		if had && prev.Expires == 0 && len(args) == 2 {
			fail(fmt.Errorf("%s has already joined. A new code disconnects it until it joins again with the new code; to do that, run: nogt machine add %s --replace", args[1], args[1]))
		}
		rejoin := had && (prev.Expires == 0 || prev.Joined)
		tok, err := mintJoinToken(args[1])
		if err != nil {
			fail(err)
		}
		url := h.URL
		if url == "" { // behind a proxy that wasn't named with --name
			url = "https://HUB-ADDRESS"
			fmt.Println("(Replace HUB-ADDRESS with the https address your proxy serves this hub on; start the hub with --name to fill it in.)")
		}
		fmt.Printf("On %s, run:\n  nogt join %s %s\n", args[1], url, fleet.JoinCode(tok, h.Pin))
		if rejoin {
			fmt.Printf("%s is already set up, so that's all it needs: the nogt running there switches to the new code.\n", args[1])
		}
	default:
		usage()
	}
}

// ---- hub.json: how machines reach this hub ---------------------------------------------------

type hubInfo struct {
	Machine string `json:"machine"`
	URL     string `json:"url"`     // where machines join; empty behind a proxy started without --name
	Pin     string `json:"pin"`     // the hub key's fingerprint, when machines check it that way
	Browser string `json:"browser"` // the page's address, for nogt url
}

func saveHubInfo(h hubInfo) error {
	b, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(hubFile(), b)
}

func loadHubInfo() (hubInfo, error) {
	var h hubInfo
	b, err := os.ReadFile(hubFile())
	if err != nil {
		return h, err
	}
	err = json.Unmarshal(b, &h)
	return h, err
}
