package server

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/quic"
)

// once sends one packet, and hears nothing.
type once struct {
	net.PacketConn
	sent atomic.Bool
	done context.Context
}

func (o *once) WriteTo(b []byte, a net.Addr) (int, error) {
	if o.sent.Swap(true) {
		return len(b), nil
	}
	return o.PacketConn.WriteTo(b, a)
}

func (o *once) ReadFrom([]byte) (int, net.Addr, error) { <-o.done.Done(); return 0, nil, net.ErrClosed }

func local(t *testing.T) net.PacketConn {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc
}

// Hellos that nobody finishes must not pile up, whoever seems to send them.
func TestHalfHellos(t *testing.T) {
	s, err := New(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pc := local(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.serveQUIC(ctx, pc)
	id, err := ident.LoadOrCreate(t.TempDir() + "/key")
	if err != nil {
		t.Fatal(err)
	}
	for range 60 {
		tr := &quic.Transport{Conn: &once{PacketConn: local(t), done: ctx}}
		go tr.DialEarly(ctx, pc.LocalAddr(), ident.ClientTLS(id, s.Key(), nil), link.QUICConfig(false))
		time.Sleep(6 * time.Millisecond)
	}
	if n, _ := s.strangers.Count(pc.LocalAddr()); n < 5 || n > 20 {
		t.Errorf("60 half hellos made %d connections", n)
	}
	// A client that is really there gets in.
	c, err := link.DialQUIC(ctx, pc.LocalAddr().String(), ident.ClientTLS(id, s.Key(), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	select {
	case <-c.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Error("no answer")
	}
}
