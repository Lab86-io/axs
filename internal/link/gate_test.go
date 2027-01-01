package link

import (
	"net"
	"net/netip"
	"testing"
)

func TestGate(t *testing.T) {
	at := func(ip string) net.Addr {
		return net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(ip), 1))
	}
	g := NewGate(1000, 50)
	fill := func(ip func(int) string) (got []func()) {
		for n := range 2000 {
			if leave := g.Enter(at(ip(n))); leave != nil {
				got = append(got, leave)
			}
		}
		return got
	}
	one := fill(func(int) string { return "192.0.2.1" })
	if all, near := g.Count(at("192.0.2.1")); len(one) != 50 || all != 50 || near != 50 {
		t.Errorf("one address got %d places", len(one))
	}
	// All of a /64 is one address, and all of a /48 has little more.
	host := netip.MustParseAddr("2001:db8:1:1::").As16()
	if got := fill(func(n int) string { b := host; b[14], b[15] = byte(n>>8), byte(n); return netip.AddrFrom16(b).String() }); len(got) != 50 {
		t.Errorf("one /64 got %d places", len(got))
	}
	if got := fill(func(n int) string { b := host; b[6], b[7] = byte(n>>8), byte(n); return netip.AddrFrom16(b).String() }); len(got) != 150 {
		t.Errorf("the rest of the /48 got %d places", len(got))
	}
	rest := fill(func(n int) string { return netip.AddrFrom4([4]byte{10, 0, byte(n >> 8), byte(n)}).String() })
	if len(rest) != 750 || g.Enter(at("192.0.2.9")) != nil {
		t.Errorf("%d more places", len(rest))
	}
	for _, leave := range append(one, rest...) {
		leave()
		leave() // counts once
	}
	if all, near := g.Count(at("192.0.2.1")); all != 200 || near != 0 || g.Enter(at("192.0.2.1")) == nil {
		t.Errorf("places are not given back: %d, %d", all, near)
	}
}
