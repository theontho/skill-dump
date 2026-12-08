package main

import (
	"testing"
)

func projectRun(project, label string, peak float64) map[string]any {
	return map[string]any{"event": "ended", "code": 0, "run": 120.0, "agent": "a", "label": label,
		"project": project, "cores": 4.0, "cores_peak": peak, "time": 1000.0}
}

func TestANewLabelUsesItsProjectsLearnedCPU(t *testing.T) {
	f := newFixture(t)
	f.c.runs("a", "x") // load the (empty) history first
	newLabel := &Lease{Agent: "a", Label: "brand-new-test", Cores: 4, Repo: "vitals", Client: ClientVersion}
	for i := 0; i < CPULearnProjectRuns-1; i++ {
		f.c.remember(projectRun(f.c.project(newLabel), "other-label", 0.5))
	}
	if _, ok := f.c.learnedCores(newLabel); ok {
		t.Fatal("learned from too few project runs")
	}
	f.c.remember(projectRun(f.c.project(newLabel), "another-label", 0.8))
	got, ok := f.c.learnedCores(newLabel)
	if !ok || got != CPULearnFloor || f.c.cpuNeed(newLabel) != CPULearnFloor {
		t.Fatalf("learned %v %v, need %v", got, ok, f.c.cpuNeed(newLabel))
	}
	// Another project learns nothing from it.
	other := &Lease{Agent: "a", Label: "brand-new-test", Cores: 4, Repo: "elsewhere", Client: ClientVersion}
	if _, ok := f.c.learnedCores(other); ok {
		t.Fatal("learned across projects")
	}
	// The summary keeps project keys across a restart.
	f.c.saveLearned(true)
	fresh := f.make(Options{})
	if _, ok := fresh.learnedCores(newLabel); !ok {
		t.Fatal("project samples lost on reload")
	}
}

func TestHistoryAcceptsDays(t *testing.T) {
	if v, err := parseDuration("7d"); err != nil || v != 7*86400 {
		t.Fatalf("7d: %v %v", v, err)
	}
}
