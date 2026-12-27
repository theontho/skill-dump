"""Conservative local mount and task checks for worktree cleanup."""

from __future__ import annotations

import errno
import os
import re
import shlex
import subprocess
import sys
import unicodedata
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import NamedTuple


def unescape_proc_path(value: str) -> str:
    return re.sub(r"\\([0-7]{3})", lambda match: chr(int(match[1], 8)), value)


class Mount(NamedTuple):
    device: str
    backing: Path
    point: Path


def mounted(path: Path) -> bool:
    if sys.platform == "darwin":
        output = darwin_command("/sbin/mount")
        points = []
        for line in os.fsdecode(output).splitlines():
            _, separator, location = line.rpartition(" on ")
            point, flags, _ = location.partition(" (")
            if not separator or not flags or not point.startswith("/"):
                raise OSError("Activity unverifiable: unrecognized macOS mount table")
            points.append(darwin_path(point))
        if Path("/") not in points:
            raise OSError("Activity unverifiable: missing macOS root mount")
        return any(point.is_relative_to(darwin_path(path)) for point in points)
    with Path("/proc/self/mountinfo").open(errors="surrogateescape") as handle:
        records = [
            Mount(fields[2], *(Path(unescape_proc_path(p)) for p in fields[3:5]))
            for line in handle
            if (fields := line.split(maxsplit=5))
        ]
    if any(row.point.is_relative_to(path) for row in records):
        return True
    covering = [row for row in records if path.is_relative_to(row.point)]
    depth = max((len(row.point.parts) for row in covering), default=0)
    anchors = [row for row in covering if len(row.point.parts) == depth]
    if len(anchors) != 1:
        raise OSError("Activity unverifiable: ambiguous covering mount")
    anchor = anchors[0]
    backing = anchor.backing / path.relative_to(anchor.point)
    # Match an external mount of the checkout, a descendant, or an ancestor.
    return any(
        row.device == anchor.device
        and (
            (row.backing.is_relative_to(backing))
            or (
                backing.is_relative_to(row.backing)
                and row.point / backing.relative_to(row.backing) != path
            )
        )
        for row in records
    )


def process_paths(process: Path) -> Iterator[Path]:
    def verify_view() -> None:
        root = process / "root"
        if (
            os.readlink(process / "ns/mnt") != os.readlink("/proc/self/ns/mnt")
            or os.readlink(root) != "/"
            or not root.samefile("/")
        ):
            raise OSError(
                "Activity unverifiable: different filesystem view; use --inspector"
            )

    verify_view()
    cwd = Path(os.readlink(process / "cwd").removesuffix(" (deleted)"))
    if not cwd.is_absolute():
        raise OSError("Activity unverifiable: cwd is not absolute")
    yield cwd
    for name in ("root", "exe"):
        yield Path(os.readlink(process / name).removesuffix(" (deleted)"))
    for fd in (process / "fd").iterdir():
        try:
            yield Path(os.readlink(fd).removesuffix(" (deleted)"))
        except FileNotFoundError:
            pass
    for line in (process / "maps").read_text(errors="surrogateescape").splitlines():
        fields = line.split(maxsplit=5)
        if len(fields) == 6 and fields[5].startswith("/"):
            yield Path(unescape_proc_path(fields[5]).removesuffix(" (deleted)"))
    arguments = (process / "cmdline").read_bytes()
    if not arguments:
        raise FileNotFoundError("No userspace command line")
    if not arguments.endswith(b"\0"):
        raise OSError("Incomplete userspace command line")
    for arg in arguments.split(b"\0"):
        if arg.startswith(b"-"):
            _, _, arg = arg.partition(b"=")
        if not arg:
            continue
        path = Path(os.fsdecode(arg))
        if not path.is_absolute():
            if not (process / "cwd").samefile(cwd):
                raise OSError(
                    "Activity unverifiable: cannot verify relative argument base"
                )
            path = cwd / path
        yield Path(os.path.normpath(path))
        try:
            yield path.resolve(strict=True)
        except (FileNotFoundError, NotADirectoryError):
            # A dangling symlink can still name a candidate.
            yield path.resolve()
        except OSError as error:
            if error.errno != errno.ENAMETOOLONG:
                raise
    verify_view()


def task_state(process: Path) -> tuple[str, bool]:
    fields = dict(
        line.split(":", 1)
        for line in (process / "status")
        .read_text(errors="surrogateescape")
        .splitlines()
        if ":" in line
    )
    state = fields.get("State", "").strip()
    kernel = fields.get("Kthread", "").strip()
    if not state or kernel not in {"", "0", "1"}:
        raise OSError("Activity unverifiable: missing task state")
    return state[0], kernel == "1"


@contextmanager
def pin(path: Path) -> Iterator[Path]:
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        yield Path("/proc/self/fd") / str(fd)
    finally:
        os.close(fd)


def group_paths(process: Path, pid: str) -> Iterator[Path]:
    _, kernel = task_state(process)
    if kernel:
        return
    directory = process / "task"
    tasks = {task.name for task in directory.iterdir()}
    if pid not in tasks:
        raise OSError(f"Activity unverifiable for PID {pid}: missing group leader")
    for tid in sorted(tasks):
        with pin(directory / tid) as task:
            state, kernel = task_state(task)
            if not kernel and state not in {"Z", "X"}:
                yield from process_paths(task)
    if {task.name for task in directory.iterdir()} != tasks:
        raise OSError(f"Activity unverifiable for PID {pid}: task set changed")


