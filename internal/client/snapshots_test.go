package client

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func TestSnapshotPages(t *testing.T) {
	h, c, id := setup(t)
	ctx := ctxT(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("abcdef")
	q := wire.FSParams{Path: path, Limit: 3, Snapshot: "new"}
	var first wire.FSResult
	b, err := c.Fetch(ctx, "fs.read", q, &first, 3)
	if err != nil || string(b) != "abc" || first.Snapshot == "" || first.Snapshot == "new" || first.EOF || first.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("abcdef"))) {
		t.Fatalf("first page %q %+v: %v", b, first, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	write("ABCDEF")
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	q.Offset, q.Snapshot = 3, first.Snapshot
	var last wire.FSResult
	b, err = c.Fetch(ctx, "fs.read", q, &last, 3)
	if err != nil || string(b) != "def" || !last.EOF || last.Snapshot != first.Snapshot || last.SHA256 != first.SHA256 {
		t.Fatalf("pinned page %q %+v: %v", b, last, err)
	}
	var now wire.FSResult
	b, err = c.Fetch(ctx, "fs.read", wire.FSParams{Path: path}, &now, 6)
	if err != nil || string(b) != "ABCDEF" || now.Snapshot != "" || now.SHA256 == first.SHA256 {
		t.Fatalf("fresh read %q %+v: %v", b, now, err)
	}
	wantCode(t, c.WriteFile(ctx, wire.FSParams{Path: path, IfMatch: first.SHA256}, []byte("oops"), nil), "precondition_failed")
	if b, err := os.ReadFile(path); err != nil || string(b) != "ABCDEF" {
		t.Fatalf("stale write: %q %v", b, err)
	}

	other := newID(t)
	h.authorize(full(id), full(other))
	refused := func(client *Client, p wire.FSParams, code string) {
		t.Helper()
		b, err := client.Fetch(ctx, "fs.read", p, new(wire.FSResult), 3)
		wantCode(t, err, code)
		if len(b) != 0 {
			t.Fatal("refused read returned data")
		}
	}
	refused(h.client(other, ""), q, "snapshot_unavailable")
	wantCode(t, c.Call(ctx, "fs.edit", q, 0, nil, nil, nil), "bad_request")
	another := q
	another.Path = filepath.Join(dir, "other")
	if err := os.WriteFile(another.Path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	refused(c, another, "snapshot_unavailable")
	h.authorize(server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"fs.read"}, Paths: []string{t.TempDir()}}})
	refused(c, q, "forbidden")
	h.authorize(full(id))
	if err := c.WriteFile(ctx, wire.FSParams{Path: path}, []byte("new file"), nil); err != nil {
		t.Fatal(err)
	}
	refused(c, q, "snapshot_unavailable")
}

func TestSnapshotSizeLimit(t *testing.T) {
	_, c, _ := setup(t)
	ctx := ctxT(t)
	path := filepath.Join(t.TempDir(), "large")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	q := wire.FSParams{Path: path, Limit: 1, Snapshot: "new"}
	_, err := c.Fetch(ctx, "fs.read", q, new(wire.FSResult), 1)
	wantCode(t, err, "too_large")
	q.Snapshot = ""
	var result wire.FSResult
	if b, err := c.Fetch(ctx, "fs.read", q, &result, 1); err != nil || string(b) != "x" || result.SHA256 != "" {
		t.Fatalf("ordinary range %q %+v %v", b, result, err)
	}
}
