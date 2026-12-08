package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain doubles as the CLI for subprocess tests: with
// AGENT_COORD_TEST_CLI=1 the test binary runs agent-coord itself.
// cliTestMain runs the CLI when a test re-executes this binary as agent-coord
// (called from TestMain in platform_test.go).
func cliTestMain() {
	if os.Getenv("AGENT_COORD_TEST_CLI") == "1" {
		os.Exit(run(os.Args[1:]))
	}
}

func fakeCall(t *testing.T, reply func(req map[string]any) map[string]any) *[]map[string]any {
	t.Helper()
	var calls []map[string]any
	old := callFn
	callFn = func(req map[string]any, _ string, _ float64, _ bool) (map[string]any, error) {
		calls = append(calls, req)
		if reply == nil {
			return map[string]any{}, nil
		}
		return reply(req), nil
	}
	t.Cleanup(func() { callFn = old })
	return &calls
}

func TestParsers(t *testing.T) {
	for text, want := range map[string]int64{"512M": 512 * MiB, "8G": 8 * GiB, "1.5g": 3 * GiB / 2, "2GiB": 2 * GiB,
		"100": 100, " 1K ": 1024, "1T": 1024 * GiB} {
		if got, err := parseSize(text); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v", text, got, err)
		}
	}
	if _, err := parseSize("lots"); err == nil || err.Error() != "not a size: lots (e.g. 512M, 8G)" {
		t.Errorf("parseSize error: %v", err)
	}
	if got, _ := parseExpect("10m"); got != 600 {
		t.Errorf("10m = %v", got)
	}
	if got, _ := parseExpect("1.5h"); got != 5400 {
		t.Errorf("1.5h = %v", got)
	}
	for _, bad := range []string{"0", "-1m", "nan", "forever"} {
		if _, err := parseExpect(bad); err == nil {
			t.Errorf("parseExpect(%q) accepted", bad)
		}
	}
	if d, err := parseDisk("/home:150G"); err != nil || d.path != "/home" || d.size != 150*GiB {
		t.Errorf("parseDisk: %v %v", d, err)
	}
	if d, err := parseDisk(`D:\:2G`); err != nil || d.path != `D:\` || d.size != 2*GiB {
		t.Errorf("parseDisk windows: %v %v", d, err)
	}
	for _, bad := range []string{"150G", ":1G"} {
		if _, err := parseDisk(bad); err == nil {
			t.Errorf("parseDisk(%q) accepted", bad)
		}
	}
}

func TestCheckCLIRoutesAgentAndLabel(t *testing.T) {
	captureOutput(t)
	calls := fakeCall(t, func(map[string]any) map[string]any { return map[string]any{"ok": true} })
	if code := run([]string{"--as", "agent", "check", "--cores", "3", "--mem", "4G", "--label", "compile"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	req := (*calls)[0]
	if req["agent"] != "agent" || req["label"] != "compile" || req["cores"] != 3.0 || req["mem"] != 4*GiB {
		t.Fatalf("request: %v", req)
	}
}

func TestInvalidOptionsAreRefusedBeforeCallingTheService(t *testing.T) {
	for _, argv := range [][]string{
		{"run", "--reserve", "--cores=1", "--mem=1G", "--label=x", "--", "true"},
		{"hold", "--reserve", "--io", "--expect=1m", "--label=x", "--pid=1"},
		{"hold", "--reserve", "--expect=1m", "--label=x", "--pid=1", "--owner-pid=1"},
		{"run", "--priority=urgent", "--cores=1", "--mem=1G", "--label=x", "--", "true"},
		{"hold", "--priority=ship", "--cores=1", "--mem=1G", "--label=x", "--pid=1"},
		{"run", "--cores=1", "--label=x", "--", "true"},
		{"run", "--cores=1", "--mem=1G", "--", "true"},
		{"run", "--cores=1", "--mem=1G", "--label=x", "--exclusive", "--exclusive-lock=gpu", "--", "true"},
		{"run", "--cores=1", "--mem=1G", "--label=x", "--detach", "--", "true"},
		{"hold", "--cores=1", "--mem=1G", "--label=x"},
		{"hold", "--label=watch:x", "--pid=1", "--owner-pid=2", "--cores=1", "--expect=1m"},
		{"check", "--mem", "lots"},
		{"status", "--bogus"},
		{"bogus"},
	} {
		_, errs := captureOutput(t)
		calls := fakeCall(t, nil)
		if code := run(append([]string{"--as", "a"}, argv...)); code != 2 {
			t.Errorf("%v: exit %d (%s)", argv, code, errs)
		}
		if len(*calls) != 0 {
			t.Errorf("%v: called the service", argv)
		}
		if !strings.Contains(errs.String(), "error: ") {
			t.Errorf("%v: stderr %q", argv, errs)
		}
	}
}

func TestValidationMessages(t *testing.T) {
	for argv, want := range map[string]string{
		"run --cores=1 --label=x -- true":                 "--cores and --mem are required without --io",
		"hold --io --label=x":                             "hold requires --pid, --pidfile or --unit",
		"run --io --label=x --detach -- true":             "run --detach and --unit NAME must be used together",
		"run --io --label=x --reserve -- true":            "--reserve counts cores in full; drop --io",
		"run --cores=1 --mem=1G --label=x --reserve -- x": "--reserve needs --expect",
		"hold --label=w --pid=1 --owner-pid=2 --io":       "watchers do not take compute lease options",
		"hold --label=w --pidfile=p --owner-pid=2":        "watchers require --pid",
		"run --cores=1 --mem=1G -- true":                  "the following arguments are required: --label",
		"send hi":                                         "the following arguments are required: --to",
		"phase":                                           "one of the arguments --exclusive-lock --release is required",
		"check --io --priority=urgent":                    "argument --priority: invalid choice: 'urgent'",
		"check --io --cores=x":                            "argument --cores: not cores: x",
		"check --io --expect=0":                           "positive",
	} {
		_, errs := captureOutput(t)
		fakeCall(t, nil)
		if code := run(append([]string{"--as", "a"}, strings.Fields(argv)...)); code != 2 || !strings.Contains(errs.String(), want) {
			t.Errorf("%s: exit %d, stderr %q; want %q", argv, code, errs, want)
		}
	}
}

func TestOptionForms(t *testing.T) {
	a, err := parseArgs([]string{"--as=me", "run", "--cores", "2", "--mem=1G", "--label", "x", "--lock=a",
		"--lock", "b", "--disk=/:1G", "--expect", "10m", "--exclusive-lock=gpu", "cmd", "--cores", "9"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Agent != "me" || *a.Cores != 2 || *a.Mem != GiB || strings.Join(a.Lock, ",") != "a,b" ||
		len(a.Disk) != 1 || *a.Expect != 600 || a.ExclusiveLock[0] != "gpu" ||
		strings.Join(a.Command, " ") != "cmd --cores 9" {
		t.Fatalf("args: %+v", a)
	}
	a, err = parseArgs([]string{"run", "--io", "--label=-label", "--", "--not-an-option"})
	if err != nil || a.Label != "-label" || strings.Join(a.Command, " ") != "--not-an-option" {
		t.Fatalf("args: %+v %v", a, err)
	}
	a, err = parseArgs([]string{"run", "--cores=1", "--mem=12G", "--peak", "4G", "--label", "x", "--", "true"})
	if err != nil || a.Peak == nil || *a.Peak != 4*GiB || leaseRequest(a, 1)["peak"] != 4*GiB {
		t.Fatalf("--peak: %v %v", a, err)
	}
	a, err = parseArgs([]string{"history", "--peaks"})
	if err != nil || a.Peaks == nil || *a.Peaks != "" || a.Last != 10 {
		t.Fatalf("peaks: %+v %v", a, err)
	}
	a, err = parseArgs([]string{"history", "--peaks", "gate:", "--json"})
	if err != nil || *a.Peaks != "gate:" || !a.JSON {
		t.Fatalf("peaks prefix: %+v %v", a, err)
	}
	a, err = parseArgs([]string{"send", "--to", "b", "hello", "there"})
	if err != nil || strings.Join(a.Text, " ") != "hello there" {
		t.Fatalf("send: %+v %v", a, err)
	}
	if _, err := parseArgs([]string{"phase", "--exclusive-lock", "gpu", "--release", "gpu"}); err == nil {
		t.Fatal("phase accepted both")
	}
}

func TestHelp(t *testing.T) {
	for _, argv := range [][]string{nil, {"help"}, {"--help"}, {"-h"}, {"run", "--help"}} {
		o, _ := captureOutput(t)
		if code := run(argv); code != 0 || !strings.HasPrefix(o.String(), "agent-coord - share this computer") {
			t.Errorf("%v: exit %d", argv, code)
		}
	}
}

func useGOOS(t *testing.T, name string) {
	old := goos
	goos = name
	t.Cleanup(func() { goos = old })
}

func fakeDetach(t *testing.T, onRun func(argv []string)) *[][]string {
	var runs [][]string
	oldRun, oldOut := runCommand, commandOutput
	runCommand = func(argv []string, _ time.Duration) error {
		runs = append(runs, argv)
		if onRun != nil {
			onRun(argv)
		}
		return nil
	}
	commandOutput = func([]string, time.Duration) (string, error) { return "--expand-environment", nil }
	t.Cleanup(func() { runCommand, commandOutput = oldRun, oldOut })
	return &runs
}

func TestDetachedRunKeepsPriorityAndOptOuts(t *testing.T) {
	useGOOS(t, "linux")
	captureOutput(t)
	runs := fakeDetach(t, nil)
	code := run([]string{"--as", "a", "run", "--priority=ship", "--cores=1", "--mem=1G", "--label=x", "--shared-tmp",
		"--core-dumps", "--notify-on-fail=boss", "--detach", "--unit=bench", "--", "true"})
	if code != 0 || len(*runs) != 1 {
		t.Fatalf("exit %d, runs %v", code, *runs)
	}
	argv := strings.Join((*runs)[0], " ")
	for _, want := range []string{"systemd-run --user --collect --unit=bench", "--expand-environment=no",
		"--priority=ship", "--shared-tmp", "--core-dumps", "--notify-on-fail=boss", "--managed-unit=bench", "-- true"} {
		if !strings.Contains(argv, want) {
			t.Errorf("missing %q in %s", want, argv)
		}
	}
}

func TestDetachedRunEscapesDollarsWithoutExpandEnvironment(t *testing.T) {
	useGOOS(t, "linux")
	captureOutput(t)
	runs := fakeDetach(t, nil)
	commandOutput = func([]string, time.Duration) (string, error) { return "old systemd-run", nil }
	run([]string{"--as", "a", "run", "--io", "--label=x", "--detach", "--unit=bench", "--", "echo", "$HOME"})
	argv := (*runs)[0]
	if argv[len(argv)-1] != "$$HOME" || strings.Contains(strings.Join(argv, " "), "--expand-environment") {
		t.Fatalf("argv: %v", argv)
	}
}

func TestLaunchdBootstrapsAPrivateNamedJob(t *testing.T) {
	useGOOS(t, "darwin")
	root := t.TempDir()
	t.Setenv("AGENT_COORD_RUNTIME_DIR", filepath.Join(root, "runtime"))
	t.Setenv("AGENT_COORD_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("UNRELATED_ENV", "do not forward")
	oldState := StateFile
	StateFile = filepath.Join(root, "state.json")
	t.Cleanup(func() { StateFile = oldState })
	var plist string
	o, _ := captureOutput(t)
	fakeDetach(t, func(argv []string) {
		data, err := os.ReadFile(argv[len(argv)-1])
		if err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(argv[len(argv)-1])
		if info.Mode().Perm() != 0o600 && !windows { // no Unix modes on Windows
			t.Errorf("plist mode %v", info.Mode())
		}
		plist = string(data)
	})
	code := run([]string{"--as", "driver", "run", "--io", "--label=-label", "--detach", "--unit", "bench",
		"--allow-archive", "--", "driver", "text with spaces"})
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	dir, _ := os.Getwd()
	for _, want := range []string{"<key>Label</key>\n\t<string>bench</string>", "<string>--label=-label</string>",
		"<string>driver</string>\n\t\t<string>text with spaces</string>\n\t</array>",
		"<string>" + xmlEscape(dir) + "</string>", filepath.Join(root, "units", "bench.log"),
		"<key>AGENT_COORD_RUNTIME_DIR</key>", "<key>AGENT_COORD_STATE_DIR</key>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	if strings.Contains(plist, "UNRELATED_ENV") {
		t.Error("forwarded an unrelated variable")
	}
	if left, _ := filepath.Glob(filepath.Join(root, "units", "*.plist")); len(left) != 0 {
		t.Errorf("plist left behind: %v", left)
	}
	if !strings.Contains(o.String(), "detached: bench") {
		t.Errorf("stdout: %s", o)
	}
}

type fakeChild struct{ code int }

func (c fakeChild) Wait() int              { return c.code }
func (c fakeChild) Signal(os.Signal) error { return nil }
func (c fakeChild) Kill() error            { return nil }
func (c fakeChild) Pid() int               { return 0 } // never a real process: run caps its tree

func runCLI(t *testing.T, code int, flags ...string) (int, []map[string]any, []string, int, string) {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "L1")
	os.Mkdir(tmp, 0o700)
	setConst(t, &RuntimeDir, t.TempDir()) // the lease file: never the live service's directory
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["op"] == "acquire" {
			return map[string]any{"id": "L1", "state": "granted", "tmp": tmp}
		}
		return map[string]any{}
	})
	var env []string
	oldSpawn, oldCores, oldOwned := spawnFn, noCoreDumpsFn, ownedDirFn
	noCores := 0
	spawnFn = func(cmd []string, cores float64, mem int64, e []string, _ SpawnOptions) (child, func(), error) {
		env = e
		return fakeChild{code}, nil, nil
	}
	noCoreDumpsFn = func() { noCores++ }
	ownedDirFn = func(string) bool { return true }
	t.Cleanup(func() { spawnFn, noCoreDumpsFn, ownedDirFn = oldSpawn, oldCores, oldOwned })
	captureOutput(t)
	result := run(append(append([]string{"--as", "a", "run", "--cores=1", "--mem=1G", "--label=x"}, flags...), "--", "true"))
	return result, *calls, env, noCores, tmp
}

func TestRunDefaults(t *testing.T) {
	t.Setenv("JAVA_TOOL_OPTIONS", "-Xss1m")
	result, calls, env, noCores, tmp := runCLI(t, -6)
	if result != 134 {
		t.Fatalf("exit %d", result)
	}
	if calls[0]["private_tmp"] != true || calls[0]["repo"] == nil {
		t.Fatalf("acquire: %v", calls[0])
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		if getEnv(env, key) != tmp {
			t.Errorf("%s = %q", key, getEnv(env, key))
		}
	}
	if getEnv(env, "COMPUTE_LEASE_CORES") != "1" ||
		getEnv(env, "JAVA_TOOL_OPTIONS") != "-Xss1m -XX:MaxRAM=1073741824 -XX:MaxRAMPercentage=60" {
		t.Errorf("env: %v", env)
	}
	if noCores != 1 {
		t.Errorf("no_core_dumps called %d times", noCores)
	}
	last := calls[len(calls)-1]
	if last["op"] != "release" || last["code"] != 134 || last["signal"] != 6 {
		t.Fatalf("release: %v", last)
	}
}

func TestRunOptOuts(t *testing.T) {
	result, calls, _, noCores, _ := runCLI(t, 0, "--shared-tmp", "--core-dumps")
	if result != 0 || calls[0]["private_tmp"] != false || noCores != 0 {
		t.Fatalf("exit %d, acquire %v, no_core_dumps %d", result, calls[0], noCores)
	}
	if _, ok := calls[len(calls)-1]["signal"]; ok {
		t.Fatal("signal reported for a clean exit")
	}
}

func TestRunGivesUpAfterMaxWait(t *testing.T) {
	calls := fakeCall(t, func(req map[string]any) map[string]any {
		if req["op"] == "acquire" {
			return map[string]any{"id": "L1", "state": "waiting", "reason": "busy"}
		}
		return map[string]any{"state": "waiting", "reason": "busy"}
	})
	old := Poll
	Poll = 0.01
	t.Cleanup(func() { Poll = old })
	setConst(t, &RuntimeDir, t.TempDir())
	_, errs := captureOutput(t)
	if code := run([]string{"--as", "a", "run", "--io", "--label=x", "--max-wait=0.05s", "--", "true"}); code != 75 {
		t.Fatalf("exit %d", code)
	}
	var why []any
	for _, c := range *calls {
		if c["op"] == "release" {
			why = append(why, c["why"])
		}
	}
	if len(why) == 0 || why[0] != "max-wait" || !strings.Contains(errs.String(), "gave up waiting") {
		t.Fatalf("releases %v, stderr %s", why, errs)
	}
}

func TestStatusText(t *testing.T) {
	now := float64(time.Now().Unix())
	fakeCall(t, func(map[string]any) map[string]any {
		var s map[string]any
		json.Unmarshal([]byte(`{"capacity": {"cores": 8, "mem": 12884901888, "reserve": 4294967296},
			"free": {"cores": 6.5, "mem": 11811160064}, "load": [1.25, 0.5, 0],
			"leases": [{"id": "L3", "agent": "a", "label": "stream", "cores": 1, "mem": 536870912,
				"pid": 42, "io": true, "measured_cores": 0.25, "claimed_mem": 1073741824,
				"exclusive": false, "asked": `+g(now-120)+`, "granted": `+g(now-60)+`}],
			"queue": [{"id": "L4", "agent": "b", "label": "big", "cores": 16, "mem": 1073741824, "pid": 7,
				"exclusive": true, "asked": `+g(now)+`, "reason": "8 cores free", "locks": ["gpu"]}],
			"vms": [], "locks": {}, "watchers": [], "disks": {}, "unleased_cores": 0,
			"busy_cores": 1.5, "available": 8589934592}`), &s)
		return s
	})
	o, _ := captureOutput(t)
	if code := run([]string{"--as", "a", "status"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	want := []string{
		"8 cores, 12.0G for leases (4.0G kept back); free 6.5 cores, 11.0G; load 1.2 0.5 0.0",
		"memory actually available now: 8.0G (leases need theirs plus 4.0G of it)",
		"  L3     held    1-core cap, 0.25 used   1.0G     1 min  a: stream io (pid 42)",
		"  L4     waiting   16 cores   1.0G     0 min  b: big EXCLUSIVE locks gpu (pid 7) -- 8 cores free",
		"cores busy now (measured): 1.5 of 8; CPU admission uses this;",
	}
	for _, line := range want {
		if !strings.Contains(o.String(), line) {
			t.Errorf("missing %q in\n%s", line, o)
		}
	}
}

// ---------------------------------------------------------------- service

func shortTempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "ac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// cliProcess runs the test binary as agent-coord against dir's service.
func cliProcess(t *testing.T, dir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_CLI=1", "AGENT_COORD_RUNTIME_DIR="+dir,
		"AGENT_COORD_STATE_DIR="+dir)
	var o, e strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return o.String(), e.String(), code
}

func TestUnreachableServiceIsExplained(t *testing.T) {
	dir := shortTempDir(t)
	_, errs, code := cliProcess(t, dir, "status")
	if code == 0 || !strings.Contains(errs, "the service isn't reachable") || !strings.Contains(errs, startHint()) {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
}

// startService runs a service in-process on a temporary socket, with fixed
// measurements; it skips the test while the coordinator is a stub.
func startTestService(t *testing.T) string {
	t.Helper()
	if windows {
		t.Skip("Unix socket service test")
	}
	probe := newCoordinator(filepath.Join(t.TempDir(), "state.json"), Options{})
	if probe.Handle(map[string]any{"op": "ping"})["pid"] == nil {
		t.Skip("coordinator not implemented yet (stub)")
	}
	dir := shortTempDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	captureOutput(t)
	go func() {
		done <- serveContext(ctx, filepath.Join(dir, "sock"), filepath.Join(dir, "state.json"), Options{
			Measure:  func() Sample { return Sample{Available: 64 * GiB} },
			Capacity: func() (float64, int64) { return 8, 16 * GiB },
		}, ready)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("service did not start")
	}
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return dir
}

func spawnWorks() bool {
	p, closer, err := spawnLimited([]string{"true"}, 1, 64*MiB, os.Environ(), SpawnOptions{})
	if closer != nil {
		closer()
	}
	if err != nil || p == nil {
		return false
	}
	p.Wait()
	return true
}

func TestServiceMessagesRoundTrip(t *testing.T) {
	dir := startTestService(t)
	if _, errs, code := cliProcess(t, dir, "--as", "a", "send", "--to", "b", "hello"); code != 0 {
		t.Fatalf("send: %d %s", code, errs)
	}
	if o, _, _ := cliProcess(t, dir, "--as", "b", "inbox"); !strings.Contains(o, "a -> b: hello") {
		t.Fatalf("inbox: %s", o)
	}
	if o, _, _ := cliProcess(t, dir, "--as", "b", "inbox"); !strings.Contains(o, "no new messages") {
		t.Fatalf("second inbox: %s", o)
	}
}

func TestServiceIODefaultsAndHistoryRoundTrip(t *testing.T) {
	dir := startTestService(t)
	if _, errs, code := cliProcess(t, dir, "check", "--io"); code != 0 {
		t.Fatalf("check --io: %d %s", code, errs)
	}
	if _, _, code := cliProcess(t, dir, "check", "--mem", "512M"); code == 0 {
		t.Fatal("check without --cores passed")
	}
	if _, errs, code := cliProcess(t, dir, "check", "--cores", "1", "--mem", "64M", "--expect", "0"); code == 0 ||
		!strings.Contains(errs, "positive") {
		t.Fatalf("expect 0: %d %s", code, errs)
	}
	if _, errs, code := cliProcess(t, dir, "hold", "--io", "--label", "stream", "--pid", itoa(os.Getpid())); code != 0 {
		t.Fatalf("hold: %d %s", code, errs)
	}
	o, _, _ := cliProcess(t, dir, "status")
	if !strings.Contains(o, "1-core cap") || !strings.Contains(o, "stream io") {
		t.Fatalf("status: %s", o)
	}
	o, _, _ = cliProcess(t, dir, "status", "--json")
	var status map[string]any
	if err := json.Unmarshal([]byte(o), &status); err != nil || len(status["leases"].([]any)) != 1 {
		t.Fatalf("status --json: %v %s", err, o)
	}
	o, _, _ = cliProcess(t, dir, "history", "--json")
	lines := strings.Split(strings.TrimSpace(o), "\n")
	for _, line := range lines {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil || e["io"] != true || e["mem"] != float64(GiB/2) {
			t.Fatalf("history line %q: %v", line, err)
		}
	}
}

func TestServiceRunReturnsTheCommandsExitCode(t *testing.T) {
	dir := startTestService(t)
	if !spawnWorks() {
		t.Skip("spawnLimited not implemented yet (stub)")
	}
	o, errs, code := cliProcess(t, dir, "--as", "t", "run", "--cores", "1", "--mem", "256M", "--label", "echo",
		"--", "sh", "-c", `echo "$COMPUTE_LEASE_CORES"; exit 3`)
	if code != 3 || strings.TrimSpace(o) != "1" {
		t.Fatalf("exit %d, stdout %q, stderr %s", code, o, errs)
	}
	o, _, _ = cliProcess(t, dir, "history", "--json")
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(o), "\n") {
		var e map[string]any
		json.Unmarshal([]byte(line), &e)
		events = append(events, str(e["event"]))
		if e["event"] == "ended" && e["code"] != 3.0 {
			t.Errorf("ended: %v", e)
		}
	}
	if strings.Join(events, ",") != "requested,started,ended" {
		t.Fatalf("events: %v", events)
	}
	if o, _, _ := cliProcess(t, dir, "history", "--since", "1h"); !strings.Contains(o, "ended") {
		t.Fatalf("history text: %s", o)
	}
	if o, _, _ := cliProcess(t, dir, "status", "--json"); !strings.Contains(o, `"leases": []`) {
		t.Fatalf("lease left: %s", o)
	}
}

func TestServiceRunForwardsSignals(t *testing.T) {
	dir := startTestService(t)
	if windows || !spawnWorks() {
		t.Skip("needs Unix signals and a real spawnLimited")
	}
	cmd := exec.Command(os.Args[0], "--as", "t", "run", "--cores", "1", "--mem", "64M", "--label", "sleep",
		"--", "sh", "-c", "trap 'exit 9' TERM; sleep 30 & wait")
	cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_CLI=1", "AGENT_COORD_RUNTIME_DIR="+dir,
		"AGENT_COORD_STATE_DIR="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	cmd.Process.Signal(syscall.SIGTERM)
	err := cmd.Wait()
	exit, _ := err.(*exec.ExitError)
	if exit == nil || exit.ExitCode() != 9 {
		t.Fatalf("wait: %v", err)
	}
}

func itoa(n int) string { return strings.TrimSpace(g(float64(n))) }

func TestServiceRunNotifiesOnFailure(t *testing.T) {
	dir := startTestService(t)
	if !spawnWorks() {
		t.Skip("spawnLimited not implemented yet (stub)")
	}
	_, errs, code := cliProcess(t, dir, "--as", "worker", "run", "--cores", "1", "--mem", "64M",
		"--label", "long job", "--notify-on-fail", "boss", "--", "sh", "-c", "exit 3")
	if code != 3 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	inbox, _, _ := cliProcess(t, dir, "--as", "boss", "inbox")
	if !strings.Contains(inbox, "FAILED: long job") || !strings.Contains(inbox, "exit 3") {
		t.Fatalf("inbox: %q", inbox)
	}
	_, errs, code = cliProcess(t, dir, "--as", "worker", "run", "--cores", "1", "--mem", "64M",
		"--label", "ok job", "--notify-on-fail", "boss", "--", "true")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	if inbox, _, _ := cliProcess(t, dir, "--as", "boss", "inbox"); strings.Contains(inbox, "FAILED") {
		t.Fatalf("success sent a notice: %q", inbox)
	}
}

func TestDetachedUnitsRunTheStableLauncher(t *testing.T) {
	dir := t.TempDir()
	versioned := filepath.Join(dir, "agent-coord-abc123", "agent-coord")
	os.MkdirAll(filepath.Dir(versioned), 0o700)
	os.WriteFile(versioned, []byte("#!/bin/sh\n"), 0o700)
	launcher := filepath.Join(dir, "bin", "agent-coord")
	os.MkdirAll(filepath.Dir(launcher), 0o700)
	if err := os.Symlink(versioned, launcher); err != nil {
		t.Skip("no symlinks here")
	}
	other := filepath.Join(dir, "other")
	os.WriteFile(other, []byte("x"), 0o700)
	if got := stablePath(versioned, []string{other, launcher}); got != launcher {
		t.Fatalf("got %s, want the launcher", got)
	}
	if got := stablePath(versioned, []string{other, "relative/agent-coord"}); got != versioned {
		t.Fatalf("got %s, want the binary itself", got)
	}
}
