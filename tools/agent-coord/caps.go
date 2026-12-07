package main

import (
	"fmt"
	"math"
	"runtime"
)

// Tunables of LeaseCaps (variables so tests can shorten them).
var (
	capsCPUWindow = 10.0
	capsMemGrace  = 5.0
	capsMinDuty   = 0.05
)

// CapAction is something LeaseCaps wants done: warn, term, kill, throttle or
// unthrottle, with a human-readable reason.
type CapAction struct {
	Kind, Text string
}

// ProcSample is one process's CPU seconds so far and memory footprint.
type ProcSample struct {
	CPU float64
	Mem int64
}

type capsWindowEntry struct{ t, used, dt float64 }

// LeaseCaps holds sampled caps for a lease's process tree where the kernel
// offers none (macOS: no cgroups, and setrlimit/taskpolicy -m memory limits
// are not enforced). Pure policy: feed it samples, apply what it returns.
//
// Memory: past mem it warns once; past mem * DarwinMemKill it sends TERM,
// then KILL to whatever survives capsMemGrace seconds.
// CPU: once the tree has averaged more than cores * DarwinCPUSlack over
// capsCPUWindow seconds, it runs the tree on a duty cycle (stopped for part
// of each period) sized so the average comes back to cores, and lets go when
// demand falls to the lease's size.
type LeaseCaps struct {
	Cores     float64
	Mem       int64
	KillAt    int64
	CPUCap    bool
	Duty      float64
	Peak      int64
	Warned    bool
	Killing   *float64
	Throttled bool

	prev   map[any]ProcSample
	prevT  float64
	window []capsWindowEntry
	calm   int
}

// newLeaseCaps makes the policy; totalCores <= 0 means this computer's.
func newLeaseCaps(cores float64, mem int64, totalCores float64) *LeaseCaps {
	if totalCores <= 0 {
		totalCores = float64(runtime.NumCPU())
	}
	return &LeaseCaps{
		Cores:  cores,
		Mem:    mem,
		KillAt: int64(float64(mem) * math.Max(DarwinMemKill, 1.0)),
		CPUCap: cores < totalCores,
		Duty:   1.0,
	}
}

// Step takes a sample {process key: (cpu seconds, memory footprint)} at time
// t and returns the actions to take.
func (c *LeaseCaps) Step(t float64, sample map[any]ProcSample) []CapAction {
	var actions []CapAction
	var mem int64
	for _, s := range sample {
		mem += s.Mem
	}
	if mem > c.Peak {
		c.Peak = mem
	}
	if c.Killing != nil {
		if t-*c.Killing >= capsMemGrace && len(sample) > 0 {
			actions = append(actions, CapAction{"kill", "still running after TERM"})
		}
		return actions
	}
	if c.Mem < mem && mem <= c.KillAt && !c.Warned {
		c.Warned = true
		actions = append(actions, CapAction{"warn", fmt.Sprintf(
			"uses %s, over its --mem %s; it is stopped at %s",
			human(float64(mem)), human(float64(c.Mem)), human(float64(c.KillAt)))})
	}
	if mem > c.KillAt {
		c.Killing = ptr(t)
		c.Duty = 1.0
		return append(actions, CapAction{"term", fmt.Sprintf("used %s, over %s (--mem %s)",
			human(float64(mem)), human(float64(c.KillAt)), human(float64(c.Mem)))})
	}
	prev, prevT := c.prev, c.prevT
	c.prev, c.prevT = sample, t
	if prev == nil || t <= prevT || !c.CPUCap {
		return actions
	}
	used := 0.0
	for key, s := range sample {
		if p, ok := prev[key]; ok {
			used += math.Max(s.CPU-p.CPU, 0)
		}
	}
	dt := t - prevT
	c.window = append(c.window, capsWindowEntry{t, used, dt})
	for len(c.window) > 0 && c.window[0].t <= t-capsCPUWindow {
		c.window = c.window[1:]
	}
	span := 0.0
	for _, w := range c.window {
		span += w.dt
	}
	if c.Duty >= 1.0 {
		rate := 0.0
		if span > 0 {
			total := 0.0
			for _, w := range c.window {
				total += w.used
			}
			rate = total / span
		}
		if span >= capsCPUWindow*0.8 && rate > c.Cores*math.Max(DarwinCPUSlack, 1.0) {
			c.Duty = math.Max(c.Cores/rate, capsMinDuty)
			c.calm = 0
			if !c.Throttled {
				c.Throttled = true
				actions = append(actions, CapAction{"throttle", fmt.Sprintf(
					"averaged %.1f cores over %.0fs, more than its %s", rate, span, g(c.Cores))})
			}
		}
		return actions
	}
	// Throttled: the tree ran duty of the period, so its demand is rate/duty.
	demand := used / dt / c.Duty
	target := 1.0
	if demand > 0 {
		target = c.Cores / demand
	}
	if target >= 1.0 {
		c.calm++
		if c.calm >= 5 {
			c.Duty, c.Throttled = 1.0, false
			c.window = nil
			return append(actions, CapAction{"unthrottle", fmt.Sprintf("demand fell to %.1f cores", demand)})
		}
	} else {
		c.calm = 0
	}
	c.Duty = math.Min(math.Max(0.5*c.Duty+0.5*math.Min(target, 1.0), capsMinDuty), 1.0)
	return actions
}
