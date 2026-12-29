// Package client implements the AXS/0 client side.
package client

import (
	"bytes"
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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/wire"
)

type Client struct {
	RetryFor    time.Duration // how long to keep retrying one request
	ReattachFor time.Duration // how long a live stream keeps trying to resume
	Grant       string
	Via         []string // command whose stdio reaches the host, such as ssh
	NoTCP       bool     // never fall back from UDP
	NoJoin      bool     // never ask to be let in
	OnReconnect func()

	id    *ident.Identity
	host  ident.Address
	cache *fileCache

	mu      sync.Mutex // held while dialling, so callers share one attempt
	conn    link.Conn
	tcpTill time.Time // UDP did not work recently
	joined  bool      // asked to be let in once already

	unpinned bool // pairing: the host key is not known yet
}

const (
	hedgeAfter = 900 * time.Millisecond // silence on UDP before TCP is tried too
	tcpMemory  = 10 * time.Minute
	dialLimit  = 8 * time.Second
)

func New(id *ident.Identity, host ident.Address, sessions string) *Client {
	c := &Client{RetryFor: 10 * time.Second, ReattachFor: 5 * time.Minute, id: id, host: host}
	if sessions != "" {
		h := sha256.Sum256([]byte(host.Key + "\x00" + id.Pub))
		c.cache = &fileCache{path: filepath.Join(sessions, hex.EncodeToString(h[:12]))}
	}
	return c
}

func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// fileCache keeps the latest TLS session ticket on disk. A later process can
// then send its request in the first packet, with no daemon in between.
// The file is as sensitive as the private key beside it.
type fileCache struct{ path string }

func (f *fileCache) Get(string) (*tls.ClientSessionState, bool) {
	b, err := os.ReadFile(f.path)
	if err != nil || len(b) < 4 {
		return nil, false
	}
	n := int(binary.BigEndian.Uint32(b))
	if n < 0 || n > len(b)-4 {
		return nil, false
	}
	st, err := tls.ParseSessionState(b[4+n:])
	if err != nil {
		return nil, false
	}
	cs, err := tls.NewResumptionState(b[4:4+n], st)
	return cs, err == nil
}

func (f *fileCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		os.Remove(f.path)
		return
	}
	ticket, st, err := cs.ResumptionState()
	if err != nil || st == nil {
		return
	}
	sb, err := st.Bytes()
	if err != nil {
		return
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(len(ticket)))
	b = append(append(b, ticket...), sb...)
	if os.MkdirAll(filepath.Dir(f.path), 0o700) != nil {
		return
	}
	t, err := os.CreateTemp(filepath.Dir(f.path), ".tmp-*") // created 0600
	if err != nil {
		return
	}
	_, werr := t.Write(b)
	if cerr := t.Close(); werr != nil || cerr != nil || os.Rename(t.Name(), f.path) != nil {
		os.Remove(t.Name())
	}
}

func (c *Client) connect(ctx context.Context) (link.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil && c.conn.Context().Err() == nil {
		return c.conn, nil
	}
	c.closeLocked()
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	c.conn = conn
	return conn, nil
}

func (c *Client) tls(quic bool) *tls.Config {
	if c.unpinned {
		return ident.PairTLS(c.id)
	}
	if quic && c.cache != nil {
		return ident.ClientTLS(c.id, c.host.Key, c.cache)
	}
	return ident.ClientTLS(c.id, c.host.Key, nil)
}

// tcpMark remembers across processes that UDP is blocked on the way to a host.
func (c *Client) tcpMark() string {
	if c.cache == nil {
		return ""
	}
	return c.cache.path + ".tcp"
}

func (c *Client) prefersTCP() bool {
	if time.Now().Before(c.tcpTill) {
		return true
	}
	st, err := os.Stat(c.tcpMark())
	return err == nil && time.Since(st.ModTime()) < tcpMemory
}

func (c *Client) preferTCP() {
	c.tcpTill = time.Now().Add(tcpMemory)
	if m := c.tcpMark(); m != "" {
		os.MkdirAll(filepath.Dir(m), 0o700)
		os.WriteFile(m, nil, 0o600)
	}
}

