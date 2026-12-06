package main

// The fleet, from the hub's side: the protocol itself is internal/fleet.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ncuria/nogt/internal/driver"

	"github.com/ncuria/nogt/internal/fleet"
)

// queued is a command waiting for its machine, with when the caller stops waiting for it.
type queued struct {
	fleet.Cmd
	deadline time.Time
}

// remoteMachine is the hub's view of one machine in its fleet.
type remoteMachine struct {
	name        string
	mu          sync.Mutex
	sessions    []fleet.Session
	lastSeen    time.Time
	version     string
	os, arch    string
	caps        driver.Capabilities
	updateErr   fleet.Failure
	queue       []queued
	waiters     map[int]chan fleet.Result
	wake        chan struct{}
	seq         int
	current     chan struct{}   // closed when a newer long-poll from this machine takes over
	takeovers   int             // long-polls taken over by a newer one: reconnects after a dropped connection (or a second copy)
	duplicateAt time.Time       // when the machine last reported that a second copy is using its join code
	supervised  bool            // something restarts it after an update
	driverErr   string          // why its own list last failed, as it reported
	unannounced []fleet.Session // its first report since the hub started, until the alert watcher takes it
	removed     bool            // removed from the Machines page: a poll it holds is answered 401, not "superseded"
}

const offlineAfter = 45 * time.Second

func newRemoteMachine(name string) *remoteMachine {
	return &remoteMachine{name: name, waiters: map[int]chan fleet.Result{}, wake: make(chan struct{}, 1)}
}

func (m *remoteMachine) online() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Since(m.lastSeen) < offlineAfter
}

// offline: an error saying the machine is offline and since when, or nil while it's online.
func (m *remoteMachine) offline() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.lastSeen) < offlineAfter {
		return nil
	}
	return machineOffline{m.name + " is offline (" + m.silence() + ")"}
}

// silence: how long the machine has been quiet, for people. Relative, because the hub's clock
// and time zone may not be the reader's. Call with m.mu held.
func (m *remoteMachine) silence() string {
	if m.lastSeen.IsZero() {
		return "not connected since the hub started"
	}
	d := time.Since(m.lastSeen)
	switch {
	case d < time.Minute:
		return "last seen " + d.Round(time.Second).String() + " ago"
	case d < time.Hour:
		return fmt.Sprintf("last seen %d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("last seen %d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("last seen %d days ago", int(d.Hours()/24))
}

// machineOffline: a request for a machine that isn't connected (503).
type machineOffline struct{ msg string }

func (e machineOffline) Error() string { return e.msg }

// call queues one request for the machine and waits for its answer.
func (m *remoteMachine) call(method, path string, body any, timeout time.Duration, out any) error {
	if err := m.offline(); err != nil {
		return err
	}
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		raw = b
	}
	ch := make(chan fleet.Result, 1)
	m.mu.Lock()
	m.seq++
	id := m.seq
	m.queue = append(m.queue, queued{fleet.Cmd{ID: id, Method: method, Path: path, Body: raw}, time.Now().Add(timeout)})
	m.waiters[id] = ch
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
	// However this ends, the command must not run later: a key press the person saw fail must
	// never be typed when the machine next connects, perhaps hours later.
	defer func() {
		m.mu.Lock()
		delete(m.waiters, id)
		for i, c := range m.queue {
			if c.ID == id {
				m.queue = append(m.queue[:i], m.queue[i+1:]...)
				break
			}
		}
		m.mu.Unlock()
	}()
	select {
	case r := <-ch:
		if r.Status >= 300 {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(r.Body, &e) != nil || e.Error == "" {
				e.Error = http.StatusText(r.Status)
			}
			return httpError{r.Status, m.name + ": " + e.Error} // the machine's own status, so remote answers match local ones
		}
		if out != nil {
			return json.Unmarshal(r.Body, out)
		}
		return nil
	case <-time.After(timeout):
		return httpError{http.StatusGatewayTimeout, fmt.Sprintf("%s did not answer in %v", m.name, timeout)}
	}
}

// httpError is an error with the HTTP status it should be answered with.
type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

// twoCopies: a second running copy of nogt is using this machine's join code. Only a live copy
// can read that its poll was taken over (a machine whose connection merely dropped never sees
// the answer), so this goes by what the machine itself reported, not by counting takeovers.
func (m *remoteMachine) twoCopies() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.duplicateAt.IsZero() && time.Since(m.duplicateAt) < 2*time.Minute
}

