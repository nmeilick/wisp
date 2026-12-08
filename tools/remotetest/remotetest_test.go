package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testproc"
)

// roleEnv makes the test binary stand in for a package's test binary in agent tests.
const roleEnv = "REMOTETEST_TEST_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "leak":
		// A package whose tests pass but leave a process running, as a holder outliving its test would.
		self, err := os.Executable()
		if err != nil {
			os.Exit(1)
		}
		child := exec.Command(self)
		child.Env = append(os.Environ(), roleEnv+"=sleep")
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		fmt.Println("--- PASS: TestLeaks (0.00s)\nPASS")
		os.Exit(0)
	case "sleep":
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	os.Exit(testproc.Main(m))
}

func TestAgentFailsPackageThatLeaks(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(roleEnv, "leak")
	p := manifestPkg{ImportPath: "p", Dir: ".", Binary: filepath.Base(exe)}
	r := runTestBinary(context.Background(), filepath.Dir(exe), p, &manifest{}, "", time.Minute)
	if r.Status != statusFail || !strings.Contains(r.Output, "left 1 processes") {
		t.Fatalf("status %s, output:\n%s", r.Status, r.Output)
	}
}

func TestPkgFilter(t *testing.T) {
	const mod = "github.com/nmeilick/wisp"
	cases := []struct {
		spec string
		rel  string
		want bool
	}{
		{"", "term", true},
		{"./term", "term", true},
		{"term", "term/internal", false},
		{"./vt/...", "vt", true},
		{"vt/...", "vt/conformance", true},
		{"vt/...", "vtx", false},
		{".", ".", true},
		{".", "term", false},
		{"./...", "tools/remotetest", true},
		{mod + "/term", "term", true},
		{mod, ".", true},
		{"./api, ./term/", "term", true},
	}
	for _, c := range cases {
		if got := newPkgFilter(c.spec, mod).match(c.rel); got != c.want {
			t.Errorf("filter %q on %q = %v, want %v", c.spec, c.rel, got, c.want)
		}
	}
}

