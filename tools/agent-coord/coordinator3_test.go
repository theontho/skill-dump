package main

// Ports of test_agent_coord.py CoordinatorTest, from
// test_memory_is_a_limit_too to test_state_survives_a_restart.

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
)

func TestMemoryIsALimitToo(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("mem", gib(10)))
	assertEq(t, f.ask(1, m("mem", gib(8), "agent", "b"))["state"], any("waiting"))
}

func TestExclusiveWaitsForOthersThenBlocksNewOnes(t *testing.T) {
	f := newFixture(t)
	other := f.ask(1)
	timed := f.ask(2, m("agent", "perf", "exclusive", true))
	assertEq(t, timed["state"], any("waiting"))
	f.c.Handle(m("op", "release", "id", other["id"]))
	assertEq(t, f.poll(timed), "granted")
	later := f.ask(1, m("agent", "c"))
	assertEq(t, later["state"], any("waiting"))
	assertContains(t, later["reason"], "perf holds an exclusive lease")
}

func TestRunningVMsCountAtMeasuredUse(t *testing.T) {
	f := newFixture(t)
	f.vms = []VM{{PID: 1, Name: "win", Cores: 5.5, Mem: 10 * GiB}}
	f.busy = 5.5
	for range 30 {
		f.c.Tick()
	}
	assertEq(t, f.ask(4)["state"], any("waiting"))
	assertEq(t, f.ask(1, m("mem", gib(5), "agent", "b"))["state"], any("waiting"))
}

func TestUnleasedLoadCounts(t *testing.T) {
	f := newFixture(t)
	f.busy = 6
	for range 30 { // let the smoothing settle
		f.c.Tick()
	}
	assertEq(t, f.ask(4)["state"], any("waiting"))
	assertEq(t, f.ask(2, m("agent", "b"))["state"], any("waiting")) // in line
}

func TestLeasesCountAtMeasuredUseAfterWarmup(t *testing.T) {
	f := newFixture(t)
	first := f.ask(6)
	assertEq(t, f.ask(4, m("agent", "b"))["state"], any("waiting")) // warming up
	f.c.Handle(m("op", "release", "id", f.c.State.Queue[0].ID))
	f.busy = 2 // it uses 2 of its 6 cores
	f.age(first, Warmup+1, "granted")
	for range 30 {
		f.c.Tick()
	}
	assertEq(t, f.ask(4, m("agent", "b"))["state"], any("granted"))
	assertEq(t, f.ask(4, m("agent", "c"))["state"], any("waiting")) // warming up
}

func TestMemoryCountsAtLeaseSizeHoweverLittleIsUsed(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("mem", gib(12)))
	assertEq(t, f.ask(1, m("mem", gib(6), "agent", "b"))["state"], any("waiting"))
}

func TestMemoryActuallyAvailableIsALimit(t *testing.T) {
	f := newFixture(t)
	f.available = 6 * GiB
	f.c.Tick()
	assertEq(t, f.ask(1, m("mem", gib(3)))["state"], any("waiting"))
}

func TestHoldingRunningWorkIsImmediateAndCounts(t *testing.T) {
	f := newFixture(t)
	f.ask(8)
	held := f.c.Handle(m("op", "acquire", "agent", "vm", "pid", float64(os.Getpid()),
		"cores", 6.0, "mem", gib(1), "label", "vm", "running", true))
	assertEq(t, held["state"], any("granted"))
	assertEq(t, f.ask(1, m("agent", "b"))["state"], any("waiting"))
}

func TestAHeldVMIsNotCountedTwice(t *testing.T) {
	f := newFixture(t)
	f.vms = []VM{{PID: os.Getpid(), Name: "win", Cores: 5, Mem: 10 * GiB}}
	f.c.Tick()
	f.c.Handle(m("op", "acquire", "agent", "vm", "pid", float64(os.Getpid()),
		"cores", 6.0, "mem", gib(10), "label", "vm", "running", true))
	assertEq(t, f.ask(2, m("mem", gib(1), "agent", "b"))["state"], any("granted"))
}

