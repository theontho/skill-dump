#!/usr/bin/env python3
"""Sign in to 1Password inside the op-session tmux pane, then hold the grant.

usage: session_worker.py op SESSION STATE_DIR DURATION_SECONDS TMUX_SOCKET

Runs as the pane's first process. It signs in on the pane's TTY, records the
lease, forks a keepalive that dispatches `op whoami` through the pane, and
finally becomes the interactive bash that op_session.py types commands into.
Sign-in stdout (the session token) and terminal input are never logged.
"""

from __future__ import annotations

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import threading
import time
from typing import IO, cast

KIND = "op"
ROOT = Path(__file__).resolve().parent
HELPER = ROOT / "op_session.py"
# Seconds to wait for a desktop-app approval when reading the Secret Key.
APP_TIMEOUT = float(os.environ.get("AGENT_SESSION_OP_APP_TIMEOUT") or 120)
SECRET_KEY = re.compile(r"A3-[A-Z0-9]{6}(?:-[A-Z0-9]{5,6}){3,6}")


def account_host(url: str) -> str:
    """Compare sign-in addresses without scheme, case or trailing slash."""
    host = url.strip().lower()
    for scheme in ("https://", "http://"):
        host = host.removeprefix(scheme)
    return host.rstrip("/")


Account = dict[str, str]


