package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/relay"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/term"
	"github.com/Lab86-io/access/internal/wire"
)

// machine is one search result.
type machine struct {
	Name     string  `json:"name"`
	State    string  `json:"state"`
	Where    string  `json:"where"` // tailscale, network, relay, direct, ssh or saved
	Addr     string  `json:"address,omitempty"`
	OS       string  `json:"os,omitempty"`
	Software string  `json:"software,omitempty"`
	MS       float64 `json:"ms,omitempty"` // time for one request
	Seen     string  `json:"seen,omitempty"`

	was   string      // its state in the last search, while this one has not reached it
	reach *wire.Reach // what it says about itself, if it did
	away  bool        // it was reached with the help of a relay
}

const (
	ready    = "ready"
	stranger = "not allowed" // access runs there but does not let this machine in
	found    = "new"         // the same, on a network that cannot vouch for it
	bare     = "no access"   // on the tailnet, without a server
	checking = "checking"
	silent   = "no answer"
	offline  = "offline"
)

var ranks = []string{ready, found, stranger, checking, bare, silent, offline}

func rank(m machine) int {
	if m.State == checking && m.was != "" {
		return slices.Index(ranks, m.was)
	}
	return slices.Index(ranks, m.State)
}

func byUse(a, b machine) int {
	if d := rank(a) - rank(b); d != 0 {
		return d
	}
	return strings.Compare(a.Name, b.Name)
}

