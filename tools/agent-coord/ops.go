package main

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
)

type reply = map[string]any

func errorReply(format string, args ...any) reply {
	return reply{"error": fmt.Sprintf(format, args...)}
}

// Handle answers one request.
func (c *Coordinator) Handle(req map[string]any) (out reply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			if bad, ok := r.(badRequest); ok {
				out = reply{"error": bad.Error()}
				return
			}
			panic(r)
		}
	}()
	op := getStr(req, "op", "None")
	agent := "unknown"
	if truthy(req["agent"]) {
		agent = valueText(req["agent"])
		cwd := ""
		if truthy(req["cwd"]) {
			cwd = valueText(req["cwd"])
		}
		c.seen(agent, cwd)
	}
	handlers := map[string]func(map[string]any, string) reply{
		"acquire": c.opAcquire, "watch": c.opWatch, "poll": c.opPoll, "phase": c.opPhase,
		"release": c.opRelease, "demote": c.opDemote, "notice": c.opNotice, "check": c.opCheck, "lock": c.opLock,
		"unlock": c.opUnlock, "send": c.opSend, "inbox": c.opInbox, "ping": c.opPing,
		"agents": c.opAgents, "status": c.opStatus,
	}
	handler, ok := handlers[op]
	if !ok {
		return errorReply("unknown op %s", quoteText(op))
	}
	if op == "poll" || op == "status" || op == "phase" {
		c.prune()
	}
	out = handler(req, agent)
	c.prune()
	c.admit()
	c.save()
	return out
}

func validExpect(v any) bool {
	f, ok := num(v)
	if _, isBool := v.(bool); isBool {
		return false
	}
	return ok && !math.IsInf(f, 0) && !math.IsNaN(f) && f > 0
}

func knownPriority(p string) bool { return contains(Priorities, p) }

