package server

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/wire"
)

func TestListIsTheNewestOfAll(t *testing.T) {
	for _, n := range []int{0, 1, 99, 100, 101, 250, 3000} {
		for _, mixed := range []bool{false, true} {
			jobs := &jobTable{m: map[string]*job{}}
			addHistory(jobs, n, mixed)
			for name, a := range map[string]*authz{"owner": limited("a"), "other": limited("b"), "admin": {peer: "c"}} {
				if got, want := jobs.list(a), listAll(jobs, a); !reflect.DeepEqual(got, want) {
					t.Errorf("%d jobs, mixed %v, %s: got %d jobs that differ from the %d expected", n, mixed, name, len(got), len(want))
				}
			}
		}
	}
}

func TestListWithEqualTimes(t *testing.T) {
	jobs := &jobTable{m: map[string]*job{}}
	addHistory(jobs, 300, false)
	for _, j := range jobs.m {
		j.meta.StartedAt -= j.meta.StartedAt % 40_000 // 40 jobs share each time
	}
	got, want := jobs.list(limited("a")), listAll(jobs, limited("a"))
	if len(got) != len(want) {
		t.Fatalf("got %d jobs, want %d", len(got), len(want))
	}
	seen := map[string]bool{}
	for i, r := range got {
		if r.StartedAt != want[i].StartedAt || seen[r.Job] {
			t.Errorf("entry %d: job %s from %d, want one from %d", i, r.Job, r.StartedAt, want[i].StartedAt)
		}
		seen[r.Job] = true
	}
}

func TestEmptyListIsAnArray(t *testing.T) {
	b, err := json.Marshal((&jobTable{}).list(limited("a")))
	if err != nil || string(b) != "[]" {
		t.Errorf("got %s, %v", b, err)
	}
}

// A list waits for jobs that are starting, but only for those its key may see.
func TestListWaitsForStarts(t *testing.T) {
	for _, fails := range []bool{false, true} {
		jobs := &jobTable{m: map[string]*job{}}
		addHistory(jobs, 150, false)
		j := &job{ready: make(chan struct{}), done: make(chan struct{}),
			meta: jobMeta{Job: "new", Peer: "a", State: wire.Running, StartedAt: time.Now().UnixMilli()}}
		jobs.m["new"] = j
		if l := jobs.list(limited("b")); len(l) != 0 {
			t.Fatalf("another key sees %d jobs", len(l))
		}
		got := make(chan []*wire.JobResult, 1)
		go func() { got <- jobs.list(limited("a")) }()
		select {
		case <-got:
			t.Fatal("the list did not wait")
		case <-time.After(50 * time.Millisecond):
		}
		if fails {
			j.mu.Lock()
			j.meta.StartErr, j.meta.State = wire.Refuse("not_found", "gone"), "not_started"
			j.mu.Unlock()
		}
		close(j.ready)
		l := <-got
		if len(l) != 100 || (l[0].Job == "new") == fails {
			t.Errorf("start fails %v: got %d jobs, first %s", fails, len(l), l[0].Job)
		}
	}
}

// TestHold is not a test. It is the program that the jobs below run.
func TestHold(t *testing.T) {
	if os.Getenv("AXS_TEST_HOLD") == "" {
		t.Skip("only for other tests")
	}
	io.Copy(io.Discard, os.Stdin)
}

func jobServer(t *testing.T) (*Server, *wire.ExecParams) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := loadJobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{MaxOutput: 1 << 30, quiet: true, env: os.Environ(), jobs: jobs}
	t.Cleanup(func() { // before the directory goes away
		for _, j := range jobs.m {
			if j.stdin != nil {
				j.stdin.Close()
			}
			<-j.done
		}
	})
	return s, &wire.ExecParams{Argv: []string{exe, "-test.run=^TestHold$"}, Cwd: t.TempDir(), Stdin: true,
		Env: map[string]string{"AXS_TEST_HOLD": "1"}}
}

// counted checks the counter against a scan, which is what it replaced.
func counted(t *testing.T, s *Server, want int64) {
	t.Helper()
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	var scan int64
	for _, j := range s.jobs.m {
		if !j.finished() {
			scan++
		}
	}
	if got := s.jobs.running.Load(); got != want || scan != want {
		t.Errorf("counter says %d jobs run, a scan %d, want %d", got, scan, want)
	}
}

