package server

import (
	"crypto/rand"
	"os"
	"sync"
	"time"
)

// Snapshots are opt-in. An ordinary read never consults an old snapshot.
// Retain immutable bytes together with their digest, never a digest on its own.
const (
	maxSnapshots   = 32
	snapshotBudget = 64 << 20
	snapshotLife   = time.Minute
)

type readSnapshot struct {
	token, peer, path, digest string
	file                      os.FileInfo
	data                      []byte
	expires                   time.Time
}

type readSnapshots struct {
	mu      sync.Mutex
	entries []*readSnapshot // oldest first
	used    int
}

func (s *readSnapshots) dropFirst() {
	s.used -= cap(s.entries[0].data)
	s.entries[0] = nil
	s.entries = s.entries[1:]
}

func (s *readSnapshots) expire(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.entries) > 0 && !now.Before(s.entries[0].expires) {
		s.dropFirst()
	}
}

func (s *readSnapshots) keep(peer, path, digest string, file os.FileInfo, data []byte) string {
	// A file may have grown or shrunk after stat. Retain at most the
	// original per-file limit, including the backing array.
	if cap(data) > hashLimit || cap(data)-len(data) > 4096 {
		compact := make([]byte, len(data))
		copy(compact, data)
		data = compact
	}
	token := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.entries) >= maxSnapshots || s.used+cap(data) > snapshotBudget {
		s.dropFirst()
	}
	s.used += cap(data)
	s.entries = append(s.entries, &readSnapshot{token: token, peer: peer, path: path, digest: digest, file: file, data: data, expires: time.Now().Add(snapshotLife)})
	return token
}

// fsOp checks permissions and fsRead opens the path again before each lookup.
// Check file identity outside the lock, since this may do I/O on Windows.
func (s *readSnapshots) find(peer, path, token string, file os.FileInfo) *readSnapshot {
	var page *readSnapshot
	s.mu.Lock()
	for _, p := range s.entries {
		if p.token == token && p.peer == peer && p.path == path && time.Now().Before(p.expires) {
			page = p
			break
		}
	}
	s.mu.Unlock()
	if page == nil || !os.SameFile(page.file, file) {
		return nil
	}
	return page
}
