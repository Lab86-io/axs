package client

import (
	"context"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/relay"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

// startRelay runs a relay and returns its address and a way to stop it.
func startRelay(t *testing.T) (ident.Address, func()) {
	t.Helper()
	id := newID(t)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); relay.New(id, relay.Config{}).Serve(ctx, pc, nil) }()
	stop := func() { cancel(); <-done; pc.Close() }
	t.Cleanup(stop)
	return ident.Address{Key: id.Pub, Addr: pc.LocalAddr().String()}, stop
}

// through makes a host use a relay, and waits until it does.
func (h *host) through(at ident.Address) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.srv.ServeRelay(ctx) }()
	h.t.Cleanup(func() { cancel(); <-done })
	if err := server.WriteRelay(h.state, &at); err != nil {
		h.t.Fatal(err)
	}
	id, err := ident.LoadOrCreate(h.state + "/host_key")
	if err != nil {
		h.t.Fatal(err)
	}
	for range 200 {
		if on, _ := relay.Online(ctx, at, id); on {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("the host does not show up at the relay")
}

func TestOnlyTheRelayKnowsTheWay(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	at, _ := startRelay(t)
	h.through(at)
	c := New(id, ident.Address{Key: h.key}, t.TempDir())
	defer c.Close()
	c.Relay = at
	r := mustExec(t, c, self("args", "hello"))
	if r.Stdout == nil || r.Stdout.Data != `["hello"]` {
		t.Errorf("%+v", r)
	}
	// The host let us in, so the two may now look for each other.
	for n := 0; relay.Route(c.Conn()) != relay.Direct; n++ {
		if n > 500 {
			t.Fatal("no way past the relay was found")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var i wire.Info
	if err := c.Call(ctxT(t), "info", struct{}{}, 0, nil, &i, nil); err != nil || i.Relay != at.String() {
		t.Errorf("%v: the host names %q as its relay", err, i.Relay)
	}

	// Someone without access gets through to the host, and no further.
	d := New(newID(t), ident.Address{Key: h.key}, "")
	defer d.Close()
	d.Relay = at
	wantCode(t, d.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil), "unauthorized")
	time.Sleep(300 * time.Millisecond)
	if relay.Route(d.Conn()) != relay.Relayed {
		t.Error("a stranger was told where the host is")
	}
}

// Away from home, the saved address leads nowhere, or to another machine.
func TestAwayAndHomeAgain(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	at, _ := startRelay(t)
	h.through(at)
	other := startHost(t)
	silent, err := net.ListenPacket("udp", "127.0.0.1:0") // answers nothing, and over TCP it refuses
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	for _, addr := range []string{silent.LocalAddr().String(), other.addr} {
		sessions := t.TempDir()
		var took [3]time.Duration
		for n := range took {
			c := New(id, ident.Address{Key: h.key, Addr: addr}, sessions)
			c.Relay = at
			if first := c.routes()[0].kind; n > 0 && first != "relay" {
				t.Errorf("at %s: being away is not remembered: %s comes first", addr, first)
			}
			t0 := time.Now()
			mustExec(t, c, wire.ExecParams{Script: "exit 0"})
			took[n] = time.Since(t0)
			if relay.Route(c.Conn()) == "" {
				t.Error("this did not go through the relay")
			}
			time.Sleep(50 * time.Millisecond)
			c.Close()
		}
		t.Log(took)

		// Back home, the direct way is found again.
		for n := 0; ; n++ {
			c := New(id, ident.Address{Key: h.key, Addr: h.addr}, sessions)
			c.Relay = at
			mustExec(t, c, wire.ExecParams{Script: "exit 0"})
			way := relay.Route(c.Conn())
			time.Sleep(50 * time.Millisecond)
			c.Close()
			if way == "" {
				break
			}
			if n > 3 {
				t.Fatal("the direct way is not found again")
			}
		}
		if _, err := os.Stat(cacheFor(sessions, h.key+"\x00"+id.Pub).path + markAway); err == nil {
			t.Error("still away")
		}
	}
}

// With both at hand, the relay must not be asked.
func TestHomeNeedsNoRelay(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	at, _ := startRelay(t)
	h.through(at)
	c := h.client(id, t.TempDir())
	c.Relay = at
	mustExec(t, c, wire.ExecParams{Script: "exit 0"})
	if w := relay.Route(c.Conn()); w != "" {
		t.Error("went through the relay:", w)
	}
}

func TestPairingThroughARelay(t *testing.T) {
	t.Parallel()
	h := startHost(t)
	at, _ := startRelay(t)
	h.through(at)
	code := ident.NewCode()
	open(t, h, code, wire.Caps{Ops: []string{"*"}})
	hid, _ := ident.LoadOrCreate(h.state + "/host_key")
	plate, err := relay.Plate(ctxT(t), at, hid)
	if err != nil {
		t.Fatal(err)
	}
	key, err := relay.Find(ctxT(t), at, plate)
	if err != nil {
		t.Fatal(err)
	}
	id := newID(t)
	_, err = Pair(ctxT(t), id, ident.Address{Key: key}, at, secret(ident.NewCode()), "x")
	wantCode(t, err, "pair_failed")
	p, err := Pair(ctxT(t), id, ident.Address{Key: key}, at, secret(code), "x")
	if err != nil || p.Addr.Key != h.key || p.Addr.Addr != "" || p.Reach.Relay != at.String() {
		t.Fatal(p, err)
	}
	c := New(id, p.Addr, "")
	defer c.Close()
	c.Relay = at
	if err := c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil); err != nil {
		t.Error(err)
	}
}

func TestOfflineAtTheRelay(t *testing.T) {
	t.Parallel()
	at, stop := startRelay(t)
	c := New(newID(t), ident.Address{Key: newID(t).Pub}, "")
	defer c.Close()
	c.Relay, c.RetryFor = at, 500*time.Millisecond
	e := wantCode(t, c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil), "offline")
	if !strings.Contains(e.Message, "not connected to it") || e.Executed != wire.ExecNo {
		t.Error(e)
	}
	stop()
	wantCode(t, c.Call(ctxT(t), "info", struct{}{}, 0, nil, nil, nil), "unreachable")
}