// dial tries UDP first and adds TCP when UDP stays silent. Needs c.mu.
func (c *Client) dial(parent context.Context) (link.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, dialLimit)
	if len(c.Via) > 0 || !c.NoTCP && c.prefersTCP() {
		conn, err := link.DialTCP(ctx, c.host.Addr, c.Via, c.tls(false))
		cancel()
		if err == nil || len(c.Via) > 0 || final(parent, err) != nil {
			return conn, err
		}
		ctx, cancel = context.WithTimeout(parent, dialLimit)
	}
	type result struct {
		conn link.Conn
		err  error
	}
	uc, tc := make(chan result, 1), make(chan result, 1)
	go func() { conn, err := link.DialQUIC(ctx, c.host.Addr, c.tls(true)); uc <- result{conn, err} }()
	tcp := func() { conn, err := link.DialTCP(ctx, c.host.Addr, nil, c.tls(false)); tc <- result{conn, err} }
	left := 1
	// Whatever is still dialling when we return must not leak.
	reap := func(ch chan result) {
		if r := <-ch; r.conn != nil {
			r.conn.CloseWithError(0, "")
		}
	}
	var hedge <-chan time.Time
	if !c.NoTCP {
		hedge = time.After(hedgeAfter)
	}
	var first error
	for {
		select {
		case r := <-uc:
			if r.err == nil {
				select {
				case <-r.conn.HandshakeComplete():
					cancel()
				default: // early data went out, but nobody has answered yet
					go c.watch(r.conn, cancel)
				}
				if left == 2 {
					go reap(tc)
				}
				return r.conn, nil
			}
			first, left = r.err, left-1
			if hedge != nil && left == 0 && final(ctx, r.err) == nil {
				hedge, left = nil, 1
				go tcp()
			}
		case <-hedge:
			hedge, left = nil, left+1
			go tcp()
		case r := <-tc:
			if r.err == nil {
				if left == 2 {
					go reap(uc)
				}
				cancel()
				c.preferTCP()
				return r.conn, nil
			}
			if left--; first == nil {
				first = r.err
			}
		}
		if left == 0 {
			cancel()
			return nil, first
		}
	}
}

// watch replaces an unconfirmed UDP connection with TCP if the host only answers
// there. Requests in flight fail and are sent again under the same ids.
func (c *Client) watch(conn link.Conn, cancel func()) {
	defer cancel()
	if c.NoTCP {
		<-conn.HandshakeComplete()
		return
	}
	select {
	case <-conn.HandshakeComplete():
		return
	case <-conn.Context().Done():
		return
	case <-time.After(hedgeAfter):
	}
	ctx, stop := context.WithTimeout(context.Background(), dialLimit)
	defer stop()
	tc, err := link.DialTCP(ctx, c.host.Addr, nil, c.tls(false))
	if err != nil {
		return
	}
	select {
	case <-conn.HandshakeComplete():
		tc.CloseWithError(0, "")
		return
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != conn {
		tc.CloseWithError(0, "")
		return
	}
	c.preferTCP()
	c.conn = tc
	conn.CloseWithError(0, "")
}

func (c *Client) closeLocked() {
	if c.conn != nil {
		c.conn.CloseWithError(0, "")
		c.conn = nil
	}
}

func (c *Client) Close() { c.mu.Lock(); defer c.mu.Unlock(); c.closeLocked() }

// Conn returns the current connection, or nil.
func (c *Client) Conn() link.Conn { c.mu.Lock(); defer c.mu.Unlock(); return c.conn }

// Used0RTT reports whether the current connection carried early data.
func (c *Client) Used0RTT() bool { conn := c.Conn(); return conn != nil && conn.Early() }

// recover prepares for another attempt after err on conn. It returns true if
// the server restarted and wants the request again on the same connection.
func (c *Client) recover(ctx context.Context, conn link.Conn, err error) bool {
	if conn == nil {
		return false
	}
	if conn.Rejected(ctx, err) {
		return true
	}
	// A stream that broke alone says nothing about the connection, which other
	// requests may be using.
	if alone := link.IsReset(err) || errors.Is(err, io.ErrUnexpectedEOF); !alone || conn.Context().Err() != nil {
		c.drop(conn)
	}
	return false
}

// drop closes conn. The next request dials again.
func (c *Client) drop(conn link.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
	conn.CloseWithError(0, "")
}

// open starts a stream and sends the request frame.
func (c *Client) open(ctx context.Context, op, id string, params []byte) (link.Conn, link.Stream, error) {
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, nil, err
	}
	st, err := conn.Open(ctx)
	if err != nil {
		return conn, nil, err
	}
	err = wire.WriteJSON(st, wire.FRequest, wire.Request{V: wire.Version, Op: op, ID: id,
		TS: time.Now().UnixMilli(), Grant: c.Grant, Params: params})
	return conn, st, err
}

