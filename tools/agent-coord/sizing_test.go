package main

import (
	"strings"
	"testing"
)

// seedPeaks gives label runs that peaked at peaks (as if from history).
func seedPeaks(f *fixture, label string, peaks ...int64) {
	f.c.runs("a", label) // load the (empty) history first: it would replace these
	f.c.peakSamples[anyKey(label)] = peaks
}

func TestRequestFarAbovePeakIsWarnedWithASuggestedSize(t *testing.T) {
	f := newFixture(t)
	seedPeaks(f, "sizing", 3*GiB, 4*GiB)
	r := f.ask(1, m("label", "sizing", "mem", float64(12*GiB)))
	w, _ := r["warning"].(string)
	if !strings.Contains(w, "--mem 4.6G (peak + 15%)") || !strings.Contains(w, "4.0G over 2 run(s)") {
		t.Fatalf("warning %q", w)
	}
	for _, extra := range []map[string]any{
		m("label", "sizing", "mem", float64(6*GiB)),                          // under 2x
		m("label", "sizing", "mem", float64(12*GiB), "peak", float64(4*GiB)), // peak given
		m("label", "unknown", "mem", float64(12*GiB)),                        // no history
	} {
		if r := f.ask(1, extra); r["warning"] != nil {
			t.Fatalf("%v: warning %q", extra, r["warning"])
		}
	}
	check := f.c.Handle(m("op", "check", "agent", "a", "label", "sizing", "cores", 1.0, "mem", float64(12*GiB)))
	if check["warning"] == nil {
		t.Fatal("check does not warn")
	}
}

func TestPeakIsWhatAdmissionCountsWhileMemStaysTheCap(t *testing.T) {
	f := newFixture(t)
	f.available = 24 * GiB
	f.c.Tick()
	f.ask(1, m("label", "holder", "mem", float64(10*GiB)))
	without := f.ask(1, m("agent", "b", "label", "big", "mem", float64(12*GiB)))
	if f.poll(without) != "waiting" {
		t.Fatal("12G started beside 10G of 16G")
	}
	f.release(without)
	with := f.ask(1, m("agent", "b", "label", "big", "mem", float64(12*GiB), "peak", float64(4*GiB)))
	if f.poll(with) != "granted" {
		t.Fatalf("with --peak 4G: %v", f.c.blocked(f.lease(with)))
	}
	x := f.lease(with)
	if x.Mem != 12*GiB || f.c.memClaim(x) != withMargin(4*GiB) {
		t.Fatalf("mem %d claim %d", x.Mem, f.c.memClaim(x))
	}
	if r := f.ask(1, m("mem", float64(GiB), "peak", float64(2*GiB))); r["error"] == nil {
		t.Fatal("--peak above --mem accepted")
	}
}

func TestAWaitingOversizedRequestIsToldItWouldStartAtItsPeak(t *testing.T) {
	f := newFixture(t)
	f.available = 24 * GiB
	f.c.Tick()
	seedPeaks(f, "sizing", 4*GiB)
	f.ask(1, m("agent", "holder", "label", "holder", "mem", float64(10*GiB)))
	r := f.ask(1, m("agent", "b", "label", "sizing", "mem", float64(12*GiB)))
	if f.poll(r) != "waiting" {
		t.Fatal("started")
	}
	f.c.Tick()
	told := 0
	for _, msg := range f.c.State.Messages {
		if msg.To == "b" && strings.Contains(msg.Text, "would start now at --mem 4.6G") {
			told++
		}
	}
	if told != 1 {
		t.Fatalf("told %d times: %v", told, f.c.State.Messages)
	}
}
