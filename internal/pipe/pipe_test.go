package pipe

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	mrand "math/rand/v2"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/link"
)

func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a.(*net.TCPConn), b.(*net.TCPConn)
}

// Two programs talk through pipes whose link is cut over and over. Every byte
// must arrive once and in order, and half-closing must still work.
func TestSurvivesCuts(t *testing.T) {
	left, leftIn := tcpPair(t)
	right, rightIn := tcpPair(t)
	a, b := New(leftIn), New(rightIn)
	up, down := make([]byte, 24<<20), make([]byte, 9<<20)
	rand.Read(up)
	rand.Read(down)

	cuts := 0
	linked := make(chan struct{})
	go func() {
		defer close(linked)
		for a.Over() == nil || b.Over() == nil {
			x, y := tcpPair(t)
			cl, sv := link.Mux(x, true), link.Mux(y, false)
			ctx := t.Context()
			sa, err := cl.Open(ctx)
			if err != nil {
				continue
			}
			sb, err := sv.Accept(ctx)
			if err != nil {
				continue
			}
			ar, _ := a.State()
			var wg sync.WaitGroup
			// As in the protocol, a says what it has and b goes by that.
			wg.Go(func() { a.Attach(sa, Unknown) })
			wg.Go(func() { b.Attach(sb, ar) })
			cut := time.AfterFunc(time.Duration(3+mrand.IntN(12))*time.Millisecond, func() { cuts++; x.Close(); y.Close() })
			wg.Wait()
			cut.Stop()
			cl.CloseWithError(0, "")
			sv.CloseWithError(0, "")
			if cuts > 2000 {
				t.Error("no progress")
				return
			}
		}
	}()
	var wg sync.WaitGroup
	xfer := func(w, r *net.TCPConn, data []byte) {
		wg.Go(func() {
			for i := 0; i < len(data); i += 1 << 20 {
				w.Write(data[i:min(i+1<<20, len(data))])
				time.Sleep(4 * time.Millisecond)
			}
			w.CloseWrite()
		})
		wg.Go(func() {
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("got %d of %d bytes, %v", len(got), len(data), err)
			}
		})
	}
	xfer(left, right, up)
	xfer(right, left, down)
	wg.Wait()
	select {
	case <-linked:
	case <-time.After(10 * time.Second):
		t.Fatalf("not finished: %v %v", a.Over(), b.Over())
	}
	if !errors.Is(a.Over(), ErrDone) || !errors.Is(b.Over(), ErrDone) {
		t.Fatalf("%v %v", a.Over(), b.Over())
	}
	if cuts < 3 {
		t.Fatalf("only %d cuts; test proved nothing", cuts)
	}
	t.Logf("%d MB intact across %d cuts", (len(up)+len(down))>>20, cuts)
}

func TestResetReachesOtherSide(t *testing.T) {
	left, leftIn := tcpPair(t)
	right, rightIn := tcpPair(t)
	a, b := New(leftIn), New(rightIn)
	x, y := tcpPair(t)
	cl, sv := link.Mux(x, true), link.Mux(y, false)
	sa, _ := cl.Open(t.Context())
	sb, _ := sv.Accept(t.Context())
	go a.Attach(sa, 0)
	go b.Attach(sb, 0)
	left.Write([]byte("hi"))
	buf := make([]byte, 2)
	if _, err := io.ReadFull(right, buf); err != nil {
		t.Fatal(err)
	}
	left.SetLinger(0)
	left.Close() // RST
	right.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := right.Read(buf); err == nil || errors.Is(err, io.EOF) && b.Over() == nil {
		t.Fatalf("reset was not passed on: %v", err)
	}
}

// The local program may read slowly. Finishing must wait for it.
func TestSlowReaderGetsEverything(t *testing.T) {
	left, leftIn := tcpPair(t)
	right, rightIn := tcpPair(t)
	a, b := New(leftIn), New(rightIn)
	x, y := tcpPair(t)
	cl, sv := link.Mux(x, true), link.Mux(y, false)
	sa, _ := cl.Open(t.Context())
	sb, _ := sv.Accept(t.Context())
	go a.Attach(sa, 0)
	go func() {
		b.Attach(sb, 0)
		b.Close() // as the client does once a tunnel is finished
	}()
	const size = 6 << 20
	go func() { left.Write(make([]byte, size)); left.CloseWrite() }()
	right.CloseWrite()
	time.Sleep(200 * time.Millisecond)
	n, err := io.Copy(io.Discard, right)
	if n != size || err != nil {
		t.Fatalf("%d of %d, %v", n, size, err)
	}
}

// link two pipes once, over a connection that stays up.
func join(t *testing.T, a, b *Pipe) {
	x, y := tcpPair(t)
	cl, sv := link.Mux(x, true), link.Mux(y, false)
	sa, err := cl.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sb, err := sv.Accept(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go a.Attach(sa, 0)
	go b.Attach(sb, 0)
}

// A server that refuses an upload answers and hangs up without reading the
// rest. Its answer must still arrive.
func TestAnswerBeforeHangup(t *testing.T) {
	left, leftIn := tcpPair(t)
	right, rightIn := tcpPair(t)
	join(t, New(leftIn), New(rightIn))
	go func() {
		b := make([]byte, 1<<20)
		for {
			if _, err := left.Write(b); err != nil {
				return
			}
		}
	}()
	io.ReadFull(right, make([]byte, 1000))
	answer := bytes.Repeat([]byte("too large\n"), 50_000)
	go func() {
		right.Write(answer)
		time.Sleep(200 * time.Millisecond)
		right.SetLinger(0) // closing with unread input resets the connection
		right.Close()
	}()
	left.SetReadDeadline(time.Now().Add(20 * time.Second))
	got, err := io.ReadAll(left)
	if !bytes.Equal(got, answer) {
		t.Errorf("%d of %d bytes arrived, then %v", len(got), len(answer), err)
	}
}
