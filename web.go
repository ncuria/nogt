package main

// HTTP: the web UI and API, auth, and `nogt serve`.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ncuria/nogt/internal/driver"

	"github.com/ncuria/nogt/internal/fleet"
)

//go:embed ui
var embeddedUI embed.FS

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

// logOnce logs a condition the first time it's seen under key, and again only if it changes; an
// empty msg means it's over, so its next occurrence is logged again. For things checked every
// few seconds, which would otherwise fill the log with the same line.
var logOnceMu sync.Mutex
var loggedOnce = map[string]string{}

// errText: prefix plus err's text, or "" for no error (logOnce's "it's over").
func errText(prefix string, err error) string {
	if err == nil {
		return ""
	}
	return prefix + err.Error()
}

func logOnce(key, msg string) {
	logOnceMu.Lock()
	defer logOnceMu.Unlock()
	if msg == "" { // over: forgotten, so the map holds only what's going on now
		delete(loggedOnce, key)
		return
	}
	if loggedOnce[key] != msg {
		logf("%s", msg)
	}
	loggedOnce[key] = msg
}

// ---- auth -----------------------------------------------------------------

// minToken: a shorter web token is refused. An empty or truncated token file must never mean
// "no password".
const minToken = 20

// loadToken reads the web token, making one on first use. Only a missing file is made: any other
// trouble reading it (its owner or mode changed, say) is an error, never a new token.
func loadToken() (string, error) {
	t, err := readToken()
	if !errors.Is(err, fs.ErrNotExist) {
		return t, err
	}
	if err := os.MkdirAll(nogtDir, 0o700); err != nil {
		return "", err
	}
	// Written under another name, then linked into place, which fails if the file exists: a start
	// racing this one either wins or reads the finished file. (Where links aren't possible, the
	// file is created exclusively and then written; readToken waits a moment for that.)
	tmp, err := os.CreateTemp(nogtDir, "web-token.new-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	t = randToken(24)
	_, err = tmp.WriteString(t)
	if err = errors.Join(err, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		return "", err
	}
	err = os.Link(tmp.Name(), tokenFile())
	if errors.Is(err, fs.ErrExist) {
		return readToken() // another start made it a moment ago
	}
	if err != nil { // a filesystem without hard links (exFAT, some network mounts): create it exclusively instead
		f, cerr := os.OpenFile(tokenFile(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(cerr, fs.ErrExist) {
			return readToken()
		}
		if cerr != nil {
			return "", cerr
		}
		_, err = f.WriteString(t)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			_ = os.Remove(tokenFile()) // never leave an empty token behind: the next start makes one
			return "", err
		}
	}
	return t, nil
}

func readToken() (string, error) {
	b, err := os.ReadFile(tokenFile())
	if err != nil {
		return "", err
	}
	// Short but brand new: another start may still be writing it (see loadToken). Wait a moment.
	for i := 0; i < 20 && len(strings.TrimSpace(string(b))) < minToken; i++ {
		st, serr := os.Stat(tokenFile())
		if serr != nil || time.Since(st.ModTime()) > 2*time.Second {
			break
		}
		time.Sleep(50 * time.Millisecond)
		if b, err = os.ReadFile(tokenFile()); err != nil {
			return "", err
		}
	}
	t := strings.TrimSpace(string(b))
	if len(t) < minToken {
		return "", fmt.Errorf("%s holds a token of %d characters; at least %d are needed. Delete the file and nogt will make a new one", tokenFile(), len(t), minToken)
	}
	return t, nil
}

// urlMain prints the login link for this machine's page: its address with the web token. The
// token is the password, so nogt prints it only here, when asked, and never into a log.
func urlMain(args []string) {
	h, err := loadHubInfo()
	if err != nil {
		fmt.Fprintln(os.Stderr, "this machine doesn't serve the page (start the hub with nogt run or nogt serve; a joined machine is reached through its hub)")
		os.Exit(1)
	}
	t, err := loadToken()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if h.Browser == "" { // behind a proxy started without --name: the address is the proxy's
		fmt.Println("This hub runs behind a proxy and doesn't know its address (start it with --name to fix that).")
		fmt.Println("Add this to the https address your proxy serves it on:")
		fmt.Println("  /?t=" + t)
		return
	}
	fmt.Println(h.Browser + "/?t=" + t)
}

// limiter allows 10 attempts a minute from each address (logins, and setup-link lookups). There's
// no overall cap: nogt runs on a LAN or a private network, not as a public service, and a cap
// shared by everyone would let anyone who can reach the port lock everyone else out. Guessing is
// hopeless anyway: nogt's own token is 192 bits, and one you write yourself must be 20 characters
// or more.
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (l *limiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	recent := func(ts []time.Time) []time.Time {
		kept := ts[:0]
		for _, t := range ts {
			if now.Sub(t) < time.Minute {
				kept = append(kept, t)
			}
		}
		return kept
	}
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	for k, ts := range l.hits {
		if l.hits[k] = recent(ts); len(l.hits[k]) == 0 {
			delete(l.hits, k)
		}
	}
	if len(l.hits[ip]) >= 10 {
		return false
	}
	l.hits[ip] = append(l.hits[ip], now)
	return true
}

var safeNext = regexp.MustCompile(`^/[\w/.-]*(#/[\w.:%@-]*)?$`) // a path on this site, and perhaps a session after the #
var iconRe = regexp.MustCompile(`^[a-z0-9-]+\.png$`)

// ---- server ------------------------------------------------------------------

type Server struct {
	s           *Sessions
	settings    *settingsStore // the Settings page's options (settings.go)
	passkeys    *passkeyStore  // registered passkeys (passkeys.go)
	challenges  challengeStore // one-time passkey challenges
	joins       joinAuth
	stopping    chan struct{} // closed on shutdown: open long-polls answer at once
	dl          dlTokens      // one-time download links for updates
	behindProxy bool          // TLS is terminated by a reverse proxy in front of us
	push        *pushStore    // Web Push: VAPID key and subscribed devices
	token       string
	pin         string     // this hub's key fingerprint, in join codes; empty when its certificate is verified normally
	httpsOnly   bool       // a real certificate (--tls-dir): the plain side only redirects to HTTPS
	limit       limiter    // login attempts
	setupLimit  limiter    // setup-link lookups
	setups      setupLinks // pending joins, for their setup links
	ui          fs.FS

	// Waits in this machine's connection to its hub; zero means the default. Tests shorten them.
	joinBackoff, supersededWait time.Duration
	joinWatchEvery              time.Duration // how often a joined machine checks join.json for a new code (default 3 s)
	onRestart                   func()        // tests: instead of exiting for the supervisor to restart this process

	handler  http.Handler // the routes, built in newServer
	updating atomic.Bool  // an update of this machine is under way
}

func newServer(s *Sessions, token string, behindProxy bool) *Server {
	ui, err := fs.Sub(embeddedUI, "ui")
	if err != nil {
		panic(err) // the UI is compiled in: this can't happen
	}
	sv := &Server{s: s, token: token, behindProxy: behindProxy, ui: ui, stopping: make(chan struct{}), push: loadPushStore(), settings: loadSettings(), passkeys: loadPasskeys()}
	s.joined, s.joinedNames, s.joinExpires = sv.joins.has, sv.joins.names, sv.joins.expires
	sv.handler = sv.routes()
	return sv
}

func (sv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	if sv.httpsOnly {
		if r.TLS == nil && r.URL.Path != "/healthz" && !inProcess(r) {
			http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		if r.TLS != nil {
			// A day, not a year: HSTS covers every port on this name, and someone may run other
			// plain-HTTP services there (a dev server on another port, say).
			h.Set("Strict-Transport-Security", "max-age=86400")
		}
	}
	sv.handler.ServeHTTP(w, r)
}

// routes: what each path does. Anything a browser fetches without a cookie (the home-screen
// assets), the machines' own endpoints (join token) and one-time downloads come first; every
// other page and API call needs the cookie, and writes pass the Origin and JSON checks too.
func (sv *Server) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		sv.file(w, "manifest.webmanifest", "application/manifest+json")
	})
	// What every page shares, the login and setup pages included: no secrets, no login needed.
	m.HandleFunc("GET /ui.css", func(w http.ResponseWriter, r *http.Request) { sv.file(w, "ui.css", "text/css; charset=utf-8") })
	m.HandleFunc("GET /ui.js", func(w http.ResponseWriter, r *http.Request) { sv.file(w, "ui.js", "text/javascript; charset=utf-8") })
	m.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Service-Worker-Allowed", "/")
		sv.file(w, "sw.js", "text/javascript; charset=utf-8")
	})
	m.HandleFunc("GET /icons/{file}", func(w http.ResponseWriter, r *http.Request) {
		if !iconRe.MatchString(r.PathValue("file")) {
			http.NotFound(w, r)
			return
		}
		sv.file(w, "icons/"+r.PathValue("file"), "image/png")
	})
	m.HandleFunc("POST /api/machine/sync", sv.machineSync)
	m.HandleFunc("POST /api/machine/results", sv.machineResults)
	m.HandleFunc("GET /api/machine/download/{file}", sv.machineDownload)
	m.HandleFunc("GET /s/{code}", sv.setupPage)          // a new machine's setup link: no cookie, single use
	m.HandleFunc("GET /api/setup/{code}", sv.setupSteps) // what that page shows
	m.HandleFunc("POST /login", sv.login)
	m.Handle("POST /login/passkey/begin", sv.crossChecked(sv.passkeyLoginBegin)) // no login yet: these log you in
	m.Handle("POST /login/passkey", sv.crossChecked(sv.passkeyLogin))
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { // for nogt run's health check
		_, _ = io.WriteString(w, "ok")
	})

	m.HandleFunc("GET /{$}", sv.index)
	m.Handle("GET /machines", sv.page(sv.machinesPage))
	m.Handle("GET /settings", sv.page(sv.settingsPage))
	m.Handle("GET /download", sv.page(sv.machinesPage)) // the page, scrolled to Downloads
	m.Handle("GET /download/{file}", sv.page(sv.downloadFile))

	m.Handle("GET /api/info", sv.api(sv.info))
	m.Handle("GET /api/sessions", sv.api(sv.sessions))
	m.Handle("GET /api/machines", sv.api(sv.machines))
	m.Handle("GET /api/builds", sv.api(sv.builds))
	m.Handle("GET /api/tail", sv.api(sv.tail))
	for _, p := range []string{"/api/changes", "/api/diff", "/api/files", "/api/file", "/api/dir"} {
		m.Handle("GET "+p, sv.api(sv.repo))
	}
	m.Handle("GET /api/push/key", sv.api(sv.pushKey))

	m.Handle("POST /api/stepup", sv.write(sv.stepUp))
	m.Handle("GET /api/stepup/check", sv.api(sv.stepUpCheck))
	m.Handle("POST /api/stepup/passkey/begin", sv.write(sv.stepUpPasskeyBegin))
	m.Handle("POST /api/stepup/passkey", sv.write(sv.stepUpPasskey))
	m.Handle("GET /api/passkeys", sv.api(sv.passkeyList))
	m.Handle("POST /api/passkeys/begin", sv.write(sv.passkeyBegin))
	m.Handle("POST /api/passkeys/add", sv.write(sv.passkeyAdd))
	m.Handle("POST /api/passkeys/remove", sv.write(sv.passkeyRemove))
	m.Handle("GET /api/settings", sv.api(sv.settingsGet))
	m.Handle("POST /api/settings", sv.write(sv.settingsSet))
	m.Handle("POST /api/send", sv.write(sv.input))
	m.Handle("POST /api/keys", sv.write(sv.input))
	m.Handle("POST /api/answer", sv.write(sv.answer))
	m.Handle("POST /api/push/subscribe", sv.write(sv.pushAPI))
	m.Handle("POST /api/push/unsubscribe", sv.write(sv.pushAPI))
	m.Handle("POST /api/push/test", sv.write(sv.pushAPI))
	m.Handle("POST /api/join-token", sv.write(sv.joinToken))
	m.Handle("POST /api/machines/update", sv.write(sv.updateMachine))
	m.Handle("POST /api/machines/update-all", sv.write(sv.updateAll))
	m.Handle("POST /api/machines/remove", sv.write(sv.removeMachine))
	m.Handle("POST /api/self-update", sv.write(sv.selfUpdate)) // from this machine's hub, through execLocal

	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/"):
			writeJSON(w, 404, map[string]string{"error": "not found"})
		case !sv.authed(r):
			sv.loginPage(w, r, r.URL.Path, "")
		default:
			http.NotFound(w, r)
		}
	})
	return m
}

