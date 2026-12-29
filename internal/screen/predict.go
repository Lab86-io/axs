package screen

import (
	"time"
	"unicode/utf8"
)

// Predictor shows keystrokes before the host confirms them, following Mosh's
// method. A guess is hidden until one guess since the last Enter or control key
// has proved right. That keeps passwords and full-screen apps from showing
// anything the program did not echo.
type Predictor struct {
	Always bool // show guesses even on a fast link

	cells     []guess
	cur       *guess // predicted cursor; its cell is unused
	epoch     int
	confirmed int
	esc       []byte
}

type guess struct {
	x, y  int
	cell  Cell
	was   Cell
	off   int64 // input offset the host must have processed to judge this
	epoch int
}

// Slow is the round trip above which guesses are shown.
const Slow = 30 * time.Millisecond

func (p *Predictor) reset() { p.cells, p.cur, p.epoch = nil, nil, max(p.epoch, p.confirmed)+1 }

// tentative starts a new group of guesses that must prove itself.
func (p *Predictor) tentative() {
	p.cur = nil
	p.epoch = max(p.epoch, p.confirmed) + 1
}

func (p *Predictor) cursor(s *State) (x, y int) {
	if p.cur != nil && p.cur.x < s.W && p.cur.y < s.H { // the window may have shrunk since
		return p.cur.x, p.cur.y
	}
	return s.X, s.Y
}

// Input records keys. off is the input offset before b.
func (p *Predictor) Input(s *State, b []byte, off int64) {
	p.epoch = max(p.epoch, 1) // nothing is proven at the start
	if len(b) > 64 {          // a paste
		p.reset()
		return
	}
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		off += int64(n)
		key := b[:n]
		b = b[n:]
		if len(p.esc) > 0 || r == 0x1b {
			p.esc = append(p.esc, key...)
			if !p.arrow(s, off) && len(p.esc) < 8 && !escDone(p.esc) {
				continue
			}
			p.esc = nil
			continue
		}
		x, y := p.cursor(s)
		switch {
		case r == 0x7f && x > 0:
			p.put(s, x-1, y, " ", off)
			p.move(x-1, y, off)
		case r >= 0x20 && r < 0x7f || r >= 0xa1 && r < 0x300: // reliably one column
			if x >= s.W-1 {
				p.tentative() // wrapping is the program's business
				continue
			}
			p.put(s, x, y, string(r), off)
			p.move(x+1, y, off)
		default:
			p.tentative()
		}
	}
}

func escDone(e []byte) bool {
	last := e[len(e)-1]
	return len(e) == 2 && last != '[' && last != 'O' || len(e) > 2 && last >= 0x40 && last < 0x7f
}

func (p *Predictor) arrow(s *State, off int64) bool {
	x, y := p.cursor(s)
	switch string(p.esc) {
	case "\x1b[C", "\x1bOC":
		if x < s.W-1 {
			p.move(x+1, y, off)
		}
		return true
	case "\x1b[D", "\x1bOD":
		if x > 0 {
			p.move(x-1, y, off)
		}
		return true
	}
	if escDone(p.esc) {
		p.tentative()
	}
	return false
}

func (p *Predictor) move(x, y int, off int64) {
	p.cur = &guess{x: x, y: y, off: off, epoch: p.epoch}
}

func (p *Predictor) put(s *State, x, y int, ch string, off int64) {
	if y >= s.H || x >= s.W {
		return
	}
	was := s.Rows[y].Cells[x]
	g := guess{x: x, y: y, was: was, off: off, epoch: p.epoch, cell: Cell{S: ch, W: 1}}
	// Typed text usually continues the style to its left.
	if x > 0 && s.Rows[y].Cells[x-1].S != " " && was.S == " " {
		g.cell.St = s.Rows[y].Cells[x-1].St
		g.cell.St.Link = ""
	}
	for i := range p.cells {
		if p.cells[i].x == x && p.cells[i].y == y {
			g.was = p.cells[i].was
			p.cells[i] = g
			return
		}
	}
	p.cells = append(p.cells, g)
}

// Judge checks guesses against a state that reflects input up to done.
func (p *Predictor) Judge(s *State, done int64) {
	var keep []guess
	for _, g := range p.cells {
		if g.off > done {
			keep = append(keep, g)
			continue
		}
		if g.y >= s.H || g.x >= s.W {
			p.reset()
			return
		}
		got := s.Rows[g.y].Cells[g.x]
		switch {
		case got.S == g.cell.S:
			if got.S != g.was.S { // a cell that never changed proves nothing
				p.confirmed = max(p.confirmed, g.epoch)
			}
		case g.epoch > p.confirmed:
			// Wrong before it was ever shown. Drop the group quietly.
			bad := g.epoch
			p.epoch = max(p.epoch, bad+1)
			var rest []guess
			for _, o := range p.cells {
				if o.epoch != bad {
					rest = append(rest, o)
				}
			}
			p.cells = rest
			if p.cur != nil && p.cur.epoch == bad {
				p.cur = nil
			}
			return
		default:
			p.reset()
			return
		}
	}
	p.cells = keep
	if p.cur != nil && p.cur.off <= done {
		if p.cur.x != s.X || p.cur.y != s.Y {
			if p.cur.epoch <= p.confirmed {
				p.reset()
			}
		}
		p.cur = nil
	}
}

// Overlay returns s with the proven guesses drawn on it.
func (p *Predictor) Overlay(s *State, rtt time.Duration) *State {
	if !p.Always && rtt < Slow {
		return s
	}
	show := func(g *guess) bool { return g.epoch <= p.confirmed && g.y < s.H && g.x < s.W }
	var out *State
	edit := func() {
		if out == nil {
			c := *s
			c.Rows = append([]*Row(nil), s.Rows...)
			out = &c
		}
	}
	for i := range p.cells {
		g := &p.cells[i]
		if !show(g) || s.Rows[g.y].Cells[g.x].W != 1 || s.Rows[g.y].Cells[g.x].S == g.cell.S {
			continue
		}
		edit()
		c := append([]Cell(nil), out.Rows[g.y].Cells...)
		c[g.x] = g.cell
		out.Rows[g.y] = newRow(c)
	}
	if p.cur != nil && show(p.cur) {
		edit()
		out.X, out.Y = p.cur.x, p.cur.y
	}
	if out == nil {
		return s
	}
	return out
}

// Pending reports whether any guess is waiting to be judged.
func (p *Predictor) Pending() bool { return len(p.cells) > 0 || p.cur != nil }

// Notice returns s with a message across its first row.
func Notice(s *State, msg string) *State {
	c := *s
	c.Rows = append([]*Row(nil), s.Rows...)
	row := blankRow(s.W).Cells
	st := Style{Fg: 1<<24 | 0, Bg: 1<<24 | 3}
	i := 0
	for _, r := range " " + msg + " " {
		if i >= s.W {
			break
		}
		row[i] = Cell{S: string(r), W: 1, St: st}
		i++
	}
	copy(row[i:], s.Rows[0].Cells[i:])
	if i < s.W && row[i].W == 0 {
		row[i] = blank
	}
	c.Rows[0] = newRow(row)
	return &c
}

// TextRow makes a dim row out of plain text.
func TextRow(w int, text string) *Row {
	c := blankRow(w).Cells
	for i, r := range []rune(text) {
		if i < w {
			c[i] = Cell{S: string(r), W: 1, St: Style{Attrs: 2}}
		}
	}
	return newRow(c)
}
