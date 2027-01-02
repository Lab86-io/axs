package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/wire"
)

func newID(t *testing.T) *ident.Identity {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	id, err := ident.New(priv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// startRelay runs a relay on UDP and TCP, or on TCP alone.
func startRelay(t *testing.T, c Config, udp bool) (*Relay, ident.Address) {
	t.Helper()
	r := New(newID(t), c)
	tl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var pc *net.UDPConn
	if udp {
		for {
			if pc, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(tl.Addr().(*net.TCPAddr).AddrPort())); err == nil {
				break
			}
			tl.Close()
			if tl, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Serve(ctx, pc, tl) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if pc != nil {
			pc.Close()
		}
	})
	return r, ident.Address{Key: r.id.Pub, Addr: tl.Addr().String()}
}

// startHost runs a host that sends back what it gets. With meets, it offers
// every client a way past the relay.
func startHost(t *testing.T, relay ident.Address, meets bool) (*ident.Identity, *Host) {
	t.Helper()
	id := newID(t)
	h := &Host{Relay: relay, ID: id, Logf: t.Logf}
	h.Serve = func(c link.Conn) {
		for {
			st, err := c.Accept(c.Context())
			if err != nil {
				return
			}
			if meets {
				go h.Meet(c.Context(), c.RemoteAddr())
			}
			go func() { io.Copy(st, st); st.Close() }()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "the host to register", h.up.Load)
	return id, h
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("waited in vain for ", what)
}

func echo(ctx context.Context, c link.Conn, n int) error {
	st, err := c.Open(ctx)
	if err != nil {
		return err
	}
	b := make([]byte, n)
	rand.Read(b)
	go func() { st.Write(b); st.Close() }()
	st.SetReadDeadline(time.Now().Add(15 * time.Second))
	got, err := io.ReadAll(st)
	if err == nil && !bytes.Equal(got, b) {
		err = errors.New("the echo differs")
	}
	return err
}

// tickets is a cache for one server.
type tickets struct {
	mu sync.Mutex
	c  *tls.ClientSessionState
}

func (c *tickets) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.c, c.c != nil
}
func (c *tickets) Put(_ string, s *tls.ClientSessionState) { c.mu.Lock(); defer c.mu.Unlock(); c.c = s }

func TestThroughTheRelay(t *testing.T) {
	t.Parallel()
	for _, tcp := range []bool{false, true} {
		r, at := startRelay(t, Config{}, !tcp)
		host, _ := startHost(t, at, false)
		ctx := ctxT(t)
		c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, tcp)
		if err != nil {
			t.Fatal("tcp", tcp, err)
		}
		t0 := time.Now()
		if err := echo(ctx, c, 3<<20); err != nil {
			t.Error("tcp", tcp, err)
		}
		t.Logf("tcp %v: %v for 3 MB there and back", tcp, time.Since(t0))
		if Route(c) != Relayed || r.passed.Load() < 6<<20 {
			t.Errorf("tcp %v: route %s, %d bytes passed", tcp, Route(c), r.passed.Load())
		}
		c.CloseWithError(0, "")
		waitFor(t, "the channel to close", func() bool { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.channels) == 0 })
	}
}

func TestPastTheRelay(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, true)
	ctx := ctxT(t)
	c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a direct path", func() bool { return Route(c) == Direct })
	var peer *end
	h.s.mu.RLock()
	for _, e := range h.s.ends {
		peer = e
	}
	h.s.mu.RUnlock()
	waitFor(t, "a direct path back", func() bool { return h.s.path(peer) == Direct })
	before := r.passed.Load()
	if err := echo(ctx, c, 1<<20); err != nil {
		t.Fatal(err)
	}
	if n := r.passed.Load() - before; n > 20<<10 {
		t.Errorf("the relay still passed %d bytes", n)
	}
	// The way past the relay may break at any time.
	cut(c.(*conn).s)
	cut(h.s)
	if err := echo(ctx, c, 100<<10); err != nil {
		t.Error("after the direct path broke: ", err)
	}
	waitFor(t, "the relay to take over", func() bool { return Route(c) == Relayed })
	if err := echo(ctx, c, 100<<10); err != nil {
		t.Error(err)
	}
}

// cut makes a socket lose everything that does not come through the relay, by
// giving its pairs other names.
func cut(s *Socket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.pairs {
		delete(s.pairs, id)
		s.pairs[^id] = e
	}
}

