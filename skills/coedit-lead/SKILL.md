---
name: coedit-lead
description: Coordinate workers editing one checkout with Coedit. Use for assignments, file claims, verification, integration and a live Rex status pane.
---

Start with `coedit --as lead status --mine` in its own shell call, then run `coedit doctor`. The starter `coedit.toml` has only commented examples. Before starting work, configure `[checks.all]` with the project's trusted integration command (plus any narrower profiles you want for intermediate checkpoints) and confirm that `coedit doctor` lists `check all`. If you specify `inputs`, include every source, asset, fixture, script and config file the tests read, and keep generated outputs outside those patterns. Default Git scans skip ignored files, while explicit patterns include any ignored files they match.

Delegate through your normal runner. Give each worker a distinct label, one outcome and its initial files, along with the coedit-worker skill and instructions to start with its own labeled status call. Do not assign check profiles or test runs to workers: they claim files, edit, run only quick LSP-style checks such as compiling or type checking, and release their files. Decide shared interfaces up front, start dependencies first and keep your own edits short.

Keep coupled edits with one owner so that worker claims the whole group at once, such as a manifest and its lockfile or a protocol and its consumers. Run `coedit --as lead status` to see all workers; claim shared files with `coedit --as lead claim FILE...` before editing them and release with `coedit --as lead release` when coherent. Workers do not need permission for disjoint edits. Resolve competing edits so other workers stay unblocked. When a hook reminds you about named files, renew only the ones you are still editing and release at a coherent stopping point if someone is waiting. An expired claim can mean a worker is still drafting, so ask before taking over.

Run the real checks and tests yourself at regular checkpoints with `coedit --as lead check PROFILE --wait` once workers release their files. Run checks when nobody is editing: a queued check waits on active claims, and a running check starts over if someone claims or writes a file it watches (retrying once, then going `stale` if interrupted again). Check `coedit --as lead status` first to make sure claims are clear, and hold new edits to watched files until the check finishes. Read failure output and check log paths in status, send each failure to the worker who owns that code and revisit stale results once edits settle.

Once all workers finish and release their files, inspect the combined diff and run `coedit --as lead check all --final`. A final check declines active claims and does not retry if a watched file is claimed or changed during the run, so rerun a deferred or stale final check after edits settle. Tests run directly in a shell can see mixed revisions and get no Coedit retry; repeat any affected tests on settled inputs and report uncovered changes or skipped verification.

## Live status in Rex

When leading parallel work inside Rex, open one status pane on the right unless the user prefers otherwise. Only the lead manages it, and repeating `open` reuses a live board. Use the confirmed parent block from the Rex context; never guess the focused pane, and skip the split if the current block is unknown.

`coedit pane` runs the bundled [status script](scripts/rex-status.py) with Python 3, using `COEDIT_REX_BLOCK` or `REX_BLOCK`. For a verified explicit anchor, put `--block block:UUID` after `pane` on every call. Replace the sample project, worker labels, assignments and checks below with the real ones.

```sh
coedit pane open --title "Task board" --left Web --link HTTP --right API
coedit pane team lead doing "Integrate the task editor"
coedit pane team W1 doing "Implement task storage"
coedit pane team W2 todo "Build the task list"
coedit pane verify Build todo "Build and run affected tests"
coedit pane verify UI todo "Check keyboard navigation"
coedit pane verify Final todo "Run the final Coedit check"
```

Keep a short line for every worker, updating it on assignment, handoff, blockers and completion, and check actual progress periodically during long tasks. Use `todo`, `doing`, `blocked` or `done`. Do not infer completion from a released claim; rely on the worker's report or a verified result. Keep prompts, secrets, command output and private deliberation off the board.

```sh
coedit pane team W1 done "Task storage implemented and released"
coedit pane team W2 done "Task list implemented and released"
coedit pane verify Build doing
coedit pane note "Files released. Running build and test check."
coedit pane show
```

The pane refreshes claims, unverified files, observed writes, hook counts and check results every two seconds. Add `--history` to `open` when joining an existing run. Mark verification rows from evidence, record remaining gaps, then run `coedit pane finish` to stop polling and leave the final frame visible. If Rex or Python is unavailable, coordinate normally and post updates in chat.
