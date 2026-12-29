package screen

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"io"
	"strings"
	"sync"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

const (
	historyLines = 5000
	maxQueued    = 64 // events that wait to be delivered
	maxImageSide = 8192
	maxImageSize = 8 << 20
)

// Event is something a program asked its terminal to do.
type Event struct {
	Kind string // "clipboard", "notify", "show"
	Text string
	Data []byte
}

// Host emulates the terminal next to the program.
type Host struct {
	OnEvent func(Event)
	Token   string // must accompany a "show" request

	mu       sync.Mutex
	em       *cvt.Emulator
	modes    uint32
	cursor   uint8
	keys     [2][]uint8 // kitty keyboard stacks: main, alternate
	title    string
	bell     uint64
	hist     [][]byte // ring of encoded lines
	total    int64    // lines ever added
	bump     chan struct{}
	pngs     map[string][]byte
	ids      map[image.Image]string
	syncTick *time.Timer
}

// NewHost starts an emulator. Answers to terminal queries go to reply.
func NewHost(w, h int, reply io.Writer) *Host {
	t := &Host{em: cvt.NewEmulator(w, h), bump: make(chan struct{}), pngs: map[string][]byte{}, ids: map[image.Image]string{}}
	t.em.Scrollback().SetSink(func(l uv.Line) {
		t.hist = append(t.hist, EncodeLine(convRow(len(l), func(x int) *uv.Cell { return &l[x] })))
		t.total++
		if len(t.hist) > 2*historyLines {
			t.hist = append([][]byte(nil), t.hist[len(t.hist)-historyLines:]...)
		}
	})
	// The handler may need locks that a writer holds, so it runs on its own, and
	// one event after the other. A flood drops the newest.
	var queue struct {
		sync.Mutex
		events []Event
	}
	event := func(e Event) {
		if t.OnEvent == nil {
			return
		}
		queue.Lock()
		defer queue.Unlock()
		if len(queue.events) >= maxQueued {
			return
		}
		if queue.events = append(queue.events, e); len(queue.events) > 1 {
			return // the one that runs takes it
		}
		go func() {
			queue.Lock()
			defer queue.Unlock()
			for len(queue.events) > 0 {
				e := queue.events[0]
				queue.Unlock()
				t.OnEvent(e)
				queue.Lock()
				queue.events = queue.events[1:]
			}
		}()
	}
	set := func(on bool) func(ansi.Mode) {
		return func(m ansi.Mode) {
			if d, ok := m.(ansi.DECMode); ok {
				t.flag(decModes[int(d)], on)
			}
		}
	}
	t.em.SetCallbacks(cvt.Callbacks{
		Bell:             func() { t.bell++ },
		Title:            func(s string) { t.title = Printable(s, 256) },
		AltScreen:        func(on bool) { t.flag(ModeAlt, on) },
		CursorVisibility: func(on bool) { t.flag(ModeCursorHidden, !on) },
		CursorStyle: func(s cvt.CursorStyle, blink bool) {
			t.cursor = uint8(s)*2 + 2
			if blink {
				t.cursor--
			}
		},
		EnableMode:     set(true),
		DisableMode:    set(false),
		WriteClipboard: func(_ byte, b []byte) { event(Event{Kind: "clipboard", Data: bytes.Clone(b)}) },
		Notify: func(title, body string) {
			event(Event{Kind: "notify", Text: Printable(strings.TrimSpace(title+" "+body), 256)})
		},
	})
	// Kitty keyboard protocol: push, pop, set, query.
	csi := func(prefix byte, f func(p ansi.Params)) {
		t.em.RegisterCsiHandler(ansi.Command(prefix, 0, 'u'), func(p ansi.Params) bool { f(p); return true })
	}
	arg := func(p ansi.Params, i, def int) int { v, _, _ := p.Param(i, def); return v }
	stack := func() *[]uint8 {
		if t.modes&ModeAlt != 0 {
			return &t.keys[1]
		}
		return &t.keys[0]
	}
	csi('>', func(p ansi.Params) {
		if s := stack(); len(*s) < 32 {
			*s = append(*s, uint8(arg(p, 0, 0)&31))
		}
	})
	csi('<', func(p ansi.Params) {
		s := stack()
		*s = (*s)[:max(0, len(*s)-max(1, arg(p, 0, 1)))]
	})
	csi('=', func(p ansi.Params) {
		s := stack()
		if len(*s) == 0 {
			*s = []uint8{0}
		}
		top, v := &(*s)[len(*s)-1], uint8(arg(p, 0, 0)&31)
		switch arg(p, 1, 1) {
		case 2:
			*top |= v
		case 3:
			*top &^= v
		default:
			*top = v
		}
	})
	replies := make(chan []byte, 64)
	csi('?', func(ansi.Params) {
		select {
		case replies <- []byte("\x1b[?" + itoa(int(t.keyFlags())) + "u"):
		default:
		}
	})
	t.em.RegisterOscHandler(7422, func(b []byte) bool {
		// "7422;show;<token>;<path>". The token keeps printed text from
		// opening files on the viewer's machine.
		if f := strings.SplitN(string(b), ";", 4); len(f) == 4 && f[1] == "show" && t.Token != "" && f[2] == t.Token {
			event(Event{Kind: "show", Text: f[3]})
		}
		return true
	})
	// The emulator's own answers arrive through a blocking pipe. Queue them, so
	// a program that ignores its input cannot stall its output.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := t.em.Read(buf)
			if n > 0 {
				select {
				case replies <- bytes.Clone(buf[:n]):
				default:
				}
			}
			if err != nil {
				close(replies)
				return
			}
		}
	}()
	go func() {
		for b := range replies {
			reply.Write(b)
		}
	}()
	return t
}

