package main

// Test harness. Every test runs against a throwaway home directory (never your real ~/.nogt),
// and the test binary doubles as a fake terminal driver: when NOGT_FAKE_DRIVER=1 it answers the
// driver contract (docs/design.md, "Drivers") instead of running tests, so driver code is tested end to end
// without any platform terminal.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/driver"
)

func TestMain(m *testing.M) {
	if os.Getenv("NOGT_FAKE_DRIVER") == "1" {
		os.Exit(fakeDriverMain(os.Args[1:]))
	}
	if os.Getenv("NOGT_RUN_MAIN") == "1" { // the test binary as nogt itself, to test a command end to end
		main()
		os.Exit(0)
	}
	// Nothing from the developer's own setup reaches the tests: no NOGT_* setting (NOGT_DIST, say,
	// would point the tests' cleanup at a real builds folder) and no personal git config.
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "NOGT_") {
			os.Unsetenv(k)
		}
	}
	dir, err := os.MkdirTemp("", "nogt-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", dir)
	os.Unsetenv("CLAUDE_CONFIG_DIR") // so no test can reach the developer's real Claude settings
	os.Unsetenv("CODEX_HOME")
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	useHome(dir)
	os.Setenv("NOGT_FAKE_DRIVER", "1") // inherited by the fake driver processes tests start
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// useHome points every nogt path at dir.
func useHome(dir string) {
	home = dir
	nogtDir = filepath.Join(dir, ".nogt")
	os.Setenv("NOGT_DB", filepath.Join(nogtDir, "nogt.db"))
	os.MkdirAll(nogtDir, 0o700)
}

// ---- fake driver ---------------------------------------------------------------

// The fake machine has two sessions. Input is appended to $NOGT_FAKE_LOG so tests can check
// exactly what a driver was asked to type.
const fakeTail = "⏺ Done. All tests pass.\n✻ Worked for 3s\n────────────\n❯ \n────────────\n  ? for shortcuts"

var fakeCaps = driver.Capabilities{Driver: "fake", Version: 1, Keys: []string{"1", "2", "Esc", "Return"}, Serve: true}

func fakeSessions(tail bool) []driver.Session {
	cwd := "/work/acme/app"
	if c := os.Getenv("NOGT_FAKE_CWD"); c != "" {
		cwd = c
	}
	s := []driver.Session{
		{ID: "tty1", Pid: 4242, Cwd: cwd, Title: "app", LastOutput: 1700000000},
		{ID: "tty2", Pid: 4343, Cwd: "/work/other", Title: "other"},
	}
	if tail {
		for i := range s {
			s[i].Tail = fakeTail
			if os.Getenv("NOGT_FAKE_ASKING") == s[i].ID { // this session shows a permission prompt
				s[i].Tail = " Do you want to proceed?\n ❯ 1. Yes\n   2. No"
			}
		}
	}
	return s
}

