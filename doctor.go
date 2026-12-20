package main

// `nogt doctor`: check this machine's driver step by step and print what it sees, so a new
// platform or machine can be debugged by pasting the output.

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ncuria/nogt/internal/driver"
)

func doctorMain(args []string) {
	f := parseServeFlags("doctor", args, nil)
	fmt.Printf("nogt %s on %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
	failed := 0 // doctor exits non-zero if any step failed, so a script (or the setup page) can tell
	step := func(name string, fn func() (string, error)) bool {
		t0 := time.Now()
		out, err := fn()
		ms := time.Since(t0).Milliseconds()
		if err != nil {
			failed++
			fmt.Printf("  FAIL %-14s %5d ms  %v\n", name, ms, err)
			return false
		}
		fmt.Printf("  ok   %-14s %5d ms  %s\n", name, ms, out)
		return true
	}
	var d *driver.Driver
	if !step("driver", func() (string, error) {
		var err error
		d, err = NewDriver(f.driver)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(d.Caps)
		return d.Path + " " + string(b), nil
	}) {
		os.Exit(1)
	}
	if d.Name == "none" {
		fmt.Println("This machine is hub-only (driver none): it has no terminals of its own, so there's nothing more to check here.")
		return
	}
	step("host", func() (string, error) {
		raw, err := d.Exec(nil, 10*time.Second, "host")
		return string(raw), err
	})
	var list []driver.Session
	step("list", func() (string, error) {
		raw, err := d.Exec(nil, 30*time.Second, "list", "--tail", "5")
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return "", fmt.Errorf("bad JSON: %v: %.300s", err, raw)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%d claude session(s)", len(list))
		for _, s := range list {
			fmt.Fprintf(&b, "\n         - id=%s pid=%d cwd=%q title=%q last_output=%d", s.ID, s.Pid, s.Cwd, s.Title, s.LastOutput)
		}
		return b.String(), nil
	})
	if len(list) > 0 { // one is enough to prove reading works
		s := list[0]
		step("read "+s.ID, func() (string, error) {
			raw, err := d.Exec(nil, 15*time.Second, "read", s.ID, "8")
			if err != nil {
				return "", err
			}
			var r struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return "", fmt.Errorf("the driver’s read answer: %v", err)
			}
			return "last lines:\n" + indent(r.Text), nil
		})
	}
	step("hooks", func() (string, error) { return hookDiag(list), nil })
	if d.Caps.Serve {
		step("serve mode", func() (string, error) {
			raw, err := d.CheckServe(15 * time.Second)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("answered (%d bytes)", len(raw)), nil
		})
	}
	fmt.Println("doctor does not send any input. To test typing, use the web UI on a throwaway session.")
	if failed > 0 {
		os.Exit(1)
	}
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "         | " + l
	}
	return strings.Join(lines, "\n")
}

// hookDiag: is Claude calling `nogt hook`, and do its events match the sessions the driver sees?
func hookDiag(list []driver.Session) string {
	var b strings.Builder
	b.WriteString(hookInstalls())
	path := hookDB()
	st, err := os.Stat(path)
	if err != nil {
		return "no hook database at " + path + ": Claude hasn’t run `nogt hook` here (run `nogt hook --install`, then use a session)"
	}
	fmt.Fprintf(&b, "%s (%d bytes, written %s ago)", path, st.Size(), time.Since(st.ModTime()).Round(time.Second))
	if e := hookError(); e != "" {
		fmt.Fprintf(&b, "\n         FAIL the hook's last event wasn't recorded: %s", e)
	}
	db, err := sql.Open("sqlite", sqliteURI(path, "_pragma=busy_timeout(1000)")) // read only in practice (see hookEvents)
	if err != nil {
		return b.String() + "; cannot open: " + err.Error()
	}
	defer db.Close()
	var n int
	_ = db.QueryRow(`select count(*) from events where ts > ?`, time.Now().Unix()-86400).Scan(&n) // 0 if it fails; the listing below shows why
	fmt.Fprintf(&b, "\n         %d events in the last 24 h; latest:", n)
	rows, err := db.Query(`select event, coalesce(detail,''), coalesce(pids,''), ts from events order by id desc limit 5`)
	if err == nil {
		for rows.Next() {
			var ev, detail, pids string
			var ts float64
			if err := rows.Scan(&ev, &detail, &pids, &ts); err != nil {
				continue
			}
			if r := []rune(detail); len(r) > 40 { // by characters, never half of one
				detail = string(r[:40])
			}
			fmt.Fprintf(&b, "\n         - %-16s %6s ago  pids=%s  %s", ev, time.Since(time.Unix(int64(ts), 0)).Round(time.Second), pids, detail)
		}
		_ = rows.Close() // read-only: nothing to lose
	}
	events := hookEvents()
	for _, s := range list {
		agent := cmp.Or(s.Agent, "claude")
		st := hookStatus(s.Pid, events)
		if st == "" {
			st = "no matching event (status comes from the screen)"
			if agent == "codex" {
				st += "; Codex runs nogt's hooks only once they're trusted in its /hooks"
			}
		}
		fmt.Fprintf(&b, "\n         session %s (%s, pid %d): %s", s.ID, agent, s.Pid, st)
	}
	return b.String()
}

// hookInstalls: whether nogt's hooks are in Claude's settings, and in Codex's hooks file where
// Codex is installed. Ends with a line break and the indent the next line needs.
func hookInstalls() string {
	line := func(who, path string, ours func(map[string]any) bool) string {
		b, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
			return who + ": not installed (`nogt hook --install`)"
		case err != nil:
			return who + ": " + err.Error()
		}
		var settings struct {
			Hooks map[string][]struct {
				Hooks []map[string]any `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(b, &settings); err != nil {
			return who + ": " + path + " is not valid JSON"
		}
		n := 0
		for _, groups := range settings.Hooks {
			for _, g := range groups {
				if slices.ContainsFunc(g.Hooks, ours) {
					n++
					break
				}
			}
		}
		if n == 0 {
			return who + ": not installed in " + path + " (`nogt hook --install`)"
		}
		return fmt.Sprintf("%s: installed for %d events in %s", who, n, path)
	}
	out := line("Claude Code", claudeSettings(), isNogtHook) + "\n         "
	if _, err := os.Stat(filepath.Dir(codexHooksFile())); err == nil {
		out += line("Codex", codexHooksFile(), isNogtCodexHook) + " (Codex runs them once they're trusted in its /hooks)\n         "
	}
	return out
}
