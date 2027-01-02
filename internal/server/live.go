package server

import (
	"encoding/binary"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	echoDelay    = 50 * time.Millisecond // how long a program gets to echo a key
	minInterval  = 12 * time.Millisecond
	maxInterval  = 150 * time.Millisecond
	collect      = 3 * time.Millisecond // gathers a burst of writes into one frame
	recentLines  = 1000
	historyBatch = 400
	maxViewers   = 64
	maxTyped     = 256 << 10 // input waiting for a program that is not reading
	abandonAfter = 7 * 24 * time.Hour
	keepScreen   = 10 * time.Minute // after the job ended
)

// jobScreen is the terminal a PTY job talks to, plus whoever is looking at it.
type jobScreen struct {
	j       *job
	host    *screen.Host
	viewers atomic.Int32
	gone    atomic.Bool
	pressed *typist // for job.input, which has no viewer

	mu     sync.Mutex
	size   wire.PTY
	typed  map[string]*typist
	live   map[*attachment]bool
	leftAt time.Time // when the last viewer left
}

// typist tracks how much of one viewer's input has reached the program. It
// outlives attachments, so a reconnect neither loses nor repeats a keystroke.
type typist struct {
	seen time.Time // guarded by jobScreen.mu

	mu    sync.Mutex
	cond  *sync.Cond
	off   int64  // bytes accepted
	queue []byte // of those, not yet typed
	busy  bool   // a goroutine is typing the queue
	dead  bool   // the program is gone
	echo  int64  // bytes the screen has had time to reflect
	marks []mark
}

type mark struct {
	off int64
	at  time.Time
}

func newJobScreen(j *job, z *wire.PTY) *jobScreen {
	s := &jobScreen{j: j, size: *z, typed: map[string]*typist{}, live: map[*attachment]bool{}, pressed: newTypist(0)}
	s.host = screen.NewHost(int(z.Cols), int(z.Rows), j.tty)
	s.host.Resize(int(z.Cols), int(z.Rows), int(z.CellW), int(z.CellH))
	s.host.Token = j.token
	s.host.OnEvent = func(e screen.Event) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for a := range s.live {
			select {
			case a.events <- e:
			default:
			}
		}
	}
	return s
}

func clampSize(z *wire.PTY) {
	z.Cols, z.Rows = min(max(z.Cols, 2), screen.MaxSide), min(max(z.Rows, 1), screen.MaxSide)
	z.Rows = min(z.Rows, uint16(screen.MaxCells/int(z.Cols)))
	z.CellW, z.CellH = min(z.CellW, 60), min(z.CellH, 60) // keeps pixel sizes in 16 bits
}

func (s *jobScreen) resize(z wire.PTY) {
	clampSize(&z)
	s.mu.Lock()
	defer s.mu.Unlock()
	if z.CellW == 0 {
		z.CellW, z.CellH = s.size.CellW, s.size.CellH
	}
	if z.Cols == s.size.Cols && z.Rows == s.size.Rows && z.CellW == s.size.CellW && z.CellH == s.size.CellH {
		return
	}
	s.size = z
	s.host.Resize(int(z.Cols), int(z.Rows), int(z.CellW), int(z.CellH))
	s.j.tty.resize(&z)
}

func newTypist(from int64) *typist {
	t := &typist{off: from, echo: from}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// join adds a viewer and returns its typist. A new one starts at from, the
// input its viewer knows to be typed. Of the typists nobody is using, the
// longest unused makes room; nil means every place is taken.
func (s *jobScreen) join(a *attachment, from int64) *typist {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.typed[a.viewer]
	if t == nil {
		if len(s.typed) >= maxViewers {
			used := map[string]bool{}
			for o := range s.live {
				used[o.viewer] = true
			}
			old := ""
			for k, v := range s.typed {
				if !used[k] && (old == "" || v.seen.Before(s.typed[old].seen)) {
					old = k
				}
			}
			if old == "" {
				return nil
			}
			delete(s.typed, old)
		}
		t = newTypist(max(from, 0))
		s.typed[a.viewer] = t
	}
	for o := range s.live {
		if o.viewer == a.viewer {
			go o.st.CancelRead() // the same window on a connection it gave up on
		}
	}
	s.live[a] = true
	s.viewers.Add(1)
	return t
}

func (s *jobScreen) leave(a *attachment, t *typist) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, a)
	s.viewers.Add(-1)
	s.leftAt, t.seen = time.Now(), time.Now()
}

