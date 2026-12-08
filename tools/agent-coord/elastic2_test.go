package main

// Elastic leases, continued: the resize worker, fair shares between
// projects, the reviews' scenarios, configuration and visibility.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// -- the resize worker

// startWorker runs the service's resize worker until the test ends.
func (f *efix) startWorker() {
	f.c.resizeAsync = true
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); f.c.runResizer(done) }()
	f.t.Cleanup(func() { close(done); wg.Wait() })
}

func (f *efix) queued() int {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	return len(f.c.resizeJobs)
}

func (f *efix) pendingResizes() int {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	return len(f.c.resizes)
}

func waitForIt(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestANewerResizeOfTheSameLeaseIsNotLost(t *testing.T) {
	// With the real worker: while the first shrink of A completes, a second
	// waiting request asks A to shrink again; that second resize must stay
	// pending and run.
	f := newEfix(t)
	firstCalled, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	calls := []float64{}
	f.c.resize = func(scope string, cores float64) bool {
		mu.Lock()
		calls = append(calls, cores)
		first := len(calls) == 1
		mu.Unlock()
		if first {
			close(firstCalled)
			<-release
		}
		return true
	}
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(64, nil)
	f.startWorker()
	b := f.ask(4, 0, "b")
	select {
	case <-firstCalled:
	case <-time.After(10 * time.Second):
		t.Fatal("first resize never ran")
	}
	c := f.ask(4, 0, "c")      // waits: A's first shrink is under way
	assertEq(t, f.queued(), 0) // at most one job for A at a time
	close(release)
	waitForIt(t, "c granted", func() bool { return f.stateOf(c) == "granted" })
	assertEq(t, f.stateOf(b), "granted")
	mu.Lock()
	assertFloats(t, calls, 8, 4)
	mu.Unlock()
	waitForIt(t, "no pending resize", func() bool { return f.pendingResizes() == 0 })
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	assertEq(t, f.lease(a).Cores, 4.0)
}

func TestResizeWorkerSurvivesFailures(t *testing.T) {
	// A failing resize call counts as a failure (retried later), and a job
	// that panics (here in its re-admission) never ends resizing.
	f := newEfix(t)
	calls := 0
	f.c.resize = func(scope string, cores float64) bool {
		calls++
		if calls == 1 {
			panic("bus gone")
		}
		return true
	}
	a := f.ask(2, 8, "p")
	f.later(10)
	f.c.resizeAsync = true
	b := f.ask(4, 0, "q")
	assertEq(t, f.queued(), 1)
	panicked := false
	f.c.hooks.admit = func() (bool, bool) {
		if !panicked {
			panicked = true
			panic("no space left on device")
		}
		return false, false
	}
	f.startWorker()
	f.c.resizeWake <- struct{}{}
	waitForIt(t, "the job ran", func() bool { return f.queued() == 0 && f.pendingResizes() == 0 })
	f.c.mu.Lock()
	assertEq(t, panicked, true)
	assertEq(t, f.lease(a).ResizeFailures, 1) // counted, retried later
	f.now += ResizeBackoff + 1
	f.c.admit()
	f.c.mu.Unlock()
	waitForIt(t, "b granted", func() bool { return f.stateOf(b) == "granted" }) // the worker is still running
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	assertEq(t, f.lease(a).Cores, 4.0)
}

func TestResizeFailuresAreRetriedBeforeALeaseIsFixed(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		f := newEfix(t)
		a := f.ask(2, 8, "p")
		f.later(10)
		scope := f.lease(a).Scope
		f.failing[scope] = true
		b := f.ask(2, 0, "q")
		assertState(t, b, "waiting")
		assertEq(t, f.lease(a).Elastic, true) // one failure: kept, retried later
		assertEq(t, f.c.resizable(f.lease(a)), false)
		if recovers {
			delete(f.failing, scope)
		}
		f.busy, f.c.busy = 8, 8 // a is busy
		f.c.ownCores = map[string]float64{str(a["id"]): 8}
		f.c.sizeAvg = map[string]float64{str(a["id"]): 8} // as measured while it ran at 8
		for attempt := 1; attempt < ResizeAttempts; attempt++ {
			f.now += ResizeBackoff*float64(int(1)<<(attempt-1)) + 1
			f.c.admit()
		}
		if recovers {
			assertEq(t, f.stateOf(b), "granted")
			assertEq(t, f.lease(a).Cores, 6.0)
			assertEq(t, f.lease(a).ResizeFailures, 0)
		} else {
			assertEq(t, f.lease(a).Elastic, false) // fixed after the last attempt
			assertEq(t, f.lease(a).ResizeKind, "fixed")
			told := false
			for _, msg := range f.inbox("p") {
				told = told || strings.Contains(msg.Text, "can no longer be resized")
			}
			assertEq(t, told, true)
			assertEq(t, f.stateOf(b), "waiting")
		}
	}
	if linux {
		// A command that is missing or times out is a failure, not a crash.
		setConst(t, &ResizeTimeout, 0.001)
		assertEq(t, resizeScope("agent-coord-test-nonexistent-L0-"+itoa(os.Getpid())+".scope", 2), false)
	}
}

