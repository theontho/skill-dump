"""Exercise install, symlink entry points, git hooks and updates in an isolated HOME."""

import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class InstallTests(unittest.TestCase):
    @unittest.skipUnless(sys.platform == "linux", "only Linux installs slices")
    def test_agent_slice_installs_without_starting_or_stopping_live_sessions(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            for name in ("systemctl", "mise"):
                executable = home / name
                executable.write_text(
                    "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$HOME/systemctl.log\"\n"
                )
                executable.chmod(0o755)
            env = dict(os.environ, HOME=directory, PATH=f"{home}:{os.environ['PATH']}",
                       XDG_CONFIG_HOME=str(home / "config"), XDG_STATE_HOME=str(home / "state"),
                       SKILL_DUMP_BIN_DIR=str(home / "bin"))
            for name in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"):
                env.pop(name, None)

            def skill_dump(*args):
                result = subprocess.run([str(ROOT / "bin/skill-dump"), *args], env=env,
                                        text=True, capture_output=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

            skill_dump("install", "--only", "agent-coord,cli-launchers",
                       "--no-skills", "--no-agent-instructions", "--no-git-hooks")
            unit = home / "config/systemd/user/agents.slice"
            self.assertTrue(unit.is_file())
            self.assertTrue((home / "bin/copilot").is_symlink())
            skill_dump("uninstall")
            self.assertFalse(unit.exists())
            jobs = (home / "systemctl.log").read_text()
            self.assertIn("enable --now --quiet agent-coord.service", jobs)
            self.assertNotIn("agents.slice", jobs)

    def test_isolated_install_and_both_update_paths(self):
        with tempfile.TemporaryDirectory(prefix=".install-test-", dir=ROOT) as directory:
            temporary = Path(directory)
            source = temporary / "source"
            source.mkdir()
            for name in ("bin", "githooks", "tools", "skills", "agents", "pi-extensions"):
                shutil.copytree(ROOT / name, source / name, ignore=shutil.ignore_patterns(
                    "__pycache__", "*.pyc",
                ))
            shutil.copy2(ROOT / "install.sh", source / "install.sh")
            home = temporary / "home"
            for name in (".copilot", ".claude", ".codex", ".gemini", ".config/opencode",
                         ".pi/agent"):
                (home / name).mkdir(parents=True)
            env = dict(os.environ, HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"),
                       XDG_DATA_HOME=str(home / ".local/share"),
                       XDG_STATE_HOME=str(home / ".local/state"),
                       SKILL_DUMP_HOME=str(home / ".local/share/skill-dump"),
                       SKILL_DUMP_BIN_DIR=str(home / ".local/bin"),
                       SKILL_DUMP_REPO=str(temporary / "origin.git"),
                       AGENT_SESSION_STATE_HOME=str(home / ".local/state/copilot-agent-sessions"),
                       GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull,
                       GIT_AUTHOR_NAME="Installer Test", GIT_AUTHOR_EMAIL="test@example.invalid",
                       GIT_COMMITTER_NAME="Installer Test", GIT_COMMITTER_EMAIL="test@example.invalid")
            for name in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"):
                env.pop(name, None)

            def run(*command, cwd=source):
                result = subprocess.run(command, cwd=cwd, env=env, text=True,
                                        capture_output=True, timeout=30, check=False)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                return result.stdout

            run("git", "init", "-q", "--initial-branch=main")
            run("git", "add", ".")
            run("git", "commit", "-qm", "Initial installer fixture")
            run("git", "clone", "--bare", "-q", str(source), env["SKILL_DUMP_REPO"])
            run("/bin/bash", str(source / "install.sh"), "--skip", "agent-coord")
            installed = Path(env["SKILL_DUMP_HOME"])
            command = home / ".local/bin/skill-dump"
            self.assertTrue(command.is_symlink())
            self.assertIn("hooks:    reinstall on git pull/checkout", run(str(command), "status"))
            self.assertIn("op-session start", run(str(home / ".local/bin/op-session"), "--help"))
            self.assertIn("sudo-session start", run(str(home / ".local/bin/sudo-session"), "--help"))
            self.assertIn("--owner-pid", run(str(home / ".local/bin/agent-wait"), "--help"))
            cleanup = home / ".local/bin/cleanup-worktrees"
            system_python = Path("/usr/bin/python3")
            if (
                sys.platform == "linux"
                and system_python.is_file()
                and subprocess.run(
                    [
                        str(system_python),
                        "-I",
                        "-B",
                        "-c",
                        "import sys; sys.exit(sys.version_info < (3, 11))",
                    ],
                    check=False,
                ).returncode
                == 0
            ):
                self.assertTrue(cleanup.is_symlink())
                self.assertIn("--inspector", run(str(cleanup), "--help"))
            else:
                self.assertFalse(cleanup.exists())

            for version, method in (("pull", "pull"), ("update", "update")):
                marker = source / f"skills/installer-{version}/SKILL.md"
                marker.parent.mkdir()
                marker.write_text(f"---\nname: installer-{version}\ndescription: Test fixture\n---\n")
                run("git", "add", ".")
                run("git", "commit", "-qm", f"Add {version} fixture")
                run("git", "push", "-q", env["SKILL_DUMP_REPO"], "main")
                if method == "pull":
                    run("git", "pull", "--ff-only", "-q", cwd=installed)
                else:
                    self.assertIn("updated", run(str(command), "update"))
                for root in (home / ".agents/skills", home / ".claude/skills"):
                    self.assertEqual((root / marker.parent.name).resolve(),
                                     installed / marker.parent.relative_to(source))
            self.assertIn("up to date", run(str(command), "update"))
            extension = home / ".pi/agent/extensions/compact-tool-output.ts"
            self.assertEqual(extension.resolve(), installed / "pi-extensions/compact-tool-output.ts")
            for file in (home / ".copilot/copilot-instructions.md", home / ".claude/CLAUDE.md",
                         home / ".codex/AGENTS.md", home / ".gemini/GEMINI.md",
                         home / ".config/opencode/AGENTS.md", home / ".pi/agent/AGENTS.md"):
                text = file.read_text()
                self.assertEqual(text.count("<!-- BEGIN skill-dump:"), 1)
                self.assertIn("Wait outside the model", text)
            self.assertEqual(run("git", "status", "--porcelain", cwd=installed), "")


if __name__ == "__main__":
    unittest.main()
