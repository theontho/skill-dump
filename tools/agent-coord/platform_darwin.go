//go:build darwin

package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// libSystem functions, bound without cgo.
var (
	libOnce          sync.Once
	libOK            bool
	procPidRusage    func(pid int32, flavor int32, buffer unsafe.Pointer) int32
	machTimebaseInfo func(info unsafe.Pointer) int32
	machHostSelf     func() uint32
	hostStatistics   func(host uint32, flavor int32, info unsafe.Pointer, count unsafe.Pointer) int32
	hostStatistics64 func(host uint32, flavor int32, info unsafe.Pointer, count unsafe.Pointer) int32
	hostPort         uint32
	timebase         = 1.0 // nanoseconds per mach absolute time unit
)

func loadLibSystem() bool {
	libOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		defer func() {
			if recover() != nil {
				libOK = false
			}
		}()
		purego.RegisterLibFunc(&procPidRusage, lib, "proc_pid_rusage")
		purego.RegisterLibFunc(&machTimebaseInfo, lib, "mach_timebase_info")
		purego.RegisterLibFunc(&machHostSelf, lib, "mach_host_self")
		purego.RegisterLibFunc(&hostStatistics, lib, "host_statistics")
		purego.RegisterLibFunc(&hostStatistics64, lib, "host_statistics64")
		var info struct{ numer, denom uint32 }
		if machTimebaseInfo(unsafe.Pointer(&info)) == 0 && info.denom != 0 {
			timebase = float64(info.numer) / float64(info.denom)
		}
		hostPort = machHostSelf()
		libOK = true
	})
	return libOK
}

// rusageInfoV0 is struct rusage_info_v0 (sys/resource.h).
type rusageInfoV0 struct {
	UUID             [16]uint8
	UserTime         uint64
	SystemTime       uint64
	PkgIdleWkups     uint64
	InterruptWkups   uint64
	Pageins          uint64
	WiredSize        uint64
	ResidentSize     uint64
	PhysFootprint    uint64
	ProcStartAbstime uint64
	ProcExitAbstime  uint64
}

func rusage(pid int) (*rusageInfoV0, bool) {
	if pid <= 0 || !loadLibSystem() {
		return nil, false
	}
	var info rusageInfoV0
	if procPidRusage(int32(pid), 0, unsafe.Pointer(&info)) != 0 {
		return nil, false
	}
	return &info, true
}

// kinfo is what the process table says about one process.
type kinfo struct {
	ppid   int
	start  int64 // microseconds since the epoch
	zombie bool
}

func kinfoOf(p *unix.KinfoProc) kinfo {
	return kinfo{ppid: int(p.Eproc.Ppid),
		start:  p.Proc.P_starttime.Sec*1_000_000 + int64(p.Proc.P_starttime.Usec),
		zombie: p.Proc.P_stat == 5} // SZOMB
}

func processTable() map[int]kinfo {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	table := make(map[int]kinfo, len(procs))
	for i := range procs {
		table[int(procs[i].Proc.P_pid)] = kinfoOf(&procs[i])
	}
	return table
}

func processInfo(pid int) (kinfo, bool) {
	if pid <= 0 {
		return kinfo{}, false
	}
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(p.Proc.P_pid) != pid {
		return kinfo{}, false
	}
	return kinfoOf(p), true
}

// processStart: watchers are Linux-only.
func processStart(pid int) string { return "" }

func signalProcess(pid int, start string, sig os.Signal, scope string) {}

func cpuSeconds(pid int, includeChildren bool) (float64, bool) {
	info, ok := rusage(pid)
	if !ok {
		return 0, false
	}
	return float64(info.UserTime+info.SystemTime) * timebase / 1e9, true
}

// footprint is the kernel's phys_footprint (Activity Monitor's Memory:
// resident, compressed and swapped dirty memory).
func footprint(pid int) int64 {
	if info, ok := rusage(pid); ok {
		if info.PhysFootprint > 0 {
			return int64(info.PhysFootprint)
		}
		return int64(info.ResidentSize)
	}
	return 0
}

func childrenMap(table map[int]kinfo) map[int][]int {
	children := map[int][]int{}
	for pid, k := range table {
		if pid != k.ppid {
			children[k.ppid] = append(children[k.ppid], pid)
		}
	}
	return children
}

func descendantsOf(pid int, children map[int][]int) []int {
	out := []int{}
	seen := map[int]bool{pid: true}
	stack := append([]int{}, children[pid]...)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		out = append(out, cur)
		stack = append(stack, children[cur]...)
	}
	return out
}