func TestNeverResizedBeforeItsClientReportsTheScope(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.now += 30 // granted, but its client has not reported its scope
	assertState(t, f.ask(4, 0, "q"), "waiting")
	assertEq(t, len(f.resized), 0)
	f.now += ScopeReadyAfter // no report at all: tried after the window
	f.c.admit()
	assertEq(t, f.lease(a).Cores, 4.0)
}

func TestResizesRunOutsideTheLockAndCountWhenDone(t *testing.T) {
	// A shrink counts only after systemctl succeeded, and the call never
	// holds the lock.
	f := newEfix(t)
	f.c.resizeAsync = true
	seen := []bool{}
	f.c.resize = func(scope string, cores float64) bool {
		locked := !f.c.mu.TryLock()
		if !locked {
			f.c.mu.Unlock()
		}
		seen = append(seen, locked)
		return true
	}
	a := f.ask(2, 8, "p")
	f.later(10)
	b := f.ask(4, 0, "q")
	assertState(t, b, "waiting") // the shrink is under way
	assertEq(t, f.lease(a).Cores, 8.0)
	assertEq(t, f.queued(), 1)
	assertState(t, f.ask(1, 0, "r"), "waiting") // not planned twice
	assertEq(t, f.queued(), 1)
	job, _ := f.c.nextResizeJob()
	f.c.resizeJob(job)
	if len(seen) != 1 || seen[0] {
		t.Fatalf("resize called under the lock: %v", seen)
	}
	assertEq(t, f.lease(a).Cores, 4.0)
	assertEq(t, f.stateOf(b), "granted")
}

// -- fair shares between projects

func TestTwoProjectsConvergeToHalfEach(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.later(10)
	b := f.ask(2, 8, "q")
	assertFloats(t, f.sizes(a, b), 4, 4) // its share at once
	f.advance(240, nil)
	assertFloats(t, f.sizes(a, b), 4, 4)
}

func TestThirdProjectGetsItsShareAtOnce(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "p")
	f.later(10)
	b := f.ask(2, 12, "q")
	f.advance(64, nil)
	assertFloats(t, f.sizes(a, b), 6, 6)
	c := f.ask(2, 12, "r")
	assertEq(t, f.stateOf(c), "granted")
	assertFloats(t, f.sizes(a, b, c), 4, 4, 4)
}

func TestIdleProjectsShareIsUsedAndHandedBack(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.advance(64, nil)
	assertEq(t, f.lease(a).Cores, 8.0) // q idle: p may take everything
	b := f.ask(2, 8, "q")
	assertFloats(t, f.sizes(a, b), 4, 4)
	f.release(b)
	f.advance(128, nil)
	assertEq(t, f.lease(a).Cores, 7.0) // q idle again: p grows back
}

