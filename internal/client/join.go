package client

import (
	"context"
	"crypto/tls"
	"net"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

// mayJoin is true once, unless joining is off or happens through a command.
func (c *Client) mayJoin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ok := !c.joined && !c.NoJoin && len(c.Via) == 0 && c.host.Addr != ""
	c.joined = true
	return ok
}

// Join asks a host that lets in the user's own tailnet devices to accept this
// one. The host calls back to the address it sees, to be sure that the request
// came from the device itself.
func (c *Client) Join(ctx context.Context) error {
	c.mayJoin()                            // or the request below would end up here again
	u, err := net.Dial("udp", c.host.Addr) // sends nothing; it picks our address
	if err != nil {
		return err
	}
	at := u.LocalAddr().(*net.UDPAddr)
	u.Close()
	conf := ident.ServerTLS(c.id)
	conf.VerifyConnection = func(cs tls.ConnectionState) error {
		got, err := ident.PeerKey(cs)
		if err == nil && got != c.host.Key {
			err = &ident.KeyMismatch{Want: c.host.Key, Got: got}
		}
		return err
	}
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: at.IP, Zone: at.Zone})
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func() { tls.Server(nc, conf).HandshakeContext(ctx); nc.Close() }()
		}
	}()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	return c.Call(ctx, "join", wire.JoinParams{Port: port}, 0, nil, nil, nil)
}
