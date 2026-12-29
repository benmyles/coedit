// Coedit coordinates cooperating writers in a single checkout.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

const usage = `coedit [--as WORKER] COMMAND
  install [--dir DIR]                     install coedit in ~/.local/bin or DIR
  codex|agy|claude|droid [ARGS...]        set up this project and start the client
  init [--skills [HOSTS]] [--hooks HOSTS] create project-local integrations
  hooks HOST                              print a hook configuration for manual merging
  pane [--block ID] ACTION                Rex status board (open, team, verify, note, show, finish)
  --version                               print the build version
  doctor [--json]                         inspect identity, settings and local adapters
  read PATH                               print one file and record its version
  claim PATH...                           acquire or renew all files atomically
  release                                 end edits and notify readers
  check PROFILE [--wait] [--final]        release, queue and optionally wait
  status [--mine] [--json]                show claims, notices and recent checks
  hook [HOST]                             handle an editor's JSON event on stdin
HOSTS: codex, claude, droid, agy. Use a comma-separated list or all.
Identity: --as, COEDIT_AGENT, CLAUDE_CODE_SESSION_ID, CODEX_THREAD_ID.
Commands use the nearest coedit.toml.`

func first(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func output(x any) error { return json.NewEncoder(os.Stdout).Encode(x) }

func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && len(setting.Value) >= 12 {
			return setting.Value[:12]
		}
	}
	return "dev"
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("coedit", version())
		return nil
	}
	// Client flags belong to the client, including --help and literal --.
	if len(args) > 0 {
		if _, ok := hosts[args[0]]; ok {
			return launch(args[0], args[1:])
		}
		switch args[0] {
		case "install":
			return installBinary(args[1:])
		case "pane":
			return launchPane(args[1:])
		}
	}
	who := first(os.Getenv("COEDIT_AGENT"), os.Getenv("CLAUDE_CODE_SESSION_ID"), os.Getenv("CODEX_THREAD_ID"))
	if len(args) > 0 && args[0] == "--as" {
		if len(args) < 3 || !valid.MatchString(args[1]) {
			return errors.New("use --as WORKER COMMAND")
		}
		who = args[1]
		args = args[2:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(usage)
		return nil
	}
	cmd, args := args[0], args[1:]
	literal := (cmd == "claim" || cmd == "read") && len(args) > 0 && args[0] == "--"
	if literal {
		args = args[1:]
	} else {
		for _, arg := range args {
			if arg == "--help" || arg == "-h" {
				fmt.Println(usage)
				return nil
			}
			if !strings.HasPrefix(arg, "-") {
				if cmd == "doctor" || cmd == "status" {
					return fmt.Errorf("unexpected argument %q for %s", arg, cmd)
				}
				continue
			}
			switch {
			case cmd == "init" && (arg == "--skills" || arg == "--hooks"):
			case (cmd == "doctor" && arg == "--json") || (cmd == "status" && (arg == "--mine" || arg == "--json")):
			case cmd == "check" && (arg == "--wait" || arg == "--final"):
			default:
				return fmt.Errorf("unknown option %q for %s (use -- before filenames beginning with a dash)", arg, cmd)
			}
		}
	}
	if cmd == "init" {
		return initialize(args)
	}
	if cmd == "hooks" {
		if len(args) != 1 {
			return errors.New("use hooks HOST")
		}
		data, err := hookConfig(args[0])
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	if cmd == "hook" {
		if len(args) > 1 {
			return errors.New("use hook [HOST]")
		}
		return hook(args...)
	}
	switch cmd {
	case "read", "claim", "release", "check":
		if who == "" {
			return errors.New("give this worker a unique --as NAME or COEDIT_AGENT")
		}
	case "doctor", "status", "_drain":
	default:
		return fmt.Errorf("unknown command %q, see coedit --help", cmd)
	}
	if who != "" && !valid.MatchString(who) {
		return errors.New("invalid actor ID")
	}
	a, err := openApp(".", who)
	if err != nil {
		return err
	}
	defer a.db.Close()
	switch cmd {
	case "doctor":
		if slices.Contains(args, "--json") {
			return output(map[string]string{"root": a.root, "state": a.state, "worker": a.who})
		}
		return a.doctor()
	case "read":
		if len(args) != 1 {
			return errors.New("read requires one file")
		}
		return a.read(args[0])
	case "claim":
		ps, err := a.paths(args)
		if err != nil {
			return err
		}
		err = a.claim(ps)
		if err == nil {
			fmt.Printf("reserved %s for %ds\n", strings.Join(ps, ", "), a.cfg.Lease)
		}
		return err
	case "release":
		if len(args) != 0 {
			return errors.New("release takes no arguments")
		}
		return a.release()
	case "status":
		return a.status(args)
	case "check":
		return a.check(args)
	case "_drain":
		return a.drain(0)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func main() {
	if e := run(os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, "coedit:", e)
		if errors.Is(e, errBusy) || errors.Is(e, errStale) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func now() int64 { return time.Now().UnixMilli() }
