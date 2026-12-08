package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// child is a started job: Wait returns Popen.wait()'s code (negative for a
// signal death).
type child interface {
	Wait() int
	Signal(sig os.Signal) error
	Kill() error
	Pid() int
}

// procChild is a job this client started, pinned by its os.Process (which
// never signals a reaped, reused PID) and checked by checkSignal.
type procChild struct {
	p     *os.Process
	start string // processIdentity at spawn
}

func (c procChild) Pid() int { return c.p.Pid }
func (c procChild) Signal(sig os.Signal) error {
	if err := checkSignal(c.p.Pid, c.start); err != nil {
		return err
	}
	return c.p.Signal(sig)
}
func (c procChild) Kill() error {
	if err := checkSignal(c.p.Pid, c.start); err != nil {
		return err
	}
	return c.p.Kill()
}
func (c procChild) Wait() int {
	state, err := c.p.Wait()
	if err != nil || state == nil {
		return 1
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return state.ExitCode()
}

// hasScopesFn is hasScopes, replaceable in tests.
var hasScopesFn = hasScopes

// spawnFn is spawnLimited behind the child interface, replaceable in tests.
var spawnFn = func(cmd []string, cores float64, mem int64, env []string, opts SpawnOptions) (child, func(), error) {
	p, closer, err := spawnLimited(cmd, cores, mem, env, opts)
	if err != nil {
		return nil, closer, err
	}
	if p == nil {
		return nil, closer, errors.New("no process started")
	}
	return procChild{p, processIdentity(p.Pid)}, closer, nil
}

// Commands of detached runs, replaceable in tests.
var (
	runCommand = func(argv []string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("command %q: %w", argv, err)
		}
		return nil
	}
	commandOutput = func(argv []string, timeout time.Duration) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		data, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
		return string(data), err
	}
	executable = stableExecutable
)

var errInterrupted = errors.New("interrupted")

// waitFor polls the lease until it is granted.
func waitFor(leaseID string, reply map[string]any, maxWait *float64, interrupted <-chan struct{}) (map[string]any, error) {
	var deadline time.Time
	if maxWait != nil {
		deadline = time.Now().Add(time.Duration(*maxWait * float64(time.Second)))
	}
	said, saidAt, first := "", time.Time{}, true
	for reply["state"] == "waiting" {
		reason := str(reply["reason"])
		// Free capacity changes by the second: repeat at most once a minute.
		if first || (reason != said && time.Since(saidAt) > time.Minute) {
			errln("agent-coord: %s waiting: %s", leaseID, reason)
			said, saidAt, first = reason, time.Now(), false
		}
		if maxWait != nil && time.Now().After(deadline) {
			if _, err := callFn(map[string]any{"op": "release", "id": leaseID, "why": "max-wait"}, "", 120, true); err != nil {
				return nil, err
			}
			errln("agent-coord: gave up waiting")
			return nil, &exitError{code: 75}
		}
		select {
		case <-interrupted:
			return nil, errInterrupted
		case <-time.After(time.Duration(Poll * float64(time.Second))):
		}
		var err error
		if reply, err = callFn(map[string]any{"op": "poll", "id": leaseID}, "", 120, true); err != nil {
			return nil, err
		}
	}
	if reply["state"] != "granted" {
		return nil, fail("agent-coord: lease %s vanished", leaseID)
	}
	return reply, nil
}

func envKeyMatches(kv, key string) bool {
	k, _, _ := strings.Cut(kv, "=")
	return k == key || (windows && strings.EqualFold(k, key))
}

// setEnv sets key=value in env, replacing any earlier value.
func setEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !envKeyMatches(kv, key) {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+value)
}

func getEnv(env []string, key string) string {
	for _, kv := range env {
		if envKeyMatches(kv, key) {
			_, v, _ := strings.Cut(kv, "=")
			return v
		}
	}
	return ""
}

