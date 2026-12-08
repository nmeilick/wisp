//go:build linux || darwin

package pty

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func helperSize() (int, int) {
	ws, err := unix.IoctlGetWinsize(0, unix.TIOCGWINSZ)
	if err != nil {
		return -1, -1
	}
	return int(ws.Col), int(ws.Row)
}

func helperOSCommand(cmd, arg string) bool {
	switch cmd {
	case "noecho", "echo":
		t, err := unix.IoctlGetTermios(0, ioctlGetTermios)
		if err != nil {
			fmt.Printf("ERR %v\r\n", err)
			return true
		}
		if cmd == "noecho" {
			t.Lflag &^= unix.ECHO
		} else {
			t.Lflag |= unix.ECHO
		}
		if err := unix.IoctlSetTermios(0, ioctlSetTermios, t); err != nil {
			fmt.Printf("ERR %v\r\n", err)
			return true
		}
		fmt.Printf("MODE %s\r\n", cmd)
	case "stall":
		// Non-canonical, so that unread input fills the queue and blocks the writer; in canonical mode macOS
		// drops what does not fit in a line.
		if t, err := unix.IoctlGetTermios(0, ioctlGetTermios); err == nil {
			t.Lflag &^= unix.ICANON | unix.ECHO
			unix.IoctlSetTermios(0, ioctlSetTermios, t)
		}
		fmt.Print("STALLED\r\n")
		time.Sleep(time.Hour)
	case "spawnpg":
		c := exec.Command(os.Args[0])
		c.Env = append(os.Environ(), helperEnv+"=sleep")
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := c.Start(); err != nil {
			fmt.Printf("ERR %v\r\n", err)
			return true
		}
		fmt.Printf("CHILD %d\r\n", c.Process.Pid)
	case "hupignore":
		signal.Ignore(syscall.SIGHUP)
		fmt.Print("IGNORING\r\n")
	case "usr1":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGUSR1)
		go func() {
			for range c {
				fmt.Print("USR1\r\n")
			}
		}()
		fmt.Print("ARMED\r\n")
	case "fg":
		// A child in a new process group that becomes the terminal's foreground group, as a shell's job would.
		c := exec.Command(os.Args[0])
		c.Env = append(os.Environ(), helperEnv+"=fgchild")
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
		c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Foreground: true, Ctty: 0}
		if err := c.Run(); err != nil {
			fmt.Printf("ERR %v\r\n", err)
		}
		fmt.Print("FGDONE\r\n")
		if arg == "hold" {
			// Reading on from the background would fail and end this session leader, which hangs up the job.
			time.Sleep(time.Hour)
		}
	default:
		return false
	}
	return true
}

func helperOSMode(mode string) (int, bool) {
	switch mode {
	case "fgchild":
		fmt.Printf("FG %d\r\n", os.Getpid())
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			switch strings.TrimSpace(sc.Text()) {
			case "done":
				return 0, true
			case "orphan":
				// Leave a member behind in this process group, which stays in the foreground.
				c := exec.Command(os.Args[0])
				c.Env = append(os.Environ(), helperEnv+"=sleep")
				if err := c.Start(); err != nil {
					fmt.Printf("ERR %v\r\n", err)
					return 1, true
				}
				fmt.Printf("MEMBER %d\r\n", c.Process.Pid)
				return 0, true
			}
		}
		return 0, true
	case "holder":
		return helperHolder(), true
	case "adopt":
		return helperAdopt(), true
	}
	return 0, false
}

