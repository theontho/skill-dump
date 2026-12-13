#!/usr/bin/env python3
"""Keep one approved Chrome DevTools Protocol connection open for fresh agent shells."""

import argparse
import asyncio
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
import urllib.parse
import urllib.request
from typing import TypedDict, cast


STATE_ROOT = Path(os.environ.get(
    "AGENT_SESSION_STATE_HOME",
    str(Path(os.environ.get("XDG_STATE_HOME", str(Path.home() / ".local/state"))) /
        "copilot-agent-sessions"),
))
RUNTIME = STATE_ROOT / "cdp-session"
STATE_FILE = RUNTIME / "state.json"
DEADLINE_FILE = RUNTIME / "deadline"
LOG_FILE = RUNTIME / "daemon.log"
DURATION = 3600
DEFAULT_PORT = int(os.environ.get("CDP_SESSION_PORT", "9339"))
APPROVAL_TIMEOUT = 300
CLIENT_WAIT = 120
BLOCKED_METHODS = {"Browser.close", "Browser.crash", "Browser.crashGpuProcess"}
WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

MAC_SUPPORT = Path.home() / "Library/Application Support"
LINUX_CONFIG = Path(os.environ.get("XDG_CONFIG_HOME", str(Path.home() / ".config")))
PROFILES = {
    "brave": [MAC_SUPPORT / "BraveSoftware/Brave-Browser", LINUX_CONFIG / "BraveSoftware/Brave-Browser"],
    "chrome": [MAC_SUPPORT / "Google/Chrome", LINUX_CONFIG / "google-chrome"],
    "chromium": [MAC_SUPPORT / "Chromium", LINUX_CONFIG / "chromium"],
    "edge": [MAC_SUPPORT / "Microsoft Edge", LINUX_CONFIG / "microsoft-edge"],
}

JsonObject = dict[str, object]


class State(TypedDict):
    pid: int
    port: int
    status: str
    browser: str
    product: object
    upstream: str
    deadline: float | None


class DaemonConfig(TypedDict):
    port: int
    upstream: str
    browser: str
    duration: int


def json_object(value: object) -> JsonObject:
    """Return value when it is a JSON object, otherwise an empty one."""
    if isinstance(value, dict):
        return cast(JsonObject, value)
    return {}


def parse_object(raw: str) -> JsonObject:
    value: object = json.loads(raw)
    if not isinstance(value, dict):
        raise ValueError("expected a JSON object")
    return cast(JsonObject, value)


HELP = f"""\
cdp-session - share one approved browser DevTools (CDP) connection across agent shells

USAGE
  cdp-session start [--browser NAME | --upstream URL] [--duration DURATION] [--port PORT]
  cdp-session extend --duration DURATION
  cdp-session status
  cdp-session url
  cdp-session run [--] COMMAND [ARG ...]
  cdp-session stop
  cdp-session --help

WHY
  Chromium browsers with remote debugging enabled from chrome://inspect ask
  the person to approve every new DevTools connection. cdp-session opens one
  connection (one approval) in a background daemon and serves a local CDP
  endpoint that fresh shells can use, one client at a time.

COMMANDS
  start     Connect to the running browser and wait for the person to approve
            the remote-debugging prompt. --browser: brave (default), chrome,
            chromium or edge; the endpoint comes from the profile's
            DevToolsActivePort file. --upstream accepts http://HOST:PORT or a
            ws:// browser URL instead. Default lifetime 1h; --duration takes
            90s, 30m, 12h, 1d. An active session is left unchanged.
  extend    Give an active session at least DURATION remaining (never
            shortens). Starts a new session when none is active.
  status    Show state, endpoint, browser and remaining time.
  url       Print the local endpoint, e.g. http://127.0.0.1:{DEFAULT_PORT}.
  run       Run COMMAND with CDP_URL set to the local endpoint.
  stop      Close the connection and stop the daemon.

USING IT
  Playwright:  chromium.connectOverCDP(process.env.CDP_URL)
  Puppeteer:   puppeteer.connect({{ browserURL: process.env.CDP_URL }})
  Clients wait up to {CLIENT_WAIT}s for another client to disconnect. When a
  client disconnects, its debugger sessions are detached; pages it opened
  stay open, so close them yourself. Browser.close is blocked so agents
  cannot quit the person's browser.

SCOPE
  The endpoint listens on 127.0.0.1 only. Any local process running as your
  user can drive the browser (and its signed-in sites) while the session is
  active. Audit log: {STATE_ROOT / 'audit.log'}
  Daemon log: {LOG_FILE}

EXIT STATUS
  status: 0 active, 2 approval pending, 1 stopped. Do not restart pending approval.
  start: 0 active, 2 still waiting for approval, 1 failed.
  run: the command's exit status.
"""