func cmdRun(a *Args) (int, error) {
	command := a.Command
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return 0, fail("agent-coord run: give the command after --")
	}
	if !a.AllowArchive {
		if bad := archiveWrites(command, cwd(), archiveMounts()); len(bad) > 0 {
			return 0, fail("%s", "agent-coord: the HDD archive pool holds reference archives only; run "+
				"heavy work on the SSDs (/home, /mnt/Windows). This command would work "+
				"or write there: "+strings.Join(bad, "; ")+". Reading inputs from it is "+
				"fine. Override with --allow-archive (e.g. archiving a finished result).")
		}
	}
	if a.Detach {
		return 0, detachedRun(a, command)
	}
	pid := getpid()
	inSystemd := a.ManagedUnit != "" && goos == "linux"
	if inSystemd && unitPID(a.ManagedUnit) != pid {
		return 0, fail("agent-coord: managed run must be the named systemd service's main process")
	}
	req := leaseRequest(a, pid)
	req["run_unit"] = nilIfEmpty(a.ManagedUnit)
	req["private_tmp"] = PrivateTmp && !a.SharedTmp
	// Only a command in a scope of its own can be resized while it runs.
	req["resizable"] = a.MaxCores != nil && !inSystemd && hasScopesFn()
	reply, err := request(req)
	if err != nil {
		return 0, err
	}
	warnSize(reply)
	leaseID := str(reply["id"])

	var (
		mu           sync.Mutex
		job          child
		running      bool
		caps         Caps
		stoppingUnit bool
		once         sync.Once
	)
	interrupted := make(chan struct{})
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case sig := <-sigs:
				mu.Lock()
				stoppingUnit = a.ManagedUnit != "" && sig == syscall.SIGTERM
				if job != nil && running {
					if caps != nil {
						caps.Resume() // a stopped job cannot act on the signal
					}
					if !windows {
						_ = job.Signal(sig)
					} else if sig == syscall.SIGTERM {
						_ = job.Kill()
					}
					// Windows: Ctrl+C/Ctrl+Break reach the child through the console.
				} else {
					once.Do(func() { close(interrupted) })
				}
				mu.Unlock()
			}
		}
	}()

	end := map[string]any{}
	defer func() {
		mu.Lock()
		stopping := stoppingUnit
		mu.Unlock()
		if !stopping {
			release := map[string]any{"op": "release", "id": leaseID}
			for k, v := range end {
				release[k] = v
			}
			_, _ = callFn(release, "", 120, true)
		}
	}()
	interrupt := func() (int, error) {
		end["code"], end["why"] = 130, "interrupted"
		return 130, nil
	}

	granted, err := waitFor(leaseID, reply, a.MaxWait, interrupted)
	if errors.Is(err, errInterrupted) {
		return interrupt()
	}
	if err != nil {
		return 0, err
	}
	cores := grantedCores(granted, a.cores())
	low, high := a.cores(), a.cores()
	rangeText := ""
	if a.MaxCores != nil {
		high = *a.MaxCores
		rangeText = fmt.Sprintf(" of %s:%s", g(low), g(high))
	}
	errln("agent-coord: %s started (%s cores%s, %s)", leaseID, g(cores), rangeText, human(float64(a.mem())))
	leaseFile := leaseFilePath(leaseID, pid)
	info := leaseInfo{Lease: leaseID, Min: low, Max: high, Granted: cores, Reason: "granted", Time: round(nowFn(), 1)}
	if err := writeLeaseFile(leaseFile, info); err != nil {
		errln("agent-coord: %s: lease file: %v", leaseID, err)
	}
	defer removeLeaseFile(leaseFile)
	env := setEnv(os.Environ(), "COMPUTE_LEASE_CORES", strconv.Itoa(max(int(cores), 1)))
	env = setEnv(env, "COMPUTE_LEASE_MIN", g(low))
	env = setEnv(env, "COMPUTE_LEASE_MAX", g(high))
	env = setEnv(env, "COMPUTE_LEASE_FILE", leaseFile)
	// JVMs size their heap from the host's RAM, not the scope's limit, and
	// get killed at it: tell them the lease's memory (heap up to 60% of it).
	java := fmt.Sprintf("-XX:MaxRAM=%d -XX:MaxRAMPercentage=60", a.mem())
	env = setEnv(env, "JAVA_TOOL_OPTIONS", strings.TrimSpace(getEnv(env, "JAVA_TOOL_OPTIONS")+" "+java))
	// A private temp directory the service made at the grant and removes
	// when the lease ends (a job killed at its memory cap never runs its own
	// cleanup). Older services send none.
	if tmp := str(granted["tmp"]); tmp != "" && ownedDirFn(tmp) {
		for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
			env = setEnv(env, key, tmp)
		}
	}
	if !(a.CoreDumps || CoreDumps) {
		noCoreDumpsFn()
	}
	opts := SpawnOptions{Unit: fmt.Sprintf("%s%s-%d", ScopePrefix, leaseID, pid)}
	elastic := truthy(granted["elastic"])
	if scope := str(granted["scope"]); scope != "" {
		// The service names the scope (and resizes it by that name).
		if !anyScope.MatchString(scope) {
			return 0, fail("agent-coord: bad scope name %s", quoteText(scope))
		}
		opts.Unit = strings.TrimSuffix(scope, ".scope")
	}
	if a.MaxCores != nil && !elastic {
		errln("agent-coord: %s cannot be resized (no systemd scope); it keeps %s cores", leaseID, g(cores))
	}
	if inSystemd {
		opts = SpawnOptions{NoScope: true}
	} else if windows && a.ManagedUnit != "" {
		opts = SpawnOptions{Stdout: os.Stdout, Stderr: os.Stderr}
	}
	select {
	case <-interrupted:
		return interrupt()
	default:
	}
	mu.Lock()
	started, closer, err := spawnFn(command, cores, a.mem(), env, opts)
	if err != nil {
		mu.Unlock()
		return 0, fail("agent-coord: could not run %s: %v", command[0], err)
	}
	if closer != nil {
		defer closer()
	}
	job, running = started, true
	if darwin && DarwinCaps {
		caps = startCaps(job.Pid(), cores, a.mem(), capsNotice(a, leaseID))
	}
	mu.Unlock()
	stopFollowing := make(chan struct{})
	var following sync.WaitGroup
	if elastic {
		following.Add(2)
		go func() {
			defer following.Done()
			reportScopeReady(leaseID, job.Pid(), opts.Unit+".scope", stopFollowing)
		}()
		go func() {
			defer following.Done()
			signal := func(int) error { return job.Signal(notifySignal) }
			if notifySignal == nil {
				signal = nil
			}
			followGrant(leaseID, job.Pid(), leaseFile, info, a.NotifySignal, stopFollowing,
				time.Duration(Poll*float64(time.Second)), signal)
		}()
	}
	code := job.Wait()
	close(stopFollowing)
	following.Wait()
	mu.Lock()
	running = false
	mu.Unlock()
	if caps != nil {
		caps.Close()
	}
	why := ""
	if caps != nil && caps.Why() != "" {
		end["why"] = caps.Why()
		why = fmt.Sprintf("stopped over --mem %s", human(float64(a.mem())))
		errln("agent-coord: %s was stopped for using more than --mem %s (peak %s); lease more",
			leaseID, human(float64(a.mem())), human(float64(caps.Peak())))
	} else if code == -9 {
		why = fmt.Sprintf("killed (memory over --mem %s?)", human(float64(a.mem())))
		errln("agent-coord: %s was killed; if it used more than --mem %s, lease more", leaseID, human(float64(a.mem())))
	}
	if code < 0 {
		end["signal"] = -code
		if why == "" {
			why = fmt.Sprintf("signal %d", -code)
		}
		code = 128 - code
	}
	end["code"] = code
	if code != 0 && a.NotifyOnFail != "" {
		if why == "" {
			why = fmt.Sprintf("exit %d", code)
		}
		notifyFailure(a, leaseID, why)
	}
	return code, nil
}

