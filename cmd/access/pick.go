package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Lab86-io/access/internal/term"
)

// picker is the list that a bare "access" opens: type to search, Enter connects.
type picker struct {
	all   map[string]machine
	text  string
	at    string // name of the marked machine
	moved bool   // the user chose the mark, so new results must not move it
	note  string
	busy  bool
}

func (p *picker) list() []machine {
	var out []machine
	for _, m := range p.all {
		if m.matches(p.text) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, byUse)
	// Results still coming in must not change what Enter will do, once there
	// is something to connect to.
	i := slices.IndexFunc(out, func(m machine) bool { return m.Name == p.at })
	if i < 0 || !p.moved && rank(out[i]) > 0 {
		p.at, p.moved = "", false
		if len(out) > 0 {
			p.at = out[0].Name
		}
	}
	return out
}

func (p *picker) move(by int) {
	l := p.list()
	if len(l) == 0 {
		return
	}
	i := slices.IndexFunc(l, func(m machine) bool { return m.Name == p.at })
	p.at, p.moved = l[(i+by+len(l))%len(l)].Name, true
}

type choice int

const (
	stay choice = iota
	leave
	take
)

// key handles one read from the terminal.
func (p *picker) key(b string) choice {
	p.note = ""
	for b != "" {
		if k, rest, ok := escape(b); ok {
			switch k {
			case "up":
				p.move(-1)
			case "down":
				p.move(1)
			case "esc":
				return leave
			}
			b = rest
			continue
		}
		r, n := utf8.DecodeRuneInString(b)
		b = b[n:]
		switch {
		case r == '\r' || r == '\n':
			return take
		case r == 3 || r == 4: // Ctrl-C, Ctrl-D
			return leave
		case r == 16: // Ctrl-P
			p.move(-1)
		case r == 14 || r == '\t': // Ctrl-N
			p.move(1)
		case r == 21 || r == 23: // Ctrl-U, Ctrl-W
			p.text, p.moved = "", false
		case r == 127 || r == 8:
			if _, n := utf8.DecodeLastRuneInString(p.text); n > 0 {
				p.text, p.moved = p.text[:len(p.text)-n], false
			}
		case unicode.IsPrint(r):
			p.text, p.moved = p.text+string(r), false
		}
	}
	return stay
}

// escape reads one escape sequence. A lone Esc is the key itself.
func escape(b string) (key, rest string, ok bool) {
	if b[0] != 0x1b {
		return "", b, false
	}
	if len(b) == 1 {
		return "esc", "", true
	}
	if b[1] != '[' && b[1] != 'O' {
		return "", b[2:], true
	}
	for i := 2; i < len(b); i++ {
		if b[i] >= 0x40 && b[i] <= 0x7e {
			return map[byte]string{'A': "up", 'B': "down"}[b[i]], b[i+1:], true
		}
	}
	return "", "", true
}

// draw returns the lines to show in a window of this size.
func (p *picker) draw(w, h int) []string {
	l := p.list()
	out := []string{"Connect to: " + p.text + "\x1b[7m \x1b[m"}
	rows := max(min(h-4, 15), 1)
	i := max(slices.IndexFunc(l, func(m machine) bool { return m.Name == p.at }), 0)
	from := max(0, min(i-rows/2, len(l)-rows))
	for j, t := range table(l) {
		if j < from || j >= from+rows {
			continue
		}
		if r := []rune(t); len(r) > w-3 {
			t = string(r[:max(w-3, 0)])
		}
		switch {
		case l[j].Name == p.at:
			t = "\x1b[1m> " + t + "\x1b[m"
		case rank(l[j]) > 0:
			t = "\x1b[2m  " + t + "\x1b[m"
		default:
			t = "  " + t
		}
		out = append(out, t)
	}
	end := "Type to search. Enter connects, Esc leaves."
	switch {
	case p.note != "":
		end = p.note
	case len(l) == 0 && p.busy:
		end = "Looking around."
	case len(l) == 0 && p.text != "":
		end = "Nothing matches."
	case len(l) == 0:
		end = "Nothing found. Set a machine up over ssh with: access up [USER@]HOST"
	}
	if r := []rune(end); len(r) > w-1 {
		end = string(r[:max(w-1, 0)])
	}
	return append(out, "\x1b[2m"+end+"\x1b[m")
}

func cmdPick(ctx context.Context, text string) {
	m, ok := pick(ctx, text)
	if !ok {
		return
	}
	if m.State == found {
		cmdPair(ctx, flag.NewFlagSet("pair", flag.ContinueOnError), []string{m.Name})
	} else if m.State != ready {
		why := m.Name + " has no access yet."
		if m.State == silent {
			why = "No access answers on " + m.Name + "."
		} else if m.State != bare {
			why = m.Name + " runs access but does not know this machine."
		}
		fmt.Printf("%s Set it up over ssh now? [Y/n] ", why)
		l, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(l)); err != nil || a != "" && a != "y" && a != "yes" {
			return
		}
		cmdUp(ctx, flag.NewFlagSet("up", flag.ContinueOnError), []string{m.target(), "--name", m.Name})
	}
	cmdShell(ctx, m.Name, "", nil)
}

// pick shows the list until the user chooses or leaves.
func pick(ctx context.Context, text string) (machine, bool) {
	restore, err := term.Raw()
	if err != nil {
		die(err)
	}
	defer restore()
	ctx, cancel := context.WithTimeout(ctx, searchLimit)
	defer cancel()
	p := &picker{all: lastSeen(), text: text, busy: true}
	news := make(chan machine, 64)
	go func() {
		defer close(news)
		search(ctx, func(m machine) { news <- m })
	}()
	keys, more := make(chan string), make(chan bool)
	go func() { // reads only when told to, so that it never takes input meant for what follows
		b := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(b)
			if err != nil {
				close(keys)
				return
			}
			keys <- string(b[:n])
			if !<-more {
				return
			}
		}
	}()
	os.Stdout.WriteString("\x1b[?25l")
	defer os.Stdout.WriteString("\r\x1b[J\x1b[?25h")
	for {
		z := term.Size()
		ls := p.draw(int(z.Cols), int(z.Rows))
		fmt.Printf("\r\x1b[J%s\x1b[%dA\r", strings.Join(ls, "\r\n"), len(ls)-1)
		select {
		case m, ok := <-news:
			if !ok {
				news, p.busy = nil, false
				keep(p.all)
				break
			}
			note(p.all, m)
			for wait := time.After(15 * time.Millisecond); ok && news != nil; { // several at once need one redraw
				select {
				case m, open := <-news:
					if !open {
						news, p.busy = nil, false
						keep(p.all)
						break
					}
					note(p.all, m)
				case <-wait:
					ok = false
				}
			}
		case k, ok := <-keys:
			if !ok {
				return machine{}, false
			}
			c := p.key(k)
			if c == take {
				m, have := p.all[p.at]
				switch {
				case !have:
					c = stay
				case m.State == checking && m.was == ready: // connecting checks it just as well
					m.State = ready
				case m.State == checking:
					p.note, c = "Still checking "+m.Name+".", stay
				case m.State == offline || m.State == silent && m.Where != "tailscale":
					p.note, c = strings.TrimSpace(m.Name+": "+m.State+" "+m.Seen), stay
				}
				if c == take {
					more <- false
					return m, true
				}
			}
			more <- c == stay
			if c == leave {
				return machine{}, false
			}
		}
	}
}
