// Package server implements the Access/0 host side.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/quic"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	opRetention    = 15 * time.Minute // must exceed 2x the freshness window
	strangerTime   = 10 * time.Second // to make one permitted request
	strangerAsks   = 16               // requests at once before that
	maxStrangers   = 256              // connections before that
	maxStrangersIP = 64               // of those, from one address
	refusalBurst   = 100              // refused strangers logged at once; then one per second
)

type Server struct {
	MaxJobs       int           // concurrent launches and running jobs, zero uses DefaultMaxJobs
	MaxOutput     int64         // bytes a job may spool before it is stopped
	AuditMetadata bool          // omit command arguments, scripts, paths and destinations from the audit log
	Recheck       time.Duration // how often open sessions are checked against the key file

	id    *ident.Identity
	state string
	home  string
	env   []string
	jobs  *jobTable
	ops   opCache
	tun   tunnels
	pairs pairGuard
	relay atomic.Pointer[ident.Address] // in use now, or empty

	strangers *link.Gate // connections that nobody let in yet

	fsMu      sync.Mutex // serializes check-then-rename
	snapshots readSnapshots

	auditMu sync.Mutex
	audit   *os.File
	refused struct { // strangers' refusals, so that they cannot fill the disk
		left   float64
		at     time.Time
		hidden int
	}
	quiet bool

	// Devices says who is on the tailnet. Tests replace it.
	Devices func(context.Context) (*tailnet.Net, error)
	netMu   sync.Mutex
	net     *tailnet.Net
	netAt   time.Time

	// Where says at which address machines on the same network can reach this
	// one. It may be nil, and must be quick.
	Where func() string
}

