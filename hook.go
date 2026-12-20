package main

// `nogt hook`: the Claude Code hook handler (docs/design.md, "The core"). Reads the hook JSON on stdin and records
// one row in ~/.nogt/nogt.db: event, session_id, cwd, a short detail, the tty, and the ancestor
// pid chain (the core joins events to driver sessions by pid). It must be fast, never print to
// stdout (Claude Code reads hook stdout on some events), and always exit 0.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var hookEventNames = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Notification", "Stop", "SessionEnd"}

func hookMain(args []string) {
	if len(args) > 0 {
		switch args[0] {
		case "--ask": // the second PreToolUse hook, for Claude's questions: maybe wait for the phone (askwait.go)
			askHook(os.Stdin, os.Stdout)
			os.Exit(0)
		case "--print-config":
			b, _ := json.MarshalIndent(map[string]any{"hooks": hookEntries()}, "", "  ")
			fmt.Println(string(b))
			return
		case "--install":
			if err := installHooks(true); err != nil {
				fmt.Fprintln(os.Stderr, "nogt hook --install:", err)
				os.Exit(1)
			}
			return
		case "--uninstall":
			if err := installHooks(false); err != nil {
				fmt.Fprintln(os.Stderr, "nogt hook --uninstall:", err)
				os.Exit(1)
			}
			return
		}
	}
	defer os.Exit(0) // whatever happens, never fail or block Claude Code
	err := recordHook(os.Stdin)
	if err != nil && os.Getenv("NOGT_HOOK_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "nogt hook:", err)
	}
	noteHookError(err)
}

// hookErrorFile: the hook's last failure to record an event, kept until one succeeds. A hook must
// never fail Claude, so it says nothing there; nogt and nogt doctor read this instead.
func hookErrorFile() string { return filepath.Join(nogtDir, "hook-error.txt") }

func noteHookError(err error) {
	if err == nil {
		_ = os.Remove(hookErrorFile())
		return
	}
	_ = os.WriteFile(hookErrorFile(), []byte(time.Now().Format("2006-01-02 15:04:05")+" "+err.Error()+"\n"), 0o600)
}

