// Package screen synchronizes a terminal screen instead of its byte stream.
//
// The host side runs a terminal emulator and takes snapshots. A diff turns any
// snapshot the viewer confirmed into the newest one, so skipped or lost frames
// cost nothing. The viewer paints snapshots itself.
package screen

import (
	"hash/maphash"
	"image/color"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// Color is 0 for default, 1<<24|index, or 2<<24|rgb.
type Color uint32

type Style struct {
	Fg, Bg, Ul Color
	Attrs      uint16 // low byte: uv attributes; next byte: underline style
	Link       string
}

// Cell is one column. A wide grapheme has W 2 and is followed by a W 0 cell.
type Cell struct {
	S  string
	W  uint8
	St Style
}

var blank = Cell{S: " ", W: 1}

// Row is immutable once built, so snapshots share unchanged rows.
type Row struct {
	Cells []Cell
	hash  uint64
}

// Modes the viewer's own terminal must mirror.
const (
	ModeCursorHidden uint32 = 1 << iota
	ModeAlt
	ModeAppCursor
	ModeAppKeypad
	ModePaste
	ModeFocus
	ModeMouseX10
	ModeMouseNormal
	ModeMouseButton
	ModeMouseAny
	ModeMouseSGR
	ModeReverse
)

var decModes = map[int]uint32{
	1: ModeAppCursor, 5: ModeReverse, 9: ModeMouseX10, 66: ModeAppKeypad, 1000: ModeMouseNormal,
	1002: ModeMouseButton, 1003: ModeMouseAny, 1004: ModeFocus, 1006: ModeMouseSGR, 2004: ModePaste,
}

// Image is a picture placed on the grid. ID names its content, so the bytes
// travel once however often it is redrawn.
type Image struct {
	ID             string
	X, Y, W, H     int // cells
	SX, SY, SW, SH int // source pixels
	OX, OY, Z      int
}

type State struct {
	W, H   int
	Rows   []*Row
	X, Y   int
	Modes  uint32
	Cursor uint8 // DECSCUSR value
	Keys   uint8 // kitty keyboard flags
	Title  string
	Bell   uint64
	Hist   int64 // lines that have scrolled off the top, ever
	Images []Image

	fresh int // cells this state does not share with the one it was built from
}

// Fresh is how many cells the state added in memory when it was decoded.
func (s *State) Fresh() int { return s.fresh }

// New returns the blank state every viewer starts from.
func New(w, h int) *State {
	s := &State{W: w, H: h, Rows: make([]*Row, h)}
	r := blankRow(w)
	for i := range s.Rows {
		s.Rows[i] = r
	}
	return s
}

func blankRow(w int) *Row {
	c := make([]Cell, w)
	for i := range c {
		c[i] = blank
	}
	return newRow(c)
}

var seed = maphash.MakeSeed()

func newRow(c []Cell) *Row { return &Row{Cells: c, hash: fold(c)} }

// fold reduces a row to one comparable value.
func fold(c []Cell) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	for i := range c {
		maphash.WriteComparable(&h, c[i])
	}
	return h.Sum64()
}

func (r *Row) equal(o *Row) bool {
	if r == o {
		return true
	}
	if r.hash != o.hash || len(r.Cells) != len(o.Cells) {
		return false
	}
	for i := range r.Cells {
		if r.Cells[i] != o.Cells[i] {
			return false
		}
	}
	return true
}

// Text returns the row without trailing blanks.
func (r *Row) Text() string {
	n := len(r.Cells)
	for n > 0 && r.Cells[n-1].S == " " {
		n--
	}
	b := make([]byte, 0, n)
	for _, c := range r.Cells[:n] {
		b = append(b, c.S...)
	}
	return string(b)
}

func (s *State) Equal(o *State) bool {
	if s.W != o.W || s.H != o.H || s.X != o.X || s.Y != o.Y || s.Modes != o.Modes || s.Cursor != o.Cursor ||
		s.Keys != o.Keys || s.Title != o.Title || s.Bell != o.Bell || s.Hist != o.Hist || !sameImages(s.Images, o.Images) {
		return false
	}
	for i := range s.Rows {
		if !s.Rows[i].equal(o.Rows[i]) {
			return false
		}
	}
	return true
}

func sameImages(a, b []Image) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func convColor(c color.Color) Color {
	switch v := c.(type) {
	case nil:
		return 0
	case ansi.BasicColor:
		return 1<<24 | Color(v)
	case ansi.IndexedColor:
		return 1<<24 | Color(v)
	}
	r, g, b, _ := c.RGBA()
	return 2<<24 | Color(r>>8)<<16 | Color(g>>8)<<8 | Color(b>>8)
}

func convStyle(s *uv.Style, l *uv.Link) Style {
	return Style{Fg: convColor(s.Fg), Bg: convColor(s.Bg), Ul: convColor(s.UnderlineColor),
		Attrs: uint16(s.Attrs) | uint16(s.Underline)<<8, Link: l.URL}
}

// tidy makes a cell's text safe to send: a program can print anything, and
// pile any number of accents on one letter.
func tidy(s string) string {
	if len(s) <= maxCellText && clean(s) {
		return s
	}
	if s = Printable(s, maxCellText); s == "" {
		return " "
	}
	return s
}

// convRow copies emulator cells and repairs any wide cell cut in half.
func convRow(w int, at func(x int) *uv.Cell) []Cell {
	out := make([]Cell, w)
	link, keep, links := "", "", 0
	for x := 0; x < w; x++ {
		c := at(x)
		if c == nil || c.IsZero() {
			out[x] = blank
			continue
		}
		cell := Cell{S: tidy(c.Content), W: 1, St: convStyle(&c.Style, &c.Link)}
		if u := cell.St.Link; u != link {
			link, keep = u, u
			if links += len(u); len(u) > maxLink || links > maxRowLinks || u != "" && !clean(u) {
				keep = ""
			}
		}
		cell.St.Link = keep
		out[x] = cell
		if c.Width == 2 && x+1 < w {
			out[x].W = 2
			x++
			out[x] = Cell{St: cell.St}
		}
	}
	return out
}
