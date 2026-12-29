package client

import (
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/server"
	"github.com/Lab86-io/axs/internal/tailnet"
	"github.com/Lab86-io/axs/internal/wire"
)

// device makes this machine look like one on the owner's tailnet.
func device(d tailnet.Device) func(context.Context) (*tailnet.Net, error) {
	d.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	return func(context.Context) (*tailnet.Net, error) {
		n := &tailnet.Net{Self: tailnet.Device{Name: "host", Self: true, Addrs: []netip.Addr{netip.MustParseAddr("100.70.0.1")}}}
		if d.Self {
			n.Self = d
		} else {
			n.Peers = []tailnet.Device{d}
		}
		return n, nil
	}
}

func rule(key string) server.AuthEntry {
	return server.AuthEntry{Key: key, Caps: wire.Caps{Ops: []string{"*"}}}
}

func info(t *testing.T, c *Client) error {
	return c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil)
}

func TestJoin(t *testing.T) {
	t.Parallel()
	h := startHost(t, rule("tailnet"))
	h.srv.Devices = device(tailnet.Device{Name: "laptop", Mine: true})
	id := newID(t)
	c := h.client(id, "")
	c.NoJoin = true
	wantCode(t, info(t, c), "join")
	auto := h.client(id, "")
	if err := info(t, auto); err != nil { // joins on the way
		t.Fatal(err)
	}
	if err := info(t, c); err != nil {
		t.Fatal(err)
	}
	if err := c.Join(ctxT(t)); err != nil { // asking twice is harmless
		t.Error(err)
	}
	// The key works from that device only, and only while the rule stands.
	path := filepath.Join(h.state, "authorized.json")
	edit := func(f func(e *server.AuthEntry)) {
		t.Helper()
		if err := server.EditAuth(path, func(a *server.AuthFile) error {
			for i := range a.Keys {
				f(&a.Keys[i])
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	other := []netip.Addr{netip.MustParseAddr("100.70.0.9")}
	here := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	edit(func(e *server.AuthEntry) {
		if e.Key == id.Pub {
			if e.Name != "laptop" || e.Rule != "tailnet" || len(e.From) != 1 {
				t.Errorf("saved %+v", e)
			}
			e.From = other
		}
	})
	wantCode(t, info(t, c), "join")
	edit(func(e *server.AuthEntry) {
		if e.Key == id.Pub {
			e.From, e.Blocked = here, true
		}
	})
	wantCode(t, info(t, c), "unauthorized")
	wantCode(t, c.Join(ctxT(t)), "unauthorized")
	wantCode(t, h.client(newID(t), "").Join(ctxT(t)), "unauthorized") // nor a new key from a blocked device
	edit(func(e *server.AuthEntry) { e.Blocked = false })
	if err := info(t, c); err != nil {
		t.Fatal(err)
	}
	edit(func(e *server.AuthEntry) {
		if e.Key == "tailnet" {
			e.Caps = wire.Caps{Ops: []string{"fs.read"}}
		}
	})
	_, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{"x"}}, nil)
	wantCode(t, err, "forbidden") // the rule decides what the key may do
	edit(func(e *server.AuthEntry) {
		if e.Key == "tailnet" {
			e.Key = "tailnet:desktop"
		}
	})
	wantCode(t, info(t, c), "unauthorized")
}

// Only the owner's other devices may join.
func TestWhoMayNotJoin(t *testing.T) {
	t.Parallel()
	for name, d := range map[string]tailnet.Device{
		"someone else's device": {Name: "laptop"},
		"this machine itself":   {Name: "laptop", Mine: true, Self: true},
		"another name":          {Name: "phone", Mine: true},
	} {
		h := startHost(t, rule("tailnet:laptop"))
		if name != "another name" {
			h = startHost(t, rule("tailnet"))
		}
		h.srv.Devices = device(d)
		c := h.client(newID(t), "")
		wantCode(t, info(t, c), "unauthorized")
		wantCode(t, c.Join(ctxT(t)), "unauthorized")
	}
	h := startHost(t) // no rule
	h.srv.Devices = device(tailnet.Device{Name: "laptop", Mine: true})
	wantCode(t, h.client(newID(t), "").Join(ctxT(t)), "unauthorized")
}

// A container on a device shares its address but cannot be called back there.
func TestJoinFromBehindADevice(t *testing.T) {
	t.Parallel()
	h := startHost(t, rule("tailnet"))
	h.srv.Devices = device(tailnet.Device{Name: "laptop", Mine: true})
	c := h.client(newID(t), "")
	c.NoJoin = true
	ask := func(port int) error {
		return c.Call(ctxT(t), "join", wire.JoinParams{Port: uint16(port)}, 0, nil, nil, nil)
	}
	// Nothing listens there.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	wantCode(t, ask(l.Addr().(*net.TCPAddr).Port), "join_failed")
	// Another program with another key does: here, a second AXS server.
	o := startHost(t)
	at, _ := netip.ParseAddrPort(o.addr)
	wantCode(t, ask(int(at.Port())), "unauthorized")
	wantCode(t, info(t, c), "join")
}

func TestWho(t *testing.T) {
	t.Parallel()
	h := startHost(t)
	at := netip.MustParseAddrPort(h.addr)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var got []link.Here
	t0 := time.Now()
	if err := link.Who(ctx, []netip.AddrPort{at}, nil, func(x link.Here) { got = append(got, x) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Key != h.key || got[0].At != at || got[0].Software != wire.Software {
		t.Fatalf("%+v", got)
	}
	if time.Since(t0) > time.Second {
		t.Errorf("took %v though everyone had answered", time.Since(t0))
	}
	// The answer is no longer than the question, and short questions get none.
	for _, n := range []int{20, 511} {
		b := append([]byte("\x00axs who 0\n"), make([]byte, n-11)...)
		if link.AnswerWho(b, link.Here{Key: "k"}) != nil {
			t.Errorf("answered %d bytes", n)
		}
	}
}
