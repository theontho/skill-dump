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
