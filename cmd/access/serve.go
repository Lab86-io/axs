package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

func defaultListen() string { return ":" + strconv.Itoa(wire.DefaultPort) }

// The same options must survive the handoff to a service manager or a
// detached child. Only validated numbers and fixed flags go in the service.
type servePolicy struct {
	maxJobs  int
	metadata bool
}

func policyFlags(fs *flag.FlagSet) *servePolicy {
	var p servePolicy
	fs.IntVar(&p.maxJobs, "max-jobs", server.DefaultMaxJobs, "maximum concurrent jobs")
	fs.BoolVar(&p.metadata, "audit-metadata", false, "omit arguments, scripts, paths and destinations from the audit log")
	return &p
}

func (p servePolicy) validate() {
	if p.maxJobs < 1 || p.maxJobs > server.DefaultMaxJobs {
		die(fmt.Errorf("--max-jobs must be between 1 and %d", server.DefaultMaxJobs))
	}
}

func (p servePolicy) args() []string {
	var options []string
	if p.maxJobs > 0 && p.maxJobs != server.DefaultMaxJobs {
		options = append(options, "--max-jobs", strconv.Itoa(p.maxJobs))
	}
	if p.metadata {
		options = append(options, "--audit-metadata")
	}
	return options
}

func cmdServe(fs *flag.FlagSet, in []string) {
	listen := fs.String("listen", defaultListen(), "")
	quiet := fs.Bool("quiet", false, "")
	policy := policyFlags(fs)
	background := fs.Bool("background", false, "")
	noTCP := fs.Bool("no-tcp", false, "")
	parse(fs, in)
	policy.validate()
	if *background {
		if err := startBackground(*listen, policy.args()...); err != nil {
			die(err)
		}
		return
	}
	s, err := server.New(stateDir(), *quiet)
	if err != nil {
		die(err)
	}
	s.AuditMetadata, s.MaxJobs = policy.metadata, policy.maxJobs
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	saveFile(pidPath(), os.Getpid())
	var where atomic.Value
	s.Where = func() string { at, _ := where.Load().(string); return nearAddress(at) } // a laptop moves
	relayed := make(chan struct{})
	go func() { defer close(relayed); s.ServeRelay(ctx) }()
	port, onTailnet := tailscalePort(*listen)
	for err == nil && ctx.Err() == nil {
		at, serving, done := *listen, ctx, func() {}
		if onTailnet { // Tailscale may start after us, stop, or change its address
			var ip netip.Addr
			if ip, err = waitForTailscale(ctx); err != nil {
				break
			}
			at = net.JoinHostPort(ip.String(), port)
			serving, done = context.WithCancel(ctx)
			go func() { waitForLoss(serving, ip); done() }()
		}
		err = serveAt(serving, s, at, !*noTCP, func(at string) { where.Store(at) })
		done()
	}
	stopped := ctx.Err() != nil
	stop()
	<-relayed
	s.Close()
	if err != nil && !stopped {
		die(err)
	}
}

// serveAt answers at one address until ctx ends.
func serveAt(ctx context.Context, s *server.Server, at string, tcp bool, open func(string)) error {
	pc, tl, err := listen(at, tcp)
	if err != nil {
		return err
	}
	defer pc.Close()
	if tl != nil {
		defer tl.Close()
	}
	saveFile(filepath.Join(stateDir(), "listen.json"), pc.LocalAddr().String())
	fmt.Println(address(s.Key(), pc.LocalAddr().String()))
	open(pc.LocalAddr().String())
	return s.Serve(ctx, pc, tl)
}

// listen opens a port for UDP, and the same one for TCP, for networks that block
// UDP. It does without TCP if it has to.
func listen(at string, tcp bool) (pc net.PacketConn, tl net.Listener, err error) {
	if tcp {
		if pc, tl, err = listenBoth(at); err == nil {
			return pc, tl, nil
		}
	}
	pc, udp := net.ListenPacket("udp", at)
	if udp == nil && tcp {
		fmt.Fprintf(os.Stderr, "access: no TCP fallback: %v\n", err)
	}
	return pc, nil, udp
}

// listenBoth opens one port for UDP and TCP. Without a fixed one it looks for a
// port that is free for both. Windows can keep a hundred in a row from one of
// them, so they take turns in choosing.
func listenBoth(at string) (pc net.PacketConn, tl net.Listener, err error) {
	_, port, _ := net.SplitHostPort(at)
	for n := 0; ; n++ {
		if port == "0" && n%2 == 1 {
			if tl, err = net.Listen("tcp", at); err == nil {
				if pc, err = net.ListenPacket("udp", tl.Addr().String()); err != nil {
					tl.Close()
				}
			}
		} else if pc, err = net.ListenPacket("udp", at); err == nil {
			if tl, err = net.Listen("tcp", pc.LocalAddr().String()); err != nil {
				pc.Close()
			}
		}
		if err == nil {
			return pc, tl, nil
		}
		if port != "0" || n == 20 {
			return nil, nil, err
		}
	}
}

// tailscalePort understands "tailscale" and "tailscale:PORT" as a place to
// listen: only on this machine's Tailscale address, where nobody outside the
// tailnet can even see the port.
func tailscalePort(listen string) (port string, ok bool) {
	name, port, given := strings.Cut(listen, ":")
	if !given {
		port = strconv.Itoa(wire.DefaultPort)
	}
	return port, name == "tailscale"
}

