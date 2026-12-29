package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jjalangtry/axs/internal/ident"
	"github.com/jjalangtry/axs/internal/wire"
)

// AuthEntry is one trusted key in authorized.json.
type AuthEntry struct {
	Key      string    `json:"key"`
	Name     string    `json:"name,omitempty"`
	Caps     wire.Caps `json:"caps"`
	Delegate bool      `json:"delegate,omitempty"` // may sign grants
	Expires  int64     `json:"expires,omitempty"`  // unix seconds
}

type AuthFile struct {
	Keys []AuthEntry `json:"keys"`
}

func LoadAuth(path string) (*AuthFile, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &AuthFile{}, nil
	} else if err != nil {
		return nil, err
	}
	var f AuthFile
	if err := ident.StrictJSON(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

func (f *AuthFile) find(key string, now time.Time) *AuthEntry {
	for i := range f.Keys {
		e := &f.Keys[i]
		if e.Key == key && (e.Expires == 0 || now.Unix() < e.Expires) {
			return e
		}
	}
	return nil
}

// authz is the resolved authority behind one request. Every Caps must allow it.
type authz struct {
	peer string // key that made the request; owns the jobs it starts
	name string
	via  string // grant issuer, if any
	caps []wire.Caps
}

// authorize re-reads the file each time, so revocation applies to the next
// request even on an open connection.
func (s *Server) authorize(peer, grant string) (*authz, *wire.Error) {
	f, err := LoadAuth(s.authPath())
	if err != nil {
		s.logf("authorization file: %v", err)
		return nil, wire.Refuse("unauthorized", "authorization file is unreadable on the server")
	}
	now := time.Now()
	if grant == "" {
		e := f.find(peer, now)
		if e == nil {
			return nil, wire.Refuse("unauthorized", "key %s is not authorized on this host", peer)
		}
		return &authz{peer: peer, name: e.Name, caps: []wire.Caps{e.Caps}}, nil
	}
	g, err := ident.VerifyGrant(grant, peer, s.id.Pub, now)
	if err != nil {
		return nil, wire.Refuse("unauthorized", "%v", err)
	}
	e := f.find(g.Iss, now)
	if e == nil || !e.Delegate {
		return nil, wire.Refuse("unauthorized", "the key that signed this grant may not lend access here; on the host, run axs authorize KEY --delegate")
	}
	return &authz{peer: peer, name: e.Name, via: g.Iss, caps: []wire.Caps{e.Caps, g.Caps}}, nil
}

func (a *authz) allowsOp(op string) *wire.Error {
	for _, c := range a.caps {
		if !c.AllowsOp(op) {
			return wire.Refuse("forbidden", "this key may not use %q", op)
		}
	}
	return nil
}

// admin may see jobs started by other keys.
func (a *authz) admin() bool {
	for _, c := range a.caps {
		if !c.AllowsOp("*") || len(c.Exec) > 0 || len(c.Paths) > 0 || len(c.Net) > 0 {
			return false
		}
	}
	return true
}

func (a *authz) allowsExec(p *wire.ExecParams) *wire.Error {
	if e := a.allowsOp("exec"); e != nil {
		return e
	}
	for _, c := range a.caps {
		if !c.AllowsArgv(p.Argv) {
			return wire.Refuse("forbidden", "no exec rule for this key matches %q", p.Argv)
		}
		// PATH, LD_PRELOAD and similar would let a caller redefine an allowed command.
		if len(c.Exec) > 0 && len(p.Env) > 0 {
			return wire.Refuse("forbidden", "a key with exec rules may not set env")
		}
		if len(c.Paths) > 0 {
			real, err := filepath.EvalSymlinks(p.Cwd)
			if err != nil {
				return wire.Refuse("bad_cwd", "%v", err)
			}
			if !withinAny(c.Paths, real) {
				return wire.Refuse("forbidden", "cwd %s is outside the allowed paths", p.Cwd)
			}
		}
	}
	return nil
}

// allowsJob guards typing into a job that is already running. A key whose rules
// got narrower must not keep a shell it could no longer start.
func (a *authz) allowsJob(j *job) *wire.Error {
	if e := a.allowsOp("exec"); e != nil {
		return e
	}
	for _, c := range a.caps {
		if !c.AllowsArgv(j.meta.Argv) {
			return wire.Refuse("forbidden", "no exec rule for this key matches %q", j.meta.Argv)
		}
	}
	return nil
}

func (a *authz) allowsAddr(addr string) *wire.Error {
	for _, c := range a.caps {
		if !c.AllowsAddr(addr) {
			return wire.Refuse("forbidden", "no net rule for this key matches %s", addr)
		}
	}
	return nil
}

func withinAny(roots []string, p string) bool {
	for _, r := range roots {
		if real, err := filepath.EvalSymlinks(r); err == nil {
			r = real
		}
		if within(r, p) {
			return true
		}
	}
	return false
}

// within is lexical; both paths must be absolute and clean.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && filepath.IsLocal(rel)
}
