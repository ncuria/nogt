package main

// Adding a machine without logging in on it (docs/design.md, "Fleet operations").
//
// On a device that's already logged in, "Create join code" makes the machine's join code and a
// one-time link to its build. The person then needs those commands on the new machine. Typing
// them is impractical and messaging them to yourself sends the join code through other services,
// so the hub also makes a short setup link (/s/<code>), single use and good for 30 minutes,
// which the new machine opens to see exactly the commands to run. It never logs in.
//
// The commands are built here, from the address the asking browser used, so they work from the
// new machine's own point of view when it opens the setup link.

import (
	"crypto/rand"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type pendingJoin struct {
	machine, code, platform, file, sha256, dl string
	exp                                       time.Time
}

type setupLinks struct {
	mu sync.Mutex
	m  map[string]*pendingJoin
}

// setupAlphabet leaves out look-alikes (0/o, 1/l/i), since people type these codes.
const setupAlphabet = "23456789abcdefghjkmnpqrstuvwxyz"

// add stores a pending join and returns its setup code, like 7kq9f-m2pxw (10 characters, about
// 50 bits: unguessable in the 30 minutes it lives, with guesses rate-limited too). The dash is
// only for reading: lookups ignore it, spaces and case.
func (l *setupLinks) add(p *pendingJoin) string {
	code := make([]byte, 0, 11)
	for i := 0; i < 10; i++ {
		if i == 5 {
			code = append(code, '-')
		}
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(setupAlphabet)))) // uniform: no modulo bias; never fails (see randToken)
		code = append(code, setupAlphabet[n.Int64()])
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*pendingJoin{}
	}
	for k, x := range l.m {
		if time.Now().After(x.exp) {
			delete(l.m, k)
		}
	}
	l.m[setupKey(string(code))] = p
	return string(code)
}

// take returns a pending join once: the setup link is single use.
func (l *setupLinks) take(code string) *pendingJoin {
	code = setupKey(code)
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.m[code]
	delete(l.m, code)
	if p == nil || time.Now().After(p.exp) {
		return nil
	}
	return p
}

func setupKey(code string) string {
	return strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(code))
}

type joinStep struct {
	Text     string   `json:"text"`
	Commands []string `json:"commands"`
}

// joinSteps: what the new machine runs, using the hub address the asking browser used.
func (sv *Server) joinSteps(r *http.Request, p *pendingJoin) []joinStep {
	scheme := "http"
	if sv.overTLS(r) {
		scheme = "https"
	}
	url := scheme + "://" + r.Host + "/api/machine/download/" + p.file + "?dl=" + p.dl
	join := " join https://" + r.Host + " " + p.code + " --machine " + p.machine
	mins := max(1, int(math.Ceil(time.Until(p.exp).Minutes()))) // "the next 1 minute", never "the next 0"
	span := strconv.Itoa(mins) + " minutes"
	if mins == 1 {
		span = "minute"
	}
	link := "The link works once, for the next " + span + "; the check stops if the file isn’t exactly the build this hub has."
	ok := `Every line should start with "ok", and the "list" line should count the Claude sessions you have open. ` +
		`A line starting with "FAIL" says what went wrong; the usual cause is that no Claude session is running yet.`
	connect := "Connect to the hub and leave it running. Within a few seconds " + p.machine + " shows as online on the hub’s Machines page, " +
		"and its sessions appear on the Sessions page. Try sending one a message."
	if strings.HasPrefix(p.platform, "windows") {
		return []joinStep{
			{"Download nogt and check it. " + link, []string{"Invoke-WebRequest -UseBasicParsing -OutFile nogt.exe '" + url + "'; if ((Get-FileHash nogt.exe).Hash -ne '" +
				strings.ToUpper(p.sha256) + "') { Remove-Item nogt.exe; throw 'the download did not match; make a new join code' }"}},
			{"Check that nogt can see your Claude sessions. This only looks; it never types. " + ok, []string{`.\nogt.exe doctor`}},
			{connect, []string{`.\nogt.exe` + join}},
			{`Once that works, install it. Stop it with Ctrl+C, then run this. nogt copies itself to %LOCALAPPDATA%\Programs\nogt ` +
				"and starts hidden at every logon. No admin rights needed. To remove it later, run the second line.",
				[]string{`.\nogt.exe install`, `& "$env:LOCALAPPDATA\Programs\nogt\nogt.exe" uninstall`}},
		}
	}
	return []joinStep{
		{"Download nogt, check it and put it in place. " + link, []string{"curl -fsSLo nogt '" + url + "' && echo '" + p.sha256 +
			"  nogt' | shasum -a 256 -c - && chmod +x nogt && mkdir -p ~/.nogt/bin && mv nogt ~/.nogt/bin/nogt"}},
		{"Check that nogt can see your Claude sessions, in Terminal.app. This only looks; it never types. " + ok +
			" If macOS asks whether Terminal may control Terminal, allow it.", []string{"~/.nogt/bin/nogt doctor"}},
		{connect, []string{"~/.nogt/bin/nogt" + join}},
		{"Once that works, keep it running in the background. Stop it with Ctrl+C, then run this from Terminal.app " +
			"(nogt types into your tabs with Terminal’s permission). Run it again after a restart, or have it start at login (README, \"Start it at login\").",
			[]string{"nohup ~/.nogt/bin/nogt run --join >/dev/null 2>&1 &"}},
	}
}

// rejoinStep: what a machine that's already set up runs to take its new code: no download. The
// nogt running there switches to it (see watchJoinFile).
func rejoinStep(r *http.Request, p *pendingJoin) joinStep {
	join := " join https://" + r.Host + " " + p.code + " --machine " + p.machine
	bin := "~/.nogt/bin/nogt"
	if strings.HasPrefix(p.platform, "windows") {
		bin = `& "$env:LOCALAPPDATA\Programs\nogt\nogt.exe"`
	}
	return joinStep{"On " + p.machine + ", run this. It saves the new code, and the nogt already running there switches to it within a few seconds. " +
		"Nothing to download.", []string{bin + join}}
}

// setupPage is GET /s/{code}: the page the new machine opens. It holds nothing secret itself;
// its script fetches the steps (once) from /api/setup/{code}.
func (sv *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	sv.file(w, "setup.html", "text/html; charset=utf-8")
}

// setupSteps is GET /api/setup/{code}, no cookie: the new machine's commands, once.
func (sv *Server) setupSteps(w http.ResponseWriter, r *http.Request) {
	if !sv.setupLimit.allow(sv.clientIP(r)) {
		writeJSON(w, 429, map[string]string{"error": "too many tries; wait a minute"})
		return
	}
	p := sv.setups.take(r.PathValue("code"))
	if p == nil {
		writeJSON(w, 404, map[string]string{"error": "this setup link has been used or has expired; make a new join code on the hub’s Machines page"})
		return
	}
	logf("setup link opened for %s by %s", p.machine, sv.clientIP(r))
	writeJSON(w, 200, map[string]any{"machine": p.machine, "platform": p.platform, "steps": sv.joinSteps(r, p)})
}
