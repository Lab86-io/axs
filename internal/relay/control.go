package relay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/quic"
	"github.com/Lab86-io/access/internal/wire"
)

// ErrOffline says that the relay works, but the machine is not connected to it.
var ErrOffline = errors.New("the relay says that this machine is not connected to it")

func clientTLS(id *ident.Identity, relay string, cache tls.ClientSessionCache) *tls.Config {
	c := ident.ClientTLS(id, relay, cache)
	c.NextProtos = []string{ALPN}
	return c
}

// stranger makes a key for one connection, because a relay need not know which
// client it serves.
func stranger() (*ident.Identity, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return ident.New(priv)
}

// resolve returns the relay's addresses, IPv4 first.
func resolve(ctx context.Context, at string) ([]netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(at)
	if err != nil {
		return nil, err
	}
	p, err := net.DefaultResolver.LookupPort(ctx, "udp", port)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var four, six []netip.AddrPort
	for _, ip := range ips {
		if ip = ip.Unmap(); ip.Is4() {
			four = append(four, netip.AddrPortFrom(ip, uint16(p)))
		} else {
			six = append(six, netip.AddrPortFrom(ip, uint16(p)))
		}
	}
	return append(four, six...), nil
}

// reach connects to a relay over UDP from the socket's own port, so that the
// relay sees the address that a peer could use too.
func reach(ctx context.Context, s *Socket, tr *quic.Transport, relay ident.Address, t *tls.Config) (*leg, error) {
	as, err := resolve(ctx, relay.Addr)
	if err != nil {
		return nil, err
	}
	first := fmt.Errorf("%s has no address", relay.Addr)
	for i, a := range as {
		s.trust(a)
		dctx, cancel := ctx, context.CancelFunc(func() {})
		if i < len(as)-1 {
			dctx, cancel = context.WithTimeout(ctx, 2*time.Second)
		}
		c, err := tr.DialEarly(dctx, net.UDPAddrFromAddrPort(a), t, quicConfig(false))
		cancel()
		if err == nil {
			return &leg{conn: link.Dialed(c, nil), udp: a}, nil
		}
		if i == 0 {
			first = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, first
}

// reachTCP does the same where UDP is blocked. What the relay passes on then
// arrives on that connection.
func reachTCP(ctx context.Context, s *Socket, relay ident.Address, t *tls.Config) (*leg, error) {
	c, err := link.DialTCP(ctx, relay.Addr, nil, t)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			d, err := c.ReceiveDatagram(c.Context())
			if err != nil {
				return
			}
			if b := packets.Get().(*[maxPacket]byte); len(d) <= maxPacket {
				s.take(b, copy(b[:], d), netip.AddrPort{}, true)
			} else {
				packets.Put(b)
			}
		}
	}()
	return &leg{conn: c}, nil
}

func send(ctx context.Context, c link.Conn, op string, params any) (link.Stream, error) {
	st, err := c.Open(ctx)
	if err != nil {
		return nil, err
	}
	b, err := wire.Marshal(params)
	if err != nil {
		return nil, err
	}
	return st, wire.WriteJSON(st, wire.FRequest, wire.Request{V: wire.Version, Op: op, TS: time.Now().UnixMilli(), Params: b})
}

func event(st link.Stream, v any) (string, error) {
	typ, b, err := wire.ReadFrame(st, maxMessage)
	if err != nil {
		return "", err
	}
	var ev wire.Event
	if typ != wire.FEvent || json.Unmarshal(b, &ev) != nil {
		return "", errors.New("the relay sent something unexpected")
	}
	if ev.Error != nil {
		switch ev.Error.Code {
		case "offline":
			return "", ErrOffline
		case "starting":
			return "", errors.New(ev.Error.Message) // worth another try, unlike the others
		}
		return "", ev.Error
	}
	if v != nil && len(ev.Result) > 0 {
		if err := json.Unmarshal(ev.Result, v); err != nil {
			return "", err
		}
	}
	return ev.Type, nil
}

const tcpAfter = 800 * time.Millisecond // silence on UDP before TCP is tried too

// ask sends one request to a relay, over whatever gets through.
func ask(ctx context.Context, relay ident.Address, id *ident.Identity, op string, params, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if id == nil {
		var err error
		if id, err = stranger(); err != nil {
			return err
		}
	}
	type answer struct {
		raw json.RawMessage
		err error
		own bool // the relay itself said so
	}
	one := func(tcp bool) (a answer) {
		s, err := newSocket(false)
		if err != nil {
			return answer{err: err}
		}
		defer s.Close()
		var l *leg
		if tcp {
			l, err = reachTCP(ctx, s, relay, clientTLS(id, relay.Key, nil))
		} else {
			tr := &quic.Transport{Conn: s}
			defer tr.Close()
			l, err = reach(ctx, s, tr, relay, clientTLS(id, relay.Key, nil))
		}
		if err != nil {
			return answer{err: err}
		}
		defer l.conn.CloseWithError(0, "")
		defer context.AfterFunc(ctx, func() { l.conn.CloseWithError(0, "") })()
		st, err := send(ctx, l.conn, op, params)
		if err != nil {
			return answer{err: err}
		}
		_, err = event(st, &a.raw)
		var we *wire.Error
		a.err, a.own = err, err == nil || errors.As(err, &we) || errors.Is(err, ErrOffline)
		return a
	}
	got := make(chan answer, 2)
	go func() { got <- one(false) }()
	left, hedge := 1, time.After(tcpAfter)
	tcp := func() { hedge = nil; left++; go func() { got <- one(true) }() }
	var first error
	for {
		select {
		case <-hedge:
			tcp()
		case a := <-got:
			left--
			if a.own {
				if a.err == nil && out != nil {
					return json.Unmarshal(a.raw, out)
				}
				return a.err
			}
			if first == nil {
				first = a.err
			}
			if hedge != nil {
				tcp()
			} else if left == 0 {
				return fmt.Errorf("the relay at %s does not answer: %w", relay.Addr, first)
			}
		}
	}
}

// Find asks which host shows a code with this plate. The answer proves nothing.
// The code does that.
func Find(ctx context.Context, relay ident.Address, plate string) (key string, err error) {
	var k keyMsg
	if err = ask(ctx, relay, nil, "relay.find", plateMsg{plate}, &k); err == nil {
		_, err = ident.Parse(k.Key)
	}
	return k.Key, err
}

// Plate gets a plate for a host that is connected to the relay.
func Plate(ctx context.Context, relay ident.Address, host *ident.Identity) (string, error) {
	var p plateMsg
	err := ask(ctx, relay, host, "relay.plate", struct{}{}, &p)
	if err == nil && len(p.Plate) != ident.PlateLen {
		err = errors.New("the relay sent a strange plate")
	}
	return p.Plate, err
}

// Online asks whether a host is connected to the relay.
func Online(ctx context.Context, relay ident.Address, host *ident.Identity) (bool, error) {
	var s statusMsg
	err := ask(ctx, relay, host, "relay.status", struct{}{}, &s)
	return s.Online, err
}
