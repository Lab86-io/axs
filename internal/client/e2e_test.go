//go:build !windows

package client

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func sh(s string) wire.ExecParams { return wire.ExecParams{Argv: []string{"/bin/sh", "-c", s}} }

func TestArgvIsExact(t *testing.T) {
	_, c, _ := setup(t)
	args := []string{"a b", "$HOME", "it's", `"q"`, "x;y|z", "new\nline", "", "*", "ünï"}
	r := mustExec(t, c, wire.ExecParams{Argv: append([]string{"printf", "<%s>"}, args...)})
	if want := "<" + strings.Join(args, "><") + ">"; r.Stdout.Data != want {
		t.Fatalf("got %q want %q", r.Stdout.Data, want)
	}
}

func TestResultShape(t *testing.T) {
	_, c, _ := setup(t)
	r := mustExec(t, c, sh("echo out; echo err >&2; exit 7"))
	if r.State != wire.Exited || *r.ExitCode != 7 || r.Stdout.Data != "out\n" || r.Stderr.Data != "err\n" {
		t.Fatalf("%+v", r)
	}
	if r = mustExec(t, c, sh("kill -KILL $$")); r.State != wire.Signaled || r.Signal != "SIGKILL" {
		t.Fatalf("%+v", r)
	}
	_, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{"ls -la"}}, nil)
	if e := wantCode(t, err, "not_found"); e.Executed != wire.ExecNo || !strings.Contains(e.Message, "not a shell string") {
		t.Fatalf("%+v", e)
	}
	if r = mustExec(t, c, sh(`printf '\377\376'`)); r.Stdout.Encoding != "base64" || r.Stdout.Data != "//4=" {
		t.Fatalf("%+v", r.Stdout)
	}
}

