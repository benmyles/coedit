"""Project status board for the current Rex pane. Also available as coedit pane."""

import argparse
import collections
import fcntl
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import time
import unicodedata
from pathlib import Path

STATES = {
    "todo": ("○", 111),
    "doing": ("▸", 221),
    "done": ("✓", 118),
    "blocked": ("!", 204),
}
GOLD, MINT, BLUE, DIM, TEXT, RED = 222, 79, 111, 103, 189, 210
EXE = os.environ.get("COEDIT_BIN") or shutil.which("coedit")


def safe(text):
    return "".join(
        ch if not unicodedata.category(ch).startswith("C") else " " for ch in str(text)
    )


def width(s):
    return sum(
        0 if unicodedata.combining(c) else 1 + (unicodedata.east_asian_width(c) in "WF")
        for c in s
    )


def clip(s, cols):
    if width(s) <= cols:
        return s
    out = ""
    for ch in s:
        if width(out) + width(ch) >= cols:
            break
        out += ch
    return out + "…"


def read_stats(directory, since):
    uri = (directory / "state.sqlite").as_uri() + "?mode=ro"
    db = sqlite3.connect(uri, uri=True, timeout=0.6)
    try:
        db.execute("BEGIN")

        def query(sql, *args):
            return db.execute(sql, args).fetchall()

        claims = query(
            "SELECT owner,file FROM leases WHERE until>? ORDER BY owner,file",
            int(time.time() * 1000),
        )
        dirty = query("SELECT count(*) FROM dirty")[0][0]
        counts = dict(
            query(
                "SELECT action,count(*) FROM history WHERE id>? GROUP BY action", since
            )
        )
        edited = query(
            "SELECT count(DISTINCT detail) FROM history WHERE action='write' AND id>?",
            since,
        )[0][0]
        hooks = dict(
            query(
                """SELECT substr(detail,1,instr(detail,':')-1),count(*) FROM history
            WHERE id>? AND action LIKE 'hook:%' GROUP BY 1""",
                since,
            )
        )
        checks = query(
            """SELECT profile,state,id FROM jobs WHERE id IN
            (SELECT CAST(substr(detail,2) AS INTEGER) FROM history WHERE id>? AND action='check')
            ORDER BY id DESC""",
            since,
        )
        latest = query("SELECT coalesce(max(id),0) FROM history")[0][0]
        return claims, dirty, counts, edited, hooks, checks, latest
    finally:
        db.close()


