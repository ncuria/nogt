package driver

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// With FAKE_DRIVER=1 this test binary is a tiny driver: capabilities, and serve mode answering
// every request with its own pid.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_DRIVER") != "1" {
		os.Exit(m.Run())
	}
	switch os.Args[len(os.Args)-1] {
	case "capabilities":
		v := os.Getenv("FAKE_VERSION")
		if v == "" {
			v = "1"
		}
		fmt.Printf(`{"driver":"fake","version":%s,"serve":true}`+"\n", v)
	case "serve":
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var req struct {
				ID  int
				Cmd string
			}
			json.Unmarshal(sc.Bytes(), &req)
			if req.Cmd == "stall" || (req.Cmd == "read" && hung()) { // a driver that never confirms
				time.Sleep(time.Hour)
			}
			fmt.Printf(`{"id":%d,"ok":true,"result":%d}`+"\n", req.ID, os.Getpid())
		}
	default:
		if hung() && slices.Contains(os.Args, "read") {
			time.Sleep(time.Hour)
		}
		fmt.Println(os.Getpid())
	}
	os.Exit(0)
}

// hung: the fake terminal app has stopped answering reads (FAKE_HANG names a file that exists).
func hung() bool {
	_, err := os.Stat(os.Getenv("FAKE_HANG"))
	return os.Getenv("FAKE_HANG") != "" && err == nil
}

func fake(t *testing.T) *Driver {
	t.Setenv("FAKE_DRIVER", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := Open("fake", exe, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

// A serve process that dies is replaced on the next call.
func TestServeProcessThatDiesIsReplaced(t *testing.T) {
	d := fake(t)
	first, err := d.Call(nil, "list")
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.cmd.Process.Kill()
	d.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	second, err := d.Call(nil, "list")
	if err != nil {
		t.Fatalf("call after the serve process died: %v", err)
	}
	if string(first) == string(second) {
		t.Errorf("expected a new serve process, got the same pid %s", first)
	}
}

// A driver speaking another contract version is refused, not half-understood.
func TestOtherContractVersionIsRefused(t *testing.T) {
	t.Setenv("FAKE_DRIVER", "1")
	t.Setenv("FAKE_VERSION", "2")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open("fake", exe, Options{}); err == nil || !strings.Contains(err.Error(), "contract version 2") {
		t.Errorf("version 2 should be refused: %v", err)
	}
}

// Only reads are tried a second time. Any other command that a serve process didn't confirm may
// have happened already, so it's reported, not repeated through a one-shot process.
func TestOnlyReadsAreRetried(t *testing.T) {
	d := fake(t)
	d.Timeout = 300 * time.Millisecond
	if _, err := d.Call(nil, "stall"); err == nil || !strings.Contains(err.Error(), "check the screen") {
		t.Errorf("an unconfirmed command must not be retried: %v", err)
	}
	if _, err := d.Call(nil, "read", "x", "5"); err != nil {
		t.Errorf("a read should work again: %v", err)
	}
}

// While the terminal app doesn't answer, reads are paused, for a wait that doubles from minQuiet:
// no queue of requests piles up behind it. Other commands are still tried. A read that answers
// ends the pause. Each turn is logged.
func TestReadsPauseWhileTheAppDoesntAnswer(t *testing.T) {
	hang := filepath.Join(t.TempDir(), "hang")
	t.Setenv("FAKE_HANG", hang)
	t.Setenv("FAKE_DRIVER", "1")
	exe, _ := os.Executable()
	var mu sync.Mutex
	var logs []string
	d, err := Open("fake", exe, Options{Logf: func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	d.Timeout = 200 * time.Millisecond
	logged := func(s string) bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, s) })
	}

	os.WriteFile(hang, nil, 0o600)
	if _, err := d.Call(nil, "read", "x", "5"); err == nil || !timedOut(err) {
		t.Fatalf("a read the app doesn't answer: %v", err)
	}
	if d.quietFor != minQuiet || !logged("asking again in 30s") {
		t.Errorf("the first pause is %v: %v", d.quietFor, logs)
	}
	t0 := time.Now()
	if _, err := d.Call(nil, "list"); !errors.Is(err, errNotAnswering) || time.Since(t0) > 50*time.Millisecond {
		t.Errorf("during the pause, a read isn't sent: %v after %v", err, time.Since(t0))
	}
	if _, err := d.Call(nil, "keys", "x", "Esc"); err != nil {
		t.Errorf("anything else is still tried: %v", err)
	}

	d.quietUntil = time.Now() // the pause is over; the app still doesn't answer: it doubles
	d.Call(nil, "read", "x", "5")
	if d.quietFor != 2*minQuiet {
		t.Errorf("the second pause doubles: %v", d.quietFor)
	}
	for range 10 {
		d.quietUntil = time.Now()
		d.Call(nil, "read", "x", "5")
	}
	if d.quietFor != maxQuiet {
		t.Errorf("the pause stops growing at %v: %v", maxQuiet, d.quietFor)
	}

	os.Remove(hang) // the app answers again
	d.quietUntil = time.Now()
	if _, err := d.Call(nil, "read", "x", "5"); err != nil {
		t.Fatalf("once it answers: %v", err)
	}
	if d.quiet() || d.quietFor != 0 || !logged("answering again") {
		t.Errorf("an answer ends the pause: quiet=%v for=%v %v", d.quiet(), d.quietFor, logs)
	}
}
