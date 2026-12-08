//go:build linux || darwin

package holder_test

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
)

// stopSignals are the signals a holder may inherit as ignored and its programs must not. SIGCHLD is left out: a
// process that ignores it has its children reaped by the kernel, which breaks the spawning process's own waits, and
// Go replaces an inherited SIG_IGN for it with its own handler anyway.
var stopSignals = []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGPIPE,
	syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU}

// ignoreStopSignals ignores the stop signals in a manager process, as nohup or a script's background job would.
func ignoreStopSignals() {
	for _, sig := range stopSignals {
		signal.Ignore(sig)
	}
}

// A holder spawned by a manager that ignores the stop signals starts its program with the default actions: Stop's
// hang-up ends the program at once, and Ctrl-C reaches it. The program is a Go binary, which itself replaces an
// inherited ignore for SIGQUIT, SIGTERM, and SIGPIPE, so the test proves the others.
func TestProgramStartsWithDefaultSignalActions(t *testing.T) {
	s, kill := spawnFromProcess(t, holder.Params{Spec: genSpec(t, false)}, "HOLDER_TEST_IGNORE_SIGNALS=1")
	kill()
	m := mustAdopt(t, s, 0, nil)
	if runtime.GOOS == "linux" {
		if ign := ignoredSignals(t, m.status().Process.PID); ign != "" {
			t.Errorf("the program starts with %s ignored", ign)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go m.conn.Session().Stop(ctx, api.StopOptions{Grace: api.Duration(15 * time.Second)})
	eventually(t, 10*time.Second, "the stopped program's exit", func() bool { return len(m.exitList()) == 1 })
	if got := m.exitList()[0].Exit.Signal; got != "SIGHUP" {
		t.Errorf("stop ended the program with %q, want the hang-up", got)
	}

	s, kill = spawnFromProcess(t, holder.Params{Spec: genSpec(t, false)}, "HOLDER_TEST_IGNORE_SIGNALS=1")
	kill()
	m = mustAdopt(t, s, 0, nil)
	if _, err := m.conn.Session().Input(ctx, api.Batch{Steps: []api.Step{{Keys: []string{"C-c"}}}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "the interrupted program's exit", func() bool { return len(m.exitList()) == 1 })
	if got := m.exitList()[0].Exit.Signal; got != "SIGINT" {
		t.Errorf("Ctrl-C ended the program with %q, want the interrupt", got)
	}
}

// ignoredSignals names the stop signals that process pid ignores, from /proc.
func ignoredSignals(t *testing.T, pid int) string {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		hex, ok := strings.CutPrefix(line, "SigIgn:")
		if !ok {
			continue
		}
		mask, err := strconv.ParseUint(strings.TrimSpace(hex), 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, sig := range stopSignals {
			if mask&(1<<(uint(sig)-1)) != 0 {
				names = append(names, sig.String())
			}
		}
		return strings.Join(names, ", ")
	}
	t.Fatal("no SigIgn line")
	return ""
}
