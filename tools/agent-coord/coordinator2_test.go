package main

// Ports of test_agent_coord.py CoordinatorTest, from stuck_head through
// test_history_rotates_by_size.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

var stuckWait = StuckAfter + 1

func gpuLocks() []any { return []any{"gpu"} }

func TestStuckHeadThatNoLeaseEndWouldHelpIsPassed(t *testing.T) {
	f := newFixture(t)
	f.stuckHead(10*GiB, gib(11), gpuLocks(), stuckWait)
	assertEq(t, state(f.ask(2, m("mem", gib(2), "agent", "c", "locks", gpuLocks()))), "granted")
}

func TestStuckHeadIsToldOnce(t *testing.T) {
	f := newFixture(t)
	head := f.stuckHead(10*GiB, gib(11), gpuLocks(), stuckWait)
	f.c.Tick()
	f.c.Tick()
	inbox := f.c.Handle(m("op", "inbox", "agent", "big"))["messages"].([]*Message)
	told := []*Message{}
	for _, msg := range inbox {
		if containsStr(msg.Text, head["id"].(string)) {
			told = append(told, msg)
		}
	}
	assertEq(t, len(told), 1)
	assertContains(t, told[0].Text, "even if every lease ended")
}

func containsStr(s, sub string) bool { return len(sub) > 0 && indexStr(s, sub) >= 0 }

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestHeadShortOfMemoryKeepsItsPlaceAtFirst(t *testing.T) {
	f := newFixture(t)
	f.stuckHead(10*GiB, gib(11), gpuLocks(), 0)
	assertEq(t, state(f.ask(2, m("mem", gib(2), "agent", "c"))), "waiting")
}

func TestHeadThatALeaseEndWouldFreeIsNotStuck(t *testing.T) {
	f := newFixture(t)
	f.ask(2, m("mem", gib(4), "agent", "holder")) // really holds its 4 GiB
	f.c.footprint = func(int) int64 { return 4 * GiB }
	f.stuckHead(13*GiB, gib(11), gpuLocks(), stuckWait) // 9 usable now, 13 once the lease ends
	assertEq(t, state(f.ask(1, m("mem", gib(2), "agent", "c"))), "waiting")
}

func TestLeaseCountsOnlyWhatItReallyHolds(t *testing.T) {
	f := newFixture(t)
	f.ask(2, m("mem", gib(4), "agent", "holder"))
	f.c.footprint = func(int) int64 { return GiB / 8 }
	f.stuckHead(13*GiB, gib(11), gpuLocks(), stuckWait)
	assertEq(t, state(f.ask(1, m("mem", gib(2), "agent", "c"))), "granted")
}

func TestLeaseNeverCountsForMoreThanItsSize(t *testing.T) {
	f := newFixture(t)
	f.ask(2, m("mem", gib(1), "agent", "holder"))
	f.c.footprint = func(int) int64 { return 8 * GiB }
	f.stuckHead(13*GiB, gib(11), gpuLocks(), stuckWait)
	assertEq(t, state(f.ask(1, m("mem", gib(2), "agent", "c"))), "granted")
}

func TestStuckHeadTakesItsTurnAgainOnceItWouldFit(t *testing.T) {
	f := newFixture(t)
	f.stuckHead(10*GiB, gib(11), gpuLocks(), stuckWait)
	f.available = 15*GiB + GiB/2
	f.c.Tick()
	labels := []string{}
	for _, x := range f.c.State.Leases {
		labels = append(labels, x.Label)
	}
	eqStrings(t, labels, []string{"big job"})
}

func TestLineBehindAStuckHeadStaysInOrder(t *testing.T) {
	f := newFixture(t)
	f.ask(5, m("mem", gib(1), "agent", "holder"))
	f.stuckHead(10*GiB, gib(11), []any{}, stuckWait)
	f.busy = 5.0
	f.c.Tick()
	assertEq(t, state(f.ask(5, m("mem", gib(1), "agent", "second"))), "waiting")
	assertEq(t, state(f.ask(2, m("mem", gib(2), "agent", "third"))), "waiting")
}

