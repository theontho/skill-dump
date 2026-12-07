package main

// Helpers for coordinator4_test.go: the Go counterparts of
// test_agent_coord.py's MeasuredMemoryTest and JobTelemetryTest setUp.

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// simRAM is the simulated 62 GB machine (the owner's Linux one).
const simRAM = 62 * GiB

// simFloor is the free memory measured admission keeps: the reserve plus
// MemMargin of RAM.
func simFloor() int64 { return ReserveMem + int64(MemMargin*float64(simRAM)) }

// sleepers starts n `sleep` processes (leases need live pids; each stands
// for one job) and kills them when the test ends.
func sleepers(t *testing.T, n int) []int {
	t.Helper()
	pids := make([]int, 0, n)
	for i := 0; i < n; i++ {
		cmd := exec.Command("sleep", "3600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		pids = append(pids, cmd.Process.Pid)
	}
	return pids
}

// mfix is MeasuredMemoryTest's environment: simulated time, base use of the
// host and per-pid footprints.
type mfix struct {
	t         *testing.T
	dir       string
	now, mono float64
	base      int64
	use       map[int]int64
	busy      float64
	procs     []int
	c         *Coordinator
}

func newMfix(t *testing.T) *mfix {
	t.Helper()
	f := &mfix{t: t, dir: t.TempDir(), now: 100000, mono: 1000, base: 8 * GiB, use: map[int]int64{},
		procs: sleepers(t, 32)}
	f.c = f.make(true, "state.json")
	return f
}

func (f *mfix) make(measured bool, state string) *Coordinator {
	c := newCoordinator(filepath.Join(f.dir, state), Options{
		HistoryFile: filepath.Join(f.dir, state+".history"),
		Measure: func() Sample {
			var used int64
			for _, v := range f.use {
				used += v
			}
			return Sample{VMs: []VM{}, Busy: f.busy, Available: simRAM - f.base - used}
		},
		Capacity:    func() (float64, int64) { return 64, simRAM - ReserveMem },
		Footprint:   func(pid int) int64 { return f.use[pid] },
		CPUSeconds:  func(int) (float64, bool) { return 0, false },
		TreePIDs:    func(pid int) []int { return []int{pid} },
		ScopeMemory: func(int) (int64, *int64, bool) { return 0, nil, false },
		MeasuredMem: &measured,
		Now:         func() float64 { return f.now },
		Mono:        func() float64 { return f.mono },
	})
	c.stderr = func(string, ...any) {}
	return c
}

func (f *mfix) pid(n int) int { return f.procs[n] }

// ask sends an acquire for job n (agent a<n>, 1 core, expect an hour);
// held asks for a running (hold) lease.
func (f *mfix) ask(n int, mem int64, held bool, c *Coordinator, extra ...map[string]any) reply {
	if c == nil {
		c = f.c
	}
	req := map[string]any{"op": "acquire", "agent": "a" + itoa(n), "pid": float64(f.pid(n)), "cores": 1.0,
		"mem": float64(mem), "label": "job " + itoa(n), "expect": 3600.0}
	if held {
		req["running"] = true
	}
	for _, e := range extra {
		for k, v := range e {
			req[k] = v
		}
	}
	return c.Handle(req)
}

func (f *mfix) advance(seconds float64, c *Coordinator) {
	if c == nil {
		c = f.c
	}
	for i := 0; i < int(seconds/30); i++ {
		f.now += 30
		f.mono += 30
		c.Tick()
	}
}

// ownerCase: three settled leases reserving 16G each and using 5G: by
// reservation 10G of the 58G lease capacity is free.
func (f *mfix) ownerCase(c *Coordinator) {
	for n := 0; n < 3; n++ {
		f.ask(n, 16*GiB, true, c)
		f.use[f.pid(n)] = 5 * GiB
	}
	f.advance(MemRamp+60, c)
}

// ownerSnapshot: 56.8G of 57.6G reserved (three gate runs at 18.9G), each
// using 8G, 21G actually available.
func (f *mfix) ownerSnapshot(history bool) {
	size := trunc(18.9 * float64(GiB))
	if history {
		past := &Lease{ID: "old", Agent: "a0", Label: "gate", Cores: 1, Mem: size}
		for _, peak := range []float64{8.5, 9.0, 8.8} {
			f.c.log("ended", past, map[string]any{"run": 900, "code": 0, "mem_peak": int64(peak * float64(GiB))})
		}
	}
	for n := 0; n < 3; n++ {
		f.ask(n, size, true, nil, m("label", "gate"))
		f.use[f.pid(n)] = 8 * GiB
	}
	f.base = simRAM - 21*GiB - 24*GiB
	f.advance(60, nil)
}

func (f *mfix) ended(c *Coordinator) []map[string]any {
	out := []map[string]any{}
	for _, e := range readHistory(0, c.historyFile) {
		if e["event"] == "ended" {
			out = append(out, e)
		}
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }

// growthModel is an independent restatement of the growth allowance, for
// the simulations; expected < 0 means no label ceiling.
func growthModel(size, use, peak int64, ramping bool, expected int64, hasExpected bool) int64 {
	use = min(use, size)
	peak = min(max(peak, use), size)
	left := size - peak
	if hasExpected && peak <= expected {
		return peak - use + max(min(left, MemGrowthFloor), min(expected, size)-peak)
	}
	share := left
	if !ramping {
		share = max(min(left, MemGrowthFloor), int64(MemGrowth*float64(left)))
	}
	return peak - use + share
}

// jfix is JobTelemetryTest's environment: the base fixture plus fake
// cgroup counters and GPU readings.
type jfix struct {
	*fixture
	groups map[int]map[string]bool
	stats  map[string]map[string]int64
	gpu    *[2]float64
}

func newJfix(t *testing.T) *jfix {
	f := &jfix{fixture: newFixture(t), groups: map[int]map[string]bool{}, stats: map[string]map[string]int64{}}
	f.c = f.make(Options{})
	return f
}

func (f *jfix) make(o Options) *Coordinator {
	o.LeaseCgroups = func(pid int, _ bool) map[string]bool {
		out := map[string]bool{}
		for g := range f.groups[pid] {
			out[g] = true
		}
		return out
	}
	o.CgroupStats = func(group string) map[string]int64 {
		s := f.stats[group]
		if len(s) == 0 {
			return nil
		}
		out := map[string]int64{}
		for k, v := range s {
			out[k] = v
		}
		return out
	}
	o.GPUStats = func() (float64, int64, bool) {
		if f.gpu == nil {
			return 0, 0, false
		}
		return f.gpu[0], int64(f.gpu[1]), true
	}
	return f.fixture.make(o)
}

// ask acquires as agent "a" with label "job" unless extra says otherwise.
func (f *jfix) ask(cores float64, extra ...map[string]any) reply {
	return f.fixture.ask(cores, append([]map[string]any{m("label", "job")}, extra...)...)
}

func (f *jfix) jobs() []map[string]any {
	f.c.FinishJobs()
	return readJobs(0, filepath.Join(f.dir, "jobs"))
}

func (f *jfix) tickAt(mono float64) {
	f.clock.freezeMono(mono)
	f.c.Tick()
	f.clock.mono = nil
}

func (f *jfix) writeHistory(label string, runs int, cores, peak, run float64, agent string) {
	fh, err := os.OpenFile(filepath.Join(f.dir, "history.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer fh.Close()
	for i := 0; i < runs; i++ {
		line, _ := json.Marshal(map[string]any{"time": 1000 + i, "event": "ended", "id": "H" + itoa(i),
			"agent": agent, "label": label, "cores": cores, "mem": GiB, "run": run, "code": 0, "held": false,
			"cores_peak": peak, "mem_peak": GiB / 2})
		if _, err := fh.Write(append(line, '\n')); err != nil {
			f.t.Fatal(err)
		}
	}
}

func counters(usage int64, extra ...map[string]int64) map[string]int64 {
	out := map[string]int64{"usage_usec": usage, "user_usec": usage * 3 / 4, "system_usec": usage / 4,
		"memory_peak": 3 * GiB, "oom": 0, "oom_kill": 0, "rbytes": 10, "wbytes": 20,
		"cpu_some": 1_000_000, "cpu_full": 0, "memory_some": 2_000_000, "memory_full": 500_000,
		"io_some": 0, "io_full": 0}
	for _, e := range extra {
		for k, v := range e {
			out[k] = v
		}
	}
	return out
}

func near(t *testing.T, got, want, delta float64, msg ...any) {
	t.Helper()
	if math.Abs(got-want) > delta {
		t.Fatalf("got %v, want %v ± %v %v", got, want, delta, msg)
	}
}

// fakeGuard is a CommandGuard returning queued hits, one batch per Sample.
type fakeGuard struct {
	batches   [][]GuardHit
	protected []map[int]bool
}

func (g *fakeGuard) Sample(protected map[int]bool) []GuardHit {
	g.protected = append(g.protected, protected)
	if len(g.batches) == 0 {
		return nil
	}
	out := g.batches[0]
	g.batches = g.batches[1:]
	return out
}

func writeText(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeGzip(t *testing.T, path, text string) {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(fh)
	_, err = z.Write([]byte(text))
	if err == nil {
		err = z.Close()
	}
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
}

// dirNames lists a directory's entries, sorted.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// trunc is Python int() of a float (not a constant conversion).
func trunc(x float64) int64 { return int64(x) }
