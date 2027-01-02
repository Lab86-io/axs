package link

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The TCP multiplexer. Each record is type(1) stream(4) length(4) payload.
const (
	mOpen   byte = iota + 1 // always first, so empty streams exist
	mData                   // payload bytes
	mFin                    // clean end of the sender's side
	mReset                  // sender abandoned its side
	mStop                   // receiver no longer wants data
	mWindow                 // 4-byte credit
	mGram                   // datagram, stream 0
	mPing                   // 8-byte time, stream 0
	mPong

	window    = 1 << 20
	maxRecord = 16 << 10 // small, so streams interleave fairly
	maxOpen   = 512

	strangerBytes = 128 << 10
)

var errClosed = errors.New("connection closed")

type muxConn struct {
	nc     net.Conn
	client bool
	ctx    context.Context
	cancel context.CancelCauseFunc

	wmu sync.Mutex // serializes records
	omu sync.Mutex // serializes opening streams

	mu      sync.Mutex
	streams map[uint32]*muxStream
	next    uint32
	last    uint32 // highest stream the peer opened
	accept  chan *muxStream
	grams   chan []byte
	pongs   chan []byte // one slot: a peer that floods pings gets few answers
	rtt     atomic.Int64
	sent    atomic.Uint64
	recv    atomic.Uint64

	most   int         // streams at once
	keep   int64       // a stranger's unread bytes; then the read loop waits
	free   atomic.Bool // no stranger
	unread atomic.Int64
	stirs  chan struct{} // one slot: something changed for a read loop that waits
}

// Mux runs the multiplexer over a connection whose TLS handshake is complete. A
// server keeps little for a client until it calls Admit.
func Mux(nc net.Conn, client bool) Conn { return mux(nc, client, 2*maxOpen, strangerBytes) }

// SmallMux is Mux for a server whose clients all stay strangers.
func SmallMux(nc net.Conn, streams int, bytes int64) Conn { return mux(nc, false, streams, bytes) }

func mux(nc net.Conn, client bool, most int, keep int64) Conn {
	c := &muxConn{nc: nc, client: client, most: most, keep: keep, streams: map[uint32]*muxStream{},
		accept: make(chan *muxStream, maxOpen), grams: make(chan []byte, 64), pongs: make(chan []byte, 1), stirs: make(chan struct{}, 1)}
	c.free.Store(client)
	c.ctx, c.cancel = context.WithCancelCause(context.Background())
	if client {
		c.next = 1
	} else {
		c.next = 2
	}
	go c.readLoop()
	go c.pingLoop()
	return c
}

func (c *muxConn) record(typ byte, id uint32, p []byte) error {
	b := make([]byte, 9+len(p))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], id)
	binary.BigEndian.PutUint32(b[5:], uint32(len(p)))
	copy(b[9:], p)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.nc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	n, err := c.nc.Write(b)
	c.sent.Add(uint64(n))
	if err != nil {
		c.fail(err)
	}
	return err
}

func (c *muxConn) fail(err error) {
	c.cancel(err)
	c.nc.Close()
	c.mu.Lock()
	ss := c.streams
	c.streams = map[uint32]*muxStream{}
	c.mu.Unlock()
	for _, s := range ss {
		s.mu.Lock()
		if s.connErr == nil {
			s.connErr = err
		}
		s.cond.Broadcast()
		s.mu.Unlock()
	}
}

func (c *muxConn) pingLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	ping := func() { c.record(mPing, 0, binary.BigEndian.AppendUint64(nil, uint64(time.Now().UnixNano()))) }
	ping()
	for {
		select {
		case <-t.C:
			ping()
		case p := <-c.pongs:
			c.record(mPong, 0, p)
		case <-c.ctx.Done():
			return
		}
	}
}

// stir wakes the read loop if it waits.
func (c *muxConn) stir() {
	select {
	case c.stirs <- struct{}{}:
	default:
	}
}

func (c *muxConn) readLoop() {
	var h [9]byte
	for {
		for !c.free.Load() && c.unread.Load() > c.keep {
			select {
			case <-c.stirs:
			case <-c.ctx.Done():
				return
			}
		}
		c.nc.SetReadDeadline(time.Now().Add(30 * time.Second))
		if _, err := io.ReadFull(c.nc, h[:]); err != nil {
			c.fail(noEOF(err))
			return
		}
		typ, id, n := h[0], binary.BigEndian.Uint32(h[1:]), binary.BigEndian.Uint32(h[5:])
		if n > maxRecord {
			c.fail(errors.New("oversized record"))
			return
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.nc, p); err != nil {
			c.fail(noEOF(err))
			return
		}
		c.recv.Add(uint64(9 + n))
		if err := c.handle(typ, id, p); err != nil {
			c.fail(err)
			return
		}
	}
}