// search looks in the saved hosts, on the tailnet and on the local network. It
// calls update as it learns more, never twice at once. A machine without a
// state is not one of its own after all.
func search(ctx context.Context, update func(machine)) error {
	saved, err := loadHosts()
	if err != nil {
		return err
	}
	var mu sync.Mutex
	put := func(m machine) { mu.Lock(); defer mu.Unlock(); update(m) }
	last := lastSeen()
	names := map[string]string{} // host key to saved name
	if id, err := os.Stat(filepath.Join(stateDir(), "host_key")); err == nil && !id.IsDir() {
		if own, err := ident.LoadOrCreate(filepath.Join(stateDir(), "host_key")); err == nil {
			names[own.Pub] = ""
		}
	}
	type target struct {
		m    machine
		addr ident.Address
		h    hostEntry
	}
	var known []target
	for n, h := range saved {
		addr, err := ident.ParseAddress(h.Addr)
		if err != nil {
			continue
		}
		t := target{machine{Name: n, State: checking, Where: "saved", Addr: addr.Addr}, addr, h}
		if addr.Addr == "" {
			t.m.Where = "relay"
		}
		host, _, _ := net.SplitHostPort(addr.Addr)
		if ip, err := netip.ParseAddr(host); len(h.Via) > 0 {
			t.m.Where = "ssh"
		} else if err == nil && tailnet.Contains(ip) {
			t.m.Where = "tailscale"
		} else if err == nil && ip.IsPrivate() {
			t.m.Where = "network"
		}
		names[addr.Key] = n
		known = append(known, t)
		put(t.m)
	}

	var wg sync.WaitGroup
	silents := map[string]target{} // by key; guarded by mu
	moved := map[string]string{}   // key to the address it answers at now; guarded by mu
	told := map[string]machine{}   // by saved name; guarded by mu
	devices := make(chan struct{}) // closed once net is known
	var tn *tailnet.Net
	for _, t := range known {
		wg.Go(func() {
			relayed := t.h.relay().Key != ""
			at, limit := t.addr.Addr, longPatience
			if relayed { // what one address says does not settle it
				at = ""
			} else if len(t.h.Via) > 0 {
				at, limit = "", searchLimit
			}
			ctx, cancel := patient(ctx, at, limit)
			defer cancel()
			var away atomic.Pointer[tailnet.Device]
			go func() {
				up := at == "" || last[t.m.Name].was == ready
				short, known := time.After(patience), devices
				for {
					select {
					case <-ctx.Done():
						return
					case <-short:
						if short = nil; !up {
							cancel()
						}
					case <-known: // Tailscale knows at once that a machine is off
						known = nil
						host, _, _ := net.SplitHostPort(at)
						if tn == nil || at == "" {
							continue
						}
						if d := tn.Named(host); d != nil && !d.Online {
							away.Store(d)
							cancel()
						} else if d != nil {
							up = true
						}
					}
				}
			}()
			m := probe(ctx, t.m, t.addr, t.h)
			if d := away.Load(); d != nil && m.State == silent {
				m.State, m.Seen, m.OS = offline, ago(d.Seen), d.OS
				put(m)
				return
			}
			if m.State == silent || m.State == offline {
				mu.Lock()
				silents[t.addr.Key] = t
				mu.Unlock()
			} else if m.reach != nil {
				mu.Lock()
				told[t.m.Name] = m
				mu.Unlock()
			}
			put(m)
		})
	}
	// heard handles an answer from a machine under a name of its own.
	heard := func(m machine, h link.Here, vouched bool) {
		if n, ok := names[h.Key]; ok {
			if n != "" {
				mu.Lock()
				moved[h.Key] = h.At.String()
				mu.Unlock()
			}
			if n != m.Name {
				put(machine{Name: m.Name}) // already listed under the name it was saved by
			}
			return
		}
		if _, err := ident.Parse(h.Key); err != nil {
			return
		}
		m.Addr, m.Software = h.At.String(), h.Software
		if !vouched {
			m.State = found
			put(m)
			return
		}
		wg.Go(func() {
			addr := ident.Address{Key: h.Key, Addr: h.At.String()}
			put(probe(ctx, m, addr, hostEntry{}))
		})
	}
	wg.Go(func() {
		n, err := tailnet.Read(ctx)
		tn = n
		close(devices)
		if err != nil {
			return
		}
		for i := range n.Peers {
			d := &n.Peers[i]
			if d.Phone() || !d.Mine && !d.Tagged && d.Online || len(d.Addrs) == 0 {
				continue
			}
			mine := slices.IndexFunc(known, func(t target) bool {
				host, _, _ := net.SplitHostPort(t.addr.Addr)
				return n.Named(host) == d
			})
			m := machine{Name: d.Name, State: checking, Where: "tailscale", OS: d.OS}
			if !d.Online {
				if mine < 0 && (d.Mine || d.Tagged) {
					m.State, m.Seen = offline, ago(d.Seen)
					put(m)
				}
				continue
			}
			if mine >= 0 {
				continue // being asked already
			}
			put(m)
			wg.Go(func() {
				p := netip.AddrPortFrom(d.Addrs[0], wire.DefaultPort)
				limit := patience
				if was := last[d.Name].was; was == ready || was == stranger {
					limit = longPatience
				}
				ctx, cancel := patient(ctx, p.String(), limit)
				defer cancel()
				answered := false
				link.Who(ctx, []netip.AddrPort{p}, nil, func(h link.Here) { answered = true; heard(m, h, true) })
				if answered {
					return
				}
				if m.State = bare; !errors.Is(context.Cause(ctx), errRefused) {
					m.State = silent
				}
				put(m)
			})
		}
	})
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, nearbyLimit)
		defer cancel()
		link.Who(ctx, nil, link.Broadcasts(wire.DefaultPort), func(h link.Here) {
			heard(machine{Name: safe(h.Name), Where: "network"}, h, false)
		})
	})
	wg.Wait()
	for n, m := range told {
		h, r, far := saved[n], *m.reach, m.away
		if a, err := ident.ParseAddress(h.Addr); err == nil && far && moved[a.Key] != "" {
			r.At = moved[a.Key] // it was seen there just now
		}
		updateHost(n, h, learnReach(h, r, far))
	}
	// A saved machine that got a new address still has its key, so it is safe
	// to follow it.
	for key, t := range silents {
		at, ok := moved[key]
		if !ok || at == t.addr.Addr || len(t.h.Via) > 0 {
			continue
		}
		t.addr.Addr, t.m.Addr = at, at
		t.h.Addr = t.addr.String()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		if m := probe(ctx, t.m, t.addr, t.h); m.State != silent && saveHost(t.m.Name, t.h) == nil {
			put(m)
		}
		cancel()
	}
	return nil
}

