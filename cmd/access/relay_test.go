package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

// startRelay runs access relay serve and returns its address.
func startRelay(t *testing.T) string {
	t.Helper()
	c := newMachine(t).cmd("", "relay", "serve", "--listen", "127.0.0.1:0")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	l, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, out)
	return strings.TrimSpace(l)
}

func (m machineAt) saved(name string) hostEntry {
	m.t.Helper()
	var all map[string]hostEntry
	b, err := os.ReadFile(filepath.Join(m.home, "hosts.json"))
	if err == nil {
		err = json.Unmarshal(b, &all)
	}
	if err != nil {
		m.t.Fatal(err)
	}
	return all[name]
}

// A machine uses no relay until its owner names one. The line that access pair then
// shows is all that the other machine needs.
func TestNoRelayUnlessNamed(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	a.env, b.env = []string{"ACCESS_RELAY="}, []string{"ACCESS_RELAY="}
	a.serve()
	if code, _ := a.showCode(); len(code) != 9 {
		t.Errorf("a code without a relay is %s", code)
	}
	if out := a.must("relay"); !strings.Contains(out, "does not use a relay") {
		t.Errorf("%s", out)
	}
	if _, errs, n := a.access("", "relay", "on"); n != 255 || !strings.Contains(errs, "say which relay") {
		t.Errorf("%d %s", n, errs)
	}
	if _, errs, n := b.access("", "host", "add", "x", "access://"+strings.Repeat("A", 43), "--relay"); n != 255 || !strings.Contains(errs, "say which one") {
		t.Errorf("%d %s", n, errs)
	}

	at := startRelay(t)
	a.must("relay", "on", at)
	code, done := a.showCode()
	if len(code) != 14 {
		t.Fatalf("the code %s only works nearby", code)
	}
	b.must("pair", code, "--name", "far", "--relay", at)
	done()
	if h := b.saved("far"); h.Relay != at {
		t.Errorf("saved as %+v", h)
	}
	if out := b.must("far", "echo reached"); strings.TrimSpace(out) != "reached" {
		t.Errorf("%q", out)
	}
}

// The machines share no network here, as far as they know: nobody is told where
// the server listens.
func TestPairFromAnywhere(t *testing.T) {
	t.Parallel()
	at := startRelay(t)
	a, b := newMachine(t), newMachine(t)
	a.env, b.env = []string{"ACCESS_RELAY=" + at}, []string{"ACCESS_RELAY=" + at}
	a.serve()

	if out := a.must("relay"); !strings.Contains(out, "does not use a relay") {
		t.Errorf("before pairing: %s", out)
	}
	if code, _ := a.showCode("--local"); len(code) != 9 {
		t.Errorf("a local code is %s", code)
	}
	if out := a.must("relay"); !strings.Contains(out, "does not use a relay") {
		t.Errorf("after pairing locally: %s", out)
	}

	code, done := a.showCode()
	if len(code) != 14 {
		t.Fatalf("the code %s only works nearby", code)
	}
	wrong := "2222-2222" + code[9:]
	if _, errs, n := b.access("", "pair", wrong); n != 255 || !strings.Contains(errs, "pair_failed") {
		t.Errorf("the wrong code: %d %s", n, errs)
	}
	if out := b.must("pair", code, "--name", "far"); !strings.Contains(out, "Paired with far") {
		t.Error(out)
	}
	done()
	h := b.saved("far")
	if addr, err := ident.ParseAddress(h.Addr); err != nil || addr.Addr != "" || h.Relay != at {
		t.Errorf("saved as %+v", h)
	}
	var i wire.Info
	if err := json.Unmarshal([]byte(b.must("info", "far")), &i); err != nil || i.Relay != at {
		t.Errorf("%v: %+v", err, i)
	}
	if out := b.must("far", "echo reached"); strings.TrimSpace(out) != "reached" {
		t.Errorf("%q", out)
	}
	if out := b.must("host", "ls"); !strings.Contains(out, "through 127.0.0.1:") {
		t.Errorf("host ls: %s", out)
	}
	find := func() (m machine) {
		t.Helper()
		out, _, _ := b.access("", "find", "far", "--json")
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("%v: %q", err, out)
		}
		return m
	}
	if m := find(); m.State != ready || m.Where != "relay" && m.Where != "direct" {
		t.Errorf("found %+v", m)
	}
	if out := a.must("relay"); !strings.Contains(out, "can be reached from anywhere") {
		t.Errorf("after pairing: %s", out)
	}

	a.must("relay", "off")
	for t0 := time.Now(); ; time.Sleep(50 * time.Millisecond) { // the server looks once a second
		if m := find(); m.State == offline {
			break
		} else if time.Since(t0) > 20*time.Second {
			t.Fatalf("still %s after the relay was turned off", m.State)
		}
	}
	if code, _ := a.showCode(); len(code) != 9 {
		t.Errorf("access pair turned the relay on again: %s", code)
	}
	a.must("relay", "on")
	if m := find(); m.State != ready {
		t.Errorf("turned on again: %+v", m)
	}
}

