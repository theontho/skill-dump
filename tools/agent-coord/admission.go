package main

import (
	"fmt"
	"math"
	"sort"
)

// -- admission

// vmsUnleased are measured VMs not already counted by a lease (a hold on the VM).
func (c *Coordinator) vmsUnleased() []VM {
	held := map[int]bool{}
	for _, x := range c.State.Leases {
		held[x.PID] = true
	}
	out := []VM{}
	for _, vm := range c.vms {
		if !held[vm.PID] {
			out = append(out, vm)
		}
	}
	return out
}

func (c *Coordinator) vmCores() float64 {
	sum := 0.0
	for _, vm := range c.vmsUnleased() {
		sum += vm.Cores
	}
	return sum
}

func (c *Coordinator) vmMem() int64 {
	var sum int64
	for _, vm := range c.vmsUnleased() {
		sum += vm.Mem
	}
	return sum
}

// unleased is cores busy with work nobody leased (agents not using
// agent-coord). A lease counted once (see countedOnce) counts here as in
// netBusy: a just-shrunk elastic lease's use still in the smoothed busy
// figure is its own, not someone else's. Every other lease counts its claim.
func (c *Coordinator) unleased() float64 {
	once, outerOf := c.countedOnce(), c.nesting()
	leased := 0.0
	for _, x := range c.State.Leases {
		claim := c.cpuClaim(x)
		if own, ok := c.ownCores[x.ID]; ok && once[x.ID] {
			if _, nested := outerOf[x.ID]; !nested {
				claim = math.Max(claim, math.Min(own, c.sizeAvg[x.ID]))
			}
		}
		leased += claim
	}
	return math.Max(0, c.busy-c.vmCores()-leased)
}

// cpuClaim is the full size for a CPU lease; observed use for IO (zero
// before sampling).
func (c *Coordinator) cpuClaim(x *Lease) float64 {
	if x.IO {
		return c.measuredCores[x.ID]
	}
	return x.Cores
}

// learnedCores is the label's learned CPU claim (see LearnedCPU), or false
// when it has too few measured runs or the lease must count at its size.
func (c *Coordinator) learnedCores(x *Lease) (float64, bool) {
	if !c.learnedCPU || x.IO || x.Reserve || x.Exclusive || len(x.ExclusiveLocks) > 0 ||
		x.Headroom != 0 || x.MaxCores > 0 || x.Label == "" {
		return 0, false
	}
	c.runs(x.Agent, x.Label) // loads the history once
	samples := c.coresSamples[agentKey(x.Agent, x.Label)]
	if len(samples) < CPULearnRuns {
		samples = c.coresSamples[anyKey(x.Label)]
	}
	if len(samples) < CPULearnRuns {
		// A new label: its project's recent runs, given more of them.
		if project := c.project(x); project != "default" {
			if all := c.coresSamples[projectKey(project)]; len(all) >= CPULearnProjectRuns {
				samples = all
			}
		}
	}
	if len(samples) < CPULearnRuns {
		return 0, false
	}
	sorted := append([]float64{}, samples...)
	sort.Float64s(sorted)
	p90 := sorted[int(math.Ceil(0.9*float64(len(sorted))))-1]
	return math.Max(CPULearnFloor, p90*(1+CPULearnMargin)), true
}

// cpuNeed is the cores a lease is admitted and warmed up at: its claim, or
// its label's learned claim when that is smaller.
func (c *Coordinator) cpuNeed(x *Lease) float64 {
	claim := c.cpuClaim(x)
	if learned, ok := c.learnedCores(x); ok {
		return math.Min(claim, learned)
	}
	return claim
}

// cpuLimit is the cores req may be admitted within: the machine's, or
// cpuOvercommit times them while host CPU pressure is low and no running
// lease or req needs its cores guaranteed.
func (c *Coordinator) cpuLimit(req *Lease) float64 {
	cores, _ := c.capacity()
	if c.cpuOvercommit <= 1 || c.cpuPSI == nil || *c.cpuPSI > CPUPSILimit ||
		req.Exclusive || len(req.ExclusiveLocks) > 0 || req.Headroom != 0 || req.Reserve {
		return cores
	}
	for _, x := range c.State.Leases {
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive) {
			return cores
		}
	}
	return cores * c.cpuOvercommit
}

