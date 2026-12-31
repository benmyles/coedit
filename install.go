package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed skills/*/SKILL.md skills/coedit-lead/scripts/rex-status.py
var skillFS embed.FS

type host struct {
	config, skills, matcher string
	lifecycle               []string
}

var hostOrder = []string{"codex", "claude", "droid", "agy"}
var hosts = map[string]host{
	"codex":  {".codex/hooks.json", ".agents", "^(apply_patch|Edit|Write|Read|Bash|MultiEdit)$", []string{"SubagentStop"}},
	"claude": {".claude/settings.json", ".claude", "^(Read|Edit|MultiEdit|Write|NotebookEdit|Bash|PowerShell)$", []string{"SubagentStop", "SessionEnd"}},
	"droid":  {".factory/hooks.json", ".factory", "^(Read|Create|Edit|ApplyPatch|Execute)$", []string{"SubagentStop", "SessionEnd"}},
	"agy":    {".agents/hooks.json", ".agents", "^(read_file|write_file|edit_file|run_command|view_file|write_to_file|replace_file_content|multi_replace_file_content)$", []string{"PreInvocation", "Stop"}},
}

func addHosts(dst []string, names string) ([]string, error) {
	for _, name := range strings.Split(names, ",") {
		name = strings.TrimSpace(name)
		if name == "all" {
			dst = slices.Clone(hostOrder)
			continue
		}
		if _, ok := hosts[name]; !ok {
			return nil, fmt.Errorf("unknown host %q (use codex, claude, droid, agy or all)", name)
		}
		if !slices.Contains(dst, name) {
			dst = append(dst, name)
		}
	}
	return dst, nil
}

func hookCommand(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	command := "'" + strings.ReplaceAll(exe, "'", "'\\''") + "' hook"
	// Codex is the default adapter for the bare hook command.
	if name != "codex" {
		command += " " + name
	}
	return command, nil
}

func hookConfig(name string) ([]byte, error) {
	h, ok := hosts[name]
	if !ok {
		return nil, fmt.Errorf("unknown host %q (use codex, claude, droid or agy)", name)
	}
	command, err := hookCommand(name)
	if err != nil {
		return nil, err
	}
	handler := map[string]any{"type": "command", "command": command, "timeout": 10}
	hooks := map[string]any{}
	for _, kind := range append([]string{"PreToolUse", "PostToolUse"}, h.lifecycle...) {
		group := map[string]any{"hooks": []any{handler}}
		if strings.HasSuffix(kind, "ToolUse") {
			group["matcher"] = h.matcher
		} else if name == "agy" {
			group = handler
		}
		hooks[kind] = []any{group}
	}
	config := map[string]any{"hooks": hooks}
	switch name {
	case "droid":
		config = hooks
	case "agy":
		config = map[string]any{"coedit": hooks}
	}
	data, e := json.MarshalIndent(config, "", "  ")
	return append(data, '\n'), e
}

const defaultConfig = `lease_seconds = 180
# Checks start disabled. Before starting work, set command to the project's
# trusted test command and uncomment [checks.all] and command.
# Default Git scans skip ignored files; explicit inputs include ignored matches.
# Include source, assets and build dependencies, and keep outputs outside inputs.
# Run checks as lead when nobody is editing (claiming a watched file restarts a check):
#   coedit --as lead check all --wait
#   coedit --as lead check all --final
# [checks.all]
# command = ["./scripts/check-all"]
# inputs = ["src/**", "tests/**", "scripts/**", "assets/**"]
# timeout = 600
`

func create(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if errors.Is(err, os.ErrExist) {
		prior, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		if !bytes.Equal(prior, b) {
			return fmt.Errorf("%s already exists, leaving it unchanged", path)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	fmt.Fprintln(os.Stderr, "created", path)
	return f.Close()
}

type installFile struct {
	path    string
	data    []byte
	adapter string
}

// A standalone Factory hook file takes precedence over the same events
// in settings.json. Don't silently hide existing handlers or another hook file.
func checkDroidSettings() error {
	if _, err := os.Stat(hosts["droid"].config); err == nil {
		return nil
	}
	if _, err := os.Stat(".factory/hooks/hooks.json"); err == nil {
		return errors.New("existing .factory/hooks/hooks.json would be shadowed. Merge the events from coedit hooks droid manually")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err := os.ReadFile(".factory/settings.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings struct{ Hooks map[string]json.RawMessage }
	if err = json.Unmarshal(b, &settings); err != nil {
		return fmt.Errorf("checking .factory/settings.json: %w", err)
	}
	for _, event := range append([]string{"PreToolUse", "PostToolUse"}, hosts["droid"].lifecycle...) {
		if _, ok := settings.Hooks[event]; ok {
			return fmt.Errorf(".factory/settings.json already declares %s. Merge the events from coedit hooks droid manually", event)
		}
	}
	return nil
}

func initialize(args []string) error {
	return prepareProject(args, false)
}

func prepareProject(args []string, launching bool) error {
	var skillNames, hookNames []string
	var skills bool
	var err error
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--skills":
			skills = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				skillNames, err = addHosts(skillNames, args[i])
			}
		case "--hooks":
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") {
				return errors.New("use --hooks HOSTS (codex, claude, droid, agy or all)")
			}
			i++
			hookNames, err = addHosts(hookNames, args[i])
		default:
			return fmt.Errorf("unknown init option %q", args[i])
		}
		if err != nil {
			return err
		}
	}
	if skills && len(skillNames) == 0 {
		skillNames = hookNames
		if len(skillNames) == 0 {
			skillNames = []string{"codex"}
		}
	}
	var files []installFile
	if _, err := os.Stat("coedit.toml"); errors.Is(err, os.ErrNotExist) {
		files = append(files, installFile{"coedit.toml", []byte(defaultConfig), ""})
	} else if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, name := range skillNames {
		base := hosts[name].skills
		if seen[base] {
			continue
		}
		seen[base] = true
		for _, path := range []string{"skills/coedit-lead/SKILL.md", "skills/coedit-worker/SKILL.md", paneScript} {
			b, e := skillFS.ReadFile(path)
			if e != nil {
				return e
			}
			files = append(files, installFile{filepath.Join(base, path), b, ""})
		}
	}
	for _, name := range hookNames {
		if name == "droid" && !launching {
			if e := checkDroidSettings(); e != nil {
				return e
			}
		}
		b, e := hookConfig(name)
		if e != nil {
			return e
		}
		path := hosts[name].config
		if name == "droid" && launching {
			path, b, e = droidDestination(b)
			if e != nil {
				return e
			}
		}
		files = append(files, installFile{path, b, name})
	}
	// Check every destination before creating anything in a mixed project.
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	if home, err := os.UserHomeDir(); err == nil {
		if resolved, err := filepath.EvalSymlinks(home); err == nil && root == resolved {
			return errors.New("choose a project directory instead of the home directory")
		}
	}
	project := App{cwd: root, root: root}
	replace := map[string]os.FileMode{}
	for i, file := range files {
		if _, err := project.path(file.path); err != nil {
			return err
		}
		old, err := os.ReadFile(file.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(old, file.data) {
			// A project can customize its own instructions. Launch with the
			// existing copy and leave explicit init strict about conflicts.
			if launching && file.adapter == "" {
				fmt.Fprintln(os.Stderr, "keeping existing", file.path)
				files[i].data = old
				continue
			}
			if launching && file.adapter != "" {
				merged, err := mergeHooks(file, old)
				if err != nil {
					return fmt.Errorf("%s unchanged: %w", file.path, err)
				}
				files[i].data = merged
				if !bytes.Equal(old, merged) {
					stat, err := os.Lstat(file.path)
					if err != nil {
						return err
					}
					if !stat.Mode().IsRegular() {
						return fmt.Errorf("cannot merge non-regular %s", file.path)
					}
					replace[file.path] = stat.Mode()
				}
				continue
			}
			hint := ""
			if file.adapter != "" {
				hint = ". Merge the output of coedit hooks " + file.adapter + " manually"
			}
			return fmt.Errorf("%s already exists, leaving it unchanged%s", file.path, hint)
		}
	}
	for _, file := range files {
		if mode, ok := replace[file.path]; ok {
			if err := replaceFile(file.path, mode, bytes.NewReader(file.data)); err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "updated", file.path)
			continue
		}
		if err := create(file.path, file.data); err != nil {
			return err
		}
	}
	return nil
}
