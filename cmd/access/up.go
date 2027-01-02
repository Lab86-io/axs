package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/link"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

// Releases is where access up finds binaries for other systems. Release builds set
// it. ACCESS_RELEASES overrides it.
var Releases = ""

func releases() string {
	if r := os.Getenv("ACCESS_RELEASES"); r != "" {
		return r
	}
	if i, ok := debug.ReadBuildInfo(); ok && Releases == "" && released.MatchString(i.Main.Version) { // go install
		return "https://github.com/Lab86-io/access/releases/download/" + i.Main.Version
	}
	return Releases
}

var released = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

func listening(listen string) bool {
	if nc, err := dialLocal(listen, time.Second); err == nil {
		nc.Close()
		return true
	}
	at, err := local(listen) // it may have UDP alone
	if err != nil {
		return false
	}
	ua, err := net.ResolveUDPAddr("udp", at)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	here := false
	to := netip.AddrPortFrom(ua.AddrPort().Addr().Unmap(), ua.AddrPort().Port())
	link.Who(ctx, []netip.AddrPort{to}, nil, func(link.Here) { here = true })
	return here
}

func waitListening(listen string) error {
	for t := time.Now(); time.Since(t) < 10*time.Second; time.Sleep(100 * time.Millisecond) {
		if listening(listen) {
			return nil
		}
	}
	return errors.New("the service was installed but is not answering; see access service status")
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// cmdUp installs and starts the server on a machine reachable by ssh, trusts
// this machine's key there, and saves the host. ssh's own authentication vouches
// for the host key, so nothing is trusted on first use.
func cmdUp(ctx context.Context, fs *flag.FlagSet, in []string) {
	name := fs.String("name", "", "")
	port := fs.Int("port", wire.DefaultPort, "")
	dist := fs.String("dist", os.Getenv("ACCESS_DIST"), "")
	viaSSH := fs.Bool("via-ssh", false, "") // never open a port
	open := fs.Bool("tailnet", false, "")   // let the user's other devices in too
	force := fs.Bool("force", false, "")
	a := parse(fs, in)
	a.need(1, "up [USER@]HOST [-- SSH OPTIONS]")
	target := a.pos[0]
	if strings.HasPrefix(target, "-") {
		die(errors.New("the host name may not start with -"))
	}
	if *name == "" {
		*name = sshTarget(target)
	}
	ssh := append(append([]string{"ssh"}, a.rest...), target)
	say := func(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) }
	remote := func(stdin io.Reader, script string) (string, error) {
		cmd := exec.CommandContext(ctx, ssh[0], append(ssh[1:], "exec sh -c "+shellQuote(script))...)
		cmd.Stdin, cmd.Stderr = stdin, os.Stderr
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}

	say("Looking at %s over ssh.", target)
	out, err := remote(nil, `uname -s; uname -m; "$HOME/.access/bin/access" version 2>/dev/null || echo none`)
	f := strings.Split(out, "\n")
	if err != nil || len(f) < 3 {
		die(fmt.Errorf("could not run a command on %s with ssh; if it is a Windows machine, install access there and run access service install (%v)", target, err))
	}
	goos, arch := strings.ToLower(f[0]), map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[f[1]]
	if goos != "linux" && goos != "darwin" || arch == "" {
		die(fmt.Errorf("no access build for %s %s", f[0], f[1]))
	}
	// Use the address ssh used. The host's own idea of its name may not resolve here.
	at := sshHostname(ctx, ssh)
	listen := ":" + strconv.Itoa(*port)
	if *viaSSH {
		listen = "127.0.0.1" + listen
	} else if overTailscale(at) {
		say("ssh reaches it over Tailscale, so access will listen only there.")
		listen = "tailscale" + listen
	}
	me, _ := os.Hostname()
	me = strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e || strings.ContainsRune(`'"\$`+"`", r) {
			return '-'
		}
		return r
	}, me)
	// This key gets full access, so it could allow itself to lend anyway.
	setup := fmt.Sprintf(`"$d/access" authorize %s --name %s --delegate && "$d/access" service install --listen %s >&2 && "$d/access" address --listen %s`,
		shellQuote(identity().Pub), shellQuote(me), shellQuote(listen), shellQuote(listen))
	if *open {
		setup = `"$d/access" authorize tailnet --delegate && ` + setup
	}
	// So that people can connect from there too. Never replaces their own copy.
	setup = `(umask 022; l="$HOME/.local/bin"; mkdir -p "$l"; [ -e "$l/access" ] || ln -sf ../../.access/bin/access "$l/access") || true; ` + setup
	var body io.Reader
	script := `set -e; d="$HOME/.access/bin"; `
	if f[2] == wire.Software && !*force {
		say("It already has %s.", f[2])
		// Restarting would end terminals that are open there.
		setup = strings.Replace(setup, "service install", "service install --keep", 1)
	} else {
		b, err := binaryFor(ctx, goos, arch, *dist)
		if err != nil {
			die(err)
		}
		say("Sending access for %s %s, %.1f MB.", goos, arch, float64(len(b))/1e6)
		body = bytes.NewReader(b)
		script += `umask 077; mkdir -p "$d"; cat > "$d/.new"; chmod 755 "$d/.new"; mv -f "$d/.new" "$d/access"; `
	}
	out, err = remote(body, script+setup)
	if err != nil {
		die(fmt.Errorf("setup on %s failed: %w", target, err))
	}
	lines := strings.Split(out, "\n")
	addr, err := ident.ParseAddress(lines[len(lines)-1])
	if err != nil {
		die(fmt.Errorf("unexpected answer from %s: %q", target, out))
	}
	addr.Addr = net.JoinHostPort(at, strconv.Itoa(*port))

	h := hostEntry{Addr: addr.String(), SSH: ssh[1:]}
	if saved, err := loadHosts(); err == nil {
		old := saved[*name]
		if a, err := ident.ParseAddress(old.Addr); err == nil && a.Key == addr.Key {
			h.Relay, h.Trust = old.Relay, old.Trust
		}
	}
	try := func(h hostEntry, limit time.Duration) (time.Duration, string, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		c := dialEntry(addr, h)
		defer c.Close()
		var i wire.Info
		t0 := time.Now()
		err := c.Call(ctx, "info", struct{}{}, 0, nil, &i, nil)
		proto := ""
		if conn := c.Conn(); conn != nil {
			proto = conn.Proto()
		}
		return time.Since(t0), proto, err
	}
	var proto string
	if !*viaSSH {
		direct := h
		direct.Relay = ""
		_, proto, err = try(direct, 6*time.Second)
	}
	if *viaSSH || err != nil {
		if err != nil {
			say("Port %d is not reachable from here, so access will go through ssh.", *port)
			say("Open it for UDP and TCP to connect faster: a new connection now has to start ssh first.")
		}
		h.Via = append(append([]string{}, ssh...), `exec "$HOME/.access/bin/access" pipe`)
		if _, proto, err = try(h, 25*time.Second); err != nil {
			die(err)
		}
		proto = "ssh"
	}
	if err := saveHost(*name, h); err != nil {
		die(err)
	}
	took, _, err := try(h, 25*time.Second)
	if err != nil {
		die(err)
	}
	say("Ready over %s. A new connection and one request took %d ms.", map[string]string{"quic": "QUIC", "tcp": "TCP", "ssh": "ssh"}[proto], took.Milliseconds())
	if offering { // the command that asked for the machine goes on now
		return
	}
	say("\n  access %s              open a terminal\n  access %s uptime       run a command\n  access race %s         compare with ssh", *name, *name, *name)
	offerGuide()
}