// memClaim is the memory admission counts for x: its size, or with --peak
// that peak plus PeakSizingMargin (--mem stays the hard cap).
func (c *Coordinator) memClaim(x *Lease) int64 {
	if x.IO && x.Granted != nil {
		return max(x.Mem, c.footprintOf(x.PID))
	}
	if x.Peak > 0 && !x.IO {
		return min(x.Mem, withMargin(x.Peak))
	}
	return x.Mem
}

func withMargin(peak int64) int64 {
	return int64(math.Ceil(float64(peak) * (1 + PeakSizingMargin)))
}

// labelPeak is the largest measured peak of x's label's recent runs: this
// agent's, else any agent's, and how many runs that is.
func (c *Coordinator) labelPeak(x *Lease) (int64, int) {
	c.runs(x.Agent, x.Label) // loads the history once
	peaks := c.peakSamples[agentKey(x.Agent, x.Label)]
	if len(peaks) == 0 {
		peaks = c.peakSamples[anyKey(x.Label)]
	}
	var top int64
	for _, p := range peaks {
		top = max(top, p)
	}
	return top, len(peaks)
}

// oversized is a warning when x asks for more than OversizeFactor times
// its label's measured peak (and at least OversizeMin more), or "".
func (c *Coordinator) oversized(x *Lease) string {
	if x.IO || x.Peak > 0 {
		return ""
	}
	peak, runs := c.labelPeak(x)
	if runs == 0 || peak <= 0 || float64(x.Mem) <= OversizeFactor*float64(peak) || x.Mem-peak < OversizeMin {
		return ""
	}
	return fmt.Sprintf("--mem %s is over %gx what %s peaked at (%s over %d run(s)); --mem %s (peak + %.0f%%) "+
		"would do, or pass --peak if you measured it elsewhere", human(float64(x.Mem)), OversizeFactor, x.Label,
		human(float64(peak)), runs, human(float64(withMargin(peak))), PeakSizingMargin*100)
}

// fitsAt says whether x would start now, ignoring the line, at mem.
func (c *Coordinator) fitsAt(x *Lease, mem int64) bool {
	probe := *x
	probe.Mem, probe.Peak = mem, 0
	kind, _ := c.why(&probe)
	return kind == ""
}

// measuredMemOf attributes a PID's footprint only once, even across
// multiple leases.
func (c *Coordinator) measuredMemOf(leases []*Lease) map[string]int64 {
	remaining, out := map[int]int64{}, map[string]int64{}
	for _, x := range leases {
		budget, ok := remaining[x.PID]
		if !ok {
			budget = c.footprintOf(x.PID)
			remaining[x.PID] = budget
		}
		out[x.ID] = min(c.memClaim(x), budget)
		remaining[x.PID] -= out[x.ID]
	}
	return out
}

func sumValues[K comparable](m map[K]int64) int64 {
	var sum int64
	for _, v := range m {
		sum += v
	}
	return sum
}

// -- measured memory admission

func (c *Coordinator) memTotal() int64 {
	_, mem := c.capacity()
	return mem + ReserveMem
}

// growth is the memory lease x may still take beyond its use at the last
// sample: back up to its peak in full, then a share of the rest of its size:
// all of it while the lease is young, unsampled or still ramping up (its
// peak rose in the last MemRamp), else MemGrowth of it but at least
// MemGrowthFloor. Never more than its size less its use: the hard cap stops
// it there. A reserved lease (--reserve) holds all of that for its whole life.
func (c *Coordinator) growth(x *Lease, now float64) int64 {
	size := c.memClaim(x)
	use := min(c.memUse[x.ID], size)
	if x.Reserve {
		return size - use
	}
	peak := min(max(c.memPeak[x.ID], use), size)
	left := size - peak
	_, sampled := c.memUse[x.ID]
	if sampled {
		if expected, ok := c.labelCeiling(x); ok && peak <= expected {
			// Runs of this label peaked below expected: once sampled, count
			// growth to it (at least the floor), young or not. A lease that
			// goes past it loses this and counts as below.
			return (peak - use) + max(min(left, MemGrowthFloor), min(expected, size)-peak)
		}
	}
	roseAt := math.Inf(-1)
	if step, ok := c.memStep[x.ID]; ok {
		roseAt = step.At
	}
	granted := now
	if x.Granted != nil {
		granted = *x.Granted
	}
	ramping := !sampled || now-granted < MemRamp || now-roseAt < MemRamp
	share := left
	if !ramping {
		share = max(min(left, MemGrowthFloor), int64(MemGrowth*float64(left)))
	}
	return (peak - use) + share
}

