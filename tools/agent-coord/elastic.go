package main

// Elastic leases (--cores MIN:MAX), fair shares between projects, and the
// resizing of running leases' scopes.
//
// A MIN:MAX request is admitted (and projected) at MIN and starts with as
// many cores up to its target (MAX within its project's fair share) as no one
// holds and no request waiting behind it needs. While it runs in a systemd
// scope the service names, the service may shrink it toward MIN (for a
// request waiting only for CPU, or when it is idle) and grow it back toward
// MAX. Fixed, IO and timing leases are never shrunk. Without any MIN:MAX
// lease or request, nothing here changes a decision.

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// -- projects and fair shares

// project is the project x counts under: the repository its client derived
// (repo), or a --project name only if it is that name or one listed under
// [projects.NAME] in the config. Requests from older clients carry no
// project of their own and count under their repository, else "default".
func (c *Coordinator) project(x *Lease) string {
	name := x.Project
	if name == "" {
		name = "default"
	}
	repo := x.Repo
	if repo == "" && x.Client >= ClientVersion {
		repo = "default" // a current client that did not say: not a free name
	}
	if _, configured := c.config.Projects[name]; repo != "" && name != repo && !configured {
		return repo
	}
	return name
}

func (c *Coordinator) weight(project string) float64 {
	if w, ok := c.config.Projects[project]; ok {
		return w
	}
	return c.config.DefaultWeight
}

type projectUse struct {
	held    float64 // CPU claims: grants, fixed sizes, measured use for IO
	waiting []*Lease
}

// projects are the active projects (a running or waiting lease).
func (c *Coordinator) projects() map[string]*projectUse {
	out := map[string]*projectUse{}
	entry := func(name string) *projectUse {
		if out[name] == nil {
			out[name] = &projectUse{}
		}
		return out[name]
	}
	for _, x := range c.State.Leases {
		entry(c.project(x)).held += c.cpuClaim(x)
	}
	for _, x := range c.State.Queue {
		e := entry(c.project(x))
		e.waiting = append(e.waiting, x)
	}
	return out
}

// shares are each active project's fair share of the cores: weight / sum of
// the active projects' weights. Idle projects claim nothing.
func (c *Coordinator) shares(projects map[string]*projectUse) map[string]float64 {
	cores, _ := c.capacity()
	total := 0.0
	for p := range projects {
		total += c.weight(p)
	}
	if total == 0 {
		total = 1
	}
	out := map[string]float64{}
	for p := range projects {
		out[p] = cores * c.weight(p) / total
	}
	return out
}

// entitled is what req's project may reach by shrinking other projects'
// elastic leases: its fair share (req's project counts as active).
func (c *Coordinator) entitled(req *Lease, projects map[string]*projectUse) float64 {
	mine := c.project(req)
	if projects[mine] == nil {
		projects[mine] = &projectUse{waiting: []*Lease{req}}
	}
	return c.shares(projects)[mine]
}

// timing says whether x is a timing run: never shrunk, refused MIN:MAX.
func timing(x *Lease) bool { return len(x.ExclusiveLocks) > 0 || x.Headroom != 0 || x.Exclusive }

func isCPUWait(kind string) bool { return contains(CPUWaitKinds, kind) }

// elasticInvolved says whether any MIN:MAX lease or request is around:
// fairness between projects (hints, unfair notes, preemption) is about
// elastic leases; without any, every decision and reply is as before.
func (c *Coordinator) elasticInvolved(req *Lease) bool {
	if req != nil && req.MaxCores > 0 {
		return true
	}
	for _, list := range [][]*Lease{c.State.Leases, c.State.Queue} {
		for _, x := range list {
			if x.MaxCores > 0 {
				return true
			}
		}
	}
	return false
}

// eps is the tolerance of CPU checks: smoothed measurements of elastic
// leases leave hundredths of a core of noise; none without one.
func (c *Coordinator) eps() float64 {
	for _, x := range c.State.Leases {
		if x.Elastic {
			return CPUEps
		}
	}
	return 0
}