// One side may hear of the other seconds late. The way is open to both then.
func TestMeetLate(t *testing.T) {
	t.Parallel()
	var s [2]*Socket
	var e [2]*end
	var at [2]netip.AddrPort
	for i := range s {
		var err error
		if s[i], err = newSocket(i == 0); err != nil {
			t.Fatal(err)
		}
		defer s[i].Close()
		e[i] = s[i].end(1, true)
		_, port, _ := net.SplitHostPort(s[i].LocalAddr().String())
		at[i] = netip.MustParseAddrPort("127.0.0.1:" + port)
	}
	secret := make([]byte, 32)
	s[0].meet(e[0], 7, secret, at[1:])
	time.Sleep(3500 * time.Millisecond)
	s[1].meet(e[1], 7, secret, at[:1])
	t0 := time.Now()
	waitFor(t, "both sides to go direct", func() bool { return s[0].path(e[0]) == Direct && s[1].path(e[1]) == Direct })
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
}

// A direct connection does not need the relay any more.
func TestDirectOutlivesTheRelay(t *testing.T) {
	t.Parallel()
	_, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, true)
	ctx := ctxT(t)
	c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a direct path", func() bool { return Route(c) == Direct })
	c.(*conn).s.leg.Load().conn.CloseWithError(0, "")
	h.s.leg.Load().conn.CloseWithError(0, "")
	time.Sleep(100 * time.Millisecond)
	if err := echo(ctx, c, 1<<20); err != nil {
		t.Error(err)
	}
	// Once that way breaks too, the connection must end, so that the client can
	// make a new one.
	cut(c.(*conn).s)
	select {
	case <-c.Context().Done():
	case <-time.After(12 * time.Second):
		t.Error("the connection hangs on without any way to the host")
	}
}

// The client may leave the relay before the host has noticed the direct way.
func TestLeftBeforeTheHostNoticed(t *testing.T) {
	t.Parallel()
	_, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, true)
	ctx := ctxT(t)
	c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	cc := c.(*conn)
	e := h.s.end(cc.e.ch, false)
	waitFor(t, "a direct path", func() bool { return Route(c) == Direct && h.s.path(e) == Direct })
	e.mu.Lock()
	e.at = netip.AddrPort{}
	e.mu.Unlock()
	cc.s.leg.Load().conn.CloseWithError(0, "")
	time.Sleep(100 * time.Millisecond)
	if err := echo(ctx, c, 1<<20); err != nil {
		t.Error(err)
	}
}

func TestFirstPacketCarriesTheRequest(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	host, _ := startHost(t, at, false)
	ctx := ctxT(t)
	id, outer, inner := newID(t), &tickets{}, &tickets{}
	for n := range 3 {
		c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(id, host.Pub, inner), outer, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := echo(ctx, c, 100); err != nil {
			t.Fatal(n, err)
		}
		// Whether early data was taken is known after the handshake. The one
		// with the relay can end after the echo, which goes past it.
		way := c.(*conn).s.leg.Load().conn
		for _, x := range []link.Conn{c, way} {
			select {
			case <-x.HandshakeComplete():
			case <-ctx.Done():
				t.Fatal(n, "a handshake did not end")
			}
		}
		if n > 0 && (!c.Early() || !way.Early()) {
			t.Errorf("connection %d: early data to the host %v, to the relay %v", n, c.Early(), way.Early())
		}
		time.Sleep(50 * time.Millisecond) // tickets arrive after the handshake
		c.CloseWithError(0, "")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.early) > 0 {
		t.Error("packets still wait for their channel")
	}
}

