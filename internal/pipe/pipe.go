// Package pipe keeps a byte connection alive while the link that carries it
// comes and goes. Each side holds what the other has not confirmed and sends it
// again after a reconnect, so the two programs never notice.
package pipe

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	hold     = 4 << 20 // bytes kept in memory per direction
	chunk    = 64 << 10
	ackEvery = 256 << 10
	ackDelay = 50 * time.Millisecond
)

// Local is the program's side of the connection.
type Local interface {
	io.ReadWriteCloser
	CloseWrite() error
}

var (
	// ErrDone means both directions ended cleanly.
	ErrDone   = errors.New("connection finished")
	errReset  = errors.New("connection reset by the other side")
	errClosed = errors.New("connection closed")
	errLost   = errors.New("the other side no longer has this connection")
)

// Offsets count bytes from the start. The end of a direction counts as one more
// byte, so it is confirmed and repeated like any other.
type Pipe struct {
	nc Local

	mu       sync.Mutex
	cond     *sync.Cond
	out      []byte // read from the program, not yet confirmed
	base     int64  // offset of out[0]
	outEOF   bool
	finAcked bool
	in       []byte // received, not yet written to the program
	recv     int64
	inEOF    bool
	drained  bool  // everything received, and its end, reached the program
	cut      bool  // the peer reset the connection after what we have in hand
	deaf     error // the program takes no more input, but its last output still counts
	err      error
	gen      int // current attachment
	cur      link.Stream
	idle     time.Time
}

func New(nc Local) *Pipe {
	p := &Pipe{nc: nc, idle: time.Now()}
	p.cond = sync.NewCond(&p.mu)
	go p.read()
	go p.write()
	return p
}

func (p *Pipe) read() {
	b := make([]byte, chunk)
	for {
		p.mu.Lock()
		for len(p.out) >= hold && p.err == nil {
			p.cond.Wait()
		}
		dead := p.err != nil
		p.mu.Unlock()
		if dead {
			return
		}
		n, err := p.nc.Read(b)
		p.mu.Lock()
		p.out = append(p.out, b[:n]...)
		end := errors.Is(err, io.EOF) || err != nil && p.deaf != nil
		if end {
			p.outEOF = true
		}
		p.cond.Broadcast()
		p.mu.Unlock()
		if end {
			return
		} else if err != nil {
			p.fail(err)
			return
		}
	}
}

func (p *Pipe) write() {
	for {
		p.mu.Lock()
		for len(p.in) == 0 && !p.inEOF && !p.cut && p.err == nil {
			p.cond.Wait()
		}
		if p.err != nil {
			p.mu.Unlock()
			return
		}
		b, cut := p.in, p.cut
		p.in = nil
		p.cond.Broadcast()
		p.mu.Unlock()
		if len(b) == 0 && cut {
			p.fail(errReset)
			return
		}
		if len(b) == 0 { // ended
			p.nc.CloseWrite()
			p.mu.Lock()
			p.drained = true
			p.cond.Broadcast()
			for !p.outEOF && p.err == nil {
				p.cond.Wait()
			}
			p.mu.Unlock()
			p.nc.Close()
			return
		}
		if _, err := p.nc.Write(b); err != nil {
			p.mu.Lock()
			p.deaf, p.in = err, nil
			cut := p.cut
			p.cond.Broadcast()
			p.mu.Unlock()
			if cut {
				p.fail(errReset)
			}
			return
		}
	}
}

func (p *Pipe) fail(err error) {
	p.mu.Lock()
	if p.err == nil && !(p.drained && p.finAcked) {
		p.err = err
		p.in, p.out = nil, nil
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	p.nc.Close()
}

func (p *Pipe) Close() { p.fail(errClosed) }

// State returns the offsets a resume request needs.
func (p *Pipe) State() (recv, from int64) { p.mu.Lock(); defer p.mu.Unlock(); return p.recv, p.base }

// Unknown stands for an offset the peer has not told us yet.
const Unknown = -1

// Idle is when the pipe last had a link, or zero while it has one.
func (p *Pipe) Idle() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur != nil {
		return time.Time{}
	}
	return p.idle
}

// Over reports why nothing more can be carried, or nil.
func (p *Pipe) Over() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil && p.drained && p.finAcked {
		return ErrDone
	}
	return p.err
}

// confirm drops what the peer has. Needs p.mu.
func (p *Pipe) confirm(n int64) error {
	end := p.base + int64(len(p.out))
	switch {
	case p.finAcked || n < p.base: // an old confirmation
		return nil
	case n <= end:
		p.out = p.out[n-p.base:]
		if len(p.out) == 0 {
			p.out = nil
		}
		p.base = n
	case n == end+1 && p.outEOF:
		p.out, p.base, p.finAcked = nil, n, true
	default:
		return errLost
	}
	p.cond.Broadcast()
	return nil
}

