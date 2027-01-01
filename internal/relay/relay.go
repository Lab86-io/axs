// Package relay lets two machines reach each other when neither has an open
// port. Both connect out to a relay, which passes their packets on. The AXS
// connection runs inside, from end to end, so the relay sees only how much is
// sent between whom. Where the routers allow it, the two then find a way past
// the relay.
package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/quic"
	"github.com/Lab86-io/axs/internal/wire"
)

const (
	ALPN = "axs-relay/0"

	// The ways that packets can take.
	Relayed = "relay"
	Direct  = "direct"

	PlateFor = 10 * time.Minute

	// A connection costs about 90 KB, so these fit into the gigabyte that the
	// relay may use, with what waits in it (maxWaits).
	maxConns   = 6000
	maxHosts   = 4000
	maxConnsIP = 256 // from one address
	maxHostsIP = 64
	wide       = 4  // times as much for 65536 neighbouring IPv6 networks
	maxHasty   = 16 // handshakes that one address may leave open before it has to prove itself

	maxChannels    = 256 // for one host, of clients that it lets in
	maxStrangers   = 128 // for one host, of clients that it has not let in yet
	maxStrangersIP = 32
	strangerFor    = 15 * time.Second // to be let in

	maxEarly     = 256 // channels that packets may wait for
	maxEarlyEach = 16
	earlyFor     = time.Second
	maxMessage   = 4 << 10
	helloLimit   = 10 * time.Second // for a connection that asks for nothing
)

// Config limits what one relay carries. Zero means no limit.
type Config struct {
	Rate  int64 // bytes per second for one connection through the relay, in each direction
	Total int64 // bytes per second for all of them
	Logf  func(string, ...any)
	Grace time.Duration // after a start, how long to say that a missing host may still come back
}

// Relay introduces hosts and clients, and passes packets between them.
type Relay struct {
	conf  Config
	id    *ident.Identity
	began time.Time

	tidying atomic.Bool
	waits   atomic.Int64
	total   bucket
	gate    *link.Gate

	mu       sync.RWMutex
	homes    map[string]*home    // by host key
	channels map[uint64]*channel // both ends know the number
	plates   map[string]plate
	early    map[uint64]*early
	open     int
	conns    map[netip.Prefix]int
	hasty    map[netip.Prefix]int
	asked    map[netip.Prefix]*bucket
	guesses  bucket // plates that nobody has

	passed, dropped, opened, directs atomic.Int64
}

// home is a host that is connected now.
type home struct {
	key    string
	leg    *station
	events func(typ string, v any) error
	from   netip.Prefix
	plate  string

	open      int               // channels of clients that it let in
	strangers map[*channel]bool // and of the others
}

type channel struct {
	home   *home
	client *station
	from   netip.Prefix
	events func(typ string, v any) error
	up     line // from the client to the host
	down   line
	end    context.CancelFunc
	since  time.Time
	known  bool // the host let this client in; guarded by Relay.mu

	// Until the client has shown that it is at the address it writes from, it
	// gets no more than three times what it sent.
	sure        atomic.Bool
	heard, told atomic.Int64
}

// may reports whether n more bytes may go to the client.
func (c *channel) may(n int) bool {
	if c.sure.Load() {
		return true
	}
	select {
	case <-c.client.conn.HandshakeComplete():
		c.sure.Store(true)
		return true
	default:
		return c.told.Add(int64(n)) <= 3*c.heard.Load()
	}
}

type plate struct {
	key string
	end time.Time
}

// Grace is enough time for every host to notice that a relay was restarted.
const Grace = probeEvery + 4*time.Second

// early holds packets that overtook the request to open their channel.
type early struct {
	at   time.Time
	from netip.AddrPort
	on   *wirePort
	tcp  *station // if they came over TCP
	ps   [][]byte
}

// station is one connected machine as the relay sees it.
type station struct {
	r    *Relay
	conn link.Conn
	on   *wirePort // nil over TCP

	// Over TCP, packets wait here, so that a slow machine holds nobody up.
	queue  chan []byte
	queued atomic.Int64
}

const maxQueued = 128 << 10 // bytes that wait for one TCP connection

