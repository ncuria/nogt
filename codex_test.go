package main

// Codex sessions beside Claude's: its hooks, installed in its own file; its events; its approval
// prompt on screen; the process walk from its hooks (measured on Codex CLI 0.179.0).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ncuria/nogt/internal/fleet"
)

func TestInstallCodexHooks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if os.Getenv("CODEX_HOME") != "" {
		t.Fatal("TestMain must clear CODEX_HOME before running hook tests")
	}
	cx := codexHooksFile()
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(cx)); os.RemoveAll(filepath.Join(home, ".claude")) })

	// No Codex here: no hooks.json is made.
	os.RemoveAll(filepath.Dir(cx))
	if err := installHooks(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cx); err == nil {
		t.Fatal("without ~/.codex, nothing is written for Codex")
	}

	// Codex, with a hook of its own: nogt's are added beside it (not on Windows, where Codex
	// takes another form of command and nogt doesn't follow Codex yet).
	os.MkdirAll(filepath.Dir(cx), 0o700)
	os.WriteFile(cx, []byte(`{"description": "mine", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "say done"}]}]}}`), 0o600)
	if err := installHooks(true); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if b, _ := os.ReadFile(cx); strings.Contains(string(b), "hook\"") {
			t.Errorf("no Codex hooks on Windows: %s", b)
		}
		return
	}
	read := func() (map[string]any, map[string]any) {
		var m map[string]any
		b, _ := os.ReadFile(cx)
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		h, _ := m["hooks"].(map[string]any)
		return m, h
	}
	m, hooks := read()
	if m["description"] != "mine" {
		t.Error("the file's other keys stay")
	}
	ours := func(e string) int { // nogt's hooks in an event's groups, as nogt itself recognizes them
		n := 0
		groups, _ := hooks[e].([]any)
		for _, g := range groups {
			hs, _ := g.(map[string]any)["hooks"].([]any)
			for _, h := range hs {
				if hm, _ := h.(map[string]any); isNogtCodexHook(hm) && hm["command"] == shellQuote(hookProgram())+" hook" {
					n++
				}
			}
		}
		return n
	}
	for _, e := range codexHookEventNames {
		if ours(e) != 1 {
			t.Errorf("%s: nogt's hook is missing: %s", e, asJSON(hooks[e]))
		}
	}
	if !strings.Contains(asJSON(hooks["Stop"]), "say done") {
		t.Error("Codex's own hook stays")
	}
	backups, _ := filepath.Glob(cx + ".bak-nogt-*")
	if len(backups) == 0 {
		t.Error("a backup first")
	}

	// Again: no duplicates. Then removed: only nogt's go.
	installHooks(true)
	if _, hooks = read(); ours("PreToolUse") != 1 {
		t.Errorf("installing twice doesn't duplicate: %s", asJSON(hooks["PreToolUse"]))
	}
	if err := installHooks(false); err != nil {
		t.Fatal(err)
	}
	if _, hooks = read(); len(hooks) != 1 || !strings.Contains(asJSON(hooks["Stop"]), "say done") {
		t.Errorf("after removing, only Codex's own hook: %s", asJSON(hooks))
	}
}

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestCodexHookRecognized(t *testing.T) {
	for _, p := range []string{"/a/b/nogt", "/it's here/nogt", `/Users/x y/.nogt/bin/nogt`} {
		if h := map[string]any{"command": shellQuote(p) + " hook"}; !isNogtCodexHook(h) {
			t.Errorf("%q is nogt's", h["command"])
		}
	}
	for _, c := range []string{
		"nogt-notify hook", "nogt hooks", "say done", "/a/nogtx hook",
		"echo audit && /usr/local/bin/nogt hook", "'echo' audit && '/my tools/nogt' hook",
	} {
		if isNogtCodexHook(map[string]any{"command": c}) {
			t.Errorf("%q isn't nogt's", c)
		}
	}
}

func TestCodexEvents(t *testing.T) {
	ev := func(event string) []hookEvent { return []hookEvent{{Event: event, Pids: ",7,", ID: 1}} }
	if st := hookStatus(7, ev("PermissionRequest")); st != fleet.StatusNeedsApproval {
		t.Errorf("PermissionRequest: %s", st)
	}
	if st := hookStatus(7, ev("Interrupt")); st != fleet.StatusIdle {
		t.Errorf("Interrupt: %s", st)
	}
}

// Codex's screens, as captured.
const (
	codexApproval = `• I’ll run the exact command you provided.
    ▸ Running echo nogt-codex-test > codex-test.txt
  Would you like to run the following command?
  Environment: local
  Reason: Allow the requested command to write codex-test.txt outside the read-only sandbox?
  $ echo nogt-codex-test > codex-test.txt
› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with ` + "`echo nogt-codex-test > codex-test.txt`" + ` (p)
  3. No, and tell Codex what to do differently (esc)
  Press enter to confirm or esc to cancel`
	codexWorking = `• I’ll run the exact command you provided.
• Working (4s • esc to interrupt)
──────────────────────────────────────────
› Ask Codex to do anything`
	codexIdle = `› Reply with only the word banana.
• banana
  Worked for 1s • 4:33 PM
──────────────────────────────────────────
› Ask Codex to do anything
──────────────────────────────────────────`
)

func TestCodexScreens(t *testing.T) {
	for screen, want := range map[string]string{codexApproval: fleet.StatusNeedsApproval, codexWorking: fleet.StatusRunning, codexIdle: fleet.StatusIdle} {
		if got := screenStatus(screen); got != want {
			t.Errorf("%s, not %s, for:\n%s", got, want, screen)
		}
	}
}

// A Codex hook runs under /bin/sh, whose parent is the native codex on the session's terminal:
// the walk stops there, as it does at claude.
func TestWalkAncestryCodex(t *testing.T) {
	type pr struct {
		ppid      int
		tty, name string
	}
	tree := map[int]pr{
		10: {1, "ttys025", "zsh"}, 20: {10, "ttys025", "codex"}, // codex in a tab
		30: {20, "??", "sh"}, 40: {30, "??", "nogt"}, // its hook
	}
	pids, tty := walkAncestry(40, func(pid int) (int, string, string, bool) {
		p, ok := tree[pid]
		return p.ppid, p.tty, p.name, ok
	})
	if !slices.Equal(pids, []int{40, 30, 20}) || tty != "/dev/ttys025" {
		t.Errorf("walk: %v %s", pids, tty)
	}
}
