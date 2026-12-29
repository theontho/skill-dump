---
name: credential-sessions
description: "Use for op-session or sudo-session authentication, persistent credential grants across fresh agent shells, repeated 1Password approval prompts, authorization loss, and credential-helper diagnosis or installation."
license: MIT
metadata:
  author: theontho
  version: "1.0.0"
---

# Persistent credential sessions

Use the installed `op-session` and `sudo-session` helpers (macOS, Linux, and
Windows).
Their canonical sources and tests are `tools/op-session/` and
`tools/sudo-session/` in the skill-dump repository. Read its `AGENTS.md` before
changing them. The clone at `~/.local/share/skill-dump` is a deployment; edit a
development checkout, not installed links or the deployment.
Never capture or reuse an administrator or 1Password account password.

## One grant for related work

1. Check `op-session status` or `sudo-session status` before authenticating.
   Exit 0 means a local lease is active, 2 means approval is already pending,
   and 1 means inactive. Resume pending approval without stopping or restarting
   it. In automated scripts, handle exit codes explicitly: on `0` proceed; on
   `2` (pending) report it and exit non-zero without calling `stop`, `start`, or
   `signin`; on `1` (inactive) report that authentication is required and exit
   non-zero (or run `start --terminal` when interactive approval is appropriate),
   never falling back to bare `sudo`. Use `op-session --help` /
   `sudo-session --help` for CLI syntax instead of reading the installed helper
   binaries.
2. If inactive, run `op-session start` or `sudo-session start` once in an
   interactive terminal. From a non-interactive harness, add `--terminal` to
   open a real terminal window for the person's approval (macOS Terminal.app,
   Linux desktop terminal, or Windows console window for `op-session`). On
   Windows, `op-session` keeps its grant in a detached per-user named-pipe
   broker (`\\.\pipe\op-session-<USER_SID>`) shared across all shells with
   keepalives and the same duration ranges as macOS/Linux; `sudo-session
   install-task` (one-time setup) installs an S4U At-Boot + At-Logon + on-demand
   elevated Scheduled Task that starts locked and unlocks for a timed lease when
   the user enters their Windows password once in an interactive or SSH terminal
   (`sudo-session start [-d DURATION]`, zero local desktop interaction; pass
   `install-task --persistent` only if an always-unlocked task is explicitly
   wanted); without the task, `sudo-session start` triggers a native UAC prompt
   on a local desktop without requiring WSL or Windows `sudo.exe`.
   Do not emulate a terminal inside a short-lived harness: its process cleanup
   may revoke the grant.
   Password (CLI) sign-in adds the account to `op` once per machine; keep that
   machine's sign-in address and email in `op-session configure --address ...
   --email ...` (or `--from-app`) so the person types only the Secret Key and
   password. Never store the Secret Key or password there.
3. Default leases last one hour. Longer leases or sudo extensions require
   explicit authorization. `sudo-session extend --duration 12h` can extend an
   active grant without another prompt, but cannot revive an expired one.
4. Route every 1Password CLI call, including scripts, through
   `op-session OP_ARGUMENT ...`. To pass secrets to a child process without
   exposing them in argv, stdout, or logs, put non-secret `op://vault/item/field`
   references in an env file (caller env vars are not forwarded into an existing pane or Windows broker) and run via
   `op-session run -- op run --env-file=PATH -- COMMAND [ARG ...]`
   instead of `op read`. The legacy `op-session exec op ...` form also works.
   Route every privileged command through `sudo-session run -- COMMAND [ARG ...]`
   (or `sudo-session COMMAND ...`), leaving the sudo session open afterward.
   Do not rely on environment variables or sudo timestamps surviving shells.
5. Verify actual 1Password reuse with two non-secret `op-session whoami` calls
   from separate fresh shells; status alone does not prove vault access.
6. Keep the same grant throughout related work, side questions and waits.
   Stop a 1Password session you started once that work ends, not between queries;
   leave pre-existing sessions available. Leave sudo sessions open unless the
   user asks to stop them, letting their grants expire normally.

## macOS desktop integration

Enable **Keep 1Password in the menu bar** in General settings and leave the app
running. Closing its last window with that option off can quit the app and
immediately revoke CLI access. Close or hide the window rather than quitting.

Desktop authorization is bound to the terminal's TTY and start time, expires
after ten idle minutes, refreshes on use, and has a twelve-hour hard limit.
Local leases do not override app lock, quit, restart or authorization policy.
Do not disable security locks to make a grant appear persistent.

## When reuse fails

Inspect stderr, status, and the credential-safe files under
`~/.local/state/copilot-agent-sessions/`: `audit.log` and `op/auth-status`.
Never print secrets as diagnostics or repeatedly restart sign-in.
Distinguish pending approval, local expiry, app lock or exit, and helper
failure. On macOS, inspect only relevant app lifecycle/error log lines.

1Password keepalives must run through the authorized foreground pane.
Background jobs normally lose stdin's TTY. The dispatch lock must cover the
entire command, not just keystroke delivery. Failures must be recorded rather
than leaving stale `authenticated` status.

## Changing helpers

Preserve installed fixes when merging sources. Run isolated tests with fake
credentials before requesting real approval:

```sh
npm run tools:test:credentials
npm run tools:lint
npm run skills:check
```

`npm run tools:test` additionally exercises the Linux-only coordinator.
Tests cover same-TTY keepalives and fresh-shell requests, pending approval,
revocation without another sign-in, expiry, command streams and sudo extension.
Install committed changes with `skill-dump update` after they are pushed.
After a real authentication fix, verify actual reuse; mocked tests and lease
status alone are not proof that desktop authorization works.

Source: https://developer.1password.com/docs/cli/app-integration-security/
