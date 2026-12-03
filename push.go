package main

// Push notifications (Web Push, RFC 8030/8291/8292), standard library only.
//
// The hub watches the merged session list and notifies subscribed devices when a session starts
// needing someone (a permission prompt, or a question): never for idle nudges or screen content.
// Messages are encrypted end to end (aes128gcm); the browser vendor's push service (Apple, Google,
// Mozilla) only carries them. Payload: a title "<machine> · <folder>", a body "needs approval" or
// "is waiting for you", and a link.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ncuria/nogt/internal/fleet"
)

var b64 = base64.RawURLEncoding

type pushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	Label string    `json:"label,omitempty"`
	Added time.Time `json:"added"`
}

// defaultPushClient sends to the push services (Apple, Google, Mozilla). It never follows a
// redirect: a subscription's address is where the message goes, and nowhere else.
var defaultPushClient = &http.Client{Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// pushStore holds the hub's VAPID key (~/.nogt/vapid.pem, PKCS#8) and its subscribed devices
// and contact (~/.nogt/push.json).
type pushStore struct {
	client  *http.Client // nil: defaultPushClient (tests point it at a local fake service)
	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	subject string // VAPID "sub": the hub's own https origin (push services want a contact)
	subs    []pushSub
}

func pushFiles() (string, string) {
	return filepath.Join(nogtDir, "vapid.pem"), filepath.Join(nogtDir, "push.json")
}

type pushFile struct {
	Subject string    `json:"subject,omitempty"`
	Devices []pushSub `json:"devices"`
}

func loadPushStore() *pushStore {
	ps := &pushStore{}
	kf, sf := pushFiles()
	damaged := false
	if b, err := os.ReadFile(kf); err == nil {
		k, err := parseECKey(b)
		if err != nil {
			// Set aside, so the new key that's made can be saved in its place (rather than a new
			// one at every start). Devices subscribed with the old key must subscribe again.
			aside := fmt.Sprintf("%s.damaged-%d", kf, time.Now().Unix())
			logf("%s can't be read (%v): moved to %s; a new key is made, and devices need to turn notifications on again", kf, err, aside)
			_ = os.Rename(kf, aside) // if even that fails, the key below is simply not saved, and the log says so
			damaged = true
		} else {
			ps.key = k
		}
	}
	if b, err := os.ReadFile(sf); err == nil {
		var f pushFile
		if err := json.Unmarshal(b, &f); err != nil {
			logf("%s ignored: %v", sf, err)
		} else if !damaged { // subscriptions belong to the key they were made with
			ps.subject, ps.subs = f.Subject, f.Devices
		}
	}
	return ps
}

func parseECKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("not a PEM file")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an ECDSA key")
	}
	return ek, nil
}

// save writes the key (once) and the devices. Called with ps.mu held.
func (ps *pushStore) save() {
	kf, sf := pushFiles()
	if ps.key != nil {
		if _, err := os.Stat(kf); os.IsNotExist(err) {
			der, err := x509.MarshalPKCS8PrivateKey(ps.key)
			if err == nil {
				err = writeFileAtomic(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
			}
			if err != nil {
				logf("push key not saved: %v", err)
			}
		}
	}
	b, err := json.MarshalIndent(pushFile{Subject: ps.subject, Devices: ps.subs}, "", "  ")
	if err == nil {
		err = writeFileAtomic(sf, b)
	}
	if err != nil {
		logf("push devices not saved: %v", err)
	}
}

// publicKey returns the VAPID application server key (uncompressed P-256 point), creating the
// key pair on first use.
func (ps *pushStore) publicKey() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "" // only if the system's randomness fails; the page then shows notifications as unavailable
		}
		ps.key = k
		ps.save()
	}
	return b64.EncodeToString(rawPublic(ps.key))
}

// rawPublic is the uncompressed P-256 point (65 bytes), the form browsers and VAPID expect.
func rawPublic(k *ecdsa.PrivateKey) []byte {
	ek, err := k.PublicKey.ECDH()
	if err != nil {
		return nil
	}
	return ek.Bytes()
}

func (ps *pushStore) add(s pushSub, subject string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	kept := ps.subs[:0]
	for _, x := range ps.subs {
		if x.Endpoint != s.Endpoint {
			kept = append(kept, x)
		}
	}
	s.Added = time.Now()
	ps.subs = append(kept, s)
	if subject != "" {
		ps.subject = subject
	}
	ps.save()
}

