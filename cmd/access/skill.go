package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	xterm "golang.org/x/term"
)

//go:embed skill.md
var skill string

// reader is a coding agent that looks for skills in folders. Each of them reads
// the one it has, and several share one.
type reader struct {
	name, has string   // has is a folder that shows that it is used here
	reads     []string // the first is the one to use if none of them has the guide
}

func readers() []reader {
	dir, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	in := func(p ...string) string { return filepath.Join(append([]string{dir}, p...)...) }
	set := func(name, usual string) string {
		if d := os.Getenv(name); d != "" {
			return d
		}
		return usual
	}
	claude := set("CLAUDE_CONFIG_DIR", in(".claude"))
	opencode := set("OPENCODE_CONFIG_DIR", filepath.Join(set("XDG_CONFIG_HOME", in(".config")), "opencode"))
	shared, claudes := in(".agents", "skills"), filepath.Join(claude, "skills")
	return []reader{
		{"Claude Code", claude, []string{claudes}},
		{"Codex", set("CODEX_HOME", in(".codex")), []string{shared}},
		{"Gemini CLI", in(".gemini"), []string{shared}},
		{"OpenCode", opencode, []string{shared, in(".claude", "skills")}},
		{"Cursor", in(".cursor"), []string{in(".cursor", "skills"), in(".claude", "skills")}},
	}
}

// guide is one file to write, and who reads it.
type guide struct {
	path  string
	names []string
}

// guides returns the fewest files that reach every agent on this machine, and
// every other one that is there already, so that no agent reads an old copy.
func guides() (out []guide) {
	add := func(path, name string) {
		at := slices.IndexFunc(out, func(g guide) bool { return g.path == path })
		if at < 0 {
			out = append(out, guide{path: path})
			at = len(out) - 1
		}
		out[at].names = append(out[at].names, name)
	}
	for _, r := range readers() {
		if st, err := os.Stat(r.has); err != nil || !st.IsDir() {
			continue
		}
		use, found := "", false
		for _, d := range r.reads {
			path := filepath.Join(d, "access", "SKILL.md")
			if _, err := os.Stat(path); err == nil {
				add(path, r.name)
				found = true
			}
			// Those that share a folder come after the one it belongs to.
			if use == "" && slices.ContainsFunc(out, func(g guide) bool { return g.path == path }) {
				use = path
			}
		}
		if use == "" {
			use = filepath.Join(r.reads[0], "access", "SKILL.md")
		}
		if !found {
			add(use, r.name)
		}
	}
	return out
}

// taught is what access remembers about the guide on this machine.
type taught struct {
	Wrote    map[string]string `json:"wrote,omitempty"` // file to SHA-256, to tell our text from someone's own
	Declined bool              `json:"declined,omitempty"`
}

func taughtPath() string { return filepath.Join(home(), "skill.json") }

func loadTaught() (t taught) {
	if b, err := readFile(taughtPath()); err == nil {
		json.Unmarshal(b, &t)
	}
	if t.Wrote == nil {
		t.Wrote = map[string]string{}
	}
	return t
}

func changeTaught(change func(*taught)) error {
	return inTurn(taughtPath(), func() error {
		t := loadTaught()
		change(&t)
		return saveFile(taughtPath(), t)
	})
}

const (
	absent = iota
	current
	outdated
	edited // by someone else, so it is not ours to replace
)

func (t taught) state(path string) int {
	b, err := readFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return absent
	case err == nil && string(b) == skill:
		return current
	case err == nil && t.Wrote[path] == sum(b):
		return outdated
	}
	return edited
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// write puts the guide in its places. It leaves edited ones alone without force.
func (t taught) write(gs []guide, force bool) error {
	var failed error
	wrote := map[string]string{}
	for _, g := range gs {
		switch t.state(g.path) {
		case current:
			fmt.Fprintf(os.Stderr, "%s already has it: %s\n", inWords(g.names), g.path)
		case edited:
			if !force {
				failed = errors.Join(failed, fmt.Errorf("%s is not as access wrote it; to replace it, add --force", g.path))
				continue
			}
			fallthrough
		default:
			if err := writeGuide(g.path); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			fmt.Fprintf(os.Stderr, "%s can use access from its next start: %s\n", inWords(g.names), g.path)
		}
		wrote[g.path] = sum([]byte(skill))
	}
	return errors.Join(failed, changeTaught(func(t *taught) { maps.Copy(t.Wrote, wrote) }))
}

func writeGuide(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return replaceFile(path, []byte(skill), 0o644)
}

func cmdSkill(fs *flag.FlagSet, in []string) {
	install := fs.Bool("install", false, "")
	force := fs.Bool("force", false, "")
	a := parse(fs, in)
	if len(a.pos)+len(a.rest) > 0 || *force && !*install {
		die(errors.New("usage: access skill [--install [--force]]"))
	}
	if !*install {
		fmt.Print(skill)
		return
	}
	gs := guides()
	if len(gs) == 0 {
		die(errors.New("found no coding agent that access knows on this machine; access skill prints the guide, for you to put where yours reads it"))
	}
	err := loadTaught().write(gs, *force)
	if err = errors.Join(err, changeTaught(func(t *taught) { t.Declined = false })); err != nil {
		die(err)
	}
}

// offerGuide comes at the end of access up: who sets machines up often has an agent
// that should know how to use them. It asks once, and only a person.
func offerGuide() {
	t := loadTaught()
	var missing, old []guide
	var names []string
	for _, g := range guides() {
		switch t.state(g.path) {
		case absent:
			missing, names = append(missing, g), append(names, g.names...)
		case outdated:
			old = append(old, g)
		}
	}
	if len(old) > 0 { // they agreed to this one before
		if err := t.write(old, false); err != nil {
			fmt.Fprintln(os.Stderr, "access:", err)
		}
	}
	if len(missing) == 0 || t.Declined {
		return
	}
	const later = "access skill --install"
	if !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stderr.Fd())) {
		fmt.Fprintf(os.Stderr, "\nTo show %s on this machine how to use access: %s\n", inWords(names), later)
		return
	}
	fmt.Fprintln(os.Stderr)
	if !agreed(fmt.Sprintf("Show %s on this machine how to use access? This adds a short guide to their skills.", inWords(names))) {
		changeTaught(func(t *taught) { t.Declined = true })
		fmt.Fprintf(os.Stderr, "You can do it later with: %s\n", later)
		return
	}
	if err := t.write(missing, false); err != nil {
		fmt.Fprintln(os.Stderr, "access:", err)
	}
}

// inWords joins names as in a sentence.
func inWords(names []string) string {
	if n := len(names); n > 1 {
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return strings.Join(names, "")
}
