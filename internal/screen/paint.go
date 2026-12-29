package screen

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// Painter draws states on a real terminal, sending only what changed there.
type Painter struct {
	W, H   int  // the real terminal, which may differ from the state for a moment
	Images bool // the terminal understands kitty graphics

	cur    *State // what the terminal shows; nil means unknown
	sent   map[string]int
	placed []Image
	b      []byte
}

func (p *Painter) f(format string, a ...any) { p.b = fmt.Appendf(p.b, format, a...) }
func (p *Painter) s(s string)                { p.b = append(p.b, s...) }

const (
	syncOn  = "\x1b[?2026h\x1b[?25l"
	syncOff = "\x1b[?2026l"
)

// Start moves what is on the terminal into its scrollback.
func (p *Painter) Start() []byte {
	p.cur, p.placed, p.sent = nil, nil, map[string]int{}
	return []byte("\r" + strings.Repeat("\n", p.H) + "\x1b[H\x1b[22;0t")
}

// Stop restores the terminal and leaves the cursor below the last line.
func (p *Painter) Stop() []byte {
	p.b = nil
	last := 0
	if p.cur != nil {
		p.modes(p.cur.Modes, 0)
		p.keys(p.cur.Keys, 0)
		for y, r := range p.cur.Rows {
			if r.Text() != "" {
				last = y + 1
			}
		}
		last = max(last, p.cur.Y+1)
	}
	if len(p.placed) > 0 {
		p.s("\x1b_Ga=d,d=A,q=2\x1b\\")
	}
	p.f("\x1b[0m\x1b[0 q\x1b[?25h\x1b[23;0t\x1b[%d;1H\r\n", min(max(last, 1), p.H))
	p.cur = nil
	return p.b
}

// InAlt reports whether the terminal shows its alternate screen, where history
// must not be drawn.
func (p *Painter) InAlt() bool { return p.cur != nil && p.cur.Modes&ModeAlt != 0 }

// Forget makes the next Paint draw everything.
func (p *Painter) Forget() { p.cur = nil }

func (p *Painter) keys(from, to uint8) {
	if from != to {
		p.f("\x1b[=%du", to)
	}
}

var modeSeq = []struct {
	bit uint32
	dec int
}{{ModeAppCursor, 1}, {ModeReverse, 5}, {ModeMouseX10, 9}, {ModeMouseNormal, 1000}, {ModeMouseButton, 1002},
	{ModeMouseAny, 1003}, {ModeFocus, 1004}, {ModeMouseSGR, 1006}, {ModePaste, 2004}, {ModeAlt, 1049}}

func (p *Painter) modes(from, to uint32) {
	for _, m := range modeSeq {
		if (from^to)&m.bit != 0 {
			c := 'l'
			if to&m.bit != 0 {
				c = 'h'
			}
			p.f("\x1b[?%d%c", m.dec, c)
		}
	}
	if (from^to)&ModeAppKeypad != 0 {
		if to&ModeAppKeypad != 0 {
			p.s("\x1b=")
		} else {
			p.s("\x1b>")
		}
	}
}

func (p *Painter) color(c Color, base int) {
	switch c >> 24 {
	case 1:
		if i := int(c & 0xff); i < 8 && base != 50 {
			p.f(";%d", base+i-8)
		} else if i < 16 && base != 50 {
			p.f(";%d", base+i-8+52)
		} else {
			p.f(";%d;5;%d", base, i)
		}
	case 2:
		p.f(";%d;2;%d;%d;%d", base, c>>16&0xff, c>>8&0xff, c&0xff)
	}
}

// sgr sets a style from scratch, so no state can leak between cells.
func (p *Painter) sgr(from, to Style) {
	if from.Link != to.Link {
		p.s("\x1b]8;;" + to.Link + "\x1b\\")
	}
	from.Link, to.Link = "", ""
	if from == to {
		return
	}
	p.s("\x1b[0")
	for i, code := range []int{1, 2, 3, 5, 6, 7, 8, 9} { // uv attribute order
		if to.Attrs&(1<<i) != 0 {
			p.f(";%d", code)
		}
	}
	if u := to.Attrs >> 8; u == 1 {
		p.s(";4")
	} else if u > 1 {
		p.f(";4:%d", u)
	}
	p.color(to.Fg, 38)
	p.color(to.Bg, 48)
	switch to.Ul >> 24 {
	case 1:
		p.f(";58:5:%d", to.Ul&0xff)
	case 2:
		p.f(";58:2::%d:%d:%d", to.Ul>>16&0xff, to.Ul>>8&0xff, to.Ul&0xff)
	}
	p.s("m")
}

// row draws cells that differ from old. The terminal's style is st on entry.
func (p *Painter) row(y int, old, row []Cell, st *Style) {
	at := -1 // column the terminal cursor is in, if known
	for x := 0; x < len(row); x++ {
		c := &row[x]
		if c.W == 0 {
			continue
		}
		if old != nil && *c == old[x] && (c.W != 2 || x+1 < len(row) && old[x+1] == row[x+1]) {
			continue
		}
		if at != x {
			p.f("\x1b[%d;%dH", y+1, x+1)
		}
		// A blank tail is one erase instead of many spaces.
		if *c == (Cell{S: " ", W: 1, St: Style{Bg: c.St.Bg}}) {
			n := x
			for n < len(row) && row[n] == *c {
				n++
			}
			if n == len(row) && n-x > 3 {
				p.sgr(*st, c.St)
				*st = c.St
				p.s("\x1b[K")
				return
			}
		}
		p.sgr(*st, c.St)
		*st = c.St
		p.s(c.S)
		at = x + int(c.W)
		if at >= len(row) || c.W != 1 || len(c.S) > 1 {
			at = -1 // terminals disagree about widths and the right margin
		}
	}
}

