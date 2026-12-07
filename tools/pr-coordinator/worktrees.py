"""Prepare a local branch checkout without replacing local commits.

Certification always uses pr-coord's own worktree, so preparing environments and
inputs never touches an implementer's checkout. When the PR branch is already
checked out elsewhere, the certification worktree shares that branch (the
project's certifier requires the branch to be checked out) but never moves it.
"""

import re
import subprocess
from pathlib import Path

from runtime import P, load, save


def is_cert_tree(path):
    """True when path matches the configured certification worktree pattern."""
    try:
        rel = Path(path).resolve().relative_to(P.worktrees.resolve()).as_posix()
    except ValueError:
        return False
    pattern = Path(P.get("paths", "cert_pattern", "wt-cert{pr}")).as_posix()
    regex = re.escape(pattern).replace(re.escape("{pr}"), r"\d+")
    return re.fullmatch(regex, rel) is not None


def git(wt, *args):
    return subprocess.run(
        ["git", "-C", str(wt), *args],
        capture_output=True,
        check=True,
        text=True,
        timeout=180,
    ).stdout.strip("\n")


def worktree_branches():
    """Map each registered worktree to its checked-out branch ref (None if detached)."""
    trees = {}
    for entry in git(P.checkout, "worktree", "list", "--porcelain", "-z").split("\0\0"):
        fields = entry.split("\0")
        if fields[0].startswith("worktree "):
            branch = next((f[7:] for f in fields if f.startswith("branch ")), None)
            trees[Path(fields[0].removeprefix("worktree ")).resolve()] = branch
    return trees


def add_worktree(wt, branch, remote_ref, *, shared=False):
    if wt.exists() or wt.is_symlink():
        raise ValueError(f"worktree destination already exists: {wt}")
    if git(P.checkout, "branch", "--list", branch):
        # --force lets the certification worktree share a branch checked out elsewhere.
        force = ["--force"] if shared else []
        git(P.checkout, "worktree", "add", "-q", *force, str(wt), branch)
    else:
        git(
            P.checkout,
            "worktree",
            "add",
            "-q",
            "--track",
            "-b",
            branch,
            str(wt),
            remote_ref,
        )


def prepared_tip_path(pr):
    return P.data / "cert-worktrees" / f"{int(pr)}.json"


def record_prepared_tip(pr, wt, sha):
    path = prepared_tip_path(pr)
    path.parent.mkdir(parents=True, mode=0o700, exist_ok=True)
    save(path, {"worktree": str(wt), "tip": sha})


def restore_moved_branch(pr, wt, sha):
    """Update wt's files when another worktree moved their shared branch to sha.

    Only a checkout whose index and files still hold the tip pr-coord last
    prepared there is updated, and only once the shared branch reached a newly
    published head; the branch ref itself is never moved.
    """
    prepared = load(prepared_tip_path(pr), {})
    tip = prepared.get("tip") if prepared.get("worktree") == str(wt) else None
    if not tip or tip == sha or git(wt, "rev-parse", "HEAD") != sha:
        return
    if git(wt, "ls-files", "--others", "--exclude-standard"):
        return
    if subprocess.run(["git", "-C", str(wt), "diff", "--quiet"]).returncode:
        return
    if git(wt, "write-tree") == git(wt, "rev-parse", f"{tip}^{{tree}}"):
        git(wt, "reset", "-q", "--hard")


def prepare(pr, info, kind):
    sha, branch = info["headRefOid"], info["headRefName"]
    remote_ref = f"refs/remotes/{P.remote}/{branch}"
    branch_ref = f"refs/heads/{branch}"
    git(P.checkout, "fetch", "-q", P.remote, f"+{branch_ref}:{remote_ref}")
    if git(P.checkout, "rev-parse", remote_ref) != sha:
        raise ValueError("published head changed while fetching; retry")
    trees = worktree_branches()
    others = []
    if kind == "cert":
        wt = P.worktree(pr, "cert").resolve()
        others = [t for t, ref in trees.items() if ref == branch_ref and t != wt]
        if others and git(P.checkout, "rev-parse", branch_ref) != sha:
            raise ValueError(
                f"{branch} in {others[0]} is not at the published head; "
                "not certifying"
            )
        if wt not in trees:
            add_worktree(wt, branch, remote_ref, shared=bool(others))
            print(f"PR #{pr}: prepared {kind} worktree {wt} at {sha[:9]}", flush=True)
        elif trees[wt] != branch_ref:
            raise ValueError(f"certification worktree is not on {branch}: {wt}")
        else:
            restore_moved_branch(pr, wt, sha)
    else:
        # Never train in a certification worktree: a fast-forward in the
        # implementer's or a training checkout keeps its files in step, and a
        # certification worktree catches up when its shared branch moves.
        holders = [
            t for t, ref in trees.items() if ref == branch_ref and not is_cert_tree(t)
        ]
        if holders:
            wt = holders[0]
        else:
            wt = P.worktree(pr, kind)
            add_worktree(
                wt,
                branch,
                remote_ref,
                shared=any(
                    is_cert_tree(t) and ref == branch_ref for t, ref in trees.items()
                ),
            )
            print(f"PR #{pr}: prepared {kind} worktree {wt} at {sha[:9]}", flush=True)
    if wt == P.checkout or git(wt, "status", "--porcelain"):
        raise ValueError(f"refusing to use primary checkout or dirty worktree: {wt}")
    if git(wt, "rev-parse", "HEAD") != sha:
        if kind == "cert" and others:
            raise ValueError(
                f"{branch} in {others[0]} is not at the published head; not certifying"
            )
        git(wt, "merge", "--ff-only", sha)
        if git(wt, "rev-parse", "HEAD") != sha:
            raise ValueError(f"worktree contains unpushed commits: {wt}")
    if kind == "cert":
        record_prepared_tip(pr, wt, sha)
    return wt
