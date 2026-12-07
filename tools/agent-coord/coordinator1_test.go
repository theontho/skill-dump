package main

// Ported from test_agent_coord.py CoordinatorTest (first part: through
// test_head_waiting_for_capacity_with_a_free_lock_is_not_overtaken).

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRound2WindowStartsWhenRequestBecomesHead(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(4, m("mem", gib(8), "expect", 7200.0))
	first := f.ask(8, m("mem", gib(12), "agent", "first"))
	head := f.ask(6, m("mem", gib(10), "agent", "head"))
	f.clock.advance(BackfillPassWindow + 60)
	f.release(first)
	assertState(t, f.ask(2, m("mem", gib(4), "expect", 36000.0)), "granted")
	assertEq(t, f.c.State.Queue[0].ID, head["id"].(string))
	assertEq(t, *f.c.State.Queue[0].HeadSince, f.clock.now())
}

func TestRound2TinyPassesAfterCapacityWindow(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(4, m("mem", gib(8), "expect", 7200.0))
	f.ask(6, m("mem", gib(10), "agent", "head"))
	f.clock.advance(BackfillPassWindow + 1)
	assertState(t, f.ask(1, m("expect", 36000.0)), "granted")
	assertState(t, f.ask(2, m("expect", 1.0)), "waiting")
}

func TestRound2TinyPassesDuringOverrun(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(4, m("mem", gib(8), "expect", 600.0))
	f.ask(8, m("mem", gib(14), "agent", "head"))
	medium := f.ask(3, m("mem", gib(4), "agent", "medium", "expect", 60.0))
	f.age(medium, 61, "granted")
	f.release(holder)
	assertState(t, f.ask(2, m("expect", 1.0)), "waiting")
	assertState(t, f.ask(1, m("expect", 36000.0)), "granted")
}

func TestRound2UnderusedEndingClaimCannotCreditRemainingHolder(t *testing.T) {
	f := newFixture(t)
	f.configure(12, 58, nil)
	a := f.ask(8, m("agent", "A", "expect", 3600.0))
	b := f.ask(4, m("agent", "B", "expect", 36000.0))
	f.age(a, 200, "granted")
	f.age(b, 70, "granted")
	f.setBusy(6) // A uses 2; B uses 4.
	head := f.ask(8, m("agent", "head"))
	assertState(t, f.ask(4, m("mem", gib(2), "expect", 36000.0)), "waiting")
	f.setBusy(4)
	f.release(a)
	assertEq(t, f.poll(head), "granted")
}

func TestRound2ExplicitHolderExpectWithoutHistory(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(4, m("mem", gib(8), "expect", 7200.0))
	f.ask(8, m("mem", gib(12), "agent", "head"))
	assertState(t, f.ask(3, m("mem", gib(4), "expect", 1800.0)), "granted")
	assertEq(t, *f.c.State.Queue[0].ProjectedStart, 107200.0)
}

func TestRound2HolderFallbackUsesHistoryMedian(t *testing.T) {
	f := newFixture(t)
	x := &Lease{ID: "old", Agent: "other", Label: "other job", Cores: 1, Mem: GiB}
	for _, run := range []float64{200, 300, 400} {
		f.logEnded(x, m("run", run, "code", 0))
	}
	f.clock.freeze(100000)
	y := *x
	y.Agent, y.Label, y.Granted = "new", "new job", ptr(100000.0)
	assertEq(t, f.c.holderEnd(&y, f.c.now()), 100300.0)
}

func TestRound2PastEstimateHoldersCanEndOutOfOrder(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	a := f.ask(1, m("mem", gib(2), "agent", "A", "expect", 36000.0))
	b := f.ask(1, m("mem", gib(8), "agent", "B", "expect", 600.0))
	f.age(a, 40000, "granted")
	f.age(b, 1200, "granted")
	head := f.ask(1, m("mem", gib(12), "agent", "head"))
	assertState(t, f.ask(1, m("mem", gib(4), "expect", 36000.0)), "waiting")
	f.release(b)
	assertEq(t, f.poll(head), "granted")
}

