package main

import (
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const processQueryLimitedInformation = 0x1000

// reapOrphanConsoles ends the console hosts (conhost.exe) started between from and to whose parent has exited. A
// pseudo console's host outlives a holder that was killed instead of closing its terminal, and it keeps the test's
// package directory as its working directory, which Windows then refuses to delete. It returns what it ended.
func reapOrphanConsoles(from, to time.Time) []string {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	type proc struct {
		parent  uint32
		name    string
		created int64 // nanoseconds; 0 when unknown
	}
	procs := map[uint32]proc{}
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err := syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		procs[e.ProcessID] = proc{parent: e.ParentProcessID, name: syscall.UTF16ToString(e.ExeFile[:]),
			created: created(e.ProcessID)}
	}
	var ended []string
	for pid, p := range procs {
		if !strings.EqualFold(p.name, "conhost.exe") || p.created == 0 || p.created < from.UnixNano() ||
			p.created > to.UnixNano() {
			continue
		}
		// A parent ID that names a younger process was reused: the real parent is gone. A parent whose age cannot be
		// read counts as alive.
		if parent, ok := procs[p.parent]; ok && (parent.created == 0 || parent.created <= p.created) {
			continue
		}
		h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		if syscall.TerminateProcess(h, 1) == nil {
			ended = append(ended, fmt.Sprint(pid))
		}
		syscall.CloseHandle(h)
	}
	return ended
}

// created returns a process's creation time in nanoseconds since the Unix epoch, or 0 when it cannot be read.
func created(pid uint32) int64 {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, pid)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var c, x, k, u syscall.Filetime
	if syscall.GetProcessTimes(h, &c, &x, &k, &u) != nil {
		return 0
	}
	return c.Nanoseconds()
}