// labelCeiling is the largest measured peak of the lease's label's last
// runs (this agent's, else any agent's) plus PeakSizingMargin, once it has
// MemHistoryRuns successful measured runs.
func (c *Coordinator) labelCeiling(x *Lease) (int64, bool) {
	if !MemHistory || x.IO {
		return 0, false
	}
	if x.Peak > 0 {
		return withMargin(x.Peak), true
	}
	c.runs(x.Agent, x.Label) // loads the history once
	peaks := c.peakSamples[agentKey(x.Agent, x.Label)]
	if len(peaks) < MemHistoryRuns {
		peaks = c.peakSamples[anyKey(x.Label)]
	}
	if len(peaks) < MemHistoryRuns {
		return 0, false
	}
	top := peaks[0]
	for _, p := range peaks {
		top = max(top, p)
	}
	return int64(math.Ceil(float64(top) * (1 + PeakSizingMargin))), true
}

// memRoom is (room, overcommit room) for new leases under measured
// admission, with the leases in ending gone (they return what they use), or
// ok=false when it is off or nothing has been measured yet.
//
// room: memory actually available (at most RAM), less every remaining
// lease's growth allowance, the reserve and MemMargin of RAM.
// overcommit room: what MemOvercommit times the lease capacity leaves beside
// the remaining leases' sizes and unleased VMs.
func (c *Coordinator) memRoom(ending []*Lease) (int64, int64, bool) {
	if !c.measuredMem || c.available == nil {
		return 0, 0, false
	}
	now := c.now()
	total := c.memTotal()
	gone := map[*Lease]bool{}
	var freed int64
	for _, x := range ending {
		gone[x] = true
		freed += min(c.memUse[x.ID], c.memClaim(x))
	}
	var growth, sizes int64
	for _, x := range c.State.Leases {
		if gone[x] {
			continue
		}
		growth += c.growth(x, now)
		sizes += c.memClaim(x)
	}
	room := min(*c.available, total) + freed - growth - ReserveMem - int64(MemMargin*float64(total))
	sizes += c.vmMem()
	_, capMem := c.capacity()
	return room, int64(MemOvercommit*float64(capMem)) - sizes, true
}

// memFits says whether need (new leases at their full size) fits by measured use.
func (c *Coordinator) memFits(need int64, ending []*Lease) bool {
	room, over, ok := c.memRoom(ending)
	return ok && need <= min(room, over)
}

func (c *Coordinator) reservedCPU(leases []*Lease) float64 {
	warming := map[*Lease]bool{}
	for _, x := range c.warming() {
		warming[x] = true
	}
	sum := 0.0
	for _, x := range leases {
		if x.IO || !(warming[x] || len(x.ExclusiveLocks) > 0 || x.Reserve || x.Elastic) {
			continue
		}
		if warming[x] {
			sum += c.cpuNeed(x)
		} else {
			sum += x.Cores
		}
	}
	return sum
}