func New(id *ident.Identity, c Config) *Relay {
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return &Relay{conf: c, id: id, began: time.Now(), total: bucket{rate: c.Total}, gate: link.NewGate(), homes: map[string]*home{}, channels: map[uint64]*channel{},
		plates: map[string]plate{}, early: map[uint64]*early{}, conns: map[netip.Prefix]int{}, hasty: map[netip.Prefix]int{},
		asked: map[netip.Prefix]*bucket{}, guesses: bucket{rate: 50, burst: 1000}}
}

// TLS returns the settings for a server with this ALPN and a client key.
func serverTLS(id *ident.Identity) *tls.Config {
	c := ident.ServerTLS(id)
	c.NextProtos = []string{ALPN}
	return c
}

func quicConfig(server bool) *quic.Config {
	c := link.QUICConfig(server)
	c.MaxIdleTimeout = 30 * time.Second
	c.MaxIncomingStreams = 16
	if !server {
		c.MaxIncomingStreams = -1
	}
	c.MaxIncomingUniStreams = -1
	c.InitialStreamReceiveWindow, c.InitialConnectionReceiveWindow = 16<<10, 64<<10
	c.MaxStreamReceiveWindow, c.MaxConnectionReceiveWindow = 64<<10, 256<<10
	return c
}

// wirePort is the relay's UDP socket. It passes on packets for channels and
// gives QUIC the rest.
type wirePort struct {
	pc *net.UDPConn
	r  *Relay
}

func (p *wirePort) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, from, err := p.pc.ReadFromUDPAddrPort(b)
		if err != nil {
			return 0, nil, err
		}
		from = plain(from)
		if n > head && (b[0] == toHost || b[0] == toClient) {
			p.r.pass(b[:n], from, p, nil)
			continue
		}
		return n, net.UDPAddrFromAddrPort(from), nil
	}
}

func (p *wirePort) WriteTo(b []byte, a net.Addr) (int, error) { return p.pc.WriteTo(b, a) }
func (p *wirePort) Close() error                              { return p.pc.Close() }
func (p *wirePort) LocalAddr() net.Addr                       { return p.pc.LocalAddr() }
func (p *wirePort) SetDeadline(t time.Time) error             { return p.pc.SetDeadline(t) }
func (p *wirePort) SetReadDeadline(t time.Time) error         { return p.pc.SetReadDeadline(t) }
func (p *wirePort) SetWriteDeadline(t time.Time) error        { return p.pc.SetWriteDeadline(t) }
func (p *wirePort) SetReadBuffer(n int) error                 { return p.pc.SetReadBuffer(n) }
func (p *wirePort) SetWriteBuffer(n int) error                { return p.pc.SetWriteBuffer(n) }

