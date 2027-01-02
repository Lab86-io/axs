package server

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"

	"github.com/Lab86-io/access/internal/wire"
)

// This file uses nothing newer than v0.5.2, so the same benchmarks can run on
// older code for a comparison.

// listAll is how v0.5.2 listed jobs: summarize everything, sort, cut. The tests
// take it as the reference.
func listAll(t *jobTable, a *authz) []*wire.JobResult {
	t.mu.Lock()
	var js []*job
	for _, j := range t.m {
		if j.meta.Peer == a.peer || a.admin() {
			js = append(js, j)
		}
	}
	t.mu.Unlock()
	out := []*wire.JobResult{}
	for _, j := range js {
		<-j.ready
		if r := j.summary(); j.meta.StartErr == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].StartedAt > out[b].StartedAt })
	if len(out) > 100 {
		out = out[:100]
	}
	return out
}

// limited is a key that sees only its own jobs.
func limited(peer string) *authz {
	return &authz{peer: peer, caps: []wire.Caps{{Ops: []string{"exec"}}}}
}

// addHistory puts n finished jobs in t. If mixed, some belong to another key
// and some never started.
func addHistory(t *jobTable, n int, mixed bool) {
	for i := range n {
		code, at := i%8, int64(1_700_000_000_000+i*1000)
		m := jobMeta{Job: fmt.Sprintf("old%d", i), Peer: "a", State: wire.Exited, ExitCode: &code,
			Argv: []string{"go", "test", "./..."}, StartedAt: at, EndedAt: at + 99}
		if mixed && i%3 == 0 {
			m.Peer = "b"
		}
		if mixed && i%7 == 0 {
			m.State, m.ExitCode, m.StartErr = "not_started", nil, wire.Refuse("not_found", "gone")
		}
		t.m[m.Job] = &job{ready: closedChan(), done: closedChan(), bump: make(chan struct{}), meta: m}
	}
}

// BenchmarkJobList is the cost of a job.list answer without the network.
func BenchmarkJobList(b *testing.B) {
	for _, n := range []int{10, 100, 1000, 10000} {
		t := &jobTable{m: map[string]*job{}}
		addHistory(t, n, false)
		for _, v := range []struct {
			name string
			list func(*jobTable, *authz) []*wire.JobResult
		}{{"all", listAll}, {"list", (*jobTable).list}} {
			b.Run(fmt.Sprintf("jobs=%d/%s", n, v.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := json.Marshal(v.list(t, limited("a"))); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkLaunch is the cost of startJob with a real process, up to the point
// where the client would hear "started".
func BenchmarkLaunch(b *testing.B) {
	if _, err := exec.LookPath("true"); err != nil {
		b.Skip("no true in PATH")
	}
	for _, n := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("jobs=%d", n), func(b *testing.B) {
			s := &Server{MaxOutput: 1 << 30, quiet: true, env: os.Environ(),
				jobs: &jobTable{dir: b.TempDir(), m: map[string]*job{}}}
			addHistory(s.jobs, n, false)
			p := &wire.ExecParams{Argv: []string{"true"}, Cwd: b.TempDir()}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				j, _, e := s.startJob(limited("a"), fmt.Sprint(i), nil, p)
				if e != nil {
					b.Fatal(e)
				}
				b.StopTimer() // keep the history at n
				<-j.done
				s.jobs.mu.Lock()
				delete(s.jobs.m, j.meta.Job)
				s.jobs.mu.Unlock()
				os.RemoveAll(j.dir)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkAdmission is the part of a launch that depends on the history. The
// job directory cannot be made, so no process starts.
func BenchmarkAdmission(b *testing.B) {
	for _, n := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("jobs=%d", n), func(b *testing.B) {
			file := filepath.Join(b.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				b.Fatal(err)
			}
			s := &Server{jobs: &jobTable{dir: file, m: map[string]*job{}}}
			addHistory(s.jobs, n, false)
			a, p := limited("a"), &wire.ExecParams{}
			id := wire.JobID("a", "x")
			for b.Loop() {
				if _, _, e := s.startJob(a, "x", nil, p); e == nil {
					b.Fatal("the job started")
				}
				delete(s.jobs.m, id)
			}
		})
	}
}
