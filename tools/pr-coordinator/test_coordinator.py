"""Exercise the CLI, migration and train against isolated config, Git and gh."""

import fcntl
import json
import os
import re
import shutil
import subprocess
import sys
import time
import unittest
from contextlib import ExitStack
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any
from unittest import mock
from uuid import uuid4

from runtime import Project
from train import only_cancelled_jobs

TOOL = Path(__file__).resolve().parent
OUT = TOOL.parents[1] / "out"


class ProjectCLI(unittest.TestCase):
    def setUp(self):
        self.root = OUT / f"pr-coord-test-{uuid4().hex}"
        self.root.mkdir(parents=True)
        self.addCleanup(shutil.rmtree, self.root)
        self.data = self.root / "state"
        self.checkout = self.root / "checkout"
        self.config = self.root / "project.toml"
        self.config.write_text(f"""
[github]
repo = "example/gadgets"
owner = "owner"
tracked_authors = ["example-bot"]
base_branch = "trunk"
[paths]
checkout = {json.dumps(str(self.checkout))}
worktree_root = {json.dumps(str(self.root))}
[lane]
generated = ['generated\\.txt']
[landing]
quick_tests = ["tests/removed.py"]
quick_gate = ["{sys.executable}", "-c", "raise SystemExit(90)"]
""")
        self.env = {
            **os.environ,
            "XDG_STATE_HOME": str(self.root / "xdg"),
            "XDG_CONFIG_HOME": str(self.root / "settings"),
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": os.devnull,
        }

    def argv(self, *args):
        return [
            sys.executable,
            str(TOOL / "pr-coord"),
            "--project",
            "gadgets",
            "--config",
            str(self.config),
            "--data-dir",
            str(self.data),
            *args,
        ]

    def command(self, *args, check=True, timeout=None):
        return subprocess.run(
            self.argv(*args),
            cwd=self.root,
            env=self.env,
            capture_output=True,
            text=True,
            check=check,
            timeout=timeout,
        )

    def background(self, *args):
        process = subprocess.Popen(
            self.argv(*args),
            cwd=self.root,
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

        def stop():
            if process.poll() is None:
                process.terminate()
            process.communicate(timeout=15)

        self.addCleanup(stop)
        return process

    def fake_gh(self, body="exit 0\n"):
        fake_gh = self.root / "gh"
        fake_gh.write_text(f"#!/bin/sh\n{body}")
        fake_gh.chmod(0o755)
        self.env["PATH"] = f"{self.root}{os.pathsep}{self.env['PATH']}"

    def wait_until(self, predicate):
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if predicate():
                return
            time.sleep(0.02)
        self.fail("background operation did not become ready")

    def test_config_selection_and_data_override(self):
        config = Project(
            "gadgets", config_file=self.config, data_dir=self.data, required=True
        )
        self.assertEqual(config.base_ref, "origin/trunk")
        self.assertEqual(config.authors, {"owner", "example-bot"})
        self.assertTrue(config.generated.fullmatch("generated.txt"))
        self.assertFalse(config.generated.fullmatch("other/generated.txt"))
        self.assertEqual(config.worktree(3).parent, self.root)
        self.assertEqual(
            json.loads(self.command("status").stdout)["data"], str(self.data)
        )
        with self.assertRaisesRegex(ValueError, "invalid project name"):
            Project("../gadgets")

    def test_migration_preserves_existing_state_and_does_not_import_scripts_or_locks(
        self,
    ):
        old = self.root / "old"
        (old / "locks").mkdir(parents=True)
        (old / "tests_inventory_runs").mkdir()
        for path, contents in {
            "state.json": '{"old": true}',
            "questions.json": "[]",
            "dashboard.py": "not data",
            "events_known.txt": "assigned check\n",
            "tests_inventory_runs/42-1.json": "[]",
            "locks/lane.lock": "",
            "locks/hold": "",
        }.items():
            (old / path).write_text(contents)
        (old / "train.json").symlink_to(self.config)
        self.data.mkdir()
        (self.data / "state.json").write_text('{"keep": true}')
        self.command("migrate", "--from", str(old))
        self.command("migrate", "--from", str(old))
        self.assertEqual(
            json.loads((self.data / "state.json").read_text()), {"keep": True}
        )
        self.assertTrue((self.data / "locks/hold").exists())
        self.assertTrue((self.data / "tests_inventory_runs/42-1.json").exists())
        self.assertEqual(
            json.loads((self.data / "events_known.json").read_text()),
            ["assigned check"],
        )
        for path in ("train.json", "dashboard.py", "locks/lane.lock"):
            self.assertFalse((self.data / path).exists(), path)

    def test_agent_and_owner_questions_are_independent(self):
        self.command(
            "ask",
            "agent question",
            "--pr",
            "#5",
            "--machine",
            "worker",
            "--default",
            "continue elsewhere",
            "--blocks",
            "publishing the release",
            timeout=5,
        )
        question = json.loads(self.command("agent-questions").stdout)[0]
        self.assertEqual(question["default"], "continue elsewhere")
        self.assertEqual(question["blocks"], "publishing the release")
        self.assertFalse(question.get("answer"))
        self.assertTrue(question["asked"])
        id_ = question["id"]
        self.command("answer", id_, "resolved")
        self.command("ask", "--owner", "owner question")
        self.command("answer", "1", "yes")
        self.assertEqual(
            json.loads((self.data / "questions.json").read_text())[0]["answer"], "yes"
        )
        self.assertEqual(
            json.loads((self.data / "agent_questions.json").read_text())[0]["answer"],
            "resolved",
        )
        self.command("agent-questions", id_, "updated")
        self.assertEqual(
            json.loads(self.command("agent-questions").stdout)[0]["answer"], "updated"
        )
        unknown = self.command("answer", "missing", "no", check=False)
        self.assertNotEqual(unknown.returncode, 0)
        self.assertIn("unknown question missing", unknown.stderr)

    def test_lifecycle_clears_stale_agent_questions_without_touching_live_ones(self):
        self.command("status")
        (self.data / "state.json").write_text(
            json.dumps({"prs": [{"number": n} for n in (1, 2, 3)]})
        )
        timeline = {"nodes": [], "pageInfo": {"hasNextPage": False}}
        closed_at = "2024-01-02T00:00:00Z"
        graphql = {
            "data": {
                "repository": {
                    f"p{n}": {
                        "state": state,
                        "closedAt": closed_at if state != "OPEN" else None,
                        "mergedAt": closed_at if state == "MERGED" else None,
                        "createdAt": "2024-01-01T00:00:00Z",
                        "headRefName": "fixture",
                        "headRefOid": "fixture-head",
                        "isDraft": False,
                        "title": f"Fixture PR {n}",
                        "timelineItems": timeline,
                    }
                    for n, state in ((1, "MERGED"), (2, "CLOSED"), (3, "OPEN"))
                }
            }
        }
        self.fake_gh(
            f"""case "$*" in
*graphql*) printf '%s\\n' '{json.dumps(graphql)}' ;;
*actions/runs*) printf '%s\\n' '[{{"workflow_runs":[]}}]' ;;
*check-runs*) printf '%s\\n' '[{{"check_runs":[]}}]' ;;
*statuses*) printf '%s\\n' '[[]]' ;;
*) exit 1 ;;
esac"""
        )
        agent = self.data / "agent_questions.json"
        owner = self.data / "questions.json"
        rows = [
            {"id": "merged", "pr": "#1"},
            {"id": "closed", "pr": "2"},
            {"id": "train-3-1", "pr": "#3"},
            {"id": "train-4-1", "pr": "#4"},
            {"id": "train-3-2", "pr": "#3"},
            {"id": "live", "pr": "#3"},
            {"id": "unknown", "pr": "#99"},
            {"id": "unscoped", "pr": ""},
            {"id": "already-answered", "pr": "#1", "answer": "manual answer"},
        ]
        agent.write_text(json.dumps(rows))
        owner.write_text(json.dumps([{"id": 1, "pr": "#1"}]))

        collected = self.command("lifecycle", check=False)
        self.assertEqual(collected.returncode, 0, collected.stderr)
        results = json.loads(agent.read_text())
        self.assertFalse(
            json.loads((self.data / "lifecycle.json").read_text())["warnings"]
        )
        for row, reason in zip(
            results, ("PR #1 merged", "PR #2 closed", "superseded"), strict=False
        ):
            self.assertTrue(row["answer"].startswith("(coordinator) auto-resolved: "))
            self.assertIn(reason, row["answer"])
            self.assertTrue(row["answered_at"])
        self.assertEqual(results[3:], rows[3:])
        self.assertEqual(json.loads(owner.read_text()), [{"id": 1, "pr": "#1"}])
        self.command("lifecycle")
        self.assertEqual(json.loads(agent.read_text()), results)

    def test_nearest_tests_uses_the_worktree_and_relays_selector_errors(self):
        missing = self.command("nearest-tests", "file.py", check=False)
        self.assertNotEqual(missing.returncode, 0)
        self.assertIn("tests.nearest_command", missing.stderr)

        worktree = self.root / "implementer"
        nested = worktree / "src"
        nested.mkdir(parents=True)
        subprocess.run(["git", "init", "-q", str(worktree)], check=True)
        (worktree / "selector.py").write_text(
            "import json, sys\n"
            "if 'broken' in sys.argv[1:]: raise SystemExit(4)\n"
            "print(json.dumps(sys.argv[1:]))\n"
        )
        with self.config.open("a") as config:
            config.write(
                f"\n[tests]\nnearest_command = "
                f"{json.dumps([sys.executable, 'selector.py'])}\n"
            )
        for paths, code in (
            (["src/with spaces.py", "src/gone.py"], 0),
            (["broken"], 4),
        ):
            run = subprocess.run(
                self.argv("nearest-tests", *paths),
                cwd=nested,
                env=self.env,
                capture_output=True,
                text=True,
                timeout=5,
            )
            self.assertEqual(run.returncode, code, run.stderr)
            if code == 0:
                self.assertEqual(json.loads(run.stdout), paths)

    def test_review_rounds_ignore_duplicate_heads_and_escalate_once(self):
        from dashboard import review_panel
        from lifecycle_model import review_rounds, weekly_reviews

        def review(
            head, *, login="copilot-pull-request-reviewer[bot]", state="COMMENTED"
        ):
            return {
                "__typename": "PullRequestReview",
                "commit": {"oid": head},
                "author": {"login": login},
                "state": state,
                "submittedAt": "2026-11-24T10:00:00Z" if state != "PENDING" else None,
            }

        timeline = [
            review("a"),
            review("b"),
            review("a"),
            review("c", login="human-copilot-fan"),
            review("c", state="PENDING"),
        ]
        pattern = re.compile(r"copilot-pull-request-reviewer\[bot\]")
        self.data.mkdir()
        self.fake_gh()

        def collect(closed=False):
            count = review_rounds(timeline, pattern)
            rows = [{"pr": 26, "rounds": count, "merged": None}]
            if closed:
                rows.append({"pr": 28, "rounds": count, "merged": 1000000})
            (self.data / "lifecycle.json").write_text(
                json.dumps({"review_rounds": rows})
            )
            self.command("event-collect", "--once", timeout=5)
            return json.loads((self.data / "events_journal.json").read_text())["events"]

        self.assertEqual(collect(), [])
        timeline.append(review("c"))
        entries = collect(closed=True)
        self.assertEqual(len(entries), 1)
        self.assertIn("PR #26 has 3 Copilot review rounds", entries[0]["message"])
        timeline.append(review("d"))
        self.assertEqual(collect(), entries)
        weekly = weekly_reviews(
            [
                {"merged": 1000000, "rounds": review_rounds(timeline, pattern)},
                {"merged": 999999, "rounds": 0},
                {"merged": 100000, "rounds": 9},
                {"merged": None, "rounds": 9},
            ],
            1000000,
        )
        panel = review_panel(
            {
                "weekly_reviews": weekly,
                "review_rounds": [{"pr": 26, "rounds": 4, "merged": None}],
            }
        )
        self.assertIn("p90 4 rounds; 1/2 (50%)", panel)
        self.assertIn("PR #26</a>: 4 Copilot review rounds", panel)

    def test_dashboard_keeps_question_line_breaks(self):
        import dashboard

        questions = self.root / "rendered-questions.json"
        questions.write_text(
            json.dumps(
                [
                    {
                        "id": 1,
                        "question": "Intro\n- #1 <go>\n- #2 hold",
                        "default": "hold",
                        "asked": "2026-11-24T10:00:00Z",
                        "blocks": "<release>",
                    },
                    {"id": 2, "question": "Done?\nyes", "answer": "ok\nthanks"},
                ]
            )
        )
        with (
            mock.patch.object(dashboard, "QUESTIONS", questions),
            mock.patch.object(dashboard, "STATE", self.root / "missing-state.json"),
            mock.patch.object(dashboard.time, "time", return_value=1795518000),
        ):
            html = dashboard.page()
        self.assertIn("<div class=qtext>Intro\n- #1 &lt;go&gt;\n- #2 hold</div>", html)
        self.assertIn("Open 1h 0m", html)
        self.assertIn("Blocks: &lt;release&gt;", html)
        self.assertIn("<div class=qtext>Done?\nyes</div>", html)
        self.assertIn("white-space:pre-wrap", html)
        # An answer being typed must survive the periodic refresh.
        self.assertNotIn("http-equiv=refresh", html)
        self.assertIn("localStorage", html)
        self.assertIn("document.activeElement", html)

    def test_run_records_events_without_waiters_and_cursors_survive_restarts(self):
        import dashboard

        self.fake_gh()
        self.checkout.mkdir()
        self.env["GIT_CEILING_DIRECTORIES"] = str(self.root)
        with self.config.open("a") as config:
            config.write("\n[events]\ninterval = 1\n")
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        service = self.background("run", "--port", "0")

        def page():
            with mock.patch.object(dashboard, "P", project):
                return dashboard.page()

        def take(*args):
            result = self.command("events", "--wait", "--json", *args, timeout=5)
            return json.loads(result.stdout)

        self.command("ask", "first <alert>", "--machine", "worker")
        self.wait_until(lambda: "first &lt;alert&gt;" in page())
        self.assertIn("last consumed never · 1 pending", page())
        first = take()
        self.assertEqual(len(first), 1)
        self.assertIn("first <alert>", first[0]["message"])
        self.assertRegex(page(), r"last consumed \d{4}-\d{2}-\d{2}T[^<]+ · 0 pending")

        waiter = self.background("events", "--wait")

        def waiting():
            lock = self.data / "locks/events-wait-supervisor.lock"
            try:
                with lock.open() as file:
                    fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return True
            except FileNotFoundError:
                pass
            return False

        self.wait_until(waiting)
        duplicate = self.command("events", "--wait", check=False, timeout=5)
        self.assertNotEqual(duplicate.returncode, 0)
        self.assertIn("already has a waiter", duplicate.stderr)
        self.assertEqual(duplicate.stdout, "")
        waiter.kill()
        self.assertEqual(waiter.communicate(timeout=5)[0], "")
        service.terminate()
        service.communicate(timeout=15)

        self.command("ask", "second alert", "--machine", "worker")
        self.background("run", "--port", "0")
        second = take()
        self.assertEqual(len(second), 1)
        self.assertIn("second alert", second[0]["message"])
        self.assertNotEqual(first[0]["id"], second[0]["id"])
        self.assertEqual(take("--consumer", "audit"), first + second)

    def test_event_cutover_keeps_legacy_seen_and_known_checks_and_retries_failed_output(self):
        self.fake_gh(
            """case "$2" in
  repos/example/gadgets/commits/trunk) printf 'sha\\n' ;;
  *check-runs*) printf 'already seen\\tURL\\nknown check\\tURL\\nnew check\\tURL\\n' ;;
esac
"""
        )
        self.data.mkdir()
        seen = self.data / "events_seen.json"
        known = self.data / "events_known.json"
        seen.write_text('["main:sha:already seen"]')
        known.write_text('["known check"]')
        self.command("agent", "supervisor", "heartbeat")
        self.command("event-collect", "--once")
        # With no reader, writing the batch must fail without consuming it.
        reader, writer = os.pipe()
        os.close(reader)
        with os.fdopen(writer, "w") as output, subprocess.Popen(
            self.argv("events", "--wait"),
            cwd=self.root,
            env=self.env,
            stdout=output,
            stderr=subprocess.PIPE,
        ) as process:
            self.assertNotEqual(process.wait(timeout=5), 0)
            assert process.stderr is not None
            self.assertIn(b"Broken pipe", process.stderr.read())

        result = self.command("events", "1", timeout=5)
        self.assertIn("'new check'", result.stdout)
        self.assertNotIn("'known check'", result.stdout)
        self.assertNotIn("'already seen'", result.stdout)
        self.assertEqual(json.loads(seen.read_text()), ["main:sha:already seen"])
        self.assertEqual(json.loads(known.read_text()), ["known check"])

    def age_supervisor_heartbeat(self, *, minutes):
        path = self.data / "events_journal.json"
        journal = json.loads(path.read_text())
        journal["supervisor"]["last_heartbeat"] = (
            datetime.now(UTC) - timedelta(minutes=minutes)
        ).isoformat(timespec="seconds")
        path.write_text(json.dumps(journal))

    def test_supervisor_idle_waiter_and_dashboard_alert_once_until_heartbeat(self):
        import dashboard

        self.checkout.mkdir()
        self.env["GIT_CEILING_DIRECTORIES"] = str(self.root)
        with self.config.open("a") as config:
            config.write("""
[events]
interval = 1
supervisor_idle_minutes = 1
queue_search = "label:efficiency"
[hosts.worker]
display = "Worker"
process_probe = "printf 'load\\\\n'"
""")
        self.fake_gh("""
if [ "$1" = issue ]; then
  case " $* " in
    *' --repo example/gadgets '*' --search label:efficiency '*)
      printf '[{"number":42,"state":"OPEN","labels":[]}]\\n' ;;
    *) exit 1 ;;
  esac
fi
""")
        self.command("agent", "supervisor", "heartbeat")
        self.age_supervisor_heartbeat(minutes=2)
        self.command("hosts")
        self.background("run", "--port", "0")
        (alert,) = json.loads(
            self.command("events", "--wait", "--json", timeout=10).stdout
        )
        self.assertIn("SUPERVISOR-IDLE:", alert["message"])
        self.assertIn("Worker", alert["message"])
        self.assertIn("#42", alert["message"])

        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        with mock.patch.object(dashboard, "P", project):
            self.assertIn("SUPERVISOR-IDLE:", dashboard.events_panel())
        # Reading the alert isn't a heartbeat; intervening batches have no repeat.
        self.command("ask", "another event", "--machine", "worker")
        (other,) = json.loads(
            self.command("events", "--wait", "--json", timeout=10).stdout
        )
        self.assertIn("another event", other["message"])

    def test_supervisor_idle_requires_threshold_reachable_capacity_and_eligible_issue(
        self,
    ):
        from runtime import save

        self.idle_project()
        self.command("agent", "supervisor", "heartbeat")
        state = {
            "hosts_observed_at": time.time(),
            "hosts": {"worker": {"reachable": True}},
        }
        save(self.data / "state.json", state)
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":42,"state":"OPEN","labels":[]}]\\n'
fi
""")

        def collect_messages():
            self.command("event-collect", "--once")
            return [
                row["message"]
                for row in json.loads((self.data / "events_journal.json").read_text())[
                    "events"
                ]
            ]

        self.age_supervisor_heartbeat(minutes=29)
        self.assertEqual(collect_messages(), [])
        self.age_supervisor_heartbeat(minutes=30)
        state["hosts"]["worker"]["leases"] = [{"state": "held"}]
        save(self.data / "state.json", state)
        self.assertEqual(collect_messages(), [])
        state["hosts"]["worker"]["leases"] = []
        state["hosts"]["worker"]["reachable"] = False
        save(self.data / "state.json", state)
        self.assertEqual(collect_messages(), [])
        state["hosts"]["worker"]["reachable"] = True
        save(self.data / "state.json", state)
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":1,"state":"OPEN","labels":[{"name":"check-later"}]},
    {"number":2,"state":"OPEN","labels":[{"name":"research-done"}]},
    {"number":3,"state":"OPEN","labels":[{"name":"hands-off"}]},
    {"number":4,"state":"OPEN","labels":[{"name":"Machine-Other"}]},
    {"number":5,"state":"CLOSED","labels":[]}]\\n'
fi
""")
        self.assertEqual(collect_messages(), [])
        self.fake_gh("exit 1\n")
        self.assertEqual(collect_messages(), [])
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":42,"state":"OPEN","labels":[]}]\\n'
fi
""")
        self.assertIn("#42", collect_messages()[0])
        self.command("agent", "supervisor", "heartbeat")
        self.assertEqual(len(collect_messages()), 1)
        self.age_supervisor_heartbeat(minutes=31)
        self.assertEqual(len(collect_messages()), 2)

    def test_supervisor_idle_skips_foreign_and_unknown_creator_only_issues(self):
        from runtime import save

        self.idle_project()
        self.command("agent", "supervisor", "heartbeat")
        self.age_supervisor_heartbeat(minutes=30)
        save(
            self.data / "state.json",
            {
                "hosts_observed_at": time.time(),
                "hosts": {"worker": {"reachable": True}},
            },
        )
        user_calls = self.root / "user-calls"

        def collect_messages():
            self.command("event-collect", "--once")
            return [
                row["message"]
                for row in json.loads((self.data / "events_journal.json").read_text())[
                    "events"
                ]
            ]

        # Foreign author, missing author, and parked own-author issues are all skipped,
        # and `gh api user --jq .login` is queried only once per process.
        self.fake_gh(f"""
