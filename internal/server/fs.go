package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

const (
	hashLimit = 32 << 20 // whole-file reads up to this size carry a sha256
	editLimit = 16 << 20
	listLimit = 1000
)

// view is the part of the filesystem a request may touch. With a root set,
// os.Root enforces containment at open time, including through symlinks.
type view struct {
	root *os.Root
	base string
}

func (v view) close() {
	if v.root != nil {
		v.root.Close()
	}
}

func (v view) rel(p string) string {
	r, _ := filepath.Rel(v.base, p)
	return r
}

func (v view) openFile(p string, flag int, mode os.FileMode) (*os.File, error) {
	if v.root == nil {
		return os.OpenFile(p, flag, mode)
	}
	return v.root.OpenFile(v.rel(p), flag, mode)
}

func (v view) lstat(p string) (os.FileInfo, error) {
	if v.root == nil {
		return os.Lstat(p)
	}
	return v.root.Lstat(v.rel(p))
}

func (v view) rename(a, b string) error {
	if v.root == nil {
		return rename(a, b)
	}
	return v.root.Rename(v.rel(a), v.rel(b))
}

func (v view) remove(p string) {
	if v.root == nil {
		os.Remove(p)
	} else {
		v.root.Remove(v.rel(p))
	}
}

func (v view) mkdirAll(p string) error {
	if v.root == nil {
		return os.MkdirAll(p, 0o755)
	}
	if r := v.rel(p); r != "." {
		return v.root.MkdirAll(r, 0o755)
	}
	return nil
}

func (v view) chtimes(p string, t time.Time) error {
	if v.root == nil {
		return os.Chtimes(p, t, t)
	}
	return v.root.Chtimes(v.rel(p), t, t)
}

// openView narrows through every path-limited capability in turn, so a grant's
// root is opened inside its issuer's root.
func (a *authz) openView(p string) (view, *wire.Error) {
	v := view{}
	deny := func() (view, *wire.Error) {
		v.close()
		return view{}, wire.Refuse("forbidden", "%s is outside the allowed paths", p)
	}
	for _, c := range a.caps {
		if len(c.Paths) == 0 {
			continue
		}
		var pick string
		for _, r := range c.Paths {
			if r = filepath.Clean(r); filepath.IsAbs(r) && within(r, p) && len(r) > len(pick) {
				pick = r
			}
		}
		if pick == "" {
			return deny()
		}
		if v.root != nil && within(pick, v.base) {
			continue // already narrower
		}
		var next *os.Root
		var err error
		if v.root == nil {
			next, err = os.OpenRoot(pick)
		} else {
			next, err = v.root.OpenRoot(v.rel(pick))
		}
		if err != nil {
			return deny()
		}
		v.close()
		v = view{root: next, base: pick}
	}
	return v, nil
}

func fsErr(err error) *wire.Error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return wire.Refuse("not_found", "%v", err)
	case errors.Is(err, fs.ErrPermission):
		return wire.Refuse("os_denied", "%v", err)
	}
	return wire.Refuse("io_error", "%v", err)
}

func kind(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "file"
	case m.IsDir():
		return "dir"
	case m&fs.ModeSymlink != 0:
		return "symlink"
	}
	return "other"
}