func (f *efix) writeConfig(text string) string {
	path := filepath.Join(f.dir, "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.c.configFile = path
	return path
}

func TestUnequalWeights(t *testing.T) {
	f := newEfix(t)
	f.writeConfig("[projects.q]\nweight = 3\n")
	f.c.Tick()
	assertEq(t, f.c.weight("q"), 3.0)
	a := f.ask(1, 8, "p")
	f.later(10)
	b := f.ask(1, 8, "q")
	assertFloats(t, f.sizes(a, b), 2, 6)
	rows := map[string]map[string]any{}
	for _, r := range f.c.Handle(m("op", "status"))["projects"].([]map[string]any) {
		rows[str(r["name"])] = r
	}
	assertEq(t, rows["p"]["share"], any(2.0))
	assertEq(t, rows["q"]["share"], any(6.0))
}

func TestLineStaysFirstComeFirstServedAcrossProjects(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	holder := f.ask(6, 0, "h", m("expect", 600.0))
	head := f.ask(8, 0, "big")
	later := []reply{}
	for range 3 {
		later = append(later, f.ask(2, 0, "small", m("expect", 72000.0)))
	}
	got := []string{}
	for _, r := range later {
		got = append(got, f.stateOf(r))
	}
	assertStrings(t, got, []string{"granted", "granted", "waiting"})
	assertContains(t, f.lease(later[1]).BackfillReason, "leaves capacity")
	assertContains(t, f.reason(later[2]), "would delay")
	f.release(holder)
	assertEq(t, f.stateOf(head), "granted")
}

func TestNothingPassesAWaitingExclusiveAfterItsWindow(t *testing.T) {
	f := newEfix(t)
	f.ask(4, 0, "h")
	first := f.ask(6, 0, "p")
	whole := f.ask(1, 0, "p", m("exclusive", true))
	f.now += ExclusivePassWindow + 1
	f.busy, f.c.busy = 4, 4 // the holder is busy
	late := f.ask(2, 0, "q", m("mem", gib(8)))
	assertState(t, late, "waiting")
	eqStrings(t, f.queueIDs(), []string{str(first["id"]), str(whole["id"]), str(late["id"])})
}

func (f *efix) queueIDs() []string {
	ids := []string{}
	for _, x := range f.c.State.Queue {
		ids = append(ids, x.ID)
	}
	return ids
}

func TestWholeMachineExclusiveKeepsItsRules(t *testing.T) {
	f := newEfix(t)
	f.ask(1, 0, "q")
	whole := f.ask(2, 0, "p", m("exclusive", true))
	assertState(t, whole, "waiting")
	assertContains(t, whole["reason"], "must end first")
	assertState(t, f.ask(2, 0, "r"), "granted") // small, within the window
	f.now += ExclusivePassWindow + 1
	assertState(t, f.ask(1, 0, "s"), "waiting")
	for _, x := range append([]*Lease{}, f.c.State.Leases...) {
		f.c.Handle(m("op", "release", "id", x.ID))
	}
	assertEq(t, f.stateOf(whole), "granted")
}

// -- the reviews' scenarios, 12 cores

func TestScenarioAFixedRequestBesideAFullElasticLease(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(64, nil)
	b := f.ask(4, 0, "b")
	assertEq(t, f.stateOf(b), "granted")
	assertEq(t, f.lease(a).Cores, 8.0)
	f.release(b)
	f.advance(128, nil)
	assertEq(t, f.lease(a).Cores, 11.0)
}

func TestScenarioBManyElasticLeasesAndANewcomer(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	mine := []reply{f.ask(2, 4, "a"), f.ask(2, 4, "a"), f.ask(2, 4, "a")}
	assertFloats(t, f.sizes(mine...), 4, 4, 4)
	f.later(10)
	b := f.ask(2, 8, "b")
	assertEq(t, f.lease(b).Cores, 6.0)
	sum := func() float64 {
		total := 0.0
		for _, s := range f.sizes(mine...) {
			total += s
		}
		return total
	}
	assertEq(t, sum(), 6.0)
	f.advance(120, nil)
	assertEq(t, sum(), 6.0)
	assertEq(t, f.lease(b).Cores, 6.0)
}

func TestScenarioDThreeBusyProjectsThenOneLeaves(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	leases := []reply{}
	for _, p := range []string{"a", "b", "c"} {
		leases = append(leases, f.ask(2, 12, p))
		f.advance(8, nil)
	}
	f.advance(300, nil) // the invariant is checked after every tick
	assertFloats(t, f.sizes(leases...), 4, 4, 4)
	f.release(leases[2])
	f.advance(300, nil)
	assertFloats(t, f.sizes(leases[:2]...), 6, 6)
}

func TestEvenOutNeverGrantsMoreThanTheMachine(t *testing.T) {
	// A 2:12 and a fixed 6 in one project, a 2:12 in another.
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(8, nil)
	f.ask(6, 0, "a")
	f.advance(8, nil)
	b := f.ask(2, 12, "b")
	f.advance(300, nil)
	assertFloats(t, f.sizes(a, b), 2, 4)
}

func TestScenarioFMemoryWaitsNeverPreempt(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 4, "a", m("mem", gib(10)))
	f.later(10)
	b := f.ask(1, 0, "b", m("mem", gib(60)))
	assertState(t, b, "waiting")
	kind, _ := f.c.why(f.lease(b))
	assertEq(t, kind, "mem")
	assertEq(t, f.lease(a).Cores, 4.0)
	assertEq(t, len(f.resized), 0)
}

