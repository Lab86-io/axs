package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/pipe"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	pingEvery  = 1500 * time.Millisecond
	probeEvery = 50 * time.Millisecond // while an answer is overdue
	probeLater = 200 * time.Millisecond
	probeFast  = 10 * time.Second        // how long to probe that often
	maxProbe   = 900                     // bytes of input in one probe
	deadAfter  = 1200 * time.Millisecond // silence that makes us try a new connection
	deadTCP    = 3500 * time.Millisecond // the same over TCP, which may be busy repeating
	joinLimit  = 3 * time.Second         // how long a new connection gets to answer

	// What a host may make this side hold in memory.
	maxFrames  = 48 << 20  // bytes of screen frames being received
	maxStates  = 40        // screens the host may still build on
	maxFresh   = 2_000_000 // cells in them
	maxHistory = 1_000_000 // cells of scrolled-off lines not yet taken
	maxFaults  = 5         // malformed messages in a row before giving up
)

var errTooMuch = fmt.Errorf("%w: too much at once", screen.ErrMalformed)

// Live shows a terminal that runs on the host. It never fails because of the
// network. It reconnects, by whatever path works, until the job ends or the
// host says no.
type Live struct {
	c      *Client
	viewer string
	start  json.RawMessage
	startP string // start id
	notify chan struct{}
	events chan LiveEvent
	done   chan struct{}
	cancel context.CancelFunc

	mu       sync.Mutex
	job      string
	size     *wire.PTY
	state    *screen.State
	echo     int64
	hist     []*screen.Row
	histSize int // cells in hist
	histNext int64
	skipped  int64
	input    []byte // typed, not yet confirmed
	base     int64  // offset of input[0]
	heard    time.Time
	online   bool
	cur      *liveLink
	exit     *wire.JobResult
	err      error
	attempts int
}

// LiveEvent is a request from a program: clipboard, notify or show.
type LiveEvent struct {
	Kind string
	wire.TermEvent
}

// Live starts p on the host, or joins job when p is nil. A client can show one
// terminal at a time, because it takes all screen frames on its connection.
func (c *Client) Live(ctx context.Context, p *wire.ExecParams, job string, size wire.PTY) (*Live, error) {
	l := &Live{c: c, viewer: NewID(), job: job, size: &size, histNext: -1, state: screen.New(int(size.Cols), int(size.Rows)),
		notify: make(chan struct{}, 1), events: make(chan LiveEvent, 32), done: make(chan struct{})}
	if p != nil {
		raw, err := wire.Marshal(p)
		if err != nil {
			return nil, err
		}
		l.start, l.startP = raw, NewID()
		l.job = wire.JobID(c.id.Pub, l.startP)
	}
	ctx, l.cancel = context.WithCancel(ctx)
	go l.run(ctx)
	return l, nil
}

func (l *Live) Job() string              { return l.job }
func (l *Live) Updated() <-chan struct{} { return l.notify }
func (l *Live) Events() <-chan LiveEvent { return l.events }
func (l *Live) Done() <-chan struct{}    { return l.done }
func (l *Live) Close()                   { l.cancel(); <-l.done }
func (l *Live) Result() (*wire.JobResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.exit, l.err
}

func (l *Live) wake() {
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

// Status describes the link at one moment.
type Status struct {
	Online bool
	Since  time.Duration // since the host was last heard
	RTT    time.Duration
	Proto  string
	Unsent int // bytes typed and not yet confirmed
}

// View returns the newest screen, how much input it reflects, and the link.
func (l *Live) View() (*screen.State, int64, Status) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := Status{Online: l.online, Unsent: len(l.input)}
	if !l.heard.IsZero() {
		st.Since = time.Since(l.heard)
	}
	if l.cur != nil {
		st.RTT, st.Proto = l.cur.conn.RTT(), l.cur.conn.Proto()
	}
	return l.state, l.echo, st
}

// History returns scrolled-off lines that arrived since the last call, and how
// many were skipped because the link could not keep up.
func (l *Live) History() (rows []*screen.Row, skipped int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rows, skipped, l.hist, l.skipped, l.histSize = l.hist, l.skipped, nil, 0, 0
	return rows, skipped
}