// Serve answers on a UDP socket and a TCP listener until ctx ends. Either may
// be nil. It may run several times at once, for several addresses.
func (r *Relay) Serve(ctx context.Context, pc *net.UDPConn, tl net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	n := 0
	if pc != nil {
		n++
		go func() { errs <- r.serveQUIC(ctx, pc) }()
	}
	if tl != nil {
		n++
		go func() { errs <- r.serveTCP(ctx, tl) }()
	}
	if r.tidying.CompareAndSwap(false, true) { // not once per address
		tidied := make(chan struct{})
		defer func() { cancel(); <-tidied }()
		go func() { defer close(tidied); r.tidy(ctx); r.tidying.Store(false) }()
	}
	var first error
	for range n {
		if err := <-errs; err != nil && ctx.Err() == nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

func (r *Relay) serveQUIC(ctx context.Context, pc *net.UDPConn) error {
	reset := quic.StatelessResetKey(sha256.Sum256(append([]byte("axs-relay-reset-v0\x00"), r.id.Priv.Seed()...)))
	var sec, n atomic.Int64
	port := &wirePort{pc, r}
	tr := &quic.Transport{Conn: port, StatelessResetKey: &reset, VerifySourceAddress: func(a net.Addr) bool {
		if now := time.Now().Unix(); sec.Swap(now) != now {
			n.Store(0)
		}
		return n.Add(1) > 200 || r.crowded(a)
	}}
	defer tr.Close()
	var open sync.WaitGroup
	defer open.Wait() // everyone hears that we leave, and can look for us again
	ln, err := tr.ListenEarly(serverTLS(r.id), quicConfig(true))
	if err != nil {
		return err
	}
	defer ln.Close()
	for {
		c, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		open.Go(func() { r.serveConn(ctx, &station{r: r, conn: link.QUIC(c, nil), on: port}) })
	}
}

func (r *Relay) serveTCP(ctx context.Context, tl net.Listener) error {
	defer context.AfterFunc(ctx, func() { tl.Close() })()
	conf := serverTLS(r.id)
	conf.SessionTicketsDisabled = true
	for {
		nc, err := tl.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		ip, _, _ := net.SplitHostPort(nc.RemoteAddr().String())
		if !r.gate.Enter(ip) {
			nc.Close()
			continue
		}
		go func() {
			tc := tls.Server(nc, conf)
			hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := tc.HandshakeContext(hctx)
			cancel()
			r.gate.Leave(ip)
			if err != nil {
				nc.Close()
				return
			}
			s := &station{r: r, conn: link.Mux(tc, false), queue: make(chan []byte, 1024)}
			go s.drain()
			go func() {
				for {
					b, err := s.conn.ReceiveDatagram(s.conn.Context())
					if err != nil {
						return
					}
					if len(b) > head && len(b) <= maxPacket && (b[0] == toHost || b[0] == toClient) {
						r.pass(b, netip.AddrPort{}, nil, s)
					}
				}
			}()
			r.serveConn(ctx, s)
		}()
	}
}

// drain writes out the queue. A connection that takes nothing for 30 seconds is
// closed by link.Mux.
func (s *station) drain() {
	for {
		select {
		case b := <-s.queue:
			s.conn.SendDatagram(b)
			s.give(len(b))
		case <-s.conn.Context().Done():
			for { // until nobody adds to it any more
				select {
				case b := <-s.queue:
					s.give(len(b))
				case <-time.After(time.Second):
					return
				}
			}
		}
	}
}

func (s *station) give(n int) {
	s.queued.Add(-int64(n))
	s.r.waits.Add(-int64(n))
}

func (s *station) addr() netip.AddrPort {
	if u, ok := s.conn.RemoteAddr().(*net.UDPAddr); ok {
		return plain(u.AddrPort())
	}
	return netip.AddrPort{}
}

func (s *station) send(b []byte) {
	if s.on != nil {
		s.on.pc.WriteToUDPAddrPort(b, s.addr())
		return
	}
	n := int64(len(b))
	if s.conn.Context().Err() != nil || s.queued.Load()+n > maxQueued || s.r.waits.Load()+n > maxWaits {
		s.r.dropped.Add(1)
		return
	}
	s.queued.Add(n)
	s.r.waits.Add(n)
	select {
	case s.queue <- append([]byte(nil), b...):
	default:
		s.give(len(b))
		s.r.dropped.Add(1)
	}
}

// pass sends a packet on to the other end of its channel. It must come from
// the end that the channel belongs to: on is the socket and from the address,
// or s is the TCP connection.
func (r *Relay) pass(b []byte, from netip.AddrPort, on *wirePort, s *station) {
	ch := binary.BigEndian.Uint64(b[1:])
	r.mu.RLock()
	c := r.channels[ch]
	r.mu.RUnlock()
	if c == nil {
		if b[0] == toHost {
			r.hold(ch, b, from, on, s)
		}
		return
	}
	src, dst, l := c.client, c.home.leg, &c.up
	if b[0] == toClient {
		src, dst, l = dst, src, &c.down
	}
	if s != nil && src != s || s == nil && (src.on != on || src.addr() != from) {
		return
	}
	if b[0] == toHost {
		c.heard.Add(int64(len(b)))
	} else if !c.may(len(b)) {
		r.dropped.Add(1)
		return
	}
	if !r.total.take(len(b)) || !l.send(b, dst) {
		r.dropped.Add(1)
		return
	}
	r.passed.Add(int64(len(b)))
}

// hold keeps a packet for a moment, since a client does not wait for its
// channel before it starts to talk.
func (r *Relay) hold(ch uint64, b []byte, from netip.AddrPort, on *wirePort, s *station) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.early[ch]
	if e == nil {
		if len(r.early) >= maxEarly {
			// Any of them, so that packets for made-up channels, which come all
			// the time, seldom hit one that waits for a few milliseconds.
			for k := range r.early {
				delete(r.early, k)
				break
			}
		}
		e = &early{at: now, from: from, on: on, tcp: s}
		r.early[ch] = e
	}
	if e.from == from && e.on == on && e.tcp == s && len(e.ps) < maxEarlyEach {
		e.ps = append(e.ps, append([]byte(nil), b...))
	}
}

// prefix is what counts as one address: with IPv6, every customer gets at least
// a whole /64.
func prefix(a net.Addr) netip.Prefix {
	p, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Prefix{}
	}
	ip, bits := p.Addr().Unmap().WithZone(""), 32
	if ip.Is6() {
		bits = 64
	}
	n, _ := ip.Prefix(bits)
	return n
}

