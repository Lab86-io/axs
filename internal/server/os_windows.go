package server

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/charmbracelet/x/conpty"
	"golang.org/x/sys/windows"

	"github.com/Lab86-io/access/internal/wire"
)

const oNonblock = 0

// A handle that may only append lacks the right to write data. The programs of
// Git for Windows and MSYS2 look for that right and write nothing without it.
const spoolFlags = os.O_WRONLY | os.O_CREATE

// proc is a started command inside a job object, which holds its descendants.
type proc struct {
	p   *os.Process
	job windows.Handle
	tty tty

	mu   sync.Mutex
	by   string // signal that ended it
	over bool
}

func (p *proc) pid() int { return p.p.Pid }

func (p *proc) wait() (code int, signal string) {
	st, err := p.p.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	windows.CloseHandle(p.job)
	if p.by != "" || err != nil {
		return 0, p.by
	}
	return st.ExitCode(), ""
}

// signal has only two meanings here. Ctrl-C reaches a console program as a
// keystroke. Anything else ends the whole tree.
func (p *proc) signal(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over {
		return false
	}
	if name == "SIGINT" && p.tty != nil {
		_, err := p.tty.Write([]byte{3})
		return err == nil
	}
	if windows.TerminateJobObject(p.job, 1) != nil {
		return false
	}
	p.by = name
	return true
}

var ntResume = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// adopt puts a suspended process into a job object, then lets it run. Nothing
// it starts can escape, because it has not started anything yet.
func adopt(p *os.Process, t tty) (*proc, error) {
	fail := func(err error) (*proc, error) { p.Kill(); p.Wait(); return nil, err }
	h, err := windows.OpenProcess(windows.PROCESS_ALL_ACCESS, false, uint32(p.Pid))
	if err != nil {
		return fail(err)
	}
	defer windows.CloseHandle(h)
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fail(err)
	}
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		windows.CloseHandle(job)
		return fail(err)
	}
	if r, _, _ := ntResume.Call(uintptr(h)); r != 0 {
		windows.CloseHandle(job)
		return fail(windows.NTStatus(r))
	}
	return &proc{p: p, job: job, tty: t}, nil
}

func start(cmd *exec.Cmd) (*proc, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true,
		CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p, err := adopt(cmd.Process, nil)
	return p, err
}

type console struct{ *conpty.ConPty }

func (c console) resize(z *wire.PTY) error { return c.Resize(int(z.Cols), int(z.Rows)) }

func startTTY(cmd *exec.Cmd, z *wire.PTY) (*proc, tty, error) {
	c, err := conpty.New(int(z.Cols), int(z.Rows), 0)
	if err != nil {
		return nil, nil, err
	}
	pid, h, err := c.Spawn(cmd.Path, cmd.Args, &syscall.ProcAttr{Dir: cmd.Dir, Env: cmd.Env,
		Sys: &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}})
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	defer windows.CloseHandle(windows.Handle(h)) // held until os has its own handle
	op, err := os.FindProcess(pid)
	if err != nil {
		windows.TerminateProcess(windows.Handle(h), 1)
		c.Close()
		return nil, nil, err
	}
	p, err := adopt(op, console{c})
	if err != nil {
		c.Close()
		return nil, nil, err
	}
	return p, console{c}, nil
}

func parseSignal(name string) (string, *wire.Error) {
	switch n := "SIG" + strings.TrimPrefix(strings.ToUpper(name), "SIG"); n {
	case "SIGINT", "SIGTERM", "SIGKILL", "SIGHUP", "SIGQUIT":
		return n, nil
	}
	return "", wire.Refuse("bad_request", "signal %q does not exist on Windows; use INT, TERM or KILL", name)
}

// lookPath resolves argv[0] with the job's own PATH and PATHEXT.
func lookPath(name, cwd string, env []string) (string, *wire.Error) {
	exts := strings.Split(strings.ToLower(getenv(env, "PATHEXT")), ";")
	if len(exts) < 2 {
		exts = []string{".com", ".exe", ".bat", ".cmd"}
	}
	find := func(p string) string {
		file := func(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }
		if filepath.Ext(p) != "" && file(p) {
			return p
		}
		for _, e := range exts {
			if e != "" && file(p+e) {
				return p + e
			}
		}
		return ""
	}
	if strings.ContainsAny(name, `/\:`) {
		p := filepath.FromSlash(name)
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		if f := find(p); f != "" {
			return f, nil
		}
		return "", wire.Refuse("not_found", "%s is not an executable file", p)
	}
	for _, d := range filepath.SplitList(getenv(env, "PATH")) {
		if filepath.IsAbs(d) {
			if f := find(filepath.Join(d, name)); f != "" {
				return f, nil
			}
		}
	}
	return "", notInPath(name)
}

// checkArgs refuses what cmd.exe would reinterpret. Windows runs batch files
// through cmd.exe, which parses their arguments a second time.
func checkArgs(path string, args []string) *wire.Error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".bat", ".cmd":
		for _, a := range args {
			if strings.ContainsAny(a, "\"%!^&|<>()\r\n") {
				return wire.Refuse("unsafe_argument", "%q would be reinterpreted by cmd.exe, which runs %s", a, filepath.Base(path))
			}
		}
	}
	return nil
}

func userShell() string {
	if sh := os.Getenv("ACCESS_SHELL"); sh != "" {
		return sh
	}
	for _, sh := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(sh); err == nil {
			return p
		}
	}
	return "cmd.exe"
}

func shellArgv(sh string) []string {
	if strings.Contains(strings.ToLower(filepath.Base(sh)), "cmd") {
		return []string{sh}
	}
	return []string{sh, "-NoLogo"}
}

// scriptArgv passes the script encoded, so no quoting rules apply to it.
func scriptArgv(script string, env []string) []string {
	sh := "powershell.exe"
	if p, e := lookPath("pwsh.exe", `C:\`, env); e == nil {
		sh = p
	}
	// Without this a failing native command would still report success.
	u := utf16.Encode([]rune("$ProgressPreference='SilentlyContinue'\n" + script + "\nif ($LASTEXITCODE) { exit $LASTEXITCODE }"))
	b := make([]byte, 0, 2*len(u))
	for _, c := range u {
		b = append(b, byte(c), byte(c>>8))
	}
	return []string{sh, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(b)}
}

// rename waits out readers, because Windows cannot replace an open file.
func rename(a, b string) error {
	for i := 0; ; i++ {
		err := os.Rename(a, b)
		if err == nil || i == 20 || !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func chmod(*os.File, os.FileMode) error { return nil }