func describe(p string, st os.FileInfo) *wire.FSResult {
	return &wire.FSResult{Path: p, Kind: kind(st.Mode()), Size: st.Size(),
		Mode: st.Mode().String(), MTime: st.ModTime().UnixMilli()}
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (s *Server) fsStat(v view, p string) (*wire.FSResult, *wire.Error) {
	st, err := v.lstat(p)
	if err != nil {
		return nil, fsErr(err)
	}
	return describe(p, st), nil
}

func (s *Server) fsList(v view, p string, offset, limit int64) (*wire.FSResult, *wire.Error) {
	f, err := v.openFile(p, os.O_RDONLY, 0)
	if err != nil {
		return nil, fsErr(err)
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, fsErr(err)
	}
	if limit <= 0 || limit > listLimit {
		limit = listLimit
	}
	r := &wire.FSResult{Path: p, Kind: "dir", Entries: []wire.Entry{}}
	// Sorted so that a truncated listing is stable.
	sortEntries(ents)
	ents = ents[min(max(offset, 0), int64(len(ents))):]
	for i, e := range ents {
		if int64(i) == limit {
			r.More = len(ents) - i
			break
		}
		we := wire.Entry{Name: e.Name(), Kind: kind(e.Type())}
		if st, err := e.Info(); err == nil {
			we.Size, we.MTime, we.Mode = st.Size(), st.ModTime().UnixMilli(), uint32(st.Mode().Perm())
		}
		r.Entries = append(r.Entries, we)
	}
	return r, nil
}

func (s *Server) fsMkdir(v view, p string) (*wire.FSResult, *wire.Error) {
	if err := v.mkdirAll(p); err != nil {
		return nil, fsErr(err)
	}
	return s.fsStat(v, p)
}

// fsRead returns a description and a reader for exactly r.Length bytes.
func (s *Server) fsRead(v view, peer string, q *wire.FSParams) (*wire.FSResult, io.Reader, func(), *wire.Error) {
	// O_NONBLOCK keeps a FIFO from hanging the open.
	f, err := v.openFile(q.Path, os.O_RDONLY|oNonblock, 0)
	if err != nil {
		return nil, nil, nil, fsErr(err)
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, nil, nil, fsErr(err)
		}
		return nil, nil, nil, wire.Refuse("not_a_file", "%s is a %s", q.Path, kind(st.Mode()))
	}
	r := describe(q.Path, st)
	span := func() {
		r.Offset = min(max(q.Offset, 0), r.Size)
		r.Length = r.Size - r.Offset
		if q.Limit > 0 {
			r.Length = min(r.Length, q.Limit)
		}
		r.EOF = r.Offset+r.Length == r.Size
	}
	if q.Snapshot != "" && q.Snapshot != "new" {
		defer f.Close()
		page := s.snapshots.find(peer, q.Path, q.Snapshot, st)
		if page == nil {
			return nil, nil, nil, wire.Refuse("snapshot_unavailable", "snapshot no longer available; start a new read")
		}
		r = describe(q.Path, page.file)
		r.Size, r.SHA256, r.Snapshot = int64(len(page.data)), page.digest, page.token
		span()
		return r, bytes.NewReader(page.data[r.Offset : r.Offset+r.Length]), func() {}, nil
	}
	if r.Size <= hashLimit {
		// The stat size is a hint. Virtual files can report zero and
		// ordinary files can change between stat and read.
		data, err := readForHash(f, max(r.Size, 0))
		f.Close()
		if err != nil {
			return nil, nil, nil, fsErr(err)
		}
		if len(data) > hashLimit {
			return nil, nil, nil, wire.Refuse("too_large", "file grew beyond the read limit; retry the read")
		}
		r.Size, r.SHA256 = int64(len(data)), sha(data)
		if q.Snapshot == "new" {
			r.Snapshot = s.snapshots.keep(peer, q.Path, r.SHA256, st, data)
		}
		span()
		return r, bytes.NewReader(data[r.Offset : r.Offset+r.Length]), func() {}, nil
	}
	if q.Snapshot == "new" {
		f.Close()
		return nil, nil, nil, wire.Refuse("too_large", "snapshots are limited to %d bytes", hashLimit)
	}
	span()
	return r, io.NewSectionReader(f, r.Offset, r.Length), func() { f.Close() }, nil
}

// Read once into an exact-sized allocation in the common case. Probe for
// growth and EOF separately so a full buffer never forces a second copy.
func readForHash(r io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	n, err := io.ReadFull(r, data)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return data[:n], nil
	}
	if err != nil {
		return nil, err
	}
	extra, err := io.ReadAll(io.LimitReader(r, hashLimit+1-size))
	return append(data, extra...), err
}

// staged is a fully written temp file next to its target.
type staged struct {
	v         view
	tmp, path string
	size      int64
	sha       string
}

func (st *staged) discard() { st.v.remove(st.tmp) }