func treePIDs(pid int) []int {
	return append([]int{pid}, descendantsOf(pid, childrenMap(processTable()))...)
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
func treeCPUSeconds(pid int) (float64, bool) { return cpuSecondsPIDs(treePIDs(pid)) }

// cpuSecondsPIDs is treeCPUSeconds of a walked tree (root first).
func cpuSecondsPIDs(pids []int) (float64, bool) {
	root, ok := cpuSeconds(pids[0], true)
	if !ok {
		return 0, false
	}
	for _, child := range pids[1:] {
		if v, ok := cpuSeconds(child, true); ok {
			root += v
		}
	}
	return root, true
}

func scopeMemory(pid int) (int64, *int64, bool)          { return 0, nil, false }
func scopeMemoryPIDs(pids []int) (int64, *int64, bool)   { return 0, nil, false }
func cpuPressure() *float64                              { return nil }
func leaseCgroups(pid int, managed bool) map[string]bool { return map[string]bool{} }
func leaseCgroupsPIDs(pids []int, managed bool) map[string]bool {
	return map[string]bool{}
}
func cgroupStats(group string) map[string]int64 { return nil }
func newCommandGuard() CommandGuard             { return nil }
func measureVMs(sample float64) []VM            { return nil } // host-wide samples already count unleased VM load
func diskFreeStatfs(st *unix.Statfs_t) int64    { return int64(st.Bavail) * int64(st.Bsize) }
func diskFree(mount string) int64 {
	var st unix.Statfs_t
	if unix.Statfs(mount, &st) != nil {
		return 0
	}
	return diskFreeStatfs(&st)
}

// hostBusy is (busy, total) CPU seconds since boot, summed over all cores
// (HOST_CPU_LOAD_INFO ticks: user, system, idle, nice).
func hostBusy() (float64, float64) {
	if !loadLibSystem() {
		return 0, 0
	}
	var ticks [4]uint32
	count := uint32(4)
	if hostStatistics(hostPort, 3, unsafe.Pointer(&ticks), unsafe.Pointer(&count)) != 0 {
		return 0, 0
	}
	total := float64(ticks[0]) + float64(ticks[1]) + float64(ticks[2]) + float64(ticks[3])
	return (total - float64(ticks[2])) / 100, total / 100
}

func memTotal() int64 {
	v, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		panic("no hw.memsize")
	}
	return int64(v)
}

// memAvailable is psutil's macOS figure: free plus inactive pages.
func memAvailable() int64 {
	if !loadLibSystem() {
		return 0
	}
	var stats [38]uint32 // vm_statistics64, HOST_VM_INFO64_COUNT natural_t's
	count := uint32(len(stats))
	if hostStatistics64(hostPort, 4, unsafe.Pointer(&stats), unsafe.Pointer(&count)) != 0 {
		return 0
	}
	return (int64(stats[0]) + int64(stats[2])) * int64(os.Getpagesize())
}

func loadAverage() []float64 {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(raw) < 24 {
		return nil
	}
	scale := float64(binary.LittleEndian.Uint64(raw[16:24]))
	if scale == 0 {
		return nil
	}
	out := make([]float64, 3)
	for i := range out {
		out[i] = float64(binary.LittleEndian.Uint32(raw[i*4:])) / scale
	}
	return out
}

// isMount is os.path.ismount: a different device than the parent, or the
// same inode (the root).
func isMount(path string) bool {
	var st, parent unix.Stat_t
	if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false
	}
	if unix.Lstat(filepath.Join(path, ".."), &parent) != nil {
		return false
	}
	return st.Dev != parent.Dev || st.Ino == parent.Ino
}

func mountOf(path string) string {
	full := realpath(expandUser(path))
	for {
		if _, err := os.Stat(full); err == nil || filepath.Dir(full) == full {
			break
		}
		full = filepath.Dir(full)
	}
	for p := full; ; p = filepath.Dir(p) {
		if isMount(p) || filepath.Dir(p) == p {
			return p
		}
	}
}

func fsstat() []unix.Statfs_t {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil || n <= 0 {
		return nil
	}
	buf := make([]unix.Statfs_t, n)
	n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT)
	if err != nil {
		return nil
	}
	return buf[:n]
}

