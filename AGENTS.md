# Agent Skills

This repo's canonical skill source is `skills/`.

Agent-specific paths are adapters only:

- `.agents/skills` points at `skills/` for GitHub Copilot, Codex, Cursor, Amp, and other agents that use the shared agent-skills path.
- `.claude/skills` points at `skills/` for Claude Code.
- `.agentskills.json` and `agentskills.json` expose the same skill registry metadata for tools that prefer a manifest.
- `.claude-plugin/` packages the repo as a Claude Code plugin marketplace entry.
- `.codex-plugin/` and `.agents/plugins/marketplace.json` package the repo as a Codex plugin marketplace entry.

When adding a skill, run:

```sh
npm run skills:new -- my-skill --description "Use when ..."
```

When changing a skill, edit `skills/<skill-name>/SKILL.md`, then run:

```sh
npm run skills:sync
```

Use `npm run skills:check` to verify manifests, plugin metadata, hashes, and adapter symlinks are current.

# Machine tooling

`tools/<name>/` holds command-line tools (listed in the README's tool table) that `bin/skill-dump install` links into `~/.local/bin` on every computer; `install.sh` bootstraps a clone at `~/.local/share/skill-dump` whose git hooks (`githooks/`) reinstall after every pull or checkout; there is no background update service. Each tool declares its commands, units and requirements in `tools/<name>/tool.conf` and may add global agent guidance in `tools/<name>/agents.md` (host-specific notes go in `agents/hosts/<hostname>.md`). Never edit installed copies in `~/.local/bin`, `~/.config/systemd/user` or the agents' instruction files; change the repo and push, then sync with `skill-dump update`. Verify with `npm run tools:test`, `npm run tools:lint`, and `npm run tools:typecheck`. To adopt the tooling on a computer (including porting its newer tool versions or platform support into this repo), follow `ADOPTING.md`.

### Python tooling standards

- Python tools under `tools/` (except `tools/worktree-cleanup`, which has its own `pyrightconfig.json`) target Python 3.10 under `pyright` `strict` mode with `reportPossiblyUnboundVariable: "error"`, checked across `Linux`, `Darwin`, and `Windows`.
- Avoid Python 3.11+ stdlib APIs (`datetime.UTC`, `tomllib`, `StrEnum`, `Self`); use Python 3.10 equivalents such as `datetime.now(timezone.utc)`.
- Guard OS-specific imports and calls (`fcntl`, `termios`, `pwd` vs `msvcrt`, `win_broker`) inside `if sys.platform == "win32":` / `else:` blocks so every platform pass typechecks cleanly.
- Annotate dynamic/JSON data (`object`, `cast`, `isinstance` narrowing) rather than leaving `Unknown` types.
- If `node_modules/.bin/pyright` is absent in a minimal checkout, check `pyright` on `PATH` once and otherwise verify with `python3 -m py_compile` and `unittest` instead of searching the system.

### Public repository hygiene

- This repository is public: never include private hostnames, Tailscale FQDNs, personal usernames or home paths, internal emails, or tokens/secret prefixes in docs, tests, or scripts—use generic placeholders (`<user>`, `<host>`, `~/.local/...`, `you@example.com`).

Tool sources: `sources.conf` lists other repositories (`NAME URL`) with the same `tools/` and `skills/` layout. Install clones each beside the skill-dump checkout (`~/.local/share/<NAME>`), `skill-dump update` fast-forwards them, and their tools, units, `agents.md` notes and skills install like this repo's own (this repo's own tool or skill wins a name clash). `agent-coord` and `pr-coord` (and the `pr-coordinator` skill) live in the `agent-coord` source, github.com/theontho/agent-coord: change and test them there. Go tools list `RELEASE_BINS`; the CI of the repository a tool comes from builds them into a release of that repository tagged `<tool>-<source hash>`, which install downloads and verifies (falling back to a local `go build`, then to the last installed binary). `skill-dump release-tag TOOL` gives the tag and `skill-dump release-base TOOL` where it is downloaded from. Installer changes (`bin/skill-dump`) are tested with fake local sources in `scripts/test_install.py` (`npm run tools:test:install`).

The credential helpers support macOS and Linux without separate platform forks.
`npm run tools:test:credentials` runs their isolated fake-credential tests on either
platform.
`hf-op` is the Hugging Face token wrapper; `npm run tools:test:hf-op` exercises it
without real credentials.
