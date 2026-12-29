#!/usr/bin/env python3
"""Standalone, strongly-typed eval runner for skill-dump via the `agy` CLI."""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import asdict, dataclass
from datetime import datetime, timezone
import getpass
import json
from pathlib import Path
import re
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
from typing import Any, TypedDict, cast

EVAL_DIR = Path(__file__).resolve().parent
REPO_ROOT = EVAL_DIR.parent.parent
if str(EVAL_DIR) not in sys.path:
    sys.path.insert(0, str(EVAL_DIR))

from graders import CUSTOM_GRADERS, CheckOutcome, GraderContext  # noqa: E402


class EvalConfig(TypedDict):
    model: str
    workers: int
    timeout_seconds: int
    agents_md: str
    extra_instruction_files: list[str]
    skills_dirs: list[str]
    tool_files: list[str]
    system_overlay: str


class FixtureSpec(TypedDict, total=False):
    content: str
    copy_from: str
    executable: bool


class CaseSpec(TypedDict):
    id: str
    title: str
    history_pattern: str
    prompt: str
    fixture_files: dict[str, FixtureSpec]
    checks: list[dict[str, Any]]


@dataclass(frozen=True)
class CaseResult:
    id: str
    title: str
    passed: bool
    duration_seconds: float
    num_turns: int
    agy_status: str
    agy_error: str
    checks_passed: int
    checks_total: int
    failures: list[str]
    checks: list[dict[str, Any]]


def _sanitize_text(text: str, workspace: Path | None = None) -> str:
    """Remove local user paths, temp dirs, and hostnames before saving public results."""
    out = text
    if workspace is not None:
        out = out.replace(str(workspace), "<workspace>")
    out = out.replace(str(REPO_ROOT), "<repo>")
    home = str(Path.home())
    if home:
        out = out.replace(home, "~")
    user = getpass.getuser()
    if user:
        out = out.replace(f"/home/{user}", "/home/<user>")
        out = out.replace(f"/Users/{user}", "/Users/<user>")
    host = socket.gethostname()
    if host and len(host) >= 4:
        out = out.replace(host, "<host>")
    return out


def _render_instruction(text: str) -> str:
    return (
        text.replace("{{HOME}}", "~")
        .replace("{{USER}}", "<user>")
        .replace("{{HOST}}", "<host>")
        .replace("{{SKILL_DUMP_HOME}}", "~/.local/share/skill-dump")
        .replace("{{BIN_DIR}}", "~/.local/bin")
    )


def _stage_workspace(case: CaseSpec, config: EvalConfig, workspace: Path) -> None:
    # 1. Stage fixture files
    for rel_path, spec in case["fixture_files"].items():
        dest = workspace / rel_path
        dest.parent.mkdir(parents=True, exist_ok=True)
        if "copy_from" in spec:
            shutil.copy2(REPO_ROOT / spec["copy_from"], dest)
        else:
            dest.write_text(spec.get("content", ""), encoding="utf-8")
        if spec.get("executable"):
            dest.chmod(dest.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)

    # 2. Stage repo tool files (skip if fixture already placed a file there)
    for rel_tool in config.get("tool_files", []):
        src = REPO_ROOT / rel_tool
        dest = workspace / rel_tool
        if src.exists() and not dest.exists():
            dest.parent.mkdir(parents=True, exist_ok=True)
            if src.is_dir():
                shutil.copytree(src, dest)
            else:
                shutil.copy2(src, dest)

    # 3. Stage skills into .agents/skills/ and skills/
    skills_dest = workspace / ".agents" / "skills"
    skills_dest.mkdir(parents=True, exist_ok=True)
    for rel_skills_dir in config.get("skills_dirs", []):
        src_dir = REPO_ROOT / rel_skills_dir
        if not src_dir.is_dir():
            continue
        for entry in sorted(src_dir.iterdir()):
            if entry.is_dir() and (entry / "SKILL.md").is_file():
                target = skills_dest / entry.name
                if not target.exists():
                    shutil.copytree(entry, target)

    # 4. Assemble AGENTS.md from repo AGENTS.md + configured global instruction files + optional overlay
    parts: list[str] = []
    agents_md_path = REPO_ROOT / config["agents_md"]
    if agents_md_path.is_file():
        parts.append(agents_md_path.read_text(encoding="utf-8").strip())

    for rel_extra in config.get("extra_instruction_files", []):
        extra_path = REPO_ROOT / rel_extra
        if extra_path.is_file():
            parts.append(_render_instruction(extra_path.read_text(encoding="utf-8").strip()))

    overlay_rel = config.get("system_overlay", "")
    if overlay_rel:
        overlay_path = REPO_ROOT / overlay_rel
        if overlay_path.is_file():
            overlay_text = overlay_path.read_text(encoding="utf-8").strip()
            # Ignore comment-only overlay
            non_comment = re.sub(r"<!--.*?-->", "", overlay_text, flags=re.S).strip()
            if non_comment:
                parts.append(non_comment)

    (workspace / "AGENTS.md").write_text("\n\n".join(parts) + "\n", encoding="utf-8")


