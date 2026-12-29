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
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jjalangtry/axs/internal/ident"
	"github.com/jjalangtry/axs/internal/server"
	"github.com/jjalangtry/axs/internal/wire"
)

func defaultListen() string { return ":" + strconv.Itoa(wire.DefaultPort) }

func cmdServe(fs *flag.FlagSet, in []string) {
	listen := fs.String("listen", defaultListen(), "")
	quiet := fs.Bool("quiet", false, "")
	background := fs.Bool("background", false, "")
	noTCP := fs.Bool("no-tcp", false, "")
	parse(fs, in)
	if *background {
		if err := startBackground(*listen); err != nil {
			die(err)
		}
		return
	}
	s, err := server.New(stateDir(), *quiet)
	if err != nil {
		die(err)
	}
	pc, err := net.ListenPacket("udp", *listen)
	if err != nil {
		die(err)
	}
	var tl net.Listener
	if !*noTCP {
		// The same port over TCP, for networks that block UDP.
		if tl, err = net.Listen("tcp", pc.LocalAddr().String()); err != nil {
			fmt.Fprintf(os.Stderr, "axs: no TCP fallback: %v\n", err)
		}
	}
	saveFile(filepath.Join(stateDir(), "listen.json"), pc.LocalAddr().String())
	saveFile(pidPath(), os.Getpid())
	fmt.Println(address(s.Key(), pc.LocalAddr().String()))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = s.Serve(ctx, pc, tl)
	s.Close()
	if err != nil {
		die(err)
	}
}

func address(key, at string) ident.Address {
	host, port, _ := net.SplitHostPort(at)
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host, _ = os.Hostname()
	}
	return ident.Address{Key: key, Addr: net.JoinHostPort(host, port)}
}

func cmdAddress(fs *flag.FlagSet, in []string) {
	listen := fs.String("listen", "", "")
	parse(fs, in)
	id, err := ident.LoadOrCreate(filepath.Join(stateDir(), "host_key"))
	if err != nil {
		die(err)
	}
	if *listen == "" {
		*listen = runningAt()
	}
	fmt.Println(address(id.Pub, *listen))
}

// runningAt is where the server on this machine last listened.
func runningAt() string {
	b, err := os.ReadFile(filepath.Join(stateDir(), "listen.json"))
	if s := strings.Trim(strings.TrimSpace(string(b)), `"`); err == nil && s != "" {
		return s
	}
	return defaultListen()
}

// cmdPipe joins stdio to the server on this machine, so that "ssh HOST axs
// pipe" can carry AXS where no port is open. The TLS session inside runs end to
// end, so ssh is only a wire here.
func cmdPipe(fs *flag.FlagSet, in []string) {
	parse(fs, in)
	_, port, err := net.SplitHostPort(runningAt())
	if err != nil {
		die(err)
	}
	nc, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 5*time.Second)
	if err != nil {
		die(fmt.Errorf("no axs server is running here: %w", err))
	}
	go func() { io.Copy(nc, os.Stdin); nc.(*net.TCPConn).CloseWrite() }()
	io.Copy(os.Stdout, nc)
}

func pidPath() string { return filepath.Join(stateDir(), "pid.json") }

// stopRunning ends a background server started from the same state folder.
func stopRunning() error {
	var pid int
	b, err := os.ReadFile(pidPath())
	if err != nil || json.Unmarshal(b, &pid) != nil || pid <= 1 || !isAXS(pid) {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if p.Signal(syscall.SIGTERM) != nil { // Windows can only kill
		if err := p.Kill(); err != nil {
			return err
		}
	}
	for range 100 {
		if !isAXS(pid) {
			os.Remove(pidPath())
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("the old server, process %d, did not stop", pid)
}

// isAXS guards against a recycled process id.
func isAXS(pid int) bool {
	cmd := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	switch runtime.GOOS {
	case "linux": // small systems have a ps without -p
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		return err == nil && strings.HasPrefix(string(b), "axs")
	case "windows":
		cmd = exec.Command("tasklist", "/NH", "/FO", "CSV", "/FI", fmt.Sprintf("PID eq %d", pid))
	}
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "axs")
}

// startBackground runs the server detached and waits until it answers.
func startBackground(listen string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(stateDir(), "log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, "serve", "--listen", listen)
	cmd.Stdout, cmd.Stderr, cmd.SysProcAttr = log, log, detached()
	if err := cmd.Start(); err != nil {
		return err
	}
	died := make(chan error, 1)
	go func() { died <- cmd.Wait() }()
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	for range 100 {
		select {
		case <-died:
			b, _ := os.ReadFile(logPath)
			l := strings.Split(strings.TrimSpace(string(b)), "\n")
			return fmt.Errorf("the server did not start: %s", strings.TrimPrefix(l[len(l)-1], "axs: "))
		case <-time.After(50 * time.Millisecond):
		}
		if nc, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second); err == nil {
			nc.Close()
			return nil
		}
	}
	return errors.New("the server did not start listening; see " + logPath)
}
