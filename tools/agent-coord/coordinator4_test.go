package main

// Ports of test_agent_coord.py's MeasuredMemoryTest, the coordinator side
// of CommandMemoryTest, JobTelemetryTest, and test_lease_caps.py's
// NoticeOpTest.

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// -------------------------------------------------- MeasuredMemoryTest

func TestMeasuredSettledOversizedLeasesLetMoreStart(t *testing.T) {
	f := newMfix(t)
	f.ownerCase(f.c)
	// 62 - 8 - 15 = 39G available; allowances 3 x 5.5G; less the 4G
	// reserve and a 6.2G margin: 12.3G by measured use, 10G by reservation.
	reservedOnly := f.make(false, "other.json")
	f.ownerCase(reservedOnly)
	assertEq(t, f.ask(3, 12*GiB, false, reservedOnly)["state"], any("waiting"))
	assertEq(t, f.ask(3, 12*GiB, false, nil)["state"], any("granted"))
	r := f.ask(4, GiB, false, nil) // the new lease counts at its full size
	assertEq(t, r["state"], any("waiting"))
	if !strings.Contains(r["reason"].(string), "by measured use") {
		t.Fatal(r["reason"])
	}
}

func TestMeasuredYoungAndRampingLeasesCountInFull(t *testing.T) {
	f := newMfix(t)
	for n := 0; n < 3; n++ {
		f.ask(n, 16*GiB, true, nil)
		f.use[f.pid(n)] = 5 * GiB
	}
	f.advance(60, nil) // young: whole remaining size reserved
	assertEq(t, f.ask(3, 12*GiB, false, nil)["state"], any("waiting"))
	f.c.Handle(m("op", "release", "id", f.c.State.Queue[0].ID))
	f.advance(MemRamp, nil)
	assertEq(t, f.ask(3, 12*GiB, false, nil)["state"], any("granted"))
	f.c.Handle(m("op", "release", "id", f.c.State.Leases[len(f.c.State.Leases)-1].ID))
	f.use[f.pid(0)] = 8 * GiB // ramping again: its peak rose
	f.advance(60, nil)
	assertEq(t, f.ask(3, 11*GiB, false, nil)["state"], any("waiting"))
	f.c.Handle(m("op", "release", "id", f.c.State.Queue[0].ID))
	f.use[f.pid(0)] = 6 * GiB
	f.advance(MemRamp+60, nil) // settled again (its peak stays 8G)
	// back to its peak, then half the rest
	assertEq(t, f.c.growth(f.c.State.Leases[0], f.now), 2*GiB+4*GiB)
}

func TestMeasuredLabelHistoryCountsGrowthToItsPeak(t *testing.T) {
	f := newMfix(t)
	f.ownerSnapshot(true)
	// Each may grow to 9G x 1.15 = 10.35G: 2.35G; 21 - 7.05 - 4 - 6.2 = 3.75G,
	// even though the leases are young.
	room, _, _ := f.c.memRoom(nil)
	assertNear(t, float64(room)/float64(GiB), 21-3*2.35-4-6.2, 0.01)
	assertEq(t, f.ask(3, 3*GiB, false, nil)["state"], any("granted"))
	// A lease that goes past its label's peaks loses the history credit.
	f.use[f.pid(0)] = 11 * GiB
	f.advance(30, nil)
	assertEq(t, f.c.growth(f.c.State.Leases[0], f.now), trunc(18.9*float64(GiB))-11*GiB)
}

func TestMeasuredWithoutHistoryTheSnapshotGainsNothing(t *testing.T) {
	f := newMfix(t)
	f.ownerSnapshot(false)
	f.advance(MemRamp, nil) // settled: half of the 10.9G left each
	if room, _, _ := f.c.memRoom(nil); room >= 0 {
		t.Fatal(room)
	}
	assertEq(t, f.ask(3, 2*GiB, false, nil)["state"], any("waiting"))
}

func TestMeasuredOvercommitLimit(t *testing.T) {
	// Leases sized far above their use: measured room is large, but all
	// sizes together stay within MemOvercommit times the lease capacity.
	f := newMfix(t)
	f.base = 4 * GiB
	for n := 0; n < 4; n++ {
		f.ask(n, 14*GiB, true, nil)
		f.use[f.pid(n)] = GiB / 2
	}
	f.advance(MemRamp+60, nil)
	capMem := float64(simRAM - ReserveMem)
	granted := 0
	for n := 4; n < 20; n++ {
		if f.ask(n, 4*GiB, false, nil)["state"] == "granted" {
			granted++
		}
	}
	var total int64
	for _, x := range f.c.State.Leases {
		total += x.Mem
	}
	if float64(total) > MemOvercommit*capMem || float64(total) <= capMem || granted == 0 {
		t.Fatal(total, granted)
	}
}

func TestMeasuredReservationOnlySwitchDecidesAsBefore(t *testing.T) {
	f := newMfix(t)
	c := f.make(false, "off.json")
	f.ownerCase(c)
	if _, _, ok := c.memRoom(nil); ok {
		t.Fatal("memRoom with measured admission off")
	}
	if v := c.Handle(m("op", "status"))["measured_mem"]; v != nil {
		t.Fatal(v)
	}
}

