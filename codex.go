package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A linked Git checkout has a .git file whose per-worktree directory
// points at the common Git directory. A submodule can have a .git file
// too, so the file alone is not enough.
func linkedWorktree(root string) bool {
	for dir := root; ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, ".git")
		if info, e := os.Stat(path); e == nil {
			if !info.Mode().IsRegular() || info.Size() > 8192 {
				return false
			}
			raw, e := os.ReadFile(path)
			if e != nil {
				return false
			}
			gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
			if !ok {
				return false
			}
			gitdir = strings.TrimSpace(gitdir)
			if !filepath.IsAbs(gitdir) {
				gitdir = filepath.Join(dir, gitdir)
			}
			_, e = os.Stat(filepath.Join(gitdir, "commondir"))
			return e == nil
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

// A linked checkout can resolve project hooks in the main checkout.
// Register only Coedit's own handlers on this process.
// TOML basic strings use the same escaping as JSON for these values.
func worktreeHooks() ([]string, error) {
	command, err := hookCommand("codex")
	if err != nil {
		return nil, err
	}
	quoted, _ := json.Marshal(command)
	matcher, _ := json.Marshal(hosts["codex"].matcher)
	var flags []string
	for _, event := range []string{"PreToolUse", "PostToolUse", "SubagentStop"} {
		prefix := ""
		if event != "SubagentStop" {
			prefix = "matcher=" + string(matcher) + ","
		}
		setting := fmt.Sprintf(`hooks.%s=[{%shooks=[{type="command",command=%s,timeout=10}]}]`, event, prefix, quoted)
		flags = append(flags, "-c", setting)
	}
	return flags, nil
}