// deliver hands results to whoever is waiting for them, never blocking: a result sent twice
// finds its slot already full, and one nobody waits for any more is dropped.
func (m *remoteMachine) deliver(results []fleet.Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, res := range results {
		if ch, ok := m.waiters[res.ID]; ok {
			select {
			case ch <- res:
			default:
			}
		}
	}
}

// ---- join tokens -----------------------------------------------------------------------

// joinCodeTTL: how long a join code nobody has used yet keeps working. Once a machine has used
// it, it keeps working until the machine is removed.
const joinCodeTTL = 24 * time.Hour

// joinRecord is one machine's entry in join-tokens.json: the sha256 of its join code, and, while
// no machine has used the code yet, when it stops working (unix seconds). Joined: a machine has
// connected under this name before, with an earlier code (so it's set up, and joins again with
// one command: see rejoinStep).
type joinRecord struct {
	Hash    string `json:"hash"`
	Expires int64  `json:"expires,omitempty"`
	Joined  bool   `json:"joined,omitempty"`
}

// valid: the code can still be used: it has been, or it hasn't expired yet.
func (r joinRecord) valid(now time.Time) bool { return r.Expires == 0 || now.Unix() < r.Expires }

type joinAuth struct {
	mu      sync.Mutex
	records map[string]joinRecord // machine -> its join code's record
	mtime   time.Time
	problem string // why the file couldn't be used, logged once per change
}

func hashToken(t string) string { s := sha256.Sum256([]byte(t)); return hex.EncodeToString(s[:]) }

func (a *joinAuth) load() {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := os.Stat(joinTokensFile())
	if os.IsNotExist(err) { // deleting the file revokes every join token
		a.records, a.mtime = nil, time.Time{}
		return
	}
	if err == nil && st.ModTime().Equal(a.mtime) {
		return
	}
	// A file that can't be read or parsed revokes every join token rather than keep the old ones:
	// it may be a hand edit that was meant to revoke one. Each problem is logged once.
	m, err := readJoinTokens()
	if err != nil {
		if msg := err.Error(); msg != a.problem {
			logf("%v: no machine can connect until it's fixed", err)
			a.problem = msg
		}
		a.records = nil
		if st != nil {
			a.mtime = st.ModTime() // not re-read until it changes
		}
		return
	}
	a.records, a.mtime, a.problem = m, st.ModTime(), ""
}

// readJoinTokens reads join-tokens.json: machine -> its join code's record. A missing file is an
// empty one.
func readJoinTokens() (map[string]joinRecord, error) {
	m := map[string]joinRecord{}
	b, err := os.ReadFile(joinTokensFile())
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is damaged (%v)", joinTokensFile(), err)
	}
	return m, nil
}

