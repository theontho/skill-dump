package main

import (
	"fmt"
	"math"
)

// A whole-machine --exclusive lease stops all other work, so it is kept
// short (#44): held past ExclusiveMaxHold while others wait, or on
// request (agent-coord demote), it becomes a --headroom lease. It then
// counts at the cores it was measured using (rounded up) and keeps
// headroom cores unclaimed beside it, and other work starts in the rest.

// capExclusive demotes or warns about --exclusive leases holding up the line.
func (c *Coordinator) capExclusive(now float64) bool {
	changed := false
	for _, x := range c.State.Leases {
		if !x.Exclusive || x.Granted == nil {
			continue
		}
		held := now - *x.Granted
		var waiting *Lease // the longest-waiting request it holds up
		for _, q := range c.State.Queue {
			if !q.Exclusive && (waiting == nil || q.Asked < waiting.Asked) {
				waiting = q
			}
		}
		if waiting == nil {
			continue
		}
		blocked := now - math.Max(waiting.Asked, *x.Granted)
		if held >= ExclusiveMaxHold {
			c.demote(x, ExclusiveDemoteHeadroom, fmt.Sprintf("held --exclusive over %.0f min while others waited",
				ExclusiveMaxHold/60), "agent-coord")
			changed = true
			continue
		}
		if !x.BlockTold && blocked >= ExclusiveBlockTell {
			x.BlockTold = true
			text := fmt.Sprintf("%s's --exclusive lease %s (%s) has kept %d request(s) waiting %.0f min; at %.0f min "+
				"held it becomes a --headroom lease. To hand over sooner: agent-coord demote %s [--headroom N].",
				x.Agent, x.ID, x.Label, len(c.State.Queue), blocked/60, ExclusiveMaxHold/60, x.ID)
			c.post("agent-coord", x.Agent, text)
			c.post("agent-coord", "all", text)
			c.log("exclusive-blocking", x, map[string]any{"waiting": len(c.State.Queue), "blocked": round(blocked, 1)})
			changed = true
		}
	}
	return changed
}

// demote turns --exclusive lease x into a --headroom lease keeping at least
// headroom cores unclaimed.
func (c *Coordinator) demote(x *Lease, headroom float64, why, by string) {
	now := c.now()
	c.closeExclusive(x, []string{"machine"}, now)
	was := x.Cores
	if peak, ok := c.coresPeak[x.ID]; ok && peak > 0 {
		x.Cores = math.Min(x.Cores, math.Max(1, math.Ceil(peak)))
	}
	x.Exclusive = false
	x.Headroom = math.Max(x.Headroom, headroom)
	x.Demoted = why
	c.log("demoted", x, map[string]any{"reason": why, "by": by, "cores_was": was, "headroom": x.Headroom})
	text := fmt.Sprintf("%s's lease %s (%s) is no longer --exclusive (%s): it counts %s cores and keeps %s more "+
		"unclaimed; other work may start beside it.", x.Agent, x.ID, x.Label, why, g(x.Cores), g(x.Headroom))
	c.post("agent-coord", x.Agent, text)
	if by != x.Agent {
		c.post("agent-coord", "all", text)
	}
}

func (c *Coordinator) opDemote(req map[string]any, agent string) reply {
	id := getStr(req, "id", "")
	headroom := ExclusiveDemoteHeadroom
	if truthy(req["headroom"]) {
		headroom = getFloat(req, "headroom", headroom)
	}
	if headroom < 0 {
		return errorReply("headroom must not be negative")
	}
	for _, x := range c.State.Leases {
		if x.ID != id {
			continue
		}
		if !x.Exclusive {
			return errorReply("%s is not a running --exclusive lease", id)
		}
		if agent == "" {
			agent = "someone"
		}
		c.demote(x, headroom, "demoted by "+agent, agent)
		c.admit()
		return reply{"ok": true, "cores": x.Cores, "headroom": x.Headroom}
	}
	return errorReply("%s is not a running --exclusive lease", id)
}
