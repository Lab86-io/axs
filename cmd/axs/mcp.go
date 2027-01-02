package main

import (
	"bufio"
	"bytes"
	"context"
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

	"github.com/Lab86-io/axs/internal/client"
	"github.com/Lab86-io/axs/internal/wire"
)

const maxText = 16 << 20 // far more than an agent can use of one answer

type obj = map[string]any

func str(d string) obj   { return obj{"type": "string", "description": d} }
func num(d string) obj   { return obj{"type": "integer", "description": d} }
func flagP(d string) obj { return obj{"type": "boolean", "description": d} }

func tool(name, desc string, required []string, props obj) obj {
	if props["host"] == nil {
		props["host"] = str("Saved host name, or an axs:// address. USER@NAME works too, if axs runs there as USER")
	}
	return obj{"name": name, "description": desc,
		"inputSchema": obj{"type": "object", "properties": props, "required": append([]string{"host"}, required...)}}
}

var tools = []obj{
	{"name": "axs_hosts", "description": "List the remote hosts that can be used: saved ones, and the user's own devices on their tailnet that run axs.",
		"inputSchema": obj{"type": "object", "properties": obj{}}},
	tool("axs_info", "Describe a host: OS, user, home, shell, and what this key may do there.", nil, obj{}),
	tool("axs_exec", "Run a command on a host. Give argv (no shell, no quoting) or script (run by the login shell, which axs_info names, or PowerShell on Windows). "+
		"Returns separate stdout and stderr, exit_code and state. If state is \"running\", the job continues on the host: follow it with axs_job. "+
		"Long output keeps its head and tail; read the omitted bytes with axs_job action=read. Escape codes and progress redraws are removed.",
		nil, obj{
			"host":       str("Saved host name, or an axs:// address. USER@NAME works too, if axs runs there as USER. Several names separated by commas run it on all of them at once"),
			"argv":       obj{"type": "array", "items": obj{"type": "string"}, "description": "Program and arguments, passed exactly as given"},
			"script":     str("Shell script, instead of argv"),
			"cwd":        str("Working directory. Defaults to the home directory"),
			"env":        obj{"type": "object", "additionalProperties": obj{"type": "string"}},
			"stdin":      str("Text to send as standard input"),
			"wait_ms":    num("Return after this long even if still running. Default 30000"),
			"timeout_ms": num("Kill the job after this long. Default: never"),
			"raw":        flagP("Keep escape codes and progress redraws"),
			"head":       num("Lines to keep from the start of each stream"),
			"tail":       num("Lines to keep from the end of each stream. Without head and tail, a long stream keeps its first and last 8192 bytes"),
			"id": str("Makes the call safe to repeat. Choose 16-64 characters of [A-Za-z0-9_-], new for each piece of work. The same call with the same id runs at most once on each host: " +
				"a repeat returns the first run, with replayed=true. Keep every other argument the same: another command or wait_ms fails with id_conflict and runs nothing, and another head or tail may too. " +
				"Use it for what must not happen twice. An error with retry=same_id that had no id names the one to repeat with"),
		}),
	tool("axs_job", "Follow up on a job: wait for it, read a byte range of its output, signal it, or list recent jobs.",
		[]string{"action"}, obj{
			"action":  obj{"type": "string", "enum": []string{"wait", "read", "signal", "list"}},
			"job":     str("Job id"),
			"wait_ms": num("wait: return after this long. Default 30000"),
			"stream":  obj{"type": "string", "enum": []string{"stdout", "stderr"}},
			"offset":  num("read: first byte"),
			"limit":   num("read: number of bytes. Default 32768"),
			"signal":  str("signal: for example TERM, INT or KILL. Default TERM"),
		}),
	tool("axs_terminal", "Use a program that needs a terminal: a REPL, an installer that asks questions, an editor, another agent. "+
		"action=open starts one and returns its screen as text. Then use its job id: action=type presses keys and returns the new screen, action=screen only looks. "+
		"It keeps running until its program exits or axs_job action=signal ends it. People can watch and join it with: axs attach HOST JOB.",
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
		}),
	tool("axs_read", "Read a remote file. Returns its text and sha256.", []string{"path"}, obj{
		"path": str("Absolute path, or one starting with ~/"), "offset": num("First byte"), "limit": num("Number of bytes. Default 65536")}),
	tool("axs_write", "Create or replace a remote file atomically.", []string{"path", "content"}, obj{
		"path": str("Absolute path, or one starting with ~/"), "content": str("New content"),
		"if_match": str("Only write if the current file has this sha256, or \"absent\" to only create"),
		"mkdirs":   flagP("Create missing parent directories")}),
	tool("axs_edit", "Replace exact text in a remote file. Fails if the text is missing, or occurs more than once without all=true.",
		[]string{"path", "old", "new"}, obj{
			"path": str("Absolute path, or one starting with ~/"), "old": str("Exact text to replace"), "new": str("Replacement"),
			"all": flagP("Replace every occurrence"), "if_match": str("Only edit if the current file has this sha256")}),
	tool("axs_list", "List a remote directory.", []string{"path"}, obj{"path": str("Absolute path, or one starting with ~/")}),
}

