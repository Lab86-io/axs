package screen

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"io"
	"unicode/utf8"
)

// Limits on what a decoder accepts. The other side is not trusted, and a few
// bytes can describe a very large screen.
const (
	MaxSide      = 1000
	MaxCells     = 250_000 // on one screen
	MaxBatch     = 200_000 // cells in one history frame
	maxCellText  = 64      // bytes; the longest emoji sequences take about 35
	maxLink      = 2 << 10
	maxTitle     = 1 << 10
	maxImageID   = 128
	maxInflat    = 48 << 20
	maxImages    = 256
	maxRowLinks  = 16 << 10 // bytes of link targets in one row, on the sending side
	maxBatchSend = 256 << 10
)

// ErrMalformed means the other side sent something no honest peer would.
var ErrMalformed = errors.New("malformed screen data")

var errBad = ErrMalformed

type enc struct {
	b      []byte
	styles map[Style]uint64
}

func (e *enc) u(v uint64)   { e.b = binary.AppendUvarint(e.b, v) }
func (e *enc) i(v int)      { e.b = binary.AppendVarint(e.b, int64(v)) }
func (e *enc) str(s string) { e.u(uint64(len(s))); e.b = append(e.b, s...) }

func (e *enc) style(s Style) {
	if i, ok := e.styles[s]; ok {
		e.u(i)
		return
	}
	n := uint64(len(e.styles))
	e.styles[s] = n
	e.u(n)
	e.u(uint64(s.Fg))
	e.u(uint64(s.Bg))
	e.u(uint64(s.Ul))
	e.u(uint64(s.Attrs))
	e.str(s.Link)
}

// Run kinds.
const (
	runText   = iota // n single-width, single-rune cells
	runRepeat        // one single-width cell, repeated
	runCell          // one grapheme of any width
)

func simple(c *Cell) bool { return c.W == 1 && utf8.RuneCountInString(c.S) == 1 }

// row encodes the cells of to that differ from base, as skip-prefixed runs.
func (e *enc) row(base, to []Cell) {
	type run struct{ skip, kind, from, n int }
	var runs []run
	pos := 0
	for x := 0; x < len(to); {
		if to[x].W == 0 || to[x] == base[x] && (to[x].W != 2 || x+1 < len(to) && base[x+1] == to[x+1]) {
			x++
			continue
		}
		r := run{skip: x - pos, from: x, n: 1}
		c := &to[x]
		if !simple(c) {
			r.kind = runCell
			x += int(c.W)
		} else {
			n := 1
			for x+n < len(to) && to[x+n] == *c {
				n++
			}
			if n >= 4 {
				r.kind, r.n = runRepeat, n
			} else {
				// Extend through matching cells too when the gap is short.
				gap := 0
				for n = 1; x+n < len(to); n++ {
					d := &to[x+n]
					if !simple(d) || d.St != c.St {
						break
					}
					if x+n+4 < len(to) && *d == to[x+n+1] && *d == to[x+n+2] && *d == to[x+n+3] && *d == to[x+n+4] {
						n++
						break
					}
					if *d == base[x+n] {
						if gap++; gap > 4 {
							n++
							break
						}
					} else {
						gap = 0
					}
				}
				r.kind, r.n = runText, n-gap
			}
			x += r.n
		}
		runs = append(runs, r)
		pos = x
	}
	e.u(uint64(len(runs)))
	for _, r := range runs {
		e.u(uint64(r.skip)<<2 | uint64(r.kind))
		c := &to[r.from]
		e.style(c.St)
		switch r.kind {
		case runText:
			n := 0
			for i := range r.n {
				n += len(to[r.from+i].S)
			}
			e.u(uint64(n))
			for i := range r.n {
				e.b = append(e.b, to[r.from+i].S...)
			}
		case runRepeat:
			e.u(uint64(r.n))
			e.str(c.S)
		case runCell:
			e.u(uint64(c.W))
			e.str(c.S)
		}
	}
}

// Row operations.
const (
	rowSame  = iota // n rows unchanged
	rowCopy         // n rows moved from elsewhere in the base
	rowPatch        // one row, as changes to the base row in the same place
)

