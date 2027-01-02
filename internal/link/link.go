// Package link carries Access streams over QUIC, or over TLS on TCP (or any byte
// pipe) where UDP is blocked. Both give the same guarantees: independent
// half-closing streams, and a lost connection is never mistaken for a clean end.
package link

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/quic"
)

// Stream is a bidirectional byte stream. Close ends only the write side.
type Stream interface {
	io.Reader
	io.Writer
	Close() error
	CancelRead()
	CancelWrite()
	SetReadDeadline(time.Time) error
}

type Conn interface {
	Open(ctx context.Context) (Stream, error)
	Accept(ctx context.Context) (Stream, error)
	// Push opens a stream that only the server writes. Pushed receives one.
	Push(ctx context.Context) (Stream, error)
	Pushed(ctx context.Context) (Stream, error)
	// Datagrams are unordered and may be lost. Keep them under 1000 bytes.
	SendDatagram([]byte) error
	ReceiveDatagram(ctx context.Context) ([]byte, error)
	Context() context.Context
	CloseWithError(code uint64, msg string)
	TLS() tls.ConnectionState
	RemoteAddr() net.Addr
	HandshakeComplete() <-chan struct{}
	RTT() time.Duration
	// Bytes returns wire bytes sent and received.
	Bytes() (sent, received uint64)
	Proto() string // "quic" or "tcp"
	Early() bool   // carried 0-RTT data
	// Rejected waits out a 0-RTT rejection. It returns true if err was one and
	// the connection is ready for the request to be sent again.
	Rejected(ctx context.Context, err error) bool
}

// ErrReset is returned after the peer abandoned a stream.
var ErrReset = errors.New("stream reset by peer")

// IsReset reports whether only this stream failed, not the connection.
func IsReset(err error) bool {
	var se *quic.StreamError
	return errors.Is(err, ErrReset) || errors.As(err, &se)
}

func QUICConfig(server bool) *quic.Config {
	c := &quic.Config{
		MaxIdleTimeout:       90 * time.Second, // a tunnel or an elevator should not cost a new connection
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIncomingStreams:   512,
		EnableDatagrams:      true,
		InitialPacketSize:    1200, // Tailscale and WireGuard links have a 1280 MTU
	}
	// A path that is both fast and long has many bytes under way. Strangers get
	// little: the server's first window is small, and grows only if it is read.
	c.MaxStreamReceiveWindow, c.MaxConnectionReceiveWindow = 16<<20, 24<<20
	if server {
		c.Allow0RTT = true
		c.MaxIncomingUniStreams = -1
	} else {
		c.MaxIncomingStreams, c.MaxIncomingUniStreams = -1, 512
		c.InitialStreamReceiveWindow, c.InitialConnectionReceiveWindow = 2<<20, 3<<20
		c.KeepAlivePeriod = 10 * time.Second
	}
	return c
}

type quicConn struct {
	*quic.Conn
	cleanup func()
	heard   atomic.Bool // the other side has sent more than the handshake
}

// QUIC wraps a quic-go connection that a server accepted. cleanup runs on close.
func QUIC(c *quic.Conn, cleanup func()) Conn { return &quicConn{Conn: c, cleanup: cleanup} }

// Dialed is QUIC for a connection that this side opened.
func Dialed(c *quic.Conn, cleanup func()) Conn {
	q := &quicConn{Conn: c, cleanup: cleanup}
	go q.confirm()
	return q
}

const (
	gaveUp = 6 * time.Second // a bit longer than a server waits for the end of a handshake
	silent = 3 * time.Second
)