func TestRound2ExplicitHoldersEndOutOfOrder(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	a := f.ask(1, m("mem", gib(2), "agent", "A", "expect", 36000.0))
	b := f.ask(1, m("mem", gib(8), "agent", "B", "expect", 600.0))
	for _, holder := range []reply{a, b} {
		f.age(holder, 300, "granted")
	}
	head := f.ask(1, m("mem", gib(12), "agent", "head"))
	assertState(t, f.ask(1, m("mem", gib(4), "expect", 36000.0)), "waiting")
	f.release(b)
	assertEq(t, f.poll(head), "granted")
}

func TestRound2TicketReasonUsesCurrentCapacityWithoutHistoryFlood(t *testing.T) {
	f := newFixture(t)
	f.ask(6)
	head := f.ask(4, m("agent", "head"))
	f.ask(1, m("mem", float64(GiB/2), "agent", "tiny"))
	count := len(f.history())
	for i := 0; i < 3; i++ {
		r := f.c.Handle(m("op", "poll", "id", head["id"]))
		assertContains(t, r["reason"], "1.0 of 8 cores free")
	}
	assertEq(t, len(f.history()), count)
}

func TestRound2StatusReasonUsesCurrentCapacity(t *testing.T) {
	f := newFixture(t)
	f.ask(6)
	f.ask(4, m("agent", "head"))
	f.ask(1, m("mem", float64(GiB/2), "agent", "tiny"))
	status := f.c.Handle(m("op", "status"))
	queue := status["queue"].([]map[string]any)
	assertContains(t, queue[0]["reason"], "1.0 of 8 cores free")
}

func TestRound2MissingBackfillReasonDoesNotBreakTick(t *testing.T) {
	f := newFixture(t)
	f.ask(6)
	f.ask(7, m("agent", "head"))
	f.ask(2, m("agent", "queued", "expect", 36000.0))
	f.c.hooks.mayPass = func(*Lease) (bool, bool) { return false, true }
	f.c.Tick()
	last := f.c.State.Queue[len(f.c.State.Queue)-1]
	assertContains(t, f.c.ticket(last.ID)["reason"], "backfill held")
}

func TestRound2GrantedHeadClearsProjectionKeys(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(6, m("expect", 600.0))
	head := f.ask(4, m("agent", "head"))
	if f.c.State.Queue[0].ProjectedStart == nil {
		t.Fatal("no projected_start on the head")
	}
	f.release(holder)
	var lease *Lease
	for _, x := range f.c.State.Leases {
		if x.ID == head["id"] {
			lease = x
		}
	}
	if lease == nil {
		t.Fatal("head not granted")
	}
	if lease.ProjectedStart != nil || lease.ProjectedEnding != nil || lease.HeadSince != nil {
		t.Fatalf("projection keys kept: %+v", lease)
	}
}

func TestTheLineIsFirstComeFirstServed(t *testing.T) {
	f := newFixture(t)
	f.ask(5)
	big := f.ask(7, m("agent", "b"))
	medium := f.ask(2, m("agent", "c")) // fits now, but must not overtake b
	assertState(t, medium, "waiting")
	assertContains(t, medium["reason"], "1 request(s) ahead")
	assertState(t, big, "waiting")
}

func TestSmallRequestsBackfillPastABlockedHead(t *testing.T) {
	f := newFixture(t)
	f.ask(6)
	assertState(t, f.ask(4, m("agent", "b")), "waiting")
	assertState(t, f.ask(1, m("mem", float64(GiB/2), "agent", "c")), "granted")
}

func TestMediumBackfillFinishesBeforeBigHead(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 600.0))
	head := f.ask(8, m("mem", gib(12), "agent", "big"))
	medium := f.ask(3, m("mem", gib(4), "agent", "medium", "expect", 60.0))
	assertState(t, medium, "granted")
	lease := f.c.State.Leases[len(f.c.State.Leases)-1]
	assertEq(t, lease.BackfillHead, head["id"].(string))
	assertContains(t, lease.BackfillReason, "expected end")
	h := f.history()
	assertContains(t, h[len(h)-1]["backfill_reason"], "backfilled")
}

