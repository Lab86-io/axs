package congestion

import (
	"math/rand/v2"
	"time"

	"github.com/Lab86-io/access/internal/quic/internal/monotime"
	"github.com/Lab86-io/access/internal/quic/internal/protocol"
	"github.com/Lab86-io/access/internal/quic/internal/utils"
	"github.com/Lab86-io/access/internal/quic/qlogwriter"
)

// bbrSender follows the model of BBR: it measures how fast the path delivers
// and how long it takes, sends at that rate, and does not take a single lost
// packet for a full network. Reno does, which makes it slow on Wi-Fi, mobile
// networks and long distances.
//
// It differs from BBR version 1 in two ways. Heavy loss (over 15% in a round
// trip) lowers a ceiling on the data under way, so that a small buffer or a rate
// limiter is not flooded forever. And looking for a shorter round trip halves
// the data under way instead of nearly stopping it.
type bbrSender struct {
	rttStats        *utils.RTTStats
	pacer           *pacer
	maxDatagramSize protocol.ByteCount

	cwnd    protocol.ByteCount
	ceiling protocol.ByteCount // set after heavy loss, else 0

	sent          map[protocol.PacketNumber]bbrPacket
	inFlight      protocol.ByteCount
	delivered     protocol.ByteCount
	deliveredTime monotime.Time
	firstSent     monotime.Time // when the latest delivered packet was sent
	lastSent      monotime.Time
	blocked       bool               // the window, not a lack of data, held us back
	limitedUntil  protocol.ByteCount // until this much is delivered, samples only show how little there was to send

	nextRound   protocol.ByteCount
	roundAcked  protocol.ByteCount
	roundLost   protocol.ByteCount
	phaseLost   bool
	rates       [bbrRounds]float64 // best rate in each of the latest rounds, bytes per second
	rateRound   int
	rateRotate  bool
	rate        float64 // the best of rates
	minRTT      time.Duration
	minRTTStamp monotime.Time

	mode      bbrMode
	full      bool // the path's speed is known
	fullRate  float64
	fullCount int

	phase      int
	phaseStart monotime.Time
	probeDone  monotime.Time
}

type bbrPacket struct {
	sent, deliveredTime, firstSent monotime.Time
	size, delivered                protocol.ByteCount
	limited                        bool
}

type bbrMode uint8

const (
	bbrStartup  bbrMode = iota // double the rate every round trip
	bbrDrain                   // empty the queue that startup built
	bbrProbeBW                 // hold the rate, and try a little more now and then
	bbrProbeRTT                // send less for a moment, to see the bare round trip
)

const (
	bbrRounds     = 10
	bbrHighGain   = 2.885 // the smallest gain that doubles the rate each round trip
	bbrRTTExpiry  = 10 * time.Second
	bbrProbeTime  = 200 * time.Millisecond
	bbrMinPackets = 4
	bbrHeavyLoss  = 0.15
)

var bbrPhases = [...]float64{1.25, 0.75, 1, 1, 1, 1, 1, 1}

var _ SendAlgorithm = &bbrSender{}

// NewBBRSender has the signature of NewRenoSender, which it replaces.
func NewBBRSender(rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, _ bool, _ qlogwriter.Recorder) *bbrSender {
	return &bbrSender{
		rttStats:        rttStats,
		pacer:           newPacer(initialMaxDatagramSize),
		maxDatagramSize: initialMaxDatagramSize,
		cwnd:            initialCongestionWindow * initialMaxDatagramSize,
		sent:            map[protocol.PacketNumber]bbrPacket{},
	}
}

func (b *bbrSender) gains() (pacing, window float64) {
	switch b.mode {
	case bbrStartup:
		return bbrHighGain, bbrHighGain
	case bbrDrain:
		return 1 / bbrHighGain, bbrHighGain
	case bbrProbeBW:
		return bbrPhases[b.phase], 2
	}
	return 1, 1
}

func (b *bbrSender) pacingRate() bandwidth {
	gain, _ := b.gains()
	rtt := b.rttStats.SmoothedRTT()
	if rtt == 0 {
		rtt = protocol.TimerGranularity
	}
	// Never slower than the smallest window allows, or the first one while the
	// path's speed is unknown.
	floor := float64(bbrMinPackets*b.maxDatagramSize) / rtt.Seconds()
	if !b.full {
		floor = gain * float64(initialCongestionWindow*b.maxDatagramSize) / rtt.Seconds()
	}
	return bandwidth(max(gain*b.rate, floor, float64(b.maxDatagramSize))) * bytesPerSecond
}