func TestStdin(t *testing.T) {
	_, c, _ := setup(t)
	big := bytes.Repeat([]byte("0123456789abcde\n"), 200_000) // 3.2 MB
	r, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{"wc", "-c"}, View: wire.View{WaitMs: 5000}},
		func() io.Reader { return bytes.NewReader(big) })
	if err != nil || strings.TrimSpace(r.Stdout.Data) != fmt.Sprint(len(big)) {
		t.Fatalf("%+v %v", r, err)
	}
	// A command that ignores stdin must not hang or fail.
	r, err = c.Exec(ctxT(t), NewID(), sh("echo hi"), func() io.Reader { return bytes.NewReader(big) })
	if err != nil || r.Stdout.Data != "hi\n" {
		t.Fatalf("%+v %v", r, err)
	}
	// Without stdin a reader sees EOF at once.
	if r = mustExec(t, c, wire.ExecParams{Argv: []string{"cat"}}); *r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestAtMostOnce(t *testing.T) {
	h, c, id := setup(t)
	f := filepath.Join(t.TempDir(), "n")
	p, rid := sh("echo x >> "+f+"; sleep 0.2; echo done"), NewID()
	var wg sync.WaitGroup
	var replays int
	var mu sync.Mutex
	for i := range 20 {
		wg.Go(func() {
			cl := c
			if i%2 == 0 {
				cl = h.client(id, "") // half arrive on their own connection
			}
			r, err := cl.Exec(ctxT(t), rid, p, nil)
			if err != nil || r.Stdout.Data != "done\n" {
				t.Errorf("%+v %v", r, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if r.Replayed {
				replays++
			}
		})
	}
	wg.Wait()
	if n := lines(t, f); n != 1 || replays != 19 {
		t.Fatalf("ran %d times, %d replays", n, replays)
	}
	_, err := c.Exec(ctxT(t), rid, sh("echo other"), nil)
	wantCode(t, err, "id_conflict")
}

func TestSurvivesServerRestart(t *testing.T) {
	h, c, id := setup(t)
	f := filepath.Join(t.TempDir(), "n")
	p, rid := sh("echo x >> "+f), NewID()
	if _, err := c.Exec(ctxT(t), rid, p, nil); err != nil {
		t.Fatal(err)
	}
	long := NewID()
	if _, err := c.Exec(ctxT(t), long, wire.ExecParams{Argv: []string{"sleep", "3"}, View: wire.View{WaitMs: 1}}, nil); err != nil {
		t.Fatal(err)
	}
	h.stop()
	h.start()
	r, err := c.Exec(ctxT(t), rid, p, nil) // same client, old connection now dead
	if err != nil || !r.Replayed || *r.ExitCode != 0 || lines(t, f) != 1 {
		t.Fatalf("%+v %v lines=%d", r, err, lines(t, f))
	}
	var got wire.JobResult
	err = c.Call(ctxT(t), "job.wait", wire.JobParams{Job: wire.JobID(id.Pub, long)}, 0, nil, &got, nil)
	if err != nil || got.State != wire.Unknown || got.Reason != "server_restarted" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestStreamResumesExactly(t *testing.T) {
	_, c, _ := setup(t)
	var out, errb bytes.Buffer
	var drops int
	c.OnReconnect = func() { drops++ }
	stop := make(chan struct{})
	go func() {
		for i := 0; i < 5; i++ {
			select {
			case <-stop:
				return
			case <-time.After(150 * time.Millisecond):
			}
			c.mu.Lock()
			if c.conn != nil {
				c.conn.CloseWithError(9, "test drop")
			}
			c.mu.Unlock()
		}
	}()
	r, err := c.Run(ctxT(t), sh("i=0; while [ $i -lt 3000 ]; do echo line-$i; echo e-$i >&2; i=$((i+1)); [ $((i%50)) = 0 ] && sleep 0.02; done; exit 3"),
		Streams{Stdout: &out, Stderr: &errb})
	close(stop)
	if err != nil || *r.ExitCode != 3 {
		t.Fatalf("%+v %v", r, err)
	}
	var w, we strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&w, "line-%d\n", i)
		fmt.Fprintf(&we, "e-%d\n", i)
	}
	if out.String() != w.String() || errb.String() != we.String() {
		t.Fatalf("output differs: %d/%d bytes", out.Len(), w.Len())
	}
	if drops < 2 {
		t.Fatalf("only %d drops; test proved nothing", drops)
	}
}

func TestBoundedOutput(t *testing.T) {
	_, c, _ := setup(t)
	p := sh("i=0; while [ $i -lt 20000 ]; do echo é$i; i=$((i+1)); done")
	p.Head, p.Tail = 101, 100
	r := mustExec(t, c, p)
	o := r.Stdout
	if o.Omitted == nil || !strings.HasPrefix(o.Data, "é0\n") || !strings.HasSuffix(o.Tail, "é19999\n") || o.Encoding != "" {
		t.Fatalf("%+v", o)
	}
	var mid bytes.Buffer
	var rr wire.ReadResult
	err := c.Call(ctxT(t), "job.read", wire.JobParams{Job: r.Job, Offset: o.Omitted[0], Limit: o.Omitted[1] - o.Omitted[0]}, 0, nil, &rr, &mid)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&want, "é%d\n", i)
	}
	if o.Data+mid.String()+o.Tail != want.String() {
		t.Fatal("head + omitted + tail does not rebuild the stream")
	}
}

func TestJobLifecycle(t *testing.T) {
	_, c, _ := setup(t)
	// A backgrounded child holding stdout must not hold the result.
	t0 := time.Now()
	if r := mustExec(t, c, sh("sleep 5 & echo started")); r.Stdout.Data != "started\n" || time.Since(t0) > 3*time.Second {
		t.Fatalf("%+v after %v", r, time.Since(t0))
	}
	// wait_ms returns early and leaves the job running; timeout stops the group.
	p := sh("sleep 30 & wait")
	p.WaitMs, p.TimeoutMs = 50, 400
	r := mustExec(t, c, p)
	if r.State != wire.Running {
		t.Fatalf("%+v", r)
	}
	var got wire.JobResult
	if err := c.Call(ctxT(t), "job.wait", wire.JobParams{Job: r.Job}, 0, nil, &got, nil); err != nil {
		t.Fatal(err)
	}
	if got.Reason != "timeout" || got.DurationMs > 3000 {
		t.Fatalf("%+v", got)
	}
	// Signal.
	p = wire.ExecParams{Argv: []string{"sleep", "30"}, View: wire.View{WaitMs: 1}}
	r = mustExec(t, c, p)
	if err := c.Call(ctxT(t), "job.signal", wire.JobParams{Job: r.Job, Signal: "TERM"}, 0, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctxT(t), "job.wait", wire.JobParams{Job: r.Job}, 0, nil, &got, nil); err != nil || got.Signal != "SIGTERM" || got.Reason != "killed" {
		t.Fatalf("%+v %v", got, err)
	}
}

