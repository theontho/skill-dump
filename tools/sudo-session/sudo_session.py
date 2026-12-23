#!/usr/bin/env python3
"""Private-terminal sudo authentication shared with fresh agent shells."""

from __future__ import annotations

import argparse
import array
import errno
import getpass
import json
import os
from pathlib import Path
import re
import select
import shlex
import shutil
import socket
import struct
import subprocess
import sys
import time
from typing import BinaryIO, Callable, Mapping, Sequence, TypedDict, cast

ROOT = Path(__file__).resolve()
if sys.platform == "win32":
    if str(ROOT.parent) not in sys.path:
        sys.path.insert(0, str(ROOT.parent))
    import win_broker
else:
    import fcntl
STATE_ROOT = Path(os.environ.get(
    "AGENT_SESSION_STATE_HOME",
    str(Path(os.environ.get("XDG_STATE_HOME", str(Path.home() / ".local/state"))) /
        "copilot-agent-sessions"),
))
RUNTIME = Path(os.environ.get(
    "XDG_RUNTIME_DIR",
    f"/run/user/{os.getuid()}" if sys.platform == "linux" else str(STATE_ROOT),
)) / "sudo-session"
ADDRESS = RUNTIME / "control.sock"
SUDO = "/usr/bin/sudo"
TMUX = ["tmux", "-L", os.environ.get("SUDO_SESSION_TMUX_SOCKET", "sudo-session"), "-f", "/dev/null"]
TERMINAL_UNIT = "sudo-session-terminal.service"
TERMINAL_ENVIRONMENT = (
    "AGENT_SESSION_STATE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "SUDO_SESSION_TMUX_SOCKET",
)
DURATION = 3600

HELP = """\
sudo-session - share a time-limited sudo credential across agent shells

USAGE
  sudo-session start [--ssh] [--terminal] [-d|--duration DURATION]
  sudo-session extend -d|--duration DURATION
  sudo-session status
  sudo-session run [--] COMMAND [ARG ...]
  sudo-session exec [--] COMMAND [ARG ...]
  sudo-session stop
  sudo-session install-task [--persistent]
                                (Windows: one-time setup for headless S4U broker;
                                password-gated by default, --persistent skips password)
  sudo-session uninstall-task   (Windows: remove scheduled task and stop broker)
  sudo-session help [start|extend]
  sudo-session --help

COMMANDS
  start     Authenticate directly with sudo in a private local or SSH terminal,
            or via a native Windows UAC elevation prompt on Windows.
            From a non-interactive agent, use --terminal to open Terminal.app
            on macOS, a Linux desktop terminal, or Windows UAC. The person
            approves there.
            Default lifetime: 1h. -d/--duration accepts positive whole numbers
            with s (seconds), m (minutes), h (hours), or d (days).
            No suffix means seconds. Examples: 90s, 30m, 12h, 1d.
            --ssh is an optional marker; both modes need a real terminal on Unix.
            On an active session, an explicit --duration extends it to at
            least DURATION from now; without one it is left unchanged.
  extend    Give an active session at least DURATION remaining from now.
            Example: extend --duration 12h. Never shortens a longer session.
            Uses the active sudo credential and logs the change. With no
            active session it falls back to start --duration DURATION.
  status    Show whether the session is active and how much time remains.
  run       Run a command through noninteractive sudo on the authenticated
            terminal (or the elevated named-pipe broker on Windows).
            Arguments, working directory, stdout, stderr, and exit status are
            preserved. On Windows, piped/redirected stdin is forwarded;
            interactive console prompts receive EOF.
  exec      Alias for run. "sudo-session COMMAND ARG ..." is also supported;
            use run -- if the command name conflicts with a helper command.
  stop      Revoke the session immediately. Already-running commands are
            allowed to finish; new commands are rejected.
  help      Show this help. "start --help" and "extend --help" show options.

EXAMPLES
  sudo-session start                          # authenticate for one hour
  sudo-session start --duration 12h            # authenticate for twelve hours
  sudo-session start -d 24h                    # short form
  ssh -t USER@HOST sudo-session start --ssh --duration 12h
  sudo-session status
  sudo-session extend --duration 12h           # at least 12 hours from now
  sudo-session run -- id -u
  sudo-session run -- systemctl restart YOUR_SERVICE
  sudo-session stop

CHANGING THE LIFETIME
  Active session: sudo-session extend --duration 12h
  Or: sudo-session start --duration 12h (extends an active session).
  Stopped session: either command authenticates in a private terminal.
  To shorten a lifetime, stop the session and authenticate again.

TERMINAL AND PASSWORD SAFETY
  Enter the password only at sudo's private terminal prompt, never in agent
  chat, arguments, or files. Once sudo accepts it, start detaches and returns
  your terminal (or closes the --terminal window); the credential stays in a
  background tmux pane, which keeps running after SSH disconnects.
  To reattach: tmux -L sudo-session attach -t auth
  Ctrl-c in that pane ends the session; detach with Ctrl-b, d to keep it.

SCOPE AND EXPIRY
  This does not unlock bare sudo in unrelated shells or add a passwordless
  sudoers rule. Use sudo-session run for privileged commands.
  Normal sudo policy and auditing apply. Other processes running as your
  user can also use this session. Longer lifetimes increase that exposure.
  Credentials are refreshed while active, then invalidated on stop/expiry.
  Reboot or killing the background tmux pane ends the session.
  Session audit log: ~/.local/state/copilot-agent-sessions/audit.log
                    (journalctl -t sudo-session on Linux; %ProgramData%\\sudo-session\\audit.log
                    for elevated Windows brokers).

EXIT STATUS
  status: 0 active, 2 approval pending, 1 stopped. Do not restart pending approval.
  stop is safe when already stopped.
  run/exec: the command's exit status; helper errors are printed to stderr.
"""


