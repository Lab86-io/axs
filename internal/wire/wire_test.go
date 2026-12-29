package wire

import "testing"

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
