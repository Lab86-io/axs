package server

import (
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

func (s *Server) share(r reply, a *authz, req *wire.Request, p wire.ShareParams) *wire.Error {
	key, err := ident.Parse(p.Reader)
	if err != nil || ident.Format(key) != p.Reader {
		return wire.Refuse("bad_request", "reader must be a public key from access id")
	}
	grant := req.Op == "job.share"
	if grant && (p.TTLms < 1000 || p.TTLms > 86400000) || !grant && p.TTLms != 0 {
		return wire.Refuse("bad_request", "share requires a ttl_ms of 1000 to 86400000; omit it for unshare")
	}
	j, e := s.jobs.get(p.Job, a)
	if e != nil {
		return e
	}
	if j.meta.StartErr != nil {
		return j.meta.StartErr
	}
	v, e := s.ops.do(a.peer, req, func() (any, *wire.Error) {
		j.mu.Lock()
		defer j.mu.Unlock()
		result := wire.ShareResult{Job: p.Job}
		if grant {
			j.observer = p.Reader
			j.observeUntil = time.Now().Add(time.Duration(p.TTLms) * time.Millisecond)
			result.ExpiresAt = j.observeUntil.UnixMilli()
		} else if j.observer == p.Reader {
			j.observer, j.observeUntil = "", time.Time{}
		}
		return result, nil
	})
	if e != nil {
		return e
	}
	r.event("result", v)
	return nil
}

func (j *job) visibleTo(peer string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.observer == peer && time.Now().Before(j.observeUntil)
}

// Keep observer authorization separate from jobTable.get. That path allows
// signals, interactive attachment and other operations that can change a job.
func (s *Server) observe(r reply, a *authz, id string) *wire.Error {
	s.jobs.mu.Lock()
	j := s.jobs.m[id]
	s.jobs.mu.Unlock()
	missing := wire.Refuse("no_such_job", "no job %q is shared with this key", id)
	if j == nil || !j.visibleTo(a.peer) {
		return missing
	}
	result, err := j.result(wire.View{Clean: true})
	if err != nil {
		return wire.Refuse("internal", "could not read job output")
	}
	result.Title = ""
	if !j.visibleTo(a.peer) {
		return missing
	}
	r.event("result", result)
	return nil
}