// fixedHint, for a CPU wait of a project below its fair share, says what
// holds the cores (other projects' leases: fixed ones never shrunk, elastic
// ones with what they could still give), or that a fixed request is bigger
// than what elastic leases are shrunk to give it.
func (c *Coordinator) fixedHint(req *Lease) string {
	if !c.elasticInvolved(req) {
		return ""
	}
	projects := c.projects()
	mine := c.project(req)
	shares := c.shares(projects)
	held := 0.0
	if p := projects[mine]; p != nil {
		held = p.held
	}
	if held >= shares[mine]-1e-9 {
		return ""
	}
	entitled := c.entitled(req, projects)
	if req.MaxCores == 0 && !timing(req) && held+req.Cores > entitled+1e-9 {
		for _, x := range c.State.Leases {
			if x.Elastic && c.project(x) != mine {
				cores, _ := c.capacity()
				return fmt.Sprintf("; other projects' elastic leases are shrunk only to give project %s its "+
					"fair share (%s of %s cores); a fixed %s waits for the rest, --cores MIN:MAX would start now",
					mine, g(entitled), g(cores), g(req.Cores))
			}
		}
	}
	holders := []*Lease{}
	for _, x := range c.State.Leases {
		if c.project(x) != mine && !x.IO {
			holders = append(holders, x)
		}
	}
	sort.SliceStable(holders, func(i, j int) bool { return holders[i].Cores > holders[j].Cores })
	if len(holders) == 0 {
		return ""
	}
	if len(holders) > 4 {
		holders = holders[:4]
	}
	names := []string{}
	for _, x := range holders {
		var what string
		switch {
		case x.Elastic && x.Cores-x.MinCores > 1e-9:
			what = fmt.Sprintf("elastic, %s cores, %s above its MIN", g(x.Cores), g(x.Cores-x.MinCores))
		case x.Elastic:
			what = "elastic, at its MIN " + g(x.MinCores)
		case timing(x):
			what = fmt.Sprintf("timing run %s, never shrunk", g(x.Cores))
		default:
			what = fmt.Sprintf("fixed %s, never shrunk", g(x.Cores))
		}
		names = append(names, fmt.Sprintf("%s (project %s, %s)", x.ID, c.project(x), what))
	}
	return fmt.Sprintf("; project %s is below its fair share; the cores are held by %s", mine, strings.Join(names, ", "))
}

// holdingBack are fixed (non-elastic, non-IO) leases of other projects over
// their fair share: what keeps project mine from its share.
func (c *Coordinator) holdingBack(mine string, projects map[string]*projectUse, shares map[string]float64) []*Lease {
	out := []*Lease{}
	for _, x := range c.State.Leases {
		p := c.project(x)
		if !x.Elastic && !x.IO && p != mine && projects[p].held > shares[p]+1e-9 {
			out = append(out, x)
		}
	}
	return out
}

// warnedUnfair, once per waiting request, records which fixed leases keep
// its project below its fair share, and tells the holders of ordinary fixed
// leases (not timing runs, which must be fixed) to ask for MIN:MAX.
func (c *Coordinator) warnedUnfair(req *Lease, projects map[string]*projectUse, shares map[string]float64) bool {
	mine := c.project(req)
	p := projects[mine]
	if !c.elasticInvolved(req) || req.UnfairTold || p == nil || p.held >= shares[mine]-1e-9 {
		return false
	}
	fixed := c.holdingBack(mine, projects, shares)
	if len(fixed) == 0 {
		return false
	}
	req.UnfairTold = true
	ids := []string{}
	for _, x := range fixed {
		ids = append(ids, x.ID)
	}
	reason := fmt.Sprintf("project %s is below its fair share (%s of %.1f cores) while fixed leases %s hold more than theirs",
		mine, g(p.held), shares[mine], strings.Join(ids, ", "))
	c.log("unfair", req, map[string]any{"reason": reason, "holders": ids})
	agents := map[string]bool{}
	for _, x := range fixed {
		if !timing(x) {
			agents[x.Agent] = true
		}
	}
	for _, agent := range sortedKeys(agents) {
		c.post("agent-coord", agent, reason+". Fixed leases cannot be shrunk for other projects: unless it is "+
			"a timing run, ask for --cores MIN:MAX next time so the scheduler can share them.")
	}
	return true
}

// -- sizing

func (c *Coordinator) settled(x *Lease, now float64) bool {
	since := now
	if x.ResizedAt != nil {
		since = *x.ResizedAt
	} else if x.Granted != nil {
		since = *x.Granted
	}
	return now-since >= c.config.ResizeInterval
}