var errRefused = errors.New("nothing listens there")

// patient gives a machine time to answer. A refused connection says at once
// what silence says late, if there is an address to ask.
func patient(ctx context.Context, addr string, limit time.Duration) (context.Context, context.CancelFunc) {
	ctx, stop := context.WithTimeout(ctx, limit)
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		if addr == "" {
			return
		}
		t := time.Now()
		var d net.Dialer
		nc, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			nc.Close()
		} else if refused(err) {
			select { // UDP alone may be open
			case <-time.After(max(time.Since(t)/2, 60*time.Millisecond)):
				cancel(errRefused)
			case <-ctx.Done():
			}
		}
	}()
	return ctx, func() { cancel(nil); stop() }
}

func refused(err error) bool {
	var n syscall.Errno
	return errors.As(err, &n) && (n == syscall.ECONNREFUSED || n == 10061) // the second is Windows
}

// probe finds out whether this machine may use a host.
func probe(ctx context.Context, m machine, addr ident.Address, h hostEntry) machine {
	c := dialEntry(addr, h)
	c.NoJoin = true // looking around must not change anything
	if h.relay().Key != "" {
		c.RetryFor = 0 // one attempt goes every way there is
	}
	defer c.Close()
	var i wire.Info
	t0 := time.Now()
	err := c.Call(ctx, "info", struct{}{}, 0, nil, &i, nil)
	var we *wire.Error
	switch {
	case err == nil:
		m.State, m.Software, m.MS = ready, i.Version, float64(time.Since(t0).Microseconds())/1000
		m.reach = &i.Reach
		if conn := c.Conn(); conn != nil {
			if way := relay.Route(conn); way != "" {
				m.away, m.Where = true, "relay"
				if way == relay.Direct {
					m.Where = "direct"
				}
			}
		}
		if m.OS = i.OS; m.OS == "darwin" { // as Tailscale calls it
			m.OS = "macOS"
		}
	case errors.As(err, &we) && we.Code == "join":
		m.State = ready
	case errors.As(err, &we) && we.Code == "unauthorized":
		m.State = stranger
	case errors.As(err, &we) && we.Code == "offline":
		m.State = offline
	default:
		m.State = silent
	}
	return m
}

func ago(t time.Time) string {
	d := time.Since(t)
	say := func(n int, unit string) string {
		if n != 1 {
			unit += "s"
		}
		return fmt.Sprintf("seen %d %s ago", n, unit)
	}
	switch {
	case t.Year() < 2000: // Tailscale does not know
		return ""
	case d < time.Minute: // or in the future, if the clocks differ
		return "seen just now"
	case d < time.Hour:
		return say(int(d.Minutes()), "minute")
	case d < 48*time.Hour:
		return say(int(d.Hours()), "hour")
	}
	return say(int(d.Hours()/24), "day")
}

// meet finds a machine that was never saved, by its name on the tailnet, and
// saves it. No key needs to be compared by hand: Tailscale already proved which
// device is at that address.
func meet(ctx context.Context, name string) (hostEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	user, host := splitUser(name)
	if user != "" {
		user += "@"
	}
	none := func(n *tailnet.Net) error {
		if s := similar(host, n); s != "" {
			return wire.Refuse("unknown_host", "no machine called %q; did you mean %s?", name, user+s)
		}
		return wire.Refuse("unknown_host", "no saved machine called %q; access find lists what is in reach, and access up %s sets one up over ssh", name, name)
	}
	var h hostEntry
	n, err := tailnet.Read(ctx)
	if err != nil {
		return h, none(nil)
	}
	d := n.Named(host)
	if d == nil {
		return h, none(n)
	}
	if saved, err := loadHosts(); err == nil && saved[d.Name].Addr != "" {
		return saved[d.Name], nil
	}
	if d.Self {
		return h, wire.Refuse("unknown_host", "%s is this machine", d.Name)
	}
	if !d.Online {
		return h, wire.Refuse("offline", "%s is offline on Tailscale %s", d.Name, ago(d.Seen))
	}
	var there link.Here
	ask, stop := context.WithTimeout(ctx, 4*time.Second)
	link.Who(ask, []netip.AddrPort{netip.AddrPortFrom(d.Addrs[0], wire.DefaultPort)}, nil, func(x link.Here) { there = x })
	stop()
	if there.Key == "" {
		return h, wire.Refuse("no_server", "%s is on your tailnet, but no access server answers there; if ssh works, set it up with: access up %s%s", d.Name, user, d.Name)
	}
	addr := ident.Address{Key: there.Key, Addr: there.At.String()}
	if _, err := ident.Parse(addr.Key); err != nil {
		return h, err
	}
	h = hostEntry{Addr: addr.String(), SSH: []string{d.Name}}
	c := dialEntry(addr, h)
	defer c.Close()
	err = c.Call(ctx, "info", struct{}{}, 0, nil, nil, nil) // joins if it has to
	var we *wire.Error
	if errors.As(err, &we) && we.Code == "unauthorized" {
		return h, wire.Refuse("unauthorized", "%s runs access but does not let this machine in; on %s run: access authorize tailnet (or from here, if ssh works: access up %s%s)", d.Name, d.Name, user, d.Name)
	}
	if err != nil {
		return h, err
	}
	return h, saveHost(d.Name, h)
}

