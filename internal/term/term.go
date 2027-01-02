// Package term connects a live remote terminal to the local one.
package term

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/wire"
)

// Options adjusts a session. The functions may be nil.
type Options struct {
	Images    bool
	Clipboard bool // let remote programs set the local clipboard
	Predict   bool // draw keystrokes before the host confirms them
	Host      string
	// Show opens a remote file or link on this machine. Unless May says a
	// target may open by itself, the user is asked.
	Show func(ctx context.Context, target string) error
	May  func(target string) bool
	// Paste uploads the clipboard's image and returns its remote path, or ""
	// if the clipboard holds no image.
	Paste func(ctx context.Context) (string, error)
	// Drop uploads a local file the user dragged in and returns its remote
	// path, or "" to leave the text alone.
	Drop func(ctx context.Context, text string) (string, error)
}

// ErrDetached means the user left and the job goes on.
var ErrDetached = errors.New("detached")

// IsTerminal reports whether both ends of an interactive session are here.
func IsTerminal() bool {
	return xterm.IsTerminal(int(os.Stdin.Fd())) && xterm.IsTerminal(int(os.Stdout.Fd()))
}

// Size reads the window, with cell size in pixels where the terminal says so.
func Size() wire.PTY {
	fd := int(os.Stdout.Fd())
	w, h, err := xterm.GetSize(fd)
	if err != nil || w <= 0 || h <= 0 {
		w, h = 80, 24
	}
	cw, ch := cell(fd)
	return wire.PTY{Rows: uint16(min(h, 1000)), Cols: uint16(min(w, 1000)), CellW: uint16(cw), CellH: uint16(ch)}
}

// SupportsImages guesses from the environment whether kitty graphics work.
func SupportsImages() bool {
	switch os.Getenv("ACCESS_IMAGES") {
	case "kitty":
		return true
	case "off":
		return false
	}
	if os.Getenv("TMUX") != "" || os.Getenv("STY") != "" {
		return false
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "ghostty", "WezTerm", "kitty":
		return true
	}
	return os.Getenv("KITTY_WINDOW_ID") != "" || strings.Contains(os.Getenv("TERM"), "kitty") || strings.Contains(os.Getenv("TERM"), "ghostty")
}

// Raw prepares the local terminal for a session.
func Raw() (restore func(), err error) {
	undo, err := prepare()
	if err != nil {
		return nil, err
	}
	old, err := xterm.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		undo()
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { xterm.Restore(int(os.Stdin.Fd()), old); undo() }) }, nil
}

type session struct {
	l       *client.Live
	o       Options
	p       *screen.Painter
	guess   *screen.Predictor
	keys    filter
	note    string
	noteTil time.Time
	images  chan image
	asked   map[string]bool
	offer   string // what a program wants to open, waiting for the user
	offered time.Time
}

type image struct {
	id string
	b  []byte
}

