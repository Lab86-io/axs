package client

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

const (
	copyFiles = 256      // at once, since each small file costs a round trip
	copyBytes = 64 << 20 // of them under way, since the host may hold them in memory
	copyLists = 32       // folders being read at once
)

// Copy counts what one or more copies did. Read it at any time.
type Copy struct {
	Files, Same, Failed atomic.Int64
	Bytes, Total        atomic.Int64
	// Note hears about each file that was not copied, from any goroutine.
	Note func(path string, err error)
}

func (n *Copy) skip(path string, err error) {
	n.Failed.Add(1)
	if n.Note != nil {
		n.Note(path, err)
	}
}

// copier runs the parts of one copy at once. An error that would hit every file
// ends it, any other only leaves out its file.
type copier struct {
	c      *Client
	n      *Copy
	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
	lists  chan struct{}

	mu    sync.Mutex
	cond  *sync.Cond
	files int
	bytes int64
}

func (c *Client) copier(ctx context.Context, n *Copy) *copier {
	k := &copier{c: c, n: n, lists: make(chan struct{}, copyLists)}
	k.ctx, k.cancel = context.WithCancelCause(ctx)
	k.cond = sync.NewCond(&k.mu)
	context.AfterFunc(k.ctx, func() { k.mu.Lock(); k.cond.Broadcast(); k.mu.Unlock() })
	return k
}

func (k *copier) wait() error {
	k.wg.Wait()
	err := context.Cause(k.ctx)
	k.cancel(nil)
	return err
}

func (k *copier) failed(path string, err error) {
	var we *wire.Error
	if errors.As(err, &we) {
		switch we.Code {
		case "unreachable", "connection_lost", "unauthorized", "host_key_mismatch", "stale", "unknown_op", "bad_version":
			k.cancel(err)
			return
		case "bad_request":
			if strings.Contains(we.Message, "unknown field") {
				k.cancel(wire.Refuse("bad_version", "the access on that machine is too old for this; update it there"))
				return
			}
		}
	}
	if k.ctx.Err() == nil {
		k.n.skip(path, err)
	}
}

// file runs do once there is room for size more bytes.
func (k *copier) file(name string, size int64, do func() error) {
	k.n.Total.Add(size)
	cost := min(size, copyBytes)
	k.mu.Lock()
	for k.ctx.Err() == nil && (k.files >= copyFiles || k.files > 0 && k.bytes+cost > copyBytes) {
		k.cond.Wait()
	}
	k.files, k.bytes = k.files+1, k.bytes+cost
	k.mu.Unlock()
	k.wg.Go(func() {
		defer func() {
			k.mu.Lock()
			k.files, k.bytes = k.files-1, k.bytes-cost
			k.cond.Broadcast()
			k.mu.Unlock()
		}()
		if k.ctx.Err() != nil {
			return
		}
		if err := do(); err != nil {
			k.failed(name, err)
		} else {
			k.n.Files.Add(1)
		}
	})
}

// folder runs do, which reads one folder and starts what it finds there.
func (k *copier) folder(name string, do func() error) {
	k.wg.Go(func() {
		select {
		case k.lists <- struct{}{}:
			defer func() { <-k.lists }()
		case <-k.ctx.Done():
			return
		}
		if err := do(); err != nil {
			k.failed(name, err)
		}
	})
}

// List returns everything in a folder on the host.
func (c *Client) List(ctx context.Context, dir string) ([]wire.Entry, error) {
	var all []wire.Entry
	for {
		var r wire.FSResult
		if err := c.Call(ctx, "fs.list", wire.FSParams{Path: dir, Offset: int64(len(all))}, 0, nil, &r, nil); err != nil {
			return nil, err
		}
		if all = append(all, r.Entries...); r.More == 0 || len(r.Entries) == 0 {
			return all, nil
		}
	}
}

// IsDir reports whether a path on the host is a folder, or a link to one.
func (c *Client) IsDir(ctx context.Context, p string) (bool, error) {
	var r wire.FSResult
	err := c.Call(ctx, "fs.stat", wire.FSParams{Path: p}, 0, nil, &r, nil)
	var we *wire.Error
	if errors.As(err, &we) && we.Code == "not_found" {
		return false, nil
	}
	if err == nil && r.Kind == "symlink" {
		return c.Call(ctx, "fs.list", wire.FSParams{Path: p, Limit: 1}, 0, nil, nil, nil) == nil, nil
	}
	return r.Kind == "dir", err
}

