package screen

import "strings"

// Keys an agent can name in job.input.
var keyBytes = map[string]string{
	"enter": "\r", "tab": "\t", "esc": "\x1b", "escape": "\x1b", "space": " ", "backspace": "\x7f",
	"up": "\x1b[A", "down": "\x1b[B", "right": "\x1b[C", "left": "\x1b[D", "home": "\x1b[H", "end": "\x1b[F",
	"insert": "\x1b[2~", "delete": "\x1b[3~", "pageup": "\x1b[5~", "pagedown": "\x1b[6~", "shift-tab": "\x1b[Z",
	"f1": "\x1bOP", "f2": "\x1bOQ", "f3": "\x1bOR", "f4": "\x1bOS", "f5": "\x1b[15~", "f6": "\x1b[17~",
	"f7": "\x1b[18~", "f8": "\x1b[19~", "f9": "\x1b[20~", "f10": "\x1b[21~", "f11": "\x1b[23~", "f12": "\x1b[24~",
}

func KeySeq(k string, app bool) (string, bool) {
	k = strings.ToLower(k)
	if s, ok := keyBytes[k]; ok {
		if app && len(s) == 3 && s[1] == '[' && strings.ContainsRune("ABCDHF", rune(s[2])) {
			s = "\x1bO" + s[2:]
		}
		return s, true
	}
	if r, ok := strings.CutPrefix(k, "ctrl-"); ok && len(r) == 1 {
		if c := r[0]; c >= 'a' && c <= 'z' || c >= '[' && c <= '_' {
			return string(rune(c & 0x1f)), true
		}
	}
	if r, ok := strings.CutPrefix(k, "alt-"); ok && len(r) == 1 {
		return "\x1b" + r, true
	}
	return "", false
}
