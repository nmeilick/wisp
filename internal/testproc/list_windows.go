package testproc

import (
	"syscall"
	"unsafe"
)

const processQueryLimitedInformation = 0x1000

// list takes a Toolhelp snapshot and asks each process for its full image path.
func list() []Proc {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	query := syscall.NewLazyDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")
	var out []Proc
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := syscall.Process32First(snap, &entry); err == nil; err = syscall.Process32Next(snap, &entry) {
		if path, start, ok := imageInfo(query, entry.ProcessID); ok {
			out = append(out, Proc{PID: int(entry.ProcessID), Exe: path, Start: start})
		}
	}
	return out
}

// imageInfo returns a process's full image path and its creation time in nanoseconds.
func imageInfo(query *syscall.LazyProc, pid uint32) (string, int64, bool) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, pid)
	if err != nil {
		return "", 0, false
	}
	defer syscall.CloseHandle(h)
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	r, _, _ := query.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return "", 0, false
	}
	var created, exited, kernel, user syscall.Filetime
	var start int64
	if syscall.GetProcessTimes(h, &created, &exited, &kernel, &user) == nil {
		start = created.Nanoseconds()
	}
	return syscall.UTF16ToString(buf[:n]), start, true
}