func New(state string, quiet bool) (*Server, error) {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	id, err := ident.LoadOrCreate(filepath.Join(state, "host_key"))
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	s := &Server{MaxOutput: 1 << 30, Recheck: 5 * time.Second, id: id, state: state, home: home, quiet: quiet, Devices: tailnet.Read,
		strangers: link.NewGate(maxStrangers, maxStrangersIP)}
	s.ops.m = map[string]*opEntry{}
	s.tun.m, s.tun.l, s.tun.open = map[string]*tunnel{}, map[string]*listener{}, map[string]int{}
	if s.jobs, err = loadJobs(filepath.Join(state, "jobs")); err != nil {
		return nil, err
	}
	s.audit, err = os.OpenFile(filepath.Join(state, "audit.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	s.env = loginEnv()
	return s, nil
}

// Close releases files. Call it after Serve returns. Running jobs go on.
func (s *Server) Close() error { s.auditMu.Lock(); defer s.auditMu.Unlock(); return s.audit.Close() }

func (s *Server) Key() string      { return s.id.Pub }
func (s *Server) authPath() string { return filepath.Join(s.state, "authorized.json") }
func (s *Server) logf(f string, a ...any) {
	if !s.quiet {
		log.Printf(f, a...)
	}
}

// Serve answers on a UDP socket and, where UDP is blocked, on a TCP listener.
// Either may be nil.
func (s *Server) Serve(ctx context.Context, pc net.PacketConn, tl net.Listener) error {
	go s.tidy(ctx)
	errs := make(chan error, 2)
	n := 0
	if pc != nil {
		n++
		go func() { errs <- s.serveQUIC(ctx, pc) }()
	}
	if tl != nil {
		n++
		go func() { errs <- s.serveTCP(ctx, tl) }()
	}
	var first error
	for range n {
		if err := <-errs; err != nil && ctx.Err() == nil && first == nil {
			first = err
			break
		}
	}
	return first
}

func (s *Server) tidy(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.tun.sweep()
		s.snapshots.expire(time.Now())
		s.jobs.sweep()
		if i%10 == 0 {
			s.jobs.gc()
			s.ops.gc()
		}
	}
}

// resetKey differs for each port. With one key for two of them, anybody could
// have one port write a reset for a connection on the other.
func (s *Server) resetKey(port string) *quic.StatelessResetKey {
	k := quic.StatelessResetKey(sha256.Sum256(append([]byte("access-reset-v0\x00"+port), s.id.Priv.Seed()...)))
	return &k
}

func (s *Server) serveQUIC(ctx context.Context, pc net.PacketConn) error {
	// With the reset key, clients notice a restarted server at once.
	tr := &quic.Transport{Conn: pc, StatelessResetKey: s.resetKey("")}
	s.strangers.Guard(tr, nil)
	defer tr.Close()
	ln, err := tr.ListenEarly(ident.ServerTLS(s.id), link.QUICConfig(true))
	if err != nil {
		return err
	}
	defer ln.Close()
	go s.answerWho(ctx, tr)
	for {
		c, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.serveClient(ctx, link.QUIC(c, nil), func(c link.Conn) { link.Admit(c) })
	}
}

func (s *Server) serveTCP(ctx context.Context, tl net.Listener) error {
	defer context.AfterFunc(ctx, func() { tl.Close() })()
	conf := ident.ServerTLS(s.id)
	conf.SessionTicketsDisabled = true // they save no round trip here
	for {
		nc, err := tl.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) { // out of descriptors, or the client hung up
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		leave := s.strangers.Enter(nc.RemoteAddr())
		if leave == nil {
			nc.Close()
			continue
		}
		go func() {
			defer leave()
			tc := tls.Server(nc, conf)
			hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := tc.HandshakeContext(hctx)
			cancel()
			if err != nil {
				nc.Close()
				return
			}
			s.serveClient(ctx, link.Mux(tc, false), func(c link.Conn) { leave(); link.Admit(c) })
		}()
	}
}

// conn is one client connection and the terminals it is showing.
type conn struct {
	link.Conn
	from  netip.Addr    // where the client is, as far as the network can tell
	known chan struct{} // closed once it has made a permitted request
	admit func()

	mu     sync.Mutex
	live   map[uint64]*attachment
	leases map[*lease]bool
}

// lease is an operation that goes on after its request was allowed.
type lease struct {
	grant string
	check func(*authz) *wire.Error
	end   func()
}

// lease ends an operation once its key would no longer be allowed to start it.
// The client asks again and gets the reason.
func (c *conn) lease(grant string, check func(*authz) *wire.Error, end func()) (release func()) {
	l := &lease{grant, check, end}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leases[l] = true
	return func() { c.mu.Lock(); defer c.mu.Unlock(); delete(c.leases, l) }
}

func (s *Server) recheck(c *conn, peer string) {
	t := time.NewTicker(s.Recheck)
	defer t.Stop()
	for {
		select {
		case <-c.Context().Done():
			return
		case <-t.C:
		}
		c.mu.Lock()
		ls := make([]*lease, 0, len(c.leases))
		for l := range c.leases {
			ls = append(ls, l)
		}
		c.mu.Unlock()
		type answer struct {
			a *authz
			e *wire.Error
		}
		seen := map[string]answer{}
		for _, l := range ls {
			x, ok := seen[l.grant]
			if !ok {
				x.a, x.e = s.authorize(peer, l.grant, c.from)
				seen[l.grant] = x
			}
			if x.e != nil || l.check(x.a) != nil {
				l.end()
			}
		}
	}
}

func (c *conn) attach(a *attachment) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live[a.tag] != nil {
		return false
	}
	c.live[a.tag] = a
	return true
}

func (c *conn) detach(a *attachment) { c.mu.Lock(); defer c.mu.Unlock(); delete(c.live, a.tag) }