// A dropped upload must never look like a complete one.
func TestTruncatedStdinStopsJob(t *testing.T) {
	h, c, id := setup(t)
	f := filepath.Join(t.TempDir(), "imported")
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte("half of the data\n"))
	res := make(chan *wire.JobResult, 1)
	go func() {
		r, _ := c.Run(ctxT(t), sh("cat >/dev/null && echo complete > "+f), Streams{Stdin: pr, Stdout: io.Discard, Stderr: io.Discard})
		res <- r
	}()
	time.Sleep(400 * time.Millisecond)
	c.mu.Lock()
	c.conn.CloseWithError(9, "test drop")
	c.mu.Unlock()
	r := <-res
	if r == nil || r.Reason != "stdin_aborted" {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(f); err == nil {
		t.Fatal("job treated truncated stdin as complete")
	}
	_, _ = h, id
}

func audits(t *testing.T, h *host, rid string) (n int) {
	b, _ := os.ReadFile(filepath.Join(h.state, "audit.jsonl"))
	return strings.Count(string(b), `"id":"`+rid+`"`)
}

func TestZeroRTTAndPacketReplay(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	rl := newMiddlebox(t, h.addr)
	sess := t.TempDir()
	mk := func() *Client {
		c := New(id, ident.Address{Key: h.key, Addr: rl.pc.LocalAddr().String()}, sess)
		t.Cleanup(c.Close)
		return c
	}
	c1 := mk()
	mustExec(t, c1, sh("true"))
	if c1.Used0RTT() {
		t.Fatal("first contact cannot be 0-RTT")
	}
	c1.Close()

	rl.mu.Lock()
	rl.rec = nil
	rl.lag = 100 * time.Millisecond // so the request must leave before the server has answered
	rl.mu.Unlock()
	f, rid := filepath.Join(t.TempDir(), "n"), NewID()
	c2 := mk()
	if _, err := c2.Exec(ctxT(t), rid, sh("echo x >> "+f), nil); err != nil {
		t.Fatal(err)
	}
	if !c2.Used0RTT() {
		t.Fatal("second contact did not use 0-RTT")
	}
	c2.Close()
	rl.mu.Lock()
	captured := rl.rec
	rl.mu.Unlock()
	base := audits(t, h, rid)

	// An attacker resends the captured packets from fresh sockets. The copies share
	// a connection id, so the server takes one, and the next only once the first
	// has run into the handshake timeout of 5 s.
	for deadline := time.Now().Add(25 * time.Second); audits(t, h, rid) < base+2; {
		if time.Now().After(deadline) {
			t.Fatalf("replay never reached the server (%d audits); test proved nothing", audits(t, h, rid))
		}
		u, err := net.Dial("udp", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range captured {
			u.Write(p)
		}
		time.Sleep(300 * time.Millisecond)
		u.Close()
	}
	if n := lines(t, f); n != 1 {
		t.Fatalf("command ran %d times", n)
	}
	t.Logf("server accepted %d replayed copies; command ran once", audits(t, h, rid)-base)
}

func TestZeroRTTRejectedAfterRestart(t *testing.T) {
	t.Parallel()
	id := newID(t)
	h := startHost(t, full(id))
	sess := t.TempDir()
	a := h.client(id, sess)
	mustExec(t, a, sh("true"))
	a.Close()
	h.stop()
	h.start()
	f := filepath.Join(t.TempDir(), "n")
	b := h.client(id, sess) // its ticket is for keys the server no longer has
	if r := mustExec(t, b, sh("echo x >> "+f)); *r.ExitCode != 0 || lines(t, f) != 1 {
		t.Fatalf("%+v", r)
	}
	// Streaming takes a different path through the client.
	b.Close()
	h.stop()
	h.start()
	var out bytes.Buffer
	if _, err := h.client(id, sess).Run(ctxT(t), sh("echo ok"), Streams{Stdout: &out, Stderr: io.Discard}); err != nil || out.String() != "ok\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestStaleRequestRefused(t *testing.T) {
	_, c, _ := setup(t)
	conn, err := c.connect(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	st, _ := conn.Open(ctxT(t))
	raw, _ := json.Marshal(sh("true"))
	wire.WriteJSON(st, wire.FRequest, wire.Request{Op: "exec", ID: NewID(), TS: time.Now().Add(-6 * time.Minute).UnixMilli(), Params: raw})
	_, err = readEvent(st)
	wantCode(t, err, "stale")
}

func TestAuthorization(t *testing.T) {
	h, c, id := setup(t)
	mustExec(t, c, sh("true"))

	_, err := h.client(newID(t), "").Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "unauthorized")

	// Revocation applies to the next request on an open connection.
	h.authorize()
	_, err = c.Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "unauthorized")

	// Exec rules.
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"exec"}, Exec: [][]string{{"echo", "ok"}, {"uptime", "$"}}}})
	mustExec(t, c, wire.ExecParams{Argv: []string{"echo", "ok", "more"}})
	mustExec(t, c, wire.ExecParams{Argv: []string{"uptime"}})
	for _, p := range []wire.ExecParams{
		{Argv: []string{"echo", "no"}}, {Argv: []string{"uptime", "x"}}, sh("echo ok"), {Argv: []string{"/tmp/echo", "ok"}},
		{Argv: []string{"echo", "ok"}, Env: map[string]string{"PATH": "/tmp"}},
	} {
		_, err := c.Exec(ctxT(t), NewID(), p, nil)
		wantCode(t, err, "forbidden")
	}
	wantCode(t, c.Call(ctxT(t), "fs.stat", wire.FSParams{Path: "/etc/hosts"}, 0, nil, nil, nil), "forbidden")

	// A misspelled rule must close access, not open it.
	os.WriteFile(filepath.Join(h.state, "authorized.json"),
		[]byte(`{"keys":[{"key":"`+id.Pub+`","caps":{"ops":["exec"],"exce":[["echo"]]}}]}`), 0o600)
	_, err = c.Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "unauthorized")

	// Expired entry.
	e := full(id)
	e.Expires = time.Now().Unix() - 1
	h.authorize(e)
	_, err = c.Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "unauthorized")
}

