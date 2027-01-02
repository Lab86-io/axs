package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Lab86-io/access/internal/wire"
)

// Exercise the real stdio bridge, including both MCP representations.
func agentReply(t *testing.T, b *mcpBridge, tool string, args obj, wantError string) obj {
	t.Helper()
	b.call(tool, args)
	line, err := b.out.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			Content           []struct{ Text string }
			StructuredContent obj
			IsError           bool
		}
	}
	if err = json.Unmarshal(line, &reply); err != nil || len(reply.Result.Content) != 1 {
		t.Fatalf("invalid reply %s: %v", line, err)
	}
	var result obj
	if err = json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil {
		t.Fatal(err)
	}
	if reply.Result.IsError != (wantError != "") {
		t.Fatalf("%s: %s", tool, line)
	}
	if wantError != "" {
		e, ok := result["error"].(obj)
		if !ok || e["code"] != wantError {
			t.Fatalf("wanted %s, got %s", wantError, line)
		}
	}
	if (tool == "access_exec" || tool == "access_capacity" || result["expires_at"] != nil || result["outcome"] != nil || wantError != "") && !reflect.DeepEqual(result, reply.Result.StructuredContent) {
		t.Fatalf("text and structured result disagree: %s", line)
	}
	return result
}

func TestAgentRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	m := b.bridge()
	// Old clients may still have the previous names in their tool cache.
	if got := agentReply(t, m, "axs_info", obj{"host": host}, ""); got["version"] != wire.Software {
		t.Fatal(got)
	}
	const id = "agent-lookup-0001"
	lookup := obj{"host": host, "action": "lookup", "request_id": id}
	agentReply(t, m, "access_job", lookup, "no_such_job")
	agentReply(t, m, "access_job", obj{"host": host, "action": "lookup", "request_id": "short"}, "bad_request")
	agentReply(t, m, "access_job", obj{"host": host, "action": "lookup", "request_id": id, "job": "another"}, "bad_request")
	agentReply(t, m, "access_job", obj{"host": host, "action": "signal", "request_id": id}, "bad_request")
	agentReply(t, m, "access_job", obj{"host": host, "action": "signal", "job": "ignored", "id": id}, "bad_request")
	if got := b.must("jobs", host); got != "" {
		t.Fatalf("lookup created a job: %s", got)
	}
	marker := filepath.Join(t.TempDir(), "count")
	args := obj{"host": host, "id": id, "argv": []string{"sh", "-c", `printf x >> "$1"; cat; echo error >&2; exit 7`, "sh", marker}, "stdin": "original"}
	first := agentReply(t, m, "access_exec", args, "")
	if first["outcome"] != "failed" || first["exit_code"] != float64(7) || first["job"] == nil {
		t.Fatalf("failed command: %v", first)
	}
	if again := agentReply(t, m, "access_exec", args, ""); again["job"] != first["job"] || again["replayed"] != true {
		t.Fatal(again)
	}
	args["stdin"] = "modified"
	conflict := agentReply(t, m, "access_exec", args, "id_conflict")
	if conflict["error"].(obj)["executed"] != "no" {
		t.Fatal(conflict)
	}
	got := agentReply(t, b.bridge(), "access_job", lookup, "")
	if got["job"] != first["job"] || got["outcome"] != "failed" || !reflect.DeepEqual(got["stdout"], first["stdout"]) || !reflect.DeepEqual(got["stderr"], first["stderr"]) {
		t.Fatalf("lookup: %v", got)
	}
	var result wire.JobResult
	out := b.must("jobs", host, "--id", id)
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Job != got["job"] || result.Stdout == nil || result.Stdout.Data != "original" {
		t.Fatalf("cli lookup: %s %v", out, err)
	}
	if n, err := os.ReadFile(marker); err != nil || string(n) != "x" {
		t.Fatalf("executions %q %v", n, err)
	}
	if _, _, code := b.access("", "jobs", host, "--id", "bad"); code == 0 {
		t.Fatal("accepted invalid request id")
	}
}

