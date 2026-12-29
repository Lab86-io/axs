package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/wire"
)

// Pair introduces this machine to the one at addr, using a code that is shown
// there. It returns the address with the key to trust, and the machine's name.
func Pair(ctx context.Context, id *ident.Identity, addr, code, name string) (ident.Address, string, error) {
	c := New(id, ident.Address{Addr: addr}, "")
	c.unpinned = true
	defer c.Close()
	var key, there string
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
		there = ident.ShortName(r.Name)
		return conn, nil
	})
	var we *wire.Error
	if err = a.settle(err, "pair", ""); err != nil && !errors.As(err, &we) {
		if a.reached() {
			return ident.Address{}, "", unfinished(addr)
		}
		err = &wire.Error{Code: "unreachable", Message: "no axs server answers at " + addr, Executed: wire.ExecNo, Retry: "after_change"}
	}
	return ident.Address{Key: key, Addr: addr}, there, err
}

// unfinished is for a proof that was sent and not answered. The host may know us
// by now, and takes the same code from us again.
func unfinished(addr string) error {
	return &wire.Error{Code: "connection_lost", Message: "the machine at " + addr + " did not answer in time; run the same command again while it shows the code",
		Executed: wire.ExecUnknown, Retry: "same_id"}
}