func TestMediumBackfillLeavesHeadCapacity(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 600.0))
	f.ask(6, m("mem", gib(10), "agent", "big"))
	medium := f.ask(2, m("mem", gib(4), "agent", "medium", "expect", 1200.0))
	assertState(t, medium, "granted")
	assertContains(t, f.c.State.Leases[len(f.c.State.Leases)-1].BackfillReason, "leaves capacity")
}

func TestBackfillThatWouldDelayHeadIsHeldAndLogged(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 60.0))
	f.ask(8, m("mem", gib(12), "agent", "big"))
	medium := f.ask(3, m("mem", gib(4), "agent", "medium", "expect", 600.0))
	assertState(t, medium, "waiting")
	assertContains(t, medium["reason"], "would delay")
	h := f.history()
	assertContains(t, h[len(h)-1]["reason"], "would delay")
}

func TestOverrunFreezesBackfillAndTellsAgentOnce(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(4, m("mem", gib(8), "expect", 600.0))
	head := f.ask(8, m("mem", gib(14), "agent", "big"))
	medium := f.ask(3, m("mem", gib(4), "agent", "medium", "expect", 60.0))
	f.age(medium, 61, "granted")
	f.release(holder)
	later := f.ask(2, m("mem", gib(1), "agent", "later", "expect", 1.0))
	assertState(t, later, "waiting")
	assertContains(t, later["reason"], "overrun")
	f.c.admit()
	messages := []*Message{}
	for _, msg := range f.c.State.Messages {
		if strings.Contains(msg.Text, "backfill overrun") {
			messages = append(messages, msg)
		}
	}
	assertEq(t, len(messages), 1)
	assertEq(t, messages[0].To, "medium")
	overruns := 0
	for _, e := range f.history() {
		if e["event"] == "overrun" {
			overruns++
		}
	}
	assertEq(t, overruns, 1)
	f.release(medium)
	assertEq(t, f.poll(head), "granted")
}

func TestMultipleBackfillsPreserveHeadReservation(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 60.0))
	f.ask(6, m("mem", gib(12), "agent", "big"))
	first := f.ask(2, m("mem", gib(3), "agent", "first", "expect", 600.0))
	assertState(t, first, "granted")
	// Each fits beside the holder, but together they would delay the head.
	assertState(t, f.ask(2, m("mem", gib(3), "agent", "second", "expect", 600.0)), "waiting")
}

func TestOverdueBackfillThatLeavesRoomDoesNotFreezeLine(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(4, m("mem", gib(8), "expect", 600.0))
	f.ask(6, m("mem", gib(12), "agent", "big"))
	medium := f.ask(1, m("mem", gib(1), "agent", "medium", "expect", 60.0))
	f.age(medium, 61, "granted")
	assertState(t, f.ask(1, m("mem", gib(1), "agent", "tiny", "expect", 1.0)), "granted")
	for _, e := range f.history() {
		if e["event"] == "overrun" {
			t.Fatal("overrun logged")
		}
	}
	f.release(holder)
}

func TestEstimateUsesRecentSuccessfulSamplesOnly(t *testing.T) {
	f := newFixture(t)
	lease := &Lease{ID: "L0", Agent: "a", Label: "a job", Cores: 1, Mem: GiB}
	runs := []float64{9999}
	for i := 1; i <= 20; i++ {
		runs = append(runs, float64(i))
	}
	for _, run := range runs {
		f.logEnded(lease, m("run", run, "code", 0))
	}
	f.logEnded(lease, m("run", 99999.0, "code", 1))
	est, source := f.c.estimate("a", "a job")
	assertEq(t, est, 18.0)
	assertEq(t, source, "history")
}

func TestBackfillPreservesHeadroomAndDiskRules(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 60.0))
	f.ask(6, m("mem", gib(10), "agent", "big", "headroom", 2.0))
	assertState(t, f.ask(2, m("agent", "medium", "expect", 600.0)), "waiting")
	assertState(t, f.ask(1, m("agent", "disk", "expect", 1.0, "disk", map[string]any{"/": gib(1)})), "waiting")
}

