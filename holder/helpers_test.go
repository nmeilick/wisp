package holder_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/internal/testproc"
)

// The test binary plays three roles besides running tests: a holder (re-executed by Spawn), the program inside a
// holder's PTY (HOLDER_TEST_PROGRAM=gen), and a manager process (HOLDER_TEST_MANAGER=1) that a test kills.
func TestMain(m *testing.M) {
	if holder.IsHolderInvocation(os.Args) {
		mc := holder.MainConfig{Factory: testFactory{}, Version: testVersion()}
		switch mc.Version {
		case "breakresume":
			mc = holder.BreakResume(mc)
		case "slowresume":
			mc = holder.SlowResume(mc, time.Second)
		}
		os.Exit(holder.Main(mc))
	}
	switch {
	case os.Getenv("HOLDER_TEST_PROGRAM") == "gen":
		genMain()
		return
	case os.Getenv("HOLDER_TEST_PROGRAM") == "shell":
		shellMain()
		return
	case os.Getenv("HOLDER_TEST_MANAGER") != "":
		os.Exit(managerMain())
	}
	os.Exit(testproc.Main(m))
}

// testVersion simulates versions without build flags: a copy of the test binary in a directory named v2,
// breaklive (its restore fails), breakall (its canary fails too), breakresume (it fails right after the exec), or
// slowresume (it waits a second right after the exec) reports that version.
func testVersion() string {
	exe, err := os.Executable()
	if err != nil {
		return "v1"
	}
	switch v := filepath.Base(filepath.Dir(exe)); v {
	case "v2", "breaklive", "breakall", "breakresume", "slowresume":
		return v
	}
	return "v1"
}

// genMain is the program in the PTY: numbered lines "L00000001" at an interval, and commands on its input:
// "pause", "resume", "flood N" (N lines at once), "exit N", and "say X" (prints "S X").
func genMain() {
	interval := 20 * time.Millisecond
	if v, err := strconv.Atoi(os.Getenv("HOLDER_TEST_INTERVAL_MS")); err == nil {
		interval = time.Duration(v) * time.Millisecond
	}
	// The terminal's echo of typed commands would land in the middle of numbered lines.
	noEcho()
	var mu sync.Mutex
	var paused atomic.Bool
	seq := 0
	out := bufio.NewWriterSize(os.Stdout, 64<<10)
	line := func() {
		seq++
		fmt.Fprintf(out, "L%08d\n", seq)
	}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			cmd, arg, _ := strings.Cut(strings.TrimSpace(sc.Text()), " ")
			mu.Lock()
			switch cmd {
			case "pause":
				paused.Store(true)
			case "resume":
				paused.Store(false)
			case "flood":
				n, _ := strconv.Atoi(arg)
				for i := 0; i < n; i++ {
					line()
				}
			case "say":
				fmt.Fprintf(out, "S %s\n", arg)
			case "exit":
				code, _ := strconv.Atoi(arg)
				out.Flush()
				os.Exit(code)
			}
			out.Flush()
			mu.Unlock()
		}
	}()
	for {
		mu.Lock()
		if !paused.Load() {
			line()
			out.Flush()
		}
		mu.Unlock()
		time.Sleep(interval)
	}
}

// shellMain is a shell-like program: a prompt, and an answer to every line the terminal's line discipline hands
// it (echo stays on, as in a shell).
func shellMain() {
	out := bufio.NewWriter(os.Stdout)
	fmt.Fprint(out, "$ ")
	out.Flush()
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "exit" {
			return
		}
		fmt.Fprintf(out, "you said %s\n$ ", line)
		out.Flush()
	}
}

// managerMain spawns a holder and then waits to be killed: a manager process whose end the holder must survive. It
// spawns once a line arrives on stdin, so a test can first put it into a job.
func managerMain() int {
	bufio.NewReader(os.Stdin).ReadString('\n')
	var p holder.Params
	if err := api.DecodeLenient([]byte(os.Getenv("HOLDER_TEST_MANAGER")), &p); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if os.Getenv("HOLDER_TEST_IGNORE_SIGNALS") != "" {
		ignoreStopSignals()
	}
	sp, err := holder.Spawn(context.Background(), holder.SpawnConfig{Params: p, Env: testEnv()})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("%d\n", sp.PID)
	time.Sleep(time.Hour)
	return 0
}

// spawnFromProcess starts a holder from a manager process of its own, started with env added, and returns the
// holder and a function that kills the manager process.
func spawnFromProcess(t *testing.T, p holder.Params, env ...string) (*spawned, func()) {
	t.Helper()
	if p.ID == "" {
		p.ID = newID(t)
	}
	if p.Dir == "" {
		p.Dir = runtimeDir(t)
	}
	data, err := api.Encode(p)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	cmd := exec.Command(exe)
	cmd.Env = append(append(os.Environ(), "HOLDER_TEST_MANAGER="+string(data)), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	kill := startManagerProcess(t, cmd)
	in.Write([]byte("go\n"))
	buf := make([]byte, 32)
	n, err := out.Read(buf)
	if err != nil {
		kill()
		cmd.Wait()
		t.Fatalf("manager process: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		kill()
		cmd.Wait()
		t.Fatalf("manager process said %q", buf[:n])
	}
	t.Cleanup(pinPID(pid))
	return &spawned{rv: holder.Rendezvous{Dir: p.Dir}, id: p.ID, pid: pid}, func() {
		kill()
		cmd.Wait()
	}
}

// testEnv is the holder environment: sanitized, plus what Go's test tooling needs.
func testEnv() []string {
	env := holder.SanitizeEnv(os.Environ())
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOCOVERDIR=") || strings.HasPrefix(kv, "GORACE=") {
			env = append(env, kv)
		}
	}
	return env
}

