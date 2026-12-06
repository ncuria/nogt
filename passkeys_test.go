package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---- a software passkey, for tests: what an authenticator builds and signs ----

// cborEnc encodes the few CBOR shapes a passkey sends: maps, ints, byte and text strings.
func cborEnc(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 256:
			return []byte{major<<5 | 24, byte(n)}
		case n < 65536:
			return []byte{major<<5 | 25, byte(n >> 8), byte(n)}
		}
		b := []byte{major<<5 | 26, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	}
	switch x := v.(type) {
	case int:
		if x < 0 {
			return head(1, uint64(-1-x))
		}
		return head(0, uint64(x))
	case []byte:
		return append(head(2, uint64(len(x))), x...)
	case string:
		return append(head(3, uint64(len(x))), x...)
	case map[any]any:
		keys := make([]any, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return string(cborEnc(keys[i])) < string(cborEnc(keys[j])) })
		out := head(5, uint64(len(x)))
		for _, k := range keys {
			out = append(append(out, cborEnc(k)...), cborEnc(x[k])...)
		}
		return out
	}
	panic("cborEnc: unsupported type")
}

type softPasskey struct {
	key    *ecdsa.PrivateKey
	credID []byte
	count  uint32
}

func newSoftPasskey() *softPasskey {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 16)
	rand.Read(id)
	return &softPasskey{key: k, credID: id}
}

func (p *softPasskey) cose() []byte {
	pub, _ := p.key.PublicKey.Bytes() // 0x04 || X || Y
	return cborEnc(map[any]any{1: 2, 3: algES256, -1: 1, -2: pub[1:33], -3: pub[33:65]})
}

