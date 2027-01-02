package screen

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
)

func host(t testing.TB, w, h int) *Host {
	x := NewHost(w, h, io.Discard)
	t.Cleanup(x.Close)
	return x
}

// noise writes a burst that looks like a busy terminal program.
func noise(r *rand.Rand, w, h int) string {
	var b strings.Builder
	words := []string{"hello", "漢字かな", "é", "👩‍👩‍👧", "────", "  ", "ok", "\t", "🚀x", "ünï"}
	for range 1 + r.IntN(30) {
		switch r.IntN(16) {
		case 0:
			fmt.Fprintf(&b, "\x1b[%d;%dH", 1+r.IntN(h), 1+r.IntN(w))
		case 1:
			fmt.Fprintf(&b, "\x1b[%d;%dm", 30+r.IntN(8), 40+r.IntN(8))
		case 2:
			fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm", r.IntN(256), r.IntN(256), r.IntN(256))
		case 3:
			fmt.Fprintf(&b, "\x1b[%dm", []int{0, 1, 2, 3, 4, 7, 9}[r.IntN(7)])
		case 4:
			fmt.Fprintf(&b, "\x1b[%dJ", r.IntN(3))
		case 5:
			fmt.Fprintf(&b, "\x1b[%dK", r.IntN(3))
		case 6:
			fmt.Fprintf(&b, "\x1b[%d%c", 1+r.IntN(4), "LMPS@XT"[r.IntN(7)])
		case 7:
			lo := 1 + r.IntN(h-1)
			fmt.Fprintf(&b, "\x1b[%d;%dr", lo, lo+1+r.IntN(h-lo))
		case 8:
			b.WriteString([]string{"\x1b[?1049h", "\x1b[?1049l", "\x1b[?25l", "\x1b[?25h", "\x1b[?2004h", "\x1b[r"}[r.IntN(6)])
		case 9:
			fmt.Fprintf(&b, "\x1b]8;;https://e.x/%d\x1b\\link\x1b]8;;\x1b\\", r.IntN(3))
		case 10, 11, 12:
			b.WriteString("\r\n")
		default:
			b.WriteString(words[r.IntN(len(words))])
		}
	}
	return b.String()
}

// Frames are dropped at random. The viewer must still land on the exact screen,
// both as state and as painted on an independent emulator.
func TestSyncFidelity(t *testing.T) {
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1))
			w, h := 20+r.IntN(80), 5+r.IntN(30)
			hs := host(t, w, h)
			outer := cvt.NewEmulator(w, h)
			go io.Copy(io.Discard, outer)
			defer outer.Close()
			p := &Painter{W: w, H: h}
			outer.Write(p.Start())
			acked, have := New(w, h), New(w, h) // both ends agree on "acked"
			for range 60 {
				hs.Write([]byte(noise(r, w, h)))
				if r.IntN(25) == 0 {
					w, h = 20+r.IntN(80), 5+r.IntN(30)
					hs.Resize(w, h, 0, 0)
					outer.Resize(w, h)
					p.W, p.H = w, h
					p.Forget()
				}
				now := hs.Snapshot(acked)
				d := Diff(acked, now)
				if r.IntN(3) == 0 {
					continue // lost
				}
				got, err := Apply(have, d)
				if err != nil || !got.Equal(now) {
					t.Fatalf("apply: %v", err)
				}
				outer.Write(p.Paint(got, nil))
				acked, have = now, got
				for y := range h {
					want := now.Rows[y].Cells
					paint := convRow(w, func(x int) *uv.Cell { return outer.CellAt(x, y) })
					for x := range want {
						if want[x] != paint[x] {
							t.Fatalf("cell %d,%d: painted %+v want %+v", x, y, paint[x], want[x])
						}
					}
				}
			}
		})
	}
}