// resizable says whether elastic lease x may be resized now: its client
// reported its scope exists (or ScopeReadyAfter passed), no resize of it is
// under way, and no failed one is waiting for its retry.
func (c *Coordinator) resizable(x *Lease) bool {
	now := c.now()
	_, pending := c.resizes[x.ID]
	return x.Elastic && !pending && (x.ScopeReady || now-granted(x, now) >= ScopeReadyAfter) &&
		now >= x.ResizeRetryAt
}

// grantedRoom is cores not granted to anyone: capacity less every lease's
// claim (grants, fixed sizes, measured IO), load outside leases, and the
// largest headroom a lease keeps. Elastic sizes above MIN come only out of
// it, so they never make grants add up to more than the machine.
func (c *Coordinator) grantedRoom() float64 {
	cores, _ := c.capacity()
	granted, need := 0.0, 0.0
	for _, x := range c.State.Leases {
		granted += c.cpuClaim(x)
		need = math.Max(need, x.Headroom)
	}
	return cores - granted - c.unleased() - c.vmCores() - need
}

// target is the size a request aims for: a fixed size; a MIN:MAX request
// as much as its project's entitlement leaves (at least MIN, at most MAX);
// MIN when it starts by backfill or cannot be resized.
func (c *Coordinator) target(req *Lease) float64 {
	low, high := req.Cores, req.MaxCores
	if high <= low || !req.Elastic || req.atMin {
		return low
	}
	projects := c.projects()
	room := c.entitled(req, projects) - projects[c.project(req)].held
	return math.Max(low, math.Min(high, math.Floor(room+StepSlack)))
}

// grantSize is the cores a MIN:MAX request starts with: as many up to its
// target as are neither granted nor needed by requests waiting for CPU
// behind it; at least MIN. Without a scope it could never be shrunk: MIN.
func (c *Coordinator) grantSize(req *Lease) float64 {
	low, high := req.Cores, req.MaxCores
	if high <= low || !req.Elastic {
		return low
	}
	waiting := 0.0
	for _, x := range c.State.Queue {
		if x == req {
			continue
		}
		if kind, _ := c.why(x); kind == "" || isCPUWait(kind) {
			waiting += c.cpuClaim(x)
		}
	}
	limit := math.Min(c.target(req), c.grantedRoom()-waiting)
	for size := math.Floor(limit + StepSlack); size > math.Floor(low); size-- {
		if size > low && c.fitsAtSize(req, size) {
			return size
		}
	}
	return low
}

// fitsAtSize says whether req could start now at size cores (ignoring the line).
func (c *Coordinator) fitsAtSize(req *Lease, size float64) bool {
	probe := *req
	probe.Cores = size
	kind, _ := c.why(&probe)
	return kind == ""
}

// -- preemption

type shrink struct {
	x     *Lease
	cores float64
}

// preempt shrinks running elastic leases so req (allowed to start at its
// place in line, short only of CPU) can start, at its target size if
// possible and at least at its MIN or fixed size. Returns whether it fits
// now (a shrink run by the worker counts only once done).
//
//   - Other projects' elastic leases give only while req's project stays
//     within its fair share; a timing run may take them down to their MIN
//     whatever its share, as far as it needs to start with its headroom. The
//     project furthest over its share gives first, then the lease with the
//     largest surplus over its MIN, a core at a time.
//   - Leases of req's own project give (toward MIN) only as far as req needs
//     to reach its MIN or fixed size.
//   - Never below MIN; fixed, IO and timing leases never shrink. Nothing
//     changes unless req then fits. A donor whose scope cannot be resized
//     becomes fixed and the plan is made again without it.
func (c *Coordinator) preempt(req *Lease, allowed func() bool) bool {
	if !c.elasticInvolved(req) {
		return false // nothing to shrink, nobody to tell
	}
	fits := func() bool {
		kind, _ := c.why(req)
		return kind == "" && (allowed == nil || allowed())
	}
	if len(c.resizes) > 0 {
		// Shrinks already under way: if they will make room, wait for them.
		var enough bool
		c.withPendingApplied(func() { enough = fits() })
		if enough {
			return false
		}
	}
	for range 4 {
		var steps []shrink
		var ok bool
		c.withPendingApplied(func() { steps, ok = c.plan(req, allowed) })
		if !ok {
			return false
		}
		failed := false
		for _, s := range steps {
			note := fmt.Sprintf("preempted by %s (%s: %s, project %s)", req.ID, req.Agent, req.Label, c.project(req))
			if c.resizeLease(s.x, s.cores, "preempted", note) == resizeFailed {
				failed = true
				continue
			}
			if s.x.ShrinkTold != req.ID {
				s.x.ShrinkTold = req.ID
				c.post("agent-coord", s.x.Agent, fmt.Sprintf(
					"FYI: lease %s (%s) was shrunk to %s cores so %s (%s: %s) can start; it grows back toward "+
						"its MAX when cores free up. Nothing to do: the command reads the current count from "+
						"$COMPUTE_LEASE_FILE.", s.x.ID, s.x.Label, g(s.cores), req.ID, req.Agent, req.Label))
			}
		}
		if !failed {
			break
		}
	}
	kind, _ := c.why(req)
	return kind == ""
}

