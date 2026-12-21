package main

// Guided answers (answer.go): reading Claude's multi-question prompt off the screen, and typing
// answers into a simulated one that behaves as the real one was measured to (Claude Code 2.1.347).

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

var testQs = []askQuestion{
	{Question: "Which color?", Header: "Color", Options: []askOption{{"Red", "A warm primary color"}, {"Green", "A cool secondary color"}, {"Blue", "A cool primary color"}}},
	{Question: "Which size?", Header: "Size", Options: []askOption{{"Small", ""}, {"Large", ""}}},
	{Question: "Which toppings?", Header: "Toppings", Options: []askOption{{"Cheese", ""}, {"Olives", ""}, {"Basil", ""}}, MultiSelect: true},
}

// Screens as the real prompt drew them (captured from a pseudo-terminal), with the conversation above.
const (
	screenFirst = `❯ This is a test of the question UI. Call the AskUserQuestion tool exactly once
  1. question "Which color?", header "Color", options: "Red", "Green", "Blue" (single choice)
──────────────────────────────────────────────────────────────────────────────
  Ask  Color   Size   Toppings   Submit
  Which color?
  ❯ 1. Red
       A warm primary color
    2. Green
       A cool secondary color
    3. Blue
       A cool primary color
    4. Type something else
  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel`
	screenMulti = `  Ask  Color ✔   Size ✔   Toppings ✔   Submit
  Which toppings?
    1. [✔] Cheese
           Cheese topping
    2. [ ] Olives
           Olives topping
  ❯ 3. [✔] Basil
           Basil topping
    4. [ ] Type something else
       Next
  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel`
	screenTyping = `  Ask  Color   Size   Toppings   Submit
  Which color?
    1. Red
    2. Green
    3. Blue
  ❯ 4. Type something else
  ↑/↓ to navigate · enter to submit · ctrl+g to edit in Vim · esc to cancel`
	screenSubmit = `  Ask  Color ✔   Size ✔   Toppings ✔   Submit
  Color:     Blue
  Size:      Small
  Toppings:  Cheese, Basil
  ❯ 1. Submit answers
    2. Cancel
  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel`
	screenGone = `⏺ Answered Claude's questions:
  ⎿  · Which color? → Blue
❯`
)

func TestReadWizard(t *testing.T) {
	st := readWizard(screenFirst, testQs)
	if !st.open || st.cur != 0 || st.cursor != 0 || st.typing || slices.Contains(st.answered, true) {
		t.Errorf("first question: %+v", st)
	}
	st = readWizard(screenMulti, testQs)
	if st.cur != 2 || st.cursor != 2 || !st.ticked["Cheese"] || st.ticked["Olives"] || !st.ticked["Basil"] || !slices.Equal(st.answered, []bool{true, true, true}) {
		t.Errorf("multiple choice: %+v", st)
	}
	if st = readWizard(screenTyping, testQs); !st.typing || st.cur != 0 || st.cursor != 3 {
		t.Errorf("typing: %+v", st)
	}
	st = readWizard(screenSubmit, testQs)
	if st.cur != 3 || st.cursor != 0 || st.summary["Color"] != "Blue" || st.summary["Toppings"] != "Cheese, Basil" {
		t.Errorf("Submit step: %+v", st)
	}
	if st = readWizard(screenGone, testQs); st.open {
		t.Errorf("answered: %+v", st)
	}
	// Another prompt's tab row isn't this one: headers out of order, or one missing.
	other := []askQuestion{testQs[1], testQs[0], testQs[2]}
	if readWizard(screenFirst, other).open || readWizard(screenFirst, append(slices.Clone(testQs), askQuestion{Header: "Crust"})).open {
		t.Error("only a tab row naming these headers, in order, is this prompt")
	}
	// The prompt's text in the conversation above doesn't count as the wizard.
	if readWizard("❯ question \"Which color?\", header \"Color\" ... Size, Toppings, Submit", testQs).open {
		t.Error("a mention of the headers isn't the tab row")
	}
}