func TestHistoryReachesNativeScrollback(t *testing.T) {
	hs := host(t, 40, 10)
	outer := cvt.NewEmulator(40, 10)
	go io.Copy(io.Discard, outer)
	outer.WriteString("before\r\n$ access shell box")
	p := &Painter{W: 40, H: 10}
	outer.Write(p.Start())
	st, seen := New(40, 10), int64(0)
	n := 0
	for _, burst := range []int{3, 25, 1, 0, 60} {
		for range burst {
			fmt.Fprintf(hs, "\x1b[3%dmline %d\x1b[0m\r\n", n%8, n)
			n++
		}
		st = hs.Snapshot(st)
		start, enc, total := hs.History(seen, 1000)
		if start != seen {
			t.Fatal("gap")
		}
		rows, err := UnpackLines(PackLines(enc))
		if err != nil {
			t.Fatal(err)
		}
		seen = total
		outer.Write(p.Paint(st, rows))
	}
	var got []string
	for y := range outer.ScrollbackLen() {
		var c []Cell
		c = convRow(40, func(x int) *uv.Cell { return outer.ScrollbackCellAt(x, y) })
		got = append(got, newRow(c).Text())
	}
	all := strings.Join(got, "\n")
	if !strings.HasPrefix(all, "before\n$ access shell box") {
		t.Fatalf("lost earlier content: %q", all[:60])
	}
	i := strings.Index(all, "line 0")
	for y := range 10 {
		all += "\n" + st.Rows[y].Text()
	}
	var want strings.Builder
	for k := range n {
		fmt.Fprintf(&want, "line %d\n", k)
	}
	if i < 0 || strings.TrimSpace(all[i:]) != strings.TrimSpace(want.String()) {
		t.Fatalf("scrollback differs:\n%s", all)
	}
}

func FuzzApply(f *testing.F) {
	f.Add(Diff(New(10, 4), New(12, 5)))
	hs := host(f, 10, 4)
	hs.Write([]byte("hi 漢 \x1b[31mred"))
	f.Add(Diff(New(10, 4), hs.Snapshot(nil)))
	f.Fuzz(func(t *testing.T, b []byte) {
		if s, err := Apply(New(10, 4), b); err == nil {
			(&Painter{W: 10, H: 4}).Paint(s, nil)
		}
		if rows, err := UnpackLines(b); err == nil {
			(&Painter{W: 10, H: 4}).Paint(New(10, 4), rows)
		}
	})
}

// A hostile host must not be able to smuggle escape sequences to the viewer.
func TestControlBytesRefused(t *testing.T) {
	s := New(10, 2)
	c := append([]Cell(nil), s.Rows[0].Cells...)
	c[0] = Cell{S: "\x1b", W: 1}
	c[1] = Cell{S: "]", W: 1}
	bad := *s
	bad.Rows = []*Row{newRow(c), s.Rows[1]}
	if _, err := Apply(s, Diff(s, &bad)); err == nil {
		t.Fatal("control byte accepted in a cell")
	}
	for _, f := range []func(*State){
		func(b *State) { b.Title = "x\x07\x1b]52;c;AAAA\x07" },
		func(b *State) {
			c := append([]Cell(nil), s.Rows[0].Cells...)
			c[0] = Cell{S: "a", W: 1, St: Style{Link: "http://x\x1b\\\x1b]52;c;AA\x07"}}
			b.Rows = []*Row{newRow(c), s.Rows[1]}
		},
	} {
		bad := *s
		f(&bad)
		if got, err := Apply(s, Diff(s, &bad)); err == nil {
			if out := string((&Painter{W: 10, H: 2}).Paint(got, nil)); strings.Contains(out, "]52;") {
				t.Fatalf("smuggled: %q", out)
			}
		}
	}
}

func TestPrediction(t *testing.T) {
	s := New(20, 3)
	hs := host(t, 20, 3)
	p := &Predictor{Always: true}
	hs.Write([]byte("$ "))
	s = hs.Snapshot(nil)
	text := func(v *State) string { return v.Rows[v.Y].Text() }
	p.Input(s, []byte("l"), 0)
	if text(p.Overlay(s, 0)) != "$" {
		t.Fatal("unproven guess was shown")
	}
	hs.Write([]byte("l"))
	s = hs.Snapshot(s)
	p.Judge(s, 1)
	p.Input(s, []byte("s -la"), 1)
	o := p.Overlay(s, 0)
	if text(o) != "$ ls -la" || o.X != 8 {
		t.Fatalf("%q cursor %d", text(o), o.X)
	}
	p.Input(s, []byte{0x7f}, 6)
	if o = p.Overlay(s, 0); text(o) != "$ ls -l" || o.X != 7 {
		t.Fatalf("after backspace %q %d", text(o), o.X)
	}
	hs.Write([]byte("s -la\b \b"))
	s = hs.Snapshot(s)
	p.Judge(s, 7)
	if p.Pending() || text(p.Overlay(s, 0)) != "$ ls -l" {
		t.Fatal("confirmed guesses should be gone")
	}
	// Password prompt: nothing is echoed, so nothing may ever appear.
	hs.Write([]byte("\r\nPassword: "))
	s = hs.Snapshot(s)
	p.Input(s, []byte("\r"), 7)
	p.Input(s, []byte("hunter2"), 8)
	for done := int64(8); done <= 15; done++ {
		if strings.Contains(text(p.Overlay(s, time.Second)), "h") {
			t.Fatal("password shown")
		}
		p.Judge(s, done)
		p.Input(s, []byte("x"), 15)
	}
	// Fast links show the real thing only.
	p = &Predictor{confirmed: 5}
	p.Input(s, []byte("a"), 0)
	if p.Overlay(s, 5*time.Millisecond) != s {
		t.Fatal("guessed on a fast link")
	}
}

