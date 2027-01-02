package main

import (
	"net"
	"testing"
)

func TestOnePortForBoth(t *testing.T) {
	t.Parallel()
	for range 20 {
		pc, tl, err := listenBoth("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if u, c := pc.LocalAddr().String(), tl.Addr().String(); u != c {
			t.Errorf("UDP %s, TCP %s", u, c)
		}
		pc.Close()
		tl.Close()
	}

	// A fixed port is never another one. Without TCP there, a server does with
	// UDP, and nothing stays open after a failure.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	if pc, err := net.ListenPacket("udp", at); err != nil {
		t.Skip(err) // another program has the UDP port
	} else {
		pc.Close()
	}
	if _, _, err := listenBoth(at); err == nil {
		t.Error("two listen on one port")
	}
	pc, tl, err := listen(at, true)
	if err != nil {
		t.Fatal("the UDP port stayed open: ", err)
	}
	defer pc.Close()
	if tl != nil || pc.LocalAddr().String() != at {
		t.Errorf("at %s with TCP %v, want %s", pc.LocalAddr(), tl, at)
	}
	if _, _, err := listen(at, false); err == nil {
		t.Error("UDP opened twice")
	}
}
