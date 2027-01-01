package relay

import (
	"context"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/quic"
)

// Host keeps a server reachable through a relay.
type Host struct {
	Relay ident.Address
	ID    *ident.Identity
	Reset *quic.StatelessResetKey
	Serve func(link.Conn)
	Logf  func(string, ...any)

	s     *Socket
	up    atomic.Bool
	meets chan struct{} // a few at once
}

const firstWait = 300 * time.Millisecond

// Run stays connected to the relay until ctx ends.
func (h *Host) Run(ctx context.Context) error {
	s, err := newSocket(true)
	if err != nil {
		return err
	}
	defer s.Close()
	h.s, h.meets = s, make(chan struct{}, 8)
	tr := &quic.Transport{Conn: s, StatelessResetKey: h.Reset, ConnContext: s.onePerChannel}
	defer tr.Close()
	ln, err := tr.ListenEarly(ident.ServerTLS(h.ID), link.QUICConfig(true))
	if err != nil {
		return err
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go h.Serve(link.QUIC(c, nil))
			go func() {
				<-c.Context().Done()
				time.Sleep(3 * time.Second) // what still comes gets the same answer
				if ch, ok := channelOf(c.RemoteAddr()); ok {
					s.forget(s.end(ch, false))
				}
			}()
		}
	}()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.sweep()
			case <-ctx.Done():
				return
			}
		}
	}()
	wait, quiet := firstWait, false
	for ctx.Err() == nil {
		began := time.Now()
		err := h.stay(ctx, tr)
		h.up.Store(false)
		if ctx.Err() != nil {
			break
		}
		if time.Since(began) > time.Minute {
			wait, quiet = firstWait, false
		}
		if !quiet {
			h.Logf("relay %s: %v; trying again until it works", h.Relay.Addr, err)
			quiet = true
		}
		select {
		case <-time.After(wait/2 + rand.N(wait)): // not all at once after a restart
		case <-ctx.Done():
		}
		wait = min(wait*2, 30*time.Second)
	}
	return nil
}

// stay registers with the relay and returns when the connection is over.
func (h *Host) stay(ctx context.Context, tr *quic.Transport) error {
	t := clientTLS(h.ID, h.Relay.Key, nil)
	dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	l, err := reach(dctx, h.s, tr, h.Relay, t)
	cancel()
	if err != nil {
		dctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		var e error
		l, e = reachTCP(dctx, h.s, h.Relay, t)
		if cancel(); e != nil {
			return err
		}
	}
	defer l.conn.CloseWithError(0, "")
	defer context.AfterFunc(ctx, func() { l.conn.CloseWithError(0, "") })()
	h.s.leg.Store(l)
	go l.keep()
	st, err := send(ctx, l.conn, "relay.host", struct{}{})
	if err != nil {
		return err
	}
	for {
		var m meetMsg
		typ, err := event(st, &m)
		if err != nil {
			return err
		}
		switch typ {
		case "result":
			h.up.Store(true)
		case "meet":
			if ch, id, ok := m.parse(); ok {
				if e := h.s.end(ch, false); e != nil {
					h.s.meet(e, id, m.Secret, []netip.AddrPort{m.Addr})
				}
			}
		case "end": // the client left the relay, but it may be here in another way
			if ch, ok := parseChannel(m.Channel); ok {
				if e := h.s.end(ch, false); e != nil && h.s.path(e) != Direct {
					h.s.forget(e)
				}
			}
		}
	}
}

// Meet tells the relay that a client may use this host. The relay then keeps the
// connection for as long as it lasts, and lets the client know where this host
// is, so that the two can look for a way past the relay.
func (h *Host) Meet(ctx context.Context, client net.Addr) {
	ch, ok := channelOf(client)
	l := h.s.leg.Load()
	if !ok || l == nil {
		return
	}
	if e := h.s.end(ch, false); e != nil {
		e.known.Store(true)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case h.meets <- struct{}{}:
		defer func() { <-h.meets }()
	case <-ctx.Done():
		return
	}
	if st, err := send(ctx, l.conn, "relay.meet", channelMsg{Channel: channelName(ch)}); err == nil {
		event(st, nil)
		st.Close()
		st.CancelRead()
	}
}

// Path says how a client that came through the relay is reached now.
func (h *Host) Path(client net.Addr) string {
	if ch, ok := channelOf(client); ok {
		if e := h.s.end(ch, false); e != nil {
			return h.s.path(e)
		}
	}
	return ""
}
