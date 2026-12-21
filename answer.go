package main

// Guided answers: Claude's multi-question prompt (its AskUserQuestion tool) answered from the
// page. The terminal shows its own wizard, a tab per question and then a Submit step; nogt's hook
// keeps the questions (hook.go), the page collects the answers in a form, and the machine types
// them in here, one step at a time, reading the screen before and after each.
//
// Every step is a few Up, Down or Right presses and then one Return: the shape every macOS send
// has, since Terminal adds a Return to whatever it types (design.md, "Input"). Measured on Claude
// Code 2.1.347: on a single-choice question, Return chooses the highlighted option and moves on;
// on a multiple-choice one, Return toggles the highlighted box, and Return on Next moves on;
// Return on "Type something else" opens a text box, where a pasted answer and a Return answer it;
// Return on the Submit step's "Submit answers" submits, on "Cancel" cancels. Digits aren't used:
// several in one send read as text, and one alone moves on before the Return comes.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ncuria/nogt/internal/driver"
)

const (
	askTool     = "AskUserQuestion"
	maxAskInput = 64 << 10 // a question prompt's input kept by the hook, at most
)

// stepWait: how long a step may take to show on screen (tests shorten it).
var stepWait = 6 * time.Second

type askOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type askQuestion struct {
	Question    string      `json:"question"`
	Header      string      `json:"header"`
	Options     []askOption `json:"options"`
	MultiSelect bool        `json:"multiSelect"`
}

type askInput struct {
	Questions []askQuestion `json:"questions"`
}

// answerReq is POST /api/answer: answers for the prompt the session shows, one per question in
// order, or cancel.
type answerReq struct {
	ID      string      `json:"id"`
	Pid     int         `json:"pid,omitempty"`
	Cancel  bool        `json:"cancel,omitempty"`
	Answers []answerOne `json:"answers,omitempty"`
}

type answerOne struct {
	Choose []string `json:"choose,omitempty"` // option labels: one for a single choice, any for multiple
	Text   string   `json:"text,omitempty"`   // "Type something else" (single choice only)
}

// ---- reading the wizard off the screen ----

type wizState struct {
	open     bool              // the wizard is on screen
	cur      int               // the question shown (0-based); len(questions) is the Submit step
	cursor   int               // the highlighted row (0-based): options, then "Type something else", then (multiple choice) Next
	typing   bool              // a "Type something else" text box is open
	answered []bool            // ticked in the tab row
	ticked   map[string]bool   // multiple choice: the boxes ticked on screen, by label
	summary  map[string]string // the Submit step: header -> the answer it shows
}

// The prompt's marks, as macOS and Windows draw them: Windows consoles get plain fallbacks
// (> for ❯, √ for ✔, [ ] for ☐), as terminal programs commonly do there.
var (
	rowRe  = regexp.MustCompile(`^\s*([❯>])?\s*(\d+)\.\s*(\[[ ✔√×xX]\]\s*|[☐☒]\s*)?(.*?)\s*$`)
	nextRe = regexp.MustCompile(`^\s*([❯>])?\s*Next\s*$`)
	sumRe  = regexp.MustCompile(`^\s*([^:]{1,40}):\s{2,}(.*?)\s*$`)
	// A Windows console's Submit step: "● <question>", then "→ <answer>" on the next line.
	sumQRe = regexp.MustCompile(`^\s*●\s*(.*?)\s*$`)
	sumARe = regexp.MustCompile(`^\s*→\s*(.*?)\s*$`)
	tickRe = regexp.MustCompile(`(?:\[[✔√×xX]\]|☒)\s*(.*?)\s*$`)
)

// tickMarks: an answered question in the tab row, before its header (Windows: "[√] Q1 Moons")
// or after it (macOS: "Color ✔").
var tickMarks = []string{"[✔]", "[√]", "[×]", "[x]", "✔", "√", "☒"}

