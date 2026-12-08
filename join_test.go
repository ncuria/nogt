package main

// The fleet end to end: a hub and machines in-process, over the same pinned TLS they use for real.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// holding: the hub is holding a long-poll from this machine. takeovers: how many polls of it a newer one replaced.
func holding(hub *testServer, name string) bool {
	m := hub.sv.s.remoteMachine(name)
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.current != nil
}

func takeovers(hub *testServer, name string) int {
	m := hub.sv.s.remoteMachine(name)
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.takeovers
}

func machineList(t *testing.T, hub *testServer) map[string]Machine {
	t.Helper()
	_, body, _ := hub.do(t, "GET", "/api/machines", "", nil)
	var ms []Machine
	if err := json.Unmarshal([]byte(body), &ms); err != nil {
		t.Fatalf("machines: %v %s", err, body)
	}
	out := map[string]Machine{}
	for _, m := range ms {
		out[m.Name] = m
	}
	return out
}

// join connects a test machine to hub, for the rest of the test.
func join(t *testing.T, hub, m *testServer, name string) joinConfig {
	t.Helper()
	tok, err := mintJoinToken(name)
	if err != nil {
		t.Fatal(err)
	}
	cfg := joinConfig{Hub: hub.TLSURL, Token: tok, Pin: hub.sv.pin}
	if err := saveJoin(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.sv.runJoin(ctx, cfg); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the machine’s join loop didn’t stop with its test")
		}
	})
	return cfg
}

func TestJoinRoundTrip(t *testing.T) {
	defer os.Remove(joinTokensFile())
	defer os.Remove(joinFile())

	hub := newTestServer(t, "hub", false)
	m := newTestServer(t, "laptop-self", false) // the hub names it, whatever it calls itself
	m.sv.joinBackoff = 20 * time.Millisecond
	cfg := join(t, hub, m, "laptop")

	waitFor(t, "the machine online on the hub", 10*time.Second, func() bool { return machineList(t, hub)["laptop"].Online })
	if mc := machineList(t, hub)["laptop"]; mc.Version != version || len(mc.Keys) == 0 {
		t.Errorf("a machine must report its version and keys: %+v", mc)
	}
	waitFor(t, "the machine’s sessions on the hub", 5*time.Second, func() bool {
		_, body, _ := hub.do(t, "GET", "/api/sessions", "", nil)
		return strings.Contains(body, `"laptop:tty1"`)
	})

	// Commands travel over the long-poll and run against the machine's own checks.
	if code, body, _ := hub.do(t, "GET", "/api/tail?id=laptop:tty1&n=5", "", nil); code != 200 || !strings.Contains(body, "All tests pass") {
		t.Fatalf("tail through the hub: %d %s", code, body)
	}
	if code, body, _ := hub.do(t, "POST", "/api/keys", `{"id":"laptop:tty1","pid":4242,"keys":["F13"]}`, nil); code != 400 || !strings.Contains(body, "laptop") {
		t.Errorf("the machine must apply its own key list, and its 400 reach the page: %d %s", code, body)
	}
	if code, body, _ := hub.do(t, "POST", "/api/send", `{"id":"laptop:tty1","pid":999,"text":"hello"}`, nil); code != 409 {
		t.Errorf("the machine’s reused-terminal refusal must reach the page as 409: %d %s", code, body)
	}
	if res := m.sv.execLocal(context.Background(), fleet.Cmd{ID: 2, Method: "POST", Path: "/api/tail"}); res.Status != 405 || !json.Valid(res.Body) {
		t.Errorf("a plain-text answer must travel as JSON: %d %q", res.Status, res.Body)
	}
	if code, body, _ := hub.do(t, "POST", "/api/send", `{"id":"laptop:tty1","pid":4242,"text":"hello"}`, nil); code != 200 {
		t.Errorf("send through the hub: %d %s", code, body)
	}

	// Nothing the hub sends can change which hub this machine trusts: join.json is the machine's own.
	before, _ := os.ReadFile(joinFile())
	res := m.sv.execLocal(context.Background(), fleet.Cmd{ID: 1, Method: "POST", Path: "/api/join-token", Body: json.RawMessage(`{"machine":"elsewhere"}`)})
	if res.Status != 403 {
		t.Errorf("a hub command outside the allowed list: %d %s", res.Status, res.Body)
	}
	if after, _ := os.ReadFile(joinFile()); string(after) != string(before) || cfg.Hub != hub.TLSURL {
		t.Error("join.json must not change")
	}
}