func (b *bbrSender) TimeUntilSend() monotime.Time { return b.pacer.TimeUntilSend(b.pacingRate()) }

func (b *bbrSender) HasPacingBudget(now monotime.Time) bool {
	return b.pacer.Budget(now, b.pacingRate()) >= b.maxDatagramSize
}

func (b *bbrSender) CanSend(inFlight protocol.ByteCount) bool {
	b.inFlight = inFlight
	if inFlight < b.GetCongestionWindow() {
		return true
	}
	b.blocked = true
	return false
}

func (b *bbrSender) GetCongestionWindow() protocol.ByteCount {
	w := b.cwnd
	if b.mode == bbrProbeRTT {
		w = min(w, b.probeWindow())
	}
	if b.ceiling > 0 {
		w = min(w, b.ceiling)
	}
	return max(w, bbrMinPackets*b.maxDatagramSize)
}

func (b *bbrSender) probeWindow() protocol.ByteCount { return b.bdp() / 2 }

// bdp is what the path holds when nothing waits in a queue.
func (b *bbrSender) bdp() protocol.ByteCount {
	return protocol.ByteCount(b.rate * b.minRTT.Seconds())
}

func (b *bbrSender) OnPacketSent(now monotime.Time, pn protocol.PacketNumber, size protocol.ByteCount, eliciting bool) {
	if !eliciting {
		// Acknowledgements are free. A side that mostly receives would otherwise
		// spend its allowance on them and hold back the window updates that the
		// other side waits for.
		return
	}
	rate := b.pacingRate()
	b.pacer.SentPacket(now, size, rate)
	if b.inFlight == 0 {
		b.firstSent, b.deliveredTime = now, now
	}
	if !b.lastSent.IsZero() && !b.blocked {
		// A pause longer than pacing asks for means there was nothing to send.
		pause := time.Duration(float64(b.pacer.maxBurstSize(rate)) / float64(rate/bytesPerSecond) * float64(time.Second))
		if now.Sub(b.lastSent) > pause+5*time.Millisecond {
			b.limitedUntil = b.delivered + b.inFlight + size
		}
	}
	b.lastSent, b.blocked = now, false
	b.inFlight += size
	b.sent[pn] = bbrPacket{sent: now, deliveredTime: b.deliveredTime, firstSent: b.firstSent,
		size: size, delivered: b.delivered, limited: b.delivered < b.limitedUntil}
}

func (b *bbrSender) OnPacketAcked(pn protocol.PacketNumber, size, _ protocol.ByteCount, now monotime.Time) {
	b.delivered += size
	b.deliveredTime = now
	b.roundAcked += size
	b.inFlight = max(0, b.inFlight-size)
	p, ok := b.sent[pn]
	if !ok {
		return
	}
	delete(b.sent, pn)
	b.firstSent = max(b.firstSent, p.sent)

	expired := b.updateRTT(now, now.Sub(p.sent))
	newRound := p.delivered >= b.nextRound
	if newRound {
		b.nextRound, b.rateRotate = b.delivered, true
	}
	if took := max(now.Sub(p.deliveredTime), p.sent.Sub(p.firstSent)); took > 0 {
		b.sample(float64(b.delivered-p.delivered)/took.Seconds(), p.limited)
	}
	if newRound {
		// While the receiver's window holds us back, no sample says how fast the
		// path is. But a window's worth of packets that waits in a queue shows
		// that it is full. A few packets do not: the queue may be someone else's.
		b.endRound(now, p.limited, now.Sub(p.sent) > b.minRTT*3/2 && b.roundAcked >= b.cwnd/2)
	}
	b.advance(now, expired, p.limited)
	b.grow(size)
}

func (b *bbrSender) updateRTT(now monotime.Time, rtt time.Duration) (expired bool) {
	if rtt <= 0 {
		return false
	}
	expired = b.minRTT > 0 && now.Sub(b.minRTTStamp) > bbrRTTExpiry
	if b.minRTT == 0 || rtt <= b.minRTT || expired {
		b.minRTT, b.minRTTStamp = rtt, now
	}
	return expired
}

func (b *bbrSender) sample(rate float64, limited bool) {
	if limited && rate <= b.rate {
		return
	}
	if b.rateRotate {
		b.rateRotate = false
		b.rateRound = (b.rateRound + 1) % bbrRounds
		b.rates[b.rateRound] = 0
	}
	b.rates[b.rateRound] = max(b.rates[b.rateRound], rate)
	b.rate = 0
	for _, r := range b.rates {
		b.rate = max(b.rate, r)
	}
}

