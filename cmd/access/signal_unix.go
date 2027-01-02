//go:build !windows

package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func sigName(s syscall.Signal) string { return unix.SignalName(s) }

func sigNum(name string) int { return int(unix.SignalNum(name)) }

// hangups end a command that was started for someone else, like a proxy.
var hangups = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

func openTTY() (*os.File, error) { return os.OpenFile("/dev/tty", os.O_WRONLY, 0) }

// insist is for Windows. Here a file can be replaced while others read it.
func insist(do func() error) error { return do() }

// lockFile waits until no other process has f locked. Closing f unlocks it.
func lockFile(f *os.File) error {
	for {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != unix.EINTR {
			return err
		}
	}
}

func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
