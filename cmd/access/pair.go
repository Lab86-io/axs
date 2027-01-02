package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/relay"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

// cmdPair introduces two machines to each other. Without a code it shows one,
// with a code it uses it.
func cmdPair(ctx context.Context, fs *flag.FlagSet, in []string) {
	caps := capFlags(fs)
	ttl := fs.Duration("ttl", 0, "")
	name := fs.String("name", "", "")
	delegate := fs.Bool("delegate", false, "")
	yes := fs.Bool("yes", false, "")
	local := fs.Bool("local", false, "") // leave the relay out of it
	other := fs.String("relay", "", "")
	a := parse(fs, in)
	var through ident.Address
	code, plate, host := "", "", ""
	for _, x := range a.pos {
		if c, p := ident.ParseCode(x); c != "" && code == "" {
			code, plate = c, p
		} else if host == "" {
			host = x
		} else {
			die(errors.New("usage: access pair (shows a code) | access pair [HOST] CODE"))
		}
	}
	if !*local {
		through = relayToUse(*other, code == "" && host == "")
	}
	if code == "" && host == "" {
		e := server.AuthEntry{Name: *name, Caps: caps(), Delegate: *delegate || !slices.ContainsFunc(in, func(x string) bool { return x != "--local" })}
		if *ttl > 0 {
			e.Expires = time.Now().Add(*ttl).Unix()
		}
		showCode(ctx, e, *yes, through)
		return
	}
	for code == "" {
		l, err := ask(fmt.Sprintf("Code that access pair shows on %s: ", host))
		if err != nil {
			die(errors.New("a code is needed; run access pair on " + host + " to get one"))
		}
		if code, plate = ident.ParseCode(l); code == "" {
			fmt.Fprintln(os.Stderr, "That is not a code. It looks like K7QM-2XPD.")
		}
	}
	useCode(ctx, host, code, plate, *name, through)
}

// relayToUse returns the relay that was named, the one this machine is set to,
// or the one in ACCESS_RELAY. If the owner turned it off, it returns none to be reached by.
func relayToUse(named string, reached bool) ident.Address {
	if named != "" {
		at, err := ident.ParseAddress(named)
		if err != nil || at.Addr == "" {
			die(fmt.Errorf("--relay=%s is not the address of a relay", named))
		}
		return at
	}
	at, chosen, err := server.ReadRelay(stateDir())
	if err != nil {
		die(err)
	}
	if at.Key == "" && !(chosen && reached) {
		at, _ = usualRelay()
	}
	return at
}

func ask(question string) (string, error) {
	if !xterm.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("no terminal")
	}
	fmt.Fprint(os.Stderr, question)
	l, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(l), err
}

// agreed asks a yes or no question whose usual answer is yes.
func agreed(question string) bool {
	l, err := ask(question + " [Y/n] ")
	l = strings.ToLower(l)
	return err == nil && (l == "" || l == "y" || l == "yes")
}

