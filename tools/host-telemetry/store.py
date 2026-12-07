"""On-disk format, tiered aggregation, compaction and retention for host-telemetry.

Layout under the state directory (UTC days, so DST never splits or merges a file)::

    raw/YYYY-MM-DD.csv   today's samples, append-only text, fsynced every few seconds
    raw/YYYY-MM-DD.htz   finished days, columnar delta encoding, xz-compressed
    1m/YYYY-MM-DD.htz    one-minute buckets (n, avg and max of every metric)
    15m/YYYY-MM-DD.htz   fifteen-minute buckets, same columns

Every value is a fixed-point integer.  A column spec is ``name`` or ``name/scale``;
the real value is ``stored / scale``.  Specs travel with the data (``#cols`` lines),
so files stay readable after metrics are added, removed or rescaled.

Live ``.csv`` files::

    #ht1 host=NAME os=Linux interval=1
    #meta {"if": {"eno1": "ether"}}        (merged; later lines win)
    #cols t,cpu/10,load1/100,...           (repeated whenever the column set changes)
    1765032464,745,980,...                 (empty field = not measured)

A torn final line after a hard reset has the wrong field count and is skipped.

``.htz`` archives are xz-compressed text with the same ``#`` header lines, but each
``#cols`` segment is followed by ``#rows N`` and then one line *per column* holding
comma-separated deltas from the previous non-empty value of that column.  Slowly
changing columns become runs of ``0`` and the timestamp column a run of ``1``, which
xz shrinks far better than row-wise CSV.
"""

from __future__ import annotations

import fcntl
import json
import lzma
import math
import os
import tempfile
from array import array
from contextlib import contextmanager
from datetime import UTC, date, datetime, timedelta
from pathlib import Path

NA = -(2**63)  # missing value inside arrays
TIERS = {"raw": 0, "1m": 60, "15m": 900}
DEFAULT_RETENTION = {"raw": 7, "1m": 90, "15m": 730}
MAX_SUFFIX = "~max"


def spec_name(spec: str) -> str:
    return spec.split("/", 1)[0]


def spec_scale(spec: str) -> int:
    _, _, scale = spec.partition("/")
    return int(scale) if scale else 1


def day_of(timestamp: float) -> str:
    return datetime.fromtimestamp(timestamp, UTC).date().isoformat()


class Segment:
    """A run of rows sharing one column set, stored column-wise."""

    __slots__ = ("specs", "columns")

    def __init__(self, specs):
        self.specs = list(specs)
        self.columns = [array("q") for _ in self.specs]

    def __len__(self):
        return len(self.columns[0]) if self.columns else 0

    def append(self, values):
        for column, value in zip(self.columns, values, strict=True):
            column.append(NA if value is None else value)

    def real(self, index):
        """Return column ``index`` as floats, ``None`` where missing."""
        scale = spec_scale(self.specs[index])
        return [None if v == NA else v / scale for v in self.columns[index]]


class Table:
    """Segments plus merged metadata, as read from one or more files."""

    def __init__(self):
        self.header: dict[str, str] = {}
        self.meta: dict = {}
        self.segments: list[Segment] = []

    def extend(self, other: Table):
        self.header.update(other.header)
        merge_meta(self.meta, other.meta)
        self.segments.extend(other.segments)

    def rows(self):
        return sum(len(s) for s in self.segments)

    def names(self):
        seen = {}
        for segment in self.segments:
            for spec in segment.specs[1:]:
                seen.setdefault(spec_name(spec), spec_scale(spec))
        return seen


def merge_meta(into: dict, update: dict):
    for key, value in update.items():
        if isinstance(value, dict) and isinstance(into.get(key), dict):
            into[key].update(value)
        else:
            into[key] = value


def _header_line(line: str, table: Table):
    if line.startswith("#ht1"):
        for word in line.split()[1:]:
            key, _, value = word.partition("=")
            table.header[key] = value
    elif line.startswith("#meta "):
        try:
            merge_meta(table.meta, json.loads(line[6:]))
        except ValueError:
            pass


def parse_csv_text(text: str) -> Table:
    table = Table()
    segment = None
    width = 0
    lines = text.split("\n")
    lines.pop()  # "" after the final newline, or an unterminated (possibly torn) line
    for line in lines:
        if not line:
            continue
        if line[0] == "#":
            if line.startswith("#cols "):
                segment = Segment(line[6:].split(","))
                width = len(segment.specs)
                table.segments.append(segment)
            else:
                _header_line(line, table)
            continue
        if segment is None:
            continue
        fields = line.split(",")
        if len(fields) != width:
            continue  # torn write from a hard reset
        try:
            values = [int(f) if f else None for f in fields]
        except ValueError:
            continue
        if values[0] is None:
            continue
        segment.append(values)
    table.segments = [s for s in table.segments if len(s)]
    return table


