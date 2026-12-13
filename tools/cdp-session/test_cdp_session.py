import asyncio
import base64
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest

import cdp_session as cs
from cdp_session import JsonObject, json_object

SCRIPT = Path(__file__).with_name("cdp_session.py")


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port: int = s.getsockname()[1]
        return port


def dig(message: JsonObject, *keys: str) -> object:
    """Follow keys through nested JSON objects."""
    value: object = message
    for key in keys:
        value = json_object(value)[key]
    return value


class FakeBrowser:
    """A browser-level CDP endpoint that records what it receives."""

    server: asyncio.Server

    def __init__(self) -> None:
        self.port = free_port()
        self.received: list[JsonObject] = []
        self.loop = asyncio.new_event_loop()
        ready = threading.Event()
        threading.Thread(target=self._run, args=(ready,), daemon=True).start()
        ready.wait(5)

    def _run(self, ready: threading.Event) -> None:
        asyncio.set_event_loop(self.loop)
        self.server = self.loop.run_until_complete(
            asyncio.start_server(self._handle, "127.0.0.1", self.port))
        ready.set()
        self.loop.run_forever()

    async def _handle(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        head = (await reader.readuntil(b"\r\n\r\n")).decode()
        key = next(l.split(":", 1)[1].strip() for l in head.split("\r\n") if l.lower().startswith("sec-websocket-key"))
        accept = base64.b64encode(hashlib.sha1((key + cs.WS_GUID).encode()).digest()).decode()
        writer.write(f"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
                     f"Sec-WebSocket-Accept: {accept}\r\n\r\n".encode())
        ws = cs.WebSocket(reader, writer, masked=False)
        while (raw := await ws.recv()) is not None:
            message = cs.parse_object(raw)
            self.received.append(message)
            method = message["method"]
            reply: JsonObject = {"id": message["id"], "result": {}}
            if method == "Browser.getVersion":
                reply["result"] = {"product": "FakeBrowser/1.0", "protocolVersion": "1.3"}
            elif method == "Target.attachToTarget":
                reply["result"] = {"sessionId": "S1"}
            await ws.send(json.dumps(reply))
            if method == "Target.attachToTarget":
                await ws.send(json.dumps({"method": "Page.other", "params": {}, "sessionId": "NOT-MINE"}))
                await ws.send(json.dumps({"method": "Page.mine", "params": {}, "sessionId": "S1"}))

    def methods(self) -> list[object]:
        return [m["method"] for m in self.received]

    def close(self) -> None:
        self.loop.call_soon_threadsafe(self.server.close)
        self.loop.call_soon_threadsafe(self.loop.stop)


async def exchange(port: int, messages: list[JsonObject], expect: int) -> list[JsonObject]:
    ws = await cs.ws_connect(f"ws://127.0.0.1:{port}/devtools/browser/cdp-session")
    for message in messages:
        await ws.send(json.dumps(message))
    received: list[JsonObject] = []
    for _ in range(expect):
        raw = await asyncio.wait_for(ws.recv(), 5)
        assert raw is not None, "the proxy closed the connection"
        received.append(cs.parse_object(raw))
    ws.close()
    return received


class CdpSessionTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.env = dict(os.environ, AGENT_SESSION_STATE_HOME=self.tmp.name)
        self.browser = FakeBrowser()
        self.port = free_port()

    def tearDown(self) -> None:
        self.cli("stop")
        self.browser.close()
        self.tmp.cleanup()

    def cli(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run([sys.executable, str(SCRIPT), *args], env=self.env,
                              capture_output=True, text=True, timeout=20)

    def start(self, *extra: str) -> None:
        result = self.cli("start", "--upstream", f"ws://127.0.0.1:{self.browser.port}/devtools/browser/x",
                          "--port", str(self.port), "--wait", "10", *extra)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_fresh_clients_share_one_upstream_with_original_ids(self) -> None:
        self.start()
        self.assertEqual(self.cli("status").returncode, 0)
        first = asyncio.run(exchange(self.port, [{"id": 1, "method": "Browser.getVersion"}], 1))
        self.assertEqual(first[0]["id"], 1)
        self.assertEqual(dig(first[0], "result", "product"), "FakeBrowser/1.0")
        time.sleep(0.3)
        second = asyncio.run(exchange(self.port, [{"id": 1, "method": "Target.getTargets"}], 1))
        self.assertEqual(second[0]["id"], 1)
        # Both clients reused the daemon's single connection; the first client was cleaned up.
        self.assertIn({"autoAttach": False, "waitForDebuggerOnStart": False, "flatten": True},
                      [m.get("params") for m in self.browser.received if m["method"] == "Target.setAutoAttach"])
        run = self.cli("run", "--", sys.executable, "-c", "import os; print(os.environ['CDP_URL'])")
        self.assertEqual(run.stdout.strip(), f"http://127.0.0.1:{self.port}")

    def test_browser_close_is_blocked(self) -> None:
        self.start()
        reply = asyncio.run(exchange(self.port, [{"id": 7, "method": "Browser.close"}], 1))
        self.assertEqual(reply[0]["id"], 7)
        error_message = dig(reply[0], "error", "message")
        assert isinstance(error_message, str)
        self.assertIn("blocked", error_message)
        self.assertNotIn("Browser.close", self.browser.methods())

    def test_events_route_only_for_owned_sessions(self) -> None:
        self.start()
        received = asyncio.run(exchange(self.port, [{"id": 3, "method": "Target.attachToTarget",
                                                     "params": {"targetId": "T", "flatten": True}}], 2))
        self.assertEqual(dig(received[0], "result", "sessionId"), "S1")
        self.assertEqual(received[1]["method"], "Page.mine")
        time.sleep(0.3)
        self.assertIn({"sessionId": "S1"}, [m.get("params") for m in self.browser.received
                                            if m["method"] == "Target.detachFromTarget"])

    def test_expiry_and_extend(self) -> None:
        self.start("-d", "2s")
        self.assertEqual(self.cli("extend", "-d", "4s").returncode, 0)
        time.sleep(2.5)
        self.assertEqual(self.cli("status").returncode, 0)
        time.sleep(2.5)
        self.assertEqual(self.cli("status").returncode, 1)


if __name__ == "__main__":
    unittest.main()