func (ps *pushStore) remove(endpoint string) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	kept, found := ps.subs[:0], false
	for _, x := range ps.subs {
		if x.Endpoint == endpoint {
			found = true
			continue
		}
		kept = append(kept, x)
	}
	ps.subs = kept
	ps.save()
	return found
}

func (ps *pushStore) list() []pushSub {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return append([]pushSub{}, ps.subs...)
}

// ---- RFC 8291 message encryption (aes128gcm) -----------------------------------------

// encryptPush encrypts plaintext for a subscription (its p256dh key and auth secret). The
// ephemeral key and salt are parameters so tests can check the exact RFC 8291 derivation.
func encryptPush(uaPub, auth, plaintext []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	uaKey, err := ecdh.P256().NewPublicKey(uaPub)
	if err != nil {
		return nil, fmt.Errorf("bad subscription key: %v", err)
	}
	shared, err := as.ECDH(uaKey)
	if err != nil {
		return nil, err
	}
	asPub := as.PublicKey().Bytes()
	keyInfo := "WebPush: info\x00" + string(uaPub) + string(asPub)
	ikm, err := hkdf.Key(sha256.New, shared, auth, keyInfo, 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, append(append([]byte{}, plaintext...), 2), nil) // 0x02: last record
	var body bytes.Buffer
	body.Write(salt)
	body.Write(binary.BigEndian.AppendUint32(nil, 4096)) // record size
	body.WriteByte(byte(len(asPub)))
	body.Write(asPub)
	body.Write(ct)
	return body.Bytes(), nil
}

// vapidJWT is the RFC 8292 ES256 token for one push service origin.
func vapidJWT(key *ecdsa.PrivateKey, audience, subject string) (string, error) {
	head := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{"aud": audience, "exp": time.Now().Add(12 * time.Hour).Unix(), "sub": subject})
	signing := head + "." + b64.EncodeToString(claims)
	h := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + b64.EncodeToString(sig), nil
}

var errGone = errors.New("subscription gone")

func (ps *pushStore) send(s pushSub, payload []byte) error {
	ps.mu.Lock()
	key, subject := ps.key, ps.subject
	ps.mu.Unlock()
	if key == nil {
		return errors.New("no VAPID key")
	}
	if subject == "" { // the hub's own https address is used once a device subscribes; until then, the project's domain
		subject = "https://nogt.net"
	}
	uaPub, err1 := b64.DecodeString(strings.TrimRight(s.Keys.P256dh, "="))
	auth, err2 := b64.DecodeString(strings.TrimRight(s.Keys.Auth, "="))
	if err1 != nil || err2 != nil {
		return errors.New("bad subscription keys")
	}
	as, _ := ecdh.P256().GenerateKey(rand.Reader) // never fails with crypto/rand (see randToken)
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // never fails (see randToken)
	body, err := encryptPush(uaPub, auth, payload, as, salt)
	if err != nil {
		return err
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" {
		return errors.New("bad endpoint")
	}
	jwt, err := vapidJWT(key, u.Scheme+"://"+u.Host, subject)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("TTL", "600")
	req.Header.Set("Urgency", "high")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+b64.EncodeToString(rawPublic(key)))
	c := ps.client
	if c == nil {
		c = defaultPushClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		return errGone
	case resp.StatusCode >= 300: // the service's own words go to the log, not back to the page
		logf("push: %s answered %s: %s", u.Host, resp.Status, strings.TrimSpace(string(msg)))
		return fmt.Errorf("the push service answered %s", resp.Status)
	}
	return nil
}

// notifyAll sends one notification to every subscribed device, dropping dead subscriptions.
func (ps *pushStore) notifyAll(title, body, link, tag string) int {
	payload, _ := json.Marshal(map[string]string{"title": title, "body": body, "url": link, "tag": tag})
	sent := 0
	for _, s := range ps.list() {
		switch err := ps.send(s, payload); {
		case err == nil:
			sent++
		case errors.Is(err, errGone):
			ps.remove(s.Endpoint)
			logf("push: removed an expired subscription (%s)", s.Label)
		default:
			logf("push to %s failed: %v", s.Label, err)
		}
	}
	return sent
}