func TestMeasuredStatusShowsReservedAndMeasured(t *testing.T) {
	f := newMfix(t)
	f.ownerCase(f.c)
	status := f.c.Handle(m("op", "status"))
	assertEq(t, status["free"].(map[string]any)["mem"].(int64), 10*GiB)
	mm := status["measured_mem"].(map[string]any)
	assertEq(t, mm["used"].(int64), 15*GiB)
	assertEq(t, mm["growth"].(int64), trunc(16.5*float64(GiB)))
	assertNear(t, float64(mm["free"].(int64))/float64(GiB), 12.3, 0.01)
	lease := status["leases"].([]map[string]any)[0]
	assertEq(t, lease["mem_used"].(int64), 5*GiB)
	assertEq(t, lease["mem_peak"].(int64), 5*GiB)
}

func TestMeasuredNestedLeaseIsTakenOutOfTheOuterOne(t *testing.T) {
	f := newMfix(t)
	outer, inner := f.pid(0), f.pid(1)
	f.c.realTrees = false // a fake tree: Tick must not use the real walk cache
	f.c.treePIDs = func(pid int) []int {
		if pid == outer {
			return []int{outer, inner}
		}
		return []int{pid}
	}
	f.ask(0, 16*GiB, true, nil)
	f.ask(1, 8*GiB, true, nil)
	f.use = map[int]int64{outer: 7 * GiB, inner: 6 * GiB} // outer's tree includes inner
	f.c.Tick()
	uses := []int64{}
	for _, x := range f.c.State.Leases {
		uses = append(uses, f.c.memUse[x.ID])
	}
	if !slices.Equal(uses, []int64{GiB, 6 * GiB}) {
		t.Fatal(uses)
	}
}

func TestMeasuredEndedEventRecordsPeaksAndPeaksQuery(t *testing.T) {
	f := newMfix(t)
	cpu := 0.0
	f.c.cpuSeconds = func(int) (float64, bool) { return cpu, true }
	for _, peak := range []int64{6, 9, 8} {
		lease := f.ask(0, 16*GiB, false, nil, m("label", "gate: tests"))
		for _, use := range []int64{2, peak, 3} {
			f.use[f.pid(0)] = use * GiB
			cpu += 3 * 30
			f.advance(30, nil)
		}
		f.c.Handle(m("op", "release", "id", lease["id"], "code", 0.0))
		clear(f.use)
	}
	ended := f.ended(f.c)
	got := []float64{}
	for _, e := range ended {
		got = append(got, e["mem_peak"].(float64))
		if cp, _ := num(e["cores_peak"]); !(cp > 0 && cp <= 3) {
			t.Fatal(e)
		}
	}
	if !slices.Equal(got, []float64{gib(6), gib(9), gib(8)}) {
		t.Fatal(got)
	}
	found := peaks(readHistory(0, f.c.historyFile), "gate:", 10)
	row := found["gate: tests"]
	assertEq(t, row["mem_peak_max"].(float64), gib(9))
	assertEq(t, row["suggest_mem"].(float64), math.Ceil(gib(9)*1.15))
	assertEq(t, row["runs"].(int), 3)
	assertEq(t, len(peaks(readHistory(0, f.c.historyFile), "other", 10)), 0)
}

func TestMeasuredReservedMemoryStillCountsAfterRamp(t *testing.T) {
	f := newMfix(t)
	f.ask(0, 16*GiB, true, nil, m("reserve", true))
	f.ask(1, 16*GiB, true, nil)
	for _, n := range []int{0, 1} {
		f.use[f.pid(n)] = GiB
	}
	f.advance(MemRamp+60, nil)
	reserved, plain := f.c.State.Leases[0], f.c.State.Leases[1]
	assertEq(t, f.c.growth(reserved, f.now), 15*GiB) // all of its size less its use
	if g := f.c.growth(plain, f.now); g >= 15*GiB {  // settled: only a share
		t.Fatal(g)
	}
}

func TestMeasuredReservedLeaseNeverSetsALabelCeiling(t *testing.T) {
	f := newMfix(t)
	for i := 0; i < MemHistoryRuns+1; i++ {
		lease := f.ask(0, 16*GiB, false, nil, m("label", "handover", "reserve", true))
		f.use[f.pid(0)] = GiB / 8
		f.advance(60, nil)
		f.c.Handle(m("op", "release", "id", lease["id"], "code", 0.0))
		clear(f.use)
	}
	ended := f.ended(f.c)
	if len(ended) == 0 {
		t.Fatal("no ended events")
	}
	for _, e := range ended {
		if !truthy(e["reserve"]) || !has(e, "mem_peak") {
			t.Fatal(e)
		}
	}
	assertEq(t, len(peaks(readHistory(0, f.c.historyFile), "handover", 10)), 0)
	fresh := f.make(true, "state.json") // reloads the history from disk
	probe := &Lease{Agent: "a0", Label: "handover"}
	if _, ok := fresh.labelCeiling(probe); ok {
		t.Fatal("fresh coordinator has a ceiling")
	}
	if _, ok := f.c.labelCeiling(probe); ok {
		t.Fatal("coordinator has a ceiling")
	}
	assertEq(t, len(fresh.runs("a0", "handover")), 0)
}

