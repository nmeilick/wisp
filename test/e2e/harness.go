// Package e2e drives the real wisp binary end to end: each test gets an isolated environment with its own home,
// configuration, state, and runtime directories, runs wisp commands in it, polls for conditions, and leaves no process
// behind.
//
// Tests skip when no wisp binary is available: set WISP_E2E_BIN to a built binary, or run them inside the repository
// once cmd/wisp exists so the harness can build it. See README.md.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nmeilick/wisp/internal/testproc"
)

// BinEnv names the environment variable that points the harness at a prebuilt wisp binary. The remote test runner sets
// it on the target machine.
const BinEnv = "WISP_E2E_BIN"

// NextBinEnv names the environment variable that points the harness at a second wisp build whose version is
// NextVersion, the binary upgrade tests switch to. The remote test runner builds and sets it.
const NextBinEnv = "WISP_E2E_BIN_NEXT"

// NextVersion is the version the second build reports.
const NextVersion = "e2e-next"

// KeepEnv names the environment variable that, when set to 1, keeps the directory of a failed test's environment for
// inspection.
const KeepEnv = "WISP_E2E_KEEP"

// DefaultTimeout bounds every command started by Env.Run unless Env.Timeout is changed.
const DefaultTimeout = 30 * time.Second

// wispBuild and nextBuild hold the one build of cmd/wisp, and of its second version, per test process.
var wispBuild, nextBuild struct {
	once sync.Once
	path string
	err  error
}

// BuildWisp returns the path of the wisp binary under test. It uses $WISP_E2E_BIN when set, and otherwise builds
// cmd/wisp once per test process into the repository's bin/e2e directory. It skips the test when there is no binary and
// no cmd/wisp to build.
func BuildWisp(t testing.TB) string {
	t.Helper()
	if p := os.Getenv(BinEnv); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s=%s: %v", BinEnv, p, err)
		}
		return p
	}
	root, err := repoRoot()
	if err != nil {
		t.Skipf("no wisp binary: set %s or run inside the repository (%v)", BinEnv, err)
	}
	if !hasGoFiles(filepath.Join(root, "cmd", "wisp")) {
		t.Skipf("cmd/wisp does not exist yet; end-to-end tests need the wisp binary (or set %s)", BinEnv)
	}
	wispBuild.once.Do(func() {
		wispBuild.path, wispBuild.err = buildWisp(root, "wisp")
	})
	if wispBuild.err != nil {
		t.Fatal(wispBuild.err)
	}
	return wispBuild.path
}

// NextWisp returns the path of a second wisp build that reports NextVersion: $WISP_E2E_BIN_NEXT when set, otherwise
// one built once per test process inside the repository. It skips the test when there is neither.
func NextWisp(t testing.TB) string {
	t.Helper()
	if p := os.Getenv(NextBinEnv); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s=%s: %v", NextBinEnv, p, err)
		}
		return p
	}
	if os.Getenv(BinEnv) != "" {
		t.Skipf("%s is set but %s is not; upgrade tests need both builds", BinEnv, NextBinEnv)
	}
	root, err := repoRoot()
	if err != nil {
		t.Skipf("no second wisp build: set %s or run inside the repository (%v)", NextBinEnv, err)
	}
	nextBuild.once.Do(func() {
		nextBuild.path, nextBuild.err = buildWisp(root, "wisp-next", "-ldflags=-X main.version="+NextVersion)
	})
	if nextBuild.err != nil {
		t.Fatal(nextBuild.err)
	}
	return nextBuild.path
}

func buildWisp(root, name string, flags ...string) (string, error) {
	dir := filepath.Join(root, "bin", "e2e")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name+exeSuffix())
	// Build beside the destination and rename, so concurrent test processes never run a half-written binary.
	tmp := filepath.Join(dir, fmt.Sprintf(".%s-%d%s", name, os.Getpid(), exeSuffix()))
	cmd := exec.Command("go", append(append([]string{"build"}, flags...), "-o", tmp, "./cmd/wisp")...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("building cmd/wisp: %v\n%s", err, out)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dst, nil
}

// repoRoot finds the root module's directory above the working directory.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for d := dir; ; {
		if data, err := os.ReadFile(filepath.Join(d, "go.mod")); err == nil && bytes.Contains(data, []byte("module github.com/nmeilick/wisp\n")) {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no wisp go.mod above %s", dir)
		}
		d = parent
	}
}