def encode_archive(table: Table) -> bytes:
    lines = []
    if table.header:
        lines.append("#ht1 " + " ".join(f"{k}={v}" for k, v in table.header.items()))
    if table.meta:
        lines.append("#meta " + json.dumps(table.meta, separators=(",", ":"), sort_keys=True))
    for segment in table.segments:
        if not len(segment):
            continue
        lines.append("#cols " + ",".join(segment.specs))
        lines.append(f"#rows {len(segment)}")
        for column in segment.columns:
            previous = 0
            out = []
            for value in column:
                if value == NA:
                    out.append("")
                else:
                    out.append(str(value - previous))
                    previous = value
            lines.append(",".join(out))
    text = "\n".join(lines) + "\n"
    return lzma.compress(text.encode(), preset=6 | lzma.PRESET_EXTREME)


def decode_archive(blob: bytes) -> Table:
    table = Table()
    lines = lzma.decompress(blob).decode().split("\n")
    index = 0
    while index < len(lines):
        line = lines[index]
        index += 1
        if line.startswith("#cols "):
            segment = Segment(line[6:].split(","))
            rows = int(lines[index].split()[1])
            index += 1
            for column in segment.columns:
                previous = 0
                for field in lines[index].split(",") if rows else []:
                    if field:
                        previous += int(field)
                        column.append(previous)
                    else:
                        column.append(NA)
                index += 1
                if len(column) != rows:
                    raise ValueError("corrupt archive: column length mismatch")
            table.segments.append(segment)
        elif line.startswith("#"):
            _header_line(line, table)
    return table


def read_file(path: Path) -> Table:
    if path.suffix == ".htz":
        return decode_archive(path.read_bytes())
    return parse_csv_text(path.read_text(errors="replace"))


# --- aggregation -------------------------------------------------------------


def aggregate(table: Table, seconds: int) -> Table:
    """Bucket a raw or aggregated table into ``seconds`` buckets (avg and max)."""
    buckets: dict[int, dict[str, list]] = {}
    counts: dict[int, int] = {}
    scales: dict[str, int] = {}
    for segment in table.segments:
        names = [spec_name(s) for s in segment.specs]
        times = segment.columns[0]
        if not len(times):
            continue
        # Consecutive rows in the same bucket form one range: cheap C-level slices.
        ranges = []
        start = 0
        current = times[0] // seconds
        for i in range(1, len(times)):
            b = times[i] // seconds
            if b != current:
                ranges.append((current, start, i))
                current, start = b, i
        ranges.append((current, start, len(times)))
        n_index = names.index("n") if "n" in names else None
        for bucket, lo, hi in ranges:
            if n_index is None:
                counts[bucket] = counts.get(bucket, 0) + hi - lo
            else:
                counts[bucket] = counts.get(bucket, 0) + sum(
                    v for v in segment.columns[n_index][lo:hi] if v != NA
                )
        weights = segment.columns[n_index] if n_index is not None else None
        for j in range(1, len(names)):
            name = names[j]
            if name == "n" or name.endswith(MAX_SUFFIX):
                continue
            scale = spec_scale(segment.specs[j])
            scales.setdefault(name, scale)
            column = segment.columns[j]
            max_index = None
            if weights is not None and name + MAX_SUFFIX in names:
                max_index = names.index(name + MAX_SUFFIX)
            for bucket, lo, hi in ranges:
                chunk = column[lo:hi]
                if weights is None:
                    values = [v for v in chunk if v != NA]
                    if not values:
                        continue
                    total, count, peak = sum(values), len(values), max(values)
                else:
                    total = count = 0
                    peak = None
                    maxes = segment.columns[max_index][lo:hi] if max_index is not None else chunk
                    for v, w, m in zip(chunk, weights[lo:hi], maxes, strict=True):
                        if v == NA:
                            continue
                        w = 1 if w == NA else w
                        total += v * w
                        count += w
                        if m != NA and (peak is None or m > peak):
                            peak = m
                    if not count:
                        continue
                    if peak is None:
                        peak = max(v for v in chunk if v != NA)
                acc = buckets.setdefault(bucket, {}).get(name)
                total_real, peak_real = total / scale, peak / scale
                if acc is None:
                    buckets[bucket][name] = [total_real, count, peak_real]
                else:
                    acc[0] += total_real
                    acc[1] += count
                    acc[2] = max(acc[2], peak_real)
    out = Table()
    out.header = dict(table.header, tier=f"{seconds}s")
    out.meta = dict(table.meta)
    specs = ["t", "n"]
    for name, scale in scales.items():
        suffix = f"/{scale}" if scale != 1 else ""
        specs += [name + suffix, name + MAX_SUFFIX + suffix]
    segment = Segment(specs)
    for bucket in sorted(counts):
        accs = buckets.get(bucket, {})
        row = [bucket * seconds, counts[bucket]]
        for name, scale in scales.items():
            acc = accs.get(name)
            if acc is None:
                row += [None, None]
            else:
                row += [round(acc[0] / acc[1] * scale), round(acc[2] * scale)]
        segment.append(row)
    if len(segment):
        out.segments.append(segment)
    return out


