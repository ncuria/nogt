package main

// Updating a machine's binary safely (docs/design.md, "Updates"). A new build is on trial until a
// server started from it, after the trial began, has run for provenAfter and become healthy: for
// a hub, serving; for a machine that joins a hub, through to it. Until then the last proven build
// is kept next to it (<bin>.prev). The supervisor (nogt run, or the Windows background task) puts
// the proven build back when the new one's servers keep failing (crashing, hanging, never getting
// healthy), or when the trial has gone on for unhealthyAfter without the build ever being healthy,
// however its servers ended. Only a machine that can't reach its hub is given longer: that's the
// network, not the build. So a broken build can't strand a machine nobody is sitting at.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

const (
	provenAfter      = time.Minute     // healthy this long proves a build
	unhealthyAfter   = 5 * time.Minute // never healthy by then is a failure
	unreachableLimit = 3 * time.Hour   // how long an unreachable hub excuses a build on trial
	quickFailures    = 3               // failures, on trial, before the proven build comes back
	maxBuildSize     = 256 << 20       // more than any nogt build will be; bigger is refused

	// exitEnvironment: a server that can't start for reasons outside its build (its port is
	// taken, its token file can't be read). Not held against a build on trial.
	exitEnvironment = 3
)

// selfPath: this program's file, with any symbolic link resolved, so that the binary nogt updates,
// keeps aside and checks is the real file, not the link to it.
func selfPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	return self, nil
}

// trialMarker: present while bin is on trial.
func trialMarker(bin string) string { return bin + ".trial" }

// installBuild writes src as the new bin, checking its SHA-256 first. The last proven build is
// kept for a rollback: the running one, unless it's itself still on trial (an update during a
// trial replaces only the build on trial). On macOS and Linux the switch is one atomic rename, so
// bin is never missing; Windows can't overwrite a running .exe, so the running one is renamed
// aside first.
func installBuild(bin string, src io.Reader, sha, version string) error {
	tmp, err := os.CreateTemp(filepath.Dir(bin), filepath.Base(bin)+".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone after the rename; cleans up after a failure
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, maxBuildSize+1))
	if err == nil && n > maxBuildSize {
		err = fmt.Errorf("the download is larger than %d MB", maxBuildSize>>20)
	}
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if err == nil {
		err = tmp.Sync() // on disk before it takes the binary's place
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return fmt.Errorf("checksum mismatch (got %s), discarded", got[:12])
	}
	onTrial := fileExists(trialMarker(bin))
	was, _ := os.ReadFile(trialMarker(bin)) // the running trial's start, if one is running
	// The marker goes down first: a crash during the switch leaves a build on trial (at worst the
	// old one, which then proves itself again), never a new build with no way back.
	marker, _ := json.Marshal(trialRecord{Since: time.Now().UTC(), ID: randToken(6), Version: version})
	if err := writeFileAtomic(trialMarker(bin), marker); err != nil {
		return err
	}
	undoMarker := func() { // the switch didn't happen: put the marker back as it was
		if onTrial {
			_ = writeFileAtomic(trialMarker(bin), was) // the build on trial keeps its own start
		} else {
			_ = os.Remove(trialMarker(bin)) // the running build is still the proven one
		}
	}
	if runtime.GOOS == "windows" {
		// The running .exe can only be renamed. If it's proven, it becomes the one to go back to;
		// if it's on trial, it's simply set aside.
		aside := fmt.Sprintf("%s.old-%d", bin, time.Now().UnixNano())
		if !onTrial {
			aside = bin + ".prev"
			if err := os.Remove(aside); err != nil && !os.IsNotExist(err) {
				aside = fmt.Sprintf("%s.prev-%d", bin, time.Now().UnixNano()) // the old one is still running
			}
		}
		if err := renameRetry(bin, aside); err != nil {
			undoMarker()
			return fmt.Errorf("moving the running binary aside: %v", err)
		}
		if err := renameRetry(tmp.Name(), bin); err != nil {
			_ = renameRetry(aside, bin) // put it back; the error that matters is the one returned
			undoMarker()
			return err
		}
	} else {
		if !onTrial {
			prev := bin + ".prev"
			_ = os.Remove(prev) // a build proven or rolled back long ago
			if err := os.Link(bin, prev); err != nil {
				undoMarker()
				return fmt.Errorf("keeping the running build for a rollback: %v", err)
			}
		}
		if err := os.Rename(tmp.Name(), bin); err != nil {
			undoMarker()
			return err
		}
	}
	syncDir(filepath.Dir(bin)) // the rename itself on disk
	return nil
}

// trialRecord is what the trial marker holds: when the trial began, a random part (so two
// trials are never mistaken for one, however coarse the clock), and the version on trial.
type trialRecord struct {
	Since   time.Time `json:"since"`
	ID      string    `json:"id"`
	Version string    `json:"version"`
}

