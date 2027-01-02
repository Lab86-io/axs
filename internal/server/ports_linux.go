package server

import (
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/Lab86-io/access/internal/wire"
)

// scanPorts reads the kernel's socket tables and matches sockets to processes
// through /proc/PID/fd.
func scanPorts() (out []wire.Port) {
	uid := strconv.Itoa(os.Getuid())
	inode := map[string]int{} // index into out
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, _ := os.ReadFile(f)
		for _, l := range strings.Split(string(b), "\n") {
			c := strings.Fields(l)
			if len(c) < 10 || c[3] != "0A" || c[7] != uid {
				continue
			}
			h, p, _ := strings.Cut(c[1], ":")
			port, err := strconv.ParseUint(p, 16, 16)
			raw, err2 := hex.DecodeString(h)
			if err != nil || err2 != nil {
				continue
			}
			for i := 0; i+4 <= len(raw); i += 4 { // words are in host order
				binary.BigEndian.PutUint32(raw[i:], binary.NativeEndian.Uint32(raw[i:]))
			}
			inode[c[9]] = len(out)
			out = append(out, wire.Port{Port: int(port), Addr: net.IP(raw).String()})
		}
	}
	if len(out) == 0 {
		return nil
	}
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		fds, _ := os.ReadDir("/proc/" + e.Name() + "/fd")
		for _, fd := range fds {
			l, _ := os.Readlink("/proc/" + e.Name() + "/fd/" + fd.Name())
			n, ok := strings.CutPrefix(l, "socket:[")
			if i, hit := inode[strings.TrimSuffix(n, "]")]; ok && hit && out[i].PID == 0 {
				comm, _ := os.ReadFile("/proc/" + e.Name() + "/comm")
				out[i].PID, out[i].Process = pid, strings.TrimSpace(string(comm))
			}
		}
	}
	return out
}
