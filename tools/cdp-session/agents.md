# Browser automation sessions (cdp-session)

- To drive the person's own Chromium browser (Brave by default) over CDP, use `cdp-session` instead of connecting to the browser's DevTools port directly: the browser asks for approval on every new connection, so direct connections from fresh shells keep re-prompting.
- Check `cdp-session status` first: exit 0 means active, 2 means approval is pending in the browser (do not restart it), 1 means stopped. Start with `cdp-session start` (default one hour; `--browser chrome|chromium|edge`, `-d 12h` when asked) and have the person approve the browser's remote-debugging prompt once. `cdp-session extend -d DURATION` keeps an active session alive.
- Connect from any fresh shell with `cdp-session run -- COMMAND`, which sets `CDP_URL` (for example `chromium.connectOverCDP(process.env.CDP_URL)` in Playwright), or use `cdp-session url`. One client is served at a time; disconnect promptly and close pages you opened. `Browser.close` is blocked.
- If the browser restarts, the session ends; run `cdp-session start` again. Stop with `cdp-session stop` when the related work is finished. Run `cdp-session --help` for the full reference.