// simWiz is Claude's prompt as measured: Return chooses (single), toggles (multiple), opens the
// text box ("Type something else"), moves on (Next), submits or cancels (the Submit step).
type simWiz struct {
	qs        []askQuestion
	cur       int
	cursor    int
	typing    bool
	ticked    []map[int]bool
	answers   []string
	open      bool
	submitted bool
	sends     int
	wrong     bool // a bug in the prompt: answers the next option down
	swallow   bool // a typed answer's Return is taken as part of the paste
	typed     string
}

func newSim(qs []askQuestion) *simWiz {
	s := &simWiz{qs: qs, open: true, ticked: make([]map[int]bool, len(qs)), answers: make([]string, len(qs))}
	for i := range s.ticked {
		s.ticked[i] = map[int]bool{}
	}
	return s
}

func (s *simWiz) rows() int { // options, Type something else, and (multiple choice) Next
	q := s.qs[s.cur]
	if q.MultiSelect {
		return len(q.Options) + 2
	}
	return len(q.Options) + 1
}

func (s *simWiz) screen() (string, error) {
	var b strings.Builder
	b.WriteString("❯ the conversation above\n  Ask ")
	for i, q := range s.qs {
		b.WriteString(" " + q.Header)
		if s.answers[i] != "" || len(s.ticked[i]) > 0 {
			b.WriteString(" ✔")
		}
		b.WriteString("  ")
	}
	b.WriteString(" Submit\n")
	if !s.open {
		return "⏺ Answered Claude's questions\n❯", nil
	}
	mark := func(i int) string {
		if i == s.cursor {
			return "  ❯ "
		}
		return "    "
	}
	if s.cur == len(s.qs) {
		for i, q := range s.qs {
			a := s.answers[i]
			if a == "" {
				a = "Not answered"
			}
			fmt.Fprintf(&b, "  %s:     %s\n", q.Header, a)
		}
		fmt.Fprintf(&b, "%s1. Submit answers\n%s2. Cancel\n  ↑/↓ to navigate · enter to select · esc to cancel\n", mark(0), mark(1))
		return b.String(), nil
	}
	q := s.qs[s.cur]
	b.WriteString("  " + q.Question + "\n")
	for i, o := range append(slices.Clone(q.Options), askOption{Label: "Type something else"}) {
		box := ""
		if q.MultiSelect {
			box = "[ ] "
			if s.ticked[s.cur][i] {
				box = "[✔] "
			}
		}
		fmt.Fprintf(&b, "%s%d. %s%s\n", mark(i), i+1, box, o.Label)
	}
	if q.MultiSelect {
		fmt.Fprintf(&b, "%sNext\n", strings.Replace(mark(len(q.Options)+1), "❯ ", "❯", 1))
	}
	if s.typing {
		b.WriteString("  ↑/↓ to navigate · enter to submit · esc to cancel\n")
	} else {
		b.WriteString("  ↑/↓ to navigate · enter to select · esc to cancel\n")
	}
	return b.String(), nil
}

func (s *simWiz) step(keys ...string) error {
	s.sends++
	for _, k := range keys {
		switch k {
		case "Down":
			if s.cur == len(s.qs) {
				s.cursor = min(s.cursor+1, 1)
			} else {
				s.cursor = min(s.cursor+1, s.rows()-1)
			}
		case "Up":
			s.cursor = max(s.cursor-1, 0)
		case "Right":
			s.cur, s.cursor = min(s.cur+1, len(s.qs)), 0
		default:
			return fmt.Errorf("sim: unexpected key %s", k)
		}
	}
	// The Return.
	if s.typing { // in the text box: submits what's typed
		s.answers[s.cur], s.typing, s.typed = s.typed, false, ""
		s.cur, s.cursor = s.cur+1, 0
		return nil
	}
	if s.cur == len(s.qs) {
		s.open, s.submitted = false, s.cursor == 0
		return nil
	}
	q := s.qs[s.cur]
	switch {
	case s.cursor == len(q.Options): // Type something else
		s.typing = true
	case q.MultiSelect && s.cursor == len(q.Options)+1: // Next
		var ls []string
		for i, o := range q.Options {
			if s.ticked[s.cur][i] {
				ls = append(ls, o.Label)
			}
		}
		s.answers[s.cur] = strings.Join(ls, ", ")
		s.cur, s.cursor = s.cur+1, 0
	case q.MultiSelect:
		s.ticked[s.cur][s.cursor] = !s.ticked[s.cur][s.cursor]
	default:
		k := s.cursor
		if s.wrong {
			k = min(k+1, len(q.Options)-1)
		}
		s.answers[s.cur] = q.Options[k].Label
		s.cur, s.cursor = s.cur+1, 0
	}
	return nil
}

