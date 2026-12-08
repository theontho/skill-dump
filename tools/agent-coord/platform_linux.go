//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// procRoot is /proc (tests point it at a fake tree).
var procRoot = "/proc"

var (
	clkTckOnce sync.Once
	clkTck     = 100.0
)

func clockTicks() float64 {
	clkTckOnce.Do(func() {
		out, err := runOutput(2*time.Second, "", "getconf", "CLK_TCK")
		if err == nil {
			if v, err := strconv.ParseFloat(strings.TrimSpace(out), 64); err == nil && v > 0 {
				clkTck = v
			}
		}
	})
	return clkTck
}

func procPath(pid int, name string) string {
	return filepath.Join(procRoot, strconv.Itoa(pid), name)
}

// statFields are the fields of /proc/PID/stat after the command name:
// [0] is the state, [1] the parent, [2] the process group, [19] the start
// time and [21] the resident pages.
func statFields(pid int) ([]string, bool) {
	path := procPath(pid, "stat")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		data, err = os.ReadFile(path) // a transient failure (seen under load, #74): once more
	}
	if err != nil {
		return nil, false
	}
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return nil, false
	}
	return strings.Fields(string(data[i+1:])), true
}

// processStart is the Linux process identity (start time), "" for exited
// but unreaped processes.
func processStart(pid int) string {
	if pid <= 1 {
		return ""
	}
	fields, ok := statFields(pid)
	if !ok || len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return ""
	}
	return fields[19]
}

// Hooks for tests.
var (
	pidfdOpen       = func(pid int) (int, error) { return unix.PidfdOpen(pid, 0) }
	pidfdSendSignal = func(fd int, sig syscall.Signal) error { return unix.PidfdSendSignal(fd, sig, nil, 0) }
	killProcess     = syscall.Kill
)

// signalProcess signals pid if it is still the process started at start
// (and, with a scope, still inside that agent scope). A pidfd pins the
// process so PID reuse between the check and the signal cannot hit
// another job.
func signalProcess(pid int, start string, sig os.Signal, scope string) {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return
	}
	fd, err := pidfdOpen(pid)
	if err != nil {
		fd = -1
	} else {
		defer unix.Close(fd)
	}
	if processStart(pid) != start || (scope != "" && !inAgentScope(cgroupOf(pid), scope)) {
		return
	}
	if checkSignal(pid, start) != nil {
		return
	}
	if fd < 0 {
		_ = killProcess(pid, s)
	} else {
		_ = pidfdSendSignal(fd, s)
	}
}

func cpuSeconds(pid int, includeChildren bool) (float64, bool) {
	fields, ok := statFields(pid)
	if !ok || len(fields) < 15 {
		return 0, false
	}
	end := 13
	if includeChildren {
		end = 15
	}
	total := 0.0
	for _, f := range fields[11:end] {
		v, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return 0, false
		}
		total += float64(v)
	}
	return total / clockTicks(), true
}

// footprint is resident plus swapped-out memory: what the process needs
// back in RAM.
func footprint(pid int) int64 {
	data, err := os.ReadFile(procPath(pid, "status"))
	if err != nil {
		return 0
	}
	return statusKB(data, "VmRSS:")*1024 + statusKB(data, "VmSwap:")*1024
}

// statusKB is the kB value of a /proc/PID/status field such as "VmRSS:", or
// 0. It scans the bytes rather than splitting them (this runs for every
// leased process on every tick).
func statusKB(data []byte, key string) int64 {
	i := bytes.Index(data, []byte("\n"+key))
	if i < 0 {
		if !bytes.HasPrefix(data, []byte(key)) {
			return 0
		}
		i = -1
	}
	var v int64
	digits := false
	for _, b := range data[i+1+len(key):] {
		switch {
		case b >= '0' && b <= '9':
			v = v*10 + int64(b-'0')
			digits = true
		case b == ' ' || b == '\t':
			if digits {
				return v
			}
		default:
			return v
		}
	}
	return v
}