func TestDiskReservationsAddUpPerDisk(t *testing.T) {
	f := newFixture(t)
	f.c.diskFree = func(string) int64 { return 200 * GiB }
	first := f.c.Handle(m("op", "acquire", "agent", "a", "pid", float64(os.Getpid()),
		"cores", 1.0, "mem", gib(1), "label", "x", "disk", m("/", gib(150))))
	assertEq(t, first["state"], any("granted"))
	second := f.c.Handle(m("op", "acquire", "agent", "b", "pid", float64(os.Getpid()),
		"cores", 1.0, "mem", gib(1), "label", "y", "disk", m("/", gib(50))))
	assertEq(t, second["state"], any("waiting"))
	assertContains(t, second["reason"], "of disk free on "+mountOf("/"))
}

func TestNamedLocks(t *testing.T) {
	f := newFixture(t)
	if _, ok := f.c.Handle(m("op", "lock", "agent", "a", "name", "windows-vm", "reason", "timing"))["locked"]; !ok {
		t.Fatal("lock refused")
	}
	taken := f.c.Handle(m("op", "lock", "agent", "b", "name", "windows-vm", "reason", "mine"))
	assertContains(t, taken["error"], "held by a (timing)")
	lease := f.c.Handle(m("op", "acquire", "agent", "b", "pid", float64(os.Getpid()),
		"cores", 1.0, "mem", gib(1), "label", "vm job", "locks", []any{"windows-vm"}))
	assertEq(t, lease["state"], any("waiting"))
	assertError(t, f.c.Handle(m("op", "unlock", "agent", "b", "name", "windows-vm")))
	f.c.Handle(m("op", "unlock", "agent", "a", "name", "windows-vm"))
	assertEq(t, f.poll(lease), "granted")
	// Now held through b's lease:
	assertError(t, f.c.Handle(m("op", "lock", "agent", "c", "name", "windows-vm", "reason", "x")))
}

func TestLocksEndWithTheirPIDOrTTL(t *testing.T) {
	f := newFixture(t)
	f.c.Handle(m("op", "lock", "agent", "a", "name", "gpu", "reason", "r", "pid", float64(deadPID(t))))
	f.c.Handle(m("op", "lock", "agent", "a", "name", "nas", "reason", "r", "ttl", -1.0))
	f.c.Tick()
	assertEq(t, len(f.c.State.Locks), 0)
}

func TestADeadHolderFreesItsLease(t *testing.T) {
	f := newFixture(t)
	f.ask(8, m("pid", float64(deadPID(t))))
	assertEq(t, f.ask(8, m("agent", "b"))["state"], any("granted"))
}

