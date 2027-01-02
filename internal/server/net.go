package server

import (
	"crypto/rand"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/pipe"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	tunnelHold  = 10 * time.Minute // how long a tunnel waits for its client
	overHold    = 20 * time.Second // how long a finished one can still tell its client so
	maxTunnels  = 2048             // unfinished
	maxPeerTuns = 512              // of those, for one key
	maxIncoming = 64               // reverse connections nobody has picked up yet
)

type tunnel struct {
	peer, addr string
	ready      chan struct{}
	pipe       *pipe.Pipe
	over       bool // finished, so it no longer counts; guarded by tunnels.mu
}

type listener struct {
	peer string
	l    net.Listener
	in   chan wire.Incoming
	left time.Time // zero while a client is attached
	stop chan struct{}
}

type tunnels struct {
	mu   sync.Mutex
	m    map[string]*tunnel
	l    map[string]*listener
	open map[string]int // unfinished tunnels per key
	all  int
}

// add needs t.mu.
func (t *tunnels) add(key string, x *tunnel) bool {
	if t.all >= maxTunnels || t.open[x.peer] >= maxPeerTuns {
		return false
	}
	t.m[key] = x
	t.open[x.peer]++
	t.all++
	return true
}

// finish frees the tunnel's place. Needs t.mu.
func (t *tunnels) finish(x *tunnel) {
	if x.over {
		return
	}
	x.over = true
	t.all--
	if t.open[x.peer]--; t.open[x.peer] == 0 {
		delete(t.open, x.peer)
	}
}

// ended is called when a finished tunnel has told its client.
func (t *tunnels) ended(key string, x *tunnel) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x.over {
		return
	}
	t.finish(x)
	time.AfterFunc(overHold, func() { // the last confirmation may have been lost
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.m[key] == x {
			delete(t.m, key)
		}
	})
}

func (t *tunnels) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, x := range t.m {
		select {
		case <-x.ready:
		default:
			continue
		}
		at := x.pipe.Idle()
		if x.pipe.Over() != nil && !at.IsZero() {
			t.finish(x) // it ended while its client was away
		}
		if !at.IsZero() && time.Since(at) > tunnelHold {
			x.pipe.Close()
			t.finish(x)
			delete(t.m, k)
		}
	}
	for k, x := range t.l {
		if !x.left.IsZero() && time.Since(x.left) > tunnelHold {
			x.l.Close()
			delete(t.l, k)
		}
	}
}

// tunnel dials an address for the client, or resumes a connection it had.
func (s *Server) tunnel(st link.Stream, c *conn, a *authz, req *wire.Request, p *wire.TCPParams) *wire.Error {
	if !wire.ValidID(p.Conn) {
		return wire.Refuse("bad_request", "conn must be 16-64 characters of [A-Za-z0-9_-]")
	}
	// A replayed request must not take the connection away from its owner.
	if !s.ops.claim(a.peer, req) {
		return wire.Refuse("id_conflict", "tcp request ids are single-use")
	}
	key := a.peer + "\x00" + p.Conn
	s.tun.mu.Lock()
	t := s.tun.m[key]
	if t == nil {
		if p.Addr == "" || p.Recv != 0 || p.From != 0 {
			s.tun.mu.Unlock()
			return &wire.Error{Code: "no_such_conn", Message: "the host no longer holds this connection", Executed: wire.ExecUnknown, Retry: "never"}
		}
		if e := a.allowsAddr(p.Addr); e != nil {
			s.tun.mu.Unlock()
			return e
		}
		t = &tunnel{peer: a.peer, addr: p.Addr, ready: make(chan struct{})}
		if !s.tun.add(key, t) {
			s.tun.mu.Unlock()
			return wire.Refuse("too_many_connections", "this key has %d tunnels open, or the host %d", maxPeerTuns, maxTunnels)
		}
		s.tun.mu.Unlock()
		nc, err := net.DialTimeout("tcp", p.Addr, 10*time.Second)
		if err != nil {
			s.tun.mu.Lock()
			s.tun.finish(t)
			delete(s.tun.m, key)
			s.tun.mu.Unlock()
			close(t.ready)
			return wire.Refuse("connect_failed", "%v", err)
		}
		t.pipe = pipe.New(nc.(*net.TCPConn))
		close(t.ready)
	} else {
		s.tun.mu.Unlock()
		if e := a.allowsAddr(t.addr); e != nil {
			return e
		}
		<-t.ready
		if t.pipe == nil {
			return wire.Refuse("connect_failed", "could not connect to %s", t.addr)
		}
	}
	if err := (reply{st}).event("open", struct{}{}); err != nil {
		return nil
	}
	defer c.lease(req.Grant, func(a *authz) *wire.Error {
		if e := a.allowsOp("net"); e != nil {
			return e
		}
		return a.allowsAddr(t.addr)
	}, t.pipe.Close)()
	t.pipe.Attach(st, p.Recv)
	if t.pipe.Over() != nil {
		s.tun.ended(key, t)
	}
	return nil
}

