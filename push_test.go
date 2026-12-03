package main

// Web Push: RFC 8291 encryption checked by decrypting it the way a browser would, RFC 8292
// VAPID tokens checked against the public key, and the whole send path against a fake push
// service.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

// HKDF written out from RFC 5869, apart from the standard library's that the code under test
// uses, so the two check each other.
func hkdfExtract(salt, ikm []byte) []byte {
	m := hmac.New(sha256.New, salt)
	m.Write(ikm)
	return m.Sum(nil)
}

func hkdfExpand(prk, info []byte, n int) []byte { // one block: n <= 32 is all Web Push needs
	m := hmac.New(sha256.New, prk)
	m.Write(info)
	m.Write([]byte{1})
	return m.Sum(nil)[:n]
}

// decryptPush is the receiving side (what a browser does), written independently from the RFC.
func decryptPush(t *testing.T, ua *ecdh.PrivateKey, auth, body []byte) []byte {
	t.Helper()
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if rs != 4096 || idlen != 65 {
		t.Fatalf("header: rs=%d idlen=%d", rs, idlen)
	}
	asPubBytes, ct := body[21:21+idlen], body[21+idlen:]
	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := ua.ECDH(asPub)
	info := append(append([]byte("WebPush: info\x00"), ua.PublicKey().Bytes()...), asPubBytes...)
	ikm := hkdfExpand(hkdfExtract(auth, shared), info, 32)
	prk := hkdfExtract(salt, ikm)
	block, _ := aes.NewCipher(hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16))
	gcm, _ := cipher.NewGCM(block)
	pt, err := gcm.Open(nil, hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12), ct, nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if pt[len(pt)-1] != 2 {
		t.Fatalf("missing last-record delimiter")
	}
	return pt[:len(pt)-1]
}

func TestPushEncryptionRoundTrip(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	rand.Read(auth)
	as, _ := ecdh.P256().GenerateKey(rand.Reader)
	salt := make([]byte, 16)
	rand.Read(salt)
	msg := []byte(`{"title":"desk · app","body":"needs approval"}`)
	body, err := encryptPush(ua.PublicKey().Bytes(), auth, msg, as, salt)
	if err != nil {
		t.Fatal(err)
	}
	if got := decryptPush(t, ua, auth, body); !bytes.Equal(got, msg) {
		t.Fatalf("round trip = %q", got)
	}
	wrongAuth := make([]byte, 16)
	if _, err := encryptPush([]byte("not a key"), wrongAuth, msg, as, salt); err == nil {
		t.Error("an invalid subscription key must be refused")
	}
}

func TestVAPIDToken(t *testing.T) {
	ps := &pushStore{}
	ps.key, _ = ecdsa.GenerateKey(ecdhCurve(), rand.Reader)
	tok, err := vapidJWT(ps.key, "https://push.example.net", "https://hub.example.net")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token: %s", tok)
	}
	var claims map[string]any
	raw, _ := b64.DecodeString(parts[1])
	json.Unmarshal(raw, &claims)
	if claims["aud"] != "https://push.example.net" || claims["sub"] != "https://hub.example.net" {
		t.Errorf("claims: %v", claims)
	}
	sig, _ := b64.DecodeString(parts[2])
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&ps.key.PublicKey, h[:], r, s) {
		t.Error("ES256 signature does not verify")
	}
	if len(rawPublic(ps.key)) != 65 {
		t.Error("application server key must be an uncompressed P-256 point")
	}
}

