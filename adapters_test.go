package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The installer records os.Executable. Let generated shell commands call
// the actual CLI entry point in this test executable.
func TestMain(m *testing.M) {
	if os.Getenv("COEDIT_TEST_CLI") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func checkout(t *testing.T) string {
	t.Helper()
	root := testdir(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("COEDIT_HOOK_MODE", "")
	old, err := os.Getwd()
	good(t, err)
	good(t, os.Chdir(root))
	t.Cleanup(func() { good(t, os.Chdir(old)) })
	return root
}

func TestHostInstall(t *testing.T) {
	root := checkout(t)
	good(t, run([]string{"init", "--skills", "--hooks", "all"}))
	good(t, run([]string{"init", "--hooks", "agy,droid", "--hooks", "claude,codex", "--skills"}))
	for _, name := range hostOrder {
		h := hosts[name]
		for _, role := range []string{"lead", "worker"} {
			path := "skills/coedit-" + role + "/SKILL.md"
			b, e := os.ReadFile(filepath.Join(root, h.skills, path))
			good(t, e)
			skill, e := skillFS.ReadFile(path)
			good(t, e)
			if !bytes.Equal(b, skill) {
				t.Fatal("wrong skill", name, role)
			}
		}
		b, err := os.ReadFile(h.config)
		good(t, err)
		if !hasCommand(b, name) {
			t.Fatal("doctor missed", name)
		}
		cfg, err := hookConfig(name)
		good(t, err)
		if !bytes.Equal(b, cfg) {
			t.Fatal("print differs from install", name)
		}
	}
	if hasCommand([]byte(`{"permissions":{"allow":[]}}`), "claude") {
		t.Fatal("unrelated settings considered enabled")
	}
	if err := run([]string{"init", "--hooks", "claude,other"}); err == nil {
		t.Fatal("unknown host accepted")
	}
}

func TestInstallerPreservesSettings(t *testing.T) {
	for _, name := range []string{".claude/settings.json", ".factory/hooks.json", ".agents/hooks.json", ".factory/settings.json", ".factory/hooks/hooks.json"} {
		t.Run(name, func(t *testing.T) {
			checkout(t)
			good(t, os.Remove("coedit.toml"))
			good(t, os.MkdirAll(filepath.Dir(name), 0755))
			original := `{"hooks":{"PreToolUse":[{"matcher":"Existing"}]}}`
			writeFile(t, name, original)
			if e := run([]string{"init", "--skills", "--hooks", "all"}); e == nil {
				t.Fatal("ignored conflicting configuration")
			}
			b, e := os.ReadFile(name)
			good(t, e)
			if string(b) != original {
				t.Fatal("changed user settings")
			}
			for _, other := range []string{"coedit.toml", ".codex/hooks.json", ".agents/skills", ".factory/skills"} {
				if _, e := os.Stat(other); !os.IsNotExist(e) {
					t.Fatal("partial install", other)
				}
			}
		})
	}
}

func TestStandaloneSkills(t *testing.T) {
	checkout(t)
	good(t, run([]string{"init", "--skills", "droid,agy"}))
	for _, name := range []string{"droid", "agy"} {
		if _, err := os.Stat(filepath.Join(hosts[name].skills, "skills/coedit-lead/SKILL.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(hosts[name].config); !os.IsNotExist(err) {
			t.Fatal("implicitly installed hooks")
		}
	}
}

type request map[string]any

// Resolve each event from the host's native wrapper and apply its matcher
// before actually running the installed command.
func deliver(t *testing.T, name string, payload request) string {
	t.Helper()
	file := map[string]string{"codex": ".codex/hooks.json", "claude": ".claude/settings.json", "droid": ".factory/hooks.json", "agy": ".agents/hooks.json"}[name]
	data, e := os.ReadFile(file)
	good(t, e)
	var doc map[string]json.RawMessage
	good(t, json.Unmarshal(data, &doc))
	if name != "droid" {
		field := "hooks"
		if name == "agy" {
			field = "coedit"
		}
		inner := doc[field]
		doc = nil
		good(t, json.Unmarshal(inner, &doc))
	}
	kind, _ := payload["hook_event_name"].(string)
	tool, _ := payload["tool_name"].(string)
	if name == "agy" {
		kind = payload["hookEventName"].(string)
		if call, ok := payload["toolCall"].(request); ok {
			tool = call["name"].(string)
		}
	}
	var groups []struct {
		Matcher, Command string
		Hooks            []struct{ Command string }
	}
	good(t, json.Unmarshal(doc[kind], &groups))
	if len(groups) != 1 {
		t.Fatal("missing handler", name, kind)
	}
	g := groups[0]
	cmd := g.Command
	if name != "agy" || strings.HasSuffix(kind, "ToolUse") {
		if len(g.Hooks) != 1 {
			t.Fatal("missing command group", name, kind)
		}
		cmd = g.Hooks[0].Command
	}
	if cmd == "" || (tool != "" && !regexp.MustCompile(g.Matcher).MatchString(tool)) {
		t.Fatal("missing matcher or command", name, kind, tool)
	}
	b, e := json.Marshal(payload)
	good(t, e)
	c := exec.Command("sh", "-c", cmd)
	c.Env = append(os.Environ(), "COEDIT_TEST_CLI=1", "GORACE=atexit_sleep_ms=0")
	c.Stdin = bytes.NewReader(b)
	out, e := c.CombinedOutput()
	if e != nil {
		t.Fatalf("%s %s failed: %v %s", name, kind, e, out)
	}
	result := strings.TrimSpace(string(out))
	if name == "agy" && !json.Valid(out) {
		t.Fatalf("agy requires JSON, got %q", result)
	}
	return result
}

func TestMixedHosts(t *testing.T) {
	root := checkout(t)
	good(t, run([]string{"init", "--hooks", "all"}))
	a := worker(t, root, "inspect")
	t.Setenv("CODEX_THREAD_ID", "inherited-codex-id")
	// Deliberately reuse the same session ID and call ID across clients.
	claude := func(kind, agent, tool string, args request) string {
		return deliver(t, "claude", request{"hook_event_name": kind, "cwd": root, "session_id": "s", "agent_id": agent, "tool_name": tool, "tool_input": args, "tool_use_id": "one"})
	}
	droid := func(kind, tool string, args request) string {
		return deliver(t, "droid", request{"hook_event_name": kind, "cwd": root, "session_id": "s", "message_id": "turn-1", "tool_name": tool, "tool_input": args})
	}
	agy := func(kind, id, tool string, args request) string {
		p := request{"hookEventName": kind, "cwd": root, "conversationId": id, "rootConversationId": "s"}
		if tool != "" {
			p["toolCall"] = request{"name": tool, "args": args, "id": "one"}
		}
		return deliver(t, "agy", p)
	}
	pre, post := "PreToolUse", "PostToolUse"
	claude(pre, "", "Bash", request{"command": "coedit --as C status"})
	claude(pre, "sub", "Bash", request{"command": "coedit --as child status"})
	droid(pre, "Execute", request{"command": "coedit --as D status"})
	agy(pre, "s", "run_command", request{"CommandLine": "coedit --as A status"})
	claude(pre, "", "Write", request{"file_path": filepath.Join(root, "file")})
	claude(pre, "sub", "NotebookEdit", request{"notebook_path": "note.ipynb"})
	if count(t, a, "leases where owner='C' and file='file'") != 1 || count(t, a, "leases where owner='child'") != 1 {
		t.Fatal("Claude parent and child labels")
	}
	claude("SubagentStop", "sub", "", nil)
	if count(t, a, "leases where owner='C'") != 1 || count(t, a, "leases where owner='child'") != 0 {
		t.Fatal("released wrong Claude owner")
	}
	patch := request{"input": "*** Begin Patch\n*** Add File: spare\n*** Update File: file\n*** End Patch"}
	denial := droid(pre, "ApplyPatch", patch)
	if !strings.Contains(denial, `"permissionDecision":"deny"`) || !strings.Contains(denial, "held by C") || count(t, a, "leases where file='spare'") != 0 {
		t.Fatal("Droid patch conflict", denial)
	}
	denial = agy(pre, "s", "edit_file", request{"Path": "file"})
	if !strings.Contains(denial, `"decision":"deny"`) || !strings.Contains(denial, "held by C") || strings.Contains(denial, "hookSpecificOutput") {
		t.Fatal("agy denial", denial)
	}
	claude("SessionEnd", "", "", nil)
	if !strings.Contains(droid(post, "Execute", request{"command": "pwd"}), "released") {
		t.Fatal("missing Droid handoff")
	}
	if out := agy(post, "s", "run_command", request{"CommandLine": "pwd"}); out != "{}" {
		t.Fatal("replaced agy result", out)
	}
	if out := agy("PreInvocation", "s", "", nil); !strings.Contains(out, "injectSteps") || !strings.Contains(out, "released") {
		t.Fatal("missing agy handoff", out)
	}
	if out := agy("PreInvocation", "s", "", nil); out != "{}" {
		t.Fatal("repeated notice", out)
	}
	droid(pre, "Create", request{"file_path": "new"})
	writeFile(t, "new", "ok")
	droid(post, "Create", request{"file_path": "new"})
	if count(t, a, "observations where file='new' and owner='D'") != 1 {
		t.Fatal("Droid post without tool ID")
	}
	droid(pre, "ApplyPatch", patch)
	if count(t, a, "leases where owner='D'") != 3 {
		t.Fatal("Droid patch not reserved")
	}
	droid("SubagentStop", "", nil)
	agy(pre, "s", "write_file", request{"Path": "new"})
	agy(pre, "child", "write_file", request{"Path": "other"})
	agy("Stop", "child", "", nil)
	if count(t, a, "leases") != 1 || count(t, a, "leases where owner='A' and file='new'") != 1 {
		t.Fatal("released wrong agy owner")
	}
	codex := request{"cwd": root, "session_id": "s", "turn_id": "turn-1", "hook_event_name": pre, "tool_name": "apply_patch", "tool_input": request{"command": "*** Begin Patch\n*** Update File: new\n*** End Patch"}}
	if denial := deliver(t, "codex", codex); !strings.Contains(denial, "held by A") {
		t.Fatal("Codex missed agy writer", denial)
	}
	agy("Stop", "s", "", nil)
	if count(t, a, "leases") != 0 {
		t.Fatal("leaked claim")
	}
}

func TestTrackedReadsAcrossClients(t *testing.T) {
	root := checkout(t)
	good(t, run([]string{"init", "--hooks", "all"}))
	a := worker(t, root, "inspect")
	for _, host := range []string{"claude", "droid", "agy"} {
		t.Run(host, func(t *testing.T) {
			event := func(read bool) string {
				kind, tool := "PostToolUse", "Read"
				if !read {
					kind, tool = "PreToolUse", "Edit"
				}
				if host == "agy" {
					if read {
						tool = "read_file"
					} else {
						tool = "edit_file"
					}
					return deliver(t, host, request{"hookEventName": kind, "workspacePaths": []string{root}, "conversationId": "s", "toolCall": request{"id": "read", "name": tool, "args": request{"Path": host}}})
				}
				return deliver(t, host, request{"hook_event_name": kind, "tool_name": tool, "session_id": "s", "cwd": root, "tool_input": request{"file_path": host}})
			}
			writeFile(t, host, "before")
			event(true)
			writeFile(t, host, "after")
			if out := event(false); !strings.Contains(out, "changed since your read") {
				t.Fatalf("missing stale denial: %s", out)
			}
			event(true)
			if out := event(false); out != "" && out != "{}" {
				t.Fatalf("unexpected denial after re-read: %s", out)
			}
		})
	}
	if count(t, a, "leases") != 3 || count(t, a, "(select distinct owner from leases)") != 3 {
		t.Fatal("expected independent default owners")
	}
}

func TestClientIdentityIsolation(t *testing.T) {
	root := checkout(t)
	t.Setenv("COEDIT_AGENT", "parent")
	ev, err := decodeEvent(strings.NewReader(`{"hookEventName":"Stop","rootConversationId":"p","conversationId":"c"}`), "agy")
	good(t, err)
	if _, owner := ev.identity(); owner != "agy:c" {
		t.Fatal("child inherited parent label", owner)
	}
	ev, err = decodeEvent(strings.NewReader(`{"hook_event_name":"SubagentStop","session_id":"s","agent_id":"agent"}`), "claude")
	good(t, err)
	if key, _ := ev.identity(); key != "claude:agent:agent" {
		t.Fatal("Claude child stop", key)
	}
	t.Setenv("COEDIT_AGENT", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-shell")
	good(t, run([]string{"claim", "file"}))
	if count(t, worker(t, root, "inspect"), "leases where owner='claude-shell'") != 1 {
		t.Fatal("CLI did not recognize Claude session")
	}
}

func TestSetupStaysInProject(t *testing.T) {
	root := checkout(t)
	outside := t.TempDir()
	good(t, os.Symlink(outside, ".agents"))
	if _, err := setupClient(root, "codex"); err == nil {
		t.Fatal("wrote skills through an external directory link")
	}
	files, err := os.ReadDir(outside)
	good(t, err)
	if len(files) != 0 {
		t.Fatal("external directory changed")
	}
	good(t, os.Remove(".agents"))
	good(t, os.Mkdir(".claude", 0755))
	good(t, os.Symlink(".claude", ".agents"))
	good(t, initialize([]string{"--skills", "codex"}))
	t.Setenv("HOME", root)
	if err := initialize([]string{"--hooks", "codex"}); err == nil {
		t.Fatal("installed project hooks in the home directory")
	}
}

func TestLaunchKeepsCustomizedSkills(t *testing.T) {
	root := checkout(t)
	good(t, initialize([]string{"--skills", "claude"}))
	const path = ".claude/skills/coedit-lead/SKILL.md"
	writeFile(t, path, "project instructions")
	if err := initialize([]string{"--skills", "claude"}); err == nil {
		t.Fatal("init failed to report a conflict")
	}
	_, err := setupClient(root, "claude")
	good(t, err)
	got, err := os.ReadFile(path)
	good(t, err)
	if string(got) != "project instructions" {
		t.Fatal("project instructions changed")
	}
}
