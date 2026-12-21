package main

// Claude Code knowledge: status and previews from screen text and hook events. Nothing here
// is platform-specific.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ncuria/nogt/internal/fleet"
)

var (
	ruleRe = regexp.MustCompile(`^[─━]+$`)
	// The cursor on a numbered option of a menu, at the start of its line: ❯, or, where the
	// console font has no ❯ (Windows), an indented > (unindented, > is Claude's input box).
	menuCursor = regexp.MustCompile(`(?m)^(\s*❯|\s+>)\s*[1-9]\.\s`)
	// Codex's approval prompt ("Would you like to run the following command?"): its options are
	// numbered, with › on the highlighted one (its message box also starts with ›, unnumbered).
	codexMenu  = regexp.MustCompile(`(?m)^\s*›\s*[1-9]\.\s`)
	permission = regexp.MustCompile(`(?i)permission`)
	// The highlighted option of Claude's question prompt: ❯ on macOS, > in a Windows console (at the
	// line's start there).
	askCursor = regexp.MustCompile(`(?m)^\s*[❯>]\s*[1-9]\.\s`)
)

// preview returns the last n meaningful lines: Claude's input box (between the last two rules)
// and the footer under it are dropped. The box is at the bottom, with at most a short footer
// under its last rule; a question Claude asks instead (under a single rule, with its options
// below) is what the preview should show, so it's kept.
func preview(tail string, n int) []string {
	lines := strings.Split(tail, "\n")
	var rules []int
	for i, l := range lines {
		if isRule(l) {
			rules = append(rules, i)
		}
	}
	cut := len(lines)
	if len(rules) >= 2 && footerLines(lines[rules[len(rules)-1]+1:]) <= maxFooter {
		cut = rules[len(rules)-2]
	}
	out := []string{}
	for _, l := range lines[:cut] {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// maxFooter: the most lines Claude shows under its input box (mode, hints, a notice).
const maxFooter = 4

func footerLines(ls []string) int {
	n := 0
	for _, l := range ls {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// isRule: one of Claude's horizontal rules. Mostly ─ characters; the bottom one can carry a
// label (e.g. the branch name, right-aligned), so it needn't be pure.
func isRule(l string) bool {
	if l == "" {
		return false
	}
	if ruleRe.MatchString(l) {
		return true
	}
	total, dashes := 0, 0
	for _, r := range l {
		if r == ' ' {
			continue
		}
		total++
		if r == '─' || r == '━' {
			dashes++
		}
	}
	return dashes >= 20 && dashes*10 >= total*6
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// askPrompt: Claude's question prompt is on screen (its hint says "enter to select … esc to
// cancel", lower case on macOS, capitalized in a Windows console, and an option is highlighted).
func askPrompt(t string) bool {
	low := strings.ToLower(t)
	return strings.Contains(low, "enter to select") && strings.Contains(low, "esc to cancel") && askCursor.MatchString(t)
}

func screenStatus(tail string) string {
	t := lastLines(tail, 25)
	switch {
	case strings.Contains(t, "Do you want to") && menuCursor.MatchString(t):
		return fleet.StatusNeedsApproval
	case strings.Contains(t, "Would you like to") && codexMenu.MatchString(t):
		return fleet.StatusNeedsApproval
	case strings.Contains(t, "esc to interrupt"):
		return fleet.StatusRunning
	case askPrompt(t):
		return fleet.StatusWaiting
	}
	return fleet.StatusIdle
}

var hookStatusOf = map[string]string{
	"SessionStart": fleet.StatusIdle, "UserPromptSubmit": fleet.StatusRunning, "PreToolUse": fleet.StatusRunning,
	"PostToolUse": fleet.StatusRunning, "Stop": fleet.StatusDone, "SessionEnd": fleet.StatusEnded,
	// Codex's: an approval prompt appears; one is declined, or a turn stopped.
	"PermissionRequest": fleet.StatusNeedsApproval, "Interrupt": fleet.StatusIdle,
}

type hookEvent struct {
	Event, Detail, SessionID, Pids string
	Question                       string // a question prompt's input, while it's pending (see hookEvents)
	ID                             int64
	TS                             float64
}

var (
	eventsDB   *sql.DB
	eventsFile os.FileInfo // the file eventsDB has open: a different one there (deleted, replaced) is reopened
	eventsMu   sync.Mutex
)

// closeEvents closes the hook database, if it's open. (Windows can't delete a file that's open.)
func closeEvents() {
	eventsMu.Lock()
	defer eventsMu.Unlock()
	if eventsDB != nil {
		_ = eventsDB.Close()
		eventsDB, eventsFile = nil, nil
	}
}

// hookProblem logs a failure to read hook events once, again only if it changes, and forgets it
// once a read works. Status then falls back to the screen, which is why it's not an error.
var hookProblem struct {
	sync.Mutex
	last string
}

func noteHookRead(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	hookProblem.Lock()
	defer hookProblem.Unlock()
	if msg != "" && msg != hookProblem.last {
		logf("hook events can't be read (status comes from the screen until they can): %s", msg)
	}
	hookProblem.last = msg
}

// hookEvents returns the latest hook event per Claude session (last 7 days).
func hookEvents() []hookEvent {
	eventsMu.Lock()
	st, err := os.Stat(hookDB())
	if err != nil { // no hooks installed, or the file was deleted: nothing to read
		eventsMu.Unlock()
		return nil
	}
	if eventsDB != nil && !os.SameFile(st, eventsFile) {
		_ = eventsDB.Close() // a handle on a file that's no longer there
		eventsDB = nil
	}
	if eventsDB == nil {
		// Not mode=ro: a read-only handle can't open a WAL database before its -shm file exists.
		// nogt only ever reads through this handle.
		db, err := sql.Open("sqlite", sqliteURI(hookDB(), "_pragma=busy_timeout(1000)"))
		if err != nil {
			eventsMu.Unlock()
			noteHookRead(err)
			return nil
		}
		eventsDB, eventsFile = db, st
	}
	db := eventsDB
	eventsMu.Unlock()
	if e := hookError(); e != "" {
		logOnce("hook-error", "Claude's hook couldn't record an event (status comes from the screen until it can): "+e)
	} else {
		logOnce("hook-error", "")
	}

	// The newest event per session: SQLite returns the other (bare) columns from the row where
	// max(id) is found. That's documented SQLite behavior, not an accident.
	since := time.Now().Unix() - 7*86400
	rows, err := db.Query(`select event, coalesce(detail,''), coalesce(session_id,''), coalesce(pids,''), max(id), coalesce(ts,0)
		from events where ts > ? and pids is not null group by session_id`, since)
	if err != nil {
		noteHookRead(err)
		return nil
	}
	defer rows.Close()
	var out []hookEvent
	for rows.Next() {
		var e hookEvent
		if rows.Scan(&e.Event, &e.Detail, &e.SessionID, &e.Pids, &e.ID, &e.TS) == nil {
			out = append(out, e)
		}
	}
	noteHookRead(rows.Err())
	// A question prompt is pending while its PreToolUse is the session's newest event other than
	// a notification: Claude notifies ("needs your permission") while its prompt waits. (A database
	// no hook has written since nogt learned to keep question input has no input column: none.)
	q, err := db.Query(`select coalesce(session_id,''), event, coalesce(detail,''), coalesce(input,''), max(id)
		from events where ts > ? and pids is not null and event != 'Notification' group by session_id`, since)
	if err != nil {
		return out
	}
	defer q.Close()
	pending := map[string]string{}
	for q.Next() {
		var sid, ev, detail, input string
		var id int64
		if q.Scan(&sid, &ev, &detail, &input, &id) == nil && ev == "PreToolUse" && detail == askTool && input != "" {
			pending[sid] = input
		}
	}
	for i := range out {
		out[i].Question = pending[out[i].SessionID]
	}
	return out
}

// lastHookTime: when the newest hook event for this session's pid happened (0 if none).
func lastHookTime(pid int, events []hookEvent) int64 {
	if pid <= 0 {
		return 0
	}
	needle := fmt.Sprintf(",%d,", pid)
	var best float64
	for _, e := range events {
		if strings.Contains(e.Pids, needle) && e.TS > best {
			best = e.TS
		}
	}
	return int64(best)
}

// lastActive: when someone last did something in a session, as opposed to when the terminal last
// redrew it. Idle Claude sessions still produce output now and then (idle recaps, compaction notes,
// redraws after an update), so output only counts while the session is running. Otherwise it's
// the later of your last input, the last hook event, and the last time nogt saw it running.
func lastActive(status string, output, input, hook, seenRunning int64) int64 {
	t := max(input, hook, seenRunning)
	if status == fleet.StatusRunning {
		t = max(t, output)
	}
	return t
}

// newestHook: the newest event whose process chain contains this pid, or nil.
func newestHook(pid int, events []hookEvent) *hookEvent {
	if pid <= 0 {
		return nil
	}
	needle := fmt.Sprintf(",%d,", pid)
	var best *hookEvent
	for i := range events {
		if strings.Contains(events[i].Pids, needle) && (best == nil || events[i].ID > best.ID) {
			best = &events[i]
		}
	}
	return best
}

// pendingQuestion: the questions of the multi-question prompt this session's Claude is showing:
// started, and not yet answered (see hookEvents).
func pendingQuestion(pid int, events []hookEvent) json.RawMessage {
	if e := newestHook(pid, events); e != nil && e.Question != "" {
		return json.RawMessage(e.Question)
	}
	return nil
}

// hookStatus: status from the newest event whose process chain contains this session's pid.
func hookStatus(pid int, events []hookEvent) string {
	if pid <= 0 {
		return ""
	}
	needle := fmt.Sprintf(",%d,", pid)
	var best *hookEvent
	for i := range events {
		if strings.Contains(events[i].Pids, needle) && (best == nil || events[i].ID > best.ID) {
			best = &events[i]
		}
	}
	if best == nil {
		return ""
	}
	if best.Event == "Notification" {
		switch {
		case permission.MatchString(best.Detail):
			return fleet.StatusNeedsApproval
		case strings.HasPrefix(best.Detail, "idle_prompt"):
			// Claude's "waiting for your input" nudge after ~60 s of quiet: the turn is done and
			// nothing is blocked, so it's idle, not "needs you".
			return fleet.StatusDone
		}
		return fleet.StatusWaiting
	}
	return hookStatusOf[best.Event]
}

// Branches caches `git branch --show-current` per cwd; git is the slowest part of a listing.
type Branches struct {
	mu    sync.Mutex
	cache map[string]branchHit
}

type branchHit struct {
	at     time.Time
	branch string
}

func (b *Branches) Get(cwd string) string {
	if cwd == "" {
		return ""
	}
	b.mu.Lock()
	if b.cache == nil {
		b.cache = map[string]branchHit{}
	}
	hit, ok := b.cache[cwd]
	b.mu.Unlock()
	if ok && time.Since(hit.at) < 30*time.Second {
		return hit.branch
	}
	out, _ := git(cwd, "branch", "--show-current") // through git(), with its hardening
	br := strings.TrimSpace(string(out))
	b.mu.Lock()
	for k, h := range b.cache { // folders no session has asked about lately
		if time.Since(h.at) > 10*time.Minute {
			delete(b.cache, k)
		}
	}
	b.cache[cwd] = branchHit{time.Now(), br}
	b.mu.Unlock()
	return br
}
