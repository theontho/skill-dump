# CLI launchers

Shared versions of the small mise launchers previously installed by hand:
`claude`, `codex`, `copilot`, `crush`, `cursor-agent`, `gemini`, `gh`, `ghui`,
`grok`, `hunk`, `muse`, `omp`, `opencode`, `pi`, and `playwright`.

Each command selects its existing mise package with `mise use -g --quiet`,
then executes it with arguments unchanged. The launchers retain the original
`MISE_MINIMUM_RELEASE_AGE=0` behavior. Installation only creates links; it does
not download or launch those programs.

On Linux with a reachable systemd user manager and cgroup v2, the agent
launchers enter `agents.slice` unless already inside it. Install
[agent-coord](../agent-coord/README.md) for the slice and command RAM ceilings.
`gh`, `ghui`, `hunk` and `playwright` do not create agent scopes. Placement
does nothing on macOS or Windows, or if a Linux user manager cannot attach
the process (some older or restricted SSH/login setups).

Ensure pane commands and login shells resolve agents to the skill-dump
launchers (`type -a copilot`, etc.). Mise activation may put real binaries
or shims first. Invoke the launcher by its full path, or use mise's
[command wrappers](https://mise.jdx.dev/dev-tools/shims.html#command-wrappers)
to keep bare command names working across directory changes. For example,
add this to your global mise config and run `mise reshim`:

```toml
[wrappers]
copilot = "{{ env.HOME }}/.local/bin/copilot"
```

Calling a real binary directly bypasses placement.

Run `python3 -m unittest -q test_launcher` here for isolated fake-mise tests.