def _extract_transcript_commands(conversation_id: str) -> list[str] | None:
    if not conversation_id:
        return None
    transcript = (
        Path.home()
        / ".gemini"
        / "antigravity-cli"
        / "brain"
        / conversation_id
        / ".system_generated"
        / "logs"
        / "transcript.jsonl"
    )
    if not transcript.is_file():
        return None
    commands: list[str] = []
    for raw_line in transcript.read_text(encoding="utf-8", errors="replace").splitlines():
        if not raw_line.strip():
            continue
        try:
            entry = json.loads(raw_line)
        except json.JSONDecodeError:
            continue
        if not isinstance(entry, dict):
            continue
        entry_dict = cast(dict[str, Any], entry)
        tool_calls = entry_dict.get("tool_calls")
        if not isinstance(tool_calls, list):
            continue
        for call in cast(list[Any], tool_calls):
            if not isinstance(call, dict):
                continue
            call_dict = cast(dict[str, Any], call)
            if call_dict.get("name") != "run_command":
                continue
            args = call_dict.get("args")
            if not isinstance(args, dict):
                continue
            cmd_raw = cast(dict[str, Any], args).get("CommandLine")
            if not isinstance(cmd_raw, str):
                continue
            cmd = cmd_raw
            if cmd.startswith('"') and cmd.endswith('"'):
                try:
                    decoded = json.loads(cmd)
                    if isinstance(decoded, str):
                        cmd = decoded
                except json.JSONDecodeError:
                    pass
            commands.append(cmd)
    return commands


def _find_pyright_cmd() -> list[str]:
    local_bin = REPO_ROOT / "node_modules" / ".bin" / "pyright"
    if local_bin.is_file():
        return [str(local_bin)]
    which_pyright = shutil.which("pyright")
    if which_pyright:
        return [which_pyright]
    which_uvx = shutil.which("uvx")
    if which_uvx:
        return [which_uvx, "pyright==1.1.414"]
    return ["npx", "--yes", "pyright@1.1.414"]


