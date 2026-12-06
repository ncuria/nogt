package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Passkeys log you in and confirm a step-up (see stepup.go). They're kept on the hub, beside the
// web token: a hub has one user. The token always works too: it's the fallback, and the way back
// in after losing a passkey. Passkeys need a secure page with a domain name (browsers refuse them
// on an IP address or plain HTTP), so the page offers them only there.

// passkey is one registered passkey.
type passkey struct {
	ID    string `json:"id"`   // its credential ID, base64url
	Key   []byte `json:"key"`  // its public key, as COSE (CBOR)
	Alg   int    `json:"alg"`  // algES256, algEdDSA or algRS256
	Name  string `json:"name"` // what you called it
	Count uint32 `json:"count"`
	Added int64  `json:"added"`          // unix seconds
	Used  int64  `json:"used,omitempty"` // last used, unix seconds
}

func passkeysFile() string { return filepath.Join(nogtDir, "passkeys.json") }

type passkeyStore struct {
	mu   sync.Mutex
	list []passkey
}

// loadPasskeys reads passkeys.json. One that can't be read means no passkeys, which locks no one
// out: the token still works. Said once in the log.
func loadPasskeys() *passkeyStore {
	st := &passkeyStore{}
	b, err := os.ReadFile(passkeysFile())
	if err == nil {
		err = json.Unmarshal(b, &st.list)
	}
	if err != nil && !os.IsNotExist(err) {
		logf("%s can't be read (%v): no passkeys until it's fixed (the token still works)", passkeysFile(), err)
		st.list = nil
	}
	return st
}

func (st *passkeyStore) save() error {
	b, err := json.MarshalIndent(st.list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(passkeysFile()), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(passkeysFile(), b)
}

func (st *passkeyStore) count() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.list)
}

func (st *passkeyStore) all() []passkey {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]passkey(nil), st.list...)
}

func (st *passkeyStore) find(id string) (passkey, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, p := range st.list {
		if p.ID == id {
			return p, true
		}
	}
	return passkey{}, false
}

func (st *passkeyStore) add(p passkey) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, q := range st.list {
		if q.ID == p.ID {
			return badRequest{"that passkey is already registered"}
		}
	}
	st.list = append(st.list, p)
	if err := st.save(); err != nil {
		st.list = st.list[:len(st.list)-1]
		return err
	}
	return nil
}

