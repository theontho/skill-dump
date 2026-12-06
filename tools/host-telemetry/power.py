"""Power sources: Linux RAPL and APU hwmon, macOS battery telemetry, optional smart plugs.

All readings are watts stored as tenths (``/10``).  Energy (kWh) is computed at
report time from average power and covered time, so storage stays one column per
source.  A smart plug's own energy counter is also kept (``e.wall``, Wh) because
it is exact across gaps.
"""

from __future__ import annotations

import json
import re
import subprocess
import threading
import time
import urllib.request
from pathlib import Path

PLUG_EVERY = 10
MAC_POWER_EVERY = 15


# --- Linux RAPL ----------------------------------------------------------------


class Rapl:
    """Package and core watts from powercap energy counters, with wraparound.

    The counters are root-only (0400) on recent kernels; when unreadable this
    records the reason once in ``self.problem`` and stops trying.
    """

    ZONES = (("intel-rapl:0", "p.pkg"), ("intel-rapl:0:0", "p.core"))

    def __init__(self, sys_root: Path):
        self.zones = []
        self.problem = None
        self.prev: dict[str, tuple[float, int]] = {}
        base = sys_root / "class/powercap"
        for zone, metric in self.ZONES:
            path = base / zone / "energy_uj"
            if not path.exists():
                continue
            try:
                limit = int((base / zone / "max_energy_range_uj").read_text())
                path.read_text()
            except PermissionError:
                self.problem = (
                    f"{path} is not readable by this user; see the host-telemetry README "
                    "for the optional tmpfiles.d rule"
                )
                self.zones = []
                return
            except (OSError, ValueError) as error:
                self.problem = f"{path}: {error}"
                continue
            self.zones.append((metric, str(path), limit))

    def sample(self, now: float):
        out = []
        for metric, path, limit in self.zones:
            try:
                with open(path, "rb", buffering=0) as stream:
                    energy = int(stream.read())
            except (OSError, ValueError):
                out.append((f"{metric}/10", None))
                continue
            previous = self.prev.get(metric)
            self.prev[metric] = (now, energy)
            watts = None
            if previous and now > previous[0]:
                delta = energy - previous[1]
                if delta < 0:
                    delta += limit
                watts = delta / 1e6 / (now - previous[0])
            out.append((f"{metric}/10", None if watts is None else round(watts * 10)))
        return out


def apu_power_path(sys_root: Path) -> Path | None:
    """amdgpu hwmon power (APU package/PPT on the NAS), microwatts."""
    for hw in sorted((sys_root / "class/hwmon").glob("hwmon*")):
        try:
            if (hw / "name").read_text().strip() != "amdgpu":
                continue
        except OSError:
            continue
        for name in ("power1_average", "power1_input"):
            if (hw / name).exists():
                return hw / name
    return None


def read_microwatts(path: Path | None):
    if path is None:
        return None
    try:
        with open(path, "rb", buffering=0) as stream:
            return round(int(stream.read()) / 1e5)  # tenths of a watt
    except (OSError, ValueError):
        return None


# --- macOS battery telemetry ------------------------------------------------------


def parse_power_telemetry(text: str) -> dict[str, int]:
    """``ioreg -rn AppleSmartBattery`` -> PowerTelemetryData fields (mW / counters)."""
    match = re.search(r'"PowerTelemetryData" = \{([^}]*)\}', text)
    if not match:
        return {}
    out = {}
    for key, value in re.findall(r'"(\w+)"=(\d+)', match.group(1)):
        number = int(value)
        if number >= 2**63:  # signed values are printed as unsigned 64-bit
            number -= 2**64
        out[key] = number
    return out


def mac_power():
    """Return [(spec, tenths of W)] for system load, adapter input and battery power."""
    try:
        text = subprocess.run(
            ["ioreg", "-rn", "AppleSmartBattery", "-k", "PowerTelemetryData"],
            capture_output=True, text=True, timeout=10, check=False,
        ).stdout
    except (OSError, subprocess.SubprocessError):
        return None
    data = parse_power_telemetry(text)
    if not data:
        return None
    tenths = lambda mw: None if mw is None else round(mw / 100)  # noqa: E731
    return [
        ("p.sys/10", tenths(data.get("SystemLoad"))),  # what the whole Mac draws
        ("p.in/10", tenths(data.get("SystemPowerIn"))),  # from the adapter (0 on battery)
        ("p.batt/10", tenths(data.get("BatteryPower"))),  # into(+)/out of(-) the battery
    ]


# --- smart plugs ------------------------------------------------------------------


def parse_shelly(data: dict):
    """Shelly Gen2/Gen3 Switch.GetStatus: apower W, aenergy.total Wh."""
    power = data.get("apower")
    total = (data.get("aenergy") or {}).get("total")
    return power, total


def parse_tasmota(data: dict):
    """Tasmota Status 8: StatusSNS.ENERGY.Power W, Total kWh."""
    energy = (data.get("StatusSNS") or {}).get("ENERGY") or {}
    power = energy.get("Power")
    if isinstance(power, list):  # multi-channel devices
        power = sum(power)
    total = energy.get("Total")
    return power, None if total is None else total * 1000


# type -> (path appended to the configured URL, parser returning (W, Wh total))
PLUGS = {
    "shelly": ("/rpc/Switch.GetStatus?id={channel}", parse_shelly),
    "tasmota": ("/cm?cmnd=Status%208", parse_tasmota),
}


class PlugReader:
    """Poll a smart plug over local HTTP in a background thread."""

    def __init__(self, config: dict):
        kind = config.get("type")
        if kind not in PLUGS:
            raise ValueError(f"power.plug.type must be one of: {', '.join(PLUGS)}")
        path, self.parse = PLUGS[kind]
        self.url = config["url"].rstrip("/") + path.format(channel=int(config.get("channel", 0)))
        self.every = float(config.get("interval", PLUG_EVERY))
        self.timeout = float(config.get("timeout", 3))
        self.latest = None
        self.problem = None
        self.stopped = False
        threading.Thread(target=self._loop, name="plug", daemon=True).start()

    def poll(self):
        with urllib.request.urlopen(self.url, timeout=self.timeout) as response:  # noqa: S310 -- local plug URL from config
            power, total = self.parse(json.loads(response.read()))
        return float(power) if power is not None else None, float(total) if total is not None else None

    def _loop(self):
        while not self.stopped:
            try:
                self.latest = (time.monotonic(), *self.poll())
                self.problem = None
            except (OSError, ValueError, TypeError, AttributeError) as error:
                self.problem = f"plug {self.url}: {error}"
            time.sleep(self.every)

    def sample(self, now: float):
        """Fresh readings only once per poll, so averages aren't weighted by repeats."""
        latest = self.latest
        if latest is None or now - latest[0] > 3 * self.every:
            return [("p.wall/10", None), ("e.wall", None)]
        self.latest = None
        _, power, total = latest
        return [
            ("p.wall/10", None if power is None else round(power * 10)),
            ("e.wall", None if total is None else round(total)),
        ]

    def stop(self):
        self.stopped = True


def plug_from_config(config: dict):
    plug = (config.get("power") or {}).get("plug")
    if not plug or not plug.get("url") or not plug.get("enabled", True):
        return None
    return PlugReader(plug)
