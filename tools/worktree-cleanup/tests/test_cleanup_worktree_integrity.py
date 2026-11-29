"""Preserve locally edited source in seemingly generated worktree caches."""

import base64
import hashlib
import json
import os
import py_compile
import subprocess
import sys
from collections.abc import Callable
from pathlib import Path

import pytest

from tests.test_cleanup_worktrees import (
    cleanup,
    generated_env,
    git,
    pull,
    result,
    topic,
    write,
)
from tests.test_cleanup_worktrees import (
    github as github,
)
from tests.test_cleanup_worktrees import (
    proc as proc,
)
from tests.test_cleanup_worktrees import (
    repo as repo,
)

pytestmark = pytest.mark.skipif(sys.platform != "linux", reason="Linux process guards")


def test_1637_cleanup_preserves_external_store_and_its_worktree_dependencies(
    repo: Path, github: Callable[..., None]
) -> None:
    ordinary = topic(repo, "ordinary")
    needed = topic(repo, "needed")
    write(repo / ".git/info/exclude", "/reference\n")
    store = repo.parent / "shared references"
    library = store / ("1" * 64) / "library"
    write(library / "genomes" / "test.fa", ">test\nACGT\n")
    write(
        repo / "out/shared/config.toml",
        f"certification_reference_store = {json.dumps(str(store))}\n",
    )
    (ordinary / "reference").symlink_to(library, target_is_directory=True)
    (library / "input").symlink_to(needed / "source.txt")
    github([pull(ordinary), pull(needed, 43)])

    run = cleanup(repo, "--github", "--apply")
    assert run.returncode == 0, run.stderr
    assert result(repo, ordinary)["reason"] == "removed"
    assert result(repo, needed)["reason"] == "symlink-dependency"
    assert (library / "genomes" / "test.fa").is_file()
    assert (library / "input").read_text() == "committed changes for needed\n"


def test_1637_cleanup_refuses_store_configured_inside_a_worktree(repo: Path) -> None:
    path = topic(repo)
    store = path / "out" / "references"
    write(store / "reference.fa", ">test\nACGT\n")
    write(
        repo / "out/shared/config.toml",
        f"certification_reference_store = {json.dumps(str(store))}\n",
    )

    run = cleanup(repo)
    assert run.returncode == 1
    assert "store overlaps a checkout" in run.stderr
    assert (store / "reference.fa").is_file()


def test_1779_isolated_cleanup_requires_local_config(
    repo: Path,
) -> None:
    path = topic(repo)
    script = Path(__file__).resolve().parents[1] / "scripts/cleanup_worktrees.py"
    command = [
        sys.executable,
        "-I",
        "-B",
        str(script),
        "--config",
        str(repo.parent / "missing-config.toml"),
    ]
    audit = subprocess.run(command, cwd=repo, capture_output=True, text=True)
    assert audit.returncode == 1
    assert "missing-config.toml" in audit.stderr
    assert not (repo / "out/worktree-cleanup").exists()
    assert path.is_dir()


@pytest.mark.parametrize(
    "source_kind", ["orphan", "archived", "unrecognized", "archived-forged-header"]
)
def test_1393_preserves_bytecode_unless_its_source_is_recoverable(
    repo: Path, github: Callable[..., None], source_kind: str
) -> None:
    path = topic(repo)
    source = path / "scratch" / "experiment.py"
    write(source, "result = 'unique local calculation'\n")
    cached = py_compile.compile(str(source), doraise=True)
    assert cached is not None
    compiled = Path(cached)
    if source_kind == "orphan":
        source.unlink()
    elif source_kind == "unrecognized":
        compiled.write_bytes(b"unique data stored under a cache-like name")
    elif source_kind == "archived-forged-header":
        compiled.write_bytes(compiled.read_bytes()[:16] + b"unique attached data")
    original = compiled.read_bytes()
    github([pull(path)])

    run = cleanup(repo, "--github", "--apply")
    assert run.returncode == 0, run.stderr
    record = result(repo, path)
    if source_kind == "archived":
        assert record["reason"] == "removed"
        archived = repo / str(record["archive"]) / "scratch" / "experiment.py"
        assert archived.read_text() == "result = 'unique local calculation'\n"
    else:
        assert str(record["reason"]).startswith("unknown-data:")
        assert compiled.read_bytes() == original


