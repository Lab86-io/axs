package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

// spec is one forward: where to listen and what to connect to.
type spec struct{ listen, target string }

// parseSpec reads [[BIND:]PORT:]TARGET:PORT in the forms ssh -L takes, plus a
// bare PORT and LOCAL:REMOTE.
func parseSpec(s string) (spec, error) {
	var f []string
	for rest := s; ; {
		if strings.HasPrefix(rest, "[") { // an IPv6 address
			i := strings.Index(rest, "]")
			if i < 0 {
				return spec{}, fmt.Errorf("%q: missing ]", s)
			}
			f = append(f, rest[1:i])
			rest = rest[i+1:]
			if rest == "" {
				break
			}
			rest = strings.TrimPrefix(rest, ":")
			continue
		}
		part, more, ok := strings.Cut(rest, ":")
		f = append(f, part)
		if !ok {
			break
		}
		rest = more
	}
	port := func(p string) bool { n, err := strconv.Atoi(p); return err == nil && n >= 0 && n < 65536 }
	r := spec{}
	switch len(f) {
	case 1:
		r = spec{net.JoinHostPort("127.0.0.1", f[0]), net.JoinHostPort("localhost", f[0])}
	case 2:
		r = spec{net.JoinHostPort("127.0.0.1", f[0]), net.JoinHostPort("localhost", f[1])}
	case 3:
		r = spec{net.JoinHostPort("127.0.0.1", f[0]), net.JoinHostPort(f[1], f[2])}
	case 4:
		r = spec{net.JoinHostPort(f[0], f[1]), net.JoinHostPort(f[2], f[3])}
	default:
		return r, fmt.Errorf("%q: use PORT, LOCAL:REMOTE, LOCAL:HOST:PORT or BIND:LOCAL:HOST:PORT", s)
	}
	for _, a := range []string{r.listen, r.target} {
		if _, p, _ := net.SplitHostPort(a); !port(p) {
			return r, fmt.Errorf("%q: %q is not a port", s, p)
		}
	}
	return r, nil
}

// serveForward accepts local connections and tunnels each to target.
func serveForward(ctx context.Context, c *client.Client, l net.Listener, target func(net.Conn) (string, error), warn func(string)) {
	defer context.AfterFunc(ctx, func() { l.Close() })()
	for {
		nc, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer nc.Close()
			to, err := target(nc)
			if err == nil {
				err = c.Tunnel(ctx, "", to, nc.(*net.TCPConn))
			}
			var we *wire.Error
			if errors.As(err, &we) && warn != nil {
				warn(we.Error())
			}
		}()
	}
}

func fixed(target string) func(net.Conn) (string, error) {
	return func(net.Conn) (string, error) { return target, nil }
}

func interruptible(ctx context.Context) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, hangups...)
	go func() {
		<-ch
		cancel()
		time.Sleep(time.Second) // time to tell the host
		os.Exit(130)
	}()
	return ctx
}

func cmdForward(ctx context.Context, fs *flag.FlagSet, in []string) {
	auto := fs.Bool("auto", false, "")
	reverse := fs.Bool("reverse", false, "")
	socks := fs.String("socks", "", "")
	a := parse(fs, in)
	if len(a.pos) < 1 || len(a.pos) == 1 && !*auto && *socks == "" || *reverse && (*auto || *socks != "") {
		die(errors.New("usage: access forward HOST PORT... | access forward HOST --auto | access forward HOST --socks PORT"))
	}
	host := a.pos[0]
	c, err := dial(host)
	if err != nil {
		die(err)
	}
	ctx = interruptible(ctx)
	warn := func(m string) { fmt.Fprintln(os.Stderr, "access:", safe(m)) }
	listen := func(addr string) net.Listener {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			die(err)
		}
		return l
	}
	var wg sync.WaitGroup
	for _, x := range a.pos[1:] {
		s, err := parseSpec(x)
		if err != nil {
			die(err)
		}
		if *reverse {
			wg.Go(func() {
				err := c.Listen(ctx, s.listen, func(at string) { fmt.Printf("%s on %s reaches %s here\n", safe(at), host, s.target) },
					func(conn, _ string) {
						go func() {
							nc, err := net.DialTimeout("tcp", s.target, 10*time.Second)
							if err != nil {
								warn(err.Error())
								return // the host drops it after a while
							}
							c.Tunnel(ctx, conn, "", nc.(*net.TCPConn))
						}()
					})
				if ctx.Err() == nil {
					die(err)
				}
			})
			continue
		}
		l := listen(s.listen)
		fmt.Printf("http://%s reaches %s on %s\n", l.Addr(), s.target, host)
		wg.Go(func() { serveForward(ctx, c, l, fixed(s.target), warn) })
	}
	if *socks != "" {
		if !strings.Contains(*socks, ":") {
			*socks = "127.0.0.1:" + *socks
		}
		l := listen(*socks)
		fmt.Printf("SOCKS proxy on %s goes out from %s\n", l.Addr(), host)
		wg.Go(func() { serveForward(ctx, c, l, socks5, warn) })
	}
	if *auto {
		wg.Go(func() { autoForward(ctx, c, host) })
	}
	// Fail now, not on the first connection, if the key may not do this.
	var ports []wire.Port
	if err := c.Call(ctx, "tcp.ports", struct{}{}, 0, nil, &ports, nil); err != nil && ctx.Err() == nil {
		die(err)
	}
	wg.Wait()
}