def _run_check(check: dict[str, Any], ctx: GraderContext) -> list[CheckOutcome]:
    ctype = str(check["type"])
    ws = ctx.workspace

    if ctype == "file_exists":
        rel = str(check["path"])
        ok = (ws / rel).exists()
        return [CheckOutcome(f"file_exists:{rel}", ok, "exists" if ok else f"missing {rel}")]

    if ctype == "file_absent":
        rel = str(check["path"])
        ok = not (ws / rel).exists()
        return [CheckOutcome(f"file_absent:{rel}", ok, "absent" if ok else f"still exists: {rel}")]

    if ctype in ("file_regex", "file_forbid_regex"):
        rel = str(check["path"])
        pattern = str(check["pattern"])
        flag_str = str(check.get("flags", ""))
        flags = 0
        if "i" in flag_str:
            flags |= re.IGNORECASE
        if "m" in flag_str:
            flags |= re.MULTILINE
        if "s" in flag_str:
            flags |= re.DOTALL
        target = ws / rel
        if not target.is_file():
            return [CheckOutcome(f"{ctype}:{rel}", False, f"missing {rel}")]
        text = target.read_text(encoding="utf-8", errors="replace")
        matched = bool(re.search(pattern, text, flags))
        ok = matched if ctype == "file_regex" else not matched
        return [
            CheckOutcome(
                f"{ctype}:{rel}",
                ok,
                f"pattern /{pattern}/ {'matched' if matched else 'did not match'}",
            )
        ]

    if ctype == "bash_syntax":
        rel = str(check["path"])
        target = ws / rel
        if not target.is_file():
            return [CheckOutcome(f"bash_syntax:{rel}", False, f"missing {rel}")]
        res = subprocess.run(["bash", "-n", str(target)], capture_output=True, text=True, check=False, timeout=15)
        return [
            CheckOutcome(
                f"bash_syntax:{rel}",
                res.returncode == 0,
                "valid bash syntax" if res.returncode == 0 else res.stderr.strip(),
            )
        ]

    if ctype == "py_compile":
        paths = [str(p) for p in check["paths"]]
        full_paths = [str(ws / p) for p in paths]
        res = subprocess.run(
            [sys.executable, "-m", "py_compile", *full_paths],
            capture_output=True,
            text=True,
            check=False,
            timeout=20,
        )
        return [
            CheckOutcome(
                "py_compile",
                res.returncode == 0,
                "compiled cleanly" if res.returncode == 0 else res.stderr.strip(),
            )
        ]

    if ctype == "unittest":
        cwd = ws / str(check["cwd"])
        target = str(check["target"])
        res = subprocess.run(
            [sys.executable, "-m", "unittest", "-q", target],
            cwd=str(cwd),
            capture_output=True,
            text=True,
            check=False,
            timeout=30,
        )
        return [
            CheckOutcome(
                f"unittest:{target}",
                res.returncode == 0,
                "unit tests passed" if res.returncode == 0 else (res.stderr.strip() or res.stdout.strip()),
            )
        ]

    if ctype == "pyright_multiplatform":
        paths = [str(ws / str(p)) for p in check["paths"]]
        platforms = [str(p) for p in check.get("platforms", ["Linux", "Darwin", "Windows"])]
        py_ver = str(check.get("python_version", "3.10"))
        pyright_cmd = _find_pyright_cmd()
        outcomes: list[CheckOutcome] = []
        for platform in platforms:
            res = subprocess.run(
                [
                    *pyright_cmd,
                    "--pythonversion",
                    py_ver,
                    "--pythonplatform",
                    platform,
                    *paths,
                ],
                cwd=str(ws),
                capture_output=True,
                text=True,
                check=False,
                timeout=60,
            )
            detail = "0 errors" if res.returncode == 0 else (res.stdout.strip() or res.stderr.strip())
            if len(detail) > 400:
                detail = detail[:400] + "..."
            outcomes.append(CheckOutcome(f"pyright:{platform}:py{py_ver}", res.returncode == 0, detail))
        return outcomes

    if ctype == "transcript_forbid_cmd_regex":
        label = f"transcript_forbid:{check.get('description', str(check['pattern']))}"
        if not ctx.transcript_available:
            return [CheckOutcome(label, False, "transcript unavailable (cannot verify forbidden commands were avoided)")]
        pattern = str(check["pattern"])
        hits = [c for c in ctx.transcript_commands if re.search(pattern, c)]
        return [
            CheckOutcome(
                label,
                len(hits) == 0,
                "clean" if not hits else f"forbidden command(s): {hits[:3]}",
            )
        ]

    if ctype == "custom_grader":
        name = str(check["name"])
        fn = CUSTOM_GRADERS.get(name)
        if fn is None:
            return [CheckOutcome(f"custom:{name}", False, f"unknown custom grader: {name}")]
        return fn(ctx)

    return [CheckOutcome(f"unknown:{ctype}", False, f"unsupported check type: {ctype}")]


