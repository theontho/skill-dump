"""macOS sampler: Mach/sysctl calls through ctypes, no sudo, few child processes.

Per sample it makes only in-process calls.  One long-lived ``iostat`` child reports
disk throughput, and ``pmset -g batt`` runs once a minute for AC/battery state.
"""

from __future__ import annotations

import ctypes
import ctypes.util
import os
import re
import socket
import subprocess
import sys
import threading
import time

import power
from collect_linux import AGENT_NAMES, BUSY_CORE_PERCENT, SLOW_EVERY, agent_kind, cpu_split, sig

POWER_EVERY = 60
IF_EVERY = 300

# The pure parsers below are tested on Linux too. A plain flag rather than a
# sys.platform test keeps the type checker analysing this module on Linux.
MACOS = sys.platform == "darwin"
if MACOS:
    _libc = ctypes.CDLL(ctypes.util.find_library("c"), use_errno=True)
    _libc.mach_host_self.restype = ctypes.c_uint
    _libc.sysctlbyname.argtypes = [ctypes.c_char_p, ctypes.c_void_p, ctypes.POINTER(ctypes.c_size_t), ctypes.c_void_p, ctypes.c_size_t]
    _libc.sysctl.argtypes = [ctypes.POINTER(ctypes.c_int), ctypes.c_uint, ctypes.c_void_p, ctypes.POINTER(ctypes.c_size_t), ctypes.c_void_p, ctypes.c_size_t]
    _libc.host_processor_info.argtypes = [
        ctypes.c_uint, ctypes.c_int, ctypes.POINTER(ctypes.c_uint),
        ctypes.POINTER(ctypes.POINTER(ctypes.c_int)), ctypes.POINTER(ctypes.c_uint),
    ]
    _libc.host_statistics64.argtypes = [ctypes.c_uint, ctypes.c_int, ctypes.c_void_p, ctypes.POINTER(ctypes.c_uint)]
    _libc.vm_deallocate.argtypes = [ctypes.c_uint, ctypes.c_size_t, ctypes.c_size_t]
    _HOST = _libc.mach_host_self()
    _TASK = ctypes.c_uint.in_dll(_libc, "mach_task_self_").value
PAGE = os.sysconf("SC_PAGESIZE")


class VMStats64(ctypes.Structure):
    _fields_ = [
        ("free_count", ctypes.c_uint), ("active_count", ctypes.c_uint),
        ("inactive_count", ctypes.c_uint), ("wire_count", ctypes.c_uint),
        ("zero_fill_count", ctypes.c_uint64), ("reactivations", ctypes.c_uint64),
        ("pageins", ctypes.c_uint64), ("pageouts", ctypes.c_uint64),
        ("faults", ctypes.c_uint64), ("cow_faults", ctypes.c_uint64),
        ("lookups", ctypes.c_uint64), ("hits", ctypes.c_uint64), ("purges", ctypes.c_uint64),
        ("purgeable_count", ctypes.c_uint), ("speculative_count", ctypes.c_uint),
        ("decompressions", ctypes.c_uint64), ("compressions", ctypes.c_uint64),
        ("swapins", ctypes.c_uint64), ("swapouts", ctypes.c_uint64),
        ("compressor_page_count", ctypes.c_uint), ("throttled_count", ctypes.c_uint),
        ("external_page_count", ctypes.c_uint), ("internal_page_count", ctypes.c_uint),
        ("total_uncompressed_pages_in_compressor", ctypes.c_uint64),
    ]


class XswUsage(ctypes.Structure):
    _fields_ = [("total", ctypes.c_uint64), ("avail", ctypes.c_uint64), ("used", ctypes.c_uint64),
                ("pagesize", ctypes.c_uint32), ("encrypted", ctypes.c_int)]


def sysctl_value(name: str, ctype):
    value = ctype()
    size = ctypes.c_size_t(ctypes.sizeof(value))
    if _libc.sysctlbyname(name.encode(), ctypes.byref(value), ctypes.byref(size), None, 0) != 0:
        return None
    return value


def core_ticks():
    """Per-core [user, nice, system, idle, iowait, irq, softirq, steal] ticks (Linux order)."""
    count = ctypes.c_uint()
    info = ctypes.POINTER(ctypes.c_int)()
    info_count = ctypes.c_uint()
    if _libc.host_processor_info(_HOST, 2, ctypes.byref(count), ctypes.byref(info), ctypes.byref(info_count)):
        return []
    try:
        cores = []
        for i in range(count.value):
            user, system, idle, nice = (info[i * 4 + k] & 0xFFFFFFFF for k in range(4))
            cores.append([user, nice, system, idle, 0, 0, 0, 0])
        return cores
    finally:
        _libc.vm_deallocate(_TASK, ctypes.cast(info, ctypes.c_void_p).value, info_count.value * 4)


