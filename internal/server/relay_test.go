package server

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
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
	// Clients hear about the relay in use, even while the file cannot be read.
	write([]byte("{"))
	if r := s.reach(); r.Relay != at.String() {
		t.Errorf("clients hear %q", r.Relay)
	}
}

func TestPairingAndRelay(t *testing.T) {
	state := t.TempDir()
	relay := func(host string) *ident.Address {
		id, err := ident.LoadOrCreate(t.TempDir() + "/key")
		if err != nil {
			t.Fatal(err)
		}
		return &ident.Address{Key: id.Pub, Addr: host + ":443"}
	}
	a, b := relay("a.example"), relay("b.example")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uses := func(what string, want string) {
		t.Helper()
		if now, err := relayBefore(state); err != nil || now != want {
			t.Errorf("%s: the relay is %s, %v; want %s", what, now, err, want)
		}
	}
	open := func(code string) {
		t.Helper()
		p := Pairing{Code: code, Expires: time.Now().Add(time.Minute).Unix()}
		must(p.Open(state))
	}

	open("first")
	must(WriteRelay(state, a))
	open("second")
	must(ClosePairing(state, "first"))
	uses("the first code was given up after the second replaced it", a.String())
	if p := ReadPairing(state); p == nil || p.Code != "second" || p.Before != "none" {
		t.Fatalf("the second code: %+v", p)
	}
	must(ClosePairing(state, "second"))
	uses("both codes are closed", "none")

	// A choice for good changes nothing else about the code.
	open("third")
	p := LastPairing(state)
	p.By, p.Failed = "someone", true
	must(p.write(state))
	must(ChooseRelay(state, b))
	if p := LastPairing(state); p.By != "someone" || !p.Failed || p.Code != "third" {
		t.Errorf("the code is %+v", p)
	}
	open("fourth")
	must(WriteRelay(state, a))
	must(ChooseRelay(state, nil))
	must(ClosePairing(state, "fourth"))
	uses("turned off for good", "off")

	// A file that cannot be read does not count as off.
	open("fifth")
	must(os.WriteFile(relayPath(state), []byte("{"), 0o600))
	must(ClosePairing(state, "fifth"))
	uses("the file was broken", "off")

	// The code is closed even if the relay cannot be put back yet.
	open("sixth")
	p = LastPairing(state)
	p.Before = "nonsense"
	must(p.write(state))
	if err := ClosePairing(state, "sixth"); err == nil {
		t.Error("nobody heard that the relay stays")
	}
	if p := LastPairing(state); ReadPairing(state) != nil || p == nil {
		t.Errorf("the code should be closed and remembered: %+v", p)
	}
	p.Expires, p.Before = 0, "none"
	must(p.write(state))
	must(cleanUp(state))
	uses("the next try", "none")
	if LastPairing(state) != nil {
		t.Error("the code is still there")
	}
}
