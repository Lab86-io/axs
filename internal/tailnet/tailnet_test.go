package tailnet

import (
	"errors"
	"net/netip"
	"testing"
)

const sample = `{"BackendState":"Running","CurrentTailnet":{"MagicDNSSuffix":"tail1.ts.net"},
"Self":{"HostName":"Desk","DNSName":"desk.tail1.ts.net.","OS":"macOS","UserID":7,"TailscaleIPs":["100.70.0.1","fd7a:115c:a1e0::1"]},
"Peer":{
 "a":{"DNSName":"laptop.tail1.ts.net.","OS":"macOS","UserID":7,"Online":true,"TailscaleIPs":["100.70.0.2"]},
 "b":{"DNSName":"phone.tail1.ts.net.","OS":"iOS","UserID":7,"Online":true,"TailscaleIPs":["100.70.0.3"]},
 "c":{"DNSName":"ci.tail1.ts.net.","OS":"linux","UserID":7,"Tags":["tag:ci"],"Online":true,"TailscaleIPs":["100.70.0.4"]},
 "d":{"DNSName":"friend.tail1.ts.net.","OS":"linux","UserID":8,"Online":true,"TailscaleIPs":["100.70.0.5"]},
 "e":{"DNSName":"laptop.tail2.ts.net.","OS":"linux","UserID":9,"Online":true,"TailscaleIPs":["100.70.0.6"]},
 "f":{"DNSName":"old.tail1.ts.net.","OS":"linux","UserID":7,"Expired":true,"Online":true,"TailscaleIPs":["100.70.0.7"]},
 "g":{"DNSName":"","HostName":"device-of-shared-to-user","UserID":9,"ShareeNode":true,"TailscaleIPs":["100.70.0.8"]}}}`

func TestWhoseDevice(t *testing.T) {
	n, err := parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]bool{"laptop": true, "phone": true, "ci": false, "friend": false, "laptop.tail2.ts.net": false, "old": false}
	if len(n.Peers) != len(mine) {
		t.Errorf("%d devices", len(n.Peers))
	}
	for name, want := range mine {
		d := n.Named(name)
		if d == nil || d.Mine != want || d.Self {
			t.Errorf("%s: %+v", name, d)
		}
	}
	if d := n.Named("Laptop.tail1.ts.net."); d == nil || d.Addrs[0] != netip.MustParseAddr("100.70.0.2") {
		t.Errorf("full name: %+v", d)
	}
	if d := n.At(netip.MustParseAddr("::ffff:100.70.0.2")); d == nil || d.Name != "laptop" {
		t.Errorf("mapped address: %+v", d)
	}
	if d := n.Named("desk"); d == nil || !d.Self {
		t.Errorf("self: %+v", d)
	}
	if n.At(netip.MustParseAddr("100.70.0.8")) != nil || n.Named("") != nil {
		t.Error("found a device that is not ours to reach")
	}
	if n.Named("old").Online {
		t.Error("an expired device counts as online")
	}
}

// If this machine itself is tagged, it has no owner, so no device shares it.
func TestTaggedSelf(t *testing.T) {
	n, err := parse([]byte(`{"BackendState":"Running","Self":{"DNSName":"a.x.","UserID":7,"Tags":["tag:s"],"TailscaleIPs":["100.70.0.1"]},
		"Peer":{"b":{"DNSName":"b.x.","UserID":7,"Online":true,"TailscaleIPs":["100.70.0.2"]}}}`))
	if err != nil || n.Named("b").Mine {
		t.Errorf("%+v %v", n, err)
	}
	if _, err := parse([]byte(`{"BackendState":"Stopped"}`)); !errors.Is(err, ErrNone) {
		t.Errorf("stopped: %v", err)
	}
}
