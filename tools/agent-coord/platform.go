package main

// Portable parts of the platform layer; per-OS parts live in
// platform_{unix,linux,darwin,windows}.go.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// runOutput runs a command with a timeout and returns its stdout.
func runOutput(timeout time.Duration, dir string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}

func readPidfile(path string) int {
	f, err := os.OpenFile(path, os.O_RDONLY|oNonblock, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return 0
	}
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	text := strings.TrimSpace(string(buf[:n]))
	if text == "" {
		return 0
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0
		}
	}
	pid, err := strconv.Atoi(text)
	if err != nil || pid <= 0 || pid >= 1<<31 {
		return 0
	}
	return pid
}

// gpuUtilization is the max device utilization; a busy device or unknown
// reading is not idle.
func gpuUtilization() (float64, bool) {
	out, err := runOutput(2*time.Second, "", "nvidia-smi",
		"--query-gpu=utilization.gpu", "--format=csv,noheader,nounits")
	if err != nil {
		return 0, false
	}
	var values []float64
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		v, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
		if err != nil {
			return 0, false
		}
		values = append(values, v)
	}
	if len(values) == 0 {
		return 0, false
	}
	top := values[0]
	for _, v := range values {
		if v < 0 || v > 100 {
			return 0, false
		}
		top = math.Max(top, v)
	}
	return top, true
}

// gpuStats is (utilization percent, memory used in bytes), the largest over
// devices.
func gpuStats() (float64, int64, bool) {
	out, err := runOutput(2*time.Second, "", "nvidia-smi",
		"--query-gpu=utilization.gpu,memory.used", "--format=csv,noheader,nounits")
	if err != nil {
		return 0, 0, false
	}
	util, mem, rows := 0.0, 0.0, 0
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) != 2 {
			return 0, 0, false
		}
		u, err1 := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
		m, err2 := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64)
		if err1 != nil || err2 != nil {
			return 0, 0, false
		}
		if rows == 0 || u > util {
			util = u
		}
		if rows == 0 || m > mem {
			mem = m
		}
		rows++
	}
	if rows == 0 {
		return 0, 0, false
	}
	return util, int64(mem * float64(MiB)), true
}

func capacity() (float64, int64) {
	return float64(runtime.NumCPU()), memTotal() - ReserveMem
}

// measure samples VMs (measureVMs), cores busy host-wide over sample
// seconds, and memory available now.
func measure(sample float64) Sample {
	before, _ := hostBusy()
	vms := measureVMs(sample)
	after, _ := hostBusy()
	if len(vms) == 0 {
		time.Sleep(time.Duration(sample * float64(time.Second)))
		after, _ = hostBusy()
	}
	return Sample{VMs: vms, Busy: round((after-before)/sample, 1),
		Available: memAvailable(), CPUPSI: cpuPressure()}
}

// treeBytes is the space the files under path use (allocated blocks where
// known).
func treeBytes(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == path {
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return nil
		}
		total += allocated(info)
		return nil
	})
	return total
}

// removeTree removes path recursively, making unwritable directories
// writable.
func removeTree(path string) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if !info.IsDir() {
		_ = os.Remove(path)
		return
	}
	if os.RemoveAll(path) == nil {
		return
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(path)
}

// privateTmp creates root/<lease id>, mode 0700, in a root this user owns
// (the service, at the grant); "" if that is not safely possible.
func privateTmp(leaseID, root string) string {
	if !leaseIDPattern.MatchString(leaseID) {
		return ""
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "agent-coord: no private temp directory (%v)\n", err)
		return ""
	}
	if !ownedDir(root) {
		fmt.Fprintf(os.Stderr, "agent-coord: %s is not a private directory of this user; "+
			"using the usual temp directory\n", root)
		return ""
	}
	path := filepath.Join(root, leaseID)
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		fmt.Fprintf(os.Stderr, "agent-coord: no private temp directory (%v)\n", err)
		return ""
	}
	if !ownedDir(path) {
		return ""
	}
	return path
}

