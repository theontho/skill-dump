#!/usr/bin/python3 -I
"""Audit stale agent worktrees on Linux or macOS; remove nothing by default."""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import json
import os
import re
import socket
import stat
import struct
import subprocess
import sys
import tomllib
import uuid
from collections.abc import Callable
from dataclasses import asdict, dataclass, replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import ModuleType
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from scripts import cleanup_worktree_activity, reference_store_paths
    from scripts import cleanup_worktree_git as git_tools
    from scripts import cleanup_worktree_inventory as inventory_files
    from scripts.cleanup_worktree_git import Worktree

    activity = cleanup_worktree_activity
else:
    # Isolated mode excludes the checkout from the import path. Execute only
    # the checked helper bytes, rather than searching that path for imports.
    def load_helper(name: str, digest: str) -> ModuleType:
        source = Path(__file__).resolve().with_name(f"{name}.py")
        code = source.read_bytes()
        if hashlib.sha256(code).hexdigest() != digest:
            raise SystemExit(f"Worktree {name} helper version mismatch")
        module = ModuleType(f"agent_worktree_{name}")
        sys.modules[module.__name__] = module
        exec(compile(code, str(source), "exec"), vars(module))
        return module

    inventory_files = load_helper(
        "cleanup_worktree_inventory",
        "3e20da4d6f8732dce8ec893ea934f809a0c18a23aab78dc6a0fbbfc23f140d78",
    )
    activity = load_helper(
        "cleanup_worktree_activity",
        "ebf5c3d848290b180cb8d9db9b07cc38e0d076f673f7a3f760312557cf0ddd9b",
    )
    git_tools = load_helper(
        "cleanup_worktree_git",
        "a0eda30be2a6ba23ecd1f3989a089bcbaf6b27f2e582f3ee630cb6fa0793db1b",
    )
    reference_store_paths = load_helper(
        "reference_store_paths",
        "246607235b188988f37a69cc63327ad7563e42ec4533f409032bec63bd8fbaf9",
    )

CleanupError = git_tools.CleanupError
git = git_tools.git
worktrees = git_tools.worktrees
candidate = git_tools.candidate
safe_directory = inventory_files.safe_directory
PROC = Path("/proc")
INSPECTOR_SOCKET = Path("/run/worktree-activity-inspector.sock")
INSPECTOR_UID = 0
INSPECTOR_SHA256 = "be58b4b104634952f6eaff2177f247178c3b1bbea9021c38fdd0e7a75b1d3b4f"
MIN_PR_AGE = timedelta(days=1)
ELIGIBLE = {"eligible", "cache-eligible", "output-eligible"}
PR_QUERY = """
query($owner: String!, $name: String!, $endCursor: String) {
  viewer { login }
  repository(owner: $owner, name: $name) {
    nameWithOwner
    pullRequests(first: 100, after: $endCursor) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number state mergedAt closedAt author { login }
        baseRefName headRefName headRefOid headRepository { nameWithOwner }
      }
    }
  }
}
"""


ERRORS = (
    CleanupError,
    OSError,
    ValueError,
    KeyError,
    TypeError,
    RuntimeError,
    subprocess.TimeoutExpired,
)


@dataclass(frozen=True)
class Settings:
    root: Path
    worktrees: Path
    github_repository: str
    github_owner: str
    origin_aliases: tuple[str, ...]
    sibling_parent: Path | None = None