func TestJobsArePrivate(t *testing.T) {
	h, c, id := setup(t)
	other := newID(t)
	h.authorize(full(id), server.AuthEntry{Key: other.Pub, Caps: wire.Caps{Ops: []string{"exec"}, Exec: [][]string{{"echo"}}}})
	r := mustExec(t, c, sh("echo secret"))
	o := h.client(other, "")
	wantCode(t, o.Call(ctxT(t), "job.wait", wire.JobParams{Job: r.Job}, 0, nil, nil, nil), "no_such_job")
	var l []wire.JobResult
	if err := o.Call(ctxT(t), "job.list", struct{}{}, 0, nil, &l, nil); err != nil || len(l) != 0 {
		t.Fatalf("%v %v", l, err)
	}
}

func TestPathLimits(t *testing.T) {
	h, c, id := setup(t)
	dir, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, "in"), []byte("in"), 0o644)
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644)
	os.Symlink(outside, filepath.Join(dir, "linkdir"))
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link"))
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"fs.read", "fs.write"}, Paths: []string{dir}}})
	var out bytes.Buffer
	if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: dir + "/in"}, 0, nil, nil, &out); err != nil || out.String() != "in" {
		t.Fatalf("%q %v", out.String(), err)
	}
	for _, p := range []string{outside + "/secret", dir + "/link", dir + "/linkdir/secret", dir + "/../" + filepath.Base(outside) + "/secret", dir + "x"} {
		var out bytes.Buffer
		if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: p}, 0, nil, nil, &out); err == nil || out.Len() > 0 {
			t.Errorf("read of %s escaped", p)
		}
		if err := c.WriteFile(ctxT(t), wire.FSParams{Path: p, Mkdirs: true}, []byte("pwn"), nil); err == nil {
			t.Errorf("write of %s escaped", p)
		}
		if err := c.Call(ctxT(t), "fs.mkdir", wire.FSParams{Path: p + "-new/x"}, 0, nil, nil, nil); err == nil && !strings.HasPrefix(p, dir+"/") {
			t.Errorf("a folder at %s escaped", p)
		}
	}
	for _, p := range []string{dir + "/linkdir/new", dir + "/../new"} {
		if err := c.Call(ctxT(t), "fs.mkdir", wire.FSParams{Path: p}, 0, nil, nil, nil); err == nil {
			t.Errorf("a folder at %s escaped", p)
		}
	}
	if l, _ := os.ReadDir(outside); len(l) != 1 {
		t.Errorf("made something outside: %v", l)
	}
	if b, _ := os.ReadFile(outside + "/secret"); string(b) != "secret" {
		t.Fatal("outside file changed")
	}
}