# --- live writer ---------------------------------------------------------------


def drop_partial_line(stream):
    """Truncate an unterminated last line left by a crash, so it can't be misread."""
    size = stream.seek(0, os.SEEK_END)
    position = size
    while position > 0:
        step = min(65536, position)
        stream.seek(position - step)
        chunk = stream.read(step)
        if position == size and chunk.endswith(b"\n"):
            return
        cut = chunk.rfind(b"\n")
        if cut >= 0:
            stream.truncate(position - step + cut + 1)
            stream.seek(0, os.SEEK_END)
            return
        position -= step
    stream.truncate(0)


class RawWriter:
    """Append samples to today's CSV; flush every sample, fsync every few seconds."""

    def __init__(self, root: Path, header: dict[str, str], fsync_seconds: float = 5.0):
        self.dir = Path(root) / "raw"
        self.dir.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.header = header
        self.fsync_seconds = fsync_seconds
        self.stream = None
        self.day = None
        self.specs = None
        self.meta_json = None
        self.last_sync = 0.0

    def _open(self, day: str):
        self.close()
        path = self.dir / f"{day}.csv"
        stream = open(path, "a+b")  # noqa: SIM115 -- kept open for the whole day
        if stream.seek(0, os.SEEK_END):
            drop_partial_line(stream)
        if not stream.tell():
            words = " ".join(f"{k}={v}" for k, v in self.header.items())
            stream.write(f"#ht1 {words}\n".encode())
        self.stream, self.day, self.specs, self.meta_json = stream, day, None, None
        return stream

    def write(self, timestamp: int, specs: tuple, values: list, meta: dict | None = None, now=None):
        """Append one sample; returns the previous day when the day rolled over."""
        rolled = None
        day = day_of(timestamp)
        stream = self.stream
        if day != self.day:
            rolled = self.day
            stream = self._open(day)
        elif stream is None:  # written again after close()
            stream = self._open(day)
        out = []
        if meta is not None:
            encoded = json.dumps(meta, separators=(",", ":"), sort_keys=True)
            if encoded != self.meta_json:
                out.append(f"#meta {encoded}\n")
                self.meta_json = encoded
        if specs != self.specs:
            out.append("#cols t," + ",".join(specs) + "\n")
            self.specs = specs
        out.append(f"{timestamp}," + ",".join("" if v is None else str(v) for v in values) + "\n")
        stream.write("".join(out).encode())
        stream.flush()  # survives a process crash; fsync below survives a reset
        now = now if now is not None else timestamp
        if now - self.last_sync >= self.fsync_seconds:
            self.sync(now)
        return rolled

    def sync(self, now=None):
        if self.stream:
            self.stream.flush()
            os.fsync(self.stream.fileno())
            self.last_sync = now if now is not None else datetime.now().timestamp()

    def close(self):
        if self.stream:
            self.sync()
            self.stream.close()
            self.stream = None


# --- compaction and retention --------------------------------------------------


@contextmanager
def file_lock(path: Path, blocking=True):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    with open(path, "a") as stream:
        flags = fcntl.LOCK_EX | (0 if blocking else fcntl.LOCK_NB)
        fcntl.flock(stream, flags)
        yield stream


def atomic_write(path: Path, data: bytes):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False, prefix=".tmp-") as stream:
        temporary = Path(stream.name)
        try:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(temporary, path)
        finally:
            temporary.unlink(missing_ok=True)


