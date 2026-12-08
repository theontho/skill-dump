package main

// Helpers for elastic_test.go: the Go counterparts of test_agent_coord.py's
// ElasticTest setUp (an in-process coordinator with injected clocks,
// measurements and scope resizing; nothing reaches systemd and nothing is
// signalled).

import (
	"math"
	"os/exec"
	"path/filepath"
	"testing"
)

type resizeCall struct {
	scope string
	cores float64
}

type efix struct {
	t           *testing.T
	dir         string
	cores       float64
	busy        float64
	outside     float64 // load not leased through agent-coord
	now, mono   float64
	cpu         map[int]float64
	checkGrants bool
	resized     []resizeCall
	failing     map[string]bool // scopes whose resize fails
	c           *Coordinator
}

func newEfix(t *testing.T) *efix {
	t.Helper()
	f := &efix{t: t, dir: t.TempDir(), cores: 8, now: 100000, mono: 1000, cpu: map[int]float64{},
		checkGrants: true, failing: map[string]bool{}}
	f.c = newCoordinator(filepath.Join(f.dir, "state.json"), Options{
		HistoryFile: filepath.Join(f.dir, "history.jsonl"),
		Measure:     func() Sample { return Sample{VMs: []VM{}, Busy: f.busy, Available: 64 * GiB} },
		Capacity:    func() (float64, int64) { return f.cores, 64 * GiB },
		CPUSeconds: func(pid int) (float64, bool) {
			v, ok := f.cpu[pid]
			return v, ok
		},
		Footprint:    func(int) int64 { return 0 },
		TreePIDs:     func(pid int) []int { return []int{pid} },
		ScopeMemory:  func(int) (int64, *int64, bool) { return 0, nil, false },
		GPUSample:    func() (float64, bool) { return 0, false },
		JobTelemetry: ptr(false),
		Resize:       f.resize,
		Now:          func() float64 { return f.now },
		Mono:         func() float64 { return f.mono },
	})
	f.c.stderr = func(string, ...any) {}
	return f
}

// resize is the seam for systemctl set-property: records, or fails.
func (f *efix) resize(scope string, cores float64) bool {
	f.resized = append(f.resized, resizeCall{scope, cores})
	return !f.failing[scope]
}

// pid is a real, live process of our own to hold a lease (only ever probed
// for liveness).
func (f *efix) pid() int {
	f.t.Helper()
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// ask requests cores (MIN:high when high > 0) as project (agent: the
// project's name); extra keys override (agent, pid, mem, repo, client,
// resizable, ...).
func (f *efix) ask(cores, high float64, project string, extra ...map[string]any) reply {
	req := map[string]any{"op": "acquire", "agent": project, "cores": cores, "mem": float64(GiB),
		"label": project + " job", "project": project, "repo": project, "client": float64(ClientVersion),
		"resizable": true}
	if high > 0 {
		req["max_cores"] = high
	}
	for _, e := range extra {
		for k, v := range e {
			if v == nil {
				delete(req, k)
			} else {
				req[k] = v
			}
		}
	}
	if _, ok := req["pid"]; !ok {
		req["pid"] = float64(f.pid())
	}
	return f.c.Handle(req)
}

func (f *efix) lease(r reply) *Lease {
	f.t.Helper()
	for _, x := range append(append([]*Lease{}, f.c.State.Leases...), f.c.State.Queue...) {
		if x.ID == r["id"] {
			return x
		}
	}
	f.t.Fatalf("no lease %v", r["id"])
	return nil
}

func (f *efix) ticket(r reply) reply {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	return f.c.ticket(str(r["id"]))
}

func (f *efix) stateOf(r reply) string { return str(f.ticket(r)["state"]) }
func (f *efix) reason(r reply) string  { return str(f.ticket(r)["reason"]) }

func (f *efix) sizes(rs ...reply) []float64 {
	out := []float64{}
	for _, r := range rs {
		out = append(out, f.lease(r).Cores)
	}
	return out
}

func (f *efix) release(r reply) { f.c.Handle(m("op", "release", "id", r["id"])) }

// ready is what each MIN:MAX client does once its command runs in its
// scope: report it (a lease is resized only after that).
func (f *efix) ready() {
	for _, x := range append([]*Lease{}, f.c.State.Leases...) {
		if x.Elastic && !x.ScopeReady {
			f.c.Handle(m("op", "poll", "id", x.ID, "pid", float64(x.PID), "scope_ready", true))
		}
	}
}

// later lets the running leases' clients report their scopes, and time pass.
func (f *efix) later(seconds float64) {
	f.ready()
	f.now += seconds
}

// assertGrantsFit is the invariant: sizes in force add up to at most the
// machine. (Not checked where, as before, fixed sizes and MINs were admitted
// on measured use of leases using less than they hold.)
func (f *efix) assertGrantsFit() {
	f.t.Helper()
	if !f.checkGrants {
		return
	}
	total := 0.0
	for _, x := range f.c.State.Leases {
		if !x.IO {
			total += x.Cores
		}
	}
	if total > f.cores+1e-9 {
		f.t.Fatalf("grants %v exceed %v cores: %v", total, f.cores, f.leaseSizes())
	}
}

func (f *efix) leaseSizes() map[string]float64 {
	out := map[string]float64{}
	for _, x := range f.c.State.Leases {
		out[x.ID] = x.Cores
	}
	return out
}

// advance lets seconds pass, with each lease (by id) using usage[id] cores
// (default: all its cap allows), and ticks.
func (f *efix) advance(seconds float64, usage map[string]float64) {
	f.t.Helper()
	step := math.Min(seconds, Tick)
	for seconds > 0 {
		f.ready()
		use := map[string]float64{}
		total := 0.0
		for _, x := range f.c.State.Leases {
			u, ok := usage[x.ID]
			if !ok {
				u = x.Cores
			}
			use[x.ID] = u
			total += u
		}
		f.busy = total + f.outside // smoothed by tick
		f.now += step
		f.mono += step
		for _, x := range f.c.State.Leases {
			f.cpu[x.PID] += use[x.ID] * step
		}
		f.c.Tick()
		f.assertGrantsFit()
		seconds -= step
	}
}

func (f *efix) history() []map[string]any {
	return readHistory(0, filepath.Join(f.dir, "history.jsonl"))
}

func (f *efix) resizedEvents() []map[string]any { return eventsOf(f.history(), "resized") }

func (f *efix) inbox(agent string) []*Message {
	return f.c.Handle(m("op", "inbox", "agent", agent))["messages"].([]*Message)
}

func (f *efix) clear() {
	f.c.State.Leases, f.c.State.Queue, f.c.State.Locks = []*Lease{}, []*Lease{}, map[string]*Lock{}
}

func assertFloats(t *testing.T, got []float64, want ...float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range got {
		if math.Abs(got[i]-want[i]) > 1e-9 {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
