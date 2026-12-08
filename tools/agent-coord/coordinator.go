package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// runKey keys learned run samples: one agent's runs of a label, or (Any)
// every agent's.
type runKey struct {
	Agent string
	Any   bool
	Label string
	Repo  string // a project's runs across its labels (CPU only)
}

func agentKey(agent, label string) runKey { return runKey{Agent: agent, Label: label} }
func anyKey(label string) runKey          { return runKey{Any: true, Label: label} }
func projectKey(project string) runKey    { return runKey{Any: true, Repo: project} }

// telemetry is what a lease's job record gathers while it runs.
type telemetry struct {
	Groups map[string]map[string]int64
	Peak   float64
	CPU    *float64
	CPU0   *float64    // the tree's CPU time at the last sample (without cgroups)
	Window *[2]float64 // (mono, cpu) at the window's start
	GPU    *[4]float64 // samples, utilization sum, peak utilization, peak memory
}

type cpuSample struct {
	At   float64
	Secs map[string]float64
}

type memStep struct {
	Peak int64
	At   float64
}

type pendingJob struct {
	Record map[string]any
	Path   string
}

type lowKey struct{ ID, Resource string }

// Coordinator holds all state, guarded by one lock; saved to the state file
// on every change.
type Coordinator struct {
	mu sync.Mutex

	stateFile, historyFile, jobsDir, tmpRoot string

	measure      func() Sample
	capacity     func() (float64, int64)
	footprint    func(pid int) int64
	cpuSeconds   func(pid int) (float64, bool)
	treePIDs     func(pid int) []int
	scopeMemory  func(pid int) (int64, *int64, bool)
	gpuSample    func() (float64, bool)
	commandGuard CommandGuard
	leaseCgroups func(pid int, managed bool) map[string]bool
	cgroupStats  func(group string) map[string]int64
	gpuStats     func() (float64, int64, bool)
	diskFree     func(mount string) int64
	walks        *walkCache // shares one tree walk per lease per tick (real hooks only)
	realTrees    bool       // treePIDs is the platform's: Tick may use walks for it

	// Process hooks (tests replace them).
	alive         func(pid int) bool
	processStart  func(pid int) string
	signalProcess func(pid int, start string, sig os.Signal, scope string)
	unitPID       func(name string) int
	readPidfile   func(path string) int
	mountOf       func(path string) string
	privateTmp    func(leaseID, root string) string
	loadAverage   func() []float64
	now           func() float64
	mono          func() float64
	stderr        func(format string, args ...any)

	measuredMem   bool
	learnedCPU    bool
	cpuOvercommit float64
	warmupOnce    bool
	jobTelemetry  bool
	watchers      bool // watcher registration (Linux)

	State *State
	saved []byte

	vms       []VM
	busy      float64 // cores busy host-wide (smoothed)
	available *int64  // memory available, as last measured
	cpuPSI    *float64

	tel        map[string]*telemetry
	telGroups  map[string]map[string]bool
	telFoundAt map[string]float64
	gpuAt      float64

	pending   []pendingJob
	jobsMonth string

	samples      map[runKey][]float64 // nil until loaded (learned.go)
	peakSamples  map[runKey][]int64
	coresSamples map[runKey][]float64
	lastRun      map[runKey]float64 // time of each key's newest run
	learnedFile  string             // the saved summary (learned.json)
	learnedTo    float64            // newest history event folded in
	learnedDirty bool
	learnedAt    time.Time // last saved

	memUse    map[string]int64
	memPeak   map[string]int64
	memStep   map[string]memStep
	scopePeak map[string]int64
	coresPeak map[string]float64
	peakCPU   *cpuSample
	peakOwn   map[string]float64

	footprints map[int]int64 // per admission pass
	side       sideFiles     // messages.jsonl and agents.json (sidefiles.go)
	staleAt    float64       // last forgetStale
	// Real hooks only: each pid's footprint as the last tick (or the first
	// pass to need it) read it, so admission after every request reuses the
	// tick's reading instead of re-reading /proc for every leased process.
	measured map[int]stampedFootprint

	cpuSample     *cpuSample
	measuredCores map[string]float64
	ownCores      map[string]float64
	trees         map[string]map[int]bool
	lowSince      map[lowKey]float64

	trackAt           float64
	exclusiveSampleAt float64

	// Alerts (alerts.go): the last lease start, since when requests have
	// waited on a mostly idle machine, and each lease's last CPU activity.
	lastStart      float64
	idleQueueSince *float64
	stall          map[string]stallMark

	// Elastic leases (elastic.go): the configuration, per-lease uncapped
	// CPU use over the last sample and its smoothed size, idle marks, and
	// scope resizes (resize: unit name, cores -> success; with resizeAsync
	// the calls run on the worker, never under the lock).
	config       *ElasticConfig
	configFile   string
	configMtime  time.Time
	configLoaded bool
	rawCores     map[string]float64
	sizeAvg      map[string]float64
	idle         map[string]idleMark
	resize       func(scope string, cores float64) bool
	resizeAsync  bool
	resizes      map[string]*resizeEntry
	resizeJobs   []resizeJob
	resizeWake   chan struct{}

	// Test hooks: when set and they answer ok, they replace the method.
	hooks struct {
		admit         func() (changed, ok bool)
		mayPass       func(req *Lease) (allowed, ok bool)
		projection    func(head *Lease) (start *float64, ending []*Lease, ok bool)
		exclusiveIdle func(x *Lease, resource string, now float64) (idle, ok bool)
		post          func(sender, to, text string) (swallow bool)
	}
}