// readTrial: bin's trial, and whether it's on one. A marker that can't be read still means a
// trial, begun when the file was written: the way back is kept. It has no version, so if that
// build is rolled back, the hub can't match the report to its update and shows its own guess.
func readTrial(bin string) (trialRecord, bool) {
	b, err := os.ReadFile(trialMarker(bin))
	if err != nil {
		return trialRecord{}, false
	}
	var t trialRecord
	if json.Unmarshal(b, &t) != nil || t.Since.IsZero() {
		if st, serr := os.Stat(trialMarker(bin)); serr == nil {
			t.Since = st.ModTime()
		}
	}
	return t, true
}

// trialSince: when bin's trial began (zero when it isn't on trial).
func trialSince(bin string) time.Time {
	t, _ := readTrial(bin)
	return t.Since
}

// trialID: which trial is running: the marker's contents, "" when none.
func trialID(bin string) string {
	b, _ := os.ReadFile(trialMarker(bin)) // none: no trial
	return strings.TrimSpace(string(b))
}

// cleanAside removes builds set aside by earlier updates, at a supervisor's start, when no build
// is on trial (a kept build is needed only during one). One still running is left for next time.
func cleanAside(bin string) {
	if fileExists(trialMarker(bin)) {
		return
	}
	olds, _ := filepath.Glob(bin + ".old-*")
	for _, f := range append(previousBuilds(bin), olds...) {
		_ = os.Remove(f)
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not possible on Windows, where it isn't needed
		d.Close()
	}
}

// previousBuilds: the builds kept to go back to, newest first. Normally just <bin>.prev; on
// Windows also .prev-<n> when an older one was still running at the time.
func previousBuilds(bin string) []string {
	list, _ := filepath.Glob(bin + ".prev*") // the pattern is valid
	slices.SortFunc(list, func(a, b string) int {
		sa, _ := os.Stat(a)
		sb, _ := os.Stat(b)
		if sa == nil || sb == nil {
			return 0
		}
		return sb.ModTime().Compare(sa.ModTime())
	})
	return list
}

// rollbackNote: left by a supervisor that put the proven build back, for the server to report.
func rollbackNote() string { return filepath.Join(nogtDir, "update-rolled-back") }

// takeRollbackNote: at a server's start, the reason its supervisor rolled an update back, if it
// did, which the server then reports to its hub like any failed update.
func takeRollbackNote() {
	b, err := os.ReadFile(rollbackNote())
	if err != nil {
		return
	}
	_ = os.Remove(rollbackNote()) // reported once
	var f fleet.Failure
	if err := json.Unmarshal(b, &f); err != nil || f.Why == "" {
		logf("a rollback note couldn't be read, so it isn't reported (%v): %.200q", err, b)
		return
	}
	updateErrMu.Lock()
	updateErr = f
	updateErrMu.Unlock()
}

// Each server keeps a note of its health for its supervisor, one per server (by pid), so a
// supervisor reads only its own server's: "healthy" once it serves or has reached its hub (and from
// then on); before that, what its latest attempt to reach the hub showed: "unreachable" (no
// connection at all: the network) or "failing" (anything else: maybe the build).
const (
	stateHealthy     = "healthy"
	stateUnreachable = "unreachable"
	stateFailing     = "failing"
)

func healthNote(pid int) string { return filepath.Join(nogtDir, "health", strconv.Itoa(pid)) }

// healthNoter writes this server's note, trying again next time if a write fails (on Windows a
// reader can briefly block it). Once healthy, the note stays healthy.
type healthNoter struct {
	mu      sync.Mutex
	healthy bool
}

func (h *healthNoter) note(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.healthy {
		return
	}
	if writeFileAtomic(healthNote(os.Getpid()), []byte(state)) == nil && state == stateHealthy {
		h.healthy = true
	}
}

func (h *healthNoter) isHealthy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.healthy
}

var serverHealth healthNoter

// clearHealth removes this server's note at its start: one left by a server with the same pid
// long ago (its supervisor killed before it could remove it) mustn't speak for this one.
func clearHealth() { _ = os.Remove(healthNote(os.Getpid())) }

func healthState(pid int) string {
	b, _ := os.ReadFile(healthNote(pid)) // none yet: neither healthy nor unreachable
	return strings.TrimSpace(string(b))
}

// probation is a supervisor's view of the build it starts servers from.
type probation struct {
	bin         string
	say         func(format string, a ...any)
	fails       int           // servers that failed while this build was on trial
	trial       string        // the trial these counts are for (trialID); a new one starts afresh
	awake       time.Duration // time on that trial with the machine awake (see tick)
	last        time.Time     // when tick last ran
	everHealthy bool          // a server of this build, started on its trial, has been healthy
	unreachable bool          // the last such server couldn't reach its hub: the network's fault
}

// onTrial: the build hasn't proven itself yet.
func (p *probation) onTrial() bool { return fileExists(trialMarker(p.bin)) }

