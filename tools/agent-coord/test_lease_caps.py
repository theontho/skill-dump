"""Tests for agent-coord's sampled lease caps (macOS):
python3 -m unittest -v test_lease_caps"""

import os
import subprocess
import sys
import time
import unittest
from unittest.mock import patch

if sys.platform == "win32":
    raise unittest.SkipTest("the sampled caps are for macOS")

import agent_coord as ac

GIB = 1024**3


class LeaseCapsMemoryTest(unittest.TestCase):
    def test_warns_once_over_mem_then_terms_and_kills_past_the_margin(self):
        caps = ac.LeaseCaps(cores=2, mem=GIB, total_cores=8)
        self.assertEqual(caps.step(0, {1: (0, GIB // 2)}), [])
        warn = caps.step(1, {1: (0, GIB + 1)})
        self.assertEqual([k for k, _ in warn], ["warn"])
        self.assertEqual(caps.step(2, {1: (0, GIB + 2)}), [])
        term = caps.step(3, {1: (0, GIB // 2), 2: (0, GIB)})  # summed over the tree
        self.assertEqual([k for k, _ in term], ["term"])
        self.assertEqual(caps.peak, GIB + GIB // 2)
        self.assertEqual(caps.step(4, {1: (0, 0)}), [])
        self.assertEqual([k for k, _ in caps.step(3 + caps.MEM_GRACE, {1: (0, 0)})], ["kill"])
        self.assertEqual(caps.step(20, {}), [])  # nothing left to kill

    def test_margin_is_configurable_and_never_below_mem(self):
        with patch.object(ac, "DARWIN_MEM_KILL", 0.5):
            self.assertEqual(ac.LeaseCaps(1, GIB, 8).kill_at, GIB)
        with patch.object(ac, "DARWIN_MEM_KILL", 2.0):
            self.assertEqual(ac.LeaseCaps(1, GIB, 8).kill_at, 2 * GIB)


class LeaseCapsCpuTest(unittest.TestCase):
    def run_for(self, caps, start, seconds, demand, cpu=0.0):
        """Feed one sample a second of a tree wanting demand cores, which
        gets duty of it; returns (actions, cpu, time)."""
        actions, t = [], start
        for _ in range(seconds):
            t += 1
            cpu += demand * caps.duty
            actions += caps.step(t, {1: (cpu, 0)})
        return actions, cpu, t

    def test_brief_bursts_are_not_throttled(self):
        caps = ac.LeaseCaps(cores=2, mem=GIB, total_cores=8)
        caps.step(0, {1: (0, 0)})
        actions, cpu, t = self.run_for(caps, 0, 2, demand=6)  # 12 + 8 core-s in 10 s
        actions += self.run_for(caps, t, 8, demand=1, cpu=cpu)[0]
        self.assertEqual(actions, [])
        self.assertEqual(caps.duty, 1.0)

    def test_sustained_overuse_is_throttled_to_the_lease_then_released(self):
        caps = ac.LeaseCaps(cores=2, mem=GIB, total_cores=8)
        caps.step(0, {1: (0, 0)})
        actions, cpu, t = self.run_for(caps, 0, 12, demand=8)
        self.assertEqual([k for k, _ in actions], ["throttle"])
        actions, cpu, t = self.run_for(caps, t, 20, demand=8, cpu=cpu)
        self.assertEqual(actions, [])
        self.assertAlmostEqual(caps.duty * 8, 2, delta=0.2)  # back to its 2 cores
        actions, cpu, t = self.run_for(caps, t, 10, demand=1, cpu=cpu)
        self.assertEqual([k for k, _ in actions], ["unthrottle"])
        self.assertEqual(caps.duty, 1.0)

    def test_exited_processes_and_new_ones_do_not_count_as_cpu(self):
        caps = ac.LeaseCaps(cores=1, mem=GIB, total_cores=8)
        caps.step(0, {1: (100.0, 0)})
        for t in range(1, 15):  # a new process each second, with prior CPU time
            caps.step(t, {(t + 1): (500.0, 0)})
        self.assertEqual(caps.duty, 1.0)

    def test_a_lease_of_the_whole_machine_is_never_throttled(self):
        caps = ac.LeaseCaps(cores=8, mem=GIB, total_cores=8)
        caps.step(0, {1: (0, 0)})
        self.assertEqual(self.run_for(caps, 0, 30, demand=8)[0], [])


@unittest.skipUnless(ac.DARWIN, "real macOS process trees")
class DarwinCapsTest(unittest.TestCase):
    def spawn(self, code):
        return subprocess.Popen([sys.executable, "-I", "-c", code])

    def test_stops_a_child_tree_over_its_memory(self):
        # The hog is a grandchild: the cap covers the whole tree.
        proc = self.spawn(
            "import subprocess, sys; subprocess.run([sys.executable, '-c', "
            "'import time; b = bytearray(400 << 20); b[::4096] = bytes(len(b[::4096])); "
            "b[::4096] = b\"\\\\1\" * len(b[::4096]); time.sleep(60)'])")
        notices = []
        caps = ac.DarwinCaps(proc.pid, 1, 100 * 1024**2,
                             notify=lambda kind, text: notices.append(kind)).start()
        try:
            proc.wait(timeout=30)
        finally:
            caps.close()
        self.assertEqual(caps.why, "memory-cap")
        self.assertIn("term", notices)
        self.assertGreater(caps.caps.peak, 300 * 1024**2)

    def test_throttles_a_spinning_tree_toward_its_cores(self):
        with patch.object(ac.LeaseCaps, "CPU_WINDOW", 3.0):
            proc = self.spawn(
                "import subprocess, sys, time\n"
                "for _ in range(3):\n"
                "    subprocess.Popen([sys.executable, '-c', 'while True: pass'])\n"
                "time.sleep(60)\n")
            notices = []
            caps = ac.DarwinCaps(proc.pid, 0.5, 4 * GIB,
                                 notify=lambda kind, text: notices.append(kind)).start()
            try:
                time.sleep(6)
                cpu0 = self.tree_cpu(proc.pid)
                time.sleep(6)
                rate = (self.tree_cpu(proc.pid) - cpu0) / 6
            finally:
                caps.close()
                for p in ac.psutil.Process(proc.pid).children(recursive=True):
                    p.kill()
                proc.kill()
                proc.wait()
        self.assertIn("throttle", notices)
        self.assertLess(rate, 1.2)  # 3 spinners held near half a core
        self.assertFalse(caps.stopped)

    def tree_cpu(self, pid):
        root, total = ac.psutil.Process(pid), 0.0
        for p in [root, *root.children(recursive=True)]:
            try:
                total += sum(p.cpu_times()[:2])
            except ac.psutil.Error:
                pass
        return total


class NoticeOpTest(unittest.TestCase):
    @unittest.skipUnless(sys.platform.startswith("linux") or ac.DARWIN, "needs the coordinator")
    def test_notice_reaches_the_lease_owner_from_agent_coord(self):
        import tempfile
        from pathlib import Path
        with tempfile.TemporaryDirectory() as tmp:
            c = ac.Coordinator(Path(tmp, "state.json"),
                               measure=lambda: {"vms": [], "busy": 0.0, "available": 64 * GIB},
                               cap=lambda: (8.0, 16 * GIB),
                               cpu_seconds=lambda pid: None, scope_memory=lambda pid: None)
            lease = c.handle({"op": "acquire", "agent": "a", "pid": os.getpid(), "cores": 1,
                              "mem": GIB, "label": "job", "exclusive": False, "locks": []})
            self.assertIn("sent", c.handle({"op": "notice", "id": lease["id"], "text": "over"}))
            self.assertIn("error", c.handle({"op": "notice", "id": "nope", "text": "over"}))
            inbox = c.handle({"op": "inbox", "agent": "a"})
        texts = [(m["from"], m["text"]) for m in inbox["messages"]]
        self.assertIn(("agent-coord", "over"), texts)


if __name__ == "__main__":
    unittest.main()
