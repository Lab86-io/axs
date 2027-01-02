package server

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

const (
	jobRetention   = 24 * time.Hour // must exceed 2x the freshness window
	DefaultMaxJobs = 256
	maxListed      = 100
	killGrace      = 2 * time.Second
	defaultView    = 8 << 10
	tailPoll       = 15 * time.Millisecond
	watchInterval  = 250 * time.Millisecond
	ptyDrainWindow = 300 * time.Millisecond
)

// jobMeta is persisted, so results and dedupe survive a server restart.
type jobMeta struct {
	Job       string      `json:"job"`
	Peer      string      `json:"peer"`
	Hash      string      `json:"hash"`
	Argv      []string    `json:"argv"`
	Cwd       string      `json:"cwd"`
	State     string      `json:"state"`
	ExitCode  *int        `json:"exit_code,omitempty"`
	Signal    string      `json:"signal,omitempty"`
	Reason    string      `json:"reason,omitempty"`
	PID       int         `json:"pid,omitempty"`
	PTY       bool        `json:"pty,omitempty"`
	StartedAt int64       `json:"started_at"`
	EndedAt   int64       `json:"ended_at,omitempty"`
	StartErr  *wire.Error `json:"start_err,omitempty"`
}

type job struct {
	dir   string
	ready chan struct{} // closed once the start attempt has an outcome
	done  chan struct{} // closed once finished

	// Set before ready closes, then constant.
	proc   *proc
	stdin  io.WriteCloser
	tty    tty
	screen *jobScreen
	token  string // lets programs in this job ask their viewer to show a file

	mu   sync.Mutex
	meta jobMeta
	// Held under mu. Never persist a grant beyond the lifetime of the replay cache.
	observer     string
	observeUntil time.Time
	bump         chan struct{} // closed and replaced when a PTY produces output
}

type jobTable struct {
	mu  sync.Mutex
	dir string
	m   map[string]*job

	// running counts jobs in m that have not finished, including those still
	// starting. It rises only under mu, so launches cannot pass the limit
	// together. It falls without mu, so a job can end while mu is held.
	running atomic.Int64
}

// finish marks a job from startJob as done. Call it exactly once per job. The
// place is free first, so whoever sees the job end can start another.
func (t *jobTable) finish(j *job) {
	t.running.Add(-1)
	close(j.done)
}

func closedChan() chan struct{} { c := make(chan struct{}); close(c); return c }

