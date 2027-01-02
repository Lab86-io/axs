package client

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/wire"
)

func write(t *testing.T, p string, b []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, mode); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-time.Hour)
	os.Chtimes(p, then, then)
}

// tree lists every file with its content and time, so two folders can be compared.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	filepath.Walk(dir, func(p string, st os.FileInfo, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(dir, p)
		if st.IsDir() {
			fmt.Fprintln(&b, rel+"/")
			return nil
		}
		c, _ := os.ReadFile(p)
		mode := st.Mode()
		if runtime.GOOS == "windows" {
			mode = 0
		}
		fmt.Fprintln(&b, rel, mode, st.ModTime().UnixMilli(), len(c), sha256.Sum256(c))
		return nil
	})
	return b.String()
}

func TestCopyFolders(t *testing.T) {
	_, c, _ := setup(t)
	src := t.TempDir()
	for i := range 1100 { // more than one page of a listing
		write(t, filepath.Join(src, "many", fmt.Sprintf("f%04d.txt", i)), []byte(fmt.Sprint(i)), 0o644)
	}
	big := make([]byte, 40<<20) // over the size that is hashed in advance
	rand.Read(big)
	write(t, filepath.Join(src, "a", "b", "big.bin"), big, 0o600)
	write(t, filepath.Join(src, "a", "run me.sh"), []byte("#!/bin/sh\n"), 0o755)
	write(t, filepath.Join(src, "a", "empty"), nil, 0o644)
	os.MkdirAll(filepath.Join(src, "a", "nothing"), 0o755)

	base := t.TempDir()
	there, back := filepath.ToSlash(filepath.Join(base, "x", "there")), filepath.Join(base, "back")
	note := func(p string, err error) { t.Errorf("%s: %v", p, err) }
	n := &Copy{Note: note}
	if err := c.Upload(ctxT(t), src, there, n); err != nil {
		t.Fatal(err)
	}
	if tree(t, src) != tree(t, there) {
		t.Fatal("the upload differs")
	}
	if n.Files.Load() != 1103 || n.Same.Load() != 0 || n.Bytes.Load() != n.Total.Load() {
		t.Errorf("%d files, %d same, %d of %d bytes", n.Files.Load(), n.Same.Load(), n.Bytes.Load(), n.Total.Load())
	}
	if err := c.Download(ctxT(t), there, back, &Copy{Note: note}); err != nil {
		t.Fatal(err)
	}
	if tree(t, src) != tree(t, back) {
		t.Fatal("the download differs")
	}
	// Only what changed is sent again.
	write(t, filepath.Join(src, "a", "empty"), []byte("no more"), 0o644)
	for _, again := range []func(*Copy) error{
		func(n *Copy) error { return c.Upload(ctxT(t), src, there, n) },
		func(n *Copy) error { return c.Download(ctxT(t), there, back, n) },
	} {
		n = &Copy{Note: note}
		if err := again(n); err != nil || n.Files.Load() != 1 || n.Same.Load() != 1102 {
			t.Errorf("%v: %d copied, %d same", err, n.Files.Load(), n.Same.Load())
		}
	}
	if tree(t, src) != tree(t, back) {
		t.Error("the second copy differs")
	}
}

func TestCopyLeavesOutWhatItCannot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links and modes work differently there")
	}
	_, c, _ := setup(t)
	src, base := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "ok"), []byte("ok"), 0o644)
	os.Symlink("ok", filepath.Join(src, "link"))
	os.Symlink(".", filepath.Join(src, "loop"))
	os.Symlink("gone", filepath.Join(src, "dangling"))
	var mu sync.Mutex
	var notes []string
	n := &Copy{Note: func(p string, err error) { mu.Lock(); notes = append(notes, filepath.Base(p)); mu.Unlock() }}
	if err := c.Upload(ctxT(t), src, base+"/up", n); err != nil {
		t.Fatal(err)
	}
	if n.Files.Load() != 2 || n.Failed.Load() != 2 {
		t.Errorf("copied %d, failed %v", n.Files.Load(), notes)
	}
	if err := c.Download(ctxT(t), src, base+"/down", n); err != nil {
		t.Fatal(err)
	}
	if n.Files.Load() != 4 || n.Failed.Load() != 4 {
		t.Errorf("copied %d, failed %v", n.Files.Load(), notes)
	}
	if b, _ := os.ReadFile(base + "/down/link"); string(b) != "ok" {
		t.Errorf("link has %q", b)
	}
	if l, _ := filepath.Glob(base + "/*/.access-*"); len(l) > 0 {
		t.Error("left behind:", l)
	}
	if err := c.Download(ctxT(t), src+"/nope", base+"/nope", n); err == nil {
		t.Error("a missing file was copied")
	}
}

// A large file goes on from where a lost connection left it.
func TestDownloadGoesOn(t *testing.T) {
	h, _, id := setup(t)
	r := newMiddlebox(t, h.addr)
	c := New(id, ident.Address{Key: h.key, Addr: r.pc.LocalAddr().String()}, "")
	c.NoTCP = true
	t.Cleanup(c.Close)
	big := make([]byte, 48<<20)
	rand.Read(big)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "big"), big, 0o644)
	n := &Copy{}
	cut := make(chan bool)
	go func() {
		defer close(cut)
		for n.Bytes.Load() < 8<<20 {
			time.Sleep(time.Millisecond)
		}
		c.drop(c.Conn())
	}()
	if err := c.Download(ctxT(t), filepath.ToSlash(filepath.Join(dir, "big")), filepath.Join(dir, "copy"), n); err != nil {
		t.Fatal(err)
	}
	<-cut
	b, _ := os.ReadFile(filepath.Join(dir, "copy"))
	if !bytes.Equal(b, big) {
		t.Fatal("the copy differs")
	}
	if n.Bytes.Load() != int64(len(big)) {
		t.Errorf("%d bytes were sent for a file of %d", n.Bytes.Load(), len(big))
	}
}

// A host must not choose where on this machine a file lands.
func TestDownloadStaysInItsFolder(t *testing.T) {
	bad := []string{"..", "../x", "a/b", "", ".", "/etc/x", "a\x00b"}
	if runtime.GOOS == "windows" {
		bad = append(bad, `..\x`, "NUL", "c:x")
	}
	for _, name := range bad {
		if localName(name) {
			t.Errorf("%q would be written", name)
		}
	}
	if !localName("a b.txt") || !localName(".hidden") {
		t.Error("a harmless name is refused")
	}
}

func TestCopyKeepsToPermissions(t *testing.T) {
	t.Parallel()
	id := newID(t)
	dir := t.TempDir()
	h := startHost(t, server.AuthEntry{Key: id.Pub, Caps: wire.Caps{Ops: []string{"fs.read"}, Paths: []string{dir}}})
	c := h.client(id, "")
	src := filepath.Join(t.TempDir(), "f")
	write(t, src, []byte("x"), 0o644)
	n := &Copy{}
	c.Upload(ctxT(t), src, filepath.ToSlash(dir)+"/f", n)
	if n.Failed.Load() != 1 || n.Files.Load() != 0 {
		t.Error("a key that may only read has written")
	}
	wantCode(t, c.Call(ctxT(t), "fs.mkdir", wire.FSParams{Path: filepath.ToSlash(dir) + "/d"}, 0, nil, nil, nil), "forbidden")
}
