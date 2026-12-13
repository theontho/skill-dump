"""Counts-only aggregation, public-rate estimates, and merged-PR denominators."""

import json
import math
import re
import subprocess
from collections import Counter, defaultdict
from collections.abc import Iterable, Mapping
from datetime import UTC, date, datetime, timedelta, tzinfo
from typing import Literal, NotRequired, TypedDict

from sources import UsageRecord

CountKey = Literal[
    "calls",
    "session_records",
    "prompt_uncached",
    "prompt_cached",
    "cache_write",
    "output",
    "reasoning",
]
COUNTS: tuple[CountKey, ...] = (
    "calls",
    "session_records",
    "prompt_uncached",
    "prompt_cached",
    "cache_write",
    "output",
    "reasoning",
)


class Rates(TypedDict):
    as_of: str
    models: dict[str, list[float]]


class Tally(TypedDict):
    """The summable part of an agent row or a repository summary."""

    calls: int
    session_records: int
    prompt_uncached: int
    prompt_cached: int
    cache_write: int
    output: int
    reasoning: int
    prompt_histogram: dict[str, int]
    estimated_usd_known: float
    unpriced_records: int


class Summary(Tally):
    prompt_mean: float | None
    prompt_p90: int | None
    estimated_usd: float | None


class AgentRow(Summary):
    repository: str
    source: str
    agent: str
    role: str
    model: str


class RepositorySummary(Summary):
    merged_prs: int | None
    tokens_per_merged_pr: float | None


class DailyDocument(TypedDict):
    schema_version: int
    day: str
    machine: str
    timezone: str
    collected_at: str
    rates_as_of: str
    repositories: dict[str, RepositorySummary]
    agents: list[AgentRow]
    limitations: list[str]


class PageInfo(TypedDict):
    hasNextPage: bool
    endCursor: str | None


class PullRequestNode(TypedDict, total=False):
    mergedAt: str | None


class SearchResult(TypedDict):
    issueCount: int
    pageInfo: PageInfo
    nodes: list[PullRequestNode | None]


class SearchData(TypedDict):
    search: SearchResult


class GraphQLResponse(TypedDict):
    data: SearchData
    errors: NotRequired[list[object]]


def canonical_model(model: str) -> str:
    model = re.sub(r"(claude-(?:opus|sonnet|haiku)-\d+)-(\d+)", r"\1.\2", model)
    return re.sub(r"-\d{8}$", "", model)


def estimate(record: UsageRecord, rates: Rates) -> float | None:
    model = canonical_model(record["model"])
    rate = rates["models"].get(model)
    if rate is None:
        return None
    base, cached, write, output = rate
    prompt = record["prompt_uncached"] + record["prompt_cached"]
    if model.startswith("gpt-") and record["calls"] and prompt > 272_000:
        base *= 2
        cached *= 2
        write *= 2
        output *= 1.5
    elif model == "claude-haiku-5.5" and record["calls"] and prompt > 100_000:
        base *= 5
        cached *= 5
        write *= 5
        output *= 5
    ttl = record["cache_ttl_seconds"]
    if model.startswith("gpt-") and ttl > 1800:
        write *= 2
    elif model.startswith("claude-") and ttl > 300:
        write *= 1.6
    return (
        (record["prompt_uncached"] - record["cache_write"]) * base
        + record["prompt_cached"] * cached
        + record["cache_write"] * write
        + record["output"] * output
    ) / 1_000_000


def summarize(rows: Iterable[Tally]) -> Summary:
    rows = list(rows)

    def total(key: CountKey) -> int:
        return sum(row.get(key, 0) for row in rows)

    sizes: Counter[str] = Counter()
    for row in rows:
        sizes.update(row.get("prompt_histogram", {}))
    count = sum(sizes.values())
    prompt_mean = (
        sum(int(size) * n for size, n in sizes.items()) / count if count else None
    )
    rank = math.ceil(count * 0.9)
    cumulative = 0
    prompt_p90 = None
    for size, n in sorted(sizes.items(), key=lambda item: int(item[0])):
        cumulative += n
        if cumulative >= rank:
            prompt_p90 = int(size)
            break
    estimated_usd_known = sum(row.get("estimated_usd_known", 0) for row in rows)
    unpriced_records = sum(row.get("unpriced_records", 0) for row in rows)
    # Key order matches the daily JSON written before these were typed.
    return {
        "calls": total("calls"),
        "session_records": total("session_records"),
        "prompt_uncached": total("prompt_uncached"),
        "prompt_cached": total("prompt_cached"),
        "cache_write": total("cache_write"),
        "output": total("output"),
        "reasoning": total("reasoning"),
        "prompt_mean": prompt_mean,
        "prompt_p90": prompt_p90,
        "estimated_usd_known": estimated_usd_known,
        "unpriced_records": unpriced_records,
        "estimated_usd": None if unpriced_records else estimated_usd_known,
        "prompt_histogram": dict(sizes),
    }


