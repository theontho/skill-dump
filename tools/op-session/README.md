# op-session

Keeps a time-limited 1Password CLI grant shared across fresh agent shells —
in an authenticated tmux pane on macOS and Linux, or in a detached per-user
named-pipe broker (`\\.\pipe\op-session-<USER_SID>`) on Windows.

On **Windows**, install Python 3.10+ and 1Password CLI (`op.exe`). No WSL,
tmux, or PowerShell-only process persistence is needed: once started, every
shell for your Windows user (PowerShell, `pwsh`, `cmd.exe`, Git Bash, and
non-interactive agent tool calls) shares the same keepalive-maintained session
with the exact same commands, `configure` defaults, and duration ranges
(`30m`, `12h`, `24h`, `1d`, etc.) as macOS and Linux.

```sh
op-session status                # 0 active, 2 approval pending, 1 inactive
op-session logs                  # most recent authentication attempt's diagnostics
op-session configure --address my.1password.com --email you@example.com
                                 # once per machine: account defaults (not secrets)
op-session configure --from-app  # or copy them from the desktop app's account list
op-session start                 # authenticate once in an interactive terminal
op-session signin                # CLI-only password sign-in, including locally
op-session start --cli -d 12h     # explicit 12-hour CLI-only lease
op-session start --terminal      # open a real terminal from an agent harness
op-session extend -d 12h         # at least 12h remaining; starts if inactive
op-session vault list            # ordinary op arguments
op-session run -- vault list     # explicit op-argument form
op-session exec op vault list    # backward-compatible verbatim command form
op-session run -- op vault list  # backward-compatible explicit op executable
op-session stop
```

Default leases last one hour. Explicitly authorized longer leases accept
`-d`/`--duration` with `s`, `m`, `h` or `d` (e.g. `30m`, `12h`, `1d`).
`start --duration` on an active grant extends it to at least that long from
now, and `extend` on an inactive grant starts one; neither shortens a grant,
and `start` without `--duration` leaves an active grant unchanged. If the
1Password desktop app is unreachable (e.g. it exited after a package upgrade),
`start` launches it (`AGENT_SESSION_OP_APP` overrides the launcher).

Over SSH, on a Linux text console (no `DISPLAY` or `WAYLAND_DISPLAY`), for
durations over 12 hours, or with `--cli`, `start` skips the desktop app and signs in with the
account password in the terminal (`OP_BIOMETRIC_UNLOCK_ENABLED=false`). The
first time on a machine, it adds the account to the CLI with `op account add`.
With a configured address and email it passes them on, so `op` asks only for
the Secret Key and password; later sign-ins ask only for the password.
Without them, `op account add` asks for all four. When the desktop app is
reachable (not over SSH), `op-session` first reads the Secret Key from the
account's own "1Password Account" item through the app (approve there if asked)
and hands it to `op account add` in `OP_SECRET_KEY`, so even the first CLI
sign-in asks for the account password only once. The key is never printed, logged
or stored by `op-session`; `AGENT_SESSION_OP_NO_APP_KEY=1` turns this off.

`op-session configure` keeps these per-machine defaults in
`~/.config/op-session/config` (mode 0600; `AGENT_SESSION_OP_CONFIG` moves it):

```ini
address=my.1password.com
email=you@example.com
shorthand=my       # optional: op account shorthand
account=my         # optional: default OP_ACCOUNT
```

They are not secrets, and keys that look like a Secret Key, password or token
are rejected. The address also selects the account when the CLI knows several,
without the interactive chooser. `AGENT_SESSION_OP_ADDRESS`, `_EMAIL`,
`_SHORTHAND` and `_ACCOUNT` override single values; `configure` with no options
prints the current values and `--unset KEY` removes one. `signin` aliases `start --cli`; no desktop app
is started or needed. It runs a worker (`session_worker.py`) in the terminal, rather than
pasting multiple shell commands that could be consumed as prompt answers.
`--terminal --cli` preserves CLI-only mode in the new terminal window.
`OP_ACCOUNT` (or legacy `OP_SESSION_ACCOUNT`) selects a configured account.
Password sign-in has no desktop-app 12-hour limit, so `start -d 24h` lasts
the full lease while keepalives refresh the idle timeout.
`--app` forces desktop-app approval. `status` never cancels pending approval; resume its existing
terminal rather than opening another. `shell` attaches to the authorized pane.

The worker selects a configured account, signs in once, validates it, and
reads the validated account-specific `OP_SESSION_*` export from `op signin`,
ignoring its instructional comments without evaluating shell output.
It dispatches keepalives through the same foreground TTY; CLI password sessions
also send a lightweight `op account get --cache=false` server keepalive every
10 minutes (`AGENT_SESSION_SERVER_KEEPALIVE_SECONDS`) so 1Password's 30-minute
CLI inactivity timeout is refreshed across long leases. Commands are serialized
until completion, with quoted arguments, working directory and exit status
preserved. Command output is returned and deleted, not retained as diagnostics.
Expiry or failed keepalive ends the session and records the reason without
starting another sign-in. State and credential-safe audit records live in
`~/.local/state/copilot-agent-sessions/`.

Authentication stages and `op`'s stderr are retained in a private, mode-0600
`op/auth.log` under that state directory, replaced on the next attempt.
Sign-in stdout (the session token), terminal input, and dispatched command
output are never logged. If the authentication pane exits, `start` prints the
last log lines instead of losing the error; `op-session logs` shows the attempt.

On macOS, enable **Keep 1Password in the menu bar** and leave the app running.
Desktop lock, quit or restart can revoke authorization before the local lease
ends. Neither keepalive nor longer leases override desktop security policy.
Verify reuse with two non-secret `op-session whoami` calls in separate shells.

`AGENT_SESSION_STATE_HOME`, `AGENT_SESSION_TMUX_SOCKET` and
`AGENT_SESSION_WORKER` isolate tests. `AGENT_SESSION_TERMINAL` selects a
launcher such as `alacritty -e`; macOS defaults to Terminal.app. Terminal
approval waits up to `AGENT_SESSION_TERMINAL_WAIT` seconds (default 300),
returning 2 if still pending. The old unbounded tmux session and
`OP_SESSION_NAME`/`OP_SESSION_TIMEOUT` settings are replaced by audited leases;
requests hold the dispatch lock until completion.

Run `npm run tools:test:credentials` for fake-credential PTY regression tests.