func TestExpectDefaultsLearnFromSameAgentAndLabel(t *testing.T) {
	f := newFixture(t)
	est, source := f.c.estimate("a", "a job")
	assertEq(t, est, DefaultExpect)
	assertEq(t, source, "default")
	first := f.ask(1, m("expect", 90.0))
	f.age(first, 75, "granted")
	f.release(first, m("code", 0))
	second := f.ask(1)
	lease := f.c.State.Leases[len(f.c.State.Leases)-1]
	assertEq(t, lease.ExpectSource, "history")
	if lease.Expect < 75 || lease.Expect >= 76 {
		t.Fatalf("expect %v", lease.Expect)
	}
	_, source = f.c.estimate("other", "a job")
	assertEq(t, source, "history")
	_, source = f.c.estimate("a", "other job")
	assertEq(t, source, "default")
	f.release(second)
	if _, ok := f.ask(1, m("expect", 0.0))["error"]; !ok {
		t.Fatal("expect 0 accepted")
	}
	if _, ok := f.ask(1, m("expect", math.Inf(1)))["error"]; !ok {
		t.Fatal("expect inf accepted")
	}
}

func TestReviewSlidingStartAndEarlyEnd(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	a := f.ask(1, m("mem", gib(5), "agent", "A", "expect", 1800.0))
	f.ask(1, m("mem", gib(5), "agent", "B", "expect", 8*3600.0))
	head := f.ask(1, m("mem", gib(10), "agent", "big"))
	f.clock.advance(1860)
	r := f.ask(1, m("mem", gib(6), "agent", "R", "expect", 7*3600.0))
	assertState(t, r, "waiting")
	f.release(a)
	assertEq(t, f.poll(head), "granted")
}

func TestReviewTinyWithoutProjection(t *testing.T) {
	f := newFixture(t)
	f.setBusy(6)
	f.ask(4, m("agent", "head"))
	assertState(t, f.ask(1, m("mem", float64(GiB/2), "expect", 5.0)), "granted")
}

func TestReviewOldAndOverdueHoldersStillLeaveCapacity(t *testing.T) {
	f := newFixture(t)
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			f.c.State.Leases = []*Lease{}
			f.c.State.Queue = []*Lease{}
			f.setBusy(0)
			a := f.ask(6, m("mem", gib(4), "expect", 1800.0))
			if old {
				f.c.State.Leases[0].Expect = 0 // an older state without "expect"
				f.c.save()
				f.c = f.make(Options{})
			}
			f.age(a, 1900, "granted")
			f.setBusy(6)
			f.ask(4, m("agent", "head"))
			assertState(t, f.ask(1, m("mem", float64(GiB/2), "expect", 5.0)), "granted")
			// Release the tiny job so the medium job fits measured CPU.
			f.release(reply{"id": f.c.State.Leases[len(f.c.State.Leases)-1].ID})
			assertState(t, f.ask(2, m("mem", gib(1), "expect", 120.0)), "granted")
		})
	}
}

func TestReviewAvailableBoundMultipleBackfills(t *testing.T) {
	f := newFixture(t)
	f.available = 30 * GiB
	f.configure(12, 58, func(int) int64 { return 20 * GiB })
	a := f.ask(1, m("mem", gib(20), "expect", 600.0))
	head := f.ask(1, m("mem", gib(40), "agent", "big"))
	replies := []reply{}
	for i := 0; i < 3; i++ {
		replies = append(replies, f.ask(1, m("mem", gib(6), "agent", fmt.Sprintf("m%d", i), "expect", 7200.0)))
	}
	assertStrings(t, states(replies), []string{"granted", "waiting", "waiting"})
	f.available = 44 * GiB
	f.c.available = ptr(44 * GiB)
	f.release(a)
	assertEq(t, f.poll(head), "granted")
}

func TestReviewEndsBeforeStartRespectsActualAdmission(t *testing.T) {
	assertSamePassAvailableLimit(t, true)
}

func TestReviewInOrderGrantsRespectActualAdmission(t *testing.T) {
	assertSamePassAvailableLimit(t, false)
}

