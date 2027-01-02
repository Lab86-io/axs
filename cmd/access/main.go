// Command access is the Access client, server and MCP bridge.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/relay"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/term"
	"github.com/Lab86-io/access/internal/wire"
)

const usage = `access - remote shells and commands for people and agents

Start
  access                             search your machines and open a terminal on one
  access find [TEXT] [--json]        list the machines on your tailnet and local network
  access pair                        show a code that lets one other machine in
      --relay ADDRESS (from any network; see access relay)  --local (without the relay of this machine)
  access pair [HOST] CODE            use that code on the other machine
  access up [USER@]HOST [--tailnet]  set a machine up over your existing ssh login
  access HOST                        open a terminal that survives a lost connection;
                                     offers to set HOST up first if only ssh knows it
  access HOST [-n] CMD ARG...        run one command, or "one quoted command line"; -n as with ssh
  access HOST -p "PROMPT"            have the coding agent on HOST answer a prompt

Terminals (they keep running when you leave)
  access shell HOST [-- ARGV...]     same as access HOST
  access attach HOST [JOB]           come back to one, from any machine
  access show FILE|URL               inside a terminal: open it on the viewer's machine
  access ui                          all machines and terminals in a browser
      --listen ADDR --qr (for a phone)  --keep-link (the same link every time)

Agents
  access ask HOST "PROMPT"           open claude, codex, gemini, cursor-agent or opencode there with a prompt
      -p (print the answer)  --with NAME (or $ACCESS_AGENT)  --cwd DIR  -- OPTIONS (for the agent)
      --here (the agent runs on this machine and works on HOST)
  access capacity HOST[,HOST...]     compare saved hosts for a new job without running it
      --timeout DUR  --os OS  --arch ARCH  --min-memory-mib N
  access mcp                         MCP server on stdio
  access skill                       print instructions to give an agent
      --install (for the agents on this machine, where they find it)  --force (replace an edited one)

Commands
  access run  HOST [-c SCRIPT | -- ARGV...]    stream output, pass the exit code
  access exec HOST[,HOST...] [-c SCRIPT | -- ARGV...]    print one JSON result per host
      SCRIPT runs in the login shell there, as with ssh; ARGV in no shell at all
      --cwd DIR  --env K=V  --timeout DUR (kill after)
      -n (leave stdin alone, as in a loop that reads it)
      -i (exec: wait for stdin however long it takes, and not only as long as --wait)
      --wait DUR (exec: return "running" after)  --id ID (16-64 characters)
      --head LINES  --tail LINES (exec: show only the start or the end of the output)
      --clean (drop escape codes and progress redraws)  --pty (exec: with a screen)
  access jobs HOST                   access wait HOST JOB [--wait DUR] [--head LINES] [--tail LINES]
  access jobs HOST --id REQUEST_ID   look up an exec result without running anything
  access share HOST JOB READER_KEY --ttl DUR   allow one observer for 1s to 24h
  access observe HOST JOB            get a shared job's current result without control
  access unshare HOST JOB READER_KEY           end this observer's access
  access kill HOST JOB [--signal TERM]
  access output HOST JOB [--stream stderr] [--offset N] [--limit N]
  access screen HOST JOB [--settle 300ms]      print a terminal's screen as text
  access type HOST JOB [--text T] [KEY...]     press keys, then print the screen

Files
  access cp FILE... HOST:PATH        copy files and folders there; sends only what changed
  access cp HOST:PATH... FILE        copy them here
  access read HOST PATH [--offset N] [--limit N]
  access write HOST PATH [--if-match SHA|absent] [--mkdirs]   (body on stdin)
  access edit HOST PATH --old TEXT --new TEXT [--all] [--if-match SHA]
  access ls HOST [PATH]              access stat HOST PATH

Ports
  access forward HOST [BIND:]PORT[:TARGET:PORT]...    reach a port on or near HOST
      --auto (every port a program there opens)  --socks PORT
      --reverse (let HOST reach a port here)
  access ports HOST                  what is listening there
  access proxy HOST [TARGET:PORT]    for ssh's ProxyCommand; default localhost:22
  access ssh-config HOST             config that makes plain ssh survive drops too
      --install (add it to ~/.ssh/config, for "ssh HOST.access")  --remove

Machines and access
  access pipe                       carry a connection over stdin and stdout
  access host ls                     access host rm NAME        access info HOST (and how it is reached)
  access host trust NAME             open what it shows without asking (distrust undoes it)
  access host add NAME access://KEY@ADDR[:PORT] [--relay] [-- VIA COMMAND...]
  access race HOST                   time access against ssh on your own link
  access grant HOST KEY --ttl 1h [--op OP] [--exec "git status"] [--path DIR] [--net HOST:PORT]
  access id                          this machine's key
  access completion bash|zsh|fish|powershell
  access help                        print this reference
  access version                     print the local build

On the machine you connect to
  access service install [--listen ADDR] [--tailnet]    access service uninstall|status
  access serve [--listen :7422 | --listen tailscale]
      serve and service install: --max-jobs N (1-256)  --audit-metadata
  access authorize                   list who may connect
  access authorize tailnet[:DEVICE]  let in your own devices on your tailnet, or one of them
  access authorize KEY [--name N]    let in one key; access address prints what that client needs
  access revoke KEY|NAME|tailnet
      Limits, for pair and authorize: --op OP  --exec "CMD ARG"  --path DIR  --net HOST:PORT  --ttl DUR

From anywhere, without an open port
  access relay serve [--listen HOST:PORT] [--name HOST]    run a relay on a machine with a public address
      --rate MBIT (for one connection)  --total MBIT
  access relay on ADDRESS            let others reach this machine through it; ADDRESS is what serve shows
  access relay                       is this machine reachable from anywhere?  access relay off

HOST is a saved name, a device on your tailnet or an access:// address. USER@HOST works if access runs there as USER. State lives in $ACCESS_HOME, an existing ~/.axs or ~/.access.
In a terminal, Enter then ~. leaves, ~o opens what a program offered, ~? helps.
Exit codes: the command's own; 128+N if signaled; 75 still running; 255 access error.
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(s string) error { *l = append(*l, s); return nil }

func home() string {
	if h := os.Getenv("ACCESS_HOME"); h != "" {
		return h
	}
	h, err := os.UserHomeDir()
	if err != nil {
		die(err)
	}
	// Keep the original identity and host pins even if "up" or a file
	// transfer has already created ~/.access/bin or ~/.access/paste.
	legacy := filepath.Join(h, ".axs")
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		return legacy
	}
	return filepath.Join(h, ".access")
}

// printJSON also escapes the control characters JSON lets through, since hosts
// choose much of this text and a terminal would act on them.
func printJSON(w io.Writer, v any) {
	b, _ := wire.Marshal(v)
	var out strings.Builder
	for _, r := range string(b) {
		if r >= 0x7f && r < 0xa0 {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	fmt.Fprintln(w, out.String())
}

// safe is for text from a host that goes to the terminal as it is.
func safe(s string) string { return screen.Printable(s, 1000) }

func die(err error) {
	var we *wire.Error
	if errors.As(err, &we) {
		printJSON(os.Stderr, map[string]any{"error": we})
	} else {
		fmt.Fprintln(os.Stderr, "access:", safe(err.Error()))
	}
	os.Exit(255)
}

func identity() *ident.Identity {
	id, err := ident.LoadOrCreate(filepath.Join(home(), "id_ed25519"))
	if err != nil {
		die(err)
	}
	return id
}

func hostsPath() string { return filepath.Join(home(), "hosts.json") }

// hostEntry is a saved machine. Early versions stored only the address.
type hostEntry struct {
	Addr string   `json:"addr"`
	Via  []string `json:"via,omitempty"` // command that reaches it when no port is open
	SSH  []string `json:"ssh,omitempty"` // arguments that make ssh reach it, for access race

	Trust bool `json:"trust,omitempty"` // files and links it shows open without asking

	Relay string `json:"relay,omitempty"` // access:// address of a relay that it is connected to

	User string `json:"user,omitempty"` // whom access runs as there, once USER@NAME asked
}

func (h *hostEntry) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &h.Addr)
	}
	type plain hostEntry
	return json.Unmarshal(b, (*plain)(h))
}

func loadHosts() (map[string]hostEntry, error) {
	m := map[string]hostEntry{}
	b, err := readFile(hostsPath())
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	} else if err != nil {
		return nil, err
	}
	return m, json.Unmarshal(b, &m)
}

func hostNames() []string {
	m, _ := loadHosts()
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func saveHost(name string, h hostEntry) error {
	return changeHosts(func(m map[string]hostEntry) error { m[name] = h; return nil })
}

// changeHosts changes the saved machines.
func changeHosts(change func(map[string]hostEntry) error) error {
	return inTurn(hostsPath(), func() error {
		m, err := loadHosts()
		if err != nil {
			return err
		}
		if err := change(m); err != nil {
			return err
		}
		return saveFile(hostsPath(), m)
	})
}

// inTurn runs do, which reads a file, changes it and writes it back. Others wait
// for it: one command may look up several machines at once, and several commands
// may run side by side.
func inTurn(path string, do func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	l, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close() // which gives up the lock
	if err := lockFile(l); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("locking %s: %w", l.Name(), err)
	}
	return do()
}

func saveFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return replaceFile(path, append(b, '\n'), 0o600)
}

// readFile reads a file that other commands may replace at any time.
func readFile(path string) (b []byte, err error) {
	err = insist(func() error { b, err = os.ReadFile(path); return err })
	return b, err
}

// replaceFile writes a file as a whole, also if others read or write it at once.
func replaceFile(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close(), os.Chmod(f.Name(), mode)); err == nil {
		err = insist(func() error { return os.Rename(f.Name(), path) })
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

func lookup(name string) (ident.Address, hostEntry, error) {
	h := hostEntry{Addr: name}
	if !strings.HasPrefix(name, "access://") && !strings.HasPrefix(name, "axs://") {
		m, err := loadHosts()
		if err != nil {
			return ident.Address{}, h, err
		}
		user, host := splitUser(name)
		var ok bool
		if h, ok = m[name]; ok {
			user = ""
		} else if user != "" {
			var names []string
			for n, x := range m { // saved as HOST, by access up USER@HOST
				if len(x.SSH) > 0 && x.SSH[len(x.SSH)-1] == name {
					h, ok = x, true
					names = append(names, n)
					user = "" // ssh logged in as that one
				}
			}
			if len(names) > 1 { // such as containers that differ only in their port
				sort.Strings(names)
				return ident.Address{}, hostEntry{}, wire.Refuse("unknown_host", "%s could be any of these saved machines: %s; use one of those names", name, strings.Join(names, ", "))
			}
		}
		if !ok && user != "" {
			h, ok = m[host]
		}
		if !ok {
			if h, err = meet(context.Background(), name); err != nil {
				if offering && offer(context.Background(), name, err) {
					return lookup(name)
				}
				return ident.Address{}, h, err
			}
		}
		if user != "" {
			if err := runsAs(h, host, user); err != nil {
				return ident.Address{}, h, err
			}
		}
	}
	a, err := ident.ParseAddress(h.Addr)
	if err == nil && a.Addr == "" && len(h.Via) == 0 && h.relay().Key == "" {
		err = fmt.Errorf("%s can only be reached through a relay, and there is none", name)
	}
	return a, h, err
}

// splitUser splits USER@HOST. user is empty if the name has none.
func splitUser(name string) (user, host string) {
	if i := strings.LastIndexByte(name, '@'); i > 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}

// runsAs refuses a machine where access runs as somebody else. The server is one
// user's, and everything happens as that user, whatever name people ask for.
func runsAs(h hostEntry, host, user string) error {
	if h.User == user {
		return nil // its key is in the home folder of that user, so this stays true
	}
	a, err := ident.ParseAddress(h.Addr)
	if err != nil {
		return err
	}
	c := dialEntry(a, h)
	defer c.Close()
	ctx, stop := context.WithTimeout(context.Background(), 25*time.Second) // the way may be through ssh
	defer stop()
	var i wire.Info
	if err := c.Call(ctx, "info", struct{}{}, 0, nil, &i, nil); err != nil {
		e := *asError(err)
		e.Executed = wire.ExecNo // it was only asked who it is
		return &e
	}
	is, same := i.User, i.User == user
	if i.OS == "windows" { // DOMAIN\name, in any case
		is = is[strings.LastIndexByte(is, '\\')+1:]
		same = strings.EqualFold(is, user) || strings.EqualFold(i.User, user)
	}
	if !same {
		return wire.Refuse("wrong_user", "access on %s runs as %s, not as %s, so nothing was done; use %s without a user, and sudo there if you need another one", host, is, user, host)
	}
	changeHosts(func(m map[string]hostEntry) error { // not being able to remember it does no harm
		for n, x := range m {
			if x.Addr == h.Addr {
				x.User = user
				m[n] = x
			}
		}
		return nil
	})
	return nil
}

// offering is set for commands that a person runs, where a machine without access
// can be set up on the way.
var offering bool

func dial(name string) (*client.Client, error) {
	a, h, err := lookup(name)
	if err != nil {
		return nil, err
	}
	return dialEntry(a, h), nil
}

func dialEntry(a ident.Address, h hostEntry) *client.Client {
	sessions := filepath.Join(home(), "sessions")
	if os.Getenv("ACCESS_NO_0RTT") != "" {
		sessions = ""
	}
	c := client.New(identity(), a, sessions)
	c.Grant, c.Via, c.Relay = os.Getenv("ACCESS_GRANT"), h.Via, h.relay()
	return c
}

// args is a parsed command line: positionals, plus everything after "--".
type args struct {
	pos  []string
	rest []string
}

func parse(fs *flag.FlagSet, in []string) args {
	var a args
	for i, x := range in {
		if x == "--" {
			in, a.rest = in[:i], in[i+1:]
			break
		}
	}
	fs.SetOutput(io.Discard)
	for { // flags may come before or after positionals
		if err := fs.Parse(in); err != nil {
			die(fmt.Errorf("%s: %w", fs.Name(), err))
		}
		if fs.NArg() == 0 {
			return a
		}
		a.pos = append(a.pos, fs.Arg(0))
		in = fs.Args()[1:]
	}
}

func (a args) need(n int, form string) {
	if len(a.pos) != n {
		die(fmt.Errorf("usage: access %s", form))
	}
}

// Older service definitions and automation may still provide AXS_*.
// Explicit values, including empty ones, take precedence over legacy values.
func legacyEnv() {
	for _, suffix := range strings.Fields("AGENT DIST GRANT HOME IMAGES JOB NO_0RTT NO_CLIPBOARD NO_PREDICT NO_SHOW RELAY RELEASES SERVICE_LABEL SHELL SHOW TAILSCALE") {
		if _, set := os.LookupEnv("ACCESS_" + suffix); !set {
			if legacy, ok := os.LookupEnv("AXS_" + suffix); ok {
				os.Setenv("ACCESS_"+suffix, legacy)
			}
		}
	}
}

func main() {
	legacyEnv()
	os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	ctx := context.Background()
	if len(os.Args) < 2 {
		if !term.IsTerminal() {
			fmt.Print(usage)
			os.Exit(2)
		}
		cmdPick(ctx, "")
		return
	}
	cmd, in := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	offering = slices.Contains([]string{"shell", "run", "ask", "cp", "forward"}, cmd) || !slices.Contains(commands, cmd)
	switch cmd {
	case "capacity":
		cmdCapacity(ctx, fs, in)
	case "exec", "run":
		cmdRun(ctx, cmd, fs, in)
	case "shell":
		a := parse(fs, in)
		a.need(1, "shell HOST")
		cmdShell(ctx, a.pos[0], "", a.rest)
	case "attach":
		a := parse(fs, in)
		if len(a.pos) == 1 {
			a.pos = append(a.pos, latestTerminal(ctx, a.pos[0]))
		}
		a.need(2, "attach HOST [JOB]")
		cmdShell(ctx, a.pos[0], a.pos[1], nil)
	case "screen", "type":
		cmdScreen(ctx, cmd, fs, in)
	case "forward":
		cmdForward(ctx, fs, in)
	case "ports":
		a := parse(fs, in)
		a.need(1, "ports HOST")
		var out []wire.Port
		call(ctx, a.pos[0], "tcp.ports", nil, &out)
		for _, p := range out {
			printJSON(os.Stdout, p)
		}
	case "proxy":
		cmdProxy(ctx, fs, in)
	case "ssh-config":
		cmdSSHConfig(fs, in)
	case "show":
		cmdShow(fs, in)
	case "ui":
		cmdUI(ctx, fs, in)
	case "up":
		cmdUp(ctx, fs, in)
	case "find":
		cmdFind(ctx, fs, in)
	case "pair":
		cmdPair(ctx, fs, in)
	case "relay":
		cmdRelay(ctx, fs, in)
	case "ask":
		cmdAsk(ctx, fs, in)
	case "completion":
		cmdCompletion(fs, in)
	case "cp":
		cmdCopy(ctx, fs, in)
	case "service":
		cmdService(fs, in)
	case "race":
		cmdRace(ctx, fs, in)
	case "skill":
		cmdSkill(fs, in)
	case "address":
		cmdAddress(fs, in)
	case "pipe":
		cmdPipe(fs, in)
	case "share", "unshare", "observe":
		cmdRecovery(ctx, cmd, fs, in)
	case "jobs", "wait", "kill", "output":
		cmdJobs(ctx, cmd, fs, in)
	case "read", "write", "edit", "ls", "stat":
		cmdFiles(ctx, cmd, fs, in)
	case "info":
		a := parse(fs, in)
		a.need(1, "info HOST")
		cmdInfo(ctx, a.pos[0])
	case "id":
		fmt.Println(identity().Pub)
	case "host":
		cmdHost(fs, in)
	case "grant":
		cmdGrant(fs, in)
	case "authorize", "revoke":
		cmdAuthorize(cmd, fs, in)
	case "serve":
		cmdServe(fs, in)
	case "mcp":
		mcp(ctx)
	case "version", "--version":
		fmt.Println(wire.Software)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		// "access HOST" and "access HOST CMD ARG...", as with ssh.
		if _, _, err := lookup(cmd); err != nil {
			var we *wire.Error
			if errors.As(err, &we) && we.Code == "unknown_host" {
				die(fmt.Errorf("%s; access help lists the commands", we.Message))
			}
			die(err)
		}
		to := []string{cmd}
		if len(in) > 1 && (in[0] == "-n" || in[0] == "-i") {
			to, in = append(to, in[0]), in[1:]
		}
		switch {
		case len(in) == 0 || len(in) == 1 && in[0] == "--":
			cmdShell(ctx, cmd, "", nil)
		case in[0] == "-p" || in[0] == "--print":
			cmdAsk(ctx, fs, append([]string{cmd}, in...))
		case in[0] == "--":
			cmdRun(ctx, "run", fs, append(to, in...))
		case len(in) == 1 && strings.ContainsAny(in[0], " \t\n|&;<>()$`"):
			cmdRun(ctx, "run", fs, append(to, "-c", in[0])) // one string with a command line in it, as people give ssh
		default:
			cmdRun(ctx, "run", fs, append(append(to, "--"), in...))
		}
	}
}