func treePIDs(pid int) []int {
	seen := map[int]bool{}
	stack := []int{pid}
	out := []int{}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		out = append(out, cur)
		tasks, err := os.ReadDir(procPath(cur, "task"))
		if err != nil {
			continue // exited, or no children file: counts as what was read so far
		}
		for _, task := range tasks {
			data, err := os.ReadFile(filepath.Join(procPath(cur, "task"), task.Name(), "children"))
			if err != nil {
				break
			}
			for _, f := range strings.Fields(string(data)) {
				if child, err := strconv.Atoi(f); err == nil {
					stack = append(stack, child)
				}
			}
		}
	}
	return out
}

func treeFootprint(pid int) int64 { return footprintPIDs(treePIDs(pid)) }

// footprintPIDs is the resident plus swapped memory of pids (a walked tree).
func footprintPIDs(pids []int) int64 {
	var total int64
	for _, p := range pids {
		total += footprint(p)
	}
	return total
}

// treeCPUSeconds is the CPU time of the live process tree, plus reaped
// children.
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

func cgroupOf(pid int) string {
	data, err := os.ReadFile(procPath(pid, "cgroup"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			return line[3:]
		}
	}
	return ""
}

func cgroupInt(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(f[0], 10, 64)
	return v, err == nil
}

func cgroupPath(group string) string {
	return filepath.Join(CgroupRoot, strings.TrimLeft(group, "/"))
}

func inAgentScope(group, scope string) bool {
	if group == "" || !(group == scope || strings.HasPrefix(group, scope+"/")) {
		return false
	}
	for _, part := range strings.Split(group[len(scope):], "/") {
		if strings.HasPrefix(part, ScopePrefix) && strings.HasSuffix(part, ".scope") {
			return false
		}
	}
	return true
}

func isRunScope(group string) bool {
	return group != "" && strings.HasPrefix(filepath.Base(group), ScopePrefix) && strings.HasSuffix(group, ".scope")
}

// scopeMemory is (in use, kernel peak) of the agent-coord run scopes
// (cgroups v2) holding pid's process tree; ok is false when there are none
// (hold, no systemd).
//
// In use is what reclaim cannot take back: memory.current less reclaimable
// page cache and slab (as MemAvailable counts them as available), plus
// swap. The kernel peak (memory.peak) includes page cache, so it is an
// upper bound.
func scopeMemory(pid int) (int64, *int64, bool) { return scopeMemoryPIDs(treePIDs(pid)) }

// scopeMemoryPIDs is scopeMemory of a walked tree.
func scopeMemoryPIDs(pids []int) (int64, *int64, bool) {
	groups := map[string]bool{}
	for _, p := range pids {
		if g := cgroupOf(p); isRunScope(g) {
			groups[g] = true
		}
	}
	var use int64
	var peak *int64
	found := false
	for group := range groups {
		base := cgroupPath(group)
		current, ok := cgroupInt(filepath.Join(base, "memory.current"))
		if !ok {
			continue
		}
		found = true
		stat := map[string]int64{}
		if data, err := os.ReadFile(filepath.Join(base, "memory.stat")); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				key, value, _ := strings.Cut(line, " ")
				v, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					break
				}
				stat[key] = v
			}
		}
		cache := max(0, stat["file"]-stat["shmem"]) + stat["slab_reclaimable"]
		swap, _ := cgroupInt(filepath.Join(base, "memory.swap.current"))
		use += max(0, current-cache) + swap
		if high, ok := cgroupInt(filepath.Join(base, "memory.peak")); ok {
			if peak == nil {
				peak = ptr(int64(0))
			}
			*peak += high
		}
	}
	return use, peak, found
}

// cpuPressure is the host CPU pressure: the "some" avg10 percentage, or nil
// without PSI.
func cpuPressure() *float64 { return cpuPressureAt(filepath.Join(procRoot, "pressure", "cpu")) }