func assertSamePassAvailableLimit(t *testing.T, withHead bool) {
	f := newFixture(t)
	f.available = 42 * GiB
	holderPID, candidatePID := os.Getpid(), os.Getppid()
	f.configure(12, 58, func(pid int) int64 {
		if pid == holderPID {
			return 20 * GiB
		}
		return 0
	})
	f.ask(1, m("mem", gib(20), "pid", holderPID, "expect", 600.0))
	f.available = 22 * GiB
	f.c.Tick()
	if withHead {
		assertState(t, f.ask(1, m("mem", gib(30), "agent", "big")), "waiting")
	}
	// Queue all candidates before one pass, with no new availability sample.
	f.c.hooks.admit = func() (bool, bool) { return false, true }
	replies := []reply{}
	for i := 0; i < 4; i++ {
		replies = append(replies, f.ask(1, m("mem", gib(8), "pid", candidatePID,
			"agent", fmt.Sprintf("m%d", i), "expect", 300.0)))
	}
	f.c.hooks.admit = nil
	inner := f.c.footprint
	calls := 0
	f.c.footprint = func(pid int) int64 { calls++; return inner(pid) }
	f.c.admit()
	if calls > 2 {
		t.Fatalf("footprint called %d times", calls)
	}
	got := []string{}
	for _, r := range replies {
		got = append(got, f.c.ticket(r["id"].(string))["state"].(string))
	}
	assertStrings(t, got, []string{"granted", "granted", "waiting", "waiting"})
	var total int64
	granted := []*Lease{}
	for _, x := range f.c.State.Leases {
		if x.PID == candidatePID {
			granted = append(granted, x)
			total += x.Mem
		}
	}
	if total > 18*GiB {
		t.Fatalf("granted %d", total)
	}
	if withHead {
		for _, x := range granted {
			assertContains(t, x.BackfillReason, "expected end before")
		}
	} else {
		kind, _ := f.c.why(f.c.State.Queue[0])
		assertEq(t, kind, "available")
	}
}

func TestReviewAvailableReservesOnlyUnmeasuredWarmingMemory(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.available = 22 * GiB
	f.configure(12, 58, func(int) int64 { return 3 * GiB })
	f.ask(1, m("mem", gib(8)))
	// Of 18G usable, only the unmeasured 5G is reserved: 13G still fits.
	assertState(t, f.ask(1, m("mem", gib(13))), "granted")
	assertState(t, f.ask(1, m("mem", gib(9))), "waiting")
	// Underused claims stop reducing availability when warmup ends.
	f.clock.advance(Warmup)
	f.c.admit()
	assertEq(t, len(f.c.State.Queue), 0)
}

func TestReviewMeasuredCPUProjection(t *testing.T) {
	f := newFixture(t)
	f.configure(12, 58, nil)
	for _, ar := range []struct {
		agent string
		run   float64
	}{{"A", 7200}, {"B", 300}} {
		f.logEnded(&Lease{ID: "old", Agent: ar.agent, Label: ar.agent + " job", Cores: 1, Mem: GiB},
			m("run", ar.run, "code", 0))
	}
	a := f.ask(8, m("mem", gib(4), "agent", "A", "expect", 7200.0))
	b := f.ask(1, m("mem", gib(30), "agent", "B", "expect", 300.0))
	for _, r := range []reply{a, b} {
		f.age(r, 120, "granted")
	}
	f.setBusy(3)
	head := f.ask(6, m("mem", gib(40), "agent", "big"))
	assertState(t, f.ask(1, m("mem", gib(20), "expect", 3600.0)), "waiting")
	assertStrings(t, f.c.State.Queue[0].ProjectedEnding, []string{b["id"].(string)})
	f.release(b)
	assertEq(t, f.poll(head), "granted")
}

func TestReviewQueuedLockOrder(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(2), "expect", 600.0))
	f.ask(6, m("mem", gib(2), "agent", "big"))
	f.ask(5, m("agent", "g1", "locks", []any{"gpu"}, "expect", 600.0))
	later := f.ask(1, m("agent", "g2", "locks", []any{"gpu"}, "expect", 36000.0))
	assertState(t, later, "waiting")
	assertContains(t, later["reason"], "lock")
}

