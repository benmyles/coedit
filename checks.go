package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func (a *App) check(args []string) error {
	var name string
	final := slices.Contains(args, "--final")
	wait := final || slices.Contains(args, "--wait")
	for _, v := range args {
		if v == "--wait" || v == "--final" {
			continue
		}
		if name != "" || strings.HasPrefix(v, "-") {
			return errors.New("use check PROFILE [--wait] [--final]")
		}
		name = v
	}
	p, ok := a.cfg.Checks[name]
	if !ok {
		return fmt.Errorf("unknown check %q in coedit.toml", name)
	}
	// Queue against a specific configuration. Only final checks and
	// candidates for joining a running check need a tree scan at submission.
	prefix := a.configHash + ":"
	stamp := prefix
	var running bool
	e := a.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE profile=? AND final=? AND state='running')", name, final).Scan(&running)
	if e != nil {
		return e
	}
	var finalInputs []byte
	if final || running {
		tree, err := a.scan(p)
		if err != nil && (final || !errors.Is(err, errStale)) {
			return err
		}
		stamp += tree.stamp
		if final {
			finalInputs, err = json.Marshal(tree.files)
			if err != nil {
				return err
			}
		}
	}
	var id, requested int64
	var joined bool
	var blocked error
	e = a.tx(func(t *sql.Tx) error {
		if e := a.sweep(t); e != nil {
			return e
		}
		if e := a.drop(t); e != nil {
			return e
		}
		if final {
			ls, e := leases(t, "1")
			if e != nil {
				return e
			}
			if len(ls) > 0 {
				// End our own edits even if another writer has not finished.
				blocked = fmt.Errorf("%w: final check deferred while %s edits %s", errBusy, ls[0].Owner, ls[0].File)
				return nil
			}
		}
		// A normal queued job reads the latest tree when it starts. While
		// writers hold leases, many different enqueue stamps can converge
		// on that same tree. Never merge distinct running or final stamps.
		e := t.QueryRow(`SELECT id FROM jobs WHERE profile=? AND final=?
			AND ((state IN ('running','queued') AND stamp=?) OR
			     (state='queued' AND final=0 AND instr(stamp,?)=1))
			ORDER BY (state='running') DESC, id LIMIT 1`, name, final, stamp, prefix).Scan(&id)
		joined = e == nil
		if e == sql.ErrNoRows {
			r, e := t.Exec("INSERT INTO jobs(profile,stamp,state,final,attempt) VALUES(?,?,'queued',?,0)", name, stamp, final)
			if e != nil {
				return e
			}
			id, e = r.LastInsertId()
			if e != nil {
				return e
			}
			if final {
				// A different process may dequeue this final check. Retain
				// hashes just until it can explain any pre-start changes.
				if e = os.WriteFile(a.finalInputs(id), finalInputs, 0600); e != nil {
					return e
				}
			}
		} else if e != nil {
			return e
		}
		if _, e = t.Exec("INSERT OR IGNORE INTO requests VALUES(?,?)", id, a.who); e != nil {
			return e
		}
		if e = record(t, a.who, "check", fmt.Sprintf("#%d %s", id, name)); e != nil {
			return e
		}
		return t.QueryRow("SELECT last_insert_rowid()").Scan(&requested)
	})
	if e != nil {
		return e
	}
	if blocked != nil {
		return blocked
	}
	fmt.Printf("check #%d %s", id, name)
	if joined {
		fmt.Print(" (joined)")
	}
	fmt.Println()
	if wait {
		if e = a.drain(id); e != nil {
			return e
		}
		var state, note string
		var attempt, subscribers int
		if e = a.db.QueryRow(`SELECT state,note,attempt,(SELECT count(*) FROM requests WHERE job=jobs.id)
			FROM jobs WHERE id=?`, id).Scan(&state, &note, &attempt, &subscribers); e != nil {
			return e
		}
		fmt.Printf("#%d %s %s\n", id, state, note)
		if subscribers > 1 {
			fmt.Fprintf(os.Stderr, "#%d shared by %d workers. One result covers the profile at execution time.\n", id, subscribers)
		}
		if changed := a.editsSince(requested, p); changed != "" {
			fmt.Fprintf(os.Stderr, "#%d edits observed since your request: %s\n", id, changed)
		}
		if final {
			if e = a.coverage(os.Stdout, p); e != nil {
				return e
			}
		}
		if state != "passed" {
			// Workers need the first actionable error without another tool round trip.
			if state == "failed" {
				log := a.logPath(id, attempt)
				// A retry and a newer request can share a single raw log.
				if _, shared, ok := strings.Cut(note, ", "+a.state+"/"); ok && filepath.Base(shared) == shared && strings.HasPrefix(shared, "check-") && strings.HasSuffix(shared, ".log") {
					log = filepath.Join(a.state, shared)
				}
				if f, err := os.Open(log); err == nil {
					defer f.Close()
					_, _ = io.Copy(os.Stderr, io.LimitReader(f, 4096))
					fmt.Fprintln(os.Stderr)
				}
			}
			return fmt.Errorf("check #%d %s", id, state)
		}
		return nil
	}
	// An existing background runner will see our committed job. A second
	// check in the child covers races between simultaneous launches.
	gate, e := a.backgroundLock()
	if e != nil || gate == nil {
		return e
	}
	gate.Close()
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	log, e := os.OpenFile(filepath.Join(a.state, "runner.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer log.Close()
	cmd := exec.Command(exe, "_drain")
	cmd.Dir = a.root
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if e = cmd.Start(); e != nil {
		return e
	}
	return cmd.Process.Release()
}

// Only report files observed through Coedit. The rest of the working tree
// can include untracked files, build output or changes from external tools.
func (a *App) coverage(out io.Writer, p Profile) error {
	files, err := fileList(a.db, "SELECT file FROM dirty ORDER BY file")
	if err != nil {
		return err
	}
	ps, err := a.inputFilter(p, false, files)
	if err != nil {
		return err
	}
	names := slices.DeleteFunc(files, ps.matches)
	if len(names) > 0 {
		fmt.Fprintf(out, "%d unverified tracked changes outside this profile: %s\n", len(names), strings.Join(names, ", "))
	}
	return nil
}

func (a *App) finalInputs(id int64) string {
	return filepath.Join(a.state, fmt.Sprintf("final-%d.inputs.json", id))
}

func (a *App) execute(j job) error {
	if j.final {
		defer os.Remove(a.finalInputs(j.id))
	}
	if config, digest, ok := strings.Cut(j.expected, ":"); ok {
		if config != a.configHash {
			return a.complete(j, "stale", "configuration changed: coedit.toml")
		}
		j.expected = digest
	}
	p, ok := a.cfg.Checks[j.name]
	if !ok {
		return a.complete(j, "failed", "profile missing")
	}
	before, e := a.scan(p)
	if errors.Is(e, errStale) {
		return a.retry(j, e.Error())
	}
	if e != nil {
		return a.complete(j, "failed", e.Error())
	}
	if actual, err := fingerprint(filepath.Join(a.root, "coedit.toml")); err != nil || actual != a.configHash {
		return a.complete(j, "stale", "configuration changed: coedit.toml")
	}
	stamp := before.stamp
	if j.final && stamp != j.expected {
		note := "inputs changed before the final check started"
		var expected inputTree
		if data, err := os.ReadFile(a.finalInputs(j.id)); err == nil && json.Unmarshal(data, &expected.files) == nil {
			note += ": " + changedPaths(expected.changes(before))
		}
		return a.complete(j, "stale", note)
	}
	var interrupted bool
	if e = a.tx(func(t *sql.Tx) error {
		// A large checkout can take longer to scan than to build. Recheck
		// leases and observed writes before starting the command.
		touched, err := j.touched(t)
		if err != nil {
			return err
		}
		ps, err := a.inputFilter(p, false, touched)
		if err != nil {
			return err
		}
		changed := map[string]bool{}
		for _, f := range touched {
			if ps.matches(f) {
				changed[f] = true
			}
		}
		if len(changed) != 0 {
			interrupted = true
			return a.retryTx(t, j, "inputs changed during scan: "+changedPaths(changed))
		}
		for _, member := range j.members() {
			if _, err := t.Exec("UPDATE jobs SET stamp=? WHERE id=?", a.configHash+":"+stamp, member.id); err != nil {
				return err
			}
		}
		return nil
	}); e != nil || interrupted {
		return e
	}
	path := a.logPath(j.id, j.attempt)
	// Keep command provenance out of stdout. Some profiles emit JSON.
	meta, e := json.MarshalIndent(map[string]any{
		"id": j.id, "attempt": j.attempt, "profile": j.name, "final": j.final,
		"started": time.Now().UTC(), "root": a.root, "command": p.Command,
		"inputs": p.Inputs, "fingerprint": stamp,
	}, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(path+".json", append(meta, '\n'), 0600); e != nil {
		return a.complete(j, "failed", e.Error())
	}
	log, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if e != nil {
		return e
	}
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 600
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Command[0], p.Command[1:]...)
	cmd.Dir = a.root
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	runErr := cmd.Run()
	log.Close()
	after, e := a.scan(p)
	if errors.Is(e, errStale) {
		return a.retry(j, e.Error()+", "+path)
	}
	if e != nil {
		return a.complete(j, "failed", e.Error()+", "+path)
	}
	changed := before.changes(after)
	state, note := "passed", path
	if runErr != nil {
		state = "failed"
		note = fmt.Sprintf("%v, %s", runErr, path)
	}
	if ctx.Err() != nil {
		state = "failed"
		note = "timed out, " + path
	}
	return a.tx(func(t *sql.Tx) error {
		// Include writes restored to their original bytes and newly active
		// leases. Only the declared inputs of this profile can invalidate it.
		touched, e := j.touched(t)
		if e != nil {
			return e
		}
		dirty, e := fileList(t, "SELECT file FROM dirty")
		if e != nil {
			return e
		}
		ps, e := a.inputFilter(p, false, append(touched, dirty...))
		if e != nil {
			return e
		}
		for _, f := range touched {
			if ps.matches(f) {
				changed[f] = true
			}
		}
		if len(changed) > 0 {
			return a.retryTx(t, j, "inputs changed: "+changedPaths(changed)+", "+path)
		}
		if state == "passed" {
			for _, f := range dirty {
				if !ps.matches(f) {
					continue
				}
				if _, e = t.Exec("DELETE FROM dirty WHERE file=?", f); e != nil {
					return e
				}
			}
		}
		return finishJob(t, j, state, note)
	})
}

func (j job) touched(t *sql.Tx) ([]string, error) {
	return fileList(t, `SELECT file FROM leases UNION SELECT detail FROM history WHERE id>? AND action='write'`, j.seq)
}

func (a *App) retry(j job, reason string) error {
	return a.tx(func(t *sql.Tx) error { return a.retryTx(t, j, reason) })
}

func (a *App) retryTx(t *sql.Tx, j job, reason string) error {
	for _, member := range j.members() {
		if member.attempt == 0 && !member.final {
			if err := record(t, "runner", "retry", fmt.Sprintf("#%d %s", member.id, reason)); err != nil {
				return err
			}
			if _, err := t.Exec("UPDATE jobs SET attempt=1,state='queued',stamp=?,note=? WHERE id=?", a.configHash+":", reason, member.id); err != nil {
				return err
			}
		} else if err := receipt(t, member, "stale", reason); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) complete(j job, state, note string) error {
	return a.tx(func(t *sql.Tx) error { return finishJob(t, j, state, note) })
}

func finishJob(t *sql.Tx, j job, state, note string) error {
	for _, member := range j.members() {
		if err := receipt(t, member, state, note); err != nil {
			return err
		}
	}
	return nil
}

func receipt(t *sql.Tx, j job, state, note string) error {
	if _, e := t.Exec("UPDATE jobs SET state=?,note=? WHERE id=?", state, note, j.id); e != nil {
		return e
	}
	msg := fmt.Sprintf("#%d %s %s %s", j.id, j.name, state, note)
	if _, e := t.Exec("INSERT INTO notices(owner,msg) SELECT owner,? FROM requests WHERE job=?", msg, j.id); e != nil {
		return e
	}
	return record(t, "runner", state, msg)
}
