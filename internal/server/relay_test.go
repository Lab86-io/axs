package server

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
)

// A reset that one port writes must mean nothing on the other.
func TestPortsHaveTheirOwnResets(t *testing.T) {
	id, err := ident.LoadOrCreate(t.TempDir() + "/host_key")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{id: id}
	if *s.resetKey("") == *s.relayHost(ident.Address{}).Reset {
		t.Error("both ports share a key")
	}
}

// A choice that could not be read at first is not lost.
func TestRelayChoiceIsReadAgain(t *testing.T) {
	s, err := New(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dialed := make(chan struct{}, 1)
	pc := local(t)
	go func() {
		b := make([]byte, 2000)
		for {
			if _, _, err := pc.ReadFrom(b); err != nil {
				return
			}
			select {
			case dialed <- struct{}{}:
			default:
			}
		}
	}()
	p := relayPath(s.state)
	at := ident.Address{Key: s.Key(), Addr: pc.LocalAddr().String()}
	if err := WriteRelay(s.state, &at); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-time.Hour)
	write := func(b []byte) { // without a sign that the file changed
		if err := os.WriteFile(p+".new", b, 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p+".new", when, when)
		if err := rename(p+".new", p); err != nil {
			t.Fatal(err)
		}
	}
	write([]byte("{"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.ServeRelay(ctx) }()
	defer func() { cancel(); <-done }()
	time.Sleep(200 * time.Millisecond)
	write(good)
	select {
	case <-dialed:
	case <-time.After(5 * time.Second):
		t.Error("the server never tried the relay")
	}
}
