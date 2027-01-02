package client

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/relay"
	"github.com/Lab86-io/access/internal/wire"
)

const (
	relayAfter = 250 * time.Millisecond // silence before the relay is asked too
	hedgeAfter = 900 * time.Millisecond // silence on UDP before TCP is tried too
	dialLimit  = 8 * time.Second
	memory     = 10 * time.Minute // how long to believe what was found out

	// offlineAfter is how long the host's own address may be silent once the
	// relay has said that the host is not connected to it.
	offlineAfter = 2500 * time.Millisecond

	// homeFirst is the same for a host that refuses us at the relay.
	homeFirst = 3 * time.Second
)

// What dialling finds out is remembered across processes.
const (
	markTCP      = ".tcp"  // UDP is blocked on the way to the host
	markAway     = ".away" // the host is not on this network, so the relay comes first
	markHome     = ".home" // it lets us in only from this network, so the relay comes last
	markRelayTCP = ".relay-tcp"
)

func (c *Client) marked(m string) bool {
	if t, ok := c.marks[m]; ok {
		return time.Since(t) < memory
	}
	if c.cache == nil {
		return false
	}
	st, err := os.Stat(c.cache.path + m)
	return err == nil && time.Since(st.ModTime()) < memory
}

func (c *Client) mark(m string, on bool) {
	if !on {
		if c.marked(m) && c.cache != nil {
			os.Remove(c.cache.path + m)
		}
		c.marks[m] = time.Time{}
		return
	}
	c.marks[m] = time.Now()
	if c.cache != nil {
		os.MkdirAll(filepath.Dir(c.cache.path), 0o700)
		os.WriteFile(c.cache.path+m, nil, 0o600)
	}
}

// route is one way to reach the host, and how long the ones before it may be
// silent first.
type route struct {
	kind  string // udp, tcp, relay or relay-tcp
	after time.Duration
	dial  func(context.Context) (link.Conn, error)
}

// routes needs c.mu.
func (c *Client) routes() []route {
	udp := route{"udp", 0, func(ctx context.Context) (link.Conn, error) { return link.DialQUIC(ctx, c.host.Addr, c.tls(true)) }}
	tcp := route{"tcp", hedgeAfter, func(ctx context.Context) (link.Conn, error) {
		return link.DialTCP(ctx, c.host.Addr, c.Via, c.tls(false))
	}}
	if len(c.Via) > 0 {
		tcp.after = 0
		return []route{tcp}
	}
	var direct []route
	switch {
	case c.host.Addr == "":
	case c.NoTCP:
		direct = []route{udp}
	case c.marked(markTCP):
		tcp.after, udp.after = 0, hedgeAfter
		direct = []route{tcp, udp}
	default:
		direct = []route{udp, tcp}
	}
	if c.Relay.Key == "" {
		return direct
	}
	through := func(kind string, tcp bool) route {
		return route{kind, 0, func(ctx context.Context) (link.Conn, error) {
			var tickets tls.ClientSessionCache
			if c.sessions != "" {
				tickets = cacheFor(c.sessions, "relay\x00"+c.Relay.Key)
			}
			return relay.Dial(ctx, c.Relay, c.host.Key, c.tls(true), tickets, tcp)
		}}
	}
	relays := []route{through("relay", false), through("relay-tcp", true)}
	if c.NoTCP {
		relays = relays[:1]
	} else if c.marked(markRelayTCP) {
		slices.Reverse(relays)
	}
	first := relayAfter
	switch {
	case len(direct) == 0:
		first = 0
	case c.marked(markAway):
		first = 0
		for i := range direct { // both before offlineAfter
			direct[i].after = 2*hedgeAfter + time.Duration(i)*relayAfter
		}
	case c.marked(markHome):
		first = homeFirst
	}
	for i := range relays {
		relays[i].after = first + time.Duration(i)*hedgeAfter
	}
	all := append(direct, relays...)
	slices.SortStableFunc(all, func(a, b route) int { return cmp.Compare(a.after, b.after) })
	return all
}

// goHome is for an error on a connection that came through the relay. A host that
// refuses us there may still let us in from its own network, as a tailnet does.
// goHome returns true if that host answers on its own address. From then on, the
// relay is left alone.
func (c *Client) goHome(ctx context.Context, conn link.Conn, err error) bool {
	var we *wire.Error
	if !errors.As(err, &we) || we.Code != "unauthorized" && we.Code != "join" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case conn == nil || relay.Route(conn) == "" || c.host.Addr == "":
		return false
	case c.Relay.Key == "": // another request got here first
		return true
	case time.Since(c.stayed) < 30*time.Second:
		return false
	}
	through := c.Relay
	c.Relay, c.fresh = ident.Address{}, true
	defer func() { c.fresh = false }()
	ctx, cancel := context.WithTimeout(ctx, homeFirst)
	defer cancel()
	direct, err := c.dial(ctx)
	if err != nil {
		c.Relay, c.stayed = through, time.Now()
		return false
	}
	c.mark(markAway, false)
	c.mark(markHome, true)
	c.closeLocked()
	c.conn = direct
	return true
}

