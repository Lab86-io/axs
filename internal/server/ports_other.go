//go:build !linux && !windows

package server

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Lab86-io/access/internal/wire"
)

// scanPorts asks lsof, which on macOS and the BSDs needs no privileges for the
// user's own processes.
func scanPorts() (out []wire.Port) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, _ := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-Fpcn").Output()
	return parseLsof(string(b))
}

func parseLsof(s string) (out []wire.Port) {
	var pid int
	var name string
	for _, l := range strings.Split(s, "\n") {
		if l == "" {
			continue
		}
		switch l[0] {
		case 'p':
			pid, _ = strconv.Atoi(l[1:])
		case 'c':
			name = l[1:]
		case 'n':
			h, p, err := net.SplitHostPort(l[1:])
			port, err2 := strconv.Atoi(p)
			if err == nil && err2 == nil {
				if h == "*" {
					h = "0.0.0.0"
				}
				out = append(out, wire.Port{Port: port, Addr: h, PID: pid, Process: name})
			}
		}
	}
	return out
}