func TestStuckHeadDoesNotLetRequestsPastAWaitingExclusive(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("agent", "holder"))
	assertEq(t, state(f.ask(1, m("agent", "whole", "exclusive", true))), "waiting")
	f.c.State.Queue[0].Asked -= ExclusivePassWindow + 1
	f.available = 10 * GiB
	f.c.Tick()
	big := f.ask(4, m("mem", gib(11), "agent", "big"))
	assertEq(t, state(big), "waiting")
	f.c.State.Queue[1].Asked -= StuckAfter + 1
	assertEq(t, state(f.ask(1, m("mem", float64(GiB/2), "agent", "c"))), "waiting")
}

func TestExclusiveRequestShortOfMemoryIsNeverStuck(t *testing.T) {
	f := newFixture(t)
	f.available = 10 * GiB
	f.c.Tick()
	f.ask(1, m("agent", "holder"))
	assertEq(t, state(f.ask(1, m("mem", gib(11), "agent", "whole", "exclusive", true))), "waiting")
	f.c.State.Queue[0].Asked -= StuckAfter + 1
	assertEq(t, f.c.stuck(f.c.State.Queue[0]), false)
}

func TestSmallRequestsPassAWaitingExclusiveHead(t *testing.T) {
	f := newFixture(t)
	f.ask(4)
	perf := f.ask(2, m("agent", "perf", "exclusive", true))
	assertEq(t, state(perf), "waiting")
	small := f.ask(SmallCores, m("mem", float64(SmallMem), "agent", "small"))
	assertEq(t, state(small), "granted")
	// Bigger than small: stays behind the exclusive request.
	assertEq(t, state(f.ask(SmallCores+1, m("agent", "c"))), "waiting")
	assertEq(t, state(f.ask(1, m("mem", float64(SmallMem+GiB), "agent", "d"))), "waiting")
	// Other exclusive requests never overtake.
	assertEq(t, state(f.ask(1, m("agent", "perf2", "exclusive", true))), "waiting")
	// The exclusive one waits for the small one too, then starts.
	f.release(small)
	f.release(reply{"id": f.c.State.Leases[0].ID})
	assertEq(t, f.poll(perf), "granted")
}

func TestSmallRequestsStopPassingAnExclusiveHeadAfterTheWindow(t *testing.T) {
	f := newFixture(t)
	f.ask(4)
	perf := f.ask(2, m("agent", "perf", "exclusive", true))
	f.age(perf, ExclusivePassWindow+1, "")
	r := f.ask(1, m("mem", float64(GiB/2), "agent", "c"))
	assertEq(t, state(r), "waiting")
	assertContains(t, r["reason"], "1 request(s) ahead")
	assertEq(t, f.c.Handle(m("op", "check", "cores", 1.0, "mem", gib(1)))["ok"], any(false))
}

func TestSmallRequestsSharingTheExclusiveHeadsLockWait(t *testing.T) {
	f := newFixture(t)
	f.ask(4)
	f.ask(2, m("agent", "perf", "exclusive", true, "locks", gpuLocks()))
	assertEq(t, state(f.ask(1, m("agent", "c", "locks", gpuLocks()))), "waiting")
	assertEq(t, state(f.ask(1, m("agent", "d", "locks", []any{"nas"}))), "granted")
}

func TestCheckKnowsSmallRequestsMayPassAnExclusiveHead(t *testing.T) {
	f := newFixture(t)
	f.ask(4)
	f.ask(2, m("agent", "perf", "exclusive", true))
	assertEq(t, f.fits(2), true)
	assertEq(t, f.fits(3), false)
}

func TestOnlySmallRequestsPassAnExclusiveRequestDeeperInLine(t *testing.T) {
	f := newFixture(t)
	f.ask(2, m("mem", gib(4), "agent", "gpu1", "locks", gpuLocks()))
	assertEq(t, state(f.ask(2, m("agent", "gpu2", "locks", gpuLocks()))), "waiting")
	perf := f.ask(1, m("agent", "perf", "exclusive", true))
	// Would pass the lock-waiting head, but not the exclusive one behind it.
	assertEq(t, state(f.ask(3, m("agent", "cpu"))), "waiting")
	assertEq(t, state(f.ask(1, m("agent", "tiny"))), "granted")
	f.age(perf, ExclusivePassWindow+1, "")
	assertEq(t, state(f.ask(1, m("agent", "tiny2"))), "waiting")
}