func cmdInfo(ctx context.Context, host string) {
	c, err := dial(host)
	if err != nil {
		die(err)
	}
	defer c.Close()
	var out struct {
		wire.Info
		Route string `json:"route"`
	}
	if err := c.Call(ctx, "info", struct{}{}, 0, nil, &out.Info, nil); err != nil {
		c.Close()
		die(err)
	}
	way := func() string { return relay.Route(c.Conn()) }
	for t := time.Now(); way() == relay.Relayed && time.Since(t) < 3*time.Second; { // the two ends may still find each other
		time.Sleep(50 * time.Millisecond)
	}
	switch way() {
	case relay.Relayed:
		out.Route = "through the relay"
	case relay.Direct:
		out.Route = "direct, found with the relay's help"
	default:
		if out.Route = "direct"; c.Conn() != nil {
			out.Route += " over " + c.Conn().Proto()
		}
		if len(c.Via) > 0 {
			out.Route = "through " + c.Via[0]
		}
	}
	printJSON(os.Stdout, out)
}

func call(ctx context.Context, host, op string, params, out any) {
	c, err := dial(host)
	if err != nil {
		die(err)
	}
	defer c.Close()
	if params == nil {
		params = struct{}{}
	}
	if err := c.Call(ctx, op, params, 0, nil, out, nil); err != nil {
		c.Close()
		die(err)
	}
}