func cpuPressureAt(path string) *float64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		for _, f := range strings.Fields(line)[1:] {
			if k, v, ok := strings.Cut(f, "="); ok && k == "avg10" {
				if x, err := strconv.ParseFloat(v, 64); err == nil {
					return &x
				}
				return nil
			}
		}
		return nil
	}
	return nil
}

// leaseCgroups are the cgroups (v2, paths below the cgroup root) a lease's
// job runs in: the agent-coord run scopes in pid's process tree, and for a
// detached run (managed) the service the runner itself is in.
func leaseCgroups(pid int, managed bool) map[string]bool {
	if pid <= 0 {
		return map[string]bool{}
	}
	return leaseCgroupsPIDs(treePIDs(pid), managed)
}

// leaseCgroupsPIDs is leaseCgroups of a walked tree (root first).
func leaseCgroupsPIDs(pids []int, managed bool) map[string]bool {
	groups := map[string]bool{}
	if managed {
		if own := cgroupOf(pids[0]); own != "" && strings.HasSuffix(own, ".service") {
			groups[own] = true
		}
	}
	for _, p := range pids {
		if g := cgroupOf(p); isRunScope(g) {
			groups[g] = true
		}
	}
	return groups
}

// pressureTotals are the ("some", "full") stall totals in microseconds from a
// *.pressure file.
func pressureTotals(path string) (int64, int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	totals := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return 0, 0, false
		}
		found := false
		for _, f := range fields[1:] {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				return 0, 0, false
			}
			if k == "total" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					return 0, 0, false
				}
				totals[fields[0]] = n
				found = true
			}
		}
		if !found {
			return 0, 0, false
		}
	}
	return totals["some"], totals["full"], true
}

// cgroupStats are the cumulative counters of one cgroup v2 group, or nil
// once it is gone: CPU usage (us), memory.peak, OOM events, IO bytes and
// pressure stall totals (us).
func cgroupStats(group string) map[string]int64 {
	base := cgroupPath(group)
	data, err := os.ReadFile(filepath.Join(base, "cpu.stat"))
	if err != nil {
		return nil
	}
	out := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, " ")
		if key == "usage_usec" || key == "user_usec" || key == "system_usec" {
			v, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil
			}
			out[key] = v
		}
	}
	if peak, ok := cgroupInt(filepath.Join(base, "memory.peak")); ok {
		out["memory_peak"] = peak
	}
	if data, err := os.ReadFile(filepath.Join(base, "memory.events")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			key, value, _ := strings.Cut(line, " ")
			if key == "oom" || key == "oom_kill" {
				v, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					break
				}
				out[key] = v
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(base, "io.stat")); err == nil {
		var rbytes, wbytes int64
		ok := true
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			for _, f := range fields[1:] {
				k, v, has := strings.Cut(f, "=")
				if !has || (k != "rbytes" && k != "wbytes") {
					continue
				}
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					ok = false
					break
				}
				if k == "rbytes" {
					rbytes += n
				} else {
					wbytes += n
				}
			}
		}
		if ok {
			out["rbytes"], out["wbytes"] = rbytes, wbytes
		}
	}
	for _, resource := range []string{"cpu", "memory", "io"} {
		if some, full, ok := pressureTotals(filepath.Join(base, resource+".pressure")); ok {
			out[resource+"_some"], out[resource+"_full"] = some, full
		}
	}
	return out
}

// hostBusy is (busy, total) CPU seconds since boot, summed over all cores.
func hostBusy() (float64, float64) {
	data, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return 0, 0
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 {
		return 0, 0
	}
	vals := make([]float64, 8)
	var sum float64
	for i := 0; i < 8; i++ {
		v, _ := strconv.ParseFloat(fields[i+1], 64)
		vals[i] = v
		sum += v
	}
	idle := vals[3] + vals[4] // idle + iowait
	tick := clockTicks()
	return (sum - idle) / tick, sum / tick
}

