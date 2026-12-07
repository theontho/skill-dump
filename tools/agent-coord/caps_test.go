package main

import (
	"math"
	"testing"
)

func kinds(actions []CapAction) []string {
	out := []string{}
	for _, a := range actions {
		out = append(out, a.Kind)
	}
	return out
}

func equalKinds(t *testing.T, actions []CapAction, want ...string) {
	t.Helper()
	got := kinds(actions)
	if len(got) != len(want) {
		t.Fatalf("actions %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("actions %v, want %v", got, want)
		}
	}
}

func one(cpu float64, mem int64) map[any]ProcSample { return map[any]ProcSample{1: {cpu, mem}} }

func TestLeaseCapsWarnsOnceOverMemThenTermsAndKillsPastTheMargin(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	equalKinds(t, caps.Step(0, one(0, GiB/2)))
	equalKinds(t, caps.Step(1, one(0, GiB+1)), "warn")
	equalKinds(t, caps.Step(2, one(0, GiB+2)))
	// Summed over the tree.
	equalKinds(t, caps.Step(3, map[any]ProcSample{1: {0, GiB / 2}, 2: {0, GiB}}), "term")
	if caps.Peak != GiB+GiB/2 {
		t.Fatalf("peak %d", caps.Peak)
	}
	equalKinds(t, caps.Step(4, one(0, 0)))
	equalKinds(t, caps.Step(3+capsMemGrace, one(0, 0)), "kill")
	equalKinds(t, caps.Step(20, map[any]ProcSample{})) // nothing left to kill
}

func TestLeaseCapsMarginIsConfigurableAndNeverBelowMem(t *testing.T) {
	saved := DarwinMemKill
	defer func() { DarwinMemKill = saved }()
	DarwinMemKill = 0.5
	if got := newLeaseCaps(1, GiB, 8).KillAt; got != GiB {
		t.Fatalf("kill at %d", got)
	}
	DarwinMemKill = 2.0
	if got := newLeaseCaps(1, GiB, 8).KillAt; got != 2*GiB {
		t.Fatalf("kill at %d", got)
	}
}

// runFor feeds one sample a second of a tree wanting demand cores, which
// gets Duty of it.
func runFor(caps *LeaseCaps, start float64, seconds int, demand, cpu float64) ([]CapAction, float64, float64) {
	var actions []CapAction
	t := start
	for i := 0; i < seconds; i++ {
		t++
		cpu += demand * caps.Duty
		actions = append(actions, caps.Step(t, one(cpu, 0))...)
	}
	return actions, cpu, t
}

func TestLeaseCapsBriefBurstsAreNotThrottled(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, cpu, now := runFor(caps, 0, 2, 6, 0) // 12 + 8 core-s in 10 s
	more, _, _ := runFor(caps, now, 8, 1, cpu)
	equalKinds(t, append(actions, more...))
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsSustainedOveruseIsThrottledThenReleased(t *testing.T) {
	caps := newLeaseCaps(2, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, cpu, now := runFor(caps, 0, 12, 8, 0)
	equalKinds(t, actions, "throttle")
	actions, cpu, now = runFor(caps, now, 20, 8, cpu)
	equalKinds(t, actions)
	if math.Abs(caps.Duty*8-2) > 0.2 {
		t.Fatalf("duty %v: not back to its 2 cores", caps.Duty)
	}
	actions, _, _ = runFor(caps, now, 10, 1, cpu)
	equalKinds(t, actions, "unthrottle")
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsExitedAndNewProcessesDoNotCountAsCPU(t *testing.T) {
	caps := newLeaseCaps(1, GiB, 8)
	caps.Step(0, one(100, 0))
	for i := 1; i < 15; i++ { // a new process each second, with prior CPU time
		caps.Step(float64(i), map[any]ProcSample{i + 1: {500, 0}})
	}
	if caps.Duty != 1.0 {
		t.Fatalf("duty %v", caps.Duty)
	}
}

func TestLeaseCapsWholeMachineLeaseIsNeverThrottled(t *testing.T) {
	caps := newLeaseCaps(8, GiB, 8)
	caps.Step(0, one(0, 0))
	actions, _, _ := runFor(caps, 0, 30, 8, 0)
	equalKinds(t, actions)
}