def load_settings(config: Path, expected_digest: str | None) -> Settings:
    data = config.read_bytes()
    if (
        expected_digest is not None
        and hashlib.sha256(data).hexdigest() != expected_digest
    ):
        raise ValueError(f"Local settings changed since approval: {config}")
    settings = tomllib.loads(data.decode("utf-8"))
    if settings.keys() - {
        "repository",
        "worktree_directory",
        "github_repository",
        "github_owner",
        "origin_aliases",
        "sibling_worktrees",
    }:
        raise ValueError(f"Unknown settings in {config}")
    root = Path(settings["repository"]).expanduser()
    directory = settings.get("worktree_directory", "scratch")
    repository = settings["github_repository"]
    owner = settings["github_owner"]
    aliases = settings.get("origin_aliases", [])
    siblings = settings.get("sibling_worktrees", False)
    if not isinstance(siblings, bool):
        raise ValueError("sibling_worktrees must be a boolean")
    if (
        not root.is_absolute()
        or root == Path("/")
        or root.resolve(strict=True) != root
        or not root.is_dir()
        or os.geteuid() != root.stat().st_uid
    ):
        raise ValueError("repository must be a canonical primary checkout you own")
    if not isinstance(directory, str) or not re.fullmatch(
        r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}", directory
    ):
        raise ValueError("worktree_directory must name a direct child of repository")
    candidates = root / directory
    if candidates.resolve() != candidates:
        raise ValueError("worktree_directory must not be a symlink")
    if (
        not isinstance(repository, str)
        or not isinstance(aliases, list)
        or any(
            not isinstance(name, str)
            or not re.fullmatch(r"[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+", name)
            for name in [repository, *aliases]
        )
    ):
        raise ValueError(
            "github_repository and origin_aliases must use GitHub OWNER/REPO"
        )
    if not isinstance(owner, str) or not re.fullmatch(r"[a-zA-Z0-9-]+", owner):
        raise ValueError("github_owner must be the maintainer's GitHub login")
    return Settings(
        root,
        candidates,
        repository,
        owner,
        tuple(aliases),
        root.parent if siblings else None,
    )


def link_blocks(
    settings: Settings, trees: list[Worktree], paths: set[Path], unreadable: set[Path]
) -> set[Path]:
    if not paths:
        return set()
    parents = {settings.worktrees}
    if settings.sibling_parent is not None:
        parents.add(settings.sibling_parent)
    for attempt in range(3):
        try:
            locations = [tree.directory.resolve() for tree in trees]
            return inventory_files.dependency_links(
                settings.root,
                parents,
                locations,
                paths,
                git_tools.hook_paths,
                reference_store_paths.store_path(locations),
                reference_store_paths.worktree_alias,
                unreadable,
            )
        except FileNotFoundError as error:
            if attempt == 2:
                raise CleanupError(
                    f"Dependency scan could not finish after 3 attempts: {error}"
                ) from error
            # A directory can be renamed with its links intact. Restart the
            # whole walk so its new location is examined too.
            trees = worktrees(settings.root)
    raise AssertionError("unreachable dependency scan retry")


def inspected_paths(settings: Settings, paths: set[Path]) -> set[Path]:
    def identity(path: Path) -> tuple[int, int]:
        info = path.lstat()
        if not stat.S_ISDIR(info.st_mode):
            raise OSError("Inspector candidate changed")
        return info.st_dev, info.st_ino

    if not paths:
        return set()
    parent = INSPECTOR_SOCKET.parent.lstat()
    if (
        not stat.S_ISDIR(parent.st_mode)
        or parent.st_uid != INSPECTOR_UID
        or parent.st_mode & 0o022
    ):
        raise OSError("Inspector socket parent is not administrator-controlled")
    ordered = sorted(paths)
    blocked = set()
    repo_id = identity(settings.root)
    for offset in range(0, len(ordered), 64):
        batch = {path.name: path for path in ordered[offset : offset + 64]}
        if any(path.parent != settings.worktrees for path in batch.values()):
            raise OSError("Invalid inspector candidate path")
        candidates = {name: identity(path) for name, path in batch.items()}
        request = {"repository": repo_id, "candidates": candidates}
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
            connection.settimeout(45)
            connection.connect(str(INSPECTOR_SOCKET))
            _, uid, _ = struct.unpack(
                "3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12)
            )
            if uid != INSPECTOR_UID:
                raise OSError("Inspector socket is not owned by the administrator")
            connection.sendall(json.dumps(request).encode() + b"\n")
            with connection.makefile("rb") as stream:
                response = stream.readline(16_385)
        if not response.endswith(b"\n") or len(response) > 16_384:
            raise OSError("Incomplete inspector reply")
        try:
            reply = json.loads(response)
        except (ValueError, RecursionError) as exc:
            raise OSError("Invalid inspector reply") from exc
        if isinstance(reply, dict) and reply.get("error") == "unverifiable":
            pid = reply.get("pid")
            detail = f" (PID {pid})" if type(pid) is int and 0 < pid < 2**31 else ""
            raise OSError(f"Worktree activity unverifiable{detail}")
        if (
            not isinstance(reply, dict)
            or reply.keys() != {"sha256", "busy"}
            or reply["sha256"] != INSPECTOR_SHA256
            or not isinstance(busy := reply["busy"], dict)
            or busy.keys() != batch.keys()
        ):
            raise OSError(
                "Worktree activity unverifiable or inspector version mismatch"
            )
        for name, pids in busy.items():
            if not isinstance(pids, list) or any(
                type(pid) is not int or pid <= 0 for pid in pids
            ):
                raise OSError("Invalid inspector activity result")
            if identity(batch[name]) != candidates[name]:
                raise OSError("Inspector candidate changed")
            if pids:
                blocked.add(batch[name])
    return blocked