func meminfo(key string) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, key+":") {
			if f := strings.Fields(line); len(f) > 1 {
				v, err := strconv.ParseInt(f[1], 10, 64)
				return v * 1024, err == nil
			}
		}
	}
	return 0, false
}

func memTotal() int64 {
	v, ok := meminfo("MemTotal")
	if !ok {
		panic("no MemTotal in /proc/meminfo")
	}
	return v
}

func memAvailable() int64 {
	v, _ := meminfo("MemAvailable")
	return v
}

// VMScanEvery is how often measureVMs looks through every process for new
// QEMU guests (reading each command line). Known guests are measured every
// call; until a new guest is found its load counts as unleased host load.
var VMScanEvery = 30 * time.Second

var vmScan struct {
	sync.Mutex
	at     time.Time
	guests []VM     // pid and name
	starts []string // processStart of each, to notice an exit or pid reuse
}

// measureVMs finds running QEMU guests: pid, name, cores in use over sample
// seconds, and memory (resident plus swapped out).
func measureVMs(sample float64) []VM {
	vmScan.Lock()
	fresh := !vmScan.at.IsZero() && time.Since(vmScan.at) < VMScanEvery
	for i, g := range vmScan.guests {
		if fresh && processStart(g.PID) != vmScan.starts[i] {
			fresh = false
		}
	}
	var guests []VM
	if fresh {
		guests = append(guests, vmScan.guests...)
	} else {
		guests = findVMs()
		vmScan.at, vmScan.guests, vmScan.starts = time.Now(), guests, nil
		for _, g := range guests {
			vmScan.starts = append(vmScan.starts, processStart(g.PID))
		}
		guests = append([]VM(nil), guests...)
	}
	vmScan.Unlock()
	if len(guests) == 0 {
		return []VM{}
	}
	return measureGuests(guests, sample)
}

