package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinkedCheckout(t *testing.T) {
	root := checkout(t)
	git := filepath.Join(root, ".git")
	meta := filepath.Join(root, "meta")
	good(t, os.MkdirAll(meta, 0755))
	writeFile(t, git, "gitdir: meta\n")
	if linkedWorktree(root) {
		t.Fatal("submodule misidentified")
	}
	writeFile(t, filepath.Join(meta, "commondir"), "../main/.git\n")
	if !linkedWorktree(root) {
		t.Fatal("linked checkout missed")
	}
	_, err := setupClient(root, "codex")
	good(t, err)
	for _, p := range []string{"main/.codex", ".codex/hooks.json"} {
		if _, err = os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("wrote a redirected hook file", p)
		}
	}
	for _, p := range []string{".agents/skills/coedit-worker/SKILL.md", ".agents/skills/coedit-lead/SKILL.md", ".agents/" + paneScript} {
		if _, err = os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	flags, err := worktreeHooks()
	good(t, err)
	if len(flags) != 6 {
		t.Fatal(flags)
	}
	for i, kind := range []string{"PreToolUse", "PostToolUse", "SubagentStop"} {
		if flags[i*2] != "-c" || !strings.HasPrefix(flags[2*i+1], "hooks."+kind+"=") {
			t.Fatal(flags)
		}
	}
}

func TestPaneReadsWithoutConsuming(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("optional Python interpreter")
	}
	root := checkout(t)
	a := worker(t, root, "W1")
	good(t, a.claim([]string{"file"}))
	_, err := a.db.Exec("insert into notices(owner,msg) values('W1','Keep this private')")
	good(t, err)
	good(t, initialize([]string{"--skills"}))
	script := filepath.Join(".agents", paneScript)
	cmd := exec.Command("python3", "-I", "-B", "-c", `import ast, pathlib,sys;ast.parse(pathlib.Path(sys.argv[1]).read_text())`, script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	cmd = exec.Command("python3", "-I", "-B", "-c", `import runpy,sys,pathlib
pane=runpy.run_path(sys.argv[1])
board=dict(since=0,title="Status",left="Web",right="API",link="HTTP",project="fixture",finished=False,
team={"lead":["doing","Integration"],"W1":["doing","File work"],"W2":["done","Other"]},
verify={"Build":["todo","Build the app"]},note="Watching")
print("\n".join(pane["draw"](board,pathlib.Path(sys.argv[2]),False,68,38)))`, script, a.state)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	for _, s := range []string{"1 of 4 done", "W E B", "1 reserved", "W1  file", "Verification", "Build the app"} {
		if !strings.Contains(string(out), s) {
			t.Fatal("missing", s, string(out))
		}
	}
	if strings.Contains(string(out), "Keep this private") || count(t, a, "notices") != 1 {
		t.Fatal("pane exposed or consumed notice")
	}
}
