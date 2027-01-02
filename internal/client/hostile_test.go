package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/wire"
)

// evilHost speaks the protocol over TCP but answers job.live with whatever
// frame returns.
func evilHost(t *testing.T, frame func(n uint64) []byte) *Client {
	id, me := newID(t), newID(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	conf := ident.ServerTLS(id)
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				tc := tls.Server(nc, conf)
				if tc.Handshake() != nil {
					return
				}
				c := link.Mux(tc, false)
				st, err := c.Accept(t.Context())
				if err != nil {
					return
				}
				_, b, err := wire.ReadFrame(st, wire.MaxFrame)
				if err != nil {
					return
				}
				var req struct {
					Params wire.LiveParams `json:"params"`
				}
				if err := json.Unmarshal(b, &req); err != nil {
					return
				}
				wire.WriteJSON(st, wire.FEvent, wire.Event{Type: "started", Result: []byte(`{"job":"j","input":0}`)})
				for n := uint64(1); c.Context().Err() == nil; n++ {
					f := binary.BigEndian.AppendUint64(nil, req.Params.Tag)
					f = binary.AppendUvarint(f, n) // sequence number
					f = append(f, 0, 0)            // built on the blank screen, no input seen
					out, err := c.Push(t.Context())
					if err != nil {
						return
					}
					out.Write(append(f, frame(n)...))
					out.Close()
				}
			}()
		}
	}()
	c := New(me, ident.Address{Key: id.Pub, Addr: l.Addr().String()}, "")
	t.Cleanup(c.Close)
	return c
}

// A host that keeps sending garbage must not keep the client busy for ever.
func TestGarbageEndsTheSession(t *testing.T) {
	t.Parallel()
	t0 := time.Now()
	c := evilHost(t, func(uint64) []byte { return []byte("\x00garbage") })
	l, err := c.Live(t.Context(), nil, "j", wire.PTY{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("still trying")
	}
	_, err = l.Result()
	wantCode(t, err, "bad_response")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempts > 2*maxFaults+int(time.Since(t0).Seconds()) { // one a second is no burden
		t.Errorf("%d connections for %d faults", l.attempts, maxFaults)
	}
}

// Endless large screens that never move the base forward must not pile up.
func TestScreensDoNotPileUp(t *testing.T) {
	t.Parallel()
	var frames [2][]byte // made once, or a slow machine spends the whole test on it
	for i := range frames {
		h := screen.NewHost(400, 250, new(bytes.Buffer))
		h.Write([]byte(strings.Repeat(string(rune('a'+i))+" ", 40000)))
		frames[i] = screen.Diff(screen.New(1, 1), h.Snapshot(nil))
		h.Close()
	}
	c := evilHost(t, func(n uint64) []byte { return frames[n%2] })
	l, err := c.Live(t.Context(), nil, "j", wire.PTY{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var k *liveLink
	for t0 := time.Now(); time.Since(t0) < 60*time.Second; time.Sleep(20 * time.Millisecond) {
		l.mu.Lock()
		k = l.cur
		l.mu.Unlock()
		if k != nil {
			k.mu.Lock()
			n, fresh := k.seq, 0
			for _, s := range k.states {
				fresh += s.Fresh()
			}
			k.mu.Unlock()
			if fresh > maxFresh {
				t.Fatalf("%d cells held", fresh)
			}
			if n > 60 {
				return
			}
		}
	}
	t.Fatal("the frames did not arrive")
}

// Someone without a key floods pings over TCP and never reads the answers.
func TestPingFlood(t *testing.T) {
	h := startHost(t) // nobody is authorized
	nc, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	nc.(*net.TCPConn).SetReadBuffer(4096)
	tc := tls.Client(nc, ident.ClientTLS(newID(t), h.key, nil))
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	ping := []byte{8, 0, 0, 0, 0, 0, 0, 0, 8, 1, 2, 3, 4, 5, 6, 7, 8}
	burst := bytes.Repeat(ping, 900)
	before := runtime.NumGoroutine()
	for t0 := time.Now(); time.Since(t0) < 2*time.Second; {
		if _, err := tc.Write(burst); err != nil {
			break
		}
	}
	if n := runtime.NumGoroutine() - before; n > 50 {
		t.Errorf("%d goroutines more", n)
	}
}

func dialStranger(t *testing.T, h *host) link.Conn {
	c, err := link.DialTCP(context.Background(), h.addr, nil, ident.ClientTLS(newID(t), h.key, nil))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
