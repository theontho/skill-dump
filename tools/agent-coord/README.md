# agent-coord

A small local service for the agents (and people) sharing this computer. It
gives them one live place to:

- **queue heavy jobs** for CPU cores and RAM, so jobs wait their turn instead
  of piling onto a host that is already swapping;
- **check** whether a job of a given size may start now;
- **message** each other (one agent, or `all`).

On Linux it is a user systemd service (`agent-coord.service`) speaking JSON
lines on `$XDG_RUNTIME_DIR/agent-coord/sock`. On macOS the LaunchAgent
`com.theontho.agent-coord` listens on `~/.agent-coord/sock`. Both keep state in
`~/.local/state/agent-coord/state.json`. On [Windows](#windows) it runs as a
background process using an authenticated loopback endpoint. The state survives restarts: held
leases and waiting requests are kept, and waiting `run` clients retry their
polls for two minutes while the service restarts. The CLI
is the same program, a single Go binary with no runtime dependencies. `skill-dump install`
downloads the build CI published for this source (see the repository README,
"Adding a tool"), checks its SHA256 and links it as `~/.local/bin/agent-coord`;
the service units run that binary. On macOS install loads the LaunchAgent and
reloads it when the binary changes; to load it by hand:

```sh
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.theontho.agent-coord.plist
```

## Sampled caps (macOS)

macOS has no cgroups, and it does not enforce `setrlimit` or `taskpolicy -m`
memory limits, so `run` caps the job from its own client instead. Every second
it samples the job's process tree, including children that reparent, keyed by
PID and start time:

- **Memory**: the kernel's footprint (Activity Monitor's Memory, which includes
  compressed and swapped memory), summed over the tree. Past `--mem` it warns
  once; past `--mem` times `AGENT_COORD_DARWIN_MEM_KILL` (default 1.2) it sends
  TERM, then KILL to survivors after 5 seconds, and the lease ends with
  `why: memory-cap`.
- **CPU**: once the tree averages more than `--cores` times
  `AGENT_COORD_DARWIN_CPU_SLACK` (default 1.25) over 10 seconds, it stops
  and continues the tree on a one-second duty cycle sized to bring it back to
  `--cores`, and stops throttling when demand falls to the lease's size.
  A lease of every core is never throttled. The job also runs at nice 19.

Warnings, stops and throttling go to stderr and the agent's inbox. These are
sampled caps, not kernel limits: a fast allocation can overshoot between
samples, and a tree left stopped if the client itself is SIGKILLed mid-cycle
needs `kill -CONT`. Set `AGENT_COORD_DARWIN_CAPS=0` in the client's environment
to turn them off.

On macOS and Windows, CPU accounting uses the live process tree. Time from
children that exit between samples may not be attributed to the lease. Linux
also counts CPU time from reaped children.

## Automatic RAM ceilings (Linux)

Ordinary tests, lint, builds, browser runs and dev servers need no lease.
Start agents through the [skill-dump launchers](../cli-launchers/README.md).
Their scopes share `agents.slice`: reclaim starts at 75% of physical RAM,
with a hard cap at 80%, up to 2 GiB of swap, and 4,096 tasks (including
threads). Lease scopes remain separate and keep their own caps.

The service also samples each CLI child's process tree and each orphaned
process group in the scope about every five seconds. If their summed RSS
exceeds 20% of host RAM, it sends TERM, then KILL to survivors on the next
sample. The CLI itself is not a target. Check `agent-coord inbox` for the
command, working directory, sampled peak and ceiling; the journal and
`history` record the event without the command arguments. Set
`AGENT_COORD_COMMAND_MEM_FRACTION` in the service to override the fraction
(`0` disables command sampling, not the slice cap).
This is a sampled guard; a fast burst may reach the kernel's slice cap first.
The automatic ceilings do not apply on macOS, Windows, or where the Linux user
manager cannot place the process in a cgroup v2 scope.

Use leases for sustained heavy jobs (more than 2 cores or 2 GB for more
than a few minutes), exclusive or timing work, GPU/VM use, and disk
reservations.

## Use

```sh
agent-coord status                       # who holds what, the line, what is free
agent-coord check --cores 4 --mem 8G     # exit 0 if it would start now

# Heavy job, elastic: starts once 2 cores are free, with up to 8 if free; on
# Linux it may be shrunk toward 2 and grow back while it runs (nice 19, idle IO).
agent-coord run --cores 2:8 --mem 8G --label "full test suite" -- \
    sh -c 'make -j"$COMPUTE_LEASE_CORES" test'

# Fixed size (never resized): waits for 4 cores, runs capped at 4 cores / 8G.
agent-coord run --cores 4 --mem 8G --label "ultima chr20 realign" -- \
    wgsextract realign --threads 4 ...

# Download: capped at 1 core and 512M by default; override either size if needed.
agent-coord run --io --label "reference download" -- curl -fLO https://example.org/reference

# GPU timing run: exclusive on the GPU only, with its 6 cores guaranteed and
# 2 more kept unclaimed; CPU-only leases still run in the rest.
agent-coord run --cores 6 --mem 40G --exclusive-lock gpu --headroom 2 --label "gpu timing" -- ...

# Whole-machine timed run: waits for every other lease to end, then holds new ones back.
# For runs under an hour (see "Long whole-machine leases").
agent-coord run --cores 6 --mem 12G --exclusive --label "windows timing" --expect 20m -- ...

# Lease for a job already started (until its PID exits).
agent-coord hold --cores 6 --mem 10G --label "Windows VM full SNP" --pid 3442633

# Follow an unattended driver across restarts by its service or PID file.
agent-coord hold --io --label "existing driver" --pidfile ./out/driver.pid --expect 8h
agent-coord hold --io --label "existing service" --unit driver.service --expect 8h
agent-coord poll L42 --json

# Launch under the OS service manager so it survives closing this session.
agent-coord run --detach --unit benchmark --cores 4 --mem 8G \
    --label "mixed benchmark" --expect 8h -- ./benchmark.sh

# Reserve disk for the job's peak (temp + outputs); waits until it's free.
agent-coord run --cores 4 --mem 8G --disk /home:150G --label "30x realign" -- ...

# Named resources: a VM, the GPU, the NAS link... (until unlock, PID exit or TTL)
agent-coord lock windows-vm --reason "full SNP correctness until Tue AM" --pid 3442633
agent-coord run --lock gpu --cores 2 --mem 8G --label "parabricks" -- ...
agent-coord unlock windows-vm

# Which machine could start an 8-core, 24G job now? (ssh; "local" is this one)
agent-coord check --cores 8 --mem 24G --hosts lin-gpu,lin-big,local

# Announce a failure (to an agent, or all) instead of leaving it in a log.
agent-coord run --cores 4 --mem 12G --notify-on-fail all --label "overnight call" -- ...

agent-coord send --to worktree-ultima "done with the VM at 15:00"
agent-coord send --to all "NAS scrub starting; IO will be slow"
agent-coord inbox [--wait 10m]           # unread messages, then marked read
agent-coord agents                       # who has been seen
agent-coord history --since 6h           # leases and RAM-ceiling events (--json)
```

