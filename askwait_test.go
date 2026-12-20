//go:build !windows

package main

// Phone answers through the hook (askwait.go): a hook that waits only while a phone is looking,
// hands the phone's answers to Claude, steps aside for a key at the terminal, and doesn't wait
// again soon after an Esc. A temporary file stands in for the terminal device: a key typed there
// is a newer access time.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func askSetup(t *testing.T) (tty, dev string, input json.RawMessage) {
	t.Helper()
	a, b, c, d := viewedFresh, askWaitFor, declineQuiet, askPoll
	t.Cleanup(func() {
		viewedFresh, askWaitFor, declineQuiet, askPoll = a, b, c, d
		os.RemoveAll(filepath.Join(nogtDir, "ask"))
	})
	viewed.Lock()
	viewed.at = map[string]time.Time{} // noteViewed touches at most every 2 s: start afresh
	viewed.Unlock()
	os.RemoveAll(filepath.Join(nogtDir, "ask"))
	tty = "ttys999"
	dev = filepath.Join(t.TempDir(), "tty")
	os.WriteFile(dev, nil, 0o600)
	old := time.Now().Add(-time.Minute)
	os.Chtimes(dev, old, old)
	input, _ = json.Marshal(askInput{Questions: testQs})
	return tty, dev, input
}

// wait runs the hook's wait in the background; done carries what it told Claude.
func wait(tty, dev string, input json.RawMessage) chan string {
	done := make(chan string, 1)
	go func() {
		var out bytes.Buffer
		waitForPhone(tty, dev, ",4242,", input, &out)
		done <- out.String()
	}()
	return done
}

func waitAsking(t *testing.T, tty string) {
	t.Helper()
	for range 100 {
		if _, ok := hookAsking(tty); ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the hook never started waiting")
}

func TestHookAnswersFromThePhone(t *testing.T) {
	tty, dev, input := askSetup(t)
	askWaitFor, askPoll = 5*time.Second, 10*time.Millisecond

	// Nobody looking on a phone: no wait, no decision; the prompt opens at the terminal.
	t0 := time.Now()
	if out := <-wait(tty, dev, input); out != "" || time.Since(t0) > time.Second {
		t.Errorf("not viewed: %q after %v", out, time.Since(t0))
	}

	// Looking: the hook waits, and the phone's answers become its decision.
	noteViewed(tty)
	done := wait(tty, dev, input)
	waitAsking(t, tty)
	if q, ok := hookAsking(tty); !ok || !strings.Contains(string(q.Questions), "Which toppings?") {
		t.Errorf("the waiting questions: %+v", q)
	}
	ok, err := handToHook(tty, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Blue"}}, {Text: "Medium"}, {Choose: []string{"Basil", "Cheese"}}}})
	if !ok || err != nil {
		t.Fatalf("handing over: %v %v", ok, err)
	}
	var got struct {
		Out struct {
			Decision string `json:"permissionDecision"`
			Input    struct {
				Questions []askQuestion     `json:"questions"`
				Answers   map[string]string `json:"answers"`
			} `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(<-done), &got); err != nil {
		t.Fatal(err)
	}
	a := got.Out.Input.Answers
	if got.Out.Decision != "allow" || len(got.Out.Input.Questions) != 3 || a["Which color?"] != "Blue" || a["Which size?"] != "Medium" || a["Which toppings?"] != "Cheese, Basil" {
		t.Errorf("the decision: %+v", got.Out)
	}
	if _, ok := hookAsking(tty); ok {
		t.Error("once answered, nothing waits")
	}

	// Cancel from the phone: declined, as a decision.
	done = wait(tty, dev, input)
	waitAsking(t, tty)
	handToHook(tty, testQs, answerReq{Cancel: true})
	if out := <-done; !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Errorf("cancel: %s", out)
	}

	// No hook waiting: the answers aren't handed anywhere (they're typed instead).
	if ok, _ := handToHook(tty, testQs, answerReq{Cancel: true}); ok {
		t.Error("nothing waiting: not handed over")
	}
}

func TestHookStepsAsideForTheTerminal(t *testing.T) {
	tty, dev, input := askSetup(t)
	askWaitFor, askPoll = 5*time.Second, 10*time.Millisecond

	// A key typed at the terminal: the wait ends with no decision.
	noteViewed(tty)
	done := wait(tty, dev, input)
	waitAsking(t, tty)
	now := time.Now()
	os.Chtimes(dev, now, now)
	select {
	case out := <-done:
		if out != "" {
			t.Errorf("released: %q", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a key at the terminal must end the wait")
	}

	// A wait whose hook is gone without an answer (Claude stopped it: Esc): no waiting for a while.
	stale, _ := json.Marshal(askingRec{Hook: 999999, Pids: ",4242,", Questions: input})
	os.WriteFile(askFile(tty, "asking"), stale, 0o600)
	viewed.Lock()
	delete(viewed.at, tty)
	viewed.Unlock()
	noteViewed(tty)
	t0 := time.Now()
	if out := <-wait(tty, dev, input); out != "" || time.Since(t0) > time.Second {
		t.Errorf("after an Esc, no wait: %q after %v", out, time.Since(t0))
	}

	// Timing out: no decision; the prompt opens at the terminal.
	os.Remove(askFile(tty, "declined"))
	askWaitFor = 100 * time.Millisecond
	if out := <-wait(tty, dev, input); out != "" {
		t.Errorf("timed out: %q", out)
	}
}

// The installer adds the second hook for Claude's questions, with its line, and recognizes it.
func TestAskHookInstalled(t *testing.T) {
	pre, _ := hookEntries()["PreToolUse"].([]any)
	var ask map[string]any
	for _, g := range pre {
		if m, _ := g.(map[string]any); m["matcher"] == askTool {
			ask = m["hooks"].([]any)[0].(map[string]any)
		}
	}
	if ask == nil || ask["statusMessage"] == nil || !isNogtHook(ask) {
		t.Fatalf("the questions' hook: %+v", pre)
	}
}

// The last input came from nogt: the hook holds even with no phone looking. Typed at the terminal
// since: it doesn't.
func TestHookHoldsAfterNogtsInput(t *testing.T) {
	tty, dev, input := askSetup(t)
	askWaitFor, askPoll = 5*time.Second, 10*time.Millisecond

	noteSent(tty) // nogt typed the message that led to the questions; the device's last input is older
	done := wait(tty, dev, input)
	waitAsking(t, tty)
	handToHook(tty, testQs, answerReq{Cancel: true})
	if out := <-done; !strings.Contains(out, "permissionDecision") {
		t.Errorf("after nogt's input, the hook holds: %q", out)
	}

	later := time.Now().Add(10 * time.Second) // then someone typed at the terminal
	os.Chtimes(dev, later, later)
	t0 := time.Now()
	if out := <-wait(tty, dev, input); out != "" || time.Since(t0) > time.Second {
		t.Errorf("typed at the terminal since: no hold: %q after %v", out, time.Since(t0))
	}
}
