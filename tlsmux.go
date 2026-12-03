package main

// TLS between machines (docs/design.md, "Architecture").
//
// Every hub has its own key (~/.nogt/tls/self.key). Machines recognize the hub by that key's
// fingerprint, the pin: the SHA-256 of its public key, carried in each join code. So a hub on a
// plain LAN, with no domain or certificate authority, still gets TLS that a machine can verify.
// A hub with a real certificate (--tls-dir) or behind a TLS proxy (--behind-proxy) is verified
// the normal way instead, and its join codes carry no pin.
//
// Browsers and machines share one port: each connection's first byte says whether it's a TLS
// handshake (0x16) or plain HTTP, which browsers may still use on a trusted LAN.

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

func selfKeyFile() string { return filepath.Join(nogtDir, "tls", "self.key") }

// hubKey loads the hub's own key, creating it on first use.
func hubKey() (*ecdsa.PrivateKey, error) {
	path := selfKeyFile()
	unlock, err := lockFile(path + ".lock") // two starts at once must not make two different keys
	if err != nil {
		return nil, err
	}
	defer unlock()
	if b, err := os.ReadFile(path); err == nil {
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, fmt.Errorf("%s is not a PEM key", path)
		}
		k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		ek, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s is not an ECDSA key", path)
		}
		return ek, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return nil, err
	}
	return k, nil
}

// selfCert is a self-signed certificate for the hub's own key, made fresh at each start. Its
// names don't matter to machines (they check the pin), but they help anyone looking at it.
func selfCert(key *ecdsa.PrivateKey, name string, ips []net.IP) (tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "nogt hub " + name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{name},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}

// pinOf is a certificate's pin: base64url SHA-256 of its public key (SPKI). It survives a new
// certificate for the same key.
func pinOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// errPinMismatch: the server reached isn't the hub a join code was made for (or the code's pin
// part is mistyped).
var errPinMismatch = errors.New("the hub's key doesn't match the pin in this machine's join code")

// machineClient is how a machine talks to its hub: TLS always; with a pin, the hub's key must
// match it (its certificate is otherwise unchecked: it's self-signed), without one the
// certificate is verified normally.
func machineClient(pin string, timeout time.Duration) *http.Client {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if pin != "" {
		cfg.InsecureSkipVerify = true // replaced by the pin check below: the hub's own key decides, not a certificate authority
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || pinOf(cs.PeerCertificates[0]) != pin {
				return errPinMismatch
			}
			return nil
		}
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		TLSClientConfig: cfg, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}}
}

// ---- one port, two protocols --------------------------------------------------------------

// splitListener accepts connections on one port and hands each to the TLS side or the plain
// side by its first byte. Serve the same http.Server on both.
type splitListener struct {
	inner        net.Listener
	tls, plain   *chanListener
	once         sync.Once
	closed       chan struct{}
	firstByteTTL time.Duration
}

func newSplitListener(l net.Listener) *splitListener {
	s := &splitListener{inner: l, closed: make(chan struct{}), firstByteTTL: 5 * time.Second}
	s.tls = &chanListener{addr: l.Addr(), conns: make(chan net.Conn), closed: s.closed, close: s.Close}
	s.plain = &chanListener{addr: l.Addr(), conns: make(chan net.Conn), closed: s.closed, close: s.Close}
	go s.run()
	return s
}

// run accepts connections until the listener is closed. Any other accept error (running out of
// file descriptors, say) is waited out, as net/http does, rather than taking the port down.
func (s *splitListener) run() {
	var delay time.Duration
	for {
		c, err := s.inner.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.Close()
				return
			}
			delay = min(max(delay*2, 5*time.Millisecond), time.Second)
			logf("accept failed: %v; retrying in %v", err, delay)
			select {
			case <-time.After(delay):
			case <-s.closed:
				return
			}
			continue
		}
		delay = 0
		go s.route(c)
	}
}

func (s *splitListener) route(c net.Conn) {
	if err := c.SetReadDeadline(time.Now().Add(s.firstByteTTL)); err != nil {
		_ = c.Close() // a connection we are dropping anyway
		return
	}
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		_ = c.Close() // a connection we are dropping anyway
		return
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		_ = c.Close() // a connection we are dropping anyway
		return
	}
	pc := &peekedConn{Conn: c, r: br}
	to := s.plain
	if first[0] == 0x16 { // TLS handshake record
		to = s.tls
	}
	select {
	case to.conns <- pc:
	case <-s.closed:
		_ = c.Close() // a connection we are dropping anyway
	}
}

func (s *splitListener) Close() error {
	var err error
	s.once.Do(func() { close(s.closed); err = s.inner.Close() })
	return err
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekedConn) Read(b []byte) (int, error) { return p.r.Read(b) }

type chanListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	close  func() error
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error   { return l.close() }
func (l *chanListener) Addr() net.Addr { return l.addr }