func exitCode(r *wire.JobResult) int {
	switch {
	case r.State == wire.Running:
		return 75
	case r.ExitCode != nil:
		return *r.ExitCode
	case r.Signal != "":
		return 128 + sigNum(r.Signal)
	}
	return 255
}

func cmdRun(ctx context.Context, cmd string, fs *flag.FlagSet, in []string) {
	var p wire.ExecParams
	var env list
	script := fs.String("c", "", "")
	stdin := optFlag{"pipe"} // as ssh does, but not from a terminal
	fs.Var(&stdin, "i", "")
	fs.BoolFunc("n", "", func(string) error { return stdin.Set("false") })
	pty := fs.Bool("pty", false, "")
	clean := fs.Bool("clean", false, "")
	timeout := fs.Duration("timeout", 0, "")
	wait := fs.Duration("wait", 60*time.Second, "")
	id := fs.String("id", client.NewID(), "")
	fs.StringVar(&p.Cwd, "cwd", "", "")
	fs.Var(&env, "env", "")
	show := lineFlags(fs)
	a := parse(fs, in)
	if len(a.pos) == 2 && *script == "" && a.rest == nil { // access run HOST "make test"
		a.pos, *script = a.pos[:1], a.pos[1]
	}
	a.need(1, cmd+" HOST [-c SCRIPT | -- ARGV...]")
	switch {
	case *script != "" && a.rest != nil:
		die(errors.New("use -c or --, not both"))
	case *script != "":
		p.Script = *script
	case len(a.rest) > 0:
		p.Argv = a.rest
	case *pty:
	default:
		die(errors.New("nothing to run: give -c SCRIPT or -- ARGV..."))
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			die(fmt.Errorf("--env %q must be K=V", kv))
		}
		if p.Env == nil {
			p.Env = map[string]string{}
		}
		p.Env[k] = v
	}
	p.TimeoutMs = timeout.Milliseconds()
	if cmd != "exec" {
		if *show != (excerpt{}) {
			die(errors.New("--head and --tail are for access exec; access run shows everything as it comes"))
		}
		p.Clean = *clean
	}
	useStdin, patience := !*pty && stdin.on(hasInput) || stdin.v == "true", *wait
	if stdin.v == "true" {
		patience = 0 // no limit
	}
	if cmd == "exec" {
		p.View = show.view(wait.Milliseconds(), *clean)
		if *pty {
			p.PTY = &wire.PTY{Rows: 40, Cols: 120}
		}
		var body func() io.Reader
		if useStdin {
			body = readInput(os.Stdin, patience)
		}
		if hosts := strings.Split(a.pos[0], ","); len(hosts) > 1 {
			os.Exit(fanOut(ctx, hosts, *id, p, body, *show, *clean))
		}
		c, err := dial(a.pos[0])
		if err != nil {
			die(err)
		}
		r, err := c.Exec(ctx, *id, p, body)
		if err == nil {
			show.cut(ctx, c, r, *clean)
		}
		c.Close()
		if err != nil {
			die(err)
		}
		printJSON(os.Stdout, r)
		os.Exit(exitCode(r))
	}
	c, err := dial(a.pos[0])
	if err != nil {
		die(err)
	}
	var r *wire.JobResult
	{
		ctl := make(chan wire.Control, 4)
		go forwardSignals(ctl)
		s := client.Streams{Stdout: os.Stdout, Stderr: os.Stderr, Control: ctl}
		if useStdin {
			s.Stdin = streamInput(os.Stdin, patience)
		}
		r, err = c.Run(ctx, p, s)
	}
	c.Close()
	if err != nil {
		die(err)
	}
	if r.Reason != "" {
		fmt.Fprintf(os.Stderr, "access: job %s: %s\n", safe(r.Job), safe(r.Reason))
	}
	os.Exit(exitCode(r))
}