// A tailnet lets this machine in, but only from its tailnet address. If the relay
// is faster, its refusal must not be the last word.
func TestRefusedAtTheRelay(t *testing.T) {
	t.Parallel()
	h := startOn(t, device(tailnet.Device{Name: "laptop", Mine: true}), rule("tailnet"))
	at, _ := startRelay(t)
	h.through(at)
	id := newID(t)
	box := newMiddlebox(t, h.addr)
	sessions := t.TempDir()
	dial := func() *Client {
		c := New(id, ident.Address{Key: h.key, Addr: box.pc.LocalAddr().String()}, sessions)
		c.NoTCP = true // the box passes only UDP
		c.Relay = at
		t.Cleanup(c.Close)
		return c
	}
	slow := 2 * relayAfter
	for n, lag := range []time.Duration{slow, slow, 0} {
		box.setLag(lag)
		c := dial()
		errs := make(chan error, 1+3*n) // the first one joins
		for range cap(errs) {
			go func() { errs <- info(t, c) }()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Errorf("when the direct way takes %v: %v", lag, err)
			}
		}
		if w := relay.Route(c.Conn()); w != "" {
			t.Error("still goes through the relay:", w)
		}
		if c.marked(markAway) || lag > 0 && !c.marked(markHome) {
			t.Error("remembered the wrong way")
		}
		c.Close()
	}

	// Where the host's own address is silent, the refusal stands.
	c := New(newID(t), ident.Address{Key: h.key, Addr: "127.0.0.1:1"}, "")
	defer c.Close()
	c.NoTCP, c.NoJoin, c.Relay = true, true, at
	t0 := time.Now()
	if err := info(t, c); err == nil || time.Since(t0) > 2*homeFirst {
		t.Errorf("%v after %v", err, time.Since(t0))
	}
}

func TestRoutes(t *testing.T) {
	id := newID(t)
	for _, x := range []struct {
		name, host string
		noTCP      bool
		marks      []string
		want       string
	}{
		{"usual", "h:1", false, nil, "udp relay tcp relay-tcp"},
		{"no address", "", false, nil, "relay relay-tcp"},
		{"no address, TCP", "", false, []string{markRelayTCP}, "relay-tcp relay"},
		{"away", "h:1", false, []string{markAway}, "relay relay-tcp udp tcp"},
		{"UDP only", "h:1", true, nil, "udp relay"},
		{"UDP only, no address", "", true, []string{markRelayTCP}, "relay"},
		{"UDP only, away", "h:1", true, []string{markAway, markRelayTCP}, "relay udp"},
	} {
		c := New(id, ident.Address{Key: id.Pub, Addr: x.host}, "")
		c.Relay, c.NoTCP = ident.Address{Key: id.Pub, Addr: "r:1"}, x.noTCP
		for _, m := range x.marks {
			c.mark(m, true)
		}
		var got []string
		for _, r := range c.routes() {
			got = append(got, r.kind)
			if slices.Contains(x.marks, markAway) && r.after >= offlineAfter {
				t.Errorf("%s: %s only starts after %v", x.name, r.kind, r.after)
			}
		}
		if s := strings.Join(got, " "); s != x.want {
			t.Errorf("%s: %s, want %s", x.name, s, x.want)
		}
	}
}
