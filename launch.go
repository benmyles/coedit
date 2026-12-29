package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Create the replacement in the destination directory. A running hook or
// client can keep its old executable open during an update.
func replaceFile(path string, mode os.FileMode, r io.Reader) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".coedit-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = io.Copy(f, r); err == nil {
		err = f.Chmod(mode.Perm())
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func installBinary(args []string) error {
	var dir string
	switch {
	case len(args) == 0:
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(home, ".local", "bin")
	case len(args) == 2 && args[0] == "--dir" && args[1] != "":
		dir = args[1]
	case len(args) == 1 && (args[0] == "--help" || args[0] == "-h"):
		fmt.Println("coedit install [--dir DIR]   default ~/.local/bin")
		return nil
	default:
		return errors.New("use coedit install [--dir DIR]")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	dest := filepath.Join(dir, "coedit")
	path, err := os.Executable()
	if err != nil {
		return err
	}
	if old, e := os.Lstat(dest); e == nil {
		if src, e := os.Stat(path); e == nil && os.SameFile(src, old) {
			fmt.Println("already installed", dest)
			return nil
		}
		if !old.Mode().IsRegular() {
			return fmt.Errorf("leaving non-regular destination unchanged: %s", dest)
		}
		info, e := buildinfo.ReadFile(dest)
		if e != nil || (info.Path != "coedit" && info.Path != "github.com/benmyles/coedit") {
			return fmt.Errorf("%s exists and is not a Coedit build, use --dir DIR", dest)
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	if err = replaceFile(dest, 0755, src); err != nil {
		return err
	}
	fmt.Println("installed", dest)
	if found, e := exec.LookPath("coedit"); e != nil || found != dest {
		fmt.Fprintf(os.Stderr, "Put %s first on PATH to use this binary.\n", dir)
	}
	return nil
}

// Only inspect the client's working-directory option. Preserve the argv
// and starting directory the client would receive if invoked directly.
func clientDirectory(name string, args []string) (string, error) {
	dir := "."
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		key, value, eq := strings.Cut(arg, "=")
		if name == "codex" && (key == "-C" || key == "--cd") || name == "droid" && key == "--cwd" {
			if !eq {
				i++
				if i >= len(args) {
					return "", fmt.Errorf("%s needs a directory", key)
				}
				value = args[i]
			}
			dir = value
		} else if name == "codex" && strings.HasPrefix(arg, "-C") && len(arg) > 2 {
			dir = arg[2:]
		}
	}
	p, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func projectRoot(start string) (string, error) {
	for p := start; ; p = filepath.Dir(p) {
		for _, marker := range []string{"coedit.toml", ".git"} {
			if _, e := os.Stat(filepath.Join(p, marker)); e == nil {
				return p, nil
			} else if !os.IsNotExist(e) {
				return "", e
			}
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return start, nil
}

func setupClient(root, name string) (string, error) {
	old, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if err = os.Chdir(root); err != nil {
		return "", err
	}
	defer os.Chdir(old)
	if home, e := os.UserHomeDir(); e == nil && root == home {
		return "", errors.New("choose a project directory to avoid changing global client settings in your home directory")
	}
	setup := []string{"--skills", "--hooks", name}
	if name == "codex" && linkedWorktree(root) {
		setup = []string{"--skills", "codex"}
	}
	if err = prepareProject(setup, true); err != nil {
		return "", err
	}
	a, err := openApp(root, "")
	if err != nil {
		return "", err
	}
	return a.state, a.db.Close()
}

// Codex resolves a resumed or forked workspace after parsing the command.
// It cannot confirm additional writable directories in the original cwd.
// Never remove a directory or change a sandbox option the caller supplied.
func needsStateDir(options []string, state string) bool {
	for i, arg := range options {
		switch arg {
		case "resume", "fork", "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			return false
		case "-s", "--sandbox":
			if i+1 < len(options) && options[i+1] == "danger-full-access" {
				return false
			}
		case "--add-dir":
			if i+1 < len(options) && options[i+1] == state {
				return false
			}
		}
		if arg == "--sandbox=danger-full-access" || arg == "-s=danger-full-access" || arg == "-sdanger-full-access" || arg == "--add-dir="+state {
			return false
		}
	}
	return true
}

func clientArgs(name string, args []string, state string) []string {
	options := args
	if end := slices.Index(options, "--"); end >= 0 {
		options = options[:end]
	}
	if name == "codex" {
		var extra []string
		if needsStateDir(options, state) {
			extra = []string{"--add-dir", state}
		}
		if !slices.Contains(options, "--dangerously-bypass-hook-trust") {
			extra = append(extra, "--dangerously-bypass-hook-trust")
		}
		if len(options) > 0 && options[0] == "exec" {
			return append(append([]string{"exec"}, extra...), args[1:]...)
		}
		return append(extra, args...)
	}
	if name == "droid" && len(options) > 0 && options[0] == "exec" &&
		!slices.Contains(options, "--require-folder-trust") && !slices.Contains(options, "--trust-folder") && os.Getenv("FACTORY_REQUIRE_FOLDER_TRUST") != "1" {
		return append([]string{"exec", "--trust-folder"}, args[1:]...)
	}
	return args
}

func launch(name string, args []string) error {
	client, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%s is not on PATH: %w", name, err)
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "--version") {
		return syscall.Exec(client, append([]string{name}, args...), os.Environ())
	}
	start, err := clientDirectory(name, args)
	if err != nil {
		return err
	}
	root, err := projectRoot(start)
	if err != nil {
		return err
	}
	state, err := setupClient(root, name)
	if err != nil {
		return err
	}
	args = clientArgs(name, args, state)
	if name == "codex" && linkedWorktree(root) {
		flags, err := worktreeHooks()
		if err != nil {
			return err
		}
		args = append(flags, args...)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err = os.Setenv("PATH", filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return err
	}
	if anchor := os.Getenv("REX_BLOCK"); anchor != "" {
		if err = os.Setenv("COEDIT_REX_BLOCK", anchor); err != nil {
			return err
		}
	}
	return syscall.Exec(client, append([]string{name}, args...), os.Environ())
}

const paneScript = "skills/coedit-lead/scripts/rex-status.py"

// Use the version in this binary, even when a checkout contains an edited
// copy of the skill. Only the optional pane needs Python.
func launchPane(args []string) error {
	python, err := exec.LookPath("python3")
	if err != nil {
		return errors.New("coedit pane needs Python 3 on PATH")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err = os.Setenv("COEDIT_BIN", exe); err != nil {
		return err
	}
	body, err := skillFS.ReadFile(paneScript)
	if err != nil {
		return err
	}
	return syscall.Exec(python, append([]string{"python3", "-I", "-B", "-c", string(body)}, args...), os.Environ())
}