func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *muxConn) handle(typ byte, id uint32, p []byte) error {
	switch typ {
	case mGram:
		select {
		case c.grams <- p:
		default: // a full queue drops, as UDP would
		}
		return nil
	case mPing:
		if len(p) != 8 {
			return errors.New("bad ping")
		}
		select {
		case c.pongs <- p:
		default:
		}
		return nil
	case mPong:
		if len(p) == 8 {
			c.rtt.Store(time.Now().UnixNano() - int64(binary.BigEndian.Uint64(p)))
		}
		return nil
	}
	c.mu.Lock()
	s := c.streams[id]
	if s == nil && typ == mOpen {
		if (id%2 == 1) == c.client || id <= c.last {
			c.mu.Unlock()
			return errors.New("bad stream id")
		}
		if len(c.streams) >= c.most {
			c.mu.Unlock()
			return errors.New("too many streams")
		}
		c.last = id
		s = c.newStream(id)
		c.mu.Unlock()
		select {
		case c.accept <- s:
		default:
			return errors.New("too many pending streams")
		}
		return nil
	}
	c.mu.Unlock()
	if s == nil {
		return nil // late record for a finished stream
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch typ {
	case mData:
		if s.fin || s.reset {
			return errors.New("data after end of stream")
		}
		if len(s.buf)+len(p) > window {
			return errors.New("peer ignored flow control")
		}
		if !s.stopped {
			s.buf = append(s.buf, p...)
			c.unread.Add(int64(len(p)))
		}
	case mFin:
		s.fin = true
	case mReset:
		s.reset = true
	case mStop:
		s.stop = true
	case mWindow:
		if len(p) != 4 {
			return errors.New("bad window record")
		}
		s.credit += int(binary.BigEndian.Uint32(p))
	default:
		return errors.New("unknown record")
	}
	s.cond.Broadcast()
	s.reapLocked()
	return nil
}

// newStream needs c.mu.
func (c *muxConn) newStream(id uint32) *muxStream {
	s := &muxStream{c: c, id: id, credit: window}
	s.cond = sync.NewCond(&s.mu)
	c.streams[id] = s
	return s
}

func (c *muxConn) Open(ctx context.Context) (Stream, error) {
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return nil, context.Cause(c.ctx)
	}
	c.mu.Unlock()
	// Ids must reach the peer in order, so allocation and send go together. This
	// must not hold c.mu: the read loop needs it to keep draining the socket.
	c.omu.Lock()
	defer c.omu.Unlock()
	c.mu.Lock()
	id := c.next
	c.next += 2
	s := c.newStream(id)
	c.mu.Unlock()
	return s, s.open()
}

func (c *muxConn) Accept(ctx context.Context) (Stream, error) {
	select {
	case s := <-c.accept:
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, context.Cause(c.ctx)
	}
}

func (c *muxConn) Push(ctx context.Context) (Stream, error)   { return c.Open(ctx) }
func (c *muxConn) Pushed(ctx context.Context) (Stream, error) { return c.Accept(ctx) }

func (c *muxConn) SendDatagram(b []byte) error { return c.record(mGram, 0, b) }

func (c *muxConn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-c.grams:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, context.Cause(c.ctx)
	}
}

func (c *muxConn) CloseWithError(_ uint64, msg string) {
	if msg == "" {
		c.fail(errClosed)
	} else {
		c.fail(errors.New(msg))
	}
}

func (c *muxConn) Context() context.Context { return c.ctx }
func (c *muxConn) RemoteAddr() net.Addr     { return c.nc.RemoteAddr() }
func (c *muxConn) TLS() tls.ConnectionState {
	return c.nc.(interface{ ConnectionState() tls.ConnectionState }).ConnectionState()
}
func (c *muxConn) HandshakeComplete() <-chan struct{}         { return closed }
func (c *muxConn) RTT() time.Duration                         { return time.Duration(c.rtt.Load()) }
func (c *muxConn) Bytes() (uint64, uint64)                    { return c.sent.Load(), c.recv.Load() }
func (c *muxConn) Proto() string                              { return "tcp" }
func (c *muxConn) Early() bool                                { return false }
func (c *muxConn) Rejected(_ context.Context, err error) bool { return false }

