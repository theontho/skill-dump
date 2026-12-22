"""Exercise the real credential worker in isolated PTYs with a fake op binary."""

import errno
import json
import os
from pathlib import Path
import pty
import select
import shlex
import signal
import subprocess
import sys
import tempfile
import time
from typing import Callable, TypedDict, cast
import unittest


ROOT = Path(__file__).resolve().parent


class Call(TypedDict):
    """One invocation recorded by the fake op."""

    args: list[str]
    tty: str | None
    app: str
    secret_key: bool


class WorkerTests(unittest.TestCase):
    def setUp(self) -> None:
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.temporary = Path(self.directory.name)
        self.socket = f"agent-worker-test-{os.getpid()}-{time.monotonic_ns()}"
        self.addCleanup(self.stop_server)
        self.bin = self.temporary / "bin"
        self.bin.mkdir()
        self.log = self.temporary / "op-calls.jsonl"
        self.fake_op = self.bin / "op"
        self.fake_op.write_text("""#!/usr/bin/env python3
import getpass,json,os,sys,time
from pathlib import Path
tty = os.ttyname(0) if os.isatty(0) else None
args = sys.argv[1:]
root = Path(os.environ["TEST_ROOT"])
with (root/"op-calls.jsonl").open("a") as f:
    f.write(json.dumps({"args":args,"tty":tty,
                        "app":os.environ.get("OP_BIOMETRIC_UNLOCK_ENABLED","true"),
                        "secret_key":"OP_SECRET_KEY" in os.environ})+"\\n")
cli_only = os.environ.get("OP_BIOMETRIC_UNLOCK_ENABLED") == "false"
if os.environ.get("TEST_SPAWN_DAEMON") and not (root/"daemon.pid").exists():
    # Like op, the first call starts a detached daemon that inherits stderr.
    import subprocess
    daemon = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"],
                              stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                              start_new_session=True)
    (root/"daemon.pid").write_text(str(daemon.pid))
def option(name):
    return args[args.index(name) + 1] if name in args else None
if args[:2] == ["account","list"] and cli_only and not (root/"cli-account").exists():
    print(os.environ.get("TEST_CLI_ACCOUNTS", "[]"))
elif args[:2] == ["account","add"]:
    if os.environ.get("TEST_ADD_FAILURE"):
        print("account enrollment failed", file=sys.stderr)
        sys.exit(23)
    address, email = option("--address"), option("--email")
    if os.environ.get("TEST_INTERACTIVE_CLI"):
        if address is None:
            address = input("Sign-in address: ")
        if email is None:
            email = input("Email address: ")
        if os.environ.get("OP_SECRET_KEY"):
            if os.environ["OP_SECRET_KEY"] != os.environ.get("TEST_APP_SECRET_KEY"):
                sys.exit(25)
        elif getpass.getpass("Secret Key: ") != "fake-test-key":
            sys.exit(24)
    (root/"cli-account").write_text(json.dumps(
        [{"url": address or "example.1password.test", "email": email or "test@example.invalid"}]))
    if "--signin" in args:
        if os.environ.get("TEST_INTERACTIVE_CLI") and getpass.getpass("Account password: ") != "fake-test-password":
            sys.exit(24)
        print('export OP_SESSION_test="fake-test-session"')
        (root/"authorized-tty").write_text(tty or "")
elif args[:2] == ["account","list"] and cli_only:
    print((root/"cli-account").read_text() or "[]")
elif args[:2] == ["account","list"]:
    if os.environ.get("TEST_APP_MARKER") and not Path(os.environ["TEST_APP_MARKER"]).exists():
        print("cannot connect to 1Password app", file=sys.stderr)
        sys.exit(1)
    print(os.environ.get("TEST_APP_ACCOUNTS",
                         '[{"url":"example.1password.test","email":"test@example.invalid"}]'))
elif args[:2] == ["item","list"] and not cli_only and "TEST_APP_ITEMS" in os.environ:
    print(os.environ["TEST_APP_ITEMS"])
elif args[:2] == ["item","get"] and not cli_only and "TEST_APP_ITEMS" in os.environ:
    key = os.environ.get("TEST_APP_SECRET_KEY", "")
    print(json.dumps({"id": args[2], "fields": [
        {"id": "username", "label": "email", "value": "test@example.invalid"},
        {"id": "account-key", "label": "secret key", "type": "CONCEALED",
         "value": key if args[2] == "account-item" else ""}]}))
elif args[:1] == ["signin"]:
    time.sleep(float(os.environ.get("TEST_SIGNIN_DELAY","0")))
    if os.environ.get("TEST_SIGNIN_FAILURE"):
        print("[ERROR] fake sign-in denied", file=sys.stderr)
        sys.exit(7)
    if cli_only:
        if os.environ.get("TEST_INTERACTIVE_CLI") and getpass.getpass("Account password: ") != "fake-test-password":
            sys.exit(24)
        if os.environ.get("TEST_INVALID_SESSION"):
            print('export OP_SESSION_test="$(exit 0)"')
        elif not os.environ.get("TEST_EMPTY_SESSION"):
            print("fake-test-session" if "--raw" in args else
                  'export OP_SESSION_test="fake-test-session"\\n'
                  "# This command is meant to be used with your shell's eval function.\\n"
                  "# Use the --raw flag to only output the session token.")
    (root/"authorized-tty").write_text(tty or "")
elif args[:1] == ["whoami"]:
    if cli_only and os.environ.get("OP_SESSION_test") != "fake-test-session":
        sys.exit(77)
    if not tty or tty != (root/"authorized-tty").read_text() or (root/"revoked").exists():
        sys.exit(77)
elif args[:2] == ["vault","list"]:
    if cli_only and os.environ.get("OP_SESSION_test") != "fake-test-session":
        sys.exit(77)
    if not tty or tty != (root/"authorized-tty").read_text():
        sys.exit(77)
    print(json.dumps({"tty":tty,"vaults":[]}))
else:
    sys.exit(64)
""")
        self.fake_op.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}",
                        TERM="xterm-256color", TEST_ROOT=str(self.temporary),
                        AGENT_SESSION_STATE_HOME=str(self.temporary / "state"),
                        AGENT_SESSION_TMUX_SOCKET=self.socket,
                        AGENT_SESSION_KEEPALIVE_SECONDS="0.2")
        self.env["AGENT_SESSION_OP_CONFIG"] = str(self.temporary / "op-session.conf")
        for name in ("SSH_CONNECTION", "SSH_TTY", "OP_ACCOUNT", "OP_SESSION_ACCOUNT",
                     "OP_BIOMETRIC_UNLOCK_ENABLED", "DISPLAY", "XDG_CONFIG_HOME",
                     "AGENT_SESSION_OP_ADDRESS", "AGENT_SESSION_OP_EMAIL",
                     "AGENT_SESSION_OP_SHORTHAND", "AGENT_SESSION_OP_ACCOUNT"):
            self.env.pop(name, None)
        self.env["WAYLAND_DISPLAY"] = "wayland-test"
        self.worker = Path(os.environ.get("TEST_SESSION_WORKER", ROOT / "session_worker.py"))
        self.helper = Path(os.environ.get("TEST_SESSION_HELPER", ROOT / "op_session.py"))
        self.env["AGENT_SESSION_WORKER"] = str(self.worker)
        self.started_pid = None
        self.terminal = None
        self.addCleanup(self.close_terminal)

    def stop_server(self) -> None:
        subprocess.run(["tmux", "-L", self.socket, "kill-server"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def close_terminal(self) -> None:
        if self.started_pid is not None:
            try:
                pid, _ = os.waitpid(self.started_pid, os.WNOHANG)
                if not pid:
                    os.kill(self.started_pid, signal.SIGTERM)
                    os.waitpid(self.started_pid, 0)
            except ProcessLookupError:
                pass
            self.started_pid = None
        if self.terminal is not None:
            os.close(self.terminal)
            self.terminal = None

    def begin_start(self, *arguments: str, action: str = "start") -> None:
        pid, terminal = pty.fork()
        if pid == 0:
            os.execve(str(self.helper), [str(self.helper), action, *arguments], self.env)
        self.started_pid = pid
        self.terminal = terminal

    def finish_start(self, expected_status: int = 0) -> str:
        terminal, pid = self.terminal, self.started_pid
        assert terminal is not None and pid is not None, "begin_start() first"
        output = bytearray()
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            if not select.select([terminal], [], [], 0.1)[0]:
                continue
            try:
                data = os.read(terminal, 65536)
            except OSError as error:
                if error.errno != errno.EIO:
                    raise
                break
            if not data:
                break
            output.extend(data)
        else:
            self.fail("Interactive worker startup timed out")
        _, status = os.waitpid(pid, 0)
        self.started_pid = None
        self.assertEqual(os.waitstatus_to_exitcode(status), expected_status,
                         output.decode(errors="replace"))
        return output.decode(errors="replace")

    def answer_prompt(self, prompt: str, answer: str) -> None:
        terminal = self.terminal
        assert terminal is not None, "begin_start() first"
        output = bytearray()
        deadline = time.monotonic() + 8
        while prompt.encode() not in output:
            if time.monotonic() >= deadline:
                self.fail(f"Prompt {prompt!r} did not appear: {output!r}")
            if select.select([terminal], [], [], 0.1)[0]:
                output.extend(os.read(terminal, 65536))
        os.write(terminal, answer.encode() + b"\n")

    def calls(self) -> list[Call]:
        if not self.log.exists():
            return []
        return [cast(Call, json.loads(line)) for line in self.log.read_text().splitlines()]

    def wait_for(self, predicate: Callable[[], object], message: str) -> None:
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            if predicate():
                return
            time.sleep(0.05)
        self.fail(message)

    def run_helper(self, *arguments: str) -> "subprocess.CompletedProcess[str]":
        return subprocess.run([str(self.helper), *arguments], env=self.env,
                              text=True, capture_output=True, timeout=15)

    def test_keepalive_reuses_authorized_tty_and_grant_across_fresh_shells(self) -> None:
        self.begin_start()
        self.finish_start()
        expiry = self.temporary / "state/op/expires"
        original_expiry = expiry.read_text()
        self.wait_for(lambda: sum(c["args"] == ["whoami"] for c in self.calls()) >= 2,
                      "Keepalive did not execute")
        for _ in range(2):
            result = self.run_helper("vault", "list")
            self.assertEqual(result.returncode, 0, result.stderr + result.stdout)
        result = self.run_helper("status")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(expiry.read_text(), original_expiry)
        # The helper first probes desktop-app reachability from its own terminal.
        calls = self.calls()[1:]
        self.assertEqual(self.calls()[0]["args"][:2], ["account", "list"])
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in calls), 1)
        self.assertEqual(len({c["tty"] for c in calls}), 1, calls)
        self.assertIsNotNone(calls[0]["tty"])

    def test_status_does_not_cancel_pending_authorization(self) -> None:
        self.env["TEST_SIGNIN_DELAY"] = "1"
        self.begin_start()
        self.wait_for(lambda: any(c["args"][:1] == ["signin"] for c in self.calls()),
                      "Sign-in did not start")
        status = self.run_helper("status")
        self.assertEqual(status.returncode, 2, status.stdout + status.stderr)
        self.assertIn("in progress", status.stdout)
        self.finish_start()
        self.assertEqual(self.run_helper("vault", "list").returncode, 0)

    def test_revocation_is_reported_without_starting_another_signin(self) -> None:
        self.begin_start()
        self.finish_start()
        (self.temporary / "revoked").touch()
        self.wait_for(lambda: self.run_helper("status").returncode == 1,
                      "Revoked grant was not stopped")
        result = self.run_helper("status")
        self.assertIn("keepalive", result.stdout)
        self.assertNotIn("authenticated\n", result.stdout)
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in self.calls()), 1)

    def test_expiry_stops_the_worker(self) -> None:
        short_worker = self.temporary / "short-worker"
        short_worker.write_text("#!/bin/bash\nexec " + shlex.quote(str(self.worker)) +
                                ' "$1" "$2" "$3" 2 "$5"\n')
        short_worker.chmod(0o755)
        self.env["AGENT_SESSION_WORKER"] = str(short_worker)
        self.begin_start()
        self.finish_start()
        self.wait_for(lambda: self.run_helper("status").returncode == 1,
                      "Expired grant remained usable")
        self.assertNotEqual(self.run_helper("vault", "list").returncode, 0)

    def test_symlink_install_and_legacy_exec_preserve_arguments_cwd_and_status(self) -> None:
        installed = self.bin / "op-session"
        installed.symlink_to(self.helper)
        self.helper = installed
        self.begin_start()
        self.finish_start()
        result = self.run_helper(
            "exec", "bash", "-c", 'printf "%s\\n" "$PWD" "$1"; exit 7',
            "test", "$(not a shell command)",
        )
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        self.assertEqual(result.stdout.splitlines(), [
            str(Path.cwd().resolve()), "$(not a shell command)",
        ])
        self.assertEqual(self.run_helper("run", "--", "vault", "list").returncode, 0)
        self.assertEqual(self.run_helper("run", "--", "op", "vault", "list").returncode, 0)

    def test_extend_and_start_duration_lengthen_but_never_shorten(self) -> None:
        self.begin_start()
        self.finish_start()
        expiry = self.temporary / "state/op/expires"
        original = int(expiry.read_text())
        result = self.run_helper("extend", "-d", "1d")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        extended = int(expiry.read_text())
        self.assertGreaterEqual(extended - original, 86400 - 3600 - 5)
        self.assertEqual(self.run_helper("start", "--duration", "30m").returncode, 0)
        self.assertEqual(int(expiry.read_text()), extended)
        self.assertEqual(self.run_helper("start").returncode, 0)
        self.assertEqual(int(expiry.read_text()), extended)
        self.assertEqual(self.run_helper("start", "-d", "2d").returncode, 0)
        self.assertGreater(int(expiry.read_text()), extended)
        self.wait_for(lambda: sum(c["args"] == ["whoami"] for c in self.calls()) >= 2,
                      "Keepalive stopped after extension")
        self.assertEqual(self.run_helper("status").returncode, 0)
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in self.calls()), 1)
        for bad in ("0", "1.5h", "forever"):
            self.assertEqual(self.run_helper("extend", "-d", bad).returncode, 64)

    def test_extend_without_session_falls_back_to_start(self) -> None:
        result = self.run_helper("extend", "-d", "12h")
        self.assertEqual(result.returncode, 64, result.stdout + result.stderr)
        self.assertIn("starting one", result.stderr)
        self.assertIn("start --terminal --duration 43200s", result.stderr)

    def test_start_launches_unreachable_desktop_app(self) -> None:
        marker = self.temporary / "app-running"
        self.env["TEST_APP_MARKER"] = str(marker)
        self.env["AGENT_SESSION_OP_APP"] = f"touch {marker}"
        self.begin_start("-d", "90m")
        self.finish_start()
        self.assertTrue(marker.exists())
        self.assertEqual(self.run_helper("vault", "list").returncode, 0)

    def test_ssh_start_uses_cli_password_signin_and_adds_account_once(self) -> None:
        self.env["SSH_CONNECTION"] = "192.0.2.1 50000 192.0.2.2 22"
        self.env["TEST_APP_MARKER"] = str(self.temporary / "never")
        self.begin_start()
        self.finish_start()
        self.assertEqual(self.run_helper("vault", "list").returncode, 0)
        worker_calls = [c for c in self.calls() if c["app"] == "false"]
        self.assertEqual(sum(c["args"][:2] == ["account", "add"] for c in worker_calls), 1)
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in worker_calls), 1)
        self.assertIn(["vault", "list"], [c["args"] for c in worker_calls])
        self.assertFalse((self.temporary / "never").exists())

    def test_start_longer_than_app_limit_uses_cli_password_signin(self) -> None:
        self.env["TEST_APP_MARKER"] = str(self.temporary / "never")
        self.begin_start("-d", "24h")
        self.assertIn("account password", self.finish_start())
        worker_calls = [c for c in self.calls() if c["app"] == "false"]
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in worker_calls), 1)
        self.assertFalse((self.temporary / "never").exists())

    @unittest.skipUnless(sys.platform.startswith("linux"), "Linux text console")
    def test_linux_text_console_start_uses_cli_password_signin(self) -> None:
        self.env.pop("WAYLAND_DISPLAY")
        self.env["TEST_APP_MARKER"] = str(self.temporary / "never")
        self.begin_start("-d", "2h")
        self.finish_start()
        self.assertEqual(self.run_helper("vault", "list").returncode, 0)
        worker_calls = [c for c in self.calls() if c["app"] == "false"]
        self.assertEqual(sum(c["args"][:1] == ["signin"] for c in worker_calls), 1)
        self.assertFalse((self.temporary / "never").exists())

    def test_cli_start_does_not_wait_for_a_daemon_spawned_by_op(self) -> None:
        self.env["SSH_CONNECTION"] = "192.0.2.1 50000 192.0.2.2 22"
        self.env["TEST_SPAWN_DAEMON"] = "1"
        self.addCleanup(self.stop_fake_daemon)
        self.begin_start()
        self.finish_start()
        self.assertEqual(self.run_helper("vault", "list").returncode, 0)

    def stop_fake_daemon(self) -> None:
        pid_file = self.temporary / "daemon.pid"
        if pid_file.exists():
            try:
                os.kill(int(pid_file.read_text()), signal.SIGTERM)
            except ProcessLookupError:
                pass

    def test_signin_enrolls_interactively_then_reuses_cli_token_without_desktop(self) -> None:
        self.env.pop("SSH_CONNECTION", None)
        self.env.pop("SSH_TTY", None)
        self.env["TEST_INTERACTIVE_CLI"] = "1"
        self.env["TEST_APP_MARKER"] = str(self.temporary / "never")
        self.begin_start(action="signin")
        self.answer_prompt("Sign-in address: ", "example.1password.test")
        self.answer_prompt("Email address: ", "test@example.invalid")
        self.answer_prompt("Secret Key: ", "fake-test-key")
        pending = self.run_helper("status")
        self.assertEqual(pending.returncode, 2, pending.stdout + pending.stderr)
        self.answer_prompt("Account password: ", "fake-test-password")
        output = self.finish_start()
        self.assertNotIn("fake-test-password", output)
        self.assertNotIn("fake-test-session", output)
        log = self.run_helper("logs")
        self.assertEqual(log.returncode, 0, log.stderr)
        for secret in ("fake-test-password", "fake-test-session", "fake-test-key"):
            self.assertNotIn(secret, log.stdout)
        self.assertEqual((self.temporary / "state/op/auth.log").stat().st_mode & 0o777, 0o600)
        for arguments in (("whoami",), ("exec", "op", "whoami"),
                          ("run", "--", "op", "vault", "list")):
            result = self.run_helper(*arguments)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.wait_for(lambda: sum(c["args"] == ["whoami"] for c in self.calls()) >= 4,
                      "CLI keepalive did not reuse the exported token")
        self.assertTrue(all(c["app"] == "false" for c in self.calls()))
        self.assertEqual(len({c["tty"] for c in self.calls()}), 1)
        self.assertEqual(self.run_helper("stop").returncode, 0)
        self.begin_start("--cli", "-d", "12h")
        self.answer_prompt("Account password: ", "fake-test-password")
        self.finish_start()
        self.assertEqual(sum(c["args"][:2] == ["account", "add"] for c in self.calls()), 1)
        self.assertFalse((self.temporary / "never").exists())

    def test_cli_enrollment_failure_is_reported_without_attempting_signin(self) -> None:
        self.env["TEST_ADD_FAILURE"] = "1"
        self.begin_start("--cli")
        self.finish_start(expected_status=77)
        status = self.run_helper("status")
        self.assertEqual(status.returncode, 1, status.stdout + status.stderr)
        self.assertIn("adding 1Password account to the CLI failed (exit 23)", status.stdout)
        self.assertFalse(any(c["args"][:1] == ["signin"] for c in self.calls()))

    def test_signin_stderr_survives_closed_pane_and_is_shown_by_start_and_logs(self) -> None:
        self.env["TEST_SIGNIN_FAILURE"] = "1"
        self.begin_start("--cli")
        output = self.finish_start(expected_status=77)
        self.assertIn("[ERROR] fake sign-in denied", output)
        self.assertIn("Authentication log:", output)
        log = self.run_helper("logs")
        self.assertEqual(log.returncode, 0, log.stderr)
        self.assertIn("[ERROR] fake sign-in denied", log.stdout)
        self.assertIn("1Password sign-in failed (exit 7)", log.stdout)
        self.assertNotIn("fake-test-session", log.stdout)

    def test_cli_account_override_is_forwarded_to_worker(self) -> None:
        self.env["OP_SESSION_ACCOUNT"] = "selected.1password.test"
        self.begin_start("--cli")
        self.finish_start()
        self.assertIn(["signin", "--account", "selected.1password.test"],
                      [c["args"] for c in self.calls()])
        self.assertEqual(self.run_helper("whoami").returncode, 0)

    def test_cli_signin_requires_a_session_assignment(self) -> None:
        self.env["TEST_EMPTY_SESSION"] = "1"
        self.begin_start("--cli")
        output = self.finish_start(expected_status=77)
        self.assertIn("1Password returned no session token", output)
        self.assertFalse(any(c["args"] == ["whoami"] for c in self.calls()))

    def test_invalid_export_is_rejected_without_logging_its_value(self) -> None:
        self.env["TEST_INVALID_SESSION"] = "1"
        self.begin_start("--cli")
        output = self.finish_start(expected_status=77)
        self.assertIn("Unexpected 1Password session assignment", output)
        self.assertNotIn("$(exit 0)", output)
        self.assertNotIn("$(exit 0)", self.run_helper("logs").stdout)
        self.assertFalse(any(c["args"] == ["whoami"] for c in self.calls()))

    def test_terminal_launch_preserves_explicit_cli_mode_in_either_flag_order(self) -> None:
        launcher = self.bin / "fake-terminal"
        launcher.write_text(
            "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$TEST_ROOT/terminal-args\"\n"
        )
        launcher.chmod(0o755)
        self.env["AGENT_SESSION_TERMINAL"] = str(launcher)
        self.env["AGENT_SESSION_TERMINAL_WAIT"] = "0"
        for arguments in (("--cli", "--terminal"), ("--terminal", "--cli")):
            with self.subTest(arguments=arguments):
                result = self.run_helper("start", *arguments)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                recorded = self.temporary / "terminal-args"
                self.wait_for(recorded.exists, "Terminal launcher did not run")
                self.assertIn("--cli", recorded.read_text())
                recorded.unlink()
        self.assertEqual(self.calls(), [])

    def test_terminal_launch_uses_cli_beyond_app_limit_and_app_within_it(self) -> None:
        launcher = self.bin / "fake-terminal"
        launcher.write_text(
            "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$TEST_ROOT/terminal-args\"\n"
        )
        launcher.chmod(0o755)
        self.env["AGENT_SESSION_TERMINAL"] = str(launcher)
        self.env["AGENT_SESSION_TERMINAL_WAIT"] = "0"
        for duration, mode in (("24h", "--cli"), ("2h", "--app")):
            with self.subTest(duration=duration):
                result = self.run_helper("start", "--terminal", "-d", duration)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                recorded = self.temporary / "terminal-args"
                self.wait_for(recorded.exists, "Terminal launcher did not run")
                self.assertIn(mode, recorded.read_text())
                recorded.unlink()

    def test_noninteractive_start_explains_terminal_flow(self) -> None:
        result = self.run_helper("start")
        self.assertEqual(result.returncode, 64, result.stdout + result.stderr)
        self.assertIn("start --terminal", result.stderr)
        self.assertFalse(any(c["args"][:1] == ["signin"] for c in self.calls()))

    def write_config(self, *lines: str) -> Path:
        path = Path(self.env["AGENT_SESSION_OP_CONFIG"])
        path.write_text("\n".join(lines) + "\n")
        return path

    def test_configured_account_asks_only_for_secret_key_and_password(self) -> None:
        self.write_config("# defaults", "address=example.1password.test",
                          "email='test@example.invalid'")
        self.env["TEST_INTERACTIVE_CLI"] = "1"
        self.env["TEST_APP_MARKER"] = str(self.temporary / "never")
        self.begin_start(action="signin")
        self.answer_prompt("Secret Key: ", "fake-test-key")
        self.answer_prompt("Account password: ", "fake-test-password")
        output = self.finish_start()
        self.assertNotIn("Sign-in address", output)
        self.assertNotIn("Email address", output)
        self.assertIn(["account", "add", "--address", "example.1password.test",
                       "--email", "test@example.invalid", "--signin"],
                      [c["args"] for c in self.calls()])
        # Adding the account signed in to it: the password was asked once.
        self.assertFalse(any(c["args"][:1] == ["signin"] for c in self.calls()))
        self.assertEqual(self.run_helper("whoami").returncode, 0)
        # Once added, later sign-ins ask only for the password.
        self.assertEqual(self.run_helper("stop").returncode, 0)
        self.begin_start(action="signin")
        self.answer_prompt("Account password: ", "fake-test-password")
        self.finish_start()
        self.assertEqual(sum(c["args"][:2] == ["account", "add"] for c in self.calls()), 1)
        self.assertFalse((self.temporary / "never").exists())

    APP_SECRET_KEY = "A3-ABCDEF-GHJKL-MNPQR-STVWX-YZ234-56789"

    def app_items(self) -> str:
        return json.dumps([
            {"id": "other-user", "title": "1Password Account (Other)",
             "urls": [{"href": "https://example.1password.test"}],
             "additional_information": "other@example.invalid"},
            {"id": "account-item", "title": "1Password Account (Test)",
             "urls": [{"href": "https://example.1password.test/"}],
             "additional_information": "test@example.invalid"},
            {"id": "unrelated", "title": "Forum", "urls": [{"href": "https://example.test"}]}])

    def test_enrollment_reads_secret_key_from_app_and_asks_only_for_password(self) -> None:
        self.write_config("address=example.1password.test", "email=test@example.invalid")
        self.env["TEST_INTERACTIVE_CLI"] = "1"
        self.env["TEST_APP_ITEMS"] = self.app_items()
        self.env["TEST_APP_SECRET_KEY"] = self.APP_SECRET_KEY
        self.begin_start(action="signin")
        self.answer_prompt("Account password: ", "fake-test-password")
        output = self.finish_start()
        self.assertNotIn("Secret Key:", output)
        self.assertNotIn(self.APP_SECRET_KEY, output)
        log = self.run_helper("logs")
        self.assertNotIn(self.APP_SECRET_KEY, log.stdout)
        adds = [c for c in self.calls() if c["args"][:2] == ["account", "add"]]
        self.assertEqual(len(adds), 1)
        self.assertTrue(adds[0]["secret_key"])
        gets = [c["args"][2] for c in self.calls() if c["args"][:2] == ["item", "get"]]
        self.assertEqual(gets, ["account-item"])
        self.assertFalse(any(c["secret_key"] for c in self.calls()
                             if c["args"][:1] == ["signin"]))
        self.assertEqual(self.run_helper("whoami").returncode, 0)

    def test_enrollment_over_ssh_does_not_read_secret_key_from_app(self) -> None:
        self.write_config("address=example.1password.test", "email=test@example.invalid")
        self.env["SSH_CONNECTION"] = "192.0.2.1 50000 192.0.2.2 22"
        self.env["TEST_INTERACTIVE_CLI"] = "1"
        self.env["TEST_APP_ITEMS"] = self.app_items()
        self.env["TEST_APP_SECRET_KEY"] = self.APP_SECRET_KEY
        self.begin_start(action="signin")
        self.answer_prompt("Secret Key: ", "fake-test-key")
        self.answer_prompt("Account password: ", "fake-test-password")
        self.finish_start()
        self.assertFalse(any(c["args"][:1] == ["item"] for c in self.calls()))

    def test_configured_address_selects_among_several_cli_accounts(self) -> None:
        self.env["TEST_CLI_ACCOUNTS"] = json.dumps([
            {"url": "other.1password.test", "email": "other@example.invalid"},
            {"url": "example.1password.test", "email": "test@example.invalid"}])
        self.write_config("address=https://EXAMPLE.1password.test/")
        self.begin_start("--cli")
        output = self.finish_start()
        self.assertNotIn("Choose the 1Password account", output)
        self.assertFalse(any(c["args"][:2] == ["account", "add"] for c in self.calls()))
        self.assertIn(["signin", "--account", "example.1password.test"],
                      [c["args"] for c in self.calls()])

    def test_configured_address_missing_from_cli_is_added_with_its_defaults(self) -> None:
        self.env["TEST_CLI_ACCOUNTS"] = json.dumps(
            [{"url": "other.1password.test", "email": "other@example.invalid"}])
        self.write_config("address=example.1password.test   # work account",
                          "email=test@example.invalid", "shorthand=example  # optional")
        self.begin_start("--cli")
        self.finish_start()
        self.assertIn(["account", "add", "--address", "example.1password.test", "--email",
                       "test@example.invalid", "--shorthand", "example", "--signin"],
                      [c["args"] for c in self.calls()])
        self.assertEqual(self.run_helper("whoami").returncode, 0)

    def test_environment_overrides_configured_defaults(self) -> None:
        self.write_config("address=wrong.1password.test", "email=wrong@example.invalid")
        self.env["AGENT_SESSION_OP_ADDRESS"] = "example.1password.test"
        self.env["AGENT_SESSION_OP_EMAIL"] = "test@example.invalid"
        self.begin_start("--cli")
        self.finish_start()
        self.assertIn(["account", "add", "--address", "example.1password.test",
                       "--email", "test@example.invalid", "--signin"],
                      [c["args"] for c in self.calls()])

    def test_configure_writes_private_defaults_and_shows_them(self) -> None:
        result = self.run_helper("configure", "--address", "example.1password.test",
                                 "--email=test@example.invalid", "--shorthand", "me")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        path = Path(self.env["AGENT_SESSION_OP_CONFIG"])
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        text = path.read_text()
        self.assertIn("address=example.1password.test", text)
        self.assertIn("email=test@example.invalid", text)
        shown = self.run_helper("configure")
        self.assertEqual(shown.returncode, 0, shown.stderr)
        self.assertIn("shorthand=me", shown.stdout)
        unset = self.run_helper("configure", "--unset", "shorthand")
        self.assertEqual(unset.returncode, 0, unset.stderr)
        self.assertNotIn("shorthand=", path.read_text())
        self.assertIn("address=example.1password.test", path.read_text())
        self.assertEqual(self.calls(), [])

    def test_configure_rejects_secrets_and_invalid_values(self) -> None:
        bad = self.run_helper("configure", "--email", "not-an-email")
        self.assertEqual(bad.returncode, 64, bad.stdout + bad.stderr)
        self.assertEqual(self.run_helper("configure", "--secret-key", "A3-XXXX").returncode, 64)
        self.write_config("address=example.1password.test", "secret_key=A3-XXXX")
        for arguments in (("configure",), ("start", "--cli")):
            result = self.run_helper(*arguments)
            self.assertEqual(result.returncode, 78, result.stdout + result.stderr)
            self.assertIn("looks like a secret", result.stderr)
            self.assertNotIn("A3-XXXX", result.stderr)
        self.write_config("adress=example.1password.test")
        self.assertIn("unknown key", self.run_helper("configure").stderr)

    def test_configure_from_app_fills_address_and_email(self) -> None:
        result = self.run_helper("configure", "--from-app")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        text = Path(self.env["AGENT_SESSION_OP_CONFIG"]).read_text()
        self.assertIn("address=example.1password.test", text)
        self.assertIn("email=test@example.invalid", text)
        self.env["TEST_APP_ACCOUNTS"] = json.dumps([
            {"url": "one.1password.test", "email": "one@example.invalid"},
            {"url": "two.1password.test", "email": "two@example.invalid"}])
        ambiguous = self.run_helper("configure", "--from-app")
        self.assertEqual(ambiguous.returncode, 65, ambiguous.stdout + ambiguous.stderr)
        chosen = self.run_helper("configure", "--from-app", "--address", "two.1password.test")
        self.assertEqual(chosen.returncode, 0, chosen.stderr)
        self.assertIn("email=two@example.invalid",
                      Path(self.env["AGENT_SESSION_OP_CONFIG"]).read_text())


if __name__ == "__main__":
    unittest.main()
