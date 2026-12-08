package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

func (c *Coordinator) admit() bool {
	if c.hooks.admit != nil {
		if changed, ok := c.hooks.admit(); ok {
			return changed
		}
	}
	// Cache only within this pass; new measurements are visible next time.
	c.footprints = map[int]int64{}
	defer func() { c.footprints = nil }()
	return c.admitPass()
}

// admitPass starts requests in order, backfilling around a blocked head
// without postponing its projected start (exclusive windows keep their rules).
func (c *Coordinator) admitPass() bool {
	changed := false
	for len(c.State.Queue) > 0 {
		head := c.State.Queue[0]
		if head.HeadSince == nil {
			head.HeadSince = ptr(c.now())
			changed = true
		}
		kind, reason := c.why(head)
		if isCPUWait(kind) && c.preempt(head, nil) {
			kind, reason = c.why(head)
			changed = true
		}
		if kind == "" && c.topUp(head) {
			changed = true
		}
		if kind == "" {
			c.State.Queue = c.State.Queue[1:]
			c.grant(head, c.grantSize(head))
			changed = true
			continue
		}
		if head.ReasonKind != kind {
			c.noteKind(head, kind, c.now())
			head.Reason, head.ReasonKind = reason, kind
			c.log("waiting", head, map[string]any{"kind": kind, "reason": reason,
				"waited": round(c.now()-head.Asked, 1)})
			changed = true
		}
		if !head.Nudged && c.now()-head.Asked > NudgeAfter {
			head.Nudged = true
			for _, holder := range c.State.Leases {
				if holder.IO && c.cpuClaim(holder) < holder.Cores/2 {
					continue
				}
				if holder.Elastic {
					continue // told when it is shrunk instead
				}
				c.post("agent-coord", holder.Agent, fmt.Sprintf(
					"%s has waited %.0f min for %s cores/%s (%s); you hold lease %s (%s).",
					head.Agent, (c.now()-head.Asked)/60, g(head.Cores), human(float64(head.Mem)),
					head.Label, holder.ID, holder.Label))
			}
			changed = true
		}
		if !head.StuckTold && c.stuck(head) {
			head.StuckTold = true
			c.post("agent-coord", head.Agent, fmt.Sprintf(
				"%s (%s) needs %s, more than would be available even if every lease ended; "+
					"other jobs may now pass it. Ask for less, or free the memory held outside leases.",
				head.ID, head.Label, human(float64(head.Mem))))
			changed = true
		}
		if !head.SizeTold && (kind == "mem" || kind == "available") && c.oversized(head) != "" {
			peak, _ := c.labelPeak(head)
			if size := withMargin(peak); c.fitsAt(head, size) {
				head.SizeTold = true
				c.post("agent-coord", head.Agent, fmt.Sprintf(
					"%s (%s) waits for %s of memory but would start now at --mem %s: its label peaked at %s.",
					head.ID, head.Label, human(float64(head.Mem)), human(float64(size)), human(float64(peak))))
				changed = true
			}
		}
		before := head.ProjectedStart
		c.projection(head)
		if (before == nil) != (head.ProjectedStart == nil) || (before != nil && *before != *head.ProjectedStart) {
			changed = true
		}
		return c.backfill(head) || changed
	}
	return changed
}

// noteKind accounts the time since req's last reason change to that reason.
func (c *Coordinator) noteKind(req *Lease, kind string, now float64) {
	req.WaitKinds = c.waitKinds(req, now)
	if kind != "" {
		req.WaitKindAt = &WaitKindAt{waitKind(kind), now}
	} else {
		req.WaitKindAt = nil
	}
}

// waitKinds is seconds req has waited per reason so far (time before its
// first reason counts as "line").
func (c *Coordinator) waitKinds(req *Lease, now float64) map[string]float64 {
	kinds := map[string]float64{}
	for k, v := range req.WaitKinds {
		kinds[k] = v
	}
	current := req.WaitKindAt
	if current == nil && len(kinds) == 0 {
		current = &WaitKindAt{"line", req.Asked}
	}
	if current != nil {
		kinds[current.Kind] += math.Max(0, now-current.At)
	}
	for k, v := range kinds {
		if v < 0.05 {
			delete(kinds, k)
		}
	}
	return kinds
}