// readWizard reads the state of the prompt for these questions from a screen's text. Only a tab
// row naming each question's header in order, then Submit, counts as the wizard: anything else
// on screen is not it.
// questionAt: which question a line shows (its text, or the start of it when it wraps), or -1.
func questionAt(l string, qs []askQuestion) int {
	t := strings.TrimSpace(l)
	for i, q := range qs {
		if t != "" && (t == strings.TrimSpace(q.Question) || (len(t) >= 15 && strings.HasPrefix(strings.TrimSpace(q.Question), t))) {
			return i
		}
	}
	return -1
}

func readWizard(screen string, qs []askQuestion) wizState {
	st := wizState{cur: -1, cursor: -1, answered: make([]bool, len(qs)), ticked: map[string]bool{}, summary: map[string]string{}}
	lines := strings.Split(screen, "\n")
	tab := -1
	for i, l := range lines {
		if tabRow(l, qs, st.answered) {
			tab = i
		}
	}
	if tab < 0 {
		return st
	}
	st.open = true
	rest := lines[tab+1:]
	for _, l := range rest {
		if strings.Contains(l, "Submit answers") {
			st.cur = len(qs)
		}
		if low := strings.ToLower(l); strings.Contains(low, "esc to cancel") && strings.Contains(low, "enter to submit") {
			st.typing = true
		}
	}
	if st.cur < 0 {
		for _, l := range rest {
			if i := questionAt(l, qs); i >= 0 {
				st.cur = i
				break
			}
		}
	}
	row, sumQ := 0, -1
	for _, l := range rest {
		if st.cur == len(qs) {
			if m := sumRe.FindStringSubmatch(l); m != nil {
				st.summary[strings.TrimSpace(m[1])] = m[2]
			}
			if m := sumQRe.FindStringSubmatch(l); m != nil {
				sumQ = questionAt(m[1], qs)
			} else if m := sumARe.FindStringSubmatch(l); m != nil && sumQ >= 0 {
				st.summary[qs[sumQ].Header] = m[1]
				sumQ = -1
			}
		}
		if m := rowRe.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[2])
			if m[1] != "" {
				st.cursor = n - 1
			}
			row = n
			if t := tickRe.FindStringSubmatch(l); t != nil {
				st.ticked[t[1]] = true
			}
			continue
		}
		if m := nextRe.FindStringSubmatch(l); m != nil && row > 0 {
			if m[1] != "" {
				st.cursor = row // Next follows the last numbered row
			}
		}
	}
	return st
}

// tabRow: a line naming every header, in order, then Submit; it marks which are answered.
func tabRow(l string, qs []askQuestion, answered []bool) bool {
	at := 0
	marks := make([]bool, len(qs))
	ticked := func(s string, prefix bool) bool {
		s = strings.TrimSpace(s)
		for _, m := range tickMarks {
			if (prefix && strings.HasPrefix(s, m)) || (!prefix && strings.HasSuffix(s, m)) {
				return true
			}
		}
		return false
	}
	boxes := strings.Contains(l, "[") || strings.ContainsAny(l, "☐☒") // boxed headers, marked before them
	for i, q := range qs {
		j := strings.Index(l[at:], q.Header)
		if q.Header == "" || j < 0 {
			return false
		}
		before := l[at : at+j]
		at += j + len(q.Header)
		if boxes { // Windows: each header's box comes before it (the √ after the last is Submit's)
			marks[i] = ticked(before, false)
		} else {
			marks[i] = ticked(l[at:], true)
		}
	}
	if !strings.Contains(l[at:], "Submit") {
		return false
	}
	// Nothing else on it: a line that only mentions the headers (the prompt's text, quoted in the
	// conversation) isn't the tab row.
	rest := l
	for _, q := range qs {
		rest = strings.Replace(rest, q.Header, "", 1)
	}
	for _, tok := range []string{"Submit", "Ask", "[ ]", "[✔]", "[√]", "[×]", "[x]", "✔", "√", "←", "→", "☐", "☒"} {
		rest = strings.ReplaceAll(rest, tok, "")
	}
	if strings.TrimSpace(rest) != "" {
		return false
	}
	copy(answered, marks)
	return true
}