// hookError: the hook's last failure, if it hasn't succeeded since ("" if none).
func hookError() string {
	b, err := os.ReadFile(hookErrorFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// maxHookInput: the most of a hook's input that's read. A PostToolUse event carries the tool's
// whole output, and the few fields nogt needs may come after it, so the input is read whole.
const maxHookInput = 64 << 20

// sqliteURI is the database at path as a SQLite URI, with query appended: the path escaped, so a
// folder name with ? # % or a space in it can't be mistaken for part of the query.
func sqliteURI(path, query string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/Users/... on Windows becomes /C:/Users/..., as file URIs have it
	}
	return (&url.URL{Scheme: "file", Path: p}).String() + "?" + query
}

// hookProgram is the program Claude Code should run for its hooks: this one.
func hookProgram() string {
	self, _ := os.Executable() // empty if unknown: then the hook simply won't run, and doctor says so
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	return self
}

// hookFor is the hook that runs bin. It's the program and its arguments, with no shell between: a
// shell's quoting differs by platform (on Windows, Claude uses Git Bash when it's installed and
// PowerShell when it isn't), and with no shell there's no quoting to get wrong.
func hookFor(bin string) map[string]any {
	return map[string]any{"type": "command", "command": bin, "args": []any{"hook"}}
}

func hookEntries() map[string]any {
	cmd := []any{hookFor(hookProgram())}
	hooks := map[string]any{}
	for _, e := range hookEventNames {
		entry := map[string]any{"hooks": cmd}
		if e == "PreToolUse" || e == "PostToolUse" {
			entry["matcher"] = "*"
		}
		hooks[e] = []any{entry}
	}
	// Claude's questions get a second hook, which may hold them for the phone (askwait.go), with a
	// line telling the terminal what's happening. Not on Windows: there they stay at the terminal.
	if runtime.GOOS != "windows" {
		ask := hookFor(hookProgram())
		ask["args"] = []any{"hook", "--ask"}
		ask["timeout"] = 300
		ask["statusMessage"] = "Answering from nogt on your phone; press any key here to answer at the terminal"
		hooks["PreToolUse"] = append(hooks["PreToolUse"].([]any), map[string]any{"matcher": askTool, "hooks": []any{ask}})
	}
	return hooks
}

// isNogtHook recognizes a hook nogt wrote (see hookFor): a program named nogt (or nogt.exe, or
// this program's own name) with the one argument "hook". A program such as nogt-notify isn't ours.
func isNogtHook(h map[string]any) bool {
	prog, _ := h["command"].(string)
	args, _ := h["args"].([]any)
	if !(len(args) == 1 && args[0] == "hook") && !(len(args) == 2 && args[0] == "hook" && args[1] == "--ask") {
		return false
	}
	base := prog[strings.LastIndexAny(prog, `/\`)+1:]
	self, _ := os.Executable() // and whatever this program is called, which is what hookProgram gives
	return base == "nogt" || base == "nogt.exe" || base == filepath.Base(self)
}

// isNogtCodexHook recognizes the hook nogt writes in Codex's file (see codexHookEntries): one
// command line, the quoted program and "hook". (In Claude's settings that form isn't nogt's.)
func isNogtCodexHook(h map[string]any) bool {
	prog, _ := h["command"].(string)
	p, ok := strings.CutSuffix(prog, " hook")
	if !ok || h["args"] != nil {
		return false
	}
	if len(p) >= 2 && p[0] == '\'' && p[len(p)-1] == '\'' {
		p = strings.ReplaceAll(p[1:len(p)-1], `'\''`, "'")
	}
	// A compound command can end in /nogt hook too. Require exactly one quoted program.
	return prog == shellQuote(p)+" hook" && isNogtHook(map[string]any{"command": p, "args": []any{"hook"}})
}

// withoutNogt removes nogt's commands from a list of hook groups, keeping every other hook. A
// group is dropped only when nogt's commands were all it had.
func withoutNogt(groups []any, ours func(map[string]any) bool) []any {
	kept := []any{}
	for _, g := range groups {
		m, ok := g.(map[string]any)
		hs, _ := m["hooks"].([]any)
		if !ok || hs == nil {
			kept = append(kept, g)
			continue
		}
		var others []any
		for _, h := range hs {
			if hm, _ := h.(map[string]any); !ours(hm) {
				others = append(others, h)
			}
		}
		switch {
		case len(others) == len(hs):
			kept = append(kept, g)
		case len(others) > 0:
			m2 := map[string]any{}
			for k, v := range m {
				m2[k] = v
			}
			m2["hooks"] = others
			kept = append(kept, m2)
		}
	}
	return kept
}

// claudeSettings is Claude Code's user settings file: in $CLAUDE_CONFIG_DIR when that's set (Claude
// Code reads its settings from there instead), otherwise ~/.claude.
func claudeSettings() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "~" || strings.HasPrefix(dir, "~/") || strings.HasPrefix(dir, `~\`) {
		dir = filepath.Join(home, dir[1:])
	}
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, "settings.json")
}

// installHooks merges (or removes) nogt's hooks in Claude Code's user settings (claudeSettings).
// Other settings and other hooks are kept; a backup is written first; running it twice changes nothing.
// installHooks adds nogt's hooks (or removes them) for Claude Code, and for Codex where it's
// installed (it has a ~/.codex). Each file keeps everything else in it, with a backup first.
func installHooks(add bool) error {
	n, err := installHookFile(claudeSettings(), hookEntries(), isNogtHook, add)
	if err != nil {
		return err
	}
	if n > 0 && add {
		fmt.Printf("installed nogt hooks for Claude Code (%d events) -> %s\n", n, hookProgram())
		fmt.Println("New Claude sessions use them; in a running session, open /hooks to reload.")
	}
	cx := codexHooksFile()
	if _, err := os.Stat(filepath.Dir(cx)); err != nil {
		return nil // no Codex here
	}
	if runtime.GOOS == "windows" {
		// Codex on Windows takes a command of its own (commandWindows), and nogt doesn't follow
		// Codex sessions in Windows consoles yet (design.md, Next): none written there.
		if add {
			fmt.Println("Codex: nogt doesn't follow Codex sessions on Windows yet; its hooks aren't installed")
		}
		return nil
	}
	n, err = installHookFile(cx, codexHookEntries(), isNogtCodexHook, add)
	if err != nil {
		return fmt.Errorf("installing the hooks for Codex: %w", err)
	}
	if n > 0 && add {
		fmt.Printf("installed nogt hooks for Codex (%d events) -> %s\n", n, hookProgram())
		fmt.Println("Codex runs them only once they're trusted: open /hooks in Codex and trust them (again after nogt moves).")
		if b, err := os.ReadFile(filepath.Join(filepath.Dir(cx), "config.toml")); err == nil && strings.Contains(string(b), "[hooks") {
			fmt.Println("Note: your Codex config.toml also declares hooks; Codex warns about two formats in one place, but runs both.")
		}
	}
	return nil
}

// codexHooksFile: Codex's own hooks file ($CODEX_HOME/hooks.json, or ~/.codex/hooks.json).
func codexHooksFile() string {
	dir := os.Getenv("CODEX_HOME")
	if dir == "" {
		dir = filepath.Join(home, ".codex")
	}
	return filepath.Join(dir, "hooks.json")
}

// codexHookEventNames: the Codex events status comes from (claude.go, hookStatusOf).
var codexHookEventNames = []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "Stop", "Interrupt", "SessionEnd"}

// codexHookEntries: Codex runs a hook's command through a shell, so it's one string: the program,
// quoted, and "hook". No matcher: every tool.
func codexHookEntries() map[string]any {
	cmd := []any{map[string]any{"type": "command", "command": shellQuote(hookProgram()) + " hook"}}
	hooks := map[string]any{}
	for _, e := range codexHookEventNames {
		hooks[e] = []any{map[string]any{"hooks": cmd}}
	}
	return hooks
}

// shellQuote: s as one word for a POSIX shell.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// installHookFile puts nogt's entries into a settings file's "hooks" (or takes them out), and
// says how many events it installed (0 when nothing changed).
func installHookFile(path string, entries map[string]any, ours func(map[string]any) bool, add bool) (int, error) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // a settings file linked from elsewhere (a dotfiles folder) is changed where it lives
	}
	settings := map[string]any{}
	orig, err := os.ReadFile(path)
	if !add && os.IsNotExist(err) {
		fmt.Println("no change:", path, "doesn't exist") // nothing to remove; don't create it
		return 0, nil
	}
	if err == nil {
		if err := json.Unmarshal(orig, &settings); err != nil {
			return 0, fmt.Errorf("%s is not valid JSON (%v); not touching it", path, err)
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for e, mine := range entries {
		list, _ := hooks[e].([]any)
		kept := withoutNogt(list, ours)
		if add {
			kept = append(kept, mine.([]any)...)
		}
		if len(kept) == 0 {
			delete(hooks, e)
		} else {
			hooks[e] = kept
		}
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	} else {
		settings["hooks"] = hooks
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep && and < > in other hooks' commands as they were written
	enc.SetIndent("", "  ")
	if err := enc.Encode(settings); err != nil {
		return 0, err
	}
	out := buf.Bytes()
	if string(out) == string(orig) {
		fmt.Println("no change:", path)
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 0, err
	}
	mode := os.FileMode(0o600) // a new file is yours alone; an existing one keeps its permissions
	if orig != nil {
		if st, err := os.Stat(path); err == nil {
			mode = st.Mode().Perm()
		}
		// A name of its own each time, so a quick install and uninstall never overwrite the
		// backup of the file as it was before nogt touched it.
		bak, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".bak-nogt-"+time.Now().Format("20060102-150405")+"-*")
		if err != nil {
			return 0, err
		}
		_, err = bak.Write(orig)
		if err = errors.Join(err, bak.Close()); err != nil {
			return 0, err
		}
		fmt.Println("backup:", bak.Name())
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-nogt-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name()) // gone after the rename; cleans up after a failure
	_, err = tmp.Write(out)
	if err = errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return 0, err
	}
	if !add {
		fmt.Println("removed nogt hooks from", path)
		return 0, nil
	}
	fmt.Println("wrote", path)
	return len(entries), nil
}

func recordHook(r io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxHookInput))
	if err != nil {
		return err
	}
	// Only the fields needed for status; PostToolUse payloads can be huge.
	var p struct {
		Event   string          `json:"hook_event_name"`
		Session string          `json:"session_id"`
		Cwd     string          `json:"cwd"`
		NType   string          `json:"notification_type"`
		Message string          `json:"message"`
		Tool    string          `json:"tool_name"`
		Input   json.RawMessage `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	// Claude's multi-question prompt: its questions are kept, for guided answers (answer.go).
	// Nothing else's input is: it can be large, and status doesn't need it.
	var input any
	if p.Event == "PreToolUse" && p.Tool == askTool && len(p.Input) > 0 && len(p.Input) <= maxAskInput {
		input = string(p.Input)
	}
	detail := p.Message
	if detail == "" {
		detail = p.Tool
	}
	if p.NType != "" {
		detail = p.NType + ": " + detail
	}
	pids, tty := ancestry(os.Getpid())

	if err := os.MkdirAll(filepath.Dir(hookDB()), 0o700); err != nil {
		return err
	}
	// WAL: the hook writes while nogt reads every second, and neither waits for the other.
	db, err := sql.Open("sqlite", sqliteURI(hookDB(), "_pragma=busy_timeout(2000)&_pragma=journal_mode(wal)&_pragma=synchronous(normal)"))
	if err != nil {
		return err
	}
	defer db.Close()
	if err := prepareHookDB(db); err != nil {
		return err
	}
	strs := make([]string, len(pids))
	for i, x := range pids {
		strs[i] = fmt.Sprint(x)
	}
	ts, chain := float64(time.Now().UnixNano())/1e9, ","+strings.Join(strs, ",")+","
	_, err = db.Exec(`insert into events(ts, tty, pids, event, session_id, cwd, detail, input) values(?,?,?,?,?,?,?,?)`,
		ts, tty, chain, p.Event, p.Session, p.Cwd, detail, input)
	if err != nil && strings.Contains(err.Error(), "no such column") { // status matters more than a question's input
		_, err = db.Exec(`insert into events(ts, tty, pids, event, session_id, cwd, detail) values(?,?,?,?,?,?,?)`,
			ts, tty, chain, p.Event, p.Session, p.Cwd, detail)
	}
	return err
}

// hasColumn: the table has that column.
func hasColumn(db *sql.DB, table, column string) bool {
	rows, err := db.Query(`select name from pragma_table_info(?)`, table)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name == column {
			return true
		}
	}
	return false
}

// walkAncestry follows parents from pid: the chain up to and including the nearest claude (or up
// to init when there is none), and the first real tty seen. Processes named claude stacked
// directly on each other (a launcher and the claude it starts) count as one claude, so the chain
// takes them all; it stops at the first non-claude above them, such as the shell an outer claude
// ran this claude from. lookup gives a process's parent, tty and base name.
func walkAncestry(pid int, lookup func(int) (ppid int, tty, name string, ok bool)) ([]int, string) {
	var pids []int
	tty := ""
	seen := map[int]bool{}
	inClaude := false
	for pid > 1 && !seen[pid] && len(pids) < 64 {
		ppid, t, name, ok := lookup(pid)
		isClaude := ok && (name == "claude" || name == "codex") && len(pids) > 0 // Codex's hooks run under its native binary, as Claude's under claude
		if inClaude && !isClaude {
			break // above the claude that ran this hook
		}
		seen[pid] = true
		pids = append(pids, pid)
		if !ok {
			break
		}
		if tty == "" && t != "" && t != "??" && t != "?" {
			tty = "/dev/" + t
		}
		inClaude = inClaude || isClaude
		pid = ppid
	}
	return pids, tty
}

// prepareHookDB creates the events table and its indexes on first use, and now and then drops
// events older than the 7 days anything reads.
func prepareHookDB(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`pragma user_version`).Scan(&v); err != nil {
		return err
	}
	if v < 1 {
		if _, err := db.Exec(`create table if not exists events(id integer primary key, ts real, tty text, event text,
			session_id text, cwd text, detail text, pids text);
		create index if not exists events_ts on events(ts);
		create index if not exists events_session on events(session_id, id);
		pragma user_version = 1;`); err != nil {
			return err
		}
	}
	// A question prompt's input (see recordHook). The column itself is checked, not the version:
	// a database has been seen at version 2 without it, and then every insert failed.
	if !hasColumn(db, "events", "input") {
		if _, err := db.Exec(`alter table events add column input text`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	if v < 2 {
		if _, err := db.Exec(`pragma user_version = 2`); err != nil {
			return err
		}
	}
	if rand.IntN(200) == 0 { // about one hook call in 200
		if _, err := db.Exec(`delete from events where ts < ?`, float64(time.Now().Unix()-8*86400)); err != nil {
			return err
		}
	}
	return nil
}
