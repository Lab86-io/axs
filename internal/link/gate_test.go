package link

import (
	"fmt"
	"testing"
)

func TestGate(t *testing.T) {
	g := NewGate()
	n := 0
	for range 1000 {
		if g.Enter("a") {
			n++
		}
	}
	if n != MaxPendingIP || !g.Enter("b") {
		t.Errorf("one address got %d places", n)
	}
	for i := range 5000 {
		g.Enter(fmt.Sprint(i))
	}
	if g.all != MaxPending || g.Enter("c") {
		t.Errorf("%d places in all", g.all)
	}
	for range n {
		g.Leave("a")
	}
	if _, left := g.from["a"]; left || !g.Enter("c") {
		t.Error("places are not given back")
	}
}
