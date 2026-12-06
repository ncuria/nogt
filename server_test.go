package main

// The driver runner and the HTTP API, end to end against the fake driver.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/driver"

	"github.com/ncuria/nogt/internal/fleet"
)

func TestDriverOneShotAndServe(t *testing.T) {
	d := fakeDriver(t)
	if d.Caps.Driver != "fake" || !d.Caps.Serve {
		t.Fatalf("caps = %+v", d.Caps)
	}
	raw, err := d.Call(nil, "list", "--tail", "40") // serve mode
	if err != nil {
		t.Fatal(err)
	}
	var list []driver.Session
	json.Unmarshal(raw, &list)
	if len(list) != 2 || list[0].Tail == "" {
		t.Fatalf("list = %+v", list)
	}
	_, err = d.Call(nil, "read", "nope", "5")
	var de *driver.Error
	if !errors.As(err, &de) || !strings.Contains(de.Error(), "no session") {
		t.Fatalf("driver refusals must surface as driver.Error, got %v", err)
	}
	if _, err := d.Exec(nil, 5*time.Second, "keys", "tty1", "F13"); err == nil {
		t.Error("one-shot refusal must be an error")
	}
	// Closed means closed: a late call (a refresher finishing its round) doesn't start another
	// serve process that nothing would stop. (One that dies is restarted: internal/driver's tests.)
	d.Close()
	if _, err := d.Call(nil, "read", "tty1", "5"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("a call after Close must be refused, not start the driver again: %v", err)
	}
}

// testServer is a machine with the fake driver, listening like a real one: plain HTTP and TLS
// (its own key, so machines can pin it) on one port.
type testServer struct {
	URL, TLSURL string
	sv          *Server
	cookie      *http.Cookie
	log         string
}

