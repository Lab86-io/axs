package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAccessHome(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("ACCESS_HOME", "")
	if home() != filepath.Join(root, ".access") {
		t.Fatal(home())
	}
	custom := t.TempDir()
	t.Setenv("ACCESS_HOME", custom)
	if home() != custom {
		t.Fatal(home())
	}
	t.Setenv("XDG_CONFIG_HOME", root)
	if got := (systemd{user: true}).path(); got != filepath.Join(root, "systemd", "user", "access.service") {
		t.Fatal(got)
	}
}

func TestAccessPlace(t *testing.T) {
	uri := "access://" + strings.TrimPrefix(strings.TrimSpace(newMachine(t).must("id")), "ed25519:") + "@127.0.0.1:7422"
	if p := parsePlace(uri + ":/file"); p.host != uri || p.path != "/file" {
		t.Fatal(p)
	}
}

func TestServerProgramNames(t *testing.T) {
	for _, s := range []string{"access", "access.exe", "access.test"} {
		if !serverProgram(s) {
			t.Error(s)
		}
	}
	for _, s := range []string{"accessibility", "access-check", "someaccess", "other.exe"} {
		if serverProgram(s) {
			t.Error(s)
		}
	}
}
