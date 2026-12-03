package main

// Remote updates. The hub serves builds from ~/.nogt/dist (made by scripts/dist.sh, described by
// manifest.json). Pressing Update for a machine:
//
//  1. the hub mints a one-time download link (5 min, single use) for that machine's build;
//  2. it sends the machine POST /api/self-update {version, sha256, url} over its connection;
//  3. the machine downloads the build from the hub (over the same pinned TLS), checks the
//     SHA-256, installs it on trial, and exits; its supervisor starts the new version, keeps it
//     once it proves healthy, and puts the previous one back if it doesn't (upgrade.go).
//
// No new trust: a hub that can type into a machine's terminals could already run anything there.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

type manifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type manifest struct {
	Version string                  `json:"version"`
	Built   string                  `json:"built"`
	Files   map[string]manifestFile `json:"files"`
}

func loadManifest() (*manifest, error) {
	b, err := os.ReadFile(filepath.Join(distDir(), "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("no builds on this hub (run scripts/dist.sh)")
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest.json: %v", err)
	}
	return &m, nil
}

func buildName(goos, goarch string) string {
	n := "nogt-" + goos + "-" + goarch
	if goos == "windows" {
		n += ".exe"
	}
	return n
}

// ---- one-time download links (per hub process) --------------------------------

type dlTokens struct {
	mu sync.Mutex
	m  map[string]dlGrant
}

type dlGrant struct {
	file string
	exp  time.Time
}

// One-time download links: for an update the machine fetches at once; for a new machine, the
// person has a while to get to it and paste the command.
const (
	updateLinkTTL = 5 * time.Minute
	joinLinkTTL   = 30 * time.Minute
)

func (d *dlTokens) mint(file string, ttl time.Duration) string {
	tok := randToken(24)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = map[string]dlGrant{}
	}
	for k, g := range d.m {
		if time.Now().After(g.exp) {
			delete(d.m, k)
		}
	}
	d.m[tok] = dlGrant{file, time.Now().Add(ttl)}
	return tok
}

func (d *dlTokens) use(tok, file string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	g, ok := d.m[tok]
	if !ok || g.file != file || time.Now().After(g.exp) {
		return false
	}
	delete(d.m, tok) // single use
	return true
}

// ---- hub: start an update ----------------------------------------------------------

type updateReq struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	URL     string `json:"url,omitempty"` // a path on the machine's hub

	localPath string // the hub updating itself from its own dist folder; never set from a request
}

// updateState: an update this hub sent a machine. It ends when the machine reports the new version
// (done) or a new update error (failed). Silent for updateTimeout, it's marked failed with the
// hub's guess at why, which the machine's own report still replaces when it comes.
type updateState struct {
	To     string
	Since  time.Time
	Failed fleet.Failure
}

// updateTimeout: longer than a machine takes to roll back a build that never gets healthy
// (unhealthyAfter, plus its restarts and its report), so the page shows the machine's reason, not
// the hub's guess.
const updateTimeout = unhealthyAfter + 3*time.Minute

// updateTracker is the updates a hub has sent: under way, failed, or (once the machine reports
// the new version) done.
type updateTracker struct {
	mu        sync.Mutex
	byMachine map[string]*updateState
}

// updateProgress settles in-progress updates against what the machines now report, and
// annotates the list.
func (u *updateTracker) updateProgress(list []Machine) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := range list {
		m := &list[i]
		st := u.byMachine[m.Name]
		if st == nil {
			continue
		}
		switch {
		case m.Version == st.To:
			delete(u.byMachine, m.Name)
			continue
		case m.UpdateErr.Version == st.To && m.UpdateErr.Why != "" && m.UpdateErr != st.Failed:
			st.Failed = m.UpdateErr // the machine's own word about this update, even after the hub gave up waiting
		case st.Failed.Why != "":
		case time.Since(st.Since) > updateTimeout:
			st.Failed = fleet.Failure{Why: fmt.Sprintf("no word from %s %v after the update was sent: it may be offline, or its update may have stalled", m.Name, updateTimeout), At: time.Now().Unix(), Version: st.To}
		}
		if st.Failed.Why != "" {
			m.UpdateFailed = st.Failed
		} else {
			m.UpdatingTo, m.UpdatingSince, m.UpdatingUntil = st.To, st.Since.Unix(), st.Since.Add(updateTimeout).Unix()
		}
	}
}

