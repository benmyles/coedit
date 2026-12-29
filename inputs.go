package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type patterns func(string) bool

func (ps patterns) matches(file string) bool {
	return ps == nil || file == "coedit.toml" || ps(file)
}

func compilePatterns(globs []string) (patterns, error) {
	var res []*regexp.Regexp
	for _, g := range globs {
		if !filepath.IsLocal(g) || g == "" {
			return nil, fmt.Errorf("invalid relative glob %q", g)
		}
		var b strings.Builder
		b.WriteString("^")
		for len(g) > 0 {
			switch {
			case strings.HasPrefix(g, "**/"):
				b.WriteString("(.*/)?")
				g = g[3:]
			case strings.HasPrefix(g, "**"):
				b.WriteString(".*")
				g = g[2:]
			case g[0] == '*':
				b.WriteString("[^/]*")
				g = g[1:]
			case g[0] == '?':
				b.WriteString("[^/]")
				g = g[1:]
			default:
				idx := strings.IndexAny(g, "*?")
				if idx < 0 {
					idx = len(g)
				}
				b.WriteString(regexp.QuoteMeta(g[:idx]))
				g = g[idx:]
			}
		}
		pat, e := regexp.Compile(b.String() + "$")
		if e != nil {
			return nil, e
		}
		res = append(res, pat)
	}
	if len(res) == 0 {
		return nil, nil
	}
	return func(file string) bool {
		for _, re := range res {
			if re.MatchString(file) {
				return true
			}
		}
		return false
	}, nil
}

// Explicit inputs opt into every matching path, even generated files.
// Outside Git the unscoped profile keeps its original whole-tree behavior.
func (a *App) gitDefaults(p Profile) bool {
	if len(p.Inputs) > 0 {
		return false
	}
	for dir := a.root; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			_, err = exec.LookPath("git")
			return err == nil
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// Git knows about nested ignores, negations and tracked exceptions. Use a
// directory listing for the walk, and batch exact paths for claims, writes
// and dirty records (which can refer to files that don't exist yet).
func (a *App) inputFilter(p Profile, walk bool, paths []string) (patterns, error) {
	if (!walk && len(paths) == 0) || !a.gitDefaults(p) {
		return compilePatterns(p.Inputs)
	}
	var cmd *exec.Cmd
	if walk {
		cmd = exec.Command("git", "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--", ".")
	} else {
		cmd = exec.Command("git", "check-ignore", "-z", "--stdin")
		cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	}
	cmd.Dir = a.root
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if !walk && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("reading Git ignore rules: %w", err)
	}
	ignored := map[string]bool{}
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			ignored[name] = true
		}
	}
	return func(name string) bool { return !ignored[name] }, nil
}

type inputTree struct {
	stamp string
	files map[string]string
}

// A path discovered by WalkDir that disappears before hashing is evidence
// of concurrent edits. Never accept a digest built from a partial listing.
func inputStamp(path, rel string, d fs.DirEntry) (string, error) {
	var stamp string
	var err error
	switch {
	case d.Type()&os.ModeSymlink != 0:
		var dest string
		dest, err = os.Readlink(path)
		stamp = "link:" + dest
	case d.Type().IsRegular():
		stamp, err = fingerprint(path)
	default:
		return "", nil
	}
	if stamp == "-" || errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: input disappeared: %s", errStale, rel)
	}
	return stamp, err
}

func (a *App) scan(p Profile) (inputTree, error) {
	s := inputTree{files: make(map[string]string)}
	match, err := a.inputFilter(p, true, nil)
	if err != nil {
		return s, err
	}
	// Avoid entering e.g. target/ at all for inputs=["src/**"].
	var prefixes []string
	for _, g := range p.Inputs {
		if i := strings.IndexAny(g, "*?"); i >= 0 {
			g = g[:i]
		}
		prefixes = append(prefixes, g)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q\x00%q\x00", p.Command, p.Inputs)
	err = filepath.WalkDir(a.root, func(path string, d fs.DirEntry, err error) error {
		rel := filepath.ToSlash(strings.TrimPrefix(path, a.root+string(os.PathSeparator)))
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: input disappeared: %s", errStale, rel)
		}
		if err != nil {
			return err
		}
		if path == a.root {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			dir := rel + "/"
			if len(prefixes) == 0 {
				if !match.matches(dir) {
					return filepath.SkipDir
				}
				return nil
			}
			for _, pre := range prefixes {
				if strings.HasPrefix(pre, dir) || strings.HasPrefix(dir, pre) {
					return nil
				}
			}
			return filepath.SkipDir
		}
		if !match.matches(rel) {
			return nil
		}
		stamp, err := inputStamp(path, rel, d)
		if err != nil || stamp == "" {
			return err
		}
		s.files[rel] = stamp
		fmt.Fprintf(h, "%s\x00%s\n", rel, stamp)
		return nil
	})
	if err == nil {
		s.stamp = fmt.Sprintf("%x", h.Sum(nil))
	}
	return s, err
}

func (s inputTree) changes(after inputTree) map[string]bool {
	changed := map[string]bool{}
	for name, stamp := range s.files {
		if after.files[name] != stamp {
			changed[name] = true
		}
	}
	for name := range after.files {
		if _, ok := s.files[name]; !ok {
			changed[name] = true
		}
	}
	return changed
}

func changedPaths(changed map[string]bool) string {
	var names []string
	for f := range changed {
		names = append(names, f)
	}
	slices.Sort(names)
	if len(names) > 6 {
		names = append(names[:6], fmt.Sprintf("+%d more", len(names)-6))
	}
	return strings.Join(names, ", ")
}
