package screen

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// A few bytes can describe a screen of any size. The decoder must refuse the
// ones that would eat the viewer's memory.
func TestDecoderBombs(t *testing.T) {
	head := func(w, h uint64) *enc {
		e := &enc{styles: map[Style]uint64{}}
		e.u(w)
		e.u(h)
		e.i(0)
		e.i(0)
		e.u(0)
		e.b = append(e.b, 0, 0)
		e.u(0)
		e.u(0)
		e.b = append(e.b, 0)
		return e
	}
	big := head(1000, 1000)
	for range 1000 {
		big.u(1<<2 | rowPatch)
		big.u(0)
	}
	if _, err := Apply(New(1, 1), pack(big.b)); !errors.Is(err, ErrMalformed) {
		t.Errorf("a screen of a million cells: %v", err)
	}
	most := head(1000, MaxCells/1000)
	for range MaxCells / 1000 {
		most.u(1<<2 | rowPatch)
		most.u(0)
	}
	if st, err := Apply(New(1, 1), pack(most.b)); err != nil || st.Fresh() != MaxCells {
		t.Errorf("the largest screen: %v", err)
	}
	h := &enc{}
	h.u(8000)
	for range 8000 {
		h.u(3)
		h.b = append(h.b, 0xe8, 0x07, 0) // 1000 blank columns
	}
	if _, err := UnpackLines(pack(h.b)); !errors.Is(err, ErrMalformed) {
		t.Errorf("a history frame of 8 million cells: %v", err)
	}
	long := head(4, 1)
	long.u(1<<2 | rowPatch)
	long.u(1)
	long.u(runRepeat)
	long.style(Style{})
	long.u(4)
	long.str(strings.Repeat("x", 60000)) // four copies of a very long "character"
	if _, err := Apply(New(1, 1), pack(long.b)); !errors.Is(err, ErrMalformed) {
		t.Errorf("a cell of 60000 bytes: %v", err)
	}
}

func TestPredictorSurvivesShrinking(t *testing.T) {
	p := &Predictor{}
	s := New(80, 24)
	s.X, s.Y = 70, 23
	p.Input(s, []byte("a"), 0)
	small := New(20, 5)
	p.Judge(small, 0)
	p.Overlay(small, time.Hour)
	p.Input(small, []byte("b\x7f\x1b[C"), 1)
	p.Judge(small, 9)
	p.Overlay(small, time.Hour)
}

// roundTrip checks that what a program printed reaches a viewer.
func roundTrip(t *testing.T, name string, h *Host) {
	t.Helper()
	st := h.Snapshot(nil)
	got, err := Apply(New(1, 1), Diff(New(1, 1), st))
	if err != nil || !got.Equal(st) {
		t.Fatalf("%s: screen did not survive: %v", name, err)
	}
	for from := int64(0); ; {
		start, lines, total := h.History(from, 400)
		if len(lines) == 0 {
			return
		}
		n := Batch(lines)
		b := PackLines(lines[:n])
		if len(b) > 1<<19 {
			t.Fatalf("%s: a history frame of %d bytes", name, len(b))
		}
		if rows, err := UnpackLines(b); err != nil || len(rows) != n {
			t.Fatalf("%s: history did not survive: %v", name, err)
		}
		if from = start + int64(n); from >= total {
			return
		}
	}
}

// A program can print anything. None of it may produce a frame that the
// viewer's strict decoder refuses, because the terminal would then be stuck.
func TestAnyOutputSurvives(t *testing.T) {
	osc := func(u string) string { return "\x1b]8;;" + u + "\x1b\\link\x1b]8;;\x1b\\" }
	r := rand.New(rand.NewPCG(1, 2))
	var links, noise strings.Builder
	for range 500 {
		links.WriteString("\x1b]8;;http://x/")
		for range 4000 {
			links.WriteByte(byte('a' + r.IntN(26)))
		}
		links.WriteString("\x1b\\l\x1b]8;;\x1b\\\r\n")
		for range 80 {
			fmt.Fprintf(&noise, "\x1b[38;2;%d;%d;%d;48;2;%d;%d;%dmX", r.IntN(256), r.IntN(256), r.IntN(256), r.IntN(256), r.IntN(256), r.IntN(256))
		}
		noise.WriteString("\r\n")
	}
	for name, out := range map[string]string{
		"link C1":      osc("http://x/\u009b31m"),
		"link UTF-8":   osc("http://x/\xff\xfe"),
		"link DEL":     osc("http://x/\x7f"),
		"link newline": osc("http://x/\na"),
		"link 70k":     osc("http://x/" + strings.Repeat("a", 70000)),
		"accents":      "a" + strings.Repeat("\u0301", 35000),
		"more accents": strings.Repeat("a"+strings.Repeat("\u0301", 5000), 1000),
		"C1":           "\x9b31m\x85\x90 a\u0085b\u009bc \xff\xfe\xc3(",
		"family":       "👩🏽‍❤️‍💋‍👨🏿 👨‍👩‍👧‍👦 🏴󠁧󠁢󠁥󠁮󠁧󠁿",
		"title":        "\x1b]2;" + strings.Repeat("é", 3000) + "\x07",
		"long links":   links.String(),
		"noise":        noise.String(),
	} {
		h := NewHost(80, 24, io.Discard)
		h.Write([]byte(out))
		roundTrip(t, name, h)
		if name == "family" && !strings.HasPrefix(h.Snapshot(nil).Rows[0].Text(), "👩🏽‍❤️‍💋‍👨🏿") {
			t.Errorf("an ordinary emoji was cut: %q", h.Snapshot(nil).Rows[0].Text())
		}
		h.Close()
	}
}

