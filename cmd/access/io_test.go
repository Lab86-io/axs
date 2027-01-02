package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

func posix(t *testing.T) {
	t.Helper()
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
}

func result(t *testing.T, out string) (r wire.JobResult) {
	t.Helper()
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	return r
}

// A quoted command line means the same as it does to ssh.
func TestScriptsRunInTheLoginShell(t *testing.T) {
	posix(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	a, b := newMachine(t), newMachine(t)
	a.env = []string{"SHELL=" + bash}
	host := a.letIn(b, a.serve(), "there")
	const line = `[[ a == a ]] && echo {1..3}`
	if out := b.must(host, line); out != "1 2 3\n" {
		t.Errorf("run: %q", out)
	}
	if r := result(t, b.must("exec", host, line)); r.Stdout.Data != "1 2 3\n" {
		t.Errorf("exec: %+v", r.Stdout)
	}

	for _, sh := range []string{"/usr/sbin/nologin", "/bin/false", "/no/such/shell"} {
		a := newMachine(t)
		a.env = []string{"SHELL=" + sh}
		b := newMachine(t)
		if out := b.must(a.letIn(b, a.serve(), "there"), "echo a b"); out != "a b\n" {
			t.Errorf("with %s: %q", sh, out)
		}
	}
}

func TestPipedInput(t *testing.T) {
	posix(t)
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	const script = "echo one\necho two\n"
	for _, arg := range [][]string{
		{"exec", host, "--", "sh", "-s"}, {"exec", host, "-i", "--", "sh", "-s"}, {"exec", host, "sh -s"}, {"exec", host + "," + host, "--", "sh", "-s"},
		{"run", host, "--", "sh", "-s"}, {"run", host, "-i", "--", "sh", "-s"}, {host, "sh", "-s"},
	} {
		out, errs, code := b.access(script, arg...)
		if want := strings.Count(arg[1], ",") + 1; code != 0 || errs != "" || strings.Count(strings.ReplaceAll(out, `\n`, "\n"), "one\ntwo\n") != want {
			t.Errorf("access %q: exit %d, %q %q", arg, code, out, errs)
		}
	}
	for _, no := range []string{"-n", "-i=false"} {
		if r := result(t, func() string { out, _, _ := b.access(script, "exec", host, no, "--", "cat"); return out }()); r.Stdout.Size != 0 {
			t.Errorf("%s: %+v", no, r.Stdout)
		}
	}

	folder, _ := os.Open(t.TempDir())
	defer folder.Close()
	c := b.cmd("", "exec", host, "-i", "--", "cat")
	c.Stdin = folder
	if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "standard input") {
		t.Errorf("unreadable: %v %s", err, out)
	}

	// More than fits into any buffer on the way, from a file, and in pieces.
	big := bytes.Repeat([]byte("0123456789abcde\n"), 1<<17)
	file := filepath.Join(t.TempDir(), "big")
	os.WriteFile(file, big, 0o600)
	f, _ := os.Open(file)
	defer f.Close()
	pieces, w := io.Pipe()
	go func() {
		for i := range 4 {
			time.Sleep(200 * time.Millisecond)
			w.Write(big[i*len(big)/4 : (i+1)*len(big)/4])
		}
		w.Close()
	}()
	for what, in := range map[string]io.Reader{"file": f, "pieces": pieces} {
		c := b.cmd("", "exec", host, "--", "wc", "-c")
		c.Stdin = in
		out, err := c.Output()
		if err != nil || strings.TrimSpace(result(t, string(out)).Stdout.Data) != fmt.Sprint(len(big)) {
			t.Errorf("%s: %v %s", what, err, out)
		}
	}
}

// Programs that start others sometimes leave a pipe open and never use it.
func TestIdlePipe(t *testing.T) {
	posix(t)
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	run := func(arg ...string) (out, errs string, took time.Duration) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		c := b.cmd("", arg...)
		var o, e bytes.Buffer
		c.Stdin, c.Stdout, c.Stderr = r, &o, &e
		start := time.Now()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		stuck := time.AfterFunc(20*time.Second, func() { c.Process.Kill() })
		defer stuck.Stop()
		if err := c.Wait(); err != nil && c.ProcessState.ExitCode() != 75 {
			t.Errorf("access %q: %v %s%s", arg, err, &o, &e)
		}
		return o.String(), e.String(), time.Since(start)
	}
	// What does not read it does not wait for it.
	for _, arg := range [][]string{{"exec", host, "echo hi"}, {"exec", host + "," + host, "echo hi"}, {"run", host, "echo hi"}, {host, "echo", "hi"}} {
		if out, errs, took := run(arg...); !strings.Contains(out, "hi") || errs != "" || took > 10*time.Second {
			t.Errorf("access %q: %q %q after %v", arg, out, errs, took)
		}
	}
	// access run goes on waiting, as ssh does, and says so.
	r, w, _ := os.Pipe()
	c := b.cmd("", "run", host, "--wait", "500ms", "--", "cat")
	var o, e bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = r, &o, &e
	c.Start()
	r.Close()
	time.Sleep(3 * time.Second)
	io.WriteString(w, "late")
	w.Close()
	if err := c.Wait(); err != nil || o.String() != "late" || strings.Count(e.String(), "add -n") != 1 {
		t.Errorf("run: %v %q %q", err, &o, &e)
	}
	// With access exec, what does gets an end, and the user a word about it.
	out, errs, _ := run("exec", host, "--wait", "1s", "--", "cat")
	if r := result(t, out); r.State != wire.Exited || *r.ExitCode != 0 || !strings.Contains(errs, "-i to wait longer") {
		t.Errorf("%+v %q", r, errs)
	}
	// A long job goes on, and is not taken for one whose input broke off.
	out, _, _ = run("exec", host, "--wait", "1s", "--", "sleep", "4")
	job := result(t, out)
	if job.State != wire.Running {
		t.Fatalf("%+v", job)
	}
	if job = result(t, b.must("wait", host, job.Job)); job.State != wire.Exited || job.Reason != "" {
		t.Errorf("%+v", job)
	}
}