func TestExclusiveLockWaitsForTheLockNotForCPULeases(t *testing.T) {
	f := newFixture(t)
	cpu := f.ask(3, m("agent", "cpu"))
	gpu := f.ask(1, m("agent", "gpu1", "locks", gpuLocks()))
	timed := f.ask(2, m("agent", "perf", "exclusive_locks", gpuLocks()))
	assertEq(t, state(timed), "waiting")
	assertContains(t, timed["reason"], "gpu is held by gpu1")
	f.release(gpu)
	assertEq(t, f.poll(timed), "granted") // beside the CPU lease
	assertEq(t, f.poll(cpu), "granted")
	// The lock stays its own; CPU-only work still runs beside it.
	assertEq(t, state(f.ask(1, m("agent", "gpu2", "locks", gpuLocks()))), "waiting")
	if _, ok := f.c.Handle(m("op", "lock", "agent", "x", "name", "gpu", "reason", "r"))["error"]; !ok {
		t.Fatal("lock of a held exclusive lock should fail")
	}
	assertEq(t, state(f.ask(1, m("agent", "cpu2"))), "granted")
	status := f.c.Handle(m("op", "status"))
	got := [][]any{}
	for _, x := range status["leases"].([]map[string]any) {
		if l, ok := x["exclusive_locks"].([]any); ok && len(l) > 0 {
			got = append(got, l)
		}
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != "gpu" {
		t.Fatalf("exclusive locks in status: %v", got)
	}
}

func TestExclusiveLockCoresAreGuaranteedAfterWarmup(t *testing.T) {
	f := newFixture(t)
	timed := f.ask(4, m("agent", "perf", "exclusive_locks", gpuLocks()))
	plain := f.ask(2, m("agent", "plain", "locks", []any{"nas"}))
	for _, l := range []reply{timed, plain} {
		f.age(l, Warmup+1, "granted")
	}
	f.setBusy(1.0) // both measured at a core in total
	// Measured: 1 busy + perf's 4 guaranteed; plain counts as measured.
	assertEq(t, state(f.ask(3, m("agent", "c"))), "granted")
	assertEq(t, state(f.ask(1, m("agent", "d"))), "waiting") // c warms up
}

func TestReservedLeaseCoresCountInFull(t *testing.T) {
	f := newFixture(t)
	reserved := f.ask(4, m("agent", "handover", "reserve", true, "expect", 600.0))
	plain := f.ask(2, m("agent", "plain"))
	for _, l := range []reply{reserved, plain} {
		f.age(l, Warmup+1, "granted")
	}
	assertEq(t, f.c.reservedCPU(f.c.State.Leases), 4.0)
	once := f.c.countedOnce()
	if len(once) != 1 || !once[reserved["id"].(string)] {
		t.Fatalf("counted once: %v", once)
	}
	f.setBusy(0) // neither uses any CPU
	// 0 measured + 4 reserved: 4 cores left, not 8.
	assertEq(t, state(f.ask(4, m("agent", "c"))), "granted")
	assertEq(t, state(f.ask(1, m("agent", "d"))), "waiting")
	status := f.c.Handle(m("op", "status"))
	ids := []string{}
	for _, x := range status["leases"].([]map[string]any) {
		if truthy(x["reserve"]) {
			ids = append(ids, x["id"].(string))
		}
	}
	eqStrings(t, ids, []string{reserved["id"].(string)})
}

func TestIdleReservedExclusiveLockIsNeverBorrowed(t *testing.T) {
	f := newFixture(t)
	f.configure(8, 16, nil)
	reserved := f.ask(6, m("agent", "handover", "exclusive_locks", gpuLocks(), "reserve", true, "expect", 600.0))
	f.age(reserved, Warmup+1, "granted")
	f.c.hooks.exclusiveIdle = func(*Lease, string, float64) (bool, bool) { return true, true }
	// An ordinary idle exclusive-lock lease of 6 cores would lend them.
	assertEq(t, state(f.ask(2, m("agent", "small1"))), "granted")
	assertEq(t, state(f.ask(1, m("agent", "small2"))), "waiting")
	f.c.hooks.exclusiveIdle = nil
	lease := f.c.State.Leases[0]
	lease.ExclusiveUsage = map[string]*Usage{"gpu": {SampleAt: ptr(0.0), IdleSince: ptr(0.0), Busy: ptr(false)}}
	lease.Granted = ptr(0.0)
	posted := 0
	f.c.hooks.post = func(string, string, string) bool { posted++; return true }
	f.c.monitorExclusive(ExclusiveIdleAfter+1e6, ptr(0.0))
	assertEq(t, posted, 0)
	assertEq(t, len(lease.ExclusiveWarnings), 0)
}

func TestReserveNeedsExpectAndRefusesIO(t *testing.T) {
	// The CLI half (ac.main refusing these flags) belongs to the CLI tests.
	f := newFixture(t)
	assertContains(t, f.ask(1, m("reserve", true))["error"], "--expect")
	assertContains(t, f.ask(1, m("reserve", true, "io", true, "expect", 60.0))["error"], "--io")
}

func TestPriorityJoinsAheadOfPlainRequestsAndNeverPreempts(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(6, m("agent", "holder", "expect", 600.0))
	plain := f.ask(5, m("agent", "worker"))
	first := f.ask(4, m("agent", "ship", "priority", "ship"))
	second := f.ask(4, m("agent", "ship2", "priority", "ship"))
	eqStrings(t, []string{state(first), state(second)}, []string{"waiting", "waiting"})
	assertEq(t, f.poll(holder), "granted") // running leases are never pre-empted
	eqStrings(t, f.queueIDs(), []string{first["id"].(string), second["id"].(string), plain["id"].(string)})
	if f.c.State.Queue[2].HeadSince != nil {
		t.Fatal("displaced head kept head_since")
	}
	assertContains(t, f.c.Handle(m("op", "poll", "id", plain["id"]))["reason"], "2 request(s) ahead")
	status := f.c.Handle(m("op", "status"))
	prios := []string{}
	for _, x := range status["queue"].([]map[string]any) {
		p, _ := x["priority"].(string)
		prios = append(prios, p)
	}
	eqStrings(t, prios, []string{"ship", "ship", ""})
	reqs := []string{}
	for _, e := range eventsOf(f.history(), "requested") {
		p, _ := e["priority"].(string)
		reqs = append(reqs, p)
	}
	eqStrings(t, reqs, []string{"", "", "ship", "ship"})
	f.release(holder)
	eqStrings(t, []string{f.poll(first), f.poll(second), f.poll(plain)}, []string{"granted", "granted", "waiting"})
}

func TestTinyJobsPassAPriorityHeadOnlyWithoutDelayingIt(t *testing.T) {
	f := newFixture(t)
	f.ask(7, m("agent", "holder", "expect", 600.0))
	f.ask(8, m("agent", "ship", "priority", "ship"))
	held := f.ask(1, m("agent", "tiny", "expect", 3600.0))
	assertEq(t, state(held), "waiting")
	assertContains(t, held["reason"], "ship priority")
	assertEq(t, state(f.ask(1, m("agent", "quick", "expect", 60.0))), "granted")
}

func TestTinyJobPassesAPlainHeadUnchanged(t *testing.T) {
	f := newFixture(t)
	f.ask(7, m("agent", "holder", "expect", 600.0))
	f.ask(8, m("agent", "big"))
	assertEq(t, state(f.ask(1, m("agent", "tiny", "expect", 3600.0))), "granted")
}

func TestBackfillSparesEveryWaitingPriorityRequest(t *testing.T) {
	f := newFixture(t)
	f.ask(7, m("agent", "holder", "expect", 600.0))
	f.ask(4, m("agent", "ship", "priority", "ship"))
	f.ask(4, m("agent", "ship", "priority", "ship"))
	held := f.ask(1, m("agent", "tiny", "expect", 3600.0))
	assertEq(t, state(held), "waiting")
	assertContains(t, held["reason"], "ship priority")
	assertEq(t, state(f.ask(1, m("agent", "quick", "expect", 60.0))), "granted")
	assertEq(t, state(f.ask(1, m("agent", "disk", "expect", 1.0, "disk", map[string]any{"/": gib(1)}))), "waiting")
}

func TestPriorityWaitsBehindAnExclusiveRequestPastItsPassWindow(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("agent", "holder", "expect", 600.0))
	late := f.ask(1, m("agent", "late", "exclusive", true))
	f.age(late, ExclusivePassWindow+1, "")
	young := f.ask(1, m("agent", "young", "exclusive", true))
	ship := f.ask(2, m("agent", "ship", "priority", "ship"))
	eqStrings(t, f.queueIDs(), []string{late["id"].(string), ship["id"].(string), young["id"].(string)})
	assertEq(t, state(ship), "waiting")
	assertContains(t, f.c.Handle(m("op", "poll", "id", ship["id"]))["reason"], "exclusive")
}