func waitForTailscale(ctx context.Context) (netip.Addr, error) {
	for n := 0; ; n++ {
		t, err := tailnet.Read(ctx)
		if err == nil && assigned(t.Self.Addrs[0]) {
			return t.Self.Addrs[0], nil
		}
		if n == 0 {
			fmt.Fprintln(os.Stderr, "access: waiting for Tailscale")
		}
		select {
		case <-ctx.Done():
			return netip.Addr{}, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// waitForLoss returns when this machine no longer has the address.
func waitForLoss(ctx context.Context, ip netip.Addr) {
	for assigned(ip) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func assigned(ip netip.Addr) bool {
	as, err := net.InterfaceAddrs()
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr() == ip {
			return true
		}
	}
	return err != nil // better to keep serving than to stop over a failed check
}

// local turns a place to listen into an address this machine can dial.
func local(listen string) (string, error) {
	if port, ok := tailscalePort(listen); ok {
		t, err := tailnet.Read(context.Background())
		if err != nil {
			return "", err
		}
		return net.JoinHostPort(t.Self.Addrs[0].String(), port), nil
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// dialLocal connects to the server on this machine.
func dialLocal(listen string, limit time.Duration) (net.Conn, error) {
	at, err := local(listen)
	if err != nil {
		return nil, err
	}
	return net.DialTimeout("tcp", at, limit)
}

func address(key, at string) ident.Address {
	host, port, _ := net.SplitHostPort(at)
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host, _ = os.Hostname()
	}
	return ident.Address{Key: key, Addr: net.JoinHostPort(host, port)}
}

func cmdAddress(fs *flag.FlagSet, in []string) {
	listen := fs.String("listen", "", "")
	parse(fs, in)
	id, err := ident.LoadOrCreate(filepath.Join(stateDir(), "host_key"))
	if err != nil {
		die(err)
	}
	if *listen == "" {
		*listen = runningAt()
	} else if _, ok := tailscalePort(*listen); ok {
		if *listen, err = local(*listen); err != nil {
			die(err)
		}
	}
	fmt.Println(address(id.Pub, *listen))
}

// runningAt is where the server on this machine last listened.
func runningAt() string {
	b, err := os.ReadFile(filepath.Join(stateDir(), "listen.json"))
	if s := strings.Trim(strings.TrimSpace(string(b)), `"`); err == nil && s != "" {
		return s
	}
	return defaultListen()
}

// cmdPipe joins stdio to the server on this machine, so that "ssh HOST access
// pipe" can carry Access where no port is open. The TLS session inside runs end to
// end, so ssh is only a wire here.
func cmdPipe(fs *flag.FlagSet, in []string) {
	parse(fs, in)
	nc, err := dialLocal(runningAt(), 5*time.Second)
	if err != nil {
		die(fmt.Errorf("no access server is running here: %w", err))
	}
	go func() { io.Copy(nc, os.Stdin); nc.(*net.TCPConn).CloseWrite() }()
	io.Copy(os.Stdout, nc)
}

func pidPath() string { return filepath.Join(stateDir(), "pid.json") }

// stopRunning ends a background server started from the same state folder.
func stopRunning() error {
	var pid int
	b, err := os.ReadFile(pidPath())
	if err != nil || json.Unmarshal(b, &pid) != nil || pid <= 1 || !isAccess(pid) {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if p.Signal(syscall.SIGTERM) != nil { // Windows can only kill
		if err := p.Kill(); err != nil {
			return err
		}
	}
	for range 100 {
		if !isAccess(pid) {
			os.Remove(pidPath())
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("the old server, process %d, did not stop", pid)
}

// isAccess guards against a recycled process id.
func isAccess(pid int) bool {
	cmd := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	switch runtime.GOOS {
	case "linux": // small systems have a ps without -p
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		return err == nil && serverProgram(strings.TrimSpace(string(b)))
	case "windows":
		cmd = exec.Command("tasklist", "/NH", "/FO", "CSV", "/FI", fmt.Sprintf("PID eq %d", pid))
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	name := strings.TrimSpace(string(out))
	if runtime.GOOS == "windows" {
		name, _, _ = strings.Cut(name, ",")
		name = strings.Trim(strings.ToLower(name), `"`)
	}
	return serverProgram(filepath.Base(name))
}

// Match both generations of server binaries, never an unrelated program
// whose name happens to begin with "access".
func serverProgram(name string) bool {
	name = strings.TrimSuffix(name, ".exe")
	for _, base := range []string{"access", "axs"} {
		if name == base || name == base+".test" {
			return true
		}
		for _, arch := range []string{"amd64", "arm64"} {
			release := base + "-" + runtime.GOOS + "-" + arch
			if name == release || runtime.GOOS == "linux" && len(release) > 15 && name == release[:15] {
				return true
			}
		}
	}
	return false
}

// startBackground runs the server detached and waits until it answers.
func startBackground(listen string, options ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(stateDir(), "log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, append([]string{"serve", "--listen", listen}, options...)...)
	cmd.Stdout, cmd.Stderr, cmd.SysProcAttr = log, log, detached()
	if err := cmd.Start(); err != nil {
		return err
	}
	died := make(chan error, 1)
	go func() { died <- cmd.Wait() }()
	for range 100 {
		select {
		case <-died:
			b, _ := os.ReadFile(logPath)
			l := strings.Split(strings.TrimSpace(string(b)), "\n")
			return fmt.Errorf("the server did not start: %s", strings.TrimPrefix(l[len(l)-1], "access: "))
		case <-time.After(50 * time.Millisecond):
		}
		if nc, err := dialLocal(listen, time.Second); err == nil {
			nc.Close()
			return nil
		}
	}
	return errors.New("the server did not start listening; see " + logPath)
}
