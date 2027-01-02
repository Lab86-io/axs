package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Lab86-io/axs/internal/wire"
)

// mcpBridge is an axs mcp. It answers the calls in turn.
type mcpBridge struct {
	t   *testing.T
	cmd *exec.Cmd
	in  io.Writer
	out *bufio.Reader
}

func (m machineAt) bridge() *mcpBridge {
	m.t.Helper()
	c := m.cmd("", "mcp")
	c.Stdin = nil
	in, err := c.StdinPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	out, err := c.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	return &mcpBridge{m.t, c, in, bufio.NewReader(out)}
}

// exec calls axs_exec. What comes back is for one, each or text to read.
func (c *mcpBridge) exec(arg obj) *mcpBridge {
	c.t.Helper()
	q, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": "axs_exec", "arguments": arg}})
	if _, err := c.in.Write(append(q, '\n')); err != nil {
		c.t.Fatal(err)
	}
	return c
}

// answer is what came back from one host.
type answer struct {
	Host   string `json:"host"`
	ID     string `json:"id"`
	Result wire.JobResult
	Error  *wire.Error `json:"error"`
}

func (c *mcpBridge) text() (string, bool) {
	c.t.Helper()
	l, err := c.out.ReadBytes('\n')
	var r struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if err != nil || json.Unmarshal(l, &r) != nil || len(r.Result.Content) != 1 {
		c.t.Fatalf("%v: %s", err, l)
	}
	return r.Result.Content[0].Text, r.Result.IsError
}

func (c *mcpBridge) one() (a answer) {
	c.t.Helper()
	s, bad := c.text()
	to := any(&a.Result)
	if bad {
		to = &a
	}
	if err := json.Unmarshal([]byte(s), to); err != nil {
		c.t.Fatal(err, s)
	}
	return a
}

func (c *mcpBridge) each() []answer {
	c.t.Helper()
	s, _ := c.text()
	var r struct{ Hosts []answer }
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		c.t.Fatal(err, s)
	}
	return r.Hosts
}

func TestMCPCallsAreSafeToRepeat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the commands are for sh")
	}
	t.Parallel()
	a, a2, b := newMachine(t), newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	a2.letIn(b, a2.serve(), "other")
	log, release := filepath.Join(t.TempDir(), "log"), filepath.Join(t.TempDir(), "release")
	runs := func() int { b, _ := os.ReadFile(log); return strings.Count(string(b), "ran") }
	call := func(id string, more obj) obj {
		o := obj{"host": host, "argv": []string{"sh", "-c", `echo ran >> "$1"; until [ -e "$2" ]; do sleep 0.02; done; echo done`, "sh", log, release}, "id": id}
		for k, v := range more {
			o[k] = v
		}
		return o
	}

	// The bridge dies with the connection before the answer: the command cannot
	// end until it is released.
	const id = "deploy-2027-01-02-a"
	first := b.bridge().exec(call(id, nil))
	for range 1200 {
		if runs() > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if runs() != 1 {
		t.Fatal("the command did not start")
	}
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(first.out); len(b) > 0 {
		t.Fatalf("it had answered: %s", b)
	}
	mcp := b.bridge()                // for all the calls that follow
	again := mcp.exec(call(id, nil)) // while the command still runs
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := again.one()
	if r.Error != nil || r.Result.Job == "" || !r.Result.Replayed || r.Result.Stdout.Data != "done\n" || runs() != 1 {
		t.Fatalf("after a lost answer: %+v, %d runs", r, runs())
	}

	// Other lines of the same run are harmless, whether the host tells or not.
	for _, n := range []int{1, 2} {
		if r := mcp.exec(call(id+"-lines", obj{"head": n})).one(); r.Error != nil || n == 2 && !r.Result.Replayed || runs() != 2 {
			t.Errorf("the first %d lines: %+v, %d runs", n, r, runs())
		}
	}
	os.WriteFile(log, []byte("ran\n"), 0o600)

	for name, more := range map[string]obj{"command": {"argv": []string{"true"}}, "wait": {"wait_ms": 1234}, "view": {"tail": 1}} {
		if r := mcp.exec(call(id, more)).one(); r.Error == nil || r.Error.Code != "id_conflict" || r.Error.Executed != "no" || r.ID != "" {
			t.Errorf("another %s with the same id: %+v", name, r)
		}
	}
	for _, bad := range []string{"short", "has spaces in it, sadly", strings.Repeat("x", 65)} {
		for _, hosts := range []string{host, host + ",other"} {
			if r := mcp.exec(call(bad, obj{"host": hosts})).one(); r.Error == nil || r.Error.Code != "bad_request" || !strings.Contains(r.Error.Message, "16-64") {
				t.Errorf("id %q: %+v", bad, r)
			}
		}
	}
	if runs() != 1 {
		t.Errorf("a refused call ran: %d runs", runs())
	}

	// Each host remembers for itself, and one that had the call does not run it
	// again. What counts is how often it ran: a first call can be a replay too,
	// if the connection broke and axs repeated it.
	both := obj{"host": host + ", other"}
	for n, again := range []bool{false, true} {
		got := mcp.exec(call(id+"-both", both)).each()
		if len(got) != 2 || got[0].Error != nil || got[1].Error != nil || again && !(got[0].Result.Replayed && got[1].Result.Replayed) || runs() != 3 {
			t.Errorf("time %d on two hosts: %+v, %d runs", n+1, got, runs())
		}
	}
	got := mcp.exec(call(id, both)).each()
	if len(got) != 2 || !got[0].Result.Replayed || got[1].Error != nil || runs() != 4 {
		t.Errorf("one host had it before: %+v, %d runs", got, runs())
	}

	for range 2 {
		if r := mcp.exec(call("", nil)).one(); r.Error != nil {
			t.Errorf("without an id: %+v", r)
		}
	}
	if runs() != 6 {
		t.Errorf("without an id, each call is new: %d runs", runs())
	}
}

// An agent that is told to repeat with the same id has to know it.
func TestMCPErrorsNameTheID(t *testing.T) {
	lost := &wire.Error{Code: "connection_lost", Executed: wire.ExecUnknown, Retry: "same_id"}
	if o := failed(&repeatable{lost, "abc"}); o["id"] != "abc" || o["error"] != lost {
		t.Errorf("%v", o)
	}
	if o := failed(&repeatable{wire.Refuse("bad_cwd", "no"), "abc"}); o["id"] != nil {
		t.Errorf("%v", o)
	}
}