// grant starts req; a MIN:MAX request at cores (0: at its MIN, as when it
// passes a waiting head, whose projection counted it at MIN).
func (c *Coordinator) grant(req *Lease, cores float64) {
	if cores > 0 {
		req.Cores = cores
	}
	req.UnfairTold = false
	now := c.now()
	req.Granted = ptr(now)
	c.noteKind(req, "", now)
	if req.PrivateTmp {
		if path := c.privateTmp(req.ID, c.tmpRoot); path != "" {
			req.Tmp = path
		}
	}
	if !strings.HasPrefix(req.BackfillReason, "backfilled:") {
		req.BackfillReason, req.BackfillHead = "", ""
	}
	req.Reason, req.ReasonKind = "", ""
	req.HeadSince, req.ProjectedStart, req.ProjectedEnding = nil, nil, nil
	c.State.Leases = append(c.State.Leases, req)
	c.log("started", req, map[string]any{"wait": round(now-req.Asked, 1)})
}

// lockWait is the named locks head is waiting for (held by someone else).
func (c *Coordinator) lockWait(head *Lease) map[string]bool {
	out := map[string]bool{}
	for _, name := range head.Locks {
		if c.lockHolder(name, head.ID) != "" {
			out[name] = true
		}
	}
	return out
}

// leavesRoom says whether req can run alongside head once head's lock
// frees: head keeps its place, so backfill never makes it wait for cores or
// memory. Leases holding the awaited lock end when it frees, so their share
// counts as free.
func (c *Coordinator) leavesRoom(req, head *Lease, waitingFor map[string]bool) bool {
	cores, mem := c.capacity()
	usedCores, usedMem := c.usage(nil)
	ending := []*Lease{}
	for _, x := range c.State.Leases {
		for _, name := range x.Locks {
			if _, phase := x.PhaseLocks[name]; !phase && waitingFor[name] {
				ending = append(ending, x)
				break
			}
		}
	}
	freedCores := 0.0
	var freedMem int64
	for _, x := range ending {
		freedCores += c.cpuClaim(x)
		freedMem += c.memClaim(x)
	}
	needCores := c.cpuClaim(req) + c.cpuClaim(head)
	if usedCores-freedCores+c.cpuNeed(req)+c.cpuNeed(head) > cores+c.eps() {
		return false
	}
	need := req.Mem + head.Mem
	reserved := usedMem-freedMem+need <= mem
	if reserved && c.available != nil {
		freedAvailable := sumValues(c.measuredMemOf(ending))
		reserved = need <= *c.available+freedAvailable-ReserveMem
	}
	if !reserved && !c.memFits(need, ending) {
		return false
	}
	return !(head.Headroom != 0 && c.claimed()-freedCores+needCores+head.Headroom > cores+c.eps())
}

// remember adds a successful run to the learned samples.
func (c *Coordinator) remember(e map[string]any) {
	run, runOK := num(e["run"])
	if e["event"] != "ended" || !isInt(e["code"]) || truthy(e["held"]) || truthy(e["why"]) ||
		truthy(e["reserve"]) || !runOK || !isNumber(e["run"]) || math.IsInf(run, 0) || math.IsNaN(run) || run <= 0 {
		return
	}
	if code, _ := num(e["code"]); code != 0 {
		return
	}
	label, _ := e["label"].(string)
	agent, _ := e["agent"].(string)
	at := numOr(e, "time", 0)
	c.learnedDirty = true
	for _, key := range []runKey{agentKey(agent, label), anyKey(label)} {
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		samples := append(c.samples[key], run)
		if len(samples) > RunsKept {
			samples = samples[len(samples)-RunsKept:]
		}
		c.samples[key] = samples
		if isInt(e["mem_peak"]) {
			peak, _ := num(e["mem_peak"])
			peaks := append(c.peakSamples[key], int64(peak))
			if len(peaks) > MemHistoryKeep {
				peaks = peaks[len(peaks)-MemHistoryKeep:]
			}
			c.peakSamples[key] = peaks
		}
		if isNumber(e["cores_peak"]) && isNumber(e["cores"]) && !truthy(e["io"]) && !truthy(e["exclusive"]) {
			// A short run never reaches its smoothed peak: count it at its size.
			sample, _ := num(e["cores_peak"])
			cores, _ := num(e["cores"])
			if run < CPULearnMinRun {
				sample = cores
			}
			list := append(c.coresSamples[key], math.Min(sample, cores))
			if len(list) > CPULearnKeep {
				list = list[len(list)-CPULearnKeep:]
			}
			c.coresSamples[key] = list
		}
	}
	// The project's CPU across all its labels: a fallback for labels with
	// too few runs of their own (most labels are new; see learnedCores).
	if project, _ := e["project"].(string); project != "" && project != "default" &&
		isNumber(e["cores_peak"]) && isNumber(e["cores"]) && !truthy(e["io"]) && !truthy(e["exclusive"]) &&
		!truthy(e["elastic"]) && run >= CPULearnMinRun {
		key := projectKey(project)
		sample, _ := num(e["cores_peak"])
		cores, _ := num(e["cores"])
		c.lastRun[key] = math.Max(c.lastRun[key], at)
		list := append(c.coresSamples[key], math.Min(sample, cores))
		if len(list) > CPULearnKeep {
			list = list[len(list)-CPULearnKeep:]
		}
		c.coresSamples[key] = list
	}
}

