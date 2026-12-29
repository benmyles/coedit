package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const hookBudget = 180
const expiredPrefix = "Claim expired for "
const expiredAdvice = ". Re-read and reclaim before editing."

func expiredNotice(file string) string {
	return expiredPrefix + file + expiredAdvice
}

var jobNotice = regexp.MustCompile(`^#[0-9]+ [^ ]+ (passed|failed|stale)\b`)

func compactNotice(s string) string {
	// A full log path and command record remain available via status.
	if result := jobNotice.FindString(s); result != "" {
		s = result
		if !strings.HasSuffix(result, "passed") {
			s += ". See coedit status."
		}
	}
	s = strings.Map(func(c rune) rune {
		if unsafeInHint(c) {
			return ' '
		}
		return c
	}, s)
	r := []rune(s)
	if len(r) > hookBudget {
		s = string(r[:hookBudget-1]) + "…"
	}
	return s
}

// Keep pending warnings separate until delivery so a renewal cancels
// only its own warning. Group adjacent expirations within the line budget.
func (a *App) takeNotice(t *sql.Tx) (string, error) {
	pending, err := messages(t, a.who, false)
	if err != nil || len(pending) == 0 {
		return "", err
	}
	line := pending[0]
	take := 1
	if strings.HasPrefix(line, expiredPrefix) && strings.HasSuffix(line, expiredAdvice) {
		for _, next := range pending[1:] {
			if !strings.HasPrefix(next, expiredPrefix) || !strings.HasSuffix(next, expiredAdvice) {
				break
			}
			combined := strings.TrimSuffix(line, expiredAdvice) + ", " + strings.TrimPrefix(next, expiredPrefix)
			if len([]rune(combined)) > hookBudget {
				break
			}
			line = combined
			take++
		}
	}
	for _, msg := range pending[:take] {
		if _, err := t.Exec("DELETE FROM notices WHERE owner=? AND msg=?", a.who, msg); err != nil {
			return "", err
		}
	}
	return compactNotice(line), nil
}

func (a *App) renewalHint(due []lease, seconds int64) (string, error) {
	when := fmt.Sprintf("Claim expires in %ds.", seconds)
	if len(due) > 1 {
		when = fmt.Sprintf("%d claims near expiry (first in %ds).", len(due), seconds)
	}
	base := "coedit --as " + a.who
	command := when + " Renew with " + base + " claim --"
	fallback := when + " Run " + base + " status --mine, then renew active files or release."
	if len([]rune(fallback)) > hookBudget {
		fallback = when + " Check your claims, then renew active files or release."
	}
	end := " or release all with " + base + " release"
	for _, l := range due {
		path, err := filepath.Rel(a.cwd, filepath.Join(a.root, l.File))
		if err != nil {
			return "", err
		}
		command += " '" + strings.ReplaceAll(path, "'", "'\\''") + "'"
		if len([]rune(command+end)) > hookBudget || strings.IndexFunc(path, unsafeInHint) >= 0 {
			return fallback, nil
		}
	}
	return command + end, nil
}

func unsafeInHint(c rune) bool {
	return unicode.IsControl(c) || unicode.In(c, unicode.Cf, unicode.Zl, unicode.Zp)
}

// Send at most one actionable line per tool boundary. Keep other events
// queued. Use live reservations for reminders so a release cancels them.
func (a *App) hookNotices(t *sql.Tx) ([]string, error) {
	if err := a.sweep(t); err != nil {
		return nil, err
	}
	msg, err := a.takeNotice(t)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return []string{msg}, nil
	}
	held, err := leases(t, "owner=?", a.who)
	if err != nil || len(held) == 0 {
		return nil, err
	}
	at := now()
	window := min(int64(a.cfg.Lease)*1000/3, 60000)
	// Each cause is sent once, with an additional per-topic cooldown for
	// bursts of related claims. This never changes a file's expiry.
	offer := func(topic, key, line string) ([]string, error) {
		r, e := t.Exec(`INSERT INTO nudges VALUES(?,?,?,?)
            ON CONFLICT(owner,topic) DO UPDATE SET last=excluded.last,sent=excluded.sent
            WHERE last<>excluded.last AND sent<=?`, a.who, topic, key, at, at-window)
		if e != nil {
			return nil, e
		}
		n, e := r.RowsAffected()
		if e != nil || n == 0 {
			return nil, e
		}
		return []string{compactNotice(line)}, nil
	}
	base := "coedit --as " + a.who
	var file, waiter string
	var gen int64
	err = t.QueryRow(`SELECT l.file,l.gen,w.owner FROM leases l JOIN waiting w ON l.file=w.file
        WHERE l.owner=? ORDER BY w.rowid LIMIT 1`, a.who).Scan(&file, &gen, &waiter)
	if err == nil {
		line := fmt.Sprintf("%s waiting on %s. When ready, run %s release", waiter, file, base)
		if m, e := offer("waiting", fmt.Sprint(gen, "/", waiter, "/", file), line); m != nil || e != nil {
			return m, e
		}
	} else if err != sql.ErrNoRows {
		return nil, err
	}

	earliest := held[0]
	var due []lease
	for _, l := range held {
		if l.Until-at <= window {
			due = append(due, l)
		}
		if l.Until < earliest.Until {
			earliest = l
		}
	}
	if len(due) > 0 {
		line, e := a.renewalHint(due, max(int64(1), (earliest.Until-at+999)/1000))
		if e != nil {
			return nil, e
		}
		if m, e := offer("expiry", fmt.Sprint(earliest.Gen, "/", earliest.Until), line); m != nil || e != nil {
			return m, e
		}
	}
	job, profile, path, err := a.blockedCheck(t, held)
	if err != nil || job == 0 {
		return nil, err
	}
	line := fmt.Sprintf("#%d %s waiting on %s. When ready, run %s release", job, profile, path, base)
	return offer("check", fmt.Sprint(job), line)
}

func (a *App) blockedCheck(t *sql.Tx, held []lease) (int64, string, string, error) {
	rows, err := t.Query("SELECT id,profile,final FROM jobs WHERE state='queued' ORDER BY id")
	if err != nil {
		return 0, "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var profile string
		var final bool
		if e := rows.Scan(&id, &profile, &final); e != nil {
			return 0, "", "", e
		}
		p, ok := a.cfg.Checks[profile]
		if !ok {
			continue
		}
		var paths []string
		for _, l := range held {
			paths = append(paths, l.File)
		}
		ps, e := a.inputFilter(p, false, paths)
		if e != nil {
			return 0, "", "", e
		}
		for _, l := range held {
			if final || ps.matches(l.File) {
				return id, profile, l.File, nil
			}
		}
	}
	return 0, "", "", rows.Err()
}
