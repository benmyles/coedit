package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// Decode just the routing and file information. Never log prompts, file
// bodies, tool output, transcripts or command text.
type toolArgs struct {
	Command     string `json:"command"`
	File        string `json:"file_path"`
	Notebook    string `json:"notebook_path"`
	Patch       string `json:"patch"`
	Input       string `json:"input"`
	Path        string `json:"Path"`
	Target      string `json:"TargetFile"`
	Absolute    string `json:"AbsolutePath"`
	CommandLine string `json:"CommandLine"`
}

type event struct {
	host    string
	Name    string   `json:"hook_event_name"`
	Tool    string   `json:"tool_name"`
	ID      string   `json:"tool_use_id"`
	Cwd     string   `json:"cwd"`
	Agent   string   `json:"agent_id"`
	Turn    string   `json:"turn_id"`
	Session string   `json:"session_id"`
	Message string   `json:"message_id"`
	Input   toolArgs `json:"tool_input"`
	// Antigravity's native protocol.
	HookEventName    string   `json:"hookEventName"`
	Conversation     string   `json:"conversationId"`
	RootConversation string   `json:"rootConversationId"`
	Workspaces       []string `json:"workspacePaths"`
	Error            string   `json:"error"`
	Call             struct {
		Name string   `json:"name"`
		ID   string   `json:"id"`
		Args toolArgs `json:"args"`
	} `json:"toolCall"`
}

func decodeEvent(input io.Reader, adapter string) (event, error) {
	var ev event
	if err := json.NewDecoder(io.LimitReader(input, 16<<20)).Decode(&ev); err != nil {
		return ev, err
	}
	if adapter == "" {
		adapter = "codex"
	}
	if _, ok := hosts[adapter]; !ok {
		return ev, fmt.Errorf("unknown hook host %q", adapter)
	}
	ev.host = adapter
	if adapter == "agy" {
		ev.Name, ev.Tool, ev.ID, ev.Input = ev.HookEventName, ev.Call.Name, ev.Call.ID, ev.Call.Args
		ev.Session = ev.Conversation
		if ev.Cwd == "" && len(ev.Workspaces) == 1 {
			ev.Cwd = ev.Workspaces[0]
		}
	}
	if ev.Name == "" {
		return ev, errors.New("missing hook event name")
	}
	return ev, nil
}

var patchHeader = regexp.MustCompile(`(?m)^\*\*\* (?:Add File|Delete File|Update File|Move to): ([^\r\n]+)`)

func (ev event) shellCommand() string {
	switch ev.Tool {
	case "Bash", "PowerShell", "Execute":
		return ev.Input.Command
	case "run_command":
		return ev.Input.CommandLine
	}
	return ""
}

func (ev event) read() bool {
	return ev.Tool == "Read" || ev.Tool == "read_file" || ev.Tool == "view_file"
}

func (ev event) files() []string {
	args := ev.Input
	switch ev.Tool {
	case "apply_patch", "ApplyPatch":
		var files []string
		patch := first(args.Input, args.Patch, args.Command)
		for _, m := range patchHeader.FindAllStringSubmatch(patch, -1) {
			files = append(files, m[1])
		}
		return files
	case "Read", "Write", "Create", "Edit", "MultiEdit", "NotebookEdit", "read_file", "edit_file", "write_file", "view_file", "write_to_file", "replace_file_content", "multi_replace_file_content":
		if file := first(args.File, args.Notebook, args.Path, args.Target, args.Absolute); file != "" {
			return []string{file}
		}
	}
	return nil
}