func wallClock() float64 { return float64(time.Now().UnixNano()) / 1e9 }

var monoStart = time.Now()

func monoClock() float64 { return time.Since(monoStart).Seconds() + 1e6 }

func newCoordinator(stateFile string, o Options) *Coordinator {
	c := &Coordinator{
		stateFile: stateFile, historyFile: o.HistoryFile, jobsDir: o.JobsDir, tmpRoot: o.TmpRoot,
		measure: o.Measure, capacity: o.Capacity, footprint: o.Footprint, cpuSeconds: o.CPUSeconds,
		treePIDs: o.TreePIDs, scopeMemory: o.ScopeMemory, gpuSample: o.GPUSample,
		commandGuard: o.CommandGuard, leaseCgroups: o.LeaseCgroups, cgroupStats: o.CgroupStats,
		gpuStats: o.GPUStats, diskFree: o.DiskFree, now: o.Now, mono: o.Mono,
		measuredMem: MeasuredMem, learnedCPU: LearnedCPU, cpuOvercommit: CPUOvercommit,
		warmupOnce: WarmupOnce, jobTelemetry: JobTelemetry, watchers: linux,
		alive: alive, processStart: processStart, signalProcess: signalProcess,
		unitPID: unitPID, readPidfile: readPidfile, mountOf: mountOf, privateTmp: privateTmp,
		loadAverage: loadAverage,
		stderr:      func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
		tel:         map[string]*telemetry{}, telGroups: map[string]map[string]bool{},
		telFoundAt: map[string]float64{}, gpuAt: math.Inf(-1),
		memUse: map[string]int64{}, memPeak: map[string]int64{}, memStep: map[string]memStep{},
		scopePeak: map[string]int64{}, coresPeak: map[string]float64{}, peakOwn: map[string]float64{},
		measuredCores: map[string]float64{}, ownCores: map[string]float64{},
		trees: map[string]map[int]bool{}, lowSince: map[lowKey]float64{},
		trackAt: math.Inf(-1), exclusiveSampleAt: math.Inf(-1), stall: map[string]stallMark{},
		peakSamples: map[runKey][]int64{}, coresSamples: map[runKey][]float64{},
		config: DefaultElasticConfig(), configFile: o.ConfigFile,
		rawCores: map[string]float64{}, sizeAvg: map[string]float64{}, idle: map[string]idleMark{},
		resize: o.Resize, resizeAsync: o.ResizeAsync, resizes: map[string]*resizeEntry{},
		resizeWake: make(chan struct{}, 1),
	}
	if c.resize == nil {
		c.resize = func(string, float64) bool { return false } // no scope can be resized
	}
	c.reloadConfig()
	if o.MeasuredMem != nil {
		c.measuredMem = *o.MeasuredMem
	}
	if o.LearnedCPU != nil {
		c.learnedCPU = *o.LearnedCPU
	}
	if o.CPUOvercommit != nil {
		c.cpuOvercommit = math.Max(1, *o.CPUOvercommit)
	}
	if o.WarmupOnce != nil {
		c.warmupOnce = *o.WarmupOnce
	}
	if o.JobTelemetry != nil {
		c.jobTelemetry = *o.JobTelemetry
	}
	dir := filepath.Dir(stateFile)
	if c.historyFile == "" {
		c.historyFile = filepath.Join(dir, filepath.Base(HistoryFile))
	}
	if c.jobsDir == "" {
		c.jobsDir = filepath.Join(dir, "jobs")
	}
	if c.tmpRoot == "" {
		// Only the shared service's state uses the shared temp root: a
		// trial instance (or a test) never sweeps the live jobs' directories.
		if stateFile == defaultStateFile {
			c.tmpRoot = TmpRoot
		} else {
			c.tmpRoot = filepath.Join(dir, "tmp")
		}
	}
	if c.measure == nil {
		c.measure = func() Sample { return measure(1.0) }
	}
	if c.capacity == nil {
		c.capacity = capacity
	}
	// One tick reads each lease's tree for CPU, memory, its run scopes and
	// nested leases: walk it once and share the walk (a walk reads every
	// thread's children file, and on macOS the whole process table).
	c.walks = &walkCache{walk: treePIDs}
	if c.footprint == nil {
		c.measured = map[int]stampedFootprint{}
		c.footprint = func(pid int) int64 {
			v := footprintPIDs(c.walks.tree(pid))
			now := time.Now()
			c.walks.mu.Lock()
			for p, m := range c.measured {
				if now.Sub(m.at).Seconds() >= FootprintReuse {
					delete(c.measured, p)
				}
			}
			c.measured[pid] = stampedFootprint{now, v}
			c.walks.mu.Unlock()
			return v
		}
	}
	if c.cpuSeconds == nil {
		c.cpuSeconds = func(pid int) (float64, bool) { return cpuSecondsPIDs(c.walks.tree(pid)) }
	}
	if c.treePIDs == nil {
		c.treePIDs = treePIDs
		c.realTrees = true
	}
	if c.scopeMemory == nil {
		c.scopeMemory = func(pid int) (int64, *int64, bool) { return scopeMemoryPIDs(c.walks.tree(pid)) }
	}
	if c.gpuSample == nil {
		c.gpuSample = gpuUtilization
	}
	if c.leaseCgroups == nil {
		c.leaseCgroups = func(pid int, managed bool) map[string]bool {
			if pid <= 0 {
				return map[string]bool{}
			}
			return leaseCgroupsPIDs(c.walks.tree(pid), managed)
		}
	}
	if c.cgroupStats == nil {
		c.cgroupStats = cgroupStats
	}
	if c.gpuStats == nil {
		c.gpuStats = gpuStats
	}
	if c.diskFree == nil {
		c.diskFree = diskFree
	}
	if c.now == nil {
		c.now = wallClock
	}
	if c.mono == nil {
		c.mono = monoClock
	}
	c.State = newState()
	if data, err := os.ReadFile(stateFile); err == nil {
		loaded := newState()
		if json.Unmarshal(data, loaded) == nil {
			c.State = loaded
			c.normalize()
		}
	}
	c.loadSideFiles()
	for _, x := range c.State.Leases {
		for _, usage := range x.ExclusiveUsage {
			usage.SampleAt, usage.IdleSince, usage.Busy = nil, nil, nil
		}
	}
	c.prune()
	c.sweepTmp()
	return c
}

