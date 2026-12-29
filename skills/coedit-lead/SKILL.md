---
name: coedit-lead
description: Coordinate workers editing one checkout with Coedit. Use for assignments, file claims, verification, integration and a live Rex status pane.
---

Run `coedit --as lead status --mine` as a separate shell call, then `coedit doctor`. The starter `coedit.toml` has only commented examples. Before assigning checks, configure `[checks.all]` with the project's trusted integration command and confirm that doctor lists `check all`. If you specify `inputs`, include every source, asset, fixture, script and configuration file the tests use. Keep generated outputs outside those patterns.

Delegate through your normal runner. Assign a distinct worker label, one outcome, initial files and a configured check profile to each worker. Pass the coedit-worker skill and tell each worker to start with its own labeled status call. Start dependencies first. Decide shared interfaces up front. Use short edits yourself.

Keep coupled edits together. Give a manifest and its lockfile, or a protocol and its consumers, one owner for the handoff. Have that worker claim the whole group at once. Route builds through a shared `check PROFILE --wait` with all relevant inputs. Direct builds can see mixed revisions. Default Git scans skip ignored outputs. Explicit patterns include ignored files that match.

Use `coedit --as lead status` to see all workers. Use `coedit --as lead claim FILE...` before changing shared files and `coedit --as lead release` when coherent. No worker needs your permission for disjoint edits. Resolve competing edits and keep other workers moving. Revisit stale results and route diagnostics to the right worker. Read check log paths in status.
Treat a hook reminder as a prompt to act on the named files. Renew only while editing. Release at a coherent stopping point if a worker or check is waiting. An expired claim can mean a worker is still drafting, so ask before taking over. Prefer focused checks while others write.

Once workers finish and release their files, inspect the combined diff and run `coedit --as lead check all --final`. Rerun a deferred or stale final check after edits settle. Tests run directly in a shell get no Coedit retry. Repeat any affected tests on settled inputs. Report uncovered changes or skipped verification.

## Live status in Rex

When leading parallel work inside Rex, open one status pane on the right unless the user prefers otherwise. Use the confirmed parent block from the Rex context. Never guess the focused pane. If the current block is unknown, skip the split. Only the lead manages it. Repeating `open` reuses a live board.

`coedit pane` runs the bundled [status script](scripts/rex-status.py) with Python 3. It uses `COEDIT_REX_BLOCK` or `REX_BLOCK`. For a verified explicit anchor, put `--block block:UUID` after `pane` on every call. Substitute the real project, worker labels, assignments and checks for the sample below.

```sh
coedit pane open --title "Task board" --left Web --link HTTP --right API
coedit pane team lead doing "Integrate the task editor"
coedit pane team W1 doing "Implement task storage"
coedit pane team W2 todo "Build the task list"
coedit pane verify Build todo "Build and run affected tests"
coedit pane verify UI todo "Check keyboard navigation"
coedit pane verify Final todo "Run the final Coedit check"
```

Keep a short line for **every** worker. Refresh it on assignment, handoff, blockers and completion. During long tasks, check actual progress periodically and update changed rows. Use `todo`, `doing`, `blocked` or `done`. Never infer completion from a released claim. Use a worker's actual report or a verified result. Avoid prompts, secrets, command output and private deliberation.

```sh
coedit pane team W1 done "Task storage tests passed"
coedit pane team W2 doing "Checking the empty list"
coedit pane verify Build doing
coedit pane note "Task list loads. Checking create and delete."
coedit pane show
```

The pane refreshes claims, unverified files, observed writes, hook counts and check results every two seconds. Add `--history` to `open` when joining an existing run. Mark verification rows from evidence, record remaining gaps, then run `coedit pane finish` to stop polling and leave the final frame visible. If Rex or Python is unavailable, continue normal coordination and give updates in chat.