// around is the larger network that an IPv6 prefix is in. Some customers get
// one of those.
func around(p netip.Prefix) netip.Prefix {
	if p.Bits() == 64 {
		p, _ = p.Addr().Prefix(48)
	}
	return p
}

// crowded reports whether a new client has to prove its address before the relay
// keeps anything for it. Otherwise forged packets could use up what one address,
// or everyone together, may have.
func (r *Relay) crowded(a net.Addr) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hasty[prefix(a)] >= maxHasty || r.open > maxConns/2
}

// enter counts a connection, and returns false if there are too many.
func (r *Relay) enter(from netip.Prefix) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open >= maxConns || r.conns[from] >= maxConnsIP || r.conns[around(from)] >= wide*maxConnsIP {
		return false
	}
	r.open++
	r.hasty[from]++
	r.conns[from]++
	if w := around(from); w != from {
		r.conns[w]++
	}
	return true
}

func (r *Relay) exit(from netip.Prefix) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open--
	less(r.conns, from)
	if w := around(from); w != from {
		less(r.conns, w)
	}
}

func less(m map[netip.Prefix]int, p netip.Prefix) {
	if m[p]--; m[p] == 0 {
		delete(m, p)
	}
}

// greet waits until the handshake is over.
func (r *Relay) greet(s *station, from netip.Prefix) {
	select {
	case <-s.conn.HandshakeComplete():
	case <-s.conn.Context().Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	less(r.hasty, from)
}

func (r *Relay) serveConn(ctx context.Context, s *station) {
	defer s.conn.CloseWithError(0, "")
	from := prefix(s.conn.RemoteAddr())
	if !r.enter(from) {
		return
	}
	defer r.exit(from)
	go r.greet(s, from)
	if cs := s.conn.TLS(); !cs.DidResume || len(cs.PeerCertificates) == 0 {
		select {
		case <-s.conn.HandshakeComplete():
		case <-s.conn.Context().Done():
			return
		case <-ctx.Done():
			return
		}
	}
	peer, err := ident.PeerKey(s.conn.TLS())
	if err != nil {
		return
	}
	var busy atomic.Bool
	defer time.AfterFunc(helloLimit, func() {
		if !busy.Load() {
			s.conn.CloseWithError(1, "nothing asked")
		}
	}).Stop()
	for {
		st, err := s.conn.Accept(ctx)
		if err != nil {
			return
		}
		go r.serveStream(ctx, s, st, peer, from, &busy)
	}
}

// Messages of the relay protocol.
type (
	plateMsg struct {
		Plate string `json:"plate"`
	}
	keyMsg struct {
		Key string `json:"key"`
	}
	channelMsg struct {
		Key     string `json:"key,omitempty"`
		Channel string `json:"channel"`
	}
	statusMsg struct {
		Online bool `json:"online"`
	}
	// meetMsg tells one end how to reach the other past the relay.
	meetMsg struct {
		Channel string         `json:"channel"`
		Pair    string         `json:"pair"`
		Secret  []byte         `json:"secret"`
		Addr    netip.AddrPort `json:"addr"`
	}
)

func channelName(n uint64) string { return fmt.Sprintf("%016x", n) }

func parseChannel(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 16, 64)
	return n, err == nil && len(s) == 16 && n != 0
}