def aggregate(
    records: Iterable[UsageRecord], start: date, end: date, zone: tzinfo, rates: Rates
) -> dict[str, list[AgentRow]]:
    groups: defaultdict[tuple[str, str, str, str, str, str], list[UsageRecord]] = (
        defaultdict(list)
    )
    for record in records:
        if not record["timestamp"]:
            continue
        stamp = datetime.fromisoformat(record["timestamp"])
        if stamp.tzinfo is None:
            raise ValueError("usage record timestamp has no timezone")
        local_day = stamp.astimezone(zone).date()
        if not start <= local_day <= end:
            continue
        key = (
            local_day.isoformat(),
            record["repository"],
            record["source"],
            record["agent"],
            record["role"],
            canonical_model(record["model"]),
        )
        groups[key].append(record)
    days: defaultdict[str, list[AgentRow]] = defaultdict(list)
    for (day, repo, source, agent, role, model), items in sorted(groups.items()):

        def total(key: CountKey) -> int:
            return sum(item[key] for item in items)

        costs = [estimate(item, rates) for item in items]
        tally: Tally = {
            "calls": total("calls"),
            "session_records": total("session_records"),
            "prompt_uncached": total("prompt_uncached"),
            "prompt_cached": total("prompt_cached"),
            "cache_write": total("cache_write"),
            "output": total("output"),
            "reasoning": total("reasoning"),
            "prompt_histogram": dict(
                Counter(
                    str(item["prompt_uncached"] + item["prompt_cached"])
                    for item in items
                    if item["calls"]
                )
            ),
            "unpriced_records": sum(cost is None for cost in costs),
            "estimated_usd_known": sum(cost for cost in costs if cost is not None),
        }
        summary = summarize([tally])
        # Key order matches the daily JSON written before these were typed.
        days[day].append(
            {
                "repository": repo,
                "source": source,
                "agent": agent,
                "role": role,
                "model": model,
                "calls": summary["calls"],
                "session_records": summary["session_records"],
                "prompt_uncached": summary["prompt_uncached"],
                "prompt_cached": summary["prompt_cached"],
                "cache_write": summary["cache_write"],
                "output": summary["output"],
                "reasoning": summary["reasoning"],
                "prompt_histogram": summary["prompt_histogram"],
                "unpriced_records": summary["unpriced_records"],
                "estimated_usd_known": summary["estimated_usd_known"],
                "prompt_mean": summary["prompt_mean"],
                "prompt_p90": summary["prompt_p90"],
                "estimated_usd": summary["estimated_usd"],
            }
        )
    return days


def gh(*arguments: str) -> str:
    return subprocess.check_output(["gh", *arguments], text=True, timeout=120)


def merged_counts(repo: str, start: date, end: date, zone: tzinfo) -> Counter[str]:
    # Search in UTC with a one-day margin, then bucket mergedAt in the same zone
    # as usage. Fetch metadata only, never titles, bodies, or comments.
    search = (
        f"repo:{repo} is:pr is:merged "
        f"merged:{start - timedelta(days=1)}..{end + timedelta(days=1)}"
    )
    query = """query($search:String!,$cursor:String) {
      search(query:$search,type:ISSUE,first:100,after:$cursor) {
        issueCount pageInfo { hasNextPage endCursor }
        nodes { ... on PullRequest { mergedAt } }
      }
    }"""
    counts: Counter[str] = Counter()
    cursor = None
    while True:
        args = ["api", "graphql", "-f", f"query={query}", "-f", f"search={search}"]
        if cursor:
            args += ["-f", f"cursor={cursor}"]
        payload: GraphQLResponse = json.loads(gh(*args))
        if payload.get("errors"):
            raise ValueError("GitHub merged-PR query failed")
        result = payload["data"]["search"]
        if result["issueCount"] > 1000:
            raise ValueError("merged-PR search exceeds GitHub's 1000-result limit")
        for node in result["nodes"]:
            merged_at = node.get("mergedAt") if node else None
            if merged_at:
                day = datetime.fromisoformat(merged_at).astimezone(zone).date()
                if start <= day <= end:
                    counts[day.isoformat()] += 1
        if not result["pageInfo"]["hasNextPage"]:
            break
        cursor = result["pageInfo"]["endCursor"]
    return counts


def document(
    day: str,
    machine: str,
    zone: tzinfo,
    rows: list[AgentRow],
    repositories: list[str],
    merges: Mapping[str, Counter[str] | None],
    rates: Rates,
) -> DailyDocument:
    repos: dict[str, RepositorySummary] = {}
    for repo in repositories:
        summary = summarize([row for row in rows if row["repository"] == repo])
        counts = merges[repo]
        merged = counts.get(day, 0) if counts is not None else None
        total = (
            summary["prompt_uncached"] + summary["prompt_cached"] + summary["output"]
        )
        repos[repo] = {
            **summary,
            "merged_prs": merged,
            "tokens_per_merged_pr": total / merged if merged else None,
        }
    return {
        "schema_version": 1,
        "day": day,
        "machine": machine,
        "timezone": str(zone),
        "collected_at": datetime.now(UTC).isoformat(),
        "rates_as_of": rates["as_of"],
        "repositories": repos,
        "agents": rows,
        "limitations": [
            "Polling share omitted: message/tool bodies are never decoded.",
            "Supervisor means root session; implementer means a child call/session, not job intent.",
            "OpenCode prefers assistant-message activity timestamps; sessions without usage messages fall back to lifetime creation-day totals.",
            "Prompt mean/p90 excludes lifetime fallback aggregates (session_records), not timestamped message usage.",
            "USD is a public standard API-rate estimate, not subscription cost or Copilot credits.",
        ],
    }
