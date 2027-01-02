package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/wire"
)

const maxText = 16 << 20 // far more than an agent can use of one answer

type obj = map[string]any

func str(d string) obj   { return obj{"type": "string", "description": d} }
func num(d string) obj   { return obj{"type": "integer", "description": d} }
func flagP(d string) obj { return obj{"type": "boolean", "description": d} }

func tool(name, desc string, required []string, props obj) obj {
	if props["host"] == nil {
		props["host"] = str("Saved host name, or an access:// address. USER@NAME works too, if access runs there as USER")
	}
	return obj{"name": name, "description": desc,
		"inputSchema": obj{"type": "object", "properties": props, "required": append([]string{"host"}, required...)}}
}

var tools = []obj{
	{"name": "access_guide", "description": "Read the complete Access command and MCP guide with use cases, recovery steps, limits and safe retry rules. No host or network connection needed.",
		"inputSchema": obj{"type": "object", "properties": obj{}, "additionalProperties": false}},
	{"name": "access_hosts", "description": "List the remote hosts that can be used: saved ones, and the user's own devices on their tailnet that run access.",
		"inputSchema": obj{"type": "object", "properties": obj{}}},
	tool("access_capacity", "Compare saved hosts before starting new work. Only use recommended when present. This checks capacity without reserving a slot or starting work. Never move or retry a prior request on a different host.", nil, obj{
		"host":           str("Comma-separated list of 1 to 16 distinct saved names. Requires unrestricted access."),
		"os":             str("Optional required OS, for example linux or darwin"),
		"arch":           str("Optional required CPU architecture, for example amd64 or arm64"),
		"min_memory_mib": num("Minimum estimated memory available. Positive values exclude hosts without this measurement."),
		"timeout_ms":     num("Total deadline in milliseconds, from 1 through 30000. Default 2000."),
	}),
	tool("access_info", "Describe a host: OS, user, home, shell, permissions, features and limits. Check for exec.stdin_tag before sending stdin and fs.read.snapshot before requesting snapshots. Check job.observe before a handoff.", nil, obj{}),
	tool("access_exec", "Run a command on a host. Give argv (no shell, no quoting) or script (run by the login shell, which access_info names, or PowerShell on Windows). "+
		"Returns stdout, stderr, exit_code, state and outcome (succeeded, failed, running or unknown). Check outcome even when the tool succeeds. If state is \"running\", the job continues on the host: follow it with access_job. "+
		"Long output keeps its head and tail; read the omitted bytes with access_job action=read. Escape codes and progress redraws are removed.",
		nil, obj{
			"host":       str("Saved host name, or an access:// address. USER@NAME works too, if access runs there as USER. Several names separated by commas run it on all of them at once"),
			"argv":       obj{"type": "array", "items": obj{"type": "string"}, "description": "Program and arguments, passed exactly as given"},
			"script":     str("Shell script, instead of argv"),
			"cwd":        str("Working directory. Defaults to the home directory"),
			"env":        obj{"type": "object", "additionalProperties": obj{"type": "string"}},
			"stdin":      str("Text to send as standard input. Changing it requires a new id. Older hosts may reject stdin_tag."),
			"wait_ms":    num("Return after this long even if still running. Default 30000"),
			"timeout_ms": num("Kill the job after this long. Default: never"),
			"raw":        flagP("Keep escape codes and progress redraws"),
			"head":       num("Lines to keep from the start of each stream"),
			"tail":       num("Lines to keep from the end of each stream. Without head and tail, a long stream keeps its first and last 8192 bytes"),
			"id": str("Makes the call safe to repeat. Choose 16-64 characters of [A-Za-z0-9_-], new for each piece of work. The same call with the same id runs at most once per host during job retention: " +
				"a repeat returns the first run, with replayed=true. Keep every other argument the same: another command or wait_ms fails with id_conflict and runs nothing, and another head or tail may too. " +
				"Use it for what must not happen twice. An error with retry=same_id that had no id names the one to repeat with"),
		}),
	tool("access_job", "Look up a request without running it again, wait for a job, read output, signal it or list recent jobs. Share bounded output with a single authorized observer before switching machines. Observe checks a shared job once without running or controlling it. Unshare revokes that reader. A missing job may have expired.",
		[]string{"action"}, obj{
			"action":     obj{"type": "string", "enum": []string{"lookup", "wait", "read", "signal", "list", "share", "observe", "unshare"}},
			"job":        str("Job id"),
			"reader":     str("share/unshare: the observer public key from access id, authorized on the worker with --op job.observe"),
			"ttl_ms":     num("share only: required lifetime in milliseconds, 1000 through 86400000"),
			"request_id": str("lookup only. The id passed to access_exec or access_terminal open on this host with this key"),
			"wait_ms":    num("wait: return after this long. Default 30000"),
			"stream":     obj{"type": "string", "enum": []string{"stdout", "stderr"}},
			"offset":     num("read: first byte"),
			"limit":      num("read: number of bytes. Default 32768"),
			"signal":     str("signal: for example TERM, INT or KILL. Default TERM"),
		}),
	tool("access_terminal", "Use a program that needs a terminal: a REPL, an installer that asks questions, an editor, another agent. "+
		"action=open starts a terminal. Pass id to repeat an open safely. "+
		"Use the job id for action=type to press keys or action=screen to look. "+
		"After a lost connection check the screen before sending more input. "+
		"It keeps running until its program exits or access_job action=signal ends it. People can watch and join it with: access attach HOST JOB.",
		[]string{"action"}, obj{
			"action":    obj{"type": "string", "enum": []string{"open", "type", "screen"}},
			"job":       str("type, screen: the job id"),
			"argv":      obj{"type": "array", "items": obj{"type": "string"}, "description": "open: program and arguments. Default: a login shell"},
			"cwd":       str("open: working directory"),
			"env":       obj{"type": "object", "additionalProperties": obj{"type": "string"}},
			"text":      str("type: text, typed exactly as given. It does not press Enter"),
			"keys":      obj{"type": "array", "items": obj{"type": "string"}, "description": "type: keys to press after text, such as enter, tab, esc, up, ctrl-c, alt-x, f1"},
			"settle_ms": num("Look once the screen has been still for this long. Default 400"),
			"wait_ms":   num("Look after this long at the latest. Default 10000"),
			"id": str("For open only. Choose 16-64 characters of [A-Za-z0-9_-]. A repeat returns the same job and current screen with result.replayed=true during retention. " +
				"Changed argv, cwd or env gives id_conflict. Rejected for action=type and action=screen."),
		}),
	tool("access_read", "Read a remote file. Returns its text and sha256.", []string{"path"}, obj{
		"path": str("Absolute path, or one starting with ~/"), "offset": num("First byte"), "limit": num("Number of bytes. Default 65536"),
		"snapshot": str("For consistent pages up to 32 MiB, pass new on the first read and the returned token thereafter. Restart from the first page if unavailable. Omit for a fresh read.")}),
	tool("access_write", "Create or replace a remote file atomically.", []string{"path", "content"}, obj{
		"path": str("Absolute path, or one starting with ~/"), "content": str("New content"),
		"if_match": str("Only write if the current file has this sha256, or \"absent\" to only create"),
		"mkdirs":   flagP("Create missing parent directories")}),
	tool("access_edit", "Replace exact text in a remote file. Fails if the text is missing, or occurs more than once without all=true.",
		[]string{"path", "old", "new"}, obj{
			"path": str("Absolute path, or one starting with ~/"), "old": str("Exact text to replace"), "new": str("Replacement"),
			"all": flagP("Replace every occurrence"), "if_match": str("Only edit if the current file has this sha256")}),
	tool("access_list", "List a remote directory.", []string{"path"}, obj{"path": str("Absolute path, or one starting with ~/")}),
}

