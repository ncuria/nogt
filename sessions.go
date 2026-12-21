package main

// Sessions: this machine's (driver + Claude knowledge) merged, on a hub, with every machine's.
//
// Caching: a background refresher keeps local screens fresh (about every second while anyone
// is looking, every 10 s otherwise). The UI gets the last merged list at once while a new one
// is built (stale-while-revalidate). Reads accept a list up to readAge old; writes to this
// machine need one at most writeAge old, so input never lands in a tab whose claude has exited.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ncuria/nogt/internal/driver"

	"github.com/ncuria/nogt/internal/fleet"
)

const (
	activeWindow = 30 * time.Second
	fastTick     = 1 * time.Second
	slowTick     = 10 * time.Second
	tailLines    = 200
	listTTL      = 2500 * time.Millisecond
	readAge      = 30 * time.Second
	writeAge     = 3 * time.Second
	liveAge      = 3 * time.Second // the refresher's screen copy still counts as the live screen
	keepAge      = 60 * time.Second
	escGap       = 2 * time.Second // Esc Esc opens Claude's rewind menu
	maxReadLines = 5000            // scrollback on demand (the background cache keeps tailLines)
)

// "machine:local-id" or a bare local id. Local ids are driver-defined (tty, pid, tmux pane).
var idRe = regexp.MustCompile(`^(?:([\w.-]+):)?([\w%.-]{1,64})$`)

type Machine struct {
	Name          string        `json:"machine"`
	Version       string        `json:"version,omitempty"`
	OS            string        `json:"os,omitempty"`
	Arch          string        `json:"arch,omitempty"`
	Keys          []string      `json:"keys,omitempty"`
	KeysAddReturn bool          `json:"keys_add_return,omitempty"`
	Answers       bool          `json:"answers,omitempty"` // its nogt can type guided answers (answer.go)
	Online        bool          `json:"online"`
	Hub           bool          `json:"hub,omitempty"`          // the machine serving this page
	Container     bool          `json:"container,omitempty"`    // runs from a container image: updated by replacing the image
	Unsupervised  bool          `json:"unsupervised,omitempty"` // nothing restarts it after an update (plain nogt serve or nogt join): updated by hand
	Behind        bool          `json:"behind,omitempty"`       // older than the newest build this hub has
	Driver        string        `json:"driver,omitempty"`
	Sessions      int           `json:"sessions"`
	Error         string        `json:"error,omitempty"`
	Warning       string        `json:"warning,omitempty"`        // something to fix, though the machine works
	Reconnects    int           `json:"reconnects,omitempty"`     // since the hub started: many point to a flaky connection
	UpdateErr     fleet.Failure `json:"update_error,omitzero"`    // the machine's own report of its last failed update
	UpdatingTo    string        `json:"updating_to,omitempty"`    // an update in progress
	UpdatingSince int64         `json:"updating_since,omitempty"` // when it was sent (unix seconds)
	UpdatingUntil int64         `json:"updating_until,omitempty"` // when the hub stops waiting for word of it (unix seconds)
	CodeExpires   int64         `json:"code_expires,omitempty"`   // its join code isn't used yet: when it stops working (unix seconds)
	UpdateFailed  fleet.Failure `json:"update_failed,omitzero"`   // the last update this hub sent failed: why
}

type Sessions struct {
	driver  *driver.Driver
	machine string
	branch  Branches
	stop    chan struct{} // closed by Close: the refresher stops
	once    sync.Once

	localChanged chan struct{} // this machine's sessions or statuses changed (reported to the hub at once)
	changed      chan struct{} // the merged list changed (for notifications)
	localSig     string

	mu         sync.Mutex // merged list
	data       []fleet.Session
	localErr   string // why this machine's own list failed last time, when other machines were shown anyway
	at         time.Time
	refreshMu  sync.Mutex
	refreshing bool

	localMu   sync.Mutex // this machine only
	localData []fleet.Session
	localAt   time.Time
	tails     map[string]string
	cwds      map[string]string // local id -> working directory as the driver reported it

	listMu       sync.Mutex // one driver list at a time (local), and the last failure, under it
	listErr      error
	listFailedAt time.Time
	runMu        sync.Mutex
	seenRunning  map[string]int64 // local id@pid -> last time a refresh saw it running

	esc      escGate    // input on this machine: the Esc rule
	answerMu sync.Mutex // guided answers on this machine, one at a time (answer.go)

	watchers             // whether someone is looking: how fresh screens are kept
	updateTracker        // on a hub: the updates it has sent
	registry             // on a hub: the machines that have joined it
	version       string // this build's version, as reported for this machine (a field, so tests needn't change the global)
}

