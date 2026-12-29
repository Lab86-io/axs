package link

import (
	"bytes"
	"context"
	"crypto/rand"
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
