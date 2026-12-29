package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHookProtocol(t *testing.T) {
	root := checkout(t)
	good(t, initialize([]string{"--hooks", "codex"}))
	a := worker(t, root, "owner")
	good(t, a.claim([]string{"file"}))
	send := func(kind, tool, command string) string {
		t.Helper()
		return deliver(t, "codex", request{
			"cwd": root, "session_id": "parent", "turn_id": "child-turn", "hook_event_name": kind,
			"tool_use_id": "abc", "tool_name": tool, "tool_input": map[string]string{"command": command},
		})
	}
	send("PreToolUse", "Bash", "cat <<'DOC'\ncoedit --as owner status\nDOC")
	if count(t, a, "identities") != 0 {
		t.Fatal("example in a shell script bound a worker")
	}
	send("PreToolUse", "Bash", "/bin/coedit --as W2 status --mine")
	send("PreToolUse", "Bash", "coedit --as owner status")
	denied := send("PreToolUse", "apply_patch", "*** Begin Patch\n*** Update File: file\n*** End Patch")
	if !strings.Contains(denied, `"permissionDecision":"deny"`) || !strings.Contains(denied, "held by owner") {
		t.Fatalf("got %s", denied)
	}
	good(t, a.release())
	if m := send("PostToolUse", "Bash", "pwd"); !strings.Contains(m, "released") {
		t.Fatal(m)
	}
	if m := send("PostToolUse", "Bash", "pwd"); m != "" {
		t.Fatalf("repeat notification %s", m)
	}
	if m := send("PreToolUse", "apply_patch", "*** Add File: built"); m != "" {
		t.Fatalf("unexpected output %s", m)
	}
	if count(t, a, "leases where owner='W2' and file='built'") != 1 {
		t.Fatal("worker not bound")
	}
}

func TestWorkerLabel(t *testing.T) {
	for _, tt := range []struct{ command, want string }{
		{"COEDIT_AGENT=W4 coedit --as W4 claim file", "W4"},
		{"cd 'a dir' && '/path to/coedit' --as 'worker-2' status --mine", "worker-2"},
		{"export QA=/tmp/qa && coedit --as \"W4\" read file | head", "W4"},
		{"# coedit --as other status\ncoedit --as W1 status; coedit --as W2 release", "W1"},
		{"cat <<'DOC'\ncoedit --as owner status\nDOC\ncoedit --as W3 claim file", "W3"},
		{"cat <<'DOC'\ncoedit --as owner status\nDOC", ""},
		{"echo 'setup; coedit --as owner claim file'", ""},
		{"printf '%s' \"first line\ncoedit --as owner status\n\"", ""},
		{"# coedit --as owner status", ""},
		{"example() { coedit --as owner claim file; }", ""},
		{"if false; then coedit --as owner release; fi", ""},
		{"false && coedit --as owner release", ""},
		{"true || coedit --as owner release", ""},
		{"echo $(coedit --as owner status)", ""},
		{"coedit --as \"$WORKER\" status", ""},
		{"other-coedit --as owner status", ""},
		{"coedit --as 'invalid name' status", ""},
	} {
		ev := event{Tool: "Bash", Input: toolArgs{Command: tt.command}}
		if got := ev.workerLabel(); got != tt.want {
			t.Errorf("%q gave label %q, want %q", tt.command, got, tt.want)
		}
	}
}

func TestCodexLateBinding(t *testing.T) {
	root := checkout(t)
	good(t, initialize([]string{"--hooks", "codex"}))
	a := worker(t, root, "W4")
	good(t, a.claim([]string{"file"}))
	send := func(agent, kind, tool, body string) string {
		return deliver(t, "codex", request{
			"cwd": root, "session_id": "parent", "agent_id": agent, "turn_id": "turn",
			"hook_event_name": kind, "tool_name": tool, "tool_use_id": "call",
			"tool_input": request{"command": body},
		})
	}
	patch := "*** Begin Patch\n*** Update File: file\n*** End Patch"
	for _, agent := range []string{"thread4", "peer"} {
		if !strings.Contains(send(agent, "PreToolUse", "apply_patch", patch), "held by W4") {
			t.Fatal("unbound agent bypassed claim")
		}
	}
	command := "Q=/tmp/qa; coedit --as W4 status --mine"
	send("thread4", "PreToolUse", "Bash", command)
	if hint := send("thread4", "PostToolUse", "Bash", command); !strings.Contains(hint, "peer waiting on file") {
		t.Fatal("expected only the real peer to be waiting", hint)
	}
	if got := send("thread4", "PreToolUse", "apply_patch", patch); got != "" {
		t.Fatal(got)
	}
	if count(t, a, "waiting") != 1 || count(t, a, "waiting where owner='peer'") != 1 {
		t.Fatal("wrong waiter after binding")
	}
}