// page: a logged-in page; otherwise the login form.
func (sv *Server) page(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sv.authed(r) {
			sv.loginPage(w, r, r.URL.Path, "")
			return
		}
		h(w, r)
	})
}

// api: a logged-in API call.
func (sv *Server) api(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sv.authed(r) {
			writeJSON(w, 401, map[string]string{"error": "not logged in"})
			return
		}
		sv.s.touch()
		h(w, r)
	})
}

// write: a logged-in API call that changes something. Cross-site requests are refused: the
// cookie is SameSite, and a request must also come from this origin and carry JSON.
func (sv *Server) write(h http.HandlerFunc) http.Handler {
	return sv.api(func(w http.ResponseWriter, r *http.Request) {
		if err := crossOrigin.Check(r); err != nil {
			writeJSON(w, 403, map[string]string{"error": "cross-origin"})
			return
		}
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			writeJSON(w, 415, map[string]string{"error": "json only"})
			return
		}
		h(w, r)
	})
}

// crossChecked: a request that needs no login yet (logging in with a passkey) but, like a write,
// must come from this origin and carry JSON.
func (sv *Server) crossChecked(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := crossOrigin.Check(r); err != nil {
			writeJSON(w, 403, map[string]string{"error": "cross-origin"})
			return
		}
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			writeJSON(w, 415, map[string]string{"error": "json only"})
			return
		}
		h(w, r)
	})
}

