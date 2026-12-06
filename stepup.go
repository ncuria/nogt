package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Step-up: a fresh check that it's you before a sensitive action, like GitHub's sudo mode. It
// guards against a lost or borrowed phone, or a glance over the shoulder: not against the user,
// who can ask Claude for anything. For now the check is the login token entered again (a
// passkey comes later).
//
// A step-up is a cookie holding its expiry and a signature, checked by the hub on each protected
// request: the page only asks, the hub decides. The signing key comes from the web token, so a
// new token ends every step-up. Logging in isn't a step-up.
const (
	stepUpFor    = 5 * time.Minute
	stepUpCookie = "nogt_up"
)

// needStepUp: the answer to a protected request without a step-up in force. The page asks (with a
// passkey, if the hub has any, or the token), then sends the request again.
func (sv *Server) needStepUp() map[string]any {
	return map[string]any{"error": "confirm it’s you first", "step_up": true, "passkeys": sv.passkeys.count() > 0}
}

func (sv *Server) stepUpKey() []byte {
	k := sha256.Sum256([]byte("nogt step-up\x00" + sv.token))
	return k[:]
}

// stepUpValue: the cookie value for a step-up that lasts until the given time.
func (sv *Server) stepUpValue(until time.Time) string {
	exp := strconv.FormatInt(until.Unix(), 10)
	m := hmac.New(sha256.New, sv.stepUpKey())
	m.Write([]byte(exp))
	return exp + "." + hex.EncodeToString(m.Sum(nil))
}

// stepUpUntil: when the step-up r carries ends, or zero if it carries none in force.
func (sv *Server) stepUpUntil(r *http.Request) time.Time {
	c, err := r.Cookie(stepUpCookie)
	if err != nil {
		return time.Time{}
	}
	exp, _, _ := strings.Cut(c.Value, ".")
	n, err := strconv.ParseInt(exp, 10, 64)
	now := time.Now()
	// Not expired, not for longer than a step-up lasts, and signed with this hub's key.
	if err != nil || now.Unix() >= n || n > now.Add(stepUpFor+time.Minute).Unix() ||
		!hmac.Equal([]byte(c.Value), []byte(sv.stepUpValue(time.Unix(n, 0)))) {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

// steppedUp: whether a protected action may go ahead: step-up is turned off, or r carries one.
func (sv *Server) steppedUp(r *http.Request) bool {
	return !sv.settings.get().StepUp || !sv.stepUpUntil(r).IsZero()
}

// stepUp is POST /api/stepup {password}: the login token, checked as a login is (rate-limited,
// logged), and on success a step-up for stepUpFor. A wrong token is 403, not 401: the page takes
// 401 to mean it's logged out.
func (sv *Server) stepUp(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Password string `json:"password"`
	}
	if !decode(w, r, 4096, &b) {
		return
	}
	ip := sv.clientIP(r)
	if !sv.limit.allow(ip) {
		writeJSON(w, 429, map[string]string{"error": "Too many attempts. Wait a minute."})
		return
	}
	if !sv.isToken(strings.TrimSpace(b.Password)) {
		logf("step-up FAILED from %s", ip)
		time.Sleep(time.Second)
		writeJSON(w, 403, map[string]string{"error": "Wrong token."})
		return
	}
	logf("step-up ok from %s", ip)
	sv.grantStepUp(w, r)
}

// grantStepUp sets a step-up cookie good for stepUpFor, and answers with when it ends.
func (sv *Server) grantStepUp(w http.ResponseWriter, r *http.Request) {
	until := time.Now().Add(stepUpFor)
	http.SetCookie(w, &http.Cookie{Name: stepUpCookie, Value: sv.stepUpValue(until), Path: "/",
		MaxAge: int(stepUpFor / time.Second), HttpOnly: true, Secure: sv.overTLS(r), SameSite: http.SameSiteStrictMode})
	writeJSON(w, 200, map[string]int64{"until": until.Unix()})
}

// stepUpCheck is GET /api/stepup/check: 200 with a step-up in force (or step-up off), else the
// usual 403, so the page asks. Revealing a blurred ignored file uses it.
func (sv *Server) stepUpCheck(w http.ResponseWriter, r *http.Request) {
	if !sv.steppedUp(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// settingsGet is GET /api/settings: the settings.
func (sv *Server) settingsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"step_up": sv.settings.get().StepUp})
}

// settingsSet is POST /api/settings {step_up}. Turning step-up off needs a step-up (or a borrowed
// phone would simply switch it off first); turning it on doesn't.
func (sv *Server) settingsSet(w http.ResponseWriter, r *http.Request) {
	var b struct {
		StepUp *bool `json:"step_up"`
	}
	if !decode(w, r, 4096, &b) {
		return
	}
	if b.StepUp == nil {
		writeJSON(w, 400, map[string]string{"error": "nothing to change"})
		return
	}
	if !*b.StepUp && !sv.steppedUp(r) {
		writeJSON(w, 403, sv.needStepUp())
		return
	}
	if err := sv.settings.set(func(s *settings) { s.StepUp = *b.StepUp }); err != nil {
		writeErr(w, err)
		return
	}
	logf("settings: step-up turned %s from %s", map[bool]string{true: "on", false: "off"}[*b.StepUp], sv.clientIP(r))
	sv.settingsGet(w, r)
}