// editJoinTokens changes join-tokens.json, one change at a time across every nogt process on
// this computer (the hub and `nogt machine`), and never over a damaged file. Codes that expired
// unused are dropped on the way.
func editJoinTokens(change func(map[string]joinRecord) error) error {
	mintMu.Lock()
	defer mintMu.Unlock()
	unlock, err := lockFile(joinTokensFile() + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	m, err := readJoinTokens()
	if err != nil {
		return fmt.Errorf("%v; fix or delete it (deleting revokes every machine)", err)
	}
	now := time.Now()
	for name, r := range m {
		if !r.valid(now) {
			delete(m, name)
		}
	}
	if err := change(m); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(joinTokensFile(), b)
}

// names: every machine whose join code still works.
func (a *joinAuth) names() []string {
	a.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	out := make([]string, 0, len(a.records))
	for m, r := range a.records {
		if r.valid(now) {
			out = append(out, m)
		}
	}
	return out
}

// reset drops the cached copy, so the next lookup reads the file: after this process changed it,
// in case the change fell in the same second as the last one (on a disk with coarse timestamps).
func (a *joinAuth) reset() {
	a.mu.Lock()
	a.mtime = time.Time{}
	a.mu.Unlock()
}

// expires: when machine's join code stops working if nobody uses it (unix seconds), or 0 once
// it's been used (or if there's none).
func (a *joinAuth) expires(machine string) int64 {
	a.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.records[machine]; ok && r.valid(time.Now()) {
		return r.Expires
	}
	return 0
}

// inUse: machine has connected with the code it has now (which a new code would cut off).
func (a *joinAuth) inUse(machine string) bool {
	a.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.records[machine]
	return ok && r.Expires == 0
}

// joinedBefore: a machine has connected under this name, with its current code or an earlier one.
func (a *joinAuth) joinedBefore(machine string) bool {
	a.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.records[machine]
	return ok && (r.Expires == 0 || r.Joined)
}

// has: whether machine's join code still works (removing a machine deletes its entry).
func (a *joinAuth) has(machine string) bool {
	a.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.records[machine]
	return ok && r.valid(time.Now())
}

// machineFor returns the machine a join code belongs to ("" if none, or if it expired unused),
// and whether this is the code's first use.
func (a *joinAuth) machineFor(token string) (machine string, first bool) {
	if token == "" {
		return "", false
	}
	a.load()
	h := hashToken(token)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for m, r := range a.records {
		if subtle.ConstantTimeCompare([]byte(h), []byte(r.Hash)) == 1 && r.valid(now) {
			return m, r.Expires != 0
		}
	}
	return "", false
}

// markUsed: machine has connected with its code, which from now on doesn't expire. The code must
// still be the one it used (a new code made in the meantime stays unused).
func markUsed(machine, hash string) error {
	return editJoinTokens(func(m map[string]joinRecord) error {
		if r, ok := m[machine]; ok && r.Hash == hash {
			r.Expires = 0
			m[machine] = r
		}
		return nil
	})
}

var mintMu sync.Mutex // within this process; editJoinTokens also locks across processes

// mintJoinToken creates (or replaces) machine's join code and stores only its hash. It works for
// joinCodeTTL unless a machine uses it.
func mintJoinToken(machine string) (string, error) {
	if !machineRe.MatchString(machine) {
		return "", badRequest{"machine name: letters, digits, '.', '-', '_' (1-48)"}
	}
	tok := randToken(24)
	err := editJoinTokens(func(m map[string]joinRecord) error {
		for k := range m { // names are one per machine regardless of case: Laptop and laptop are the same machine
			if k != machine && strings.EqualFold(k, machine) {
				return badRequest{"a machine named " + k + " already exists; use that exact name to give it a new code"}
			}
		}
		prev, had := m[machine]
		m[machine] = joinRecord{Hash: hashToken(tok), Expires: time.Now().Add(joinCodeTTL).Unix(), Joined: had && (prev.Expires == 0 || prev.Joined)}
		return nil
	})
	if err != nil {
		return "", err
	}
	return tok, nil
}

// removeJoinToken revokes machine's join code: it can't connect again until it's given a new one.
func removeJoinToken(machine string) error {
	return editJoinTokens(func(m map[string]joinRecord) error {
		if _, ok := m[machine]; !ok {
			return fmt.Errorf("no machine named %s (see nogt machine list)", machine)
		}
		delete(m, machine)
		return nil
	})
}

// nameFree: a machine may not take the hub's own name. One that already joined under that name
// may get a new token, which replaces its old one.
func nameFree(name, hub string) error {
	if strings.EqualFold(name, hub) {
		return badRequest{name + " is the hub’s own name; choose another"}
	}
	return nil
}

// ---- the hub's registry -------------------------------------------------------------------

// registry is a hub's machines: the ones with join tokens, and what each has reported.
type registry struct {
	mu          sync.Mutex
	machines    map[string]*remoteMachine
	joined      func(machine string) bool  // whether a machine still has its join token (set by the server)
	joinedNames func() []string            // every machine with a join token (set by the server)
	joinExpires func(machine string) int64 // when an unused join code stops working (set by the server)
}

func (r *registry) remoteFor(name string) *remoteMachine {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.machines == nil {
		r.machines = map[string]*remoteMachine{}
	}
	m, ok := r.machines[name]
	if !ok {
		m = newRemoteMachine(name)
		r.machines[name] = m
	}
	return m
}

// remoteList: the machines of this hub's fleet, by name: every machine with a join token, offline
// until it connects (after a hub restart, say), and none whose token was revoked.
func (r *registry) remoteList() []*remoteMachine {
	if r.joinedNames != nil {
		for _, name := range r.joinedNames() {
			r.remoteFor(name)
		}
	}
	r.mu.Lock()
	out := make([]*remoteMachine, 0, len(r.machines))
	for _, m := range r.machines {
		if r.joined == nil || r.joined(m.name) {
			out = append(out, m)
		}
	}
	r.mu.Unlock()
	sortMachines(out)
	return out
}

func (r *registry) remoteMachine(name string) *remoteMachine {
	for _, m := range r.remoteList() {
		if m.name == name {
			return m
		}
	}
	return nil
}

// forget drops a removed machine: what it reported goes, and a long-poll it holds is answered at
// once, so it's cut off now rather than when that poll ends. (Its code is already revoked, so it
// can't come back.)
func (r *registry) forget(name string) {
	r.mu.Lock()
	m := r.machines[name]
	delete(r.machines, name)
	r.mu.Unlock()
	if m == nil {
		return
	}
	m.mu.Lock()
	m.removed = true // before waking its poll, which then says why it's ending
	if m.current != nil {
		close(m.current)
		m.current = nil
	}
	m.queue = nil
	m.mu.Unlock()
}

// takeFirstReports: the sessions in machines' first reports since the hub started, each once.
func (r *registry) takeFirstReports() []fleet.Session {
	var out []fleet.Session
	for _, m := range r.remoteList() {
		m.mu.Lock()
		out = append(out, m.unannounced...)
		m.unannounced = nil
		m.mu.Unlock()
	}
	return out
}

// ---- hub endpoints for machines -------------------------------------------------------------

// overTLS: the request reached this process over TLS, directly or through a TLS-terminating
// proxy. Machines never talk to the hub in the clear.
func (sv *Server) overTLS(r *http.Request) bool {
	return r.TLS != nil || (sv.behindProxy && strings.EqualFold(lastForwarded(r, "X-Forwarded-Proto"), "https"))
}

// machineAuth checks a machine's request: TLS, a known join token, and a matching protocol.
func (sv *Server) machineAuth(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !sv.overTLS(r) {
		writeJSON(w, 403, map[string]string{"error": "machines must use https"})
		return "", false
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	name, first := sv.joins.machineFor(tok)
	if tok == "" || name == "" {
		writeJSON(w, 401, notJoined)
		return "", false
	}
	if first { // it's been used: from now on it doesn't expire
		err := markUsed(name, hashToken(tok)) // if it fails, the next request tries again
		logOnce("mark-used:"+name, errText(name+" joined, but its join code couldn't be marked as used (it may expire): ", err))
		sv.joins.reset()
	}
	return name, true
}

var incompatible = map[string]string{"error": "this machine runs an incompatible nogt; reinstall it from the hub’s Machines page"}

// notJoined: the answer to a machine whose join code doesn't work (401).
var notJoined = map[string]string{"error": "the hub doesn’t accept this machine’s join code: the machine was removed, or the code expired or was mistyped; join it again with a new code"}

// machineSync is POST /api/machine/sync: a machine reports its sessions, then (unless it only
// came to report) waits for commands.
func (sv *Server) machineSync(w http.ResponseWriter, r *http.Request) {
	name, ok := sv.machineAuth(w, r)
	if !ok {
		return
	}
	var req fleet.SyncRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	if req.Proto != fleet.Proto {
		writeJSON(w, 409, incompatible)
		return
	}
	m := sv.s.remoteFor(name)
	if !sv.joins.has(name) { // removed while this request was on its way: the removal wins
		sv.s.forget(name)
		writeJSON(w, 401, notJoined)
		return
	}
	for i := range req.Sessions { // the hub decides the machine's name, not the machine
		req.Sessions[i].Machine, req.Sessions[i].ID = name, name+":"+req.Sessions[i].LocalID
	}
	m.mu.Lock()
	if m.lastSeen.IsZero() { // its first report since the hub started (see news)
		m.unannounced = append([]fleet.Session{}, req.Sessions...)
	}
	m.sessions, m.lastSeen, m.version, m.os, m.arch, m.caps = req.Sessions, time.Now(), req.Version, req.OS, req.Arch, req.Caps
	m.updateErr, m.driverErr = req.UpdateErr, req.DriverErr
	if req.Duplicate {
		m.duplicateAt = time.Now()
	}
	m.supervised = req.Supervised
	m.mu.Unlock()
	sv.s.invalidateMerged()
	if !req.Hold {
		writeJSON(w, 200, fleet.SyncAnswer{Proto: fleet.Proto, Commands: []fleet.Cmd{}, Active: sv.s.active()})
		return
	}

	// Hold the request until there's work, briefly when someone is watching (so the machine's
	// screens stay fresh), or ~25 s otherwise. A "needs you" doesn't wait for this: machines report
	// changes on their own, at once.
	hold := 25 * time.Second
	if sv.s.active() {
		hold = 1500 * time.Millisecond
	}
	// A machine holds one long-poll at a time. A new one means the old connection is gone (or
	// going), even if the hub hasn't noticed: a dropped Wi-Fi or a sleeping laptop leaves the old
	// request waiting on a dead socket. So the new one takes over, and the old one answers at once
	// with no commands, leaving them for the new one; commands written to a dead socket are lost.
	mine := make(chan struct{})
	m.mu.Lock()
	if m.current != nil {
		close(m.current)
		m.takeovers++
	}
	m.current = mine
	empty := len(m.queue) == 0
	m.mu.Unlock()
	superseded := func() bool {
		select {
		case <-mine:
			return true
		default:
			return false
		}
	}
	if empty {
		select {
		case <-m.wake:
		case <-time.After(hold):
		case <-mine:
		case <-sv.stopping: // the hub is restarting: answer now so the machine reconnects cleanly
		case <-r.Context().Done(): // the machine hung up: its next poll is a fresh start, not a takeover
			m.mu.Lock()
			if m.current == mine {
				m.current = nil
			}
			m.mu.Unlock()
			return
		}
	}
	var cmds []fleet.Cmd
	m.mu.Lock()
	if m.removed { // not superseded: gone
		m.mu.Unlock()
		writeJSON(w, 401, notJoined)
		return
	}
	if superseded() {
		if len(m.queue) > 0 { // pass on a wake-up this poll may have taken
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}
	} else if len(m.queue) > 0 {
		for _, q := range m.queue { // with what's left of each wait, which the machine measures on its own clock from here
			q.TTLms = max(time.Until(q.deadline).Milliseconds(), 1)
			cmds = append(cmds, q.Cmd)
		}
		m.queue = nil
	}
	if m.current == mine {
		m.current = nil
	}
	m.mu.Unlock()
	// A taken-over poll says so. On a healthy machine nobody reads that answer (its old
	// connection is gone); a copy that does read it is a second nogt with the same join code.
	writeJSON(w, 200, fleet.SyncAnswer{Proto: fleet.Proto, Commands: cmds, Active: sv.s.active(), Superseded: superseded()})
}

// machineResults is POST /api/machine/results: answers to commands, sent as each one finishes.
func (sv *Server) machineResults(w http.ResponseWriter, r *http.Request) {
	name, ok := sv.machineAuth(w, r)
	if !ok {
		return
	}
	var req fleet.ResultsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	if req.Proto != fleet.Proto {
		writeJSON(w, 409, incompatible)
		return
	}
	sv.s.remoteFor(name).deliver(req.Results)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// machineDownload is GET /api/machine/download/{file}?dl=<token>. No cookie: the one-time token
// is the credential, so a machine fetches exactly the build it was sent.
func (sv *Server) machineDownload(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if !distName.MatchString(file) || !sv.dl.use(r.URL.Query().Get("dl"), file) {
		writeJSON(w, 403, map[string]string{"error": "invalid or expired download link"})
		return
	}
	logf("update download %s by %s", file, sv.clientIP(r))
	http.ServeFile(w, r, filepath.Join(distDir(), file))
}

// removeMachine is POST /api/machines/remove {machine} (UI): the machine's join code is revoked,
// so it can't connect again, and it's disconnected now. It isn't told: a lost laptop is out of
// reach anyway. To come back it needs a new join code. The hub can't remove itself.
func (sv *Server) removeMachine(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Machine string `json:"machine"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	if !sv.steppedUp(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	if strings.EqualFold(b.Machine, sv.s.machine) {
		writeJSON(w, 400, map[string]string{"error": "this is the hub itself; it can’t be removed from its own page"})
		return
	}
	if err := removeJoinToken(b.Machine); err != nil {
		writeJSON(w, 404, map[string]string{"error": "no machine named " + b.Machine})
		return
	}
	sv.joins.reset()
	sv.s.forget(b.Machine)
	sv.s.cancelUpdate(b.Machine)
	sv.s.invalidateMerged()
	logf("machine %s removed: its join code no longer works", b.Machine)
	writeJSON(w, 200, map[string]string{"removed": b.Machine})
}

// joinToken is POST /api/join-token {machine, platform} (UI). Made on a device that's already
// logged in (a phone, or the hub), it returns everything the new machine needs, so the new
// machine never logs in to the hub: the join code, and a one-time link (30 minutes, single use)
// to its build with the build's SHA-256.
func (sv *Server) joinToken(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Machine  string `json:"machine"`
		Platform string `json:"platform"` // e.g. darwin-arm64, windows-amd64
		Replace  bool   `json:"replace"`  // yes, replace a joined machine's code (see below)
	}
	if !decode(w, r, 4096, &b) {
		return
	}
	name := strings.TrimSpace(b.Machine)
	// A step-up, for every machine, the first too: many hubs only ever have one, so this is the
	// one time it's asked, and a join code puts a machine under the hub's control.
	if !sv.steppedUp(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	if err := nameFree(name, sv.s.machine); err != nil {
		writeErr(w, err)
		return
	}
	goos, goarch, ok := strings.Cut(b.Platform, "-")
	if !ok || !platformRe.MatchString(b.Platform) {
		writeErr(w, badRequest{"choose the new machine’s platform"})
		return
	}
	m, err := loadManifest()
	if err != nil {
		writeErr(w, badRequest{err.Error()})
		return
	}
	file := buildName(goos, goarch)
	f, ok := m.Files[file]
	if !ok {
		writeErr(w, badRequest{"no " + file + " build on this hub"})
		return
	}
	// A machine that has joined loses its connection when its code is replaced, until it joins
	// again with the new one: that's how a machine whose setup was lost comes back, but never by
	// accident, so the request must say so.
	// (A machine whose code was replaced, but hasn't used the new one, is cut off already: no
	// need to ask again, but it still rejoins with one command.)
	rejoin := sv.joins.joinedBefore(name)
	if sv.joins.inUse(name) && !b.Replace {
		writeJSON(w, 409, map[string]any{"joined": true,
			"error": name + " has already joined. A new code disconnects it until it joins again with the new code."})
		return
	}
	tok, err := mintJoinToken(name)
	if err != nil {
		writeErr(w, err)
		return
	}
	sv.joins.reset()
	p := &pendingJoin{machine: name, code: fleet.JoinCode(tok, sv.pin), platform: b.Platform, file: file, sha256: f.SHA256,
		dl: sv.dl.mint(file, joinLinkTTL), exp: time.Now().Add(joinLinkTTL)}
	setup := sv.setups.add(p)
	logf("join code, download link and setup link made for %s (%s)", name, b.Platform)
	out := map[string]any{"machine": name, "code": p.code, "pin": sv.pin, "sha256": f.SHA256,
		"setup": "/s/" + setup, "steps": sv.joinSteps(r, p), "expires_in": int(joinLinkTTL.Seconds())}
	if rejoin { // already set up: one command does it (the full steps stay, for a machine that was wiped)
		out["rejoin"] = rejoinStep(r, p)
	}
	writeJSON(w, 200, out)
}

var platformRe = regexp.MustCompile(`^(darwin|windows|linux)-(amd64|arm64)$`)
