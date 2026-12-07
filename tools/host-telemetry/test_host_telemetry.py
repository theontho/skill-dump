"""Fixture tests for host-telemetry parsers, storage tiers and summary math.

Everything here is pure Python and runs on Linux and macOS: the Linux sampler is
pointed at a fake /proc and /sys tree, and no service or real state is touched.
"""

import importlib.machinery
import importlib.util
import io
import json
import lzma
import os
import struct
import tempfile
import unittest
from contextlib import redirect_stdout
from datetime import UTC, datetime
from pathlib import Path

import collect_linux as lx
import collect_macos as mx
import power
import store

HERE = Path(__file__).resolve().parent
_loader = importlib.machinery.SourceFileLoader("host_telemetry_cli", str(HERE / "host-telemetry"))
_spec = importlib.util.spec_from_loader("host_telemetry_cli", _loader)
assert _spec is not None
cli = importlib.util.module_from_spec(_spec)
_loader.exec_module(cli)

DAY = 1796428800  # 2026-12-05T00:00:00Z

STAT_A = """cpu  1000 100 500 8000 200 50 50 0 0 0
cpu0 500 50 250 4000 100 25 25 0 0 0
cpu1 500 50 250 4000 100 25 25 0 0 0
intr 1 2 3
ctxt 99
processes 5000
procs_running 3
procs_blocked 1
"""
STAT_B = """cpu  1600 100 700 8100 300 50 50 0 0 0
cpu0 1050 50 300 4000 100 25 25 0 0 0
cpu1 550 50 400 4100 200 25 25 0 0 0
processes 5040
procs_running 5
procs_blocked 0
"""
MEMINFO = """MemTotal:       65536000 kB
MemFree:         1000000 kB
MemAvailable:   40960000 kB
Buffers:          102400 kB
Cached:         10240000 kB
SwapCached:            0 kB
SwapTotal:       8388608 kB
SwapFree:        7340032 kB
SReclaimable:    1024000 kB
"""
VMSTAT_A = "nr_free_pages 1\npswpin 100\npswpout 200\npgmajfault 10\n"
VMSTAT_B = "nr_free_pages 1\npswpin 150\npswpout 200\npgmajfault 30\n"
PSI_A = "some avg10=1.50 avg60=0.00 avg300=0.00 total=1000000\nfull avg10=0.25 avg60=0.00 avg300=0.00 total=500000\n"
PSI_B = "some avg10=2.75 avg60=0.00 avg300=0.00 total=1250000\nfull avg10=0.50 avg60=0.00 avg300=0.00 total=500000\n"
DISK_A = """ 259       0 nvme0n1 100 0 2048 10 200 0 4096 20 0 1000 30 0 0 0 0
 259       1 nvme0n1p1 100 0 2048 10 200 0 4096 20 0 1000 30 0 0 0 0
   8       0 sda 1 0 0 0 1 0 0 0 0 0 0 0 0 0 0
 254       0 dm-0 1 0 99 0 1 0 99 0 0 0 0 0 0 0 0
"""
DISK_B = """ 259       0 nvme0n1 200 0 4096 10 300 0 8192 20 0 1250 30 0 0 0 0
 259       1 nvme0n1p1 200 0 4096 10 300 0 8192 20 0 1250 30 0 0 0 0
   8       0 sda 1 0 0 0 1 0 0 0 0 0 0 0 0 0 0
 254       0 dm-0 1 0 99 0 1 0 99 0 0 0 0 0 0 0 0
"""
NETDEV = """Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: {lo} 10 0 0 0 0 0 0 {lo} 10 0 0 0 0 0 0
  eno1: {rx} 10 0 0 0 0 0 0 {tx} 10 0 0 0 0 0 0
wlp6s0: 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0
tailscale0: 5120 1 0 0 0 0 0 0 2048 1 0 0 0 0 0 0
docker0: 999 1 0 0 0 0 0 0 999 1 0 0 0 0 0 0
"""


def write(path: Path, text: str):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)


