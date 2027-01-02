package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/relay"
	"github.com/Lab86-io/axs/internal/server"
	"github.com/Lab86-io/axs/internal/wire"
)

// usualRelay returns the relay in AXS_RELAY, for machines where nobody chose
// one. There is none unless the owner names it.
func usualRelay() (ident.Address, bool) {
	s := os.Getenv("AXS_RELAY")
	if s == "" || s == "off" {
		return ident.Address{}, false
	}
	a, err := ident.ParseAddress(s)
	if err == nil && a.Addr == "" {
		err = errors.New("the address of a relay needs a host")
	}
	if err != nil {
		die(fmt.Errorf("AXS_RELAY: %w", err))
	}
	return a, true
}

// relayName is what people call a relay. A host may have sent the address.
func relayName(a ident.Address) string {
	h, p, err := net.SplitHostPort(a.Addr)
	if err == nil && p == "443" {
		return safe(h)
	}
	return safe(a.Addr)
}

func hostKey() *ident.Identity {
	id, err := ident.LoadOrCreate(filepath.Join(stateDir(), "host_key"))
	if err != nil {
		die(err)
	}
	return id
}

const relayUsage = "usage: axs relay | axs relay on ADDRESS | axs relay off | axs relay serve [--listen HOST:PORT]... [--name HOST] [--rate MBIT] [--total MBIT]"

func cmdRelay(ctx context.Context, fs *flag.FlagSet, in []string) {
	var listen list
	fs.Var(&listen, "listen", "")
	name := fs.String("name", "", "")
	rate := fs.Int64("rate", 50, "")
	total := fs.Int64("total", 0, "")
	a := parse(fs, in)
	switch {
	case len(a.pos) == 0:
		relayStatus(ctx)
	case a.pos[0] == "on" && len(a.pos) <= 2:
		at, ok := usualRelay()
		if len(a.pos) == 2 {
			var err error
			if at, err = ident.ParseAddress(a.pos[1]); err != nil {
				die(err)
			}
			ok = at.Addr != ""
		}
		if !ok {
			die(errors.New("say which relay to use: axs relay on axs://KEY@HOST:PORT (axs relay serve runs one and shows its address)"))
		}
		if err := server.ChooseRelay(stateDir(), &at); err != nil {
			die(err)
		}
		if !listening(runningAt()) {
			fmt.Println("The relay is on, but no axs server runs here yet. Start one with: axs service install")
			return
		}
		if err := waitOnline(ctx, at); err != nil {
			die(err)
		}
		relayStatus(ctx)
	case a.pos[0] == "off" && len(a.pos) == 1:
		if err := server.ChooseRelay(stateDir(), nil); err != nil {
			die(err)
		}
		fmt.Println("The relay is off. Only machines on your own networks can reach this one now.")
	case a.pos[0] == "serve" && len(a.pos) == 1:
		if *rate < 0 || *total < 0 {
			die(errors.New("--rate and --total are in Mbit/s, and 0 means no limit"))
		}
		if len(listen) == 0 {
			listen = list{":443"}
		}
		serveRelay(ctx, listen, *name, relay.Config{Rate: *rate * 1e6 / 8, Total: *total * 1e6 / 8, Logf: log.Printf})
	default:
		die(errors.New(relayUsage))
	}
}

func relayStatus(ctx context.Context) {
	at, chosen, err := server.ReadRelay(stateDir())
	switch {
	case err != nil:
		die(err)
	case at.Key == "" && chosen:
		fmt.Println("The relay is off. Turn it on with: axs relay on ADDRESS")
		return
	case at.Key == "":
		fmt.Println("This machine does not use a relay, so it can only be reached on your own networks.\nTo use one: axs relay on ADDRESS")
		return
	}
	on, err := relay.Online(ctx, at, hostKey())
	switch {
	case err != nil:
		die(err)
	case !on:
		die(fmt.Errorf("the relay at %s works, but this machine is not connected to it; see axs service status", relayName(at)))
	}
	fmt.Printf("This machine can be reached from anywhere through %s, by machines that it lets in.\n", relayName(at))
	fmt.Println("The relay passes the connection on and cannot read it. To stop using it: axs relay off")
}