// runtimeDir returns a short private directory for sockets.
func runtimeDir(t *testing.T) string {
	t.Helper()
	base := ""
	if runtime.GOOS != "windows" {
		base = "/tmp"
	}
	d, err := os.MkdirTemp(base, "wh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func newID(t *testing.T) api.ID {
	id, err := api.NewID(api.KindSession, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// shellSpec runs the shell-like program in a real session.
func shellSpec(t *testing.T) api.Spec {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return api.Spec{Program: api.Program{Argv: []string{exe}, Env: []string{"HOLDER_TEST_PROGRAM=shell"}}, Cols: 80,
		Rows: 24}
}

// genSpec runs the gen program; mini selects the test host.
func genSpec(t *testing.T, mini bool, extraEnv ...string) api.Spec {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := api.Spec{Program: api.Program{Argv: []string{exe}, Env: append([]string{"HOLDER_TEST_PROGRAM=gen"}, extraEnv...)},
		Cols: 80, Rows: 24}
	if mini {
		s.Meta = map[string]string{"holder-test": "mini"}
	}
	return s
}

// spawned is a holder started for a test.
type spawned struct {
	rv  holder.Rendezvous
	id  api.ID
	pid int
	log string
}

// spawn starts a holder and arranges for it to be killed and its log shown on failure.
func spawn(t *testing.T, p holder.Params) *spawned {
	t.Helper()
	if p.ID == "" {
		p.ID = newID(t)
	}
	if p.Dir == "" {
		p.Dir = runtimeDir(t)
	}
	logDir := t.TempDir()
	if _, seen := checkedTests.LoadOrStore(t, true); !seen {
		// Registered before the first holder's kill below, the check runs after every holder of the test was killed:
		// a process left running from the test's directories (a holder upgraded to a copy of the test binary,
		// see copyExe) fails the test.
		testproc.Cleanup(t, filepath.Dir(logDir))
		t.Cleanup(func() { checkedTests.Delete(t) })
	}
	logPath := filepath.Join(logDir, "holder.log")
	lf, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sp, err := holder.Spawn(ctx, holder.SpawnConfig{Params: p, Env: testEnv(), Stderr: lf})
	if err != nil {
		t.Fatalf("spawn: %v (log: %s)", err, readFile(logPath))
	}
	s := &spawned{rv: holder.Rendezvous{Dir: p.Dir}, id: p.ID, pid: sp.PID, log: logPath}
	kill := pinPID(s.pid)
	t.Cleanup(func() {
		kill()
		if t.Failed() {
			t.Logf("holder log:\n%s", readFile(logPath))
		}
	})
	return s
}

// checkedTests holds the tests whose leftover processes spawn already checks.
var checkedTests sync.Map // *testing.T → bool

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

// pinPID takes a handle on process pid now, while it surely is the process the test started, and returns a func that
// kills it through that handle. On Windows and on Linux with pidfd the handle stays bound to that process, so a later
// process that reuses the ID is never hit; elsewhere it falls back to the ID.
func pinPID(pid int) func() {
	p, err := os.FindProcess(pid)
	if err != nil {
		return func() {}
	}
	return func() {
		_ = p.Kill()
		_ = p.Release()
	}
}

// manager is an in-process test manager of one holder.
type manager struct {
	t    *testing.T
	conn *holder.Conn
	col  *collector

	mu     sync.Mutex
	closed error
	exits  []proto.Exit
	events int
}

// adopt connects to s and adopts it with the epoch (zero: one above the holder's).
func adopt(t *testing.T, s *spawned, epoch uint64, col *collector, opts ...func(*holder.AdoptOptions)) (*manager, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := s.rv.Connect(ctx, s.id)
	if err != nil {
		return nil, err
	}
	if epoch == 0 {
		epoch = p.Info().Epoch + 1
	}
	m := &manager{t: t, col: col}
	o := holder.AdoptOptions{Epoch: epoch, Output: col != nil, Handlers: holder.Handlers{
		Exit: func(e proto.Exit) {
			m.mu.Lock()
			m.exits = append(m.exits, e)
			m.mu.Unlock()
		},
		Event: func(proto.Event) {
			m.mu.Lock()
			m.events++
			m.mu.Unlock()
		},
		Closed: func(err error) {
			m.mu.Lock()
			m.closed = err
			m.mu.Unlock()
		},
	}}
	if col != nil {
		o.Handlers.Output, o.Handlers.Gap = col.output, col.gap
	}
	for _, f := range opts {
		f(&o)
	}
	c, err := p.Adopt(ctx, o)
	if err != nil {
		return nil, err
	}
	m.conn = c
	t.Cleanup(func() { c.Close() })
	return m, nil
}

func mustAdopt(t *testing.T, s *spawned, epoch uint64, col *collector, opts ...func(*holder.AdoptOptions)) *manager {
	t.Helper()
	m, err := adopt(t, s, epoch, col, opts...)
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	return m
}

func (m *manager) closedErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *manager) exitList() []proto.Exit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]proto.Exit(nil), m.exits...)
}

