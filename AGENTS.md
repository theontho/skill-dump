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

`tools/<name>/` holds command-line tools (agent-coord, sudo-session, op-session, cdp-session) that `bin/skill-dump install` links into `~/.local/bin` on every computer; `install.sh` bootstraps a clone at `~/.local/share/skill-dump` whose git hooks (`githooks/`) reinstall after every pull or checkout; there is no background update service. Each tool declares its commands, units and requirements in `tools/<name>/tool.conf`; Go tools list `RELEASE_BINS`, which CI (`.github/workflows/release-tools.yml`) builds into a release tagged `<tool>-<source hash>` that install downloads and verifies (falling back to a local `go build`, then to the last installed binary), and may add global agent guidance in `tools/<name>/agents.md` (host-specific notes go in `agents/hosts/<hostname>.md`). Never edit installed copies in `~/.local/bin`, `~/.config/systemd/user` or the agents' instruction files; change the repo and push, then sync with `skill-dump update`. Verify with `npm run tools:test` and `npm run tools:lint`. To adopt the tooling on a computer (including porting its newer tool versions or platform support into this repo), follow `ADOPTING.md`.

The credential helpers support macOS and Linux without separate platform forks.
`npm run tools:test:credentials` runs their isolated fake-credential tests on either
platform; the full tooling suite additionally needs Linux for agent-coord.
`cli-launchers` and `hf-op` retain the shared standalone launchers and Hugging Face
token wrapper; `npm run tools:test:launchers` exercises them without real agents or credentials.

`pr-coord` is opt-in. Keep real project settings in `~/.config/pr-coordinator/`
and datasets in `~/.local/state/pr-coordinator/`; only the example configuration
belongs in this repo. Test landing changes using local Git and fake `gh`, never a
live project.