var sshName = regexp.MustCompile(`^([A-Za-z0-9_][\w.+-]*@)?[A-Za-z0-9_\[:][\w.:%\]-]*$`)

// offer sets a machine up that access does not know but ssh can reach, if the
// person at the terminal agrees. why is the error that they would see otherwise.
func offer(ctx context.Context, name string, why error) bool {
	var we *wire.Error
	if !errors.As(why, &we) || !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stderr.Fd())) {
		return false
	}
	question := "There is no access on %s yet. Set it up over ssh?"
	switch we.Code {
	case "unknown_host", "no_server":
	case "unauthorized":
		question = "%s runs access but does not let this machine in. Change that over ssh?"
	default:
		return false
	}
	if !sshReaches(ctx, name) || !agreed(fmt.Sprintf(question, name)) {
		return false
	}
	cmdUp(ctx, flag.NewFlagSet("up", flag.ContinueOnError), []string{name})
	return true
}

// sshReaches reports whether ssh can probably connect to a name. It does not log
// in.
func sshReaches(ctx context.Context, name string) bool {
	if !sshName.MatchString(name) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c := sshConfig(ctx, []string{"ssh", name})
	if c["hostname"] == "" {
		return false
	}
	for _, k := range []string{"proxyjump", "proxycommand"} {
		if v := c[k]; v != "" && v != "none" {
			return true // someone wrote this down for that name, so it means something
		}
	}
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", net.JoinHostPort(c["hostname"], c["port"]))
	if err == nil {
		nc.Close()
	}
	return err == nil
}

// overTailscale reports whether a host name leads to a Tailscale address.
func overTailscale(host string) bool {
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if a, ok := netip.AddrFromSlice(ip); !ok || !tailnet.Contains(a) {
			return false
		}
	}
	return true
}

// sshConfig asks ssh what it would do.
func sshConfig(ctx context.Context, ssh []string) map[string]string {
	out, _ := exec.CommandContext(ctx, ssh[0], append([]string{"-G"}, ssh[1:]...)...).Output()
	c := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), " "); ok && c[k] == "" {
			c[k] = v
		}
	}
	return c
}

func sshHostname(ctx context.Context, ssh []string) string {
	if h := sshConfig(ctx, ssh)["hostname"]; h != "" {
		return h
	}
	return sshTarget(ssh[len(ssh)-1])
}

// binaryFor finds access for another system: this program itself, a folder of
// builds, or a release checked against its published hash.
func binaryFor(ctx context.Context, goos, arch, dist string) ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if goos == runtime.GOOS && arch == runtime.GOARCH {
		return os.ReadFile(exe)
	}
	name := "access-" + goos + "-" + arch
	for _, d := range []string{dist, filepath.Dir(exe), filepath.Join(home(), "dist")} {
		if d != "" {
			if b, err := os.ReadFile(filepath.Join(d, name)); err == nil {
				return b, nil
			}
		}
	}
	base := releases()
	if base == "" {
		return nil, fmt.Errorf("this build has no access for %s %s; put %s in a folder and pass --dist FOLDER", goos, arch, name)
	}
	get := func(u string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return nil, err
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return nil, fmt.Errorf("%s: %s", u, r.Status)
		}
		return io.ReadAll(io.LimitReader(r.Body, 200<<20))
	}
	sums, err := get(base + "/SHA256SUMS")
	if err != nil {
		return nil, err
	}
	b, err := get(base + "/" + name)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(b)
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && f[0] == hex.EncodeToString(h[:]) {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%s does not match SHA256SUMS", name)
}
