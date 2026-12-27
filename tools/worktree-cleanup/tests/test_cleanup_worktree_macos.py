"""Check native macOS activity and sibling retirement in disposable repos."""

import os
import subprocess
import sys
from collections.abc import Callable
from pathlib import Path

import pytest

from scripts import cleanup_worktrees
from tests.test_cleanup_worktrees import (
    cleanup,
    configure,
    git,
    manifest,
    pull,
    result,
    topic,
)
from tests.test_cleanup_worktrees import github as github
from tests.test_cleanup_worktrees import proc as proc
from tests.test_cleanup_worktrees import repo as repo

pytestmark = pytest.mark.skipif(
    sys.platform != "darwin", reason="macOS worktree cleanup"
)


def allow_siblings(repo: Path) -> None:
    with configure(repo).open("a") as settings:
        settings.write("sibling_worktrees = true\n")


def test_dry_run_and_apply_archive_only_clean_retired_siblings(
    repo: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    names = (
        "wt-retired",
        "wt-batch/old-batch",
        "wt-dirty",
        "wt-untracked",
        "unmanaged",
    )
    retired, batch, dirty, untracked, outside = [
        topic(repo, name.split("/")[-1], repo.parent / name) for name in names
    ]
    for path in (retired, batch, dirty, untracked, outside):
        git(
            repo,
            "merge",
            "--strategy=ours",
            "--no-edit",
            git(path, "rev-parse", "HEAD"),
        )
    git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
    evidence = "tests passed\n"
    (retired / "out").mkdir()
    (retired / "out/handoff.md").write_text(evidence)
    (dirty / "source.txt").write_text("uncommitted edit\n")
    (untracked / "notes.txt").write_text("untracked edit\n")
    allow_siblings(repo)
    activity = cleanup_worktrees.activity
    native = activity.darwin_active_paths
    monkeypatch.setattr(
        activity,
        "darwin_active_paths",
        lambda paths, *, all_users: native(paths, all_users=False),
    )

    run = cleanup(repo)
    assert run.returncode == 0, run.stderr
    assert not (repo / "out/archive").exists()
    assert (
        result(repo, retired)["reason"] == result(repo, batch)["reason"] == "eligible"
    )
    assert cleanup(repo, "--apply").returncode == 2

    run = cleanup(repo, "--apply", "--inspector")
    assert run.returncode == 0, run.stderr
    assert not retired.exists() and not batch.exists()
    archive = repo / str(result(repo, retired)["archive"])
    assert archive.parent == repo / "out/archive/wt-retired"
    assert (archive / "out/handoff.md").read_text() == evidence
    assert git(repo, "branch", "--show-current") == "main"
    assert git(repo, "branch", "--list", "wt-retired")
    assert all(path.is_dir() for path in (dirty, untracked, outside))


def test_closed_pr_only_retires_the_pushed_head(
    repo: Path, github: Callable[..., None], monkeypatch: pytest.MonkeyPatch
) -> None:
    closed = topic(repo, "closed", repo.parent / "wt-closed")
    ahead = topic(repo, "ahead", repo.parent / "wt-ahead")
    fields = {"state": "CLOSED", "mergedAt": None, "closedAt": "2024-01-01T00:00:00Z"}
    github([pull(closed, 42, **fields), pull(ahead, 43, **fields)])
    git(ahead, "commit", "--allow-empty", "-m", "Local-only follow-up")
    allow_siblings(repo)
    monkeypatch.setattr(
        cleanup_worktrees.activity,
        "darwin_active_paths",
        lambda paths, *, all_users: set(),
    )

    run = cleanup(repo, "--github", "--apply", "--inspector")
    assert run.returncode == 0, run.stderr
    assert not closed.exists()
    assert ahead.is_dir()
    assert result(repo, ahead)["reason"] == "head-not-exact-merged-head"


def test_reopened_pr_keeps_the_checkout(
    repo: Path, github: Callable[..., None], monkeypatch: pytest.MonkeyPatch
) -> None:
    path = topic(repo)
    pr = pull(path, state="CLOSED", mergedAt=None, closedAt="2024-01-01T00:00:00Z")
    github([pr])
    monkeypatch.setattr(
        cleanup_worktrees.activity,
        "darwin_active_paths",
        lambda paths, *, all_users: set(),
    )

    def reopen_after_archive(*_args: object) -> None:
        github([{**pr, "state": "OPEN"}])

    monkeypatch.setattr(cleanup_worktrees, "archive_evidence", reopen_after_archive)
    run = cleanup(repo, "--github", "--apply", "--inspector")
    assert run.returncode == 0, run.stderr
    assert result(repo, path)["reason"] == "pull-request-changed"
    assert path.is_dir()


@pytest.mark.parametrize("hold", ["cwd", "file", "relative-alias"])
def test_live_process_retains_a_sibling(repo: Path, hold: str) -> None:
    path = topic(repo, "busy", repo.parent / "wt-mac-active")
    git(repo, "update-ref", "refs/remotes/origin/main", git(path, "rev-parse", "HEAD"))
    allow_siblings(repo)
    program = "import sys; print('ready', flush=True); sys.stdin.read()"
    command = [sys.executable, "-c", program]
    env = os.environ.copy()
    if hold == "file":
        env["HOLD_FILE"] = str(path / "source.txt")
        command[2] = "import os; f = open(os.environ['HOLD_FILE']); " + program
    elif hold == "relative-alias":
        (path / "script.py").write_text(program)
        git(path, "add", "script.py")
        git(path, "commit", "-m", "Track test task")
        git(
            repo,
            "update-ref",
            "refs/remotes/origin/main",
            git(path, "rev-parse", "HEAD"),
        )
        (repo.parent / "run-task.py").symlink_to(path / "script.py")
        command = [sys.executable, "../run-task.py"]

    with subprocess.Popen(
        command,
        cwd=path if hold == "cwd" else repo,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        env=env,
        text=True,
    ) as child:
        try:
            assert child.stdout is not None
            assert child.stdout.readline().strip() == "ready"
            run = cleanup(repo)
            assert run.returncode == 0, run.stderr
            assert result(repo, path)["reason"] == "active-process"
        finally:
            child.terminate()


def test_incomplete_all_user_activity_blocks_apply(
    repo: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    path = topic(repo)
    git(repo, "update-ref", "refs/remotes/origin/main", git(path, "rev-parse", "HEAD"))
    activity = cleanup_worktrees.activity
    command = activity.darwin_command
    monkeypatch.setattr(
        activity, "darwin_tasks", lambda: {42: activity.DarwinTask(0, "daemon")}
    )

    def incomplete(*args: str) -> bytes:
        if args[0] == "/usr/bin/sudo":
            return b"p123\0\nfcwd\0n/\0\n"
        return command(*args)

    monkeypatch.setattr(activity, "darwin_command", incomplete)
    run = cleanup(repo, "--inspector", "--apply")
    assert run.returncode == 1, run.stderr
    assert result(repo, path)["reason"] == "activity-unverified"
    assert "PID 42" in str(manifest(repo)["error"])
    assert path.is_dir()