// notifyFailure tells --notify-on-fail's recipients that the command failed,
// so an unattended job's failure doesn't sit unnoticed in a log.
func notifyFailure(a *Args, leaseID, why string) {
	text := fmt.Sprintf("FAILED: %s (%s, %s) in %s", a.Label, leaseID, why, cwd())
	if _, err := request(map[string]any{"op": "send", "agent": a.Agent, "cwd": cwd(), "to": a.NotifyOnFail,
		"text": text}); err != nil {
		errln("agent-coord: could not send the failure notice: %s", text)
	}
}

// capsNotice reports a cap acting on stderr and in the running agent's inbox.
func capsNotice(a *Args, leaseID string) func(kind, text string) {
	verbs := map[string]string{"warn": "warning", "term": "stopping", "kill": "killing",
		"throttle": "throttling", "unthrottle": "no longer throttling"}
	return func(kind, text string) {
		verb, ok := verbs[kind]
		if !ok {
			verb = kind
		}
		line := fmt.Sprintf("agent-coord: %s %s (%s): %s", verb, leaseID, a.Label, text)
		errln("%s", line)
		if kind == "warn" || kind == "term" || kind == "throttle" {
			_, _ = request(map[string]any{"op": "notice", "id": leaseID,
				"text": strings.TrimPrefix(line, "agent-coord: ")})
		}
	}
}

