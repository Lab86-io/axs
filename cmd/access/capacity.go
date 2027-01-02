package main

import (
	"context"
	"flag"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/ident"
	"github.com/Lab86-io/access/internal/wire"
)

const defaultCapacityTimeout = 2 * time.Second

type capacityFilter struct {
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	MinMemoryMiB int64  `json:"min_memory_mib"`
}

type hostCapacity struct {
	Host   string `json:"host"`
	Status string `json:"status"`
	*wire.Capacity
}

type capacityReport struct {
	Hosts       []hostCapacity `json:"hosts"`
	Recommended string         `json:"recommended,omitempty"`
}

func cmdCapacity(ctx context.Context, fs *flag.FlagSet, in []string) {
	var f capacityFilter
	fs.StringVar(&f.OS, "os", "", "required operating system")
	fs.StringVar(&f.Arch, "arch", "", "required architecture")
	fs.Int64Var(&f.MinMemoryMiB, "min-memory-mib", 0, "required available memory in MiB")
	timeout := fs.Duration("timeout", defaultCapacityTimeout, "total time to wait for answers")
	a := parse(fs, in)
	a.need(1, "capacity HOST[,HOST...] [--os OS] [--arch ARCH] [--min-memory-mib N] [--timeout DUR]")
	if len(a.rest) > 0 {
		die(wire.Refuse("bad_request", "capacity does not take a command"))
	}
	report, err := compareCapacity(ctx, a.pos[0], f, *timeout)
	if err != nil {
		die(err)
	}
	printJSON(os.Stdout, report)
}

func capacityTool(ctx context.Context, raw []byte) (capacityReport, error) {
	var args struct {
		Host      string `json:"host"`
		TimeoutMs int64  `json:"timeout_ms"`
		capacityFilter
	}
	args.TimeoutMs = defaultCapacityTimeout.Milliseconds()
	if err := ident.StrictJSON(raw, &args); err != nil {
		return capacityReport{}, wire.Refuse("bad_request", "%v", err)
	}
	if args.TimeoutMs < 1 || args.TimeoutMs > 30000 {
		return capacityReport{}, wire.Refuse("bad_request", "timeout_ms must be from 1 through 30000")
	}
	return compareCapacity(ctx, args.Host, args.capacityFilter, time.Duration(args.TimeoutMs)*time.Millisecond)
}

// Only contact explicitly named, saved hosts. Avoid discovery and enrollment.
// A slow answer gets the same deadline as all the others, never a fresh delay.
func compareCapacity(ctx context.Context, hosts string, f capacityFilter, timeout time.Duration) (capacityReport, error) {
	var report capacityReport
	if f.MinMemoryMiB < 0 || timeout < time.Millisecond || timeout > 30*time.Second {
		return report, wire.Refuse("bad_request", "use nonnegative memory and a timeout from 1 ms to 30 s")
	}
	names := strings.SplitN(hosts, ",", 17)
	if len(names) > 16 {
		return report, wire.Refuse("bad_request", "compare at most 16 saved hosts at a time")
	}
	seen := map[string]bool{}
	for _, part := range names {
		name := strings.TrimSpace(part)
		if name == "" || seen[name] {
			return report, wire.Refuse("bad_request", "give distinct saved host names")
		}
		seen[name] = true
		report.Hosts = append(report.Hosts, hostCapacity{Host: name})
	}
	saved, err := loadHosts()
	if err != nil {
		return report, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var wg sync.WaitGroup
	for i := range report.Hosts {
		r := &report.Hosts[i]
		h, ok := saved[r.Host]
		if !ok {
			r.Status = "unknown_host"
			continue
		}
		addr, err := ident.ParseAddress(h.Addr)
		if err != nil {
			r.Status = "bad_address"
			continue
		}
		// Use an independent connection so a stuck exec on the same host
		// cannot hold the MCP bridge's connection lock past our deadline.
		c := dialEntry(addr, h)
		c.NoJoin, c.RetryFor = true, 0
		wg.Go(func() {
			defer c.Close()
			var value wire.Capacity
			err := c.Call(ctx, "capacity", struct{}{}, 0, nil, &value, nil)
			if err != nil {
				code := asError(err).Code
				switch {
				case ctx.Err() != nil:
					r.Status = "timeout"
				case code == "unknown_op":
					r.Status = "unsupported"
				case code == "forbidden" || code == "unauthorized" || code == "join":
					r.Status = "restricted"
				case code == "host_key_mismatch":
					r.Status = code
				default:
					r.Status = "unreachable"
				}
				return
			}
			r.Status = f.status(value)
			if r.Status != "bad_response" {
				r.Capacity = &value
			}
		})
	}
	wg.Wait()
	report.recommend()
	return report, nil
}

func (f capacityFilter) status(c wire.Capacity) string {
	switch {
	case c.OS == "" || c.Arch == "" || c.CPUs <= 0 || c.MaxJobs <= 0 || c.RunningJobs < 0 || c.RunningJobs > c.MaxJobs ||
		c.Load1m != nil && *c.Load1m < 0 || c.MemoryAvailableMiB != nil && *c.MemoryAvailableMiB < 0:
		return "bad_response"
	case c.MemoryPressure != "" && c.MemoryPressure != "normal" && c.MemoryPressure != "warning" && c.MemoryPressure != "critical":
		return "bad_response"
	case f.OS != "" && f.OS != c.OS || f.Arch != "" && f.Arch != c.Arch:
		return "incompatible"
	case c.RunningJobs == c.MaxJobs:
		return "full"
	case c.MemoryPressure == "warning" || c.MemoryPressure == "critical":
		return "memory_pressure"
	case f.MinMemoryMiB > 0 && c.MemoryAvailableMiB == nil:
		return "memory_unknown"
	case c.MemoryAvailableMiB != nil && *c.MemoryAvailableMiB < max(1, f.MinMemoryMiB):
		return "low_memory"
	case c.Load1m != nil && *c.Load1m >= float64(c.CPUs):
		return "high_load"
	}
	return "ready"
}

// Prefer the lowest of the hosts' busiest ratios. An observed load beats
// an unknown load. Keep caller order for ties, independent of response time.
func (r *capacityReport) recommend() {
	best := 1.0
	measured := false
	for _, h := range r.Hosts {
		if h.Status != "ready" {
			continue
		}
		score := float64(h.RunningJobs) / float64(h.MaxJobs)
		if h.Load1m != nil {
			score = max(score, *h.Load1m/float64(h.CPUs))
		}
		known := h.Load1m != nil
		if r.Recommended == "" || known && !measured || known == measured && score < best {
			best, measured, r.Recommended = score, known, h.Host
		}
	}
}