def active_paths(settings: Settings, paths: set[Path], inspector: bool) -> set[Path]:
    if sys.platform == "darwin":
        return activity.darwin_active_paths(paths, all_users=inspector)
    if inspector:
        return inspected_paths(settings, paths)
    return activity.active_paths(PROC, paths)


def tracked_content_matches(path: Path, head: str, tracked: set[Path]) -> bool:
    # Git status and worktree remove both trust cached index stat data. Hash
    # the checkout bytes against the exact commit instead of trusting filters.
    seen = set()
    for record in git(path, "ls-tree", "-r", "-z", "--full-tree", head).split("\0")[
        :-1
    ]:
        metadata, name = record.split("\t", 1)
        mode, kind, oid = metadata.split()
        relative = Path(name)
        if (
            kind != "blob"
            or relative not in tracked
            or relative.is_absolute()
            or ".." in relative.parts
        ):
            return False
        if not inventory_files.matches_tracked_blob(path, relative, mode, oid) and not (
            mode in {"100644", "100755"}
            and git_tools.explicit_crlf_checkout(path, relative)
            and inventory_files.matches_tracked_blob(
                path, relative, mode, oid, crlf=True
            )
        ):
            return False
        seen.add(relative)
    return seen == tracked


def checked_tracked_files(path: Path, head: str) -> tuple[set[Path], str]:
    if git(
        path,
        "status",
        "--porcelain=v1",
        "-z",
        "--untracked-files=all",
        "--ignore-submodules=none",
    ):
        return set(), "dirty-or-untracked"
    index = git(path, "ls-files", "-v", "-z").split("\0")[:-1]
    if any(not entry.startswith("H ") for entry in index):
        return set(), "special-index-state"
    tracked = {Path(entry[2:]) for entry in index}
    if not tracked_content_matches(path, head, tracked):
        return set(), "tracked-content-unverified"
    return tracked, ""


def contents(
    path: Path, head: str, disposable: tuple[tuple[str, ...], ...], store: Path
) -> inventory_files.Inventory:
    tracked, reason = checked_tracked_files(path, head)
    if reason:
        return inventory_files.Inventory(blocked=reason)
    return inventory_files.inventory(
        path,
        tracked,
        disposable,
        lambda names: git_tools.ignored_paths(path, names),
        reference_store_paths.worktree_alias(path, store),
    )