// normalize fills what an older or partial state file left out.
func (c *Coordinator) normalize() {
	s := c.State
	if s.Leases == nil {
		s.Leases = []*Lease{}
	}
	if s.Queue == nil {
		s.Queue = []*Lease{}
	}
	if s.Messages == nil {
		s.Messages = []*Message{}
	}
	if s.Read == nil {
		s.Read = map[string]int{}
	}
	if s.Agents == nil {
		s.Agents = map[string]*AgentSeen{}
	}
	if s.Locks == nil {
		s.Locks = map[string]*Lock{}
	}
	if s.Watchers == nil {
		s.Watchers = []*Watcher{}
	}
	if s.Next == 0 {
		s.Next = 1
	}
	for _, x := range append(append([]*Lease{}, s.Leases...), s.Queue...) {
		if x.Locks == nil {
			x.Locks = []string{}
		}
		if x.Disk == nil {
			x.Disk = map[string]int64{}
		}
	}
}

// Prime sets the first measurement, before serving: admission needs real
// numbers, and the smoothed CPU starts from a real reading rather than zero.
func (c *Coordinator) Prime(s Sample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vms = s.VMs
	c.available = ptr(s.Available)
	c.cpuPSI = s.CPUPSI
	c.busy = s.Busy
}

// -- persistence and housekeeping

func (c *Coordinator) save() {
	c.saveSideFiles()
	serialized, err := c.encodeState()
	if err != nil || bytes.Equal(serialized, c.saved) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.stateFile), 0o700); err != nil {
		c.stderr("agent-coord: state: %v", err)
		return
	}
	tmp := strings.TrimSuffix(c.stateFile, filepath.Ext(c.stateFile)) + ".tmp"
	// Inbox messages may include command arguments.
	if err := os.WriteFile(tmp, serialized, 0o600); err == nil {
		_ = os.Chmod(tmp, 0o600)
		if err := os.Rename(tmp, c.stateFile); err != nil {
			c.stderr("agent-coord: state: %v", err)
			return
		}
		c.saved = serialized
	} else {
		c.stderr("agent-coord: state: %v", err)
	}
}