// datagrams answers pings and collects frame confirmations.
func (c *conn) datagrams(ctx context.Context) {
	for {
		b, err := c.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		switch {
		case len(b) > 0 && len(b) <= 64 && b[0] == wire.DPing:
			b = append([]byte{wire.DPong}, b[1:]...)
			c.SendDatagram(b)
		case len(b) == 17 && b[0] == wire.DAck:
			c.mu.Lock()
			a := c.live[binary.BigEndian.Uint64(b[1:])]
			c.mu.Unlock()
			if a != nil {
				a.ack(binary.BigEndian.Uint64(b[9:]))
			}
		case len(b) >= 17 && b[0] == wire.DKeys:
			c.mu.Lock()
			a := c.live[binary.BigEndian.Uint64(b[1:])]
			c.mu.Unlock()
			if a != nil {
				a.keys(int64(binary.BigEndian.Uint64(b[9:])), b[17:])
				c.SendDatagram([]byte{wire.DPong})
			}
		}
	}
}

// serveClient answers one client. It calls admit after the first request that is
// permitted.
func (s *Server) serveClient(ctx context.Context, lc link.Conn, admit func(link.Conn)) {
	known := make(chan struct{})
	c := &conn{Conn: lc, known: known, admit: sync.OnceFunc(func() { close(known); admit(lc) }), from: address(lc.RemoteAddr()), live: map[uint64]*attachment{}, leases: map[*lease]bool{}}
	defer c.CloseWithError(0, "")
	// A resumed session already names its client key. A fresh one must finish the
	// handshake first, because until then the client has proved nothing.
	if cs := c.TLS(); !cs.DidResume || len(cs.PeerCertificates) == 0 {
		select {
		case <-c.HandshakeComplete():
		case <-c.Context().Done():
			return
		}
	}
	peer, err := ident.PeerKey(c.TLS())
	if err != nil {
		return
	}
	// Anyone can connect. Only a permitted request earns the right to stay.
	defer time.AfterFunc(strangerTime, func() {
		select {
		case <-known:
		default:
			c.CloseWithError(1, "no permitted request")
		}
	}).Stop()
	go c.datagrams(ctx)
	go s.recheck(c, peer)
	few := make(chan struct{}, strangerAsks)
	for {
		st, err := c.Accept(ctx)
		if err != nil {
			return
		}
		held := false
		select {
		case <-known:
		default:
			select {
			case few <- struct{}{}:
				held = true
			case <-known:
			case <-c.Context().Done():
				return
			}
		}
		go func() {
			s.serveStream(st, c, peer)
			if held {
				<-few
			}
		}()
	}
}

type reply struct{ st link.Stream }

func (r reply) event(typ string, v any) error {
	b, err := wire.Marshal(v)
	if err != nil {
		return err
	}
	return wire.WriteJSON(r.st, wire.FEvent, wire.Event{Type: typ, Result: b})
}

func (r reply) fail(e *wire.Error) error {
	return wire.WriteJSON(r.st, wire.FEvent, wire.Event{Type: "error", Error: e})
}

func (s *Server) serveStream(st link.Stream, c *conn, peer string) {
	defer st.CancelRead()
	defer st.Close()
	r := reply{st}
	st.SetReadDeadline(time.Now().Add(10 * time.Second))
	limit := wire.MaxRequest
	if f, err := LoadAuth(s.authPath()); err != nil || f.find(peer, time.Now()) == nil {
		limit = wire.MaxStrangerRequest
	}
	typ, b, err := wire.ReadFrame(st, limit)
	if err != nil {
		return
	}
	st.SetReadDeadline(time.Time{})
	var req wire.Request
	if typ != wire.FRequest || json.Unmarshal(b, &req) != nil {
		r.fail(wire.Refuse("bad_request", "first frame must be a JSON request"))
		return
	}
	if req.Op == "pair" { // from someone we do not know, by design
		v, e := s.pair(c, peer, &req)
		if e != nil {
			s.record(peer, nil, &req, e)
			r.fail(e)
			return
		}
		s.record(peer, &authz{name: "paired now"}, &req, nil)
		r.event("result", v)
		return
	}
	a, e := s.admit(peer, c.from, &req)
	if req.Op == "join" && e != nil && e.Code == "join" {
		if e = s.join(c, peer, &req); e == nil {
			a, e = s.admit(peer, c.from, &req)
		}
	}
	s.record(peer, a, &req, e) // before acting, so a crash cannot hide a command
	if e == nil {
		c.admit()
		if e = s.dispatch(st, c, a, &req); e != nil {
			s.record(peer, a, &req, e)
		}
	}
	if e != nil {
		r.fail(e)
	}
}