// beginUpdate records an update about to be sent, unless one is already under way.
func (u *updateTracker) beginUpdate(machine, to string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byMachine == nil {
		u.byMachine = map[string]*updateState{}
	}
	if st := u.byMachine[machine]; st != nil && st.Failed.Why == "" && time.Since(st.Since) <= updateTimeout {
		return badRequest{fmt.Sprintf("%s is already updating to %s (sent %v ago)", machine, st.To, time.Since(st.Since).Round(time.Second))}
	}
	u.byMachine[machine] = &updateState{To: to, Since: time.Now()}
	return nil
}

func (u *updateTracker) anyUpdating() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, st := range u.byMachine {
		if st.Failed.Why == "" && time.Since(st.Since) <= updateTimeout {
			return true
		}
	}
	return false
}

func (u *updateTracker) cancelUpdate(machine string) {
	u.mu.Lock()
	delete(u.byMachine, machine)
	u.mu.Unlock()
}

// cmpVersion orders versions: numbers compare numerically, and a release beats any dev build of
// the same version (0.1.0 > 0.1.0-dev.202612010525 > 0.1.0-dev.202612010101). "dev" is lowest.
func cmpVersion(a, b string) int {
	if a == b {
		return 0
	}
	if a == "dev" || b == "dev" {
		if a == "dev" {
			return -1
		}
		return 1
	}
	split := func(v string) (core, pre []string) {
		c, p, _ := strings.Cut(v, "-")
		core = strings.Split(c, ".")
		if p != "" {
			pre = strings.Split(p, ".")
		}
		return
	}
	num := func(x, y string) int {
		xi, e1 := strconv.Atoi(x)
		yi, e2 := strconv.Atoi(y)
		switch {
		case e1 == nil && e2 == nil:
			return cmp.Compare(xi, yi)
		default:
			return strings.Compare(x, y)
		}
	}
	ac, ap := split(a)
	bc, bp := split(b)
	for i := 0; i < max(len(ac), len(bc)); i++ {
		x, y := "0", "0"
		if i < len(ac) {
			x = ac[i]
		}
		if i < len(bc) {
			y = bc[i]
		}
		if c := num(x, y); c != 0 {
			return c
		}
	}
	switch {
	case len(ap) == 0 && len(bp) == 0:
		return 0
	case len(ap) == 0:
		return 1
	case len(bp) == 0:
		return -1
	}
	for i := 0; i < min(len(ap), len(bp)); i++ {
		if c := num(ap[i], bp[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(ap), len(bp))
}

func unsupervisedMsg(machine string) string {
	return machine + " isn’t running under nogt run or nogt install, so nothing would restart it after an update; update it by hand"
}

// hubUpdateWait: how long Update all waits for the other machines before the hub updates itself.
// Long enough for a slow download and a restart; a machine that takes longer is left to finish.
const hubUpdateWait = 4 * time.Minute

// supervised: something restarts this process when it exits (nogt run, or the Windows background task),
// so it can update itself by swapping its binary and exiting.
func supervised() bool { return os.Getenv("NOGT_SUPERVISED") != "" }

// inContainer: this process runs from a container image (the image declares NOGT_CONTAINER). A
// container is updated by replacing its image, never from inside.
func inContainer() bool { return os.Getenv("NOGT_CONTAINER") != "" }

// The last failed update on this machine, reported to the hub so the Machines page can show it.
var (
	updateErrMu sync.Mutex
	updateErr   fleet.Failure
)

func lastUpdateError() fleet.Failure {
	updateErrMu.Lock()
	defer updateErrMu.Unlock()
	return updateErr
}

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// updateMachine is POST /api/machines/update {machine} (UI, cookie auth).
func (sv *Server) updateMachine(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Machine string `json:"machine"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	to, err := sv.startUpdate(b.Machine)
	if err != nil {
		if busy := (updateBusy{}); errors.As(err, &busy) {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"machine": b.Machine, "updating_to": to})
}

type updateBusy struct{ error }

// updateAll is POST /api/machines/update-all: every online machine that's behind this hub's
// newest build is updated. The hub itself goes last, once the others are done or 4 minutes have
// passed, because the machines download their builds from it.
func (sv *Server) updateAll(w http.ResponseWriter, r *http.Request) {
	m, err := loadManifest()
	if err != nil {
		writeErr(w, badRequest{err.Error()})
		return
	}
	out := map[string]string{}
	hub := ""
	for _, mc := range sv.s.machines() {
		switch {
		case mc.UpdatingTo != "":
			out[mc.Name] = "already updating"
		case !mc.Online || mc.Version == "" || mc.OS == "":
			out[mc.Name] = "skipped: offline or not reporting"
		case cmpVersion(mc.Version, m.Version) >= 0:
			out[mc.Name] = "up to date"
		case mc.Hub && mc.Container:
			out[mc.Name] = "runs from a container image: update the image"
		case mc.Unsupervised:
			out[mc.Name] = "skipped: " + unsupervisedMsg(mc.Name)
		case mc.Hub:
			hub = mc.Name
		default:
			if _, err := sv.startUpdate(mc.Name); err != nil {
				out[mc.Name] = "failed: " + err.Error()
			} else {
				out[mc.Name] = "updating to " + m.Version
			}
		}
	}
	if hub != "" {
		out[hub] = "updating to " + m.Version + " after the others"
		go func() {
			for end := time.Now().Add(hubUpdateWait); time.Now().Before(end) && sv.s.anyUpdating(); time.Sleep(3 * time.Second) {
				sv.s.machines() // refreshes the progress
			}
			if _, err := sv.startUpdate(hub); err != nil {
				logf("update-all: hub: %v", err)
			}
		}()
	}
	logf("update all -> %s: %v", m.Version, out)
	writeJSON(w, 200, map[string]any{"version": m.Version, "machines": out})
}

// startUpdate sends one machine this hub's newest build.
func (sv *Server) startUpdate(machine string) (string, error) {
	m, err := loadManifest()
	if err != nil {
		return "", badRequest{err.Error()}
	}
	var goos, goarch string
	var rm *remoteMachine
	if machine == sv.s.machine {
		if inContainer() {
			return "", badRequest{machine + " runs from a container image: update it by pulling or building a new image"}
		}
		if !supervised() {
			return "", badRequest{unsupervisedMsg(machine)}
		}
		goos, goarch = runtime.GOOS, runtime.GOARCH
	} else if rm = sv.s.remoteMachine(machine); rm != nil {
		rm.mu.Lock()
		goos, goarch = rm.os, rm.arch
		unsup := !rm.supervised
		rm.mu.Unlock()
		if unsup {
			return "", badRequest{unsupervisedMsg(machine)}
		}
	} else {
		return "", badRequest{"unknown machine " + machine}
	}
	if goos == "" {
		return "", badRequest{machine + " hasn’t reported its platform yet"}
	}
	file := buildName(goos, goarch)
	f, ok := m.Files[file]
	if !ok {
		return "", badRequest{"no " + file + " build on this hub"}
	}
	if err := sv.s.beginUpdate(machine, m.Version); err != nil {
		return "", updateBusy{err}
	}
	if rm == nil { // the hub itself, with the same rules a machine applies: newer only, one at a time
		if cmpVersion(m.Version, version) <= 0 {
			sv.s.cancelUpdate(machine)
			return "", badRequest{fmt.Sprintf("%s already runs %s, which isn’t older than the builds here (%s)", machine, version, m.Version)}
		}
		if !sv.updating.CompareAndSwap(false, true) {
			sv.s.cancelUpdate(machine)
			return "", updateBusy{badRequest{machine + " is already updating"}}
		}
		go sv.applyUpdate(updateReq{Version: m.Version, SHA256: f.SHA256, localPath: filepath.Join(distDir(), file)})
	} else {
		req := updateReq{Version: m.Version, SHA256: f.SHA256, URL: "/api/machine/download/" + file + "?dl=" + sv.dl.mint(file, updateLinkTTL)}
		if err := rm.call("POST", "/api/self-update", req, 30*time.Second, nil); err != nil {
			sv.s.cancelUpdate(machine)
			return "", err
		}
	}
	logf("update %s -> %s requested", machine, m.Version)
	return m.Version, nil
}

// ---- machine: apply an update --------------------------------------------------------

// selfUpdate is POST /api/self-update on a machine: accept, then update on the side so the
// answer still reaches the hub.
func (sv *Server) selfUpdate(w http.ResponseWriter, r *http.Request) {
	var u updateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&u); err != nil || !sha256Re.MatchString(u.SHA256) || !strings.HasPrefix(u.URL, "/api/machine/download/") {
		writeJSON(w, 400, map[string]string{"error": "bad update request"})
		return
	}
	if cmpVersion(u.Version, version) <= 0 {
		writeJSON(w, 409, map[string]string{"error": "not newer than " + version + ": nothing to do"})
		return
	}
	if !sv.updating.CompareAndSwap(false, true) {
		writeJSON(w, 409, map[string]string{"error": "an update is already under way here"})
		return
	}
	go sv.applyUpdate(u)
	writeJSON(w, 200, map[string]string{"ok": "updating to " + u.Version})
}

// applyUpdate installs the build and exits, so the supervisor starts it (and keeps the previous
// build until the new one proves itself; see upgrade.go). sv.updating stays set: this process
// is on its way out.
func (sv *Server) applyUpdate(u updateReq) {
	if err := swapBinary(u); err != nil {
		logf("update to %s failed: %v", u.Version, err)
		updateErrMu.Lock()
		updateErr = fleet.Failure{Why: fmt.Sprintf("the update to %s failed: %v", u.Version, err), At: time.Now().Unix(), Version: u.Version}
		updateErrMu.Unlock()
		sv.updating.Store(false)
		return
	}
	logf("updated to %s; restarting", u.Version)
	time.Sleep(3 * time.Second) // let the answer reach the hub before this process goes
	os.Exit(0)                  // the supervisor (nogt run, or the Windows background task) starts the new binary
}

// swapBinary fetches the build (from the hub, or for a hub from its own builds folder) and
// installs it in place of this program.
func swapBinary(u updateReq) error {
	self, err := selfPath()
	if err != nil {
		return err
	}
	var src io.ReadCloser
	if u.localPath != "" {
		if src, err = os.Open(u.localPath); err != nil {
			return err
		}
	} else if src, err = openUpdate(u.URL); err != nil {
		return err
	}
	defer src.Close()
	return installBuild(self, src, u.SHA256, u.Version)
}

// openUpdate downloads a build from this machine's hub, over the same TLS (and pin) as its
// connection. The SHA-256 is checked by the caller.
func openUpdate(path string) (io.ReadCloser, error) {
	cfg, err := loadJoin()
	if err != nil {
		return nil, fmt.Errorf("an update link, but this machine hasn’t joined a hub: %v", err)
	}
	u, err := url.Parse(strings.TrimRight(cfg.Hub, "/") + path)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("bad update link")
	}
	resp, err := machineClient(cfg.Pin, 5*time.Minute).Get(u.String())
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		_ = resp.Body.Close() // the status is the news
		return nil, fmt.Errorf("download: %s", resp.Status)
	}
	return resp.Body, nil
}

// renameRetry: on Windows, antivirus (Defender) briefly locks a freshly written .exe while it
// scans it, so a rename can fail with "Access is denied" for a few seconds. Retry for ~15 s.
func renameRetry(src, dst string) error {
	var err error
	for i := 0; i < 30; i++ {
		if err = os.Rename(src, dst); err == nil || runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}