// ---- what to notify about ---------------------------------------------------------------

func needsYou(status string) bool {
	return status == fleet.StatusNeedsApproval || status == fleet.StatusWaiting
}

// pushTransitions returns the sessions that have just started needing someone, and updates
// prev. The first call only records state (no notifications for what was already waiting).
func pushTransitions(prev map[string]string, list []fleet.Session, first bool) []fleet.Session {
	var out []fleet.Session
	seen := map[string]bool{}
	for _, s := range list {
		seen[s.ID] = true
		was, known := prev[s.ID]
		if !first && needsYou(s.Status) && (!known || !needsYou(was)) {
			out = append(out, s)
		}
		prev[s.ID] = s.Status
	}
	for id := range prev {
		if !seen[id] {
			delete(prev, id)
		}
	}
	return out
}

// news picks the alerts to send. firsts are sessions from machines' first reports since this hub
// started: what was already waiting then isn't news, so each stays quiet until the list shows it
// (and so records it); the list may be a moment older than those reports. A session that starts
// later on the same machine is news, as is one on a machine that had none at first.
func news(prev map[string]string, quiet map[string]time.Time, firsts, list []fleet.Session, first bool) []fleet.Session {
	for _, s := range firsts {
		quiet[s.ID] = time.Now()
	}
	var out []fleet.Session
	for _, s := range pushTransitions(prev, list, first) {
		if _, q := quiet[s.ID]; !q {
			out = append(out, s)
		}
	}
	for _, s := range list {
		delete(quiet, s.ID)
	}
	for id, at := range quiet { // a session that ended before it was ever listed
		if time.Since(at) > time.Minute {
			delete(quiet, id)
		}
	}
	return out
}

func folderOf(cwd string) string {
	parts := strings.FieldsFunc(cwd, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return cwd
	}
	return parts[len(parts)-1]
}

// sessionLink: the page for one session, pinned to the Claude running there now. If the terminal
// is reused by the time the link is opened, the page says so instead of typing into the new one.
func sessionLink(s fleet.Session) string {
	if s.Pid > 0 {
		return fmt.Sprintf("/#/%s@%d", s.ID, s.Pid)
	}
	return "/#/" + s.ID
}

// pushCooldown: at most one alert per session in this time.
const pushCooldown = 90 * time.Second

// alerts: the sessions that have just started needing someone. The list is read first and the
// machines' first reports taken after it: a first report that lands in between is then already
// taken (kept quiet) even though the list doesn't show it yet, rather than missed by both.
func (sv *Server) alerts(prev map[string]string, quiet map[string]time.Time, first bool) ([]fleet.Session, error) {
	list, err := sv.s.get(time.Second, false)
	if err != nil {
		return nil, err // the first reports stay where they are for the next try
	}
	betweenListAndFirsts()
	return news(prev, quiet, sv.s.takeFirstReports(), list, first), nil
}

// betweenListAndFirsts: nothing, except in a test that lands a first report exactly there.
var betweenListAndFirsts = func() {}

// watchForPush runs on every machine but only does work where devices have subscribed (the hub).
// It looks whenever a machine reports a change, and at least every 4 s.
func (sv *Server) watchForPush(ctx context.Context) {
	prev, first, quiet := map[string]string{}, true, map[string]time.Time{}
	cooldown := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sv.s.changed:
		case <-time.After(4 * time.Second):
		}
		if len(sv.push.list()) == 0 {
			first = true
			continue
		}
		alerts, err := sv.alerts(prev, quiet, first)
		if err != nil {
			continue
		}
		for id, at := range cooldown {
			if time.Since(at) >= pushCooldown {
				delete(cooldown, id)
			}
		}
		for _, s := range alerts {
			if time.Since(cooldown[s.ID]) < pushCooldown {
				continue
			}
			cooldown[s.ID] = time.Now()
			what := "needs approval"
			if s.Status == fleet.StatusWaiting {
				what = "is waiting for you"
			}
			n := sv.push.notifyAll(s.Machine+" · "+folderOf(s.Cwd), what, sessionLink(s), s.ID)
			logf("push: %s %s -> %d device(s)", s.ID, what, n)
		}
		first = false
	}
}