func hasGoFiles(dir string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	return len(matches) > 0
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// Env is an isolated environment for one test. Every wisp process started in it runs from its own copy of the binary
// inside Dir, which lets cleanup find and kill leftover daemons and holders by executable path.
type Env struct {
	T          testing.TB
	Dir        string // root of the environment; removed at cleanup
	Bin        string // the wisp binary to run, inside Dir
	Home       string // HOME (and USERPROFILE on Windows)
	ConfigDir  string // XDG_CONFIG_HOME (and APPDATA on Windows)
	StateDir   string // XDG_STATE_HOME
	DataDir    string // XDG_DATA_HOME
	CacheDir   string // XDG_CACHE_HOME (and LOCALAPPDATA on Windows)
	RuntimeDir string // XDG_RUNTIME_DIR, mode 0700
	TempDir    string // TMPDIR (TEMP and TMP on Windows)
	Timeout    time.Duration

	extra    []string
	installs int
}

// NewEnv builds (or finds) the wisp binary and returns a fresh environment that is torn down when the test ends.
func NewEnv(t testing.TB) *Env {
	t.Helper()
	return newEnv(t, BuildWisp(t))
}

func newEnv(t testing.TB, bin string) *Env {
	t.Helper()
	// Unix socket paths are limited to about 104 bytes; macOS's per-user temporary directory is long enough to break
	// that, so environments live under /tmp there.
	parent := os.TempDir()
	if runtime.GOOS == "darwin" {
		parent = "/tmp"
	}
	dir, err := os.MkdirTemp(parent, "we-")
	if err != nil {
		t.Fatal(err)
	}
	// Resolve symbolic links and short names so the path matches what the OS reports as a process's executable.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	e := &Env{
		T:          t,
		Dir:        dir,
		Bin:        filepath.Join(dir, "bin", "wisp"+exeSuffix()),
		Home:       filepath.Join(dir, "home"),
		ConfigDir:  filepath.Join(dir, "config"),
		StateDir:   filepath.Join(dir, "state"),
		DataDir:    filepath.Join(dir, "data"),
		CacheDir:   filepath.Join(dir, "cache"),
		RuntimeDir: filepath.Join(dir, "run"),
		TempDir:    filepath.Join(dir, "tmp"),
		Timeout:    DefaultTimeout,
	}
	t.Cleanup(e.cleanup)
	for _, d := range []string{filepath.Dir(e.Bin), e.Home, e.ConfigDir, e.StateDir, e.DataDir, e.CacheDir, e.TempDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(e.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := linkOrCopy(bin, e.Bin); err != nil {
		t.Fatalf("installing %s into the environment: %v", bin, err)
	}
	return e
}

// linkOrCopy hard-links src to dst, copying when a link is impossible (for example across file systems).
func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Install replaces the environment's wisp binary with src, as an update in place does. The binary it replaces is
// moved aside inside the environment, where processes still running from it are found and killed at cleanup; moving
// rather than overwriting also works for a running executable on Windows.
func (e *Env) Install(src string) {
	e.T.Helper()
	e.installs++
	if err := os.Rename(e.Bin, fmt.Sprintf("%s.old%d", e.Bin, e.installs)); err != nil {
		e.T.Fatal(err)
	}
	if err := linkOrCopy(src, e.Bin); err != nil {
		e.T.Fatalf("installing %s: %v", src, err)
	}
}

// Setenv sets an extra environment variable for every command started afterwards.
func (e *Env) Setenv(key, value string) {
	e.extra = append(e.extra, key+"="+value)
}

// Environ returns the environment commands run with: the test's own environment without the user's directories and
// WISP_ settings, plus the isolated directories and anything added with Setenv.
func (e *Env) Environ() []string {
	isolated := []string{
		"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR",
		"USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		uk := strings.ToUpper(k)
		if strings.HasPrefix(uk, "WISP_") || containsFold(isolated, k) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+e.Home,
		"XDG_CONFIG_HOME="+e.ConfigDir,
		"XDG_STATE_HOME="+e.StateDir,
		"XDG_DATA_HOME="+e.DataDir,
		"XDG_CACHE_HOME="+e.CacheDir,
		"XDG_RUNTIME_DIR="+e.RuntimeDir,
		"TMPDIR="+e.TempDir,
	)
	if runtime.GOOS == "windows" {
		env = append(env,
			"USERPROFILE="+e.Home,
			"APPDATA="+e.ConfigDir,
			"LOCALAPPDATA="+e.CacheDir,
			"TEMP="+e.TempDir,
			"TMP="+e.TempDir,
		)
	}
	return append(env, e.extra...)
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// Command returns an unstarted wisp command in the environment, for tests that need standard input, a long-running
// process, or their own timing. Processes it leaves behind are killed at cleanup.
func (e *Env) Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.Bin, args...)
	cmd.Dir = e.Home
	cmd.Env = e.Environ()
	// A daemon started in the background may inherit the output pipes; do not wait for it to close them.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// Result is the outcome of one finished command.
type Result struct {
	Args   []string
	Stdout string
	Stderr string
	Code   int // exit code; -1 if the process was killed by a signal
}

// String formats the result for test failure messages.
func (r Result) String() string {
	return fmt.Sprintf("wisp %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(r.Args, " "), r.Code, r.Stdout, r.Stderr)
}

// Run runs wisp with args and returns its output and exit code. A non-zero exit is a result, not a failure; failing to
// start or exceeding Env.Timeout fails the test.
func (e *Env) Run(args ...string) Result {
	e.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), e.Timeout)
	defer cancel()
	cmd := e.Command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	r := Result{Args: args, Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		e.T.Fatalf("timed out after %s\n%s", e.Timeout, r)
	case errors.As(err, &exitErr):
		r.Code = exitErr.ExitCode()
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		e.T.Fatalf("wisp %s: %v", strings.Join(args, " "), err)
	}
	return r
}

// Poll calls cond until it returns true or timeout passes, and reports whether it did. It checks often at first and
// backs off to a few times per second.
func (e *Env) Poll(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	wait := 5 * time.Millisecond
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(min(wait, time.Until(deadline)+time.Millisecond))
		wait = min(2*wait, 200*time.Millisecond)
	}
}

