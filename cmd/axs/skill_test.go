package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withHome gives a machine a home folder where some agents are used.
func withHome(m machineAt, has ...string) (machineAt, string) {
	m.t.Helper()
	dir := m.t.TempDir()
	for _, h := range has {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(h)), 0o755); err != nil {
			m.t.Fatal(err)
		}
	}
	m.env = append(m.env, "HOME="+dir, "USERPROFILE="+dir, "CLAUDE_CONFIG_DIR=")
	return m, dir
}

// guidesIn lists the guides in a home folder.
func guidesIn(t *testing.T, dir string) string {
	t.Helper()
	var all []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			r, _ := filepath.Rel(dir, p)
			all = append(all, filepath.ToSlash(r))
		}
		return nil
	})
	return strings.Join(all, " ")
}

func TestGuideReachesEveryAgent(t *testing.T) {
	t.Parallel()
	const claude, shared, cursor = ".claude/skills/axs/SKILL.md", ".agents/skills/axs/SKILL.md", ".cursor/skills/axs/SKILL.md"
	for has, want := range map[string]string{
		".claude":                        claude,
		".codex":                         shared,
		".codex .gemini":                 shared,
		".config/opencode":               shared,
		".cursor":                        cursor,
		".claude .cursor":                claude,
		".claude .config/opencode":       claude,
		".claude .codex .cursor .gemini": shared + " " + claude,
	} {
		m, dir := withHome(newMachine(t), strings.Fields(has)...)
		m.must("skill", "--install")
		if got := guidesIn(t, dir); got != want {
			t.Errorf("%s: %s", has, got)
		}
	}
	m, dir := withHome(newMachine(t))
	if _, errs, code := m.axs("", "skill", "--install"); code == 0 || !strings.Contains(errs, "no coding agent") || guidesIn(t, dir) != "" {
		t.Errorf("without any: %d %s", code, errs)
	}
	if m.must("skill") != skill {
		t.Error("axs skill does not print the guide")
	}
}

func TestGuideOfSomeoneElseIsKept(t *testing.T) {
	t.Parallel()
	m, dir := withHome(newMachine(t), ".claude")
	f := filepath.Join(dir, ".claude", "skills", "axs", "SKILL.md")
	read := func() string { b, _ := os.ReadFile(f); return string(b) }
	m.must("skill", "--install")
	m.must("skill", "--install")
	if err := os.WriteFile(f, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errs, code := m.axs("", "skill", "--install"); code == 0 || !strings.Contains(errs, "--force") || read() != "mine" {
		t.Errorf("exit %d, %s, now %.20q", code, errs, read())
	}
	m.must("skill", "--install", "--force")
	if read() != skill {
		t.Error("--force did not replace it")
	}
	// What an older axs wrote is replaced without asking.
	t2 := taught{Wrote: map[string]string{f: sum([]byte("older"))}}
	if err := saveFile(filepath.Join(m.home, "skill.json"), t2); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(f, []byte("older"), 0o644)
	m.must("skill", "--install")
	if read() != skill {
		t.Error("an old guide stayed")
	}
}
