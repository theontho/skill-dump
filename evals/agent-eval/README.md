# Agent Eval Harness (`evals/agent-eval`)

Reproducible, isolated evaluation suite for `skill-dump` agent instructions, skills, and CLI tooling. Each case recreates a real recurring failure mode mined from cross-fleet history.

## Quick start

Run all cases with the default model (`gemini-4-carbon-high`) and 4 parallel workers:

```sh
python3 evals/agent-eval/run_eval.py --tag baseline
```

Run a subset of cases or override model/concurrency:

```sh
python3 evals/agent-eval/run_eval.py --tag iter1 --model gemini-4-carbon-high --workers 4
python3 evals/agent-eval/run_eval.py --tag debug --cases agent-coord-flag-order,powershell-ssh-quoting --keep-tmp
```

Compare two runs:

```sh
python3 evals/agent-eval/run_eval.py --compare evals/agent-eval/results/baseline.json evals/agent-eval/results/final.json
```

## How it works

1. For each case in `cases.json`, `run_eval.py` creates a fresh temporary workspace populated with:
   - the case's `fixture_files`
   - an assembled `AGENTS.md` from `config.json` (`agents_md`, `extra_instruction_files`, and optional `system_overlay`)
   - `.agents/skills/` copied from `skills_dirs`
   - repo files listed in `tool_files`
2. Runs `agy -p <prompt> --model <model> --mode auto --dangerously-skip-permissions --output-format json --print-timeout <timeout>s` directly inside that temp workspace.
3. Runs deterministic graders (syntax checks, strict multi-platform `pyright`, faithful CLI shims, static/runtime assertions, and `transcript.jsonl` inspection).
4. Saves sanitized JSON results (no local paths or hostnames) to `evals/agent-eval/results/<tag>.json` and removes temporary sandboxes unless `--keep-tmp` is passed.

## Editing cases or instructions

- Edit `cases.json` to add/refine scenarios or checks.
- Edit `config.json` to adjust default model, concurrency, or which instruction/skill/tool files are staged into sandboxes.
- Edit `AGENTS.md`, `agents/*.md`, `tools/*/agents.md`, `skills/*/SKILL.md`, or `tools/*` in the repository, then re-run `run_eval.py --tag <name>` and compare against `baseline.json`.
