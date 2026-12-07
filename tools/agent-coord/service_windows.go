//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	win "golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const registryRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func serviceCommand() []string {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "serve"}
}

// startService starts the service detached from this console and, where
// the job allows it, from the calling job (an agent's shell).
func startService() {
	_ = os.MkdirAll(RuntimeDir, 0o700)
	if info, err := os.Stat(ServiceLog); err == nil && info.Size() > 1024*1024 {
		_ = os.Rename(ServiceLog, ServiceLog+".1")
	}
	log, err := os.OpenFile(ServiceLog, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer log.Close()
	if err := spawnBackground(serviceCommand(), RuntimeDir, log); err != nil {
		fmt.Fprintf(stderr, "agent-coord: could not start the service: %v\n", err)
	}
}

func servicePID() int {
	reply, err := callFn(map[string]any{"op": "ping"}, "", 0, false)
	if err != nil {
		return 0
	}
	pid, _ := num(reply["pid"])
	return int(pid)
}

func waitUntil(predicate func() bool, seconds float64) bool {
	deadline := time.Now().Add(time.Duration(seconds * float64(time.Second)))
	for time.Now().Before(deadline) {
		if predicate() {
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	return predicate()
}

// stopService stops the service; true if it was running.
func stopService() bool {
	pid := servicePID()
	if pid == 0 {
		return false
	}
	_, _ = callFn(map[string]any{"op": "shutdown"}, "", 0, false)
	if !waitUntil(func() bool { return !alive(pid) }, 15) {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill() // TerminateProcess
		}
		waitUntil(func() bool { return !alive(pid) }, 5)
	}
	return true
}

func logonCommand() string {
	key, err := registry.OpenKey(registry.CURRENT_USER, registryRunKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()
	value, _, err := key.GetStringValue("agent-coord")
	if err != nil {
		return ""
	}
	return value
}

func commandLine(args []string) string {
	line := ""
	for i, arg := range args {
		if i > 0 {
			line += " "
		}
		line += syscall.EscapeArg(arg)
	}
	return line
}

func cmdService(action string) (int, error) {
	if action == "install" {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, registryRunKey, registry.SET_VALUE)
		if err != nil {
			return 0, fail("agent-coord: %v", err)
		}
		err = key.SetStringValue("agent-coord", commandLine(serviceCommand()))
		key.Close()
		if err != nil {
			return 0, fail("agent-coord: %v", err)
		}
		out("agent-coord: starts at logon (HKCU Run key)")
		action = "start"
	}
	if action == "uninstall" {
		stopService()
		if key, err := registry.OpenKey(registry.CURRENT_USER, registryRunKey, registry.SET_VALUE); err == nil {
			_ = key.DeleteValue("agent-coord")
			key.Close()
		}
		out("agent-coord: stopped; no longer starts at logon")
		return 0, nil
	}
	if action == "stop" || action == "restart" {
		if stopService() {
			out("agent-coord: stopped")
		} else {
			out("agent-coord: was not running")
		}
		if action == "stop" {
			return 0, nil
		}
	}
	if action == "start" || action == "restart" {
		pid := servicePID()
		if pid == 0 {
			startService()
			waitUntil(func() bool { return servicePID() != 0 }, 20)
			pid = servicePID()
		}
		if pid == 0 {
			return 0, fail("agent-coord: the service did not start; see %s", ServiceLog)
		}
		out("agent-coord: running (pid %d)", pid)
		return 0, nil
	}
	pid := servicePID()
	state := "not running"
	if pid != 0 {
		state = fmt.Sprintf("running (pid %d)", pid)
	}
	logon := logonCommand()
	if logon == "" {
		logon = "not installed (starts on demand)"
	}
	out("service:  %s", state)
	out("logon:    %s", logon)
	out("endpoint: %s\nstate:    %s\nlog:      %s", SocketPath, StateFile, ServiceLog)
	if pid == 0 {
		return 3, nil
	}
	return 0, nil
}

// claimInstance locks the endpoint's lock file; it fails while another
// server holds it.
func claimInstance(endpoint string) (func(), bool) {
	path := filepath.Join(filepath.Dir(endpoint), filepath.Base(endpoint)+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false
	}
	overlapped := new(win.Overlapped)
	err = win.LockFileEx(win.Handle(f.Fd()),
		win.LOCKFILE_EXCLUSIVE_LOCK|win.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped)
	if err != nil {
		f.Close()
		return nil, false
	}
	return func() {
		_ = win.UnlockFileEx(win.Handle(f.Fd()), 0, 1, 0, overlapped)
		f.Close()
	}, true
}
