package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Lab86-io/access/internal/server"
	"github.com/Lab86-io/access/internal/tailnet"
	"github.com/Lab86-io/access/internal/wire"
)

// cmdService keeps the server running across logouts and reboots, using
// whatever the system provides for that.
func cmdService(fs *flag.FlagSet, in []string) {
	listen := fs.String("listen", "", "")
	policy := policyFlags(fs)
	open := fs.Bool("tailnet", false, "") // let the user's other devices in
	keep := fs.Bool("keep", false, "")    // leave a server that already answers alone
	a := parse(fs, in)
	policy.validate()
	if len(a.pos) != 1 {
		die(errors.New("usage: access service install [--listen ADDR] [--tailnet] [--max-jobs N] [--audit-metadata] | uninstall | status"))
	}
	exe, err := program()
	if err != nil {
		die(err)
	}
	m := manager()
	switch a.pos[0] {
	case "install":
		if *listen == "" {
			*listen = usualListen()
		}
		if *open {
			if err := authorize(server.AuthEntry{Key: server.Tailnet, Caps: wire.Caps{Ops: []string{"*"}}, Delegate: true}); err != nil {
				die(err)
			}
		}
		if *keep && listening(*listen) {
			return
		}
		err = m.install(exe, *listen, *policy)
	case "uninstall":
		err = m.uninstall()
	case "status":
		err = m.status()
	default:
		err = fmt.Errorf("unknown action %q", a.pos[0])
	}
	if err != nil {
		die(err)
	}
}

// program is the path of this program to write down for later. Package managers
// such as Homebrew keep each version in a folder of its own, which goes away
// with the next one, and a link on the PATH that stays.
func program() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if p, err := exec.LookPath("access"); err == nil && filepath.IsAbs(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil && r == exe {
			return p, nil
		}
	}
	return exe, nil
}

// usualListen prefers Tailscale, where nobody else can even see the port.
func usualListen() string {
	if _, err := tailnet.Read(context.Background()); err != nil {
		return defaultListen()
	}
	fmt.Fprintln(os.Stderr, "access: listening only on Tailscale; to listen everywhere, run: access service install --listen "+defaultListen())
	return "tailscale" + defaultListen()
}

// startService installs the service and returns where it listens.
func startService(listen string) (string, error) {
	exe, err := program()
	if err != nil {
		return "", err
	}
	if listen == "" {
		listen = usualListen()
	}
	if err := manager().install(exe, listen, servePolicy{}); err != nil {
		return "", err
	}
	return runningAt(), nil
}

type serviceManager interface {
	install(exe, listen string, policy servePolicy) error
	uninstall() error
	status() error
}

func manager() serviceManager {
	switch runtime.GOOS {
	case "darwin":
		return launchd{}
	case "windows":
		return schtasks{}
	}
	return systemd{user: os.Getuid() != 0}
}

func sh(name string, arg ...string) error {
	out, err := exec.Command(name, arg...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(arg, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func show(name string, arg ...string) error {
	c := exec.Command(name, arg...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

type systemd struct{ user bool }

func (s systemd) ctl(arg ...string) []string {
	if s.user {
		if os.Getenv("XDG_RUNTIME_DIR") == "" {
			os.Setenv("XDG_RUNTIME_DIR", fmt.Sprintf("/run/user/%d", os.Getuid()))
		}
		arg = append([]string{"--user"}, arg...)
	}
	return arg
}

func (s systemd) unitDir() string {
	if !s.user {
		return "/etc/systemd/system"
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		h, _ := os.UserHomeDir()
		dir = filepath.Join(h, ".config")
	}
	return filepath.Join(dir, "systemd/user")
}

// A second unit on upgrade would compete with the installed one for the port.
func (s systemd) name() string {
	if _, err := os.Stat(filepath.Join(s.unitDir(), "axs.service")); err == nil {
		return "axs"
	}
	return "access"
}

func (s systemd) path() string {
	return filepath.Join(s.unitDir(), s.name()+".service")
}

// systemdQuote also doubles % and $, which systemd expands inside quotes.
func systemdQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s) + `"`
}

func (s systemd) unit(exe, listen, accessHome string, policy servePolicy) string {
	u := "[Unit]\nDescription=Access server\nAfter=network.target\n\n[Service]\n" +
		"ExecStart=" + systemdQuote(exe) + " serve --quiet " + strings.Join(append(policy.args(), "--listen"), " ") + " " + systemdQuote(listen) + "\n" +
		"Restart=always\nRestartSec=1\n" +
		"# Running jobs outlive a restart or upgrade of the server.\nKillMode=process\n"
	target := "default.target"
	if !s.user {
		u += "User=root\n"
		target = "multi-user.target"
	}
	if accessHome != "" {
		u += "Environment=" + strings.ReplaceAll(systemdQuote("ACCESS_HOME="+accessHome), "$$", "$") + "\n"
	}
	return u + "\n[Install]\nWantedBy=" + target + "\n"
}

func (s systemd) install(exe, listen string, policy servePolicy) error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		fmt.Fprintln(os.Stderr, "access: this system has no systemd, so the server runs in the background until the next reboot")
		if err := stopRunning(); err != nil {
			return err
		}
		return startBackground(listen, policy.args()...)
	}
	if err := os.MkdirAll(filepath.Dir(s.path()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(s.path(), []byte(s.unit(exe, listen, os.Getenv("ACCESS_HOME"), policy)), 0o644); err != nil {
		return err
	}
	if err := sh("systemctl", s.ctl("daemon-reload")...); err != nil {
		return err
	}
	if err := sh("systemctl", s.ctl("enable", s.name())...); err != nil {
		return err
	}
	if err := sh("systemctl", s.ctl("restart", s.name())...); err != nil {
		return err
	}
	if u, err := user.Current(); err == nil && s.user {
		if sh("loginctl", "enable-linger", u.Username) != nil {
			fmt.Fprintf(os.Stderr, "access: the server stops when you log out; to keep it running: sudo loginctl enable-linger %s\n", u.Username)
		}
	}
	return waitListening(listen)
}

func (s systemd) uninstall() error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return stopRunning()
	}
	err := sh("systemctl", s.ctl("disable", "--now", s.name())...)
	if e := os.Remove(s.path()); e != nil {
		return e
	}
	sh("systemctl", s.ctl("daemon-reload")...)
	return err
}

func (s systemd) status() error {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		if at := runningAt(); listening(at) {
			fmt.Println("running in the background at", at)
			return nil
		}
		return errors.New("not running")
	}
	return show("systemctl", s.ctl("--no-pager", "status", s.name())...)
}

