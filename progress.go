package main

import (
	"database/sql"
	"strings"
)

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func fileList(q queryer, query string, args ...any) ([]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		files = append(files, name)
	}
	return files, rows.Err()
}

func (a *App) blockers(p Profile, ls []lease, all bool) (string, error) {
	var paths []string
	for _, l := range ls {
		paths = append(paths, l.File)
	}
	var ps patterns
	if !all {
		var err error
		ps, err = a.inputFilter(p, false, paths)
		if err != nil {
			return "", err
		}
	}
	var files []string
	for _, l := range ls {
		if !ps.matches(l.File) {
			continue
		}
		if len(files) == 6 {
			files = append(files, "…")
			break
		}
		files = append(files, l.File+" ("+l.Owner+")")
	}
	return strings.Join(files, ", "), nil
}

func (a *App) describe(query string, p Profile, all bool, args ...any) string {
	rows, err := a.db.Query(query, args...)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var ls []lease
	for rows.Next() {
		var l lease
		if rows.Scan(&l.File, &l.Owner) != nil {
			return ""
		}
		ls = append(ls, l)
	}
	msg, _ := a.blockers(p, ls, all)
	return msg
}

func (a *App) waitSummary(id int64) string {
	var profile, state string
	var final bool
	if a.db.QueryRow("SELECT profile,state,final FROM jobs WHERE id=?", id).Scan(&profile, &state, &final) != nil {
		return ""
	}
	if state == "running" {
		return "running " + profile
	}
	if state != "queued" {
		return ""
	}
	files := a.describe("SELECT file,owner FROM leases WHERE until>? ORDER BY owner,file", a.cfg.Checks[profile], final, now())
	if files != "" {
		return "waiting for edits to " + files
	}
	return "queued for verification"
}

func (a *App) editsSince(seq int64, p Profile) string {
	return a.describe("SELECT DISTINCT detail,owner FROM history WHERE id>? AND action='write' ORDER BY detail,owner", p, false, seq)
}
