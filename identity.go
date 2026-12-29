package main

import (
	"path"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Keep PowerShell's direct invocation rule. Its quoting and here-strings
// aren't shell syntax.
var powerShellWorker = regexp.MustCompile(`^[ \t]*(?:[^\s;|&]*/)?coedit[ \t]+--as[ \t]+([a-zA-Z0-9_./:@+-]{1,150})(?:\s|$)`)

func (ev event) workerLabel() string {
	command := ev.shellCommand()
	if !strings.Contains(command, "coedit") || !strings.Contains(command, "--as") {
		return ""
	}
	if ev.Tool == "PowerShell" {
		if m := powerShellWorker.FindStringSubmatch(command); m != nil {
			return m[1]
		}
		return ""
	}
	// Workers often prepend exports or assignments to every shell call.
	// Inspect command positions only, never arguments, comments, here-doc
	// bodies or nested scripts. Parsing does not expand or run anything.
	script, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return ""
	}
	for _, stmt := range script.Stmts {
		if label, _ := workerStatement(stmt); label != "" {
			return label
		}
	}
	return ""
}

// Follow && only after ordinary setup, e.g. cat SKILL.md && coedit ...
// A pipeline can start with a labeled read. Ignore its downstream commands.
func workerStatement(stmt *syntax.Stmt) (label string, setup bool) {
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		label, setup := workerStatement(cmd.X)
		if setup && cmd.Op == syntax.AndStmt {
			return workerStatement(cmd.Y)
		}
		return label, false
	case *syntax.DeclClause:
		return "", cmd.Variant.Value == "export"
	case *syntax.CallExpr:
		args := cmd.Args
		if len(args) == 0 {
			return "", true // assignments only
		}
		switch path.Base(literalWord(args[0])) {
		case "cd", "cat", "set", "pwd", "mkdir":
			return "", true
		case "coedit":
			if len(args) >= 3 && literalWord(args[1]) == "--as" {
				if name := literalWord(args[2]); valid.MatchString(name) {
					return name, false
				}
			}
		}
	}
	return "", false
}

func literalWord(w *syntax.Word) string {
	if len(w.Parts) == 1 {
		switch part := w.Parts[0].(type) {
		case *syntax.SglQuoted:
			if !part.Dollar {
				return part.Value
			}
		case *syntax.DblQuoted:
			if !part.Dollar {
				return (&syntax.Word{Parts: part.Parts}).Lit()
			}
		}
	}
	return w.Lit()
}