def parse_duration(value: str) -> int:
    match = re.fullmatch(r"([0-9]+)([smhd]?)", value)
    if not match:
        raise argparse.ArgumentTypeError("Use a positive whole-number duration, such as 30m or 12h")
    seconds = int(match[1]) * {"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[match[2]]
    if seconds <= 0:
        raise argparse.ArgumentTypeError("Duration must be positive")
    return seconds


def format_duration(seconds: float) -> str:
    parts: list[str] = []
    for unit, size in (("d", 86400), ("h", 3600), ("m", 60), ("s", 1)):
        count, seconds = divmod(int(seconds), size)
        if count:
            parts.append(f"{count}{unit}")
    return " ".join(parts) or "0s"


def audit(message: str) -> None:
    STATE_ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(STATE_ROOT / "audit.log", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    with os.fdopen(fd, "a") as log:
        log.write(f"{time.strftime('%Y-%m-%dT%H:%M:%S%z')} cdp-session[{os.getpid()}] {message}\n")


def write_atomic(path: Path, text: str) -> None:
    RUNTIME.mkdir(mode=0o700, parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + f".{os.getpid()}.tmp")
    tmp.write_text(text)
    os.replace(tmp, path)


def read_state() -> State | None:
    """Return the daemon state, or None when no live daemon owns it."""
    try:
        loaded = parse_object(STATE_FILE.read_text())
        pid = loaded["pid"]
        if not isinstance(pid, int):
            return None
        os.kill(pid, 0)
    except (OSError, ValueError, KeyError):
        return None
    state = cast(State, loaded)
    try:
        state["deadline"] = float(DEADLINE_FILE.read_text())
    except (OSError, ValueError):
        state["deadline"] = None
    return state


def endpoint(state: State) -> str:
    return f"http://127.0.0.1:{state['port']}"


# --- minimal RFC 6455 WebSocket framing ------------------------------------

def mask_bytes(data: bytes, key: bytes) -> bytes:
    if not data:
        return data
    n = len(data)
    pad = (key * (n // 4 + 1))[:n]
    return (int.from_bytes(data, "big") ^ int.from_bytes(pad, "big")).to_bytes(n, "big")


def encode_frame(opcode: int, data: bytes, masked: bool) -> bytes:
    head = bytearray([0x80 | opcode])
    n = len(data)
    bit = 0x80 if masked else 0
    if n < 126:
        head.append(bit | n)
    elif n < 1 << 16:
        head.append(bit | 126)
        head += n.to_bytes(2, "big")
    else:
        head.append(bit | 127)
        head += n.to_bytes(8, "big")
    if masked:
        key = os.urandom(4)
        return bytes(head) + key + mask_bytes(data, key)
    return bytes(head) + data


class WebSocket:
    def __init__(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter, masked: bool) -> None:
        self.reader, self.writer, self.masked = reader, writer, masked
        self.closed = False

    async def send(self, text: str) -> None:
        if self.closed:
            return
        try:
            self.writer.write(encode_frame(0x1, text.encode(), self.masked))
            await self.writer.drain()
        except (ConnectionError, RuntimeError):
            self.closed = True

    async def recv(self) -> str | None:
        """Return the next text message, or None when the peer closed."""
        parts: list[bytes] = []
        try:
            while True:
                b1, b2 = await self.reader.readexactly(2)
                op, length = b1 & 0x0F, b2 & 0x7F
                if length == 126:
                    length = int.from_bytes(await self.reader.readexactly(2), "big")
                elif length == 127:
                    length = int.from_bytes(await self.reader.readexactly(8), "big")
                key = await self.reader.readexactly(4) if b2 & 0x80 else None
                payload = await self.reader.readexactly(length)
                if key:
                    payload = mask_bytes(payload, key)
                if op == 0x8:
                    self.close()
                    return None
                if op == 0x9:
                    self.writer.write(encode_frame(0xA, payload, self.masked))
                    continue
                if op == 0xA:
                    continue
                parts.append(payload)
                if b1 & 0x80:
                    return b"".join(parts).decode(errors="replace")
        except (asyncio.IncompleteReadError, ConnectionError):
            self.closed = True
            return None

    def close(self) -> None:
        if not self.closed:
            self.closed = True
            try:
                self.writer.write(encode_frame(0x8, b"\x03\xe8", self.masked))
                self.writer.close()
            except (ConnectionError, RuntimeError):
                pass


async def ws_connect(url: str) -> WebSocket:
    parsed = urllib.parse.urlsplit(url)
    reader, writer = await asyncio.open_connection(parsed.hostname, parsed.port or 80, limit=1 << 20)
    key = base64.b64encode(os.urandom(16)).decode()
    path = parsed.path + (f"?{parsed.query}" if parsed.query else "")
    writer.write((
        f"GET {path} HTTP/1.1\r\nHost: {parsed.hostname}:{parsed.port}\r\n"
        "Upgrade: websocket\r\nConnection: Upgrade\r\n"
        f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n"
    ).encode())
    await writer.drain()
    head = (await reader.readuntil(b"\r\n\r\n")).decode(errors="replace")
    if not head.startswith("HTTP/1.1 101"):
        writer.close()
        raise ConnectionError(f"Browser refused the DevTools connection: {head.splitlines()[0]}")
    return WebSocket(reader, writer, masked=True)


# --- upstream discovery ------------------------------------------------------

def upstream_url(browser: str, upstream: str | None) -> str:
    if upstream:
        if upstream.startswith(("ws://", "wss://")):
            return upstream
        with urllib.request.urlopen(upstream.rstrip("/") + "/json/version", timeout=10) as response:
            url = json_object(json.load(response))["webSocketDebuggerUrl"]
        if not isinstance(url, str):
            raise OSError("webSocketDebuggerUrl is not a string")
        return url
    for profile in PROFILES[browser]:
        try:
            port, path = (profile / "DevToolsActivePort").read_text().split("\n")[:2]
        except (OSError, ValueError):
            continue
        return f"ws://127.0.0.1:{port.strip()}{path.strip()}"
    raise SystemExit(
        f"cdp-session: no DevToolsActivePort for {browser}. Open {browser} and enable remote "
        "debugging at chrome://inspect/#remote-debugging (or pass --upstream).")


# --- daemon ------------------------------------------------------------------

ClientRequest = tuple[WebSocket, object]   # (client, original id)
Pending = ClientRequest | asyncio.Future[JsonObject]


class Proxy:
    def __init__(self, port: int, upstream: str, browser: str) -> None:
        self.port, self.upstream_target, self.browser = port, upstream, browser
        self.upstream: WebSocket | None = None
        self.version: JsonObject = {}
        self.next_id = 1
        self.pending: dict[int, Pending] = {}          # upstream id -> (client, original id) or Future
        self.client: WebSocket | None = None
        self.owned: set[str] = set()
        self.lock = asyncio.Lock()
        self.done = asyncio.Event()

    def write_state(self, status: str) -> None:
        write_atomic(STATE_FILE, json.dumps({
            "pid": os.getpid(), "port": self.port, "status": status, "browser": self.browser,
            "product": self.version.get("product"), "upstream": self.upstream_target,
        }))

    def allocate(self, owner: Pending) -> int:
        upstream_id = self.next_id
        self.next_id += 1
        self.pending[upstream_id] = owner
        return upstream_id

    def connected(self) -> WebSocket:
        """The browser connection; clients are only served once it is open."""
        if self.upstream is None:
            raise RuntimeError("the browser connection is not open")
        return self.upstream

    async def send_call(self, method: str, params: JsonObject | None) -> asyncio.Future[JsonObject]:
        future: asyncio.Future[JsonObject] = asyncio.get_running_loop().create_future()
        message = {"id": self.allocate(future), "method": method, "params": params or {}}
        await self.connected().send(json.dumps(message))
        return future

    async def call(self, method: str, params: JsonObject | None = None) -> JsonObject:
        """Send a browser command and return its reply."""
        return await asyncio.wait_for(await self.send_call(method, params), 15)

    async def notify(self, method: str, params: JsonObject | None = None) -> None:
        """Send a browser command without waiting for its reply."""
        await self.send_call(method, params)

    async def pump_upstream(self) -> None:
        upstream = self.connected()
        while True:
            raw = await upstream.recv()
            if raw is None:
                audit("Browser closed the DevTools connection")
                self.done.set()
                return
            message = parse_object(raw)
            if "id" in message:
                message_id = message["id"]
                owner = self.pending.pop(message_id, None) if isinstance(message_id, int) else None
                if isinstance(owner, asyncio.Future):
                    if not owner.done():
                        owner.set_result(message)
                elif owner and owner[0] is self.client:
                    message["id"] = owner[1]
                    session = json_object(message.get("result")).get("sessionId")
                    if isinstance(session, str) and session:
                        self.owned.add(session)
                    await owner[0].send(json.dumps(message))
                continue
            method, params = message.get("method"), json_object(message.get("params"))
            session = message.get("sessionId")
            if self.client is None or (session and session not in self.owned):
                continue
            target_session = params.get("sessionId")
            if method == "Target.attachedToTarget" and isinstance(target_session, str):
                self.owned.add(target_session)
            elif method == "Target.detachedFromTarget" and isinstance(target_session, str):
                self.owned.discard(target_session)
            await self.client.send(raw)

    async def serve_client(self, socket: WebSocket) -> None:
        upstream = self.connected()
        self.client, self.owned = socket, set()
        audit("Client connected")
        try:
            while True:
                raw = await socket.recv()
                if raw is None:
                    return
                message = parse_object(raw)
                if message.get("method") in BLOCKED_METHODS:
                    await socket.send(json.dumps({"id": message.get("id"), "error": {
                        "code": -32000, "message": f"{message['method']} is blocked by cdp-session"}}))
                    continue
                message["id"] = self.allocate((socket, message.get("id")))
                await upstream.send(json.dumps(message))
        finally:
            self.client = None
            owned, self.owned = self.owned, set()
            if not upstream.closed:
                for session in owned:
                    await self.notify("Target.detachFromTarget", {"sessionId": session})
                await self.notify("Target.setAutoAttach", {
                    "autoAttach": False, "waitForDebuggerOnStart": False, "flatten": True})
                await self.notify("Target.setDiscoverTargets", {"discover": False})
            audit(f"Client disconnected; detached {len(owned)} session(s)")

    async def http(self, writer: asyncio.StreamWriter, status: str, body: str) -> None:
        data = body.encode()
        writer.write(
            f"HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {len(data)}\r\n"
            "Connection: close\r\n\r\n".encode() + data)
        await writer.drain()
        writer.close()

    async def handle(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            head = (await reader.readuntil(b"\r\n\r\n")).decode(errors="replace")
        except (asyncio.IncompleteReadError, asyncio.LimitOverrunError, ConnectionError):
            writer.close()
            return
        lines = head.split("\r\n")
        request = lines[0].split(" ")
        path = request[1] if len(request) > 1 else "/"
        headers = {k.strip().lower(): v.strip() for k, _, v in (l.partition(":") for l in lines[1:] if l)}
        if self.upstream is None:
            await self.http(writer, "503 Service Unavailable", '{"error":"waiting for browser approval"}')
            return
        if headers.get("upgrade", "").lower() == "websocket":
            try:
                await asyncio.wait_for(self.lock.acquire(), CLIENT_WAIT)
            except asyncio.TimeoutError:
                await self.http(writer, "503 Service Unavailable", '{"error":"another client is connected"}')
                return
            try:
                accept = base64.b64encode(hashlib.sha1(
                    (headers.get("sec-websocket-key", "") + WS_GUID).encode()).digest()).decode()
                writer.write((
                    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                    f"Sec-WebSocket-Accept: {accept}\r\n\r\n").encode())
                await writer.drain()
                socket = WebSocket(reader, writer, masked=False)
                await self.serve_client(socket)
                socket.close()
            finally:
                self.lock.release()
            return
        route = path.split("?")[0].rstrip("/")
        if route == "/json/version":
            body = {
                "Browser": self.version.get("product", ""),
                "Protocol-Version": self.version.get("protocolVersion", "1.3"),
                "User-Agent": self.version.get("userAgent", ""),
                "V8-Version": self.version.get("jsVersion", ""),
                "webSocketDebuggerUrl": f"ws://127.0.0.1:{self.port}/devtools/browser/cdp-session",
            }
            await self.http(writer, "200 OK", json.dumps(body))
        elif route in ("/json", "/json/list"):
            infos = json_object((await self.call("Target.getTargets"))["result"])["targetInfos"]
            if not isinstance(infos, list):
                raise ValueError("Target.getTargets returned no target list")
            targets = [json_object(t) for t in cast(list[object], infos)]
            listing = [{"id": t["targetId"], "type": t["type"], "title": t["title"], "url": t["url"]}
                       for t in targets]
            await self.http(writer, "200 OK", json.dumps(listing))
        else:
            await self.http(writer, "404 Not Found", '{"error":"use /json/version"}')

    async def watch_deadline(self) -> None:
        while not self.done.is_set():
            try:
                deadline = float(DEADLINE_FILE.read_text())
            except (OSError, ValueError):
                deadline = 0.0
            if time.time() >= deadline:
                audit("Session expired")
                self.done.set()
                return
            await asyncio.sleep(1)

    async def run(self, duration: int) -> None:
        server = await asyncio.start_server(self.handle, "127.0.0.1", self.port, limit=1 << 20)
        self.write_state("pending")
        audit(f"Waiting for browser approval ({self.browser}, {self.upstream_target})")
        connect = asyncio.create_task(ws_connect(self.upstream_target))
        stop = asyncio.create_task(self.done.wait())
        await asyncio.wait({connect, stop}, timeout=APPROVAL_TIMEOUT, return_when=asyncio.FIRST_COMPLETED)
        if not connect.done() or connect.exception():
            reason = connect.exception() if connect.done() else "stopped or timed out"
            connect.cancel()
            audit(f"Browser approval failed: {reason}")
            print(f"cdp-session: browser approval failed: {reason}", file=sys.stderr)
            server.close()
            return
        stop.cancel()
        self.upstream = connect.result()
        pump = asyncio.create_task(self.pump_upstream())
        self.version = json_object((await self.call("Browser.getVersion"))["result"])
        write_atomic(DEADLINE_FILE, str(time.time() + duration))
        self.write_state("active")
        audit(f"Started {format_duration(duration)} session for {self.version.get('product')} on port {self.port}")
        watcher = asyncio.create_task(self.watch_deadline())
        await self.done.wait()
        for task in (pump, watcher):
            task.cancel()
        if self.client:
            self.client.close()
        self.upstream.close()
        server.close()


def daemon(config: DaemonConfig) -> None:
    proxy = Proxy(config["port"], config["upstream"], config["browser"])
    loop = asyncio.new_event_loop()
    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        loop.add_signal_handler(sig, proxy.done.set)
    try:
        loop.run_until_complete(proxy.run(config["duration"]))
    finally:
        for path in (STATE_FILE, DEADLINE_FILE):
            try:
                path.unlink()
            except OSError:
                pass
        audit("Closed session")


# --- CLI ---------------------------------------------------------------------

def print_status(state: State) -> int:
    if state["status"] == "pending":
        print(f"cdp-session: waiting for approval in {state['browser']} (pid {state['pid']}). "
              "Approve the remote-debugging prompt; do not restart.")
        return 2
    left = format_duration(max(0, (state["deadline"] or 0) - time.time()))
    print(f"cdp-session: active {endpoint(state)} -> {state.get('product') or state['browser']}, {left} remaining")
    return 0


def start(args: argparse.Namespace) -> int:
    state = read_state()
    if state:
        return print_status(state)
    try:
        upstream = upstream_url(args.browser, args.upstream)
    except OSError as error:
        print(f"cdp-session: cannot reach {args.upstream}: {error}", file=sys.stderr)
        return 1
    RUNTIME.mkdir(mode=0o700, parents=True, exist_ok=True)
    config = json.dumps({"port": args.port, "upstream": upstream, "browser": args.browser,
                         "duration": args.duration})
    with open(LOG_FILE, "a") as log:
        process = subprocess.Popen([sys.executable, str(Path(__file__).resolve()), "_daemon", config],
                                   stdin=subprocess.DEVNULL, stdout=log, stderr=log, start_new_session=True)
    announced = False
    end = time.time() + args.wait
    while time.time() < end:
        if process.poll() is not None:
            print(f"cdp-session: daemon exited ({process.returncode}); see {LOG_FILE}", file=sys.stderr)
            return 1
        state = read_state()
        if state and state["status"] == "active" and state["deadline"]:
            return print_status(state)
        if state and not announced:
            print(f"cdp-session: approve the remote-debugging prompt in {args.browser} ...", flush=True)
            announced = True
        time.sleep(0.25)
    state = read_state()
    return print_status(state) if state else 1


def start_parser(command: str) -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog=f"cdp-session {command}")
    parser.add_argument("-d", "--duration", type=parse_duration, default=DURATION,
                        required=command == "extend", help="lifetime such as 30m, 12h (default 1h)")
    parser.add_argument("--browser", choices=sorted(PROFILES), default="brave")
    parser.add_argument("--upstream", help="http://HOST:PORT or ws:// browser endpoint")
    parser.add_argument("--port", type=int, default=DEFAULT_PORT, help=f"local port (default {DEFAULT_PORT})")
    parser.add_argument("--wait", type=float, default=APPROVAL_TIMEOUT,
                        help="seconds to wait for approval before returning 2")
    return parser


def main(argv: list[str]) -> int:
    if not argv or argv[0] in ("-h", "--help", "help"):
        print(HELP, end="")
        return 0
    command, rest = argv[0], argv[1:]
    if command == "_daemon":
        daemon(cast(DaemonConfig, json.loads(rest[0])))
        return 0
    if command in ("start", "extend"):
        args = start_parser(command).parse_args(rest)
        state = read_state()
        if command == "extend" and state and state["status"] == "active":
            deadline = max(state["deadline"] or 0, time.time() + args.duration)
            write_atomic(DEADLINE_FILE, str(deadline))
            audit(f"Extended session: {format_duration(deadline - time.time())} remaining")
            extended = read_state()
            return print_status(extended) if extended else 1
        return start(args)
    if command == "status":
        state = read_state()
        if not state:
            print("cdp-session: stopped")
            return 1
        return print_status(state)
    if command == "url":
        state = read_state()
        if not state or state["status"] != "active":
            print("cdp-session: no active session; run cdp-session start", file=sys.stderr)
            return 1
        print(endpoint(state))
        return 0
    if command == "stop":
        state = read_state()
        if not state:
            print("cdp-session: already stopped")
            return 0
        os.kill(state["pid"], signal.SIGTERM)
        for _ in range(50):
            if not read_state():
                break
            time.sleep(0.1)
        print("cdp-session: stopped")
        return 0
    if command in ("run", "exec"):
        if rest[:1] == ["--"]:
            rest = rest[1:]
        if not rest:
            print("cdp-session: run needs a COMMAND", file=sys.stderr)
            return 1
        state = read_state()
        if not state or state["status"] != "active":
            print("cdp-session: no active session; run cdp-session start", file=sys.stderr)
            return 1
        os.environ["CDP_URL"] = endpoint(state)
        try:
            os.execvp(rest[0], rest)
        except OSError as error:
            print(f"cdp-session: {rest[0]}: {error}", file=sys.stderr)
            return 127
    print(f"cdp-session: unknown command {command!r}; see cdp-session --help", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