// input accepts b, whose first byte is number off of this viewer's input. A
// program that stops reading holds up its own keys, never the screen.
func (t *typist) input(w tty, wrote func(), off int64, b []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if off > t.off || off < 0 {
		return false // a gap: bytes are missing
	}
	for len(t.queue) >= maxTyped && !t.dead {
		t.cond.Wait()
	}
	if skip := t.off - off; skip < int64(len(b)) && !t.dead {
		t.push(w, wrote, b[skip:])
	}
	return true
}

// offer is input for bytes that also come another way: it never waits, and
// leaves what does not fit.
func (t *typist) offer(w tty, wrote func(), off int64, b []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	skip := t.off - off
	if off >= 0 && skip >= 0 && skip < int64(len(b)) && len(t.queue) < maxTyped && !t.dead {
		t.push(w, wrote, b[skip:])
	}
}

// push needs t.mu.
func (t *typist) push(w tty, wrote func(), b []byte) {
	t.queue = append(t.queue, b...)
	t.off += int64(len(b))
	if !t.busy {
		t.busy = true
		go t.drain(w, wrote)
	}
}

// press types text for a caller that has no terminal of its own.
func (t *typist) press(w tty, wrote func(), text string) *wire.Error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.queue)+len(text) > maxTyped {
		return wire.Refuse("not_reading", "the program is not reading its input, and %d bytes already wait for it", len(t.queue))
	}
	t.push(w, wrote, []byte(text))
	return nil
}

func (t *typist) drain(w tty, wrote func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.queue) > 0 {
		b, end := t.queue, t.off
		t.queue = nil
		t.mu.Unlock()
		_, err := w.Write(b)
		t.mu.Lock()
		if err != nil { // the job is over
			t.dead, t.queue = true, nil
		} else {
			t.marks = append(t.marks, mark{end, time.Now()})
		}
		t.cond.Broadcast()
		t.mu.Unlock()
		wrote()
		t.mu.Lock()
	}
	t.busy = false
}

func (t *typist) accepted() int64 { t.mu.Lock(); defer t.mu.Unlock(); return t.off }

// echoed returns the input the screen has had time to reflect, and when that
// will next grow.
func (t *typist) echoed(now time.Time) (off int64, next time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.marks) > 0 {
		if due := t.marks[0].at.Add(echoDelay); due.After(now) {
			return t.echo, due
		}
		t.echo, t.marks = t.marks[0].off, t.marks[1:]
	}
	return t.echo, time.Time{}
}

// attachment is one viewer on one connection.
type attachment struct {
	c      *conn
	st     link.Stream
	viewer string
	tag    uint64
	acked  atomic.Uint64
	ackCh  chan struct{}
	events chan screen.Event
	final  chan uint64 // sequence number of the last frame
	js     *jobScreen
	typist atomic.Pointer[typist]
	nudged atomic.Bool // the viewer is back after a silence
}

// keys takes input that came in a datagram. A viewer sends those only while it
// hears nothing, so it is also a sign that whatever we sent did not arrive.
func (a *attachment) keys(off int64, b []byte) {
	t := a.typist.Load()
	if t == nil {
		return
	}
	t.offer(a.js.j.tty, a.js.host.Poke, off, b)
	a.nudged.Store(true)
	a.wake()
}

func (a *attachment) wake() {
	select {
	case a.ackCh <- struct{}{}:
	default:
	}
}

func (a *attachment) ack(seq uint64) {
	for {
		old := a.acked.Load()
		if seq <= old {
			return
		}
		if a.acked.CompareAndSwap(old, seq) {
			a.wake()
			return
		}
	}
}

// lockedStream lets frames from several goroutines share a stream.
type lockedStream struct {
	link.Stream
	mu sync.Mutex
}