// A host supplies the routing token. An explicit --as label identifies
// the same owner across shell commands and hook calls.
func (ev event) identity() (key, who string) {
	explicit := os.Getenv("COEDIT_AGENT")
	if ev.host == "codex" {
		key = first(ev.Agent, ev.Turn)
		who = first(ev.Agent, explicit, os.Getenv("CODEX_THREAD_ID"))
		if ev.Turn == "" && who == "" && os.Getenv("COEDIT_HOOK_MODE") != "explicit" {
			who = ev.Session
		}
		if ev.Name == "SubagentStop" && ev.Agent == "" {
			return "", ""
		}
		return key, who
	}
	if ev.host == "claude" && ev.Agent != "" {
		return "claude:agent:" + ev.Agent, "claude:" + ev.Agent
	}
	if ev.host == "claude" && ev.Name == "SubagentStop" {
		return "", ""
	}
	if ev.Session == "" {
		if ev.Name == "SubagentStop" || ev.Name == "Stop" || ev.Name == "SessionEnd" {
			return "", ""
		}
		return "", explicit
	}
	if ev.host == "agy" && ev.RootConversation != "" && ev.RootConversation != ev.Session {
		// A child conversation may inherit the parent shell environment.
		explicit = ""
	}
	key = ev.host + ":session:" + ev.Session
	if ev.host == "claude" {
		who = ev.Session
	} else {
		who = ev.host + ":" + ev.Session
	}
	if os.Getenv("COEDIT_HOOK_MODE") == "explicit" {
		who = ""
	}
	return key, first(explicit, who)
}

func (a *App) bind(ev event) error {
	key, who := ev.identity()
	var label string
	if key != "" && ev.Name == "PreToolUse" {
		label = ev.workerLabel()
	}
	return a.tx(func(t *sql.Tx) error {
		// The immediate transaction serializes first use of a host token.
		if key != "" {
			var bound string
			err := t.QueryRow("SELECT owner FROM identities WHERE token=?", key).Scan(&bound)
			switch {
			case err == nil:
				who = bound
			case err != sql.ErrNoRows:
				return err
			case label != "":
				if _, err = t.Exec("INSERT INTO identities VALUES(?,?)", key, label); err != nil {
					return err
				}
				// A patch attempted before binding can leave the native agent
				// waiting on its own label. Keep all peer waits and leases intact.
				if ev.host == "codex" && ev.Agent != "" && ev.Agent != label {
					if _, err = t.Exec(`DELETE FROM waiting WHERE owner=?
						AND file IN (SELECT file FROM leases WHERE owner=?)`, ev.Agent, label); err != nil {
						return err
					}
				}
				who = label
			}
		}
		if !valid.MatchString(who) {
			who = ""
		}
		a.who = who
		return record(t, first(who, "unbound"), "hook:"+ev.Name, ev.host+":"+ev.Tool)
	})
}

func (ev event) callID() string {
	// Droid has no per-tool ID. Correlate by session, message, tool and
	// the hooks table's file key. The lease generation still guards renewal.
	if ev.host == "droid" && ev.ID == "" {
		return strings.Join([]string{"droid", ev.Session, ev.Message, ev.Tool}, ":")
	}
	if ev.host == "codex" {
		return ev.ID
	}
	return ev.host + ":" + ev.Session + ":" + ev.ID
}

func (ev event) reply(denied error, notices []string) error {
	if ev.host == "agy" {
		if denied != nil {
			return output(map[string]string{"decision": "deny", "reason": "coedit: " + denied.Error()})
		}
		if len(notices) > 0 {
			msg := map[string]string{"systemMessage": "coedit: " + strings.Join(notices, "\n")}
			return output(map[string]any{"injectSteps": []any{map[string]any{"systemMessage": msg}}})
		}
		return output(struct{}{})
	}
	ctx := map[string]string{"hookEventName": ev.Name}
	if denied != nil {
		ctx["permissionDecision"] = "deny"
		ctx["permissionDecisionReason"] = "coedit: " + denied.Error()
	} else if len(notices) > 0 {
		ctx["additionalContext"] = "coedit: " + strings.Join(notices, "\n")
	} else {
		return nil
	}
	return output(map[string]any{"hookSpecificOutput": ctx})
}
