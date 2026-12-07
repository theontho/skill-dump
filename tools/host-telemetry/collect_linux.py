"""Linux sampler: /proc and /sys only, plus one long-lived nvidia-smi child."""

from __future__ import annotations

import os
import re
import shutil
import signal
import subprocess
import sys as _sys
import threading
import time
from pathlib import Path

import power

BUSY_CORE_PERCENT = 80  # a core at or above this share counts as busy
AGENT_NAMES = ("claude", "codex", "node")
VERSION_COMM = re.compile(r"^\d+\.\d+\.\d+$")


def agent_kind(comm: str) -> str | None:
    """Classify a process name; Claude Code's native binary is named after its version."""
    if comm == "claude" or VERSION_COMM.match(comm):
        return "claude"
    if comm == "codex":
        return "codex"
    if comm == "node" or comm.startswith("node-"):
        return "node"
    return None
SLOW_EVERY = 30  # seconds between process scans
RESCAN_EVERY = 60  # seconds between device/sensor rediscovery

NVIDIA_FIELDS = (
    ("index", None),
    ("power.draw", ("pw", 10)),
    ("temperature.gpu", ("t", 1)),
    ("utilization.gpu", ("u", 1)),
    ("utilization.memory", ("mu", 1)),
    ("memory.used", ("mem", 1)),
    ("clocks.sm", ("sm", 1)),
    ("clocks.mem", ("mclk", 1)),
    ("fan.speed", ("fan", 1)),
    ("clocks_event_reasons.active", ("thr", 0)),  # bitmask, see README
    ("pstate", ("ps", 0)),
)


def sig(value: float, digits: int = 3) -> int:
    """Round to ``digits`` significant figures: rates rarely need more, and it compresses."""
    value = round(value)
    if value < 0:
        return 0
    text = str(value)
    if len(text) <= digits:
        return value
    factor = 10 ** (len(text) - digits)
    return round(value / factor) * factor


# --- pure parsers (fixture-tested) ---------------------------------------------


def parse_stat(text: str):
    """Return (total cpu ticks list, per-core tick lists, extras) from /proc/stat."""
    total, cores, extra = None, [], {}
    for line in text.splitlines():
        if line.startswith("cpu"):
            fields = line.split()
            ticks = [int(v) for v in fields[1:9]]
            ticks += [0] * (8 - len(ticks))
            if fields[0] == "cpu":
                total = ticks
            else:
                cores.append(ticks)
        elif line.startswith(("procs_running", "procs_blocked", "processes")):
            key, value = line.split()
            extra[key] = int(value)
    return total, cores, extra


def cpu_split(previous, current):
    """Percentages (busy, user, system, iowait, nice) between two tick lists."""
    delta = [c - p for c, p in zip(current, previous, strict=True)]
    user, nice, system, idle, iowait, irq, softirq, steal = delta
    total = sum(delta)
    if total <= 0:
        return None
    busy = total - idle - iowait
    return {
        "busy": 100 * busy / total,
        "usr": 100 * user / total,
        "sys": 100 * (system + irq + softirq) / total,
        "iow": 100 * iowait / total,
        "nic": 100 * nice / total,
        "stl": 100 * steal / total,
    }


def parse_meminfo(text: str) -> dict[str, int]:
    out = {}
    for line in text.splitlines():
        key, _, rest = line.partition(":")
        parts = rest.split()
        if parts:
            out[key] = int(parts[0])  # kB
    return out


def parse_vmstat(text: str, keys=("pswpin", "pswpout", "pgmajfault")) -> dict[str, int]:
    out = {}
    for line in text.splitlines():
        key, _, value = line.partition(" ")
        if key in keys:
            out[key] = int(value)
    return out


def parse_pressure(text: str) -> dict[str, tuple[float, int]]:
    out = {}
    for line in text.splitlines():
        fields = line.split()
        if not fields:
            continue
        values = dict(f.split("=", 1) for f in fields[1:])
        out[fields[0]] = (float(values["avg10"]), int(values["total"]))
    return out


def parse_diskstats(text: str, devices=None) -> dict[str, tuple[int, int, int]]:
    """Map device -> (sectors read, sectors written, io_ticks ms)."""
    out = {}
    for line in text.splitlines():
        fields = line.split()
        if len(fields) < 14:
            continue
        name = fields[2]
        if devices is not None and name not in devices:
            continue
        out[name] = (int(fields[5]), int(fields[9]), int(fields[12]))
    return out


