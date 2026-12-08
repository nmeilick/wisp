package pty

import (
	"testing"

	"golang.org/x/sys/unix"
)

const ioctlSetTermios = unix.TIOCSETA

// testSlavePath returns the path of master's slave.
func testSlavePath(master int) (string, error) { return slaveName(master) }

func checkDumpable(*testing.T) {}

// exiting reports whether process pid has closed its descriptors on the way out: it is gone or a zombie (SZOMB).
// With the slave held, a program never gets that far before its output is read; it waits in exit (P_WEXIT).
func exiting(pid int) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid || kp.Proc.P_stat == 5 {
		return true
	}
	return holdSlave && kp.Proc.P_flag&0x2000 != 0
}
