# skill-dump
a dumping ground for various skills I make, plus the command-line tooling my agents use on every computer.

## Install on a computer (tools, skills and agent instructions, auto-updating)

```sh
curl -fsSL https://raw.githubusercontent.com/theontho/skill-dump/main/install.sh | bash
```

This clones the repo to `~/.local/share/skill-dump` and runs `skill-dump install`, which:

- links each tool in `tools/` into `~/.local/bin` and installs its systemd user units;
- links every skill in `skills/` into `~/.agents/skills` and `~/.claude/skills`;
- links each Pi extension in `pi-extensions/` into `~/.pi/agent/extensions` when Pi is installed
  (`compact-tool-output.ts`: compact tool rows; Ctrl+O expands them);
- writes a managed block of usage notes for the installed tools into the agents' global instruction files
  (`~/.copilot/copilot-instructions.md`, `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, ... for agents that are present),
  plus `agents/working-style.md` (decide engineering calls, ask only about destructive, money, public or taste calls, without blocking),
  `agents/shell-commands.md` (how to write `rm` commands that agent permission checks can resolve)
  and `agents/hosts/<hostname>.md` when one exists for that computer;
- sets git hooks in the clone (`core.hooksPath=githooks`), so every `git pull` or checkout there reinstalls. Hooks in other checkouts of the repository (a `git worktree` or a second clone) do nothing, so working on skill-dump never repoints your install; run `skill-dump install` in a checkout by hand to install from it.
  There is no background update service: sync a computer with `skill-dump update` (or `git pull` in the clone).
  Services whose tool changed are restarted.

| Tool | What it does | Needs |
| --- | --- | --- |
| [`agent-coord`](tools/agent-coord/README.md) | Linux agent RAM ceilings, CPU/RAM/disk leases, locks and messages | Linux (systemd), macOS or Windows; a prebuilt Go binary (no Python) |
| [`agent-wait`](tools/agent-wait/README.md) | One-shot waits with hard expiry and optional inbox notification | Python 3 on Linux, macOS or Windows; agent-coord on Linux |
| [`pr-coord`](tools/pr-coordinator/README.md) | Multi-host PR landing, lifecycle and test evidence dashboards | Linux/macOS, Python 3.11+, Git, `gh`; SSH/rsync for remote work |
| [`cleanup-worktrees`](tools/worktree-cleanup/README.md) | Dry-run audit and verified retirement of stale worktrees | Linux, system Python 3.11+, Git; `gh` for PR verification |
| `sudo-session` | Share a time-limited, audited sudo credential with fresh agent shells | macOS/Linux, python3, tmux, sudo |
| `op-session` | Persistent 1Password CLI session for fresh agent shells | macOS/Linux, tmux, op, jq |
| [`cdp-session`](tools/cdp-session/README.md) | Share one approved browser DevTools (CDP) connection with fresh agent shells | macOS/Linux, python3, a Chromium browser |
| `cli-launchers` | Shared mise launchers for agent CLIs and development tools | mise |
| `hf-op` | Hugging Face token routing through op-session or an existing hf login | bash |
| [`agent-usage`](tools/agent-usage/README.md) | Counts-only daily agent tokens, API-rate estimates and weekly tokens per merged PR | Python 3.11+, gh for PR counts |
| [`host-telemetry`](tools/host-telemetry/README.md) | Per-second CPU/memory/PSI/disk/net/temperature/GPU/power samples that survive hard resets, in bounded compressed tiers with summaries and energy cost | Linux or macOS, Python 3.11+; opt-in service |

### Windows

Run the same installer from Git Bash or MSYS2 (Developer Mode on, so `ln -s` makes real symlinks):

```sh
curl -fsSL https://raw.githubusercontent.com/theontho/skill-dump/main/install.sh | bash
```

Only tools whose `OS` lists `Windows` install there (today: `agent-coord`, installed as the prebuilt
`~/.local/bin/agent-coord.exe`; put that directory on the user PATH). Each script command gets a `sh`
launcher and a `.cmd` launcher there, both naming a real Python 3.10+ interpreter: `SKILL_DUMP_PYTHON`, else `uv python find`, else `py -3`, else a `python3`/`python` that is not
the Microsoft Store stub. There are no systemd units; `agent-coord` starts at logon (an HKCU Run entry) and on
demand, and is restarted when it changes. Skills are linked and agent instructions written as on Linux.

Tools whose requirements are missing are skipped. Choose tools with `--skip` / `--only`
(saved in `~/.config/skill-dump/config` and reused when a pull reinstalls):

```sh
curl -fsSL https://raw.githubusercontent.com/theontho/skill-dump/main/install.sh | bash -s -- --skip hf-op
skill-dump status          # what is installed and when it last synced
skill-dump update          # git pull (fast-forward only) and reinstall
skill-dump uninstall
```

The installer never overwrites files it did not create; pass `--force` to move them aside
(`NAME.skill-dump-bak.TIME`). Anything removed from the repo is removed from installed computers when they next sync.
`skill-dump update` won't pull while the installed clone has local changes.

The credential helpers share one implementation per tool across macOS and Linux:
`start --terminal` opens a real approval terminal for non-interactive agents,
pending approval is preserved, and grants default to one hour. Sudo retains
command streams, working directories and active-session extension; 1Password
keepalives use the authorized foreground TTY. Run `npm run tools:test:credentials`
on either platform; `npm run tools:test` runs agent-coord's Go tests (`go test ./...` in
`tools/agent-coord`) when Go is installed.

### Adopting it on a computer that already has these tools

Have an agent follow [ADOPTING.md](ADOPTING.md). It surveys the computer,
folds any newer features, fixes or platform support from the local copies back into this repo, migrates to the
managed install and verifies it.

### Adding a tool

Create `tools/<name>/` with the program, a `README.md`, and a `tool.conf`:

```sh
DESCRIPTION="One line for skill-dump list/status"
BINS="command-name=file-in-this-dir"   # space-separated; linked into ~/.local/bin
RELEASE_BINS="command-name=."          # Go programs (package dir); prebuilt by CI, see below
UNITS="name.service name.slice"        # services enabled and started; slices load on demand
RESTART_ON_CHANGE="name.service"       # optional; restarted when this tool's files change
REQUIRES="python3 tmux systemctl"      # commands needed (systemctl = a systemd user session)
OS="Linux"                             # optional; uname -s values, or Windows (must be listed to install there)
WINDOWS_SERVICE="command-name"         # optional; on Windows, run "command-name service install|restart|uninstall"
INSTALL_ONLY=yes                       # optional; install units without enabling/starting them
PLISTS="com.example.job.plist"          # optional macOS LaunchAgents; with RESTART_ON_CHANGE, (re)loaded when they or the tool change
```

Unit files may use `{{SKILL_DUMP_HOME}}`, `{{HOME}}`, `{{USER}}`, `{{HOST}}` and `{{BIN_DIR}}`.

`RELEASE_BINS` tools are Go programs. On every push to `main`, `.github/workflows/release-tools.yml`
cross-compiles them (Linux/macOS amd64+arm64, Windows amd64) into a GitHub release tagged
`<tool>-<source hash>` (`skill-dump release-tag TOOL`; the hash covers only `*.go` without tests,
`go.mod` and `go.sum`). Install downloads the binary for this computer into
`~/.local/state/skill-dump/bin/<tool>/<tag>/`, checks it against the release's `SHA256SUMS` and links it.
Without a published release it builds with a local Go toolchain, else keeps the binary it installed last
(and warns), so a host that pulls right after a merge picks up the new binary on its next update.
`SKILL_DUMP_RELEASE_BASE` overrides the download location (tests use a `file://` directory). An optional `agents.md`
is added to the agents' global instructions on computers that install the tool. Run `npm run tools:test` and
`npm run tools:lint` before pushing.

## Use with agent skill CLIs

This repository keeps skills in the portable `skills/<name>/SKILL.md` layout and includes adapter paths for common agents:

| Agent/tool | Project path |
| --- | --- |
| Claude Code | `.claude/skills/` |
| GitHub Copilot | `.agents/skills/` |
| Codex | `.agents/skills/` |
| Cursor, Amp, Universal agents | `.agents/skills/` |

## Marketplace-style installs

Claude Code uses plugins as the installable unit for shared skills. Add this repo as a marketplace, install the bundled plugin, then reload plugins:

```text
/plugin marketplace add theontho/skill-dump
/plugin install skill-dump@theontho-skill-dump
/reload-plugins
```

Codex also uses plugins as the installable distribution unit for reusable skills. Add this repo as a plugin marketplace, then open the plugin browser and install **Skill Dump**:

```sh
codex plugin marketplace add theontho/skill-dump
codex
```

Then run `/plugins` inside Codex.

## Generic `npx skills` installs

List the skills in this repo:

```sh
npx skills add theontho/skill-dump --list --full-depth
```

Install all skills globally for Claude Code, GitHub Copilot, and Codex:

```sh
npx skills add theontho/skill-dump --skill '*' --agent claude-code --agent github-copilot --agent codex --global -y
```

Install from a local checkout:

```sh
npx skills add . --skill '*' --agent claude-code --agent github-copilot --agent codex -y
```

Local npm shortcuts are also available:

```sh
npm run skills:discover
npm run skills:list
npm run skills:install:claude
npm run skills:install:copilot
npm run skills:install:codex
npm run skills:install:all
```

The machine-readable registry is available as both `.agentskills.json` and `agentskills.json`.

## Maintaining skills

Use the repo manager so manifests, plugin metadata, hashes, and adapter symlinks stay in sync:

```sh
npm run skills:new -- my-new-skill --description "Do X when the user asks for Y."
npm run skills:sync
npm run skills:check
```

`skills:new` creates `skills/<name>/SKILL.md` and immediately regenerates `.agentskills.json`, `agentskills.json`, `.claude-plugin/`, `.codex-plugin/`, and `.agents/plugins/marketplace.json`.

## License

The repository is [MIT licensed](LICENSE) except for
[`tools/worktree-cleanup/`](tools/worktree-cleanup/), which retains its original
[GPL-3.0-or-later license](tools/worktree-cleanup/LICENSE).