// autoForward mirrors every port that a program on the host opens.
func autoForward(ctx context.Context, c *client.Client, host string) {
	type fwd struct {
		l    net.Listener
		seen bool
	}
	open := map[int]*fwd{}
	for {
		var ports []wire.Port
		if err := c.Call(ctx, "tcp.ports", struct{}{}, 0, nil, &ports, nil); err == nil {
			for _, f := range open {
				f.seen = false
			}
			for _, p := range ports {
				if p.Port < 1024 || p.Port == wire.DefaultPort || reserved(strconv.Itoa(p.Port)) {
					continue
				}
				if f := open[p.Port]; f != nil {
					f.seen = true
					continue
				}
				l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port))
				if err != nil {
					if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
						continue
					}
				}
				open[p.Port] = &fwd{l, true}
				fmt.Printf("+ http://%s reaches %s port %d on %s\n", l.Addr(), safe(p.Process), p.Port, host)
				go serveForward(ctx, c, l, fixed(net.JoinHostPort(dialable(p.Addr), strconv.Itoa(p.Port))), nil)
			}
			for n, f := range open {
				if !f.seen {
					f.l.Close()
					delete(open, n)
					fmt.Printf("- port %d on %s closed\n", n, host)
				}
			}
		} else if ctx.Err() == nil {
			var we *wire.Error
			if errors.As(err, &we) && we.Code == "forbidden" {
				die(err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// dialable turns a listening address into one to connect to.
func dialable(addr string) string {
	ip := net.ParseIP(addr)
	switch {
	case ip == nil:
		return "localhost"
	case ip.IsUnspecified() && ip.To4() == nil:
		return "localhost"
	case ip.IsUnspecified():
		return "127.0.0.1"
	}
	return addr
}

// socks5 reads the target a SOCKS5 client asks for. Names resolve on the host.
func socks5(nc net.Conn) (string, error) {
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	defer nc.SetDeadline(time.Time{})
	b := make([]byte, 256)
	read := func(n int) error { _, err := io.ReadFull(nc, b[:n]); return err }
	if err := read(2); err != nil || b[0] != 5 {
		return "", errors.New("not a SOCKS5 client")
	}
	if err := read(int(b[1])); err != nil {
		return "", err
	}
	nc.Write([]byte{5, 0})
	if err := read(4); err != nil {
		return "", err
	}
	if b[1] != 1 {
		nc.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		return "", errors.New("only CONNECT is supported")
	}
	var host string
	switch b[3] {
	case 1, 4:
		n := 4
		if b[3] == 4 {
			n = 16
		}
		if err := read(n); err != nil {
			return "", err
		}
		host = net.IP(b[:n]).String()
	case 3:
		if err := read(1); err != nil {
			return "", err
		}
		n := int(b[0])
		if err := read(n); err != nil {
			return "", err
		}
		host = string(b[:n])
	default:
		return "", errors.New("unknown address type")
	}
	if err := read(2); err != nil {
		return "", err
	}
	port := binary.BigEndian.Uint16(b)
	nc.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	return net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

// stdio makes this process's own input and output one end of a tunnel.
type stdio struct{}

func (stdio) Read(b []byte) (int, error)  { return os.Stdin.Read(b) }
func (stdio) Write(b []byte) (int, error) { return os.Stdout.Write(b) }
func (stdio) CloseWrite() error           { return os.Stdout.Close() }
func (stdio) Close() error                { os.Stdin.Close(); return os.Stdout.Close() }

func cmdProxy(ctx context.Context, fs *flag.FlagSet, in []string) {
	a := parse(fs, in)
	if len(a.pos) == 1 {
		a.pos = append(a.pos, "localhost:22")
	}
	a.need(2, "proxy HOST [TARGET:PORT]")
	c, err := dial(a.pos[0])
	if err != nil {
		die(err)
	}
	err = c.Tunnel(interruptible(ctx), "", a.pos[1], stdio{})
	c.Close()
	var we *wire.Error
	if errors.As(err, &we) {
		die(err)
	} else if err != nil {
		os.Exit(255) // ssh closed its end, which it reports itself
	}
}

// cmdSSHConfig prints or installs an ssh alias that runs over access. Programs that
// only know ssh, such as editors and the remote features of desktop agents,
// then get its reconnecting link without being changed.
func cmdSSHConfig(fs *flag.FlagSet, in []string) {
	install := fs.Bool("install", false, "")
	remove := fs.Bool("remove", false, "")
	file := fs.String("file", "", "")
	a := parse(fs, in)
	a.need(1, "ssh-config HOST [--install | --remove]")
	name := a.pos[0]
	if *file == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			die(err)
		}
		*file = filepath.Join(h, ".ssh", "config")
	}
	if *remove {
		if err := editSSHConfig(*file, name, ""); err != nil {
			die(err)
		}
		return
	}
	addr, h, err := lookup(name)
	if err != nil {
		die(err)
	}
	exe, err := program()
	if err != nil {
		die(err)
	}
	block := sshBlock(exe, name, addr, h)
	if *install {
		if err := editSSHConfig(*file, name, block); err != nil {
			die(err)
		}
		fmt.Printf("Added %s.access to %s. Use it wherever you would use %s.\n", name, *file, name)
		return
	}
	fmt.Printf("# access ssh-config %s --install adds this to your ssh config. Then use: ssh %s.access\n", name, name)
	fmt.Printf("# ssh, scp, rsync, git, VS Code, Claude and Codex then survive dropped connections.\n%s", block)
}

func sshBlock(exe, name string, addr ident.Address, h hostEntry) string {
	b := fmt.Sprintf("Host %s.access\n", name)
	user, hn, alias := "", "", ""
	if n := len(h.SSH); n > 0 {
		var ok bool
		if user, hn, ok = strings.Cut(h.SSH[n-1], "@"); !ok {
			user, hn = "", user
		}
		// The alias has another name, so what the user's config says about the
		// original one must be carried over.
		out, _ := exec.Command("ssh", append([]string{"-G"}, h.SSH...)...).Output()
		for _, l := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(strings.TrimSpace(l), " ")
			switch k {
			case "user":
				user = v
			case "identityfile", "certificatefile", "identityagent":
				b += fmt.Sprintf("  %s %q\n", map[string]string{"identityfile": "IdentityFile", "certificatefile": "CertificateFile",
					"identityagent": "IdentityAgent"}[k], v)
			case "identitiesonly":
				b += "  IdentitiesOnly " + v + "\n"
			case "hostname":
				hn = v
			case "hostkeyalias":
				alias = v
			}
		}
	}
	if hn == "" {
		if hn, _, _ = net.SplitHostPort(addr.Addr); hn == "" {
			hn = name
		}
	}
	if alias == "" {
		alias = hn
	}
	if user != "" {
		b += "  User " + user + "\n"
	}
	b += fmt.Sprintf("  HostName %s\n  HostKeyAlias %s\n", hn, alias)
	// A full path and ACCESS_HOME, because desktop apps start without the shell's settings.
	b += fmt.Sprintf("  ProxyCommand %s proxy %s\n", proxyProgram(exe), name)
	// access keeps the connection through an outage. ssh's own timer would end it.
	return b + "  ServerAliveInterval 0\n"
}

func proxyProgram(exe string) string {
	// ssh hands the line to a shell and expands % in it.
	q := strings.ReplaceAll(strconv.Quote(exe), "%", "%%")
	if h := os.Getenv("ACCESS_HOME"); h != "" && runtime.GOOS != "windows" {
		return "env ACCESS_HOME=" + strings.ReplaceAll(shellQuote(h), "%", "%%") + " " + q
	}
	return q
}

// editSSHConfig replaces the block for name at the end of the file, and leaves
// everything else as it is.
func editSSHConfig(file, name, block string) error {
	begin, end := "# access begin "+name+"\n", "# access end "+name+"\n"
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := string(old)
	if i := strings.Index(s, begin); i >= 0 {
		j := strings.Index(s, end)
		if j < i {
			return fmt.Errorf("%s: the access block for %s has no end line", file, name)
		}
		s = s[:i] + s[j+len(end):]
	}
	if block != "" {
		// ssh takes the first value it finds, so this must stand before any
		// "Host *". "Match all" ends it for whatever follows.
		s = begin + block + "Match all\n" + end + s
	}
	if s == string(old) {
		return nil
	}
	if r, err := filepath.EvalSymlinks(file); err == nil { // keep a link to a dotfiles folder
		file = r
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(file); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(file+".access-tmp", []byte(s), mode); err != nil {
		return err
	}
	return os.Rename(file+".access-tmp", file)
}
