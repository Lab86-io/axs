package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

var sigNames = map[syscall.Signal]string{1: "SIGHUP", 2: "SIGINT", 3: "SIGQUIT", 9: "SIGKILL", 15: "SIGTERM"}

func sigName(s syscall.Signal) string { return sigNames[s] }

func sigNum(name string) int {
	for n, s := range sigNames {
		if s == name {
			return int(n)
		}
	}
	return 0
}

var hangups = []os.Signal{os.Interrupt, syscall.SIGTERM}

func openTTY() (*os.File, error) {
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	var m uint32
	if windows.GetConsoleMode(windows.Handle(f.Fd()), &m) == nil {
		windows.SetConsoleMode(windows.Handle(f.Fd()), m|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
	return f, nil
}

func detached() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW}
}
