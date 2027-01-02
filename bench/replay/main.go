// Replay turns recordings from "bench.py record" into screens for the website.
// Of several, it picks the one where ssh took its median time to recover.
package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/Lab86-io/access/internal/screen"
)

type recording struct {
	Cols   int                  `json:"cols"`
	Rows   int                  `json:"rows"`
	Lost   [2]float64           `json:"lost"`
	Keys   [][2]any             `json:"keys"`
	Pings  [][2]float64         `json:"pings"`
	Back   map[string]float64   `json:"back"`
	Output map[string][][2]any  `json:"output"`
	Frames map[string][]frame   `json:"frames"`
	All    map[string][]float64 `json:"all"` // recovery times of every recording
}

// frame holds the rows that changed at a time, as runs of text and style.
type frame struct {
	T      float64       `json:"t"`
	Rows   map[int][]run `json:"rows"`
	Cursor [2]int        `json:"cursor"`
}

type run struct {
	Text  string `json:"s"`
	Fg    uint32 `json:"f,omitempty"`
	Bg    uint32 `json:"b,omitempty"`
	Attrs uint16 `json:"a,omitempty"`
}

func runs(r *screen.Row) (out []run) {
	for _, c := range r.Cells {
		s := run{c.S, uint32(c.St.Fg), uint32(c.St.Bg), c.St.Attrs}
		if n := len(out) - 1; n >= 0 && out[n].Fg == s.Fg && out[n].Bg == s.Bg && out[n].Attrs == s.Attrs {
			out[n].Text += c.S
		} else {
			out = append(out, s)
		}
	}
	return out
}

func main() {
	var all []recording
	for _, f := range os.Args[1:] {
		var r recording
		b, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, f, err)
			os.Exit(1)
		}
		all = append(all, r)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Back["ssh"] < all[j].Back["ssh"] })
	r := all[len(all)/2]
	r.All, r.Frames = map[string][]float64{}, map[string][]frame{}
	for _, x := range all {
		for k, v := range x.Back {
			r.All[k] = append(r.All[k], v)
		}
	}
	for tool, out := range r.Output {
		h := screen.NewHost(r.Cols, r.Rows, io.Discard)
		was := screen.New(r.Cols, r.Rows)
		for i, o := range out {
			b, _ := hex.DecodeString(o[1].(string))
			h.Write(b)
			t := o[0].(float64)
			if i+1 < len(out) && out[i+1][0].(float64)-t < 0.016 {
				continue // one frame of a display
			}
			s := h.Snapshot(was)
			f := frame{T: t, Rows: map[int][]run{}, Cursor: [2]int{s.X, s.Y}}
			for y := range s.Rows {
				if a, _ := json.Marshal(runs(s.Rows[y])); len(r.Frames[tool]) == 0 || string(a) != mustJSON(runs(was.Rows[y])) {
					f.Rows[y] = runs(s.Rows[y])
				}
			}
			if len(f.Rows) > 0 || s.X != was.X || s.Y != was.Y {
				r.Frames[tool] = append(r.Frames[tool], f)
			}
			was = s
		}
		h.Close()
	}
	r.Output = nil
	fmt.Fprintf(os.Stderr, "recovery times: ssh %.2f, access %.2f\n", r.All["ssh"], r.All["access"])
	json.NewEncoder(os.Stdout).Encode(r)
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
