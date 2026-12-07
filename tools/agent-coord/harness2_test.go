package main

// Helpers for coordinator2_test.go (test_agent_coord.py CoordinatorTest,
// from stuck_head through test_history_rotates_by_size).

import (
	"math"
	"os"
	"strings"
	"testing"
)

// stuckHead queues a head that has waited, short of actually available memory.
func (f *fixture) stuckHead(available int64, mem float64, locks []any, waited float64) reply {
	f.t.Helper()
	f.available = available
	f.c.Tick()
	head := f.ask(4, m("mem", mem, "agent", "big", "locks", locks))
	assertEq(f.t, head["state"], any("waiting"))
	f.c.State.Queue[0].Asked -= waited
	return head
}

// measureLeases ticks until the smoothed measurements settle, with each
// lease pid using usage[pid] cores and the host busy (default: their sum).
func (f *fixture) measureLeases(usage map[int]float64, busy *float64, trees map[int][]int) {
	cpu := map[int]float64{}
	total := 0.0
	for pid, cores := range usage {
		cpu[pid] = 0
		total += cores
	}
	f.c.cpuSeconds = func(pid int) (float64, bool) { v, ok := cpu[pid]; return v, ok }
	f.c.treePIDs = func(pid int) []int {
		if t, ok := trees[pid]; ok {
			return t
		}
		return []int{pid}
	}
	if busy != nil {
		total = *busy
	}
	f.setBusy(total)
	saved := f.clock.mono
	f.clock.freezeMono(1000)
	f.c.Tick()
	for i := 0; i < 80; i++ {
		f.clock.advanceMono(4)
		for pid, cores := range usage {
			cpu[pid] += cores * 4
		}
		f.c.Tick()
	}
	f.clock.mono = saved
}

func (f *fixture) freeCores() float64 {
	return f.c.Handle(m("op", "status"))["free"].(map[string]any)["cores"].(float64)
}

func (f *fixture) fits(cores float64) bool {
	return f.c.Handle(m("op", "check", "cores", cores, "mem", gib(1)))["ok"].(bool)
}

func (f *fixture) timed(size, headroom float64, pid int, extra map[string]any) reply {
	f.configure(12, 58, nil)
	if pid == 0 {
		pid = os.Getpid()
	}
	req := m("agent", "perf", "exclusive_locks", []any{"gpu"}, "headroom", headroom, "pid", float64(pid))
	for k, v := range extra {
		req[k] = v
	}
	lease := f.ask(size, req)
	f.age(lease, Warmup+1, "granted")
	return lease
}

// admissible is the largest request (in tenths of a core) a check admits.
func (f *fixture) admissible() float64 {
	best := 0.0
	for n := 1; n <= 120; n++ {
		if f.fits(float64(n) / 10) {
			best = math.Max(best, float64(n)/10)
		}
	}
	return best
}

func (f *fixture) assertAdmissible(expected float64) {
	f.t.Helper()
	// Smoothed measurements settle a hair off whole cores: within a step.
	got := f.admissible()
	if !(expected-0.1-1e-9 <= got && got <= expected) {
		f.t.Fatalf("admissible %v, want %v", got, expected)
	}
}

func assertAlmost(t *testing.T, got, want float64, places int) {
	t.Helper()
	if math.Round((got-want)*math.Pow(10, float64(places))) != 0 {
		t.Fatalf("got %v, want %v (to %d places)", got, want, places)
	}
}

func assertContains(t *testing.T, s any, sub string) {
	t.Helper()
	str, _ := s.(string)
	if !strings.Contains(str, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}

func state(r reply) string { s, _ := r["state"].(string); return s }

// setConst sets a package variable for the test, restoring it afterwards.
func setConst[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func eventsOf(h []map[string]any, event string) []map[string]any {
	out := []map[string]any{}
	for _, e := range h {
		if e["event"] == event {
			out = append(out, e)
		}
	}
	return out
}

func eqStrings(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