func TestBackfillSparesTheFirstShipNotOnlyTheWaitingGroup(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("agent", "h1", "expect", 600.0))
	f.ask(3, m("agent", "h2", "expect", 1200.0))
	f.ask(5, m("agent", "ship-a", "priority", "ship"))
	f.ask(3, m("agent", "ship-b", "priority", "ship"))
	held := f.ask(1, m("agent", "tiny", "expect", 900.0))
	assertEq(t, state(held), "waiting")
	assertContains(t, held["reason"], "ship priority")
}

func TestATinyShortJobPassesAShipWithoutAProjectedStart(t *testing.T) {
	f := newFixture(t)
	f.ask(7, m("agent", "holder", "expect", 600.0))
	f.c.hooks.projection = func(*Lease) (*float64, []*Lease, bool) { return nil, nil, true }
	ship := f.ask(8, m("agent", "ship", "priority", "ship"))
	assertEq(t, state(f.ask(1, m("agent", "long", "expect", 3600.0))), "waiting")
	quick := f.ask(1, m("agent", "quick", "expect", 60.0))
	f.c.hooks.projection = nil
	assertEq(t, state(quick), "granted")
	assertEq(t, f.lease(quick).BackfillHead, ship["id"].(string)) // overrun tracking applies
}

func TestABackfillPastAShipHeadRecordsItForOverrunTracking(t *testing.T) {
	f := newFixture(t)
	f.ask(7, m("agent", "holder", "expect", 600.0))
	ship := f.ask(8, m("agent", "ship", "priority", "ship"))
	quick := f.ask(1, m("agent", "quick", "expect", 60.0))
	assertEq(t, f.lease(quick).BackfillHead, ship["id"].(string))
	if f.c.State.Queue[0].ProjectedStart == nil {
		t.Fatal("head has no projected_start")
	}
}

