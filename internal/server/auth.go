package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

// AuthEntry is one trusted key in authorized.json.
type AuthEntry struct {
	Key      string    `json:"key"`
	Name     string    `json:"name,omitempty"`
	Caps     wire.Caps `json:"caps"`
	Delegate bool      `json:"delegate,omitempty"` // may sign grants
	Expires  int64     `json:"expires,omitempty"`  // unix seconds

	// From limits the key to these source addresses.
	From []netip.Addr `json:"from,omitempty"`
	// Rule names the tailnet entry that let this key in. That entry decides what
	// the key may do, and removing it shuts the key out.
	Rule string `json:"rule,omitempty"`
	// Blocked keeps a tailnet rule from letting this key or its addresses in again.
	Blocked bool `json:"blocked,omitempty"`
}

// Tailnet as a key lets in every device that Tailscale says belongs to the
// owner of this machine. "tailnet:NAME" lets in one of them.
const Tailnet = "tailnet"

// IsRule reports whether key names devices on the tailnet and not one key.
func IsRule(key string) bool {
	name, ok := strings.CutPrefix(key, Tailnet+":")
	return key == Tailnet || ok && name != ""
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

// locked keeps the server and the command line from undoing each other's changes
// to a file, such as a revoked key.
func locked(path string, change func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock := path + ".lock"
	for n := 0; ; n++ {
		l, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			l.Close()
			break
		}
		if n > 100 {
			return fmt.Errorf("%s is locked: %w", path, err)
		}
		if st, err := os.Stat(lock); err == nil && time.Since(st.ModTime()) > 30*time.Second {
			os.Remove(lock) // its owner died
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer os.Remove(lock)
	return change()
}

// EditAuth changes the key file.
func EditAuth(path string, edit func(*AuthFile) error) error {
	return locked(path, func() error { return editAuth(path, edit) })
}

func editAuth(path string, edit func(*AuthFile) error) error {
	f, err := LoadAuth(path)
	if err != nil {
		return err
	}
	if err := edit(f); err != nil {
		return err
	}
	if f.Keys == nil {
		f.Keys = []AuthEntry{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// find returns the entry for a key, with the rights of the rule it came by.
func (f *AuthFile) find(key string, now time.Time) *AuthEntry {
	for i := range f.Keys {
		e := &f.Keys[i]
		if e.Key != key || e.Blocked || e.Expires != 0 && now.Unix() >= e.Expires {
			continue
		}
		if e.Rule == "" {
			return e
		}
		if !IsRule(e.Rule) || IsRule(e.Key) { // only a key may lean on a rule, and only on a rule
			return nil
		}
		r := f.find(e.Rule, now)
		if r == nil {
			return nil
		}
		x := *r
		x.Key, x.Name, x.From, x.Rule = e.Key, e.Name, e.From, e.Rule
		return &x
	}
	return nil
}

// at reports whether the key may be used from an address.
func (e *AuthEntry) at(from netip.Addr) bool {
	return len(e.From) == 0 || slices.Contains(e.From, from)
}

func (f *AuthFile) blocked(key string, from netip.Addr) bool {
	return slices.ContainsFunc(f.Keys, func(e AuthEntry) bool {
		return e.Blocked && (e.Key == key || slices.Contains(e.From, from))
	})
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
func (s *Server) authorize(peer, grant string, from netip.Addr) (*authz, *wire.Error) {
	f, err := LoadAuth(s.authPath())
	if err != nil {
		s.logf("authorization file: %v", err)
		return nil, wire.Refuse("unauthorized", "authorization file is unreadable on the server")
	}
	now := time.Now()
	if grant == "" {
		e := f.find(peer, now)
		if e == nil || !e.at(from) {
			if _, r := s.welcome(f, peer, from, now); r != nil {
				return nil, wire.Refuse("join", "this host lets in your devices on the tailnet, but has not met this one; send a join request")
			}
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
		return nil, wire.Refuse("unauthorized", "the key that signed this grant may not lend access here; on the host, run access authorize KEY --delegate")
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
