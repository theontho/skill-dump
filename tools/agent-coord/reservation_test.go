package main

import (
	"strings"
	"testing"
)

func TestAReservationHandsItsCapacityToLaterRequestsAndGetsItBack(t *testing.T) {
	f := newFixture(t)
	res := f.ask(6, m("agent", "ship", "label", "ship hold", "mem", float64(8*GiB), "reserve", true, "expect", 600.0))
	assertEq(t, f.poll(res), "granted")
	other := f.ask(4, m("agent", "other", "label", "build"))
	assertEq(t, f.poll(other), "waiting")

	step := f.ask(4, m("agent", "ship", "label", "gate step", "mem", float64(4*GiB), "from_reservation", res["id"]))
	assertEq(t, f.poll(step), "granted") // ahead of the waiting request, in the reservation's place
	r := f.lease(res)
	if r.Cores != 2 || r.Mem != 4*GiB {
		t.Fatalf("reservation left %v cores %d", r.Cores, r.Mem)
	}
	assertEq(t, f.poll(other), "waiting") // nothing was freed for it

	more := f.ask(3, m("agent", "ship", "label", "gate step", "from_reservation", res["id"]))
	if e, _ := more["error"].(string); !strings.Contains(e, "has left (2 cores, 4.0G)") {
		t.Fatalf("over the reservation: %v", more)
	}
	f.release(step)
	if r.Cores != 6 || r.Mem != 8*GiB {
		t.Fatalf("not given back: %v cores %d", r.Cores, r.Mem)
	}
	assertEq(t, f.poll(other), "waiting")
	for _, e := range f.history() {
		if e["event"] == "started" && e["label"] == "gate step" && e["from_reservation"] != res["id"] {
			t.Fatalf("start not attributed: %v", e)
		}
	}
}

func TestFromReservationNeedsARunningReservationAndNoOwnLocks(t *testing.T) {
	f := newFixture(t)
	plain := f.ask(2)
	if r := f.ask(1, m("from_reservation", plain["id"])); r["error"] == nil {
		t.Fatal("took a plain lease as a reservation")
	}
	res := f.ask(4, m("reserve", true, "expect", 600.0))
	if r := f.ask(1, m("from_reservation", res["id"], "locks", []any{"nas"})); r["error"] == nil {
		t.Fatal("accepted its own lock")
	}
	a, err := parseArgs([]string{"run", "--cores=1", "--mem=1G", "--label", "x", "--from-reservation", "L7", "--", "true"})
	if err != nil || leaseRequest(a, 1)["from_reservation"] != "L7" {
		t.Fatalf("parse: %v %v", a, err)
	}
}