// Diff encodes the change from one state to another.
func Diff(from, to *State) []byte {
	e := &enc{styles: map[Style]uint64{}}
	e.u(uint64(to.W))
	e.u(uint64(to.H))
	e.i(to.X)
	e.i(to.Y)
	e.u(uint64(to.Modes))
	e.b = append(e.b, to.Cursor, to.Keys)
	e.u(to.Bell - from.Bell)
	e.u(uint64(to.Hist - from.Hist))
	flags := byte(0)
	if to.Title != from.Title {
		flags |= 1
	}
	if !sameImages(to.Images, from.Images) {
		flags |= 2
	}
	e.b = append(e.b, flags)
	if flags&1 != 0 {
		e.str(to.Title)
	}
	if flags&2 != 0 {
		e.u(uint64(len(to.Images)))
		for _, m := range to.Images {
			e.str(m.ID)
			for _, v := range []int{m.X, m.Y, m.W, m.H, m.SX, m.SY, m.SW, m.SH, m.OX, m.OY, m.Z} {
				e.i(v)
			}
		}
	}
	base := baseRows(from, to.W, to.H)
	at := map[uint64]int{}
	for i, r := range base {
		if _, ok := at[r.hash]; !ok {
			at[r.hash] = i
		}
	}
	for y := 0; y < to.H; {
		n := 0
		for y+n < to.H && to.Rows[y+n].equal(base[y+n]) {
			n++
		}
		if n > 0 {
			e.u(uint64(n)<<2 | rowSame)
			y += n
			continue
		}
		if src, ok := at[to.Rows[y].hash]; ok && to.Rows[y].equal(base[src]) {
			for n = 1; y+n < to.H && src+n < to.H && to.Rows[y+n].equal(base[src+n]); n++ {
			}
			e.u(uint64(n)<<2 | rowCopy)
			e.u(uint64(src))
			y += n
			continue
		}
		e.u(1<<2 | rowPatch)
		e.row(base[y].Cells, to.Rows[y].Cells)
		y++
	}
	return pack(e.b)
}

// baseRows views from as a w by h grid; anything outside it is blank.
func baseRows(from *State, w, h int) []*Row {
	if from.W == w && from.H == h {
		return from.Rows
	}
	return New(w, h).Rows
}

type dec struct {
	b      []byte
	err    error
	styles []Style
}

func (d *dec) fail() { d.err, d.b = errBad, nil }

func (d *dec) u() uint64 {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail()
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *dec) i() int {
	v, n := binary.Varint(d.b)
	if n <= 0 || v > 1<<31 || v < -(1<<31) {
		d.fail()
		return 0
	}
	d.b = d.b[n:]
	return int(v)
}

func (d *dec) n(max int) int {
	v := d.u()
	if v > uint64(max) {
		d.fail()
		return 0
	}
	return int(v)
}

func (d *dec) byte() byte {
	if len(d.b) == 0 {
		d.fail()
		return 0
	}
	c := d.b[0]
	d.b = d.b[1:]
	return c
}

func (d *dec) str(max int) string {
	n := d.n(max)
	if n > len(d.b) {
		d.fail()
		return ""
	}
	s := string(d.b[:n])
	d.b = d.b[n:]
	if s != "" && !clean(s) {
		d.fail()
		return ""
	}
	return s
}

func (d *dec) style() Style {
	i := d.n(1 << 20)
	if i < len(d.styles) {
		return d.styles[i]
	}
	if i != len(d.styles) || d.err != nil {
		d.fail()
		return Style{}
	}
	s := Style{Fg: Color(d.n(1<<26 - 1)), Bg: Color(d.n(1<<26 - 1)), Ul: Color(d.n(1<<26 - 1)), Attrs: uint16(d.n(1<<16 - 1)), Link: d.str(maxLink)}
	d.styles = append(d.styles, s)
	return s
}

// clean refuses text that would act as a control sequence when painted.
func clean(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r >= 0x7f && r < 0xa0 {
			return false
		}
	}
	return true
}

func (d *dec) row(cells []Cell) {
	x := 0
	put := func(c Cell) {
		if x+int(c.W) > len(cells) || c.W == 0 {
			d.fail()
			return
		}
		cells[x] = c
		if c.W == 2 {
			cells[x+1] = Cell{St: c.St}
		}
		x += int(c.W)
	}
	for range d.n(len(cells)) {
		v := d.u()
		skip := v >> 2
		if skip > uint64(len(cells)-x) {
			d.fail()
			return
		}
		x += int(skip)
		st := d.style()
		switch v & 3 {
		case runText:
			s := d.str(utf8.UTFMax * len(cells))
			if d.err != nil || !clean(s) {
				d.fail()
				return
			}
			for i := 0; i < len(s) && d.err == nil; {
				_, n := utf8.DecodeRuneInString(s[i:])
				put(Cell{S: s[i : i+n], W: 1, St: st})
				i += n
			}
		case runRepeat:
			n, s := d.n(len(cells)-x), d.str(utf8.UTFMax)
			if d.err != nil || !clean(s) || utf8.RuneCountInString(s) != 1 {
				d.fail()
				return
			}
			for range n {
				put(Cell{S: s, W: 1, St: st})
			}
		case runCell:
			w, s := d.n(2), d.str(maxCellText)
			if d.err != nil || !clean(s) {
				d.fail()
				return
			}
			put(Cell{S: s, W: uint8(w), St: st})
		default:
			d.fail()
		}
		if d.err != nil {
			return
		}
	}
	// A patch may overwrite half of a wide cell. Blank the other half.
	for x := range cells {
		switch {
		case cells[x].W == 2 && (x+1 == len(cells) || cells[x+1].W != 0):
			cells[x] = Cell{S: " ", W: 1, St: cells[x].St}
		case cells[x].W == 0 && (x == 0 || cells[x-1].W != 2):
			cells[x] = Cell{S: " ", W: 1, St: cells[x].St}
		}
	}
}