// findVMs lists the QEMU guests among all processes: pid and name.
func findVMs() []VM {
	entries, _ := os.ReadDir(procRoot)
	var guests []VM
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(procPath(pid, "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(data), "\x00")
		if !strings.HasPrefix(filepath.Base(args[0]), "qemu-system") || args[0] == "" {
			continue
		}
		name := ""
		for i, a := range args[:len(args)-1] {
			if a == "-name" {
				name = args[i+1]
				break
			}
		}
		name, _, _ = strings.Cut(name, ",")
		guests = append(guests, VM{PID: pid, Name: name})
	}
	return guests
}

// measureGuests fills in the cores each guest used over sample seconds and
// its memory.
func measureGuests(guests []VM, sample float64) []VM {
	before := make([]*float64, len(guests))
	for i, g := range guests {
		if v, ok := cpuSeconds(g.PID, false); ok {
			before[i] = &v
		}
	}
	time.Sleep(time.Duration(sample * float64(time.Second)))
	for i := range guests {
		after, ok := cpuSeconds(guests[i].PID, false)
		if ok && before[i] != nil {
			guests[i].Cores = round((after-*before[i])/sample, 1)
		}
		guests[i].Mem = footprint(guests[i].PID)
	}
	return guests
}

func loadAverage() []float64 {
	data, err := os.ReadFile(filepath.Join(procRoot, "loadavg"))
	if err != nil {
		return nil
	}
	f := strings.Fields(string(data))
	if len(f) < 3 {
		return nil
	}
	out := make([]float64, 3)
	for i := range out {
		out[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return out
}

func unescapeMount(field string) string { return strings.ReplaceAll(field, `\040`, " ") }

// mountOf is the mount point holding path (or the nearest existing parent).
func mountOf(path string) string {
	full := realpath(expandUser(path))
	for {
		if _, err := os.Stat(full); err == nil || filepath.Dir(full) == full {
			break
		}
		full = filepath.Dir(full)
	}
	data, err := os.ReadFile(filepath.Join(procRoot, "mounts"))
	if err != nil {
		return "/"
	}
	best := "/"
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		point := unescapeMount(fields[1])
		if (full == point || strings.HasPrefix(full, strings.TrimRight(point, "/")+"/")) && len(point) > len(best) {
			best = point
		}
	}
	return best
}

func diskFree(mount string) int64 {
	var st unix.Statfs_t
	if err := unix.Statfs(mount, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * st.Frsize
}

// archiveMounts are the mount points of the HDD archive pools (ZFS):
// reference archives only; active work belongs on the SSDs.
// AGENT_COORD_ARCHIVE (paths separated by the list separator) adds more.
func archiveMounts() []string {
	mounts := envArchive()
	data, err := os.ReadFile(filepath.Join(procRoot, "mounts"))
	if err != nil {
		return mounts
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 2 && fields[2] == "zfs" {
			mounts = append(mounts, unescapeMount(fields[1]))
		}
	}
	return mounts
}

func envArchive() []string {
	mounts := []string{}
	for _, p := range strings.Split(os.Getenv("AGENT_COORD_ARCHIVE"), string(os.PathListSeparator)) {
		if p != "" {
			mounts = append(mounts, p)
		}
	}
	return mounts
}

// ---------------------------------------------------------------- command memory guard

type agentProcess struct {
	parent, group int
	start         string
	rss           int64
}

// agentScopes are the agent CLI scopes (agents.slice/agent-*.scope) under
// this user's systemd manager.
func agentScopes() []string {
	parts := strings.Split(cgroupOf(os.Getpid()), "/")
	manager := fmt.Sprintf("user@%d.service", os.Getuid())
	for i, part := range parts {
		if part == manager {
			root := filepath.Join(append([]string{CgroupRoot}, append(parts[1:i+1], "agents.slice")...)...)
			found, _ := filepath.Glob(filepath.Join(root, "agent-*.scope"))
			return found
		}
	}
	return nil
}

func scopeProcesses(path, scope string) map[int]agentProcess {
	processes := map[int]agentProcess{}
	page := int64(os.Getpagesize())
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "cgroup.procs" {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, token := range strings.Fields(string(data)) {
			pid, err := strconv.Atoi(token)
			if err != nil {
				continue
			}
			fields, ok := statFields(pid)
			if !ok || len(fields) < 22 || fields[0] == "Z" || fields[0] == "X" || !inAgentScope(cgroupOf(pid), scope) {
				continue // exited or left the scope during the sample
			}
			parent, err1 := strconv.Atoi(fields[1])
			group, err2 := strconv.Atoi(fields[2])
			rss, err3 := strconv.ParseInt(fields[21], 10, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				continue
			}
			processes[pid] = agentProcess{parent, group, fields[19], max(0, rss) * page}
		}
		return nil
	})
	return processes
}

func processEnv(pid int, key string) string {
	data, err := os.ReadFile(procPath(pid, "environ"))
	if err != nil {
		return ""
	}
	for _, field := range strings.Split(string(data), "\x00") {
		if strings.HasPrefix(field, key) {
			return field[len(key):]
		}
	}
	return ""
}

func sameExe(a, b int) bool {
	x, err1 := os.Stat(procPath(a, "exe"))
	y, err2 := os.Stat(procPath(b, "exe"))
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// shellQuote quotes like Python's shlex.quote.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_@%+=:,./-", r))) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// printable escapes characters Python would not print (keeping raw
// terminal controls, including newlines in args, out of the inbox).
func printable(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		switch {
		case r == utf8.RuneError && size == 1:
			b.WriteString(`�`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	return b.String()
}

func commandDetails(pid, cli int, frontend string) (string, string, string) {
	cwd := func(p int) string {
		target, err := os.Readlink(procPath(p, "cwd"))
		if err != nil {
			return ""
		}
		return target
	}
	directory := cwd(pid)
	const key = "AGENT_COORD_AS="
	owner := strings.TrimSpace(processEnv(pid, key))
	if owner == "" {
		owner = strings.TrimSpace(processEnv(cli, key))
	}
	command := ""
	if f, err := os.Open(procPath(pid, "cmdline")); err == nil {
		data, _ := io.ReadAll(io.LimitReader(f, 1025))
		f.Close()
		cut := data
		if len(cut) > 1024 {
			cut = cut[:1024]
		}
		cut = bytes.TrimSuffix(cut, []byte{0})
		args := strings.Split(string(cut), "\x00")
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = shellQuote(a)
		}
		command = strings.Join(quoted, " ")
		if len(data) > 1024 {
			command += "…"
		}
	}
	worktree := cwd(cli)
	if worktree == "" {
		worktree = directory
	}
	if owner == "" {
		if worktree != "" {
			owner = agentForCwd(worktree)
		} else {
			owner = "unknown"
		}
	}
	command = printable(command)
	if directory == "" {
		directory = worktree
	}
	if command == "" {
		command = fmt.Sprintf("%s child PID %d", frontend, pid)
	}
	return owner, directory, command
}

type pendingKill struct {
	identities map[string]bool // "pid:start"
	groups     map[int]bool
}

// commandMemoryGuard tracks sibling tool trees in each agent CLI scope and
// stops a command (one tree, or an orphaned process group) whose summed RSS
// passes the limit, without ever signalling the scope's CLI. Survivors of a
// TERM are killed on the next sample.
type commandMemoryGuard struct {
	scopes    func() []string
	limit     int64
	processes func(path, scope string) map[int]agentProcess
	signal    func(pid int, start string, sig os.Signal, scope string)
	details   func(pid, cli int, frontend string) (string, string, string)
	env       func(pid int, key string) string
	sameExe   func(a, b int) bool
	pending   map[string][]pendingKill
}

func newCommandGuard() CommandGuard {
	return &commandMemoryGuard{
		scopes:    agentScopes,
		limit:     int64(float64(memTotal()) * CommandMemFraction),
		processes: scopeProcesses,
		signal:    signalProcess,
		details:   commandDetails,
		env:       processEnv,
		sameExe:   sameExe,
		pending:   map[string][]pendingKill{},
	}
}

// geminiWorkers: Gemini's Node supervisor can relaunch the real CLI with a
// larger heap. The marker is inherited by tools, so a worker's children are
// not treated as CLIs.
func (g *commandMemoryGuard) geminiWorkers(cli int, processes map[int]agentProcess) map[int]bool {
	const key = "GEMINI_CLI_NO_RELAUNCH="
	workers := map[int]bool{}
	if _, ok := processes[cli]; !ok || g.env(cli, key) != "" {
		return workers
	}
	for pid, proc := range processes {
		if proc.parent == cli && g.env(pid, key) == "true" && g.sameExe(cli, pid) {
			workers[pid] = true
		}
	}
	return workers
}

func identity(pid int, start string) string { return strconv.Itoa(pid) + ":" + start }

func (g *commandMemoryGuard) Sample(protected map[int]bool) []GuardHit {
	if g.limit == 0 {
		return nil
	}
	var hits []GuardHit
	previous := g.pending
	g.pending = map[string][]pendingKill{}
	for _, path := range g.scopes() {
		m := agentScopePattern.FindStringSubmatch(filepath.Base(path))
		if m == nil {
			continue
		}
		frontend := m[1]
		cli, _ := strconv.Atoi(m[2])
		rel, err := filepath.Rel(CgroupRoot, path)
		if err != nil {
			continue
		}
		scope := "/" + filepath.ToSlash(rel)
		processes := g.processes(path, scope)
		clis := map[int]bool{cli: true}
		if frontend == "gemini" {
			for w := range g.geminiWorkers(cli, processes) {
				clis[w] = true
			}
		}
		candidates := map[int]bool{}
		for pid := range processes {
			if !protected[pid] && !clis[pid] {
				candidates[pid] = true
			}
		}
		children := map[int][]int{}
		for _, pid := range sortedKeys(candidates) {
			parent := processes[pid].parent
			children[parent] = append(children[parent], pid)
		}
		descendants := func(roots []int) map[int]bool {
			seen := map[int]bool{}
			stack := append([]int{}, roots...)
			for len(stack) > 0 {
				pid := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if !seen[pid] {
					seen[pid] = true
					stack = append(stack, children[pid]...)
				}
			}
			return seen
		}
		stop := func(pids []int, sig os.Signal) {
			for _, pid := range pids {
				g.signal(pid, processes[pid].start, sig, scope)
			}
		}

		// Reap survivors on the next sample. Catch new descendants and
		// members of dedicated process groups even if their parent exited.
		killing := map[int]bool{}
		for _, p := range previous[scope] {
			known := map[int]bool{}
			for pid := range candidates {
				if p.identities[identity(pid, processes[pid].start)] {
					known[pid] = true
				}
			}
			// Without a known member, a numeric PGID may have been reused.
			active := map[int]bool{}
			for pid := range known {
				if p.groups[processes[pid].group] {
					active[processes[pid].group] = true
				}
			}
			survivors := []int{}
			for pid := range candidates {
				if known[pid] || active[processes[pid].group] {
					survivors = append(survivors, pid)
				}
			}
			for pid := range descendants(survivors) {
				killing[pid] = true
			}
		}
		stop(sortedKeys(killing), syscall.SIGKILL)

		commands := map[int]map[int]bool{}
		for _, leader := range sortedKeys(clis) {
			for _, pid := range children[leader] {
				commands[pid] = descendants([]int{pid})
			}
		}
		orphans := map[int][]int{}
		for _, pid := range sortedKeys(candidates) {
			parent := processes[pid].parent
			if !clis[parent] && !candidates[parent] {
				orphans[processes[pid].group] = append(orphans[processes[pid].group], pid)
			}
		}
		groupIDs := make([]int, 0, len(orphans))
		for group := range orphans {
			groupIDs = append(groupIDs, group)
		}
		sort.Ints(groupIDs)
		for _, group := range groupIDs {
			roots := orphans[group]
			representative := roots[0] // the smallest: roots are in order
			if contains(roots, group) {
				representative = group
			}
			commands[representative] = descendants(roots)
		}

		roots := make([]int, 0, len(commands))
		for root := range commands {
			roots = append(roots, root)
		}
		sort.Ints(roots)
		for _, root := range roots {
			members := commands[root]
			for pid := range killing {
				delete(members, pid)
			}
			var rss int64
			for pid := range members {
				rss += processes[pid].rss
			}
			if rss <= g.limit {
				continue
			}
			owner, cwd, command := g.details(root, cli, frontend)
			dedicated := map[int]bool{}
			for pid := range members {
				dedicated[processes[pid].group] = true
			}
			for pid, proc := range processes {
				if !members[pid] {
					delete(dedicated, proc.group)
				}
			}
			identities := map[string]bool{}
			for pid := range members {
				identities[identity(pid, processes[pid].start)] = true
			}
			g.pending[scope] = append(g.pending[scope], pendingKill{identities, dedicated})
			order := []int{}
			if members[root] {
				order = append(order, root)
			}
			for _, pid := range sortedKeys(members) {
				if pid != root {
					order = append(order, pid)
				}
			}
			stop(order, syscall.SIGTERM)
			hits = append(hits, GuardHit{Scope: filepath.Base(path), Owner: owner, Cwd: cwd,
				Command: command, RSS: rss, Limit: g.limit})
		}
	}
	return hits
}

// startCaps is not used on Linux: leases are capped by systemd scopes.
func startCaps(root int, cores float64, mem int64, notify func(kind, text string)) Caps {
	return nil
}
