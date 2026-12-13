"""Local counts-only readers. No source text or identifiers are persisted."""

import hashlib
import math
import re
import shutil
import sqlite3
import tempfile
from collections.abc import Iterator
from contextlib import closing
from datetime import datetime
from pathlib import Path
from typing import Literal, NotRequired, TypedDict, cast

from metadata import Fields, project


class RepositoryConfig(TypedDict):
    name: str
    aliases: NotRequired[list[str]]
    paths: NotRequired[list[str]]


class Config(TypedDict):
    storage: str
    timezone: str
    machine: str
    copilot: str
    opencode: str
    claude: str
    repositories: list[RepositoryConfig]
    rates: NotRequired[dict[str, list[float]]]


class UsageRecord(TypedDict):
    source: str
    agent: str
    repository: str
    timestamp: str | None
    model: str
    role: str
    calls: int
    session_records: int
    prompt_uncached: int
    prompt_cached: int
    cache_write: int
    output: int
    reasoning: int
    cache_ttl_seconds: int


PromptKey = Literal["prompt_uncached", "prompt_cached", "cache_write", "output"]
CHUNK_MAXIMA: tuple[PromptKey, ...] = (
    "prompt_uncached",
    "prompt_cached",
    "cache_write",
    "output",
)

USAGE_FIELDS: Fields = dict.fromkeys(
    (
        "inputTokens",
        "outputTokens",
        "cacheReadTokens",
        "cacheWriteTokens",
        "reasoningTokens",
        "cost",
        "model",
        "parentToolCallId",
        "cacheTtlSeconds",
    ),
    True,
)
USAGE_FIELDS["accounting"] = {
    "sourceSessionId": True,
    "sequence": True,
    "usageId": True,
}
COPILOT_FIELDS: Fields = {
    "type": True,
    "timestamp": True,
    "id": True,
    "data": {"usage": USAGE_FIELDS},
}
CLAUDE_FIELDS: Fields = {
    "type": True,
    "timestamp": True,
    "cwd": True,
    "isSidechain": True,
    "requestId": True,
    "message": {
        "id": True,
        "model": True,
        "usage": dict.fromkeys(
            (
                "input_tokens",
                "output_tokens",
                "cache_read_input_tokens",
                "cache_creation_input_tokens",
            ),
            True,
        ),
    },
}


def mapping(value: object) -> dict[str, object]:
    """A projected object; project() yields {} for absent or non-object values."""
    return cast(dict[str, object], value) if isinstance(value, dict) else {}


def text(value: object) -> str | None:
    return value if isinstance(value, str) else None


def number(value: object) -> int:
    if isinstance(value, (int, float)) and math.isfinite(value) and value >= 0:
        return int(value)
    return 0


def agent_key(source: str, identifier: object) -> str:
    return hashlib.sha256(f"{source}:{identifier}".encode()).hexdigest()[:16]


def repository(
    config: Config, directory: str = "", name: str = "", git_root: str = ""
) -> str | None:
    if name:
        normalized = name.casefold().removesuffix(".git")
        for repo in config["repositories"]:
            names = (repo["name"], *repo.get("aliases", []))
            if any(
                normalized == candidate.casefold().removesuffix(".git")
                for candidate in names
            ):
                return repo["name"]
    for location in dict.fromkeys((directory, git_root)):
        if not location:
            continue
        path = Path(location).expanduser()
        for repo in config["repositories"]:
            for root in repo.get("paths", []):
                pattern = str(Path(root).expanduser())
                if any(candidate.match(pattern) for candidate in (path, *path.parents)):
                    return repo["name"]
    return None


def workspace(path: Path) -> dict[str, str]:
    result: dict[str, str] = {}
    if path.exists():
        for line in path.read_text(errors="replace").splitlines():
            match = re.match(r"^(cwd|git_root|repository):\s*(.*?)\s*$", line)
            if match:
                result[match[1]] = match[2].strip("'\"")
    return result


