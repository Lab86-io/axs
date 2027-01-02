package wire

import (
	"bytes"
	"strings"
	"testing"
)

// What Lines leaves out must be exactly what Omitted says, for every kind of text.
func TestLines(t *testing.T) {
	for _, text := range []string{"", "\n", "\n\n\n", "a", "a\n", "a\nb", "a\nb\nc\n", "é\n漢字\n\nx", "\xff\n\xfe\x80\n\x80\x80\n", "a\n\x80X\n", "a\n\x80\x80\x80X", strings.Repeat("line\n", 50)} {
		all := []byte(text)
		count := bytes.Count(all, []byte("\n"))
		if len(all) > 0 && all[len(all)-1] != '\n' {
			count++
		}
		for head := range 5 {
			for tail := range 5 {
				if head+tail == 0 {
					continue
				}
				for _, limit := range []int{len(all), 7} { // a host that sends all of it, and one that does not
					h, z := min(limit, len(all)), 0
					if h < len(all) {
						h, z = min(limit, len(all)/2), min(limit, len(all)/2)
					}
					o := MakeOutput(int64(len(all)), all[:h], all[len(all)-z:])
					o = o.Lines(head, tail)
					a, b := o.parts()
					if o.Omitted == nil {
						if !bytes.Equal(a, all) || len(b) > 0 {
							t.Fatalf("%q %d %d: %q %q", text, head, tail, a, b)
						}
						continue
					}
					if !bytes.Equal(a, all[:o.Omitted[0]]) || !bytes.Equal(b, all[o.Omitted[1]:]) {
						t.Fatalf("%q %d %d: %q %q, left out %v", text, head, tail, a, b, *o.Omitted)
					}
					if bytes.Count(a, []byte("\n")) > head || bytes.Count(b, []byte("\n")) > tail {
						t.Fatalf("%q %d %d: too much: %q %q", text, head, tail, a, b)
					}
					lines := bytes.SplitAfter(all, []byte("\n"))[:count]
					if limit == len(all) && (!bytes.Equal(a, bytes.Join(lines[:head], nil)) || !bytes.Equal(b, bytes.Join(lines[count-tail:], nil))) {
						t.Fatalf("%q %d %d: not these lines: %q %q", text, head, tail, a, b)
					}
					if limit == len(all) && head+tail >= count {
						t.Fatalf("%q %d %d: left out %v for no reason", text, head, tail, *o.Omitted)
					}
				}
			}
		}
	}
	if (*Output)(nil).Lines(1, 1) != nil {
		t.Error("nothing became something")
	}
}