// forwardSignals sends Ctrl-C to the remote job. A second one quits locally and
// leaves the job as it is.
func forwardSignals(ctl chan<- wire.Control) {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	n := 0
	for sig := range ch {
		if n++; n > 1 {
			os.Exit(130)
		}
		ctl <- wire.Control{Signal: sigName(sig.(syscall.Signal))}
	}
}

// optFlag is a flag that is off, on, or "on if stdin is a pipe".
type optFlag struct{ v string }

func (f *optFlag) String() string     { return f.v }
func (f *optFlag) Set(s string) error { f.v = s; return nil }
func (f *optFlag) IsBoolFlag() bool   { return true }
func (f *optFlag) on(auto func() bool) bool {
	return f.v == "true" || f.v == "pipe" && auto()
}

// fanOut runs the same command on several hosts at once.
func fanOut(ctx context.Context, hosts []string, id string, p wire.ExecParams, body func() io.Reader, show excerpt, clean bool) int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	worst := 0
	for _, h := range hosts {
		wg.Go(func() {
			line, code := map[string]any{"host": h}, 255
			c, err := dial(h)
			if err == nil {
				var r *wire.JobResult
				if r, err = c.Exec(ctx, id, p, body); err == nil {
					show.cut(ctx, c, r, clean)
					line["result"], code = r, exitCode(r)
				}
				c.Close()
			}
			if err != nil {
				line["error"] = asError(err)
			}
			mu.Lock()
			defer mu.Unlock()
			printJSON(os.Stdout, line)
			worst = max(worst, code)
		})
	}
	wg.Wait()
	return worst
}