// Paint draws to, plus any history lines that scrolled off since the last call.
// History is written at the top and pushed off, so it lands in the terminal's
// own scrollback, where the usual scroll keys and search work.
func (p *Painter) Paint(to *State, history []*Row) []byte {
	if p.sent == nil {
		p.sent = map[string]int{}
	}
	p.b = append(p.b[:0], syncOn...)
	head := len(p.b)
	from := p.cur
	fresh := from == nil || from.W != to.W || from.H != to.H
	var fm uint32
	var fk uint8
	if from != nil {
		fm, fk = from.Modes, from.Keys
	}
	st := Style{}
	p.s("\x1b[0m")
	if len(history) > 0 && fm&ModeAlt == 0 {
		for len(history) > 0 {
			n := min(len(history), p.H)
			for i, r := range history[:n] {
				p.f("\x1b[%d;1H", i+1)
				p.sgr(st, Style{})
				st = Style{}
				p.s("\x1b[2K")
				p.row(i, nil, r.Cells[:min(len(r.Cells), p.W)], &st)
			}
			p.sgr(st, Style{})
			st = Style{}
			p.f("\x1b[%d;1H%s", p.H, strings.Repeat("\n", n))
			history = history[n:]
		}
		fresh = true
	}
	if (fm^to.Modes)&ModeAlt != 0 {
		fresh = true
	}
	p.modes(fm, to.Modes)
	p.keys(fk, to.Keys)
	if from == nil || from.Title != to.Title {
		p.s("\x1b]2;" + to.Title + "\x1b\\")
	}
	if fresh {
		// Not ESC[2J: many terminals save the screen to scrollback on that.
		for y := range p.H {
			p.f("\x1b[%d;1H\x1b[2K", y+1)
		}
	}
	blankCells := blankRow(to.W).Cells
	for y := 0; y < min(to.H, p.H); y++ {
		old := blankCells
		if !fresh {
			if old = from.Rows[y].Cells; from.Rows[y] == to.Rows[y] {
				continue
			}
		}
		p.row(y, old[:min(to.W, p.W)], to.Rows[y].Cells[:min(to.W, p.W)], &st)
	}
	p.sgr(st, Style{})
	if p.Images && (fresh && len(p.placed) > 0 || !sameImages(p.placed, to.Images)) {
		p.images(to)
	}
	if from != nil && to.Bell > from.Bell {
		p.s("\a")
	}
	if from == nil && to.Cursor != 0 || from != nil && from.Cursor != to.Cursor {
		p.f("\x1b[%d q", to.Cursor)
	}
	idle := from != nil && len(p.b) == head+len("\x1b[0m") && from.X == to.X && from.Y == to.Y && (fm^to.Modes)&ModeCursorHidden == 0
	p.cur = to
	if idle {
		return nil
	}
	p.f("\x1b[%d;%dH", min(to.Y+1, p.H), min(to.X+1, p.W))
	if to.Modes&ModeCursorHidden == 0 {
		p.s("\x1b[?25h")
	}
	p.s(syncOff)
	return p.b
}

func (p *Painter) images(to *State) {
	p.s("\x1b_Ga=d,d=a,q=2\x1b\\")
	for n, m := range to.Images {
		id, ok := p.sent[m.ID]
		if !ok || m.W <= 0 || m.H <= 0 {
			continue
		}
		// Clip to the screen, taking the same share off the source.
		x, y, w, h := max(m.X, 0), max(m.Y, 0), min(m.X+m.W, to.W), min(m.Y+m.H, to.H)
		if w -= x; w <= 0 {
			continue
		}
		if h -= y; h <= 0 {
			continue
		}
		sx, sy := m.SX+(x-m.X)*m.SW/m.W, m.SY+(y-m.Y)*m.SH/m.H
		p.f("\x1b[%d;%dH\x1b_Ga=p,i=%d,p=%d,x=%d,y=%d,w=%d,h=%d,c=%d,r=%d,z=%d,C=1,q=2\x1b\\",
			y+1, x+1, id, n+1, sx, sy, max(1, w*m.SW/m.W), max(1, h*m.SH/m.H), w, h, m.Z)
	}
	p.placed = to.Images
}

// Missing lists images the terminal has not been given yet.
func (p *Painter) Missing(s *State) (ids []string) {
	if p.Images {
		for _, m := range s.Images {
			if _, ok := p.sent[m.ID]; !ok {
				ids = append(ids, m.ID)
			}
		}
	}
	return ids
}

// AddImage returns the bytes that hand a PNG to the terminal.
func (p *Painter) AddImage(id string, png []byte) []byte {
	if p.sent == nil {
		p.sent = map[string]int{}
	}
	n := 7422000 + len(p.sent)
	p.sent[id] = n
	p.placed = []Image{{ID: "stale"}} // place it at the next Paint
	data := base64.StdEncoding.EncodeToString(png)
	var b strings.Builder
	head := "f=100,t=d,q=2,i=" + strconv.Itoa(n) + ","
	for len(data) > 0 {
		k := min(len(data), 4096)
		more := "1"
		if k == len(data) {
			more = "0"
		}
		b.WriteString("\x1b_G" + head + "m=" + more + ";" + data[:k] + "\x1b\\")
		data, head = data[k:], ""
	}
	return []byte(b.String())
}