// Input queues keystrokes and returns the offset of the first. They reach the
// program exactly once, however often the connection drops.
func (l *Live) Input(b []byte) (off int64) {
	l.mu.Lock()
	off = l.base + int64(len(l.input))
	l.input = append(l.input, b...)
	cur := l.cur
	l.mu.Unlock()
	if cur != nil {
		cur.kick()
	}
	return off
}

func (l *Live) Resize(z wire.PTY) {
	l.mu.Lock()
	l.size = &z
	cur := l.cur
	l.mu.Unlock()
	if cur != nil {
		cur.resized.Store(&z)
		cur.kick()
	}
}

// Image fetches a picture the screen refers to.
func (l *Live) Image(ctx context.Context, id string) ([]byte, error) {
	return l.c.Fetch(ctx, "job.image", wire.JobParams{Job: l.job, Image: id}, nil, 16<<20)
}

func (l *Live) run(ctx context.Context) {
	defer close(l.done)
	defer l.wake()
	defer l.cancel()
	var cur, next *liveLink
	defer func() {
		for _, k := range []*liveLink{cur, next} {
			if k != nil {
				k.stop()
			}
		}
	}()
	results := make(chan *liveLink, 8)
	var retry <-chan time.Time
	fails := 0
	faults := 0 // links the host spoiled in a row
	var nextAt time.Time
	try := func(fresh bool) {
		l.mu.Lock()
		l.attempts++
		l.mu.Unlock()
		next, nextAt = l.attach(ctx, fresh, results), time.Now()
	}
	try(false)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	wall := time.Now().Round(0) // wall clock, which unlike the monotonic one counts sleep
	for {
		select {
		case <-ctx.Done():
			l.finish(nil, ctx.Err())
			return
		case k := <-results: // something about a link changed
			if k != cur && k != next {
				k.stop()
				continue
			}
			err, up := k.status()
			switch {
			case err == errExit:
				return
			case err != nil:
				k.stop()
				if e := final(ctx, err); e != nil {
					l.finish(nil, e)
					return
				}
				if k == cur {
					cur = nil
					l.setCur(nil)
				}
				if k == next {
					next = nil
				}
				if !errors.Is(err, screen.ErrMalformed) || k.lasted() > 30*time.Second {
					faults = 0
				} else if faults++; faults == maxFaults {
					l.finish(nil, &wire.Error{Code: "bad_response", Message: "the host keeps sending screen data that breaks the protocol; the terminal still runs there",
						Executed: wire.ExecYes, Retry: "never", Job: l.job})
					return
				}
				if cur == nil && next == nil {
					retry = time.After(max(min(100*time.Millisecond<<min(fails, 4), time.Second), 200*time.Millisecond<<faults-200*time.Millisecond))
					fails++
				}
			case up && k == next:
				if cur != nil {
					cur.discard()
				}
				cur, next, fails, retry = next, nil, 0, nil
				l.setCur(cur)
			}
		case <-retry:
			retry = nil
			if next == nil && cur == nil {
				try(false)
			}
		case <-tick.C:
			now := time.Now().Round(0)
			slept := now.Sub(wall) > 5*time.Second
			wall = now
			l.wake() // refreshes "last heard"
			if cur != nil {
				silence := cur.silence()
				if next == nil && (slept || silence > cur.deadline()) {
					l.setOnline(false)
					try(true)
				} else if next != nil && silence < 500*time.Millisecond && time.Since(nextAt) > time.Second {
					next.discard() // the old path came back first
					next = nil
					l.setOnline(true)
				}
			}
			if next != nil && time.Since(nextAt) > joinLimit+time.Duration(min(fails, 5))*time.Second {
				next.discard()
				next = nil
				fails++
				try(true)
			}
		}
	}
}

func (l *Live) finish(r *wire.JobResult, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.exit == nil && l.err == nil {
		l.exit, l.err = r, err
	}
}

func (l *Live) setCur(k *liveLink) {
	l.mu.Lock()
	l.cur, l.online = k, k != nil
	l.mu.Unlock()
	if k != nil {
		k.kick() // input typed while there was no link
	}
	l.wake()
}

func (l *Live) setOnline(on bool) { l.mu.Lock(); l.online = on; l.mu.Unlock(); l.wake() }

var errExit = errors.New("job ended")

