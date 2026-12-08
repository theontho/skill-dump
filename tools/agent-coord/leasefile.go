package main

// The run client's side of elastic leases: the lease file the command reads
// its current grant from, the follower that keeps it current, and the
// one-time report that the command runs in its scope.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

func cpuQuota(cores float64) string { return fmt.Sprintf("CPUQuota=%d%%", max(int(cores*100), 1)) }

// resizeCommand changes a running scope's CPU cap (runtime only).
func resizeCommand(scope string, cores float64) []string {
	return []string{"systemctl", "--user", "set-property", "--runtime", scope, cpuQuota(cores)}
}

// anyScope is a well-formed scope name a service may give its client.
var anyScope = regexp.MustCompile(`^[A-Za-z0-9_-]+-L\d+-\d+\.scope$`)

// leaseInfo is line 2 of the lease file.
type leaseInfo struct {
	Lease   string  `json:"lease"`
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Granted float64 `json:"granted"`
	Reason  string  `json:"reason"`
	Time    float64 `json:"time"`
}

// leaseText is COMPUTE_LEASE_FILE's content: line 1 the whole cores to use
// now (at least 1), line 2 the same as JSON with the lease id, min, max,
// exact grant, reason and time.
func leaseText(info leaseInfo) string {
	data, _ := json.Marshal(info)
	return fmt.Sprintf("%d\n%s\n", max(int(info.Granted), 1), data)
}

// leaseFilePath is this client's lease file for leaseID.
func leaseFilePath(leaseID string, pid int) string {
	return filepath.Join(RuntimeDir, "leases", fmt.Sprintf("%s-%d", leaseID, pid))
}

// writeLeaseFile replaces path atomically: readers see the old or the new
// file, whole.
func writeLeaseFile(path string, info leaseInfo) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err := os.WriteFile(tmp, []byte(leaseText(info)), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func removeLeaseFile(path string) {
	_ = os.Remove(path)
	_ = os.Remove(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp"))
}

var leaseFileName = regexp.MustCompile(`^\.?(L\d+)-(\d+)(?:\.tmp)?$`)

// sweepLeaseFiles removes lease files whose client (the pid in the name)
// has exited.
func sweepLeaseFiles(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		m := leaseFileName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if pid, err := strconv.Atoi(m[2]); err == nil && !alive(pid) {
			if os.Remove(filepath.Join(dir, e.Name())) == nil {
				removed++
			}
		}
	}
	return removed
}

// pollFn is one poll of the service for the follower (short retries: it
// polls again soon anyway); replaceable in tests.
var pollFn = func(req map[string]any) (map[string]any, error) { return callFn(req, "", 10, false) }

// followGrant, while the command runs (until stop is closed), learns grant
// changes on the normal poll (the service has already capped the scope),
// rewrites the lease file, then (if notify) signals pid, the process run
// started, and nothing else. Informational only: no failure here affects the
// lease, and errors never end the loop.
func followGrant(leaseID string, pid int, path string, info leaseInfo, notify bool, stop <-chan struct{},
	interval time.Duration, signal func(pid int) error) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(interval):
		}
		reply, err := pollFn(map[string]any{"op": "poll", "id": leaseID})
		if err != nil || reply["state"] != "granted" {
			continue
		}
		cores, ok := num(reply["cores"])
		if !ok || cores <= 0 || cores == info.Granted {
			continue
		}
		info.Granted, info.Reason, info.Time = cores, str(reply["reason"]), round(nowFn(), 1)
		select {
		case <-stop:
			return // the command has ended: its lease file is being removed
		default:
		}
		if err := writeLeaseFile(path, info); err != nil {
			errln("agent-coord: %s: lease file: %v", leaseID, err)
		}
		if notify && signal != nil && pid > 1 {
			_ = signal(pid)
		}
		errln("agent-coord: %s now %s cores (%s)", leaseID, g(cores), info.Reason)
	}
}

// scopeExistsFn is scopeExists, replaceable in tests.
var scopeExistsFn = scopeExists

// reportScopeReady tells the service, once, that the command runs in its
// scope (so it may resize it); it waits up to ScopeReadyAfter for
// systemd-run to set it up.
func reportScopeReady(leaseID string, pid int, scope string, stop <-chan struct{}) {
	deadline := time.Now().Add(time.Duration(ScopeReadyAfter * float64(time.Second)))
	for time.Now().Before(deadline) {
		if scopeExistsFn(pid, scope) {
			// A failure is harmless: the service tries after ScopeReadyAfter.
			_, _ = pollFn(map[string]any{"op": "poll", "id": leaseID, "pid": getpid(), "scope_ready": true})
			return
		}
		select {
		case <-stop:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// grantedCores is the cores a granted reply says the lease has (older
// services send none: the size asked for).
func grantedCores(reply map[string]any, asked float64) float64 {
	if v, ok := num(reply["cores"]); ok && v > 0 && !math.IsInf(v, 0) {
		return v
	}
	return asked
}
