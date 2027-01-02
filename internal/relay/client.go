package relay

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/netip"
	"sync"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/quic"
	"github.com/Lab86-io/access/internal/wire"
)

// conn is an Access connection that started out through a relay.
type conn struct {
	link.Conn
	s *Socket
	e *end
}

// Route says which way a connection takes now: Relayed, Direct, or "" if no
// relay has anything to do with it.
func Route(c link.Conn) string {
	if c, ok := c.(*conn); ok {
		return c.s.path(c.e)
	}
	return ""
}

func (m meetMsg) parse() (ch, id uint64, ok bool) {
	ch, ok = parseChannel(m.Channel)
	b, err := hex.DecodeString(m.Pair)
	if !ok || err != nil || len(b) != 8 || len(m.Secret) != 32 || !m.Addr.IsValid() {
		return 0, 0, false
	}
	return ch, binary.BigEndian.Uint64(b), true
}

// Dial connects to a host through a relay. t belongs to the connection with the
// host, and cache keeps tickets for the relay. With both at hand the request
// goes out at once, and it is answered after a single round trip.
func Dial(ctx context.Context, relay ident.Address, host string, t *tls.Config, cache tls.ClientSessionCache, tcp bool) (link.Conn, error) {
	id, err := stranger()
	if err != nil {
		return nil, err
	}
	s, err := newSocket(false)
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{Conn: s}
	var l *leg
	if tcp {
		l, err = reachTCP(ctx, s, relay, clientTLS(id, relay.Key, nil))
	} else {
		l, err = reach(ctx, s, tr, relay, clientTLS(id, relay.Key, cache))
	}
	closeAll := sync.OnceFunc(func() {
		if l != nil {
			l.conn.CloseWithError(0, "")
		}
		go func() { tr.Close(); s.Close() }()
	})
	if err != nil {
		closeAll()
		return nil, err
	}
	s.leg.Store(l)
	go l.keep()

	var b [8]byte
	rand.Read(b[:])
	ch := binary.BigEndian.Uint64(b[:]) | 1
	e := s.end(ch, true)
	p := channelMsg{Key: host, Channel: channelName(ch)}
	st, err := send(ctx, l.conn, "relay.connect", p)
	if err != nil {
		if !l.conn.Rejected(ctx, err) {
			closeAll()
			return nil, err
		}
		st = nil
	}
	dctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var mu sync.Mutex
	var inner link.Conn
	over := func(err error) { // the relay is of no more use
		cancel(err)
		mu.Lock()
		defer mu.Unlock()
		if inner != nil && s.path(e) != Direct {
			inner.CloseWithError(0, err.Error())
		}
	}
	e.lost = func() { over(errors.New("the way to the machine is lost")) }
	go func() {
		for again := true; ; {
			var m meetMsg
			if st == nil {
				again, err := send(l.conn.Context(), l.conn, "relay.connect", p)
				if err != nil {
					over(err)
					return
				}
				st = again
			}
			typ, err := event(st, &m)
			if err != nil {
				// A relay that restarted does not know our ticket.
				if again && l.conn.Rejected(l.conn.Context(), err) {
					again, st = false, nil
					continue
				}
				if we := (*wire.Error)(nil); errors.As(err, &we) && we.Code == "too_many" {
					err = errors.New("the relay says: " + we.Message) // worth another try
				}
				over(err)
				return
			}
			if got, id, ok := m.parse(); typ == "meet" && ok && got == ch {
				s.meet(e, id, m.Secret, []netip.AddrPort{m.Addr})
			}
		}
	}()
	c, err := tr.DialEarly(dctx, e.addr, t, link.QUICConfig(false))
	if err != nil {
		closeAll()
		if cause := context.Cause(dctx); cause != nil && ctx.Err() == nil {
			err = cause
		}
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	if err := context.Cause(dctx); err != nil && s.path(e) != Direct { // over came too early to close it
		c.CloseWithError(0, "")
		s.forget(e)
		closeAll()
		return nil, err
	}
	inner = &conn{link.Dialed(c, closeAll), s, e}
	go func() { <-c.Context().Done(); s.forget(e); closeAll() }()
	return inner, nil
}