@pytest.mark.parametrize("case", ["timestamp", "hash", "pytest", "valid"])
def test_1393_preserves_unreproducible_bytecode_with_a_tracked_source(
    repo: Path, github: Callable[..., None], case: str
) -> None:
    path = topic(repo)
    source = path / "demo.py"
    write(source, "value = 1\n")
    with (path / ".gitignore").open("a") as ignored:
        ignored.write("__pycache__/\n")
    git(path, "add", "demo.py", ".gitignore")
    git(path, "commit", "-m", "Track the recoverable source")
    cached = py_compile.compile(
        str(source),
        doraise=True,
        invalidation_mode=(
            py_compile.PycInvalidationMode.TIMESTAMP
            if case in {"timestamp", "pytest"}
            else py_compile.PycInvalidationMode.CHECKED_HASH
        ),
    )
    assert cached is not None
    compiled = Path(cached)
    if case == "pytest":
        compiled = compiled.rename(
            compiled.with_name(f"{compiled.stem}-pytest-9.0.0.pyc")
        )
    elif case != "valid":
        compiled.write_bytes(compiled.read_bytes()[:16] + b"unique attached data")
    original = compiled.read_bytes()
    github([pull(path)])

    run = cleanup(repo, "--github", "--apply")
    assert run.returncode == 0, run.stderr
    if case == "valid":
        assert result(repo, path)["reason"] == "removed"
    else:
        assert (
            result(repo, path)["reason"]
            == f"unknown-data: {compiled.relative_to(path)}"
        )
        assert compiled.read_bytes() == original


