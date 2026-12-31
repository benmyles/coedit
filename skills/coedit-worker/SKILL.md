---
name: coedit-worker
description: Work on a scoped part of a shared checkout with Coedit, claim and release files, handle stale reads and run quick compile or type checks.
---

Pass your assigned label on every call (replace `W1` below). Start each turn with `coedit --as W1 status --mine` in its own shell call, using the literal label so the editor hook binds it to your worker. Read files freely, or run `coedit --as W1 read FILE` when you need a tracked read.

Prepare a small change. Right before writing, run `coedit --as W1 claim FILE...` for the whole set, then edit with your normal tools. If a file is busy, work on something independent instead of waiting while holding a conflicting subset. Re-read stale files before retrying and tell the lead about API changes.

When a hook warns of expiry, renew only the files you are still editing with `coedit --as W1 claim FILE...`. If a claim expires, re-read and reclaim the file before editing. When another worker or a check is waiting, finish the small change and release promptly; a long tool call can outlast a claim with no reminder.

Stick to quick LSP-style checks like compiling or type checking, and skip running tests or `coedit check` yourself. The lead runs the real checks and tests once files are released and sends failures back to whoever owns that code. When your edit is coherent, run `coedit --as W1 release` and report back. Do not claim files while the lead is running a check, because claiming a watched file makes the check start over. Fix failures the lead sends back. Always release on exit and do not undo other workers' changes.