// askOnScreen: this prompt is what the screen shows. A hook event alone can be stale: cancelling
// the prompt sends none, so its PreToolUse stays the newest until Claude's next event.
func askOnScreen(question json.RawMessage, screen string) bool {
	var in askInput
	return json.Unmarshal(question, &in) == nil && len(in.Questions) > 0 && readWizard(screen, in.Questions).open
}

// ---- the steps ----

// wizIO is what running the steps needs from a terminal: its screen, a send of moves followed
// by one Return, typed text followed by Return, and the way to cancel.
type wizIO interface {
	screen() (string, error)
	step(keys ...string) error // Up, Down, Right presses, then one Return
	text(s string) error       // a typed answer, then Return
	cancel(st wizState, n int) error
}

// moves: the presses from the highlighted row to row to.
func moves(from, to int) []string {
	k := "Down"
	if to < from {
		k, from, to = "Up", to, from
	}
	return slices.Repeat([]string{k}, to-from)
}

// checkAnswers: one answer per question, each one the prompt can take.
func checkAnswers(qs []askQuestion, as []answerOne) error {
	if len(as) != len(qs) {
		return badRequest{fmt.Sprintf("%d answers for %d questions", len(as), len(qs))}
	}
	for i, q := range qs {
		a := as[i]
		for _, c := range a.Choose {
			if !slices.ContainsFunc(q.Options, func(o askOption) bool { return o.Label == c }) {
				return badRequest{fmt.Sprintf("%q isn't one of the options for %q", c, q.Question)}
			}
		}
		switch {
		case q.MultiSelect && a.Text != "":
			return badRequest{"a typed answer is for single-choice questions only: " + q.Question}
		case !q.MultiSelect && len(a.Choose)+min(len(a.Text), 1) != 1:
			return badRequest{"choose one answer (or type one) for " + q.Question}
		case strings.ContainsAny(a.Text, "\r\n"):
			return badRequest{"a typed answer is one line: " + q.Question}
		}
	}
	return nil
}

// expected: what the Submit step should show for an answer.
func expected(q askQuestion, a answerOne) string {
	if a.Text != "" {
		return a.Text
	}
	var labels []string
	for _, o := range q.Options { // in the options' order, as the prompt lists them
		if slices.Contains(a.Choose, o.Label) {
			labels = append(labels, o.Label)
		}
	}
	if len(labels) == 0 {
		return "Not answered"
	}
	return strings.Join(labels, ", ")
}