func TestRunningJobIsListedLive(t *testing.T) {
	s, p := jobServer(t)
	a := limited("a")
	j, _, e := s.startJob(a, "1", nil, p)
	if e != nil {
		t.Fatal(e)
	}
	one := s.jobs.list(a)
	time.Sleep(20 * time.Millisecond)
	two := s.jobs.list(a)
	if len(one) != 1 || len(two) != 1 || two[0].State != wire.Running || two[0].DurationMs <= one[0].DurationMs {
		t.Fatalf("got %+v, then %+v", one, two)
	}
	j.stdin.Close()
	<-j.done
	if l := s.jobs.list(a); len(l) != 1 || l[0].State != wire.Exited || l[0].ExitCode == nil || *l[0].ExitCode != 0 {
		t.Errorf("after its end: %+v", l)
	}
}

func TestRepeatsCountOnce(t *testing.T) {
	s, p := jobServer(t)
	a := limited("a")
	var fresh atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, replayed, e := s.startJob(a, "1", []byte("x"), p)
			if e != nil {
				t.Error(e)
			}
			if !replayed {
				fresh.Add(1)
			}
		})
	}
	wg.Wait()
	if fresh.Load() != 1 {
		t.Errorf("started %d times", fresh.Load())
	}
	if _, _, e := s.startJob(a, "1", []byte("y"), p); e == nil || e.Code != "id_conflict" {
		t.Errorf("other params: %v", e)
	}
	counted(t, s, 1)
	j, _, _ := s.startJob(a, "1", []byte("x"), p)
	j.stdin.Close()
	<-j.done
	if _, replayed, e := s.startJob(a, "1", []byte("x"), p); !replayed || e != nil {
		t.Errorf("repeat after the end: replayed %v, %v", replayed, e)
	}
	counted(t, s, 0)
}

func TestFailedStartsFreeTheirPlace(t *testing.T) {
	s, p := jobServer(t)
	a := limited("a")
	badCwd, noProgram := *p, *p
	badCwd.Cwd = filepath.Join(p.Cwd, "missing")
	noProgram.Argv = []string{"axs-no-such-program"}
	for want, p := range map[string]*wire.ExecParams{"bad_cwd": &badCwd, "not_found": &noProgram} {
		for _, again := range []bool{false, true} {
			if _, replayed, e := s.startJob(a, want, nil, p); e == nil || e.Code != want || replayed != again {
				t.Errorf("want %s, replayed %v: got %v, %v", want, again, e, replayed)
			}
			counted(t, s, 0)
		}
	}
}

func TestLimitHoldsForLaunchesAtOnce(t *testing.T) {
	s, p := jobServer(t)
	a := limited("a")
	const free = 3
	s.jobs.running.Store(maxRunning - free) // as if that many others ran
	var mu sync.Mutex
	var started []*job
	var refused string
	var wg sync.WaitGroup
	for i := range 12 {
		id := fmt.Sprint(i)
		wg.Go(func() {
			j, _, e := s.startJob(a, id, nil, p)
			mu.Lock()
			defer mu.Unlock()
			if e == nil {
				started = append(started, j)
			} else if refused = id; e.Code != "too_many_jobs" || e.Retry != "same_id" {
				t.Errorf("refused with %+v", e)
			}
		})
	}
	wg.Wait()
	if len(started) != free {
		t.Fatalf("%d jobs started in %d places", len(started), free)
	}
	// A full table still answers for the jobs it has.
	for i := range 12 {
		id := fmt.Sprint(i)
		if wire.JobID("a", id) == started[0].meta.Job {
			if j, replayed, e := s.startJob(a, id, nil, p); j != started[0] || !replayed || e != nil {
				t.Errorf("repeat at the limit: replayed %v, %v", replayed, e)
			}
		}
	}
	// Whoever sees a job end can use its place at once, with the same id.
	started[0].stdin.Close()
	<-started[0].done
	if _, _, e := s.startJob(a, refused, nil, p); e != nil {
		t.Errorf("after a job ended: %v", e)
	}
	if got := s.jobs.running.Load(); got != maxRunning {
		t.Errorf("counter says %d, want %d", got, maxRunning)
	}
}

// After a restart, jobs of the earlier server no longer count.
func TestRestartCountsFromZero(t *testing.T) {
	dir := t.TempDir()
	id := wire.JobID("a", "1")
	j := &job{dir: filepath.Join(dir, id), meta: jobMeta{Job: id, Peer: "a", State: wire.Running, StartedAt: time.Now().UnixMilli()}}
	if err := os.Mkdir(j.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := j.save(); err != nil {
		t.Fatal(err)
	}
	jobs, err := loadJobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	counted(t, &Server{jobs: jobs}, 0)
	if l := jobs.list(limited("a")); len(l) != 1 || l[0].State != wire.Unknown || l[0].Reason != "server_restarted" {
		t.Errorf("got %+v", l)
	}
}