func (s *lockedStream) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Stream.Write(b)
}

func (s *Server) live(st link.Stream, c *conn, a *authz, req *wire.Request, p *wire.LiveParams) *wire.Error {
	if !wire.ValidID(p.Viewer) || p.Tag == 0 {
		return wire.Refuse("bad_request", "viewer and tag are required")
	}
	// Like job.attach, this carries keystrokes, so a replayed packet must not
	// be accepted a second time.
	if !s.ops.claim(a.peer, req) {
		return wire.Refuse("id_conflict", "job.live ids are single-use")
	}
	var j *job
	var e *wire.Error
	if len(p.Start) > 0 {
		var x wire.ExecParams
		if err := ident.StrictJSON(p.Start, &x); err != nil {
			return wire.Refuse("bad_request", "start: %v", err)
		}
		if x.PTY == nil || x.PTY.Raw || !wire.ValidID(p.StartID) {
			return wire.Refuse("bad_request", "start needs a pty and start_id")
		}
		if e = s.prepare(a, &x); e != nil {
			return e
		}
		j, _, e = s.startJob(a, p.StartID, p.Start, &x)
	} else {
		j, e = s.jobs.get(p.Job, a)
	}
	if e == nil {
		e = a.allowsJob(j)
	}
	if e != nil {
		return e
	}
	js := j.screen
	if js == nil || js.gone.Load() {
		return wire.Refuse("no_screen", "job %s has no screen to join; its output is still readable", j.meta.Job)
	}
	at := &attachment{c: c, st: st, viewer: p.Viewer, tag: p.Tag, js: js, ackCh: make(chan struct{}, 1), events: make(chan screen.Event, 16), final: make(chan uint64, 1)}
	if !c.attach(at) {
		return wire.Refuse("bad_request", "tag is already in use on this connection")
	}
	defer c.detach(at)
	t := js.join(at, p.From)
	if t == nil {
		return wire.Refuse("too_many_viewers", "%d windows already show this terminal", maxViewers)
	}
	defer js.leave(at, t)
	at.typist.Store(t)
	over := make(chan struct{})
	if p.Size != nil {
		js.resize(*p.Size)
	}
	out := &lockedStream{Stream: st}
	defer c.lease(req.Grant, func(a *authz) *wire.Error { return a.allowsJob(j) }, st.CancelRead)()
	r := reply{out}
	r.event("started", wire.LiveStarted{Job: j.meta.Job, Input: t.accepted()})

	go func() { // input
		defer close(over)
		size := p.Size
		for {
			typ, b, err := wire.ReadFrame(st, wire.MaxFrame)
			if err != nil {
				return
			}
			switch typ {
			case wire.FStdin:
				if len(b) < 8 {
					return
				}
				if size != nil {
					js.resize(*size) // the window being typed in sets the size
				}
				if !t.input(j.tty, js.host.Poke, int64(binary.BigEndian.Uint64(b)), b[8:]) {
					return
				}
			case wire.FControl:
				var ctl wire.Control
				if json.Unmarshal(b, &ctl) != nil {
					return
				}
				if ctl.Ack > 0 {
					at.ack(ctl.Ack)
				}
				if ctl.Resize != nil {
					size = ctl.Resize
					js.resize(*size)
				}
				if sig, e := parseSignal(ctl.Signal); ctl.Signal != "" && e == nil {
					j.signal(sig, "")
				}
			}
		}
	}()
	go s.frames(at, j, t, over)
	s.scroll(out, r, at, j, p.Hist, over)
	return nil
}