func TestARampingLeaseIsNotOverSubtracted(t *testing.T) {
	// Smoothing starts from 0, like the busy figure.
	f := newEfix(t)
	f.cores = 12
	f.ask(8, 0, "big")
	f.advance(120, nil)
	f.checkGrants = false
	big2 := f.ask(4, 0, "big")
	small := f.ask(2, 0, "small")
	assertState(t, small, "waiting")
	f.advance(2*Tick, map[string]float64{str(big2["id"]): 4})
	assertEq(t, f.stateOf(small), "waiting")
	if own := f.c.ownCores[str(big2["id"])]; own > 1 {
		t.Fatalf("own cores %v", own)
	}
}

func TestNestedAndSmoothedLeaseMeasurements(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	outer := f.ask(4, 0, "t", m("exclusive_locks", []any{"gpu"}))
	inner := f.ask(2, 0, "t", m("exclusive_locks", []any{"nas"}))
	pidOuter, pidInner := f.lease(outer).PID, f.lease(inner).PID
	f.c.treePIDs = func(pid int) []int {
		if pid == pidOuter {
			return []int{pidOuter, pidInner}
		}
		return []int{pid}
	}
	f.now += Warmup + 1
	f.checkGrants = false
	// outer's 4 includes inner's 2
	f.advance(200, map[string]float64{str(outer["id"]): 4, str(inner["id"]): 2})
	f.outside = 3
	f.busy, f.c.busy = 7, 7
	free := f.c.Handle(m("op", "status"))["free"].(map[string]any)["cores"].(float64)
	// 6 reserved; the tree's 4 counted once (not 4 + 2). Of the 3 busy cores
	// outside every lease, up to the timing runs' unused 2 count as theirs
	// (as on main): 12 - 6 - (7 - 4 - 2) = 5. (The Python branch, without that
	// rule, says 3.)
	assertAlmost(t, free, 5.0, 1)
}

// -- review 3