func TestPidfileHoldSurvivesDriverRestartButExpiresWithoutReplacement(t *testing.T) {
	f := newFixture(t)
	pidfile := filepath.Join(f.dir, "driver.pid")
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	lease := f.ask(1, m("running", true, "pidfile", pidfile))
	f.clock.freezeMono(1000)
	f.c.Tick()
	os.Remove(pidfile)
	clock := wallClock()
	f.clock.freeze(clock)
	f.clock.advanceMono(10)
	f.c.Tick()
	got := f.c.Handle(m("op", "poll", "id", lease["id"]))
	if !reflect.DeepEqual(got, reply{"state": "granted", "restarting": true}) {
		t.Fatalf("poll: %v", got)
	}
	f.c = f.make(Options{})
	proc := sleeper(t)
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(proc.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.c.Tick()
	leases := statusLeases(f.status())
	if len(leases) != 1 || leases[0]["id"] != lease["id"] || leases[0]["pid"] != float64(proc.Process.Pid) {
		t.Fatalf("leases: %v", leases)
	}
	assertEq(t, f.poll(lease), "granted")
	_ = proc.Process.Kill()
	_, _ = proc.Process.Wait()
	f.clock.advanceMono(10)
	f.c.Tick()
	f.clock.freeze(clock + RestartGrace + 5)
	assertEq(t, f.poll(lease), "gone")
	whys := []any{}
	for _, e := range historyEvents(f, "ended") {
		whys = append(whys, e["why"])
	}
	if !reflect.DeepEqual(whys, []any{"registration inactive"}) {
		t.Fatalf("ended: %v", whys)
	}
}

func TestUnitHoldSwitchesPIDAndAcceptsPidfileFallback(t *testing.T) {
	f := newFixture(t)
	pidfile := filepath.Join(f.dir, "driver.pid")
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	lease := f.ask(1, m("running", true, "unit", "driver.service", "pidfile", pidfile))
	proc := sleeper(t)
	f.c.unitPID = func(string) int { return proc.Process.Pid }
	f.clock.freezeMono(1000)
	f.c.Tick()
	assertEq(t, statusLeases(f.status())[0]["pid"], any(float64(proc.Process.Pid)))
	f.c.unitPID = func(string) int { return 0 }
	f.clock.advanceMono(10)
	f.c.Tick()
	assertEq(t, statusLeases(f.status())[0]["pid"], any(float64(os.Getpid())))
	assertEq(t, f.poll(lease), "granted")
}

func TestPhaseReleasesGPUWithoutReleasingDriverLease(t *testing.T) {
	f := newFixture(t)
	driver := f.ask(3, m("agent", "driver"))
	phase := func(extra map[string]any) reply {
		req := m("op", "phase", "id", driver["id"], "name", "gpu", "agent", "driver")
		for k, v := range extra {
			req[k] = v
		}
		return f.c.Handle(req)
	}
	assertError(t, phase(m("agent", "other")))
	assertEq(t, phase(nil)["locked"], any("gpu"))
	competing := f.ask(2, m("agent", "gpu", "locks", []any{"gpu"}))
	cpu := f.ask(1, m("agent", "cpu"))
	assertEq(t, f.poll(competing), "waiting")
	assertEq(t, f.poll(cpu), "granted")
	assertEq(t, phase(m("release", true))["released"], any("gpu"))
	assertEq(t, f.poll(competing), "granted")
	assertEq(t, f.poll(driver), "granted")
	event := historyEvents(f, "exclusive-ended")[0]
	assertEq(t, event["resource"], any("gpu"))
	assertEq(t, event["observed_seconds"], any(0.0))
}

func TestExclusiveIdleAndOverrunWarnAndAllowOnlyUnrelatedSmallWork(t *testing.T) {
	f := newFixture(t)
	lease := f.ask(8, m("mem", 0.0, "exclusive_locks", []any{"gpu"}, "expect", 600.0))
	stamp := wallClock()
	f.c.gpuSample = func() (float64, bool) { return 0, true }
	for seconds := 0.0; seconds <= 900; seconds += 30 {
		f.clock.freezeMono(seconds)
		f.clock.freeze(stamp + seconds)
		f.c.Tick()
		if seconds == 870 && f.check(m("cores", 1.0, "mem", gib(1))) {
			t.Fatal("check passed at 870 s")
		}
	}
	f.clock.freeze(stamp + 900)
	warnings := statusLeases(f.status())[0]["exclusive_warnings"].(map[string]any)
	keys := []string{}
	for k := range warnings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"idle:gpu", "overrun"}) {
		t.Fatalf("warnings: %v", keys)
	}
	assertEq(t, len(f.inbox("a")), 2)
	if f.check(m("cores", 1.0, "mem", gib(1), "locks", []any{"gpu"})) {
		t.Fatal("gpu check passed")
	}
	if f.check(m("cores", 3.0, "mem", gib(1))) {
		t.Fatal("3-core check passed")
	}
	assertEq(t, f.poll(f.ask(1, m("agent", "small"))), "granted")
	f.c.gpuSample = func() (float64, bool) { return 0, false }
	f.clock.freezeMono(930)
	f.clock.freeze(stamp + 930)
	f.c.Tick()
	if f.check(m("cores", 1.0, "mem", gib(1))) {
		t.Fatal("check passed without a GPU reading")
	}
	f.release(lease)
	event := historyEvents(f, "exclusive-ended")[0]
	assertEq(t, event["observed_seconds"], any(900.0))
	assertEq(t, event["active_seconds"], any(0.0))
}