// withPendingApplied runs fn (planning) with leases whose shrink is under
// way counted at its size.
func (c *Coordinator) withPendingApplied(fn func()) {
	saved := map[*Lease]float64{}
	for _, x := range c.State.Leases {
		if p := c.resizes[x.ID]; p != nil && p.kind != "undo" && p.cores < x.Cores {
			saved[x] = x.Cores
			x.Cores = p.cores
		}
	}
	defer func() {
		for x, cores := range saved {
			x.Cores = cores
		}
	}()
	fn()
}

// plan is the shrinks preempt applies, or ok=false if they would not let req
// start even at its MIN or fixed size, or if allowed() (its place in line,
// judged with the shrinks in place) says no.
func (c *Coordinator) plan(req *Lease, allowed func() bool) ([]shrink, bool) {
	mine := c.project(req)
	projects := c.projects()
	shares := c.shares(projects)
	entitled := c.entitled(req, projects)
	held := map[string]float64{}
	for p, e := range projects {
		held[p] = e.held
	}
	low := req.Cores
	target := c.target(req)
	donors := []*Lease{}
	for _, x := range c.State.Leases {
		if c.resizable(x) {
			donors = append(donors, x)
		}
	}
	before := map[*Lease]float64{}
	for _, x := range donors {
		before[x] = x.Cores
	}
	defer func() {
		for x, cores := range before {
			x.Cores = cores
		}
	}()
	fits := func(size float64) bool {
		return c.fitsAtSize(req, size) && (allowed == nil || allowed())
	}
	surplus := func(x *Lease) float64 { return x.Cores - x.MinCores }
	over := func(x *Lease) float64 { p := c.project(x); return held[p] - shares[p] }
	for !fits(target) {
		var others, own []*Lease
		for _, x := range donors {
			if surplus(x) <= 1e-9 {
				continue
			}
			if c.project(x) != mine {
				others = append(others, x)
			} else {
				own = append(own, x)
			}
		}
		var x *Lease
		switch {
		case len(others) > 0 && (timing(req) || held[mine]+target <= entitled+1e-9):
			// A timing run may take other projects' elastic cores down to
			// their MIN, whatever its share; others only up to theirs.
			for _, y := range others {
				if x == nil || over(y) > over(x) || (over(y) == over(x) && surplus(y) > surplus(x)) {
					x = y
				}
			}
		case len(own) > 0 && !fits(low):
			for _, y := range own {
				if x == nil || surplus(y) > surplus(x) {
					x = y
				}
			}
		case target > low:
			target = math.Max(low, target-1)
			continue
		}
		if x == nil {
			break
		}
		step := math.Min(1, surplus(x))
		x.Cores -= step
		held[c.project(x)] -= step
	}
	if !fits(low) {
		c.warnedUnfair(req, projects, shares)
		return nil, false
	}
	steps := []shrink{}
	for _, x := range donors {
		if x.Cores != before[x] {
			steps = append(steps, shrink{x, x.Cores})
		}
	}
	return steps, true
}

// topUp: before a MIN:MAX request starts, if it would start below its
// target (its fair share, up to MAX), shrink other projects' elastic leases
// for it as a waiting request would. So asking MIN:MAX never gets a project
// less than asking a fixed size.
func (c *Coordinator) topUp(req *Lease) bool {
	if req.MaxCores == 0 || !req.Elastic || c.grantSize(req) >= c.target(req) {
		return false
	}
	before := map[*Lease]float64{}
	for _, x := range c.State.Leases {
		before[x] = x.Cores
	}
	c.preempt(req, nil)
	for _, x := range c.State.Leases {
		if x.Cores != before[x] {
			return true
		}
	}
	return false
}

