package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, name, body string) {
	t.Helper()
	if e := os.WriteFile(name, []byte(body), 0644); e != nil {
		t.Fatal(e)
	}
}

func testdir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "checkout")
	if e := os.Mkdir(root, 0755); e != nil {
		t.Fatal(e)
	}
	t.Setenv("HOME", home)
	t.Setenv("COEDIT_STATE_DIR", "")
	t.Setenv("COEDIT_AGENT", "")
	t.Setenv("CODEX_THREAD_ID", "")
	writeFile(t, filepath.Join(root, "coedit.toml"), `lease_seconds = 120
[checks.test]
command=["sh","-c","echo run >> calls; sleep 0.14"]
inputs=["src/**", "file"]
[checks.bad]
command=["sh","-c","echo diagnostic; exit 7"]
inputs=["src/**"]
[checks.mutating]
command=["sh","-c","echo change >> file"]
inputs=["file"]
`)
	writeFile(t, filepath.Join(root, "file"), "original")
	return root
}

func worker(t *testing.T, root, who string) *App {
	t.Helper()
	a, e := openApp(root, who)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { a.db.Close() })
	return a
}

func count(t *testing.T, a *App, s string) int {
	t.Helper()
	var n int
	if e := a.db.QueryRow("select count(*) from " + s).Scan(&n); e != nil {
		t.Fatal(e)
	}
	return n
}

func good(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

func TestClaimArgumentsAndCacheLocation(t *testing.T) {
	root := testdir(t)
	initial, e := os.Getwd()
	good(t, e)
	good(t, os.Chdir(root))
	t.Cleanup(func() { os.Chdir(initial) })
	a := worker(t, root, "W1")
	for _, cmd := range []string{"claim", "release", "status", "read", "check"} {
		good(t, run([]string{"--as", "W1", cmd, "--help"}))
	}
	if e = run([]string{"--as", "W1", "claim", "--helpp"}); e == nil {
		t.Fatal("mistyped flag claimed")
	}
	if count(t, a, "history") != 0 {
		t.Fatal("help had side effects")
	}
	good(t, run([]string{"--as", "W1", "claim", "--", "--help"}))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	b := worker(t, root, "W2")
	if !errors.Is(b.claim([]string{"--help"}), errBusy) {
		t.Fatal("isolated cache split the checkout")
	}
}

func TestHandoff(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	b := worker(t, root, "B")
	good(t, a.read("file"))
	good(t, b.claim([]string{"file"}))
	if !errors.Is(a.claim([]string{"spare", "file"}), errBusy) || count(t, a, "leases") != 1 {
		t.Fatal("partial reservation")
	}
	writeFile(t, filepath.Join(root, "file"), "new")
	good(t, b.release())
	if count(t, a, "notices where owner='A'") != 2 {
		t.Fatal("missing handoff or stale alert")
	}
	if !errors.Is(a.claim([]string{"file"}), errStale) {
		t.Fatal("stale writer allowed")
	}
	good(t, a.read("file"))
	good(t, a.claim([]string{"file"}))
	good(t, b.release())
	if count(t, b, "leases where owner='A'") != 1 {
		t.Fatal("old release removed another worker's lease")
	}
}

func TestContention(t *testing.T) {
	root := testdir(t)
	var group sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		a := worker(t, root, fmt.Sprintf("W%d", i))
		group.Add(1)
		go func() { defer group.Done(); <-start; results <- a.claim([]string{a.who, "file"}) }()
	}
	close(start)
	group.Wait()
	close(results)
	wins := 0
	for e := range results {
		if e == nil {
			wins++
		} else if !errors.Is(e, errBusy) {
			t.Fatal(e)
		}
	}
	if wins != 1 || count(t, worker(t, root, "lead"), "leases") != 2 {
		t.Fatal("expected one atomic winner")
	}
}

