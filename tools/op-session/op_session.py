#!/usr/bin/env python3
"""Keep a time-limited 1Password CLI grant in a tmux pane for fresh agent shells.

The grant lives in an authenticated tmux pane (see session_worker.py). Commands
from other shells are written to a private script and typed into that pane, one
at a time under a lock, so op sees the same TTY that signed in.
"""

from __future__ import annotations

from collections.abc import Callable, Generator
from contextlib import contextmanager
import os
from pathlib import Path
import random
import re
import shlex
import shutil
import json
import signal
import subprocess
import sys
import time
from types import FrameType
from typing import cast

KIND = "op"
NAME = f"{KIND}-session"
ROOT = Path(__file__).resolve().parent
HELPER = ROOT / "op_session.py"
WORKER = Path(os.environ.get("AGENT_SESSION_WORKER") or ROOT / "session_worker.py")
STATE_ROOT = Path(
    os.environ.get("AGENT_SESSION_STATE_HOME")
    or Path(os.environ.get("XDG_STATE_HOME") or Path.home() / ".local/state")
    / "copilot-agent-sessions"
)
STATE_DIR = STATE_ROOT / KIND
SOCKET = os.environ.get("AGENT_SESSION_TMUX_SOCKET") or f"copilot-agent-sessions-{os.getuid()}"
SESSION = f"copilot-{KIND}-{os.getuid()}"
LOCK_DIR = STATE_DIR / "send.lock"
APP_LIMIT_SECONDS = 43200
# Non-secret per-machine account defaults; see configure in USAGE.
CONFIG_KEYS = ("address", "email", "shorthand", "account")
CONFIG_ENV = {key: f"AGENT_SESSION_OP_{key.upper()}" for key in CONFIG_KEYS}
CONFIG_PATTERNS = {
    "address": r"(https?://)?[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+(:[0-9]+)?/?",
    "email": r"[^@\s]+@[^@\s]+\.[^@\s]+",
    "shorthand": r"[A-Za-z0-9_-]+",
    "account": r"[A-Za-z0-9_.:/@+-]+",
}
SESSION_FILES = ("ready", "expires", "target", "extendable")

USAGE = f"""\
usage:
  {NAME} signin [-d|--duration DURATION] [--terminal]
  {NAME} start [-d|--duration DURATION] [--terminal] [--cli|--app]
  {NAME} extend -d|--duration DURATION [--terminal] [--cli|--app]
  {NAME} configure [--address ADDRESS] [--email EMAIL] [--shorthand NAME]
                    [--account ACCOUNT] [--from-app] [--unset KEY]
  {NAME} status
  {NAME} logs
  {NAME} shell
  {NAME} stop
  {NAME} run -- OP_ARGUMENT [ARG ...]
  {NAME} exec COMMAND [ARG ...]
  {NAME} OP_ARGUMENT [ARG ...]

Commands run as: op OP_ARGUMENT [ARG ...]
The legacy exec form runs COMMAND verbatim in the authenticated pane.
run -- op ARGUMENT ... also accepts the legacy explicit op executable.
Authentication is retained in one tmux PTY for one hour by default.
DURATION is a positive whole number with s, m, h or d (bare numbers are
seconds), e.g. 30m, 12h, 24h, 1d. Longer grants need explicit authorization.
start --duration on an active session extends it to at least DURATION from
now; extend on an inactive session starts one. Neither shortens a grant.
start without --duration leaves an active session unchanged.
The grant can end earlier if 1Password invalidates authentication.
--app approves in the 1Password desktop app (default locally); if the app is
not running, start launches it. --cli signs in with the account password in
this terminal (default over SSH, on Linux without a graphical display, and
for durations over 12h, the app's limit); the first time it also asks for the email
and Secret Key to add the account to the CLI.
signin is an alias for start --cli. OP_ACCOUNT (or the legacy
OP_SESSION_ACCOUNT) selects an account without an interactive chooser.

configure saves this machine's sign-in address, email, optional shorthand
and default account (never secrets) to ~/.config/op-session/config
(AGENT_SESSION_OP_CONFIG overrides the path; AGENT_SESSION_OP_ADDRESS,
_EMAIL, _SHORTHAND and _ACCOUNT override single values). Password sign-in
then adds the account with them, so op asks only for the Secret Key (once
per machine) and the password. --from-app fills the address and email from
the desktop app's account list; with no options configure prints the
current values.
Status reports pending authentication without cancelling it.

AI agents and other non-interactive harnesses:
  Agent tool calls usually have no TTY, and many harnesses kill every process
  a command started once it returns. Plain `start` refuses to run there, and
  wrapping it in `script` or a pty only appears to work: the tmux server
  holding the grant is reaped together with the tool call. Instead:
    {NAME} status            # exit 0 active, 2 approval pending, 1 inactive
    {NAME} start --terminal  # start it in a real terminal window
  --terminal opens Terminal.app (macOS) or a desktop terminal (Linux; set
  AGENT_SESSION_TERMINAL="alacritty -e" or similar to choose one) running
  `{NAME} start`, so the session belongs to that terminal rather than
  the harness. The person approves there (Touch ID, password or 1Password).
  The command waits up to AGENT_SESSION_TERMINAL_WAIT seconds (default 300)
  and exits 0 once active, or 2 if approval is still pending; then check
  status again instead of opening another window. Once active, every fresh
  non-interactive tool call can use `{NAME} run -- ...`.
  Keep the session through related work; stop it once at the end. Never ask
  for, type, print or log the password or secrets yourself.
"""