var machineRe = regexp.MustCompile(`^[\w.-]{1,48}$`)

func NewSessions(d *driver.Driver, machine string) *Sessions {
	s := &Sessions{driver: d, machine: machine, version: version, tails: map[string]string{},
		seenRunning: map[string]int64{}, stop: make(chan struct{}),
		localChanged: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	go s.freshen()
	return s
}

// Close stops the background refresher and the driver's serve process.
func (s *Sessions) Close() {
	s.once.Do(func() {
		close(s.stop)
		if s.driver != nil {
			s.driver.Close()
		}
	})
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func sortMachines(ms []*remoteMachine) {
	sort.Slice(ms, func(i, j int) bool { return ms[i].name < ms[j].name })
}

// watchers: when someone last looked (a phone, or someone looking through the hub). While anyone
// is, screens are kept fresh every second; otherwise every 10 s.
type watchers struct {
	mu   sync.Mutex
	last time.Time
}

func (w *watchers) touch() {
	w.mu.Lock()
	w.last = time.Now()
	w.mu.Unlock()
}

func (w *watchers) active() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.last) < activeWindow
}

func (s *Sessions) freshen() {
	for {
		t0 := time.Now()
		_, err := s.local()
		logOnce("refresh", errText("refresh failed: ", err))
		tick := slowTick
		if s.active() {
			tick = fastTick
		}
		wait := tick - time.Since(t0)
		if wait < 200*time.Millisecond {
			wait = 200 * time.Millisecond
		}
		select {
		case <-s.stop:
			return
		case <-time.After(wait):
		}
	}
}

// local asks the driver for this machine's sessions, and keeps them and their screens. Callers
// that arrive while a list is under way wait for it and share its answer, a failure included,
// so lists never pile up, and an older answer can never replace a newer one.
func (s *Sessions) local() ([]fleet.Session, error) {
	asked := time.Now()
	s.listMu.Lock()
	defer s.listMu.Unlock()
	s.localMu.Lock()
	if s.localAt.After(asked) {
		d := s.localData
		s.localMu.Unlock()
		return d, nil
	}
	s.localMu.Unlock()
	if s.listFailedAt.After(asked) {
		return nil, s.listErr
	}
	raw, err := s.driver.Call(nil, "list", "--tail", fmt.Sprint(tailLines))
	if err != nil {
		s.listErr, s.listFailedAt = err, time.Now()
		return nil, err
	}
	var ds []driver.Session
	if err := json.Unmarshal(raw, &ds); err != nil {
		return nil, fmt.Errorf("driver list: %w", err)
	}
	events := hookEvents()
	out := make([]fleet.Session, 0, len(ds))
	tails := make(map[string]string, len(ds))
	cwds := make(map[string]string, len(ds))
	present := map[string]bool{}
	for _, d := range ds {
		st, src := hookStatus(d.Pid, events), "hook"
		// A hook's "needs approval" lasts until Claude's next hook event, which can be minutes
		// after it's been answered (the approved tool runs first) or never (a denied tool sends
		// none). The screen is the truth for this one: no permission menu on it, no approval
		// needed. (An empty screen is a failed read, so the hook's word stands.)
		if st == "" || (st == fleet.StatusNeedsApproval && d.Tail != "" && screenStatus(d.Tail) != fleet.StatusNeedsApproval) {
			st, src = screenStatus(d.Tail), "screen"
		}
		// Claude's question prompt on screen: the hook only said a tool started ("running").
		if st == fleet.StatusRunning && screenStatus(d.Tail) == fleet.StatusWaiting {
			st, src = fleet.StatusWaiting, "screen"
		}
		question := pendingQuestion(d.Pid, events)
		if question != nil && !askOnScreen(question, d.Tail) {
			question = nil // answered or cancelled already (a cancel sends no hook event), or not drawn yet
		}
		if rec, ok := hookAsking(d.ID); ok && strings.Contains(rec.Pids, fmt.Sprintf(",%d,", d.Pid)) {
			question = json.RawMessage(rec.Questions) // a hook holds them for the phone: no prompt on screen yet
		}
		if question != nil { // Claude is asking: its hook says "running" (a tool started), but it waits on you
			st, src = fleet.StatusWaiting, "hook"
		}
		run := d.ID + "@" + fmt.Sprint(d.Pid) // per Claude, not per terminal: a reused tty starts afresh
		present[run] = true
		s.runMu.Lock()
		if st == fleet.StatusRunning {
			s.seenRunning[run] = time.Now().Unix()
		}
		seen := s.seenRunning[run]
		s.runMu.Unlock()
		out = append(out, fleet.Session{
			ID: s.machine + ":" + d.ID, LocalID: d.ID, Machine: s.machine, Pid: d.Pid, Agent: cmp.Or(d.Agent, "claude"),
			Cwd: tildify(d.Cwd), Title: d.Title, Branch: s.branch.Get(d.Cwd),
			Status: st, StatusSrc: src, Preview: preview(d.Tail, 14),
			LastActive: lastActive(st, d.LastOutput, d.LastInput, lastHookTime(d.Pid, events), seen), LastInput: d.LastInput,
			Question: question,
		})
		tails[d.ID] = d.Tail
		cwds[d.ID] = d.Cwd
	}
	s.runMu.Lock()
	for k := range s.seenRunning { // sessions that have gone
		if !present[k] {
			delete(s.seenRunning, k)
		}
	}
	s.runMu.Unlock()
	// What changed is who's here and in what state; screens and times change all the time.
	var sig strings.Builder
	for _, x := range out {
		sig.WriteString(x.LocalID + "=" + x.Status + ";")
	}
	s.localMu.Lock()
	s.localData, s.localAt, s.tails, s.cwds = out, time.Now(), tails, cwds
	changed := sig.String() != s.localSig
	s.localSig = sig.String()
	s.localMu.Unlock()
	if changed {
		poke(s.localChanged)
		s.invalidateMerged()
	}
	return out, nil
}