func TestCheckWithPriorityIgnoresPlainRequestsInLine(t *testing.T) {
	f := newFixture(t)
	f.ask(6, m("agent", "holder", "expect", 600.0))
	f.ask(7, m("agent", "worker"))
	check := func(priority bool) bool {
		req := m("op", "check", "cores", 2.0, "mem", gib(1))
		if priority {
			req["priority"] = "ship"
		}
		return f.c.Handle(req)["ok"].(bool)
	}
	assertEq(t, check(false), false)
	assertEq(t, check(true), true)
	f.ask(7, m("agent", "ship", "priority", "ship"))
	assertEq(t, check(true), false)
}

func TestUnknownPriorityIsRefused(t *testing.T) {
	// The CLI half (ac.main refusing --priority) belongs to the CLI tests.
	f := newFixture(t)
	assertContains(t, f.ask(1, m("priority", "urgent"))["error"], "unknown priority")
	assertContains(t, f.c.Handle(m("op", "check", "cores", 1.0, "mem", gib(1), "priority", "urgent"))["error"],
		"unknown priority")
	assertEq(t, len(f.c.State.Queue), 0)
}

func TestExclusiveLockLeaseIsNotCountedTwice(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 1, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 8.5}, nil, nil)
	assertAlmost(t, f.freeCores(), 3.5, 1) // 12 - 8 - 0.5, not -4.5
	f.assertAdmissible(2.5)                // less 1 of headroom
	waiting := f.ask(4, m("agent", "cpu4"))
	assertEq(t, state(waiting), "waiting")
	f.release(waiting)
	assertEq(t, state(f.ask(2, m("agent", "cpu2"))), "granted")
}

func TestUseAboveAnExclusiveLockLeasesSizeCountsAsLoad(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 1, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 9.5}, nil, nil)
	f.assertAdmissible(1.5)
}