func TestReviewHistoryVolumeAndNoTickWrites(t *testing.T) {
	f := newFixture(t)
	for _, cpu := range []bool{false, true} {
		t.Run(fmt.Sprintf("cpu=%v", cpu), func(t *testing.T) {
			f.c.State.Leases = []*Lease{}
			f.c.State.Queue = []*Lease{}
			f.available = 12 * GiB
			if cpu {
				f.available = 64 * GiB
			}
			f.setBusy(0)
			f.c.Tick()
			a := f.ask(4, m("mem", gib(4), "expect", 600.0))
			if cpu {
				f.age(a, 100, "granted")
				f.setBusy(5)
			}
			f.ask(6, m("agent", "big"))
			if cpu {
				f.ask(4, m("mem", gib(1), "agent", "m", "expect", 60.0))
			} else {
				f.ask(2, m("mem", gib(9), "agent", "m", "expect", 60.0))
			}
			f.c.Tick()
			n := len(f.history())
			// _save not called: no tick changes the state, so the file is
			// never rewritten (removing it shows any write).
			if err := os.Remove(f.state); err != nil {
				t.Fatal(err)
			}
			f.c.saved = nil
			for i := 0; i < 50; i++ {
				if cpu {
					f.busy = 5 + float64(i%7)/10
				} else {
					f.available = int64((12 + float64(i%7)/10) * float64(GiB))
				}
				f.c.Tick()
			}
			assertEq(t, len(f.history()), n)
			if _, err := os.Stat(f.state); err == nil {
				t.Fatal("tick saved the state")
			}
		})
	}
}

func TestReviewFootprintsCachedPerPass(t *testing.T) {
	f := newFixture(t)
	f.available = 40 * GiB
	f.configure(64, 200, nil)
	for i := 0; i < 12; i++ {
		f.ask(1, m("mem", gib(2), "agent", fmt.Sprintf("l%d", i), "expect", float64(600+i)))
	}
	f.ask(1, m("mem", gib(60), "agent", "big"))
	for i := 0; i < 8; i++ {
		f.ask(1, m("mem", gib(3), "agent", fmt.Sprintf("q%d", i), "expect", 7200.0))
	}
	calls := 0
	f.c.footprint = func(int) int64 { calls++; return GiB }
	f.c.admit()
	if calls > len(f.c.State.Leases) {
		t.Fatalf("footprint called %d times for %d leases", calls, len(f.c.State.Leases))
	}
}

func TestReviewEstimateFiltersPercentileFallbackAndCache(t *testing.T) {
	f := newFixture(t)
	x := &Lease{ID: "L0", Agent: "a", Label: "work", Cores: 1, Mem: GiB}
	for i := 1; i < 20; i++ {
		f.logEnded(x, m("run", float64(i), "code", 0))
	}
	f.logEnded(x, m("run", 90000.0, "code", 0))
	for _, extra := range []map[string]any{{}, {"why": "process exited"}, {"held": true, "code": 0}, {"code": 1}} {
		e := m("run", 99999.0)
		for k, v := range extra {
			e[k] = v
		}
		f.logEnded(x, e)
	}
	est, source := f.c.estimate("a", "work")
	assertEq(t, est, 18.0)
	assertEq(t, source, "history")
	// Cached: the history is read once (gone now, the estimates stay).
	if err := os.Remove(filepath.Join(f.dir, "history.jsonl")); err != nil {
		t.Fatal(err)
	}
	est, source = f.c.estimate("other", "work")
	assertEq(t, est, 18.0)
	assertEq(t, source, "history")
	for i := 0; i < 5; i++ {
		est, _ = f.c.estimate("a", "work")
		assertEq(t, est, 18.0)
	}
}

func TestReviewCheckUsesLearnedEstimateWithQueue(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 600.0))
	f.ask(8, m("mem", gib(12), "agent", "head"))
	f.logEnded(&Lease{ID: "L0", Agent: "probe", Label: "probe job", Cores: 3, Mem: 4 * GiB},
		m("run", 30.0, "code", 0))
	req := m("op", "check", "agent", "probe", "label", "probe job", "cores", 3.0, "mem", gib(4))
	if ok, _ := f.c.Handle(req)["ok"].(bool); !ok {
		t.Fatal("check refused")
	}
	assertState(t, f.ask(3, m("mem", gib(4), "agent", "probe")), "granted")
}

