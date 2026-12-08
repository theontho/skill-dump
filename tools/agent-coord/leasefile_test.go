package main

// The run client's side of elastic leases: the lease file, the grant
// follower, the scope report, and run with MIN:MAX (LeaseFileTest of the
// Python branch).

import (
	"encoding/json"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func readLeaseFile(t *testing.T, path string) (string, leaseInfo) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lease file %q", data)
	}
	var info leaseInfo
	if err := json.Unmarshal([]byte(lines[1]), &info); err != nil {
		t.Fatal(err)
	}
	return lines[0], info
}

func TestLeaseFileContentAndAtomicReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases", "L1-1")
	info := leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 6, Reason: "granted", Time: 1}
	if err := writeLeaseFile(path, info); err != nil {
		t.Fatal(err)
	}
	first, _ := os.Stat(path)
	// On Windows Stat reads the file's identity lazily, at the first
	// SameFile: read it now, before the file is replaced.
	os.SameFile(first, first)
	line, got := readLeaseFile(t, path)
	if line != "6" || got != info {
		t.Fatalf("%q %+v", line, got)
	}
	info.Granted = 2.5
	writeLeaseFile(path, info)
	second, _ := os.Stat(path)
	if os.SameFile(first, second) {
		t.Fatal("rewritten in place, not written aside and renamed")
	}
	if line, _ := readLeaseFile(t, path); line != "2" {
		t.Fatalf("line 1 %q", line)
	}
	eqStrings(t, dirNames(t, filepath.Dir(path)), []string{"L1-1"})
	info.Granted = 0.5 // never below 1 on line 1
	writeLeaseFile(path, info)
	if line, _ := readLeaseFile(t, path); line != "1" {
		t.Fatalf("line 1 %q", line)
	}
}

// follow runs followGrant against poll replies in turn (an error reply is
// an error), recording signals; it stops after the last.
func follow(t *testing.T, notify bool, grants []any) ([]int, []map[string]any, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "leases", "L1-1")
	info := leaseInfo{Lease: "L1", Min: 2, Max: 8, Granted: 8, Reason: "granted"}
	writeLeaseFile(path, info)
	stop := make(chan struct{})
	var polls []map[string]any
	var mu sync.Mutex
	setConst(t, &pollFn, func(req map[string]any) (map[string]any, error) {
		mu.Lock()
		defer mu.Unlock()
		polls = append(polls, req)
		if len(polls) > len(grants) {
			if len(polls) == len(grants)+1 {
				close(stop)
			}
			return map[string]any{"state": "granted"}, nil
		}
		switch reply := grants[len(polls)-1].(type) {
		case error:
			return nil, reply
		default:
			return reply.(map[string]any), nil
		}
	})
	captureOutput(t)
	signals := []int{}
	followGrant("L1", os.Getpid(), path, info, notify, stop, time.Millisecond, func(pid int) error {
		signals = append(signals, pid)
		return nil
	})
	line, _ := readLeaseFile(t, path)
	return signals, polls, line
}

func TestGrantChangeRewritesAndSignalsOnlyTheChild(t *testing.T) {
	signals, polls, line := follow(t, true, []any{
		m("state", "granted", "cores", 8.0), m("state", "granted", "cores", 4.0, "reason", "preempted"),
		m("state", "granted", "cores", 4.0)})
	if len(signals) != 1 || signals[0] != os.Getpid() || line != "4" {
		t.Fatalf("signals %v, line %q", signals, line)
	}
	for _, p := range polls {
		if len(p) != 2 || p["op"] != "poll" || p["id"] != "L1" {
			t.Fatalf("poll %v: it only reads", p)
		}
	}
}

func TestSignalIsOptIn(t *testing.T) {
	signals, _, line := follow(t, false, []any{m("state", "granted", "cores", 4.0)})
	if len(signals) != 0 || line != "4" {
		t.Fatalf("signals %v, line %q", signals, line)
	}
}

func TestFollowerSurvivesErrors(t *testing.T) {
	signals, polls, line := follow(t, true, []any{errors.New("service restarting"),
		m("state", "waiting"), m("error", "unknown lease"), m("state", "granted", "cores", 4.0),
		m("state", "granted", "cores", 3.0)})
	if len(polls) != 6 || len(signals) != 2 || line != "3" {
		t.Fatalf("polls %d, signals %v, line %q", len(polls), signals, line)
	}
}

