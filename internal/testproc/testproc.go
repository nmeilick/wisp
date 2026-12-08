// Package testproc finds and ends processes that tests leave behind. Holders outlive the managers that start them by
// design, so tests that start holders or managers must stop them, and a run that leaves processes behind must fail.
//
// Processes are recognized by their executable: the test binary itself (holders and managers started by tests re-run
// it), copies of it in a test's directories, or a wisp binary inside an end-to-end environment. Programs that run
// inside sessions (a shell, sleep) are not recognized; they end when their holder's terminal closes unless they ignore
// the hang-up.
package testproc

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Grace is how long processes get to exit on their own, after the tests that stopped them, before they count as left
// behind.
const Grace = 5 * time.Second

// Proc is a running process and the path of its executable.
type Proc struct {
	PID int
	Exe string
	// Start orders processes by start time; its unit depends on the platform, and 0 means unknown.
	Start int64
}

func (p Proc) String() string { return fmt.Sprintf("%d %s", p.PID, p.Exe) }

// same reports whether q is the process p and not a later one that reused its ID.
func (p Proc) same(q Proc) bool { return p.PID == q.PID && p.Start == q.Start && p.Exe == q.Exe }

// Find returns the running processes, other than the caller and its parent, whose executable is one of paths or lies
// inside one of them. On Linux it also sees processes that made themselves non-dumpable, as holders do, through their
// first argument when that is an absolute path (as it is for holders).
func Find(paths ...string) []Proc {
	return find(list(), paths)
}

func find(procs []Proc, paths []string) []Proc {
	var forms []string
	for _, p := range paths {
		forms = append(forms, pathForms(p)...)
	}
	self, parent := os.Getpid(), os.Getppid()
	var out []Proc
	for _, p := range procs {
		if p.PID != self && p.PID != parent && matches(p.Exe, forms) {
			out = append(out, p)
		}
	}
	return out
}

// pathForms returns p as given and with symbolic links resolved, since process listings report either.
func pathForms(p string) []string {
	p = filepath.Clean(p)
	forms := []string{p}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
		forms = append(forms, real)
	}
	return forms
}

func matches(exe string, forms []string) bool {
	if exe == "" {
		return false
	}
	exe = filepath.Clean(exe)
	for _, f := range forms {
		if samePath(exe, f) {
			return true
		}
		prefix := f + string(filepath.Separator)
		if len(exe) > len(prefix) && samePath(exe[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Kill kills the processes and waits up to timeout for them to disappear. It returns the ones still running. A process
// whose ID now belongs to another process is left alone.
func Kill(procs []Proc, timeout time.Duration) []Proc {
	procs = alive(procs, list())
	for _, p := range procs {
		if proc, err := os.FindProcess(p.PID); err == nil {
			_ = proc.Kill()
			_ = proc.Release()
		}
	}
	return waitGone(procs, timeout)
}

// alive returns the processes of procs that still appear in current.
func alive(procs, current []Proc) []Proc {
	return slices.DeleteFunc(slices.Clone(procs), func(p Proc) bool {
		return !slices.ContainsFunc(current, p.same)
	})
}

// waitGone waits up to timeout for the processes to end and returns those still running.
func waitGone(procs []Proc, timeout time.Duration) []Proc {
	deadline := time.Now().Add(timeout)
	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 200*time.Millisecond) {
		procs = alive(procs, list())
		if len(procs) == 0 || time.Now().After(deadline) {
			return procs
		}
		time.Sleep(wait)
	}
}

// Reap waits up to grace for the processes matching paths (as in Find) to end on their own, then kills the rest,
// looking again after each kill because a process killed mid-way may just have started another. It returns the
// processes it found left behind and those that survived.
func Reap(grace time.Duration, paths ...string) (left, survived []Proc) {
	return reap(grace, 0, paths)
}

// reap is Reap limited to processes started no earlier than since (in Proc.Start units; 0 means any).
func reap(grace time.Duration, since int64, paths []string) (left, survived []Proc) {
	findNew := func() []Proc {
		return slices.DeleteFunc(Find(paths...), func(p Proc) bool { return since > 0 && p.Start < since })
	}
	add := func(procs []Proc) {
		for _, p := range procs {
			if !slices.ContainsFunc(left, p.same) {
				left = append(left, p)
			}
		}
	}
	add(waitGone(findNew(), grace))
	for range 5 {
		add(findNew())
		pending := alive(left, list())
		if len(pending) == 0 {
			return left, nil
		}
		if survived = Kill(pending, 10*time.Second); len(survived) > 0 {
			return left, survived
		}
	}
	return left, findNew()
}

// startOf returns the start of the calling process, or 0 if unknown.
func startOf(pid int) int64 {
	for _, p := range list() {
		if p.PID == pid {
			return p.Start
		}
	}
	return 0
}

// nestedEnv marks test processes started by another test process of the same binary.
const nestedEnv = "WISP_TESTPROC_NESTED"

// Main runs the package's tests and then fails the run if any process started from the test binary since this test
// process started is still running, after killing it. Use it in TestMain of packages whose tests start holders, managers, or other copies of the test
// binary: os.Exit(testproc.Main(m)).
func Main(m *testing.M) int {
	// A test that runs the test binary again (to try something in a fresh process) must not count the waiting
	// parent as left behind, so only the outermost test process checks.
	if os.Getenv(nestedEnv) != "" {
		return m.Run()
	}
	os.Setenv(nestedEnv, "1")
	code := m.Run()
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testproc:", err)
		return max(code, 1)
	}
	// Only processes started after this test process count: another run of the same binary may be running.
	left, survived := reap(Grace, startOf(os.Getpid()), []string{exe})
	if len(left) > 0 {
		fmt.Fprintf(os.Stderr, "testproc: the tests left %d processes running from %s; killed:\n", len(left), exe)
		for _, p := range left {
			fmt.Fprintf(os.Stderr, "\t%s\n", p)
		}
		code = max(code, 1)
	}
	if len(survived) > 0 {
		fmt.Fprintf(os.Stderr, "testproc: still running after SIGKILL: %v\n", survived)
	}
	return code
}

// Cleanup fails t if, when t ends, a process whose executable is one of paths or lies inside one of them is still
// running Grace after the test's other cleanups, such as a holder upgraded to a copy of the test binary in a test
// directory, and kills it. Call it before the cleanups that stop those processes, so it runs after them.
func Cleanup(t testing.TB, paths ...string) {
	t.Helper()
	cleanup(t, Grace, paths)
}

func cleanup(t testing.TB, grace time.Duration, paths []string) {
	t.Cleanup(func() {
		left, survived := Reap(grace, paths...)
		if len(left) > 0 {
			t.Errorf("the test left %d processes running; killed: %v", len(left), left)
		}
		if len(survived) > 0 {
			t.Errorf("processes still running after SIGKILL: %v", survived)
		}
	})
}