// runAnswer types the answers in (or cancels), starting from the question shown: questions
// already answered at the terminal keep those answers. It stops at anything unexpected and
// leaves the prompt as it is; the Submit step's own summary must match before it submits.
func runAnswer(io wizIO, qs []askQuestion, req answerReq, logStep func(string)) error {
	n := len(qs)
	st, err := waitWizard(io, qs, func(st wizState) bool { return st.open && st.cur >= 0 })
	if err != nil {
		return errors.New("the question prompt isn't on the screen (answered already?); nothing was typed")
	}
	if req.Cancel {
		logStep("cancel")
		if err := io.cancel(st, n); err != nil {
			return err
		}
		if _, err := waitWizard(io, qs, func(st wizState) bool { return !st.open }); err != nil {
			return errors.New("the prompt is still on the screen after Cancel")
		}
		return nil
	}
	if err := checkAnswers(qs, req.Answers); err != nil {
		return err
	}
	if st.typing {
		return errors.New("a typed answer is open at the terminal: finish it there; nothing was typed")
	}
	start := st.cur
	for i := start; i < n; i++ {
		q, a := qs[i], req.Answers[i]
		if st.cur != i {
			return fmt.Errorf("the prompt shows another question than %q; stopped", q.Question)
		}
		if st.cursor < 0 {
			return fmt.Errorf("%s: can't see which option is highlighted; stopped", q.Header)
		}
		switch {
		case a.Text != "":
			logStep(fmt.Sprintf("%s: type an answer", q.Header))
			if err := io.step(moves(st.cursor, len(q.Options))...); err != nil {
				return err
			}
			if _, err := waitWizard(io, qs, func(st wizState) bool { return st.cur == i && st.typing }); err != nil {
				return fmt.Errorf("%s: the text box didn't open; stopped", q.Header)
			}
			if err := io.text(a.Text); err != nil {
				return err
			}
			// One Return, never two: if the paste swallowed it (a long answer reads as a paste,
			// where Return is a newline), the box is still open, and one more submits it.
			if _, err := waitWizardFor(io, qs, time.Second+stepWait/6, func(s wizState) bool { return !(s.cur == i && s.typing) }); err != nil {
				logStep(fmt.Sprintf("%s: submit the typed answer", q.Header))
				if err := io.step(); err != nil {
					return err
				}
			}
		case !q.MultiSelect:
			k := slices.IndexFunc(q.Options, func(o askOption) bool { return o.Label == a.Choose[0] })
			logStep(fmt.Sprintf("%s: %s", q.Header, a.Choose[0]))
			if err := io.step(moves(st.cursor, k)...); err != nil {
				return err
			}
		default:
			pos := st.cursor
			for k, o := range q.Options {
				if slices.Contains(a.Choose, o.Label) == st.ticked[o.Label] {
					continue // already as wanted
				}
				logStep(fmt.Sprintf("%s: toggle %s", q.Header, o.Label))
				if err := io.step(moves(pos, k)...); err != nil {
					return err
				}
				pos = k
				want := !st.ticked[o.Label]
				s2, err := waitWizard(io, qs, func(s wizState) bool { return s.cur == i && s.ticked[o.Label] == want })
				if err != nil {
					return fmt.Errorf("%s: %s didn't toggle; stopped", q.Header, o.Label)
				}
				st = s2
			}
			logStep(fmt.Sprintf("%s: next", q.Header))
			if err := io.step(moves(pos, len(q.Options)+1)...); err != nil { // Next: after the options and "Type something else"
				return err
			}
		}
		st, err = waitWizard(io, qs, func(s wizState) bool { return s.cur == i+1 && !s.typing })
		if err != nil {
			return fmt.Errorf("%s: the prompt didn't move on; stopped", q.Header)
		}
	}
	// The Submit step: its summary must say what was chosen here, before the Return that submits.
	for i := start; i < n; i++ {
		if got, want := st.summary[qs[i].Header], expected(qs[i], req.Answers[i]); got != want {
			return fmt.Errorf("the Submit step shows %s: %q, not %q; not submitted (the prompt is still open)", qs[i].Header, got, want)
		}
	}
	logStep("submit")
	if err := io.step(moves(st.cursor, 0)...); err != nil {
		return err
	}
	if _, err := waitWizard(io, qs, func(st wizState) bool { return !st.open }); err != nil {
		return errors.New("the prompt is still on the screen after Submit")
	}
	return nil
}

// waitWizard reads the screen until ok holds, for up to stepWait.
func waitWizard(io wizIO, qs []askQuestion, ok func(wizState) bool) (wizState, error) {
	return waitWizardFor(io, qs, stepWait, ok)
}

