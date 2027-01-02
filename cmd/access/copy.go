package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/wire"
)

// place is one end of a copy: a path here, or HOST:PATH.
type place struct{ host, path string }

var absolute = regexp.MustCompile(`^(/|~(/|$)|[A-Za-z]:[/\\])`)

func parsePlace(s string) place {
	host, p, ok := strings.Cut(s, ":")
	if strings.HasPrefix(s, "access://") || strings.HasPrefix(s, "axs://") { // access://KEY@HOST:PORT:PATH
		i := strings.LastIndex(s, ":")
		host, p = s[:i], s[i+1:]
	} else if !ok || host == "" || strings.ContainsAny(host, `/\`) || len(host) == 1 && runtime.GOOS == "windows" {
		return place{path: s}
	}
	return place{host, fromHome(p)}
}

// fromHome makes a relative path on a host start in the home folder, as scp does.
func fromHome(p string) string {
	if absolute.MatchString(p) {
		return p
	}
	return "~/" + p
}

// inside reports whether a path means what is in a folder, and not the folder.
// A slash at the end says so, as it does for rsync.
func inside(p string) bool { return strings.HasSuffix(p, "/") }

// copyPaths copies like cp: into to if that is a folder, else as to.
func copyPaths(ctx context.Context, dial func(string) (*client.Client, error), from []string, to string, n *client.Copy) error {
	dst := parsePlace(to)
	into := len(from) > 1 || strings.HasSuffix(to, "/") || strings.HasSuffix(to, ":")
	var c *client.Client
	var err error
	if dst.host != "" {
		if c, err = dial(dst.host); err != nil {
			return err
		}
		if !into {
			if into, err = c.IsDir(ctx, dst.path); err != nil {
				return err
			}
		}
	} else if st, err := os.Stat(dst.path); err == nil && st.IsDir() {
		into = true
	}
	for _, f := range from {
		src := parsePlace(f)
		switch {
		case src.host != "" && dst.host != "":
			return errors.New("one side of a copy has to be on this machine; copy to here first, then on")
		case src.host == "" && dst.host == "":
			return fmt.Errorf("neither %q nor %q names a machine; write HOST:PATH", f, to)
		case dst.host != "":
			full, err := filepath.Abs(src.path) // so that "." has a name
			if err != nil {
				return err
			}
			p := dst.path
			if into && !inside(src.path) {
				p = path.Join(p, filepath.Base(full))
			}
			if err := c.Upload(ctx, full, p, n); err != nil {
				return err
			}
		default:
			if c, err = dial(src.host); err != nil {
				return err
			}
			names, err := expand(ctx, c, src.path)
			if err != nil {
				return err
			}
			for _, r := range names {
				p := dst.path
				if (into || len(names) > 1) && !inside(r) {
					base := path.Base(strings.ReplaceAll(r, `\`, "/"))
					if base == "~" || base == "/" || !filepath.IsLocal(base) {
						return fmt.Errorf("give %s a name here, such as: access cp %s ./copy", r, f)
					}
					if err := os.MkdirAll(p, 0o755); err != nil {
						return err
					}
					p = filepath.Join(p, base)
				}
				if err := c.Download(ctx, r, p, n); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// expand resolves * and ? in the last part of a path on a host.
func expand(ctx context.Context, c *client.Client, p string) ([]string, error) {
	dir, pattern := path.Split(p)
	if !strings.ContainsAny(pattern, "*?") {
		return []string{p}, nil
	}
	if strings.ContainsAny(dir, "*?") {
		return nil, fmt.Errorf("%s: only the last part of a path may have * or ?", p)
	}
	l, err := c.List(ctx, path.Clean(dir))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range l {
		if ok, err := path.Match(pattern, e.Name); err != nil {
			return nil, err
		} else if ok && (e.Name[0] != '.' || pattern[0] == '.') {
			out = append(out, path.Join(dir, e.Name))
		}
	}
	if len(out) == 0 {
		return nil, wire.Refuse("not_found", "nothing matches %s", p)
	}
	return out, nil
}

func cmdCopy(ctx context.Context, fs *flag.FlagSet, in []string) {
	fs.Bool("r", false, "") // folders are copied anyway; people type it out of habit
	quiet := fs.Bool("q", false, "")
	a := parse(fs, in)
	a.pos = append(a.pos, a.rest...)
	if len(a.pos) < 2 {
		die(errors.New("usage: access cp FILE... HOST:PATH | access cp HOST:PATH... FILE"))
	}
	clients := map[string]*client.Client{}
	dialOnce := func(h string) (*client.Client, error) {
		if clients[h] == nil {
			c, err := dial(h)
			if err != nil {
				return nil, err
			}
			clients[h] = c
		}
		return clients[h], nil
	}
	var mu sync.Mutex
	var notes []string
	n := &client.Copy{Note: func(p string, err error) {
		var we *wire.Error
		msg := err.Error()
		if errors.As(err, &we) {
			msg = we.Message
		}
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, safe(p+": "+strings.TrimPrefix(msg, "open "+p+": ")))
	}}
	t0 := time.Now()
	done := make(chan error, 1)
	last := len(a.pos) - 1
	go func() { done <- copyPaths(ctx, dialOnce, a.pos[:last], a.pos[last], n) }()
	show := !*quiet && xterm.IsTerminal(int(os.Stderr.Fd()))
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	var err error
	for busy := true; busy; {
		select {
		case err = <-done:
			busy = false
		case <-tick.C:
			if show {
				fmt.Fprintf(os.Stderr, "\r\x1b[K%s", progress(n, time.Since(t0)))
			}
		}
	}
	for _, c := range clients {
		c.Close()
	}
	if show {
		fmt.Fprint(os.Stderr, "\r\x1b[K")
	}
	for i, s := range notes {
		if i == 20 {
			fmt.Fprintf(os.Stderr, "access: and %d more\n", len(notes)-i)
			break
		}
		fmt.Fprintln(os.Stderr, "access: not copied: "+s)
	}
	if err != nil {
		die(err)
	}
	if !*quiet {
		fmt.Fprintln(os.Stderr, summary(n, time.Since(t0)))
	}
	if n.Failed.Load() > 0 {
		os.Exit(1)
	}
}

func size(n int64) string {
	switch f := float64(n); {
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	case n < 1e6:
		return fmt.Sprintf("%.1f kB", f/1e3)
	case n < 1e9:
		return fmt.Sprintf("%.1f MB", f/1e6)
	default:
		return fmt.Sprintf("%.2f GB", f/1e9)
	}
}

func files(n int64) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func progress(n *client.Copy, t time.Duration) string {
	b := n.Bytes.Load()
	return fmt.Sprintf("%s, %s of %s, %s/s", files(n.Files.Load()), size(b), size(n.Total.Load()), size(int64(float64(b)/t.Seconds())))
}

func summary(n *client.Copy, t time.Duration) string {
	b, f, same := n.Bytes.Load(), n.Files.Load(), n.Same.Load()
	if f == 0 && same > 0 {
		return fmt.Sprintf("Nothing to do: %s had not changed.", files(same))
	}
	s := fmt.Sprintf("Copied %s, %s in %.1f s (%s/s).", files(f), size(b), t.Seconds(), size(int64(float64(b)/t.Seconds())))
	if same > 0 {
		s += fmt.Sprintf(" Another %d had not changed.", same)
	}
	return s
}
