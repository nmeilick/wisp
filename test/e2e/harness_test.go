package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testproc"
	"github.com/nmeilick/wisp/pty"
)

// fakeEnv makes the test binary act as a stand-in wisp, so the harness can be tested before cmd/wisp exists.
const fakeEnv = "E2E_FAKE_WISP"

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		os.Exit(fakeWisp(os.Args[1:]))
	}
	os.Exit(testproc.Main(m))
}

// fakeWisp implements "home" (print $HOME), "fail" (exit 3), "spawn" (start a detached child that outlives this
// process and print its pid), and "sleep" (hide its executable link as holders do, then block).
func fakeWisp(args []string) int {
	if len(args) == 0 {
		return 2
	}
	switch args[0] {
	case "home":
		fmt.Println(os.Getenv("HOME"))
	case "fail":
		fmt.Fprintln(os.Stderr, "failing on purpose")
		return 3
	case "spawn":
		self, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		child := exec.Command(self, "sleep")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(child.Process.Pid)
	case "sleep":
		if err := pty.Harden(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		time.Sleep(time.Hour)
	default:
		return 2
	}
	return 0
}

func TestHarness(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := newEnv(t, self)
	env.Setenv(fakeEnv, "1")

	if r := env.Run("home"); r.Code != 0 || strings.TrimSpace(r.Stdout) != env.Home {
		t.Fatalf("want exit 0 and HOME %s\n%s", env.Home, r)
	}
	if r := env.Run("fail"); r.Code != 3 || !strings.Contains(r.Stderr, "on purpose") {
		t.Fatalf("want exit 3\n%s", r)
	}

	r := env.Run("spawn")
	pid, err := strconv.Atoi(strings.TrimSpace(r.Stdout))
	if err != nil {
		t.Fatalf("spawn printed no pid\n%s", r)
	}
	if !env.Poll(func() bool { return containsPID(env.Processes(), pid) }, 10*time.Second) {
		t.Fatalf("leftover child %d not found among %v", pid, env.Processes())
	}
	if err := env.KillAll(); err != nil {
		t.Fatal(err)
	}
}

func containsPID(pids []int, pid int) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}