def parse_net_dev(text: str, interfaces=None) -> dict[str, tuple[int, int]]:
    out = {}
    for line in text.splitlines()[2:]:
        name, _, rest = line.partition(":")
        name = name.strip()
        if interfaces is not None and name not in interfaces:
            continue
        fields = rest.split()
        if len(fields) >= 9:
            out[name] = (int(fields[0]), int(fields[8]))
    return out


def parse_mm_stat(text: str) -> tuple[int, int, int]:
    """zram mm_stat -> (original bytes, compressed bytes, memory used bytes)."""
    fields = [int(v) for v in text.split()[:3]]
    return fields[0], fields[1], fields[2]


def parse_arcstats(text: str) -> int | None:
    for line in text.splitlines():
        fields = line.split()
        if len(fields) == 3 and fields[0] == "size":
            return int(fields[2])
    return None


def parse_nvidia_line(line: str, fields=NVIDIA_FIELDS):
    """One CSV row from nvidia-smi -> (index, {short: int|None})."""
    parts = [p.strip() for p in line.split(",")]
    if len(parts) != len(fields):
        return None
    try:
        index = int(parts[0])
    except ValueError:
        return None
    out = {}
    for (_, target), text in zip(fields[1:], parts[1:], strict=True):
        short, scale = target
        value = None
        if text and not text.startswith("["):
            try:
                if scale == 0 and text.startswith("0x"):
                    value = int(text, 16)
                elif scale == 0 and text.startswith("P"):
                    value = int(text[1:])
                else:
                    value = round(float(text) * (scale or 1))
            except ValueError:
                value = None
        out[short] = value
    return index, out


# --- discovery -----------------------------------------------------------------


def read(path) -> str | None:
    try:
        with open(path, "rb", buffering=0) as stream:
            return stream.read(1 << 20).decode(errors="replace")
    except OSError:
        return None


def physical_disks(sys_root: Path) -> list[str]:
    out = []
    for entry in sorted((sys_root / "block").glob("*")):
        name = entry.name
        if name.startswith(("loop", "ram", "zram", "dm-", "md", "sr", "fd", "nbd")):
            continue
        if (entry / "device").exists():
            out.append(name)
    return out


def network_interfaces(sys_root: Path) -> dict[str, str]:
    """Physical NICs plus tailscale/wireguard tunnels -> kind."""
    out = {}
    for entry in sorted((sys_root / "class/net").glob("*")):
        name = entry.name
        if name.startswith("tailscale"):
            out[name] = "tailscale"
        elif name.startswith("wg"):
            out[name] = "vpn"
        elif (entry / "device").exists():
            out[name] = "wifi" if (entry / "wireless").exists() or (entry / "phy80211").exists() else "ether"
    return out


def temperature_sensors(sys_root: Path) -> dict[str, Path]:
    """Map metric suffix -> hwmon temp*_input for CPU, NVMe, drive and APU temperatures."""
    out = {}
    nvme = 0
    for hw in sorted((sys_root / "class/hwmon").glob("hwmon*"), key=lambda p: int(p.name[5:] or 0)):
        name = (read(hw / "name") or "").strip()
        labels = {}
        for label in hw.glob("temp*_label"):
            labels[(read(label) or "").strip()] = hw / label.name.replace("_label", "_input")
        if name == "k10temp":
            path = labels.get("Tctl") or labels.get("Tdie") or hw / "temp1_input"
            out["cpu"] = path
        elif name == "coretemp" and "cpu" not in out:
            package = [p for label, p in labels.items() if label.startswith("Package")]
            if package:
                out["cpu"] = package[0]
        elif name == "nvme":
            device = None
            try:
                device = os.path.basename(os.readlink(hw / "device"))
            except OSError:
                pass
            key = device if device and device.startswith("nvme") else f"nvme{nvme}"
            nvme += 1
            out[key] = labels.get("Composite") or hw / "temp1_input"
        elif name == "drivetemp":
            try:
                disk = next(iter(sorted(os.listdir(hw / "device/block"))))
            except (OSError, StopIteration):
                disk = hw.name
            out[disk] = hw / "temp1_input"
        elif name == "amdgpu" and "agpu" not in out:
            out["agpu"] = labels.get("edge") or hw / "temp1_input"
    return {key: path for key, path in out.items() if path.exists()}


