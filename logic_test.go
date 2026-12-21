package main

// Pure logic: the parts that break silently (status, previews, grouping, guards, tokens).

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

func TestPreviewDropsInputBoxAndFooter(t *testing.T) {
	tail := "out1\n\nout2\n────\n❯ draft text\n────\n  ? for shortcuts"
	got := preview(tail, 5)
	if want := []string{"out1", "out2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("preview = %q, want %q", got, want)
	}
	labeled := "out1\n" + strings.Repeat("─", 40) + "\n❯ \n" + strings.Repeat("─", 30) + " feature-branch ─\n  ⏵⏵ auto mode on"
	if got := preview(labeled, 5); !reflect.DeepEqual(got, []string{"out1"}) {
		t.Fatalf("a rule carrying a label must still count: %q", got)
	}
	if isRule("── a short note about dashes ──") {
		t.Error("prose with a few dashes is not a rule")
	}
	if got := preview("a\nb\nc\nd", 2); !reflect.DeepEqual(got, []string{"c", "d"}) {
		t.Fatalf("no rules: preview = %q", got)
	}
	if got := preview("", 3); len(got) != 0 {
		t.Fatalf("empty: %q", got)
	}
	// A question Claude asks sits under a single rule, with no input box: it's the preview.
	// (Windows, as read from a real session: an older box above it, then the question.)
	rule := strings.Repeat("─", 40)
	asking := "> exit\n" + rule + "\nPS C:\\code\\p1> claude\n> Create hello.TXT\n\u25cf Write(hello.TXT)\n" + rule +
		"\n Create file\n hello.TXT\n Do you want to create hello.TXT?\n > 1. Yes\n   2. Yes, and switch to accept edits\n   3. No\n\n Esc to cancel \u00b7 Tab to amend"
	if got := preview(asking, 4); !reflect.DeepEqual(got, []string{" > 1. Yes", "   2. Yes, and switch to accept edits", "   3. No", " Esc to cancel \u00b7 Tab to amend"}) {
		t.Errorf("the question must be the preview: %q", got)
	}
}

func TestScreenStatus(t *testing.T) {
	cases := map[string]string{
		" Do you want to proceed?\n ❯ 1. Yes\n   2. No":                                 "needs_approval",
		"Do you want to see more?\n  1. maybe\n  2. not a menu":                         "idle",           // prose, no ❯ cursor
		" Do you want to proceed?\n   1. Yes\n ❯ 2. Yes, and don’t ask again\n   3. No": "needs_approval", // the cursor moved
		"✶ Thinking… (12s · esc to interrupt)":                                          "running",
		// Claude's question prompt: on macOS, and in a Windows console (win1, Claude Code 2.1.353).
		"Which color?\n❯ 1. Red\n  2. Green\n\nEnter to select · ↑/↓ to navigate · Esc to cancel":                                                                                     "waiting",
		" [ ] Bonus Q\n\nWhat is the hardest natural substance on Earth?\n\n> 1. Diamond\n     Crystallized carbon\n  2. Quartz\n\nEnter to select · ↑/↓ to navigate · Esc to cancel": "waiting",
		"Press enter to select a file, esc to cancel (from the docs)\n  1. not highlighted":                                                                                           "idle", // the hint quoted, no option highlighted
		"✻ Worked for 3s · done 10:00 AM": "idle",
		// Windows, where the console font has no ❯ (as read from a real session):
		" Do you want to create hello.TXT?\n > 1. Yes\n   2. Yes, and switch to accept edits (auto-approve file edits and common file commands) for this session (shift+tab)\n   3. No\n\n Esc to cancel · Tab to amend": "needs_approval",
		// A message typed into the input box isn't a menu, nor is a quoted list:
		"Do you want to know?\n> 1. first point":           "idle",
		"Do you want to see it?\n  text > 1. not a cursor": "idle",
	}
	for tail, want := range cases {
		if got := screenStatus(tail); got != want {
			t.Errorf("screenStatus(%q) = %s, want %s", tail, got, want)
		}
	}
}

