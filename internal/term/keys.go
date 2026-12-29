package term

import "bytes"

const (
	pasteOn  = "\x1b[200~"
	pasteOff = "\x1b[201~"
	maxDrop  = 4096
)

type keyKind int

const (
	keyText keyKind = iota
	keyDetach
	keyHelp
	keyOpen
	keyPaste // Ctrl+V, which is where agents look for a pasted image
	keyDrop  // a paste that might be a dragged file
)

type action struct {
	kind keyKind
	b    []byte
}

// filter picks our few shortcuts out of the keystrokes. As in ssh, ~ is only
// special right after Enter.
type filter struct {
	start bool // at the start of a line
	tilde bool // a ~ is waiting for its second key
	paste []byte
	in    bool // inside a bracketed paste
	long  bool // and it is too long to be a path, so its text goes straight through
}

// partial is how many bytes at the end of b begin the marker m.
func partial(b []byte, m string) int {
	for n := min(len(b), len(m)-1); n > 0; n-- {
		if bytes.HasSuffix(b, []byte(m[:n])) {
			return n
		}
	}
	return 0
}

func (f *filter) held() bool { return f.tilde }

// release gives up waiting for the second key.
func (f *filter) release() []byte {
	if f.tilde {
		f.tilde = false
		return []byte("~")
	}
	return nil
}

func (f *filter) feed(b []byte, drops bool) (out []action) {
	text := func(p []byte) {
		if len(p) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].kind == keyText {
			out[n-1].b = append(out[n-1].b, p...)
			return
		}
		out = append(out, action{keyText, append([]byte(nil), p...)})
	}
	for len(b) > 0 {
		if f.in {
			f.paste = append(f.paste, b...)
			b = nil
			i := bytes.Index(f.paste, []byte(pasteOff))
			if i < 0 {
				if len(f.paste) > maxDrop && !f.long {
					text([]byte(pasteOn))
					f.long = true
				}
				if f.long { // all but what may be the start of the end marker
					n := len(f.paste) - partial(f.paste, pasteOff)
					text(f.paste[:n])
					f.paste = append([]byte(nil), f.paste[n:]...)
				}
				continue
			}
			body := f.paste[:i]
			b = append([]byte(nil), f.paste[i+len(pasteOff):]...)
			if !f.long && drops && i <= maxDrop && looksLikeFile(string(body)) {
				out = append(out, action{keyDrop, append([]byte(nil), body...)})
			} else {
				if !f.long {
					text([]byte(pasteOn))
				}
				text(body)
				text([]byte(pasteOff))
			}
			f.in, f.long, f.paste, f.start = false, false, nil, false
			continue
		}
		if f.tilde {
			f.tilde = false
			switch b[0] {
			case '.', 'd':
				out = append(out, action{kind: keyDetach})
				return out
			case '?', 'o':
				out = append(out, action{kind: map[byte]keyKind{'?': keyHelp, 'o': keyOpen}[b[0]]})
				b = b[1:]
				f.start = true
				continue
			case '~':
				b = b[1:]
			}
			text([]byte("~"))
			f.start = false
			continue
		}
		switch {
		case b[0] == '~' && f.start:
			f.tilde, f.start = true, false
			b = b[1:]
		case bytes.HasPrefix(b, []byte(pasteOn)):
			f.in = true
			b = b[len(pasteOn):]
			if len(b) == 0 {
				f.paste = []byte{}
			}
		case b[0] == 0x16 && len(b) == 1:
			out = append(out, action{keyPaste, []byte{0x16}})
			b, f.start = nil, false
		default:
			// Copy up to the next byte that could matter.
			n := 1
			for n < len(b) && b[n] != 0x1b && !(b[n] == '~' && b[n-1] == '\r') {
				n++
			}
			f.start = b[n-1] == '\r'
			text(b[:n])
			b = b[n:]
		}
	}
	return out
}
