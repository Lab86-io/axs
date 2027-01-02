//go:build !windows

package client

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func attempts(l *Live) int            { l.mu.Lock(); defer l.mu.Unlock(); return l.attempts }
func shown(l *Live) string            { s, _, _ := l.View(); return text(s) }
func shell(s string) *wire.ExecParams { return tty("stty -echo; echo ready; " + s) }

// A link with a control character in it once made every frame unreadable.
func TestOddLinkDoesNotBreakTheSession(t *testing.T) {
	_, c, _ := setup(t)
	l := goLive(t, c, shell(`read x; printf '\033]8;;http://x/\302\233\033\\link\033]8;;\033\\\n'; echo after; sleep 60`))
	waitFor(t, l, 5*time.Second, "ready")
	l.Input([]byte("\r"))
	waitFor(t, l, 5*time.Second, "after")
	time.Sleep(500 * time.Millisecond)
	if n := attempts(l); n != 1 {
		t.Errorf("%d connections", n)
	}
	kill(t, c, l.Job())
}

// History lines that are huge once encoded must still arrive.
func TestLongLinksInHistory(t *testing.T) {
	_, c, _ := setup(t)
	var b strings.Builder
	x := uint64(1)
	for range 450 {
		b.WriteString("\x1b]8;;http://x/")
		for range 1900 {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			b.WriteByte("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"[x%62])
		}
		b.WriteString("\x1b\\l\x1b]8;;\x1b\\\n")
	}
	f := filepath.Join(t.TempDir(), "f")
	os.WriteFile(f, []byte(b.String()), 0o600)
	p := shell(`read x; cat "$F"; echo after; sleep 60`)
	p.Env = map[string]string{"F": f}
	l := goLive(t, c, p)
	waitFor(t, l, 5*time.Second, "ready")
	l.Input([]byte("\r"))
	waitFor(t, l, 10*time.Second, "after")
	n, links := 0, 0
	for t0 := time.Now(); n < 420 && time.Since(t0) < 10*time.Second; time.Sleep(20 * time.Millisecond) {
		rows, skipped := l.History()
		n += len(rows) + int(skipped)
		for _, r := range rows {
			if len(r.Cells) > 0 && len(r.Cells[0].St.Link) > 1900 {
				links++
			}
		}
	}
	if n < 420 || links < 400 || attempts(l) != 1 {
		t.Errorf("%d lines, %d with their link, %d connections", n, links, attempts(l))
	}
	kill(t, c, l.Job())
}

// A paste into a program that is not reading must not freeze its screen, and a
// reconnect in the meantime must not lose any of it.
func TestScreenMovesWhileInputWaits(t *testing.T) {
	_, c, _ := setup(t)
	l := goLive(t, c, tty(`stty raw -echo; echo ready; i=0; while :; do printf '\033[Hn=%d.' $i; i=$((i+1)); sleep 0.05; done`))
	reach := func(n int) { // no number is on the screen for long, so a later one will do
		t.Helper()
		for t0 := time.Now(); ; time.Sleep(10 * time.Millisecond) {
			s := shown(l)
			_, at, _ := strings.Cut(s, "n=")
			at, _, _ = strings.Cut(at, ".")
			if i, err := strconv.Atoi(at); err == nil && i >= n {
				return
			}
			if time.Since(t0) > 10*time.Second {
				t.Fatalf("not at %d after %v; screen:\n%s", n, time.Since(t0), s)
			}
		}
	}
	reach(5)
	l.Input([]byte(strings.Repeat("x", 600_000)))
	for _, n := range []int{40, 60} {
		reach(n)
		drop(c)
	}
	reach(120)
	kill(t, c, l.Job())
}

// Many other windows coming and going must not push out one that is open, nor
// one that is only away for a moment with input of its own.
func TestManyViewers(t *testing.T) {
	h, c, id := setup(t)
	l := goLive(t, c, shell(`while read x; do echo "got $x"; done`))
	waitFor(t, l, 5*time.Second, "ready")
	l.Input([]byte("one\r"))
	waitFor(t, l, 5*time.Second, "got one")
	c2 := h.client(id, "")
	for range 70 {
		x, err := c2.Live(t.Context(), nil, l.Job(), wire.PTY{Rows: 24, Cols: 80})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, x, 5*time.Second, "got one")
		x.Close()
	}
	drop(c)
	l.Input([]byte("two\r"))
	waitFor(t, l, 8*time.Second, "got two")
	if s := shown(l); strings.Count(s, "got two") != 1 {
		t.Errorf("typed more than once:\n%s", s)
	}
	kill(t, c, l.Job())
}

func ended(t *testing.T, l *Live, code string) {
	t.Helper()
	select {
	case <-l.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the terminal is still open")
	}
	_, err := l.Result()
	wantCode(t, err, code)
}

