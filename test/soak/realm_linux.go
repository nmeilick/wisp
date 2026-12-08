package soak

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nmeilick/wisp/client"
)

// Config configures a soak run.
type Config struct {
	// Dir is the run directory: the realm's directories, logs, recordings, and the results. It must not exist or be
	// empty.
	Dir string
	// BinA and BinB are two builds of wisp from the same code with different version strings (VersionA, VersionB);
	// holders are upgraded from one to the other and back.
	BinA, BinB         string
	VersionA, VersionB string
	// Self is this program; sessions run copies of it as their generator and TUI programs.
	Self string
	// Sessions is how many sessions run at a time.
	Sessions int
	// Duration is how long the chaos phase lasts.
	Duration time.Duration
	// ChaosEvery is the mean time between two chaos events (manager kills, upgrades, holder kills, locks, ...).
	ChaosEvery time.Duration
	// UpgradeEvery is the mean time between two holder upgrades.
	UpgradeEvery time.Duration
	// RateScale multiplies generator output rates, ChurnScale divides the time between a follower's detaches and
	// resumes, and InputScale divides the pauses between inputs; zero means 1.
	RateScale, ChurnScale, InputScale float64
	// Clients spreads the sessions' requests and streams over this many clients, each with a daemon token of its
	// own, since the server bounds requests and streams per principal; zero uses only the driver's own client.
	Clients int
	// Calm is the last part of the chaos phase, in which the manager is no longer killed, so its memory can be
	// watched over a long life.
	Calm time.Duration
	// Sample is the time between two memory samples.
	Sample time.Duration
	Log    *slog.Logger
}

// Driver runs one soak.
type Driver struct {
	cfg  Config
	log  *slog.Logger
	bin  string // the realm's wisp binary, which upgrades replace
	self string // the realm's copy of the soak binary
	sock string
	env  []string

	mgr  *manager
	sys  *client.Client
	pool []*client.Client // clients with daemon tokens of their own (Config.Clients)

	// chaosGen changes at the start and end of every disruption (manager kill or start, upgrade); chaosActive counts
	// disruptions in progress. An operation that fails while either says a disruption overlapped it is tolerated.
	chaosGen    atomic.Uint64
	chaosActive atomic.Int64
	lastCalm    atomic.Int64  // when the latest disruption ended, in Unix nanoseconds
	reqs        chan struct{} // bounds requests in flight below the server's per-client limit

	stats *stats
	// hard ends shortly after the chaos phase; disruptions run under it, so none outlasts the run by much.
	hard atomic.Pointer[context.Context]
	// finishCtx is the end-of-run checks' context once they run.
	finishCtx atomic.Pointer[context.Context]

	mu       sync.Mutex
	sessions []*sess
	nextIdx  int
	dtokens  map[string]bool // daemon token labels that should exist
	version  string          // the version holders were last upgraded to

	violLog, tolLog, eventLog *os.File
}

// stats are the run's counters; violations are counted under "violation:<kind>".
type stats struct {
	mu    sync.Mutex
	c     map[string]int64
	first []string // the first violations, for the summary
}

func (s *stats) add(k string, n int64) {
	s.mu.Lock()
	s.c[k] += n
	s.mu.Unlock()
}

func (s *stats) snapshot() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[string]int64, len(s.c))
	for k, v := range s.c {
		m[k] = v
	}
	return m
}

func (d *Driver) count(k string) { d.stats.add(k, 1) }

// violate records a broken guarantee.
func (d *Driver) violate(kind, format string, args ...any) {
	if d.pastDeadline() && hasContextErr(args) {
		// The run's own deadline (or Ctrl-C) cut this operation short; that says nothing about wisp. Only a failure
		// whose error is the context's is skipped, never a check that found something wrong. Past the deadline this
		// also skips a request's own timeout, which then cannot be told apart.
		d.count("after_deadline:" + kind)
		return
	}
	d.record(kind, format, args...)
}