func (c *Coordinator) runs(agent, label string) []float64 {
	c.loadSamples()
	if r := c.samples[agentKey(agent, label)]; len(r) > 0 {
		return r
	}
	return c.samples[anyKey(label)]
}

func (c *Coordinator) estimate(agent, label string) (float64, string) {
	runs := append([]float64{}, c.runs(agent, label)...)
	if len(runs) == 0 {
		return DefaultExpect, "default"
	}
	sort.Float64s(runs)
	return runs[int(math.Ceil(.9*float64(len(runs))))-1], "history"
}

func (c *Coordinator) leaseEnd(x *Lease) float64 {
	expect := x.Expect
	if expect == 0 {
		expect = DefaultExpect
	}
	return granted(x, c.now()) + expect
}

func granted(x *Lease, def float64) float64 {
	if x.Granted != nil {
		return *x.Granted
	}
	return def
}

func (c *Coordinator) holderExpect(x *Lease) float64 {
	if x.ExpectSource == "explicit" {
		if x.Expect == 0 {
			return DefaultExpect
		}
		return x.Expect
	}
	runs := append([]float64{}, c.runs(x.Agent, x.Label)...)
	if len(runs) == 0 {
		// Label-independent fallback, counting each successful run once.
		for key, samples := range c.samples {
			if key.Any {
				runs = append(runs, samples...)
			}
		}
	}
	if len(runs) == 0 {
		return DefaultExpect
	}
	sort.Float64s(runs)
	n := len(runs)
	return (runs[(n-1)/2] + runs[n/2]) / 2
}

func (c *Coordinator) holderEnd(x *Lease, now float64) float64 {
	end := granted(x, now) + c.holderExpect(x)
	if end > now {
		return end
	}
	return now + ProjectionGrace
}

// projectedFit uses admission's measured CPU, full memory claims, and
// reserves any remaining memory growth against the measured available
// sample.
func (c *Coordinator) projectedFit(head *Lease, ending []*Lease, req *Lease) bool {
	gone := map[*Lease]bool{}
	for _, x := range ending {
		gone[x] = true
	}
	remaining := []*Lease{}
	for _, x := range c.State.Leases {
		if !gone[x] {
			remaining = append(remaining, x)
		}
	}
	jobs := append(append([]*Lease{}, remaining...), head)
	if req != nil {
		jobs = append(jobs, req)
	}
	cores, mem := c.capacity()
	need := head.Mem
	if req != nil {
		need += req.Mem
	}
	var claims int64
	for _, x := range jobs {
		claims += c.memClaim(x)
	}
	reserved := claims+c.vmMem() <= mem
	if reserved && c.available != nil {
		footprints := c.measuredMemOf(c.State.Leases)
		var freed, growth int64
		for _, x := range ending {
			freed += footprints[x.ID]
		}
		for _, x := range remaining {
			growth += c.memClaim(x) - footprints[x.ID]
		}
		reserved = need <= *c.available+freed-growth-ReserveMem
	}
	if !reserved && !c.memFits(need, ending) {
		return false
	}
	ioUsed := 0.0
	for _, x := range remaining {
		if x.IO {
			ioUsed += c.cpuClaim(x)
		}
	}
	outside := c.unleased() + c.vmCores()
	once := c.outOfBusy() // in reservedCPU, out of netBusy
	net := c.netBusy(nil)
	var used float64
	if req == nil {
		// Measured use finds the head's likely start, but subtracting a full
		// ending claim can undercount holders that remain.
		used = net
		for _, x := range ending {
			if !once[x.ID] {
				used -= c.cpuClaim(x)
			}
		}
	} else {
		claims := 0.0
		for _, x := range remaining {
			if !once[x.ID] {
				claims += c.cpuClaim(x)
			}
		}
		used = outside + math.Min(claims, math.Max(0, net-outside))
	}
	used = math.Max(outside+ioUsed, used) + c.reservedCPU(remaining)
	needCPU := c.cpuNeed(head)
	if req != nil {
		needCPU += c.cpuNeed(req)
	}
	if used+needCPU > cores+c.eps() {
		return false
	}
	headroom, claimsCPU := 0.0, 0.0
	for _, x := range jobs {
		headroom = math.Max(headroom, x.Headroom)
		claimsCPU += c.cpuClaim(x)
	}
	if headroom != 0 && claimsCPU+outside+headroom > cores+c.eps() {
		return false
	}
	return true
}