func itoa(v int) string {
	if v < 10 {
		return string(rune('0' + v))
	}
	return itoa(v/10) + itoa(v%10)
}

// Printable drops control characters, so text cannot act on a terminal.
func Printable(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r < 0xa0 {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "")
	}
	return s
}

func (t *Host) flag(bit uint32, on bool) {
	if on {
		t.modes |= bit
	} else {
		t.modes &^= bit
	}
}

func (t *Host) keyFlags() uint8 {
	s := t.keys[0]
	if t.modes&ModeAlt != 0 {
		s = t.keys[1]
	}
	if len(s) == 0 {
		return 0
	}
	return s[len(s)-1]
}

func (t *Host) changed() {
	close(t.bump)
	t.bump = make(chan struct{})
}

// Poke wakes everyone waiting for a change.
func (t *Host) Poke() { t.mu.Lock(); defer t.mu.Unlock(); t.changed() }

// Changed returns a channel that closes at the next change.
func (t *Host) Changed() <-chan struct{} { t.mu.Lock(); defer t.mu.Unlock(); return t.bump }

func (t *Host) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.em.Write(p)
	t.changed()
	// Synchronized output can hold a frame back. Look again once it expires.
	if t.syncTick == nil {
		t.syncTick = time.AfterFunc(cvt.SyncTimeout+10*time.Millisecond, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.changed()
		})
	} else {
		t.syncTick.Reset(cvt.SyncTimeout + 10*time.Millisecond)
	}
	return len(p), nil
}

func (t *Host) Title() string { t.mu.Lock(); defer t.mu.Unlock(); return t.title }

// Resize also takes the viewer's cell size in pixels, if known, for images.
func (t *Host) Resize(w, h, cw, ch int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cw > 0 && ch > 0 {
		t.em.SetCellSize(cw, ch)
	}
	if w != t.em.Width() || h != t.em.Height() {
		t.em.Resize(w, h)
	}
	t.changed()
}

func (t *Host) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.syncTick != nil {
		t.syncTick.Stop()
	}
	t.em.Close()
}

// Snapshot captures the screen, sharing rows with prev where they match.
func (t *Host) Snapshot(prev *State) *State {
	t.mu.Lock()
	defer t.mu.Unlock()
	w, h := t.em.Width(), t.em.Height()
	pos := t.em.CursorPosition()
	s := &State{W: w, H: h, X: min(max(pos.X, 0), w-1), Y: min(max(pos.Y, 0), h-1), Modes: t.modes, Cursor: t.cursor,
		Keys: t.keyFlags(), Title: t.title, Bell: t.bell, Hist: t.total, Rows: make([]*Row, h)}
	for y := range h {
		r := newRow(convRow(w, func(x int) *uv.Cell { return t.em.CellAt(x, y) }))
		if prev != nil && y < prev.H && r.equal(prev.Rows[y]) {
			r = prev.Rows[y]
		}
		s.Rows[y] = r
	}
	live := map[image.Image]string{}
	for _, m := range t.em.Images() {
		id := t.imageID(m.Image)
		if id == "" || len(s.Images) == maxImages {
			continue
		}
		live[m.Image] = id
		s.Images = append(s.Images, Image{ID: id, X: m.Bounds.Min.X, Y: m.Bounds.Min.Y, W: m.Bounds.Dx(), H: m.Bounds.Dy(),
			SX: m.Source.Min.X, SY: m.Source.Min.Y, SW: m.Source.Dx(), SH: m.Source.Dy(), OX: m.Offset.X, OY: m.Offset.Y, Z: m.Z})
	}
	t.ids = live
	return s
}

func (t *Host) imageID(m image.Image) string {
	if id, ok := t.ids[m]; ok {
		return id
	}
	b := m.Bounds()
	if b.Empty() || b.Dx() > maxImageSide || b.Dy() > maxImageSide {
		return ""
	}
	var buf bytes.Buffer
	if (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, m) != nil || buf.Len() > maxImageSize {
		return ""
	}
	h := sha256.Sum256(buf.Bytes())
	id := hex.EncodeToString(h[:12])
	if len(t.pngs) > 32 { // keep the ones on screen
		keep := map[string][]byte{}
		for _, k := range t.ids {
			keep[k] = t.pngs[k]
		}
		t.pngs = keep
	}
	t.pngs[id] = buf.Bytes()
	t.ids[m] = id
	return id
}

// PNG returns the bytes of an image that Snapshot named.
func (t *Host) PNG(id string) []byte { t.mu.Lock(); defer t.mu.Unlock(); return t.pngs[id] }

// History returns up to max lines starting at absolute index from, or at the
// oldest line still held.
func (t *Host) History(from int64, max int) (start int64, lines [][]byte, total int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	oldest := t.total - int64(min(len(t.hist), historyLines))
	if from < oldest {
		from = oldest
	}
	if from >= t.total {
		return t.total, nil, t.total
	}
	i := len(t.hist) - int(t.total-from)
	return from, append([][]byte(nil), t.hist[i:min(len(t.hist), i+max)]...), t.total
}
