## Host telemetry (host-telemetry)

- When diagnosing slowness, crashes, thermal or memory pressure, or power use on this host, check `host-telemetry status` first. If the service is active, use `host-telemetry show -n 30`, `host-telemetry summary --since 24h` (add `--json` for parsing) or `host-telemetry export --since … --metrics …` instead of ad-hoc sampling loops.
- The service is opt-in per machine (`host-telemetry enable`/`disable`). Do not enable it, change its retention or delete its data under `~/.local/state/host-telemetry` unless the user asks.