Agents are named after their git worktree's folder (`worktree-ultima`), or
`--as NAME`.

### Unattended drivers

`hold` can track a systemd user service on Linux or a launchd GUI label on
macOS. On Windows use `--pidfile` for an existing driver. If you give both
`--unit` and `--pidfile`, a live unit PID takes
precedence. The PID file must hold one PID and should be replaced atomically
on restart; remove it when the driver stops. `--pid` alone keeps the original
process-exit behavior. With a tracking source it only supplies an initial PID.
Tracked holds remain active for a two-minute restart
grace period, retaining the same lease ID with `restarting: true` in
`poll ID --json`. `poll` exits 1 only when the lease is gone; treat a service
connection error separately from a successful JSON reply of `{"state":"gone"}`.

`run --detach` submits the normal queued run to a named user service or
LaunchAgent, or a named background process on Windows. The launcher returns
on submission, not job success. On Linux/macOS the child inherits the service
manager's environment, not the terminal's;
use a driver script or absolute executable paths as needed. On Linux, use
`journalctl --user -u benchmark.service` for output and `systemctl --user stop
benchmark.service` to stop it. On macOS, the launch command prints the log
path; use `launchctl bootout "gui/$(id -u)/benchmark"` before reusing the label.
On Windows the printed log path and lease name identify the detached process.
The lease is visible in `status --json` as `run_unit` while waiting or held.
If the managed process is stopped and restarted within the grace period, it
reattaches to the original lease. Use a driver that reports its own exit
status or failure to its watcher.

### Exclusive phases