// nesting maps each measured lease whose process is inside another measured
// lease's tree (a lease started from within a lease, or two leases on one
// pid) to the outermost such lease: its measurement includes the inner
// one's use.
func (c *Coordinator) nesting() map[string]string {
	measured := []*Lease{}
	for _, x := range c.State.Leases {
		if _, ok := c.ownCores[x.ID]; ok {
			measured = append(measured, x)
		}
	}
	outerOf := map[string]string{}
	for i, x := range measured {
		for j, outer := range measured {
			if outer == x {
				continue
			}
			tree, ok := c.trees[outer.ID]
			inside := (ok && tree[x.PID]) || (!ok && x.PID == outer.PID)
			if inside && (x.PID != outer.PID || j < i) {
				outerOf[x.ID] = outer.ID
				break
			}
		}
	}
	for inner, root := range outerOf {
		seen := map[string]bool{inner: true}
		for {
			next, ok := outerOf[root]
			if !ok || seen[root] {
				break
			}
			seen[root] = true
			root = next
		}
		outerOf[inner] = root
	}
	return outerOf
}

// countedOnce are leases reserved at their full size all along, unless IO:
// exclusive on a lock (timing runs), reserved, or elastic (at their grant).
// Their own measured use comes out of the measured load.
func (c *Coordinator) countedOnce() map[string]bool {
	out := map[string]bool{}
	for _, x := range c.State.Leases {
		if !x.IO && (len(x.ExclusiveLocks) > 0 || x.Reserve || x.Elastic) {
			out[x.ID] = true
		}
	}
	return out
}

// onceCap is how much of a counted-once lease's measured use is its own: its
// size, or the size it had over the smoothing window (a shrink is not yet
// out of the busy figure either).
func (c *Coordinator) onceCap(x *Lease) float64 {
	return math.Max(x.Cores, c.sizeAvg[x.ID])
}

// netBusy is measured busy cores, less the own use of leases counted once
// (timing runs, reserved and elastic leases), so each counts once, at its
// size, not at its size plus its measured use. Only use up to its size (see
// onceCap) comes off, per outermost process tree: up to the sizes of the
// counted-once leases in it. Busy cores outside every lease's process tree
// are that lease's too, as in unleased(): what is left of them after the
// other CPU leases' unmeasured claims comes off as well, up to each
// counted-once lease's unmeasured size.
func (c *Coordinator) netBusy(released map[string]bool) float64 {
	once := c.countedOnce()
	warming := c.warmingOnce()
	for id := range released {
		delete(once, id)
		delete(warming, id)
	}
	outerOf := c.nesting()
	inside := map[string]float64{} // counted-once leases nested in each outermost tree
	if len(outerOf) > 0 {
		for _, x := range c.State.Leases {
			if root, nested := outerOf[x.ID]; nested && once[x.ID] {
				inside[root] += c.onceCap(x)
			}
		}
	}
	net := c.busy
	attributed, slack, openOnce := 0.0, 0.0, 0.0
	anyOnce := false
	for _, x := range c.State.Leases {
		if _, nested := outerOf[x.ID]; nested {
			continue
		}
		own := c.ownCores[x.ID]
		attributed += own
		if x.IO {
			continue
		}
		used := math.Min(own, x.Cores)
		if warming[x.ID] {
			// Counted at its claim in reservedCPU: only its own use (up to
			// the claim) comes off, never outside load.
			net -= math.Min(own, c.cpuNeed(x))
			continue
		}
		if once[x.ID] {
			limit := c.onceCap(x) + inside[x.ID]
			used = math.Min(own, limit)
			net -= used
			openOnce += limit - used
			anyOnce = true
		} else {
			slack += x.Cores - used
		}
	}
	if anyOnce {
		outside := c.busy - c.vmCores() - attributed
		net -= math.Min(openOnce, math.Max(0, outside-slack))
	}
	return math.Max(0, net)
}

// warmingOnce are warming CPU leases whose own measured use comes out of
// the busy figure (WarmupOnce), since they count at their claim meanwhile.
func (c *Coordinator) warmingOnce() map[string]bool {
	out := map[string]bool{}
	if !c.warmupOnce {
		return out
	}
	once := c.countedOnce()
	for _, x := range c.warming() {
		if !x.IO && !once[x.ID] {
			out[x.ID] = true
		}
	}
	return out
}