// The relay reads packets and requests side by side, so one may overtake the
// other over TCP too.
func TestEarlyPacketsOverTCP(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, false)
	host, _ := startHost(t, at, false)
	ctx := ctxT(t)
	s, err := newSocket(false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := reachTCP(ctx, s, at, clientTLS(newID(t), at.Key, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer l.conn.CloseWithError(0, "")
	p := append([]byte{toHost, 0, 0, 0, 0, 0, 0, 0, 9}, "hello"...)
	l.conn.SendDatagram(p)
	waitFor(t, "the relay to keep the packet", func() bool { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.early) == 1 })
	if _, err := send(ctx, l.conn, "relay.connect", channelMsg{Key: host.Pub, Channel: channelName(9)}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the packet to pass", func() bool { return r.passed.Load() == int64(len(p)) })
}

func TestPlates(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	host, _ := startHost(t, at, false)
	ctx := ctxT(t)
	p, err := Plate(ctx, at, host)
	if err != nil {
		t.Fatal(err)
	}
	if k, err := Find(ctx, at, p); err != nil || k != host.Pub {
		t.Error(k, err)
	}
	// A second request may be the same one on another way.
	if again, err := Plate(ctx, at, host); err != nil || again != p {
		t.Errorf("asked twice: %s, then %s, %v", p, again, err)
	}
	r.mu.Lock()
	x := r.plates[p]
	x.end = x.end.Add(-plateAgain)
	r.plates[p] = x
	r.mu.Unlock()
	if again, err := Plate(ctx, at, host); err != nil || again == p {
		t.Errorf("a later code got %s again, %v", again, err)
	}
	if _, err := Find(ctx, at, p); err == nil {
		t.Error("an old plate still works")
	}
	if on, err := Online(ctx, at, host); err != nil || !on {
		t.Error(on, err)
	}
	if on, err := Online(ctx, at, newID(t)); err != nil || on {
		t.Error(on, err)
	}
	if _, err := Plate(ctx, at, newID(t)); !errors.Is(err, ErrOffline) {
		t.Error("a machine that is not connected got a plate:", err)
	}
	// Trying them all must take long.
	var refused atomic.Bool
	for range 40 {
		if _, err := Find(ctx, at, "ZZZZ"); err != nil && err.Error()[:8] == "too_many" {
			refused.Store(true)
			break
		}
	}
	if !refused.Load() {
		t.Error("nothing slows down guessing")
	}
}

// A host may register again on the connection that it has.
func TestRegisterAgain(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	id := newID(t)
	_, l := rawEnd(t, at, id, false)
	register := func() link.Stream {
		t.Helper()
		st, err := send(ctxT(t), l.conn, "relay.host", struct{}{})
		if err != nil {
			t.Fatal(err)
		}
		if typ, err := event(st, nil); err != nil || typ != "result" {
			t.Fatal(typ, err)
		}
		return st
	}
	first := register()
	second := register()
	first.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := first.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Error("the first registration should end:", err)
	}
	second.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := second.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the second registration ended:", err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.homes[id.Pub] == nil || l.conn.Context().Err() != nil {
		t.Error("the machine is gone")
	}
}

// A machine that does not read must not hold up the relay for the others.
func TestRegisterDoesNotWait(t *testing.T) {
	r, s, from := New(newID(t), Config{}), &station{}, netip.MustParsePrefix("192.0.2.1/32")
	ended, read := make(chan struct{}), make(chan struct{})
	r.register("host", from, s, nil, func() { <-read; close(ended) })
	done := make(chan struct{})
	go func() { defer close(done); r.register("host", from, s, nil, nil) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the relay waits for the machine")
	}
	close(read)
	<-ended
}

// Clients that wait to be let in must not get past the limit together.
func TestNoMoreThanTheLimit(t *testing.T) {
	r := New(newID(t), Config{})
	h := &home{key: "host", open: maxChannels, strangers: map[*channel]bool{}}
	ended := false
	c := &channel{home: h, client: &station{}, end: func() { ended = true }}
	h.strangers[c] = true
	r.channels[1] = c
	r.meet(1, "host")
	if c.known || h.open != maxChannels || !ended {
		t.Errorf("known %v, open %d, ended %v", c.known, h.open, ended)
	}
}

func TestRelayRefuses(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, false)
	ctx := ctxT(t)
	if _, err := Dial(ctx, at, newID(t).Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false); !errors.Is(err, ErrOffline) {
		t.Error("an unknown machine:", err)
	}
	// Another relay, or someone who took over its address.
	wrong := at
	wrong.Key = newID(t).Pub
	var km *ident.KeyMismatch
	if _, err := Dial(ctx, wrong, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false); !errors.As(err, &km) {
		t.Error("a relay with another key:", err)
	}
	c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	// The client cannot ask where the host is. Only the host can.
	cc := c.(*conn)
	st, err := send(ctx, cc.s.leg.Load().conn, "relay.meet", channelMsg{Channel: channelName(cc.e.ch)})
	if err != nil {
		t.Fatal(err)
	}
	event(st, nil)
	if r.directs.Load() != 0 {
		t.Error("a client learned where the host is")
	}
	for _, op := range []string{"relay.host", "relay.status", "relay.plate"} {
		st, err := send(ctx, cc.s.leg.Load().conn, op, map[string]bool{"unexpected": true})
		if err != nil {
			t.Fatal(err)
		}
		var we *wire.Error
		if _, err := event(st, nil); !errors.As(err, &we) || we.Code != "bad_request" {
			t.Errorf("%s with an unknown parameter: %v", op, err)
		}
	}
	// A stranger who knows the channel's number cannot use it.
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the last confirmations
	u, err := net.Dial("udp", at.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	before := r.passed.Load()
	b := make([]byte, 100)
	b[0] = toHost
	copy(b[1:], virtual(cc.e.ch).IP[8:])
	u.Write(b)
	b[0] = toClient
	u.Write(b)
	time.Sleep(100 * time.Millisecond)
	if n := r.passed.Load() - before; n > 0 {
		t.Errorf("%d bytes of a stranger were passed on", n)
	}
	// Nor can one reach the host's own port past the relay.
	v, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", portOf(h.s.LocalAddr())))
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	b[0] = 0xc0
	v.Write(append(b, make([]byte, 1200)...))
	v.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := v.Read(make([]byte, 1500)); err == nil {
		t.Errorf("the host answered a stranger with %d bytes", n)
	}
}