// entry is one history event's common fields for a lease.
func (c *Coordinator) entry(event string, x *Lease) map[string]any {
	var mode any
	if m := exclusiveMode(x); m != "" {
		mode = m
	}
	locks := x.Locks
	if locks == nil {
		locks = []string{}
	}
	e := map[string]any{"time": round(c.now(), 1), "event": event, "id": x.ID,
		"agent": x.Agent, "label": x.Label, "cores": x.Cores, "mem": x.Mem,
		"locks": locks, "exclusive": mode, "io": x.IO}
	if len(x.ExclusiveLocks) > 0 {
		e["exclusive_locks"] = x.ExclusiveLocks
	}
	if x.Headroom != 0 {
		e["headroom"] = x.Headroom
	}
	if len(x.Disk) > 0 {
		e["disk"] = x.Disk
	}
	if x.Expect != 0 {
		e["expect"] = x.Expect
	}
	if x.ExpectSource != "" {
		e["expect_source"] = x.ExpectSource
	}
	if x.BackfillReason != "" {
		e["backfill_reason"] = x.BackfillReason
	}
	if x.BackfillHead != "" {
		e["backfill_head"] = x.BackfillHead
	}
	if x.Reserve {
		e["reserve"] = true
	}
	if x.Priority != "" {
		e["priority"] = x.Priority
	}
	e["project"] = c.project(x)
	if x.MaxCores > 0 {
		e["min_cores"], e["max_cores"] = x.MinCores, x.MaxCores
	}
	if x.Elastic {
		e["elastic"] = true
	}
	return e
}

// log appends one lease event to the history (labels only, no commands or
// environment), rotating it by size. Never fails a request.
func (c *Coordinator) log(event string, x *Lease, extra map[string]any) {
	e := c.entry(event, x)
	if event == "started" {
		c.lastStart = c.now()
	}
	for k, v := range extra {
		e[k] = v
	}
	c.record(e)
}

func (c *Coordinator) record(e map[string]any) {
	if c.samples != nil {
		c.remember(e)
		c.learnedTo = math.Max(c.learnedTo, numOr(e, "time", 0))
	}
	c.appendHistory(e)
}

func (c *Coordinator) logWatcher(event string, w *Watcher, extra map[string]any) {
	e := map[string]any{"time": round(c.now(), 1), "event": event, "id": w.ID,
		"agent": w.Agent, "label": w.Label, "cores": w.Cores, "mem": w.Mem,
		"locks": []string{}, "exclusive": nil, "io": false}
	if w.Expect != 0 {
		e["expect"] = w.Expect
	}
	for k, v := range extra {
		e[k] = v
	}
	c.record(e)
}

func (c *Coordinator) appendHistory(e map[string]any) {
	path := c.historyFile
	err := func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if st, err := os.Stat(path); err == nil && st.Size() >= HistoryMaxBytes {
			for n := HistoryKeep; n >= 1; n-- {
				older := path
				if n > 1 {
					older = fmt.Sprintf("%s.%d", path, n-1)
				}
				if _, err := os.Stat(older); err == nil {
					if err := os.Rename(older, fmt.Sprintf("%s.%d", path, n)); err != nil {
						return err
					}
				}
			}
		}
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(line, '\n'))
		return err
	}()
	if err != nil {
		c.stderr("agent-coord: history: %v", err)
	}
}

func (c *Coordinator) logEnd(x *Lease, held bool, extra map[string]any) {
	now := c.now()
	var rec map[string]any
	if held {
		c.closeExclusive(x, c.exclusiveResources(x), now)
		granted := now
		if x.Granted != nil {
			granted = *x.Granted
		}
		wait, run := round(granted-x.Asked, 1), round(now-granted, 1)
		e := map[string]any{"wait": wait, "run": run, "held": x.Running}
		for k, v := range c.peaks(x.ID) {
			e[k] = v
		}
		for k, v := range extra {
			e[k] = v
		}
		c.log("ended", x, e)
		c.noteEnd(x, extra)
		c.returnToReservation(x)
		if c.jobTelemetry {
			rec = c.jobRecord(x, now, wait, run, extra)
		}
	} else {
		e := map[string]any{"wait": round(now-x.Asked, 1)}
		for k, v := range extra {
			e[k] = v
		}
		c.log("cancelled", x, e)
	}
	delete(c.tel, x.ID)
	delete(c.telGroups, x.ID)
	delete(c.telFoundAt, x.ID)
	c.endTmp(x.ID, rec)
}

// -- per-job telemetry and temp directories

// endTmp queues the job's record and its private temp directory (moved aside
// at once, so nothing new lands in it) for FinishJobs.
func (c *Coordinator) endTmp(leaseID string, rec map[string]any) {
	path := ""
	if leaseIDPattern.MatchString(leaseID) {
		candidate := filepath.Join(c.tmpRoot, leaseID)
		if _, err := os.Lstat(candidate); err == nil {
			path = candidate
			gone := filepath.Join(c.tmpRoot, ".gone-"+leaseID)
			if os.Rename(candidate, gone) == nil {
				path = gone
			}
		}
	}
	if rec != nil || path != "" {
		c.pending = append(c.pending, pendingJob{rec, path})
	}
}

// sweepTmp removes, at start, private temp directories whose lease is gone.
func (c *Coordinator) sweepTmp() {
	if !ownedDir(c.tmpRoot) {
		return
	}
	live := map[string]bool{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		live[x.ID] = true
	}
	entries, err := os.ReadDir(c.tmpRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".gone-") || (leaseIDPattern.MatchString(name) && !live[name]) {
			removeTree(filepath.Join(c.tmpRoot, name))
		}
	}
}

