package main

import (
	"fmt"
	"math"
	"strings"
)

// sampleTelemetry records cgroup counters of each lease's job (found in
// its process tree), its CPU total and its peak cores over PeakWindow
// windows; tree CPU seconds (every) where no cgroup is known. Called
// outside the lock except for the final update.
func (c *Coordinator) sampleTelemetry(mono float64, every map[string]float64) {
	type lease struct {
		id      string
		pid     int
		managed bool
	}
	c.mu.Lock()
	leases := []lease{}
	for _, x := range c.State.Leases {
		if x.PID > 0 && x.MissingSince == nil {
			leases = append(leases, lease{x.ID, x.PID, x.RunUnit != ""})
		}
	}
	known := map[string]map[string]bool{}
	for _, l := range leases {
		known[l.id] = map[string]bool{}
		for group := range c.telGroups[l.id] {
			known[l.id][group] = true
		}
	}
	foundAt := map[string]float64{}
	for k, v := range c.telFoundAt {
		foundAt[k] = v
	}
	c.mu.Unlock()
	found := map[string]map[string]bool{}
	for _, l := range leases {
		at, ok := foundAt[l.id]
		if !ok || mono-at >= TrackInterval {
			found[l.id] = c.leaseCgroups(l.pid, l.managed)
		}
	}
	type key struct{ id, group string }
	stats := map[key]map[string]int64{}
	for _, l := range leases {
		for group := range known[l.id] {
			stats[key{l.id, group}] = c.cgroupStats(group)
		}
		for group := range found[l.id] {
			if _, done := stats[key{l.id, group}]; !done {
				stats[key{l.id, group}] = c.cgroupStats(group)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		live[x.ID] = true
	}
	for _, l := range leases {
		if !live[l.id] {
			continue
		}
		if groups, ok := found[l.id]; ok {
			c.telFoundAt[l.id] = mono
			if c.telGroups[l.id] == nil {
				c.telGroups[l.id] = map[string]bool{}
			}
			for group := range groups {
				c.telGroups[l.id][group] = true
			}
		}
		tel := c.tel[l.id]
		if tel == nil {
			tel = &telemetry{Groups: map[string]map[string]int64{}}
			c.tel[l.id] = tel
		}
		for group := range c.telGroups[l.id] {
			if s := stats[key{l.id, group}]; s != nil {
				tel.Groups[group] = s // a gone group keeps its last
			}
		}
		var cpu float64
		if len(tel.Groups) > 0 {
			var usec int64
			for _, gr := range tel.Groups {
				usec += gr["usage_usec"]
			}
			cpu = float64(usec) / 1e6
		} else if seconds, ok := every[l.id]; ok {
			// A process tree's CPU time drops when a child exits and its time
			// leaves the tree (never reaped into it, or not counted on this
			// platform): add only increases, so the total never goes back.
			if tel.CPU0 == nil {
				tel.CPU0 = ptr(seconds)
			}
			if tel.CPU != nil {
				cpu = *tel.CPU
			}
			cpu += math.Max(0, seconds-*tel.CPU0)
			*tel.CPU0 = seconds
		} else {
			continue
		}
		tel.CPU = ptr(cpu)
		if tel.Window == nil || cpu < tel.Window[1] {
			tel.Window = &[2]float64{mono, cpu}
		} else if mono-tel.Window[0] >= PeakWindow {
			tel.Peak = math.Max(tel.Peak, (cpu-tel.Window[1])/(mono-tel.Window[0]))
			tel.Window = &[2]float64{mono, cpu}
		}
	}
}

// sampleGPU records GPU utilization and memory, every GPUSample, while a
// lease holds the gpu lock.
func (c *Coordinator) sampleGPU(mono float64) {
	if mono-c.gpuAt < GPUSample {
		return
	}
	c.mu.Lock()
	holders := []string{}
	for _, x := range c.State.Leases {
		if contains(x.Locks, "gpu") {
			holders = append(holders, x.ID)
		}
	}
	c.mu.Unlock()
	if len(holders) == 0 {
		return
	}
	c.gpuAt = mono
	util, mem, ok := c.gpuStats()
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range holders {
		tel := c.tel[id]
		if tel == nil {
			tel = &telemetry{Groups: map[string]map[string]int64{}}
			c.tel[id] = tel
		}
		gpu := [4]float64{}
		if tel.GPU != nil {
			gpu = *tel.GPU
		}
		tel.GPU = &[4]float64{gpu[0] + 1, gpu[1] + util, math.Max(gpu[2], util), math.Max(gpu[3], float64(mem))}
	}
}

func (c *Coordinator) sampleLeaseCPU(now float64, samples map[string]float64) {
	previous := c.cpuSample
	c.cpuSample = &cpuSample{now, samples}
	c.measuredCores = map[string]float64{}
	c.rawCores = map[string]float64{}
	if previous == nil || now <= previous.At {
		c.ownCores = map[string]float64{}
		return
	}
	own, sizes := map[string]float64{}, map[string]float64{}
	for _, x := range c.State.Leases {
		after, ok1 := samples[x.ID]
		before, ok2 := previous.Secs[x.ID]
		if !ok1 || !ok2 {
			continue
		}
		raw := math.Max(0, after-before) / (now - previous.At)
		c.rawCores[x.ID] = raw // uncapped: idle and growth decisions
		c.measuredCores[x.ID] = math.Min(x.Cores, raw)
		// Smoothed like busy, starting from 0 as the host-wide figure
		// effectively does: never subtract more than it holds.
		smoothed := c.ownCores[x.ID]
		own[x.ID] = smoothed + BusySmoothing*(raw-smoothed)
		// Its size, smoothed the same way: after a shrink, the busy figure
		// still holds its earlier use for a while.
		was, ok := c.sizeAvg[x.ID]
		if !ok {
			was = x.Cores
		}
		sizes[x.ID] = was + BusySmoothing*(x.Cores-was)
	}
	c.ownCores = own
	c.sizeAvg = sizes
}

func (c *Coordinator) hintIO(now float64) bool {
	lowSince := map[lowKey]float64{}
	changed := false
	for _, x := range c.State.Leases {
		if x.IO || x.IOHint || x.Elastic || c.now()-granted(x, c.now()) < Warmup {
			continue
		}
		cpu, haveCPU := c.measuredCores[x.ID]
		var mem int64
		if x.Mem != 0 {
			mem = c.footprintOf(x.PID)
		}
		type low struct{ resource, detail string }
		lows := []low{}
		if x.Cores >= 2 && haveCPU && cpu < 0.15*x.Cores {
			lows = append(lows, low{"cpu", fmt.Sprintf("%.2f of %s cores", cpu, g(x.Cores))})
		}
		if float64(mem) < 0.15*float64(x.Mem) {
			lows = append(lows, low{"mem", fmt.Sprintf("%s of %s RAM", human(float64(mem)), human(float64(x.Mem)))})
		}
		due := []string{}
		for _, l := range lows {
			key := lowKey{x.ID, l.resource}
			since, ok := c.lowSince[key]
			if !ok {
				since = now
			}
			lowSince[key] = since
			if now-since >= IOHintAfter {
				due = append(due, l.detail)
			}
		}
		if len(due) > 0 {
			x.IOHint = true
			c.post("agent-coord", x.Agent, fmt.Sprintf(
				"%s (%s) is using %s held. If this is a download or other IO-bound job, use --io "+
					"(or --cores 1); if it needs less RAM, use a smaller --mem.",
				x.ID, x.Label, strings.Join(due, ", ")))
			changed = true
		}
	}
	c.lowSince = lowSince
	return changed
}

type leaseMemory struct {
	Use  int64
	Peak *int64
}

// leaseMemory is (in use, kernel scope peak) of pid's process tree: the
// larger of its resident-plus-swapped footprint and its run scopes'
// unreclaimable use.
func (c *Coordinator) leaseMemory(pid int) leaseMemory {
	use := c.footprint(pid)
	scopeUse, peak, ok := c.scopeMemory(pid)
	if !ok {
		return leaseMemory{use, nil}
	}
	return leaseMemory{max(use, scopeUse), peak}
}

// samplePeaks records each lease's memory use (beside the available
// sample), its peaks and when its peak last rose by a ramp step, and its peak
// CPU use.
func (c *Coordinator) samplePeaks(wall, mono float64, cpu map[string]float64,
	memory map[int]leaseMemory, trees map[int]map[int]bool) {
	leases := c.State.Leases
	pids := map[int]bool{}
	for _, x := range leases {
		pids[x.PID] = true
	}
	raw := map[int]int64{}
	for pid := range pids {
		raw[pid] = memory[pid].Use
	}
	own := map[int]int64{}
	for pid := range pids {
		// A lease started inside another's tree is measured on its own: take
		// the outermost such trees out of the outer lease's use.
		inner := []int{}
		for q := range pids {
			if q != pid && trees[pid][q] {
				inner = append(inner, q)
			}
		}
		var sub int64
		for _, q := range inner {
			top := true
			for _, r := range inner {
				if r != q && trees[r][q] {
					top = false
					break
				}
			}
			if top {
				sub += raw[q]
			}
		}
		own[pid] = max(0, raw[pid]-sub)
	}
	use := map[string]int64{}
	sharing := map[int][]*Lease{}
	order := []int{}
	for _, x := range leases {
		if _, ok := sharing[x.PID]; !ok {
			order = append(order, x.PID)
		}
		sharing[x.PID] = append(sharing[x.PID], x)
	}
	for _, pid := range order {
		group := sharing[pid]
		budget := own[pid] // leases on one process count its use once
		for i, x := range group {
			take := budget
			if i != len(group)-1 {
				take = min(x.Mem, budget)
			}
			use[x.ID] = take
			budget -= take
		}
	}
	for id := range c.memUse {
		if _, ok := use[id]; !ok {
			delete(c.memUse, id)
		}
	}
	for id := range c.memPeak {
		if _, ok := use[id]; !ok {
			delete(c.memPeak, id)
		}
	}
	for id := range c.memStep {
		if _, ok := use[id]; !ok {
			delete(c.memStep, id)
		}
	}
	for id := range c.scopePeak {
		if _, ok := use[id]; !ok {
			delete(c.scopePeak, id)
		}
	}
	for id := range c.coresPeak {
		if _, ok := use[id]; !ok {
			delete(c.coresPeak, id)
		}
	}
	for id := range c.peakOwn {
		if _, ok := use[id]; !ok {
			delete(c.peakOwn, id)
		}
	}
	for _, x := range leases {
		c.memUse[x.ID] = use[x.ID]
		peak := max(c.memPeak[x.ID], use[x.ID])
		c.memPeak[x.ID] = peak
		step, ok := c.memStep[x.ID]
		if !ok || float64(peak-step.Peak) > math.Max(MemRampStep*float64(x.Mem), float64(MemRampMin)) {
			c.memStep[x.ID] = memStep{peak, wall}
		}
		if p := memory[x.PID].Peak; p != nil {
			c.scopePeak[x.ID] = max(c.scopePeak[x.ID], *p)
		}
	}
	previous := c.peakCPU
	c.peakCPU = &cpuSample{mono, cpu}
	if previous == nil || mono <= previous.At {
		return
	}
	for id, seconds := range cpu {
		before, ok := previous.Secs[id]
		if _, live := use[id]; !ok || !live {
			continue
		}
		rate := math.Max(0, seconds-before) / (mono - previous.At)
		smoothed := c.peakOwn[id] + BusySmoothing*(rate-c.peakOwn[id])
		c.peakOwn[id] = smoothed
		c.coresPeak[id] = math.Max(c.coresPeak[id], smoothed)
	}
}

// Tick measures the host and every lease, then admits what fits.
func (c *Coordinator) Tick() {
	sample := c.measure()
	stamp := c.mono()
	c.refreshTracking(stamp)
	sampleExclusive := stamp-c.exclusiveSampleAt >= ExclusiveSample
	type pair struct {
		id  string
		pid int
	}
	c.mu.Lock()
	leases, targets := []pair{}, []pair{}
	watchGPU := false
	for _, x := range c.State.Leases {
		if x.PID > 0 && x.MissingSince == nil {
			leases = append(leases, pair{x.ID, x.PID})
			if x.IO || len(c.exclusiveResources(x)) > 0 || x.MinCores > 0 || (x.Cores >= 2 && !x.IOHint) {
				targets = append(targets, pair{x.ID, x.PID})
			}
		}
		if sampleExclusive && (x.Exclusive || contains(x.ExclusiveLocks, "gpu")) {
			watchGPU = true
		}
	}
	c.mu.Unlock()
	now := c.mono()
	pids := map[int]bool{}
	for _, l := range leases {
		pids[l.pid] = true
	}
	type cpu struct {
		secs float64
		ok   bool
	}
	byPID := map[int]cpu{}
	for pid := range pids {
		secs, ok := c.cpuSeconds(pid)
		byPID[pid] = cpu{secs, ok}
	}
	samples, every := map[string]float64{}, map[string]float64{}
	for _, l := range targets {
		if v := byPID[l.pid]; v.ok {
			samples[l.id] = v.secs
		}
	}
	for _, l := range leases {
		if v := byPID[l.pid]; v.ok {
			every[l.id] = v.secs
		}
	}
	trees := map[int]map[int]bool{}
	if len(pids) > 1 {
		for pid := range pids {
			set := map[int]bool{}
			tree := c.treePIDs
			if c.realTrees {
				tree = c.walks.tree
			}
			for _, p := range tree(pid) {
				set[p] = true
			}
			trees[pid] = set
		}
	}
	memory := map[int]leaseMemory{}
	for pid := range pids {
		memory[pid] = c.leaseMemory(pid)
	}
	var gpu *float64
	if watchGPU {
		if v, ok := c.gpuSample(); ok {
			gpu = ptr(v)
		}
	}
	c.FinishJobs()
	if c.jobTelemetry {
		c.sampleTelemetry(now, every)
		c.sampleGPU(now)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.trees = map[string]map[int]bool{}
	for _, l := range targets {
		if tree, ok := trees[l.pid]; ok && byPID[l.pid].ok {
			c.trees[l.id] = tree
		}
	}
	c.sampleLeaseCPU(now, samples)
	c.samplePeaks(c.now(), now, every, memory, trees)
	c.saveLearned(false)
	c.vms = sample.VMs
	c.available = ptr(sample.Available)
	c.cpuPSI = sample.CPUPSI
	// Smoothed over ~10 s: a moment's burst shouldn't hold the line.
	c.busy += BusySmoothing * (sample.Busy - c.busy)
	c.reloadConfig()
	changed := c.prune()
	if sampleExclusive {
		c.exclusiveSampleAt = stamp
		if c.monitorExclusive(c.now(), gpu) {
			changed = true
		}
	}
	if c.hintIO(now) {
		changed = true
	}
	if c.capExclusive(c.now()) {
		changed = true
	}
	if c.admit() {
		changed = true
	}
	if c.rebalance() {
		changed = true
	}
	if c.checkAlerts(every) {
		changed = true
	}
	if changed {
		c.save()
	}
}