// Attach carries the pipe over st until the link fails or both directions end.
// Sending starts at peerRecv. The side that opens the stream passes Unknown and
// starts at the last confirmed byte. It replaces any earlier attachment.
func (p *Pipe) Attach(st link.Stream, peerRecv int64) error {
	p.mu.Lock()
	p.gen++
	gen := p.gen
	if old := p.cur; old != nil {
		go func() { old.CancelRead(); old.CancelWrite() }()
	}
	p.cur = st
	if peerRecv == Unknown { // read here, because a late confirmation may still move it
		peerRecv = p.base
	}
	if peerRecv < p.base && !p.finAcked || p.confirm(peerRecv) != nil {
		p.cur = nil
		p.mu.Unlock()
		p.fail(errLost)
		return errLost
	}
	p.cond.Broadcast()
	p.mu.Unlock()

	var broken error // guarded by p.mu
	go func() {
		err := p.receive(st, gen)
		p.mu.Lock()
		broken = err
		p.cond.Broadcast()
		p.mu.Unlock()
	}()
	err := p.transmit(st, gen, peerRecv, &broken)
	p.mu.Lock()
	if p.gen == gen {
		p.cur, p.idle = nil, time.Now()
	}
	p.mu.Unlock()
	return err
}

func (p *Pipe) transmit(st link.Stream, gen int, pos int64, broken *error) error {
	acked := int64(-1)
	var ackAt time.Time
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.gen != gen {
			return errClosed
		}
		if p.err != nil {
			err := p.err
			p.mu.Unlock()
			wire.WriteJSON(st, wire.FEvent, wire.Event{Type: "error", Error: wire.Refuse("reset", "%v", err)})
			st.Close()
			p.mu.Lock()
			return err
		}
		var typ byte
		var b []byte
		pos = max(pos, p.base) // the peer may already have more than we knew
		end := p.base + int64(len(p.out))
		due := p.recv != acked && (acked < 0 || p.inEOF || p.recv-acked >= ackEvery || !ackAt.IsZero() && !time.Now().Before(ackAt))
		switch {
		case due:
			acked, ackAt = p.recv, time.Time{}
			typ, b = wire.FAck, binary.BigEndian.AppendUint64(nil, uint64(acked))
		case p.inEOF && p.finAcked:
			p.mu.Unlock()
			st.Close()
			p.mu.Lock()
			for !p.drained && p.err == nil {
				p.cond.Wait()
			}
			if p.err != nil {
				return p.err
			}
			return ErrDone
		case p.cut:
			p.cond.Wait() // until the program has the last of it
			continue
		case *broken != nil:
			return *broken
		case pos < end:
			i := pos - p.base
			part := p.out[i:min(i+chunk, int64(len(p.out)))]
			typ, b = wire.FData, append(binary.BigEndian.AppendUint64(nil, uint64(pos)), part...)
			pos += int64(len(part))
		case pos == end && p.outEOF && p.deaf != nil:
			if len(p.out) > 0 { // until the peer has it all
				p.cond.Wait()
				continue
			}
			p.err = p.deaf // reported at the top of the loop
			go p.nc.Close()
			continue
		case pos == end && p.outEOF && !p.finAcked:
			typ, b = wire.FData, binary.BigEndian.AppendUint64(nil, uint64(pos))
			pos++
		default:
			if p.recv != acked && ackAt.IsZero() {
				ackAt = time.Now().Add(ackDelay)
				time.AfterFunc(ackDelay+time.Millisecond, p.cond.Broadcast)
			}
			p.cond.Wait()
			continue
		}
		p.mu.Unlock()
		err := wire.WriteFrame(st, typ, b)
		p.mu.Lock()
		if err != nil {
			return err
		}
	}
}

func (p *Pipe) receive(st link.Stream, gen int) error {
	for {
		typ, b, err := wire.ReadFrame(st, wire.MaxFrame)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
		switch typ {
		case wire.FEvent:
			var ev wire.Event
			if json.Unmarshal(b, &ev) == nil && ev.Error != nil {
				p.mu.Lock()
				p.cut = true
				stuck := p.deaf != nil || p.drained
				p.cond.Broadcast()
				p.mu.Unlock()
				if stuck { // nothing is being written any more
					p.fail(errReset)
				}
				return errReset
			}
		case wire.FAck:
			if len(b) != 8 {
				return errors.New("bad acknowledgement")
			}
			p.mu.Lock()
			err := p.confirm(int64(binary.BigEndian.Uint64(b)))
			p.mu.Unlock()
			if err != nil {
				return err
			}
		case wire.FData: // 8-byte offset, then bytes. None means the end
			if len(b) < 8 {
				return errors.New("short data frame")
			}
			off := int64(binary.BigEndian.Uint64(b))
			b = b[8:]
			p.mu.Lock()
			for len(p.in) >= hold && p.err == nil && p.gen == gen {
				p.cond.Wait()
			}
			skip := p.recv - off
			switch {
			case p.gen != gen:
				p.mu.Unlock()
				return errClosed
			case off < 0 || skip < 0:
				p.mu.Unlock()
				return errors.New("tunnel data is missing")
			case len(b) == 0 && skip == 0 && !p.inEOF:
				p.inEOF = true
				p.recv++
			case skip < int64(len(b)) && !p.inEOF:
				if p.deaf == nil {
					p.in = append(p.in, b[skip:]...)
				}
				p.recv += int64(len(b)) - skip
			}
			p.cond.Broadcast()
			p.mu.Unlock()
		default:
			return errors.New("unexpected frame in a tunnel")
		}
	}
}