def check_pull_requests(settings: Settings, trees: list[Worktree]) -> None:
    if not trees:
        return
    root = settings.root
    owner, name = settings.github_repository.split("/")
    # REST's head filter omits merged PRs whose remote branches were deleted.
    # Fetch only decision metadata and match branches locally.
    response = json.loads(
        git_tools.run(
            root,
            "gh",
            "api",
            "--hostname",
            "github.com",
            "graphql",
            "--paginate",
            "--slurp",
            "-f",
            f"query={PR_QUERY}",
            "-f",
            f"owner={owner}",
            "-f",
            f"name={name}",
        )
    )
    if not isinstance(response, list) or not response:
        raise CleanupError("Unexpected GitHub pull-request response")
    login = ""
    latest: dict[str, tuple[int, dict[str, object]]] = {}
    for index, page in enumerate(response):
        if not isinstance(page, dict):
            raise CleanupError("GitHub pull-request response has a malformed page")
        if page.get("errors"):
            raise CleanupError("GitHub GraphQL reported errors in pull-request history")
        if not isinstance(data := page.get("data"), dict):
            raise CleanupError("GitHub pull-request response has a malformed page")
        viewer = data.get("viewer")
        if (
            not isinstance(viewer, dict)
            or not isinstance(page_login := viewer.get("login"), str)
            or not re.fullmatch(r"[a-zA-Z0-9-]+", page_login)
        ):
            raise CleanupError("Could not verify the authenticated GitHub account")
        repo = data.get("repository")
        if (
            not isinstance(repo, dict)
            or repo.get("nameWithOwner") != settings.github_repository
            or (login and page_login != login)
            or page_login.lower() != settings.github_owner.lower()
        ):
            raise CleanupError("Could not verify GitHub repository and account")
        login = page_login
        if (
            not isinstance(pulls := repo.get("pullRequests"), dict)
            or not isinstance(info := pulls.get("pageInfo"), dict)
            or info.get("hasNextPage") is not (index + 1 < len(response))
            or not isinstance(nodes := pulls.get("nodes"), list)
        ):
            raise CleanupError("Incomplete GitHub pull-request history")
        for pr in nodes:
            head_repo = pr["headRepository"]
            if (
                head_repo is None
                or head_repo["nameWithOwner"] != settings.github_repository
            ):
                continue
            branch, number = pr["headRefName"], pr["number"]
            if not isinstance(branch, str) or type(number) is not int:
                raise CleanupError("Invalid GitHub pull request metadata")
            if branch not in latest or number > latest[branch][0]:
                latest[branch] = number, pr
    detached_heads = {tree.head for tree in trees if tree.detached}
    by_head = {
        head: (number, pr)
        for number, pr in sorted(latest.values(), key=lambda pair: pair[0])
        if isinstance(head := pr["headRefOid"], str) and head in detached_heads
    }
    for tree in trees:
        match = (
            by_head.get(tree.head)
            if tree.detached
            else latest.get(tree.branch.removeprefix("refs/heads/"))
        )
        if match is None:
            if tree.reason == "github-not-checked":
                tree.reason = (
                    "detached-head-not-on-main-or-pr"
                    if tree.detached
                    else "no-pull-request"
                )
            continue
        tree.pr, pr = match
        tree.reason = pr_reason(tree, pr, login)
        tree.pr_closed = tree.reason == "eligible" and pr["state"] == "CLOSED"
        if tree.detached and tree.reason == "eligible":
            tree.recovery = git_tools.detached_ref(tree.head)


def pr_reason(tree: Worktree, latest: dict[str, object], login: str) -> str:
    author = latest["author"]
    if not isinstance(author, dict) or author["login"] != login:
        return "pull-request-not-owned"
    if latest["state"] == "CLOSED":
        finished = latest.get("closedAt")
        recent = "recently-closed"
    elif latest["state"] == "MERGED":
        finished = latest["mergedAt"]
        recent = "recently-merged"
    else:
        finished = None
        recent = ""
    if not isinstance(finished, str) or latest["baseRefName"] != "main":
        if tree.detached:
            return "pull-request-not-finished-on-main"
        return "latest-pull-request-not-merged-to-main"
    if latest["headRefOid"] != tree.head:
        return "head-not-exact-merged-head"
    finished_at = datetime.fromisoformat(finished.replace("Z", "+00:00"))
    if datetime.now(timezone.utc) - finished_at < MIN_PR_AGE:
        return recent
    return "eligible"


def archive_evidence(
    root: Path, tree: Worktree, evidence: dict[Path, inventory_files.Stamp], run_id: str
) -> None:
    if not evidence:
        return
    safe_directory(root / "out" / "archive")
    archive = root / "out" / "archive" / tree.directory.name
    safe_directory(archive)
    suffix = hashlib.sha256(os.fsencode(tree.directory)).hexdigest()[:12]
    destination = archive / f"{run_id}-{suffix}"
    destination.mkdir(mode=0o700)
    tree.archive = str(destination.relative_to(root))
    for relative, expected in sorted(evidence.items()):
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open("xb") as handle:
            handle.write(
                inventory_files.read_evidence(tree.directory, relative, expected)
            )