func asError(err error) *wire.Error {
	var we *wire.Error
	if !errors.As(err, &we) {
		we = wire.Refuse("local_error", "%v", err)
	}
	return we
}

type handoff struct {
	Host string `json:"host"`
	wire.ShareResult
}

func cmdRecovery(ctx context.Context, cmd string, fs *flag.FlagSet, in []string) {
	var ttl time.Duration
	form := cmd + " HOST JOB READER_KEY"
	if cmd == "share" {
		fs.DurationVar(&ttl, "ttl", 0, "time to allow observation")
		form += " --ttl DUR"
	}
	a := parse(fs, in)
	if cmd == "observe" {
		a.need(2, "observe HOST JOB")
		var r wire.JobResult
		call(ctx, a.pos[0], "job.observe", wire.ObserveParams{Job: a.pos[1]}, &r)
		printJSON(os.Stdout, r)
		return
	}
	a.need(3, form)
	if cmd == "share" && (ttl < time.Second || ttl > 24*time.Hour) {
		die(errors.New("--ttl must be between 1s and 24h"))
	}
	p := wire.ShareParams{Job: a.pos[1], Reader: a.pos[2], TTLms: ttl.Milliseconds()}
	out := handoff{Host: a.pos[0]}
	call(ctx, out.Host, "job."+cmd, p, &out.ShareResult)
	printJSON(os.Stdout, out)
}

