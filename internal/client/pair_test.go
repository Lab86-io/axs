package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func secret(code string) string { s, _ := ident.ParseCode(code); return s }

func open(t *testing.T, h *host, code string, caps wire.Caps) {
	t.Helper()
	p := server.Pairing{Code: secret(code), Expires: time.Now().Add(time.Minute).Unix(), Entry: server.AuthEntry{Caps: caps}}
	if err := p.Open(h.state); err != nil {
		t.Fatal(err)
	}
}

// Checking a code takes much of the processor, on purpose, and with the race
// detector even more. So the tests here come one after the other, before those
// that run in parallel. On a small machine they would not be done in time.

func TestPairing(t *testing.T) {
	h := startHost(t)
	id, code := newID(t), ident.NewCode()
	pair := func(id *ident.Identity, code string) (Paired, error) {
		return Pair(ctxT(t), id, ident.Address{Addr: h.addr}, ident.Address{}, secret(code), "laptop.example.com")
	}
	_, err := pair(id, code)
	wantCode(t, err, "not_pairing")

	open(t, h, code, wire.Caps{Ops: []string{"fs.read"}})
	other := ident.NewCode()
	_, err = pair(id, other)
	wantCode(t, err, "pair_failed")
	a, err := pair(id, code)
	if err != nil || a.Addr.Key != h.key || a.Name == "" {
		t.Fatal(a, err)
	}
	if err := info(t, h.client(id, "")); err != nil {
		t.Error("the key was not let in:", err)
	}
	f, err := server.LoadAuth(filepath.Join(h.state, "authorized.json"))
	if err != nil || len(f.Keys) != 1 || f.Keys[0].Name != "laptop" || len(f.Keys[0].Caps.Ops) != 1 || f.Keys[0].Caps.Ops[0] != "fs.read" {
		t.Errorf("saved %+v %v", f, err)
	}
	// The answer may have been lost, so the same key may ask again. Nobody else.
	if _, err := pair(id, code); err != nil {
		t.Error("asking twice:", err)
	}
	_, err = pair(newID(t), code)
	wantCode(t, err, "not_pairing")
}

func TestPairingEndsAfterWrongTries(t *testing.T) {
	h := startHost(t)
	code := ident.NewCode()
	open(t, h, code, wire.Caps{Ops: []string{"*"}})
	for range 5 {
		_, err := Pair(ctxT(t), newID(t), ident.Address{Addr: h.addr}, ident.Address{}, secret(ident.NewCode()), "x")
		wantCode(t, err, "pair_failed")
	}
	_, err := Pair(ctxT(t), newID(t), ident.Address{Addr: h.addr}, ident.Address{}, secret(code), "x")
	wantCode(t, err, "not_pairing")
	if p := server.ReadPairing(h.state); p == nil || !p.Failed {
		t.Error("the owner is not told")
	}
	// A new code starts over.
	code = ident.NewCode()
	open(t, h, code, wire.Caps{Ops: []string{"*"}})
	if _, err := Pair(ctxT(t), newID(t), ident.Address{Addr: h.addr}, ident.Address{}, secret(code), "x"); err != nil {
		t.Error(err)
	}
}

// Someone between the two machines sees and passes on everything, but cannot
// become part of the pairing.
func TestPairingWithSomeoneInTheMiddle(t *testing.T) {
	h := startHost(t)
	code := ident.NewCode()
	open(t, h, code, wire.Caps{Ops: []string{"*"}})
	evil := newID(t)
	l, err := tls.Listen("tcp", "127.0.0.1:0", ident.ServerTLS(evil))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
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
				in := link.Mux(nc, false)
				out := New(evil, ident.Address{Addr: h.addr}, "")
				out.unpinned = true
				up, err := out.connect(context.Background())
				if err != nil {
					return
				}
				a, _ := in.Accept(context.Background())
				b, _ := up.Open(context.Background())
				go func() { io.Copy(b, a); b.Close() }()
				io.Copy(a, b)
				a.Close()
			}()
		}
	}()
	c, cancel := context.WithTimeout(ctxT(t), 20*time.Second)
	defer cancel()
	_, err = Pair(c, newID(t), ident.Address{Addr: l.Addr().String()}, ident.Address{}, secret(code), "x")
	wantCode(t, err, "pair_failed")
	if f, _ := server.LoadAuth(filepath.Join(h.state, "authorized.json")); len(f.Keys) != 0 {
		t.Errorf("the host let in %+v", f.Keys)
	}
}

// A machine that merely answers must not be taken for the one with the code.
func TestPairingWithAnImpostor(t *testing.T) {
	l, err := tls.Listen("tcp", "127.0.0.1:0", ident.ServerTLS(newID(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		nc, err := l.Accept()
		if err != nil || nc.(*tls.Conn).Handshake() != nil {
			return
		}
		st, err := link.Mux(nc, false).Accept(context.Background())
		if err != nil {
			return
		}
		_, b, _ := wire.ReadFrame(st, wire.MaxRequest)
		var req wire.Request
		json.Unmarshal(b, &req)
		// Sending the client's own proof back must not work either.
		wire.WriteJSON(st, wire.FEvent, wire.Event{Type: "result", Result: req.Params})
		st.Close()
	}()
	_, err = Pair(ctxT(t), newID(t), ident.Address{Addr: l.Addr().(*net.TCPAddr).String()}, ident.Address{}, secret(ident.NewCode()), "x")
	wantCode(t, err, "pair_failed")
}

func TestCodesAreReadAsTyped(t *testing.T) {
	for in, want := range map[string][2]string{"K7QM-2XPD": {"K7QM2XPD"}, "k7qm2xpd": {"K7QM2XPD"}, " k7qm 2xpd ": {"K7QM2XPD"},
		"K7QM-2XPD-R4FW": {"K7QM2XPD", "R4FW"}, "k7qm2xpdr4tz": {"K7QM2XPD", "R4TZ"}} {
		if code, plate := ident.ParseCode(in); code != want[0] || plate != want[1] {
			t.Errorf("%q was read as %q and %q", in, code, plate)
		}
	}
	for _, s := range []string{"", "K7QM-2XP", "K7QM-2XPDA", "K7QM-2XP0", "robot", "K7QM-2XPI", "K7QM-2XPD-R4", "K7QM-2XPD-R4TZA"} {
		if got, _ := ident.ParseCode(s); got != "" {
			t.Errorf("%q was read as %q", s, got)
		}
	}
	for range 100 {
		if c := ident.NewCode(); len(secret(c)) != 8 {
			t.Error(c)
		}
	}
}
