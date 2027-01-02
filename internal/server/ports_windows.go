package server

import (
	"encoding/binary"
	"net"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Lab86-io/access/internal/wire"
)

var getTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// scanPorts reads the listener table with owning process ids.
func scanPorts() (out []wire.Port) {
	const listeners = 3 // TCP_TABLE_OWNER_PID_LISTENER
	for _, v := range []struct{ family, size, addr, port, pid int }{
		{windows.AF_INET, 24, 4, 8, 20}, {windows.AF_INET6, 56, 0, 20, 52},
	} {
		var n uint32
		getTCPTable.Call(0, uintptr(unsafe.Pointer(&n)), 0, uintptr(v.family), listeners, 0)
		if n == 0 {
			continue
		}
		b := make([]byte, n+4096)
		n = uint32(len(b))
		if r, _, _ := getTCPTable.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&n)), 0, uintptr(v.family), listeners, 0); r != 0 {
			continue
		}
		for i := range int(binary.LittleEndian.Uint32(b)) {
			row := b[4+i*v.size:]
			if len(row) < v.size {
				break
			}
			ip := net.IP(row[v.addr : v.addr+4])
			if v.family == windows.AF_INET6 {
				ip = net.IP(row[v.addr : v.addr+16])
			}
			pid := binary.LittleEndian.Uint32(row[v.pid:])
			name, mine := ownProcess(pid)
			if mine {
				out = append(out, wire.Port{Port: int(binary.BigEndian.Uint16(row[v.port:])), Addr: ip.String(), PID: int(pid), Process: name})
			}
		}
	}
	return out
}

// ownProcess names a process this user may open.
func ownProcess(pid uint32) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return "", true
	}
	return filepath.Base(windows.UTF16ToString(buf[:n])), true
}