// WaitFor runs wisp with args until match accepts the result, such as a screen view containing a prompt, and returns
// that result. It fails the test with the last result after timeout.
func (e *Env) WaitFor(timeout time.Duration, match func(Result) bool, args ...string) Result {
	e.T.Helper()
	var last Result
	if !e.Poll(func() bool { last = e.Run(args...); return match(last) }, timeout) {
		e.T.Fatalf("condition not met within %s; last result:\n%s", timeout, last)
	}
	return last
}

// StdoutContains returns a WaitFor matcher for output containing s.
func StdoutContains(s string) func(Result) bool {
	return func(r Result) bool { return strings.Contains(r.Stdout, s) }
}

// Processes returns the IDs of running processes whose executable lives inside the environment.
func (e *Env) Processes() []int {
	var out []int
	for _, p := range testproc.Find(e.Dir) {
		out = append(out, p.PID)
	}
	return out
}

// KillAll kills every process running from the environment, daemons and holders included, and waits until they are
// gone. It looks again after each round, because a process killed mid-way may just have started another.
func (e *Env) KillAll() error {
	for range 3 {
		procs := testproc.Find(e.Dir)
		if len(procs) == 0 {
			return nil
		}
		if left := testproc.Kill(procs, 10*time.Second); len(left) > 0 {
			return fmt.Errorf("processes still running from %s after SIGKILL: %v", e.Dir, left)
		}
	}
	if procs := testproc.Find(e.Dir); len(procs) > 0 {
		return fmt.Errorf("processes keep starting from %s: %v", e.Dir, procs)
	}
	return nil
}

func (e *Env) cleanup() {
	if err := e.KillAll(); err != nil {
		e.T.Error(err)
	}
	if e.T.Failed() && os.Getenv(KeepEnv) == "1" {
		e.T.Logf("kept environment %s", e.Dir)
		return
	}
	// Windows refuses to delete files of processes that are still exiting, so retry briefly.
	var err error
	if !e.Poll(func() bool { err = os.RemoveAll(e.Dir); return err == nil }, 10*time.Second) {
		e.T.Errorf("removing %s: %v", e.Dir, err)
	}
}