func (s *simWiz) text(t string) error {
	if !s.typing {
		return fmt.Errorf("sim: text without a text box")
	}
	s.typed = t
	if s.swallow { // the paste took the Return as a newline: the box stays open
		return nil
	}
	s.answers[s.cur], s.typing, s.typed = t, false, ""
	s.cur, s.cursor = s.cur+1, 0
	return nil
}

func (s *simWiz) cancel(st wizState, n int) error { return s.step(cancelKeys(st, n)...) }

func TestRunAnswer(t *testing.T) {
	defer func(d time.Duration) { stepWait = d }(stepWait)
	stepWait = 300 * time.Millisecond
	var steps []string
	logStep := func(s string) { steps = append(steps, s) }

	sim := newSim(testQs)
	err := runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Blue"}}, {Text: "Medium, please"}, {Choose: []string{"Basil", "Cheese"}}}}, logStep)
	if err != nil || !sim.submitted || !slices.Equal(sim.answers, []string{"Blue", "Medium, please", "Cheese, Basil"}) {
		t.Fatalf("answered: %v %+v %q", err, sim.answers, steps)
	}
	if sim.sends != 6 { // Blue; open the text box; toggle Cheese; toggle Basil; Next; Submit (the text is its own send)
		t.Errorf("sends: %d (%q)", sim.sends, steps)
	}

	// A long typed answer whose Return the paste swallowed: one more Return submits it, and only one.
	sim = newSim(testQs)
	sim.swallow = true
	err = runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Text: "a long answer"}, {Choose: []string{"Large"}}, {}}}, logStep)
	if err != nil || !slices.Equal(sim.answers, []string{"a long answer", "Large", ""}) {
		t.Errorf("a swallowed Return: %v %q", err, sim.answers)
	}

	// Started at the terminal: Color answered there. nogt carries on from the question shown,
	// and the answer given there stands.
	sim = newSim(testQs)
	sim.step("Down") // Green, at the desk
	err = runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Red"}}, {Choose: []string{"Large"}}, {}}}, logStep)
	if err != nil || !sim.submitted || !slices.Equal(sim.answers, []string{"Green", "Large", ""}) {
		t.Errorf("from the question shown: %v %q", err, sim.answers)
	}

	// The highlight moved at the desk: nogt moves from where it is, not from the top.
	sim = newSim(testQs)
	sim.cursor = 2
	if err := runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Red"}}, {Choose: []string{"Small"}}, {}}}, logStep); err != nil || sim.answers[0] != "Red" {
		t.Errorf("from a moved highlight: %v %q", err, sim.answers)
	}

	// The Submit step shows something else than was chosen: stop, and don't submit.
	sim = newSim(testQs)
	sim.wrong = true
	err = runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Red"}}, {Choose: []string{"Small"}}, {}}}, logStep)
	if err == nil || !strings.Contains(err.Error(), "not submitted") || sim.submitted || !sim.open {
		t.Errorf("a mismatch at Submit: %v submitted=%v open=%v", err, sim.submitted, sim.open)
	}

	// Cancel, from a question and from the Submit step.
	for _, at := range []int{1, 3} {
		sim = newSim(testQs)
		for range at {
			sim.step() // Return: the first option, or Next
		}
		if err := runAnswer(sim, testQs, answerReq{Cancel: true}, logStep); err != nil || sim.open || sim.submitted {
			t.Errorf("cancel at %d: %v open=%v submitted=%v", at, err, sim.open, sim.submitted)
		}
	}

	// Not on screen: nothing typed.
	sim = newSim(testQs)
	sim.open = false
	sim.sends = 0
	if err := runAnswer(sim, testQs, answerReq{Answers: []answerOne{{Choose: []string{"Red"}}, {Choose: []string{"Small"}}, {}}}, logStep); err == nil || sim.sends != 0 {
		t.Errorf("no prompt: %v sends=%d", err, sim.sends)
	}
}