func (s *Server) stage(v view, q *wire.FSParams, body io.Reader) (*staged, *wire.Error) {
	path := q.Path
	if v.root == nil {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real // write through symlinks instead of replacing them
		}
	} else if st, err := v.lstat(path); err == nil && st.Mode()&fs.ModeSymlink != 0 {
		return nil, wire.Refuse("is_symlink", "%s is a symlink; path-limited keys may not write through it", path)
	}
	mode := os.FileMode(q.Mode) & 0o777
	if st, err := v.lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return nil, wire.Refuse("not_a_file", "%s is a %s", path, kind(st.Mode()))
		}
		if mode == 0 {
			mode = st.Mode().Perm()
		}
	}
	if mode == 0 {
		mode = 0o644
	}
	if q.Mkdirs {
		if err := v.mkdirAll(filepath.Dir(path)); err != nil {
			return nil, fsErr(err)
		}
	}
	tmp := filepath.Join(filepath.Dir(path), ".access-"+rand.Text()[:12]+".tmp")
	f, err := v.openFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fsErr(err)
	}
	out := &staged{v: v, tmp: tmp, path: path}
	h := sha256.New()
	out.size, err = io.Copy(io.MultiWriter(f, h), body)
	if err == nil {
		err = chmod(f, mode)
	}
	if err == nil && q.MTime == 0 { // a copy can be made again, and flushing each of many files is slow
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && q.MTime != 0 {
		err = v.chtimes(tmp, time.UnixMilli(q.MTime))
	}
	if err != nil {
		out.discard()
		return nil, fsErr(err)
	}
	out.sha = hex.EncodeToString(h.Sum(nil))
	return out, nil
}

// commit checks the precondition and renames into place. Caller holds fsMu.
func (s *Server) commit(st *staged, q *wire.FSParams) (*wire.FSResult, *wire.Error) {
	if q.IfMatch != "" {
		cur := "absent"
		if f, err := st.v.openFile(st.path, os.O_RDONLY, 0); err == nil {
			h := sha256.New()
			_, err = io.Copy(h, f)
			f.Close()
			if err != nil {
				return nil, fsErr(err)
			}
			cur = hex.EncodeToString(h.Sum(nil))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fsErr(err)
		}
		if cur != q.IfMatch {
			return nil, wire.Refuse("precondition_failed", "%s is now %s, expected %s", st.path, cur, q.IfMatch)
		}
	}
	if err := st.v.rename(st.tmp, st.path); err != nil {
		return nil, fsErr(err)
	}
	return &wire.FSResult{Path: st.path, Kind: "file", Size: st.size, SHA256: st.sha}, nil
}

func (s *Server) fsEdit(v view, q *wire.FSParams) (*wire.FSResult, *wire.Error) {
	if q.Old == "" {
		return nil, wire.Refuse("bad_request", "old must not be empty")
	}
	s.fsMu.Lock()
	defer s.fsMu.Unlock()
	f, err := v.openFile(q.Path, os.O_RDONLY|oNonblock, 0)
	if err != nil {
		return nil, fsErr(err)
	}
	b, err := io.ReadAll(io.LimitReader(f, editLimit+1))
	f.Close()
	if err != nil {
		return nil, fsErr(err)
	}
	if len(b) > editLimit {
		return nil, wire.Refuse("too_large", "fs.edit handles files up to %d bytes", editLimit)
	}
	cur := sha(b)
	if q.IfMatch != "" && q.IfMatch != cur {
		return nil, wire.Refuse("precondition_failed", "%s is now %s, expected %s", q.Path, cur, q.IfMatch)
	}
	n := bytes.Count(b, []byte(q.Old))
	switch {
	case n == 0:
		return nil, wire.Refuse("no_match", "the old text does not occur in %s", q.Path)
	case n > 1 && !q.All:
		return nil, wire.Refuse("ambiguous", "the old text occurs %d times in %s; add context or set all", n, q.Path)
	}
	st, e := s.stage(v, &wire.FSParams{Path: q.Path}, strings.NewReader(strings.ReplaceAll(string(b), q.Old, q.New)))
	if e != nil {
		return nil, e
	}
	// Re-check against what was read, in case another program wrote meanwhile.
	r, e := s.commit(st, &wire.FSParams{IfMatch: cur})
	if e != nil {
		st.discard()
		return nil, e
	}
	r.Replaced = n
	return r, nil
}
