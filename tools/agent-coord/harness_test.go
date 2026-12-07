package main

// Shared helpers for the coordinator tests: the Go counterparts of
// test_agent_coord.py's CoordinatorTest setUp/ask/poll/release/age/configure.

import (
	"os"
	"path/filepath"
	"testing"
)

// clock is a settable wall and monotonic clock; nil fields read real time.
type clock struct {
	wall, mono *float64
}

func (k *clock) now() float64 {
	if k.wall != nil {
		return *k.wall
	}
	return wallClock()
}

func (k *clock) monotonic() float64 {
	if k.mono != nil {
		return *k.mono
	}
	return monoClock()
}

// freeze pins the wall clock at t (time.time patched to t).
func (k *clock) freeze(t float64) { k.wall = &t }

// advance moves a frozen wall clock.
func (k *clock) advance(s float64) { *k.wall += s }

func (k *clock) freezeMono(t float64) { k.mono = &t }

func (k *clock) advanceMono(s float64) { *k.mono += s }

type fixture struct {
	t         *testing.T
	dir       string
	state     string
	vms       []VM
	busy      float64
	available int64
	psi       *float64
	clock     *clock
	c         *Coordinator
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, dir: dir, state: filepath.Join(dir, "state.json"), available: 64 * GiB,
		clock: &clock{}}
	f.c = f.make(Options{})
	return f
}

// make builds a coordinator on the fixture's state with fake measurements:
// 8 cores, 16G of lease capacity, no real CPU readings (the test process's
// own CPU time would leak into admission).
func (f *fixture) make(o Options) *Coordinator {
	if o.Measure == nil {
		o.Measure = func() Sample {
			return Sample{VMs: append([]VM{}, f.vms...), Busy: f.busy, Available: f.available, CPUPSI: f.psi}
		}
	}
	if o.Capacity == nil {
		o.Capacity = func() (float64, int64) { return 8, 16 * GiB }
	}
	if o.CPUSeconds == nil {
		o.CPUSeconds = func(int) (float64, bool) { return 0, false }
	}
	if o.ScopeMemory == nil {
		o.ScopeMemory = func(int) (int64, *int64, bool) { return 0, nil, false }
	}
	if o.Now == nil {
		o.Now = f.clock.now
	}
	if o.Mono == nil {
		o.Mono = f.clock.monotonic
	}
	c := newCoordinator(f.state, o)
	c.stderr = func(string, ...any) {}
	return c
}

// ask sends an acquire for cores (mem 1G by default) as agent "a" on this
// process; extra keys override.
func (f *fixture) ask(cores float64, extra ...map[string]any) reply {
	req := map[string]any{"op": "acquire", "agent": "a", "pid": float64(os.Getpid()),
		"cores": cores, "mem": float64(GiB), "exclusive": false, "locks": []any{}}
	for _, e := range extra {
		for k, v := range e {
			req[k] = v
		}
	}
	if _, ok := req["label"]; !ok {
		req["label"] = pyStr(req["agent"]) + " job"
	}
	return f.c.Handle(req)
}

func (f *fixture) poll(r reply) string {
	return f.c.Handle(map[string]any{"op": "poll", "id": r["id"]})["state"].(string)
}

func (f *fixture) release(r reply, extra ...map[string]any) reply {
	req := map[string]any{"op": "release", "id": r["id"]}
	for _, e := range extra {
		for k, v := range e {
			req[k] = v
		}
	}
	return f.c.Handle(req)
}

func (f *fixture) history() []map[string]any {
	return readHistory(0, filepath.Join(f.dir, "history.jsonl"))
}

// lease finds a lease or queued request by reply.
func (f *fixture) lease(r reply) *Lease {
	for _, x := range append(append([]*Lease{}, f.c.State.Leases...), f.c.State.Queue...) {
		if x.ID == r["id"] {
			return x
		}
	}
	f.t.Fatalf("no lease %v", r["id"])
	return nil
}

// age moves a request's asked time (or granted) back by seconds.
func (f *fixture) age(r reply, seconds float64, key string) {
	x := f.lease(r)
	switch key {
	case "", "asked":
		x.Asked -= seconds
	case "granted":
		if x.Granted != nil {
			*x.Granted -= seconds
		}
	default:
		f.t.Fatalf("age: unknown key %s", key)
	}
}

// configure sets the capacity (cores, mem GiB), optionally a footprint, and ticks.
func (f *fixture) configure(cores float64, memGiB float64, footprint func(int) int64) {
	f.c.capacity = func() (float64, int64) { return cores, int64(memGiB * float64(GiB)) }
	if footprint != nil {
		f.c.footprint = footprint
	}
	f.c.Tick()
}

func (f *fixture) setBusy(v float64) { f.busy, f.c.busy = v, v }

func (f *fixture) queueIDs() []string {
	ids := []string{}
	for _, x := range f.c.State.Queue {
		ids = append(ids, x.ID)
	}
	return ids
}

func (f *fixture) leaseIDs() []string {
	ids := []string{}
	for _, x := range f.c.State.Leases {
		ids = append(ids, x.ID)
	}
	return ids
}

func m(kv ...any) map[string]any {
	out := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func gib(n float64) float64 { return n * float64(GiB) }

func assertEq[T comparable](t *testing.T, got, want T, msg ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v %v", got, want, msg)
	}
}