func floatArg(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// detachedRun starts this same run as a systemd unit, a launchd job or a
// detached Windows process that outlives the caller.
func detachedRun(a *Args, command []string) error {
	unit, err := unitName(a.Unit)
	if err != nil {
		return fail("agent-coord: %v", err)
	}
	wrap := func(err error) error {
		return fail("agent-coord: could not start detached unit %s: %v", unit, err)
	}
	exe, err := executable()
	if err != nil {
		return wrap(err)
	}
	coresArg := floatArg(a.cores())
	if a.MaxCores != nil {
		coresArg += ":" + floatArg(*a.MaxCores)
	}
	worker := []string{exe, "--as=" + a.Agent, "run", "--label=" + a.Label, "--cores=" + coresArg,
		fmt.Sprintf("--mem=%d", a.mem()), "--headroom=" + floatArg(a.Headroom), "--managed-unit=" + unit}
	for _, f := range []struct {
		on   bool
		name string
	}{{a.IO, "io"}, {a.Exclusive, "exclusive"}, {a.AllowArchive, "allow-archive"}, {a.Reserve, "reserve"},
		{a.SharedTmp, "shared-tmp"}, {a.CoreDumps, "core-dumps"}} {
		if f.on {
			worker = append(worker, "--"+f.name)
		}
	}
	if a.Expect != nil {
		worker = append(worker, fmt.Sprintf("--expect=%fs", *a.Expect))
	}
	if a.MaxWait != nil {
		worker = append(worker, fmt.Sprintf("--max-wait=%fs", *a.MaxWait))
	}
	if a.Priority != "" {
		worker = append(worker, "--priority="+a.Priority)
	}
	if a.NotifyOnFail != "" {
		worker = append(worker, "--notify-on-fail="+a.NotifyOnFail)
	}
	if a.Peak != nil {
		worker = append(worker, fmt.Sprintf("--peak=%d", *a.Peak))
	}
	if a.FromReservation != "" {
		worker = append(worker, "--from-reservation="+a.FromReservation)
	}
	if a.Project != "" && a.Project != a.Repo {
		worker = append(worker, "--project="+a.Project)
	}
	for _, name := range a.Lock {
		worker = append(worker, "--lock="+name)
	}
	for _, name := range a.ExclusiveLock {
		worker = append(worker, "--exclusive-lock="+name)
	}
	for _, d := range a.Disk {
		worker = append(worker, fmt.Sprintf("--disk=%s:%d", resolvePath(expandUser(d.path)), d.size))
	}
	worker = append(append(worker, "--"), command...)
	dir := cwd()
	type kv struct{ key, value string }
	var overrides []kv
	for _, key := range []string{"AGENT_COORD_RUNTIME_DIR", "AGENT_COORD_STATE_DIR"} {
		if v, ok := os.LookupEnv(key); ok {
			overrides = append(overrides, kv{key, v})
		}
	}
	switch goos {
	case "linux":
		help, err := commandOutput([]string{"systemd-run", "--help"}, 5*time.Second)
		if err != nil {
			return wrap(err)
		}
		cmd := []string{"systemd-run", "--user", "--collect", "--unit=" + unit,
			"--property=Type=exec", "--property=KillMode=mixed", "--working-directory=" + dir}
		cmd = append(cmd, systemdLimits(a.cores(), a.mem())...)
		if strings.Contains(help, "--expand-environment") {
			cmd = append(cmd, "--expand-environment=no")
		} else {
			for i, arg := range worker {
				worker[i] = strings.ReplaceAll(arg, "$", "$$")
			}
		}
		for _, o := range overrides {
			cmd = append(cmd, "--setenv="+o.key+"="+o.value)
		}
		cmd = append(append(cmd, "--"), worker...)
		if err := runCommand(cmd, 20*time.Second); err != nil {
			return wrap(err)
		}
	case "darwin", "windows":
		directory := filepath.Join(filepath.Dir(StateFile), "units")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return wrap(err)
		}
		log := filepath.Join(directory, unit+".log")
		if goos == "darwin" {
			plist := filepath.Join(directory, fmt.Sprintf("%s.%d.plist", unit, getpid()))
			env := map[string]string{}
			for _, o := range overrides {
				env[o.key] = o.value
			}
			f, err := os.OpenFile(plist, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return wrap(err)
			}
			_, err = f.WriteString(launchdPlist(unit, worker, dir, log, env))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = runCommand([]string{"launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plist}, 15*time.Second)
			}
			_ = os.Remove(plist)
			if err != nil {
				return wrap(err)
			}
		} else {
			f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if err != nil {
				return wrap(err)
			}
			err = spawnBackground(worker, dir, f)
			f.Close()
			if err != nil {
				return wrap(err)
			}
		}
		out("log: %s", log)
	default:
		return wrap(errors.New("detached runs are unsupported on this platform"))
	}
	out("detached: %s", unit)
	return nil
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// launchdPlist is the job's property list (keys sorted, as plistlib writes them).
func launchdPlist(label string, args []string, dir, log string, env map[string]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key := func(indent, k string) { fmt.Fprintf(&b, "%s<key>%s</key>\n", indent, xmlEscape(k)) }
	value := func(indent, v string) { fmt.Fprintf(&b, "%s<string>%s</string>\n", indent, xmlEscape(v)) }
	key("\t", "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		key("\t\t", k)
		value("\t\t", env[k])
	}
	b.WriteString("\t</dict>\n")
	key("\t", "Label")
	value("\t", label)
	key("\t", "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range args {
		value("\t\t", arg)
	}
	b.WriteString("\t</array>\n")
	key("\t", "RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("\t", "StandardErrorPath")
	value("\t", log)
	key("\t", "StandardOutPath")
	value("\t", log)
	key("\t", "WorkingDirectory")
	value("\t", dir)
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// stableExecutable is this program's path as a detached unit should run it:
// the launcher on PATH (~/.local/bin/agent-coord) when it leads to this
// binary, not the versioned file it resolves to, which an update replaces
// (a unit's restart would then fail to find it, #91).
func stableExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	candidates := []string{}
	if found, err := exec.LookPath("agent-coord"); err == nil {
		candidates = append(candidates, found)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "agent-coord"))
	}
	return stablePath(exe, candidates), nil
}

// stablePath is the first candidate that is a different path to the same
// file as exe, or exe.
func stablePath(exe string, candidates []string) string {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	for _, c := range candidates {
		if !filepath.IsAbs(c) {
			continue
		}
		if target, err := filepath.EvalSymlinks(c); err == nil && target == real {
			return c
		}
	}
	return exe
}