func TestPushTransitions(t *testing.T) {
	prev := map[string]string{}
	list := func(st map[string]string) []fleet.Session {
		var out []fleet.Session
		for id, s := range st {
			out = append(out, fleet.Session{ID: id, Status: s})
		}
		return out
	}
	if got := pushTransitions(prev, list(map[string]string{"a": "needs_approval", "b": "idle"}), true); len(got) != 0 {
		t.Error("the first look only records state: no alert for what was already waiting")
	}
	got := pushTransitions(prev, list(map[string]string{"a": "needs_approval", "b": "needs_approval", "c": "done"}), false)
	if len(got) != 1 || got[0].ID != "b" {
		t.Errorf("only b just started needing you: %v", got)
	}
	if got := pushTransitions(prev, list(map[string]string{"a": "running", "b": "waiting"}), false); len(got) != 0 {
		t.Errorf("staying in needs-you (approval -> waiting) is not a new alert: %v", got)
	}
	if got := pushTransitions(prev, list(map[string]string{"a": "needs_approval"}), false); len(got) != 1 {
		t.Errorf("a needs you again after running: %v", got)
	}
	if _, ok := prev["c"]; ok {
		t.Error("ended sessions must be forgotten")
	}
	if folderOf(`C:\src\repos\Thing`) != "Thing" || folderOf("~/dev/acme/app") != "app" {
		t.Error("folderOf")
	}
}

func TestPushSendAndAPI(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	rand.Read(auth)
	var got []byte
	var hdr http.Header
	status := 201
	svc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer svc.Close()
	vf, sf := pushFiles()
	defer os.Remove(vf)
	defer os.Remove(sf)

	ts := newTestServer(t, "hub", true)
	ts.sv.push.client = svc.Client() // this test's server only: nothing to restore
	code, body, _ := ts.do(t, "GET", "/api/push/key", "", nil)
	if code != 200 || !strings.Contains(body, `"key"`) {
		t.Fatalf("key: %d %s", code, body)
	}
	sub := map[string]any{"endpoint": svc.URL + "/push/abc", "keys": map[string]string{
		"p256dh": b64.EncodeToString(ua.PublicKey().Bytes()), "auth": b64.EncodeToString(auth)}}
	req, _ := json.Marshal(map[string]any{"subscription": sub, "label": "test phone"})
	if code, body, _ := ts.do(t, "POST", "/api/push/subscribe", string(req), map[string]string{"X-Forwarded-Proto": "https"}); code != 200 {
		t.Fatalf("subscribe: %d %s", code, body)
	}
	if n := ts.sv.push.notifyAll("desk · app", "needs approval", "/#/desk:tty1", "desk:tty1"); n != 1 {
		t.Fatalf("sent to %d devices", n)
	}
	if hdr.Get("Content-Encoding") != "aes128gcm" || !strings.HasPrefix(hdr.Get("Authorization"), "vapid t=") || hdr.Get("TTL") == "" {
		t.Errorf("push headers: %v", hdr)
	}
	var msg map[string]string
	json.Unmarshal(decryptPush(t, ua, auth, got), &msg)
	if msg["title"] != "desk · app" || msg["url"] != "/#/desk:tty1" {
		t.Errorf("notification: %v", msg)
	}
	status = 410 // the device unsubscribed at the push service
	ts.sv.push.notifyAll("x", "y", "/", "")
	if n := len(ts.sv.push.list()); n != 0 {
		t.Errorf("an expired subscription must be dropped, %d left", n)
	}
	if code, _, _ := ts.do(t, "GET", "/manifest.webmanifest", "", map[string]string{"no-cookie": ""}); code != 200 {
		t.Errorf("manifest must be public: %d", code)
	}
	if code, _, _ := ts.do(t, "GET", "/icons/any-192.png", "", map[string]string{"no-cookie": ""}); code != 200 {
		t.Errorf("icons must be public: %d", code)
	}
	if code, _, _ := ts.do(t, "GET", "/icons/../web-token", "", map[string]string{"no-cookie": ""}); code == 200 {
		t.Error("only icons are public")
	}
}

func ecdhCurve() elliptic.Curve { return elliptic.P256() }

