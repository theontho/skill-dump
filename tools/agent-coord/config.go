// Agent-coord is a local coordinator for the agents (and
// people) on this computer.
//
// A user service keeps the state; agents talk to it with the same binary as a
// CLI. It hands out CPU/RAM leases first come, first served (running QEMU
// guests count at their measured use), so heavy jobs queue instead of piling
// up, and it carries messages between agents.
//
// On Linux the service is agent-coord.service (systemd user unit) on a Unix
// socket; on macOS a launchd agent on a Unix socket. On Windows it is a
// background process on a loopback TCP port, found through a token-protected
// endpoint file, started on demand by the CLI (and at logon after
// "agent-coord service install").
package main

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	GiB = int64(1) << 30
	MiB = int64(1) << 20

	windows = runtime.GOOS == "windows"
	darwin  = runtime.GOOS == "darwin"
	linux   = runtime.GOOS == "linux"
)

// Tests and throwaway trials only: AGENT_COORD_RUNTIME_DIR and
// AGENT_COORD_STATE_DIR point an instance at its own socket, state and
// history. Set for the shared service, it would start from an empty state.
var (
	RuntimeDir  = runtimeDir()
	SocketPath  = filepath.Join(RuntimeDir, map[bool]string{true: "endpoint.json", false: "sock"}[windows])
	StateFile   = filepath.Join(stateDir(), "state.json")
	HistoryFile = filepath.Join(filepath.Dir(StateFile), "history.jsonl")
	ServiceLog  = filepath.Join(RuntimeDir, "service.log")
	TmpRoot     = tmpRoot()

	defaultSocket    = SocketPath
	defaultStateFile = StateFile
)

func stateHome() string {
	if windows {
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			return v
		}
		return filepath.Join(homeDir(), "AppData", "Local")
	}
	return filepath.Join(homeDir(), ".local", "state")
}

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}

func runtimeDir() string {
	if v := os.Getenv("AGENT_COORD_RUNTIME_DIR"); v != "" {
		return v
	}
	switch {
	case windows:
		return filepath.Join(stateHome(), "agent-coord")
	case darwin:
		return filepath.Join(homeDir(), ".agent-coord")
	}
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	return filepath.Join(base, "agent-coord")
}

func stateDir() string {
	if v := os.Getenv("AGENT_COORD_STATE_DIR"); v != "" {
		return v
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = stateHome()
	}
	return filepath.Join(base, "agent-coord")
}

// Per-lease private temp directories (run): TMPDIR, TMP and TEMP point at
// TmpRoot/<lease id>, removed when the lease ends however it ends (and swept
// at service start), so jobs killed at their memory cap leave nothing behind.
// AGENT_COORD_PRIVATE_TMP=0 (for the client) or run --shared-tmp opts out.
func tmpRoot() string {
	if v := os.Getenv("AGENT_COORD_TMP_ROOT"); v != "" {
		return v
	}
	if os.Getenv("AGENT_COORD_STATE_DIR") != "" || windows {
		return filepath.Join(filepath.Dir(StateFile), "tmp")
	}
	return "/tmp/agent-coord" // checked: ours, 0700, no symlink
}

func envFloat(name string, def float64) float64 {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return def
	}
	return f
}

func envOn(name string, def bool) bool {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	if def {
		return v != "0"
	}
	return v == "1"
}

func clamp(v, lo, hi float64) float64 { return math.Min(hi, math.Max(lo, v)) }

