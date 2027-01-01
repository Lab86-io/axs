//go:build !windows

package client

import (
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/relay"
	"github.com/Lab86-io/axs/internal/tailnet"
)

// Terminals and tunnels send requests in ways of their own, and a refusal at the
// relay must not end those either.
func TestStreamsRefusedAtTheRelay(t *testing.T) {
	t.Parallel()
	h := startHost(t, rule("tailnet"))
	h.srv.Devices = device(tailnet.Device{Name: "laptop", Mine: true})
	at, _ := startRelay(t)
	h.through(at)
	id := newID(t)
	if err := info(t, h.client(id, "")); err != nil { // joins
		t.Fatal(err)
	}
	box := newMiddlebox(t, h.addr)
	box.setLag(2 * relayAfter)
	dial := func() *Client {
		c := New(id, ident.Address{Key: h.key, Addr: box.pc.LocalAddr().String()}, "")
		c.NoTCP = true // the box passes only UDP
		c.Relay = at
		t.Cleanup(c.Close)
		return c
	}
	c := dial()
	waitFor(t, goLive(t, c, tty("echo welcome; exec cat")), 10*time.Second, "welcome")
	if w := relay.Route(c.Conn()); w != "" {
		t.Error("the terminal goes through the relay:", w)
	}
	_, theirs := localPair(t)
	wantCode(t, dial().Tunnel(ctxT(t), "", "127.0.0.1:1", theirs), "connect_failed")
}
