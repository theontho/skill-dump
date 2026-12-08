package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const helpText = `agent-coord - share this computer's CPU and RAM between agents, and message them

QUOTA
  agent-coord check [--io] [--cores N|MIN:MAX] [--mem SIZE] [--peak SIZE] [--exclusive | --exclusive-lock NAME]
      Exit 0 if a lease that size would start now, else 1 with the reason.
      --json adds free cores and memory and the line's length.
      --hosts H1,H2,local asks each machine (over ssh; local is this one)
      and ranks them: those that could start it first, then by free cores.
  agent-coord run [--io] [--cores N|MIN:MAX] [--mem SIZE] [--peak SIZE] --label TEXT [--exclusive | --exclusive-lock NAME]
                  [--headroom N] [--expect D] [--max-wait D] [--priority ship]
                  [--detach --unit NAME] [--shared-tmp] [--core-dumps]
                  [--notify-on-fail AGENT|all] [--notify-signal] [--project NAME] -- CMD ...
      Wait in line until N cores and SIZE of RAM are free, then run CMD capped
      at them (systemd scope: CPUQuota, MemoryMax; exceeding MemoryMax kills
      CMD) at nice 19 and idle IO priority. On macOS the client samples CMD's
      tree each second: it throttles sustained CPU over N (stop/continue duty
      cycle) and stops CMD past 1.2x SIZE. On Windows CMD runs in a job object
      (hard CPU rate cap, job memory limit, idle priority; allocations past the
      limit fail). CMD sees COMPUTE_LEASE_CORES=N:
      give its tools that many threads. The lease ends when CMD exits.
      CMD gets a private TMPDIR (also TMP, TEMP), removed when the lease ends
      however it ends (--shared-tmp: keep the usual temp directory), and runs
      without core dumps (--core-dumps: allow them). --notify-on-fail sends
      AGENT (or all) a message when CMD fails or is killed.
      --reserve holds capacity for later work (it needs --expect); a run or
      hold with --from-reservation ID then starts at once in part of that
      capacity, which goes back to the reservation when it ends.
  --cores MIN:MAX  Elastic lease (prefer it for builds and test suites; Linux
                with a systemd user session): starts as soon as MIN cores are
                free, with as many up to MAX as are free then (within its
                project's fair share). While it runs the service may shrink
                its cap toward MIN (when others wait, or when it uses under
                half for 2 min) and grow it back toward MAX; never below MIN,
                never killed for this. COMPUTE_LEASE_FILE names a file
                rewritten atomically on each change: line 1 the cores to use
                now, line 2 JSON (lease, min, max, granted, reason, time); poll
                it. Also COMPUTE_LEASE_MIN/_MAX. Without a systemd scope (macOS,
                Windows, --detach) it is granted MIN and fixed. A single N is a
                fixed lease, never resized: keep fixed leases for timing runs.
  --notify-signal  Also send SIGUSR1 to CMD (only the process run starts) when
                its elastic grant changes. It TERMINATES a command without a
                SIGUSR1 handler, including sh -c, make and other wrappers:
                prefer polling the lease file.
  --project NAME   Fair-share group: counts on its own only if NAME is listed
                under [projects.NAME] in the config; otherwise the project is
                the git repository (its main checkout's folder, worktrees
                included; for hold, the held process's where readable).
  agent-coord hold [--io] [--cores N] [--mem SIZE] --label TEXT
                   [--pid PID] [--pidfile PATH] [--unit NAME] [--exclusive]
      Register a job that is already running (no waiting: it is running),
      until PID exits. Prints the lease ID. Holding a VM's qemu PID replaces
      its measured use with the lease. A PID file or unit follows restarts.
  agent-coord hold --label watch:NAME --pid PID --owner-pid PID --expect D
      Register a watcher without a compute lease. D is a hard expiry.
  agent-coord poll ID [--json]   Track a lease across process restarts.
  agent-coord release ID
  agent-coord demote ID [--headroom N]
      Turn a running --exclusive lease into a --headroom lease (default 2
      cores kept unclaimed) so other work can start beside it. Happens by
      itself once one is held an hour while others wait.
  --io          For downloads, uploads and disk streaming: start without
                waiting for free cores (memory, disk, locks, headroom and a
                whole-machine --exclusive still apply) and count measured CPU
                use, even during warmup. Defaults to 1 core and 512M; both
                sizes are required without --io. Memory counts at least the
                requested size, or more if the process tree uses more.
  --peak SIZE   The job's measured peak memory (e.g. from another host or a
                cloud run). Admission counts it plus 15% instead of --mem,
                which stays the hard cap. Without it, a --mem over twice the
                label's measured peak gets a warning with a suggested size.
  --exclusive   Whole-machine exclusive: wait until no other lease is held,
                then keep new ones waiting until this one ends. Small requests
                (<= 2 cores, 6G, no disk) may still start while it waits, for
                its first 30 min of waiting only.
  --exclusive-lock NAME
                Exclusive on resource NAME only (e.g. gpu, for a GPU timing
                run): holds NAME like --lock, waits until nobody else holds it,
                and its cores count in full (unless --io) so they stay
                guaranteed. CPU-only leases still run beside it in the rest of
                the machine. Repeatable. Prefer it to --exclusive.
  --headroom N  Start only when N cores beyond this lease are unclaimed
                (non-IO leases counted at their full size), and keep them unclaimed
                while it runs: bounds CPU contention for timing runs.
  --expect D    Expected run time (e.g. 10m), not a time limit. Defaults to the
                90th percentile of the last 20 successful runs for this agent/label,
                or 30m without history. Safe backfill may pass a blocked head.
  --max-wait D  Give up (exit 75) if not started within D (30m, 2h).
  --priority ship  Join the line ahead of every request without a priority
                (behind earlier ship requests and exclusive requests past
                their pass window). Running leases are never
                pre-empted; jobs behind it backfill only when they do not
                delay it (or the other priority requests waiting). On run and
                check.
  --disk PATH:SIZE  Reserve SIZE of free space on PATH's disk for the job's
                peak (temp + outputs); repeatable. Waits until it's free
                beyond other reservations and a 20G margin.
  --lock NAME   Hold named resource NAME (windows-vm, gpu, nas-io, ...) for
                the lease; waits while anyone else holds it. Repeatable.

RESOURCES
  agent-coord phase [ID] (--exclusive-lock NAME | --release NAME)
      Acquire or release an exclusive lock on a running lease. Without ID,
      use the enclosing run. Acquisition fails if the lock or capacity is busy.
  agent-coord lock NAME --reason TEXT [--pid PID] [--ttl D]
      Own NAME (a VM, the GPU, the NAS link ...) until unlock, PID exits or
      D passes. Fails if someone else holds it.
  agent-coord unlock NAME [--force]
  run refuses to work or write on the HDD archive pool (ZFS, /mnt/nas): its
  working directory, or -o/--outdir/-T/--tmp-dir/... values there. Reading
  references from it is fine. --allow-archive overrides (archiving a result).

MESSAGES
  agent-coord send --to AGENT|all TEXT
  agent-coord inbox [--wait D] [--all]     Unread messages (then marked read).
  agent-coord agents                       Agents seen, newest first.

  agent-coord status [--json]              Leases, line, warnings, free capacity,
                                           active projects and their shares.
  agent-coord history [--since D] [--json] Lease events (requested, waiting,
                                           started, resized, ended, cancelled)
                                           with wait/run times and measured peaks
                                           (memory, cores); default last 24h.
  agent-coord history --peaks [PREFIX] [--last N] [--since D] [--json]
      Per label starting with PREFIX: measured memory and CPU peaks of its
      last N (10) runs in D (30 days), and --mem suggested as peak + 15%.
  agent-coord alerts [--since D] [--json]  Alerts raised and cleared (default last
                                           24h): idle-with-queue, long-wait,
                                           failing-unattended, stalled-lease.
  agent-coord report [--days N] [--by label|as|repo] [--top N] [--json]
      Per label (or agent, or repo) over the last N (30) days: jobs, queue
      wait, run time, reserved vs used cores and memory, OOM kills and crash
      signals, CPU efficiency, and suggested --cores/--mem.

PROJECTS
  Use MIN:MAX for everything except timing runs. Fairness between projects
  applies to elastic (MIN:MAX) leases: a waiting request shrinks other
  projects' elastic leases (never below MIN) as far as its project's fair
  share (cores x weight / active projects' weights, weight 1 by default), and
  elastic leases even out toward those shares; a timing run may take them down
  to their MIN, whatever its share. Fixed and timing leases are never shrunk.
  The line stays first come, first served. Optional
  ~/.config/agent-coord/config.toml: resize timings, [projects.NAME] weight = 2
  (bad values are ignored and shown in status).

SERVICE (Windows; on Linux use systemctl --user ... agent-coord)
  agent-coord service install|uninstall|start|stop|restart|status
      install starts the service at logon (HKCU Run key) and now. Without it,
      the CLI starts the service on demand.

Lease anything using more than 2 cores or 2 GB for more than a few minutes.
Running QEMU guests and other unleased load are measured and counted. --as NAME sets who you are
(default: $AGENT_COORD_AS, else your git worktree's folder name). Sizes: 512M, 8G.
`

