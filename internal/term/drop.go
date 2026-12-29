package term

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Files worth sending when dragged in: things people show to an agent.
var dropTypes = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".heic": true,
	".bmp": true, ".tiff": true, ".svg": true, ".pdf": true}

func looksLikeFile(s string) bool { return LocalFile(s) != "" }

// LocalFile returns the path of the local file that s names the way terminals
// write a dragged file: quoted, backslash-escaped, or as a file URL.
func LocalFile(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	try := []string{s}
	if n := len(s); n > 1 && (s[0] == '\'' || s[0] == '"') && s[n-1] == s[0] {
		try = append(try, s[1:n-1])
	}
	if u, err := url.Parse(s); err == nil && u.Scheme == "file" {
		try = append(try, filepath.FromSlash(u.Path))
	}
	if os.PathSeparator == '/' && strings.Contains(s, `\`) {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
			}
			b.WriteByte(s[i])
		}
		try = append(try, b.String())
	}
	for _, p := range try {
		if filepath.IsAbs(p) && dropTypes[strings.ToLower(filepath.Ext(p))] {
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}
