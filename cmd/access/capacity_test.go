package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

func TestCapacityRanking(t *testing.T) {
	normal, hot, busy := 0.15, 4.2, 2.2
	free := int64(1024)
	base := wire.Capacity{OS: "linux", Arch: "amd64", CPUs: 4, MaxJobs: 4, Load1m: &normal, MemoryAvailableMiB: &free}
	filter := capacityFilter{OS: "linux", Arch: "amd64", MinMemoryMiB: 1024}
	for _, tc := range []struct {
		status string
		change func(*wire.Capacity)
	}{
		{"ready", func(c *wire.Capacity) {}},
		{"memory_unknown", func(c *wire.Capacity) { c.MemoryAvailableMiB = nil }},
		{"low_memory", func(c *wire.Capacity) { c.MemoryAvailableMiB = new(int64) }},
		{"memory_pressure", func(c *wire.Capacity) { c.MemoryPressure = "warning" }},
		{"memory_pressure", func(c *wire.Capacity) { c.MemoryPressure = "critical" }},
		{"incompatible", func(c *wire.Capacity) { c.Arch = "arm64" }},
		{"incompatible", func(c *wire.Capacity) { c.OS = "darwin" }},
		{"high_load", func(c *wire.Capacity) { c.Load1m = &hot }},
		{"full", func(c *wire.Capacity) { c.RunningJobs = 4 }},
		{"bad_response", func(c *wire.Capacity) { c.RunningJobs = 5 }},
		{"bad_response", func(c *wire.Capacity) { c.CPUs = 0 }},
	} {
		c := base
		tc.change(&c)
		if got := filter.status(c); got != tc.status {
			t.Errorf("got %s, want %s", got, tc.status)
		}
	}
	check := func(want string, hosts ...hostCapacity) {
		t.Helper()
		r := capacityReport{Hosts: hosts}
		r.recommend()
		if r.Recommended != want {
			t.Errorf("got %q want %q", r.Recommended, want)
		}
	}
	row := func(name string, jobs int, load *float64) hostCapacity {
		c := base
		c.RunningJobs, c.Load1m = jobs, load
		return hostCapacity{Host: name, Capacity: &c, Status: filter.status(c)}
	}
	check("", row("full", 4, &normal), row("hot", 0, &hot), hostCapacity{Status: "timeout"})
	check("light", row("busy", 3, &normal), row("cpu", 0, &busy), row("light", 1, &normal))
	check("first", row("first", 1, &normal), row("other", 1, &normal))
	check("measured", row("partial", 0, nil), row("measured", 1, &normal))
	check("fallback", row("fallback", 0, nil), row("full", 4, &normal))
}

func TestCapacityInBridgeAndCLI(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve("--max-jobs", "3"), "there")
	var info wire.Info
	if err := json.Unmarshal([]byte(b.must("info", host)), &info); err != nil || info.Limits == nil || info.Limits.MaxRunning != 3 {
		t.Fatalf("limits: %+v %v", info.Limits, err)
	}
	m := b.bridge()
	for _, bad := range []obj{
		{"host": host + ",there"}, {"host": "there,"}, {"host": host, "min_memory_mib": -1}, {"host": host, "timeout_ms": 30001}, {"host": host, "timeout_ms": -10},
		{"host": strings.Repeat("x,", 16) + "z"},
		{"host": host, "timeout_ms": 0}, {"host": host, "argv": []string{"true"}},
	} {
		agentReply(t, m, "access_capacity", bad, "bad_request")
	}
	report := agentReply(t, m, "access_capacity", obj{"host": "unsaved,there", "arch": "missing"}, "")
	if report["recommended"] != nil {
		t.Fatal(report)
	}
	rows := report["hosts"].([]any)
	if rows[0].(obj)["status"] != "unknown_host" || rows[1].(obj)["status"] != "incompatible" || rows[1].(obj)["running_jobs"] != float64(0) {
		t.Fatal(rows)
	}
	var r capacityReport
	out := b.must("capacity", "there,unsaved", "--timeout", "3s")
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Hosts) != 2 || r.Hosts[0].Capacity == nil || r.Hosts[0].MaxJobs != 3 || r.Hosts[0].OS != runtime.GOOS || r.Hosts[0].Arch != runtime.GOARCH || r.Hosts[0].CPUs < 1 {
		t.Fatalf("capacity: %s, %v", out, err)
	}
	if (r.Hosts[0].Status == "ready") != (r.Recommended == host) {
		t.Fatal(out)
	}
	if out := b.must("jobs", host); out != "" {
		t.Fatalf("capacity check ran a job: %s", out)
	}
	a.must("authorize", strings.TrimSpace(b.must("id")), "--op", "exec")
	restricted := agentReply(t, m, "access_capacity", obj{"host": host}, "")
	row := restricted["hosts"].([]any)[0].(obj)
	if restricted["recommended"] != nil || row["status"] != "restricted" || len(row) != 2 {
		t.Fatalf("restricted client got %+v", restricted)
	}
}