// A code that nobody used leaves nothing behind.
func TestPairingUndone(t *testing.T) {
	t.Parallel()
	at := startRelay(t)
	a := newMachine(t)
	a.env = []string{"ACCESS_RELAY=" + at}
	a.serve()
	code, _ := a.showCode()
	if a.must("relay"); len(code) < 12 {
		t.Fatal(code)
	}
	p := filepath.Join(a.home, "server", "pairing.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var open map[string]any
	json.Unmarshal(b, &open)
	open["expires"] = 1
	b, _ = json.Marshal(open)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	for t0 := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if out, _, _ := a.access("", "relay"); strings.Contains(out, "does not use a relay") {
			break
		} else if time.Since(t0) > 10*time.Second {
			t.Fatalf("the relay is still on: %s", out)
		}
	}
}

func TestPairingReplaced(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("no signals")
	}
	at := startRelay(t)
	a := newMachine(t)
	a.env = []string{"ACCESS_RELAY=" + at}
	a.serve()
	gone := func(when string) {
		t.Helper()
		for t0 := time.Now(); ; time.Sleep(20 * time.Millisecond) {
			if out, _, _ := a.access("", "relay"); strings.Contains(out, "does not use a relay") {
				return
			} else if time.Since(t0) > 5*time.Second {
				t.Fatalf("%s, the relay is still on: %s", when, out)
			}
		}
	}
	a.showCode()
	_, _, p := a.showCodeIn() // takes the place of the first
	time.Sleep(300 * time.Millisecond)
	a.must("relay")
	p.Signal(syscall.SIGTERM)
	gone("after the second code was given up")

	_, _, p = a.showCodeIn()
	p.Signal(syscall.SIGHUP)
	gone("after the terminal was closed")

	a.showCode()
	a.showCode("--local")
	gone("after a local code replaced the other")
}

// Nothing stays on when access pair had no chance to clean up.
func TestPairingKilled(t *testing.T) {
	t.Parallel()
	at := startRelay(t)
	a := newMachine(t)
	a.env = []string{"ACCESS_RELAY=" + at}
	a.serve()
	p := filepath.Join(a.home, "server", "pairing.json")
	late := func() { // ten minutes pass
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var open map[string]any
		json.Unmarshal(b, &open)
		open["expires"] = 1
		b, _ = json.Marshal(open)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		for t0 := time.Now(); ; time.Sleep(50 * time.Millisecond) {
			if _, err := os.Stat(p); err != nil {
				return
			} else if time.Since(t0) > 10*time.Second {
				t.Fatal("the code is still there")
			}
		}
	}
	on := func() {
		t.Helper()
		if out := a.must("relay"); !strings.Contains(out, "can be reached") {
			t.Errorf("the relay is off: %s", out)
		}
	}
	_, _, ps := a.showCodeIn()
	ps.Kill()
	on()
	late()
	if out, _, _ := a.access("", "relay"); !strings.Contains(out, "does not use a relay") {
		t.Errorf("the relay is still on: %s", out)
	}
	// But what the owner chose meanwhile stays.
	_, _, ps = a.showCodeIn()
	ps.Kill()
	a.must("relay", "on")
	late()
	on()
	a.must("relay", "off")
	if out, _, _ := a.access("", "relay"); !strings.Contains(out, "is off") {
		t.Errorf("%s", out)
	}
}

// Without a relay the code still works nearby, and says so.
func TestPairWithoutRelay(t *testing.T) {
	t.Parallel()
	a := newMachine(t)
	a.env = []string{"ACCESS_RELAY=" + strings.Replace(strings.TrimSpace(newMachine(t).must("id")), "ed25519:", "access://", 1) + "@127.0.0.1:1"}
	a.serve()
	if code, _ := a.showCode(); len(code) != 9 {
		t.Errorf("showed %s", code)
	}
	if out := a.must("relay"); !strings.Contains(out, "does not use a relay") {
		t.Errorf("the relay stayed on: %s", out)
	}
	if _, errs, n := newMachine(t).access("", "pair", "K7QM-2XPD-R4FW"); n != 255 || !strings.Contains(errs, "add --relay ADDRESS") {
		t.Errorf("%d %s", n, errs)
	}
}