// home checks whether the host is on this network again, for the next time.
func (c *Client) home() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	quic, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	conn, err := link.DialQUIC(quic, c.host.Addr, c.tls(false))
	if err != nil && !c.NoTCP {
		conn, err = link.DialTCP(ctx, c.host.Addr, nil, c.tls(false))
	}
	if err != nil {
		return
	}
	conn.CloseWithError(0, "")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.homeAt = time.Now()
	c.mark(markAway, false)
}

// learn remembers which route worked. It needs c.mu.
func (a *attempt) learn(kind string) {
	c := a.c
	switch kind {
	case "tcp":
		if len(c.Via) == 0 {
			c.mark(markTCP, true)
		}
	case "relay-tcp":
		c.mark(markRelayTCP, true)
	}
	if c.Relay.Key != "" && c.host.Addr != "" && c.homeAt.Before(a.began) {
		c.mark(markAway, kind == "relay" || kind == "relay-tcp")
	}
}

func confirmed(conn link.Conn) bool {
	select {
	case <-conn.HandshakeComplete():
		return true
	default: // early data went out, but nobody has answered yet
		return false
	}
}

// attempt is a set of routes that are tried one after the other, each starting
// while the ones before it are still silent.
type attempt struct {
	c      *Client
	ctx    context.Context
	cancel context.CancelFunc
	routes []route
	began  time.Time
	next   int // the first route that has not started
	left   int // routes that have not ended
	got    chan result
}

type result struct {
	kind string
	conn link.Conn
	err  error
}

func (a *attempt) start() {
	r := a.routes[a.next]
	a.next++
	a.left++
	go func() { conn, err := r.dial(a.ctx); a.got <- result{r.kind, conn, err} }()
}

// due fires when the next route should start.
func (a *attempt) due() <-chan time.Time {
	if a.next == len(a.routes) {
		return nil
	}
	return time.After(time.Until(a.began.Add(a.routes[a.next].after)))
}

// stop makes sure that whatever is still dialling does not leak.
func (a *attempt) stop() {
	a.cancel()
	left := a.left
	go func() {
		for range left {
			if r := <-a.got; r.conn != nil {
				r.conn.CloseWithError(0, "")
			}
		}
	}()
}

// dial returns the first connection that any route gives. Needs c.mu.
func (c *Client) dial(parent context.Context) (link.Conn, error) {
	rs := c.routes()
	if len(rs) == 0 {
		return nil, errors.New("no address is known for this machine, and no relay")
	}
	if c.host.Addr != "" && c.Relay.Key != "" && c.marked(markAway) {
		go c.home()
	}
	a := &attempt{c: c, routes: rs, began: time.Now(), got: make(chan result, 2*len(rs))}
	a.ctx, a.cancel = context.WithTimeout(parent, dialLimit)
	a.start()
	var first error
	var offline <-chan time.Time
	for {
		select {
		case <-offline:
			a.stop()
			return nil, first
		case <-a.due():
			a.start()
		case r := <-a.got:
			a.left--
			if r.err == nil {
				if confirmed(r.conn) {
					a.learn(r.kind)
					a.stop()
				} else {
					go a.watch(r)
				}
				return r.conn, nil
			}
			var km *ident.KeyMismatch
			if first == nil || errors.As(first, &km) || errors.Is(r.err, relay.ErrOffline) {
				first = r.err
			}
			if offline == nil && errors.Is(r.err, relay.ErrOffline) {
				offline = time.After(time.Until(a.began.Add(offlineAfter)))
			}
			// Another machine may have the address on this network. The relay
			// still finds the right one.
			over := final(parent, r.err) != nil && (c.Relay.Key == "" || parent.Err() != nil)
			if over || a.left == 0 && (a.next == len(rs) || a.ctx.Err() != nil) {
				a.stop()
				return nil, first
			}
			if a.left == 0 {
				a.start()
			}
		}
	}
}

// watch replaces a connection that carried early data if the host only answers
// on another route. Requests in flight fail and are sent again under the same
// ids.
func (a *attempt) watch(w result) {
	defer a.stop()
	c := a.c
	for {
		select {
		case <-w.conn.HandshakeComplete():
			c.mu.Lock()
			defer c.mu.Unlock()
			a.learn(w.kind)
			return
		case <-w.conn.Context().Done():
			return
		case <-a.ctx.Done():
			return
		case <-a.due():
			a.start()
		case r := <-a.got:
			a.left--
			if r.err != nil {
				continue
			}
			if !confirmed(r.conn) { // it has to do better than the first
				a.left++
				go func() {
					select {
					case <-r.conn.HandshakeComplete():
						a.got <- r
					case <-r.conn.Context().Done():
						a.got <- result{r.kind, nil, context.Cause(r.conn.Context())}
					case <-a.ctx.Done():
						r.conn.CloseWithError(0, "")
						a.got <- result{r.kind, nil, a.ctx.Err()}
					}
				}()
				continue
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.conn != w.conn || confirmed(w.conn) {
				r.conn.CloseWithError(0, "")
				return
			}
			a.learn(r.kind)
			c.conn = r.conn
			w.conn.CloseWithError(0, "")
			return
		}
	}
}
