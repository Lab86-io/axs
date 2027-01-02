package link

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"time"
)

// A "who" packet asks whether an Access server is at an address. It shares the
// server's UDP port, since QUIC never sends a packet that starts with a zero
// bit pair. The answer is never longer than the question, so a server cannot be
// used to flood someone else.
const (
	whoAsk    = "\x00access who 0\n"
	whoAnswer = "\x01access who 0\n"
	whoNonce  = 8
	whoSize   = 512
)

// Here is one answer. On a tailnet the address proves who sent it. On any other
// network nothing does, so the key in it must be checked some other way.
type Here struct {
	Name     string         `json:"name"`
	Key      string         `json:"key"`
	Software string         `json:"software"`
	Pairing  bool           `json:"pairing,omitempty"` // waits for a code
	At       netip.AddrPort `json:"-"`
}

// AnswerWho returns the reply to b, or nil if b is not a question.
func AnswerWho(b []byte, h Here) []byte {
	if len(b) < whoSize || !bytes.HasPrefix(b, []byte(whoAsk)) {
		return nil
	}
	j, err := json.Marshal(h)
	r := append([]byte(whoAnswer), b[len(whoAsk):len(whoAsk)+whoNonce]...)
	if r = append(r, j...); err != nil || len(r) > len(b) {
		return nil
	}
	return r
}

// Who asks at every address until ctx ends, or until as many hosts as there are
// addresses have answered when none is a broadcast address. It calls got once
// per answering address, from one goroutine.
func Who(ctx context.Context, to []netip.AddrPort, broadcast []netip.AddrPort, got func(Here)) error {
	pc, err := net.ListenUDP("udp", nil)
	if err != nil {
		return err
	}
	defer pc.Close()
	defer context.AfterFunc(ctx, func() { pc.SetReadDeadline(time.Now()) })()
	ask := make([]byte, whoSize)
	n := copy(ask, whoAsk)
	nonce := ask[n : n+whoNonce]
	rand.Read(nonce)
	seen := map[netip.AddrPort]bool{}
	left := map[netip.AddrPort]bool{}
	for _, a := range to {
		left[a] = true
	}
	send := func() {
		for a := range left {
			pc.WriteToUDPAddrPort(ask, a)
		}
		for _, a := range broadcast {
			pc.WriteToUDPAddrPort(ask, a)
		}
	}
	// The first packet between two devices may be lost while a path is set up.
	waits := []time.Duration{150, 350, 700, 1200, 2000}
	send()
	next := time.Now().Add(waits[0] * time.Millisecond)
	buf := make([]byte, 2048)
	for ctx.Err() == nil && (len(left) > 0 || len(broadcast) > 0) {
		if end, ok := ctx.Deadline(); ok && end.Before(next) {
			pc.SetReadDeadline(end)
		} else {
			pc.SetReadDeadline(next)
		}
		n, from, err := pc.ReadFromUDPAddrPort(buf)
		if !time.Now().Before(next) {
			if len(waits) > 1 {
				waits = waits[1:]
			}
			next = time.Now().Add(waits[0] * time.Millisecond)
			send()
		}
		if err != nil { // a deadline, or Windows reporting a closed port
			continue
		}
		rest, ok := bytes.CutPrefix(buf[:n], []byte(whoAnswer))
		if !ok || !bytes.HasPrefix(rest, nonce) {
			continue
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		var h Here
		if seen[from] || json.Unmarshal(rest[whoNonce:], &h) != nil || h.Key == "" {
			continue
		}
		seen[from] = true
		delete(left, from)
		h.At = from
		got(h)
	}
	return nil
}

// Broadcasts lists the broadcast address of every private IPv4 network this
// machine is on, with the given port.
func Broadcasts(port uint16) []netip.AddrPort {
	var out []netip.AddrPort
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		const need = net.FlagUp | net.FlagBroadcast
		if i.Flags&need != need || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 || virtual(i.Name) {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() || !p.Addr().IsPrivate() || p.Bits() > 30 {
				continue
			}
			b := p.Addr().As4()
			for bit := p.Bits(); bit < 32; bit++ {
				b[bit/8] |= 0x80 >> (bit % 8)
			}
			out = append(out, netip.AddrPortFrom(netip.AddrFrom4(b), port))
		}
	}
	return out
}

// virtual names the bridges that containers and virtual machines use.
func virtual(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "bridge", "vmnet", "vEthernet", "cni", "flannel"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