type toolArgs struct {
	Host      string            `json:"host"`
	Argv      []string          `json:"argv"`
	Script    string            `json:"script"`
	Cwd       string            `json:"cwd"`
	Env       map[string]string `json:"env"`
	Stdin     *string           `json:"stdin"`
	ID        string            `json:"id"`
	WaitMs    int64             `json:"wait_ms"`
	Timeout   int64             `json:"timeout_ms"`
	Head      int               `json:"head"`
	Tail      int               `json:"tail"`
	Action    string            `json:"action"`
	Job       string            `json:"job"`
	Reader    string            `json:"reader"`
	TTLms     int64             `json:"ttl_ms"`
	RequestID string            `json:"request_id"`
	Snapshot  string            `json:"snapshot"`
	Stream    string            `json:"stream"`
	Offset    int64             `json:"offset"`
	Limit     int64             `json:"limit"`
	Signal    string            `json:"signal"`
	Path      string            `json:"path"`
	Content   string            `json:"content"`
	IfMatch   string            `json:"if_match"`
	Mkdirs    bool              `json:"mkdirs"`
	Old       string            `json:"old"`
	New       string            `json:"new"`
	All       bool              `json:"all"`
	Raw       bool              `json:"raw"`
	Text      string            `json:"text"`
	Keys      []string          `json:"keys"`
	Settle    *int64            `json:"settle_ms"`
}