// Machines only ever talk to the hub over TLS, to the key their join code names.
func TestMachineEndpointsNeedTLSAndToken(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	body := `{"proto":1,"hold":false}`
	post := func(c *http.Client, base, token, b string) (int, string) {
		req, _ := http.NewRequest("POST", base+"/api/machine/sync", strings.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if code, _ := post(machineClient(hub.sv.pin, 5*time.Second), hub.TLSURL, tok, body); code != 200 {
		t.Errorf("the right pin and token: %d", code)
	}
	if code, why := post(machineClient("not-the-pin", 5*time.Second), hub.TLSURL, tok, body); code != 0 || !strings.Contains(why, "doesn't match the pin") {
		t.Errorf("a wrong pin must not connect: %d %s", code, why)
	}
	if code, why := post(machineClient("", 5*time.Second), hub.TLSURL, tok, body); code != 0 || !strings.Contains(why, "certificate") {
		t.Errorf("no pin, self-signed certificate: must not connect: %d %s", code, why)
	}
	if code, _ := post(http.DefaultClient, hub.URL, tok, body); code != 403 {
		t.Errorf("plain HTTP from a machine must be refused: %d", code)
	}
	if code, _ := post(machineClient(hub.sv.pin, 5*time.Second), hub.TLSURL, "made-up", body); code != 401 {
		t.Errorf("an unknown join token: %d", code)
	}
	if code, out := post(machineClient(hub.sv.pin, 5*time.Second), hub.TLSURL, tok, `{"proto":99,"hold":false}`); code != 409 || !strings.Contains(out, "incompatible") {
		t.Errorf("another protocol version: %d %s", code, out)
	}
	// A report-only sync is answered at once.
	t0 := time.Now()
	if code, _ := post(machineClient(hub.sv.pin, 5*time.Second), hub.TLSURL, tok, body); code != 200 || time.Since(t0) > time.Second {
		t.Errorf("report-only sync: %d after %v", code, time.Since(t0))
	}
}

func TestPinnedClient(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer srv.Close()
	pin := pinOf(srv.Certificate())
	get := func(c *http.Client) error {
		resp, err := c.Get(srv.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get(machineClient(pin, 5*time.Second)); err != nil {
		t.Errorf("right pin: %v", err)
	}
	if err := get(machineClient("AAAA", 5*time.Second)); err == nil {
		t.Error("wrong pin must fail")
	}
	if err := get(machineClient("", 5*time.Second)); err == nil {
		t.Error("no pin and a self-signed certificate must fail")
	}
}

// One port: a TLS client reaches the TLS side, a plain client the plain side.
func TestSplitListener(t *testing.T) {
	hub := newTestServer(t, "hub", false)
	resp, err := http.Get(hub.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.TLS != nil || resp.StatusCode != 401 {
		t.Errorf("plain: %v %d", resp.TLS, resp.StatusCode)
	}
	resp, err = machineClient(hub.sv.pin, 5*time.Second).Get(hub.TLSURL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.TLS == nil || resp.StatusCode != 401 {
		t.Errorf("TLS: %v %d", resp.TLS, resp.StatusCode)
	}
	// A connection that never says anything is dropped, without holding up others.
	c, err := net.Dial("tcp", strings.TrimPrefix(hub.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if resp, err := http.Get(hub.URL + "/api/info"); err != nil {
		t.Errorf("a silent connection blocked others: %v", err)
	} else {
		resp.Body.Close()
	}
}

func TestJoinTokenNamesAndRevocation(t *testing.T) {
	hub := newTestServer(t, "hub", false)
	defer os.Remove(joinTokensFile())
	withBuilds(t, "9.9.9", strings.Repeat("e", 64))
	up := hub.stepUp(t)
	if code, body, _ := hub.do(t, "POST", "/api/join-token", `{"machine":"hub","platform":"linux-amd64"}`, up); code != 400 {
		t.Errorf("a machine named after the hub itself: %d %s", code, body)
	}
	if code, _, _ := hub.do(t, "POST", "/api/join-token", `{"machine":"laptop","platform":"plan9-386"}`, up); code != 400 {
		t.Errorf("an unknown platform: %d", code)
	}
	code, body, _ := hub.do(t, "POST", "/api/join-token", `{"machine":"laptop","platform":"linux-amd64"}`, up)
	if c, b, _ := hub.do(t, "POST", "/api/join-token", `{"machine":"Laptop","platform":"linux-amd64"}`, up); c != 400 || !strings.Contains(b, "named laptop already exists") {
		t.Errorf("a name differing only in case should be refused: %d %s", c, b)
	}
	var jt joinTokenAnswer
	mustJSON(t, body, &jt)
	if code != 200 || !strings.HasPrefix(jt.Code, "nj1.") || !strings.HasSuffix(jt.Code, "."+hub.sv.pin) || jt.Pin != hub.sv.pin ||
		jt.SHA256 != strings.Repeat("e", 64) || jt.ExpiresIn != 1800 || !strings.HasPrefix(jt.Setup, "/s/") || len(jt.Steps) != 4 {
		t.Fatalf("join code: %d %s", code, body)
	}
	// The new machine downloads its build without logging in, once.
	dl := downloadPath(t, jt.Steps)
	if code, got, _ := hub.do(t, "GET", dl, "", map[string]string{"no-cookie": ""}); code != 200 || got != "binary" {
		t.Errorf("the one-time download: %d %q", code, got)
	}
	if code, _, _ := hub.do(t, "GET", dl, "", map[string]string{"no-cookie": ""}); code != 403 {
		t.Errorf("the link must work only once: %d", code)
	}
	hub.sv.s.remoteFor("laptop") // as if it had connected
	listed := func() bool { return hub.sv.s.remoteMachine("laptop") != nil }
	if !listed() {
		t.Fatal("a machine with a join token is listed")
	}
	time.Sleep(10 * time.Millisecond) // a new mtime for the edit below
	os.WriteFile(joinTokensFile(), []byte(`{}`), 0o600)
	os.Chtimes(joinTokensFile(), time.Now(), time.Now().Add(time.Second))
	if listed() {
		t.Error("a revoked machine must drop off the list without a restart")
	}
	os.Remove(joinTokensFile())
	if hub.sv.joins.has("laptop") {
		t.Error("deleting the token file revokes everything")
	}
}

func TestMachineAddUsesHubInfo(t *testing.T) {
	defer os.Remove(hubFile())
	os.Remove(hubFile())
	if _, err := loadHubInfo(); err == nil {
		t.Fatal("no hub.json yet")
	}
	h := hubInfo{Machine: "studio", URL: "https://192.0.2.1:7420", Pin: "pinpin"}
	if err := saveHubInfo(h); err != nil {
		t.Fatal(err)
	}
	if got, err := loadHubInfo(); err != nil || got != h {
		t.Errorf("hub.json: %+v %v", got, err)
	}
	if nameFree("Studio", h.Machine) == nil {
		t.Error("the hub’s own name, in any case, is taken")
	}
}

// ---- updates, with a stand-in machine -------------------------------------------------------

// fakeMachine speaks the protocol by hand: it reports a version and platform, and records the
// commands it gets instead of running them (so no test ever swaps its own binary).
type fakeMachine struct {
	mu      sync.Mutex
	version string
	updErr  fleet.Failure
	got     []fleet.Cmd
}

func (f *fakeMachine) set(version string, updErr fleet.Failure) {
	f.mu.Lock()
	f.version, f.updErr = version, updErr
	f.mu.Unlock()
}

func (f *fakeMachine) commands() []fleet.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fleet.Cmd{}, f.got...)
}

func runFakeMachine(t *testing.T, hub *testServer, name, ver string, updErr fleet.Failure) *fakeMachine {
	t.Helper()
	tok, err := mintJoinToken(name)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeMachine{version: ver, updErr: updErr}
	c := machineClient(hub.sv.pin, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	post := func(path string, body any) []byte {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, "POST", hub.TLSURL+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := c.Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return out
	}
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			f.mu.Lock()
			req := fleet.SyncRequest{Proto: fleet.Proto, Hold: true, Version: f.version, OS: "linux", Arch: "amd64", UpdateErr: f.updErr, Supervised: true}
			f.mu.Unlock()
			var out struct{ Commands []fleet.Cmd }
			if json.Unmarshal(post("/api/machine/sync", req), &out) != nil {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			for _, cmd := range out.Commands {
				f.mu.Lock()
				f.got = append(f.got, cmd)
				f.mu.Unlock()
				post("/api/machine/results", map[string]any{"proto": fleet.Proto, "results": []fleet.Result{{ID: cmd.ID, Status: 200, Body: json.RawMessage(`{"ok":"updating"}`)}}})
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

func withBuilds(t *testing.T, version, sum string) {
	t.Helper()
	os.MkdirAll(distDir(), 0o700)
	t.Cleanup(func() { os.RemoveAll(distDir()) })
	os.WriteFile(filepath.Join(distDir(), "nogt-linux-amd64"), []byte("binary"), 0o600)
	os.WriteFile(filepath.Join(distDir(), "manifest.json"), []byte(`{"version":"`+version+`","files":{"nogt-linux-amd64":{"sha256":"`+sum+`","size":6}}}`), 0o600)
}

// An update: sent once (a second press while it's under way is refused), shown as under way on
// every device, failed when the machine reports a new error (and can be tried again), done when
// the machine comes back on the new version. The link it gets downloads the build once, over TLS.
func TestMachineUpdate(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	sum := strings.Repeat("b", 64)
	withBuilds(t, "9.9.9", sum)
	f := runFakeMachine(t, hub, "lan", "1.0.0", fleet.Failure{Why: "the update to 9.9.8 failed: disk full", At: 1, Version: "9.9.8"}) // an earlier update's
	waitFor(t, "the machine online", 5*time.Second, func() bool { return machineList(t, hub)["lan"].Online })
	if f := machineList(t, hub)["lan"].UpdateErr; !strings.Contains(f.Why, "disk full") || f.At != 1 {
		t.Errorf("the machine’s last update failure should be listed, with its time: %+v", f)
	}
	if code, body, _ := hub.do(t, "POST", "/api/machines/update", `{"machine":"lan"}`, nil); code != 200 {
		t.Fatalf("update: %d %s", code, body)
	}
	cmds := f.commands()
	if len(cmds) != 1 || cmds[0].Path != "/api/self-update" {
		t.Fatalf("commands: %+v", cmds)
	}
	var u updateReq
	json.Unmarshal(cmds[0].Body, &u)
	if u.SHA256 != sum || u.Version != "9.9.9" || !strings.HasPrefix(u.URL, "/api/machine/download/nogt-linux-amd64?dl=") {
		t.Fatalf("update request: %+v", u)
	}
	resp, err := machineClient(hub.sv.pin, 5*time.Second).Get(hub.TLSURL + u.URL)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "binary" {
		t.Errorf("download: %d %q", resp.StatusCode, b)
	}

	machine := func(ok func(Machine) bool) Machine {
		t.Helper()
		var m Machine
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if m = machineList(t, hub)["lan"]; ok(m) {
				break
			}
		}
		return m
	}
	if m := machine(func(m Machine) bool { return m.UpdatingTo != "" }); m.UpdatingTo != "9.9.9" || m.UpdatingSince == 0 || m.UpdatingUntil != m.UpdatingSince+int64(updateTimeout/time.Second) || m.UpdateFailed.Why != "" {
		t.Errorf("should show the update under way: %+v", m)
	}
	if code, _, _ := hub.do(t, "POST", "/api/machines/update", `{"machine":"lan"}`, nil); code != 409 {
		t.Errorf("a second update while one is under way: %d", code)
	}
	f.set("1.0.0", fleet.Failure{Why: "the update to 9.9.9 failed: Access is denied.", At: 2, Version: "9.9.9"})
	if m := machine(func(m Machine) bool { return m.UpdateFailed.Why != "" }); m.UpdatingTo != "" || !strings.Contains(m.UpdateFailed.Why, "Access is denied") || m.UpdateFailed.At != 2 {
		t.Errorf("should show the failure: %+v", m)
	}
	if code, body, _ := hub.do(t, "POST", "/api/machines/update", `{"machine":"lan"}`, nil); code != 200 {
		t.Fatalf("try again: %d %s", code, body)
	}
	f.set("9.9.9", fleet.Failure{})
	if m := machine(func(m Machine) bool { return m.Version == "9.9.9" }); m.UpdatingTo != "" || m.UpdateFailed.Why != "" {
		t.Errorf("should be done: %+v", m)
	}
}

// Update all: every machine that's behind, never one that's up to date. (This hub is made
// current so the test doesn't update its own binary.)
func TestUpdateAll(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	hub.sv.s.version = "9.9.9"
	withBuilds(t, "9.9.9", strings.Repeat("c", 64))
	ms := map[string]*fakeMachine{
		"old1":    runFakeMachine(t, hub, "old1", "1.0.0", fleet.Failure{}),
		"old2":    runFakeMachine(t, hub, "old2", "9.9.9-dev.1", fleet.Failure{}),
		"current": runFakeMachine(t, hub, "current", "9.9.9", fleet.Failure{}),
	}
	waitFor(t, "all three online", 5*time.Second, func() bool {
		l := machineList(t, hub)
		return l["old1"].Online && l["old2"].Online && l["current"].Online
	})
	code, body, _ := hub.do(t, "POST", "/api/machines/update-all", `{}`, nil)
	if code != 200 {
		t.Fatalf("update-all: %d %s", code, body)
	}
	for name, f := range ms {
		if got, want := len(f.commands()) > 0, name != "current"; got != want {
			t.Errorf("%s updated: %v (%s)", name, got, body)
		}
	}
}

// A hub that runs from a container image is updated by replacing the image, never from inside.
func TestContainerHubIsNotSelfUpdated(t *testing.T) {
	t.Setenv("NOGT_CONTAINER", "1")
	hub := newTestServer(t, "hub", false)
	withBuilds(t, "9.9.9", strings.Repeat("d", 64))
	if code, body, _ := hub.do(t, "POST", "/api/machines/update", `{"machine":"hub"}`, nil); code != 400 || !strings.Contains(body, "container image") {
		t.Errorf("update of a container hub: %d %s", code, body)
	}
	if !machineList(t, hub)["hub"].Container {
		t.Error("the machines list must say the hub runs from a container image")
	}
	if _, body, _ := hub.do(t, "POST", "/api/machines/update-all", `{}`, nil); !strings.Contains(body, "update the image") {
		t.Errorf("update-all must skip a container hub: %s", body)
	}
}

// A machine that reconnects (after a dropped connection the hub never noticed) takes over from its
// old long-poll: the old one answers at once with nothing, and commands go to the new one.
func TestNewLongPollSupersedesOld(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	c := machineClient(hub.sv.pin, 30*time.Second)
	type answer struct {
		cmds []fleet.Cmd
		at   time.Time
	}
	poll := func() chan answer {
		ch := make(chan answer, 1)
		go func() {
			req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(`{"proto":1,"hold":true}`))
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := c.Do(req)
			if err != nil {
				ch <- answer{}
				return
			}
			defer resp.Body.Close()
			var out struct{ Commands []fleet.Cmd }
			json.NewDecoder(resp.Body).Decode(&out)
			ch <- answer{out.Commands, time.Now()}
		}()
		return ch
	}
	old := poll()
	waitFor(t, "the hub to hold the first poll", 5*time.Second, func() bool { return holding(hub, "laptop") })
	fresh := poll()
	select {
	case a := <-old:
		if len(a.cmds) != 0 {
			t.Errorf("the superseded poll must not take commands: %+v", a.cmds)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the old poll should answer as soon as a new one arrives")
	}
	m := hub.sv.s.remoteMachine("laptop")
	go m.call("GET", "/api/tail?id=tty1&n=10", nil, 5*time.Second, nil) // queued while only the new poll waits
	select {
	case a := <-fresh:
		if len(a.cmds) != 1 || !strings.HasPrefix(a.cmds[0].Path, "/api/tail") {
			t.Errorf("the new poll should carry the command: %+v", a.cmds)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the new poll never got the command")
	}
}

type flakyListener struct {
	net.Listener
	fails int
}

func (f *flakyListener) Accept() (net.Conn, error) {
	if f.fails > 0 {
		f.fails--
		return nil, fmt.Errorf("accept: too many open files")
	}
	return f.Listener.Accept()
}

// A passing accept error (out of file descriptors, say) is waited out; the port stays up.
func TestSplitListenerSurvivesAcceptErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	split := newSplitListener(&flakyListener{Listener: ln, fails: 3})
	defer split.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "up") })}
	go srv.Serve(split.plain)
	defer srv.Close()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("after three accept errors: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "up" {
		t.Errorf("got %q", b)
	}
}

// Writes to one session queue up in order; past 64 waiting, the next is refused rather than lost.
func TestWriteQueueRefusesWhenFull(t *testing.T) {
	j := &joiner{wq: map[string]chan func(){}}
	release := make(chan struct{})
	var mu sync.Mutex
	var order []int
	started := make(chan struct{})
	if !j.inOrder("s", func() { close(started); <-release }) { // holds the queue
		t.Fatal("the first write must be accepted")
	}
	<-started // the worker has taken it, so the queue behind it is empty
	for i := 0; i < 64; i++ {
		i := i
		if !j.inOrder("s", func() { mu.Lock(); order = append(order, i); mu.Unlock() }) {
			t.Fatalf("write %d refused too early", i)
		}
	}
	if j.inOrder("s", func() {}) {
		t.Error("the 65th waiting write must be refused")
	}
	close(release)
	waitFor(t, "the queue to drain", 5*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 64 })
	for i, v := range order {
		if v != i {
			t.Fatalf("writes ran out of order: %v", order)
		}
	}
}

// Two copies of nogt with the same join code: each new poll takes over from the other's, so
// without a brake they'd trade places as fast as the network allows. The one that reads "taken
// over" backs off, and the hub flags the machine.
func TestTwoCopiesBackOff(t *testing.T) {
	defer os.Remove(joinTokensFile())
	defer os.Remove(joinFile())
	hub := newTestServer(t, "hub", false)
	a := newTestServer(t, "copy-a", false)
	b := newTestServer(t, "copy-b", false)
	a.sv.supersededWait, b.sv.supersededWait = 200*time.Millisecond, 200*time.Millisecond // per server: nothing to restore
	cfg := join(t, hub, a, "laptop")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.sv.runJoin(ctx, cfg); close(done) }()
	defer func() { cancel(); <-done }()

	hub.sv.s.touch() // someone is watching: short holds, the worst case for spinning
	t0 := time.Now()
	waitFor(t, "the machines list to flag two copies", 10*time.Second, func() bool {
		return strings.Contains(machineList(t, hub)["laptop"].Warning, "two places")
	})
	// Backing off, the copies take over from each other a few times a second at most; spinning
	// would be hundreds.
	if n, secs := takeovers(hub, "laptop"), time.Since(t0).Seconds(); float64(n) > 15*max(secs, 1) {
		t.Errorf("%d takeovers in %.1f s: the copies are spinning", n, secs)
	}
}

type joinTokenAnswer struct {
	Machine, Code, Pin, SHA256, Setup string
	ExpiresIn                         int `json:"expires_in"`
	Steps                             []joinStep
}

// downloadPath finds the one-time download path in the first step's command.
func downloadPath(t *testing.T, steps []joinStep) string {
	t.Helper()
	cmd := steps[0].Commands[0]
	i := strings.Index(cmd, "/api/machine/download/")
	if i < 0 {
		t.Fatalf("no download link in %q", cmd)
	}
	return strings.SplitN(cmd[i:], "'", 2)[0]
}

// The setup link: the new machine opens it without logging in, once, and its commands use the
// address it was opened with.
func TestSetupLink(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	withBuilds(t, "9.9.9", strings.Repeat("e", 64))
	os.WriteFile(filepath.Join(distDir(), "manifest.json"), []byte(`{"version":"9.9.9","files":{"nogt-windows-amd64.exe":{"sha256":"`+strings.Repeat("f", 64)+`","size":6}}}`), 0o600)
	up := hub.stepUp(t)
	c, body, _ := hub.do(t, "POST", "/api/join-token", `{"machine":"pc","platform":"windows-amd64"}`, up)
	if c != 200 {
		t.Fatalf("join code: %d %s", c, body)
	}
	var jt joinTokenAnswer
	mustJSON(t, body, &jt)
	none := map[string]string{"no-cookie": ""}
	if code, page, _ := hub.do(t, "GET", jt.Setup, "", none); code != 200 || !strings.Contains(page, "Set up this machine") {
		t.Fatalf("setup page: %d", code)
	}
	code := strings.TrimPrefix(jt.Setup, "/s/")
	// The new machine reaches the hub at another address: the commands follow it.
	req, _ := http.NewRequest("GET", hub.URL+"/api/setup/"+strings.ToUpper(code), nil)
	req.Host = "hub.example:7420"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Machine, Platform string
		Steps             []joinStep
	}
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != 200 || got.Machine != "pc" || len(got.Steps) != 4 {
		t.Fatalf("setup steps: %d %+v", resp.StatusCode, got)
	}
	all := ""
	for _, st := range got.Steps {
		all += strings.Join(st.Commands, "\n") + "\n"
	}
	if !strings.Contains(all, "http://hub.example:7420/api/machine/download/nogt-windows-amd64.exe?dl=") ||
		!strings.Contains(all, " join https://hub.example:7420 "+jt.Code) || !strings.Contains(all, strings.Repeat("F", 64)) {
		t.Errorf("the commands should use the address the setup link was opened with:\n%s", all)
	}
	if c, _, _ := hub.do(t, "GET", "/api/setup/"+code, "", none); c != 404 {
		t.Errorf("a setup link works once: %d", c)
	}
	// Typed without its dash (or with spaces), a code still works.
	_, body, _ = hub.do(t, "POST", "/api/join-token", `{"machine":"pc","platform":"windows-amd64"}`, up)
	mustJSON(t, body, &jt)
	typed := strings.ReplaceAll(strings.TrimPrefix(jt.Setup, "/s/"), "-", "")
	if c, _, _ := hub.do(t, "GET", "/api/setup/"+typed, "", none); c != 200 {
		t.Errorf("a setup code typed without its dash: %d", c)
	}
	if c, _, _ := hub.do(t, "GET", "/api/setup/zzzzz-zzzzz", "", none); c != 404 {
		t.Errorf("a made-up setup code: %d", c)
	}
}

// Commands from the hub run in-process, without TLS of their own: a machine that serves HTTPS
// only (--tls-dir) must not redirect them.
func TestInProcessCommandsAreNotRedirected(t *testing.T) {
	m := newTestServer(t, "laptop", false)
	m.sv.httpsOnly = true
	res := m.sv.execLocal(context.Background(), fleet.Cmd{ID: 1, Method: "GET", Path: "/api/tail?id=tty1&n=10"})
	if res.Status != 200 {
		t.Errorf("an in-process command on an HTTPS-only machine: %d %s", res.Status, res.Body)
	}
}

// One machine whose connection keeps dropping makes takeovers too, but never reads them (its old
// polls die with their connections), so it must not be reported as two copies.
func TestDroppingConnectionIsNotTwoCopies(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	poll := func(ctx context.Context) {
		c := machineClient(hub.sv.pin, 10*time.Second) // a connection of its own, as after a Wi-Fi drop
		req, _ := http.NewRequestWithContext(ctx, "POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(`{"proto":1,"hold":true}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		go c.Do(req)
	}
	// Three polls whose connections die without the hub seeing it (left open, unanswered here):
	// each new one takes over from the last.
	for i := 0; i < 3; i++ {
		before := takeovers(hub, "laptop")
		poll(ctx)
		waitFor(t, "the hub to hold the poll", 5*time.Second, func() bool { return holding(hub, "laptop") && (i == 0 || takeovers(hub, "laptop") > before) })
	}
	// One that hangs up properly frees its place: the next poll isn't a takeover.
	quit, stop := context.WithCancel(context.Background())
	before := takeovers(hub, "laptop")
	poll(quit)
	waitFor(t, "the hub to hold it", 5*time.Second, func() bool { return takeovers(hub, "laptop") > before })
	stop()
	waitFor(t, "the hub to notice it hung up", 5*time.Second, func() bool { return !holding(hub, "laptop") })
	before = takeovers(hub, "laptop")
	poll(ctx)
	waitFor(t, "the hub to hold the next poll", 5*time.Second, func() bool { return holding(hub, "laptop") })
	if takeovers(hub, "laptop") != before {
		t.Error("a poll after a clean hang-up is not a takeover")
	}
	mc := machineList(t, hub)["laptop"]
	if mc.Warning != "" {
		t.Errorf("a dropping connection was reported as two copies: %q", mc.Warning)
	}
	if mc.Reconnects < 2 {
		t.Errorf("the reconnects should be counted for the Machines page: %d", mc.Reconnects)
	}
}

// A command the person saw time out is gone: the machine's next poll doesn't bring it.
func TestTimedOutCommandIsWithdrawn(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	c := machineClient(hub.sv.pin, 10*time.Second)
	sync := func(body string) []fleet.Cmd {
		req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Commands []fleet.Cmd }
		json.NewDecoder(resp.Body).Decode(&out)
		return out.Commands
	}
	sync(`{"proto":1,"hold":false}`) // online, but not polling (its lid is closing, say)
	m := hub.sv.s.remoteMachine("laptop")
	err := m.call("POST", "/api/keys", map[string]any{"id": "tty1", "pid": 4242, "keys": []string{"1"}}, 200*time.Millisecond, nil)
	var he httpError
	if !errors.As(err, &he) || he.code != http.StatusGatewayTimeout {
		t.Fatalf("a machine that doesn’t answer in time is a 504: %v", err)
	}
	hub.sv.s.touch() // short holds, so the poll below returns quickly
	if cmds := sync(`{"proto":1,"hold":true}`); len(cmds) != 0 {
		t.Errorf("a timed-out command reached the machine later: %+v", cmds)
	}
}

// A command that waited on the machine past the hub's wait is refused, not run late.
func TestLateCommandIsNotRun(t *testing.T) {
	m := newTestServer(t, "laptop", false)
	results := make(chan fleet.Result, 1)
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Results []fleet.Result }
		json.NewDecoder(r.Body).Decode(&b)
		for _, res := range b.Results {
			results <- res
		}
		io.WriteString(w, "{}")
	}))
	defer fakeHub.Close()
	j := &joiner{sv: m.sv, cfg: joinConfig{Hub: fakeHub.URL, Token: "t"}, short: fakeHub.Client(), long: fakeHub.Client(),
		reads: make(chan struct{}, 4), wq: map[string]chan func(){}}
	j.excl.Lock() // an update is running: the send has to wait
	j.start(context.Background(), fleet.Cmd{ID: 7, Method: "POST", Path: "/api/send", Body: json.RawMessage(`{"id":"tty1","pid":4242,"text":"late"}`), TTLms: 50})
	time.Sleep(150 * time.Millisecond)
	j.excl.Unlock()
	select {
	case res := <-results:
		if res.ID != 7 || res.Status != 410 {
			t.Errorf("a late command: %d %s", res.Status, res.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer for the late command")
	}
	if b, _ := os.ReadFile(m.log); strings.Contains(string(b), "late") {
		t.Error("the late text was typed")
	}
}

// A machine that nothing would restart (plain `nogt join`, no `nogt run` or service) isn't sent
// an update: it would exit and stay down. The hub, not the page, decides who's behind.
func TestUnsupervisedMachineIsNotUpdated(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	hub.sv.s.version = "9.9.9"
	withBuilds(t, "9.9.9", strings.Repeat("c", 64))
	tok, _ := mintJoinToken("desk")
	req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync",
		strings.NewReader(`{"proto":1,"hold":false,"version":"1.0.0","os":"linux","arch":"amd64","supervised":false}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := machineClient(hub.sv.pin, 5*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	m := machineList(t, hub)["desk"]
	if !m.Behind || !m.Unsupervised {
		t.Errorf("the machines list: %+v", m)
	}
	if code, body, _ := hub.do(t, "POST", "/api/machines/update", `{"machine":"desk"}`, nil); code != 400 || !strings.Contains(body, "nothing would restart it") {
		t.Errorf("updating an unsupervised machine: %d %s", code, body)
	}
	if _, body, _ := hub.do(t, "POST", "/api/machines/update-all", `{}`, nil); !strings.Contains(body, "skipped: desk isn’t running under nogt run") {
		t.Errorf("update-all should skip it: %s", body)
	}
}

// A session on a machine that has gone quiet is still listed, marked offline, and asking for it
// says the machine is offline, and for how long, not that the session is gone.
func TestOfflineMachineSaysSo(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(
		`{"proto":1,"hold":false,"sessions":[{"id":"laptop:tty1","local_id":"tty1","machine":"laptop","status":"needs_approval","preview":["last line"]}]}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := machineClient(hub.sv.pin, 10*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	m := hub.sv.s.remoteMachine("laptop")
	m.mu.Lock()
	m.lastSeen = time.Now().Add(-3*time.Minute - time.Second)
	m.mu.Unlock()
	hub.sv.s.invalidateMerged()

	list, err := hub.sv.s.get(0, false)
	var got *fleet.Session
	for i := range list {
		if list[i].ID == "laptop:tty1" {
			got = &list[i]
		}
	}
	if err != nil || got == nil || !got.Offline || got.Preview[0] != "last line" {
		t.Fatalf("an offline machine’s last sessions should stay listed, marked offline: %+v %v", list, err)
	}
	if got := pushTransitions(map[string]string{"laptop:tty1": "needs_approval"}, list, false); len(got) != 0 {
		t.Errorf("going offline must not notify: %+v", got)
	}

	code, body, _ := hub.do(t, "GET", "/api/tail?id=laptop:tty1&n=5", "", nil)
	if code != 503 || !strings.Contains(body, "laptop is offline (last seen 3 min ago)") {
		t.Errorf("tail on an offline machine: %d %s", code, body)
	}
	_, body, _ = hub.do(t, "GET", "/api/machines", "", nil)
	if !strings.Contains(body, `"error":"last seen 3 min ago"`) {
		t.Errorf("machines: %s", body)
	}
}

// A join-token file that can't be parsed (a hand edit with a typo, say) lets no machine in, rather
// than keep the tokens it had; removing a machine revokes it; and nothing is written over a damaged file.
func TestJoinTokensFailClosedAndRevoke(t *testing.T) {
	defer os.Remove(joinTokensFile())
	tok, err := mintJoinToken("laptop")
	if err != nil {
		t.Fatal(err)
	}
	var a joinAuth
	who := func(tok string) string { m, _ := a.machineFor(tok); return m }
	if who(tok) != "laptop" {
		t.Fatal("a fresh token should work")
	}
	b, _ := os.ReadFile(joinTokensFile())
	damaged := append(bytes.Clone(b[:len(b)-2]), ",}"...) // a trailing comma
	os.WriteFile(joinTokensFile(), damaged, 0o600)
	future := time.Now().Add(time.Second)
	os.Chtimes(joinTokensFile(), future, future)
	if got := who(tok); got != "" {
		t.Errorf("a damaged file must let nobody in, got %q", got)
	}
	if _, err := mintJoinToken("desk"); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("minting over a damaged file must be refused: %v", err)
	}
	os.WriteFile(joinTokensFile(), b, 0o600)
	future = future.Add(time.Second)
	os.Chtimes(joinTokensFile(), future, future)
	if who(tok) != "laptop" {
		t.Fatal("the repaired file should work again")
	}
	if err := removeJoinToken("laptop"); err != nil {
		t.Fatal(err)
	}
	if who(tok) != "" {
		t.Error("a removed machine must not get in")
	}
	if err := removeJoinToken("laptop"); err == nil {
		t.Error("removing a machine that isn’t there should say so")
	}
}

// A machine's first report after the hub starts is handed to the alert watcher once; later ones
// aren't first reports.
func TestFirstReportsAreTakenOnce(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	sync := func() {
		req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(
			`{"proto":1,"hold":false,"sessions":[{"local_id":"tty1","status":"needs_approval"}]}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := machineClient(hub.sv.pin, 5*time.Second).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	sync()
	if got := hub.sv.s.takeFirstReports(); len(got) != 1 || got[0].ID != "laptop:tty1" {
		t.Fatalf("the first report: %+v", got)
	}
	sync()
	if got := hub.sv.s.takeFirstReports(); len(got) != 0 {
		t.Errorf("taken once, and a later report isn’t a first: %+v", got)
	}
}

// The hub never downgrades itself, and a machine refuses a build that isn't newer and a second
// update while one is under way.
func TestUpdatesAreNewerOnlyAndOneAtATime(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	t.Setenv("NOGT_SUPERVISED", "1")
	was := version
	version = "9.9.9"
	defer func() { version = was }()
	os.MkdirAll(distDir(), 0o700)
	defer os.RemoveAll(distDir())
	file := buildName(runtime.GOOS, runtime.GOARCH)
	os.WriteFile(filepath.Join(distDir(), file), []byte("binary"), 0o600)
	os.WriteFile(filepath.Join(distDir(), "manifest.json"), []byte(`{"version":"1.0.0","files":{"`+file+`":{"sha256":"`+strings.Repeat("c", 64)+`","size":6}}}`), 0o600)
	if _, err := ts.sv.startUpdate("hub"); err == nil || !strings.Contains(err.Error(), "isn’t older") {
		t.Errorf("the hub must not downgrade itself: %v", err)
	}
	if ts.sv.s.anyUpdating() {
		t.Error("a refused update isn’t under way")
	}
	req := func(v string) (int, string) {
		code, body, _ := ts.do(t, "POST", "/api/self-update", `{"version":"`+v+`","sha256":"`+strings.Repeat("c", 64)+`","url":"/api/machine/download/x"}`, nil)
		return code, body
	}
	if code, body := req("9.9.9"); code != 409 || !strings.Contains(body, "not newer") {
		t.Errorf("the same version: %d %s", code, body)
	}
	if code, body := req("9.9.8"); code != 409 {
		t.Errorf("an older version: %d %s", code, body)
	}
	ts.sv.updating.Store(true)
	if code, body := req("10.0.0"); code != 409 || !strings.Contains(body, "already under way") {
		t.Errorf("a second update: %d %s", code, body)
	}
}

// A machine whose driver fails says so in its syncs, and the Machines list shows it.
func TestDriverErrorReachesTheMachinesList(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(`{"proto":1,"hold":false,"driver_error":"Terminal is not allowed"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	mustDo(t, machineClient(hub.sv.pin, 5*time.Second), req).Body.Close()
	if mc := machineList(t, hub)["laptop"]; !strings.Contains(mc.Error, "can’t list its sessions: Terminal is not allowed") {
		t.Errorf("machines list: %+v", mc)
	}
}

// A machine's first report that lands after the alert watcher read the list, but before it took
// the first reports, isn't announced: what was already waiting stays quiet.
func TestFirstReportBetweenListAndFirstsIsQuiet(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	tok, _ := mintJoinToken("laptop")
	prev, quiet := map[string]string{}, map[string]time.Time{}
	if _, err := hub.sv.alerts(prev, quiet, true); err != nil {
		t.Fatal(err)
	}
	betweenListAndFirsts = func() { // the machine reconnects at the worst moment, with a prompt waiting
		req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(
			`{"proto":1,"hold":false,"sessions":[{"local_id":"tty1","status":"needs_approval"}]}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		mustDo(t, machineClient(hub.sv.pin, 5*time.Second), req).Body.Close()
	}
	defer func() { betweenListAndFirsts = func() {} }()
	hub.sv.s.invalidateMerged()
	got, _ := hub.sv.alerts(prev, quiet, false)
	betweenListAndFirsts = func() {}
	hub.sv.s.invalidateMerged()
	more, _ := hub.sv.alerts(prev, quiet, false)
	if len(got)+len(more) != 0 {
		t.Errorf("a prompt already waiting when the machine reconnected was announced: %+v %+v", got, more)
	}
}

// The hub waits longer than a machine takes to roll back a build that never gets healthy, and a
// machine's own report of what happened replaces the hub's guess, even once the hub gave up.
func TestUpdateFailureIsTheMachinesWord(t *testing.T) {
	if updateTimeout <= unhealthyAfter {
		t.Fatalf("the hub gives up (%v) before a rollback can be reported (%v)", updateTimeout, unhealthyAfter)
	}
	u := &updateTracker{byMachine: map[string]*updateState{
		"laptop": {To: "2", Since: time.Now().Add(-updateTimeout - time.Second)},
	}}
	list := []Machine{{Name: "laptop", Version: "1"}}
	u.updateProgress(list)
	if !strings.Contains(list[0].UpdateFailed.Why, "no word") || list[0].UpdateFailed.Version != "2" {
		t.Fatalf("silent past the timeout: the hub's guess, about this update: %+v", list[0])
	}
	// A failure of another update (an earlier one, finishing late after a sleep) isn't this one's.
	earlier := fleet.Failure{Why: "the update failed: the new build failed 3 times on trial", At: 8, Version: "1.5"}
	list = []Machine{{Name: "laptop", Version: "1", UpdateErr: earlier}}
	u.updateProgress(list)
	if list[0].UpdateFailed == earlier {
		t.Errorf("another update’s failure must not be taken as this one’s: %+v", list[0].UpdateFailed)
	}
	rolledBack := fleet.Failure{Why: "the update failed: the new build never became healthy in 5m0s, so the previous build was put back", At: 9, Version: "2"}
	list = []Machine{{Name: "laptop", Version: "1", UpdateErr: rolledBack}}
	u.updateProgress(list)
	if list[0].UpdateFailed != rolledBack {
		t.Errorf("the machine’s own report must replace the guess: %+v", list[0].UpdateFailed)
	}
}

// A join code nobody has used stops working after joinCodeTTL, and drops off the machine list;
// one a machine has used keeps working.
func TestUnusedJoinCodesExpire(t *testing.T) {
	defer os.Remove(joinTokensFile())
	unused, _ := mintJoinToken("spare")
	used, _ := mintJoinToken("laptop")
	hub := newTestServer(t, "hub", false)
	sync := func(tok string) int {
		req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(`{"proto":1,"hold":false}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := machineClient(hub.sv.pin, 5*time.Second).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := sync(used); code != 200 {
		t.Fatalf("a fresh code works: %d", code)
	}
	recs, _ := readJoinTokens()
	if recs["laptop"].Expires != 0 || recs["spare"].Expires == 0 {
		t.Fatalf("a used code no longer expires; an unused one still does: %+v", recs)
	}
	// A day later (as if): both records' times set in the past.
	editJoinTokens(func(m map[string]joinRecord) error {
		r := m["spare"]
		r.Expires = time.Now().Add(-time.Minute).Unix()
		m["spare"] = r
		return nil
	})
	if code := sync(unused); code != 401 {
		t.Errorf("an expired unused code must be refused: %d", code)
	}
	if code := sync(used); code != 200 {
		t.Errorf("a used code keeps working: %d", code)
	}
	if _, listed := machineList(t, hub)["spare"]; listed {
		t.Error("a machine whose code expired unused isn’t listed")
	}
	mintJoinToken("other") // any edit drops expired codes from the file
	if recs, _ := readJoinTokens(); recs["spare"].Hash != "" {
		t.Errorf("an expired code should be dropped from the file: %+v", recs["spare"])
	}
}

// Removing a machine from the Machines page revokes its code and cuts it off at once: a long-poll
// it holds is answered, and it can't connect again. The hub can't remove itself.
func TestRemoveMachine(t *testing.T) {
	defer os.Remove(joinTokensFile())
	tok, _ := mintJoinToken("laptop")
	hub := newTestServer(t, "hub", false)
	up := hub.stepUp(t) // removing a machine is protected
	c := machineClient(hub.sv.pin, 30*time.Second)
	sync := func(hold bool) (int, time.Duration) {
		t0 := time.Now()
		req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(fmt.Sprintf(`{"proto":1,"hold":%v}`, hold)))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, time.Since(t0)
	}
	if code, _ := sync(false); code != 200 {
		t.Fatalf("joined: %d", code)
	}
	type answer struct {
		code int
		took time.Duration
	}
	held := make(chan answer, 1)
	go func() { c, d := sync(true); held <- answer{c, d} }()
	time.Sleep(300 * time.Millisecond) // the long-poll is now waiting on the hub
	if code, body, _ := hub.do(t, "POST", "/api/machines/remove", `{"machine":"laptop"}`, up); code != 200 {
		t.Fatalf("remove: %d %s", code, body)
	}
	select {
	case a := <-held:
		if a.took > 5*time.Second {
			t.Errorf("the held poll should end at once, took %v", a.took)
		}
		if a.code != 401 { // not "superseded", which would tell the machine a second copy took over
			t.Errorf("the held poll should end with 401, removed: %d", a.code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the held poll wasn’t answered: the machine is still connected")
	}
	if code, _ := sync(false); code != 401 {
		t.Errorf("a removed machine must not connect again: %d", code)
	}
	if _, listed := machineList(t, hub)["laptop"]; listed {
		t.Error("a removed machine isn’t listed")
	}
	if code, _, _ := hub.do(t, "POST", "/api/machines/remove", `{"machine":"laptop"}`, up); code != 404 {
		t.Errorf("removing it again: %d", code)
	}
	if code, _, _ := hub.do(t, "POST", "/api/machines/remove", `{"machine":"hub"}`, up); code != 400 {
		t.Errorf("the hub can’t remove itself: %d", code)
	}
}

// A machine whose join code hasn't been used yet is waiting to join, not offline: the list says
// when its code stops working, until it connects.
func TestWaitingToJoin(t *testing.T) {
	defer os.Remove(joinTokensFile())
	tok, _ := mintJoinToken("spare")
	hub := newTestServer(t, "hub", false)
	m := machineList(t, hub)["spare"]
	if m.CodeExpires == 0 || m.Error != "" || m.Online {
		t.Fatalf("waiting to join, with its code's end, and no 'offline' error: %+v", m)
	}
	req, _ := http.NewRequest("POST", hub.TLSURL+"/api/machine/sync", strings.NewReader(`{"proto":1,"hold":false}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := machineClient(hub.sv.pin, 5*time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if m := machineList(t, hub)["spare"]; m.CodeExpires != 0 || !m.Online {
		t.Errorf("once it has joined, its code doesn't end: %+v", m)
	}
}

// On a disk with coarse timestamps, a change in the same second as the last one leaves the file's
// time as it was, so the cache can't see it; the hub resets the cache after its own changes.
func TestJoinCacheResetAfterOwnChange(t *testing.T) {
	defer os.Remove(joinTokensFile())
	var a joinAuth
	mintJoinToken("first")
	if !a.has("first") {
		t.Fatal("a fresh code works")
	}
	st, _ := os.Stat(joinTokensFile())
	mintJoinToken("second")
	os.Chtimes(joinTokensFile(), st.ModTime(), st.ModTime()) // as if in the same (coarse) second
	if a.has("second") {
		t.Skip("this disk's cache saw the change anyway")
	}
	a.reset()
	if !a.has("second") {
		t.Error("after a reset, the cache must read the file again")
	}
}

// nogt join checks the code once before saving it: a code the hub accepts goes ahead; a code it
// doesn't, a pin that isn't the hub's key, a certificate that can't be verified, an address where
// nothing speaks TLS, or another protocol is refused at once; a hub it can't reach doesn't stop the join (the machine keeps
// trying, as offline).
func TestCheckJoin(t *testing.T) {
	defer os.Remove(joinTokensFile())
	tok, _ := mintJoinToken("laptop")
	hub := newTestServer(t, "hub", false)
	if ok, why := checkJoin(joinConfig{Hub: hub.TLSURL, Token: tok, Pin: hub.sv.pin}, 5*time.Second); !ok || why != "" {
		t.Errorf("a good code: %v %q", ok, why)
	}
	if ok, why := checkJoin(joinConfig{Hub: hub.TLSURL, Token: tok + "x", Pin: hub.sv.pin}, 5*time.Second); ok || !strings.Contains(why, "doesn't accept") {
		t.Errorf("a mistyped secret must be refused: %v %q", ok, why)
	}
	otherPin := strings.Repeat("A", len(hub.sv.pin))
	if ok, why := checkJoin(joinConfig{Hub: hub.TLSURL, Token: tok, Pin: otherPin}, 5*time.Second); ok || !strings.Contains(why, "isn't the hub") {
		t.Errorf("a mistyped pin must be refused: %v %q", ok, why)
	}
	if ok, why := checkJoin(joinConfig{Hub: hub.TLSURL, Token: tok}, 5*time.Second); ok || !strings.Contains(why, "certificate isn't valid") {
		t.Errorf("a certificate that can't be verified (no pin, self-signed) must be refused: %v %q", ok, why)
	}
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 409, incompatible) }))
	defer other.Close()
	if ok, why := checkJoin(joinConfig{Hub: other.URL, Token: tok, Pin: pinOf(other.Certificate())}, 5*time.Second); ok || !strings.Contains(why, "different versions of the protocol") {
		t.Errorf("a hub that speaks another protocol must be refused: %v %q", ok, why)
	}
	plain := httptest.NewServer(http.NotFoundHandler()) // the wrong port: a plain HTTP server
	defer plain.Close()
	if ok, why := checkJoin(joinConfig{Hub: "https://" + strings.TrimPrefix(plain.URL, "http://"), Token: tok, Pin: hub.sv.pin}, 5*time.Second); ok || !strings.Contains(why, "speaks TLS") {
		t.Errorf("an address where plain HTTP answers must be refused: %v %q", ok, why)
	}
	other2, _ := net.Listen("tcp", "127.0.0.1:0") // the wrong port: something that isn't HTTP at all
	defer other2.Close()
	go func() {
		for {
			c, err := other2.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("SSH-2.0-OpenSSH_9.9\r\n"))
			io.Copy(io.Discard, c) // until the client hangs up: closing first is an abort on Windows
			c.Close()
		}
	}()
	if ok, why := checkJoin(joinConfig{Hub: "https://" + other2.Addr().String(), Token: tok, Pin: hub.sv.pin}, 5*time.Second); ok || !strings.Contains(why, "speaks TLS") {
		t.Errorf("an address where something else answers must be refused: %v %q", ok, why)
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0") // a port with nothing behind it once closed
	gone := "https://" + l.Addr().String()
	l.Close()
	if ok, why := checkJoin(joinConfig{Hub: gone, Token: tok, Pin: hub.sv.pin}, 2*time.Second); !ok || !strings.Contains(why, "couldn't reach") {
		t.Errorf("an unreachable hub must not stop the join: %v %q", ok, why)
	}
}

// A new code for a machine that has already joined disconnects it, so the hub makes one only when
// the request says to replace it. A code that's still waiting to be used is simply replaced.
func TestJoinCodeForAJoinedMachine(t *testing.T) {
	defer os.Remove(joinTokensFile())
	hub := newTestServer(t, "hub", false)
	withBuilds(t, "9.9.9", strings.Repeat("e", 64))
	up := hub.stepUp(t)
	join := func(body string) (int, string) {
		code, out, _ := hub.do(t, "POST", "/api/join-token", body, up)
		return code, out
	}
	if code, _ := join(`{"machine":"laptop","platform":"linux-amd64"}`); code != 200 {
		t.Fatalf("a first code: %d", code)
	}
	if code, _ := join(`{"machine":"laptop","platform":"linux-amd64"}`); code != 200 {
		t.Errorf("an unused code is replaced without asking: %d", code)
	}
	tok, _ := mintJoinToken("laptop")
	markUsed("laptop", hashToken(tok))
	hub.sv.joins.reset()
	if code, body := join(`{"machine":"laptop","platform":"linux-amd64"}`); code != 409 || !strings.Contains(body, "already joined") {
		t.Errorf("a joined machine's code isn't replaced unasked: %d %s", code, body)
	}
	if !hub.sv.joins.has("laptop") || hub.sv.joins.expires("laptop") != 0 {
		t.Error("refused, so its code still works")
	}
	code, body := join(`{"machine":"laptop","platform":"linux-amd64","replace":true}`)
	if code != 200 || !strings.Contains(body, `"rejoin"`) || !strings.Contains(body, "~/.nogt/bin/nogt join https://") {
		t.Errorf("with replace, it's made, with the one command a machine already set up needs: %d %s", code, body)
	}
	// Made again (for another platform, say) before laptop used the new code: it's cut off already,
	// so no need to ask, and it still gets the one command.
	if code, body := join(`{"machine":"laptop","platform":"linux-amd64"}`); code != 200 || !strings.Contains(body, `"rejoin"`) {
		t.Errorf("replaced but not yet used: made without asking, with the rejoin step: %d %s", code, body)
	}
	if _, body := join(`{"machine":"desk","platform":"linux-amd64"}`); strings.Contains(body, `"rejoin"`) {
		t.Error("a new machine gets no rejoin step")
	}
}

// A joined nogt that's running says so, so nogt join hands it a new code instead of starting a
// second copy; once the code in join.json changes, a supervised one restarts to use it, and one
// started by hand doesn't.
func TestJoinFileHandover(t *testing.T) {
	defer os.Remove(joinFile())
	for _, sup := range []bool{true, false} {
		ts := newTestServer(t, "laptop", false)
		ts.sv.joinWatchEvery = 10 * time.Millisecond
		restarted := make(chan struct{}, 1)
		ts.sv.onRestart = func() { restarted <- struct{}{} }
		if sup {
			t.Setenv("NOGT_SUPERVISED", "1")
		} else {
			os.Unsetenv("NOGT_SUPERVISED")
		}
		old := joinConfig{Hub: "https://hub.example", Token: "old"}
		saveJoin(old)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { ts.sv.watchJoinFile(ctx, old); close(done) }()
		waitFor(t, "the running copy to say so", 5*time.Second, func() bool {
			r, ok := joinRunningHere()
			return ok && r.Pid == os.Getpid() && r.Supervised == sup
		})
		saveJoin(joinConfig{Hub: "https://hub.example", Token: "new"})
		select {
		case <-restarted:
			if !sup {
				t.Error("one started by hand isn't restarted")
			}
		case <-time.After(300 * time.Millisecond):
			if sup {
				t.Error("a supervised one restarts for the new code")
			}
		}
		cancel()
		<-done
		// Shortly, not at once: a subprocess the server starts meanwhile holds a copy of every open
		// file, the lock's included, from its fork until its exec.
		waitFor(t, "nothing to be running once it stops", 5*time.Second, func() bool {
			_, ok := joinRunningHere()
			return !ok
		})
	}
}