if [ "$1" = issue ]; then
  case " $* " in
    *' --json number,state,labels,author '*)
      printf '[{{"number":1,"state":"OPEN","labels":[{{"name":"creator-only"}}],"author":{{"login":"someone-else"}}}},
        {{"number":2,"state":"OPEN","labels":[{{"name":"Creator-Only"}}],"author":null}},
        {{"number":3,"state":"OPEN","labels":[{{"name":"creator-only"}},{{"name":"check-later"}}],"author":{{"login":"me"}}}}]\\n' ;;
    *) exit 1 ;;
  esac
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'x\\n' >> {json.dumps(str(user_calls))}
  printf 'me\\n'
fi
""")
        self.assertEqual(collect_messages(), [])
        self.assertEqual(user_calls.read_text().splitlines(), ["x"])

        # Unknown signed-in login fails safe and skips creator-only issues.
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}}]\\n'
elif [ "$1" = api ] && [ "$2" = user ]; then
  exit 1
fi
""")
        self.assertEqual(collect_messages(), [])

        # Unknown login skips creator-only issues without hiding later normal issues.
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":10,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"me"}},
    {"number":11,"state":"OPEN","labels":[],"author":{"login":"someone-else"}}]\\n'
elif [ "$1" = api ] && [ "$2" = user ]; then
  exit 1
fi
""")
        messages = collect_messages()
        self.assertEqual(len(messages), 1)
        self.assertIn("#11", messages[0])

        # Own signed-in login (case-insensitive) makes a creator-only issue eligible.
        self.command("agent", "supervisor", "heartbeat")
        self.age_supervisor_heartbeat(minutes=31)
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":12,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}},
    {"number":13,"state":"OPEN","labels":[{"name":"Creator-Only"}],"author":{"login":"Me"}}]\\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\\n'
fi
""")
        messages = collect_messages()
        self.assertEqual(len(messages), 2)
        self.assertIn("#13", messages[1])

    def test_supervisor_idle_respects_configured_creator_only_label(self):
        from runtime import save

        self.idle_project()
        with self.config.open("a") as config:
            config.write('\n[labels]\ncreator_only = "author-only"\n')
        self.command("agent", "supervisor", "heartbeat")
        self.age_supervisor_heartbeat(minutes=30)
        save(
            self.data / "state.json",
            {
                "hosts_observed_at": time.time(),
                "hosts": {"worker": {"reachable": True}},
            },
        )

        def collect_messages():
            self.command("event-collect", "--once")
            return [
                row["message"]
                for row in json.loads((self.data / "events_journal.json").read_text())[
                    "events"
                ]
            ]

        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":21,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"other"}}]\\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\\n'