func (c *Coordinator) projection(head *Lease) (*float64, []*Lease) {
	if c.hooks.projection != nil {
		if start, ending, ok := c.hooks.projection(head); ok {
			return start, ending
		}
	}
	now := c.now()
	type end struct {
		at float64
		x  *Lease
	}
	ends := []end{}
	times := map[float64]bool{}
	for _, x := range c.State.Leases {
		at := c.holderEnd(x, now)
		ends = append(ends, end{at, x})
		times[at] = true
	}
	starts := []float64{}
	for at := range times {
		starts = append(starts, at)
	}
	sort.Float64s(starts)
	for _, start := range append([]float64{now}, starts...) {
		ending := []*Lease{}
		for _, e := range ends {
			if e.at <= start {
				ending = append(ending, e.x)
			}
		}
		if c.projectedFit(head, ending, nil) {
			if head.ProjectedStart == nil || start < *head.ProjectedStart {
				head.ProjectedStart = ptr(start)
				ids := []string{}
				for _, x := range ending {
					ids = append(ids, x.ID)
				}
				head.ProjectedEnding = ids
			}
			break
		}
	}
	out := []*Lease{}
	for _, x := range c.State.Leases {
		if contains(head.ProjectedEnding, x.ID) {
			out = append(out, x)
		}
	}
	return head.ProjectedStart, out
}

func (c *Coordinator) overruns(head *Lease) []*Lease {
	overdue := []*Lease{}
	for _, x := range c.State.Leases {
		if x.BackfillHead == head.ID && c.leaseEnd(x) <= c.now() {
			overdue = append(overdue, x)
		}
	}
	if len(overdue) > 0 && c.projectedFit(head, overdue, nil) {
		return overdue
	}
	return nil
}

func expectOf(x *Lease) float64 {
	if x.Expect == 0 {
		return DefaultExpect
	}
	return x.Expect
}

func (c *Coordinator) easy(req, head *Lease) (bool, string) {
	if len(c.overruns(head)) > 0 {
		return false, "backfill held: overrun delays " + head.ID
	}
	if len(req.Disk) > 0 {
		return false, "backfill held: disk reservations do not overtake capacity waits"
	}
	now := c.now()
	start, ending := c.projection(head)
	if start == nil {
		return false, "backfill held: no projected start for " + head.ID
	}
	// Expired estimates cannot tell us which holder ends first. Protect
	// every single departure that would let the head start, even when the
	// pinned projection grouped several holders.
	for _, holder := range c.State.Leases {
		if granted(holder, now)+c.holderExpect(holder) <= now &&
			c.projectedFit(head, []*Lease{holder}, nil) &&
			!c.projectedFit(head, []*Lease{holder}, req) {
			return false, fmt.Sprintf("backfill held: would delay %s after an overdue holder ends", head.ID)
		}
	}
	if now+expectOf(req) <= *start {
		return true, fmt.Sprintf("backfilled: expected end before %s projected start", head.ID)
	}
	if c.projectedFit(head, ending, req) {
		return true, fmt.Sprintf("backfilled: leaves capacity for %s projected start", head.ID)
	}
	return false, fmt.Sprintf("backfill held: would delay %s projected start", head.ID)
}

