package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/wire"
)

// Paired is a machine that proved that it knows the code.
type Paired struct {
	Addr  ident.Address // the key to trust, and where it answered, if not through a relay
	Name  string
	Reach wire.Reach // other ways to reach it
}

// Pair introduces this machine to the one at an address, using a code that is
// shown there. With a relay, it goes through that instead, and the key in the
// address says which machine to ask for. Nothing is trusted because of it.
func Pair(ctx context.Context, id *ident.Identity, at ident.Address, relay ident.Address, code, name string) (Paired, error) {
	addr := at.Addr
	if relay.Key != "" {
		addr, at.Addr = "the other end of the relay", ""
	}
	c := New(id, at, "")
	c.unpinned, c.Relay = true, relay
	defer c.Close()
	var key string
	out := Paired{Addr: at}
	var a tries
	err := c.retry(ctx, &a, func() (link.Conn, error) {
		conn, err := c.connect(ctx)
		if err != nil {
			return nil, err
		}
		if key, err = ident.PeerKey(conn.TLS()); err != nil {
			return conn, err
		}
		// Computed for each connection, so the request cannot simply be repeated.
		p, err := ident.NewPairing(code, conn.TLS(), key, id.Pub)
		if err != nil {
			return conn, err
		}
		params, err := wire.Marshal(wire.Pair{Proof: p.Proof("client"), Name: name})
		if err != nil {
			return conn, err
		}
		st, err := conn.Open(ctx)
		if err != nil {
			return conn, err
		}
		defer st.CancelRead()
		st.SetReadDeadline(time.Now().Add(30 * time.Second)) // a small machine needs a while to check a code
		if err := wire.WriteJSON(st, wire.FRequest, wire.Request{V: wire.Version, Op: "pair", ID: NewID(), TS: time.Now().UnixMilli(), Params: params}); err != nil {
			return conn, err
		}
		a.sent = true
		st.Close()
		ev, err := readEvent(st)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return conn, unfinished(addr)
		}
		if err != nil {
			return conn, err
		}
		var r wire.Pair
		if err := json.Unmarshal(ev.Result, &r); err != nil {
			return conn, err
		}
		if !p.Check("host", r.Proof) {
			return conn, &wire.Error{Code: "pair_failed", Message: "the machine at " + addr + " does not know the code, so it is not the one you want", Executed: wire.ExecNo, Retry: "never"}
		}
		out.Name, out.Reach = ident.ShortName(r.Name), r.Reach
		return conn, nil
	})
	var we *wire.Error
	if err = a.settle(err, "pair", ""); err != nil && !errors.As(err, &we) {
		if a.reached() {
			return Paired{}, unfinished(addr)
		}
		err = &wire.Error{Code: "unreachable", Message: "no access server answers at " + addr + " (" + err.Error() + ")", Executed: wire.ExecNo, Retry: "after_change"}
	}
	out.Addr.Key = key
	return out, err
}

// unfinished is for a proof that was sent and not answered. The host may know us
// by now, and takes the same code from us again.
func unfinished(addr string) error {
	return &wire.Error{Code: "connection_lost", Message: "the machine at " + addr + " did not answer in time; run the same command again while it shows the code",
		Executed: wire.ExecUnknown, Retry: "same_id"}
}