func TestStaleLeaseFilesAreSwept(t *testing.T) {
	dir := t.TempDir()
	dead, live := itoa(deadPID(t)), itoa(os.Getpid())
	for _, name := range []string{"L1-" + dead, ".L2-" + dead + ".tmp", "L3-" + live, "unrelated"} {
		os.WriteFile(filepath.Join(dir, name), []byte("1\n"), 0o600)
	}
	assertEq(t, sweepLeaseFiles(dir), 2)
	eqStrings(t, dirNames(t, dir), []string{"L3-" + live, "unrelated"})
	assertEq(t, sweepLeaseFiles(filepath.Join(dir, "missing")), 0)
}

func TestResizeAndScopeCommands(t *testing.T) {
	eqStrings(t, resizeCommand("agent-coord-L3-9.scope", 2.5),
		[]string{"systemctl", "--user", "set-property", "--runtime", "agent-coord-L3-9.scope", "CPUQuota=250%"})
	for name, ok := range map[string]bool{"agent-coord-L3-9.scope": true, "../x-L1-1.scope": false,
		"agent-coord-L3-9.service": false, "a b-L1-1.scope": false} {
		assertEq(t, anyScope.MatchString(name), ok)
	}
	f := newEfix(t)
	x := f.lease(f.ask(2, 8, "p"))
	assertEq(t, scopeFor(x), ScopePrefix+x.ID+"-"+itoa(x.PID)+".scope")
}

func TestScopeIsReportedOnceItExists(t *testing.T) {
	var polls []map[string]any
	setConst(t, &pollFn, func(req map[string]any) (map[string]any, error) {
		polls = append(polls, req)
		return map[string]any{}, nil
	})
	checks := 0
	setConst(t, &scopeExistsFn, func(pid int, scope string) bool {
		checks++
		return checks == 3 && pid == os.Getpid() && scope == "agent-coord-L1-1.scope"
	})
	reportScopeReady("L1", os.Getpid(), "agent-coord-L1-1.scope", make(chan struct{}))
	if len(polls) != 1 || polls[0]["scope_ready"] != true || polls[0]["id"] != "L1" {
		t.Fatalf("polls %v", polls)
	}
	stop := make(chan struct{})
	close(stop)
	setConst(t, &scopeExistsFn, func(int, string) bool { return false })
	reportScopeReady("L1", os.Getpid(), "agent-coord-L1-1.scope", stop) // ends with the command
	assertEq(t, len(polls), 1)
}

func TestRunWithMinMax(t *testing.T) {
	for _, elastic := range []bool{true, false} {
		setConst(t, &hasScopesFn, func() bool { return elastic })
		calls := fakeCall(t, func(req map[string]any) map[string]any {
			if req["op"] == "acquire" {
				r := map[string]any{"id": "L1", "state": "granted", "cores": 6.0, "min_cores": 2.0,
					"max_cores": 8.0, "elastic": elastic}
				if elastic {
					r["scope"] = "agent-coord-L1-" + itoa(os.Getpid()) + ".scope"
				}
				return r
			}
			return map[string]any{}
		})
		var env []string
		var unit string
		var cores float64
		var lease string
		setConst(t, &spawnFn, func(cmd []string, c float64, mem int64, e []string, o SpawnOptions) (child, func(), error) {
			env, unit, cores = e, o.Unit, c
			lease, _ = readLeaseFile(t, getEnv(e, "COMPUTE_LEASE_FILE"))
			return fakeChild{0}, nil, nil
		})
		setConst(t, &noCoreDumpsFn, func() {})
		_, errs := captureOutput(t)
		if code := run([]string{"--as", "a", "run", "--cores=2:8", "--mem=1G", "--label=x", "--notify-signal",
			"--", "true"}); code != 0 {
			t.Fatalf("exit %d: %s", code, errs)
		}
		acquire := (*calls)[0]
		if acquire["cores"] != 2.0 || acquire["max_cores"] != 8.0 || acquire["resizable"] != elastic ||
			acquire["client"] != ClientVersion {
			t.Fatalf("acquire %v", acquire)
		}
		if getEnv(env, "COMPUTE_LEASE_CORES") != "6" || getEnv(env, "COMPUTE_LEASE_MIN") != "2" ||
			getEnv(env, "COMPUTE_LEASE_MAX") != "8" || lease != "6" || cores != 6 {
			t.Fatalf("env %v, lease %q, cores %v", env, lease, cores)
		}
		if unit != "agent-coord-L1-"+itoa(os.Getpid()) {
			t.Fatalf("unit %q", unit)
		}
		if _, err := os.Stat(getEnv(env, "COMPUTE_LEASE_FILE")); err == nil {
			t.Fatal("lease file left behind")
		}
		assertEq(t, strings.Contains(errs.String(), "cannot be resized"), !elastic)
	}
}