func (s *Server) admit(peer string, from netip.Addr, req *wire.Request) (*authz, *wire.Error) {
	a, e := s.authorize(peer, req.Grant, from)
	if e != nil {
		return nil, e
	}
	return a, wellFormed(req)
}

func wellFormed(req *wire.Request) *wire.Error {
	if req.V != wire.Version {
		return wire.Refuse("bad_version", "server speaks version %d", wire.Version)
	}
	if !wire.ValidID(req.ID) {
		return wire.Refuse("bad_request", "id must be 16-64 characters of [A-Za-z0-9_-]")
	}
	// Bounds how long a captured 0-RTT packet stays useful. Dedupe records
	// outlive this window, so a replay is either a duplicate or stale.
	now := time.Now().UnixMilli()
	if d := now - req.TS; d > wire.FreshnessMs || d < -wire.FreshnessMs {
		return wire.Refuse("stale", "request time differs from server time (%d) by %d ms", now, d)
	}
	return nil
}

func (s *Server) dispatch(st link.Stream, c *conn, a *authz, req *wire.Request) *wire.Error {
	r := reply{st}
	params := func(v any) *wire.Error {
		if len(req.Params) == 0 {
			return nil
		}
		if err := ident.StrictJSON(req.Params, v); err != nil {
			return wire.Refuse("bad_request", "params: %v", err)
		}
		return nil
	}
	switch {
	case req.Op == "info":
		r.event("result", s.info(a))
		return nil

	case req.Op == "capacity":
		if !a.admin() {
			return wire.Refuse("forbidden", "capacity requires unrestricted access")
		}
		if e := params(&struct{}{}); e != nil {
			return e
		}
		r.event("result", s.capacity())
		return nil

	case req.Op == "join": // done already
		r.event("result", struct{}{})
		return nil

	case req.Op == "exec":
		var p wire.ExecParams
		if e := params(&p); e != nil {
			return e
		}
		return s.exec(st, c, a, req, &p)

	case req.Op == "job.live":
		if e := a.allowsOp("exec"); e != nil {
			return e
		}
		var p wire.LiveParams
		if e := params(&p); e != nil {
			return e
		}
		return s.live(st, c, a, req, &p)

	case req.Op == "tcp" || strings.HasPrefix(req.Op, "tcp."):
		if e := a.allowsOp("net"); e != nil {
			return e
		}
		switch req.Op {
		case "tcp":
			var p wire.TCPParams
			if e := params(&p); e != nil {
				return e
			}
			return s.tunnel(st, c, a, req, &p)
		case "tcp.listen":
			var p wire.ListenParams
			if e := params(&p); e != nil {
				return e
			}
			return s.listen(st, c, a, req, &p)
		case "tcp.ports":
			r.event("result", a.visible(listening()))
			return nil
		}

	case req.Op == "job.observe":
		if e := a.allowsOp("job.observe"); e != nil {
			return e
		}
		var p wire.ObserveParams
		if e := params(&p); e != nil {
			return e
		}
		return s.observe(r, a, p.Job)

	case req.Op == "job.share" || req.Op == "job.unshare":
		if e := a.allowsOp("exec"); e != nil {
			return e
		}
		var p wire.ShareParams
		if e := params(&p); e != nil {
			return e
		}
		return s.share(r, a, req, p)

	case strings.HasPrefix(req.Op, "job."):
		if e := a.allowsOp("exec"); e != nil {
			return e
		}
		var p wire.JobParams
		if e := params(&p); e != nil {
			return e
		}
		return s.jobOp(st, c, a, req, &p)

	case strings.HasPrefix(req.Op, "fs."):
		var p wire.FSParams
		if e := params(&p); e != nil {
			return e
		}
		return s.fsOp(st, a, req, &p)
	}
	return wire.Refuse("unknown_op", "no operation %q", req.Op)
}

