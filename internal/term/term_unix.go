//go:build !windows

package term

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func prepare() (restore func(), err error) { return func() {}, nil }

func cell(fd int) (w, h int) {
	z, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || z.Col == 0 || z.Row == 0 {
		return 0, 0
	}
	return int(z.Xpixel) / int(z.Col), int(z.Ypixel) / int(z.Row)
}

// resized delivers whenever the window may have changed size.
func resized() <-chan struct{} {
	out, ch := make(chan struct{}, 1), make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		for range ch {
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	return out
}