// outOfBusy are leases counted in reservedCPU whose own use netBusy takes out.
func (c *Coordinator) outOfBusy() map[string]bool {
	out := c.countedOnce()
	for id := range c.warmingOnce() {
		out[id] = true
	}
	return out
}

// warming are leases started in the last Warmup seconds: not yet at full
// speed, so not yet fully in the measurement.
func (c *Coordinator) warming() []*Lease {
	now := c.now()
	out := []*Lease{}
	for _, x := range c.State.Leases {
		granted := now
		if x.Granted != nil {
			granted = *x.Granted
		}
		if !x.Running && now-granted < Warmup {
			out = append(out, x)
		}
	}
	return out
}

// usage is (cores, memory) in use. CPU is measured, since leases mostly use
// less than they ask and sharing CPU only slows everyone a little (each
// lease is capped at its size, at nice 19); new leases count at their size
// until they ramp up. Memory counts every lease at its size, since running
// out of it means swapping or killing.
func (c *Coordinator) usage(borrow map[string]bool) (float64, int64) {
	leases := c.State.Leases
	ioUsed := 0.0
	rest := []*Lease{}
	var mem int64
	for _, x := range leases {
		if x.IO {
			ioUsed += c.cpuClaim(x)
		}
		if !borrow[x.ID] {
			rest = append(rest, x)
		}
		mem += c.memClaim(x)
	}
	cores := math.Max(c.netBusy(borrow), ioUsed) + c.reservedCPU(rest)
	return cores, mem + c.vmMem()
}

func (c *Coordinator) exclusiveResources(x *Lease) []string {
	if x.Exclusive {
		return []string{"machine"}
	}
	return x.ExclusiveLocks
}

func (c *Coordinator) usageRecord(x *Lease, resource string) *Usage {
	if x.ExclusiveUsage == nil {
		x.ExclusiveUsage = map[string]*Usage{}
	}
	u, ok := x.ExclusiveUsage[resource]
	if !ok {
		since := 0.0
		if x.Granted != nil {
			since = *x.Granted
		}
		u = &Usage{Since: since}
		x.ExclusiveUsage[resource] = u
	}
	return u
}

func (c *Coordinator) closeExclusive(x *Lease, resources []string, now float64) {
	for _, resource := range append([]string{}, resources...) {
		u := c.usageRecord(x, resource)
		c.log("exclusive-ended", x, map[string]any{"resource": resource,
			"exclusive_seconds": round(now-u.Since, 1),
			"observed_seconds":  round(u.Observed, 1),
			"active_seconds":    round(u.Active, 1)})
		delete(x.ExclusiveUsage, resource)
	}
}

func (c *Coordinator) exclusiveIdle(x *Lease, resource string, now float64) bool {
	if c.hooks.exclusiveIdle != nil {
		if idle, ok := c.hooks.exclusiveIdle(x, resource, now); ok {
			return idle
		}
	}
	u := x.ExclusiveUsage[resource]
	if u == nil {
		return false // never sampled: now - (-inf) is not within the window
	}
	sampleAt := math.Inf(-1)
	if u.SampleAt != nil {
		sampleAt = *u.SampleAt
	}
	idleSince := now
	if u.IdleSince != nil {
		idleSince = *u.IdleSince
	}
	return now-sampleAt <= 2*ExclusiveSample && now-idleSince >= ExclusiveIdleAfter
}