func TestFixedOnlyProjectAloneRunsAsOnMain(t *testing.T) {
	// Three fixed 4-core gates and a 2-core job, each using less than it
	// holds, 90 s apart: all four run, as before.
	f := newEfix(t)
	f.cores = 12
	f.outside = 0.5
	usage := map[string]float64{}
	jobs := []reply{}
	for _, job := range [][2]float64{{4, 2.5}, {4, 2.5}, {4, 2.5}, {2, 1.5}} {
		r := f.ask(job[0], 0, "gates", m("expect", 3600.0))
		jobs = append(jobs, r)
		usage[str(r["id"])] = job[1]
		f.checkGrants = false // fixed sizes admitted on measured use, as before
		f.advance(90, usage)
	}
	for _, r := range jobs {
		assertEq(t, f.stateOf(r), "granted")
	}
}

func TestInventedProjectNamesShareTheirRepositorysEntitlement(t *testing.T) {
	// Five --project names from one repository.
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.later(10)
	names := []reply{}
	for i := range 5 {
		names = append(names, f.ask(2, 12, "B"+itoa(i), m("repo", "b")))
	}
	f.advance(120, nil)
	assertEq(t, f.lease(a).Cores, 6.0) // repository b's share, not five shares
	total := 0.0
	for _, r := range names {
		if f.stateOf(r) == "granted" {
			total += f.lease(r).Cores
		}
	}
	assertEq(t, total, 6.0)
	assertEq(t, f.c.project(f.lease(names[0])), "b")
}

func TestConfiguredProjectNamesCountOnTheirOwn(t *testing.T) {
	f := newEfix(t)
	f.writeConfig("[projects.sub]\nweight = 1\n")
	f.c.Tick()
	x := f.lease(f.ask(1, 0, "sub", m("repo", "b")))
	assertEq(t, f.c.project(x), "sub")
}

