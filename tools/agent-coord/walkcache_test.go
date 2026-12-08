package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// With the platform's own hooks, one tick's readings of a lease (CPU,
// memory, run scopes, nested leases) share one walk of its process tree.
func TestRealHooksShareOneTreeWalk(t *testing.T) {
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	})
	walks := 0
	c.walks.walk = func(pid int) []int { walks++; return treePIDs(pid) }
	pid := os.Getpid()
	c.footprint(pid)
	c.cpuSeconds(pid)
	c.scopeMemory(pid)
	c.leaseCgroups(pid, true)
	if !c.realTrees {
		t.Fatal("platform treePIDs not marked real")
	}
	c.walks.tree(pid)
	if walks != 1 {
		t.Fatalf("%d walks, want 1", walks)
	}
	// A walk is reused for WalkReuse seconds only.
	c.walks.mu.Lock()
	w := c.walks.trees[pid]
	w.at = w.at.Add(-time.Second)
	c.walks.trees[pid] = w
	c.walks.mu.Unlock()
	c.footprint(pid)
	if walks != 2 {
		t.Fatalf("%d walks after expiry, want 2", walks)
	}
	// Request handling still walks afresh.
	if c.treePIDs(pid)[0] != pid || walks != 2 {
		t.Fatalf("treePIDs went through the cache (%d walks)", walks)
	}
}

// Injected fakes are left alone: no walk cache in the way.
func TestInjectedTreeIsNotCached(t *testing.T) {
	calls := 0
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
		TreePIDs: func(pid int) []int { calls++; return []int{pid} },
	})
	if c.realTrees {
		t.Fatal("injected treePIDs marked real")
	}
	c.treePIDs(1)
	c.treePIDs(1)
	if calls != 2 {
		t.Fatalf("%d calls", calls)
	}
}

// Admission between ticks reuses the footprint the last reading measured.
func TestAdmissionReusesRecentFootprints(t *testing.T) {
	c := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Measure:  func() Sample { return Sample{Available: 64 * GiB} },
		Capacity: func() (float64, int64) { return 8, 16 * GiB },
	})
	pid := os.Getpid()
	if _, ok := c.recentFootprint(pid); ok {
		t.Fatal("footprint before any reading")
	}
	v := c.footprint(pid)
	if got, ok := c.recentFootprint(pid); !ok || got != v {
		t.Fatalf("recent %d %v, want %d", got, ok, v)
	}
	c.walks.mu.Lock()
	m := c.measured[pid]
	m.at = m.at.Add(-time.Duration(FootprintReuse * float64(time.Second)))
	c.measured[pid] = m
	c.walks.mu.Unlock()
	if _, ok := c.recentFootprint(pid); ok {
		t.Fatal("stale footprint reused")
	}
	// Fake footprints (tests) are never cached.
	f := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{
		Footprint: func(int) int64 { return 1 },
	})
	f.footprint(pid)
	if _, ok := f.recentFootprint(pid); ok {
		t.Fatal("fake footprint cached")
	}
}

func TestTreeCPUTelemetryNeverGoesBackWhenAChildLeavesTheTree(t *testing.T) {
	f := newFixture(t)
	f.c.leaseCgroups = func(int, bool) map[string]bool { return map[string]bool{} }
	r := f.ask(1)
	id := f.lease(r).ID
	// The tree's CPU time: up 2 s, down when a child leaves, then up 2 s.
	for i, seconds := range []float64{10, 12, 11, 13} {
		f.c.sampleTelemetry(float64(i), map[string]float64{id: seconds})
	}
	if got := *f.c.tel[id].CPU; got != 4 {
		t.Fatalf("job CPU %v, want 4", got)
	}
}