def record(
    source: str,
    identifier: object,
    repo: str,
    stamp: str | None,
    model: str | None,
    role: str,
    uncached: int,
    cached: int,
    writes: int,
    output: int,
    reasoning: int = 0,
    calls: int = 1,
    ttl: int = 300,
) -> UsageRecord:
    return {
        "source": source,
        "agent": agent_key(source, identifier),
        "repository": repo,
        "timestamp": stamp,
        "model": model or "unknown",
        "role": role,
        "calls": calls,
        "session_records": int(source == "opencode" and calls == 0),
        "prompt_uncached": uncached,
        "prompt_cached": cached,
        "cache_write": writes,
        "output": output,
        "reasoning": reasoning,
        "cache_ttl_seconds": ttl,
    }


def copilot(config: Config) -> Iterator[UsageRecord]:
    seen: set[object] = set()
    for path in sorted(Path(config["copilot"]).expanduser().glob("*/events.jsonl")):
        ws = workspace(path.parent / "workspace.yaml")
        repo = repository(
            config, ws.get("cwd", ""), ws.get("repository", ""), ws.get("git_root", "")
        )
        if not repo:
            continue
        with path.open(errors="replace") as stream:
            for line in stream:
                if '"session.usage_record"' not in line:
                    continue
                try:
                    event = project(line, COPILOT_FIELDS)
                except ValueError:
                    continue  # An actively written final line may be incomplete.
                if event.get("type") != "session.usage_record":
                    continue
                usage = mapping(mapping(event.get("data")).get("usage"))
                accounting = mapping(usage.get("accounting"))
                identity = accounting.get("usageId") or event.get("id")
                if identity and identity in seen:
                    continue
                if identity:
                    seen.add(identity)
                cached = number(usage.get("cacheReadTokens"))
                total = number(usage.get("inputTokens"))
                child = bool(usage.get("parentToolCallId"))
                source_id = accounting.get("sourceSessionId") or path.parent.name
                yield record(
                    "copilot",
                    source_id,
                    repo,
                    text(event.get("timestamp")),
                    text(usage.get("model")),
                    "implementer" if child else "supervisor",
                    max(0, total - cached),
                    cached,
                    min(number(usage.get("cacheWriteTokens")), max(0, total - cached)),
                    number(usage.get("outputTokens")),
                    number(usage.get("reasoningTokens")),
                    ttl=number(usage.get("cacheTtlSeconds")) or 300,
                )