// FinishJobs measures and removes ended leases' temp directories, then
// writes their job records. Runs outside the lock: a big temp tree takes a
// while.
func (c *Coordinator) FinishJobs() {
	c.mu.Lock()
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, p := range pending {
		if p.Path != "" {
			size := treeBytes(p.Path)
			removeTree(p.Path)
			if p.Record != nil {
				p.Record["tb"] = size
			}
		}
		if p.Record != nil {
			c.appendJob(p.Record)
		}
	}
}

// appendJob appends one record to jobs/YYYY-MM.jsonl (UTC month of its
// end); on the first write of a new month, gzips the earlier months' files
// and drops those older than JobsKeepMonths. Never fails a request.
func (c *Coordinator) appendJob(rec map[string]any) {
	t, _ := num(rec["t"])
	month := time.Unix(int64(t), 0).UTC().Format("2006-01")
	err := func() error {
		if err := os.MkdirAll(c.jobsDir, 0o700); err != nil {
			return err
		}
		if month != c.jobsMonth {
			if err := compactJobs(c.jobsDir, month, JobsKeepMonths); err != nil {
				return err
			}
			c.jobsMonth = month
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(c.jobsDir, month+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(line, '\n'))
		return err
	}()
	if err != nil {
		c.stderr("agent-coord: jobs: %v", err)
	}
}

// jobRecord is the compact per-job record (short keys; see README "Job
// telemetry").
func (c *Coordinator) jobRecord(x *Lease, now, wait, run float64, extra map[string]any) map[string]any {
	rec := map[string]any{"v": 1, "id": x.ID, "t": round(now, 1), "as": x.Agent, "lb": x.Label}
	if x.Repo != "" {
		rec["repo"] = x.Repo
	}
	rec["c"], rec["m"] = x.Cores, x.Mem
	if x.IO {
		rec["io"] = 1
	}
	if x.Reserve {
		rec["rs"] = 1
	}
	if x.Running {
		rec["hold"] = 1
	}
	if len(x.Locks) > 0 {
		rec["lk"] = x.Locks
	}
	if x.Headroom != 0 {
		rec["hr"] = x.Headroom
	}
	if x.Priority != "" {
		rec["pr"] = x.Priority
	}
	if mode := exclusiveMode(x); mode != "" {
		rec["ex"] = mode
	}
	rec["xp"], rec["w"] = round(x.Expect, 1), wait
	granted := now
	if x.Granted != nil {
		granted = *x.Granted
	}
	if kinds := c.waitKinds(x, granted); len(kinds) > 0 {
		rec["wk"] = maxKey(kinds)
		if len(kinds) > 1 {
			wq := map[string]float64{}
			for k, v := range kinds {
				wq[k] = round(v, 1)
			}
			rec["wq"] = wq
		}
	}
	rec["r"] = run
	if code, ok := extra["code"]; ok {
		rec["x"] = code
	}
	if truthy(extra["signal"]) {
		rec["sg"] = extra["signal"]
	} else if isInt(extra["code"]) {
		code, _ := num(extra["code"])
		if _, crash := CrashSignals[int(code)-128]; crash {
			rec["sg"] = int(code) - 128 // a shell's report of a signal death
		}
	}
	if truthy(extra["why"]) {
		rec["why"] = extra["why"]
	}
	if v, ok := c.memPeak[x.ID]; ok {
		rec["mu"] = v
	}
	if v, ok := c.coresPeak[x.ID]; ok {
		rec["cps"] = round(v, 2)
	}
	tel := c.tel[x.ID]
	if tel == nil {
		tel = &telemetry{Groups: map[string]map[string]int64{}}
	}
	for group := range c.telGroups[x.ID] {
		// A last read: a scope is usually collected moments after its job exits.
		if latest := c.cgroupStats(group); latest != nil {
			tel.Groups[group] = latest
		}
	}
	groups := []map[string]int64{}
	for _, name := range sortedKeys(tel.Groups) {
		groups = append(groups, tel.Groups[name])
	}
	total := func(key string) int64 {
		var sum int64
		for _, gr := range groups {
			sum += gr[key]
		}
		return sum
	}
	has := func(key string) bool {
		for _, gr := range groups {
			if _, ok := gr[key]; ok {
				return true
			}
		}
		return false
	}
	if len(groups) > 0 {
		tel.CPU = ptr(float64(total("usage_usec")) / 1e6)
		rec["src"] = "cg"
		rec["cu"] = round(float64(total("user_usec"))/1e6, 1)
		rec["cs"] = round(float64(total("system_usec"))/1e6, 1)
		if has("memory_peak") {
			rec["mp"] = total("memory_peak")
		}
		for _, pair := range [][2]string{{"oom", "oo"}, {"oom_kill", "ok"}, {"rbytes", "rb"}, {"wbytes", "wb"}} {
			if has(pair[0]) {
				rec[pair[1]] = total(pair[0])
			}
		}
		pressure := map[string][]float64{}
		for _, r := range []string{"cpu", "memory", "io"} {
			if has(r + "_some") {
				pressure[r[:1]] = []float64{round(float64(total(r+"_some"))/1e6, 1),
					round(float64(total(r+"_full"))/1e6, 1)}
			}
		}
		if len(pressure) > 0 {
			rec["ps"] = pressure
		}
	} else if tel.CPU != nil {
		rec["src"] = "tree"
	}
	if tel.CPU != nil && run > 0 {
		rec["ca"] = round(*tel.CPU/run, 2)
		if _, ok := rec["cu"]; !ok {
			rec["cu"] = round(*tel.CPU, 1)
		}
	}
	if tel.Peak != 0 {
		rec["cp"] = round(tel.Peak, 2)
	}
	if gpu := tel.GPU; gpu != nil && gpu[0] > 0 {
		rec["gu"], rec["gx"], rec["gm"] = round(gpu[1]/gpu[0], 1), gpu[2], int64(gpu[3])
	}
	return rec
}

// maxKey is the key with the largest value (ties: the first in sorted order).
func maxKey(m map[string]float64) string {
	best, bestV := "", math.Inf(-1)
	for _, k := range sortedKeys(m) {
		if m[k] > bestV {
			best, bestV = k, m[k]
		}
	}
	return best
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// peaks are a lease's measured peaks so far, for its "ended" event (sampled
// every tick, so a spike shorter than a tick can be missed; the scope's
// kernel peak catches it but includes page cache).
func (c *Coordinator) peaks(leaseID string) map[string]any {
	out := map[string]any{}
	if v, ok := c.memPeak[leaseID]; ok {
		out["mem_peak"] = v
	}
	if v, ok := c.scopePeak[leaseID]; ok {
		out["mem_peak_scope"] = v
	}
	if v, ok := c.coresPeak[leaseID]; ok {
		out["cores_peak"] = round(v, 2)
	}
	return out
}

func (c *Coordinator) prune() bool {
	changed := false
	now := c.now()
	for _, key := range []string{"leases", "queue"} {
		list := &c.State.Leases
		if key == "queue" {
			list = &c.State.Queue
		}
		live := []*Lease{}
		for _, x := range *list {
			managed := x.RunUnit != ""
			if managed && x.MissingSince == nil && !c.alive(x.PID) {
				for _, name := range sortedKeys(x.PhaseLocks) {
					c.phaseRelease(x, name)
				}
				x.MissingSince = ptr(now)
				c.log("restarting", x, nil)
				changed = true
			}
			tracked := x.Unit != "" || x.Pidfile != "" || managed
			missing := now
			if x.MissingSince != nil {
				missing = *x.MissingSince
			}
			if tracked && now-missing < RestartGrace {
				live = append(live, x)
			} else if !tracked && c.alive(x.PID) {
				live = append(live, x)
			} else {
				why := "process exited"
				if tracked {
					why = "registration inactive"
				}
				c.logEnd(x, key == "leases", map[string]any{"why": why})
			}
		}
		changed = changed || len(live) != len(*list)
		*list = live
	}
	if c.pruneWatchers(now) {
		changed = true
	}
	for _, name := range sortedKeys(c.State.Locks) {
		lock := c.State.Locks[name]
		if (lock.PID != nil && *lock.PID != 0 && !c.alive(*lock.PID)) ||
			(lock.Expires != nil && *lock.Expires != 0 && *lock.Expires < now) {
			delete(c.State.Locks, name)
			changed = true
		}
	}
	if now-c.staleAt >= StaleEvery {
		c.staleAt = now
		changed = c.forgetStale(now) || changed
	}
	return changed
}

// forgetStale drops what nobody will need again, so the state stays bounded
// however long the service runs: agents unseen for AgentForget that hold
// nothing, messages older than MessageForget, and the inbox positions of
// forgotten agents. Every message left is newer than a returning agent's
// last visit, so it sees none twice.
func (c *Coordinator) forgetStale(now float64) bool {
	changed := false
	busy := map[string]bool{}
	for _, x := range append(append([]*Lease{}, c.State.Leases...), c.State.Queue...) {
		busy[x.Agent] = true
	}
	for _, l := range c.State.Locks {
		busy[l.Agent] = true
	}
	for _, w := range c.State.Watchers {
		busy[w.Agent] = true
	}
	for name, a := range c.State.Agents {
		if !busy[name] && now-a.LastSeen > AgentForget {
			delete(c.State.Agents, name)
			c.side.agentsAt = time.Time{}
			changed = true
		}
	}
	for name := range c.State.Read {
		if _, ok := c.State.Agents[name]; !ok && !busy[name] {
			delete(c.State.Read, name)
			changed = true
		}
	}
	keep := 0
	for keep < len(c.State.Messages) && now-c.State.Messages[keep].Time > MessageForget {
		keep++
	}
	if keep > 0 {
		c.State.Messages = append([]*Message{}, c.State.Messages[keep:]...)
		changed = true
	}
	return changed
}

func (c *Coordinator) pruneWatchers(now float64) bool {
	live := []*Watcher{}
	changed := false
	for _, w := range c.State.Watchers {
		if c.processStart(w.PID) != w.Start {
			if w.KillAfter == nil {
				c.logWatcher("watch_ended", w, map[string]any{"why": "process exited"})
			}
			changed = true
			continue
		}
		if w.KillAfter != nil {
			if now >= *w.KillAfter {
				c.signalProcess(w.PID, w.Start, syscall.Signal(9), "")
				changed = true
				continue
			}
			live = append(live, w)
			continue
		}
		var why string
		if c.processStart(w.OwnerPID) != w.OwnerStart {
			why = "owner exited"
		} else if now >= w.Expires {
			why = "expired"
		} else {
			live = append(live, w)
			continue
		}
		c.signalProcess(w.PID, w.Start, syscall.Signal(15), "")
		// Let agent-wait stop its child command and post a result first.
		w.KillAfter = ptr(now + Tick)
		live = append(live, w)
		c.logWatcher("watch_ended", w, map[string]any{"why": why})
		changed = true
	}
	c.State.Watchers = live
	return changed
}

func (c *Coordinator) refreshTracking(stamp float64) {
	if stamp-c.trackAt < TrackInterval {
		return
	}
	c.trackAt = stamp
	type target struct{ id, unit, pidfile string }
	c.mu.Lock()
	targets := []target{}
	runners := map[int]bool{}
	for _, x := range c.State.Leases {
		if x.Pidfile != "" || x.Unit != "" {
			targets = append(targets, target{x.ID, x.Unit, x.Pidfile})
		}
		// The runner can forward signals into an otherwise protected scope.
		if !x.Running {
			runners[x.PID] = true
		}
	}
	c.mu.Unlock()
	if c.commandGuard != nil {
		for _, hit := range c.commandGuard.Sample(runners) {
			summary := "command RAM ceiling: " + rssOverLimit(float64(hit.RSS), float64(hit.Limit))
			c.stderr("agent-coord: %s: %s", hit.Scope, summary)
			c.mu.Lock()
			c.appendHistory(map[string]any{"time": round(c.now(), 1), "event": "command-memory-limit",
				"agent": hit.Owner, "scope": hit.Scope, "mem_peak": hit.RSS, "mem_limit": hit.Limit})
			c.post("agent-coord", hit.Owner, fmt.Sprintf("%s; stopping %s in %s", summary, hit.Command, quoteText(hit.Cwd)))
			c.save()
			c.mu.Unlock()
		}
	}
	units, files := map[string]int{}, map[string]int{}
	for _, t := range targets {
		if t.unit != "" {
			if _, ok := units[t.unit]; !ok {
				units[t.unit] = c.unitPID(t.unit)
			}
		}
		if t.pidfile != "" {
			if _, ok := files[t.pidfile]; !ok {
				files[t.pidfile] = c.readPidfile(t.pidfile)
			}
		}
	}
	found := map[string]int{}
	for _, t := range targets {
		found[t.id] = 0
		for _, pid := range []int{units[t.unit], files[t.pidfile]} {
			if pid > 0 && c.alive(pid) {
				found[t.id] = pid
				break
			}
		}
	}
	now := c.now()
	changed := false
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.State.Leases {
		pid, ok := found[x.ID]
		if !ok {
			continue
		}
		if pid != x.PID {
			for _, name := range sortedKeys(x.PhaseLocks) {
				c.phaseRelease(x, name)
			}
			x.PID = pid
			c.forgetCPU(x.ID)
			delete(c.measuredCores, x.ID)
			delete(c.trees, x.ID)
			changed = true
		}
		if pid != 0 && x.MissingSince != nil {
			x.MissingSince = nil
			c.log("resumed", x, nil)
			changed = true
		} else if pid == 0 && x.MissingSince == nil {
			x.MissingSince = ptr(now)
			c.log("restarting", x, nil)
			changed = true
		}
	}
	if changed {
		c.save()
	}
}

// forgetCPU drops a lease's CPU samples (its process changed).
func (c *Coordinator) forgetCPU(id string) {
	delete(c.ownCores, id)
	delete(c.rawCores, id)
	delete(c.sizeAvg, id)
	if c.cpuSample != nil {
		delete(c.cpuSample.Secs, id)
	}
	if c.peakCPU != nil {
		delete(c.peakCPU.Secs, id)
	}
}

// quoteText quotes s for a message: in single quotes, or double quotes if s
// has a single quote and no double quote; backslashes, the quote,
// tabs, newlines and other control characters are escaped.
func quoteText(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// lockHolder says who holds named resource name (a lock, or another lease's --lock).
func (c *Coordinator) lockHolder(name, leaseID string) string {
	if lock, ok := c.State.Locks[name]; ok {
		return fmt.Sprintf("%s (%s)", lock.Agent, lock.Reason)
	}
	for _, x := range c.State.Leases {
		if contains(x.Locks, name) && x.ID != leaseID {
			return fmt.Sprintf("%s's lease %s (%s)", x.Agent, x.ID, x.Label)
		}
	}
	return ""
}

func sameSet(a, b []string) bool {
	set := func(l []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range l {
			m[x] = true
		}
		return m
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if !sb[k] {
			return false
		}
	}
	return true
}

func sameDisk(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func sameRun(existing, lease *Lease) bool {
	base := []string{}
	for _, name := range existing.Locks {
		if had, phase := existing.PhaseLocks[name]; !phase || had {
			base = append(base, name)
		}
	}
	exclusive := []string{}
	for _, name := range existing.ExclusiveLocks {
		if _, phase := existing.PhaseLocks[name]; !phase {
			exclusive = append(exclusive, name)
		}
	}
	return sameSet(base, lease.Locks) && sameSet(exclusive, lease.ExclusiveLocks) &&
		existing.Agent == lease.Agent && existing.Label == lease.Label &&
		existing.Cores == lease.Cores && existing.Mem == lease.Mem &&
		sameDisk(existing.Disk, lease.Disk) && existing.Exclusive == lease.Exclusive &&
		existing.Headroom == lease.Headroom && existing.IO == lease.IO
}

func (c *Coordinator) reservedDisk(mount string) int64 {
	var sum int64
	for _, x := range c.State.Leases {
		sum += x.Disk[mount]
	}
	return sum
}

func (c *Coordinator) seen(agent, cwd string) {
	entry, ok := c.State.Agents[agent]
	if !ok {
		entry = &AgentSeen{}
		c.State.Agents[agent] = entry
		c.side.agentsAt = time.Time{} // a new agent is saved at once
	}
	entry.LastSeen = c.now()
	if cwd != "" && cwd != entry.Cwd {
		entry.Cwd = cwd
		c.side.agentsAt = time.Time{}
	}
}

func (c *Coordinator) post(sender, to, text string) {
	if c.hooks.post != nil && c.hooks.post(sender, to, text) {
		return
	}
	m := &Message{ID: c.State.Next, Time: c.now(), From: sender, To: to, Text: text}
	c.State.Messages = append(c.State.Messages, m)
	c.State.Next++
	c.appendMessage(m)
	if n := len(c.State.Messages); n > MaxMessages {
		c.State.Messages = append([]*Message{}, c.State.Messages[n-MaxMessages:]...)
	}
}

// walkCache keeps each process tree walked in the last WalkReuse seconds, so
// a tick's several readings of a lease share one walk. Request handling that
// needs a fresh tree (a nested lease's parent) calls c.treePIDs directly.
type walkCache struct {
	mu    sync.Mutex
	walk  func(pid int) []int // the platform's treePIDs (tests count calls)
	trees map[int]walked
}

type walked struct {
	at   time.Time
	pids []int
}

// WalkReuse is how long a walked tree is reused: well under one tick.
const WalkReuse = 0.5

func (w *walkCache) tree(pid int) []int {
	now := time.Now()
	w.mu.Lock()
	if t, ok := w.trees[pid]; ok && now.Sub(t.at).Seconds() < WalkReuse {
		w.mu.Unlock()
		return t.pids
	}
	w.mu.Unlock()
	pids := w.walk(pid)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.trees == nil {
		w.trees = map[int]walked{}
	}
	for p, t := range w.trees {
		if now.Sub(t.at).Seconds() >= WalkReuse {
			delete(w.trees, p)
		}
	}
	w.trees[pid] = walked{now, pids}
	return pids
}

type stampedFootprint struct {
	at    time.Time
	bytes int64
}

// FootprintReuse is how long admission reuses a measured footprint; ticks
// refresh it well within that.
const FootprintReuse = 5.0

// recentFootprint is pid's footprint from the last FootprintReuse seconds,
// if real hooks measured one.
func (c *Coordinator) recentFootprint(pid int) (int64, bool) {
	if c.measured == nil {
		return 0, false
	}
	c.walks.mu.Lock()
	defer c.walks.mu.Unlock()
	m, ok := c.measured[pid]
	if !ok || time.Since(m.at).Seconds() >= FootprintReuse {
		delete(c.measured, pid)
		return 0, false
	}
	return m.bytes, true
}

// Flush saves everything still pending (the state, including agents' last
// seen times, and what was learned); the service calls it on the way out.
func (c *Coordinator) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.side.agentsAt = time.Time{}
	c.save()
	c.saveLearned(true)
}

// encodeState is the core of the state (leases, queue, inbox positions,
// locks, watchers, next ID): small, and saved on every change. Messages and
// agents live in their own files (sidefiles.go).
func (c *Coordinator) encodeState() ([]byte, error) {
	core := *c.State
	core.Messages, core.Agents = nil, nil
	return json.Marshal(&core)
}