func TestCheckAnswers(t *testing.T) {
	for name, as := range map[string][]answerOne{
		"too few":          {{Choose: []string{"Red"}}},
		"not an option":    {{Choose: []string{"Purple"}}, {Choose: []string{"Small"}}, {}},
		"two for single":   {{Choose: []string{"Red", "Blue"}}, {Choose: []string{"Small"}}, {}},
		"none for single":  {{}, {Choose: []string{"Small"}}, {}},
		"text and choice":  {{Choose: []string{"Red"}, Text: "x"}, {Choose: []string{"Small"}}, {}},
		"text in multiple": {{Choose: []string{"Red"}}, {Choose: []string{"Small"}}, {Text: "anchovies"}},
		"two lines":        {{Text: "a\nb"}, {Choose: []string{"Small"}}, {}},
	} {
		if err := checkAnswers(testQs, as); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	if err := checkAnswers(testQs, []answerOne{{Text: "Teal"}, {Choose: []string{"Small"}}, {}}); err != nil {
		t.Errorf("a typed answer, and none ticked in a multiple choice: %v", err)
	}
}

// The hook keeps a question prompt's input, and the session shows it while it's the newest event.
func TestHookKeepsQuestions(t *testing.T) {
	os.Remove(hookDB())
	t.Cleanup(func() { closeEvents(); os.Remove(hookDB()) })
	in, _ := json.Marshal(askInput{Questions: testQs})
	ev := func(event, tool string, input []byte) {
		b, _ := json.Marshal(map[string]any{"hook_event_name": event, "session_id": "s1", "tool_name": tool, "tool_input": json.RawMessage(input)})
		if err := recordHook(bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	ev("PreToolUse", "Bash", []byte(`{"command":"ls"}`))
	if q := pendingQuestion(os.Getpid(), hookEvents()); q != nil {
		t.Errorf("another tool's input isn't kept: %s", q)
	}
	ev("PreToolUse", askTool, in)
	ev("Notification", "", nil) // Claude notifies while its prompt waits: still pending
	q := pendingQuestion(os.Getpid(), hookEvents())
	var got askInput
	if json.Unmarshal(q, &got) != nil || len(got.Questions) != 3 || got.Questions[2].Header != "Toppings" {
		t.Fatalf("the questions: %s", q)
	}
	ev("PostToolUse", askTool, in)
	if q := pendingQuestion(os.Getpid(), hookEvents()); q != nil {
		t.Errorf("once answered, no question: %s", q)
	}
}

// A session shows a question only while its screen shows that prompt.
func TestAskOnScreen(t *testing.T) {
	q, _ := json.Marshal(askInput{Questions: testQs})
	if !askOnScreen(q, screenFirst) || !askOnScreen(q, screenSubmit) {
		t.Error("the prompt on screen")
	}
	if askOnScreen(q, screenGone) || askOnScreen(q, "") || askOnScreen([]byte(`{"questions":[]}`), screenFirst) || askOnScreen([]byte(`nonsense`), screenFirst) {
		t.Error("no prompt on screen, or no questions: none")
	}
}

// A database at version 2 without the input column (seen on a real machine, after which every
// hook event was lost) is repaired by the next hook, and no event is lost on the way.
func TestHookRepairsMissingColumn(t *testing.T) {
	os.Remove(hookDB())
	t.Cleanup(func() { closeEvents(); os.Remove(hookDB()) })
	db, err := sql.Open("sqlite", sqliteURI(hookDB(), ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`create table events(id integer primary key, ts real, tty text, event text, session_id text, cwd text, detail text, pids text); pragma user_version = 2;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	in, _ := json.Marshal(askInput{Questions: testQs})
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "session_id": "s1", "tool_name": askTool, "tool_input": json.RawMessage(in)})
	if err := recordHook(bytes.NewReader(b)); err != nil {
		t.Fatalf("the hook on a damaged database: %v", err)
	}
	if q := pendingQuestion(os.Getpid(), hookEvents()); q == nil {
		t.Error("repaired: the question is kept")
	}
}

// A hook that can't record leaves its error for nogt and nogt doctor; the next success clears it.
func TestHookErrorIsKept(t *testing.T) {
	t.Cleanup(func() { os.Remove(hookErrorFile()) })
	noteHookError(fmt.Errorf("no such column: input"))
	if e := hookError(); !strings.Contains(e, "no such column: input") {
		t.Errorf("kept: %q", e)
	}
	noteHookError(nil)
	if e := hookError(); e != "" {
		t.Errorf("cleared: %q", e)
	}
}

// The prompt as a Windows console draws it (Claude Code 2.1.353 on Windows 11, captured through
// nogt): > for ❯, √ for ✔, boxes before the headers, arrows at the ends, and its own last rows.
var winQs = []askQuestion{
	{Question: "Which planet in our solar system has the most confirmed moons?", Header: "Q1 Moons", Options: []askOption{{"Jupiter", ""}, {"Saturn", ""}, {"Uranus", ""}, {"Neptune", ""}}},
	{Question: `What does "HTTP" stand for?`, Header: "Q2 HTTP", Options: []askOption{{"HyperText Transfer Protocol", ""}, {"b", ""}}},
	{Question: "Who painted The Starry Night?", Header: "Q3 Painting", Options: []askOption{{"Vincent van Gogh", ""}, {"b", ""}}},
}

const screenWindows = `> Oh, I wanted to see the wizard
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
←  [ ] Q1 Moons  [ ] Q2 HTTP  [ ] Q3 Painting  √ Submit  →
Which planet in our solar system has the most confirmed moons?
> 1. Jupiter
     The largest planet
  2. Saturn
     The ringed planet
  3. Uranus
     The sideways-tilted ice giant
  4. Neptune
     The farthest planet
  5. Type something.
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  6. Chat about this
Enter to select · Tab/Arrow keys to navigate · Esc to cancel`

func TestReadWizardWindows(t *testing.T) {
	st := readWizard(screenWindows, winQs)
	if !st.open || st.cur != 0 || st.cursor != 0 || st.typing || slices.Contains(st.answered, true) {
		t.Errorf("the Windows prompt: %+v", st)
	}
	answered := strings.Replace(screenWindows, "[ ] Q1 Moons", "[√] Q1 Moons", 1)
	if st := readWizard(answered, winQs); !st.answered[0] || st.answered[1] {
		t.Errorf("an answered question, marked before its header: %+v", st.answered)
	}
	q, _ := json.Marshal(askInput{Questions: winQs})
	if !askOnScreen(q, screenWindows) {
		t.Error("the session shows its question")
	}
}

// The Submit step as a Windows console draws it (win1, Claude Code 2.1.353): each question after
// a dot, its answer on the next line after an arrow.
const screenWindowsSubmit = `> Oh, I wanted to see the wizard

────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
←  [×] Q1 Moons  [×] Q2 HTTP  [×] Q3 Painting  √ Submit  →

Review your answers

 ● Which planet in our solar system has the most confirmed moons?
   → Jupiter
 ● What does "HTTP" stand for?
   → HyperText Transfer Protocol
 ● Who painted The Starry Night?
   → Vincent van Gogh

> 1. Submit answers
  2. Cancel`

func TestReadWizardWindowsSubmit(t *testing.T) {
	st := readWizard(screenWindowsSubmit, winQs)
	if !st.open || st.cur != len(winQs) || st.cursor != 0 {
		t.Errorf("the Windows Submit step: %+v", st)
	}
	want := map[string]string{"Q1 Moons": "Jupiter", "Q2 HTTP": "HyperText Transfer Protocol", "Q3 Painting": "Vincent van Gogh"}
	if !maps.Equal(st.summary, want) {
		t.Errorf("summary %q, want %q", st.summary, want)
	}
	// A narrow console wraps a long question: its first line still names it.
	wrapped := strings.Replace(screenWindowsSubmit, " ● Which planet in our solar system has the most confirmed moons?",
		" ● Which planet in our solar system has\n   the most confirmed moons?", 1)
	if got := readWizard(wrapped, winQs).summary["Q1 Moons"]; got != "Jupiter" {
		t.Errorf("a wrapped question: %q", got)
	}
}
