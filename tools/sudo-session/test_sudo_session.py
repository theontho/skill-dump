import argparse
import contextlib
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
from typing import Generator
import unittest
from unittest.mock import Mock, call, patch

import uuid

import sudo_session as session
import win_broker


REAL_POPEN = subprocess.Popen


def which_without_ghostty(name: str) -> str | None:
    return None if name == "ghostty" else f"/usr/bin/{name}"


class CrossPlatformTests(unittest.TestCase):
    def test_duration_parsing(self):
        for text, seconds in (("90s", 90), ("30m", 1800), ("12h", 43200), ("1d", 86400), ("60", 60)):
            with self.subTest(text=text):
                self.assertEqual(session.parse_duration(text), seconds)
        for text in ("0", "0h", "-1h", "1.5h", "12hours", "1h30m", "forever"):
            with self.subTest(text=text), self.assertRaises(argparse.ArgumentTypeError):
                session.parse_duration(text)

    def test_windows_pipe_sddl_security(self):
        sid = "S-1-5-21-100-200-300-1001"
        elevated = win_broker.pipe_sddl(sid, elevated=True)
        self.assertTrue(elevated.startswith("O:BAD:P"))
        self.assertIn(f"(A;;GA;;;{win_broker.SYSTEM_SID})", elevated)
        self.assertIn(f"(A;;GA;;;{win_broker.ADMIN_SID})", elevated)
        self.assertIn(f"(A;;0x{win_broker.CLIENT_PIPE_ACCESS:08x};;;{sid})", elevated)
        self.assertIn("S:(ML;;NW;;;ME)", elevated)
        # Ensure FILE_CREATE_PIPE_INSTANCE (0x0004) is NOT granted to non-admin clients.
        self.assertEqual(win_broker.CLIENT_PIPE_ACCESS & 0x0004, 0)
        unelevated = win_broker.pipe_sddl(sid, elevated=False)
        self.assertNotIn("S:(ML", unelevated)

    def test_windows_resolve_command_wraps_batch_files_only(self):
        with patch.dict(os.environ, {"COMSPEC": "C:\\Windows\\System32\\cmd.exe"}):
            batch = win_broker.resolve_command(["C:\\tools\\helper.cmd", "--flag", "value"])
            self.assertEqual(batch[1:], ["/d", "/c", "C:\\tools\\helper.cmd", "--flag", "value"])
            self.assertTrue(batch[0].lower().endswith("cmd.exe"))
            with self.assertRaisesRegex(ValueError, "metacharacters"):
                win_broker.resolve_command(["C:\\tools\\helper.cmd", "--flag", "a&calc"])
            self.assertEqual(
                win_broker.resolve_command(["C:\\tools\\tool.exe", "--flag"]),
                ["C:\\tools\\tool.exe", "--flag"],
            )
            rel = win_broker.resolve_command([".\\bin\\tool.exe", "arg"], cwd="C:\\work")
            self.assertEqual(rel, ["C:\\work\\bin\\tool.exe", "arg"])

    def test_windows_local_pipe_name_validation(self):
        self.assertEqual(
            win_broker.validate_local_pipe_name(r"\\.\pipe\sudo-session-test"),
            r"\\.\pipe\sudo-session-test",
        )
        for bad in (
            r"\\remote-host\pipe\sudo-session-test",
            r"\\.\pipe\sub\name",
            r"\\.\pipe\\",
            "C:\\temp\\pipe",
        ):
            with self.subTest(pipe=bad), self.assertRaises(ValueError):
                win_broker.validate_local_pipe_name(bad)

    def test_windows_task_xml_and_sddl(self):
        sid = "S-1-5-21-100-200-300-1001"
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("SUDO_SESSION_TASK_NAME", None)
            self.assertEqual(win_broker.task_name(sid), f"sudo-session-{sid}")
        sddl = win_broker.task_sddl(sid)
        self.assertIn("(A;;FA;;;BA)", sddl)
        self.assertIn("(A;;FA;;;SY)", sddl)
        self.assertIn(f"(A;;FRFX;;;{sid})", sddl)
        xml = win_broker.task_xml(
            "C:\\Python\\pythonw.exe",
            Path("C:\\ProgramData\\sudo-session\\bin\\sudo_session.py"),
            sid,
        )
        self.assertIn("<RunLevel>HighestAvailable</RunLevel>", xml)
        self.assertIn("<LogonType>S4U</LogonType>", xml)
        self.assertIn("<BootTrigger>", xml)
        self.assertIn("<LogonTrigger>", xml)
        self.assertIn("<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>", xml)
        self.assertIn(f"<UserId>{sid}</UserId>", xml)
        self.assertIn("--require-password", xml)
        self.assertNotIn("--persistent", xml)
        self.assertIn("-I ", xml)
        self.assertIn(f"--user-sid {sid}", xml)
        persistent_xml = win_broker.task_xml(
            "C:\\Python\\pythonw.exe",
            Path("C:\\ProgramData\\sudo-session\\bin\\sudo_session.py"),
            sid,
            require_password=False,
        )
        self.assertIn("--persistent", persistent_xml)
        self.assertNotIn("--require-password", persistent_xml)


