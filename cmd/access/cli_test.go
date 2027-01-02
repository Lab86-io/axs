package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/url"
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

// Hosts choose this text, so none of it may reach the terminal as a control
// character, and a program reading the JSON must still get what was sent.
func TestPrintJSONIsInert(t *testing.T) {
	in := wire.Error{Code: "x", Message: "a\x1b]0;t\x07\u009b31m\x7fé\u2028", Executed: "no", Retry: "never"}
	var b bytes.Buffer
	printJSON(&b, in)
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		if r < 0x20 || r >= 0x7f && r < 0xa0 {
			t.Errorf("control character %U in %q", r, b.String())
		}
	}
	var out wire.Error
	if err := json.Unmarshal(b.Bytes(), &out); err != nil || out != in {
		t.Errorf("%v: %+v", err, out)
	}
}

func TestWhatMayOpenUnasked(t *testing.T) {
	for target, ok := range map[string]bool{
		"/tmp/plot.png":          true,
		"http://localhost:3000/": true,
		"https://example.com/a":  true,
		"https://login.example/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fcb": false,
		"https://login.example/?callback=http://127.0.0.1:80/":                            false,
		"https://login.example/?redirect_uri=https://elsewhere.example/cb":                true,
	} {
		if harmless(target) != ok {
			t.Errorf("harmless(%q) = %v", target, !ok)
		}
	}
}

// A host may ask for any link to be opened. The address it lands on must not be
// one where the browser still holds secrets of ours.
func TestShownPortsAreOurs(t *testing.T) {
	t.Setenv("ACCESS_HOME", t.TempDir())
	id, err := ident.LoadOrCreate(filepath.Join(t.TempDir(), "id"))
	if err != nil {
		t.Fatal(err)
	}
	s := newShower(client.New(id, ident.Address{Key: id.Pub, Addr: "127.0.0.1:1"}, ""))
	s.ctx = t.Context()
	got, err := s.localURL("http://localhost:" + uiPort + "/x?y=1#z")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	if u.Port() == uiPort || u.Path != "/x" || u.RawQuery != "y=1" || u.Fragment != "z" {
		t.Errorf("became %s", got)
	}
	login := "https://login.example/?redirect_uri=http://localhost:"
	if _, err := s.localURL(login + uiPort + "/"); err == nil {
		t.Error("a login could take the port of access ui")
	}
	if _, err := uiToken(true, "45999"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.localURL(login + "45999/"); err == nil {
		t.Error("a login could take a port access ui had used")
	}
	l, _ := net.Listen("tcp", "127.0.0.1:0") // find a free port
	_, free, _ := net.SplitHostPort(l.Addr().String())
	l.Close()
	if got, err := s.localURL(login + free + "/"); err != nil || got != login+free+"/" {
		t.Errorf("an ordinary login: %s %v", got, err)
	}
	if c, err := net.Dial("tcp", "127.0.0.1:"+free); err != nil {
		t.Errorf("the login has nowhere to return to: %v", err)
	} else {
		c.Close()
	}
}

func TestUIToken(t *testing.T) {
	t.Setenv("ACCESS_HOME", t.TempDir())
	a, _ := uiToken(false, "1")
	b, _ := uiToken(false, "1")
	if a == b || len(a) < 20 {
		t.Errorf("tokens %q and %q", a, b)
	}
	c, err := uiToken(true, "2")
	d, _ := uiToken(true, "2")
	if err != nil || c != d {
		t.Errorf("a kept link changed: %q %q %v", c, d, err)
	}
	st, err := os.Stat(filepath.Join(home(), "ui-token"))
	if err != nil || st.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("token file: %v %v", st.Mode(), err)
	}
}

