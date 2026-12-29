package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Requests can have different input hashes when queued and converge on
// the same files by the time an editor releases its claims.
func TestQueuedChecksConverge(t *testing.T) {
	root := testdir(t)
	guard := worker(t, root, "W1")
	good(t, guard.claim([]string{"file", "unrelated"}))
	result := make(chan error, 9)
	for i := 0; i < 9; i++ {
		writeFile(t, filepath.Join(root, "file"), string(rune('a'+i)))
		a := worker(t, root, string(rune('A'+i)))
		go func() { result <- a.check([]string{"test", "--wait"}) }()
		deadline := time.Now().Add(3 * time.Second)
		for count(t, guard, "requests") != i+1 {
			if time.Now().After(deadline) {
				t.Fatal("new subscriber did not arrive")
			}
			time.Sleep(time.Millisecond)
		}
	}
	summary := guard.waitSummary(1)
	writeFile(t, filepath.Join(root, "unrelated"), "ignore")
	good(t, guard.release())
	for i := 0; i < 9; i++ {
		good(t, <-result)
	}
	if summary != "waiting for edits to file (W1)" {
		t.Fatal(summary)
	}
	if count(t, guard, "jobs") != 1 || count(t, guard, "notices") != 9 {
		t.Fatal("wanted one job and nine notifications")
	}
	calls, err := os.ReadFile(filepath.Join(root, "calls"))
	good(t, err)
	if string(calls) != "run\n" {
		t.Fatalf("duplicate executions: %q", calls)
	}
	if got := guard.editsSince(1, guard.cfg.Checks["test"]); got != "file (W1)" {
		t.Fatal(got)
	}
}

func TestSeparateFinals(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	_, err := a.db.Exec("INSERT INTO jobs(profile,stamp,state,final,attempt) VALUES('test','old','queued',1,0)")
	good(t, err)
	good(t, a.check([]string{"test", "--final"}))
	if count(t, a, "jobs where state='stale'") != 1 || count(t, a, "jobs where state='passed'") != 1 {
		t.Fatal("merged distinct final fingerprints")
	}
}
