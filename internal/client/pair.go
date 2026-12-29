package client

import (
	"context"
	"encoding/json"
	"errors"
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
	err := c.retry(ctx, func() (link.Conn, error) {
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
		st.Close()
		ev, err := readEvent(st)
		if err != nil {
			return conn, err
		}
		var a wire.Pair
		if err := json.Unmarshal(ev.Result, &a); err != nil {
			return conn, err
		}
		if !p.Check("host", a.Proof) {
			return conn, &wire.Error{Code: "pair_failed", Message: "the machine at " + addr + " does not know the code, so it is not the one you want", Executed: wire.ExecNo, Retry: "never"}
		}
		there = ident.ShortName(a.Name)
		return conn, nil
	})
	var we *wire.Error
	if err != nil && !errors.As(err, &we) {
		err = &wire.Error{Code: "unreachable", Message: "no axs server answers at " + addr, Executed: wire.ExecNo, Retry: "after_change"}
	}
	return ident.Address{Key: key, Addr: addr}, there, err
}
