package wire

import (
	"bytes"
	"io"
	"testing"
)

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"plain\n":                                  "plain\n",
		"a\r\nb\r\n":                               "a\nb\n",
		"\x1b[32mok\x1b[0m done\n":                 "ok done\n",
		"10%\r20%\r\x1b[K100%\nnext\n":             "100%\nnext\n",
		"spin |\bx\x1b]0;title\x07!\n":             "spin x!\n",
		"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\": "link",
		"é\bx\x1b(B\n":                             "x\n",
		"cut \x1b[3":                               "cut ",
		"done\r":                                   "done",
	} {
		if got := string(Clean([]byte(in))); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestAllowsAddr(t *testing.T) {
	c := Caps{Net: []string{"localhost:3000", "*:443", "db:*", "[::1]:80"}}
	for a, want := range map[string]bool{"localhost:3000": true, "localhost:3001": false, "x:443": true, "db:1": true, "[::1]:80": true, "127.0.0.1:3000": false, "junk": false} {
		if c.AllowsAddr(a) != want {
			t.Errorf("%s: want %v", a, want)
		}
	}
}

// trickle gives a frame's start, and waits with the rest.
type trickle struct {
	b    []byte
	most int // the largest buffer that it was asked to fill
}

func (r *trickle) Read(p []byte) (int, error) {
	r.most = max(r.most, len(p))
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

func TestReadFrame(t *testing.T) {
	for _, n := range []int{0, 1, 4095, 4096, 4097, 70000} {
		want := make([]byte, n)
		for i := range want {
			want[i] = byte(i * 7)
		}
		b := append([]byte{FRequest, 0, byte(n >> 16), byte(n >> 8), byte(n)}, want...)
		typ, got, err := ReadFrame(bytes.NewReader(append(b, 9, 9)), MaxFrame)
		if err != nil || typ != FRequest || !bytes.Equal(got, want) {
			t.Errorf("%d: %v, %d bytes", n, err, len(got))
		}
		if _, _, err := ReadFrame(bytes.NewReader(b[:len(b)-1]), MaxFrame); n > 0 && err != io.ErrUnexpectedEOF {
			t.Errorf("%d, cut: %v", n, err)
		}
	}
	// A large frame gets no room before it arrives.
	r := &trickle{b: []byte{FRequest, 0, 1, 0, 0, 1, 2, 3}}
	if _, _, err := ReadFrame(r, MaxFrame); err != io.ErrUnexpectedEOF || r.most > 4096 {
		t.Error(err, r.most)
	}
	if _, _, err := ReadFrame(bytes.NewReader([]byte{FRequest, 0, 0, 1, 1}), 256); err == nil {
		t.Error("read a frame over the limit")
	}
}
