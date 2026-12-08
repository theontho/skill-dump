package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// hasScopes says whether commands can run in systemd user scopes (and so
// be capped, and resized while they run).
func hasScopes() bool {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	_, lookErr := exec.LookPath("systemd-run")
	_, busErr := os.Stat(filepath.Join(runtimeDir, "bus"))
	return lookErr == nil && busErr == nil
}

// resizeScope changes a running scope's CPU cap (runtime only).
func resizeScope(scope string, cores float64) bool {
	argv := resizeCommand(scope, cores)
	_, err := runOutput(time.Duration(ResizeTimeout*float64(time.Second)), "", argv[0], argv[1:]...)
	return err == nil
}

// scopeExists says whether process pid already runs in systemd unit scope.
func scopeExists(pid int, scope string) bool {
	data, err := os.ReadFile(procPath(pid, "cgroup"))
	return err == nil && strings.Contains(string(data), "/"+scope)
}

// processCwd is pid's working directory, where readable.
func processCwd(pid int) string {
	dir, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "cwd"))
	if err != nil {
		return ""
	}
	return dir
}