// hasContextErr reports whether one of a violation's arguments is a context's error.
func hasContextErr(args []any) bool {
	for _, a := range args {
		if err, ok := a.(error); ok && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return true
		}
	}
	return false
}

// pastDeadline reports whether the phase that runs now has passed its deadline: the disruptions after the chaos
// phase's grace, or the end-of-run checks after theirs.
func (d *Driver) pastDeadline() bool {
	if f := d.finishCtx.Load(); f != nil {
		return (*f).Err() != nil
	}
	h := d.hard.Load()
	return h != nil && (*h).Err() != nil
}

// record records a violation unconditionally.
func (d *Driver) record(kind, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("%s %s: %s\n", time.Now().Format(time.RFC3339Nano), kind, msg)
	d.stats.add("violation:"+kind, 1)
	d.stats.add("violations", 1)
	d.stats.mu.Lock()
	if len(d.stats.first) < 100 {
		d.stats.first = append(d.stats.first, strings.TrimSpace(line))
	}
	d.stats.mu.Unlock()
	_, _ = d.violLog.WriteString(line)
	d.log.Warn("violation", "kind", kind, "msg", msg)
}

// tolerate records an error that a disruption explains, for later inspection.
func (d *Driver) tolerate(what string, err error) {
	d.count("tolerated:" + what)
	_, _ = fmt.Fprintf(d.tolLog, "%s %s: %v\n", time.Now().Format(time.RFC3339Nano), what, err)
}

// event records a chaos action.
func (d *Driver) event(format string, args ...any) {
	_, _ = fmt.Fprintf(d.eventLog, "%s %s\n", time.Now().Format(time.RFC3339Nano), fmt.Sprintf(format, args...))
}

// mark returns the disruption state to compare with tolerable after an operation failed.
func (d *Driver) mark() uint64 { return d.chaosGen.Load() }

// tolerable reports whether a disruption explains the failure of an operation that started at mark m: one is in
// progress, or one began after the operation started and ended moments ago. A failure long after the last
// disruption ended is not excused, even for an operation that started before it.
func (d *Driver) tolerable(m uint64) bool {
	if d.chaosActive.Load() > 0 {
		return true
	}
	return d.chaosGen.Load() != m && time.Since(time.Unix(0, d.lastCalm.Load())) < disruptionGrace
}

// disruptionGrace is how long after a disruption ends failures it caused may still surface (a request that was
// already on its way, a stream whose end arrives late).
const disruptionGrace = 10 * time.Second

// disrupt marks the start of a disruption and returns the function that marks its end; calling it again does
// nothing.
func (d *Driver) disrupt() func() {
	d.chaosActive.Add(1)
	d.chaosGen.Add(1)
	return sync.OnceFunc(func() {
		d.lastCalm.Store(time.Now().UnixNano())
		d.chaosGen.Add(1)
		d.chaosActive.Add(-1)
	})
}

// call runs one request with a timeout, within the bound of requests in flight.
func (d *Driver) call(ctx context.Context, timeout time.Duration, f func(ctx context.Context) error) error {
	select {
	case d.reqs <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-d.reqs }()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return f(ctx)
}