@unittest.skipIf(sys.platform == "win32", "Unix broker tests")
class SessionTests(unittest.TestCase):
    @contextlib.contextmanager
    def broker(self, duration: float = 60) -> Generator[Path, None, None]:
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            runtime = Path(directory).resolve() / "runtime"
            errors: list[Exception] = []

            def run_sudo(args: list[str], **kwargs: object) -> subprocess.CompletedProcess[bytes]:
                self.assertEqual(args[0], session.SUDO)
                self.assertIn(args[1:], (["-v"], ["-n", "-v"], ["-k"]))
                return subprocess.CompletedProcess(args, 0)

            def launch(
                args: list[str], *, cwd: str, stdin: int, stdout: int, stderr: int,
            ) -> subprocess.Popen[bytes]:
                self.assertEqual(args[:3], [session.SUDO, "-n", "--"])
                return REAL_POPEN(args[3:], cwd=cwd, stdin=stdin, stdout=stdout, stderr=stderr)

            def worker() -> None:
                try:
                    session.serve()
                except Exception as error:
                    errors.append(error)

            with (patch.object(session, "RUNTIME", runtime),
                  patch.object(session, "ADDRESS", runtime / "control.sock"),
                  patch.object(session, "DURATION", duration),
                  patch.object(session, "audit"),
                  patch.object(session, "remove_legacy_grant"),
                  patch.object(session, "detach_clients") as detach,
                  patch.object(session.subprocess, "run", side_effect=run_sudo),
                  patch.object(session.subprocess, "Popen", side_effect=launch),
                  contextlib.redirect_stdout(io.StringIO())):
                thread = threading.Thread(target=worker)
                thread.start()
                try:
                    deadline = time.monotonic() + 3
                    while not errors:
                        if time.monotonic() >= deadline:
                            self.fail("Broker did not start")
                        try:
                            if session.request({"action": "status"})["code"] == 0:
                                break
                        except (FileNotFoundError, ConnectionRefusedError):
                            pass
                        time.sleep(0.01)
                    if errors:
                        raise errors[0]
                    detach.assert_called_once_with()
                    yield runtime
                finally:
                    if session.ADDRESS.exists():
                        try:
                            session.request({"action": "stop"})
                        except (FileNotFoundError, ConnectionRefusedError, ConnectionResetError,
                                BrokenPipeError):  # the broker may be shutting itself down
                            pass
                    thread.join(3)
                    self.assertFalse(thread.is_alive(), "Broker failed to stop")
                    if errors:
                        raise errors[0]

    def test_streams_arguments_working_directory_and_exit_status(self):
        with self.broker() as runtime:
            with tempfile.TemporaryFile() as stdin, tempfile.TemporaryFile() as stdout, tempfile.TemporaryFile() as stderr:
                stdin.write(b"private input")
                stdin.seek(0)
                code = (
                    "import os,sys; print(os.getcwd()); print(sys.argv[1]); "
                    "print(sys.stdin.read()); print('error output', file=sys.stderr); sys.exit(7)"
                )
                reply = session.request({
                    "action": "exec",
                    "args": [sys.executable, "-c", code, "$(not a shell command)"],
                    "cwd": str(runtime),
                }, [stdin.fileno(), stdout.fileno(), stderr.fileno()])
                self.assertEqual(reply["code"], 7)
                stdout.seek(0)
                stderr.seek(0)
                self.assertEqual(stdout.read().decode().splitlines(), [
                    str(runtime), "$(not a shell command)", "private input",
                ])
                self.assertEqual(stderr.read(), b"error output\n")
                self.assertEqual(session.request({"action": "status"})["code"], 0)

    def test_invalid_request_and_launch_error_do_not_stop_session(self):
        with self.broker():
            reply = session.request({"action": "exec", "args": "not an argument array"})
            self.assertEqual(reply["code"], 1)
            self.assertIn("Invalid command", reply.get("error", ""))
            with open(os.devnull, "r+b") as stream:
                reply = session.request({
                    "action": "exec", "args": ["true"], "cwd": "/nonexistent-sudo-session-test",
                }, [stream.fileno()] * 3)
            self.assertEqual(reply["code"], 1)
            self.assertIn("No such file", reply.get("error", ""))
            self.assertEqual(session.request({"action": "status"})["code"], 0)

    def test_expiry_closes_socket_and_invalidates_credential(self):
        with self.broker(duration=0.2):
            deadline = time.monotonic() + 3
            while session.ADDRESS.exists() and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertFalse(session.ADDRESS.exists())
            run = session.subprocess.run
            assert isinstance(run, Mock)
            self.assertIn(call([session.SUDO, "-k"], check=True), run.call_args_list)
            with self.assertRaises(FileNotFoundError):
                session.request({"action": "status"})

    def test_extension_sets_twelve_hours_remaining_and_preserves_longer_deadline(self):
        with self.broker(duration=0.2):
            reply = session.request({"action": "extend", "duration": session.parse_duration("12h")})
            self.assertEqual(reply["code"], 0)
            self.assertGreaterEqual(session.remaining(reply), 43199)
            self.assertLessEqual(session.remaining(reply), 43200)
            time.sleep(0.3)
            reply = session.request({"action": "extend", "duration": 60})
            self.assertEqual(reply["code"], 0)
            self.assertGreaterEqual(session.remaining(reply), 43199)
            self.assertGreaterEqual(session.remaining(session.request({"action": "status"})), 43199)
            audit = session.audit
            assert isinstance(audit, Mock)
            self.assertTrue(any(
                "Extended authenticated terminal session" in call.args[0]
                for call in audit.call_args_list
            ))

    def test_extension_rejects_invalid_duration_and_revoked_credential(self):
        with self.broker():
            for duration in (0, -1, True, "12h", 12.5, sys.maxsize + 1):
                with self.subTest(duration=duration):
                    reply = session.request({"action": "extend", "duration": duration})
                    self.assertEqual(reply["code"], 1)
                    self.assertIn("Invalid extension duration", reply.get("error", ""))
            with patch.object(
                session.subprocess, "run",
                return_value=subprocess.CompletedProcess([], 1),
            ):
                reply = session.request({"action": "extend", "duration": 43200})
            self.assertEqual(reply["code"], 1)
            self.assertIn("no longer valid", reply.get("error", ""))

    def test_duration_units_validation_and_startup_propagation(self):
        for text, seconds in (("90s", 90), ("30m", 1800), ("12h", 43200), ("1d", 86400), ("60", 60)):
            with self.subTest(text=text):
                self.assertEqual(session.parse_duration(text), seconds)
        for text in ("0", "0h", "-1h", "1.5h", "12hours", "1h30m", "forever"):
            with self.subTest(text=text), self.assertRaises(argparse.ArgumentTypeError):
                session.parse_duration(text)
        with (patch.object(sys, "argv", ["sudo-session", "start", "--ssh", "--duration", "12h"]),
              patch.object(session, "start", return_value=0) as start):
            self.assertEqual(session.main(), 0)
            start.assert_called_once_with(43200)
        with (patch.object(sys, "argv", ["sudo-session", "start", "-d", "24h"]),
              patch.object(session, "start", return_value=0) as start):
            self.assertEqual(session.main(), 0)
            start.assert_called_once_with(86400)
        output = io.StringIO()
        output.isatty = lambda: True
        with (patch.object(session.sys.stdin, "isatty", return_value=True),
              patch.object(session, "prepare_runtime"),
              patch.object(session, "request", side_effect=[
                  FileNotFoundError(), FileNotFoundError(), {"code": 0, "remaining": 43200},
              ]),
              patch.object(session.subprocess, "call", return_value=0) as launch,
              contextlib.redirect_stdout(output)):
            self.assertEqual(session.start(43200), 0)
            self.assertEqual(
                session.shlex.split(launch.call_args.args[0][-1]),
                [sys.executable, str(session.ROOT), "_serve", "--duration", "43200s"],
            )

    def test_extend_cli_handles_stopped_and_old_sessions_explicitly(self):
        with patch.object(sys, "argv", ["sudo-session", "extend", "--duration", "12h"]):
            with (patch.object(session, "request", side_effect=FileNotFoundError),
                  patch.object(session.sys.stdin, "isatty", return_value=False)):
                with self.assertRaisesRegex(RuntimeError, "start --ssh --duration 43200s"):
                    session.main()
            with (patch.object(session, "request", side_effect=FileNotFoundError),
                  patch.object(session, "start", return_value=0) as start):
                self.assertEqual(session.main(), 0)
                start.assert_called_once_with(43200)
            with patch.object(session, "request", return_value={"code": 1, "error": "Unknown session action"}):
                with self.assertRaisesRegex(RuntimeError, "predates extension support"):
                    session.main()

    def test_start_with_duration_extends_active_session_and_without_leaves_it(self):
        with patch.object(session, "request", return_value={"code": 0, "remaining": 86400}) as request:
            self.assertEqual(session.start(86400), 0)
            request.assert_called_once_with({"action": "extend", "duration": 86400})
            self.assertEqual(session.start_in_terminal(86400), 0)
        with (patch.object(session.sys.stdin, "isatty", return_value=True),
              patch.object(session.sys.stdout, "isatty", return_value=True),
              patch.object(session, "prepare_runtime"),
              patch.object(session, "request", return_value={"code": 0, "remaining": 60}) as request,
              patch.object(session.subprocess, "call") as launch):
            self.assertEqual(session.start(), 0)
            request.assert_called_once_with({"action": "status"})
            launch.assert_not_called()

    def test_start_releases_terminal_after_authentication(self):
        output = io.StringIO()
        output.isatty = lambda: True
        with (patch.object(session.sys.stdin, "isatty", return_value=True),
              patch.object(session, "prepare_runtime"),
              patch.object(session, "request", side_effect=[
                  FileNotFoundError(), {"code": 0, "remaining": 3600},
              ]),
              patch.object(session.subprocess, "call", return_value=0) as launch,
              contextlib.redirect_stdout(output)):
            self.assertEqual(session.start(), 0)
            self.assertEqual(launch.call_args.args[0][-5:-1], ["new-session", "-A", "-s", "auth"])
            self.assertIn("free to close", output.getvalue())
        output = io.StringIO()
        output.isatty = lambda: True
        with (patch.object(session.sys.stdin, "isatty", return_value=True),
              patch.object(session, "prepare_runtime"),
              patch.object(session, "request", side_effect=FileNotFoundError),
              patch.object(session, "pending", side_effect=[True, False]),
              patch.object(session.subprocess, "call", return_value=0),
              contextlib.redirect_stdout(output),
              contextlib.redirect_stderr(io.StringIO())):
            self.assertEqual(session.start(), 2)
            self.assertEqual(session.start(), 1)

    def test_detach_releases_only_from_inside_tmux(self):
        with (patch.dict(os.environ, {}, clear=True),
              patch.object(session.subprocess, "run") as run):
            session.detach_clients()
            run.assert_not_called()
        with (patch.dict(os.environ, {"TMUX": "/tmp/tmux-1000/sudo-session,1,0"}, clear=True),
              patch.object(session.subprocess, "run") as run):
            session.detach_clients()
            self.assertEqual(run.call_args.args[0][-3:], ["detach-client", "-s", "auth"])

    def test_terminal_start_preserves_pending_approval_and_waits_for_broker(self):
        with (patch.object(session, "pending", return_value=True),
              patch.object(session, "request", side_effect=[
                  FileNotFoundError(), FileNotFoundError(), {"code": 0, "remaining": 3600},
              ]),
              patch.object(session.time, "sleep"),
              patch.object(session.subprocess, "Popen") as launch):
            self.assertEqual(session.start_in_terminal(3600), 0)
            launch.assert_not_called()
    def test_macos_terminal_launch_and_pending_status(self):
        with (patch.object(session.sys, "platform", "darwin"),
              patch.dict(os.environ, {"AGENT_SESSION_TERMINAL_WAIT": "0"}, clear=True),
              patch.object(session, "pending", return_value=False),
              patch.object(session, "request", side_effect=FileNotFoundError),
              patch.object(session.subprocess, "run") as launch):
            self.assertEqual(session.start_in_terminal(43200), 2)
            command = launch.call_args.args[0]
            self.assertEqual(command[0], "osascript")
            self.assertEqual(
                session.shlex.split(command[-1]),
                ["env", sys.executable, str(session.ROOT), "start", "--duration", "43200s"],
            )
        with (patch.object(sys, "argv", ["sudo-session", "status"]),
              patch.object(session, "request", side_effect=FileNotFoundError),
              patch.object(session, "pending", return_value=True)):
            self.assertEqual(session.main(), 2)

    def test_linux_terminal_launch_detects_terminal_and_survives_in_systemd_unit(self):
        with (patch.object(session.sys, "platform", "linux"),
              patch.dict(os.environ, {"WAYLAND_DISPLAY": "wayland-1"}, clear=True),
              patch.object(session.shutil, "which",
                           side_effect=which_without_ghostty),
              patch.object(session.subprocess, "run",
                           return_value=subprocess.CompletedProcess([], 0)) as run):
            self.assertTrue(session.launch_terminal(43200))
            command = run.call_args.args[0]
            self.assertEqual(command[:3], ["systemd-run", "--user", "--collect"])
            self.assertIn("--setenv=WAYLAND_DISPLAY=wayland-1", command)
            self.assertEqual(command[command.index("--") + 1:], [
                "/usr/bin/alacritty", "-e", sys.executable, str(session.ROOT),
                "start", "--duration", "43200s",
            ])
        with (patch.object(session.sys, "platform", "linux"),
              patch.dict(os.environ, {}, clear=True),
              patch.object(session.shutil, "which", return_value=None),
              self.assertRaisesRegex(RuntimeError, "No terminal found")):
            session.launch_terminal(3600)

    def test_linux_terminal_exit_without_session_is_reported(self):
        with (patch.dict(os.environ, {"AGENT_SESSION_TERMINAL_WAIT": "5"}),
              patch.object(session, "pending", return_value=False),
              patch.object(session, "launch_terminal", return_value=True),
              patch.object(session, "request", side_effect=FileNotFoundError),
              contextlib.redirect_stdout(io.StringIO()),
              self.assertRaisesRegex(RuntimeError, "exited without establishing")):
            session.start_in_terminal(3600)

    def test_macos_does_not_invoke_linux_legacy_grant_cleanup(self):
        with (patch.object(session.sys, "platform", "darwin"),
              patch.object(session.subprocess, "run") as run):
            session.remove_legacy_grant()
            run.assert_not_called()

    @unittest.skipUnless(sys.platform == "linux", "legacy packet sockets are Linux-only")
    def test_running_linux_packet_session_remains_usable_after_upgrade(self):
        if sys.platform != "linux":
            return
        with tempfile.TemporaryDirectory(dir="/tmp") as directory:
            address = Path(directory) / "control.sock"
            with session.socket.socket(session.socket.AF_UNIX, session.socket.SOCK_SEQPACKET) as server:
                server.bind(str(address))
                server.listen(1)
                requests: list[object] = []

                def legacy() -> None:
                    connection, _ = server.accept()
                    with connection:
                        requests.append(session.json.loads(connection.recv(65536)))
                        connection.send(session.json.dumps({"code": 0, "remaining": 60}).encode())

                thread = threading.Thread(target=legacy, daemon=True)
                thread.start()
                with patch.object(session, "ADDRESS", address):
                    self.assertEqual(session.request({"action": "status"}), {"code": 0, "remaining": 60})
                thread.join(3)
                self.assertFalse(thread.is_alive())
                self.assertEqual(requests, [{"action": "status"}])

    def test_stop_remains_responsive_during_command_and_allows_it_to_finish(self):
        with self.broker():
            replies: list[session.Reply] = []
            with open(os.devnull, "r+b") as stream:
                def run() -> None:
                    replies.append(session.request({
                        "action": "exec", "args": [sys.executable, "-c", "import time; time.sleep(0.5)"],
                        "cwd": os.getcwd(),
                    }, [stream.fileno()] * 3))

                popen = session.subprocess.Popen
                assert isinstance(popen, Mock)
                client = threading.Thread(target=run)
                client.start()
                deadline = time.monotonic() + 3
                while not popen.called and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertTrue(popen.called)
                self.assertEqual(session.request({"action": "status"})["code"], 0)
                self.assertEqual(session.request({"action": "stop"})["code"], 0)
                self.assertTrue(client.is_alive())
                client.join(3)
                self.assertFalse(client.is_alive())
                self.assertEqual(replies, [{"code": 0}])

    def test_legacy_grant_is_removed_before_fresh_authentication(self):
        if sys.platform == "win32":
            return
        with (patch.object(session.sys, "platform", "linux"),
              patch.object(session, "audit"),
              patch.object(session.subprocess, "run") as run):
            run.return_value = subprocess.CompletedProcess([], 0)
            session.remove_legacy_grant()
            self.assertEqual(run.call_args_list, [
                call([
                    "systemctl", "is-active", "--quiet",
                    f"sudo-session-expire-{os.getuid()}.timer",
                ]),
                call([
                    session.SUDO, "-n", "--", "/usr/bin/rm", "-f",
                    f"/etc/sudoers.d/90-sudo-session-{os.getuid()}",
                ], check=True),
                call([session.SUDO, "-k"], check=True),
                call([session.SUDO, "-v"]),
            ])


