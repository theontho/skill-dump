"""Verify migrated launchers without downloading or executing any real agent."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent
CGROUP_V2 = Path("/sys/fs/cgroup/cgroup.controllers").exists()


class LauncherTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.fake("mise", """#!/usr/bin/env python3
import json, os, sys
with open(os.environ["CALL_LOG"], "a") as log:
    log.write(json.dumps(sys.argv[1:]) + "\\n")
if sys.argv[1] == "use":
    sys.exit(int(os.environ.get("INSTALL_STATUS", "0")))
if sys.argv[1] == "which":
    print(os.environ["REAL_EXE"])
    sys.exit(0)
args = sys.argv[4:]
if args[0] == "systemd-run" or args[0] == os.environ["REAL_EXE"]:
    os.execvp(args[0], args)
sys.exit(int(os.environ.get("COMMAND_STATUS", "0")))
""")
        self.fake("systemctl", """#!/bin/sh
exit "$BUS_STATUS"
""")
        self.fake("sed", """#!/bin/sh
printf '%s\\n' "$LAUNCH_CGROUP"
""")
        self.fake("systemd-run", """#!/usr/bin/env python3
import json, os, sys
if sys.argv[1] == "--help":
    print("--expand-environment=BOOL")
    sys.exit(0)
if any(arg.startswith("--unit=skill-dump-agent-probe-") for arg in sys.argv):
    with open(os.environ["PROBE_LOG"], "w") as log:
        log.write("attempted")
    sys.exit(int(os.environ["PROBE_STATUS"]))
with open(os.environ["SCOPE_LOG"], "w") as log:
    json.dump([os.getpid(), sys.argv[1:]], log)
args = sys.argv[sys.argv.index("--") + 1:]
os.execv(args[0], args)
""")
        real = self.fake("real-agent", """#!/usr/bin/env python3
import json, os, sys
print(json.dumps([os.getpid(), sys.argv[1:], sys.stdin.read()]))
sys.exit(int(os.environ.get("COMMAND_STATUS", "0")))
""")
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}",
                        CALL_LOG=str(self.root / "calls"), REAL_EXE=str(real),
                        SCOPE_LOG=str(self.root / "scope"), BUS_STATUS="1",
                        PROBE_LOG=str(self.root / "probe"), PROBE_STATUS="0",
                        LAUNCH_CGROUP=f"/user.slice/user@{getattr(os, 'getuid', lambda: 0)()}.service/app.slice")

    def fake(self, name, text):
        executable = self.root / name
        executable.write_text(text)
        executable.chmod(0o755)
        return executable

    def run_launcher(self, name, *arguments, stdin=""):
        launcher = self.root / name
        launcher.symlink_to(ROOT / "launcher")
        return subprocess.run([str(launcher), *arguments], env=self.env,
                              input=stdin, text=True, capture_output=True, timeout=5)

    def calls(self):
        return [json.loads(line) for line in (self.root / "calls").read_text().splitlines()]

    def test_missing_user_bus_executes_directly(self):
        self.env["COMMAND_STATUS"] = "7"
        result = self.run_launcher("claude", "--prompt", "$(not a command)", "two words")
        self.assertEqual(result.returncode, 7, result.stderr)
        self.assertFalse((self.root / "scope").exists())
        self.assertEqual(self.calls(), [
            ["use", "-g", "--quiet", "claude"],
            ["which", "--tool", "claude", "claude"],
            ["x", "claude", "--", self.env["REAL_EXE"], "--prompt", "$(not a command)", "two words"],
        ])

    def test_special_backend_executes_original_command_name(self):
        result = self.run_launcher("omp", "--help")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.calls(), [
            ["use", "-g", "--quiet", "github:can1357/oh-my-pi"],
            ["which", "--tool", "github:can1357/oh-my-pi", "omp"],
            ["x", "github:can1357/oh-my-pi", "--", self.env["REAL_EXE"], "--help"],
        ])

    @unittest.skipUnless(CGROUP_V2, "needs cgroup v2")
    def test_copilot_enters_agent_scope_and_preserves_pid_stdin_argv_and_exit(self):
        self.env.update(BUS_STATUS="0", COMMAND_STATUS="21")
        args = ["--prompt", "${HOME}", "two words", "", "--"]
        result = self.run_launcher("copilot", *args, stdin="original stdin\n")
        self.assertEqual(result.returncode, 21, result.stderr)
        pid, received, stdin = json.loads(result.stdout)
        scope_pid, scope_args = json.loads((self.root / "scope").read_text())
        self.assertEqual(scope_pid, pid)
        self.assertIn(f"--unit=agent-copilot-{pid}", scope_args)
        self.assertIn("--slice=agents.slice", scope_args)
        self.assertIn("--expand-environment=no", scope_args)
        self.assertEqual(scope_args[scope_args.index("--") + 1:], [self.env["REAL_EXE"], *args])
        self.assertEqual((received, stdin), (args, "original stdin\n"))

    @unittest.skipUnless(CGROUP_V2, "needs cgroup v2")
    def test_external_login_uses_scope_only_when_manager_can_attach(self):
        self.env.update(BUS_STATUS="0", LAUNCH_CGROUP="/user.slice/user-1000.slice/session-3.scope")
        result = self.run_launcher("copilot")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.root / "probe").exists())
        self.assertTrue((self.root / "scope").exists())
        (self.root / "scope").unlink()
        self.env.update(PROBE_STATUS="1", COMMAND_STATUS="9")
        result = self.run_launcher("claude")
        self.assertEqual(result.returncode, 9, result.stderr)
        self.assertFalse((self.root / "scope").exists())

    @unittest.skipUnless(CGROUP_V2, "needs cgroup v2")
    def test_nested_agent_keeps_existing_scope(self):
        self.env.update(BUS_STATUS="0", LAUNCH_CGROUP="/user.slice/agents.slice/agent-claude-24.scope")
        result = self.run_launcher("copilot")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.root / "probe").exists())
        self.assertFalse((self.root / "scope").exists())

    def test_non_agent_does_not_create_scope_even_with_available_bus(self):
        self.env["BUS_STATUS"] = "0"
        result = self.run_launcher("playwright", "--version")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse((self.root / "scope").exists())
        self.assertEqual(self.calls()[-1], ["x", "npm:playwright", "--", "playwright", "--version"])

    def test_mise_resolving_the_launcher_cannot_recurse(self):
        self.env["REAL_EXE"] = str(self.root / "copilot")
        result = self.run_launcher("copilot")
        self.assertEqual(result.returncode, 127, result.stderr)
        self.assertEqual([call[0] for call in self.calls()], ["use", "which"])

    def test_install_failure_does_not_execute_program(self):
        self.env["INSTALL_STATUS"] = "9"
        result = self.run_launcher("codex")
        self.assertEqual(result.returncode, 9, result.stderr)
        self.assertEqual(len(self.calls()), 1)


if __name__ == "__main__":
    unittest.main()
