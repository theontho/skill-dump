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

    def op(self, *arguments: str, stdout: int | None = None) -> tuple[int, str]:
        """Run op on this TTY, copying its stderr to the log. Never log stdout:
        op signin returns the session token there."""
        process = subprocess.Popen(["op", *arguments], stdout=stdout, stderr=subprocess.PIPE)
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
        """Add the configured account so op asks only for the Secret Key and password."""
        arguments = ["account", "add", "--address", self.address]
        if self.email:
            arguments += ["--email", self.email]
        if self.shorthand:
            arguments += ["--shorthand", self.shorthand]
        who = f"{self.address} ({self.email})" if self.email else self.address
        print(f"Adding {who} to the 1Password CLI; enter its Secret Key and account "
              "password when asked.", flush=True)
        self.status("adding 1Password account to the CLI")
        self.checked(*arguments)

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
        environment = {**os.environ, "AGENT_SESSION_STATE_HOME": str(self.state_dir.parent),
                       "AGENT_SESSION_TMUX_SOCKET": self.socket}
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

    def end(self, reason: str) -> None:
        self.status(reason)
        stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        with (self.state_dir.parent / "audit.log").open("a") as audit:
            audit.write(f"{stamp} kind={KIND} action=end reason={reason}\n")
        for name in ("ready", "expires", "target", "extendable"):
            (self.state_dir / name).unlink(missing_ok=True)
        self.tmux("kill-session", "-t", self.session)

    def run(self) -> None:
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
