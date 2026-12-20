//go:build !windows

package main

// Phone answers through the hook (macOS and Linux). When Claude asks its multiple-choice
// questions (AskUserQuestion) and the last input to the session came from nogt (or the session is
// open on a phone right now), nogt's second PreToolUse hook
// (`nogt hook --ask`) waits for the phone's answers and returns them to Claude, which then shows
// no prompt at all: no keys, no screen reading. Any key typed in that terminal releases the wait,
// and the prompt opens there as usual; so does a wait that times out. Measured on Claude Code
// 2.1.353 (design.md, "Phone answers through the hook").
//
// The hook and the machine's nogt are separate processes; they meet in ~/.nogt/ask/, one set of
// files per terminal (its tty name):
//   <tty>.viewed   touched when a phone reads that session's screen (noteViewed)
//   <tty>.sent     touched when nogt types into that terminal (noteSent): if nothing was typed
//                  there since, the last input was nogt's, so whoever sent it answers through nogt
//   <tty>.asking   a waiting hook: its process, its Claude's process chain, the questions
//   <tty>.answer   the phone's answers (or a cancel), written by /api/answer for the hook to return
//   <tty>.declined a wait ended by Esc at the terminal (Claude declined and stopped the hook):
//                  no waiting for that terminal again for a while, so asking again doesn't repeat it

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var (
	viewedFresh  = 8 * time.Second        // a phone read the screen this recently: someone's looking
	sentGrace    = 3 * time.Second        // nogt's own typing registers as input up to this long after it's noted
	askWaitFor   = 2 * time.Minute        // the longest a hook holds Claude for the phone
	declineQuiet = 5 * time.Minute        // after an Esc, no waiting for that terminal for this long
	askPoll      = 200 * time.Millisecond // how often a waiting hook looks for an answer or a key
)

var ttyNameRe = regexp.MustCompile(`^tty[\w.]{1,16}$`)

func askFile(tty, ext string) string { return filepath.Join(nogtDir, "ask", tty+"."+ext) }

type askingRec struct {
	Hook      int             `json:"hook"` // the waiting hook's process
	Pids      string          `json:"pids"` // its process chain (",hook,…,claude,"), as hook events keep it
	Questions json.RawMessage `json:"questions"`
	Started   int64           `json:"started"`
}

type answerRec struct {
	Answers map[string]string `json:"answers,omitempty"` // question text -> label (several joined with ", ") or typed text
	Cancel  bool              `json:"cancel,omitempty"`
}

var viewed = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

// noteViewed: a phone just read this session's screen. Touched at most every 2 s.
func noteViewed(local string) {
	if !ttyNameRe.MatchString(local) {
		return
	}
	viewed.Lock()
	if time.Since(viewed.at[local]) < 2*time.Second {
		viewed.Unlock()
		return
	}
	viewed.at[local] = time.Now()
	viewed.Unlock()
	p := askFile(local, "viewed")
	now := time.Now()
	if os.Chtimes(p, now, now) != nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, nil, 0o600)
	}
}

// noteSent: nogt just typed into this terminal (a message or keys).
func noteSent(local string) {
	if !ttyNameRe.MatchString(local) {
		return
	}
	p := askFile(local, "sent")
	now := time.Now()
	if os.Chtimes(p, now, now) != nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, nil, 0o600)
	}
}