func (s *Server) abs(p string) (string, *wire.Error) {
	if p == "" || p == "~" {
		return s.home, nil
	}
	if len(p) > 1 && p[0] == '~' && os.IsPathSeparator(p[1]) {
		p = filepath.Join(s.home, p[2:])
	}
	if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) {
		return "", wire.Refuse("bad_request", "path %q must be absolute or start with ~/", p)
	}
	return filepath.Clean(p), nil
}

// prepare completes exec parameters and checks them against the caller's rights.
func (s *Server) prepare(a *authz, p *wire.ExecParams) *wire.Error {
	if tag := p.StdinTag; tag != "" && (!p.Stdin || len(tag) != sha256.Size*2 || strings.Trim(tag, "0123456789abcdef") != "") {
		return wire.Refuse("bad_request", "stdin_tag requires stdin and a lowercase SHA-256 digest")
	}
	switch {
	case p.Script != "" && len(p.Argv) > 0:
		return wire.Refuse("bad_request", "give argv or script, not both")
	case p.Script != "":
		p.Argv = scriptArgv(p.Script, s.env)
	case len(p.Argv) == 0 && p.PTY != nil:
		p.Argv = shellArgv(userShell())
	case len(p.Argv) == 0 || p.Argv[0] == "":
		return wire.Refuse("bad_request", "argv is empty")
	}
	for _, x := range p.Argv {
		if strings.ContainsRune(x, 0) {
			return wire.Refuse("bad_request", "argv contains a NUL byte")
		}
	}
	if p.PTY != nil {
		if p.PTY.Cols == 0 || p.PTY.Rows == 0 {
			p.PTY.Cols, p.PTY.Rows = 80, 24
		}
		clampSize(p.PTY)
	}
	var e *wire.Error
	if p.Cwd, e = s.abs(p.Cwd); e != nil {
		return e
	}
	return a.allowsExec(p)
}

func (s *Server) exec(st link.Stream, c *conn, a *authz, req *wire.Request, p *wire.ExecParams) *wire.Error {
	gone := c.Context().Done()
	if e := s.prepare(a, p); e != nil {
		return e
	}
	j, replayed, e := s.startJob(a, req.ID, req.Params, p)
	if e != nil {
		return e
	}
	r := reply{st}
	if p.Stream {
		sum := j.summary()
		sum.Replayed = replayed
		r.event("started", sum)
	}
	defer c.lease(req.Grant, func(a *authz) *wire.Error { return a.allowsJob(j) }, func() { st.CancelRead(); st.CancelWrite() })()
	fed := make(chan struct{})
	if !replayed && (p.Stream || p.Stdin) {
		go func() {
			defer close(fed)
			j.feed(st, p.Stdin && p.PTY == nil)
		}()
	} else {
		close(fed)
	}
	if p.Stream {
		return s.stream(r, j, 0, 0, gone)
	}
	// The wait clock starts once stdin is complete. Returning earlier would close
	// the stream under an upload and abort the job.
	select {
	case <-fed:
	case <-j.done:
	case <-gone:
	}
	return s.report(r, j, p.View, replayed, gone)
}

// feed applies client frames to the job. If piped stdin breaks off before its
// FIN, the job is stopped: a truncated input must not look like a complete one.
func (j *job) feed(st io.Reader, piped bool) {
	for {
		typ, b, err := wire.ReadFrame(st, wire.MaxFrame)
		if err != nil {
			if piped {
				if errors.Is(err, io.EOF) {
					j.stdin.Close()
				} else {
					j.stop("stdin_aborted")
				}
			}
			return
		}
		switch typ {
		case wire.FStdin:
			if j.stdin != nil {
				j.stdin.Write(b) // EPIPE just means the job stopped reading
			}
		case wire.FControl:
			var c wire.Control
			if json.Unmarshal(b, &c) != nil {
				continue
			}
			if c.Resize != nil && j.screen != nil {
				j.screen.resize(*c.Resize)
			} else if c.Resize != nil && j.tty != nil {
				clampSize(c.Resize)
				j.tty.resize(c.Resize)
			}
			if c.Signal != "" {
				if sig, e := parseSignal(c.Signal); e == nil {
					j.signal(sig, "")
				}
			}
		}
	}
}