class Exit(Exception):
    """Stop with an exit status after any message has been printed."""

    def __init__(self, status: int) -> None:
        super().__init__(status)
        self.status = status


def fail(status: int, *lines: str) -> Exit:
    for line in lines:
        print(line, file=sys.stderr)
    return Exit(status)


def usage_error() -> Exit:
    return fail(64, USAGE.rstrip("\n"))


def config_path() -> Path:
    override = os.environ.get("AGENT_SESSION_OP_CONFIG")
    if override:
        return Path(override)
    base = os.environ.get("XDG_CONFIG_HOME") or str(Path.home() / ".config")
    return Path(base) / NAME / "config"


def config_problem(key: str, value: str) -> str | None:
    if key not in CONFIG_KEYS:
        if any(word in key for word in ("secret", "password", "token", "key")):
            return (f"{key} looks like a secret; {NAME} config holds only the sign-in "
                    "address, email, shorthand and account")
        return f"unknown key {key!r} (allowed: {', '.join(CONFIG_KEYS)})"
    if not re.fullmatch(CONFIG_PATTERNS[key], value):
        return f"invalid {key} {value!r}"
    return None


def read_config(path: Path) -> dict[str, str]:
    """KEY=VALUE lines; blank lines and # comments are ignored."""
    values: dict[str, str] = {}
    try:
        text = path.read_text()
    except FileNotFoundError:
        return values
    except OSError as error:
        raise fail(78, f"cannot read {path}: {error.strerror}") from None
    for number, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        key, separator, value = line.partition("=")
        key, value = key.strip().lower(), re.sub(r"\s+#.*$", "", value).strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        problem = "expected KEY=VALUE" if not separator else config_problem(key, value)
        if problem:
            raise fail(78, f"{path}:{number}: {problem}")
        values[key] = value
    return values


def account_settings() -> dict[str, str]:
    """Configured account defaults, with AGENT_SESSION_OP_* environment overrides."""
    values = read_config(config_path())
    for key, variable in CONFIG_ENV.items():
        value = os.environ.get(variable)
        if value:
            problem = config_problem(key, value)
            if problem:
                raise fail(78, f"{variable}: {problem}")
            values[key] = value
    return values