def fake_host(base: Path):
    proc, sys_ = base / "proc", base / "sys"
    write(proc / "loadavg", "2.50 1.00 0.50 3/400 1234\n")
    write(proc / "meminfo", MEMINFO)
    write(sys_ / "class/hwmon/hwmon0/name", "k10temp\n")
    write(sys_ / "class/hwmon/hwmon0/temp1_label", "Tctl\n")
    write(sys_ / "class/hwmon/hwmon0/temp1_input", "76750\n")
    write(sys_ / "class/hwmon/hwmon1/name", "nvme\n")
    write(sys_ / "class/hwmon/hwmon1/temp1_label", "Composite\n")
    write(sys_ / "class/hwmon/hwmon1/temp1_input", "41870\n")
    write(sys_ / "class/hwmon/hwmon2/name", "acpitz\n")
    write(sys_ / "class/hwmon/hwmon2/temp1_input", "20000\n")
    for name in ("nvme0n1", "sda"):
        (sys_ / "block" / name / "device").mkdir(parents=True)
    for name in ("dm-0", "zram0"):
        (sys_ / "block" / name).mkdir(parents=True)
    write(sys_ / "block/zram0/mm_stat", f"{3 * 2**30} {2**30} {2**30 + 2**20} 0 0 0 0 0 0\n")
    (sys_ / "class/net/eno1/device").mkdir(parents=True)
    (sys_ / "class/net/wlp6s0/device").mkdir(parents=True)
    (sys_ / "class/net/wlp6s0/wireless").mkdir(parents=True)
    (sys_ / "class/net/tailscale0").mkdir(parents=True)
    (sys_ / "class/net/docker0").mkdir(parents=True)
    (sys_ / "class/net/lo").mkdir(parents=True)
    write(proc / "spl/kstat/zfs/arcstats", "13 1 0x01\nname type data\nhits 4 5\nsize 4 1073741824\n")
    for pid, comm in ((1, "systemd"), (20, "claude"), (21, "2.1.337"), (22, "node-MainThread"), (23, "codex")):
        write(proc / str(pid) / "comm", comm + "\n")
    return proc, sys_


def set_counters(proc: Path, second: bool):
    write(proc / "stat", STAT_B if second else STAT_A)
    write(proc / "vmstat", VMSTAT_B if second else VMSTAT_A)
    for resource in ("cpu", "memory", "io"):
        write(proc / "pressure" / resource, PSI_B if second else PSI_A)
    write(proc / "diskstats", DISK_B if second else DISK_A)
    rx, tx = (3072000, 1024000) if second else (1024000, 0)
    write(proc / "net/dev", NETDEV.format(lo=1, rx=rx, tx=tx))


