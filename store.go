package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const schema = `
CREATE TABLE IF NOT EXISTS leases(file TEXT PRIMARY KEY, owner TEXT, stamp TEXT, until INTEGER, gen INTEGER);
CREATE TABLE IF NOT EXISTS observations(owner TEXT,file TEXT,stamp TEXT,PRIMARY KEY(owner,file));
CREATE TABLE IF NOT EXISTS waiting(owner TEXT,file TEXT,PRIMARY KEY(owner,file));
CREATE TABLE IF NOT EXISTS notices(id INTEGER PRIMARY KEY,owner TEXT,msg TEXT);
CREATE TABLE IF NOT EXISTS nudges(owner TEXT,topic TEXT,last TEXT,sent INTEGER,PRIMARY KEY(owner,topic));
CREATE TABLE IF NOT EXISTS history(id INTEGER PRIMARY KEY,at INTEGER,owner TEXT,action TEXT,detail TEXT);
CREATE TABLE IF NOT EXISTS jobs(id INTEGER PRIMARY KEY,profile TEXT,stamp TEXT,state TEXT,final INTEGER,attempt INTEGER,note TEXT DEFAULT '');
CREATE TABLE IF NOT EXISTS requests(job INTEGER,owner TEXT,PRIMARY KEY(job,owner));
CREATE TABLE IF NOT EXISTS identities(token TEXT PRIMARY KEY,owner TEXT);
CREATE TABLE IF NOT EXISTS hooks(id TEXT,file TEXT,owner TEXT,gen INTEGER,PRIMARY KEY(id,file));
CREATE TABLE IF NOT EXISTS dirty(file TEXT PRIMARY KEY,owner TEXT,stamp TEXT);
`

var errBusy = errors.New("busy")
var errStale = errors.New("stale")

func (a *App) tx(fn func(*sql.Tx) error) error {
	t, e := a.db.Begin()
	if e != nil {
		return e
	}
	defer t.Rollback()
	if e = fn(t); e != nil {
		return e
	}
	return t.Commit()
}

func record(t *sql.Tx, who, what, detail string) error {
	_, e := t.Exec("INSERT INTO history(at,owner,action,detail) VALUES(?,?,?,?)", now(), who, what, detail)
	return e
}

type lease struct {
	File, Owner, Stamp string
	Until, Gen         int64
}

