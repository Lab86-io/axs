package relay

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/quic"
)

// Packets that are not QUIC share the port with it. QUIC never starts a packet
// with these bytes. Each is followed by an 8-byte number.
const (
	toHost   byte = 2 // channel; a QUIC packet on its way through the relay
	toClient byte = 3 // the same in the other direction
	straight byte = 4 // pair id; a QUIC packet that goes past the relay
	knock    byte = 5 // pair id; asks whether the way past the relay works

	head      = 9
	knockSize = head + 1 + 8 + 16 // ask or answer, nonce, mac

	maxPacket = 2048
	maxEnds   = 1024 // clients that one host serves through a relay at once

	doubtAfter  = time.Second     // no answer to a knock: send both ways
	giveUpAfter = 5 * time.Second // and then only through the relay
	endIdle     = 3 * time.Minute // longer than a QUIC connection may be silent

	probeAfter = time.Second     // silence from the relay while it is being used
	probeEvery = 8 * time.Second // and while it is not; routers forget later than that
)

// Socket is a UDP socket on which QUIC talks to peers by a made-up address that
// never changes. Underneath, packets go through the relay, or straight to the
// peer once a way is found.
type Socket struct {
	pc   *net.UDPConn
	host bool
	in   chan packet
	done chan struct{}
	once sync.Once
	leg  atomic.Pointer[leg]

	asked  atomic.Int64 // when the relay was first sent something after it last spoke
	probed atomic.Int64

	mu     sync.RWMutex
	relays map[netip.AddrPort]bool // the only ones that may send plain QUIC
	ends   map[uint64]*end         // by channel
	pairs  map[uint64]*end         // by pair id

	dmu      sync.Mutex
	deadline time.Time
	moved    chan struct{} // closed when the deadline changes
}

type packet struct {
	b    *[maxPacket]byte
	from int // the payload is b[from:to]
	to   int
	addr *net.UDPAddr
}

var packets = sync.Pool{New: func() any { return new([maxPacket]byte) }}

// leg is the way to the relay: a UDP address, or a TCP connection where UDP is
// blocked.
type leg struct {
	conn link.Conn
	udp  netip.AddrPort
}

// probe makes a relay show whether it still knows this connection. One that
// crashed and came back does not, and says so, but only in answer to a packet
// that is larger than QUIC's own signs of life.
func (l *leg) probe() {
	if l.udp.IsValid() {
		l.conn.SendDatagram(make([]byte, 64))
	}
}

func (l *leg) keep() {
	t := time.NewTicker(probeEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			l.probe()
		case <-l.conn.Context().Done():
			return
		}
	}
}

// end is one peer.
type end struct {
	ch    uint64
	addr  *net.UDPAddr // what QUIC calls it
	used  atomic.Int64 // unix nanoseconds
	known atomic.Bool  // may use this host
	taken atomic.Bool  // a connection with this host is open
	lost  func()       // called when no way is left

	mu     sync.Mutex
	id     uint64
	secret []byte
	try    []netip.AddrPort
	at     netip.AddrPort // the way past the relay, if one works
	asks   map[uint64]question
	first  time.Time // the oldest knock since the last answer
	last   time.Time
	heard  time.Time
	gone   bool
}

type question struct {
	to netip.AddrPort
	at time.Time
}

// The made-up addresses are in a private range that routers do not forward.
var ulaPrefix = [8]byte{0xfd, 'a', 'x', 's', 0, 0, 0, 1}

func virtual(ch uint64) *net.UDPAddr {
	ip := make(net.IP, 16)
	copy(ip, ulaPrefix[:])
	binary.BigEndian.PutUint64(ip[8:], ch)
	return &net.UDPAddr{IP: ip, Port: 1}
}

func channelOf(a net.Addr) (uint64, bool) {
	u, ok := a.(*net.UDPAddr)
	if !ok || len(u.IP) != 16 || [8]byte(u.IP[:8]) != ulaPrefix || u.Port != 1 {
		return 0, false
	}
	return binary.BigEndian.Uint64(u.IP[8:]), true
}

func newSocket(host bool) (*Socket, error) {
	pc, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, err
	}
	s := &Socket{pc: pc, host: host, in: make(chan packet, 2048), done: make(chan struct{}), moved: make(chan struct{}),
		relays: map[netip.AddrPort]bool{}, ends: map[uint64]*end{}, pairs: map[uint64]*end{}}
	go s.pump()
	return s, nil
}