// The user's ssh config must keep its meaning, byte for byte, and our settings
// must win over a "Host *" in it.
func TestSSHConfigIsEditedWithCare(t *testing.T) {
	f := filepath.Join(t.TempDir(), "config")
	const theirs = "User me\nServerAliveInterval 60\nHost *\n  Compression yes\nHost web\n  Port 2222" // no newline at the end
	if err := os.WriteFile(f, []byte(theirs), 0o640); err != nil {
		t.Fatal(err)
	}
	addr := ident.Address{Addr: "192.0.2.7:7422"}
	robot, web := sshBlock("/opt/my access/access", "robot", addr, hostEntry{}), sshBlock("/opt/access", "web", addr, hostEntry{})
	for _, x := range []struct{ name, block string }{{"robot", robot}, {"web", web}, {"robot", robot}} {
		if err := editSSHConfig(f, x.name, x.block); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(f)
	if strings.Count(string(b), "Host robot.access\n") != 1 || strings.Count(string(b), "Host web.access\n") != 1 || !strings.HasSuffix(string(b), theirs) {
		t.Fatalf("got:\n%s", b)
	}
	if ssh, err := exec.LookPath("ssh"); err == nil {
		get := func(host string) string {
			out, err := exec.Command(ssh, "-F", f, "-G", host).CombinedOutput()
			if err != nil {
				t.Fatalf("ssh -G: %v: %s", err, out)
			}
			return "\n" + strings.ReplaceAll(string(out), "\r", "")
		}
		for host, want := range map[string][]string{
			"robot.access": {"hostname 192.0.2.7", "serveraliveinterval 0", "user me", "compression yes"},
			"web":          {"hostname web", "serveraliveinterval 60", "user me", "port 2222"},
			"other":        {"hostname other", "serveraliveinterval 60", "user me", "port 22"},
		} {
			got := get(host)
			for _, w := range want {
				if !strings.Contains(got, "\n"+w+"\n") {
					t.Errorf("%s: no %q in:%s", host, w, got)
				}
			}
			if strings.Contains(got, "\nproxycommand ") != (host == "robot.access") {
				t.Errorf("%s: wrong ProxyCommand", host)
			}
		}
	}
	for _, name := range []string{"robot", "web", "robot"} {
		if err := editSSHConfig(f, name, ""); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(f); string(b) != theirs {
		t.Errorf("not as it was:\n%s", b)
	}
	if st, _ := os.Stat(f); runtime.GOOS != "windows" && st.Mode().Perm() != 0o640 {
		t.Errorf("mode is now %v", st.Mode())
	}
}

func TestPickerFindsAndMoves(t *testing.T) {
	p := &picker{all: map[string]machine{}}
	for _, m := range []machine{{Name: "web-1", State: checking}, {Name: "web-2", State: offline}, {Name: "robot", State: bare}, {Name: "Desk", State: ready}} {
		p.all[m.Name] = m
	}
	names := func() (out []string) {
		for _, m := range p.list() {
			out = append(out, m.Name)
		}
		return
	}
	if got := strings.Join(names(), " "); got != "Desk web-1 robot web-2" {
		t.Errorf("order: %s", got)
	}
	// What Enter does must not change under the user's finger.
	p.key("\x1b[B")
	chosen := p.at
	p.all["Aldebaran"] = machine{Name: "Aldebaran", State: ready}
	if names(); p.at != chosen || chosen != "web-1" {
		t.Errorf("the mark moved from %s to %s", chosen, p.at)
	}
	delete(p.all, "Aldebaran")
	p.key("web")
	if got := strings.Join(names(), " "); got != "web-1 web-2" || p.at != "web-1" {
		t.Errorf("filtered: %s, marked %s", got, p.at)
	}
	p.key("\x7f\x7f\x7f")
	if len(names()) != 4 {
		t.Errorf("backspace left %v", names())
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Minute: "seen just now", 90 * time.Second: "seen 1 minute ago", 3 * time.Hour: "seen 3 hours ago", 80 * 24 * time.Hour: "seen 80 days ago",
	} {
		if got := ago(time.Now().Add(-d)); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
	if got := ago(time.Time{}); got != "" {
		t.Errorf("never seen: %q", got)
	}
}