func TestGuardedWriteAndSample(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	s, err := p.Sample()
	if err != nil {
		t.Fatal(err)
	}
	if s.Fields != FieldForeground|FieldName|FieldModes || s.Foreground != p.Pid() || s.Leader != p.Pid() ||
		s.Name == "" || !s.Echo || !s.Canonical || s.Hidden() {
		t.Fatalf("sample %+v", s)
	}
	_, err = p.WriteGuarded(context.Background(), []byte("refused\r"), Guard{EchoOff: true})
	var ge *GuardError
	if !errors.Is(err, ErrGuard) || !errors.As(err, &ge) || !ge.Sample.Echo {
		t.Fatalf("guarded write with echo on: %v", err)
	}
	write(t, p, "noecho\r")
	o.expect(t, "MODE noecho")
	if s, err = p.Sample(); err != nil || !s.Hidden() {
		t.Fatalf("sample after noecho %+v, %v", s, err)
	}
	if _, err := p.WriteGuarded(context.Background(), []byte("secret\r"), Guard{EchoOff: true, Foreground: p.Pid()}); err != nil {
		t.Fatal(err)
	}
	o.expect(t, "GOT:secret")
	if strings.Contains(o.text(), "refused") {
		t.Fatal("refused input reached the program")
	}
	if strings.Contains(o.text(), "MODE noecho\r\nsecret") {
		t.Fatal("hidden input was echoed")
	}

	// A job in its own foreground process group moves the foreground away from the program.
	write(t, p, "fg\r")
	text := o.expect(t, "FG ")
	fg, _ := strconv.Atoi(strings.Fields(text[strings.Index(text, "FG ")+3:])[0])
	s, err = p.Sample()
	if err != nil || s.Foreground != fg || s.Leader != fg || s.Foreground == p.Pid() {
		t.Fatalf("sample with foreground job %d: %+v, %v", fg, s, err)
	}
	if _, err := p.WriteGuarded(context.Background(), []byte("x"), Guard{Foreground: p.Pid()}); !errors.Is(err, ErrGuard) {
		t.Fatalf("guarded write for the background group: %v", err)
	}
	ds, err := p.Descendants()
	if err != nil || len(ds) != 1 || ds[0].Pid != fg || ds[0].Pgid != fg || ds[0].Sid != p.Pid() {
		t.Fatalf("descendants %+v, %v", ds, err)
	}
	if _, err := p.WriteGuarded(context.Background(), []byte("done\r"), Guard{Foreground: fg}); err != nil {
		t.Fatal(err)
	}
	o.expect(t, "FGDONE")
}

// TestSignalForegroundWithoutLeader checks that a foreground job whose group leader has exited, like the end of a
// pipeline, is still signalled.
func TestSignalForegroundWithoutLeader(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	write(t, p, "fg hold\r")
	o.expect(t, "FG ")
	write(t, p, "orphan\r")
	text := o.expect(t, "FGDONE")
	member, _ := strconv.Atoi(strings.Fields(text[strings.Index(text, "MEMBER ")+7:])[0])
	if err := p.SignalGroup(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitGone(t, member)
}

// TestOutputOutlivesProgram checks that output written just before the program ends is still read. macOS discards
// a master's unread output when the last slave descriptor closes, unless the Process holds one.
func TestOutputOutlivesProgram(t *testing.T) {
	p, err := Start(context.Background(), helperSpec(t, "burst"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	deadline := time.Now().Add(10 * time.Second)
	for !exiting(p.Pid()) {
		if time.Now().After(deadline) {
			t.Fatal("program did not start to exit")
		}
		time.Sleep(time.Millisecond)
	}
	o := collect(p)
	o.expect(t, "LAST")
	if err := o.expectEnd(t); err != io.EOF {
		t.Fatalf("read ended with %v, want io.EOF", err)
	}
	if st := waitExit(t, p); st.Code != 0 {
		t.Fatalf("status %+v", st)
	}
}

// defaultHangup makes the test binary handle SIGHUP until the test ends, so the programs it starts get the
// default action even when the test runner ignores the signal (nohup); Go passes an inherited SIG_IGN for SIGHUP
// on to its children unless it handles the signal.
func defaultHangup(t *testing.T) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(c) })
}

func TestSignalAndStop(t *testing.T) {
	defaultHangup(t)
	t.Run("signal", func(t *testing.T) {
		p, _ := startHelper(t, "echo", Size{})
		if err := p.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if st := waitExit(t, p); st.Signal != syscall.SIGTERM || st.Code != -1 || st.Stopped {
			t.Fatalf("status %+v", st)
		}
		if err := p.Signal(syscall.SIGTERM); err != ErrExited {
			t.Fatalf("signal after exit: %v", err)
		}
	})
	t.Run("hangup", func(t *testing.T) {
		p, _ := startHelper(t, "echo", Size{})
		st, err := p.Stop(context.Background(), 10*time.Second)
		if err != nil || st.Signal != syscall.SIGHUP || !st.Stopped {
			t.Fatalf("status %+v, %v", st, err)
		}
	})
	t.Run("kill group after grace", func(t *testing.T) {
		p, o := startHelper(t, "echo", Size{})
		write(t, p, "hupignore\r")
		o.expect(t, "IGNORING")
		// In its own process group, the child is reached only through the session.
		write(t, p, "spawnpg\r")
		text := o.expect(t, "CHILD ")
		child, _ := strconv.Atoi(strings.Fields(text[strings.Index(text, "CHILD ")+6:])[0])
		ds, err := p.Descendants()
		if err != nil || len(ds) != 1 || ds[0].Pid != child || ds[0].Pgid != child || ds[0].Sid != p.Pid() {
			t.Fatalf("descendants %+v, %v", ds, err)
		}
		st, err := p.Stop(context.Background(), 100*time.Millisecond)
		if err != nil || st.Signal != syscall.SIGKILL || !st.Stopped {
			t.Fatalf("status %+v, %v", st, err)
		}
		waitGone(t, child)
	})
}

