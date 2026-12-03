package driver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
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
			if req.Cmd == "stall" { // a driver that never confirms
				time.Sleep(time.Hour)
			}
			fmt.Printf(`{"id":%d,"ok":true,"result":%d}`+"\n", req.ID, os.Getpid())
		}
	default:
		fmt.Println(os.Getpid())
	}
	os.Exit(0)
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