// mayListen needs a key without net rules, since those only name what it may
// connect to.
func (a *authz) mayListen() *wire.Error {
	if e := a.allowsOp("net"); e != nil {
		return e
	}
	for _, c := range a.caps {
		if len(c.Net) > 0 {
			return wire.Refuse("forbidden", "a key with net rules may not listen on the host")
		}
	}
	return nil
}

// listen accepts connections on the host and announces them to the client,
// which picks each one up with a tcp request.
func (s *Server) listen(st link.Stream, c *conn, a *authz, req *wire.Request, p *wire.ListenParams) *wire.Error {
	gone := c.Context().Done()
	if !wire.ValidID(p.Listen) {
		return wire.Refuse("bad_request", "listen must be 16-64 characters of [A-Za-z0-9_-]")
	}
	if e := a.mayListen(); e != nil {
		return e
	}
	if !s.ops.claim(a.peer, req) {
		return wire.Refuse("id_conflict", "tcp.listen request ids are single-use")
	}
	key := a.peer + "\x00" + p.Listen
	s.tun.mu.Lock()
	x := s.tun.l[key]
	if x == nil {
		s.tun.mu.Unlock() // resolving the name may take a while
		l, err := net.Listen("tcp", p.Addr)
		if err != nil {
			return wire.Refuse("listen_failed", "%v", err)
		}
		s.tun.mu.Lock()
		if x = s.tun.l[key]; x != nil {
			l.Close() // the same request got here first over another connection
		} else {
			x = &listener{peer: a.peer, l: l, in: make(chan wire.Incoming, maxIncoming)}
			s.tun.l[key] = x
			go s.accept(x)
		}
	}
	if x.stop != nil {
		close(x.stop) // the same client on a connection it gave up on
	}
	stop := make(chan struct{})
	x.stop, x.left = stop, time.Time{}
	s.tun.mu.Unlock()

	over := make(chan struct{})
	go func() { // the client closing its side ends the listener
		defer close(over)
		wire.ReadFrame(st, 1)
	}()
	defer c.lease(req.Grant, (*authz).mayListen, func() {
		s.tun.mu.Lock()
		defer s.tun.mu.Unlock()
		if s.tun.l[key] == x {
			x.l.Close()
			delete(s.tun.l, key)
		}
		st.CancelRead()
		st.CancelWrite()
	})()
	r := reply{st}
	r.event("listening", wire.Listening{Addr: x.l.Addr().String()})
	defer func() {
		s.tun.mu.Lock()
		defer s.tun.mu.Unlock()
		if x.stop == stop {
			x.stop, x.left = nil, time.Now()
		}
	}()
	inbox := x.in
	for {
		select {
		case in := <-inbox:
			if r.event("incoming", in) != nil {
				select {
				case x.in <- in: // for the next attachment
				default:
				}
				inbox = nil // the cases below tell why the stream broke
			}
		case <-stop:
			return nil
		case <-gone:
			return nil
		case <-over:
			select {
			case <-gone: // the link failed; keep listening for its return
			case <-time.After(100 * time.Millisecond):
				s.tun.mu.Lock()
				if s.tun.l[key] == x && x.stop == stop {
					x.l.Close()
					delete(s.tun.l, key)
				}
				s.tun.mu.Unlock()
			}
			return nil
		}
	}
}

func (s *Server) accept(x *listener) {
	for {
		nc, err := x.l.Accept()
		if err != nil {
			return
		}
		id := newConnID()
		t := &tunnel{peer: x.peer, addr: x.l.Addr().String(), ready: closedChan(), pipe: pipe.New(nc.(*net.TCPConn))}
		s.tun.mu.Lock()
		ok := s.tun.add(x.peer+"\x00"+id, t)
		s.tun.mu.Unlock()
		if ok {
			select {
			case x.in <- wire.Incoming{Conn: id, From: nc.RemoteAddr().String()}:
				continue
			default:
			}
			s.tun.ended(x.peer+"\x00"+id, t)
		}
		t.pipe.Close()
	}
}

// listening returns the TCP ports programs of this user serve, lowest first.
func listening() []wire.Port {
	seen := map[int]bool{}
	out := []wire.Port{}
	for _, p := range scanPorts() {
		if !seen[p.Port] {
			seen[p.Port] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// visible hides ports the key cannot reach, and from a restricted key, which
// programs serve the others.
func (a *authz) visible(ps []wire.Port) []wire.Port {
	out := []wire.Port{}
	for _, p := range ps {
		ok, all := true, true
		for _, c := range a.caps {
			if len(c.Net) == 0 {
				continue
			}
			all = false
			n := strconv.Itoa(p.Port)
			ip := net.ParseIP(p.Addr)
			local := ip == nil || ip.IsLoopback() || ip.IsUnspecified()
			if !c.AllowsAddr(net.JoinHostPort(p.Addr, n)) && !(local && (c.AllowsAddr("localhost:"+n) || c.AllowsAddr("127.0.0.1:"+n))) {
				ok = false
			}
		}
		if !all {
			p.PID, p.Process = 0, ""
		}
		if ok {
			out = append(out, p)
		}
	}
	return out
}

func newConnID() string { return "r" + rand.Text() }