def draw(board, directory, color, cols, height):
    claims, dirty, counts, edited, hooks, checks, _ = read_stats(
        directory, board["since"]
    )
    assigned = {k: list(v) for k, v in board["team"].items()}
    for owner, path in claims:
        assigned.setdefault(owner, ["doing", "Editing " + path])
    verifications = dict(board["verify"])

    tasks = list(assigned.values()) + list(verifications.values())
    done = sum(k == "done" for k, _ in tasks)
    w = max(12, min(140, cols - 2))
    rows = []

    def row(*pieces):
        line = ""
        space = w
        for part in pieces:
            s, code = (part, TEXT) if isinstance(part, str) else part
            if space <= 0:
                break
            cell = clip(safe(s), space)
            line += f"\033[38;5;{code}m{cell}\033[0m" if color else cell
            space -= width(cell)
        rows.append(" " + line)

    def heading(s):
        row((s, MINT))

    def group(items):
        pad = min(16, max((width(k) for k in items), default=4))
        for name, (state, desc) in items.items():
            mark, c = STATES[state]
            if (
                name in assigned
                and state == "todo"
                and any(o == name for o, _ in claims)
            ):
                mark, c = STATES["doing"]
            label = clip(name, pad)
            row((mark + " ", c), (label + " " * (pad - width(label) + 2), c), desc)

    status = "  /  final" if board["finished"] else ""
    row(("The work  ", TEXT), (f"{done} of {len(tasks)} done{status}", DIM))
    spacious = height >= len(tasks) + 20
    if w >= 47 and spacious:
        box = min(20, (w - 20) // 2)
        edge = "." + "-" * (box - 2) + "."
        left = clip(" ".join(board["left"].upper()), box - 2)
        right = clip(" ".join(board["right"].upper()), box - 2)
        gap = " <== " + clip(board["link"], 7) + " ==> "

        def center(s, n):
            return (
                " " * max(0, (n - width(s)) // 2)
                + s
                + " " * max(0, (n - width(s) + 1) // 2)
            )

        row(("   " + edge + " " * width(gap) + edge, 45))
        row(
            ("   |", 45),
            (center(left, box - 2), 213),
            ("|", 45),
            (gap, GOLD),
            ("|", 45),
            (center(right, box - 2), 119),
            ("|", 45),
        )
        row(
            (
                "   |"
                + "_" * (box - 2)
                + "|"
                + " " * width(gap)
                + "|"
                + "_" * (box - 2)
                + "|",
                45,
            )
        )
        row(
            (
                "   "
                + center("__|__|__", box)
                + " " * width(gap)
                + center("__|__|__", box),
                39,
            )
        )
    row(
        (board["title"].upper(), GOLD),
        ("  /  ", DIM),
        (board["project"], BLUE),
        ("  /  ", DIM),
        time.strftime("%H:%M:%S"),
    )
    if spacious:
        row()
    heading("Team")
    group({("Lead" if k == "lead" else k): v for k, v in assigned.items()})
    if spacious:
        row()
    heading("Coedit   /   " + ("hooks observed" if hooks else "explicit claims"))
    row(
        ("  " + str(len(claims)), 81),
        " reserved   ",
        (str(dirty), GOLD),
        " unverified   ",
        (str(edited), 81),
        " files edited",
    )
    reserve = collections.defaultdict(list)
    for owner, path in claims:
        reserve[owner].append(Path(path).name)
    if reserve:
        for name in list(reserve)[: max(1, min(4, height - len(tasks) - 18))]:
            row(("  " + name + "  ", GOLD), ", ".join(reserve[name]))
    else:
        row(("  No files reserved", DIM))
    row(
        (
            "  "
            + "   ".join(
                f"{counts.get(action, 0)} {title}"
                for action, title in [
                    ("claim", "claims"),
                    ("busy", "busy"),
                    ("stale", "stale"),
                    ("expired", "expired"),
                ]
            ),
            DIM,
        )
    )
    hooktext = " · ".join(f"{n} {k or 'unknown'}" for k, n in hooks.items()) or "0"
    row(
        ("  " + hooktext, GOLD),
        " hook calls   ",
        (f"{len(checks)} checks" if checks else "No checks submitted", DIM),
    )
    if spacious:
        row()
    heading("Verification")
    group(verifications)
    if not verifications and not checks:
        row(("  Awaiting verification plan", DIM))
    for profile, state, job in checks[: min(3, max(0, height - len(rows) - 3))]:
        tint = (
            118 if state == "passed" else RED if state in ("failed", "stale") else GOLD
        )
        row((f"  #{job}  {profile}  {state}", tint))
    if board["note"]:
        row(("  ›  ", GOLD), board["note"])
    row(("  " + "-" * (w - 4), 45))
    if len(rows) >= height:
        rows = rows[: height - 2] + [" " + clip("… enlarge pane for more", w)]
    return rows


def watch(path):
    print("\033[2J\033[?25l", end="", flush=True)
    try:
        while path.is_file():
            board = json.loads(path.read_text())
            size = shutil.get_terminal_size((78, 39))
            try:
                lines = draw(board, path.parent, "NO_COLOR" not in os.environ, *size)
            except sqlite3.OperationalError:
                time.sleep(1)
                continue
            print("\033[H" + "\033[K\n".join(lines) + "\033[J", end="", flush=True)
            if board["finished"]:
                break
            time.sleep(2)
    finally:
        print("\033[?25h", end="", flush=True)


def rex(*args):
    proc = subprocess.run(
        ["rex", "--autostart=false", *args],
        text=True,
        capture_output=True,
        check=False,
        timeout=10,
    )
    if proc.returncode:
        raise RuntimeError(proc.stderr.strip() or "Rex failed")
    return json.loads(proc.stdout)


def main():
    parser = argparse.ArgumentParser(prog="coedit pane", description=__doc__)
    parser.add_argument(
        "--block", help="confirmed Rex anchor block ID (default REX_BLOCK)"
    )
    sub = parser.add_subparsers(dest="action", required=True)
    start = sub.add_parser(
        "open", help="open or reuse a right split without taking focus"
    )
    for key in ("title", "left", "right", "link"):
        start.add_argument("--" + key)
    start.add_argument(
        "--history", action="store_true", help="include earlier events in this checkout"
    )
    start.add_argument("--ratio", type=int, default=35)
    for key in ("team", "verify"):
        item = sub.add_parser(key, help="set one row")
        item.add_argument("label")
        item.add_argument("state", choices=STATES)
        item.add_argument("description", nargs="?")
    sub.add_parser("note", help="show one short update").add_argument("text")
    sub.add_parser("show", help="print a plain frame here")
    sub.add_parser("finish", help="freeze the final frame and stop polling")
    sub.add_parser(
        "watch", help="render the saved board in a Rex child process"
    ).add_argument("file", type=Path)
    args = parser.parse_args()
    if args.action == "watch":
        watch(args.file)
        return
    if not EXE:
        parser.error("put coedit on PATH first")
    anchor = args.block or os.getenv("COEDIT_REX_BLOCK") or os.getenv("REX_BLOCK")
    if not anchor and args.action == "open":
        print("No Rex block. Skipping status pane.")
        return
    if not anchor:
        parser.error("specify --block BLOCK before the action")
    meta = json.loads(subprocess.check_output([EXE, "doctor", "--json"]))
    state = Path(meta["state"])
    path = state / (
        "pane-" + hashlib.sha256(anchor.encode()).hexdigest()[:24] + ".json"
    )
    with path.with_suffix(".lock").open("a") as guard:
        fcntl.flock(guard, fcntl.LOCK_EX)
        board = json.loads(path.read_text()) if path.exists() else {}
        if args.action == "open":
            if not 10 <= args.ratio <= 80:
                parser.error("--ratio must be 10..80")
            target = rex("block", "inspect", anchor, "--json")["block"]
            if board.get("block") and not board["finished"]:
                try:
                    current = rex("block", "inspect", board["block"], "--json")["block"]
                except RuntimeError:
                    current = {}
                if current.get("window_id") == target["window_id"]:
                    print(board["block"])
                    return
            project = Path(meta["root"]).name
            board = {
                "title": args.title or "Workspace",
                "project": project,
                "left": args.left or "Team",
                "right": args.right or "Repo",
                "link": args.link or "COEDIT",
                "finished": False,
                "team": {"lead": ["doing", "Plan and integrate the work"]},
                "verify": {},
                "note": "",
                "since": 0 if args.history else read_stats(state, 0)[-1],
            }
            path.write_text(json.dumps(board))
            response = rex(
                "split",
                "-b",
                target["block_id"],
                "--split=right",
                "--ratio",
                str(args.ratio),
                "--label",
                "Coedit · " + project,
                "--focus=false",
                "--keep-open",
                "--json",
                "-c",
                meta["root"],
                "--shell=none",
                "--",
                EXE,
                "pane",
                "watch",
                str(path),
            )
            board["block"] = response["block_ids"][0]
            print(board["block"])
        elif not board:
            parser.error("open a pane first")
        elif args.action == "show":
            print("\n".join(draw(board, state, False, 100, 200)))
            return
        elif args.action == "finish":
            board["finished"] = True
        elif board["finished"]:
            parser.error("pane has finished. Use open for a new run")
        elif args.action == "note":
            board["note"] = safe(args.text)[:300]
        else:
            items = board[args.action]
            label = safe(args.label)[:40]
            desc = args.description or items.get(label, ["", label])[1]
            items[label] = [args.state, safe(desc)[:300]]
        tmp = path.with_suffix(".new")
        tmp.write_text(json.dumps(board))
        os.replace(tmp, path)


if __name__ == "__main__":
    try:
        main()
    except (
        OSError,
        ValueError,
        RuntimeError,
        sqlite3.Error,
        subprocess.SubprocessError,
    ) as exc:
        sys.exit("coedit pane: " + str(exc))
