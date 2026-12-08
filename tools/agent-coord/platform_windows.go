//go:build windows

package main

// The same measurements from the Win32 API instead of /proc.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	win "golang.org/x/sys/windows"
)

const oNonblock = 0

// notifySignal: Windows has no SIGUSR1 (and no resizable scopes).
var notifySignal os.Signal

var (
	kernel32                 = win.NewLazySystemDLL("kernel32.dll")
	ntdll                    = win.NewLazySystemDLL("ntdll.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procNtResumeProcess      = ntdll.NewProc("NtResumeProcess")
)

const (
	synchronize    = 0x00100000
	queryLimited   = 0x1000
	waitTimeout    = 0x102
	ticksPerSecond = 10_000_000 // FILETIME units (100 ns) per second
)

func openProcess(pid int, access uint32) (win.Handle, error) {
	if pid <= 0 {
		return 0, errors.New("no pid")
	}
	return win.OpenProcess(access, false, uint32(pid))
}

func alive(pid int) bool {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return pid > 0 && errors.Is(err, win.ERROR_ACCESS_DENIED)
	}
	defer win.CloseHandle(h)
	ev, _ := win.WaitForSingleObject(h, 0)
	return ev == waitTimeout
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memoryStatus() memoryStatusEx {
	status := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&status))); r == 0 {
		panic(fmt.Sprintf("GlobalMemoryStatusEx: %v", err))
	}
	return status
}

func memTotal() int64     { return int64(memoryStatus().TotalPhys) }
func memAvailable() int64 { return int64(memoryStatus().AvailPhys) }

func filetime(ft win.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

// processTimes is (creation time, CPU seconds) of a running pid.
func processTimes(pid int) (uint64, float64, bool) {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return 0, 0, false
	}
	defer win.CloseHandle(h)
	if ev, _ := win.WaitForSingleObject(h, 0); ev != waitTimeout {
		return 0, 0, false
	}
	var created, exited, kernel, user win.Filetime
	if win.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return 0, 0, false
	}
	return filetime(created), float64(filetime(kernel)+filetime(user)) / ticksPerSecond, true
}

func cpuSeconds(pid int, includeChildren bool) (float64, bool) {
	if includeChildren {
		tree := windowsTree(pid)
		if len(tree) == 0 {
			return 0, false
		}
		total := 0.0
		for _, n := range tree {
			total += n.cpu
		}
		return total, true
	}
	_, cpu, ok := processTimes(pid)
	return cpu, ok
}

type processMemoryCountersEx struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

// footprint is the working set or private commit, whichever is larger: what
// the process needs in RAM (the counterpart of VmRSS + VmSwap).
func footprint(pid int) int64 {
	h, err := openProcess(pid, synchronize|queryLimited)
	if err != nil {
		return 0
	}
	defer win.CloseHandle(h)
	if ev, _ := win.WaitForSingleObject(h, 0); ev != waitTimeout {
		return 0
	}
	c := processMemoryCountersEx{CB: uint32(unsafe.Sizeof(processMemoryCountersEx{}))}
	if r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.CB)); r == 0 {
		return 0
	}
	return int64(max(c.WorkingSetSize, c.PrivateUsage))
}

type winProcess struct {
	pid, parent int
	exe         string
}

func processes() []winProcess {
	snap, err := win.CreateToolhelp32Snapshot(win.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer win.CloseHandle(snap)
	var out []winProcess
	entry := win.ProcessEntry32{Size: uint32(unsafe.Sizeof(win.ProcessEntry32{}))}
	for err = win.Process32First(snap, &entry); err == nil; err = win.Process32Next(snap, &entry) {
		out = append(out, winProcess{int(entry.ProcessID), int(entry.ParentProcessID),
			win.UTF16ToString(entry.ExeFile[:])})
	}
	return out
}

type treeNode struct {
	pid int
	cpu float64
}

// windowsTree lists live (pid, CPU seconds) pairs rooted at pid.
func windowsTree(pid int) []treeNode {
	created, cpu, ok := processTimes(pid)
	if !ok {
		return nil
	}
	children := map[int][]int{}
	for _, p := range processes() {
		if p.pid != p.parent {
			children[p.parent] = append(children[p.parent], p.pid)
		}
	}
	type item struct {
		pid     int
		created uint64
		cpu     float64
	}
	seen := map[int]bool{}
	stack := []item{{pid, created, cpu}}
	var out []treeNode
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur.pid] {
			continue
		}
		seen[cur.pid] = true
		out = append(out, treeNode{cur.pid, cur.cpu})
		for _, child := range children[cur.pid] {
			// A recycled parent PID must not adopt an older process.
			if c, cpu, ok := processTimes(child); ok && c >= cur.created {
				stack = append(stack, item{child, c, cpu})
			}
		}
	}
	return out
}