func newTestServer(t *testing.T, machine string, behindProxy bool) *testServer {
	t.Helper()
	logf := filepath.Join(t.TempDir(), "input.log")
	t.Setenv("NOGT_FAKE_LOG", logf) // put back after the test, so no test sees another's log
	sv := newServer(NewSessions(fakeDriver(t), machine), "test-token-0123456789-"+machine, behindProxy)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfCert(key, machine, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	if !behindProxy {
		sv.pin = pinOf(cert.Leaf)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	split := newSplitListener(ln)
	srv := &http.Server{Handler: sv, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}}
	go srv.Serve(split.plain)
	go srv.ServeTLS(split.tls, "", "")
	t.Cleanup(func() { close(sv.stopping); srv.Close(); sv.s.Close() })
	return &testServer{URL: "http://" + ln.Addr().String(), TLSURL: "https://" + ln.Addr().String(), sv: sv,
		cookie: &http.Cookie{Name: "nogt", Value: sv.token}, log: logf}
}

func (ts *testServer) do(t *testing.T, method, path, body string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if _, ok := hdr["no-cookie"]; !ok {
		req.AddCookie(ts.cookie)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// stepUp confirms with the web token, as the step-up prompt does, and returns the header that
// carries the step-up on later requests.
func (ts *testServer) stepUp(t *testing.T) map[string]string {
	t.Helper()
	code, body, h := ts.do(t, "POST", "/api/stepup", `{"password":"`+ts.sv.token+`"}`, nil)
	if code != 200 {
		t.Fatalf("step-up: %d %s", code, body)
	}
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == stepUpCookie {
			return map[string]string{"Cookie": c.Name + "=" + c.Value}
		}
	}
	t.Fatal("step-up: no cookie")
	return nil
}

func TestAuth(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	none := map[string]string{"no-cookie": ""}
	if code, _, _ := ts.do(t, "GET", "/api/sessions", "", none); code != 401 {
		t.Errorf("API without cookie: %d", code)
	}
	if code, body, _ := ts.do(t, "GET", "/download", "", none); code != 401 || !strings.Contains(body, `name="password"`) {
		t.Errorf("pages without cookie must show the login form: %d", code)
	}
	form := url.Values{"password": {"wrong"}, "next": {"/"}}.Encode()
	req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := mustDo(t, http.DefaultClient, req)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "Wrong token.") {
		t.Error("wrong token must be refused")
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for next, want := range map[string]string{"/download": "/download", "//evil.example": "/", "https://evil.example": "/",
		"/#/desk:ttys004@42": "/#/desk:ttys004@42", "/#//evil.example": "/", "/#/x\"><script>": "/"} {
		form := url.Values{"password": {ts.sv.token}, "next": {next}}.Encode()
		req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if loc := resp.Header.Get("Location"); loc != want {
			t.Errorf("next=%q redirected to %q, want %q (no open redirects)", next, loc, want)
		}
		ck := resp.Header.Get("Set-Cookie")
		if !strings.Contains(ck, "HttpOnly") || !strings.Contains(ck, "SameSite=Lax") || strings.Contains(ck, "Secure") {
			t.Errorf("plain-HTTP cookie flags: %s", ck)
		}
	}
}

// An empty or short token file must never mean "no password".
func TestEmptyTokenNeverAuthenticates(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	ts.sv.token = ""
	if code, _, _ := ts.do(t, "GET", "/api/sessions", "", map[string]string{"no-cookie": "", "Cookie": "nogt="}); code != 401 {
		t.Errorf("an empty cookie against an empty token: %d", code)
	}
	if ts.sv.isToken("") {
		t.Error("an empty value is never the token")
	}
	os.WriteFile(tokenFile(), []byte("  \n"), 0o600)
	defer os.Remove(tokenFile())
	if _, err := loadToken(); err == nil {
		t.Error("a blank token file must be refused")
	}
}

// The token is made once and kept: a later start uses the same one.
func TestLoadTokenIsMadeOnce(t *testing.T) {
	os.Remove(tokenFile())
	defer os.Remove(tokenFile())
	tok, err := loadToken()
	if err != nil || len(tok) < minToken {
		t.Fatalf("first start: %v %d", err, len(tok))
	}
	if again, err := loadToken(); err != nil || again != tok {
		t.Errorf("a later start must keep the token: %v %v", err, again == tok)
	}
}

func TestBehindProxySecureCookie(t *testing.T) {
	ts := newTestServer(t, "hub", true)
	form := url.Values{"password": {ts.sv.token}}.Encode()
	for proto, secure := range map[string]bool{"https": true, "": false} {
		req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp := mustDo(t, c, req)
		resp.Body.Close()
		if got := strings.Contains(resp.Header.Get("Set-Cookie"), "Secure"); got != secure {
			t.Errorf("X-Forwarded-Proto=%q: Secure=%v, want %v", proto, got, secure)
		}
	}
}

func TestSessionsAndInput(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	code, body, _ := ts.do(t, "GET", "/api/sessions", "", nil)
	var list []fleet.Session
	mustJSON(t, body, &list)
	if code != 200 || len(list) != 2 {
		t.Fatalf("sessions: %d %s", code, body)
	}
	s := list[0]
	if s.ID != "desk:tty1" || s.Status != "idle" || s.StatusSrc != "screen" {
		t.Errorf("session = %+v", s)
	}
	if len(s.Preview) == 0 || strings.Contains(strings.Join(s.Preview, "\n"), "? for shortcuts") {
		t.Errorf("preview must drop the input box and footer: %q", s.Preview)
	}
	if code, body, _ := ts.do(t, "GET", "/api/tail?id=desk:tty1&n=5", "", nil); code != 200 || !strings.Contains(body, "All tests pass") {
		t.Errorf("tail: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "GET", "/api/tail?id=desk:tty9", "", nil); code != 400 {
		t.Errorf("dead session must be refused: %d", code)
	}
	if code, _, _ := ts.do(t, "GET", "/api/tail?id=elsewhere:tty1", "", nil); code != 400 {
		t.Errorf("unknown machine must be refused: %d", code)
	}

	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"run the tests"}`, nil); code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "POST", "/api/keys", `{"id":"desk:tty1","pid":4242,"keys":["1"]}`, nil); code != 200 {
		t.Fatal("keys")
	}
	if code, body, _ := ts.do(t, "POST", "/api/keys", `{"id":"desk:tty1","pid":4242,"keys":["F13"]}`, nil); code != 400 || !strings.Contains(body, "keys available here") {
		t.Errorf("keys outside the driver’s list: %d %s", code, body)
	}
	ts.do(t, "POST", "/api/keys", `{"id":"desk:tty1","pid":4242,"keys":["Esc"]}`, nil)
	if code, body, _ := ts.do(t, "POST", "/api/keys", `{"id":"desk:tty1","pid":4242,"keys":["Esc"]}`, nil); code != 400 || !strings.Contains(body, "rewind") {
		t.Errorf("second Esc: %d %s", code, body)
	}
	b, _ := os.ReadFile(ts.log)
	if got := string(b); !strings.Contains(got, "send tty1 run the tests") || !strings.Contains(got, "keys tty1 1") || strings.Contains(got, "F13") {
		t.Errorf("driver input log:\n%s", got)
	}
}

func TestPostProtections(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	if code, _, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"x"}`, map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Errorf("cross-origin POST: %d", code)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/send", strings.NewReader("id=desk:tty1&pid=4242&text=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(ts.cookie)
	resp := mustDo(t, http.DefaultClient, req)
	resp.Body.Close()
	if resp.StatusCode != 415 {
		t.Errorf("form POST must be refused (JSON only): %d", resp.StatusCode)
	}
	if code, _, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"   "}`, nil); code != 400 {
		t.Errorf("empty text: %d", code)
	}
}

func TestDownloads(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	os.MkdirAll(distDir(), 0o700)
	defer os.RemoveAll(distDir())
	os.WriteFile(filepath.Join(distDir(), "nogt-linux-amd64"), []byte("binary"), 0o600)
	os.WriteFile(filepath.Join(distDir(), "manifest.json"), []byte(`{"version":"9.9.9","files":{"nogt-linux-amd64":{"sha256":"`+strings.Repeat("a", 64)+`","size":6}}}`), 0o600)
	for _, page := range []string{"/machines", "/download"} {
		if code, body, _ := ts.do(t, "GET", page, "", nil); code != 200 || !strings.Contains(body, "<h1>Machines</h1>") || !strings.Contains(body, `href="/"`) {
			t.Errorf("%s: %d", page, code)
		}
	}
	if code, body, _ := ts.do(t, "GET", "/api/builds", "", nil); code != 200 || !strings.Contains(body, `"version":"9.9.9"`) ||
		!strings.Contains(body, `"nogt-linux-amd64"`) || !strings.Contains(body, `"pin":"`+ts.sv.pin+`"`) {
		t.Errorf("builds: %d %s", code, body)
	}
	if _, body, _ := ts.do(t, "GET", "/", "", nil); !strings.Contains(body, `href="/machines"`) {
		t.Error("the sessions page must link to Machines")
	}
	if code, _, _ := ts.do(t, "GET", "/download/nogt-linux-amd64", "", map[string]string{"no-cookie": ""}); code != 401 {
		t.Errorf("downloads need a login: %d", code)
	}
	if code, _, _ := ts.do(t, "GET", "/api/machine/download/nogt-linux-amd64?dl=made-up", "", map[string]string{"no-cookie": ""}); code != 403 {
		t.Errorf("forged one-time link: %d", code)
	}
	tok := ts.sv.dl.mint("nogt-linux-amd64", updateLinkTTL)
	if code, body, _ := ts.do(t, "GET", "/api/machine/download/nogt-linux-amd64?dl="+tok, "", map[string]string{"no-cookie": ""}); code != 200 || body != "binary" {
		t.Errorf("one-time link: %d %q", code, body)
	}
	if code, _, _ := ts.do(t, "GET", "/api/machine/download/nogt-linux-amd64?dl="+tok, "", map[string]string{"no-cookie": ""}); code != 403 {
		t.Errorf("a one-time link works once: %d", code)
	}
}

// A terminal reused by a different Claude: a send meant for the old one is refused.
func TestSendRefusedWhenTerminalReused(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	_, body, _ := ts.do(t, "GET", "/api/sessions", "", nil)
	var list []fleet.Session
	mustJSON(t, body, &list)
	pid := 0
	for _, s := range list {
		if s.ID == "desk:tty1" {
			pid = s.Pid
		}
	}
	if pid == 0 {
		t.Fatal("the fake session needs a pid")
	}
	send := func(p int) int {
		code, _, _ := ts.do(t, "POST", "/api/send", fmt.Sprintf(`{"id":"desk:tty1","pid":%d,"text":"hi"}`, p), nil)
		return code
	}
	if code := send(pid); code != 200 {
		t.Errorf("same Claude: %d", code)
	}
	if code := send(pid + 1); code != 409 {
		t.Errorf("a different Claude in the same terminal: %d, want 409", code)
	}
	if code, _, _ := ts.do(t, "POST", "/api/keys", fmt.Sprintf(`{"id":"desk:tty1","pid":%d,"keys":["Return"]}`, pid+1), nil); code != 409 {
		t.Errorf("keys to a different Claude: %d, want 409", code)
	}
}

// Every HTML page may only run its own inline scripts, by hash. A <script> with attributes (or a
// src) would go unhashed and silently stop working in browsers, so it must not appear.
func TestPagesMatchTheirCSP(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	pages := []struct {
		path    string
		cookies map[string]string
		status  int
	}{
		{"/", nil, 200},
		{"/machines", nil, 200},
		{"/", map[string]string{"no-cookie": ""}, 401},              // logged out: the login page
		{"/s/abcde-fghjk", map[string]string{"no-cookie": ""}, 200}, // a new machine's setup page, no login
	}
	tag := regexp.MustCompile(`<script[^>]*>`)
	for _, pg := range pages {
		path, cookies := pg.path, pg.cookies
		code, body, h := ts.do(t, "GET", path, "", cookies)
		if code != pg.status {
			t.Errorf("%s: status %d, want %d", path, code, pg.status)
		}
		if !strings.Contains(h.Get("Content-Type"), "text/html") {
			t.Errorf("%s: %d %s", path, code, h.Get("Content-Type"))
			continue
		}
		csp := h.Get("Content-Security-Policy")
		if csp == "" {
			t.Errorf("%s: no Content-Security-Policy", path)
			continue
		}
		for _, m := range tag.FindAllString(body, -1) {
			switch {
			case m == "<script>":
			case m == `<script src="/ui.js">`: // the shared script, allowed as 'self'
				if !strings.Contains(csp, "script-src") || !strings.Contains(csp, "'self'") {
					t.Errorf("%s: loads /ui.js, which the CSP doesn’t allow", path)
				}
			default:
				t.Errorf("%s: %s would not be allowed by the CSP; use a bare inline <script>, or /ui.js", path, m)
			}
		}
		for _, m := range inlineScript.FindAllStringSubmatch(body, -1) {
			sum := sha256.Sum256([]byte(m[1]))
			if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
				t.Errorf("%s: a script’s hash is missing from the CSP", path)
			}
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: security headers missing", path)
		}
	}
}

func TestLoadCertNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a wildcard certificate's key is named *.example.net.key, which Windows can't have")
	}
	dir := t.TempDir()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"*.example.net"}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	kb, _ := x509.MarshalECPrivateKey(key)
	os.WriteFile(filepath.Join(dir, "fullchain.cer"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(filepath.Join(dir, "*.example.net.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	if _, err := loadCert(dir, "nogt.example.net"); err != nil {
		t.Errorf("a wildcard certificate’s key (*.example.net.key) with --name nogt.example.net: %v", err)
	}
	if _, err := loadCert(dir, ""); err != nil {
		t.Errorf("one key, no --name: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "other.key"), []byte("x"), 0o600)
	if _, err := loadCert(dir, "nogt.example.net"); err == nil {
		t.Error("two keys and none named after --name: must refuse to guess")
	}
}

// With a real certificate, plain HTTP only redirects to HTTPS (except the health check), and
// HTTPS answers carry HSTS. Without one, plain HTTP serves as usual (a trusted LAN).
func TestHTTPSOnlyWithARealCertificate(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(c *http.Client, url string) *http.Response {
		t.Helper()
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if r := get(noFollow, ts.URL+"/?x=1"); r.StatusCode != 401 {
		t.Errorf("self-signed hub, plain HTTP: %d (the login page, not a redirect)", r.StatusCode)
	}
	ts.sv.httpsOnly = true
	if r := get(noFollow, ts.URL+"/machines?x=1"); r.StatusCode != 308 || r.Header.Get("Location") != ts.TLSURL+"/machines?x=1" {
		t.Errorf("plain HTTP with a real certificate: %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	if r := get(noFollow, ts.URL+"/healthz"); r.StatusCode != 200 {
		t.Errorf("the health check stays on plain HTTP: %d", r.StatusCode)
	}
	if r := get(machineClient(ts.sv.pin, 5*time.Second), ts.TLSURL+"/"); r.Header.Get("Strict-Transport-Security") == "" {
		t.Error("HTTPS answers should carry HSTS")
	}
}

// A driver that typed the input but didn't confirm it in time must not be asked again: the retry
// would type it twice.
func TestUnconfirmedInputIsNotRetried(t *testing.T) {
	t.Setenv("NOGT_FAKE_SEND_HANGS", "1")
	logf := filepath.Join(t.TempDir(), "input.log")
	t.Setenv("NOGT_FAKE_LOG", logf)
	d := fakeDriver(t)
	d.Timeout = 300 * time.Millisecond
	text := "only once"
	_, err := d.Call(&text, "send", "tty1")
	if err == nil || !strings.Contains(err.Error(), "check the screen") {
		t.Errorf("an unconfirmed send: %v", err)
	}
	b, _ := os.ReadFile(logf)
	if n := strings.Count(string(b), "only once"); n != 1 {
		t.Errorf("typed %d times, want once:\n%s", n, b)
	}
}

// A login link (/?t=) counts against the same per-address limit as the login form, and a wrong
// one sets no cookie.
func TestLoginLinkIsLimited(t *testing.T) {
	ts := newTestServer(t, "laptop", false)
	nc := map[string]string{"no-cookie": ""}
	code, body, h := ts.do(t, "GET", "/?t=wrong-token-wrong-token", "", nc)
	if h.Get("Set-Cookie") != "" || !strings.Contains(body, "wrong or out of date") {
		t.Errorf("a wrong link: %d %q cookie=%q", code, body[:min(len(body), 80)], h.Get("Set-Cookie"))
	}
	if code, _, h := ts.do(t, "GET", "/?t="+ts.sv.token, "", nc); code != 303 || h.Get("Set-Cookie") == "" {
		t.Errorf("the right link should log in: %d", code)
	}
	for range 10 {
		ts.sv.limit.allow("127.0.0.1")
	}
	if code, body, h := ts.do(t, "GET", "/?t="+ts.sv.token, "", nc); h.Get("Set-Cookie") != "" || !strings.Contains(body, "Too many attempts") {
		t.Errorf("past the limit even the right link is refused: %d %q", code, body[:min(len(body), 80)])
	}
}

// Input must say which Claude it's for, and may press only a few keys at once; a proxy's
// forwarded address is the last one it added, whichever way it added it.
func TestInputNeedsPidAndFewKeys(t *testing.T) {
	ts := newTestServer(t, "desk", false)
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","text":"x"}`, nil); code != 400 || !strings.Contains(body, "which Claude session") {
		t.Errorf("a send without a pid must be refused for that reason: %d %s", code, body)
	}
	many := `{"id":"desk:tty1","pid":4242,"keys":[` + strings.Repeat(`"1",`, maxKeys) + `"1"]}`
	if code, body, _ := ts.do(t, "POST", "/api/keys", many, nil); code != 400 || !strings.Contains(body, "at most") {
		t.Errorf("too many keys: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"x"}`, map[string]string{"Content-Type": "application/jsonx"}); code != 415 {
		t.Errorf("application/jsonx isn’t JSON: %d", code)
	}
	r, _ := http.NewRequest("GET", "/", nil)
	r.Header.Add("X-Forwarded-For", "1.2.3.4") // the client's claim, as a header line of its own
	r.Header.Add("X-Forwarded-For", "10.0.0.9, 198.51.100.7")
	if got := lastForwarded(r, "X-Forwarded-For"); got != "198.51.100.7" {
		t.Errorf("the proxy’s own value is the last one: %q", got)
	}
}

// A token file nogt can't read is an error, not an endless retry and not a new token; two
// starts at once agree on one token.
func TestLoadTokenTroubles(t *testing.T) {
	os.Remove(tokenFile())
	defer os.RemoveAll(tokenFile())
	os.MkdirAll(tokenFile(), 0o700) // a folder where the file should be
	if _, err := loadToken(); err == nil {
		t.Error("an unreadable token file must be an error")
	}
	os.RemoveAll(tokenFile())
	toks := make([]string, 8)
	var wg sync.WaitGroup
	for i := range toks {
		wg.Go(func() {
			tok, err := loadToken()
			if err != nil {
				t.Error(err)
			}
			toks[i] = tok
		})
	}
	wg.Wait()
	for _, tok := range toks {
		if tok != toks[0] || len(tok) < minToken {
			t.Fatalf("every start must get the same token: %q", toks)
		}
	}
}

// Callers that arrive while a list is under way share its answer, a failure too, rather than
// each asking the driver again.
func TestFailedListIsShared(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in driver is a shell script")
	}
	dir := t.TempDir()
	count, script := filepath.Join(dir, "lists"), filepath.Join(dir, "nogt-driver-slow")
	os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
capabilities) echo '{"driver":"slow","version":1}' ;;
list) echo x >> "`+count+`"; sleep 0.3; echo "the driver is unhappy" >&2; exit 1 ;;
esac
`), 0o755)
	d, err := driver.Open("slow", script, driver.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &Sessions{driver: d, machine: "m", tails: map[string]string{}, seenRunning: map[string]int64{}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := s.local(); err == nil {
				t.Error("the list should fail")
			}
		})
	}
	wg.Wait()
	b, _ := os.ReadFile(count)
	if n := strings.Count(string(b), "x"); n > 2 {
		t.Errorf("8 callers at once asked the driver %d times; they should share", n)
	}
}

// Input uses a list the driver read at most writeAge ago, however recently some list built from
// an older read was made.
func TestInputUsesAFreshList(t *testing.T) {
	s := NewSessions(fakeDriver(t), "desk")
	defer s.Close()
	if _, err := s.local(); err != nil {
		t.Fatal(err)
	}
	s.localMu.Lock()
	s.localAt = time.Now().Add(-writeAge - time.Second)
	old := s.localAt
	s.localMu.Unlock()
	if _, err := s.localWithin(writeAge); err != nil {
		t.Fatal(err)
	}
	s.localMu.Lock()
	defer s.localMu.Unlock()
	if !s.localAt.After(old) {
		t.Error("a list older than writeAge must be read again before input")
	}
}

// While Claude asks for permission, text is refused (it could answer the prompt); keys still work.
func TestTextWaitsWhileClaudeAsks(t *testing.T) {
	t.Setenv("NOGT_FAKE_ASKING", "tty2")
	ts := newTestServer(t, "desk", false)
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty2","pid":4343,"text":"hello"}`, nil); code != 409 || !strings.Contains(body, "asking for permission") {
		t.Errorf("text to a session asking for permission: %d %s", code, body)
	}
	if code, body, _ := ts.do(t, "POST", "/api/keys", `{"id":"desk:tty2","pid":4343,"keys":["1"]}`, nil); code != 200 {
		t.Errorf("the keys answer it: %d %s", code, body)
	}
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"hello"}`, nil); code != 200 {
		t.Errorf("another session takes text as usual: %d %s", code, body)
	}
}

// With hooks installed, a hook's "needs approval" lingers after the question is answered (until
// Claude's next hook event, minutes later, or never after a denial). The screen overrules it:
// text goes to a session whose screen shows no permission menu, and its status says so; a
// session whose screen does show one still waits.
func TestStaleHookApprovalDoesntBlockText(t *testing.T) {
	t.Setenv("NOGT_DB", filepath.Join(t.TempDir(), "nogt.db"))
	t.Cleanup(closeEvents) // before the folder is removed: Windows can't delete an open file
	t.Setenv("NOGT_FAKE_ASKING", "tty2")
	db, err := sql.Open("sqlite", sqliteURI(hookDB(), "_pragma=busy_timeout(2000)"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := prepareHookDB(db); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{",4242,", ",4343,"} { // both: "Claude needs your permission"
		if _, err := db.Exec(`insert into events(ts, pids, event, session_id, cwd, detail) values(?,?,?,?,?,?)`,
			float64(time.Now().Unix()), pid, "Notification", "s"+pid, "/x", "permission_prompt: Claude needs your permission"); err != nil {
			t.Fatal(err)
		}
	}
	ts := newTestServer(t, "desk", false)
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty1","pid":4242,"text":"hello"}`, nil); code != 200 {
		t.Errorf("answered already (no menu on screen): text must go: %d %s", code, body)
	}
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty2","pid":4343,"text":"hello"}`, nil); code != 409 {
		t.Errorf("the menu is on screen: text must wait: %d %s", code, body)
	}
	var list []fleet.Session
	_, body, _ := ts.do(t, "GET", "/api/sessions", "", nil)
	mustJSON(t, body, &list)
	for _, s := range list {
		if s.ID == "desk:tty1" && s.Status == fleet.StatusNeedsApproval {
			t.Errorf("tty1's status must follow its screen, not the stale hook: %+v", s)
		}
	}
}

// The send guard goes by the screen alone: a hook that says "running" while the menu is already
// on screen (between PreToolUse and the permission prompt's own event) doesn't let text through.
func TestSendGuardGoesByTheScreen(t *testing.T) {
	t.Setenv("NOGT_DB", filepath.Join(t.TempDir(), "nogt.db"))
	t.Cleanup(closeEvents) // before the folder is removed: Windows can't delete an open file
	t.Setenv("NOGT_FAKE_ASKING", "tty2")
	db, err := sql.Open("sqlite", sqliteURI(hookDB(), "_pragma=busy_timeout(2000)"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prepareHookDB(db)
	db.Exec(`insert into events(ts, pids, event, session_id, cwd, detail) values(?,?,?,?,?,?)`,
		float64(time.Now().Unix()), ",4343,", "PreToolUse", "s2", "/x", "Bash")
	ts := newTestServer(t, "desk", false)
	if code, body, _ := ts.do(t, "POST", "/api/send", `{"id":"desk:tty2","pid":4343,"text":"hello"}`, nil); code != 409 {
		t.Errorf("the menu is on screen though the hook says running: text must wait: %d %s", code, body)
	}
}