// liveLink is one attempt to show the terminal over one connection.
type liveLink struct {
	l       *Live
	conn    link.Conn
	st      link.Stream
	retired atomic.Bool // its connection is not wanted any more
	tag     uint64
	ctx     context.Context
	cancel  context.CancelFunc
	note    chan<- *liveLink
	kicks   chan struct{}
	resized pointer[wire.PTY]

	inbox atomic.Int64 // bytes of frames being received

	mu     sync.Mutex
	err    error
	up     bool
	since  time.Time // when it came up
	last   time.Time
	pinged time.Time // of the oldest unanswered ping
	seq    uint64
	states map[uint64]*screen.State
	exit   *wire.LiveExit
}

type pointer[T any] struct {
	mu sync.Mutex
	p  *T
}

func (p *pointer[T]) Store(v *T) { p.mu.Lock(); p.p = v; p.mu.Unlock() }
func (p *pointer[T]) Take() *T   { p.mu.Lock(); defer p.mu.Unlock(); v := p.p; p.p = nil; return v }

func (k *liveLink) lasted() time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.up {
		return 0
	}
	return time.Since(k.since)
}

func (k *liveLink) status() (error, bool) { k.mu.Lock(); defer k.mu.Unlock(); return k.err, k.up }

func (k *liveLink) stop() { k.cancel() }

// discard also closes the connection, for one that a better path replaced.
func (k *liveLink) discard() { k.retired.Store(true); k.cancel() }

func (k *liveLink) kick() {
	select {
	case k.kicks <- struct{}{}:
	default:
	}
}

// silence is how long the host has left a ping unanswered.
func (k *liveLink) silence() time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.pinged.IsZero() {
		return 0
	}
	return time.Since(k.pinged)
}

func (k *liveLink) heard() {
	now := time.Now()
	k.mu.Lock()
	k.last, k.pinged = now, time.Time{}
	k.mu.Unlock()
	k.l.mu.Lock()
	k.l.heard = now
	k.l.mu.Unlock()
}

func (k *liveLink) end(err error) {
	k.mu.Lock()
	if k.err == nil {
		k.err = err
	}
	k.mu.Unlock()
	k.cancel()
	select {
	case k.note <- k:
	case <-k.l.done:
	}
}

// attach joins the terminal in the background. With fresh set, it dials a new
// connection even though the current one has not failed yet.
func (l *Live) attach(ctx context.Context, fresh bool, note chan<- *liveLink) *liveLink {
	k := &liveLink{l: l, tag: rand.Uint64() | 1, note: note, kicks: make(chan struct{}, 1),
		states: map[uint64]*screen.State{0: screen.New(1, 1)}}
	k.ctx, k.cancel = context.WithCancel(ctx)
	go func() {
		if fresh {
			l.c.forget()
		}
		for {
			conn, st, err := l.join(k)
			if err != nil {
				if conn != nil && l.c.recover(k.ctx, conn, err) {
					continue
				}
				k.end(err)
				return
			}
			k.conn, k.st = conn, st
			break
		}
		go k.accept()
		go k.pong()
		go k.send()
		stop := context.AfterFunc(k.ctx, func() { k.st.CancelRead(); k.st.CancelWrite() })
		defer stop()
		err := k.read()
		if err != errExit && k.ctx.Err() == nil && k.conn.Rejected(k.ctx, err) {
			err = io.ErrUnexpectedEOF // the server restarted; join again on this connection
		} else if err != errExit && k.ctx.Err() == nil && l.c.goHome(k.ctx, k.conn, err) {
			err = io.ErrUnexpectedEOF // join again on the connection that it made
		} else if err != errExit && k.ctx.Err() == nil && final(ctx, err) == nil {
			l.c.drop(k.conn)
		}
		if k.retired.Load() {
			l.c.drop(k.conn)
		}
		k.end(err)
	}()
	return k
}

func (l *Live) join(k *liveLink) (link.Conn, link.Stream, error) {
	l.mu.Lock()
	p := wire.LiveParams{Viewer: l.viewer, Tag: k.tag, StartID: l.startP, Start: l.start, Size: l.size, Hist: l.histNext, From: l.base}
	if l.start == nil {
		p.Job = l.job
	}
	l.mu.Unlock()
	raw, err := wire.Marshal(p)
	if err != nil {
		return nil, nil, err
	}
	return l.c.open(k.ctx, "job.live", NewID(), raw)
}

// forget lets the next request dial, while existing users keep the old
// connection until it fails.
func (c *Client) forget() { c.mu.Lock(); c.conn = nil; c.mu.Unlock() }