func TestLearnReach(t *testing.T) {
	id := strings.Replace(strings.TrimSpace(newMachine(t).must("id")), "ed25519:", "access://", 1) + "@"
	relay := id + "relay.example:443"
	for _, x := range []struct {
		have hostEntry
		at   string
		away bool
		want string
	}{
		{hostEntry{Addr: id}, "192.168.1.5:7422", false, id + "192.168.1.5:7422"},
		{hostEntry{Addr: id}, "127.0.0.1:7422", false, id},
		{hostEntry{Addr: id}, "nonsense", false, id},
		{hostEntry{Addr: id}, "[fe80::1%en0]:7422", false, id},
		{hostEntry{Addr: id}, "[fd00::1%$(id)]:7422", false, id},
		{hostEntry{Addr: id}, "224.0.0.1:7422", false, id},
		{hostEntry{Addr: id}, "255.255.255.255:7422", false, id},
		{hostEntry{Addr: id + "192.168.1.4:7422"}, "192.168.1.5:7422", true, id + "192.168.1.5:7422"},
		{hostEntry{Addr: id + "192.168.1.4:7422"}, "192.168.1.5:7422", false, id + "192.168.1.4:7422"},
		{hostEntry{Addr: id + "box.example:7422"}, "192.168.1.5:7422", true, id + "box.example:7422"},
		{hostEntry{Addr: id + "203.0.113.4:7422"}, "192.168.1.5:7422", true, id + "203.0.113.4:7422"},
	} {
		if got := learnReach(x.have, wire.Reach{At: x.at, Relay: relay}, x.away); got.Addr != x.want || got.Relay != relay {
			t.Errorf("%+v and %s: %+v", x.have, x.at, got)
		}
	}
	// No host sends us to ourselves, or to what is only near us.
	for _, bad := range []string{"127.0.0.1:22", "[::1]:22", "localhost:22", "169.254.169.254:80", "[fe80::1]:443", "0.0.0.0:443", "224.0.0.1:443"} {
		for _, have := range []string{"", relay} {
			if got := learnReach(hostEntry{Addr: id, Relay: have}, wire.Reach{Relay: id + bad}, true); got.Relay != have {
				t.Errorf("%s: %+v", bad, got)
			}
		}
	}
	// The last way to a machine is not forgotten.
	if got := learnReach(hostEntry{Addr: id, Relay: relay}, wire.Reach{}, true); got.Relay != relay {
		t.Errorf("%+v", got)
	}
	if got := learnReach(hostEntry{Addr: id + "192.0.2.1:7422", Relay: relay}, wire.Reach{}, false); got.Relay != "" {
		t.Errorf("%+v", got)
	}
}

// Two saved machines may be the same to ssh but for their port.
func TestWhichMachine(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	id := strings.Replace(strings.TrimSpace(m.must("id")), "ed25519:", "access://", 1)
	save := func(all map[string]hostEntry) {
		b, _ := json.Marshal(all)
		if err := os.WriteFile(filepath.Join(m.home, "hosts.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	blue := hostEntry{Addr: id + "@127.0.0.1:1", SSH: []string{"-p", "2201", "root@127.0.0.1"}}
	green := hostEntry{Addr: id + "@127.0.0.1:2", SSH: []string{"-p", "2202", "root@127.0.0.1"}}
	save(map[string]hostEntry{"blue": blue, "green": green})
	if _, errs, n := m.access("", "info", "root@127.0.0.1"); n != 255 || !strings.Contains(errs, "blue, green") {
		t.Errorf("%d %s", n, errs)
	}
	save(map[string]hostEntry{"blue": blue, "green": {Addr: green.Addr, SSH: []string{"root@127.0.0.2"}}})
	if _, errs, _ := m.access("", "host", "ls"); errs != "" {
		t.Error(errs)
	}
}

func TestRelayNameIsPrintable(t *testing.T) {
	if n := relayName(ident.Address{Addr: "a\u009b31m\x1b[2Jb.example:443"}); strings.ContainsAny(n, "\u009b\x1b") {
		t.Errorf("%q", n)
	}
}

func TestRelayLimitsMakeSense(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"--rate", "--total"} {
		if _, errs, n := newMachine(t).access("", "relay", "serve", "--listen", "127.0.0.1:0", f, "-1"); n != 255 || !strings.Contains(errs, "0 means no limit") {
			t.Errorf("%s: %d %s", f, n, errs)
		}
	}
}