func TestImagesTravelOnce(t *testing.T) {
	hs := host(t, 40, 12)
	hs.Resize(40, 12, 10, 20)
	img := image.NewRGBA(image.Rect(0, 0, 40, 40))
	for i := range 40 {
		img.Set(i, i, color.RGBA{255, 0, 0, 255})
	}
	raw := (&Painter{}).AddImage("x", mustPNG(img))
	hs.Write(raw)
	hs.Write([]byte("\x1b_Ga=p,i=7422000,q=2\x1b\\"))
	s := hs.Snapshot(nil)
	if len(s.Images) != 1 || hs.PNG(s.Images[0].ID) == nil {
		t.Fatalf("%+v", s.Images)
	}
	got, err := Apply(New(40, 12), Diff(New(40, 12), s))
	if err != nil || !got.Equal(s) {
		t.Fatal(err)
	}
	p := &Painter{W: 40, H: 12, Images: true}
	if m := p.Missing(got); len(m) != 1 {
		t.Fatal(m)
	}
	p.AddImage(s.Images[0].ID, hs.PNG(s.Images[0].ID))
	if out := p.Paint(got, nil); !bytes.Contains(out, []byte("a=p,i=7422000")) || len(p.Missing(got)) != 0 {
		t.Fatalf("%q", out)
	}
}

func TestKeyboardProtocol(t *testing.T) {
	pr, pw := io.Pipe()
	hs := NewHost(20, 5, pw)
	defer hs.Close()
	hs.Write([]byte("\x1b[>5u\x1b[?u"))
	b := make([]byte, 32)
	n, _ := pr.Read(b)
	if string(b[:n]) != "\x1b[?5u" || hs.Snapshot(nil).Keys != 5 {
		t.Fatalf("%q %d", b[:n], hs.Snapshot(nil).Keys)
	}
	hs.Write([]byte("\x1b[<u"))
	if hs.Snapshot(nil).Keys != 0 {
		t.Fatal("pop")
	}
}

func BenchmarkFrame(b *testing.B) {
	hs := host(b, 200, 60)
	for i := range 60 {
		fmt.Fprintf(hs, "\r\n\x1b[3%dm%s", i%8, strings.Repeat("some code here ", 12))
	}
	prev := hs.Snapshot(nil)
	for i := 0; b.Loop(); i++ {
		fmt.Fprintf(hs, "\x1b[30;5H%d", i)
		s := hs.Snapshot(prev)
		Diff(prev, s)
		prev = s
	}
}

func mustPNG(m image.Image) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func TestEventsKeepTheirOrder(t *testing.T) {
	h := NewHost(80, 24, io.Discard)
	got := make(chan Event, 100)
	h.OnEvent = func(e Event) { time.Sleep(time.Millisecond); got <- e }
	for i := range 40 {
		fmt.Fprintf(h, "\x1b]9;message %d\a", i)
	}
	for i := range 40 {
		if e := <-got; e.Text != fmt.Sprintf("message %d", i) {
			t.Fatalf("message %d was %q", i, e.Text)
		}
	}
	h.OnEvent = func(e Event) { time.Sleep(time.Millisecond); got <- e } // a flood is cut short, and ends
	for i := range 5000 {
		fmt.Fprintf(h, "\x1b]9;flood %d\a", i)
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(got); n == 0 || n > 100 {
		t.Fatal(n)
	}
}
