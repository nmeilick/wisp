package holder

import (
	"os"
	"syscall"
	"unsafe"
)

// procTaskInfo is struct proc_taskinfo from <sys/proc_info.h>.
type procTaskInfo struct {
	VirtualSize      uint64
	ResidentSize     uint64
	TotalUser        uint64
	TotalSystem      uint64
	ThreadsUser      uint64
	ThreadsSystem    uint64
	Policy           int32
	Faults           int32
	Pageins          int32
	CowFaults        int32
	MessagesSent     int32
	MessagesReceived int32
	SyscallsMach     int32
	SyscallsUnix     int32
	Csw              int32
	Threadnum        int32
	Numrunning       int32
	Priority         int32
}

// residentBytes returns the process's resident set through proc_info(PROC_INFO_CALL_PIDINFO, PROC_PIDTASKINFO), the
// system call behind libproc's proc_pidinfo, or 0.
func residentBytes() int64 {
	const (
		sysProcInfo = 336
		callPidInfo = 2
		pidTaskInfo = 4
	)
	var ti procTaskInfo
	n, _, errno := syscall.Syscall6(sysProcInfo, callPidInfo, uintptr(os.Getpid()), pidTaskInfo, 0,
		uintptr(unsafe.Pointer(&ti)), unsafe.Sizeof(ti))
	if errno != 0 || n != unsafe.Sizeof(ti) {
		return 0
	}
	return int64(ti.ResidentSize)
}