def opencode(config: Config, state: Path) -> Iterator[UsageRecord]:
    source = Path(config["opencode"]).expanduser()
    if not source.exists():
        return
    # Copy the database and WAL, never open the live database with SQLite.
    # The private snapshot is deleted even if the schema is unsupported.
    with tempfile.TemporaryDirectory(prefix=".opencode-", dir=state) as directory:
        snapshot = Path(directory) / "usage.db"
        originals = [source, Path(str(source) + "-wal")]

        def versions() -> list[tuple[int, int, int] | None]:
            result: list[tuple[int, int, int] | None] = []
            for path in originals:
                try:
                    stat = path.stat()
                    result.append((stat.st_ino, stat.st_size, stat.st_mtime_ns))
                except FileNotFoundError:
                    result.append(None)
            return result

        for _attempt in range(5):
            before = versions()
            try:
                for original, suffix in zip(originals, ("", "-wal"), strict=True):
                    target = Path(str(snapshot) + suffix)
                    if original.exists():
                        shutil.copyfile(original, target)
                    else:
                        target.unlink(missing_ok=True)
            except FileNotFoundError:
                continue  # WAL rotated while taking the copy.
            if before == versions():
                break
        else:
            raise ValueError(
                "OpenCode database changed during snapshot; retry collection"
            )
        with closing(sqlite3.connect(snapshot)) as connection:
            columns = {
                row[1] for row in connection.execute("PRAGMA table_info(session_v2)")
            }
            if not columns:
                raise ValueError("OpenCode has no session_v2 usage table")
            parent = "parent_id" if "parent_id" in columns else "NULL"
            message_columns = {
                row[1]
                for row in connection.execute("PRAGMA table_info(session_message)")
            }
            activity_sessions: set[object] = set()
            if {"session_id", "type", "time_created", "data"} <= message_columns:
                # Project only usage and model metadata inside SQLite. Never select data
                # itself: it also holds message text, commands and tool output.
                message_parent = "s.parent_id" if "parent_id" in columns else "NULL"
                message_query = (
                    "SELECT m.session_id, s.directory, "
                    "COALESCE(json_extract(m.data, '$.time.completed'), m.time_created), "
                    "COALESCE(json_extract(m.data, '$.model.id'), s.model), "
                    "json_extract(m.data, '$.tokens.input'), "
                    "json_extract(m.data, '$.tokens.output'), "
                    "json_extract(m.data, '$.tokens.reasoning'), "
                    "json_extract(m.data, '$.tokens.cache.read'), "
                    "json_extract(m.data, '$.tokens.cache.write'), "
                    f"{message_parent} FROM session_message AS m "
                    "JOIN session_v2 AS s ON s.id = m.session_id "
                    "WHERE m.type = 'assistant' AND json_type(m.data, '$.tokens') = 'object'"
                )
                for (
                    sid,
                    directory,
                    stamp,
                    model,
                    tin,
                    tout,
                    reasoning,
                    cached,
                    writes,
                    message_parent_id,
                ) in connection.execute(message_query):
                    repo = repository(config, directory or "")
                    if not repo:
                        continue
                    activity_sessions.add(sid)
                    if model and model.startswith("{"):
                        model = text(project(model, {"id": True}).get("id"))
                    yield record(
                        "opencode",
                        sid,
                        repo,
                        datetime.fromtimestamp(stamp / 1000).astimezone().isoformat(),
                        model,
                        "implementer" if message_parent_id else "supervisor",
                        number(tin) + number(writes),
                        number(cached),
                        number(writes),
                        number(tout),
                        number(reasoning),
                    )
            query = (
                "SELECT id, directory, time_created, model, tokens_input, tokens_output, "
                "tokens_reasoning, tokens_cache_read, tokens_cache_write, cost, "
                f"{parent} FROM session_v2"
            )
            for row in connection.execute(query):
                (
                    sid,
                    directory,
                    stamp,
                    model,
                    tin,
                    tout,
                    reasoning,
                    cached,
                    writes,
                    _,
                    parent,
                ) = row
                if sid in activity_sessions:
                    continue
                repo = repository(config, directory or "")
                if not repo:
                    continue
                if model and model.startswith("{"):
                    model = text(project(model, {"id": True}).get("id"))
                stamp = datetime.fromtimestamp(stamp / 1000).astimezone().isoformat()
                yield record(
                    "opencode",
                    sid,
                    repo,
                    stamp,
                    model,
                    "implementer" if parent else "supervisor",
                    number(tin) + number(writes),
                    number(cached),
                    number(writes),
                    number(tout),
                    number(reasoning),
                    calls=0,
                )


def claude(config: Config) -> Iterator[UsageRecord]:
    records: dict[tuple[object, object], UsageRecord] = {}
    root = Path(config["claude"]).expanduser()
    for path in sorted(root.glob("**/*.jsonl")):
        with path.open(errors="replace") as stream:
            for index, line in enumerate(stream):
                if '"usage"' not in line:
                    continue
                try:
                    event = project(line, CLAUDE_FIELDS)
                except ValueError:
                    continue
                if event.get("type") != "assistant":
                    continue
                message = mapping(event.get("message"))
                usage = mapping(message.get("usage"))
                if not usage:
                    continue
                repo = repository(config, text(event.get("cwd")) or "")
                if not repo:
                    continue
                identity: tuple[object, object] = (
                    event.get("requestId"),
                    message.get("id"),
                )
                if not any(identity):
                    identity = (str(path), index)
                writes = number(usage.get("cache_creation_input_tokens"))
                item = record(
                    "claude",
                    path.stem,
                    repo,
                    text(event.get("timestamp")),
                    text(message.get("model")),
                    "implementer"
                    if event.get("isSidechain") or "subagents" in path.parts
                    else "supervisor",
                    number(usage.get("input_tokens")) + writes,
                    number(usage.get("cache_read_input_tokens")),
                    writes,
                    number(usage.get("output_tokens")),
                )
                if identity in records:
                    # Streaming message chunks can repeat cumulative usage.
                    previous = records[identity]
                    for key in CHUNK_MAXIMA:
                        previous[key] = max(previous[key], item[key])
                else:
                    records[identity] = item
    yield from records.values()
