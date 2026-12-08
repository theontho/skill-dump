package main

import "math"

// A --reserve lease holds capacity for work that comes later (#40). A
// request with --from-reservation ID takes part of that capacity at once,
// in the reservation's place in the line: the reservation shrinks by the
// request's size while it runs and gets it back when it ends.

// reservation is the running --reserve lease id, or nil.
func (c *Coordinator) reservation(id string) *Lease {
	for _, x := range c.State.Leases {
		if x.ID == id && x.Reserve {
			return x
		}
	}
	return nil
}

// fromReservation starts lease in reservation id's capacity.
func (c *Coordinator) fromReservation(lease *Lease, id string, running bool) reply {
	res := c.reservation(id)
	if res == nil {
		return errorReply("no reservation %s: it must be a running --reserve lease", id)
	}
	if lease.Exclusive || len(lease.Locks) > 0 || lease.Headroom != 0 || lease.Reserve || lease.IO ||
		lease.Priority != "" || len(lease.Disk) > 0 {
		return errorReply("--from-reservation starts in %s's place and capacity: put locks, --exclusive, "+
			"--headroom, --disk and priority on the reservation", id)
	}
	if lease.Cores > res.Cores+1e-9 || lease.Mem > res.Mem {
		return errorReply("asks for more than reservation %s has left (%s cores, %s)",
			id, g(res.Cores), human(float64(res.Mem)))
	}
	res.Cores = math.Max(0, res.Cores-lease.Cores)
	res.Mem -= lease.Mem
	lease.FromReservation = id
	lease.Granted = ptr(c.now())
	lease.Running = running
	c.log("requested", lease, map[string]any{"from_reservation": id})
	c.State.Leases = append(c.State.Leases, lease)
	c.log("started", lease, map[string]any{"wait": 0.0, "from_reservation": id})
	return c.withID(lease.ID)
}

// returnToReservation gives an ended lease's capacity back to the
// reservation it started from, if that still runs.
func (c *Coordinator) returnToReservation(x *Lease) {
	if x.FromReservation == "" {
		return
	}
	if res := c.reservation(x.FromReservation); res != nil {
		res.Cores += x.Cores
		res.Mem += x.Mem
	}
}
