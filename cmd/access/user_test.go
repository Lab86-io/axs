package main

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestUserAtSavedMachine(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	me := u.Username[strings.LastIndexByte(u.Username, '\\')+1:]
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	if err := os.WriteFile(from, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Another user gets nothing done, whether or not access knows who is there.
	mcp := b.bridge()
	refused := func(args ...[]string) {
		t.Helper()
		for _, arg := range args {
			out, errs, code := b.access("", arg...)
			if said := out + errs; code == 0 || !strings.Contains(said, "wrong_user") && !strings.Contains(said, "as root-or-so") || !strings.Contains(said, "runs as "+me) {
				t.Errorf("access %q: exit %d, %s%s", arg, code, out, errs)
			}
		}
		if r := mcp.exec(obj{"host": "root-or-so@" + host, "argv": []string{"touch", to}}).one(); r.Error == nil || r.Error.Code != "wrong_user" || r.Error.Executed != "no" {
			t.Errorf("mcp: %+v", r)
		}
		if _, err := os.Stat(to); err == nil {
			t.Error("it was done anyway")
		}
	}
	refused([]string{"exec", "root-or-so@" + host, "--", "touch", to}, []string{"cp", from, "root-or-so@" + host + ":" + to})
	same := me + "@" + host
	if r := result(t, b.must("exec", same, "--", "hostname")); *r.ExitCode != 0 {
		t.Errorf("%+v", r)
	}
	if m := b.hosts(); m[host].User != me || len(m) != 1 {
		t.Errorf("not remembered: %+v", m)
	}
	refused([]string{"root-or-so@" + host, "touch", to}, []string{"exec", host + ",root-or-so@" + host, "--", "true"})
	b.must(same, "hostname")
	b.must("cp", from, same+":"+to)
	if got, _ := os.ReadFile(to); string(got) != "x" {
		t.Errorf("copied %q", got)
	}
	if r := mcp.exec(obj{"host": same, "argv": []string{"hostname"}}).one(); r.Error != nil || *r.Result.ExitCode != 0 {
		t.Errorf("mcp: %+v", r)
	}

	// A name that nobody saved keeps its user in the advice.
	if _, errs, code := b.access("", "exec", "me@no-such-machine.invalid", "--", "true"); code == 0 || !strings.Contains(errs, "access up me@no-such-machine.invalid") {
		t.Errorf("unknown: %d %s", code, errs)
	}
	for name, want := range map[string][2]string{"a@b": {"a", "b"}, "a@b@c": {"a@b", "c"}, "b": {"", "b"}, "@b": {"", "@b"}} {
		if u, h := splitUser(name); u != want[0] || h != want[1] {
			t.Errorf("%s: %q %q", name, u, h)
		}
	}
}

// hosts reads what this machine has saved.
func (m machineAt) hosts() map[string]hostEntry {
	m.t.Helper()
	b, err := os.ReadFile(filepath.Join(m.home, "hosts.json"))
	if err != nil {
		m.t.Fatal(err)
	}
	h := map[string]hostEntry{}
	if err := json.Unmarshal(b, &h); err != nil {
		m.t.Fatal(err)
	}
	return h
}

// A command on several machines saves them at the same time, and so do commands
// that run side by side. Each of these opens the lock for itself, as a command
// of its own would.
func TestSavingMachinesAtOnce(t *testing.T) {
	t.Setenv("ACCESS_HOME", t.TempDir())
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			name := strings.Repeat("x", i+1)
			if err := saveHost(name, hostEntry{Addr: name}); err != nil {
				t.Error(err)
			}
			// Others read the list meanwhile, and find what was saved.
			if m, err := loadHosts(); err != nil || m[name].Addr != name {
				t.Errorf("%s: %+v, %v", name, m[name], err)
			}
		})
	}
	wg.Wait()
	m, err := loadHosts()
	if err != nil || len(m) != 40 {
		t.Fatalf("%d of 40 machines are left, %v", len(m), err)
	}
	if left, _ := filepath.Glob(filepath.Join(home(), "*.tmp*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}
