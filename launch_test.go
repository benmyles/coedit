package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLaunchPassThrough(t *testing.T) {
	root := checkout(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FACTORY_REQUIRE_FOLDER_TRUST", "")
	exe, err := os.Executable()
	good(t, err)
	work := filepath.Join(root, "sub directory")
	good(t, os.MkdirAll(work, 0755))
	state := worker(t, root, "A").state
	for _, name := range hostOrder {
		script := filepath.Join(bin, name)
		writeFile(t, script, `#!/bin/sh
printf '%s\0' "$PWD" "$@"
exit 27
`)
		good(t, os.Chmod(script, 0755))
		args := []string{"--model", "model name", "--", "--cd", "pass $literal and 'quote'", ""}
		switch name {
		case "codex":
			args = append([]string{"exec", "-C", work}, args...)
		case "droid":
			args = append([]string{"exec", "--cwd=" + work}, args...)
		}
		c := exec.Command(exe, append([]string{name}, args...)...)
		c.Env = append(os.Environ(), "COEDIT_TEST_CLI=1", "GORACE=atexit_sleep_ms=0")
		if name == "codex" || name == "droid" {
			c.Dir = bin
		} else {
			c.Dir = work
		}
		out, err := c.Output()
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 27 {
			t.Fatalf("%s lost exit status: %v %q", name, err, out)
		}
		expected := args
		switch name {
		case "codex":
			expected = append([]string{"exec", "--add-dir", state, "--dangerously-bypass-hook-trust"}, args[1:]...)
		case "droid":
			expected = append([]string{"exec", "--trust-folder"}, args[1:]...)
		}
		want := append([]string{c.Dir}, expected...)
		if !slices.Equal(strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), want) {
			t.Fatalf("%s changed stdout, cwd, or argv: %q", name, out)
		}
		config, err := os.ReadFile(hosts[name].config)
		good(t, err)
		if !hasCommand(config, name) {
			t.Fatal("missing hook", name)
		}
		for _, role := range []string{"worker", "lead"} {
			_, err = os.Stat(filepath.Join(hosts[name].skills, "skills/coedit-"+role+"/SKILL.md"))
			good(t, err)
		}
	}
}

func TestLauncherMerge(t *testing.T) {
	root := checkout(t)
	for _, name := range hostOrder {
		path := hosts[name].config
		good(t, os.MkdirAll(filepath.Dir(path), 0755))
		initial := `{"unrelated":9876543210987654321,"hooks":{"PreToolUse":[{"matcher":"Mine","hooks":[{"command":"my-hook"}]}]}}`
		if name == "agy" {
			initial = `{"local":{"Stop":[{"type":"command","command":"my-hook"}]},"unrelated":9876543210987654321}`
		}
		if name == "droid" {
			path = ".factory/settings.json"
		}
		writeFile(t, path, initial)
		good(t, os.Chmod(path, 0600))
		_, err := setupClient(root, name)
		good(t, err)
		b, err := os.ReadFile(path)
		good(t, err)
		if !json.Valid(b) || !bytes.Contains(b, []byte("9876543210987654321")) || !bytes.Contains(b, []byte("my-hook")) {
			t.Fatalf("lost %s settings", name)
		}
		info, err := os.Stat(path)
		good(t, err)
		if info.Mode().Perm() != 0600 {
			t.Fatal("changed permissions")
		}
		_, err = setupClient(root, name)
		good(t, err)
		after, err := os.ReadFile(path)
		good(t, err)
		if !bytes.Equal(b, after) {
			t.Fatalf("repeated launch changed %s", name)
		}
		if name == "droid" {
			if _, err = os.Stat(hosts[name].config); !os.IsNotExist(err) {
				t.Fatal("hid existing Droid hooks")
			}
		}
	}
}

func TestHookTrustOptions(t *testing.T) {
	t.Setenv("FACTORY_REQUIRE_FOLDER_TRUST", "")
	d := []string{"exec", "--require-folder-trust", "hello"}
	if !slices.Equal(clientArgs("droid", d, "x"), d) {
		t.Fatal("overrode explicit trust preference")
	}
	c := []string{"--dangerously-bypass-hook-trust", "--", "--help"}
	if !slices.Equal(clientArgs("codex", c, "db"), append([]string{"--add-dir", "db"}, c...)) {
		t.Fatal("duplicate Codex option")
	}
}

func TestUserInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	good(t, installBinary(nil))
	dest := filepath.Join(home, ".local/bin/coedit")
	info, err := os.Stat(dest)
	good(t, err)
	if info.Mode().Perm() != 0755 {
		t.Fatal("not executable")
	}
	path, err := os.Executable()
	good(t, err)
	a, err := fingerprint(path)
	good(t, err)
	b, err := fingerprint(dest)
	good(t, err)
	if a != b {
		t.Fatal("wrong binary")
	}
	writeFile(t, dest, "unrelated")
	if installBinary(nil) == nil {
		t.Fatal("overwrote unrelated binary")
	}
}

func TestCodexResume(t *testing.T) {
	const bypass = "--dangerously-bypass-approvals-and-sandbox"
	const trust = "--dangerously-bypass-hook-trust"
	for _, args := range [][]string{
		{bypass, "resume", "example-session"},
		{"-C", "dir", "resume", "--last"},
		{"resume", "id", "--add-dir", "/user/choice"},
		{"fork", "--last"},
		{"-s", "danger-full-access", "start here"},
		{"--sandbox=danger-full-access", "start here"},
		{"--add-dir", "/registry", "start here"},
	} {
		if got := clientArgs("codex", args, "/registry"); !slices.Equal(got, append([]string{trust}, args...)) {
			t.Errorf("incorrect launch for %q: %q", args, got)
		}
	}
	if got := clientArgs("codex", []string{"exec", "resume", "--last"}, "/registry"); !slices.Equal(got, []string{"exec", trust, "resume", "--last"}) {
		t.Fatal(got)
	}
}

func TestDroidTrustOverrides(t *testing.T) {
	t.Setenv("FACTORY_REQUIRE_FOLDER_TRUST", "1")
	args := []string{"exec", "review"}
	if !slices.Equal(clientArgs("droid", args, ""), args) {
		t.Fatal("overrode environment trust requirement")
	}
	t.Setenv("FACTORY_REQUIRE_FOLDER_TRUST", "")
	args = []string{"exec", "--trust-folder", "review"}
	if !slices.Equal(clientArgs("droid", args, ""), args) {
		t.Fatal("duplicated explicit trust flag")
	}
}