func (s *Socket) Close() error {
	s.once.Do(func() { close(s.done); s.pc.Close() })
	return nil
}

func (s *Socket) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Socket) LocalAddr() net.Addr                { return s.pc.LocalAddr() }
func (s *Socket) SetReadBuffer(n int) error          { return s.pc.SetReadBuffer(n) }
func (s *Socket) SetWriteBuffer(n int) error         { return s.pc.SetWriteBuffer(n) }
func (s *Socket) SetWriteDeadline(t time.Time) error { return nil }
func (s *Socket) SetDeadline(t time.Time) error      { return s.SetReadDeadline(t) }
func (s *Socket) SetReadDeadline(t time.Time) error {
	s.dmu.Lock()
	defer s.dmu.Unlock()
	s.deadline = t
	close(s.moved)
	s.moved = make(chan struct{})
	return nil
}

func (s *Socket) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		s.dmu.Lock()
		end, moved := s.deadline, s.moved
		s.dmu.Unlock()
		var late <-chan time.Time
		if !end.IsZero() {
			if !time.Now().Before(end) {
				return 0, nil, os.ErrDeadlineExceeded
			}
			late = time.After(time.Until(end))
		}
		select {
		case p := <-s.in:
			n := copy(b, p.b[p.from:p.to])
			packets.Put(p.b)
			return n, p.addr, nil
		case <-s.done:
			return 0, nil, net.ErrClosed
		case <-moved:
		case <-late:
		}
	}
}

// pump reads the socket until it is closed.
func (s *Socket) pump() {
	for {
		b := packets.Get().(*[maxPacket]byte)
		n, from, err := s.pc.ReadFromUDPAddrPort(b[:])
		if err != nil {
			packets.Put(b)
			if s.closed() || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(time.Millisecond) // Windows reports closed ports here
			continue
		}
		s.take(b, n, plain(from), false)
	}
}

func plain(a netip.AddrPort) netip.AddrPort { return netip.AddrPortFrom(a.Addr().Unmap(), a.Port()) }

// take sorts a packet that arrived, and owns b. relayed is set for those that
// came over a TCP connection to the relay.
func (s *Socket) take(b *[maxPacket]byte, n int, from netip.AddrPort, relayed bool) {
	kept := false
	defer func() {
		if !kept {
			packets.Put(b)
		}
	}()
	give := func(from int, addr *net.UDPAddr) {
		select {
		case s.in <- packet{b, from, n, addr}:
			kept = true
		default: // as a full socket buffer would
		}
	}
	if n == 0 {
		return
	}
	s.mu.RLock()
	known := relayed || s.relays[from]
	s.mu.RUnlock()
	if known {
		s.asked.Store(0)
	}
	in := toClient
	if s.host {
		in = toHost
	}
	switch {
	case b[0] == in && n > head && known:
		if e := s.end(binary.BigEndian.Uint64(b[1:]), s.host); e != nil {
			e.used.Store(time.Now().UnixNano())
			give(head, e.addr)
		}
	case b[0] == straight && n > head:
		s.mu.RLock()
		e := s.pairs[binary.BigEndian.Uint64(b[1:])]
		s.mu.RUnlock()
		if e != nil {
			now := time.Now()
			e.used.Store(now.UnixNano())
			e.hears(from, now)
			give(head, e.addr)
		}
	case b[0] == knock && n == knockSize:
		s.knocked(b[:n], from)
	case b[0]&0xc0 != 0 && known && !relayed:
		give(0, net.UDPAddrFromAddrPort(from))
	}
}

// end finds the peer on a channel, and makes it if it is new.
func (s *Socket) end(ch uint64, create bool) *end {
	s.mu.RLock()
	e := s.ends[ch]
	s.mu.RUnlock()
	if e != nil || !create {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e = s.ends[ch]; e != nil {
		return e
	}
	if len(s.ends) >= maxEnds && !s.oust() {
		return nil
	}
	e = &end{ch: ch, addr: virtual(ch), asks: map[uint64]question{}}
	e.used.Store(time.Now().UnixNano())
	s.ends[ch] = e
	return e
}

// onePerChannel refuses what no honest client does. Otherwise a single channel
// could fill a host's memory with connections.
func (s *Socket) onePerChannel(ctx context.Context, c *quic.ClientInfo) (context.Context, error) {
	ch, ok := channelOf(c.RemoteAddr)
	if !ok {
		return nil, errors.New("not through a channel")
	}
	e := s.end(ch, false)
	if e == nil || !e.taken.CompareAndSwap(false, true) {
		return nil, errors.New("the channel has a connection")
	}
	context.AfterFunc(ctx, func() { e.taken.Store(false) })
	return ctx, nil
}

// oust forgets the stranger who has been silent for longest. It needs s.mu.
func (s *Socket) oust() bool {
	var old *end
	for _, e := range s.ends {
		if !e.known.Load() && (old == nil || e.used.Load() < old.used.Load()) {
			old = e
		}
	}
	if old == nil {
		return false
	}
	delete(s.ends, old.ch) // strangers are not in s.pairs
	return true
}

func (s *Socket) forget(e *end) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.gone = true
	id := e.id
	e.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ends[e.ch] == e {
		delete(s.ends, e.ch)
	}
	if s.pairs[id] == e {
		delete(s.pairs, id)
	}
}