func (c *Coordinator) monitorExclusive(now float64, gpu *float64) bool {
	changed := false
	for _, x := range c.State.Leases {
		resources := c.exclusiveResources(x)
		if len(resources) == 0 || x.Reserve { // idle by design: no "release it" warnings
			continue
		}
		if x.ExclusiveWarnings == nil {
			x.ExclusiveWarnings = map[string]string{}
		}
		warnings := x.ExclusiveWarnings
		granted := now
		if x.Granted != nil {
			granted = *x.Granted
		}
		if _, told := warnings["overrun"]; x.ExpectSource == "explicit" && now-granted > x.Expect*1.25 && !told {
			reason := fmt.Sprintf("%s (%s) holds exclusive resources and has exceeded --expect "+
				"by more than 25%%; release any unneeded locks.", x.ID, x.Label)
			warnings["overrun"] = reason
			if !x.ExclusiveOverrunTold {
				x.ExclusiveOverrunTold = true
				c.post("agent-coord", x.Agent, reason)
				c.log("exclusive-overrun", x, map[string]any{"reason": reason})
			}
			changed = true
		}
		for _, resource := range append([]string{}, resources...) {
			u := c.usageRecord(x, resource)
			cpu, haveCPU := c.measuredCores[x.ID]
			var busy *bool
			if resource == "gpu" {
				if gpu != nil {
					busy = ptr(*gpu > 1)
				}
			} else if x.Exclusive && haveCPU {
				busy = ptr(cpu >= .05 || (gpu != nil && *gpu > 1))
			}
			before := u.SampleAt
			contiguous := before != nil && now-*before >= 0 && now-*before <= 2*ExclusiveSample &&
				busy != nil && u.Busy != nil
			if contiguous {
				elapsed := now - *before
				u.Observed += elapsed
				if *busy || *u.Busy {
					u.Active += elapsed
				}
			}
			if busy == nil || *busy {
				u.IdleSince = nil
			} else if !contiguous || u.IdleSince == nil {
				u.IdleSince = ptr(now)
			}
			u.SampleAt, u.Busy = ptr(now), busy
			key := "idle:" + resource
			if c.exclusiveIdle(x, resource, now) {
				if _, told := warnings[key]; !told {
					reason := fmt.Sprintf("%s (%s) held %s exclusively with near-zero measured use "+
						"for 15 min; release it if unneeded.", x.ID, x.Label, resource)
					warnings[key] = reason
					c.post("agent-coord", x.Agent, reason)
					c.log("exclusive-idle", x, map[string]any{"resource": resource, "reason": reason})
				}
			} else {
				delete(warnings, key)
			}
			changed = true
		}
	}
	return changed
}

// claimed is cores claimed: full size for CPU leases, measured use otherwise.
func (c *Coordinator) claimed() float64 {
	leased := 0.0
	for _, x := range c.State.Leases {
		leased += c.cpuClaim(x)
	}
	return leased + c.vmCores() + c.unleased()
}

func (c *Coordinator) tooBig(req *Lease) string {
	cores, mem := c.capacity()
	if math.Max(req.Cores, c.cpuClaim(req)+req.Headroom) > cores || req.Mem > mem {
		return fmt.Sprintf("more than this computer has (%s cores, %s)", g(cores), human(float64(mem)))
	}
	return ""
}

