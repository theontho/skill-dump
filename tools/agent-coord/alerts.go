package main

import (
	"fmt"
	"math"
	"slices"
)

// Alerts (#20): stalls the service can see from what it already measures,
// recorded so they don't wait for someone to notice. Each is raised once per
// occurrence (kind + subject), written to the history as an "alert" event,
// kept in the state while its condition lasts (shown by status), told to
// the affected agent's inbox where there is one, and logged as
// "alert-cleared" when the condition ends. Nothing leaves the machine.
//
//   - idle-with-queue: requests wait, the machine is mostly idle and
//     nothing has started for AlertIdleQueueAfter.
//   - long-wait: a request has waited AlertLongWait.
//   - failing-unattended: an unattended run (run --unit, hold --unit or
//     --pidfile) failed AlertFailRuns times in a row within AlertFailWindow.
//   - stalled-lease: a lease's process tree used under AlertStalledCPU CPU
//     seconds over AlertStalledAfter (not --reserve, --io or exclusive
//     leases, which are idle by design or warned about separately).

// Alert is an active alert.
type Alert struct {
	Kind    string  `json:"kind"`
	Subject string  `json:"subject"`
	Detail  string  `json:"detail"`
	Since   float64 `json:"since"`  // when the condition began
	Raised  float64 `json:"raised"` // when the alert was raised
	Agent   string  `json:"agent,omitempty"`
	Lease   string  `json:"lease,omitempty"`
}

const (
	alertIdleQueue = "idle-with-queue"
	alertLongWait  = "long-wait"
	alertFailing   = "failing-unattended"
	alertStalled   = "stalled-lease"
)

// stallMark is a lease's tree CPU seconds when it last showed activity.
type stallMark struct{ At, Secs float64 }

func (c *Coordinator) findAlert(kind, subject string) int {
	return slices.IndexFunc(c.State.Alerts, func(a *Alert) bool { return a.Kind == kind && a.Subject == subject })
}

// raiseAlert records an alert unless one of its kind and subject is active.
func (c *Coordinator) raiseAlert(a *Alert, tell string) bool {
	if c.findAlert(a.Kind, a.Subject) >= 0 {
		return false
	}
	a.Raised = c.now()
	c.State.Alerts = append(c.State.Alerts, a)
	if n := len(c.State.Alerts); n > MaxAlerts {
		c.State.Alerts = append([]*Alert{}, c.State.Alerts[n-MaxAlerts:]...)
	}
	e := map[string]any{"time": round(a.Raised, 1), "event": "alert", "kind": a.Kind, "subject": a.Subject,
		"detail": a.Detail, "since": round(a.Since, 1)}
	if a.Agent != "" {
		e["agent"] = a.Agent
	}
	if a.Lease != "" {
		e["id"] = a.Lease
	}
	c.record(e)
	if a.Agent != "" && tell != "" {
		c.post("agent-coord", a.Agent, tell)
	}
	return true
}

func (c *Coordinator) clearAlert(kind, subject, why string) bool {
	i := c.findAlert(kind, subject)
	if i < 0 {
		return false
	}
	a := c.State.Alerts[i]
	c.State.Alerts = slices.Delete(c.State.Alerts, i, i+1)
	e := map[string]any{"time": round(c.now(), 1), "event": "alert-cleared", "kind": kind, "subject": subject,
		"detail": why, "since": round(a.Since, 1)}
	if a.Agent != "" {
		e["agent"] = a.Agent
	}
	if a.Lease != "" {
		e["id"] = a.Lease
	}
	c.record(e)
	return true
}