// cpuWaiters says whether a request waits for CPU (cores or headroom), or
// fits but waits its turn behind one.
func (c *Coordinator) cpuWaiters() bool {
	for _, x := range c.State.Queue {
		if kind, _ := c.why(x); kind == "" || isCPUWait(kind) {
			return true
		}
	}
	return false
}

// -- evening out, idle shrink and growth (every tick)

type idleMark struct{ since, peak float64 }

// evenOut moves cores toward fair shares between running elastic leases: a
// busy lease of a project under its share takes, a core at a time, from
// elastic leases of projects over theirs (furthest over first), never below
// their share or MIN. The donors' scopes are capped first; the taker grows
// only by what they gave, so grants never add up to more. Leases resized
// within resize_interval are left alone.
func (c *Coordinator) evenOut(elastic []*Lease, warming map[*Lease]bool, now float64) bool {
	projects := c.projects()
	if len(projects) < 2 {
		return false
	}
	shares := c.shares(projects)
	held := map[string]float64{}
	for p, e := range projects {
		held[p] = e.held
	}
	order := append([]*Lease{}, elastic...)
	sort.SliceStable(order, func(i, j int) bool {
		pi, pj := c.project(order[i]), c.project(order[j])
		return held[pi]/c.weight(pi) < held[pj]/c.weight(pj)
	})
	changed := false
	for _, x := range order {
		mine := c.project(x)
		own, measured := c.rawCores[x.ID]
		if !c.resizable(x) || warming[x] || !measured || own < c.config.GrowDemand*x.Cores ||
			x.Cores >= x.MaxCores || !c.settled(x, now) {
			continue
		}
		want := math.Floor(math.Min(x.MaxCores-x.Cores, shares[mine]-held[mine]) + 1e-9)
		taken := map[*Lease]float64{}
		total := 0.0
		for total < want {
			var y *Lease
			spare := func(d *Lease) float64 { return d.Cores - taken[d] - d.MinCores }
			over := func(d *Lease) float64 { p := c.project(d); return held[p] - shares[p] }
			for _, d := range elastic {
				if c.project(d) == mine || !c.resizable(d) || spare(d) < 1-1e-9 || over(d) < 1-1e-9 || !c.settled(d, now) {
					continue
				}
				if y == nil || over(d) > over(y) || (over(d) == over(y) && spare(d) > spare(y)) {
					y = d
				}
			}
			if y == nil {
				break
			}
			taken[y]++
			total++
			held[c.project(y)]--
		}
		gain := 0.0
		for _, y := range elastic {
			n, ok := taken[y]
			if !ok {
				continue
			}
			switch c.resizeLease(y, y.Cores-n, "preempted", fmt.Sprintf("rebalanced: fair share for project %s (lease %s)", mine, x.ID)) {
			case resizeDone:
				gain += n
			case resizeFailed:
				held[c.project(y)] += n
			}
			changed = true
		}
		// A shrink still under way (worker) frees its cores later; the taker
		// then gets them through growth, up to its share.
		if gain > 0 {
			if c.resizeLease(x, x.Cores+gain, "grew", "grew: fair share for project "+mine) == resizeDone {
				held[mine] += gain
			}
			changed = true
		}
	}
	return changed
}