// Workloads without MIN:MAX (fixed, IO, held and timing leases, several
// projects, current and old clients) are admitted as before: on random
// sequences, every term elastic leases add is zero at every step.
func TestNewTermsAreZeroForFixedOnlyWorkloads(t *testing.T) {
	pids := []int{os.Getpid(), sleeper(t).Process.Pid} // processes this test owns
	for seed := range 60 {
		rng := rand.New(rand.NewSource(int64(seed)))
		f := newEfix(t)
		f.cores = 12
		f.checkGrants = false
		for _, pid := range pids {
			f.cpu[pid] = 0
		}
		pick := func(options ...any) any { return options[rng.Intn(len(options))] }
		for step := range 40 {
			where := func() string { return "seed " + itoa(seed) + " step " + itoa(step) }
			op := rng.Float64()
			switch {
			case op < 0.45:
				project := pick("p", "q", "r").(string)
				cores := pick(1.0, 2.0, 3.0, 4.0, 6.0, 11.0, 12.0).(float64)
				headroom := pick(0.0, 0.0, 0.0, 1.0, 2.0).(float64)
				io, running := rng.Float64() < 0.1, rng.Float64() < 0.1
				req := map[string]any{"op": "acquire", "agent": "a" + itoa(rng.Intn(3)),
					"pid": float64(pids[rng.Intn(2)]), "cores": cores,
					"mem": pick(1.0, 2.0, 4.0, 8.0).(float64) * float64(GiB), "label": "job",
					"expect": pick(60.0, 600.0, 3600.0), "headroom": headroom,
					"locks": pick([]any{}, []any{}, []any{"nas"}), "exclusive_locks": pick([]any{}, []any{}, []any{}, []any{"gpu"}),
					"io": io, "running": running}
				if rng.Float64() < 0.7 { // a current client, else an old one
					req["project"], req["repo"], req["client"] = project, project, float64(ClientVersion)
				}
				r := f.c.Handle(req)
				claim := cores
				if io {
					claim = 1
				}
				_, refused := r["error"]
				locks, _ := req["exclusive_locks"].([]any)
				tooBig := max(cores, claim+headroom) > 12
				if io && (headroom > 0 || len(locks) > 0) || headroom > 0 && running {
					continue // refused as before (combinations main never allowed)
				}
				if refused != (tooBig && !running) {
					t.Fatalf("%s: %v for %v", where(), r, req)
				}
				if !refused {
					if s := str(r["state"]); s != "granted" && s != "waiting" {
						t.Fatalf("%s: %v", where(), r)
					}
					if r["state"] == "granted" {
						if x := f.lease(r); x.Cores != cores {
							t.Fatalf("%s: granted %v of %v", where(), x.Cores, cores)
						}
					} else {
						for _, word := range []string{"fair share", "never shrunk", "elastic", "MIN:MAX"} {
							if strings.Contains(str(r["reason"]), word) {
								t.Fatalf("%s: reason %q", where(), r["reason"])
							}
						}
					}
				}
			case op < 0.65:
				ids := []string{}
				for _, x := range append(append([]*Lease{}, f.c.State.Leases...), f.c.State.Queue...) {
					ids = append(ids, x.ID)
				}
				if len(ids) > 0 {
					f.c.Handle(m("op", "release", "id", ids[rng.Intn(len(ids))]))
				}
			default:
				dt := pick(2.0, 4.0, 15.0, 40.0).(float64)
				f.now += dt
				f.mono += dt
				for _, pid := range pids {
					f.cpu[pid] += rng.Float64() * 8 * dt
				}
				f.busy = rng.Float64() * 12
				f.c.Tick()
			}
			once := f.c.countedOnce()
			for _, x := range f.c.State.Leases {
				if once[x.ID] && len(x.ExclusiveLocks) == 0 {
					t.Fatalf("%s: %s counted once", where(), x.ID)
				}
				if x.Elastic || x.MaxCores > 0 {
					t.Fatalf("%s: %s elastic", where(), x.ID)
				}
			}
			if len(f.c.outOfBusy()) == 0 { // nothing counted once, nor warming (Go's warmup accounting)
				if got := f.c.netBusy(nil); got != max(0, f.c.busy) {
					t.Fatalf("%s: netBusy %v, busy %v", where(), got, f.c.busy)
				}
			}
			assertEq(t, f.c.eps(), 0.0)
			if len(f.resized) != 0 {
				t.Fatalf("%s: resized %v", where(), f.resized)
			}
		}
		for _, e := range f.history() {
			if e["event"] == "resized" || e["event"] == "unfair" {
				t.Fatalf("seed %d: %v", seed, e)
			}
		}
	}
}