def write_config(path: Path, values: dict[str, str]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    lines = [f"# {NAME} account defaults for this machine. Not secrets: never add the",
             "# Secret Key or password here. Edit with: op-session configure --help"]
    lines += [f"{key}={values[key]}" for key in CONFIG_KEYS if values.get(key)]
    temporary = path.with_name(f".{path.name}.{os.getpid()}")
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(descriptor, "w") as handle:
        handle.write("\n".join(lines) + "\n")
    os.replace(temporary, path)


def app_accounts() -> list[dict[str, str]]:
    """Accounts the 1Password desktop app shares with the CLI."""
    environment = dict(os.environ)
    environment.pop("OP_BIOMETRIC_UNLOCK_ENABLED", None)
    try:
        listed = subprocess.run(["op", "account", "list", "--format", "json"], env=environment,
                                stdin=subprocess.DEVNULL, capture_output=True, text=True,
                                timeout=30, check=False)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise fail(69, f"could not list 1Password app accounts: {error}") from None
    if listed.returncode != 0:
        raise fail(69, "could not list 1Password app accounts; is the desktop app running "
                   "with CLI integration enabled?", listed.stderr.strip())
    try:
        data: object = json.loads(listed.stdout or "[]")
    except json.JSONDecodeError:
        raise fail(69, "unexpected output from op account list") from None
    accounts: list[dict[str, str]] = []
    if isinstance(data, list):
        for entry in cast(list[object], data):
            if isinstance(entry, dict):
                fields = cast(dict[str, object], entry)
                account = {key: value for key in ("url", "email")
                           if isinstance(value := fields.get(key), str) and value}
                if account.get("url"):
                    accounts.append(account)
    return accounts


def configure_command(arguments: list[str]) -> int:
    path = config_path()
    values = read_config(path)
    updates: dict[str, str] = {}
    unset: list[str] = []
    from_app = False
    rest = list(arguments)
    while rest:
        argument = rest.pop(0)
        option, equals, inline = argument.partition("=")
        key = option.removeprefix("--")
        if argument == "--from-app":
            from_app = True
        elif option.startswith("--") and key in CONFIG_KEYS:
            if not equals:
                if not rest:
                    raise usage_error()
                inline = rest.pop(0)
            problem = config_problem(key, inline)
            if problem:
                raise fail(64, problem)
            updates[key] = inline
        elif option == "--unset":
            if not equals:
                if not rest:
                    raise usage_error()
                inline = rest.pop(0)
            if inline not in CONFIG_KEYS:
                raise fail(64, f"unknown key {inline!r} (allowed: {', '.join(CONFIG_KEYS)})")
            unset.append(inline)
        else:
            raise usage_error()
    if from_app:
        require_command(KIND)
        accounts = app_accounts()
        wanted = updates.get("address", "")
        if wanted:
            accounts = [a for a in accounts
                        if a["url"].lower().removeprefix("https://").rstrip("/")
                        == wanted.lower().removeprefix("https://").rstrip("/")]
        if len(accounts) != 1:
            listing = [f"  {a['url']} ({a.get('email', '?')})" for a in accounts]
            raise fail(65, "--from-app needs exactly one matching desktop-app account; "
                       "choose one with --address", *listing)
        updates.setdefault("address", accounts[0]["url"])
        if accounts[0].get("email"):
            updates.setdefault("email", accounts[0]["email"])
    if updates or unset:
        values.update(updates)
        for key in unset:
            values.pop(key, None)
        write_config(path, values)
        audit("configure", " keys=" + ",".join(sorted(values)))
    print(f"{NAME} config: {path}")
    for key in CONFIG_KEYS:
        shown = values.get(key) or "(not set)"
        override = os.environ.get(CONFIG_ENV[key])
        print(f"  {key}={shown}" + (f"  (overridden by {CONFIG_ENV[key]}={override})"
                                     if override else ""))
    return 0


def tmux(*arguments: str, capture: bool = False) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["tmux", "-L", SOCKET, *arguments], text=True, check=False,
        stdout=subprocess.PIPE if capture else subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )


