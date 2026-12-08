//go:build linux

package main

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// procFacts reads the real /proc (never procRoot, which tests replace).
func procFacts(pid int) (procFact, bool) {
	if pid <= 0 {
		return procFact{}, false
	}
	dir := "/proc/" + strconv.Itoa(pid) + "/"
	data, err := os.ReadFile(dir + "stat")
	if err != nil {
		return procFact{}, false
	}
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return procFact{}, false
	}
	fields := strings.Fields(string(data[i+1:]))
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return procFact{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procFact{}, false
	}
	status, err := os.ReadFile(dir + "status")
	if err != nil {
		return procFact{}, false
	}
	uid := ""
	for _, line := range strings.Split(string(status), "\n") {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				uid = f[0] // the real user
			}
			break
		}
	}
	if uid == "" {
		return procFact{}, false
	}
	return procFact{ppid: ppid, uid: uid, identity: fields[19]}, true
}

func ownUID() string { return strconv.Itoa(os.Getuid()) }

func rawSignal(pid int, sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return syscall.EINVAL
	}
	return syscall.Kill(pid, s)
}