def parse_duration(value: str) -> int:
    match = re.fullmatch(r"([0-9]+)([smhd]?)", value)
    if not match:
        raise argparse.ArgumentTypeError("Use a positive whole-number duration, such as 30m or 12h")
    try:
        seconds = int(match[1]) * {"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[match[2]]
    except ValueError:
        raise argparse.ArgumentTypeError("Duration exceeds the system limit") from None
    if not 0 < seconds <= sys.maxsize:
        raise argparse.ArgumentTypeError("Duration must be positive and within the system limit")
    return seconds


def format_duration(seconds: float) -> str:
    parts: list[str] = []
    for unit, size in (("d", 86400), ("h", 3600), ("m", 60), ("s", 1)):
        count, seconds = divmod(int(seconds), size)
        if count:
            parts.append(f"{count}{unit}")
    return " ".join(parts) or "0s"


def start_parser(prog: str = "sudo-session start", *, internal: bool = False) -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog=prog,
        description="Authenticate in a private terminal (or via Windows UAC); it is released once approved.",
        epilog=(
            "Examples: sudo-session start --duration 12h; "
            "ssh -t USER@HOST sudo-session start --ssh --duration 12h. "
            "With --duration, an active session is extended (never shortened); "
            "stop it and authenticate again to shorten its lifetime. "
            "Never enter the password in agent chat."
        ),
    )
    parser.add_argument("--ssh", action="store_true", help="mark an SSH-terminal login (no desktop needed)")
    parser.add_argument("--terminal", action="store_true", help="open a real terminal (or Windows UAC) for approval")
    parser.add_argument(
        "-d", "--duration", type=parse_duration, default=None, metavar="DURATION",
        help="session lifetime, e.g. 90s, 30m, 12h, 1d; default: 1h; bare numbers mean seconds",
    )
    if internal:
        parser.add_argument("--state-root", default=None, help=argparse.SUPPRESS)
        parser.add_argument("--pipe", default=None, help=argparse.SUPPRESS)
        parser.add_argument("--user-sid", default=None, help=argparse.SUPPRESS)
        parser.add_argument("--persistent", action="store_true", help=argparse.SUPPRESS)
        parser.add_argument("--require-password", action="store_true", help=argparse.SUPPRESS)
        parser.add_argument("--detach", action="store_true", help=argparse.SUPPRESS)
    return parser


def extend_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="sudo-session extend",
        description="Give an active session at least the requested time remaining from now.",
        epilog=(
            "Example: sudo-session extend --duration 12h. Does not shorten a "
            "longer session. Uses the active sudo credential; no new password "
            "prompt. The change is audited. With no active session it starts "
            "one, like start --duration."
        ),
    )
    parser.add_argument("--terminal", action="store_true", help="if starting, open a real terminal for approval")
    parser.add_argument(
        "-d", "--duration", type=parse_duration, required=True, metavar="DURATION",
        help="minimum remaining lifetime, e.g. 30m, 12h, 1d; bare numbers mean seconds",
    )
    return parser


def audit(message: str, *, state_root: Path | None = None) -> None:
    root = state_root or STATE_ROOT
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    descriptor = os.open(root / "audit.log", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    with os.fdopen(descriptor, "a") as stream:
        stream.write(f"{time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())} kind=sudo {message}\n")
    if sys.platform == "linux":
        subprocess.run(["logger", "-t", "sudo-session", "--", message], check=True)


def prepare_runtime() -> None:
    if sys.platform == "win32":
        RUNTIME.mkdir(parents=True, exist_ok=True)
        return
    RUNTIME.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = RUNTIME.lstat()
    if RUNTIME.is_symlink() or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise RuntimeError(f"Unsafe runtime directory: {RUNTIME}")


def receive_exact(connection: socket.socket, size: int) -> bytes:
    data = bytearray()
    while len(data) < size:
        chunk = connection.recv(size - len(data))
        if not chunk:
            raise RuntimeError("Credential session disconnected before returning a result")
        data.extend(chunk)
    return bytes(data)


def send_payload(
    connection: socket.socket, payload: Mapping[str, object], descriptors: Sequence[int] = (),
) -> None:
    if sys.platform == "win32":
        raise RuntimeError("Unix descriptor passing is not supported on Windows")
    data = json.dumps(payload).encode()
    if len(data) > 65536:
        raise ValueError("Command request exceeds 64 KiB")
    ancillary: list[tuple[int, int, array.array[int]]] = []
    if descriptors:
        ancillary = [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array.array("i", descriptors))]
    header = struct.pack("!I", len(data))
    sent = connection.sendmsg([header], ancillary)
    connection.sendall(header[sent:] + data)


