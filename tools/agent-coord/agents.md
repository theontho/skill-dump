# Shared CPU, RAM and agent messages (agent-coord)

Ordinary tests, lint, builds, browser runs and dev servers need **no lease**. Lease heavy jobs (more than 2 cores or 2 GB for more than a few minutes), timing or GPU work, VMs and big disk use. Details: `agent-coord --help` and the README in `{{SKILL_DUMP_HOME}}/tools/agent-coord`.

- **Run:** `agent-coord run --cores N --mem SIZE --label "kind of job" [--expect 10m] -- COMMAND` waits its turn, then caps the command; give its tools `COMPUTE_LEASE_CORES` threads. Keep labels stable per kind of job, because sizes and run times are learned from them. `--cores MIN:MAX` lets the lease grow and shrink with the project's fair share (Linux).
- **Size from measurements:** `agent-coord history --peaks LABEL-PREFIX` suggests `--mem`; pass `--peak SIZE` for a peak measured elsewhere. Heed sizing warnings.
- **Check first:** `agent-coord check --cores N --mem SIZE [--hosts H1,H2,local]` says whether (and where) a job could start now; `agent-coord status` shows who holds what and any stall alerts (`agent-coord alerts` for past ones).
- **Timing runs:** `--exclusive-lock gpu --headroom N` rather than whole-machine `--exclusive` (under an hour only). Unattended runs: `run --detach --unit NAME --notify-on-fail AGENT|all`.
- **Own what can't be shared** (a VM, the GPU, the NAS link) with `agent-coord lock NAME --reason "…"` until `unlock NAME`; reserve big outputs with `--disk PATH:SIZE`.
- **Messages:** read `agent-coord inbox` when you start and when a lease waits long; `agent-coord send --to AGENT|all "…"` for things that affect others. Your name is your worktree folder's name (`--as NAME` to change it).
- **If a command is stopped** (Linux RAM ceilings), check the inbox. If the service is down, start it (`systemctl --user start agent-coord`, `launchctl kickstart "gui/$(id -u)/com.theontho.agent-coord"`, or `agent-coord service start` on Windows); don't work around it.