// waitOnline waits until the server on this machine has followed the choice of
// a relay.
func waitOnline(ctx context.Context, at ident.Address) error {
	for t := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		on, err := relay.Online(ctx, at, hostKey())
		if on {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(t) > 6*time.Second {
			if err == nil {
				err = errOldServer
			}
			return err
		}
	}
}

var errOldServer = errors.New("the axs server on this machine did not connect to the relay; if it is an older version, restart it with: axs service install")

// serveRelay runs a relay for others until it is stopped.
func serveRelay(ctx context.Context, listen []string, name string, c relay.Config) {
	if _, err := os.Stat(filepath.Join(home(), "relay", "key")); err == nil { // this is not its first start
		c.Grace = relay.Grace
	}
	id, err := ident.LoadOrCreate(filepath.Join(home(), "relay", "key"))
	if err != nil {
		die(err)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	r := relay.New(id, c)
	var wg sync.WaitGroup
	for _, at := range listen {
		ua, err := net.ResolveUDPAddr("udp", at)
		if err != nil {
			die(err)
		}
		pc, err := net.ListenUDP("udp", ua)
		if err != nil {
			die(err)
		}
		tl, err := net.Listen("tcp", pc.LocalAddr().String())
		if err != nil {
			die(err)
		}
		shown := address(id.Pub, pc.LocalAddr().String())
		if name != "" {
			_, port, _ := net.SplitHostPort(shown.Addr)
			shown.Addr = net.JoinHostPort(name, port)
		}
		fmt.Println(shown)
		wg.Go(func() {
			if err := r.Serve(ctx, pc, tl); err != nil {
				die(err)
			}
			pc.Close()
		})
	}
	wg.Wait()
}

// learnReach takes over what a host says about how to reach it. The host proved
// its key, so it may say where it is, but not who it is.
func learnReach(h hostEntry, r wire.Reach, away bool) hostEntry {
	a, err := ident.ParseAddress(h.Addr)
	if err != nil || len(h.Via) > 0 {
		return h
	}
	if at, err := ident.ParseAddress(r.Relay); err == nil && elsewhere(at.Addr) {
		h.Relay = at.String()
	} else if r.Relay == "" && a.Addr != "" {
		h.Relay = ""
	}
	// An address on a local network changes now and then. Names and public
	// addresses were chosen by someone.
	host, _, _ := net.SplitHostPort(a.Addr)
	old, err := netip.ParseAddr(host)
	if stale := a.Addr == "" || away && err == nil && old.IsPrivate(); !stale {
		return h
	}
	if p, err := netip.ParseAddrPort(r.At); err == nil && oneMachine(p.Addr()) {
		a.Addr = p.String()
		h.Addr = a.String()
	}
	return h
}

// elsewhere reports whether a relay may be at an address that a host named. No
// host may make this machine talk to itself.
func elsewhere(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err != nil && host != "localhost" || err == nil && oneMachine(ip)
}

// oneMachine reports whether an address can belong to another machine and means
// the same one from here.
func oneMachine(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && ip.Zone() == ""
}

func (h hostEntry) relay() ident.Address {
	a, err := ident.ParseAddress(h.Relay)
	if h.Relay == "" || err != nil || a.Addr == "" || os.Getenv("AXS_RELAY") == "off" {
		return ident.Address{}
	}
	return a
}

// ways says where a machine was looked for.
func (h hostEntry) ways(a ident.Address) string {
	through := ""
	if at := h.relay(); at.Key != "" {
		through = " through " + relayName(at)
	}
	switch {
	case a.Addr == "":
		return through
	case through != "":
		through = " or" + through
	}
	return " at " + a.Addr + " over UDP or TCP" + through
}

// updateHost saves what was learned, unless the entry changed meanwhile.
func updateHost(name string, old, now hostEntry) {
	if old.Addr == now.Addr && old.Relay == now.Relay {
		return
	}
	changeHosts(func(m map[string]hostEntry) error {
		if h, ok := m[name]; ok && h.Addr == old.Addr && h.Relay == old.Relay {
			h.Addr, h.Relay = now.Addr, now.Relay
			m[name] = h
		}
		return nil
	})
}

// sshTarget is the machine in USER@HOST.
func sshTarget(s string) string {
	if _, h, ok := strings.Cut(s, "@"); ok {
		return h
	}
	return s
}