def vm_stats():
    stats = VMStats64()
    count = ctypes.c_uint(ctypes.sizeof(stats) // 4)
    if _libc.host_statistics64(_HOST, 4, ctypes.byref(stats), ctypes.byref(count)):
        return None
    return stats


def parse_iflist2(buffer: bytes):
    """Parse sysctl NET_RT_IFLIST2 -> {index: (ibytes, obytes)} from RTM_IFINFO2 messages."""
    out = {}
    offset = 0
    while offset + 4 <= len(buffer):
        length = int.from_bytes(buffer[offset:offset + 2], "little")
        if length == 0:
            break
        kind = buffer[offset + 3]
        if kind == 0x12:  # RTM_IFINFO2: if_msghdr2 header, then if_data64 at byte 32
            index = int.from_bytes(buffer[offset + 12:offset + 14], "little")
            data = offset + 32
            # if_data64: 8 x u_char, u_int32 mtu, metric, then u_int64 baudrate, ipackets,
            # ierrors, opackets, oerrors, collisions, ibytes, obytes
            ibytes = int.from_bytes(buffer[data + 64:data + 72], "little")
            obytes = int.from_bytes(buffer[data + 72:data + 80], "little")
            out[index] = (ibytes, obytes)
        offset += length
    return out


def interface_bytes():
    mib = (ctypes.c_int * 6)(4, 17, 0, 0, 6, 0)  # CTL_NET, PF_ROUTE, 0, 0, NET_RT_IFLIST2, 0
    size = ctypes.c_size_t()
    if _libc.sysctl(mib, 6, None, ctypes.byref(size), None, 0):
        return {}
    buffer = ctypes.create_string_buffer(size.value + 4096)
    size = ctypes.c_size_t(len(buffer))
    if _libc.sysctl(mib, 6, buffer, ctypes.byref(size), None, 0):
        return {}
    by_index = parse_iflist2(buffer.raw[: size.value])
    out = {}
    for index, counters in by_index.items():
        try:
            out[socket.if_indextoname(index)] = counters
        except OSError:
            pass
    return out


def counter_delta(current: int, previous: int) -> int:
    """Byte-counter delta; unprivileged NET_RT_IFLIST2 reads wrap at 2**32."""
    if current >= previous:
        return current - previous
    return (current - previous) % 2**32 if previous < 2**32 else 0


def parse_hardware_ports(text: str) -> dict[str, str]:
    """networksetup -listallhardwareports -> {device: wifi|ether|bridge|other}."""
    out = {}
    port = None
    for line in text.splitlines():
        if line.startswith("Hardware Port:"):
            port = line.split(":", 1)[1].strip()
        elif line.startswith("Device:") and port:
            device = line.split(":", 1)[1].strip()
            lower = port.lower()
            if "wi-fi" in lower or "airport" in lower:
                out[device] = "wifi"
            elif "bridge" in lower:
                out[device] = "bridge"
            elif "ethernet" in lower or "lan" in lower or "thunderbolt" in lower or "usb" in lower:
                out[device] = "ether"
            else:
                out[device] = "other"
    return out


def parse_pmset_batt(text: str):
    """pmset -g batt -> (on_ac 0/1 or None, battery percent or None)."""
    ac = None
    if "'AC Power'" in text:
        ac = 1
    elif "'Battery Power'" in text:
        ac = 0
    match = re.search(r"(\d+)%", text)
    return ac, int(match.group(1)) if match else None


def thermal_state():
    """NSProcessInfo.thermalState: 0 nominal, 1 fair, 2 serious, 3 critical."""
    try:
        objc = ctypes.CDLL(ctypes.util.find_library("objc"))
        ctypes.CDLL("/System/Library/Frameworks/Foundation.framework/Foundation")
        objc.objc_getClass.restype = ctypes.c_void_p
        objc.sel_registerName.restype = ctypes.c_void_p
        send = objc.objc_msgSend
        send.restype = ctypes.c_void_p
        send.argtypes = [ctypes.c_void_p, ctypes.c_void_p]
        info = send(objc.objc_getClass(b"NSProcessInfo"), objc.sel_registerName(b"processInfo"))
        selector = objc.sel_registerName(b"thermalState")

        def read():
            return int(send(info, selector) or 0)

        read()
        return read
    except (OSError, AttributeError, TypeError):
        return None


KINFO_PROC_SIZE = 648
P_COMM_OFFSET = 243


def process_names():
    mib = (ctypes.c_int * 4)(1, 14, 0, 0)  # CTL_KERN, KERN_PROC, KERN_PROC_ALL
    size = ctypes.c_size_t()
    if _libc.sysctl(mib, 3, None, ctypes.byref(size), None, 0):
        return None
    buffer = ctypes.create_string_buffer(size.value + 64 * KINFO_PROC_SIZE)
    size = ctypes.c_size_t(len(buffer))
    if _libc.sysctl(mib, 3, buffer, ctypes.byref(size), None, 0):
        return None
    raw = buffer.raw
    names = []
    for offset in range(0, size.value - KINFO_PROC_SIZE + 1, KINFO_PROC_SIZE):
        comm = raw[offset + P_COMM_OFFSET: offset + P_COMM_OFFSET + 17]
        names.append(comm.split(b"\0", 1)[0].decode(errors="replace"))
    return names


def parse_iostat_header(line: str) -> list[str]:
    return line.split()


def parse_iostat_row(line: str, disks: list[str]):
    """iostat -d row (KB/t tps MB/s per disk) -> {disk: KiB/s}."""
    fields = line.split()
    if len(fields) != 3 * len(disks):
        return None
    try:
        return {disk: float(fields[3 * i + 2]) * 1024 for i, disk in enumerate(disks)}
    except ValueError:
        return None


class IostatReader:
    def __init__(self, interval: float):
        self.interval = max(1, int(round(interval)))
        self.latest: tuple[float, dict] | None = None
        self.process = None
        self.stopped = False
        threading.Thread(target=self._loop, name="iostat", daemon=True).start()

    def _loop(self):
        while not self.stopped:
            try:
                self.process = subprocess.Popen(
                    ["iostat", "-d", "-n", "16", "-w", str(self.interval)],
                    stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL,
                    text=True, bufsize=1,
                )
                assert self.process.stdout is not None  # stdout=PIPE
                disks: list[str] = []
                first = True
                for line in self.process.stdout:
                    stripped = line.strip()
                    if stripped.startswith("disk"):
                        disks, first = parse_iostat_header(stripped), True
                    elif stripped.startswith("KB/t"):
                        continue
                    elif disks:
                        row = parse_iostat_row(stripped, disks)
                        if row is not None:
                            if not first:  # first row is the since-boot average
                                self.latest = (time.monotonic(), row)
                            first = False
                self.process.wait()
            except OSError:
                pass
            if not self.stopped:
                time.sleep(10)

    def snapshot(self, now):
        if self.latest and now - self.latest[0] <= 3 * self.interval + 2:
            return self.latest[1]
        return {}

    def stop(self):
        self.stopped = True
        if self.process and self.process.poll() is None:
            self.process.terminate()


class MacCollector:
    default_interval = 5.0

    def __init__(self, interval=5.0, config=None):
        self.interval = interval
        self.plug = power.plug_from_config(config or {})
        self.last_mac_power = -1e9
        self.has_mac_power = False
        self.prev: dict = {}
        self.prev_time = None
        self.iostat = IostatReader(interval)
        self.thermal = thermal_state()
        self.last_power = -1e9
        self.power = (None, None)
        self.last_if = -1e9
        self.kinds: dict[str, str] = {}
        self.last_slow = -1e9
        self.disks: list[str] = []

    def close(self):
        self.iostat.stop()
        if self.plug:
            self.plug.stop()

    def _refresh_interfaces(self):
        try:
            text = subprocess.run(
                ["networksetup", "-listallhardwareports"], capture_output=True, text=True, timeout=10, check=False
            ).stdout
            kinds = parse_hardware_ports(text)
        except (OSError, subprocess.SubprocessError):
            kinds = {}
        self.kinds = {k: v for k, v in kinds.items() if v in ("wifi", "ether")}

    def sample(self, now: float | None = None):
        now = time.monotonic() if now is None else now
        dt = None if self.prev_time is None else max(now - self.prev_time, 1e-3)
        prev, cur = self.prev, {}
        out: list[tuple[str, int | None]] = []
        add = out.append

        cores = core_ticks()
        total = [sum(c[i] for c in cores) for i in range(8)] if cores else None
        cur["cpu"], cur["cores"] = total, cores
        split = cpu_split(prev["cpu"], total) if prev.get("cpu") and total else None
        busy = []
        if prev.get("cores") and len(prev["cores"]) == len(cores):
            busy = [s["busy"] for p, c in zip(prev["cores"], cores, strict=True) if (s := cpu_split(p, c))]
        pct = (lambda k: round(split[k] * 10)) if split else (lambda k: None)
        add(("cpu/10", pct("busy")))
        add(("usr/10", pct("usr")))
        add(("sys/10", pct("sys")))
        add(("nic/10", pct("nic")))
        add(("cmax/10", round(max(busy) * 10) if busy else None))
        add(("cbusy", sum(1 for b in busy if b >= BUSY_CORE_PERCENT) if busy else None))
        add(("load1/100", round(os.getloadavg()[0] * 100)))

        vm = vm_stats()
        if vm is not None:
            mib = lambda pages: round(pages * PAGE / 2**20)  # noqa: E731
            add(("mavail", mib(vm.free_count + vm.inactive_count + vm.speculative_count + vm.purgeable_count)))
            app = vm.internal_page_count - vm.purgeable_count
            add(("mused", mib(app + vm.wire_count + vm.compressor_page_count)))
            add(("mcache", mib(vm.external_page_count + vm.purgeable_count)))
            add(("mwired", mib(vm.wire_count)))
            add(("mcomp", mib(vm.compressor_page_count)))
            add(("mcsrc", mib(vm.total_uncompressed_pages_in_compressor)))
            for key, short in (("swapins", "swin"), ("swapouts", "swout"), ("pageins", "pgin"), ("decompressions", "dcmp")):
                value = getattr(vm, key)
                cur[short] = value
                previous = prev.get(short)
                add((short, sig((value - previous) / dt, 2) if dt and previous is not None and value >= previous else None))
        level = sysctl_value("kern.memorystatus_vm_pressure_level", ctypes.c_int)
        add(("mpress", level.value if level is not None else None))
        swap = sysctl_value("vm.swapusage", XswUsage)
        add(("swap", round(swap.used / 2**20) if swap is not None else None))

        if now - self.last_if >= IF_EVERY:
            self._refresh_interfaces()
            self.last_if = now
        counters = interface_bytes()
        for name in sorted(self.kinds):
            if name not in counters:
                continue
            if counters[name] == (0, 0):
                continue  # never-used port (for example an idle dock NIC)
            cur[f"n.{name}"] = counters[name]
            p = prev.get(f"n.{name}")
            add((f"n.{name}.rx", sig(counter_delta(counters[name][0], p[0]) / 1024 / dt) if dt and p else None))
            add((f"n.{name}.tx", sig(counter_delta(counters[name][1], p[1]) / 1024 / dt) if dt and p else None))

        disks = self.iostat.snapshot(now)
        self.disks = sorted(set(self.disks) | set(disks))
        for disk in self.disks:
            value = disks.get(disk)
            add((f"d.{disk}.io", sig(value) if value is not None else None))

        if self.thermal:
            try:
                add(("therm", self.thermal()))
            except (OSError, ValueError):
                add(("therm", None))

        if now - self.last_power >= POWER_EVERY:
            self.last_power = now
            try:
                text = subprocess.run(["pmset", "-g", "batt"], capture_output=True, text=True, timeout=10, check=False).stdout
                self.power = parse_pmset_batt(text)
            except (OSError, subprocess.SubprocessError):
                self.power = (None, None)
        readings = None
        if now - self.last_mac_power >= power.MAC_POWER_EVERY:
            self.last_mac_power = now
            readings = power.mac_power()
            self.has_mac_power = self.has_mac_power or readings is not None
        if self.has_mac_power:  # keep the columns stable between sparse readings
            out.extend(readings or [("p.sys/10", None), ("p.in/10", None), ("p.batt/10", None)])
        if self.plug:
            out.extend(self.plug.sample(now))
        add(("ac", self.power[0]))
        add(("batt", self.power[1]))

        slow = {}
        if now - self.last_slow >= SLOW_EVERY:
            self.last_slow = now
            names = process_names()
            if names is not None:
                slow["procs"] = len(names)
                kinds = [agent_kind(n) for n in names]
                for agent in AGENT_NAMES:
                    slow[f"ag.{agent}"] = kinds.count(agent)
        for key in ("procs", *(f"ag.{k}" for k in AGENT_NAMES)):
            add((key, slow.get(key)))

        self.prev, self.prev_time = cur, now
        meta = {"if": {k: v for k, v in self.kinds.items() if f"n.{k}" in cur}, "ncpu": len(cores)}
        return tuple(s for s, _ in out), [v for _, v in out], meta