var (
	HistoryMaxBytes = int64(8 * MiB)
	HistoryKeep     = 4 // rotated files kept: history.jsonl.1 .. .4
	// Left for the desktop, the agents themselves and unleased short commands.
	ReserveMem    = 4 * GiB
	Tick          = 2.0
	BusySmoothing = 0.2 // per tick, for host-wide and per-lease CPU use
	Poll          = 3.0
	// Holders hear about a request that has waited this long (once per request).
	NudgeAfter = 60.0
	// A new lease counts at its full size this long, until its use is measured.
	Warmup       = 60.0
	IOHintAfter  = 10 * 60.0
	IODefaultMem = 512 * MiB
	// Estimate until this agent/label has completed a run.
	DefaultExpect      = 30 * 60.0
	ProjectionGrace    = 60.0
	BackfillPassWindow = 10 * 60.0
	// Preserve the original ordering behind a skipped stuck request.
	BackfillCores = 1.0
	BackfillMem   = GiB
	// Requests this small may start while an --exclusive request waits ahead
	// of them (it waits for every lease to end anyway; a small one only adds
	// its own run time), but only until that request has waited
	// ExclusivePassWindow: after that nothing new starts past it, so it waits
	// at most the window plus the longest lease already running.
	SmallCores = 2.0
	SmallMem   = 6 * GiB
	// Priority classes (--priority): a request in one joins the line ahead of
	// every request without one (after those of its class already waiting).
	// Running leases are never pre-empted, and requests behind it may pass it
	// only by the backfill rules, checked against all the priority requests
	// waiting ahead.
	Priorities = []string{"ship"}
	// A tiny job expected to end within this still passes a priority request
	// whose start cannot be projected (see sparesPriority).
	PriorityTinyExpect  = 10 * 60.0
	ExclusivePassWindow = 30 * 60.0
	// A request short of memory is stuck once it has waited this long and
	// would not fit even if every lease ended: what it needs is held outside
	// the line, so holding others back gains it nothing. The wait rides out
	// brief dips.
	StuckAfter = 120.0
	// Kept free on every disk beyond all reservations.
	DiskMargin    = 20 * GiB
	MaxMessages   = 1000
	StaleEvery    = 3600.0      // how often prune forgets stale agents and messages
	AgentForget   = 7 * 86400.0 // unseen this long (holding nothing): forgotten
	MessageForget = 7 * 86400.0 // messages older than this are dropped
	// ServiceMemoryLimit is the Go runtime's soft memory limit for serve:
	// above it the collector works harder and returns memory to the system.
	// Several times the service's working set, so it never thrashes.
	ServiceMemoryLimit = int64(128 * MiB)
	RestartGrace       = 120.0
	TrackInterval      = 5.0
	ExclusiveIdleAfter = 15 * 60.0
	ExclusiveSample    = 30.0
	unitNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,199}$`)
	leaseIDPattern     = regexp.MustCompile(`^L\d+$`)
	agentScopePattern  = regexp.MustCompile(`^agent-([a-z][a-z-]*)-([1-9]\d*)\.scope$`)
	monthPattern       = regexp.MustCompile(`^\d{4}-\d{2}$`)
	ScopePrefix        = "agent-coord-"
	CgroupRoot         = "/sys/fs/cgroup"
	PeakSizingMargin   = 0.15
	// Whole-machine --exclusive is for short runs: a request expecting more
	// than ExclusiveMaxExpect is refused, and a lease held past
	// ExclusiveMaxHold while others wait becomes a --headroom lease keeping
	// ExclusiveDemoteHeadroom cores (or its own headroom) unclaimed. Its holder
	// and everyone are told once it has kept work waiting ExclusiveBlockTell.
	ExclusiveMaxExpect      = 60 * 60.0
	ExclusiveMaxHold        = 60 * 60.0
	ExclusiveDemoteHeadroom = 2.0
	ExclusiveBlockTell      = 30 * 60.0
	// A request over OversizeFactor times its label's measured peak (and at
	// least OversizeMin above it) is warned about, with a suggested --mem.
	OversizeFactor      = 2.0
	OversizeMin         = 1 * GiB
	MemHistoryRuns      = 3
	MemHistoryKeep      = 10
	MemGrowthFloor      = GiB // never less (unless less is left to its size)
	MemRamp             = 10 * 60.0
	MemRampStep         = 0.05
	MemRampMin          = 256 * MiB
	CPULearnRuns        = 5
	CPULearnKeep        = 20
	CPULearnProjectRuns = 10 // a project's runs needed to stand in for a new label
	CPULearnFloor       = 1.0
	CPULearnMinRun      = 30.0 // runs shorter than this never reach a smoothed peak
	PeakWindow          = 4.0  // peak cores are the largest use over windows at least this long
	GPUSample           = 30.0 // GPU use of leases holding the gpu lock is sampled this often
	RunsKept            = 20   // successful run times kept per agent/label for estimates
	JobsKeepMonthsFloor = 1
	// Alerts (alerts.go), recorded only: history, status and the affected
	// agent's inbox. Requests waiting while under AlertIdleBusy of the cores
	// are busy and nothing has started for AlertIdleQueueAfter; a request
	// waiting AlertLongWait; an unattended run failing AlertFailRuns times
	// in a row within AlertFailWindow; a lease whose tree used under
	// AlertStalledCPU CPU seconds over AlertStalledAfter.
	AlertIdleQueueAfter = 15 * 60.0
	AlertIdleBusy       = 0.25
	AlertLongWait       = 30 * 60.0
	AlertFailRuns       = 2
	AlertFailWindow     = 24 * 3600.0
	AlertStalledAfter   = 30 * 60.0
	AlertStalledCPU     = 30.0
	MaxAlerts           = 100
)

// Elastic leases (--cores MIN:MAX) and projects: see elastic.go. The tunable
// numbers (weights, resize timings) are in ConfigFile (elasticconfig.go).
var (
	ConfigFile = configFile()
	// Measured (smoothed) figures settle slightly off whole cores; a step
	// this close to the next whole core counts as reaching it.
	StepSlack = 0.05
	// Smoothed measurements of elastic leases leave hundredths of a core of
	// noise: while one exists, CPU capacity checks allow this much over.
	CPUEps = 0.01
	// Kinds of wait that elastic leases can be shrunk for.
	CPUWaitKinds = []string{"cores", "headroom"}
	// One systemctl set-property call.
	ResizeTimeout = 5.0
	// A failed resize is retried after ResizeBackoff s, doubling; after
	// ResizeAttempts failures in a row the lease is fixed at its size.
	ResizeBackoff  = 30.0
	ResizeAttempts = 3
	// A lease is resized only once its client reported that its command runs
	// in its scope, or this long after its grant if the client never does.
	ScopeReadyAfter = 60.0
)

// ClientVersion is the protocol version clients send ("client"), with the
// project they derived ("repo"); requests without it come from older clients.
const ClientVersion = 2

// configFile is the optional elastic-lease configuration (TOML):
// $AGENT_COORD_CONFIG (tests and trial instances), else
// $XDG_CONFIG_HOME/agent-coord/config.toml (~/.config on Linux and macOS,
// %AppData% on Windows).
func configFile() string {
	if v := os.Getenv("AGENT_COORD_CONFIG"); v != "" {
		return v
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		if windows {
			if dir, err := os.UserConfigDir(); err == nil {
				base = dir
			}
		}
		if base == "" {
			base = filepath.Join(homeDir(), ".config")
		}
	}
	return filepath.Join(base, "agent-coord", "config.toml")
}

// Tunables read from the environment once (the service reads them at start;
// set them in the unit's Environment=).
var (
	// macOS lease caps (see LeaseCaps): run's client samples the job's tree
	// each second; 0 turns them off. Memory is stopped at --mem times
	// DarwinMemKill, CPU throttled once the tree averages more than --cores
	// times DarwinCPUSlack.
	DarwinCaps     = envOn("AGENT_COORD_DARWIN_CAPS", true)
	DarwinMemKill  = envFloat("AGENT_COORD_DARWIN_MEM_KILL", 1.2)
	DarwinCPUSlack = envFloat("AGENT_COORD_DARWIN_CPU_SLACK", 1.25)

	// Fraction of physical RAM a single agent tool command may use (Linux).
	CommandMemFraction = commandMemFraction()

	// Measured memory admission. A request that does not fit by reservation
	// (every lease at its full size) may still start when the memory actually
	// available, less the kept-back reserve, a safety margin, and a growth
	// allowance for every running lease, covers it; and when all leases'
	// sizes together stay within MemOvercommit times the lease capacity. Each
	// lease keeps its hard cap (MemoryMax). AGENT_COORD_MEASURED_MEM=0
	// restores reservation-only admission.
	MeasuredMem = envOn("AGENT_COORD_MEASURED_MEM", true)
	// Allowance for growth beyond a settled lease's peak, as a fraction of
	// what it could still grow to its size. Leases that are young or whose
	// peak rose in the last MemRamp seconds count their whole remaining size.
	MemGrowth = clamp(envFloat("AGENT_COORD_MEM_GROWTH", 0.5), 0, 1)
	// Kept free beyond the reserve, as a fraction of RAM, with every running
	// lease grown by its allowance and the new one at its full size.
	MemMargin = clamp(envFloat("AGENT_COORD_MEM_MARGIN", 0.10), 0, 0.5)
	// All leases' sizes (their hard caps) together, plus unleased VMs, may
	// reach this multiple of the lease capacity under measured admission.
	MemOvercommit = math.Max(1, envFloat("AGENT_COORD_MEM_OVERCOMMIT", 1.5))
	// A label with at least MemHistoryRuns successful measured runs is
	// expected to grow to at most its largest recent peak plus
	// PeakSizingMargin (while it stays below that), even while young;
	// AGENT_COORD_MEM_HISTORY=0 turns this off.
	MemHistory = envOn("AGENT_COORD_MEM_HISTORY", true)

	// Learned CPU claims. A label with at least CPULearnRuns successful
	// measured runs (this agent's, else any agent's) is admitted, and counted
	// while it warms up, at the 90th percentile of its last CPULearnKeep runs'
	// peak cores plus CPULearnMargin (at least CPULearnFloor), when that is
	// below its --cores. The lease is still capped at --cores. Leases that
	// need their cores guaranteed (--exclusive, --exclusive-lock, --headroom,
	// --reserve) and --io leases always count at their size.
	LearnedCPU     = envOn("AGENT_COORD_LEARNED_CPU", true)
	CPULearnMargin = math.Max(0, envFloat("AGENT_COORD_CPU_LEARN_MARGIN", 0.15))
	// CPU overcommit: a request may start while measured busy cores plus the
	// claims of warming leases plus its own claim stay within CPUOvercommit
	// times the cores, as long as host CPU pressure (PSI "some" avg10,
	// percent) is at most CPUPSILimit. Never while a lease needs its cores
	// guaranteed, and never without a pressure reading.
	CPUOvercommit = math.Max(1, envFloat("AGENT_COORD_CPU_OVERCOMMIT", 1.25))
	CPUPSILimit   = math.Max(0, envFloat("AGENT_COORD_CPU_PSI_LIMIT", 20))
	// A warming lease counts at its claim instead of its claim plus whatever
	// of its own use has already reached the busy figure.
	// AGENT_COORD_WARMUP_ONCE=0 restores the double count.
	WarmupOnce = envOn("AGENT_COORD_WARMUP_ONCE", true)

	// Per-job telemetry: one compact JSON line per ended lease in
	// jobs/YYYY-MM.jsonl next to the state, gzipped when the month is over and
	// kept JobsKeepMonths months. AGENT_COORD_JOB_TELEMETRY=0 turns it off.
	JobTelemetry   = envOn("AGENT_COORD_JOB_TELEMETRY", true)
	JobsKeepMonths = int(math.Max(1, envFloat("AGENT_COORD_JOBS_KEEP_MONTHS", 24)))

	PrivateTmp = envOn("AGENT_COORD_PRIVATE_TMP", true)
	// Leased jobs run with RLIMIT_CORE 0 (no core dumps) unless run
	// --core-dumps or AGENT_COORD_CORE_DUMPS=1.
	CoreDumps = envOn("AGENT_COORD_CORE_DUMPS", false)
)

func commandMemFraction() float64 {
	f := envFloat("AGENT_COORD_COMMAND_MEM_FRACTION", 0.20)
	if f < 0 || f > 1 {
		return 0.20
	}
	return f
}

// CrashSignals are counted in job telemetry; exit codes 128+N count as these only.
var CrashSignals = map[int]string{4: "ILL", 6: "ABRT", 7: "BUS", 8: "FPE", 9: "KILL", 11: "SEGV", 15: "TERM"}
