package term

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
	xterm "golang.org/x/term"
)

// prepare makes the Windows console speak UTF-8 and escape sequences.
func prepare() (restore func(), err error) {
	out := windows.Handle(os.Stdout.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(out, &mode); err != nil {
		return nil, err
	}
	cp, _ := windows.GetConsoleOutputCP()
	want := mode | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING | windows.DISABLE_NEWLINE_AUTO_RETURN
	if err := windows.SetConsoleMode(out, want); err != nil {
		return nil, err
	}
	windows.SetConsoleOutputCP(65001)
	return func() {
		windows.SetConsoleMode(out, mode)
		if cp != 0 {
			windows.SetConsoleOutputCP(cp)
		}
	}, nil
}

func cell(int) (w, h int) { return 0, 0 }

// resized polls, because Windows reports size changes only through an input
// API that would take keystrokes away from us.
func resized() <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		w, h, _ := xterm.GetSize(int(os.Stdout.Fd()))
		for range time.Tick(200 * time.Millisecond) {
			if nw, nh, err := xterm.GetSize(int(os.Stdout.Fd())); err == nil && (nw != w || nh != h) {
				w, h = nw, nh
				out <- struct{}{}
			}
		}
	}()
	return out
}
