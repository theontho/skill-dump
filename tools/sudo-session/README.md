# Sudo sessions on macOS, Linux, and Windows

Use `sudo-session --help` for a complete command reference, security scope,
examples, and exit status information. `sudo-session start --help` documents
authentication options.

## Windows (native S4U broker & terminal password)

On Windows, `sudo-session` works natively with no WSL, no `tmux`, and no
Windows `sudo.exe` needed.

```powershell
# One-time setup: installs a password-gated S4U At-Boot/At-Logon elevated task
sudo-session install-task

# Authenticate once in any local or SSH terminal (asks for your Windows password):
sudo-session status
sudo-session start --duration 1h         # or -d 12h, 24h, 1d
sudo-session run -- whoami /groups       # works across all shells for the duration
sudo-session extend --duration 12h       # extends without re-prompting
sudo-session stop                        # immediately re-locks
sudo-session uninstall-task
```

`sudo-session install-task` asks for elevation **once** to copy `sudo_session.py`
and `win_broker.py` into Administrator-owned `%ProgramData%\sudo-session\bin`
and register a per-user S4U At-Boot + At-Logon + on-demand Windows Scheduled
Task (`sudo-session-<USER_SID>`, `LogonType=S4U`, `RunLevel=HighestAvailable`,
registered with `TASK_DONT_ADD_PRINCIPAL_ACE` and task ACL granting only
`SYSTEM`, `Administrators`, and Read+Execute to your user SID).

By default, the installed broker **starts locked** (even at boot/logon) and
requires your Windows account password in an interactive or SSH terminal
(`sudo-session start [-d DURATION]`), with zero local desktop/UAC interaction.
The elevated broker verifies the password strictly against your user SID via
Win32 `LookupAccountSidW` + `LogonUserW` (immediately closing the logon handle
and never storing or logging the password), then unlocks a timed lease for the
requested duration without asking again until expiry or `sudo-session stop`.
Pass `sudo-session install-task --persistent` if you explicitly want an
always-unlocked unattended task with no password prompt. Without `install-task`,
`sudo-session start` on a local desktop falls back to a native UAC prompt
(`ShellExecuteExW` with `"runas"`).

Elevated brokers write tamper-resistant audit logs to `%ProgramData%\sudo-session\audit.log`.
On Windows, `run`/`exec` forwards piped or redirected stdin; interactive console
prompts receive EOF. For maximum isolation of the Python interpreter itself,
install Python machine-wide under `Program Files` before running `install-task`.

Fresh PowerShell, `cmd`, and Git Bash shells reuse the same elevated session via
a per-user named pipe (`\\.\pipe\sudo-session-<USER_SID>`). The pipe is created
with `PIPE_REJECT_REMOTE_CLIENTS`, `FILE_FLAG_FIRST_PIPE_INSTANCE`, owner
`BUILTIN\Administrators`, a DACL granting only `SYSTEM`, `Administrators`, and
the owning user (excluding `FILE_CREATE_PIPE_INSTANCE`), and a Medium mandatory
label (`S:(ML;;NW;;;ME)`) so Medium-integrity shells of the same user can connect
while Low-integrity/AppContainer processes and other users are blocked by the
kernel. Each client verifies the pipe owner is `Administrators` or `SYSTEM`, and
the broker verifies each client's process token SID matches the owning user.
If started from an already-elevated Administrator terminal, the broker starts
directly without a redundant UAC prompt.

## macOS and Linux

Authenticate from a private SSH terminal, not Copilot chat:

```sh
ssh -t USER@HOST sudo-session start --ssh
```

Enter the sudo password at sudo's terminal prompt. Once sudo accepts it, the
helper detaches by itself and returns the terminal, like `op-session`; the
credential stays in a background tmux pane, so SSH can disconnect and a
`--terminal` window closes.
Use the host's reachable name or address for `USER@HOST`.

From a non-interactive agent harness, open a real terminal for approval:

```sh
sudo-session status
sudo-session start --terminal
```

