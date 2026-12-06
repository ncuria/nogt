package main

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// A protected action needs a step-up: the login token entered again, good for stepUpFor. The hub
// checks the cookie itself, so one that's expired, altered, too long or from another hub's
// token doesn't count.
func TestStepUp(t *testing.T) {
	defer os.Remove(joinTokensFile())
	mintJoinToken("laptop")
	ts := newTestServer(t, "hub", false)
	remove := func(hdr map[string]string) (int, string) {
		code, body, _ := ts.do(t, "POST", "/api/machines/remove", `{"machine":"nobody"}`, hdr)
		return code, body
	}
	if code, body := remove(nil); code != 403 || !strings.Contains(body, `"step_up":true`) {
		t.Fatalf("without a step-up: %d %s", code, body)
	}
	if code, body, _ := ts.do(t, "POST", "/api/stepup", `{"password":"not the token"}`, nil); code != 403 || !strings.Contains(body, "Wrong token") {
		t.Errorf("a wrong token is refused (403, not 401, which the page takes to mean logged out): %d %s", code, body)
	}
	code, _, h := ts.do(t, "POST", "/api/stepup", `{"password":"`+ts.sv.token+`"}`, nil)
	var got *http.Cookie
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == stepUpCookie {
			got = c
		}
	}
	if code != 200 || got == nil || !got.HttpOnly || got.SameSite != http.SameSiteStrictMode || got.MaxAge != int(stepUpFor/time.Second) {
		t.Fatalf("the right token grants a step-up cookie (HttpOnly, SameSite Strict, %v): %d %+v", stepUpFor, code, got)
	}
	if code, body := remove(map[string]string{"Cookie": stepUpCookie + "=" + got.Value}); code != 404 {
		t.Errorf("with the step-up, the action goes ahead (to 'no machine named nobody'): %d %s", code, body)
	}
	other := newTestServer(t, "other", false) // another hub, another token
	for name, v := range map[string]string{
		"expired":       ts.sv.stepUpValue(time.Now().Add(-time.Second)),
		"altered":       strings.TrimSuffix(got.Value, got.Value[len(got.Value)-1:]) + map[bool]string{true: "1", false: "0"}[strings.HasSuffix(got.Value, "0")],
		"too long":      ts.sv.stepUpValue(time.Now().Add(time.Hour)),
		"another token": other.sv.stepUpValue(time.Now().Add(time.Minute)),
		"not a value":   "x",
	} {
		if code, _ := remove(map[string]string{"Cookie": stepUpCookie + "=" + v}); code != 403 {
			t.Errorf("a step-up cookie that's %s doesn't count: %d", name, code)
		}
	}
}

// Setting up the first machine needs no step-up: on a hub with no other machine, a join code
// exposes nothing. Once there is one, a join code for another machine needs one.
func TestFirstMachineNeedsNoStepUp(t *testing.T) {
	defer os.Remove(joinTokensFile())
	ts := newTestServer(t, "hub", false)
	join := func(name string) int {
		code, _, _ := ts.do(t, "POST", "/api/join-token", `{"machine":"`+name+`","platform":"darwin-arm64"}`, nil)
		return code
	}
	if code := join("laptop"); code == 403 {
		t.Error("the first machine's join code needs no step-up")
	}
	mintJoinToken("laptop")
	if code := join("desk"); code != 403 {
		t.Errorf("with a machine on the hub, another's join code needs a step-up: %d", code)
	}
	if code := join("laptop"); code == 403 {
		t.Error("a new code for the hub's only machine isn't another machine")
	}
}

// Step-up is a setting, on by default and kept on the hub. Turning it off needs a step-up (or a
// borrowed phone would switch it off first); turning it on doesn't; while it's off, protected
// actions don't ask.
func TestStepUpSetting(t *testing.T) {
	defer os.Remove(settingsFile())
	os.Remove(settingsFile())
	defer os.Remove(joinTokensFile())
	mintJoinToken("laptop")
	ts := newTestServer(t, "hub", false)
	if _, body, _ := ts.do(t, "GET", "/api/settings", "", nil); !strings.Contains(body, `"step_up":true`) {
		t.Fatalf("on by default: %s", body)
	}
	if code, _, _ := ts.do(t, "POST", "/api/settings", `{"step_up":false}`, nil); code != 403 {
		t.Errorf("turning it off without a step-up: %d", code)
	}
	if code, body, _ := ts.do(t, "POST", "/api/settings", `{"step_up":false}`, ts.stepUp(t)); code != 200 || !strings.Contains(body, `"step_up":false`) {
		t.Fatalf("turning it off with a step-up: %d %s", code, body)
	}
	if b, _ := os.ReadFile(settingsFile()); !strings.Contains(string(b), `"step_up": false`) {
		t.Errorf("kept on the hub: %s", b)
	}
	if code, _, _ := ts.do(t, "POST", "/api/machines/remove", `{"machine":"nobody"}`, nil); code == 403 {
		t.Error("while it's off, protected actions don't ask")
	}
	if code, _, _ := ts.do(t, "POST", "/api/settings", `{"step_up":true}`, nil); code != 200 {
		t.Errorf("turning it on needs no step-up: %d", code)
	}
	if loadSettings().get().StepUp != true {
		t.Error("turned back on, on disk")
	}
}

// Step-up attempts share the login's limit: the prompt is a second place to try tokens.
func TestStepUpIsRateLimited(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	var last int
	for i := 0; i < 12; i++ {
		last, _, _ = ts.do(t, "POST", "/api/stepup", `{"password":"`+ts.sv.token+`"}`, nil)
	}
	if last != 429 {
		t.Errorf("after the limit, attempts are refused: %d", last)
	}
}

// The login page's username names the hub, so a password manager keeps each hub's token apart
// and the step-up prompt (which uses the same name) finds it.
func TestLoginNamesTheHub(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	_, body, _ := ts.do(t, "GET", "/", "", map[string]string{"no-cookie": ""})
	host := strings.TrimPrefix(ts.URL, "http://")
	if !strings.Contains(body, `value="nogt @ `+host+`"`) {
		t.Errorf("the login form's username should be nogt @ %s", host)
	}
}