func cmdJobs(ctx context.Context, cmd string, fs *flag.FlagSet, in []string) {
	var p wire.JobParams
	var requestID string
	if cmd == "jobs" {
		fs.Func("id", "look up an exec request", func(id string) error {
			if !wire.ValidID(id) {
				return errors.New("id must be 16-64 characters of [A-Za-z0-9_-]")
			}
			requestID = id
			return nil
		})
	}
	wait := fs.Duration("wait", 60*time.Second, "")
	fs.StringVar(&p.Signal, "signal", "TERM", "")
	fs.StringVar(&p.Stream, "stream", "stdout", "")
	fs.Int64Var(&p.Offset, "offset", 0, "")
	fs.Int64Var(&p.Limit, "limit", 0, "")
	show := lineFlags(fs)
	a := parse(fs, in)
	if cmd == "jobs" && requestID == "" {
		a.need(1, "jobs HOST [--id REQUEST_ID]")
		out := []wire.JobResult{}
		call(ctx, a.pos[0], "job.list", nil, &out)
		for _, j := range out {
			printJSON(os.Stdout, j)
		}
		return
	}
	if cmd == "jobs" {
		a.need(1, "jobs HOST --id REQUEST_ID")
		// A zero wait blocks until exit. Use the shortest positive wait.
		*wait = time.Millisecond
	} else {
		a.need(2, cmd+" HOST JOB")
		p.Job = a.pos[1]
	}
	var r wire.JobResult
	switch cmd {
	case "wait", "jobs":
		p.View = show.view(wait.Milliseconds(), false)
		c, err := dial(a.pos[0])
		if err != nil {
			die(err)
		}
		if cmd == "jobs" {
			p.Job = c.JobID(requestID)
		}
		if err = c.Call(ctx, "job.wait", p, 0, nil, &r, nil); err == nil {
			show.cut(ctx, c, &r, false)
		}
		c.Close()
		if err != nil {
			die(err)
		}
		printJSON(os.Stdout, r)
		if cmd == "wait" {
			os.Exit(exitCode(&r))
		}
	case "kill":
		call(ctx, a.pos[0], "job.signal", p, &r)
		printJSON(os.Stdout, r)
	case "output":
		c, err := dial(a.pos[0])
		if err != nil {
			die(err)
		}
		defer c.Close()
		if err := c.Call(ctx, "job.read", p, 0, nil, new(json.RawMessage), os.Stdout); err != nil {
			die(err)
		}
	}
}

