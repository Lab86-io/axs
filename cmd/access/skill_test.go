package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
	m.env = append(m.env, "HOME="+dir, "USERPROFILE="+dir, "CLAUDE_CONFIG_DIR=", "CODEX_HOME=", "OPENCODE_CONFIG_DIR=", "XDG_CONFIG_HOME=")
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
	const claude, shared, cursor = ".claude/skills/access/SKILL.md", ".agents/skills/access/SKILL.md", ".cursor/skills/access/SKILL.md"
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
	// Their folders can be elsewhere.
	for v, want := range map[string]string{"CLAUDE_CONFIG_DIR": "elsewhere/skills/access/SKILL.md", "CODEX_HOME": shared, "OPENCODE_CONFIG_DIR": shared, "XDG_CONFIG_HOME": shared} {
		m, dir := withHome(newMachine(t), "elsewhere/opencode")
		m.env = append(m.env, v+"="+filepath.Join(dir, "elsewhere"))
		m.must("skill", "--install")
		if got := guidesIn(t, dir); got != want {
			t.Errorf("%s: %s", v, got)
		}
	}
	m, dir := withHome(newMachine(t))
	if _, errs, code := m.access("", "skill", "--install"); code == 0 || !strings.Contains(errs, "no coding agent") || guidesIn(t, dir) != "" {
		t.Errorf("without any: %d %s", code, errs)
	}
	if m.must("skill") != skill {
		t.Error("access skill does not print the guide")
	}
}

func TestGuideOfSomeoneElseIsKept(t *testing.T) {
	t.Parallel()
	m, dir := withHome(newMachine(t), ".claude")
	f := filepath.Join(dir, ".claude", "skills", "access", "SKILL.md")
	read := func() string { b, _ := os.ReadFile(f); return string(b) }
	m.must("skill", "--install")
	m.must("skill", "--install")
	if err := os.WriteFile(f, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errs, code := m.access("", "skill", "--install"); code == 0 || !strings.Contains(errs, "--force") || read() != "mine" {
		t.Errorf("exit %d, %s, now %.20q", code, errs, read())
	}
	m.must("skill", "--install", "--force")
	if read() != skill {
		t.Error("--force did not replace it")
	}
	// What an older access wrote is replaced without asking.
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

// An agent can read several folders, and the guide in the first one may be from
// a time when that was the only one. None may stay behind.
func TestEveryCopyStaysCurrent(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{".config/opencode", ".cursor"} {
		m, dir := withHome(newMachine(t), agent)
		m.must("skill", "--install")
		first := filepath.Join(dir, filepath.FromSlash(guidesIn(t, dir)))
		if err := saveFile(filepath.Join(m.home, "skill.json"), taught{Wrote: map[string]string{first: sum([]byte("older"))}}); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(first, []byte("older"), 0o644)
		if err := os.Mkdir(filepath.Join(dir, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		m.must("skill", "--install")
		if b, _ := os.ReadFile(first); string(b) != skill {
			t.Errorf("%s: an old guide stayed in %s", agent, first)
		}
		if all := strings.Fields(guidesIn(t, dir)); len(all) != 2 {
			t.Errorf("%s: %v", agent, all)
		}
	}
}

// What one command remembers about its guides must not undo what another does.
func TestGuidesRememberedAtOnce(t *testing.T) {
	t.Setenv("ACCESS_HOME", t.TempDir())
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			g := guide{path: filepath.Join(dir, strings.Repeat("x", i+1), "SKILL.md")}
			if err := loadTaught().write([]guide{g}, false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t2 := loadTaught(); len(t2.Wrote) != 20 {
		t.Errorf("%d of 20 are remembered", len(t2.Wrote))
	}
}

func TestGuideWrittenByManyAtOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "access", "SKILL.md")
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if err := writeGuide(path); err != nil {
				t.Error(err)
			}
			if b, err := readFile(path); err != nil || string(b) != skill {
				t.Errorf("while others write it: %v, %d bytes", err, len(b))
			}
		})
	}
	wg.Wait()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != skill {
		t.Errorf("%v, %.20q", err, b)
	}
	if st, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", st.Mode())
	}
	if all, _ := os.ReadDir(filepath.Dir(path)); len(all) != 1 {
		t.Errorf("left behind: %v", all)
	}
}

// Keep the guide agents receive in sync with the CLI and the bridge's schemas.
func TestGuideCoverage(t *testing.T) {
	t.Parallel()
	for _, cmd := range commands {
		if !strings.Contains(skill, "`access "+cmd+" ") && !strings.Contains(skill, "`access "+cmd+"`") {
			t.Errorf("missing CLI use case: %s", cmd)
		}
	}
	for _, tool := range tools {
		name := tool["name"].(string)
		props := tool["inputSchema"].(obj)["properties"].(obj)
		if action, ok := props["action"].(obj); ok {
			for _, a := range action["enum"].([]string) {
				if !strings.Contains(skill, "`"+name+" action="+a+"`") {
					t.Errorf("missing MCP use case: %s %s", name, a)
				}
			}
		} else if !strings.Contains(skill, "`"+name+"`") {
			t.Errorf("missing MCP use case: %s", name)
		}
	}
	b := newMachine(t).bridge()
	if got := agentReply(t, b, "access_guide", obj{}, ""); got["guide"] != skill {
		t.Error("MCP and CLI guides differ")
	}
}