// -- random workloads

// simKinds are the simulations' job kinds: (label, size GiB, true peak as a
// share of the size). Most ask for 1.4-3x their peak, as agents' leases do;
// one kind ramps to its full size.
var simKinds = []struct {
	label string
	size  int64
	share float64
}{{"unit tests", 8, 0.4}, {"gate", 16, 0.55}, {"build", 12, 0.35},
	{"align", 24, 0.6}, {"to cap", 8, 1.0}, {"big gate", 24, 0.4}}

type simStats struct {
	done, started, clipped, overCap, asked int
	wait                                   float64
	minFree                                int64
}

type simJob struct {
	n                int
	size, peak       int64
	ramp, run        float64
	label            string
	pid              int
	leaseID, removed string
}

// simulate runs a random stream of jobs on the 62 GB machine. Each job's
// peak varies around its kind's (0.9-1.05x, capped at its size); it ramps
// up linearly for 30 s - 8 min, holds just below its peak and ends after
// 5-40 min. inModel: after every admission, each running lease grows by
// at most its growth allowance at that moment (a lease that would grow
// further is held there and counted as clipped, a misprediction). The
// bounds are checked at every admission and step.
//
// The random stream is Go's PCG seeded with the seed, not Python's Mersenne
// Twister: the assertions compare totals across many seeds (measured vs
// reservation-only, the floor), never exact values, so any fixed stream does.
func simulate(f *mfix, seed uint64, measured, inModel bool) simStats {
	t := f.t
	const steps, step = 480, 30.0
	const arrival = 0.12 // per 30 s step
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	uniform := func(a, b float64) float64 { return a + (b-a)*rng.Float64() }
	f.now, f.mono, f.use = 100000, 1000, map[int]int64{}
	f.base = []int64{4, 6, 8, 10, 12}[rng.IntN(5)] * GiB
	c := f.make(measured, "sim-"+itoa(int(seed))+"-"+pyStr(measured)+"-"+pyStr(inModel)+".json")
	freePIDs := make([]int, len(f.procs))
	for i := range freePIDs {
		freePIDs[i] = i
	}
	jobs := map[int]*simJob{}
	order := []int{} // jobs' pids in arrival order (Python's dict order)
	stats := simStats{minFree: simRAM}
	ceiling := map[string]int64{}
	usedNow := func() int64 {
		var s int64
		for _, v := range f.use {
			s += v
		}
		return s
	}
	admitted := func(newIDs map[string]bool) {
		now := f.now
		var sizes, allow, added int64
		for _, x := range c.State.Leases {
			sizes += x.Mem
		}
		free := simRAM - f.base - usedNow()
		for _, x := range c.State.Leases {
			if newIDs[x.ID] {
				ceiling[x.ID] = x.Mem
				stats.started++
				stats.wait += now - x.Asked
				added += x.Mem
				continue
			}
			rose := math.Inf(-1)
			if s, ok := c.memStep[x.ID]; ok {
				rose = s.At
			}
			use, sampled := c.memUse[x.ID]
			ramping := !sampled || now-*x.Granted < MemRamp || now-rose < MemRamp
			var expected int64
			hasExpected := false
			if sampled {
				expected, hasExpected = c.labelCeiling(x)
			}
			g := growthModel(x.Mem, use, c.memPeak[x.ID], ramping, expected, hasExpected)
			allow += g
			ceiling[x.ID] = f.use[x.PID] + g
		}
		capMem := simRAM - ReserveMem
		reservedOK := sizes <= capMem
		measuredOK := free-allow-added >= simFloor() && float64(sizes) <= MemOvercommit*float64(capMem)
		if !(reservedOK || (measured && measuredOK)) {
			t.Fatalf("seed %d measured=%v: admitted past the bound: sizes %.2f free %.2f allow %.2f added %.2f new %v",
				seed, measured, float64(sizes)/float64(GiB), float64(free)/float64(GiB),
				float64(allow)/float64(GiB), float64(added)/float64(GiB), newIDs)
		}
	}
	call := func(fn func()) {
		before := map[string]bool{}
		for _, x := range c.State.Leases {
			before[x.ID] = true
		}
		fn()
		fresh := map[string]bool{}
		for _, x := range c.State.Leases {
			if !before[x.ID] {
				fresh[x.ID] = true
			}
		}
		if len(fresh) > 0 {
			admitted(fresh)
		}
	}
	for i := 0; i < steps; i++ {
		if len(freePIDs) > 0 && rng.Float64() < arrival {
			k := rng.IntN(len(freePIDs))
			n := freePIDs[k]
			freePIDs = slices.Delete(freePIDs, k, k+1)
			kind := simKinds[rng.IntN(len(simKinds))]
			size := kind.size * GiB
			job := &simJob{n: n, size: size, ramp: uniform(30, 480), label: kind.label, pid: f.pid(n)}
			job.peak = min(size, int64(float64(size)*kind.share*uniform(0.9, 1.05)))
			job.run = uniform(300, 2400)
			jobs[job.pid] = job
			order = append(order, job.pid)
			stats.asked++
			call(func() { f.ask(n, job.size, false, c, m("label", job.label, "expect", job.run)) })
		}
		f.now += step
		f.mono += step
		held := map[int]*Lease{}
		for _, x := range c.State.Leases {
			held[x.PID] = x
		}
		for _, pid := range slices.Clone(order) {
			job := jobs[pid]
			lease := held[pid]
			if lease == nil {
				continue
			}
			age := f.now - *lease.Granted
			if age >= job.run {
				delete(f.use, pid)
				delete(ceiling, lease.ID)
				call(func() { c.Handle(m("op", "release", "id", lease.ID, "code", 0.0)) })
				freePIDs = append(freePIDs, job.n)
				delete(jobs, pid)
				order = slices.DeleteFunc(order, func(p int) bool { return p == pid })
				stats.done++
				continue
			}
			want := int64(float64(job.peak) * math.Min(1, age/job.ramp) * (1 - uniform(0, 0.03)))
			limit, ok := ceiling[lease.ID]
			if !ok {
				limit = job.size
			}
			if inModel && want > limit {
				stats.clipped++
				want = limit
			}
			f.use[pid] = want
		}
		call(c.Tick)
		free := simRAM - f.base - usedNow()
		stats.minFree = min(stats.minFree, free)
		var sizes int64
		for _, x := range c.State.Leases {
			sizes += x.Mem
		}
		if sizes > simRAM-ReserveMem {
			stats.overCap++
			if inModel && free < simFloor() {
				// Overcommitted: the last admission was by measured use.
				t.Fatalf("seed %d: below the floor", seed)
			}
		}
	}
	return stats
}

