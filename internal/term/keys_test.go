package term

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func run(f *filter, drops bool, in ...string) (s string) {
	for _, x := range in {
		for _, a := range f.feed([]byte(x), drops) {
			s += [...]string{"T", "DETACH", "HELP", "OPEN", "PASTE", "DROP"}[a.kind]
			if a.kind == keyText || a.kind == keyDrop {
				s += fmt.Sprintf("(%s)", a.b)
			}
		}
	}
	return s
}

func TestKeys(t *testing.T) {
	img := filepath.Join(t.TempDir(), "my shot.png")
	os.WriteFile(img, []byte("x"), 0o600)
	esc := filepath.Dir(img) + `/my\ shot.png`
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"ls ~/x\r"}, "T(ls ~/x\r)"},
		{[]string{"~", "."}, "DETACH"},
		{[]string{"a\r~."}, "T(a\r)DETACH"},
		{[]string{"a~."}, "T(a~.)"},
		{[]string{"~", "~", "x"}, "T(~)T(x)"},
		{[]string{"~", "/bin"}, "T(~/bin)"},
		{[]string{"~?"}, "HELP"},
		{[]string{"\x16"}, "PASTE"},
		{[]string{"\x1b[A"}, "T(\x1b[A)"},
		{[]string{pasteOn + "hello\r~." + pasteOff + "x"}, "T(" + pasteOn + "hello\r~." + pasteOff + "x)"},
		{[]string{pasteOn + "'" + img[:9], img[9:] + "'" + pasteOff}, "DROP('" + img + "')"},
		{[]string{pasteOn + "'" + img + "'" + pasteOff}, "DROP('" + img + "')"},
		{[]string{pasteOn + "/etc/hosts" + pasteOff}, "T(" + pasteOn + "/etc/hosts" + pasteOff + ")"},
	} {
		if got := run(&filter{start: true}, true, c.in...); got != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	// Terminals on Windows quote a dropped path. The others escape its spaces.
	if dropped := map[bool]string{true: `"` + img + `"`, false: esc}[runtime.GOOS == "windows"]; LocalFile(dropped) != img {
		t.Errorf("%s not recognized", dropped)
	}
}

// A long paste arrives in pieces. Nothing in it may act as a shortcut, and its
// end must be found even when it is split between two pieces.
func TestLongPaste(t *testing.T) {
	body := strings.Repeat("line of text\r~.\r~d\r", 2000)
	whole := pasteOn + body + pasteOff
	for _, size := range []int{1000, 4097, 5000, 32768, len(whole) - 3} {
		f := filter{start: true}
		var got []byte
		for in := []byte(whole); len(in) > 0; {
			n := min(size, len(in))
			for _, a := range f.feed(in[:n], true) {
				if a.kind != keyText {
					t.Fatalf("pieces of %d: action %v inside a paste", size, a.kind)
				}
				got = append(got, a.b...)
			}
			in = in[n:]
		}
		if string(got) != whole || f.in {
			t.Errorf("pieces of %d: %d bytes became %d", size, len(whole), len(got))
		}
	}
	f := filter{start: true}
	f.feed([]byte(whole), true)
	f.feed([]byte("\r"), true)
	if a := f.feed([]byte("~."), true); len(a) != 1 || a[0].kind != keyDetach {
		t.Errorf("shortcuts are dead after a paste: %+v", a)
	}
}