func loadJobs(dir string) (*jobTable, error) {
	t := &jobTable{dir: dir, m: map[string]*job{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		d := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(filepath.Join(d, "meta.json"))
		if err != nil || !wire.ValidJobID(e.Name()) {
			continue
		}
		j := &job{dir: d, ready: closedChan(), done: closedChan(), bump: make(chan struct{})}
		if json.Unmarshal(b, &j.meta) != nil {
			continue
		}
		if j.meta.State == wire.Running {
			// The exit status went to the previous server process. Say so
			// rather than guess.
			j.meta.State, j.meta.Reason = wire.Unknown, "server_restarted"
			j.meta.EndedAt = time.Now().UnixMilli()
			j.save()
		}
		t.m[j.meta.Job] = j
	}
	t.gc()
	return t, nil
}

func (t *jobTable) gc() {
	t.mu.Lock()
	defer t.mu.Unlock()
	cut := time.Now().Add(-jobRetention).UnixMilli()
	for id, j := range t.m {
		j.mu.Lock()
		old := j.meta.State != wire.Running && j.meta.EndedAt < cut
		j.mu.Unlock()
		if old {
			os.RemoveAll(j.dir)
			delete(t.m, id)
		}
	}
}

func (t *jobTable) get(id string, a *authz) (*job, *wire.Error) {
	t.mu.Lock()
	j := t.m[id]
	t.mu.Unlock()
	if j != nil {
		<-j.ready
		if j.meta.Peer == a.peer || a.admin() {
			return j, nil
		}
	}
	return nil, wire.Refuse("no_such_job", "no job %q is visible to this key", id)
}

// oldestFirst is a min-heap on the start time, which never changes.
type oldestFirst []*job

func (h oldestFirst) Len() int           { return len(h) }
func (h oldestFirst) Less(a, b int) bool { return h[a].meta.StartedAt < h[b].meta.StartedAt }
func (h oldestFirst) Swap(a, b int)      { h[a], h[b] = h[b], h[a] }
func (h *oldestFirst) Push(x any)        { *h = append(*h, x.(*job)) }
func (h *oldestFirst) Pop() any {
	n := len(*h) - 1
	j := (*h)[n]
	*h = (*h)[:n]
	return j
}

// list returns the newest jobs that a may see, newest first. It summarizes
// only those, however long the history is.
func (t *jobTable) list(a *authz) []*wire.JobResult {
	admin := a.admin()
	t.mu.Lock()
	// For an admin every job is visible. For other keys start small.
	count := len(t.m)
	if !admin {
		count = min(count, maxListed)
	}
	js := make([]*job, 0, count)
	for _, j := range t.m {
		if admin || j.meta.Peer == a.peer {
			js = append(js, j)
		}
	}
	t.mu.Unlock()
	// Compact in place. No step writes beyond the job we just read.
	newest := oldestFirst(js[:0])
	for _, j := range js {
		<-j.ready // StartErr is constant from here on
		if j.meta.StartErr != nil {
			continue
		}
		if len(newest) < maxListed {
			newest = append(newest, j)
			if len(newest) == maxListed && len(js) > maxListed {
				heap.Init(&newest)
			}
		} else if j.meta.StartedAt > newest[0].meta.StartedAt {
			newest[0] = j
			heap.Fix(&newest, 0)
		}
	}
	sort.Slice(newest, func(a, b int) bool { return newest[a].meta.StartedAt > newest[b].meta.StartedAt })
	out := make([]*wire.JobResult, len(newest)) // not nil: an empty list is [] in JSON
	for i, j := range newest {
		out[i] = j.summary()
	}
	return out
}

// save writes meta.json atomically. Caller holds j.mu or has sole access.
func (j *job) save() error {
	b, err := json.Marshal(j.meta)
	if err != nil {
		return err
	}
	tmp := filepath.Join(j.dir, "meta.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return rename(tmp, filepath.Join(j.dir, "meta.json"))
}

func (j *job) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// startJob starts p at most once per (peer, request id). A repeat of the same
// request returns the existing job with replayed=true.
func (s *Server) startJob(a *authz, reqID string, raw []byte, p *wire.ExecParams) (j *job, replayed bool, _ *wire.Error) {
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	id := wire.JobID(a.peer, reqID)

	s.jobs.mu.Lock()
	if j := s.jobs.m[id]; j != nil {
		s.jobs.mu.Unlock()
		if j.meta.Hash != hash {
			e := wire.Refuse("id_conflict", "request id was already used with different params")
			return nil, false, e
		}
		<-j.ready
		return j, true, j.meta.StartErr
	}
	if running := s.jobs.running.Load(); running >= int64(s.jobLimit()) {
		s.jobs.mu.Unlock()
		e := wire.Refuse("too_many_jobs", "%d jobs are already running", running)
		e.Retry = "same_id"
		return nil, false, e
	}
	j = &job{
		dir: filepath.Join(s.jobs.dir, id), ready: make(chan struct{}),
		done: make(chan struct{}), bump: make(chan struct{}),
		meta: jobMeta{Job: id, Peer: a.peer, Hash: hash, Argv: p.Argv, Cwd: p.Cwd,
			State: wire.Running, PTY: p.PTY != nil, StartedAt: time.Now().UnixMilli()},
	}
	s.jobs.m[id] = j
	s.jobs.running.Add(1)
	s.jobs.mu.Unlock()

	if e := s.spawn(j, p); e != nil {
		j.mu.Lock()
		j.meta.StartErr, j.meta.State, j.meta.EndedAt = e, "not_started", time.Now().UnixMilli()
		j.save()
		j.mu.Unlock()
		s.jobs.finish(j)
		close(j.ready)
		return nil, false, e
	}
	close(j.ready)
	return j, false, nil
}

// watch enforces the timeout and the spool size limit.
func (s *Server) watch(j *job, timeout time.Duration) {
	var deadline <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	tick := time.NewTicker(watchInterval)
	defer tick.Stop()
	for {
		select {
		case <-j.done:
			return
		case <-deadline:
			j.stop("timeout")
			return
		case <-tick.C:
			if j.screen == nil && j.size("stdout")+j.size("stderr") > s.MaxOutput {
				j.stop("output_limit")
				return
			}
		}
	}
}

// signal targets the job's whole process tree.
func (j *job) signal(sig, reason string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.meta.State != wire.Running || j.proc == nil {
		return false
	}
	if reason != "" && j.meta.Reason == "" {
		j.meta.Reason = reason
	}
	return j.proc.signal(sig)
}

// stop sends SIGTERM, then SIGKILL after a grace period.
func (j *job) stop(reason string) {
	j.signal("SIGTERM", reason)
	select {
	case <-j.done:
	case <-time.After(killGrace):
		j.signal("SIGKILL", reason)
	}
}

func (j *job) size(stream string) int64 {
	st, err := os.Stat(filepath.Join(j.dir, stream))
	if err != nil {
		return 0
	}
	return st.Size()
}

func (j *job) summary() *wire.JobResult {
	j.mu.Lock()
	defer j.mu.Unlock()
	m := j.meta
	end := m.EndedAt
	if end == 0 {
		end = time.Now().UnixMilli()
	}
	r := &wire.JobResult{Job: m.Job, State: m.State, ExitCode: m.ExitCode, Signal: m.Signal,
		Argv: m.Argv, StartedAt: m.StartedAt, DurationMs: end - m.StartedAt, PTY: m.PTY}
	if j.screen != nil && !j.screen.gone.Load() {
		r.Screen, r.Viewers, r.Title = true, int(j.screen.viewers.Load()), j.screen.host.Title()
	}
	if m.State != wire.Running && m.State != wire.Exited {
		r.Reason = m.Reason
	} else if m.State == wire.Exited && m.Reason != "" {
		r.Reason = m.Reason // e.g. handled SIGTERM from a timeout and exited
	}
	return r
}

func (j *job) result(v wire.View) (*wire.JobResult, error) {
	head, tail := v.Head, v.Tail
	if head <= 0 && tail <= 0 {
		head, tail = defaultView, defaultView
	}
	head = min(max(head, 0), wire.MaxView)
	tail = min(max(tail, 0), wire.MaxView-head)
	r := j.summary()
	r.Argv = nil // the caller just sent it
	var err error
	if r.Stdout, err = j.output("stdout", head, tail); err != nil {
		return nil, err
	}
	r.Stderr, err = j.output("stderr", head, tail)
	if v.Clean && err == nil {
		r.Stdout.Clean()
		r.Stderr.Clean()
	}
	return r, err
}

func (j *job) output(stream string, head, tail int) (*wire.Output, error) {
	f, err := os.Open(filepath.Join(j.dir, stream))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if size <= int64(head+tail) {
		head, tail = int(size), 0
	}
	h, t := make([]byte, head), make([]byte, tail)
	if _, err := f.ReadAt(h, 0); err != nil && !(errors.Is(err, io.EOF) && size == int64(head)) {
		return nil, err
	}
	if _, err := f.ReadAt(t, size-int64(tail)); tail > 0 && err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return wire.MakeOutput(size, h, t), nil
}

// wait returns when the job finishes, waitMs passes, or gone closes.
func (j *job) wait(waitMs int64, gone <-chan struct{}) {
	var t <-chan time.Time
	if waitMs > 0 {
		tm := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
		defer tm.Stop()
		t = tm.C
	}
	select {
	case <-j.done:
	case <-t:
	case <-gone:
	}
}

// follow streams output from the given offsets until the job finishes.
func (j *job) follow(w io.Writer, offOut, offErr int64, gone <-chan struct{}) error {
	type src struct {
		f   *os.File
		off int64
		typ byte
	}
	var srcs []*src
	for _, x := range []struct {
		n   string
		off int64
		t   byte
	}{{"stdout", offOut, wire.FStdout}, {"stderr", offErr, wire.FStderr}} {
		f, err := os.Open(filepath.Join(j.dir, x.n))
		if err != nil {
			return err
		}
		defer f.Close()
		srcs = append(srcs, &src{f, x.off, x.t})
	}
	buf := make([]byte, 64<<10)
	for {
		// Sample these before reading, so nothing written in between is missed.
		fin := j.finished()
		j.mu.Lock()
		bump := j.bump
		j.mu.Unlock()
		moved := false
		for _, s := range srcs {
			n, err := s.f.ReadAt(buf, s.off)
			if n > 0 {
				if err := wire.WriteFrame(w, s.typ, buf[:n]); err != nil {
					return err
				}
				s.off += int64(n)
				moved = true
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
		}
		if moved {
			continue
		}
		if fin {
			return nil
		}
		select {
		case <-j.done:
		case <-bump:
		case <-time.After(tailPoll):
		case <-gone:
			return errors.New("client gone")
		}
	}
}
