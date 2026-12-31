# Coedit2 implementation plan

Coedit2 replaces Coedit's in-place, stop-the-world check runner with instant **btrfs subvolume snapshots** and **preserved in-tree build cache subvolumes**. Workers claim, edit, run quick local compile/type checks, and release without ever pausing for tests. The lead decides when to run checks based on what workers are doing; checks start immediately with zero wait, run in an isolated snapshot with warm build caches, and report exactly which files were actively claimed at start or changed while the check ran.

This plan is designed to be handed directly to an implementing agent in this repository (or a fork/branch of it).

---

## 1. Naming and coexistence with Coedit

Because Coedit2 changes the filesystem requirements, snapshot model, and check semantics, rename the tool cleanly to `coedit2` so it can coexist with `coedit` during migration:

| Surface | v1 (`coedit`) | v2 (`coedit2`) |
| --- | --- | --- |
| Binary & install path | `coedit` (`~/.local/bin/coedit`) | `coedit2` (`~/.local/bin/coedit2`) |
| Project config | `coedit.toml` | `coedit2.toml` |
| State directory | `~/.cache/coedit/<sha256>` | `~/.cache/coedit2/<sha256>` |
| Env vars | `COEDIT_AGENT`, `COEDIT_STATE_DIR`, `COEDIT_HOOK_MODE`, `COEDIT_REX_BLOCK`, `COEDIT_BIN`, `COEDIT_TEST_CLI` | `COEDIT2_AGENT`, `COEDIT2_STATE_DIR`, `COEDIT2_HOOK_MODE`, `COEDIT2_REX_BLOCK`, `COEDIT2_BIN`, `COEDIT2_TEST_CLI` |
| Skills | `coedit-lead`, `coedit-worker` | `coedit2-lead`, `coedit2-worker` |
| Embedded skill paths | `skills/coedit-{lead,worker}/SKILL.md` | `skills/coedit2-{lead,worker}/SKILL.md`, `skills/coedit2-lead/scripts/rex-status.py` |
| Antigravity hook wrapper key | `"coedit"` | `"coedit2"` |
| Rex pane label / link default | `Coedit · <project>` / `COEDIT` | `Coedit2 · <project>` / `COEDIT2` |
| Hook shell parser (`identity.go`) | matches `coedit --as NAME` | matches `coedit2 --as NAME` |
| Binary replacement guard (`launch.go`) | `coedit` / `github.com/benmyles/coedit` | `coedit2` / `github.com/benmyles/coedit2` (also accept `github.com/benmyles/coedit` if built from the same Go module) |

Update `go.mod` module path if publishing as a separate repo, or keep `go.mod` and build with `go build -trimpath -o bin/coedit2 .` (make `installBinary` accept the module path in `go.mod`).

---

## 2. Filesystem requirements (hard requirement, no non-CoW fallback)

Coedit2 **requires Linux with btrfs** (or a compatible Linux filesystem supporting the same subvolume snapshot ioctls). Do **not** add a slow file-copy fallback for ext4/tmpfs; fail clearly and point to `coedit2 init` / `coedit2 doctor`.

Hard prerequisites checked at setup and enforced before runtime operations:

1. **Checkout root is a btrfs subvolume** (not merely a plain directory on a btrfs partition).
   - Detect in Go with zero subprocesses: `unix.Statfs(root, &st)` has `st.Type == BTRFS_SUPER_MAGIC` (`0x9123683e`), and `unix.Stat(root, &fi)` has `fi.Ino == 256` (`BTRFS_FIRST_FREE_OBJECTID`, the root inode of every btrfs subvolume).
2. **State directory (`~/.cache/coedit2/<id>` or `$COEDIT2_STATE_DIR/<id>`) is on the same btrfs filesystem** as the checkout root.
   - Verify `stRoot.Fsid == stState.Fsid` via `Statfs` (so snapshots across them are O(1) on the same filesystem).
3. **Unprivileged subvolume delete works (`user_subvol_rm_allowed`)**.
   - Linux allows non-root users to create and snapshot btrfs subvolumes by default, but deleting a subvolume requires the `user_subvol_rm_allowed` mount option on the btrfs mount (e.g. `/home`).
   - Verify directly by creating and immediately deleting a tiny probe subvolume under `<state>/.probe-<pid>` (or checking `/proc/mounts` for diagnostics while trusting the live probe as the source of truth).

### Refusal gate

- **Always allowed even before setup:** `coedit2 init`, `coedit2 doctor`, `coedit2 install`, `coedit2 hooks HOST`, `coedit2 --version`, `coedit2 --help`.
- **Refuse with a clear error pointing to `coedit2 init` / `coedit2 doctor` if prerequisites fail:** `coedit2 check`, `coedit2 claim`, `coedit2 read`, `coedit2 release`, `coedit2 status`, `coedit2 codex|claude|droid|agy`.
  - Keep the runtime gate fast (<1ms): check `statfs` + `fi.Ino == 256` + `Fsid` match on `openApp`, and verify `user_subvol_rm_allowed` (from `/proc/mounts` or a cached verified flag in SQLite keyed by mount options/boot ID, re-probing if uncertain). Never run a slow directory walk in the gate.