func TestGrants(t *testing.T) {
	h, _, boss := setup(t)
	agent, stranger := newID(t), newID(t)
	dir := t.TempDir()
	os.MkdirAll(dir+"/sub", 0o755)
	os.WriteFile(dir+"/sub/f", []byte("f"), 0o644)
	os.WriteFile(dir+"/g", []byte("g"), 0o644)
	b := full(boss)
	b.Delegate = true
	h.authorize(b)
	sign := func(by *ident.Identity, g ident.Grant) string {
		if g.Sub == "" {
			g.Sub = agent.Pub
		}
		if g.Aud == "" {
			g.Aud = h.key
		}
		if g.Exp == 0 {
			g.Exp = time.Now().Add(time.Minute).Unix()
		}
		tok, err := ident.SignGrant(by, g)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	try := func(tok string, argv ...string) error {
		c := h.client(agent, "")
		defer c.Close()
		c.Grant = tok
		_, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: argv}, nil)
		return err
	}
	echo := wire.Caps{Ops: []string{"exec"}, Exec: [][]string{{"echo"}}}
	good := sign(boss, ident.Grant{Caps: echo})
	if err := try(good, "echo", "hi"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, try(good, "ls"), "forbidden")
	wantCode(t, try("", "echo"), "unauthorized")
	wantCode(t, try(sign(boss, ident.Grant{Caps: echo, Exp: 1}), "echo"), "unauthorized")
	wantCode(t, try(sign(boss, ident.Grant{Caps: echo, Aud: stranger.Pub}), "echo"), "unauthorized")
	wantCode(t, try(sign(boss, ident.Grant{Caps: echo, Sub: stranger.Pub}), "echo"), "unauthorized")
	wantCode(t, try(sign(stranger, ident.Grant{Caps: echo}), "echo"), "unauthorized")
	body, sig, _ := strings.Cut(good, ".")
	wantCode(t, try(body[:len(body)-4]+"AAAA."+sig, "echo"), "unauthorized")

	// A grant cannot exceed its issuer.
	b.Caps = wire.Caps{Ops: []string{"fs.read"}, Paths: []string{dir + "/sub"}}
	h.authorize(b)
	c := h.client(agent, "")
	c.Grant = sign(boss, ident.Grant{Caps: wire.Caps{Ops: []string{"*"}}})
	_, err := c.Exec(ctxT(t), NewID(), sh("true"), nil)
	wantCode(t, err, "forbidden")
	c.Grant = sign(boss, ident.Grant{Caps: wire.Caps{Ops: []string{"fs.read"}, Paths: []string{dir}}})
	if err := c.Call(ctxT(t), "fs.stat", wire.FSParams{Path: dir + "/sub/f"}, 0, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	wantCode(t, c.Call(ctxT(t), "fs.stat", wire.FSParams{Path: dir + "/g"}, 0, nil, nil, nil), "forbidden")

	// Removing the issuer kills its grants.
	h.authorize()
	wantCode(t, try(good, "echo"), "unauthorized")
}