func treePIDs(pid int) []int {
	out := []int{}
	for _, n := range windowsTree(pid) {
		out = append(out, n.pid)
	}
	if len(out) == 0 {
		out = append(out, pid)
	}
	return out
}

func treeFootprint(pid int) int64 { return footprintPIDs(treePIDs(pid)) }

// footprintPIDs is the memory footprint of pids (a walked tree).
func footprintPIDs(pids []int) int64 {
	var total int64
	for _, p := range pids {
		total += footprint(p)
	}
	return total
}

// treeCPUSeconds is the CPU time of the live process tree; reaped children
// are unavailable.
func treeCPUSeconds(pid int) (float64, bool) { return cpuSeconds(pid, true) }

// cpuSecondsPIDs is treeCPUSeconds of a walked tree (root first).
func cpuSecondsPIDs(pids []int) (float64, bool) { return cpuSeconds(pids[0], true) }

func hostBusy() (float64, float64) {
	var idle, kernel, user win.Filetime
	r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r == 0 {
		return 0, 0
	}
	total := float64(filetime(kernel) + filetime(user)) // kernel time includes idle time
	return (total - float64(filetime(idle))) / ticksPerSecond, total / ticksPerSecond
}

// measureVMs finds running QEMU guests and WSL2/Hyper-V worker processes
// (vmmem).
func measureVMs(sample float64) []VM {
	var guests []VM
	for _, p := range processes() {
		name := strings.ToLower(p.exe)
		switch {
		case strings.HasPrefix(name, "qemu-system"):
			guests = append(guests, VM{PID: p.pid, Name: strings.TrimSuffix(p.exe, filepath.Ext(p.exe))})
		case name == "vmmem" || name == "vmmem.exe" || name == "vmmemwsl" || name == "vmmemwsl.exe":
			kind := "hyper-v"
			if strings.Contains(name, "wsl") {
				kind = "wsl"
			}
			guests = append(guests, VM{PID: p.pid, Name: kind})
		}
	}
	if len(guests) == 0 {
		return []VM{}
	}
	before := make([]*float64, len(guests))
	for i, g := range guests {
		if v, ok := cpuSeconds(g.PID, false); ok {
			before[i] = &v
		}
	}
	time.Sleep(time.Duration(sample * float64(time.Second)))
	out := []VM{}
	for i := range guests {
		if after, ok := cpuSeconds(guests[i].PID, false); ok && before[i] != nil {
			guests[i].Cores = round((after-*before[i])/sample, 1)
		}
		guests[i].Mem = footprint(guests[i].PID)
		// Worker processes this user may not open measure as nothing: leave
		// them to the available-memory check instead of listing zeros.
		if guests[i].Mem != 0 || guests[i].Cores != 0 {
			out = append(out, guests[i])
		}
	}
	return out
}

func processStart(pid int) string                                      { return "" }
func signalProcess(pid int, start string, sig os.Signal, scope string) {}
func unitPID(name string) int                                          { return 0 }
func scopeMemory(pid int) (int64, *int64, bool)                        { return 0, nil, false }
func scopeMemoryPIDs(pids []int) (int64, *int64, bool)                 { return 0, nil, false }
func cpuPressure() *float64                                            { return nil }
func leaseCgroups(pid int, managed bool) map[string]bool               { return map[string]bool{} }
func leaseCgroupsPIDs(pids []int, managed bool) map[string]bool        { return map[string]bool{} }
func cgroupStats(group string) map[string]int64                        { return nil }
func loadAverage() []float64                                           { return nil }
func noCoreDumps()                                                     {}
func newCommandGuard() CommandGuard                                    { return nil }
func startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps {
	return nil
}

func ownedDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func allocated(info os.FileInfo) int64 { return info.Size() }