@pytest.mark.parametrize("case", ["valid", "garbage", "forged-header", "foreign-tag"])
def test_1393_pixi_retains_unrecognized_installed_bytecode(
    repo: Path, github: Callable[..., None], case: str
) -> None:
    path = topic(repo)
    env = generated_env(path)
    source = env / "lib/python/site-packages/demo.py"
    write(source, "value = 1\n")
    record = env / "conda-meta/demo-1.0-py_0.json"
    metadata = json.loads(record.read_text())
    relative = str(source.relative_to(env))
    metadata["files"].append(relative)
    metadata["paths_data"]["paths"].append(
        {"_path": relative, "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}
    )
    record.write_text(json.dumps(metadata))
    compiled = py_compile.compile(str(source), doraise=True)
    assert compiled is not None
    bytecode = Path(compiled)
    if case == "garbage":
        bytecode.write_bytes(b"unique experimental output")
    elif case == "forged-header":
        bytecode.write_bytes(bytecode.read_bytes()[:16] + b"unique attached data")
    elif case == "foreign-tag":
        bytecode = bytecode.rename(bytecode.with_name("demo.cpython-999.pyc"))
    original = bytecode.read_bytes()
    write(path / "out/model.bam", "keep sample")
    github([pull(path)])

    run = cleanup(repo, "--github", "--trim-caches", "--apply")
    assert run.returncode == 0, run.stderr
    if case == "valid":
        assert result(repo, path)["reason"] == "cache-pruned"
        assert not bytecode.exists()
    else:
        assert result(repo, path)["reason"] == "unverified-cache: .pixi/envs"
        assert bytecode.read_bytes() == original


@pytest.mark.parametrize(
    "case",
    [
        "conda-edit",
        "conda-unhashed-prefix",
        "wheel-edit",
        "wheel-unhashed",
        "wheel-valid",
    ],
)
def test_1393_never_trims_locally_edited_or_unverifiable_installed_source(
    repo: Path, github: Callable[..., None], case: str
) -> None:
    path = topic(repo)
    env = generated_env(path)
    github([pull(path)])
    installed = env / "bin/demo"
    contents = "experimental edits\n"
    if case.startswith("wheel"):
        packages = env / "lib/python3.13/site-packages"
        info = packages / "demo-1.0.dist-info"
        installed = packages / "demo.py"
        original = b"print('wheel version')\n"

        def digest(value: bytes) -> str:
            return (
                base64.urlsafe_b64encode(hashlib.sha256(value).digest())
                .rstrip(b"=")
                .decode()
            )

        installer_hash = digest(b"uv-pixi\n")
        source_hash = "" if case == "wheel-unhashed" else f"sha256={digest(original)}"
        write(info / "INSTALLER", "uv-pixi\n")
        write(
            info / "RECORD",
            f"demo.py,{source_hash},{len(original)}\n"
            f"demo-1.0.dist-info/INSTALLER,sha256={installer_hash},8\n"
            "demo-1.0.dist-info/RECORD,,\n",
        )
        if case != "wheel-edit":
            contents = original.decode()
    elif case == "conda-unhashed-prefix":
        record = env / "conda-meta/demo-1.0-py_0.json"
        metadata = json.loads(record.read_text())
        del metadata["paths_data"]["paths"][0]["sha256_in_prefix"]
        record.write_text(json.dumps(metadata))
        contents = installed.read_text()
    write(installed, contents)
    write(path / "out/model.bam", "keep sample")

    run = cleanup(repo, "--github", "--trim-caches", "--apply")
    assert run.returncode == 0, run.stderr
    if case == "wheel-valid":
        assert result(repo, path)["reason"] == "cache-pruned"
        assert not installed.exists()
    else:
        assert result(repo, path)["reason"] == "unverified-cache: .pixi/envs"
        assert installed.read_text() == contents


@pytest.mark.parametrize(
    ("relative", "data", "reason"),
    [
        ("not-ignored.py", "new script", "dirty-or-untracked"),
        ("scratch/notes.db", "unknown scratch file", "unknown-data"),
        (".pixi/notes.py", "unique notes outside envs", "unknown-data"),
        ("out/model.bam", "sample data", "unknown-data"),
        ("out/output.log", "x" * (2 * 1024 * 1024), "evidence-too-large"),
        ("out/credentials.json", "private information", "unknown-data"),
        ("out/invalid.log", "header\0binary", "non-text-evidence"),
        ("source.txt", "uncommitted tracked change", "dirty-or-untracked"),
    ],
    ids=[
        "untracked",
        "ignored-source",
        "pixi-notes",
        "genome",
        "large",
        "credential",
        "binary",
        "tracked",
    ],
)
def test_1393_preserves_unknown_or_dirty_data(
    repo: Path, github: Callable[..., None], relative: str, data: str, reason: str
) -> None:
    path = topic(repo)
    write(path / relative, data)
    github([pull(path)])
    run = cleanup(repo, "--apply", "--github")
    assert run.returncode == 0, run.stderr
    assert str(result(repo, path)["reason"]).split(":")[0] == reason
    assert (path / relative).read_text() == data


def test_1393_keeps_same_size_tracked_edit_hidden_by_git_stat_cache(
    repo: Path, github: Callable[..., None]
) -> None:
    git(repo, "config", "core.trustctime", "false")
    git(repo, "config", "core.checkStat", "minimal")
    path = topic(repo)
    source = path / "source.txt"
    original = "committed bytes\n"
    edited = "untracked bytes\n"
    source.write_text(original)
    # Give the tracked file an mtime older than the index so Git doesn't rehash
    # it as a racily clean entry.
    timestamp = 1_700_000_000
    os.utime(source, (timestamp, timestamp))
    git(path, "commit", "-am", "Record older tracked file")
    source.write_text(edited)
    os.utime(source, (timestamp, timestamp))
    assert git(path, "status", "--porcelain") == ""
    github([pull(path)])

    run = cleanup(repo, "--apply", "--github")

    assert run.returncode == 0, run.stderr
    assert result(repo, path)["reason"] == "tracked-content-unverified"
    assert source.read_text() == edited


@pytest.mark.parametrize("case", ["git-checkout", "mixed-endings", "explicit-filter"])
def test_1393_verifies_only_unambiguous_git_crlf_checkouts(
    repo: Path, github: Callable[..., None], case: str
) -> None:
    extra = " filter=unspecified" if case == "explicit-filter" else ""
    (repo / ".gitattributes").write_text(f"*.cmd text eol=crlf{extra}\n")
    expected = b"echo first\r\necho second\r\n"
    (repo / "demo.cmd").write_bytes(expected)
    git(repo, "add", ".gitattributes", "demo.cmd")
    git(repo, "commit", "-m", "Track a Windows command with CRLF checkout")
    path = topic(repo)
    command = path / "demo.cmd"
    assert command.read_bytes() == expected
    if case == "mixed-endings":
        expected = b"echo first\necho second\r\n"
        command.write_bytes(expected)
    github([pull(path)])

    run = cleanup(repo, "--github", "--apply")

    assert run.returncode == 0, run.stderr
    if case == "git-checkout":
        assert result(repo, path)["reason"] == "removed"
        assert not path.exists()
    else:
        assert result(repo, path)["reason"] in {
            "dirty-or-untracked",
            "tracked-content-unverified",
        }
        assert command.read_bytes() == expected