func TestAgentOutcomes(t *testing.T) {
	zero := 0
	for _, x := range []struct {
		r    wire.JobResult
		want string
	}{
		{wire.JobResult{State: wire.Running}, "running"},
		{wire.JobResult{State: wire.Signaled}, "failed"},
		{wire.JobResult{State: wire.Exited, ExitCode: &zero}, "succeeded"},
		{wire.JobResult{State: wire.Exited, ExitCode: &zero, Reason: "timeout"}, "failed"},
		{wire.JobResult{State: wire.Unknown}, "unknown"},
		{wire.JobResult{State: wire.Exited}, "unknown"},
	} {
		if got := commandResult(&x.r).Outcome; got != x.want {
			t.Errorf("%+v: got %q, want %q", x.r, got, x.want)
		}
	}
}

func TestAgentSnapshot(t *testing.T) {
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	m := b.bridge()
	info := agentReply(t, m, "access_info", obj{"host": host}, "")
	limits, ok := info["limits"].(obj)
	if !ok || limits["snapshot_bytes"] != float64(32<<20) || !reflect.DeepEqual(info["features"], []any{"exec.stdin_tag", "fs.read.snapshot", "capacity", "job.observe"}) {
		t.Fatal(info)
	}
	path := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(path, []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	args := obj{"host": host, "path": path, "limit": 3, "snapshot": "new"}
	first := agentReply(t, m, "access_read", args, "")
	if first["content"] != "abc" || first["snapshot"] == nil {
		t.Fatal(first)
	}
	args["snapshot"], args["offset"] = first["snapshot"], 3
	last := agentReply(t, m, "access_read", args, "")
	if last["snapshot"] != first["snapshot"] || last["sha256"] != first["sha256"] || last["content"] != "def" || last["eof"] != true {
		t.Fatal(last)
	}
	args["snapshot"] = "expired"
	agentReply(t, m, "access_read", args, "snapshot_unavailable")
	agentReply(t, m, "access_write", args, "bad_request")
}

func TestAgentHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	t.Parallel()
	worker, owner, reader := newMachine(t), newMachine(t), newMachine(t)
	at := worker.serve()
	host := worker.letIn(owner, at, "worker")
	pub := strings.TrimSpace(reader.must("id"))
	worker.must("authorize", pub, "--op", "job.observe")
	key, _, _ := strings.Cut(worker.must("address"), "@")
	reader.must("host", "add", host, key+"@"+at)
	marker := filepath.Join(t.TempDir(), "count")
	b, r := owner.bridge(), reader.bridge()
	start := agentReply(t, b, "access_exec", obj{"host": host, "argv": []string{"sh", "-c", `printf x >> "$1"; echo success`, "sh", marker}}, "")
	job := start["job"].(string)
	watch := obj{"host": host, "action": "observe", "job": job}
	agentReply(t, r, "access_job", watch, "no_such_job")
	share := obj{"host": host, "action": "share", "reader": pub, "job": job, "ttl_ms": 60000}
	result := agentReply(t, b, "access_job", share, "")
	if len(result) != 3 || result["host"] != host || result["job"] != job || result["expires_at"] == nil {
		t.Fatal(result)
	}
	if out := reader.must("observe", host, job); !strings.Contains(out, "success") {
		t.Fatal(out)
	}
	owner.must("unshare", host, job, pub)
	agentReply(t, r, "access_job", watch, "no_such_job")
	if out := owner.must("share", host, job, pub, "--ttl", "1h"); !strings.Contains(out, job) {
		t.Fatal(out)
	}
	if got := agentReply(t, r, "access_job", watch, ""); got["outcome"] != "succeeded" {
		t.Fatal(got)
	}
	agentReply(t, b, "access_job", obj{"host": host, "action": "unshare", "reader": pub, "job": job}, "")
	agentReply(t, r, "access_job", watch, "no_such_job")
	if count, err := os.ReadFile(marker); err != nil || string(count) != "x" {
		t.Fatalf("runs %q %v", count, err)
	}
}