func (st *passkeyStore) remove(id string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i, p := range st.list {
		if p.ID == id {
			old := st.list
			st.list = append(append([]passkey(nil), st.list[:i]...), st.list[i+1:]...)
			if err := st.save(); err != nil {
				st.list = old
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// used records a passkey's use, with its signature counter. A counter that went backwards (where
// the passkey keeps one: many synced passkeys always send 0) suggests a copy of the passkey: refused.
func (st *passkeyStore) used(id string, count uint32) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range st.list {
		if st.list[i].ID != id {
			continue
		}
		if (count != 0 || st.list[i].Count != 0) && count <= st.list[i].Count {
			return fmt.Errorf("%w: its counter went backwards (a copy of the passkey?)", errPasskey)
		}
		st.list[i].Count, st.list[i].Used = count, time.Now().Unix()
		return st.save()
	}
	return fmt.Errorf("%w: no longer registered", errPasskey)
}

// ---- one-time challenges ----

const challengeFor = 2 * time.Minute

type challenge struct {
	purpose string // "register", "login" or "stepup"
	until   time.Time
}

type challengeStore struct {
	mu sync.Mutex
	m  map[string]challenge
}

// issue makes a challenge for one purpose, good once, for challengeFor.
func (c *challengeStore) issue(purpose string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	ch := b64url.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]challenge{}
	}
	now := time.Now()
	for k, v := range c.m { // the stale ones go
		if now.After(v.until) {
			delete(c.m, k)
		}
	}
	if len(c.m) >= 1000 { // never unbounded, whoever asks
		for k := range c.m {
			delete(c.m, k)
			break
		}
	}
	c.m[ch] = challenge{purpose, now.Add(challengeFor)}
	return ch
}

// take uses a challenge up: true if it was issued for this purpose and is still good.
func (c *challengeStore) take(ch, purpose string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[ch]
	delete(c.m, ch)
	return ok && v.purpose == purpose && time.Now().Before(v.until)
}

// ---- the page's origin, and when you logged in ----

// pageOrigin: the origin the page was reached by, which a passkey's answer must name.
func (sv *Server) pageOrigin(r *http.Request) string {
	if sv.overTLS(r) {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// rpID: the hub's name for passkeys (the WebAuthn RP ID): the host the page was reached by.
func rpID(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return strings.Trim(host, "[]")
}

const loginCookie = "nogt_in" // when this browser logged in: for the first passkey's exemption

func (sv *Server) signedStamp(label string, t time.Time) string {
	v := strconv.FormatInt(t.Unix(), 10)
	k := sha256.Sum256([]byte("nogt " + label + "\x00" + sv.token))
	m := hmac.New(sha256.New, k[:])
	m.Write([]byte(v))
	return v + "." + hex.EncodeToString(m.Sum(nil))
}

// loggedInAt: when this browser logged in, if it says so with this hub's signature.
func (sv *Server) loggedInAt(r *http.Request) time.Time {
	c, err := r.Cookie(loginCookie)
	if err != nil {
		return time.Time{}
	}
	v, _, _ := strings.Cut(c.Value, ".")
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || !hmac.Equal([]byte(c.Value), []byte(sv.signedStamp("login", time.Unix(n, 0)))) {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

func (sv *Server) setLoginStamp(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: loginCookie, Value: sv.signedStamp("login", time.Now()), Path: "/", MaxAge: 365 * 86400,
		HttpOnly: true, Secure: sv.overTLS(r), SameSite: http.SameSiteLaxMode})
}

// mayAddPasskey: adding a passkey is protected, because a passkey would pass every later
// step-up. The one exception is adding the first within stepUpFor of logging in (a new user, or
// one who logs in again to set one up). Logging in isn't a step-up: it exempts nothing else.
func (sv *Server) mayAddPasskey(r *http.Request) bool {
	if sv.steppedUp(r) {
		return true
	}
	at := sv.loggedInAt(r)
	return sv.passkeys.count() == 0 && !at.IsZero() && time.Since(at) < stepUpFor
}

// ---- registering, listing and removing ----

var passkeyAlgs = []map[string]any{{"type": "public-key", "alg": algES256}, {"type": "public-key", "alg": algEdDSA}, {"type": "public-key", "alg": algRS256}}

// passkeyBegin is POST /api/passkeys/begin: the options for navigator.credentials.create.
func (sv *Server) passkeyBegin(w http.ResponseWriter, r *http.Request) {
	if !sv.mayAddPasskey(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	exclude := []map[string]string{}
	for _, p := range sv.passkeys.all() {
		exclude = append(exclude, map[string]string{"type": "public-key", "id": p.ID})
	}
	account := hubAccount(r)
	writeJSON(w, 200, map[string]any{
		"challenge":              sv.challenges.issue("register"),
		"rp":                     map[string]string{"id": rpID(r), "name": "nogt"},
		"user":                   map[string]string{"id": b64url.EncodeToString([]byte(account)), "name": account, "displayName": account},
		"pubKeyCredParams":       passkeyAlgs,
		"excludeCredentials":     exclude,
		"authenticatorSelection": map[string]any{"residentKey": "required", "requireResidentKey": true, "userVerification": "preferred"},
		"attestation":            "none",
		"timeout":                challengeFor.Milliseconds(),
	})
}

// passkeyAdd is POST /api/passkeys/add: the browser's answer to passkeyBegin, checked and kept.
func (sv *Server) passkeyAdd(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Challenge         string `json:"challenge"`
		ClientDataJSON    string `json:"clientDataJSON"`
		AttestationObject string `json:"attestationObject"`
		Name              string `json:"name"`
	}
	if !decode(w, r, 64<<10, &b) {
		return
	}
	if !sv.mayAddPasskey(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	p, err := sv.checkRegistration(r, b.Challenge, b.ClientDataJSON, b.AttestationObject)
	if err != nil {
		logf("passkey NOT added from %s: %v", sv.clientIP(r), err)
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	p.Name = passkeyName(b.Name)
	if err := sv.passkeys.add(p); err != nil {
		writeErr(w, err)
		return
	}
	logf("passkey added from %s: %q", sv.clientIP(r), p.Name)
	sv.passkeyList(w, r)
}

func (sv *Server) checkRegistration(r *http.Request, ch, clientData, attestation string) (passkey, error) {
	if !sv.challenges.take(ch, "register") {
		return passkey{}, fmt.Errorf("%w: the request ran out of time; try again", errPasskey)
	}
	cd, err1 := unb64(clientData)
	ao, err2 := unb64(attestation)
	if err := errors.Join(err1, err2); err != nil {
		return passkey{}, fmt.Errorf("%w: encoding", errPasskey)
	}
	if err := checkClientData(cd, "webauthn.create", ch, sv.pageOrigin(r)); err != nil {
		return passkey{}, err
	}
	v, _, err := cborDecode(ao)
	if err != nil {
		return passkey{}, fmt.Errorf("%w: attestation: %v", errPasskey, err)
	}
	m, _ := v.(map[any]any)
	raw, _ := m["authData"].([]byte)
	a, err := parseAuthData(raw)
	if err != nil {
		return passkey{}, err
	}
	if err := checkAuthData(a, rpID(r)); err != nil {
		return passkey{}, err
	}
	if a.credID == nil {
		return passkey{}, fmt.Errorf("%w: no new passkey in it", errPasskey)
	}
	_, alg, err := coseKey(a.coseKey)
	if err != nil {
		return passkey{}, err
	}
	return passkey{ID: b64url.EncodeToString(a.credID), Key: a.coseKey, Alg: alg, Count: a.count, Added: time.Now().Unix()}, nil
}

// passkeyName: what to call a passkey: what was typed, tidied and kept short, or "Passkey".
func passkeyName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for len(s) > 60 {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	if s == "" {
		return "Passkey"
	}
	return s
}

// passkeyList is GET /api/passkeys: the passkeys, without their keys.
func (sv *Server) passkeyList(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, p := range sv.passkeys.all() {
		out = append(out, map[string]any{"id": p.ID, "name": p.Name, "added": p.Added, "used": p.Used})
	}
	at := sv.loggedInAt(r)
	writeJSON(w, 200, map[string]any{"passkeys": out, "first_free": len(out) == 0 && !at.IsZero() && time.Since(at) < stepUpFor})
}

// passkeyRemove is POST /api/passkeys/remove {id}: protected, as adding is.
func (sv *Server) passkeyRemove(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ID string `json:"id"`
	}
	if !decode(w, r, 4096, &b) {
		return
	}
	if !sv.steppedUp(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	ok, err := sv.passkeys.remove(b.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such passkey"})
		return
	}
	logf("passkey removed from %s", sv.clientIP(r))
	sv.passkeyList(w, r)
}

// ---- using one: logging in, and step-up ----

// assertionOptions: what navigator.credentials.get needs, for one purpose.
func (sv *Server) assertionOptions(r *http.Request, purpose string, listThem bool) map[string]any {
	allow := []map[string]string{}
	if listThem { // logging in finds the hub's passkey itself (they're discoverable): none listed
		for _, p := range sv.passkeys.all() {
			allow = append(allow, map[string]string{"type": "public-key", "id": p.ID})
		}
	}
	return map[string]any{"challenge": sv.challenges.issue(purpose), "rpId": rpID(r), "allowCredentials": allow,
		"userVerification": "preferred", "timeout": challengeFor.Milliseconds()}
}

type assertion struct {
	Challenge         string `json:"challenge"`
	ID                string `json:"id"`
	ClientDataJSON    string `json:"clientDataJSON"`
	AuthenticatorData string `json:"authenticatorData"`
	Signature         string `json:"signature"`
}

// checkAssertion: a passkey's answer to a challenge issued for purpose, from a registered passkey,
// for this hub and page, correctly signed; its use is recorded.
func (sv *Server) checkAssertion(r *http.Request, a assertion, purpose string) (passkey, error) {
	if !sv.challenges.take(a.Challenge, purpose) {
		return passkey{}, fmt.Errorf("%w: the request ran out of time; try again", errPasskey)
	}
	p, ok := sv.passkeys.find(a.ID)
	if !ok {
		return passkey{}, fmt.Errorf("%w: not a passkey this hub knows", errPasskey)
	}
	cd, err1 := unb64(a.ClientDataJSON)
	ad, err2 := unb64(a.AuthenticatorData)
	sig, err3 := unb64(a.Signature)
	if err := errors.Join(err1, err2, err3); err != nil {
		return passkey{}, fmt.Errorf("%w: encoding", errPasskey)
	}
	if err := checkClientData(cd, "webauthn.get", a.Challenge, sv.pageOrigin(r)); err != nil {
		return passkey{}, err
	}
	auth, err := parseAuthData(ad)
	if err != nil {
		return passkey{}, err
	}
	if err := checkAuthData(auth, rpID(r)); err != nil {
		return passkey{}, err
	}
	key, alg, err := coseKey(p.Key)
	if err != nil {
		return passkey{}, err
	}
	if err := verifySig(key, alg, ad, cd, sig); err != nil {
		return passkey{}, err
	}
	return p, sv.passkeys.used(p.ID, auth.count)
}

// passkeyLoginBegin is POST /login/passkey/begin (no login needed): a challenge for logging in.
func (sv *Server) passkeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	if sv.passkeys.count() == 0 {
		writeJSON(w, 404, map[string]string{"error": "this hub has no passkeys yet: log in with the token"})
		return
	}
	writeJSON(w, 200, sv.assertionOptions(r, "login", false))
}

// passkeyLogin is POST /login/passkey: logs in with a passkey's answer. Rate-limited and logged
// as a login with the token is.
func (sv *Server) passkeyLogin(w http.ResponseWriter, r *http.Request) {
	var a assertion
	if !decode(w, r, 64<<10, &a) {
		return
	}
	ip := sv.clientIP(r)
	if !sv.limit.allow(ip) {
		writeJSON(w, 429, map[string]string{"error": "Too many attempts. Wait a minute."})
		return
	}
	p, err := sv.checkAssertion(r, a, "login")
	if err != nil {
		logf("login with a passkey FAILED from %s: %v", ip, err)
		writeJSON(w, 403, map[string]string{"error": err.Error()})
		return
	}
	logf("login ok from %s (passkey %q)", ip, p.Name)
	sv.setLoginCookies(w, r)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// stepUpPasskeyBegin is POST /api/stepup/passkey/begin: a challenge for a step-up.
func (sv *Server) stepUpPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	if sv.passkeys.count() == 0 {
		writeJSON(w, 404, map[string]string{"error": "no passkeys: confirm with the token"})
		return
	}
	writeJSON(w, 200, sv.assertionOptions(r, "stepup", true))
}

// stepUpPasskey is POST /api/stepup/passkey: a step-up confirmed with a passkey.
func (sv *Server) stepUpPasskey(w http.ResponseWriter, r *http.Request) {
	var a assertion
	if !decode(w, r, 64<<10, &a) {
		return
	}
	ip := sv.clientIP(r)
	if !sv.limit.allow(ip) {
		writeJSON(w, 429, map[string]string{"error": "Too many attempts. Wait a minute."})
		return
	}
	p, err := sv.checkAssertion(r, a, "stepup")
	if err != nil {
		logf("step-up with a passkey FAILED from %s: %v", ip, err)
		writeJSON(w, 403, map[string]string{"error": err.Error()})
		return
	}
	logf("step-up ok from %s (passkey %q)", ip, p.Name)
	sv.grantStepUp(w, r)
}