def has_nvidia(proc_root: Path) -> bool:
    gpus = proc_root / "driver/nvidia/gpus"
    try:
        return any(gpus.iterdir()) and shutil.which("nvidia-smi") is not None
    except OSError:
        return False


# --- nvidia-smi child ----------------------------------------------------------


def _die_with_parent():
    """Ask the kernel to SIGTERM the child if the collector dies (PR_SET_PDEATHSIG)."""
    try:
        import ctypes

        ctypes.CDLL(None, use_errno=True).prctl(1, signal.SIGTERM)
    except Exception:  # noqa: BLE001 -- best effort only
        pass


class NvidiaReader:
    """Keep one ``nvidia-smi -lms`` child running and remember its latest row per GPU."""

    def __init__(self, interval: float, fields=NVIDIA_FIELDS):
        self.interval = interval
        self.fields = fields
        self.latest: dict[int, tuple[float, dict]] = {}
        self.process = None
        self.stopped = False
        self.thread = threading.Thread(target=self._loop, name="nvidia-smi", daemon=True)
        self.thread.start()

    def _command(self):
        names = ",".join(name for name, _ in self.fields)
        return [
            "nvidia-smi",
            f"--query-gpu={names}",
            "--format=csv,noheader,nounits",
            f"-lms={max(100, int(self.interval * 1000))}",
        ]

    def _loop(self):
        backoff = 1.0
        while not self.stopped:
            started = time.monotonic()
            rows = 0
            try:
                self.process = subprocess.Popen(
                    self._command(),
                    stdout=subprocess.PIPE,
                    stderr=subprocess.DEVNULL,
                    stdin=subprocess.DEVNULL,
                    text=True,
                    bufsize=1,
                    preexec_fn=_die_with_parent,  # noqa: PLW1509 -- no threads touch the child
                )
                assert self.process.stdout is not None  # stdout=PIPE
                for line in self.process.stdout:
                    parsed = parse_nvidia_line(line, self.fields)
                    if parsed:
                        self.latest[parsed[0]] = (time.monotonic(), parsed[1])
                        rows += 1
                        backoff = 1.0
                self.process.wait()
            except OSError:
                pass
            if self.stopped:
                return
            if not rows and time.monotonic() - started < 5 and self.fields == NVIDIA_FIELDS:
                # Older drivers name the throttle field differently.
                self.fields = tuple(
                    ("clocks_throttle_reasons.active", t) if n == "clocks_event_reasons.active" else (n, t)
                    for n, t in self.fields
                )
            time.sleep(backoff)
            backoff = min(backoff * 2, 60)

    def snapshot(self, now: float):
        fresh = {}
        for index, (seen, values) in sorted(self.latest.items()):
            if now - seen <= max(3 * self.interval, 3):
                fresh[index] = values
        return fresh

    def stop(self):
        self.stopped = True
        if self.process and self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                self.process.kill()


# --- sampler -------------------------------------------------------------------