// backfill starts the requests behind a blocked head that fit and may pass.
func (c *Coordinator) backfill(head *Lease) bool {
	started := false
	for _, holder := range c.overruns(head) {
		if holder.OverrunTold != head.ID {
			holder.OverrunTold = head.ID
			reason := fmt.Sprintf("backfill overrun: lease %s delays %s (%s); no new backfill until capacity frees",
				holder.ID, head.ID, head.Label)
			holder.OverrunReason = reason
			c.post("agent-coord", holder.Agent, reason)
			c.log("overrun", holder, map[string]any{"reason": reason})
			started = true
		}
	}
	for _, req := range append([]*Lease{}, c.State.Queue[1:]...) {
		req.BackfillReason, req.BackfillHead = "", ""
		kind, reason := c.why(req)
		// A backfilled request starts at its MIN: shrink others only for that.
		req.atMin = true
		if isCPUWait(kind) && c.preempt(req, func() bool { return c.mayPass(req) }) {
			kind, reason = "", "" // elastic leases were shrunk for it (not only for the head)
		}
		req.atMin = false
		if kind == "" && c.mayPass(req) {
			c.State.Queue = remove(c.State.Queue, req)
			c.grant(req, 0)
			started = true
			continue
		}
		if kind == "" {
			reason = req.BackfillReason
			if reason == "" {
				reason = "backfill held: waiting in line"
			}
			kind = reason
		}
		if req.ReasonKind != kind {
			c.noteKind(req, kind, c.now())
			req.Reason, req.ReasonKind = reason, kind
			c.log("waiting", req, map[string]any{"kind": kind, "reason": reason})
			started = true
		}
	}
	return started
}

// mayPass says whether req (which fits now) may start ahead of the requests
// before it in line (the whole line, for a check).
//
//   - Plain --exclusive requests never overtake.
//   - An --exclusive request waits for every lease to end, so a small one
//     only delays it by its own run time: small ones pass it until it has
//     waited ExclusivePassWindow.
//   - When the head waits only for a named lock, any request that doesn't
//     need that lock may start if it leaves room for the head.
//   - Capacity waits keep the tiny pass rule alongside EASY backfill: finish
//     before the pinned head start or leave its capacity free. Larger jobs
//     stop passing BackfillPassWindow after head arrival, except --io ones.
//   - A stuck request (see stuck) doesn't count as being ahead.
func (c *Coordinator) mayPass(req *Lease) bool {
	if c.hooks.mayPass != nil {
		if answer, ok := c.hooks.mayPass(req); ok {
			return answer
		}
	}
	queue := c.State.Queue
	var ahead []*Lease
	if i := indexOf(queue, req); i >= 0 {
		ahead = queue[:i]
	} else if req.Priority != "" { // a check: it would join the line there
		ahead = queue[:c.priorityIndex()]
	} else {
		ahead = queue
	}
	if len(ahead) == 0 {
		return true
	}
	hold := func(reason string) bool {
		req.BackfillReason = "backfill held: " + reason
		return false
	}
	if req.Exclusive {
		return hold("exclusive requests never overtake")
	}
	for _, x := range ahead {
		if !c.stuck(x) && intersects(req.Locks, x.Locks) {
			id := x.ID
			if id == "" {
				id = "queued request"
			}
			return hold("lock order behind " + id)
		}
	}
	now := c.now()
	reqCores := c.cpuClaim(req)
	small := reqCores <= SmallCores && req.Mem <= SmallMem && len(req.Disk) == 0
	for _, x := range ahead {
		if x.Exclusive && !(small && now-x.Asked < ExclusivePassWindow && !intersects(req.Locks, x.Locks)) {
			return hold("exclusive pass window or size limit")
		}
	}
	skippedStuck := false
	rest := []*Lease{}
	for _, x := range ahead {
		if c.stuck(x) {
			skippedStuck = true
		} else {
			rest = append(rest, x)
		}
	}
	ahead = rest
	if len(ahead) == 0 {
		return true
	}
	if req.Priority == "" {
		if allowed, reason := c.sparesPriority(req, ahead); !allowed {
			return hold(strings.TrimPrefix(reason, "backfill held: ") + " (ship priority)")
		}
	}
	head := ahead[0]
	if head.Exclusive {
		return true
	}
	if waitingFor := c.lockWait(head); len(waitingFor) > 0 {
		return c.leavesRoom(req, head, waitingFor) || hold("lock-wait head capacity reservation")
	}
	if len(head.Locks) > 0 {
		return hold("lock-owning head waits for capacity")
	}
	tiny := reqCores <= BackfillCores && req.Mem <= BackfillMem && len(req.Disk) == 0
	if skippedStuck {
		return tiny || hold("ordering behind a stuck head")
	}
	if tiny {
		return true
	}
	// The window bounds how long passing jobs can postpone the head's cores;
	// IO doesn't wait for cores, so only memory (easy) holds it.
	headSince := now
	if head.HeadSince != nil {
		headSince = *head.HeadSince
	}
	if now-headSince >= BackfillPassWindow && !req.IO {
		return hold("capacity pass window expired")
	}
	if len(c.overruns(head)) > 0 {
		return hold("overrun delays " + head.ID)
	}
	allowed, reason := c.easy(req, head)
	req.BackfillReason = reason
	if allowed {
		req.BackfillHead = head.ID
	}
	return allowed
}