func TestDetachedUnitRecoversSameLeaseAfterWrapperExit(t *testing.T) {
	f := newFixture(t)
	unit := "test-driver.service"
	proc := exec.Command("true")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	lease := f.ask(1, m("agent", "driver", "pid", float64(proc.Process.Pid), "run_unit", unit, "headroom", 1.0))
	_ = proc.Wait()
	assertEq(t, f.c.Handle(m("op", "poll", "id", lease["id"]))["restarting"], any(true))
	assertError(t, f.ask(2, m("agent", "driver", "run_unit", unit)))
	resumed := f.ask(1, m("agent", "driver", "run_unit", unit, "headroom", 1.0))
	if !reflect.DeepEqual(resumed, reply{"id": lease["id"], "state": "granted"}) {
		t.Fatalf("resumed: %v", resumed)
	}
}

func TestTooBigIsRefusedNotQueued(t *testing.T) {
	f := newFixture(t)
	assertError(t, f.ask(16))
	assertEq(t, len(f.c.State.Queue), 0)
}

func TestCheckReportsWithoutTakingAnything(t *testing.T) {
	f := newFixture(t)
	if !f.check(m("cores", 8.0, "mem", gib(1))) {
		t.Fatal("8 cores should fit")
	}
	f.ask(6)
	if f.check(m("cores", 4.0, "mem", gib(1))) {
		t.Fatal("4 cores should not fit")
	}
	assertEq(t, len(f.c.State.Leases), 1)
}

func TestWaitersNudgeHoldersOnce(t *testing.T) {
	f := newFixture(t)
	f.ask(8, m("agent", "holder"))
	waiting := f.ask(2, m("agent", "b"))
	f.c.State.Queue[0].Asked -= NudgeAfter + 1
	f.c.Tick()
	f.c.Tick()
	inbox := f.inbox("holder")
	assertEq(t, len(inbox), 1)
	assertContains(t, inbox[0].Text, "b has waited")
	assertEq(t, f.poll(waiting), "waiting")
}

func TestIOSkipsCPUWarmupButReservesMemory(t *testing.T) {
	f := newFixture(t)
	f.ask(3, m("mem", gib(12), "io", true, "exclusive_locks", []any{"wan"}))
	assertEq(t, f.ask(7, m("mem", gib(5)))["state"], any("waiting"))
	queue := f.status()["queue"].([]map[string]any)
	assertContains(t, queue[0]["reason"], "of 16.0G free")
	f.release(reply{"id": f.c.State.Queue[0].ID})
	assertEq(t, f.ask(7, m("mem", gib(2)))["state"], any("granted"))
}

func TestIOStartsWhenCoresAreFullButMemoryIsFree(t *testing.T) {
	f := newFixture(t)
	f.ask(8, m("mem", gib(4), "agent", "gate"))
	f.setBusy(8) // the gate's tests fill every core
	assertEq(t, f.ask(1, m("agent", "cpu"))["state"], any("waiting"))
	download := f.ask(1, m("mem", gib(0.5), "agent", "download", "io", true))
	assertEq(t, download["state"], any("granted"))
	if !f.check(m("cores", 1.0, "mem", gib(1), "io", true)) {
		t.Fatal("io check should pass")
	}
	if f.check(m("cores", 1.0, "mem", gib(1))) {
		t.Fatal("cpu check should fail")
	}
}

func TestIOPassesACoresHeadAfterThePassWindow(t *testing.T) {
	f := newFixture(t)
	f.clock.freeze(100000)
	f.ask(8, m("mem", gib(4), "agent", "gate", "expect", 7200.0))
	f.setBusy(8)
	head := f.ask(4, m("mem", gib(4), "agent", "head"))
	f.clock.advance(BackfillPassWindow + 1)
	assertEq(t, f.ask(1, m("mem", gib(2), "expect", 60.0))["state"], any("waiting"))
	download := f.ask(1, m("mem", gib(2), "agent", "download", "io", true, "expect", 36000.0))
	assertEq(t, download["state"], any("granted"))
	assertEq(t, f.c.State.Queue[0].ID, head["id"].(string))
}

func TestIOStillWaitsForMemory(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("mem", gib(15), "agent", "big"))
	download := f.ask(1, m("mem", gib(2), "agent", "download", "io", true))
	assertEq(t, download["state"], any("waiting"))
	assertEq(t, f.c.State.Queue[0].ReasonKind, "mem")
}

