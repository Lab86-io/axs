package server

import (
	"io/fs"
	"math"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/Lab86-io/access/internal/wire"
)

func measureCapacity(c *wire.Capacity) {
	linuxCapacity(c, os.DirFS("/"))
}

// Read kernel counters directly. A capacity check must still work when a
// host has no room to run another process.
func linuxCapacity(c *wire.Capacity, root fs.FS) {
	read := func(name string) string {
		b, _ := fs.ReadFile(root, name)
		return strings.TrimSpace(string(b))
	}
	if fields := strings.Fields(read("proc/loadavg")); len(fields) > 0 {
		if load, err := strconv.ParseFloat(fields[0], 64); err == nil && load >= 0 && !math.IsInf(load, 0) {
			c.Load1m = &load
		}
	}

	var available int64
	for line := range strings.SplitSeq(read("proc/meminfo"), "\n") {
		if v, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(v, "kB")), 10, 64)
			if err != nil || n < 0 {
				return
			}
			available = n / 1024
			c.MemoryAvailableMiB = &available
			break
		}
	}
	if c.MemoryAvailableMiB == nil {
		return
	}
	// A parent cgroup can have less room than this service's own group.
	// Account for its siblings and conservatively include file cache in usage.
	for line := range strings.SplitSeq(read("proc/self/cgroup"), "\n") {
		group, ok := strings.CutPrefix(line, "0::/")
		if !ok {
			continue
		}
		if group == "" {
			group = "."
		}
		if !fs.ValidPath(group) {
			return
		}
		for {
			dir := path.Join("sys/fs/cgroup", group)
			used, err := strconv.ParseInt(read(dir+"/memory.current"), 10, 64)
			if err == nil && used >= 0 {
				for _, file := range []string{"memory.max", "memory.high"} {
					limit, err := strconv.ParseInt(read(dir+"/"+file), 10, 64)
					if err == nil && limit >= 0 {
						available = min(available, max(0, limit-used)>>20)
					}
				}
			}
			if group == "." {
				return
			}
			group = path.Dir(group)
		}
	}
}