func newDriver(cfg Config) (*Driver, error) {
	if cfg.Sessions <= 0 {
		cfg.Sessions = 60
	}
	if cfg.ChaosEvery <= 0 {
		cfg.ChaosEvery = 10 * time.Second
	}
	for _, f := range []*float64{&cfg.RateScale, &cfg.ChurnScale, &cfg.InputScale} {
		if *f <= 0 {
			*f = 1
		}
	}
	if cfg.UpgradeEvery <= 0 {
		cfg.UpgradeEvery = 3 * time.Minute
	}
	if cfg.Sample <= 0 {
		cfg.Sample = 30 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(os.Stdout, nil))
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// Processes report their executables with symbolic links resolved; the leak scan compares against dir.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("%s is not empty", dir)
	}
	cfg.Dir = dir
	d := &Driver{cfg: cfg, log: cfg.Log, reqs: make(chan struct{}, 40+48*cfg.Clients), dtokens: map[string]bool{},
		stats: &stats{c: map[string]int64{}}, version: cfg.VersionA}
	for _, sub := range []string{"bin", "builds", "home", "config", "state", "data", "cache", "tmp", "logs", "rec", "heap"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "run"), 0o700); err != nil {
		return nil, err
	}
	for _, c := range []struct{ src, dst string }{
		{cfg.BinA, "builds/wisp-a"}, {cfg.BinB, "builds/wisp-b"}, {cfg.Self, "bin/soak"},
	} {
		if err := copyFile(c.src, filepath.Join(dir, c.dst)); err != nil {
			return nil, err
		}
	}
	d.bin = filepath.Join(dir, "bin", "wisp")
	d.self = filepath.Join(dir, "bin", "soak")
	if err := d.install("a"); err != nil {
		return nil, err
	}
	d.sock = filepath.Join(dir, "run", "wisp", "manager.sock")
	d.env = realmEnv(dir)
	open := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, "logs", name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	}
	if d.violLog, err = open("violations.log"); err != nil {
		return nil, err
	}
	if d.tolLog, err = open("tolerated.log"); err != nil {
		return nil, err
	}
	if d.eventLog, err = open("events.log"); err != nil {
		return nil, err
	}
	d.mgr = &manager{d: d}
	return d, nil
}

// realmEnv is the environment of the manager: this process's without anything that would point wisp at another
// realm, with the run directory's home and XDG directories.
func realmEnv(dir string) []string {
	var env []string
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "WISP_") || k == "HOME" || k == "TMPDIR" {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"HOME="+filepath.Join(dir, "home"),
		"XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
		"XDG_STATE_HOME="+filepath.Join(dir, "state"),
		"XDG_DATA_HOME="+filepath.Join(dir, "data"),
		"XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
		"XDG_RUNTIME_DIR="+filepath.Join(dir, "run"),
		"TMPDIR="+filepath.Join(dir, "tmp"),
		"SOAK_REALM="+dir,
		// A wisp built with -tags soakprof writes the manager's heap profiles here.
		"SOAK_HEAPDIR="+filepath.Join(dir, "heap"),
	)
}