func showCode(ctx context.Context, e server.AuthEntry, yes bool, through ident.Address) {
	at := runningAt()
	if !listening(at) {
		if !yes && !agreed("No access server runs on this machine yet. Start one now, and at every login?") {
			die(errors.New("start a server first with: access service install"))
		}
		var err error
		if at, err = startService(""); err != nil {
			die(err)
		}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	code := ident.NewCode()
	secret, _ := ident.ParseCode(code)
	p := server.Pairing{Code: secret, Expires: time.Now().Add(server.PairFor).Unix(), Entry: e}
	if err := p.Open(stateDir()); err != nil {
		die(err)
	}
	told := func(err error) {
		if err != nil {
			fmt.Fprintf(os.Stderr, "access: the relay could not be set back to what it was: %v\n", err)
		}
	}
	undo := func() { told(server.ClosePairing(stateDir(), secret)) }
	if through.Key == "" {
		told(server.UndoRelay(stateDir(), secret))
	} else if plate, err := meetAt(ctx, through); err == nil {
		code += "-" + plate
	} else if ctx.Err() != nil {
		undo()
		os.Exit(130)
	} else {
		told(server.UndoRelay(stateDir(), secret))
		fmt.Fprintf(os.Stderr, "access: this code only works on your own networks: %v\n\n", err)
		through = ident.Address{}
	}
	line := "access pair " + code
	if usual, _ := usualRelay(); through.Key != "" && through != usual {
		line += " --relay " + through.String()
	}
	fmt.Printf("On the other machine, run:\n\n    %s\n\n", line)
	if through.Key != "" {
		fmt.Printf("It works from any network. Where there is no direct way, %s passes the\nconnection on and cannot read it. To do without that: access pair --local\n", relayName(through))
	} else if to := reachableAt(ctx, at); to != "" {
		fmt.Printf("If that does not find this machine: access pair %s %s\n", to, code)
	}
	fmt.Println("The code works once, within 10 minutes. Ctrl-C cancels it.")
	for {
		select {
		case <-ctx.Done():
			undo()
			fmt.Println("\nCancelled.")
			os.Exit(130)
		case <-time.After(150 * time.Millisecond):
		}
		now := server.ReadPairing(stateDir())
		switch {
		case now == nil:
			undo()
			die(errors.New("nobody used the code in time; run access pair again for a new one"))
		case now.Code != p.Code:
			die(errors.New("another access pair replaced this code"))
		case now.Failed:
			undo()
			die(errors.New("somebody entered 5 wrong codes, so this one is no longer valid; run access pair again"))
		case now.By != "":
			fmt.Printf("\n%s can now connect to this machine. To undo that: access revoke %s\n", now.Name, now.Name)
			return
		}
	}
}

// meetAt makes this machine known to the relay and returns the plate that leads
// to it. It turns the relay on if necessary.
func meetAt(ctx context.Context, at ident.Address) (plate string, err error) {
	if now, _, _ := server.ReadRelay(stateDir()); now != at {
		if err := server.WriteRelay(stateDir(), &at); err != nil {
			return "", err
		}
	}
	if err := waitOnline(ctx, at); err != nil {
		return "", err
	}
	return relay.Plate(ctx, at, hostKey())
}

// nearAddress is where machines on the same network reach a server that listens
// at an address, or "" if they cannot.
func nearAddress(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.IsUnspecified() {
		u, err := net.Dial("udp", "192.0.2.1:9") // sends nothing; it picks our address
		if err != nil {
			return ""
		}
		defer u.Close()
		ip = u.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	}
	if ip.IsLoopback() {
		return ""
	}
	return net.JoinHostPort(ip.String(), port)
}

// reachableAt guesses what another machine can call this one.
func reachableAt(ctx context.Context, listen string) string {
	host, port, err := net.SplitHostPort(nearAddress(listen))
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	if tailnet.Contains(ip) {
		if n, err := tailnet.Read(ctx); err == nil {
			host = n.Self.Name
		}
	}
	if port == strconv.Itoa(wire.DefaultPort) {
		return host
	}
	return net.JoinHostPort(host, port)
}

func useCode(ctx context.Context, host, code, plate, name string, through ident.Address) {
	if plate == "" {
		through = ident.Address{}
	}
	to, call := findPairing(ctx, host, plate, through)
	if to.Addr != "" {
		through = ident.Address{}
	}
	me, _ := os.Hostname()
	got, err := client.Pair(ctx, identity(), to, through, code, ident.ShortName(me))
	if err != nil {
		die(err)
	}
	addr := got.Addr
	if name == "" {
		if name = call; name == "" {
			name = got.Name
		}
	}
	m, err := loadHosts()
	if err != nil {
		die(err)
	}
	if old, ok := m[name]; ok {
		if a, err := ident.ParseAddress(old.Addr); err != nil || a.Key != addr.Key {
			// Two machines may have one name, and a reinstalled one has a new key.
			// The code proved this one, so nothing is in doubt but the name.
			for n := 2; ; n++ {
				if _, taken := m[name+"-"+strconv.Itoa(n)]; !taken {
					name += "-" + strconv.Itoa(n)
					break
				}
			}
			fmt.Fprintf(os.Stderr, "access: the name is taken by another machine, so this one is saved as %s\n", name)
		}
	}
	h := learnReach(hostEntry{Addr: addr.String()}, got.Reach, false)
	if h.Relay == "" && through.Key != "" {
		h.Relay = through.String()
	}
	if err := saveHost(name, h); err != nil {
		die(err)
	}
	fmt.Printf("Paired with %s.\n\n    access %s             opens a terminal\n    access %s uptime      runs a command\n", name, name, name)
}

// findPairing returns where to try the code: at the machine that was named, at
// the one that the relay knows by the plate, or at the only one in reach that
// waits for a code. Without an Addr, it is the relay that leads there. What this
// goes by proves nothing. The code does that.
func findPairing(ctx context.Context, host, plate string, through ident.Address) (to ident.Address, name string) {
	withPort := func(h string) string {
		if _, _, err := net.SplitHostPort(h); err == nil {
			return h
		}
		return net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(wire.DefaultPort))
	}
	if h, _, err := net.SplitHostPort(withPort(host)); err == nil && net.ParseIP(h) != nil {
		return ident.Address{Addr: withPort(host)}, ""
	}
	type spot struct{ name, addr, key string }
	var mu sync.Mutex
	var spots []spot
	var key string // what the relay says; guarded by mu
	type answer struct {
		key string
		err error
	}
	asked := make(chan answer, 1)
	if through.Key != "" {
		go func(ctx context.Context) { k, err := relay.Find(ctx, through, plate); asked <- answer{k, err} }(ctx)
	} else {
		asked = nil
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	here := func() *spot { // the machine that the relay means, on a network we share
		for i := range spots {
			if spots[i].key == key {
				return &spots[i]
			}
		}
		return nil
	}
	add := func(n string, h link.Here) {
		mu.Lock()
		defer mu.Unlock()
		if host == "" && h.Pairing || strings.EqualFold(host, n) || strings.EqualFold(host, h.Name) {
			spots = append(spots, spot{n, h.At.String(), h.Key})
			if host != "" || key != "" && here() != nil {
				cancel()
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		n, err := tailnet.Read(ctx)
		if err != nil {
			return
		}
		for i := range n.Peers {
			if d := &n.Peers[i]; d.Online && !d.Phone() && len(d.Addrs) > 0 && (d.Mine || strings.EqualFold(d.Name, host)) {
				wg.Go(func() {
					p := netip.AddrPortFrom(d.Addrs[0], wire.DefaultPort)
					ctx, cancel := patient(ctx, p.String(), patience)
					defer cancel()
					link.Who(ctx, []netip.AddrPort{p}, nil, func(h link.Here) { add(d.Name, h) })
				})
			}
		}
	})
	wg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, 2*nearbyLimit)
		defer cancel()
		link.Who(ctx, nil, link.Broadcasts(wire.DefaultPort), func(h link.Here) { add(ident.ShortName(h.Name), h) })
	})
	near := make(chan struct{})
	go func() { wg.Wait(); close(near) }()
	var unknown error
	// A machine nearby that waits for a code may not be the one that is meant, so
	// the relay gets a moment more than the networks do.
	for late := time.After(patience + time.Second); asked != nil; {
		select {
		case a := <-asked:
			asked, unknown = nil, a.err
			mu.Lock()
			if key = a.key; key != "" && here() != nil {
				cancel()
			}
			mu.Unlock()
		case <-late:
			select {
			case <-near:
				if len(spots) > 0 {
					asked = nil
				}
			default:
			}
			late = nil
		}
	}
	if key != "" {
		select { // the direct way is found out later too, so it may not hold this up
		case <-near:
		case <-time.After(2 * nearbyLimit):
		}
		cancel()
	}
	<-near
	if key != "" {
		if s := here(); s != nil {
			return ident.Address{Addr: s.addr}, s.name
		}
		if host != "" {
			name = ident.ShortName(host)
		}
		return ident.Address{Key: key}, name
	}
	// One machine may answer on several networks.
	seen := map[string]bool{}
	var names []string
	for _, s := range spots {
		if !seen[s.name] {
			seen[s.name] = true
			names = append(names, s.name)
		}
	}
	switch {
	case len(names) == 1:
		return ident.Address{Addr: spots[0].addr}, names[0]
	case len(names) > 1:
		die(fmt.Errorf("several machines wait for a code: %s; say which one: access pair NAME CODE", strings.Join(names, ", ")))
	case host != "":
		h, _, _ := net.SplitHostPort(withPort(host))
		return ident.Address{Addr: withPort(host)}, ident.ShortName(h)
	case unknown != nil:
		var we *wire.Error
		if errors.As(unknown, &we) {
			unknown = errors.New(we.Message)
		}
		die(fmt.Errorf("%v; check the code, and that access pair still shows it on the other machine", unknown))
	case plate != "" && through.Key == "":
		die(errors.New("no machine in reach waits for a code; to go through a relay, add --relay ADDRESS as access pair shows it there"))
	}
	die(errors.New("no machine in reach waits for a code; run access pair there, or give its address: access pair ADDRESS CODE"))
	return
}