type bridge struct {
	near    nearby
	mu      sync.Mutex
	clients map[string]*client.Client
}

func (b *bridge) client(host string) (*client.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.clients[host]; c != nil {
		return c, nil
	}
	c, err := dial(host)
	if err == nil {
		b.clients[host] = c
	}
	return c, err
}

// text returns b as a string, or as base64 when it is not valid UTF-8.
func text(o obj, key string, b []byte) obj {
	if utf8.Valid(b) {
		o[key] = string(b)
	} else {
		o[key], o["encoding"] = base64.StdEncoding.EncodeToString(b), "base64"
	}
	return o
}

func (b *bridge) call(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	if name == "access_guide" {
		return obj{"guide": skill}, nil
	}
	if name == "access_hosts" {
		_, err := loadHosts()
		b.near.look(ctx, 1500*time.Millisecond)
		return obj{"hosts": b.near.hosts()}, err
	}
	if name == "access_capacity" {
		return capacityTool(ctx, raw)
	}
	var a toolArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, wire.Refuse("bad_request", "%v", err)
	}
	if a.ID != "" {
		if name != "access_exec" && !(name == "access_terminal" && a.Action == "open") {
			return nil, wire.Refuse("bad_request", "id is only supported for access_exec and access_terminal action=open")
		}
		if !wire.ValidID(a.ID) {
			return nil, wire.Refuse("bad_request", "id must be 16-64 characters of [A-Za-z0-9_-]")
		}
	}
	if name == "access_job" && a.Action == "lookup" {
		if !wire.ValidID(a.RequestID) || a.Job != "" {
			return nil, wire.Refuse("bad_request", "lookup requires a 16-64 character request_id and no job")
		}
	} else if a.RequestID != "" {
		return nil, wire.Refuse("bad_request", "request_id is only for access_job lookup")
	}
	if a.Snapshot != "" && name != "access_read" {
		return nil, wire.Refuse("bad_request", "snapshot is only for access_read")
	}
	if hosts := strings.Split(a.Host, ","); len(hosts) > 1 {
		if name != "access_exec" {
			return nil, wire.Refuse("bad_request", "%s takes one host", name)
		}
		return b.everywhere(ctx, hosts, raw), nil
	}
	c, err := b.client(a.Host)
	if err != nil {
		return nil, err
	}
	if a.WaitMs <= 0 {
		a.WaitMs = 30000
		if name == "access_terminal" {
			a.WaitMs = 10000
		}
	}
	show := excerpt{max(a.Head, 0), max(a.Tail, 0)}
	view := show.view(a.WaitMs, !a.Raw)
	fp := wire.FSParams{Path: a.Path, Offset: a.Offset, Limit: a.Limit, IfMatch: a.IfMatch, Mkdirs: a.Mkdirs}
	var fr wire.FSResult
	switch name {
	case "access_info":
		var i wire.Info
		return &i, c.Call(ctx, "info", struct{}{}, 0, nil, &i, nil)
	case "access_exec":
		p := wire.ExecParams{Argv: a.Argv, Script: a.Script, Cwd: a.Cwd, Env: a.Env, TimeoutMs: a.Timeout, View: view}
		var in func() io.Reader
		if a.Stdin != nil {
			// The server compares exec parameters before consuming any frames.
			// Keep retries tied to the exact input, including generated ids.
			data := []byte(*a.Stdin)
			p.StdinTag = fmt.Sprintf("%x", sha256.Sum256(data))
			in = func() io.Reader { return bytes.NewReader(data) }
		}
		if a.ID == "" {
			a.ID = client.NewID()
		}
		r, err := c.Exec(ctx, a.ID, p, in)
		if err != nil {
			return nil, &repeatable{err, a.ID}
		}
		show.cut(ctx, c, r, !a.Raw)
		return commandResult(r), nil
	case "access_terminal":
		p := wire.JobParams{Job: a.Job, SettleMs: 400, View: wire.View{WaitMs: a.WaitMs}}
		if a.Settle != nil {
			p.SettleMs = *a.Settle
		}
		op := "job.screen"
		var openID string
		var replayed bool
		switch a.Action {
		case "open":
			openID = a.ID
			if openID == "" {
				openID = client.NewID()
			}
			r, err := c.Exec(ctx, openID, wire.ExecParams{Argv: a.Argv, Cwd: a.Cwd, Env: a.Env,
				PTY: &wire.PTY{Rows: 40, Cols: 120}, View: wire.View{WaitMs: 1}}, nil)
			if err != nil {
				return nil, &repeatable{err, openID}
			}
			p.Job, replayed = r.Job, r.Replayed
		case "type":
			op, p.Input, p.Keys = "job.input", a.Text, a.Keys
		case "screen":
		default:
			return nil, wire.Refuse("bad_request", "unknown action %q", a.Action)
		}
		var s wire.Screen
		if err := c.Call(ctx, op, p, 0, nil, &s, nil); err != nil {
			if openID != "" {
				// Only the screen read failed. The terminal already started.
				e := *asError(err)
				e.Executed, e.Job = wire.ExecYes, p.Job
				return nil, &repeatable{&e, openID}
			}
			return nil, err
		}
		if replayed && s.Result != nil {
			s.Result.Replayed = true
		}
		return &s, nil
	case "access_job":
		p := wire.JobParams{Job: a.Job}
		var r wire.JobResult
		switch a.Action {
		case "list":
			l := []wire.JobResult{}
			err := c.Call(ctx, "job.list", p, 0, nil, &l, nil)
			return obj{"jobs": l}, err
		case "share", "unshare":
			params := wire.ShareParams{Job: a.Job, Reader: a.Reader, TTLms: a.TTLms}
			out := handoff{Host: a.Host}
			return &out, c.Call(ctx, "job."+a.Action, params, 0, nil, &out.ShareResult, nil)
		case "observe":
			if err := c.Call(ctx, "job.observe", wire.ObserveParams{Job: a.Job}, 0, nil, &r, nil); err != nil {
				return nil, err
			}
			return commandResult(&r), nil
		case "wait", "lookup":
			if a.Action == "lookup" {
				p.Job, view.WaitMs = c.JobID(a.RequestID), 1
			}
			p.View = view
			err := c.Call(ctx, "job.wait", p, 0, nil, &r, nil)
			if err != nil {
				return nil, err
			}
			show.cut(ctx, c, &r, !a.Raw)
			return commandResult(&r), nil
		case "signal":
			if p.Signal = a.Signal; p.Signal == "" {
				p.Signal = "TERM"
			}
			return &r, c.Call(ctx, "job.signal", p, 0, nil, &r, nil)
		case "read":
			p.Stream, p.Offset, p.Limit = a.Stream, a.Offset, a.Limit
			if p.Limit <= 0 {
				p.Limit = 32 << 10
			}
			p.Limit = min(p.Limit, maxText)
			var rr wire.ReadResult
			b, err := c.Fetch(ctx, "job.read", p, &rr, int(min(p.Limit, maxText)))
			if err != nil {
				return nil, err
			}
			return text(obj{"size": rr.Size, "offset": rr.Offset, "length": rr.Length, "state": rr.State}, "data", b), nil
		}
		return nil, wire.Refuse("bad_request", "unknown action %q", a.Action)
	case "access_read":
		fp.Snapshot = a.Snapshot
		if fp.Limit <= 0 {
			fp.Limit = 64 << 10
		}
		fp.Limit = min(fp.Limit, maxText)
		b, err := c.Fetch(ctx, "fs.read", fp, &fr, int(fp.Limit))
		if err != nil {
			return nil, err
		}
		if fp.Snapshot != "" && (fr.Snapshot == "" || fr.Snapshot == "new" || fp.Snapshot != "new" && fr.Snapshot != fp.Snapshot) {
			return nil, wire.Refuse("bad_response", "host did not confirm the requested snapshot")
		}
		out := obj{"path": fr.Path, "size": fr.Size, "sha256": fr.SHA256, "offset": fr.Offset, "length": fr.Length, "eof": fr.EOF}
		if fr.Snapshot != "" {
			out["snapshot"] = fr.Snapshot
		}
		return text(out, "content", b), nil
	case "access_write":
		return &fr, c.WriteFile(ctx, fp, []byte(a.Content), &fr)
	case "access_edit":
		fp.Old, fp.New, fp.All = a.Old, a.New, a.All
		return &fr, c.Call(ctx, "fs.edit", fp, 0, nil, &fr, nil)
	case "access_list":
		return &fr, c.Call(ctx, "fs.list", fp, 0, nil, &fr, nil)
	}
	return nil, wire.Refuse("bad_request", "unknown tool %q", name)
}

