package client

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

// These tests run unchanged on Linux, macOS and Windows. The test binary plays
// the remote program, so they need no shell.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "@helper" {
		helper(os.Args[2], os.Args[3:])
		return
	}
	os.Exit(m.Run())
}

func helper(what string, a []string) {
	switch what {
	case "args":
		b, _ := json.Marshal(a)
		os.Stdout.Write(b)
	case "exit":
		fmt.Print("out")
		fmt.Fprint(os.Stderr, "err")
		n, _ := strconv.Atoi(a[0])
		os.Exit(n)
	case "count":
		n, _ := io.Copy(io.Discard, os.Stdin)
		fmt.Print(n)
	case "append":
		f, _ := os.OpenFile(a[0], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		f.WriteString("x\n")
		f.Close()
	case "beat": // writes to a file until killed
		for {
			helper("append", a)
			time.Sleep(20 * time.Millisecond)
		}
	case "parent": // starts a child that beats, then waits
		c := exec.Command(os.Args[0], "@helper", "beat", a[0])
		c.Start()
		c.Wait()
	case "env":
		fmt.Print(os.Getenv(a[0]))
	case "tty":
		fmt.Print("name? ")
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			fmt.Printf("hello <%s>\r\nname? ", strings.TrimSpace(s.Text()))
			if strings.TrimSpace(s.Text()) == "bye" {
				os.Exit(3)
			}
		}
	}
}

func self(a ...string) wire.ExecParams {
	exe, _ := os.Executable()
	return wire.ExecParams{Argv: append([]string{exe, "@helper"}, a...)}
}

func TestPortableExec(t *testing.T) {
	_, c, _ := setup(t)
	want := []string{"a b", `c:\dir\`, `q"uo"te`, `\"`, "", "%PATH%", "$HOME", "ünï", "a&b|c", "^x", `end\\`}
	var got []string
	r := mustExec(t, c, self(append([]string{"args"}, want...)...))
	if err := json.Unmarshal([]byte(r.Stdout.Data), &got); err != nil || strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("%q %v", r.Stdout.Data, err)
	}
	r = mustExec(t, c, self("exit", "7"))
	if *r.ExitCode != 7 || r.Stdout.Data != "out" || r.Stderr.Data != "err" {
		t.Fatalf("%+v", r)
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 100_000)
	r, err := c.Exec(ctxT(t), NewID(), self("count"), func() io.Reader { return bytes.NewReader(big) })
	if err != nil || r.Stdout.Data != fmt.Sprint(len(big)) {
		t.Fatalf("%+v %v", r, err)
	}
	if r = mustExec(t, c, self("count")); r.Stdout.Data != "0" { // no stdin reads as empty
		t.Fatalf("%+v", r)
	}
	p := self("env", "ACCESS_TEST")
	p.Env = map[string]string{"ACCESS_TEST": "höwdy"}
	if r = mustExec(t, c, p); r.Stdout.Data != "höwdy" {
		t.Fatalf("%+v", r)
	}
	_, err = c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{"no-such-program-here"}}, nil)
	wantCode(t, err, "not_found")
}

func TestPortableAtMostOnce(t *testing.T) {
	h, c, id := setup(t)
	f := filepath.Join(t.TempDir(), "n")
	rid := NewID()
	for i := range 4 {
		if i == 2 {
			drop(c)
		}
		if i == 3 { // even across a server restart
			h.stop()
			h.start()
			c = h.client(id, "")
		}
		if r, err := c.Exec(ctxT(t), rid, self("append", f), nil); err != nil || *r.ExitCode != 0 || r.Replayed != (i > 0) {
			t.Fatalf("%d: %+v %v", i, r, err)
		}
	}
	if n := lines(t, f); n != 1 {
		t.Fatalf("ran %d times", n)
	}
}

// Stopping a job must stop what it started, too.
func TestPortableTreeKill(t *testing.T) {
	_, c, _ := setup(t)
	f := filepath.Join(t.TempDir(), "beat")
	p := self("parent", f)
	p.WaitMs = 1
	r := mustExec(t, c, p)
	for t0 := time.Now(); lines(t, f) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Since(t0) > 20*time.Second {
			t.Fatal("the grandchild never started")
		}
	}
	jp := wire.JobParams{Job: r.Job, Signal: "KILL", View: wire.View{WaitMs: 10000}}
	if err := c.Call(ctxT(t), "job.signal", jp, 0, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctxT(t), "job.wait", jp, 0, nil, r, nil); err != nil || r.Reason != "killed" && r.State != wire.Signaled {
		t.Fatalf("%+v %v", r, err)
	}
	time.Sleep(200 * time.Millisecond)
	n := lines(t, f)
	time.Sleep(400 * time.Millisecond)
	if m := lines(t, f); n == 0 || m != n {
		t.Fatalf("grandchild still running: %d then %d", n, m)
	}
}

func TestPortableTimeout(t *testing.T) {
	_, c, _ := setup(t)
	p := self("beat", filepath.Join(t.TempDir(), "beat"))
	p.TimeoutMs = 300
	if r := mustExec(t, c, p); r.Reason != "timeout" || r.State != wire.Signaled {
		t.Fatalf("%+v", r)
	}
}