---

## 3. Snapshot and build-cache architecture (Option B: O(1) subvolume snapshots + nested cache subvolumes)

### Why this design

Real repositories can contain over a million files (for example, an Elixir + Node + Rustler checkout with `_build`, `deps`, `node_modules`, `.data`, and `target`). Per-file `cp --reflink` takes tens of seconds to clone and delete. A btrfs subvolume snapshot is O(1) (~5–20ms) regardless of file count and atomically captures everything in the checkout (tracked files, `.git`, `.env`, `deps/`, `node_modules/`, `vendor/`, etc.).

To keep **in-tree build caches** warm across checks (Elixir `_build`, Cargo `target`, `.pytest_cache`, `.next/cache`, etc.) without rebuilding them from the live checkout's stale or dev-only caches on Check #2..N, each configured cache directory is managed as a **nested btrfs subvolume**:

- On btrfs, `btrfs subvolume snapshot <src> <dst>` **does not recurse into nested subvolumes**; it leaves an empty stub directory at `<dst>/<cache_dir>` in O(1).
- Replacing that empty stub with `btrfs subvolume snapshot <prev>/<cache_dir> <dst>/<cache_dir>` carries forward the entire warm build cache from the previous check in **O(1) (~5ms)** with zero file copying.
- Out-of-tree caches (**Jato** in `~/.cache/jato`, **Go** in `~/.cache/go-build`) stay warm automatically because the active snapshot always swaps into the **same fixed path** `~/.cache/coedit2/<id>/work` before every check runs.

### Directory layout under `<state>` (`~/.cache/coedit2/<checkout-id>/`)

```text
<state>/
  state.sqlite        # coordination + snapshot metadata
  queue.lock          # single active check per checkout
  background.lock     # background drain guard
  runner.log
  check-<id>-<n>.log
  check-<id>-<n>.log.json
  work/               # fixed-path active snapshot subvolume (check cwd)
    _build/           # nested subvolume (carried forward from previous work)
    target/           # nested subvolume (carried forward from previous work)
  staging/            # transient subvolume built before atomic swap into work/
  prev/               # transient previous work/ held briefly during swap, then deleted
```

### Snapshot swap lifecycle (for every check)

All snapshot operations run under `queue.lock` (already serialized, one check at a time per checkout).

1. **Recover from any prior crash before starting:**
   - If `staging/` exists, recursively delete nested subvolumes inside it (deepest first), then delete `staging/`.
   - If `work/` is missing and `prev/` exists (crashed between `rename(work, prev)` and `rename(staging, work)`), restore `rename(prev, work)` so warm caches are never lost.
   - If both `work/` and `prev/` exist, delete `prev/` (deepest nested subvolumes first).