// wild prints a random mix of text and control sequences, many of them absurd.
func wild(r *rand.Rand) string {
	var b strings.Builder
	num := func() int {
		return []int{0, 1, 2, 3, 5, 24, 80, 81, 255, 1000, 65535, 65536, 1 << 30, 2147483647, 999999999999}[r.IntN(15)]
	}
	for range 1 + r.IntN(40) {
		switch r.IntN(14) {
		case 0, 1, 2, 3:
			b.WriteString("\x1b[")
			if r.IntN(3) == 0 {
				b.WriteByte("?><=!"[r.IntN(5)])
			}
			for i := range r.IntN(6) {
				if i > 0 {
					b.WriteByte(";:"[r.IntN(2)])
				}
				fmt.Fprint(&b, num())
			}
			if r.IntN(5) == 0 {
				b.WriteByte(" $'\"*"[r.IntN(5)])
			}
			b.WriteByte(byte(0x40 + r.IntN(0x3f)))
		case 4:
			fmt.Fprintf(&b, "\x1b]%d;%s\x07", []int{0, 2, 4, 7, 8, 9, 10, 11, 12, 52, 99, 104, 133, 777, 1337, 7422}[r.IntN(16)], []string{"", ";", "?", "a;b;c", "c;?", "c;aGVsbG8=", "1;?", "0;rgb:ff/ff/ff", "File=inline=1:aGVsbG8=", ";http://x"}[r.IntN(10)])
		case 5:
			keys := []string{"a=T", "a=t", "a=p", "a=d", "a=q", "a=f", "a=c", "a=a"}
			fmt.Fprintf(&b, "\x1b_G%s,f=%d,s=%d,v=%d,i=%d,p=%d,c=%d,r=%d,x=%d,y=%d,w=%d,h=%d,z=%d,m=%d,d=%c,t=%c;%s\x1b\\", keys[r.IntN(8)], []int{24, 32, 100}[r.IntN(3)], r.IntN(5), r.IntN(5), r.IntN(4), r.IntN(4), num(), num(), num(), num(), num(), num(), num(), r.IntN(2), "aAiIcCpPxXyYzZ"[r.IntN(14)], "dfts"[r.IntN(4)],
				base64.StdEncoding.EncodeToString(make([]byte, r.IntN(70))))
		case 6:
			fmt.Fprintf(&b, "\x1bP%d;%d;%dq\"1;1;%d;%d#0;2;0;0;0~~!%d~-~\x1b\\", num(), num(), num(), num()%5000, num()%5000, num()%70000)
		case 7:
			fmt.Fprintf(&b, "\x1b%c", 0x20+r.IntN(0x5f))
		case 8:
			for range r.IntN(20) {
				b.WriteByte(byte(r.IntN(256)))
			}
		case 9:
			b.WriteString(strings.Repeat("\n", r.IntN(30)))
		case 10:
			b.WriteString([]string{"漢字", "👩‍👩‍👧", "e\u0301", "\u200d\u200d", "🇫🇷🇫", "\ufe0f", "ก็็็็"}[r.IntN(7)])
		case 11:
			fmt.Fprintf(&b, "\x1b[?%d%c", []int{3, 5, 6, 7, 25, 47, 69, 1047, 1048, 1049, 2026, 2027, 2048}[r.IntN(13)], "hl"[r.IntN(2)])
		default:
			b.WriteString("some text here ")
		}
	}
	return b.String()
}

const wildFor = 3 * time.Second

func TestWildOutputSurvives(t *testing.T) {
	n := 0
	for seed, stop := uint64(0), time.Now().Add(wildFor); time.Now().Before(stop); seed++ {
		r := rand.New(rand.NewPCG(seed, 9))
		h := NewHost(2+r.IntN(100), 1+r.IntN(40), io.Discard)
		for range 30 {
			h.Write([]byte(wild(r)))
			if r.IntN(6) == 0 {
				h.Resize(2+r.IntN(100), 1+r.IntN(40), 8, 16)
			}
			n++
			st := h.Snapshot(nil)
			if got, err := Apply(New(1, 1), Diff(New(1, 1), st)); err != nil || !got.Equal(st) {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		h.Close()
	}
	t.Logf("%d screens", n)
}
