//go:build !windows

package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func tty(script string) *wire.ExecParams {
	return &wire.ExecParams{Argv: []string{"/bin/sh", "-c", script}, PTY: &wire.PTY{Rows: 24, Cols: 80}}
}

func TestLiveShell(t *testing.T) {
	_, c, _ := setup(t)
	p := tty("")
	p.Argv = nil // the login shell
	p.Env = map[string]string{"PS1": "$ ", "PROMPT": "$ "}
	l := goLive(t, c, p)
	l.Input([]byte("echo sum=$((40+2)); stty size\r"))
	waitFor(t, l, 10*time.Second, "sum=42")
	waitFor(t, l, 5*time.Second, "24 80")
	l.Resize(wire.PTY{Rows: 30, Cols: 100})
	l.Input([]byte("clear; stty size; i=0; while [ $i -lt 200 ]; do echo row-$i; i=$((i+1)); done\r"))
	waitFor(t, l, 5*time.Second, "row-199")
	l.Input([]byte("exit 5\r"))
	<-l.Done()
	r, err := l.Result()
	if err != nil || r.ExitCode == nil || *r.ExitCode != 5 {
		t.Fatalf("%+v %v", r, err)
	}
	rows, skipped := l.History()
	s, _, _ := l.View()
	var all strings.Builder
	for _, r := range rows {
		all.WriteString(r.Text() + "\n")
	}
	all.WriteString(text(s))
	for i := range 200 {
		if n := strings.Count(all.String(), fmt.Sprintf("row-%d\n", i)); n != 1 {
			t.Fatalf("row %d appears %d times (skipped %d)", i, n, skipped)
		}
	}
}

// Every key must reach the program exactly once while the connection keeps dying.
func TestTypingSurvivesDrops(t *testing.T) {
	_, c, _ := setup(t)
	f := filepath.Join(t.TempDir(), "typed")
	l := goLive(t, c, tty("stty raw -echo; echo ready; exec cat > "+f))
	waitFor(t, l, 10*time.Second, "ready")
	var want bytes.Buffer
	drops := 0
	for i := range 3000 {
		b := fmt.Appendf(nil, "%d,", i)
		want.Write(b)
		l.Input(b)
		if i%300 == 299 {
			drops++
			drop(c)
		}
		time.Sleep(time.Millisecond)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		got, _ := os.ReadFile(f)
		if bytes.Equal(got, want.Bytes()) {
			break
		}
		if time.Now().After(deadline) {
			n := 0
			for n < len(got) && n < want.Len() && got[n] == want.Bytes()[n] {
				n++
			}
			t.Fatalf("typed %d bytes, program got %d, same up to %d", want.Len(), len(got), n)
		}
	}
	t.Logf("%d bytes exactly once across %d drops", want.Len(), drops)
	kill(t, c, l.Job())
}

// With a third of all packets lost, the viewer must still end on the same screen.
func TestScreenConvergesUnderLoss(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	rl := newMiddlebox(t, h.addr)
	c := h.via(id, rl.pc.LocalAddr().String(), "")
	c.NoTCP = true
	l := goLive(t, c, tty(`i=0; while [ $i -lt 400 ]; do printf '\033[%d;%dH\033[3%dmx%d' $((i*7%24+1)) $((i*13%70+1)) $((i%8)) $i; i=$((i+1)); [ $((i%20)) = 0 ] && sleep 0.05; done; printf '\033[1;1Hfinal'; sleep 60`))
	waitFor(t, l, 15*time.Second, "x5")
	rl.mu.Lock()
	n, gone := 0, 0
	rl.lose = func(string, bool) bool {
		n++
		if mrand.IntN(3) == 0 {
			gone++
			return true
		}
		return false
	}
	rl.mu.Unlock()
	waitFor(t, l, 30*time.Second, "final")
	time.Sleep(time.Second)
	rl.mu.Lock()
	rl.lose = nil
	rl.mu.Unlock()
	var s wire.Screen
	if err := h.client(id, "").Call(ctxT(t), "job.screen", wire.JobParams{Job: l.Job()}, 0, nil, &s, nil); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := l.View(); text(v) != s.Text {
		t.Fatalf("screens differ:\n%s\n---\n%s", text(v), s.Text)
	}
	t.Logf("same screen after losing %d of %d packets", gone, n)
	l.Close()
	kill(t, h.client(id, ""), l.Job())
}

