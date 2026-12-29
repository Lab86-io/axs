package wire

import "bytes"

// Clean removes what only a terminal needs: escape sequences, control bytes,
// and text a carriage return overwrote. A progress bar redrawn 500 times
// becomes its last state.
func Clean(b []byte) []byte {
	if bytes.IndexByte(b, 0x1b) < 0 && bytes.IndexByte(b, '\r') < 0 && bytes.IndexByte(b, 8) < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	line := 0 // where the current line starts in out
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == 0x1b:
			i = skipEscape(b, i)
		case c == '\r':
			// Only a real overwrite discards the line. \r\n keeps it.
			j := i + 1
			for j < len(b) && (b[j] == '\r' || b[j] == 0x1b) {
				if b[j] == 0x1b {
					j = skipEscape(b, j)
				}
				j++
			}
			if j < len(b) && b[j] != '\n' {
				out = out[:line]
			}
		case c == 8:
			if len(out) > line {
				n := 1
				for n < len(out)-line && out[len(out)-n]&0xc0 == 0x80 {
					n++
				}
				out = out[:len(out)-n]
			}
		case c == '\n':
			out = append(out, c)
			line = len(out)
		case c >= 0x20 && c != 0x7f || c == '\t':
			out = append(out, c)
		}
	}
	return out
}

// skipEscape returns the index of the last byte of the sequence at i.
func skipEscape(b []byte, i int) int {
	if i+1 >= len(b) {
		return i
	}
	i++
	switch b[i] {
	case '[': // CSI: ends at 0x40-0x7e
		for i++; i < len(b); i++ {
			if b[i] >= 0x40 && b[i] <= 0x7e {
				return i
			}
		}
	case ']', 'P', 'X', '^', '_': // strings: end at BEL or ESC \
		for i++; i < len(b); i++ {
			if b[i] == 7 {
				return i
			}
			if b[i] == 0x1b {
				if i+1 < len(b) && b[i+1] == '\\' {
					return i + 1
				}
				return i - 1
			}
		}
	default:
		for ; i < len(b) && b[i] >= 0x20 && b[i] < 0x30; i++ {
		}
		return min(i, len(b)-1)
	}
	return len(b) - 1
}