var closed = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

type muxStream struct {
	c  *muxConn
	id uint32

	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte
	consumed int // read since the last credit
	fin      bool
	reset    bool
	stopped  bool // we cancelled reading
	stop     bool // peer cancelled reading
	ended    bool // our side is finished
	credit   int
	connErr  error
	deadline time.Time
	timer    *time.Timer
}

func (s *muxStream) open() error { return s.c.record(mOpen, s.id, nil) }

// reapLocked forgets the stream once both directions are over.
func (s *muxStream) reapLocked() {
	if s.ended && (s.fin || s.reset || s.stopped) {
		id, c := s.id, s.c
		go func() { c.mu.Lock(); delete(c.streams, id); c.mu.Unlock() }()
	}
}

// took notes that n bytes left the buffer.
func (s *muxStream) took(n int) {
	s.c.unread.Add(-int64(n))
	s.c.stir()
}

func (s *muxStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	for {
		switch {
		case s.stopped:
			s.mu.Unlock()
			return 0, errClosed
		case len(s.buf) > 0 && len(p) > 0:
			n := copy(p, s.buf)
			s.buf = s.buf[n:]
			if len(s.buf) == 0 {
				s.buf = nil
			}
			s.took(n)
			s.consumed += n
			give := 0
			if s.consumed >= window/2 && !s.fin {
				give, s.consumed = s.consumed, 0
			}
			s.mu.Unlock()
			if give > 0 {
				s.c.record(mWindow, s.id, binary.BigEndian.AppendUint32(nil, uint32(give)))
			}
			return n, nil
		case s.fin:
			s.mu.Unlock()
			return 0, io.EOF
		case s.reset:
			s.mu.Unlock()
			return 0, ErrReset
		case s.connErr != nil: // checked after fin: a finished stream stays finished
			err := s.connErr
			s.mu.Unlock()
			return 0, err
		case !s.deadline.IsZero() && !time.Now().Before(s.deadline):
			s.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		s.cond.Wait()
	}
}

func (s *muxStream) Write(p []byte) (total int, err error) {
	for len(p) > 0 {
		s.mu.Lock()
		for s.credit == 0 && s.connErr == nil && !s.stop && !s.ended {
			s.cond.Wait()
		}
		switch {
		case s.connErr != nil:
			err = s.connErr
		case s.stop:
			err = ErrReset
		case s.ended:
			err = errClosed
		}
		if err != nil {
			s.mu.Unlock()
			return total, err
		}
		n := min(len(p), s.credit, maxRecord)
		s.credit -= n
		s.mu.Unlock()
		if err := s.c.record(mData, s.id, p[:n]); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (s *muxStream) end(typ byte) error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	s.ended = true
	err := s.connErr
	s.cond.Broadcast()
	s.reapLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.c.record(typ, s.id, nil)
}

func (s *muxStream) Close() error { return s.end(mFin) }
func (s *muxStream) CancelWrite() { s.end(mReset) }

func (s *muxStream) CancelRead() {
	s.mu.Lock()
	if s.stopped || s.fin && len(s.buf) == 0 {
		s.stopped = true
		s.mu.Unlock()
		return
	}
	s.took(len(s.buf))
	s.stopped, s.buf = true, nil
	dead := s.connErr != nil || s.fin || s.reset
	s.cond.Broadcast()
	s.reapLocked()
	s.mu.Unlock()
	if !dead {
		s.c.record(mStop, s.id, nil)
	}
}

func (s *muxStream) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadline = t
	if s.timer != nil {
		s.timer.Stop()
	}
	if !t.IsZero() {
		s.timer = time.AfterFunc(time.Until(t), s.cond.Broadcast)
	}
	return nil
}

// DialTCP connects with TLS over TCP, or over the stdio of a command such as
// "ssh host access pipe" when via is set.
func DialTCP(ctx context.Context, addr string, via []string, t *tls.Config) (Conn, error) {
	var nc net.Conn
	var err error
	if len(via) > 0 {
		nc, err = dialCommand(via)
	} else {
		nc, err = (&net.Dialer{KeepAlive: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	tc := tls.Client(nc, t)
	if err := tc.HandshakeContext(ctx); err != nil {
		nc.Close()
		return nil, err
	}
	return Mux(tc, true), nil
}