func (r *Relay) serveStream(ctx context.Context, s *station, st link.Stream, peer string, from netip.Prefix, busy *atomic.Bool) {
	defer st.CancelRead()
	defer st.Close()
	st.SetReadDeadline(time.Now().Add(10 * time.Second))
	typ, b, err := wire.ReadFrame(st, maxMessage)
	if err != nil {
		return
	}
	st.SetReadDeadline(time.Time{})
	var mu sync.Mutex
	write := func(ev wire.Event) error {
		mu.Lock()
		defer mu.Unlock()
		defer time.AfterFunc(5*time.Second, func() { s.conn.CloseWithError(1, "does not read") }).Stop()
		return wire.WriteJSON(st, wire.FEvent, ev)
	}
	event := func(typ string, v any) error {
		b, err := wire.Marshal(v)
		if err != nil {
			return err
		}
		return write(wire.Event{Type: typ, Result: b})
	}
	refuse := func(code, f string, a ...any) {
		write(wire.Event{Type: "error", Error: wire.Refuse(code, f, a...)})
	}
	var req wire.Request
	if typ != wire.FRequest || json.Unmarshal(b, &req) != nil || req.V != wire.Version {
		refuse("bad_request", "first frame must be a JSON request")
		return
	}
	cost := 1
	switch req.Op {
	case "relay.find":
		cost = 30 // guessing plates should be slow
	case "relay.meet": // as often as clients come, which is limited already
		cost = 0
	}
	if !r.may(from, cost) {
		refuse("too_many", "too many requests from your address; wait a minute")
		return
	}
	if req.Op != "relay.connect" { // the others need proof of the key, which early data is not
		select {
		case <-s.conn.HandshakeComplete():
		case <-s.conn.Context().Done():
			return
		}
	}
	params := func(v any) bool {
		if len(req.Params) > 0 && ident.StrictJSON(req.Params, v) != nil {
			refuse("bad_request", "unknown parameters")
			return false
		}
		return true
	}
	switch req.Op {
	case "relay.host":
		busy.Store(true)
		h, full := r.register(peer, from, s, event)
		if full {
			refuse("too_many", "this relay has no room for another machine")
			return
		}
		defer r.leave(h)
		if event("result", struct{}{}) != nil {
			return
		}
		io.Copy(io.Discard, st)
	case "relay.status":
		r.mu.RLock()
		online := r.homes[peer] != nil
		r.mu.RUnlock()
		event("result", statusMsg{online})
	case "relay.plate":
		p, err := r.newPlate(peer)
		if err != nil {
			refuse(err.Code, "%s", err.Message)
			return
		}
		event("result", plateMsg{p})
	case "relay.find":
		var p plateMsg
		if !params(&p) {
			return
		}
		r.mu.RLock()
		x := r.plates[p.Plate]
		online := x.key != "" && time.Now().Before(x.end) && r.homes[x.key] != nil
		r.mu.RUnlock()
		if !online && !r.guesses.take(1) {
			refuse("too_many", "too many wrong codes come in at the moment; wait a minute, or use axs pair --local")
			return
		}
		if !online {
			refuse("no_such_code", "no machine waits for a code that ends in %s", p.Plate)
			return
		}
		event("result", keyMsg{x.key})
	case "relay.connect":
		var p channelMsg
		if !params(&p) {
			return
		}
		ch, ok := parseChannel(p.Channel)
		if !ok {
			refuse("bad_request", "a channel has 16 hex digits")
			return
		}
		cctx, cancel := context.WithCancel(s.conn.Context())
		defer cancel()
		c := &channel{client: s, from: around(from), events: event, end: cancel, since: time.Now(),
			up: line{rate: r.conf.Rate, waits: &r.waits}, down: line{rate: r.conf.Rate, waits: &r.waits}}
		if e := r.connect(ch, c, p.Key); e != nil {
			refuse(e.Code, "%s", e.Message)
			return
		}
		busy.Store(true)
		defer r.disconnect(ch, c)
		if event("result", struct{}{}) != nil {
			return
		}
		go func() { io.Copy(io.Discard, st); cancel() }()
		defer time.AfterFunc(strangerFor, func() {
			r.mu.RLock()
			defer r.mu.RUnlock()
			if !c.known {
				cancel()
			}
		}).Stop()
		<-cctx.Done()
		r.mu.RLock()
		gone, known := r.homes[c.home.key] != c.home, c.known
		r.mu.RUnlock()
		if gone {
			refuse("offline", "the machine left the relay")
		} else if !known {
			refuse("too_many", "the machine did not let this connection in soon enough")
		}
	case "relay.meet":
		var p channelMsg
		if params(&p) {
			if ch, ok := parseChannel(p.Channel); ok {
				r.meet(ch, peer)
			}
			event("result", struct{}{})
		}
	default:
		refuse("unknown_op", "no operation %q", req.Op)
	}
}

