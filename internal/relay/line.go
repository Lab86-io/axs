package relay

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	lineBurst = 20 * time.Millisecond  // of traffic that goes through at once after a pause
	lineWait  = 250 * time.Millisecond // longest turn; what would wait longer is dropped
	maxWaits  = 256 << 20              // bytes that wait in the whole relay
)

// line lets the packets in one direction through at a steady rate. What arrives
// faster waits for its turn, as in a router, so that the sender notices how fast
// it may be. Dropping it right away makes senders waste more than gets through.
// Packets never overtake each other, because QUIC would take that for a loss.
type line struct {
	rate  int64         // bytes per second, or 0 for no limit
	waits *atomic.Int64 // bytes that wait in all lines

	mu   sync.Mutex
	free time.Time // when everything before it is through
	q    []turn
	busy bool
}

type turn struct {
	at time.Time
	b  []byte
	to *station
}

// send passes b on now or soon. It returns false if it dropped b.
func (l *line) send(b []byte, to *station) bool {
	if l.rate == 0 {
		to.send(b)
		return true
	}
	now := time.Now()
	l.mu.Lock()
	if t := now.Add(-lineBurst); l.free.Before(t) {
		l.free = t
	}
	at := l.free
	cost := time.Duration(int64(len(b)) * int64(time.Second) / l.rate)
	if !l.busy && !at.After(now) {
		l.free = at.Add(cost)
		l.mu.Unlock()
		to.send(b)
		return true
	}
	defer l.mu.Unlock()
	if at.Sub(now) > lineWait || l.waits.Load() > maxWaits {
		return false
	}
	l.free = at.Add(cost)
	l.waits.Add(int64(len(b)))
	l.q = append(l.q, turn{at, append([]byte(nil), b...), to})
	if !l.busy {
		l.busy = true
		go l.run()
	}
	return true
}

func (l *line) run() {
	for {
		now := time.Now()
		l.mu.Lock()
		n := 0
		for n < len(l.q) && !l.q[n].at.After(now) {
			n++
		}
		due := l.q[:n:n]
		if l.q = l.q[n:]; n == 0 && len(l.q) == 0 {
			l.q, l.busy = nil, false
			l.mu.Unlock()
			return
		}
		var wait time.Duration
		if len(l.q) > 0 {
			wait = l.q[0].at.Sub(now)
		}
		l.mu.Unlock()
		for i, t := range due {
			t.to.send(t.b)
			l.waits.Add(-int64(len(t.b)))
			due[i] = turn{}
		}
		if wait > 0 {
			time.Sleep(max(wait, time.Millisecond))
		}
	}
}
