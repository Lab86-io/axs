package client

import (
	"testing"
	"time"
)

// The network may disappear between the last packets of a handshake, until the
// server has given up. The client believes that it is connected by then.
func TestOutageDuringHandshake(t *testing.T) {
	for _, gap := range []time.Duration{3 * time.Second, 7 * time.Second, 11 * time.Second} {
		t.Run(gap.String(), func(t *testing.T) {
			h, _, id := setup(t)
			m := newMiddlebox(t, h.addr)
			var began time.Time
			m.mu.Lock()
			m.lose = func(_ string, up bool) bool {
				if !up && began.IsZero() {
					began = time.Now()
				}
				return up && !began.IsZero() && time.Since(began) < gap
			}
			m.mu.Unlock()
			c := h.via(id, m.pc.LocalAddr().String(), "")
			c.NoTCP = true
			start := time.Now()
			if err := c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start) - gap; d > 5*time.Second {
				t.Errorf("it took %v after the network was back", d)
			}
		})
	}
}
