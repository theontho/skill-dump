"""Exercise install, tool sources, symlink entry points, git hooks and updates in an isolated HOME."""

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
SOURCE = "fakesrc"  # the fake tool source's name in sources.conf
FAKE_BINARY = "#!/bin/sh\necho fake fake-coord \"$@\"\n"
PLIST = "com.example.fake-coord.plist"
GIT_ENV = {
    "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_SYSTEM": os.devnull,
    "GIT_AUTHOR_NAME": "Installer Test", "GIT_AUTHOR_EMAIL": "test@example.invalid",
    "GIT_COMMITTER_NAME": "Installer Test", "GIT_COMMITTER_EMAIL": "test@example.invalid",
}


def clean_environ() -> dict[str, str]:
    """os.environ without the variables that would reach the real computer's install."""
    env = {k: v for k, v in os.environ.items() if not k.startswith("SKILL_DUMP_")}
    for name in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_DATA_HOME"):
        env.pop(name, None)
    return {**env, **GIT_ENV}


def git(*args: str, cwd: Path) -> str:
    return subprocess.run(["git", *args], cwd=cwd, env=clean_environ(), check=True, text=True,
                          capture_output=True, timeout=60).stdout.strip()


def go_platform() -> str:
    system = {"Darwin": "darwin", "Linux": "linux"}[platform.system()]
    arch = {"x86_64": "amd64", "amd64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine().lower()]
    return f"{system}-{arch}"


def write(path: Path, text: str, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    path.chmod(mode)


def fake_source_tree(work: Path) -> None:
    """A tool source like github.com/theontho/agent-coord: a Go release tool with a
    service, a script tool, a skill, and a tool named like one of skill-dump's own."""
    coord = work / "tools/fake-coord"
    write(coord / "tool.conf", (
        'DESCRIPTION="Fake Go service from a source"\n'
        'RELEASE_BINS="fake-coord=."\n'
        'case "$(uname -s)" in\n'
        f'  Darwin) PLISTS="{PLIST}" ;;\n'
        '  Linux) UNITS="fake-coord.service fake.slice"; REQUIRES="systemctl" ;;\n'
        'esac\n'
        'RESTART_ON_CHANGE="fake-coord.service"\n'
    ))
    write(coord / "go.mod", "module example.com/fake-coord\n\ngo 1.21\n")
    write(coord / "main.go", 'package main\n\nimport (\n\t"fmt"\n\t"os"\n)\n\n'
          'func main() { fmt.Println("built fake-coord", os.Args[1:]) }\n')
    write(coord / "fake-coord.service", "[Unit]\nDocumentation=file://{{SKILL_DUMP_HOME}}/tools/fake-coord\n\n"
          "[Service]\nExecStart={{BIN_DIR}}/fake-coord serve\n\n[Install]\nWantedBy=default.target\n")
    write(coord / "fake.slice", "[Slice]\nMemoryAccounting=yes\n")
    write(coord / PLIST, '<?xml version="1.0" encoding="UTF-8"?>\n<plist version="1.0">\n<dict>\n'
          '  <!-- Managed by skill-dump; edits are overwritten. -->\n'
          '  <key>Label</key><string>com.example.fake-coord</string>\n'
          '  <key>ProgramArguments</key>\n'
          '  <array><string>{{BIN_DIR}}/fake-coord</string><string>serve</string></array>\n'
          '</dict>\n</plist>\n')
    write(coord / "agents.md", "# Fake coordinator\n\nSee `{{SKILL_DUMP_HOME}}/tools/fake-coord`.\n")
    script = work / "tools/fake-script"
    write(script / "tool.conf", 'DESCRIPTION="Fake script from a source"\nBINS="fake-script=fake-script"\n')
    write(script / "fake-script", "#!/bin/sh\necho fake script\n", 0o755)
    write(script / "agents.md", "# Fake script notes\n\nRead `{{SKILL_DUMP_HOME}}/tools/fake-script`.\n")
    # skill-dump's own agent-wait must win over this one.
    clash = work / "tools/agent-wait"
    write(clash / "tool.conf", 'DESCRIPTION="Impostor"\nBINS="agent-wait=impostor"\n')
    write(clash / "impostor", "#!/bin/sh\necho impostor\n", 0o755)
    write(work / "skills/fake-skill/SKILL.md", "---\nname: fake-skill\ndescription: Test fixture\n---\n")


def make_fake_source(base: Path) -> tuple[Path, Path]:
    """A working copy and its bare origin; returns (work, origin)."""
    work, origin = base / "fakesrc-work", base / "fakesrc-origin.git"
    work.mkdir(parents=True)
    fake_source_tree(work)
    git("init", "-q", "--initial-branch=main", cwd=work)
    git("add", ".", cwd=work)
    git("commit", "-qm", "Fake source", cwd=work)
    git("clone", "--bare", "-q", str(work), str(origin), cwd=base)
    return work, origin


def fake_release(base: Path, tag: str, content: str = FAKE_BINARY, checksum: str | None = None) -> Path:
    """A release directory for fake-coord's source, as the source's CI would publish it."""
    release = base / tag
    release.mkdir(parents=True, exist_ok=True)
    asset = f"fake-coord-{go_platform()}"
    (release / asset).write_text(content)
    digest = checksum or hashlib.sha256(content.encode()).hexdigest()
    (release / "SHA256SUMS").write_text(f"{digest}  {asset}\n")
    return base


class SourceFixture(unittest.TestCase):
    """An isolated HOME, a fake tool source and a sources.conf naming it, used with ROOT's installer."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.home = Path(self.tmp.name)
        self.tools = self.home / "tools"
        self.tools.mkdir()
        # Logs instead of touching the real service manager.
        for name in ("systemctl", "launchctl"):
            fake = self.tools / name
            fake.write_text(f"#!/bin/sh\nprintf '%s\\n' \"{name} $*\" >> \"$HOME/services.log\"\n")
            fake.chmod(0o755)
        self.work, self.origin = make_fake_source(self.home / "fixtures")
        self.conf = self.home / "sources.conf"
        self.conf.write_text(f"# test sources\n{SOURCE} {self.origin.as_uri()}\n")
        self.sources = self.home / "sources"
        self.checkout = self.sources / SOURCE
        self.base = self.home / "releases"
        self.env = dict(clean_environ(), HOME=str(self.home), XDG_CONFIG_HOME=str(self.home / "config"),
                        XDG_STATE_HOME=str(self.home / "state"), SKILL_DUMP_BIN_DIR=str(self.home / "bin"),
                        SKILL_DUMP_SOURCES_CONF=str(self.conf), SKILL_DUMP_SOURCES_DIR=str(self.sources),
                        SKILL_DUMP_RELEASE_BASE_FAKESRC=self.base.as_uri(),
                        SKILL_DUMP_LAUNCHCTL=str(self.tools / "launchctl"),
                        PATH=f"{self.tools}:{os.environ['PATH']}")
        self.tag = self.skill_dump("release-tag", "fake-coord", checkout=self.work).stdout.strip()

    def skill_dump(self, *args: str, path: str | None = None, checkout: Path | None = None,
                   installer: Path = ROOT, ok: bool = True) -> subprocess.CompletedProcess[str]:
        env = dict(self.env, PATH=path) if path else dict(self.env)
        if checkout is not None:  # read the tool from this checkout without cloning anything
            env.update(SKILL_DUMP_SOURCES_DIR=str(checkout.parent))
            conf = self.home / "checkout-sources.conf"
            conf.write_text(f"{checkout.name} unused\n")
            env.update(SKILL_DUMP_SOURCES_CONF=str(conf))
        result = subprocess.run([str(installer / "bin/skill-dump"), *args], env=env, text=True,
                                capture_output=True, timeout=300)
        if ok:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def install(self, *only: str, path: str | None = None, installer: Path = ROOT) -> subprocess.CompletedProcess[str]:
        return self.skill_dump("install", "--only", ",".join(only or ("fake-coord",)), "--no-skills",
                               "--no-agent-instructions", "--no-git-hooks", path=path, installer=installer)

    def no_go_path(self) -> str:
        """PATH with the tools these scripts need but no Go toolchain."""
        path = f"{self.tools}:/usr/bin:/bin:/usr/sbin:/sbin"
        if shutil.which("go", path=path):
            self.skipTest("a Go toolchain is on the system PATH")
        return path


class SourceTests(SourceFixture):
    def test_install_clones_the_source_and_installs_its_tools(self):
        result = self.install("fake-script", "agent-wait")
        self.assertIn(f"source {SOURCE}: cloned", result.stdout)
        self.assertEqual(git("rev-parse", "HEAD", cwd=self.checkout), git("rev-parse", "HEAD", cwd=self.work))
        self.assertEqual((self.home / "bin/fake-script").resolve(),
                         (self.checkout / "tools/fake-script/fake-script").resolve())
        listing = self.skill_dump("list").stdout
        self.assertRegex(listing, rf"fake-script\s+{SOURCE}\s+Fake script from a source")
        self.assertRegex(listing, r"agent-wait\s+skill-dump\s")
        status = self.skill_dump("status").stdout
        self.assertIn(f"{SOURCE}", status)
        self.assertIn(str(self.checkout), status)
        self.assertIn(git("rev-parse", "--short", "HEAD", cwd=self.checkout), status)

    def test_skill_dump_tool_wins_a_name_clash(self):
        result = self.install("agent-wait")
        self.assertIn("tool agent-wait in", result.stderr)
        self.assertEqual((self.home / "bin/agent-wait").resolve(), (ROOT / "tools/agent-wait/agent-wait").resolve())
        self.assertNotIn("Impostor", self.skill_dump("list").stdout)

    def test_skills_and_agent_notes_come_from_the_source(self):
        (self.home / ".claude").mkdir()
        self.skill_dump("install", "--only", "fake-script", "--no-git-hooks")
        for root in (self.home / ".agents/skills", self.home / ".claude/skills"):
            self.assertEqual((root / "fake-skill").resolve(), (self.checkout / "skills/fake-skill").resolve())
            self.assertEqual((root / "pr-babysitter").resolve(), (ROOT / "skills/pr-babysitter").resolve())
        notes = (self.home / ".claude/CLAUDE.md").read_text()
        self.assertIn(f"Read `{self.checkout}/tools/fake-script`.", notes)

    def test_release_base_is_derived_per_source(self):
        env_base = self.env.pop("SKILL_DUMP_RELEASE_BASE_FAKESRC")
        self.install("fake-script")
        git("remote", "set-url", "origin", "git@github.com:example/fake-src.git", cwd=self.checkout)
        self.assertEqual(self.skill_dump("release-base", "fake-coord").stdout.strip(),
                         "https://github.com/example/fake-src/releases/download")
        own = git("remote", "get-url", "origin", cwd=ROOT) if subprocess.run(
            ["git", "remote", "get-url", "origin"], cwd=ROOT, capture_output=True).returncode == 0 else ""
        if "github.com" not in own:
            self.assertEqual(self.skill_dump("release-base", "agent-wait").stdout.strip(),
                             "https://github.com/theontho/skill-dump/releases/download")
        # The per-source override wins over the global one, which covers everything else.
        self.env["SKILL_DUMP_RELEASE_BASE"] = "file:///global"
        self.assertEqual(self.skill_dump("release-base", "agent-wait").stdout.strip(), "file:///global")
        self.assertEqual(self.skill_dump("release-base", "fake-coord").stdout.strip(), "file:///global")
        self.env["SKILL_DUMP_RELEASE_BASE_FAKESRC"] = env_base
        self.assertEqual(self.skill_dump("release-base", "fake-coord").stdout.strip(), env_base)

    def test_update_fast_forwards_the_source(self):
        # A copy of the installer outside any git checkout: update must not pull ROOT.
        installer = self.home / "installer"
        shutil.copytree(ROOT / "bin", installer / "bin")
        (installer / "tools").mkdir()
        self.install("fake-script", installer=installer)
        before = git("rev-parse", "--short", "HEAD", cwd=self.checkout)
        write(self.work / "tools/fake-script/fake-script", "#!/bin/sh\necho fake script v2\n", 0o755)
        git("commit", "-qam", "v2", cwd=self.work)
        git("push", "-q", str(self.origin), "main", cwd=self.work)
        result = self.skill_dump("update", installer=installer)
        after = git("rev-parse", "--short", "HEAD", cwd=self.work)
        self.assertIn(f"source {SOURCE}: updated {before} -> {after}", result.stdout)
        self.assertEqual(subprocess.run([str(self.home / "bin/fake-script")], capture_output=True,
                                        text=True).stdout.strip(), "fake script v2")
        self.assertIn(f"source {SOURCE}: updated", (self.home / "state/skill-dump/last-update").read_text())
        self.assertIn(f"source {SOURCE}: up to date at {after}", self.skill_dump("update", installer=installer).stdout)
        # Local changes in a source checkout stop its pull, like skill-dump's own.
        (self.checkout / "tools/fake-script/fake-script").write_text("#!/bin/sh\necho local\n")
        self.assertIn(f"source {SOURCE}: local changes; not pulling",
                      self.skill_dump("update", installer=installer).stdout)

    def test_unavailable_source_keeps_the_previous_install(self):
        self.install("fake-script")
        manifest = (self.home / "state/skill-dump/manifest").read_text()
        shutil.rmtree(self.checkout)
        shutil.rmtree(self.origin)  # offline: the clone fails
        result = self.install("fake-script")
        self.assertIn("could not clone", result.stderr)
        self.assertTrue((self.home / "bin/fake-script").is_symlink())
        self.assertEqual((self.home / "state/skill-dump/manifest").read_text(), manifest)
        self.assertIn("fake-script ", (self.home / "state/skill-dump/hashes").read_text())

    def test_tools_moved_into_a_source_keep_their_install(self):
        """A computer updating from the layout where the tool lived in skill-dump itself."""
        old = self.home / "old-skill-dump"
        shutil.copytree(ROOT / "bin", old / "bin")
        for tool in ("fake-coord", "fake-script"):
            shutil.copytree(self.work / "tools" / tool, old / "tools" / tool)
        (old / "skills").mkdir()
        empty = self.home / "no-sources.conf"
        empty.write_text("")
        fake_release(self.base, self.tag)
        self.env.update(SKILL_DUMP_SOURCES_CONF=str(empty), SKILL_DUMP_RELEASE_BASE=self.base.as_uri())
        self.install("fake-coord", "fake-script", installer=old)
        self.assertEqual((self.home / "bin/fake-script").resolve(), (old / "tools/fake-script/fake-script").resolve())
        binary = (self.home / "bin/fake-coord").resolve()
        log = self.home / "services.log"
        before = log.read_text() if log.exists() else ""
        # The new layout: the tools are gone from skill-dump and come from the source.
        shutil.rmtree(old / "tools")
        self.env.update(SKILL_DUMP_SOURCES_CONF=str(self.conf))
        result = self.install("fake-coord", "fake-script", installer=old)
        self.assertNotIn("removed", result.stdout)
        self.assertEqual((self.home / "bin/fake-script").resolve(),
                         (self.checkout / "tools/fake-script/fake-script").resolve())
        self.assertEqual((self.home / "bin/fake-coord").resolve(), binary)
        manifest = (self.home / "state/skill-dump/manifest").read_text().splitlines()
        self.assertIn(str(self.home / "bin/fake-script"), manifest)
        after = log.read_text()[len(before):] if log.exists() else ""
        self.assertNotIn("bootout", after)
        self.assertNotIn("disable", after)
        if sys.platform == "darwin":
            self.assertTrue((self.home / "Library/LaunchAgents" / PLIST).exists())
            self.assertIn(str(self.home / "Library/LaunchAgents" / PLIST), manifest)


    @unittest.skipUnless(sys.platform == "linux", "only Linux installs slices")
    def test_slice_installs_without_starting_or_stopping_live_sessions(self):
        for name in ("systemctl", "mise"):
            write(self.tools / name, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$HOME/systemctl.log\"\n", 0o755)
        fake_release(self.base, self.tag)
        self.install("fake-coord")
        unit = self.home / "config/systemd/user/fake.slice"
        self.assertTrue(unit.is_file())
        self.assertTrue((self.home / "bin/fake-coord").exists())
        service = (self.home / "config/systemd/user/fake-coord.service").read_text()
        self.assertIn("from tools/fake-coord/fake-coord.service;", service)
        self.assertIn(f"file://{self.checkout}/tools/fake-coord", service)
        self.skill_dump("uninstall")
        self.assertFalse(unit.exists())
        jobs = (self.home / "systemctl.log").read_text()
        self.assertIn("enable --now --quiet fake-coord.service", jobs)
        self.assertNotIn("fake.slice", jobs)


class InstallTests(unittest.TestCase):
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
            fake_work, fake_origin = make_fake_source(temporary / "fixtures")
            (source / "sources.conf").write_text(f"{SOURCE} {fake_origin.as_uri()}\n")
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
            env = dict(clean_environ(), PATH=f"{fake_bin}{os.pathsep}{os.environ['PATH']}",
                       HOME=str(home), XDG_CONFIG_HOME=str(home / ".config"),
                       XDG_DATA_HOME=str(home / ".local/share"),
                       XDG_STATE_HOME=str(home / ".local/state"),
                       SKILL_DUMP_HOME=str(home / ".local/share/skill-dump"),
                       SKILL_DUMP_BIN_DIR=str(home / ".local/bin"),
                       SKILL_DUMP_REPO=str(temporary / "origin.git"),
                       AGENT_SESSION_STATE_HOME=str(home / ".local/state/copilot-agent-sessions"))

            def run(*command, cwd=source):
                result = subprocess.run(command, cwd=cwd, env=env, text=True,
                                        capture_output=True, timeout=60, check=False)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                return result.stdout

            run("git", "init", "-q", "--initial-branch=main")
            run("git", "add", ".")
            run("git", "commit", "-qm", "Initial installer fixture")
            run("git", "clone", "--bare", "-q", str(source), env["SKILL_DUMP_REPO"])
            run("/bin/bash", str(source / "install.sh"), "--skip", "fake-coord")
            installed = Path(env["SKILL_DUMP_HOME"])
            # Sources are cloned beside the skill-dump checkout.
            checkout = home / ".local/share" / SOURCE
            self.assertTrue((checkout / ".git").is_dir())
            command = home / ".local/bin/skill-dump"
            self.assertTrue(command.is_symlink())
            status = run(str(command), "status")
            self.assertIn("hooks:    reinstall on git pull/checkout", status)
            self.assertIn(str(checkout), status)
            self.assertIn("op-session start", run(str(home / ".local/bin/op-session"), "--help"))
            self.assertIn("sudo-session start", run(str(home / ".local/bin/sudo-session"), "--help"))
            self.assertIn("--owner-pid", run(str(home / ".local/bin/agent-wait"), "--help"))
            self.assertEqual(run(str(home / ".local/bin/fake-script")).strip(), "fake script")
            cleanup = home / ".local/bin/cleanup-worktrees"
            cleanup_python = {
                "linux": "/usr/bin/python3",
                "darwin": shutil.which("python3", path=env["PATH"]),
            }.get(sys.platform)
            if (
                cleanup_python is not None
                and Path(cleanup_python).is_file()
                and (
                    sys.platform == "linux"
                    or all(shutil.which(tool, path=env["PATH"]) for tool in ("lsof", "realpath"))
                )
                and subprocess.run(
                    [
                        cleanup_python,
                        "-I",
                        "-B",
                        "-c",
                        "import sys; sys.exit(sys.version_info < (3, 11))",
                    ],
                    check=False,
                    env=env,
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
                # The source gains a skill as well; only `skill-dump update` pulls sources.
                source_skill = fake_work / f"skills/source-{version}/SKILL.md"
                write(source_skill, f"---\nname: source-{version}\ndescription: Test fixture\n---\n")
                run("git", "add", ".", cwd=fake_work)
                run("git", "commit", "-qm", f"Add {version} source fixture", cwd=fake_work)
                run("git", "push", "-q", str(fake_origin), "main", cwd=fake_work)
                if method == "pull":
                    run("git", "pull", "--ff-only", "-q", cwd=installed)
                else:
                    output = run(str(command), "update")
                    self.assertIn("updated", output)
                    self.assertIn(f"source {SOURCE}: updated", output)
                for root in (home / ".agents/skills", home / ".claude/skills"):
                    self.assertEqual((root / marker.parent.name).resolve(),
                                     installed / marker.parent.relative_to(source))
                    if method == "update":
                        self.assertEqual((root / source_skill.parent.name).resolve(),
                                         checkout / source_skill.parent.relative_to(fake_work))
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
                self.assertIn(f"Read `{checkout}/tools/fake-script`.", text)
            self.assertEqual(run("git", "status", "--porcelain", cwd=installed), "")
            self.assertEqual(run("git", "status", "--porcelain", cwd=checkout), "")


@unittest.skipUnless(sys.platform in ("darwin", "linux"), "release binaries are tested on Linux and macOS")
class ReleaseBinaryTests(SourceFixture):
    """A source tool's release binary: download and verify, fall back, and restart only on a new binary."""

    def binary(self) -> Path:
        return self.home / "bin/fake-coord"

    def stored_hash(self) -> str:
        for line in (self.home / "state/skill-dump/hashes").read_text().splitlines():
            if line.startswith("fake-coord "):
                return line.split()[1]
        return ""

    def test_downloads_verifies_and_links_the_release_binary(self):
        fake_release(self.base, self.tag)
        self.install()
        target = self.binary().resolve()
        self.assertEqual(target, (self.home / "state/skill-dump/bin/fake-coord" / self.tag / "fake-coord").resolve())
        self.assertEqual(subprocess.run([str(self.binary()), "status"], text=True,
                                        capture_output=True).stdout.strip(), "fake fake-coord status")
        unit = self.home / (f"Library/LaunchAgents/{PLIST}" if sys.platform == "darwin"
                            else "config/systemd/user/fake-coord.service")
        if unit.exists():  # Linux without a systemd user session installs no units
            self.assertIn(f"{self.home}/bin/fake-coord", unit.read_text())

    def test_refuses_a_binary_that_does_not_match_its_checksum(self):
        fake_release(self.base, self.tag, checksum="0" * 64)
        result = self.install(path=self.no_go_path())
        self.assertIn("does not match its SHA256SUMS", result.stderr)
        self.assertIn("skipping fake-coord (no release binary", result.stdout)
        self.assertFalse(self.binary().exists())

    def test_keeps_the_last_binary_until_its_release_is_published(self):
        fake_release(self.base, self.tag)
        self.install()
        first = self.stored_hash()
        old = self.binary().resolve()
        # A new source whose release CI has not published yet, and no Go here.
        old_tag = self.tag
        cached = self.home / "state/skill-dump/bin/fake-coord"
        (cached / old_tag).rename(cached / "fake-coord-0000000000000000")
        (self.home / "state/skill-dump/release-bins").write_text("fake-coord/fake-coord fake-coord-0000000000000000\n")
        shutil.rmtree(self.base)
        result = self.install(path=self.no_go_path())
        self.assertIn("not published yet; keeping fake-coord-0000000000000000", result.stderr)
        self.assertEqual(self.binary().resolve().name, "fake-coord")
        self.assertEqual(self.binary().resolve().parent.name, "fake-coord-0000000000000000")
        self.assertNotEqual(old, self.binary().resolve())
        kept = self.stored_hash()
        self.assertNotEqual(kept, "")
        # The release appears: the new binary is linked and the hash changes (a restart).
        fake_release(self.base, self.tag)
        self.install(path=self.no_go_path())
        self.assertEqual(self.binary().resolve().parent.name, old_tag)
        self.assertNotEqual(self.stored_hash(), kept)
        self.assertEqual(self.stored_hash(), first)

    def test_same_binary_records_the_same_hash(self):
        fake_release(self.base, self.tag)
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
        fake_release(self.base, self.tag)
        result = self.install()
        self.assertIn("reloaded com.example.fake-coord", result.stdout + result.stderr)
        self.assertNotIn("could not load", result.stdout + result.stderr)
        self.assertEqual((self.home / "services.log").read_text().count("bootstrap"), 3)

    @unittest.skipUnless(sys.platform == "darwin", "launchd")
    def test_restarts_user_owned_system_launchdaemon_when_gui_bootstrap_fails(self):
        # Headless Macs disable the LaunchAgent and run a system LaunchDaemon as the user.
        victim = subprocess.Popen(["sleep", "60"])
        try:
            user = subprocess.check_output(["id", "-un"], text=True).strip()
            fake = self.tools / "launchctl"
            fake.write_text(
                "#!/bin/sh\n"
                "printf '%s\\n' \"launchctl $*\" >> \"$HOME/services.log\"\n"
                "case \"$1\" in\n"
                "  bootstrap) exit 5 ;;\n"
                "  print)\n"
                f"    printf '\\tstate = running\\n\\tusername = {user}\\n\\tpid = {victim.pid}\\n'\n"
                "    exit 0 ;;\n"
                "esac\n"
                "exit 0\n"
            )
            fake_release(self.base, self.tag)
            result = self.install()
            out = result.stdout + result.stderr
            self.assertIn(f"restarted system/com.example.fake-coord (pid {victim.pid})", out)
            self.assertNotIn("could not load", out)
            victim.wait(timeout=5)
            self.assertNotEqual(victim.returncode, 0)
        finally:
            if victim.poll() is None:
                victim.kill()
                victim.wait()

    def test_without_release_or_previous_binary_the_tool_is_skipped(self):
        result = self.install(path=self.no_go_path())
        self.assertIn(f"skipping fake-coord (no release binary for {self.tag} and no Go toolchain)", result.stdout)
        self.assertFalse(self.binary().exists())

    @unittest.skipUnless(shutil.which("go"), "needs a Go toolchain")
    def test_builds_with_go_when_no_release_exists(self):
        result = self.install()
        self.assertIn("with go", result.stdout)
        self.assertTrue(os.access(self.binary().resolve(), os.X_OK))
        self.assertEqual(self.binary().resolve().parent.name, self.tag)
        self.assertIn("built fake-coord", subprocess.run([str(self.binary())], text=True,
                                                         capture_output=True).stdout)

    def test_source_hash_covers_go_sources_but_not_tests_or_docs(self):
        copy = self.home / "hash-source"
        shutil.copytree(self.work / "tools/fake-coord", copy / "tools/fake-coord")

        def tag() -> str:
            return self.skill_dump("release-tag", "fake-coord", checkout=copy).stdout.strip()

        original = tag()
        self.assertEqual(original, self.tag)
        self.assertRegex(original, r"^fake-coord-[0-9a-f]{16}$")
        (copy / "tools/fake-coord/README.md").write_text("changed\n")
        (copy / "tools/fake-coord/extra_test.go").write_text("package main\n")
        self.assertEqual(tag(), original)
        source = copy / "tools/fake-coord/main.go"
        source.write_text(source.read_text().replace("\n", "\r\n"))
        self.assertEqual(tag(), original, "CRLF checkouts must hash the same")
        (copy / "tools/fake-coord/extra.go").write_text("package main\n")
        self.assertNotEqual(tag(), original)

    def test_release_aliases_link_to_same_multicall_binary(self):
        conf = self.work / "tools/fake-coord/tool.conf"
        conf.write_text(conf.read_text() + 'RELEASE_ALIASES="fake-alias=fake-coord"\n')
        git("add", "tools/fake-coord/tool.conf", cwd=self.work)
        git("commit", "-qm", "Add RELEASE_ALIASES", cwd=self.work)
        git("push", "-q", str(self.origin), "main", cwd=self.work)
        fake_release(self.base, self.tag)
        self.install()
        alias_path = self.home / "bin/fake-alias"
        self.assertTrue(alias_path.is_symlink())
        self.assertEqual(alias_path.resolve(), self.binary().resolve())
        manifest = (self.home / "state/skill-dump/manifest").read_text()
        self.assertIn(str(alias_path), manifest)

        # Falling back to a kept pre-multicall release dir that has a dedicated
        # binary for the alias must link that dedicated binary instead of target.
        cached_dir = self.home / "state/skill-dump/bin/fake-coord" / self.tag
        old_dir = self.home / "state/skill-dump/bin/fake-coord/fake-coord-0000000000000001"
        cached_dir.rename(old_dir)
        write(old_dir / "fake-alias", "#!/bin/sh\necho old dedicated alias\n", 0o755)
        (self.home / "state/skill-dump/release-bins").write_text("fake-coord/fake-coord fake-coord-0000000000000001\n")
        shutil.rmtree(self.base)
        self.install(path=self.no_go_path())
        self.assertEqual(alias_path.resolve(), (old_dir / "fake-alias").resolve())

    @unittest.skipUnless(sys.platform == "darwin", "macOS launchd test")
    def test_background_plist_loads_into_user_domain(self):
        bg_plist = "com.example.fake-bg.plist"
        write(self.work / "tools/fake-coord" / bg_plist, (
            '<?xml version="1.0" encoding="UTF-8"?>\n<plist version="1.0">\n<dict>\n'
            '  <key>Label</key><string>com.example.fake-bg</string>\n'
            '  <key>LimitLoadToSessionType</key><string>Background</string>\n'
            '  <key>ProgramArguments</key><array><string>{{BIN_DIR}}/fake-coord</string></array>\n'
            '</dict>\n</plist>\n'
        ))
        conf = self.work / "tools/fake-coord/tool.conf"
        conf.write_text(conf.read_text().replace(f'PLISTS="{PLIST}"', f'PLISTS="{PLIST} {bg_plist}"'))
        git("add", ".", cwd=self.work)
        git("commit", "-qm", "Add Background plist", cwd=self.work)
        git("push", "-q", str(self.origin), "main", cwd=self.work)
        fake_release(self.base, self.tag)
        self.install()
        calls = (self.home / "services.log").read_text()
        self.assertIn(f"launchctl bootstrap user/{os.getuid()}", calls)

    def test_windows_arm64_platform_and_pe_arch_detection(self):
        # Extract go_platform and windows_pe_arch from bin/skill-dump and verify
        # MSYS2 x64-under-Prism ARM64 detection plus PE machine header parsing.
        script = (ROOT / "bin/skill-dump").read_text()
        start = script.index("go_platform() {")
        end = script.index("\ngithub_slug() {")
        funcs = script[start:end]

        with tempfile.TemporaryDirectory() as tmp:
            tdir = Path(tmp)
            fake_bin = tdir / "bin"
            fake_bin.mkdir()
            write(fake_bin / "uname", (
                "#!/bin/sh\n"
                'if [ "${1:-}" = "-s" ]; then echo "$FAKE_UNAME_S"; else echo "$FAKE_UNAME_M"; fi\n'
            ), 0o755)

            def probe(uname_s: str, uname_m: str, pa: str = "AMD64", paw6432: str = "") -> str:
                env = os.environ.copy()
                env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"
                env["FAKE_UNAME_S"] = uname_s
                env["FAKE_UNAME_M"] = uname_m
                env["PROCESSOR_ARCHITECTURE"] = pa
                env["PROCESSOR_ARCHITEW6432"] = paw6432
                cmd = f'{funcs}\nOS_NAME=Windows\ngo_platform && echo "$GOOS_NAME/$GOARCH_NAME"\n'
                res = subprocess.run(["bash", "-c", cmd], env=env, capture_output=True, text=True, check=True)
                return res.stdout.strip()

            self.assertEqual(probe("MINGW64_NT-10.0-28000-ARM64", "x86_64", "AMD64"), "windows/arm64")
            self.assertEqual(probe("MINGW64_NT-10.0-26300", "x86_64", "AMD64"), "windows/amd64")
            self.assertEqual(probe("MINGW64_NT-10.0-28000", "x86_64", "AMD64", "ARM64"), "windows/arm64")

            def make_pe(path: Path, machine: int) -> None:
                buf = bytearray(0x90)
                buf[0:2] = b"MZ"
                buf[0x3C:0x40] = (0x80).to_bytes(4, "little")
                buf[0x80:0x84] = b"PE\x00\x00"
                buf[0x84:0x86] = machine.to_bytes(2, "little")
                path.write_bytes(bytes(buf))

            pe_x64 = tdir / "x64.exe"
            pe_arm = tdir / "arm64.exe"
            make_pe(pe_x64, 0x8664)
            make_pe(pe_arm, 0xAA64)
            res = subprocess.run(
                ["bash", "-c", f'{funcs}\necho "$(windows_pe_arch "{pe_x64}") $(windows_pe_arch "{pe_arm}")"\n'],
                capture_output=True, text=True, check=True,
            )
            self.assertEqual(res.stdout.strip(), "amd64 arm64")


if __name__ == "__main__":
    unittest.main()
