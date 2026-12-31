# Coedit

Coedit helps coding agents edit the same checkout without stepping on each other. Workers claim files before writing, learn when a file they read changes, run quick local checks like compiling or type checking, and release their files when ready. A lead then runs the real checks and tests through Coedit's serialized queue once nobody is editing and sends any failures back to the worker who owns that code. Coedit stores coordination state in a local SQLite database, so there is no server to run.

You can call the CLI from any editor or shell, add hooks for Codex, Claude Code, Factory Droid and Antigravity CLI, or open a Rex pane to watch team progress.

**Only use the [client launchers](#launch-a-client) in projects you trust.** The Codex launcher bypasses hook trust for the invocation, and the Droid launcher trusts the project folder for `exec` by default. Review [what the launchers enable](#launcher-trust) before using either.

## Install

Build on Linux with Go 1.23 or newer, a C compiler and cgo enabled for SQLite.

```sh
git clone https://github.com/benmyles/coedit.git
cd coedit
go build -trimpath -o bin/coedit .
./bin/coedit install
export PATH="$HOME/.local/bin:$PATH"
coedit --version
```

The installer replaces an existing Coedit binary atomically and refuses to replace symlinks or unrelated executables. Pass `--dir DIR` to install somewhere else. Keep the installed path stable because generated hooks point to it.

Git is optional for file coordination, though Git-aware input filtering needs `git` on PATH. The [status pane](#rex-status-pane) needs Rex and Python 3 with SQLite support.

## Try two workers

Run this example in one shell. Each `--as` label identifies a different worker (or the lead) in the same checkout.

```sh
mkdir coedit-demo
cd coedit-demo
coedit init
printf 'draft\n' > message.txt
cat >> coedit.toml <<'TOML'

[checks.all]
command = ["grep", "-qx", "ready", "message.txt"]
inputs = ["message.txt"]
TOML

coedit --as W2 read message.txt
coedit --as W1 claim message.txt
```

Try the same reservation as W2. It exits with code 2 and names W1 as the holder.

```sh
coedit --as W2 claim message.txt
```

Finish W1's edit and release the file. Once no one holds a claim, the lead runs the check; W2 sees the handoff, reads the new version, takes its turn and releases before the final check.

```sh
printf 'ready\n' > message.txt
coedit --as W1 release
coedit --as lead check all --wait
coedit --as W2 status --mine
coedit --as W2 read message.txt
coedit --as W2 claim message.txt
coedit --as W2 release
coedit --as lead check all --final
```

Skipping W2's second read would leave W2 with a stale version, and Coedit would reject the claim even though W1 had already released the file.

## Work together

Give each worker a unique label across all clients sharing the checkout. Start each worker turn with a separate shell call such as `coedit --as W1 status --mine`, and keep using that literal label throughout the turn.

Workers claim files, edit, run only quick LSP-style checks such as compiling or type checking, and release their files. They do not run test suites or `coedit check`. The lead runs the real checks and tests at regular points once files are released and nobody is editing, then sends each failure to the worker who owns that code.

| Command | Behavior |
| --- | --- |
| `coedit init` | Write a starter `coedit.toml` in the current directory if missing. Checks start disabled. |
| `coedit doctor` | List configured checks, hook locations and observed event counts. Use `--json` for the checkout root, state directory and worker. |
| `coedit --as W1 read FILE` | Print up to 8 MiB and record the content hash. Reject larger files. |
| `coedit --as W1 claim FILE...` | Reserve every file together or none. Repeat to renew. Works for new paths too. |
| `coedit --as W1 release` | Release all of this worker's reservations, notify waiters and mark changed files unverified. |
| `coedit --as lead check NAME` | Release the caller's reservations and enqueue a check in one transaction. Add `--wait` to wait for the result. |
| `coedit --as W1 status --mine` | Show this worker's claims, unverified files, notices and recent checks. Omit `--mine` for the team view, or add `--json` for scripts. |
| `coedit --as lead check all --final` | Verify the integrated checkout after writers finish. Wait for the result and report observed changes outside the profile. |

Coedit looks for the nearest `coedit.toml` in the current directory or its ancestors. File arguments are relative to the caller's directory; pass `--` before filenames starting with a dash. The CLI reads its identity from `--as`, then `COEDIT_AGENT`, `CLAUDE_CODE_SESSION_ID` or `CODEX_THREAD_ID`, so give child workers explicit labels if they share a parent identity.

- `busy` means another worker has the file. Release your current group before waiting for more files, and work elsewhere until the handoff.
- `stale` means the file changed since your tracked read. Read the new version before editing again; ordinary shell reads such as `cat` do not record a version.
- `expired` means the lease elapsed. Re-read and reclaim the file before editing. A lead should check whether the worker is still drafting before taking over.

The CLI exits 0 on success, 2 on a busy or stale reservation, and 1 on other errors, including failed or stale blocking checks. Without `--wait`, a check returns as soon as it is queued; use `--wait` in runners that kill background processes when a tool call ends.

## Verification profiles

Enable trusted commands in `coedit.toml`. A Go project might use profiles like these:

```toml
lease_seconds = 180

[checks.api]
command = ["go", "test", "./api/..."]
inputs = ["go.mod", "go.sum", "api/**", "internal/**", "testdata/**"]

[checks.all]
command = ["go", "test", "./..."]
timeout = 600
```

Commands run from the project root as an argument list with no shell expansion. Leases default to 180 seconds and command timeouts default to 600 seconds. Run `coedit doctor` to confirm the profile names before running checks.

### Keep coupled edits together

Give one worker every file that must change together, such as a manifest and its lockfile.

```sh
coedit --as W1 claim go.mod go.sum
# Edit both files, run a quick compile or type check if needed, then release.
coedit --as W1 release
# Once files are released and nobody is editing, the lead runs the check.
coedit --as lead check api --wait
```

Claiming the whole group keeps another worker or a lead check from seeing a half-finished update. Running tests directly in a shell can still see unfinished edits and gets no Coedit retry.

### Input selection

- Patterns are relative to the project root: `*` and `?` match within a path component, and `**` crosses directories. Include every dependency the command reads, including assets, fixtures and scripts.
- Omit `inputs` to watch tracked and nonignored files in a Git checkout (or the whole tree outside Git). Explicit patterns can include ignored files; use `inputs = ["**"]` for the whole tree.
- `coedit.toml` always counts. Coedit skips `.git`, hashes symbolic links by link text and does not follow linked directories. Keep generated output outside the watched inputs.

### Queue and results

One check runs at a time per checkout. Requests for the same profile and configuration share a queued attempt, and a retry can share an execution and log with a newer request. Joining an already running command or a final check requires matching input hashes; each subscriber gets the result.

Run checks when nobody is editing. A queued check waits if anyone holds a claim on a file it watches. While a check is scanning or running, if someone claims or writes a watched file (or an input disappears), Coedit discards the run and starts the check over once active claims clear. An ordinary check gets one retry, even if the command failed; a second interruption marks it `stale`. Stale results list up to six affected paths or the workers blocking the check. The runner also rereads `coedit.toml` between jobs.

A final check (`--final`) requires all writers to release their files. It refuses a busy checkout and never retries if a watched file is claimed or changed during the run; wait for edits to settle and run it again, and review any uncovered changes separately.

The runner exits when idle, and a later submission resumes queued work after an interruption. Keep check commands repeatable because a crash can trigger another run.

## Launch a client

### Launcher trust

**Review the checkout, client settings and all enabled hooks before launching.**

- `coedit codex` adds `--dangerously-bypass-hook-trust` for this invocation, which applies to **all enabled hooks**, including hooks from other sources. New sandboxed sessions also get the checkout's Coedit state directory via `--add-dir`. Resume, fork and full-access invocations skip that automatic directory, so a resumed sandbox needs existing write access to the state directory.
- `coedit droid exec` adds `--trust-folder`, which also enables other project configuration. Pass `--require-folder-trust` or set `FACTORY_REQUIRE_FOLDER_TRUST=1` to keep Droid's folder trust check.
- The launchers leave user-level trust settings alone, and clients can still ask for workspace trust and tool approvals. To use a client's normal trust flow, [set up hooks manually](#manual-project-setup) and run the client directly.

From the project directory, launch a client with its usual arguments.

```sh
coedit codex
coedit codex resume --last
coedit claude
coedit droid
coedit agy
```

The launcher picks the nearest directory containing `coedit.toml` or `.git`, falling back to the working directory (Codex `-C`/`--cd` and Droid `--cwd` override the starting directory). It creates missing configuration and skills, merges Coedit's hook groups into existing settings, leaves customized skills untouched and starts the client. A single `--help`, `-h` or `--version` argument skips setup.

In a linked Git worktree, `coedit codex` passes Coedit's handlers through session options so the main checkout stays untouched. Use the launcher when resuming that worktree too.

### Manual project setup

```sh
coedit init --skills --hooks codex,claude
coedit doctor
```

Use `--hooks all` for every client. A bare `--skills` follows the selected hosts or defaults to `.agents/skills`; use `coedit init --skills all` for skills alone. Manual setup leaves conflicting files unchanged, and `coedit hooks HOST` prints generated settings for manual merging.

| Client | Project hook file | Skills directory | Observed tools |
| --- | --- | --- | --- |
| Codex | `.codex/hooks.json` | `.agents/skills` | File patches, including moves, and worker stop |
| Claude Code | `.claude/settings.json` | `.claude/skills` | Read, Edit, MultiEdit, Write, NotebookEdit and lifecycle events |
| Factory Droid | `.factory/hooks.json` | `.factory/skills` | Read, Create, Edit, ApplyPatch and lifecycle events |
| Antigravity CLI | `.agents/hooks.json` | `.agents/skills` | File reads, writes, edits, pre-invocation notices and conversation stop |

Review and enable project hooks in the client, then run `coedit doctor` before and after tool calls to confirm the event count increases. The first recognized labeled shell command binds the worker's label to its client identity; a standalone `coedit --as W1 status --mine` binds that label explicitly.

Give the [lead skill](skills/coedit-lead/SKILL.md) to the coordinator and the [worker skill](skills/coedit-worker/SKILL.md) to each worker. Hooks deliver short notices about handoffs, changed reads, waiting checks and lease deadlines. Reading status consumes pending notices for the calling worker, and reminders do not renew leases.

## Rex status pane

Inside Rex, the lead can open a right split without taking focus. The pane refreshes every two seconds and reads coordination state without consuming notices.

```sh
coedit pane open --title "Task board" --left Web --link HTTP --right API
coedit pane team lead doing "Integrate the task editor"
coedit pane team W1 doing "Implement task storage"
coedit pane verify Build todo "Run integration tests"
coedit pane note "Files released. Running integration tests."
coedit pane show
coedit pane finish
```

Use `todo`, `doing`, `blocked` or `done` for team and verification rows, and `open --history` to include earlier activity. When the current pane is ambiguous, pass the confirmed anchor with `coedit pane --block block:ID ACTION` on every call. Without an anchor, `open` skips pane creation. `finish` leaves the last frame visible.

## Privacy and limits

Coedit stores local state under `~/.cache/coedit/<checkout-id>`. To move it, give every participant the same absolute `COEDIT_STATE_DIR` outside the checkout. Worker labels, client identifiers, paths, file hashes, reservations and check history stay in the local registry.

Each executed check produces a raw log and a JSON record with its command arguments, working directory, inputs and fingerprint. **Keep credentials out of command arguments and test output.** Review logs before sharing them. Generated hook settings contain the local executable path.

Claims require cooperation. Use explicit claims for shell scripts, generators and editors without active hooks. Coedit cannot prevent external writes, isolate readers from in-progress edits or tell whether separate edits work together semantically. Review the combined diff and run an integration check before merging.

## Development

```sh
go mod verify
go vet ./...
go test -race ./...
```

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES) for dependency licenses.
