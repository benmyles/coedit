package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

func (a *App) doctor() error {
	fmt.Println("checkout", a.root, "\nstate", a.state, "\nworker", first(a.who, "unknown, use --as NAME"), "\nlease", a.cfg.Lease, "seconds")
	if len(a.cfg.Checks) == 0 {
		fmt.Println("No checks configured. Set [checks.all] and its command in coedit.toml so the lead can run checks.")
	}
	for n := range a.cfg.Checks {
		fmt.Println("check", n)
	}
	for _, name := range hostOrder {
		h := hosts[name]
		state := "missing"
		path := h.config
		b, err := os.ReadFile(filepath.Join(a.root, path))
		if name == "droid" && os.IsNotExist(err) {
			for _, fallback := range []string{".factory/hooks/hooks.json", ".factory/settings.json"} {
				b, err = os.ReadFile(filepath.Join(a.root, fallback))
				if !os.IsNotExist(err) {
					path = fallback
					break
				}
			}
		}
		if err == nil {
			state = "other settings"
			if !json.Valid(b) {
				state = "invalid JSON"
			} else {
				if path == ".factory/settings.json" {
					var settings rawObject
					if json.Unmarshal(b, &settings) == nil {
						b = settings["hooks"]
					}
				}
				if hasCommand(b, name) {
					state = "configured"
				}
			}
		} else if !os.IsNotExist(err) {
			state = "unreadable"
		}
		if name == "codex" && linkedWorktree(a.root) {
			state, path = "via launcher", "session flags"
		}
		var n int
		if err = a.db.QueryRow("SELECT COUNT(*) FROM history WHERE action LIKE 'hook:%' AND detail LIKE ?", name+":%").Scan(&n); err != nil {
			return err
		}
		fmt.Printf("%-7s %-16s %-24s %d hook calls observed\n", name, state, path, n)
	}
	fmt.Println("Confirm project trust and hook delivery in the runner. Counts include earlier runs.")
	fmt.Println("Shell writes need explicit file claims. Check metadata lives beside each log at <log>.json.")
	return nil
}

func hasCommand(data []byte, name string) bool {
	expected, err := hookCommand(name)
	if err != nil {
		return false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	if name != "droid" {
		wrapper := "hooks"
		if name == "agy" {
			wrapper = "coedit"
		}
		inner := doc[wrapper]
		doc = nil
		if json.Unmarshal(inner, &doc) != nil {
			return false
		}
	}
	for _, kind := range []string{"PreToolUse", "PostToolUse"} {
		var groups []struct{ Hooks []struct{ Command string } }
		if json.Unmarshal(doc[kind], &groups) != nil {
			return false
		}
		found := false
		for _, group := range groups {
			for _, h := range group.Hooks {
				if h.Command == expected {
					found = true
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func hook(host ...string) error {
	ev, e := decodeEvent(os.Stdin, first(host...))
	if e != nil {
		return e
	}
	a, e := openApp(first(ev.Cwd, "."), "")
	if e != nil {
		return e
	}
	defer a.db.Close()
	if e = a.bind(ev); e != nil {
		return e
	}
	if a.who == "" {
		return ev.reply(nil, nil)
	}
	if ev.Name == "SessionEnd" || ev.Name == "SubagentStop" || (ev.host == "agy" && ev.Name == "Stop") {
		if e = a.release(); e != nil {
			return e
		}
		return ev.reply(nil, nil)
	}
	// Check every managed path in a patch even if another target is out of scope.
	var ps []string
	for _, file := range ev.files() {
		if p, err := a.path(file); err == nil && !slices.Contains(ps, p) {
			ps = append(ps, p)
		}
	}
	if ev.Name == "PreToolUse" && len(ps) > 0 && !ev.read() {
		return ev.reply(a.reserve(ps, ev.callID()), nil)
	}
	if ev.Name == "PostToolUse" && ev.Error == "" {
		for _, p := range ps {
			stamp, err := fingerprint(filepath.Join(a.root, p))
			if err != nil {
				continue
			}
			if ev.read() {
				e = a.observe(p, stamp)
			} else {
				e = a.afterWrite(p, ev.callID(), stamp)
			}
			if e != nil {
				return e
			}
		}
	}
	// Antigravity's post-tool response can replace the tool result. Deliver
	// notices separately on the next invocation so the result stays untouched.
	var notices []string
	if (ev.host == "agy" && ev.Name == "PreInvocation") || (ev.host != "agy" && ev.Name == "PostToolUse") {
		e = a.tx(func(t *sql.Tx) error {
			var err error
			notices, err = a.hookNotices(t)
			return err
		})
		if e != nil {
			return e
		}
	}
	return ev.reply(nil, notices)
}

func (a *App) afterWrite(p, id, stamp string) error {
	return a.tx(func(t *sql.Tx) error {
		r, e := t.Exec(`UPDATE leases SET until=? WHERE owner=? AND file=? AND gen IN
            (SELECT gen FROM hooks WHERE id=? AND owner=? AND file=?)`,
			now()+int64(a.cfg.Lease)*1000, a.who, p, id, a.who, p)
		if e != nil {
			return e
		}
		if n, _ := r.RowsAffected(); n == 1 {
			if _, e = t.Exec("INSERT OR REPLACE INTO observations VALUES(?,?,?)", a.who, p, stamp); e != nil {
				return e
			}
		}
		_, e = t.Exec("DELETE FROM hooks WHERE id=? AND owner=? AND file=?", id, a.who, p)
		return e
	})
}
