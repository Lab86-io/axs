package ident

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"strings"

	"golang.org/x/crypto/argon2"
)

// A pairing code lets two machines that share nothing learn each other's keys.
// It has 40 bits. That is little for a secret, so guessing one is made slow, and
// a guess is only good for the connection it was made for.
const (
	codeLetters = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ" // 32, without the ones that look alike
	codeLen     = 8

	// A plate is what a relay calls a machine that waits for a code. It follows
	// the code. Whoever guesses one could only make the code useless, but even
	// that should be hard.
	PlateLen = 4
)

func letters(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = codeLetters[b[i]%32]
	}
	return string(b)
}

// NewCode returns a fresh code, written for people as XXXX-XXXX.
func NewCode() string { s := letters(codeLen); return s[:4] + "-" + s[4:] }

func NewPlate() string { return letters(PlateLen) }

// ParseCode reads a code as people type it. It returns "" if s is not one. If
// the code is good beyond the local network, a plate comes after it.
func ParseCode(s string) (code, plate string) {
	s = strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.ToUpper(s))
	if strings.Trim(s, codeLetters) != "" || len(s) != codeLen && len(s) != codeLen+PlateLen {
		return "", ""
	}
	return s[:codeLen], s[codeLen:]
}

// Pairing holds what one connection needs to prove that both ends know a code.
type Pairing struct {
	key          []byte
	host, client string
}

// NewPairing takes a parsed code and a connection whose handshake is complete.
// Someone in the middle has two connections, which give two different keys.
func NewPairing(code string, cs tls.ConnectionState, host, client string) (*Pairing, error) {
	if !cs.HandshakeComplete || code == "" {
		return nil, errors.New("not ready to pair")
	}
	salt, err := cs.ExportKeyingMaterial("EXPORTER-access-pair", nil, 32)
	if err != nil {
		return nil, err
	}
	return &Pairing{argon2.IDKey([]byte(code), salt, 3, 64<<10, 4, 32), host, client}, nil
}

// Proof returns what one side sends, where who is "host" or "client".
func (p *Pairing) Proof(who string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte("access pair " + who + "\n" + p.host + "\n" + p.client))
	return b64.EncodeToString(m.Sum(nil))
}

func (p *Pairing) Check(who, proof string) bool {
	return subtle.ConstantTimeCompare([]byte(p.Proof(who)), []byte(proof)) == 1
}

// PairTLS accepts any host key, because the client does not know it yet. The
// caller must not trust the connection before the host has proved the code.
func PairTLS(id *Identity) *tls.Config {
	c := ClientTLS(id, "", nil)
	c.VerifyConnection = func(cs tls.ConnectionState) error { _, err := PeerKey(cs); return err }
	return c
}

// ShortName makes a machine's name safe to show, store and type.
func ShortName(s string) string {
	s, _, _ = strings.Cut(s, ".")
	s = strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s), "-")
	if s = s[:min(len(s), 40)]; s == "" {
		return "machine"
	}
	return s
}