// checkAlerts raises and clears the condition alerts; cpu is each lease's
// tree CPU seconds this tick (where readable).
func (c *Coordinator) checkAlerts(cpu map[string]float64) bool {
	now := c.now()
	changed := false
	active := map[[2]string]bool{}
	raise := func(a *Alert, tell string) {
		active[[2]string{a.Kind, a.Subject}] = true
		if c.raiseAlert(a, tell) {
			changed = true
		}
	}
	// still marks an active alert as still due, without composing it again.
	still := func(kind, subject string) bool {
		if c.findAlert(kind, subject) < 0 {
			return false
		}
		active[[2]string{kind, subject}] = true
		return true
	}
	// since is when an active alert's condition began (a restarted service
	// carries on from its state), else now.
	since := func(kind, subject string) float64 {
		if i := c.findAlert(kind, subject); i >= 0 {
			return c.State.Alerts[i].Since
		}
		return now
	}

	// idle-with-queue
	cores, _ := c.capacity()
	if len(c.State.Queue) > 0 && c.busy < AlertIdleBusy*cores {
		if c.idleQueueSince == nil {
			c.idleQueueSince = ptr(since(alertIdleQueue, "host"))
		}
		from := math.Max(*c.idleQueueSince, c.lastStart)
		if now-from >= AlertIdleQueueAfter && !still(alertIdleQueue, "host") {
			raise(&Alert{Kind: alertIdleQueue, Subject: "host", Since: from, Detail: fmt.Sprintf(
				"%d request(s) waiting, %.1f of %s cores busy, nothing started for %.0f min (head %s: %s)",
				len(c.State.Queue), c.busy, g(cores), (now-from)/60, c.State.Queue[0].ID,
				c.queueReason(c.State.Queue[0]))}, "")
		}
	} else {
		c.idleQueueSince = nil
	}

	// long-wait
	for _, q := range c.State.Queue {
		if waited := now - q.Asked; waited >= AlertLongWait && !still(alertLongWait, q.ID) {
			detail := fmt.Sprintf("%s (%s) has waited %.0f min: %s", q.ID, q.Label, waited/60, c.queueReason(q))
			raise(&Alert{Kind: alertLongWait, Subject: q.ID, Since: q.Asked, Agent: q.Agent, Lease: q.ID,
				Detail: detail}, detail+". See agent-coord status; release it if no longer needed.")
		}
	}

	// stalled-lease
	marks := map[string]stallMark{}
	for _, x := range c.State.Leases {
		secs, ok := cpu[x.ID]
		if !ok || x.Reserve || x.IO || len(c.exclusiveResources(x)) > 0 {
			continue
		}
		mark, seen := c.stall[x.ID]
		if !seen {
			mark = stallMark{since(alertStalled, x.ID), secs}
		} else if secs < mark.Secs {
			mark.Secs = secs // a child left the tree: rebase
		} else if secs-mark.Secs >= AlertStalledCPU {
			mark = stallMark{now, secs}
		}
		marks[x.ID] = mark
		if quiet := now - mark.At; quiet >= AlertStalledAfter && !still(alertStalled, x.ID) {
			detail := fmt.Sprintf("%s (%s) has used %.0f CPU seconds in %.0f min held", x.ID, x.Label,
				secs-mark.Secs, quiet/60)
			raise(&Alert{Kind: alertStalled, Subject: x.ID, Since: mark.At, Agent: x.Agent, Lease: x.ID,
				Detail: detail}, fmt.Sprintf("%s. If it is stuck, stop it or release the lease (agent-coord release %s).",
				detail, x.ID))
		}
	}
	c.stall = marks

	// failing-unattended: raised as runs end (noteEnd); cleared a day after
	// the last failure.
	for key, times := range c.State.Failures {
		if len(times) == 0 || now-times[len(times)-1] >= AlertFailWindow {
			delete(c.State.Failures, key)
			changed = true
		}
	}
	for _, a := range append([]*Alert{}, c.State.Alerts...) {
		if a.Kind == alertFailing {
			if _, failing := c.State.Failures[a.Subject]; !failing {
				changed = c.clearAlert(a.Kind, a.Subject, "no failure in the last day") || changed
			}
			continue
		}
		if !active[[2]string{a.Kind, a.Subject}] {
			changed = c.clearAlert(a.Kind, a.Subject, "condition ended") || changed
		}
	}
	return changed
}

// noteEnd counts an unattended run's failures (non-zero exit or a signal)
// and successes, raising failing-unattended after AlertFailRuns failures in
// a row within AlertFailWindow. Runs ending without a reported exit (a
// registration that went away) count as neither.
func (c *Coordinator) noteEnd(x *Lease, extra map[string]any) {
	subject := ""
	switch {
	case x.RunUnit != "":
		subject = "unit " + x.RunUnit
	case x.Unit != "":
		subject = "unit " + x.Unit
	case x.Pidfile != "":
		subject = "label " + x.Label
	default:
		return
	}
	code, hasCode := num(extra["code"])
	hasCode = hasCode && isInt(extra["code"])
	failed := truthy(extra["signal"]) || (hasCode && code != 0)
	if !failed {
		if hasCode {
			delete(c.State.Failures, subject)
			c.clearAlert(alertFailing, subject, "succeeded")
		}
		return
	}
	now := c.now()
	if c.State.Failures == nil {
		c.State.Failures = map[string][]float64{}
	}
	times := []float64{}
	for _, t := range c.State.Failures[subject] {
		if now-t < AlertFailWindow {
			times = append(times, t)
		}
	}
	times = append(times, now)
	if len(times) > AlertFailRuns {
		times = times[len(times)-AlertFailRuns:]
	}
	c.State.Failures[subject] = times
	if len(times) < AlertFailRuns {
		return
	}
	how := fmt.Sprintf("exit %s", gv(extra["code"]))
	if truthy(extra["signal"]) {
		how = fmt.Sprintf("signal %s", gv(extra["signal"]))
	}
	detail := fmt.Sprintf("%s (%s) failed %d times in a row within %.0f h, last %s as %s", subject, x.Label,
		len(times), AlertFailWindow/3600, how, x.ID)
	c.raiseAlert(&Alert{Kind: alertFailing, Subject: subject, Since: times[0], Agent: x.Agent, Lease: x.ID,
		Detail: detail}, detail+"; check its log before it runs again.")
}
