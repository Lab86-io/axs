package link

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/quic"
)

// Wide is how many times as much a /48 of IPv6 may have as one address.
const Wide = 4

// Network is what counts as one address: with IPv6, every customer gets at least
// a whole /64.
func Network(a net.Addr) netip.Prefix {
	p, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Prefix{}
	}
	ip, bits := p.Addr().Unmap().WithZone(""), 32
	if ip.Is6() {
		bits = 64
	}
	n, _ := ip.Prefix(bits)
	return n
}

// Around is the larger network that an IPv6 network is in. Some customers get
// one of those.
func Around(p netip.Prefix) netip.Prefix {
	if p.Bits() == 64 {
		p, _ = p.Addr().Prefix(48)
	}
	return p
}

// Gate counts connections, so that one address cannot shut everyone else out.
type Gate struct {
	max, near int
	mu        sync.Mutex
	all       int
	from      map[netip.Prefix]int
}

// NewGate allows max connections, and near of them from one address.
func NewGate(max, near int) *Gate { return &Gate{max: max, near: near, from: map[netip.Prefix]int{}} }

// Enter takes a place for a connection from a. It returns nil if there is none.
// The place is free again after the first call of leave.
func (g *Gate) Enter(a net.Addr) (leave func()) {
	p := Network(a)
	w := Around(p)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.all >= g.max || g.from[p] >= g.near || g.from[w] >= Wide*g.near {
		return nil
	}
	count := func(n int) {
		g.all += n
		for _, x := range []netip.Prefix{p, w} {
			if g.from[x] += n; g.from[x] == 0 {
				delete(g.from, x)
			}
			if p == w {
				break
			}
		}
	}
	count(1)
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		count(-1)
	})
}

// Count returns how many places are taken, and how many by one address.
func (g *Gate) Count(a net.Addr) (all, near int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.all, g.from[Network(a)]
}

const (
	hasty   = 16  // connections of one address that it may open before it has to show that it is there
	hurried = 200 // the same for everyone together, in a second
)

// Guard makes a QUIC server ask g before it keeps anything for a new client. Such
// a connection leaves g when it ends, or when Admit is called for it. crowded may
// ask for more care about forged addresses.
func (g *Gate) Guard(tr *quic.Transport, crowded func() bool) {
	var sec, n atomic.Int64
	tr.VerifySourceAddress = func(a net.Addr) bool {
		if now := time.Now().Unix(); sec.Swap(now) != now {
			n.Store(0)
		}
		all, near := g.Count(a)
		return n.Add(1) > hurried || near >= hasty || all > g.max/2 || crowded != nil && crowded()
	}
	tr.ConnContext = func(ctx context.Context, c *quic.ClientInfo) (context.Context, error) {
		leave := g.Enter(c.RemoteAddr)
		if leave == nil {
			return nil, errors.New("too many connections")
		}
		context.AfterFunc(ctx, leave)
		return context.WithValue(ctx, place{}, leave), nil
	}
}

type place struct{}

// Admit lifts the limits for strangers from a connection that a server accepted.
func Admit(c Conn) {
	if leave, ok := c.Context().Value(place{}).(func()); ok {
		leave()
	}
	if m, ok := c.(*muxConn); ok {
		m.free.Store(true)
		m.stir()
	}
}