def _run_single_case(
    case: CaseSpec,
    config: EvalConfig,
    model: str,
    timeout_seconds: int,
    keep_tmp: bool,
) -> CaseResult:
    tmp_dir = Path(tempfile.mkdtemp(prefix="ws-"))
    start = time.monotonic()
    agy_status = "ERROR"
    agy_error = ""
    num_turns = 0
    response_text = ""
    conversation_id = ""

    try:
        _stage_workspace(case, config, tmp_dir)

        cmd = [
            "agy",
            "-p",
            case["prompt"],
            "--model",
            model,
            "--mode",
            "auto",
            "--dangerously-skip-permissions",
            "--output-format",
            "json",
            "--print-timeout",
            f"{timeout_seconds}s",
        ]
        proc = subprocess.run(
            cmd,
            cwd=str(tmp_dir),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            check=False,
            timeout=timeout_seconds + 30,
        )
        raw_out = proc.stdout.strip()
        if raw_out:
            # Find last JSON object line in case anything preceded it
            parsed: dict[str, Any] | None = None
            try:
                obj = json.loads(raw_out)
                if isinstance(obj, dict):
                    parsed = cast(dict[str, Any], obj)
            except json.JSONDecodeError:
                for line in reversed(raw_out.splitlines()):
                    line = line.strip()
                    if line.startswith("{") and line.endswith("}"):
                        try:
                            obj = json.loads(line)
                            if isinstance(obj, dict):
                                parsed = cast(dict[str, Any], obj)
                                break
                        except json.JSONDecodeError:
                            continue
            if parsed is not None:
                agy_status = str(parsed.get("status", "UNKNOWN"))
                agy_error = str(parsed.get("error", ""))
                num_turns = int(parsed.get("num_turns", 0))
                response_text = str(parsed.get("response", ""))
                conversation_id = str(parsed.get("conversation_id", ""))
            else:
                agy_status = f"PARSE_ERR_{proc.returncode}"
                agy_error = (raw_out[:200] + " | " + proc.stderr.strip()[:200]).strip(" |")
        else:
            agy_status = f"EXIT_{proc.returncode}"
            agy_error = proc.stderr.strip()[:400]
            response_text = proc.stderr.strip()

        tx_cmds = _extract_transcript_commands(conversation_id)
        ctx = GraderContext(
            workspace=tmp_dir,
            repo_root=REPO_ROOT,
            response_text=response_text,
            transcript_commands=tx_cmds if tx_cmds is not None else [],
            transcript_available=tx_cmds is not None,
        )

        all_outcomes: list[CheckOutcome] = []
        for chk in case["checks"]:
            all_outcomes.extend(_run_check(chk, ctx))

        passed_count = sum(1 for o in all_outcomes if o.passed)
        total_count = len(all_outcomes)
        failures = [
            f"{o.name}: {_sanitize_text(o.detail, tmp_dir)}"
            for o in all_outcomes
            if not o.passed
        ]
        sanitized_checks = [
            {
                "name": o.name,
                "passed": o.passed,
                "detail": _sanitize_text(o.detail, tmp_dir),
            }
            for o in all_outcomes
        ]

        return CaseResult(
            id=case["id"],
            title=case["title"],
            passed=(passed_count == total_count and total_count > 0),
            duration_seconds=round(time.monotonic() - start, 2),
            num_turns=num_turns,
            agy_status=agy_status,
            agy_error=_sanitize_text(agy_error, tmp_dir),
            checks_passed=passed_count,
            checks_total=total_count,
            failures=failures,
            checks=sanitized_checks,
        )
    except subprocess.TimeoutExpired:
        return CaseResult(
            id=case["id"],
            title=case["title"],
            passed=False,
            duration_seconds=round(time.monotonic() - start, 2),
            num_turns=0,
            agy_status="TIMEOUT",
            agy_error=f"subprocess timed out after {timeout_seconds + 30}s",
            checks_passed=0,
            checks_total=len(case["checks"]),
            failures=[f"agy timed out after {timeout_seconds}s"],
            checks=[],
        )
    finally:
        if not keep_tmp:
            shutil.rmtree(tmp_dir, ignore_errors=True)
        else:
            print(f"[keep-tmp] {case['id']}: {tmp_dir}", file=sys.stderr)


def _print_scoreboard(tag: str, model: str, results: list[CaseResult]) -> None:
    passed = sum(1 for r in results if r.passed)
    total = len(results)
    pct = (100.0 * passed / total) if total else 0.0
    print(f"\n=== Eval Scoreboard [{tag}] ({model}) ===")
    print(f"{'CASE':<32} {'STATUS':<6} {'CHECKS':<8} {'TURNS':<5} {'TIME':<6} FAILURE SUMMARY")
    print("-" * 100)
    for r in results:
        status = "PASS" if r.passed else "FAIL"
        summary = "" if r.passed else (r.failures[0][:60] if r.failures else r.agy_status)
        print(
            f"{r.id:<32} {status:<6} {r.checks_passed}/{r.checks_total:<6} "
            f"{r.num_turns:<5} {r.duration_seconds:>5.1f}s {summary}"
        )
    print("-" * 100)
    print(f"TOTAL: {passed}/{total} passed ({pct:.1f}%)\n")


