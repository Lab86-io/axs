package client

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

type host struct {
	t     *testing.T
	state string
	addr  string
	key   string
	stop  func()
	srv   *server.Server

	devices devices
}

type devices func(context.Context) (*tailnet.Net, error)

func newID(t *testing.T) *ident.Identity {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	id, err := ident.New(priv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func startHost(t *testing.T, keys ...server.AuthEntry) *host { return startOn(t, nil, keys...) }

// startOn starts a host that sees these devices on its tailnet.
func startOn(t *testing.T, devices devices, keys ...server.AuthEntry) *host {
	h := &host{t: t, state: t.TempDir(), addr: "127.0.0.1:0", devices: devices}
	h.authorize(keys...)
	h.start()
	t.Cleanup(func() { h.stop() })
	return h
}

func (h *host) authorize(keys ...server.AuthEntry) {
	b, _ := json.Marshal(server.AuthFile{Keys: keys})
	if err := os.WriteFile(filepath.Join(h.state, "authorized.json"), b, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) start() {
	s, err := server.New(h.state, true)
	if err != nil {
		h.t.Fatal(err)
	}
	s.Recheck = 300 * time.Millisecond
	if h.devices != nil {
		s.Devices = h.devices
	}
	h.srv = s
	var pc net.PacketConn
	var tl net.Listener
	// UDP and TCP on one port, which a parallel test may take. Windows also keeps
	// whole ranges of ports to itself, others for TCP than for UDP.
	for n := range 40 {
		if n%2 == 0 {
			if tl, err = net.Listen("tcp", h.addr); err != nil {
				continue
			}
			if pc, err = net.ListenPacket("udp", tl.Addr().String()); err == nil {
				break
			}
			tl.Close()
			continue
		}
		if pc, err = net.ListenPacket("udp", h.addr); err != nil {
			continue
		}
		if tl, err = net.Listen("tcp", pc.LocalAddr().String()); err == nil {
			break
		}
		pc.Close()
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.addr, h.key = pc.LocalAddr().String(), s.Key()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Serve(ctx, pc, tl); <-ctx.Done() }()
	h.stop = func() { cancel(); <-done; tl.Close(); pc.Close(); s.Close() }
}

func (h *host) client(id *ident.Identity, sessions string) *Client {
	c := New(id, ident.Address{Key: h.key, Addr: h.addr}, sessions)
	h.t.Cleanup(c.Close)
	return c
}

func full(id *ident.Identity) server.AuthEntry {
	return server.AuthEntry{Key: id.Pub, Name: "test", Caps: wire.Caps{Ops: []string{"*"}}}
}

func setup(t *testing.T) (*host, *Client, *ident.Identity) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	return h, h.client(id, ""), id
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustExec(t *testing.T, c *Client, p wire.ExecParams) *wire.JobResult {
	t.Helper()
	r, err := c.Exec(ctxT(t), NewID(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func wantCode(t *testing.T, err error, code string) *wire.Error {
	t.Helper()
	var we *wire.Error
	if !errors.As(err, &we) || we.Code != code {
		t.Fatalf("got error %v, want code %s", err, code)
	}
	return we
}

// middlebox sits between the two on UDP and records what the client sends.
type middlebox struct {
	pc   net.PacketConn
	mu   sync.Mutex
	rec  [][]byte
	lose func(from string, up bool) bool // under mu
	lag  time.Duration                   // added to what the server sends, under mu
}

func (r *middlebox) setLag(d time.Duration) { r.mu.Lock(); defer r.mu.Unlock(); r.lag = d }

func (r *middlebox) lost(from string, up bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lose != nil && r.lose(from, up)
}

func newMiddlebox(t *testing.T, dst string) *middlebox {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &middlebox{pc: pc}
	da, _ := net.ResolveUDPAddr("udp", dst)
	up := map[string]*net.UDPConn{}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				for _, u := range up {
					u.Close()
				}
				return
			}
			b := bytes.Clone(buf[:n])
			r.mu.Lock()
			r.rec = append(r.rec, b)
			r.mu.Unlock()
			u := up[from.String()]
			if u == nil {
				u, _ = net.DialUDP("udp", nil, da)
				up[from.String()] = u
				type late struct {
					at time.Time
					b  []byte
				}
				back := make(chan late, 1<<14) // a queue, so that no packet overtakes another
				go func() {
					for p := range back {
						time.Sleep(time.Until(p.at))
						pc.WriteTo(p.b, from)
					}
				}()
				go func() {
					defer close(back)
					rb := make([]byte, 65536)
					for {
						n, err := u.Read(rb)
						if err != nil {
							return
						}
						if !r.lost(from.String(), false) {
							r.mu.Lock()
							lag := r.lag
							r.mu.Unlock()
							back <- late{time.Now().Add(lag), bytes.Clone(rb[:n])}
						}
					}
				}()
			}
			if !r.lost(from.String(), true) {
				u.Write(b)
			}
		}
	}()
	return r
}

func (h *host) via(id *ident.Identity, addr, sessions string) *Client {
	c := New(id, ident.Address{Key: h.key, Addr: addr}, sessions)
	h.t.Cleanup(c.Close)
	return c
}

func goLive(t *testing.T, c *Client, p *wire.ExecParams) *Live {
	t.Helper()
	l, err := c.Live(t.Context(), p, "", *p.PTY)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func text(s *screen.State) string {
	var b strings.Builder
	for _, r := range s.Rows {
		b.WriteString(r.Text() + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func waitFor(t *testing.T, l *Live, limit time.Duration, what string) time.Duration {
	t.Helper()
	t0 := time.Now()
	for {
		s, _, _ := l.View()
		if strings.Contains(text(s), what) {
			return time.Since(t0)
		}
		select {
		case <-l.Updated():
		case <-time.After(20 * time.Millisecond):
		}
		if time.Since(t0) > limit {
			_, err := l.Result()
			t.Fatalf("no %q within %v (err %v); screen:\n%s", what, limit, err, text(s))
		}
	}
}

// kill ends a job and waits, so it does not write into a removed directory.
func kill(t *testing.T, c *Client, job string) {
	c.Call(ctxT(t), "job.signal", wire.JobParams{Job: job, Signal: "KILL"}, 0, nil, nil, nil)
	c.Call(ctxT(t), "job.wait", wire.JobParams{Job: job}, 0, nil, nil, nil)
}

func echoServer(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.(*net.TCPConn).CloseWrite() }()
		}
	}()
	return l.Addr().String()
}

func localPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := l.Accept()
	return a.(*net.TCPConn), b.(*net.TCPConn)
}

func drop(c *Client) {
	if conn := c.Conn(); conn != nil {
		conn.CloseWithError(9, "test drop")
	}
}

func lines(t *testing.T, path string) int {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}