// Run shows l until it ends or the user detaches. Call Raw first.
func Run(ctx context.Context, l *client.Live, o Options) error {
	z := Size()
	s := &session{l: l, o: o, p: &screen.Painter{W: int(z.Cols), H: int(z.Rows), Images: o.Images},
		guess: &screen.Predictor{}, images: make(chan image, 8), asked: map[string]bool{}}
	s.keys.start = true
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in := make(chan []byte)
	go func() {
		for {
			b := make([]byte, 32<<10)
			n, err := os.Stdin.Read(b)
			if n > 0 {
				select {
				case in <- b[:n]:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	texts := make(chan func(), 8) // results of slow work, run on this goroutine
	os.Stdout.Write(s.p.Start())
	defer func() { os.Stdout.Write(s.p.Stop()) }()
	winch := resized()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var holding <-chan time.Time
	for {
		s.paint(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.Done():
			s.paint(ctx)
			_, err := l.Result()
			return err
		case <-l.Updated():
		case <-tick.C:
		case f := <-texts:
			f()
		case m := <-s.images:
			if m.b != nil {
				os.Stdout.Write(s.p.AddImage(m.id, m.b))
			}
		case <-winch:
			z := Size()
			s.p.W, s.p.H = int(z.Cols), int(z.Rows)
			s.p.Forget()
			l.Resize(z)
		case e := <-l.Events():
			s.event(ctx, e, texts)
		case <-holding:
			holding = nil
			s.typed(s.keys.release())
		case b := <-in:
			for _, a := range s.keys.feed(b, s.o.Drop != nil) {
				switch a.kind {
				case keyText:
					s.typed(a.b)
				case keyDetach:
					return ErrDetached
				case keyHelp:
					s.say("After Enter:  ~. leave, the job keeps running.  ~o open what a program offered.  ~~ sends ~")
				case keyOpen:
					if s.offer == "" || time.Since(s.offered) > 10*time.Minute {
						s.say("Nothing to open.")
						break
					}
					s.open(ctx, s.offer, texts)
					s.offer = ""
				case keyPaste:
					s.paste(ctx, a.b, texts)
				case keyDrop:
					s.drop(ctx, a.b, texts)
				}
			}
			holding = nil
			if s.keys.held() {
				holding = time.After(400 * time.Millisecond)
			}
		}
	}
}

func (s *session) say(msg string) { s.note, s.noteTil = msg, time.Now().Add(4*time.Second) }

func (s *session) typed(b []byte) {
	if len(b) == 0 {
		return
	}
	st, _, _ := s.l.View()
	off := s.l.Input(b)
	if s.o.Predict {
		s.guess.Input(st, b, off)
	}
}

func (s *session) paint(ctx context.Context) {
	st, echo, link := s.l.View()
	s.guess.Judge(st, echo)
	rtt := link.RTT
	if !link.Online {
		rtt = time.Hour // guesses are all there is
	}
	view := s.guess.Overlay(st, rtt)
	switch {
	case !link.Online && link.Since > 2*time.Second:
		msg := fmt.Sprintf("Reconnecting. Last heard %s ago.", link.Since.Round(time.Second))
		if link.Unsent > 0 {
			msg += " Your typing is kept."
		}
		view = screen.Notice(view, msg+"  ~. leaves")
	case time.Now().Before(s.noteTil):
		view = screen.Notice(view, s.note)
	}
	var hist []*screen.Row
	if !s.p.InAlt() {
		var skipped int64
		if hist, skipped = s.l.History(); skipped > 0 {
			hist = append([]*screen.Row{screen.TextRow(view.W, fmt.Sprintf("[%d lines skipped to keep up]", skipped))}, hist...)
		}
	}
	for _, id := range s.p.Missing(st) {
		if !s.asked[id] {
			s.asked[id] = true
			go func() {
				b, _ := s.l.Image(ctx, id)
				if !bytes.HasPrefix(b, []byte("\x89PNG")) {
					b = nil
				}
				select {
				case s.images <- image{id, b}:
				case <-ctx.Done():
				}
			}()
		}
	}
	if out := s.p.Paint(view, hist); len(out) > 0 {
		os.Stdout.Write(out)
	}
}

func (s *session) event(ctx context.Context, e client.LiveEvent, texts chan<- func()) {
	switch e.Kind {
	case "clipboard":
		if s.o.Clipboard {
			fmt.Fprintf(os.Stdout, "\x1b]52;c;%s\x1b\\", base64.StdEncoding.EncodeToString(e.Data))
		}
	case "notify":
		os.Stdout.WriteString("\x1b]9;" + screen.Printable(s.o.Host+": "+e.Text, 256) + "\x1b\\")
	case "show":
		if s.o.Show == nil {
			return
		}
		if s.o.May != nil && s.o.May(e.Text) {
			s.open(ctx, e.Text, texts)
			return
		}
		s.offer, s.offered = e.Text, time.Now()
		s.note, s.noteTil = "Open "+screen.Printable(e.Text, 60)+" here?  Press Enter, then ~o", time.Now().Add(20*time.Second)
	}
}

func (s *session) open(ctx context.Context, target string, texts chan<- func()) {
	s.background(ctx, texts, "Opening "+screen.Printable(target, 60), func() (string, error) { return "", s.o.Show(ctx, target) })
}

// background runs slow work without freezing the terminal, then types the text
// it returns.
func (s *session) background(ctx context.Context, texts chan<- func(), what string, f func() (string, error)) {
	s.say(what)
	go func() {
		text, err := f()
		done := func() {
			s.noteTil = time.Time{}
			if err != nil {
				s.say("Failed: " + screen.Printable(err.Error(), 120))
			} else if text != "" {
				s.typed(bracket(s.l, text))
			}
		}
		select {
		case texts <- done:
		case <-ctx.Done():
		}
	}()
}

// bracket wraps text the way a terminal pastes it, if the program wants that.
func bracket(l *client.Live, text string) []byte {
	if st, _, _ := l.View(); st.Modes&screen.ModePaste != 0 {
		return []byte(pasteOn + text + pasteOff)
	}
	return []byte(text)
}

func (s *session) paste(ctx context.Context, raw []byte, texts chan<- func()) {
	if s.o.Paste == nil {
		s.typed(raw)
		return
	}
	go func() {
		has, err := s.o.Paste(ctx)
		select {
		case texts <- func() {
			switch {
			case err != nil:
				s.say("Could not send the image: " + screen.Printable(err.Error(), 100))
			case has == "":
				s.typed(raw) // no image, so the key means whatever the program says
			default:
				s.typed(bracket(s.l, has+" "))
			}
		}:
		case <-ctx.Done():
		}
	}()
}

func (s *session) drop(ctx context.Context, text []byte, texts chan<- func()) {
	go func() {
		path, err := s.o.Drop(ctx, string(text))
		select {
		case texts <- func() {
			if err != nil {
				s.say("Could not send the file: " + screen.Printable(err.Error(), 100))
			}
			if path == "" {
				path = string(text)
			}
			s.typed(bracket(s.l, path))
		}:
		case <-ctx.Done():
		}
	}()
}