func (m *manager) say(text string) {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := m.conn.Session().Input(ctx, api.Batch{Steps: []api.Step{{Text: text + "\r"}}}); err != nil {
		m.t.Fatalf("input %q: %v", text, err)
	}
}

func (m *manager) screen() string {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sc, err := m.conn.Session().Screen(ctx, api.ViewSpec{})
	if err != nil {
		m.t.Fatalf("screen: %v", err)
	}
	return sc.Text
}

func (m *manager) status() api.SessionInfo {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := m.conn.Session().Status(ctx)
	if err != nil {
		m.t.Fatalf("status: %v", err)
	}
	return st
}

// collector rebuilds the output stream from what managers receive and checks it: offsets never skip without a gap
// report, and bytes sent again (at-least-once) match what came before.
type collector struct {
	mu      sync.Mutex
	started bool
	next    uint64
	data    []byte // the current run since the last gap
	runs    [][]byte
	gaps    [][2]uint64 // the bytes lost: each gap less what arrived before it
	froms   []uint64    // where each gap started as the holder reported it
	resent  int
	errs    []string
}

func (c *collector) output(off uint64, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		c.started, c.next = true, off
	}
	switch {
	case off > c.next:
		c.errs = append(c.errs, fmt.Sprintf("hole: expected offset %d, got %d", c.next, off))
		c.flush()
		c.next = off
	case off < c.next:
		n := c.next - off
		if n > uint64(len(data)) {
			n = uint64(len(data))
		}
		if uint64(len(c.data)) >= c.next-off && !bytes.Equal(c.data[uint64(len(c.data))-(c.next-off):][:n], data[:n]) {
			c.errs = append(c.errs, fmt.Sprintf("resent bytes at %d differ", off))
		}
		c.resent += int(n)
		data = data[n:]
	}
	c.data = append(c.data, data...)
	c.next += uint64(len(data))
}

func (c *collector) gap(from, to uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		c.started, c.next = true, from
	}
	switch {
	case from > c.next:
		c.errs = append(c.errs, fmt.Sprintf("gap from %d, expected %d", from, c.next))
	case to <= c.next:
		// Delivered before, but not acknowledged before the manager was killed.
		return
	}
	c.gaps = append(c.gaps, [2]uint64{max(from, c.next), to})
	c.froms = append(c.froms, from)
	c.flush()
	c.next = to
}

func (c *collector) flush() {
	if len(c.data) > 0 {
		c.runs = append(c.runs, c.data)
	}
	c.data = nil
}

// gapList returns the gaps so far and where the holder said each started.
func (c *collector) gapList() ([][2]uint64, []uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.gaps), slices.Clone(c.froms)
}

// resentBytes returns how many bytes arrived a second time.
func (c *collector) resentBytes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.resent
}

func (c *collector) end() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.next
}

// check verifies that within every run between gaps the numbered lines follow each other, and returns how many
// lines it checked. A ConPTY re-encodes the program's output, so on Windows only offsets are checked.
func (c *collector) check(t *testing.T) (lines int) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.errs {
		t.Error(e)
	}
	if runtime.GOOS == "windows" {
		return -1
	}
	runs := append(append([][]byte(nil), c.runs...), c.data)
	for ri, run := range runs {
		text := string(run)
		parts := strings.Split(strings.ReplaceAll(text, "\r", ""), "\n")
		if ri > 0 && len(parts) > 0 {
			parts = parts[1:] // the first line after a gap may be partial
		}
		if len(parts) > 0 {
			parts = parts[:len(parts)-1] // and so may the last
		}
		prev := -1
		for _, p := range parts {
			if !strings.HasPrefix(p, "L") || len(p) != 9 {
				continue
			}
			n, err := strconv.Atoi(p[1:])
			if err != nil {
				continue
			}
			if prev >= 0 && n != prev+1 {
				i := strings.Index(text, p)
				t.Errorf("run %d: line %d follows %d near %q", ri, n, prev, text[max(0, i-120):min(len(text), i+40)])
				return lines
			}
			prev = n
			lines++
		}
	}
	return lines
}

// eventually polls cond until it holds or the timeout passes.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// info connects to a holder without adopting it.
func info(t *testing.T, s *spawned) proto.Info {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := s.rv.Connect(ctx, s.id)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()
	return p.Info()
}

// gone reports whether the holder's endpoint has disappeared.
func gone(s *spawned) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	p, err := s.rv.Connect(ctx, s.id)
	if err != nil {
		return true
	}
	p.Close()
	return false
}