def receive_payload(connection: socket.socket, descriptors: array.array[int]) -> object:
    if sys.platform == "win32":
        raise RuntimeError("Unix descriptor passing is not supported on Windows")
    header, ancillary, flags, _ = connection.recvmsg(4, socket.CMSG_SPACE(3 * descriptors.itemsize))
    for level, kind, value in ancillary:
        if level == socket.SOL_SOCKET and kind == socket.SCM_RIGHTS:
            descriptors.frombytes(value[:len(value) - len(value) % descriptors.itemsize])
    if flags & (socket.MSG_TRUNC | socket.MSG_CTRUNC):
        raise ValueError("Truncated command request")
    header += receive_exact(connection, 4 - len(header))
    size = struct.unpack("!I", header)[0]
    if size > 65536:
        raise ValueError("Command request exceeds 64 KiB")
    payload: object = json.loads(receive_exact(connection, size))
    return payload


class _ReplyRequired(TypedDict):
    code: int


class Reply(_ReplyRequired, total=False):
    remaining: int
    persistent: bool
    locked: bool
    error: str


def parse_reply(value: object) -> Reply:
    """Check the shape of a broker reply before trusting its fields."""
    if not isinstance(value, dict):
        raise RuntimeError("Invalid reply from credential session")
    fields = cast("dict[str, object]", value)  # JSON object keys are always strings
    if (not isinstance(fields.get("code"), int)
            or ("remaining" in fields and not isinstance(fields["remaining"], int))
            or ("persistent" in fields and not isinstance(fields["persistent"], bool))
            or ("locked" in fields and not isinstance(fields["locked"], bool))
            or ("error" in fields and not isinstance(fields["error"], str))):
        raise RuntimeError("Invalid reply from credential session")
    return cast(Reply, fields)


def format_status(reply: Reply) -> str:
    if reply.get("persistent"):
        return "active (persistent)"
    return f"active ({format_duration(remaining(reply))} remaining)"


def remaining(reply: Reply) -> int:
    if "remaining" not in reply:
        raise RuntimeError("Credential session reply is missing the remaining time")
    return reply["remaining"]


def command_arguments(value: object) -> list[str] | None:
    """Return a non-empty list of NUL-free strings, or None if value is not one."""
    if not isinstance(value, list) or not value:
        return None
    arguments: list[str] = []
    for item in cast("list[object]", value):
        if not isinstance(item, str) or "\0" in item:
            return None
        arguments.append(item)
    return arguments


def request(
    payload: Mapping[str, object],
    descriptors: Sequence[int] = (),
    *,
    stdin_stream: BinaryIO | None = None,
    stdout_stream: BinaryIO | None = None,
    stderr_stream: BinaryIO | None = None,
) -> Reply:
    if sys.platform == "win32":
        return cast(Reply, win_broker.request(
            payload,
            stdin_stream=stdin_stream,
            stdout_stream=stdout_stream,
            stderr_stream=stderr_stream,
        ))
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
        try:
            connection.connect(str(ADDRESS))
        except OSError as error:
            # Keep already-running Linux sessions usable during an upgrade.
            if error.errno != errno.EPROTOTYPE or not sys.platform.startswith("linux"):
                raise
            with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as legacy:
                legacy.connect(str(ADDRESS))
                data = json.dumps(payload).encode()
                if len(data) > 65536:
                    raise ValueError("Command request exceeds 64 KiB")
                ancillary: list[tuple[int, int, array.array[int]]] = []
                if descriptors:
                    ancillary = [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array.array("i", descriptors))]
                legacy.sendmsg([data], ancillary)
                reply = legacy.recv(65536)
                if not reply:
                    raise RuntimeError("Credential session disconnected before returning a result")
                return parse_reply(json.loads(reply))
        send_payload(connection, payload, descriptors)
        received = array.array("i")
        try:
            return parse_reply(receive_payload(connection, received))
        finally:
            for descriptor in received:
                os.close(descriptor)


def respond(connection: socket.socket, payload: Mapping[str, object]) -> None:
    try:
        send_payload(connection, payload)
    except (BrokenPipeError, ConnectionResetError):
        audit("Client disconnected before receiving command result")
    finally:
        connection.close()


def remove_legacy_grant() -> None:
    if sys.platform != "linux":
        return
    unit = f"sudo-session-expire-{os.getuid()}.timer"
    timer = subprocess.run(["systemctl", "is-active", "--quiet", unit])
    if timer.returncode not in (0, 3, 4):
        raise RuntimeError("Unable to check for a legacy sudo grant")
    if timer.returncode == 0:
        grant = f"/etc/sudoers.d/90-sudo-session-{os.getuid()}"
        subprocess.run([SUDO, "-n", "--", "/usr/bin/rm", "-f", grant], check=True)
        subprocess.run([SUDO, "-k"], check=True)
        audit("Removed legacy passwordless grant; requiring fresh terminal authentication")
        print("Removed the old passwordless grant. Authenticate again below.", flush=True)
        if subprocess.run([SUDO, "-v"]).returncode:
            raise RuntimeError("Sudo authentication failed after removing the legacy grant")


