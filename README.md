# Coedit

Coedit helps coding agents work in the same checkout. Workers reserve files before writing, learn when a file they read has changed, and share one queue for tests and builds. A local SQLite database holds the coordination state. No server is required.

You can use the CLI from any editor or shell. Optional hooks integrate with Codex, Claude Code, Factory Droid and Antigravity CLI. An optional Rex pane shows team progress.

**Only use the [client launchers](#launch-a-client) in projects you trust.** The Codex launcher bypasses hook trust for the invocation. The Droid launcher trusts the project folder for `exec` by default. Review [what the launchers enable](#launcher-trust) before using either.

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

The installer replaces an existing Coedit binary atomically. It refuses to replace symlinks and unrelated executables. Use `./bin/coedit install --dir DIR` to choose a different directory. Keep the installed path stable because generated hooks refer to it.

Git is optional for file coordination. Git-aware input filtering requires `git` on PATH. The [status pane](#rex-status-pane) requires Rex and Python 3 with SQLite support.

## Try two workers

Run this example in one shell. Each `--as` label represents a different worker in the same checkout.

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

Finish W1's edit. The check releases W1's reservation and waits for the result. W2 can see the handoff and read the new version.

```sh
printf 'ready\n' > message.txt
coedit --as W1 check all --wait
coedit --as W2 status --mine
coedit --as W2 read message.txt
coedit --as W2 claim message.txt
coedit --as W2 release
coedit --as lead check all --final
```

Skipping W2's second read would leave W2 with a stale version. Coedit would reject the claim even though W1 had already released the file.

## Work together

Give each worker a unique label across all clients sharing the checkout. Start each worker turn with a separate shell call such as `coedit --as W1 status --mine`. Use that same literal label throughout the turn.

| Command | Behavior |
| --- | --- |
| `coedit init` | Write a starter `coedit.toml` in the current directory if missing. Checks start disabled. |
| `coedit doctor` | List configured checks, hook locations and observed event counts. Use `--json` for the checkout root, state directory and worker. |
| `coedit --as W1 read FILE` | Print up to 8 MiB and remember the content hash. Larger files are rejected. |
| `coedit --as W1 claim FILE...` | Reserve every file together or none. Repeat to renew. New paths are allowed. |
| `coedit --as W1 release` | Release all of this worker's reservations, notify waiters and mark changed files unverified. |
| `coedit --as W1 check NAME` | Release reservations and enqueue a check in one transaction. Add `--wait` to wait for the result. |
| `coedit --as W1 status --mine` | Show this worker's claims, unverified files, notices and recent checks. Omit `--mine` for the team view. Add `--json` for scripts. |
| `coedit --as lead check all --final` | Verify the integrated checkout after writers finish. Wait for the result and report observed changes outside the profile. |

Coedit uses the nearest `coedit.toml` in the current directory or its ancestors. File arguments are relative to the caller's directory. Use `--` before filenames beginning with a dash. The CLI takes its identity from `--as`, then `COEDIT_AGENT`, `CLAUDE_CODE_SESSION_ID` or `CODEX_THREAD_ID`. Give children explicit labels if they share a parent identity.

- **Busy** means another worker has the file. Release your current group before waiting for additional files. Work elsewhere until the handoff.
- **Stale** means the file changed since your tracked read. Read the new version and reconsider your edit. Ordinary shell reads such as `cat` do not record a version.
- **Expired** means the lease elapsed. Re-read and reclaim the file before editing. A lead should check whether the worker is still drafting before taking over.

The CLI returns 0 for success, 2 for a busy or stale reservation, and 1 for other errors, including failed or stale blocking checks. An asynchronous check returns after submission. Use `--wait` in runners that terminate background processes at the end of a tool call.

## Verification profiles

Enable trusted commands in `coedit.toml`. For example, a Go project might use these profiles.

```toml
lease_seconds = 180

[checks.api]
command = ["go", "test", "./api/..."]
inputs = ["go.mod", "go.sum", "api/**", "internal/**", "testdata/**"]

[checks.all]
command = ["go", "test", "./..."]
timeout = 600
```

Commands run from the project root as an argument list without shell expansion. The default lease is 180 seconds. The default command timeout is 600 seconds. Run `coedit doctor` and confirm the profile names before assigning checks.

### Build related changes together

Give one worker the files that must change together. For example, claim a manifest and lockfile before editing either.

```sh
coedit --as W1 claim go.mod go.sum
# Complete both edits before submitting.
coedit --as W1 check api --wait
```

Other workers can submit the same check during the edit. It waits for relevant claims to clear. A direct shell build can still see unfinished changes and receives no Coedit retry.

### Input selection

- Patterns are relative to the project root. `*` and `?` match within a path component. `**` crosses directories. Include every dependency the command reads, including assets, fixtures and scripts.
- Omit `inputs` to include tracked and nonignored files in a Git checkout. Without Git, the default covers the whole tree. Explicit patterns can include ignored files. Use `inputs = ["**"]` for the whole tree.
- The configuration always counts. Coedit skips `.git`, hashes symbolic links by link text and does not traverse linked directories. Keep generated output outside the selected inputs.

### Queue and results

One check runs at a time per checkout. Requests with the same profile and configuration share a queued attempt. A retry and a newer request may share an execution and log. Joining an already running command or a final check requires matching input hashes. Each subscriber receives a result.

The runner rereads configuration between jobs, checks for edits during the scan, and compares inputs again after execution. An ordinary check gets one retry if inputs change, even when the command failed. A disappearing input counts as a change. Stale results identify up to six affected paths or the workers blocking the check.

A final check requires all writers to release their files. It declines a busy checkout and does not automatically retry a moving result. Wait for edits to settle and submit again. Review any uncovered changes separately.

The runner exits when idle. A later submission can resume queued work after an interruption. Use repeatable checks because a crash can cause another execution.

## Launch a client

### Launcher trust

**Review the checkout, client settings and all enabled hooks before launching.**

- `coedit codex` adds `--dangerously-bypass-hook-trust` for this invocation. It applies to **all enabled hooks**, including hooks from other sources. New sandboxed sessions also receive the checkout's Coedit state directory via `--add-dir`. Resume, fork and full-access invocations skip the automatic directory. A resumed sandbox needs existing write access to that state directory.
- `coedit droid exec` adds `--trust-folder`, which also enables other project configuration. Pass `--require-folder-trust` or set `FACTORY_REQUIRE_FOLDER_TRUST=1` to retain Droid's folder trust check.
- The launchers leave user-level trust settings alone. Clients can still ask for workspace trust and tool approvals. To use the client's normal trust flow, [set up hooks manually](#manual-project-setup) and run the client directly.

From the project to edit, launch one client with its usual arguments.

```sh
coedit codex
coedit codex resume --last
coedit claude
coedit droid
coedit agy
```

The launcher selects the nearest directory containing `coedit.toml` or `.git`, falling back to the working directory. Codex `-C` or `--cd` and Droid `--cwd` select the starting directory. The launcher creates missing configuration and skills, merges Coedit's hook groups with existing settings, and starts the client. Existing customized skills are kept. A single `--help`, `-h` or `--version` argument skips setup.

In a linked Git worktree, `coedit codex` supplies Coedit's handlers through session options so the main checkout stays untouched. Use the launcher when resuming that worktree too.

### Manual project setup

```sh
coedit init --skills --hooks codex,claude
coedit doctor
```

Use `--hooks all` for all clients. A bare `--skills` follows the selected hosts or defaults to `.agents/skills`. Use `coedit init --skills all` for skills alone. Manual setup leaves conflicting files unchanged. Use `coedit hooks HOST` to inspect or merge the generated settings.

| Client | Project hook file | Skills directory | Observed tools |
| --- | --- | --- | --- |
| Codex | `.codex/hooks.json` | `.agents/skills` | File patches, including moves, and worker stop |
| Claude Code | `.claude/settings.json` | `.claude/skills` | Read, Edit, MultiEdit, Write, NotebookEdit and lifecycle events |
| Factory Droid | `.factory/hooks.json` | `.factory/skills` | Read, Create, Edit, ApplyPatch and lifecycle events |
| Antigravity CLI | `.agents/hooks.json` | `.agents/skills` | File reads, writes, edits, pre-invocation notices and conversation stop |

Review and enable project hooks in the client. Run `coedit doctor` before and after tool calls to confirm the event count increases. The first recognized labeled shell command binds the worker's label to its client identity. A standalone `coedit --as W1 status --mine` makes that association explicit.

Give the [lead skill](skills/coedit-lead/SKILL.md) to the coordinator and the [worker skill](skills/coedit-worker/SKILL.md) to each worker. Hooks deliver short notices about handoffs, changed reads, verification and lease deadlines. Reading status consumes pending notices for the calling worker. Reminders do not renew leases.

## Rex status pane

Inside Rex, the lead can open a right split without taking focus. The pane refreshes every two seconds and reads coordination state without consuming notices.

```sh
coedit pane open --title "Task board" --left Web --link HTTP --right API
coedit pane team lead doing "Integrate the task editor"
coedit pane team W1 doing "Implement task storage"
coedit pane verify Build todo "Run integration tests"
coedit pane note "Checking the empty list"
coedit pane show
coedit pane finish
```

Use `todo`, `doing`, `blocked` or `done` for team and verification rows. Use `open --history` to include earlier activity. When the current pane is ambiguous, pass the confirmed anchor with `coedit pane --block block:ID ACTION` on every call. Without an anchor, `open` skips pane creation. `finish` leaves the last frame visible.

## Privacy and limits

Coedit stores local state under `~/.cache/coedit/<checkout-id>`. To relocate it, give every participant the same absolute `COEDIT_STATE_DIR` outside the checkout. Worker labels, client identifiers, paths, file hashes, reservations and check history stay in the local registry.

Each executed check produces a raw log and a JSON record with its command arguments, working directory, inputs and fingerprint. **Keep credentials out of command arguments and test output.** Review logs before sharing them. Generated hook settings contain the local executable path.

Claims require cooperation. Use explicit claims for shell scripts, generators and editors without active hooks. Coedit cannot prevent external writes, isolate readers from in-progress edits or establish that changes are semantically compatible. Review the combined diff and run an integration check before merging.

## Development

```sh
go mod verify
go vet ./...
go test -race ./...
```

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES) for dependency licenses.
