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
	host := a.pair(b, a.serve())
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

	// Another user gets nothing done, whether or not axs knows who is there.
	refused := func() {
		t.Helper()
		for _, arg := range [][]string{
			{"exec", "root-or-so@" + host, "--", "touch", to},
			{"root-or-so@" + host, "touch", to},
			{"cp", from, "root-or-so@" + host + ":" + to},
			{"exec", host + ",root-or-so@" + host, "--", "true"},
		} {
			out, errs, code := b.axs("", arg...)
			if said := out + errs; code == 0 || !strings.Contains(said, "wrong_user") && !strings.Contains(said, "as root-or-so") || !strings.Contains(said, "runs as "+me) {
				t.Errorf("axs %q: exit %d, %s%s", arg, code, out, errs)
			}
		}
		if r := b.mcp(obj{"host": "root-or-so@" + host, "argv": []string{"touch", to}}).one(); r.Error == nil || r.Error.Code != "wrong_user" || r.Error.Executed != "no" {
			t.Errorf("mcp: %+v", r)
		}
		if _, err := os.Stat(to); err == nil {
			t.Error("it was done anyway")
		}
	}
	refused()
	same := me + "@" + host
	if r := result(t, b.must("exec", same, "--", "hostname")); *r.ExitCode != 0 {
		t.Errorf("%+v", r)
	}
	if m := b.hosts(); m[host].User != me || len(m) != 1 {
		t.Errorf("not remembered: %+v", m)
	}
	refused()
	b.must(same, "hostname")
	b.must("cp", from, same+":"+to)
	if got, _ := os.ReadFile(to); string(got) != "x" {
		t.Errorf("copied %q", got)
	}
	if r := b.mcp(obj{"host": same, "argv": []string{"hostname"}}).one(); r.Error != nil || *r.Result.ExitCode != 0 {
		t.Errorf("mcp: %+v", r)
	}

	// A name that nobody saved keeps its user in the advice.
	if _, errs, code := b.axs("", "exec", "me@no-such-machine.invalid", "--", "true"); code == 0 || !strings.Contains(errs, "axs up me@no-such-machine.invalid") {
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

// Commands on several machines look them up, and save them, at the same time.
func TestSavingMachinesAtOnce(t *testing.T) {
	t.Setenv("AXS_HOME", t.TempDir())
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			name := strings.Repeat("x", i+1)
			if err := saveHost(name, hostEntry{Addr: name}); err != nil {
				t.Error(err)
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

// So do commands that run side by side, as agents start them.
func TestSavingMachinesFromManyCommands(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	at := "axs://" + strings.TrimPrefix(strings.TrimSpace(m.must("id")), "ed25519:") + "@127.0.0.1:1"
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			if _, errs, code := m.axs("", "host", "add", strings.Repeat("x", i+1), at); code != 0 {
				t.Error(errs)
			}
		})
	}
	wg.Wait()
	b, err := os.ReadFile(filepath.Join(m.home, "hosts.json"))
	var all map[string]hostEntry
	if err != nil || json.Unmarshal(b, &all) != nil || len(all) != 24 {
		t.Fatalf("%d of 24 machines are left, %v", len(all), err)
	}
}