func simTotals(t *testing.T, inModel bool) (off, on simStats) {
	f := newMfix(t)
	seeds := 12
	if v := os.Getenv("AGENT_COORD_SIM_SEEDS"); v != "" {
		seeds = int(mustParse(t, v))
	}
	totals := map[bool]*simStats{false: {minFree: simRAM}, true: {minFree: simRAM}}
	for seed := 0; seed < seeds; seed++ {
		for _, measured := range []bool{false, true} {
			s := simulate(f, uint64(seed), measured, inModel)
			a := totals[measured]
			a.done += s.done
			a.started += s.started
			a.clipped += s.clipped
			a.overCap += s.overCap
			a.asked += s.asked
			a.wait += s.wait
			a.minFree = min(a.minFree, s.minFree)
		}
	}
	if os.Getenv("AGENT_COORD_SIM_REPORT") != "" {
		for _, measured := range []bool{false, true} {
			t.Logf("in_model=%v measured=%v %+v", inModel, measured, *totals[measured])
		}
	}
	return *totals[false], *totals[true]
}

func mustParse(t *testing.T, s string) float64 {
	var v float64
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMeasuredRandomWorkloadsKeepTheFloorAndStartMore(t *testing.T) {
	off, on := simTotals(t, true)
	if on.started <= off.started || on.done <= off.done || on.overCap == 0 {
		t.Fatalf("off %+v on %+v", off, on) // overCap: some admissions were by measured use
	}
}

// Jobs grow as they like up to their caps (no clipping, so a job whose peak
// varies past its label's history is not held back): on these workloads
// free memory still never reaches the reserve.
func TestMeasuredRandomWorkloadsBeyondTheModel(t *testing.T) {
	off, on := simTotals(t, false)
	if on.done <= off.done || on.minFree <= ReserveMem {
		t.Fatalf("off %+v on %+v", off, on)
	}
}

// -------------------------------------------------- CommandMemoryTest (coordinator side)

func TestCommandMemoryGuardHitReachesOwnerHistoryAndJournal(t *testing.T) {
	f := newFixture(t)
	guard := &fakeGuard{batches: [][]GuardHit{{{Scope: "/agents.slice/agent-copilot-1000.scope",
		Owner: "mine", Cwd: "/my/worktree", Command: "npm test", RSS: 125 * MiB, Limit: 100 * MiB}}}}
	f.clock.freezeMono(1000)
	f.c = f.make(Options{CommandGuard: guard})
	journal := []string{}
	f.c.stderr = func(format string, args ...any) { journal = append(journal, fmt.Sprintf(format, args...)) }
	f.c.Tick()
	if !strings.Contains(strings.Join(journal, "\n"), "command RAM ceiling") {
		t.Fatal(journal)
	}
	messages := f.c.Handle(m("op", "inbox", "agent", "mine"))["messages"].([]*Message)
	assertEq(t, len(messages), 1)
	for _, value := range []string{"npm test", "/my/worktree", "125 MiB RSS", "100 MiB"} {
		if !strings.Contains(messages[0].Text, value) {
			t.Fatalf("%q lacks %q", messages[0].Text, value)
		}
	}
	assertEq(t, messages[0].From, "agent-coord")
	assertEq(t, len(f.c.Handle(m("op", "inbox", "agent", "other"))["messages"].([]*Message)), 0)
	info, err := os.Stat(f.state)
	if err != nil {
		t.Fatal(err)
	}
	if !windows { // no Unix modes on Windows
		assertEq(t, info.Mode().Perm(), os.FileMode(0o600))
	}
	events := f.history()
	assertEq(t, len(events), 1)
	e := events[0]
	assertEq(t, e["event"], any("command-memory-limit"))
	assertEq(t, e["agent"], any("mine"))
	assertEq(t, e["mem_peak"], any(float64(125*MiB)))
	assertEq(t, e["mem_limit"], any(float64(100*MiB)))
	data, _ := os.ReadFile(filepath.Join(f.dir, "history.jsonl"))
	if strings.Contains(string(data), "npm test") {
		t.Fatal("command line in the history")
	}

	// The guard is sampled every TrackInterval, and an escalation (no new
	// hit) logs nothing more.
	f.c.Tick()
	assertEq(t, len(guard.protected), 1)
	f.clock.advanceMono(TrackInterval + 1)
	f.c.Tick()
	assertEq(t, len(guard.protected), 2)
	assertEq(t, len(f.history()), 1)
}

func TestCommandMemoryGuardSparesLeaseRunners(t *testing.T) {
	f := newFixture(t)
	guard := &fakeGuard{}
	f.c = f.make(Options{CommandGuard: guard})
	f.ask(1)
	f.ask(1, m("agent", "b", "pid", 1.0, "running", true)) // a hold: its pid is not a runner
	f.c.Tick()
	if len(guard.protected) == 0 || !reflect.DeepEqual(guard.protected[0], map[int]bool{os.Getpid(): true}) {
		t.Fatal(guard.protected)
	}
}

// -------------------------------------------------- JobTelemetryTest

func TestJobRecordCarriesCgroupCountersAndWindowPeak(t *testing.T) {
	f := newJfix(t)
	r := f.ask(2, m("mem", gib(4), "label", "build", "repo", "proj"))
	f.groups[os.Getpid()] = map[string]bool{"/u/agent-coord-L1-1.scope": true}
	f.stats["/u/agent-coord-L1-1.scope"] = counters(0)
	f.tickAt(1000)
	f.stats["/u/agent-coord-L1-1.scope"] = counters(8_000_000)
	f.tickAt(1004) // 8 s of CPU in 4 s: 2 cores
	f.stats["/u/agent-coord-L1-1.scope"] = counters(10_000_000)
	f.tickAt(1010)
	f.age(r, 10, "granted")
	f.release(r, m("code", 0.0))
	recs := f.jobs()
	assertEq(t, len(recs), 1)
	rec := recs[0]
	got := []any{rec["id"], rec["as"], rec["lb"], rec["repo"], rec["c"], rec["m"], rec["x"]}
	want := []any{r["id"], "a", "build", "proj", 2.0, gib(4), 0.0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v != %v", got, want)
	}
	assertEq(t, rec["src"], any("cg"))
	assertEq(t, rec["cu"], any(7.5))
	assertEq(t, rec["cs"], any(2.5))
	assertNear(t, rec["ca"].(float64), 1.0, 0.05)
	assertEq(t, rec["cp"], any(2.0))
	got = []any{rec["mp"], rec["ok"], rec["oo"], rec["rb"], rec["wb"]}
	want = []any{gib(3), 0.0, 0.0, 10.0, 20.0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v != %v", got, want)
	}
	ps := map[string]any{"c": []any{1.0, 0.0}, "m": []any{2.0, 0.5}, "i": []any{0.0, 0.0}}
	if !reflect.DeepEqual(rec["ps"], ps) {
		t.Fatal(rec["ps"])
	}
	if _, ok := rec["sg"]; ok {
		t.Fatal(rec)
	}
	month := time.Unix(int64(rec["t"].(float64)), 0).UTC().Format("2006-01")
	if _, err := os.Stat(filepath.Join(f.dir, "jobs", month+".jsonl")); err != nil {
		t.Fatal(err)
	}
	// Short keys and no spaces keep a record small.
	if line, _ := json.Marshal(rec); len(line) >= 600 {
		t.Fatal(len(line))
	}
}

func TestJobCountersOfACollectedScopeAreKept(t *testing.T) {
	f := newJfix(t)
	r := f.ask(1)
	f.groups[os.Getpid()] = map[string]bool{"/s": true}
	f.stats["/s"] = counters(4_000_000, map[string]int64{"oom": 1, "oom_kill": 1})
	f.tickAt(1000)
	f.stats["/s"] = nil // systemd collected the scope when the job exited
	f.release(r, m("code", 137.0, "signal", 9.0))
	recs := f.jobs()
	assertEq(t, len(recs), 1)
	rec := recs[0]
	got := []any{rec["cu"], rec["ok"], rec["oo"], rec["sg"], rec["x"]}
	if !reflect.DeepEqual(got, []any{3.0, 1.0, 1.0, 9.0, 137.0}) {
		t.Fatal(got)
	}
}

func TestJobHoldFallsBackToTreeCPUTime(t *testing.T) {
	f := newJfix(t)
	cpu := map[int]float64{os.Getpid(): 100}
	f.c.cpuSeconds = func(pid int) (float64, bool) { v, ok := cpu[pid]; return v, ok }
	r := f.ask(2, m("running", true))
	f.tickAt(1000)
	cpu[os.Getpid()] = 112
	f.tickAt(1006)
	f.age(r, 6, "granted")
	f.release(r)
	recs := f.jobs()
	assertEq(t, len(recs), 1)
	rec := recs[0]
	got := []any{rec["src"], rec["hold"], rec["cu"], rec["cp"]}
	if !reflect.DeepEqual(got, []any{"tree", 1.0, 12.0, 2.0}) {
		t.Fatal(got)
	}
	assertNear(t, rec["ca"].(float64), 2.0, 0.05)
}

func TestJobExitCodesCountAsCrashSignalsOnlyForKnownOnes(t *testing.T) {
	f := newJfix(t)
	for _, tc := range []struct {
		code   float64
		signal any
	}{{134, 6.0}, {139, 11.0}, {149, nil}, {1, nil}} {
		r := f.ask(1)
		f.release(r, m("code", tc.code))
		recs := f.jobs()
		assertEq(t, recs[len(recs)-1]["sg"], tc.signal, tc.code)
	}
	got := f.release(f.ask(1), m("code", 134.0, "signal", 6.0))
	if !reflect.DeepEqual(got, reply{"released": true}) {
		t.Fatal(got)
	}
	var last map[string]any
	for _, e := range f.history() {
		if e["event"] == "ended" {
			last = e
		}
	}
	assertEq(t, last["signal"], any(6.0))
}

func TestJobGPUIsSampledOnlyForGPULockHolders(t *testing.T) {
	f := newJfix(t)
	plain := f.ask(1, m("label", "cpu"))
	gpu := f.ask(1, m("label", "gpu", "locks", []any{"gpu"}))
	f.gpu = &[2]float64{50, gib(2)}
	f.tickAt(1000)
	f.gpu = &[2]float64{90, gib(3)}
	f.tickAt(1000 + GPUSample/2) // too soon: not sampled
	f.tickAt(1000 + GPUSample)
	for _, r := range []reply{plain, gpu} {
		f.release(r, m("code", 0.0))
	}
	records := map[string]map[string]any{}
	for _, r := range f.jobs() {
		records[r["lb"].(string)] = r
	}
	if _, ok := records["cpu"]["gu"]; ok {
		t.Fatal(records["cpu"])
	}
	g := records["gpu"]
	if !reflect.DeepEqual([]any{g["gu"], g["gx"], g["gm"]}, []any{70.0, 90.0, gib(3)}) {
		t.Fatal(g)
	}
	if !reflect.DeepEqual(g["lk"], []any{"gpu"}) {
		t.Fatal(g["lk"])
	}
}

func TestJobDominantWaitReasonIsRecorded(t *testing.T) {
	f := newJfix(t)
	f.clock.freeze(100000)
	f.setBusy(8)
	r := f.ask(4)
	assertEq(t, f.poll(r), "waiting")
	f.clock.advance(100)
	f.setBusy(0)
	f.c.Handle(m("op", "ping"))
	assertEq(t, f.poll(r), "granted")
	f.clock.advance(30)
	f.release(r, m("code", 0.0))
	f.clock.wall = nil
	recs := f.jobs()
	assertEq(t, len(recs), 1)
	rec := recs[0]
	if !reflect.DeepEqual([]any{rec["w"], rec["wk"], rec["r"]}, []any{100.0, "cores", 30.0}) {
		t.Fatal(rec)
	}
	if _, ok := rec["wq"]; ok {
		t.Fatal(rec)
	}
}

func TestJobTelemetryCanBeTurnedOff(t *testing.T) {
	f := newJfix(t)
	f.c = f.make(Options{JobTelemetry: ptr(false)})
	f.release(f.ask(1), m("code", 0.0))
	assertEq(t, len(f.jobs()), 0)
}

func TestJobMonthsAreGzippedAndOldOnesDropped(t *testing.T) {
	f := newJfix(t)
	jobs := filepath.Join(f.dir, "jobs")
	if err := os.Mkdir(jobs, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, month := range []string{"2026-10", "2026-11"} {
		writeText(t, filepath.Join(jobs, month+".jsonl"), `{"id": "`+month+`", "t": 1}`+"\n")
	}
	writeGzip(t, filepath.Join(jobs, "2024-01.jsonl.gz"), `{"id": "old", "t": 1}`+"\n")
	if err := compactJobs(jobs, "2026-12", 24); err != nil {
		t.Fatal(err)
	}
	if got := dirNames(t, jobs); !slices.Equal(got, []string{"2026-10.jsonl.gz", "2026-11.jsonl.gz"}) {
		t.Fatal(got)
	}
	ids := []string{}
	for _, r := range readJobs(0, jobs) {
		ids = append(ids, r["id"].(string))
	}
	sort.Strings(ids)
	if !slices.Equal(ids, []string{"2026-10", "2026-11"}) {
		t.Fatal(ids)
	}
	// A record of a new month starts its file and compacts the rest.
	local := func(y int, mo time.Month, d int) float64 {
		return float64(time.Date(y, mo, d, 0, 0, 0, 0, time.Local).Unix())
	}
	f.c.appendJob(map[string]any{"id": "new", "t": local(2027, 1, 15)})
	if _, err := os.Stat(filepath.Join(jobs, "2027-01.jsonl")); err != nil {
		t.Fatal(err)
	}
	assertEq(t, len(readJobs(0, jobs)), 3)
	assertEq(t, readJobs(local(2026, 11, 2), jobs)[0]["id"], any("new"))
}

// -- private temp directories

func TestJobPrivateTmpIsMadeAtGrantAndRemovedAtRelease(t *testing.T) {
	f := newJfix(t)
	r := f.ask(1, m("private_tmp", true))
	ticket := f.c.Handle(m("op", "poll", "id", r["id"]))
	path, _ := ticket["tmp"].(string)
	assertEq(t, path, filepath.Join(f.dir, "tmp", r["id"].(string)))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !windows { // no Unix modes on Windows
		assertEq(t, info.Mode().Perm(), os.FileMode(0o700))
	}
	sub := filepath.Join(path, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	writeText(t, filepath.Join(sub, "big"), strings.Repeat("x", int(MiB)))
	if err := os.Chmod(sub, 0o500); err != nil { // a job's read-only directory still goes
		t.Fatal(err)
	}
	f.release(r, m("code", 137.0, "signal", 9.0))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("temp directory left", err)
	}
	recs := f.jobs()
	assertEq(t, len(recs), 1)
	if tb, _ := num(recs[0]["tb"]); tb < float64(MiB) {
		t.Fatal(recs[0])
	}
	assertEq(t, len(dirNames(t, filepath.Join(f.dir, "tmp"))), 0)
}

func TestJobPrivateTmpGoesWhenTheRunnerDies(t *testing.T) {
	f := newJfix(t)
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	r := f.ask(1, m("pid", float64(cmd.Process.Pid), "private_tmp", true))
	path := f.lease(r).Tmp
	if path == "" {
		t.Fatal("no private temp directory")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	f.c.Tick()
	f.jobs()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("temp directory left", err)
	}
}

func TestJobNoPrivateTmpUnlessAskedOrForAWaitingRequest(t *testing.T) {
	f := newJfix(t)
	if _, ok := f.c.Handle(m("op", "poll", "id", f.ask(1)["id"]))["tmp"]; ok {
		t.Fatal("tmp without private_tmp")
	}
	f.setBusy(8)
	waiting := f.ask(4, m("private_tmp", true))
	assertEq(t, f.lease(waiting).Tmp, "")
	f.release(waiting)
	f.jobs()
	if _, err := os.Stat(filepath.Join(f.dir, "tmp", waiting["id"].(string))); !os.IsNotExist(err) {
		t.Fatal("waiting request got a temp directory")
	}
}

func TestJobUnsafeRootGetsNoPrivateTmp(t *testing.T) {
	f := newJfix(t)
	target := filepath.Join(f.dir, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(f.dir, "tmp")); err != nil {
		t.Fatal(err)
	}
	r := f.ask(1, m("private_tmp", true))
	assertEq(t, f.lease(r).Tmp, "")
	assertEq(t, len(dirNames(t, target)), 0)
	assertEq(t, privateTmp("../x", filepath.Join(f.dir, "root")), "")
}

func TestJobStartupSweepsDirsOfGoneLeasesOnly(t *testing.T) {
	f := newJfix(t)
	live := f.ask(1, m("private_tmp", true))
	root := filepath.Join(f.dir, "tmp")
	for _, name := range []string{"L999", ".gone-L5", "not-a-lease"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		writeText(t, filepath.Join(root, name, "f"), "x")
	}
	f.c.save()
	f.make(Options{})
	want := []string{live["id"].(string), "not-a-lease"}
	sort.Strings(want)
	if got := dirNames(t, root); !slices.Equal(got, want) {
		t.Fatal(got)
	}
}

func TestJobSharedServiceAloneUsesTheSharedRoot(t *testing.T) {
	f := newJfix(t)
	assertEq(t, f.c.tmpRoot, filepath.Join(f.dir, "tmp"))
	oldState, oldRoot := defaultStateFile, TmpRoot
	t.Cleanup(func() { defaultStateFile, TmpRoot = oldState, oldRoot })
	// A stand-in shared root: the constructor sweeps it.
	defaultStateFile, TmpRoot = f.state, filepath.Join(t.TempDir(), "shared")
	assertEq(t, f.make(Options{}).tmpRoot, TmpRoot)
}

// -- tuning

func TestJobLearnedClaimAdmitsALabelThatUsesLessThanItAsks(t *testing.T) {
	f := newJfix(t)
	f.writeHistory("build", 5, 4, 1.0, 120, "a")
	f.setBusy(6)
	r := f.ask(4, m("label", "build"))
	assertEq(t, f.poll(r), "granted")
	assertNear(t, f.c.reservedCPU(f.c.State.Leases), 1.15, 1e-7)
	assertEq(t, f.ask(4, m("label", "unknown"))["state"], any("waiting"))
}

func TestJobLearnedClaimNeedsEnoughLongRunsAndSkipsGuaranteedLeases(t *testing.T) {
	f := newJfix(t)
	f.writeHistory("few", 4, 4, 1.0, 120, "a")
	f.writeHistory("short", 5, 4, 1.0, 10, "a")
	f.writeHistory("build", 5, 4, 1.0, 120, "a")
	f.setBusy(6)
	assertEq(t, f.ask(4, m("label", "few"))["state"], any("waiting"))
	assertEq(t, f.ask(4, m("label", "short"))["state"], any("waiting"))
	for _, x := range []*Lease{
		{Label: "build", Agent: "a", Headroom: 1},
		{Label: "build", Agent: "a", ExclusiveLocks: []string{"gpu"}},
		{Label: "build", Agent: "a", IO: true},
	} {
		if v, ok := f.c.learnedCores(x); ok {
			t.Fatal(v, x)
		}
	}
	v, ok := f.c.learnedCores(&Lease{Label: "build", Agent: "b"})
	if !ok {
		t.Fatal("no learned claim for another agent")
	}
	assertNear(t, v, 1.15, 1e-7)
	f.c = f.make(Options{LearnedCPU: ptr(false)})
	if v, ok := f.c.learnedCores(&Lease{Label: "build", Agent: "a"}); ok {
		t.Fatal(v)
	}
}

func TestJobCheckUsesTheLearnedClaim(t *testing.T) {
	f := newJfix(t)
	f.writeHistory("build", 5, 4, 1.0, 120, "a")
	f.setBusy(6)
	r := f.c.Handle(m("op", "check", "cores", 4.0, "mem", gib(1), "label", "build", "agent", "a"))
	if r["ok"] != true {
		t.Fatal(r)
	}
}

func TestJobOvercommitNeedsLowCPUPressure(t *testing.T) {
	f := newJfix(t)
	f.busy = 6
	f.c.Tick()
	f.c.busy = 6
	assertEq(t, f.ask(4, m("label", "p1"))["state"], any("waiting")) // no pressure reading
	f.c.Handle(m("op", "release", "id", f.c.State.Queue[0].ID))
	f.psi = ptr(CPUPSILimit + 1)
	f.c.Tick()
	f.c.busy = 6
	assertEq(t, f.ask(4, m("label", "p2"))["state"], any("waiting"))
	f.c.Handle(m("op", "release", "id", f.c.State.Queue[0].ID))
	f.psi = ptr(1.0)
	f.c.Tick()
	f.c.busy = 6
	assertEq(t, f.ask(4, m("label", "p3"))["state"], any("granted")) // 6 + 4 <= 8 x 1.25
	assertEq(t, f.ask(1, m("label", "p4", "headroom", 1.0))["state"], any("waiting"))
}

func TestJobNoOvercommitBesideAGuaranteedLease(t *testing.T) {
	f := newJfix(t)
	f.psi = ptr(1.0)
	f.c.Tick()
	f.ask(2, m("label", "timing", "exclusive_locks", []any{"gpu"}, "locks", []any{"gpu"}))
	f.c.busy = 5 // 2 of them outside load the timing run's idle size absorbs: 3 + 2 + 4 > 8
	assertEq(t, f.ask(4, m("label", "cpu"))["state"], any("waiting"))
	f.c = f.make(Options{CPUOvercommit: ptr(1.0)})
	f.c.cpuPSI, f.c.busy = ptr(1.0), 4.5
	assertEq(t, f.ask(4, m("label", "cpu"))["state"], any("waiting"))
}

func TestJobWarmingLeaseCountsOnce(t *testing.T) {
	f := newJfix(t)
	first := f.ask(4, m("label", "warm"))
	f.c.ownCores[first["id"].(string)] = 3
	f.c.busy = 3
	assertEq(t, f.ask(4, m("label", "next"))["state"], any("granted"))
	f.c = f.make(Options{WarmupOnce: ptr(false)})
	f.c.State.Leases = nil
	first = f.ask(4, m("label", "warm"))
	f.c.ownCores[first["id"].(string)] = 3
	f.c.busy = 3
	assertEq(t, f.ask(4, m("label", "next"))["state"], any("waiting"))
}

// -------------------------------------------------- NoticeOpTest (test_lease_caps.py)

func TestNoticeReachesTheLeaseOwnerFromAgentCoord(t *testing.T) {
	f := newFixture(t)
	r := f.ask(1, m("label", "job"))
	if _, ok := f.c.Handle(m("op", "notice", "id", r["id"], "text", "over"))["sent"]; !ok {
		t.Fatal("notice not sent")
	}
	if _, ok := f.c.Handle(m("op", "notice", "id", "nope", "text", "over"))["error"]; !ok {
		t.Fatal("notice to no lease")
	}
	found := false
	for _, msg := range f.c.Handle(m("op", "inbox", "agent", "a"))["messages"].([]*Message) {
		found = found || (msg.From == "agent-coord" && msg.Text == "over")
	}
	if !found {
		t.Fatal("no notice in the inbox")
	}
}