func TestHookStatus(t *testing.T) {
	ev := func(id int64, event, detail string) hookEvent {
		return hookEvent{Event: event, Detail: detail, Pids: ",99,4242,1,", ID: id}
	}
	cases := []struct {
		name   string
		events []hookEvent
		want   string
	}{
		{"permission prompt", []hookEvent{ev(1, "Notification", "permission_prompt: Claude needs your permission")}, "needs_approval"},
		{"idle nudge is not needs-you", []hookEvent{ev(1, "Notification", "idle_prompt: Claude is waiting for your input")}, "done"},
		{"other notification", []hookEvent{ev(1, "Notification", "something else")}, "waiting"},
		{"newest wins", []hookEvent{ev(1, "Stop", ""), ev(2, "UserPromptSubmit", "")}, "running"},
		{"stop", []hookEvent{ev(5, "Stop", "")}, "done"},
	}
	for _, c := range cases {
		if got := hookStatus(4242, c.events); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if got := hookStatus(777, []hookEvent{ev(1, "Stop", "")}); got != "" {
		t.Errorf("pid not in chain should not match, got %q", got)
	}
	if got := hookStatus(42, []hookEvent{{Event: "Stop", Pids: ",4242,", ID: 1}}); got != "" {
		t.Errorf("pid 42 must not match 4242 (substring), got %q", got)
	}
}

func TestLastActive(t *testing.T) {
	const day = 86400
	now := int64(10 * day)
	// Idle for days, but the terminal redrew recently: the redraw doesn't count.
	if got := lastActive("idle", now-60, now-4*day, 0, 0); got != now-4*day {
		t.Errorf("idle redraw counted: %d", (now-got)/60)
	}
	// Running: output is real activity.
	if got := lastActive("running", now-5, now-3*day, 0, 0); got != now-5 {
		t.Errorf("running output ignored")
	}
	// Finished an hour after the last prompt: the hook (or having been seen running) counts.
	if got := lastActive("done", now-60, now-2*3600, now-3600, 0); got != now-3600 {
		t.Errorf("hook time ignored")
	}
	if got := lastActive("idle", now-60, now-2*3600, 0, now-1800); got != now-1800 {
		t.Errorf("seen-running time ignored")
	}
	ev := []hookEvent{{Pids: ",1,42,", TS: 100}, {Pids: ",1,42,", TS: 250}, {Pids: ",7,", TS: 900}}
	if lastHookTime(42, ev) != 250 || lastHookTime(4, ev) != 0 {
		t.Error("lastHookTime")
	}
}

func TestEscGate(t *testing.T) {
	var g escGate
	if err := g.check("a", []string{"Esc"}); err != nil {
		t.Fatal(err)
	}
	if err := g.check("a", []string{"Esc"}); err == nil {
		t.Error("second Esc within the gap must be refused (Esc Esc opens the rewind menu)")
	}
	if err := g.check("b", []string{"Esc"}); err != nil {
		t.Errorf("other session must be unaffected: %v", err)
	}
	if err := g.check("c", []string{"Esc", "Esc"}); err == nil {
		t.Error("two Escs in one request must be refused")
	}
	if err := g.check("a", []string{"1"}); err != nil {
		t.Errorf("non-Esc keys are not guarded: %v", err)
	}
}

func TestIDs(t *testing.T) {
	for _, ok := range []string{"desk:ttys014", "ttys014", "winbox:13176", "lin:%3", "a.b-c:x_y"} {
		if !idRe.MatchString(ok) {
			t.Errorf("%q should be a valid id", ok)
		}
	}
	for _, bad := range []string{"", "../x", "a:b:c", "a b", "x;rm"} {
		if idRe.MatchString(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestDownloadTokensAreSingleUse(t *testing.T) {
	var d dlTokens
	tok := d.mint("nogt-linux-amd64", updateLinkTTL)
	if d.use(tok, "nogt-windows-amd64.exe") {
		t.Error("token must be bound to its file")
	}
	if !d.use(tok, "nogt-linux-amd64") {
		t.Fatal("fresh token refused")
	}
	if d.use(tok, "nogt-linux-amd64") {
		t.Error("token must be single use")
	}
	if d.use("made-up", "nogt-linux-amd64") {
		t.Error("unknown token accepted")
	}
}

func TestJoinTokens(t *testing.T) {
	defer os.Remove(joinTokensFile())
	if _, err := mintJoinToken("bad name/../x"); err == nil {
		t.Error("bad machine name accepted")
	}
	tok, err := mintJoinToken("laptop")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(joinTokensFile())
	if strings.Contains(string(b), tok) {
		t.Error("join-tokens.json must store only a hash of the token")
	}
	var a joinAuth
	who := func(tok string) string { m, _ := a.machineFor(tok); return m }
	if got, first := a.machineFor(tok); got != "laptop" || !first {
		t.Errorf("machineFor = %q, first use %v", got, first)
	}
	if got := who(tok + "x"); got != "" {
		t.Errorf("wrong token matched %q", got)
	}
	tok2, _ := mintJoinToken("laptop") // re-minting replaces
	time.Sleep(10 * time.Millisecond)
	os.Chtimes(joinTokensFile(), time.Now(), time.Now().Add(time.Second))
	if who(tok) != "" || who(tok2) != "laptop" {
		t.Error("re-minting must replace the old token")
	}
}

func TestInstallHooks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	settings := filepath.Join(home, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o700)
	defer os.RemoveAll(filepath.Dir(settings))
	os.WriteFile(settings, []byte(`{"theme": "dark", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "say done"}]}]}}`), 0o600)

	if err := installHooks(true); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]any {
		var m map[string]any
		b, _ := os.ReadFile(settings)
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := read()
	if m["theme"] != "dark" {
		t.Error("other settings must be kept")
	}
	hooks := m["hooks"].(map[string]any)
	if len(hooks) != len(hookEventNames) {
		t.Errorf("events: %d, want %d", len(hooks), len(hookEventNames))
	}
	if stop := hooks["Stop"].([]any); len(stop) != 2 {
		t.Errorf("Stop must keep the existing hook and add nogt’s: %d entries", len(stop))
	}
	// The program and its argument, with no shell line to quote: the same with or without Git Bash.
	ours := hooks["Stop"].([]any)[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if ours["command"] != hookProgram() || !reflect.DeepEqual(ours["args"], []any{"hook"}) || ours["shell"] != nil {
		t.Errorf("nogt’s hook must be its program plus [\"hook\"]: %v", ours)
	}
	before, _ := os.ReadFile(settings)
	installHooks(true) // idempotent
	if after, _ := os.ReadFile(settings); string(after) != string(before) {
		t.Error("second install must change nothing")
	}
	if err := installHooks(false); err != nil {
		t.Fatal(err)
	}
	m = read()
	hooks = m["hooks"].(map[string]any)
	if len(hooks) != 1 || len(hooks["Stop"].([]any)) != 1 {
		t.Errorf("uninstall must leave only the user’s own hook: %v", hooks)
	}
	os.WriteFile(settings, []byte(`{oops`), 0o600)
	if err := installHooks(true); err == nil {
		t.Error("invalid JSON must be refused, not overwritten")
	}
}

func TestClaudeSettings(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got := claudeSettings(); got != filepath.Join(home, ".claude", "settings.json") {
		t.Errorf("default: %s", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "~/work-claude")
	if got := claudeSettings(); got != filepath.Join(home, "work-claude", "settings.json") {
		t.Errorf("~ path: %s", got)
	}
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if got := claudeSettings(); got != filepath.Join(dir, "settings.json") {
		t.Errorf("absolute: %s", got)
	}
	if err := installHooks(true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "settings.json")); err != nil || !strings.Contains(string(b), "nogt") {
		t.Errorf("hooks must go where Claude Code reads them: %v", err)
	}
}

func TestRecordHook(t *testing.T) {
	err := recordHook(strings.NewReader(`{"hook_event_name":"Notification","session_id":"s1","cwd":"/x",
		"notification_type":"permission_prompt","message":"Claude needs your permission"}`))
	if err != nil {
		t.Fatal(err)
	}
	evs := hookEvents()
	if len(evs) == 0 {
		t.Fatal("no events read back")
	}
	e := evs[len(evs)-1]
	if e.Event != "Notification" || !strings.HasPrefix(e.Detail, "permission_prompt: ") {
		t.Errorf("event = %+v", e)
	}
	if !strings.Contains(e.Pids, ","+itoa(os.Getpid())+",") {
		t.Errorf("pid chain %q must include the recording process", e.Pids)
	}
	if err := recordHook(strings.NewReader("not json")); err == nil {
		t.Error("garbage input must error (nogt hook still exits 0)")
	}
	var mode string
	if err := eventsDB.QueryRow(`pragma journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("the hook database should be in WAL mode: %q %v", mode, err)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestBuildName(t *testing.T) {
	if buildName("windows", "amd64") != "nogt-windows-amd64.exe" || buildName("darwin", "arm64") != "nogt-darwin-arm64" {
		t.Error("buildName")
	}
	for _, n := range []string{"nogt-darwin-arm64", "nogt-windows-amd64.exe"} {
		if !distName.MatchString(n) {
			t.Errorf("%s should be servable", n)
		}
	}
	for _, n := range []string{"../web-token", "manifest.json", "nogt-x"} {
		if distName.MatchString(n) {
			t.Errorf("%s must not be servable", n)
		}
	}
}

// Installing a build checks it, keeps the running one for a rollback, and never leaves the
// binary missing; a wrong checksum changes nothing.
func TestInstallBuild(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nogt")
	os.WriteFile(bin, []byte("old build"), 0o755)
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	if err := installBuild(bin, strings.NewReader("new build"), sum("something else"), "2"); err == nil {
		t.Fatal("a wrong checksum must be refused")
	}
	if b, _ := os.ReadFile(bin); string(b) != "old build" || len(previousBuilds(bin)) != 0 {
		t.Fatalf("a refused build must change nothing: %q %v", b, previousBuilds(bin))
	}
	if err := installBuild(bin, strings.NewReader("new build"), sum("new build"), "2"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "new build" {
		t.Errorf("installed: %q", b)
	}
	if p := previousBuilds(bin); len(p) != 1 {
		t.Fatalf("the previous build should be kept: %v", p)
	} else if b, _ := os.ReadFile(p[0]); string(b) != "old build" {
		t.Errorf("kept: %q", b)
	}
	if left, _ := filepath.Glob(bin + ".new-*"); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// The trial model. A build that keeps failing is rolled back, with a note for the hub; a build on
// trial for unhealthyAfter (awake) without ever being healthy is rolled back however its servers
// ended, unless it can't reach its hub, and then only for up to unreachableLimit; a later failure
// that isn't the network ends that excuse; only a server started after the trial began proves
// anything; a healthy build is kept, even where its predecessor can't be deleted; a second update
// during a trial keeps the last proven build and starts the counts afresh.
func TestProbation(t *testing.T) {
	defer os.Remove(rollbackNote())
	bin := filepath.Join(t.TempDir(), "nogt")
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	read := func() string { b, _ := os.ReadFile(bin); return string(b) }
	quiet := func(string, ...any) {}
	health := func(pid int, state string) {
		os.MkdirAll(filepath.Dir(healthNote(pid)), 0o700)
		os.WriteFile(healthNote(pid), []byte(state), 0o600)
	}
	install := func(content string) {
		t.Helper()
		if err := installBuild(bin, strings.NewReader(content), sum(content), content); err != nil {
			t.Fatal(err)
		}
	}
	onTrialFor := func(p *probation, d time.Duration) { p.sync(); p.awake = d } // as if the machine had been awake d on this trial

	os.WriteFile(bin, []byte("good"), 0o755)
	install("broken")
	p := &probation{bin: bin, say: quiet}
	now := time.Now()
	if !p.onTrial() {
		t.Fatal("a new build starts on trial")
	}
	if p.ended(1, now, false) || p.ended(1, now, failedExit(nil)) || p.ended(1, now, failedExit(exitWith(t, exitEnvironment))) {
		t.Fatal("early on, clean and environmental exits don't count against a build")
	}
	for i := 1; i < quickFailures; i++ {
		if p.ended(1, now, failedExit(exitWith(t, 1))) {
			t.Fatalf("rolled back after only %d failures", i)
		}
	}
	if !p.ended(1, now, true) || read() != "good" || p.onTrial() { // the last: a hung server the supervisor killed
		t.Fatalf("the broken build should have been rolled back: %q", read())
	}
	takeRollbackNote()
	if f := lastUpdateError(); !strings.Contains(f.Why, "previous build was put back") || f.At == 0 || f.Version != "broken" {
		t.Errorf("the hub should hear about it, and which build failed: %+v", lastUpdateError())
	}

	// A build that exits cleanly at every start is rolled back once it has been on trial for
	// unhealthyAfter and never healthy...
	install("exits cleanly")
	p = &probation{bin: bin, say: quiet}
	onTrialFor(p, unhealthyAfter+time.Second)
	if !p.ended(7, time.Now(), false) || read() != "good" {
		t.Fatalf("a build stuck on trial must go back however its servers ended: %q", read())
	}
	// ... but not while it simply can't reach its hub, up to unreachableLimit...
	install("waits for the hub")
	p = &probation{bin: bin, say: quiet}
	onTrialFor(p, unhealthyAfter+time.Second)
	health(8, stateUnreachable)
	if p.ended(8, time.Now(), false) || read() != "waits for the hub" {
		t.Errorf("an unreachable hub isn't the build's fault: %q", read())
	}
	health(8, stateUnreachable)
	onTrialFor(p, unreachableLimit+time.Second)
	if !p.ended(8, time.Now(), false) {
		t.Error("an unreachable hub excuses a build for unreachableLimit, not forever")
	}
	// ... and a later failure that isn't the network ends the excuse.
	install("waits, then fails")
	p = &probation{bin: bin, say: quiet}
	onTrialFor(p, unhealthyAfter+time.Second)
	health(9, stateUnreachable)
	p.ended(9, time.Now(), false)
	health(9, stateFailing)
	if !p.ended(9, time.Now(), false) || read() != "good" {
		t.Errorf("the latest failure decides: %q", read())
	}

	// The old server, started before the trial, can't prove the new build.
	install("also new")
	if prevs := previousBuilds(bin); len(prevs) != 1 {
		t.Fatalf("one proven build kept: %v", prevs)
	} else if b, _ := os.ReadFile(prevs[0]); string(b) != "good" {
		t.Errorf("the proven build must be the one kept, not the one on trial: %q", b)
	}
	p = &probation{bin: bin, say: quiet}
	health(4242, stateHealthy)
	if p.check(4242, time.Now().Add(-time.Hour), time.Hour); !p.onTrial() {
		t.Fatal("a server from before the trial must not prove the new build")
	}

	// Healthy at provenAfter: kept; its trial ends even if the proven one can't be deleted.
	os.Remove(previousBuilds(bin)[0])
	os.MkdirAll(filepath.Join(bin+".prev", "busy"), 0o700) // stands in for a .prev that's still running
	after := time.Now()
	if p.check(4242, after, time.Second); !p.onTrial() {
		t.Error("not proven after a second")
	}
	health(4243, "")
	if p.check(4243, after, provenAfter); !p.onTrial() {
		t.Error("another server's health doesn't prove this one")
	}
	p.check(4242, after, provenAfter)
	if p.onTrial() {
		t.Error("a build healthy at provenAfter is proven, whether or not .prev could be deleted")
	}
	for range quickFailures {
		if p.ended(4242, after, true) {
			t.Error("a proven build is never rolled back")
		}
	}
	if _, err := os.Stat(healthNote(4242)); err == nil {
		t.Error("a server's health note goes when it ends")
	}
	os.RemoveAll(bin + ".prev")

	// The counts start afresh for a new build: one failure of build 4 isn't its third.
	install("build 3")
	p = &probation{bin: bin, say: quiet}
	p.ended(1, time.Now(), true)
	p.ended(1, time.Now(), true)
	install("build 4") // a new trial, told apart by its marker, however coarse the clock
	if p.ended(1, time.Now(), true) {
		t.Error("build 4 rolled back on its first failure: the counts carried over")
	}
	// A server that got healthy between checks counts when it ends.
	health(5, stateHealthy)
	p.ended(5, time.Now(), false)
	if !p.everHealthy {
		t.Error("a healthy server noticed only at its end still counts")
	}
}

// exitWith: a real *exec.ExitError with this code.
func exitWith(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatal("expected an exit error")
	}
	return err
}

// selfPath resolves a link to the program, so updates and rollbacks act on the real file: the
// test binary is run through a link of its own, and must report the file the link points to.
func TestSelfPathResolvesLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links to programs need Developer Mode on Windows")
	}
	exe, _ := os.Executable()
	real, _ := filepath.EvalSymlinks(exe)
	link := filepath.Join(t.TempDir(), "nogt-link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command(link, "-test.run=^TestSelfPathHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "NOGT_FAKE_DRIVER=") // the test binary itself, not the fake driver
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "selfPath="+real+"\n") {
		t.Errorf("run through a link, selfPath should be the real file %s:\n%s", real, out)
	}
}

// TestSelfPathHelper prints selfPath, for TestSelfPathResolvesLinks; on its own it does nothing.
func TestSelfPathHelper(t *testing.T) {
	p, err := selfPath()
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("selfPath=%s\n", p)
}

func TestCmpVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.1.0", 0},
		{"0.1.0-dev.202611300525", "0.1.0-dev.202611300512", 1},
		{"0.1.0", "0.1.0-dev.202611300525", 1},
		{"0.10.0", "0.9.9", 1},
		{"0.1.1-dev.1", "0.1.0", 1},
		{"dev", "0.0.1-dev.1", -1},
		{"1.0.0", "dev", 1},
	} {
		if got := cmpVersion(c.a, c.b); got != c.want {
			t.Errorf("cmpVersion(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := cmpVersion(c.b, c.a); got != -c.want {
			t.Errorf("cmpVersion(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
}

func TestWalkAncestry(t *testing.T) {
	type pr struct {
		ppid      int
		tty, name string
	}
	tree := map[int]pr{
		10: {1, "ttys001", "zsh"}, 20: {10, "ttys001", "claude"}, // outer claude in a tab
		30: {20, "ttys001", "zsh"}, 40: {30, "ttys001", "claude"}, // claude -p run from its Bash tool
		50: {40, "??", "sh"}, 60: {50, "??", "nogt"}, // the inner claude's hook
		70: {20, "??", "sh"}, 80: {70, "??", "nogt"}, // the outer claude's hook
		90: {1, "", "node"}, 91: {90, "", "claude"}, 92: {91, "", "claude"}, 93: {92, "", "cmd.exe"}, 94: {93, "", "nogt.exe"}, // npx → node → node
	}
	walk := func(pid int) ([]int, string) {
		return walkAncestry(pid, func(p int) (int, string, string, bool) { x, ok := tree[p]; return x.ppid, x.tty, x.name, ok })
	}
	if pids, tty := walk(60); fmt.Sprint(pids) != "[60 50 40]" || tty != "/dev/ttys001" {
		t.Errorf("inner claude’s hook: %v %s (must stop at the inner claude)", pids, tty)
	}
	if pids, _ := walk(80); fmt.Sprint(pids) != "[80 70 20]" {
		t.Errorf("outer claude’s hook: %v", pids)
	}
	if pids, _ := walk(94); fmt.Sprint(pids) != "[94 93 92 91]" {
		t.Errorf("stacked claude processes count as one: %v", pids)
	}
}

func TestLoginLimiterPerAddress(t *testing.T) {
	var l limiter
	for i := 0; i < 10; i++ {
		if !l.allow("203.0.113.9") {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	if l.allow("203.0.113.9") {
		t.Error("the 11th attempt in a minute from one address must be refused")
	}
	if !l.allow("198.51.100.7") {
		t.Error("someone else’s attempts must not lock you out")
	}
	sv := &Server{behindProxy: true}
	r, _ := http.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.17.0.1:5555"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
	if ip := sv.clientIP(r); ip != "198.51.100.7" {
		t.Errorf("behind a proxy, use the entry the proxy added, not the client’s claim: %s", ip)
	}
	sv.behindProxy = false
	if ip := sv.clientIP(r); ip != "172.17.0.1" {
		t.Errorf("direct: %s", ip)
	}
}

func TestTrimLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	w, _ := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	defer w.Close()
	w.WriteString(strings.Repeat("old line\n", 200))
	trimLog(path, 100)
	w.WriteString("new line\n") // a writer that keeps its handle appends at the new end
	if b, _ := os.ReadFile(path); string(b) != "new line\n" {
		t.Errorf("after trimming: %q", b)
	}
	if b, _ := os.ReadFile(path + ".1"); len(b) != 9*200 {
		t.Errorf("previous log kept: %d bytes", len(b))
	}
	trimLog(path, 100) // under the limit: untouched
	if b, _ := os.ReadFile(path); string(b) != "new line\n" {
		t.Errorf("small log changed: %q", b)
	}
}

func TestPlainText(t *testing.T) {
	for in, want := range map[string]string{
		"hello\r\nworld\tok":        "hello\nworld\tok",
		"a\x1b[201~rm -rf ~\n":      "a[201~rm -rf ~\n", // can't end the bracketed paste
		"bell\x07 del\x7f c1\u009b": "bell del c1",
		"émoji 😀 stays":             "émoji 😀 stays",
	} {
		if got := plainText(in); got != want {
			t.Errorf("plainText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTildify(t *testing.T) {
	for in, want := range map[string]string{"/Users/me": "~", "/Users/me/x": "~/x", "/Users/me2/x": "/Users/me2/x", "/srv": "/srv", `C:\Users\me\x`: `C:\Users\me\x`} {
		if got := tildifyIn("/Users/me", in); got != want {
			t.Errorf("tildifyIn(%q) = %q, want %q", in, got, want)
		}
	}
	if got := tildifyIn(`C:\Users\me`, `C:\Users\me\x`); got != `~\x` {
		t.Errorf("Windows path: %q", got)
	}
}

func TestSessionLinkAndNames(t *testing.T) {
	if l := sessionLink(fleet.Session{ID: "mac:ttys003", Pid: 4321}); l != "/#/mac:ttys003@4321" {
		t.Errorf("link: %s", l)
	}
	for name, ok := range map[string]bool{"hub": false, "HUB": false, "laptop": true, "new": true} {
		if err := nameFree(name, "hub"); (err == nil) != ok {
			t.Errorf("nameFree(%q): %v", name, err)
		}
	}
}

func TestWithoutFlag(t *testing.T) {
	in := []string{"--port", "7420", "--acme-home", "/a", "-acme-home=/b", "--acme-home=/c", "-acme-home", "/d", "--join"}
	if got := strings.Join(withoutFlag(in, "acme-home"), " "); got != "--port 7420 --join" {
		t.Errorf("withoutFlag: %q", got)
	}
}

// No overall cap: attempts from many other addresses can't lock you out.
func TestLoginLimiterHasNoGlobalCap(t *testing.T) {
	var l limiter
	for i := 0; i < 500; i++ {
		l.allow(fmt.Sprintf("10.0.%d.%d", i/250, i%250)) // 500 different addresses
	}
	if !l.allow("203.0.113.9") {
		t.Error("someone else’s attempts, from however many addresses, must not lock you out")
	}
}

// The installer touches nogt's own commands and nothing else: not another hook sharing a group
// with nogt's, not a different program whose name starts with nogt, not the spelling of && in
// someone's command, and not a settings file that's a link into a dotfiles folder.
func TestInstallHooksLeavesOtherHooksAlone(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := filepath.Join(home, ".claude")
	os.MkdirAll(dir, 0o700)
	defer os.RemoveAll(dir)
	dotfiles := t.TempDir()
	real := filepath.Join(dotfiles, "settings.json")
	os.WriteFile(real, []byte(`{"hooks": {
	  "Stop": [{"hooks": [{"type": "command", "command": "say done && echo ok"}, {"type": "command", "command": "/opt/my tools/nogt", "args": ["hook"]}]}],
	  "Notification": [{"hooks": [{"type": "command", "command": "/opt/nogt-notify", "args": ["hook"]}]}]}}`), 0o600)
	link := filepath.Join(dir, "settings.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here:", err)
	}

	if err := installHooks(false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(real)
	got := string(b)
	if !strings.Contains(got, "say done && echo ok") {
		t.Errorf("another hook in nogt’s group must stay, with && as written:\n%s", got)
	}
	if strings.Contains(got, "/opt/my tools/nogt") {
		t.Errorf("nogt’s own command (quoted path) should be gone:\n%s", got)
	}
	if !strings.Contains(got, "nogt-notify") {
		t.Errorf("a different program’s hook must stay:\n%s", got)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the settings link must still be a link")
	}
	hook := func(prog string, args ...any) map[string]any {
		return map[string]any{"type": "command", "command": prog, "args": args}
	}
	for _, h := range []map[string]any{hook("nogt", "hook"), hook("/a/b/nogt", "hook"), hook(`C:\Users\x y\nogt.exe`, "hook"), hookFor("/it's/nogt")} {
		if !isNogtHook(h) {
			t.Errorf("%v is nogt’s", h)
		}
	}
	for _, h := range []map[string]any{hook("nogt-notify", "hook"), hook("/a/nogtx", "hook"), hook("nogt", "hooks"), hook("nogt"), hook("nogt", "hook", "x"),
		{"type": "command", "command": "nogt hook"}} { // a shell command line isn't what nogt writes
		if isNogtHook(h) {
			t.Errorf("%v isn’t nogt’s", h)
		}
	}
}

func TestMachineName(t *testing.T) {
	for host, want := range map[string]string{"Nick’s Mac": "Nick-s-Mac", "studio": "studio", "café-pc": "caf-pc", "": "machine", "...": "machine"} {
		if got, err := machineName("", host); err != nil || got != want {
			t.Errorf("from %q: %q %v, want %q", host, got, err, want)
		}
	}
	if _, err := machineName("Nick’s Mac", "x"); err == nil {
		t.Error("an invalid --machine must be refused, not changed")
	}
}

// A crash-safe write leaves the new content and no temporary files; a lock held by one taker is
// refused to another without waiting, and free again once released.
func TestWriteFileAtomicAndLocks(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.json")
	for _, s := range []string{"one", "two"} {
		if err := writeFileAtomic(p, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Errorf("content %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	lock := filepath.Join(dir, "x.lock")
	unlock, err := lockFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryLockFile(lock); !errors.Is(err, errLocked) {
		t.Errorf("a held lock should be refused: %v", err)
	}
	unlock()
	u2, err := tryLockFile(lock)
	if err != nil {
		t.Errorf("a released lock should be free: %v", err)
	} else {
		u2()
	}
}

// A hook never fails Claude: whatever it's given, and even when it can't record anything, it
// prints nothing and exits 0, quickly.
func TestHookAlwaysExitsZero(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	notADir := filepath.Join(t.TempDir(), "a-file")
	os.WriteFile(notADir, nil, 0o600) // so the database can't be made "inside" it
	for name, input := range map[string]string{"garbage": "not json at all", "empty": "", "huge field": `{"hook_event_name":"` + strings.Repeat("x", 1<<20) + `"}`} {
		cmd := exec.Command(exe, "hook")
		cmd.Env = append(os.Environ(), "NOGT_RUN_MAIN=1", "NOGT_FAKE_DRIVER=", "NOGT_DB="+filepath.Join(notADir, "nogt.db"))
		cmd.Stdin = strings.NewReader(input)
		t0 := time.Now()
		out, err := cmd.CombinedOutput()
		if err != nil || len(out) != 0 || time.Since(t0) > 5*time.Second {
			t.Errorf("%s: exit %v, output %q, took %v", name, err, out, time.Since(t0))
		}
	}
}

// The hub's key is made once and then always the same, even when two starts ask at once.
func TestHubKeyIsMadeOnce(t *testing.T) {
	os.Remove(selfKeyFile())
	defer os.Remove(selfKeyFile())
	keys := make([]*ecdsa.PrivateKey, 4)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Go(func() {
			k, err := hubKey()
			if err != nil {
				t.Error(err)
			}
			keys[i] = k
		})
	}
	wg.Wait()
	for _, k := range keys[1:] {
		if k == nil || !k.Equal(keys[0]) {
			t.Fatal("every start must get the same key")
		}
	}
	os.WriteFile(selfKeyFile(), []byte("not a key"), 0o600)
	if _, err := hubKey(); err == nil {
		t.Error("a damaged key file must be an error, not quietly replaced (machines pin the key)")
	}
	if _, err := parseECKey([]byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n")); err == nil {
		t.Error("garbage inside a PEM block must be refused")
	}
}

// The hook database works in a folder whose name looks like part of a URI, and the reader
// follows the file when it's replaced.
func TestHookDatabasePathsAndReplacement(t *testing.T) {
	name := "odd ?name# 100%"
	if runtime.GOOS == "windows" {
		name = "odd #name 100%" // Windows allows no ? in a file name
	}
	dir := filepath.Join(t.TempDir(), name)
	os.MkdirAll(dir, 0o700)
	t.Setenv("NOGT_DB", filepath.Join(dir, "nogt.db"))
	t.Cleanup(closeEvents) // before the folder is removed: Windows can't delete an open file
	event := `{"hook_event_name":"Stop","session_id":"s9","cwd":"/x"}`
	if err := recordHook(strings.NewReader(event)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nogt.db")); err != nil {
		t.Fatalf("the database should be where it was asked for: %v", err)
	}
	if len(hookEvents()) == 0 {
		t.Fatal("events should read back")
	}
	if runtime.GOOS == "windows" {
		return // a file that's open can't be deleted there, so it can't be replaced under the reader either
	}
	os.Remove(filepath.Join(dir, "nogt.db"))
	os.Remove(filepath.Join(dir, "nogt.db-wal"))
	os.Remove(filepath.Join(dir, "nogt.db-shm"))
	recordHook(strings.NewReader(`{"hook_event_name":"Notification","session_id":"s10","cwd":"/y"}`))
	got := hookEvents()
	if len(got) != 1 || got[0].SessionID != "s10" {
		t.Errorf("after the file was replaced, the reader should see the new one: %+v", got)
	}
}

func TestPsQuote(t *testing.T) {
	for in, want := range map[string]string{`C:\x`: `'C:\x'`, `O'Brien`: `'O''Brien'`, `O’Brien`: `'O’’Brien'`, `a‘b‛c`: `'a‘‘b‛‛c'`} {
		if got := psQuote(in); got != want {
			t.Errorf("psQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

// The installer keeps the settings file's permissions, and every run makes a backup of its own.
func TestInstallHooksKeepsModeAndBackups(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	path := claudeSettings()
	os.WriteFile(path, []byte(`{"theme":"dark"}`), 0o644)
	os.Chmod(path, 0o644)
	installHooks(true)
	installHooks(false)                                                                 // in the same second
	if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 { // Windows has no such bits
		t.Errorf("mode %v, want 0644 as it was", st.Mode().Perm())
	}
	baks, _ := filepath.Glob(path + ".bak-nogt-*")
	if len(baks) != 2 {
		t.Fatalf("two runs, two backups: %v", baks)
	}
	found := false
	for _, b := range baks {
		if c, _ := os.ReadFile(b); string(c) == `{"theme":"dark"}` {
			found = true
		}
	}
	if !found {
		t.Error("the backup of the original file must survive")
	}
}

// A failed install during a trial leaves that trial as it was, start time included.
func TestFailedInstallKeepsTheTrial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("on Windows the folder standing in the binary's way is renamed aside like the binary, so the switch doesn't fail this way")
	}
	bin := filepath.Join(t.TempDir(), "nogt")
	os.WriteFile(bin, []byte("good"), 0o755)
	h := sha256.Sum256([]byte("new"))
	if err := installBuild(bin, strings.NewReader("new"), hex.EncodeToString(h[:]), "2"); err != nil {
		t.Fatal(err)
	}
	began := trialID(bin)
	// The switch itself fails (a non-empty folder where the binary goes), after the marker was rewritten.
	os.Remove(bin)
	os.MkdirAll(filepath.Join(bin, "x"), 0o700)
	h2 := sha256.Sum256([]byte("other"))
	if err := installBuild(bin, strings.NewReader("other"), hex.EncodeToString(h2[:]), "3"); err == nil {
		t.Fatal("the switch should have failed")
	}
	if got := trialID(bin); got != began {
		t.Errorf("the trial changed from %q to %q", began, got)
	}
}

// Time on trial counts the machine awake: a gap between the supervisor's looks longer than
// maxTickGap is the machine asleep, and counts as maxTickGap.
func TestTrialCountsAwakeTime(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nogt")
	os.WriteFile(bin, []byte("old"), 0o755)
	h := sha256.Sum256([]byte("new"))
	if err := installBuild(bin, strings.NewReader("new"), hex.EncodeToString(h[:]), "2"); err != nil {
		t.Fatal(err)
	}
	p := &probation{bin: bin, say: func(string, ...any) {}}
	p.sync()
	p.last = time.Now().Add(-10 * time.Second) // awake, looking every 10 s
	p.sync()
	p.last = time.Now().Add(-8 * time.Hour) // then asleep all night
	p.sync()
	if p.awake < 10*time.Second || p.awake > 10*time.Second+maxTickGap+time.Second {
		t.Errorf("awake %v: the night should count as %v at most", p.awake, maxTickGap)
	}
}

// What a failed sync says about a build: the network, or a proxy saying the hub is down, isn't
// its fault; anything else may be.
func TestSyncFailure(t *testing.T) {
	dial := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	for _, c := range []struct {
		err    error
		status int
		want   string
	}{
		{dial, 0, stateUnreachable},
		{&net.DNSError{Err: "no such host"}, 0, stateUnreachable},
		{nil, 502, stateUnreachable},
		{nil, 503, stateUnreachable},
		{nil, 504, stateUnreachable},
		{nil, 401, stateUnreachable}, // removed, or its code expired: not the build's fault
		{nil, 409, stateFailing},
		{errors.New("x509: pin mismatch"), 0, stateFailing},
		{&net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, 0, stateFailing}, // a timeout waiting for an answer
	} {
		if got := syncFailure(c.err, c.status); got != c.want {
			t.Errorf("syncFailure(%v, %d) = %s, want %s", c.err, c.status, got, c.want)
		}
	}
}

// A rollback note that can't be read is removed and not reported (and logged, for the record).
func TestUnreadableRollbackNote(t *testing.T) {
	os.MkdirAll(filepath.Dir(rollbackNote()), 0o700)
	updateErrMu.Lock()
	before := updateErr
	updateErrMu.Unlock()
	os.WriteFile(rollbackNote(), []byte("not json"), 0o600)
	takeRollbackNote()
	if _, err := os.Stat(rollbackNote()); err == nil {
		t.Error("an unreadable note must be removed")
	}
	if lastUpdateError() != before {
		t.Errorf("an unreadable note must not be reported: %+v", lastUpdateError())
	}
}

// Removing hooks where Claude has no settings file changes nothing: it doesn't create one.
func TestUninstallHooksCreatesNoSettings(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "claude"))
	if err := installHooks(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(claudeSettings()); !os.IsNotExist(err) {
		t.Errorf("removing hooks must not create %s: %v", claudeSettings(), err)
	}
}
