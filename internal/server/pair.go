package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/wire"
)

const (
	PairFor   = 10 * time.Minute
	pairTries = 5
)

// Pairing is an open code. The command line writes it to a file, and the server
// notes there who used it.
type Pairing struct {
	Code    string    `json:"code"`
	Expires int64     `json:"expires"` // unix seconds
	Entry   AuthEntry `json:"entry"`   // what the new key may do; its name wins over the client's
	By      string    `json:"by,omitempty"`
	Name    string    `json:"name,omitempty"`
	Failed  bool      `json:"failed,omitempty"` // too many wrong tries
	Before  string    `json:"before,omitempty"` // the relay to go back to if nobody uses the code
}

// pairGuard makes strangers wait in line, since checking a code takes memory.
type pairGuard struct {
	mu    sync.Mutex
	code  string
	tries int
}

func PairPath(state string) string { return filepath.Join(state, "pairing.json") }

// ReadPairing returns the code that was opened last, or nil once it expired.
func ReadPairing(state string) *Pairing {
	if p := LastPairing(state); p != nil && time.Now().Unix() < p.Expires {
		return p
	}
	return nil
}

// LastPairing returns it even then.
func LastPairing(state string) *Pairing {
	b, err := os.ReadFile(PairPath(state))
	if err != nil {
		return nil
	}
	var p Pairing
	if ident.StrictJSON(b, &p) != nil || p.Code == "" {
		return nil
	}
	return &p
}

// ClosePairing takes back a code that nobody used, and the relay that was turned
// on for it.
func ClosePairing(state string) {
	if p := LastPairing(state); p != nil && p.By == "" && p.Before != "" {
		ResetRelay(state, p.Before)
	}
	os.Remove(PairPath(state))
}

// cleanUp does that when axs pair should have and did not, because it was killed.
func cleanUp(state string) {
	if p := LastPairing(state); p != nil && time.Now().Unix() > p.Expires+1 {
		ClosePairing(state)
	}
}

func (p *Pairing) Write(state string) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	tmp := PairPath(state) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return rename(tmp, PairPath(state))
}

func (s *Server) pairing() *Pairing {
	if p := ReadPairing(s.state); p != nil && !p.Failed {
		return p
	}
	return nil
}

// pair trades keys with a client that knows the open code.
func (s *Server) pair(c *conn, peer string, req *wire.Request) (*wire.Pair, *wire.Error) {
	if e := wellFormed(req); e != nil {
		return nil, e
	}
	var q wire.Pair
	if err := ident.StrictJSON(req.Params, &q); err != nil {
		return nil, wire.Refuse("bad_request", "params: %v", err)
	}
	select { // the code is checked against this one connection
	case <-c.HandshakeComplete():
	case <-c.Context().Done():
		return nil, wire.Refuse("pair_failed", "the connection ended")
	}
	s.pairs.mu.Lock()
	defer s.pairs.mu.Unlock()
	p := s.pairing()
	if p == nil || p.By != "" && p.By != peer {
		return nil, wire.Refuse("not_pairing", "no code is open on this machine; run axs pair there to get one")
	}
	if s.pairs.code != p.Code {
		s.pairs.code, s.pairs.tries = p.Code, 0
	}
	k, err := ident.NewPairing(p.Code, c.TLS(), s.id.Pub, peer)
	if err != nil {
		return nil, wire.Refuse("pair_failed", "%v", err)
	}
	if !k.Check("client", q.Proof) {
		if s.pairs.tries++; s.pairs.tries >= pairTries {
			p.Failed = true
			if err := p.Write(s.state); err != nil {
				os.Remove(PairPath(s.state)) // a code that cannot be closed must not stay
			}
		}
		return nil, wire.Refuse("pair_failed", "that is not the code this machine shows")
	}
	if p.By == "" {
		e := p.Entry
		if e.Key = peer; e.Name == "" {
			e.Name = ident.ShortName(q.Name)
		}
		p.By, p.Name = peer, e.Name
		// Used up first: if the key cannot be saved, a new code is needed.
		if err := p.Write(s.state); err != nil {
			s.logf("pair: %v", err)
			return nil, wire.Refuse("internal", "the host could not use up the code")
		}
		err := EditAuth(s.authPath(), func(f *AuthFile) error {
			f.Keys = append(slices.DeleteFunc(f.Keys, func(x AuthEntry) bool { return x.Key == peer }), e)
			return nil
		})
		if err != nil {
			s.logf("pair: %v", err)
			return nil, wire.Refuse("internal", "the host could not save the key")
		}
	}
	name, _ := os.Hostname()
	return &wire.Pair{Proof: k.Proof("host"), Name: ident.ShortName(name), Reach: s.reach()}, nil
}
