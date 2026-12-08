package testproc_test

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testproc"
	"github.com/nmeilick/wisp/pty"
)

const childEnv = "TESTPROC_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "1" {
		// Hide the executable link the way holders do, then wait to be killed.
		if err := pty.Harden(); err != nil {
			os.Exit(1)
		}
		os.Stdout.WriteString("ready\n")
		time.Sleep(time.Hour)
		return
	}
	os.Exit(testproc.Main(m))
}

func TestFindAndKillHardenedChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), childEnv+"=1")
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
	pid := cmd.Process.Pid
	found := testproc.Find(exe)
	if !slices.ContainsFunc(found, func(p testproc.Proc) bool { return p.PID == pid }) {
		t.Fatalf("child %d not found among %v", pid, found)
	}
	if left := testproc.Kill(found, 10*time.Second); len(left) > 0 {
		t.Fatalf("still running after kill: %v", left)
	}
}

// recordTB is a testing.TB whose cleanups and errors the test runs and reads itself.
type recordTB struct {
	testing.TB
	cleanups []func()
	errors   []string
}

func (r *recordTB) Helper()                   {}
func (r *recordTB) Cleanup(f func())          { r.cleanups = append(r.cleanups, f) }
func (r *recordTB) Errorf(f string, a ...any) { r.errors = append(r.errors, fmt.Sprintf(f, a...)) }

func TestCleanupFailsATestThatLeftAProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), childEnv+"=1")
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
	r := &recordTB{TB: t}
	testproc.CleanupWithin(r, 10*time.Millisecond, exe)
	for _, f := range r.cleanups {
		f()
	}
	if len(r.errors) != 1 || !strings.Contains(r.errors[0], "left 1 processes") {
		t.Fatalf("errors %q", r.errors)
	}
}