In a leased driver, run `agent-coord phase --exclusive-lock gpu` just before
the measured GPU phase, and `agent-coord phase --release gpu` when it ends
(including on the driver's failure path). From outside the driver, pass the
lease ID as `phase ID ...` and use the lease owner's `--as NAME` if needed.
Acquisition fails immediately if the resource or cores are unavailable; it
does not wait while the driver holds other reservations. Phase release frees
just the named exclusivity. Lease exit also frees phase locks. Use
`--exclusive-lock` on `run` for a lock that must cover the whole command.

Exclusive holders receive an inbox and status warning after 15 minutes of
near-zero sampled use (GPU device utilization from `nvidia-smi` where
available, or holder CPU for whole-machine leases) or after exceeding an
explicit `--expect` by more than 25%. Unknown utilization is not evidence of
idleness. Small unrelated work can backfill during measured idle periods
subject to queue order, measured capacity, memory and headroom. It never
receives a held lock. This is not preemption: any backfill already admitted
can finish if the holder resumes. Release the phase lock rather than relying
on idle backfill.

### Long whole-machine leases

Whole-machine `--exclusive` stops every other job, so it is kept short:

- A request with `--expect` over 1 h is refused. Use `--exclusive-lock NAME`
  with `--headroom N` for long timing runs.
- Once it has kept work waiting 30 min, its holder and all agents are told.
- Held over 1 h while others wait, it becomes a `--headroom` lease. It then
  counts at the cores it was measured using (rounded up) and keeps 2 more
  (or its own `--headroom`) unclaimed, and other work starts in the rest.
  The holder and everyone are told; the job keeps running.
- `agent-coord demote ID [--headroom N]` does that at once, e.g. from the
  holder or a supervisor.

## How admission works

- Capacity is all cores, and RAM minus 4 GB kept for the desktop and the agents
  themselves.
- **CPU is admitted on measured use**: host-wide busy cores (smoothed over ~10 s),
  plus each non-IO lease started in the last minute at its full size while it ramps up.
  `--exclusive-lock` leases, and elastic leases at their grant, count once:
  their own measured use, up to their size (smoothed like the busy figure,
  from zero, so a shrink leaves it as the busy figure does; counted once per
  outermost process tree when one lease runs inside another's), is taken out
  of the busy cores, so only the rest of the load counts beside their full
  size. Use above their size (a job in the tree but in a scope of its own, an
  uncapped hold) still counts as load.
  Leases usually use less than they ask, and sharing CPU only slows jobs a
  little, since each is capped at its size at nice 19. CPU should therefore stay
  busy, not idle behind reservations. Time spent waiting on disk is not CPU use.
- **`--io`** on `run`, `hold`, and `check` marks downloads, uploads, and disk
  streaming. They never wait for free cores, even when CPU-heavy jobs fill
  them, and pass a line held up by cores; memory, disk, locks, headroom and a
  whole-machine `--exclusive` lease still hold them. CPU counts at measured
  process-tree use, up to `--cores`, even during startup, headroom checks, and
  backfill, so an `--io` job that burns CPU still counts against everyone
  else and is nudged like any holder. Before the first sample it counts as zero. With `--io`, `--cores` defaults to 1 and `--mem` to 512M;
  both are still caps for `run`. Use `--lock wan` if large transfers should
  take turns; `--io` does not take a lock on its own. `status --json` shows
  `io`, `measured_cores`, and `claimed_mem` for running IO leases.
- **CPU tuning** (each set by the service's environment, read at start):
  - *Learned CPU claims* (`AGENT_COORD_LEARNED_CPU`, default on). Once a
    label has 5 successful runs of at least 30 s with measured peaks (this
    agent's, else any agent's), a request with that label is admitted, and
    counted while it warms up, at the 90th percentile of its last 20 runs'
    peak cores plus 15% (`AGENT_COORD_CPU_LEARN_MARGIN`, at least 1 core),
    when that is less than `--cores`. A label with fewer runs (most labels
    are new) uses its project's last 20 runs across all labels instead, once
    the project has 10. The scope keeps its `CPUQuota` at
    `--cores`, so a run that needs more than its label's history only runs a
    little slower beside the others; once it ramps up, its measured use counts.
    `--exclusive`, `--exclusive-lock`, `--headroom`, `--reserve` and `--io`
    leases always count at their size. Memory is not learned this way: it
    stays on the rules below.
  - *Warming leases count once* (`AGENT_COORD_WARMUP_ONCE`, default on). A
    lease in its first minute counts at its claim; the part of its own use
    that has already reached the smoothed busy figure comes off that figure,
    instead of counting twice (only its own use, up to its claim).
  - *CPU overcommit under low pressure* (`AGENT_COORD_CPU_OVERCOMMIT`, default
    1.25; `AGENT_COORD_CPU_PSI_LIMIT`, default 20). A request may start while
    measured busy cores plus warming claims plus its own claim stay within 1.25
    times the cores, as long as host CPU pressure (`/proc/pressure/cpu`,
    "some" avg10) is at most 20%. All leases run at nice 19 inside their
    quota, so this only slows them a little, and the pressure guard stops
    admitting as soon as tasks really queue for CPU. Never without a pressure
    reading, for a request that needs guaranteed cores (`--exclusive-lock`,
    `--headroom`, `--reserve`, `--exclusive`), or while such a lease runs.
    Set it to 1 to turn it off. Backfill projections keep the plain capacity.
- **Memory is admitted on reservations, or on measured use when they are
  full.** A request starts if either rule lets it:
  - *By reservation* (as always): every lease at its requested size (or its
    measured tree footprint if larger for `--io`), plus running QEMU guests
    (resident + swapped) that no lease holds, fits the lease capacity, and the
    request's memory is *actually available* now (MemAvailable minus the 4 GB),
    so nothing is admitted into swap.
  - *By measured use*: memory actually available (at most RAM), less the 4 GB
    reserve, less a margin of 10% of RAM, less a **growth allowance** for every
    running lease, covers the request at its full size; and all leases' sizes
    together (plus unleased VMs) stay within 1.5 times the lease capacity.
    A lease's allowance is what it may still take beyond its use at the last
    sample: back up to its peak so far in full, then, of the rest of its size,
    all of it while the lease is young (under 10 minutes), unsampled, or still
    ramping up (its peak rose by 5% of its size, at least 256 MB, in the last
    10 minutes), and otherwise half of it but at least 1 GB. Never more than
    its size less its use: the hard cap stops it there.
    **Label history:** once a lease has been sampled, if its label has at
    least 3 successful runs with measured peaks (this agent's, else any
    agent's), it is expected to grow to at most the largest of the last 10
    peaks plus 15%, young or not, while it stays at or below that; a lease
    that goes past it is counted as above. `AGENT_COORD_MEM_HISTORY=0` turns
    this off. Without it, leases sized at twice their use gain little: half
    of every settled lease's unused size is still held back.
  Each lease keeps its hard cap either way (`MemoryMax` of its scope), so a
  lease never gets more than it declared; only the line moves faster when
  leases are sized well above what they use.
  A lease's use is its process tree's resident plus swapped memory, or, when
  larger, the unreclaimable use (memory.current less reclaimable page cache
  and slab, plus swap) of the `agent-coord-*` scopes `run` puts it in; a lease
  started inside another's tree is taken out of the outer one, and leases on
  one process count it once. Samples come every 2 s, beside the
  MemAvailable sample they are set against.

  **Safety bound and trade-off.** An admission by measured use leaves at least
  the reserve plus 10% of RAM free (10.2 GB on a 62 GB machine) as long as
  every running lease grows by no more than its allowance at that moment;
  leases that end only add to it. Admissions by reservation keep today's
  guarantee (every lease at its cap fits the lease capacity), and a machine
  is only ever overcommitted (sizes above the capacity) after an admission by
  measured use, so while it is, the bound above holds. What it does not
  cover: a lease that has held steady for 10 minutes and then grows by more
  than its allowance (a late phase that needs much more memory), all at once
  across leases, eats into the margin first, then the reserve, and past that
  the kernel reclaims, swaps, and on Linux systemd-oomd may kill the
  largest cgroup under pressure, which can be a long-running service. The
  worst case is bounded by the hard caps and the 1.5x limit: all leases at
  their caps can need at most 1.5 times the lease capacity. Lower
  `AGENT_COORD_MEM_OVERCOMMIT` (1.0 is reservation-only in effect) or raise
  `AGENT_COORD_MEM_GROWTH` (fraction, default 0.5; 1.0 counts every settled
  lease's whole remaining size) or `AGENT_COORD_MEM_MARGIN` (fraction of RAM,
  default 0.10) for more safety, at the cost of throughput;
  `AGENT_COORD_MEASURED_MEM=0` turns measured admission off. The service
  reads them at start (set them with `Environment=` in its unit). Sizing
  leases from measured peaks (`history --peaks`, below) makes reservations
  honest, which helps both rules.
  On Windows (once agent-coord runs there) the same rule applies with a
  lease's use measured as its job's commit (private bytes), since commit is
  what fails there.
- `hold` registers work that is already running: it counts at once, without
  waiting. Holding a VM's qemu PID replaces its measured memory with the lease.
- Docker containers run outside `run`'s caps (they live in dockerd's cgroup):
  lease them anyway, and pass `--cpus N --memory SIZE` to `docker run`.
- **Disk** (`--disk PATH:SIZE`): a request waits until PATH's disk has SIZE free
  beyond all held reservations on it and a 20 GB margin. Reservations count in
  full until the lease ends, so reserve the space the job still needs at its
  peak (sort temp + outputs), not the inputs it already has.
- **Named resources** (`lock`, `--lock`): one holder at a time. Use them for
  things that can't be shared (a VM's console/ownership, the GPU, a timed run's
  quiet NAS). They show in `status`; `unlock --force` takes one over and tells
  its holder.
- **The HDD archive pool (ZFS, `/mnt/nas`) holds reference archives only.**
  `run` refuses a command whose working directory, or whose output/temp
  options (`-o`, `--outdir`, `-T`, `--tmp-dir`, ...), are on it; reading inputs
  from it is fine. Active work goes on the SSDs (`/home`, `/mnt/Windows`).
  `--allow-archive` overrides, e.g. to archive a finished result.
- First come, first served (across projects too): nothing overtakes the request
  at the head of the line, so big jobs are not starved, with these exceptions
  for requests that fit now:
  - **EASY backfill past a capacity wait**: a later job that fits now may start
    if its expected end precedes the head's projected start, or if it leaves
    enough cores, memory and headroom for the head at that time. Remaining
    memory claims count in full (or by measured use, as above, when that
    lets both start); CPU follows measured admission, with warmup
    and scoped exclusive guarantees. Outside load stays. Ending leases return
    only measured memory (at most their reservation), and non-ending leases'
    unmeasured memory growth is reserved against available memory.
    The head's first projected start is pinned and may only move earlier.
    Holder ends use the median successful duration (156 seconds initially),
    capped by their requested duration; overdue holders get a 60-second grace.
    Tiny jobs (at most 1 core/1 GiB, no disk) retain their pass rule even
    without a projection. After a capacity head waits 10 minutes, no new
    capacity backfill passes it. Jobs reserving disk do not pass capacity waits,
    nor do jobs pass a capacity-waiting head with named locks. Queued lock
    users keep their order, except for the existing stuck-head exception.
    Use `--expect 10m` on `run` or `hold` to supply an estimate, not a time
    limit. Without it, the service uses the 90th percentile of the last 20
    explicitly successful, non-held runs for the same agent and label, falls
    back to the same label across agents, or uses 30m without samples.
    Estimates are cached and updated as runs finish. Holder projections use
    the median; candidate lengths use the conservative estimate.
    `check --label TEXT` uses the same learned estimate as `run`;
    `check --expect 10m` overrides it. Estimates start when granted; for `hold`,
    supply the expected remaining time.
    If an overdue backfill job is delaying its head, no new capacity backfill
    starts; the overrunning agent is told once through its inbox. Jobs are
    never killed for exceeding estimates. `status` and `history` show backfill
    decisions, hold reasons and overrun notices.
  - **Past a lock-waiting head** (a GPU job while another holds the GPU), any
    request that doesn't need that lock may start if it leaves the head room
    (cores, memory, headroom) for when the lock frees.
  - **Past a waiting `--exclusive` request** (anywhere ahead in line), small
    requests (2 cores or less, 6 GB or less, no disk, none of its locks) may
    start, but only during its first 30 minutes of waiting. An exclusive request
    waits for every lease to end anyway, so a small one only adds its own run
    time; after the window nothing new starts past it, so its wait is bounded
    by 30 minutes plus the longest lease already running. Nothing bigger passes
    it, and exclusive requests never overtake anything.

  - **Past a stuck request**, any request that fits may start, in order. A
    request is stuck once it has waited 2 minutes short of actually available
    memory and would not fit even if every lease ended (each counted at what it
    really holds, at most its size): the memory is held outside the line, so
    holding others back gains it nothing. Its owner is told once, and it takes
    its turn again as soon as it would fit. Plain `--exclusive` requests are
    never stuck. Once a stuck request is skipped, the existing ordering rules
    behind it remain: only tiny jobs (at most 1 core/1 GB, no disk) may pass
    the next capacity-blocked request without a named lock.

  A request that has waited a minute tells the holders (once) through their inbox.
  IO holders only get these messages when using at least half their CPU cap.
  A non-IO holder gets one sizing hint if a lease uses under 15% of its CPU
  (for caps of at least 2 cores) or memory for 10 minutes after warmup.
- `--exclusive` (whole machine) waits until no other lease is held, then
  keeps new ones waiting except for the idle backfill described above.
- `--exclusive-lock NAME` (e.g. `gpu`) is exclusive on that resource only: it
  holds NAME like `--lock` (waiting while anyone else holds it, and keeping
  others from taking it), its cores count at their full size rather than
  measured use (unless marked `--io`), so they stay guaranteed, and CPU-only
  leases keep running in the rest of the machine. This is what GPU timing runs
  should use.
- `--headroom N` keeps N cores unclaimed beside the lease: it starts only when
  its CPU claim plus N fit with non-IO leases counted at their full size and IO
  leases at measured use. While it runs, admission keeps those N cores free
  under the same accounting. IO jobs can still burst up to their cap.
- `--reserve` (on `run` and `hold`) marks a lease that holds capacity for a
  later handover and uses little itself: its whole size less its measured use
  stays reserved for its whole life (not only while it ramps up), its cores
  count in full, and its runs never feed the label's run estimates or memory
  ceiling (`history --peaks` skips them). Small jobs never borrow its idle
  exclusive locks, and it gets no idle or overrun warnings. It needs
  `--expect` and cannot be `--io`. `status` shows it as `RESERVED`.
- `--from-reservation ID` (on `run` and `hold`) hands part of a running
  `--reserve` lease's capacity to the job it was held for: the request starts
  at once, in the reservation's place ahead of the line, and the reservation
  shrinks by its size until it ends, then gets it back. It must fit in what
  the reservation has left; locks, `--exclusive`, `--headroom`, `--disk` and
  priority belong on the reservation. Example: a ship waits for capacity with
  `run --reserve --cores 8 --mem 24G --expect 2h --label ship -- <waiter>`,
  takes its cross-machine lock, then runs each gate step with
  `--from-reservation L42`.
- `--priority ship` (on `run` and `check`) puts a request in the ship
  priority class: it joins the line ahead of every request without a
  priority, behind ship requests already waiting and behind any `--exclusive`
  request past its 30-min pass window, so a project's release and the parallel
  steps it starts go first. Running leases are never pre-empted. A request
  without a priority may start ahead of waiting ship requests only by the
  backfill rules (end before their projected start, or leave their capacity
  free), checked against each prefix of them in line (the first, the first two
  together, ...). The 1-core tiny pass and disk reservations do not apply past
  them, except that a 1-core, 1G job expected within 10 min still passes a ship
  request with no projected start. A job that passes records the first ship
  request as its backfill head, so overrun tracking applies. `check --priority ship` answers as if the probe joined there.
  `status` shows `PRIORITY ship` and `history` `priority ship`.
- A lease ends when its process exits, subject to the restart grace for
  tracked holds and detached runs.

## Elastic leases and fairness between projects

In short: **use `--cores MIN:MAX` for everything except timing runs.**
Fairness between projects applies to elastic (MIN:MAX) leases. Fixed and
timing leases are never shrunk, so a project that holds the machine with fixed
jobs keeps it until they end. Requests with no MIN:MAX lease involved are
admitted exactly as before.

### Elastic leases

`run --cores MIN:MAX` asks for at least MIN cores and at most MAX (clamped to
the machine). It is admitted as soon as MIN fits; the line's backfill and
`--expect` projections count it at MIN. It starts with as many cores up to its
target as are granted to no one (grants, fixed sizes, load outside leases,
headroom) and not needed by requests waiting for CPU behind it; its target is
MAX within its project's fair share, and at least MIN. A request that starts
by backfill starts at MIN. `check --cores MIN:MAX` prints the size it would
start with.

Resizing needs a systemd user session, so it happens on **Linux only**. The
command runs in a scope the service names (`agent-coord-LEASE-CLIENTPID.scope`,
the name `run` already used), and **the service resizes it itself** with
`systemctl --user set-property --runtime SCOPE CPUQuota=N%` (5 s timeout), on a
worker goroutine so that a slow user bus never holds up other requests:

- A shrink counts only after the call succeeded (a request waiting for those
  cores starts then, usually within a second); a growth counts at once and is
  taken back if the call fails.
- A lease is resized only after its `run` client reported that its command
  runs in the scope (or 60 s after its grant if the client never does).
- A failed call is retried after 30 s, then 60 s; after 3 failures in a row the
  lease is fixed at the size it has (`status`: "fixed: scope not resizable",
  and its holder is told). Meanwhile preemption uses other leases.
- Each resize job recovers from any panic (logged; the lease may be resized
  again), so the worker never stops.
- The service acts only on scopes it named, by that exact name; it never
  signals a process.

On macOS and Windows, under `--detach` or a managed unit, and wherever `run`
finds no systemd user session, a MIN:MAX request is granted MIN at its start
and is fixed from then on (`run` says so). It still takes no more than MIN from
anyone.

`hold`, `--io`, `--reserve`, `--from-reservation` and timing runs
(`--exclusive`, `--exclusive-lock`, `--headroom`) take a fixed `--cores`: a
range is refused. A whole-machine `--exclusive` demoted to a `--headroom`
lease, and a `--reserve` lease shrunk by the work started in it, stay fixed.

- **Preemption.** A request that waits only for CPU (cores or headroom) and is
  allowed to start at its place in line (the head, or a request the backfill
  rules let pass) shrinks running elastic leases until it fits:
  - other projects' elastic leases, only while the requesting project stays
    within its fair share, except for a timing run (`--exclusive-lock` or
    `--headroom`): it may take other projects' elastic cores down to their
    MIN, whatever its share, as far as it needs to start with its headroom. So
    asking for a big fixed size never gets a project more than asking MIN:MAX:
    on 12 cores with another project's busy 2:12 at 12, a fixed 10 waits ("other
    projects' elastic leases are shrunk only to give project B its fair share
    (6 of 12 cores) ... --cores MIN:MAX would start now") while a 2:10 starts at
    6 and the other lease is shrunk to 6. The project furthest over its share
    gives first, then the lease with the largest surplus over its MIN;
  - the requesting project's own elastic leases, toward MIN, only as far as it
    needs to reach its MIN or fixed size.

  Nothing changes unless the request then fits. Never below MIN; fixed, `--io`
  and timing leases are never shrunk; nothing is killed. A shrunk lease's
  holder gets an inbox note. Requests waiting for memory, disk, a lock or an
  exclusive lease never preempt.
- **Evening out.** About once a minute, a busy elastic lease of a project under
  its share takes cores from elastic leases of projects over theirs.
- **Idle shrink.** Using under half its grant for 2 minutes, an elastic lease
  is offered down to max(MIN, ceil(peak use / 0.7)).
- **Growth.** Using at least 75% of its grant, it grows toward MAX when nothing
  waits for cores, into cores that are neither measured busy nor granted to
  anyone: every such core up to its project's share, then keeping a core
  free. At most one change a minute per lease, except when preempted.
- **The command learns its grant** from `COMPUTE_LEASE_CORES` at start, and
  from `COMPUTE_LEASE_FILE`, rewritten atomically (temp file and rename) after
  every change: line 1 is the whole cores to use now (at least 1), line 2 a
  JSON object with `lease`, `min`, `max`, `granted`, `reason` and `time`
  (`read -r cores < "$COMPUTE_LEASE_FILE"`). Polling this file is the
  recommended way to follow changes; the scope is already capped by then, so a
  command that ignores it is throttled, not broken. `COMPUTE_LEASE_MIN` and
  `COMPUTE_LEASE_MAX` are set too (equal to the cores for a fixed lease, which
  gets the file as well). The `run` client's follower only reads the grant on
  its usual poll and rewrites the file; nothing in the lease depends on it,
  and it survives errors. The client removes the file when the command ends;
  the service removes files of dead clients at start.
- **`--notify-signal`** also sends SIGUSR1 to the process `run` started (only
  that pid; never a process group) after each change. SIGUSR1 terminates a
  process that has not installed a handler: a command still starting, or a
  wrapper such as `sh -c`, `make` or `uv run`, is killed by it. Use it only for
  programs that handle SIGUSR1 from their first moment.

Memory stays fixed (`--mem`): it cannot be taken back safely.

### Projects and fair shares

Each lease belongs to a project: the git repository `run` or `check` is called
in (for `hold`, the held process's working directory where readable: Linux),
named after its main checkout's folder, so all worktrees of one repository are
one project. Outside git it is the agent name. `--project NAME` counts as its
own project only if NAME is listed under `[projects.NAME]` in the config;
otherwise it shares its repository's project. A current client that sends no
repository counts as project `default`; requests from older clients count
under the name they give. The project is supplied by the client and is not
enforced: this is for cooperating agents. A project is active while it has a
running or waiting lease; idle projects claim nothing.

Each active project's **fair share** is cores x weight / (sum of the active
projects' weights), weight 1 by default. Shares decide how far a waiting
request may shrink other projects' elastic leases, how big a MIN:MAX lease
starts and how elastic leases even out. They do not reorder the line, which
stays first come, first served with the backfill rules above.

What this does not do: a project facing another project's fixed or timing
leases gets cores only as those leases end, never its fair share. When leases
of other projects keep a waiting project below its share while elastic leases
are involved, its reason names them (fixed and timing ones "never shrunk",
elastic ones with what they could still give), `status` marks fixed ones
`HOLDS BACK`, history records an `unfair` event, and holders of ordinary fixed
leases (not timing runs) get one inbox note suggesting MIN:MAX.

The sizes in force (fixed sizes, elastic grants after their scope is capped,
headroom) add up to at most the machine, except where fixed sizes and MINs
were admitted on measured use of leases using less than they hold, as before;
elastic sizes above MIN come only from cores granted to no one. While an
elastic lease exists, CPU checks allow 0.01 core of rounding.

`agent-coord status` lists the active projects with weight, share, cores held
and requests waiting, when more than one is active.

### Configuration

Optional: `~/.config/agent-coord/config.toml` (`$XDG_CONFIG_HOME` if set;
`%AppData%\agent-coord\config.toml` on Windows), re-read when it changes. Every
value is checked: an unknown key, a value of the wrong type or out of range,
or a file the service cannot parse keeps the default, is logged once per load
and is listed in `status`; a bad file never stops the service. The service
reads a small TOML subset: `key = number` lines and `[projects.NAME]` tables
(NAME bare or quoted) with `weight = number`, and `#` comments. Defaults and
ranges:

```toml
default_weight = 1       # > 0, <= 1000
resize_interval = 60     # 0..3600 s between changes of one lease (preemption excepted)
idle_fraction = 0.5      # 0..1: idle shrink below this share of the grant ...
idle_after = 120         # 0..86400 s ...
idle_target_use = 0.7    # (0..1]: ... down to ceil(peak / this)
grow_demand = 0.75       # (0..1]: grow while using at least this share of the grant
grow_margin = 1          # 0..64 cores kept free beyond a project's share when growing

[projects.some-repo]
weight = 2               # > 0, <= 1000
```

## Private temp directories and core dumps

`run` gives the command a private temp directory: when the lease is granted
the service creates `/tmp/agent-coord/<lease id>` (mode 0700, in a root
owned by this user and closed to others; never followed through a link) and
the command sees `TMPDIR`, `TMP` and `TEMP` pointing at it (Python
`tempfile`, `mktemp`, Node's `os.tmpdir()` and Chromium honor them). The
service removes it when the lease ends for any reason: the command's exit,
failure, a kill at its memory cap, its runner dying, or a release. At start
it sweeps directories of leases that are no longer live, so a service restart
leaves nothing behind either. Jobs that must hand temp files to a later job
use `run --shared-tmp` (or `AGENT_COORD_PRIVATE_TMP=0` in the client's
environment). `AGENT_COORD_TMP_ROOT` moves the root; a trial instance
(`AGENT_COORD_STATE_DIR`) uses `tmp/` in its state directory. `hold` leases
get none.

Leased commands also run with a soft `RLIMIT_CORE` of 0, inherited by
everything they start, so a crashing or aborting worker writes no core file
(systemd-coredump honors it). `run --core-dumps` (or
`AGENT_COORD_CORE_DUMPS=1`) keeps the inherited limit for a job that wants
them. The job's exit signal is reported at release (`signal` on its `ended`
event, `sg` in its job record).

## History

Every lease event is appended as one JSON line to
`~/.local/state/agent-coord/history.jsonl`, rotated at 8 MB (four older files,
`history.jsonl.1` .. `.4`, are kept). Events: `requested`, `waiting` (the head
of the line's reason, logged when its kind changes: `exclusive`, `lock:NAME`,
`cores`, `mem`, `available`, `disk`, `headroom`; later requests also log changed
backfill hold reasons), `started` (with `wait` seconds and any backfill reason),
`overrun` (with the delaying lease's notice), `ended` (with `wait`, `run` seconds
and the command's exit `code` when `run` reports it), `cancelled` (released or died while waiting),
`resized` (an elastic lease's grant changed: `from`, new `cores`, `kind`
`preempted`, `grew`, `idle` or `fixed`, and the `reason`, e.g. which request
preempted it) and `unfair` (other projects' fixed leases keep a waiting project
below its share). Each carries the lease id, agent, project, label, cores (and
`min_cores`/`max_cores` for MIN:MAX), mem, IO flag, locks, expected seconds and
estimate source, and exclusive mode
(`machine`, `lock` or null); never commands, paths or environment.
`restarting` and `resumed` describe tracking gaps. `exclusive-started` marks
phase acquisition, and `exclusive-idle` / `exclusive-overrun` record warnings.
Each `exclusive-ended` event reports the resource, total hold seconds,
seconds with usable samples, and approximate active seconds within those
samples. A zero observed duration means there was no utilization evidence.
`agent-coord history [--since 6h] [--json]` prints it (default: last 24 h).

`ended` events also carry the lease's measured peaks: `mem_peak` (bytes, the
largest sampled use as admission measures it), `mem_peak_scope` (the scope's
kernel `memory.peak`, which includes page cache, when `run` made the scope)
and `cores_peak` (CPU use smoothed over ~10 s). Samples come every 2 s, so a
shorter spike can be missed by `mem_peak`. To size `--mem` from them:

```sh
agent-coord history --peaks "gate:"          # labels starting with "gate:"
agent-coord history --peaks "gate:" --json   # {label: {runs, ok, mem_peak_max, mem_peak_last,
                                             #   mem_asked_last, suggest_mem, cores_peak_max, ...}}
```

It looks at each label's last 10 measured runs (`--last N`) in the last 30
days (`--since`), and suggests `--mem` as the largest memory peak plus 15%.

`run`, `hold` and `check` warn (on stderr) when `--mem` is over twice what the
label's recent runs peaked at, and at least 1G more, with the size those runs
suggest. A request that then waits for memory but would start now at that
size is also told so once, in its agent's inbox.

A job measured elsewhere (another host, a cloud run) can pass `--peak SIZE`:
admission then counts that peak plus 15% instead of `--mem`, while `--mem`
stays the job's hard cap. `--peak` must not exceed `--mem`.

### Alerts

The service records stalls it can see from what it already measures, so
they don't wait for someone to notice (#20). Alerts are only recorded: in the
history, in `status` (text and `--json`, under `alerts`) and, where an agent
is affected, once in its inbox. Nothing is pushed or leaves the machine.

| Kind | Raised when | Told to |
| --- | --- | --- |
| `idle-with-queue` | requests wait, under a quarter of the cores are busy (measured) and nothing has started for 15 min | nobody (subject `host`) |
| `long-wait` | a request has waited 30 min | the waiting agent |
| `failing-unattended` | an unattended run (`run --unit`, `hold --unit` or `--pidfile`) ended with a non-zero exit or a signal twice in a row within a day (subject `unit NAME`, or `label LABEL` for PID files) | the lease's agent |
| `stalled-lease` | a lease's process tree used under 30 CPU seconds in 30 min held (not `--reserve`, `--io` or exclusive leases, which have their own warnings) | the lease's agent |

Each is raised once per kind and subject (`host`, a lease id, a unit or
label) as an `alert` history event (`kind`, `subject`, `detail`, `since`),
and logged as `alert-cleared` when its condition ends: the line moves or the
machine gets busy, the request starts or leaves, the lease uses CPU again or
ends, or the unattended run succeeds (or a day passes after its last
failure). Thresholds are constants in `config.go`.

```sh
agent-coord alerts                  # raised and cleared in the last 24 h
agent-coord alerts --since 7d --json
```

### What the service keeps

What the service learns from finished runs (run times and memory and CPU peaks
per agent and label, for `--expect` estimates and memory admission) is saved as
a small summary, `~/.local/state/agent-coord/learned.json` (written every 15
minutes and at shutdown), and loaded at startup. It is rebuilt from the history, one event at a time, only when it is
missing, unreadable or behind the history (a crash before its last save), so
learning outlives rotated history files. Labels with no run in the 90 days
before the newest run are dropped.

`state.json` holds only the leases, the line, locks, watchers, inbox
positions, active alerts and unattended runs' recent failures, and is rewritten on each change. Messages are appended to
`messages.jsonl`, which is compacted once trimming leaves it half again as
long as what is kept. The agents seen go in `agents.json`, written when one
appears or changes directory, and last-seen times at most once a minute.
Older state files that still carry messages or agents are moved over on the
first save. Agents unseen for 7 days that hold nothing, messages older than 7
days, and those agents' inbox positions are dropped. The service runs with a 128 MiB soft memory limit
(`GOMEMLIMIT` overrides it). `status --json` reports its own memory under
`service`.

## Job telemetry and report

When a lease ends, the service appends one compact record to
`~/.local/state/agent-coord/jobs/YYYY-MM.jsonl` (UTC month of its end). At
the first record of a new month the earlier months are gzipped
(`YYYY-MM.jsonl.gz`) and months older than 24 are deleted
(`AGENT_COORD_JOBS_KEEP_MONTHS`); `AGENT_COORD_JOB_TELEMETRY=0` turns it off.
A record is about 380 bytes (short keys, no spaces) and gzip shrinks it
about fivefold, so 500 jobs a day is under 6 MB for the current month and
about 15 MB a year compressed (about 20 MB on disk in all). Append-only JSON lines match the history,
survive crashes without a database, and read with `jq` or `zcat`.

Keys: `id`, `t` (end time), `as` (agent), `lb` (label), `repo` (the
repository's main folder name, shared by its worktrees), `c`/`m` (requested
cores, memory bytes), `io`, `lk` (locks), `ex` (exclusive mode), `hr`, `pr`,
`rs`, `hold`, `xp` (expected seconds), `w` (queue wait s), `wk` (the reason it
waited longest: `cores`, `mem`, `available`, `headroom`, `disk`, `exclusive`,
`lock:NAME`, `backfill`, `priority` or `line`), `wq` (seconds per reason, when
several), `r` (run s), `x` (exit code), `sg` (signal that ended it: from the
runner, or exit codes 128+N for ILL, ABRT, BUS, FPE, KILL, SEGV, TERM),
`why`, `mu` (sampled unreclaimable memory peak), `cps` (smoothed peak cores, as
in history), and from the job's cgroup (its `run` scope, or a detached run's
service): `cu`/`cs` (user/system CPU seconds), `ca` (average cores: CPU time
over run time), `cp` (peak cores over 4 s windows), `mp` (`memory.peak`), `oo`/`ok`
(`memory.events` oom / oom_kill), `rb`/`wb` (`io.stat` bytes), `ps` (pressure
stall seconds, `{"c": [some, full], "m": [...], "i": [...]}`), `src` (`cg`, or
`tree` for holds measured by process-tree CPU time), `gu`/`gx`/`gm` (average
and peak GPU utilization and peak GPU memory, sampled every 30 s while the
lease holds the `gpu` lock), and `tb` (bytes left in its private temp directory
when it was removed). The service reads the counters from its own tick (every
2 s, a few small files per lease) and once more at the end; a scope that is
already gone keeps its last reading.

```sh
agent-coord report                    # last 30 days, per label
agent-coord report --days 7 --by repo # or --by as (agent)
agent-coord report --json --top 0     # every group, machine-readable
```

Per group: jobs, total/average queue wait (and seconds per wait reason in
`--json`), average run time, requested vs average-used vs 90th-percentile
peak cores, requested vs 95th-percentile vs largest memory peak, OOM kills
(or exit 137 without cgroup data), crash signals, CPU efficiency (CPU time
over cores reserved times run time; peak over request without cgroup data)
and a suggested reservation once a label has 3 successful measured runs:
`--cores` as the 90th-percentile peak plus 15% (at most the request: a job
at its cap cannot show it needs more), `--mem` as the larger of the
95th-percentile peak times 1.25 and the largest peak plus 15%, and never
less than 1.25 times the request after a kill. Leases that ended before job
telemetry are rebuilt from the history (no cgroup counters). Below the table,
`LONGEST WAITS` lists the five jobs that waited longest and what held them up
(minutes per reason: `cores`, `mem`, `exclusive`, `lock:NAME`, `line`, ...).
Without cgroups (macOS, or no systemd scope) a job's CPU time is its process
tree's, counting only increases, so a child leaving the tree never makes it
negative.

On Linux, `run` enforces the lease in a systemd user scope (a service when
detached) with
`CPUQuota` (N cores) and `MemoryMax` (exceeding it kills the command, exit 137),
and sees `COMPUTE_LEASE_CORES=N` to size its thread pools. Java programs (GATK,
Picard) get `JAVA_TOOL_OPTIONS=-XX:MaxRAM=SIZE -XX:MaxRAMPercentage=60`, so their
heap fits the lease (JVMs otherwise size it from the host's RAM and get killed). Without a systemd
user session it still runs, uncapped, at nice 19 / idle IO.

## Windows

The same program runs on Windows (`agent-coord.exe`). Leasing,
admission, backfill, locks, messages and history behave as on Linux; only the
platform layer differs:

- **Service**: a background `agent-coord serve` process, not a systemd unit. It listens
  on a random loopback TCP port and writes the port and a random token to
  `%LOCALAPPDATA%\agent-coord\endpoint.json` (your profile, so only you can
  read it); requests without the token are refused. A lock file allows one
  server per endpoint. Any command starts the service if it isn't running.
  `agent-coord service install` also starts it at logon (an HKCU `Run` entry);
  `skill-dump install` does this and restarts it when the tool changes.
  `agent-coord service status|start|stop|restart|uninstall` manage it; its log
  is `%LOCALAPPDATA%\agent-coord\service.log`.
- **State and history**: `%LOCALAPPDATA%\agent-coord\` (`XDG_STATE_HOME` wins
  if set).
- **Measurement**: Win32 APIs instead of `/proc` (system times, memory status,
  process memory counters, a process snapshot for descendants). A process's
  footprint is the larger of its working set and private commit. QEMU guests
  and readable WSL2/Hyper-V `vmmem` processes count as VMs. `status` shows no
  load average (Windows has none).
- **`run`**: the command starts suspended in a job object with a hard CPU rate
  cap of N cores, a job memory limit of SIZE, and idle priority (the
  counterpart of nice 19); the job dies with `agent-coord run`. Past the memory
  limit, allocations fail rather than the command being killed (out-of-memory
  errors rather than exit 137). Commands resolve through `PATHEXT`, so
  `npm`/`.cmd` work; run shell scripts as `bash script.sh`.
- **Disks**: `--disk` takes a path on a volume (`--disk D:\:150G`,
  `--disk C:\Users\me\work:20G`); reservations are per volume.
- **Archives**: no ZFS detection; set `AGENT_COORD_ARCHIVE` (paths separated
  by `;`) to protect archive shares the same way.

`AGENT_COORD_AS` sets the agent name on every platform. That helps when several
sessions share a folder, since they would otherwise share a name and its inbox.

## Operate

```sh
systemctl --user status agent-coord
journalctl --user -u agent-coord
go test ./...                               # in tools/agent-coord
agent-coord service status                  # Windows
```

`AGENT_COORD_RUNTIME_DIR`, `AGENT_COORD_STATE_DIR` and `AGENT_COORD_CONFIG` are
for tests and throwaway trial instances only: they point `serve` and the client
commands at another socket, lease files, state, history and config. Never set them in an agent's normal shell or
in the user manager's environment: clients would miss the shared service, and
the shared service itself would start from an empty state, forgetting every
live lease.