type launchd struct{}

func label() string {
	if l := os.Getenv("ACCESS_SERVICE_LABEL"); l != "" {
		return l
	}
	h, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(h, "Library/LaunchAgents/dev.axs.server.plist")); err == nil {
		return "dev.axs.server"
	}
	return "dev.access.server"
}

func (launchd) path() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library/LaunchAgents", label()+".plist")
}

func (launchd) plist(exe, listen, accessHome string, policy servePolicy) string {
	x := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	env := ""
	if accessHome != "" {
		env = "  <key>EnvironmentVariables</key><dict><key>ACCESS_HOME</key><string>" + x(accessHome) + "</string></dict>\n"
	}
	var options strings.Builder
	for _, arg := range policy.args() {
		fmt.Fprintf(&options, "    <string>%s</string>\n", x(arg))
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + x(label()) + `</string>
  <key>ProgramArguments</key><array>
    <string>` + x(exe) + `</string><string>serve</string><string>--quiet</string>
` + options.String() + `    <string>--listen</string><string>` + x(listen) + `</string>
  </array>
` + env + `  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <!-- Running jobs outlive a restart or upgrade of the server. -->
  <key>AbandonProcessGroup</key><true/>
  <key>ProcessType</key><string>Interactive</string>
</dict></plist>
`
}

func (l launchd) install(exe, listen string, policy servePolicy) error {
	if err := os.MkdirAll(filepath.Dir(l.path()), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(l.path(), []byte(l.plist(exe, listen, os.Getenv("ACCESS_HOME"), policy)), 0o644); err != nil {
		return err
	}
	l.stop()
	var err error
	// Over ssh, before anyone logs in at the screen, only the user domain exists.
	for _, d := range []string{"gui", "user"} {
		if err = sh("launchctl", "bootstrap", fmt.Sprintf("%s/%d", d, os.Getuid()), l.path()); err == nil {
			return waitListening(listen)
		}
	}
	return err
}

func (launchd) stop() {
	for _, d := range []string{"gui", "user"} {
		at := fmt.Sprintf("%s/%d/%s", d, os.Getuid(), label())
		if sh("launchctl", "print", at) != nil {
			continue
		}
		sh("launchctl", "bootout", at)
		for range 50 { // bootout returns before the job is gone
			if sh("launchctl", "print", at) != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func (l launchd) uninstall() error { l.stop(); return os.Remove(l.path()) }

func (l launchd) status() error {
	for _, d := range []string{"gui", "user"} {
		out, err := exec.Command("launchctl", "print", fmt.Sprintf("%s/%d/%s", d, os.Getuid(), label())).Output()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if t := strings.TrimSpace(line); strings.HasPrefix(t, "state =") || strings.HasPrefix(t, "pid =") {
					fmt.Println(t)
				}
			}
			return nil
		}
	}
	return errors.New("not installed")
}

type schtasks struct{}

func taskName() string {
	if exec.Command("schtasks", "/Query", "/TN", "AXS").Run() == nil {
		return "AXS"
	}
	return "Access"
}

func taskCommand(exe, listen string, policy servePolicy) string {
	return fmt.Sprintf(`"%s" serve --background %s`, exe, strings.Join(append(policy.args(), "--listen", listen), " "))
}

func (schtasks) install(exe, listen string, policy servePolicy) error {
	if strings.ContainsAny(exe+listen, `"`) {
		return errors.New("the program path contains a quote")
	}
	sh("schtasks", "/End", "/TN", taskName())
	run := taskCommand(exe, listen, policy)
	if err := sh("schtasks", "/Create", "/F", "/SC", "ONLOGON", "/TN", taskName(), "/RL", "LIMITED", "/TR", run); err != nil {
		return err
	}
	if err := stopRunning(); err != nil {
		return err
	}
	return startBackground(listen, policy.args()...)
}

func (schtasks) uninstall() error {
	if err := sh("schtasks", "/Delete", "/F", "/TN", taskName()); err != nil {
		return err
	}
	return stopRunning()
}

func (schtasks) status() error {
	if err := show("schtasks", "/Query", "/TN", taskName()); err != nil {
		return err
	}
	fmt.Println("listening:", listening(runningAt()))
	return nil
}
