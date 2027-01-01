package client

import (
	"sync"
	"sync/atomic"
	"testing"
)

// A server limits clients that it has not let in yet. Many that it will let in
// may still come at once from one address.
func TestManyNewConnections(t *testing.T) {
	for _, tcp := range []bool{false, true} {
		t.Run(map[bool]string{false: "udp", true: "tcp"}[tcp], func(t *testing.T) {
			h, _, id := setup(t)
			var wg sync.WaitGroup
			var bad atomic.Int64
			for range 200 {
				c := h.client(id, "")
				c.mark(markTCP, tcp)
				wg.Go(func() {
					if err := c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil); err != nil {
						bad.Add(1)
						t.Log(err)
					}
				})
			}
			wg.Wait()
			if bad.Load() > 0 {
				t.Errorf("%d of 200 failed", bad.Load())
			}
		})
	}
}
