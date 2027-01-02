package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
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

// Open makes p the open code of this machine, and notes which relay to go back
// to.
func (p *Pairing) Open(state string) error {
	return locked(PairPath(state), func() (err error) {
		if p.Before, err = relayBefore(state); err != nil {
			return err
		}
		if old := LastPairing(state); old != nil && old.By == "" && old.Before != "" {
			p.Before = old.Before // this code replaces one that was not closed
		}
		return p.write(state)
	})
}

// ClosePairing takes back a code that nobody used, and the relay that was turned
// on for it. It does nothing if another code has replaced this one.
func ClosePairing(state, code string) error {
	return locked(PairPath(state), func() error {
		p := LastPairing(state)
		if p == nil || p.Code != code {
			return nil
		}
		if p.By == "" && p.Before != "" {
			if err := resetRelay(state, p.Before); err != nil {
				p.Expires = 0 // the code is closed, and cleanUp tries again
				if p.write(state) != nil {
					os.Remove(PairPath(state))
				}
				return err
			}
		}
		return os.Remove(PairPath(state))
	})
}

// UndoRelay goes back to the relay from before a code, which stays open.
func UndoRelay(state, code string) error {
	return locked(PairPath(state), func() error {
		if p := LastPairing(state); p != nil && p.Code == code && p.Before != "" {
			return resetRelay(state, p.Before)
		}
		return nil
	})
}

// cleanUp closes a code when access pair should have and did not, because it was
// killed.
func cleanUp(state string) error {
	if p := LastPairing(state); p != nil && time.Now().Unix() > p.Expires+1 {
		return ClosePairing(state, p.Code)
	}
	return nil
}

func (p *Pairing) write(state string) error {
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

var errNotPairing = wire.Refuse("not_pairing", "no code is open on this machine; run access pair there to get one")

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
	if s.pairing() == nil {
		return nil, errNotPairing
	}
	var out *wire.Pair
	var refused *wire.Error
	err := locked(PairPath(s.state), func() error {
		out, refused = s.useCode(c, peer, q)
		return nil
	})
	if err != nil {
		s.logf("pair: %v", err)
		return nil, wire.Refuse("internal", "the host could not use up the code")
	}
	return out, refused
}

// useCode needs the lock on the file, so that nothing opens the code again.
func (s *Server) useCode(c *conn, peer string, q wire.Pair) (*wire.Pair, *wire.Error) {
	p := s.pairing()
	if p == nil || p.By != "" && p.By != peer {
		return nil, errNotPairing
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
			if err := p.write(s.state); err != nil {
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
		if err := p.write(s.state); err != nil {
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
