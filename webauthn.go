package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Passkeys (WebAuthn), verified by nogt itself with Go's own crypto: the pieces of the standard a
// hub needs, and no more. A passkey registers a public key; later, to log in or step up, it signs
// a one-time challenge, and the hub checks that signature, the page's origin, the hub's name and
// the challenge. Attestation (proof of which device made the passkey) isn't asked for: "none".
//
// Algorithms: ES256 (most passkeys), EdDSA (Ed25519) and RS256 (some Windows Hello keys).
const (
	algES256 = -7
	algEdDSA = -8
	algRS256 = -257
)

var errPasskey = errors.New("the passkey's answer doesn't check out")

// authData is the authenticator's data, as signed (WebAuthn §6.1).
type authData struct {
	rpIDHash []byte
	flags    byte
	count    uint32
	credID   []byte // only when registering
	coseKey  []byte // the public key, as CBOR; only when registering
}

const (
	flagUserPresent  = 0x01
	flagUserVerified = 0x04
	flagCredential   = 0x40 // attested credential data follows
)

func parseAuthData(b []byte) (authData, error) {
	if len(b) < 37 {
		return authData{}, fmt.Errorf("%w: authenticator data too short", errPasskey)
	}
	a := authData{rpIDHash: b[:32], flags: b[32], count: binary.BigEndian.Uint32(b[33:37])}
	if a.flags&flagCredential == 0 {
		return a, nil
	}
	rest := b[37:]
	if len(rest) < 18 {
		return authData{}, fmt.Errorf("%w: credential data too short", errPasskey)
	}
	n := int(binary.BigEndian.Uint16(rest[16:18])) // after the 16-byte AAGUID
	rest = rest[18:]
	if n == 0 || n > 1023 || len(rest) < n {
		return authData{}, fmt.Errorf("%w: credential ID", errPasskey)
	}
	a.credID, rest = rest[:n], rest[n:]
	_, after, err := cborDecode(rest)
	if err != nil {
		return authData{}, fmt.Errorf("%w: public key: %v", errPasskey, err)
	}
	a.coseKey = rest[:len(rest)-len(after)]
	return a, nil
}

// coseKey turns a registered public key (COSE, RFC 9052) into a Go key, with its algorithm.
func coseKey(b []byte) (crypto.PublicKey, int, error) {
	v, _, err := cborDecode(b)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: public key: %v", errPasskey, err)
	}
	m, ok := v.(map[any]any)
	if !ok {
		return nil, 0, fmt.Errorf("%w: public key isn't a map", errPasskey)
	}
	num := func(k int64) int64 { n, _ := m[k].(int64); return n }
	byts := func(k int64) []byte { b, _ := m[k].([]byte); return b }
	alg := int(num(3))
	switch kty := num(1); {
	case kty == 2 && alg == algES256 && num(-1) == 1: // EC2, P-256
		x, y := byts(-2), byts(-3)
		if len(x) != 32 || len(y) != 32 {
			return nil, 0, fmt.Errorf("%w: EC point", errPasskey)
		}
		pk, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...)) // checks it's on the curve
		if err != nil {
			return nil, 0, fmt.Errorf("%w: EC point: %v", errPasskey, err)
		}
		return pk, alg, nil
	case kty == 1 && alg == algEdDSA && num(-1) == 6: // OKP, Ed25519
		x := byts(-2)
		if len(x) != ed25519.PublicKeySize {
			return nil, 0, fmt.Errorf("%w: Ed25519 key", errPasskey)
		}
		return ed25519.PublicKey(x), alg, nil
	case kty == 3 && alg == algRS256: // RSA
		n, e := byts(-1), byts(-2)
		if len(n) < 256 || len(e) == 0 || len(e) > 4 {
			return nil, 0, fmt.Errorf("%w: RSA key", errPasskey)
		}
		ei := 0
		for _, c := range e {
			ei = ei<<8 | int(c)
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ei}, alg, nil
	}
	return nil, 0, fmt.Errorf("%w: a kind of key nogt doesn't support (kty %d, alg %d)", errPasskey, num(1), alg)
}

// verifySig checks a passkey's signature over authenticator data and the client data's hash.
func verifySig(key crypto.PublicKey, alg int, authenticatorData, clientDataJSON, sig []byte) error {
	cd := sha256.Sum256(clientDataJSON)
	msg := append(append([]byte(nil), authenticatorData...), cd[:]...)
	digest := sha256.Sum256(msg)
	ok := false
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		ok = alg == algES256 && ecdsa.VerifyASN1(k, digest[:], sig)
	case ed25519.PublicKey:
		ok = alg == algEdDSA && ed25519.Verify(k, msg, sig)
	case *rsa.PublicKey:
		ok = alg == algRS256 && rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sig) == nil
	}
	if !ok {
		return fmt.Errorf("%w: signature", errPasskey)
	}
	return nil
}

// checkClientData: the browser's own record of the request (clientDataJSON) is for this
// operation, this challenge and this page's origin.
func checkClientData(clientDataJSON []byte, typ, challenge, origin string) error {
	var cd struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if err := json.Unmarshal(clientDataJSON, &cd); err != nil {
		return fmt.Errorf("%w: client data", errPasskey)
	}
	switch {
	case cd.Type != typ:
		return fmt.Errorf("%w: it's for %q, not %q", errPasskey, cd.Type, typ)
	case cd.Challenge != challenge:
		return fmt.Errorf("%w: not this request's challenge", errPasskey)
	case cd.Origin != origin:
		return fmt.Errorf("%w: from %q, not this hub's page (%s)", errPasskey, cd.Origin, origin)
	case cd.CrossOrigin:
		return fmt.Errorf("%w: made inside another site's page", errPasskey)
	}
	return nil
}

// checkAuthData: the authenticator data is for this hub (its name, the RP ID) and the user was
// there (user present). User verification (Face ID, a PIN) is what browsers ask for, but isn't
// required: a security key without a PIN still proves possession.
func checkAuthData(a authData, rpID string) error {
	want := sha256.Sum256([]byte(rpID))
	if !bytes.Equal(a.rpIDHash, want[:]) {
		return fmt.Errorf("%w: made for another site", errPasskey)
	}
	if a.flags&flagUserPresent == 0 {
		return fmt.Errorf("%w: no one was there to approve it", errPasskey)
	}
	return nil
}

var b64url = base64.RawURLEncoding

// unb64 decodes base64url, with or without padding (browsers and libraries differ).
func unb64(s string) ([]byte, error) { return b64url.DecodeString(strings.TrimRight(s, "=")) }
