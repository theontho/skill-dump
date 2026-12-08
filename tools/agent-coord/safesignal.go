package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Every signal agent-coord sends to another process passes checkSignal:
// safeSignal sends through it, and callers holding a pinned handle (a Linux
// pidfd, an os.Process) call it right before using the handle. Nothing else
// may call kill(2), TerminateProcess or os.Process.Signal/Kill.
//
// checkSignal refuses
//   - PID 0, 1 and below (init/launchd: every process the user runs);
//   - this process and its ancestors (the shell, terminal or service manager);
//   - a process of another user;
//   - a process whose identity (start time) is not the one recorded when it
//     was tracked, so a reused PID is never hit.
//
// A refusal is logged once per target and reason and returned as an error.
//
// Under go test it additionally panics for any target that is not a
// descendant of the test process: a fake or stray PID in a test can never
// reach the user's real processes.

// procFact is what the process table says about one process.
type procFact struct {
	ppid     int
	uid      string // the real user (a SID on Windows)
	identity string // the start time: processIdentity
}

// errSignalRefused marks a refused target.
var errSignalRefused = errors.New("refused to signal")

// processIdentity is pid's start time as checkSignal compares it ("" if it
// is gone). On Linux it equals processStart.
func processIdentity(pid int) string {
	if f, ok := procFacts(pid); ok {
		return f.identity
	}
	return ""
}

var (
	refusalsMu     sync.Mutex
	refusalsLogged = map[string]bool{}
)

func refuse(pid int, why string) error {
	err := fmt.Errorf("%w PID %d: %s", errSignalRefused, pid, why)
	key := strconv.Itoa(pid) + ":" + why
	refusalsMu.Lock()
	first := !refusalsLogged[key]
	if first {
		if len(refusalsLogged) > 10000 {
			refusalsLogged = map[string]bool{}
		}
		refusalsLogged[key] = true
	}
	refusalsMu.Unlock()
	if first {
		func() {
			defer func() { _ = recover() }() // logging must never break the caller
			fmt.Fprintf(stderr, "agent-coord: %v\n", err)
		}()
	}
	return err
}

// errProcessGone is returned for a target that no longer exists.
var errProcessGone = errors.New("process is gone")

// checkSignal says whether pid may be signalled: nil, or why not. start is
// the identity recorded when the process was tracked; "" where none was
// recorded (the process is then pinned by a handle, such as os.Process).
func checkSignal(pid int, start string) error {
	if pid <= 1 {
		return refuse(pid, "init/launchd or an invalid PID")
	}
	self := os.Getpid()
	if pid == self {
		return refuse(pid, "this process")
	}
	if isAncestor(pid, self) {
		return refuse(pid, "an ancestor of this process")
	}
	fact, ok := procFacts(pid)
	if !ok {
		return errProcessGone
	}
	if mine := ownUID(); mine == "" || fact.uid != mine {
		return refuse(pid, "owned by another user ("+fact.uid+")")
	}
	if start != "" && fact.identity != start {
		return refuse(pid, "not the process that was tracked (PID reused)")
	}
	if testing.Testing() {
		testGuard(pid, fact.identity)
	}
	return nil
}

// safeSignal sends sig to pid after checkSignal.
func safeSignal(pid int, start string, sig os.Signal) error {
	if err := checkSignal(pid, start); err != nil {
		return err
	}
	return rawSignal(pid, sig)
}

// isAncestor: pid is a parent, grandparent ... of from.
func isAncestor(pid, from int) bool {
	seen := map[int]bool{}
	for p := from; p > 1 && !seen[p]; {
		seen[p] = true
		f, ok := procFacts(p)
		if !ok {
			return false
		}
		if f.ppid == pid {
			return true
		}
		p = f.ppid
	}
	return false
}

// ---------------------------------------------------------------- test guard

const testRootEnv = "AGENT_COORD_TEST_ROOT"

// testRoot is the outermost test process ("PID:identity"): the go test
// binary, inherited by the CLIs and services it starts so their jobs and
// watchers count as its descendants.
var testRoot = func() string {
	if !testing.Testing() {
		return ""
	}
	self := os.Getpid()
	if v := os.Getenv(testRootEnv); v != "" {
		p, start, _ := strings.Cut(v, ":")
		pid, err := strconv.Atoi(p)
		// Only an ancestor of this process, never init, can be the root.
		if err == nil && pid > 1 && start != "" && processIdentity(pid) == start && isAncestor(pid, self) {
			return v
		}
	}
	root := strconv.Itoa(self) + ":" + processIdentity(self)
	_ = os.Setenv(testRootEnv, root)
	return root
}()

var (
	testSeenMu sync.Mutex
	// testSeen: processes once found under the test root, so a test's job
	// that reparents to init (a daemonizing child) is still recognized.
	testSeen = map[string]bool{}
)

// testGuard panics unless pid (started at identity) descends from the test
// root.
func testGuard(pid int, identity string) {
	key := strconv.Itoa(pid) + ":" + identity
	testSeenMu.Lock()
	defer testSeenMu.Unlock()
	if testSeen[key] {
		return
	}
	p, start, _ := strings.Cut(testRoot, ":")
	root, _ := strconv.Atoi(p)
	if root > 1 && processIdentity(root) == start && isAncestor(root, pid) {
		testSeen[key] = true
		return
	}
	panic(fmt.Sprintf("agent-coord: a test tried to signal PID %d, which is not a descendant of the test process %s: "+
		"refusing to touch the user's real processes", pid, testRoot))
}
