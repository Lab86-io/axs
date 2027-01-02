//go:build !windows

package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// withSSH gives a machine an ssh that reaches host and nothing else.
func withSSH(t *testing.T, m, host machineAt) machineAt {
	dir := t.TempDir()
	script := `#!/bin/sh
echo "$*" >> "` + dir + `/log"
run() { env ACCESS_TEST_MAIN=1 ACCESS_RELAY=off ACCESS_HOME="` + host.home + `" "` + os.Args[0] + `" "$@"; }
case "$*" in
-G*box) printf 'hostname 127.0.0.1\nport 22\nproxyjump gate\n' ;;
-G*) printf 'hostname nowhere.invalid\nport 22\n' ;;
*uname*) printf 'Linux\nx86_64\n'; run version ;;
*authorize*) run authorize "$(cat "` + dir + `/key")" --name guest >&2; run address ;;
*pipe*) run pipe ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte(strings.TrimSpace(m.must("id"))), 0o600); err != nil {
		t.Fatal(err)
	}
	m.env = append(m.env, "PATH="+dir+":"+os.Getenv("PATH"))
	return m
}

// typed runs a command on a terminal where someone answers every question.
func (m machineAt) typed(answer string, arg ...string) (string, int) {
	m.t.Helper()
	c := m.cmd("", arg...)
	c.Stdin = nil
	f, err := pty.Start(c)
	if err != nil {
		m.t.Fatal(err)
	}
	defer f.Close()
	defer time.AfterFunc(60*time.Second, func() { c.Process.Kill() }).Stop()
	var all bytes.Buffer
	asked := 0
	b := make([]byte, 4096)
	for {
		n, err := f.Read(b)
		all.Write(b[:n])
		for n := bytes.Count(all.Bytes(), []byte("[Y/n]")); asked < n; asked++ {
			io.WriteString(f, answer+"\n")
		}
		if err != nil {
			break
		}
	}
	c.Wait()
	return strings.ReplaceAll(all.String(), "\r", ""), c.ProcessState.ExitCode()
}

func TestFirstUseSetsUp(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip(err)
	}
	host := newMachine(t)
	host.serve()
	m := withSSH(t, newMachine(t), host)

	// A program gets the error, with what to do about it.
	if out, errs, code := m.access("", "user@box", "echo hi"); code != 255 || !strings.Contains(errs, "access up user@box") || out != "" {
		t.Errorf("without a terminal: %d %q %s", code, out, errs)
	}
	if out, code := m.typed("n", "user@box", "echo hi"); code != 255 || !strings.Contains(out, "There is no access on user@box yet") || strings.Contains(out, "Looking at") {
		t.Errorf("declined: %d %s", code, out)
	}
	if out, code := m.typed("y", "nosuch", "echo hi"); code != 255 || strings.Contains(out, "[Y/n]") {
		t.Errorf("a machine that ssh cannot reach: %d %s", code, out)
	}
	if out, code := m.typed("y", "-oProxyCommand=box", "echo hi"); code != 255 || strings.Contains(out, "[Y/n]") {
		t.Errorf("an ssh option as a name: %d %s", code, out)
	}
	if out, code := m.typed("", "user@box", "echo it works"); code != 0 || !strings.HasSuffix(out, "it works\n") {
		t.Errorf("agreed: %d %s", code, out)
	}
	// It is known from now on, by both names.
	for _, name := range []string{"box", "user@box"} {
		if out := m.must(name, "echo again"); out != "again\n" {
			t.Errorf("%s: %q", name, out)
		}
	}
}

func TestSetupOffersTheGuide(t *testing.T) {
	t.Parallel()
	host := newMachine(t)
	host.serve()
	up := func(m machineAt, answer string) string {
		t.Helper()
		out, code := m.typed(answer, "up", "--via-ssh", "user@box")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
		return out
	}
	const question = "Show Claude Code and Codex on this machine how to use access?"

	m, dir := withHome(withSSH(t, newMachine(t), host), ".claude", ".codex")
	if _, errs, code := m.access("", "up", "--via-ssh", "user@box"); code != 0 || !strings.Contains(errs, "access skill --install") || guidesIn(t, dir) != "" {
		t.Errorf("without a terminal: %d %s", code, errs)
	}
	if out := up(m, "n"); !strings.Contains(out, question) || guidesIn(t, dir) != "" {
		t.Errorf("declined: %s, %s", out, guidesIn(t, dir))
	}
	if out := up(m, "y"); strings.Contains(out, question) || guidesIn(t, dir) != "" {
		t.Errorf("asked again: %s", out)
	}

	m, dir = withHome(withSSH(t, newMachine(t), host), ".claude", ".codex")
	if out := up(m, ""); !strings.Contains(out, question) || strings.Count(guidesIn(t, dir), "access/SKILL.md") != 2 {
		t.Errorf("agreed: %s, %s", out, guidesIn(t, dir))
	}
	if out := up(m, "y"); strings.Contains(out, "SKILL.md") || strings.Contains(out, "[Y/n]") {
		t.Errorf("it is there already: %s", out)
	}

	// Later it brings its own guides up to date, and leaves an edited one alone.
	older, mine := filepath.Join(dir, ".claude/skills/access/SKILL.md"), filepath.Join(dir, ".agents/skills/access/SKILL.md")
	if err := saveFile(filepath.Join(m.home, "skill.json"), taught{Wrote: map[string]string{older: sum([]byte("older")), mine: sum([]byte("older"))}}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(older, []byte("older"), 0o644)
	os.WriteFile(mine, []byte("mine"), 0o644)
	out := up(m, "n")
	a, _ := os.ReadFile(older)
	b, _ := os.ReadFile(mine)
	if strings.Contains(out, "[Y/n]") || string(a) != skill || string(b) != "mine" {
		t.Errorf("up to date: %s, now %.20q and %.20q", out, a, b)
	}

	m, _ = withHome(withSSH(t, newMachine(t), host))
	if out := up(m, "y"); strings.Contains(out, "[Y/n]") || strings.Contains(out, "skill") {
		t.Errorf("without agents: %s", out)
	}
}