// Exercise distinct workers' shell setup through the generated Codex hooks
// and the real CLI. All agents have the same parent session and environment.
func TestCodexWorkerClaims(t *testing.T) {
	root := checkout(t)
	good(t, run([]string{"init", "--hooks", "codex", "--skills"}))
	a := worker(t, root, "inspect")
	bin := t.TempDir()
	exe, err := os.Executable()
	good(t, err)
	good(t, os.Symlink(exe, filepath.Join(bin, "coedit")))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CODEX_THREAD_ID", "parent")
	t.Setenv("COEDIT_AGENT", "lead")

	event := func(t *testing.T, who, kind, tool, id, body string) string {
		t.Helper()
		return deliver(t, "codex", request{
			"cwd": root, "session_id": "parent", "agent_id": "thread-" + who, "turn_id": "turn-" + id,
			"hook_event_name": kind, "tool_name": tool, "tool_use_id": who + "-" + id,
			"tool_input": request{"command": body},
		})
	}
	shell := func(t *testing.T, who, id, command string) {
		t.Helper()
		event(t, who, "PreToolUse", "Bash", id, command)
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = append(os.Environ(), "COEDIT_TEST_CLI=1", "GORACE=atexit_sleep_ms=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", who, err, out)
		}
		event(t, who, "PostToolUse", "Bash", id, command)
	}
	prefixes := []string{
		"cat .agents/skills/coedit-worker/SKILL.md && ",
		"d=/tmp/qa; ",
		"export Q=/tmp/qa A=assets; ",
		"Q=/tmp/qa/W4; ",
		"",
		"W6=/tmp/qa\n",
		"export work='/tmp/qa space'; ",
		"set -eu\nexport QA=/tmp/qa; ",
	}
	t.Run("workers", func(t *testing.T) {
		for i, prefix := range prefixes {
			who := fmt.Sprintf("W%d", i+1)
			t.Run(who, func(t *testing.T) {
				t.Parallel()
				cli := prefix + "coedit --as " + who + " "
				shell(t, who, "status", cli+"status --mine")
				file := who + "_test.go"
				shell(t, who, "claim", cli+"claim "+who+".go "+file)
				patch := "*** Begin Patch\n*** Add File: " + file + "\n+updated\n*** End Patch"
				if denial := event(t, who, "PreToolUse", "apply_patch", "edit", patch); denial != "" {
					t.Fatal("own patch denied", denial)
				}
				writeFile(t, file, "updated\n")
				event(t, who, "PostToolUse", "apply_patch", "edit", patch)
				stamp, err := fingerprint(file)
				good(t, err)
				if count(t, a, fmt.Sprintf("observations where owner='%s' and file='%s' and stamp='%s'", who, file, stamp)) != 1 {
					t.Fatal("post-write observation missing")
				}
			})
		}
	})
	if t.Failed() {
		return
	}
	if count(t, a, "identities") != 8 || count(t, a, "leases") != 16 || count(t, a, "hooks") != 0 {
		t.Fatal("expected eight independent owners and no pending patches")
	}
	conflict := "*** Begin Patch\n*** Add File: spare\n*** Update File: W4_test.go\n*** End Patch"
	denied := event(t, "W2", "PreToolUse", "apply_patch", "conflict", conflict)
	if !strings.Contains(denied, "held by W4") || count(t, a, "leases where file='spare'") != 0 ||
		count(t, a, "history where owner='W2' and action='busy'") != 1 {
		t.Fatal("peer conflict not blocked atomically", denied)
	}
	shell(t, "W4", "release", "Q=/tmp/qa; coedit --as W4 release")
	event(t, "W2", "SubagentStop", "", "stop", "")
	if count(t, a, "leases") != 12 || count(t, a, "leases where owner in ('W2','W4')") != 0 ||
		count(t, a, "history where owner='W4' and action='write' and detail='W4_test.go'") != 1 ||
		count(t, a, "history where owner='W4' and action='release'") != 2 ||
		count(t, a, "history where owner='W2' and action='write' and detail='W2_test.go'") != 1 {
		t.Fatal("incorrect write or release attribution")
	}
}