func TestUncappedHeldExclusiveLockLeaseAboveItsSize(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 1, 0, m("running", true))
	f.measureLeases(map[int]float64{os.Getpid(): 11.0}, nil, nil)
	f.assertAdmissible(0.0)
}

func TestExclusiveLockLeaseBelowItsSizeKeepsItsCores(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 0, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 3.0}, nil, nil)
	assertAlmost(t, f.freeCores(), 4.0, 1)
	f.assertAdmissible(4.0)
}

func TestTwoExclusiveLockLeasesCountOnceEach(t *testing.T) {
	f := newFixture(t)
	f.configure(12, 58, nil)
	gpu := f.ask(4, m("agent", "gpu", "exclusive_locks", gpuLocks(), "pid", float64(os.Getpid())))
	nas := f.ask(3, m("agent", "nas", "exclusive_locks", []any{"nas"}, "pid", float64(os.Getppid())))
	for _, l := range []reply{gpu, nas} {
		f.age(l, Warmup+1, "granted")
	}
	f.measureLeases(map[int]float64{os.Getpid(): 4.0, os.Getppid(): 3.0}, nil, nil)
	assertAlmost(t, f.freeCores(), 5.0, 1)
	f.assertAdmissible(5.0)
}

func TestExclusiveLockLeasePlusUnleasedLoad(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 0, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 8.0}, ptr(10.0), nil)
	assertAlmost(t, f.freeCores(), 2.0, 1)
	f.assertAdmissible(2.0)
}

func TestExclusiveLockLeaseWorkingOutsideItsTreeCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.timed(6, 0, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 0.0}, ptr(6.9), nil)
	assertAlmost(t, f.freeCores(), 5.1, 1)
	f.assertAdmissible(5.1)
}

func TestIdleExclusiveLockLeaseKeepsItsCoresReserved(t *testing.T) {
	f := newFixture(t)
	f.timed(6, 0, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 0.0}, ptr(0.0), nil)
	assertAlmost(t, f.freeCores(), 6.0, 1)
	f.assertAdmissible(6.0)
}

func TestOrdinaryLeaseWorkingInAContainerCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.configure(12, 58, nil)
	job := f.ask(4, m("agent", "docker", "pid", float64(os.Getppid())))
	f.age(job, Warmup+1, "granted")
	f.measureLeases(map[int]float64{os.Getppid(): 0.0}, ptr(5.0), nil)
	assertAlmost(t, f.freeCores(), 7.0, 1)
	assertAlmost(t, f.c.Handle(m("op", "status"))["unleased_cores"].(float64), 1.0, 1)
	f.assertAdmissible(7.0)
}

func TestIdleExclusiveLeaseBesideAnOrdinaryLeaseInAContainer(t *testing.T) {
	f := newFixture(t)
	f.timed(6, 0, 0, nil)
	job := f.ask(4, m("agent", "docker", "pid", float64(os.Getppid())))
	f.age(job, Warmup+1, "granted")
	f.measureLeases(map[int]float64{os.Getpid(): 0.0, os.Getppid(): 0.0}, ptr(4.0), nil)
	assertAlmost(t, f.freeCores(), 2.0, 1)
	f.assertAdmissible(2.0)
}

func TestOrdinaryLeaseInsideAnExclusiveLockLeasesTree(t *testing.T) {
	f := newFixture(t)
	outer, inner := os.Getpid(), os.Getppid()
	f.timed(8, 0, outer, nil)
	job := f.ask(2, m("agent", "inner", "pid", float64(inner)))
	f.age(job, Warmup+1, "granted")
	f.measureLeases(map[int]float64{outer: 10.0, inner: 2.0}, ptr(10.0), map[int][]int{outer: {outer, inner}})
	assertAlmost(t, f.freeCores(), 2.0, 1)
	f.assertAdmissible(2.0)
}