// why is (kind, reason) req can't start now, ignoring the line, or "" kind.
// kind is a stable category (exclusive, lock:NAME, disk, cores, mem,
// available, headroom, too-big) for the history.
func (c *Coordinator) why(req *Lease) (string, string) {
	leases := c.State.Leases
	now := c.now()
	small := req.Cores <= SmallCores && req.Mem <= SmallMem && !req.Exclusive &&
		len(req.Locks) == 0 && req.Headroom == 0 && len(req.Disk) == 0
	for _, holder := range leases {
		if holder.Exclusive {
			if !(small && c.exclusiveIdle(holder, "machine", now)) {
				return "exclusive", fmt.Sprintf("%s holds an exclusive lease (%s)", holder.Agent, holder.Label)
			}
			break
		}
	}
	if req.Exclusive && len(leases) > 0 {
		return "exclusive", fmt.Sprintf("%d other lease(s) must end first", len(leases))
	}
	for _, name := range req.Locks {
		if holder := c.lockHolder(name, req.ID); holder != "" {
			return "lock:" + name, fmt.Sprintf("%s is held by %s", name, holder)
		}
	}
	for _, mount := range sortedKeys(req.Disk) {
		free := c.diskFree(mount) - c.reservedDisk(mount) - DiskMargin
		if req.Disk[mount] > free {
			return "disk", fmt.Sprintf("%s of disk free on %s after reservations and a %s margin",
				human(float64(max(free, 0))), mount, human(float64(DiskMargin)))
		}
	}
	if tooBig := c.tooBig(req); tooBig != "" {
		return "too-big", tooBig
	}
	cores, mem := c.capacity()
	borrow := map[string]bool{}
	if small {
		for _, x := range leases {
			if x.IO || x.Headroom != 0 || x.Reserve || len(x.ExclusiveLocks) == 0 {
				continue
			}
			idle := true
			for _, name := range x.ExclusiveLocks {
				idle = idle && c.exclusiveIdle(x, name, now)
			}
			if idle {
				borrow[x.ID] = true
			}
		}
	}
	usedCores, usedMem := c.usage(borrow)
	reqCores := c.cpuClaim(req)
	// IO leases (downloads, uploads, disk streams) don't wait for free cores:
	// they barely use CPU, and their measured use still counts against
	// everyone else (and the io hint still catches misuse).
	if !req.IO && usedCores+c.cpuNeed(req) > c.cpuLimit(req)+c.eps() {
		return "cores", fmt.Sprintf("%.1f of %s cores free", math.Max(cores-usedCores, 0), g(cores)) + c.fixedHint(req)
	}
	// Memory: by reservation (every lease at its size, as always), or by
	// measured use (see memRoom) when that does not fit.
	kind, reason := "", ""
	need := c.memClaim(req)
	if usedMem+need > mem {
		kind, reason = "mem", fmt.Sprintf("%s of %s free", human(float64(max(mem-usedMem, 0))), human(float64(mem)))
	} else if c.available != nil {
		// The sample does not yet include warming leases' full claims,
		// including jobs granted earlier in this admission pass.
		var growth int64
		for _, x := range c.warming() {
			growth += max(0, c.memClaim(x)-c.footprintOf(x.PID))
		}
		available := *c.available - ReserveMem - growth
		if need > available {
			kind, reason = "available", fmt.Sprintf("only %s of memory actually available", human(float64(max(available, 0))))
		}
	}
	if kind != "" && !c.memFits(need, nil) {
		if room, over, ok := c.memRoom(nil); ok {
			reason = fmt.Sprintf("%s by reservation; %s by measured use (after growth allowances and a safety margin)",
				reason, human(float64(max(min(room, over), 0))))
		}
		return kind, reason
	}
	keeper := req
	for _, x := range leases {
		if x.Headroom > keeper.Headroom {
			keeper = x
		}
	}
	if need := keeper.Headroom; need != 0 {
		claimed := c.claimed()
		if claimed+reqCores+need > cores+c.eps() {
			whose := "this request"
			if keeper != req {
				whose = fmt.Sprintf("%s's lease %s (%s)", keeper.Agent, keeper.ID, keeper.Label)
			}
			return "headroom", fmt.Sprintf("%.1f cores unclaimed; %s are kept free for %s",
				math.Max(cores-claimed, 0), g(need), whose) + c.fixedHint(req)
		}
	}
	return "", ""
}

// stuck says whether req has waited StuckAfter for memory that no lease's
// end would free. Each lease is counted as giving back what it really holds,
// at most its size. Plain --exclusive requests wait for every lease anyway
// and keep their own rules.
func (c *Coordinator) stuck(req *Lease) bool {
	if req.Exclusive || c.available == nil {
		return false
	}
	if c.now()-req.Asked < StuckAfter {
		return false
	}
	need := c.memClaim(req)
	if need <= *c.available-ReserveMem {
		return false // fits now: anything holding it up is not memory
	}
	freed := sumValues(c.measuredMemOf(c.State.Leases))
	return need > *c.available+freed-ReserveMem
}

// blocked is why req can't start now, ignoring the line, or "".
func (c *Coordinator) blocked(req *Lease) string {
	_, reason := c.why(req)
	return reason
}

func (c *Coordinator) footprintOf(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if c.footprints == nil {
		if v, ok := c.recentFootprint(pid); ok {
			return v
		}
		return c.footprint(pid)
	}
	v, ok := c.footprints[pid]
	if !ok {
		if v, ok = c.recentFootprint(pid); !ok {
			v = c.footprint(pid)
		}
		c.footprints[pid] = v
	}
	return v
}