func TestTimingRunTakesOtherProjectsElasticCoresDownToMin(t *testing.T) {
	// Whatever its fair share, a timing run at the head shrinks other
	// projects' elastic leases as far as it needs.
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(64, nil)
	assertEq(t, f.lease(a).Cores, 12.0)
	timed := f.ask(8, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	assertEq(t, f.stateOf(timed), "granted") // within one resize
	assertEq(t, f.lease(a).Cores, 3.0)       // 12 - 8 - 1 headroom
	assertEq(t, len(f.resized), 1)
}

func TestTimingRunShrinksASmallElasticLeaseWithinItsShare(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	b := f.ask(2, 4, "b")
	f.later(10)
	assertEq(t, f.lease(b).Cores, 4.0)
	timed := f.ask(8, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	assertEq(t, f.stateOf(timed), "granted")
	assertEq(t, f.lease(b).Cores, 3.0)
}

func TestWaitingTimingRunIsNotToldToUseMinMax(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	f.ask(2, 12, "a")
	f.later(10)
	f.ask(6, 0, "f") // fixed: never shrunk
	timed := f.ask(8, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	assertEq(t, f.stateOf(timed), "waiting") // 6 + MIN 2 + 8 + 1 > 12
	if strings.Contains(f.reason(timed), "MIN:MAX") {
		t.Fatalf("reason %q", f.reason(timed))
	}
}

func TestElasticHolderBesideATimingRunGivesBackAndIsNamed(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	f.ask(8, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	b := f.ask(2, 4, "b")
	assertEq(t, f.lease(b).Cores, 3.0)
	f.later(10)
	c := f.ask(1, 4, "c")
	assertEq(t, f.stateOf(c), "granted") // reclaimed from b, down to b's MIN
	assertFloats(t, f.sizes(b, c), 2, 1)
	d := f.ask(2, 4, "d")
	assertState(t, d, "waiting")
	reason := f.reason(d)
	assertContains(t, reason, f.lease(b).ID+" (project b, elastic, at its MIN 2)")
	assertContains(t, reason, "(project t, timing run 8, never shrunk)")
}

func TestFixedLeaseKeepingAProjectBelowItsShareIsNamed(t *testing.T) {
	// A held (already running) fixed 11 cannot be shrunk.
	f := newEfix(t)
	f.cores = 12
	hog := f.ask(11, 0, "a", m("agent", "hog", "running", true))
	f.busy, f.c.busy = 11, 11
	b := f.ask(2, 4, "b")
	assertState(t, b, "waiting")
	assertContains(t, f.reason(b), "held by "+str(hog["id"])+" (project a, fixed 11, never shrunk)")
	for _, x := range statusLeases(f.c.Handle(m("op", "status"))) {
		if x["id"] == hog["id"] {
			eqStrings(t, x["holding_back"].([]string), []string{"b"})
		}
	}
	hint := f.inbox("hog")
	if len(hint) != 1 {
		t.Fatalf("inbox %v", hint)
	}
	assertContains(t, hint[0].Text, "--cores MIN:MAX")
}

func TestTimingRunsAreNotToldToUseMinMax(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	f.ask(8, 0, "a", m("agent", "timer", "exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	f.ask(2, 0, "a", m("agent", "other"))
	assertState(t, f.ask(4, 6, "b"), "waiting")
	assertEq(t, len(eventsOf(f.history(), "unfair")) > 0, true)
	assertEq(t, len(f.inbox("timer")), 0)
	other := f.inbox("other")
	if len(other) == 0 {
		t.Fatal("no hint")
	}
	assertContains(t, other[0].Text, "MIN:MAX")
}

func TestSettlesOver900TicksWithResizableLeases(t *testing.T) {
	// A busy, B at 80%, C busy and idle in turn every 5 minutes: sizes in
	// force never exceed the machine and leases are not resized back and
	// forth.
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(8, nil)
	b := f.ask(2, 12, "b")
	f.advance(8, nil)
	c := f.ask(2, 8, "c")
	changes := []int{}
	for tick := range 900 {
		busyC := int(float64(tick)*Tick/300)%2 == 0
		usage := map[string]float64{str(a["id"]): f.lease(a).Cores, str(b["id"]): 0.8 * f.lease(b).Cores,
			str(c["id"]): 0.2}
		if busyC {
			usage[str(c["id"])] = f.lease(c).Cores
		}
		before := len(f.resizedEvents())
		f.advance(Tick, usage)
		changes = append(changes, len(f.resizedEvents())-before)
	}
	for i := 0; i < 900; i += 150 {
		window := 0
		for _, n := range changes[i : i+150] {
			window += n
		}
		if window > 8 {
			t.Fatalf("%d resizes in window %d: %v", window, i/150, changes)
		}
	}
	total := 0.0
	for _, s := range f.sizes(a, b, c) {
		total += s
	}
	if total > 12 {
		t.Fatalf("sizes %v", f.sizes(a, b, c))
	}
}

// -- configuration

func TestConfigDefaultsAndEveryBadValue(t *testing.T) {
	assertEq(t, loadConfig("").ResizeInterval, 60.0)
	assertEq(t, loadConfig(filepath.Join(t.TempDir(), "missing.toml")).ResizeInterval, 60.0)
	cases := map[string]string{
		"default_weight = 0\n": "default_weight", "idle_target_use = 0\n": "idle_target_use",
		"projects = 3\n": "projects must be a table", "idle_fraction = 2\n": "idle_fraction",
		"resize_interval = 1e9\n": "resize_interval", "grow_demand = \"x\"\n": "grow_demand",
		"reserve_cores = 2\n": "unknown setting", "[projects.x]\nweight = 0\n": "projects.x",
		"[projects]\nx = 3\n": "projects.x", "nonsense = 1\n": "unknown setting",
		"this is not toml": "using defaults", "floor_cores = 2\n": "unknown setting", "\x00": "using defaults",
	}
	path := filepath.Join(t.TempDir(), "bad.toml")
	defaults := *DefaultElasticConfig()
	for text, want := range cases {
		os.WriteFile(path, []byte(text), 0o600)
		config := loadConfig(path)
		found := false
		for _, e := range config.Errors {
			found = found || strings.Contains(e, want)
		}
		if !found {
			t.Errorf("%q: errors %v, want %q", text, config.Errors, want)
		}
		got := *config
		got.Projects, got.Errors = nil, nil
		defaults.Projects, defaults.Errors = nil, nil
		if !reflect.DeepEqual(got, defaults) || len(config.Projects) != 0 {
			t.Errorf("%q: config %+v", text, config)
		}
	}
	os.WriteFile(path, []byte("# comment\nresize_interval = 30  # seconds\n[projects.x]\nweight = 2\n[projects.\"y z\"]\nweight = 1.5\n"), 0o600)
	config := loadConfig(path)
	if config.ResizeInterval != 30 || len(config.Projects) != 2 || config.Projects["x"] != 2 ||
		config.Projects["y z"] != 1.5 || len(config.Errors) != 0 {
		t.Fatalf("config %+v", config)
	}
}

func TestBadConfigNeverStopsAdmissionOrTicks(t *testing.T) {
	f := newEfix(t)
	path := f.writeConfig("")
	f.checkGrants = false // idle leases: MINs admitted on measured use
	a := f.ask(2, 8, "p")
	for i, text := range []string{"default_weight = 0\n", "idle_target_use = 0\n", "projects = 3\n", "\x00"} {
		os.WriteFile(path, []byte(text), 0o600)
		stamp := time.Unix(int64(f.now)+int64(i)+1, 0)
		os.Chtimes(path, stamp, stamp)
		f.now++
		f.advance(200, map[string]float64{str(a["id"]): 0.5})
		if _, ok := f.ask(2, 4, "q"+itoa(i))["state"]; !ok {
			t.Fatalf("%q: no answer", text)
		}
		if errs := f.c.Handle(m("op", "status"))["config_errors"].([]string); len(errs) == 0 {
			t.Fatalf("%q: no config errors", text)
		}
	}
	o, _ := captureOutput(t)
	fakeCall(t, func(req map[string]any) map[string]any { return roundTrip(f.c.Handle(req)) })
	if code := run([]string{"--as", "x", "status"}); code != 0 {
		t.Fatalf("status exit %d", code)
	}
	assertContains(t, o.String(), "config: ")
}

// -- visibility

func TestStatusAndHistoryText(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.later(10)
	f.ask(4, 0, "q")
	o, _ := captureOutput(t)
	fakeCall(t, func(req map[string]any) map[string]any { return roundTrip(f.c.Handle(req)) })
	if code := run([]string{"--as", "x", "status"}); code != 0 {
		t.Fatalf("status exit %d", code)
	}
	text := o.String()
	assertContains(t, text, "4 of 2:8 cores")
	assertContains(t, text, "SHRUNK (preempted by")
	assertContains(t, text, "[project p]")
	if !regexp.MustCompile(`q +weight 1 +share 4\.0 +holds 4 +waiting 0`).MatchString(text) {
		t.Fatalf("status:\n%s", text)
	}
	o.Reset()
	setConst(t, &readHistoryFn, func(since float64, _ string) []map[string]any {
		return readHistory(since, filepath.Join(f.dir, "history.jsonl"))
	})
	setConst(t, &nowFn, func() float64 { return f.now })
	if code := run([]string{"history", "--since", "1h"}); code != 0 {
		t.Fatalf("history exit %d", code)
	}
	if !regexp.MustCompile(`resized +` + str(a["id"]) + ` .*2:8 \[project p\] \[8->4 cores\]`).MatchString(o.String()) {
		t.Fatalf("history:\n%s", o)
	}
}

// roundTrip is a reply as the client sees it: through JSON.
func roundTrip(r reply) map[string]any {
	data, err := marshal(r)
	if err != nil {
		panic(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		panic(err)
	}
	return out
}
