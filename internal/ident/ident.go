// Package ident handles Access keys, TLS certificates, addresses and grants.
package ident

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

const keyPrefix = "ed25519:"

var b64 = base64.RawURLEncoding

type Identity struct {
	Priv ed25519.PrivateKey
	Pub  string // "ed25519:<base64url>"
	Cert tls.Certificate
}

func Format(pub ed25519.PublicKey) string { return keyPrefix + b64.EncodeToString(pub) }

func Parse(s string) (ed25519.PublicKey, error) {
	raw, ok := strings.CutPrefix(s, keyPrefix)
	if !ok {
		return nil, fmt.Errorf("key must start with %q", keyPrefix)
	}
	b, err := b64.Strict().DecodeString(raw)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("malformed ed25519 key")
	}
	return b, nil
}

func New(priv ed25519.PrivateKey) (*Identity, error) {
	pub := priv.Public().(ed25519.PublicKey)
	// The certificate only carries the key. Validity and names mean nothing here;
	// trust comes from pinning.
	t := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "axs"},
		NotBefore:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2120, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, pub, priv)
	if err != nil {
		return nil, err
	}
	return &Identity{Priv: priv, Pub: Format(pub),
		Cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}}, nil
}

// LoadOrCreate reads a PKCS#8 PEM key, creating it with mode 0600 if missing.
func LoadOrCreate(path string) (*Identity, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return LoadOrCreate(path) // another process won the race
		} else if err != nil {
			return nil, err
		}
		err = pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		return New(priv)
	} else if err != nil {
		return nil, err
	}
	// Windows has no mode bits. There the profile folder's ACL protects the key.
	if st, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by other users; run chmod 600", path)
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, fmt.Errorf("%s: not a PEM file", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(p.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an Ed25519 key", path)
	}
	return New(priv)
}

// PeerKey extracts the key the peer proved possession of during the handshake.
func PeerKey(cs tls.ConnectionState) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return "", errors.New("peer sent no key")
	}
	pub, ok := cs.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("peer key is not Ed25519")
	}
	return Format(pub), nil
}

func ServerTLS(id *Identity) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{wire.ALPN},
		Certificates: []tls.Certificate{id.Cert},
		ClientAuth:   tls.RequireAnyClientCert, // authorization happens per request
	}
}

func ClientTLS(id *Identity, hostKey string, cache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{wire.ALPN},
		ServerName:         "axs",
		Certificates:       []tls.Certificate{id.Cert},
		ClientSessionCache: cache,
		// WebPKI verification is replaced by the pin below, not dropped.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			got, err := PeerKey(cs)
			if err != nil {
				return err
			}
			if got != hostKey {
				return &KeyMismatch{Want: hostKey, Got: got}
			}
			return nil
		},
	}
}

type KeyMismatch struct{ Want, Got string }

func (e *KeyMismatch) Error() string {
	return fmt.Sprintf("host key mismatch: pinned %s, server has %s", e.Want, e.Got)
}

// Address is access://<key>@host:port. The key is part of the address, so there is
// no trust-on-first-use step. Without host and port, only a relay knows the way.
type Address struct {
	Key  string `json:"key"`
	Addr string `json:"addr"`
}

func (a Address) String() string {
	return "access://" + strings.TrimPrefix(a.Key, keyPrefix) + "@" + a.Addr
}

func ParseAddress(s string) (Address, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "access" && u.Scheme != "axs") || u.User == nil || u.Hostname() == "" && u.Host != "" {
		return Address{}, errors.New("address must look like access://<host key>@host[:port]")
	}
	key := keyPrefix + u.User.Username()
	if _, err := Parse(key); err != nil {
		return Address{}, err
	}
	if u.Host == "" {
		return Address{Key: key}, nil
	}
	port := u.Port()
	if port == "" {
		port = strconv.Itoa(wire.DefaultPort)
	}
	return Address{Key: key, Addr: net.JoinHostPort(u.Hostname(), port)}, nil
}

// Grant lets a trusted key lend part of its access to another key for a while.
type Grant struct {
	V    int       `json:"v"`
	Iss  string    `json:"iss"`
	Sub  string    `json:"sub"`
	Aud  string    `json:"aud"` // host key this grant is valid on
	Exp  int64     `json:"exp"` // unix seconds
	Caps wire.Caps `json:"caps"`
}

const grantDomain = "axs-grant-v0\n"

func SignGrant(id *Identity, g Grant) (string, error) {
	g.Iss = id.Pub
	b, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(id.Priv, append([]byte(grantDomain), b...))
	return b64.EncodeToString(b) + "." + b64.EncodeToString(sig), nil
}

// VerifyGrant checks the signature, audience, subject and expiry. The caller
// must still check that Iss may delegate.
func VerifyGrant(tok, peer, host string, now time.Time) (*Grant, error) {
	p, s, ok := strings.Cut(tok, ".")
	if !ok {
		return nil, errors.New("malformed grant")
	}
	body, err1 := b64.DecodeString(p)
	sig, err2 := b64.DecodeString(s)
	if err1 != nil || err2 != nil {
		return nil, errors.New("malformed grant")
	}
	var g Grant
	if err := StrictJSON(body, &g); err != nil {
		return nil, fmt.Errorf("malformed grant: %w", err)
	}
	iss, err := Parse(g.Iss)
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(iss, append([]byte(grantDomain), body...), sig) {
		return nil, errors.New("bad grant signature")
	}
	switch {
	case g.V != 0:
		return nil, errors.New("unsupported grant version")
	case g.Sub != peer:
		return nil, errors.New("grant was issued to a different key")
	case g.Aud != host:
		return nil, errors.New("grant is for a different host")
	case now.Unix() >= g.Exp:
		return nil, errors.New("grant has expired")
	}
	return &g, nil
}

// StrictJSON rejects unknown fields, so a typo in a permission rule fails
// instead of silently widening access.
func StrictJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}
