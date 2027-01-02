package congestion

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/quic/internal/monotime"
	"github.com/Lab86-io/access/internal/quic/internal/protocol"
	"github.com/Lab86-io/access/internal/quic/internal/utils"
)

// path is a simulated bottleneck: a rate, a round trip, a queue and random loss.
type path struct {
	rate   float64 // bytes per second
	rtt    time.Duration
	buffer time.Duration // how long the queue can get
	loss   float64
	change func(at time.Duration, p *path)
}

type result struct {
	used  float64       // share of the path's capacity that carried data, after the first second
	queue time.Duration // average wait in the queue
	lost  float64
}

func simulate(p path, algorithm string, length time.Duration) result {
	const size = 1200
	stats := &utils.RTTStats{}
	var cc SendAlgorithm = NewRenoSender(stats, size, false, nil)
	if algorithm == "bbr" {
		cc = NewBBRSender(stats, size, false, nil)
	}
	stats.UpdateRTT(p.rtt, 0) // from the handshake
	type ack struct {
		at     monotime.Time
		pn     protocol.PacketNumber
		sentAt monotime.Time
	}
	rng := rand.New(rand.NewPCG(1, 2))
	begin := monotime.Time(1e9)
	now, free := begin, begin
	var acks []ack
	var lost []protocol.PacketNumber
	var pn protocol.PacketNumber
	var inFlight protocol.ByteCount
	var got, capacity float64
	var queued time.Duration
	var n, dropped int
	for now.Sub(begin) < length {
		if p.change != nil {
			p.change(now.Sub(begin), &p)
		}
		for len(acks) > 0 && !acks[0].at.After(now) {
			a := acks[0]
			acks = acks[1:]
			stats.UpdateRTT(now.Sub(a.sentAt), 0)
			prior := inFlight
			for len(lost) > 0 && lost[0]+3 <= a.pn {
				cc.OnCongestionEvent(lost[0])
				inFlight -= size
				lost = lost[1:]
			}
			cc.MaybeExitSlowStart()
			cc.OnPacketAcked(a.pn, size, prior, now)
			inFlight -= size
			if now.Sub(begin) > time.Second {
				got += size
			}
		}
		for cc.CanSend(inFlight) && cc.HasPacingBudget(now) {
			cc.OnPacketSent(now, pn, size, true)
			inFlight += size
			n++
			start := max(now, free)
			if start.Sub(now) > p.buffer || rng.Float64() < p.loss {
				lost = append(lost, pn)
				dropped++
			} else {
				free = start.Add(time.Duration(size / p.rate * 1e9))
				queued += start.Sub(now)
				acks = append(acks, ack{free.Add(p.rtt), pn, now})
			}
			pn++
		}
		step := now.Add(time.Millisecond)
		if len(acks) > 0 && acks[0].at.Before(step) {
			step = acks[0].at
		}
		if len(acks) == 0 && !cc.CanSend(inFlight) { // everything was lost: the probe timeout
			for _, l := range lost {
				cc.OnCongestionEvent(l)
				inFlight -= size
			}
			lost = nil
		}
		if step == now {
			step++
		}
		if now.Sub(begin) > time.Second {
			capacity += p.rate * step.Sub(now).Seconds()
		}
		now = step
	}
	return result{got / capacity, queued / time.Duration(max(n-dropped, 1)), float64(dropped) / float64(n)}
}

const mbit = 1e6 / 8