// same is how rsync decides too: a file with this size and time was copied before.
func same(size, mtime, size2, mtime2 int64) bool { return size == size2 && mtime == mtime2 }

// Upload copies a file or a folder to exactly the path to on the host.
func (c *Client) Upload(ctx context.Context, from, to string, n *Copy) error {
	st, err := os.Stat(from)
	if err != nil {
		return err
	}
	k := c.copier(ctx, n)
	if st.IsDir() {
		k.sendDir(from, to, true)
	} else if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file or folder", from)
	} else {
		var r wire.FSResult
		if c.Call(ctx, "fs.stat", wire.FSParams{Path: to}, 0, nil, &r, nil) == nil && r.Kind == "file" && same(r.Size, r.MTime, st.Size(), st.ModTime().UnixMilli()) {
			n.Same.Add(1)
		} else {
			k.send(from, to, st)
		}
	}
	return k.wait()
}

// sendDir copies one folder. exists is false if its parent was not on the host.
func (k *copier) sendDir(from, to string, exists bool) {
	k.folder(from, func() error {
		ents, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		there := map[string]wire.Entry{}
		if exists {
			l, err := k.c.List(k.ctx, to)
			var we *wire.Error
			if errors.As(err, &we) && we.Code == "not_found" {
				exists = false
			} else if err != nil {
				return err
			}
			for _, e := range l {
				there[e.Name] = e
			}
		}
		if len(ents) == 0 && !exists {
			return k.c.Call(k.ctx, "fs.mkdir", wire.FSParams{Path: to}, 0, nil, nil, nil)
		}
		for _, e := range ents {
			p, q := filepath.Join(from, e.Name()), path.Join(to, e.Name())
			st, err := os.Stat(p) // follows links
			switch {
			case err != nil:
				k.failed(p, err)
			case st.IsDir() && e.Type()&os.ModeSymlink != 0:
				k.failed(p, errors.New("a link to a folder, which may lead back here"))
			case st.IsDir():
				_, ok := there[e.Name()]
				k.sendDir(p, q, exists && ok)
			case !st.Mode().IsRegular():
				k.failed(p, errors.New("not a file"))
			default:
				if o, ok := there[e.Name()]; ok && o.Kind == "file" && same(o.Size, o.MTime, st.Size(), st.ModTime().UnixMilli()) {
					k.n.Same.Add(1)
				} else {
					k.send(p, q, st)
				}
			}
		}
		return nil
	})
}

// counting adds what passes through to the total and to a hash.
type counting struct {
	r io.Reader
	n *Copy
	h hash.Hash
	c int64
}

func (r *counting) Read(b []byte) (int, error) {
	n, err := r.r.Read(b)
	r.h.Write(b[:n])
	r.c += int64(n)
	r.n.Bytes.Add(int64(n))
	return n, err
}

func (k *copier) send(from, to string, st os.FileInfo) {
	k.file(from, st.Size(), func() error {
		f, err := os.Open(from)
		if err != nil {
			return err
		}
		defer f.Close()
		p := wire.FSParams{Path: to, Size: st.Size(), MTime: st.ModTime().UnixMilli(), Mkdirs: true}
		if runtime.GOOS != "windows" { // which has no such bits
			p.Mode = uint32(st.Mode().Perm())
		}
		var last *counting
		var r wire.FSResult
		err = k.c.Call(k.ctx, "fs.write", p, wire.FData, func() io.Reader {
			if last != nil { // starting over after a lost connection
				k.n.Bytes.Add(-last.c)
			}
			f.Seek(0, io.SeekStart)
			last = &counting{r: io.LimitReader(f, st.Size()), n: k.n, h: sha256.New()}
			return last
		}, &r, nil)
		if err == nil && r.SHA256 != hex.EncodeToString(last.h.Sum(nil)) {
			err = errors.New("it arrived changed")
		}
		return err
	})
}