def plan(
    settings: Settings,
    trees: list[Worktree],
    github: bool,
    inspector: bool,
    trim_caches: bool,
    include_detached: bool,
    disposable: tuple[tuple[str, ...], ...],
    unreadable: set[Path],
) -> dict[Path, inventory_files.Inventory]:
    paths = set()
    inventories: dict[Path, inventory_files.Inventory] = {}
    store = reference_store_paths.store_path(
        [tree.directory.resolve() for tree in trees]
    )
    candidates = []
    main = git_tools.origin_main(settings.root)
    for tree in trees[1:]:
        tree.reason = candidate(
            settings.worktrees, tree, trees, include_detached, settings.sibling_parent
        )
        if not tree.reason:
            tree.reason = (
                git_tools.main_retirement_reason(settings.root, tree, main)
                or "eligible"
            )
            if tree.detached and tree.reason == "eligible":
                tree.recovery = git_tools.detached_ref(tree.head)
            candidates.append(tree)
    if github:
        check_pull_requests(
            settings,
            [tree for tree in candidates if tree.reason != "eligible"],
        )
    eligible = {"eligible", "github-not-checked"}
    for tree in candidates:
        if tree.reason not in eligible:
            continue
        if sys.platform == "darwin" and tree.reason == "github-not-checked":
            continue
        try:
            mounted = activity.mounted(tree.directory)
        except OSError:
            tree.reason = "mount-unverified"
            raise
        if mounted:
            tree.reason = "contains-mount"
            continue
        inventory = contents(tree.directory, tree.head, disposable, store)
        if inventory.blocked:
            tree.reason = inventory.blocked
            continue
        tree.disposable_outputs = sorted(map(str, inventory.disposable))
        inventories[tree.directory] = inventory
        if not inventory.retained:
            paths.add(tree.directory)
        if trim_caches:
            paths.update(tree.directory / name for name in inventory.caches)
        paths.update(tree.directory / name for name in inventory.disposable)
    links = link_blocks(settings, trees, paths, unreadable)
    pending_activity_check = []
    for tree in candidates:
        if tree.directory not in inventories:
            continue
        if unreadable and any(path.is_relative_to(tree.directory) for path in paths):
            tree.reason = "dependency-unverified"
            continue
        inventory = inventories[tree.directory]
        tree.retained_reason = inventory.retained or (
            "symlink-dependency" if tree.directory in links else ""
        )
        if trim_caches:
            tree.planned_caches = [
                name for name in inventory.caches if tree.directory / name not in links
            ]
        if tree.retained_reason:
            tree.planned_outputs = [
                str(name)
                for name in sorted(inventory.disposable)
                if tree.directory / name not in links
            ]
        if not tree.retained_reason or tree.planned_caches or tree.planned_outputs:
            pending_activity_check.append(tree)
        else:
            tree.reason = tree.retained_reason
    try:
        active = active_paths(
            settings, {tree.directory for tree in pending_activity_check}, inspector
        )
    except OSError:
        for tree in pending_activity_check:
            tree.reason = "activity-unverified"
        raise
    for tree in pending_activity_check:
        if tree.directory in active:
            tree.reason = "active-process"
        elif tree.reason == "eligible" and tree.retained_reason:
            tree.reason = (
                "output-eligible" if tree.planned_outputs else "cache-eligible"
            )
    return inventories


def recheck(settings: Settings, tree: Worktree, inspector: bool) -> str:
    trees = worktrees(settings.root)
    now = next((item for item in trees if item.path == tree.path), None)
    if now is None or (now.head, now.branch, now.detached) != (
        tree.head,
        tree.branch,
        tree.detached,
    ):
        return "registration-changed"
    if reason := candidate(
        settings.worktrees, now, trees, tree.detached, settings.sibling_parent
    ):
        return reason
    if tree.pr is None:
        reason = git_tools.main_retirement_reason(
            settings.root, now, git_tools.origin_main(settings.root)
        )
        if reason:
            return "origin-main-changed" if reason == "github-not-checked" else reason
    if activity.mounted(tree.directory):
        return "contains-mount"
    if active_paths(settings, {tree.directory}, inspector):
        return "active-process"
    return ""


