//go:build !windows

package server

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/Lab86-io/access/internal/wire"
)

const oNonblock = syscall.O_NONBLOCK

const spoolFlags = os.O_WRONLY | os.O_CREATE | os.O_APPEND

// proc is a started command and everything it starts.
type proc struct{ cmd *exec.Cmd }

func (p *proc) pid() int { return p.cmd.Process.Pid }

// wait returns an exit code, or the name of the signal that ended the process.
func (p *proc) wait() (code int, signal string) {
	p.cmd.Wait()
	ws := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if ws.Signaled() {
		return 0, unix.SignalName(ws.Signal())
	}
	return ws.ExitStatus(), ""
}

// signal reaches the whole process group.
func (p *proc) signal(name string) bool {
	return syscall.Kill(-p.pid(), unix.SignalNum(name)) == nil
}

func start(cmd *exec.Cmd) (*proc, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return &proc{cmd}, cmd.Start()
}

type ptmx struct{ *os.File }

func winsize(z *wire.PTY) *pty.Winsize {
	return &pty.Winsize{Rows: z.Rows, Cols: z.Cols, X: z.Cols * z.CellW, Y: z.Rows * z.CellH}
}

func (t ptmx) resize(z *wire.PTY) error { return pty.Setsize(t.File, winsize(z)) }

func startTTY(cmd *exec.Cmd, z *wire.PTY) (*proc, tty, error) {
	f, err := pty.StartWithAttrs(cmd, winsize(z), &syscall.SysProcAttr{Setsid: true, Setctty: true})
	if err != nil {
		return nil, nil, err
	}
	return &proc{cmd}, ptmx{f}, nil
}

func parseSignal(name string) (string, *wire.Error) {
	n := strings.ToUpper(name)
	if !strings.HasPrefix(n, "SIG") {
		n = "SIG" + n
	}
	if unix.SignalNum(n) == 0 {
		return "", wire.Refuse("bad_request", "unknown signal %q", name)
	}
	return n, nil
}

func executable(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && unix.Access(p, unix.X_OK) == nil
}

// lookPath resolves argv[0] with the job's own PATH, not the server's.
func lookPath(name, cwd string, env []string) (string, *wire.Error) {
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		if !executable(p) {
			return "", wire.Refuse("not_found", "%s is not an executable file", p)
		}
		return p, nil
	}
	for _, d := range filepath.SplitList(getenv(env, "PATH")) {
		if filepath.IsAbs(d) && executable(filepath.Join(d, name)) {
			return filepath.Join(d, name), nil
		}
	}
	return "", notInPath(name)
}

func checkArgs(string, []string) *wire.Error { return nil }

// userShell asks the password database when the service manager set no SHELL.
func userShell() string {
	if sh := os.Getenv("ACCESS_SHELL"); sh != "" {
		return sh
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return accountShell()
}

var accountShell = sync.OnceValue(func() string {
	if u, err := user.Current(); err == nil {
		if runtime.GOOS == "darwin" {
			out, _ := exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output()
			if f := strings.Fields(string(out)); len(f) == 2 {
				return f[1]
			}
		}
		b, _ := os.ReadFile("/etc/passwd")
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Split(l, ":"); len(f) == 7 && f[0] == u.Username && f[6] != "" {
				return f[6]
			}
		}
	}
	return "/bin/sh"
})

func shellArgv(sh string) []string { return []string{sh, "-l"} }

// scriptArgv uses the login shell, as ssh does. Accounts for services often have
// one that runs nothing.
func scriptArgv(script string, _ []string) []string {
	sh := userShell()
	if _, err := exec.LookPath(sh); err != nil || slices.Contains([]string{"nologin", "false", "true"}, filepath.Base(sh)) {
		sh = "/bin/sh"
	}
	return []string{sh, "-c", script}
}

func rename(a, b string) error { return os.Rename(a, b) }

func chmod(f *os.File, m os.FileMode) error { return f.Chmod(m) }
