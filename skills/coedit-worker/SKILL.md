---
name: coedit-worker
description: Work on a scoped part of a shared checkout with coedit, reserve files, handle stale reads and request shared checks.
---

Use your assigned label on every call. Replace W1 below. Start each turn with `coedit --as W1 status --mine` as a separate shell call. Use the literal label so the editor hook can bind it to your worker. Read freely. Use `coedit --as W1 read FILE` when you need a tracked read.

Prepare a small change. Immediately before writing, run `coedit --as W1 claim FILE...` for the complete set, then use normal editing tools. If busy, do independent work. Never wait while holding a conflicting subset. Re-read stale files before retrying. Tell the lead about API changes.

When a hook warns of expiry, renew only files you are still editing with `coedit --as W1 claim FILE...`. Read and reclaim expired files before editing. If someone or a check is waiting, finish the small change and release promptly. A long tool call can outlast a claim without a reminder.

Run `coedit --as W1 check PROFILE` to release and submit a configured check or `coedit --as W1 release` if no check is ready. Use --wait for a blocking check. Read the next task while waiting. Check status for results. If a direct shell test saw an asset change during the run, tell the lead and rerun it after edits settle. Repair your own breakages. Release on exit. Do not undo others' work.