// gitRepo is the repository's name for cwd (its main checkout's folder,
// shared by its worktrees), else the folder's name.
func gitRepo(cwd string) string {
	out, err := runOutput(5*time.Second, cwd, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common := strings.TrimSpace(out); err == nil && common != "" {
		path := filepath.Clean(common)
		if filepath.Base(path) == ".git" {
			path = filepath.Dir(path)
		}
		return strings.TrimSuffix(filepath.Base(path), ".git")
	}
	return folderName(cwd)
}

func folderName(path string) string {
	name := filepath.Base(filepath.Clean(path))
	if name == "." || name == string(filepath.Separator) || name == "" || strings.HasSuffix(name, ":\\") {
		return "unknown"
	}
	return name
}

func agentForCwd(cwd string) string {
	out, err := runOutput(5*time.Second, cwd, "git", "rev-parse", "--show-toplevel")
	if top := strings.TrimSpace(out); err == nil && top != "" {
		return filepath.Base(filepath.Clean(top))
	}
	return folderName(cwd)
}

func defaultAgent() string {
	if v := strings.TrimSpace(os.Getenv("AGENT_COORD_AS")); v != "" {
		return v
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "unknown"
	}
	return agentForCwd(cwd)
}

func unitName(name string) (string, error) {
	if !unitNamePattern.MatchString(name) {
		return "", errors.New("unit name must contain only letters, digits, '.', '_', '@' or '-'")
	}
	if goos == "linux" && !strings.HasSuffix(name, ".service") {
		name += ".service"
	}
	return name, nil
}

// expandUser replaces a leading ~ with the home directory.
func expandUser(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		return filepath.Join(homeDir(), path[1:])
	}
	return path
}

// realpath resolves symlinks as far as the path exists (like Python's
// os.path.realpath), and makes it absolute.
func realpath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	rest := []string{}
	cur := abs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

func normcase(path string) string {
	if windows {
		return strings.ToLower(strings.ReplaceAll(path, "/", `\`))
	}
	return path
}

// outputOptions name where a command works or writes (output, temp, work dirs).
var outputOptions = map[string]bool{
	"-o": true, "-O": true, "--output": true, "--out": true, "--outdir": true, "--output-dir": true,
	"--output_vcf": true, "--out-bam": true, "--out-variants": true, "-T": true, "--tmp-dir": true,
	"--TMP_DIR": true, "--temp-dir": true, "--intermediate_results_dir": true, "-d": true,
	"--directory": true, "-w": true, "--workdir": true,
}

func onArchive(path string, mounts []string) string {
	full := normcase(realpath(expandUser(path)))
	sep := string(filepath.Separator)
	for _, m := range mounts {
		root := normcase(realpath(m))
		if full == root || strings.HasPrefix(full, strings.TrimRight(root, sep)+sep) {
			return m
		}
	}
	return ""
}

// archiveWrites says where cmd would work or write on an archive pool: its
// working directory, and the values of output/temp options (-o X, --outdir=X).
func archiveWrites(cmd []string, cwd string, mounts []string) []string {
	found := []string{}
	if mount := onArchive(cwd, mounts); mount != "" {
		found = append(found, fmt.Sprintf("working directory %s (on %s)", cwd, mount))
	}
	for i, arg := range cmd {
		var target string
		name, value, eq := strings.Cut(arg, "=")
		switch {
		case eq && outputOptions[name]:
			target = value
		case outputOptions[arg] && i+1 < len(cmd):
			target = cmd[i+1]
		default:
			continue
		}
		if mount := onArchive(target, mounts); mount != "" {
			found = append(found, fmt.Sprintf("%s %s (on %s)", strings.Split(arg, "=")[0], target, mount))
		}
	}
	return found
}

func lowPriority(cmd []string) []string {
	if darwin {
		return append([]string{"nice", "-n", "19"}, cmd...)
	}
	return append([]string{"nice", "-n", "19", "ionice", "-c", "3"}, cmd...)
}

func systemdLimits(cores float64, mem int64) []string {
	quota := int(cores * 100)
	if quota < 1 {
		quota = 1
	}
	return []string{"-p", fmt.Sprintf("CPUQuota=%d%%", quota), "-p", fmt.Sprintf("MemoryMax=%d", mem),
		"-p", "MemorySwapMax=0"}
}

func stdio(f *os.File, def *os.File) *os.File {
	if f == nil {
		return def
	}
	return f
}