// rebalance offers idle elastic leases down, evens out fair shares, and
// grows busy ones toward MAX when nothing waits for cores.
func (c *Coordinator) rebalance() bool {
	cfg := c.config
	now := c.now()
	elastic := []*Lease{}
	live := map[string]bool{}
	for _, x := range c.State.Leases {
		if x.Elastic {
			elastic = append(elastic, x)
			live[x.ID] = true
		}
	}
	for id := range c.idle {
		if !live[id] {
			delete(c.idle, id)
		}
	}
	if len(elastic) == 0 {
		return false
	}
	changed := false
	warming := map[*Lease]bool{}
	for _, x := range c.warming() {
		warming[x] = true
	}
	for _, x := range elastic {
		own, measured := c.rawCores[x.ID]
		if warming[x] || !measured || own >= cfg.IdleFraction*x.Cores || !c.resizable(x) {
			delete(c.idle, x.ID)
			continue
		}
		mark, ok := c.idle[x.ID]
		if !ok {
			mark = idleMark{now, own}
		}
		mark.peak = math.Max(mark.peak, own)
		c.idle[x.ID] = mark
		target := math.Max(x.MinCores, math.Ceil(mark.peak/cfg.IdleTargetUse))
		if now-mark.since >= cfg.IdleAfter && c.settled(x, now) && target < x.Cores {
			c.resizeLease(x, target, "idle", fmt.Sprintf("idle shrink: used at most %.1f of %s cores for %.0f min",
				mark.peak, g(x.Cores), (now-mark.since)/60))
			changed = true
		}
	}
	if c.evenOut(elastic, warming, now) {
		changed = true
	}
	if c.cpuWaiters() {
		return changed
	}
	cores, _ := c.capacity()
	used, _ := c.usage(nil)
	// Both what is measured free and what is not granted to anyone, so
	// grants never add up to more than the machine.
	spare := math.Min(cores-used, c.grantedRoom())
	need := 0.0
	for _, x := range c.State.Leases {
		need = math.Max(need, x.Headroom)
	}
	if need > 0 {
		spare = math.Min(spare, cores-c.claimed()-need)
	}
	projects := c.projects()
	shares := c.shares(projects)
	order := append([]*Lease{}, elastic...)
	sort.SliceStable(order, func(i, j int) bool {
		return order[i].Cores-order[i].MinCores < order[j].Cores-order[j].MinCores
	})
	for _, x := range order {
		own, measured := c.rawCores[x.ID]
		if !c.resizable(x) || warming[x] || !measured || own < cfg.GrowDemand*x.Cores ||
			x.Cores >= x.MaxCores || !c.settled(x, now) {
			continue
		}
		mine := c.project(x)
		// Up to its project's share, every free core; beyond it, keep
		// grow_margin free (so a newcomer starts without preempting).
		below := 0.0
		if len(projects) > 1 {
			below = math.Max(0, shares[mine]-projects[mine].held)
		}
		room := math.Max(math.Min(spare, below), spare-cfg.GrowMargin)
		step := math.Floor(math.Min(x.MaxCores-x.Cores, room) + StepSlack)
		if step >= 1 && c.resizeLease(x, x.Cores+step, "grew", fmt.Sprintf(
			"grew: using %.1f of %s cores and cores are free", own, g(x.Cores))) != resizeFailed {
			spare -= step
			projects[mine].held += step
			changed = true
		}
	}
	return changed
}

// -- resizing scopes

type resizeResult int

const (
	resizeFailed  resizeResult = iota // x keeps its size
	resizeDone                        // the new size counts
	resizePending                     // on the worker: a shrink counts once done
)

// resizeEntry is a resize under way on the worker: the size it counts at
// when done (for a growth, already counted: the size to go back to if it
// fails, kind "undo").
type resizeEntry struct {
	cores      float64
	kind, note string
}

type resizeJob struct {
	id, scope string
	cores     float64
	entry     *resizeEntry // only this entry is ever cleared by the job
}

// scopeFor is the systemd scope a run client puts lease x's command in: the
// service resizes only that name.
func scopeFor(x *Lease) string { return fmt.Sprintf("%s%s-%d.scope", ScopePrefix, x.ID, x.PID) }

// resizeLease sets elastic lease x to cores, capping its scope before a
// smaller size counts. With resizeAsync (the service) the call runs on the
// worker, never under the lock: a shrink then counts once it is done; a
// growth counts at once and is undone if it fails.
func (c *Coordinator) resizeLease(x *Lease, cores float64, kind, note string) resizeResult {
	if x.Scope == "" || x.Scope != scopeFor(x) {
		c.fix(x, "its scope name is not one the service made")
		return resizeFailed
	}
	if !c.resizeAsync {
		if c.resized(x, cores, kind, note, c.callResize(x.Scope, cores)) {
			return resizeDone
		}
		return resizeFailed
	}
	entry := &resizeEntry{cores, kind, note}
	if cores > x.Cores { // count a growth at once (conservative)
		entry = &resizeEntry{x.Cores, "undo", ""}
		c.applySize(x, cores, kind, note)
	}
	c.resizes[x.ID] = entry
	c.resizeJobs = append(c.resizeJobs, resizeJob{x.ID, x.Scope, cores, entry})
	select {
	case c.resizeWake <- struct{}{}:
	default:
	}
	return resizePending
}