macOS uses Terminal.app. On Linux, the helper picks Ghostty, Alacritty, Kitty,
Foot or Xterm and runs it as the `sudo-session-terminal` systemd user unit, so
the terminal and its tmux server outlive the agent's tool call; if that terminal
exits without authenticating, `start --terminal` fails and points at
`journalctl --user -u sudo-session-terminal`. Set `AGENT_SESSION_TERMINAL` to
override the launcher, for example `alacritty -e`. `AGENT_SESSION_TERMINAL_WAIT`
controls the approval wait (default 300 seconds). Status exits 0 when active, 2 when approval is pending,
or 1 when stopped. Resume pending approval; do not restart it.

## Session lifetime

Sessions default to **one hour**. Request **twelve hours** when authenticating:

```sh
sudo-session start --duration 12h
# Or remotely:
ssh -t USER@HOST sudo-session start --ssh --duration 12h
```

Durations accept positive whole numbers with `s`, `m`, `h`, or `d` suffixes
(seconds, minutes, hours, days). Bare numbers mean seconds. Examples: `90s`,
`30m`, `12h`, `1d`. `-d` is short for `--duration` (e.g. `sudo-session start -d 24h`).

To give an active session **at least twelve hours remaining from now**:

```sh
sudo-session extend --duration 12h
```

This uses the current valid sudo credential without another password prompt,
logs the change, and never shortens an already-longer session. `start
--duration` on an active session extends it the same way, and `extend` with no
active session falls back to `start --duration` (add `--terminal` from an
agent). `start` without `--duration` leaves an active session unchanged. To shorten a lifetime,
run `sudo-session stop`, then authenticate again with the desired `--duration`.
Stopping does not terminate already-running commands. Longer lifetimes let other
processes running as your user use the session for longer, too. No lifetime is
changed automatically.

Sessions started before extension support was installed need a one-time stop
and fresh authentication; new sessions accept `extend`.

## Running commands and revoking access

Fresh agent shells can use:

```sh
sudo-session status
sudo-session extend --duration 12h
sudo-session run -- id -u
sudo-session exec COMMAND ARGUMENTS
sudo-session stop
```

`sudo-session COMMAND ARGUMENTS` also works. Arguments, working directory, standard
input, standard output, standard error, and command exit status are preserved.
Commands run through normal noninteractive sudo on the authenticated terminal.
Sudo's configured command restrictions and auditing still apply.

The dedicated tmux terminal retains a normal sudo credential for the requested
lifetime, refreshing it every 30 seconds while the session is active. The password
is not sent to the agent, placed in arguments, saved to a file, or read by this
helper. Only sudo reads it. The local control socket is restricted to this user;
other processes running as this user share access to the authenticated session.
Stopping or expiry invalidates the credential and rejects new commands, but
does not kill commands already running.

Bare `sudo` in unrelated terminals is not unlocked. Reboot or killing the
background tmux pane ends the session. Reattach with
`tmux -L sudo-session attach -t auth`; detach with Ctrl-b, d instead of Ctrl-c
to keep it alive. Lifecycle records are in
`~/.local/state/copilot-agent-sessions/audit.log`, and additionally
`journalctl -t sudo-session` on Linux.

The command broker uses framed Unix stream sockets and descriptor passing on
both systems, preserving separate stdin/stdout/stderr without shell evaluation.
Existing Linux packet-socket sessions remain usable during upgrades.
`XDG_RUNTIME_DIR` selects its runtime root; otherwise Linux uses `/run/user/UID`
and macOS uses the private state directory. `SUDO_SESSION_TMUX_SOCKET` isolates
test sessions.

This replaces the previous desktop `pkexec` helper and does not create a
passwordless sudoers rule. If the old helper's expiry timer is active, startup
removes its passwordless grant and requires fresh terminal authentication.
Its existing expiry timer can safely finish later. `start` without `--ssh`
uses the same terminal-based authentication and requires a real terminal.

Source: `sudo_session.py` (and `win_broker.py` on Windows). Installed as
`~/.local/bin/sudo-session` (plus `sudo-session.cmd` on Windows) by
`skill-dump install`. No browser authentication endpoint is required.
