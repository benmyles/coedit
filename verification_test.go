package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFinalCoverageAndCommandRecord(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "lead")
	b := worker(t, root, "W2")
	good(t, b.claim([]string{"other"}))
	good(t, a.claim([]string{"README.md", "file"}))
	writeFile(t, filepath.Join(root, "README.md"), "Not in the profile")
	writeFile(t, filepath.Join(root, "file"), "Covered")
	if !errors.Is(a.check([]string{"test", "--final"}), errBusy) {
		t.Fatal("final should wait for W2")
	}
	if count(t, a, "leases where owner='lead'") > 0 {
		t.Fatal("final kept the lead's locks")
	}
	good(t, b.release())
	good(t, a.check([]string{"test", "--final"}))
	var out bytes.Buffer
	good(t, a.coverage(&out, a.cfg.Checks["test"]))
	if !strings.Contains(out.String(), "README.md") || count(t, a, "dirty") != 1 {
		t.Fatal(out.String())
	}
	log := a.logPath(1, 0)
	bts, err := os.ReadFile(log)
	good(t, err)
	if string(bts) != "" {
		t.Fatal("check stdout must remain unmodified")
	}
	meta, err := os.ReadFile(log + ".json")
	good(t, err)
	var m struct {
		Command     []string
		Final       bool
		Fingerprint string
	}
	good(t, json.Unmarshal(meta, &m))
	if !m.Final || len(m.Command) != 3 || m.Command[0] != "sh" || m.Fingerprint == "" {
		t.Fatal(m)
	}
}

func TestLateCheckCannotPass(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "test")
	initial, err := a.scan(a.cfg.Checks["test"])
	good(t, err)
	_, err = a.db.Exec("INSERT INTO jobs(profile,stamp,state,final,attempt) VALUES('test',?,'queued',1,0)", initial.stamp)
	good(t, err)
	writeFile(t, filepath.Join(root, "file"), "changed before runner started")
	good(t, a.drain(0))
	if count(t, a, "jobs where state='stale'") != 1 {
		t.Fatal("old final receipt accepted")
	}
	if _, err := os.Stat(filepath.Join(root, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("executed obsolete command")
	}
}

func TestStaleFinalReceipt(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "test")
	if err := a.check([]string{"mutating", "--final"}); err == nil {
		t.Fatal("stale success")
	}
	if count(t, a, "jobs where state='stale' and attempt=0") != 1 {
		t.Fatal("final must not retry")
	}
}

func TestAssetEditDuringCheck(t *testing.T) {
	root := checkout(t)
	writeFile(t, "coedit.toml", `[checks.all]
command = ["sh", "test-assets"]
inputs = ["assets/**", "test-assets"]
timeout = 10
`)
	good(t, os.Mkdir("assets", 0755))
	writeFile(t, "assets/item", "before")
	writeFile(t, "test-assets", `set -eu
before=$(cat assets/item)
echo "$before"
touch started
while [ ! -f resume ]; do sleep 0.01; done
if [ "$before" != "$(cat assets/item)" ]; then echo asset_changed; exit 7; fi
`)
	lead := worker(t, root, "lead")
	writer := worker(t, root, "W4")
	done := make(chan error, 1)
	go func() { done <- lead.check([]string{"all", "--wait"}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat("started"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	good(t, writer.claim([]string{"assets/item"}))
	writeFile(t, "assets/item", "after")
	good(t, writer.release())
	writeFile(t, "resume", "")
	good(t, <-done)
	if count(t, lead, "jobs where state='passed' and attempt=1") != 1 ||
		count(t, lead, "history where action='retry'") != 1 {
		t.Fatal("expected one retry on the updated inputs")
	}
	for attempt, want := range []string{"before\nasset_changed\n", "after\n"} {
		log, err := os.ReadFile(lead.logPath(1, attempt))
		good(t, err)
		if string(log) != want {
			t.Fatalf("attempt %d: %q", attempt, log)
		}
	}
	good(t, lead.check([]string{"all", "--final"}))
}
