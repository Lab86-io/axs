package relay

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/quic"
)

// rawHost is a host without any sense of its own.
func rawHost(t *testing.T, at ident.Address) (*Socket, *leg, *ident.Identity) {
	t.Helper()
	id := newID(t)
	s, l := rawEnd(t, at, id, true)
	st, err := send(ctxT(t), l.conn, "relay.host", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := event(st, nil); err != nil {
		t.Fatal(err)
	}
	return s, l, id
}

func rawEnd(t *testing.T, at ident.Address, id *ident.Identity, host bool) (*Socket, *leg) {
	t.Helper()
	s, err := newSocket(host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	l, err := reach(ctxT(t), s, &quic.Transport{Conn: s}, at, clientTLS(id, at.Key, nil))
	if err != nil {
		t.Fatal(err)
	}
	return s, l
}

func open(t *testing.T, c link.Conn, host string, ch uint64) (link.Stream, error) {
	t.Helper()
	st, err := send(ctxT(t), c, "relay.connect", channelMsg{Key: host, Channel: channelName(ch)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = event(st, nil)
	return st, err
}

// blind sends from a victim's address and never sees what comes back.
type blind struct {
	net.PacketConn // not the whole UDPConn, which QUIC would read in other ways too
	done           chan struct{}
}

func (b blind) ReadFrom(p []byte) (int, net.Addr, error) { <-b.done; return 0, nil, net.ErrClosed }

func newBlind(t *testing.T) (blind, *net.UDPConn) {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	b := blind{pc, make(chan struct{})}
	t.Cleanup(func() { close(b.done); pc.Close() })
	return b, pc
}

// Early data may come from a forged address, so the relay must not become a
// way to flood that address.
func TestForgedAddressGetsLittle(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	ctx := ctxT(t)
	hs, hl, hid := rawHost(t, at)

	cache := &tickets{}
	id := newID(t)
	s, err := newSocket(false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := reach(ctx, s, &quic.Transport{Conn: s}, at, clientTLS(id, at.Key, cache))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a ticket", func() bool { _, ok := cache.Get(""); return ok })
	l.conn.CloseWithError(0, "")

	forger, victim := newBlind(t)
	var got atomic.Int64
	go func() {
		b := make([]byte, 4096)
		for {
			n, _, err := victim.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			if b[0] == toClient {
				got.Add(int64(n))
			}
		}
	}()
	c, err := (&quic.Transport{Conn: forger}).DialEarly(ctx, net.UDPAddrFromAddrPort(netip.MustParseAddrPort(at.Addr)), clientTLS(id, at.Key, cache), quicConfig(false))
	if err != nil {
		t.Fatal(err)
	}
	const ch = 77
	if _, err := send(ctx, link.QUIC(c, nil), "relay.connect", channelMsg{Key: hid.Pub, Channel: channelName(ch)}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the channel", func() bool { r.mu.RLock(); defer r.mu.RUnlock(); return r.channels[ch] != nil })
	p := make([]byte, 1000)
	p[0] = toHost
	binary.BigEndian.PutUint64(p[1:], ch)
	victim.WriteToUDPAddrPort(p, netip.MustParseAddrPort(at.Addr))
	waitFor(t, "the client's packet", func() bool { return r.passed.Load() == 1000 })
	p[0] = toClient
	waitFor(t, "the host's packets", func() bool { // some are lost on a busy machine
		for range 10 {
			hs.pc.WriteToUDPAddrPort(p, hl.udp)
		}
		return r.dropped.Load() >= 200
	})
	if n := got.Load(); n > 3000 {
		t.Errorf("the forged address sent 1000 bytes and got %d", n)
	}
}

// Strangers may hold some places at a host, but not those of others.
func TestStrangersLeaveRoom(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, true)
	friend, err := Dial(ctxT(t), at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(ctxT(t), friend, 10); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	n := uint64(0)
	var last error
	for range 3 {
		_, l := rawEnd(t, at, newID(t), false)
		for range 14 {
			n++
			if _, last = open(t, l.conn, host.Pub, n); last != nil {
				break
			}
		}
	}
	if last == nil || !strings.Contains(last.Error(), "too_many") || n != maxStrangersIP+1 {
		t.Errorf("connection %d from one address: %v", n, last)
	}
	time.Sleep(strangerFor - 3*time.Second)
	waitFor(t, "the strangers to be thrown out", func() bool { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.channels) == 1 })
	if d := time.Since(t0); d < strangerFor-time.Second || d > strangerFor+5*time.Second {
		t.Errorf("strangers stayed for %v", d)
	}
	if err := echo(ctxT(t), friend, 10); err != nil {
		t.Error("the client that the host let in:", err)
	}
	waitFor(t, "the host to forget them", func() bool { h.s.mu.RLock(); defer h.s.mu.RUnlock(); return len(h.s.ends) == 1 })
}

func TestRoomIsShared(t *testing.T) {
	net := func(i int) netip.Prefix {
		return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), 32)
	}
	h := &home{strangers: map[*channel]bool{}}
	ended := map[netip.Prefix]int{}
	t0 := time.Now()
	add := func(from netip.Prefix, at int) bool {
		if !h.room(from) {
			return false
		}
		h.strangers[&channel{from: from, since: t0.Add(time.Duration(at)), end: func() { ended[from]++ }}] = true
		return true
	}
	// Five addresses want everything.
	for i := range 5 * maxStrangersIP {
		add(net(i%5), i)
	}
	if len(h.strangers) != maxStrangers {
		t.Fatal(len(h.strangers))
	}
	// Others still get in, and stay for a while.
	clear(ended)
	for i := range 20 {
		if !add(net(100+i), 1000+i) {
			t.Fatal("no room for newcomer", i)
		}
	}
	for i := range 20 {
		if ended[net(100+i)] > 0 {
			t.Error("newcomer", i, "lost its place")
		}
	}
	if len(h.strangers) != maxStrangers {
		t.Error(len(h.strangers))
	}
}

// Clients that left must not fill the host's list of peers.
func TestHostForgets(t *testing.T) {
	t.Parallel()
	_, at := startRelay(t, Config{}, true)
	host, h := startHost(t, at, false)
	s, l := rawEnd(t, at, newID(t), false)
	p := make([]byte, 20)
	p[0] = toHost
	count := func() int { h.s.mu.RLock(); defer h.s.mu.RUnlock(); return len(h.s.ends) }
	for n := range uint64(20) {
		st, err := open(t, l.conn, host.Pub, n+1)
		if err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint64(p[1:], n+1)
		s.pc.WriteToUDPAddrPort(p, l.udp)
		waitFor(t, "the packet", func() bool { return h.s.end(n+1, false) != nil })
		st.CancelRead()
		st.Close()
	}
	waitFor(t, "the host to forget its clients", func() bool { return count() == 0 })
	// And when strangers fill it all the same, the oldest make room.
	for n := range uint64(maxEnds + 10) {
		h.s.end(1000+n, true)
	}
	if n := count(); n != maxEnds {
		t.Error(n)
	}
	c, err := Dial(ctxT(t), at, host.Pub, ident.ClientTLS(newID(t), host.Pub, nil), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(ctxT(t), c, 10); err != nil {
		t.Error(err)
	}
	// A connection that ended is forgotten too, whichever way it took.
	c.CloseWithError(0, "")
	waitFor(t, "the host to forget the last client", func() bool { return count() == maxEnds-1 })
}

// stuck stops reading when told to.
type stuck struct {
	net.Conn
	stop atomic.Bool
}

func (s *stuck) Read(b []byte) (int, error) {
	if s.stop.Load() {
		select {}
	}
	return s.Conn.Read(b)
}

// A TCP client that does not read costs the relay little.
func TestSlowReaderCostsLittle(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	hs, hl, hid := rawHost(t, at)
	ctx := ctxT(t)
	nc, err := net.Dial("tcp", at.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	nc.(*net.TCPConn).SetReadBuffer(4096)
	w := &stuck{Conn: nc}
	c, err := overTLS(ctx, w, clientTLS(newID(t), at.Key, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open(t, c, hid.Pub, 5); err != nil {
		t.Fatal(err)
	}
	w.stop.Store(true)
	p := make([]byte, 1400)
	p[0] = toClient
	binary.BigEndian.PutUint64(p[1:], 5)
	for n := 0; r.dropped.Load() < 100; n++ {
		if n > 50000 {
			t.Fatal("the relay keeps everything")
		}
		hs.pc.WriteToUDPAddrPort(p, hl.udp)
		if n%20 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if n := r.waits.Load(); n > maxQueued {
		t.Errorf("%d bytes wait for one client", n)
	}
	nc.Close()
	waitFor(t, "the queue to be given back", func() bool { return r.waits.Load() == 0 })
}

// Forged first packets must not use up what the real machine at that address
// may have.
func TestForgedHellos(t *testing.T) {
	t.Parallel()
	r, at := startRelay(t, Config{}, true)
	to := net.UDPAddrFromAddrPort(netip.MustParseAddrPort(at.Addr))
	id := newID(t)
	ctx, cancel := context.WithCancel(ctxT(t))
	defer cancel()
	for range 60 {
		forger, _ := newBlind(t)
		tr := &quic.Transport{Conn: forger}
		go tr.DialEarly(ctx, to, clientTLS(id, at.Key, nil), quicConfig(false))
		time.Sleep(6 * time.Millisecond) // below what makes the relay careful with everyone
	}
	r.mu.RLock()
	n := r.open
	r.mu.RUnlock()
	if n > maxHasty+2 { // two may have been on their way at once
		t.Errorf("60 forged hellos made %d connections", n)
	}
	if _, err := Online(ctx, at, newID(t)); err != nil {
		t.Error("the real machine at that address:", err)
	}
	waitFor(t, "the relay to forget them", func() bool {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.open == 0 && len(r.hasty) == 0 && len(r.conns) == 0
	})
}

// Packets for made-up channels must not push out those of real clients.
func TestMadeUpChannels(t *testing.T) {
	r := New(newID(t), Config{})
	from := netip.MustParseAddrPort("192.0.2.1:1")
	for n := range uint64(3 * maxEarly) {
		r.hold(n, []byte("x"), from, nil, nil)
	}
	r.hold(1<<40, []byte("x"), from, nil, nil)
	if r.early[1<<40] == nil || len(r.early) != maxEarly {
		t.Error(len(r.early))
	}
}

func TestNeighboursCountTogether(t *testing.T) {
	r := New(newID(t), Config{})
	at := func(s string) netip.Prefix { return prefix(net.UDPAddrFromAddrPort(netip.MustParseAddrPort(s))) }
	a, b, other := at("[2001:db8:1:2::3]:4"), at("[2001:db8:1:3::3]:4"), at("[2001:db8:2:2::3]:4")
	if a == b || around(a) != around(b) || around(a) == around(other) {
		t.Fatal(a, b, other)
	}
	for range wide * 300 { // from ever new networks of one customer
		r.askedOf(around(a), wide).take(1)
	}
	if r.may(b, 1) || !r.may(other, 1) || !r.may(at("192.0.2.1:4"), 1) {
		t.Error("the wrong ones have to wait")
	}
}

func overTLS(ctx context.Context, nc net.Conn, t *tls.Config) (link.Conn, error) {
	tc := tls.Client(nc, t)
	if err := tc.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return link.Mux(tc, true), nil
}
