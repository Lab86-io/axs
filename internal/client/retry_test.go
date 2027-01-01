//go:build !windows

package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/wire"
)

// fake is a host that does with each request what the test says. n counts them.
func fake(t *testing.T, serve func(n int, st link.Stream, conn link.Conn)) (id *ident.Identity, addr string) {
	t.Helper()
	id = newID(t)
	l, err := tls.Listen("tcp", "127.0.0.1:0", ident.ServerTLS(id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	// Nobody else may answer at the same port over UDP.
	if u, err := net.ListenPacket("udp", l.Addr().String()); err == nil {
		t.Cleanup(func() { u.Close() })
	}
	var n atomic.Int32
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				if nc.(*tls.Conn).Handshake() != nil {
					return
				}
				conn := link.Mux(nc, false)
				for {
					st, err := conn.Accept(context.Background())
					if err != nil {
						return
					}
					go func() {
						wire.ReadFrame(st, wire.MaxRequest)
						serve(int(n.Add(1)), st, conn)
					}()
				}
			}()
		}
	}()
	return id, l.Addr().(*net.TCPAddr).String()
}

func fakeClient(t *testing.T, serve func(n int, st link.Stream, conn link.Conn)) *Client {
	host, addr := fake(t, serve)
	c := New(newID(t), ident.Address{Key: host.Pub, Addr: addr}, "")
	t.Cleanup(c.Close)
	return c
}

func answer(st link.Stream, body string) {
	wire.WriteFrame(st, wire.FEvent, []byte(body))
	st.Close()
}

// The first packets to a host that has restarted are thrown away. Piped input in
// them must not be.
func TestPipedInputSurvivesARestart(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	sess := t.TempDir()
	a := h.client(id, sess)
	mustExec(t, a, sh("true"))
	a.Close()
	for _, size := range []int{6, 3 << 20} {
		h.stop()
		h.start()
		in := bytes.Repeat([]byte("hello\n"), size/6)
		var out bytes.Buffer
		c := h.client(id, sess)
		r, err := c.Run(ctxT(t), sh("cat"), Streams{Stdin: bytes.NewReader(in), Stdout: &out, Stderr: io.Discard})
		if err != nil || r.Reason != "" || !bytes.Equal(out.Bytes(), in) {
			t.Fatalf("%d of %d bytes arrived; %+v %v", out.Len(), len(in), r, err)
		}
		c.Close()
	}
}

// Losing the answer of a long command must not count as having tried for long.
func TestLongCommandIsAskedForAgain(t *testing.T) {
	_, c, _ := setup(t)
	c.RetryFor = time.Second
	time.AfterFunc(2*time.Second, func() { drop(c) })
	r, err := c.Exec(ctxT(t), NewID(), sh("sleep 3; echo done"), nil)
	if err != nil || r.Stdout.Data != "done\n" || !r.Replayed {
		t.Fatalf("%+v %v", r, err)
	}
}

// A refusal only speaks for the attempt it answers, unless the host remembers it.
func TestRefusalAfterALostAttempt(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]string{"forbidden": wire.ExecUnknown, "unauthorized": wire.ExecUnknown, "too_many_jobs": wire.ExecUnknown,
		"spawn_failed": wire.ExecNo, "not_found": wire.ExecNo} {
		c := fakeClient(t, func(n int, st link.Stream, conn link.Conn) {
			if n == 1 {
				conn.CloseWithError(9, "lost")
				return
			}
			answer(st, `{"type":"error","error":{"code":"`+code+`","message":"","executed":"no","retry":"never"}}`)
		})
		_, err := c.Exec(ctxT(t), NewID(), sh("x"), nil)
		if e := wantCode(t, err, code); e.Executed != want || (want == wire.ExecUnknown) != (e.Job != "") {
			t.Errorf("%s: %+v", code, e)
		}
		// Without a lost attempt the host is believed.
		_, err = c.Exec(ctxT(t), NewID(), sh("x"), nil)
		if e := wantCode(t, err, code); e.Executed != wire.ExecNo {
			t.Errorf("%s: %+v", code, e)
		}
	}
}

// A job that has started did happen, whatever the host says later.
func TestRefusalAfterTheStart(t *testing.T) {
	t.Parallel()
	c := fakeClient(t, func(n int, st link.Stream, conn link.Conn) {
		if n == 1 {
			wire.WriteFrame(st, wire.FEvent, []byte(`{"type":"started"}`))
			time.Sleep(50 * time.Millisecond)
			conn.CloseWithError(9, "lost")
			return
		}
		answer(st, `{"type":"error","error":{"code":"unauthorized","message":"","executed":"no","retry":"never"}}`)
	})
	_, err := c.Run(ctxT(t), sh("x"), Streams{Stdout: io.Discard, Stderr: io.Discard})
	if e := wantCode(t, err, "unauthorized"); e.Executed != wire.ExecYes || e.Job == "" {
		t.Errorf("%+v", e)
	}
}

// Requests share a connection, so one broken stream must not end the others.
func TestBrokenStreamBreaksAlone(t *testing.T) {
	t.Parallel()
	arrived, other := make(chan struct{}), make(chan struct{})
	c := fakeClient(t, func(n int, st link.Stream, conn link.Conn) {
		switch n {
		case 1:
			close(arrived)
			<-other
			answer(st, `{"type":"result","result":{"job":"first"}}`)
		case 2:
			st.CancelWrite()
		case 3:
			st.Close() // ends without an answer
		default:
			answer(st, `{"type":"result","result":{"job":"second"}}`)
		}
	})
	type result struct {
		r   *wire.JobResult
		err error
	}
	first := make(chan result, 1)
	go func() { r, err := c.Exec(ctxT(t), NewID(), sh("x"), nil); first <- result{r, err} }()
	<-arrived
	conn := c.Conn()
	r, err := c.Exec(ctxT(t), NewID(), sh("x"), nil)
	if err != nil || r.Job != "second" || c.Conn() != conn {
		t.Fatalf("%+v %v, same connection: %v", r, err, c.Conn() == conn)
	}
	close(other)
	if x := <-first; x.err != nil || x.r.Job != "first" {
		t.Fatalf("%+v %v", x.r, x.err)
	}
}

// The host may have let us in, so this must not say that nothing happened.
func TestPairingWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	_, addr := fake(t, func(_ int, _ link.Stream, conn link.Conn) { conn.CloseWithError(9, "lost") })
	_, err := Pair(ctxT(t), newID(t), ident.Address{Addr: addr}, ident.Address{}, "ABCD2345", "x")
	if e := wantCode(t, err, "connection_lost"); e.Executed != wire.ExecUnknown {
		t.Errorf("%+v", e)
	}
}
