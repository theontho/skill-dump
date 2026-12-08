//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// probe is signal 0: even a guard bug would deliver nothing.
var probe = syscall.Signal(0)

func refused(t *testing.T, pid int, start string, want string) {
	t.Helper()
	err := safeSignal(pid, start, probe)
	if !errors.Is(err, errSignalRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("PID %d: %v, want a refusal (%s)", pid, err, want)
	}
}

func TestSafeSignalRefusesInitThisProcessAndItsAncestors(t *testing.T) {
	refused(t, -1, "", "init/launchd")
	refused(t, 0, "", "init/launchd")
	refused(t, 1, "", "init/launchd")
	refused(t, os.Getpid(), "", "this process")
	refused(t, os.Getppid(), "", "ancestor")
}

func TestSafeSignalRefusesAnotherUsersProcess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	mine := ownUID()
	for pid := 2; pid < 5000; pid++ {
		if f, ok := procFacts(pid); ok && f.uid != mine && !isAncestor(pid, os.Getpid()) {
			refused(t, pid, "", "another user")
			return
		}
	}
	t.Skip("no process of another user found")
}

func startSleep(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

func TestSafeSignalChecksTheRecordedIdentityAndSignalsAChild(t *testing.T) {
	cmd := startSleep(t)
	pid := cmd.Process.Pid
	start := processIdentity(pid)
	if start == "" {
		t.Fatal("no identity for a live child")
	}
	refused(t, pid, start+"0", "PID reused")
	if err := safeSignal(pid, start, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	exit, _ := err.(*exec.ExitError)
	if exit == nil || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("wait: %v", err)
	}
	// Gone (reaped): not an error worth logging, and nothing is sent.
	if err := safeSignal(pid, start, syscall.SIGTERM); !errors.Is(err, errProcessGone) && !errors.Is(err, errSignalRefused) {
		t.Fatalf("signalled an exited child: %v", err)
	}
}

func TestProcChildIsCheckedBeforeSignalling(t *testing.T) {
	cmd := startSleep(t)
	c := procChild{cmd.Process, processIdentity(cmd.Process.Pid) + "0"}
	if err := c.Signal(syscall.SIGTERM); !errors.Is(err, errSignalRefused) {
		t.Fatalf("signal: %v", err)
	}
	if err := c.Kill(); !errors.Is(err, errSignalRefused) {
		t.Fatalf("kill: %v", err)
	}
	c.start = processIdentity(cmd.Process.Pid)
	if err := c.Kill(); err != nil {
		t.Fatal(err)
	}
}

// An orphan of this user (reparented away from the test) passes the
// production checks; under go test the guard must refuse it loudly.
func TestTestGuardPanicsForAProcessOutsideTheTest(t *testing.T) {
	out, err := exec.Command("sh", "-c", "sleep 30 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		t.Fatalf("orphan pid %q", out)
	}
	start := processIdentity(pid)
	defer func() {
		// Test code, not agent-coord: this orphan is ours (checked by identity).
		if start != "" && processIdentity(pid) == start {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	// Output waited for the shell, so the sleep has been reparented.
	if start == "" {
		t.Fatal("the orphan is gone")
	}
	if isAncestor(os.Getpid(), pid) {
		t.Skip("orphans are reparented to this test (a subreaper)")
	}
	panicked := func() (msg any) {
		defer func() { msg = recover() }()
		_ = safeSignal(pid, start, probe)
		return nil
	}()
	if s, _ := panicked.(string); !strings.Contains(s, "not a descendant of the test process") {
		t.Fatalf("no panic for a process outside the test: %v", panicked)
	}
}

// Only safesignal*.go may send signals; the few pinned-handle senders call
// checkSignal first.
func TestOnlySafeSignalSendsSignals(t *testing.T) {
	raw := regexp.MustCompile(`syscall\.Kill\(|unix\.Kill\(|\.Signal\(|\.Kill\(\)|PidfdSendSignal\(|TerminateProcess\(|killProcess\(`)
	allowed := map[string][]string{
		"platform_unix.go":  {"syscall.Kill(pid, 0)"},                           // alive(): a probe, no signal
		"platform_linux.go": {"killProcess(pid, s)", "unix.PidfdSendSignal(fd"}, // after checkSignal
		"cli_run.go":        {"c.p.Signal(sig)", "c.p.Kill()", "job.Signal(", "job.Kill()", "ws.Signal()"},
	}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		name := f.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "safesignal") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
	lines:
		for i, line := range strings.Split(string(data), "\n") {
			code := strings.ReplaceAll(line, "syscall.Signal(", "") // a conversion, not a send
			if !raw.MatchString(code) || strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			for _, ok := range allowed[name] {
				if strings.Contains(line, ok) {
					continue lines
				}
			}
			t.Errorf("%s:%d sends a signal outside safeSignal: %s", name, i+1, strings.TrimSpace(line))
		}
	}
}
