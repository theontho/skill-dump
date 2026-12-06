# host-telemetry

A small, uniform telemetry collector for Linux and macOS hosts. It keeps per-second
samples that survive hard resets (for crash forensics), rolls them up into bounded,
compressed tiers, and reports summaries, energy use and electricity cost.
Python **3.11+**, standard library only. It needs no root and no external daemons.

```sh
host-telemetry enable                 # start the installed service now and at login (opt-in)
host-telemetry status                 # service state, last sample, disk use per tier
host-telemetry show -n 20             # recent samples, human-readable
host-telemetry tail                   # same, then follow
host-telemetry summary --since 7d     # avg/p50/p95/max, % time over thresholds, by hour, power/cost
host-telemetry summary --since 24h --json
host-telemetry export --since 2h --metrics 'cpu,t.cpu,g0.*' > last2h.csv
host-telemetry disable
```

`--since`/`--until` take `30m`, `12h`, `7d`, `2w`, epoch seconds or ISO times (local).
`--tier raw|1m|15m` overrides the automatic choice (raw up to 6 h, 1-minute up to the
1m retention, 15-minute beyond).

## What it records

Linux (default every 1 s, from `/proc` and `/sys`):

| Columns | Meaning |
| --- | --- |
| `cpu usr sys iow nic` | CPU busy and its split, % (sys includes irq/softirq) |
| `cmax cbusy` | busiest core %, cores at or above 80 % |
| `load1 run blk forks` | load average, runnable/blocked tasks, forks/s |
| `psi.{cpu,mem,io}[f]` | PSI some/full avg10 %; `st.*` = exact stalled ms per second from the `total` deltas |
| `mavail mused mcache swap` | MiB; `swin swout majflt` pages/s; `zorig zmem` zram MiB; `arc` ZFS ARC MiB |
| `d.<disk>.{r,w,u}` | physical disks only: KiB/s read/write, busy % |
| `n.<if>.{rx,tx}` | KiB/s for physical NICs (kind recorded as ether/wifi) and `tailscale0` |
| `t.cpu t.nvme0 t.agpu t.<disk>` | k10temp Tctl or coretemp package, NVMe composite, amdgpu edge, drivetemp °C |
| `g<N>.{pw,t,u,mu,mem,sm,mclk,fan,thr,ps}` | NVIDIA power W, °C, util %, mem util %, MiB used, clocks, fan %, `clocks_event_reasons` bitmask, P-state |
| `p.pkg p.core` | CPU package/core watts from RAPL (if readable, below) |
| `p.apu` | amdgpu APU power (PPT) watts, when the hwmon exposes it |
| `p.wall e.wall` | optional smart plug: watts and its own Wh counter |
| `procs ag.{claude,codex,node}` | process count and agent processes, every 30 s |

NVIDIA data comes from one long-lived `nvidia-smi --query-gpu=... -lms 1000` child
(killed with the collector), not a process per sample. Rates use 2–3 significant
digits, so they compress well.

