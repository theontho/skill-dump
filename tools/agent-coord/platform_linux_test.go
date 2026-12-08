//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

type signalled struct {
	pid   int
	sig   os.Signal
	scope string
}

type guardFixture struct {
	guard *commandMemoryGuard
	procs map[int]agentProcess
	sent  []signalled
}

func newGuardFixture(scopeName string) *guardFixture {
	f := &guardFixture{}
	scope := filepath.Join(CgroupRoot, "agents.slice", scopeName)
	f.guard = &commandMemoryGuard{
		scopes:    func() []string { return []string{scope} },
		limit:     100 * MiB,
		processes: func(path, scope string) map[int]agentProcess { return f.procs },
		signal: func(pid int, start string, sig os.Signal, scope string) {
			f.sent = append(f.sent, signalled{pid, sig, scope})
		},
		details: func(pid, cli int, frontend string) (string, string, string) {
			return "mine", "/my/worktree", "npm test"
		},
		env:     func(int, string) string { return "" },
		sameExe: func(int, int) bool { return false },
		pending: map[string][]pendingKill{},
	}
	return f
}

func proc(parent, group int, rssMiB int64, start string) agentProcess {
	return agentProcess{parent, group, start, rssMiB * MiB}
}

func (f *guardFixture) sentSet() map[signalled]bool {
	out := map[signalled]bool{}
	for _, s := range f.sent {
		out[s] = true
	}
	return out
}

func want(sig os.Signal, scope string, pids ...int) map[signalled]bool {
	out := map[signalled]bool{}
	for _, pid := range pids {
		out[signalled{pid, sig, scope}] = true
	}
	return out
}

func TestGuardSummedSiblingRSSStopsOneTreeButKeepsCLIAndOtherCommands(t *testing.T) {
	f := newGuardFixture("agent-copilot-1000.scope")
	group := "/agents.slice/agent-copilot-1000.scope"
	f.procs = map[int]agentProcess{
		1000: proc(5, 1000, 500, "123"),
		1001: proc(1000, 1000, 5, "123"),
		1002: proc(1001, 1002, 60, "123"),
		1003: proc(1001, 1003, 60, "123"),
		1004: proc(1000, 1000, 95, "123"),
	}
	hits := f.guard.Sample(map[int]bool{})
	if got := f.sentSet(); !reflect.DeepEqual(got, want(syscall.SIGTERM, group, 1001, 1002, 1003)) {
		t.Fatalf("signalled %v", got)
	}
	if f.sent[0].pid != 1001 {
		t.Fatalf("root not first: %v", f.sent)
	}
	if len(hits) != 1 || hits[0].Owner != "mine" || hits[0].RSS != 125*MiB || hits[0].Limit != 100*MiB ||
		hits[0].Command != "npm test" || hits[0].Cwd != "/my/worktree" || hits[0].Scope != "agent-copilot-1000.scope" {
		t.Fatalf("hits %+v", hits)
	}
}

func TestGuardOrphanGroupEscalatesToKillWithoutHittingReusedPID(t *testing.T) {
	f := newGuardFixture("agent-copilot-1000.scope")
	group := "/agents.slice/agent-copilot-1000.scope"
	f.procs = map[int]agentProcess{
		1000: proc(5, 1000, 1, "123"),
		1001: proc(1, 1001, 60, "123"),
		1002: proc(1, 1001, 60, "123"),
		1003: proc(1002, 1003, 1, "123"),
	}
	f.guard.Sample(map[int]bool{})
	if got := f.sentSet(); !reflect.DeepEqual(got, want(syscall.SIGTERM, group, 1001, 1002, 1003)) {
		t.Fatalf("signalled %v", got)
	}
	f.sent = nil
	f.procs = map[int]agentProcess{
		1000: proc(5, 1000, 1, "123"),
		1001: proc(1000, 1000, 60, "456"),
		1002: proc(1, 1001, 60, "123"),
		1003: proc(1, 1003, 1, "123"),
		1004: proc(1002, 1004, 60, "123"),
		1005: proc(1, 1001, 60, "123"),
	}
	hits := f.guard.Sample(map[int]bool{})
	if got := f.sentSet(); !reflect.DeepEqual(got, want(syscall.SIGKILL, group, 1002, 1003, 1004, 1005)) {
		t.Fatalf("signalled %v", got)
	}
	if len(hits) != 0 {
		t.Fatalf("hits %+v", hits)
	}
}