def has_session() -> bool:
    return tmux("has-session", "-t", SESSION).returncode == 0


def read_line(path: Path) -> str | None:
    try:
        with path.open() as file:
            return file.readline().rstrip("\n")
    except OSError:
        return None


def write_atomic(path: Path, text: str) -> None:
    temporary = path.with_name(path.name + ".tmp")
    temporary.write_text(text + "\n")
    temporary.replace(path)


def remove(*names: str) -> None:
    for name in names:
        (STATE_DIR / name).unlink(missing_ok=True)


def get_target() -> str:
    target = read_line(STATE_DIR / "target") or ""
    if re.fullmatch(r"%[0-9]+", target):
        shown = tmux("display-message", "-p", "-t", target, "#{session_name}", capture=True)
        if shown.stdout.strip() == SESSION:
            return target
    panes = tmux("list-panes", "-t", SESSION, "-F", "#{pane_id}", capture=True).stdout.split()
    target = panes[0] if panes else ""
    if not re.fullmatch(r"%[0-9]+", target):
        raise fail(75, f"{KIND} session has no pane to run commands in")
    (STATE_DIR / "target").write_text(target + "\n")
    return target


def read_expiry() -> int | None:
    expiry = read_line(STATE_DIR / "expires")
    return int(expiry) if expiry is not None and re.fullmatch(r"[0-9]+", expiry) else None


def is_active() -> bool:
    if not has_session():
        return False
    expiry = read_expiry()
    return expiry is not None and time.time() < expiry


def audit(action: str, detail: str = "") -> None:
    stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    with (STATE_ROOT / "audit.log").open("a") as log:
        log.write(f"{stamp} kind={KIND} action={action}{detail}\n")


def ensure_state_dir() -> None:
    os.umask(0o077)
    STATE_DIR.mkdir(parents=True, exist_ok=True)
    STATE_ROOT.chmod(0o700)
    STATE_DIR.chmod(0o700)
    (STATE_ROOT / "audit.log").touch()
    (STATE_ROOT / "audit.log").chmod(0o600)


def require_command(name: str) -> None:
    if shutil.which(name) is None:
        raise fail(69, f"required command not found: {name}")


def pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


def raise_exit(signum: int, _frame: FrameType | None) -> None:
    raise Exit(128 + signum)


@contextmanager
def dispatch_lock() -> Generator[None, None, None]:
    """Hold the pane: the worker's keepalive also skips while this exists."""
    for _ in range(100):
        try:
            LOCK_DIR.mkdir()
        except FileExistsError:
            owner = read_line(LOCK_DIR / "pid") or ""
            if re.fullmatch(r"[0-9]+", owner) and not pid_alive(int(owner)):
                (LOCK_DIR / "pid").unlink(missing_ok=True)
                try:
                    LOCK_DIR.rmdir()
                except OSError:
                    pass
                continue
            time.sleep(0.1)
            continue
        break
    else:
        raise fail(75, "session is busy; detach its interactive shell and retry")
    previous = {sig: signal.signal(sig, raise_exit) for sig in (signal.SIGHUP, signal.SIGTERM)}
    try:
        (LOCK_DIR / "pid").write_text(f"{os.getpid()}\n")
        yield
    finally:
        (LOCK_DIR / "pid").unlink(missing_ok=True)
        try:
            LOCK_DIR.rmdir()
        except OSError:
            pass
        for sig, handler in previous.items():
            signal.signal(sig, handler)


def cleanup_stale_session() -> None:
    expiry = read_expiry()
    if has_session() and expiry is not None and time.time() >= expiry:
        (STATE_DIR / "auth-status").write_text("expired\n")
        audit("end", " reason=expired")
        tmux("kill-session", "-t", SESSION)
    if not has_session():
        remove(*SESSION_FILES)