func readEvent(st io.Reader) (*wire.Event, error) {
	typ, b, err := wire.ReadFrame(st, wire.MaxFrame)
	if err != nil {
		return nil, noEOF(err)
	}
	if typ != wire.FEvent {
		return nil, fmt.Errorf("unexpected frame type %d", typ)
	}
	return parseEvent(b)
}

func parseEvent(b []byte) (*wire.Event, error) {
	var ev wire.Event
	if err := json.Unmarshal(b, &ev); err != nil {
		return nil, err
	}
	if ev.Error != nil {
		return nil, ev.Error
	}
	return &ev, nil
}

func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// final returns the error to report when retrying cannot help, else nil.
func final(ctx context.Context, err error) error {
	var we *wire.Error
	var km *ident.KeyMismatch
	switch {
	case errors.As(err, &we):
		return we
	case errors.As(err, &km):
		return &wire.Error{Code: "host_key_mismatch", Message: km.Error(), Executed: wire.ExecNo, Retry: "never"}
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return nil
}

func backoff(ctx context.Context, n int) {
	select {
	case <-ctx.Done():
	case <-time.After(min(50*time.Millisecond<<min(n, 6), 2*time.Second)):
	}
}

// tries is what is known about a request that may have been sent repeatedly.
type tries struct {
	sent  bool // this attempt may have reached the host; try sets it
	doubt bool // an earlier one may have
}

func (a *tries) reached() bool { return a.sent || a.doubt }

// settle corrects a refusal that says "not executed" but only means the last
// attempt, when an earlier one may have been accepted.
func (a *tries) settle(err error, op, job string) error {
	var we *wire.Error
	if !a.doubt || !errors.As(err, &we) || we.Executed != wire.ExecNo {
		return err
	}
	switch we.Code { // the host remembers these for a request id
	case "spawn_failed", "unsafe_argument", "precondition_failed", "no_match", "ambiguous", "not_running":
		return err
	case "not_found": // no such program
		if op == "exec" {
			return err
		}
	}
	e := *we
	e.Executed, e.Job = wire.ExecUnknown, job
	return &e
}

// retry runs try until it succeeds, the server answers with an error, or the
// host was out of reach for too long. try must be safe to repeat, which same-id
// requests are.
func (c *Client) retry(ctx context.Context, a *tries, try func() (link.Conn, error)) error {
	var deadline time.Time
	for n := 0; ; n++ {
		a.sent = false
		began := time.Now()
		conn, err := try()
		if err == nil {
			return nil
		}
		stop := final(ctx, err)
		var we *wire.Error
		again := false
		if errors.As(err, &we) && we.Code == "join" && c.mayJoin() && c.Join(ctx) == nil {
			continue
		}
		if !errors.As(err, &we) {
			if again = c.recover(ctx, conn, err); again {
				a.sent = false // the host never saw it
			}
			a.doubt = a.doubt || a.sent
		}
		if stop != nil {
			return stop
		}
		// A long wait for an answer is not a failure to reach the host, so the
		// time to do that starts after it.
		if deadline.IsZero() || a.sent && time.Since(began) > c.RetryFor && answered(conn) {
			n, deadline = 0, time.Now().Add(c.RetryFor)
		}
		if time.Now().After(deadline) {
			return err
		}
		if !again {
			backoff(ctx, n)
		}
	}
}

// answered reports whether the host has said anything on this connection.
func answered(conn link.Conn) bool {
	if conn == nil {
		return false
	}
	select {
	case <-conn.HandshakeComplete():
		return true
	default:
		return false
	}
}

// lost turns a transport failure into an error that says what is known.
func lost(err error, sent bool, retry, job string) error {
	var we *wire.Error
	if err == nil || errors.As(err, &we) {
		return err
	}
	e := &wire.Error{Code: "unreachable", Message: err.Error(), Executed: wire.ExecNo, Retry: retry}
	if sent {
		e.Code, e.Executed, e.Job = "connection_lost", wire.ExecUnknown, job
	}
	return e
}

// Call performs one request. body, if set, is sent after it and must return a
// fresh reader each time. data, if set, receives the bytes after the result.
func (c *Client) Call(ctx context.Context, op string, params any, typ byte, body func() io.Reader, out any, data io.Writer) error {
	return c.CallID(ctx, NewID(), op, params, typ, body, out, data)
}

func (c *Client) CallID(ctx context.Context, id, op string, params any, typ byte, body func() io.Reader, out any, data io.Writer) error {
	raw, err := wire.Marshal(params)
	if err != nil {
		return err
	}
	var a tries
	delivered := false
	err = c.retry(ctx, &a, func() (link.Conn, error) {
		conn, st, err := c.open(ctx, op, id, raw)
		a.sent = st != nil
		if err != nil {
			return conn, err
		}
		defer st.CancelRead()
		stop := context.AfterFunc(ctx, func() { st.CancelRead(); st.CancelWrite() })
		defer stop()
		if body != nil {
			// The server may answer before reading everything, so a write error
			// is not final. The response decides.
			if err := copyFrames(st, typ, body()); err != nil && !link.IsReset(err) {
				st.CancelWrite()
				return conn, err
			}
		}
		st.Close()
		ev, err := readEvent(st)
		if err != nil {
			return conn, err
		}
		if out != nil {
			if err := json.Unmarshal(ev.Result, out); err != nil {
				return conn, &wire.Error{Code: "bad_response", Message: err.Error(), Executed: wire.ExecUnknown, Retry: "same_id"}
			}
		}
		if data == nil {
			return conn, nil
		}
		var span struct {
			Length int64 `json:"length"`
		}
		json.Unmarshal(ev.Result, &span)
		var got int64
		for {
			t, b, err := wire.ReadFrame(st, wire.MaxFrame)
			if errors.Is(err, io.EOF) && got == span.Length {
				return conn, nil
			}
			if err == nil && (t != wire.FData || got+int64(len(b)) > span.Length) {
				err = errors.New("unexpected frame in body")
			}
			if err == nil {
				_, err = data.Write(b)
				got += int64(len(b))
				delivered = true
			}
			if err != nil {
				var we *wire.Error
				if errors.As(err, &we) {
					return conn, err
				}
				if delivered {
					// Retrying would write the first part twice.
					return conn, &wire.Error{Code: "body_interrupted", Message: noEOF(err).Error(), Executed: wire.ExecNo, Retry: "same_id"}
				}
				return conn, noEOF(err)
			}
		}
	})
	job := jobFor(op, c.id.Pub, id)
	return lost(a.settle(err, op, job), a.reached(), "same_id", job)
}

// Fetch is Call for a body that should fit in memory. The host's word on its
// size is not enough.
func (c *Client) Fetch(ctx context.Context, op string, params, out any, limit int) ([]byte, error) {
	b := &bounded{limit: limit}
	err := c.Call(ctx, op, params, 0, nil, out, b)
	return b.b, err
}

type bounded struct {
	b     []byte
	limit int
}

func (b *bounded) Write(p []byte) (int, error) {
	if len(b.b)+len(p) > b.limit {
		return 0, &wire.Error{Code: "too_large", Message: fmt.Sprintf("the host sent more than %d bytes", b.limit), Executed: wire.ExecNo, Retry: "never"}
	}
	b.b = append(b.b, p...)
	return len(p), nil
}

func jobFor(op, peer, id string) string {
	if op == "exec" {
		return wire.JobID(peer, id)
	}
	return ""
}

func copyFrames(w io.Writer, typ byte, r io.Reader) error {
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if err := wire.WriteFrame(w, typ, buf[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// Exec runs a command and returns one bounded result.
func (c *Client) Exec(ctx context.Context, id string, p wire.ExecParams, stdin func() io.Reader) (*wire.JobResult, error) {
	p.Stream, p.Stdin = false, stdin != nil
	var r wire.JobResult
	if err := c.CallID(ctx, id, "exec", p, wire.FStdin, stdin, &r, nil); err != nil {
		return nil, err
	}
	return &r, nil
}

// Streams connects a live run to the caller.
type Streams struct {
	Stdin          io.Reader // nil: no stdin
	Stdout, Stderr io.Writer
	Control        <-chan wire.Control
}

// Run executes p and streams its output. If the connection drops, it reattaches
// at the exact byte offset it had reached.
func (c *Client) Run(ctx context.Context, p wire.ExecParams, s Streams) (*wire.JobResult, error) {
	p.Stream, p.Stdin = true, s.Stdin != nil
	raw, err := wire.Marshal(p)
	if err != nil {
		return nil, err
	}
	id := NewID()
	return c.live(ctx, s, p.PTY != nil, wire.JobID(c.id.Pub, id), id, raw)
}

// Attach follows an existing job from its first byte.
func (c *Client) Attach(ctx context.Context, job string, s Streams) (*wire.JobResult, error) {
	return c.live(ctx, s, true, job, "", nil)
}

func (c *Client) live(ctx context.Context, s Streams, interactive bool, job, execID string, execParams []byte) (*wire.JobResult, error) {
	var started atomic.Bool
	started.Store(execID == "") // attaching to a job that exists

	var in chan []byte
	if s.Stdin != nil {
		in = make(chan []byte)
		go func() {
			defer close(in)
			for {
				buf := make([]byte, 32<<10)
				n, err := s.Stdin.Read(buf)
				if n > 0 {
					select {
					case in <- buf[:n]:
					case <-ctx.Done():
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}
	// Input sent before the job was known to run. If that attempt fails, the host
	// may not have it, so the next one sends it again.
	var early [][]byte
	var offOut, offErr int64
	var res wire.JobResult
	var a tries
	var contact bool
	try := func() (link.Conn, error) {
		op, id, raw := "exec", execID, execParams
		if started.Load() {
			op, id = "job.attach", NewID()
			raw, _ = wire.Marshal(wire.JobParams{Job: job, OffsetOut: offOut, OffsetErr: offErr})
		}
		conn, st, err := c.open(ctx, op, id, raw)
		a.sent = st != nil
		if err != nil {
			return conn, err
		}
		over, fed := make(chan struct{}), make(chan struct{})
		defer func() {
			close(over)
			st.CancelRead()
			st.CancelWrite()
			<-fed // or it could take input away from the next attempt
		}()
		// Piped stdin belongs to the first stream only. A terminal keeps typing
		// after a reattach.
		feed := in
		if started.Load() {
			if early = nil; !interactive {
				feed = nil
			}
		}
		go func() {
			defer close(fed)
			for _, b := range early {
				wire.WriteFrame(st, wire.FStdin, b)
			}
			for {
				select {
				case b, ok := <-feed:
					if !ok {
						feed = nil
						if !interactive {
							st.Close()
						}
						continue
					}
					if early = append(early, b); started.Load() {
						early = nil
					}
					wire.WriteFrame(st, wire.FStdin, b)
				case ctl := <-s.Control:
					wire.WriteJSON(st, wire.FControl, ctl)
				case <-over:
					return
				}
			}
		}()
		stop := context.AfterFunc(ctx, func() { st.CancelRead() })
		defer stop()
		for {
			typ, b, err := wire.ReadFrame(st, wire.MaxFrame)
			if err != nil {
				return conn, noEOF(err)
			}
			contact = true
			switch typ {
			case wire.FStdout:
				offOut += int64(len(b))
				if _, err := s.Stdout.Write(b); err != nil {
					return conn, &wire.Error{Code: "output_closed", Message: err.Error(), Executed: wire.ExecYes, Retry: "never", Job: job}
				}
			case wire.FStderr:
				offErr += int64(len(b))
				s.Stderr.Write(b)
			case wire.FEvent:
				ev, err := parseEvent(b)
				if err != nil {
					return conn, err
				}
				if ev.Type == "started" {
					started.Store(true)
				} else if ev.Type == "exit" {
					return conn, json.Unmarshal(ev.Result, &res)
				}
			}
		}
	}
	deadline := time.Now().Add(c.RetryFor)
	for n := 0; ; n++ {
		contact, a.sent = false, false
		conn, err := try()
		if err == nil {
			return &res, nil
		}
		if e := final(ctx, err); e != nil {
			var we *wire.Error
			if e = a.settle(e, "exec", job); execID != "" && started.Load() && errors.As(e, &we) {
				x := *we
				x.Executed, x.Job = wire.ExecYes, job
				e = &x
			}
			return nil, e
		}
		again := c.recover(ctx, conn, err)
		if again {
			a.sent = false // the host never saw it
		}
		a.doubt = a.doubt || a.sent
		if contact {
			// The job was live, so this is an interruption: start a longer window.
			n, deadline = 0, time.Now().Add(c.ReattachFor)
			if c.OnReconnect != nil {
				c.OnReconnect()
			}
		}
		if time.Now().After(deadline) {
			e := lost(err, a.reached(), "same_id", job)
			var we *wire.Error
			if started.Load() && errors.As(e, &we) {
				we.Executed, we.Retry, we.Job = wire.ExecYes, "never", job
				we.Message = "the job is still on the host; attach to it to continue. " + we.Message
			}
			return nil, e
		}
		if !again {
			backoff(ctx, n)
		}
	}
}

// WriteFile replaces a remote file atomically.
func (c *Client) WriteFile(ctx context.Context, p wire.FSParams, b []byte, out *wire.FSResult) error {
	h := sha256.Sum256(b)
	p.Size, p.SHA256 = int64(len(b)), hex.EncodeToString(h[:])
	var res any
	if out != nil { // a nil *FSResult inside an interface would not compare equal to nil
		res = out
	}
	return c.Call(ctx, "fs.write", p, wire.FData, func() io.Reader { return bytes.NewReader(b) }, res, nil)
}