func mountOf(path string) string {
	full := realpath(expandUser(path))
	for {
		if _, err := os.Stat(full); err == nil || filepath.Dir(full) == full {
			break
		}
		full = filepath.Dir(full)
	}
	name, err := win.UTF16PtrFromString(full)
	if err == nil {
		buf := make([]uint16, 1024)
		if win.GetVolumePathName(name, &buf[0], uint32(len(buf))) == nil {
			return win.UTF16ToString(buf)
		}
	}
	if vol := filepath.VolumeName(full); vol != "" {
		return vol + `\`
	}
	return full
}

// diskFree is the space free to this user, like f_bavail.
func diskFree(mount string) int64 {
	name, err := win.UTF16PtrFromString(mount)
	if err != nil {
		return 0
	}
	var free, total, totalFree uint64
	if win.GetDiskFreeSpaceEx(name, &free, &total, &totalFree) != nil {
		return 0
	}
	return int64(free)
}

// archiveMounts: Windows has no /proc/mounts; AGENT_COORD_ARCHIVE lists them.
func archiveMounts() []string {
	mounts := []string{}
	for _, p := range strings.Split(os.Getenv("AGENT_COORD_ARCHIVE"), string(os.PathListSeparator)) {
		if p != "" {
			mounts = append(mounts, realpath(expandUser(p)))
		}
	}
	return mounts
}

type jobCPURateControl struct {
	ControlFlags uint32
	CPURate      uint32
}

// jobFor makes a job object capping its processes at cores (hard CPU rate
// cap) and mem (job commit limit) at idle priority, killed when the last
// handle (this client's) closes: the counterpart of the systemd scope.
func jobFor(cores float64, mem int64) (win.Handle, error) {
	job, err := win.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits win.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = win.JOB_OBJECT_LIMIT_PRIORITY_CLASS |
		win.JOB_OBJECT_LIMIT_JOB_MEMORY | win.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	limits.BasicLimitInformation.PriorityClass = win.IDLE_PRIORITY_CLASS // ~ nice 19
	limits.JobMemoryLimit = uintptr(max(mem, 16*MiB))
	if _, err := win.SetInformationJobObject(job, win.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		win.CloseHandle(job)
		return 0, err
	}
	total := float64(runtime.NumCPU())
	if cores < total {
		rate := jobCPURateControl{ControlFlags: 0x1 | 0x4, // ENABLE | HARD_CAP
			CPURate: uint32(min(max(int(cores/total*10000), 1), 10000))}
		if _, err := win.SetInformationJobObject(job, win.JobObjectCpuRateControlInformation,
			uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate))); err != nil {
			fmt.Fprintf(os.Stderr, "agent-coord: no CPU rate cap (%v)\n", err)
		}
	}
	return job, nil
}

// lookPath resolves cmd[0] through PATH and PATHEXT (.cmd, .bat ...) of
// env, as a shell would: CreateProcess finds only .exe itself.
func lookPath(name string, env []string) string {
	path := ""
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			path = v
		}
	}
	if strings.ContainsAny(name, `\/:`) {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
		return name
	}
	saved, had := os.LookupEnv("PATH")
	if path != "" {
		os.Setenv("PATH", path)
		defer func() {
			if had {
				os.Setenv("PATH", saved)
			} else {
				os.Unsetenv("PATH")
			}
		}()
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

// spawnLimited starts cmd in a job object capped at cores and mem; the
// returned cleanup closes the job handle (killing what is left in the job),
// so the caller keeps it until the child exits.
func spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error) {
	argv := append([]string{lookPath(cmd[0], env)}, cmd[1:]...)
	start := func(flags uint32) (*os.Process, error) {
		c := exec.Command(argv[0], argv[1:]...)
		c.Env = env
		c.Stdin = os.Stdin
		c.Stdout = stdio(opts.Stdout, os.Stdout)
		c.Stderr = stdio(opts.Stderr, os.Stderr)
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		if err := c.Start(); err != nil {
			return nil, err
		}
		return c.Process, nil
	}
	job, err := jobFor(cores, mem)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-coord: no job object (%v); running uncapped at low priority\n", err)
		proc, err := start(win.IDLE_PRIORITY_CLASS)
		return proc, func() {}, err
	}
	cleanup := func() { win.CloseHandle(job) }
	// Start suspended, so nothing the command starts escapes the job.
	proc, err := start(win.CREATE_SUSPENDED)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	h, err := win.OpenProcess(win.PROCESS_SET_QUOTA|win.PROCESS_TERMINATE|0x0800, /* SUSPEND_RESUME */
		false, uint32(proc.Pid))
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-coord: not capped (%v)\n", err)
		return proc, cleanup, nil
	}
	defer win.CloseHandle(h)
	if err := win.AssignProcessToJobObject(job, h); err != nil {
		fmt.Fprintf(os.Stderr, "agent-coord: not capped (%v)\n", err)
	}
	procNtResumeProcess.Call(uintptr(h))
	return proc, cleanup, nil
}

// spawnBackground starts cmd detached from this console and, where the job
// allows it, from the calling job (an agent's shell).
func spawnBackground(cmd []string, cwd string, log *os.File) error {
	// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	flags := uint32(0x00000008 | 0x00000200 | 0x08000000)
	var err error
	for _, breakaway := range []uint32{0x01000000, 0} { // CREATE_BREAKAWAY_FROM_JOB, if allowed
		c := exec.Command(cmd[0], cmd[1:]...)
		c.Dir = cwd
		c.Stdout, c.Stderr = log, log
		c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags | breakaway}
		if err = c.Start(); err == nil {
			return c.Process.Release()
		}
	}
	return err
}
