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

	"github.com/Lab86-io/access/internal/wire"
)

// mcpBridge is an access mcp. It answers the calls in turn.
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

// exec calls access_exec. What comes back is for one, each or text to read.
func (c *mcpBridge) exec(arg obj) *mcpBridge {
	c.t.Helper()
	return c.call("access_exec", arg)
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
	// if the connection broke and access repeated it.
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

type termAnswer struct {
	ID     string      `json:"id"`
	Screen wire.Screen `json:"-"`
	Error  *wire.Error `json:"error"`
	Raw    string      `json:"-"`
}

func (c *mcpBridge) call(name string, arg obj) *mcpBridge {
	c.t.Helper()
	q, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": name, "arguments": arg}})
	if _, err := c.in.Write(append(q, '\n')); err != nil {
		c.t.Fatal(err)
	}
	return c
}

func (c *mcpBridge) terminal(arg obj) *mcpBridge {
	c.t.Helper()
	return c.call("access_terminal", arg)
}

func (c *mcpBridge) screen() (a termAnswer) {
	c.t.Helper()
	s, bad := c.text()
	a.Raw = s
	to := any(&a.Screen)
	if bad {
		to = &a
	}
	if err := json.Unmarshal([]byte(s), to); err != nil {
		c.t.Fatal(err, s)
	}
	return a
}

func TestMCPTerminalOpenID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the commands are for sh")
	}
	t.Parallel()
	a, b := newMachine(t), newMachine(t)
	host := a.letIn(b, a.serve(), "there")
	dir := t.TempDir()
	otherDir := t.TempDir()
	startsLog := filepath.Join(dir, "starts")
	inputLog := filepath.Join(dir, "input")
	stopFile := filepath.Join(dir, "stop")

	fresh := b.bridge()
	var jobs []string
	defer func() {
		os.WriteFile(stopFile, nil, 0o600)
		for _, job := range jobs {
			fresh.call("access_job", obj{"host": host, "action": "signal", "job": job, "signal": "KILL"}).text()
		}
	}()

	starts := func() int { b, _ := os.ReadFile(startsLog); return strings.Count(string(b), "started\n") }
	typed := func() string { b, _ := os.ReadFile(inputLog); return string(b) }

	openArgs := func(id string, more obj) obj {
		o := obj{
			"host":   host,
			"action": "open",
			"argv": []string{
				"sh", "-c",
				`echo started >> "$1"; echo READY; while IFS= read -r line; do printf '%s\n' "$line" >> "$2"; echo "ECHO:$line"; done`,
				"sh", startsLog, inputLog,
			},
			"cwd":       dir,
			"env":       obj{"ACCESS_TEST_TAG": "v1"},
			"settle_ms": 100,
			"wait_ms":   5000,
		}
		if id != "" {
			o["id"] = id
		}
		for k, v := range more {
			o[k] = v
		}
		return o
	}

	// Open with an explicit id on one MCP bridge, then repeat on a fresh bridge.
	const id = "term-open-2027-01-02-a"
	first := b.bridge().terminal(openArgs(id, nil)).screen()
	if first.Error != nil || first.Screen.Job == "" || first.Screen.Result == nil || first.Screen.Result.Replayed || !strings.Contains(first.Screen.Text, "READY") || starts() != 1 {
		t.Fatalf("first open: %+v, %d starts", first, starts())
	}
	jobs = append(jobs, first.Screen.Job)

	status := agentReply(t, fresh, "access_job", obj{"host": host, "action": "lookup", "request_id": id}, "")
	if status["job"] != first.Screen.Job || status["outcome"] != "running" {
		t.Fatalf("terminal lookup: %v", status)
	}
	again := fresh.terminal(openArgs(id, nil)).screen()
	if again.Error != nil || again.Screen.Job != first.Screen.Job || again.Screen.Result == nil || !again.Screen.Result.Replayed || !strings.Contains(again.Screen.Text, "READY") || starts() != 1 {
		t.Fatalf("repeated open on fresh bridge: %+v, %d starts", again, starts())
	}

	// A lost bridge mid-open still starts at most one job when repeated on a fresh bridge.
	release := filepath.Join(dir, "release")
	const lostID = "term-open-2027-01-02-lost"
	lostArgs := obj{
		"host":   host,
		"action": "open",
		"argv": []string{
			"sh", "-c",
			`echo started >> "$1"; while [ ! -e "$2" ]; do printf '.'; sleep 0.05; done; echo LOST_READY; while [ ! -e "$3" ]; do sleep 0.05; done`,
			"sh", startsLog, release, stopFile,
		},
		"settle_ms": 2000,
		"wait_ms":   10000,
		"id":        lostID,
	}
	doomed := b.bridge().terminal(lostArgs)
	for range 1200 {
		if starts() >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if starts() != 2 {
		t.Fatalf("expected second job to start before killing bridge, got %d starts", starts())
	}
	if err := doomed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if out, _ := io.ReadAll(doomed.out); len(out) > 0 {
		t.Fatalf("doomed bridge had already answered: %s", out)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recovered := b.bridge().terminal(obj{
		"host":      host,
		"action":    "open",
		"argv":      lostArgs["argv"],
		"settle_ms": 100,
		"wait_ms":   5000,
		"id":        lostID,
	}).screen()
	if recovered.Error != nil || recovered.Screen.Job == "" || recovered.Screen.Result == nil || !recovered.Screen.Result.Replayed || !strings.Contains(recovered.Screen.Text, "LOST_READY") || starts() != 2 {
		t.Fatalf("recovered open after lost bridge: %+v, %d starts", recovered, starts())
	}

	// Changing launch arguments with the same id must fail with id_conflict and start nothing.
	for name, more := range map[string]obj{
		"argv": {"argv": []string{"sh", "-c", `echo started >> "$1"`, "sh", startsLog}},
		"cwd":  {"cwd": otherDir},
		"env":  {"env": obj{"ACCESS_TEST_TAG": "v2"}},
	} {
		r := fresh.terminal(openArgs(id, more)).screen()
		if r.Error == nil || r.Error.Code != "id_conflict" || r.Error.Executed != wire.ExecNo || r.ID != "" {
			t.Errorf("changed %s with same id: %+v", name, r)
		}
	}
	if starts() != 2 {
		t.Errorf("conflicting open calls started extra jobs: %d starts", starts())
	}

	// Invalid IDs on open must be refused with bad_request and start nothing.
	for _, bad := range []string{"short", "has spaces in it, sadly", strings.Repeat("x", 65), "bad/id/with/slashes!"} {
		r := fresh.terminal(openArgs(bad, nil)).screen()
		if r.Error == nil || r.Error.Code != "bad_request" || r.Error.Executed != wire.ExecNo || !strings.Contains(r.Error.Message, "16-64") {
			t.Errorf("invalid open id %q: %+v", bad, r)
		}
	}
	if starts() != 2 {
		t.Errorf("invalid open id started a job: %d starts", starts())
	}

	// Explicitly reject id on type and screen (whether valid or invalid), never typing input.
	for _, cand := range []string{"term-type-2027-01-02-a", "short"} {
		rt := fresh.terminal(obj{
			"host":      host,
			"action":    "type",
			"job":       first.Screen.Job,
			"text":      "MUST_NOT_TYPE",
			"keys":      []string{"enter"},
			"settle_ms": 100,
			"wait_ms":   5000,
			"id":        cand,
		}).screen()
		if rt.Error == nil || rt.Error.Code != "bad_request" || rt.Error.Executed != wire.ExecNo || !strings.Contains(rt.Error.Message, "action=open") {
			t.Errorf("type with id %q: %+v", cand, rt)
		}

		rs := fresh.terminal(obj{
			"host":      host,
			"action":    "screen",
			"job":       first.Screen.Job,
			"settle_ms": 100,
			"wait_ms":   5000,
			"id":        cand,
		}).screen()
		if rs.Error == nil || rs.Error.Code != "bad_request" || rs.Error.Executed != wire.ExecNo || !strings.Contains(rs.Error.Message, "action=open") {
			t.Errorf("screen with id %q: %+v", cand, rs)
		}
	}
	if got := typed(); got != "" {
		t.Fatalf("rejected type call sent input: %q", got)
	}

	// Existing calls without id stay compatible (including legacy output without replayed).
	typedOK := fresh.terminal(obj{
		"host":      host,
		"action":    "type",
		"job":       first.Screen.Job,
		"text":      "hello-access",
		"keys":      []string{"enter"},
		"settle_ms": 100,
		"wait_ms":   5000,
	}).screen()
	if typedOK.Error != nil || typedOK.Screen.Job != first.Screen.Job || !strings.Contains(typedOK.Screen.Text, "ECHO:hello-access") {
		t.Fatalf("legacy type without id: %+v", typedOK)
	}
	if got := typed(); got != "hello-access\n" {
		t.Errorf("expected typed input %q, got %q", "hello-access\n", got)
	}

	screenOK := fresh.terminal(obj{
		"host":      host,
		"action":    "screen",
		"job":       first.Screen.Job,
		"settle_ms": 100,
		"wait_ms":   5000,
	}).screen()
	if screenOK.Error != nil || screenOK.Screen.Job != first.Screen.Job || !strings.Contains(screenOK.Screen.Text, "ECHO:hello-access") {
		t.Fatalf("legacy screen without id: %+v", screenOK)
	}

	legacy1 := fresh.terminal(openArgs("", nil)).screen()
	if legacy1.Screen.Job != "" {
		jobs = append(jobs, legacy1.Screen.Job)
	}
	legacy2 := fresh.terminal(openArgs("", nil)).screen()
	if legacy2.Screen.Job != "" {
		jobs = append(jobs, legacy2.Screen.Job)
	}
	if legacy1.Error != nil || legacy2.Error != nil || legacy1.Screen.Job == "" || legacy2.Screen.Job == "" || legacy1.Screen.Job == legacy2.Screen.Job {
		t.Fatalf("legacy open without id should start distinct jobs: %+v / %+v", legacy1, legacy2)
	}
	if strings.Contains(legacy1.Raw, `"replayed"`) || strings.Contains(legacy2.Raw, `"replayed"`) {
		t.Errorf("legacy open output unexpectedly included replayed: %s / %s", legacy1.Raw, legacy2.Raw)
	}
	if starts() != 4 {
		t.Errorf("expected 4 total starts (2 id-deduped + 2 without id), got %d", starts())
	}
}

func TestMCPTerminalToolSchema(t *testing.T) {
	var found obj
	for _, tl := range tools {
		if tl["name"] == "access_terminal" {
			found = tl
			break
		}
	}
	if found == nil {
		t.Fatal("access_terminal tool not found")
	}
	desc, _ := found["description"].(string)
	for _, want := range []string{"action=open", "action=type", "action=screen"} {
		if !strings.Contains(desc, want) {
			t.Errorf("access_terminal description missing %q: %s", want, desc)
		}
	}
	schema, _ := found["inputSchema"].(obj)
	props, _ := schema["properties"].(obj)
	idProp, _ := props["id"].(obj)
	if idProp == nil || idProp["type"] != "string" {
		t.Fatalf("access_terminal missing string id property: %+v", idProp)
	}
	idDesc, _ := idProp["description"].(string)
	for _, want := range []string{"open", "id_conflict", "action=type", "action=screen"} {
		if !strings.Contains(idDesc, want) {
			t.Errorf("access_terminal id description missing %q: %s", want, idDesc)
		}
	}
	req, _ := schema["required"].([]string)
	for _, r := range req {
		if r == "id" {
			t.Errorf("access_terminal id must remain optional, got required=%v", req)
		}
	}
}