func TestIOWaitsForAWholeMachineExclusive(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("mem", gib(1), "agent", "timing", "exclusive", true))
	download := f.ask(1, m("mem", gib(0.5), "agent", "download", "io", true))
	assertEq(t, download["state"], any("waiting"))
	assertEq(t, f.c.State.Queue[0].ReasonKind, "exclusive")
}

func TestIOUsesMeasuredCPUForHeadroom(t *testing.T) {
	f := newFixture(t)
	f.ask(3, m("io", true))
	f.sampleIO(map[int]float64{os.Getpid(): 0.25})
	if !f.check(m("cores", 5.0, "mem", gib(1), "headroom", 2.0)) {
		t.Fatal("5 cores with 2 headroom should fit")
	}
	if f.check(m("cores", 6.0, "mem", gib(1), "headroom", 2.0)) {
		t.Fatal("6 cores with 2 headroom should not fit")
	}
	leases := statusLeases(f.status())
	assertEq(t, len(leases), 1)
	assertEq(t, leases[0]["measured_cores"], any(0.25))
}

func TestBackfillLeavesHeadroomBesideMeasuredIO(t *testing.T) {
	f := newFixture(t)
	f.ask(3, m("agent", "download", "io", true, "expect", 7200.0))
	f.sampleIO(map[int]float64{os.Getpid(): 0.25})
	holder := f.ask(4, m("mem", gib(8), "expect", 600.0))
	head := f.ask(5, m("mem", gib(10), "agent", "head", "headroom", 1.0))
	backfill := f.ask(1.5, m("mem", gib(2), "expect", 3600.0))
	assertEq(t, backfill["state"], any("granted"))
	h := f.history()
	assertContains(t, h[len(h)-1]["backfill_reason"], "leaves capacity")
	f.release(holder)
	assertEq(t, f.poll(head), "granted")
}

func TestLockWaitBackfillUsesMeasuredIO(t *testing.T) {
	f := newFixture(t)
	f.ask(3, m("agent", "download", "io", true))
	f.sampleIO(map[int]float64{os.Getpid(): 0.25})
	f.c.Handle(m("op", "lock", "name", "gpu"))
	head := f.ask(5, m("locks", []any{"gpu"}, "headroom", 1.0))
	assertEq(t, f.ask(1.5, m("mem", gib(2)))["state"], any("granted"))
	f.c.Handle(m("op", "unlock", "name", "gpu"))
	assertEq(t, f.poll(head), "granted")
}

func TestIONudgesSkipIdleHoldersButNotBusyOnes(t *testing.T) {
	f := newFixture(t)
	f.ask(1, m("agent", "idle", "io", true))
	f.ask(1, m("agent", "busy", "io", true, "pid", float64(os.Getppid())))
	f.sampleIO(map[int]float64{os.Getpid(): 0.1, os.Getppid(): 0.5})
	waiting := f.ask(8, m("agent", "head"))
	f.age(waiting, NudgeAfter+1, "asked")
	f.poll(waiting)
	assertEq(t, len(f.inbox("idle")), 0)
	busy := f.inbox("busy")
	assertEq(t, len(busy), 1)
	assertContains(t, busy[0].Text, "head has waited")
}

func TestIOMemoryUsesFootprintAboveDeclaredSize(t *testing.T) {
	f := newFixture(t)
	footprint := GiB / 4
	f.c.footprint = func(int) int64 { return footprint }
	f.ask(1, m("mem", gib(1), "io", true, "running", true))
	if !f.check(m("cores", 1.0, "mem", gib(15))) {
		t.Fatal("15G should fit")
	}
	if f.check(m("cores", 1.0, "mem", gib(16))) {
		t.Fatal("16G should not fit")
	}
	footprint = 2 * GiB
	if f.check(m("cores", 1.0, "mem", gib(15))) {
		t.Fatal("15G should not fit beside a 2G footprint")
	}
	leases := statusLeases(f.status())
	assertEq(t, len(leases), 1)
	assertEq(t, leases[0]["claimed_mem"], any(2*GiB))
}