func (s *Server) stream(r reply, j *job, offOut, offErr int64, gone <-chan struct{}) *wire.Error {
	if j.follow(r.st, offOut, offErr, gone) == nil {
		r.event("exit", j.summary())
	}
	return nil
}

func (s *Server) report(r reply, j *job, v wire.View, replayed bool, gone <-chan struct{}) *wire.Error {
	j.wait(v.WaitMs, gone)
	res, err := j.result(v)
	if err != nil {
		return &wire.Error{Code: "internal", Message: err.Error(), Executed: wire.ExecYes, Retry: "same_id", Job: j.meta.Job}
	}
	res.Replayed = replayed
	r.event("result", res)
	return nil
}

func (s *Server) jobOp(st link.Stream, c *conn, a *authz, req *wire.Request, p *wire.JobParams) *wire.Error {
	gone := c.Context().Done()
	r := reply{st}
	if req.Op == "job.list" {
		r.event("result", s.jobs.list(a))
		return nil
	}
	j, e := s.jobs.get(p.Job, a)
	if e != nil {
		return e
	}
	if j.meta.StartErr != nil {
		return j.meta.StartErr
	}
	switch req.Op {
	case "job.wait":
		return s.report(r, j, p.View, false, gone)

	case "job.attach":
		// Attach can carry keystrokes and signals in 0-RTT data, so its id is
		// single-use. Otherwise a replayed packet would type them again.
		if !s.ops.claim(a.peer, req) {
			return wire.Refuse("id_conflict", "job.attach ids are single-use")
		}
		if e := a.allowsJob(j); e != nil {
			return e
		}
		defer c.lease(req.Grant, func(a *authz) *wire.Error { return a.allowsJob(j) }, func() { st.CancelRead(); st.CancelWrite() })()
		go j.feed(st, false)
		r.event("started", j.summary())
		return s.stream(r, j, max(p.OffsetOut, 0), max(p.OffsetErr, 0), gone)

	case "job.signal":
		sig, e := parseSignal(p.Signal)
		if e != nil {
			return e
		}
		v, e := s.ops.do(a.peer, req, func() (any, *wire.Error) {
			if !j.signal(sig, "killed") {
				return nil, wire.Refuse("not_running", "job %s is not running", p.Job)
			}
			return j.summary(), nil
		})
		if e != nil {
			return e
		}
		r.event("result", v)
		return nil

	case "job.screen", "job.input", "job.image":
		return s.screenOp(st, gone, a, req, j, p)

	case "job.read":
		if p.Stream == "" {
			p.Stream = "stdout"
		}
		if p.Stream != "stdout" && p.Stream != "stderr" {
			return wire.Refuse("bad_request", "stream must be stdout or stderr")
		}
		f, err := os.Open(filepath.Join(j.dir, p.Stream))
		if err != nil {
			return fsErr(err)
		}
		defer f.Close()
		size := j.size(p.Stream)
		off := min(max(p.Offset, 0), size)
		n := size - off
		if p.Limit > 0 {
			n = min(n, p.Limit)
		}
		r.event("result", wire.ReadResult{Size: size, Offset: off, Length: n, State: j.summary().State})
		sendBody(st, io.NewSectionReader(f, off, n), n)
		return nil
	}
	return wire.Refuse("unknown_op", "no operation %q", req.Op)
}

