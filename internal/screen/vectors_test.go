package screen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "write conformance/screen.json again")

// vector is one frame for other implementations to check themselves against.
type vector struct {
	Session int    `json:"session"`
	Seq     int    `json:"seq"`
	Base    int    `json:"base"`
	Change  string `json:"change"` // hex
	Cursor  [2]int `json:"cursor"`
	Title   string `json:"title"`
	Modes   uint32 `json:"modes"`
	Text    string `json:"text"`
	Cells   string `json:"cells"` // SHA-256, see conformance/README.md
}

type lineVector struct {
	Lines string   `json:"lines"` // hex
	Text  []string `json:"text"`
	Cells string   `json:"cells"`
}

type vectors struct {
	Frames  []vector     `json:"frames"`
	History []lineVector `json:"history"`
}

func digest(rows []*Row) string {
	h := sha256.New()
	for _, r := range rows {
		for _, c := range r.Cells {
			fmt.Fprintf(h, "%d|%s|%d|%d|%d|%d|%s\n", c.W, c.S, c.St.Fg, c.St.Bg, c.St.Ul, c.St.Attrs, c.St.Link)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func text(rows []*Row) (out []string) {
	for _, r := range rows {
		out = append(out, r.Text())
	}
	return out
}

func makeVectors(t *testing.T) (v vectors) {
	for session := range 4 {
		r := rand.New(rand.NewPCG(uint64(session), 7))
		w, h := 24+session*12, 5+session*3
		hs := host(t, w, h)
		states := []*State{New(1, 1)}
		for seq := 1; seq <= 24; seq++ {
			hs.Write([]byte(noise(r, w, h)))
			switch seq {
			case 3:
				hs.Write([]byte(fmt.Sprintf("\x1b]2;session %d\x07", session)))
			case 14:
				w, h = w+7, h+2
				hs.Resize(w, h, 0, 0)
			}
			base := seq - 1 - min(r.IntN(3), seq-1) // sometimes an older frame
			st := hs.Snapshot(nil)
			states = append(states, st)
			v.Frames = append(v.Frames, vector{session, seq, base, hex.EncodeToString(Diff(states[base], st)),
				[2]int{st.X, st.Y}, st.Title, st.Modes, strings.Join(text(st.Rows), "\n"), digest(st.Rows)})
		}
		_, lines, _ := hs.History(0, 200)
		rows, err := UnpackLines(PackLines(lines))
		if err != nil {
			t.Fatal(err)
		}
		v.History = append(v.History, lineVector{hex.EncodeToString(PackLines(lines)), text(rows), digest(rows)})
	}
	return v
}

func TestVectors(t *testing.T) {
	const file = "../../conformance/screen.json"
	if *update {
		b, _ := json.MarshalIndent(makeVectors(t), "", " ")
		if err := os.WriteFile(file, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	states := map[[2]int]*State{}
	for _, f := range v.Frames {
		states[[2]int{f.Session, 0}] = New(1, 1)
		d, _ := hex.DecodeString(f.Change)
		s, err := Apply(states[[2]int{f.Session, f.Base}], d)
		if err != nil {
			t.Fatalf("session %d frame %d: %v", f.Session, f.Seq, err)
		}
		if digest(s.Rows) != f.Cells || s.Title != f.Title || s.Modes != f.Modes || [2]int{s.X, s.Y} != f.Cursor {
			t.Fatalf("session %d frame %d decodes to something else", f.Session, f.Seq)
		}
		states[[2]int{f.Session, f.Seq}] = s
	}
	for i, l := range v.History {
		d, _ := hex.DecodeString(l.Lines)
		if rows, err := UnpackLines(d); err != nil || digest(rows) != l.Cells {
			t.Fatalf("history %d: %v", i, err)
		}
	}
}