func indexOf(list []*Lease, x *Lease) int {
	for i, y := range list {
		if y == x {
			return i
		}
	}
	return -1
}

// priorityIndex is where a new priority request joins the line: behind the
// priority requests already waiting and behind any --exclusive request past
// its pass window, ahead of everything else.
func (c *Coordinator) priorityIndex() int {
	now := c.now()
	at := 0
	for i, x := range c.State.Queue {
		if x.Priority != "" || (x.Exclusive && now-x.Asked >= ExclusivePassWindow) {
			at = i + 1
		}
	}
	return at
}

// sparesPriority says whether a non-priority req may start ahead of the
// priority requests waiting in ahead, by the EASY rule against each prefix
// of them in line (the first, the first two together, ...), so it delays
// neither the first nor the later ones; a prefix too big for the machine at
// once is checked as its last request alone. A tiny job (BackfillCores,
// BackfillMem, expected within PriorityTinyExpect) still passes a request
// with no projected start. When it passes, the first priority request is its
// backfill head (overrun tracking).
func (c *Coordinator) sparesPriority(req *Lease, ahead []*Lease) (bool, string) {
	waiting := []*Lease{}
	for _, x := range ahead {
		if x.Priority != "" && !x.Exclusive {
			waiting = append(waiting, x)
		}
	}
	if len(waiting) == 0 {
		return true, ""
	}
	if len(req.Disk) > 0 {
		return false, "disk reservations do not overtake priority requests"
	}
	tiny := c.cpuClaim(req) <= BackfillCores && req.Mem <= BackfillMem && expectOf(req) <= PriorityTinyExpect
	queue := c.State.Queue
	reason := ""
	for k := 1; k <= len(waiting); k++ {
		prefix := waiting[:k]
		var probe *Lease
		if k == 1 && len(queue) > 0 && prefix[0] == queue[0] {
			probe = prefix[0] // the line's head: its projection is pinned, as admitPass does
		} else {
			ids := []string{}
			group := &Lease{Label: "priority requests", Agent: prefix[0].Agent, Locks: []string{},
				Disk: map[string]int64{}}
			for _, x := range prefix {
				ids = append(ids, x.ID)
				group.Cores += c.cpuClaim(x)
				group.Mem += x.Mem
				group.Headroom = math.Max(group.Headroom, x.Headroom)
				group.Locks = append(group.Locks, x.Locks...)
			}
			group.ID = strings.Join(ids, "+")
			if c.tooBig(group) != "" {
				group = prefix[len(prefix)-1]
			}
			// A copy: projections pin themselves on it, and only the head's is kept.
			copied := *group
			copied.ProjectedStart, copied.ProjectedEnding = nil, nil
			probe = &copied
		}
		allowed, why := c.easy(req, probe)
		switch {
		case allowed:
			reason = why
		case tiny && probe.ProjectedStart == nil:
			reason = "backfilled: tiny job beside a priority request without a projected start"
		default:
			return false, why
		}
	}
	req.BackfillReason = reason
	req.BackfillHead = waiting[0].ID
	return true, reason
}
