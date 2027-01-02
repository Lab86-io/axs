package link

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func pair(t *testing.T) (Conn, Conn, net.Conn) {
	t.Parallel()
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
	ca, cb := Mux(a, true), Mux(b, false)
	Admit(cb)
	t.Cleanup(func() { ca.CloseWithError(0, ""); cb.CloseWithError(0, "") })
	return ca, cb, a
}

func TestMuxParallelEcho(t *testing.T) {
	a, b, _ := pair(t)
	ctx := context.Background()
	go func() {
		for {
			s, err := b.Accept(ctx)
			if err != nil {
				return
			}
			go func() { io.Copy(s, s); s.Close() }()
		}
	}()
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			data := make([]byte, 3<<20) // more than one window
			rand.Read(data)
			s, err := a.Open(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			go func() { s.Write(data); s.Close() }()
			got, err := io.ReadAll(s)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("got %d bytes, %v", len(got), err)
			}
		})
	}
	wg.Wait()
}

func TestMuxStalledStreamDoesNotBlockOthers(t *testing.T) {
	a, b, _ := pair(t)
	ctx := context.Background()
	stuck, _ := a.Open(ctx)
	go stuck.Write(make([]byte, 8<<20))
	b.Accept(ctx) // never read
	ok, _ := a.Open(ctx)
	ok.Write([]byte("hi"))
	ok.Close()
	s, err := b.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.SetReadDeadline(time.Now().Add(3 * time.Second))
	if got, err := io.ReadAll(s); string(got) != "hi" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
}

// The property the stdin and upload code depends on.
func TestMuxLossIsNotEOF(t *testing.T) {
	a, b, raw := pair(t)
	ctx := context.Background()
	s1, _ := a.Open(ctx)
	s1.Write([]byte("half"))
	r1, _ := b.Accept(ctx)
	s2, _ := a.Open(ctx)
	s2.Write([]byte("half"))
	r2, _ := b.Accept(ctx)
	io.ReadFull(r1, make([]byte, 4))
	io.ReadFull(r2, make([]byte, 4))
	s2.CancelWrite()
	if _, err := io.ReadAll(r2); !IsReset(err) {
		t.Fatalf("reset read as %v", err)
	}
	raw.Close()
	if _, err := r1.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("lost connection read as %v", err)
	}
}

func TestMuxDatagramAndStop(t *testing.T) {
	a, b, _ := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.SendDatagram([]byte("dg"))
	if g, err := b.ReceiveDatagram(ctx); string(g) != "dg" || err != nil {
		t.Fatal(g, err)
	}
	s, _ := a.Open(ctx)
	r, _ := b.Accept(ctx)
	r.CancelRead()
	var err error
	for i := 0; i < 200 && err == nil; i++ {
		_, err = s.Write(make([]byte, 64<<10))
	}
	if !IsReset(err) {
		t.Fatalf("writing to a stopped stream gave %v", err)
	}
}

// rawMux is a server's side of a connection, and a client that follows no rules.
func rawMux(t *testing.T, serve func(net.Conn) Conn) (Conn, net.Conn) {
	t.Helper()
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
	c := serve(b)
	t.Cleanup(func() { c.CloseWithError(0, ""); a.Close() })
	go io.Copy(io.Discard, a)
	return c, a
}

func rawRecord(typ byte, id uint32, p []byte) []byte {
	b := binary.BigEndian.AppendUint32([]byte{typ}, id)
	return append(binary.BigEndian.AppendUint32(b, uint32(len(p))), p...)
}

// A stranger may send much, but the server keeps little of it until it lets the
// stranger in. Nothing is lost.
func TestMuxStrangers(t *testing.T) {
	t.Parallel()
	c, raw := rawMux(t, func(nc net.Conn) Conn { return Mux(nc, false) })
	const streams, each = 40, 200 << 10 // each fits into a window
	go func() {
		for i := range uint32(streams) {
			raw.Write(rawRecord(mOpen, 2*i+1, nil))
			for range each / maxRecord {
				raw.Write(rawRecord(mData, 2*i+1, make([]byte, maxRecord)))
			}
			raw.Write(rawRecord(mFin, 2*i+1, nil))
		}
	}()
	m := c.(*muxConn)
	for t0 := time.Now(); m.unread.Load() <= strangerBytes; time.Sleep(time.Millisecond) {
		if time.Since(t0) > 10*time.Second {
			t.Fatal("nothing arrives")
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := m.unread.Load(); n > strangerBytes+maxRecord {
		t.Errorf("the server keeps %d bytes for a stranger", n)
	}
	Admit(c)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for range streams {
		s, err := c.Accept(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := io.Copy(io.Discard, s); err != nil || n != each/maxRecord*maxRecord {
			t.Fatal(n, err)
		}
		s.Close()
	}
	if n := m.unread.Load(); n != 0 {
		t.Errorf("%d bytes are still counted", n)
	}
}

// A stranger's data flows for as long as somebody reads it.
func TestMuxStrangerIsRead(t *testing.T) {
	t.Parallel()
	c, raw := rawMux(t, func(nc net.Conn) Conn { return SmallMux(nc, 4, 32<<10) })
	const n = 60
	m := c.(*muxConn)
	room := make(chan struct{}, 3)
	go func() {
		for i := range uint32(n) {
			room <- struct{}{}
			raw.Write(rawRecord(mOpen, 2*i+1, nil))
			raw.Write(rawRecord(mData, 2*i+1, make([]byte, maxRecord)))
			raw.Write(rawRecord(mFin, 2*i+1, nil))
		}
	}()
	open := func(id uint32) bool { m.mu.Lock(); defer m.mu.Unlock(); return m.streams[id] != nil }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i := range n {
		s, err := c.Accept(ctx)
		if err != nil {
			t.Fatal(i, err)
		}
		if i%2 == 0 {
			io.Copy(io.Discard, s)
		}
		s.CancelRead()
		s.Close()
		for open(s.(*muxStream).id) {
			if ctx.Err() != nil {
				t.Fatal("a stream that is over still counts")
			}
			time.Sleep(time.Millisecond)
		}
		<-room
	}
}

func TestMuxFewStreams(t *testing.T) {
	t.Parallel()
	c, raw := rawMux(t, func(nc net.Conn) Conn { return SmallMux(nc, 64, 64<<10) })
	for i := range uint32(100) {
		raw.Write(rawRecord(mOpen, 2*i+1, nil))
	}
	select {
	case <-c.Context().Done():
	case <-time.After(5 * time.Second):
		t.Error("100 streams are fine with it")
	}
}
