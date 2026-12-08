//go:build darwin

package main

import (
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

type noticeLog struct {
	mu    sync.Mutex
	kinds []string
}

func (n *noticeLog) add(kind, _ string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.kinds = append(n.kinds, kind)
}

func (n *noticeLog) has(kind string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return contains(n.kinds, kind)
}

func treeCPU(pid int) float64 {
	total := 0.0
	for _, p := range treePIDs(pid) {
		if v, ok := cpuSeconds(p, false); ok {
			total += v
		}
	}
	return total
}

func TestDarwinCapsStopsAChildTreeOverItsMemory(t *testing.T) {
	proc := selfCommand("hog-parent")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	notices := &noticeLog{}
	caps := startDarwinCaps(proc.Process.Pid, 1, 100*MiB, notices.add)
	done := make(chan struct{})
	go func() { _ = proc.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = proc.Process.Kill()
		t.Fatal("not stopped")
	}
	caps.Close()
	if caps.Why() != "memory-cap" || !notices.has("term") {
		t.Fatalf("why %q notices %v", caps.Why(), notices.kinds)
	}
	if caps.Peak() <= 300*MiB {
		t.Fatalf("peak %d", caps.Peak())
	}
}

func TestDarwinCapsThrottlesASpinningTreeTowardItsCores(t *testing.T) {
	saved := capsCPUWindow
	capsCPUWindow = 3
	defer func() { capsCPUWindow = saved }()
	proc := selfCommand("spinners")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	pid := proc.Process.Pid
	notices := &noticeLog{}
	caps := startDarwinCaps(pid, 0.5, 4*GiB, notices.add)
	time.Sleep(6 * time.Second)
	cpu0 := treeCPU(pid)
	time.Sleep(6 * time.Second)
	rate := (treeCPU(pid) - cpu0) / 6
	caps.Close()
	for _, p := range treePIDs(pid) {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	_ = proc.Wait()
	if !notices.has("throttle") {
		t.Fatalf("notices %v", notices.kinds)
	}
	if rate >= 1.2 { // 3 spinners held near half a core
		t.Fatalf("rate %.2f", rate)
	}
	caps.mu.Lock()
	defer caps.mu.Unlock()
	if caps.stopped {
		t.Fatal("left stopped")
	}
}

func TestLaunchdPIDParsing(t *testing.T) {
	if got := parseUnitPID("state = running\n\tpid = 42\n", launchdPIDPattern); got != 42 {
		t.Fatal(got)
	}
	if got := parseUnitPID("state = waiting\n", launchdPIDPattern); got != 0 {
		t.Fatal(got)
	}
}

func TestCapsNeverCoverLaunchdOrThisProcess(t *testing.T) {
	for _, root := range []int{-1, 0, 1, os.Getpid()} {
		if caps := startCaps(root, 1, MiB, nil); caps != nil {
			caps.Close()
			t.Fatalf("caps started on root %d", root)
		}
	}
	// Even a tracked launchd (or this process) is never signalled.
	c := &darwinCaps{procs: map[procKey]bool{{1, 0}: true, {os.Getpid(), 0}: true}}
	c.signal(syscall.SIGCONT)
}