// A tool can succeed in reporting a command that failed. Keep the raw exit
// details and distinguish missing evidence from a nonzero exit.
type commandAnswer struct {
	*wire.JobResult
	Outcome string `json:"outcome"`
}

func commandResult(r *wire.JobResult) commandAnswer {
	outcome := "unknown"
	switch r.State {
	case wire.Running:
		outcome = "running"
	case wire.Signaled:
		outcome = "failed"
	case wire.Exited:
		if r.ExitCode != nil {
			outcome = "failed"
			if *r.ExitCode == 0 && r.Reason == "" {
				outcome = "succeeded"
			}
		}
	}
	return commandAnswer{r, outcome}
}

// repeatable is an error of a call that had an id.
type repeatable struct {
	error
	id string
}

func (e *repeatable) Unwrap() error { return e.error }

func failed(err error) obj {
	we := asError(err)
	o := obj{"error": we}
	var r *repeatable
	if errors.As(err, &r) && we.Retry == "same_id" {
		o["id"] = r.id
	}
	return o
}

// everywhere runs one access_exec call on several hosts at once.
func (b *bridge) everywhere(ctx context.Context, hosts []string, raw json.RawMessage) any {
	out := make([]obj, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			var one obj
			json.Unmarshal(raw, &one)
			one["host"] = strings.TrimSpace(h)
			p, err := wire.Marshal(one)
			var v any
			if err == nil {
				v, err = b.call(ctx, "access_exec", p)
			}
			if out[i] = (obj{"host": one["host"], "result": v}); err != nil {
				out[i] = failed(err)
				out[i]["host"] = one["host"]
			}
		})
	}
	wg.Wait()
	return obj{"hosts": out}
}