2. **Capture start metadata (zero wait for normal checks):**
   - For `--final`: verify **zero active leases** across the whole checkout (`errBusy` if any worker holds a claim), same strict rule as v1.
   - For normal checks: **do not wait** on active leases. Record `seq0 = max(history.id)` and `claimedAtStart` (all active leases matching the profile's inputs, with their owners).
3. **Create `<staging>` in O(1):**
   - `btrfsSnap(a.root, staging, false)` (~5–15ms).
4. **Attach warm `cache_dirs` in O(1) (sorted shallowest-first):**
   - For each `dir` in `cfg.CacheDirs` (plus any profile-specific `profile.CacheDirs`):
     - Ensure parent directory of `staging/<dir>` exists.
     - Remove `staging/<dir>` if it exists:
       - If `a.root/<dir>` is a nested subvolume (the normal post-`init` state), `staging/<dir>` is an **empty stub directory**, so `os.Remove` succeeds in O(1).
       - If `a.root/<dir>` was recreated as a plain directory (e.g., after `rm -rf target && cargo check`), remove the plain directory in `staging/<dir>` and record a warning for `doctor`.
     - Populate `staging/<dir>` as a nested subvolume:
       - **Check #2..N (`work/<dir>` exists and is a subvolume):** `btrfsSnap(work/<dir>, staging/<dir>, false)` (~5ms — carries forward the warm check cache!).
       - **Check #1 (`work/<dir>` does not exist yet):**
         - If `a.root/<dir>` exists and is a nested subvolume: `btrfsSnap(a.root/<dir>, staging/<dir>, false)` (~5ms — seeds Check #1 from the live checkout's existing build cache!).
         - Else if `a.root/<dir>` exists as a plain directory: create `btrfsCreate(staging/<dir>)` and one-time reflink-copy (`FICLONE`, preserving mtimes/symlinks/modes) from `a.root/<dir>` -> `staging/<dir>`.
         - Else (`a.root/<dir>` does not exist yet): `btrfsCreate(staging/<dir>)` (~2ms empty subvolume ready for the build tool to populate).
   - Record every nested subvolume created inside `staging` in SQLite (`snapshot_subvols(root_name, rel_path)`).
5. **Attach `cache_files` (single-file caches like `tsconfig.tsbuildinfo`):**
   - For each `file` in `cfg.CacheFiles` (and `profile.CacheFiles`): if `work/<file>` exists, replace `staging/<file>` via `FICLONE` from `work/<file>` (preserving mtime).
6. **Atomic swap into the fixed `work/` path:**
   - If `work/` exists: `os.Rename(work, prev)`.
   - `os.Rename(staging, work)` (updates `snapshot_subvols` root_name accordingly).
   - Delete `prev/` (delete all nested subvolumes inside `prev/` deepest-first, then delete `prev/`).
   - Record snapshot elapsed milliseconds and preserved cache list in job metadata.
7. **Scan inputs inside `work/` (isolated from live writes!):**
   - Run `scanIn(work, profile)` against `work/` (NOT `a.root`!). Because `work/` is immutable to workers, scanning never fails with `errStale: input disappeared`.
   - Note: `gitDefaults` / `inputFilter` runs `git ls-files` inside `work/`, skipping ignored dirs so scanning touches only tracked/non-ignored source files (~20–50ms even when ignored dirs have 1M+ files).
8. **Run the check command inside `work/`:**
   - `cmd.Dir = work` (same timeout, process-group kill, stdout+stderr -> `check-<id>-<attempt>.log`).
   - Workers continue claiming, editing, running quick compile/type checks, and releasing freely in `a.root` throughout the entire run.
   - **Never interrupt, retry, or invalidate a normal check** because of concurrent edits in `a.root`.
9. **Compute post-check delta and update `dirty`:**
   - Scan watched inputs in live `a.root` (tolerant of files disappearing mid-scan: mark a vanished file as changed rather than failing the check!).
   - Compare `before` (hashes tested in `work/`) against `afterLive` (current hashes in `a.root`), combined with `history` writes since `seq0` and active `leases` at completion (`claimedAtEnd`):
     - `inFlightAtStart`: files in `claimedAtStart` matching profile inputs (with worker labels).
     - `changedDuring`: files where `afterLive[f] != before[f]` OR written in `history` since `seq0` (matching profile inputs, annotated with latest writer from `history`/`dirty` when known).
     - `editingNow`: files in `claimedAtEnd` matching profile inputs (with worker labels).
   - **For normal checks (`final == false`):**
     - State is always the command's real outcome (`passed` or `failed`) — never downgraded to `stale` by concurrent worker edits.
     - If `passed`, delete `f` from `dirty` **only if** `ps.matches(f)` AND `f` is not in `inFlightAtStart`, `changedDuring`, or `editingNow`. Everything else remains in `dirty` (unverified).
     - Persist snapshot timing, `caches_preserved`, `in_flight_at_start`, `changed_during`, and `editing_now` in `check-<id>-<attempt>.log.json` and in a compact summary column/note on `jobs`.
     - Print a clear delta block right after the `#<id> passed|failed <log>` line when waiting (`--wait`):
       ```text
       #4 passed /home/ben/.cache/coedit2/.../check-4-0.log (snapshot 14ms, caches: _build, target)
         editing at snapshot start: crates/a/src/lib.rs (W1)
         changed during check (not in this run): crates/b/src/api.rs (W2), web/src/App.tsx (W3, editing)
       ```
       (If all three lists are empty, print `  snapshot clean (no concurrent edits during check)`.)
   - **For final checks (`--final`):**
     - Still runs inside the warm `work/` snapshot (fast!).
     - If `changedDuring` or `editingNow` is non-empty (or `work` mutated a watched input), mark the job `stale` (no retry), list the changed paths, and do not clear `dirty`.
     - If clean and `passed`, clear matching `dirty` files and run `coverage()` to report any unverified tracked changes outside the profile.

### Btrfs implementation details (`btrfs_linux.go`)

Implement direct Linux ioctls (zero dependency on `btrfs-progs` CLI) in `btrfs_linux.go` (`//go:build linux`):

- `BTRFS_SUPER_MAGIC = 0x9123683e`
- `BTRFS_FIRST_FREE_OBJECTID = 256`
- `FICLONE = 0x40049409` (single-file CoW reflink for `cache_files` and initial plain-dir -> subvolume conversion)
- `BTRFS_IOC_SUBVOL_CREATE_V2 = 0x50009418`
- `BTRFS_IOC_SNAP_CREATE_V2 = 0x50009417`
- `BTRFS_IOC_SNAP_DESTROY_V2 = 0x5000943f` (uses `btrfs_ioctl_vol_args_v2`; if an older kernel returns `ENOTTY`, fall back to `BTRFS_IOC_SNAP_DESTROY = 0x5000940f` with the v1 struct `btrfs_ioctl_vol_args`: `fd int64`, `name [4088]byte`, also 4096 bytes)
- Struct layout for `btrfs_ioctl_vol_args_v2` (4096 bytes): `fd int64`, `transid uint64`, `flags uint64`, `unused [4]uint64`, `name [4040]byte` (`BTRFS_SUBVOL_NAME_MAX + 1`; use `flags = 0` for writable or `BTRFS_SUBVOL_RDONLY = 1 << 1` for read-only).
- Helper functions:
  - `isBtrfs(path string) (bool, unix.Statfs_t, error)`
  - `isSubvolume(path string) (bool, error)` — checks `isBtrfs` + `Stat.Ino == 256` (and ensures `path` is a directory, not a symlink).
  - `sameFilesystem(a, b string) (bool, error)` — compares `Statfs_t.Fsid`.
  - `createSubvolume(path string) error` — opens parent dir fd, passes `filepath.Base(path)` in `vol_args_v2`.
  - `snapshotSubvolume(src, dst string) error` — opens `src` fd and `filepath.Dir(dst)` fd, passes `fd = src.Fd()` and `name = filepath.Base(dst)`.
  - `deleteSubvolume(path string) error` — opens parent dir fd, passes `filepath.Base(path)`.
  - `deleteSubvolumeTree(root string, knownNested []string) error`: discovers any nested subvolumes (combining `knownNested` with walking/probing `Ino == 256` on directories if `ENOTEMPTY` occurs), sorts deepest-first, deletes each nested subvolume, then deletes `root`.
  - `cloneFile(src, dst string) error`: opens `src` `O_RDONLY`, creates a temp file in `filepath.Dir(dst)`, calls `FICLONE`, copies mode and mtime (`Chtimes`), and atomically renames to `dst`.
  - `probeSubvolDelete(stateDir string) error`: creates `<stateDir>/.coedit2-probe-<pid>` as a subvolume and deletes it, classifying `EPERM` clearly as missing `user_subvol_rm_allowed`.
  - `mountInfo(path string) (mountPoint, fsType, opts string, err error)`: parses `/proc/self/mountinfo` (longest mount-point prefix match) for `init` and `doctor` diagnostics.

---

## 4. Configuration format (`coedit2.toml`)

```toml
lease_seconds = 180

# In-tree build cache directories preserved across snapshots as nested btrfs subvolumes.
# Detected automatically by `coedit2 init`.
cache_dirs = ["_build", "target"]

# Optional single-file build caches preserved via FICLONE across snapshots.
# cache_files = ["tsconfig.tsbuildinfo"]

[checks.all]
command = ["mix", "test"]
# inputs = ["lib/**", "test/**", "config/**", "mix.exs", "mix.lock"]
# cache_dirs = []     # optional extra profile-specific cache dirs
# cache_files = []    # optional extra profile-specific cache files
timeout = 600
```

Validation rules in `checkout.go`:
- Every `cache_dirs` and `cache_files` entry must be a clean, relative local path inside the checkout (`filepath.IsLocal`), not `.` and not `.git` or inside `.git/`.
- No overlapping parent/child duplicates unless intentional (handle nested cache dirs cleanly by sorting by depth ascending on create/snapshot and descending on delete).
- Reject unrecognized TOML keys (preserve existing strict `meta.Undecoded()` check).

---

## 5. Interactive `coedit2 init` (guided, automatic, step-by-step confirmation)

Make `coedit2 init` do all the heavy lifting so setting up any repo is effortless and safe. Every step prints a clear explanation of **what it checked, why it matters, and exactly what it will do**, then asks the user to confirm (`[Y/n]` for safe/recommended steps, `[y/N]` for destructive or privileged steps like `sudo` or deleting the backup).

Flags:
- `coedit2 init` — interactive guided setup for the current project directory.
- `--yes` — accept default safe confirmations non-interactively (never runs `sudo` silently unless explicitly allowed; prints manual commands if privilege is needed).
- `--dry-run` — inspect everything and print the full step-by-step plan without changing anything.
- `--skills [HOSTS]` / `--hooks HOSTS` — still supported for explicit/scripted host selection, plus `--update-skills` to refresh outdated bundled skills in place.

### Interactive setup steps

#### Step 1: Filesystem and state directory check
- Locate project root (nearest `.git` or current directory; still refuse `$HOME`).
- Check that the project directory is on `btrfs` (`statfs`). If not, stop immediately with a clear explanation of what filesystem was found and why Coedit2 requires btrfs.
- Compute state directory (`~/.cache/coedit2/<id>` or `$COEDIT2_STATE_DIR/<id>`) and confirm it is on the same btrfs filesystem (`Fsid` match). If on a different filesystem, explain the issue and tell the user to export `COEDIT2_STATE_DIR` on the same btrfs mount (e.g. a sibling cache directory on that mount).

#### Step 2: Unprivileged subvolume cleanup (`user_subvol_rm_allowed`)
- Run `probeSubvolDelete(stateDir)`.
- If it passes -> print `OK: unprivileged btrfs snapshot create and delete work on <mountPoint>`.
- If it fails with `EPERM`:
  - Show the current mount line for `<mountPoint>` from `/proc/self/mountinfo`.
  - Explain clearly: btrfs lets you create snapshots without root, but deleting old snapshots needs `user_subvol_rm_allowed` on `<mountPoint>`.
  - Show the exact commands needed:
    1. Live remount now: `sudo mount -o remount,user_subvol_rm_allowed <mountPoint>`
    2. Persist across reboots: add `user_subvol_rm_allowed` to the `<mountPoint>` options in `/etc/fstab`.
  - Prompt `[y/N]` to run the live `sudo mount -o remount,...` command now (and display the exact `/etc/fstab` edit separately — do not silently edit `/etc/fstab` without explicit preview + confirmation).
  - Re-run `probeSubvolDelete` to confirm it passes before continuing.

#### Step 3: Convert checkout directory into a btrfs subvolume
- Check `isSubvolume(root)`.
- If already a subvolume -> print `OK: <root> is already a btrfs subvolume`.
- If it is a plain directory:
  - Explain clearly: converting `<root>` into a btrfs subvolume lets Coedit2 snapshot the whole tree in ~10ms with zero extra disk space.
  - Explain the exact conversion steps:
    1. Create `<parent>/<name>.coedit2-subvol` as a btrfs subvolume.
    2. Clone every file from `<root>` into `<name>.coedit2-subvol` using `FICLONE` (zero extra data blocks; preserves permissions, symlinks, xattrs, mtimes; skips sockets/FIFOs with a note; prints progress if >5,000 entries).
    3. Swap `<root>` -> `<name>.coedit2-backup` and `<name>.coedit2-subvol` -> `<root>`.
    4. Verify the swapped subvolume (`isSubvolume`, `.git` intact, entry count matches).
    5. Ask whether to remove `<name>.coedit2-backup` now (`[y/N]`) or keep it for manual inspection.
  - Confirm `[Y/n]` before starting.
  - Important note printed right after swap: tell the user that any already-open shells or editors whose working directory was `<root>` should run `cd "$PWD"` (or reopen) so their cwd inode points at the new subvolume.

#### Step 4: Auto-detect in-tree build cache directories (and convert them to nested subvolumes)
- Scan the checkout (root plus monorepo subdirs 1–2 levels deep, skipping `.git`, `node_modules`, `vendor`, `_build`, `target`, `.data`) for project manifests and known in-tree caches:

| Ecosystem | Detection trigger | Detected `cache_dirs` | Detected `cache_files` / notes |
| --- | --- | --- | --- |
| Elixir / Phoenix | `mix.exs` | `_build` | Note: `deps/` stays in the main subvolume so `mix deps.get` updates are always captured in snapshots; also scan `native/*/Cargo.toml` for Rustler `native/*/target`. |
| Rust (Cargo / Jato) | `Cargo.toml` | `target` | If `jato` is on PATH, note `jato dev` already stores its private cache in `~/.cache/jato` and stays warm via the stable snapshot path; `target` keeps `cargo` / `jato cargo` warm. |
| Node / JS / TS / Web | `package.json` / `tsconfig.json` / framework configs | `.next/cache`, `.turbo`, `.nuxt`, `.svelte-kit`, `.parcel-cache`, `.astro`, `node_modules/.cache`, `node_modules/.vite` (only include dirs that exist or match the detected framework!) | Existing `*.tsbuildinfo` files -> `cache_files`. Note `node_modules` stays in the main subvolume so `npm install` updates are captured. |
| Python | `pyproject.toml`, `pytest.ini`, `setup.py` | `.pytest_cache`, `.mypy_cache`, `.ruff_cache`, `.hypothesis` | Warn if `.venv` has editable `.pth` files pointing to absolute checkout paths. |
| Go | `go.mod` | *(none needed)* | Note `GOCACHE` / `GOMODCACHE` are out-of-tree and stay warm automatically. |
| Zig | `build.zig` | `.zig-cache`, `zig-out` | |
| Java / Gradle / Maven | `build.gradle*`, `pom.xml` | `.gradle`, `build`, `target` | |
| C / C++ / CMake / Meson | `CMakeLists.txt`, `meson.build` | `build`, `builddir` | (Only if directory exists or listed in `.gitignore`.) |
| Swift | `Package.swift` | `.build` | |
| OCaml / Dune | `dune-project` | `_build` | |
| Haskell | `*.cabal`, `stack.yaml` | `dist-newstyle`, `.stack-work` | |
| Ruby / Rails | `Gemfile` + `config/application.rb` | `tmp/cache` | |

- Present each detected cache directory with its reason and current state (e.g. `existing plain dir (4,501 entries)` vs `already nested subvolume` vs `not created yet — will create empty nested subvolume`).
- Let the user confirm `[Y/n]` (or deselect/add custom paths).
- For each confirmed cache dir that is not already a nested subvolume inside `<root>`:
  - If missing: `createSubvolume(root/<dir>)`.
  - If existing plain dir: create `<dir>.coedit2-subvol`, reflink-copy contents preserving mtimes/modes/symlinks, swap, delete backup.
  - Explain clearly: making these nested subvolumes keeps snapshots O(1) (~5ms) and keeps test build caches warm across checks without colliding with workers' live edits.

#### Step 5: Configure `coedit2.toml`
- If `coedit2.toml` does not exist:
  - Suggest a default `[checks.all]` command based on the detected ecosystem (e.g., `["mix", "test"]`, `["jato", "dev", "test"]` if `jato` is on PATH else `["cargo", "test"]`, `["go", "test", "./..."]`, `["npm", "test"]`, `["pytest"]`), or leave commented if multiple/unclear.
  - Populate `cache_dirs` (and `cache_files` if any) from Step 4.
  - Print the full proposed `coedit2.toml` and ask `[Y/n]` to write it.
- If `coedit2.toml` already exists:
  - Show any newly detected `cache_dirs` missing from `coedit2.toml` and ask before adding them (never clobber existing custom profiles).

#### Step 6: Install skills and hooks for detected clients
- Check which clients (`claude`, `codex`, `droid`, `agy`) are installed on `PATH` or already have project directories (`.claude`, `.codex`, `.factory`, `.agents`).
- Show which skills (`coedit2-lead`, `coedit2-worker`, `rex-status.py`) and hook configs will be created or merged (using the existing safe JSON hook merger from `merge.go`), and ask `[Y/n]` to install them.
- If existing project skills match an older bundled version (or differ), show whether they are outdated and ask whether to update them.

#### Step 7: Final verification
- Automatically run `coedit2 doctor` at the end of `init` so the user immediately sees everything green (or any remaining warning).

---

## 6. Comprehensive `coedit2 doctor`

`coedit2 doctor [--json] [--clean]` inspects the full stack, prints structured stats/details, highlights every issue with its fix, and exits `1` if any hard requirement fails (`0` if healthy, even with non-blocking warnings).

Output sections (human-readable plain text; `--json` returns the structured equivalent):

1. **Checkout & Filesystem**
   - `checkout` path, filesystem type (`btrfs`), mount point, mount options
   - `subvolume` status (`ok, root subvolume` vs `ERROR: plain directory — run coedit2 init`)
   - `state` directory path, filesystem match (`same btrfs` vs `ERROR: different filesystem`), free disk space on that filesystem
   - `subvol delete` (`ok, user_subvol_rm_allowed` vs `ERROR: EPERM — enable user_subvol_rm_allowed on <mount>`)
   - `worker` identity and `lease` duration
2. **Snapshots & Build Caches**
   - `work` snapshot status (`ready` / `not created yet`), last snapshot timestamp, last snapshot duration (ms), total snapshots run, leftover `staging`/`prev` subvolumes (auto-cleaned with `--clean`)
   - For each configured `cache_dirs` entry: live checkout state (`nested subvolume` / `WARN: plain directory` / `missing`) and `work` snapshot state (`warm subvolume` / `unseeded`)
   - Any auto-detected cache directories present in the checkout that are **not** listed in `cache_dirs` (`WARN: detected <dir> not in cache_dirs`)
3. **Check Profiles & Stats**
   - Each configured `[checks.<name>]`: command, input scope (Git default vs explicit globs), timeout
   - Check summary stats from SQLite: total runs, passed / failed / stale counts, average snapshot time (ms), average run duration, most recent check result and delta
4. **Coordination Activity**
   - Active claims count (and holders if any), unverified (`dirty`) files count
   - Historical counts from `history`: claims, writes, releases, busy conflicts, stale-read catches, lease expirations
5. **Clients, Hooks & Skills**
   - Table for `codex`, `claude`, `droid`, `agy`: hook status (`configured`, `missing`, `other settings`, `via launcher`), config path, observed hook call count, and skill sync status (`up to date`, `outdated`, `missing`)
6. **Issues**
   - Clear list of every `ERROR:` (blocks running Coedit2) and `WARN:` (non-blocking) with the exact command to resolve it, or `No issues found.`

---

## 7. Queue, status, hooks, and Rex pane updates

### Check queue (`checks.go`, `queue.go`, `progress.go`, `store.go`)

- Remove the `attempt = 0 -> 1` retry-on-concurrent-edit loop for normal checks (concurrent edits in `a.root` no longer invalidate a snapshot check!).
- Remove `blockedCheck` nudges for normal checks in `nudges.go` (since normal checks no longer wait on worker claims! Keep `waiting` nudges for file-to-file worker contention and `expiry` nudges for leases; only nudge for `--final` if ever queued).
- Keep single-check serialization (`queue.lock`) and coalescing of identical queued requests.
- Add columns/tables in `state.sqlite` (clean schema in `store.go`):
  - `snapshot_subvols(root TEXT, path TEXT, PRIMARY KEY(root, path))` — tracks nested subvolumes inside `work`, `staging`, `prev` for leak-proof cleanup.
  - `snapshot_stats` or columns on `jobs`: `snap_ms INTEGER`, `caches TEXT`, `in_flight TEXT`, `changed_during TEXT`, `editing_now TEXT` (or JSON metadata in `jobs.meta`) so `coedit2 status` and `coedit2 doctor` can display snapshot speed and deltas cleanly.
- Update `coedit2 status` output to show recent check results alongside any concurrent-edit delta summary (e.g. `#4 passed all (14ms snap; 2 files changed during run)`) and keep `dirty` accurate.
- Update `rex-status.py`:
  - Read `coedit2` binary (`COEDIT2_BIN` / `shutil.which("coedit2")`), label `Coedit2 · <project>`, link `COEDIT2`.
  - Show latest check snapshot time and whether files changed since the last check.

---

## 8. Skills and documentation updates (follow `humanizer` prose style)

Write all skill prose, README sections, and CLI messages in plain, direct language (no AI tells: no not-X-but-Y staging, no one-line closers, no em/en dashes, no forced triads, no stock AI words, no decorative bold labels).

### `skills/coedit2-lead/SKILL.md`
- Start with `coedit2 --as lead status --mine` (separate shell call), then `coedit2 doctor` (confirm btrfs subvolume, `user_subvol_rm_allowed`, warm cache subvolumes, and `[checks.all]`).
- Assign each worker a distinct label, one outcome, initial files, and the `coedit2-worker` skill. Do not assign check profiles or test runs to workers.
- Explain the worker role: workers claim files, edit, run only quick LSP-style checks (compiling or type checking), and release.
- Explain the lead's check timing and zero-wait snapshots:
  - **You decide when the time is good to run checks** by watching what workers are doing in `coedit2 --as lead status` (for example, after a worker releases a coherent milestone or coupled change).
  - Normal checks (`coedit2 --as lead check PROFILE --wait`) start with **zero wait** in an instant btrfs snapshot with preserved build caches. Workers do **not** need to stop editing while a check runs, and their edits do not restart or invalidate the check.
  - When a check finishes, read the failure output/log paths **and** the delta lines (`editing at snapshot start` and `changed during check`) so you know exactly which edits the result covers and which files remain unverified. Send each failure to the worker who owns that code.
- Final verification: once all workers finish and release their files, inspect the combined diff and run `coedit2 --as lead check all --final` (strict: refuses active claims and goes `stale` if anything changes during the final run).
- Rex live status pane instructions updated to `coedit2 pane ...`.

### `skills/coedit2-worker/SKILL.md`
- Pass assigned label on every call (`coedit2 --as W1 ...`), start each turn with `coedit2 --as W1 status --mine` in its own shell call.
- Claim the full file set right before writing, edit with normal tools, handle busy/stale/expiry.
- Run only quick LSP-style checks (compiling or type checking). Do not run test suites or `coedit2 check` yourself.
- Release with `coedit2 --as W1 release` when your edit is coherent and report back.
- You can keep claiming and editing while the lead runs periodic checks (checks run in an isolated btrfs snapshot). Release promptly when another worker is waiting on your file or when the lead asks for a quiet tree for `--final`.
- Fix failures the lead sends back. Always release on exit and do not undo other workers' changes.

### `README.md`
- Rewrite for Coedit2: btrfs subvolume prerequisite, guided `coedit2 init`, `coedit2 doctor`, zero-wait snapshot checks with preserved nested cache subvolumes, delta reporting, lead/worker division of labor, client launchers (`coedit2 claude|codex|droid|agy`), Rex status pane.

---

## 9. Suggested file layout

Keep the clean, flat Go package structure of `coedit`:

- `main.go` — CLI entrypoint, `coedit2` usage text, subcommand dispatch (`init`, `doctor`, `install`, `hooks`, `hook`, `pane`, `read`, `claim`, `release`, `check`, `status`, `_drain`, client launchers).
- `btrfs_linux.go` — btrfs `statfs`/subvolume detection, `createSubvolume`, `snapshotSubvolume`, `deleteSubvolumeTree`, `cloneFile` (`FICLONE`), `probeSubvolDelete`, `/proc/self/mountinfo` parser.
- `snapshot.go` — persistent `work`/`staging`/`prev` O(1) swap manager, nested cache subvolume preservation, `cache_files` cloning, crash recovery, snapshot delta computation.
- `detect.go` — project ecosystem and in-tree build cache auto-detection (`mix.exs`, `Cargo.toml`, `package.json`, `pyproject.toml`, `go.mod`, etc.) plus candidate check command suggestions.
- `init.go` — interactive step-by-step `coedit2 init` flow (`--yes`, `--dry-run`, `--skills`, `--hooks`, `--update-skills`), checkout-to-subvolume conversion, cache-dir-to-nested-subvolume conversion, `coedit2.toml` generation.
- `doctor.go` — comprehensive `coedit2 doctor [--json] [--clean]` checks, stats, skill staleness check, issues list, and fast runtime prerequisite gate.
- `checkout.go` — `coedit2.toml` parsing (`lease_seconds`, `cache_dirs`, `cache_files`, `[checks.*]`), `openApp`, state dir under `~/.cache/coedit2`.
- `checks.go`, `queue.go`, `progress.go`, `store.go` — zero-wait snapshot check execution, strict `--final`, selective `dirty` clearing, delta reporting, SQLite schema.
- `hooks.go`, `events.go`, `identity.go`, `merge.go`, `codex.go`, `launch.go`, `nudges.go`, `inputs.go` — renamed to `coedit2`, updated nudges/hooks/launchers.
- `skills/coedit2-lead/SKILL.md`, `skills/coedit2-lead/scripts/rex-status.py`, `skills/coedit2-worker/SKILL.md`.

---

## 10. Verification and test plan

Because `/tmp` on Fedora is `tmpfs` while `/home` and `/var/tmp` are `btrfs`, add a test helper `btrfsTestDir(t)` that locates a btrfs directory supporting unprivileged subvolume create/delete (checking `COEDIT2_TEST_BTRFS_DIR`, then `$HOME/.cache/coedit2-test`, then `/var/tmp`), creates a per-test subvolume, and deletes it in `t.Cleanup`.

Required automated tests (`go test -race ./...`):

1. **Btrfs requirement enforcement (`btrfs_test.go`):**
   - Running on a non-btrfs dir (e.g. `t.TempDir()` on `/tmp` tmpfs) fails clearly in both runtime commands and `coedit2 doctor`.
   - Running on a plain directory inside btrfs (not a subvolume) fails clearly and instructs `coedit2 init`.
   - Running with `COEDIT2_STATE_DIR` on a different filesystem fails clearly.
2. **O(1) snapshot & cache preservation (`snapshot_test.go`):**
   - Check #1 captures tracked, untracked, and ignored files (`.env`, `deps/`, `node_modules/`).
   - Check #1 seeds `cache_dirs` from the live checkout; Check #1 writes a new artifact inside `work/_build/test-artifact`; a worker modifies `live/_build/dev-artifact`; Check #2 still sees `work/_build/test-artifact` untouched and does **not** get clobbered by `live/_build/dev-artifact`, while picking up updated source files from live checkout.
   - `work/` stays at the exact same absolute path across Check #1, Check #2, and Check #3.
   - Removing a dir from `cache_dirs` in `coedit2.toml` still cleanly deletes old nested subvolumes inside `prev` with zero leaks.
   - Crash recovery: leftover `staging/` is cleaned up; missing `work/` with `prev/` present restores `prev/ -> work/` preserving warm caches.
   - Single-file `cache_files` preserved via `FICLONE` across checks.
3. **Zero-wait concurrent checks & delta reporting (`verification_test.go`, `queue_test.go`):**
   - Worker W1 holds a claim on `a.go` when lead runs `coedit2 --as lead check all --wait` -> check starts immediately without waiting, runs to completion, passes (does not retry or go stale), and reports `a.go (W1)` under `editing at snapshot start`.
   - While the check is running (synchronized via marker file), W2 claims, edits, and releases `b.go`, and W3 claims `c.go` (still editing when check finishes) -> check finishes with its real `passed` status, clears `dirty` ONLY for unchanged files, leaves `a.go`, `b.go`, `c.go` in `dirty`, and reports `b.go (W2)` and `c.go (W3, editing)` in both CLI output and `check-<id>-0.log.json`.
   - `--final` still refuses active claims (`errBusy`), goes `stale` if any watched file changes during the final run, and reports uncovered `dirty` changes outside profile `inputs`.
4. **Auto-detection & interactive `coedit2 init` (`init_test.go`):**
   - Cache detector tests for Elixir (`mix.exs` + `native/*/Cargo.toml`), Rust (`Cargo.toml`), Node/Next/Vite (`package.json` + `*.tsbuildinfo`), Python (`pyproject.toml`), Go (`go.mod`), and monorepo layouts.
   - End-to-end `init` on a plain directory on btrfs (feeding confirmations on stdin and also testing `--yes` and `--dry-run`): converts directory to btrfs subvolume, converts detected cache dirs to nested subvolumes, writes `coedit2.toml`, installs skills/hooks, and passes `coedit2 doctor`.
5. **Doctor diagnostics (`doctor_test.go`):**
   - Detects unconfigured cache dirs present in checkout, plain-dir cache dir (no longer nested subvolume), outdated project-local skills compared to bundled binary, and leftover `staging`/`prev` cleanup via `--clean`.
6. **Existing coordination & hook tests adapted for `coedit2`:**
   - All claim/busy/stale/expiry/handoff, Codex/Claude/Droid/Agy hook adapters, shell label binding (`coedit2 --as ...`), linked worktree launcher, and Rex status pane tests pass under `go test -race ./...`.

### Manual smoke test before shipping
1. Enable `user_subvol_rm_allowed` on `/home` (`sudo mount -o remount,user_subvol_rm_allowed /home` and add to `/etc/fstab`).
2. `go mod verify && go vet ./... && go test -race ./...`
3. `go build -trimpath -o bin/coedit2 . && ./bin/coedit2 install`
4. Test `coedit2 init` and `coedit2 doctor` on a throwaway copy of an Elixir repo and a Rust + Jato repo; verify snapshot time is ~10–20ms, warm cache hits on Check #2, and concurrent edits during a check report accurately without restarting the check.