func (k *liveLink) read() error {
	l := k.l
	for {
		typ, b, err := wire.ReadFrame(k.st, wire.MaxFrame)
		if err != nil {
			return noEOF(err)
		}
		k.heard()
		switch typ {
		case wire.FHistory:
			start, n := binary.Uvarint(b)
			rows, err := []*screen.Row(nil), error(screen.ErrMalformed)
			if n > 0 && start < 1<<62 {
				rows, err = screen.UnpackLines(b[n:])
			}
			if err != nil {
				return err
			}
			l.mu.Lock()
			if l.histNext >= 0 && int64(start) > l.histNext {
				l.skipped += int64(start) - l.histNext
			} else if d := l.histNext - int64(start); l.histNext >= 0 && d > 0 {
				rows = rows[min(d, int64(len(rows))):] // already have these
				start += uint64(d)
			}
			if len(rows) > 0 {
				l.histNext = int64(start) + int64(len(rows))
				l.hist = append(l.hist, rows...)
				for _, r := range rows {
					l.histSize += len(r.Cells) + 1
				}
				n := 0
				for ; l.histSize > maxHistory; n++ {
					l.histSize -= len(l.hist[n].Cells) + 1
				}
				if n > 0 {
					l.hist, l.skipped = append([]*screen.Row(nil), l.hist[n:]...), l.skipped+int64(n)
				}
			}
			l.mu.Unlock()
			l.wake()
		case wire.FEvent:
			ev, err := parseEvent(b)
			if err != nil {
				return err
			}
			switch ev.Type {
			case "started":
				var s wire.LiveStarted
				if json.Unmarshal(ev.Result, &s) != nil {
					return errors.New("malformed start event")
				}
				l.confirm(s.Input)
				k.mu.Lock()
				k.up, k.since = true, time.Now()
				k.mu.Unlock()
				select {
				case k.note <- k:
				case <-k.ctx.Done():
				}
			case "exit":
				var x wire.LiveExit
				if err := json.Unmarshal(ev.Result, &x); err != nil {
					return err
				}
				k.mu.Lock()
				k.exit = &x
				k.mu.Unlock()
				for i := 0; i < 40; i++ { // the last frame may still be on its way
					k.mu.Lock()
					have := k.seq >= x.Seq
					k.mu.Unlock()
					if have {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
				l.finish(x.Result, nil)
				return errExit
			default:
				var t wire.TermEvent
				if json.Unmarshal(ev.Result, &t) == nil {
					select {
					case l.events <- LiveEvent{ev.Type, t}:
					default:
					}
				}
			}
		}
	}
}

// confirm forgets input the host has typed.
func (l *Live) confirm(n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if d := n - l.base; d > 0 && d <= int64(len(l.input)) {
		l.input = l.input[d:]
		l.base = n
	}
}

// accept receives screen frames, each on its own stream.
func (k *liveLink) accept() {
	for {
		st, err := k.conn.Pushed(k.ctx)
		if err != nil {
			return
		}
		go func() {
			defer st.CancelRead()
			st.Close()
			var b []byte
			defer func() { k.inbox.Add(-int64(len(b))) }()
			for p := make([]byte, 16<<10); ; {
				n, err := st.Read(p)
				b = append(b, p[:n]...)
				if k.inbox.Add(int64(n)) > maxFrames {
					k.end(errTooMuch)
					return
				}
				if err == io.EOF {
					break
				} else if err != nil {
					return
				}
			}
			if len(b) > 8 {
				k.frame(binary.BigEndian.Uint64(b), b[8:])
			}
		}()
	}
}

func (k *liveLink) frame(tag uint64, b []byte) {
	if tag != k.tag {
		return // for a window that is gone
	}
	k.heard()
	var v [3]uint64
	for i := range v {
		x, n := binary.Uvarint(b)
		if n <= 0 {
			return
		}
		v[i], b = x, b[n:]
	}
	seq, base, echo := v[0], v[1], int64(v[2])
	k.mu.Lock()
	from := k.states[base]
	if seq <= k.seq {
		k.mu.Unlock()
		return
	}
	st, err := (*screen.State)(nil), error(screen.ErrMalformed)
	if from != nil {
		st, err = screen.Apply(from, b)
	}
	if err != nil {
		k.mu.Unlock()
		k.end(err)
		return
	}
	k.seq = seq
	k.states[seq] = st
	k.trim(base)
	k.mu.Unlock()

	ack := binary.BigEndian.AppendUint64([]byte{wire.DAck}, k.tag)
	if k.conn.SendDatagram(binary.BigEndian.AppendUint64(ack, seq)) != nil {
		wire.WriteJSON(k.st, wire.FControl, wire.Control{Ack: seq})
	}
	l := k.l
	l.confirm(echo)
	l.mu.Lock()
	l.state = st
	l.echo = max(l.echo, echo)
	l.mu.Unlock()
	l.wake()
}

// trim forgets screens the host can no longer build on: those older than base,
// then the oldest others if there are too many. Needs k.mu.
func (k *liveLink) trim(base uint64) {
	fresh, old := 0, []uint64{}
	for s, st := range k.states {
		if s < base {
			delete(k.states, s)
			continue
		}
		fresh += st.Fresh()
		if s != base && s != k.seq {
			old = append(old, s)
		}
	}
	slices.Sort(old)
	for _, s := range old {
		if len(k.states) <= maxStates && fresh <= maxFresh {
			return
		}
		fresh -= k.states[s].Fresh()
		delete(k.states, s)
	}
}

func (k *liveLink) pong() {
	for {
		b, err := k.conn.ReceiveDatagram(k.ctx)
		if err != nil {
			return
		}
		if len(b) > 0 && b[0] == wire.DPong {
			k.heard()
		}
	}
}

// patience is how long an answer may take before something must be wrong.
func (k *liveLink) patience() time.Duration { return 2*k.conn.RTT() + 100*time.Millisecond }

func (k *liveLink) deadline() time.Duration {
	if k.conn.Proto() == "quic" {
		return max(deadAfter, 2*k.patience())
	}
	return deadTCP
}

// overdue returns how long to wait before the next probe. A host that has not
// answered for longer than it should is asked again and again, in packets so
// small that the first one through ends the wait. Waiting for QUIC's own timers
// takes longer, because they double each time.
func (k *liveLink) overdue() (wait time.Duration, asking bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.pinged.IsZero() || k.conn.Proto() != "quic" { // TCP repeats by itself, and in order
		return 0, false
	}
	silent := time.Since(k.pinged)
	switch {
	case silent < k.patience():
		return k.patience() - silent, true
	case silent < probeFast:
		return probeEvery, true
	}
	return probeLater, true
}

// expect notes that the host has something to answer.
func (k *liveLink) expect() {
	k.mu.Lock()
	if k.pinged.IsZero() {
		k.pinged = time.Now()
	}
	k.mu.Unlock()
}

// probe repeats the input that the host has not confirmed.
func (k *liveLink) probe() {
	k.l.mu.Lock()
	b := binary.BigEndian.AppendUint64([]byte{wire.DKeys}, k.tag)
	b = binary.BigEndian.AppendUint64(b, uint64(k.l.base))
	b = append(b, k.l.input[:min(len(k.l.input), maxProbe)]...)
	k.l.mu.Unlock()
	k.conn.SendDatagram(b)
}

// send types queued input, reports the window size, and pings.
func (k *liveLink) send() {
	tick := time.NewTicker(pingEvery)
	defer tick.Stop()
	pos := int64(-1)
	for {
		k.l.mu.Lock()
		if pos < k.l.base {
			pos = k.l.base
		}
		b := bytes.Clone(k.l.input[pos-k.l.base:])
		k.l.mu.Unlock()
		if z := k.resized.Take(); z != nil {
			wire.WriteJSON(k.st, wire.FControl, wire.Control{Resize: z})
		}
		if len(b) > 0 {
			k.expect()
		}
		for len(b) > 0 {
			n := min(len(b), 32<<10)
			f := append(binary.BigEndian.AppendUint64(nil, uint64(pos)), b[:n]...)
			if wire.WriteFrame(k.st, wire.FStdin, f) != nil {
				return
			}
			pos += int64(n)
			b = b[n:]
		}
		var late <-chan time.Time
		if wait, asking := k.overdue(); asking {
			late = time.After(wait)
		}
		select {
		case <-k.ctx.Done():
			return
		case <-k.kicks:
		case <-late:
			if k.silence() >= k.patience() {
				k.probe()
			}
		case <-tick.C:
			k.expect()
			k.conn.SendDatagram(binary.BigEndian.AppendUint64([]byte{wire.DPing}, uint64(time.Now().UnixNano())))
		}
	}
}

// Tunnel carries nc to addr as seen from the host, or to a connection the host
// accepted when conn names one. It survives reconnects and returns when both
// directions have ended.
func (c *Client) Tunnel(ctx context.Context, conn, addr string, nc pipe.Local) error {
	if conn == "" {
		conn = NewID()
	}
	p := pipe.New(nc)
	defer p.Close()
	stop := context.AfterFunc(ctx, p.Close)
	defer stop()
	opened, told := false, false
	lost := time.Now()
	for n := 0; ; n++ {
		if err := p.Over(); errors.Is(err, pipe.ErrDone) {
			return nil
		} else if err != nil && opened {
			if told {
				return err
			}
			told = true // one more attachment, to pass the reset on
		}
		recv, from := p.State()
		raw, err := wire.Marshal(wire.TCPParams{Conn: conn, Addr: addr, Recv: recv, From: from})
		if err != nil {
			return err
		}
		lc, st, err := c.open(ctx, "tcp", NewID(), raw)
		if err == nil {
			// Do not wait for the answer before sending: it saves a round trip.
			r := &firstEvent{Stream: st}
			err = p.Attach(r, pipe.Unknown)
			ok, refused := r.outcome()
			if ok {
				opened, n, lost = true, 0, time.Now()
				addr = "" // a host that lost the connection must say so, and not make another
			}
			if refused != nil {
				err = refused
			}
			st.CancelRead()
			st.CancelWrite()
			if errors.Is(err, pipe.ErrDone) {
				return nil
			}
			if p.Over() != nil && ok {
				return p.Over()
			}
		}
		if c.goHome(ctx, lc, err) {
			continue
		}
		if e := final(ctx, err); e != nil {
			return e
		}
		window := c.RetryFor
		if opened {
			window = c.ReattachFor
		}
		if time.Since(lost) > window {
			return err
		}
		if lc == nil || !c.recover(ctx, lc, err) {
			backoff(ctx, n)
		}
	}
}

// firstEvent strips the "open" event from the front of a tunnel stream and
// keeps the host's refusal if there is one instead.
type firstEvent struct {
	link.Stream
	seen bool // only the reader uses this

	mu  sync.Mutex
	ok  bool
	err error
}

func (f *firstEvent) outcome() (bool, error) { f.mu.Lock(); defer f.mu.Unlock(); return f.ok, f.err }

func (f *firstEvent) Read(b []byte) (int, error) {
	if !f.seen {
		_, err := readEvent(f.Stream)
		f.mu.Lock()
		f.ok, f.err = err == nil, err
		f.mu.Unlock()
		if err != nil {
			return 0, err
		}
		f.seen = true
	}
	return f.Stream.Read(b)
}

// Listen asks the host to accept connections on addr and calls each for every
// one. It returns when ctx ends or the host refuses.
func (c *Client) Listen(ctx context.Context, addr string, up func(addr string), each func(conn, from string)) error {
	id := NewID()
	raw, err := wire.Marshal(wire.ListenParams{Listen: id, Addr: addr})
	if err != nil {
		return err
	}
	lost := time.Now()
	for n := 0; ; n++ {
		lc, st, err := c.open(ctx, "tcp.listen", NewID(), raw)
		if err == nil {
			stop := context.AfterFunc(ctx, func() { st.Close(); st.CancelRead() })
			for {
				var ev *wire.Event
				if ev, err = readEvent(st); err != nil {
					break
				}
				n, lost = 0, time.Now()
				var x struct {
					Addr string `json:"addr"`
					wire.Incoming
				}
				if json.Unmarshal(ev.Result, &x) == nil && ev.Type == "listening" && up != nil {
					up(x.Addr)
					up = nil
				} else if ev.Type == "incoming" {
					each(x.Conn, x.From)
				}
			}
			stop()
			st.CancelRead()
		}
		if c.goHome(ctx, lc, err) {
			continue
		}
		if e := final(ctx, err); e != nil {
			return e
		}
		if time.Since(lost) > c.ReattachFor {
			return err
		}
		if lc == nil || !c.recover(ctx, lc, err) {
			backoff(ctx, n)
		}
	}
}