// Taking a key away closes what it already has open.
func TestRevocationReachesOpenSessions(t *testing.T) {
	id, admin := newID(t), newID(t)
	t.Parallel()
	h := startHost(t, full(id), full(admin))
	c := h.client(id, "")
	l := goLive(t, c, shell(`while read x; do sh -c "$x"; done`))
	waitFor(t, l, 5*time.Second, "ready")
	addr := echoServer(t)
	mine, theirs := localPair(t)
	defer mine.Close()
	tunnel := make(chan error, 1)
	go func() { tunnel <- c.Tunnel(context.Background(), "", addr, theirs) }()
	mine.Write([]byte("hi"))
	io.ReadFull(mine, make([]byte, 2))

	h.authorize(full(admin))
	ended(t, l, "unauthorized")
	select {
	case err := <-tunnel:
		if err == nil {
			t.Error("the tunnel ended as if all was well")
		}
	case <-time.After(10 * time.Second):
		t.Error("the tunnel is still open")
	}
	kill(t, h.client(admin, ""), l.Job())
}

func TestExpiryReachesOpenSessions(t *testing.T) {
	id, admin := newID(t), newID(t)
	t.Parallel()
	e := full(id)
	e.Expires = time.Now().Add(3 * time.Second).Unix()
	h := startHost(t, e, full(admin))
	l := goLive(t, h.client(id, ""), shell(`sleep 60`))
	waitFor(t, l, 2*time.Second, "ready")
	ended(t, l, "unauthorized")
	kill(t, h.client(admin, ""), l.Job())
}

// A key that may now only run uptime must lose the shell it once started.
func TestNarrowedKeyLosesItsShell(t *testing.T) {
	id := newID(t)
	t.Parallel()
	h := startHost(t, full(id))
	c := h.client(id, "")
	l := goLive(t, c, shell(`while read x; do sh -c "$x"; done`))
	waitFor(t, l, 5*time.Second, "ready")
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"exec"}, Exec: [][]string{{"uptime", "$"}}}})
	ended(t, l, "forbidden")
	err := c.Call(ctxT(t), "job.input", wire.JobParams{Job: l.Job(), Input: "echo pwned\r"}, 0, nil, nil, nil)
	wantCode(t, err, "forbidden")
	_, err = c.Attach(ctxT(t), l.Job(), Streams{Stdout: io.Discard, Stderr: io.Discard})
	wantCode(t, err, "forbidden")
	kill(t, c, l.Job()) // its own job, so it may still end it
}

// Refused strangers may not fill the disk through the audit log.
func TestAuditLogIsBounded(t *testing.T) {
	t.Parallel()
	h := startHost(t)
	c := dialStranger(t, h)
	op := strings.Repeat("\u2028", 20000)
	n, t0 := 0, time.Now()
	for ; time.Since(t0) < 2*time.Second || n < 200 && time.Since(t0) < time.Minute; n++ {
		st, err := c.Open(t.Context())
		if err != nil {
			c = dialStranger(t, h)
			continue
		}
		wire.WriteFrame(st, wire.FRequest, []byte(`{"v":0,"op":"`+op+`","id":"x","ts":0}`))
		io.Copy(io.Discard, st)
		st.Close()
	}
	st, err := os.Stat(filepath.Join(h.state, "audit.jsonl"))
	most := 105 + int(time.Since(t0).Seconds()) // a hundred at once, then one a second
	if err != nil || st.Size() > int64(most)*950 || lines(t, filepath.Join(h.state, "audit.jsonl")) > most {
		t.Errorf("%d refusals left a log of %d bytes (%v)", n, st.Size(), err)
	}
	if n < 200 {
		t.Errorf("only %d refusals, too few to prove anything", n)
	}
}

// Finished tunnels give their place back at once.
func TestShortTunnels(t *testing.T) {
	_, c, _ := setup(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			x, err := l.Accept()
			if err != nil {
				return
			}
			io.WriteString(x, "hi")
			x.Close()
		}
	}()
	const total = 700 // more than one key may have open
	busy, errs := make(chan struct{}, 16), make(chan error, total)
	for range total {
		busy <- struct{}{}
		go func() {
			defer func() { <-busy }()
			a, b := localPair(t)
			go func() { io.Copy(io.Discard, a); a.Close() }()
			if err := c.Tunnel(ctxT(t), "", l.Addr().String(), b); err != nil {
				errs <- err
			}
		}()
	}
	for range cap(busy) {
		busy <- struct{}{}
	}
	if len(errs) > 0 {
		t.Errorf("%d of %d failed, first: %v", len(errs), total, <-errs)
	}
}

// A key with net rules learns nothing about other ports.
func TestPortsAreFiltered(t *testing.T) {
	id := newID(t)
	t.Parallel()
	open, other := echoServer(t), echoServer(t)
	_, port, _ := net.SplitHostPort(open)
	h := startHost(t, server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"net"}, Net: []string{"localhost:" + port}}})
	var ps []wire.Port
	if err := h.client(id, "").Call(ctxT(t), "tcp.ports", struct{}{}, 0, nil, &ps, nil); err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || fmt.Sprint(ps[0].Port) != port || ps[0].PID != 0 || ps[0].Process != "" {
		t.Errorf("open %s, other %s, saw %+v", open, other, ps)
	}
}