// confirm ends the connection if the server does not have it. The client is done
// with the handshake first. If its last packets are lost until the server gives
// up, QUIC never finds out: a client may not repeat a request before the server
// has confirmed the handshake, and nothing answers what it may repeat. So this
// sends something new every second. A server that forgot the connection answers
// it with a reset.
func (c *quicConn) confirm() {
	select {
	case <-c.HandshakeComplete():
	case <-c.Context().Done():
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	began := time.Now()
	last := began
	_, had := c.Bytes()
	for {
		select {
		case <-t.C:
		case <-c.Context().Done():
			return
		}
		if c.heard.Load() {
			return
		}
		late := time.Since(began) > gaveUp
		if _, n := c.Bytes(); n != had {
			if late { // only a server that has the connection still sends
				return
			}
			had, last = n, time.Now()
		} else if late && time.Since(last) > silent {
			c.Conn.CloseWithError(0, "the handshake was not confirmed")
			return
		}
		c.SendDatagram(make([]byte, 64)) // resets answer no smaller ones
	}
}

// hear notes that n bytes came from the other side.
func (c *quicConn) hear(n int) {
	if n > 0 && !c.heard.Load() {
		c.heard.Store(true)
	}
}

func (c *quicConn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	b, err := c.Conn.ReceiveDatagram(ctx)
	c.hear(len(b))
	return b, err
}

type quicStream struct {
	*quic.Stream
	c *quicConn
}

func (s quicStream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	s.c.hear(n)
	return n, err
}

func (s quicStream) CancelRead()  { s.Stream.CancelRead(0) }
func (s quicStream) CancelWrite() { s.Stream.CancelWrite(1) }

func (c *quicConn) Open(ctx context.Context) (Stream, error) {
	s, err := c.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return quicStream{s, c}, nil
}

func (c *quicConn) Accept(ctx context.Context) (Stream, error) {
	s, err := c.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	return quicStream{s, c}, nil
}

type sendOnly struct{ *quic.SendStream }

func (sendOnly) Read([]byte) (int, error)        { return 0, io.EOF }
func (sendOnly) CancelRead()                     {}
func (sendOnly) SetReadDeadline(time.Time) error { return nil }
func (s sendOnly) CancelWrite()                  { s.SendStream.CancelWrite(1) }

type receiveOnly struct {
	*quic.ReceiveStream
	c *quicConn
}

func (s receiveOnly) Read(p []byte) (int, error) {
	n, err := s.ReceiveStream.Read(p)
	s.c.hear(n)
	return n, err
}

func (receiveOnly) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (receiveOnly) Close() error              { return nil }
func (receiveOnly) CancelWrite()              {}
func (s receiveOnly) CancelRead()             { s.ReceiveStream.CancelRead(0) }

func (c *quicConn) Push(ctx context.Context) (Stream, error) {
	s, err := c.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return sendOnly{s}, nil
}

func (c *quicConn) Pushed(ctx context.Context) (Stream, error) {
	s, err := c.AcceptUniStream(ctx)
	if err != nil {
		return nil, err
	}
	return receiveOnly{s, c}, nil
}

func (c *quicConn) CloseWithError(code uint64, msg string) {
	c.Conn.CloseWithError(quic.ApplicationErrorCode(code), msg)
	if c.cleanup != nil {
		c.cleanup()
	}
}

func (c *quicConn) TLS() tls.ConnectionState { return c.ConnectionState().TLS }
func (c *quicConn) RTT() time.Duration       { return c.ConnectionStats().SmoothedRTT }
func (c *quicConn) Proto() string            { return "quic" }
func (c *quicConn) Early() bool              { return c.ConnectionState().Used0RTT }
func (c *quicConn) Bytes() (uint64, uint64) {
	s := c.ConnectionStats()
	return s.BytesSent, s.BytesReceived
}

func (c *quicConn) Rejected(ctx context.Context, err error) bool {
	if !errors.Is(err, quic.Err0RTTRejected) {
		return false
	}
	_, err = c.NextConnection(ctx)
	return err == nil
}

// DialQUIC returns at once when a session ticket allows early data.
func DialQUIC(ctx context.Context, addr string, t *tls.Config) (Conn, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{Conn: pc}
	c, err := tr.DialEarly(ctx, ua, t, QUICConfig(false))
	if err != nil {
		tr.Close()
		pc.Close()
		return nil, err
	}
	return Dialed(c, func() {
		// Give the close packet a moment to leave before the socket goes.
		go func() { tr.Close(); pc.Close() }()
	}), nil
}