def apply_tree(
    settings: Settings,
    tree: Worktree,
    inspector: bool,
    run_id: str,
    save: Callable[[], None],
    disposable: tuple[tuple[str, ...], ...],
    planned: inventory_files.Inventory,
    unreadable: set[Path],
) -> str:
    root = settings.root
    path = tree.directory
    store = reference_store_paths.store_path(
        [entry.directory.resolve() for entry in worktrees(root)]
    )
    inventory = contents(path, tree.head, disposable, store)
    if inventory.blocked:
        return inventory.blocked
    keep = bool(tree.retained_reason)
    if not keep and inventory.retained:
        return inventory.retained
    if inventory.disposable != planned.disposable:
        return "disposable-outputs-changed"
    if not keep:
        tree.reason = "removal-in-progress"
    else:
        tree.reason = (
            "output-prune-in-progress"
            if tree.planned_outputs
            else "cache-prune-in-progress"
        )
    save()
    archive_evidence(root, tree, inventory.evidence, run_id)
    save()
    paths = {path / name for name in tree.planned_caches} if keep else {path}
    links = link_blocks(settings, worktrees(root), paths, unreadable)
    if unreadable:
        return "dependency-unverified"
    if tree.pr_closed:
        current = replace(tree, pr=None, pr_closed=False)
        check_pull_requests(settings, [current])
        if current.reason != "eligible" or current.pr != tree.pr:
            return "pull-request-changed"
    if reason := recheck(settings, tree, inspector):
        return reason
    if inventory != contents(path, tree.head, disposable, store):
        return "changed-during-archive"
    if not keep:
        if links:
            return "symlink-dependency"
        if tree.detached and not git_tools.preserve_detached_head(
            root, tree.head, tree.recovery, from_main=tree.pr is None
        ):
            return "origin-main-changed"
        if tree.detached and (
            why := git_tools.detached_block(path, tree.head, tree.branch)
        ):
            return why
        git(root, "worktree", "remove", "--", tree.path)
        return "removed"
    for name in tree.planned_caches:
        if path / name in links or name not in inventory.caches:
            continue
        if not inventory_files.verified_cache(path, name):
            raise CleanupError(f"Cache contents changed before removal: {name}")
        if reason := recheck(settings, tree, inspector):
            return reason
        _, reason = checked_tracked_files(path, tree.head)
        if reason:
            return reason
        tree.pruning_cache = name
        save()
        inventory_files.prune_cache(path, name, inventory.caches[name])
        tree.pruned_caches.append(name)
        tree.pruning_cache = None
        save()
    if tree.planned_outputs:
        for name in tree.planned_outputs:
            relative = Path(name)
            linked = link_blocks(
                settings, worktrees(root), {path / relative}, unreadable
            )
            if unreadable:
                return "dependency-unverified"
            if linked:
                continue
            tree.pruning_output = name
            save()
            if reason := recheck(settings, tree, inspector):
                return reason
            _, reason = checked_tracked_files(path, tree.head)
            if reason:
                return reason
            if relative not in git_tools.ignored_paths(path, {relative}):
                return "disposable-output-no-longer-ignored"
            inventory_files.prune_output(path, relative, inventory.disposable[relative])
            tree.pruned_outputs.append(name)
            tree.pruning_output = None
            save()
        if tree.pruned_outputs:
            return "output-pruned"
        if not tree.pruned_caches:
            return "outputs-changed-or-linked"
    return "cache-pruned" if tree.pruned_caches else "caches-changed-or-linked"


