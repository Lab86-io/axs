package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

// The tests run the real program: this test binary turns into it when asked.
func TestMain(m *testing.M) {
	if os.Getenv("ACCESS_TEST_MAIN") != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// machineAt is one machine with a state folder of its own.
type machineAt struct {
	t    *testing.T
	home string
	env  []string
}

func newMachine(t *testing.T) machineAt {
	return machineAt{t: t, home: t.TempDir()}
}

func (m machineAt) cmd(in string, arg ...string) *exec.Cmd {
	c := exec.Command(os.Args[0], arg...)
	c.Env = append(os.Environ(), "ACCESS_TEST_MAIN=1", "ACCESS_HOME="+m.home, "ACCESS_AGENT=", "ACCESS_RELAY=off")
	c.Env = append(c.Env, m.env...)
	c.Stdin = strings.NewReader(in)
	return c
}

// access runs one command and returns its output and exit code.
func (m machineAt) access(in string, arg ...string) (out, errs string, code int) {
	m.t.Helper()
	c := m.cmd(in, arg...)
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	if err := c.Run(); c.ProcessState == nil {
		m.t.Fatal(err)
	}
	return o.String(), e.String(), c.ProcessState.ExitCode()
}

func (m machineAt) must(arg ...string) string {
	m.t.Helper()
	out, errs, code := m.access("", arg...)
	if code != 0 {
		m.t.Fatalf("access %s: exit %d\n%s%s", strings.Join(arg, " "), code, out, errs)
	}
	return out
}

// serve starts a server and returns its host and port.
func (m machineAt) serve(arg ...string) string {
	m.t.Helper()
	c := m.cmd("", append([]string{"serve", "--quiet", "--listen", "127.0.0.1:0"}, arg...)...)
	out, err := c.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	l, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		m.t.Fatal(err)
	}
	go io.Copy(io.Discard, out)
	return l[strings.LastIndex(l, "@")+1 : len(l)-1]
}

// pair lets b into m, the way two people would do it, and returns the name b
// knows m by.
func (m machineAt) pair(b machineAt, at string, limits ...string) string {
	m.t.Helper()
	code, done := m.showCode(limits...)
	b.must("pair", at, strings.ToLower(code), "--name", "there")
	done()
	return "there"
}

// letIn does what pair does, without a code. Checking one takes much of the
// processor, so this is for tests of something else.
func (m machineAt) letIn(b machineAt, at, name string) string {
	m.t.Helper()
	m.must("authorize", strings.TrimSpace(b.must("id")), "--name", "guest")
	key, _, _ := strings.Cut(m.must("address"), "@")
	b.must("host", "add", name, key+"@"+at)
	return name
}

// showCode runs access pair. done checks that the code was used.
func (m machineAt) showCode(arg ...string) (code string, done func()) {
	m.t.Helper()
	code, done, _ = m.showCodeIn(arg...)
	return code, done
}

func (m machineAt) showCodeIn(arg ...string) (code string, done func(), p *os.Process) {
	m.t.Helper()
	show := m.cmd("", append([]string{"pair", "--name", "guest"}, arg...)...)
	show.Stderr = os.Stderr
	out, err := show.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := show.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { show.Process.Kill() })
	r := bufio.NewReader(out)
	for code == "" {
		l, err := r.ReadString('\n')
		if err != nil {
			m.t.Fatal("access pair showed no code: ", err)
		}
		code = regexp.MustCompile(`[2-9A-Z]{4}-[2-9A-Z]{4}(-[2-9A-Z]{4})?`).FindString(l)
	}
	return code, func() {
		m.t.Helper()
		rest, _ := io.ReadAll(r)
		if err := show.Wait(); err != nil || !strings.Contains(string(rest), "guest can now connect") {
			m.t.Fatalf("%v: %s", err, rest)
		}
	}, show.Process
}

// The server is found even if something else has its TCP port.
func TestPairOverUDPAlone(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.pair(b, a.serve("--no-tcp"))
	b.must("info", host)
}

