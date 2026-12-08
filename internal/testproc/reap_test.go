package testproc

import (
	"os"
	"os/exec"
	"slices"
	"testing"
)

// TestReapSkipsEarlierProcesses checks that a sweep limited to newer processes, as Main's is, leaves an older process
// of the same binary alone: it may belong to another run.
func TestReapSkipsEarlierProcesses(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "TESTPROC_TEST_CHILD=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if _, err := out.Read(make([]byte, 6)); err != nil {
		t.Fatalf("child did not get ready: %v", err)
	}
	start := startOf(cmd.Process.Pid)
	if start == 0 {
		t.Fatal("no start time for the child")
	}
	if left, _ := reap(0, start+1, []string{exe}); len(left) > 0 {
		t.Fatalf("reaped %v, which started earlier", left)
	}
	if !slices.ContainsFunc(Find(exe), func(p Proc) bool { return p.PID == cmd.Process.Pid }) {
		t.Fatal("the child is gone")
	}
	if left, survived := reap(0, start, []string{exe}); len(left) != 1 || len(survived) > 0 {
		t.Fatalf("left %v, survived %v; want the child reaped", left, survived)
	}
}
