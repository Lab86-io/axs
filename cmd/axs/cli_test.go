package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjalangtry/axs/internal/client"
	"github.com/jjalangtry/axs/internal/ident"
	"github.com/jjalangtry/axs/internal/wire"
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
	t.Setenv("AXS_HOME", t.TempDir())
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
		t.Error("a login could take the port of axs ui")
	}
	if _, err := uiToken(true, "45999"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.localURL(login + "45999/"); err == nil {
		t.Error("a login could take a port axs ui had used")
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
	t.Setenv("AXS_HOME", t.TempDir())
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
