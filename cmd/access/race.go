package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	xterm "golang.org/x/term"
)

// cmdRace times whole processes, from launch to exit, the way a person or an
// agent experiences them. "hostname" exists on every system and does nothing.
func cmdRace(ctx context.Context, fs *flag.FlagSet, in []string) {
	sshTo := fs.String("ssh", "", "")
	runs := fs.Int("runs", 5, "")
	svg := fs.String("svg", "", "")
	a := parse(fs, in)
	a.need(1, "race HOST [--ssh USER@HOST] [--runs N] [--svg FILE]")
	host := a.pos[0]
	_, h, err := lookup(host)
	if err != nil {
		die(err)
	}
	to := h.SSH
	if *sshTo != "" {
		to = strings.Fields(*sshTo)
	}
	if len(to) == 0 {
		die(errors.New("say how to reach it with ssh: access race HOST --ssh USER@HOST"))
	}
	exe, err := os.Executable()
	if err != nil {
		die(err)
	}
	racers := []racer{
		{"ssh", append(append([]string{"ssh", "-o", "BatchMode=yes", "-o", "ControlMaster=no", "-o", "ControlPath=none"}, to...), "hostname")},
		{"access", []string{exe, "run", host, "--", "hostname"}},
	}
	time1 := func(argv []string) (time.Duration, error) {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		var errb strings.Builder
		cmd.Stderr = &errb
		t0 := time.Now()
		if err := cmd.Run(); err != nil {
			return 0, fmt.Errorf("%s: %w %s", argv[0], err, strings.TrimSpace(errb.String()))
		}
		return time.Since(t0), nil
	}
	fmt.Printf("Racing to %s. Each time is a whole command, from launch to exit.\n\n", host)
	heats := []heat{{name: "One command"}, {name: "Eight at once"}}
	for hi := range heats {
		n := 1
		if hi == 1 {
			n = 8
		}
		fmt.Println(heats[hi].name)
		all := map[string][]time.Duration{}
		for range max(*runs, 1) {
			for _, r := range racers { // interleaved, so a slow spell hits both
				t0 := time.Now()
				var wg sync.WaitGroup
				errs := make([]error, n)
				for i := range n {
					wg.Go(func() { _, errs[i] = time1(r.argv) })
				}
				wg.Wait()
				if err := errors.Join(errs...); err != nil {
					die(err)
				}
				all[r.name] = append(all[r.name], time.Since(t0))
			}
		}
		for _, r := range racers {
			d := median(all[r.name])
			heats[hi].d = append(heats[hi].d, d)
		}
		scale := max(heats[hi].d[0], heats[hi].d[1])
		for i, r := range racers {
			bar(r.name, heats[hi].d[i], scale)
		}
		fmt.Println()
	}
	s, x := heats[0].d[0], heats[0].d[1]
	if s > x {
		fmt.Printf("access was %.1f times as fast for one command (median of %d).\n", float64(s)/float64(x), max(*runs, 1))
	} else {
		fmt.Printf("ssh was faster here, %d ms against %d ms. access saves round trips, so it helps most on slow links.\n", s.Milliseconds(), x.Milliseconds())
	}
	if *svg != "" {
		if err := os.WriteFile(*svg, []byte(raceSVG(heats, max(*runs, 1))), 0o644); err != nil {
			die(err)
		}
		fmt.Println("Saved", *svg)
	}
}

type racer struct {
	name string
	argv []string
}

type heat struct {
	name string
	d    []time.Duration // ssh, access
}

func median(d []time.Duration) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[len(d)/2]
}

// bar draws one result. On a terminal it grows in real time, so one second of
// waiting looks like one second.
func bar(name string, d, scale time.Duration) {
	const width = 48
	n := max(1, int(float64(width)*float64(d)/float64(scale)))
	if xterm.IsTerminal(int(os.Stdout.Fd())) {
		for t0 := time.Now(); time.Since(t0) < d; time.Sleep(16 * time.Millisecond) {
			fmt.Printf("\r  %s  %s", name, strings.Repeat("█", max(1, int(float64(n)*float64(time.Since(t0))/float64(d)))))
		}
		fmt.Print("\r")
	}
	fmt.Printf("  %s  %s %d ms\n", name, strings.Repeat("█", n), d.Milliseconds())
}

// raceSVG is a small picture to share. It names no host.
func raceSVG(h []heat, runs int) string {
	var b strings.Builder
	const w = 720
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" font-family="ui-sans-serif,system-ui,sans-serif" font-size="17"><rect width="100%%" height="100%%" fill="#f7fbfc"/>`, w, 60+len(h)*130)
	for i, x := range h {
		y := 44 + i*130
		scale := max(x.d[0], x.d[1])
		fmt.Fprintf(&b, `<text x="28" y="%d" fill="#12303f" font-weight="600">%s</text>`, y, html.EscapeString(x.name))
		for j, name := range []string{"ssh", "access"} {
			fill := []string{"#0f76b3", "#a81e68"}[j]
			bw := max(2, int(470*float64(x.d[j])/float64(scale)))
			by := y + 16 + j*36
			fmt.Fprintf(&b, `<text x="28" y="%d" fill="#12303f">%s</text><rect x="76" y="%d" width="%d" height="24" fill="%s"/><text x="%d" y="%d" fill="#12303f">%d ms</text>`,
				by+18, name, by, bw, fill, 76+bw+10, by+18, x.d[j].Milliseconds())
		}
	}
	fmt.Fprintf(&b, `<text x="28" y="%d" fill="#4f6b78" font-size="14">Whole process, launch to exit. Median of %d. Measured with access race.</text></svg>`, 40+len(h)*130, runs)
	return b.String()
}
