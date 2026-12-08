//go:build windows

package main

import (
	"os"
	"strconv"
	"sync"
	"unsafe"

	win "golang.org/x/sys/windows"
)

func procFacts(pid int) (procFact, bool) {
	if pid <= 0 {
		return procFact{}, false
	}
	ppid, ok := windowsParent(pid)
	if !ok {
		return procFact{}, false
	}
	h, err := win.OpenProcess(win.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return procFact{}, false
	}
	defer win.CloseHandle(h)
	var created, exited, kernel, user win.Filetime
	if win.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return procFact{}, false
	}
	var token win.Token
	if win.OpenProcessToken(h, win.TOKEN_QUERY, &token) != nil {
		return procFact{}, false
	}
	defer token.Close()
	tu, err := token.GetTokenUser()
	if err != nil {
		return procFact{}, false
	}
	return procFact{ppid: ppid, uid: tu.User.Sid.String(),
		identity: strconv.FormatInt(created.Nanoseconds(), 10)}, true
}

func windowsParent(pid int) (int, bool) {
	snap, err := win.CreateToolhelp32Snapshot(win.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, false
	}
	defer win.CloseHandle(snap)
	var e win.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = win.Process32First(snap, &e); err == nil; err = win.Process32Next(snap, &e) {
		if int(e.ProcessID) == pid {
			return int(e.ParentProcessID), true
		}
	}
	return 0, false
}

var (
	ownSIDOnce sync.Once
	ownSID     string
)

func ownUID() string {
	ownSIDOnce.Do(func() {
		if tu, err := win.GetCurrentProcessToken().GetTokenUser(); err == nil {
			ownSID = tu.User.Sid.String()
		}
	})
	return ownSID
}

// rawSignal: Windows can only terminate (os.Kill).
func rawSignal(pid int, sig os.Signal) error {
	if sig != os.Kill {
		return win.ERROR_NOT_SUPPORTED
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer p.Release()
	return p.Kill()
}