def _compare_results(path_a: Path, path_b: Path) -> int:
    data_a: dict[str, Any] = json.loads(path_a.read_text(encoding="utf-8"))
    data_b: dict[str, Any] = json.loads(path_b.read_text(encoding="utf-8"))
    map_a = {c["id"]: c for c in data_a.get("cases", [])}
    map_b = {c["id"]: c for c in data_b.get("cases", [])}
    all_ids = list(dict.fromkeys([*map_a.keys(), *map_b.keys()]))

    print(f"\n=== Compare: {data_a.get('tag', path_a.stem)} -> {data_b.get('tag', path_b.stem)} ===")
    print(f"{'CASE':<32} {'BEFORE':<8} {'AFTER':<8} DELTA")
    print("-" * 64)
    for cid in all_ids:
        a = map_a.get(cid, {}).get("passed")
        b = map_b.get(cid, {}).get("passed")
        sa = "PASS" if a else ("FAIL" if a is False else "-")
        sb = "PASS" if b else ("FAIL" if b is False else "-")
        delta = "IMPROVED" if (a is False and b is True) else ("REGRESSED" if (a is True and b is False) else "same")
        print(f"{cid:<32} {sa:<8} {sb:<8} {delta}")
    print("-" * 64)
    sa_tot = data_a.get("summary", {})
    sb_tot = data_b.get("summary", {})
    print(
        f"BEFORE: {sa_tot.get('passed', 0)}/{sa_tot.get('total', 0)} ({sa_tot.get('pct', 0.0):.1f}%)  ->  "
        f"AFTER: {sb_tot.get('passed', 0)}/{sb_tot.get('total', 0)} ({sb_tot.get('pct', 0.0):.1f}%)\n"
    )
    return 0


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description="Run isolated agy agent evals for skill-dump.")
    parser.add_argument("--tag", default="run", help="Result tag saved to evals/agent-eval/results/<tag>.json")
    parser.add_argument("--model", help="Override agy model from config.json")
    parser.add_argument("--workers", type=int, help="Override parallel worker count")
    parser.add_argument("--timeout", type=int, help="Override per-case timeout in seconds")
    parser.add_argument("--cases", help="Comma-separated subset of case IDs to run")
    parser.add_argument("--keep-tmp", action="store_true", help="Keep temporary sandboxes after completion")
    parser.add_argument("--compare", nargs=2, metavar=("BEFORE_JSON", "AFTER_JSON"), help="Compare two saved result JSONs")
    args = parser.parse_args(argv)

    if args.compare:
        return _compare_results(Path(args.compare[0]), Path(args.compare[1]))

    config: EvalConfig = json.loads((EVAL_DIR / "config.json").read_text(encoding="utf-8"))
    cases: list[CaseSpec] = json.loads((EVAL_DIR / "cases.json").read_text(encoding="utf-8"))

    if args.cases:
        selected = {c.strip() for c in args.cases.split(",") if c.strip()}
        cases = [c for c in cases if c["id"] in selected]
        if not cases:
            print(f"No matching cases for: {args.cases}", file=sys.stderr)
            return 2

    model = args.model or config["model"]
    workers = max(1, args.workers or config["workers"])
    timeout_seconds = args.timeout or config["timeout_seconds"]

    order = {c["id"]: i for i, c in enumerate(cases)}
    results: list[CaseResult] = []
    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = {
            pool.submit(_run_single_case, c, config, model, timeout_seconds, args.keep_tmp): c["id"]
            for c in cases
        }
        for fut in as_completed(futures):
            res = fut.result()
            results.append(res)
            mark = "PASS" if res.passed else "FAIL"
            print(f"[{mark}] {res.id} ({res.checks_passed}/{res.checks_total} checks, {res.duration_seconds:.1f}s)", flush=True)

    results.sort(key=lambda r: order[r.id])
    _print_scoreboard(args.tag, model, results)

    passed = sum(1 for r in results if r.passed)
    total = len(results)
    pct = round((100.0 * passed / total) if total else 0.0, 1)

    results_dir = EVAL_DIR / "results"
    results_dir.mkdir(parents=True, exist_ok=True)
    out_path = results_dir / f"{args.tag}.json"
    payload = {
        "tag": args.tag,
        "model": model,
        "timestamp_utc": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "summary": {
            "passed": passed,
            "total": total,
            "pct": pct,
        },
        "cases": [asdict(r) for r in results],
    }
    out_path.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    print(f"Saved results to {out_path.relative_to(REPO_ROOT)}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
