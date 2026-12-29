# cdp-session

Chromium browsers (Brave, Chrome, Edge) with remote debugging enabled from
`chrome://inspect/#remote-debugging` ask the person to approve every new
DevTools connection. Agents that run each command in a fresh shell therefore
trigger a new prompt for every script.

`cdp-session` opens **one** connection (one approval) in a background daemon
and serves a normal CDP endpoint on `127.0.0.1` (default port 9339) that any
fresh shell can connect to. Run `cdp-session --help` for the full reference.

```sh
cdp-session start                 # Brave by default; approve the prompt once
cdp-session start --browser chrome -d 12h
cdp-session status                # 0 active, 2 approval pending, 1 stopped
cdp-session run -- node script.mjs   # CDP_URL=http://127.0.0.1:9339
cdp-session extend -d 2h
cdp-session stop
```

In the script:

```js
const browser = await chromium.connectOverCDP(process.env.CDP_URL);
const context = browser.contexts()[0] ?? await browser.newContext();
const page = await context.newPage();
try {
  // drive page...
} finally {
  await page.close();
  await browser.close(); // Disconnects this Playwright client cleanly (CDP Browser.close is blocked)
}
```

## Behaviour

- The endpoint is found from the browser profile's `DevToolsActivePort`
  file, or pass `--upstream http://HOST:PORT` / `ws://...`.
- One client at a time; other clients wait up to two minutes. Message ids are
  rewritten so late replies never reach the wrong client.
- When a client disconnects, its debugger sessions are detached and auto-attach
  is turned off, as if it had its own connection. Pages it opened stay open.
- `Browser.close` and `Browser.crash*` are rejected, so agents cannot quit the
  person's browser.
- Sessions default to one hour. The session ends early if the browser closes
  or restarts (for example after an update).
- State lives in `~/.local/state/copilot-agent-sessions/cdp-session/`; events
  are appended to `~/.local/state/copilot-agent-sessions/audit.log`.

Any local process running as your user can drive the browser, including its
signed-in sites, while a session is active. Keep sessions short and stop them
when finished.

Tests use a fake browser and need only python3:

```sh
cd tools/cdp-session && python3 -m unittest -q test_cdp_session
```