// Apply rebuilds the newer state from the base it was encoded against.
func Apply(from *State, diff []byte) (*State, error) {
	raw, err := unpack(diff)
	if err != nil {
		return nil, err
	}
	d := &dec{b: raw}
	w, h := d.n(MaxSide), d.n(MaxSide)
	if d.err != nil || w == 0 || h == 0 || w*h > MaxCells {
		return nil, errBad
	}
	to := &State{W: w, H: h, X: d.i(), Y: d.i(), Modes: uint32(d.n(1<<31 - 1)), Cursor: d.byte(), Keys: d.byte(), Title: from.Title, Images: from.Images}
	to.Bell = from.Bell + d.u()
	to.Hist = from.Hist + int64(d.n(1<<62))
	flags := d.byte()
	if flags&1 != 0 {
		to.Title = d.str(maxTitle)
	}
	if flags&2 != 0 {
		to.Images = nil
		for range d.n(maxImages) {
			m := Image{ID: d.str(maxImageID)}
			for _, p := range []*int{&m.X, &m.Y, &m.W, &m.H, &m.SX, &m.SY, &m.SW, &m.SH, &m.OX, &m.OY, &m.Z} {
				*p = d.i()
			}
			to.Images = append(to.Images, m)
		}
	}
	if d.err != nil || to.X < 0 || to.Y < 0 || to.X > w || to.Y >= h || to.Cursor > 6 {
		return nil, errBad
	}
	base := baseRows(from, w, h)
	to.Rows = make([]*Row, 0, h)
	for len(to.Rows) < h {
		v := d.u()
		n := v >> 2
		if d.err != nil || n == 0 || n > uint64(h-len(to.Rows)) {
			return nil, errBad
		}
		y := len(to.Rows)
		switch v & 3 {
		case rowSame:
			to.Rows = append(to.Rows, base[y:y+int(n)]...)
		case rowCopy:
			src := d.n(h - int(n))
			if d.err != nil {
				return nil, errBad
			}
			to.Rows = append(to.Rows, base[src:src+int(n)]...)
		case rowPatch:
			c := append([]Cell(nil), base[y].Cells...)
			d.row(c)
			if d.err != nil {
				return nil, errBad
			}
			to.Rows = append(to.Rows, newRow(c))
			to.fresh += w
		default:
			return nil, errBad
		}
	}
	return to, d.err
}

// EncodeLine makes a self-contained history line.
func EncodeLine(cells []Cell) []byte {
	n := len(cells)
	for n > 0 && cells[n-1] == blank {
		n--
	}
	e := &enc{styles: map[Style]uint64{}}
	e.u(uint64(n))
	e.row(blankRow(n).Cells, cells[:n])
	return e.b
}

// Batch returns how many of the lines fit in one history frame.
func Batch(lines [][]byte) int {
	cells, size := 0, 0
	for i, l := range lines {
		w, _ := binary.Uvarint(l)
		cells += int(w)
		size += len(l)
		if i > 0 && (cells > MaxBatch/2 || size > maxBatchSend) {
			return i
		}
	}
	return len(lines)
}

// PackLines joins encoded lines for the wire.
func PackLines(lines [][]byte) []byte {
	e := &enc{}
	e.u(uint64(len(lines)))
	for _, l := range lines {
		e.u(uint64(len(l)))
		e.b = append(e.b, l...)
	}
	return pack(e.b)
}

func UnpackLines(b []byte) ([]*Row, error) {
	raw, err := unpack(b)
	if err != nil {
		return nil, err
	}
	d := &dec{b: raw}
	var out []*Row
	cells := 0
	for range d.n(1 << 13) {
		n := d.n(len(d.b))
		if d.err != nil || n > len(d.b) {
			return nil, errBad
		}
		l := &dec{b: d.b[:n]}
		d.b = d.b[n:]
		w := l.n(MaxSide)
		if cells += w; cells > MaxBatch {
			return nil, errBad
		}
		c := blankRow(w).Cells
		l.row(c)
		if l.err != nil {
			return nil, l.err
		}
		out = append(out, newRow(c))
	}
	return out, d.err
}

// pack compresses when that helps. The first byte says which form follows.
func pack(b []byte) []byte {
	if len(b) > 96 {
		var z bytes.Buffer
		z.WriteByte(1)
		w, _ := flate.NewWriter(&z, 6)
		w.Write(b)
		w.Close()
		if z.Len() < len(b) {
			return z.Bytes()
		}
	}
	return append([]byte{0}, b...)
}

func unpack(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, errBad
	}
	if b[0] == 0 {
		return b[1:], nil
	}
	out, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(b[1:])), maxInflat+1))
	if err != nil || len(out) > maxInflat {
		return nil, errBad
	}
	return out, nil
}