// lastInputFromNogt: nothing was typed at the terminal (dev) since nogt last typed into it.
func lastInputFromNogt(tty, dev string) bool {
	st, err := os.Stat(askFile(tty, "sent"))
	if err != nil {
		return false
	}
	in := lastInput(dev)
	return !in.IsZero() && !in.After(st.ModTime().Add(sentGrace))
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func fresh(path string, d time.Duration) bool {
	st, err := os.Stat(path)
	return err == nil && time.Since(st.ModTime()) < d
}

// lastInput: when the terminal last had input typed into it (its device's access time).
func lastInput(dev string) time.Time {
	var st unix.Stat_t
	if unix.Stat(dev, &st) != nil {
		return time.Time{}
	}
	return time.Unix(st.Atim.Unix())
}

// askHook is `nogt hook --ask`: maybe wait for the phone's answers, and return them as the hook's
// decision. It never fails Claude: anything unexpected returns without deciding.
func askHook(r io.Reader, w io.Writer) {
	raw, err := io.ReadAll(io.LimitReader(r, maxAskInput+4096))
	if err != nil {
		return
	}
	var p struct {
		Event string          `json:"hook_event_name"`
		Tool  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Event != "PreToolUse" || p.Tool != askTool {
		return
	}
	pids, dev := ancestry(os.Getpid())
	tty := strings.TrimPrefix(dev, "/dev/")
	if !ttyNameRe.MatchString(tty) {
		return
	}
	strs := make([]string, len(pids))
	for i, x := range pids {
		strs[i] = fmt.Sprint(x)
	}
	waitForPhone(tty, dev, ","+strings.Join(strs, ",")+",", p.Input, w)
}

// waitForPhone holds Claude while the session is open on a phone, until the phone answers, a key
// is typed in the terminal (dev), or the wait runs out.
func waitForPhone(tty, dev, pids string, input json.RawMessage, w io.Writer) {
	asking, answer, declined := askFile(tty, "asking"), askFile(tty, "answer"), askFile(tty, "declined")
	// An earlier wait whose hook is gone without an answer: Claude stopped it (Esc declines).
	if b, err := os.ReadFile(asking); err == nil {
		var old askingRec
		if json.Unmarshal(b, &old) == nil && !alive(old.Hook) {
			_ = os.WriteFile(declined, nil, 0o600)
		}
		_ = os.Remove(asking)
	}
	if fresh(declined, declineQuiet) || !(lastInputFromNogt(tty, dev) || fresh(askFile(tty, "viewed"), viewedFresh)) {
		return // declined lately, or the last input was typed at the terminal and nobody's looking: the prompt opens there
	}
	var in askInput
	if json.Unmarshal(input, &in) != nil || len(in.Questions) == 0 {
		return
	}
	_ = os.Remove(answer) // none from before
	rec, _ := json.Marshal(askingRec{Hook: os.Getpid(), Pids: pids, Questions: input, Started: time.Now().Unix()})
	if writeFileAtomic(asking, rec) != nil {
		return
	}
	defer os.Remove(asking)
	typed := lastInput(dev)
	deadline := time.Now().Add(askWaitFor)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(answer); err == nil {
			_ = os.Remove(answer)
			var a answerRec
			if json.Unmarshal(b, &a) != nil {
				return
			}
			out := map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "allow",
				"updatedInput": map[string]any{"questions": in.Questions, "answers": a.Answers}}
			if a.Cancel {
				out = map[string]any{"hookEventName": "PreToolUse", "permissionDecision": "deny",
					"permissionDecisionReason": "The user declined to answer these questions (from nogt on their phone)."}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": out})
			return
		}
		if t := lastInput(dev); !typed.IsZero() && t.After(typed) {
			return // someone typed at the terminal: the prompt opens there
		}
		time.Sleep(askPoll)
	}
}

// hookAsking: the questions a hook is waiting on for this terminal, if one is (and still runs).
func hookAsking(local string) (askingRec, bool) {
	if !ttyNameRe.MatchString(local) {
		return askingRec{}, false
	}
	b, err := os.ReadFile(askFile(local, "asking"))
	var rec askingRec
	if err != nil || json.Unmarshal(b, &rec) != nil || !alive(rec.Hook) {
		return askingRec{}, false
	}
	return rec, true
}

// handToHook gives the phone's answers (or a cancel) to the hook waiting on this terminal, and
// waits for it to take them. ok is false when no hook is waiting: then they're typed instead.
func handToHook(local string, qs []askQuestion, req answerReq) (ok bool, err error) {
	rec, waiting := hookAsking(local)
	if !waiting {
		return false, nil
	}
	a := answerRec{Cancel: req.Cancel}
	if !req.Cancel {
		if err := checkAnswers(qs, req.Answers); err != nil {
			return true, err
		}
		a.Answers = map[string]string{}
		for i, q := range qs {
			if v := expected(q, req.Answers[i]); v != "Not answered" {
				a.Answers[q.Question] = v
			}
		}
	}
	b, _ := json.Marshal(a)
	if err := writeFileAtomic(askFile(local, "answer"), b); err != nil {
		return true, err
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(askFile(local, "answer")); os.IsNotExist(err) {
			return true, nil // the hook took them
		}
	}
	_ = os.Remove(askFile(local, "answer"))
	if !alive(rec.Hook) {
		return true, errors.New("the wait ended before the answers arrived (answered at the terminal?); nothing was sent")
	}
	return true, errors.New("the waiting hook didn't take the answers; nothing was sent")
}
