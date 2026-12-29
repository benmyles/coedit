package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type job struct {
	id       int64
	name     string
	attempt  int
	final    bool
	expected string
	shared   []job
	seq      int64
}

func (a *App) logPath(id int64, attempt int) string {
	return filepath.Join(a.state, fmt.Sprintf("check-%d-%d.log", id, attempt))
}

// Limit background waiters as well as active checks. A foreground waiter
// may release queue.lock as soon as its own job finishes.
func (a *App) backgroundLock() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(a.state, "background.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

func (a *App) drain(until int64) error {
	var gate *os.File
	if until == 0 {
		var err error
		gate, err = a.backgroundLock()
		if err != nil || gate == nil {
			return err
		}
		defer gate.Close()
	}
	lock, e := os.OpenFile(filepath.Join(a.state, "queue.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	nextNotice := time.Now().Add(2 * time.Second)
	report := func() {
		if until != 0 && time.Now().After(nextNotice) {
			if summary := a.waitSummary(until); summary != "" {
				fmt.Fprintf(os.Stderr, "#%d %s\n", until, summary)
			}
			nextNotice = time.Now().Add(20 * time.Second)
		}
	}
	for {
		e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e == nil {
			break
		}
		if !errors.Is(e, syscall.EWOULDBLOCK) {
			return e
		}
		if until != 0 {
			var active bool
			if e = a.db.QueryRow("SELECT state IN ('running','queued') FROM jobs WHERE id=?", until).Scan(&active); e != nil {
				return e
			}
			if !active {
				return nil
			}
		}
		report()
		time.Sleep(100 * time.Millisecond)
	}
	if _, e = a.db.Exec("UPDATE jobs SET state='queued' WHERE state='running'"); e != nil {
		return e
	}
	start := now()
	for {
		if until != 0 {
			var active bool
			if e = a.db.QueryRow("SELECT state IN ('running','queued') FROM jobs WHERE id=?", until).Scan(&active); e != nil {
				return e
			}
			if !active {
				return nil
			}
		}
		if e = a.reloadConfig(); e != nil {
			return e
		}
		var j job
		var blockers string
		var available, exists bool
		e = a.tx(func(t *sql.Tx) error {
			if e := a.sweep(t); e != nil {
				return e
			}
			ls, e := leases(t, "1")
			if e != nil {
				return e
			}
			rows, e := t.Query("SELECT id,profile,attempt,final,stamp FROM jobs WHERE state='queued' ORDER BY id")
			if e != nil {
				return e
			}
			for rows.Next() {
				exists = true
				if e = rows.Scan(&j.id, &j.name, &j.attempt, &j.final, &j.expected); e != nil {
					rows.Close()
					return e
				}
				// A changed configuration invalidates earlier requests, even if
				// the replacement profile happens to have the same name.
				if config, _, ok := strings.Cut(j.expected, ":"); ok && config != a.configHash {
					available = true
					break
				}
				blockers, e = a.blockers(a.cfg.Checks[j.name], ls, j.final)
				if e != nil {
					rows.Close()
					return e
				}
				available = blockers == ""
				if available {
					break
				}
			}
			if e = rows.Close(); e != nil {
				return e
			}
			if !exists && gate != nil {
				// Unlock before the enqueue transaction can resume, so a new
				// request cannot miss both this runner and its replacement.
				return syscall.Flock(int(gate.Fd()), syscall.LOCK_UN)
			}
			if !available {
				return nil
			}
			return a.startJob(t, &j)
		})
		if e != nil || !exists {
			return e
		}
		if !available {
			report()
			if now()-start > int64(a.cfg.Lease+10)*1000 {
				if e = a.complete(j, "stale", "blocked by active writes: "+blockers); e != nil {
					return e
				}
				if j.final {
					os.Remove(a.finalInputs(j.id))
				}
				start = now()
			} else {
				time.Sleep(200 * time.Millisecond)
			}
			continue
		}
		if e = a.execute(j); e != nil {
			return e
		}
		start = now()
	}
}

// A request for newer inputs can arrive while a first attempt runs.
// When it converges with a retry, execute once and keep both receipts.
func (a *App) startJob(t *sql.Tx, j *job) error {
	if !j.final && strings.HasPrefix(j.expected, a.configHash+":") {
		rows, e := t.Query("SELECT id,attempt FROM jobs WHERE state='queued' AND profile=? AND final=0 AND id<>? AND instr(stamp,?)=1", j.name, j.id, a.configHash+":")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			other := job{name: j.name}
			if e = rows.Scan(&other.id, &other.attempt); e != nil {
				return e
			}
			j.shared = append(j.shared, other)
		}
		if e = rows.Err(); e != nil {
			return e
		}
	}
	for _, member := range j.members() {
		if _, err := t.Exec("UPDATE jobs SET state='running' WHERE id=?", member.id); err != nil {
			return err
		}
	}
	return t.QueryRow("SELECT coalesce(max(id),0) FROM history").Scan(&j.seq)
}

func (j job) members() []job { return append([]job{j}, j.shared...) }