func (b *bbrSender) endRound(now monotime.Time, limited, queued bool) {
	loss := float64(b.roundLost) / float64(b.roundLost+b.roundAcked)
	heavy := loss > bbrHeavyLoss && b.roundLost >= bbrMinPackets*b.maxDatagramSize
	b.roundAcked, b.roundLost = 0, 0

	switch {
	case heavy && b.full:
		b.ceiling = max(b.GetCongestionWindow()*4/5, b.bdp()/2)
	case b.ceiling > 0 && !limited:
		if b.ceiling += b.ceiling / 8; b.ceiling > b.window(2) {
			b.ceiling = 0
		}
	}
	if !b.full && (!limited || queued) {
		if b.rate >= b.fullRate*1.25 {
			b.fullRate, b.fullCount = b.rate, 0
		} else if b.fullCount++; b.fullCount >= 3 || heavy {
			b.full = true
		}
	}
	// Packets that the connection gave up on without telling us.
	if len(b.sent) > 2*int(b.inFlight/b.maxDatagramSize)+1024 {
		for pn, p := range b.sent {
			if now.Sub(p.sent) > time.Minute {
				delete(b.sent, pn)
			}
		}
	}
}

func (b *bbrSender) advance(now monotime.Time, expired, limited bool) {
	switch b.mode {
	case bbrStartup:
		if b.full {
			b.mode = bbrDrain
		}
	case bbrDrain:
		if b.inFlight <= b.bdp() {
			b.probeBandwidth(now)
		}
	case bbrProbeBW:
		if expired && !limited {
			b.mode, b.probeDone = bbrProbeRTT, 0
			return
		}
		next := now.Sub(b.phaseStart) > b.minRTT
		switch gain := bbrPhases[b.phase]; {
		case gain > 1:
			next = next && (b.phaseLost || limited || float64(b.inFlight) >= gain*float64(b.bdp()))
		case gain < 1:
			next = next || b.inFlight <= b.bdp()
		}
		if next {
			b.phase, b.phaseStart, b.phaseLost = (b.phase+1)%len(bbrPhases), now, false
		}
	case bbrProbeRTT:
		if b.probeDone.IsZero() {
			if b.inFlight <= b.GetCongestionWindow() {
				b.probeDone = now.Add(max(bbrProbeTime, b.minRTT))
			}
		} else if now.After(b.probeDone) {
			b.minRTTStamp = now
			b.probeBandwidth(now)
		}
	}
}

func (b *bbrSender) probeBandwidth(now monotime.Time) {
	b.mode, b.phaseStart, b.phaseLost = bbrProbeBW, now, false
	if b.phase = rand.IntN(len(bbrPhases)); b.phase == 1 { // flows that start together should not probe together
		b.phase = 0
	}
}

// window leaves room above the path's own capacity for acknowledgements that
// arrive in clumps.
func (b *bbrSender) window(gain float64) protocol.ByteCount {
	return protocol.ByteCount(gain*float64(b.bdp())) + 3*b.pacer.maxBurstSize(b.pacingRate())
}

func (b *bbrSender) grow(acked protocol.ByteCount) {
	_, gain := b.gains()
	target := b.window(gain)
	if b.full {
		b.cwnd = min(b.cwnd+acked, target)
	} else if b.cwnd < target || b.delivered < initialCongestionWindow*b.maxDatagramSize {
		b.cwnd += acked
	}
	b.cwnd = min(max(b.cwnd, bbrMinPackets*b.maxDatagramSize), protocol.MaxCongestionWindowPackets*b.maxDatagramSize)
}

func (b *bbrSender) OnCongestionEvent(pn protocol.PacketNumber) {
	p, ok := b.sent[pn]
	if !ok {
		return
	}
	delete(b.sent, pn)
	b.inFlight = max(0, b.inFlight-p.size)
	b.roundLost += p.size
	b.phaseLost = true
}

// OnECNCongestionEvent counts a marked packet as half a lost one.
func (b *bbrSender) OnECNCongestionEvent(_ protocol.PacketNumber, marked int64, _ monotime.Time) {
	b.roundLost += protocol.ByteCount(marked) * b.maxDatagramSize / 2
	b.phaseLost = true
}

func (b *bbrSender) MaybeExitSlowStart()                  {}
func (b *bbrSender) OnSpuriousLoss(protocol.PacketNumber) {}

func (b *bbrSender) SetMaxDatagramSize(s protocol.ByteCount) {
	b.maxDatagramSize = s
	b.pacer.SetMaxDatagramSize(s)
}