func portOf(a net.Addr) string { _, p, _ := net.SplitHostPort(a.String()); return p }

// The host must come back by itself, and clients must not hang meanwhile.
func TestRelayRestarts(t *testing.T) {
	t.Parallel()
	id := newID(t)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	at := ident.Address{Key: id.Pub, Addr: pc.LocalAddr().String()}
	run := func(pc *net.UDPConn) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); New(id, Config{}).Serve(ctx, pc, nil) }()
		return func() { cancel(); <-done; pc.Close() }
	}
	stop := run(pc)
	host, h := startHost(t, at, false)
	ctx := ctxT(t)
	tick := &tickets{}
	dial := func() (link.Conn, error) {
		return Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), tick, false)
	}
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	stop()
	select {
	case <-c.Context().Done():
	case <-time.After(5 * time.Second):
		t.Error("the connection hangs after the relay stopped")
	}
	waitFor(t, "the host to notice", func() bool { return !h.up.Load() })
	if pc, err = net.ListenUDP("udp", pc.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(run(pc))
	waitFor(t, "the host to come back", h.up.Load)
	// The ticket is from before the restart.
	if c, err = dial(); err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if err := echo(ctx, c, 10); err != nil {
		t.Error(err)
	}
}

// A relay that crashes says goodbye to nobody.
func TestRelayCrashes(t *testing.T) {
	t.Parallel()
	id := newID(t)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	at := ident.Address{Key: id.Pub, Addr: pc.LocalAddr().String()}
	var now atomic.Pointer[Relay]
	run := func(pc *net.UDPConn) (crash func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		now.Store(New(id, Config{Grace: Grace}))
		go func() { defer close(done); now.Load().Serve(ctx, pc, nil) }()
		return func() { pc.Close(); cancel(); <-done }
	}
	crash := run(pc)
	busy, _ := startHost(t, at, false)
	quiet, _ := startHost(t, at, false)
	ctx := ctxT(t)
	dial := func() (link.Conn, error) {
		return Dial(ctx, at, busy.Pub, ident.ClientTLS(newID(t), busy.Pub, nil), nil, false)
	}
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(ctx, c, 10); err != nil {
		t.Fatal(err)
	}
	crash()
	if pc, err = net.ListenUDP("udp", pc.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(run(pc))
	if _, err := dial(); err == nil || errors.Is(err, ErrOffline) {
		t.Errorf("before the host is back: %v", err) // it must not count as switched off
	}
	t0 := time.Now()
	go echo(ctx, c, 10)
	select {
	case <-c.Context().Done():
	case <-time.After(5 * time.Second):
		t.Error("the connection hangs after the relay crashed")
	}
	t.Logf("the client noticed after %v", time.Since(t0))
	waitFor(t, "both hosts to come back", func() bool {
		r := now.Load()
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.homes[busy.Pub] != nil && r.homes[quiet.Pub] != nil
	})
	t.Logf("both hosts are back after %v", time.Since(t0))
	if c, err = dial(); err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	if err := echo(ctx, c, 10); err != nil {
		t.Error(err)
	}
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{Rate: 1 << 20}, true)
	host, _ := startHost(t, at, false)
	ctx := ctxT(t)
	c, err := Dial(ctx, at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	t0 := time.Now()
	if err := echo(ctx, c, 4<<20); err != nil { // both ways at once
		t.Fatal(err)
	}
	if d := time.Since(t0); d < 3500*time.Millisecond || d > 8*time.Second {
		t.Errorf("took %v, and %d packets were dropped", d, r.dropped.Load())
	}
	lost := float64(r.dropped.Load()) / (float64(r.passed.Load())/1200 + 1)
	t.Logf("%v for 4 MB each way at 1 MB/s, %d packets dropped", time.Since(t0), r.dropped.Load())
	if lost > 0.2 {
		t.Errorf("%.2f packets were dropped for each one that got through", lost)
	}
	waitFor(t, "the last confirmations to go out", func() bool { return r.waits.Load() == 0 })
}