func tildify(p string) string { return tildifyIn(home, p) }

func tildifyIn(home, p string) string {
	if home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	for _, sep := range []string{"/", `\`} { // /Users/me/x, C:\Users\me\x; never /Users/me2/x
		if strings.HasPrefix(p, home+sep) {
			return "~" + p[len(home):]
		}
	}
	return p
}

// localCached is this machine only (also what it reports to its hub); the refresher keeps it fresh.
func (s *Sessions) localCached() ([]fleet.Session, error) {
	return s.localWithin(fastTick + 1500*time.Millisecond)
}

// localWithin: this machine's own list, read from the driver at most maxAge ago. That's the age
// that counts for input: when the driver last looked, not when some list built from it was.
func (s *Sessions) localWithin(maxAge time.Duration) ([]fleet.Session, error) {
	s.localMu.Lock()
	fresh := !s.localAt.IsZero() && time.Since(s.localAt) <= maxAge
	data := s.localData
	s.localMu.Unlock()
	if fresh {
		return data, nil
	}
	return s.local()
}

// fromRemote: a machine's sessions as it last reported them. While it's offline they're still
// shown, marked offline, so you can see what was there; nothing can be sent to them.
func fromRemote(m *remoteMachine) []fleet.Session {
	off := !m.online()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := append([]fleet.Session{}, m.sessions...)
	for i := range list {
		list[i].Offline = off
	}
	return list
}

func (s *Sessions) refresh() ([]fleet.Session, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	if time.Since(s.at) < 500*time.Millisecond { // someone else just did it
		d := s.data
		s.mu.Unlock()
		return d, nil
	}
	s.mu.Unlock()

	remotes := s.remoteList()
	local, err := s.localCached()
	// If this machine's own driver fails, the other machines are still worth showing: this
	// machine is marked as failing instead. With no other machines, the error is the answer.
	if err != nil && len(remotes) == 0 {
		return nil, err
	}
	localErr := ""
	if err != nil {
		localErr = err.Error()
	}
	data := append([]fleet.Session{}, local...)
	for _, m := range remotes {
		data = append(data, fromRemote(m)...)
	}
	s.mu.Lock()
	if localErr != "" && localErr != s.localErr {
		logf("this machine's sessions: %s (showing the other machines)", localErr)
	}
	s.data, s.at, s.localErr = data, time.Now(), localErr
	s.mu.Unlock()
	return data, nil
}

// get returns the merged list. Fresh enough -> cached. background: serve the last list (if under
// keepAge old) now and refresh on the side. Otherwise refresh and wait.
func (s *Sessions) get(maxAge time.Duration, background bool) ([]fleet.Session, error) {
	s.mu.Lock()
	age := time.Since(s.at)
	if !s.at.IsZero() && age <= maxAge {
		d := s.data
		s.mu.Unlock()
		return d, nil
	}
	if background && !s.at.IsZero() && age <= keepAge {
		if !s.refreshing {
			s.refreshing = true
			go func() {
				_, err := s.refresh()
				logOnce("background-refresh", errText("background refresh failed: ", err))
				s.mu.Lock()
				s.refreshing = false
				s.mu.Unlock()
			}()
		}
		d := s.data
		s.mu.Unlock()
		return d, nil
	}
	s.mu.Unlock()
	return s.refresh()
}

// invalidateMerged marks the merged list out of date (a machine reported), and wakes whoever
// watches for changes.
func (s *Sessions) invalidateMerged() {
	s.mu.Lock()
	if time.Since(s.at) < listTTL {
		s.at = time.Now().Add(-listTTL - time.Millisecond)
	}
	s.mu.Unlock()
	poke(s.changed)
}

// invalidate marks lists expired but servable, and refreshes shortly so input shows up quickly.
func (s *Sessions) invalidate() {
	s.mu.Lock()
	if time.Since(s.at) < listTTL {
		s.at = time.Now().Add(-listTTL - time.Millisecond)
	}
	s.mu.Unlock()
	s.localMu.Lock()
	s.localAt = time.Time{}
	s.localMu.Unlock()
	go func() { time.Sleep(400 * time.Millisecond); _, _ = s.local() }() // a failure shows in the next list
}

func (s *Sessions) machines() []Machine {
	s.get(listTTL, true)
	s.localMu.Lock()
	n := len(s.localData)
	s.localMu.Unlock()
	s.mu.Lock()
	localErr := s.localErr
	s.mu.Unlock()
	out := []Machine{{Name: s.machine, Version: s.version, OS: runtime.GOOS, Arch: runtime.GOARCH, Online: localErr == "", Hub: true, Container: inContainer(), Unsupervised: !supervised() && !inContainer(), UpdateErr: lastUpdateError(),
		Driver: s.driver.Caps.Driver, Keys: s.driver.Caps.Keys, KeysAddReturn: s.driver.Caps.KeysAddReturn, Answers: canAnswer(s.driver.Caps), Sessions: n, Error: localErr}}
	for _, m := range s.remoteList() {
		online := m.online()
		m.mu.Lock()
		mc := Machine{Name: m.name, Version: m.version, OS: m.os, Arch: m.arch, Online: online,
			Keys: m.caps.Keys, KeysAddReturn: m.caps.KeysAddReturn, Answers: canAnswer(m.caps), Driver: m.caps.Driver, UpdateErr: m.updateErr, Reconnects: m.takeovers,
			Unsupervised: !m.supervised}
		if s.joinExpires != nil {
			mc.CodeExpires = s.joinExpires(m.name)
		}
		switch {
		case online:
			mc.Sessions = len(m.sessions)
			if m.driverErr != "" {
				mc.Error = "can’t list its sessions: " + m.driverErr
			}
		case mc.CodeExpires != 0 && m.lastSeen.IsZero(): // not offline: waiting to join (the page says until when)
		default:
			mc.Error = m.silence()
		}
		m.mu.Unlock()
		if m.twoCopies() {
			mc.Warning = "connected from two places: two copies of nogt are using this machine’s join code; stop one"
		}
		out = append(out, mc)
	}
	if mf, err := loadManifest(); err == nil { // one place decides "behind": the page doesn't compare versions itself
		for i := range out {
			out[i].Behind = out[i].Version != "" && cmpVersion(out[i].Version, mf.Version) < 0
		}
	}
	s.updateProgress(out)
	return out
}

type badRequest struct{ msg string }

func (e badRequest) Error() string { return e.msg }

// resolve turns a global or bare id into (the machine, or nil for this one; the local id). It must
// be a live session. Writes to this machine need a list at most writeAge old; another machine
// checks its own.
func (s *Sessions) resolve(sid string, write bool) (*remoteMachine, string, error) {
	m := idRe.FindStringSubmatch(sid)
	if m == nil {
		return nil, "", badRequest{"bad session id"}
	}
	machine, local := m[1], m[2]
	if machine == "" {
		machine = s.machine
	}
	var p *remoteMachine
	if machine != s.machine {
		if p = s.remoteMachine(machine); p == nil {
			return nil, "", badRequest{"unknown machine " + machine}
		}
		if err := p.offline(); err != nil { // its sessions are unknown, not gone: say why
			return nil, "", err
		}
	}
	gid := machine + ":" + local
	has := func(list []fleet.Session) bool {
		for _, x := range list {
			if x.ID == gid {
				return true
			}
		}
		return false
	}
	get := func(maxAge time.Duration) ([]fleet.Session, error) { return s.get(maxAge, false) }
	maxAge := readAge
	if write && p == nil { // input to this machine: the driver itself looked at most writeAge ago
		get, maxAge = s.localWithin, writeAge
	}
	list, err := get(maxAge)
	if err != nil {
		return nil, "", err
	}
	if !has(list) {
		if list, err = get(0); err != nil { // maybe it just started: look once more
			return nil, "", err
		}
	}
	if !has(list) {
		return nil, "", badRequest{gid + " is not a live Claude session"}
	}
	return p, local, nil
}

// liveSession: the Claude in one of this machine's terminals now, from a list the driver read at
// most writeAge ago: its pid (0 if there's none), and whether its screen shows a permission menu.
// That's the screen alone, whatever the hooks say: they can lag behind it either way.
func (s *Sessions) liveSession(local string) (pid int, asking bool) {
	list, err := s.localWithin(writeAge)
	if err != nil {
		return 0, false
	}
	for _, x := range list {
		if x.ID == s.machine+":"+local {
			s.localMu.Lock()
			tail := s.tails[local]
			s.localMu.Unlock()
			return x.Pid, screenStatus(tail) == fleet.StatusNeedsApproval
		}
	}
	return 0, false
}

// tail serves the refresher's copy when it's fresh and deep enough; otherwise asks the driver.
func (s *Sessions) tail(local string, n int) (json.RawMessage, error) {
	s.localMu.Lock()
	cached, ok := s.tails[local]
	fresh := time.Since(s.localAt) <= liveAge
	s.localMu.Unlock()
	// Up to tailLines is a live view: the screen, from the refresher's copy when it's fresh and from
	// the driver (screen only) otherwise, so both answers agree. More than that is scrollback.
	screen := n <= tailLines
	if ok && fresh && screen {
		b, _ := json.Marshal(map[string]string{"text": lastLines(cached, n)})
		return b, nil
	}
	args := []string{"read", local, fmt.Sprint(n)}
	if screen {
		args = append(args, "--screen")
	}
	raw, err := s.driver.Call(nil, args...)
	if err == nil {
		var r struct{ Text string }
		msg := ""
		if json.Unmarshal(raw, &r) == nil && r.Text == "" {
			msg = "read " + local + ": the driver returned nothing" // the page keeps its last screen
		}
		logOnce("read-"+local, msg)
	}
	return raw, err
}

// escGate keeps Esc presses apart: two in a row open Claude's rewind menu, and the Return a
// driver may add would then confirm it.
type escGate struct {
	mu   sync.Mutex
	last map[string]time.Time // local id -> its last Esc
}

func (g *escGate) check(local string, keys []string) error {
	n := 0
	for _, k := range keys {
		if k == "Esc" {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	if n > 1 {
		return badRequest{"one Esc at a time: two in a row open Claude’s rewind menu"}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Since(g.last[local]) < escGap {
		return badRequest{fmt.Sprintf("wait %v before another Esc: two in a row open Claude’s rewind menu", escGap)}
	}
	if g.last == nil {
		g.last = map[string]time.Time{}
	}
	for k, t := range g.last { // only the last escGap matters
		if time.Since(t) >= escGap {
			delete(g.last, k)
		}
	}
	g.last[local] = time.Now()
	return nil
}

func tailQuery(local string, n int) string {
	return "/api/tail?" + url.Values{"id": {local}, "n": {fmt.Sprint(n)}}.Encode()
}