// maxTickGap: the supervisor looks at least every 10 s; a longer gap is the machine asleep.
const maxTickGap = 30 * time.Second

// sync starts the counts afresh when a different build's trial has begun, and counts the time
// awake since the last look: each gap counts up to maxTickGap, so a machine that slept for hours
// adds only that. (This doesn't rely on the system clock stopping during sleep, which it doesn't
// everywhere.) It returns when the trial began.
func (p *probation) sync() time.Time {
	now := time.Now()
	if id := trialID(p.bin); id != p.trial {
		p.trial, p.awake, p.fails, p.everHealthy, p.unreachable = id, 0, 0, false, false
	} else if !p.last.IsZero() {
		p.awake += min(now.Sub(p.last), maxTickGap)
	}
	p.last = now
	return trialSince(p.bin)
}

// note takes in a server's latest health, if it started after the trial began.
func (p *probation) note(pid int, started time.Time) string {
	if started.Before(p.sync()) {
		return "" // the old build, still running: it says nothing about this one
	}
	state := healthState(pid)
	p.everHealthy = p.everHealthy || state == stateHealthy
	p.unreachable = state == stateUnreachable
	return state
}

// check is called while a server runs. Only a server started after the trial began counts: one
// from before it is the old build, still running. Such a server healthy at provenAfter proves the
// build: it's kept, and the builds kept for a rollback deleted. One that isn't healthy by
// unhealthyAfter, and isn't simply cut off from its hub, has failed: check says so, and the
// supervisor stops it.
func (p *probation) check(pid int, started time.Time, ran time.Duration) (failed bool) {
	if !p.onTrial() || started.Before(p.sync()) {
		return false
	}
	state := p.note(pid, started)
	if ran >= provenAfter && state == stateHealthy {
		_ = os.Remove(trialMarker(p.bin)) // if this fails, the next check tries again
		p.fails = 0
		for _, f := range previousBuilds(p.bin) {
			// On Windows one may still be running (a supervisor's own image): it goes at a later start.
			_ = os.Remove(f)
		}
		olds, _ := filepath.Glob(p.bin + ".old-*")
		for _, f := range olds {
			_ = os.Remove(f) // same
		}
		p.say("this build ran %v and is healthy: keeping it", provenAfter)
		return false
	}
	return ran >= unhealthyAfter && state != stateHealthy && state != stateUnreachable
}

// failedExit: whether a server's end counts against its build. A clean exit (after an update, say)
// and an environmental one don't; a crash does.
func failedExit(err error) bool {
	if err == nil {
		return false
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == exitEnvironment {
		return false
	}
	return true
}

// ended is called when a server ends; failed says whether that counts against its build. A build
// on trial is replaced by the proven one after quickFailures failures, or when it has been on
// trial for unhealthyAfter (machine awake) without ever being healthy, whatever its servers' ends
// (a build that exits cleanly at every start is as stuck as one that crashes). A joined machine
// cut off from its hub is given up to unreachableLimit: the network, not the build. ended
// reports a rollback.
func (p *probation) ended(pid int, started time.Time, failed bool) bool {
	if p.onTrial() {
		p.note(pid, started) // a server that got healthy between checks counts too
	}
	_ = os.Remove(healthNote(pid)) // that server's note, done with
	if !p.onTrial() {
		p.fails = 0
		return false
	}
	p.sync()
	if failed {
		p.fails++
	}
	stuck := !p.everHealthy && p.awake >= unhealthyAfter && (!p.unreachable || p.awake >= unreachableLimit)
	if p.fails < quickFailures && !stuck {
		return false
	}
	why := fmt.Sprintf("failed %d times on trial (crashed, hung, or never got healthy)", p.fails)
	if p.fails < quickFailures {
		why = fmt.Sprintf("never became healthy in %v", unhealthyAfter)
	}
	p.fails = 0
	prevs := previousBuilds(p.bin)
	if len(prevs) == 0 {
		p.say("this build %s, and there's no proven build to go back to", why)
		return false
	}
	var err error
	if runtime.GOOS == "windows" {
		// Not running: it just ended.
		_ = renameRetry(p.bin, fmt.Sprintf("%s.old-%d", p.bin, time.Now().UnixNano()))
		err = renameRetry(prevs[0], p.bin)
	} else {
		err = os.Rename(prevs[0], p.bin)
	}
	if err != nil {
		p.say("rolling back failed: %v", err)
		return false
	}
	syncDir(filepath.Dir(p.bin))
	rolled, _ := readTrial(p.bin)
	_ = os.Remove(trialMarker(p.bin)) // the build that's back is the proven one
	msg := fmt.Sprintf("the update failed: the new build %s, so the previous build was put back", why)
	note, _ := json.Marshal(fleet.Failure{Why: msg, At: time.Now().Unix(), Version: rolled.Version})
	_ = writeFileAtomic(rollbackNote(), note) // best effort: the log below has it too
	p.say("%s", msg)
	return true
}