func TestDuplicateIOHoldsDoNotHideAStuckHead(t *testing.T) {
	f := newFixture(t)
	f.c.footprint = func(int) int64 { return 4 * GiB }
	for _, agent := range []string{"stream", "download"} {
		f.ask(1, m("mem", gib(1), "io", true, "running", true, "agent", agent))
	}
	head := f.stuckHead(10*GiB, gib(11), []any{}, StuckAfter+1)
	assertEq(t, f.ask(2, m("mem", gib(2)))["state"], any("granted"))
	hint := f.inbox("big")
	assertEq(t, len(hint), 1)
	assertContains(t, hint[0].Text, head["id"].(string))
}

func TestDuplicateIOHoldsDoNotLetBackfillSpendMemoryTwice(t *testing.T) {
	f := newFixture(t)
	f.c.footprint = func(int) int64 { return 4 * GiB }
	f.available = 10 * GiB
	f.c.Tick()
	for _, agent := range []string{"stream", "download"} {
		f.ask(1, m("mem", gib(1), "io", true, "running", true, "agent", agent, "locks", []any{"wan"}))
	}
	head := f.ask(1, m("mem", gib(8), "agent", "head", "locks", []any{"wan"}))
	assertEq(t, head["state"], any("waiting"))
	assertEq(t, f.ask(2, m("mem", gib(4)))["state"], any("waiting"))
}

func TestSustainedLowCPUOrMemoryHintsOnce(t *testing.T) {
	f := newFixture(t)
	busyPID := os.Getppid()
	f.clock.freeze(100000)
	f.clock.freezeMono(1000)
	idle := f.ask(3, m("agent", "idle", "mem", gib(1)))
	f.ask(3, m("agent", "busy", "pid", float64(busyPID), "mem", gib(1)))
	memory := f.ask(1, m("agent", "memory", "mem", gib(8)))
	f.ask(3, m("agent", "io", "mem", gib(1), "io", true))
	f.c.cpuSeconds = func(pid int) (float64, bool) {
		rate := 0.2
		if pid == busyPID {
			rate = 2
		}
		return f.clock.monotonic() * rate, true
	}
	f.c.footprint = func(int) int64 { return GiB }
	advance := func(seconds float64) {
		f.clock.advance(seconds)
		f.clock.advanceMono(seconds)
		f.c.Tick()
	}
	f.c.Tick()
	advance(Warmup)
	advance(IOHintAfter - 1)
	assertEq(t, len(f.inbox("idle")), 0)
	advance(1)
	advance(IOHintAfter)
	for _, c := range []struct {
		agent  string
		lease  reply
		detail string
	}{{"idle", idle, "0.20 of 3 cores"}, {"memory", memory, "1.0G of 8.0G RAM"}} {
		hint := f.inbox(c.agent)
		assertEq(t, len(hint), 1)
		assertContains(t, hint[0].Text, c.lease["id"].(string))
		assertContains(t, hint[0].Text, c.agent+" job")
		assertContains(t, hint[0].Text, c.detail)
		assertContains(t, hint[0].Text, "--io")
	}
	for _, agent := range []string{"io", "busy"} {
		assertEq(t, len(f.inbox(agent)), 0)
	}
}

func TestMessagesToOneAgentAndToAll(t *testing.T) {
	f := newFixture(t)
	f.c.Handle(m("op", "send", "agent", "a", "to", "b", "text", "hi b"))
	f.c.Handle(m("op", "send", "agent", "a", "to", "all", "text", "hi all"))
	texts := []string{}
	for _, msg := range f.inbox("b") {
		texts = append(texts, msg.Text)
	}
	if !reflect.DeepEqual(texts, []string{"hi b", "hi all"}) {
		t.Fatalf("texts: %v", texts)
	}
	assertEq(t, len(f.inbox("b")), 0)
	assertEq(t, len(f.inbox("a")), 0) // senders don't get their own broadcasts
}

func TestStateSurvivesARestart(t *testing.T) {
	f := newFixture(t)
	held := f.ask(3)
	f.c.Handle(m("op", "send", "agent", "a", "to", "b", "text", "kept"))
	f.c = f.make(Options{})
	assertEq(t, f.poll(held), "granted")
	assertEq(t, len(f.inbox("b")), 1)
}

// SameAsMainWithoutExclusiveLeasesTest compared the Python branch against
// main's Python agent_coord.py on random workloads; there is no Go baseline
// on main to compare with, so it is not ported.