@unittest.skipUnless(sys.platform == "win32", "Windows broker tests")
class WindowsSessionTests(unittest.TestCase):
    @contextlib.contextmanager
    def broker(
        self,
        duration: float = 60,
        *,
        persistent: bool = False,
        require_password: bool = False,
        valid_password: str = "correct-horse-battery",
    ) -> Generator[tuple[Path, str], None, None]:
        with tempfile.TemporaryDirectory() as directory:
            state_root = Path(directory).resolve()
            pipe_name = f"\\\\.\\pipe\\sudo-session-test-{os.getpid()}-{uuid.uuid4().hex[:8]}"
            errors: list[Exception] = []

            def verifier(_sid: str, pwd: str) -> bool:
                return pwd == valid_password

            def worker() -> None:
                try:
                    session.serve(
                        duration,
                        pipe=pipe_name,
                        persistent=persistent,
                        require_password=require_password,
                        password_verifier=verifier if require_password else None,
                    )
                except Exception as error:
                    errors.append(error)

            with (patch.dict(os.environ, {
                      "SUDO_SESSION_PIPE": pipe_name,
                      "SUDO_SESSION_ALLOW_UNELEVATED_TEST": "1",
                      "SUDO_SESSION_FAIL_DELAY": "0",
                  }),
                  patch.object(session, "STATE_ROOT", state_root),
                  patch.object(session, "RUNTIME", state_root / "sudo-session"),
                  patch.object(session, "audit")):
                thread = threading.Thread(target=worker)
                thread.start()
                try:
                    deadline = time.monotonic() + 5
                    while not errors:
                        if time.monotonic() >= deadline:
                            self.fail("Windows broker did not start")
                        try:
                            reply = session.request({"action": "status"})
                            if reply["code"] == 0 or (require_password and reply.get("locked")):
                                break
                        except FileNotFoundError:
                            pass
                        time.sleep(0.02)
                    if errors:
                        raise errors[0]
                    yield state_root, pipe_name
                finally:
                    try:
                        session.request({"action": "shutdown" if require_password else "stop"})
                    except (FileNotFoundError, OSError, RuntimeError):
                        pass
                    thread.join(5)
                    self.assertFalse(thread.is_alive(), "Windows broker failed to stop")
                    if errors:
                        raise errors[0]

    def test_streams_arguments_working_directory_and_exit_status(self):
        with self.broker() as (state_root, _):
            stdin = io.BytesIO(b"private input")
            stdout = io.BytesIO()
            stderr = io.BytesIO()
            code = (
                "import os,sys; print(os.getcwd()); print(sys.argv[1]); "
                "print(sys.stdin.read()); print('error output', file=sys.stderr); sys.exit(7)"
            )
            reply = session.request(
                {
                    "action": "exec",
                    "args": [sys.executable, "-c", code, "$(not a shell command)"],
                    "cwd": str(state_root),
                    "has_stdin": True,
                },
                stdin_stream=stdin,
                stdout_stream=stdout,
                stderr_stream=stderr,
            )
            self.assertEqual(reply["code"], 7)
            self.assertEqual(stdout.getvalue().decode().splitlines(), [
                str(state_root), "$(not a shell command)", "private input",
            ])
            self.assertEqual(stderr.getvalue().decode().strip(), "error output")
            self.assertEqual(session.request({"action": "status"})["code"], 0)

    def test_invalid_request_and_launch_error_do_not_stop_session(self):
        with self.broker():
            reply = session.request({"action": "exec", "args": "not an argument array"})
            self.assertEqual(reply["code"], 1)
            self.assertIn("Invalid command", reply.get("error", ""))
            reply = session.request({"action": "unknown"})
            self.assertEqual(reply["code"], 1)
            self.assertIn("Unknown session action", reply.get("error", ""))
            reply = session.request({
                "action": "exec",
                "args": [sys.executable, "-c", "pass"],
                "cwd": "Z:\\nonexistent-sudo-session-test-dir",
            })
            self.assertEqual(reply["code"], 1)
            self.assertTrue(reply.get("error"))
            self.assertEqual(session.request({"action": "status"})["code"], 0)

    def test_expiry_closes_pipe(self):
        with self.broker(duration=0.25):
            deadline = time.monotonic() + 3
            while time.monotonic() < deadline:
                try:
                    session.request({"action": "status"})
                except FileNotFoundError:
                    break
                except (BrokenPipeError, RuntimeError):
                    pass
                time.sleep(0.02)
            with self.assertRaises(FileNotFoundError):
                session.request({"action": "status"})

    def test_extension_sets_twelve_hours_and_rejects_invalid_duration(self):
        with self.broker(duration=0.3):
            reply = session.request({"action": "extend", "duration": session.parse_duration("12h")})
            self.assertEqual(reply["code"], 0)
            self.assertGreaterEqual(session.remaining(reply), 43198)
            self.assertLessEqual(session.remaining(reply), 43200)
            time.sleep(0.35)
            reply = session.request({"action": "extend", "duration": 60})
            self.assertEqual(reply["code"], 0)
            self.assertGreaterEqual(session.remaining(reply), 43197)
            for bad in (0, -1, True, "12h", 12.5, sys.maxsize + 1):
                with self.subTest(duration=bad):
                    reply = session.request({"action": "extend", "duration": bad})
                    self.assertEqual(reply["code"], 1)
                    self.assertIn("Invalid extension duration", reply.get("error", ""))

    def test_stop_remains_responsive_during_command_and_allows_it_to_finish(self):
        with self.broker():
            replies: list[session.Reply] = []
            started = threading.Event()
            stdout = io.BytesIO()

            def run() -> None:
                code = "import sys, time; print('ready', flush=True); time.sleep(0.5)"
                replies.append(session.request(
                    {"action": "exec", "args": [sys.executable, "-c", code], "cwd": os.getcwd()},
                    stdout_stream=stdout,
                ))

            client = threading.Thread(target=run)
            client.start()
            deadline = time.monotonic() + 5
            while b"ready" not in stdout.getvalue() and time.monotonic() < deadline:
                time.sleep(0.02)
            if b"ready" in stdout.getvalue():
                started.set()
            self.assertTrue(started.is_set(), "Child process did not start")
            self.assertEqual(session.request({"action": "status"})["code"], 0)
            self.assertEqual(session.request({"action": "stop"})["code"], 0)
            self.assertTrue(client.is_alive())
            client.join(5)
            self.assertFalse(client.is_alive())
            self.assertEqual(replies, [{"code": 0}])

    def test_start_extends_or_leaves_active_session_and_handles_uac_cancel(self):
        with self.broker(duration=60):
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(session.start(), 0)
                self.assertLessEqual(session.remaining(session.request({"action": "status"})), 60)
                self.assertEqual(session.start(7200), 0)
                self.assertGreaterEqual(session.remaining(session.request({"action": "status"})), 7198)
        with tempfile.TemporaryDirectory() as directory:
            state_root = Path(directory)
            pend_file = state_root / "sudo-session" / "pending.pid"
            pend_file.parent.mkdir(parents=True, exist_ok=True)
            pend_file.write_text(str(os.getpid()), encoding="utf-8")
            self.assertTrue(win_broker.pending(state_root))
            pend_file.write_text("99999999", encoding="utf-8")
            self.assertFalse(win_broker.pending(state_root))
            self.assertFalse(pend_file.exists())

            with (patch.object(win_broker, "is_elevated", return_value=False),
                  patch.object(
                      win_broker, "shell_execute_runas",
                      return_value=(None, win_broker.ERROR_CANCELLED),
                  ),
                  self.assertRaisesRegex(RuntimeError, "cancelled")):
                win_broker.launch_elevated(session.ROOT, 3600, state_root)

    def test_persistent_broker_status_extend_and_stop(self):
        with self.broker(duration=0.1, persistent=True):
            time.sleep(0.2)
            status = session.request({"action": "status"})
            self.assertEqual(status["code"], 0)
            self.assertTrue(status.get("persistent"))
            self.assertEqual(session.format_status(status), "active (persistent)")
            ext = session.request({"action": "extend", "duration": 3600})
            self.assertEqual(ext["code"], 0)
            self.assertTrue(ext.get("persistent"))
            self.assertEqual(session.request({"action": "stop"})["code"], 0)

    def test_batch_file_execution_and_relative_cwd_resolution(self):
        with self.broker() as (state_root, _):
            bat = state_root / "echo_arg.cmd"
            bat.write_text("@echo off\r\necho ARG=%~1\r\n", encoding="ascii")
            stdout = io.BytesIO()
            reply = session.request(
                {"action": "exec", "args": [".\\echo_arg.cmd", "safe-value"], "cwd": str(state_root)},
                stdout_stream=stdout,
            )
            self.assertEqual(reply["code"], 0)
            self.assertIn("ARG=safe-value", stdout.getvalue().decode())
            bad = session.request(
                {"action": "exec", "args": [".\\echo_arg.cmd", "bad&whoami"], "cwd": str(state_root)},
            )
            self.assertEqual(bad["code"], 1)
            self.assertIn("metacharacters", bad.get("error", ""))

    def test_stop_reports_pending_uac_on_windows(self):
        with (patch.object(sys, "argv", ["sudo-session", "stop"]),
              patch.object(session, "request", side_effect=FileNotFoundError),
              patch.object(session, "pending", return_value=True),
              contextlib.redirect_stderr(io.StringIO()) as err):
            self.assertEqual(session.main(), 2)
            self.assertIn("pending", err.getvalue())

    def test_password_gated_broker_locks_unlocks_reuses_extends_and_expires(self):
        with self.broker(require_password=True, valid_password="secret-pw") as (state_root, _):
            # Starts locked: status returns code=1, locked=True; exec and extend are rejected.
            status = session.request({"action": "status"})
            self.assertEqual(status["code"], 1)
            self.assertTrue(status.get("locked"))
            denied = session.request({
                "action": "exec",
                "args": [sys.executable, "-c", "print('ok')"],
                "cwd": str(state_root),
            })
            self.assertEqual(denied["code"], 1)
            self.assertTrue(denied.get("locked"))
            self.assertIsNone(session.extend(3600))

            # Wrong password fails and stays locked.
            bad = session.request({"action": "unlock", "password": "wrong", "duration": 60})
            self.assertEqual(bad["code"], 1)
            self.assertTrue(bad.get("locked"))
            self.assertEqual(session.request({"action": "status"})["code"], 1)

            # Correct password unlocks once for the requested duration.
            ok = session.request({"action": "unlock", "password": "secret-pw", "duration": 120})
            self.assertEqual(ok["code"], 0)
            self.assertGreaterEqual(session.remaining(ok), 118)
            self.assertEqual(session.request({"action": "status"})["code"], 0)

            # Multiple commands and extend reuse the unlocked session without re-prompting.
            for idx in range(2):
                stdout = io.BytesIO()
                res = session.request(
                    {"action": "exec", "args": [sys.executable, "-c", f"print({idx})"], "cwd": str(state_root)},
                    stdout_stream=stdout,
                )
                self.assertEqual(res["code"], 0)
                self.assertEqual(stdout.getvalue().decode().strip(), str(idx))
            ext = session.extend(7200)
            self.assertIsNotNone(ext)
            assert ext is not None
            self.assertGreaterEqual(session.remaining(ext), 7198)

            # stop re-locks immediately while keeping the broker ready for the next unlock.
            self.assertEqual(session.request({"action": "stop"})["code"], 0)
            relocked = session.request({"action": "status"})
            self.assertEqual(relocked["code"], 1)
            self.assertTrue(relocked.get("locked"))
            self.assertEqual(
                session.request({"action": "exec", "args": [sys.executable, "-c", "pass"], "cwd": str(state_root)})["code"],
                1,
            )

            # Expiry re-locks automatically.
            self.assertEqual(session.request({"action": "unlock", "password": "secret-pw", "duration": 1})["code"], 0)
            deadline = time.monotonic() + 3.0
            while time.monotonic() < deadline:
                if session.request({"action": "status"}).get("locked"):
                    break
                time.sleep(0.05)
            self.assertTrue(session.request({"action": "status"}).get("locked"))

    def test_password_gated_start_prompts_in_terminal_and_refuses_noninteractive(self):
        with self.broker(require_password=True, valid_password="secret-pw"):
            # Non-interactive shell refuses to prompt and points to private/SSH terminal.
            with (patch.object(sys.stdin, "isatty", return_value=False),
                  self.assertRaisesRegex(RuntimeError, "interactive or SSH terminal")):
                session.start(600)

            # Interactive terminal retries wrong password then unlocks without asking again.
            out = io.StringIO()
            err = io.StringIO()
            with (contextlib.redirect_stdout(out),
                  contextlib.redirect_stderr(err),
                  patch.object(sys.stdin, "isatty", return_value=True),
                  patch.object(out, "isatty", return_value=True),
                  patch.object(session.getpass, "getpass", side_effect=["wrong", "secret-pw"]) as prompt):
                self.assertEqual(session.start(600), 0)
                self.assertEqual(prompt.call_count, 2)
                self.assertIn("Sorry, try again", err.getvalue())
                # Calling start again while active does not re-prompt.
                self.assertEqual(session.start(), 0)
                self.assertEqual(prompt.call_count, 2)
                # Extending while active does not re-prompt.
                self.assertEqual(session.start(3600), 0)
                self.assertEqual(prompt.call_count, 2)
                self.assertGreaterEqual(session.remaining(session.request({"action": "status"})), 3598)


if __name__ == "__main__":
    unittest.main()