// callResize runs the resize hook; a panic is a failure like any other.
func (c *Coordinator) callResize(scope string, cores float64) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			c.stderr("agent-coord: resize %s: %v", scope, r)
			ok = false
		}
	}()
	return c.resize(scope, cores)
}

func (c *Coordinator) applySize(x *Lease, cores float64, kind, note string) {
	old := x.Cores
	x.Cores = cores
	x.ResizedAt = ptr(c.now())
	x.ResizeKind, x.ResizeNote = kind, note
	delete(c.idle, x.ID)
	c.log("resized", x, map[string]any{"kind": kind, "reason": note, "from": old})
}

// resized applies a resize call's result: the new size counts, or the
// failure is retried after ResizeBackoff (doubling) and the lease fixed only
// after ResizeAttempts failures in a row.
func (c *Coordinator) resized(x *Lease, cores float64, kind, note string, ok bool) bool {
	if ok {
		x.ResizeFailures, x.ResizeRetryAt = 0, 0
		if kind != "undo" {
			c.applySize(x, cores, kind, note)
		}
		return true
	}
	x.ResizeFailures++
	if x.ResizeFailures >= ResizeAttempts {
		c.fix(x, fmt.Sprintf("its scope could not be resized (%d attempts)", x.ResizeFailures))
		return false
	}
	wait := ResizeBackoff * math.Pow(2, float64(x.ResizeFailures-1))
	x.ResizeRetryAt = c.now() + wait
	c.log("resized", x, map[string]any{"kind": "retry", "from": x.Cores,
		"reason": fmt.Sprintf("resize to %s cores failed; retried after %s s", g(cores), g(wait))})
	return false
}

// fix makes x a fixed lease at its current size, and tells its holder.
func (c *Coordinator) fix(x *Lease, why string) {
	x.Elastic = false
	x.ResizeKind = "fixed"
	x.ResizeNote = fmt.Sprintf("%s; fixed at %s cores", why, g(x.Cores))
	delete(c.idle, x.ID)
	c.log("resized", x, map[string]any{"kind": "fixed", "reason": x.ResizeNote, "from": x.Cores})
	c.post("agent-coord", x.Agent, fmt.Sprintf("lease %s (%s) can no longer be resized (%s); it keeps %s cores until it ends.",
		x.ID, x.Label, why, g(x.Cores)))
}

// nextResizeJob takes the oldest queued resize, if any.
func (c *Coordinator) nextResizeJob() (resizeJob, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.resizeJobs) == 0 {
		return resizeJob{}, false
	}
	job := c.resizeJobs[0]
	c.resizeJobs = c.resizeJobs[1:]
	return job, true
}

// runResizeJob runs one queued resize. A failure (a panic anywhere in it)
// is logged, and only this job's own pending entry is dropped, so the lease
// may be resized (or fixed) again; the worker goes on with the next.
func (c *Coordinator) runResizeJob(job resizeJob) {
	defer func() {
		if r := recover(); r != nil {
			c.stderr("agent-coord: resize job %s failed: %v", job.id, r)
			c.mu.Lock()
			if c.resizes[job.id] == job.entry {
				delete(c.resizes, job.id)
			}
			c.mu.Unlock()
		}
	}()
	c.resizeJob(job)
}

// resizeJob is one queued resize: the systemctl call without the lock, then
// its result applied (and the line re-admitted) with it. Only the pending
// entry this job was queued with is taken; a newer one stays.
func (c *Coordinator) resizeJob(job resizeJob) {
	ok := c.callResize(job.scope, job.cores)
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.save()
	var pending *resizeEntry
	if c.resizes[job.id] == job.entry {
		pending = job.entry
		delete(c.resizes, job.id)
	}
	if pending != nil {
		for _, x := range c.State.Leases {
			if x.ID != job.id || x.Scope != job.scope {
				continue
			}
			if pending.kind == "undo" && !ok { // a growth, counted already: take it back
				c.applySize(x, pending.cores, "retry", "growth could not be applied")
			}
			c.resized(x, pending.cores, pending.kind, pending.note, ok)
		}
	}
	c.prune()
	c.admit()
}

// runResizer is the service's resize worker: queued resize calls run one at
// a time, outside the lock, until done is closed.
func (c *Coordinator) runResizer(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-c.resizeWake:
		}
		for {
			job, ok := c.nextResizeJob()
			if !ok {
				break
			}
			c.runResizeJob(job)
		}
	}
}