func waitWizardFor(io wizIO, qs []askQuestion, d time.Duration, ok func(wizState) bool) (wizState, error) {
	deadline := time.Now().Add(d)
	for {
		s, err := io.screen()
		if err == nil {
			if st := readWizard(s, qs); ok(st) {
				return st, nil
			}
		}
		if time.Now().After(deadline) {
			return wizState{}, errors.New("timed out")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// ---- the terminal, through this machine's driver ----

type driverWiz struct {
	s     *Sessions
	local string
}

func (d driverWiz) screen() (string, error) {
	raw, err := d.s.driver.Call(nil, "read", d.local, "80", "--screen")
	if err != nil {
		return "", err
	}
	var r struct{ Text string }
	err = json.Unmarshal(raw, &r)
	return r.Text, err
}

func (d driverWiz) step(keys ...string) error {
	if d.s.driver.Caps.KeysAddReturn { // macOS: the moves in one send; Terminal adds the Return
		_, err := d.s.driver.Call(nil, append([]string{"seq", d.local}, keys...)...)
		return err
	}
	_, err := d.s.driver.Call(nil, append(append([]string{"keys", d.local}, keys...), "Return")...)
	return err
}

func (d driverWiz) text(s string) error {
	args := []string{"send", d.local}
	if d.s.driver.Caps.KeysAddReturn {
		args = append(args, "--single") // Terminal's own Return only (see runAnswer)
	}
	_, err := d.s.driver.Call(&s, args...)
	return err
}

func (d driverWiz) cancel(st wizState, n int) error {
	if !d.s.driver.Caps.KeysAddReturn { // Windows: Esc alone cancels; no Return comes with it
		_, err := d.s.driver.Call(nil, "keys", d.local, "Esc")
		return err
	}
	return d.step(cancelKeys(st, n)...)
}

// cancelKeys: Right to the Submit step, then to its "Cancel": the Return after them chooses it.
func cancelKeys(st wizState, n int) []string {
	keys := slices.Repeat([]string{"Right"}, n-st.cur)
	cursor := 0 // where the Submit step starts: "Submit answers"
	if st.cur == n {
		cursor = st.cursor
	}
	return append(keys, moves(cursor, 1)...)
}

// canAnswer: this machine's driver can type guided answers.
func canAnswer(c driver.Capabilities) bool {
	if c.KeysAddReturn {
		return c.Seq
	}
	return slices.Contains(c.Keys, "Down") && slices.Contains(c.Keys, "Up") && slices.Contains(c.Keys, "Return") && slices.Contains(c.Keys, "Esc")
}

// answer is POST /api/answer {id, pid, answers | cancel}.
func (sv *Server) answer(w http.ResponseWriter, r *http.Request) {
	s := sv.s
	var b answerReq
	if !decode(w, r, 256<<10, &b) {
		return
	}
	rm, local, err := s.resolve(b.ID, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	if rm != nil {
		b.ID = local
		var raw json.RawMessage
		err = rm.call("POST", "/api/answer", b, 90*time.Second, &raw)
		logf("answer %s:%s via its machine%s", rm.name, local, errText(": failed: ", err))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeRaw(w, raw)
		return
	}
	if b.Pid <= 0 {
		writeJSON(w, 400, map[string]string{"error": "which Claude session? (reload the page)"})
		return
	}
	if now, _ := s.liveSession(local); now != b.Pid {
		writeJSON(w, 409, map[string]string{"error": "this terminal now runs a different Claude session; nothing was typed"})
		return
	}
	// A hook holding the questions for the phone takes the answers itself (askwait.go): no typing.
	if rec, waiting := hookAsking(local); waiting && strings.Contains(rec.Pids, fmt.Sprintf(",%d,", b.Pid)) {
		var in askInput
		if err := json.Unmarshal(rec.Questions, &in); err != nil || len(in.Questions) == 0 {
			writeErr(w, badRequest{"the waiting questions can't be read"})
			return
		}
		_, err := handToHook(local, in.Questions, b)
		logf("answer %s: %s through the hook%s", local, map[bool]string{true: "cancelled", false: "answered"}[b.Cancel], errText(": failed: ", err))
		s.invalidate()
		if err != nil {
			writeErr(w, badRequest{err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if !canAnswer(s.driver.Caps) {
		writeJSON(w, 400, map[string]string{"error": "this machine's nogt can't type guided answers: update it"})
		return
	}
	raw := pendingQuestion(b.Pid, hookEvents())
	var in askInput
	if raw == nil || json.Unmarshal(raw, &in) != nil || len(in.Questions) == 0 {
		writeJSON(w, 409, map[string]string{"error": "Claude isn't asking questions in this session now; nothing was typed"})
		return
	}
	s.answerMu.Lock() // one at a time: two would type into each other
	defer s.answerMu.Unlock()
	err = runAnswer(driverWiz{s, local}, in.Questions, b, func(step string) { logf("answer %s: %s", local, step) })
	logf("answer %s: %s", local, map[bool]string{true: "done", false: "stopped: " + errText("", err)}[err == nil])
	s.invalidate()
	if err != nil {
		writeErr(w, badRequest{err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