// waitGone waits until pid no longer exists. The process is an orphan whose new parent collects it.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for unix.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("process %d still exists", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPauseLeavesMasterAndChildAlone(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	write(t, p, "usr1\r")
	o.expect(t, "ARMED")
	before := o.text()

	p.Pause()
	if err := p.Signal(syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	// The output waits in the kernel: no read is in flight to take it.
	fds := []unix.PollFd{{Fd: int32(p.master), Events: unix.POLLIN}}
	if n, err := unix.Poll(fds, 10000); err != nil || n != 1 {
		t.Fatalf("poll: %d, %v", n, err)
	}
	if o.text() != before {
		t.Fatal("output was read while paused")
	}
	p.Resume()
	o.expect(t, "USR1")

	// The program's end is not collected while paused. (Its output is read first: macOS discards what the master
	// has not read once the last slave descriptor closes.)
	p.Pause()
	if err := p.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := newExitWatcher(p.Pid(), -1).wait(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
		t.Fatal("status collected while paused")
	default:
	}
	h, err := p.Handoff()
	if err != nil || h.Pid != p.Pid() || h.Master != p.master || h.Exit != nil {
		t.Fatalf("handoff %+v, %v", h, err)
	}
	p.Resume()
	if st := waitExit(t, p); st.Signal != syscall.SIGKILL {
		t.Fatalf("status %+v", st)
	}
	if _, err := p.Handoff(); err != ErrNotPaused {
		t.Fatalf("handoff while running: %v", err)
	}
}

// TestBlockedWrite checks that Pause interrupts a write blocked on a program that does not read, and that the write
// can still be cancelled after the Process resumed.
func TestBlockedWrite(t *testing.T) {
	p, o := startHelper(t, "echo", Size{})
	write(t, p, "stall\r")
	o.expect(t, "STALLED")
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		n   int
		err error
	}
	res := make(chan result, 1)
	big := make([]byte, 1<<20)
	go func() {
		n, err := p.WriteGuarded(ctx, big, Guard{})
		res <- result{n, err}
	}()
	// Wait until the write has filled the input queue, which then refuses even a single byte.
	deadline := time.Now().Add(10 * time.Second)
	for {
		p.mu.Lock()
		writing := p.writing
		p.mu.Unlock()
		if _, err := unix.Write(p.master, []byte{0}); writing && err == unix.EAGAIN {
			break
		}
		select {
		case r := <-res:
			t.Fatalf("write finished without blocking: %d, %v", r.n, r.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("write did not block")
		}
		time.Sleep(time.Millisecond)
	}
	p.Pause()
	p.mu.Lock()
	writing := p.writing
	p.mu.Unlock()
	if writing {
		t.Fatal("write in flight while paused")
	}
	p.Resume()
	cancel()
	r := <-res
	if r.err != context.Canceled || r.n == 0 || r.n == len(big) {
		t.Fatalf("blocked write returned %d, %v", r.n, r.err)
	}
}

// TestHandoffAcrossExec runs a holder process that starts a program, execs itself with the PTY kept open, adopts
// the program in the new image, and keeps talking to it. A held slave descriptor (macOS keeps one; the test makes
// one on Linux) crosses the exec too, so output the master has not read is not lost.
func TestHandoffAcrossExec(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe)
	c.Env = append(os.Environ(), helperEnv+"=holder")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("holder: %v\n%s", err, out)
	}
	var before, after int
	for _, line := range strings.Split(string(out), "\n") {
		fmt.Sscanf(line, "BEFORE %d", &before)
		fmt.Sscanf(line, "ADOPTED %d", &after)
	}
	if before == 0 || before != after {
		t.Fatalf("holder pid before %d, after %d:\n%s", before, after, out)
	}
}

const handoffEnv = "WISP_PTY_TEST_HANDOFF"

