package server

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

func TestSnapshotEviction(t *testing.T) {
	var pool readSnapshots
	for range maxSnapshots + 1 {
		pool.keep("key", "file", "", nil, nil)
	}
	if len(pool.entries) != maxSnapshots {
		t.Fatalf("%d snapshots", len(pool.entries))
	}
	// Count backing storage, including the unused part of a slice.
	block := make([]byte, snapshotBudget/2-1, snapshotBudget/2)
	first := pool.keep("key", "file", "", nil, block)
	second := pool.keep("key", "file", "", nil, block)
	pool.keep("key", "file", "", nil, []byte("x"))
	if len(pool.entries) != 2 || pool.entries[0].token != second || pool.entries[0].token == first || pool.used != cap(block)+1 {
		t.Fatalf("eviction retained %d entries and %d bytes", len(pool.entries), pool.used)
	}
	pool.expire(time.Now().Add(snapshotLife))
	if len(pool.entries) != 0 || pool.used != 0 {
		t.Fatal("expired data retained")
	}
}

// BenchmarkReadPage includes authorization-independent file open and stat, the
// digest and slicing. Network and JSON costs are outside this benchmark.
func BenchmarkReadPage(b *testing.B) {
	path := filepath.Join(b.TempDir(), "file")
	if err := os.WriteFile(path, make([]byte, 8<<20), 0600); err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"fresh", "snapshot"} {
		b.Run(mode, func(b *testing.B) {
			s := new(Server)
			q := wire.FSParams{Path: path, Offset: 1 << 20, Limit: 64 << 10}
			read := func() string {
				r, body, done, e := s.fsRead(view{}, "key", &q)
				if e != nil {
					b.Fatal(e)
				}
				n, err := io.Copy(io.Discard, body)
				done()
				if n != q.Limit || err != nil || r.SHA256 == "" {
					b.Fatalf("%d bytes, %v", n, err)
				}
				return r.Snapshot
			}
			if mode == "snapshot" {
				q.Snapshot = "new"
				q.Snapshot = read()
			}
			b.ReportAllocs()
			for b.Loop() {
				read()
			}
		})
	}
}

func TestReadForHash(t *testing.T) {
	for _, n := range []int64{0, 2, 5, 10} {
		b, err := readForHash(strings.NewReader("hello"), n)
		if err != nil || string(b) != "hello" {
			t.Errorf("advertised %d, got %q, %v", n, b, err)
		}
	}
}

func TestSnapshotExpiredBeforeSweep(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var pool readSnapshots
	token := pool.keep("p", "file", "", info, nil)
	pool.entries[0].expires = time.Now().Add(-time.Second)
	if pool.find("p", "file", token, info) != nil {
		t.Fatal("expired snapshot was returned before sweep")
	}
}