def detach_clients() -> None:
    """Release the authenticating terminal; the pane keeps the sudo credential."""
    if os.environ.get("TMUX"):
        subprocess.run([*TMUX, "detach-client", "-s", "auth"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def serve(
    duration: float | None = None,
    *,
    pipe: str | None = None,
    state_root: Path | None = None,
    persistent: bool = False,
    require_password: bool = False,
    detach: bool = False,
    expected_user_sid: str | None = None,
    password_verifier: Callable[[str, str], bool] | None = None,
) -> None:
    if duration is None:
        duration = DURATION
    if sys.platform == "win32":
        if detach and win_broker.maybe_breakaway_serve(
            ROOT, duration, pipe=pipe, persistent=persistent, expected_user_sid=expected_user_sid,
        ):
            return
        def _audit(message: str) -> None:
            audit(message, state_root=state_root)
        win_broker.serve(
            duration,
            audit=_audit,
            format_duration=format_duration,
            pipe=pipe,
            persistent=persistent,
            require_password=require_password,
            expected_user_sid=expected_user_sid,
            password_verifier=password_verifier,
        )
        return
    prepare_runtime()
    with (RUNTIME / "lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError("A credential session is already running") from None
        ADDRESS.unlink(missing_ok=True)
        # Password entry happens only on this private, controlling terminal.
        if subprocess.run([SUDO, "-v"]).returncode:
            raise RuntimeError("Sudo authentication failed")
        remove_legacy_grant()
        deadline = time.monotonic() + duration
        refresh = time.monotonic() + 30
        jobs: list[tuple[subprocess.Popen[bytes], socket.socket, str]] = []
        active = True
        server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            server.bind(str(ADDRESS))
            os.chmod(ADDRESS, 0o600)
            server.listen(16)
            lifetime = format_duration(duration)
            audit(f"Started {lifetime} authenticated terminal session ({duration} seconds)")
            print(f"Sudo session active for {lifetime}; releasing this terminal.", flush=True)
            detach_clients()
            while active or jobs:
                now = time.monotonic()
                if active and now >= refresh:
                    active = subprocess.run([SUDO, "-n", "-v"]).returncode == 0
                    refresh = now + 30
                if active and now >= deadline:
                    active = False
                if not active and server.fileno() != -1:
                    server.close()
                    subprocess.run([SUDO, "-k"], check=True)
                    ADDRESS.unlink(missing_ok=True)
                    audit("Revoked credential session; already-running commands may finish")
                for process, connection, command in jobs[:]:
                    code = process.poll()
                    if code is not None:
                        audit(f"command={command} exit={code}")
                        respond(connection, {"code": code})
                        jobs.remove((process, connection, command))
                if not active:
                    time.sleep(0.1)
                    continue
                if not select.select([server], [], [], 0.1)[0]:
                    continue
                connection, _ = server.accept()
                connection.settimeout(2)
                descriptors = array.array("i")
                try:
                    received = receive_payload(connection, descriptors)
                    if not isinstance(received, dict):
                        raise ValueError("Invalid command request")
                    # JSON object keys are always strings.
                    payload = cast("dict[str, object]", received)
                    action = payload.get("action")
                    if time.monotonic() >= deadline:
                        active = False
                        respond(connection, {"code": 1, "error": "Credential session expired"})
                    elif action == "status":
                        active = subprocess.run([SUDO, "-n", "-v"]).returncode == 0
                        respond(connection, {
                            "code": 0 if active else 1,
                            "remaining": max(0, int(deadline - time.monotonic())),
                        })
                    elif action == "stop":
                        subprocess.run([SUDO, "-k"], check=True)
                        active = False
                        respond(connection, {"code": 0})
                    elif action == "extend":
                        extension = payload.get("duration")
                        if type(extension) is not int or not 0 < extension <= sys.maxsize:
                            raise ValueError("Invalid extension duration")
                        active = subprocess.run([SUDO, "-n", "-v"]).returncode == 0
                        if not active:
                            respond(connection, {"code": 1, "error": "Sudo credential is no longer valid"})
                        elif time.monotonic() >= deadline:
                            active = False
                            respond(connection, {"code": 1, "error": "Credential session expired"})
                        else:
                            deadline = max(deadline, time.monotonic() + extension)
                            remaining = max(0, int(deadline - time.monotonic()))
                            audit(f"Extended authenticated terminal session: {remaining} seconds remaining")
                            respond(connection, {"code": 0, "remaining": remaining})
                    elif action == "exec":
                        args = command_arguments(payload.get("args"))
                        cwd = payload.get("cwd")
                        if args is None or not isinstance(cwd, str) or len(descriptors) != 3:
                            raise ValueError("Invalid command arguments or standard streams")
                        process = subprocess.Popen(
                            [SUDO, "-n", "--", *args], cwd=cwd,
                            stdin=descriptors[0], stdout=descriptors[1], stderr=descriptors[2],
                        )
                        jobs.append((process, connection, Path(args[0]).name))
                    else:
                        raise ValueError("Unknown session action")
                except (ValueError, OSError, RuntimeError) as error:
                    respond(connection, {"code": 1, "error": str(error)})
                finally:
                    for descriptor in descriptors:
                        os.close(descriptor)
        finally:
            server.close()
            ADDRESS.unlink(missing_ok=True)
            subprocess.run([SUDO, "-k"], check=True)
            audit("Closed authenticated terminal session")


def extend(duration: int) -> Reply | None:
    """Return the reply, or None when no session is running."""
    try:
        reply = request({"action": "extend", "duration": duration})
    except (FileNotFoundError, ConnectionRefusedError):
        return None
    if reply.get("error") == "Unknown session action":
        raise RuntimeError(
            "The running session predates extension support. Once, run sudo-session stop,\n"
            "then authenticate in a private terminal with "
            f"sudo-session start --duration {duration}s.\n"
            "New sessions support sudo-session extend."
        )
    if reply.get("error") in ("Credential session expired", "Sudo credential is no longer valid"):
        return None
    if error := reply.get("error"):
        raise RuntimeError(error)
    return reply


def _windows_headless() -> bool:
    if sys.platform != "win32":
        return False
    return bool(
        os.environ.get("SSH_CONNECTION")
        or os.environ.get("SSH_TTY")
        or win_broker.current_session_id() == 0
    )


def _unlock_windows_password(duration: int, *, in_terminal: bool = False) -> int:
    """Prompt for the Windows user password in the terminal and unlock the elevated broker."""
    if sys.platform != "win32":
        raise RuntimeError("Windows password unlock is only supported on Windows")
    if in_terminal and not _windows_headless() and not (sys.stdin.isatty() and sys.stdout.isatty()):
        wait = os.environ.get("AGENT_SESSION_TERMINAL_WAIT", "300")
        if not wait.isdecimal():
            raise RuntimeError("AGENT_SESSION_TERMINAL_WAIT must be a whole number of seconds")
        argv = [win_broker.console_executable(), str(ROOT), "start", "--duration", f"{duration}s"]
        if not win_broker.launch_console_window(argv):
            raise RuntimeError("Could not open a console window for sudo-session start")
        print("Opened a terminal for sudo password entry; never enter a password in agent chat.", flush=True)
        deadline = time.monotonic() + int(wait)
        while time.monotonic() < deadline:
            try:
                reply = request({"action": "status"})
                if reply["code"] == 0:
                    print(format_status(reply))
                    return 0
            except (FileNotFoundError, ConnectionRefusedError, BrokenPipeError, RuntimeError):
                pass
            time.sleep(0.2)
        print("Sudo approval is pending in the terminal window; check sudo-session status.")
        return 2
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise RuntimeError(
            "Authenticate from a private interactive or SSH terminal:\n"
            f"  ssh -t {getpass.getuser()}@{socket.gethostname()} "
            f"sudo-session start --ssh --duration {duration}s\n"
            "Never send the password through agent chat."
        )
    user = getpass.getuser()
    for attempt in range(3):
        try:
            password = getpass.getpass(f"[sudo-session] password for {user}: ")
        except (EOFError, KeyboardInterrupt):
            print(file=sys.stderr)
            return 1
        reply = request({"action": "unlock", "password": password, "duration": duration})
        password = ""
        if reply["code"] == 0:
            print(f"Sudo session active ({format_duration(remaining(reply))} remaining).")
            return 0
        print(
            "Sorry, try again." if attempt < 2 else "sudo-session: 3 incorrect password attempts",
            file=sys.stderr,
        )
    return 1


def _start_windows(duration: int | None = None, *, in_terminal: bool = False) -> int:
    if sys.platform != "win32":
        raise RuntimeError("Windows startup is only supported on Windows")
    if duration is not None:
        reply = extend(duration)
        if reply is not None:
            print(format_status(reply))
            return reply["code"]
    duration = duration or DURATION
    try:
        result = request({"action": "status"})
    except (FileNotFoundError, ConnectionRefusedError):
        result = Reply(code=1)
    if result["code"] == 0:
        if result.get("persistent"):
            print("active (persistent)")
            return 0
        print(
            f"Sudo session already active ({format_duration(remaining(result))} remaining).\n"
            "Existing session unchanged. To extend it, run:\n"
            f"  sudo-session extend --duration {duration}s\n"
            "To shorten it, stop the session and authenticate again."
        )
        return 0
    if result.get("locked"):
        return _unlock_windows_password(duration, in_terminal=in_terminal)
    if pending():
        print("UAC approval is pending; check sudo-session status.")
        return 2
    # If the elevated S4U At-Boot/At-Logon/on-demand Scheduled Task is installed, start it with zero UAC prompt.
    task_reply = win_broker.try_start_task()
    if task_reply is not None:
        if task_reply.get("locked"):
            return _unlock_windows_password(duration, in_terminal=in_terminal)
        if task_reply["code"] == 0:
            print(format_status(cast(Reply, task_reply)))
            return 0
    if _windows_headless():
        raise RuntimeError(
            "No sudo-session scheduled task is installed for headless use.\n"
            "Run 'sudo-session install-task' once to enable terminal password authentication."
        )
    wait = os.environ.get("AGENT_SESSION_TERMINAL_WAIT", "300")
    if not wait.isdecimal():
        raise RuntimeError("AGENT_SESSION_TERMINAL_WAIT must be a whole number of seconds")
    rem = win_broker.launch_elevated(ROOT, duration, STATE_ROOT, wait_seconds=int(wait))
    print(f"active ({format_duration(rem)} remaining)")
    return 0


def _retire_windows_broker(timeout_seconds: float = 5.0) -> None:
    """Stop any currently running Windows broker and wait for its pipe to close."""
    for action in ("shutdown", "stop"):
        try:
            reply = request({"action": action})
            if reply["code"] == 0:
                break
        except (FileNotFoundError, ConnectionRefusedError):
            return
        except (OSError, RuntimeError):
            pass
    deadline = time.monotonic() + timeout_seconds
    while time.monotonic() < deadline:
        try:
            reply = request({"action": "status"})
            if reply.get("locked"):
                # Password-gated broker stays alive on unelevated stop; elevated setup shuts it down.
                return
        except (FileNotFoundError, ConnectionRefusedError, BrokenPipeError, RuntimeError):
            return
        except OSError as error:
            # An in-flight command keeps its connected pipe instance alive while
            # draining after the listener closes, which surfaces as ERROR_PIPE_BUSY (231).
            if getattr(error, "winerror", None) != 231:
                raise
        time.sleep(0.1)


def _install_task_windows(*, persistent: bool = False) -> int:
    if sys.platform != "win32":
        raise RuntimeError("install-task is only supported on Windows")
    require_password = not persistent
    extra_args = ["--persistent"] if persistent else []
    if win_broker.is_elevated():
        win_broker.install_task_elevated(ROOT, start_now=True, require_password=require_password)
    else:
        _retire_windows_broker()
        # Always require explicit UAC approval to install an at-logon task; never
        # silently escalate a temporary time-limited session into a persistent grant.
        win_broker.run_elevated_setup(ROOT, "_install-task", extra_args, STATE_ROOT)
    # Wait for the new broker to come online (locked for password-gated, active for persistent).
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            reply = request({"action": "status"})
            if require_password and reply.get("locked"):
                print(
                    f"installed password-gated scheduled task '{win_broker.task_name()}' "
                    "(locked; authenticate with: sudo-session start)"
                )
                return 0
            if not require_password and reply["code"] == 0 and reply.get("persistent"):
                print(f"installed scheduled task '{win_broker.task_name()}'; {format_status(reply)}")
                return 0
        except (FileNotFoundError, ConnectionRefusedError, BrokenPipeError, RuntimeError):
            pass
        time.sleep(0.1)
    raise RuntimeError(
        f"Installed scheduled task '{win_broker.task_name()}', but the broker did not become ready"
    )


def _uninstall_task_windows() -> int:
    if sys.platform != "win32":
        raise RuntimeError("uninstall-task is only supported on Windows")
    if win_broker.is_elevated():
        win_broker.uninstall_task_elevated()
    else:
        win_broker.run_elevated_setup(ROOT, "_uninstall-task", [], STATE_ROOT)
    _retire_windows_broker()
    print(f"removed scheduled task '{win_broker.task_name()}' and stopped session")
    return 0


def start(duration: int | None = None) -> int:
    if sys.platform == "win32":
        return _start_windows(duration)
    if duration is not None:
        reply = extend(duration)
        if reply is not None:
            print(f"active ({format_duration(remaining(reply))} remaining)")
            return reply["code"]
    duration = duration or DURATION
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise RuntimeError(
            "Start from a private SSH terminal:\n"
            f"  ssh -t {getpass.getuser()}"
            f"@{socket.gethostname()} sudo-session start --ssh --duration {duration}s\n"
            "Or open a real terminal from an agent: sudo-session start --terminal\n"
            "Never send the password through agent chat."
        )
    prepare_runtime()
    try:
        result = request({"action": "status"})
    except (FileNotFoundError, ConnectionRefusedError):
        result = Reply(code=1)
    if result["code"] == 0:
        print(
            f"Sudo session already active ({format_duration(remaining(result))} remaining).\n"
            "Existing session unchanged. To extend it, run:\n"
            f"  sudo-session extend --duration {duration}s\n"
            "To shorten it, stop the session and authenticate again."
        )
        return 0
    command = shlex.join([sys.executable, str(ROOT), "_serve", "--duration", f"{duration}s"])
    subprocess.call([*TMUX, "new-session", "-A", "-s", "auth", command])
    try:
        result = request({"action": "status"})
    except (FileNotFoundError, ConnectionRefusedError):
        result = Reply(code=1)
    if result["code"] == 0:
        print(f"Sudo session active ({format_duration(remaining(result))} remaining); "
              "this terminal is free to close.")
        return 0
    if pending():
        print("Detached before authenticating; resume with: sudo-session start")
        return 2
    print("Sudo authentication did not establish a session.", file=sys.stderr)
    return 1


def terminal_unit_active() -> bool:
    return sys.platform != "darwin" and bool(shutil.which("systemctl")) and subprocess.run(
        ["systemctl", "--user", "is-active", "--quiet", TERMINAL_UNIT],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    ).returncode == 0


def pending() -> bool:
    if sys.platform == "win32":
        return win_broker.pending(STATE_ROOT)
    return subprocess.run(
        [*TMUX, "has-session", "-t", "auth"],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    ).returncode == 0 or terminal_unit_active()


def launch_terminal(duration: int) -> bool:
    """Open a real terminal running start; return True if it runs as a systemd unit."""
    arguments = [sys.executable, str(ROOT), "start", "--duration", f"{duration}s"]
    environment = [f"{name}={os.environ[name]}" for name in TERMINAL_ENVIRONMENT if name in os.environ]
    shell_command = shlex.join(["env", *environment, *arguments])
    prefix = shlex.split(os.environ.get("AGENT_SESSION_TERMINAL", ""))
    if sys.platform == "darwin" and not prefix:
        subprocess.run([
            "osascript", "-e", "on run argv", "-e", 'tell application "Terminal"',
            "-e", "activate", "-e", "do script (item 1 of argv)",
            "-e", "end tell", "-e", "end run", shell_command,
        ], check=True)
        return False
    if not prefix:
        for name in ("ghostty", "alacritty", "kitty", "foot", "xterm"):
            if shutil.which(name):
                prefix = [name, "-e"]
                break
    if not prefix:
        raise RuntimeError("No terminal found; set AGENT_SESSION_TERMINAL, for example 'alacritty -e'")
    executable = shutil.which(prefix[0])
    if not executable:
        raise RuntimeError(f"Terminal command not found: {prefix[0]}")
    prefix[0] = executable
    if sys.platform != "darwin" and shutil.which("systemd-run"):
        command = [
            "systemd-run", "--user", "--collect", "--quiet", f"--unit={TERMINAL_UNIT}",
            "--property=Type=exec", "--property=ExitType=cgroup",
        ]
        for name in (*TERMINAL_ENVIRONMENT, "DISPLAY", "WAYLAND_DISPLAY", "DBUS_SESSION_BUS_ADDRESS"):
            if name in os.environ:
                command.append(f"--setenv={name}={os.environ[name]}")
        # Keep the terminal and its tmux server outside the agent harness lifecycle.
        if subprocess.run([*command, "--", *prefix, *arguments]).returncode == 0:
            return True
        print("warning: systemd-run failed; the terminal may close with this agent shell",
              file=sys.stderr)
    subprocess.Popen(
        [*prefix, "bash", "-c", shell_command],
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        start_new_session=True,
    )
    return False


def start_in_terminal(duration: int | None = None) -> int:
    if sys.platform == "win32":
        return _start_windows(duration, in_terminal=True)
    if duration is not None:
        reply = extend(duration)
        if reply is not None:
            print(f"active ({format_duration(remaining(reply))} remaining)")
            return reply["code"]
    duration = duration or DURATION
    try:
        result = request({"action": "status"})
    except (FileNotFoundError, ConnectionRefusedError):
        result = Reply(code=1)
    if result["code"] == 0:
        print(f"active ({format_duration(remaining(result))} remaining)")
        return 0
    wait = os.environ.get("AGENT_SESSION_TERMINAL_WAIT", "300")
    if not wait.isdecimal():
        raise RuntimeError("AGENT_SESSION_TERMINAL_WAIT must be a whole number of seconds")
    supervised = False
    if not pending():
        supervised = launch_terminal(duration)
        print("Opened a terminal for sudo approval; never enter a password in agent chat.", flush=True)
    deadline = time.monotonic() + int(wait)
    while True:
        try:
            result = request({"action": "status"})
        except (FileNotFoundError, ConnectionRefusedError):
            result = Reply(code=1)
        if result["code"] == 0:
            print(f"active ({format_duration(remaining(result))} remaining)")
            return 0
        if supervised and not pending():
            raise RuntimeError(
                "Authentication terminal exited without establishing a sudo session.\n"
                f"Inspect terminal errors with: journalctl --user -u {TERMINAL_UNIT}"
            )
        if time.monotonic() >= deadline:
            print("Sudo approval is pending in the existing terminal; check sudo-session status.")
            return 2
        time.sleep(0.2)


def main() -> int:
    args = sys.argv[1:]
    action = args.pop(0) if args else "help"
    if action == "help" and args in (["start"], ["extend"]):
        (start_parser() if args[0] == "start" else extend_parser()).print_help()
        return 0
    if action == "_serve":
        options = start_parser("sudo-session _serve", internal=True).parse_args(args)
        raw_state = getattr(options, "state_root", None)
        state_override = Path(raw_state) if isinstance(raw_state, str) and raw_state else None
        serve(
            options.duration,
            pipe=getattr(options, "pipe", None),
            state_root=state_override,
            persistent=bool(getattr(options, "persistent", False)),
            require_password=bool(getattr(options, "require_password", False)),
            detach=bool(getattr(options, "detach", False)),
            expected_user_sid=getattr(options, "user_sid", None),
        )
        return 0
    if action in ("_install-task", "_uninstall-task"):
        if sys.platform != "win32":
            raise RuntimeError(f"{action} is only supported on Windows")
        setup = argparse.ArgumentParser(prog=f"sudo-session {action}")
        setup.add_argument("--user-sid", default=None)
        setup.add_argument("--no-start", action="store_true")
        setup.add_argument("--persistent", action="store_true")
        opts = setup.parse_args(args)
        if action == "_install-task":
            win_broker.install_task_elevated(
                ROOT,
                expected_user_sid=opts.user_sid,
                start_now=not opts.no_start,
                require_password=not opts.persistent,
            )
        else:
            win_broker.uninstall_task_elevated(expected_user_sid=opts.user_sid)
        return 0
    if action == "install-task":
        setup = argparse.ArgumentParser(prog="sudo-session install-task")
        setup.add_argument(
            "--persistent", action="store_true",
            help="keep the task always unlocked (skip terminal password prompt)",
        )
        opts = setup.parse_args(args)
        return _install_task_windows(persistent=bool(opts.persistent))
    if action == "uninstall-task":
        if args:
            raise RuntimeError("Usage: sudo-session uninstall-task")
        return _uninstall_task_windows()
    if action == "start":
        options = start_parser().parse_args(args)
        if options.terminal:
            return start_in_terminal(options.duration)
        return start(options.duration)
    if action == "extend":
        options = extend_parser().parse_args(args)
        reply = extend(options.duration)
        if reply is None:
            print(f"No active sudo session; starting one for {format_duration(options.duration)}.",
                  file=sys.stderr)
            if options.terminal:
                return start_in_terminal(options.duration)
            return start(options.duration)
        print(f"active ({format_duration(remaining(reply))} remaining)")
        return reply["code"]
    if action in ("status", "stop"):
        if args:
            raise RuntimeError(f"Usage: sudo-session {action}")
        try:
            reply = request({"action": action})
        except (FileNotFoundError, ConnectionRefusedError):
            if action == "status" and pending():
                if sys.platform == "win32":
                    print("UAC approval is pending; do not restart it.")
                else:
                    print("Sudo approval is pending in the existing terminal; do not restart it.")
                return 2
            if action == "stop" and pending():
                if sys.platform == "win32":
                    print("UAC approval is still pending; cancel or dismiss the UAC prompt first.", file=sys.stderr)
                    return 2
                subprocess.run([*TMUX, "kill-session", "-t", "auth"], check=True)
            print("stopped")
            return 1 if action == "status" else 0
        if error := reply.get("error"):
            raise RuntimeError(error)
        if action == "status":
            print(format_status(reply) if reply["code"] == 0 else "stopped")
        else:
            print("sudo session stopped")
        return reply["code"]
    if action in ("help", "--help", "-h"):
        if args:
            raise RuntimeError("Usage: sudo-session help [start|extend]")
        print(HELP, end="")
        return 0
    if action not in ("run", "exec"):
        args.insert(0, action)
    elif args and args[0] == "--":
        args.pop(0)
    if not args:
        raise RuntimeError("No command specified")
    try:
        if sys.platform == "win32":
            has_stdin = False
            stdin_stream: BinaryIO | None = None
            try:
                if sys.stdin is not None and not sys.stdin.isatty():
                    stdin_stream = sys.stdin.buffer
                    has_stdin = True
            except (OSError, AttributeError, ValueError):
                has_stdin = False
            reply = request(
                {"action": "exec", "args": args, "cwd": os.getcwd(), "has_stdin": has_stdin},
                stdin_stream=stdin_stream,
                stdout_stream=sys.stdout.buffer,
                stderr_stream=sys.stderr.buffer,
            )
        else:
            reply = request(
                {"action": "exec", "args": args, "cwd": os.getcwd()},
                [sys.stdin.fileno(), sys.stdout.fileno(), sys.stderr.fileno()],
            )
    except (FileNotFoundError, ConnectionRefusedError):
        if sys.platform == "win32":
            raise RuntimeError("No active sudo session; run 'sudo-session start' to approve elevation via UAC") from None
        raise RuntimeError("No active sudo session; authenticate over SSH with sudo-session start --ssh") from None
    if error := reply.get("error"):
        raise RuntimeError(error)
    return reply["code"] if reply["code"] >= 0 else 128 - reply["code"]


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, RuntimeError) as error:
        if sys.stderr is not None:
            print(f"sudo-session: {error}", file=sys.stderr)
        else:
            try:
                if sys.platform == "win32" and win_broker.is_elevated():
                    win_broker.write_elevated_audit(f"error={error}")
                else:
                    audit(f"error={error}")
            except OSError:
                pass
        sys.exit(1)
