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
	"strconv"
	"strings"
	"sync"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/axs/internal/client"
	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/server"
	"github.com/Lab86-io/axs/internal/tailnet"
	"github.com/Lab86-io/axs/internal/wire"
)

// cmdPair introduces two machines to each other. Without a code it shows one,
// with a code it uses it.
func cmdPair(ctx context.Context, fs *flag.FlagSet, in []string) {
	caps := capFlags(fs)
	ttl := fs.Duration("ttl", 0, "")
	name := fs.String("name", "", "")
	delegate := fs.Bool("delegate", false, "")
	yes := fs.Bool("yes", false, "")
	a := parse(fs, in)
	code, host := "", ""
	for _, x := range a.pos {
		if c := ident.ParseCode(x); c != "" && code == "" {
			code = c
		} else if host == "" {
			host = x
		} else {
			die(errors.New("usage: axs pair (shows a code) | axs pair [HOST] CODE"))
		}
	}
	if code == "" && host == "" {
		e := server.AuthEntry{Name: *name, Caps: caps(), Delegate: *delegate || len(in) == 0}
		if *ttl > 0 {
			e.Expires = time.Now().Add(*ttl).Unix()
		}
		showCode(ctx, e, *yes)
		return
	}
	for code == "" {
		l, err := ask(fmt.Sprintf("Code that axs pair shows on %s: ", host))
		if err != nil {
			die(errors.New("a code is needed; run axs pair on " + host + " to get one"))
		}
		if code = ident.ParseCode(l); code == "" {
			fmt.Fprintln(os.Stderr, "That is not a code. It looks like K7QM-2XPD.")
		}
	}
	useCode(ctx, host, code, *name)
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

func showCode(ctx context.Context, e server.AuthEntry, yes bool) {
	at := runningAt()
	if !listening(at) {
		if !yes && !agreed("No axs server runs on this machine yet. Start one now, and at every login?") {
			die(errors.New("start a server first with: axs service install"))
		}
		var err error
		if at, err = startService(""); err != nil {
			die(err)
		}
	}
	code := ident.NewCode()
	p := server.Pairing{Code: ident.ParseCode(code), Expires: time.Now().Add(server.PairFor).Unix(), Entry: e}
	if err := p.Write(stateDir()); err != nil {
		die(err)
	}
	fmt.Printf("On the other machine, run:\n\n    axs pair %s\n\n", code)
	if to := reachableAt(ctx, at); to != "" {
		fmt.Printf("If that does not find this machine: axs pair %s %s\n", to, code)
	}
	fmt.Println("The code works once, within 10 minutes. Ctrl-C cancels it.")
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			os.Remove(server.PairPath(stateDir()))
			fmt.Println("\nCancelled.")
			os.Exit(130)
		case <-time.After(150 * time.Millisecond):
		}
		now := server.ReadPairing(stateDir())
		switch {
		case now == nil:
			os.Remove(server.PairPath(stateDir()))
			die(errors.New("nobody used the code in time; run axs pair again for a new one"))
		case now.Code != p.Code:
			die(errors.New("another axs pair replaced this code"))
		case now.Failed:
			os.Remove(server.PairPath(stateDir()))
			die(errors.New("somebody entered 5 wrong codes, so this one is no longer valid; run axs pair again"))
		case now.By != "":
			fmt.Printf("\n%s can now connect to this machine. To undo that: axs revoke %s\n", now.Name, now.Name)
			return
		}
	}
}

// reachableAt guesses what another machine can call this one.
func reachableAt(ctx context.Context, listen string) string {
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
	host = ip.String()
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

func useCode(ctx context.Context, host, code, name string) {
	to, call := findPairing(ctx, host)
	me, _ := os.Hostname()
	addr, theirs, err := client.Pair(ctx, identity(), to, code, ident.ShortName(me))
	if err != nil {
		die(err)
	}
	if name == "" {
		if name = call; name == "" {
			name = theirs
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
			fmt.Fprintf(os.Stderr, "axs: the name is taken by another machine, so this one is saved as %s\n", name)
		}
	}
	if err := saveHost(name, hostEntry{Addr: addr.String()}); err != nil {
		die(err)
	}
	fmt.Printf("Paired with %s.\n\n    axs %s             opens a terminal\n    axs %s uptime      runs a command\n", name, name, name)
}

// findPairing returns where to try the code: at the machine that was named, or
// at the only one in reach that waits for a code. What it goes by proves nothing.
// The code does that.
func findPairing(ctx context.Context, host string) (addr, name string) {
	withPort := func(h string) string {
		if _, _, err := net.SplitHostPort(h); err == nil {
			return h
		}
		return net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(wire.DefaultPort))
	}
	if h, _, err := net.SplitHostPort(withPort(host)); err == nil && net.ParseIP(h) != nil {
		return withPort(host), ""
	}
	type spot struct{ name, addr string }
	var mu sync.Mutex
	var spots []spot
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	add := func(n string, h link.Here) {
		mu.Lock()
		defer mu.Unlock()
		if host == "" && h.Pairing || strings.EqualFold(host, n) || strings.EqualFold(host, h.Name) {
			spots = append(spots, spot{n, h.At.String()})
			if host != "" {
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
					ctx, cancel := patient(ctx, p.String(), false)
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
	wg.Wait()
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
		return spots[0].addr, names[0]
	case len(names) > 1:
		die(fmt.Errorf("several machines wait for a code: %s; say which one: axs pair NAME CODE", strings.Join(names, ", ")))
	case host != "":
		h, _, _ := net.SplitHostPort(withPort(host))
		return withPort(host), ident.ShortName(h)
	}
	die(errors.New("no machine in reach waits for a code; run axs pair there, or give its address: axs pair ADDRESS CODE"))
	return
}
