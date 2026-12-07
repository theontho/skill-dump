package main

// Helpers for coordinator3_test.go (the second half of test_agent_coord.py's
// CoordinatorTest).

import (
	"os/exec"
	"strings"
	"testing"
)

// sampleIO ticks twice four seconds apart with each lease pid using
// usage[pid] cores, every footprint 1G and the host busy by their sum.
func (f *fixture) sampleIO(usage map[int]float64) {
	cpu := map[int]float64{}
	for pid := range usage {
		cpu[pid] = 0
	}
	f.c.cpuSeconds = func(pid int) (float64, bool) {
		v, ok := cpu[pid]
		return v, ok
	}
	f.c.footprint = func(int) int64 { return GiB }
	sum := 0.0
	for _, v := range usage {
		sum += v
	}
	f.setBusy(sum)
	f.clock.freezeMono(1000)
	f.c.Tick()
	f.clock.advanceMono(4)
	for pid, cores := range usage {
		cpu[pid] += cores * 4
	}
	f.c.Tick()
}

// stuckHead is a head that has waited, short of actually available memory.
func (f *fixture) stuckHead(available int64, mem float64, locks []any, waited float64) reply {
	f.t.Helper()
	f.available = available
	f.c.Tick()
	head := f.ask(4, m("mem", mem, "agent", "big", "locks", locks))
	assertEq(f.t, head["state"], any("waiting"))
	f.c.State.Queue[0].Asked -= waited
	return head
}

// sleeper starts a process that sleeps until killed.
func sleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

func (f *fixture) inbox(agent string) []*Message {
	return f.c.Handle(m("op", "inbox", "agent", agent))["messages"].([]*Message)
}

func (f *fixture) check(req map[string]any) bool {
	req["op"] = "check"
	return f.c.Handle(req)["ok"].(bool)
}

func (f *fixture) status() reply { return f.c.Handle(m("op", "status")) }

func statusLeases(r reply) []map[string]any { return r["leases"].([]map[string]any) }

func assertContains(t *testing.T, s any, sub string) {
	t.Helper()
	str, _ := s.(string)
	if !strings.Contains(str, sub) {
		t.Fatalf("%q does not contain %q", s, sub)
	}
}

func assertError(t *testing.T, r reply) {
	t.Helper()
	if _, ok := r["error"]; !ok {
		t.Fatalf("expected an error, got %v", r)
	}
}

func historyEvents(f *fixture, event string) []map[string]any {
	out := []map[string]any{}
	for _, e := range f.history() {
		if e["event"] == event {
			out = append(out, e)
		}
	}
	return out
}