// may counts requests, so that one address cannot keep the relay busy.
func (r *Relay) may(from netip.Prefix, n int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ok := r.askedOf(from, 1).take(n)
	if w := around(from); w != from {
		ok = r.askedOf(w, wide).take(n) && ok
	}
	return ok
}

// askedOf needs r.mu.
func (r *Relay) askedOf(p netip.Prefix, times int64) *bucket {
	b := r.asked[p]
	if b == nil {
		b = &bucket{rate: 10 * times, burst: 300 * times}
		r.asked[p] = b
	}
	return b
}

func (r *Relay) register(key string, from netip.Prefix, s *station, events func(string, any) error) (h *home, full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.homes[key]
	if old == nil {
		near, wider := 0, 0
		for _, h := range r.homes {
			if h.from == from {
				near++
			}
			if around(h.from) == around(from) {
				wider++
			}
		}
		if len(r.homes) >= maxHosts || near >= maxHostsIP || wider >= wide*maxHostsIP {
			return nil, true
		}
	}
	h = &home{key: key, leg: s, events: events, from: from, strangers: map[*channel]bool{}}
	if old != nil { // it came back before we noticed that it was gone
		h.plate = old.plate
		r.evict(old)
		go old.leg.conn.CloseWithError(1, "replaced")
	}
	r.homes[key] = h
	return h, false
}

// evict ends the channels of a host. It needs r.mu.
func (r *Relay) evict(h *home) {
	for _, c := range r.channels {
		if c.home == h {
			c.end()
		}
	}
}

func (r *Relay) leave(h *home) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.homes[h.key] == h {
		delete(r.homes, h.key)
	}
	r.evict(h)
}

func (r *Relay) connect(ch uint64, c *channel, key string) *wire.Error {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.homes[key]
	if h == nil && time.Since(r.began) < r.conf.Grace {
		return wire.Refuse("starting", "the relay just started, and that machine has not come back to it yet")
	}
	if h == nil {
		return wire.Refuse("offline", "that machine is not connected to the relay")
	}
	if r.channels[ch] != nil {
		return wire.Refuse("bad_request", "the channel is taken")
	}
	if h.open >= maxChannels || !h.room(c.from) {
		return wire.Refuse("too_many", "too many connections to that machine at once")
	}
	c.home = h
	h.strangers[c] = true
	r.channels[ch] = c
	r.opened.Add(1)
	if e := r.early[ch]; e != nil {
		delete(r.early, ch)
		if c.client.on == e.on && c.client.addr() == e.from && (e.tcp == nil || e.tcp == c.client) && time.Since(e.at) < 2*earlyFor {
			for _, b := range e.ps {
				c.heard.Add(int64(len(b)))
				c.up.send(b, h.leg)
				r.passed.Add(int64(len(b)))
			}
		}
	}
	return nil
}

// room makes sure that strangers cannot keep others from a host. When they have
// taken all places for clients that are not let in yet, the one who has the most
// of them loses the oldest. It needs Relay.mu.
func (h *home) room(from netip.Prefix) bool {
	each, most := map[netip.Prefix]int{}, 0
	for c := range h.strangers {
		each[c.from]++
		most = max(most, each[c.from])
	}
	if each[from] >= maxStrangersIP {
		return false
	}
	if len(h.strangers) < maxStrangers {
		return true
	}
	var old *channel
	for c := range h.strangers {
		if each[c.from] == most && (old == nil || c.since.Before(old.since)) {
			old = c
		}
	}
	delete(h.strangers, old)
	old.end()
	return true
}