func TestReviewExpectRejectsBooleanAndNonnumeric(t *testing.T) {
	f := newFixture(t)
	for i, value := range []any{true, false, "10m", []any{}, map[string]any{}, math.NaN(), math.Inf(1), 0.0} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if _, ok := f.ask(1, m("expect", value))["error"]; !ok {
				t.Fatalf("acquire accepted expect %v", value)
			}
			if _, ok := f.c.Handle(m("op", "check", "expect", value))["error"]; !ok {
				t.Fatalf("check accepted expect %v", value)
			}
		})
	}
}

func TestReviewCapacityBackfillCutoff(t *testing.T) {
	f := newFixture(t)
	f.ask(4, m("mem", gib(8), "expect", 600.0))
	head := f.ask(6, m("mem", gib(10), "agent", "head"))
	f.ageKey(head, BackfillPassWindow+1, "head_since")
	assertState(t, f.ask(2, m("mem", gib(4), "expect", 7200.0)), "waiting")
	assertState(t, f.ask(1, m("expect", 1.0)), "granted")
}

func TestReviewProjectionIsPinnedBeforeAgingCutoff(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	a := f.ask(1, m("mem", gib(5), "agent", "A", "expect", 60.0))
	f.ask(1, m("mem", gib(5), "agent", "B", "expect", 8*3600.0))
	head := f.ask(1, m("mem", gib(10), "agent", "big"))
	queued := f.c.State.Queue[0]
	initial := *queued.ProjectedStart
	f.clock.advance(61)
	assertState(t, f.ask(1, m("mem", gib(6), "expect", 7*3600.0)), "waiting")
	if *queued.ProjectedStart > initial {
		t.Fatalf("projection moved later: %v > %v", *queued.ProjectedStart, initial)
	}
	f.release(a)
	assertEq(t, f.poll(head), "granted")
}

func TestReviewHolderEndsEarlyAndHeadStartsImmediately(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	holder := f.ask(4, m("mem", gib(8), "expect", 1800.0))
	head := f.ask(6, m("mem", gib(10), "agent", "head"))
	assertState(t, f.ask(2, m("mem", gib(4), "expect", 7200.0)), "granted")
	f.clock.advance(30)
	f.release(holder)
	assertEq(t, f.poll(head), "granted")
}

func TestReviewProjectionPreservesOutsideLoadAndHeadroom(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(4, m("expect", 600.0))
	f.age(holder, 120, "granted")
	f.setBusy(6)
	f.vms = []VM{{PID: 1, Cores: 2, Mem: GiB}}
	f.c.vms = f.vms
	if f.c.projectedFit(&Lease{Cores: 7, Mem: GiB}, f.c.State.Leases, nil) {
		t.Fatal("fits despite outside load")
	}
	f.setBusy(0)
	f.vms, f.c.vms = nil, nil
	if f.c.projectedFit(&Lease{Cores: 2, Mem: GiB, Headroom: 4}, nil, &Lease{Cores: 1, Mem: GiB}) {
		t.Fatal("fits despite headroom")
	}
}

func TestReviewCombinedExclusiveLockStuckAndBackfilledLease(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(4, m("mem", gib(8), "expect", 600.0))
	head := f.ask(8, m("mem", gib(12), "agent", "head"))
	backfill := f.ask(3, m("mem", gib(4), "agent", "backfill", "expect", 30.0))
	assertState(t, backfill, "granted")
	f.release(head)
	perf := f.ask(1, m("agent", "perf", "exclusive", true))
	f.age(perf, ExclusivePassWindow+1, "asked")
	assertState(t, f.ask(1, m("expect", 1.0)), "waiting")
	f.release(perf)
	// A held GPU lock still gates a scoped exclusive beside a backfill.
	f.c.Handle(m("op", "lock", "agent", "owner", "name", "gpu"))
	gpu := f.ask(1, m("agent", "gpu", "exclusive_locks", []any{"gpu"}))
	assertState(t, gpu, "waiting")
	f.release(holder)
	f.c.Handle(m("op", "unlock", "agent", "owner", "name", "gpu"))
	assertEq(t, f.poll(gpu), "granted")
	assertEq(t, f.poll(backfill), "granted")
	f.available = 5 * GiB
	f.c.footprint = func(int) int64 { return 0 }
	// These underused jobs are already past startup when the head is stuck.
	for _, lease := range f.c.State.Leases {
		f.ageLease(lease, Warmup, "granted")
	}
	f.c.Tick()
	stuck := f.ask(1, m("mem", gib(10), "agent", "stuck", "locks", []any{"nas"}))
	f.age(stuck, StuckAfter+1, "asked")
	assertState(t, f.ask(1, m("mem", float64(GiB/2), "locks", []any{"nas"})), "granted")
}