// sendBody sends exactly n bytes or resets the stream, never a short body that
// looks complete.
func sendBody(st link.Stream, src io.Reader, n int64) {
	buf := make([]byte, 64<<10)
	for n > 0 {
		k, err := src.Read(buf[:min(int64(len(buf)), n)])
		if k > 0 {
			if wire.WriteFrame(st, wire.FData, buf[:k]) != nil {
				return
			}
			n -= int64(k)
		}
		if err != nil && n > 0 {
			st.CancelWrite()
			return
		}
	}
}

// bodyReader reads FData frames until the stream's FIN.
type bodyReader struct {
	st  io.Reader
	buf []byte
}

func (b *bodyReader) Read(p []byte) (int, error) {
	for len(b.buf) == 0 {
		typ, f, err := wire.ReadFrame(b.st, wire.MaxFrame)
		if err != nil {
			return 0, err
		}
		if typ != wire.FData {
			return 0, errors.New("expected a data frame")
		}
		b.buf = f
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	return n, nil
}

func (s *Server) fsOp(st link.Stream, a *authz, req *wire.Request, p *wire.FSParams) *wire.Error {
	r := reply{st}
	if p.Snapshot != "" && req.Op != "fs.read" {
		return wire.Refuse("bad_request", "snapshot is only for fs.read")
	}
	need := "fs.read"
	if req.Op == "fs.write" || req.Op == "fs.edit" || req.Op == "fs.mkdir" {
		need = "fs.write"
	}
	if e := a.allowsOp(need); e != nil {
		return e
	}
	var e *wire.Error
	if p.Path == "" {
		return wire.Refuse("bad_request", "path is empty")
	}
	if p.Path, e = s.abs(p.Path); e != nil {
		return e
	}
	v, e := a.openView(p.Path)
	if e != nil {
		return e
	}
	defer v.close()

	var out any
	switch req.Op {
	case "fs.stat":
		out, e = s.fsStat(v, p.Path)
	case "fs.list":
		out, e = s.fsList(v, p.Path, p.Offset, p.Limit)
	case "fs.mkdir":
		out, e = s.fsMkdir(v, p.Path)
	case "fs.read":
		res, body, done, e := s.fsRead(v, a.peer, p)
		if e != nil {
			return e
		}
		defer done()
		r.event("result", res)
		sendBody(st, body, res.Length)
		return nil
	case "fs.edit":
		out, e = s.ops.do(a.peer, req, func() (any, *wire.Error) { return wrap(s.fsEdit(v, p)) })
	case "fs.write":
		var tmp *staged
		if tmp, e = s.stage(v, p, &bodyReader{st: st}); e != nil {
			return e
		}
		defer tmp.discard() // a no-op once renamed
		if tmp.size != p.Size || p.SHA256 != "" && tmp.sha != p.SHA256 {
			e := wire.Refuse("body_mismatch", "body does not match the declared size and sha256")
			e.Retry = "same_id"
			return e
		}
		out, e = s.ops.do(a.peer, req, func() (any, *wire.Error) {
			s.fsMu.Lock()
			defer s.fsMu.Unlock()
			return wrap(s.commit(tmp, p))
		})
	default:
		return wire.Refuse("unknown_op", "no operation %q", req.Op)
	}
	if e != nil {
		return e
	}
	r.event("result", out)
	return nil
}

func wrap(r *wire.FSResult, e *wire.Error) (any, *wire.Error) { return r, e }

// opCache makes short mutating operations run at most once per request id.
type opCache struct {
	mu sync.Mutex
	m  map[string]*opEntry
}

type opEntry struct {
	hash [32]byte
	at   time.Time
	done chan struct{}
	v    any
	e    *wire.Error
}

func (c *opCache) do(peer string, req *wire.Request, f func() (any, *wire.Error)) (any, *wire.Error) {
	key := peer + "\x00" + req.ID
	hash := sha256.Sum256(append([]byte(req.Op+"\x00"), req.Params...))
	c.mu.Lock()
	if x := c.m[key]; x != nil {
		c.mu.Unlock()
		if x.hash != hash {
			return nil, wire.Refuse("id_conflict", "request id was already used with different params")
		}
		<-x.done
		return x.v, x.e
	}
	x := &opEntry{hash: hash, at: time.Now(), done: make(chan struct{})}
	c.m[key] = x
	c.mu.Unlock()
	defer close(x.done)
	x.v, x.e = f()
	return x.v, x.e
}

// claim reports whether this is the first use of the request id.
func (c *opCache) claim(peer string, req *wire.Request) bool {
	key := peer + "\x00" + req.ID
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m[key] != nil {
		return false
	}
	c.m[key] = &opEntry{at: time.Now(), done: closedChan()}
	return true
}

func (c *opCache) gc() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, x := range c.m {
		if time.Since(x.at) > opRetention {
			delete(c.m, k)
		}
	}
}

