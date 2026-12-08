package main

import (
	"strings"
	"testing"
)

func TestLongExclusiveRequestsAreRefused(t *testing.T) {
	f := newFixture(t)
	r := f.ask(4, m("exclusive", true, "expect", 12*3600.0))
	if e, _ := r["error"].(string); !strings.Contains(e, "--exclusive-lock") {
		t.Fatalf("12h --exclusive: %v", r)
	}
	if r := f.ask(4, m("exclusive_locks", []any{"gpu"}, "expect", 12*3600.0)); r["error"] != nil {
		t.Fatalf("--exclusive-lock refused: %v", r)
	}
	if r := f.ask(1, m("agent", "short", "exclusive", true, "expect", 1800.0)); r["error"] != nil {
		t.Fatalf("30m --exclusive refused: %v", r)
	}
}

func messagesTo(f *fixture, to, part string) int {
	n := 0
	for _, msg := range f.c.State.Messages {
		if msg.To == to && strings.Contains(msg.Text, part) {
			n++
		}
	}
	return n
}

func TestAnExclusiveLeaseHoldingUpTheLineIsReportedThenDemoted(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	holder := f.ask(6, m("agent", "timing", "label", "bench", "exclusive", true))
	assertEq(t, f.poll(holder), "granted")
	f.c.coresPeak[f.lease(holder).ID] = 3.2 // it uses about 3 of its 6 cores
	waiter := f.ask(2, m("agent", "ship", "label", "gate"))
	assertEq(t, f.poll(waiter), "waiting")

	f.clock.advance(ExclusiveBlockTell + 1)
	f.c.Tick()
	f.c.Tick()
	if messagesTo(f, "timing", "kept 1 request(s) waiting") != 1 || messagesTo(f, "all", "kept 1 request(s) waiting") != 1 {
		t.Fatalf("not told once: %v", f.c.State.Messages)
	}
	assertEq(t, f.poll(waiter), "waiting")

	f.clock.advance(ExclusiveMaxHold - ExclusiveBlockTell)
	f.c.Tick()
	x := f.lease(holder)
	if x.Exclusive || x.Headroom != ExclusiveDemoteHeadroom || x.Cores != 4 || x.Demoted == "" {
		t.Fatalf("not demoted: exclusive %v headroom %v cores %v", x.Exclusive, x.Headroom, x.Cores)
	}
	assertEq(t, f.poll(waiter), "granted") // 4 + 2 headroom + 2 of 8
	if messagesTo(f, "all", "no longer --exclusive") != 1 {
		t.Fatalf("demotion not announced: %v", f.c.State.Messages)
	}
}

func TestAnExclusiveLeaseAloneIsNotDemoted(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(wallClock())
	holder := f.ask(6, m("exclusive", true))
	f.clock.advance(2 * ExclusiveMaxHold)
	f.c.Tick()
	if !f.lease(holder).Exclusive {
		t.Fatal("demoted with nothing waiting")
	}
}

func TestDemoteHandsOverOnRequest(t *testing.T) {
	f := newFixture(t)
	holder := f.ask(6, m("agent", "timing", "exclusive", true))
	waiter := f.ask(1, m("agent", "other"))
	assertEq(t, f.poll(waiter), "waiting")
	r := f.c.Handle(m("op", "demote", "id", holder["id"], "agent", "supervisor", "headroom", 1.0))
	if r["error"] != nil || f.lease(holder).Exclusive || f.lease(holder).Headroom != 1 {
		t.Fatalf("demote: %v", r)
	}
	assertEq(t, f.poll(waiter), "granted")
	if r := f.c.Handle(m("op", "demote", "id", holder["id"])); r["error"] == nil {
		t.Fatal("demoted twice")
	}
	a, err := parseArgs([]string{"demote", "L1", "--headroom", "3"})
	if err != nil || a.ID != "L1" || a.Headroom != 3 {
		t.Fatalf("parse: %v %v", a, err)
	}
}

func TestHoldAndWatchersRefuseLaunchdAndTheService(t *testing.T) {
	f := newFixture(t)
	for _, pid := range []float64{0, 1} {
		if r := f.ask(1, m("running", true, "pid", pid)); r["error"] == nil {
			t.Fatalf("hold --pid %v accepted", pid)
		}
	}
}
