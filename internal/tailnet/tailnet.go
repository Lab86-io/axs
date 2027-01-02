// Package tailnet asks the Tailscale program on this machine which devices the
// user has. Tailscale encrypts every packet with the sending device's key, so
// an address on the tailnet says which device is talking.
package tailnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// ErrNone means Tailscale is not installed or not connected.
var ErrNone = errors.New("Tailscale is not running on this machine")

type Device struct {
	Name   string // the first part of its MagicDNS name, such as "laptop"
	DNS    string // the full name
	OS     string
	Addrs  []netip.Addr
	Online bool
	Seen   time.Time
	Self   bool
	// Mine means it belongs to the same person as this machine. Devices with
	// tags belong to nobody, and neither do ones shared by someone else.
	Mine   bool
	Tagged bool
}

// Phone reports whether the device cannot run a server.
func (d *Device) Phone() bool {
	switch d.OS {
	case "iOS", "android", "tvOS":
		return true
	}
	return false
}

// Net is this machine and every device it can see.
type Net struct {
	Self  Device
	Peers []Device
}

// At finds a device by address.
func (n *Net) At(a netip.Addr) *Device {
	a = a.Unmap()
	if slices.Contains(n.Self.Addrs, a) {
		return &n.Self
	}
	for i := range n.Peers {
		if slices.Contains(n.Peers[i].Addrs, a) {
			return &n.Peers[i]
		}
	}
	return nil
}

// Named finds a device by its short name, full name or address.
func (n *Net) Named(name string) *Device {
	if a, err := netip.ParseAddr(name); err == nil {
		return n.At(a)
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	is := func(d *Device) bool { return name != "" && (name == d.DNS || name == d.Name) }
	if is(&n.Self) {
		return &n.Self
	}
	for i := range n.Peers {
		if is(&n.Peers[i]) {
			return &n.Peers[i]
		}
	}
	return nil
}

var ranges = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// Contains reports whether Tailscale gives out addresses like a.
func Contains(a netip.Addr) bool {
	a = a.Unmap()
	return slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(a) })
}

type node struct {
	HostName, DNSName, OS string
	UserID                int64
	TailscaleIPs          []netip.Addr
	Tags                  []string
	Online, Expired       bool
	ShareeNode            bool
	LastSeen              time.Time
}

func parse(b []byte) (*Net, error) {
	var s struct {
		BackendState   string
		Self           *node
		Peer           map[string]*node
		CurrentTailnet *struct{ MagicDNSSuffix string }
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	if s.BackendState != "Running" || s.Self == nil || len(s.Self.TailscaleIPs) == 0 {
		return nil, ErrNone
	}
	suffix := ""
	if s.CurrentTailnet != nil {
		suffix = strings.ToLower(s.CurrentTailnet.MagicDNSSuffix)
	}
	device := func(p *node) Device {
		d := Device{DNS: strings.ToLower(strings.TrimSuffix(p.DNSName, ".")), OS: p.OS, Addrs: p.TailscaleIPs,
			Online: p.Online && !p.Expired, Seen: p.LastSeen, Tagged: len(p.Tags) > 0}
		// A device shared from another tailnet may have the short name of one of
		// ours, so only its full name counts.
		if short, rest, ok := strings.Cut(d.DNS, "."); ok && (suffix == "" || rest == suffix) {
			d.Name = short
		} else {
			d.Name = d.DNS
		}
		d.Mine = p.UserID == s.Self.UserID && p.UserID != 0 && !p.Expired && !p.ShareeNode && !d.Tagged && len(s.Self.Tags) == 0
		return d
	}
	n := &Net{Self: device(s.Self)}
	n.Self.Self, n.Self.Online = true, true
	for _, p := range s.Peer {
		// Without a name it belongs to someone we share with. We cannot reach it.
		if p != nil && p.DNSName != "" && !p.ShareeNode {
			n.Peers = append(n.Peers, device(p))
		}
	}
	slices.SortFunc(n.Peers, func(a, b Device) int { return strings.Compare(a.Name, b.Name) })
	return n, nil
}

// program finds Tailscale's command line. A service starts with a short PATH,
// so the usual places are tried too.
func program() string {
	if p := os.Getenv("ACCESS_TAILSCALE"); p != "" {
		return p
	}
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p
	}
	h, _ := os.UserHomeDir()
	places := []string{"/usr/bin/tailscale", "/usr/sbin/tailscale", "/usr/local/bin/tailscale", "/opt/homebrew/bin/tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale", filepath.Join(h, "Applications/Tailscale.app/Contents/MacOS/Tailscale"),
		"/run/current-system/sw/bin/tailscale"}
	if runtime.GOOS == "windows" {
		places = []string{filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscale.exe")}
	}
	for _, p := range places {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// Read asks Tailscale for its current state.
func Read(ctx context.Context) (*Net, error) {
	p := program()
	if p == "" {
		return nil, ErrNone
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, "status", "--json")
	// Started by a service, the Mac app would otherwise try to open a window.
	cmd.Env = append(os.Environ(), "TAILSCALE_BE_CLI=1")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil, ErrNone
	}
	return parse(out)
}