// Hooks replaced in tests.
var (
	stdout        io.Writer = os.Stdout
	stderr        io.Writer = os.Stderr
	goos                    = runtime.GOOS
	getpid                  = os.Getpid
	noCoreDumpsFn           = noCoreDumps
	ownedDirFn              = ownedDir
	readJobsFn              = readJobs
	readHistoryFn           = readHistory
	nowFn                   = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	sleepFn                 = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }
)

func out(format string, args ...any) { fmt.Fprintf(stdout, format+"\n", args...) }
func errln(format string, args ...any) {
	fmt.Fprintf(stderr, format+"\n", args...)
}

// ---------------------------------------------------------------- parsing

var (
	sizePattern     = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)([KMGT]?)i?B?$`)
	durationPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)([smhd]?)$`)
	negativeNumber  = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)
)

func parseSize(text string) (int64, error) {
	m := sizePattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, fmt.Errorf("not a size: %s (e.g. 512M, 8G)", text)
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	scale := map[string]float64{"": 1, "K": 1024, "M": float64(MiB), "G": float64(GiB), "T": float64(GiB) * 1024}
	return int64(value * scale[strings.ToUpper(m[2])]), nil
}

func parseDuration(text string) (float64, error) {
	m := durationPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, fmt.Errorf("not a duration: %s (e.g. 30m, 2h, 7d)", text)
	}
	value, _ := strconv.ParseFloat(m[1], 64)
	return value * map[string]float64{"": 1, "s": 1, "m": 60, "h": 3600, "d": 86400}[m[2]], nil
}

var coresPattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)(?::(\d+(?:\.\d+)?))?$`)

// parseCores is N (fixed) or MIN:MAX (elastic); MAX is nil for a fixed size.
func parseCores(text string) (float64, *float64, error) {
	m := coresPattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, nil, fmt.Errorf("not cores: %s (e.g. 4, or 2:8 for MIN:MAX)", text)
	}
	low, _ := strconv.ParseFloat(m[1], 64)
	if low <= 0 {
		return 0, nil, errors.New("cores must be positive")
	}
	if m[2] == "" {
		return low, nil, nil
	}
	high, _ := strconv.ParseFloat(m[2], 64)
	if high < low {
		return 0, nil, fmt.Errorf("MAX below MIN in %s", text)
	}
	if high == low {
		return low, nil, nil
	}
	return low, &high, nil
}

func parseExpect(text string) (float64, error) {
	value, err := parseDuration(text)
	if err != nil {
		return 0, err
	}
	if math.IsInf(value, 0) || math.IsNaN(value) || value <= 0 {
		return 0, errors.New("expect must be a positive finite duration")
	}
	return value, nil
}

type diskSpec struct {
	path string
	size int64
}

func parseDisk(text string) (diskSpec, error) {
	i := strings.LastIndex(text, ":")
	if i <= 0 {
		return diskSpec{}, fmt.Errorf("not PATH:SIZE: %s (e.g. /home:150G)", text)
	}
	size, err := parseSize(text[i+1:])
	if err != nil {
		return diskSpec{}, err
	}
	return diskSpec{text[:i], size}, nil
}

// Args holds every subcommand's options (argparse's Namespace).
type Args struct {
	Agent, Action string

	IO, Exclusive, Reserve, AllowArchive, Detach, SharedTmp, CoreDumps bool
	NotifyOnFail                                                       string
	JSON, All, Force                                                   bool

	Cores           *float64 // MIN of a MIN:MAX range
	MaxCores        *float64 // MAX of a MIN:MAX range, else nil
	Project         string
	Repo            string // the repository the job runs in (set by validate)
	NotifySignal    bool
	Mem             *int64
	Peak            *int64
	Hosts           string
	FromReservation string
	Headroom        float64
	ExclusiveLock   []string
	Disk            []diskSpec
	Lock            []string
	Expect          *float64
	Priority        string
	Label           string
	MaxWait         *float64
	PID             *int
	OwnerPID        *int
	Pidfile         *string
	Unit            string
	ManagedUnit     string
	Command         []string

	ID, PhaseLock, Release string
	Since                  *float64
	Peaks                  *string
	Last                   int
	Days                   float64
	By                     string
	Top                    int
	To                     string
	Text                   []string
	Wait                   *float64
	Name, Reason           string
	TTL                    *float64
	ServiceAction          string
}

func (a *Args) cores() float64 { return *a.Cores }
func (a *Args) mem() int64     { return *a.Mem }

type option struct {
	name     string
	flag     bool // store_true
	optional bool // nargs="?" with const "" (history --peaks)
	set      func(a *Args, v string) error
}

type usageError struct{ prog, msg string }

func (e *usageError) Error() string { return e.msg }

func floatOpt(name string, dest func(a *Args) **float64) option {
	return option{name: name, set: func(a *Args, v string) error {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("invalid float value: '%s'", v)
		}
		*dest(a) = &f
		return nil
	}}
}

func intOpt(name string, dest func(a *Args) **int) option {
	return option{name: name, set: func(a *Args, v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid int value: '%s'", v)
		}
		*dest(a) = &n
		return nil
	}}
}

func durationOpt(name string, parse func(string) (float64, error), dest func(a *Args) **float64) option {
	return option{name: name, set: func(a *Args, v string) error {
		d, err := parse(v)
		if err != nil {
			return err
		}
		*dest(a) = &d
		return nil
	}}
}

func strOpt(name string, dest func(a *Args) *string) option {
	return option{name: name, set: func(a *Args, v string) error { *dest(a) = v; return nil }}
}

func flagOpt(name string, dest func(a *Args) *bool) option {
	return option{name: name, flag: true, set: func(a *Args, _ string) error { *dest(a) = true; return nil }}
}

func unitOpt(name string, dest func(a *Args) *string) option {
	return option{name: name, set: func(a *Args, v string) error {
		unit, err := unitName(v)
		if err != nil {
			return fmt.Errorf("invalid unit_name value: '%s'", v)
		}
		*dest(a) = unit
		return nil
	}}
}

var subcommands = []string{"run", "hold", "check", "status", "poll", "phase", "history", "alerts", "report",
	"send", "inbox", "agents", "lock", "unlock", "release", "demote", "serve", "service"}

// optionsFor lists a subcommand's options and its required ones.
func optionsFor(action string) ([]option, []string) {
	var opts []option
	var required []string
	switch action {
	case "run", "hold", "check":
		opts = append(opts,
			flagOpt("--io", func(a *Args) *bool { return &a.IO }),
			option{name: "--cores", set: func(a *Args, v string) error {
				low, high, err := parseCores(v)
				if err == nil {
					a.Cores, a.MaxCores = &low, high
				}
				return err
			}},
			strOpt("--project", func(a *Args) *string { return &a.Project }),
			option{name: "--mem", set: func(a *Args, v string) error {
				n, err := parseSize(v)
				if err == nil {
					a.Mem = &n
				}
				return err
			}},
			option{name: "--peak", set: func(a *Args, v string) error {
				n, err := parseSize(v)
				if err == nil {
					a.Peak = &n
				}
				return err
			}},
			flagOpt("--exclusive", func(a *Args) *bool { return &a.Exclusive }),
			option{name: "--exclusive-lock", set: func(a *Args, v string) error {
				a.ExclusiveLock = append(a.ExclusiveLock, v)
				return nil
			}},
			option{name: "--headroom", set: func(a *Args, v string) error {
				f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil {
					return fmt.Errorf("invalid float value: '%s'", v)
				}
				a.Headroom = f
				return nil
			}},
			option{name: "--disk", set: func(a *Args, v string) error {
				d, err := parseDisk(v)
				if err == nil {
					a.Disk = append(a.Disk, d)
				}
				return err
			}},
			option{name: "--lock", set: func(a *Args, v string) error { a.Lock = append(a.Lock, v); return nil }},
			durationOpt("--expect", parseExpect, func(a *Args) **float64 { return &a.Expect }),
		)
		if action != "hold" {
			opts = append(opts, option{name: "--priority", set: func(a *Args, v string) error {
				if !contains(Priorities, v) {
					quoted := make([]string, len(Priorities))
					for i, p := range Priorities {
						quoted[i] = "'" + p + "'"
					}
					return fmt.Errorf("invalid choice: '%s' (choose from %s)", v, strings.Join(quoted, ", "))
				}
				a.Priority = v
				return nil
			}})
		}
		opts = append(opts, strOpt("--label", func(a *Args) *string { return &a.Label }))
		if action == "check" {
			opts = append(opts, strOpt("--hosts", func(a *Args) *string { return &a.Hosts }),
				flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
			break
		}
		required = append(required, "--label")
		opts = append(opts,
			durationOpt("--max-wait", parseDuration, func(a *Args) **float64 { return &a.MaxWait }),
			flagOpt("--reserve", func(a *Args) *bool { return &a.Reserve }),
			strOpt("--from-reservation", func(a *Args) *string { return &a.FromReservation }),
			unitOpt("--unit", func(a *Args) *string { return &a.Unit }),
		)
		if action == "hold" {
			opts = append(opts,
				intOpt("--pid", func(a *Args) **int { return &a.PID }),
				intOpt("--owner-pid", func(a *Args) **int { return &a.OwnerPID }),
				option{name: "--pidfile", set: func(a *Args, v string) error { a.Pidfile = &v; return nil }},
			)
		} else {
			opts = append(opts,
				flagOpt("--allow-archive", func(a *Args) *bool { return &a.AllowArchive }),
				flagOpt("--detach", func(a *Args) *bool { return &a.Detach }),
				strOpt("--managed-unit", func(a *Args) *string { return &a.ManagedUnit }),
				flagOpt("--shared-tmp", func(a *Args) *bool { return &a.SharedTmp }),
				flagOpt("--core-dumps", func(a *Args) *bool { return &a.CoreDumps }),
				strOpt("--notify-on-fail", func(a *Args) *string { return &a.NotifyOnFail }),
				flagOpt("--notify-signal", func(a *Args) *bool { return &a.NotifySignal }),
			)
		}
	case "status", "poll":
		opts = append(opts, flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "demote":
		opts = append(opts, option{name: "--headroom", set: func(a *Args, v string) error {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return fmt.Errorf("invalid float value: '%s'", v)
			}
			a.Headroom = f
			return nil
		}})
	case "phase":
		opts = append(opts,
			strOpt("--exclusive-lock", func(a *Args) *string { return &a.PhaseLock }),
			strOpt("--release", func(a *Args) *string { return &a.Release }))
	case "history":
		opts = append(opts,
			durationOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }),
			option{name: "--peaks", optional: true, set: func(a *Args, v string) error { a.Peaks = &v; return nil }},
			option{name: "--last", set: func(a *Args, v string) error {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil {
					return fmt.Errorf("invalid int value: '%s'", v)
				}
				a.Last = n
				return nil
			}})
	case "alerts":
		opts = append(opts,
			durationOpt("--since", parseDuration, func(a *Args) **float64 { return &a.Since }),
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "report":
		opts = append(opts,
			option{name: "--days", set: func(a *Args, v string) error {
				f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil {
					return fmt.Errorf("invalid float value: '%s'", v)
				}
				a.Days = f
				return nil
			}},
			option{name: "--by", set: func(a *Args, v string) error {
				if v != "label" && v != "as" && v != "repo" {
					return fmt.Errorf("invalid choice: '%s' (choose from 'label', 'as', 'repo')", v)
				}
				a.By = v
				return nil
			}},
			option{name: "--top", set: func(a *Args, v string) error {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil {
					return fmt.Errorf("invalid int value: '%s'", v)
				}
				a.Top = n
				return nil
			}},
			flagOpt("--json", func(a *Args) *bool { return &a.JSON }))
	case "send":
		opts = append(opts, strOpt("--to", func(a *Args) *string { return &a.To }))
		required = append(required, "--to")
	case "inbox":
		opts = append(opts,
			durationOpt("--wait", parseDuration, func(a *Args) **float64 { return &a.Wait }),
			flagOpt("--all", func(a *Args) *bool { return &a.All }))
	case "lock":
		opts = append(opts,
			strOpt("--reason", func(a *Args) *string { return &a.Reason }),
			intOpt("--pid", func(a *Args) **int { return &a.PID }),
			durationOpt("--ttl", parseDuration, func(a *Args) **float64 { return &a.TTL }))
		required = append(required, "--reason")
	case "unlock":
		opts = append(opts, flagOpt("--force", func(a *Args) *bool { return &a.Force }))
	}
	return opts, required
}

func looksLikeOption(arg string) bool {
	return strings.HasPrefix(arg, "-") && len(arg) > 1 && !negativeNumber.MatchString(arg)
}

// parseArgs is the argparse surface of the Python CLI. A *usageError means
// exit 2; errHelp means the help was printed.
var errHelp = errors.New("help")

func parseArgs(argv []string) (*Args, error) {
	a := &Args{Last: 10, Days: 30, By: "label", Top: 30}
	i := 0
	for ; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--as" {
			if i+1 >= len(argv) || looksLikeOption(argv[i+1]) {
				return nil, &usageError{"agent-coord", "argument --as: expected one argument"}
			}
			i++
			a.Agent = argv[i]
		} else if strings.HasPrefix(arg, "--as=") {
			a.Agent = arg[len("--as="):]
		} else if arg == "-h" || arg == "--help" {
			return nil, errHelp
		} else if looksLikeOption(arg) {
			return nil, &usageError{"agent-coord", "unrecognized arguments: " + strings.Join(argv[i:], " ")}
		} else {
			break
		}
	}
	if i >= len(argv) {
		return nil, &usageError{"agent-coord", "the following arguments are required: action"}
	}
	a.Action = argv[i]
	if !contains(subcommands, a.Action) {
		quoted := make([]string, len(subcommands))
		for j, s := range subcommands {
			quoted[j] = "'" + s + "'"
		}
		return nil, &usageError{"agent-coord", fmt.Sprintf("argument action: invalid choice: '%s' (choose from %s)",
			a.Action, strings.Join(quoted, ", "))}
	}
	prog := "agent-coord " + a.Action
	opts, required := optionsFor(a.Action)
	seen := map[string]bool{}
	var positionals, extras []string
	rest := argv[i+1:]
	for j := 0; j < len(rest); j++ {
		arg := rest[j]
		if arg == "--" {
			if a.Action == "run" {
				a.Command = append([]string{}, rest[j+1:]...)
			} else {
				positionals = append(positionals, rest[j+1:]...)
			}
			break
		}
		if !looksLikeOption(arg) {
			if a.Action == "run" {
				a.Command = append([]string{}, rest[j:]...)
				break
			}
			positionals = append(positionals, arg)
			continue
		}
		if arg == "-h" || arg == "--help" {
			return nil, errHelp
		}
		name, value, hasValue := strings.Cut(arg, "=")
		var spec *option
		for k := range opts {
			if opts[k].name == name {
				spec = &opts[k]
			}
		}
		if spec == nil {
			extras = append(extras, arg)
			continue
		}
		seen[name] = true
		switch {
		case spec.flag:
			if hasValue {
				return nil, &usageError{prog, fmt.Sprintf("argument %s: ignored explicit argument '%s'", name, value)}
			}
		case spec.optional:
			if !hasValue {
				if j+1 < len(rest) && !looksLikeOption(rest[j+1]) && rest[j+1] != "--" {
					j++
					value = rest[j]
				}
			}
		default:
			if !hasValue {
				if j+1 >= len(rest) || looksLikeOption(rest[j+1]) || rest[j+1] == "--" {
					return nil, &usageError{prog, fmt.Sprintf("argument %s: expected one argument", name)}
				}
				j++
				value = rest[j]
			}
		}
		if err := spec.set(a, value); err != nil {
			return nil, &usageError{prog, fmt.Sprintf("argument %s: %v", name, err)}
		}
	}
	// Positionals.
	var missing []string
	take := func(dest *string, name string, needed bool) {
		if len(positionals) > 0 {
			*dest, positionals = positionals[0], positionals[1:]
		} else if needed {
			missing = append(missing, name)
		}
	}
	switch a.Action {
	case "poll", "release", "demote":
		take(&a.ID, "id", true)
	case "phase":
		take(&a.ID, "id", false)
	case "lock", "unlock":
		take(&a.Name, "name", true)
	case "service":
		take(&a.ServiceAction, "service_action", true)
		if a.ServiceAction != "" && !contains([]string{"install", "uninstall", "start", "stop", "restart", "status"}, a.ServiceAction) {
			return nil, &usageError{prog, fmt.Sprintf("argument service_action: invalid choice: '%s' (choose from 'install', 'uninstall', 'start', 'stop', 'restart', 'status')", a.ServiceAction)}
		}
	case "send":
		if len(positionals) == 0 {
			missing = append(missing, "text")
		}
		a.Text, positionals = positionals, nil
	}
	for _, name := range required {
		if !seen[name] {
			missing = append([]string{name}, missing...)
		}
	}
	if a.Action == "phase" {
		if a.PhaseLock != "" && seen["--release"] {
			return nil, &usageError{prog, "argument --release: not allowed with argument --exclusive-lock"}
		}
		if !seen["--exclusive-lock"] && !seen["--release"] {
			return nil, &usageError{prog, "one of the arguments --exclusive-lock --release is required"}
		}
	}
	if len(missing) > 0 {
		return nil, &usageError{prog, "the following arguments are required: " + strings.Join(missing, ", ")}
	}
	extras = append(extras, positionals...)
	if len(extras) > 0 {
		return nil, &usageError{"agent-coord", "unrecognized arguments: " + strings.Join(extras, " ")}
	}
	return a, nil
}

// validate is main()'s checks after parsing; it fills in defaults.
func validate(a *Args) error {
	perr := func(msg string) error { return &usageError{"agent-coord", msg} }
	isLease := a.Action == "run" || a.Action == "hold" || a.Action == "check"
	if a.Action == "hold" && a.OwnerPID != nil {
		if a.PID == nil || a.Pidfile != nil || a.Unit != "" {
			return perr("watchers require --pid and cannot follow --pidfile or --unit")
		}
		if a.Cores != nil || a.Mem != nil || a.IO || a.Exclusive || len(a.Lock) > 0 ||
			len(a.ExclusiveLock) > 0 || len(a.Disk) > 0 || a.Headroom != 0 || a.MaxWait != nil || a.Reserve {
			return perr("watchers do not take compute lease options")
		}
	} else if isLease {
		if !a.IO && (a.Cores == nil || a.Mem == nil) {
			return perr("--cores and --mem are required without --io")
		}
		if a.Cores == nil {
			a.Cores = ptr(1.0)
		}
		if a.Mem == nil {
			a.Mem = ptr(IODefaultMem)
		}
	}
	if a.MaxCores != nil && (a.Action == "hold" || a.IO || a.Exclusive || len(a.ExclusiveLock) > 0 ||
		a.Headroom != 0 || a.Reserve || a.FromReservation != "") {
		return perr("--cores MIN:MAX is for ordinary run leases; timing runs (--exclusive, " +
			"--exclusive-lock, --headroom), --io, --reserve, --from-reservation and hold take a fixed --cores")
	}
	if a.Agent == "" {
		a.Agent = defaultAgent()
	}
	if isLease && a.OwnerPID == nil {
		// The repository is what fair shares go by (for hold, the held
		// process's, where readable); a --project name counts on its own
		// only when the service's config lists it.
		dir := cwd()
		if a.Action == "hold" && a.PID != nil {
			if held := processCwd(*a.PID); held != "" {
				dir = held
			}
		}
		a.Repo = gitRepo(dir)
		if a.Project == "" {
			a.Project = a.Repo
		}
	}
	if a.Exclusive && len(a.ExclusiveLock) > 0 {
		return perr("--exclusive already excludes everything; drop --exclusive-lock")
	}
	if a.Reserve && a.IO {
		return perr("--reserve counts cores in full; drop --io")
	}
	if a.Reserve && a.Expect == nil {
		return perr("--reserve needs --expect (reserved leases never learn a run time)")
	}
	if a.Action == "hold" && !((a.PID != nil && *a.PID != 0) || (a.Pidfile != nil && *a.Pidfile != "") || a.Unit != "") {
		return perr("hold requires --pid, --pidfile or --unit")
	}
	if a.Action == "run" && a.Detach != (a.Unit != "") {
		return perr("run --detach and --unit NAME must be used together")
	}
	return nil
}

// run is the CLI: it returns the process's exit code.
func run(argv []string) int {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		fmt.Fprint(stdout, helpText)
		return 0
	}
	a, err := parseArgs(argv)
	if err == nil {
		err = validate(a)
	}
	if err == nil {
		err = dispatch(a)
	}
	return exitCode(err)
}

func exitCode(err error) int {
	var usage *usageError
	var exit *exitError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errHelp):
		fmt.Fprint(stdout, helpText)
		return 0
	case errors.As(err, &usage):
		fmt.Fprintf(stderr, "usage: %s ...\n%s: error: %s\n", usage.prog, usage.prog, usage.msg)
		return 2
	case errors.As(err, &exit):
		if exit.msg != "" {
			fmt.Fprintln(stderr, exit.msg)
		}
		return exit.code
	}
	fmt.Fprintf(stderr, "agent-coord: %v\n", err)
	return 1
}

// codeError carries a command's exit code without a message.
type codeError int

func (c codeError) Error() string { return fmt.Sprintf("exit %d", int(c)) }

func dispatch(a *Args) error {
	var code int
	var err error
	switch a.Action {
	case "serve":
		err = serve("", "", Options{})
	case "run":
		code, err = cmdRun(a)
	case "hold":
		err = cmdHold(a)
	case "check":
		code, err = cmdCheck(a)
	case "status":
		err = cmdStatus(a)
	case "history":
		err = cmdHistory(a)
	case "alerts":
		err = cmdAlerts(a)
	case "report":
		err = cmdReport(a)
	case "poll":
		code, err = cmdPoll(a)
	case "phase":
		err = cmdPhase(a)
	case "send":
		err = cmdSend(a)
	case "inbox":
		err = cmdInbox(a)
	case "agents":
		err = cmdAgents(a)
	case "release":
		_, err = request(map[string]any{"op": "release", "id": a.ID})
	case "demote":
		var r map[string]any
		if r, err = request(map[string]any{"op": "demote", "id": a.ID, "agent": a.Agent, "headroom": a.Headroom}); err == nil {
			out("%s: counts %s cores, keeps %s unclaimed", a.ID, gv(r["cores"]), gv(r["headroom"]))
		}
	case "lock":
		err = cmdLock(a)
	case "unlock":
		_, err = request(map[string]any{"op": "unlock", "agent": a.Agent, "name": a.Name, "force": a.Force})
	case "service":
		code, err = cmdService(a.ServiceAction)
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &exitError{code: code}
	}
	return nil
}

// ---------------------------------------------------------------- helpers

func cwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

// resolvePath is Path.resolve(): absolute, symlinks resolved where they exist.
func resolvePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// Resolve the longest existing prefix.
	dir, base := filepath.Split(abs)
	dir = filepath.Clean(dir)
	if dir == abs {
		return abs
	}
	return filepath.Join(resolvePath(dir), base)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilOr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func leaseRequest(a *Args, pid int) map[string]any {
	dir := cwd()
	disk := map[string]any{}
	for _, d := range a.Disk {
		disk[d.path] = d.size
	}
	repo := a.Repo
	if repo == "" {
		repo = gitRepo(dir)
	}
	return map[string]any{"op": "acquire", "agent": a.Agent, "cwd": dir, "pid": pid,
		"cores": a.cores(), "max_cores": nilOr(a.MaxCores), "mem": a.mem(), "label": a.Label, "io": a.IO,
		"exclusive": a.Exclusive, "locks": orEmpty(a.Lock),
		"exclusive_locks": orEmpty(a.ExclusiveLock), "headroom": a.Headroom,
		"expect": nilOr(a.Expect), "disk": disk, "reserve": a.Reserve,
		"priority": nilIfEmpty(a.Priority), "repo": repo, "project": nilIfEmpty(a.Project),
		"client": ClientVersion, "peak": nilOr(a.Peak),
		"from_reservation": nilIfEmpty(a.FromReservation)}
}

// warnSize prints a reply's sizing warning (--mem far above measured peaks).
func warnSize(reply map[string]any) {
	if w := str(reply["warning"]); truthy(reply["warning"]) {
		errln("agent-coord: warning: %s", w)
	}
}

// gv formats a decoded number like Python's "{:g}".
func gv(v any) string {
	f, ok := num(v)
	if !ok {
		return str(v)
	}
	return g(f)
}

func fv(v any) float64 { f, _ := num(v); return f }

func humanV(v any) string { return human(fv(v)) }

func localTime(seconds float64, layout string) string {
	sec, frac := math.Modf(seconds)
	return time.Unix(int64(sec), int64(frac*1e9)).Local().Format(layout)
}

// ---------------------------------------------------------------- commands

func cmdPoll(a *Args) (int, error) {
	result, err := request(map[string]any{"op": "poll", "id": a.ID})
	if err != nil {
		return 0, err
	}
	switch {
	case a.JSON:
		data, _ := marshal(result)
		out("%s", data)
	case truthy(result["restarting"]):
		out("restarting")
	default:
		out("%s", str(result["state"]))
	}
	if result["state"] == "gone" {
		return 1, nil
	}
	return 0, nil
}

func cmdPhase(a *Args) error {
	name := a.PhaseLock
	if name == "" {
		name = a.Release
	}
	reply, err := request(map[string]any{"op": "phase", "id": nilIfEmpty(a.ID), "pid": getpid(),
		"agent": a.Agent, "name": name, "release": a.Release != ""})
	if err != nil {
		return err
	}
	out("%s", str(reply["id"]))
	return nil
}

func checkRequest(a *Args) map[string]any {
	disk := map[string]any{}
	for _, d := range a.Disk {
		disk[mountOf(d.path)] = d.size
	}
	agent := a.Agent
	if agent == "" {
		agent = defaultAgent()
	}
	return map[string]any{"op": "check", "cores": a.cores(), "max_cores": nilOr(a.MaxCores), "mem": a.mem(), "io": a.IO,
		"exclusive": a.Exclusive, "locks": orEmpty(a.Lock),
		"exclusive_locks": orEmpty(a.ExclusiveLock), "headroom": a.Headroom,
		"agent": agent, "label": a.Label, "expect": nilOr(a.Expect), "disk": disk,
		"priority": nilIfEmpty(a.Priority), "peak": nilOr(a.Peak),
		"project": nilIfEmpty(a.Project), "repo": nilIfEmpty(a.Repo), "client": ClientVersion,
		"resizable": a.MaxCores != nil && hasScopesFn()}
}

func cmdCheck(a *Args) (int, error) {
	if a.Hosts != "" {
		return checkHosts(a)
	}
	reply, err := request(checkRequest(a))
	if err != nil {
		return 0, err
	}
	warnSize(reply)
	if a.JSON {
		data, _ := marshal(reply)
		out("%s", data)
	} else if cores, ok := num(reply["cores"]); truthy(reply["ok"]) && ok && a.MaxCores != nil {
		out("ok (%s cores)", g(cores))
	} else if truthy(reply["ok"]) {
		out("ok")
	} else {
		out("no: %s", str(reply["reason"]))
	}
	if truthy(reply["ok"]) {
		return 0, nil
	}
	return 1, nil
}

func cmdHold(a *Args) error {
	dir := cwd()
	if a.OwnerPID != nil {
		reply, err := request(map[string]any{"op": "watch", "agent": a.Agent, "cwd": dir,
			"pid": nilOr(a.PID), "owner_pid": *a.OwnerPID, "label": a.Label, "expect": nilOr(a.Expect)})
		if err != nil {
			return err
		}
		out("%s", str(reply["id"]))
		return nil
	}
	unit := ""
	if a.Unit != "" {
		var err error
		if unit, err = unitName(a.Unit); err != nil {
			return fail("agent-coord: %v", err)
		}
	}
	pidfile := ""
	if a.Pidfile != nil && *a.Pidfile != "" {
		pidfile = resolvePath(expandUser(*a.Pidfile))
	}
	if unit != "" && goos != "darwin" && goos != "linux" {
		return fail("agent-coord hold: use --pidfile on this platform")
	}
	candidates := []int{0, 0, 0}
	if unit != "" {
		candidates[0] = unitPID(unit)
	}
	if pidfile != "" {
		candidates[1] = readPidfile(pidfile)
	}
	if a.PID != nil {
		candidates[2] = *a.PID
	}
	pid := 0
	for _, p := range candidates {
		if p > 0 && alive(p) {
			pid = p
			break
		}
	}
	if pid == 0 && unit == "" && pidfile == "" {
		shown := "None"
		if a.PID != nil {
			shown = strconv.Itoa(*a.PID)
		}
		return fail("agent-coord hold: no process %s", shown)
	}
	req := leaseRequest(a, pid)
	req["running"] = true
	req["unit"] = nilIfEmpty(unit)
	req["pidfile"] = nilIfEmpty(pidfile)
	reply, err := request(req)
	if err != nil {
		return err
	}
	warnSize(reply)
	out("%s", str(reply["id"]))
	return nil
}

func cmdSend(a *Args) error {
	_, err := request(map[string]any{"op": "send", "agent": a.Agent, "cwd": cwd(), "to": a.To,
		"text": strings.Join(a.Text, " ")})
	return err
}

func cmdInbox(a *Args) error {
	wait := 0.0
	if a.Wait != nil {
		wait = *a.Wait
	}
	deadline := time.Now().Add(time.Duration(wait * float64(time.Second)))
	var messages []any
	for {
		reply, err := request(map[string]any{"op": "inbox", "agent": a.Agent, "cwd": cwd(), "all": a.All})
		if err != nil {
			return err
		}
		messages, _ = reply["messages"].([]any)
		if len(messages) > 0 || !time.Now().Before(deadline) {
			break
		}
		sleepFn(Poll)
	}
	for _, item := range messages {
		m, _ := item.(map[string]any)
		out("[%s] %s -> %s: %s", localTime(fv(m["time"]), "15:04"), str(m["from"]), str(m["to"]), str(m["text"]))
	}
	if len(messages) == 0 {
		out("no new messages")
	}
	return nil
}

func cmdAgents(_ *Args) error {
	reply, err := request(map[string]any{"op": "agents"})
	if err != nil {
		return err
	}
	agents, _ := reply["agents"].([]any)
	for _, item := range agents {
		x, _ := item.(map[string]any)
		ago := (nowFn() - numOr(x, "last_seen", 0)) / 60
		out("  %-32s seen %5.0f min ago  %s", str(x["name"]), ago, str(x["cwd"]))
	}
	return nil
}

func cmdLock(a *Args) error {
	var pid any
	if a.PID != nil {
		pid = *a.PID
	}
	_, err := request(map[string]any{"op": "lock", "agent": a.Agent, "cwd": cwd(), "name": a.Name,
		"reason": a.Reason, "pid": pid, "ttl": nilOr(a.TTL)})
	return err
}

func cmdStatus(a *Args) error {
	s, err := request(map[string]any{"op": "status"})
	if err != nil {
		return err
	}
	if a.JSON {
		out("%s", marshalIndent(s))
		return nil
	}
	now := nowFn()
	capacity, _ := s["capacity"].(map[string]any)
	free, _ := s["free"].(map[string]any)
	line := fmt.Sprintf("%s cores, %s for leases (%s kept back); free %.1f cores, %s",
		gv(capacity["cores"]), humanV(capacity["mem"]), humanV(capacity["reserve"]),
		fv(free["cores"]), humanV(free["mem"]))
	if load, ok := s["load"].([]any); ok && len(load) > 0 {
		parts := make([]string, len(load))
		for i, x := range load {
			parts[i] = fmt.Sprintf("%.1f", fv(x))
		}
		line += "; load " + strings.Join(parts, " ")
	}
	out("%s", line)
	if s["available"] != nil {
		out("memory actually available now: %s (leases need theirs plus %s of it)",
			humanV(s["available"]), humanV(capacity["reserve"]))
	}
	if m, ok := s["measured_mem"].(map[string]any); ok && len(m) > 0 {
		out("memory by measured use: leases use %s of %s reserved, may grow %s; free %s after that, the reserve and a %s margin (sizes may total %sx)",
			humanV(m["used"]), human(fv(capacity["mem"])-fv(free["mem"])), humanV(m["growth"]),
			humanV(m["free"]), humanV(m["margin"]), gv(m["overcommit"]))
	}
	type row struct {
		state string
		x     map[string]any
	}
	var rows []row
	leases, _ := s["leases"].([]any)
	queue, _ := s["queue"].([]any)
	for _, x := range leases {
		m, _ := x.(map[string]any)
		rows = append(rows, row{"held", m})
	}
	for _, x := range queue {
		m, _ := x.(map[string]any)
		rows = append(rows, row{"waiting", m})
	}
	for _, r := range rows {
		x := r.x
		start := fv(x["asked"])
		if has(x, "granted") {
			start = fv(x["granted"])
		}
		since := (now - start) / 60
		flag := ""
		if truthy(x["exclusive"]) {
			flag = " EXCLUSIVE"
		}
		if truthy(x["exclusive_locks"]) {
			flag += " EXCLUSIVE-ON " + strings.Join(strList(x["exclusive_locks"]), ",")
		}
		if truthy(x["headroom"]) {
			flag += fmt.Sprintf(" headroom %s cores", gv(x["headroom"]))
		}
		if truthy(x["reserve"]) {
			flag += " RESERVED"
		}
		if truthy(x["priority"]) {
			flag += " PRIORITY " + str(x["priority"])
		}
		if truthy(x["locks"]) {
			flag += " locks " + strings.Join(strList(x["locks"]), ",")
		}
		if disk, ok := x["disk"].(map[string]any); ok && len(disk) > 0 {
			var parts []string
			for _, m := range sortedKeys(disk) {
				parts = append(parts, m+":"+humanV(disk[m]))
			}
			flag += " disk " + strings.Join(parts, ",")
		}
		if unit := str(x["unit"]); unit != "" {
			flag += " unit " + unit
		} else if unit := str(x["run_unit"]); unit != "" {
			flag += " unit " + unit
		}
		var detail string
		if r.state == "waiting" {
			detail = str(x["reason"])
		} else if detail = str(x["overrun_reason"]); detail == "" {
			detail = str(x["backfill_reason"])
		}
		why := ""
		if detail != "" {
			why = " -- " + detail
		}
		cpu := fmt.Sprintf("%4s cores", gv(x["cores"]))
		if truthy(x["max_cores"]) {
			cpu = fmt.Sprintf("%4s of %s:%s cores", gv(x["cores"]), gv(x["min_cores"]), gv(x["max_cores"]))
			if r.state == "held" && !truthy(x["elastic"]) {
				if x["resize_kind"] == "fixed" {
					flag += " fixed: scope not resizable"
				} else {
					flag += " fixed at its start size (no systemd scope)"
				}
			}
			if truthy(x["shrunk"]) {
				flag += " SHRUNK (" + str(x["resize_note"]) + ")"
			} else if truthy(x["resize_note"]) && r.state == "held" {
				flag += " (" + str(x["resize_note"]) + ")"
			}
		}
		if truthy(x["holding_back"]) {
			flag += " HOLDS BACK project " + strings.Join(strList(x["holding_back"]), ", ") + " (fixed: never shrunk)"
		}
		mem := x["mem"]
		if v, ok := x["claimed_mem"]; ok {
			mem = v
		}
		if has(x, "mem_used") {
			flag += fmt.Sprintf(" using %s (peak %s)", humanV(x["mem_used"]), humanV(x["mem_peak"]))
		}
		if truthy(x["io"]) {
			flag += " io"
			cpu = gv(x["cores"]) + "-core cap"
			if r.state == "held" {
				cpu += fmt.Sprintf(", %s used", gv(x["measured_cores"]))
			}
		}
		if truthy(x["project"]) {
			flag += " [project " + str(x["project"]) + "]"
		}
		tracking := ""
		if has(x, "missing_since") {
			tracking = " restarting"
		}
		out("  %-6s %-7s %s %6s %5.0f min  %s: %s%s (pid %s)%s%s", str(x["id"]), r.state, cpu, humanV(mem),
			since, str(x["agent"]), str(x["label"]), flag, gv(x["pid"]), tracking, why)
		if warnings, ok := x["exclusive_warnings"].(map[string]any); ok {
			keys := sortedKeys(warnings)
			sort.SliceStable(keys, func(i, j int) bool { return keys[i] == "overrun" && keys[j] != "overrun" })
			for _, k := range keys {
				out("    warning: %s", str(warnings[k]))
			}
		}
	}
	if alerts, _ := s["alerts"].([]any); len(alerts) > 0 {
		out("alerts:")
		for _, item := range alerts {
			al, _ := item.(map[string]any)
			out("  %s", alertLine(al, now))
		}
	}
	projects, _ := s["projects"].([]any)
	warned := false
	for _, item := range projects {
		p, _ := item.(map[string]any)
		warned = warned || truthy(p["warning"])
	}
	if len(projects) > 1 || warned {
		out("projects (active; fair share = cores x weight / active weights; applies to elastic leases):")
		for _, item := range projects {
			p, _ := item.(map[string]any)
			line := fmt.Sprintf("  %-24s weight %s  share %.1f  holds %s  waiting %s", str(p["name"]), gv(p["weight"]),
				fv(p["share"]), gv(p["held"]), gv(p["waiting"]))
			if truthy(p["waiting"]) {
				line += fmt.Sprintf(" (%s cores)", gv(p["waiting_cores"]))
			}
			if truthy(p["warning"]) {
				line += "  WARNING: " + str(p["warning"])
			}
			out("%s", line)
		}
	}
	for _, e := range strList(s["config_errors"]) {
		out("config: %s", e)
	}
	if has(s, "busy_cores") {
		out("cores busy now (measured): %s of %s; CPU admission uses this; memory admission uses lease sizes, or measured use plus growth allowances when those do not fit",
			gv(s["busy_cores"]), gv(capacity["cores"]))
	}
	if truthy(s["unleased_cores"]) {
		out("  other  running %4s cores                   work not leased through agent-coord (measured)",
			gv(s["unleased_cores"]))
	}
	if locks, ok := s["locks"].(map[string]any); ok {
		for _, name := range sortedKeys(locks) {
			lock, _ := locks[name].(map[string]any)
			since := (now - numOr(lock, "since", 0)) / 60
			until := ""
			if truthy(lock["expires"]) {
				until = fmt.Sprintf(", expires in %.0f min", (fv(lock["expires"])-now)/60)
			}
			out("  lock   %-22s %5.0f min  %s: %s%s", name, since, str(lock["agent"]), str(lock["reason"]), until)
		}
	}
	if disks, ok := s["disks"].(map[string]any); ok {
		for _, mount := range sortedKeys(disks) {
			d, _ := disks[mount].(map[string]any)
			out("  disk   %-22s %s free, %s reserved", mount, humanV(d["free"]), humanV(d["reserved"]))
		}
	}
	watchers, _ := s["watchers"].([]any)
	for _, item := range watchers {
		w, _ := item.(map[string]any)
		remaining := math.Max(0, fv(w["expires"])-now)
		expiry := fmt.Sprintf("expires in %.0fs", remaining)
		if has(w, "kill_after") {
			expiry = "reaping"
		}
		out("  %-6s watch   %s: %s (pid %s, owner pid %s, %s)", str(w["id"]), str(w["agent"]), str(w["label"]),
			gv(w["pid"]), gv(w["owner_pid"]), expiry)
	}
	vms, _ := s["vms"].([]any)
	for _, item := range vms {
		vm, _ := item.(map[string]any)
		name := str(vm["name"])
		if name == "" {
			name = "qemu"
		}
		out("  vm     running %4s cores %6s            %s (pid %s, measured)", gv(vm["cores"]), humanV(vm["mem"]),
			name, gv(vm["pid"]))
	}
	if len(rows) == 0 && len(vms) == 0 && len(watchers) == 0 {
		out("  nothing held")
	}
	return nil
}

func cmdHistory(a *Args) error {
	now := nowFn()
	if a.Peaks != nil {
		since := 30 * 24 * 3600.0
		if a.Since != nil {
			since = *a.Since
		}
		found := peaks(readHistoryFn(now-since, ""), *a.Peaks, a.Last)
		if a.JSON {
			out("%s", marshalIndent(found))
			return nil
		}
		labels := make([]string, 0, len(found))
		for label := range found {
			labels = append(labels, label)
		}
		sort.Strings(labels)
		for _, label := range labels {
			p := found[label]
			cores, scope := "", ""
			if v, ok := p["cores_peak_max"]; ok {
				cores = fmt.Sprintf(", %s cores", gv(v))
			}
			if v, ok := p["mem_peak_scope_max"]; ok {
				scope = fmt.Sprintf(" (scope %s with cache)", humanV(v))
			}
			out("%s: %s run(s), peak %s%s%s; asked %s; suggest --mem %s", label, gv(p["runs"]),
				humanV(p["mem_peak_max"]), scope, cores, humanV(p["mem_asked_last"]), humanV(p["suggest_mem"]))
		}
		if len(found) == 0 {
			out("no measured runs for that label prefix")
		}
		return nil
	}
	since := 24 * 3600.0
	if a.Since != nil {
		since = *a.Since
	}
	events := readHistoryFn(now-since, "")
	if a.JSON {
		for _, e := range events {
			data, _ := marshal(e)
			out("%s", data)
		}
		return nil
	}
	for _, e := range events {
		stamp := localTime(fv(e["time"]), "01-02 15:04:05")
		if e["event"] == "alert" || e["event"] == "alert-cleared" {
			out("%s %s %s", stamp, str(e["event"]), alertLine(e, 0))
			continue
		}
		if e["event"] == "command-memory-limit" {
			out("%s %s %s: %s %s", stamp, str(e["event"]), str(e["agent"]), str(e["scope"]),
				rssOverLimit(fv(e["mem_peak"]), fv(e["mem_limit"])))
			continue
		}
		flag := ""
		switch e["exclusive"] {
		case "machine":
			flag = " EXCLUSIVE"
		case "lock":
			flag = " EXCLUSIVE-ON " + strings.Join(strList(e["exclusive_locks"]), ",")
		}
		if truthy(e["locks"]) {
			flag += " locks " + strings.Join(strList(e["locks"]), ",")
		}
		if truthy(e["io"]) {
			flag += " io"
		}
		if truthy(e["reserve"]) {
			flag += " reserved"
		}
		if truthy(e["priority"]) {
			flag += " priority " + str(e["priority"])
		}
		if truthy(e["max_cores"]) {
			flag += fmt.Sprintf(" %s:%s", gv(e["min_cores"]), gv(e["max_cores"]))
		}
		if truthy(e["project"]) {
			flag += " [project " + str(e["project"]) + "]"
		}
		var times []string
		for _, key := range []string{"wait", "waited", "run"} {
			if v, ok := e[key]; ok {
				name := key
				if key == "waited" {
					name = "wait"
				}
				times = append(times, name+" "+minutes(v))
			}
		}
		if v, ok := e["code"]; ok {
			times = append(times, "exit "+gv(v))
		}
		if e["event"] == "resized" {
			times = append(times, fmt.Sprintf("%s->%s cores", gv(e["from"]), gv(e["cores"])))
		}
		if has(e, "mem_peak") || has(e, "cores_peak") {
			var peak []string
			if v, ok := e["mem_peak"]; ok {
				peak = append(peak, humanV(v))
			}
			if v, ok := e["cores_peak"]; ok {
				peak = append(peak, gv(v)+" cores")
			}
			times = append(times, "peak "+strings.Join(peak, ", "))
		}
		if has(e, "exclusive_seconds") {
			for _, key := range []string{"exclusive", "observed", "active"} {
				times = append(times, key+" "+minutes(e[key+"_seconds"]))
			}
		}
		detail := str(e["reason"])
		if detail == "" {
			detail = str(e["why"])
		}
		if detail == "" {
			detail = str(e["backfill_reason"])
		}
		if resource, ok := e["resource"]; ok {
			var parts []string
			for _, x := range []string{str(resource), detail} {
				if x != "" {
					parts = append(parts, x)
				}
			}
			detail = strings.Join(parts, " ")
		}
		line := fmt.Sprintf("%s %-9s %-6s %4sc %6s %s: %s%s", stamp, str(e["event"]), str(e["id"]),
			gv(e["cores"]), humanV(e["mem"]), str(e["agent"]), str(e["label"]), flag)
		if len(times) > 0 {
			line += " [" + strings.Join(times, ", ") + "]"
		}
		if detail != "" {
			line += " -- " + detail
		}
		out("%s", line)
	}
	if len(events) == 0 {
		out("no events in that time")
	}
	return nil
}

// alertLine is one alert (active, or an alert event): kind, subject, for how
// long (when now is given) and detail.
func alertLine(e map[string]any, now float64) string {
	line := str(e["kind"]) + " " + str(e["subject"])
	if now > 0 && has(e, "since") {
		line += fmt.Sprintf(" (%.0f min)", (now-fv(e["since"]))/60)
	}
	if detail := str(e["detail"]); detail != "" {
		line += " -- " + detail
	}
	return line
}

// cmdAlerts lists the alert events (raised and cleared) in the history.
func cmdAlerts(a *Args) error {
	since := 24 * 3600.0
	if a.Since != nil {
		since = *a.Since
	}
	events := []map[string]any{}
	for _, e := range readHistoryFn(nowFn()-since, "") {
		if e["event"] == "alert" || e["event"] == "alert-cleared" {
			events = append(events, e)
		}
	}
	for _, e := range events {
		if a.JSON {
			data, _ := marshal(e)
			out("%s", data)
			continue
		}
		event := "raised"
		if e["event"] == "alert-cleared" {
			event = "cleared"
		}
		out("%s %-7s %s", localTime(fv(e["time"]), "01-02 15:04:05"), event, alertLine(e, 0))
	}
	if len(events) == 0 && !a.JSON {
		out("no alerts in that time")
	}
	return nil
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func cmdReport(a *Args) error {
	since := nowFn() - a.Days*86400
	records := readJobsFn(since, "")
	seen := map[string]bool{}
	for _, r := range records {
		seen[str(r["id"])] = true
	}
	// Leases that ended before job telemetry: rebuilt from the history.
	for _, r := range jobsFromHistory(readHistoryFn(since, "")) {
		if !seen[str(r["id"])] {
			records = append(records, r)
		}
	}
	rows := summarizeJobs(records, a.By)
	if a.Top > 0 && len(rows) > a.Top {
		rows = rows[:a.Top]
	}
	if a.JSON {
		if rows == nil {
			rows = []map[string]any{}
		}
		out("%s", marshalIndent(map[string]any{"days": a.Days, "by": a.By, "jobs": len(records), "groups": rows}))
		return nil
	}
	if len(rows) == 0 {
		out("no ended leases in that time")
		return nil
	}
	numFmt := func(v any, format string) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf(format, fv(v))
	}
	gib := func(v any) string {
		if v == nil {
			return "-"
		}
		return fmt.Sprintf("%.1f", fv(v)/float64(GiB))
	}
	totalWait, totalRun := 0.0, 0.0
	for _, r := range records {
		totalWait += numOr(r, "w", 0)
		totalRun += numOr(r, "r", 0)
	}
	out("%d jobs in %s days: %.1f h queued, %.1f h running", len(records), g(a.Days), totalWait/3600, totalRun/3600)
	out("%-28s %5s %7s %6s %7s  %20s  %18s %4s %9s %4s  SUGGEST", strings.ToUpper(a.By), "JOBS", "WAIT_H",
		"AVG_W", "AVG_RUN", "CORES req/avg/p90pk", "MEM_G req/p95/max", "OOM", "SIG", "EFF")
	for _, row := range rows {
		cores := fmt.Sprintf("%.1f/%s/%s", fv(row["cores_req_avg"]), numFmt(row["cores_used_avg"], "%.1f"),
			numFmt(row["cores_peak_p90"], "%.1f"))
		mem := fmt.Sprintf("%s/%s/%s", gib(row["mem_req_avg"]), gib(row["mem_peak_p95"]), gib(row["mem_peak_max"]))
		signals, _ := row["signals"].(map[string]any)
		var sigParts []string
		for _, k := range sortedKeys(signals) {
			sigParts = append(sigParts, k+gv(signals[k]))
		}
		sig := strings.Join(sigParts, ",")
		if sig == "" {
			sig = "-"
		}
		var suggest []string
		if v, ok := row["suggest_cores"]; ok {
			suggest = append(suggest, "--cores "+gv(v))
		}
		if v, ok := row["suggest_mem"]; ok {
			suggest = append(suggest, "--mem "+g(roundUp(fv(v)/float64(GiB), 0.5))+"G")
		}
		oom := gv(row["oom_kills"])
		if !truthy(row["oom_kills"]) {
			oom = gv(row["killed"])
		}
		out("%-28s %5s %7.1f %5.1fm %6.1fm  %20s  %18s %4s %9s %4s  %s", truncateRunes(str(row["group"]), 28),
			gv(row["jobs"]), fv(row["wait_total_s"])/3600, fv(row["wait_avg_s"])/60, fv(row["run_avg_s"])/60,
			cores, mem, oom, truncateRunes(sig, 9), numFmt(row["efficiency"], "%.2f"), strings.Join(suggest, " "))
	}
	out("%s", "AVG_W/AVG_RUN per job; cores: requested / average used (cgroup CPU time over run time) / 90th "+
		"percentile of peak; memory: requested / 95th percentile / largest measured peak (GiB); "+
		"EFF: CPU time used over cores reserved x run time (peak over request without cgroup data); "+
		"SUGGEST: p90 peak cores + 15%, p95 memory peak x 1.25 (at least largest + 15%).")
	longestWaits(records, 5)
	return nil
}

// longestWaits prints the n jobs that waited longest and what held them up.
func longestWaits(records []map[string]any, n int) {
	waited := []map[string]any{}
	for _, r := range records {
		if numOr(r, "w", 0) >= 60 {
			waited = append(waited, r)
		}
	}
	if len(waited) == 0 {
		return
	}
	sort.SliceStable(waited, func(i, j int) bool { return numOr(waited[i], "w", 0) > numOr(waited[j], "w", 0) })
	if len(waited) > n {
		waited = waited[:n]
	}
	out("")
	out("LONGEST WAITS")
	for _, r := range waited {
		why := str(r["wk"])
		if wq, ok := r["wq"].(map[string]any); ok {
			parts := []string{}
			for _, k := range sortedKeys(wq) {
				parts = append(parts, fmt.Sprintf("%s %.0fm", k, fv(wq[k])/60))
			}
			why = strings.Join(parts, ", ")
		}
		if why == "" || why == "None" {
			why = "-"
		}
		out("  %6.1fm  %-8s %-28s %-16s %s", numOr(r, "w", 0)/60, str(r["id"]), truncateRunes(str(r["lb"]), 28),
			truncateRunes(str(r["as"]), 16), why)
	}
}