class LinuxCollector:
    """Each ``sample()`` returns (specs tuple, values list, meta dict)."""

    default_interval = 1.0

    def __init__(
        self, interval=1.0, proc: str | Path = "/proc", sys: str | Path = "/sys", gpu=True, config=None
    ):
        self.interval = interval
        self.proc = Path(proc)
        self.sys = Path(sys)
        self.rapl = power.Rapl(self.sys)
        self.notes = {}
        if self.rapl.problem:
            self.notes["rapl"] = self.rapl.problem
            print(f"host-telemetry: CPU package power unavailable: {self.rapl.problem}", file=_sys.stderr)
        self.plug = power.plug_from_config(config or {})
        self.prev: dict = {}
        self.prev_time = None
        self.last_scan = -1e9
        self.last_slow = -1e9
        self.nvidia = NvidiaReader(interval) if gpu and has_nvidia(self.proc) else None
        self.gpu_indices: set[int] = set()
        self.paths = {
            name: str(self.proc / name)
            for name in ("stat", "loadavg", "meminfo", "vmstat", "diskstats", "net/dev",
                         "pressure/cpu", "pressure/memory", "pressure/io")
        }
        self.slow_values: dict = {}

    def close(self):
        if self.nvidia:
            self.nvidia.stop()
        if self.plug:
            self.plug.stop()

    def _scan(self):
        self.disks = physical_disks(self.sys)
        self.interfaces = network_interfaces(self.sys)
        self.temps = {k: str(v) for k, v in temperature_sensors(self.sys).items()}
        self.zram = sorted(str(p / "mm_stat") for p in (self.sys / "block").glob("zram*") if (p / "mm_stat").exists())
        self.apu_power = power.apu_power_path(self.sys)
        self.arc = self.proc / "spl/kstat/zfs/arcstats"
        self.has_arc = self.arc.exists()

    def _processes(self):
        total = 0
        agents: dict[str, int] = dict.fromkeys(AGENT_NAMES, 0)
        base = str(self.proc)
        try:
            names = os.listdir(base)
        except OSError:
            return None
        for name in names:
            if not name.isdigit():
                continue
            total += 1
            try:
                with open(f"{base}/{name}/comm", "rb", buffering=0) as stream:
                    comm = stream.read(64).rstrip(b"\n")
            except OSError:
                continue
            kind = agent_kind(comm.decode(errors="replace"))
            if kind:
                agents[kind] += 1
        return total, agents

    def sample(self, now: float | None = None):
        now = time.monotonic() if now is None else now
        if now - self.last_scan >= RESCAN_EVERY:
            self._scan()
            self.last_scan = now
        dt = None if self.prev_time is None else max(now - self.prev_time, 1e-3)
        out: list[tuple[str, int | None]] = []
        add = out.append
        prev = self.prev
        cur: dict = {}

        stat_text = read(self.paths["stat"]) or ""
        total, cores, extra = parse_stat(stat_text)
        cur["cpu"], cur["cores"], cur["forks"] = total, cores, extra.get("processes")
        split = cpu_split(prev["cpu"], total) if "cpu" in prev and total else None
        core_busy = []
        if "cores" in prev and len(prev["cores"]) == len(cores):
            for p, c in zip(prev["cores"], cores, strict=True):
                s = cpu_split(p, c)
                if s:
                    core_busy.append(s["busy"])
        pct = (lambda k: round(split[k] * 10)) if split else (lambda k: None)
        add(("cpu/10", pct("busy")))
        add(("usr/10", pct("usr")))
        add(("sys/10", pct("sys")))
        add(("iow/10", pct("iow")))
        add(("nic/10", pct("nic")))
        add(("cmax/10", round(max(core_busy) * 10) if core_busy else None))
        add(("cbusy", sum(1 for b in core_busy if b >= BUSY_CORE_PERCENT) if core_busy else None))
        load = (read(self.paths["loadavg"]) or "").split()
        add(("load1/100", round(float(load[0]) * 100) if load else None))
        add(("run", extra.get("procs_running")))
        add(("blk", extra.get("procs_blocked")))
        forks = extra.get("processes")
        add(("forks", sig((forks - prev["forks"]) / dt, 2) if dt and forks is not None and prev.get("forks") is not None else None))

        for resource, keys in (("cpu", ("some", "full")), ("memory", ("some", "full")), ("io", ("some", "full"))):
            text = read(self.paths["pressure/" + resource])
            if text is None:
                continue
            psi = parse_pressure(text)
            short = {"cpu": "cpu", "memory": "mem", "io": "io"}[resource]
            for key in keys:
                if key not in psi:
                    continue
                suffix = "" if key == "some" else "f"
                avg10, stall = psi[key]
                cur[f"psi.{short}{suffix}"] = stall
                add((f"psi.{short}{suffix}/10", round(avg10 * 10)))
                previous = prev.get(f"psi.{short}{suffix}")
                # Stalled milliseconds per wall second (exact, unlike the avg10 window).
                add((f"st.{short}{suffix}", round((stall - previous) / 1000 / dt) if dt and previous is not None else None))

        mem = parse_meminfo(read(self.paths["meminfo"]) or "")
        mib = lambda kb: None if kb is None else round(kb / 1024)  # noqa: E731
        if "MemTotal" in mem:
            avail = mem.get("MemAvailable", 0)
            add(("mavail", mib(avail)))
            add(("mused", mib(mem["MemTotal"] - avail)))
            add(("mcache", mib(mem.get("Buffers", 0) + mem.get("Cached", 0) + mem.get("SReclaimable", 0))))
            add(("swap", mib(mem.get("SwapTotal", 0) - mem.get("SwapFree", 0))))
        vm = parse_vmstat(read(self.paths["vmstat"]) or "")
        for key, short in (("pswpin", "swin"), ("pswpout", "swout"), ("pgmajfault", "majflt")):
            cur[short] = vm.get(key)
            if vm.get(key) is not None:
                previous = prev.get(short)
                add((short, sig((vm[key] - previous) / dt, 2) if dt and previous is not None else None))
        zram_orig = zram_used = 0
        for device in self.zram:
            text = read(device)
            if text:
                orig, _, used = parse_mm_stat(text)
                zram_orig += orig
                zram_used += used
        if self.zram:
            add(("zorig", round(zram_orig / 2**20)))
            add(("zmem", round(zram_used / 2**20)))
        if self.has_arc:
            size = parse_arcstats(read(self.arc) or "")
            add(("arc", None if size is None else round(size / 2**20)))

        disks = parse_diskstats(read(self.paths["diskstats"]) or "", set(self.disks))
        for name in self.disks:
            if name not in disks:
                continue
            rd, wr, ticks = disks[name]
            cur[f"d.{name}"] = disks[name]
            p = prev.get(f"d.{name}")
            if dt and p:
                add((f"d.{name}.r", sig((rd - p[0]) * 512 / 1024 / dt)))
                add((f"d.{name}.w", sig((wr - p[1]) * 512 / 1024 / dt)))
                add((f"d.{name}.u", min(100, round((ticks - p[2]) / 10 / dt))))
            else:
                add((f"d.{name}.r", None))
                add((f"d.{name}.w", None))
                add((f"d.{name}.u", None))

        nets = parse_net_dev(read(self.paths["net/dev"]) or "", set(self.interfaces))
        for name in self.interfaces:
            if name not in nets:
                continue
            cur[f"n.{name}"] = nets[name]
            p = prev.get(f"n.{name}")
            if dt and p and nets[name][0] >= p[0] and nets[name][1] >= p[1]:
                add((f"n.{name}.rx", sig((nets[name][0] - p[0]) / 1024 / dt)))
                add((f"n.{name}.tx", sig((nets[name][1] - p[1]) / 1024 / dt)))
            else:
                add((f"n.{name}.rx", None))
                add((f"n.{name}.tx", None))

        for key, path in self.temps.items():
            text = read(path)
            add((f"t.{key}/10", round(int(text) / 100) if text and text.strip().lstrip("-").isdigit() else None))

        out.extend(self.rapl.sample(now))
        if self.apu_power is not None:
            add(("p.apu/10", power.read_microwatts(self.apu_power)))
        if self.plug:
            out.extend(self.plug.sample(now))
            if self.plug.problem != self.notes.get("plug"):
                self.notes["plug"] = self.plug.problem

        if self.nvidia:
            gpus = self.nvidia.snapshot(now)
            self.gpu_indices |= set(gpus)
            for index in sorted(self.gpu_indices):
                values = gpus.get(index, {})
                for _, (short, scale) in NVIDIA_FIELDS[1:]:
                    spec = f"g{index}.{short}" + (f"/{scale}" if scale and scale != 1 else "")
                    add((spec, values.get(short)))

        if now - self.last_slow >= SLOW_EVERY:
            self.last_slow = now
            scanned = self._processes()
            self.slow_values = {}
            if scanned:
                count, agents = scanned
                self.slow_values = {"procs": count, **{f"ag.{k}": v for k, v in agents.items()}}
            slow = self.slow_values
        else:
            slow = {}
        for key in ("procs", *(f"ag.{k}" for k in AGENT_NAMES)):
            add((key, slow.get(key)))

        self.prev, self.prev_time = cur, now
        specs = tuple(spec for spec, _ in out)
        values = [value for _, value in out]
        meta = {"if": dict(self.interfaces), "mtotal": mib(mem.get("MemTotal")), "ncpu": len(cores)}
        notes = {k: v for k, v in self.notes.items() if v}
        if notes:
            meta["notes"] = notes
        return specs, values, meta
