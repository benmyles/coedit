package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitInputs(t *testing.T) {
	root := checkout(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("optional git")
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	git("init", "-q")
	writeFile(t, "coedit.toml", `[checks.all]
command=["sh","-c","echo run >> target/build/out"]
[checks.generated]
command=["true"]
inputs=["target/**"]
`)
	writeFile(t, ".gitignore", "/target/\n*.tmp\ncoedit.toml\n")
	good(t, os.MkdirAll("target/build", 0755))
	writeFile(t, "tracked.tmp", "old")
	git("add", "-f", "tracked.tmp")
	a := worker(t, root, "lead")
	b := worker(t, root, "W1")
	p := a.cfg.Checks["all"]
	s, err := a.scan(p)
	good(t, err)
	if s.files["coedit.toml"] == "" || s.files["tracked.tmp"] == "" {
		t.Fatal("missed required input")
	}
	good(t, b.claim([]string{"target/build/out", "ignored.tmp"}))
	writeFile(t, "ignored.tmp", "new")
	got, err := a.blockers(p, []lease{{File: "target/build/out"}, {File: "ignored.tmp"}}, false)
	good(t, err)
	if got != "" {
		t.Fatal(got)
	}
	good(t, a.check([]string{"all", "--wait"}))
	good(t, b.release())
	good(t, a.check([]string{"all", "--final"}))
	var uncovered bytes.Buffer
	good(t, a.coverage(&uncovered, p))
	if !strings.Contains(uncovered.String(), "target/build/out") || count(t, a, "dirty") != 2 {
		t.Fatal("cleared ignored writes", uncovered.String())
	}
	after, err := a.scan(p)
	good(t, err)
	if s.stamp != after.stamp {
		t.Fatal("generated output changed default check")
	}
	explicit, err := a.scan(a.cfg.Checks["generated"])
	good(t, err)
	if explicit.files["target/build/out"] == "" {
		t.Fatal("forgot explicit input")
	}
	writeFile(t, "tracked.tmp", "changed")
	writeFile(t, "source", "untracked")
	after, err = a.scan(p)
	good(t, err)
	if diff := changedPaths(s.changes(after)); diff != "source, tracked.tmp" {
		t.Fatal(diff)
	}
}

func TestVanishedInput(t *testing.T) {
	checkout(t)
	info, err := os.Stat("file")
	good(t, err)
	good(t, os.Remove("file"))
	if _, err = inputStamp("file", "file", fs.FileInfoToDirEntry(info)); !errors.Is(err, errStale) || !strings.Contains(err.Error(), "file") {
		t.Fatal(err)
	}
}

func TestStalePathsAndUnrelatedEdits(t *testing.T) {
	root := checkout(t)
	writeFile(t, "coedit.toml", `[checks.churn]
command=["sh","-c","echo ++ >> file; echo ++ >> other"]
inputs=["file"]
[checks.stable]
command=["sh","-c","echo ++ >> other"]
inputs=["file"]
`)
	a := worker(t, root, "W1")
	if a.check([]string{"churn", "--wait"}) == nil {
		t.Fatal("accepted moving file")
	}
	var note string
	good(t, a.db.QueryRow("SELECT note FROM jobs WHERE state='stale' AND attempt=1").Scan(&note))
	if !strings.Contains(note, "inputs changed: file,") || strings.Contains(note, "other") {
		t.Fatal(note)
	}
	good(t, a.check([]string{"stable", "--final"}))
}

func TestRunnerReadsUpdatedConfig(t *testing.T) {
	root := checkout(t)
	a := worker(t, root, "W1")
	prefix := a.configHash + ":"
	_, err := a.db.Exec("INSERT INTO jobs(profile,stamp,state,final,attempt) VALUES('test',?,'queued',0,0)", prefix)
	good(t, err)
	writeFile(t, "coedit.toml", `[checks.test]
command=["sh","-c","echo fresh >> calls"]
inputs=["src/**"]
`)
	b := worker(t, root, "W2")
	good(t, b.claim([]string{"file"}))
	_, err = b.db.Exec("INSERT INTO jobs(profile,stamp,state,final,attempt) VALUES('test',?,'queued',0,0)", b.configHash+":")
	good(t, err)
	good(t, a.drain(0))
	if count(t, a, "jobs where state='stale' and note like '%coedit.toml%'") != 1 || count(t, a, "jobs where state='passed'") != 1 {
		t.Fatal("wrong config")
	}
	data, err := os.ReadFile("calls")
	good(t, err)
	if string(data) != "fresh\n" {
		t.Fatalf("%q", data)
	}
}

func TestRetryWithNewSubscriber(t *testing.T) {
	root := checkout(t)
	writeFile(t, "coedit.toml", `[checks.test]
command=["sh","-c","echo run >> calls; while [ ! -f resume ]; do sleep 0.01; done"]
inputs=["file"]
timeout=10
`)
	a := worker(t, root, "W1")
	b := worker(t, root, "W2")
	// The runner starts on one revision. A second caller sees new inputs
	// before that attempt finishes, so the two check IDs must remain valid.
	done := make(chan error, 2)
	go func() { done <- a.check([]string{"test", "--wait"}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "calls")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check did not start")
		}
		time.Sleep(time.Millisecond)
	}
	writeFile(t, "file", "new")
	go func() { done <- b.check([]string{"test", "--wait"}) }()
	for count(t, a, "jobs") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("second call did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	writeFile(t, "resume", "")
	good(t, <-done)
	good(t, <-done)
	if count(t, a, "jobs where state='passed'") != 2 || count(t, a, "notices") != 2 {
		t.Fatal("lost a check or subscriber")
	}
	data, err := os.ReadFile("calls")
	good(t, err)
	if string(data) != "run\nrun\n" {
		t.Fatalf("duplicate checks %q", data)
	}
}