func helperHolder() int {
	fail := func(f string, a ...any) int {
		fmt.Printf("FAIL "+f+"\n", a...)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		return fail("%v", err)
	}
	spec := Spec{Argv: []string{exe}, Env: append(os.Environ(), helperEnv+"=echo")}
	p, err := Start(context.Background(), spec)
	if err != nil {
		return fail("start: %v", err)
	}
	if err := readUntil(p, "READY"); err != nil {
		return fail("%v", err)
	}
	if _, err := p.Write([]byte("before\r")); err != nil {
		return fail("write: %v", err)
	}
	if err := readUntil(p, "GOT:before"); err != nil {
		return fail("%v", err)
	}
	p.Pause()
	p.mu.Lock()
	if p.hold < 0 {
		name, err := testSlavePath(p.master)
		if err == nil {
			p.hold, err = openSlave(name)
		}
		if err != nil {
			p.mu.Unlock()
			return fail("holding the slave: %v", err)
		}
	}
	p.mu.Unlock()
	h, err := p.Handoff()
	if err != nil || h.Hold == nil {
		return fail("handoff %+v: %v", h, err)
	}
	b, _ := json.Marshal(h)
	fmt.Printf("BEFORE %d\n", os.Getpid())
	env := append(os.Environ(), helperEnv+"=adopt", handoffEnv+"="+string(b))
	err = Exec(exe, []string{exe}, env, []int{h.Master, *h.Hold})
	return fail("exec: %v", err)
}

func helperAdopt() int {
	fail := func(f string, a ...any) int {
		fmt.Printf("FAIL "+f+"\n", a...)
		return 1
	}
	var h Handoff
	if err := json.Unmarshal([]byte(os.Getenv(handoffEnv)), &h); err != nil {
		return fail("handoff: %v", err)
	}
	os.Unsetenv(handoffEnv)
	p, err := Adopt(h)
	if err != nil {
		return fail("adopt: %v", err)
	}
	if flags, err := unix.FcntlInt(uintptr(h.Master), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		return fail("master not close-on-exec after adopt")
	}
	if h.Hold == nil || p.hold != *h.Hold {
		return fail("the held slave %v did not become the process's hold %d", h.Hold, p.hold)
	}
	if flags, err := unix.FcntlInt(uintptr(*h.Hold), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		return fail("held slave not open and close-on-exec after adopt (%v)", err)
	}
	if _, err := p.Write([]byte("after\r")); err != nil {
		return fail("write: %v", err)
	}
	if err := readUntil(p, "GOT:after"); err != nil {
		return fail("%v", err)
	}
	if _, err := p.Write([]byte("exit 5\r")); err != nil {
		return fail("write: %v", err)
	}
	go io.Copy(io.Discard, p)
	st, err := p.Wait()
	if err != nil || st.Code != 5 {
		return fail("status %+v, %v", st, err)
	}
	if _, err := Adopt(Handoff{Master: h.Master, Pid: os.Getppid()}); err == nil {
		return fail("adopted a process that is not a child")
	}
	p.Close()
	fmt.Printf("ADOPTED %d\n", os.Getpid())
	return 0
}

// readUntil reads from p until the output contains s.
func readUntil(p *Process, s string) error {
	done := make(chan error, 1)
	go func() {
		var acc strings.Builder
		b := make([]byte, 1024)
		for {
			n, err := p.Read(b)
			acc.Write(b[:n])
			if strings.Contains(acc.String(), s) {
				done <- nil
				return
			}
			if err != nil {
				done <- fmt.Errorf("read before %q: %v (got %q)", s, err, acc.String())
				return
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		return fmt.Errorf("timed out waiting for %q", s)
	}
}

func TestHarden(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe, "-test.run=^TestHardenChild$")
	c.Env = append(os.Environ(), "WISP_PTY_TEST_HARDEN=1")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// TestHardenChild runs in a child process, because Harden changes the whole process.
func TestHardenChild(t *testing.T) {
	if os.Getenv("WISP_PTY_TEST_HARDEN") == "" {
		t.Skip("runs only as TestHarden's child")
	}
	if err := Harden(); err != nil {
		t.Fatal(err)
	}
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CORE, &rl); err != nil || rl.Cur != 0 {
		t.Fatalf("RLIMIT_CORE %+v, %v", rl, err)
	}
	checkDumpable(t)
}

func TestSlaveMode(t *testing.T) {
	master, name, err := openPTY()
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(master)
	fd, err := openSlave(name)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&0o777 != 0o600 {
		t.Fatalf("slave mode %o, %v", st.Mode&0o777, err)
	}
	for _, f := range []int{master, fd} {
		if flags, err := unix.FcntlInt(uintptr(f), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Fatalf("fd %d not close-on-exec", f)
		}
	}
}