// crossOrigin refuses writes another site's page makes in your browser (Sec-Fetch-Site, or an
// Origin that isn't this host).
var crossOrigin = http.NewCrossOriginProtection()

func (sv *Server) authed(r *http.Request) bool {
	c, err := r.Cookie("nogt")
	return err == nil && sv.isToken(c.Value)
}

// isToken: whether a presented value is the web token. Never true for an empty value, whatever
// the token is.
func (sv *Server) isToken(v string) bool {
	return v != "" && len(sv.token) >= minToken && subtle.ConstantTimeCompare([]byte(v), []byte(sv.token)) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		code, b = 500, []byte(`{"error":"could not encode the answer"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(b) // a client that went away gets nothing; there's no one left to tell
}

func writeRaw(w http.ResponseWriter, raw json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, err error) {
	var br badRequest
	var de *driver.Error
	var off machineOffline
	var he httpError
	switch {
	case errors.As(err, &he):
		writeJSON(w, he.code, map[string]string{"error": he.msg})
	case errors.As(err, &br):
		writeJSON(w, 400, map[string]string{"error": br.msg})
	case errors.As(err, &off):
		writeJSON(w, 503, map[string]string{"error": off.msg})
	case errors.As(err, &de): // the machine's driver ran and failed: not the client's fault
		writeJSON(w, 502, map[string]string{"error": de.Error()})
	default:
		writeJSON(w, 500, map[string]string{"error": err.Error()})
	}
}

func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return false
	}
	return true
}

func (sv *Server) loginOK(w http.ResponseWriter, r *http.Request, next string) {
	if !safeNext.MatchString(next) || strings.HasPrefix(next, "//") {
		next = "/"
	}
	sv.setLoginCookies(w, r)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// setLoginCookies logs this browser in: the login cookie, and when it logged in (for the first
// passkey's exemption: see passkeys.go).
func (sv *Server) setLoginCookies(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "nogt", Value: sv.token, Path: "/", MaxAge: 365 * 86400,
		HttpOnly: true, Secure: sv.overTLS(r), SameSite: http.SameSiteLaxMode})
	sv.setLoginStamp(w, r)
}

// clientIP: the address a request came from. Behind a proxy that's the last X-Forwarded-For
// entry, the one the proxy itself added; earlier entries are whatever the client claimed.
func (sv *Server) clientIP(r *http.Request) string {
	if sv.behindProxy {
		if f := lastForwarded(r, "X-Forwarded-For"); f != "" {
			return f
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// lastForwarded: the last value of a header a proxy adds to. Proxies either rewrite the header or
// append to it, as another line or after a comma; either way the proxy's own value comes last,
// and anything before it is whatever the client sent.
func lastForwarded(r *http.Request, name string) string {
	lines := r.Header.Values(name)
	if len(lines) == 0 {
		return ""
	}
	parts := strings.Split(lines[len(lines)-1], ",")
	return strings.TrimSpace(parts[len(parts)-1])
}

func (sv *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		sv.loginPage(w, r, "/", "That didn’t arrive in one piece. Try again.")
		return
	}
	next := r.PostForm.Get("next")
	if next == "" {
		next = "/"
	}
	if !sv.limit.allow(sv.clientIP(r)) {
		sv.loginPage(w, r, next, "Too many attempts. Wait a minute.")
		return
	}
	if sv.isToken(strings.TrimSpace(r.PostForm.Get("password"))) {
		logf("login ok from %s", sv.clientIP(r))
		sv.loginOK(w, r, next)
		return
	}
	logf("login FAILED from %s", sv.clientIP(r))
	time.Sleep(time.Second)
	sv.loginPage(w, r, next, "Wrong token.")
}

// hubAccount: the username the login page and the step-up prompt give a password manager:
// "nogt @ " and the address the page was reached by.
func hubAccount(r *http.Request) string { return "nogt @ " + r.Host }

func (sv *Server) loginPage(w http.ResponseWriter, r *http.Request, next, errMsg string) {
	b, err := fs.ReadFile(sv.ui, "login.html")
	if err != nil {
		http.Error(w, "login page missing", 500)
		return
	}
	// The fixed username in the form lets password managers save the token as "nogt @ this address".
	// The username names the hub, so a password manager keeps each hub's token apart (and the
	// step-up prompt, which uses the same name, finds it).
	page := strings.NewReplacer("{next}", html.EscapeString(next), "{error}", html.EscapeString(errMsg),
		"{user}", html.EscapeString(hubAccount(r)), "{passkeys}", map[bool]string{true: "yes", false: ""}[sv.passkeys.count() > 0]).Replace(string(b))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	setCSP(w.Header(), page)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, page)
}

var inlineScript = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// setCSP sends a Content-Security-Policy for one HTML page: only that page's own inline scripts
// (by hash) may run, nothing is loaded from elsewhere, and it can't be framed. So text that ever
// slips into the page as HTML (from another machine's JSON, say) still can't run script.
func setCSP(h http.Header, page string) {
	scripts := []string{}
	for _, m := range inlineScript.FindAllStringSubmatch(page, -1) {
		sum := sha256.Sum256([]byte(m[1]))
		scripts = append(scripts, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	scripts = append(scripts, "'self'") // /ui.js, which every page loads
	h.Set("Content-Security-Policy", "default-src 'self'; script-src "+strings.Join(scripts, " ")+
		"; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; worker-src 'self'"+
		"; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
}

func (sv *Server) file(w http.ResponseWriter, name, ctype string) {
	b, err := fs.ReadFile(sv.ui, name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(ctype, "text/html") {
		setCSP(w.Header(), string(b))
	}
	_, _ = w.Write(b)
}

// ---- pages and reads ------------------------------------------------------------

// index is the app, or the one-step login from a login link (/?t=<token>).
func (sv *Server) index(w http.ResponseWriter, r *http.Request) {
	if t := r.URL.Query().Get("t"); t != "" { // the same limit and log as the login form
		if !sv.limit.allow(sv.clientIP(r)) {
			sv.loginPage(w, r, "/", "Too many attempts. Wait a minute.")
			return
		}
		if sv.isToken(t) {
			logf("login ok from %s (login link)", sv.clientIP(r))
			sv.loginOK(w, r, "/")
			return
		}
		logf("login FAILED from %s (login link)", sv.clientIP(r))
		time.Sleep(time.Second)
		sv.loginPage(w, r, "/", "That login link is wrong or out of date.")
		return
	}
	if !sv.authed(r) {
		sv.loginPage(w, r, "/", "")
		return
	}
	sv.file(w, "index.html", "text/html; charset=utf-8")
}

func (sv *Server) machinesPage(w http.ResponseWriter, r *http.Request) {
	sv.file(w, "machines.html", "text/html; charset=utf-8")
}

func (sv *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	sv.file(w, "settings.html", "text/html; charset=utf-8")
}

func (sv *Server) info(w http.ResponseWriter, r *http.Request) {
	s := sv.s
	writeJSON(w, 200, map[string]any{"machine": s.machine, "driver": s.driver.Caps, "version": version,
		"os": runtime.GOOS, "arch": runtime.GOARCH, "update_error": lastUpdateError(), "proto": fleet.Proto, "pin": sv.pin})
}

func (sv *Server) sessions(w http.ResponseWriter, r *http.Request) {
	list, err := sv.s.get(listTTL, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, list)
}

func (sv *Server) machines(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, sv.s.machines())
}

// builds is GET /api/builds: what the Machines page offers.
func (sv *Server) builds(w http.ResponseWriter, r *http.Request) {
	type file struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	out := map[string]any{"hub_version": version, "pin": sv.pin, "files": []file{}}
	if m, err := loadManifest(); err == nil {
		files := []file{}
		for n, f := range m.Files {
			files = append(files, file{n, f.Size, f.SHA256})
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		out["version"], out["built"], out["files"] = m.Version, m.Built, files
	}
	writeJSON(w, 200, out)
}

func (sv *Server) tail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rm, local, err := sv.s.resolve(q.Get("id"), false)
	if err != nil {
		writeErr(w, err)
		return
	}
	n, _ := strconv.Atoi(q.Get("n")) // missing or bad: the default below
	if n <= 0 {
		n = 120
	}
	n = min(max(n, 10), maxReadLines)
	if rm != nil {
		var raw json.RawMessage
		if err := rm.call("GET", tailQuery(local, n), nil, 20*time.Second, &raw); err != nil {
			writeErr(w, err)
			return
		}
		writeRaw(w, raw)
		return
	}
	noteViewed(local) // someone is looking at this session on a phone (askwait.go)
	raw, err := sv.s.tail(local, n)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeRaw(w, raw)
}

// repo serves the Files view: /api/changes, /api/diff, /api/files, /api/file and /api/dir. The
// machine that owns the session reads its own repository.
//
// With ignored=1, Files also reaches what git ignores ("Show ignored"): listing it is free, but
// opening one of its files needs a step-up. For a session on another machine, the hub checks the
// step-up and vouches for it (vouch=1), and the machine takes that word only from its hub.
func (sv *Server) repo(w http.ResponseWriter, r *http.Request) {
	q, p := r.URL.Query(), r.URL.Path
	ignored := q.Get("ignored") == "1"
	if p == "/api/file" && ignored && !sv.steppedUp(r) && !vouched(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	rm, local, err := sv.s.resolve(q.Get("id"), false)
	if err != nil {
		writeErr(w, err)
		return
	}
	if rm != nil {
		v := url.Values{"id": {local}}
		if p == "/api/diff" || p == "/api/file" || p == "/api/dir" {
			v.Set("path", q.Get("path"))
		}
		if ignored {
			v.Set("ignored", "1")
			if p == "/api/file" {
				v.Set("vouch", "1") // checked just above
			}
		}
		var raw json.RawMessage
		if err := rm.call("GET", p+"?"+v.Encode(), nil, 30*time.Second, &raw); err != nil {
			writeErr(w, err)
			return
		}
		writeRaw(w, raw)
		return
	}
	cwd := sv.s.localCwd(local)
	if cwd == "" {
		writeErr(w, badRequest{"no working directory known for " + local})
		return
	}
	switch p {
	case "/api/files":
		fl, root, err := gitFiles(cwd)
		if err != nil {
			writeErr(w, err)
			return
		}
		if fl.Repo {
			describeRepo(&fl, root)
		}
		fl.capList()
		if ignored {
			if _, err := filesIgnored(cwd, &fl); err != nil {
				writeErr(w, err)
				return
			}
		}
		writeJSON(w, 200, fl)
	case "/api/dir":
		if !ignored {
			writeErr(w, badRequest{"a folder is listed this way only with ignored=1"})
			return
		}
		dl, err := ignoredDir(cwd, q.Get("path"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, dl)
	case "/api/file":
		view, what := gitFile, "file viewed"
		if ignored {
			view, what = ignoredFile, "ignored file viewed"
		}
		fv, err := view(cwd, q.Get("path"))
		if err != nil {
			writeErr(w, err)
			return
		}
		logf("%s: %s %s", what, local, q.Get("path"))
		writeJSON(w, 200, fv)
	case "/api/changes":
		cs, err := gitChanges(cwd)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, cs)
	default: // /api/diff
		diff, err := gitDiff(cwd, q.Get("path"))
		if err != nil {
			writeErr(w, err)
			return
		}
		logf("diff viewed: %s %s", local, q.Get("path"))
		writeJSON(w, 200, map[string]string{"path": q.Get("path"), "diff": diff})
	}
}

// ---- input --------------------------------------------------------------------------

// maxKeys: the most keys one request may press. Nobody needs more, and a long list would hold the
// terminal's input for its whole length.
const maxKeys = 16

// inputReq is the body of /api/send and /api/keys, as the page sends it and as the hub passes it
// on to the machine (with the machine's own id). Unknown fields are dropped, not relayed.
type inputReq struct {
	ID     string   `json:"id"`
	Pid    int      `json:"pid,omitempty"`    // the Claude the page is showing (see below)
	Text   string   `json:"text,omitempty"`   // send
	Submit *bool    `json:"submit,omitempty"` // send; missing means true
	Keys   []string `json:"keys,omitempty"`   // keys
}

// input is POST /api/send {id, pid, text, submit} and POST /api/keys {id, pid, keys}.
func (sv *Server) input(w http.ResponseWriter, r *http.Request) {
	s := sv.s
	var b inputReq
	if !decode(w, r, 1<<20, &b) {
		return
	}
	rm, local, err := s.resolve(b.ID, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	var raw json.RawMessage
	if rm != nil {
		// The machine checks with its own driver's keys, its own Esc guard and its own pid check.
		b.ID = local
		err = rm.call("POST", r.URL.Path, b, 20*time.Second, &raw)
		logf("%s %s:%s via its machine%s", strings.TrimPrefix(r.URL.Path, "/api/"), rm.name, local, errText(": failed: ", err))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeRaw(w, raw)
		return
	}
	// Terminal IDs get reused (macOS hands a new tab the lowest free tty), so the page sends the pid
	// of the Claude it's showing. If that terminal now runs a different Claude, refuse: the text
	// was meant for the other one.
	if b.Pid <= 0 { // required, so the check below can't be skipped by leaving it out
		writeJSON(w, 400, map[string]string{"error": "which Claude session? (reload the page)"})
		return
	}
	now, asking := s.liveSession(local)
	if now != b.Pid {
		writeJSON(w, 409, map[string]string{"error": "this terminal now runs a different Claude session; nothing was sent"})
		return
	}
	// While Claude is asking for permission, what's typed goes to its menu, and the Return after it
	// would pick whichever answer is highlighted: so text waits until the question is answered.
	if r.URL.Path == "/api/send" && asking {
		writeJSON(w, 409, map[string]string{"error": "Claude is asking for permission: answer it with the keys first (1, 2, 3 or Esc); nothing was sent"})
		return
	}
	if r.URL.Path == "/api/send" {
		text := plainText(b.Text)
		if strings.TrimSpace(text) == "" {
			writeJSON(w, 400, map[string]string{"error": "nothing to send"})
			return
		}
		args := []string{"send", local}
		if b.Submit != nil && !*b.Submit {
			args = append(args, "--no-submit")
		}
		raw, err = s.driver.Call(&text, args...)
		logf("send %s %d chars%s", local, len(text), errText(": failed: ", err))
	} else {
		keys := b.Keys
		if len(keys) > maxKeys {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("at most %d keys at a time", maxKeys)})
			return
		}
		if len(keys) == 0 || !allIn(keys, s.driver.Caps.Keys) {
			writeJSON(w, 400, map[string]string{"error": "keys available here: " + strings.Join(s.driver.Caps.Keys, " ")})
			return
		}
		if err = s.esc.check(local, keys); err == nil {
			raw, err = s.driver.Call(nil, append([]string{"keys", local}, keys...)...)
			logf("keys %s %s%s", local, strings.Join(keys, " "), errText(": failed: ", err))
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	noteSent(local) // nogt's input: if Claude asks next, it's answered through nogt (askwait.go)
	s.invalidate()  // status likely changed
	writeRaw(w, raw)
}

// plainText keeps sent text to text: line breaks and tabs stay, other control characters (Esc
// above all) are dropped. Text is typed as a bracketed paste, and an escape sequence inside it
// could end the paste early and run the rest as keystrokes. Keys have their own endpoint.
func plainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return '\n'
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return -1
		}
		return r
	}, s)
}

func allIn(keys, allowed []string) bool {
	for _, k := range keys {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}

// ---- nogt serve -------------------------------------------------------------

type serveFlags struct {
	host, driver, tlsDir, name, machine                   string
	port                                                  int
	portSet, allowSleep, join, behindProxy, allInterfaces bool
}

// defaultDriver: the terminal driver for this platform. Linux has none yet, so a Linux machine
// is a hub without terminals of its own.
func defaultDriver() string {
	switch runtime.GOOS {
	case "windows":
		return "windows-console"
	case "darwin":
		return "terminal-app"
	}
	return "none"
}

func parseServeFlags(fsName string, args []string, extra func(*flag.FlagSet)) serveFlags {
	var f serveFlags
	set := flag.NewFlagSet(fsName, flag.ExitOnError)
	set.StringVar(&f.host, "host", "", "bind address (default: the driver’s LAN address)")
	set.IntVar(&f.port, "port", 7420, "port")
	set.StringVar(&f.driver, "driver", defaultDriver(), "driver name (nogt-driver-<name>)")
	set.StringVar(&f.machine, "machine", "", "machine name (default: from the driver)")
	set.BoolVar(&f.join, "join", false, "connect to the hub in ~/.nogt/join.json; don’t listen unless --port is given")
	set.BoolVar(&f.behindProxy, "behind-proxy", false, "behind a TLS-terminating reverse proxy (Caddy etc.): trust X-Forwarded-Proto/-For")
	set.BoolVar(&f.allInterfaces, "allow-all-interfaces", false, "allow --host 0.0.0.0 (only inside a container, where the port mapping decides exposure)")
	set.StringVar(&f.tlsDir, "tls-dir", "", "folder with a certificate and key (acme.sh: fullchain.cer + <name>.key; tailscale cert: <name>.crt + <name>.key)")
	set.StringVar(&f.name, "name", "", "public name for the printed URL, e.g. nogt.example.net")
	set.BoolVar(&f.allowSleep, "allow-sleep", false, "don’t ask the driver to keep the machine awake")
	if extra != nil {
		extra(set)
	}
	_ = set.Parse(args) // ExitOnError: a bad flag has already exited
	set.Visit(func(fl *flag.Flag) { f.portSet = f.portSet || fl.Name == "port" })
	return f
}

type hostInfo struct {
	Name  string `json:"name"`
	LanIP string `json:"lan_ip"`
}

func driverHost(d *driver.Driver) hostInfo {
	var h hostInfo
	if raw := d.Optional("host"); raw != nil {
		_ = json.Unmarshal(raw, &h) // a driver without host info: fall back to the hostname
	}
	if h.Name == "" {
		h.Name, _ = os.Hostname()
		h.Name = strings.SplitN(h.Name, ".", 2)[0]
	}
	return h
}

func serveMain(args []string) {
	takeRollbackNote() // if this machine's supervisor just undid an update, say so
	clearHealth()      // a note left under this pid by some earlier server isn't this one's
	f := parseServeFlags("serve", args, nil)
	d, err := NewDriver(f.driver)
	if err != nil {
		log.Fatal(err)
	}
	hi := driverHost(d)
	if hi.Name, err = machineName(f.machine, hi.Name); err != nil {
		fatalEnv(err)
	}
	host := f.host
	if host == "" {
		host = hi.LanIP
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() && !f.allInterfaces {
		fatalEnv(errors.New("refusing to bind all interfaces; pass a specific LAN IP (or --allow-all-interfaces inside a container)"))
	}
	var cfg joinConfig
	if f.join {
		if cfg, err = loadJoin(); err != nil {
			fatalEnv(fmt.Errorf("join: %v (run: nogt join <hub-url> <join-code>)", err))
		}
	}
	token, err := loadToken()
	if err != nil {
		fatalEnv(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sv := newServer(NewSessions(d, hi.Name), token, f.behindProxy)
	go sv.watchForPush(ctx)
	go keepDriversInUse(ctx, d.Path)
	awake := !f.allowSleep && d.Optional("keep-awake", strconv.Itoa(os.Getpid())) != nil
	if f.join && !f.portSet { // no listener: everything goes through the hub
		fmt.Printf("nogt %s on %s: joined to %s (driver %s, keep-awake %v)\n", version, hi.Name, cfg.Hub, d.Name, awake)
		sv.runJoin(ctx, cfg)
		return
	}

	// Everything the server's settings depend on is decided before anything starts using them.
	cert, err := sv.setupTLS(f, host, hi)
	if err != nil {
		fatalEnv(err)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(f.port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fatalEnv(err) // the port is taken, most likely: not this build's fault
	}
	if !f.join {
		// A hub is healthy once it serves (a joined machine once it reaches its hub). Written until a
		// write succeeds: on Windows a reader can briefly block it.
		go func() {
			for !serverHealth.isHealthy() {
				serverHealth.note(stateHealthy)
				time.Sleep(5 * time.Second)
			}
		}()
	}
	browser := sv.announce(f, host, hi.Name)
	if f.join {
		fmt.Printf("nogt %s on %s: joined to %s (driver %s, keep-awake %v)\n", version, hi.Name, cfg.Hub, d.Name, awake)
		go sv.runJoin(ctx, cfg)
	}
	fmt.Printf("nogt %s on %s: serving on %s (driver %s, keep-awake %v)\n", version, hi.Name, addr, d.Name, awake)
	if f.join { // only a hub writes hub.json, which nogt url reads
		fmt.Printf("  open %s; log in with the token in %s (it's never logged)\n", browser, tokenFile())
	} else {
		fmt.Printf("  open %s; to log in, run nogt url on this machine (the token is never logged)\n", browser)
	}
	sv.serve(ctx, ln, cert)
}

// fatalEnv stops a server that can't start for reasons outside its build: its flags, files or
// port. The exit code tells a supervisor not to hold it against a build on trial (upgrade.go).
func fatalEnv(err error) {
	log.Print(err)
	os.Exit(exitEnvironment)
}

// machineName: this machine's name in the fleet. One given with --machine must already be a
// valid name; one taken from the computer is made into one ("Nick's Mac" becomes "Nick-s-Mac").
func machineName(given, fromHost string) (string, error) {
	if given != "" {
		if !machineRe.MatchString(given) {
			return "", fmt.Errorf("--machine %q: use letters, digits, '.', '-' and '_' (1-48)", given)
		}
		return given, nil
	}
	n := strings.Trim(regexp.MustCompile(`[^\w.]+`).ReplaceAllString(strings.ReplaceAll(fromHost, "-", " "), "-"), "-.")
	if len(n) > 48 {
		n = n[:48]
	}
	if n == "" {
		n = "machine"
	}
	return n, nil
}

// setupTLS makes the certificate for TLS (machines, and browsers that want it): a real one from
// --tls-dir, or one from the hub's own key, which machines check by its pin. Behind a proxy,
// machines check the proxy's certificate instead, so there's no pin.
func (sv *Server) setupTLS(f serveFlags, host string, hi hostInfo) (tls.Certificate, error) {
	if f.tlsDir != "" {
		cert, err := loadCert(f.tlsDir, f.name)
		sv.httpsOnly = err == nil
		return cert, err
	}
	key, err := hubKey()
	if err != nil {
		return tls.Certificate{}, err
	}
	var ips []net.IP
	for _, s := range []string{host, hi.LanIP, "127.0.0.1"} {
		if ip := net.ParseIP(s); ip != nil && !ip.IsUnspecified() {
			ips = append(ips, ip)
		}
	}
	cert, err := selfCert(key, hi.Name, ips)
	if err == nil && !f.behindProxy {
		sv.pin = pinOf(cert.Leaf)
	}
	return cert, err
}

// announce works out where people and machines should go, records it for `nogt machine add` on
// a hub, and returns the browser address. Behind a proxy that's the proxy's https name (--name);
// otherwise this socket, by --name if given.
func (sv *Server) announce(f serveFlags, host, machine string) (browser string) {
	where := host
	if f.name != "" {
		where = f.name
	}
	port := ":" + strconv.Itoa(f.port)
	browser, machines := "http://"+where+port, "https://"+where+port
	switch {
	case f.behindProxy && f.name == "":
		browser, machines = "https://<the address your proxy serves>", "" // unknown here: machine add asks for it
	case f.behindProxy:
		browser, machines = "https://"+f.name, "https://"+f.name
	case f.tlsDir != "":
		browser = machines
	}
	if !f.join { // this machine is a hub; behind a proxy without --name, its address is unknown here, so not recorded
		page := browser
		if f.behindProxy && f.name == "" {
			page = ""
		}
		if err := saveHubInfo(hubInfo{Machine: machine, URL: machines, Pin: sv.pin, Browser: page}); err != nil {
			logf("could not write %s: %v", hubFile(), err)
		}
	}
	return browser
}

// serve runs the server until ctx ends, then stops gracefully: open long-polls are answered (so
// machines reconnect cleanly instead of seeing a cut connection), requests in flight finish.
func (sv *Server) serve(ctx context.Context, ln net.Listener, cert tls.Certificate) {
	split := newSplitListener(ln)
	// ReadTimeout bounds how long a request may take to arrive, body included (a slow body would
	// otherwise hold a connection open forever); it doesn't limit a long-poll, which only holds its answer.
	srv := &http.Server{Handler: sv, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second,
		// Listing the protocols up front makes both halves of the port set up HTTP/2 the same way; left
		// to each Serve call, a TLS client could negotiate h2 before the server had it ready.
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}}
	drained := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(sv.stopping)
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx) // past the deadline, open connections are simply cut
		close(drained)
	}()
	go func() {
		if err := srv.ServeTLS(split.tls, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("TLS side stopped: %v", err)
		}
	}()
	if err := srv.Serve(split.plain); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-drained // Serve returns as soon as Shutdown starts; the drain is what takes the time
}

// loadCert loads a certificate and key from dir. acme.sh's layout is fullchain.cer plus
// <name>.key; `tailscale cert` writes <name>.crt plus <name>.key. If there's no <name>.key (a
// wildcard certificate's key is *.example.net.key, say), or no --name, the folder must hold
// exactly one .key, so a second certificate's key is never picked by accident.
func loadCert(dir, name string) (tls.Certificate, error) {
	key := filepath.Join(dir, name+".key")
	if _, err := os.Stat(key); name == "" || err != nil {
		keys, _ := filepath.Glob(filepath.Join(dir, "*.key")) // the only error is a bad pattern
		if len(keys) != 1 {
			return tls.Certificate{}, fmt.Errorf("%s holds %d .key files; pass --name to say which certificate to use", dir, len(keys))
		}
		key = keys[0]
	}
	chain := filepath.Join(dir, "fullchain.cer")
	if _, err := os.Stat(chain); err != nil {
		chain = strings.TrimSuffix(key, ".key") + ".crt"
	}
	return tls.LoadX509KeyPair(chain, key)
}

// ---- downloads: builds the hub hands to new machines (~/.nogt/dist/) -----------------

var distName = regexp.MustCompile(`^nogt-[a-z0-9]+-[a-z0-9]+(\.exe)?$`)

func (sv *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !distName.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, filepath.Join(distDir(), name))
}

// ---- notifications -------------------------------------------------------------------

func (sv *Server) pushKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"key": sv.push.publicKey(), "devices": len(sv.push.list())})
}

// pushAPI: POST /api/push/subscribe {subscription, label, replaces}, /api/push/unsubscribe {endpoint},
// /api/push/test {endpoint}.
func (sv *Server) pushAPI(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Subscription pushSub `json:"subscription"`
		Label        string  `json:"label"`
		Replaces     string  `json:"replaces"` // a renewed subscription: the one it replaces, whose name it keeps
		Endpoint     string  `json:"endpoint"`
	}
	if !decode(w, r, 16384, &b) {
		return
	}
	switch r.URL.Path {
	case "/api/push/subscribe":
		s := b.Subscription
		if !strings.HasPrefix(s.Endpoint, "https://") || s.Keys.P256dh == "" || s.Keys.Auth == "" {
			writeJSON(w, 400, map[string]string{"error": "bad subscription"})
			return
		}
		s.Label = b.Label
		if b.Replaces != "" {
			for _, old := range sv.push.list() {
				if old.Endpoint == b.Replaces {
					s.Label = cmp.Or(s.Label, old.Label)
				}
			}
			if b.Replaces != s.Endpoint {
				sv.push.remove(b.Replaces)
			}
		}
		subject := ""
		if sv.overTLS(r) {
			subject = "https://" + r.Host
		}
		sv.push.add(s, subject)
		logf("push: device subscribed (%s)", s.Label)
		writeJSON(w, 200, map[string]int{"devices": len(sv.push.list())})
	case "/api/push/unsubscribe":
		sv.push.remove(b.Endpoint)
		writeJSON(w, 200, map[string]int{"devices": len(sv.push.list())})
	default: // /api/push/test
		for _, s := range sv.push.list() {
			if s.Endpoint == b.Endpoint {
				payload, err := json.Marshal(map[string]string{"title": "nogt", "body": "Notifications work on this device.", "url": "/", "tag": "test"})
				if err == nil {
					err = sv.push.send(s, payload)
				}
				if err != nil {
					writeErr(w, err)
					return
				}
				writeJSON(w, 200, map[string]bool{"ok": true})
				return
			}
		}
		writeJSON(w, 404, map[string]string{"error": "this device isn’t subscribed"})
	}
}