func (c *Coordinator) opAcquire(req map[string]any, agent string) reply {
	if truthy(req["io"]) {
		withDefaults := map[string]any{"cores": 1.0, "mem": float64(IODefaultMem)}
		for k, v := range req {
			withDefaults[k] = v
		}
		req = withDefaults
	}
	for _, key := range []string{"cores", "mem", "pid", "label"} {
		if _, ok := req[key]; !ok {
			return errorReply("missing %s", key)
		}
	}
	cores, mem := mustFloat(req, "cores"), mustFloat(req, "mem")
	if cores <= 0 || mem < 0 {
		return errorReply("cores must be positive and mem not negative")
	}
	high, ranged, err := maxCores(req, cores)
	if err != "" {
		return errorReply("%s", err)
	}
	if ranged && (truthy(req["exclusive"]) || truthy(req["exclusive_locks"]) || truthy(req["headroom"]) ||
		truthy(req["io"]) || truthy(req["running"]) || truthy(req["reserve"]) || truthy(req["from_reservation"])) {
		// A reservation's capacity is fixed: a range started in it could not
		// grow without taking from others, nor give back what it took.
		return errorReply("MIN:MAX cores are for ordinary run leases; timing runs (--exclusive, " +
			"--exclusive-lock, --headroom), --io, --reserve, --from-reservation and hold take a fixed --cores")
	}
	scoped := strList(req["exclusive_locks"])
	headroom := 0.0
	if truthy(req["headroom"]) {
		headroom = getFloat(req, "headroom", 0)
	}
	if len(scoped) > 0 && truthy(req["exclusive"]) {
		return errorReply("--exclusive already excludes everything; drop --exclusive-lock")
	}
	if headroom < 0 {
		return errorReply("headroom must not be negative")
	}
	expect, hasExpect := req["expect"]
	hasExpect = hasExpect && expect != nil
	if truthy(req["priority"]) && !knownPriority(valueText(req["priority"])) {
		return errorReply("unknown priority %s (known: %s)", quoteText(valueText(req["priority"])), strings.Join(Priorities, ", "))
	}
	if truthy(req["reserve"]) && truthy(req["io"]) {
		return errorReply("--reserve counts cores in full; drop --io")
	}
	if truthy(req["reserve"]) && !hasExpect {
		return errorReply("--reserve needs --expect (reserved leases never learn a run time)")
	}
	if hasExpect && !validExpect(expect) {
		return errorReply("expect must be a positive finite duration")
	}
	if seconds, _ := num(expect); hasExpect && truthy(req["exclusive"]) && !truthy(req["running"]) && seconds > ExclusiveMaxExpect {
		return errorReply("--exclusive stops all other work, so it is for runs under %.0f min; for a long timing run "+
			"use --exclusive-lock NAME (e.g. gpu) with --headroom N", ExclusiveMaxExpect/60)
	}
	var peak int64
	if truthy(req["peak"]) {
		p, ok := num(req["peak"])
		if !ok || p < 0 || p > mem {
			return errorReply("--peak must be a size no larger than --mem")
		}
		peak = int64(p)
	}
	label := valueText(req["label"])
	var estimate float64
	var source string
	if hasExpect {
		estimate, _ = num(expect)
		source = "explicit"
	} else {
		estimate, source = c.estimate(agent, label)
	}
	disk := map[string]int64{}
	for path, size := range sizeMap(req["disk"]) {
		disk[c.mountOf(path)] = size
	}
	now := c.now()
	lease := &Lease{
		ID: fmt.Sprintf("L%d", c.State.Next), Agent: agent, PID: int(mustFloat(req, "pid")),
		Cores: cores, Mem: int64(mem), Label: label, Exclusive: truthy(req["exclusive"]),
		Asked: now, Cwd: getStr(req, "cwd", ""), Locks: dedupe(append(strList(req["locks"]), scoped...)),
		Expect: estimate, ExpectSource: source, Disk: disk,
	}
	// Only set when used, so the state stays readable by older versions.
	if len(scoped) > 0 {
		lease.ExclusiveLocks = scoped
	}
	lease.IO = truthy(req["io"])
	lease.Reserve = truthy(req["reserve"])
	lease.Peak = peak
	if truthy(req["repo"]) {
		lease.Repo = truncateRunes(valueText(req["repo"]), 100)
	}
	if truthy(req["project"]) {
		lease.Project = truncateRunes(valueText(req["project"]), 100)
	}
	if isInt(req["client"]) {
		v, _ := num(req["client"])
		lease.Client = int(v)
	}
	running := truthy(req["running"])
	if truthy(req["resizable"]) && !running {
		// The client runs the command in a scope of this name; the service
		// resizes only scopes it named, by that exact name.
		lease.Scope = scopeFor(lease)
	}
	if ranged && high > cores {
		// Queued at MIN; granted up to MAX. Resized while running only if it
		// runs in a scope (else fixed at the size it starts with: MIN).
		lease.MinCores, lease.MaxCores = cores, math.Min(high, c.capacityCores())
		lease.Elastic = lease.Scope != "" && lease.MaxCores > cores
		if lease.MaxCores <= cores {
			lease.MinCores, lease.MaxCores = 0, 0
		}
	}
	lease.PrivateTmp = truthy(req["private_tmp"]) && !running
	if truthy(req["priority"]) && !running {
		lease.Priority = valueText(req["priority"])
	}
	lease.Headroom = headroom
	for _, key := range []string{"pidfile", "unit", "run_unit"} {
		if truthy(req[key]) {
			v := valueText(req[key])
			switch key {
			case "pidfile":
				lease.Pidfile = v
			case "unit":
				lease.Unit = v
			default:
				lease.RunUnit = v
			}
		}
	}
	if running && lease.Pidfile == "" && lease.Unit == "" && lease.PID <= 1 {
		return errorReply("hold needs the job's own PID, not %d", lease.PID)
	}
	if (lease.Pidfile != "" || lease.Unit != "") && !running {
		return errorReply("PID files and units require an existing hold")
	}
	if unit := lease.RunUnit; unit != "" {
		for _, existing := range append(append([]*Lease{}, c.State.Queue...), c.State.Leases...) {
			if existing.RunUnit != unit {
				continue
			}
			if c.alive(existing.PID) {
				return errorReply("unit %s already has a live lease", unit)
			}
			missing := c.now()
			if existing.MissingSince != nil {
				missing = *existing.MissingSince
			}
			if c.now()-missing >= RestartGrace {
				c.prune()
				break
			}
			if !sameRun(existing, lease) {
				return errorReply("unit %s has a different pending registration; release it first", unit)
			}
			for _, name := range sortedKeys(existing.PhaseLocks) {
				c.phaseRelease(existing, name)
			}
			existing.PID = lease.PID
			existing.MissingSince = nil
			if c.cpuSample != nil {
				delete(c.cpuSample.Secs, existing.ID)
			}
			if c.peakCPU != nil {
				delete(c.peakCPU.Secs, existing.ID)
			}
			c.log("resumed", existing, nil)
			return c.withID(existing.ID)
		}
	}
	c.State.Next++
	if truthy(req["from_reservation"]) {
		return c.fromReservation(lease, valueText(req["from_reservation"]), running)
	}
	tooBig := c.tooBig(lease)
	if tooBig != "" && !running {
		return errorReply("asks for %s", tooBig)
	}
	if running {
		// A job already running: record it as it is (it isn't asking to
		// start), so it counts against everything that is waiting.
		c.log("requested", lease, map[string]any{"held": true})
		lease.Granted = ptr(c.now())
		lease.Running = true
		if lease.PID <= 0 {
			lease.MissingSince = ptr(*lease.Granted)
		}
		c.State.Leases = append(c.State.Leases, lease)
		c.log("started", lease, map[string]any{"wait": 0.0, "held": true})
	} else {
		queue := c.State.Queue
		at := len(queue)
		if lease.Priority != "" {
			at = c.priorityIndex()
		}
		if at == 0 && len(queue) > 0 {
			// The displaced head is no longer next: its head window and
			// pinned projection no longer hold.
			queue[0].HeadSince, queue[0].ProjectedStart, queue[0].ProjectedEnding = nil, nil, nil
		}
		queue = append(queue, nil)
		copy(queue[at+1:], queue[at:])
		queue[at] = lease
		c.State.Queue = queue
		var reason any
		if r := c.blocked(lease); r != "" {
			reason = r
		}
		c.log("requested", lease, map[string]any{"reason": reason})
	}
	c.admit()
	out := c.withID(lease.ID)
	if warning := c.oversized(lease); warning != "" {
		out["warning"] = warning
	}
	return out
}