// disconnect lets the host know too, so that it need not wait to forget the
// client.
func (r *Relay) disconnect(ch uint64, c *channel) {
	r.mu.Lock()
	delete(r.channels, ch)
	delete(c.home.strangers, c)
	if c.known {
		c.home.open--
	}
	here := r.homes[c.home.key] == c.home
	r.mu.Unlock()
	if here {
		c.home.events("end", channelMsg{Channel: channelName(ch)})
	}
}

// meet notes that the host let a client in, and tells both where the other one
// is. Only the host can ask for it. Nobody else learns where a machine is.
func (r *Relay) meet(ch uint64, host string) {
	r.mu.Lock()
	c := r.channels[ch]
	if c == nil || c.home.key != host || c.known {
		r.mu.Unlock()
		return
	}
	c.known = true
	c.home.open++
	delete(c.home.strangers, c)
	r.mu.Unlock()
	if c.client.on == nil || c.home.leg.on == nil {
		return
	}
	a, b := c.client.addr(), c.home.leg.addr()
	if a.Addr().Is4() != b.Addr().Is4() {
		return
	}
	var id [8]byte
	secret := make([]byte, 32)
	rand.Read(id[:])
	rand.Read(secret)
	m := meetMsg{Channel: channelName(ch), Pair: hex.EncodeToString(id[:]), Secret: secret}
	r.directs.Add(1)
	m.Addr = a
	c.home.events("meet", m)
	m.Addr = b
	go c.events("meet", m)
}

// newPlate gives a host a short name for the pairing code that it shows. The
// relay learns nothing else about the code.
func (r *Relay) newPlate(key string) (string, *wire.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.homes[key]
	if h == nil {
		return "", wire.Refuse("offline", "this machine is not connected to the relay")
	}
	now := time.Now()
	for p, x := range r.plates {
		if now.After(x.end) {
			delete(r.plates, p)
		}
	}
	if h.plate != "" && r.plates[h.plate].key == key {
		delete(r.plates, h.plate)
	}
	for range 100 {
		p := ident.NewPlate()
		if r.plates[p].key == "" {
			r.plates[p] = plate{key, now.Add(PlateFor)}
			h.plate = p
			return p, nil
		}
	}
	return "", wire.Refuse("too_many", "the relay has no free code")
}

func (r *Relay) tidy(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	var last int64
	tell := func() { // Counts only. Who talks to whom is nobody's business.
		r.mu.RLock()
		hosts, open := len(r.homes), len(r.channels)
		r.mu.RUnlock()
		p := r.passed.Load()
		r.conf.Logf("machines %d, connections %d (%d so far, %d offered a direct path), passed %d MB since the last line, dropped %d packets in all",
			hosts, open, r.opened.Load(), r.directs.Load(), (p-last)>>20, r.dropped.Load())
		last = p
	}
	defer tell()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		r.mu.Lock()
		for p, x := range r.plates {
			if now.After(x.end) {
				delete(r.plates, p)
			}
		}
		for k, e := range r.early {
			if now.Sub(e.at) > earlyFor {
				delete(r.early, k)
			}
		}
		for k, b := range r.asked {
			if b.full() {
				delete(r.asked, k)
			}
		}
		r.mu.Unlock()
		if n%60 == 0 || n == 1 {
			tell()
		}
	}
}

// bucket allows rate units per second, and burst at once.
type bucket struct {
	rate, burst int64
	mu          sync.Mutex
	left        float64
	at          time.Time
}

func (b *bucket) cap() float64 {
	if b.burst > 0 {
		return float64(b.burst)
	}
	return float64(b.rate) / 2 // half a second, as a router would keep
}

func (b *bucket) fill() {
	now := time.Now()
	if b.at.IsZero() {
		b.left = b.cap()
	} else {
		b.left = min(b.left+now.Sub(b.at).Seconds()*float64(b.rate), b.cap())
	}
	b.at = now
}

func (b *bucket) take(n int) bool {
	if b.rate == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fill(); b.left < float64(n) {
		return false
	}
	b.left -= float64(n)
	return true
}

func (b *bucket) full() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fill()
	return b.left >= b.cap()
}