func TestNestedExclusiveLockLeasesAreMeasuredOnce(t *testing.T) {
	f := newFixture(t)
	outer, inner := os.Getpid(), os.Getppid()
	f.timed(6, 0, outer, nil)
	job := f.ask(2, m("agent", "perf", "exclusive_locks", []any{"nas"}, "pid", float64(inner)))
	f.age(job, Warmup+1, "granted")
	// The outer tree's measurement includes the inner one (6 + 2 = 8). Per
	// outermost tree, its use up to both sizes comes off, once.
	f.measureLeases(map[int]float64{outer: 8.0, inner: 2.0}, ptr(9.0), map[int][]int{outer: {outer, inner}})
	// 6 + 2 reserved; 9 busy less the tree's 8: 1 of other work.
	assertAlmost(t, f.freeCores(), 3.0, 1)
}

func TestARampingExclusiveLockLeaseIsNotOverSubtracted(t *testing.T) {
	f := newFixture(t)
	f.timed(8, 0, 0, nil)
	f.measureLeases(map[int]float64{os.Getpid(): 2.0}, nil, nil)
	f.clock.freezeMono(9000)
	cpu := map[int]float64{os.Getpid(): 0}
	f.c.cpuSeconds = func(pid int) (float64, bool) { v, ok := cpu[pid]; return v, ok }
	f.c.Tick()
	f.clock.advanceMono(4)
	cpu[os.Getpid()] += 8 * 4 // jumps to 8
	f.busy = 8.0
	f.c.Tick()
	f.clock.mono = nil
	if f.c.ownCores[f.c.State.Leases[0].ID] > f.c.busy+1e-9 {
		t.Fatalf("own cores %v > busy %v", f.c.ownCores[f.c.State.Leases[0].ID], f.c.busy)
	}
	if fc := f.freeCores(); fc > 4.0+0.01 {
		t.Fatalf("free cores %v", fc)
	}
}

func TestExclusiveLockAndExclusiveTogetherAreRefused(t *testing.T) {
	f := newFixture(t)
	if _, ok := f.ask(1, m("exclusive", true, "exclusive_locks", gpuLocks()))["error"]; !ok {
		t.Fatal("expected an error")
	}
}

func TestHeadroomKeepsCoresUnclaimedWhileItRuns(t *testing.T) {
	f := newFixture(t)
	timed := f.ask(2, m("agent", "perf", "exclusive_locks", gpuLocks(), "headroom", 4.0))
	assertEq(t, state(timed), "granted")
	refused := f.ask(3, m("agent", "c")) // 2 + 3 + 4 > 8
	assertEq(t, state(refused), "waiting")
	assertContains(t, refused["reason"], "kept free for perf's lease")
	f.release(refused)
	assertEq(t, state(f.ask(2, m("agent", "d"))), "granted") // 2 + 2 + 4 = 8
	f.release(timed)
	assertEq(t, state(f.ask(3, m("agent", "e"))), "granted")
}

func TestHeadroomWaitsToStartUntilItIsFree(t *testing.T) {
	f := newFixture(t)
	first := f.ask(5)
	timed := f.ask(2, m("agent", "perf", "exclusive_locks", gpuLocks(), "headroom", 2.0))
	assertEq(t, state(timed), "waiting")
	assertContains(t, timed["reason"], "kept free for this request")
	f.release(first)
	assertEq(t, f.poll(timed), "granted")
}

func TestHeadroomBeyondTheComputerIsRefused(t *testing.T) {
	f := newFixture(t)
	if _, ok := f.ask(6, m("headroom", 4.0))["error"]; !ok {
		t.Fatal("expected an error")
	}
}

