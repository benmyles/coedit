package main

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
	_ "github.com/mattn/go-sqlite3"
)

type Profile struct {
	Command []string
	Inputs  []string
	Timeout int
}

type Config struct {
	Lease  int `toml:"lease_seconds"`
	Checks map[string]Profile
}

type App struct {
	db                    *sql.DB
	root, cwd, state, who string
	cfg                   Config
	configHash            string
}

var valid = regexp.MustCompile(`^[a-zA-Z0-9_./:@+-]{1,150}$`)

func (a *App) reloadConfig() error {
	data, e := os.ReadFile(filepath.Join(a.root, "coedit.toml"))
	if e != nil {
		return e
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	if sum == a.configHash {
		return nil
	}
	cfg := Config{Lease: 180}
	meta, e := toml.Decode(string(data), &cfg)
	if e != nil {
		return e
	}
	if keys := meta.Undecoded(); len(keys) > 0 {
		return fmt.Errorf("unrecognized coedit settings: %v", keys)
	}
	if cfg.Lease < 1 || cfg.Lease > 86400 {
		return errors.New("lease_seconds must be 1..86400")
	}
	for n, c := range cfg.Checks {
		if !valid.MatchString(n) || len(c.Command) == 0 || c.Command[0] == "" || c.Timeout < 0 || c.Timeout > 86400 {
			return fmt.Errorf("invalid check profile %q", n)
		}
		if _, e = compilePatterns(c.Inputs); e != nil {
			return e
		}
	}
	a.cfg, a.configHash = cfg, sum
	return nil
}

func openApp(cwd, who string) (*App, error) {
	p, e := filepath.Abs(cwd)
	if e != nil {
		return nil, e
	}
	p, e = filepath.EvalSymlinks(p)
	if e != nil {
		return nil, e
	}
	a := &App{cwd: p, who: who}
	for {
		if _, err := os.Stat(filepath.Join(p, "coedit.toml")); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		q := filepath.Dir(p)
		if q == p {
			return nil, errors.New("no coedit.toml found, run coedit init in the project root")
		}
		p = q
	}
	a.root = p
	if e = a.reloadConfig(); e != nil {
		return nil, e
	}
	home := os.Getenv("COEDIT_STATE_DIR")
	if home == "" {
		// A compiler may need a private XDG_CACHE_HOME in its sandbox.
		// Changing that must never move file ownership or split the queue.
		home, e = os.UserHomeDir()
		if e != nil {
			return nil, e
		}
		home = filepath.Join(home, ".cache", "coedit")
	}
	if !filepath.IsAbs(home) {
		return nil, errors.New("COEDIT_STATE_DIR must be absolute")
	}
	a.state, e = resolvePath(filepath.Join(home, fmt.Sprintf("%x", sha256.Sum256([]byte(p)))))
	if e != nil {
		return nil, e
	}
	if rel, err := filepath.Rel(p, a.state); err != nil || filepath.IsLocal(rel) {
		return nil, errors.New("keep COEDIT_STATE_DIR outside the checkout")
	}
	if e = os.MkdirAll(a.state, 0700); e != nil {
		return nil, e
	}
	uri := url.URL{Scheme: "file", Path: filepath.Join(a.state, "state.sqlite")}
	a.db, e = sql.Open("sqlite3", uri.String()+"?_busy_timeout=8000&_txlock=immediate&_foreign_keys=on")
	if e != nil {
		return nil, e
	}
	a.db.SetMaxOpenConns(1)
	if _, e = a.db.Exec(schema); e != nil {
		a.db.Close()
		return nil, e
	}
	return a, nil
}

// resolvePath follows existing parents even when adding a directory or file.
func resolvePath(p string) (string, error) {
	p = filepath.Clean(p)
	var suffix string
	for {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(p), suffix)
		p = filepath.Dir(p)
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, suffix), nil
}

func (a *App) path(name string) (string, error) {
	p := name
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.cwd, p)
	}
	file, err := resolvePath(p)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(a.root, file)
	if err != nil || rel == "." || !filepath.IsLocal(rel) || rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return "", fmt.Errorf("outside checkout or reserved: %q", name)
	}
	if info, e := os.Stat(file); e == nil && !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected a file: %q", name)
	}
	return filepath.ToSlash(rel), nil
}

func (a *App) paths(args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, errors.New("specify at least one file")
	}
	var paths []string
	for _, arg := range args {
		p, e := a.path(arg)
		if e != nil {
			return nil, e
		}
		paths = append(paths, p)
	}
	return paths, nil
}

func fingerprint(path string) (string, error) {
	f, e := os.Open(path)
	if errors.Is(e, os.ErrNotExist) {
		return "-", nil
	}
	if e != nil {
		return "", e
	}
	defer f.Close()
	inf, e := f.Stat()
	if e != nil {
		return "", e
	}
	if !inf.Mode().IsRegular() {
		return "", fmt.Errorf("cannot hash %s", path)
	}
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
