package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/quic"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

// address returns the bare IP of a network address, or the zero value.
func address(a net.Addr) netip.Addr {
	p, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}
	}
	return p.Addr().Unmap().WithZone("")
}

// tailnet returns the devices, asking Tailscale at most every few seconds.
func (s *Server) tailnet() *tailnet.Net {
	s.netMu.Lock()
	defer s.netMu.Unlock()
	if time.Since(s.netAt) > 5*time.Second {
		n, err := s.Devices(context.Background())
		if err != nil {
			s.logf("tailnet: %v", err)
		}
		s.net, s.netAt = n, time.Now()
	}
	return s.net
}

// welcome finds the rule under which the device at an address may enrol a key.
// The device must belong to the owner of this machine. This machine itself does
// not count, because its other users have the same address.
func (s *Server) welcome(f *AuthFile, key string, from netip.Addr, now time.Time) (*tailnet.Device, *AuthEntry) {
	rules := false
	for _, e := range f.Keys {
		rules = rules || IsRule(e.Key)
	}
	if !rules || !from.IsValid() || f.blocked(key, from) {
		return nil, nil
	}
	n := s.tailnet()
	if n == nil {
		return nil, nil
	}
	d := n.At(from)
	if d == nil || d.Self || !d.Mine {
		return nil, nil
	}
	if r := f.find(Tailnet+":"+d.Name, now); r != nil {
		return d, r
	}
	return d, f.find(Tailnet, now)
}

// join enrols the key of a device that a tailnet rule lets in.
//
// The address alone is not enough. Containers and networks behind a device
// reach us from its address too. So we call back: only a program on the device
// itself can be reached there, and it must hold the same key.
func (s *Server) join(c *conn, peer string, req *wire.Request) *wire.Error {
	select { // early data does not prove that the client is at its address
	case <-c.HandshakeComplete():
	case <-c.Context().Done():
		return wire.Refuse("join_failed", "the connection ended")
	}
	var p wire.JoinParams
	if err := ident.StrictJSON(req.Params, &p); err != nil || p.Port == 0 {
		return wire.Refuse("bad_request", "join needs a port")
	}
	f, err := LoadAuth(s.authPath())
	if err != nil {
		return wire.Refuse("unauthorized", "authorization file is unreadable on the server")
	}
	d, rule := s.welcome(f, peer, c.from, time.Now())
	if rule == nil {
		return wire.Refuse("unauthorized", "key %s is not authorized on this host", peer)
	}
	ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
	defer cancel()
	call := tls.Dialer{Config: ident.ClientTLS(s.id, peer, nil)}
	nc, err := call.DialContext(ctx, "tcp", netip.AddrPortFrom(c.from, p.Port).String())
	if err != nil {
		var km *ident.KeyMismatch
		if errors.As(err, &km) {
			return wire.Refuse("unauthorized", "a different key answered at %s", c.from)
		}
		return wire.Refuse("join_failed", "%s could not be called back to check that the request came from it; a firewall there may block access", d.Name)
	}
	nc.Close()
	err = EditAuth(s.authPath(), func(f *AuthFile) error {
		if _, r := s.welcome(f, peer, c.from, time.Now()); r == nil {
			return errors.New("no longer allowed")
		}
		keep := f.Keys[:0]
		for _, e := range f.Keys {
			if e.Key != peer {
				keep = append(keep, e)
			}
		}
		f.Keys = append(keep, AuthEntry{Key: peer, Name: d.Name, Rule: rule.Key, From: d.Addrs})
		return nil
	})
	if err != nil {
		s.logf("join: %v", err)
		return wire.Refuse("join_failed", "the host could not save the key")
	}
	return nil
}

// answerWho tells machines on the same private network that a server is here.
func (s *Server) answerWho(ctx context.Context, tr *quic.Transport) {
	name, _ := os.Hostname()
	h := link.Here{Name: ident.ShortName(name), Key: s.Key(), Software: wire.Software}
	b := make([]byte, 2048)
	for {
		n, from, err := tr.ReadNonQUICPacket(ctx, b)
		if err != nil {
			return
		}
		if a := address(from); !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !tailnet.Contains(a) {
			continue
		}
		p := s.pairing()
		h.Pairing = p != nil && p.By == ""
		if r := link.AnswerWho(b[:n], h); r != nil {
			tr.WriteTo(r, from)
		}
	}
}