// The path dies without a word, as when a laptop changes networks behind a NAT
// that forgets it. A new path must take over by itself.
func TestSilentPathLoss(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	rl := newMiddlebox(t, h.addr)
	c := h.via(id, rl.pc.LocalAddr().String(), t.TempDir())
	c.NoTCP = true
	l := goLive(t, c, tty("i=0; while :; do echo tick-$i; i=$((i+1)); sleep 0.1; done"))
	waitFor(t, l, 10*time.Second, "tick-5")
	rl.mu.Lock()
	dead := map[string]bool{}
	first := true
	rl.lose = func(from string, _ bool) bool {
		if first { // whoever talks now is cut off for good
			first, dead[from] = false, true
		}
		return dead[from]
	}
	rl.mu.Unlock()
	time.Sleep(300 * time.Millisecond) // lets a frame already under way arrive
	s, _, _ := l.View()
	before := text(s)
	t0 := time.Now()
	for {
		if s, _, st := l.View(); text(s) != before && st.Online {
			break
		}
		if time.Since(t0) > 12*time.Second {
			t.Fatal("never recovered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("back after %v", time.Since(t0).Round(10*time.Millisecond))
	l.Close()
	kill(t, h.client(id, ""), l.Job())
}

// After an outage, the first packets through must already carry the keys typed
// meanwhile, and bring the answer back.
func TestBackAtOnce(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	rl := newMiddlebox(t, h.addr)
	rl.setLag(50 * time.Millisecond)
	c := h.via(id, rl.pc.LocalAddr().String(), t.TempDir())
	c.NoTCP = true
	l := goLive(t, c, tty(`stty raw -echo; echo ready; exec cat`))
	waitFor(t, l, 10*time.Second, "ready")
	var took []time.Duration
	for i := range 3 {
		time.Sleep(700 * time.Millisecond)
		set := func(f func(string, bool) bool) { rl.mu.Lock(); rl.lose = f; rl.mu.Unlock() }
		set(func(string, bool) bool { return true })
		time.Sleep(600 * time.Millisecond)
		l.Input([]byte{"123"[i]})
		time.Sleep(time.Duration(900+400*i) * time.Millisecond)
		if s, _, _ := l.View(); strings.Contains(text(s), "123"[:i+1]) {
			t.Fatal("answered without a network")
		}
		set(nil)
		took = append(took, waitFor(t, l, 10*time.Second, "123"[:i+1]).Round(time.Millisecond))
	}
	t.Logf("back after %v, of which 50ms are the way back", took)
	slices.Sort(took)
	if took[1] > 400*time.Millisecond {
		t.Errorf("took %v", took)
	}
	l.Close()
	kill(t, h.client(id, ""), l.Job())
}

func TestUDPBlocked(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	// A port where TCP works and UDP packets vanish.
	hole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hole.Close()
	tl, err := net.Listen("tcp", hole.LocalAddr().String())
	if err != nil {
		t.Skip("port taken")
	}
	defer tl.Close()
	go func() {
		for {
			a, err := tl.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", h.addr)
			if err != nil {
				return
			}
			go func() { io.Copy(a, b); a.Close() }()
			go func() { io.Copy(b, a); b.Close() }()
		}
	}()
	sess := t.TempDir()
	run := func() time.Duration {
		c := h.via(id, hole.LocalAddr().String(), sess)
		defer c.Close()
		t0 := time.Now()
		if r := mustExec(t, c, sh("echo ok")); r.Stdout.Data != "ok\n" {
			t.Fatalf("%+v", r)
		}
		if p := c.Conn().Proto(); p != "tcp" {
			t.Fatal(p)
		}
		return time.Since(t0)
	}
	first, second := run(), run()
	if first > 2*time.Second || second > hedgeAfter {
		t.Fatalf("first %v, second %v", first, second)
	}
	// A ticket from a network where UDP worked must not delay the fallback.
	c := h.client(id, sess)
	c.NoTCP = true
	mustExec(t, c, sh("true"))
	c.Close()
	os.Remove(c.cache.path + markTCP)
	f := filepath.Join(t.TempDir(), "n")
	c = h.via(id, hole.LocalAddr().String(), sess)
	t0 := time.Now()
	mustExec(t, c, sh("echo x >> "+f))
	if d := time.Since(t0); d > 2500*time.Millisecond || lines(t, f) != 1 {
		t.Fatalf("after %v, ran %d times", d, lines(t, f))
	}
	t.Logf("first contact %v, then %v", first.Round(time.Millisecond), second.Round(time.Millisecond))

	// A live terminal over TCP.
	l := goLive(t, c, tty("read x; echo got:$x"))
	l.Input([]byte("abc\r"))
	waitFor(t, l, 5*time.Second, "got:abc")
	<-l.Done()
}

func TestTunnelSurvivesDrops(t *testing.T) {
	_, c, _ := setup(t)
	addr := echoServer(t)
	mine, theirs := localPair(t)
	done := make(chan error, 1)
	go func() { done <- c.Tunnel(ctxT(t), "", addr, theirs) }()
	data := make([]byte, 24<<20)
	rand.Read(data)
	go func() {
		for i := 0; i < len(data); i += 1 << 20 {
			mine.Write(data[i : i+1<<20])
			if i>>20%5 == 4 {
				drop(c)
			}
		}
		mine.CloseWrite()
	}()
	got, err := io.ReadAll(mine)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("%d of %d bytes back, %v", len(got), len(data), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, theirs = localPair(t)
	wantCode(t, c.Tunnel(ctxT(t), "", "127.0.0.1:1", theirs), "connect_failed")
}

func TestReverseTunnel(t *testing.T) {
	_, c, _ := setup(t)
	target := echoServer(t) // on the client's side
	ctx, cancel := context.WithCancel(ctxT(t))
	at := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.Listen(ctx, "127.0.0.1:0", func(a string) { at <- a }, func(conn, _ string) {
			nc, err := net.Dial("tcp", target)
			if err != nil {
				t.Error(err)
				return
			}
			go c.Tunnel(ctx, conn, "", nc.(*net.TCPConn))
		})
	}()
	addr := <-at
	for i := range 3 {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		nc.Write([]byte("hello"))
		nc.(*net.TCPConn).CloseWrite()
		if b, err := io.ReadAll(nc); string(b) != "hello" {
			t.Fatalf("%q %v", b, err)
		}
		if i == 0 {
			drop(c)
			time.Sleep(300 * time.Millisecond)
		}
	}
	cancel()
	<-done
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			break
		}
		nc.Close()
		if time.Now().After(deadline) {
			t.Fatal("still listening after the client left")
		}
	}
}

func TestNetRules(t *testing.T) {
	h, c, id := setup(t)
	addr := echoServer(t)
	try := func(a string) error {
		mine, theirs := localPair(t)
		mine.CloseWrite()
		return c.Tunnel(ctxT(t), "", a, theirs)
	}
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"net"}, Net: []string{addr}}})
	if err := try(addr); err != nil {
		t.Fatal(err)
	}
	wantCode(t, try("127.0.0.1:22"), "forbidden")
	// A tunnel that the host has lost is gone, and not forbidden.
	wantCode(t, c.Call(ctxT(t), "tcp", wire.TCPParams{Conn: NewID(), Recv: 5}, 0, nil, nil, nil), "no_such_conn")
	wantCode(t, c.Listen(ctxT(t), "127.0.0.1:0", nil, nil), "forbidden")
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"exec"}}})
	wantCode(t, try(addr), "forbidden")
	var ports []wire.Port
	wantCode(t, c.Call(ctxT(t), "tcp.ports", nil, 0, nil, &ports, nil), "forbidden")
}