// maxCores is the request's MAX cores (MIN:MAX), if it has one.
func maxCores(req map[string]any, low float64) (float64, bool, string) {
	v, ok := req["max_cores"]
	if !ok || v == nil {
		return 0, false, ""
	}
	high, isNum := num(v)
	if _, isBool := v.(bool); isBool || !isNum || math.IsInf(high, 0) || math.IsNaN(high) || high < low {
		return 0, false, "max cores must be a number no smaller than min cores"
	}
	return high, true, ""
}

func (c *Coordinator) capacityCores() float64 {
	cores, _ := c.capacity()
	return cores
}

func (c *Coordinator) withID(id string) reply {
	out := c.ticket(id)
	out["id"] = id
	return out
}

func (c *Coordinator) opWatch(req map[string]any, agent string) reply {
	if !c.watchers {
		return errorReply("watcher registration requires Linux")
	}
	pid, owner := int(mustFloat(req, "pid")), int(mustFloat(req, "owner_pid"))
	if _, ok := req["expect"]; !ok {
		panic(badRequest{"'expect'"})
	}
	expect := req["expect"]
	label := getStr(req, "label", "")
	if _, ok := req["label"]; !ok {
		panic(badRequest{"'label'"})
	}
	if !strings.HasPrefix(label, "watch:") || strings.TrimSpace(label[6:]) == "" {
		return errorReply("watcher label must start with watch: and have a name")
	}
	if !validExpect(expect) {
		return errorReply("watcher needs a positive finite --expect (hard expiry)")
	}
	if pid <= 1 || owner <= 1 {
		return errorReply("watcher and owner must be real processes, not PID %d", min(pid, owner))
	}
	start, ownerStart := c.processStart(pid), c.processStart(owner)
	if start == "" || ownerStart == "" || pid == owner {
		return errorReply("watcher needs distinct, live watcher and owner PIDs")
	}
	for _, w := range c.State.Watchers {
		if w.PID == pid && w.Start == start {
			return errorReply("watcher PID %d is already registered", pid)
		}
	}
	seconds, _ := num(expect)
	w := &Watcher{ID: fmt.Sprintf("W%d", c.State.Next), Agent: agent, Label: label, PID: pid,
		Start: start, OwnerPID: owner, OwnerStart: ownerStart, Expires: c.now() + seconds, Expect: seconds}
	c.State.Next++
	c.State.Watchers = append(c.State.Watchers, w)
	c.logWatcher("watch_registered", w, nil)
	return reply{"id": w.ID}
}

