package pty

import (
	"bytes"
	"os"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

const ioctlSetTermios = unix.TCSETS

// testSlavePath returns the path of master's slave.
func testSlavePath(master int) (string, error) {
	n, err := unix.IoctlGetUint32(master, unix.TIOCGPTN)
	return "/dev/pts/" + strconv.FormatUint(uint64(n), 10), err
}

func checkDumpable(t *testing.T) {
	t.Helper()
	if d, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || d != 0 {
		t.Fatalf("dumpable %d, %v", d, err)
	}
}

func TestParseStat(t *testing.T) {
	pi, err := parseStat(42, []byte("42 (a) b (c)) S 1 42 40 34816 0"))
	if err != nil || pi != (ProcInfo{Pid: 42, PPid: 1, Pgid: 42, Sid: 40, Name: "a) b (c)"}) {
		t.Fatalf("%+v, %v", pi, err)
	}
}

// exiting reports whether process pid has closed its descriptors on the way out: it is a zombie or already gone.
func exiting(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
	return len(f) > 0 && string(f[0]) == "Z"
}
