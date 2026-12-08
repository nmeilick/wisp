package holder_test

import (
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nmeilick/wisp/holder"
)

// TestKilledHolderEndsConsoleAndProgram ends a holder with TerminateProcess, as a crash would, and checks that its
// pseudo console's host (conhost.exe, the holder's child) and the session's program end with it.
func TestKilledHolderEndsConsoleAndProgram(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	program := m.status().Process.PID
	if program == 0 {
		t.Fatal("the session's program has no process ID")
	}
	console := childConsole(t, s.pid)
	procs := map[string]windows.Handle{}
	for name, pid := range map[string]int{"the program": program, "the console host": console} {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
		if err != nil {
			t.Fatalf("opening %s (%d): %v", name, pid, err)
		}
		defer windows.CloseHandle(h)
		procs[name] = h
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(s.pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 1); err != nil {
		t.Fatal(err)
	}
	for name, h := range procs {
		if ev, err := windows.WaitForSingleObject(h, 15000); ev != windows.WAIT_OBJECT_0 {
			t.Errorf("%s still runs 15 s after its holder was killed (%d, %v)", name, ev, err)
		}
	}
}

// childConsole returns the process ID of the console host whose parent is the process pid. A console host older than
// that process names an earlier owner of the ID as its parent.
func childConsole(t *testing.T, pid int) int {
	t.Helper()
	born := created(t, pid)
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(snap)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err := syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		if int(e.ParentProcessID) == pid && strings.EqualFold(syscall.UTF16ToString(e.ExeFile[:]), "conhost.exe") &&
			created(t, int(e.ProcessID)) >= born {
			return int(e.ProcessID)
		}
	}
	t.Fatalf("no console host is a child of the holder %d", pid)
	return 0
}

// created returns a process's creation time in nanoseconds.
func created(t *testing.T, pid int) int64 {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("opening process %d: %v", pid, err)
	}
	defer windows.CloseHandle(h)
	var c, x, k, u windows.Filetime
	if err := windows.GetProcessTimes(h, &c, &x, &k, &u); err != nil {
		t.Fatal(err)
	}
	return c.Nanoseconds()
}
