package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExistingIdentityAndHost(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	old := filepath.Join(root, ".axs")
	m := machineAt{t: t, home: old}
	id := m.must("id")
	uri := "axs://" + strings.TrimPrefix(strings.TrimSpace(id), "ed25519:") + "@127.0.0.1:7422"
	if err := os.WriteFile(filepath.Join(old, "hosts.json"), []byte(`{"old":"`+uri+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".access", "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(legacy, current string, args ...string) string {
		t.Helper()
		c := exec.Command(os.Args[0], args...)
		c.Env = append(os.Environ(), "ACCESS_TEST_MAIN=1", "HOME="+root, "USERPROFILE="+root, "AXS_HOME="+legacy, "ACCESS_RELAY=off")
		for i := len(c.Env) - 1; i >= 0; i-- {
			if strings.HasPrefix(c.Env[i], "ACCESS_HOME=") {
				c.Env = append(c.Env[:i], c.Env[i+1:]...)
			}
		}
		if current != "" {
			c.Env = append(c.Env, "ACCESS_HOME="+current)
		}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return string(out)
	}
	if run("", "", "id") != id || !strings.Contains(run("", "", "host", "ls"), "old") {
		t.Fatal("existing state was not reused")
	}
	separate := newMachine(t)
	if run(separate.home, "", "id") != separate.must("id") || run(separate.home, old, "id") != id {
		t.Fatal("wrong environment precedence")
	}
	if p := parsePlace(uri + ":/file"); p.host != uri || p.path != "/file" {
		t.Fatal(p)
	}
}

func TestExistingService(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	s := systemd{user: true}
	if s.name() != "access" {
		t.Fatal(s.name())
	}
	legacy := filepath.Join(tmp, "systemd", "user", "axs.service")
	if err := os.MkdirAll(filepath.Dir(legacy), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if s.name() != "axs" || s.path() != legacy {
		t.Fatal("would install a duplicate service")
	}
}

func TestServerProgramNames(t *testing.T) {
	for _, s := range []string{"access", "access.exe", "axs", "axs.exe", "access.test"} {
		if !serverProgram(s) {
			t.Error(s)
		}
	}
	for _, s := range []string{"accessibility", "access-check", "someaccess", "axs-other"} {
		if serverProgram(s) {
			t.Error(s)
		}
	}
}