func authDataFor(rpID string, flags byte, count uint32, credID, cose []byte) []byte {
	h := sha256.Sum256([]byte(rpID))
	b := append(h[:], flags, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(b[33:], count)
	if credID != nil {
		b = append(b, make([]byte, 16)...) // AAGUID: none
		b = append(b, byte(len(credID)>>8), byte(len(credID)))
		b = append(append(b, credID...), cose...)
	}
	return b
}

func clientData(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// register answers a registration challenge, as navigator.credentials.create would.
func (p *softPasskey) register(challenge, rpID, origin string) map[string]string {
	ad := authDataFor(rpID, flagUserPresent|flagUserVerified|flagCredential, 0, p.credID, p.cose())
	ao := cborEnc(map[any]any{"fmt": "none", "attStmt": map[any]any{}, "authData": ad})
	return map[string]string{"challenge": challenge, "clientDataJSON": b64url.EncodeToString(clientData("webauthn.create", challenge, origin)),
		"attestationObject": b64url.EncodeToString(ao), "name": "test key"}
}

// sign answers a challenge to log in or step up, as navigator.credentials.get would.
func (p *softPasskey) sign(challenge, rpID, origin string) assertion {
	p.count++
	ad := authDataFor(rpID, flagUserPresent|flagUserVerified, p.count, nil, nil)
	cd := clientData("webauthn.get", challenge, origin)
	h := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte(nil), ad...), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	return assertion{Challenge: challenge, ID: b64url.EncodeToString(p.credID), ClientDataJSON: b64url.EncodeToString(cd),
		AuthenticatorData: b64url.EncodeToString(ad), Signature: b64url.EncodeToString(sig)}
}

// ---- helpers over the test hub ----

func (ts *testServer) host() string { return strings.TrimPrefix(ts.URL, "http://") }

func (ts *testServer) origin() string { return ts.URL }

func (ts *testServer) rpID() string { h, _, _ := strings.Cut(ts.host(), ":"); return h }

// loggedIn: the header of a browser that logged in at the given time.
func (ts *testServer) loggedIn(at time.Time, more ...string) map[string]string {
	return map[string]string{"Cookie": strings.Join(append([]string{loginCookie + "=" + ts.sv.signedStamp("login", at)}, more...), "; ")}
}

func challengeOf(t *testing.T, body string) string {
	t.Helper()
	var o struct {
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal([]byte(body), &o); o.Challenge == "" {
		t.Fatalf("no challenge in %s", body)
	}
	return o.Challenge
}

func (ts *testServer) addPasskey(t *testing.T, p *softPasskey, hdr map[string]string) (int, string) {
	t.Helper()
	code, body, _ := ts.do(t, "POST", "/api/passkeys/begin", "{}", hdr)
	if code != 200 {
		return code, body
	}
	b, _ := json.Marshal(p.register(challengeOf(t, body), ts.rpID(), ts.origin()))
	code, body, _ = ts.do(t, "POST", "/api/passkeys/add", string(b), hdr)
	return code, body
}

func passkeyFiles(t *testing.T) {
	os.Remove(passkeysFile())
	t.Cleanup(func() { os.Remove(passkeysFile()); os.Remove(settingsFile()) })
}

// ---- the tests ----

// The first passkey needs no step-up within stepUpFor of logging in; a later login, or a second
// passkey, does. Logging in isn't a step-up: it exempts nothing else.
func TestFirstPasskeyAfterLogin(t *testing.T) {
	passkeyFiles(t)
	defer os.Remove(joinTokensFile())
	mintJoinToken("laptop")
	ts := newTestServer(t, "hub", false)
	if code, _ := ts.addPasskey(t, newSoftPasskey(), nil); code != 403 {
		t.Errorf("without a recent login or a step-up: %d", code)
	}
	if code, _ := ts.addPasskey(t, newSoftPasskey(), ts.loggedIn(time.Now().Add(-stepUpFor-time.Second))); code != 403 {
		t.Errorf("a login longer ago than %v doesn't exempt it: %d", stepUpFor, code)
	}
	if code, body := ts.addPasskey(t, newSoftPasskey(), ts.loggedIn(time.Now())); code != 200 || !strings.Contains(body, "test key") {
		t.Fatalf("the first, right after logging in: %d %s", code, body)
	}
	if code, _ := ts.addPasskey(t, newSoftPasskey(), ts.loggedIn(time.Now())); code != 403 {
		t.Errorf("a second passkey isn't the first: it needs a step-up: %d", code)
	}
	if code, _, _ := ts.do(t, "POST", "/api/machines/remove", `{"machine":"nobody"}`, ts.loggedIn(time.Now())); code != 403 {
		t.Errorf("a recent login exempts nothing else: %d", code)
	}
	if code, _ := ts.addPasskey(t, newSoftPasskey(), ts.stepUp(t)); code != 200 {
		t.Errorf("with a step-up, a second passkey: %d", code)
	}
	forged := map[string]string{"Cookie": loginCookie + "=" + newTestServer(t, "other", false).sv.signedStamp("login", time.Now())}
	passkeyFiles(t)
	ts.sv.passkeys = loadPasskeys()
	if code, _ := ts.addPasskey(t, newSoftPasskey(), forged); code != 403 {
		t.Errorf("a login time signed by another hub doesn't count: %d", code)
	}
}

// A registered passkey logs in, and confirms a step-up, which then lets a protected action through.
func TestPasskeyLoginAndStepUp(t *testing.T) {
	passkeyFiles(t)
	ts := newTestServer(t, "hub", false)
	pk := newSoftPasskey()
	if code, body := ts.addPasskey(t, pk, ts.loggedIn(time.Now())); code != 200 {
		t.Fatalf("register: %d %s", code, body)
	}
	none := map[string]string{"no-cookie": ""}
	code, body, _ := ts.do(t, "POST", "/login/passkey/begin", "{}", none)
	if code != 200 {
		t.Fatalf("login begin: %d %s", code, body)
	}
	a, _ := json.Marshal(pk.sign(challengeOf(t, body), ts.rpID(), ts.origin()))
	code, body, h := ts.do(t, "POST", "/login/passkey", string(a), none)
	names := map[string]bool{}
	for _, c := range (&http.Response{Header: h}).Cookies() {
		names[c.Name] = true
	}
	if code != 200 || !names["nogt"] || !names[loginCookie] {
		t.Fatalf("logging in with a passkey sets the login cookies: %d %s %v", code, body, names)
	}
	code, body, _ = ts.do(t, "POST", "/api/stepup/passkey/begin", "{}", nil)
	if code != 200 || !strings.Contains(body, b64url.EncodeToString(pk.credID)) {
		t.Fatalf("step-up begin lists the hub's passkeys: %d %s", code, body)
	}
	a, _ = json.Marshal(pk.sign(challengeOf(t, body), ts.rpID(), ts.origin()))
	code, body, h = ts.do(t, "POST", "/api/stepup/passkey", string(a), nil)
	var up string
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == stepUpCookie {
			up = c.Name + "=" + c.Value
		}
	}
	if code != 200 || up == "" {
		t.Fatalf("a passkey confirms a step-up: %d %s", code, body)
	}
	if code, _, _ := ts.do(t, "POST", "/api/passkeys/remove", `{"id":"`+b64url.EncodeToString(pk.credID)+`"}`, nil); code != 403 {
		t.Errorf("removing a passkey needs a step-up: %d", code)
	}
	if code, body, _ := ts.do(t, "POST", "/api/passkeys/remove", `{"id":"`+b64url.EncodeToString(pk.credID)+`"}`, map[string]string{"Cookie": up}); code != 200 || strings.Contains(body, "test key") {
		t.Errorf("with the passkey's step-up, it's removed: %d %s", code, body)
	}
}

// What a hub must refuse: an answer from another site or page, to a used, stale or other-purpose
// challenge, badly signed, with no one present, from an unknown passkey, or with its counter gone
// backwards; and a passkey login from another site's page.
func TestPasskeyRefusals(t *testing.T) {
	passkeyFiles(t)
	ts := newTestServer(t, "hub", false)
	pk := newSoftPasskey()
	if code, body := ts.addPasskey(t, pk, ts.loggedIn(time.Now())); code != 200 {
		t.Fatalf("register: %d %s", code, body)
	}
	none := map[string]string{"no-cookie": ""}
	begin := func() string {
		_, body, _ := ts.do(t, "POST", "/login/passkey/begin", "{}", none)
		return challengeOf(t, body)
	}
	try := func(a assertion) int {
		ts.sv.limit.mu.Lock()
		ts.sv.limit.hits = nil // each refusal must be the hub's judgement, not the rate limit's
		ts.sv.limit.mu.Unlock()
		b, _ := json.Marshal(a)
		code, _, _ := ts.do(t, "POST", "/login/passkey", string(b), none)
		if code == 429 {
			t.Fatal("rate-limited: the test would prove nothing")
		}
		return code
	}
	cases := map[string]func() assertion{
		"another site (RP ID)":  func() assertion { return pk.sign(begin(), "evil.example", ts.origin()) },
		"another page (origin)": func() assertion { return pk.sign(begin(), ts.rpID(), "https://evil.example") },
		"a made-up challenge":   func() assertion { return pk.sign("bm9wZQ", ts.rpID(), ts.origin()) },
		"a registration challenge": func() assertion {
			_, body, _ := ts.do(t, "POST", "/api/passkeys/begin", "{}", ts.stepUp(t))
			return pk.sign(challengeOf(t, body), ts.rpID(), ts.origin())
		},
		"a bad signature": func() assertion {
			a := pk.sign(begin(), ts.rpID(), ts.origin())
			sig, _ := unb64(a.Signature)
			sig[len(sig)-1] ^= 1
			a.Signature = b64url.EncodeToString(sig)
			return a
		},
		"an unknown passkey": func() assertion { return newSoftPasskey().sign(begin(), ts.rpID(), ts.origin()) },
		"no one present": func() assertion {
			a := pk.sign(begin(), ts.rpID(), ts.origin())
			ad, _ := unb64(a.AuthenticatorData)
			ad[32] = 0 // no user-present flag: re-signed, so only the flag is wrong
			cd, _ := unb64(a.ClientDataJSON)
			h := sha256.Sum256(cd)
			d := sha256.Sum256(append(append([]byte(nil), ad...), h[:]...))
			sig, _ := ecdsa.SignASN1(rand.Reader, pk.key, d[:])
			a.AuthenticatorData, a.Signature = b64url.EncodeToString(ad), b64url.EncodeToString(sig)
			return a
		},
		"a counter gone backwards": func() assertion { pk.count = 0; return pk.sign(begin(), ts.rpID(), ts.origin()) },
	}
	if code := try(pk.sign(begin(), ts.rpID(), ts.origin())); code != 200 { // first a good one, so the counter is set
		t.Fatalf("a good login: %d", code)
	}
	for name, mk := range cases {
		if code := try(mk()); code != 403 {
			t.Errorf("%s: must be refused (403): %d", name, code)
		}
	}
	ch := begin()
	good := pk.sign(ch, ts.rpID(), ts.origin())
	if try(good) != 200 || try(good) == 200 {
		t.Error("a challenge is good once")
	}
	b, _ := json.Marshal(pk.sign(begin(), ts.rpID(), ts.origin()))
	if code, body, _ := ts.do(t, "POST", "/login/passkey", string(b), map[string]string{"no-cookie": "", "Sec-Fetch-Site": "cross-site"}); code != 403 || !strings.Contains(body, "cross-origin") {
		t.Errorf("a passkey login from another site's page: %d", code)
	}
}

// The other kinds of passkey key: Ed25519 and RSA, as some authenticators (Windows Hello) make.
func TestPasskeyKeyTypes(t *testing.T) {
	msgAD, cd := []byte("authenticator data"), []byte(`{"type":"webauthn.get"}`)
	h := sha256.Sum256(cd)
	msg := append(append([]byte(nil), msgAD...), h[:]...)
	digest := sha256.Sum256(msg)

	epub, epriv, _ := ed25519.GenerateKey(rand.Reader)
	ek := cborEnc(map[any]any{1: 1, 3: algEdDSA, -1: 6, -2: []byte(epub)})
	key, alg, err := coseKey(ek)
	if err != nil || verifySig(key, alg, msgAD, cd, ed25519.Sign(epriv, msg)) != nil {
		t.Errorf("Ed25519: %v", err)
	}
	if verifySig(key, alg, msgAD, []byte("other"), ed25519.Sign(epriv, msg)) == nil {
		t.Error("Ed25519: a signature over something else must fail")
	}

	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	e := []byte{1, 0, 1}
	rkCose := cborEnc(map[any]any{1: 3, 3: algRS256, -1: rk.PublicKey.N.Bytes(), -2: e})
	key, alg, err = coseKey(rkCose)
	sig, _ := rsa.SignPKCS1v15(rand.Reader, rk, crypto.SHA256, digest[:])
	if err != nil || verifySig(key, alg, msgAD, cd, sig) != nil {
		t.Errorf("RS256: %v", err)
	}

	if _, _, err := coseKey(cborEnc(map[any]any{1: 2, 3: algES256, -1: 1, -2: bytes.Repeat([]byte{1}, 32), -3: bytes.Repeat([]byte{2}, 32)})); err == nil {
		t.Error("an EC point that isn't on the curve must be refused")
	}
	if _, _, err := coseKey(cborEnc(map[any]any{1: 2, 3: -36, -1: 3})); err == nil {
		t.Error("an unsupported algorithm must be refused")
	}
}

// The CBOR reader: what passkeys send, and what it refuses.
func TestCBOR(t *testing.T) {
	v, rest, err := cborDecode(append(cborEnc(map[any]any{"a": 1, -2: []byte{9}, 3: "x"}), 0xff))
	m, _ := v.(map[any]any)
	if err != nil || m["a"] != int64(1) || !bytes.Equal(m[int64(-2)].([]byte), []byte{9}) || m[int64(3)] != "x" || !bytes.Equal(rest, []byte{0xff}) {
		t.Errorf("a map: %v %v %v", v, rest, err)
	}
	deep := bytes.Repeat([]byte{0x81}, 40) // arrays in arrays
	for name, b := range map[string][]byte{
		"truncated":                      cborEnc("hello")[:3],
		"too deep":                       append(deep, 0x00),
		"indefinite length":              {0x5f, 0x41, 0x00, 0xff},
		"a string longer than its input": {0x5a, 0xff, 0xff, 0xff, 0xff},
		"a map key that's a map":         {0xa1, 0xa0, 0x00},
		"empty":                          {},
	} {
		if _, _, err := cborDecode(b); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
}
