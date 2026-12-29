package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/jjalangtry/axs/internal/wire"
)

// tty is the host's end of a pseudo-terminal.
type tty interface {
	io.ReadWriteCloser
	resize(*wire.PTY) error
}

func sameKey(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

func getenv(env []string, key string) (v string) {
	for _, kv := range env {
		if k, x, ok := strings.Cut(kv, "="); ok && sameKey(k, key) {
			v = x
		}
	}
	return v
}

func notInPath(name string) *wire.Error {
	msg := "%q is not in PATH on this host"
	if strings.ContainsAny(name, " |;&") {
		msg += "; argv is not a shell string, so pass each argument separately or use script"
	}
	return wire.Refuse("not_found", msg, name)
}

// loginEnv captures the user's login-shell environment once, so commands find
// the same PATH a person would.
func loginEnv() []string {
	const mark = "__AXS_ENV__"
	if runtime.GOOS == "windows" {
		return os.Environ()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, userShell(), "-lc", "printf "+mark+"; env -0")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	_, body, ok := strings.Cut(string(out), mark)
	if err != nil || !ok {
		return os.Environ()
	}
	var env []string
	for _, kv := range strings.Split(body, "\x00") {
		if strings.Contains(kv, "=") {
			env = append(env, kv)
		}
	}
	if len(env) == 0 {
		return os.Environ()
	}
	return env
}

// Variables that describe the terminal the server itself was started in.
var staleEnv = []string{"OLDPWD", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "TERM_SESSION_ID", "TMUX", "TMUX_PANE",
	"KITTY_WINDOW_ID", "GHOSTTY_RESOURCES_DIR", "WEZTERM_PANE", "WT_SESSION", "ITERM_SESSION_ID", "AXS_HOME", "AXS_GRANT"}

func (s *Server) jobEnv(p *wire.ExecParams, j *job) []string {
	var keys []string
	m := map[string]string{}
	set := func(k, v string) {
		for _, o := range keys {
			if sameKey(o, k) {
				m[o] = v
				return
			}
		}
		keys = append(keys, k)
		m[k] = v
	}
	for _, kv := range s.env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			set(k, v)
		}
	}
	for _, k := range staleEnv {
		delete(m, k)
	}
	if runtime.GOOS != "windows" {
		set("PWD", p.Cwd)
	}
	set("AXS_JOB", j.meta.Job)
	if p.PTY != nil {
		if p.PTY.Raw {
			if p.PTY.Term != "" {
				set("TERM", p.PTY.Term)
			}
		} else {
			// The program talks to our emulator, whatever the viewer uses.
			set("TERM", "xterm-256color")
			set("COLORTERM", "truecolor")
			set("AXS_SHOW", j.token)
			if exe, err := os.Executable(); err == nil && !strings.ContainsAny(exe, " '\"\\:") && getenv(s.env, "BROWSER") == "" {
				set("BROWSER", exe+" show") // links open on the viewer's machine
			}
		}
	}
	for k, v := range p.Env {
		set(k, v)
	}
	env := make([]string, 0, len(m))
	for k, v := range m {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

func (s *Server) spawn(j *job, p *wire.ExecParams) *wire.Error {
	internal := func(err error) *wire.Error { return wire.Refuse("internal", "%v", err) }
	if err := os.MkdirAll(j.dir, 0o700); err != nil {
		return internal(err)
	}
	// Written before the process starts: after a crash the job reads as
	// "unknown", never as "did not run".
	if err := j.save(); err != nil {
		return internal(err)
	}
	if st, err := os.Stat(p.Cwd); err != nil || !st.IsDir() {
		return wire.Refuse("bad_cwd", "%s is not a directory on this host", p.Cwd)
	}
	j.token = hex.EncodeToString(func() []byte { b := make([]byte, 12); rand.Read(b); return b }())
	env := s.jobEnv(p, j)
	path, e := lookPath(p.Argv[0], p.Cwd, env)
	if e == nil {
		e = checkArgs(path, p.Argv)
	}
	if e != nil {
		return e
	}
	// Children write straight to these files. No pipe means no backpressure from
	// a slow client, and a backgrounded grandchild cannot hold the job open.
	const flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	stdout, err := os.OpenFile(filepath.Join(j.dir, "stdout"), flags, 0o600)
	if err != nil {
		return internal(err)
	}
	stderr, err := os.OpenFile(filepath.Join(j.dir, "stderr"), flags, 0o600)
	if err != nil {
		stdout.Close()
		return internal(err)
	}
	defer stderr.Close()

	cmd := &exec.Cmd{Path: path, Args: p.Argv, Env: env, Dir: p.Cwd}
	copied := closedChan()
	if p.PTY != nil {
		j.proc, j.tty, err = startTTY(cmd, p.PTY)
		if err != nil {
			stdout.Close()
			return wire.Refuse("spawn_failed", "%v", err)
		}
		j.stdin = j.tty
		if !p.PTY.Raw {
			j.screen = newJobScreen(j, p.PTY)
		}
		copied = make(chan struct{})
		go func() {
			defer close(copied)
			defer stdout.Close()
			j.pump(stdout, s.MaxOutput)
		}()
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
		if p.Stdin {
			if j.stdin, err = cmd.StdinPipe(); err != nil {
				stdout.Close()
				return internal(err)
			}
		}
		j.proc, err = start(cmd)
		stdout.Close()
		if err != nil {
			return wire.Refuse("spawn_failed", "%v", err)
		}
	}
	j.mu.Lock()
	j.meta.PID = j.proc.pid()
	j.save()
	j.mu.Unlock()

	go func() {
		code, sig := j.proc.wait()
		if j.tty != nil {
			select {
			case <-copied:
			case <-time.After(ptyDrainWindow): // a background child still holds it
			}
			j.tty.Close()
			select { // so the last output is on the screen before the job reads as done
			case <-copied:
			case <-time.After(2 * time.Second):
			}
		}
		j.mu.Lock()
		if sig != "" {
			j.meta.State, j.meta.Signal = wire.Signaled, sig
		} else {
			j.meta.State, j.meta.ExitCode = wire.Exited, &code
		}
		j.meta.EndedAt = time.Now().UnixMilli()
		if err := j.save(); err != nil {
			s.logf("job %s: %v", j.meta.Job, err)
		}
		j.mu.Unlock()
		close(j.done)
	}()
	go s.watch(j, time.Duration(p.TimeoutMs)*time.Millisecond)
	return nil
}

// pump moves terminal output to the spool file and the screen. A terminal can
// stay open for weeks, so past limit it goes on without being recorded.
func (j *job) pump(spool io.Writer, limit int64) {
	buf := make([]byte, 32<<10)
	for {
		n, err := j.tty.Read(buf)
		if n > 0 {
			if j.screen == nil || limit > 0 {
				spool.Write(buf[:n])
				limit -= int64(n)
			}
			if j.screen != nil {
				j.screen.host.Write(buf[:n])
			}
			j.mu.Lock()
			close(j.bump)
			j.bump = make(chan struct{})
			j.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func cleanOutput(o *wire.Output) {
	f := func(s string) string {
		if o.Encoding == "" {
			return string(wire.Clean([]byte(s)))
		}
		b, _ := base64.StdEncoding.DecodeString(s)
		return base64.StdEncoding.EncodeToString(wire.Clean(b))
	}
	if o != nil {
		o.Data, o.Tail = f(o.Data), f(o.Tail)
	}
}