func TestPathsAndExpiry(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	good(t, os.Symlink(t.TempDir(), filepath.Join(root, "outside")))
	good(t, os.Symlink("file", filepath.Join(root, "alias")))
	for _, p := range []string{"../escape", ".git/config", "outside/new", root} {
		if _, e := a.path(p); e == nil {
			t.Fatalf("accepted %q", p)
		}
	}
	if p, e := a.path("alias"); e != nil || p != "file" {
		t.Fatalf("alias %q %v", p, e)
	}
	good(t, a.reserve([]string{"file"}, "first"))
	_, e := a.db.Exec("update leases set until=0")
	good(t, e)
	good(t, a.reserve([]string{"file"}, "second"))
	if count(t, a, "hooks where id='first'") != 0 || count(t, a, "history where action='expired'") != 1 {
		t.Fatal("expired lease not reaped")
	}
}

func TestSnapshot(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	p := a.cfg.Checks["test"]
	before, e := a.scan(p)
	good(t, e)
	writeFile(t, filepath.Join(root, "noise"), "irrelevant")
	again, e := a.scan(p)
	good(t, e)
	if before.stamp != again.stamp {
		t.Fatal("ignored file invalidated check")
	}
	good(t, os.MkdirAll(filepath.Join(root, "src/deep"), 0755))
	writeFile(t, filepath.Join(root, "src/deep/add"), "change")
	after, e := a.scan(p)
	good(t, e)
	if before.stamp == after.stamp {
		t.Fatal("new nested input ignored")
	}
}

func TestQueue(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	b := worker(t, root, "B")
	good(t, a.claim([]string{"file"}))
	if !errors.Is(b.check([]string{"test", "--final"}), errBusy) {
		t.Fatal("final accepted active edit")
	}
	done := make(chan error, 1)
	go func() { done <- a.check([]string{"test", "--wait"}) }()
	deadline := time.Now().Add(2 * time.Second)
	for count(t, b, "jobs where state='running'") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("check did not start")
		}
		time.Sleep(time.Millisecond)
	}
	good(t, b.check([]string{"test", "--wait"}))
	good(t, <-done)
	if count(t, a, "jobs") != 1 || count(t, a, "requests") != 2 || count(t, a, "leases") != 0 {
		t.Fatal("expected one job with two subscribers")
	}
	if e := a.check([]string{"bad", "--wait"}); e == nil {
		t.Fatal("failed job passed")
	}
	if e := a.check([]string{"mutating", "--wait"}); e == nil {
		t.Fatal("stale job passed")
	}
	if count(t, a, "jobs where attempt=1 and state='stale'") != 1 {
		t.Fatal("expected exactly one retry")
	}
	if e := a.check([]string{"mutating", "--final"}); e == nil {
		t.Fatal("mutated final passed")
	}
}

func TestHooks(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "A")
	good(t, a.claim([]string{"file"}))
	evt := event{Tool: "apply_patch"}
	evt.Input.Command = "*** Begin Patch\n*** Update File: file\n*** Move to: dst\n*** Add File: new\n*** Delete File: old\n*** End Patch"
	if strings.Join(evt.files(), " ") != "file dst new old" {
		t.Fatal(evt.files())
	}
	b := worker(t, root, "B")
	if !errors.Is(b.reserve(evt.files(), "tool"), errBusy) {
		t.Fatal("hook accepted busy file")
	}
	good(t, a.tx(func(t *sql.Tx) error { return a.drop(t) }))
	good(t, b.reserve(evt.files(), "tool"))
	if count(t, b, "hooks") != 4 {
		t.Fatal("didn't reserve whole patch")
	}
}

func TestStateDirectoryOutsideProject(t *testing.T) {
	root := testdir(t)
	link := filepath.Join(t.TempDir(), "cache")
	good(t, os.Symlink(root, link))
	t.Setenv("COEDIT_STATE_DIR", filepath.Join(link, "cache"))
	if a, err := openApp(root, "W1"); err == nil {
		a.db.Close()
		t.Fatal("state would be written inside the project")
	}
	if _, err := os.Stat(filepath.Join(root, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a cache in the project")
	}
}

func TestCLIUsage(t *testing.T) {
	checkout(t)
	if version() == "" {
		t.Fatal("missing version")
	}
	good(t, run([]string{"--version"}))
	for _, args := range [][]string{{"--as"}, {"--as", "", "status"}, {"doctor", "unexpected"}, {"status", "unexpected"}, {"unknown"}} {
		if run(args) == nil {
			t.Error("expected usage error", args)
		}
	}
}
