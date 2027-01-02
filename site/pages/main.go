// Pages turns the repository's Markdown files into pages of the website.
//
//	go -C site/pages run . OUTPUT_FOLDER
package main

import (
	"bytes"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
)

var files = []struct{ from, to, title string }{
	{"README.md", "readme.html", "Access manual"},
	{"INSTALL.md", "install.html", "Install Access"},
	{"rust/README.md", "rust.html", "Access Rust client"},
	{"cmd/access/skill.md", "agents.html", "Access agent guide"},
	{"SPEC.md", "spec.html", "Access/0 specification"},
	{"SECURITY.md", "security.html", "Access security"},
	{"CONTRIBUTING.md", "contributing.html", "Contributing to Access"},
	{"conformance/README.md", "conformance/README.html", "Access test vectors"},
}

func main() {
	md := goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithParserOptions(parser.WithAutoHeadingID()))
	for _, f := range files {
		src, err := os.ReadFile(filepath.Join("../..", f.from))
		check(err)
		up := strings.Repeat("../", strings.Count(f.to, "/"))
		s := string(src)
		if f.from == "cmd/access/skill.md" {
			_, s, _ = strings.Cut(s, "\n---\n")
		}
		for _, l := range files {
			s = strings.ReplaceAll(s, "("+up+l.from+")", "("+up+l.to+")")
			s = strings.ReplaceAll(s, "("+up+l.from+"#", "("+up+l.to+"#")
		}
		s = strings.NewReplacer("(rust)", "(rust.html)", "(conformance)", "(conformance/README.html)", "(site/", "(").Replace(s)
		var b bytes.Buffer
		check(md.Convert([]byte(s), &b))
		body := strings.NewReplacer("<table>", `<div class="wide" tabindex="0"><table>`, "</table>", "</table></div>").Replace(b.String())
		out := filepath.Join(os.Args[1], f.to)
		check(os.MkdirAll(filepath.Dir(out), 0o755))
		check(os.WriteFile(out, fmt.Appendf(nil, `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s</title>
<link rel="icon" href="%[2]sicon.svg">
<link rel="stylesheet" href="%[2]sstyle.css">
<body class="doc">
<header class="bar">
  <a class="mark" href="%[2]sindex.html">Access</a>
  <nav><a href="%[2]sspec.html">Specification</a> <a href="%[2]sreadme.html">Manual</a> <a href="%[2]ssecurity.html">Security</a></nav>
</header>
<main>
%[3]s</main>
</html>
`, html.EscapeString(f.title), up, body), 0o644))
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