type toolArgs struct {
	Host    string            `json:"host"`
	Argv    []string          `json:"argv"`
	Script  string            `json:"script"`
	Cwd     string            `json:"cwd"`
	Env     map[string]string `json:"env"`
	Stdin   *string           `json:"stdin"`
	ID      string            `json:"id"`
	WaitMs  int64             `json:"wait_ms"`
	Timeout int64             `json:"timeout_ms"`
	Head    int               `json:"head"`
	Tail    int               `json:"tail"`
	Action  string            `json:"action"`
	Job     string            `json:"job"`
	Stream  string            `json:"stream"`
	Offset  int64             `json:"offset"`
	Limit   int64             `json:"limit"`
	Signal  string            `json:"signal"`
	Path    string            `json:"path"`
	Content string            `json:"content"`
	IfMatch string            `json:"if_match"`
	Mkdirs  bool              `json:"mkdirs"`
	Old     string            `json:"old"`
	New     string            `json:"new"`
	All     bool              `json:"all"`
	Raw     bool              `json:"raw"`
	Text    string            `json:"text"`
	Keys    []string          `json:"keys"`
	Settle  *int64            `json:"settle_ms"`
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
	if name == "axs_hosts" {
		_, err := loadHosts()
		b.near.look(ctx, 1500*time.Millisecond)
		return obj{"hosts": b.near.hosts()}, err
	}
	var a toolArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, wire.Refuse("bad_request", "%v", err)
	}
	if name == "axs_exec" && a.ID != "" && !wire.ValidID(a.ID) {
		return nil, wire.Refuse("bad_request", "id must be 16-64 characters of [A-Za-z0-9_-]")
	}
	if hosts := strings.Split(a.Host, ","); len(hosts) > 1 {
		if name != "axs_exec" {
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
		if name == "axs_terminal" {
			a.WaitMs = 10000
		}
	}
	show := excerpt{max(a.Head, 0), max(a.Tail, 0)}
	view := show.view(a.WaitMs, !a.Raw)
	fp := wire.FSParams{Path: a.Path, Offset: a.Offset, Limit: a.Limit, IfMatch: a.IfMatch, Mkdirs: a.Mkdirs}
	var fr wire.FSResult
	switch name {
	case "axs_info":
		var i wire.Info
		return &i, c.Call(ctx, "info", struct{}{}, 0, nil, &i, nil)
	case "axs_exec":
		var in func() io.Reader
		if a.Stdin != nil {
			in = func() io.Reader { return bytes.NewReader([]byte(*a.Stdin)) }
		}
		if a.ID == "" {
			a.ID = client.NewID()
		}
		r, err := c.Exec(ctx, a.ID, wire.ExecParams{Argv: a.Argv, Script: a.Script, Cwd: a.Cwd, Env: a.Env, TimeoutMs: a.Timeout, View: view}, in)
		if err != nil {
			return nil, &repeatable{err, a.ID}
		}
		show.cut(ctx, c, r, !a.Raw)
		return r, nil
	case "axs_terminal":
		p := wire.JobParams{Job: a.Job, SettleMs: 400, View: wire.View{WaitMs: a.WaitMs}}
		if a.Settle != nil {
			p.SettleMs = *a.Settle
		}
		op := "job.screen"
		switch a.Action {
		case "open":
			r, err := c.Exec(ctx, client.NewID(), wire.ExecParams{Argv: a.Argv, Cwd: a.Cwd, Env: a.Env,
				PTY: &wire.PTY{Rows: 40, Cols: 120}, View: wire.View{WaitMs: 1}}, nil)
			if err != nil {
				return nil, err
			}
			p.Job = r.Job
		case "type":
			op, p.Input, p.Keys = "job.input", a.Text, a.Keys
		case "screen":
		default:
			return nil, wire.Refuse("bad_request", "unknown action %q", a.Action)
		}
		var s wire.Screen
		return &s, c.Call(ctx, op, p, 0, nil, &s, nil)
	case "axs_job":
		p := wire.JobParams{Job: a.Job}
		var r wire.JobResult
		switch a.Action {
		case "list":
			l := []wire.JobResult{}
			err := c.Call(ctx, "job.list", p, 0, nil, &l, nil)
			return obj{"jobs": l}, err
		case "wait":
			p.View = view
			err := c.Call(ctx, "job.wait", p, 0, nil, &r, nil)
			if err == nil {
				show.cut(ctx, c, &r, !a.Raw)
			}
			return &r, err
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
	case "axs_read":
		if fp.Limit <= 0 {
			fp.Limit = 64 << 10
		}
		fp.Limit = min(fp.Limit, maxText)
		b, err := c.Fetch(ctx, "fs.read", fp, &fr, int(fp.Limit))
		if err != nil {
			return nil, err
		}
		return text(obj{"path": fr.Path, "size": fr.Size, "sha256": fr.SHA256, "offset": fr.Offset, "length": fr.Length, "eof": fr.EOF}, "content", b), nil
	case "axs_write":
		return &fr, c.WriteFile(ctx, fp, []byte(a.Content), &fr)
	case "axs_edit":
		fp.Old, fp.New, fp.All = a.Old, a.New, a.All
		return &fr, c.Call(ctx, "fs.edit", fp, 0, nil, &fr, nil)
	case "axs_list":
		return &fr, c.Call(ctx, "fs.list", fp, 0, nil, &fr, nil)
	}
	return nil, wire.Refuse("bad_request", "unknown tool %q", name)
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

// everywhere runs one axs_exec call on several hosts at once.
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
				v, err = b.call(ctx, "axs_exec", p)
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
						"serverInfo": obj{"name": "axs", "version": wire.Software}})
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
						send(m.ID, "result", obj{"content": []obj{{"type": "text", "text": string(t)}}, "isError": err != nil})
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