macOS (default every 5 s): CPU split and per-core summary (`host_processor_info`),
load, memory (`mavail mused mcache mwired mcomp mcsrc`, MiB), pressure level
`mpress` (1 normal, 2 warn, 4 critical), swap, swap/page-in/decompression rates,
Wi-Fi vs Ethernet bytes per interface (`networksetup` names the ports),
`d.<disk>.io` KiB/s (one long-lived `iostat`; macOS doesn't split reads and writes),
`therm` (NSProcessInfo thermal state, 0–3), `ac`/`batt` (`pmset -g batt` once a
minute), and whole-Mac power every 15 s from `ioreg -rn AppleSmartBattery`
`PowerTelemetryData`: `p.sys` (system load W), `p.in` (adapter input W) and
`p.batt` (battery W, negative when discharging). Per-sample data uses in-process
Mach/sysctl calls. CPU and GPU temperatures need `powermetrics` (sudo), so they
aren't recorded.

## Storage

Under `~/.local/state/host-telemetry/` (or `--dir`, `HOST_TELEMETRY_DIR`, or `dir`
in the config), split into UTC days:

| Tier | File | Kept (default) |
| --- | --- | --- |
| raw samples | `raw/DAY.csv` today, `raw/DAY.htz` after | 7 days |
| 1-minute n/avg/max | `1m/DAY.htz` | 90 days |
| 15-minute n/avg/max | `15m/DAY.htz` | 730 days |

**Today's file** is append-only CSV of fixed-point integers, with a `#cols` header
whenever the column set changes (a disk or interface appears). Each sample is
flushed to the kernel at once and `fsync`ed every 5 s (`fsync_seconds`), so a
hard reset loses at most about 5 s. On restart a torn last line is truncated.

**At day rollover** the collector starts a niced `host-telemetry compact`. It
reads the finished day, writes the 1m and 15m aggregates and a columnar archive,
removes the CSV and applies retention. `.htz` is xz over a column-wise,
delta-from-previous text encoding. Slowly changing metrics become runs of zeros,
and timestamps become runs of ones. The command is idempotent and safe to run
by hand. Days that weren't archived yet (for example after downtime) are
compacted at the next start.

Why not SQLite: it has no compression, so 65 integer columns cost about 150–200
bytes per row (13–17 MB/day), and retention would need `DELETE` + `VACUUM`. Per-day
files make retention an `unlink`, make durability a plain append+fsync, and let
the archive use a format chosen for compression.

Measured on lin-big (Ryzen 5600X, RTX 3090, 65 columns, 301 samples at 1 s,
scaled to a day):

| Encoding | bytes/day |
| --- | --- |
| live CSV (today only) | 18.2 MB |
| gzip -6 of that CSV | 4.9 MB |
| xz -9 of that CSV | 3.8 MB |
| **columnar delta + xz (`.htz`)** | **3.0 MB** (3.4 MB from a 3-minute run) |
| 1-minute tier | 0.45 MB |

At full retention that comes to about 21–24 MB raw + 41 MB 1m + about 30 MB 15m + 18 MB
for today, under 120 MB per host in total. A Mac at 5 s writes about 0.8 MB/day raw.
`host-telemetry status` prints the measured per-day size and the full-retention
projection for each host.

Collector CPU on lin-big (measured under load average 10–19): 0.21 % of one core (1.8 ms
per 1 s sample) plus 0.14 % for the `nvidia-smi` child, so 0.35 % in total. Memory is about 28 MB RSS.
The old crash-telemetry spawned `nvidia-smi` every second. The NAS (4-core APU, ZFS, 4 disks) measured 0.18 %. On the M1 Pro it
uses about 0.16 % at 5 s.

## Configuration (optional)

`~/.config/host-telemetry/config.toml` (or `--config PATH`):

```toml
interval = 1            # seconds; Linux default 1, macOS 5
fsync_seconds = 5
# dir = "~/.local/state/host-telemetry"

[retention]             # days per tier
raw = 7
1m = 90
15m = 730

[thresholds]            # summary reports % of time at or above; globs allowed
cpu = 90
"t.cpu" = 85
"g*.t" = 80

[power]
price_per_kwh = 0.55    # unset by default; costs appear once set
currency = "$"
baseline_watts = 30     # rest of the system for the wall estimate (board, RAM, drives, fans)
psu_efficiency = 0.9

[power.plug]            # optional wall meter, off unless configured
type = "shelly"         # "shelly" (Gen2/Gen3 RPC) or "tasmota"
url = "http://192.168.1.50"
channel = 0             # Shelly switch id
interval = 10
```

To add a plug type, add a `(path, parser)` entry to `PLUGS` in `power.py`. The
parser takes the decoded JSON and returns `(watts, total Wh)`.

## Power, energy and cost

`summary` prints the average, p5, p95 and max watts for each source it has:
`cpu_pkg`, `cpu_core` (part of the package), `apu`, `gpu` (all NVIDIA GPUs
added together), `mac_system`, `mac_input` and `wall`. It also prints kWh for the
window and the cost at `price_per_kwh`. Energy integrates each reading until the
next one, capped at 120 s (raw) or one bucket, so downtime isn't counted.

Without a plug or Mac telemetry it adds `wall_estimate = (cpu_pkg or apu + gpu +
baseline_watts) / psu_efficiency`. This is labelled as an estimate, and the
summary says when CPU power is missing. The **idle floor** is the p5 of the best
whole-system source (plug, Mac input, Mac system, then the estimate), with kWh
and cost per year. At $0.55/kWh, each always-on watt costs about $4.80 a year.

### Making RAPL readable (optional, Linux)

`/sys/class/powercap/intel-rapl:*/energy_uj` (AMD uses the same names) is
root-only (mode 0400) since the 2020 PLATYPUS fix. Without it, `p.pkg`/`p.core`
are skipped, the reason is recorded once in the day file's `#meta` notes, and
`summary` shows it. To opt in, add a tmpfiles.d rule (needs root once):

```sh
sudo tee /etc/tmpfiles.d/host-telemetry-rapl.conf <<'EOF'
z /sys/class/powercap/intel-rapl:0/energy_uj   0444 root root -
z /sys/class/powercap/intel-rapl:0:0/energy_uj 0444 root root -
EOF
sudo systemd-tmpfiles --create /etc/tmpfiles.d/host-telemetry-rapl.conf
```

Trade-off: PLATYPUS (CVE-2020-8694/8695) showed that unprivileged,
high-resolution energy readings can leak secrets, such as key bits, from other
processes or SGX enclaves through power side channels. That is why kernels made
these counters root-only. Making them world-readable gives every local user that
signal again. It is reasonable only on single-user machines where every local
account is trusted. Remove the file (and reboot, or `chmod 0400` the counters)
to undo it.

## Service

The installer links the command and renders the systemd user service (Linux:
`Restart=always`, `Nice=10`, `CPUWeight=20`, `IOWeight=10`) or
`~/Library/LaunchAgents/com.theontho.host-telemetry.plist` (macOS: KeepAlive,
background, low-priority I/O). **Installing doesn't start it.** Run
`host-telemetry enable` on each machine that should collect data, and
`host-telemetry disable` to stop. The launchd job ships `Disabled`, and
enable/disable persists in launchd's override database. When the tool changes,
an active Linux service restarts. That leaves a few seconds' gap in the samples.

## Migrating lin-big from crash-telemetry

lin-big runs a one-off `crash-telemetry` (`~/.local/bin/crash-telemetry`, user
unit `crash-telemetry.service`, log `~/.local/state/telemetry/telemetry.log`).
It spawns `nvidia-smi` every second and fsyncs about 8 MB/day of uncompressed text.
host-telemetry records a superset of it: `cpu`, `t.cpu` (Tctl), `load1`, `mavail`,
and GPU `g0.pw`/`g0.t`/`g0.u`/`g0.sm`. Its durability window is similar
(5 s instead of 1 s).

```sh
skill-dump update                         # after this lands
host-telemetry enable && sleep 10 && host-telemetry show -n 5
systemctl --user disable --now crash-telemetry.service
rm ~/.config/systemd/user/crash-telemetry.service ~/.local/bin/crash-telemetry
systemctl --user daemon-reload
# Keep or archive the old log; it is not imported:
xz -9 ~/.local/state/telemetry/telemetry.log   # or rm -r ~/.local/state/telemetry
```

To read the last seconds before a crash: `host-telemetry export --since
'2026-12-06T13:40' --until '2026-12-06T13:48' --tier raw`. Or use `show`
right after the reboot, which reads the newest raw file.