func TestPortableFiles(t *testing.T) {
	h, c, id := setup(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f.bin")
	data := make([]byte, 3<<20)
	rand.Read(data)
	var w wire.FSResult
	if err := c.WriteFile(ctxT(t), wire.FSParams{Path: p, IfMatch: "absent", Mkdirs: true}, data, &w); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: filepath.ToSlash(p)}, 0, nil, nil, &got); err != nil || !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("%d bytes %v", got.Len(), err)
	}
	if err := c.WriteFile(ctxT(t), wire.FSParams{Path: p}, []byte("one two"), nil); err != nil { // replaces
		t.Fatal(err)
	}
	if err := c.Call(ctxT(t), "fs.edit", wire.FSParams{Path: p, Old: "two", New: "2"}, 0, nil, &w, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "one 2" {
		t.Fatalf("%q", b)
	}
	var l wire.FSResult
	if err := c.Call(ctxT(t), "fs.list", wire.FSParams{Path: filepath.Dir(p)}, 0, nil, &l, nil); err != nil || len(l.Entries) != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("s"), 0o600)
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"fs.read"}, Paths: []string{dir}}})
	got.Reset()
	if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: p}, 0, nil, nil, &got); err != nil || got.String() != "one 2" {
		t.Fatalf("%q %v", got.String(), err)
	}
	for _, x := range []string{secret, dir + "/../" + filepath.Base(filepath.Dir(secret)) + "/secret", dir + "x"} {
		if err := c.Call(ctxT(t), "fs.read", wire.FSParams{Path: x}, 0, nil, nil, &got); err == nil {
			t.Errorf("%s escaped", x)
		}
	}
}

func TestPortableTerminal(t *testing.T) {
	_, c, _ := setup(t)
	p := self("tty")
	p.PTY = &wire.PTY{Rows: 24, Cols: 80}
	l := goLive(t, c, &p)
	waitFor(t, l, 15*time.Second, "name?")
	l.Input([]byte("ann\r"))
	waitFor(t, l, 10*time.Second, "hello <ann>")
	drop(c)
	l.Input([]byte("bob\r")) // typed while disconnected
	waitFor(t, l, 10*time.Second, "hello <bob>")
	l.Input([]byte("bye\r"))
	select {
	case <-l.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("did not end")
	}
	if r, err := l.Result(); err != nil || r.ExitCode == nil || *r.ExitCode != 3 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestPortableTunnel(t *testing.T) {
	_, c, _ := setup(t)
	addr := echoServer(t)
	mine, theirs := localPair(t)
	done := make(chan error, 1)
	go func() { done <- c.Tunnel(ctxT(t), "", addr, theirs) }()
	data := make([]byte, 2<<20)
	rand.Read(data)
	go func() {
		mine.Write(data[:1<<20])
		drop(c)
		mine.Write(data[1<<20:])
		mine.CloseWrite()
	}()
	if got, err := io.ReadAll(mine); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("%d bytes %v", len(got), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var ports []wire.Port
	if err := c.Call(ctxT(t), "tcp.ports", struct{}{}, 0, nil, &ports, nil); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(addr)
	for _, p := range ports {
		if fmt.Sprint(p.Port) == port {
			return
		}
	}
	t.Fatalf("%s not in %+v", port, ports)
}

// Input that breaks off must not look complete.
func TestPortableTruncatedStdin(t *testing.T) {
	_, c, _ := setup(t)
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		pw.Write([]byte("half of the data"))
		time.Sleep(400 * time.Millisecond)
		drop(c)
	}()
	var out bytes.Buffer
	r, err := c.Run(ctxT(t), self("count"), Streams{Stdin: pr, Stdout: &out, Stderr: io.Discard})
	if err != nil || r.Reason != "stdin_aborted" || out.Len() != 0 {
		t.Fatalf("%+v %v %q", r, err, out.String())
	}
}

// The programs of Git for Windows look closely at the handles they are given.
func TestWindowsUnixTools(t *testing.T) {
	bin := filepath.Join(os.Getenv("ProgramFiles"), "Git", "usr", "bin")
	if _, err := os.Stat(filepath.Join(bin, "cat.exe")); runtime.GOOS != "windows" || err != nil {
		t.Skip("needs Git for Windows")
	}
	_, c, _ := setup(t)
	in := bytes.Repeat([]byte("0123456789abcde\n"), 20_000)
	r, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{filepath.Join(bin, "cat.exe")}, View: wire.View{WaitMs: 20_000}},
		func() io.Reader { return bytes.NewReader(in) })
	if err != nil || r.ExitCode == nil || *r.ExitCode != 0 || r.Stdout.Size != int64(len(in)) {
		t.Errorf("%+v %+v %+v %v", r, r.Stdout, r.Stderr, err)
	}
	r = mustExec(t, c, wire.ExecParams{Argv: []string{filepath.Join(bin, "bash.exe"), "-c", "echo one; echo two >&2; (echo three); /usr/bin/echo four"}})
	if *r.ExitCode != 0 || r.Stdout.Data != "one\nthree\nfour\n" || r.Stderr.Data != "two\n" {
		t.Errorf("%+v %+v %+v", r, r.Stdout, r.Stderr)
	}
}

func TestWindowsBatchArguments(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	_, c, _ := setup(t)
	bat := filepath.Join(t.TempDir(), "x.bat")
	os.WriteFile(bat, []byte("@echo got %1\r\n"), 0o600)
	if r := mustExec(t, c, wire.ExecParams{Argv: []string{bat, "fine"}}); strings.TrimSpace(r.Stdout.Data) != "got fine" {
		t.Fatalf("%+v", r.Stdout)
	}
	_, err := c.Exec(ctxT(t), NewID(), wire.ExecParams{Argv: []string{bat, `"&calc.exe`}}, nil)
	wantCode(t, err, "unsafe_argument")
}