// frames sends the newest screen whenever the link can take one. Every frame is
// a diff from the last state the viewer confirmed, so nothing waits for a lost
// packet and nothing stale is sent again.
func (s *Server) frames(at *attachment, j *job, t *typist, over <-chan struct{}) {
	type sent struct {
		seq uint64
		st  *screen.State
		at  time.Time
		out link.Stream
	}
	base, baseSeq := screen.New(1, 1), uint64(0)
	var last *screen.State
	var flight []sent
	var seq uint64
	var lastSent time.Time
	lastEcho := int64(-1)
	host := j.screen.host
	finished := false
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		// Sampled before the snapshot, so a change in between wakes the loop.
		changed := host.Changed()
		fin := j.finished()
		now := time.Now()
		if n := at.acked.Load(); n > baseSeq {
			for i, f := range flight {
				if f.seq == n {
					base, baseSeq = f.st, n
					flight = flight[i+1:]
					break
				}
			}
		}
		rtt := at.c.RTT()
		interval := min(max(rtt/2, minInterval), maxInterval)
		expire := max(3*rtt, 250*time.Millisecond)
		back := at.nudged.Swap(false) && now.Sub(lastSent) > 2*minInterval
		if back { // what is under way got lost
			for i := range flight {
				flight[i].at = time.Time{}
			}
			lastSent = time.Time{}
		}
		var wake time.Time
		soon := func(t time.Time) {
			if wake.IsZero() || t.Before(wake) {
				wake = t
			}
		}
		if len(flight) >= 3 && now.Sub(flight[len(flight)-1].at) < expire {
			soon(flight[len(flight)-1].at.Add(expire)) // the link is behind; an ack will wake us
		} else if due := lastSent.Add(interval); now.Before(due) && !fin {
			soon(due)
		} else {
			echo, next := t.echoed(now)
			if !next.IsZero() {
				soon(next)
			}
			st := host.Snapshot(last)
			if last == nil || !st.Equal(last) || echo > lastEcho || back && baseSeq < seq {
				seq++
				b := binary.BigEndian.AppendUint64(nil, at.tag)
				for _, v := range []uint64{seq, baseSeq, uint64(echo)} {
					b = binary.AppendUvarint(b, v)
				}
				b = append(b, screen.Diff(base, st)...)
				for i := range flight {
					// Should have been confirmed by now, so probably lost. Do not
					// spend the link on sending it again.
					if f := &flight[i]; f.out != nil && now.Sub(f.at) > rtt*5/4+20*time.Millisecond {
						go f.out.CancelWrite()
						f.out = nil
					}
				}
				if len(flight) > 32 {
					flight = flight[len(flight)-32:]
				}
				out, err := at.c.Push(at.c.Context())
				if err != nil {
					return
				}
				go func() {
					out.Write(b)
					out.Close()
					out.CancelRead()
				}()
				flight = append(flight, sent{seq, st, now, out})
				last, lastSent, lastEcho = st, now, echo
			}
			if fin {
				if !finished {
					finished = true
					at.final <- seq
				}
				if baseSeq >= seq {
					return
				}
				// Keep the frame coming until the viewer has it.
				soon(now.Add(expire))
			}
		}
		var tick <-chan time.Time
		if !wake.IsZero() {
			timer.Reset(time.Until(wake))
			tick = timer.C
		}
		done := j.done
		if fin {
			done = nil
		}
		select {
		case <-changed:
			if d := time.Until(lastSent.Add(interval)); d <= 0 {
				time.Sleep(collect)
			}
		case <-at.ackCh:
		case <-tick:
		case <-done:
		case <-over:
			return
		case <-at.c.Context().Done():
			return
		}
	}
}

// scroll sends lines that left the top of the screen, then program requests,
// then the exit status. Lines a slow link cannot keep up with are skipped.
func (s *Server) scroll(st link.Stream, r reply, at *attachment, j *job, next int64, over <-chan struct{}) {
	host := j.screen.host
	if next < 0 {
		_, _, total := host.History(1<<62, 1)
		next = max(0, total-recentLines)
	}
	for {
		changed := host.Changed()
		fin := j.finished()
		start, lines, total := host.History(next, historyBatch)
		lines = lines[:screen.Batch(lines)]
		if len(lines) > 0 {
			b := append(binary.AppendUvarint(nil, uint64(start)), screen.PackLines(lines)...)
			if wire.WriteFrame(st, wire.FHistory, b) != nil {
				return
			}
			next = start + int64(len(lines))
			if next < total {
				continue
			}
		}
		if fin {
			select {
			case seq := <-at.final:
				r.event("exit", wire.LiveExit{Seq: seq, Result: j.summary()})
				select { // leave room for the last frame to arrive
				case <-over:
				case <-time.After(5 * time.Second):
				}
			case <-over:
			case <-at.c.Context().Done():
			}
			return
		}
		pause := time.After(20 * time.Millisecond)
		select {
		case <-changed:
			select {
			case <-pause:
			case <-over:
				return
			}
		case e := <-at.events:
			r.event(e.Kind, wire.TermEvent{Text: e.Text, Data: e.Data})
		case <-j.done:
		case <-over:
			return
		case <-at.c.Context().Done():
			return
		}
	}
}