class ParserTests(unittest.TestCase):
    def test_stat_and_cpu_split(self):
        total_a, cores_a, extra = lx.parse_stat(STAT_A)
        total_b, cores_b, _ = lx.parse_stat(STAT_B)
        self.assertEqual(extra, {"processes": 5000, "procs_running": 3, "procs_blocked": 1})
        self.assertEqual(len(cores_a), 2)
        split = lx.cpu_split(total_a, total_b)
        assert split is not None
        # delta: user 600 nice 0 system 200 idle 100 iowait 100 => total 1000
        self.assertAlmostEqual(split["busy"], 80.0)
        self.assertAlmostEqual(split["usr"], 60.0)
        self.assertAlmostEqual(split["sys"], 20.0)
        self.assertAlmostEqual(split["iow"], 10.0)
        self.assertIsNone(lx.cpu_split(total_a, total_a))

    def test_small_parsers(self):
        self.assertEqual(lx.parse_meminfo(MEMINFO)["MemAvailable"], 40960000)
        self.assertEqual(lx.parse_vmstat(VMSTAT_A), {"pswpin": 100, "pswpout": 200, "pgmajfault": 10})
        self.assertEqual(lx.parse_pressure(PSI_A), {"some": (1.5, 1000000), "full": (0.25, 500000)})
        disks = lx.parse_diskstats(DISK_A, {"nvme0n1"})
        self.assertEqual(disks, {"nvme0n1": (2048, 4096, 1000)})
        nets = lx.parse_net_dev(NETDEV.format(lo=1, rx=10, tx=20), {"eno1", "tailscale0"})
        self.assertEqual(nets, {"eno1": (10, 20), "tailscale0": (5120, 2048)})
        self.assertEqual(lx.parse_mm_stat("300 100 120 0 0\n"), (300, 100, 120))
        self.assertEqual(lx.parse_arcstats("name type data\nsize 4 42\n"), 42)

    def test_nvidia_line(self):
        parsed = lx.parse_nvidia_line("0, 325.64, 64, 66, 30, 7016, 1935, 9501, 55, 0x0000000000000004, P2")
        assert parsed is not None
        index, values = parsed
        self.assertEqual(index, 0)
        self.assertEqual(values["pw"], 3256)
        self.assertEqual((values["t"], values["u"], values["mem"], values["sm"]), (64, 66, 7016, 1935))
        self.assertEqual((values["thr"], values["ps"]), (4, 2))
        parsed = lx.parse_nvidia_line("1, [N/A], 40, 0, 0, 10, 210, 405, [Not Supported], 0x0, P8")
        assert parsed is not None
        _, values = parsed
        self.assertIsNone(values["pw"])
        self.assertIsNone(values["fan"])
        self.assertIsNone(lx.parse_nvidia_line("garbage"))

    def test_sig_and_agents(self):
        self.assertEqual(lx.sig(123456), 123000)
        self.assertEqual(lx.sig(999), 999)
        self.assertEqual(lx.sig(1999.6, 2), 2000)
        self.assertEqual(lx.sig(-5), 0)
        self.assertEqual(lx.agent_kind("2.1.337"), "claude")
        self.assertEqual(lx.agent_kind("node-MainThread"), "node")
        self.assertIsNone(lx.agent_kind("python3"))

    def test_macos_parsers(self):
        text = "Hardware Port: Wi-Fi\nDevice: en0\n\nHardware Port: Ethernet Adapter (en4)\nDevice: en4\n\nHardware Port: Thunderbolt Bridge\nDevice: bridge0\n"
        self.assertEqual(mx.parse_hardware_ports(text), {"en0": "wifi", "en4": "ether", "bridge0": "bridge"})
        self.assertEqual(mx.parse_pmset_batt("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t57%; discharging"), (0, 57))
        self.assertEqual(mx.parse_iostat_row("15.21  971 14.41     4.86    0  0.00", ["disk0", "disk8"]), {"disk0": 14.41 * 1024, "disk8": 0.0})
        self.assertIsNone(mx.parse_iostat_row("1 2", ["disk0", "disk8"]))
        self.assertEqual(mx.counter_delta(10, 2**32 - 6), 16)
        self.assertEqual(mx.counter_delta(50, 20), 30)

    def test_iflist2_parser(self):
        def message(index, ibytes, obytes):
            data = bytes(16) + struct.pack("<8Q", 0, 1, 0, 2, 0, 0, ibytes, obytes)
            body = struct.pack("<HBBiiH2xiiii", 0, 5, 0x12, 0, 0, index, 0, 0, 0, 0) + data + bytes(40)
            return struct.pack("<H", len(body)) + body[2:]

        other = struct.pack("<HBB", 8, 5, 0x0E) + bytes(4)
        buffer = message(4, 1000, 2000) + other + message(9, 5, 6)
        self.assertEqual(mx.parse_iflist2(buffer), {4: (1000, 2000), 9: (5, 6)})


IOREG = """+-o AppleSmartBattery  <class AppleSmartBattery>
    {
      "PowerTelemetryData" = {"SystemLoad"=43222,"SystemPowerIn"=45100,"BatteryPower"=18446744073709549616,"WallEnergyEstimate"=13183}
    }
"""


