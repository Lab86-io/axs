package server

import (
	"encoding/binary"

	"golang.org/x/sys/unix"

	"github.com/Lab86-io/access/internal/wire"
)

func measureCapacity(c *wire.Capacity) {
	// XNU user64_loadavg contains three uint32 readings, padding and a long scale.
	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil && len(raw) == 24 {
		if scale := binary.NativeEndian.Uint64(raw[16:]); scale > 0 {
			load := float64(binary.NativeEndian.Uint32(raw)) / float64(scale)
			c.Load1m = &load
		}
	}
	// The kernel reports the dispatch memory pressure level. Free pages
	// alone would disregard the memory macOS can reclaim from caches.
	if level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil {
		switch level {
		case 1:
			c.MemoryPressure = "normal"
		case 2:
			c.MemoryPressure = "warning"
		case 4:
			c.MemoryPressure = "critical"
		}
	}
}