// similar suggests a name for one that was mistyped.
func similar(name string, n *tailnet.Net) string {
	names := hostNames()
	if n != nil {
		for i := range n.Peers {
			if d := &n.Peers[i]; !d.Phone() && (d.Mine || d.Tagged) {
				names = append(names, d.Name)
			}
		}
	}
	best, near := "", 3
	for _, x := range names {
		d := distance(strings.ToLower(name), strings.ToLower(x))
		if strings.HasPrefix(x, name) && len(name) > 1 {
			d = 1
		}
		if d < near && d < len(name) {
			best, near = x, d
		}
	}
	return best
}

// distance counts the letters to change, add or remove to turn a into b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diag := row[0]
		row[0] = i + 1
		for j := range len(b) {
			d := diag
			if a[i] != b[j] {
				d = min(diag, row[j], row[j+1]) + 1
			}
			diag, row[j+1] = row[j+1], d
		}
	}
	return row[len(b)]
}

func (m machine) matches(text string) bool {
	hay := strings.ToLower(strings.Join([]string{m.Name, m.State, m.Where, m.Addr, m.OS}, " "))
	for _, w := range strings.Fields(strings.ToLower(text)) {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// where is how the machine is reached, in words.
func (m machine) where() string {
	return map[string]string{"tailscale": "Tailscale", "network": "local network", "relay": "through the relay", "direct": "direct", "ssh": "through ssh", "saved": m.Addr}[m.Where]
}

func (m machine) detail() string {
	switch {
	case m.MS > 0:
		return fmt.Sprintf("%.0f ms", m.MS)
	case m.State == found:
		return "access pair " + m.Name
	case m.State == bare || m.State == stranger:
		return "access up " + m.target()
	}
	return m.Seen
}

// target is what ssh can reach it by.
func (m machine) target() string {
	if m.Where == "network" {
		host, _, _ := net.SplitHostPort(m.Addr)
		return host
	}
	return m.Name
}

const (
	searchLimit = 5 * time.Second
	patience    = 1500 * time.Millisecond // for one machine that says nothing
	nearbyLimit = 400 * time.Millisecond  // for answers from the local network

	// A machine that is probably up gets longer. After a quiet time, Tailscale
	// can need seconds to find the way to it again.
	longPatience = 4 * time.Second
)

// The last search is kept, so that the next one has something to show at once.
func seenPath() string { return filepath.Join(home(), "seen.json") }

func lastSeen() map[string]machine {
	var ms []machine
	b, err := os.ReadFile(seenPath())
	if err != nil || json.Unmarshal(b, &ms) != nil {
		return map[string]machine{}
	}
	all := map[string]machine{}
	for _, m := range ms {
		m.Name = safe(m.Name)
		if m.was, m.MS = m.State, 0; m.State != offline {
			m.State = checking
		}
		all[m.Name] = m
	}
	return all
}

func note(all map[string]machine, m machine) {
	if m.State == "" {
		delete(all, m.Name)
	} else {
		all[m.Name] = m
	}
}

// keep remembers a complete search and drops what it did not see again.
func keep(all map[string]machine) {
	ms := []machine{}
	for n, m := range all {
		if m.was != "" {
			delete(all, n)
			continue
		}
		if m.State == checking {
			m.State = silent
			all[n] = m
		}
		ms = append(ms, m)
	}
	slices.SortFunc(ms, byUse)
	saveFile(seenPath(), ms)
}

func cmdFind(ctx context.Context, fs *flag.FlagSet, in []string) {
	asJSON := fs.Bool("json", false, "")
	a := parse(fs, in)
	text := strings.Join(a.pos, " ")
	ctx, cancel := context.WithTimeout(ctx, searchLimit)
	defer cancel()
	pick := func(all map[string]machine) (ms []machine) {
		for _, m := range all {
			if m.matches(text) {
				ms = append(ms, m)
			}
		}
		slices.SortFunc(ms, byUse)
		return ms
	}
	all := lastSeen()
	var live lines
	if !*asJSON && xterm.IsTerminal(int(os.Stdout.Fd())) {
		live.draw(table(pick(all)))
	} else {
		live.off = true
	}
	if err := search(ctx, func(m machine) { note(all, m); live.draw(table(pick(all))) }); err != nil {
		die(err)
	}
	keep(all)
	ms := pick(all)
	live.draw(nil)
	if *asJSON {
		for _, m := range ms {
			printJSON(os.Stdout, m)
		}
		return
	}
	if len(ms) == 0 {
		fmt.Fprintln(os.Stderr, "Nothing found. Set a machine up over ssh with access up [USER@]HOST, or run access pair there.")
		os.Exit(1)
	}
	for _, l := range table(ms) {
		fmt.Println(l)
	}
}

// lines is text on a terminal that is drawn again in place.
type lines struct {
	off bool
	n   int
}

func (l *lines) draw(now []string) {
	if l.off {
		return
	}
	z := term.Size()
	if len(now) > int(z.Rows)-2 {
		now = now[:max(int(z.Rows)-2, 0)]
	}
	var b strings.Builder
	if l.n > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", l.n)
	}
	b.WriteString("\r\x1b[J")
	for _, t := range now {
		if r := []rune(t); len(r) >= int(z.Cols) {
			t = string(r[:max(int(z.Cols)-1, 0)]) // a wrapped line would upset the count
		}
		b.WriteString(t + "\n")
	}
	l.n = len(now)
	os.Stdout.WriteString(b.String())
}

// table lines the machines up in columns.
func table(ms []machine) []string {
	rows := make([][]string, len(ms))
	var w [4]int
	for i, m := range ms {
		rows[i] = []string{safe(m.Name), m.State, m.where(), safe(m.OS), safe(m.detail())}
		for j := range w {
			w[j] = max(w[j], len([]rune(rows[i][j])))
		}
	}
	out := make([]string, len(ms))
	for i, r := range rows {
		out[i] = strings.TrimRight(fmt.Sprintf("%-*s  %-*s  %-*s  %-*s  %s", w[0], r[0], w[1], r[1], w[2], r[2], w[3], r[3], r[4]), " ")
	}
	return out
}

// nearby remembers which unsaved machines would let this one in, for the lists
// that the browser and agents see.
type nearby struct {
	mu    sync.Mutex
	at    time.Time
	names []string
}

// look searches again unless it did so recently.
func (n *nearby) look(ctx context.Context, limit time.Duration) {
	n.mu.Lock()
	recent := time.Since(n.at) < 30*time.Second
	if !recent {
		n.at = time.Now()
	}
	n.mu.Unlock()
	if recent {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var names []string
	search(ctx, func(m machine) {
		if m.State == ready && !slices.Contains(names, m.Name) {
			names = append(names, m.Name)
		}
	})
	n.mu.Lock()
	n.names = names
	n.mu.Unlock()
}

// hosts lists the saved machines and the ready ones nearby.
func (n *nearby) hosts() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	all := append(hostNames(), n.names...)
	slices.Sort(all)
	return slices.Compact(all)
}