// Download copies a file or a folder from the host to exactly the path to.
func (c *Client) Download(ctx context.Context, from, to string, n *Copy) error {
	dir, err := c.IsDir(ctx, from)
	if err != nil {
		return err
	}
	k := c.copier(ctx, n)
	if dir {
		k.fetchDir(from, to)
	} else {
		var r wire.FSResult
		if err := c.Call(ctx, "fs.stat", wire.FSParams{Path: from}, 0, nil, &r, nil); err != nil {
			return err
		}
		k.fetch(from, to, wire.Entry{Kind: r.Kind, Size: r.Size, MTime: r.MTime, Mode: modeBits(r.Mode)})
	}
	return k.wait()
}

// modeBits reads the bits from the way Go writes a mode, such as -rwxr-xr-x.
func modeBits(s string) (m uint32) {
	if len(s) < 9 {
		return 0
	}
	for _, r := range s[len(s)-9:] {
		if m <<= 1; r != '-' {
			m |= 1
		}
	}
	return m
}

// localName reports whether a name that the host picked stays in the folder it
// is put in.
func localName(s string) bool {
	return s != "." && !strings.ContainsAny(s, "/\x00") && filepath.IsLocal(s) && filepath.Base(s) == s
}

func (k *copier) fetchDir(from, to string) {
	k.folder(from, func() error {
		if err := os.MkdirAll(to, 0o755); err != nil {
			return err
		}
		l, err := k.c.List(k.ctx, from)
		if err != nil {
			return err
		}
		for _, e := range l {
			p := path.Join(from, e.Name)
			if !localName(e.Name) {
				k.failed(p, errors.New("this name is not possible here"))
				continue
			}
			q := filepath.Join(to, e.Name)
			switch e.Kind {
			case "dir":
				k.fetchDir(p, q)
			case "file", "symlink":
				k.fetch(p, q, e)
			default:
				k.failed(p, errors.New("not a file"))
			}
		}
		return nil
	})
}

func (k *copier) fetch(from, to string, e wire.Entry) {
	if st, err := os.Stat(to); err == nil && e.Kind == "file" && st.Mode().IsRegular() && same(st.Size(), st.ModTime().UnixMilli(), e.Size, e.MTime) {
		k.n.Same.Add(1)
		return
	}
	size := e.Size
	if e.Kind != "file" { // the size is that of the link
		size = 0
	}
	k.file(from, size, func() error {
		f, err := os.CreateTemp(filepath.Dir(to), ".access-*.tmp")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name()) // a no-op once renamed
		defer f.Close()
		var first, r wire.FSResult
		var got int64
		h := sha256.New()
		b := bufio.NewWriterSize(f, 256<<10)
		w := writer(func(p []byte) (int, error) {
			h.Write(p)
			got += int64(len(p))
			k.n.Bytes.Add(int64(len(p)))
			return b.Write(p)
		})
		for tries := 0; ; tries++ {
			r = wire.FSResult{}
			at := got
			err := k.c.Call(k.ctx, "fs.read", wire.FSParams{Path: from, Offset: at}, 0, nil, &r, w)
			if at == 0 {
				first = r
			} else if r.Path != "" && !same(r.Size, r.MTime, first.Size, first.MTime) {
				return errors.New("it changed while it was copied")
			}
			var we *wire.Error
			if errors.As(err, &we) && we.Code == "body_interrupted" && (got > at || tries < 5) {
				continue // from where it broke off
			}
			if errors.As(err, &we) && we.Code == "not_a_file" && e.Kind == "symlink" {
				return errors.New("a link to a folder, which may lead back here")
			}
			if err != nil {
				return err
			}
			break
		}
		if got != first.Size || first.SHA256 != "" && first.SHA256 != hex.EncodeToString(h.Sum(nil)) {
			return errors.New("it arrived changed")
		}
		if err := b.Flush(); err != nil {
			return err
		}
		mode := os.FileMode(modeBits(first.Mode)) &^ 0o022 // only the owner may write
		if mode == 0 {
			mode = 0o644
		}
		if runtime.GOOS != "windows" {
			if err := f.Chmod(mode); err != nil {
				return err
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
		t := time.UnixMilli(first.MTime)
		if err := os.Chtimes(f.Name(), t, t); err != nil {
			return err
		}
		return os.Rename(f.Name(), to)
	})
}

type writer func([]byte) (int, error)

func (w writer) Write(b []byte) (int, error) { return w(b) }