func TestPairThenUse(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	at := a.serve()
	host := a.pair(b, at)
	var i wire.Info
	if err := json.Unmarshal([]byte(b.must("info", host)), &i); err != nil || i.OS != runtime.GOOS {
		t.Fatalf("%v: %+v", err, i)
	}
	if out := a.must("authorize"); !strings.Contains(out, "guest") {
		t.Errorf("the server does not list its guest: %s", out)
	}
	a.must("revoke", "guest")
	if _, errs, code := b.access("", "info", host); code != 255 || !strings.Contains(errs, "unauthorized") {
		t.Errorf("a revoked guest got in: %d %s", code, errs)
	}
	// A code that nobody offered opens nothing.
	if _, errs, code := newMachine(t).access("", "pair", at, "K7QM-2XPD"); code != 255 || !strings.Contains(errs, "not_pairing") {
		t.Errorf("%d %s", code, errs)
	}
}

func TestPairWithLimits(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.pair(b, a.serve(), "--op", "fs.read", "--ttl", "1h")
	b.must("ls", host, ".")
	if _, errs, code := b.access("", host, "id"); code != 255 || !strings.Contains(errs, "forbidden") {
		t.Errorf("--op did not hold: %d %s", code, errs)
	}
}

func TestCopyCommand(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.pair(b, a.serve())
	src, dst, back := t.TempDir(), filepath.ToSlash(t.TempDir()), t.TempDir()
	put := func(p, s string) {
		p = filepath.Join(src, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("site/index.html", "hello")
	put("site/css/a.css", "body{}")
	put("one.txt", "1")
	put("two.txt", "2")
	has := func(p, want string) {
		t.Helper()
		if got, err := os.ReadFile(p); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
	site := filepath.Join(src, "site")
	b.must("cp", "-r", site, host+":"+dst) // into a folder that exists
	has(dst+"/site/css/a.css", "body{}")
	b.must("cp", site, host+":"+dst+"/new") // as a folder that does not
	has(dst+"/new/index.html", "hello")
	b.must("cp", site+"/", host+":"+dst+"/flat") // what is in it
	b.must("cp", site+"/", host+":"+dst+"/flat")
	has(dst+"/flat/index.html", "hello")
	if _, err := os.Stat(dst + "/flat/site"); err == nil {
		t.Error("a slash at the end copied the folder itself")
	}
	b.must("cp", filepath.Join(src, "one.txt"), filepath.Join(src, "two.txt"), host+":"+dst+"/")
	has(dst+"/two.txt", "2")

	b.must("cp", host+":"+dst+"/*.txt", back)
	has(filepath.Join(back, "one.txt"), "1")
	b.must("cp", host+":"+dst+"/one.txt", filepath.Join(back, "uno"))
	has(filepath.Join(back, "uno"), "1")
	b.must("cp", host+":"+dst+"/site", back)
	has(filepath.Join(back, "site", "css", "a.css"), "body{}")
	if _, errs, code := b.access("", "cp", host+":"+dst+"/site", back); code != 0 || !strings.Contains(errs, "had not changed") {
		t.Errorf("the second copy: %d %s", code, errs)
	}

	for _, bad := range [][]string{
		{"cp", "one"}, {"cp", site, back}, {"cp", host + ":a", host + ":b"},
		{"cp", host + ":" + dst + "/no*pe", back}, {"cp", host + ":" + dst + "/absent", back}, {"cp", filepath.Join(src, "absent"), host + ":" + dst},
	} {
		if _, errs, code := b.access("", bad...); code == 0 || errs == "" {
			t.Errorf("access %q: exit %d, %q", bad, code, errs)
		}
	}
}

// fakeAgent puts a program in a new folder that prints what it was given.
func fakeAgent(t *testing.T, name string) string {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s' \"$(basename \"$0\")\"\nfor a; do printf '|%s' \"$a\"; done\nif [ ! -t 0 ]; then printf '<%s>' \"$(cat)\"; fi\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAskCommand(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for an agent is a shell script")
	}
	tools := func(dir string) []string { // nothing else is on the PATH, such as a real agent
		home, path := t.TempDir(), "PATH="+dir+":/usr/bin:/bin"
		os.WriteFile(filepath.Join(home, ".profile"), []byte(path+"\n"), 0o644) // the server asks a login shell
		return []string{path, "SHELL=/bin/sh", "HOME=" + home}
	}
	a, b := newMachine(t), newMachine(t)
	a.env, b.env = tools(fakeAgent(t, "codex")), tools(fakeAgent(t, "claude"))
	if _, err := exec.LookPath("codex"); err == nil {
		if p, _ := exec.LookPath("codex"); strings.HasPrefix(p, "/usr/bin") || strings.HasPrefix(p, "/bin") {
			t.Skip("a real agent is installed for everyone")
		}
	}
	host := a.pair(b, a.serve())
	for _, x := range []struct {
		in   string
		arg  []string
		want string
	}{
		{"", []string{"ask", host, "fix the build", "-p"}, "codex|exec|fix the build<>"},
		{"", []string{host, "-p", "fix", "the", "build"}, "codex|exec|fix the build<>"},
		{"", []string{"ask", host, "hi", "-p", "--with", "codex", "--", "--model", "x"}, "codex|exec|hi|--model|x<>"},
		{"the log", []string{"ask", host, "-p", "why?"}, "codex|exec|why?<the log>"},
		{"why?\n", []string{"ask", host}, "codex|exec|why?<>"},
	} {
		out, errs, code := b.access(x.in, x.arg...)
		if code != 0 || out != x.want {
			t.Errorf("access %q: exit %d, %q, want %q\n%s", x.arg, code, out, x.want, errs)
		}
	}
	// An agent that is only here works on the host from here.
	out, errs, code := b.access("", "ask", host, "-p", "--with", "claude", "hi")
	if code != 0 || !strings.HasPrefix(out, "claude|-p|This task is about the remote machine \"there\"") || !strings.Contains(errs, "runs here") {
		t.Errorf("exit %d, %q %q", code, out, errs)
	}
	if out, _, _ := b.access("", "ask", host, "--here", "-p", "hi"); !strings.HasPrefix(out, "claude|-p|") {
		t.Errorf("--here: %q", out)
	}
	if _, errs, code := b.access("", "ask", host, "-p", "--with", "gemini", "hi"); code != 255 || !strings.Contains(errs, "no coding agent found") {
		t.Errorf("exit %d, %q", code, errs)
	}
	if out, _, code := b.access("", "ask", host+","+host, "-p", "hi"); code != 0 || strings.Count(out, "== there\ncodex|exec|hi") != 2 {
		t.Errorf("two machines: %d %q", code, out)
	}
	for _, bad := range [][]string{{"ask"}, {"ask", host}, {"ask", host, "hi", "--with", "nobody"}} {
		if _, errs, code := b.access("", bad...); code != 255 || !strings.Contains(errs, "access ask HOST") {
			t.Errorf("access %q: exit %d, %q", bad, code, errs)
		}
	}
}

func TestQuotedCommandLine(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	a, b := newMachine(t), newMachine(t)
	host := a.pair(b, a.serve())
	for _, arg := range [][]string{
		{host, "echo a b | tr a-z A-Z"}, {host, "echo", "A B"}, {host, "--", "echo", "A B"},
		{"run", host, "echo a b | tr a-z A-Z"}, {"run", host, "-c", "echo A B"},
	} {
		if out := b.must(arg...); out != "A B\n" {
			t.Errorf("access %q: %q", arg, out)
		}
	}
	if out, _, _ := b.access("from here", host, "cat"); out != "from here" {
		t.Errorf("stdin: %q", out)
	}
	if _, _, code := b.access("", host, "exit 7"); code != 7 {
		t.Errorf("exit code %d", code)
	}
}

func TestParsePlace(t *testing.T) {
	for in, want := range map[string]place{
		"a.txt":                {"", "a.txt"},
		"./a:b":                {"", "./a:b"},
		"/x/a:b":               {"", "/x/a:b"},
		":a":                   {"", ":a"},
		"box:a":                {"box", "~/a"},
		"box:":                 {"box", "~/"},
		"box:/etc/a":           {"box", "/etc/a"},
		"box:~/a":              {"box", "~/a"},
		"box:~":                {"box", "~"},
		"box:~a":               {"box", "~/~a"},
		`box:C:\a`:             {"box", `C:\a`},
		"access://K@h:7422:/a": {"access://K@h:7422", "/a"},
	} {
		if got := parsePlace(in); got != want {
			t.Errorf("%q: %+v, want %+v", in, got, want)
		}
	}
	if runtime.GOOS == "windows" && parsePlace(`C:\a`).host != "" {
		t.Error("a drive is not a machine")
	}
}

func TestAgentWords(t *testing.T) {
	for _, a := range agents {
		if a.open[0] != a.name || a.print[0] != a.name {
			t.Errorf("%+v", a)
		}
		got := a.argv(true, "-rf", []string{"--x"})
		if n := len(got); got[n-1] != "--x" || got[n-2] != " -rf" {
			t.Errorf("%q", got)
		}
	}
	if got := agents[0].argv(false, "", nil); !slices.Equal(got, []string{"claude"}) || len(agents[0].open) != 1 {
		t.Errorf("%q", got)
	}
}

// Every word main understands completes, and is explained in the usage text.
func TestCommandsAreKnown(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(strings.ReplaceAll(string(src), "\r", ""), "switch cmd {")
	body, _, _ = strings.Cut(body, "\n\tdefault:")
	hidden := []string{"--version", "-h", "--help"}
	var known []string
	for _, l := range regexp.MustCompile(`(?m)^\tcase (.*):$`).FindAllStringSubmatch(body, -1) {
		for _, w := range strings.Split(l[1], ", ") {
			known = append(known, strings.Trim(w, `"`))
		}
	}
	for _, w := range known {
		if !slices.Contains(commands, w) && !slices.Contains(hidden, w) {
			t.Errorf("%s does not complete", w)
		}
		if !slices.Contains(append(hidden, "help", "version", "address"), w) && !strings.Contains(usage, "access "+w) {
			t.Errorf("the usage text does not explain %s", w)
		}
	}
	for _, w := range commands {
		if !slices.Contains(known, w) {
			t.Errorf("%s completes, but does not exist", w)
		}
	}
}

func TestCompletionScripts(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.must("host", "add", "mybox", "access://"+strings.TrimPrefix(strings.TrimSpace(m.must("id")), "ed25519:")+"@127.0.0.1:1")
	if out := m.must("completion", "words", "1"); !strings.Contains(out, "mybox\n") || !strings.Contains(out, "find\n") {
		t.Errorf("%q", out)
	}
	if out := m.must("completion", "words", "2", "exec"); out != "mybox\n" {
		t.Errorf("%q", out)
	}
	if runtime.GOOS == "windows" {
		return
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "access"), []byte("#!/bin/sh\nexec \""+os.Args[0]+"\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for shell, line := range map[string]string{
		"bash": `eval "$(access completion bash)"; COMP_WORDS=(access exec my); COMP_CWORD=2; _access; echo "${COMPREPLY[@]}"`,
		"zsh":  `autoload -U compinit; compinit -u -D; eval "$(access completion zsh)"; (( $+functions[_access] )) && echo mybox`,
		"fish": `access completion fish | source; complete -C 'access exec my'`,
	} {
		bin, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		c := m.cmd("", "x")
		c.Path, c.Args = bin, []string{shell, "-c", line}
		if shell == "zsh" { // whose own startup files may change the PATH
			c.Args = []string{shell, "-f", "-c", line}
		}
		c.Env = append(c.Env, "PATH="+dir+":"+os.Getenv("PATH"))
		if out, err := c.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "mybox" {
			t.Errorf("%s: %v %q", shell, err, out)
		}
	}
}

// The next search shows the last one at once, and forgets what is gone.
func TestSearchIsRemembered(t *testing.T) {
	t.Setenv("ACCESS_HOME", t.TempDir())
	if len(lastSeen()) != 0 {
		t.Fatal("found something before the first search")
	}
	keep(map[string]machine{
		"a": {Name: "a", State: ready, Where: "tailscale", MS: 9},
		"b": {Name: "b", State: offline, Seen: "seen 2 days ago"},
		"c": {Name: "c", State: checking},
	})
	all := lastSeen()
	if m := all["a"]; m.State != checking || m.was != ready || m.MS != 0 {
		t.Errorf("%+v", m)
	}
	if m := all["b"]; m.State != offline || m.was != offline {
		t.Errorf("%+v", m)
	}
	if m := all["c"]; m.was != silent {
		t.Errorf("%+v", m)
	}
	note(all, machine{Name: "a", State: ready})
	note(all, machine{Name: "c"})
	keep(all)
	if len(all) != 1 || all["a"].State != ready {
		t.Errorf("%+v", all)
	}
	os.WriteFile(seenPath(), []byte("{"), 0o600)
	if len(lastSeen()) != 0 {
		t.Error("a broken file was believed")
	}
}

// A machine that refuses is settled at once, one that says nothing takes longer.
func TestRefusalIsQuick(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := l.Addr().String()
	open, stop := patient(context.Background(), at, patience)
	defer stop()
	select {
	case <-open.Done():
		t.Error("gave up on a machine that listens")
	case <-time.After(300 * time.Millisecond):
	}
	l.Close()
	if runtime.GOOS == "windows" {
		return // Windows tries a refused port again for two seconds
	}
	t0 := time.Now()
	ctx, stop := patient(context.Background(), at, patience)
	defer stop()
	<-ctx.Done()
	if d := time.Since(t0); d > time.Second || context.Cause(ctx) != errRefused {
		t.Errorf("%v after %v", context.Cause(ctx), d)
	}
}

// After a quiet time, Tailscale can take seconds to reach a machine. One that
// was ready last time gets them.
func TestSlowToAnswer(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	at := a.serve()
	a.must("authorize", strings.TrimSpace(b.must("id")))
	tl, err := net.Listen("tcp", "127.0.0.1:0") // connects and says nothing
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Close()
	near, err := net.ListenPacket("udp", tl.Addr().String())
	if err != nil {
		t.Skip("port taken")
	}
	defer near.Close()
	far, err := net.Dial("udp", at)
	if err != nil {
		t.Fatal(err)
	}
	defer far.Close()
	var awake atomic.Int64 // when packets start to get through
	var peer atomic.Value
	go func() {
		b := make([]byte, 2048)
		for {
			n, from, err := near.ReadFrom(b)
			if err != nil {
				return
			}
			if peer.Store(from); time.Now().UnixNano() > awake.Load() {
				far.Write(b[:n])
			}
		}
	}()
	go func() {
		b := make([]byte, 2048)
		for {
			n, err := far.Read(b)
			if err != nil {
				return
			}
			near.WriteTo(b[:n], peer.Load().(net.Addr))
		}
	}()
	key, _, _ := strings.Cut(strings.TrimSpace(a.must("address")), "@")
	b.must("host", "add", "sleepy", key+"@"+tl.Addr().String())
	state := func(asleep time.Duration) string {
		awake.Store(time.Now().Add(asleep).UnixNano())
		out, _, _ := b.access("", "find", "sleepy", "--json")
		var m machine
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%v: %q", err, out)
		}
		return m.State
	}
	if s := state(0); s != ready {
		t.Fatal("awake, but", s)
	}
	if s := state(2500 * time.Millisecond); s != ready {
		t.Error("slow to answer, and called", s)
	}
}

func TestTable(t *testing.T) {
	got := table([]machine{{Name: "a", State: ready, Where: "tailscale", OS: "linux", MS: 12.4}, {Name: "longer", State: found, Where: "network", Addr: "192.0.2.4:7422"}})
	want := []string{
		"a       ready  Tailscale      linux  12 ms",
		"longer  new    local network         access pair longer",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Homebrew moves the program with every version, but not the link to it.
func TestProgramOutlivesAnUpgrade(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "access")
	if runtime.GOOS == "windows" || os.Symlink(exe, link) != nil {
		t.Skip("no links here")
	}
	t.Setenv("PATH", dir)
	if p, err := program(); err != nil || p != link {
		t.Errorf("%q %v, want the link %q", p, err, link)
	}
	os.Remove(link)
	os.WriteFile(link, []byte("#!/bin/sh\n"), 0o755) // some other access
	if p, err := program(); err != nil || p == link {
		t.Errorf("%q %v", p, err)
	}
}