def parse_duration(value: str) -> int:
    match = re.fullmatch(r"([0-9]+)([smhd]?)", value)
    if not match:
        raise fail(64, f"{NAME} duration must be a positive whole number with s, m, h or d, "
                       "such as 30m or 12h")
    digits, unit = match.groups()
    seconds = int(digits) * {"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[unit]
    if seconds <= 0 or len(digits) > 12:
        raise fail(64, f"{NAME} duration must be positive and reasonable")
    return seconds


def print_auth_status(stream: Callable[[str], object]) -> None:
    status = STATE_DIR / "auth-status"
    if status.is_file():
        stream(status.read_text().rstrip("\n"))


def status_session() -> int:
    cleanup_stale_session()
    if not is_active():
        if has_session():
            print(f"{KIND} authentication is in progress; run: {NAME} start")
            print_auth_status(print)
            return 2
        print(f"{KIND} session is not active")
        print_auth_status(print)
        return 1
    expiry = read_expiry() or 0
    expires = time.strftime("%Y-%m-%dT%H:%M:%S%z", time.localtime(expiry))
    print(f"{KIND} session active; expires {expires} ({expiry - int(time.time())}s remaining)")
    return 0


def extend_session(duration: int) -> int | None:
    """Lengthen an active session; None when there is none to extend."""
    cleanup_stale_session()
    if not is_active():
        return None
    if not (STATE_DIR / "extendable").is_file():
        raise fail(69, f"The running {KIND} session predates extension support.",
                   f"Once, run: {NAME} stop; {NAME} start --duration {duration}s")
    target = int(time.time()) + duration
    if target > (read_expiry() or 0):
        write_atomic(STATE_DIR / "expires", str(target))
        audit("extend", f" remaining_seconds={duration}")
    return status_session()


def op_app_reachable() -> bool:
    return subprocess.run(["op", "account", "list", "--format", "json"], check=False,
                          stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL).returncode == 0


def app_launcher() -> list[str]:
    override = os.environ.get("AGENT_SESSION_OP_APP")
    if override:
        return override.split()
    if sys.platform == "darwin":
        return ["open", "-g", "-a", "1Password"]
    app = shutil.which("1password")
    if app is None:
        return []
    systemd_user = shutil.which("systemd-run") is not None and subprocess.run(
        ["systemctl", "--user", "is-system-running"], check=False,
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    ).returncode == 0
    if systemd_user:
        return ["systemd-run", "--user", "--collect", "--quiet", "--", app, "--silent"]
    return ["setsid", "-f", "1password", "--silent"]


def ensure_op_app() -> None:
    """Launch the desktop app when the CLI cannot reach it (e.g. after an upgrade)."""
    if op_app_reachable():
        return
    launcher = app_launcher()
    if launcher:
        print("1Password desktop app is not reachable; launching it.", file=sys.stderr)
        try:
            subprocess.run(launcher, check=False, stdin=subprocess.DEVNULL,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        except OSError:
            pass
        deadline = time.time() + int(os.environ.get("AGENT_SESSION_OP_APP_WAIT") or 30)
        while time.time() < deadline:
            if op_app_reachable():
                return
            time.sleep(1)
    print("warning: 1Password desktop app is still not reachable; start and unlock it,\n"
          "and enable Settings > Developer > Integrate with 1Password CLI.", file=sys.stderr)


def terminal_command(duration: int, auth_mode: str) -> str:
    # A new terminal window does not inherit this environment; pass overrides on.
    words: list[str] = []
    for name in ("AGENT_SESSION_WORKER", "AGENT_SESSION_STATE_HOME",
                 "AGENT_SESSION_TMUX_SOCKET", "XDG_STATE_HOME", "XDG_CONFIG_HOME",
                 "AGENT_SESSION_OP_CONFIG", *CONFIG_ENV.values()):
        value = os.environ.get(name)
        if value:
            words.append(f"{name}={shlex.quote(value)}")
    account = os.environ.get("OP_SESSION_ACCOUNT") or os.environ.get("OP_ACCOUNT")
    if account:
        words.append(f"OP_ACCOUNT={shlex.quote(account)}")
    if words:
        words.insert(0, "env")
    words += [shlex.quote(str(HELPER)), "start", "--duration", f"{duration}s", f"--{auth_mode}"]
    return " ".join(words) + '; echo "This window can be closed once the session is active."'


def launch_terminal(command: str) -> bool:
    prefix: list[str] = []
    override = os.environ.get("AGENT_SESSION_TERMINAL")
    if override:
        prefix = override.split()
    elif sys.platform == "darwin":
        if shutil.which("osascript") is None:
            return False
        script = ["on run argv", 'tell application "Terminal"', "activate",
                  "do script (item 1 of argv)", "end tell", "end run"]
        return subprocess.run(
            ["osascript", *[arg for line in script for arg in ("-e", line)], command],
            check=False, stdout=subprocess.DEVNULL,
        ).returncode == 0
    elif os.environ.get("WAYLAND_DISPLAY") or os.environ.get("DISPLAY"):
        for candidate in ("ghostty", "alacritty", "kitty", "foot", "xterm"):
            if shutil.which(candidate):
                prefix = [candidate, "-e"]
                break
    if not prefix:
        return False
    # A new session lets the terminal, and the tmux server it starts, outlive this call.
    try:
        subprocess.Popen([*prefix, "bash", "-c", command], stdin=subprocess.DEVNULL,
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                         start_new_session=True)
    except OSError:
        return False
    return True


def start_in_terminal(duration: int, explicit: bool, auth_mode: str) -> int:
    cleanup_stale_session()
    if is_active():
        return (extend_session(duration) or 0) if explicit else status_session()
    wait = os.environ.get("AGENT_SESSION_TERMINAL_WAIT") or "300"
    if not re.fullmatch(r"[0-9]+", wait):
        raise fail(64, "AGENT_SESSION_TERMINAL_WAIT must be a whole number of seconds")
    if has_session():
        print(f"{KIND} authorization is already pending; approve it in the open terminal window.",
              file=sys.stderr)
    elif not launch_terminal(terminal_command(duration, auth_mode)):
        raise fail(69, f"could not open a terminal window for {NAME} start",
                   f"Ask the person to run '{NAME} start' in their own terminal,",
                   "or set AGENT_SESSION_TERMINAL to a launcher such as 'alacritty -e'.")
    else:
        print(f"Opened a terminal window running '{NAME} start'; "
              f"waiting up to {wait}s for approval there.", flush=True)
    deadline = time.time() + int(wait)
    while not is_active():
        if time.time() >= deadline:
            raise fail(2, f"{KIND} authorization is still pending in the terminal window.",
                       f"Do not open another one; re-check with: {NAME} status")
        time.sleep(2)
    return status_session()


def start_session(duration: int, explicit: bool, auth_mode: str) -> int:
    cleanup_stale_session()
    if is_active():
        if explicit:
            return extend_session(duration) or 0
        print("Existing session unchanged; use --duration to extend it.")
        return status_session()
    if not (sys.stdin.isatty() and sys.stdout.isatty()):
        raise fail(64, f"{NAME} start must run once in an interactive terminal",
                   "From an agent or other non-interactive harness, run",
                   f"  {NAME} start --terminal --duration {duration}s",
                   f"to open a real terminal window for approval; see {NAME} --help.")
    if not os.access(WORKER, os.X_OK):
        raise fail(69, f"session worker is not executable: {WORKER}")
    if not has_session():
        if auth_mode != "cli":
            ensure_op_app()
        remove("ready", "expires", "auth-status", "extendable")
        # tmux runs this through the user's shell, whose startup files (zshenv)
        # may reorder PATH: keep the caller's, so the worker finds the same op.
        settings = account_settings()
        account = (os.environ.get("OP_SESSION_ACCOUNT") or os.environ.get("OP_ACCOUNT")
                   or settings.get("account", ""))
        defaults = [f"{CONFIG_ENV[key]}={settings[key]}"
                    for key in ("address", "email", "shorthand") if settings.get(key)]
        worker = shlex.join([
            "env", f"PATH={os.environ.get('PATH', '')}", f"AGENT_SESSION_OP_AUTH={auth_mode}",
            f"OP_ACCOUNT={account}", *defaults, str(WORKER), KIND, SESSION, str(STATE_DIR),
            str(duration), SOCKET,
        ])
        if tmux("new-session", "-d", "-s", SESSION, worker).returncode != 0:
            raise fail(69, f"could not start the {KIND} session's tmux pane")
    subprocess.run(["tmux", "-L", SOCKET, "attach-session", "-t", SESSION], check=False,
                   env={**os.environ, "TMUX": ""})
    if not is_active():
        cleanup_stale_session()
        print(f"authentication did not establish a {KIND} session", file=sys.stderr)
        print_auth_status(lambda text: print(text, file=sys.stderr))
        log = STATE_DIR / "auth.log"
        if log.is_file():
            print(f"Authentication log: {log}", file=sys.stderr)
            print("".join(log.read_text(errors="replace").splitlines(True)[-25:]),
                  end="", file=sys.stderr)
        return 77
    audit("start", f" duration_seconds={duration}")
    return status_session()


def stop_session() -> int:
    cleanup_stale_session()
    if not has_session():
        print(f"{KIND} session is not active")
        return 0
    with dispatch_lock():
        tmux("kill-session", "-t", SESSION)
        remove(*SESSION_FILES, "auth-status")
        audit("stop")
    print(f"{KIND} session stopped")
    return 0


def attach_shell() -> int:
    if not is_active():
        raise fail(77, f"{KIND} session is not active; run: {NAME} start")
    if not (sys.stdin.isatty() and sys.stdout.isatty()):
        raise fail(64, f"{NAME} shell requires an interactive terminal")
    with dispatch_lock():
        return subprocess.run(["tmux", "-L", SOCKET, "attach-session", "-t", SESSION],
                              check=False, env={**os.environ, "TMUX": ""}).returncode


def working_directory() -> str:
    """The logical working directory, like bash's $PWD, when it is still valid."""
    logical = os.environ.get("PWD")
    if logical and os.path.isabs(logical):
        try:
            if os.path.samefile(logical, "."):
                return logical
        except OSError:
            pass
    return os.getcwd()


def copy_output(path: Path) -> None:
    try:
        data = path.read_bytes()
    except OSError:
        return
    sys.stdout.buffer.write(data)
    sys.stdout.flush()


def run_request(arguments: list[str], action: str) -> int:
    if arguments[:1] == ["--"]:
        arguments = arguments[1:]
    if not arguments:
        raise usage_error()
    if not is_active():
        raise fail(77, f"{KIND} session is not active; run once interactively: {NAME} start")
    command_name = arguments[0]
    verbatim = action == "exec" or (action == "run" and arguments[0] == "op")
    command = arguments if verbatim else ["op", *arguments]

    request = f"request-{int(time.time())}-{os.getpid()}-{random.randrange(32768)}"
    script = STATE_DIR / f"{request}.sh"
    output = STATE_DIR / f"{request}.output"
    status = STATE_DIR / f"{request}.status"
    status_tmp = STATE_DIR / f"{request}.status.tmp"
    q = shlex.quote
    try:
        script.write_text(
            "#!/bin/bash\nset +e\n"
            f"( cd -- {q(working_directory())} && {shlex.join(command)} ) > {q(str(output))} 2>&1\n"
            "rc=$?\n"
            f"printf '%s\\n' \"$rc\" > {q(str(status_tmp))}\n"
            f"mv {q(str(status_tmp))} {q(str(status))}\n"
            'exit "$rc"\n'
        )
        script.chmod(0o700)
        with dispatch_lock():
            target = get_target()
            tmux("send-keys", "-t", target, "-l", "--", f"bash {q(str(script))}")
            tmux("send-keys", "-t", target, "Enter")
            while not status.is_file():
                if not has_session():
                    copy_output(output)
                    raise fail(75, f"{KIND} session ended before the command completed")
                time.sleep(0.1)
            copy_output(output)
            text = read_line(status) or ""
            rc = int(text) if re.fullmatch(r"[0-9]+", text) else 70
            audit("run", f" command={command_name.rsplit('/', 1)[-1]} exit={rc}")
            return rc
    finally:
        for path in (script, output, status, status_tmp):
            path.unlink(missing_ok=True)


def start_command(action: str, arguments: list[str]) -> int:
    auth_mode = "cli" if action == "signin" else "auto"
    in_terminal = False
    duration, explicit = 3600, False
    rest = list(arguments)
    while rest:
        argument = rest.pop(0)
        if argument == "--terminal":
            in_terminal = True
        elif argument in ("--cli", "--app"):
            auth_mode = argument[2:]
        elif argument in ("-d", "--duration"):
            if not rest:
                raise usage_error()
            duration, explicit = parse_duration(rest.pop(0)), True
        elif argument.startswith("--duration="):
            duration, explicit = parse_duration(argument.removeprefix("--duration=")), True
        else:
            raise usage_error()
    if auth_mode == "auto":
        # The desktop app cannot approve over SSH or on a Linux text console,
        # and its authorization has a 12-hour hard limit.
        remote = bool(os.environ.get("SSH_CONNECTION") or os.environ.get("SSH_TTY"))
        console = sys.platform.startswith("linux") and not (
            os.environ.get("DISPLAY") or os.environ.get("WAYLAND_DISPLAY"))
        # A terminal opened with --terminal runs on this machine's desktop, so
        # only the app's time limit forces CLI sign-in there.
        cli = duration > APP_LIMIT_SECONDS or (not in_terminal and (remote or console))
        auth_mode = "cli" if cli else "app"
    require_command(KIND)
    account_settings()  # Report a broken config before any terminal or approval step.
    if action == "extend":
        if not explicit:
            raise fail(64, f"usage: {NAME} extend --duration DURATION")
        extended = extend_session(duration)
        if extended is not None:
            return 0
        print(f"No active {KIND} session; starting one for {duration}s.", file=sys.stderr)
    if in_terminal:
        return start_in_terminal(duration, explicit, auth_mode)
    return start_session(duration, explicit, auth_mode)


def main(argv: list[str]) -> int:
    require_command("tmux")
    ensure_state_dir()
    action = argv[0] if argv else "help"
    rest = argv[1:]
    no_arguments: dict[str, Callable[[], int]] = {
        "status": status_session, "shell": attach_shell, "stop": stop_session,
    }
    if action in ("start", "extend", "signin"):
        return start_command(action, rest)
    if action == "configure":
        if rest[:1] in (["-h"], ["--help"]):
            print(USAGE, end="")
            return 0
        return configure_command(rest)
    if action in no_arguments or action == "logs":
        if rest:
            raise usage_error()
        if action != "logs":
            return no_arguments[action]()
        log = STATE_DIR / "auth.log"
        if not log.is_file():
            raise fail(1, f"No authentication log yet; run: {NAME} start")
        sys.stdout.write(log.read_text(errors="replace"))
        return 0
    if action in ("run", "exec"):
        return run_request(rest, action)
    if action in ("help", "-h", "--help"):
        print(USAGE, end="")
        return 0
    return run_request(argv, action)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except Exit as stop:
        sys.exit(stop.status)
    except KeyboardInterrupt:
        sys.exit(130)
