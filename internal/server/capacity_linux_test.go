package server

import (
	"testing"
	"testing/fstest"

	"github.com/Lab86-io/access/internal/wire"
)

func TestCapacityLinux(t *testing.T) {
	files := fstest.MapFS{}
	put := func(name, text string) { files[name] = &fstest.MapFile{Data: []byte(text + "\n")} }
	put("proc/loadavg", "2.34 2.00 1.90 1/100 15")
	put("proc/meminfo", "MemTotal:     8388608 kB\nMemAvailable: 4194304 kB")
	put("proc/self/cgroup", "0::/users/access")
	put("sys/fs/cgroup/users/access/memory.current", "1073741824")
	put("sys/fs/cgroup/users/access/memory.max", "4294967296")
	put("sys/fs/cgroup/users/access/memory.high", "max")
	put("sys/fs/cgroup/users/memory.current", "3221225472")
	put("sys/fs/cgroup/users/memory.high", "4294967296")
	check := func(want int64) {
		t.Helper()
		var c wire.Capacity
		linuxCapacity(&c, files)
		if c.Load1m == nil || *c.Load1m != 2.34 || c.MemoryAvailableMiB == nil || *c.MemoryAvailableMiB != want {
			t.Fatalf("wanted load 2.34 with %d MiB, got %+v", want, c)
		}
	}
	check(1024) // parent's soft limit
	put("sys/fs/cgroup/users/memory.high", "max")
	check(3072) // service's hard limit
	put("sys/fs/cgroup/users/access/memory.current", "4294967297")
	check(0)
	put("proc/self/cgroup", "0::/")
	check(4096)
	put("proc/loadavg", "NaN")
	put("proc/meminfo", "MemAvailable: unknown")
	var c wire.Capacity
	linuxCapacity(&c, files)
	if c.Load1m != nil || c.MemoryAvailableMiB != nil {
		t.Fatal("missing metrics were fabricated")
	}
}