func TestStateFromAnOlderVersionStillLoads(t *testing.T) {
	f := newFixture(t)
	data, _ := json.Marshal(map[string]any{"leases": []any{map[string]any{
		"id": "L7", "agent": "old", "pid": os.Getpid(), "cores": 2.0, "mem": GiB,
		"label": "old job", "exclusive": false, "asked": 0, "granted": 0, "cwd": "/"}},
		"queue": []any{}, "next": 8})
	if err := os.WriteFile(f.state, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f.c = f.make(Options{})
	assertEq(t, state(f.ask(6)), "granted")
	r := f.c.Handle(m("op", "release", "id", "L7", "code", 0.0))
	if len(r) != 1 || r["released"] != true {
		t.Fatalf("release: %v", r)
	}
	h := f.history()
	assertEq(t, h[len(h)-1]["event"], any("ended"))
}

func TestHistoryRecordsEachLeaseEvent(t *testing.T) {
	f := newFixture(t)
	first := f.ask(6)
	second := f.ask(4, m("agent", "b"))
	f.release(first, m("code", 0.0))
	assertEq(t, f.poll(second), "granted")
	f.release(second, m("code", 3.0))
	got := []string{}
	for _, e := range f.history() {
		got = append(got, e["event"].(string)+" "+e["id"].(string))
	}
	a, b := first["id"].(string), second["id"].(string)
	eqStrings(t, got, []string{"requested " + a, "started " + a, "requested " + b, "waiting " + b,
		"ended " + a, "started " + b, "ended " + b})
	log := f.history()
	assertEq(t, log[3]["kind"], any("cores"))
	assertContains(t, log[3]["reason"], "cores free")
	assertEq(t, log[4]["code"], any(0.0))
	assertEq(t, log[len(log)-1]["code"], any(3.0))
	for _, key := range []string{"wait", "run"} {
		if _, ok := log[len(log)-1][key]; !ok {
			t.Fatalf("no %s in %v", key, log[len(log)-1])
		}
	}
	assertEq(t, log[0]["agent"], any("a"))
	assertEq(t, log[0]["label"], any("a job"))
	for _, e := range log {
		_, cwd := e["cwd"]
		_, pid := e["pid"]
		if cwd || pid {
			t.Fatalf("history leaks cwd or pid: %v", e)
		}
	}
}

func TestHistoryLogsWaitingOnlyWhenTheKindChanges(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("agent", "gpu1", "locks", gpuLocks()))
	hog := f.ask(5, m("agent", "hog"))
	head := f.ask(4, m("agent", "gpu2", "locks", gpuLocks()))
	for i := 0; i < 5; i++ {
		f.c.Tick()
	}
	f.release(reply{"id": f.c.State.Leases[0].ID}) // gpu free; still short of cores
	for i := 0; i < 5; i++ {
		f.c.Tick()
	}
	kinds := []string{}
	for _, e := range eventsOf(f.history(), "waiting") {
		if e["id"] == head["id"] {
			kinds = append(kinds, e["kind"].(string))
		}
	}
	eqStrings(t, kinds, []string{"lock:gpu", "cores"})
	f.release(hog)
	assertEq(t, f.poll(head), "granted")
}

func TestHistoryRecordsCancelledRequests(t *testing.T) {
	f := newFixture(t)
	f.ask(8)
	waiting := f.ask(2, m("agent", "b"))
	f.release(waiting, m("why", "max-wait"))
	f.ask(2, m("agent", "c", "pid", float64(deadPID(t))))
	cancelled := eventsOf(f.history(), "cancelled")
	agents := []string{}
	for _, e := range cancelled {
		agents = append(agents, e["agent"].(string))
	}
	eqStrings(t, agents, []string{"b", "c"})
	assertEq(t, cancelled[0]["why"], any("max-wait"))
	assertEq(t, cancelled[1]["why"], any("process exited"))
	if _, ok := cancelled[0]["wait"]; !ok {
		t.Fatal("no wait in cancelled event")
	}
}

func TestHistoryRotatesBySize(t *testing.T) {
	f := newFixture(t)
	setConst(t, &HistoryMaxBytes, 2000)
	setConst(t, &HistoryKeep, 2)
	for i := 0; i < 40; i++ {
		f.release(f.ask(1))
	}
	path := filepath.Join(f.dir, "history.jsonl")
	files := historyFiles(path)
	names := []string{}
	for _, p := range files {
		names = append(names, filepath.Base(p))
	}
	eqStrings(t, names, []string{"history.jsonl.2", "history.jsonl.1", "history.jsonl"})
	if _, err := os.Stat(path + ".3"); err == nil {
		t.Fatal("history.jsonl.3 exists")
	}
	for _, p := range files {
		if st, _ := os.Stat(p); st.Size() >= 2000+500 {
			t.Fatalf("%s is %d bytes", p, st.Size())
		}
	}
	events := readHistory(0, path)
	times := []float64{}
	for _, e := range events {
		times = append(times, e["time"].(float64))
	}
	if !sort.Float64sAreSorted(times) {
		t.Fatal("history times not in order")
	}
	assertEq(t, events[len(events)-1]["event"], any("ended"))
}
