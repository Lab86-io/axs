package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/wire"
)

// excerpt is how much of the output to show. The protocol counts bytes, so the
// counting happens here, and works with every host.
type excerpt struct{ head, tail int }

func lineFlags(fs *flag.FlagSet) *excerpt {
	l := new(excerpt)
	fs.IntVar(&l.head, "head", 0, "")
	fs.IntVar(&l.tail, "tail", 0, "")
	return l
}

// view asks for what that many lines usually take.
func (l excerpt) view(waitMs int64, clean bool) wire.View {
	if l.head < 0 || l.tail < 0 {
		die(errors.New("--head and --tail take a number of lines"))
	}
	if l == (excerpt{}) {
		return wire.View{WaitMs: waitMs, Clean: clean}
	}
	usual := func(lines int) int {
		const line = 160 // bytes, generously
		if lines == 0 {
			return 0
		}
		return max(min(lines, wire.MaxView/line+1)*line, 4<<10)
	}
	head, tail := usual(l.head), usual(l.tail)
	// If both want more than half of what there can be, they get half. Clean
	// has to wait, because it would move the offsets in Omitted.
	const all = wire.MaxView
	return wire.View{WaitMs: waitMs, Head: min(head, max(all-tail, all/2)), Tail: min(tail, max(all-head, all/2))}
}

// cut reduces a result that was asked for with view. If the lines were longer
// than usual, it gets the rest of them, up to what a host gives at once.
func (l excerpt) cut(ctx context.Context, c *client.Client, r *wire.JobResult, clean bool) {
	if l == (excerpt{}) {
		return
	}
	l.fetch(ctx, c, r, func(r *wire.JobResult) **wire.Output { return &r.Stdout })
	l.fetch(ctx, c, r, func(r *wire.JobResult) **wire.Output { return &r.Stderr })
	r.Stdout, r.Stderr = r.Stdout.Lines(l.head, l.tail), r.Stderr.Lines(l.head, l.tail)
	if clean {
		r.Stdout.Clean()
		r.Stderr.Clean()
	}
}

// fetch gets what one stream lacks. An end that is known asks for what it needs
// and leaves the rest to the other one. Until one is known, both get half.
func (l excerpt) fetch(ctx context.Context, c *client.Client, r *wire.JobResult, stream func(*wire.JobResult) **wire.Output) {
	had := l.view(0, false)
	for range 3 { // which is enough, unless a running job goes on changing it
		h, t := (*stream(r)).Need(l.head, l.tail)
		switch {
		case h == wire.MaxView && t == wire.MaxView:
			h, t = h/2, t/2
		case h == wire.MaxView:
			h -= t
		case t == wire.MaxView:
			t -= h
		}
		if h <= had.Head && t <= had.Tail {
			return // all of it is there, or more does not fit
		}
		had = wire.View{WaitMs: 1, Head: h, Tail: t}
		var more wire.JobResult
		if err := c.Call(ctx, "job.wait", wire.JobParams{Job: r.Job, View: had}, 0, nil, &more, nil); err != nil { // the command did run, so this is no failure of it
			r.Note = "these are fewer lines than asked for, because the rest could not be read: " + asError(err).Message
			return
		}
		*stream(r) = *stream(&more)
	}
}

// hasInput reports whether standard input may hold data: a pipe or a file, and
// not a person or /dev/null.
func hasInput() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	if !st.Mode().IsRegular() {
		return st.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0
	}
	// In "while read HOST; do access exec $HOST ...; done < FILE", sending the rest
	// of FILE would end the loop early. ssh is known for that.
	at, err := os.Stdin.Seek(0, io.SeekCurrent)
	if err == nil && at > 0 && at < st.Size() {
		die(errors.New("standard input is a file that something else has begun to read, such as a loop or a script; " +
			"add -n after the machine's name to leave it alone, or -i to send the rest of it"))
	}
	return err != nil || at < st.Size()
}

// stream is standard input for access run, which has no end to wait for. Like ssh,
// it goes on waiting, but says so if nothing came in a while.
type stream struct {
	io.Reader
	quiet *time.Timer
}

func streamInput(f io.Reader, patience time.Duration) io.Reader {
	if patience <= 0 {
		return f
	}
	return stream{f, time.AfterFunc(patience, func() {
		fmt.Fprintln(os.Stderr, "access: standard input is open, but nothing has come yet. If the command waits for it in vain, add -n after the machine's name.")
	})}
}

func (s stream) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	s.quiet.Stop()
	return n, err
}

// input is standard input, read once and given in full to every host and every
// attempt.
type input struct {
	mu   sync.Mutex
	more sync.Cond
	b    []byte
	end  bool
}

// readInput begins to read f. A pipe can stay open with nothing in it, when a
// program forgot to close it. So if nothing at all comes within patience, that
// counts as the end. Zero waits forever.
func readInput(f io.Reader, patience time.Duration) func() io.Reader {
	in := new(input)
	in.more.L = &in.mu
	if patience > 0 {
		time.AfterFunc(patience, func() {
			if in.add(nil, true, true) {
				fmt.Fprintf(os.Stderr, "access: standard input is open, but nothing came in %v, so the command got none. Add -n if there is none, or -i to wait longer.\n", patience)
			}
		})
	}
	go func() {
		for buf := make([]byte, 64<<10); ; {
			n, err := f.Read(buf)
			if err != nil && err != io.EOF {
				die(fmt.Errorf("standard input: %w", err)) // and not a part of it
			}
			if in.add(buf[:n], err != nil, false); err != nil {
				return
			}
		}
	}()
	return func() io.Reader { return &inputReader{in: in} }
}

// add reports whether it changed anything. Nothing follows the end.
func (in *input) add(b []byte, end, onlyIfEmpty bool) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.end || onlyIfEmpty && len(in.b) > 0 {
		return false
	}
	in.b, in.end = append(in.b, b...), end
	in.more.Broadcast()
	return true
}

type inputReader struct {
	in     *input
	at     int
	closed bool
}

func (r *inputReader) Close() error {
	r.in.mu.Lock()
	defer r.in.mu.Unlock()
	r.closed = true
	r.in.more.Broadcast()
	return nil
}

func (r *inputReader) Read(p []byte) (int, error) {
	r.in.mu.Lock()
	defer r.in.mu.Unlock()
	for r.at == len(r.in.b) {
		if r.closed {
			return 0, io.ErrClosedPipe
		}
		if r.in.end {
			return 0, io.EOF
		}
		r.in.more.Wait()
	}
	n := copy(p, r.in.b[r.at:])
	r.at += n
	return n, nil
}
