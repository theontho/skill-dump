package main

// MIN:MAX leases, preemption and fair shares: the Go counterparts of
// test_agent_coord.py's ElasticTest (elastic-leases branch).

import (
	"os"
	"testing"
)

// -- request form

func TestParseCores(t *testing.T) {
	for text, want := range map[string][2]float64{"4": {4, 0}, "2:8": {2, 8}, "1.5:3": {1.5, 3}, "3:3": {3, 0}} {
		low, high, err := parseCores(text)
		got := [2]float64{low, 0}
		if high != nil {
			got[1] = *high
		}
		if err != nil || got != want {
			t.Errorf("parseCores(%q) = %v, %v", text, got, err)
		}
	}
	for _, bad := range []string{"0", "8:2", "2:", ":4", "x", "-1:2"} {
		if _, _, err := parseCores(bad); err == nil {
			t.Errorf("parseCores(%q) accepted", bad)
		}
	}
}

func TestCLISendsMinMaxAndRefusesRangesForTimingRuns(t *testing.T) {
	o, _ := captureOutput(t)
	calls := fakeCall(t, func(map[string]any) map[string]any { return map[string]any{"ok": true, "cores": 6.0} })
	if code := run([]string{"--as", "x", "check", "--cores", "2:8", "--mem", "1G", "--project", "proj"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	sent := (*calls)[0]
	if sent["cores"] != 2.0 || sent["max_cores"] != 8.0 || sent["project"] != "proj" {
		t.Fatalf("sent %v", sent)
	}
	assertContains(t, o.String(), "ok (6 cores)")
	for _, extra := range [][]string{{"--exclusive-lock", "gpu"}, {"--headroom", "1"}, {"--exclusive"}, {"--io"}} {
		if code := run(append([]string{"check", "--cores", "2:8", "--mem", "1G"}, extra...)); code != 2 {
			t.Errorf("%v: exit %d", extra, code)
		}
	}
	if code := run([]string{"hold", "--cores", "2:8", "--mem", "1G", "--label", "x", "--pid", itoa(os.Getpid())}); code != 2 {
		t.Errorf("hold: exit %d", code)
	}
	f := newEfix(t)
	assertError(t, f.ask(2, 8, "p", m("exclusive_locks", []any{"gpu"})))
	assertError(t, f.ask(2, 8, "p", m("headroom", 1.0)))
	assertError(t, f.ask(4, 2, "p"))
}

func TestHoldTakesTheProjectFromTheHeldProcess(t *testing.T) {
	captureOutput(t)
	calls := fakeCall(t, func(map[string]any) map[string]any { return map[string]any{"id": "L1"} })
	if code := run([]string{"--as", "x", "hold", "--cores", "1", "--mem", "1G", "--label", "x",
		"--pid", itoa(os.Getpid())}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	// The held process's working directory (/proc/PID/cwd where readable):
	// here this process's own.
	want := gitRepo(cwd())
	if sent := (*calls)[0]; sent["project"] != want || sent["repo"] != want || sent["client"] != ClientVersion {
		t.Fatalf("sent %v, want project %s", sent, want)
	}
}

func TestScopeNamesAreTheServices(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	lease := f.lease(a)
	assertEq(t, lease.Scope, "agent-coord-"+lease.ID+"-"+itoa(lease.PID)+".scope")
	assertEq(t, f.ticket(a)["scope"], any(lease.Scope))
	assertEq(t, f.ticket(a)["elastic"], any(true))
	f.release(a)
	fixed := f.ask(2, 8, "p", m("resizable", false)) // no systemd scope: sized once, then fixed
	assertEq(t, f.lease(fixed).Scope, "")
	assertEq(t, f.ticket(fixed)["elastic"], any(false))
}

// -- large timing runs, and the elastic pool beside a timing run

func TestTimingRunsOfAnySizeAreAcceptedAsOnMain(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	assertState(t, f.ask(11, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0)), "granted")
	f.clear()
	assertState(t, f.ask(12, 0, "t", m("exclusive_locks", []any{"gpu"})), "granted")
	assertError(t, f.ask(12, 0, "t", m("headroom", 1.0))) // more than the machine
}

// timingRunStart is when a timing run waiting behind a 6-core holder
// starts, with or without one agent re-asking for 2 cores under many
// --project names every 20 s meanwhile.
func timingRunStart(t *testing.T, names bool) float64 {
	f := newEfix(t)
	f.cores = 12
	start := f.now
	holder := f.ask(6, 0, "h", m("expect", 600.0))
	timed := f.ask(8, 0, "t", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	assertState(t, timed, "waiting")
	for round := range 6 {
		if names && f.stateOf(timed) == "waiting" {
			for i := range 4 {
				r := f.ask(2, 0, "me-"+itoa(round)+"-"+itoa(i), m("agent", "me", "expect", 60.0))
				assertEq(t, f.stateOf(r), "waiting")
				f.release(r)
			}
		}
		f.advance(20, nil)
		if round == 2 {
			f.release(holder)
		}
	}
	for _, e := range f.history() {
		if e["id"] == timed["id"] && e["event"] == "started" {
			return fv(e["time"]) - start
		}
	}
	for f.stateOf(timed) != "granted" {
		f.advance(Tick, nil)
		if f.now-start > 3600 {
			t.Fatal("never started")
		}
	}
	return f.now - start
}

func TestManyProjectNamesDoNotDelayAWaitingTimingRun(t *testing.T) {
	plain := timingRunStart(t, false)
	assertEq(t, timingRunStart(t, true), plain)
}

func TestManyProjectNamesDoNotDelayALargeFixedHead(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	holder := f.ask(6, 0, "h", m("expect", 600.0))
	head := f.ask(10, 0, "big")
	later := []reply{}
	for i := range 4 {
		later = append(later, f.ask(2, 0, "n"+itoa(i), m("expect", 7200.0)))
	}
	// Exactly what plain EASY backfill allows: one fits beside the head's
	// projected start, the rest would delay it.
	got := []string{}
	for _, r := range later {
		got = append(got, f.stateOf(r))
	}
	assertStrings(t, got, []string{"granted", "waiting", "waiting", "waiting"})
	assertContains(t, f.reason(later[1]), "would delay")
	f.release(holder)
	assertEq(t, f.stateOf(head), "granted")
}

func TestNoReservationForProjectsWithNothingWaiting(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	f.ask(1, 0, "x")
	f.ask(1, 0, "y", m("io", true))
	assertState(t, f.ask(10, 0, "a"), "granted")
}

// -- sizing and preemption

func TestAdmittedAtMinGrantedUpToMax(t *testing.T) {
	f := newEfix(t)
	assertEq(t, f.lease(f.ask(2, 64, "p")).Cores, 8.0) // MAX clamped to the machine
	f.clear()
	f.ask(5, 0, "p")
	assertEq(t, f.lease(f.ask(2, 8, "q")).Cores, 3.0)
	assertState(t, f.ask(1, 4, "r"), "waiting") // q is just starting
}

func TestStartsAtItsFairSizeNotMaxWhenOthersWait(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	hog := f.ask(12, 0, "h", m("exclusive", true))
	e := f.ask(2, 12, "p")
	w := f.ask(4, 0, "q")
	f.release(hog)
	assertEq(t, f.stateOf(e), "granted")
	assertEq(t, f.stateOf(w), "granted")
	assertEq(t, f.lease(e).Cores, 6.0) // its share beside q, leaving q's 4
	assertEq(t, len(f.resizedEvents()), 0)
}

func TestServiceResizesTheScopeBeforeCountingTheCores(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p", m("agent", "elastic"))
	f.later(10)
	b := f.ask(4, 0, "q", m("agent", "fixed"))
	assertState(t, b, "granted") // at once: the service capped a's scope
	if len(f.resized) != 1 || f.resized[0] != (resizeCall{f.lease(a).Scope, 4}) {
		t.Fatalf("resized %v", f.resized)
	}
	assertEq(t, f.lease(a).Cores, 4.0)
	events := f.resizedEvents()
	if len(events) != 1 || events[0]["from"] != 8.0 || events[0]["cores"] != 4.0 || events[0]["kind"] != "preempted" {
		t.Fatalf("resized events %v", events)
	}
	notes := f.inbox("elastic")
	if len(notes) != 1 {
		t.Fatalf("inbox %v", notes)
	}
	assertContains(t, notes[0].Text, "was shrunk to 4 cores")
}

func TestOnlyScopesItNamedAreResized(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.later(10)
	f.lease(a).Scope = "other-" + f.lease(a).Scope // not the service's name
	assertState(t, f.ask(4, 0, "q"), "waiting")
	assertEq(t, len(f.resized), 0)
	assertEq(t, f.lease(a).Elastic, false)
}

func TestLargeFixedRequestGetsNoMoreThanItsShare(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(64, nil)
	fixed := f.ask(10, 0, "b")
	assertState(t, fixed, "waiting")
	assertEq(t, f.lease(a).Cores, 12.0) // not shrunk for a request it cannot start
	assertContains(t, f.reason(fixed), "fair share (6 of 12 cores)")
	assertContains(t, f.reason(fixed), "MIN:MAX")
	f.release(fixed)
	elastic := f.ask(2, 10, "b")
	assertEq(t, f.stateOf(elastic), "granted")
	assertFloats(t, f.sizes(a, elastic), 6, 6)
	f.release(elastic)
	f.advance(64, nil)
	assertState(t, f.ask(6, 0, "b"), "granted") // a fixed 6 fits its share
	assertEq(t, f.lease(a).Cores, 6.0)
}

func TestRequestsBehindALockOrMemoryWaitAlsoPreempt(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a", m("mem", gib(4)))
	f.advance(64, nil)
	f.c.Handle(m("op", "lock", "agent", "owner", "name", "gpu", "reason", "x"))
	gpu := f.ask(1, 0, "g", m("locks", []any{"gpu"}))
	b := f.ask(4, 0, "b")
	assertEq(t, f.stateOf(gpu), "waiting")
	assertEq(t, f.stateOf(b), "granted")
	assertEq(t, f.lease(a).Cores, 7.0)         // b's 4, and room for the GPU job's 1
	big := f.ask(1, 0, "m", m("mem", gib(63))) // waits for memory at the line's end
	c := f.ask(2, 0, "c")
	assertEq(t, f.stateOf(big), "waiting")
	assertEq(t, f.stateOf(c), "granted")
}

func TestShrinksToMinOnContentionAndNoFurther(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p", m("agent", "elastic"))
	f.later(10)
	b := f.ask(4, 0, "q", m("agent", "fixed"))
	assertState(t, b, "granted")
	assertEq(t, f.lease(a).Cores, 4.0)
	c := f.ask(3, 0, "r", m("agent", "third")) // a would have to go below MIN
	assertState(t, c, "waiting")
	assertEq(t, f.lease(a).Cores, 4.0)
	fourth := f.ask(2, 0, "s", m("agent", "fourth"))
	assertState(t, fourth, "waiting") // in line behind c
	f.release(c)
	assertEq(t, f.stateOf(fourth), "granted")
	assertEq(t, f.lease(a).Cores, 2.0)
}

func TestFixedExclusiveAndHeadroomLeasesAreNeverShrunk(t *testing.T) {
	f := newEfix(t)
	fixed := f.ask(3, 0, "p")
	timed := f.ask(2, 0, "p", m("exclusive_locks", []any{"gpu"}, "headroom", 1.0))
	elastic := f.ask(1, 4, "p")
	assertEq(t, f.lease(elastic).Cores, 2.0) // 8 - 3 - 2 - 1 headroom
	f.later(10)
	waiting := f.ask(2, 0, "p")
	assertState(t, waiting, "waiting")
	assertFloats(t, f.sizes(fixed, timed, elastic), 3, 2, 2)
	f.release(waiting)
	assertState(t, f.ask(1, 0, "p"), "granted") // the elastic one gave a core
	assertFloats(t, f.sizes(fixed, timed, elastic), 3, 2, 1)
}

func TestGrowsBackWithHysteresis(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.later(10)
	b := f.ask(4, 0, "p")
	f.release(b)
	f.advance(30, nil)
	assertEq(t, f.lease(a).Cores, 4.0) // within resize_interval
	f.advance(100, nil)
	assertEq(t, f.lease(a).Cores, 7.0) // 8 free less the 1-core margin
	events := f.resizedEvents()
	assertEq(t, events[len(events)-1]["kind"], any("grew"))
	f.advance(120, nil)
	assertEq(t, f.lease(a).Cores, 7.0)
}

func TestNoGrowthWhileARequestWaitsForCores(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	f.later(10)
	f.ask(4, 0, "p")
	f.advance(Warmup+5, nil)
	assertState(t, f.ask(3, 0, "p"), "waiting") // a would need to go below MIN
	f.advance(120, nil)
	assertEq(t, f.lease(a).Cores, 4.0)
	for _, e := range f.history() {
		if e["kind"] == "grew" {
			t.Fatalf("grew: %v", e)
		}
	}
}

func TestIdleShrinkAndRegrow(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p")
	id := str(a["id"])
	f.advance(Warmup+4, nil)
	f.advance(100, map[string]float64{id: 1})
	assertEq(t, f.lease(a).Cores, 8.0)
	f.advance(40, map[string]float64{id: 1})
	assertEq(t, f.lease(a).Cores, 2.0) // max(MIN, ceil(1.0 / 0.7))
	events := f.resizedEvents()
	assertEq(t, events[len(events)-1]["kind"], any("idle"))
	assertEq(t, statusLeases(f.c.Handle(m("op", "status")))[0]["shrunk"], any(true))
	f.advance(128, map[string]float64{id: 2}) // busy at its new size: grows on demand
	assertEq(t, f.lease(a).Cores, 7.0)
}

func TestWithoutScopesARangeIsGrantedAtMinAndFixed(t *testing.T) {
	f := newEfix(t)
	a := f.ask(2, 8, "p", m("resizable", false))
	assertEq(t, f.lease(a).Cores, 2.0)
	assertEq(t, f.lease(a).Elastic, false)
	f.clear()
	e := f.ask(2, 12, "e")
	f.later(10)
	g := f.ask(2, 12, "f", m("resizable", false))
	// e gave only g's MIN, not g's fair share: g could never give it back.
	assertFloats(t, f.sizes(g, e), 2, 6)
}

func TestBackfilledRangeShrinksOthersOnlyForItsMin(t *testing.T) {
	f := newEfix(t)
	f.cores = 12
	a := f.ask(2, 12, "a")
	f.advance(64, nil)
	f.c.Handle(m("op", "lock", "agent", "owner", "name", "gpu", "reason", "x"))
	f.ask(1, 0, "g", m("locks", []any{"gpu"}))
	b := f.ask(2, 8, "b")
	assertEq(t, f.stateOf(b), "granted")
	assertFloats(t, f.sizes(a, b), 9, 2)
}

func TestCurrentClientWithoutRepoIsNotAFreeProjectName(t *testing.T) {
	f := newEfix(t)
	x := f.lease(f.ask(1, 0, "invented", m("repo", nil)))
	assertEq(t, f.c.project(x), "default")
	old := f.lease(f.ask(1, 0, "named", m("repo", nil, "client", nil)))
	assertEq(t, f.c.project(old), "named") // older clients keep their name
}

func TestToleranceOnlyWithElasticLeases(t *testing.T) {
	f := newEfix(t)
	f.ask(4, 0, "t", m("exclusive_locks", []any{"gpu"}))
	assertEq(t, f.c.eps(), 0.0) // timing runs alone: decisions as before
	f.ask(2, 4, "e")
	assertEq(t, f.c.eps(), CPUEps)
}
