"""Exercise install, symlink entry points, git hooks and updates in an isolated HOME."""

import hashlib
import os
import platform
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
FAKE_BINARY = "#!/bin/sh\necho fake agent-coord \"$@\"\n"


def skill_dump_output(*args: str) -> str:
    return subprocess.run([str(ROOT / "bin/skill-dump"), *args], check=True, text=True,
                          capture_output=True, timeout=60).stdout.strip()


def go_platform() -> str:
    system = {"Darwin": "darwin", "Linux": "linux"}[platform.system()]
    arch = {"x86_64": "amd64", "amd64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine().lower()]
    return f"{system}-{arch}"


def fake_release(base: Path, content: str = FAKE_BINARY, checksum: str | None = None) -> Path:
    """A release directory for this checkout's agent-coord source, as CI would publish it."""
    tag = skill_dump_output("release-tag", "agent-coord")
    release = base / tag
    release.mkdir(parents=True, exist_ok=True)
    asset = f"agent-coord-{go_platform()}"
    (release / asset).write_text(content)
    digest = checksum or hashlib.sha256(content.encode()).hexdigest()
    (release / "SHA256SUMS").write_text(f"{digest}  {asset}\n")
    return base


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
                       SKILL_DUMP_BIN_DIR=str(home / "bin"),
                       SKILL_DUMP_RELEASE_BASE=fake_release(home / "releases").as_uri())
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
            # op-session needs the 1Password CLI only to run, not to install
            # or show help: a stub stands in where it is missing (CI).
            fake_bin = temporary / "fake-bin"
            fake_bin.mkdir()
            (fake_bin / "op").write_text("#!/bin/sh\nexit 0\n")
            (fake_bin / "op").chmod(0o755)
            env = dict(os.environ, PATH=f"{fake_bin}{os.pathsep}{os.environ['PATH']}",
                       HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"),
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
            # A hook firing in another clone leaves the install where it is.
            other = temporary / "other-clone"
            run("git", "clone", "-q", env["SKILL_DUMP_REPO"], str(other))
            run(str(other / "bin/skill-dump"), "install", "--from-git-hook", cwd=other)
            self.assertIn(f"home {installed}", (home / ".local/state/skill-dump/installed").read_text())
            self.assertEqual(command.resolve(), installed / "bin/skill-dump")
            extension = home / ".pi/agent/extensions/compact-tool-output.ts"
            self.assertEqual(extension.resolve(), installed / "pi-extensions/compact-tool-output.ts")
            for file in (home / ".copilot/copilot-instructions.md", home / ".claude/CLAUDE.md",
                         home / ".codex/AGENTS.md", home / ".gemini/GEMINI.md",
                         home / ".config/opencode/AGENTS.md", home / ".pi/agent/AGENTS.md"):
                text = file.read_text()
                self.assertEqual(text.count("<!-- BEGIN skill-dump:"), 1)
                self.assertIn("Wait outside the model", text)
            self.assertEqual(run("git", "status", "--porcelain", cwd=installed), "")



@unittest.skipUnless(sys.platform in ("darwin", "linux"), "release binaries are tested on Linux and macOS")
class ReleaseBinaryTests(unittest.TestCase):
    """agent-coord's release binary: download and verify, fall back, and restart only on a new binary."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.home = Path(self.tmp.name)
        self.tools = self.home / "tools"
        self.tools.mkdir()
        # Logs instead of touching the real service manager.
        for name in ("systemctl", "launchctl"):
            fake = self.tools / name
            fake.write_text(f"#!/bin/sh\nprintf '%s\\n' \"{name} $*\" >> \"$HOME/services.log\"\n")
            fake.chmod(0o755)
        self.base = self.home / "releases"
        self.tag = skill_dump_output("release-tag", "agent-coord")
        self.env = dict(os.environ, HOME=str(self.home), XDG_CONFIG_HOME=str(self.home / "config"),
                        XDG_STATE_HOME=str(self.home / "state"), SKILL_DUMP_BIN_DIR=str(self.home / "bin"),
                        SKILL_DUMP_RELEASE_BASE=self.base.as_uri(),
                        SKILL_DUMP_LAUNCHCTL=str(self.tools / "launchctl"),
                        PATH=f"{self.tools}:{os.environ['PATH']}")
        for name in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"):
            self.env.pop(name, None)

    def tearDown(self):
        self.tmp.cleanup()

    def install(self, path: str | None = None) -> subprocess.CompletedProcess:
        env = dict(self.env, PATH=path) if path else self.env
        result = subprocess.run([str(ROOT / "bin/skill-dump"), "install", "--only", "agent-coord",
                                 "--no-skills", "--no-agent-instructions", "--no-git-hooks"],
                                env=env, text=True, capture_output=True, timeout=300)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def binary(self) -> Path:
        return self.home / "bin/agent-coord"

    def no_go_path(self) -> str:
        """PATH with the tools these scripts need but no Go toolchain."""
        path = f"{self.tools}:/usr/bin:/bin:/usr/sbin:/sbin"
        if shutil.which("go", path=path):
            self.skipTest("a Go toolchain is on the system PATH")
        return path

    def stored_hash(self) -> str:
        for line in (self.home / "state/skill-dump/hashes").read_text().splitlines():
            if line.startswith("agent-coord "):
                return line.split()[1]
        return ""

    def test_downloads_verifies_and_links_the_release_binary(self):
        fake_release(self.base)
        self.install()
        target = self.binary().resolve()
        self.assertEqual(target, (self.home / "state/skill-dump/bin/agent-coord" / self.tag / "agent-coord").resolve())
        self.assertEqual(subprocess.run([str(self.binary()), "status"], text=True,
                                        capture_output=True).stdout.strip(), "fake agent-coord status")
        unit = self.home / ("Library/LaunchAgents/com.theontho.agent-coord.plist" if sys.platform == "darwin"
                            else "config/systemd/user/agent-coord.service")
        if unit.exists():  # Linux without a systemd user session installs no units
            self.assertIn(f"{self.home}/bin/agent-coord", unit.read_text())
            self.assertNotIn("agent_coord.py", unit.read_text())

    def test_refuses_a_binary_that_does_not_match_its_checksum(self):
        fake_release(self.base, checksum="0" * 64)
        result = self.install(self.no_go_path())
        self.assertIn("does not match its SHA256SUMS", result.stderr)
        self.assertIn("skipping agent-coord (no release binary", result.stdout)
        self.assertFalse(self.binary().exists())

    def test_keeps_the_last_binary_until_its_release_is_published(self):
        fake_release(self.base)
        self.install()
        first = self.stored_hash()
        old = self.binary().resolve()
        # A new source whose release CI has not published yet, and no Go here.
        old_tag = self.tag
        new_tag = "agent-coord-ffffffffffffffff"
        cached = self.home / "state/skill-dump/bin/agent-coord"
        (cached / old_tag).rename(cached / "agent-coord-0000000000000000")
        (self.home / "state/skill-dump/release-bins").write_text("agent-coord/agent-coord agent-coord-0000000000000000\n")
        shutil.rmtree(self.base)
        result = self.install(self.no_go_path())
        self.assertIn("not published yet; keeping agent-coord-0000000000000000", result.stderr)
        self.assertTrue(self.binary().resolve().name == "agent-coord")
        self.assertEqual(self.binary().resolve().parent.name, "agent-coord-0000000000000000")
        self.assertNotEqual(new_tag, old_tag)
        self.assertNotEqual(old, self.binary().resolve())
        kept = self.stored_hash()
        self.assertNotEqual(kept, "")
        # The release appears: the new binary is linked and the hash changes (a restart).
        fake_release(self.base)
        self.install(self.no_go_path())
        self.assertEqual(self.binary().resolve().parent.name, old_tag)
        self.assertNotEqual(self.stored_hash(), kept)
        self.assertEqual(self.stored_hash(), first)

    def test_same_binary_records_the_same_hash(self):
        fake_release(self.base)
        self.install()
        first = self.stored_hash()
        log = self.home / "services.log"
        before = log.read_text() if log.exists() else ""
        if sys.platform == "darwin":  # a new launchd agent is loaded at once
            self.assertIn("launchctl bootstrap", before)
        self.install()
        self.assertEqual(self.stored_hash(), first)
        after = log.read_text() if log.exists() else ""
        self.assertNotIn("bootstrap", after[len(before):])
        self.assertNotIn("restart", after[len(before):])

    @unittest.skipUnless(sys.platform == "darwin", "launchd")
    def test_retries_bootstrap_while_launchd_removes_the_old_job(self):
        # launchd's bootout returns before the job is gone; bootstrap then fails for a moment.
        fake = self.tools / "launchctl"
        fake.write_text("#!/bin/sh\nprintf '%s\\n' \"launchctl $*\" >> \"$HOME/services.log\"\n"
                        "[ \"$1\" = bootstrap ] || exit 0\n"
                        "n=$(grep -c bootstrap \"$HOME/services.log\")\n[ \"$n\" -ge 3 ]\n")
        fake_release(self.base)
        result = self.install()
        self.assertIn("reloaded com.theontho.agent-coord", result.stdout + result.stderr)
        self.assertNotIn("could not load", result.stdout + result.stderr)
        self.assertEqual((self.home / "services.log").read_text().count("bootstrap"), 3)

    def test_without_release_or_previous_binary_the_tool_is_skipped(self):
        result = self.install(self.no_go_path())
        self.assertIn(f"skipping agent-coord (no release binary for {self.tag} and no Go toolchain)", result.stdout)
        self.assertFalse(self.binary().exists())

    @unittest.skipUnless(shutil.which("go"), "needs a Go toolchain")
    def test_builds_with_go_when_no_release_exists(self):
        result = self.install()
        self.assertIn("with go", result.stdout)
        self.assertTrue(os.access(self.binary().resolve(), os.X_OK))
        self.assertEqual(self.binary().resolve().parent.name, self.tag)

    def test_source_hash_covers_go_sources_but_not_tests_or_docs(self):
        with tempfile.TemporaryDirectory(prefix=".source-hash-", dir=ROOT) as directory:
            copy = Path(directory)
            shutil.copytree(ROOT / "bin", copy / "bin")
            shutil.copytree(ROOT / "tools/agent-coord", copy / "tools/agent-coord",
                            ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))

            def tag():
                return subprocess.run([str(copy / "bin/skill-dump"), "release-tag", "agent-coord"],
                                      check=True, text=True, capture_output=True).stdout.strip()

            original = tag()
            self.assertEqual(original, self.tag)
            (copy / "tools/agent-coord/README.md").write_text("changed\n")
            (copy / "tools/agent-coord/extra_test.go").write_text("package main\n")
            self.assertEqual(tag(), original)
            source = copy / "tools/agent-coord/config.go"
            source.write_text(source.read_text().replace("\n", "\r\n"))
            self.assertEqual(tag(), original, "CRLF checkouts must hash the same")
            (copy / "tools/agent-coord/extra.go").write_text("package main\n")
            self.assertNotEqual(tag(), original)


if __name__ == "__main__":
    unittest.main()