func TestGuardGeminiRelaunchWorkerStaysAliveWhenItsToolExceedsCeiling(t *testing.T) {
	f := newGuardFixture("agent-gemini-1000.scope")
	group := "/agents.slice/agent-gemini-1000.scope"
	f.guard.env = func(pid int, _ string) string {
		if pid != 1000 {
			return "true"
		}
		return ""
	}
	f.guard.sameExe = func(int, int) bool { return true }
	f.procs = map[int]agentProcess{
		1000: proc(5, 1000, 10, "123"),
		1001: proc(1000, 1000, 150, "123"),
		1002: proc(1001, 1000, 105, "123"),
	}
	f.guard.Sample(map[int]bool{})
	if got := f.sentSet(); !reflect.DeepEqual(got, want(syscall.SIGTERM, group, 1002)) {
		t.Fatalf("signalled %v", got)
	}
}

func TestGuardSparesProtectedRunners(t *testing.T) {
	f := newGuardFixture("agent-copilot-1000.scope")
	f.procs = map[int]agentProcess{
		1000: proc(5, 1000, 1, "123"),
		1001: proc(1000, 1001, 500, "123"),
	}
	if hits := f.guard.Sample(map[int]bool{1001: true}); len(hits) != 0 || len(f.sent) != 0 {
		t.Fatalf("hits %v sent %v", hits, f.sent)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentScopeFiltersLeaseProcessesAndRechecksBeforeSignalling(t *testing.T) {
	group := "/agents.slice/agent-copilot-1000.scope"
	lease := group + "/agent-coord-L1-1001.scope"
	saved := procRoot
	procRoot = t.TempDir()
	defer func() { procRoot = saved }()
	scope := t.TempDir()
	writeFile(t, filepath.Join(scope, "cgroup.procs"), "1000\n1001\n")
	stat := "1000 (test (name)) S 1 1000" + strings.Repeat(" 0", 19)
	for pid, cg := range map[string]string{"1000": group, "1001": lease} {
		writeFile(t, filepath.Join(procRoot, pid, "stat"), stat)
		writeFile(t, filepath.Join(procRoot, pid, "cgroup"), "0::"+cg+"\n")
	}
	processes := scopeProcesses(scope, group)
	if len(processes) != 1 || processes[1000].start != "0" {
		t.Fatalf("processes %v", processes)
	}

	// 1001 is in a lease scope (its own cgroup), so never signalled.
	writeFile(t, filepath.Join(procRoot, "1001", "stat"), "1001 (x) S 1 1001"+strings.Repeat(" 0", 16)+" 123 0 0")
	if processStart(1001) != "123" {
		t.Fatalf("start %q", processStart(1001))
	}
	savedOpen, savedKill := pidfdOpen, killProcess
	defer func() { pidfdOpen, killProcess = savedOpen, savedKill }()
	pidfdOpen = func(int) (int, error) { return -1, syscall.ESRCH }
	killed := false
	killProcess = func(int, syscall.Signal) error { killed = true; return nil }
	signalProcess(1001, "123", syscall.SIGTERM, group)
	if killed {
		t.Fatal("signalled a process in a lease scope")
	}
	// Matching the fake tree is not enough: checkSignal reads the real /proc,
	// where 1001 is not a child of this test.
	signalProcess(1001, "123", syscall.SIGTERM, "")
	if killed {
		t.Fatal("signalled a PID that only the fake /proc knows")
	}
	signalProcess(1001, "999", syscall.SIGTERM, "")
	if killed {
		t.Fatal("signalled a reused PID")
	}

	// A real child of this test with its recorded start is signalled.
	procRoot = "/proc"
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	signalProcess(pid, processStart(pid)+"0", syscall.SIGTERM, "")
	if killed {
		t.Fatal("signalled a child whose start did not match")
	}
	signalProcess(pid, processStart(pid), syscall.SIGTERM, "")
	if !killed {
		t.Fatal("did not signal a matching child")
	}
}

func TestCgroupStatsReadsCgroupV2Files(t *testing.T) {
	saved := CgroupRoot
	CgroupRoot = t.TempDir()
	defer func() { CgroupRoot = saved }()
	group := filepath.Join(CgroupRoot, "user.slice", "agent-coord-L1-2.scope")
	files := map[string]string{
		"cpu.stat":      "usage_usec 300\nuser_usec 200\nsystem_usec 100\nnr_periods 0\n",
		"memory.peak":   "4096\n",
		"memory.events": "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\n",
		"io.stat":       "259:0 rbytes=10 wbytes=20 rios=1 wios=2\n8:0 rbytes=1 wbytes=2\n",
		"cpu.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=7\n" +
			"full avg10=0.00 avg60=0.00 avg300=0.00 total=3\n",
	}
	for name, text := range files {
		writeFile(t, filepath.Join(group, name), text)
	}
	stats := cgroupStats("/user.slice/agent-coord-L1-2.scope")
	wantStats := map[string]int64{"usage_usec": 300, "user_usec": 200, "system_usec": 100,
		"memory_peak": 4096, "oom": 1, "oom_kill": 1, "rbytes": 11, "wbytes": 22, "cpu_some": 7, "cpu_full": 3}
	if !reflect.DeepEqual(stats, wantStats) {
		t.Fatalf("stats %v", stats)
	}
	if cgroupStats("/user.slice/gone.scope") != nil {
		t.Fatal("gone group has stats")
	}
	pressure := filepath.Join(CgroupRoot, "cpu")
	writeFile(t, pressure, "some avg10=12.50 avg60=1 avg300=0 total=9\nfull avg10=0 avg60=0 avg300=0 total=0\n")
	if p := cpuPressureAt(pressure); p == nil || *p != 12.5 {
		t.Fatalf("pressure %v", p)
	}
	if cpuPressureAt(filepath.Join(CgroupRoot, "missing")) != nil {
		t.Fatal("missing pressure")
	}
}

func TestSystemdPIDParsing(t *testing.T) {
	if got := parseUnitPID("4242\n", systemdPIDPattern); got != 4242 {
		t.Fatal(got)
	}
	if got := parseUnitPID("", systemdPIDPattern); got != 0 {
		t.Fatal(got)
	}
}

func TestLimitedFallsBackWithoutAUserBus(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	got := limited([]string{"true"}, 2, GiB, "u")
	if strings.Join(got, " ") != "nice -n 19 ionice -c 3 true" {
		t.Fatal(got)
	}
}

func TestShellQuoteAndPrintable(t *testing.T) {
	if got := shellQuote("it's"); got != `'it'"'"'s'` {
		t.Fatal(got)
	}
	if shellQuote("") != "''" || shellQuote("a/b-c=1") != "a/b-c=1" {
		t.Fatal("quote")
	}
	if got := printable("a\nb\x1b"); got != `a\nb\x1b` {
		t.Fatal(got)
	}
}

func TestProcessStartAndTreeOfThisProcess(t *testing.T) {
	if processStart(os.Getpid()) == "" || processStart(1) != "" {
		t.Fatal("process start")
	}
	if pids := treePIDs(os.Getpid()); pids[0] != os.Getpid() {
		t.Fatal(pids)
	}
	if cpuPressure() == nil {
		t.Log("no PSI on this host")
	}
}

func TestScopeMemoryReadsUnreclaimableUse(t *testing.T) {
	root := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	proc, cgroups := filepath.Join(root, "proc"), filepath.Join(root, "cgroup")
	write(filepath.Join(proc, "1", "task", "1", "children"), "2\n")
	write(filepath.Join(proc, "1", "cgroup"), "0::/user.slice/app.slice/agent-shell.scope\n")
	write(filepath.Join(proc, "2", "cgroup"), "0::/user.slice/app.slice/agent-coord-L3-99.scope\n")
	scope := filepath.Join(cgroups, "user.slice", "app.slice", "agent-coord-L3-99.scope")
	write(filepath.Join(scope, "memory.current"), fmt.Sprintf("%d\n", 10*GiB))
	write(filepath.Join(scope, "memory.stat"),
		fmt.Sprintf("anon %d\nfile %d\nshmem %d\nslab_reclaimable %d\n", 6*GiB, 4*GiB, GiB, GiB/2))
	write(filepath.Join(scope, "memory.swap.current"), "0\n")
	write(filepath.Join(scope, "memory.peak"), fmt.Sprintf("%d\n", 12*GiB))
	oldProc, oldCgroup := procRoot, CgroupRoot
	procRoot, CgroupRoot = proc, cgroups
	t.Cleanup(func() { procRoot, CgroupRoot = oldProc, oldCgroup })

	use, peak, ok := scopeMemory(1)
	if !ok || use != 10*GiB-3*GiB-GiB/2 || peak == nil || *peak != 12*GiB {
		t.Fatalf("use %d, peak %v, ok %v", use, peak, ok)
	}
	if _, _, ok := scopeMemory(3); ok {
		t.Fatal("a pid outside any run scope reported scope memory")
	}
}

// A fake QEMU guest under procRoot, started at start.
func fakeGuest(t *testing.T, pid, name, start string) {
	t.Helper()
	writeFile(t, filepath.Join(procRoot, pid, "cmdline"), "/usr/bin/qemu-system-x86_64\x00-name\x00"+name+",process=x\x00")
	writeFile(t, filepath.Join(procRoot, pid, "stat"), pid+" (qemu) S 1 "+pid+strings.Repeat(" 0", 16)+" "+start+" 0 0")
}

func TestMeasureVMsScansForNewGuestsOnlyEveryInterval(t *testing.T) {
	setConst(t, &procRoot, t.TempDir())
	setConst(t, &VMScanEvery, time.Hour)
	t.Cleanup(func() { vmScan.at, vmScan.guests, vmScan.starts = time.Time{}, nil, nil })
	vmScan.at = time.Time{}
	names := func(vms []VM) string {
		out := []string{}
		for _, v := range vms {
			out = append(out, v.Name)
		}
		return strings.Join(out, ",")
	}
	fakeGuest(t, "4242", "win11", "100")
	writeFile(t, filepath.Join(procRoot, "4300", "cmdline"), "/usr/bin/bash\x00")
	if got := names(measureVMs(0)); got != "win11" {
		t.Fatalf("first scan: %q", got)
	}
	// A new guest is not looked for until the interval passes...
	fakeGuest(t, "4343", "ubuntu", "200")
	if got := names(measureVMs(0)); got != "win11" {
		t.Fatalf("rescanned early: %q", got)
	}
	// ...unless a known guest exits (or its pid is reused): rescan at once.
	fakeGuest(t, "4242", "win11", "101")
	if got := names(measureVMs(0)); got != "ubuntu,win11" && got != "win11,ubuntu" {
		t.Fatalf("after pid reuse: %q", got)
	}
	if err := os.RemoveAll(filepath.Join(procRoot, "4343")); err != nil {
		t.Fatal(err)
	}
	if got := names(measureVMs(0)); got != "win11" {
		t.Fatalf("after exit: %q", got)
	}
	fakeGuest(t, "4444", "debian", "300")
	setConst(t, &VMScanEvery, 0)
	if got := names(measureVMs(0)); !strings.Contains(got, "debian") {
		t.Fatalf("interval passed: %q", got)
	}
}

func TestStatusKBReadsFieldsWithoutSplitting(t *testing.T) {
	status := []byte("Name:\tnode\nVmPeak:\t 1234 kB\nVmRSS:\t  204800 kB\nRssAnon:\t 1 kB\nVmSwap:\t    1024 kB\n")
	if got := statusKB(status, "VmRSS:"); got != 204800 {
		t.Fatalf("VmRSS %d", got)
	}
	if got := statusKB(status, "VmSwap:"); got != 1024 {
		t.Fatalf("VmSwap %d", got)
	}
	if got := statusKB(status, "VmHWM:"); got != 0 {
		t.Fatalf("missing field %d", got)
	}
	if got := statusKB([]byte("VmRSS:\t12 kB\n"), "VmRSS:"); got != 12 {
		t.Fatalf("first line %d", got)
	}
	// A kernel thread has no Vm lines.
	if got := statusKB([]byte("Name:\tkworker\nState:\tI (idle)\n"), "VmRSS:"); got != 0 {
		t.Fatalf("kernel thread %d", got)
	}
}