func TestMarshalASCIIRoundTrip(t *testing.T) {
	in := result{Package: "p", Status: statusFail, Output: "größe ☃ 🙂\n"}
	line, err := marshalASCII(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsFunc(string(line), func(r rune) bool { return r > 127 }) {
		t.Fatalf("non-ASCII byte in %s", line)
	}
	var out result
	if err := json.Unmarshal(line, &out); err != nil || out != in {
		t.Fatalf("round trip = %+v, %v; want %+v", out, err, in)
	}
}

func TestClassifyPass(t *testing.T) {
	cases := map[string]string{
		"=== RUN   TestA\n--- PASS: TestA (0.00s)\nPASS\n":         statusPass,
		"=== RUN   TestA\n--- SKIP: TestA (0.00s)\nPASS\n":         statusSkip,
		"testing: warning: no tests to run\nPASS\n":                statusNoMatch,
		"--- SKIP: TestA (0.00s)\n--- PASS: TestB (0.00s)\nPASS\n": statusPass,
	}
	for out, want := range cases {
		if got := classifyPass(out); got != want {
			t.Errorf("classifyPass(%q) = %s, want %s", out, got, want)
		}
	}
}

func TestTailBufferKeepsTail(t *testing.T) {
	tb := &tailBuffer{max: 10}
	var all bytes.Buffer
	for _, chunk := range []string{"abc", "defgh", "ijklmnop", "q", "rstuvwxyz0123456789", "AB"} {
		tb.Write([]byte(chunk))
		all.WriteString(chunk)
	}
	want := "[output truncated to its last part]\n" + all.String()[all.Len()-10:]
	if got := tb.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResultLineLimit(t *testing.T) {
	// No input byte grows by more than six when escaped (ESC becomes \u001b, an invalid byte \ufffd), so maxLine holds a
	// full output plus the agent's notes.
	sample := strings.Repeat("\x1b\xff", 512)
	line, err := marshalASCII(result{Package: "p", Status: statusFail, Output: sample})
	if err != nil || len(line) > 6*len(sample)+100 {
		t.Fatalf("encoded %d bytes from %d, err %v", len(line), len(sample), err)
	}
	if maxLine < 6*(maxOutput+4096)+4096 {
		t.Fatalf("maxLine %d cannot hold a full escaped output", maxLine)
	}

	// A line over the limit must surface as an error rather than end the read quietly.
	in := strings.NewReader(`{"package":"a","status":"pass"}` + "\n" + strings.Repeat("x", 300) + "\n")
	var got []string
	err = readResults(in, 100, &bytes.Buffer{}, func(r result) { got = append(got, r.Package) })
	if !errors.Is(err, bufio.ErrTooLong) || len(got) != 1 {
		t.Fatalf("results %v, err %v; want one result and bufio.ErrTooLong", got, err)
	}
}

// TestVMSharing runs the jump host scripts locally against a fake VM helper: the VM stops only when the last run that
// used it leaves, and only if this tool started it.
func TestVMSharing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts run on the Linux jump host")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	home := t.TempDir()
	helper := `#!/bin/sh
s="$HOME/vm-running"
echo "$1" >> "$HOME/calls"
case "$1" in
status) if [ -f "$s" ]; then echo "state: running"; else echo "state: stopped"; fi ;;
start) touch "$s"; sleep 30 >/dev/null 2>&1 & echo $! > "$HOME/vm-pid" ;;
stop) rm -f "$s" ;;
esac
`
	// The helper's path has a space and a quote, which the scripts must pass through untouched.
	dir := filepath.Join(home, "my vm", "it's")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vm"), []byte(helper), 0o755); err != nil {
		t.Fatal(err)
	}
	vm := "~/my vm/it's/vm"
	// The fake VM process must not inherit the lock, or the next script would wait for it.
	t.Cleanup(func() {
		if pid, err := os.ReadFile(filepath.Join(home, "vm-pid")); err == nil {
			_ = exec.Command("kill", strings.TrimSpace(string(pid))).Run()
		}
	})
	sh := func(script string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	if got := sh(vmAcquireScript(vm, "20260101-000000-aa")); got != "started" {
		t.Fatalf("first acquire printed %q, want started", got)
	}
	if got := sh(vmAcquireScript(vm, "20260101-000000-bb")); got != "" {
		t.Fatalf("second acquire printed %q, want nothing", got)
	}
	if got := sh(vmReleaseScript(vm, "20260101-000000-aa", false)); got != "busy" {
		t.Fatalf("first release printed %q, want busy", got)
	}
	if got := sh(vmReleaseScript(vm, "20260101-000000-bb", false)); got != "stopped" {
		t.Fatalf("last release printed %q, want stopped", got)
	}
	calls, _ := os.ReadFile(filepath.Join(home, "calls"))
	if got := strings.Fields(string(calls)); strings.Join(got, " ") != "status start status stop" {
		t.Fatalf("helper calls %v", got)
	}
}

// TestSettings reads hosts from .env, lets the environment win, and builds the VM targets behind the Linux host.
func TestSettings(t *testing.T) {
	root := t.TempDir()
	env := "# test hosts\nWISP_TEST_LINUX=me@linuxbox\nexport WISP_TEST_WINDOWS='win@127.0.0.1:2222'\n" +
		"WISP_TEST_MACOS=\"mac@127.0.0.1:2223\"\nWISP_TEST_MACOS_VM=~/bin/vm\n"
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"WISP_TEST_LINUX", "WISP_TEST_WINDOWS", "WISP_TEST_WINDOWS_KNOWN_HOSTS", "WISP_TEST_MACOS",
		"WISP_TEST_MACOS_VM"} {
		t.Setenv(key, "") // restores the variable after the test
		os.Unsetenv(key)
	}
	t.Setenv("WISP_TEST_MACOS_KNOWN_HOSTS", "~/.ssh/known_mac")
	s, err := loadSettings(root)
	if err != nil {
		t.Fatal(err)
	}
	win, err := s.target("windows")
	if err != nil {
		t.Fatal(err)
	}
	if win.host != "win@127.0.0.1" || strings.Join(win.sshOpts, " ") != "-J me@linuxbox -p 2222" || !win.windows {
		t.Errorf("windows target %+v", win)
	}
	mac, err := s.target("macos")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(mac.scpOpts, " "); got != "-J me@linuxbox -P 2223 -o UserKnownHostsFile=~/.ssh/known_mac" {
		t.Errorf("macos scp options %q", got)
	}
	if mac.vmCmd != "~/bin/vm" {
		t.Errorf("macos VM command %q", mac.vmCmd)
	}
	if _, err := (settings{}).target("linux"); err == nil || !strings.Contains(err.Error(), "WISP_TEST_LINUX") {
		t.Errorf("target without hosts: %v", err)
	}
}