// mcp serves the Model Context Protocol over stdio. Calls run concurrently on
// one connection per host.
func mcp(ctx context.Context) {
	b := &bridge{clients: map[string]*client.Client{}}
	var out sync.Mutex
	send := func(id json.RawMessage, key string, v any) {
		line, err := wire.Marshal(obj{"jsonrpc": "2.0", "id": id, key: v})
		if err != nil {
			return
		}
		out.Lock()
		defer out.Unlock()
		os.Stdout.Write(append(line, '\n'))
	}
	var wg sync.WaitGroup
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &m) != nil {
				send(json.RawMessage("null"), "error", obj{"code": -32700, "message": "parse error"})
			} else if m.ID != nil {
				switch m.Method {
				case "initialize":
					var p struct {
						V string `json:"protocolVersion"`
					}
					json.Unmarshal(m.Params, &p)
					if p.V == "" {
						p.V = "2025-06-18"
					}
					send(m.ID, "result", obj{"protocolVersion": p.V, "capabilities": obj{"tools": obj{}},
						"instructions": "Use access_guide for the feature guide and examples. Check access_info before optional operations. Use access_capacity for new jobs only. Recover existing jobs on the original worker with access_job lookup or observe.",
						"serverInfo":   obj{"name": "access", "version": wire.Software}})
				case "ping":
					send(m.ID, "result", obj{})
				case "tools/list":
					send(m.ID, "result", obj{"tools": tools})
				case "tools/call":
					var p struct {
						Name string          `json:"name"`
						Args json.RawMessage `json:"arguments"`
					}
					json.Unmarshal(m.Params, &p)
					// An existing session may still cache the previous tool names.
					if suffix, ok := strings.CutPrefix(p.Name, "axs_"); ok {
						p.Name = "access_" + suffix
					}
					if len(p.Args) == 0 {
						p.Args = json.RawMessage("{}")
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						v, err := b.call(ctx, p.Name, p.Args)
						if err != nil {
							v = failed(err)
						}
						t, _ := wire.Marshal(v)
						reply := obj{"content": []obj{{"type": "text", "text": string(t)}}, "isError": err != nil}
						// Keep the JSON text for older clients. Do not duplicate bulk file or log data.
						_, handoffResult := v.(*handoff)
						if _, ok := v.(commandAnswer); ok || handoffResult || p.Name == "access_exec" || p.Name == "access_capacity" || err != nil {
							reply["structuredContent"] = json.RawMessage(t)
						}
						send(m.ID, "result", reply)
					}()
				default:
					send(m.ID, "error", obj{"code": -32601, "message": fmt.Sprintf("unknown method %q", m.Method)})
				}
			}
		}
		if err != nil {
			wg.Wait()
			return
		}
	}
}