// programEnv is the environment of every program a session runs; SOAK_REALM lets the leak check find them.
func (d *Driver) programEnv() []string {
	return []string{"SOAK_REALM=" + d.cfg.Dir, "PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" +
		filepath.Join(d.cfg.Dir, "home"), "PS1=$ ", "LANG=C"}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// install puts build "a" or "b" in place as the realm's wisp binary, atomically, as a package update would.
func (d *Driver) install(which string) error {
	tmp := d.bin + ".new"
	_ = os.Remove(tmp)
	if err := os.Link(filepath.Join(d.cfg.Dir, "builds", "wisp-"+which), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, d.bin)
}

// readyTimeout bounds a manager's start, adoption included.
const readyTimeout = 3 * time.Minute

// errRunning is start's answer when a manager runs already.
var errRunning = errors.New("a manager runs already")

// manager runs and kills the realm's manager, 'wisp daemon run'.
type manager struct {
	d      *Driver
	mu     sync.Mutex
	cmd    *exec.Cmd
	pid    int
	done   chan struct{}
	killed bool // the driver ended this process on purpose
	starts int
}

// start starts a manager and, when wait is set, returns once it serves.
func (m *manager) start(ctx context.Context, wait bool) error {
	// The lock covers starting the process, not waiting for it to serve, so kill and running answer meanwhile.
	m.mu.Lock()
	locked := true
	defer func() {
		if locked {
			m.mu.Unlock()
		}
	}()
	if m.cmd != nil {
		return errRunning
	}
	logf, err := os.OpenFile(filepath.Join(m.d.cfg.Dir, "logs", "manager.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND,
		0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	m.starts++
	fmt.Fprintf(logf, "=== start %d at %s\n", m.starts, time.Now().Format(time.RFC3339Nano))
	cmd := exec.Command(m.d.bin, "daemon", "run", "--ready-fd", "3")
	cmd.Env = m.d.env
	cmd.Dir = m.d.cfg.Dir
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.ExtraFiles = []*os.File{w}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	w.Close()
	m.cmd, m.pid, m.done, m.killed = cmd, cmd.Process.Pid, make(chan struct{}), false
	done := m.done
	go func() {
		_ = cmd.Wait()
		m.mu.Lock()
		unexpected := m.cmd == cmd && !m.killed
		if m.cmd == cmd {
			m.cmd = nil
		}
		m.mu.Unlock()
		close(done)
		if unexpected {
			m.d.violate("manager-exit", "the manager (pid %d) exited on its own: %v", cmd.Process.Pid, cmd.ProcessState)
		}
	}()
	m.mu.Unlock()
	locked = false
	if !wait {
		return nil
	}
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err == nil && strings.TrimSpace(line) != "ready" {
			err = fmt.Errorf("unexpected ready line %q", line)
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			return fmt.Errorf("the manager did not get ready: %w", err)
		}
		return nil
	case <-time.After(readyTimeout):
		return fmt.Errorf("the manager did not get ready within %s", readyTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// kill ends the manager with SIGKILL and waits until it is gone.
func (m *manager) kill() {
	m.mu.Lock()
	cmd, done := m.cmd, m.done
	if cmd != nil {
		m.killed = true
		_ = cmd.Process.Signal(syscall.SIGKILL)
	}
	m.mu.Unlock()
	if cmd != nil {
		<-done
	}
}

// running reports the manager's process id, or 0.
func (m *manager) running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil {
		return 0
	}
	return m.pid
}

// expectExit tells the manager's watcher that the process is about to exit on request, not by a crash.
func (m *manager) expectExit() {
	m.mu.Lock()
	m.killed = true
	m.mu.Unlock()
}

// waitStopped waits for a manager that was asked to stop to exit.
func (m *manager) waitStopped(timeout time.Duration) bool {
	m.mu.Lock()
	cmd, done := m.cmd, m.done
	m.mu.Unlock()
	if cmd == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// proc is one process of the machine as /proc shows it.
type proc struct {
	pid, ppid int
	state     byte
	exe, cmd  string
	realm     bool // its environment or executable belongs to this run
}

// scanProcs lists the processes that belong to the run directory dir, with every process's parent so callers can
// walk ancestry.
func scanProcs(dir string) (mine map[int]proc, parent map[int]int) {
	mine, parent = map[int]proc{}, map[int]int{}
	ents, _ := os.ReadDir("/proc")
	marker := []byte("SOAK_REALM=" + dir + "\x00")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may hold spaces and parentheses.
		i := strings.LastIndexByte(string(stat), ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(stat[i+1:]))
		if len(f) < 2 {
			continue
		}
		ppid, _ := strconv.Atoi(f[1])
		parent[pid] = ppid
		// Holders harden themselves (not dumpable), which hides their exe and environ but not their command line.
		exe, _ := os.Readlink("/proc/" + e.Name() + "/exe")
		envb, _ := os.ReadFile("/proc/" + e.Name() + "/environ")
		cmdb, _ := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		realm := strings.HasPrefix(exe, dir+"/") || bytesContains(envb, marker) || strings.HasPrefix(string(cmdb), dir+"/")
		if !realm {
			continue
		}
		mine[pid] = proc{pid: pid, ppid: ppid, state: f[0][0], exe: exe,
			cmd: strings.TrimSpace(strings.ReplaceAll(string(cmdb), "\x00", " ")), realm: true}
	}
	return mine, parent
}

func bytesContains(b, sub []byte) bool {
	return len(sub) > 0 && strings.Contains(string(b), string(sub))
}

// alive reports whether a process exists and is not a zombie.
func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(stat), ')')
	if i < 0 || i+2 >= len(stat) {
		return false
	}
	return stat[i+2] != 'Z' && stat[i+2] != 'X'
}

// median returns the median of xs (0 for none).
func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	sort.Float64s(s)
	return s[len(s)/2]
}