func leases(t *sql.Tx, where string, args ...any) ([]lease, error) {
	rows, e := t.Query("SELECT file,owner,stamp,until,gen FROM leases WHERE "+where+" ORDER BY file", args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []lease{}
	for rows.Next() {
		var l lease
		if e = rows.Scan(&l.File, &l.Owner, &l.Stamp, &l.Until, &l.Gen); e != nil {
			return nil, e
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (a *App) finish(t *sql.Tx, l lease, reason string) error {
	stamp, e := fingerprint(filepath.Join(a.root, l.File))
	if e != nil {
		stamp = "unknown"
	}
	if stamp != l.Stamp {
		if _, e = t.Exec("INSERT OR REPLACE INTO dirty VALUES(?,?,?)", l.File, l.Owner, stamp); e != nil {
			return e
		}
		if _, e = t.Exec("INSERT INTO notices(owner,msg) SELECT owner,? FROM observations WHERE file=? AND owner<>? AND stamp<>?",
			fmt.Sprintf("%s changed %s. Re-read before editing.", l.Owner, l.File), l.File, l.Owner, stamp); e != nil {
			return e
		}
		if e = record(t, l.Owner, "write", l.File); e != nil {
			return e
		}
	}
	if reason == "release" {
		if _, e = t.Exec("INSERT OR REPLACE INTO observations VALUES(?,?,?)", l.Owner, l.File, stamp); e != nil {
			return e
		}
	} else if reason == "expired" {
		if _, e = t.Exec("INSERT INTO notices(owner,msg) VALUES(?,?)", l.Owner, expiredNotice(l.File)); e != nil {
			return e
		}
	}
	if _, e = t.Exec("INSERT INTO notices(owner,msg) SELECT owner,? FROM waiting WHERE file=?", l.File+" released. Recheck availability.", l.File); e != nil {
		return e
	}
	if _, e = t.Exec("DELETE FROM waiting WHERE file=?", l.File); e != nil {
		return e
	}
	if _, e = t.Exec("DELETE FROM hooks WHERE file=? AND gen=?", l.File, l.Gen); e != nil {
		return e
	}
	if _, e = t.Exec("DELETE FROM leases WHERE file=? AND owner=? AND gen=?", l.File, l.Owner, l.Gen); e != nil {
		return e
	}
	return record(t, l.Owner, reason, l.File)
}

func (a *App) sweep(t *sql.Tx) error {
	ls, e := leases(t, "until<=?", now())
	if e != nil {
		return e
	}
	for _, l := range ls {
		if e = a.finish(t, l, "expired"); e != nil {
			return e
		}
	}
	return nil
}

func (a *App) drop(t *sql.Tx) error {
	ls, e := leases(t, "owner=?", a.who)
	if e != nil {
		return e
	}
	for _, l := range ls {
		if e = a.finish(t, l, "release"); e != nil {
			return e
		}
	}
	return nil
}

func (a *App) release() error {
	return a.tx(func(t *sql.Tx) error {
		if e := a.sweep(t); e != nil {
			return e
		}
		return a.drop(t)
	})
}

func (a *App) read(path string) error {
	p, e := a.path(path)
	if e != nil {
		return e
	}
	file, e := os.Open(filepath.Join(a.root, p))
	if e != nil {
		return e
	}
	defer file.Close()
	b, e := io.ReadAll(io.LimitReader(file, 8<<20+1))
	if e != nil {
		return e
	}
	if len(b) > 8<<20 {
		return errors.New("read limit is 8 MiB")
	}
	if e = a.observe(p, fmt.Sprintf("%x", sha256.Sum256(b))); e != nil {
		return e
	}
	_, e = os.Stdout.Write(b)
	return e
}

func (a *App) observe(p, stamp string) error {
	_, e := a.db.Exec("INSERT OR REPLACE INTO observations VALUES(?,?,?)", a.who, p, stamp)
	return e
}

func (a *App) claim(ps []string) error { return a.reserve(ps, "") }
func (a *App) reserve(ps []string, call string) error {
	var conflict error
	err := a.tx(func(t *sql.Tx) error {
		if e := a.sweep(t); e != nil {
			return e
		}
		if _, e := t.Exec("DELETE FROM waiting WHERE owner=?", a.who); e != nil {
			return e
		}
		stamps := map[string]string{}
		for _, p := range ps {
			var owner string
			e := t.QueryRow("SELECT owner FROM leases WHERE file=?", p).Scan(&owner)
			if e != nil && e != sql.ErrNoRows {
				return e
			}
			if owner != "" && owner != a.who {
				conflict = fmt.Errorf("%w: %s held by %s. Finish or release any existing claims before retrying", errBusy, p, owner)
				if _, e = t.Exec("INSERT OR IGNORE INTO waiting VALUES(?,?)", a.who, p); e != nil {
					return e
				}
				return record(t, a.who, "busy", p)
			}
			stamps[p], e = fingerprint(filepath.Join(a.root, p))
			if e != nil {
				return e
			}
			var last string
			e = t.QueryRow("SELECT stamp FROM observations WHERE owner=? AND file=?", a.who, p).Scan(&last)
			if e != nil && e != sql.ErrNoRows {
				return e
			}
			if owner == "" && last != "" && last != stamps[p] {
				conflict = fmt.Errorf("%w: %s changed since your read. Re-read with coedit read before retrying", errStale, p)
				return record(t, a.who, "stale", p)
			}
		}
		if e := record(t, a.who, "claim", strings.Join(ps, " ")); e != nil {
			return e
		}
		var gen int64
		if e := t.QueryRow("SELECT last_insert_rowid()").Scan(&gen); e != nil {
			return e
		}
		until := now() + int64(a.cfg.Lease)*1000
		for _, p := range ps {
			// Reacquiring a file supersedes an undelivered expiry warning.
			if _, e := t.Exec("DELETE FROM notices WHERE owner=? AND msg=?", a.who, expiredNotice(p)); e != nil {
				return e
			}
			if _, e := t.Exec("INSERT INTO leases VALUES(?,?,?,?,?) ON CONFLICT(file) DO UPDATE SET until=excluded.until",
				p, a.who, stamps[p], until, gen); e != nil {
				return e
			}
			if call != "" {
				if _, e := t.Exec("INSERT OR REPLACE INTO hooks SELECT ?,file,owner,gen FROM leases WHERE file=?", call, p); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return conflict
}

type CheckInfo struct {
	ID                   int
	Profile, State, Note string
}

type Snapshot struct {
	Worker              string
	Claims              []lease
	Checks              []CheckInfo
	Notices, Unverified []string
}

func messages(t *sql.Tx, owner string, consume bool) ([]string, error) {
	rows, e := t.Query("SELECT id,msg FROM notices WHERE owner=? ORDER BY id LIMIT 8", owner)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var last int64
	out := []string{}
	for rows.Next() {
		var s string
		if e = rows.Scan(&last, &s); e != nil {
			return nil, e
		}
		out = append(out, s)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if consume && last > 0 {
		_, e = t.Exec("DELETE FROM notices WHERE owner=? AND id<=?", owner, last)
	}
	return out, e
}

func (a *App) status(args []string) error {
	mine := slices.Contains(args, "--mine")
	if mine && a.who == "" {
		return errors.New("--mine requires a worker identity")
	}
	s := Snapshot{Worker: a.who, Checks: []CheckInfo{}, Unverified: []string{}}
	err := a.tx(func(t *sql.Tx) error {
		if e := a.sweep(t); e != nil {
			return e
		}
		var e error
		s.Claims, e = leases(t, "(?=0 OR owner=?)", mine, a.who)
		if e != nil {
			return e
		}
		s.Notices, e = messages(t, a.who, true)
		if e != nil {
			return e
		}
		rows, e := t.Query("SELECT file FROM dirty WHERE ?=0 OR owner=? ORDER BY file", mine, a.who)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if e = rows.Scan(&p); e != nil {
				return e
			}
			s.Unverified = append(s.Unverified, p)
		}
		if e = rows.Err(); e != nil {
			return e
		}
		rows, e = t.Query(`SELECT id,profile,state,note FROM jobs
   WHERE ?=0 OR id IN (SELECT job FROM requests WHERE owner=?)
   ORDER BY state IN ('running','queued') DESC,id DESC LIMIT 12`, mine, a.who)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var c CheckInfo
			if e = rows.Scan(&c.ID, &c.Profile, &c.State, &c.Note); e != nil {
				return e
			}
			s.Checks = append(s.Checks, c)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	if slices.Contains(args, "--json") {
		return output(s)
	}
	fmt.Printf("coedit  %s  %d claims  %d unverified files\n", first(s.Worker, "observer"), len(s.Claims), len(s.Unverified))
	for _, l := range s.Claims {
		fmt.Printf("  %-14s %4ds  %s\n", l.Owner, (l.Until-now())/1000, l.File)
	}
	for _, m := range s.Notices {
		// A just-completed check is already visible below. Keep older notices
		// if the check has fallen out of the recent list.
		if slices.ContainsFunc(s.Checks, func(j CheckInfo) bool {
			return m == fmt.Sprintf("#%d %s %s %s", j.ID, j.Profile, j.State, j.Note)
		}) {
			continue
		}
		fmt.Println("!", m)
	}
	for _, p := range s.Unverified {
		fmt.Println("?", p)
	}
	for _, j := range s.Checks {
		fmt.Printf("#%d %-10s %-12s %s\n", j.ID, j.State, j.Profile, j.Note)
	}
	return nil
}