func TestCapacityKeepsPartialResults(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	a.letIn(b, a.serve(), "ready")
	// A socket that accepts packets and never answers. Both routes stall.
	pc, tl, err := listenBoth("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	defer tl.Close()
	key, _, _ := strings.Cut(a.must("address"), "@")
	b.must("host", "add", "silent", key+"@"+pc.LocalAddr().String())
	m := b.bridge()
	start := time.Now()
	got := agentReply(t, m, "access_capacity", obj{"host": "silent,ready", "timeout_ms": 600}, "")
	if time.Since(start) > 4*time.Second {
		t.Fatalf("unresponsive host stalled the comparison")
	}
	rows := got["hosts"].([]any)
	if rows[0].(obj)["status"] != "timeout" || rows[1].(obj)["running_jobs"] == nil {
		t.Fatalf("lost a partial result: %v", got)
	}
}

func TestBusyHostAndRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sleep")
	}
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve("--max-jobs", "1"), "there")
	m := b.bridge()
	id := "held-request-00001"
	args := obj{"host": host, "id": id, "argv": []string{"sleep", "30"}, "wait_ms": 1}
	start := agentReply(t, m, "access_exec", args, "")
	if start["outcome"] != "running" {
		t.Fatal(start)
	}
	job := start["job"].(string)
	defer b.access("", "kill", host, job, "--signal", "KILL")
	report := agentReply(t, m, "access_capacity", obj{"host": host}, "")
	if report["recommended"] != nil || report["hosts"].([]any)[0].(obj)["status"] != "full" {
		t.Fatal(report)
	}
	next := obj{"host": host, "id": "next-request-00001", "argv": []string{"true"}}
	refused := agentReply(t, m, "access_exec", next, "too_many_jobs")
	failure := refused["error"].(obj)
	if failure["executed"] != "no" || failure["retry"] != "same_id" || refused["id"] != next["id"] {
		t.Fatal(refused)
	}
	if again := agentReply(t, m, "access_exec", args, ""); again["job"] != job || again["replayed"] != true {
		t.Fatal(again)
	}
	if got := agentReply(t, m, "access_job", obj{"host": host, "action": "lookup", "request_id": id}, ""); got["job"] != job || got["outcome"] != "running" {
		t.Fatal(got)
	}
	agentReply(t, m, "access_job", obj{"host": host, "action": "signal", "job": job, "signal": "KILL"}, "")
	agentReply(t, m, "access_job", obj{"host": host, "action": "wait", "job": job}, "")
	if got := agentReply(t, m, "access_exec", next, ""); got["outcome"] != "succeeded" {
		t.Fatal(got)
	}
}

func TestServePolicy(t *testing.T) {
	t.Parallel()
	p := servePolicy{maxJobs: 7, metadata: true}
	for name, config := range map[string]string{
		"systemd": systemd{user: true}.unit("/path/access", ":7422", "", p),
		"launchd": launchd{}.plist("/path/access", ":7422", "", p),
		"windows": taskCommand("access.exe", ":7422", p),
	} {
		if !strings.Contains(config, "--max-jobs") || !strings.Contains(config, "--audit-metadata") || !(strings.Contains(config, "--max-jobs 7 ") || strings.Contains(config, "<string>7</string>")) {
			t.Errorf("%s dropped policy: %s", name, config)
		}
	}
	for _, n := range []string{"0", "-1", "257"} {
		m := newMachine(t)
		if _, err, code := m.access("", "serve", "--max-jobs", n, "--listen", "invalid"); code == 0 || !strings.Contains(err, "--max-jobs") {
			t.Fatal(n, err, code)
		}
		if _, err := os.Stat(filepath.Join(m.home, "server")); !os.IsNotExist(err) {
			t.Fatal("invalid flag reached the server")
		}
	}
}