func (s *Server) info(a *authz) *wire.Info {
	host, _ := os.Hostname()
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	return &wire.Info{Version: wire.Software, Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH,
		User: name, Home: s.home, Shell: userShell(), Time: time.Now().UnixMilli(),
		Principal: a.peer, Caps: a.caps, Reach: s.reach(),
		Features: []string{"exec.stdin_tag", "fs.read.snapshot", "capacity", "job.observe"},
		Limits: &wire.Limits{MaxRunning: s.jobLimit(), JobRetentionMs: jobRetention.Milliseconds(),
			SnapshotBytes: hashLimit, SnapshotTTLMS: snapshotLife.Milliseconds()}}
}

// record appends one audit line per request. Env values and file contents are
// left out. Arguments are logged as sent unless AuditMetadata is set.
func (s *Server) record(peer string, a *authz, req *wire.Request, e *wire.Error) {
	short := func(s string) string { return strings.ToValidUTF8(s[:min(len(s), 64)], "") }
	line := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "peer": peer, "op": short(req.Op), "id": short(req.ID)}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if a == nil {
		r, now := &s.refused, time.Now()
		r.left = min(r.left+now.Sub(r.at).Seconds(), refusalBurst)
		r.at = now
		if r.left < 1 {
			r.hidden++
			return
		}
		r.left--
		if r.hidden > 0 {
			line["unlogged"], r.hidden = r.hidden, 0 // refusals since the last line
		}
	}
	if a != nil {
		line["name"] = a.name
		if a.via != "" {
			line["via"] = a.via
		}
		var p struct {
			Argv   []string `json:"argv"`
			Path   string   `json:"path"`
			Job    string   `json:"job"`
			Reader string   `json:"reader"`
			TTLms  int64    `json:"ttl_ms"`
			Addr   string   `json:"addr"`

			Script  string          `json:"script"`
			StartID string          `json:"start_id"`
			Start   json.RawMessage `json:"start"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			if req.Op == "job.share" || req.Op == "job.unshare" {
				if key, err := ident.Parse(p.Reader); err == nil {
					line["reader"] = ident.Format(key)
				}
				if p.TTLms != 0 {
					line["ttl_ms"] = p.TTLms
				}
			}
			id := req.ID
			if len(p.Start) > 0 {
				id = p.StartID
				json.Unmarshal(p.Start, &p)
				if p.Argv == nil && p.Script == "" {
					line["shell"] = true
				}
			}
			if req.Op == "exec" || len(p.Start) > 0 {
				line["job"] = wire.JobID(peer, id)
			} else if p.Job != "" {
				line["job"] = p.Job
			}
			if !s.AuditMetadata {
				if p.Script != "" {
					line["script"] = p.Script
				}
				if p.Addr != "" {
					line["addr"] = p.Addr
				}
				if p.Argv != nil {
					line["argv"] = p.Argv
				}
				if p.Path != "" {
					line["path"] = p.Path
				}
			}
		}
	}
	if e != nil {
		line["error"] = e.Code
	}
	b, err := wire.Marshal(line)
	if err != nil {
		return
	}
	s.audit.Write(append(b, '\n'))
}

func sortEntries(e []fs.DirEntry) {
	sort.Slice(e, func(i, j int) bool { return e[i].Name() < e[j].Name() })
}