// left is for a client that left the relay. It may be here in another way, which
// the two ends do not notice at the same moment.
func (s *Socket) left(e *end) {
	forget := func() {
		if s.path(e) != Direct {
			s.forget(e)
		}
	}
	e.mu.Lock()
	met := e.secret != nil
	e.mu.Unlock()
	if met {
		time.AfterFunc(giveUpAfter, forget)
	} else {
		forget()
	}
}

// sweep drops peers that have been silent for longer than QUIC allows.
func (s *Socket) sweep() {
	old := time.Now().Add(-endIdle).UnixNano()
	s.mu.RLock()
	var idle []*end
	for _, e := range s.ends {
		if e.used.Load() < old {
			idle = append(idle, e)
		}
	}
	s.mu.RUnlock()
	for _, e := range idle {
		s.forget(e)
	}
}

func (s *Socket) trust(relay netip.AddrPort) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relays[relay] = true
}

func (s *Socket) WriteTo(b []byte, addr net.Addr) (int, error) {
	ch, ok := channelOf(addr)
	if !ok {
		return s.pc.WriteTo(b, addr)
	}
	e := s.end(ch, false)
	if e == nil || len(b)+head > maxPacket {
		return len(b), nil // the peer is gone; QUIC will notice
	}
	now := time.Now()
	e.used.Store(now.UnixNano())
	p := packets.Get().(*[maxPacket]byte)
	defer packets.Put(p)
	n := head + copy(p[head:], b)
	at, id, sure := s.way(e, now)
	if at.IsValid() {
		p[0] = straight
		binary.BigEndian.PutUint64(p[1:], id)
		s.pc.WriteToUDPAddrPort(p[:n], at)
		if sure {
			return len(b), nil
		}
	}
	if p[0] = toHost; s.host {
		p[0] = toClient
	}
	binary.BigEndian.PutUint64(p[1:], ch)
	s.up(p[:n])
	return len(b), nil
}

// up sends a packet to the relay.
func (s *Socket) up(p []byte) {
	l := s.leg.Load()
	switch {
	case l == nil || l.conn.Context().Err() != nil:
	case l.udp.IsValid():
		s.pc.WriteToUDPAddrPort(p, l.udp)
		now := time.Now().UnixNano()
		if s.asked.CompareAndSwap(0, now) || now-s.asked.Load() < int64(probeAfter) {
			return
		}
		if last := s.probed.Load(); now-last > int64(probeAfter) && s.probed.CompareAndSwap(last, now) {
			go l.probe()
		}
	default:
		l.conn.SendDatagram(p)
	}
}

// way says where to send to a peer now. Without sure, the relay should get a
// copy, because the last knock was not answered yet.
func (s *Socket) way(e *end, now time.Time) (at netip.AddrPort, id uint64, sure bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.at.IsValid() {
		return at, 0, false
	}
	if now.Sub(e.heard) > 1500*time.Millisecond && now.Sub(e.last) > 300*time.Millisecond {
		s.askLocked(e, e.at, now)
	}
	return e.at, e.id, e.first.IsZero() || now.Sub(e.first) < doubtAfter
}

// hears notes a sign of life from the way past the relay.
func (e *end) hears(from netip.AddrPort, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if from == e.at {
		e.heard, e.first = now, time.Time{}
	}
}

