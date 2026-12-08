package pty

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func helperSize() (int, int) {
	var ci windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(os.Stdout.Fd()), &ci); err != nil {
		return -1, -1
	}
	return int(ci.Window.Right - ci.Window.Left + 1), int(ci.Window.Bottom - ci.Window.Top + 1)
}

func helperOSCommand(string, string) bool { return false }

func helperOSMode(mode string) (int, bool) {
	if mode != "breakaway" {
		return 0, false
	}
	// Runs inside a job that forbids breakaway; reports what CurrentJob and Start make of it.
	js, err := CurrentJob()
	exe, _ := os.Executable()
	spec := Spec{Argv: []string{exe}, Env: append(os.Environ(), helperEnv+"=sleep"), Windows: WindowsOptions{Breakaway: true}}
	p, serr := Start(context.Background(), spec)
	if serr == nil {
		p.Kill()
		p.Close()
	}
	result := fmt.Sprintf("inJob=%v allowed=%v jobErr=%v denied=%v startErr=%v",
		js.InJob, js.BreakawayAllowed, err, errors.Is(serr, ErrBreakawayDenied), serr)
	os.WriteFile(os.Getenv("WISP_PTY_TEST_RESULT"), []byte(result), 0o600)
	return 0, true
}

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == 259 // STILL_ACTIVE
}

func TestJobKillsTree(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	write(t, p, "spawn\r")
	text := o.expect(t, "CHILD ")
	child, _ := strconv.Atoi(strings.Fields(text[strings.Index(text, "CHILD ")+6:])[0])
	ds, err := p.Descendants()
	if err != nil || len(ds) != 1 || ds[0].Pid != child {
		t.Fatalf("descendants %+v, %v", ds, err)
	}
	st, err := p.Stop(context.Background(), time.Second)
	if err != nil || st.Code != 1 || !st.Stopped {
		t.Fatalf("status %+v, %v", st, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for alive(child) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived the job", child)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestInterruptAndUnsupported(t *testing.T) {
	p, _ := startHelper(t, "echo", Size{})
	if _, err := p.WriteGuarded(context.Background(), []byte("x"), Guard{EchoOff: true}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("guarded write: %v", err)
	}
	if s, err := p.Sample(); err != nil || s.Fields != 0 {
		t.Fatalf("sample %+v, %v", s, err)
	}
	if _, err := p.Handoff(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("handoff: %v", err)
	}
	if err := p.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	// Ctrl-C either ends the console read (the helper then exits 0) or the process (STATUS_CONTROL_C_EXIT);
	// nothing else would end the helper.
	st := waitExit(t, p)
	t.Logf("status after Ctrl-C: %v", st)
}

func TestBreakaway(t *testing.T) {
	js, err := CurrentJob()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("current job: %+v", js)
	spec := helperSpec(t, "echo")
	spec.Windows.Breakaway = true
	p, err := Start(context.Background(), spec)
	if js.InJob && !js.BreakawayAllowed {
		if !errors.Is(err, ErrBreakawayDenied) {
			t.Fatalf("start in a job without breakaway: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	o := collect(p)
	o.expect(t, "READY")
	fmt.Fprint(p, "exit 0\r")
	waitExit(t, p)
}

// TestBreakawayDenied runs a helper in a job without JOB_OBJECT_LIMIT_BREAKAWAY_OK and checks that it sees the
// refusal coming and that Start reports it.
func TestBreakawayDenied(t *testing.T) {
	job, err := newJob()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	result := t.TempDir() + `\result.txt`
	env := append(os.Environ(), helperEnv+"=breakaway", "WISP_PTY_TEST_RESULT="+result)
	envp, err := envBlock(env)
	if err != nil {
		t.Fatal(err)
	}
	cmdline, _ := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{exe}))
	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, envp, nil, &si, &pi); err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pi.Process)
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		windows.TerminateProcess(pi.Process, 1)
		t.Fatal(err)
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)
	if ev, err := windows.WaitForSingleObject(pi.Process, 30000); err != nil || ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("helper did not end: %v, %v", ev, err)
	}
	got, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	if want := "inJob=true allowed=false jobErr=<nil> denied=true"; !strings.HasPrefix(string(got), want) {
		t.Fatalf("helper reported %q, want prefix %q", got, want)
	}
}