func TestBBRFillsLossyPaths(t *testing.T) {
	for _, c := range []struct {
		name string
		path path
		used float64
		wait time.Duration
	}{
		{"home", path{rate: 100 * mbit, rtt: 20 * time.Millisecond, buffer: 100 * time.Millisecond}, 0.9, 30 * time.Millisecond},
		{"far", path{rate: 50 * mbit, rtt: 105 * time.Millisecond, buffer: 200 * time.Millisecond}, 0.88, 110 * time.Millisecond},
		{"far, 0.1% lost", path{rate: 50 * mbit, rtt: 105 * time.Millisecond, buffer: 200 * time.Millisecond, loss: 0.001}, 0.88, 110 * time.Millisecond},
		{"far, 1% lost", path{rate: 50 * mbit, rtt: 105 * time.Millisecond, buffer: 200 * time.Millisecond, loss: 0.01}, 0.88, 110 * time.Millisecond},
		{"mobile, 5% lost", path{rate: 20 * mbit, rtt: 60 * time.Millisecond, buffer: 300 * time.Millisecond, loss: 0.05}, 0.85, 70 * time.Millisecond},
		{"small buffer", path{rate: 50 * mbit, rtt: 50 * time.Millisecond, buffer: 5 * time.Millisecond}, 0.8, 6 * time.Millisecond},
		{"slow", path{rate: 1 * mbit, rtt: 50 * time.Millisecond, buffer: time.Second}, 0.85, 400 * time.Millisecond},
		{"local", path{rate: 1000 * mbit, rtt: time.Millisecond, buffer: 10 * time.Millisecond}, 0.85, 5 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			b, r := simulate(c.path, "bbr", 25*time.Second), simulate(c.path, "reno", 25*time.Second)
			t.Logf("bbr used %2.0f%%, waited %v, lost %.1f%%; reno used %2.0f%%, waited %v, lost %.1f%%",
				b.used*100, b.queue.Round(time.Millisecond), b.lost*100, r.used*100, r.queue.Round(time.Millisecond), r.lost*100)
			if b.used < c.used || b.queue > c.wait {
				t.Errorf("used %.2f, waited %v", b.used, b.queue)
			}
			if b.lost > c.path.loss+0.1 {
				t.Errorf("lost %.0f%% of its packets", b.lost*100)
			}
		})
	}
}

// The path gets ten times slower, then recovers.
func TestBBRFollowsThePath(t *testing.T) {
	r := simulate(path{rate: 100 * mbit, rtt: 40 * time.Millisecond, buffer: 200 * time.Millisecond,
		change: func(at time.Duration, p *path) {
			p.rate = 100 * mbit
			if at > 8*time.Second && at < 16*time.Second {
				p.rate = 10 * mbit
			}
		}}, "bbr", 30*time.Second)
	t.Logf("used %.0f%%, waited %v, lost %.1f%%", r.used*100, r.queue.Round(time.Millisecond), r.lost*100)
	if r.used < 0.8 || r.lost > 0.1 {
		t.Error("did not follow")
	}
}

// The receiving side of a download sends acknowledgements and now and then a
// window update. It must never hold one back: the other side is waiting for it.
// Nor may it conclude from so little that the path is slow, even while someone
// else's packets make its own wait.
func TestBBRReceiverIsNeverHeldBack(t *testing.T) {
	const size = 1200
	stats := &utils.RTTStats{}
	b := NewBBRSender(stats, size, false, nil)
	stats.UpdateRTT(100*time.Millisecond, 0)
	now := monotime.Time(1e9)
	var pn protocol.PacketNumber
	type update struct {
		at monotime.Time
		pn protocol.PacketNumber
	}
	var waiting []update
	var inFlight protocol.ByteCount
	for ms := range 20000 {
		now = now.Add(time.Millisecond)
		for range 8 {
			b.OnPacketSent(now, pn, 40, false)
			pn++
		}
		rtt := 100 * time.Millisecond
		if ms > 500 {
			rtt = 220 * time.Millisecond
		}
		for len(waiting) > 0 && now.Sub(waiting[0].at) >= rtt {
			stats.UpdateRTT(rtt, 0)
			b.OnPacketAcked(waiting[0].pn, 60, inFlight, now)
			inFlight -= 60
			waiting = waiting[1:]
		}
		if ms%60 == 0 {
			if !b.CanSend(inFlight) || !b.HasPacingBudget(now) {
				t.Fatalf("a window update was held back after %d ms", ms)
			}
			b.OnPacketSent(now, pn, 60, true)
			waiting = append(waiting, update{now, pn})
			inFlight += 60
			pn++
		}
	}
	if b.full {
		t.Errorf("took %.0f bytes per second for the speed of the path", b.rate)
	}
}