def cleanup(
    settings: Settings,
    report: Path,
    *,
    apply: bool,
    github: bool,
    inspector: bool,
    trim_caches: bool,
    include_detached: bool = False,
    disposable: tuple[tuple[str, ...], ...] = (),
) -> None:
    root = settings.root
    trees = worktrees(root)
    trees[0].reason = "primary-checkout"
    unreadable: set[Path] = set()
    data: dict[str, object] = {
        "apply": apply,
        "github": github,
        "inspector": inspector,
        "activity_scope": "current-user"
        if sys.platform == "darwin" and not inspector
        else "all-users",
        "trim_caches": trim_caches,
        "include_detached": include_detached,
        "disposable_output_patterns": ["/".join(parts) for parts in disposable],
    }

    def save() -> None:
        data["worktrees"] = [asdict(tree) for tree in trees]
        data["unreadable_dependency_paths"] = sorted(map(str, unreadable))
        staging = report.with_suffix(".pending")
        with staging.open("x") as handle:
            json.dump(data, handle, indent=2)
            handle.write("\n")
        staging.replace(report)

    try:
        planned = plan(
            settings,
            trees,
            github,
            inspector,
            trim_caches,
            include_detached,
            disposable,
            unreadable,
        )
        save()
        if apply:
            eligible = [tree for tree in trees if tree.reason in ELIGIBLE]
            for tree in eligible:
                tree.reason = recheck(settings, tree, inspector)
                if not tree.reason:
                    tree.reason = apply_tree(
                        settings,
                        tree,
                        inspector,
                        report.stem,
                        save,
                        disposable,
                        planned[tree.directory],
                        unreadable,
                    )
                save()
    except ERRORS as exc:
        data["error"] = str(exc)
        save()
        raise
    scope = (
        "Activity checked only for the current user. "
        if sys.platform == "darwin" and not inspector
        else ""
    )
    print(
        f"{sum(tree.reason == 'removed' for tree in trees)} removed; "
        f"{sum(bool(tree.pruned_caches) for tree in trees)} cache-trimmed; "
        f"{sum(bool(tree.pruned_outputs) for tree in trees)} output-trimmed; "
        f"{sum(tree.reason in ELIGIBLE for tree in trees)} verified eligible; "
        f"{sum(not (tree.pruned_caches or tree.pruned_outputs) and tree.reason not in ELIGIBLE | {'removed'} for tree in trees[1:])} skipped. "
        f"{scope}Report: {report.relative_to(root)}"
    )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=__doc__,
        epilog="Cleanup stops if Git config defines any hook.<name>.command.",
    )
    parser.add_argument(
        "--config",
        type=Path,
        default=Path.home() / ".config/worktree-cleanup/config.toml",
        help="local project settings (default: ~/.config/worktree-cleanup/config.toml)",
    )
    parser.add_argument(
        "--config-sha256",
        help="require the local settings to match this SHA-256 (for approved schedules)",
    )
    parser.add_argument(
        "--apply", action="store_true", help="remove verified eligible worktrees"
    )
    parser.add_argument(
        "--github",
        action="store_true",
        help="request this repository's PR metadata from github.com (match locally)",
    )
    parser.add_argument(
        "--inspector",
        action="store_true",
        help="inspect all users (Linux socket inspector or macOS sudo -n lsof); never fall back",
    )
    parser.add_argument(
        "--trim-caches",
        action="store_true",
        help="also trim verified generated caches in retained merged worktrees",
    )
    parser.add_argument(
        "--include-detached",
        action="store_true",
        help="also consider detached checkouts with a recoverable HEAD",
    )
    parser.add_argument(
        "--disposable-output",
        action="append",
        default=[],
        metavar="GLOB",
        help="allow removal of ignored files matching a narrow glob under out/, tmp/ or scratch/ (repeatable)",
    )
    args = parser.parse_args(argv)
    try:
        disposable = tuple(map(inventory_files.output_pattern, args.disposable_output))
    except ValueError as exc:
        parser.error(str(exc))
    if sys.platform == "darwin":
        if args.apply and not args.inspector:
            parser.error(
                "macOS --apply requires --inspector to verify all users' activity"
            )
        if args.trim_caches:
            parser.error("--trim-caches is available only on Linux")
    elif args.apply and not args.github:
        parser.error("--apply requires --github on Linux")
    report = None
    try:
        if sys.platform not in {"linux", "darwin"}:
            raise CleanupError(
                "Cleanup requires Linux or macOS process and mount inspection"
            )
        settings = load_settings(args.config, args.config_sha256)
        if sys.platform == "linux" and args.inspector and settings.sibling_parent:
            raise CleanupError("The Linux inspector cannot inspect sibling worktrees")
        root = settings.root
        if Path.cwd().resolve() != root:
            raise CleanupError("Run from the configured repository's primary checkout")
        origin = git(root, "remote", "get-url", "origin").strip().removesuffix(".git")
        if origin.lower() not in {
            f"{prefix}{repository}".lower()
            for prefix in (
                "https://github.com/",
                "git@github.com:",
                "ssh://git@github.com/",
            )
            for repository in (settings.github_repository, *settings.origin_aliases)
        }:
            raise CleanupError(f"Expected origin for {settings.github_repository}")
        common = Path(
            git(root, "rev-parse", "--path-format=absolute", "--git-common-dir").strip()
        )
        if common != root / ".git" or common.resolve() != common:
            raise CleanupError("Run from this repository's primary checkout")
        lock_fd = os.open(
            common / "cleanup-worktrees.lock",
            os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW,
            0o600,
        )
        with os.fdopen(lock_fd, "rb") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as exc:
                raise CleanupError(
                    "Another worktree cleanup holds the repository lock"
                ) from exc
            safe_directory(root / "out")
            reports = root / "out" / "worktree-cleanup"
            safe_directory(reports, 0o700)
            run_id = (
                datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
                + "-"
                + uuid.uuid4().hex[:8]
            )
            report = reports / f"{run_id}.json"
            cleanup(
                settings,
                report,
                apply=args.apply,
                github=args.github,
                inspector=args.inspector,
                trim_caches=args.trim_caches,
                include_detached=args.include_detached,
                disposable=disposable,
            )
        return 0
    except ERRORS as exc:
        print(f"Worktree cleanup failed: {exc}", file=sys.stderr)
        if report is not None:
            print(f"Report: {report}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
