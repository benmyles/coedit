package main

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func nextHint(t *testing.T, a *App) string {
	t.Helper()
	var messages []string
	good(t, a.tx(func(tx *sql.Tx) error {
		var err error
		messages, err = a.hookNotices(tx)
		return err
	}))
	if len(messages) > 1 {
		t.Fatal("multiple lines", messages)
	}
	return strings.Join(messages, "")
}

func TestLeaseNudge(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "W1")
	good(t, a.claim([]string{"two words"}))
	if hint := nextHint(t, a); hint != "" {
		t.Fatal(hint)
	}
	until := now() + 30000
	_, e := a.db.Exec("UPDATE leases SET until=?", until)
	good(t, e)
	line := nextHint(t, a)
	for _, s := range []string{"expires", "coedit --as W1 claim -- 'two words'", "coedit --as W1 release"} {
		if !strings.Contains(line, s) {
			t.Fatal("missing", s, line)
		}
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("duplicate", hint)
	}
	var after int64
	good(t, a.db.QueryRow("SELECT until FROM leases").Scan(&after))
	if until != after {
		t.Fatal("hint renewed a claim")
	}
	good(t, a.claim([]string{"two words"}))
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("renewal did not clear warning", hint)
	}
	_, e = a.db.Exec("UPDATE leases SET until=0")
	good(t, e)
	if line := nextHint(t, a); !strings.Contains(line, "expired") || !strings.Contains(line, "two words") {
		t.Fatal(line)
	}
	if line := nextHint(t, a); line != "" {
		t.Fatal(line)
	}
	good(t, a.claim([]string{"file"}))
	_, e = a.db.Exec("UPDATE leases SET until=0")
	good(t, e)
	good(t, a.claim([]string{"file"}))
	if line := nextHint(t, a); line != "" {
		t.Fatal("late warning after reacquisition", line)
	}
}

func TestTargetedBlockers(t *testing.T) {
	root := testdir(t)
	a := worker(t, root, "W1")
	b := worker(t, root, "W2")
	c := worker(t, root, "W3")
	good(t, a.claim([]string{"file"}))
	good(t, c.claim([]string{"unrelated"}))
	if !errors.Is(b.claim([]string{"file"}), errBusy) {
		t.Fatal("missing contention")
	}
	if hint := nextHint(t, a); !strings.Contains(hint, "W2 waiting on file") {
		t.Fatal(hint)
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("duplicate waiter hint", hint)
	}
	_, err := a.db.Exec("INSERT INTO jobs(profile,state,final,attempt) VALUES('test','queued',0,0)")
	good(t, err)
	if hint := nextHint(t, c); hint != "" {
		t.Fatal("wrong owner", hint)
	}
	if hint := nextHint(t, a); !strings.Contains(hint, "#1 test waiting on file") {
		t.Fatal("missing queued job", hint)
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("duplicate job hint", hint)
	}
	good(t, a.release())
	if hint := nextHint(t, b); !strings.Contains(hint, "released") {
		t.Fatal(hint)
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("stale blocker", hint)
	}
}

func TestCompactHookNotices(t *testing.T) {
	a := worker(t, testdir(t), "A")
	_, err := a.db.Exec("INSERT INTO notices(owner,msg) VALUES('A',?),('A',?),('A',?)",
		"#37 types failed exit status 1, /long/location", "#37 types failed exit status 1, /long/location", "updated\n"+strings.Repeat("λ", 500))
	good(t, err)
	if line := nextHint(t, a); line != "#37 types failed. See coedit status." {
		t.Fatal(line)
	}
	if line := nextHint(t, a); !strings.HasPrefix(line, "updated ") || strings.Contains(line, "\n") || len([]rune(line)) > hookBudget {
		t.Fatal(line)
	}
	if line := nextHint(t, a); line != "" {
		t.Fatal(line)
	}
}

func TestBatchNudges(t *testing.T) {
	a := worker(t, testdir(t), "W7")
	good(t, a.claim([]string{"page", "two words", "ui", "writer's", "later"}))
	_, err := a.db.Exec("UPDATE leases SET until=? WHERE file<>'later'", now()+30000)
	good(t, err)
	line := nextHint(t, a)
	if !strings.Contains(line, "4 claims") || !strings.Contains(line, "claim -- 'page' 'two words' 'ui' 'writer'\\''s'") || strings.Contains(line, "later") || len([]rune(line)) > hookBudget {
		t.Fatal(line)
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("duplicate", hint)
	}
	_, err = a.db.Exec("UPDATE leases SET until=0 WHERE file<>'later'")
	good(t, err)
	// One file is back in use by the time the next notification arrives.
	good(t, a.claim([]string{"ui"}))
	_, err = a.db.Exec("INSERT INTO notices(owner,msg) VALUES('W7','handoff')")
	good(t, err)
	if hint := nextHint(t, a); hint != expiredNotice("page, two words, writer's") {
		t.Fatal("wrong expirations", hint)
	}
	if hint := nextHint(t, a); hint != "handoff" {
		t.Fatal("lost unrelated notification", hint)
	}
	if hint := nextHint(t, a); hint != "" {
		t.Fatal("duplicate after partial renewal", hint)
	}
}

func TestBoundedBatchHints(t *testing.T) {
	a := worker(t, testdir(t), "W1")
	x, y := strings.Repeat("x", 90), strings.Repeat("y", 90)
	good(t, a.claim([]string{x, y}))
	_, err := a.db.Exec("UPDATE leases SET until=?", now()+30000)
	good(t, err)
	if line := nextHint(t, a); !strings.Contains(line, "2 claims") || !strings.Contains(line, "status --mine") || strings.Contains(line, "claim --") {
		t.Fatal("partial renewal instruction", line)
	}
	_, err = a.db.Exec("UPDATE leases SET until=0")
	good(t, err)
	for _, file := range []string{x, y} {
		if line := nextHint(t, a); line != expiredNotice(file) {
			t.Fatal("missing file", line)
		}
	}
	if line := compactNotice("#9 " + strings.Repeat("a", 250) + " failed text"); len([]rune(line)) > hookBudget {
		t.Fatal("oversized job notice", line)
	}
	if line := compactNotice("foo\u2028bar\u2029baz"); line != "foo bar baz" {
		t.Fatal("multiple lines", line)
	}
}