func cmdFiles(ctx context.Context, cmd string, fs *flag.FlagSet, in []string) {
	var p wire.FSParams
	fs.Int64Var(&p.Offset, "offset", 0, "")
	fs.Int64Var(&p.Limit, "limit", 0, "")
	fs.StringVar(&p.IfMatch, "if-match", "", "")
	fs.StringVar(&p.Old, "old", "", "")
	fs.StringVar(&p.New, "new", "", "")
	fs.BoolVar(&p.All, "all", false, "")
	fs.BoolVar(&p.Mkdirs, "mkdirs", false, "")
	mode := fs.String("mode", "", "")
	a := parse(fs, in)
	if cmd == "ls" && len(a.pos) == 1 {
		a.pos = append(a.pos, "~")
	}
	a.need(2, cmd+" HOST PATH")
	p.Path = fromHome(a.pos[1])
	if *mode != "" {
		if _, err := fmt.Sscanf(*mode, "%o", &p.Mode); err != nil {
			die(fmt.Errorf("--mode %q is not octal", *mode))
		}
	}
	c, err := dial(a.pos[0])
	if err != nil {
		die(err)
	}
	defer c.Close()
	var r wire.FSResult
	switch cmd {
	case "read":
		err = c.Call(ctx, "fs.read", p, 0, nil, &r, os.Stdout)
	case "write":
		var b []byte
		if b, err = io.ReadAll(os.Stdin); err == nil {
			err = c.WriteFile(ctx, p, b, &r)
		}
	case "edit":
		err = c.Call(ctx, "fs.edit", p, 0, nil, &r, nil)
	case "ls":
		err = c.Call(ctx, "fs.list", p, 0, nil, &r, nil)
	case "stat":
		err = c.Call(ctx, "fs.stat", p, 0, nil, &r, nil)
	}
	if err != nil {
		c.Close()
		die(err)
	}
	if cmd != "read" {
		printJSON(os.Stdout, r)
	}
}

func cmdHost(fs *flag.FlagSet, in []string) {
	var through optFlag
	fs.Var(&through, "relay", "")
	a := parse(fs, in)
	switch {
	case len(a.pos) == 3 && a.pos[0] == "add":
		addr, err := ident.ParseAddress(a.pos[2])
		h := hostEntry{Addr: addr.String(), Via: a.rest}
		if through.v == "true" {
			if at := relayToUse("", false); at.Key != "" {
				h.Relay = at.String()
			} else {
				err = errors.New("this machine uses no relay, so say which one: --relay=access://KEY@HOST:PORT")
			}
		} else if h.Relay = through.v; h.Relay != "" && h.relay().Key == "" {
			err = fmt.Errorf("--relay=%s is not the address of a relay", h.Relay)
		}
		if err == nil && addr.Addr == "" && h.Relay == "" {
			err = errors.New("the address has no host; add --relay if only a relay can reach it")
		}
		if err == nil {
			err = saveHost(a.pos[1], h)
		}
		if err != nil {
			die(err)
		}
	case len(a.pos) == 2 && a.pos[0] == "rm":
		err := changeHosts(func(m map[string]hostEntry) error {
			if _, ok := m[a.pos[1]]; !ok {
				return fmt.Errorf("no saved host %q", a.pos[1])
			}
			delete(m, a.pos[1])
			return nil
		})
		if err != nil {
			die(err)
		}
	case len(a.pos) == 2 && (a.pos[0] == "trust" || a.pos[0] == "distrust"):
		err := changeHosts(func(m map[string]hostEntry) error {
			h, ok := m[a.pos[1]]
			if !ok {
				return fmt.Errorf("no saved host %q", a.pos[1])
			}
			h.Trust = a.pos[0] == "trust"
			m[a.pos[1]] = h
			return nil
		})
		if err != nil {
			die(err)
		}
	case len(a.pos) == 1 && a.pos[0] == "ls":
		m, err := loadHosts()
		if err != nil {
			die(err)
		}
		for _, n := range hostNames() {
			fmt.Printf("%s\t%s", n, m[n].Addr)
			if len(m[n].Via) > 0 {
				fmt.Printf("\tvia %s", strings.Join(m[n].Via, " "))
			}
			if at := m[n].relay(); at.Key != "" {
				fmt.Printf("\tor through %s", relayName(at))
			}
			if m[n].Trust {
				fmt.Print("\ttrusted")
			}
			fmt.Println()
		}
	default:
		die(errors.New("usage: access host add NAME ADDRESS | access host rm|trust|distrust NAME | access host ls"))
	}
}

