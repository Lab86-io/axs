package link

import "sync"

const (
	MaxPending   = 1024 // TCP handshakes in progress
	MaxPendingIP = 64   // of those, from one address
)

// Gate counts TCP handshakes in progress, so that one address cannot shut
// everyone else out.
type Gate struct {
	mu   sync.Mutex
	all  int
	from map[string]int
}

func NewGate() *Gate { return &Gate{from: map[string]int{}} }

func (g *Gate) Enter(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.all >= MaxPending || g.from[ip] >= MaxPendingIP {
		return false
	}
	g.all++
	g.from[ip]++
	return true
}

func (g *Gate) Leave(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.all--
	if g.from[ip]--; g.from[ip] == 0 {
		delete(g.from, ip)
	}
}
