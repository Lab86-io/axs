package server

import (
	"fmt"
	"testing"
)

func TestGate(t *testing.T) {
	g := gate{from: map[string]int{}}
	n := 0
	for range 1000 {
		if g.enter("a") {
			n++
		}
	}
	if n != maxPendingIP || !g.enter("b") {
		t.Errorf("one address got %d places", n)
	}
	for i := range 5000 {
		g.enter(fmt.Sprint(i))
	}
	if g.all != maxPending || g.enter("c") {
		t.Errorf("%d places in all", g.all)
	}
	for range n {
		g.leave("a")
	}
	if _, left := g.from["a"]; left || !g.enter("c") {
		t.Error("places are not given back")
	}
}