def active_paths(proc: Path, paths: set[Path]) -> set[Path]:
    blocked: set[Path] = set()
    if not paths:
        return blocked
    with Path("/proc/self/mountinfo").open(errors="surrogateescape") as table:
        for line in table:
            before, after = line.split(" - ", 1)
            mount, filesystem = before.split(), after.split()
            if mount[4] == "/proc" and filesystem[0] == "proc":
                options = (mount[5] + "," + filesystem[2]).split(",")
                if any(
                    option.startswith(("hidepid=", "subset="))
                    and option not in {"hidepid=0", "hidepid=off"}
                    for option in options
                ):
                    raise OSError("Activity unverifiable: restrictive proc mount")
    for process in proc.iterdir():
        if not process.name.isdecimal():
            continue
        try:
            with pin(process) as pinned:
                try:
                    for item in group_paths(pinned, process.name):
                        blocked.update(
                            path for path in paths if item.is_relative_to(path)
                        )
                except (FileNotFoundError, ProcessLookupError):
                    # A missing task or reference is not proof the group exited.
                    task_state(pinned)
                    raise OSError(
                        f"Activity unverifiable for PID {process.name}; use --inspector"
                    ) from None
        except (FileNotFoundError, ProcessLookupError):
            continue
    return blocked


def darwin_command(*args: str) -> bytes:
    try:
        result = subprocess.run(
            args,
            capture_output=True,
            check=False,
            timeout=30,
            env={**os.environ, "LC_ALL": "C"},
        )
    except subprocess.TimeoutExpired as error:
        raise OSError(f"Activity unverifiable: {args[0]} timed out") from error
    if result.returncode or result.stderr:
        raise OSError(
            f"Activity unverifiable: {args[0]} {args[1] if len(args) > 1 else ''}".rstrip()
        )
    return result.stdout


def darwin_path(path: Path | str) -> Path:
    # Treat case-equivalent names as matches on both case-sensitive and
    # case-insensitive volumes. The Data volume can also appear without firmlinks.
    value = (
        str(path).removeprefix("/System/Volumes/Data/")
        if str(path).startswith("/System/Volumes/Data/")
        else str(path)
    )
    return Path(unicodedata.normalize("NFD", "/" + value.lstrip("/")).casefold())


class DarwinTask(NamedTuple):
    uid: int
    args: str


def darwin_tasks() -> dict[int, DarwinTask]:
    tasks = {}
    for line in os.fsdecode(
        darwin_command("/bin/ps", "-ww", "-ax", "-o", "pid=,uid=,state=,command=")
    ).splitlines():
        fields = line.split(maxsplit=3)
        if len(fields) < 3 or not all(value.isdecimal() for value in fields[:2]):
            raise OSError("Activity unverifiable: unrecognized macOS process table")
        pid, uid, state, *args = fields
        if not state.startswith("Z"):
            tasks[int(pid)] = DarwinTask(int(uid), args[0] if args else "")
    if os.getpid() not in tasks:
        raise OSError("Activity unverifiable: missing current macOS process")
    return tasks


def darwin_active_paths(paths: set[Path], *, all_users: bool) -> set[Path]:
    if not paths:
        return set()
    normalized = {path: darwin_path(path) for path in paths}
    blocked: set[Path] = set()

    def check(path: Path) -> None:
        location = darwin_path(path)
        blocked.update(
            source
            for source, target in normalized.items()
            if location.is_relative_to(target)
        )

    before = darwin_tasks()
    command = ("/usr/sbin/lsof", "-nP", "-F0pufn")
    if all_users:
        command = ("/usr/bin/sudo", "-n", "-u", "root", "--", *command)
    records = darwin_command(*command)
    after = darwin_tasks()
    cwd: dict[int, Path] = {}
    pid = 0
    field = ""
    # With -F0 lsof separates fields by NUL and process/file sets by newline.
    for record in records.split(b"\0"):
        match os.fsdecode(record.removeprefix(b"\n")):
            case str() as text if text.startswith("p") and text[1:].isdecimal():
                pid = int(text[1:])
                field = ""
            case str() as text if text.startswith("f"):
                field = text[1:]
            case str() as text if text.startswith("n/"):
                filename = Path(text[1:])
                check(filename)
                if field == "cwd":
                    cwd[pid] = filename
    stable = {
        pid
        for pid in before.keys() & after.keys()
        if before[pid].uid == after[pid].uid
        and (all_users or after[pid].uid == os.geteuid())
    }
    if missing := stable - cwd.keys():
        raise OSError(
            f"Activity unverifiable: lsof did not report cwd for PID {min(missing)}"
        )

    for pid in cwd.keys() & after.keys():
        args = after[pid].args
        # ps flattens argv. Match worktree names as well as resolving path-like
        # words, so an unquoted space in a pathname cannot split away a match.
        folded = unicodedata.normalize("NFD", args).casefold()
        blocked.update(
            source for source, target in normalized.items() if target.name in folded
        )
        try:
            words = shlex.split(args)
        except ValueError:
            words = args.split()
        for word in words:
            if word.startswith("-"):
                _, _, word = word.partition("=")
            if not word or not ("/" in word or "." in word):
                continue
            filename = cwd[pid] / word
            check(Path(os.path.normpath(filename)))
            try:
                check(filename.resolve())
            except OSError as error:
                if error.errno not in {errno.ENAMETOOLONG, errno.ENOTDIR}:
                    raise
    return blocked