func TestInputOfALoop(t *testing.T) {
	posix(t)
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	list := filepath.Join(t.TempDir(), "list")
	os.WriteFile(list, []byte("1\n2\n3\n"), 0o600)
	loop := func(cmd string) (string, string) {
		c := b.cmd("")
		c.Path, c.Args = "/bin/sh", []string{"sh", "-c", fmt.Sprintf(`while read n; do "%s" %s echo "$n"; done < "%s"`, os.Args[0], cmd, list)}
		c.Stdin = nil
		var o, e bytes.Buffer
		c.Stdout, c.Stderr = &o, &e
		c.Run()
		return o.String(), e.String()
	}
	for _, cmd := range []string{"run " + host + " -n --", host + " -n"} {
		if out, errs := loop(cmd); out != "1\n2\n3\n" || errs != "" {
			t.Errorf("%s: %q %q", cmd, out, errs)
		}
	}
	// Without -n, it says so and does not eat the list. At the end nothing is left to eat.
	for _, cmd := range []string{"run " + host + " --", host} {
		if out, errs := loop(cmd); out != "3\n" || strings.Count(errs, "add -n") != 2 {
			t.Errorf("%s: %q %q", cmd, out, errs)
		}
	}
}

func TestHeadAndTailCountLines(t *testing.T) {
	posix(t)
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	zeros := func(n int) string { return fmt.Sprintf("%09999d\n", n) }
	for _, x := range []struct {
		arg, head, tail string
		omitted         [2]int64
	}{
		{"--tail 2 HOST 'seq 1 5'", "", "4\n5\n", [2]int64{0, 6}},
		{"--head 2 HOST 'seq 1 5'", "1\n2\n", "", [2]int64{4, 10}},
		{"--head 1 --tail 1 HOST 'seq 1 5'", "1\n", "5\n", [2]int64{2, 8}},
		{"--head 3 --tail 3 HOST 'seq 1 5'", "1\n2\n3\n4\n5\n", "", [2]int64{}},
		{"--tail 9 HOST 'seq 1 5'", "1\n2\n3\n4\n5\n", "", [2]int64{}},
		{"--tail 2 HOST 'seq 100000 199999'", "", "199998\n199999\n", [2]int64{0, 699986}},
		{"--head 2 --tail 1 HOST 'for i in 1 2 3 4; do printf %09999d $i; echo; done'", zeros(1) + zeros(2), zeros(4), [2]int64{20000, 30000}}, // longer lines than it asks for at first
		{"--tail 1 HOST 'printf %099999d 1; echo'", "", strings.Repeat("0", 65534) + "1\n", [2]int64{0, 100000 - 65536}},                       // one line that is too long for any result
		{"--head 1 --tail 1 --clean HOST 'printf \"a\\rb\\nc\\n1%%\\r2%%\\n\"'", "b\n", "2%\n", [2]int64{4, 6}},
	} {
		arg := []string{"exec"}
		line, script, _ := strings.Cut(strings.Replace(x.arg, "HOST", host, 1), "'")
		arg = append(append(arg, strings.Fields(line)...), strings.TrimSuffix(script, "'"))
		r := result(t, b.must(arg...))
		var omitted [2]int64
		if r.Stdout.Omitted != nil {
			omitted = *r.Stdout.Omitted
		}
		if r.Stdout.Data != x.head || r.Stdout.Tail != x.tail || omitted != x.omitted {
			t.Errorf("%s: %+v, left out %v", x.arg, r.Stdout, omitted)
		}
	}
	// The ends may need very different parts of what a host gives at once.
	for _, x := range []struct {
		head, tail int
		script     string
	}{
		{300, 2, "printf '%0149d\\n' $(seq 1 900)"},
		{2, 300, "printf '%0149d\\n' $(seq 1 900)"},
		{250, 1, "printf '%0149d\\n' $(seq 1 900); printf '%019999d\\n' 1"},
		{1, 250, "printf '%019999d\\n' 1; printf '%0149d\\n' $(seq 1 900)"},
	} {
		r := result(t, b.must("exec", host, "--head", fmt.Sprint(x.head), "--tail", fmt.Sprint(x.tail), x.script+"; echo one >&2; echo two >&2"))
		if h, z := strings.Count(r.Stdout.Data, "\n"), strings.Count(r.Stdout.Tail, "\n"); h != x.head || z != x.tail || r.Stderr.Data != "one\ntwo\n" {
			t.Errorf("--head %d --tail %d of %s: %d and %d lines, and %+v", x.head, x.tail, x.script, h, z, r.Stderr)
		}
	}
	// One stream must not take the room that the other one needs, nor one end
	// that of the other if both turn out to fit.
	for _, x := range []struct {
		head, tail   int
		script       string
		first, lines int // length of the first line, and lines at the end
	}{
		{1, 300, "printf '%029999d\\n' 1; yes m | head -50000; yes x | head -300; printf '%039999d\\n' 1 >&2", 30000, 300},
		{1, 1, "printf '%049999d\\n' 1; yes m | head -50000; printf '%09999d\\n' 1", 50000, 1},
		{1, 1, "printf '%09999d\\n' 1; yes m | head -50000; printf '%049999d\\n' 1", 10000, 1},
	} {
		r := result(t, b.must("exec", host, "--head", fmt.Sprint(x.head), "--tail", fmt.Sprint(x.tail), x.script))
		if len(r.Stdout.Data) != x.first || strings.Count(r.Stdout.Tail, "\n") != x.lines || r.Note != "" {
			t.Errorf("%s: %d bytes, then %d lines, note %q", x.script, len(r.Stdout.Data), strings.Count(r.Stdout.Tail, "\n"), r.Note)
		}
		if strings.Contains(x.script, ">&2") && (r.Stderr.Size != 40000 || len(r.Stderr.Data) != 40000) {
			t.Errorf("stderr: %d of %d bytes", len(r.Stderr.Data), r.Stderr.Size)
		}
	}
	// Unlike "| tail", showing less hides no failure.
	for _, x := range []struct{ flag, want string }{{"--tail", "9\n"}, {"--head", "1\n"}} {
		for to, hosts := range map[string]string{"one": host, "two": host + "," + host} {
			out, _, code := b.access("", "exec", hosts, x.flag, "1", "seq 1 9; seq 1 9 >&2; exit 7")
			if n := strings.Count(out, "\n"); code != 7 || n != strings.Count(hosts, ",")+1 {
				t.Errorf("%s, %s: access ended with %d and %d results", x.flag, to, code, n)
			}
			for l := range strings.Lines(out) {
				r := result(t, l)
				if to == "two" {
					var one struct{ Result wire.JobResult }
					json.Unmarshal([]byte(l), &one)
					r = one.Result
				}
				if r.ExitCode == nil || *r.ExitCode != 7 || r.Stdout.Data+r.Stdout.Tail != x.want || r.Stderr.Data+r.Stderr.Tail != x.want || r.Stderr.Omitted == nil {
					t.Errorf("%s, %s: %s", x.flag, to, l)
				}
			}
		}
	}
	job := result(t, b.must("exec", host, "seq 1 5")).Job
	if r := result(t, b.must("wait", host, job, "--tail", "1")); r.Stdout.Tail != "5\n" {
		t.Errorf("wait: %+v", r.Stdout)
	}
	for _, arg := range [][]string{{"exec", host, "--tail", "-2", "true"}, {"run", host, "--tail", "2", "true"}} {
		if out, errs, code := b.access("", arg...); code == 0 || !strings.Contains(errs, "--tail") {
			t.Errorf("access %q: exit %d, %q %q", arg, code, out, errs)
		}
	}

	call := func(tool string, arg obj) string {
		q, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": tool, "arguments": arg}})
		out, _, _ := b.access(string(q)+"\n", "mcp")
		return out
	}
	if out := call("access_exec", obj{"host": host, "script": "seq 1 5", "tail": 2}); !strings.Contains(out, `4\\n5\\n`) || strings.Contains(out, `3\\n`) {
		t.Errorf("mcp: %s", out)
	}
	if out := call("access_job", obj{"host": host, "action": "wait", "job": job, "head": 1}); !strings.Contains(out, `1\\n`) || strings.Contains(out, `2\\n`) {
		t.Errorf("mcp wait: %s", out)
	}
}

// Fewer lines than asked for must not pass for all there are.
func TestMissingLinesAreMentioned(t *testing.T) {
	id, err := ident.LoadOrCreate(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(id, ident.Address{Key: id.Pub, Addr: "127.0.0.1:1"}, "")
	defer c.Close()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for want, text := range map[bool]string{true: strings.Repeat("x", 9999) + "\n2\n3\n", false: "1\n2\n" + strings.Repeat("x", 9999)} {
		r := &wire.JobResult{Stdout: wire.MakeOutput(int64(len(text)), []byte(text[:4096]), nil)}
		if (excerpt{head: 2}).cut(gone, c, r, false); (r.Note != "") != want || r.Stdout.Omitted == nil {
			t.Errorf("note %q, left out %v", r.Note, r.Stdout.Omitted)
		}
	}
}
