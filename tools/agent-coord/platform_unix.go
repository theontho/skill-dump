//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const oNonblock = syscall.O_NONBLOCK

// notifySignal is what run --notify-signal sends its command on a grant change.
var notifySignal os.Signal = syscall.SIGUSR1

func alive(pid int) bool {
	if pid <= 0 || pid >= 1<<31 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ownedDir says whether path is a real directory (not a link) of this
// user's, closed to everyone else.
func ownedDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && info.Mode().Perm()&0o077 == 0
}

func allocated(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return info.Size()
}

// noCoreDumps sets a soft RLIMIT_CORE of 0 for this process and the job it
// starts (inherited through systemd-run --scope, nice and ionice).
func noCoreDumps() {
	var lim unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_CORE, &lim) != nil {
		return
	}
	lim.Cur = 0
	_ = unix.Setrlimit(unix.RLIMIT_CORE, &lim)
}

var (
	systemdPIDPattern = regexp.MustCompile(`\s*(\d+)\s*`)
	launchdPIDPattern = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)
)

// unitPID is the main PID of a systemd --user service (Linux) or launchd
// job (macOS), or 0.
func unitPID(name string) int {
	var out string
	var err error
	pattern := systemdPIDPattern
	if darwin {
		pattern = launchdPIDPattern
		out, err = runOutput(2*time.Second, "", "launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), name))
	} else {
		out, err = runOutput(2*time.Second, "", "systemctl", "--user", "show", "--property=MainPID", "--value", "--", name)
	}
	if err != nil {
		return 0
	}
	return parseUnitPID(out, pattern)
}

func parseUnitPID(out string, pattern *regexp.Regexp) int {
	m := pattern.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

// limited runs cmd at low priority; on Linux in a systemd scope named unit
// (so the service can measure it) capped at cores and mem.
func limited(cmd []string, cores float64, mem int64, unit string) []string {
	low := lowPriority(cmd)
	if darwin {
		return low
	}
	if !hasScopes() {
		fmt.Fprintln(os.Stderr, "agent-coord: no systemd user session; running uncapped at low priority")
		return low
	}
	out := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect"}
	if unit != "" {
		out = append(out, "--unit="+unit)
	}
	out = append(out, systemdLimits(cores, mem)...)
	return append(append(out, "--"), low...)
}

// spawnLimited starts cmd capped at cores and mem; the caller waits.
func spawnLimited(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (*os.Process, func(), error) {
	argv := lowPriority(cmd)
	if !opts.NoScope {
		argv = limited(cmd, cores, mem, opts.Unit)
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = env
	c.Stdin = os.Stdin
	c.Stdout = stdio(opts.Stdout, os.Stdout)
	c.Stderr = stdio(opts.Stderr, os.Stderr)
	if err := c.Start(); err != nil {
		return nil, func() {}, err
	}
	return c.Process, func() {}, nil
}

func spawnBackground(cmd []string, cwd string, log *os.File) error {
	return errors.New("background spawning is for Windows")
}

func lowPriority(cmd []string) []string {
	if darwin {
		return append([]string{"nice", "-n", "19"}, cmd...)
	}
	return append([]string{"nice", "-n", "19", "ionice", "-c", "3"}, cmd...)
}