func TestReviewUnchangedPollDoesNotRewriteState(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(1)
	f.c.Handle(m("op", "poll", "id", holder["id"]))
	before, err := os.ReadFile(f.state)
	if err != nil {
		t.Fatal(err)
	}
	// Removing the file shows any rewrite.
	if err := os.Remove(f.state); err != nil {
		t.Fatal(err)
	}
	f.c.Handle(m("op", "poll", "id", holder["id"]))
	if _, err := os.Stat(f.state); err == nil {
		t.Fatalf("unchanged poll rewrote the state (was %d bytes)", len(before))
	}
}

func TestReviewAuthoritativeStaleAvailableSample(t *testing.T) {
	f := newFixture(t)
	f.available = 42 * GiB
	f.configure(12, 58, func(int) int64 { return 20 * GiB })
	f.ask(1, m("mem", gib(20), "expect", 600.0))
	f.available = 22 * GiB
	f.c.Tick()
	f.ask(1, m("mem", gib(30), "agent", "big"))
	// Longer than the explicit holder estimate: exercise leaves-capacity.
	replies := []reply{}
	for i := 0; i < 4; i++ {
		replies = append(replies, f.ask(1, m("mem", gib(8), "agent", fmt.Sprintf("m%d", i), "expect", 7200.0)))
	}
	assertStrings(t, states(replies), []string{"granted", "waiting", "waiting", "waiting"})
}

func TestReviewHolderMedianAndCandidatePercentileAreDistinct(t *testing.T) {
	f := newFixture(t)
	x := &Lease{ID: "old", Agent: "a", Label: "a job", Cores: 1, Mem: GiB}
	for run := 10; run < 210; run += 10 {
		f.logEnded(x, m("run", float64(run), "code", 0))
	}
	f.clock.freeze(100000)
	est, source := f.c.estimate("a", "a job")
	assertEq(t, est, 180.0)
	assertEq(t, source, "history")
	y := *x
	y.Granted, y.Expect = ptr(100000.0), 180
	assertEq(t, f.c.holderEnd(&y, f.c.now()), 100105.0)
	z := *x
	z.Granted = ptr(99000.0)
	assertEq(t, f.c.holderEnd(&z, f.c.now()), 100060.0)
}

func TestReviewHeldRunNeverTeachesAnEstimate(t *testing.T) {
	f := newFixture(t)
	held := f.ask(1, m("running", true))
	f.age(held, 120, "granted")
	f.release(held, m("code", 0))
	est, source := f.c.estimate("a", "a job")
	assertEq(t, est, DefaultExpect)
	assertEq(t, source, "default")
}

func TestCPUJobsPassAHeadWaitingForALock(t *testing.T) {
	f := newFixture(t)
	f.ask(2, m("mem", gib(4), "agent", "gpu1", "locks", []any{"gpu"})) // holds the GPU
	head := f.ask(2, m("mem", gib(4), "agent", "gpu2", "locks", []any{"gpu"}))
	assertState(t, head, "waiting")
	// Needs no GPU and leaves room for the head: starts now.
	assertState(t, f.ask(3, m("mem", gib(4), "agent", "cpu")), "granted")
	// Wants the same lock: stays behind the head.
	assertState(t, f.ask(1, m("mem", float64(GiB/2), "agent", "gpu3", "locks", []any{"gpu"})), "waiting")
	// The GPU holder's share frees with the lock; 3 more cores would still
	// leave the head short once it does: waits.
	assertState(t, f.ask(4, m("mem", gib(1), "agent", "cpu2")), "waiting")
}

func TestHeadWaitingForCapacityWithAFreeLockIsNotOvertaken(t *testing.T) {
	f := newFixture(t)
	f.ask(6)
	assertState(t, f.ask(4, m("agent", "gpu", "locks", []any{"gpu"})), "waiting")
	assertState(t, f.ask(2, m("agent", "c")), "waiting")
}