// heldLease is the running lease id, or nil.
func (c *Coordinator) heldLease(id string) *Lease {
	for _, x := range c.State.Leases {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (c *Coordinator) ticket(id string) reply {
	if x := c.heldLease(id); x != nil {
		out := reply{"state": "granted"}
		if x.MaxCores > 0 { // a MIN:MAX lease: its grant (other replies are as before)
			out["cores"], out["min_cores"], out["max_cores"] = x.Cores, x.MinCores, x.MaxCores
			out["elastic"], out["reason"] = x.Elastic, "granted"
			if x.Scope != "" {
				out["scope"] = x.Scope
			}
			if x.ResizeNote != "" {
				out["reason"] = x.ResizeNote
			}
		}
		if x.MissingSince != nil {
			out["restarting"] = true
		}
		if x.Tmp != "" {
			out["tmp"] = x.Tmp
		}
		return out
	}
	for position, x := range c.State.Queue {
		if x.ID == id {
			reason := c.queueReason(x)
			if position > 0 {
				reason = fmt.Sprintf("%d request(s) ahead in line; %s", position, reason)
			}
			return reply{"state": "waiting", "reason": reason}
		}
	}
	return reply{"state": "gone"}
}

func (c *Coordinator) queueReason(x *Lease) string {
	for _, reason := range []string{c.blocked(x), x.BackfillReason, x.Reason} {
		if reason != "" {
			return reason
		}
	}
	return "waiting"
}

// opPoll is a client's poll; a running MIN:MAX client also reports, once,
// that its scope exists (only the lease's own client, by its pid).
func (c *Coordinator) opPoll(req map[string]any, _ string) reply {
	id := getStr(req, "id", "None")
	if truthy(req["scope_ready"]) {
		pid, _ := num(req["pid"])
		if x := c.heldLease(id); x != nil && int(pid) == x.PID && x.PID > 0 {
			x.ScopeReady = true
		}
	}
	return c.ticket(id)
}

func (c *Coordinator) phaseRelease(x *Lease, name string) {
	c.closeExclusive(x, []string{name}, c.now())
	x.ExclusiveLocks = remove(x.ExclusiveLocks, name)
	had := x.PhaseLocks[name]
	delete(x.PhaseLocks, name)
	if !had {
		x.Locks = remove(x.Locks, name)
	}
	delete(x.ExclusiveWarnings, "idle:"+name)
	if len(x.ExclusiveLocks) == 0 {
		delete(x.ExclusiveWarnings, "overrun")
	}
}

func (c *Coordinator) opPhase(req map[string]any, agent string) reply {
	id := ""
	if truthy(req["id"]) {
		id = valueText(req["id"])
	}
	reqPID, hasPID := num(req["pid"])
	var lease *Lease
	for i := len(c.State.Leases) - 1; i >= 0; i-- {
		x := c.State.Leases[i]
		if id != "" {
			if x.ID == id && x.Agent == agent {
				lease = x
				break
			}
		} else if x.PID > 0 && hasPID && contains(c.treePIDs(x.PID), int(reqPID)) {
			lease = x
			break
		}
	}
	if lease == nil || lease.MissingSince != nil {
		return errorReply("no matching running lease (use its ID and owner with --as)")
	}
	name := ""
	if v, ok := req["name"]; ok && v != nil {
		name = strings.TrimSpace(valueText(v))
	}
	if name == "" || exclusiveMode(lease) == "machine" {
		return errorReply("phase requires a named lock on a non-machine-exclusive lease")
	}
	if truthy(req["release"]) {
		if _, ok := lease.PhaseLocks[name]; !ok {
			return errorReply("%s is not a phase lock on %s", name, lease.ID)
		}
		c.phaseRelease(lease, name)
		return reply{"id": lease.ID, "released": name}
	}
	if _, ok := lease.PhaseLocks[name]; ok {
		return reply{"id": lease.ID, "locked": name}
	}
	if contains(lease.ExclusiveLocks, name) {
		return errorReply("%s is already exclusive for the entire lease", name)
	}
	if holder := c.lockHolder(name, lease.ID); holder != "" {
		return errorReply("%s is held by %s", name, holder)
	}
	hadLock := contains(lease.Locks, name)
	if !hadLock {
		for _, x := range c.State.Queue {
			if contains(x.Locks, name) {
				return errorReply("%s is requested by a queued lease", name)
			}
		}
	}
	lease.ExclusiveLocks = append(lease.ExclusiveLocks, name)
	used, _ := c.usage(nil)
	if cores, _ := c.capacity(); used > cores {
		lease.ExclusiveLocks = remove(lease.ExclusiveLocks, name)
		return errorReply("not enough free cores for an exclusive phase on %s", name)
	}
	if !hadLock {
		lease.Locks = append(lease.Locks, name)
	}
	if lease.PhaseLocks == nil {
		lease.PhaseLocks = map[string]bool{}
	}
	lease.PhaseLocks[name] = hadLock
	c.usageRecord(lease, name).Since = c.now()
	c.log("exclusive-started", lease, map[string]any{"resource": name})
	return reply{"id": lease.ID, "locked": name}
}

func (c *Coordinator) opRelease(req map[string]any, _ string) reply {
	id := getStr(req, "id", "None")
	extra := map[string]any{}
	for _, k := range []string{"code", "why", "signal"} {
		if v, ok := req[k]; ok && v != nil {
			extra[k] = v
		}
	}
	found := false
	for _, held := range []bool{true, false} {
		list := &c.State.Queue
		if held {
			list = &c.State.Leases
		}
		kept := []*Lease{}
		for _, x := range *list {
			if x.ID == id {
				c.logEnd(x, held, extra)
				found = true
			} else {
				kept = append(kept, x)
			}
		}
		*list = kept
	}
	if !found {
		return errorReply("no lease %s", id)
	}
	return reply{"released": true}
}

// opNotice is a run client's report on its own lease (macOS caps acting):
// to the lease owner's inbox, from agent-coord.
func (c *Coordinator) opNotice(req map[string]any, _ string) reply {
	id := getStr(req, "id", "None")
	text := strings.TrimSpace(getStr(req, "text", ""))
	lease := c.heldLease(id)
	if lease == nil {
		return errorReply("no lease %s", id)
	}
	if text == "" {
		return errorReply("notice needs text")
	}
	c.post("agent-coord", lease.Agent, text)
	return reply{"sent": c.State.Next - 1}
}

func (c *Coordinator) opCheck(req map[string]any, agent string) reply {
	expect, hasExpect := req["expect"]
	hasExpect = hasExpect && expect != nil
	if hasExpect && !validExpect(expect) {
		return errorReply("expect must be a positive finite duration")
	}
	label := getStr(req, "label", "")
	seconds := 0.0
	if hasExpect {
		seconds, _ = num(expect)
	} else {
		seconds, _ = c.estimate(agent, label)
	}
	scoped := strList(req["exclusive_locks"])
	io := truthy(req["io"])
	defMem := 0.0
	if io {
		defMem = float64(IODefaultMem)
	}
	probe := &Lease{Cores: getFloat(req, "cores", 1), IO: io, Mem: int64(getFloat(req, "mem", defMem)),
		Exclusive: truthy(req["exclusive"]), Locks: dedupe(append(strList(req["locks"]), scoped...)),
		ExclusiveLocks: scoped, Disk: sizeMap(req["disk"]), Expect: seconds, Agent: agent, Label: label}
	if truthy(req["headroom"]) {
		probe.Headroom = getFloat(req, "headroom", 0)
	}
	if truthy(req["peak"]) {
		probe.Peak = min(int64(getFloat(req, "peak", 0)), probe.Mem)
	}
	if truthy(req["priority"]) {
		p := valueText(req["priority"])
		if !knownPriority(p) {
			return errorReply("unknown priority %s (known: %s)", quoteText(p), strings.Join(Priorities, ", "))
		}
		probe.Priority = p
	}
	if truthy(req["project"]) {
		probe.Project = truncateRunes(valueText(req["project"]), 100)
	}
	if truthy(req["repo"]) {
		probe.Repo = truncateRunes(valueText(req["repo"]), 100)
	}
	if isInt(req["client"]) {
		v, _ := num(req["client"])
		probe.Client = int(v)
	}
	high, ranged, bad := maxCores(req, probe.Cores)
	if bad != "" {
		return errorReply("%s", bad)
	}
	if ranged && high > probe.Cores {
		probe.MinCores, probe.MaxCores = probe.Cores, math.Min(high, c.capacityCores())
		probe.Elastic = truthy(req["resizable"]) && probe.MaxCores > probe.Cores
	}
	reason := c.blocked(probe)
	if reason == "" && len(c.State.Queue) > 0 && !c.mayPass(probe) {
		reason = probe.BackfillReason
		if reason == "" {
			reason = fmt.Sprintf("%d request(s) already waiting", len(c.State.Queue))
		}
	}
	out := reply{"ok": reason == "", "reason": nil, "queue": len(c.State.Queue)}
	if reason != "" {
		out["reason"] = reason
	} else {
		out["cores"] = c.grantSize(probe)
	}
	cores, mem := c.capacity()
	usedCores, usedMem := c.usage(nil)
	freeMem := mem - usedMem
	if room, over, ok := c.memRoom(nil); ok {
		freeMem = max(freeMem, min(room, over))
	}
	out["free"] = map[string]any{"cores": math.Max(cores-usedCores, 0), "mem": max(freeMem, 0)}
	if warning := c.oversized(probe); warning != "" {
		out["warning"] = warning
	}
	return out
}

func (c *Coordinator) opLock(req map[string]any, agent string) reply {
	name := strings.TrimSpace(getStr(req, "name", ""))
	if name == "" {
		return errorReply("lock needs a name")
	}
	lock, held := c.State.Locks[name]
	if held && lock.Agent != agent {
		return errorReply("%s is held by %s", name, c.lockHolder(name, ""))
	}
	if holder := c.lockHolder(name, ""); holder != "" && !held {
		return errorReply("%s is held by %s", name, holder)
	}
	now := c.now()
	entry := &Lock{Agent: agent, Reason: getStr(req, "reason", ""), Since: now}
	if truthy(req["pid"]) {
		entry.PID = ptr(int(getFloat(req, "pid", 0)))
	}
	if truthy(req["ttl"]) {
		entry.Expires = ptr(now + getFloat(req, "ttl", 0))
	}
	c.State.Locks[name] = entry
	return reply{"locked": name}
}

func (c *Coordinator) opUnlock(req map[string]any, agent string) reply {
	name := getStr(req, "name", "")
	lock, ok := c.State.Locks[name]
	if !ok {
		return errorReply("%s isn't locked", name)
	}
	if lock.Agent != agent && !truthy(req["force"]) {
		return errorReply("%s is held by %s; --force to take it", name, lock.Agent)
	}
	delete(c.State.Locks, name)
	if lock.Agent != agent {
		c.post(agent, lock.Agent, fmt.Sprintf("I force-unlocked %s (%s).", name, lock.Reason))
	}
	return reply{"unlocked": name}
}

func (c *Coordinator) opSend(req map[string]any, agent string) reply {
	text := strings.TrimSpace(getStr(req, "text", ""))
	to := strings.TrimSpace(getStr(req, "to", ""))
	if text == "" || to == "" {
		return errorReply("send needs --to and a message")
	}
	c.post(agent, to, text)
	return reply{"sent": c.State.Next - 1}
}

func (c *Coordinator) opInbox(req map[string]any, agent string) reply {
	cursor := c.State.Read[agent]
	if truthy(req["all"]) {
		cursor = 0
	}
	mine := []*Message{}
	for _, m := range c.State.Messages {
		if m.ID > cursor && (m.To == agent || m.To == "all") && m.From != agent {
			mine = append(mine, m)
		}
	}
	if len(mine) > 0 {
		c.State.Read[agent] = max(c.State.Read[agent], mine[len(mine)-1].ID)
	}
	return reply{"messages": mine}
}

func (c *Coordinator) opPing(_ map[string]any, _ string) reply {
	return reply{"pid": os.Getpid()}
}

func (c *Coordinator) opAgents(_ map[string]any, _ string) reply {
	names := sortedKeys(c.State.Agents)
	sort.SliceStable(names, func(i, j int) bool {
		return c.State.Agents[names[i]].LastSeen > c.State.Agents[names[j]].LastSeen
	})
	agents := []map[string]any{}
	for _, name := range names {
		entry := toMap(c.State.Agents[name])
		entry["name"] = name
		agents = append(agents, entry)
	}
	return reply{"agents": agents}
}

func (c *Coordinator) opStatus(_ map[string]any, _ string) reply {
	c.pruneWatchers(c.now())
	cores, mem := c.capacity()
	usedCores, usedMem := c.usage(nil)
	now := c.now()
	measured := func(x *Lease, m map[string]any) map[string]any {
		if use, ok := c.memUse[x.ID]; ok {
			m["mem_used"], m["mem_peak"], m["mem_growth"] = use, c.memPeak[x.ID], c.growth(x, now)
		}
		return m
	}
	var measuredMem any
	if room, over, ok := c.memRoom(nil); ok {
		var used, growth int64
		for _, x := range c.State.Leases {
			used += c.memUse[x.ID]
			growth += c.growth(x, now)
		}
		measuredMem = map[string]any{"used": used, "growth": growth,
			"margin": int64(MemMargin * float64(c.memTotal())),
			"free":   max(min(room, over), 0), "overcommit": MemOvercommit}
	}
	projectRows, holdingBack := c.projectRows()
	leases := []map[string]any{}
	for _, x := range c.State.Leases {
		m := toMap(x)
		m["project"] = c.project(x)
		if names := holdingBack[x.ID]; len(names) > 0 {
			m["holding_back"] = names
		}
		if x.IO {
			m["measured_cores"], m["claimed_mem"] = round(c.cpuClaim(x), 2), c.memClaim(x)
		} else if raw, ok := c.rawCores[x.ID]; ok {
			m["measured_cores"] = round(raw, 2)
		}
		if x.MaxCores > 0 && x.Cores < x.MaxCores && (x.ResizeKind == "preempted" || x.ResizeKind == "idle") {
			m["shrunk"] = true
		}
		leases = append(leases, measured(x, m))
	}
	queue := []map[string]any{}
	for _, x := range c.State.Queue {
		m := toMap(x)
		m["project"] = c.project(x)
		m["reason"] = c.queueReason(x)
		queue = append(queue, m)
	}
	mounts := map[string]bool{}
	for _, x := range c.State.Leases {
		for m := range x.Disk {
			mounts[m] = true
		}
	}
	disks := map[string]any{}
	for m := range mounts {
		disks[m] = map[string]any{"free": c.diskFree(m), "reserved": c.reservedDisk(m)}
	}
	var available any
	if c.available != nil {
		available = *c.available
	}
	var load any
	if l := c.loadAverage(); l != nil {
		load = l
	}
	return reply{
		"capacity":       map[string]any{"cores": cores, "mem": mem, "reserve": ReserveMem},
		"free":           map[string]any{"cores": cores - usedCores, "mem": mem - usedMem},
		"measured_mem":   measuredMem,
		"leases":         leases,
		"queue":          queue,
		"vms":            c.vmsUnleased(),
		"load":           load,
		"locks":          c.State.Locks,
		"watchers":       c.State.Watchers,
		"disks":          disks,
		"unleased_cores": round(c.unleased(), 1),
		"busy_cores":     round(c.busy, 1),
		"available":      available,
		"service":        serviceMemory(),
		"projects":       projectRows,
		"config_errors":  orEmpty(c.config.Errors),
		"alerts":         append([]*Alert{}, c.State.Alerts...),
	}
}

// projectRows are the active projects for status (weight, share, cores
// held, requests waiting, and a warning when fixed leases of other projects
// keep one below its share while elastic leases are involved), and which
// projects each such fixed lease holds back.
func (c *Coordinator) projectRows() ([]map[string]any, map[string][]string) {
	projects := c.projects()
	shares := c.shares(projects)
	rows := []map[string]any{}
	holdingBack := map[string][]string{}
	involved := c.elasticInvolved(nil)
	for _, name := range sortedKeys(projects) {
		entry := projects[name]
		waitingCores := 0.0
		cpuWait := false
		for _, x := range entry.waiting {
			waitingCores += x.Cores
			if involved && !cpuWait {
				kind, _ := c.why(x)
				cpuWait = isCPUWait(kind)
			}
		}
		row := map[string]any{"name": name, "weight": c.weight(name), "share": round(shares[name], 2),
			"held": round(entry.held, 2), "waiting": len(entry.waiting), "waiting_cores": waitingCores}
		if cpuWait && involved && entry.held < shares[name]-1e-9 {
			if fixed := c.holdingBack(name, projects, shares); len(fixed) > 0 {
				ids := []string{}
				for _, x := range fixed {
					ids = append(ids, x.ID)
					holdingBack[x.ID] = append(holdingBack[x.ID], name)
				}
				row["warning"] = fmt.Sprintf("below its fair share while fixed leases %s hold more than their "+
					"share (fixed leases are never shrunk)", strings.Join(ids, ", "))
			}
		}
		rows = append(rows, row)
	}
	return rows, holdingBack
}

// serviceMemory is the service's own memory (Go runtime figures, bytes):
// heap in use, memory held from the system, and what it has returned.
func serviceMemory() map[string]any {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return map[string]any{"heap_inuse": m.HeapInuse, "sys": m.Sys, "released": m.HeapReleased,
		"retained": m.Sys - m.HeapReleased}
}