func cString(b []byte) string {
	if i := strings.IndexByte(string(b), 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}

func archiveMounts() []string {
	mounts := []string{}
	for _, p := range strings.Split(os.Getenv("AGENT_COORD_ARCHIVE"), string(os.PathListSeparator)) {
		if p != "" {
			mounts = append(mounts, p)
		}
	}
	for _, st := range fsstat() {
		if cString(st.Fstypename[:]) == "zfs" {
			mounts = append(mounts, cString(st.Mntonname[:]))
		}
	}
	return mounts
}

// ---------------------------------------------------------------- sampled caps

var darwinCapsPeriod = 1.0

type procKey struct {
	pid   int
	start int64
}

// darwinCaps applies LeaseCaps to a running macOS process tree from a
// goroutine of the run client. Processes stay tracked after they reparent
// (a daemonizing child), keyed by PID and start time so a reused PID is not
// signalled.
type darwinCaps struct {
	root    int
	caps    *LeaseCaps
	notify  func(kind, text string)
	procs   map[procKey]bool
	stopped bool
	why     string
	mu      sync.Mutex
	done    chan struct{}
	exited  chan struct{}
	once    sync.Once
	epoch   time.Time
}

func startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps {
	// Never cap launchd's tree (every process) or the client itself: the
	// caps would stop or terminate everything the user runs.
	if !DarwinCaps || root <= 1 || root == os.Getpid() {
		return nil
	}
	return startDarwinCaps(root, cores, mem, notify)
}

func startDarwinCaps(root int, cores float64, mem int64, notify func(kind, text string)) *darwinCaps {
	if notify == nil {
		notify = func(string, string) {}
	}
	c := &darwinCaps{root: root, caps: newLeaseCaps(cores, mem, 0), notify: notify,
		procs: map[procKey]bool{}, done: make(chan struct{}), exited: make(chan struct{}), epoch: time.Now()}
	go c.loop()
	return c
}

func (c *darwinCaps) Why() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.why
}

func (c *darwinCaps) Peak() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps.Peak
}

func (c *darwinCaps) Close() {
	c.once.Do(func() { close(c.done) })
	select {
	case <-c.exited:
	case <-time.After(5 * time.Second):
	}
	c.Resume()
}

// Resume continues every stopped process (before forwarding a signal, and
// at the end) so none is left stopped.
func (c *darwinCaps) Resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.caps.Duty = 1.0
	if c.stopped {
		c.signal(syscall.SIGCONT)
		c.stopped = false
	}
}

// signal sends sig to every tracked process still started at the time it
// was found (never a reused PID).
func (c *darwinCaps) signal(sig syscall.Signal) {
	for key := range c.procs {
		if key.pid <= 1 || key.pid == os.Getpid() {
			continue // never launchd or this client, whatever was tracked
		}
		if k, ok := processInfo(key.pid); ok && k.start == key.start {
			_ = syscall.Kill(key.pid, sig)
		}
	}
}

func (c *darwinCaps) collect() map[any]ProcSample {
	table := processTable()
	children := childrenMap(table)
	var roots []procKey
	if k, ok := table[c.root]; ok && c.root > 1 {
		roots = append(roots, procKey{c.root, k.start})
	}
	for key := range c.procs {
		if k, ok := table[key.pid]; ok && k.start == key.start {
			roots = append(roots, key)
		}
	}
	found := map[procKey]bool{}
	for _, top := range roots {
		found[top] = true
		for _, pid := range descendantsOf(top.pid, children) {
			found[procKey{pid, table[pid].start}] = true
		}
	}
	sample := map[any]ProcSample{}
	procs := map[procKey]bool{}
	for key := range found {
		if key.pid <= 1 || key.pid == os.Getpid() || table[key.pid].zombie {
			continue
		}
		info, ok := rusage(key.pid)
		if !ok {
			continue // exited since the listing
		}
		mem := int64(info.PhysFootprint)
		if mem == 0 {
			mem = int64(info.ResidentSize)
		}
		sample[key] = ProcSample{CPU: float64(info.UserTime+info.SystemTime) * timebase / 1e9, Mem: mem}
		procs[key] = true
	}
	c.procs = procs
	return sample
}

// wait sleeps up to seconds; true once closed.
func (c *darwinCaps) wait(seconds float64) bool {
	select {
	case <-c.done:
		return true
	case <-time.After(time.Duration(seconds * float64(time.Second))):
		return false
	}
}

func (c *darwinCaps) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *darwinCaps) loop() {
	defer close(c.exited)
	for !c.closed() {
		c.mu.Lock()
		actions := c.caps.Step(time.Since(c.epoch).Seconds(), c.collect())
		for _, a := range actions {
			switch a.Kind {
			case "term":
				c.why = "memory-cap"
				c.signal(syscall.SIGTERM)
				c.signal(syscall.SIGCONT)
				c.stopped = false
			case "kill":
				c.signal(syscall.SIGKILL)
			}
		}
		duty := c.caps.Duty
		if duty < 1.0 && c.stopped {
			c.signal(syscall.SIGCONT)
			c.stopped = false
		}
		c.mu.Unlock()
		for _, a := range actions {
			func() {
				defer func() { _ = recover() }() // a lost notice must not stop the caps
				c.notify(a.Kind, a.Text)
			}()
		}
		if duty >= 1.0 {
			c.wait(darwinCapsPeriod)
			continue
		}
		if c.wait(darwinCapsPeriod * duty) {
			return
		}
		c.mu.Lock()
		if c.caps.Duty < 1.0 && !c.closed() {
			c.signal(syscall.SIGSTOP)
			c.stopped = true
		}
		c.mu.Unlock()
		c.wait(darwinCapsPeriod * (1.0 - duty))
	}
}