func fakeDispatch(cmd string, args []string, stdin string) (any, error) {
	logInput := func(line string) {
		if p := os.Getenv("NOGT_FAKE_LOG"); p != "" {
			f, _ := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
	known := func(id string) error {
		if id != "tty1" && id != "tty2" {
			return fmt.Errorf("no session %s", id)
		}
		return nil
	}
	switch cmd {
	case "capabilities":
		return fakeCaps, nil
	case "list":
		return fakeSessions(len(args) > 0 && args[0] == "--tail"), nil
	case "read":
		if err := known(args[0]); err != nil {
			return nil, err
		}
		return map[string]string{"text": fakeTail}, nil
	case "send":
		if err := known(args[0]); err != nil {
			return nil, err
		}
		logInput("send " + args[0] + " " + stdin)
		return map[string]bool{"ok": true}, nil
	case "keys":
		if err := known(args[0]); err != nil {
			return nil, err
		}
		for _, k := range args[1:] {
			if !allIn([]string{k}, fakeCaps.Keys) {
				return nil, fmt.Errorf("unsupported key %s", k)
			}
		}
		logInput("keys " + strings.Join(args, " "))
		return map[string]bool{"ok": true}, nil
	case "host":
		return hostInfo{Name: "fakebox", LanIP: "127.0.0.1"}, nil
	}
	return nil, fmt.Errorf("unknown command %q", cmd)
}

func fakeDriverMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage")
		return 1
	}
	if args[0] == "serve" {
		in := bufio.NewScanner(os.Stdin)
		in.Buffer(make([]byte, 1<<20), 16<<20)
		for in.Scan() {
			var req struct {
				ID    int      `json:"id"`
				Cmd   string   `json:"cmd"`
				Args  []string `json:"args"`
				Stdin string   `json:"stdin"`
			}
			json.Unmarshal(in.Bytes(), &req)
			if req.Cmd == "send" && os.Getenv("NOGT_FAKE_SEND_HANGS") != "" {
				fakeDispatch(req.Cmd, req.Args, req.Stdin) // typed, but never confirmed: like a slow Terminal
				time.Sleep(time.Hour)
			}
			res, err := fakeDispatch(req.Cmd, req.Args, req.Stdin)
			out := map[string]any{"id": req.ID, "ok": err == nil, "result": res}
			if err != nil {
				out["error"] = err.Error()
			}
			b, _ := json.Marshal(out)
			fmt.Println(string(b))
		}
		return 0
	}
	stdin := ""
	if args[0] == "send" {
		b, _ := bufioReadAll(os.Stdin)
		stdin = string(b)
	}
	res, err := fakeDispatch(args[0], args[1:], stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		return 1
	}
	b, _ := json.Marshal(res)
	fmt.Println(string(b))
	return 0
}

func bufioReadAll(f *os.File) ([]byte, error) {
	var out []byte
	r := bufio.NewReader(f)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil
		}
	}
}

// fakeDriver returns a Driver that runs this test binary as its driver process.
func fakeDriver(t *testing.T) *driver.Driver {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := driver.Open("fake", exe, driver.Options{Logf: logf})
	if err != nil {
		t.Fatalf("fake driver: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

// Unpacking drivers removes folders nobody has used for a day, and keeps one that's in use (an
// older nogt still running during an update); two unpackings at once both succeed.
func TestDriverFolders(t *testing.T) {
	root := filepath.Join(nogtDir, "drivers")
	stale, recent := filepath.Join(root, "embedded-000000000000"), filepath.Join(root, "embedded-111111111111")
	os.MkdirAll(stale, 0o755)
	os.MkdirAll(recent, 0o755)
	long := time.Now().Add(-48 * time.Hour)
	os.Chtimes(stale, long, long)
	defer os.RemoveAll(recent)
	var wg sync.WaitGroup
	dirs := make([]string, 4)
	for i := range dirs {
		wg.Go(func() {
			d, err := extractDrivers()
			if err != nil {
				t.Error(err)
			}
			dirs[i] = d
		})
	}
	wg.Wait()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a folder unused for two days should be gone: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("a folder in use must stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirs[0], "nogt-driver-terminal-app")); err != nil || dirs[0] != dirs[3] {
		t.Errorf("every unpacking should give the same complete folder: %v %v", dirs, err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "unpacking-*")); len(left) != 0 {
		t.Errorf("unpacking leftovers: %v", left)
	}
}

// mustDo sends req, failing the test (not panicking later on a nil response) if it can't.
func mustDo(t *testing.T, c *http.Client, req *http.Request) *http.Response {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// mustJSON decodes body into v, failing the test with the body if it isn't that JSON.
func mustJSON(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("not the JSON expected (%v): %.300s", err, body)
	}
}

// A running server keeps its drivers' folder marked as in use, so no other version prunes it.
func TestDriversStayMarkedInUse(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "embedded-abc")
	os.MkdirAll(dir, 0o755)
	long := time.Now().Add(-48 * time.Hour)
	os.Chtimes(dir, long, long)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go keepDriversInUse(ctx, filepath.Join(dir, "nogt-driver-x"))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := os.Stat(dir); time.Since(st.ModTime()) < time.Hour {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the folder of a running driver should be marked as in use")
}