fi
""")
        self.assertEqual(collect_messages(), [])

        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":22,"state":"OPEN","labels":[{"name":"author-only"}],"author":{"login":"me"}}]\\n'
elif [ "$1" = api ] && [ "$2" = user ] && [ "$3" = --jq ] && [ "$4" = .login ]; then
  printf 'me\\n'
fi
""")
        messages = collect_messages()
        self.assertEqual(len(messages), 1)
        self.assertIn("#22", messages[0])

        self.command("agent", "supervisor", "heartbeat")
        self.age_supervisor_heartbeat(minutes=31)
        self.fake_gh("""
if [ "$1" = issue ]; then
  printf '[{"number":23,"state":"OPEN","labels":[{"name":"creator-only"}],"author":{"login":"other"}}]\\n'
fi
""")
        messages = collect_messages()
        self.assertEqual(len(messages), 2)
        self.assertIn("#23", messages[1])

        bad_config = self.root / "bad-creator-only.toml"
        bad_config.write_text(
            '[github]\nrepo = "example/gadgets"\nowner = "owner"\n'
            "[labels]\ncreator_only = 42\n"
        )
        with self.assertRaisesRegex(ValueError, "invalid labels.creator_only"):
            Project("gadgets", config_file=bad_config, data_dir=self.data)

    def test_owner_resume_records_long_gap_without_reading_chat(self):
        import dashboard

        self.command("agent", "supervisor", "heartbeat", "--owner-resume")
        self.age_supervisor_heartbeat(minutes=31)
        self.command("agent", "supervisor", "heartbeat", "--owner-resume")
        self.command("agent", "supervisor", "heartbeat", "--owner-resume")
        (incident,) = json.loads(
            self.command("events", "--wait", "--json", timeout=5).stdout
        )
        self.assertIn("OWNER-RESUME:", incident["message"])
        self.assertIn("31 min", incident["message"])
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        with mock.patch.object(dashboard, "P", project):
            self.assertIn("Owner-resume incidents: 1", dashboard.events_panel())

    def test_event_wait_collects_if_the_service_watcher_is_missing(self):
        self.fake_gh()
        self.command("ask", "handoff without a watcher", "--machine", "worker")
        result = self.command("events", "--wait", "--json", timeout=5)
        self.assertIn("no collector is running", result.stderr)
        self.assertIn(
            "handoff without a watcher", json.loads(result.stdout)[0]["message"]
        )

    def idle_project(self, *, threshold_override=None):
        with self.config.open("a") as config:
            config.write("""
[hosts.worker]
display = "Worker display"
ssh = "worker-alias"
[hosts.dedicated]
idle_alert = false
""")
            if threshold_override is not None:
                config.write(f"\n[events]\nidle_minutes = {threshold_override}\n")
        return Project("gadgets", config_file=self.config, data_dir=self.data)

    def test_azure_budget_advises_from_current_credit_without_network(self):
        import azure_budget
        import dashboard
        from events import idle_hosts

        with self.config.open("a") as config:
            config.write("""
[azure_budget]
subscription = "00000000-0000-0000-0000-000000000001"
monthly_credit_usd = 150
expected_burn_usd_per_day = 10
""")
        project = self.idle_project()
        self.data.mkdir()
        fixture = TOOL / "fixtures" / "azure-budget"
        periods = json.loads((fixture / "billing-periods.json").read_text())
        cost = json.loads((fixture / "cost-query.json").read_text())
        now = datetime(2026, 11, 27, 16, tzinfo=UTC)
        with mock.patch.object(
            azure_budget, "azure_request", side_effect=[periods, cost]
        ):
            config = azure_budget.settings(project)
            assert config is not None
            azure_budget.refresh(project, config, now)
        value = azure_budget.status(project, now=now)
        self.assertAlmostEqual(value["remaining_usd"], 95.88)
        self.assertEqual(value["reset_date"], "2026-12-06")
        self.assertAlmostEqual(value["use_it_score"], 95.88 / 90)
        observed_at = now.timestamp()
        state = {
            "hosts_observed_at": observed_at,
            "hosts": {"worker": {"reachable": True}},
            "host_idle": {"worker": {"since": observed_at - 3600, "id": "test"}},
        }
        with mock.patch.object(
            azure_budget, "azure_request", side_effect=AssertionError("not offline")
        ):
            _, message = idle_hosts(state, project, now=observed_at)[0]
            self.assertIn("$95.88", message)
            self.assertIn("prefer Spot", message)
            with (
                mock.patch.object(dashboard, "P", project),
                mock.patch.object(azure_budget, "datetime", wraps=datetime) as clock,
            ):
                clock.now.return_value = now
                self.assertIn("estimated $95.88 credit left", dashboard.page())
            self.assertFalse(
                azure_budget.suggestion(project, now=now + timedelta(days=2))
            )
            self.assertFalse(
                azure_budget.suggestion(project, now=now - timedelta(days=1))
            )

    def test_azure_budget_failed_refresh_keeps_cache_and_default_is_offline(self):
        with self.config.open("a") as config:
            config.write("""
[azure_budget]
subscription = "00000000-0000-0000-0000-000000000001"
monthly_credit_usd = 150
expected_burn_usd_per_day = 10
""")
        self.data.mkdir()
        now = datetime.now(UTC)
        cache = self.data / "azure-budget.json"
        original = json.dumps(
            {
                "subscription": "00000000-0000-0000-0000-000000000001",
                "monthly_credit_usd": 150,
                "remaining_usd": 100,
                "reset_date": (now + timedelta(days=4)).date().isoformat(),
                "fetched_at": now.isoformat(),
            }
        )
        cache.write_text(original)
        marker = self.root / "azure-called"
        fake = self.root / "az"
        fake.write_text("#!/bin/sh\ntouch azure-called\nexit 1\n")
        fake.chmod(0o755)
        self.env["PATH"] = f"{self.root}{os.pathsep}{self.env['PATH']}"
        value = json.loads(self.command("azure-budget", "--json").stdout)
        self.assertEqual(value["remaining_usd"], 100)
        self.assertFalse(marker.exists())
        failed = self.command("azure-budget", "--refresh", check=False)
        self.assertEqual(failed.returncode, 1)
        self.assertTrue(marker.exists())
        self.assertEqual(cache.read_text(), original)

    def test_idle_event_uses_continuous_reachable_observations(self):
        from events import idle_hosts
        from host_activity import update_idle

        project = self.idle_project()
        cases = [
            ("idle", {}, {"reachable": True}, True),
            ("unreachable", {}, {"reachable": False}, False),
            ("activity probe failed", {}, {"reachable": True, "activity_known": False}, False),
            ("missing observation", {}, {}, False),
            (
                "agent key",
                {"agents": [{"machine": "worker", "status": "working"}]},
                {"reachable": True},
                False,
            ),
            (
                "agent display",
                {"agents": [{"machine": "Worker display", "status": "waiting"}]},
                {"reachable": True},
                False,
            ),
            (
                "agent alias",
                {"agents": [{"machine": "worker-alias", "status": "working"}]},
                {"reachable": True},
                False,
            ),
            (
                "held lease",
                {},
                {"reachable": True, "leases": [{"state": "held"}]},
                False,
            ),
            (
                "waiting lease",
                {},
                {"reachable": True, "leases": [{"state": "waiting"}]},
                True,
            ),
            (
                "certification",
                {"certs": [{"host": "worker", "status": "running"}]},
                {"reachable": True},
                False,
            ),
            (
                "remote tests",
                {"runs": [{"host": "worker", "status": "running"}]},
                {"reachable": True},
                False,
            ),
            (
                "heavy process",
                {},
                {"reachable": True, "leases": [{"state": "running"}]},
                False,
            ),
        ]
        for name, work, worker, expected in cases:
            with self.subTest(name=name):
                state = {
                    **work,
                    "hosts": {"worker": worker, "dedicated": {"reachable": True}},
                }
                matches, now = [], 0
                for minute in range(46):
                    now = minute * 60
                    update_idle(state, project, observed_at=now)
                    matches = idle_hosts(state, project, now=now)
                    self.assertEqual(bool(matches), expected and minute == 45)
                if expected:
                    self.assertEqual(
                        matches[0][1],
                        "IDLE: Worker display has had no agent, lease or long run for 45 min",
                    )
                    self.assertFalse(idle_hosts(state, project, now=now + 3600))

    def test_idle_event_rearms_only_after_work_and_shares_dashboard_marker(self):
        import dashboard
        from coord import derive_machines
        from host_activity import update_idle

        project = self.idle_project(threshold_override=1)
        self.data.mkdir()
        path = self.data / "state.json"
        self.fake_gh()
        start = int(time.time()) - 190
        state = {"hosts": {"worker": {"reachable": True}}, "prs": [], "log": []}

        def qualify(since):
            update_idle(state, project, observed_at=since)
            busy = update_idle(state, project, observed_at=since + 60)
            derive_machines(state, project.hosts, busy)
            path.write_text(json.dumps(state))

        qualify(start)
        with (
            mock.patch.object(dashboard, "STATE", path),
            mock.patch.object(dashboard, "P", project),
        ):
            self.assertIn("idle since ", dashboard.page())
        self.assertIn("IDLE: Worker display", self.command("events", timeout=5).stdout)
        state["hosts"]["worker"]["reachable"] = False
        update_idle(state, project, observed_at=start + 61)
        state["hosts"]["worker"]["reachable"] = True
        qualify(start + 63)
        self.command("ask", "next question", "--machine", "worker")
        result = self.command("events", timeout=5).stdout
        self.assertIn("AGENT QUESTION", result)
        self.assertNotIn("IDLE:", result)

        self.command("agent", "brief-worker", "working", "--machine", "worker-alias")
        self.command("agent", "brief-worker", "done")
        state = json.loads(path.read_text())
        qualify(start + 126)
        self.assertIn("IDLE: Worker display", self.command("events", timeout=5).stdout)

    def test_host_snapshot_reports_io_lease_as_work(self):
        from collect_hosts import leases

        with mock.patch(
            "collect_hosts.run",
            return_value="  L17 held    1-core cap, 0 used   0.5G     5 min  dev: download (pid 17)\n",
        ):
            snapshot = leases(None)
        self.assertTrue(snapshot["reachable"])
        self.assertEqual([(row["state"], row["label"]) for row in snapshot["leases"]], [("held", "dev: download")])

    def test_issue_36_controller_lock_keeps_macbook_without_agent_coord_busy(self):
        import collect_hosts
        from events import idle_hosts

        project = self.idle_project(threshold_override=1)
        project.prepare()
        project.hosts.clear()
        project.hosts.update(
            macbook={
                "ssh": "macbook",
                "aliases": ["mahyar-pro-14"],
                "process_probe": "ps",
            },
            worker={"ssh": "worker", "process_probe": "ps"},
        )
        snapshot = json.loads((TOOL / "fixtures/controller-reserved-host.json").read_text())

        def probe(argv, *, timeout):
            if argv[0] == "agent-coord":
                return json.dumps(snapshot)
            self.assertEqual(argv[-1], "ps")  # Neither worker has local agent-coord.
            return "0.1 0.1 0.1\n"

        path = project.data / "state.json"
        with (
            mock.patch.object(collect_hosts, "P", project),
            mock.patch.object(collect_hosts, "HERE", project.data),
            mock.patch.object(collect_hosts, "run", side_effect=probe),
            mock.patch.object(collect_hosts.time, "time", side_effect=lambda: now),
        ):
            for now in (0, 60, 120):
                collect_hosts.main()
            state = json.loads(path.read_text())
            self.assertEqual(
                {row["name"]: row["status"] for row in state["machines"]},
                {"macbook": "busy", "worker": "idle"},
            )
            self.assertEqual(
                [key.split(":")[1] for key, _ in idle_hosts(state, project, now=120)],
                ["worker"],
            )
            snapshot["locks"] = {}
            for now in (180, 240):
                collect_hosts.main()
            state = json.loads(path.read_text())
            self.assertEqual(state["host_idle"]["macbook"]["since"], 180)
            self.assertIn(
                "macbook",
                {key.split(":")[1] for key, _ in idle_hosts(state, project, now=240)},
            )

    def test_registered_detached_driver_prevents_idle_even_without_cpu_use(self):
        from collect_hosts import leases
        from events import idle_hosts
        from host_activity import update_idle

        driver = {"id": "L8", "agent": "driver", "label": "unattended",
                  "run_unit": "driver.service", "cores": 1, "mem": 512 * 1024**2}
        project = self.idle_project(threshold_override=1)
        for field, details in [("leases", {"missing_since": 123}), ("queue", {})]:
            with self.subTest(field=field):
                with mock.patch("collect_hosts.run", return_value=json.dumps({
                    "leases": [], "queue": [], field: [{**driver, **details}],
                    "busy_cores": 0,
                })):
                    observation = leases(["ssh", "worker-alias"])
                state = {"hosts": {"worker": observation}}
                for now in (0, 60, 120):
                    update_idle(state, project, observed_at=now)
                    self.assertFalse(idle_hosts(state, project, now=now))
                state["hosts"]["worker"] = {"reachable": True}
                update_idle(state, project, observed_at=180)
                update_idle(state, project, observed_at=240)
                self.assertTrue(idle_hosts(state, project, now=240))

    def test_certification_waits_when_the_controller_finds_the_host_busy(self):
        import contextlib

        import remote

        calls, states = [], []
        (self.root / "locks").mkdir()
        always_busy = False

        class FakeProject:
            data = self.root
            hosts = {"worker": {"slots": 1}}

            def get(self, section, key, default=None):
                return {
                    "slots": {"generic": ["worker"]},
                    "busy_markers": ["No available certification host"],
                    "test_failure_markers": ["failed tests"],
                }.get(key, default)

            def command(self, section, key, *, default=(), **values):
                return ["certify"] if key == "local_command" else []

            def expand(self, argv, **values):
                return list(argv)

            def ssh(self, key):
                return None

            def reachable(self, key):
                return True

        def fake_run(argv, *, stdout, **kwargs):
            calls.append(argv)
            busy = always_busy or len(calls) == 1
            stdout.write("No available certification host\n" if busy else "ok\n")
            stdout.flush()
            return subprocess.CompletedProcess(argv, 1 if busy else 0)

        def fake_record(kind, *args):
            if kind == "cert-state":
                states.append(args[1])

        with (
            mock.patch.object(remote, "P", FakeProject()),
            mock.patch.object(
                remote, "locked", lambda *a, **k: contextlib.nullcontext()
            ),
            mock.patch.object(remote, "run", fake_run),
            mock.patch.object(remote, "record", fake_record),
            mock.patch.object(remote, "json_gh", lambda *a: {"headRefOid": "a" * 40}),
            mock.patch.object(remote, "cert_args", lambda *a: {}),
            mock.patch.object(remote, "agent_coord_status", return_value={}),
            mock.patch.object(remote.time, "sleep"),
        ):
            code = remote.certify(self.root, 7, "generic", "a" * 40, "b" * 40)
            self.assertEqual(code, 0)
            self.assertEqual(len(calls), 2)
            self.assertNotIn("error", states)
            self.assertEqual(states[-1], "pass")

            # #27: a controller that reports busy repeatedly must not provision a third time.
            always_busy = True
            self.assertEqual(
                remote.certify(self.root, 7, "generic", "a" * 40, "b" * 40), 1
            )
            with self.assertRaisesRegex(
                RuntimeError, "third identical attempt refused"
            ) as refused:
                remote.certify(self.root, 7, "generic", "a" * 40, "b" * 40)
            self.assertEqual(len(calls), 3)
            logs = sorted((self.root / "logs").glob("retry-cert-*.log"))
            self.assertEqual(len(logs), 2)
            for log in logs:
                self.assertIn(str(log), str(refused.exception))
                self.assertIn("busy:", log.read_text())

    def test_certification_skips_at_once_when_no_host_is_online(self):
        import contextlib

        import remote

        states, ran = [], []

        class OfflineProject:
            data = self.root
            hosts = {"laptop": {"slots": 1, "ssh": "laptop"}}

            def get(self, section, key, default=None):
                return {"slots": {"macos": ["laptop"]}, "must_run": ["generic"]}.get(
                    key, default
                )

            def reachable(self, key):
                return False

        with mock.patch.object(remote, "P", OfflineProject()), mock.patch.object(
            remote, "locked", lambda *a, **k: contextlib.nullcontext()
        ), mock.patch.object(
            remote, "record", lambda kind, *a: states.append(a[1]) if kind == "cert-state" else None
        ), mock.patch.object(remote, "run", lambda *a, **k: ran.append(a)), mock.patch.object(
            remote, "agent_coord_status", return_value={}
        ), mock.patch.object(
            remote.time, "sleep", side_effect=AssertionError("waited for an offline host")
        ):
            self.assertEqual(remote.certify(self.root, 7, "macos", "a" * 40, "b" * 40), 0)
        self.assertEqual(states[-1], "skipped")
        self.assertEqual(ran, [])

    def test_certification_filters_reservations_before_remote_provisioning(self):
        import remote
        import runtime

        sha = "a" * 40
        manual = {"locks": {"mac-alias": {"reason": "whole-genome run"}}}
        short = {"locks": {"mac-alias": {"reason": "remote certification"}}}
        long = {
            "leases": [
                {"locks": ["mac-alias"], "label": "remote certification", "expect": 7200}
            ]
        }
        worker = {
            "leases": [{"locks": ["worker-cert"], "label": "benchmark", "expect": 300}]
        }
        cases = [
            ("optional", [manual], {}, False, None),
            ("long", [long], {}, False, None),
            ("required", [manual, manual, {}], {}, True, "mac"),
            ("alternative", [manual], {}, False, "spare"),
            ("transient", [short, {}], {}, False, "mac"),
            ("worker", [{}], worker, False, None),
        ]
        for name, controller, worker_status, required, prepared in cases:
            with self.subTest(name):
                slots = ["mac", "spare"] if prepared == "spare" else ["mac"]
                self.config.write_text(f"""
[certification]
must_run = {json.dumps(["macos"] if required else [])}
remote_prepare = ["prepare"]
remote_command = ["certify"]
[certification.slots]
macos = {json.dumps(slots)}
[hosts.mac]
ssh = "mac-alias"
agent_coord = true
cert_worker_lock = "worker-cert"
[hosts.spare]
ssh = "spare"
""")
                project = Project("test", config_file=self.config, data_dir=self.data)
                project.prepare()
                snapshots = iter(controller)
                states, events = [], []

                def read_controller(argv, **kwargs):
                    return subprocess.CompletedProcess(argv, 0, json.dumps(next(snapshots)))

                def fake_remote(host, argv, **kwargs):
                    if argv[0] == "agent-coord":
                        return subprocess.CompletedProcess(argv, 0, json.dumps(worker_status))
                    events.append((host, argv[0]))

                def fake_run(argv, **kwargs):
                    events.append(("controller", argv[0]))
                    return subprocess.CompletedProcess(argv, 0)

                def fake_record(kind, *args):
                    if kind == "cert-state":
                        states.append(args[1])

                with (
                    mock.patch.object(remote, "P", project),
                    mock.patch.object(runtime, "P", project),
                    mock.patch.object(project, "reachable", return_value=True),
                    mock.patch.object(runtime.subprocess, "run", side_effect=read_controller),
                    mock.patch.object(remote, "remote", side_effect=fake_remote),
                    mock.patch.object(remote, "run", side_effect=fake_run),
                    mock.patch.object(remote, "json_gh", return_value={"headRefOid": sha}),
                    mock.patch.object(remote, "record", side_effect=fake_record),
                    mock.patch.object(
                        remote.time, "sleep", side_effect=lambda _: events.append(("sleep", ""))
                    ),
                ):
                    self.assertEqual(remote.certify(self.root, 7, "macos", sha, "b" * 40), 0)
                self.assertEqual(
                    events,
                    [("sleep", "")] * (len(controller) - 1)
                    + ([(prepared, "prepare"), ("controller", "certify")] if prepared else []),
                )
                self.assertEqual(
                    states, ["queued", "running", "pass"] if prepared else ["queued", "skipped"]
                )

    def test_optional_platform_errors_do_not_block_readiness(self):
        import drafts

        class Drafts:
            def get(self, section, key, default=None):
                return ["local-ci/generic"] if key == "required_statuses" else default

        ok = {"local-ci/generic": "success"}
        with mock.patch.object(drafts, "P", Drafts()):
            self.assertTrue(
                drafts.complete((True, {**ok, "local-ci/macos-arm64": "error"}, False))
            )
            self.assertFalse(
                drafts.complete(
                    (True, {**ok, "local-ci/macos-arm64": "failure"}, False)
                )
            )
            self.assertFalse(
                drafts.complete((True, {"local-ci/generic": "error"}, False))
            )
            self.assertFalse(
                drafts.complete(
                    (True, {**ok, "local-ci/windows-x64": "pending"}, False)
                )
            )

    def test_finish_draft_requests_missing_certification_once_per_head(self):
        import drafts

        self.draft_config()
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()
        head = "a" * 40
        with (
            mock.patch.object(drafts, "P", project),
            mock.patch("runtime.P", project),
            mock.patch("cert_policy.P", project),
            mock.patch.object(drafts, "landing_pr", return_value={"headRefOid": head}),
            mock.patch.object(drafts, "evidence", return_value=(True, {}, False)),
            mock.patch.object(drafts, "review_state", return_value=drafts.ReviewState.SETTLED),
            mock.patch.object(drafts, "request_certification") as request,
            mock.patch.object(drafts.time, "sleep"),
        ):
            with self.assertRaisesRegex(ValueError, "no running certification"):
                drafts.watch(7)
            request.assert_called_once_with(7, head, [])
            request.reset_mock()
            with self.assertRaisesRegex(ValueError, "no running certification"):
                drafts.watch(7)
            request.assert_not_called()

    def test_certification_of_an_older_head_does_not_count_for_the_new_head(self):
        import fcntl

        import drafts

        locks = self.root / "locks"
        locks.mkdir()

        class Data:
            data = self.root

        old, new = "a" * 40, "b" * 40
        with (
            (locks / f"cert-pr-7-{old}.lock").open("a") as held,
            mock.patch.object(drafts, "P", Data()),
            mock.patch("runtime.P", Data()),
        ):
            fcntl.flock(held, fcntl.LOCK_EX)
            self.assertTrue(drafts.running_certs(7, old))
            self.assertFalse(drafts.running_certs(7, new))

    def fake_draft(
        self, head, *, statuses, review_head=None, pending=False, unresolved=False,
        base="base", review_after=None, previous=None, pr_fields=None,
    ):
        state = self.root / "ready"
        requests = self.root / "review-requests"
        queries = self.root / "review-queries"
        notes = self.root / "ready-notes"
        review = {
            "state": "OPEN",
            "baseRefName": "trunk",
            "headRefName": "feature",
            "headRefOid": head,
            "isCrossRepository": False,
            "author": {"login": "owner"},
            "labels": {"nodes": [], "pageInfo": {"hasNextPage": False}},
            "reviewThreads": {
                "nodes": [{"isResolved": False}] if unresolved else [],
                "pageInfo": {"hasNextPage": False},
            },
            "reviewRequests": {
                "nodes": [{"requestedReviewer": {"login": "copilot-pull-request-reviewer[bot]"}}]
                if pending else [],
                "pageInfo": {"hasNextPage": False},
            },
            "reviewDecision": None,
            "mergeQueueEntry": None,
            "autoMergeRequest": None,
            "mergeable": "MERGEABLE",
            "mergeStateStatus": "CLEAN",
            **(pr_fields or {}),
        }
        command = self.root / "gh"
        command.write_text(
            f"""#!{sys.executable}
import json, sys
from pathlib import Path
args = sys.argv[1:]
state = Path({str(state)!r})
if args[:2] == ["api", "user"]:
    print(json.dumps({{"login": "owner"}}))
elif args[:2] == ["api", "graphql"]:
    row = {review!r}
    row["isDraft"] = not state.exists()
    if "pullRequest(number:8)" in args[3]:
        row.update({previous or {}!r})
    print(json.dumps({{"data": {{"repository": {{"pullRequest": row}}}}}}))
elif "stacks?pull_request=" in args[-1]:
    print("HTTP/2 200 OK\\n\\n[]")
elif args[:2] == ["pr", "view"]:
    print(json.dumps({{"number": 7, "headRefName": {review["headRefName"]!r}, "headRefOid": {head!r},
        "baseRefOid": {base!r}, "isCrossRepository": False}}))
elif args[:2] == ["pr", "ready"]:
    if "--undo" in args:
        state.unlink()
    else:
        state.touch()
elif args[:2] == ["pr", "checks"]:
    bucket = "pass" if state.with_name("required-checks-passed").exists() else "fail"
    print(json.dumps([{{"name": "required", "bucket": bucket}}]))
    raise SystemExit(0 if bucket == "pass" else 1)
elif args[:2] == ["pr", "merge"]:
    state.with_name("merged-head").write_text(args[args.index("--match-head-commit") + 1])
elif args[:2] == ["pr", "comment"]:
    Path({str(notes)!r}).write_text(args[args.index("--body") + 1])
elif args[:2] == ["pr", "edit"] and "@copilot" in args:
    with Path({str(requests)!r}).open("a") as log:
        log.write({head!r} + "\\n")
elif args[1].endswith("/reviews"):
    count_file = Path({str(queries)!r})
    count = int(count_file.read_text()) + 1 if count_file.exists() else 1
    count_file.write_text(str(count))
    after = {review_after!r}
    print(json.dumps([[{{"commit_id": {(review_head or head)!r},
        "state": "COMMENTED", "user": {{"login": "copilot-pull-request-reviewer[bot]", "type": "Bot"}}}}]
        if after is None or count >= after else []]))
elif args[1].endswith("/statuses"):
    print(json.dumps([{statuses!r}]))
elif "/actions/workflows/" in args[1]:
    print(json.dumps({{"workflow_runs": [{{"head_sha": {head!r}, "head_branch": {review["headRefName"]!r},
        "head_repository": {{"full_name": "example/gadgets"}}, "pull_requests": [],
        "display_title": "PR area / ready_for_review / ready"}}]}}))
else:
    raise SystemExit(f"unexpected fake gh invocation: {{args}}")
"""
        )
        command.chmod(0o700)
        self.env["PATH"] = str(self.root) + os.pathsep + os.environ["PATH"]
        return state

    def draft_config(
        self, *, review_start_seconds=0.25, poll_seconds: float = 0, spare=True
    ):
        gate = self.root / "gate.py"
        capacity = self.root / "spare-capacity"
        if spare:
            capacity.touch()
        gate.write_text(
            "from pathlib import Path\n"
            "import sys, time\n"
            "assert sys.argv[1] == '7'\n"
            "if '--wait' in sys.argv:\n"
            "    time.sleep(8)\n"
            "raise SystemExit(0 if Path(__file__).with_name('spare-capacity').exists() else 3)\n"
        )
        with self.config.open("a") as f:
            f.write(
                f'\nci_capacity = [{json.dumps(sys.executable)}, {json.dumps(str(gate))}, "{{pr}}", "--wait"]\n'
                '[drafts]\nrequired_statuses = ["local-ci/generic", "local-ci/macos"]\n'
                f"idle_seconds = 0\npoll_seconds = {poll_seconds}\n"
                f"review_start_seconds = {review_start_seconds}\n"
                'ready_workflow = "pull_request.yml"\n'
            )
        return capacity

    def test_47_finish_draft_hands_capacity_wait_to_train_and_later_admits(self):
        _, head = self.create_git()
        self.git("switch", "trunk")
        cert = self.root / "wt-cert7"
        self.git("worktree", "add", str(cert), "feature")
        capacity = self.draft_config(spare=False)
        state = self.fake_draft(
            head,
            statuses=[
                {"context": "local-ci/generic", "state": "success"},
                {"context": "local-ci/macos", "state": "success"},
                {"context": "local-ci/generic", "state": "failure"},  # superseded
            ],
        )
        result = self.command("finish-draft", "7", timeout=5)
        self.assertIn("You can stop now", result.stdout)
        self.assertFalse(state.exists())
        marker = self.data / "ready-admission.json"
        self.assertFalse(marker.exists())
        train = self.data / "train.json"
        [waiting] = json.loads(train.read_text())
        self.assertEqual((waiting["stage"], waiting["head"]), ("waiting-capacity", head))
        # Training never uses the certification worktree, even as the sole holder.
        self.assertEqual(waiting["worktree"], str(self.root / "wt-pr7"))

        import dashboard

        with (
            mock.patch.object(dashboard, "HERE", self.data),
            mock.patch.object(dashboard, "STATE", self.data / "state.json"),
        ):
            page = dashboard.page()
        self.assertIn("Waiting for readiness admission (1)", page)
        self.assertIn("Waiting for spare readiness capacity", page)

        capacity.touch()
        worker = self.background("train", "run")
        self.wait_until(
            lambda: json.loads(train.read_text())[0]["stage"] != "waiting-capacity"
        )
        self.assertIsNone(worker.poll())
        self.assertTrue(state.exists())
        self.assertEqual(json.loads(marker.read_text())["head"], head)

    def test_48_stale_ready_marker_does_not_hold_admission(self):
        _, head = self.create_git()
        self.git("switch", "trunk")
        self.draft_config()
        self.data.mkdir()
        marker = self.data / "ready-admission.json"
        old = "a" * 40
        previous = {
            "pr": 8, "head": old, "branch": "old-feature",
            "workflow": "pull_request.yml", "since": "2026-01-01T00:00:00Z",
            "suffix": "/ ready",
        }
        for details, stale in (
            ({}, False),
            ({"isDraft": True}, True),
            ({"state": "CLOSED"}, True),
            ({"state": "MERGED"}, True),
            ({"headRefOid": "b" * 40}, True),
            ({"mergeable": "CONFLICTING"}, True),
            ({"mergeable": "UNKNOWN"}, False),
        ):
            with self.subTest(details=details):
                marker.write_text(json.dumps(previous))
                state = self.fake_draft(
                    head,
                    previous={"headRefOid": old, "isDraft": False, **details},
                    statuses=[
                        {"context": "local-ci/generic", "state": "success"},
                        {"context": "local-ci/macos", "state": "success"},
                    ],
                )
                state.unlink(missing_ok=True)
                self.command("finish-draft", "7", timeout=5)
                self.assertEqual(state.exists(), stale)
                self.assertEqual(json.loads(marker.read_text())["pr"], 7 if stale else 8)

    def test_48_capacity_wait_leaves_admission_lock_available(self):
        _, head = self.create_git()
        self.git("switch", "trunk")
        self.draft_config(spare=False)
        state = self.fake_draft(
            head,
            statuses=[
                {"context": "local-ci/generic", "state": "success"},
                {"context": "local-ci/macos", "state": "success"},
            ],
        )
        self.command("finish-draft", "7", timeout=5)
        self.assertFalse(state.exists())
        with (self.data / "locks" / "draft-admission.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def test_finish_draft_rejects_stale_review_and_missing_certification(self):
        self.draft_config()
        for stale in (False, True):
            statuses = [{"context": "local-ci/generic", "state": "success"}]
            if stale:
                statuses.append({"context": "local-ci/macos", "state": "success"})
            state = self.fake_draft(
                "a" * 40, statuses=statuses, review_head="b" * 40 if stale else None
            )
            result = self.command("finish-draft", "7", check=False)
            self.assertEqual(result.returncode, 1)
            self.assertIn("ATTENTION", result.stdout)
            self.assertFalse(state.exists())
            self.assertFalse((self.data / "train.json").exists())

    def test_watch_draft_requests_copilot_once_for_each_unreviewed_head(self):
        self.draft_config()
        requests = self.root / "review-requests"
        statuses = [
            {"context": "local-ci/generic", "state": "success"},
            {"context": "local-ci/macos", "state": "success"},
        ]
        for head in ("a" * 40, "b" * 40):
            self.fake_draft(head, statuses=statuses, review_head="c" * 40)
            for _ in range(2):
                result = self.command("watch-draft", "7", check=False, timeout=5)
                self.assertEqual(result.returncode, 1)
                self.assertIn("review couldn't start", result.stdout)
        self.assertEqual(requests.read_text().splitlines(), ["a" * 40, "b" * 40])

    def test_1632_waits_for_review_past_certification_grace_then_requests_certification(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.git("push", "origin", "feature:refs/pull/7/head")
        self.draft_config(review_start_seconds=4, poll_seconds=0.2)
        self.fake_draft(head, statuses=[], base=base, review_after=5)
        with self.config.open("a") as config:
            config.write(f"""
[certification]
ready_router = [{json.dumps(sys.executable)}, "-c", "import json,sys; print(json.dumps(dict(base=sys.argv[1], head=sys.argv[2], layers=['generic'])))", "{{base}}", "{{head}}"]
[certification.slots]
""")
        result = self.command("watch-draft", "7", timeout=12)
        self.assertIn("requesting certification", result.stdout)
        self.assertIn("review and certification plan settled", result.stdout)
        self.assertEqual((self.root / "review-requests").read_text().splitlines(), [head])
        self.assertTrue((self.data / "cert-plans" / f"7-{head}-{base}.json").is_file())

    def test_1632_timeout_accepts_recorded_independent_review_and_leaves_ready_note(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        self.draft_config()
        state = self.fake_draft(head, review_head="b" * 40, pending=True, statuses=[
            {"context": "local-ci/generic", "state": "success"},
            {"context": "local-ci/macos", "state": "success"},
        ])
        stale = self.command("finish-draft", "7", "--independent-review", "b" * 40, check=False)
        self.assertIn("full published draft head SHA", stale.stdout)
        blocked = self.command("finish-draft", "7", check=False, timeout=5)
        self.assertIn("review couldn't start", blocked.stdout)
        self.assertFalse(state.exists())
        self.assertFalse((self.root / "review-requests").exists())
        self.fake_draft(head, review_head="b" * 40, pending=True, unresolved=True, statuses=[])
        blocked = self.command(
            "finish-draft", "7", "--independent-review", head, check=False, timeout=5
        )
        self.assertIn("clear any other review blockers", blocked.stdout)
        self.assertFalse(state.exists())
        self.fake_draft(head, review_head="b" * 40, pending=True, statuses=[
            {"context": "local-ci/generic", "state": "success"},
            {"context": "local-ci/macos", "state": "success"},
        ])
        self.command("finish-draft", "7", "--independent-review", head, timeout=5)
        self.assertTrue(state.exists())
        self.assertIn(f"couldn't start before the timeout on `{head}`",
                      (self.root / "ready-notes").read_text())

    def test_watch_draft_requests_only_the_missing_required_certification_target(self):
        import drafts

        self.draft_config()
        with self.config.open("a") as config:
            config.write("""
[certification.slots]
generic = ["worker"]
macos = ["worker"]
[hosts.worker]
platform = "macos-arm64"
""")
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()
        head = "a" * 40
        with (
            mock.patch("runtime.P", project),
            mock.patch.object(drafts, "P", project),
            mock.patch("cert_policy.P", project),
            mock.patch.object(drafts, "landing_pr", return_value={"headRefOid": head}),
            mock.patch.object(
                drafts,
                "evidence",
                return_value=(True, {"local-ci/generic": "success"}, False),
            ),
            mock.patch.object(drafts, "request_certification") as request,
            mock.patch.object(drafts, "review_state", return_value=drafts.ReviewState.SETTLED),
        ):
            with self.assertRaisesRegex(ValueError, "local-ci/generic"):
                drafts.watch(7)
            request.assert_called_once_with(7, head, ["macos"])

    def test_finish_draft_recovers_missing_train_registration_for_ready_pr(self):
        _, head = self.create_git()
        self.git("switch", "trunk")
        self.fake_draft(head, statuses=[]).touch()
        result = self.command("finish-draft", "7")
        self.assertIn("prepared train worktree", result.stdout)
        self.assertIn("handed to the landing train", result.stdout)
        train = self.data / "train.json"
        row = json.loads(train.read_text())[0]
        self.assertEqual(row["head"], head)
        self.assertTrue(Path(row["worktree"]).is_dir())
        self.command("finish-draft", "7")
        self.command("train", "add", "7")
        self.assertEqual(json.loads(train.read_text()), [row])
        train.unlink()
        self.command("train", "add", "7")
        self.assertEqual(json.loads(train.read_text())[0]["worktree"], row["worktree"])

    def test_ready_bot_needs_exact_head_admission_before_train_enqueue(self):
        branch = "automation/refresh"
        bot = {
            "author": {"__typename": "Bot", "login": "github-actions"},
            "headRefName": branch,
        }
        with self.config.open("a") as f:
            f.write('\nbot_branches = {"app/github-actions" = ["automation/refresh"]}\n')
        _, head = self.create_git(branch=branch)
        self.git("switch", "trunk")
        self.draft_config()
        statuses = [
            {"context": "local-ci/generic", "state": "success"},
            {"context": "local-ci/macos", "state": "success"},
        ]
        state = self.fake_draft(head, pr_fields=bot, statuses=statuses, review_head="b" * 40)
        state.touch()
        for args in (("train", "add", "7"), ("handoff", "7")):
            rejected = self.command(*args, check=False)
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn("needs readiness admission", rejected.stdout + rejected.stderr)
            self.assertTrue(state.exists())

        rejected = self.command("finish-draft", "7", check=False, timeout=5)
        self.assertIn("review couldn't start", rejected.stdout)
        self.assertFalse(state.exists())  # initial ready PR was converted to draft
        train = self.data / "train.json"
        self.assertFalse(train.exists())

        self.fake_draft(head, pr_fields=bot, statuses=statuses[:1])
        rejected = self.command("finish-draft", "7", check=False, timeout=5)
        self.assertIn("no running certification", rejected.stdout)
        self.assertFalse(state.exists())
        self.assertFalse(train.exists())

        self.fake_draft(head, pr_fields=bot, statuses=statuses)
        self.command("finish-draft", "7", timeout=5)
        self.assertTrue(state.exists())
        [entry] = json.loads(train.read_text())
        self.assertEqual(entry["head"], head)
        self.command("finish-draft", "7", timeout=5)
        self.command("train", "add", "7", timeout=5)
        self.assertEqual(json.loads(train.read_text()), [entry])

        enqueue = """import sys
import runtime
runtime.P = runtime.Project('gadgets', config_file=sys.argv[1], data_dir=sys.argv[2])
from landing import enqueue_result
print(enqueue_result(7, sys.argv[3])[0].name)
"""

        def outcome(sha):
            return subprocess.run(
                [sys.executable, "-c", enqueue, str(self.config), str(self.data), sha],
                cwd=TOOL,
                env=self.env,
                capture_output=True,
                text=True,
                check=True,
                timeout=5,
            ).stdout.strip()

        receipt = self.root / "merged-head"
        self.assertEqual(outcome(head), "RECHECK")
        self.assertFalse(receipt.exists())
        (self.root / "required-checks-passed").touch()
        self.assertEqual(outcome(head), "QUEUED")
        self.assertEqual(receipt.read_text(), head)

        self.fake_draft("c" * 40, pr_fields=bot, statuses=statuses)
        self.assertEqual(outcome("c" * 40), "STOPPED")
        self.assertEqual(receipt.read_text(), head)

    def test_finish_draft_leaves_unallowlisted_or_protected_bot_prs_untouched(self):
        bot = {
            "author": {"__typename": "Bot", "login": "github-actions"},
            "headRefName": "automation/refresh",
        }
        head = "a" * 40
        state = self.fake_draft(head, pr_fields=bot, statuses=[])
        state.touch()
        denied = self.command("finish-draft", "7", check=False, timeout=5)
        self.assertNotEqual(denied.returncode, 0)
        self.assertTrue(state.exists())

        with self.config.open("a") as f:
            f.write('\nbot_branches = {"app/github-actions" = ["automation/refresh"]}\n')
        for changes in (
            {"author": {"__typename": "User", "login": "github-actions"}},
            {"author": {"__typename": "Bot", "login": "another-app"}},
            {"headRefName": "automation/refresh-extra"},
            {"isCrossRepository": True},
            {"baseRefName": "other"},
            {"labels": {"nodes": [{"name": "hands-off"}], "pageInfo": {"hasNextPage": False}}},
            {"mergeQueueEntry": {"position": 1}},
            {"autoMergeRequest": {"enabledAt": "2026-01-01T00:00:00Z"}},
        ):
            with self.subTest(changes=changes):
                self.fake_draft(head, pr_fields={**bot, **changes}, statuses=[])
                denied = self.command("finish-draft", "7", check=False, timeout=5)
                self.assertNotEqual(denied.returncode, 0)
                self.assertTrue(state.exists())
                self.assertFalse((self.data / "train.json").exists())

    def test_bot_branch_allowlist_rejects_a_bare_branch_string(self):
        with self.config.open("a") as f:
            f.write('\nbot_branches = {"app/github-actions" = "automation/refresh"}\n')
        rejected = self.command("status", check=False)
        self.assertNotEqual(rejected.returncode, 0)
        self.assertIn("landing.bot_branches", rejected.stderr)

    def test_issue_37_rearms_a_blocked_train_entry_at_the_published_head(self):
        _, head = self.create_git()
        self.git("switch", "trunk")
        self.fake_draft(head, statuses=[]).touch()
        self.command("train", "add", "7")
        path = self.data / "train.json"
        row = json.loads(path.read_text())[0]
        wt = Path(row["worktree"])

        for args, advance in [
            (("train", "add", "7"), False),
            (("finish-draft", "7"), False),
            (("train", "retry", "7"), False),
            (("train", "add", "7"), True),
            (("finish-draft", "7"), True),
            (("train", "retry", "7"), True),
        ]:
            path.write_text(
                json.dumps([dict(row, stage="blocked", note="missing wheel")])
            )
            if advance:
                self.git("commit", "--allow-empty", "-m", "New PR head", cwd=wt)
                self.git("push", "origin", "feature", cwd=wt)
                head = self.git("rev-parse", "HEAD", cwd=wt)
                self.fake_draft(head, statuses=[]).touch()
            result = self.command(*args, check=False)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            [current] = json.loads(path.read_text())
            self.assertEqual(current["head"], head)
            self.assertEqual(current["stage"], "new")
            self.assertEqual(Path(current["worktree"]), wt)
            self.assertNotEqual(current["token"], row["token"])
            self.assertNotIn("note", current)
            row = current

        result = self.command("train", "retry", "7", check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no blocked landing train entry", result.stderr)
        self.assertEqual(json.loads(path.read_text()), [row])

    def test_cert_pr_prepares_only_the_requested_published_head(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        self.fake_draft(head, statuses=[])
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        with self.config.open("a") as config:
            config.write(f"""
[certification]
default_targets = ["generic"]
local_command = [{json.dumps(sys.executable)}, "-c", "from pathlib import Path; assert Path('feature.txt').exists()"]
[certification.slots]
generic = ["local"]
[hosts.local]
""")
        stale = self.command("cert-pr", "7", "--head", "c" * 40, check=False)
        self.assertIn("head changed", stale.stderr)
        self.assertFalse((self.root / "wt-cert7").exists())
        result = self.command("cert-pr", "7", "--head", head, check=False, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("prepared cert worktree", result.stdout)
        self.assertTrue((self.root / "wt-cert7" / "feature.txt").is_file())
        cert = json.loads((self.data / "state.json").read_text())["certs"][0]
        self.assertEqual(cert["status"], "pass")

    def prepare_worktree(self, head, kind="cert", pr=7):
        import worktrees

        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        info = {"headRefOid": head, "headRefName": "feature"}
        with (
            mock.patch.object(worktrees, "P", project),
            mock.patch.dict(os.environ, self.env),
        ):
            return worktrees.prepare(pr, info, kind)

    def implementer_checkout(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        implementer = self.root / "wt-implementer"
        self.git("worktree", "add", str(implementer), "feature")
        return implementer, head

    def test_cert_worktree_is_dedicated_even_when_implementer_has_the_branch(self):
        implementer, head = self.implementer_checkout()
        (implementer / "notes.txt").write_text("implementer's untracked work")
        before = sorted(p.name for p in implementer.iterdir())
        cert = self.prepare_worktree(head)
        self.assertEqual(cert, (self.root / "wt-cert7").resolve())
        self.assertEqual(self.git("rev-parse", "HEAD", cwd=cert), head)
        self.assertEqual(self.git("branch", "--show-current", cwd=cert), "feature")
        self.assertEqual(self.git("status", "--porcelain", cwd=cert), "")
        self.assertEqual(sorted(p.name for p in implementer.iterdir()), before)
        self.assertEqual(self.git("rev-parse", "HEAD", cwd=implementer), head)
        self.assertEqual(
            self.git("status", "--porcelain", cwd=implementer), "?? notes.txt"
        )
        # A second certification of the same head reuses the dedicated worktree.
        self.assertEqual(self.prepare_worktree(head), cert)
        # Training still prefers the implementer's checkout over the certification one.
        (implementer / "notes.txt").unlink()
        self.assertEqual(self.prepare_worktree(head, "train"), implementer.resolve())

    def test_cert_worktree_follows_a_pushed_branch_but_never_moves_it(self):
        implementer, head = self.implementer_checkout()
        cert = self.prepare_worktree(head)
        self.assertEqual(cert, (self.root / "wt-cert7").resolve())
        (implementer / "feature.txt").write_text("second change")
        self.git("commit", "-qam", "unpushed", cwd=implementer)
        unpushed = self.git("rev-parse", "HEAD", cwd=implementer)
        with self.assertRaisesRegex(ValueError, "not at the published head"):
            self.prepare_worktree(head)
        self.assertEqual(self.git("rev-parse", "refs/heads/feature"), unpushed)
        self.assertEqual(self.git("status", "--porcelain", cwd=implementer), "")

        self.git("push", "-q", "origin", "feature", cwd=implementer)
        self.assertEqual(self.prepare_worktree(unpushed), cert)
        self.assertEqual(self.git("status", "--porcelain", cwd=cert), "")
        self.assertEqual((cert / "feature.txt").read_text(), "second change")

        # Someone else pushed: the implementer's branch is behind and stays there.
        other = self.root / "other-clone"
        remote = str(self.root / "remote.git")
        self.git("clone", "-q", "-b", "feature", remote, str(other), cwd=self.root)
        identity = ["-c", "user.email=bot@example.invalid", "-c", "user.name=Bot"]
        self.git(*identity, "commit", "-q", "--allow-empty", "-m", "bot", cwd=other)
        self.git("push", "-q", "origin", "feature", cwd=other)
        published = self.git("rev-parse", "HEAD", cwd=other)
        with self.assertRaisesRegex(ValueError, "not at the published head"):
            self.prepare_worktree(published)
        self.assertEqual(self.git("rev-parse", "refs/heads/feature"), unpushed)
        self.assertEqual(self.git("status", "--porcelain", cwd=implementer), "")

    def test_cert_worktree_keeps_unexplained_changes(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        cert = self.prepare_worktree(head)
        (cert / "feature.txt").write_text("hand edit")
        with self.assertRaisesRegex(ValueError, "dirty worktree"):
            self.prepare_worktree(head)
        self.assertEqual((cert / "feature.txt").read_text(), "hand edit")

    def test_cert_worktree_keeps_a_staged_revert_when_the_branch_has_not_moved(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        cert = self.prepare_worktree(head)
        # The branch reflog holds the base tree, but the branch never moved.
        self.git("checkout", "HEAD~1", "--", "feature.txt", cwd=cert)
        staged = self.git("diff", "--cached", "--name-only", cwd=cert)
        with self.assertRaisesRegex(ValueError, "dirty worktree"):
            self.prepare_worktree(head)
        self.assertEqual(self.git("diff", "--cached", "--name-only", cwd=cert), staged)
        self.assertEqual((cert / "feature.txt").read_text(), "initial")

    def test_training_never_uses_the_certification_worktree(self):
        implementer, head = self.implementer_checkout()
        cert = self.prepare_worktree(head)
        (implementer / "feature.txt").write_text("second change")
        self.git("commit", "-qam", "pushed", cwd=implementer)
        self.git("push", "-q", "origin", "feature", cwd=implementer)
        pushed = self.git("rev-parse", "HEAD", cwd=implementer)
        self.git("worktree", "remove", str(implementer))
        train = self.prepare_worktree(pushed, "train")
        self.assertEqual(train, self.root / "wt-pr7")
        self.assertEqual(self.git("rev-parse", "HEAD", cwd=train), pushed)
        self.assertEqual(self.git("status", "--porcelain", cwd=train), "")
        self.assertEqual((cert / "feature.txt").read_text(), "changed on branch")
        # Certification then catches up with the branch it shares with training.
        self.assertEqual(self.prepare_worktree(pushed), cert)
        self.assertEqual((cert / "feature.txt").read_text(), "second change")

    def test_training_never_uses_another_prs_certification_worktree(self):
        import worktrees

        implementer, head = self.implementer_checkout()
        cert = self.prepare_worktree(head, pr=7)
        self.assertEqual(cert, (self.root / "wt-cert7").resolve())
        (implementer / "feature.txt").write_text("second change")
        self.git("commit", "-qam", "pushed", cwd=implementer)
        self.git("push", "-q", "origin", "feature", cwd=implementer)
        pushed = self.git("rev-parse", "HEAD", cwd=implementer)
        self.git("worktree", "remove", str(implementer))

        # PR 8 reuses the same branch while wt-cert7 is its only checkout.
        train = self.prepare_worktree(pushed, "train", pr=8)
        self.assertEqual(train, self.root / "wt-pr8")
        self.assertEqual(self.git("rev-parse", "HEAD", cwd=train), pushed)
        self.assertEqual(self.git("status", "--porcelain", cwd=train), "")
        self.assertEqual((cert / "feature.txt").read_text(), "changed on branch")

        # is_cert_tree respects configured cert_pattern and worktree_root.
        custom = self.root / "custom.toml"
        custom.write_text(
            self.config.read_text().replace(
                "[paths]\n", '[paths]\ncert_pattern = "cert.pr-{pr}"\n', 1
            )
        )
        project = Project("gadgets", config_file=custom, data_dir=self.data)
        with mock.patch.object(worktrees, "P", project):
            self.assertTrue(worktrees.is_cert_tree(self.root / "cert.pr-7"))
            self.assertFalse(worktrees.is_cert_tree(self.root / "certXpr-7"))
            self.assertFalse(worktrees.is_cert_tree(self.root / "wt-cert7"))
            self.assertFalse(worktrees.is_cert_tree(self.root.parent / "cert.pr-7"))

    def test_cert_pr_waits_for_an_older_run_to_release_the_cert_worktree(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        self.fake_draft(head, statuses=[])
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        with self.config.open("a") as config:
            config.write(f"""
[certification]
default_targets = ["generic"]
local_command = [{json.dumps(sys.executable)}, "-c", "pass"]
[certification.slots]
generic = ["local"]
[hosts.local]
""")
        locks = self.data / "locks"
        locks.mkdir(parents=True, exist_ok=True)
        with (locks / "cert-worktree-pr-7.lock").open("a") as older_run:
            fcntl.flock(older_run, fcntl.LOCK_EX | fcntl.LOCK_NB)
            newer = self.background("cert-pr", "7", "--head", head)
            time.sleep(1.5)
            self.assertIsNone(newer.poll())
            self.assertFalse((self.root / "wt-cert7").exists())
        stdout, stderr = newer.communicate(timeout=15)
        self.assertEqual(newer.returncode, 0, stderr)
        self.assertIn("waiting for an older certification", stdout)
        self.assertIn("prepared cert worktree", stdout)

    def test_1632_pending_or_actionable_review_blocks_certification_until_forced(self):
        _, head = self.create_git("feature.txt")
        self.git("switch", "trunk")
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        with self.config.open("a") as config:
            config.write("""
[certification]
local_command = ["true"]
[certification.slots]
generic = ["local"]
[hosts.local]
""")
        reasons: list[dict[str, Any]] = [
            {"pending": True},
            {"unresolved": True},
            {"review_head": "b" * 40},
        ]
        for reason in reasons:
            with self.subTest(reason=reason):
                self.fake_draft(head, statuses=[], **reason)
                result = self.command("cert-pr", "7", "generic", check=False)
                self.assertEqual(result.returncode, 1)
                self.assertIn("--force", result.stderr)
                self.assertFalse((self.root / "wt-cert7").exists())
        result = self.command("cert-pr", "7", "generic", "--force", timeout=10)
        self.assertIn("WARNING", result.stderr)
        self.assertTrue((self.root / "wt-cert7").is_dir())

    def test_1632_policy_router_keeps_workflow_smoke_hosted_and_never_provisions(self):
        _, head = self.create_git("feature.txt")
        self.git("push", "origin", "HEAD:refs/pull/7/head")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.fake_draft(head, statuses=[], base=base)
        ran = self.root / "cert-command"
        with self.config.open("a") as config:
            config.write(f"""
[certification]
ready_router_format = "actions"
ready_router = [{json.dumps(sys.executable)}, "-c", "print('routed=true\\\\ncli=false\\\\nrequired_layers=[\\\\\\\"generic\\\\\\\", \\\\\\\"linux-x64\\\\\\\"]\\\\nmove_modules=[]')", "{{base}}", "{{head}}"]
controller_prepare = ["must-not-provision"]
local_prepare = ["must-not-provision"]
local_cleanup = ["{sys.executable}", "-c", "from pathlib import Path; Path('unexpected-cleanup').touch()"]
local_command = [{json.dumps(sys.executable)}, "-c", "from pathlib import Path; import sys; Path(sys.argv[1]).write_text(sys.argv[2])", {json.dumps(str(ran))}, "{{layer}}"]
[certification.slots]
generic = ["local"]
linux = ["local"]
[certification.layers]
linux = "platform"
[hosts.local]
platform = "linux-x64"
slots = 2
""")
        self.command("cert-pr", "7", timeout=10)
        self.assertEqual(ran.read_text(), "generic")
        self.assertFalse((self.root / "wt-cert7" / "unexpected-cleanup").exists())
        rerun = self.command("cert-pr", "7", timeout=10)
        self.assertIn("already settled", rerun.stdout)
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan["hosted"], [])

    def routed_checkout(self, *, remote, prepare_fails=False, busy=None, cert_host_wait=None):
        _, head = self.create_git("feature.txt")
        self.git("push", "origin", "HEAD:refs/pull/7/head")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.fake_draft(head, statuses=[], base=base)
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        ssh = self.root / "ssh"
        ssh.write_text(
            f"#!{sys.executable}\n"
            "import os, shlex, sys\n"
            "argv = shlex.split(sys.argv[-1])\n"
            "if argv != ['exit', '0']:\n"
            "    os.execvp(argv[0], argv)\n"
        )
        ssh.chmod(0o700)
        shared = self.root / "shared-inputs"
        shared.mkdir()
        (shared / "wheel").write_text("cached wheel")
        evidence = self.root / "evidence"
        script = self.root / "checkout-hooks.py"
        script.write_text(
            "from pathlib import Path\n"
            "import sys\n"
            "step, path = sys.argv[1:3]\n"
            "links = Path(path) / 'out/certify'\n"
            "inputs = links / 'inputs'\n"
            "if step == 'prepare':\n"
            "    links.mkdir(parents=True)\n"
            "    inputs.symlink_to(sys.argv[3], target_is_directory=True)\n"
            "    if sys.argv[4] == 'fail':\n"
            "        raise SystemExit(2)\n"
            "    for env in sys.argv[5].split():\n"
            "        (Path(path) / '.pixi/envs' / env).mkdir(parents=True)\n"
            "elif step == 'cleanup':\n"
            "    inputs.unlink()\n"
            "else:\n"
            "    assert all((Path(path) / '.pixi/envs' / env).is_dir() for env in ('default', 'dev'))\n"
            "    Path(sys.argv[3]).write_text((inputs / 'wheel').read_text())\n"
        )
        executable = [sys.executable, str(script)]
        worktree = "{remote_worktree}" if remote else "{worktree}"
        prepare = [
            *executable, "prepare", worktree, str(shared),
            "fail" if prepare_fails else "pass", "{envs}",
        ]
        checkout = (
            self.root / "worker" / "scratch" / f"certify-{head}"
            if remote
            else self.root / "wt-cert7"
        )
        kind = "remote" if remote else "local"
        router = f"import json, sys; print(json.dumps({dict(layers=['generic'])!r} | dict(base=sys.argv[1], head=sys.argv[2])))"
        selector = (
            f"import sys; assert sys.argv[1:] == [{base!r}, {head!r}, 'generic']; "
            "print('default dev')"
        )
        wait_line = (
            f"cert_host_wait = {cert_host_wait}\n" if cert_host_wait is not None else ""
        )
        with self.config.open("a") as config:
            config.write(f"""
[certification]
{wait_line}ready_router = {json.dumps([sys.executable, "-c", router, "{base}", "{head}"])}
environments = {json.dumps([sys.executable, "-c", selector, "{base}", "{sha}", "{layer}"])}
controller_prepare = ["must-not-install"]
{kind}_prepare = ["must-not-install"]
{kind}_checkout_prepare = {json.dumps(["use-host-hook"] if remote else prepare)}
{kind}_cleanup = {json.dumps([*executable, "cleanup", worktree])}
{kind}_command = {json.dumps([*executable, "certify", worktree, str(evidence)])}
[certification.slots]
generic = ["native"]
[hosts.native]
""")
            if remote:
                config.write(f"""
ssh = "fixture-worker"
checkout = {json.dumps(str(self.root / "worker"))}
cert_prepare = ["must-not-install"]
cert_checkout_prepare = {json.dumps(prepare)}
""")
                if busy:
                    check = (
                        "raise SystemExit(1)"
                        if busy == "initial"
                        else f"from pathlib import Path; raise SystemExit(Path({str(checkout)!r}).exists())"
                    )
                    config.write(
                        f"cert_admission = {json.dumps([sys.executable, '-c', check])}\n"
                    )
        result = self.command("cert-pr", "7", "--head", head, timeout=15)
        if busy:
            self.assertIn("hosted fallback for generic", result.stdout)
            self.assertFalse(evidence.exists())
            if busy == "initial":
                self.assertFalse((self.root / "wt-cert7").exists())
                self.assertFalse(checkout.exists())
                return
        [cert] = json.loads((self.data / "state.json").read_text())["certs"]
        if busy:
            self.assertEqual(cert["status"], "skipped")
        elif prepare_fails:
            self.assertEqual(cert["status"], "error")
            self.assertIn("hosted fallback for generic", result.stdout)
            self.assertFalse(evidence.exists())
        else:
            self.assertEqual(cert["status"], "pass")
            self.assertEqual(evidence.read_text(), "cached wheel")
        self.assertTrue((checkout / "out/certify").is_dir())
        self.assertFalse((checkout / "out/certify/inputs").is_symlink())

    def test_issue_38_routed_local_cert_installs_selected_environments_and_links_inputs(self):
        self.routed_checkout(remote=False)

    def test_issue_38_routed_remote_cert_prepares_exact_head_with_host_override(self):
        self.routed_checkout(remote=True)

    def test_issue_38_routed_remote_cert_cleans_up_partial_preparation(self):
        self.routed_checkout(remote=True, prepare_fails=True)

    def test_issue_38_busy_remote_cert_falls_back_without_running_certifier(self):
        self.routed_checkout(remote=True, busy="initial", cert_host_wait=0)

    def test_issue_38_remote_cert_cleans_up_if_host_becomes_busy(self):
        self.routed_checkout(remote=True, busy="after-prepare")

    def setup_routed_cert(self, *, layers=("generic",), extra_cert="", extra_hosts="", slots_block=None):
        _, head = self.create_git("feature.txt")
        self.git("push", "origin", "HEAD:refs/pull/7/head")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.fake_draft(head, statuses=[], base=base)
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        ran = self.root / "cert-command"
        router = (
            f"import json, sys; print(json.dumps({dict(layers=list(layers))!r} "
            "| dict(base=sys.argv[1], head=sys.argv[2])))"
        )
        slots = slots_block if slots_block is not None else 'generic = ["local"]\n'
        with self.config.open("a") as config:
            config.write(f"""
[certification]
ready_router = {json.dumps([sys.executable, "-c", router, "{base}", "{head}"])}
local_command = [{json.dumps(sys.executable)}, "-c", "from pathlib import Path; import sys; Path(sys.argv[1]).write_text(sys.argv[2])", {json.dumps(str(ran))}, "{{layer}}"]
{extra_cert}[certification.slots]
{slots}[hosts.local]
platform = "linux-x64"
slots = 1
{extra_hosts}""")
        return head, base, ran

    def test_routed_cert_waits_for_busy_host_lock_before_falling_back(self):
        head, base, ran = self.setup_routed_cert(
            extra_cert="cert_host_wait = 5\ncert_host_poll = 0.05\n"
        )
        locks = self.data / "locks"
        locks.mkdir(parents=True, exist_ok=True)
        with (locks / "cert-host-local-0.lock").open("a") as lock_file:
            fcntl.flock(lock_file, fcntl.LOCK_EX | fcntl.LOCK_NB)
            proc = subprocess.Popen(
                self.argv("cert-pr", "7", "--head", head),
                cwd=self.root,
                env=self.env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            assert proc.stdout is not None
            try:
                first_line = proc.stdout.readline()
                self.assertIn("waiting for local", first_line)
                fcntl.flock(lock_file, fcntl.LOCK_UN)
                rest_out, stderr = proc.communicate(timeout=10)
            except BaseException:
                proc.kill()
                proc.communicate()
                raise
        stdout = first_line + rest_out
        self.assertEqual(proc.returncode, 0, stderr)
        self.assertEqual(stdout.count("waiting for local"), 1, stdout)
        self.assertNotIn("hosted fallback", stdout)
        self.assertEqual(ran.read_text(), "generic")
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": []})

    def test_routed_cert_waits_for_busy_cert_capacity_then_runs_locally(self):
        counter = self.root / "admission-count"
        check = (
            f"from pathlib import Path; p = Path({str(counter)!r}); "
            "n = int(p.read_text()) + 1 if p.exists() else 1; "
            "p.write_text(str(n)); raise SystemExit(0 if n >= 3 else 1)"
        )
        head, base, ran = self.setup_routed_cert(
            extra_cert="cert_host_wait = 5\ncert_host_poll = 0.05\n",
            extra_hosts=f"cert_admission = {json.dumps([sys.executable, '-c', check])}\n",
        )
        result = self.command("cert-pr", "7", "--head", head, timeout=10)
        self.assertEqual(result.stdout.count("waiting for local"), 1, result.stdout)
        self.assertNotIn("hosted fallback", result.stdout)
        self.assertEqual(ran.read_text(), "generic")
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": []})

    def test_routed_cert_falls_back_after_bounded_host_wait_expires(self):
        head, base, ran = self.setup_routed_cert(
            extra_cert="cert_host_wait = 0.25\ncert_host_poll = 0.05\n"
        )
        locks = self.data / "locks"
        locks.mkdir(parents=True, exist_ok=True)
        with (locks / "cert-host-local-0.lock").open("a") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            result = self.command("cert-pr", "7", "--head", head, timeout=10)
        self.assertEqual(result.stdout.count("waiting for local"), 1, result.stdout)
        self.assertIn("hosted fallback for generic", result.stdout)
        self.assertFalse(ran.exists())
        self.assertFalse((self.root / "wt-cert7").exists())
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": ["generic"]})

    def test_routed_cert_stops_waiting_when_head_moves(self):
        head, base, ran = self.setup_routed_cert(
            extra_cert="cert_host_wait = 5\ncert_host_poll = 0.05\n"
        )
        locks = self.data / "locks"
        locks.mkdir(parents=True, exist_ok=True)
        with (locks / "cert-host-local-0.lock").open("a") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            proc = subprocess.Popen(
                self.argv("cert-pr", "7", "--head", head),
                cwd=self.root,
                env=self.env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            assert proc.stdout is not None
            try:
                first_line = proc.stdout.readline()
                self.assertIn("waiting for local", first_line)
                moved_at = time.monotonic()
                self.fake_draft("b" * 40, statuses=[], base=base)
                _, stderr = proc.communicate(timeout=10)
            except BaseException:
                proc.kill()
                proc.communicate()
                raise
        self.assertEqual(proc.returncode, 1)
        self.assertLess(time.monotonic() - moved_at, 3.0)
        self.assertIn("head changed", stderr)
        self.assertFalse(ran.exists())
        self.assertFalse((self.root / "wt-cert7").exists())
        self.assertFalse((self.data / "cert-plans" / f"7-{head}-{base}.json").exists())

    def test_routed_cert_does_not_wait_when_no_local_host_maps_to_layer(self):
        head, base, ran = self.setup_routed_cert(
            layers=("generic", "macos-arm64"),
            extra_cert="cert_host_wait = 600\ncert_host_poll = 30\n",
        )
        started = time.monotonic()
        result = self.command("cert-pr", "7", "--head", head, timeout=10)
        self.assertLess(time.monotonic() - started, 5.0)
        self.assertNotIn("waiting for", result.stdout)
        self.assertIn("hosted fallback for macos-arm64", result.stdout)
        self.assertEqual(ran.read_text(), "generic")
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": ["macos-arm64"]})

    def test_routed_cert_runs_two_layers_sequentially_on_single_slot_host(self):
        _, head = self.create_git("feature.txt")
        self.git("push", "origin", "HEAD:refs/pull/7/head")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.fake_draft(head, statuses=[], base=base)
        coord = self.root / "agent-coord"
        coord.write_text("#!/bin/sh\nprintf '{}\\n'\n")
        coord.chmod(0o700)
        ran = self.root / "cert-layers"
        router = (
            "import json, sys; print(json.dumps("
            "{'layers': ['generic', 'linux-x64'], 'base': sys.argv[1], 'head': sys.argv[2]}))"
        )
        record = (
            "from pathlib import Path; import sys; "
            "p = Path(sys.argv[1]); "
            "p.write_text((p.read_text() if p.exists() else '') + sys.argv[2] + '\\n')"
        )
        with self.config.open("a") as config:
            config.write(f"""
[certification]
cert_host_wait = 5
cert_host_poll = 0.05
ready_router = {json.dumps([sys.executable, "-c", router, "{base}", "{head}"])}
local_command = [{json.dumps(sys.executable)}, "-c", {json.dumps(record)}, {json.dumps(str(ran))}, "{{layer}}"]
[certification.layers]
linux = "platform"
[certification.slots]
generic = ["local"]
linux = ["local"]
[hosts.local]
platform = "linux-x64"
slots = 1
""")
        result = self.command("cert-pr", "7", "--head", head, timeout=10)
        self.assertNotIn("hosted fallback", result.stdout)
        self.assertEqual(ran.read_text().splitlines(), ["generic", "linux-x64"])
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": []})

    def test_admit_cert_host_does_not_retry_after_deadline_expires(self):
        import remote

        # Case 1: sleeping the remaining wait budget reaches the deadline;
        # neither check_cert_plan nor _try_admit_cert_host is called after expiry.
        now = 100.0

        def advance(seconds):
            nonlocal now
            now += seconds

        with (
            mock.patch.object(remote.time, "monotonic", side_effect=lambda: now),
            mock.patch.object(remote.time, "sleep", side_effect=advance) as sleep,
            mock.patch.object(remote, "check_cert_plan") as check_plan,
            mock.patch.object(
                remote, "_try_admit_cert_host", return_value=("local", [])
            ) as try_admit,
            ExitStack() as stack,
        ):
            admitted = remote.admit_cert_host(
                7,
                "generic",
                [("generic", ["local"])],
                "a" * 40,
                "b" * 40,
                False,
                stack,
                wait_seconds=10,
                poll_seconds=30,
                initial_busy=["local"],
            )
        self.assertIsNone(admitted)
        sleep.assert_called_once_with(10.0)
        check_plan.assert_not_called()
        try_admit.assert_not_called()

        # Case 2: first probe is busy when initial_busy is None, then sleeping
        # the remaining budget expires the deadline before any retry.
        now = 200.0
        with (
            mock.patch.object(remote.time, "monotonic", side_effect=lambda: now),
            mock.patch.object(remote.time, "sleep", side_effect=advance) as sleep,
            mock.patch.object(remote, "check_cert_plan") as check_plan,
            mock.patch.object(
                remote,
                "_try_admit_cert_host",
                side_effect=[(None, ["local"]), ("local", [])],
            ) as try_admit,
            ExitStack() as stack,
        ):
            admitted = remote.admit_cert_host(
                7,
                "generic",
                [("generic", ["local"])],
                "a" * 40,
                "b" * 40,
                False,
                stack,
                wait_seconds=10,
                poll_seconds=30,
            )
        self.assertIsNone(admitted)
        sleep.assert_called_once_with(10.0)
        check_plan.assert_not_called()
        self.assertEqual(try_admit.call_count, 1)

        # Case 3: deadline is not expired before check_cert_plan, but expires
        # during check_cert_plan; admission is not retried afterward.
        now = 300.0

        def slow_check(*_args):
            nonlocal now
            now += 6.0

        with (
            mock.patch.object(remote.time, "monotonic", side_effect=lambda: now),
            mock.patch.object(remote.time, "sleep", side_effect=advance) as sleep,
            mock.patch.object(
                remote, "check_cert_plan", side_effect=slow_check
            ) as check_plan,
            mock.patch.object(
                remote, "_try_admit_cert_host", return_value=("local", [])
            ) as try_admit,
            ExitStack() as stack,
        ):
            admitted = remote.admit_cert_host(
                7,
                "generic",
                [("generic", ["local"])],
                "a" * 40,
                "b" * 40,
                False,
                stack,
                wait_seconds=10,
                poll_seconds=4,
                initial_busy=["local"],
            )
        self.assertIsNone(admitted)
        sleep.assert_called_once_with(4.0)
        self.assertEqual(check_plan.call_count, 1)
        try_admit.assert_not_called()

    def test_routed_cert_cancels_busy_host_waiters_when_worktree_lock_is_blocked(self):
        head, base, ran = self.setup_routed_cert(
            layers=("generic", "linux-x64"),
            extra_cert=(
                "cert_host_wait = 600\n"
                "cert_host_poll = 30\n"
                "[certification.layers]\n"
                'linux = "platform"\n'
            ),
            slots_block='generic = ["local"]\nlinux = ["busy-linux"]\n',
            extra_hosts=(
                "[hosts.busy-linux]\n"
                'platform = "linux-x64"\n'
                "slots = 1\n"
            ),
        )
        locks = self.data / "locks"
        locks.mkdir(parents=True, exist_ok=True)
        with (
            (locks / "cert-host-busy-linux-0.lock").open("a") as host_lock,
            (locks / "worktree-pr-7.lock").open("a") as wt_lock,
        ):
            fcntl.flock(host_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            fcntl.flock(wt_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            started = time.monotonic()
            result = self.command("cert-pr", "7", "--head", head, timeout=10)
        self.assertLess(time.monotonic() - started, 5.0)
        self.assertIn("hosted fallback for generic, linux-x64", result.stdout)
        self.assertFalse(ran.exists())
        self.assertFalse((self.root / "wt-cert7").exists())
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": ["generic", "linux-x64"]})

    def install_flaky_fetch_git(self, fail_count):
        real_git = shutil.which("git")
        self.assertIsNotNone(real_git)
        attempts = self.root / "git-fetch-attempts"
        wrapper = self.root / "git"
        wrapper.write_text(
            f"#!{sys.executable}\n"
            "import os, sys\n"
            "from pathlib import Path\n"
            f"real_git = {real_git!r}\n"
            f"attempts = Path({str(attempts)!r})\n"
            "if len(sys.argv) > 1 and sys.argv[1] == 'fetch':\n"
            "    n = int(attempts.read_text()) + 1 if attempts.exists() else 1\n"
            "    attempts.write_text(str(n))\n"
            f"    if n <= {fail_count}:\n"
            "        print(\"error: cannot lock ref 'refs/remotes/origin/trunk': "
            "is at 1111111111111111111111111111111111111111 but expected "
            "2222222222222222222222222222222222222222\", file=sys.stderr)\n"
            "        raise SystemExit(1)\n"
            "os.execv(real_git, [real_git, *sys.argv[1:]])\n"
        )
        wrapper.chmod(0o700)
        return attempts

    def test_router_layers_retries_transient_git_fetch_lock_failure(self):
        head, base, ran = self.setup_routed_cert()
        attempts = self.install_flaky_fetch_git(fail_count=2)
        result = self.command("cert-pr", "7", "--head", head, timeout=15)
        self.assertEqual(int(attempts.read_text()), 3)
        self.assertNotIn("hosted fallback", result.stdout)
        self.assertEqual(ran.read_text(), "generic")
        plan = json.loads((self.data / "cert-plans" / f"7-{head}-{base}.json").read_text())
        self.assertEqual(plan, {"outcome": "complete", "hosted": []})

    def test_router_unavailable_exits_nonzero_without_saving_complete_plan(self):
        head, base, ran = self.setup_routed_cert()
        plan_path = self.data / "cert-plans" / f"7-{head}-{base}.json"
        attempts = self.install_flaky_fetch_git(fail_count=10)
        failed = self.command("cert-pr", "7", "--head", head, check=False, timeout=15)
        self.assertEqual(failed.returncode, 1)
        self.assertEqual(int(attempts.read_text()), 4)
        self.assertIn("ready router unavailable", failed.stderr)
        self.assertIn("cannot lock ref", failed.stderr)
        self.assertFalse(plan_path.exists())
        self.assertFalse(ran.exists())
        # Once the fetch/router recovers, a later run certifies locally instead of seeing a settled fallback plan.
        (self.root / "git").unlink()
        recovered = self.command("cert-pr", "7", "--head", head, timeout=15)
        self.assertNotIn("hosted fallback", recovered.stdout)
        self.assertEqual(ran.read_text(), "generic")
        self.assertEqual(
            json.loads(plan_path.read_text()), {"outcome": "complete", "hosted": []}
        )

    def test_router_command_failure_exits_nonzero_without_saving_complete_plan(self):
        _, head = self.create_git("feature.txt")
        self.git("push", "origin", "HEAD:refs/pull/7/head")
        self.git("switch", "trunk")
        base = self.git("rev-parse", "HEAD")
        self.fake_draft(head, statuses=[], base=base)
        with self.config.open("a") as config:
            config.write(f"""
[certification]
ready_router = [{json.dumps(sys.executable)}, "-c", "import sys; print('router boom', file=sys.stderr); raise SystemExit(2)"]
[certification.slots]
generic = ["local"]
[hosts.local]
""")
        failed = self.command("cert-pr", "7", "--head", head, check=False, timeout=10)
        self.assertEqual(failed.returncode, 1)
        self.assertIn("ready router unavailable", failed.stderr)
        self.assertIn("router boom", failed.stderr)
        self.assertFalse((self.data / "cert-plans" / f"7-{head}-{base}.json").exists())

    def test_1632_reconcile_leaves_live_routed_certification_running(self):
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()
        self.fake_gh("exit 91\n")
        ps = self.root / "ps"
        ps.write_text("#!/bin/sh\nprintf '%s\\n' 'python3 pr-coord --project gadgets cert-pr 7'\n")
        ps.chmod(0o700)
        existing = {"certs": [{"pr": 7, "target": "generic", "status": "running",
                               "pid": 42, "sha": "a" * 40}]}
        (self.data / "state.json").write_text(json.dumps(existing))
        self.command("reconcile")
        self.assertEqual(json.loads((self.data / "state.json").read_text()), existing)

    def test_1632_mergeable_behind_only_refreshes_for_generated_overlap(self):
        self.create_git()
        common = self.git("rev-parse", "HEAD^")
        self.git("switch", "-c", "clean-base", common)
        (self.checkout / "separate.txt").write_text("unrelated")
        self.git("add", "separate.txt")
        self.git("commit", "-m", "unrelated main advancement")
        clean_base = self.git("rev-parse", "HEAD")
        (self.checkout / "generated.txt").write_text("changed on branch")
        self.git("commit", "-am", "identical generated change on base")
        overlap_base = self.git("rev-parse", "HEAD")
        source = """import json, sys, runtime
runtime.P = runtime.Project('gadgets', config_file=sys.argv[1])
from train import refresh_requirements
for base in sys.argv[2:4]:
    conflicts, overlap = refresh_requirements(runtime.P.checkout, base, sys.argv[4])
    print(json.dumps([conflicts, sorted(overlap)]))
"""
        output = subprocess.run(
            [sys.executable, "-c", source, str(self.config), clean_base, overlap_base,
             self.git("rev-parse", "feature")],
            cwd=TOOL, text=True, capture_output=True, check=True,
        )
        self.assertEqual(
            [json.loads(line) for line in output.stdout.splitlines()],
            [[[], []], [[], ["generated.txt"]]],
        )

    def test_issue_43_retry_refreshes_only_when_main_fixed_the_failure(self):
        self.create_git()
        self.git("switch", "trunk")
        fork = self.git("merge-base", "trunk", "feature")
        first = self.git("rev-parse", "trunk")  # main after the fork, before the fix
        self.git("commit", "--allow-empty", "-m", "fix the red test on main")
        self.git("push", "origin", "trunk")
        tip = self.git("rev-parse", "HEAD")
        head = self.git("rev-parse", "feature")
        source = """import json, sys, runtime
runtime.P = runtime.Project('gadgets', config_file=sys.argv[1])
import train
calls = []
train.status = lambda *a: calls.append(['status', a[1]])
train.refresh_to_draft = lambda n, wt, branch, head, active: calls.append(
    ['refresh', n, branch, head])
handled = train.refresh_if_main_fixed(
    7, 'wt', 'feature', sys.argv[2], json.loads(sys.argv[3]),
    stacked=sys.argv[4] == 'stacked', active=lambda: True)
print(json.dumps([handled, calls]))
"""
        history_file = self.root / "main-history.json"
        gh = self.root / "gh"
        gh.write_text(
            f"#!{sys.executable}\nimport json, re, sys\n"
            f"history = json.load(open({str(history_file)!r}))\n"
            "path = next((a for a in sys.argv if '/check-runs' in a), '')\n"
            "sha = re.search(r'commits/([0-9a-f]+)/check-runs', path)\n"
            "if not sha or sha[1] not in history:\n"
            "    sys.exit(1)\n"
            "print(json.dumps([{'check_runs': history[sha[1]]}]))\n"
        )
        gh.chmod(0o755)
        self.env["PATH"] = f"{self.root}{os.pathsep}{self.env['PATH']}"
        rows = [
            {"name": "required", "bucket": "fail"},
            {"name": "unit", "bucket": "fail"},
            {"name": "lint", "bucket": "pass"},
        ]

        def run(history, rows=rows, stacked=""):
            history_file.write_text(json.dumps(history))
            out = subprocess.run(
                [sys.executable, "-c", source, str(self.config), head,
                 json.dumps(rows), stacked],
                cwd=TOOL, env=self.env, text=True, capture_output=True, check=True,
            )
            return json.loads(out.stdout)

        def runs(conclusion, *names, status="completed"):
            return [
                {"name": name, "status": status, "conclusion": conclusion}
                for name in names
            ]

        red = runs("failure", "required", "unit")
        green = runs("success", "required", "unit")
        # Main was red at the PR's merge-base and is green now: refresh with main.
        handled, calls = run({fork: red, first: red, tip: green})
        self.assertTrue(handled)
        self.assertEqual(calls[0][:2], ["status", "fixing"])
        self.assertEqual(calls[-1], ["refresh", 7, "feature", head])
        # A pending main tip falls back to the latest completed main commit.
        pending = runs(None, "required", "unit", status="in_progress")
        handled, calls = run({fork: red, first: green, tip: pending})
        self.assertTrue(handled)
        # Stacked PRs are never refreshed by the train.
        self.assertEqual(run({fork: red, tip: green}, stacked="stacked"), [False, []])
        # The checks passed on main at the merge-base: a real PR failure, recheck.
        self.assertEqual(run({fork: green, tip: green}), [False, []])
        # Main is still red for one of the checks: recheck, do not refresh.
        still_red = runs("success", "required") + runs("failure", "unit")
        self.assertEqual(run({fork: red, tip: still_red}), [False, []])
        # A failing check main never ran is not main's failure.
        extra = [*rows, {"name": "extra", "bucket": "fail"}]
        self.assertEqual(run({fork: red, tip: green}, extra), [False, []])
        # Unreadable main history never refreshes.
        self.assertEqual(run({tip: green}), [False, []])

    def git(self, *args, cwd=None):
        return subprocess.run(
            ["git", *args],
            cwd=cwd or self.checkout,
            env=self.env,
            check=True,
            capture_output=True,
            text=True,
        ).stdout.strip()

    def create_git(self, name="generated.txt", *, branch="feature"):
        remote = self.root / "remote.git"
        self.git("init", "--bare", "--initial-branch=trunk", str(remote), cwd=self.root)
        self.git("clone", str(remote), str(self.checkout), cwd=self.root)
        self.git("config", "user.email", "test@example.invalid")
        self.git("config", "user.name", "Test")
        (self.checkout / name).write_text("initial")
        self.git("add", ".")
        self.git("commit", "-m", "base")
        self.git("push", "origin", "trunk")
        self.git("switch", "-c", branch)
        (self.checkout / name).write_text("changed on branch")
        self.git("commit", "-am", "changes in generated file")
        self.git("push", "origin", branch)
        head = self.git("rev-parse", "HEAD")
        self.git("switch", "trunk")
        self.git("rm", name)
        self.git("commit", "-m", "remove stale generated output")
        self.git("push", "origin", "trunk")
        self.git("switch", branch)
        return remote, head

    def fake_review(self, head, *, queued):
        path = self.root / "gh"
        review = dict(
            state="OPEN",
            isDraft=False,
            baseRefName="trunk",
            headRefOid=head,
            isCrossRepository=False,
            author={"login": "owner"},
            labels={"nodes": [], "pageInfo": {"hasNextPage": False}},
            mergeQueueEntry={"position": 1} if queued else None,
        )
        data = {"data": {"repository": {"pullRequest": review}}}
        path.write_text(
            f"#!{sys.executable}\nimport sys\n"
            "assert sys.argv[1:3] == ['api', 'graphql'], sys.argv\n"
            'assert \'owner:"example",name:"gadgets"\' in sys.argv[-1], sys.argv\n'
            f"print({json.dumps(data)!r})\n"
        )
        path.chmod(0o700)
        self.env["PATH"] = str(self.root) + os.pathsep + os.environ["PATH"]

    def refresh(self):
        source = """import sys
from pathlib import Path
import runtime
runtime.P = runtime.Project('gadgets', config_file=sys.argv[1], data_dir=sys.argv[2], required=True)
runtime.P.prepare()
from train import refresh
print(refresh(7, Path(sys.argv[3]), 'feature'))
"""
        output = subprocess.run(
            [
                sys.executable,
                "-c",
                source,
                str(self.config),
                str(self.data),
                str(self.checkout),
            ],
            cwd=TOOL,
            env=self.env,
            capture_output=True,
            text=True,
            check=True,
        )
        return output.stdout.strip()

    def test_train_never_pushes_enqueued_head_or_discards_unpushed_merge(self):
        remote, head = self.create_git()
        self.fake_review(head, queued=True)
        self.assertEqual(self.refresh(), "queued")
        merged = self.git("rev-parse", "HEAD")
        self.assertNotEqual(merged, head)
        self.assertEqual(
            self.git("--git-dir", str(remote), "rev-parse", "feature"), head
        )
        self.fake_review(head, queued=False)
        self.assertEqual(self.refresh(), "True")
        self.assertEqual(
            self.git("--git-dir", str(remote), "rev-parse", "feature"), merged
        )
        self.assertFalse((self.checkout / "generated.txt").exists())

    def test_busy_remote_quick_gate_falls_back_without_synchronizing(self):
        remote, head = self.create_git()
        self.fake_review(head, queued=False)
        ran = self.root / "local-quick-gate"
        reached = self.root / "remote-admission-checked"
        config = self.config.read_text()
        config = config[: config.index("quick_tests")]
        self.config.write_text(
            config
            + f"""
quick_host = "worker"
quick_gate = [{json.dumps(sys.executable)}, "-c", "from pathlib import Path; import sys; Path(sys.argv[1]).touch()", {json.dumps(str(ran))}]
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
rt_admission = ["agent-coord", "check", "--cores", "4", "--mem", "8G"]
[remote_tests]
prepare = ["must-not-run"]
"""
        )
        ssh = self.root / "ssh"
        ssh.write_text(
            f"""#!{sys.executable}
import sys
from pathlib import Path
if not sys.argv[-1].startswith("agent-coord check "):
    raise SystemExit("remote preparation or testing was attempted")
Path({str(reached)!r}).touch()
raise SystemExit(1)
"""
        )
        ssh.chmod(0o700)
        result = self.command(
            "rt",
            "worker",
            str(self.checkout),
            "--admit-now",
            "--",
            "false",
            check=False,
        )
        self.assertEqual(result.returncode, 75, result.stderr)
        self.assertTrue(reached.exists())
        self.assertFalse(ran.exists())
        reached.unlink()
        self.assertEqual(self.refresh(), "True")
        self.assertTrue(reached.exists())
        self.assertTrue(ran.exists())
        self.assertNotEqual(
            self.git("--git-dir", str(remote), "rev-parse", "feature"), head
        )

    def test_rt_refuses_third_identical_failure_before_preparing_the_worker(self):
        self.create_git()
        self.fake_gh()
        calls = self.root / "remote-calls"
        with self.config.open("a") as config:
            config.write("""
[hosts.worker]
ssh = "worker"
rt = true
checkout = "~/src/gadgets"
[remote_tests]
prepare = ["prepare-worker"]
""")
        for executable, body in {
            "rsync": "exit 0",
            "ssh": f"""printf '%s\\n' "$*" >> {str(calls)!r}
case "$*" in *failing-command) exit 42 ;; *) exit 0 ;; esac""",
        }.items():
            path = self.root / executable
            path.write_text(f"#!/bin/sh\n{body}\n")
            path.chmod(0o700)
        args = ("rt", "worker", str(self.checkout), "--")
        for _ in range(2):
            result = self.command(*args, "failing-command", check=False)
            self.assertEqual(result.returncode, 42, result.stderr)
        before = calls.read_text()
        self.assertEqual(before.count("prepare-worker"), 2)
        result = self.command(*args, "failing-command", check=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("third identical attempt refused", result.stderr)
        self.assertEqual(calls.read_text(), before)
        logs = sorted((self.data / "logs").glob("retry-rt-*.log"))
        self.assertEqual(len(logs), 2)
        for log in logs:
            self.assertIn(str(log), result.stderr)
        self.command(*args, "different-command")
        self.assertIn("different-command", calls.read_text())

    def test_train_rechecks_transient_enqueue_rejection_and_parks_after_two(self):
        import landing
        import train

        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()
        head = "a" * 40
        row = {
            "state": "OPEN",
            "isDraft": False,
            "headRefOid": head,
            "baseRefName": "trunk",
            "author": {"login": "owner"},
            "isCrossRepository": False,
            "labels": {"nodes": [], "pageInfo": {"hasNextPage": False}},
            "reviewThreads": {"nodes": [], "pageInfo": {"hasNextPage": False}},
            "reviewDecision": None,
            "mergeQueueEntry": None,
            "mergeable": "MERGEABLE",
            "mergeStateStatus": "CLEAN",
        }
        with (
            mock.patch("runtime.P", project),
            mock.patch(
                "stack_landing.gh",
                return_value=subprocess.CompletedProcess([], 0, "HTTP/2 200 OK\n\n[]", ""),
            ),
            mock.patch.object(train, "P", project),
            mock.patch.object(landing, "P", project),
            mock.patch.object(landing, "review", return_value=row) as read,
            mock.patch.object(train, "review", return_value=row),
            mock.patch.object(
                landing, "checks", side_effect=[(False, False, []), (True, False, [])]
            ) as checks,
            mock.patch.object(
                landing, "gh", return_value=subprocess.CompletedProcess([], 0)
            ) as merge,
            mock.patch.object(train, "sh", return_value=(0, "")),
            mock.patch.object(train.time, "sleep") as delay,
        ):
            self.assertTrue(train.enqueue_checked(7, head))
            merge.assert_called_once()
            delay.assert_called_once()

            checks.side_effect = None
            checks.return_value = (False, False, [])
            with self.assertRaisesRegex(
                RuntimeError, "third identical attempt refused"
            ):
                train.enqueue_checked(8, head)
            reads = checks.call_count
            with self.assertRaisesRegex(RuntimeError, "Previous logs:"):
                train.enqueue_checked(8, head)
            self.assertEqual(checks.call_count, reads)

            checks.side_effect = [(False, False, []), (True, False, [])]
            read.side_effect = [row, dict(row, headRefOid="b" * 40)]
            self.assertFalse(train.enqueue_checked(9, head))
            self.assertEqual(merge.call_count, 1)

    def test_issue_37_unstable_head_needs_a_passing_gate_and_only_local_failures(self):
        import landing

        self.checkout.mkdir()
        with self.config.open("a") as config:
            config.write(
                f'\npr_checks_ready = ["{sys.executable}", "-c", '
                "\"import json,sys; raise SystemExit(not any(r['bucket'] == 'pass' "
                "and r['name'] == 'required' for r in json.load(sys.stdin)))\"]\n"
            )
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()
        head = "a" * 40
        pr = {
            "state": "OPEN",
            "isDraft": False,
            "headRefOid": head,
            "baseRefName": "trunk",
            "author": {"login": "owner"},
            "isCrossRepository": False,
            "labels": {"nodes": [], "pageInfo": {"hasNextPage": False}},
            "reviewThreads": {"nodes": [], "pageInfo": {"hasNextPage": False}},
            "reviewDecision": None,
            "mergeQueueEntry": None,
            "mergeable": "MERGEABLE",
            "mergeStateStatus": "UNSTABLE",
        }
        cases = json.loads(
            (TOOL / "fixtures" / "hosted-fallback-rollup.json").read_text()
        )
        merge = self.root / "merge"
        args_fixture = self.root / "scenario.json"
        fake = self.root / "gh"
        fake.write_text(
            f"""#!{sys.executable}
import json, sys
from pathlib import Path
args = sys.argv[1:]
case = json.loads(Path({str(args_fixture)!r}).read_text())
if args[0] == "api" and args[-1].endswith("/stacks?pull_request=7"):
    print("HTTP/2 200 OK\\n\\n[]")
elif args[:2] == ["api", "graphql"]:
    if "pullRequest(number:7)" in args[3]:
        data = {{"pullRequest": {pr!r}}}
    else:
        assert 'object(oid:"{head}")' in args[3], args
        page = 1 if 'after:"next"' in args[3] else 0
        more = page + 1 < len(case["pages"])
        data = {{"object": {{"oid": "b" * 40 if case.get("wrong_head") else "{head}",
            "statusCheckRollup": {{"contexts": {{"nodes": case["pages"][page],
                "pageInfo": {{"hasNextPage": more, "endCursor": "next" if more else None}}}}}}}}}}
    print(json.dumps({{"data": {{"repository": data}}}}))
elif args[:2] == ["pr", "checks"]:
    print(json.dumps([{{"name": "required", "bucket": case.get("gate", "pass")}}]))
elif args[:2] == ["pr", "merge"]:
    Path({str(merge)!r}).write_text(args[args.index("--match-head-commit") + 1])
else:
    raise SystemExit(f"unexpected fake gh invocation: {{args}}")
"""
        )
        fake.chmod(0o700)
        path = f"{self.root}{os.pathsep}{os.environ['PATH']}"
        with (
            mock.patch("runtime.P", project),
            mock.patch.object(landing, "P", project),
            mock.patch("stack_landing.P", project),
            mock.patch.dict(os.environ, {"PATH": path}),
        ):
            for case in cases:
                with self.subTest(case=case["name"]):
                    merge.unlink(missing_ok=True)
                    args_fixture.write_text(json.dumps(case))
                    outcome, _, _ = landing.enqueue_result(7, head)
                    if case.get("enqueue"):
                        self.assertIs(outcome, landing.EnqueueResult.QUEUED)
                        self.assertEqual(merge.read_text(), head)
                    else:
                        self.assertIsNot(outcome, landing.EnqueueResult.QUEUED)
                        self.assertFalse(merge.exists())

    def test_train_waits_for_github_to_report_its_own_push(self):
        import train

        reported = iter(["old", "old", "pushed"])
        with (
            mock.patch.object(
                train, "pr_info", lambda n: {"headRefOid": next(reported)}
            ),
            mock.patch.object(train.time, "sleep"),
        ):
            self.assertEqual(train.settled_head(7, "pushed"), "pushed")
        with (
            mock.patch.object(
                train, "pr_info", lambda n: {"headRefOid": "someone-else"}
            ),
            mock.patch.object(train.time, "sleep"),
        ):
            self.assertEqual(train.settled_head(7, "pushed"), "someone-else")

    def test_train_settled_head_retries_a_failed_pr_read(self):
        import train

        reported = iter([None, {"headRefOid": "pushed"}])
        with (
            mock.patch.object(train, "pr_info", lambda n: next(reported)),
            mock.patch.object(train.time, "sleep"),
        ):
            self.assertEqual(train.settled_head(7, "pushed"), "pushed")
        with (
            mock.patch.object(train, "pr_info", lambda n: None),
            mock.patch.object(train.time, "sleep"),
            self.assertRaisesRegex(RuntimeError, "could not read PR state"),
        ):
            train.settled_head(7, "pushed")

    def test_train_stops_after_two_identical_failures_across_handoffs(self):
        import train

        calls, asked = [], []
        project = Project("gadgets", config_file=self.config, data_dir=self.data)
        project.prepare()

        def flaky(entry):
            calls.append(entry["head"])
            if entry["head"] == "old":
                raise subprocess.CalledProcessError(1, ["gh", "pr", "diff"])

        with (
            mock.patch.object(train, "P", project),
            mock.patch("runtime.P", project),
            mock.patch.object(train, "land", flaky),
            mock.patch.object(train, "need_agent", lambda n, why: asked.append(why)),
            mock.patch.object(train, "sh", return_value=(0, "")),
            mock.patch.object(train.time, "sleep"),
            mock.patch.object(
                train, "pr_info", return_value={"headRefOid": "old"}
            ) as info,
        ):
            entry = {"pr": 7, "worktree": "wt"}
            train.land_safely(entry, attempts=1)
            train.land_safely(entry, attempts=1)
            train.land_safely(entry)
            self.assertEqual(calls, ["old", "old"])
            self.assertIn("third identical attempt refused", asked[-1])
            logs = sorted((self.data / "logs").glob("retry-train-land-*.log"))
            self.assertEqual(len(logs), 2)
            for log in logs:
                self.assertIn(str(log), asked[-1])
            info.return_value = {"headRefOid": "new"}
            train.land_safely(entry)
            self.assertEqual(calls[-1], "new")

    def test_remote_test_status_uses_a_command_the_cli_accepts(self):
        import remote

        calls = []
        with mock.patch.object(remote, "run", lambda argv, **k: calls.append(argv)):
            remote.record("run-state", "rt-1", "done")
        self.assertIn("run-state", calls[0])
        result = self.command(
            "run-state", "rt-1", "running", "--machine", "worker", check=False
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn('record("run",', (TOOL / "remote.py").read_text())

    def test_train_retries_cancellations_only_not_timeouts_or_test_failures(self):
        jobs = [
            {"name": "required", "conclusion": "failure"},
            {"name": "one", "conclusion": "cancelled"},
        ]
        self.assertTrue(only_cancelled_jobs(jobs, {"required"}))
        for result in ("failure", "timed_out", "action_required", None):
            self.assertFalse(
                only_cancelled_jobs(
                    [*jobs, {"name": "tests", "conclusion": result}], {"required"}
                )
            )

    def test_queue_rebuild_retry_waits_for_hold_and_never_uses_a_different_head(self):
        state = self.root / "enqueue"
        gh = self.root / "gh"
        gh.write_text(
            f"""#!{sys.executable}
import json, os, sys
from pathlib import Path
kind, action, *rest = sys.argv[1:]
head = os.environ["TEST_PR_HEAD"]
p = Path({str(state)!r})
if kind == "pr" and action == "view":
    data = {{"state": "MERGED" if p.exists() else "OPEN", "headRefOid": head}}
elif kind == "api" and sys.argv[-1].endswith("/stacks?pull_request=7"):
    print("HTTP/2 200 OK\\n")
    data = []
elif kind == "api" and action == "graphql":
    pull = {{"mergeQueueEntry": None, "isDraft": False, "baseRefName": "trunk",
        "state": "OPEN", "author": {{"login": "owner"}}, "isCrossRepository": False,
        "labels": {{"nodes": [], "pageInfo": {{"hasNextPage": False}}}},
        "reviewThreads": {{"nodes": [], "pageInfo": {{"hasNextPage": False}}}},
        "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": None,
        "timelineItems": {{"nodes": [{{"reason": "failed_checks", "createdAt": "2026-01-01T00:00:00Z"}}]}}}}
    data = {{"data": {{"repository": {{"pullRequest": dict(pull, headRefOid=head)}}}}}}
elif kind == "run" and action == "list":
    data = [{{"databaseId": 10, "headBranch": "gh-readonly-queue/trunk/pr-7-a"}}]
elif kind == "run" and action == "view":
    data = {{"jobs":[{{"name":"test", "conclusion":"cancelled"}}]}}
elif kind == "pr" and action == "checks":
    data = [{{"name":"required", "bucket":"pass"}}]
elif kind == "pr" and action == "merge":
    p.write_text(rest[rest.index("--match-head-commit") + 1])
    data = {{}}
else:
    raise SystemExit(f"unexpected fake gh invocation: {{sys.argv}}")
print(json.dumps(data))
"""
        )
        gh.chmod(0o700)
        source = """
import sys
from unittest.mock import patch
from pathlib import Path
import runtime
runtime.P = runtime.Project('gadgets', config_file=Path(sys.argv[1]), data_dir=Path(sys.argv[2]))
runtime.P.prepare()
import train
hold = runtime.P.data / "locks/hold"
hold.touch()
def clock(_):
    hold.unlink(missing_ok=True)
with patch.object(train.time, "sleep", side_effect=clock):
    print(train.wait_merged_or_removed(7, "expected", "2026-01-01T00:00:00Z"))
"""
        for head in ("expected", "changed"):
            result = subprocess.run(
                [sys.executable, "-c", source, str(self.config), str(self.data)],
                cwd=TOOL,
                env={
                    **self.env,
                    "TEST_PR_HEAD": head,
                    "PATH": f"{self.root}{os.pathsep}{self.env.get('PATH', os.defpath)}",
                },
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            if head == "expected":
                self.assertEqual(state.read_text(), "expected")
                self.assertEqual(result.stdout.strip(), "True")
                state.unlink()
            else:
                self.assertFalse(state.exists())
                self.assertEqual(result.stdout.strip(), "False")
                rows = json.loads((self.data / "agent_questions.json").read_text())
                self.assertIn("could not safely enqueue", rows[0]["question"])

    def test_source_conflict_aborts_and_routes_to_coordinator(self):
        remote, head = self.create_git("source.txt")
        self.assertEqual(self.refresh(), "None")
        self.assertFalse((self.checkout / ".git/MERGE_HEAD").exists())
        self.assertEqual(
            self.git("--git-dir", str(remote), "rev-parse", "feature"), head
        )
        question = json.loads((self.data / "agent_questions.json").read_text())[0]
        self.assertIn("source.txt", question["question"])

    def test_collects_configured_local_junit_without_network_or_test_execution(self):
        worktree = self.root / "rt-pr-7"
        out = worktree / "custom-reports"
        out.mkdir(parents=True)
        (out / "suite.xml").write_text(
            '<testsuite><testcase classname="tests.test_example" name="test_one" time="1"/></testsuite>'
        )
        with self.config.open("a") as f:
            f.write(f"""
[hosts.local.junit]
rt_worktrees = [{json.dumps(str(worktree))}]
rt_xml = "custom-reports/*.xml"
""")
        self.command("reports", "--local-only")
        evidence = json.loads((self.data / "tests_inventory_reports.json").read_text())
        (report,) = evidence["reports"]
        self.assertEqual(
            (report["source"], report["lane"], report["sha"]),
            ("local", "remote test", ""),
        )
        self.assertEqual(
            report["tests"][0][:4], ["tests/test_example.py", "test_one", "pass", 1.0]
        )


if __name__ == "__main__":
    unittest.main()