class PowerTests(unittest.TestCase):
    def test_rapl_watts_wraparound_and_unreadable(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            for zone, name in (("intel-rapl:0", "package-0"), ("intel-rapl:0:0", "core")):
                write(base / "class/powercap" / zone / "name", name)
                write(base / "class/powercap" / zone / "max_energy_range_uj", "1000000000")
            write(base / "class/powercap/intel-rapl:0/energy_uj", "999000000")
            write(base / "class/powercap/intel-rapl:0:0/energy_uj", "100")
            rapl = power.Rapl(base)
            self.assertIsNone(rapl.problem)
            self.assertEqual(rapl.sample(10.0), [("p.pkg/10", None), ("p.core/10", None)])
            write(base / "class/powercap/intel-rapl:0/energy_uj", "89000000")  # wrapped: +90 J
            write(base / "class/powercap/intel-rapl:0:0/energy_uj", "40000100")
            self.assertEqual(rapl.sample(12.0), [("p.pkg/10", 450), ("p.core/10", 200)])
            if os.geteuid() != 0:
                (base / "class/powercap/intel-rapl:0/energy_uj").chmod(0)
                blocked = power.Rapl(base)
                self.assertIn("not readable", blocked.problem or "")
                self.assertEqual(blocked.sample(1.0), [])

    def test_apu_power_and_macos_telemetry(self):
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            write(base / "class/hwmon/hwmon1/name", "amdgpu\n")
            write(base / "class/hwmon/hwmon1/power1_input", "30000000\n")
            path = power.apu_power_path(base)
            self.assertEqual(power.read_microwatts(path), 300)
        data = power.parse_power_telemetry(IOREG)
        self.assertEqual(data["SystemLoad"], 43222)
        self.assertEqual(data["BatteryPower"], -2000)
        self.assertEqual(power.parse_power_telemetry("nothing"), {})

    def test_plug_parsers(self):
        self.assertEqual(power.parse_shelly({"apower": 85.2, "aenergy": {"total": 1234.5}}), (85.2, 1234.5))
        self.assertEqual(power.parse_tasmota({"StatusSNS": {"ENERGY": {"Power": 90, "Total": 1.5}}}), (90, 1500.0))
        self.assertEqual(power.parse_tasmota({"StatusSNS": {"ENERGY": {"Power": [10, 5], "Total": None}}}), (15, None))
        self.assertIsNone(power.plug_from_config({}))
        with self.assertRaises(ValueError):
            power.PlugReader({"type": "nope", "url": "http://127.0.0.1"})

    def test_power_report_energy_cost_estimate_and_idle_floor(self):
        # 1 h at 1 s: GPU 100 W for the first half, 300 W after; APU 20 W throughout.
        rows = [[DAY + i, 1000 if i < 1800 else 3000, 200] for i in range(3600)]
        table = table_from(rows, specs=("t", "g0.pw/10", "p.apu/10"))
        report = cli.power_report(table, "raw", {"price_per_kwh": 0.5, "baseline_watts": 30, "psu_efficiency": 0.8})
        gpu = report["sources"]["gpu"]
        self.assertAlmostEqual(gpu["avg_w"], 200.0)
        self.assertAlmostEqual(gpu["kwh"], 0.2)  # each 1 s reading holds until the next
        self.assertAlmostEqual(gpu["cost"], gpu["kwh"] * 0.5)
        self.assertEqual(gpu["p95_w"], 300.0)
        estimate = report["sources"]["wall_estimate"]
        self.assertEqual(estimate["formula"], "(apu + gpu + 30 W baseline) / 0.8 PSU efficiency")
        self.assertAlmostEqual(estimate["p5_w"], (100 + 20 + 30) / 0.8)
        floor = report["idle_floor"]
        self.assertEqual(floor["source"], "wall_estimate")
        self.assertAlmostEqual(floor["kwh_per_year"], 187.5 * 8766 / 1000)
        self.assertAlmostEqual(floor["cost_per_year"], floor["kwh_per_year"] * 0.5)
        # A real plug replaces the estimate; no price means no cost fields.
        table = table_from([[DAY + 10 * i, 900 + i] for i in range(10)], specs=("t", "p.wall/10"))
        report = cli.power_report(table, "raw", {"price_per_kwh": None})
        self.assertNotIn("wall_estimate", report["sources"])
        self.assertNotIn("cost", report["sources"]["wall"])
        self.assertEqual(report["idle_floor"]["source"], "wall")


class LinuxCollectorTests(unittest.TestCase):
    def test_two_samples_from_fixture_tree(self):
        with tempfile.TemporaryDirectory() as directory:
            proc, sys_ = fake_host(Path(directory))
            set_counters(proc, second=False)
            collector = lx.LinuxCollector(1.0, proc=proc, sys=sys_, gpu=False)
            specs, values, _ = collector.sample(now=100.0)
            first = dict(zip(specs, values, strict=True))
            self.assertIsNone(first["cpu/10"])
            self.assertEqual(first["procs"], 5)
            set_counters(proc, second=True)
            specs, values, meta = collector.sample(now=102.0)
            got = dict(zip(specs, values, strict=True))
        self.assertEqual(got["cpu/10"], 800)
        self.assertEqual(got["iow/10"], 100)
        self.assertEqual(got["cmax/10"], 1000)  # cpu0 had no idle ticks; cpu1 was 50 % busy
        self.assertEqual(got["cbusy"], 1)
        self.assertEqual(got["load1/100"], 250)
        self.assertEqual((got["run"], got["blk"], got["forks"]), (5, 0, 20))
        self.assertEqual(got["psi.mem/10"], 28)
        self.assertEqual(got["st.mem"], 125)  # 250000 us over 2 s
        self.assertEqual(got["st.memf"], 0)
        self.assertEqual(got["mavail"], 40000)
        self.assertEqual(got["mused"], 24000)
        self.assertEqual(got["swap"], 1024)
        self.assertEqual((got["swin"], got["swout"], got["majflt"]), (25, 0, 10))
        self.assertEqual((got["zorig"], got["zmem"], got["arc"]), (3072, 1025, 1024))
        self.assertEqual(got["d.nvme0n1.r"], 512)  # 2048 sectors in 2 s
        self.assertEqual(got["d.nvme0n1.w"], 1020)  # 1024 KiB/s at 3 significant digits
        self.assertEqual(got["d.nvme0n1.u"], 12)  # 250 ms busy over 2 s
        self.assertNotIn("d.dm-0.r", got)
        self.assertEqual((got["n.eno1.rx"], got["n.eno1.tx"]), (1000, 500))
        self.assertEqual(got["n.tailscale0.rx"], 0)
        self.assertNotIn("n.docker0.rx", got)
        self.assertNotIn("n.lo.rx", got)
        self.assertEqual(got["t.cpu/10"], 768)
        self.assertEqual(got["t.nvme0/10"], 419)
        self.assertIsNone(got["procs"])  # process scan runs every SLOW_EVERY seconds
        self.assertEqual(meta["if"], {"eno1": "ether", "tailscale0": "tailscale", "wlp6s0": "wifi"})


def table_from(rows, specs=("t", "cpu/10", "g0.pw/10")):
    table = store.Table()
    segment = store.Segment(specs)
    for row in rows:
        segment.append(row)
    table.segments.append(segment)
    table.header = {"host": "fixture", "interval": "1"}
    return table


class StoreTests(unittest.TestCase):
    def test_writer_survives_torn_line_and_column_changes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            writer = store.RawWriter(root, {"host": "h", "interval": "1"}, fsync_seconds=5)
            writer.write(DAY + 10, ("cpu/10",), [10], {"if": {"eno1": "ether"}}, now=0)
            writer.write(DAY + 11, ("cpu/10",), [20], {"if": {"eno1": "ether"}}, now=1)
            writer.close()
            path = root / "raw/2026-12-05.csv"
            with path.open("a") as stream:
                stream.write("1796428812,3")  # torn write, no newline
            writer = store.RawWriter(root, {"host": "h", "interval": "1"})
            writer.write(DAY + 13, ("cpu/10", "t.cpu/10"), [None, 700], None, now=2)
            rolled = writer.write(DAY + 86400, ("cpu/10",), [5], None, now=3)
            writer.close()
            self.assertEqual(rolled, "2026-12-05")
            table = store.read_file(path)
        self.assertEqual(table.header["host"], "h")
        self.assertEqual(table.meta, {"if": {"eno1": "ether"}})
        self.assertEqual(table.rows(), 3)
        self.assertEqual(store.series(table, "cpu"), ([DAY + 10, DAY + 11], [1.0, 2.0]))
        self.assertEqual(store.series(table, "t.cpu"), ([DAY + 13], [70.0]))

    def test_writer_reopens_after_close_on_the_same_day(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            writer = store.RawWriter(root, {"host": "h", "interval": "1"})
            writer.write(DAY + 10, ("cpu/10",), [10], None, now=0)
            writer.close()
            self.assertIsNone(writer.write(DAY + 11, ("cpu/10",), [20], None, now=1))
            writer.close()
            table = store.read_file(root / "raw/2026-12-05.csv")
        self.assertEqual(store.series(table, "cpu"), ([DAY + 10, DAY + 11], [1.0, 2.0]))

    def test_archive_roundtrip_with_gaps(self):
        table = table_from([[DAY, 5, None], [DAY + 1, 7, 3000], [DAY + 2, None, 2990], [DAY + 3, -4, None]])
        table.meta = {"if": {"en0": "wifi"}}
        blob = store.encode_archive(table)
        text = lzma.decompress(blob).decode()
        self.assertIn("#rows 4", text)
        self.assertIn(f"\n{DAY},1,1,1\n", text)  # timestamps as deltas
        back = store.decode_archive(blob)
        self.assertEqual(back.meta, table.meta)
        self.assertEqual(list(back.segments[0].columns[1]), list(table.segments[0].columns[1]))
        self.assertEqual(list(back.segments[0].columns[2]), list(table.segments[0].columns[2]))

    def test_aggregate_avg_max_and_merge(self):
        rows = [[DAY + i, 100 + 10 * (i % 60), None if i % 2 else 2000 + i] for i in range(120)]
        table = table_from(rows)
        minute = store.aggregate(table, 60)
        segment = minute.segments[0]
        self.assertEqual(segment.specs, ["t", "n", "cpu/10", "cpu~max/10", "g0.pw/10", "g0.pw~max/10"])
        self.assertEqual(list(segment.columns[0]), [DAY, DAY + 60])
        self.assertEqual(list(segment.columns[1]), [60, 60])
        self.assertEqual(segment.columns[2][0], 395)  # mean of 100..690
        self.assertEqual(segment.columns[3][0], 690)
        self.assertEqual(segment.columns[4][1], 2089)  # even seconds 60..118
        self.assertEqual(segment.columns[5][1], 2118)
        quarter = store.aggregate(minute, 900)  # re-aggregating keeps weights and true maxima
        q = quarter.segments[0]
        self.assertEqual(list(q.columns[1]), [120])
        self.assertEqual(q.columns[2][0], 395)
        self.assertEqual(q.columns[3][0], 690)

    def test_compact_archives_tiers_and_applies_retention(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            writer = store.RawWriter(root, {"host": "h", "interval": "1"})
            for i in range(0, 3600, 1):
                writer.write(DAY + i, ("cpu/10",), [i % 1000], None, now=i)
            writer.write(DAY + 86400, ("cpu/10",), [1], None, now=4000)  # today stays live
            writer.close()
            for tier, day in (("raw", "2026-12-01"), ("1m", "2026-09-01"), ("15m", "2026-09-01")):
                write(root / tier / f"{day}.htz", "old")
            done, removed = store.compact(root, today="2026-12-06", retention={"raw": 3, "1m": 90, "15m": 730})
            self.assertEqual(done, ["2026-12-05"])
            names = sorted(str(p.relative_to(root)) for p in root.rglob("*.*") if not p.name.startswith("."))
            self.assertEqual(
                names,
                ["15m/2026-09-01.htz", "15m/2026-12-05.htz", "1m/2026-12-05.htz", "raw/2026-12-05.htz", "raw/2026-12-06.csv"],
            )
            self.assertEqual(len(removed), 2)
            self.assertEqual(store.read_file(root / "raw/2026-12-05.htz").rows(), 3600)
            self.assertEqual(store.read_file(root / "1m/2026-12-05.htz").rows(), 60)
            self.assertEqual(store.read_file(root / "15m/2026-12-05.htz").rows(), 4)
            self.assertEqual(store.compact(root, today="2026-12-06")[0], [])  # idempotent
            # load() mixes archived buckets with live raw aggregated on the fly
            table = store.load(root, "1m", DAY, DAY + 86400 + 60)
            self.assertEqual(table.rows(), 61)
            self.assertEqual(store.load(root, "raw", DAY + 100, DAY + 199).rows(), 100)


class SummaryTests(unittest.TestCase):
    def test_summary_math_thresholds_and_hours(self):
        rows = [[DAY + i, v * 10, None] for i, v in enumerate(range(1, 101))]  # cpu 1..100 %
        rows += [[DAY + 3600 + i, 1000, 3000] for i in range(100)]  # second hour: 100 %, 300 W
        table = table_from(rows)
        metrics, hours = cli.summarize(table, {"cpu": 90, "g*.pw": 300}, tz=UTC)
        cpu = metrics["cpu"]
        self.assertAlmostEqual(cpu["avg"], (5050 + 10000) / 200)
        self.assertAlmostEqual(cpu["p50"], 100.0)
        self.assertAlmostEqual(cpu["p95"], 100.0)
        self.assertEqual(cpu["max"], 100.0)
        self.assertAlmostEqual(cpu["pct_above"], 100 * 111 / 200)  # 90..100 and the second hour
        self.assertEqual(metrics["g0.pw"]["pct_above"], 100.0)
        self.assertEqual(metrics["cpu"]["unit"], "%")
        self.assertAlmostEqual(hours["cpu"][0], 50.5)
        self.assertAlmostEqual(hours["cpu"][1], 100.0)
        self.assertIsNone(hours["cpu"][2])

    def test_summary_weights_aggregated_buckets(self):
        table = table_from([[DAY, 100, None]] + [[DAY + 60 + i, 900, None] for i in range(3)])
        minute = store.aggregate(table, 60)  # buckets: n=1 avg 10, n=3 avg 90
        metrics, _ = cli.summarize(minute, {"cpu": 50}, tz=UTC)
        self.assertAlmostEqual(metrics["cpu"]["avg"], 70.0)
        self.assertAlmostEqual(metrics["cpu"]["pct_above"], 75.0)

    def test_parse_when_and_tiers(self):
        self.assertEqual(cli.parse_when("7d", 1_000_000), 1_000_000 - 7 * 86400)
        self.assertEqual(cli.parse_when("90m", 10_000), 10_000 - 5400)
        self.assertEqual(cli.parse_when("1796428800", 0), 1796428800)
        with self.assertRaises(ValueError):
            cli.parse_when("yesterday-ish", 0)
        retention = store.DEFAULT_RETENTION
        self.assertEqual(cli.tier_for(3600, "auto", retention), "raw")
        self.assertEqual(cli.tier_for(7 * 86400, "auto", retention), "1m")
        self.assertEqual(cli.tier_for(365 * 86400, "auto", retention), "15m")

    def test_cli_summary_export_and_status_on_fixture_dir(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            writer = store.RawWriter(root, {"host": "fixture", "interval": "1"})
            now = int(datetime.now(UTC).timestamp())
            for i in range(120):
                writer.write(now - 120 + i, ("cpu/10", "n.eno1.rx"), [i * 5, 10], {"if": {"eno1": "ether"}}, now=i)
            writer.close()
            out = io.StringIO()
            with redirect_stdout(out):
                self.assertEqual(cli.main(["--config", os.devnull, "--dir", str(root), "summary", "--since", "1h", "--json"]), 0)
            result = json.loads(out.getvalue())
            self.assertEqual(result["tier"], "raw")
            self.assertEqual(result["samples"], 120)
            self.assertAlmostEqual(result["metrics"]["cpu"]["max"], 59.5)
            out = io.StringIO()
            with redirect_stdout(out):
                cli.main(["--config", os.devnull, "--dir", str(root), "export", "--since", "1h", "--metrics", "cpu"])
            lines = out.getvalue().splitlines()
            self.assertEqual(lines[0], "time,epoch,cpu")
            self.assertEqual(len(lines), 121)
            out = io.StringIO()
            with redirect_stdout(out):
                cli.main(["--config", os.devnull, "--dir", str(root), "show", "-n", "3"])
            self.assertEqual(len(out.getvalue().splitlines()), 4)


if __name__ == "__main__":
    unittest.main()