func TestFiles(t *testing.T) {
	_, c, _ := setup(t)
	p := filepath.Join(t.TempDir(), "a/b.txt")
	var w wire.FSResult
	if err := c.WriteFile(ctxT(t), wire.FSParams{Path: p, IfMatch: "absent", Mkdirs: true, Mode: 0o750}, []byte("one two one"), &w); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o750 {
		t.Fatal(st.Mode())
	}
	wantCode(t, c.WriteFile(ctxT(t), wire.FSParams{Path: p, IfMatch: "absent"}, []byte("x"), nil), "precondition_failed")
	edit := func(q wire.FSParams) error {
		q.Path = p
		return c.Call(ctxT(t), "fs.edit", q, 0, nil, &w, nil)
	}
	wantCode(t, edit(wire.FSParams{Old: "one", New: "1"}), "ambiguous")
	wantCode(t, edit(wire.FSParams{Old: "nope", New: "1"}), "no_match")
	first := w.SHA256
	if err := edit(wire.FSParams{Old: "two", New: "2", IfMatch: first}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, edit(wire.FSParams{Old: "2", New: "3", IfMatch: first}), "precondition_failed")
	if err := edit(wire.FSParams{Old: "one", New: "1", All: true}); err != nil || w.Replaced != 2 {
		t.Fatal(w, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "1 2 1" {
		t.Fatalf("%q", b)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o750 {
		t.Fatal("edit changed the mode")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("temp files left behind: %v", ents)
	}
	big := make([]byte, 40<<20)
	rand.Read(big)
	var got bytes.Buffer
	if err := c.WriteFile(ctxT(t), wire.FSParams{Path: p}, big, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: p}, 0, nil, nil, &got); err != nil || !bytes.Equal(got.Bytes(), big) {
		t.Fatalf("round trip: %d bytes, %v", got.Len(), err)
	}
}

func TestWrongHostKey(t *testing.T) {
	h, _, id := setup(t)
	c := New(id, ident.Address{Key: newID(t).Pub, Addr: h.addr}, "")
	defer c.Close()
	t0 := time.Now()
	_, err := c.Exec(ctxT(t), NewID(), sh("true"), nil)
	if e := wantCode(t, err, "host_key_mismatch"); e.Executed != wire.ExecNo || time.Since(t0) > 2*time.Second {
		t.Fatalf("%+v after %v", e, time.Since(t0))
	}
}

func TestPTY(t *testing.T) {
	_, c, _ := setup(t)
	pr, pw := io.Pipe()
	var out bytes.Buffer
	go func() {
		time.Sleep(200 * time.Millisecond)
		pw.Write([]byte("hello\n"))
	}()
	p := sh("stty size; read x; echo got:$x; tty >/dev/null && echo istty; exit 4")
	p.PTY = &wire.PTY{Rows: 33, Cols: 101, Term: "xterm", Raw: true}
	r, err := c.Run(ctxT(t), p, Streams{Stdin: pr, Stdout: &out, Stderr: io.Discard})
	if err != nil || *r.ExitCode != 4 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, w := range []string{"33 101", "got:hello", "istty"} {
		if !strings.Contains(out.String(), w) {
			t.Fatalf("missing %q in %q", w, out.String())
		}
	}
}

// Keystrokes in replayed early data must not be typed twice.
func TestAttachIsSingleUse(t *testing.T) {
	_, c, _ := setup(t)
	p := sh("stty -echo; while read x; do echo got:$x; done")
	p.PTY, p.Stream = &wire.PTY{Rows: 24, Cols: 80}, true
	raw, _ := wire.Marshal(p)
	id := NewID()
	_, st, err := c.open(ctxT(t), "exec", id, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readEvent(st); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	job := wire.JobID(c.id.Pub, id)
	raw, _ = wire.Marshal(wire.JobParams{Job: job})
	aid := NewID()
	for i := range 2 {
		_, st, err := c.open(ctxT(t), "job.attach", aid, raw)
		if err != nil {
			t.Fatal(err)
		}
		wire.WriteFrame(st, wire.FStdin, []byte("typed\n"))
		_, err = readEvent(st)
		if i == 0 && err != nil {
			t.Fatal(err)
		} else if i == 1 {
			wantCode(t, err, "id_conflict")
		}
	}
	time.Sleep(200 * time.Millisecond)
	var out bytes.Buffer
	if err := c.Call(ctxT(t), "job.read", wire.JobParams{Job: job}, 0, nil, nil, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "got:typed"); n != 1 {
		t.Fatalf("typed %d times: %q", n, out.String())
	}
	kill(t, c, job)
}

func TestUnreachable(t *testing.T) {
	t.Parallel()
	id := newID(t)
	c := New(id, ident.Address{Key: newID(t).Pub, Addr: "127.0.0.1:1"}, "")
	c.RetryFor = time.Second
	_, err := c.Exec(ctxT(t), NewID(), sh("true"), nil)
	if e := wantCode(t, err, "unreachable"); e.Executed != wire.ExecNo {
		t.Fatalf("%+v", e)
	}
}