func capFlags(fs *flag.FlagSet) func() wire.Caps {
	var ops, execs, paths, nets list
	fs.Var(&ops, "op", "")
	fs.Var(&execs, "exec", "")
	fs.Var(&paths, "path", "")
	fs.Var(&nets, "net", "")
	return func() wire.Caps {
		c := wire.Caps{Ops: ops}
		for _, n := range nets {
			if _, _, err := net.SplitHostPort(n); err != nil {
				die(fmt.Errorf("--net %q must be HOST:PORT; either part may be *", n))
			}
			c.Net = append(c.Net, n)
		}
		for _, e := range execs {
			f := strings.Fields(e)
			if len(f) == 0 {
				die(errors.New("--exec needs a command"))
			}
			c.Exec = append(c.Exec, f)
		}
		for _, p := range paths {
			if !filepath.IsAbs(p) {
				die(fmt.Errorf("--path %q must be absolute", p))
			}
			c.Paths = append(c.Paths, filepath.Clean(p))
		}
		if len(ops) == 0 {
			// Naming one kind of thing should not grant the others.
			if len(execs) > 0 {
				c.Ops = append(c.Ops, "exec")
			}
			if len(paths) > 0 {
				c.Ops = append(c.Ops, "fs.read", "fs.write")
			}
			if len(nets) > 0 {
				c.Ops = append(c.Ops, "net")
			}
			if len(c.Ops) == 0 {
				c.Ops = []string{"*"}
			}
		}
		for _, o := range c.Ops {
			if o != "*" && o != "exec" && o != "job.observe" && o != "fs.read" && o != "fs.write" && o != "net" {
				die(fmt.Errorf("unknown op %q; use *, exec, job.observe, fs.read, fs.write or net", o))
			}
		}
		if len(c.Paths) > 0 && len(c.Exec) == 0 && c.AllowsOp("exec") {
			fmt.Fprintln(os.Stderr, "access: warning: unrestricted exec can reach any path; --path will not contain it")
		}
		return c
	}
}

func cmdGrant(fs *flag.FlagSet, in []string) {
	caps := capFlags(fs)
	ttl := fs.Duration("ttl", time.Hour, "")
	a := parse(fs, in)
	a.need(2, "grant HOST KEY --ttl 1h [--op ..] [--exec ..] [--path ..]")
	h, _, err := lookup(a.pos[0])
	if err != nil {
		die(err)
	}
	if _, err := ident.Parse(a.pos[1]); err != nil {
		die(err)
	}
	tok, err := ident.SignGrant(identity(), ident.Grant{Sub: a.pos[1], Aud: h.Key,
		Exp: time.Now().Add(*ttl).Unix(), Caps: caps()})
	if err != nil {
		die(err)
	}
	fmt.Println(tok)
}

func stateDir() string { return filepath.Join(home(), "server") }

func authPath() string { return filepath.Join(stateDir(), "authorized.json") }

// authorize adds a key or a rule, replacing what was there for it.
func authorize(e server.AuthEntry) error {
	return server.EditAuth(authPath(), func(f *server.AuthFile) error {
		f.Keys = append(slices.DeleteFunc(f.Keys, func(x server.AuthEntry) bool { return x.Key == e.Key }), e)
		return nil
	})
}

// revoke takes a key, a rule or a name. A device that a tailnet rule let in
// stays on the list as blocked, or it would simply join again.
func revoke(what string) error {
	return server.EditAuth(authPath(), func(f *server.AuthFile) error {
		found := false
		keep := []server.AuthEntry{}
		for _, e := range f.Keys {
			if e.Key != what && (e.Name != what || what == "") || e.Blocked {
				keep = append(keep, e)
				continue
			}
			found = true
			if e.Rule != "" {
				keep = append(keep, server.AuthEntry{Key: e.Key, Name: e.Name, From: e.From, Blocked: true})
			}
		}
		f.Keys = keep
		if !found {
			return fmt.Errorf("%q is not authorized", what)
		}
		return nil
	})
}

func cmdAuthorize(cmd string, fs *flag.FlagSet, in []string) {
	caps := capFlags(fs)
	name := fs.String("name", "", "")
	ttl := fs.Duration("ttl", 0, "")
	delegate := fs.Bool("delegate", false, "")
	a := parse(fs, in)
	if cmd == "authorize" && len(a.pos) == 0 {
		listAuthorized()
		return
	}
	a.need(1, cmd+" KEY")
	key := a.pos[0]
	if cmd == "revoke" {
		if err := revoke(key); err != nil {
			die(err)
		}
		return
	}
	if _, err := ident.Parse(key); err != nil && !server.IsRule(key) {
		die(err)
	}
	e := server.AuthEntry{Key: key, Name: *name, Caps: caps(), Delegate: *delegate}
	if *ttl > 0 {
		e.Expires = time.Now().Add(*ttl).Unix()
	}
	if err := authorize(e); err != nil {
		die(err)
	}
}

func listAuthorized() {
	f, err := server.LoadAuth(authPath())
	if err != nil {
		die(err)
	}
	for _, e := range f.Keys {
		printJSON(os.Stdout, e)
	}
}