class Worker:
    def __init__(self, session: str, state_dir: Path, duration: int, socket: str) -> None:
        self.session = session
        self.state_dir = state_dir
        self.duration = duration
        self.socket = socket
        self.stage = "waiting for terminal"
        self.cli = os.environ.get("AGENT_SESSION_OP_AUTH", "app") == "cli"
        self.log = state_dir / "auth.log"
        # Non-secret account defaults from op-session's config (see op_session.py).
        self.address = os.environ.get("AGENT_SESSION_OP_ADDRESS", "")
        self.email = os.environ.get("AGENT_SESSION_OP_EMAIL", "")
        self.shorthand = os.environ.get("AGENT_SESSION_OP_SHORTHAND", "")
        # Session export from `op account add --signin`; never logged.
        self.enrolled = ""

    def tmux(self, *arguments: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(["tmux", "-L", self.socket, *arguments], text=True, check=False,
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)

    def record(self, line: str) -> None:
        with self.log.open("a") as log:
            log.write(line)

    def status(self, stage: str) -> None:
        self.stage = stage
        (self.state_dir / "auth-status").write_text(stage + "\n")
        stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        self.record(f"{stamp} {stage}\n")

    def error(self, message: str) -> None:
        print(message, file=sys.stderr, flush=True)
        self.record(message + "\n")

    def op(self, *arguments: str, stdout: int | None = None,
           env: dict[str, str] | None = None) -> tuple[int, str]:
        """Run op on this TTY, copying its stderr to the log. Never log stdout:
        op signin returns the session token there."""
        process = subprocess.Popen(["op", *arguments], stdout=stdout, stderr=subprocess.PIPE,
                                   env=env)
        assert process.stderr is not None
        copier = threading.Thread(target=self.tee, args=(process.stderr,), daemon=True)
        copier.start()
        output = process.stdout.read() if process.stdout is not None else b""
        status = process.wait()
        # A daemon op starts may inherit stderr and hold the pipe open: stop
        # waiting for it shortly after op itself exits.
        copier.join(0.5)
        return status, output.decode(errors="replace")

    def tee(self, stream: IO[bytes]) -> None:
        with self.log.open("ab") as log:
            while chunk := os.read(stream.fileno(), 4096):
                os.write(sys.stderr.fileno(), chunk)
                log.write(chunk)
                log.flush()

    def checked(self, *arguments: str, stdout: int | None = None) -> str:
        status, output = self.op(*arguments, stdout=stdout)
        if status != 0:
            raise SystemExit(status)
        return output

    def accounts(self) -> list[Account]:
        return parse_accounts(self.checked("account", "list", "--format", "json",
                                           stdout=subprocess.PIPE))

    def enroll(self) -> None:
        """Add the configured account so op asks only for the account password.

        The Secret Key comes from the account's own item in the 1Password app
        when the app is reachable, else op asks for it."""
        # --signin returns the session too, so the password is typed only once.
        arguments = ["account", "add", "--address", self.address]
        if self.email:
            arguments += ["--email", self.email]
        if self.shorthand:
            arguments += ["--shorthand", self.shorthand]
        arguments += ["--signin"]
        who = f"{self.address} ({self.email})" if self.email else self.address
        self.status("reading Secret Key from the 1Password app")
        secret_key = self.secret_key_from_app()
        self.status("adding 1Password account to the CLI")
        if secret_key:
            print(f"Adding {who} to the 1Password CLI with the Secret Key saved in your "
                  "1Password app; enter only your account password.", flush=True)
            status, self.enrolled = self.op(*arguments, stdout=subprocess.PIPE,
                                            env={**os.environ, "OP_SECRET_KEY": secret_key})
            if status != 0:
                raise SystemExit(status)
            return
        print(f"Adding {who} to the 1Password CLI; enter its Secret Key and account "
              "password when asked.", flush=True)
        self.enrolled = self.checked(*arguments, stdout=subprocess.PIPE)

    def app_op(self, *arguments: str) -> str | None:
        """Run op through the desktop app integration; stdout or None. Never log stdout."""
        environment = dict(os.environ)
        environment.pop("OP_BIOMETRIC_UNLOCK_ENABLED", None)
        try:
            result = subprocess.run(["op", *arguments], env=environment, check=False,
                                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                    stderr=subprocess.PIPE, text=True, timeout=APP_TIMEOUT)
        except (OSError, subprocess.TimeoutExpired):
            return None
        return result.stdout if result.returncode == 0 else None

    def secret_key_from_app(self) -> str | None:
        """The configured account's Secret Key from its "1Password Account" item.

        Skipped over SSH (an approval prompt would appear on the remote screen)
        and without a configured address. The key goes only into op's
        environment; it is never printed or logged."""
        if (not self.address or os.environ.get("SSH_CONNECTION") or os.environ.get("SSH_TTY")
                or os.environ.get("AGENT_SESSION_OP_NO_APP_KEY")):
            return None
        host = account_host(self.address)
        email = self.email.lower()
        listing = self.app_op("account", "list", "--format", "json")
        if listing is None:
            self.record("1Password app not reachable; asking for the Secret Key\n")
            return None
        print("Reading your Secret Key from the 1Password app (approve there if asked).",
              flush=True)
        account = self.address
        for entry in parse_app_accounts(listing):
            if (account_host(entry.get("url", "")) == host
                    and (not email or entry.get("email", "").lower() == email)):
                account = entry.get("user_uuid") or entry.get("account_uuid") or account
                break
        items = self.app_op("item", "list", "--account", account, "--categories", "Login",
                            "--format", "json")
        for item_id in account_item_ids(items or "[]", host, email):
            item = self.app_op("item", "get", item_id, "--account", account, "--format", "json")
            key = secret_key_field(item or "")
            if key:
                self.record("read Secret Key from the 1Password app\n")
                return key
        self.record("no Secret Key item found in the 1Password app; asking for it\n")
        return None

    def ensure_cli_account(self) -> None:
        self.status("listing 1Password CLI accounts")
        known = self.accounts()
        if self.address:
            if not any(account_host(a.get("url", "")) == account_host(self.address)
                       for a in known):
                self.enroll()
            return
        if known:
            return
        print("Add your 1Password account to the CLI "
              "(sign-in address, email, Secret Key, password).\n"
              "Skip the address and email next time with: "
              "op-session configure --address ADDRESS --email EMAIL\n"
              "(or op-session configure --from-app on a Mac with the desktop app)", flush=True)
        self.status("adding 1Password account to the CLI")
        self.checked("account", "add")

    def choose_account(self, accounts: list[Account]) -> None:
        if os.environ.get("OP_ACCOUNT"):
            return  # The caller already selected an account.
        urls = [a["url"] for a in accounts if a.get("url")]
        if self.address:
            matches = [a["url"] for a in accounts if a.get("url")
                       and account_host(a["url"]) == account_host(self.address)
                       and (not self.email or not a.get("email")
                            or a["email"].lower() == self.email.lower())]
            if matches:
                os.environ["OP_ACCOUNT"] = matches[0]
                return
        if len(urls) == 1:
            os.environ["OP_ACCOUNT"] = urls[0]
            return
        if not urls:
            self.error("No 1Password accounts are available; add an account in the desktop app.")
            raise SystemExit(77)
        print("Choose the 1Password account for this session:", file=sys.stderr)
        while True:
            for number, url in enumerate(urls, 1):
                print(f"{number}) {url}", file=sys.stderr)
            try:
                answer = input("#? ").strip()
            except EOFError:
                raise SystemExit(77) from None
            if answer.isdigit() and 1 <= int(answer) <= len(urls):
                os.environ["OP_ACCOUNT"] = urls[int(answer) - 1]
                return
            print("Enter a number from the account list.", file=sys.stderr)

    def sign_in(self) -> None:
        if self.enrolled:
            # Adding the account already signed in to it.
            output, self.enrolled = self.enrolled, ""
        else:
            output = self.checked("signin", "--account", os.environ["OP_ACCOUNT"],
                                  stdout=subprocess.PIPE)
        if not output:
            if self.cli:
                self.error("1Password returned no session token for CLI sign-in.")
                raise SystemExit(65)
            return
        # op appends instructional comments after the account-specific export.
        assignment = output.split("\n", 1)[0]
        name, _, value = assignment.removeprefix("export ").partition("=")
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        if not (assignment.startswith("export OP_SESSION_")
                and re.fullmatch(r"OP_SESSION_[A-Za-z0-9_]+", name)
                and re.fullmatch(r"[A-Za-z0-9._~+/=-]+", value)):
            self.error("Unexpected 1Password session assignment; authentication was not established.")
            raise SystemExit(65)
        os.environ[name] = value

    def authenticate(self) -> None:
        self.status(self.stage)
        while not self.tmux("list-clients", "-t", self.session, "-F", "#{client_pid}").stdout.strip():
            time.sleep(0.1)
        print(f"Authenticate once to open a 1Password CLI session for {self.duration}s.")
        if self.cli:
            print("Signing in with your 1Password account password in this terminal.")
            os.environ["OP_BIOMETRIC_UNLOCK_ENABLED"] = "false"
        else:
            print("Approve in the 1Password desktop app (or Ctrl-C and rerun with --cli).")
        sys.stdout.flush()
        # The first op call may start a background `op daemon` that inherits its
        # stderr; start it here so it never holds the log pipe open.
        subprocess.run(["op", "account", "list"], check=False, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL)
        if self.cli:
            # Use the CLI's own password sign-in; works without the desktop app (SSH).
            self.ensure_cli_account()
        self.status("listing 1Password accounts")
        accounts = self.accounts()
        self.status("1Password sign-in")
        self.choose_account(accounts)
        self.sign_in()
        self.status("validating 1Password authentication")
        self.checked("whoami", stdout=subprocess.DEVNULL)

    def write(self, name: str, text: str) -> None:
        temporary = self.state_dir / f"{name}.tmp"
        temporary.write_text(text + "\n")
        temporary.replace(self.state_dir / name)

    def read_expiry(self) -> int | None:
        try:
            text = (self.state_dir / "expires").read_text().strip()
        except OSError:
            return None
        return int(text) if re.fullmatch(r"[0-9]+", text) else None

    def keepalive(self) -> str:
        """Refresh op's idle timeout through the pane until expiry or failure."""
        interval = float(os.environ.get("AGENT_SESSION_KEEPALIVE_SECONDS") or 45)
        server_interval = float(os.environ.get("AGENT_SESSION_SERVER_KEEPALIVE_SECONDS") or 600)
        environment = {**os.environ, "AGENT_SESSION_STATE_HOME": str(self.state_dir.parent),
                       "AGENT_SESSION_TMUX_SOCKET": self.socket}
        last_server_refresh = time.monotonic()
        server_failures = 0
        while True:
            # op_session.py extend may move the expiry later.
            expiry = self.read_expiry()
            if expiry is None or expiry - time.time() <= 0:
                return "expired"
            time.sleep(min(interval, expiry - time.time()))
            expiry = self.read_expiry()
            if expiry is None or time.time() >= expiry:
                return "expired"
            if (self.state_dir / "send.lock").is_dir():
                continue
            # Dispatch through the pane: background jobs lose their stdin TTY.
            status = subprocess.run(
                [sys.executable, str(HELPER), "whoami"], env=environment, check=False,
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            ).returncode
            if status == 75:
                continue
            if status != 0:
                return (f"1Password keepalive failed (exit {status}); "
                        "app lock, exit or restart can revoke authorization")
            if self.cli and server_interval > 0 and time.monotonic() - last_server_refresh >= server_interval:
                if (self.state_dir / "send.lock").is_dir():
                    continue
                server_status = subprocess.run(
                    [sys.executable, str(HELPER), "account", "get", "--cache=false"],
                    env=environment, check=False,
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                ).returncode
                if server_status == 75:
                    continue
                if server_status == 0:
                    last_server_refresh = time.monotonic()
                    server_failures = 0
                else:
                    server_failures += 1
                    if server_failures >= 3:
                        return (f"1Password server keepalive failed (exit {server_status}); "
                                "session expired or server unreachable")

    def end(self, reason: str) -> None:
        self.status(reason)
        stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        with (self.state_dir.parent / "audit.log").open("a") as audit:
            audit.write(f"{stamp} kind={KIND} action=end reason={reason}\n")
        for name in ("ready", "expires", "target", "extendable"):
            (self.state_dir / name).unlink(missing_ok=True)
        self.tmux("kill-session", "-t", self.session)

    def run(self) -> None:
        if sys.platform == "win32":
            raise RuntimeError("session_worker.py requires Unix")
        os.umask(0o077)
        self.log.write_bytes(b"")
        self.log.chmod(0o600)
        try:
            self.authenticate()
        except KeyboardInterrupt:
            self.status(f"{self.stage} failed (exit 130)")
            raise SystemExit(130) from None
        except SystemExit as stop:
            if stop.code not in (None, 0):
                self.status(f"{self.stage} failed (exit {stop.code})")
            raise

        self.write("target", os.environ.get("TMUX_PANE", ""))
        self.write("expires", str(int(time.time()) + self.duration))
        self.write("ready", str(os.getpid()))
        (self.state_dir / "extendable").touch()
        self.status("authenticated")

        if os.fork() == 0:
            devnull = os.open(os.devnull, os.O_RDWR)
            for descriptor in (0, 1, 2):
                os.dup2(devnull, descriptor)
            try:
                self.end(self.keepalive())
            finally:
                os._exit(0)

        self.tmux("detach-client", "-s", self.session)
        sys.stdout.write(f"\033]0;{KIND}-session\007")
        sys.stdout.flush()
        os.environ["PS1"] = f"[{KIND}-session] \\w \\$ "
        os.environ["HISTFILE"] = "/dev/null"
        os.execvp("bash", ["bash", "--noprofile", "--norc", "-i"])


def parse_accounts(text: str) -> list[Account]:
    """Account entries from `op account list --format json` (url, email, shorthand)."""
    try:
        data: object = json.loads(text or "[]")
    except json.JSONDecodeError:
        return []
    if not isinstance(data, list):
        return []
    accounts: list[Account] = []
    for entry in cast(list[object], data):
        if isinstance(entry, dict):
            fields = cast(dict[str, object], entry)
            account = {key: value for key in ("url", "email", "shorthand")
                       if isinstance(value := fields.get(key), str) and value}
            if account.get("url"):
                accounts.append(account)
    return accounts


def json_list(text: str) -> list[dict[str, object]]:
    try:
        data: object = json.loads(text or "[]")
    except json.JSONDecodeError:
        return []
    if not isinstance(data, list):
        return []
    return [cast(dict[str, object], entry) for entry in cast(list[object], data)
            if isinstance(entry, dict)]


def parse_app_accounts(text: str) -> list[Account]:
    """url, email and ids from the app's `op account list --format json`."""
    return [{key: value for key in ("url", "email", "user_uuid", "account_uuid")
             if isinstance(value := entry.get(key), str) and value}
            for entry in json_list(text)]


def account_item_ids(text: str, host: str, email: str) -> list[str]:
    """Login items for this sign-in address and email, "1Password Account" titles first."""
    found: list[tuple[bool, str]] = []
    for entry in json_list(text):
        item_id, title = entry.get("id"), entry.get("title")
        urls = entry.get("urls")
        if not isinstance(item_id, str) or not isinstance(urls, list):
            continue
        hrefs = [href for url in cast(list[object], urls) if isinstance(url, dict)
                 and isinstance(href := cast(dict[str, object], url).get("href"), str)]
        if not any(account_host(href) == host for href in hrefs):
            continue
        username = entry.get("additional_information")
        if email and isinstance(username, str) and username and username.lower() != email:
            continue
        titled = isinstance(title, str) and title.startswith("1Password Account")
        found.append((not titled, item_id))
    return [item_id for _, item_id in sorted(found)][:5]


def secret_key_field(text: str) -> str | None:
    """The Secret Key field of a "1Password Account" item, if it looks valid."""
    try:
        data: object = json.loads(text) if text else {}
    except json.JSONDecodeError:
        return None
    if not isinstance(data, dict):
        return None
    fields = cast(dict[str, object], data).get("fields")
    if not isinstance(fields, list):
        return None
    for field in cast(list[object], fields):
        if not isinstance(field, dict):
            continue
        entry = cast(dict[str, object], field)
        label = entry.get("label")
        if entry.get("id") != "account-key" and not (
                isinstance(label, str) and label.lower() == "secret key"):
            continue
        value = entry.get("value")
        if isinstance(value, str) and SECRET_KEY.fullmatch(value.strip()):
            return value.strip()
    return None


def main(argv: list[str]) -> int:
    if len(argv) != 5 or argv[0] != KIND:
        print("usage: session_worker.py op SESSION STATE_DIR DURATION_SECONDS TMUX_SOCKET",
              file=sys.stderr)
        return 64
    _, session, state_dir, duration, socket = argv
    if not re.fullmatch(r"[0-9]+", duration):
        print("duration must be an integer", file=sys.stderr)
        return 64
    Worker(session, Path(state_dir), int(duration), socket).run()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