def compact(root: Path, today: str | None = None, retention: dict | None = None, log=None):
    """Archive finished raw days into all tiers, then apply retention. Idempotent."""
    root = Path(root)
    today = today or day_of(datetime.now(UTC).timestamp())
    retention = {**DEFAULT_RETENTION, **(retention or {})}
    done = []
    with file_lock(root / ".compact.lock"):
        for path in sorted((root / "raw").glob("????-??-??.csv")):
            day = path.stem
            if day >= today:
                continue
            table = read_file(path)
            for tier in ("1m", "15m"):
                atomic_write(root / tier / f"{day}.htz", encode_archive(aggregate(table, TIERS[tier])))
            atomic_write(root / "raw" / f"{day}.htz", encode_archive(table))
            path.unlink()
            done.append(day)
            if log:
                log(f"archived {day}: {table.rows()} samples")
        removed = apply_retention(root, today, retention)
    return done, removed


def apply_retention(root: Path, today: str, retention: dict):
    removed = []
    today_date = date.fromisoformat(today)
    for tier, days in retention.items():
        cutoff = (today_date - timedelta(days=int(days))).isoformat()
        for path in sorted((Path(root) / tier).glob("????-??-??.*")):
            if path.stem < cutoff and path.suffix in (".htz", ".csv"):
                path.unlink()
                removed.append(str(path))
    return removed


def files_for(root: Path, tier: str, start: float, end: float):
    """Paths in ``tier`` that can hold samples between two timestamps."""
    first, last = day_of(start), day_of(end)
    out = []
    for path in sorted((Path(root) / tier).glob("????-??-??.*")):
        if first <= path.stem <= last and path.suffix in (".csv", ".htz"):
            out.append(path)
    return out


def load(root: Path, tier: str, start: float, end: float) -> Table:
    """Read a time window at a tier; days not archived yet are aggregated from raw."""
    table = Table()
    days_done = set()
    if tier != "raw":
        for path in files_for(root, tier, start, end):
            table.extend(read_file(path))
            days_done.add(path.stem)
    for path in files_for(root, "raw", start, end):
        if path.stem in days_done:
            continue
        raw = read_file(path)
        table.extend(raw if tier == "raw" else aggregate(raw, TIERS[tier]))
        days_done.add(path.stem)
    return clip(table, start, end)


def clip(table: Table, start: float, end: float) -> Table:
    out = Table()
    out.header, out.meta = table.header, table.meta
    for segment in table.segments:
        times = segment.columns[0]
        keep = [i for i, t in enumerate(times) if start <= t <= end]
        if not keep:
            continue
        if len(keep) == len(times):
            out.segments.append(segment)
            continue
        lo, hi = keep[0], keep[-1] + 1
        if hi - lo == len(keep):
            clipped = Segment(segment.specs)
            clipped.columns = [c[lo:hi] for c in segment.columns]
        else:
            clipped = Segment(segment.specs)
            clipped.columns = [array("q", (c[i] for i in keep)) for c in segment.columns]
        out.segments.append(clipped)
    out.segments.sort(key=lambda s: s.columns[0][0])
    return out


def series(table: Table, name: str):
    """Return (times, values) for one metric across segments, skipping gaps."""
    times, values = [], []
    for segment in table.segments:
        names = [spec_name(s) for s in segment.specs]
        if name not in names:
            continue
        j = names.index(name)
        scale = spec_scale(segment.specs[j])
        for t, v in zip(segment.columns[0], segment.columns[j], strict=True):
            if v != NA:
                times.append(t)
                values.append(v / scale)
    return times, values


def percentile(sorted_values, fraction):
    if not sorted_values:
        return None
    position = (len(sorted_values) - 1) * fraction
    lower = math.floor(position)
    upper = math.ceil(position)
    if lower == upper:
        return sorted_values[lower]
    return sorted_values[lower] + (sorted_values[upper] - sorted_values[lower]) * (position - lower)


def tier_usage(root: Path):
    usage = {}
    for tier in TIERS:
        files = sorted((Path(root) / tier).glob("????-??-??.*"))
        files = [f for f in files if f.suffix in (".csv", ".htz")]
        usage[tier] = {
            "files": len(files),
            "bytes": sum(f.stat().st_size for f in files),
            "oldest": files[0].stem if files else None,
            "newest": files[-1].stem if files else None,
            "archived_bytes": [f.stat().st_size for f in files if f.suffix == ".htz"],
        }
    return usage