// sweep stops terminals nobody came back to and frees finished screens.
func (t *jobTable) sweep() {
	t.mu.Lock()
	var js []*job
	for _, j := range t.m {
		js = append(js, j)
	}
	t.mu.Unlock()
	for _, j := range js {
		<-j.ready
		s := j.screen
		if s == nil || s.viewers.Load() > 0 {
			continue
		}
		s.mu.Lock()
		left := s.leftAt
		s.mu.Unlock()
		if !j.finished() {
			if !left.IsZero() && time.Since(left) > abandonAfter {
				go j.stop("abandoned")
			}
			continue
		}
		j.mu.Lock()
		ended := time.UnixMilli(j.meta.EndedAt)
		j.mu.Unlock()
		if time.Since(ended) > keepScreen && !s.gone.Swap(true) {
			s.host.Close()
		}
	}
}

// look waits for the screen to go quiet, then renders it.
func (j *job) look(settle, limit int64, gone <-chan struct{}) *wire.Screen {
	h := j.screen.host
	if limit <= 0 {
		limit = 10_000
	}
	deadline := time.After(time.Duration(limit) * time.Millisecond)
quiet:
	for settle > 0 {
		select {
		case <-h.Changed():
		case <-time.After(time.Duration(settle) * time.Millisecond):
			break quiet
		case <-j.done:
			break quiet
		case <-deadline:
			break quiet
		case <-gone:
			break quiet
		}
	}
	s := h.Snapshot(nil)
	lines := make([]string, len(s.Rows))
	for i, r := range s.Rows {
		lines[i] = r.Text()
	}
	return &wire.Screen{Job: j.meta.Job, Cols: s.W, Rows: s.H, Cursor: [2]int{s.X, s.Y}, Title: s.Title,
		Text: strings.TrimRight(strings.Join(lines, "\n"), "\n"), Result: j.summary()}
}

func (s *Server) screenOp(st link.Stream, gone <-chan struct{}, a *authz, req *wire.Request, j *job, p *wire.JobParams) *wire.Error {
	r := reply{st}
	if j.screen == nil || j.screen.gone.Load() {
		return wire.Refuse("no_screen", "job %s has no screen", p.Job)
	}
	switch req.Op {
	case "job.image":
		b := j.screen.host.PNG(p.Image)
		if b == nil {
			return wire.Refuse("not_found", "no image %q on this screen", p.Image)
		}
		r.event("result", wire.ReadResult{Size: int64(len(b)), Length: int64(len(b)), State: j.summary().State})
		sendBody(st, strings.NewReader(string(b)), int64(len(b)))
		return nil
	case "job.input":
		if e := a.allowsJob(j); e != nil {
			return e
		}
		text := p.Input
		app := j.screen.host.Snapshot(nil).Modes&screen.ModeAppCursor != 0
		for _, k := range p.Keys {
			seq, ok := screen.KeySeq(k, app)
			if !ok {
				return wire.Refuse("bad_request", "unknown key %q; try enter, tab, esc, up, f1, ctrl-c or alt-x", k)
			}
			text += seq
		}
		if _, e := s.ops.do(a.peer, req, func() (any, *wire.Error) {
			if j.finished() {
				return nil, wire.Refuse("not_running", "job %s is not running", p.Job)
			}
			return nil, j.screen.pressed.press(j.tty, j.screen.host.Poke, text)
		}); e != nil {
			return e
		}
	}
	r.event("result", j.look(p.SettleMs, p.WaitMs, gone))
	return nil
}