// RFC 8291 Appendix A: the published example, byte for byte.
func TestPushEncryptionRFC8291Example(t *testing.T) {
	d := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	as, err := ecdh.P256().NewPrivateKey(d("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	uaPub := d("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	got, err := encryptPush(uaPub, d("BTBZMqHH6r4Tts7J_aSIgg"), []byte("When I grow up, I want to be a watermelon"), as, d("DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if g := base64.RawURLEncoding.EncodeToString(got); g != want {
		t.Errorf("RFC 8291 example:\n got %s\nwant %s", g, want)
	}
}

// After a hub restart, what a machine's first report shows waiting isn't news, even when the list
// lags behind that report; anything after it is, including a machine's first session when it
// reported none at first.
func TestFirstReportOfAMachineIsNotNews(t *testing.T) {
	prev, quiet := map[string]string{}, map[string]time.Time{}
	hub := fleet.Session{ID: "hub:t1", Machine: "hub", Status: fleet.StatusIdle}
	news(prev, quiet, nil, []fleet.Session{hub}, true)
	waiting := fleet.Session{ID: "desk:t1", Machine: "desk", Status: fleet.StatusNeedsApproval}
	if got := news(prev, quiet, []fleet.Session{waiting}, []fleet.Session{hub}, false); len(got) != 0 { // the list is behind
		t.Errorf("nothing to say yet: %+v", got)
	}
	if got := news(prev, quiet, nil, []fleet.Session{hub, waiting}, false); len(got) != 0 {
		t.Errorf("a prompt already waiting when the machine reconnected: %+v", got)
	}
	asks := fleet.Session{ID: "desk:t2", Machine: "desk", Status: fleet.StatusWaiting}
	if got := news(prev, quiet, nil, []fleet.Session{hub, waiting, asks}, false); len(got) != 1 || got[0].ID != "desk:t2" {
		t.Errorf("a new question on a known machine is news: %+v", got)
	}
	// lab's first report has no sessions; its first session, asking at once, is news.
	lab := fleet.Session{ID: "lab:t1", Machine: "lab", Status: fleet.StatusNeedsApproval}
	if got := news(prev, quiet, nil, []fleet.Session{hub, waiting, asks, lab}, false); len(got) != 1 || got[0].ID != "lab:t1" {
		t.Errorf("the first session of a machine that had reported none: %+v", got)
	}
}

// A damaged key file is set aside and replaced once, not regenerated at every start; the devices
// subscribed with the old key are dropped, since pushes to them would fail.
func TestDamagedPushKeyIsReplacedOnce(t *testing.T) {
	kf, sf := pushFiles()
	defer os.Remove(kf)
	defer os.Remove(sf)
	os.WriteFile(kf, []byte("not a key"), 0o600)
	os.WriteFile(sf, []byte(`{"devices":[{"endpoint":"https://push.example/x","label":"old"}]}`), 0o600)
	ps := loadPushStore()
	if len(ps.list()) != 0 {
		t.Error("devices of the damaged key must be dropped")
	}
	first := ps.publicKey()
	if again := loadPushStore().publicKey(); first == "" || again != first {
		t.Error("the new key must be saved and used from then on")
	}
	aside, _ := filepath.Glob(kf + ".damaged-*")
	for _, a := range aside {
		os.Remove(a)
	}
	if len(aside) != 1 {
		t.Errorf("the damaged file should be kept aside once: %v", aside)
	}
}

// A renewed subscription takes the place of the one it replaces, keeping the device's name.
func TestRenewedSubscriptionKeepsItsName(t *testing.T) {
	ts := newTestServer(t, "hub", false)
	kf, sf := pushFiles()
	defer os.Remove(kf)
	defer os.Remove(sf)
	sub := func(endpoint, extra string) {
		body := `{"subscription":{"endpoint":"` + endpoint + `","keys":{"p256dh":"BAAA","auth":"AAAA"}}` + extra + `}`
		if code, b, _ := ts.do(t, "POST", "/api/push/subscribe", body, nil); code != 200 {
			t.Fatalf("subscribe: %d %s", code, b)
		}
	}
	sub("https://push.example/old", `,"label":"the phone"`)
	sub("https://push.example/new", `,"replaces":"https://push.example/old"`)
	list := ts.sv.push.list()
	if len(list) != 1 || list[0].Endpoint != "https://push.example/new" || list[0].Label != "the phone" {
		t.Errorf("one device, renewed, with its name: %+v", list)
	}
}
