package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lab86-io/axs/internal/client"
	"github.com/Lab86-io/axs/internal/screen"
	"github.com/Lab86-io/axs/internal/term"
	"github.com/Lab86-io/axs/internal/wire"
)

// latestTerminal finds the newest running terminal, preferring one nobody is
// looking at.
func latestTerminal(ctx context.Context, host string) string {
	var js []wire.JobResult
	call(ctx, host, "job.list", nil, &js)
	best := ""
	for _, j := range js { // newest first
		if j.State == wire.Running && j.Screen {
			if j.Viewers == 0 {
				return j.Job
			}
			if best == "" {
				best = j.Job
			}
		}
	}
	if best == "" {
		die(fmt.Errorf("no terminal is running on %s; start one with: axs %s", host, host))
	}
	return best
}

func cmdShell(ctx context.Context, host, job string, argv []string) {
	if !term.IsTerminal() {
		die(errors.New("an interactive session needs a terminal; use axs run"))
	}
	addr, saved, err := lookup(host)
	if err != nil {
		die(err)
	}
	c := dialEntry(addr, saved)
	size := term.Size()
	var p *wire.ExecParams
	if job == "" {
		p = &wire.ExecParams{Argv: argv, PTY: &size}
	}
	l, err := c.Live(ctx, p, job, size)
	if err != nil {
		die(err)
	}
	asked := false
	// Until the host answers, the terminal stays normal and Ctrl-C works.
	for t := time.Now(); ; {
		if _, _, st := l.View(); st.Online {
			break
		}
		select {
		case <-l.Done():
			_, err := l.Result()
			var we *wire.Error
			if errors.As(err, &we) && we.Code == "join" && !asked {
				asked = true
				if err = c.Join(ctx); err == nil {
					l, err = c.Live(ctx, p, job, size)
				}
			}
			if err != nil {
				die(err)
			}
		case <-l.Updated():
			continue
		case <-time.After(100 * time.Millisecond):
			if time.Since(t) > 12*time.Second {
				l.Close()
				die(&wire.Error{Code: "unreachable", Message: "no answer from " + host + " over UDP or TCP", Executed: wire.ExecNo, Retry: "same_id"})
			}
			continue
		}
		break
	}
	restore, err := term.Raw()
	if err != nil {
		die(err)
	}
	defer restore()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // a closed window leaves the job running
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, hangups...)
		<-ch
		cancel()
	}()
	o := term.Options{Images: term.SupportsImages(), Clipboard: os.Getenv("AXS_NO_CLIPBOARD") == "", Predict: os.Getenv("AXS_NO_PREDICT") == "",
		Host: host, May: func(target string) bool { return saved.Trust && harmless(target) },
		Drop: func(ctx context.Context, text string) (string, error) {
			b, err := os.ReadFile(term.LocalFile(text))
			if err != nil {
				return "", err
			}
			return upload(ctx, c, filepath.Base(term.LocalFile(text)), b)
		},
		Paste: func(ctx context.Context) (string, error) {
			b := clipboardPNG(ctx)
			if len(b) == 0 {
				return "", nil
			}
			return upload(ctx, c, "image.png", b)
		}}
	if os.Getenv("AXS_NO_SHOW") == "" {
		o.Show = newShower(c).show
	}
	err = term.Run(ctx, l, o)
	restore()
	if errors.Is(err, term.ErrDetached) || errors.Is(err, context.Canceled) {
		l.Close()
		c.Close()
		fmt.Printf("Left it running. Come back with: axs attach %s\n", host)
		os.Exit(0)
	}
	r, rerr := l.Result()
	c.Close()
	if rerr != nil {
		var we *wire.Error
		if errors.As(rerr, &we) && we.Code == "no_screen" {
			fmt.Fprintln(os.Stderr, "axs: the server on "+host+" restarted, which ended this terminal")
		}
		die(rerr)
	}
	if r.Reason != "" {
		fmt.Fprintf(os.Stderr, "axs: %s\n", safe(r.Reason))
	}
	os.Exit(exitCode(r))
}

// upload puts b in a folder on the host and returns its path there.
func upload(ctx context.Context, c *client.Client, name string, b []byte) (string, error) {
	if len(b) > 64<<20 {
		return "", errors.New("larger than 64 MB")
	}
	h := sha256.Sum256(b)
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, name)
	var out wire.FSResult
	err := c.WriteFile(ctx, wire.FSParams{Path: "~/.axs/paste/" + hex.EncodeToString(h[:4]) + "-" + safe, Mkdirs: true, Mode: 0o600}, b, &out)
	return out.Path, err
}

func cmdScreen(ctx context.Context, cmd string, fs *flag.FlagSet, in []string) {
	var p wire.JobParams
	settle := fs.Duration("settle", 300*time.Millisecond, "")
	wait := fs.Duration("wait", 10*time.Second, "")
	fs.StringVar(&p.Input, "text", "", "")
	js := fs.Bool("json", false, "")
	a := parse(fs, in)
	if len(a.pos) < 2 || cmd == "screen" && len(a.pos) > 2 {
		die(errors.New("usage: axs screen HOST JOB [--settle DUR] | axs type HOST JOB [--text T] [KEY...]"))
	}
	p.Job, p.SettleMs, p.WaitMs = a.pos[1], settle.Milliseconds(), wait.Milliseconds()
	op := "job.screen"
	if cmd == "type" {
		op, p.Keys = "job.input", a.pos[2:]
	}
	var s wire.Screen
	call(ctx, a.pos[0], op, p, &s)
	if *js {
		printJSON(os.Stdout, s)
	} else {
		fmt.Println(screen.Printable(s.Title, 200))
		for _, l := range strings.Split(s.Text, "\n") {
			fmt.Println(screen.Printable(l, 64<<10))
		}
	}
}