func TestPortDiscovery(t *testing.T) {
	_, c, _ := setup(t)
	addr := echoServer(t)
	var ports []wire.Port
	if err := c.Call(ctxT(t), "tcp.ports", struct{}{}, 0, nil, &ports, nil); err != nil {
		t.Fatal(err)
	}
	for _, p := range ports {
		if strings.HasSuffix(addr, fmt.Sprintf(":%d", p.Port)) && p.PID == os.Getpid() {
			return
		}
	}
	t.Fatalf("%s is not in %+v", addr, ports)
}

// An agent can run a full-screen program: start it, press keys, read the screen.
func TestAgentDrivesTerminal(t *testing.T) {
	_, c, _ := setup(t)
	p := tty(`printf '\033[?1049h\033[2J\033[5;10HPick: '; read x; printf '\033[7;10HYou chose %s' "$x"; sleep 30`)
	p.WaitMs = 1
	r, err := c.Exec(ctxT(t), NewID(), *p, nil)
	if err != nil || r.State != wire.Running || !r.Screen {
		t.Fatalf("%+v %v", r, err)
	}
	var s wire.Screen
	if err := c.Call(ctxT(t), "job.screen", wire.JobParams{Job: r.Job, SettleMs: 200}, 0, nil, &s, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Text, "         Pick:") {
		t.Fatalf("%q", s.Text)
	}
	rid, in := NewID(), wire.JobParams{Job: r.Job, Input: "tea", Keys: []string{"enter"}, SettleMs: 200}
	for range 2 { // a retry must not type twice
		if err := c.CallID(ctxT(t), rid, "job.input", in, 0, nil, &s, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(s.Text, "You chose tea") || strings.Contains(s.Text, "teatea") {
		t.Fatalf("%q", s.Text)
	}
	wantCode(t, c.Call(ctxT(t), "job.input", wire.JobParams{Job: r.Job, Keys: []string{"hyper-q"}}, 0, nil, nil, nil), "bad_request")
	kill(t, c, r.Job)
}

func TestShowNeedsToken(t *testing.T) {
	_, c, _ := setup(t)
	l := goLive(t, c, tty(`read x; printf '\033]7422;show;wrong;/bad\007\033]7422;show;%s;/good\007' "$ACCESS_SHOW"; printf '\033]52;c;aGk=\007'; read x`))
	l.Input([]byte("\r"))
	got := map[string]string{}
	for len(got) < 2 {
		select {
		case e := <-l.Events():
			got[e.Kind] = e.Text + string(e.Data)
		case <-time.After(5 * time.Second):
			t.Fatalf("%v", got)
		}
	}
	if got["show"] != "/good" || got["clipboard"] != "hi" {
		t.Fatalf("%v", got)
	}
	l.Input([]byte("\r"))
	<-l.Done()
}

// Two windows share one terminal.
func TestTwoViewers(t *testing.T) {
	h, c, id := setup(t)
	l := goLive(t, c, tty("while read x; do echo got:$x; done"))
	l.Input([]byte("one\r"))
	waitFor(t, l, 5*time.Second, "got:one")
	c2 := h.client(id, "")
	l2, err := c2.Live(t.Context(), nil, l.Job(), wire.PTY{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, l2, 5*time.Second, "got:one")
	l2.Input([]byte("two\r"))
	waitFor(t, l, 5*time.Second, "got:two")
	l.Close()
	l2.Input([]byte("three\r"))
	waitFor(t, l2, 5*time.Second, "got:three")
	l2.Input([]byte{4})
	<-l2.Done()
	if r, err := l2.Result(); err != nil || *r.ExitCode != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestLiveRefusals(t *testing.T) {
	h, c, id := setup(t)
	r := mustExec(t, c, sh("true"))
	l, _ := c.Live(t.Context(), nil, r.Job, wire.PTY{Rows: 24, Cols: 80})
	<-l.Done()
	_, err := l.Result()
	wantCode(t, err, "no_screen")
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"exec"}, Exec: [][]string{{"uptime"}}}})
	l = goLive(t, c, tty("true"))
	<-l.Done()
	_, err = l.Result()
	wantCode(t, err, "forbidden")
}

func TestCleanAndScript(t *testing.T) {
	_, c, _ := setup(t)
	p := wire.ExecParams{Script: `printf '\033[31mred\033[0m 1%%\r 50%%\r100%%\n'`, View: wire.View{Clean: true}}
	if r := mustExec(t, c, p); r.Stdout.Data != "100%\n" {
		t.Fatalf("%q", r.Stdout.Data)
	}
	_, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Script: "x", Argv: []string{"y"}}, nil)
	wantCode(t, err, "bad_request")
}

// A key the host does not know may not hold a connection open.
func TestStrangersAreDisconnected(t *testing.T) {
	t.Parallel()
	h := startHost(t)
	c := h.client(newID(t), "")
	_, err := c.Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "unauthorized")
	select {
	case <-c.Conn().Context().Done():
	case <-time.After(13 * time.Second):
		t.Fatal("still connected")
	}
}