// meet starts looking for a way past the relay. Both sides do this at the same
// time, so that each one's router takes the other's packets for answers.
func (s *Socket) meet(e *end, id uint64, secret []byte, try []netip.AddrPort) {
	e.mu.Lock()
	if e.gone || e.secret != nil {
		e.mu.Unlock()
		return
	}
	e.id, e.secret, e.try = id, secret, try
	e.mu.Unlock()
	s.mu.Lock()
	s.pairs[id] = e
	s.mu.Unlock()
	e.mu.Lock()
	gone := e.gone
	e.mu.Unlock()
	if gone { // forget may have missed what was only just noted
		s.forget(e)
		return
	}
	go s.keepKnocking(e)
}

func (s *Socket) keepKnocking(e *end) {
	for n := 0; ; n++ {
		now := time.Now()
		wait := 100 * time.Millisecond
		e.mu.Lock()
		if e.gone {
			e.mu.Unlock()
			return
		}
		switch {
		case e.at.IsValid() && !e.first.IsZero() && now.Sub(e.first) > giveUpAfter:
			e.at, n = netip.AddrPort{}, 30
			l := s.leg.Load()
			if e.lost != nil && (l == nil || l.conn.Context().Err() != nil) {
				go e.lost()
			}
		case e.at.IsValid():
			s.askLocked(e, e.at, now)
			wait = 2 * time.Second
			if now.UnixNano()-e.used.Load() > int64(20*time.Second) {
				wait = 15 * time.Second // only to keep the routers from forgetting us
			} else if !e.first.IsZero() && now.Sub(e.first) > doubtAfter/2 {
				wait = 300 * time.Millisecond
			}
		default:
			for _, a := range e.try {
				s.askLocked(e, a, now)
			}
			if n >= 30 { // 3 seconds; most routers that allow it did so by now
				wait = 10 * time.Second
			}
		}
		e.mu.Unlock()
		select {
		case <-s.done:
			return
		case <-time.After(wait):
		}
	}
}

// askLocked needs e.mu.
func (s *Socket) askLocked(e *end, to netip.AddrPort, now time.Time) {
	if len(e.asks) >= 64 {
		maps.DeleteFunc(e.asks, func(_ uint64, a question) bool { return now.Sub(a.at) > giveUpAfter })
		if len(e.asks) >= 256 {
			clear(e.asks)
		}
	}
	var nonce [8]byte
	rand.Read(nonce[:])
	e.asks[binary.BigEndian.Uint64(nonce[:])] = question{to, now}
	e.last = now
	if to == e.at && e.first.IsZero() {
		e.first = now
	}
	s.pc.WriteToUDPAddrPort(e.knock(0, s.host, nonce[:]), to)
}

// knock writes a question (0) or an answer (1). The secret is known to both
// ends and the relay, so nobody else can send traffic the wrong way.
func (e *end) knock(kind byte, host bool, nonce []byte) []byte {
	b := binary.BigEndian.AppendUint64([]byte{knock}, e.id)
	b = append(append(b, kind), nonce...)
	m := hmac.New(sha256.New, e.secret)
	if host {
		m.Write([]byte("access knock host\n"))
	} else {
		m.Write([]byte("access knock client\n"))
	}
	m.Write(b)
	return m.Sum(b)[:knockSize]
}

func (s *Socket) knocked(b []byte, from netip.AddrPort) {
	s.mu.RLock()
	e := s.pairs[binary.BigEndian.Uint64(b[1:])]
	s.mu.RUnlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	kind, nonce := b[head], b[head+1:head+9]
	if kind > 1 || !hmac.Equal(b, e.knock(kind, !s.host, nonce)) {
		return
	}
	now := time.Now()
	if kind == 0 {
		s.pc.WriteToUDPAddrPort(e.knock(1, s.host, nonce), from)
		if e.at.IsValid() {
			return
		}
		// A router may have changed the port that the relay saw.
		isNew := !slices.Contains(e.try, from)
		if isNew && len(e.try) >= 8 {
			return
		}
		if isNew {
			e.try = append(e.try, from)
		}
		// The other side may have heard of us late, when we ask less often.
		if isNew || now.Sub(e.last) > 100*time.Millisecond {
			s.askLocked(e, from, now)
		}
		return
	}
	n := binary.BigEndian.Uint64(nonce)
	a, ok := e.asks[n]
	if !ok || a.to != from {
		return
	}
	delete(e.asks, n)
	if !e.at.IsValid() {
		e.at = from
	}
	if e.at == from {
		e.heard, e.first = now, time.Time{}
	}
}

// path names the way that packets to a peer take now.
func (s *Socket) path(e *end) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.at.IsValid() && (e.first.IsZero() || time.Since(e.first) < doubtAfter) {
		return Direct
	}
	return Relayed
}
